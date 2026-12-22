package channelruntime

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightninglabs/wavelength/arkchannel"
	"github.com/lightningnetwork/lnd/clock"
	"github.com/stretchr/testify/require"
)

// TestResumeOwnerDrivesCommittedFundingOOR proves a funding OOR that
// finalizes after its caller gave up still reaches OORFinalized and recovery
// preparation. No resume worker is running for the row, as when a PromoteVTXO
// call timed out inside waitForTerminal on a daemon that has not restarted.
// The first replay returns without a result, so its worker exits and only the
// owner's next scan, not the worker's own retry loop, can run the commit
// again.
func TestResumeOwnerDrivesCommittedFundingOOR(t *testing.T) {
	t.Parallel()

	raw, coordinator := testArkChannelResumeStore(t, t.TempDir())
	t.Cleanup(func() { require.NoError(t, raw.Close()) })
	terms := persistBackingReadyChannel(t, coordinator)

	var (
		service   *arkchannel.Service
		finalized atomic.Bool
		commits   atomic.Int32
		recovered = make(chan struct{}, 1)
	)
	executor := arkChannelResumeExecutor(func(ctx context.Context,
		id arkchannel.ID, action arkchannel.Action) error {

		switch action := action.(type) {
		case *arkchannel.CommitOOR:
			commits.Add(1)

			// The first replay finds the session still pending and
			// returns cleanly, so its worker exits.
			if !finalized.Load() {
				return nil
			}
			_, err := service.ApplyLocalEvent(
				ctx, id, &arkchannel.OORFinalized{
					SessionID: action.Source.OORSessionID,
				},
			)

			return err

		case *arkchannel.PrepareRecovery:
			signalReplay(recovered)

			return nil

		default:
			return errors.New("unexpected action")
		}
	})
	var err error
	service, err = arkchannel.NewService(
		arkchannel.PartyClient, coordinator, arkchannel.ActionHandlers{
			Execute: executor,
		},
	)
	require.NoError(t, err)

	controller := testArkChannelResumeController(t)
	controller.coordinator = coordinator
	testClock := clock.NewTestClock(time.Now())
	controller.cfg.Clock = testClock
	controller.StartLifecycleWorker(func(ctx context.Context) {
		controller.RunResumeOwner(ctx, service, nil)
	})

	require.Eventually(t, func() bool {
		return commits.Load() == 1
	}, 10*time.Second, time.Millisecond)

	// Once the operator finalizes, the next scan re-arms the row and the
	// replay records the fact, with no retry or restart.
	finalized.Store(true)
	require.Eventually(t, func() bool {
		testClock.SetTime(testClock.Now().Add(DefaultScanInterval))

		select {
		case <-recovered:
			return true

		default:
			return false
		}
	}, 10*time.Second, 5*time.Millisecond)
	record, err := coordinator.Get(t.Context(), terms.ID)
	require.NoError(t, err)
	require.True(t, record.Snapshot.OORFinalized)
}

// TestResumeOwnerDrivesActivatingChannel proves an Activating row whose
// original call ended is replayed without a retry or restart. Both the funder's
// activation barrier and the peer's own link check run from this
// action, so one stalled endpoint cannot leave the pair short of Active.
func TestResumeOwnerDrivesActivatingChannel(t *testing.T) {
	t.Parallel()

	raw, coordinator := testArkChannelResumeStore(t, t.TempDir())
	t.Cleanup(func() { require.NoError(t, raw.Close()) })
	persistActivatingChannel(t, coordinator)

	activations := make(chan struct{}, 1)
	service, err := arkchannel.NewService(
		arkchannel.PartyClient, coordinator, arkchannel.ActionHandlers{
			Execute: arkChannelResumeExecutor(func(
				_ context.Context, _ arkchannel.ID,
				action arkchannel.Action) error {

				_, ok := action.(*arkchannel.ActivateChannel)
				if !ok {
					return errors.New("unexpected action")
				}
				signalReplay(activations)

				return nil
			}),
		},
	)
	require.NoError(t, err)

	controller := testArkChannelResumeController(t)
	controller.coordinator = coordinator
	controller.StartLifecycleWorker(func(ctx context.Context) {
		controller.RunResumeOwner(ctx, service, nil)
	})
	select {
	case <-activations:
	case <-time.After(10 * time.Second):
		t.Fatal("activating channel was never replayed")
	}
}

// TestResumeOwnerActivatesHubOnItsOwnLink proves the endpoint that did not
// fund a channel reaches Active from its own durable row. The funder's
// barrier polled this endpoint once before its link was up and lost the reply,
// so nothing else will ask again: no retry reaches the funder and no restart
// replays the row. Only the endpoint's own check can record ChannelActive.
func TestResumeOwnerActivatesHubOnItsOwnLink(t *testing.T) {
	t.Parallel()

	raw, coordinator := testArkChannelResumeStore(t, t.TempDir())
	t.Cleanup(func() { require.NoError(t, raw.Close()) })
	terms := persistActivatingChannel(t, coordinator)

	var (
		service *arkchannel.Service
		linkUp  atomic.Bool
		checks  atomic.Int32
	)
	checkActive := func(ctx context.Context, id arkchannel.ID,
		_ arkchannel.Terms, backing arkchannel.Backing) error {

		checks.Add(1)
		if !linkUp.Load() {
			return errors.New("link not active yet")
		}
		point := backing.ChannelPoint
		_, err := service.ApplyLocalEvent(
			ctx, id, &arkchannel.ChannelActive{
				ChannelPointHash:  point.Hash,
				ChannelPointIndex: point.Index,
			},
		)

		return err
	}
	var err error
	service, err = arkchannel.NewService(
		arkchannel.PartyHub, coordinator, nopArkChannelHandlers(
			func(h *arkchannel.ActionHandlers) {
				h.CheckChannelActive = checkActive
			},
		),
	)
	require.NoError(t, err)

	controller := testArkChannelResumeController(t)
	controller.coordinator = coordinator
	controller.StartLifecycleWorker(func(ctx context.Context) {
		controller.RunResumeOwner(ctx, service, nil)
	})

	// The check runs again while the link is down, and the row stays
	// Activating.
	require.Eventually(t, func() bool {
		return checks.Load() >= 2
	}, 10*time.Second, 10*time.Millisecond)
	record, err := coordinator.Get(t.Context(), terms.ID)
	require.NoError(t, err)
	require.Equal(t, arkchannel.PhaseActivating, record.Snapshot.Phase)

	linkUp.Store(true)
	require.Eventually(t, func() bool {
		record, err := coordinator.Get(t.Context(), terms.ID)

		return err == nil &&
			record.Snapshot.Phase == arkchannel.PhaseActive
	}, 10*time.Second, 10*time.Millisecond)
}

// TestActivatingLinkDownDoesNotBlockSourceExpiry proves a row stuck in
// Activating because its link never comes up still runs a later
// materialization through the same resume worker. A check that waited for the
// link would hold the worker, so the source-expiry handoff would never run.
func TestActivatingLinkDownDoesNotBlockSourceExpiry(t *testing.T) {
	t.Parallel()

	raw, coordinator := testArkChannelResumeStore(t, t.TempDir())
	t.Cleanup(func() { require.NoError(t, raw.Close()) })
	terms := persistActivatingChannel(t, coordinator)
	record, err := coordinator.Get(t.Context(), terms.ID)
	require.NoError(t, err)

	var (
		checks    atomic.Int32
		published = make(chan struct{}, 1)
	)

	// The link never comes up. The check reports that and returns, as the
	// native node's does; a check that waited here would hold the worker.
	checkActive := func(context.Context, arkchannel.ID, arkchannel.Terms,
		arkchannel.Backing) error {

		checks.Add(1)

		return errors.New("link not active yet")
	}
	service, err := arkchannel.NewService(
		arkchannel.PartyHub, coordinator, nopArkChannelHandlers(
			func(h *arkchannel.ActionHandlers) {
				h.CheckChannelActive = checkActive
				h.MaterializeChannel = func(context.Context,
					arkchannel.ID, arkchannel.Terms,
					arkchannel.VTXOBinding,
					arkchannel.Backing) error {

					signalReplay(published)

					return nil
				}
			},
		),
	)
	require.NoError(t, err)

	controller := testArkChannelResumeController(t)
	controller.coordinator = coordinator
	controller.StartLifecycleWorker(func(ctx context.Context) {
		controller.RunResumeOwner(ctx, service, nil)
	})
	require.Eventually(t, func() bool {
		return checks.Load() >= 1
	}, 10*time.Second, time.Millisecond)

	// The source spend moves the row to Materializing while the first
	// worker is inside the activation check.
	_, _, err = coordinator.Apply(
		t.Context(), terms.ID, &arkchannel.SourceSpent{
			OutPoint:     record.Snapshot.Source.OutPoint,
			SpendingTxID: [32]byte{99},
		},
	)
	require.NoError(t, err)
	controller.StartResume(service, nil, []arkchannel.ID{terms.ID})
	select {
	case <-published:
	case <-time.After(5 * time.Second):
		t.Fatal("materialization queued behind the activation check")
	}
}

// TestInlineActivationLeavesDownLinkPending proves the hub's first
// OORFinalized, which runs its activation action inline, succeeds while the
// link is still down. The funder's call waits for the same condition, so the
// peer RPC must not fail it. A later replay of the row reports the deferral,
// so the resume worker retries.
func TestInlineActivationLeavesDownLinkPending(t *testing.T) {
	t.Parallel()

	raw, coordinator := testArkChannelResumeStore(t, t.TempDir())
	t.Cleanup(func() { require.NoError(t, raw.Close()) })
	terms := persistBackingReadyChannel(t, coordinator)
	source := testPrePONRBinding(t, terms)
	for _, party := range []arkchannel.Party{
		arkchannel.PartyClient, arkchannel.PartyHub,
	} {
		_, _, err := coordinator.Apply(
			t.Context(), terms.ID,
			&arkchannel.RecoveryPackageInstalled{
				Party: party,
			},
		)
		require.NoError(t, err)
	}

	service, err := arkchannel.NewService(
		arkchannel.PartyHub, coordinator, nopArkChannelHandlers(
			func(h *arkchannel.ActionHandlers) {
				h.CheckChannelActive = func(context.Context,
					arkchannel.ID, arkchannel.Terms,
					arkchannel.Backing) error {

					return arkchannel.ErrActionNotReady
				}
			},
		),
	)
	require.NoError(t, err)

	record, err := service.ApplyPeerEvent(
		t.Context(), terms.ID, &arkchannel.OORFinalized{
			SessionID: source.OORSessionID,
		},
	)
	require.NoError(t, err)
	require.Equal(t, arkchannel.PhaseActivating, record.Snapshot.Phase)

	_, err = service.ResumeChannelAction(t.Context(), terms.ID)
	require.ErrorIs(t, err, arkchannel.ErrActionNotReady)
}

// signalReplay records that a stub action ran. An action whose fact is never
// recorded stays pending and is replayed on every scan, so the send must not
// block: a stuck stub would hold its resume worker and hang Endpoint.Stop.
func signalReplay(replayed chan<- struct{}) {
	select {
	case replayed <- struct{}{}:
	default:
	}
}

// persistActivatingChannel stores a channel whose OOR finalized and whose
// recovery is installed on both endpoints, so its pending action is
// ActivateChannel.
func persistActivatingChannel(t *testing.T,
	coordinator *arkchannel.Coordinator) arkchannel.Terms {

	t.Helper()
	terms := persistBackingReadyChannel(t, coordinator)
	source := testPrePONRBinding(t, terms)
	for _, event := range []arkchannel.Event{
		&arkchannel.OORFinalized{
			SessionID: source.OORSessionID,
		},
		&arkchannel.RecoveryPackageInstalled{
			Party: arkchannel.PartyClient,
		},
		&arkchannel.RecoveryPackageInstalled{
			Party: arkchannel.PartyHub,
		},
	} {
		_, _, err := coordinator.Apply(t.Context(), terms.ID, event)
		require.NoError(t, err)
	}
	record, err := coordinator.Get(t.Context(), terms.ID)
	require.NoError(t, err)
	require.Equal(t, arkchannel.PhaseActivating, record.Snapshot.Phase)

	return terms
}

// nopArkChannelHandlers returns handlers that accept every action, with one
// override applied by the caller.
func nopArkChannelHandlers(
	override func(*arkchannel.ActionHandlers)) arkchannel.ActionHandlers {

	noOutPoint := func(wire.OutPoint) error { return nil }
	nop := func(context.Context, arkchannel.ID, arkchannel.Terms,
		arkchannel.VTXOBinding) error {

		return nil
	}
	h := arkchannel.ActionHandlers{
		ConfirmBacking: func(chainhash.Hash) error { return nil },
		CancelChannel: func(context.Context, arkchannel.ID,
			arkchannel.Terms, arkchannel.VTXOBinding,
			*arkchannel.Backing, string) error {

			return nil
		},
		NegotiateChannel:        nop,
		PrepareChannelRecovery:  nop,
		HandoffChannel:          noOutPoint,
		EnsureForceCloseChannel: noOutPoint,
		NegotiateCooperativeClose: func(context.Context, arkchannel.ID,
			arkchannel.Terms, arkchannel.VTXOBinding,
			arkchannel.Backing,
			arkchannel.CooperativeCloseRequest) error {

			return nil
		},
		PublishCooperativeClose: func(context.Context, arkchannel.ID,
			arkchannel.Terms, arkchannel.VTXOBinding,
			arkchannel.CooperativeClose) error {

			return nil
		},
		FinalizeCooperativeClose: func(context.Context, arkchannel.ID,
			arkchannel.Terms, arkchannel.Backing,
			arkchannel.VTXOBinding,
			arkchannel.CooperativeCloseRequest,
			arkchannel.CooperativeClose) error {

			return nil
		},
	}
	override(&h)

	return h
}
