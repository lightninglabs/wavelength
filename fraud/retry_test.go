package fraud

import (
	"testing"
	"time"

	"github.com/btcsuite/btclog/v2"
	"github.com/lightninglabs/wavelength/vtxo"
	fn "github.com/lightningnetwork/lnd/fn/v2"
	"github.com/stretchr/testify/require"
)

const (
	// testRetryBackoff keeps the retry tick fast in tests.
	testRetryBackoff = 10 * time.Millisecond

	// testMaxRetryBackoff caps the test retry delay.
	testMaxRetryBackoff = 20 * time.Millisecond

	// testQuietWindow spans several capped retry delays, long enough for
	// a retry that should not happen to show up.
	testQuietWindow = 10 * testMaxRetryBackoff
)

// newRetryWatcher starts a watcher with short retry delays.
func newRetryWatcher(t *testing.T, chainRef *fakeChainSourceRef,
	managerRef *fakeManagerRef) *WatcherActor {

	t.Helper()

	watcher := NewWatcherActor(WatcherConfig{
		ChainSource:     chainRef,
		VTXOManagerRef:  managerRef,
		Log:             fn.None[btclog.Logger](),
		RetryBackoff:    testRetryBackoff,
		MaxRetryBackoff: testMaxRetryBackoff,
	})
	t.Cleanup(watcher.Stop)

	return watcher
}

// TestWatcherRetriesFailedWatchRegistration verifies a descriptor whose spend
// watch failed to register on a chain source error is armed by a later retry
// and then escalates on an ancestor spend, even though the caller only Tells.
func TestWatcherRetriesFailedWatchRegistration(t *testing.T) {
	t.Parallel()

	treePath, source := testLeafTree(t, 90)
	target := testInput(91)

	chainRef := &fakeChainSourceRef{}
	chainRef.failNextRegisters(1)
	managerRef := &fakeManagerRef{}
	watcher := newRetryWatcher(t, chainRef, managerRef)

	err := TrackVTXOs(t.Context(), watcher.Ref(), []*vtxo.Descriptor{
		testDescriptor(target, treePath),
	})
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		return chainRef.spendWatchCount() == 2
	}, testTimeout, 5*time.Millisecond, "watch never armed")
	require.Equal(t, 3, chainRef.attempts())

	chainRef.emitSpend(t, source)

	require.Eventually(t, func() bool {
		return managerRef.requestCount() == 1
	}, testTimeout, 5*time.Millisecond)
	require.Equal(t, target, managerRef.lastRequest(t).Outpoint)

	// Armed descriptors leave the retry set.
	time.Sleep(testQuietWindow)
	require.Equal(t, 3, chainRef.attempts())
}

// TestWatcherRetriesFailedEscalation verifies a forced exit request that fails
// after an ancestor spend is asked again until the VTXO manager accepts it,
// and only until then.
func TestWatcherRetriesFailedEscalation(t *testing.T) {
	t.Parallel()

	treePath, source := testLeafTree(t, 100)
	target := testInput(101)

	chainRef := &fakeChainSourceRef{}
	managerRef := &fakeManagerRef{failAsks: 1}
	watcher := newRetryWatcher(t, chainRef, managerRef)

	_, err := watcher.Ref().Ask(t.Context(), &TrackVTXOsRequest{
		VTXOs: []*vtxo.Descriptor{testDescriptor(target, treePath)},
	}).Await(t.Context()).Unpack()
	require.NoError(t, err)

	chainRef.emitSpend(t, source)

	require.Eventually(t, func() bool {
		return managerRef.requestCount() == 2
	}, testTimeout, 5*time.Millisecond, "escalation never retried")
	require.Equal(t, target, managerRef.lastRequest(t).Outpoint)

	// The accepted request clears the target from the retry set.
	time.Sleep(testQuietWindow)
	require.Equal(t, 2, managerRef.requestCount())
}

// TestWatcherUntrackCancelsPendingRetry verifies Untrack drops a target from
// both retry sets, so no registration or escalation is retried for a VTXO the
// wallet no longer holds live.
func TestWatcherUntrackCancelsPendingRetry(t *testing.T) {
	t.Parallel()

	t.Run("registration", func(t *testing.T) {
		t.Parallel()

		treePath, _ := testLeafTree(t, 110)
		target := testInput(111)

		chainRef := &fakeChainSourceRef{}
		chainRef.failNextRegisters(1 << 20)
		watcher := newRetryWatcher(t, chainRef, &fakeManagerRef{})

		err := TrackVTXOs(
			t.Context(), watcher.Ref(), []*vtxo.Descriptor{
				testDescriptor(target, treePath),
			},
		)
		require.NoError(t, err)

		require.Eventually(t, func() bool {
			return chainRef.attempts() >= 3
		}, testTimeout, 5*time.Millisecond, "registration not retried")

		_, err = watcher.Ref().Ask(
			t.Context(), &UntrackRequest{TargetOutpoint: target},
		).Await(t.Context()).Unpack()
		require.NoError(t, err)

		attempts := chainRef.attempts()
		time.Sleep(testQuietWindow)
		require.Equal(t, attempts, chainRef.attempts())
	})

	t.Run("escalation", func(t *testing.T) {
		t.Parallel()

		treePath, source := testLeafTree(t, 120)
		target := testInput(121)

		chainRef := &fakeChainSourceRef{}
		managerRef := &fakeManagerRef{failAsks: 1 << 20}
		watcher := newRetryWatcher(t, chainRef, managerRef)

		_, err := watcher.Ref().Ask(t.Context(), &TrackVTXOsRequest{
			VTXOs: []*vtxo.Descriptor{
				testDescriptor(target, treePath),
			},
		}).Await(t.Context()).Unpack()
		require.NoError(t, err)

		chainRef.emitSpend(t, source)

		require.Eventually(t, func() bool {
			return managerRef.requestCount() >= 3
		}, testTimeout, 5*time.Millisecond, "escalation not retried")

		_, err = watcher.Ref().Ask(
			t.Context(), &UntrackRequest{TargetOutpoint: target},
		).Await(t.Context()).Unpack()
		require.NoError(t, err)

		requests := managerRef.requestCount()
		time.Sleep(testQuietWindow)
		require.Equal(t, requests, managerRef.requestCount())
	})
}
