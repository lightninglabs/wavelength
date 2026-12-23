package lnruntime

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/lightninglabs/wavelength/arkchannel"
	lndfunding "github.com/lightningnetwork/lnd/funding"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/lnwire"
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

// TestSmallHubBalanceClosesInArk proves a channel that sent only a few hundred
// satoshis settles in Ark. The operator refuses VTXOs that small, so the client
// tops the hub's payout up to the minimum.
func TestSmallHubBalanceClosesInArk(t *testing.T) {
	t.Parallel()

	const (
		paid  = btcutil.Amount(500)
		floor = btcutil.Amount(1_000)
	)
	var settled arkchannel.CooperativeCloseProposal
	settle := func(_ context.Context, _ arkchannel.ID, _ arkchannel.Terms,
		_ arkchannel.VTXOBinding, _ arkchannel.CooperativeCloseRequest,
		signed arkchannel.CooperativeClose) error {

		settled = signed.Proposal

		return nil
	}
	h := newInArkCloseHarness(
		t, lndfunding.PendingChanID{7, 1, 8, 5}, settle, nil,
	)
	policy := outputPolicy(
		func(p arkchannel.CooperativeCloseProposal) error {
			if p.HubOutput > 0 && p.HubOutput < floor {
				return errors.New("payout output below hub " +
					"policy")
			}

			return nil
		},
	)
	h.rejectOutputs.Store(&policy)
	payRuntimeInvoice(
		t, h.client, h.hub, lnwire.NewMSatFromSatoshis(paid),
		lntypes.Preimage{5, 0, 0},
	)

	// Without a floor the hub refuses the payout and the channel stays
	// open.
	_, err := h.clientClose.RequestCooperativeClose(t.Context(), h.id)
	require.ErrorContains(t, err, "payout output below hub policy")
	clientPhase, hubPhase := h.phases(t)
	require.Equal(t, arkchannel.PhaseActive, clientPhase)
	require.Equal(t, arkchannel.PhaseActive, hubPhase)

	h.outputFloor.Store(int64(floor))
	record, err := h.clientClose.RequestCooperativeClose(t.Context(), h.id)
	require.NoError(t, err)
	require.Equal(t, arkchannel.PhaseClosed, record.Snapshot.Phase)
	require.Equal(t, paid, settled.HubBalance)
	require.Equal(t, floor, settled.HubOutput)
	require.Equal(
		t, record.Snapshot.Source.Amount-floor, settled.ClientOutput,
	)
}

// TestHubSettlesBeforeRecordingClose verifies that the hub hands over what the
// client added to its payout before it records the close. A failure leaves the
// close pending. A retry repeats the handover, both after a restart of the hub
// and when the client asks again, and a closed channel never does.
func TestHubSettlesBeforeRecordingClose(t *testing.T) {
	t.Parallel()

	const (
		paid  = btcutil.Amount(500)
		floor = btcutil.Amount(1_000)
	)
	h := newInArkCloseHarness(
		t, lndfunding.PendingChanID{7, 1, 8, 6}, func(context.Context,
			arkchannel.ID, arkchannel.Terms, arkchannel.VTXOBinding,
			arkchannel.CooperativeCloseRequest,
			arkchannel.CooperativeClose) error {

			return nil
		}, nil,
	)
	h.outputFloor.Store(int64(floor))
	payRuntimeInvoice(
		t, h.client, h.hub, lnwire.NewMSatFromSatoshis(paid),
		lntypes.Preimage{5, 0, 1},
	)

	var (
		settled []btcutil.Amount
		txID    chainhash.Hash
	)
	h.hubSettled = func(_ context.Context, id arkchannel.ID,
		signed arkchannel.CooperativeClose) error {

		require.Equal(t, h.id, id)
		settled = append(settled, signed.Proposal.HubTopUp())
		txID = signed.TxID
		if len(settled) < 3 {
			return errors.New("store unavailable")
		}

		return nil
	}
	_, err := h.clientClose.RequestCooperativeClose(t.Context(), h.id)
	require.ErrorContains(t, err, "store unavailable")
	_, hubPhase := h.phases(t)
	require.Equal(t, arkchannel.PhaseCoopClosePublished, hubPhase)

	// This is the path that a hub takes after a restart.
	_, err = h.hubService.ResumeChannelAction(t.Context(), h.id)
	require.ErrorContains(t, err, "store unavailable")
	_, hubPhase = h.phases(t)
	require.Equal(t, arkchannel.PhaseCoopClosePublished, hubPhase)

	for range 2 {
		_, err = h.hubClose.HandlePublishCooperativeClose(
			t.Context(), h.id, txID,
		)
		require.NoError(t, err)
	}
	_, hubPhase = h.phases(t)
	require.Equal(t, arkchannel.PhaseClosed, hubPhase)
	topUp := floor - paid
	require.Equal(t, []btcutil.Amount{topUp, topUp, topUp}, settled)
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

// failFirstAbortPeer loses the client's first abort request before it reaches
// the hub, as when the hub is briefly unreachable after refusing to sign.
type failFirstAbortPeer struct {
	ProcessCooperativeClosePeer

	failed atomic.Bool
}

// wrap installs the peer in front of the harness's hub client.
func (p *failFirstAbortPeer) wrap(
	inner ProcessCooperativeClosePeer) ProcessCooperativeClosePeer {

	p.ProcessCooperativeClosePeer = inner

	return p
}

// AbortCooperativeClose fails once, then forwards.
func (p *failFirstAbortPeer) AbortCooperativeClose(ctx context.Context,
	id arkchannel.ID) error {

	if p.failed.CompareAndSwap(false, true) {
		return errors.New("hub unreachable")
	}

	return p.ProcessCooperativeClosePeer.AbortCooperativeClose(ctx, id)
}

// TestRefusedCloseAbortsOnReplayWithoutRestart proves a refused close whose
// first abort could not reach the hub is aborted by the next replay of the
// row's pending action. The replay is the one the resume owner issues, so
// the channel leaves CoopClosing with no user retry and no restart.
func TestRefusedCloseAbortsOnReplayWithoutRestart(t *testing.T) {
	t.Parallel()

	peer := &failFirstAbortPeer{}
	h := newInArkCloseHarness(
		t, lndfunding.PendingChanID{7, 1, 8, 2},
		func(context.Context, arkchannel.ID, arkchannel.Terms,
			arkchannel.VTXOBinding,
			arkchannel.CooperativeCloseRequest,
			arkchannel.CooperativeClose) error {

			return nil
		},
		peer.wrap,
	)
	reject := outputPolicy(func(arkchannel.CooperativeCloseProposal) error {
		return errors.New("payout output below hub policy")
	})
	h.rejectOutputs.Store(&reject)

	_, err := h.clientClose.RequestCooperativeClose(t.Context(), h.id)
	require.ErrorContains(t, err, "hub unreachable")
	clientPhase, _ := h.phases(t)
	require.Equal(t, arkchannel.PhaseCoopClosing, clientPhase)

	// The replay asks the hub again, gets the same refusal, and this time
	// the abort reaches it.
	_, err = h.clientService.ResumeChannelAction(t.Context(), h.id)
	require.ErrorContains(t, err, "payout output below hub policy")
	clientPhase, hubPhase := h.phases(t)
	require.Equal(t, arkchannel.PhaseActive, clientPhase)
	require.Equal(t, arkchannel.PhaseActive, hubPhase)
}
