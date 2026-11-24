package waved

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	btcwalletrpc "github.com/btcsuite/btcwallet/rpc/walletrpc"
	"github.com/btcsuite/btcwallet/waddrmgr"
	"github.com/btcsuite/btcwallet/wallet"
	"github.com/btcsuite/btcwallet/walletdb"
	"github.com/btcsuite/btcwallet/wtxmgr"
	"github.com/lightninglabs/wavelength/walletcore"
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

	updates := make(accountUpdates, 2)
	proxy.history.accounts = map[accountUpdates]*walletcore.Wallet{
		updates: &w.Wallet,
	}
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
	require.Len(t, updates, 1)
	change := <-updates
	require.Equal(t, req.Account, change.AccountNumber)
	require.EqualValues(t, 1, change.InternalKeyCount)

	req.TargetAmount = resp.TotalAmount
	resp, err = proxy.FundTransaction(ctx, req)
	require.NoError(t, err)
	require.Len(t, resp.SelectedOutputs, 1)
	require.Empty(t, resp.ChangePkScript)
	require.Empty(t, updates)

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

// TestBtcwalletTxImmatureRewards checks that the maturity override does
// not grant custody of a watched script sharing the imported account.
func TestBtcwalletTxImmatureRewards(t *testing.T) {
	proxy, _ := newNativeWalletRPC(t)
	ctx := t.Context()
	w := proxy.server.lwWallet.UnsafeFromSome()
	derived, err := w.NewAddress(ctx)
	require.NoError(t, err)
	key, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	wif, err := btcutil.NewWIF(key, w.ChainParams, true)
	require.NoError(t, err)
	require.NoError(t, w.ImportPrivateKey(ctx, wif, false))
	pub, err := address.NewAddressPubKey(
		wif.SerializePubKey(), w.ChainParams,
	)
	require.NoError(t, err)
	other, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	watched, err := w.BoardingBackend().ImportTaprootScript(
		ctx, &waddrmgr.Tapscript{
			Type:          waddrmgr.TaprootFullKeyOnly,
			FullOutputKey: other.PubKey(),
		},
	)
	require.NoError(t, err)

	tx := wire.NewMsgTx(2)
	tx.AddTxIn(
		wire.NewTxIn(
			&wire.OutPoint{
				Index: math.MaxUint32,
			},
			[]byte{1, 1},
			nil,
		),
	)
	for _, addr := range []address.Address{
		derived, pub.AddressPubKeyHash(), watched,
	} {
		script, err := txscript.PayToAddrScript(addr)
		require.NoError(t, err)
		tx.AddTxOut(wire.NewTxOut(100_000, script))
	}
	rec, err := wtxmgr.NewTxRecordFromMsgTx(tx, time.Now())
	require.NoError(t, err)
	tip := fundedWalletBlock()
	block := &wtxmgr.BlockMeta{
		Block: wtxmgr.Block{
			Hash:   tip.BlockHash(),
			Height: 1,
		},
		Time: tip.Header.Timestamp,
	}
	err = walletdb.Update(
		w.Database(),
		func(dbtx walletdb.ReadWriteTx) error {
			ns := dbtx.ReadWriteBucket([]byte("wtxmgr"))
			store, err := wtxmgr.Open(ns, w.ChainParams)
			if err != nil {
				return err
			}
			if err := store.InsertTx(ns, rec, block); err != nil {
				return err
			}
			for i := range tx.TxOut {
				err := store.AddCredit(
					ns, rec, block, uint32(i), false,
				)
				if err != nil {
					return err
				}
			}

			return nil
		},
	)
	require.NoError(t, err)

	for i, account := range []uint32{0, waddrmgr.ImportedAddrAccount} {
		req := &btcwalletrpc.FundTransactionRequest{Account: account}
		resp, err := proxy.FundTransaction(ctx, req)
		require.NoError(t, err)
		require.Empty(t, resp.SelectedOutputs)
		req.IncludeImmatureCoinbases = true
		resp, err = proxy.FundTransaction(ctx, req)
		require.NoError(t, err)
		require.Len(t, resp.SelectedOutputs, 1)
		require.EqualValues(t, i, resp.SelectedOutputs[0].OutputIndex)
		require.True(t, resp.SelectedOutputs[0].FromCoinbase)
	}
}

// TestBtcwalletTxContext verifies cancellation before admission and wrapped
// errors from operations that have already started.
func TestBtcwalletTxContext(t *testing.T) {
	proxy, _ := newNativeWalletRPC(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := proxy.FundTransaction(
		ctx, &btcwalletrpc.FundTransactionRequest{},
	)
	require.Equal(t, codes.Canceled, status.Code(err))

	tx := wire.NewMsgTx(2)
	tx.AddTxIn(wire.NewTxIn(&wire.OutPoint{Index: 1}, nil, nil))
	tx.AddTxOut(wire.NewTxOut(1_000, []byte{txscript.OP_TRUE}))
	raw := rawBtcwalletTx(t, tx)
	expired, stop := context.WithDeadline(t.Context(), time.Now())
	defer stop()
	_, err = proxy.SignTransaction(
		expired, &btcwalletrpc.SignTransactionRequest{
			SerializedTransaction: raw,
		},
	)
	require.Equal(t, codes.DeadlineExceeded, status.Code(err))
	_, err = proxy.PublishTransaction(
		ctx, &btcwalletrpc.PublishTransactionRequest{
			SignedTransaction: raw,
		},
	)
	require.Equal(t, codes.Canceled, status.Code(err))
	err = btcwalletTxError(fmt.Errorf("relay: %w", expired.Err()))
	require.Equal(t, codes.DeadlineExceeded, status.Code(err))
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
