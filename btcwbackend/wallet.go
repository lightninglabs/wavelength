//go:build !js || !wasm

package btcwbackend

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"

	"github.com/btcsuite/btclog/v2"
	basewallet "github.com/btcsuite/btcwallet/wallet"
	"github.com/lightninglabs/wavelength/lwwallet"
	"github.com/lightninglabs/wavelength/walletcore"
	"github.com/lightningnetwork/lnd/keychain"
)

// hintCacheDBName is the filename for the height hint cache database.
const hintCacheDBName = "heighthint.db"

// Wallet is a lightweight in-process Bitcoin wallet backed by LND's
// btcwallet implementation and a neutrino (BIP 157/158) chain
// backend. It embeds walletcore.Wallet for shared btcwallet
// operations and adds neutrino-specific chain service, chain backend,
// and boarding backend.
//
// The wallet exposes sub-interfaces via accessor methods:
//   - BoardingBackend() returns the wallet.BoardingBackend adapter
//   - Signer() returns the input.Signer implementation
//   - ChainBackend() returns the chainsource.ChainBackend for actors
//   - KeyRing() returns the keychain.SecretKeyRing for key operations
type Wallet struct {
	// Wallet provides shared btcwallet-backed operations.
	walletcore.Wallet

	// neutrinoSvc manages the neutrino chain service lifecycle.
	neutrinoSvc *NeutrinoService

	// chainBackend implements chainsource.ChainBackend for the
	// actor system (confirmation/spend/block registrations).
	chainBackend *ChainBackend

	// boardingBackend wraps btcwallet to provide the
	// wallet.BoardingBackend interface for Ark boarding.
	boardingBackend *BoardingBackendAdapter

	// ownsNeutrino is true when the wallet created and owns the
	// neutrino service lifecycle (created via New). When false
	// (created via NewWithNeutrino), the caller manages neutrino
	// shutdown.
	ownsNeutrino bool

	// lifecycleMu serializes startup and teardown of the managed
	// wallet. Stop interrupts the chain sync wait before taking it.
	lifecycleMu sync.Mutex
	stopped     bool
}

// ErrWalletNotFound is returned when opening an existing wallet was
// requested (nil Config.Seed) but no wallet database exists yet.
var ErrWalletNotFound = errors.New("no wallet database found")

// ErrWalletExists is returned when creating a new wallet was requested
// (non-nil Config.Seed) but a wallet database already exists.
var ErrWalletExists = errors.New("wallet database already exists")

// WalletExists reports whether a wallet database has already been
// created in the configured DBDir without taking the bbolt file lock.
func WalletExists(cfg Config) (bool, error) {
	return walletExists(cfg)
}

// walletExists probes for btcwallet's local database.
//
// It fails when the directory holds a wallet written by lwwallet's SQLite
// backend. btcwallet shares its BoltDB file with lwwallet's default
// backend, so switching between the two wallet types keeps the wallet,
// but it never looks at the SQLite file: to btcwallet such a directory
// is empty, and the create path would put a second, unrelated wallet
// beside the existing, possibly funded, one. Every create and open goes
// through this probe, so refusing here covers both.
func walletExists(cfg Config) (bool, error) {
	sqlitePath, sqliteExists, err := lwwallet.SQLiteWalletDBExists(
		cfg.DBDir,
	)
	if err != nil {
		return false, err
	}
	if sqliteExists {
		return false, fmt.Errorf("wallet database %s was written by "+
			"lwwallet's SQLite backend, which btcwallet cannot "+
			"open; use lwwallet with the sqlite database backend "+
			"for this directory", sqlitePath)
	}

	_, err = os.Stat(filepath.Join(cfg.DBDir, basewallet.WalletDBName))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}

	return err == nil, err
}

// checkWalletInvariants validates the seed, password, and database
// state agree on whether the wallet is being created or opened.
func checkWalletInvariants(cfg Config) error {
	if cfg.ChainParams == nil {
		return fmt.Errorf("chain params are required")
	}

	if len(cfg.WalletPassword) == 0 {
		return fmt.Errorf("wallet password is required")
	}

	if cfg.Seed != nil && len(cfg.Seed) != walletcore.SeedLen {
		return fmt.Errorf("seed must be %d bytes, got %d",
			walletcore.SeedLen, len(cfg.Seed))
	}

	exists, err := walletExists(cfg)
	if err != nil {
		return fmt.Errorf("probe wallet database: %w", err)
	}

	switch {
	case cfg.Seed == nil && !exists:
		return fmt.Errorf("%w in %q: create the wallet with a "+
			"seed first", ErrWalletNotFound, cfg.DBDir)

	case cfg.Seed != nil && exists:
		return fmt.Errorf("%w in %q: open it without a seed instead",
			ErrWalletExists, cfg.DBDir)
	}

	return nil
}

// New creates a new neutrino-backed wallet from the given
// configuration. The wallet creates and owns its own neutrino
// service, which is stopped when the wallet is stopped.
func New(cfg Config) (*Wallet, error) {
	walletLog := cfg.Log.UnwrapOr(btclog.Disabled)
	neutrinoDataDir := cfg.neutrinoDataDir()
	neutrinoOpts := []NeutrinoServiceOption{
		WithNeutrinoSQLite(cfg.NeutrinoSQLite),
	}
	if cfg.DisableGlobalLoggers {
		neutrinoOpts = append(
			neutrinoOpts, WithoutGlobalDependencyLoggers(),
		)
	}

	// Create and start the neutrino chain service.
	neutrinoSvc, err := NewNeutrinoService(
		neutrinoDataDir, cfg.ChainParams, cfg.ConnectPeers,
		cfg.AddPeers, cfg.PersistFilters, cfg.BlockHeadersSource,
		cfg.FilterHeadersSource, walletLog, neutrinoOpts...,
	)
	if err != nil {
		return nil, fmt.Errorf("create neutrino service: %w", err)
	}

	if err := neutrinoSvc.Start(context.Background()); err != nil {
		return nil, fmt.Errorf("start neutrino service: %w", err)
	}

	w, err := NewWithNeutrino(cfg, neutrinoSvc)
	if err != nil {
		_ = neutrinoSvc.Stop()

		return nil, err
	}

	// Mark that this wallet owns the neutrino service lifecycle.
	w.ownsNeutrino = true

	return w, nil
}

// NewWithNeutrino creates a new neutrino-backed wallet using a
// pre-started NeutrinoService. The caller retains ownership of the
// neutrino service lifecycle — the wallet will NOT stop it on
// Wallet.Stop(). This allows the daemon to start neutrino early
// (for P2P connection and header sync) independently of wallet
// unlock timing.
func NewWithNeutrino(cfg Config,
	neutrinoSvc *NeutrinoService) (*Wallet, error) {

	walletLog := cfg.Log.UnwrapOr(btclog.Disabled)
	neutrinoDataDir := cfg.neutrinoDataDir()

	// Reject ambiguous create/open requests before taking any DB locks.
	if err := checkWalletInvariants(cfg); err != nil {
		return nil, err
	}

	db, err := walletcore.OpenBolt(cfg.DBDir, cfg.Seed != nil)
	if err != nil {
		return nil, fmt.Errorf("open btcwallet db: %w", err)
	}

	// Open owns the DB even on error. Each unlock gets its own chain
	// client, not ownership of the shared Neutrino service.
	core, err := walletcore.Open(
		cfg.Config, db, neutrinoSvc.ChainClient(),
		neutrinoSvc.BlockCache(),
	)
	if err != nil {
		return nil, fmt.Errorf("open btcwallet: %w", err)
	}

	// Create the chain backend with neutrino notifier and fee
	// estimation.
	hintDBPath := filepath.Join(neutrinoDataDir, hintCacheDBName)
	chainBackend, err := NewChainBackend(
		neutrinoSvc, cfg.FeeURL, cfg.feeMinTimeout(),
		cfg.feeMaxTimeout(), hintDBPath, walletLog,
	)
	if err != nil {
		if stopErr := core.StopWallet(); stopErr != nil {
			walletLog.WarnS(
				context.Background(),
				"Failed to close btcwallet",
				stopErr,
			)
		}

		return nil, fmt.Errorf("create chain backend: %w", err)
	}
	chainBackend.SetPackageSubmitter(cfg.PackageSubmitter)

	coinType := walletcore.CoinTypeForNet(cfg.ChainParams)
	walletLog.InfoS(context.Background(), "Neutrino-backed wallet created",
		slog.String("db_dir", cfg.DBDir),
		slog.String("neutrino_dir", neutrinoDataDir),
		slog.Uint64("coin_type", uint64(coinType)),
	)

	return &Wallet{
		Wallet:       core,
		neutrinoSvc:  neutrinoSvc,
		chainBackend: chainBackend,
	}, nil
}

// Start unlocks the managed wallet and starts the chain backend. A
// failed unlock must release both Bolt locks before the caller retries.
func (w *Wallet) Start() (err error) {
	ctx := context.Background()

	defer func() {
		if err != nil {
			w.Stop()
		}
	}()

	w.lifecycleMu.Lock()
	defer w.lifecycleMu.Unlock()

	if w.stopped {
		return errChainBackendStopped
	}
	if w.boardingBackend != nil {
		return nil
	}

	if err := w.StartWallet(ctx); err != nil {
		return fmt.Errorf("start btcwallet: %w", err)
	}

	w.boardingBackend = NewBoardingBackendAdapter(
		w.BtcWallet, w.neutrinoSvc.ChainService(),
		w.neutrinoSvc.BlockCache(), w.ChainParams,
		walletcore.CoinTypeForNet(w.ChainParams), w.Logger(ctx),
	)

	if err := w.chainBackend.Start(); err != nil {
		return fmt.Errorf("start chain backend: %w", err)
	}

	w.Logger(ctx).InfoS(ctx, "Neutrino-backed wallet started")

	return nil
}

// Stop shuts down the wallet and, if the wallet owns the neutrino
// service (created via New), stops it too. When created via
// NewWithNeutrino, the caller manages the neutrino lifecycle.
func (w *Wallet) Stop() {
	ctx := context.Background()

	// Stop is idempotent with the daemon's backend cleanup. Do this
	// first so a Start waiting for Neutrino to sync can release the
	// lifecycle lock, and the hint DB is closed even on failed unlock.
	if err := w.chainBackend.Stop(); err != nil {
		w.Logger(ctx).WarnS(ctx, "Failed to stop chain backend", err)
	}

	w.lifecycleMu.Lock()
	defer w.lifecycleMu.Unlock()

	if w.stopped {
		return
	}
	w.stopped = true

	w.Logger(ctx).InfoS(ctx, "Stopping neutrino-backed wallet")

	if err := w.StopWallet(); err != nil {
		w.Logger(ctx).WarnS(ctx, "Failed to stop btcwallet", err)
	}

	if w.ownsNeutrino {
		_ = w.neutrinoSvc.Stop()
	}

	w.Logger(ctx).InfoS(ctx, "Neutrino-backed wallet stopped")
}

// BoardingBackend returns the wallet.BoardingBackend adapter that
// wraps btcwallet for Ark boarding address management after startup.
func (w *Wallet) BoardingBackend() *BoardingBackendAdapter {
	return w.boardingBackend
}

// ChainBackend returns the chainsource.ChainBackend used by the
// actor system for confirmation, spend, and block registrations.
func (w *Wallet) ChainBackend() *ChainBackend {
	return w.chainBackend
}

// KeyRing returns the wallet's secret key ring for key derivation
// and message signing operations.
func (w *Wallet) KeyRing() keychain.SecretKeyRing {
	return w.Wallet.KeyRing
}

// IsSynced returns whether the underlying btcwallet has fully synced
// to the current best block. This includes completion of any recovery
// scan. Callers should poll this before marking the wallet ready to
// ensure the chain notification pipeline is fully operational.
func (w *Wallet) IsSynced() (bool, int64, error) {
	if w.BtcWallet == nil {
		return false, 0, fmt.Errorf("btcwallet not started")
	}

	return w.BtcWallet.IsSynced()
}
