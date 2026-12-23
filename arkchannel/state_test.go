package arkchannel

import (
	"bytes"
	"context"
	"errors"
	"sort"
	"sync"
	"testing"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/psbt/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/stretchr/testify/require"
)

// testRecordObserver captures post-commit channel projections.
type testRecordObserver struct {
	records []Record
}

// ObserveArkChannel records one already-durable channel revision.
func (o *testRecordObserver) ObserveArkChannel(_ context.Context,
	record Record) {

	o.records = append(o.records, record)
}

// TestOORChannelLifecycle proves the prepared transfer commits only after both
// lnd endpoints and the immutable backing transaction are durable.
func TestOORChannelLifecycle(t *testing.T) {
	t.Parallel()

	store := newMemoryStore()
	coordinator, err := NewCoordinator(store)
	require.NoError(t, err)

	terms := testTerms(t, KindPromotion)
	record, err := coordinator.Request(t.Context(), terms)
	require.NoError(t, err)
	require.Equal(t, PhaseRequested, record.Snapshot.Phase)

	binding := testBinding(terms)
	record, actions, err := coordinator.Apply(
		t.Context(), terms.ID, &BindVTXO{
			Binding: binding,
		},
	)
	require.NoError(t, err)
	require.NotNil(t, record.Snapshot.Source)
	require.Equal(t, PhaseNegotiating, record.Snapshot.Phase)
	require.IsType(t, &NegotiateFunding{}, requireOneAction(t, actions))

	backing := testBacking(t, terms, binding)
	for _, event := range []Event{
		&BackingSigned{
			Backing: backing,
		},
		&FundingFinalized{
			Party: PartyClient,
		},
	} {
		record, _, err = coordinator.Apply(t.Context(), terms.ID, event)
		require.NoError(t, err)
		require.False(t, record.Snapshot.ReadyToCommitOOR())
	}

	record, actions, err = coordinator.Apply(
		t.Context(), terms.ID, &FundingFinalized{
			Party: PartyHub,
		},
	)
	require.NoError(t, err)
	require.IsType(t, &CommitOOR{}, requireOneAction(t, actions))
	require.Equal(t, PhaseBackingReady, record.Snapshot.Phase)
	require.True(t, record.Snapshot.ReadyToCommitOOR())
	commitRevision := record.Revision

	// A retry after CommitOOR failed must replay that durable action.
	record, actions, err = coordinator.Apply(
		t.Context(), terms.ID, &FundingFinalized{
			Party: PartyHub,
		},
	)
	require.NoError(t, err)
	require.Equal(t, commitRevision, record.Revision)
	require.IsType(t, &CommitOOR{}, requireOneAction(t, actions))

	record, actions, err = coordinator.Apply(
		t.Context(), terms.ID, &OORFinalized{
			SessionID: binding.OORSessionID,
		},
	)
	require.NoError(t, err)
	require.Equal(t, PhaseBackingReady, record.Snapshot.Phase)
	require.IsType(t, &PrepareRecovery{}, requireOneAction(t, actions))
	require.False(t, record.Snapshot.RecoveryReady())

	_, _, err = coordinator.Apply(
		t.Context(), terms.ID, &Fail{
			Reason: "peer disconnected",
		},
	)
	require.ErrorContains(t, err, "after safety boundary")

	record, actions, err = coordinator.Apply(
		t.Context(), terms.ID, &RecoveryPackageInstalled{
			Party: PartyClient,
		},
	)
	require.NoError(t, err)
	require.Equal(t, PhaseBackingReady, record.Snapshot.Phase)
	require.Empty(t, actions)
	require.True(t, record.Snapshot.ClientRecoveryReady)
	require.False(t, record.Snapshot.HubRecoveryReady)
	recoveryRevision := record.Revision

	// Retrying the stored acknowledgement after package installation failed
	// must re-run the remaining recovery action.
	record, actions, err = coordinator.Apply(
		t.Context(), terms.ID, &RecoveryPackageInstalled{
			Party: PartyClient,
		},
	)
	require.NoError(t, err)
	require.Equal(t, recoveryRevision, record.Revision)
	require.IsType(t, &PrepareRecovery{}, requireOneAction(t, actions))

	record, actions, err = coordinator.Apply(
		t.Context(), terms.ID, &RecoveryPackageInstalled{
			Party: PartyHub,
		},
	)
	require.NoError(t, err)
	require.Equal(t, PhaseActivating, record.Snapshot.Phase)
	require.IsType(t, &ActivateChannel{}, requireOneAction(t, actions))
	require.True(t, record.Snapshot.RecoveryReady())

	_, resumed, err := coordinator.Resume(t.Context(), terms.ID)
	require.NoError(t, err)
	require.IsType(t, &ActivateChannel{}, requireOneAction(t, resumed))

	record, actions, err = coordinator.Apply(
		t.Context(), terms.ID, &ChannelActive{
			ChannelPointHash:  backing.ChannelPoint.Hash,
			ChannelPointIndex: backing.ChannelPoint.Index,
		},
	)
	require.NoError(t, err)
	require.Empty(t, actions)
	require.Equal(t, PhaseActive, record.Snapshot.Phase)

	record, actions, err = coordinator.Apply(
		t.Context(), terms.ID, &Materialize{},
	)
	require.NoError(t, err)
	require.Equal(t, PhaseMaterializing, record.Snapshot.Phase)
	require.IsType(t, &PublishChannel{}, requireOneAction(t, actions))

	record, actions, err = coordinator.Apply(
		t.Context(), terms.ID, &BackingPublished{
			TxID: backing.ChannelPoint.Hash,
		},
	)
	require.NoError(t, err)
	require.Empty(t, actions)
	require.Equal(t, PhaseOnChain, record.Snapshot.Phase)

	record, _, err = coordinator.Apply(
		t.Context(), terms.ID, &ChannelClosed{},
	)
	require.NoError(t, err)
	require.Equal(t, PhaseClosed, record.Snapshot.Phase)
}

// TestSourceConflictDrivesForceClose proves confirmed ancestry evidence is a
// durable trigger for backing publication followed by native lnd force close.
func TestSourceConflictDrivesForceClose(t *testing.T) {
	t.Parallel()

	terms := testTerms(t, KindPromotion)
	source := testBinding(terms)
	backing := testBacking(t, terms, source)
	coordinator := activeCooperativeChannel(t, terms, source)
	conflict := &SourceSpent{
		OutPoint: source.OutPoint,
		SpendingTxID: chainhash.Hash{
			99,
		},
	}

	record, actions, err := coordinator.Apply(
		t.Context(), terms.ID, conflict,
	)
	require.NoError(t, err)
	require.Equal(t, PhaseMaterializing, record.Snapshot.Phase)
	require.Equal(
		t, conflict.OutPoint, record.Snapshot.SourceConflict.OutPoint,
	)
	require.Equal(
		t, conflict.SpendingTxID,
		record.Snapshot.SourceConflict.SpendingTxID,
	)
	require.IsType(t, &PublishChannel{}, requireOneAction(t, actions))

	// Replaying the same confirmed fact must also replay an action whose
	// prior execution could have failed after the transition was stored.
	_, actions, err = coordinator.Apply(t.Context(), terms.ID, conflict)
	require.NoError(t, err)
	require.IsType(t, &PublishChannel{}, requireOneAction(t, actions))

	record, actions, err = coordinator.Apply(
		t.Context(), terms.ID, &BackingPublished{
			TxID: backing.ChannelPoint.Hash,
		},
	)
	require.NoError(t, err)
	require.Equal(t, PhaseOnChain, record.Snapshot.Phase)
	require.True(t, record.Snapshot.BackingPublished)
	require.IsType(t, &ForceCloseChannel{}, requireOneAction(t, actions))

	_, actions, err = coordinator.Apply(t.Context(), terms.ID, conflict)
	require.NoError(t, err)
	require.IsType(t, &ForceCloseChannel{}, requireOneAction(t, actions))
}

// TestSourceConflictDuringActivation protects the source even if the peer
// never sends channel_ready. A late activation cannot undo that decision.
func TestSourceConflictDuringActivation(t *testing.T) {
	t.Parallel()

	store := newMemoryStore()
	coordinator, err := NewCoordinator(store)
	require.NoError(t, err)
	terms := testTerms(t, KindPromotion)
	_, err = coordinator.Request(t.Context(), terms)
	require.NoError(t, err)
	source := testBinding(terms)
	backing := testBacking(t, terms, source)
	for _, event := range []Event{
		&BindVTXO{
			Binding: source,
		},
		&BackingSigned{
			Backing: backing,
		},
		&FundingFinalized{
			Party: PartyClient,
		},
		&FundingFinalized{
			Party: PartyHub,
		},
		&OORFinalized{
			SessionID: source.OORSessionID,
		},
		&RecoveryPackageInstalled{
			Party: PartyClient,
		},
		&RecoveryPackageInstalled{
			Party: PartyHub,
		},
	} {
		_, _, err = coordinator.Apply(t.Context(), terms.ID, event)
		require.NoError(t, err)
	}

	conflict := &SourceSpent{
		OutPoint: source.OutPoint,
		SpendingTxID: chainhash.Hash{
			100,
		},
	}
	record, actions, err := coordinator.Apply(
		t.Context(), terms.ID, conflict,
	)
	require.NoError(t, err)
	require.Equal(t, PhaseMaterializing, record.Snapshot.Phase)
	require.IsType(t, &PublishChannel{}, requireOneAction(t, actions))

	record, actions, err = coordinator.Apply(
		t.Context(), terms.ID, &ChannelActive{
			ChannelPointHash:  backing.ChannelPoint.Hash,
			ChannelPointIndex: backing.ChannelPoint.Index,
		},
	)
	require.NoError(t, err)
	require.Equal(t, PhaseMaterializing, record.Snapshot.Phase)
	require.IsType(t, &PublishChannel{}, requireOneAction(t, actions))
}

// TestSignedCloseSourceSpendResumesMaterialization verifies that a delivery
// receipt cannot veto recovery or prove a signed payout was confirmed.
func TestSignedCloseSourceSpendResumesMaterialization(t *testing.T) {
	t.Parallel()

	terms, source, request, clientKey, hubKey, operatorKey :=
		testCooperativeCloseFixture(t, KindPromotion, 5_000)
	coordinator := activeCooperativeChannel(t, terms, source)
	_, _, err := coordinator.Apply(
		t.Context(), terms.ID, &RequestCooperativeClose{
			Request: request,
		},
	)
	require.NoError(t, err)
	template, err := NewCooperativeCloseTemplate(
		terms, source, request, 70_000, 30_000, 5,
	)
	require.NoError(t, err)
	settlement := completeTestCooperativeClose(
		t, template, terms, source, request, clientKey, hubKey,
		operatorKey,
	)
	for _, event := range []Event{
		&CooperativeCloseSigned{
			Close: settlement,
		},
		&CooperativeCloseReady{
			Receipt: settlement.AuthorizationReceipt(),
		},
	} {
		_, _, err = coordinator.Apply(t.Context(), terms.ID, event)
		require.NoError(t, err)
	}

	record, actions, err := coordinator.Apply(
		t.Context(), terms.ID, &SourceSpent{
			OutPoint: source.OutPoint,
			SpendingTxID: chainhash.Hash{
				101,
			},
		},
	)
	require.NoError(t, err)
	require.Equal(t, PhaseMaterializing, record.Snapshot.Phase)
	require.False(t, record.Snapshot.BackingPublished)
	require.Equal(t, &settlement, record.Snapshot.CooperativeClose)
	require.IsType(t, &PublishChannel{}, requireOneAction(t, actions))
	replayed, err := PendingAction(record.Snapshot)
	require.NoError(t, err)
	require.Equal(t, actions[0], replayed)

	record, _, err = coordinator.Apply(
		t.Context(), terms.ID, &CooperativeClosePublished{
			TxID: settlement.TxID,
		},
	)
	require.NoError(t, err)
	require.Equal(t, PhaseMaterializing, record.Snapshot.Phase)
	record, actions, err = coordinator.Apply(
		t.Context(), terms.ID, &CooperativeCloseObserved{
			TxID: settlement.TxID,
		},
	)
	require.NoError(t, err)
	require.Equal(t, PhaseCoopClosePublished, record.Snapshot.Phase)
	require.IsType(
		t, &FinalizeCooperativeClose{}, requireOneAction(t, actions),
	)
}

// TestSourceConflictPreservesReleasedCooperativeClose proves recovery can
// materialize backing without pretending a released authorization is revoked.
func TestSourceConflictPreservesReleasedCooperativeClose(t *testing.T) {
	t.Parallel()

	terms, source, request, clientKey, hubKey, operatorKey :=
		testCooperativeCloseFixture(t, KindPromotion, 5_000)
	template, err := NewCooperativeCloseTemplate(
		terms, source, request, 70_000, 30_000, 5,
	)
	require.NoError(t, err)
	settlement := completeTestCooperativeClose(
		t, template, terms, source, request, clientKey, hubKey,
		operatorKey,
	)

	for _, test := range []struct {
		name   string
		signed bool
	}{
		{
			name: "before signatures",
		},
		{
			name:   "after signature release",
			signed: true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			coordinator := activeCooperativeChannel(
				t, terms, source,
			)
			_, _, err := coordinator.Apply(
				t.Context(), terms.ID, &RequestCooperativeClose{
					Request: request,
				},
			)
			require.NoError(t, err)
			if test.signed {
				_, _, err = coordinator.Apply(
					t.Context(), terms.ID,
					&CooperativeCloseSigned{
						Close: settlement,
					},
				)
				require.NoError(t, err)
			}

			record, actions, err := coordinator.Apply(
				t.Context(), terms.ID, &SourceSpent{
					OutPoint: source.OutPoint,
					SpendingTxID: chainhash.Hash{
						102,
					},
				},
			)
			require.NoError(t, err)
			require.Equal(
				t, PhaseMaterializing, record.Snapshot.Phase,
			)
			if !test.signed {
				require.Nil(
					t,
					record.Snapshot.CooperativeCloseRequest,
				)
				require.Nil(t, record.Snapshot.CooperativeClose)
			} else {
				require.NotNil(
					t,
					record.Snapshot.CooperativeCloseRequest,
				)
				require.NotNil(
					t, record.Snapshot.CooperativeClose,
				)
			}
			require.IsType(
				t, &PublishChannel{},
				requireOneAction(t, actions),
			)
		})
	}
}

// TestMaterializePreservesReleasedCooperativeClose proves materialization
// cannot revoke a signature before both durable acknowledgements arrive.
func TestMaterializePreservesReleasedCooperativeClose(t *testing.T) {
	t.Parallel()

	terms, source, request, clientKey, hubKey, operatorKey :=
		testCooperativeCloseFixture(t, KindPromotion, 5_000)
	template, err := NewCooperativeCloseTemplate(
		terms, source, request, 70_000, 30_000, 5,
	)
	require.NoError(t, err)
	settlement := completeTestCooperativeClose(
		t, template, terms, source, request, clientKey, hubKey,
		operatorKey,
	)
	coordinator := activeCooperativeChannel(t, terms, source)
	_, _, err = coordinator.Apply(
		t.Context(), terms.ID, &RequestCooperativeClose{
			Request: request,
		},
	)
	require.NoError(t, err)
	_, _, err = coordinator.Apply(
		t.Context(), terms.ID, &CooperativeCloseSigned{
			Close: settlement,
		},
	)
	require.NoError(t, err)

	record, actions, err := coordinator.Apply(
		t.Context(), terms.ID, &Materialize{},
	)
	require.NoError(t, err)
	require.Equal(t, PhaseMaterializing, record.Snapshot.Phase)
	require.NotNil(t, record.Snapshot.CooperativeCloseRequest)
	require.NotNil(t, record.Snapshot.CooperativeClose)
	require.IsType(t, &PublishChannel{}, requireOneAction(t, actions))
}

// TestMaterializeRejectsAuthorizedCooperativeClose pins the other side of the
// resolution boundary: after both acknowledgements the close OOR may already
// be committed, so starting backing publication would risk two resolutions.
func TestMaterializeRejectsAuthorizedCooperativeClose(t *testing.T) {
	t.Parallel()

	terms, source, request, clientKey, hubKey, operatorKey :=
		testCooperativeCloseFixture(t, KindPromotion, 5_000)
	template, err := NewCooperativeCloseTemplate(
		terms, source, request, 70_000, 30_000, 5,
	)
	require.NoError(t, err)
	settlement := completeTestCooperativeClose(
		t, template, terms, source, request, clientKey, hubKey,
		operatorKey,
	)
	coordinator := activeCooperativeChannel(t, terms, source)
	_, _, err = coordinator.Apply(
		t.Context(), terms.ID, &RequestCooperativeClose{
			Request: request,
		},
	)
	require.NoError(t, err)
	for _, event := range []Event{
		&CooperativeCloseSigned{
			Close: settlement,
		},
		&CooperativeCloseReady{
			Receipt: settlement.AuthorizationReceipt(),
		},
	} {
		_, _, err = coordinator.Apply(t.Context(), terms.ID, event)
		require.NoError(t, err)
	}

	_, _, err = coordinator.Apply(
		t.Context(), terms.ID, &Materialize{},
	)
	require.ErrorContains(t, err, "cannot materialize channel from")
	record, err := coordinator.Get(t.Context(), terms.ID)
	require.NoError(t, err)
	require.Equal(t, PhaseCoopCloseSigned, record.Snapshot.Phase)
	require.NotNil(t, record.Snapshot.CooperativeClose)
}

// TestCooperativeCloseLifecycle proves a finalized in-Ark OOR close is separate
// from backing materialization and becomes terminal after local lnd archival.
func TestCooperativeCloseLifecycle(t *testing.T) {
	t.Parallel()

	terms, source, request, clientKey, hubKey, operatorKey :=
		testCooperativeCloseFixture(t, KindPromotion, 5_000)
	coordinator := activeCooperativeChannel(t, terms, source)
	backing := testBacking(t, terms, source)

	record, actions, err := coordinator.Apply(
		t.Context(), terms.ID, &RequestCooperativeClose{
			Request: request,
		},
	)
	require.NoError(t, err)
	require.Equal(t, PhaseCoopClosing, record.Snapshot.Phase)
	require.IsType(
		t, &NegotiateCooperativeClose{}, requireOneAction(t, actions),
	)

	template, err := NewCooperativeCloseTemplate(
		terms, source, request, 70_000, 30_000, 5,
	)
	require.NoError(t, err)
	settlement := completeTestCooperativeClose(
		t, template, terms, source, request, clientKey, hubKey,
		operatorKey,
	)
	record, actions, err = coordinator.Apply(
		t.Context(), terms.ID, &CooperativeCloseSigned{
			Close: settlement,
		},
	)
	require.NoError(t, err)
	require.Equal(t, PhaseCoopClosing, record.Snapshot.Phase)
	require.Equal(t, &settlement, record.Snapshot.CooperativeClose)
	require.Empty(t, actions)
	_, _, err = coordinator.Apply(
		t.Context(), terms.ID, &CooperativeCloseReady{
			Receipt: settlement.TxID,
		},
	)
	require.ErrorContains(t, err, "does not match")
	record, actions, err = coordinator.Apply(
		t.Context(), terms.ID, &CooperativeCloseReady{
			Receipt: settlement.AuthorizationReceipt(),
		},
	)
	require.NoError(t, err)
	require.Equal(t, PhaseCoopCloseSigned, record.Snapshot.Phase)
	require.IsType(
		t, &PublishCooperativeClose{}, requireOneAction(t, actions),
	)
	record, actions, err = coordinator.Apply(
		t.Context(), terms.ID, &ChannelActive{
			ChannelPointHash:  backing.ChannelPoint.Hash,
			ChannelPointIndex: backing.ChannelPoint.Index,
		},
	)
	require.NoError(t, err)
	require.IsType(
		t, &PublishCooperativeClose{}, requireOneAction(t, actions),
	)
	require.Equal(t, PhaseCoopCloseSigned, record.Snapshot.Phase)

	record, actions, err = coordinator.Apply(
		t.Context(), terms.ID, &CooperativeClosePublished{
			TxID: settlement.TxID,
		},
	)
	require.NoError(t, err)
	require.Equal(t, PhaseCoopClosePublished, record.Snapshot.Phase)
	require.IsType(
		t, &FinalizeCooperativeClose{}, requireOneAction(t, actions),
	)

	record, actions, err = coordinator.Apply(
		t.Context(), terms.ID, &CooperativeCloseFinalized{},
	)
	require.NoError(t, err)
	require.Empty(t, actions)
	require.Equal(t, PhaseClosed, record.Snapshot.Phase)
	require.Equal(
		t, backing.ChannelPoint, record.Snapshot.Backing.ChannelPoint,
	)
	require.False(t, record.Snapshot.BackingPublished)

	conflictOutpoint := wire.OutPoint{
		Hash: chainhash.Hash{
			7,
		}, Index: 2,
	}
	conflictTxID := chainhash.Hash{8}
	record, actions, err = coordinator.Apply(
		t.Context(), terms.ID, &SourceSpent{
			OutPoint: conflictOutpoint, SpendingTxID: conflictTxID,
		},
	)
	require.NoError(t, err)
	require.Equal(t, PhaseClosed, record.Snapshot.Phase)
	require.Equal(
		t, conflictOutpoint, record.Snapshot.SourceConflict.OutPoint,
	)
	require.Equal(
		t, conflictTxID, record.Snapshot.SourceConflict.SpendingTxID,
	)
	require.IsType(
		t, &PublishCooperativeClose{}, requireOneAction(t, actions),
	)
	_, resumed, err := coordinator.Resume(t.Context(), terms.ID)
	require.NoError(t, err)
	require.IsType(
		t, &PublishCooperativeClose{}, requireOneAction(t, resumed),
	)
}

// TestMaterializationSupersedesCooperativeNegotiation proves chain evidence
// can move an endpoint into lnd resolution before the cooperative-close OOR is
// finalized. This keeps a peer from blocking force close by going offline.
func TestMaterializationSupersedesCooperativeNegotiation(t *testing.T) {
	t.Parallel()

	terms, source, request, clientKey, hubKey, operatorKey :=
		testCooperativeCloseFixture(t, KindPromotion, 5_000)
	template, err := NewCooperativeCloseTemplate(
		terms, source, request, 70_000, 30_000, 5,
	)
	require.NoError(t, err)
	settlement := completeTestCooperativeClose(
		t, template, terms, source, request, clientKey, hubKey,
		operatorKey,
	)
	backing := testBacking(t, terms, source)

	tests := []struct {
		name   string
		signed bool
	}{
		{
			name: "negotiating",
		},
		{
			name:   "fully signed",
			signed: true,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			coordinator := activeCooperativeChannel(
				t, terms, source,
			)
			_, _, err := coordinator.Apply(
				t.Context(), terms.ID,
				&RequestCooperativeClose{
					Request: request,
				},
			)
			require.NoError(t, err)
			if test.signed {
				receipt := settlement.AuthorizationReceipt()
				for _, event := range []Event{
					&CooperativeCloseSigned{
						Close: settlement,
					},
					&CooperativeCloseReady{
						Receipt: receipt,
					},
				} {
					_, _, err = coordinator.Apply(
						t.Context(), terms.ID, event,
					)
					require.NoError(t, err)
				}
			}

			record, actions, err := coordinator.Apply(
				t.Context(), terms.ID, &BackingObserved{
					TxID: backing.ChannelPoint.Hash,
				},
			)
			require.NoError(t, err)
			require.Equal(t, PhaseOnChain, record.Snapshot.Phase)
			require.Nil(t, record.Snapshot.CooperativeCloseRequest)
			require.Nil(t, record.Snapshot.CooperativeClose)
			require.Empty(t, actions)
		})
	}
}

// TestCooperativeCloseAbortReturnsActive proves a failure before the signed
// transaction is durable does not strand a quiesced channel.
func TestCooperativeCloseAbortReturnsActive(t *testing.T) {
	t.Parallel()

	terms, source, request, _, _, _ := testCooperativeCloseFixture(
		t, KindPromotion, 5_000,
	)
	coordinator := activeCooperativeChannel(t, terms, source)
	_, _, err := coordinator.Apply(
		t.Context(), terms.ID, &RequestCooperativeClose{
			Request: request,
		},
	)
	require.NoError(t, err)
	record, actions, err := coordinator.Apply(
		t.Context(), terms.ID, &CooperativeCloseAborted{},
	)
	require.NoError(t, err)
	require.Empty(t, actions)
	require.Equal(t, PhaseActive, record.Snapshot.Phase)
	require.Nil(t, record.Snapshot.CooperativeCloseRequest)
	require.Nil(t, record.Snapshot.CooperativeClose)
}

// TestOORChannelCanAbortBeforePONR proves a definitively failed prepared
// transfer releases its source before lnd funding is canceled.
func TestOORChannelCanAbortBeforePONR(t *testing.T) {
	t.Parallel()

	coordinator, err := NewCoordinator(newMemoryStore())
	require.NoError(t, err)
	terms := testTerms(t, KindPromotion)
	_, err = coordinator.Request(t.Context(), terms)
	require.NoError(t, err)
	binding := testBinding(terms)
	backing := testBacking(t, terms, binding)

	for _, event := range []Event{
		&BindVTXO{
			Binding: binding,
		},
		&BackingSigned{
			Backing: backing,
		},
		&FundingFinalized{
			Party: PartyClient,
		},
		&FundingFinalized{
			Party: PartyHub,
		},
	} {
		_, _, err = coordinator.Apply(t.Context(), terms.ID, event)
		require.NoError(t, err)
	}

	record, actions, err := coordinator.Apply(
		t.Context(), terms.ID, &OORAborted{
			SessionID: binding.OORSessionID,
			Reason:    "operator rejected transfer",
		},
	)
	require.NoError(t, err)
	require.Equal(t, PhaseCancelling, record.Snapshot.Phase)
	require.IsType(t, &CancelFunding{}, requireOneAction(t, actions))
	require.True(t, record.Snapshot.OORAborted)

	record, actions, err = coordinator.Apply(
		t.Context(), terms.ID, &OORAborted{
			SessionID: binding.OORSessionID,
			Reason:    "operator rejected transfer",
		},
	)
	require.NoError(t, err)
	require.Equal(t, PhaseCancelling, record.Snapshot.Phase)
	require.IsType(t, &CancelFunding{}, requireOneAction(t, actions))

	record, _, err = coordinator.Apply(
		t.Context(), terms.ID, &FundingCanceled{},
	)
	require.NoError(t, err)
	require.Equal(t, PhaseFailed, record.Snapshot.Phase)
}

// TestBackingReadyRejectsGenericFailure proves only the OOR actor's definitive
// terminal result can replace a commit action after the durable commit gate.
func TestBackingReadyRejectsGenericFailure(t *testing.T) {
	t.Parallel()

	coordinator, err := NewCoordinator(newMemoryStore())
	require.NoError(t, err)
	terms := testTerms(t, KindPromotion)
	_, err = coordinator.Request(t.Context(), terms)
	require.NoError(t, err)
	binding := testBinding(terms)
	backing := testBacking(t, terms, binding)
	for _, event := range []Event{
		&BindVTXO{
			Binding: binding,
		},
		&BackingSigned{
			Backing: backing,
		},
		&FundingFinalized{
			Party: PartyClient,
		},
		&FundingFinalized{
			Party: PartyHub,
		},
	} {
		_, _, err = coordinator.Apply(t.Context(), terms.ID, event)
		require.NoError(t, err)
	}

	_, _, err = coordinator.Apply(
		t.Context(), terms.ID, &Fail{
			Reason: "incoming HTLC is expiring",
		},
	)
	require.ErrorContains(t, err, "after safety boundary")

	record, actions, err := coordinator.Apply(
		t.Context(), terms.ID, &ExpirePrePONR{
			Reason: "incoming HTLC is expiring",
		},
	)
	require.NoError(t, err)
	require.Equal(t, PhaseBackingReady, record.Snapshot.Phase)
	require.IsType(t, &CommitOOR{}, requireOneAction(t, actions))

	_, resumed, err := coordinator.Resume(t.Context(), terms.ID)
	require.NoError(t, err)
	require.IsType(t, &CommitOOR{}, requireOneAction(t, resumed))

	record, actions, err = coordinator.Apply(
		t.Context(), terms.ID, &OORAborted{
			SessionID: binding.OORSessionID,
			Reason:    "operator rejected transfer",
		},
	)
	require.NoError(t, err)
	require.Equal(t, PhaseCancelling, record.Snapshot.Phase)
	require.IsType(t, &CancelFunding{}, requireOneAction(t, actions))
}

// TestPrePONRExpiryLosesCommitGateCASRace proves a timer that read Negotiating
// cannot overwrite a concurrently persisted BackingReady commit action.
func TestPrePONRExpiryLosesCommitGateCASRace(t *testing.T) {
	t.Parallel()

	store := newMemoryStore()
	coordinator, err := NewCoordinator(store)
	require.NoError(t, err)
	terms := testTerms(t, KindPromotion)
	_, err = coordinator.Request(t.Context(), terms)
	require.NoError(t, err)
	binding := testBinding(terms)
	backing := testBacking(t, terms, binding)
	for _, event := range []Event{
		&BindVTXO{
			Binding: binding,
		},
	} {
		_, _, err = coordinator.Apply(t.Context(), terms.ID, event)
		require.NoError(t, err)
	}
	stale, err := coordinator.Get(t.Context(), terms.ID)
	require.NoError(t, err)
	require.Equal(t, PhaseNegotiating, stale.Snapshot.Phase)
	for _, event := range []Event{
		&BackingSigned{
			Backing: backing,
		},
		&FundingFinalized{
			Party: PartyClient,
		},
		&FundingFinalized{
			Party: PartyHub,
		},
	} {
		_, _, err = coordinator.Apply(t.Context(), terms.ID, event)
		require.NoError(t, err)
	}

	staleStore := &staleReadStore{
		memoryStore: store, stale: stale,
	}
	staleCoordinator, err := NewCoordinator(staleStore)
	require.NoError(t, err)
	record, actions, err := staleCoordinator.Apply(
		t.Context(), terms.ID, &ExpirePrePONR{
			Reason: "expired from stale scan",
		},
	)
	require.NoError(t, err)
	require.Equal(t, PhaseBackingReady, record.Snapshot.Phase)
	require.IsType(t, &CommitOOR{}, requireOneAction(t, actions))
	_, actions, err = staleCoordinator.Resume(t.Context(), terms.ID)
	require.NoError(t, err)
	require.IsType(t, &CommitOOR{}, requireOneAction(t, actions))
}

// TestPromotionWaitsForOORFinalization proves a client-funded promotion uses
// binding alone is insufficient to commit the prepared OOR.
func TestPromotionWaitsForOORFinalization(t *testing.T) {
	t.Parallel()

	store := newMemoryStore()
	coordinator, err := NewCoordinator(store)
	require.NoError(t, err)
	terms := testTerms(t, KindPromotion)
	_, err = coordinator.Request(t.Context(), terms)
	require.NoError(t, err)

	binding := testBinding(terms)
	backing := testBacking(t, terms, binding)
	for _, event := range []Event{
		&BindVTXO{
			Binding: binding,
		},
		&BackingSigned{
			Backing: backing,
		},
		&FundingFinalized{
			Party: PartyHub,
		},
	} {
		_, _, err = coordinator.Apply(t.Context(), terms.ID, event)
		require.NoError(t, err)
	}

	record, actions, err := coordinator.Apply(
		t.Context(), terms.ID, &FundingFinalized{
			Party: PartyClient,
		},
	)
	require.NoError(t, err)
	require.Equal(t, PhaseBackingReady, record.Snapshot.Phase)
	require.IsType(t, &CommitOOR{}, requireOneAction(t, actions))
	require.False(t, record.Snapshot.OORFinalized)

	record, actions, err = coordinator.Apply(
		t.Context(), terms.ID, &OORFinalized{
			SessionID: binding.OORSessionID,
		},
	)
	require.NoError(t, err)
	require.Equal(t, PhaseBackingReady, record.Snapshot.Phase)
	require.IsType(t, &PrepareRecovery{}, requireOneAction(t, actions))

	record, actions, err = coordinator.Apply(
		t.Context(), terms.ID, &RecoveryPackageInstalled{
			Party: PartyClient,
		},
	)
	require.NoError(t, err)
	require.Equal(t, PhaseBackingReady, record.Snapshot.Phase)
	require.Empty(t, actions)

	record, actions, err = coordinator.Apply(
		t.Context(), terms.ID, &RecoveryPackageInstalled{
			Party: PartyHub,
		},
	)
	require.NoError(t, err)
	require.Equal(t, PhaseActivating, record.Snapshot.Phase)
	require.IsType(t, &ActivateChannel{}, requireOneAction(t, actions))
}

// TestFundingFinalizationRequiresBacking ensures an edge-triggered lnd
// notification cannot become the only durable key for recovery.
func TestFundingFinalizationRequiresBacking(t *testing.T) {
	t.Parallel()

	coordinator, err := NewCoordinator(newMemoryStore())
	require.NoError(t, err)
	terms := testTerms(t, KindPromotion)
	_, err = coordinator.Request(t.Context(), terms)
	require.NoError(t, err)
	_, _, err = coordinator.Apply(
		t.Context(), terms.ID, &BindVTXO{
			Binding: testBinding(terms),
		},
	)
	require.NoError(t, err)

	_, _, err = coordinator.Apply(
		t.Context(), terms.ID, &FundingFinalized{
			Party: PartyHub,
		},
	)
	require.ErrorContains(t, err, "before signed backing")
}

// TestCoordinatorIdempotency verifies duplicate facts do not advance the
// store revision or invent work when the durable state has no pending action.
func TestCoordinatorIdempotency(t *testing.T) {
	t.Parallel()

	store := newMemoryStore()
	coordinator, err := NewCoordinator(store)
	require.NoError(t, err)
	terms := testTerms(t, KindPromotion)
	requested, err := coordinator.Request(t.Context(), terms)
	require.NoError(t, err)

	repeated, err := coordinator.Request(t.Context(), terms.Clone())
	require.NoError(t, err)
	require.Equal(t, requested.Revision, repeated.Revision)

	binding := testBinding(terms)
	bound, _, err := coordinator.Apply(
		t.Context(), terms.ID, &BindVTXO{
			Binding: binding,
		},
	)
	require.NoError(t, err)

	duplicate, actions, err := coordinator.Apply(
		t.Context(), terms.ID, &BindVTXO{
			Binding: binding.Clone(),
		},
	)
	require.NoError(t, err)
	require.IsType(t, &NegotiateFunding{}, requireOneAction(t, actions))
	require.Equal(t, bound.Revision, duplicate.Revision)

	restarted, err := NewCoordinator(store)
	require.NoError(t, err)
	work, err := restarted.ResumeAll(t.Context())
	require.NoError(t, err)
	require.Len(t, work, 1)
	require.IsType(t, &NegotiateFunding{}, work[0].Action)

	changedTerms := terms.Clone()
	changedTerms.Capacity++
	_, err = coordinator.Request(t.Context(), changedTerms)
	require.ErrorContains(t, err, "different terms")
}

// TestFindByPendingChannelID resolves the durable intent used by lnd's
// responder-side channel acceptor.
func TestFindByPendingChannelID(t *testing.T) {
	t.Parallel()

	coordinator, err := NewCoordinator(newMemoryStore())
	require.NoError(t, err)
	terms := testTerms(t, KindPromotion)
	expected, err := coordinator.Request(t.Context(), terms)
	require.NoError(t, err)

	record, err := coordinator.FindByPendingChannelID(
		t.Context(), terms.PendingChannelID,
	)
	require.NoError(t, err)
	require.Equal(t, expected, record)

	_, err = coordinator.FindByPendingChannelID(
		t.Context(), [32]byte{99},
	)
	require.ErrorIs(t, err, ErrNotFound)

	conflicting := testTerms(t, KindPromotion)
	conflicting.ID[0] = 99
	conflicting.PendingChannelID = terms.PendingChannelID
	_, err = coordinator.Request(t.Context(), conflicting)
	require.ErrorContains(t, err, "belongs to another Ark channel")
}

// TestPromotionRequiresClientFunding pins admission to the supported opener.
func TestPromotionRequiresClientFunding(t *testing.T) {
	t.Parallel()
	terms := testTerms(t, KindPromotion)
	terms.Funder = PartyHub
	require.ErrorContains(t, terms.Validate(), "client funded")
	_, err := NewState(terms)
	require.ErrorContains(t, err, "client funded")
}

// TestChannelTermsRejectNonZeroFundingPosition keeps the advertised alias
// consistent with the single output in every channel backing transaction.
func TestChannelTermsRejectNonZeroFundingPosition(t *testing.T) {
	t.Parallel()

	terms := testTerms(t, KindPromotion)
	scid := lnwire.NewShortChanIDFromInt(terms.ReservedSCID)
	scid.TxPosition = 1
	terms.ReservedSCID = scid.ToUint64()

	_, err := NewState(terms)
	require.ErrorContains(t, err, "funding output position must be zero")
}

// TestChannelTermsRejectUnsafeRefundDelay verifies a funder cannot reclaim the
// VTXO before the channel parties have the configured reaction window.
func TestChannelTermsRejectUnsafeRefundDelay(t *testing.T) {
	t.Parallel()

	terms := testTerms(t, KindPromotion)
	terms.VTXO.FunderDelay = terms.VTXO.ChannelDelay + 431

	_, err := NewState(terms)
	require.ErrorContains(t, err, "preserve the reaction window")
}

// TestBindingRejectsDifferentChannelPolicy verifies an OOR preparation cannot
// bind an arbitrary output while retaining otherwise valid channel terms.
func TestBindingRejectsDifferentChannelPolicy(t *testing.T) {
	t.Parallel()

	terms := testTerms(t, KindPromotion)
	binding := testBinding(terms)
	binding.PolicyTemplate[0] ^= 1

	err := binding.Validate(terms)
	require.ErrorContains(t, err, "policy does not match")
}

// TestBackingMustBeSignedAndBound rejects a transaction that lnd could not
// safely activate against the exact VTXO.
func TestBackingMustBeSignedAndBound(t *testing.T) {
	t.Parallel()

	terms := testTerms(t, KindPromotion)
	binding := testBinding(terms)
	backing := testBacking(t, terms, binding)

	tx := wire.NewMsgTx(2)
	require.NoError(t, tx.Deserialize(bytes.NewReader(backing.Transaction)))
	tx.TxIn[0].Witness = nil
	backing.Transaction = serializeTx(t, tx)
	backing.ChannelPoint.Hash = tx.TxHash()

	err := backing.Validate(terms, binding)
	require.ErrorContains(t, err, "not fully signed")
}

// TestCoordinatorDoesNotEmitBeforeCommit verifies failed persistence cannot
// leak the side effect produced by an in-memory transition.
func TestCoordinatorDoesNotEmitBeforeCommit(t *testing.T) {
	t.Parallel()

	store := newMemoryStore()
	coordinator, err := NewCoordinator(store)
	require.NoError(t, err)
	terms := testTerms(t, KindPromotion)
	_, err = coordinator.Request(t.Context(), terms)
	require.NoError(t, err)

	store.writeErr = errors.New("disk unavailable")
	_, actions, err := coordinator.Apply(
		t.Context(), terms.ID, &BindVTXO{
			Binding: testBinding(terms),
		},
	)
	require.ErrorIs(t, err, store.writeErr)
	require.Empty(t, actions)
}

// TestCoordinatorObserverRunsAfterCommit proves ancillary accounting sees the
// exact revision that is already present in the canonical channel store.
func TestCoordinatorObserverRunsAfterCommit(t *testing.T) {
	t.Parallel()

	store := newMemoryStore()
	observer := &testRecordObserver{}
	coordinator, err := NewCoordinator(store, observer)
	require.NoError(t, err)
	terms := testTerms(t, KindPromotion)
	_, err = coordinator.Request(t.Context(), terms)
	require.NoError(t, err)
	updated, _, err := coordinator.Apply(
		t.Context(), terms.ID, &BindVTXO{
			Binding: testBinding(terms),
		},
	)
	require.NoError(t, err)
	require.Len(t, observer.records, 2)
	require.Equal(t, updated, observer.records[1])
	persisted, err := store.Get(t.Context(), terms.ID)
	require.NoError(t, err)
	require.Equal(t, persisted, observer.records[1])
}

// TestOORPreparationStartedIsIdempotent proves wallet selection is armed as a
// durable channel fact before the source outpoint exists.
func TestOORPreparationStartedIsIdempotent(t *testing.T) {
	t.Parallel()

	coordinator, err := NewCoordinator(newMemoryStore())
	require.NoError(t, err)
	terms := testTerms(t, KindPromotion)
	_, err = coordinator.Request(t.Context(), terms)
	require.NoError(t, err)

	record, actions, err := coordinator.Apply(
		t.Context(), terms.ID, &OORPreparationStarted{},
	)
	require.NoError(t, err)
	require.Empty(t, actions)
	require.True(t, record.Snapshot.OORPreparationStarted)
	revision := record.Revision

	record, actions, err = coordinator.Apply(
		t.Context(), terms.ID, &OORPreparationStarted{},
	)
	require.NoError(t, err)
	require.Empty(t, actions)
	require.Equal(t, revision, record.Revision)

	// Once the row leaves Requested, a repeat is a new preparation, not a
	// replay, and is refused.
	_, _, err = coordinator.Apply(
		t.Context(), terms.ID, &ExpirePrePONR{
			PreparationAbsent: true, Reason: "expired",
		},
	)
	require.NoError(t, err)
	_, _, err = coordinator.Apply(
		t.Context(), terms.ID, &OORPreparationStarted{},
	)
	require.ErrorContains(t, err, "cannot start OOR preparation")
}

// TestPartialFundingFactsDoNotRestartNegotiation verifies callback progress
// stays within one native lnd funding attempt.
func TestPartialFundingFactsDoNotRestartNegotiation(t *testing.T) {
	t.Parallel()

	coordinator, err := NewCoordinator(newMemoryStore())
	require.NoError(t, err)
	terms := testTerms(t, KindPromotion)
	_, err = coordinator.Request(t.Context(), terms)
	require.NoError(t, err)
	binding := testBinding(terms)
	_, actions, err := coordinator.Apply(
		t.Context(), terms.ID, &BindVTXO{
			Binding: binding,
		},
	)
	require.NoError(t, err)
	require.IsType(t, &NegotiateFunding{}, requireOneAction(t, actions))

	for _, event := range []Event{
		&BackingSigned{
			Backing: testBacking(t, terms, binding),
		},
		&FundingFinalized{
			Party: PartyClient,
		},
	} {
		_, actions, err = coordinator.Apply(
			t.Context(), terms.ID, event,
		)
		require.NoError(t, err)
		require.Empty(t, actions)
	}
}

// memoryStore is a revisioned in-memory implementation for coordinator tests.
type memoryStore struct {
	mu       sync.Mutex
	records  map[ID]Record
	writeErr error
}

// staleReadStore serves one stale record before delegating to the real store.
type staleReadStore struct {
	*memoryStore
	stale Record
}

// Get returns one stale snapshot to force a compare-and-swap retry.
func (s *staleReadStore) Get(ctx context.Context, id ID) (Record, error) {
	if s.stale.Snapshot.Terms.ID == id {
		stale := s.stale
		s.stale = Record{}

		return cloneRecord(stale), nil
	}

	return s.memoryStore.Get(ctx, id)
}

// newMemoryStore creates an empty test store.
func newMemoryStore() *memoryStore {
	return &memoryStore{records: make(map[ID]Record)}
}

// Create stores a new requested channel at revision one.
func (s *memoryStore) Create(_ context.Context, snapshot Snapshot) (Record,
	error) {

	s.mu.Lock()
	defer s.mu.Unlock()

	id := snapshot.Terms.ID
	if _, ok := s.records[id]; ok {
		return Record{}, ErrConflict
	}
	record := Record{Snapshot: snapshot.Clone(), Revision: 1}
	s.records[id] = record

	return cloneRecord(record), nil
}

// Get loads one channel record.
func (s *memoryStore) Get(_ context.Context, id ID) (Record, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	record, ok := s.records[id]
	if !ok {
		return Record{}, ErrNotFound
	}

	return cloneRecord(record), nil
}

// GetByPendingChannelID loads one record by its lnd funding correlation ID.
func (s *memoryStore) GetByPendingChannelID(_ context.Context,
	pendingID [32]byte) (Record, error) {

	s.mu.Lock()
	defer s.mu.Unlock()

	for _, record := range s.records {
		if record.Snapshot.Terms.PendingChannelID == pendingID {
			return cloneRecord(record), nil
		}
	}

	return Record{}, ErrNotFound
}

// GetByChannelPoint loads one record by its signed lnd funding outpoint.
func (s *memoryStore) GetByChannelPoint(_ context.Context,
	channelPoint wire.OutPoint) (Record, error) {

	s.mu.Lock()
	defer s.mu.Unlock()

	for _, record := range s.records {
		backing := record.Snapshot.Backing
		if backing != nil && backing.ChannelPoint == channelPoint {
			return cloneRecord(record), nil
		}
	}

	return Record{}, ErrNotFound
}

// ListNonTerminal loads resumable records in stable ID order.
func (s *memoryStore) ListNonTerminal(_ context.Context) ([]Record, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	records := make([]Record, 0, len(s.records))
	for _, record := range s.records {
		if record.Snapshot.Phase.IsTerminal() {
			continue
		}

		records = append(records, cloneRecord(record))
	}
	sort.Slice(records, func(i, j int) bool {
		return bytes.Compare(
			records[i].Snapshot.Terms.ID[:],
			records[j].Snapshot.Terms.ID[:],
		) < 0
	})

	return records, nil
}

// CompareAndSwap advances a channel only from the expected revision.
func (s *memoryStore) CompareAndSwap(_ context.Context, id ID, revision uint64,
	snapshot Snapshot) (Record, error) {

	s.mu.Lock()
	defer s.mu.Unlock()

	if s.writeErr != nil {
		return Record{}, s.writeErr
	}
	record, ok := s.records[id]
	if !ok {
		return Record{}, ErrNotFound
	}
	if record.Revision != revision {
		return Record{}, ErrConflict
	}

	record = Record{
		Snapshot: snapshot.Clone(),
		Revision: revision + 1,
	}
	s.records[id] = record

	return cloneRecord(record), nil
}

// cloneRecord returns a record with isolated snapshot byte slices.
func cloneRecord(record Record) Record {
	record.Snapshot = record.Snapshot.Clone()

	return record
}

// activeCooperativeChannel drives one channel through OOR finalization and
// virtual lnd activation.
func activeCooperativeChannel(t *testing.T, terms Terms,
	source VTXOBinding) *Coordinator {

	t.Helper()
	coordinator, err := NewCoordinator(newMemoryStore())
	require.NoError(t, err)
	_, err = coordinator.Request(t.Context(), terms)
	require.NoError(t, err)
	backing := testBacking(t, terms, source)
	for _, event := range []Event{
		&BindVTXO{
			Binding: source,
		},
		&BackingSigned{
			Backing: backing,
		},
		&FundingFinalized{
			Party: PartyClient,
		},
		&FundingFinalized{
			Party: PartyHub,
		},
		&OORFinalized{
			SessionID: source.OORSessionID,
		},
		&RecoveryPackageInstalled{
			Party: PartyClient,
		},
		&RecoveryPackageInstalled{
			Party: PartyHub,
		},
		&ChannelActive{
			ChannelPointHash:  backing.ChannelPoint.Hash,
			ChannelPointIndex: backing.ChannelPoint.Index,
		},
	} {
		_, _, err = coordinator.Apply(t.Context(), terms.ID, event)
		require.NoError(t, err)
	}

	return coordinator
}

// testTerms creates valid immutable terms for one channel kind.
func testTerms(t *testing.T, kind Kind) Terms {
	t.Helper()

	clientKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	hubKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	newPolicyKey := func(role byte) [33]byte {
		key := testPolicyPrivateKey(kind, role)
		var serialized [33]byte
		copy(serialized[:], key.PubKey().SerializeCompressed())

		return serialized
	}

	var clientNodeKey, hubNodeKey [33]byte
	copy(clientNodeKey[:], clientKey.PubKey().SerializeCompressed())
	copy(hubNodeKey[:], hubKey.PubKey().SerializeCompressed())

	terms := Terms{
		ID: ID{
			1,
			2,
			byte(kind),
		},
		Kind:   kind,
		Funder: PartyClient,
		PendingChannelID: [32]byte{
			4,
			5,
			byte(kind),
		},
		Capacity: btcutil.Amount(100_000),
		ReservedSCID: lnwire.ShortChannelID{
			BlockHeight: 16_000_000 + uint32(kind),
			TxIndex:     uint32(kind),
		}.ToUint64(),
		ClientNodeKey: clientNodeKey,
		HubNodeKey:    hubNodeKey,
		VTXO: VTXOTerms{
			ClientArkKey:     newPolicyKey(1),
			HubArkKey:        newPolicyKey(2),
			ArkOperatorKey:   newPolicyKey(3),
			ClientChannelKey: newPolicyKey(4),
			HubChannelKey:    newPolicyKey(5),
			FunderKey:        newPolicyKey(6),
			ChannelDelay:     144,
			FunderDelay:      576,
			MinExitDelay:     144,
		},
	}

	return terms
}

// testPolicyPrivateKey returns stable channel-policy keys so generic lifecycle
// fixtures can construct real signed backing transactions.
func testPolicyPrivateKey(kind Kind, role byte) *btcec.PrivateKey {
	seed := bytes.Repeat([]byte{role}, 32)
	seed[0] ^= byte(kind)
	key, _ := btcec.PrivKeyFromBytes(seed)

	return key
}

// testBinding creates one exact prepared OOR output for channel terms.
func testBinding(terms Terms) VTXOBinding {
	policy, pkScript, err := terms.VTXO.Artifacts()
	if err != nil {
		panic(err)
	}
	amount := terms.Capacity + 1_000
	tx := wire.NewMsgTx(2)
	tx.AddTxIn(&wire.TxIn{
		PreviousOutPoint: wire.OutPoint{
			Hash: chainhash.Hash{10, byte(terms.Kind)},
		},
	})
	tx.AddTxOut(&wire.TxOut{Value: 1, PkScript: []byte{0x51}})
	tx.AddTxOut(&wire.TxOut{Value: 2, PkScript: []byte{0x51}})
	tx.AddTxOut(&wire.TxOut{Value: int64(amount), PkScript: pkScript})
	var arkTransaction bytes.Buffer
	if err := tx.Serialize(&arkTransaction); err != nil {
		panic(err)
	}
	sessionID := [32]byte(tx.TxHash())

	return VTXOBinding{
		OORSessionID: sessionID,
		OutPoint: wire.OutPoint{
			Hash:  chainhash.Hash(sessionID),
			Index: 2,
		},
		Amount:         amount,
		ArkTransaction: arkTransaction.Bytes(),
		PolicyTemplate: policy,
		PkScript:       pkScript,
	}
}

// testBacking creates a signed single-input funding transaction.
func testBacking(t *testing.T, terms Terms, binding VTXOBinding) Backing {
	t.Helper()

	packet, err := psbt.New(nil, []*wire.TxOut{{
		Value:    int64(terms.Capacity),
		PkScript: []byte{0x51, 0x20, 1},
	}}, 2, 0, nil)
	require.NoError(t, err)
	template, err := NewBackingTemplate(packet, terms, binding)
	require.NoError(t, err)
	clientSig := signBacking(
		t, template, terms, PartyClient,
		testPolicyPrivateKey(terms.Kind, 4),
	)
	hubSig := signBacking(
		t, template, terms, PartyHub,
		testPolicyPrivateKey(terms.Kind, 5),
	)
	backing, err := template.Complete(terms, binding, clientSig, hubSig)
	require.NoError(t, err)

	return backing
}

// serializeTx serializes one witness transaction for a test fixture.
func serializeTx(t *testing.T, tx *wire.MsgTx) []byte {
	t.Helper()

	var buf bytes.Buffer
	require.NoError(t, tx.Serialize(&buf))

	return buf.Bytes()
}

// requireOneAction asserts and returns one emitted coordinator action.
func requireOneAction(t *testing.T, actions []Action) Action {
	t.Helper()
	require.Len(t, actions, 1)

	return actions[0]
}

// TestPostPONRFailureParksCommitGate proves a funding OOR that failed after its
// point of no return is recorded once, keeps the source unreleasable, survives
// the durable codec, and still lets a later finalized observation resolve it.
func TestPostPONRFailureParksCommitGate(t *testing.T) {
	t.Parallel()

	coordinator, err := NewCoordinator(newMemoryStore())
	require.NoError(t, err)
	terms := testTerms(t, KindPromotion)
	_, err = coordinator.Request(t.Context(), terms)
	require.NoError(t, err)
	binding := testBinding(terms)
	backing := testBacking(t, terms, binding)
	for _, event := range []Event{
		&BindVTXO{
			Binding: binding,
		},
		&BackingSigned{
			Backing: backing,
		},
		&FundingFinalized{
			Party: PartyClient,
		},
		&FundingFinalized{
			Party: PartyHub,
		},
	} {
		_, _, err = coordinator.Apply(t.Context(), terms.ID, event)
		require.NoError(t, err)
	}

	// The unknown outcome is a fact of its own: recording it emits no
	// action, so the commit handler that reports it cannot recurse.
	unresolved := &OORUnresolved{SessionID: binding.OORSessionID}
	record, actions, err := coordinator.Apply(
		t.Context(), terms.ID, unresolved,
	)
	require.NoError(t, err)
	require.Empty(t, actions)
	require.Equal(t, PhaseBackingReady, record.Snapshot.Phase)
	require.True(t, record.Snapshot.OORUnresolved)
	revision := record.Revision

	record, _, err = coordinator.Apply(t.Context(), terms.ID, unresolved)
	require.NoError(t, err)
	require.Equal(t, revision, record.Revision)

	// A replay only re-observes the session and knows the failure was
	// already reported.
	_, resumed, err := coordinator.Resume(t.Context(), terms.ID)
	require.NoError(t, err)
	commit, ok := requireOneAction(t, resumed).(*CommitOOR)
	require.True(t, ok)
	require.True(t, commit.Unresolved)

	blob, err := EncodeSnapshot(record.Snapshot)
	require.NoError(t, err)
	decoded, err := DecodeSnapshot(blob)
	require.NoError(t, err)
	require.True(t, decoded.OORUnresolved)
	require.True(t, snapshotsEqual(record.Snapshot, decoded))

	// The outputs may exist, so neither an abort nor a generic failure
	// may release the source.
	_, _, err = coordinator.Apply(t.Context(), terms.ID, &OORAborted{
		SessionID: binding.OORSessionID,
		Reason:    "operator rejected transfer",
	})
	require.ErrorContains(t, err, "after its point of no return")
	_, _, err = coordinator.Apply(t.Context(), terms.ID, &Fail{
		Reason: "operator rejected transfer",
	})
	require.ErrorContains(t, err, "after safety boundary")

	// Proof that the channel output exists resolves the gate.
	record, actions, err = coordinator.Apply(
		t.Context(), terms.ID, &OORFinalized{
			SessionID: binding.OORSessionID,
		},
	)
	require.NoError(t, err)
	require.False(t, record.Snapshot.OORUnresolved)
	require.True(t, record.Snapshot.OORFinalized)
	require.IsType(t, &PrepareRecovery{}, requireOneAction(t, actions))

	_, _, err = coordinator.Apply(t.Context(), terms.ID, unresolved)
	require.ErrorContains(t, err, "resolved OOR transfer unresolved")
}

// TestUnresolvedOORRequiresCommitGate rejects persisted snapshots that carry
// the unresolved fact outside the commit gate.
func TestUnresolvedOORRequiresCommitGate(t *testing.T) {
	t.Parallel()

	terms := testTerms(t, KindPromotion)
	binding := testBinding(terms)
	backing := testBacking(t, terms, binding)
	snapshot := Snapshot{
		Terms:                 terms,
		Phase:                 PhaseNegotiating,
		OORPreparationStarted: true,
		Source:                &binding,
		Backing:               &backing,
		OORUnresolved:         true,
	}
	_, err := RestoreState(snapshot)
	require.ErrorContains(t, err, "unfinished commit gate")

	snapshot.Phase = PhaseBackingReady
	snapshot.ClientFinalized = true
	snapshot.HubFinalized = true
	_, err = RestoreState(snapshot)
	require.NoError(t, err)
}

// TestFailedCooperativeCloseFallsBackToForceClose proves a signed close whose
// OOR failed before its point of no return can leave CoopCloseSigned at once
// through materialization, keeping the authorization until chain evidence
// decides which spend won.
func TestFailedCooperativeCloseFallsBackToForceClose(t *testing.T) {
	t.Parallel()

	terms, source, request, clientKey, hubKey, operatorKey :=
		testCooperativeCloseFixture(t, KindPromotion, 5_000)
	template, err := NewCooperativeCloseTemplate(
		terms, source, request, 70_000, 30_000, 5,
	)
	require.NoError(t, err)
	settlement := completeTestCooperativeClose(
		t, template, terms, source, request, clientKey, hubKey,
		operatorKey,
	)
	coordinator := activeCooperativeChannel(t, terms, source)
	_, _, err = coordinator.Apply(
		t.Context(), terms.ID, &RequestCooperativeClose{
			Request: request,
		},
	)
	require.NoError(t, err)

	// Before the authorization is signed there is no close to fail.
	failed := &CooperativeCloseFailed{TxID: settlement.TxID}
	_, _, err = coordinator.Apply(t.Context(), terms.ID, failed)
	require.ErrorContains(t, err, "does not match authorization")

	for _, event := range []Event{
		&CooperativeCloseSigned{
			Close: settlement,
		},
		&CooperativeCloseReady{
			Receipt: settlement.AuthorizationReceipt(),
		},
	} {
		_, _, err = coordinator.Apply(t.Context(), terms.ID, event)
		require.NoError(t, err)
	}

	var other chainhash.Hash
	other[0] = 1
	_, _, err = coordinator.Apply(
		t.Context(), terms.ID, &CooperativeCloseFailed{
			TxID: other,
		},
	)
	require.ErrorContains(t, err, "does not match authorization")

	record, actions, err := coordinator.Apply(
		t.Context(), terms.ID, failed,
	)
	require.NoError(t, err)
	require.Equal(t, PhaseMaterializing, record.Snapshot.Phase)
	require.NotNil(t, record.Snapshot.CooperativeClose)
	require.IsType(t, &PublishChannel{}, requireOneAction(t, actions))

	// A replay is idempotent and keeps resuming the publication.
	revision := record.Revision
	record, actions, err = coordinator.Apply(t.Context(), terms.ID, failed)
	require.NoError(t, err)
	require.Equal(t, revision, record.Revision)
	require.IsType(t, &PublishChannel{}, requireOneAction(t, actions))

	// The close may still be observed on chain if it somehow won.
	record, _, err = coordinator.Apply(
		t.Context(), terms.ID, &CooperativeCloseObserved{
			TxID: settlement.TxID,
		},
	)
	require.NoError(t, err)
	require.Equal(t, PhaseCoopClosePublished, record.Snapshot.Phase)
	_, _, err = coordinator.Apply(t.Context(), terms.ID, failed)
	require.ErrorContains(t, err, "cannot fall back")
}
