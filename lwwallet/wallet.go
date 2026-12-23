package lwwallet

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/psbt/v2"
	"github.com/btcsuite/btclog/v2"
	"github.com/btcsuite/btcwallet/wallet"
	"github.com/lightninglabs/wavelength/walletcore"
	"github.com/lightningnetwork/lnd/blockcache"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/lightningnetwork/lnd/lnwallet"
)

// Wallet is a lightweight in-process Bitcoin wallet backed by LND's
// btcwallet implementation and an Esplora chain backend. It provides
// full on-chain wallet capabilities (receive, balance, key derivation,
// signing, MuSig2) plus Ark protocol participation (boarding address
// management, chain monitoring).
//
// The wallet embeds walletcore.Wallet for shared btcwallet operations
// and adds Esplora-specific chain service, chain backend, and
// boarding backend.
//
// The wallet exposes sub-interfaces via accessor methods:
//   - BoardingBackend() returns the wallet.BoardingBackend adapter
//   - Signer() returns the input.Signer implementation
//   - ChainBackend() returns the chainsource.ChainBackend for actors
//   - KeyRing() returns the keychain.SecretKeyRing for key operations
type Wallet struct {
	// Wallet provides shared btcwallet-backed operations.
	walletcore.Wallet

	// tipPoller is the single Esplora tip-detection goroutine
	// shared by chainSvc (btcwallet) and chainBackend (actors).
	// Centralizing the poll cadence avoids the prior arrangement
	// in which each consumer ran an independent ticker against
	// the same Esplora endpoint.
	tipPoller *TipPoller

	// chainSvc implements btcwallet's chain.Interface, feeding
	// block notifications to btcwallet for wallet sync.
	chainSvc *EsploraChainService

	// esplora is the Esplora REST API client shared by chain
	// service and chain backend.
	esplora *EsploraClient

	// chainBackend implements chainsource.ChainBackend for the
	// actor system (confirmation/spend/block registrations).
	chainBackend *ChainBackend

	// boardingBackend wraps btcwallet to provide the
	// wallet.BoardingBackend interface for Ark boarding.
	boardingBackend *BoardingBackendAdapter

	// recoveryWindow is the configured address look-ahead. It is kept
	// here because Esplora-index start-block discovery walks each
	// address branch under the same gap limit btcwallet's own recovery
	// applies.
	recoveryWindow uint32

	// maxDiscoveryIndex bounds how far one start-block discovery branch
	// walk may run. It is a field rather than a bare constant so tests
	// can drive the budget-exhausted paths without deriving ten
	// thousand addresses.
	maxDiscoveryIndex uint32

	// stampAttempts and stampRetryBackoff bound how long wallet start
	// keeps retrying start-block discovery against a failing index.
	// They are fields rather than bare constants so tests can exhaust
	// the retries without waiting out the production backoff.
	stampAttempts     int
	stampRetryBackoff time.Duration
}

// ErrWalletNotFound is returned when opening an existing wallet was
// requested (nil Config.Seed) but no wallet database exists yet.
var ErrWalletNotFound = errors.New("no wallet database found")

// ErrWalletExists is returned when creating a new wallet was requested
// (non-nil Config.Seed) but a wallet database already exists.
var ErrWalletExists = errors.New("wallet database already exists")

// WalletExists reports whether a wallet database has already been
// created for the given configuration. Only ChainParams, RecoveryWindow,
// DBDir and DBBackend are consulted. Callers use this to decide between
// the create (seed) and open (password-only) paths before constructing
// the wallet.
func WalletExists(cfg Config) (bool, error) {
	return walletExists(cfg)
}

// checkWalletInvariants validates the seed, password, and database
// state agree on whether the wallet is being created or opened.
func checkWalletInvariants(cfg Config) error {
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

// New creates a new lightweight wallet from the given configuration.
// The caller must provide a DBDir for btcwallet's wallet database. Native
// builds put the database there under a name chosen by Config.DBBackend,
// while browser builds derive a stable OPFS SQLite database name from it.
func New(cfg Config) (*Wallet, error) {
	// Constructors run before a contextual logger is guaranteed,
	// so default to a disabled logger when one was not explicitly
	// provided.
	walletLog := cfg.Log.UnwrapOr(btclog.Disabled)

	// Enforce the seed/existing-database invariant before any
	// subsystem is constructed. btcwallet silently generates a
	// random seed when asked to create a wallet without one, and
	// silently ignores a supplied seed when a wallet database
	// already exists. Both failure modes are unacceptable for a
	// funds-bearing wallet, so fail loudly instead.
	if err := checkWalletInvariants(cfg); err != nil {
		return nil, err
	}

	esplora := NewEsploraClient(cfg.EsploraURL, walletLog)

	// A single TipPoller owns Esplora tip detection for the whole
	// wallet. Both chainSvc and chainBackend subscribe to its
	// event stream, so each new block yields exactly one
	// GetTipHeight + GetBlockHashByHeight + GetBlockHeader round
	// trip rather than two parallel sets.
	tipPoller := NewTipPoller(esplora, cfg.PollInterval, walletLog)

	// The EsploraChainService implements btcwallet's chain.Interface
	// and feeds block notifications to btcwallet for wallet sync.
	chainSvc := NewEsploraChainService(esplora, tipPoller, walletLog)

	// The ChainBackend implements chainsource.ChainBackend for the
	// actor system (confirmation/spend/block registrations). It
	// shares the wallet's TipPoller, so its Start does not spin up
	// a second poll goroutine.
	chainBackend, err := NewChainBackendWithPoller(
		esplora, tipPoller, walletLog,
	)
	if err != nil {
		return nil, fmt.Errorf("create chain backend: %w", err)
	}

	db, err := openWalletDB(cfg)
	if err != nil {
		return nil, fmt.Errorf("open wallet database: %w", err)
	}

	core, err := walletcore.Open(walletcore.Config{
		WalletPassword: cfg.WalletPassword,
		Seed:           cfg.Seed,
		Birthday:       cfg.Birthday,
		ChainParams:    cfg.ChainParams,
		RecoveryWindow: cfg.RecoveryWindow,
		SyncMethod:     wallet.SyncMethodFullBlocks,
		Log:            cfg.Log,
	}, db, chainSvc, blockcache.NewBlockCache(
		walletcore.DefaultBlockCacheSize,
	))
	if err != nil {
		return nil, fmt.Errorf("create btcwallet: %w", err)
	}

	// A freshly created wallet, encrypted seed included, sits in the
	// SQL store's write-ahead log until the log is next checkpointed,
	// which SQLite does on its own only once the log has grown large
	// or the database is closed cleanly. A process killed before then
	// — the normal end of a mobile app — leaves a main database file
	// that holds no wallet, and a backup or copy that takes only that
	// file restores to an empty directory. The wallet itself is
	// durable either way, so a failed checkpoint is not fatal.
	if cfg.Seed != nil {
		err := checkpointWalletDB(context.Background(), db)
		if err != nil {
			walletLog.WarnS(
				context.Background(),
				"Failed to checkpoint new wallet database",
				err,
			)
		}
	}

	walletLog.InfoS(context.Background(), "Lightweight wallet created",
		slog.String("db_dir", cfg.DBDir),
		slog.Uint64(
			"coin_type",
			uint64(
				walletcore.CoinTypeForNet(cfg.ChainParams),
			),
		),
	)

	return &Wallet{
		Wallet:            core,
		tipPoller:         tipPoller,
		chainSvc:          chainSvc,
		esplora:           esplora,
		chainBackend:      chainBackend,
		recoveryWindow:    cfg.RecoveryWindow,
		maxDiscoveryIndex: defaultMaxDiscoveryIndex,
		stampAttempts:     defaultStampAttempts,
		stampRetryBackoff: defaultStampRetryBackoff,
	}, nil
}

// Start initializes the wallet. The startup order is load-bearing:
// the TipPoller must be running before either chainSvc or
// chainBackend subscribes, since both rely on TipPoller.BestBlock()
// to seed their initial tip without issuing fresh Esplora calls.
func (w *Wallet) Start() error {
	ctx := context.Background()

	// Release the exclusive database lock on any failed start, including
	// failed discovery and rejected passwords.
	started := false
	defer func() {
		if !started {
			w.stopWallet(ctx)
			w.tipPoller.Stop()
		}
	}()

	if err := w.tipPoller.Start(); err != nil {
		return fmt.Errorf("start tip poller: %w", err)
	}

	// Resolve where this wallet should start scanning from before
	// btcwallet gets a chance to answer that question itself. Left to
	// its own devices btcwallet binary searches block timestamps for
	// the seed birthday, which bottoms out at genesis for any birthday
	// older than the chain and then walks every block to the tip over
	// Esplora, so an index that stays unreachable fails the start
	// rather than letting that search record its result.
	if err := w.stampStartBlockWithRetry(ctx); err != nil {
		return err
	}

	if err := w.StartWallet(ctx); err != nil {
		return fmt.Errorf("start btcwallet: %w", err)
	}
	w.boardingBackend = NewBoardingBackendAdapter(
		w.BtcWallet, w.esplora, w.ChainParams,
		walletcore.CoinTypeForNet(w.ChainParams), w.Logger(ctx),
	)

	// Start the chainsource ChainBackend used by the actor system.
	// It also subscribes to the wallet's TipPoller; it does not
	// own that poller, so calling Start here only spawns the
	// event-handler goroutine.
	if err := w.chainBackend.Start(); err != nil {
		return fmt.Errorf("start chain backend: %w", err)
	}

	w.Logger(ctx).InfoS(ctx, "Lightweight wallet started")

	started = true

	return nil
}

// stopWallet cancels any in-flight Esplora requests before waiting for
// btcwallet's recovery goroutine to release its database.
func (w *Wallet) stopWallet(ctx context.Context) {
	w.chainSvc.cancelRequests()
	if err := w.StopWallet(); err != nil {
		w.Logger(ctx).WarnS(ctx, "Failed to stop wallet", err)
	}
}

// Stop joins wallet and chain consumers before stopping the shared poller.
func (w *Wallet) Stop() {
	ctx := context.Background()
	w.stopWallet(ctx)
	_ = w.chainBackend.Stop()
	w.tipPoller.Stop()

	w.Logger(ctx).InfoS(ctx, "Lightweight wallet stopped")
}

// BoardingBackend returns the wallet.BoardingBackend adapter that
// wraps btcwallet for Ark boarding address management.
func (w *Wallet) BoardingBackend() *BoardingBackendAdapter {
	return w.boardingBackend
}

// ChainBackend returns the chainsource.ChainBackend used by the
// actor system for confirmation, spend, and block registrations.
func (w *Wallet) ChainBackend() *ChainBackend {
	return w.chainBackend
}

// KeyRing returns the wallet's secret key ring for key derivation and
// message signing operations that need direct access to wallet-owned
// keys.
func (w *Wallet) KeyRing() keychain.SecretKeyRing {
	return w.Wallet.KeyRing
}

// FinalizePsbtDirect signs and finalizes a PSBT using btcwallet.
// This is the lwwallet equivalent of LND's WalletKit.FinalizePsbt.
func (w *Wallet) FinalizePsbtDirect(packet *psbt.Packet) error {
	return w.BtcWallet.FinalizePsbt(
		packet, lnwallet.DefaultAccountName,
	)
}

// syncWaiter is the part of the managed wallet that WaitForLiveSync drives.
type syncWaiter interface {
	WaitForBlock(ctx context.Context, height int32,
		hash chainhash.Hash) error

	WaitForSync(ctx context.Context) error
}

// waitForLiveTip waits for the wallet to commit the block at height and then
// to report itself live-ready. Committing the block is weaker than the check
// lnd applies to inbound funding, which also needs the syncer to verify the
// tip and mark live delivery ready. Returning on the commit alone lets that
// check reject an open the caller meant to wait for.
func waitForLiveTip(ctx context.Context, w syncWaiter, height int32,
	hash chainhash.Hash) error {

	if err := w.WaitForBlock(ctx, height, hash); err != nil {
		return err
	}

	return w.WaitForSync(ctx)
}

// WaitForSync waits for the managed wallet to commit the poller's tip.
// The address manager can expose a new height before its transaction
// commits, leaving the balance or spend history one block behind.
func (w *Wallet) WaitForSync(ctx context.Context) error {
	height, hash, _ := w.tipPoller.BestBlock()
	err := w.BtcWallet.WaitForBlock(ctx, height, hash)

	return w.waitResult(err)
}

// WaitForLiveSync waits for the managed wallet to commit the poller's tip and
// report itself live-ready, which is what lnd requires before it accepts
// inbound funding. Unlike WaitForSync it needs the wallet to catch up with the
// tip as it stands, not only with the tip when the call began, so a caller on
// a chain that produces blocks faster than the wallet syncs can wait until its
// context ends. Use it only where that wait is bounded.
func (w *Wallet) WaitForLiveSync(ctx context.Context) error {
	height, hash, _ := w.tipPoller.BestBlock()
	err := waitForLiveTip(ctx, w.BtcWallet, height, hash)

	return w.waitResult(err)
}

// waitResult reports a wait that ended because the wallet is shutting down as
// a cancellation rather than as whatever error the stopping wallet returned.
func (w *Wallet) waitResult(err error) error {
	if err != nil && w.chainSvc.requestContext().Err() != nil {
		return context.Canceled
	}

	return err
}
