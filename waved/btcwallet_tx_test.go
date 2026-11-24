package waved

import (
	"bytes"
	"math"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	btcwalletrpc "github.com/btcsuite/btcwallet/rpc/walletrpc"
	"github.com/btcsuite/btcwallet/waddrmgr"
	"github.com/btcsuite/btcwallet/wallet"
	"github.com/btcsuite/btcwallet/wtxmgr"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// TestBtcwalletTxFunding covers the account, depth, target and change fields
// against the same managed credits used by daemon fee selection.
func TestBtcwalletTxFunding(t *testing.T) {
	proxy, _ := newNativeWalletRPC(t)
	w := proxy.server.lwWallet.UnsafeFromSome()
	ctx := t.Context()
	addr, err := w.NewAddress(ctx)
	require.NoError(t, err)
	script, err := txscript.PayToAddrScript(addr)
	require.NoError(t, err)
	op := fundConfirmedUTXO(t, w, script)
	native := w.BtcWallet.InternalWallet()
	parent, err := native.GetTx(ctx, op.Hash)
	require.NoError(t, err)
	require.NotNil(t, parent.Block)
	hash := fundedWalletBlock().BlockHash()
	require.Equal(t, hash, parent.Block.Hash)
	require.EqualValues(t, 1, parent.Block.Height)
	require.EqualValues(t, 1, parent.Confirmations)

	req := &btcwalletrpc.FundTransactionRequest{
		TargetAmount:          500_000,
		RequiredConfirmations: 1,
		IncludeChangeScript:   true,
	}
	resp, err := proxy.FundTransaction(ctx, req)
	require.NoError(t, err)
	require.Len(t, resp.SelectedOutputs, 1)
	output := resp.SelectedOutputs[0]
	require.Equal(t, op.Hash[:], output.TransactionHash)
	require.Equal(t, op.Index, output.OutputIndex)
	require.Equal(t, script, output.PkScript)
	require.EqualValues(t, 1_000_000, output.Amount)
	require.Equal(t, output.Amount, resp.TotalAmount)
	require.Equal(t, parent.ReceivedTime.Unix(), output.ReceiveTime)
	require.False(t, output.FromCoinbase)
	require.True(t, txscript.IsPayToPubKeyHash(resp.ChangePkScript))

	req.TargetAmount = resp.TotalAmount
	resp, err = proxy.FundTransaction(ctx, req)
	require.NoError(t, err)
	require.Len(t, resp.SelectedOutputs, 1)
	require.Empty(t, resp.ChangePkScript)

	req.RequiredConfirmations = 2
	resp, err = proxy.FundTransaction(ctx, req)
	require.NoError(t, err)
	require.Empty(t, resp.SelectedOutputs)

	req.RequiredConfirmations = 0
	req.Account = 1
	resp, err = proxy.FundTransaction(ctx, req)
	require.NoError(t, err)
	require.Empty(t, resp.SelectedOutputs)

	req.Account = 0
	_, err = native.LeaseOutput(ctx, wtxmgr.LockID{1}, op, time.Hour)
	require.NoError(t, err)
	resp, err = proxy.FundTransaction(ctx, req)
	require.NoError(t, err)
	require.Empty(t, resp.SelectedOutputs)
}

// rawBtcwalletTx serializes the bytes supplied by a native RPC consumer.
func rawBtcwalletTx(t *testing.T, tx *wire.MsgTx) []byte {
	t.Helper()

	var buf bytes.Buffer
	require.NoError(t, tx.Serialize(&buf))

	return buf.Bytes()
}

// TestBtcwalletTxSign checks a mixed legacy and Taproot spend. The Taproot
// signature must commit to the other input's real script and amount.
func TestBtcwalletTxSign(t *testing.T) {
	proxy, pass := newNativeWalletRPC(t)
	w := proxy.server.lwWallet.UnsafeFromSome()
	ctx := t.Context()
	native := w.BtcWallet.InternalWallet()
	tx := wire.NewMsgTx(2)
	prev := txscript.NewMultiPrevOutFetcher(nil)

	for _, scope := range []waddrmgr.KeyScope{
		waddrmgr.KeyScopeBIP0086, waddrmgr.KeyScopeBIP0044,
	} {
		addr, err := native.NewAddress(
			ctx, wallet.NewAccountSelectorByNumber(scope, 0), false,
		)
		require.NoError(t, err)
		script, err := txscript.PayToAddrScript(addr.Addr)
		require.NoError(t, err)
		op := fundConfirmedUTXO(t, w, script)
		prev.AddPrevOut(op, wire.NewTxOut(1_000_000, script))
		tx.AddTxIn(wire.NewTxIn(&op, nil, nil))
	}
	tx.AddTxOut(wire.NewTxOut(1_990_000, []byte{txscript.OP_TRUE}))

	req := &btcwalletrpc.SignTransactionRequest{
		Passphrase:            []byte("wrong"),
		SerializedTransaction: rawBtcwalletTx(t, tx),
	}
	resp, err := proxy.SignTransaction(ctx, req)
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	require.Nil(t, resp)
	require.Equal(t, make([]byte, len("wrong")), req.Passphrase)

	// A rejected password must not relock the live wallet. A restricted
	// request must not leak a signature for the unselected input.
	req.Passphrase = bytes.Clone(pass)
	req.InputIndexes = []uint32{0}
	resp, err = proxy.SignTransaction(ctx, req)
	require.NoError(t, err)
	require.Equal(t, make([]byte, len(pass)), req.Passphrase)
	require.Equal(t, []uint32{1}, resp.UnsignedInputIndexes)

	var partial wire.MsgTx
	require.NoError(
		t,
		partial.Deserialize(
			bytes.NewReader(resp.Transaction),
		),
	)
	require.NotEmpty(t, partial.TxIn[0].Witness)
	require.Empty(t, partial.TxIn[1].SignatureScript)

	req.Passphrase = bytes.Clone(pass)
	req.SerializedTransaction = resp.Transaction
	req.InputIndexes = nil
	resp, err = proxy.SignTransaction(ctx, req)
	require.NoError(t, err)
	require.Empty(t, resp.UnsignedInputIndexes)

	var signed wire.MsgTx
	require.NoError(
		t,
		signed.Deserialize(
			bytes.NewReader(resp.Transaction),
		),
	)
	require.Equal(t, partial.TxIn[0].Witness, signed.TxIn[0].Witness)
	hashes := txscript.NewTxSigHashes(&signed, prev)
	for i, in := range signed.TxIn {
		out := prev.FetchPrevOutput(in.PreviousOutPoint)
		vm, err := txscript.NewEngine(
			out.PkScript, &signed, i, txscript.StandardVerifyFlags,
			nil, hashes, out.Value, prev,
		)
		require.NoError(t, err)
		require.NoError(t, vm.Execute())
	}

	// The local Esplora fixture deliberately has no mempool
	// endpoint. The RPC must propagate the backend's rejection.
	published, err := proxy.PublishTransaction(
		ctx, &btcwalletrpc.PublishTransactionRequest{
			SignedTransaction: resp.Transaction,
		},
	)
	require.ErrorContains(t, err, "404")
	require.Nil(t, published)
}

// TestBtcwalletTxUnsigned ensures a watch-only credit remains unsigned,
// including when the client supplies an incomplete witness.
func TestBtcwalletTxUnsigned(t *testing.T) {
	proxy, pass := newNativeWalletRPC(t)
	w := proxy.server.lwWallet.UnsafeFromSome()
	ctx := t.Context()
	key, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	addr, err := w.BoardingBackend().ImportTaprootScript(
		ctx, &waddrmgr.Tapscript{
			Type:          waddrmgr.TaprootFullKeyOnly,
			FullOutputKey: key.PubKey(),
		},
	)
	require.NoError(t, err)
	script, err := txscript.PayToAddrScript(addr)
	require.NoError(t, err)
	op := fundConfirmedUTXO(t, w, script)
	tx := wire.NewMsgTx(2)
	tx.AddTxIn(wire.NewTxIn(&op, nil, wire.TxWitness{{1}}))
	tx.AddTxOut(wire.NewTxOut(990_000, script))

	req := &btcwalletrpc.SignTransactionRequest{
		Passphrase:            bytes.Clone(pass),
		SerializedTransaction: rawBtcwalletTx(t, tx),
	}
	resp, err := proxy.SignTransaction(ctx, req)
	require.NoError(t, err)
	require.Equal(t, []uint32{0}, resp.UnsignedInputIndexes)
	require.Equal(t, req.SerializedTransaction, resp.Transaction)

	req.InputIndexes = []uint32{0}
	req.Passphrase = bytes.Clone(pass)
	_, err = proxy.SignTransaction(ctx, req)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))

	req.InputIndexes = []uint32{1}
	req.Passphrase = bytes.Clone(pass)
	_, err = proxy.SignTransaction(ctx, req)
	require.Equal(t, codes.InvalidArgument, status.Code(err))

	tx.TxIn[0].PreviousOutPoint.Index = math.MaxUint32
	req.InputIndexes = nil
	req.Passphrase = bytes.Clone(pass)
	req.SerializedTransaction = rawBtcwalletTx(t, tx)
	_, err = proxy.SignTransaction(ctx, req)
	require.Equal(t, codes.InvalidArgument, status.Code(err))

	req.SerializedTransaction = append(req.SerializedTransaction, 0)
	_, err = proxy.SignTransaction(ctx, req)
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	_, err = proxy.PublishTransaction(
		ctx, &btcwalletrpc.PublishTransactionRequest{
			SignedTransaction: req.SerializedTransaction,
		},
	)
	require.Equal(t, codes.InvalidArgument, status.Code(err))
}
