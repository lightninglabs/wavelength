package chainsource

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightninglabs/wavelength/baselib/actor"
	"github.com/lightningnetwork/lnd/fn/v2"
	"github.com/stretchr/testify/require"
)

const (
	// testReconnectBackoff keeps re-registration fast in tests.
	testReconnectBackoff = 10 * time.Millisecond

	// testMaxReconnectBackoff caps the test re-registration delay.
	testMaxReconnectBackoff = 20 * time.Millisecond
)

// errBackendDown is returned by reregisterBackend for rejected registrations.
var errBackendDown = errors.New("backend unavailable")

// watchStream is one conf or spend registration handed out by
// reregisterBackend, with the parameters it was registered under.
type watchStream struct {
	spend     chan *SpendDetail
	confirmed chan *TxConfirmation
	reorged   chan uint64
	done      chan struct{}
	cancelled atomic.Bool

	outpoint     *wire.OutPoint
	txid         *chainhash.Hash
	heightHint   uint32
	targetConfs  uint32
	includeBlock bool
}

// reregisterBackend gives every conf and spend registration its own stream so
// a test can close one and observe its replacement.
type reregisterBackend struct {
	*mockBackend

	streams chan *watchStream
	calls   atomic.Int32

	mu sync.Mutex

	// failures is the number of upcoming registrations to reject.
	failures int

	// holdUntilCancel parks a registration until its context ends and then
	// completes it anyway, like a backend that finishes a registration its
	// caller already abandoned. Each parked call is announced on held.
	holdUntilCancel bool
	held            chan struct{}
}

// newReregisterBackend creates a backend whose registrations all succeed.
func newReregisterBackend() *reregisterBackend {
	return &reregisterBackend{
		mockBackend: newMockBackend(),
		streams:     make(chan *watchStream, 10),
		held:        make(chan struct{}, 10),
	}
}

// failNext makes the next n registrations fail.
func (b *reregisterBackend) failNext(n int) {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.failures = n
}

// holdNext makes later registrations complete only after their context ends.
func (b *reregisterBackend) holdNext() {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.holdUntilCancel = true
}

// open records a registration attempt and returns a fresh stream unless the
// attempt is set to fail.
func (b *reregisterBackend) open(ctx context.Context, s *watchStream) (
	*watchStream, error) {

	b.calls.Add(1)

	b.mu.Lock()
	fail := b.failures > 0
	if fail {
		b.failures--
	}
	hold := b.holdUntilCancel
	b.mu.Unlock()

	if fail {
		return nil, errBackendDown
	}
	if hold {
		b.held <- struct{}{}
		<-ctx.Done()
	}

	s.spend = make(chan *SpendDetail, 1)
	s.confirmed = make(chan *TxConfirmation, 1)
	s.reorged = make(chan uint64, 1)
	s.done = make(chan struct{}, 1)
	b.streams <- s

	return s, nil
}

// RegisterSpend opens a new spend stream.
func (b *reregisterBackend) RegisterSpend(ctx context.Context,
	outpoint *wire.OutPoint, _ []byte, heightHint uint32) (
	*SpendRegistration, error) {

	s, err := b.open(ctx, &watchStream{
		outpoint:   outpoint,
		heightHint: heightHint,
	})
	if err != nil {
		return nil, err
	}

	return &SpendRegistration{
		Spend:   s.spend,
		Reorged: s.reorged,
		Done:    s.done,
		Cancel: func() {
			s.cancelled.Store(true)
		},
	}, nil
}

// RegisterConf opens a new confirmation stream.
func (b *reregisterBackend) RegisterConf(ctx context.Context,
	txid *chainhash.Hash, _ []byte, numConfs uint32, heightHint uint32,
	includeBlock bool) (*ConfRegistration, error) {

	s, err := b.open(ctx, &watchStream{
		txid:         txid,
		heightHint:   heightHint,
		targetConfs:  numConfs,
		includeBlock: includeBlock,
	})
	if err != nil {
		return nil, err
	}

	return &ConfRegistration{
		Confirmed: s.confirmed,
		Reorged:   s.reorged,
		Done:      s.done,
		Cancel: func() {
			s.cancelled.Store(true)
		},
	}, nil
}

// nextStream waits for the next successful registration.
func (b *reregisterBackend) nextStream(t *testing.T) *watchStream {
	t.Helper()

	select {
	case s := <-b.streams:
		return s

	case <-time.After(awaitTimeout):
		t.Fatalf("timed out waiting for a registration")
	}

	return nil
}

// assertNoNewCalls fails if any registration is attempted within a window
// several times the maximum backoff.
func (b *reregisterBackend) assertNoNewCalls(t *testing.T) {
	t.Helper()

	calls := b.calls.Load()
	time.Sleep(10 * testMaxReconnectBackoff)
	require.Equal(t, calls, b.calls.Load(), "watch registered again")
}

// testSpend builds a spend of outpoint confirmed at height.
func testSpend(outpoint wire.OutPoint, height int32) *SpendDetail {
	tx := wire.NewMsgTx(2)
	txid := tx.TxHash()

	return &SpendDetail{
		SpentOutPoint:  &outpoint,
		SpenderTxHash:  &txid,
		SpendingTx:     tx,
		SpendingHeight: height,
	}
}

// TestSpendActorReregistersClosedStream proves an actor-mode spend watch whose
// backend stream closes registers the same watch again, retrying a failed
// attempt, and delivers the spend through the replacement.
func TestSpendActorReregistersClosedStream(t *testing.T) {
	t.Parallel()

	backend := newReregisterBackend()
	spendActor := NewSpendActor(SpendActorConfig{
		Backend:             backend,
		ReconnectBackoff:    testReconnectBackoff,
		MaxReconnectBackoff: testMaxReconnectBackoff,
	})
	defer spendActor.Stop()

	outpoint := wire.OutPoint{Hash: chainhash.Hash{0x01}, Index: 1}
	notifier := actor.NewChannelTellOnlyRef[SpendEvent]("spend-notify", 10)
	result := spendActor.Receive(t.Context(), &RegisterSpendRequest{
		CallerID:   "test-spend-rereg",
		Outpoint:   &outpoint,
		PkScript:   []byte{0x00, 0x14},
		HeightHint: 100,
		NotifyActor: fn.Some(
			actor.TellOnlyRef[SpendEvent](notifier),
		),
	})
	require.NoError(t, result.Err())
	first := backend.nextStream(t)

	// The backend drops the stream and rejects the first attempt to
	// restore it.
	backend.failNext(1)
	close(first.spend)

	second := backend.nextStream(t)
	require.True(t, first.cancelled.Load())
	require.EqualValues(t, 3, backend.calls.Load())
	require.Equal(t, outpoint, *second.outpoint)
	require.EqualValues(t, 100, second.heightHint)

	second.spend <- testSpend(outpoint, 105)

	event, ok := notifier.AwaitMessage(awaitTimeout)
	require.True(t, ok, "spend not delivered after re-registration")
	require.Equal(t, outpoint, event.Outpoint)
	require.EqualValues(t, 105, event.SpendingHeight)
}

// TestConfActorReregistersClosedStream proves a reorg-aware actor-mode
// confirmation watch whose backend stream closes registers the same watch
// again and delivers the confirmation and finality through the replacement.
func TestConfActorReregistersClosedStream(t *testing.T) {
	t.Parallel()

	backend := newReregisterBackend()
	confActor := NewConfActor(ConfActorConfig{
		Backend:             backend,
		ReconnectBackoff:    testReconnectBackoff,
		MaxReconnectBackoff: testMaxReconnectBackoff,
	})
	defer confActor.Stop()

	txid := chainhash.Hash{0x02}
	confNotifier := actor.NewChannelTellOnlyRef[ConfirmationEvent](
		"conf-notify", 10,
	)
	doneNotifier := actor.NewChannelTellOnlyRef[ConfDoneEvent](
		"conf-done", 10,
	)
	result := confActor.Receive(t.Context(), &RegisterConfRequest{
		CallerID:     "test-conf-rereg",
		Txid:         &txid,
		PkScript:     []byte{0x00, 0x14},
		TargetConfs:  3,
		HeightHint:   200,
		IncludeBlock: true,
		NotifyActor: fn.Some(
			actor.TellOnlyRef[ConfirmationEvent](confNotifier),
		),
		NotifyDone: fn.Some(
			actor.TellOnlyRef[ConfDoneEvent](doneNotifier),
		),
	})
	require.NoError(t, result.Err())
	first := backend.nextStream(t)

	close(first.confirmed)

	second := backend.nextStream(t)
	require.True(t, first.cancelled.Load())
	require.Equal(t, txid, *second.txid)
	require.EqualValues(t, 3, second.targetConfs)
	require.EqualValues(t, 200, second.heightHint)
	require.True(t, second.includeBlock)

	blockHash := chainhash.Hash{0xaa}
	second.confirmed <- &TxConfirmation{
		BlockHash:   &blockHash,
		BlockHeight: 205,
	}

	event, ok := confNotifier.AwaitMessage(awaitTimeout)
	require.True(t, ok, "confirmation not delivered after re-registration")
	require.Equal(t, txid, event.Txid)
	require.EqualValues(t, 205, event.BlockHeight)

	second.done <- struct{}{}

	done, ok := doneNotifier.AwaitMessage(awaitTimeout)
	require.True(t, ok, "done not delivered after re-registration")
	require.Equal(t, txid, done.Txid)
}

// TestSpendActorDeliversDoneQueuedBeforeClose proves a stream that queues Done
// and then closes, as the backend forwarders do once a spend is final, ends
// the watch with that Done instead of registering it again.
func TestSpendActorDeliversDoneQueuedBeforeClose(t *testing.T) {
	t.Parallel()

	// Go picks randomly among ready channels, so repeat the race. The
	// unbuffered spend notifier holds the actor in its Tell until Done is
	// queued and the stream closed, so both are ready at its next select.
	for range 20 {
		backend := newReregisterBackend()
		spendActor := NewSpendActor(SpendActorConfig{
			Backend:             backend,
			ReconnectBackoff:    testReconnectBackoff,
			MaxReconnectBackoff: testMaxReconnectBackoff,
		})

		outpoint := wire.OutPoint{Hash: chainhash.Hash{0x03}}
		spendNotifier := actor.NewChannelTellOnlyRef[SpendEvent](
			"spend-notify", 0,
		)
		doneNotifier := actor.NewChannelTellOnlyRef[SpendDoneEvent](
			"spend-done", 10,
		)
		result := spendActor.Receive(t.Context(), &RegisterSpendRequest{
			CallerID: "test-spend-done-close",
			Outpoint: &outpoint,
			PkScript: []byte{0x00, 0x14},
			NotifyActor: fn.Some(
				actor.TellOnlyRef[SpendEvent](spendNotifier),
			),
			NotifyDone: fn.Some(
				actor.TellOnlyRef[SpendDoneEvent](doneNotifier),
			),
		})
		require.NoError(t, result.Err())
		stream := backend.nextStream(t)

		stream.spend <- testSpend(outpoint, 110)
		require.Eventually(t, func() bool {
			return len(stream.spend) == 0
		}, awaitTimeout, time.Millisecond)

		stream.done <- struct{}{}
		close(stream.done)
		close(stream.reorged)
		close(stream.spend)

		_, ok := spendNotifier.AwaitMessage(awaitTimeout)
		require.True(t, ok, "spend not delivered")

		_, ok = doneNotifier.AwaitMessage(awaitTimeout)
		require.True(t, ok, "queued done not delivered")

		spendActor.Stop()
		require.EqualValues(t, 1, backend.calls.Load())
	}
}

// TestChainSourceActorUnregisterStopsReregistration proves a watch the
// subscriber unregistered while a re-registration was in flight is not armed
// again: the late registration is cancelled and no attempt follows.
func TestChainSourceActorUnregisterStopsReregistration(t *testing.T) {
	t.Parallel()

	backend := newReregisterBackend()
	system := actor.NewActorSystem()
	defer func() {
		_ = system.Shutdown(t.Context())
	}()

	chainSource := NewChainSourceActor(ChainSourceConfig{
		Backend: backend,
		System:  system,
	})
	ref := ChainSourceKey.Spawn(
		system, "chainsource-unreg-rereg", chainSource,
	)

	// Spawn the watch under the key the chain source registers it with,
	// using short backoffs, so Unregister finds and stops it.
	const callerID = "test-unreg-rereg"
	outpoint := wire.OutPoint{Hash: chainhash.Hash{0x04}}
	pkScript := []byte{0x00, 0x14}
	keyPart, err := outpointOrScriptKey(&outpoint, pkScript)
	require.NoError(t, err)

	spendActor := NewSpendActor(SpendActorConfig{
		Backend:             backend,
		ReconnectBackoff:    testReconnectBackoff,
		MaxReconnectBackoff: testMaxReconnectBackoff,
	})
	spendRef := spendActorServiceKey(callerID, keyPart).Spawn(
		system, "spend."+callerID+"."+keyPart, spendActor,
	)

	ctx := t.Context()
	notifier := actor.NewChannelTellOnlyRef[SpendEvent]("spend-notify", 10)
	_, err = spendRef.Ask(ctx, &RegisterSpendRequest{
		CallerID: callerID,
		Outpoint: &outpoint,
		PkScript: pkScript,
		NotifyActor: fn.Some(
			actor.TellOnlyRef[SpendEvent](notifier),
		),
	}).Await(ctx).Unpack()
	require.NoError(t, err)
	first := backend.nextStream(t)

	// Close the stream and park the re-registration in the backend.
	backend.holdNext()
	close(first.spend)

	select {
	case <-backend.held:
	case <-time.After(awaitTimeout):
		t.Fatalf("closed stream was not re-registered")
	}

	_, err = ref.Ask(ctx, &UnregisterSpendRequest{
		CallerID: callerID,
		Outpoint: &outpoint,
		PkScript: pkScript,
	}).Await(ctx).Unpack()
	require.NoError(t, err)

	// The backend completes the parked registration once the watch's
	// context ends. The watch must cancel it rather than keep it.
	late := backend.nextStream(t)
	require.Eventually(
		t, late.cancelled.Load, awaitTimeout, 10*time.Millisecond,
		"late registration was kept",
	)
	backend.assertNoNewCalls(t)
}

// TestConfActorStopEndsReregistration proves shutdown stops a watch that is
// still retrying a registration the backend keeps rejecting.
func TestConfActorStopEndsReregistration(t *testing.T) {
	t.Parallel()

	backend := newReregisterBackend()
	confActor := NewConfActor(ConfActorConfig{
		Backend:             backend,
		ReconnectBackoff:    testReconnectBackoff,
		MaxReconnectBackoff: testMaxReconnectBackoff,
	})

	txid := chainhash.Hash{0x05}
	notifier := actor.NewChannelTellOnlyRef[ConfirmationEvent](
		"conf-notify", 10,
	)
	result := confActor.Receive(t.Context(), &RegisterConfRequest{
		CallerID:    "test-conf-stop-rereg",
		Txid:        &txid,
		PkScript:    []byte{0x00, 0x14},
		TargetConfs: 1,
		NotifyActor: fn.Some(
			actor.TellOnlyRef[ConfirmationEvent](notifier),
		),
	})
	require.NoError(t, result.Err())
	first := backend.nextStream(t)

	backend.failNext(1 << 20)
	close(first.confirmed)

	require.Eventually(t, func() bool {
		return backend.calls.Load() >= 3
	}, awaitTimeout, 5*time.Millisecond, "watch did not retry")

	stopped := make(chan struct{})
	go func() {
		confActor.Stop()
		close(stopped)
	}()

	select {
	case <-stopped:
	case <-time.After(awaitTimeout):
		t.Fatalf("stop did not end the retries")
	}

	backend.assertNoNewCalls(t)
}
