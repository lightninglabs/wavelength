package waved

import (
	"bytes"
	"testing"

	btcaddr "github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	pb "github.com/btcsuite/btcwallet/rpc/walletrpc"
	"github.com/btcsuite/btcwallet/waddrmgr"
	fn "github.com/lightningnetwork/lnd/fn/v2"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// newNativeWalletRPC starts a managed regtest wallet backed by the local
// Esplora fixture. Clone the passphrase for each RPC that clears its input.
func newNativeWalletRPC(t *testing.T) (*btcwalletRPCProxy, []byte) {
	t.Helper()

	s := &Server{
		cfg: &Config{
			Wallet: &WalletConfig{
				Type: WalletTypeLwwallet,
			},
		},
		lwWallet:    fn.Some(newFundedLwWallet(t)),
		walletReady: make(chan struct{}),
	}
	s.markWalletReady()

	return &btcwalletRPCProxy{server: s}, []byte("test-password")
}

// TestBtcwalletRPCAccounts exercises the native account numbering and both
// address branches against the real, already unlocked managed wallet.
func TestBtcwalletRPCAccounts(t *testing.T) {
	p, pass := newNativeWalletRPC(t)
	ctx := t.Context()
	lw := p.server.lwWallet.UnsafeFromSome()
	w, err := p.nativeWallet()
	require.NoError(t, err)
	require.Same(t, &lw.Wallet, w)

	_, err = p.Ping(ctx, &pb.PingRequest{})
	require.NoError(t, err)
	net, err := p.Network(ctx, &pb.NetworkRequest{})
	require.NoError(t, err)
	require.EqualValues(t, lw.ChainParams.Net, net.ActiveNetwork)

	req := &pb.NextAccountRequest{
		AccountName: "savings",
		Passphrase:  []byte("incorrect"),
	}
	_, err = p.NextAccount(ctx, req)
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	require.Equal(t, make([]byte, len("incorrect")), req.Passphrase)
	require.False(t, w.AddressStore().IsLocked())
	_, err = p.AccountNumber(ctx, &pb.AccountNumberRequest{
		AccountName: req.AccountName,
	})
	require.Equal(t, codes.NotFound, status.Code(err))

	req.Passphrase = bytes.Clone(pass)
	account, err := p.NextAccount(ctx, req)
	require.NoError(t, err)
	require.EqualValues(t, 1, account.AccountNumber)
	require.Equal(t, make([]byte, len(pass)), req.Passphrase)

	rename := &pb.RenameAccountRequest{
		AccountNumber: account.AccountNumber,
		NewName:       "default",
	}
	_, err = p.RenameAccount(ctx, rename)
	require.Equal(t, codes.AlreadyExists, status.Code(err))
	rename.NewName = "reserve"
	_, err = p.RenameAccount(ctx, rename)
	require.NoError(t, err)
	number, err := p.AccountNumber(ctx, &pb.AccountNumberRequest{
		AccountName: rename.NewName,
	})
	require.NoError(t, err)
	require.Equal(t, account.AccountNumber, number.AccountNumber)

	addrReq := &pb.NextAddressRequest{
		Account: number.AccountNumber,
		Kind:    pb.NextAddressRequest_BIP0044_EXTERNAL,
	}
	ext, err := p.NextAddress(ctx, addrReq)
	require.NoError(t, err)
	addrReq.Kind = pb.NextAddressRequest_BIP0044_INTERNAL
	change, err := p.NextAddress(ctx, addrReq)
	require.NoError(t, err)
	require.NotEqual(t, ext.Address, change.Address)

	addr, err := btcaddr.DecodeAddress(ext.Address, lw.ChainParams)
	require.NoError(t, err)
	script, err := txscript.PayToAddrScript(addr)
	require.NoError(t, err)
	require.True(t, txscript.IsPayToPubKeyHash(script))
	fundConfirmedUTXO(t, lw, script)

	// Native account zero also includes credits from non-BIP44 scopes.
	taproot, err := lw.NewAddress(ctx)
	require.NoError(t, err)
	script, err = txscript.PayToAddrScript(taproot)
	require.NoError(t, err)
	fundConfirmedUTXO(t, lw, script)

	accounts, err := p.Accounts(ctx, &pb.AccountsRequest{})
	require.NoError(t, err)
	hash := fundedWalletBlock().BlockHash()
	require.Equal(t, hash[:], accounts.CurrentBlockHash)
	require.EqualValues(t, 1, accounts.CurrentBlockHeight)
	rows := make(map[uint32]*pb.AccountsResponse_Account)
	for _, row := range accounts.Accounts {
		rows[row.AccountNumber] = row
	}
	require.Contains(t, rows, uint32(waddrmgr.ImportedAddrAccount))
	require.EqualValues(t, 1_000_000, rows[0].GetTotalBalance())
	row := rows[number.AccountNumber]
	require.Equal(t, rename.NewName, row.GetAccountName())
	require.EqualValues(t, 1, row.ExternalKeyCount)
	require.EqualValues(t, 1, row.InternalKeyCount)
	require.EqualValues(t, 1_000_000, row.TotalBalance)

	balReq := &pb.BalanceRequest{
		AccountNumber:         number.AccountNumber,
		RequiredConfirmations: 2,
	}
	bal, err := p.Balance(ctx, balReq)
	require.NoError(t, err)
	require.Equal(t, row.TotalBalance, bal.Total)
	require.Zero(t, bal.Spendable)
	require.Zero(t, bal.ImmatureReward)
	balReq.RequiredConfirmations = 1
	bal, err = p.Balance(ctx, balReq)
	require.NoError(t, err)
	require.Equal(t, row.TotalBalance, bal.Spendable)
}

// TestBtcwalletRPCChangePassphrase verifies persisted credentials, not
// whether the shared wallet happens to be unlocked or still has an old
// startup password in memory.
func TestBtcwalletRPCChangePassphrase(t *testing.T) {
	p, pass := newNativeWalletRPC(t)
	w, err := p.nativeWallet()
	require.NoError(t, err)
	ctx := t.Context()

	_, err = p.ChangePassphrase(ctx, &pb.ChangePassphraseRequest{
		Key: pb.ChangePassphraseRequest_PUBLIC,
	})
	require.Equal(t, codes.FailedPrecondition, status.Code(err))

	next := []byte("new-test-password")
	req := &pb.ChangePassphraseRequest{
		Key:           pb.ChangePassphraseRequest_PRIVATE,
		OldPassphrase: []byte("wrong"),
		NewPassphrase: bytes.Clone(next),
	}
	_, err = p.ChangePassphrase(ctx, req)
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	require.False(t, w.AddressStore().IsLocked())
	require.Equal(t, make([]byte, len("wrong")), req.OldPassphrase)
	require.Equal(t, make([]byte, len(next)), req.NewPassphrase)

	req.OldPassphrase = bytes.Clone(pass)
	req.NewPassphrase = bytes.Clone(next)
	_, err = p.ChangePassphrase(ctx, req)
	require.NoError(t, err)
	require.Equal(t, make([]byte, len(pass)), req.OldPassphrase)
	require.Equal(t, make([]byte, len(next)), req.NewPassphrase)
	err = checkWalletPassphrase(w, pass)
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	require.NoError(t, checkWalletPassphrase(w, next))
	require.False(t, w.AddressStore().IsLocked())
}
