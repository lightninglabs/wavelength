package waved

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightninglabs/wavelength/arkchannel"
	"github.com/lightninglabs/wavelength/vtxo"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// ArkChannelPayout is the VTXO that the wallet gets back when a channel closes
// inside Ark.
type ArkChannelPayout struct {
	// Amount is the value of the VTXO. It is a little less than the
	// wallet's share if the close has to round a small hub payout up. The
	// hub returns that difference as credit.
	Amount btcutil.Amount

	// BatchExpiry is the height at which the VTXO expires. It is known only
	// for an open channel, and zero otherwise.
	BatchExpiry int32
}

// payouts returns what closing the wallet's channels now would give back.
func (m *arkChannelAutoManager) payouts(ctx context.Context) (
	[]ArkChannelPayout, error) {

	s := m.server
	mode, err := s.arkChannelStore.Mode(ctx)
	if err != nil || mode == arkchannel.ModeManual {
		return nil, err
	}
	records, err := m.records(ctx)
	if err != nil {
		return nil, err
	}
	awaited, err := s.awaitedPayouts(ctx, records)
	if err != nil {
		return nil, err
	}

	var payouts []ArkChannelPayout
	for _, record := range awaited {
		proposal := record.Snapshot.CooperativeClose.Proposal
		payouts = append(payouts, ArkChannelPayout{
			Amount: proposal.ClientOutput,
		})
	}
	for _, record := range records {
		snapshot := record.Snapshot
		payout := ArkChannelPayout{
			Amount: snapshot.Terms.Capacity +
				arkchannel.DefaultBackingFee,
		}
		switch {
		case snapshot.Phase == arkchannel.PhaseActive,
			snapshot.Phase == arkchannel.PhaseCoopClosing:

			payout, err = s.closeReturns(ctx, record)
			if err != nil {
				return nil, err
			}

		// Whether the channel opens or not, its money comes back. The
		// hub has none in it yet.
		default:
			took, err := channelTookCoins(snapshot)
			if err != nil {
				return nil, err
			}
			if !took {
				continue
			}
		}
		payouts = append(payouts, payout)
	}

	return payouts, nil
}

// closeReturns works out what a close of an open channel would give back.
func (s *Server) closeReturns(ctx context.Context, record arkchannel.Record) (
	ArkChannelPayout, error) {

	controller := s.getArkChannelController()
	if controller == nil {
		return ArkChannelPayout{}, status.Error(
			codes.Unavailable, "Ark channels are not ready",
		)
	}
	funds, err := controller.ClientFunds(record)
	if err != nil {
		return ArkChannelPayout{}, status.Errorf(codes.Unavailable,
			"read Ark channel balance: %v", err)
	}
	snapshot := record.Snapshot
	source, err := s.vtxoStore.GetVTXO(ctx, snapshot.Source.OutPoint)
	if err != nil {
		return ArkChannelPayout{}, fmt.Errorf("read channel source: %w",
			err)
	}
	request := arkchannel.CooperativeCloseRequest{
		HubOutputFloor: s.loadOperatorTerms().MinVTXOAmountFloor(),
	}
	topUp := request.TopUpHubOutput(
		source.Amount-funds.Total,
		source.Amount-snapshot.Terms.Capacity,
	)

	return ArkChannelPayout{
		Amount:      funds.Total - topUp,
		BatchExpiry: source.BatchExpiry,
	}, nil
}

// channelTookCoins reports whether a channel that does not work yet has the
// wallet's coins. Counting its payout next to coins that are still in the
// wallet would show the same money twice.
func channelTookCoins(s arkchannel.Snapshot) (bool, error) {
	switch s.Phase {
	case arkchannel.PhaseRequested, arkchannel.PhaseNegotiating,
		arkchannel.PhaseBackingReady, arkchannel.PhaseActivating,
		arkchannel.PhaseCancelling:

	default:
		return false, nil
	}

	switch {
	// The wallet has the coins back.
	case s.OORAborted:
		return false, nil

	case s.Source != nil:
		return true, nil

	// The mark is stored before the coins are reserved, so it does not say
	// where they are. A moment later the channel knows its source. If the
	// attempt died in between, that takes until the channel expires.
	case s.OORPreparationStarted:
		return false, status.Error(
			codes.Unavailable,
			"an Ark channel is still taking its coins",
		)

	default:
		return false, nil
	}
}

// awaitedPayouts returns the channels that are closed for good but whose payout
// has not reached the wallet yet. Closed channels stay in the store, so the
// search goes back only to the last payout that arrived.
func (s *Server) awaitedPayouts(ctx context.Context,
	records []arkchannel.Record) ([]arkchannel.Record, error) {

	var awaited []arkchannel.Record
	for _, record := range slices.Backward(records) {
		if !closedInArk(record.Snapshot) {
			continue
		}
		arrived, err := s.holdsOutputOf(
			ctx, record.Snapshot.CooperativeClose.TxID,
		)
		if err != nil {
			return nil, err
		}
		if arrived && record.Snapshot.Phase == arkchannel.PhaseClosed {
			break
		}
		if !arrived {
			awaited = append(awaited, record)
		}
	}

	return awaited, nil
}

// readBetweenMoves runs read, which sums the wallet's VTXOs and then its
// channel money. Money that moves between the two would be counted twice or not
// at all, so it runs read again until no channel changed and no payout arrived
// meanwhile.
func (s *Server) readBetweenMoves(ctx context.Context,
	list func(context.Context) ([]arkchannel.Record, error),
	read func() error) error {

	type position struct {
		id       arkchannel.ID
		revision uint64
	}
	positions := func() ([]position, error) {
		records, err := list(ctx)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "list Ark "+
				"channels: %v", err)
		}
		awaited, err := s.awaitedPayouts(ctx, records)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "fetch Ark "+
				"channel payouts: %v", err)
		}
		var found []position
		for _, record := range slices.Concat(records, awaited) {
			found = append(found, position{
				id:       record.Snapshot.Terms.ID,
				revision: record.Revision,
			})
		}

		return found, nil
	}

	before, err := positions()
	if err != nil {
		return err
	}
	for {
		if err := read(); err != nil {
			return err
		}
		after, err := positions()
		if err != nil || slices.Equal(before, after) {
			return err
		}
		before = after
	}
}

// closedInArk reports whether both sides signed an in-Ark close that still
// stands. A channel that went on chain instead has dropped its close.
func closedInArk(s arkchannel.Snapshot) bool {
	switch s.Phase {
	case arkchannel.PhaseCoopCloseSigned,
		arkchannel.PhaseCoopClosePublished, arkchannel.PhaseClosed:
		return s.CooperativeClose != nil

	default:
		return false
	}
}

// holdsOutputOf reports whether the wallet has an output of a close. The
// transaction pays at most one output to each side, and the wallet stores only
// its own.
func (s *Server) holdsOutputOf(ctx context.Context, txid chainhash.Hash) (bool,
	error) {

	for index := range uint32(2) {
		_, err := s.vtxoStore.GetVTXO(
			ctx, wire.OutPoint{
				Hash:  txid,
				Index: index,
			},
		)
		if err == nil {
			return true, nil
		}
		if !errors.Is(err, vtxo.ErrVTXONotFound) {
			return false, fmt.Errorf("look up close payout: %w",
				err)
		}
	}

	return false, nil
}
