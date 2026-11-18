package channelruntime

import (
	"fmt"
	"testing"

	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightninglabs/wavelength/arkchannel"
	"github.com/stretchr/testify/require"
)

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
