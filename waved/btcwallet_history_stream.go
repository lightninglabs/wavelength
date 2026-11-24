package waved

import (
	"context"

	"github.com/btcsuite/btcd/chainhash/v2"
	pb "github.com/btcsuite/btcwallet/rpc/walletrpc"
	"github.com/btcsuite/btcwallet/wallet"
	"github.com/lightninglabs/wavelength/chainsource"
	"github.com/lightningnetwork/lnd/chainntnfs"
	"github.com/lightningnetwork/lnd/lnwallet/btcwallet"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// TransactionNotifications reports future wallet activity. Subscribe before
// reading any transaction state and release the subscription on Send errors
// as well as client cancellation and wallet shutdown.
func (p *btcwalletRPCProxy) TransactionNotifications(
	_ *pb.TransactionNotificationsRequest,
	stream pb.WalletService_TransactionNotificationsServer) error {

	w, err := p.nativeWallet()
	if err != nil {
		return err
	}

	ctx := stream.Context()
	managed := w.BtcWallet.InternalWallet()
	events, cancel, err := managed.SubscribeTxns(ctx)
	if err != nil {
		return historyError(err)
	}
	defer cancel()

	// Managed transactions lack empty-block and detach notifications.
	// Reconcile the tips observed by this client on each block epoch.
	var epochs <-chan *chainsource.BlockEpoch
	if backend := p.server.chainBackend; backend != nil {
		reg, err := backend.RegisterBlocks(ctx)
		if err != nil {
			return historyError(err)
		}
		defer reg.Cancel()
		epochs = reg.Epochs
	}

	var tips historyTips
	var lastMined chainhash.Hash
	for {
		var resp *pb.TransactionNotificationsResponse
		select {
		case <-ctx.Done():
			return nil

		case event, ok := <-events:
			if !ok {
				return nil
			}
			resp, err = historyNotification(
				ctx, managed, event.Detail,
			)
			if err != nil {
				return err
			}
			if block := event.Detail.Block; block != nil {
				lastMined = block.Hash
			}

		case tip, ok := <-epochs:
			if !ok {
				return status.Error(
					codes.Unavailable,
					"wallet block subscription closed",
				)
			}
			detached, err := tips.advance(
				tip, w.BtcWallet.GetBlockHash,
			)
			if err != nil {
				return historyError(err)
			}
			if lastMined == tip.Hash && len(detached) == 0 {
				continue
			}

			resp = &pb.TransactionNotificationsResponse{
				AttachedBlocks: []*pb.BlockDetails{{
					Hash:      tip.Hash[:],
					Height:    tip.Height,
					Timestamp: tip.Timestamp,
				}},
				DetachedBlocks: detached,
			}
			if err := unminedHashes(
				ctx, managed, resp,
			); err != nil {
				return err
			}
		}

		if err := stream.Send(resp); err != nil {
			return err
		}
	}
}

// historyTips retains only the recent block epochs seen by this stream.
type historyTips []*chainsource.BlockEpoch

// advance walks back to the common ancestor on a replacement chain.
// The disconnected hashes are reported newest first.
func (tips *historyTips) advance(tip *chainsource.BlockEpoch,
	hashAt func(int64) (*chainhash.Hash, error)) ([][]byte, error) {

	var detached [][]byte
	for len(*tips) > 0 {
		n := len(*tips) - 1
		prev := (*tips)[n]
		if prev.Hash == tip.Hash {
			return detached, nil
		}
		if prev.Height < tip.Height {
			hash, err := hashAt(int64(prev.Height))
			if err != nil {
				return nil, err
			}
			if *hash == prev.Hash {
				break
			}
		}
		detached = append(detached, prev.Hash[:])
		*tips = (*tips)[:n]
	}
	*tips = append(*tips, tip)
	if len(*tips) > chainntnfs.ReorgSafetyLimit {
		*tips = (*tips)[1:]
	}

	return detached, nil
}

// historyNotification includes the full current unmined hash set, not just
// the observed transaction. Clients use it to identify removed transactions.
func historyNotification(ctx context.Context, w btcwallet.ManagedWallet,
	tx *wallet.TxDetail) (*pb.TransactionNotificationsResponse, error) {

	detail, err := historyTransaction(ctx, w, tx)
	if err != nil {
		return nil, err
	}

	resp := &pb.TransactionNotificationsResponse{}
	if block := tx.Block; block != nil {
		resp.AttachedBlocks = []*pb.BlockDetails{{
			Hash:      block.Hash[:],
			Height:    block.Height,
			Timestamp: block.Timestamp,
			Transactions: []*pb.TransactionDetails{
				detail,
			},
		}}
	} else {
		resp.UnminedTransactions = []*pb.TransactionDetails{detail}
	}

	return resp, unminedHashes(ctx, w, resp)
}

// unminedHashes takes a fresh snapshot after a tip or wallet change.
func unminedHashes(ctx context.Context, w wallet.TxReader,
	resp *pb.TransactionNotificationsResponse) error {

	unmined, err := w.ListTxns(ctx, wallet.TxQuery{
		StartHeight: -1,
		EndHeight:   -1,
	})
	if err != nil {
		return historyError(err)
	}
	for _, pending := range unmined {
		resp.UnminedTransactionHashes = append(
			resp.UnminedTransactionHashes, pending.Hash[:],
		)
	}

	return nil
}

// SpentnessNotifications reports wallet credits and their spends using
// the account owning the funding output, not the spender's change account.
func (p *btcwalletRPCProxy) SpentnessNotifications(
	req *pb.SpentnessNotificationsRequest,
	stream pb.WalletService_SpentnessNotificationsServer) error {

	w, err := p.nativeWallet()
	if err != nil {
		return err
	}
	if req.NoNotifyUnspent && req.NoNotifySpent {
		return status.Error(
			codes.InvalidArgument, "no_notify_unspent and "+
				"no_notify_spent may not both be true",
		)
	}

	ctx := stream.Context()
	managed := w.BtcWallet.InternalWallet()
	events, cancel, err := managed.SubscribeTxns(ctx)
	if err != nil {
		return historyError(err)
	}
	defer cancel()

	for event := range events {
		tx := event.Detail
		details, err := historyTransaction(ctx, managed, tx)
		if err != nil {
			return err
		}
		if err := sendSpentness(req, stream, tx, details); err != nil {
			return err
		}
	}

	return nil
}

// sendSpentness maps each original input index to its funding outpoint.
// Neither the debit's index in the filtered slice nor the funding output
// index identifies the spending input.
func sendSpentness(req *pb.SpentnessNotificationsRequest,
	stream pb.WalletService_SpentnessNotificationsServer,
	tx *wallet.TxDetail, details *pb.TransactionDetails) error {

	for _, debit := range details.Debits {
		if req.NoNotifySpent || debit.PreviousAccount != req.Account {
			continue
		}

		op := tx.PrevOuts[debit.Index].OutPoint
		spender := &pb.SpentnessNotificationsResponse_Spender{
			TransactionHash: details.Hash,
			InputIndex:      debit.Index,
		}
		err := stream.Send(&pb.SpentnessNotificationsResponse{
			TransactionHash: op.Hash[:],
			OutputIndex:     op.Index,
			Spender:         spender,
		})
		if err != nil {
			return err
		}
	}
	for _, credit := range details.Credits {
		if req.NoNotifyUnspent || credit.Account != req.Account {
			continue
		}

		err := stream.Send(&pb.SpentnessNotificationsResponse{
			TransactionHash: details.Hash,
			OutputIndex:     credit.Index,
		})
		if err != nil {
			return err
		}
	}

	return nil
}
