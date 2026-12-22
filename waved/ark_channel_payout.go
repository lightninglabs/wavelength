package waved

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightninglabs/wavelength/arkchannel"
	"github.com/lightninglabs/wavelength/vtxo"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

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
