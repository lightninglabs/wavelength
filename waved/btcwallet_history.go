package waved

import (
	"bytes"
	"context"
	"errors"

	"github.com/btcsuite/btcd/chainhash/v2"
	pb "github.com/btcsuite/btcwallet/rpc/walletrpc"
	"github.com/btcsuite/btcwallet/waddrmgr"
	"github.com/btcsuite/btcwallet/wallet"
	"github.com/btcsuite/btcwallet/walletdb"
	"github.com/lightningnetwork/lnd/lnwallet/btcwallet"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// historyError preserves cancellation and wallet lifecycle status without
// exposing internal storage errors to the remote caller.
func historyError(err error) error {
	switch {
	case errors.Is(err, context.Canceled),
		errors.Is(err, context.DeadlineExceeded):
		return status.FromContextError(err).Err()

	case errors.Is(err, wallet.ErrWalletStopped),
		errors.Is(err, walletdb.ErrDbNotOpen):
		return status.Error(codes.Aborted, "wallet stopped")

	default:
		return status.Error(codes.Unknown, "cannot read wallet history")
	}
}

// historyQuery translates the native inclusive range. An omitted end
// includes unmined transactions. As in btcwallet, minimum_recent_transactions
// is validated but does not truncate or extend the range.
func historyQuery(req *pb.GetTransactionsRequest,
	height func(*chainhash.Hash) (int32, error)) (wallet.TxQuery, error) {

	q := wallet.TxQuery{
		StartHeight: req.StartingBlockHeight,
		EndHeight:   req.EndingBlockHeight,
	}
	if req.StartingBlockHash != nil && q.StartHeight != 0 {

		// The native server returns an ordinary error for this one
		// conflict, which gRPC exposes as Unknown.
		return q, status.Error(
			codes.Unknown, "starting block hash and height may "+
				"not be specified simultaneously",
		)
	}
	if req.EndingBlockHash != nil && q.EndHeight != 0 {
		return q, status.Error(
			codes.InvalidArgument, "ending block hash and "+
				"height may not be specified simultaneously",
		)
	}
	if req.MinimumRecentTransactions != 0 &&
		(req.EndingBlockHash != nil || q.EndHeight != 0) {
		return q, status.Error(
			codes.InvalidArgument, "ending block and minimum "+
				"number of recent transactions may not be "+
				"specified simultaneously",
		)
	}
	if req.MinimumRecentTransactions < 0 {
		return q, status.Error(
			codes.InvalidArgument, "minimum number of recent "+
				"transactions may not be negative",
		)
	}
	if q.EndHeight == 0 {
		q.EndHeight = -1
	}

	for _, bound := range []struct {
		hash []byte
		dest *int32
	}{
		{
			req.StartingBlockHash,
			&q.StartHeight,
		},
		{
			req.EndingBlockHash,
			&q.EndHeight,
		},
	} {
		if bound.hash == nil {
			continue
		}

		hash, err := chainhash.NewHash(bound.hash)
		if err != nil {
			return q, status.Error(
				codes.InvalidArgument, err.Error(),
			)
		}
		*bound.dest, err = height(hash)
		if err != nil {
			return q, historyError(err)
		}
	}

	return q, nil
}

// historyAccount recovers the legacy account number and change flag.
// Raw imported scripts and keys have no BIP32 derivation.
func historyAccount(ctx context.Context, w wallet.AddressManager,
	out wallet.Output) (uint32, bool, error) {

	if len(out.Addresses) == 0 {
		return 0, false, nil
	}

	info, err := w.GetAddressInfo(ctx, wallet.GetAddressInfoQuery{
		Addr:        out.Addresses[0],
		SkipBalance: true,
	})
	if err != nil {
		return 0, false, historyError(err)
	}
	if info.Derivation == nil {
		return waddrmgr.ImportedAddrAccount, info.Internal, nil
	}

	return info.Derivation.Account, info.Internal, nil
}

// historyTransaction includes only wallet-owned edges. PrevOut omits the
// amount, and an already spent output is absent from the UTXO set, so read
// it from the funding transaction rather than querying unspent outputs.
func historyTransaction(ctx context.Context, w btcwallet.ManagedWallet,
	tx *wallet.TxDetail) (*pb.TransactionDetails, error) {

	result := &pb.TransactionDetails{
		Hash:        tx.Hash[:],
		Transaction: tx.RawTx,
		Fee:         int64(tx.Fee),
		Timestamp:   tx.ReceivedTime.Unix(),
	}
	for i, input := range tx.PrevOuts {
		if !input.IsOurs {
			continue
		}

		op := input.OutPoint
		prev, err := w.GetTx(ctx, op.Hash)
		if err != nil {
			return nil, historyError(err)
		}
		if uint64(op.Index) >= uint64(len(prev.Outputs)) {
			return nil, status.Error(
				codes.Internal, "missing wallet prevout",
			)
		}
		out := prev.Outputs[op.Index]
		account, _, err := historyAccount(ctx, w, out)
		if err != nil {
			return nil, err
		}
		result.Debits = append(
			result.Debits, &pb.TransactionDetails_Input{
				Index:           uint32(i),
				PreviousAccount: account,
				PreviousAmount:  int64(out.Amount),
			},
		)
	}
	for _, out := range tx.Outputs {
		if !out.IsOurs {
			continue
		}
		account, internal, err := historyAccount(ctx, w, out)
		if err != nil {
			return nil, err
		}
		result.Credits = append(
			result.Credits, &pb.TransactionDetails_Output{
				Index:    uint32(out.Index),
				Account:  account,
				Internal: internal,
			},
		)
	}

	return result, nil
}

// GetTransactions groups the managed store's range in block order and
// keeps unmined transactions separate from the genesis block.
func (p *btcwalletRPCProxy) GetTransactions(ctx context.Context,
	req *pb.GetTransactionsRequest) (*pb.GetTransactionsResponse, error) {

	w, err := p.nativeWallet()
	if err != nil {
		return nil, err
	}
	query, err := historyQuery(req, w.BlockHeight)
	if err != nil {
		return nil, err
	}

	managed := w.BtcWallet.InternalWallet()
	txs, err := managed.ListTxns(ctx, query)
	if err != nil {
		return nil, historyError(err)
	}
	resp := &pb.GetTransactionsResponse{}
	var current *pb.BlockDetails
	for _, tx := range txs {
		details, err := historyTransaction(ctx, managed, tx)
		if err != nil {
			return nil, err
		}
		block := tx.Block
		if block == nil {
			resp.UnminedTransactions = append(
				resp.UnminedTransactions, details,
			)

			continue
		}
		if current == nil || !bytes.Equal(current.Hash, block.Hash[:]) {
			current = &pb.BlockDetails{
				Hash:      block.Hash[:],
				Height:    block.Height,
				Timestamp: block.Timestamp,
			}
			resp.MinedTransactions = append(
				resp.MinedTransactions, current,
			)
		}
		current.Transactions = append(current.Transactions, details)
	}

	return resp, nil
}
