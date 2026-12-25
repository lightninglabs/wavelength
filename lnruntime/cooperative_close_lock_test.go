package lnruntime

import (
	"context"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lightninglabs/wavelength/arkchannel"
	lndfunding "github.com/lightningnetwork/lnd/funding"
	"github.com/stretchr/testify/require"
)

// cooperativeCloseTestTimeout bounds each close step. Recovery and
// settlement revalidate the stored snapshot on every read. Under the race
// detector a loaded runner can take over ten seconds to reach the next
// synchronization point even while both goroutines are making progress.
const cooperativeCloseTestTimeout = time.Minute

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
	case <-time.After(cooperativeCloseTestTimeout):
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

		case <-time.After(cooperativeCloseTestTimeout):
			t.Fatal("cooperative close did not finish")
		}
	}
	require.Equal(t, 1, gate.callCount())
	clientPhase, hubPhase := h.phases(t)
	require.Equal(t, arkchannel.PhaseClosed, clientPhase)
	require.Equal(t, arkchannel.PhaseClosed, hubPhase)
}

// TestCooperativeCloseLockHonorsContext checks that a caller queued behind a
// long close action gives up at its own deadline, and that its departure
// neither frees the lock the holder still has nor leaks the channel's entry.
// The bubble also proves the wait is durable: virtual time could not reach the
// deadline if the waiter were blocked on a mutex.
func TestCooperativeCloseLockHonorsContext(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		const hold = time.Hour

		var locks cooperativeCloseOperationLock
		id, other := arkchannel.ID{1}, arkchannel.ID{2}

		start := time.Now()
		unlock, err := locks.lock(t.Context(), id)
		require.NoError(t, err)
		time.AfterFunc(hold, unlock)

		// The waiter leaves at its deadline, well before the release.
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		_, err = locks.lock(ctx, id)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Equal(t, time.Minute, time.Since(start))

		// Another channel's lock is free all along.
		unlockOther, err := locks.lock(t.Context(), other)
		require.NoError(t, err)
		unlockOther()
		require.Equal(t, time.Minute, time.Since(start))

		// The holder still excludes the next caller, which gets the
		// lock only once the holder lets go.
		unlock, err = locks.lock(t.Context(), id)
		require.NoError(t, err)
		require.Equal(t, hold, time.Since(start))

		// The first holder's release hands over the lock before it
		// drops its reference, so let it finish before reading the map.
		unlock()
		synctest.Wait()
		require.Empty(t, locks.locks)
	})
}
