package walletcore

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/btcsuite/btcd/btcutil/v2/hdkeychain"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcwallet/chain"
	"github.com/btcsuite/btcwallet/waddrmgr"
	"github.com/btcsuite/btcwallet/wallet"
	"github.com/btcsuite/btcwallet/walletdb"
	"github.com/lightningnetwork/lnd/blockcache"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/lightningnetwork/lnd/lnwallet/btcwallet"
)

// ChainSource also resolves the block-hash bounds of native history RPCs.
type ChainSource interface {
	chain.Interface

	GetBlockHeight(*chainhash.Hash) (int32, error)
}

// walletStorage owns the open KV database until Manager takes it over.
// Esplora resolves its start block while the wallet is still offline.
type walletStorage struct {
	// Serialize lifecycle calls here, not on Wallet, which is embedded
	// by value. Keep the published handles stable for in-flight readers.
	lifecycle sync.Mutex
	closed    bool

	db      walletdb.DB
	address waddrmgr.AddrStore
	manager *wallet.Manager
	source  walletChain
	cache   *blockcache.BlockCache
	window  uint32
	method  wallet.SyncMethod
	pass    []byte
	started bool
}

// WalletExists recognizes the marker written by lnd's external wallet
// loader. Opening a SQL database alone does not create a wallet.
func WalletExists(db walletdb.DB) (bool, error) {
	var exists bool
	err := walletdb.View(db, func(tx walletdb.ReadTx) error {
		bucket := tx.ReadBucket([]byte("lnwallet"))
		exists = bucket != nil && bytes.Equal(
			bucket.Get(
				[]byte("ready"),
			),
			[]byte("ready"),
		)

		return nil
	})

	return exists, err
}

// markCreated preserves cross-version wallet detection in the same
// transaction that initializes the seed and wallet namespaces.
func markCreated(tx walletdb.ReadWriteTx) error {
	bucket, err := tx.CreateTopLevelBucket([]byte("lnwallet"))
	if err != nil {
		return err
	}

	return bucket.Put([]byte("ready"), []byte("ready"))
}

// Open initializes or opens the existing wallet format. It takes ownership
// of db even on failure. Never ask btcwallet to generate a random seed.
func Open(cfg Config, db walletdb.DB, source ChainSource,
	cache *blockcache.BlockCache) (Wallet, error) {

	var ok bool
	defer func() {
		if !ok {
			_ = db.Close()
		}
	}()

	if cfg.Seed != nil {
		if len(cfg.Seed) != SeedLen {
			return Wallet{}, fmt.Errorf("invalid wallet seed size")
		}

		root, err := hdkeychain.NewMaster(cfg.Seed, cfg.ChainParams)
		if err != nil {
			return Wallet{}, err
		}
		defer root.Zero()

		// The KVDB format requires the legacy atomic creation hook.
		err = wallet.CreateWithCallback(
			db, PublicWalletPassphrase, cfg.WalletPassword, root,
			cfg.ChainParams, cfg.Birthday, markCreated,
		)
		if err != nil {
			return Wallet{}, fmt.Errorf("init wallet: %w", err)
		}
	}

	// Run existing migrations and make public derivation available for
	// pre-sync discovery. Do not start a second wallet or chain reader.
	offline, err := wallet.Open(
		db, PublicWalletPassphrase, nil, cfg.ChainParams,
		cfg.RecoveryWindow,
	)
	if err != nil {
		return Wallet{}, fmt.Errorf("open wallet: %w", err)
	}

	ok = true

	return Wallet{
		ChainParams: cfg.ChainParams,
		WalletLog:   cfg.Log,
		storage: &walletStorage{
			db:      db,
			address: offline.AddrManager(),
			source: walletChain{
				ChainSource: source,
			},
			cache:  cache,
			window: cfg.RecoveryWindow,
			method: cfg.SyncMethod,
			pass:   bytes.Clone(cfg.WalletPassword),
		},
	}, nil
}

// Database exposes the wallet store for checkpointing and start-block
// discovery. Callers must never close it themselves.
func (w *Wallet) Database() walletdb.DB {
	return w.storage.db
}

// BlockHeight resolves a native wallet history bound on the same backend
// used to synchronize the wallet.
func (w *Wallet) BlockHeight(hash *chainhash.Hash) (int32, error) {
	return w.storage.source.GetBlockHeight(hash)
}

// AddressStore provides access to the persisted KVDB sync cursor.
func (w *Wallet) AddressStore() waddrmgr.AddrStore {
	return w.storage.address
}

// StartWallet hands the prepared store to btcwallet after chain startup.
// The caller must call StopWallet on every exit path, even on failure.
func (w *Wallet) StartWallet(ctx context.Context) error {
	s := w.storage
	s.lifecycle.Lock()
	defer s.lifecycle.Unlock()

	if s.started || s.closed || s.db == nil {
		return errors.New("wallet already started or closed")
	}

	if err := s.source.Start(ctx); err != nil {
		return fmt.Errorf("start wallet chain: %w", err)
	}
	s.started = true
	s.address.Close()
	s.address = nil

	// Both Bolt and Wavelength's SQLite stores implement walletdb.DB;
	// using native SQL here would select a different wallet format.
	manager, err := wallet.NewManager(ctx, wallet.ManagerConfig{
		Backend: wallet.DBBackendKVDB,
		OpenKVDB: func(context.Context) (walletdb.DB, error) {
			return s.db, nil
		},
		ChainSource:       &s.source,
		ChainParams:       *w.ChainParams,
		RecoveryWindow:    s.window,
		SyncMethod:        s.method,
		KVDBPubPassphrase: PublicWalletPassphrase,
	})
	if err != nil {
		return fmt.Errorf("create wallet manager: %w", err)
	}

	wallets, err := manager.Start(ctx)
	if err != nil {
		// A failed Start has already shut down the store.
		s.db = nil

		return fmt.Errorf("start wallet manager: %w", err)
	}
	s.manager = manager
	if len(wallets) != 1 {
		return fmt.Errorf("expected one wallet, got %d", len(wallets))
	}

	active := wallets[0]
	s.address = active.AddrManager()
	coinType := CoinTypeForNet(w.ChainParams)
	controller, err := btcwallet.New(btcwallet.Config{
		Wallet:         active,
		ChainSource:    s.source.ChainSource,
		NetParams:      w.ChainParams,
		CoinType:       coinType,
		PrivatePass:    s.pass,
		RecoveryWindow: s.window,
	}, s.cache)
	if err != nil {
		return err
	}

	// StopWallet owns the controller even if Start only partially
	// initializes it. Publish the signing interfaces after success.
	w.BtcWallet = controller
	if err := controller.Start(); err != nil {
		return err
	}

	w.Signer = controller
	w.KeyRing = keychain.NewBtcWalletKeyRing(active, coinType)

	return nil
}

// StopWallet releases resources in reverse order, including for a
// partially started wallet. Manager.Stop owns the database after Start.
func (w *Wallet) StopWallet() error {
	s := w.storage
	if s == nil {
		return nil
	}
	s.lifecycle.Lock()
	defer s.lifecycle.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true

	var err error
	switch {
	case s.manager != nil:
		if w.BtcWallet != nil {
			err = w.BtcWallet.Stop()
		}
		err = errors.Join(err, s.manager.Stop())

	case s.db != nil:
		if s.address != nil {
			s.address.Close()
		}
		err = s.db.Close()
	}

	if s.started {
		s.source.Stop()
		s.source.WaitForShutdown()
	}
	clear(s.pass)

	return err
}
