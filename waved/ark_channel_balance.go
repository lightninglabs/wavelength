package waved

import (
	"context"
	"fmt"
	"log/slog"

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
// in-Ark close finalizes, the payout is a wallet VTXO again.
func channelHoldsWalletFunds(s arkchannel.Snapshot) bool {
	switch s.Phase {
	case arkchannel.PhaseBackingReady:
		return s.OORFinalized

	case arkchannel.PhaseActivating, arkchannel.PhaseActive,
		arkchannel.PhaseCoopClosing, arkchannel.PhaseCoopCloseSigned,
		arkchannel.PhaseMaterializing, arkchannel.PhaseOnChain:
		return true

	default:
		return false
	}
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
	records, err := store.ListNonTerminal(ctx)
	if err != nil {
		return status.Errorf(codes.Internal, "fetch Ark channel "+
			"balance: %v", err)
	}
	addArkChannelFunds(
		ctx, r.server.log, resp, r.server.getArkChannelController(),
		records,
	)

	return nil
}

// addArkChannelFunds sums the wallet's money across records into resp.
func addArkChannelFunds(ctx context.Context, log btclog.Logger,
	resp *waverpc.GetBalanceResponse, controller ArkChannelController,
	records []arkchannel.Record) {

	for _, record := range records {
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
