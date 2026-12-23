package waved

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btclog/v2"
	"github.com/lightninglabs/wavelength/arkchannel"
	"github.com/lightninglabs/wavelength/lnruntime"
	"github.com/lightninglabs/wavelength/waverpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// ClientFunds reads the client's money in one channel. Unlike ChannelBalance it
// never starts the endpoint, so a balance query cannot wait on the hub.
func (c *ClientArkChannelController) ClientFunds(record arkchannel.Record) (
	lnruntime.ClientFunds, error) {

	node := c.Node()
	if node == nil {
		return lnruntime.ClientFunds{}, fmt.Errorf("Ark channel " +
			"endpoint has not started")
	}

	return node.ClientFunds(record)
}

// channelHoldsWalletFunds reports whether the wallet's money sits in the
// channel rather than in an ordinary VTXO. Until the funding transfer commits,
// the inputs are still wallet VTXOs, pending an out-of-round spend. Once an
// in-Ark close is signed, awaitedPayouts knows the exact payout.
func channelHoldsWalletFunds(s arkchannel.Snapshot) bool {
	switch s.Phase {
	case arkchannel.PhaseBackingReady:
		return s.OORFinalized

	case arkchannel.PhaseActivating, arkchannel.PhaseActive,
		arkchannel.PhaseCoopClosing, arkchannel.PhaseMaterializing,
		arkchannel.PhaseOnChain:
		return true

	default:
		return false
	}
}

// fundingUnnoticed reports whether the coins that fund a channel are already
// spent while the channel still waits to hear that the transfer is final. That
// takes only a moment. An aborted transfer gives the coins back, so the channel
// has the money if the wallet, with everything in transfers, has less.
func fundingUnnoticed(s arkchannel.Snapshot, wallet btcutil.Amount) bool {
	return s.Phase == arkchannel.PhaseBackingReady && !s.OORFinalized &&
		wallet < s.Source.Amount
}

// fillOffchainBalances adds the wallet's VTXOs and its channel money to resp.
func (r *RPCServer) fillOffchainBalances(ctx context.Context,
	resp *waverpc.GetBalanceResponse) error {

	read := func() error {
		if r.server.vtxoStore != nil {
			err := r.fillVTXOBalances(ctx, resp)
			if err != nil {
				return err
			}
		}

		return r.fillArkChannelBalances(ctx, resp)
	}
	store := r.server.arkChannelStore
	if store == nil {
		return read()
	}

	return r.server.readBetweenMoves(ctx, store.ListNonTerminal, read)
}

// fillArkChannelBalances adds the wallet's channel money to resp. A channel
// that cannot be read is flagged rather than failing the request, because the
// rest of the wallet stays usable while the channel runtime starts.
func (r *RPCServer) fillArkChannelBalances(ctx context.Context,
	resp *waverpc.GetBalanceResponse) error {

	store := r.server.arkChannelStore
	if store == nil {
		return nil
	}
	resp.ArkChannelSat, resp.ArkChannelSpendableSat = 0, 0
	resp.ArkChannelIncomplete = false
	records, err := store.ListNonTerminal(ctx)
	if err != nil {
		return status.Errorf(codes.Internal, "fetch Ark channel "+
			"balance: %v", err)
	}
	addArkChannelFunds(
		ctx, r.server.log, resp, r.server.getArkChannelController(),
		records,
	)

	// A payout on its way is in neither the channel nor a VTXO. Without it,
	// the wallet would look empty for a moment.
	awaited, err := r.server.awaitedPayouts(ctx, records)
	if err != nil {
		return status.Errorf(codes.Internal, "fetch Ark channel "+
			"payouts: %v", err)
	}
	for _, record := range awaited {
		settlement := record.Snapshot.CooperativeClose
		resp.ArkChannelSat += int64(settlement.Proposal.ClientOutput)
	}

	return nil
}

// addArkChannelFunds sums the wallet's money across records into resp.
func addArkChannelFunds(ctx context.Context, log btclog.Logger,
	resp *waverpc.GetBalanceResponse, controller ArkChannelController,
	records []arkchannel.Record) {

	wallet := btcutil.Amount(
		resp.GetVtxoBalanceSat() + resp.GetVtxoPendingSat(),
	)
	for _, record := range records {
		if fundingUnnoticed(record.Snapshot, wallet) {
			source := record.Snapshot.Source
			resp.ArkChannelSat += int64(source.Amount)

			continue
		}
		if !channelHoldsWalletFunds(record.Snapshot) {
			continue
		}
		if controller == nil {
			resp.ArkChannelIncomplete = true

			continue
		}
		funds, err := controller.ClientFunds(record)
		if err != nil {
			id := record.Snapshot.Terms.ID
			log.DebugS(ctx, "Ark channel balance unread",
				btclog.Hex("channel_id", id[:]),
				slog.String("err", err.Error()),
			)
			resp.ArkChannelIncomplete = true

			continue
		}
		resp.ArkChannelSat += int64(funds.Total)
		resp.ArkChannelSpendableSat += int64(funds.Spendable)
	}
}
