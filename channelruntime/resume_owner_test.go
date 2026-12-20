package channelruntime

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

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
			recovered <- struct{}{}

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
				activations <- struct{}{}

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
