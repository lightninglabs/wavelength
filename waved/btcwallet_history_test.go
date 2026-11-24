package waved

import (
	"context"
	"testing"
	"time"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	pb "github.com/btcsuite/btcwallet/rpc/walletrpc"
	"github.com/btcsuite/btcwallet/waddrmgr"
	"github.com/btcsuite/btcwallet/wallet"
	"github.com/btcsuite/btcwallet/walletdb"
	"github.com/btcsuite/btcwallet/wtxmgr"
	"github.com/lightninglabs/wavelength/chainsource"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// TestBtcwalletHistoryRange checks native request validation and the
// distinction between a hash resolving to genesis and an omitted end.
func TestBtcwalletHistoryRange(t *testing.T) {
	t.Parallel()

	hash := chainhash.Hash{1}
	resolve := func(h *chainhash.Hash) (int32, error) {
		require.Equal(t, hash, *h)

		return 0, nil
	}
	q, err := historyQuery(&pb.GetTransactionsRequest{}, resolve)
	require.NoError(t, err)
	require.Equal(t, wallet.TxQuery{EndHeight: -1}, q)

	q, err = historyQuery(&pb.GetTransactionsRequest{
		EndingBlockHash: hash[:],
	}, resolve)
	require.NoError(t, err)
	require.Zero(t, q.EndHeight)

	_, err = historyQuery(&pb.GetTransactionsRequest{
		StartingBlockHash:   hash[:],
		StartingBlockHeight: 1,
	}, resolve)
	require.Equal(t, codes.Unknown, status.Code(err))

	for _, req := range []*pb.GetTransactionsRequest{
		{
			StartingBlockHash: []byte{
				1,
			},
		},
		{
			EndingBlockHash: []byte{
				1,
			},
		},
		{
			EndingBlockHash:   hash[:],
			EndingBlockHeight: 1,
		},
		{
			MinimumRecentTransactions: -1,
		},
		{
			MinimumRecentTransactions: 1,
			EndingBlockHeight:         1,
		},
	} {
		_, err := historyQuery(req, resolve)
		require.Equal(t, codes.InvalidArgument, status.Code(err))
	}
}

// historySpendStream captures output transitions in delivery order.
type historySpendStream struct {
	pb.WalletService_SpentnessNotificationsServer
	updates []*pb.SpentnessNotificationsResponse
}

// Send records a spentness notification.
func (s *historySpendStream) Send(
	msg *pb.SpentnessNotificationsResponse) error {

	s.updates = append(s.updates, msg)

	return nil
}

// TestBtcwalletHistory exercises the managed reader using a real wallet
// credit followed by an unmined transaction with mixed ownership.
func TestBtcwalletHistory(t *testing.T) {
	ctx := t.Context()
	p, _ := newNativeWalletRPC(t)
	w := p.server.lwWallet.UnsafeFromSome()
	managed := w.BtcWallet.InternalWallet()
	addr, err := w.NewAddress(ctx)
	require.NoError(t, err)
	script, err := txscript.PayToAddrScript(addr)
	require.NoError(t, err)
	op := fundConfirmedUTXO(t, w, script)

	change, err := managed.NewAddress(
		ctx, wallet.NewAccountSelectorByNumber(
			waddrmgr.KeyScopeBIP0044, 0,
		),
		true,
	)
	require.NoError(t, err)
	pkScript, err := txscript.PayToAddrScript(change.Addr)
	require.NoError(t, err)

	spend := wire.NewMsgTx(2)
	spend.AddTxIn(wire.NewTxIn(&wire.OutPoint{Index: 5}, nil, nil))
	spend.AddTxIn(wire.NewTxIn(&op, nil, wire.TxWitness{{1}}))
	spend.AddTxOut(wire.NewTxOut(10, []byte{txscript.OP_TRUE}))
	spend.AddTxOut(wire.NewTxOut(20, []byte{txscript.OP_TRUE}))
	spend.AddTxOut(wire.NewTxOut(30, pkScript))
	rec, err := wtxmgr.NewTxRecordFromMsgTx(spend, time.Unix(123, 0))
	require.NoError(t, err)
	err = walletdb.Update(
		w.Database(),
		func(tx walletdb.ReadWriteTx) error {
			ns := tx.ReadWriteBucket([]byte("wtxmgr"))
			store, err := wtxmgr.Open(ns, w.ChainParams)
			if err != nil {
				return err
			}
			if err := store.InsertTx(ns, rec, nil); err != nil {
				return err
			}

			return store.AddCredit(ns, rec, nil, 2, true)
		},
	)
	require.NoError(t, err)

	all, err := p.GetTransactions(ctx, &pb.GetTransactionsRequest{})
	require.NoError(t, err)
	require.Len(t, all.MinedTransactions, 1)
	block := all.MinedTransactions[0]
	funded := fundedWalletBlock()
	hash := funded.BlockHash()
	require.Equal(t, hash[:], block.Hash)
	require.Equal(t, int32(1), block.Height)
	require.Equal(t, funded.Header.Timestamp.Unix(), block.Timestamp)
	require.Len(t, block.Transactions, 1)
	require.Equal(t, op.Hash[:], block.Transactions[0].Hash)
	require.Len(t, all.UnminedTransactions, 1)
	tx := all.UnminedTransactions[0]
	require.Equal(t, rec.Hash[:], tx.Hash)
	require.Equal(t, rec.SerializedTx, tx.Transaction)
	require.Equal(t, int64(123), tx.Timestamp)
	require.Zero(t, tx.Fee)
	require.Len(t, tx.Debits, 1)
	require.Equal(t, uint32(1), tx.Debits[0].Index)
	require.Equal(t, int64(1_000_000), tx.Debits[0].PreviousAmount)
	require.Len(t, tx.Credits, 1)
	require.Equal(t, uint32(2), tx.Credits[0].Index)
	require.True(t, tx.Credits[0].Internal)

	mined, err := p.GetTransactions(ctx, &pb.GetTransactionsRequest{
		EndingBlockHash: block.Hash,
	})
	require.NoError(t, err)
	require.Empty(t, mined.UnminedTransactions)
	require.Len(t, mined.MinedTransactions, 1)

	detail, err := managed.GetTx(ctx, rec.Hash)
	require.NoError(t, err)
	event, err := historyNotification(ctx, managed, detail)
	require.NoError(t, err)
	require.Equal(t, [][]byte{rec.Hash[:]}, event.UnminedTransactionHashes)
	require.Equal(t, all.UnminedTransactions, event.UnminedTransactions)

	funding, err := managed.GetTx(ctx, op.Hash)
	require.NoError(t, err)
	event, err = historyNotification(ctx, managed, funding)
	require.NoError(t, err)
	require.Equal(t, all.MinedTransactions, event.AttachedBlocks)
	require.Equal(t, [][]byte{rec.Hash[:]}, event.UnminedTransactionHashes)
	checkHistoryReorg(t, p, rec.Hash)

	stream := &historySpendStream{}
	req := &pb.SpentnessNotificationsRequest{}
	require.NoError(t, sendSpentness(req, stream, detail, tx))
	require.Len(t, stream.updates, 2)
	spent, unspent := stream.updates[0], stream.updates[1]
	require.Equal(t, op.Hash[:], spent.TransactionHash)
	require.Equal(t, op.Index, spent.OutputIndex)
	require.Equal(t, rec.Hash[:], spent.Spender.TransactionHash)
	require.Equal(t, uint32(1), spent.Spender.InputIndex)
	require.Equal(t, rec.Hash[:], unspent.TransactionHash)
	require.Equal(t, uint32(2), unspent.OutputIndex)
	require.Nil(t, unspent.Spender)

	req.Account = 1
	stream.updates = nil
	require.NoError(t, sendSpentness(req, stream, detail, tx))
	require.Empty(t, stream.updates)
	req.Account = 0
	req.NoNotifySpent = true
	require.NoError(t, sendSpentness(req, stream, detail, tx))
	require.Equal(
		t, []*pb.SpentnessNotificationsResponse{unspent},
		stream.updates,
	)
	req.NoNotifyUnspent = true
	err = p.SpentnessNotifications(req, stream)
	require.Equal(t, codes.InvalidArgument, status.Code(err))
}

// historyBlocks replaces only the daemon's external tip source.
type historyBlocks struct {
	chainsource.ChainBackend
	reg *chainsource.BlockRegistration
}

// RegisterBlocks returns the ordered test epochs.
func (b historyBlocks) RegisterBlocks(context.Context) (
	*chainsource.BlockRegistration, error) {

	return b.reg, nil
}

// historyTxStream records a chain switch before closing the RPC.
type historyTxStream struct {
	pb.WalletService_TransactionNotificationsServer
	t       *testing.T
	updates []*pb.TransactionNotificationsResponse
}

// Context returns the test lifetime.
func (s *historyTxStream) Context() context.Context {
	return s.t.Context()
}

// Send ends the stream after the replacement block is delivered.
func (s *historyTxStream) Send(msg *pb.TransactionNotificationsResponse) error {
	s.updates = append(s.updates, msg)
	if len(s.updates) == 2 {
		return context.Canceled
	}

	return nil
}

// checkHistoryReorg exercises the real managed subscription together with
// two conflicting block epochs, including cleanup on a failed Send.
func checkHistoryReorg(t *testing.T, p *btcwalletRPCProxy,
	unmined chainhash.Hash) {

	t.Helper()

	epochs := make(chan *chainsource.BlockEpoch, 2)
	old, next := chainhash.Hash{1}, chainhash.Hash{2}
	epochs <- &chainsource.BlockEpoch{Height: 2, Hash: old}
	epochs <- &chainsource.BlockEpoch{Height: 2, Hash: next}
	close(epochs)

	var stopped bool
	reg := &chainsource.BlockRegistration{
		Epochs: epochs,
		Cancel: func() {
			stopped = true
		},
	}
	p.server.chainBackend = historyBlocks{reg: reg}
	stream := &historyTxStream{t: t}
	err := p.TransactionNotifications(
		&pb.TransactionNotificationsRequest{}, stream,
	)
	require.ErrorIs(t, err, context.Canceled)
	require.True(t, stopped)
	require.Len(t, stream.updates, 2)
	update := stream.updates[1]
	require.Equal(t, [][]byte{old[:]}, update.DetachedBlocks)
	require.Equal(t, next[:], update.AttachedBlocks[0].Hash)
	require.Equal(t, [][]byte{unmined[:]}, update.UnminedTransactionHashes)
}

// historyAccountStream marks readiness when the registered stream
// requests its context, without relying on scheduling or sleeps.
type historyAccountStream struct {
	pb.WalletService_AccountNotificationsServer
	context func() context.Context
	updates chan *pb.AccountNotificationsResponse
}

// Context returns the test client's cancelable context.
func (s *historyAccountStream) Context() context.Context {
	return s.context()
}

// Send delivers one account update to the test client.
func (s *historyAccountStream) Send(
	update *pb.AccountNotificationsResponse) error {

	s.updates <- update

	return nil
}

// TestBtcwalletHistoryAccounts checks that a successful native mutation
// notifies an enrolled reader and that cancellation removes the reader.
func TestBtcwalletHistoryAccounts(t *testing.T) {
	p, _ := newNativeWalletRPC(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	ready := make(chan struct{})
	stream := &historyAccountStream{
		context: func() context.Context {
			close(ready)

			return ctx
		},
		updates: make(chan *pb.AccountNotificationsResponse, 1),
	}
	done := make(chan error, 1)
	go func() {
		done <- p.AccountNotifications(
			&pb.AccountNotificationsRequest{}, stream,
		)
	}()
	select {
	case <-ready:
	case <-ctx.Done():
		t.Fatal("account stream did not register")
	}

	_, err := p.NextAddress(ctx, &pb.NextAddressRequest{
		Kind: pb.NextAddressRequest_BIP0044_EXTERNAL,
	})
	require.NoError(t, err)
	select {
	case msg := <-stream.updates:
		require.Equal(t, "default", msg.AccountName)
		require.Zero(t, msg.AccountNumber)
		require.Equal(t, uint32(1), msg.ExternalKeyCount)
		require.Zero(t, msg.InternalKeyCount)

	case <-ctx.Done():
		t.Fatal("missing account update")
	}
	cancel()
	require.NoError(t, <-done)
	require.Empty(t, p.history.accounts)
}
