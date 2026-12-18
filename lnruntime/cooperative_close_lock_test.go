package lnruntime

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/lightninglabs/wavelength/arkchannel"
	lndfunding "github.com/lightningnetwork/lnd/funding"
	"github.com/stretchr/testify/require"
)

// closeLockTestTimeout bounds each wait for a close step. One close
// re-validates the stored snapshot on every read, which costs about two
// seconds of CPU under the race detector, so a fixed ten seconds fails on a
// loaded runner while both goroutines are still making progress.
const closeLockTestTimeout = time.Minute

// gatedCompletePeer holds the first hub completion until released and counts
// every completion request.
type gatedCompletePeer struct {
	ProcessCooperativeClosePeer

	entered chan struct{}
	release chan struct{}

	mu    sync.Mutex
	calls int
}

// CompleteCooperativeClose blocks the first request at the hub boundary.
func (p *gatedCompletePeer) CompleteCooperativeClose(ctx context.Context,
	id arkchannel.ID, terms arkchannel.Terms, source arkchannel.VTXOBinding,
	request arkchannel.CooperativeCloseRequest,
	proposal arkchannel.CooperativeCloseProposal) (
	arkchannel.CooperativeClose, error) {

	p.mu.Lock()
	p.calls++
	first := p.calls == 1
	p.mu.Unlock()
	if first {
		close(p.entered)
		select {
		case <-p.release:
		case <-ctx.Done():
			return arkchannel.CooperativeClose{}, ctx.Err()
		}
	}

	return p.ProcessCooperativeClosePeer.CompleteCooperativeClose(
		ctx, id, terms, source, request, proposal,
	)
}

// callCount returns the number of hub completion requests.
func (p *gatedCompletePeer) callCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()

	return p.calls
}

// TestCooperativeCloseResumeWaitsForRunningClose proves a resume worker that
// derives the same negotiation as a running user close waits for it, then
// sees the row has moved on, instead of running the close a second time
// beside it. Two concurrent runs can end with one aborting while the other
// gets the hub to sign.
func TestCooperativeCloseResumeWaitsForRunningClose(t *testing.T) {
	t.Parallel()

	gate := &gatedCompletePeer{
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	settle := func(context.Context, arkchannel.ID, arkchannel.Terms,
		arkchannel.VTXOBinding, arkchannel.CooperativeCloseRequest,
		arkchannel.CooperativeClose) error {

		return nil
	}
	h := newInArkCloseHarness(
		t, lndfunding.PendingChanID{7, 1, 7, 1}, settle,
		func(
			peer ProcessCooperativeClosePeer,
		) ProcessCooperativeClosePeer {

			gate.ProcessCooperativeClosePeer = peer

			return gate
		},
	)

	userDone := make(chan error, 1)
	go func() {
		_, err := h.clientClose.RequestCooperativeClose(
			t.Context(), h.id,
		)
		userDone <- err
	}()
	select {
	case <-gate.entered:
	case <-time.After(closeLockTestTimeout):
		t.Fatal("user close never reached the hub")
	}

	// The startup resume worker now replays the same CoopClosing row.
	workerDone := make(chan error, 1)
	go func() {
		_, err := h.clientService.ResumeChannelAction(t.Context(), h.id)
		workerDone <- err
	}()

	// Give an unlocked worker time to reach the hub beside the user call.
	// A worker that waits for the lock never gets there.
	require.Never(t, func() bool {
		return gate.callCount() > 1
	}, time.Second, 10*time.Millisecond)
	close(gate.release)

	for _, done := range []chan error{userDone, workerDone} {
		select {
		case err := <-done:
			require.NoError(t, err)

		case <-time.After(closeLockTestTimeout):
			t.Fatal("cooperative close did not finish")
		}
	}
	require.Equal(t, 1, gate.callCount())
	clientPhase, hubPhase := h.phases(t)
	require.Equal(t, arkchannel.PhaseClosed, clientPhase)
	require.Equal(t, arkchannel.PhaseClosed, hubPhase)
}
