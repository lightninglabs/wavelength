package waved

import (
	"sync"

	pb "github.com/btcsuite/btcwallet/rpc/walletrpc"
	"github.com/btcsuite/btcwallet/waddrmgr"
	"github.com/btcsuite/btcwallet/walletdb"
	"github.com/lightninglabs/wavelength/walletcore"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// accountUpdates is one reader's bounded account notification queue.
type accountUpdates chan *pb.AccountNotificationsResponse

// btcwalletHistory fans out committed account changes. SubscribeTxns
// does not report account creation, renames or address allocation.
type btcwalletHistory struct {
	mu       sync.Mutex
	accounts map[accountUpdates]*walletcore.Wallet
}

// notifyAccount snapshots the committed counters, including the reserved
// imported account which the managed account list does not expose.
func (p *btcwalletRPCProxy) notifyAccount(w *walletcore.Wallet,
	scope waddrmgr.KeyScope, account uint32) {

	h := &p.history
	h.mu.Lock()
	defer h.mu.Unlock()

	if len(h.accounts) == 0 {
		return
	}

	mgr, err := w.AddressStore().FetchScopedKeyManager(scope)
	if err != nil {
		return
	}

	var props *waddrmgr.AccountProperties
	err = walletdb.View(w.Database(), func(tx walletdb.ReadTx) error {
		ns := tx.ReadBucket(waddrmgr.NamespaceKey)
		if ns == nil {
			return walletdb.ErrBucketNotFound
		}

		var err error
		props, err = mgr.AccountPropertiesUncached(ns, account)

		return err
	})
	if err != nil {
		return
	}

	update := &pb.AccountNotificationsResponse{
		AccountNumber:    account,
		AccountName:      props.AccountName,
		ExternalKeyCount: props.ExternalKeyCount,
		InternalKeyCount: props.InternalKeyCount,
		ImportedKeyCount: props.ImportedKeyCount,
	}
	for ch, owner := range h.accounts {
		if owner != w {
			continue
		}

		// Isolate slow readers rather than blocking a wallet mutation
		// or silently dropping an account change.
		select {
		case ch <- update:
		default:
			delete(h.accounts, ch)
			close(ch)
		}
	}
}

// AccountNotifications streams future account changes for this wallet.
func (p *btcwalletRPCProxy) AccountNotifications(
	_ *pb.AccountNotificationsRequest,
	stream pb.WalletService_AccountNotificationsServer) error {

	w, err := p.nativeWallet()
	if err != nil {
		return err
	}
	h := &p.history
	ch := make(accountUpdates, 16)
	h.mu.Lock()
	if h.accounts == nil {
		h.accounts = make(map[accountUpdates]*walletcore.Wallet)
	}
	h.accounts[ch] = w
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		delete(h.accounts, ch)
		h.mu.Unlock()
	}()

	ctx := stream.Context()
	for {
		select {
		case <-ctx.Done():
			return nil

		case update, ok := <-ch:
			if !ok {
				return status.Error(
					codes.ResourceExhausted,
					"account notification queue full",
				)
			}
			if err := stream.Send(update); err != nil {
				return err
			}
		}
	}
}
