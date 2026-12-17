package waved

import (
	"context"
	"errors"

	"github.com/btcsuite/btcd/txscript/v2"
	pb "github.com/btcsuite/btcwallet/rpc/walletrpc"
	"github.com/btcsuite/btcwallet/waddrmgr"
	"github.com/btcsuite/btcwallet/wallet"
	"github.com/btcsuite/btcwallet/walletdb"
	"github.com/btcsuite/btcwallet/wtxmgr"
	"github.com/lightninglabs/wavelength/walletcore"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// nativeAccountError preserves the native service's gRPC codes for both
// managed wallet requests and reads of the KVDB account namespace.
func nativeAccountError(err error) error {
	switch {
	case errors.Is(err, walletcore.ErrImportWatch):
		return status.Error(
			codes.FailedPrecondition,
			walletcore.ErrImportWatch.Error(),
		)

	case errors.Is(err, walletcore.ErrImportRescan):
		return status.Error(
			codes.FailedPrecondition,
			walletcore.ErrImportRescan.Error(),
		)

	case errors.Is(err, context.Canceled),
		errors.Is(err, context.DeadlineExceeded):
		return status.FromContextError(err).Err()

	case errors.Is(err, wallet.ErrAccountNotFound),
		waddrmgr.IsError(err, waddrmgr.ErrAccountNotFound):
		return status.Error(codes.NotFound, "account not found")

	case errors.Is(err, wallet.ErrAccountAlreadyExists):
		return status.Error(
			codes.AlreadyExists, "account already exists",
		)

	case errors.Is(err, wallet.ErrInvalidPassphrase),
		errors.Is(err, wallet.ErrEmptyPassphrase):
		return status.Error(codes.InvalidArgument, "invalid passphrase")

	case errors.Is(err, wallet.ErrInvalidParam),
		errors.Is(err, wallet.ErrImportedAccountNoAddrGen),
		waddrmgr.IsError(err, waddrmgr.ErrInvalidAccount):
		return status.Error(codes.InvalidArgument, err.Error())

	case errors.Is(err, wallet.ErrStateForbidden),
		errors.Is(err, wallet.ErrAccountOperationUnsupported):
		return status.Error(codes.FailedPrecondition, err.Error())

	default:
		return status.Error(
			codes.Internal, "wallet account operation failed",
		)
	}
}

// AccountNumber looks up a native BIP44 account, including the reserved
// imported account whose KVDB number is hidden by the managed account API.
func (p *btcwalletRPCProxy) AccountNumber(ctx context.Context,
	req *pb.AccountNumberRequest) (*pb.AccountNumberResponse, error) {

	w, err := p.nativeWallet()
	if err != nil {
		return nil, err
	}

	mgr, err := w.AddressStore().FetchScopedKeyManager(
		waddrmgr.KeyScopeBIP0044,
	)
	if err != nil {
		return nil, nativeAccountError(err)
	}

	var number uint32
	err = walletdb.View(w.Database(), func(tx walletdb.ReadTx) error {
		if err := ctx.Err(); err != nil {
			return err
		}

		ns := tx.ReadBucket(waddrmgr.NamespaceKey)
		if ns == nil {
			return walletdb.ErrBucketNotFound
		}

		n, err := mgr.LookupAccount(ns, req.AccountName)
		number = n

		return err
	})
	if err != nil {
		return nil, nativeAccountError(err)
	}

	return &pb.AccountNumberResponse{AccountNumber: number}, nil
}

// Accounts returns BIP44 account rows, key counts and balances from one
// KVDB view. ListAccountsByScope omits the imported-address account and
// scopes its totals, unlike the native WalletService contract.
func (p *btcwalletRPCProxy) Accounts(ctx context.Context,
	_ *pb.AccountsRequest) (*pb.AccountsResponse, error) {

	w, err := p.nativeWallet()
	if err != nil {
		return nil, err
	}

	mgr, err := w.AddressStore().FetchScopedKeyManager(
		waddrmgr.KeyScopeBIP0044,
	)
	if err != nil {
		return nil, nativeAccountError(err)
	}

	var resp *pb.AccountsResponse
	err = walletdb.View(w.Database(), func(tx walletdb.ReadTx) error {
		tip := w.AddressStore().SyncedTo()
		balances, err := nativeBalances(ctx, w, tx, tip.Height, 0)
		if err != nil {
			return err
		}

		resp = &pb.AccountsResponse{
			CurrentBlockHash:   tip.Hash[:],
			CurrentBlockHeight: tip.Height,
		}
		ns := tx.ReadBucket(waddrmgr.NamespaceKey)

		return mgr.ForEachAccount(ns, func(number uint32) error {
			props, err := mgr.AccountPropertiesUncached(ns, number)
			if err != nil {
				return err
			}

			row := &pb.AccountsResponse_Account{
				AccountNumber:    number,
				AccountName:      props.AccountName,
				ExternalKeyCount: props.ExternalKeyCount,
				InternalKeyCount: props.InternalKeyCount,
				ImportedKeyCount: props.ImportedKeyCount,
				TotalBalance:     balances[number].GetTotal(),
			}
			resp.Accounts = append(resp.Accounts, row)

			return nil
		})
	})
	if err != nil {
		return nil, nativeAccountError(err)
	}

	return resp, nil
}

// nativeBalances groups non-leased credits by account number across scopes.
// The native service counts immature rewards in total but never spendable.
func nativeBalances(ctx context.Context, w *walletcore.Wallet,
	tx walletdb.ReadTx, height,
	minConfs int32) (map[uint32]*pb.BalanceResponse, error) {

	addrNS := tx.ReadBucket(waddrmgr.NamespaceKey)
	txNS := tx.ReadBucket([]byte("wtxmgr"))
	if addrNS == nil || txNS == nil {
		return nil, walletdb.ErrBucketNotFound
	}

	store, err := wtxmgr.Open(txNS, w.ChainParams)
	if err != nil {
		return nil, err
	}
	credits, err := store.UnspentOutputs(txNS)
	if err != nil {
		return nil, err
	}

	balances := make(map[uint32]*pb.BalanceResponse)
	for _, credit := range credits {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		_, addrs, _, err := txscript.ExtractPkScriptAddrs(
			credit.PkScript, w.ChainParams,
		)
		if err != nil || len(addrs) == 0 {
			continue
		}

		_, number, err := w.AddressStore().AddrAccount(addrNS, addrs[0])
		if waddrmgr.IsError(err, waddrmgr.ErrAddressNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}

		bal := balances[number]
		if bal == nil {
			bal = &pb.BalanceResponse{}
			balances[number] = bal
		}

		var confs int32
		if credit.Height >= 0 && credit.Height <= height {
			confs = height - credit.Height + 1
		}
		bal.Total += int64(credit.Amount)
		maturity := int32(w.ChainParams.CoinbaseMaturity)
		switch {
		case credit.FromCoinBase && confs < maturity:
			bal.ImmatureReward += int64(credit.Amount)

		case confs >= minConfs:
			bal.Spendable += int64(credit.Amount)
		}
	}

	return balances, nil
}

// Balance applies the requested confirmation threshold to one account.
func (p *btcwalletRPCProxy) Balance(ctx context.Context,
	req *pb.BalanceRequest) (*pb.BalanceResponse, error) {

	w, err := p.nativeWallet()
	if err != nil {
		return nil, err
	}
	if req.RequiredConfirmations < 0 {
		return nil, status.Error(
			codes.InvalidArgument,
			"negative required confirmations",
		)
	}

	var balance *pb.BalanceResponse
	err = walletdb.View(w.Database(), func(tx walletdb.ReadTx) error {
		balances, err := nativeBalances(
			ctx, w, tx, w.AddressStore().SyncedTo().Height,
			req.RequiredConfirmations,
		)
		if err != nil {
			return err
		}
		balance = balances[req.AccountNumber]

		return nil
	})
	if err != nil {
		return nil, nativeAccountError(err)
	}
	if balance == nil {
		return &pb.BalanceResponse{}, nil
	}

	return balance, nil
}

// RenameAccount resolves the RPC's number to the managed API's old name.
func (p *btcwalletRPCProxy) RenameAccount(ctx context.Context,
	req *pb.RenameAccountRequest) (*pb.RenameAccountResponse, error) {

	w, err := p.nativeWallet()
	if err != nil {
		return nil, err
	}
	if req.AccountNumber == waddrmgr.ImportedAddrAccount {
		return nil, status.Error(
			codes.InvalidArgument, "cannot rename imported account",
		)
	}

	p.accountMu.Lock()
	defer p.accountMu.Unlock()

	managed := w.BtcWallet.InternalWallet()
	scope := waddrmgr.KeyScopeBIP0044
	account, err := managed.GetAccount(
		ctx,
		wallet.NewAccountSelectorByNumber(
			scope, wallet.AccountNumber(req.AccountNumber),
		),
	)
	if err != nil {
		return nil, nativeAccountError(err)
	}

	err = managed.RenameAccount(
		ctx, scope, account.AccountName, req.NewName,
	)
	if err != nil {
		return nil, nativeAccountError(err)
	}

	p.notifyAccount(w, scope, req.AccountNumber)

	return &pb.RenameAccountResponse{}, nil
}

// NextAccount validates the request password even though LND keeps the
// wallet unlocked for signing throughout the daemon's lifetime.
func (p *btcwalletRPCProxy) NextAccount(ctx context.Context,
	req *pb.NextAccountRequest) (*pb.NextAccountResponse, error) {

	defer clear(req.Passphrase)

	w, err := p.nativeWallet()
	if err != nil {
		return nil, err
	}
	if err := waddrmgr.ValidateAccountName(req.AccountName); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	p.accountMu.Lock()
	defer p.accountMu.Unlock()

	if err := checkWalletPassphrase(w, req.Passphrase); err != nil {
		return nil, err
	}

	account, err := w.BtcWallet.InternalWallet().NewAccount(
		ctx, wallet.NewAccountParams{
			Scope: waddrmgr.KeyScopeBIP0044,
			Name:  req.AccountName,
		},
	)
	if err != nil {
		return nil, nativeAccountError(err)
	}
	if account.AccountNumber == nil {
		return nil, status.Error(
			codes.Internal, "missing derived account number",
		)
	}

	number := uint32(*account.AccountNumber)
	p.notifyAccount(w, waddrmgr.KeyScopeBIP0044, number)

	return &pb.NextAccountResponse{AccountNumber: number}, nil
}

// NextAddress allocates a fresh child on the requested BIP44 branch.
func (p *btcwalletRPCProxy) NextAddress(ctx context.Context,
	req *pb.NextAddressRequest) (*pb.NextAddressResponse, error) {

	w, err := p.nativeWallet()
	if err != nil {
		return nil, err
	}

	var internal bool
	switch req.Kind {
	case pb.NextAddressRequest_BIP0044_INTERNAL:
		internal = true

	case pb.NextAddressRequest_BIP0044_EXTERNAL:
	default:
		return nil, status.Error(
			codes.InvalidArgument, "unknown address kind",
		)
	}

	selector := wallet.NewAccountSelectorByNumber(
		waddrmgr.KeyScopeBIP0044, wallet.AccountNumber(req.Account),
	)
	info, err := w.BtcWallet.InternalWallet().NewAddress(
		ctx, selector, internal,
	)
	if err != nil {
		return nil, nativeAccountError(err)
	}

	p.notifyAccount(w, waddrmgr.KeyScopeBIP0044, req.Account)

	return &pb.NextAddressResponse{Address: info.Addr.EncodeAddress()}, nil
}

// ChangePassphrase delegates private rotation (including old passphrase
// verification) to the vault. Changing the fixed public passphrase would
// prevent walletcore from reopening this database on the next startup.
func (p *btcwalletRPCProxy) ChangePassphrase(ctx context.Context,
	req *pb.ChangePassphraseRequest) (*pb.ChangePassphraseResponse, error) {

	defer clear(req.OldPassphrase)
	defer clear(req.NewPassphrase)

	w, err := p.nativeWallet()
	if err != nil {
		return nil, err
	}

	switch req.Key {
	case pb.ChangePassphraseRequest_PUBLIC:
		return nil, status.Error(
			codes.FailedPrecondition,
			"public wallet passphrase is fixed",
		)

	case pb.ChangePassphraseRequest_PRIVATE:
	default:
		return nil, status.Error(
			codes.InvalidArgument, "unknown key type",
		)
	}

	err = w.BtcWallet.InternalWallet().ChangePassphrase(
		ctx, wallet.ChangePassphraseRequest{
			ChangePrivate: true,
			PrivateOld:    req.OldPassphrase,
			PrivateNew:    req.NewPassphrase,
		},
	)
	if err != nil {
		return nil, nativeAccountError(err)
	}

	return &pb.ChangePassphraseResponse{}, nil
}
