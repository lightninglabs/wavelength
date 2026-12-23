package lnruntime

import (
	"context"
	"fmt"
	"testing"

	"github.com/lightninglabs/wavelength/arkchannel"
	lndfunding "github.com/lightningnetwork/lnd/funding"
	"github.com/stretchr/testify/require"
)

// TestFailedCloseOORFallsBackToForceClose proves a signed cooperative close
// whose OOR failed before its point of no return hands the channel to force
// close at once, instead of replaying the failed session until the source
// batch nears expiry.
func TestFailedCloseOORFallsBackToForceClose(t *testing.T) {
	t.Parallel()

	settles := 0
	settle := func(context.Context, arkchannel.ID, arkchannel.Terms,
		arkchannel.VTXOBinding, arkchannel.CooperativeCloseRequest,
		arkchannel.CooperativeClose) error {

		settles++

		return fmt.Errorf("%w: operator rejected the checkpoint",
			arkchannel.ErrCooperativeCloseFailedPrePONR)
	}
	h := newInArkCloseHarness(
		t, lndfunding.PendingChanID{7, 1, 5, 1}, settle, nil,
	)

	record, err := h.clientClose.RequestCooperativeClose(
		t.Context(), h.id,
	)
	require.NoError(t, err)
	require.Equal(t, 1, settles)
	require.Equal(t, arkchannel.PhaseMaterializing, record.Snapshot.Phase)
	require.NotNil(t, record.Snapshot.CooperativeClose)
	require.EqualValues(t, 1, h.published.Load())

	// The hub keeps its signed authorization and leaves CoopCloseSigned
	// only on chain evidence of the backing.
	clientPhase, hubPhase := h.phases(t)
	require.Equal(t, arkchannel.PhaseMaterializing, clientPhase)
	require.Equal(t, arkchannel.PhaseCoopCloseSigned, hubPhase)

	// A replay resumes the force close and never retries the session.
	_, err = h.clientService.ResumeChannelAction(t.Context(), h.id)
	require.NoError(t, err)
	require.Equal(t, 1, settles)
	require.EqualValues(t, 2, h.published.Load())
}

// TestPostPONRCloseFailureKeepsSignedClose proves a close OOR that failed
// after its point of no return is not treated as unspent.
func TestPostPONRCloseFailureKeepsSignedClose(t *testing.T) {
	t.Parallel()

	settle := func(context.Context, arkchannel.ID, arkchannel.Terms,
		arkchannel.VTXOBinding, arkchannel.CooperativeCloseRequest,
		arkchannel.CooperativeClose) error {

		return fmt.Errorf("cooperative close OOR failed: finalize " +
			"rejected")
	}
	h := newInArkCloseHarness(
		t, lndfunding.PendingChanID{7, 1, 5, 2}, settle, nil,
	)

	_, err := h.clientClose.RequestCooperativeClose(t.Context(), h.id)
	require.ErrorContains(t, err, "finalize rejected")
	clientPhase, hubPhase := h.phases(t)
	require.Equal(t, arkchannel.PhaseCoopCloseSigned, clientPhase)
	require.Equal(t, arkchannel.PhaseCoopCloseSigned, hubPhase)
	require.Zero(t, h.published.Load())
}
