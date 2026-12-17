package waved

import (
	"context"
	"errors"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcwallet/rpc/walletrpc"
	"github.com/btcsuite/btcwallet/waddrmgr"
	"github.com/lightninglabs/wavelength/walletcore"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// ImportPrivateKey keeps the native wallet RPC restricted to the imported
// account. A running daemon has already unlocked its signing wallet; verify
// this request's password independently before writing to the key store.
func (p *btcwalletRPCProxy) ImportPrivateKey(ctx context.Context,
	req *walletrpc.ImportPrivateKeyRequest) (
	*walletrpc.ImportPrivateKeyResponse, error) {

	defer clear(req.Passphrase)

	w, err := p.nativeWallet()
	if err != nil {
		return nil, err
	}
	if req.Account != waddrmgr.ImportedAddrAccount {
		return nil, status.Error(
			codes.InvalidArgument, "expected imported account",
		)
	}

	key, err := btcutil.DecodeWIF(req.PrivateKeyWif)
	if err != nil {
		return nil, status.Error(
			codes.InvalidArgument, "invalid WIF private key",
		)
	}
	defer key.PrivKey.Zero()
	if !key.IsForNet(w.ChainParams) {
		return nil, status.Error(
			codes.InvalidArgument, "wrong private key network",
		)
	}
	if err := ctx.Err(); err != nil {
		return nil, status.FromContextError(err).Err()
	}
	if err := checkWalletPassphrase(w, req.Passphrase); err != nil {
		return nil, err
	}

	err = w.ImportPrivateKey(ctx, key, req.Rescan)
	// The key is already committed in both cases. Notify readers and
	// report the missing step even when the cause is cancellation.
	if errors.Is(err, walletcore.ErrImportWatch) ||
		errors.Is(err, walletcore.ErrImportRescan) {

		p.notifyAccount(w, waddrmgr.KeyScopeBIP0044, req.Account)

		return nil, nativeAccountError(err)
	}
	if waddrmgr.IsError(err, waddrmgr.ErrDuplicateAddress) {
		return nil, status.Error(
			codes.AlreadyExists, "address already exists",
		)
	}
	if err != nil {
		return nil, nativeAccountError(err)
	}

	p.notifyAccount(w, waddrmgr.KeyScopeBIP0044, req.Account)

	return &walletrpc.ImportPrivateKeyResponse{}, nil
}
