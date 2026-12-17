package walletcore

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"

	"github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcwallet/chain"
	"github.com/btcsuite/btcwallet/waddrmgr"
	"github.com/btcsuite/btcwallet/wallet"
	"github.com/btcsuite/btcwallet/walletdb"
	fn "github.com/lightningnetwork/lnd/fn/v2"
)

// ErrImportWatch indicates that the key is durable but the current
// subscription could not start watching it.
var ErrImportWatch = errors.New("private key imported, live watch pending")

// ErrImportRescan indicates that the key is durable but the requested
// history scan could not be started.
var ErrImportRescan = errors.New("private key imported, rescan not started")

// importIndex bounds full-block scans on chains with a script index.
// An empty result means the script has no confirmed history.
type importIndex interface {
	ImportStartHeight(context.Context,
		address.Address) (fn.Option[int32], error)
}

// walletChain exposes just this wallet's live subscription for WIF imports.
// The manager has no private-key import API, and NotifyReceived targets
// the legacy notification stream rather than the wallet's event stream.
type walletChain struct {
	ChainSource
	live atomic.Pointer[chain.EventSubscription]
}

// SubscribeChainEvents records the subscription before btcwallet loads the
// persisted watches. An import racing startup is therefore covered by at
// least one of the initial load and the post-commit WatchAddrs call.
func (s *walletChain) SubscribeChainEvents(
	ctx context.Context) chain.EventSubscription {

	sub := s.ChainSource.SubscribeChainEvents(ctx)
	s.live.Store(&sub)

	return sub
}

// ImportPrivateKey imports into the legacy BIP44 imported account of the
// managed KVDB wallet. Keep the key and earliest scan origin atomic.
func (w *Wallet) ImportPrivateKey(ctx context.Context, wif *btcutil.WIF,
	rescan bool) error {

	if err := ctx.Err(); err != nil {
		return err
	}

	store := w.AddressStore()
	scope := waddrmgr.KeyScopeBIP0044
	keys, err := store.FetchScopedKeyManager(scope)
	if err != nil {
		return err
	}
	genesis := waddrmgr.BlockStamp{
		Hash:      *w.ChainParams.GenesisHash,
		Timestamp: w.ChainParams.GenesisBlock.Header.Timestamp,
	}

	var addr address.Address
	db := w.Database()
	err = walletdb.Update(db, func(tx walletdb.ReadWriteTx) error {
		ns := tx.ReadWriteBucket(waddrmgr.NamespaceKey)
		key, err := keys.ImportPrivateKey(ns, wif, &genesis)
		if err != nil {
			return err
		}
		addr = key.Address()

		birthday, _, err := store.BirthdayBlock(ns)
		if err != nil {
			return err
		}
		if birthday.Height == 0 {
			return nil
		}

		if err := store.SetBirthday(ns, genesis.Timestamp); err != nil {
			return err
		}

		return store.SetBirthdayBlock(ns, genesis, true)
	})
	if err != nil {
		return err
	}

	if live := w.storage.source.live.Load(); live != nil {
		err = (*live).WatchAddrs(ctx, []address.Address{addr})
		if err != nil {
			return fmt.Errorf("%w: %w", ErrImportWatch, err)
		}
	}
	if !rescan {
		return nil
	}

	// Install the watch first so blocks arriving during the index
	// lookup are covered. Compact-filter backends scan from genesis.
	var start uint32
	index, ok := w.storage.source.ChainSource.(importIndex)
	if ok {
		height, err := index.ImportStartHeight(ctx, addr)
		if err != nil {
			return fmt.Errorf("%w: %w", ErrImportRescan, err)
		}
		if height.IsNone() {
			return nil
		}

		start = uint32(height.UnwrapOr(0))
	}

	target := wallet.NewAccountSelectorByNumber(
		scope, waddrmgr.ImportedAddrAccount,
	)

	err = w.BtcWallet.InternalWallet().Rescan(
		ctx, start, []wallet.AccountSelector{target},
	)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrImportRescan, err)
	}

	return nil
}
