package lnruntime

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/lightninglabs/wavelength/arkchannel"
	lndfunding "github.com/lightningnetwork/lnd/funding"
	"github.com/stretchr/testify/require"
)

// TestHubRejectionAbortsCooperativeClose proves a definitive hub refusal to
// sign aborts the close on both endpoints and releases both links, instead of
// leaving the channel quiesced while every resume repeats the refusal.
func TestHubRejectionAbortsCooperativeClose(t *testing.T) {
	t.Parallel()

	settle := func(context.Context, arkchannel.ID, arkchannel.Terms,
		arkchannel.VTXOBinding, arkchannel.CooperativeCloseRequest,
		arkchannel.CooperativeClose) error {

		return nil
	}
	h := newInArkCloseHarness(
		t, lndfunding.PendingChanID{7, 1, 8, 1}, settle, nil,
	)
	reject := outputPolicy(func(arkchannel.CooperativeCloseProposal) error {
		return errors.New("payout output below hub policy")
	})
	h.rejectOutputs.Store(&reject)

	_, err := h.clientClose.RequestCooperativeClose(t.Context(), h.id)
	require.ErrorContains(t, err, "payout output below hub policy")
	clientPhase, hubPhase := h.phases(t)
	require.Equal(t, arkchannel.PhaseActive, clientPhase)
	require.Equal(t, arkchannel.PhaseActive, hubPhase)
	for _, store := range []interface {
		Get(context.Context, arkchannel.ID) (arkchannel.Record, error)
	}{h.clientStore, h.hubStore} {
		record, err := store.Get(t.Context(), h.id)
		require.NoError(t, err)
		require.Nil(t, record.Snapshot.CooperativeCloseRequest)
		require.Nil(t, record.Snapshot.CooperativeClose)
	}

	// Once the policy accepts the payout, a new close quiesces the
	// released links again and settles.
	h.rejectOutputs.Store(nil)
	record, err := h.clientClose.RequestCooperativeClose(t.Context(), h.id)
	require.NoError(t, err)
	require.Equal(t, arkchannel.PhaseClosed, record.Snapshot.Phase)
}

// replayAfterSignPeer loses the first hub authorization reply and counts
// abort requests.
type replayAfterSignPeer struct {
	ProcessCooperativeClosePeer

	lost   atomic.Bool
	aborts atomic.Int32
}

// wrap installs the peer in front of the harness's hub client.
func (p *replayAfterSignPeer) wrap(
	inner ProcessCooperativeClosePeer) ProcessCooperativeClosePeer {

	p.ProcessCooperativeClosePeer = inner

	return p
}

// CompleteCooperativeClose loses the reply after the hub stored it once.
func (p *replayAfterSignPeer) CompleteCooperativeClose(ctx context.Context,
	id arkchannel.ID, terms arkchannel.Terms, source arkchannel.VTXOBinding,
	request arkchannel.CooperativeCloseRequest,
	proposal arkchannel.CooperativeCloseProposal) (
	arkchannel.CooperativeClose, error) {

	inner := p.ProcessCooperativeClosePeer
	settlement, err := inner.CompleteCooperativeClose(
		ctx, id, terms, source, request, proposal,
	)
	if err == nil && p.lost.CompareAndSwap(false, true) {
		return arkchannel.CooperativeClose{}, errors.New("lost " +
			"complete response")
	}

	return settlement, err
}

// AbortCooperativeClose counts abort requests before forwarding them.
func (p *replayAfterSignPeer) AbortCooperativeClose(ctx context.Context,
	id arkchannel.ID) error {

	p.aborts.Add(1)

	return p.ProcessCooperativeClosePeer.AbortCooperativeClose(ctx, id)
}

// TestSignedCloseDeliveryFailureIsNotDefinitive proves a hub that already
// signed and stored a close does not report a later delivery check failure
// as a definitive rejection. The client keeps the signed close and replays it
// once the check passes, instead of asking for an abort the hub must refuse.
func TestSignedCloseDeliveryFailureIsNotDefinitive(t *testing.T) {
	t.Parallel()

	settle := func(context.Context, arkchannel.ID, arkchannel.Terms,
		arkchannel.VTXOBinding, arkchannel.CooperativeCloseRequest,
		arkchannel.CooperativeClose) error {

		return nil
	}
	peer := &replayAfterSignPeer{}
	h := newInArkCloseHarness(
		t, lndfunding.PendingChanID{7, 1, 8, 2}, settle, peer.wrap,
	)

	_, err := h.clientClose.RequestCooperativeClose(t.Context(), h.id)
	require.ErrorContains(t, err, "lost complete response")
	hub, err := h.hubStore.Get(t.Context(), h.id)
	require.NoError(t, err)
	require.NotNil(t, hub.Snapshot.CooperativeClose)

	h.rejectHubDelivery.Store(true)
	_, err = h.clientClose.RequestCooperativeClose(t.Context(), h.id)
	require.ErrorContains(t, err, "no longer wallet owned")
	require.Zero(t, peer.aborts.Load())
	clientPhase, _ := h.phases(t)
	require.Equal(t, arkchannel.PhaseCoopClosing, clientPhase)

	h.rejectHubDelivery.Store(false)
	record, err := h.clientClose.RequestCooperativeClose(t.Context(), h.id)
	require.NoError(t, err)
	require.Equal(t, arkchannel.PhaseClosed, record.Snapshot.Phase)
}
