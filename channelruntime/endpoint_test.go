package channelruntime

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightninglabs/wavelength/arkchannel"
	"github.com/lightninglabs/wavelength/chainbackends"
	"github.com/lightninglabs/wavelength/chainsource"
	"github.com/lightninglabs/wavelength/lnruntime"
	"github.com/lightningnetwork/lnd/chanstate"
	"github.com/lightningnetwork/lnd/clock"
	"github.com/lightningnetwork/lnd/contractcourt"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/stretchr/testify/require"
)

// TestChannelRestoresWatchHeight verifies that the virtual SCID lnd uses
// after restart does not skip the interval between broadcast and restart.
func TestChannelRestoresWatchHeight(t *testing.T) {
	t.Parallel()

	raw, coord := testArkChannelResumeStore(t, t.TempDir())
	t.Cleanup(func() { require.NoError(t, raw.Close()) })
	s := testArkChannelResumeRecord(t, coord, false).Snapshot
	ep := testArkChannelResumeController(t)
	ep.coordinator = coord
	backend := &laterHeightBackend{
		heightOnlyChainBackend: heightOnlyChainBackend{
			height: 115,
		},
		register: func(_ context.Context, _ *chainhash.Hash, _ []byte,
			_ uint32, hint uint32, _ bool) (
			*chainsource.ConfRegistration, error) {

			require.EqualValues(t, 100, hint)

			return &chainsource.ConfRegistration{}, nil
		},
	}
	notifier, err := chainbackends.NewBackendChainNotifier(backend)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, notifier.Stop()) })
	ep.cfg.ChainNotifier = notifier
	channel := &chanstate.OpenChannel{
		FundingOutpoint:        s.Backing.ChannelPoint,
		FundingBroadcastHeight: 100,
		ShortChannelID: lnwire.NewShortChanIDFromInt(
			s.Terms.ReservedSCID,
		),
	}
	owner, err := ep.ChainWatchOwner(t.Context(), channel)
	require.NoError(t, err)
	require.Equal(t, contractcourt.ChainWatchOwnerLnd, owner)
	require.EqualValues(t, 16_000_000, channel.DeriveHeightHint())
	_, err = notifier.RegisterConfirmationsNtfn(
		&chainhash.Hash{1}, []byte{2}, 1, channel.DeriveHeightHint(),
	)
	require.NoError(t, err)
}

// TestRemoteChannelFinalization exercises the durable path when lnd sees the
// counterparty's force close before any local materialization request.
func TestRemoteChannelFinalization(t *testing.T) {
	t.Parallel()

	for _, phase := range []arkchannel.Phase{
		arkchannel.PhaseBackingReady,
		arkchannel.PhaseActivating, arkchannel.PhaseActive,
		arkchannel.PhaseCoopClosing, arkchannel.PhaseMaterializing,
	} {
		t.Run(phase.String(), func(t *testing.T) {
			raw, coord := testArkChannelResumeStore(t, t.TempDir())
			t.Cleanup(func() { require.NoError(t, raw.Close()) })
			initial := testArkChannelResumeRecord(t, coord, false)
			s := initial.Snapshot
			s.Phase = phase
			if phase == arkchannel.PhaseBackingReady {
				s.HubRecoveryReady = false
			}
			if phase == arkchannel.PhaseCoopClosing {
				s.CooperativeCloseRequest = closeRequest(
					s.Terms,
				)
			}
			store := raw.NewArkChannelStore(clock.NewDefaultClock())
			_, err := store.CompareAndSwap(
				t.Context(), s.Terms.ID, initial.Revision, s,
			)
			require.NoError(t, err)

			ep := testArkChannelResumeController(t)
			ep.coordinator = coord
			point := s.Backing.ChannelPoint

			ctx, cancel := context.WithTimeout(
				t.Context(), 3*time.Second,
			)
			defer cancel()
			for range 2 {
				require.NoError(
					t, ep.WaitForChannelFinalization(
						ctx, point,
					),
				)
			}
			closed, err := coord.Get(ctx, s.Terms.ID)
			require.NoError(t, err)
			require.Equal(
				t, arkchannel.PhaseClosed,
				closed.Snapshot.Phase,
			)
			require.True(t, closed.Snapshot.BackingPublished)
			require.Nil(t, closed.Snapshot.CooperativeCloseRequest)
		})
	}
}

// closeRequest selects distinct delivery keys for a pending cooperative close.
func closeRequest(terms arkchannel.Terms) *arkchannel.CooperativeCloseRequest {
	return &arkchannel.CooperativeCloseRequest{
		Initiator:            arkchannel.PartyClient,
		ClientDeliveryScript: terms.VTXO.ClientArkKey[:],
		HubDeliveryScript:    terms.VTXO.HubArkKey[:],
	}
}

// TestPrepareCommitmentPublishDefers verifies blockbeats persist one handoff
// and return while the endpoint worker waits for future confirmations.
func TestPrepareCommitmentPublishDefers(t *testing.T) {
	t.Parallel()

	raw, coord := testArkChannelResumeStore(t, t.TempDir())
	t.Cleanup(func() { require.NoError(t, raw.Close()) })
	initial := testArkChannelResumeRecord(t, coord, false)
	point := initial.Snapshot.Backing.ChannelPoint
	started := make(chan struct{}, 2)
	var calls atomic.Int32
	service, err := arkchannel.NewService(
		arkchannel.PartyClient, coord, arkchannel.ActionHandlers{
			Execute: func(ctx context.Context, _ arkchannel.ID,
				action arkchannel.Action) error {

				_, ok := action.(*arkchannel.PublishChannel)
				if !ok {
					return fmt.Errorf("unexpected "+
						"action %T", action)
				}
				calls.Add(1)
				started <- struct{}{}
				<-ctx.Done()

				return ctx.Err()
			},
		},
	)
	require.NoError(t, err)
	ep := testArkChannelResumeController(t)
	ep.coordinator, ep.service = coord, service
	require.NoError(t, ep.SetNode(&lnruntime.NativeNode{}))
	for range 2 {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		err := ep.PrepareCommitmentPublish(ctx, point)
		cancel()
		require.ErrorContains(t, err, "materialization pending")
	}
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("materialization worker did not run")
	}
	got, err := coord.FindByChannelPoint(t.Context(), point)
	require.NoError(t, err)
	require.Equal(t, arkchannel.PhaseMaterializing, got.Snapshot.Phase)
	ep.Quiesce()
	require.EqualValues(t, 1, calls.Load())
}

type recordingBackingRestorer struct {
	restored []arkchannel.ID
	failID   arkchannel.ID
}

func (r *recordingBackingRestorer) RestoreBacking(terms arkchannel.Terms,
	_ arkchannel.Backing) error {

	r.restored = append(r.restored, terms.ID)
	if terms.ID == r.failID {
		return fmt.Errorf("injected backing restore failure")
	}

	return nil
}

type recordingForceCloseResumer struct {
	resumed   []wire.OutPoint
	failPoint wire.OutPoint
}

func (r *recordingForceCloseResumer) ResumeForceCloseChannel(
	point wire.OutPoint) error {

	r.resumed = append(r.resumed, point)
	if point == r.failPoint {
		return fmt.Errorf("injected force close resume failure")
	}

	return nil
}

func TestShouldWatchOnChain(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		phase arkchannel.Phase
		watch bool
	}{
		{
			name:  "requested",
			phase: arkchannel.PhaseRequested,
		},
		{
			name:  "negotiating",
			phase: arkchannel.PhaseNegotiating,
		},
		{
			name:  "backing ready",
			phase: arkchannel.PhaseBackingReady,
		},
		{
			name:  "activating",
			phase: arkchannel.PhaseActivating,
			watch: true,
		},
		{
			name:  "active",
			phase: arkchannel.PhaseActive,
			watch: true,
		},
		{
			name:  "materializing",
			phase: arkchannel.PhaseMaterializing,
			watch: true,
		},
		{
			name:  "on chain",
			phase: arkchannel.PhaseOnChain,
			watch: true,
		},
		{
			name:  "closed",
			phase: arkchannel.PhaseClosed,
		},
		{
			name:  "cancelling",
			phase: arkchannel.PhaseCancelling,
		},
		{
			name:  "failed",
			phase: arkchannel.PhaseFailed,
		},
		{
			name:  "coop closing",
			phase: arkchannel.PhaseCoopClosing,
			watch: true,
		},
		{
			name:  "coop close signed",
			phase: arkchannel.PhaseCoopCloseSigned,
			watch: true,
		},
		{
			name:  "coop close published",
			phase: arkchannel.PhaseCoopClosePublished,
			watch: true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(
				t, test.watch, shouldWatchOnChain(test.phase),
			)
		})
	}
}

func TestShouldHoldClose(t *testing.T) {
	t.Parallel()

	quiesced := []arkchannel.Phase{
		arkchannel.PhaseCoopClosing,
		arkchannel.PhaseCoopCloseSigned,
		arkchannel.PhaseCoopClosePublished,
	}
	for phase := arkchannel.PhaseRequested; phase <=
		arkchannel.PhaseCoopClosePublished; phase++ {

		expected := false
		for _, closePhase := range quiesced {
			if phase == closePhase {
				expected = true
				break
			}
		}
		s := arkchannel.Snapshot{Phase: phase}
		require.Equal(t, expected, ShouldHoldClose(s), phase)
		s.CooperativeClose = &arkchannel.CooperativeClose{}
		require.True(t, ShouldHoldClose(s), phase)
	}
}

func TestRestoreBackingRecords(t *testing.T) {
	t.Parallel()

	firstID := arkchannel.ID{1}
	secondID := arkchannel.ID{2}
	thirdID := arkchannel.ID{3}
	closedID := arkchannel.ID{4}
	restorer := &recordingBackingRestorer{}
	records := []arkchannel.Record{
		{Snapshot: arkchannel.Snapshot{
			Terms: arkchannel.Terms{
				ID: firstID,
			},
			Backing: &arkchannel.Backing{
				Transaction: []byte{
					1,
				},
			},
		}},
		{Snapshot: arkchannel.Snapshot{
			Terms: arkchannel.Terms{
				ID: arkchannel.ID{
					9,
				},
			},
		}},
		{Snapshot: arkchannel.Snapshot{
			Terms: arkchannel.Terms{
				ID: secondID,
			},
			Backing: &arkchannel.Backing{
				Transaction: []byte{
					2,
				},
			},
		}},
		{Snapshot: arkchannel.Snapshot{
			Terms: arkchannel.Terms{
				ID: thirdID,
			},
			Backing: &arkchannel.Backing{
				Transaction: []byte{
					3,
				},
			},
		}},
		{Snapshot: arkchannel.Snapshot{
			Terms: arkchannel.Terms{
				ID: closedID,
			},
			Phase: arkchannel.PhaseClosed,
			Backing: &arkchannel.Backing{
				Transaction: []byte{
					4,
				},
			},
		}},
	}
	require.NoError(t, RestoreBackingRecords(restorer, records))
	require.Equal(
		t, []arkchannel.ID{firstID, secondID, thirdID},
		restorer.restored,
	)

	restorer = &recordingBackingRestorer{failID: secondID}
	err := RestoreBackingRecords(restorer, records)
	var failures *arkchannel.ResumeFailures
	require.ErrorAs(t, err, &failures)
	require.Len(t, failures.Failures, 1)
	require.Equal(t, secondID, failures.Failures[0].ChannelID)
	require.ErrorContains(
		t, failures.Failures[0].Err, "injected backing restore failure",
	)
	require.Equal(
		t, []arkchannel.ID{firstID, secondID, thirdID},
		restorer.restored,
	)
}

func TestResumeOnchainRecordsIsolatesFailures(t *testing.T) {
	t.Parallel()

	firstPoint := wire.OutPoint{Index: 1}
	secondPoint := wire.OutPoint{Index: 2}
	resumer := &recordingForceCloseResumer{failPoint: firstPoint}
	records := []arkchannel.Record{
		{Snapshot: arkchannel.Snapshot{
			Terms: arkchannel.Terms{
				ID: arkchannel.ID{
					1,
				},
			},
			Phase: arkchannel.PhaseOnChain,
			Backing: &arkchannel.Backing{
				ChannelPoint: firstPoint,
			},
		}},
		{Snapshot: arkchannel.Snapshot{
			Terms: arkchannel.Terms{
				ID: arkchannel.ID{
					9,
				},
			},
			Phase: arkchannel.PhaseActive,
		}},
		{Snapshot: arkchannel.Snapshot{
			Terms: arkchannel.Terms{
				ID: arkchannel.ID{
					2,
				},
			},
			Phase: arkchannel.PhaseOnChain,
			Backing: &arkchannel.Backing{
				ChannelPoint: secondPoint,
			},
		}},
	}
	err := ResumeOnchainRecords(resumer, records)
	var failures *arkchannel.ResumeFailures
	require.ErrorAs(t, err, &failures)
	require.Len(t, failures.Failures, 1)
	require.Equal(t, arkchannel.ID{1}, failures.Failures[0].ChannelID)
	require.Equal(
		t, []wire.OutPoint{firstPoint, secondPoint}, resumer.resumed,
	)
}
