package waved

import (
	"context"
	"sync"

	btcrpcserver "github.com/btcsuite/btcwallet/rpc/rpcserver"
	btcwalletrpc "github.com/btcsuite/btcwallet/rpc/walletrpc"
	"github.com/btcsuite/btcwallet/waddrmgr"
	"github.com/btcsuite/btcwallet/walletdb"
	"github.com/lightninglabs/wavelength/walletcore"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// registerBtcwalletRPC keeps the native service names (and thus macaroon
// permissions) while resolving the active wallet only after daemon startup.
func registerBtcwalletRPC(grpcServer *grpc.Server, server *Server) func() {
	btcrpcserver.StartVersionService(grpcServer)
	btcwalletrpc.RegisterWalletServiceServer(
		grpcServer, &btcwalletRPCProxy{
			server: server,
		},
	)

	// The daemon owns the wallet and the public gRPC server.
	return func() {}
}

// btcwalletRPCProxy implements the native wire protocol on managed wallets.
// The upstream RPC server requires state only legacy wallet.Open initializes.
type btcwalletRPCProxy struct {
	btcwalletrpc.UnimplementedWalletServiceServer

	server  *Server
	history btcwalletHistory

	// Serialize number-to-name lookups with account name mutations.
	accountMu sync.Mutex
}

// nativeWallet returns the actual embedded core. Wait for publication before
// reading either option: the neutrino backend is assigned before Start.
func (p *btcwalletRPCProxy) nativeWallet() (*walletcore.Wallet, error) {
	s := p.server
	unavailable := status.Error(
		codes.FailedPrecondition, "native btcwallet is not initialized",
	)
	if s == nil || s.cfg == nil || s.cfg.Wallet == nil {
		return nil, unavailable
	}

	backend := s.cfg.Wallet.Type
	if backend != WalletTypeLwwallet && backend != WalletTypeBtcwallet {
		return nil, status.Error(
			codes.FailedPrecondition, "native btcwallet RPC is "+
				"only available for lwwallet and btcwallet "+
				"backends",
		)
	}
	if !s.isWalletReady() {
		return nil, unavailable
	}

	var w *walletcore.Wallet
	switch backend {
	case WalletTypeLwwallet:
		if lw := s.lwWallet.UnwrapOr(nil); lw != nil {
			w = &lw.Wallet
		}

	case WalletTypeBtcwallet:
		if bw := s.btcwWallet.UnwrapOr(nil); bw != nil {
			w = &bw.Wallet
		}
	}
	if w == nil || w.BtcWallet == nil || w.ChainParams == nil {
		return nil, unavailable
	}

	return w, nil
}

// nativePassphraseMu bounds the memory used by concurrent scrypt checks.
var nativePassphraseMu sync.Mutex

// checkWalletPassphrase validates against the persisted KVDB keys. A second
// managed Unlock skips validation, and unlocking the live address manager
// with an incorrect password would lock it for all daemon operations.
func checkWalletPassphrase(w *walletcore.Wallet, pass []byte) error {
	nativePassphraseMu.Lock()
	defer nativePassphraseMu.Unlock()

	err := walletdb.View(w.Database(), func(tx walletdb.ReadTx) error {
		ns := tx.ReadBucket(waddrmgr.NamespaceKey)
		if ns == nil {
			return walletdb.ErrBucketNotFound
		}

		mgr, err := waddrmgr.Open(
			ns, walletcore.PublicWalletPassphrase, w.ChainParams,
		)
		if err != nil {
			return err
		}
		defer mgr.Close()

		return mgr.Unlock(ns, pass)
	})
	if waddrmgr.IsError(err, waddrmgr.ErrWrongPassphrase) {
		return status.Error(codes.InvalidArgument, "invalid passphrase")
	}
	if err != nil {
		return status.Error(
			codes.FailedPrecondition,
			"cannot verify wallet passphrase",
		)
	}

	return nil
}

// Ping reports readiness of the self-managed wallet.
func (p *btcwalletRPCProxy) Ping(context.Context, *btcwalletrpc.PingRequest) (
	*btcwalletrpc.PingResponse, error) {

	if _, err := p.nativeWallet(); err != nil {
		return nil, err
	}

	return &btcwalletrpc.PingResponse{}, nil
}

// Network returns the Bitcoin network of the active wallet.
func (p *btcwalletRPCProxy) Network(context.Context,
	*btcwalletrpc.NetworkRequest) (*btcwalletrpc.NetworkResponse, error) {

	w, err := p.nativeWallet()
	if err != nil {
		return nil, err
	}

	return &btcwalletrpc.NetworkResponse{
		ActiveNetwork: uint32(w.ChainParams.Net),
	}, nil
}
