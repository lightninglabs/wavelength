package channelruntime

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lightninglabs/wavelength/arkchannel"
	"github.com/stretchr/testify/require"
)

// TestResumeOwnerRetriesLostRecoveryInstall proves a funder whose recovery
// install reply was lost on every attempt of its open still gets recovery
// installed and moves on. The operator already finalized the OOR, so the row
// carries OORFinalized and its pending action is PrepareRecovery, but the
// call that ran it has returned. No retry and no restart follows, so only the
// periodic owner can run the action again.
func TestResumeOwnerRetriesLostRecoveryInstall(t *testing.T) {
	t.Parallel()

	raw, coordinator := testArkChannelResumeStore(t, t.TempDir())
	t.Cleanup(func() { require.NoError(t, raw.Close()) })
	terms := persistBackingReadyChannel(t, coordinator)
	source := testPrePONRBinding(t, terms)
	_, _, err := coordinator.Apply(
		t.Context(), terms.ID, &arkchannel.OORFinalized{
			SessionID: source.OORSessionID,
		},
	)
	require.NoError(t, err)

	// The first three attempts model the open's tries: the hub installed
	// the package, but each reply was lost, so the call returned an error.
	var (
		service  *arkchannel.Service
		attempts atomic.Int32
	)
	executor := arkChannelResumeExecutor(func(ctx context.Context,
		id arkchannel.ID, action arkchannel.Action) error {

		if _, ok := action.(*arkchannel.PrepareRecovery); !ok {
			return nil
		}
		if attempts.Add(1) <= 3 {
			return errors.New("install remote channel recovery: " +
				"reply lost")
		}
		_, err := service.ApplyLocalEvent(
			ctx, id, &arkchannel.RecoveryPackageInstalled{
				Party: arkchannel.PartyClient,
			},
		)
		if err != nil {
			return err
		}
		_, err = service.ApplyPeerEvent(
			ctx, id, &arkchannel.RecoveryPackageInstalled{
				Party: arkchannel.PartyHub,
			},
		)

		return err
	})
	service, err = arkchannel.NewService(
		arkchannel.PartyClient, coordinator, arkchannel.ActionHandlers{
			Execute: executor,
		},
	)
	require.NoError(t, err)

	// The three failed attempts happened inside the original call, with
	// no worker left behind.
	for range 3 {
		_, err := service.ResumeChannelAction(t.Context(), terms.ID)
		require.ErrorContains(t, err, "reply lost")
	}
	record, err := coordinator.Get(t.Context(), terms.ID)
	require.NoError(t, err)
	require.Equal(t, arkchannel.PhaseBackingReady, record.Snapshot.Phase)

	controller := testArkChannelResumeController(t)
	controller.coordinator = coordinator
	controller.StartLifecycleWorker(func(ctx context.Context) {
		controller.RunResumeOwner(ctx, service, nil)
	})
	require.Eventually(t, func() bool {
		record, err := coordinator.Get(t.Context(), terms.ID)

		return err == nil &&
			record.Snapshot.Phase == arkchannel.PhaseActivating
	}, 10*time.Second, 10*time.Millisecond)
}
