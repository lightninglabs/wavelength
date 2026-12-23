package arkchannel

import (
	"context"
	"fmt"
	"testing"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

// serviceExecutor completes native callbacks through the public Service API.
type serviceExecutor struct {
	t           *testing.T
	service     *Service
	localParty  Party
	counts      map[string]int
	failPublish int
}

type staticFundingFinalizationSource struct {
	finalized bool
}

type recordingResumeExecutor struct {
	failID ID
	calls  []ID
}

func (e *serviceExecutor) handlers() ActionHandlers {
	return ActionHandlers{
		ValidatePreparedOOR: e.ValidatePreparedOOR,
		Execute:             e.Execute,
	}
}

func noOpHandlers() ActionHandlers {
	return ActionHandlers{
		ValidatePreparedOOR: func(context.Context, Terms,
			VTXOBinding) error {

			return nil
		},
		Execute: func(context.Context, ID, Action) error {
			return nil
		},
	}
}

// Execute records every replay and fails only the selected channel.
func (e *recordingResumeExecutor) Execute(_ context.Context, id ID,
	_ Action) error {

	e.calls = append(e.calls, id)
	if id == e.failID {
		return fmt.Errorf("injected channel failure")
	}

	return nil
}

// ValidatePreparedOOR accepts fixtures already covered by state validation.
func (*serviceExecutor) ValidatePreparedOOR(context.Context, Terms,
	VTXOBinding) error {

	return nil
}

// applyPartyEvent routes one simulated endpoint callback through the matching
// local or authenticated-peer service boundary.
func (e *serviceExecutor) applyPartyEvent(ctx context.Context, id ID,
	party Party, event Event) (Record, error) {

	if party == e.localParty {
		return e.service.ApplyLocalEvent(ctx, id, event)
	}

	return e.service.ApplyPeerEvent(ctx, id, event)
}

// FundingFinalized returns one fixed lnd database observation.
func (s *staticFundingFinalizationSource) FundingFinalized(context.Context,
	Terms, Backing) (bool, error) {

	return s.finalized, nil
}

// Execute simulates native lnd and materializer completion callbacks.
func (e *serviceExecutor) Execute(ctx context.Context, id ID,
	action Action) error {

	e.counts[fmt.Sprintf("%T", action)]++

	switch action := action.(type) {
	case *NegotiateFunding:
		backing := testBacking(e.t, action.Terms, action.Source)
		for _, fact := range []struct {
			party Party
			event Event
		}{
			{
				action.Terms.Funder,
				&BackingSigned{
					Backing: backing,
				},
			},
			{
				PartyClient,
				&FundingFinalized{
					Party: PartyClient,
				},
			},
			{
				PartyHub,
				&FundingFinalized{
					Party: PartyHub,
				},
			},
		} {
			if _, err := e.applyPartyEvent(
				ctx, id, fact.party, fact.event,
			); err != nil {
				return err
			}
		}

	case *CommitOOR:
		_, err := e.applyPartyEvent(
			ctx, id, action.Terms.Funder, &OORFinalized{
				SessionID: action.Source.OORSessionID,
			},
		)

		return err

	case *PrepareRecovery:
		for _, party := range []Party{PartyClient, PartyHub} {
			if _, err := e.applyPartyEvent(
				ctx, id, party, &RecoveryPackageInstalled{
					Party: party,
				},
			); err != nil {
				return err
			}
		}

		return nil

	case *AbortOOR:
		_, err := e.applyPartyEvent(
			ctx, id, action.Terms.Funder, &OORAborted{
				SessionID: action.Source.OORSessionID,
				Reason:    action.Reason,
			},
		)

		return err

	case *ActivateChannel:
		_, err := e.service.ApplyLocalEvent(ctx, id, &ChannelActive{
			ChannelPointHash:  action.Backing.ChannelPoint.Hash,
			ChannelPointIndex: action.Backing.ChannelPoint.Index,
		})

		return err

	case *CancelFunding:
		_, err := e.service.ApplyLocalEvent(ctx, id, &FundingCanceled{})

		return err

	case *PublishChannel:
		if e.failPublish > 0 {
			e.failPublish--

			return fmt.Errorf("injected handoff failure")
		}
		_, err := e.service.ApplyLocalEvent(ctx, id, &BackingPublished{
			TxID: action.Backing.ChannelPoint.Hash,
		})

		return err

	case *ForceCloseChannel:
		return nil

	default:
		return fmt.Errorf("unexpected service action %T", action)
	}

	return nil
}

// TestServiceReplaysSourceConflictAction proves repeating the same durable
// chain fact retries a backing publication that failed after state commit.
func TestServiceReplaysSourceConflictAction(t *testing.T) {
	t.Parallel()

	coordinator, err := NewCoordinator(newMemoryStore())
	require.NoError(t, err)
	executor := &serviceExecutor{
		t: t, counts: make(map[string]int), failPublish: 1,
	}
	service, err := NewService(
		PartyClient, coordinator, executor.handlers(),
	)
	require.NoError(t, err)
	executor.service = service
	executor.localParty = PartyClient
	terms := testTerms(t, KindPromotion)
	binding := testBinding(terms)
	_, err = service.PromoteVTXO(t.Context(), terms, binding)
	require.NoError(t, err)

	conflict := &SourceSpent{
		OutPoint: binding.OutPoint,
		SpendingTxID: chainhash.Hash{
			44,
		},
	}
	_, err = service.ApplyLocalEvent(t.Context(), terms.ID, conflict)
	require.ErrorContains(t, err, "injected handoff failure")
	record, err := service.GetChannel(t.Context(), terms.ID)
	require.NoError(t, err)
	require.Equal(t, PhaseMaterializing, record.Snapshot.Phase)

	// A delayed peer funding acknowledgement is not a request to
	// retry our local on-chain publication.
	record, err = service.ApplyPeerEvent(
		t.Context(), terms.ID, &FundingFinalized{
			Party: PartyHub,
		},
	)
	require.NoError(t, err)
	require.Equal(t, PhaseMaterializing, record.Snapshot.Phase)
	require.Equal(t, 1, executor.counts["*arkchannel.PublishChannel"])

	record, err = service.ApplyLocalEvent(t.Context(), terms.ID, conflict)
	require.NoError(t, err)
	require.Equal(t, PhaseOnChain, record.Snapshot.Phase)
	require.Equal(t, 2, executor.counts["*arkchannel.PublishChannel"])
	require.Equal(t, 1, executor.counts["*arkchannel.ForceCloseChannel"])
}

// TestServiceResumesMaterializationAction proves a retry cannot acknowledge a
// durable materializing state without re-running the failed handoff and
// publication action.
func TestServiceResumesMaterializationAction(t *testing.T) {
	t.Parallel()

	coordinator, err := NewCoordinator(newMemoryStore())
	require.NoError(t, err)
	executor := &serviceExecutor{
		t: t, counts: make(map[string]int),
	}
	service, err := NewService(
		PartyClient, coordinator, executor.handlers(),
	)
	require.NoError(t, err)
	executor.service = service
	executor.localParty = PartyClient

	terms := testTerms(t, KindPromotion)
	_, err = service.PromoteVTXO(
		t.Context(), terms, testBinding(terms),
	)
	require.NoError(t, err)
	executor.failPublish = 1

	_, err = service.Materialize(t.Context(), terms.ID)
	require.ErrorContains(t, err, "injected handoff failure")
	record, err := service.GetChannel(t.Context(), terms.ID)
	require.NoError(t, err)
	require.Equal(t, PhaseMaterializing, record.Snapshot.Phase)

	record, err = service.Materialize(t.Context(), terms.ID)
	require.NoError(t, err)
	require.Equal(t, PhaseOnChain, record.Snapshot.Phase)
	require.Equal(t, 2, executor.counts["*arkchannel.PublishChannel"])
}

// TestServicePromotesAndMaterializesVTXO verifies the compact public workflow
// drives callbacks without owning Lightning state.
func TestServicePromotesAndMaterializesVTXO(t *testing.T) {
	t.Parallel()

	coordinator, err := NewCoordinator(newMemoryStore())
	require.NoError(t, err)
	executor := &serviceExecutor{
		t:      t,
		counts: make(map[string]int),
	}
	service, err := NewService(
		PartyClient, coordinator, executor.handlers(),
	)
	require.NoError(t, err)
	executor.service = service
	executor.localParty = PartyClient

	terms := testTerms(t, KindPromotion)
	record, err := service.PromoteVTXO(
		t.Context(), terms, testBinding(terms),
	)
	require.NoError(t, err)
	require.Equal(t, PhaseActive, record.Snapshot.Phase)
	require.Equal(t, 1, executor.counts["*arkchannel.NegotiateFunding"])
	require.Equal(t, 1, executor.counts["*arkchannel.CommitOOR"])
	require.Equal(t, 1, executor.counts["*arkchannel.ActivateChannel"])

	record, err = service.PromoteVTXO(
		t.Context(), terms, testBinding(terms),
	)
	require.NoError(t, err)
	require.Equal(t, PhaseActive, record.Snapshot.Phase)
	require.Equal(t, 1, executor.counts["*arkchannel.NegotiateFunding"])
	require.Equal(t, 1, executor.counts["*arkchannel.CommitOOR"])
	require.Equal(t, 1, executor.counts["*arkchannel.ActivateChannel"])

	record, err = service.Materialize(t.Context(), terms.ID)
	require.NoError(t, err)
	require.Equal(t, PhaseOnChain, record.Snapshot.Phase)
}

// TestServiceSeparatesPromotionRegistrationFromBinding verifies two peers can
// persist identical terms before either one starts lnd negotiation.
func TestServiceSeparatesPromotionRegistrationFromBinding(t *testing.T) {
	t.Parallel()

	coordinator, err := NewCoordinator(newMemoryStore())
	require.NoError(t, err)
	executor := &serviceExecutor{
		t:      t,
		counts: make(map[string]int),
	}
	service, err := NewService(
		PartyClient, coordinator, executor.handlers(),
	)
	require.NoError(t, err)
	executor.service = service
	executor.localParty = PartyClient
	terms := testTerms(t, KindPromotion)

	record, err := service.RegisterPromotion(t.Context(), terms)
	require.NoError(t, err)
	require.Equal(t, PhaseRequested, record.Snapshot.Phase)
	require.Empty(t, executor.counts)

	record, err = service.BindPreparedOOR(
		t.Context(), terms.ID, testBinding(terms),
	)
	require.NoError(t, err)
	require.Equal(t, PhaseActive, record.Snapshot.Phase)
	require.Equal(t, 1, executor.counts["*arkchannel.NegotiateFunding"])
}

// TestServiceReconcilesFundingByChannelPoint proves a missed lnd callback is
// recoverable from the pending channel record keyed by signed backing.
func TestServiceReconcilesFundingByChannelPoint(t *testing.T) {
	t.Parallel()

	coordinator, err := NewCoordinator(newMemoryStore())
	require.NoError(t, err)
	service, err := NewService(
		PartyClient, coordinator, noOpHandlers(),
	)
	require.NoError(t, err)
	terms := testTerms(t, KindPromotion)
	_, err = service.RegisterPromotion(t.Context(), terms)
	require.NoError(t, err)
	binding := testBinding(terms)
	_, err = service.BindPreparedOOR(t.Context(), terms.ID, binding)
	require.NoError(t, err)
	backing := testBacking(t, terms, binding)
	_, err = service.ApplyLocalEvent(t.Context(), terms.ID, &BackingSigned{
		Backing: backing,
	})
	require.NoError(t, err)

	source := &staticFundingFinalizationSource{finalized: true}
	require.NoError(
		t,
		service.ReconcileFunding(t.Context(), source),
	)
	record, err := service.ApplyPeerEvent(
		t.Context(), terms.ID, &FundingFinalized{
			Party: PartyHub,
		},
	)
	require.NoError(t, err)
	require.True(t, record.Snapshot.ClientFinalized)
	require.True(t, record.Snapshot.HubFinalized)
	require.Equal(t, PhaseBackingReady, record.Snapshot.Phase)
	require.True(t, record.Snapshot.ReadyToCommitOOR())

	_, err = service.ObserveFundingFinalized(
		t.Context(), wire.OutPoint{
			Hash: [32]byte{99},
		},
	)
	require.ErrorIs(t, err, ErrNotFound)
}

// TestServiceEventAuthorityMatrix pins the owner of every durable event class.
// Party-bearing evidence may only be asserted by that authenticated side, and
// local subsystem observations never cross the peer ingress boundary.
func TestServiceEventAuthorityMatrix(t *testing.T) {
	t.Parallel()

	newService := func(localParty Party, terms Terms) *Service {
		coordinator, err := NewCoordinator(newMemoryStore())
		require.NoError(t, err)
		_, err = coordinator.Request(t.Context(), terms)
		require.NoError(t, err)
		service, err := NewService(
			localParty, coordinator, noOpHandlers(),
		)
		require.NoError(t, err)

		return service
	}

	promotion := testTerms(t, KindPromotion)
	clientService := newService(PartyClient, promotion)

	tests := []struct {
		name    string
		service *Service
		id      ID
		event   Event
		origin  eventOrigin
	}{
		{"prepare OOR", clientService, promotion.ID,
			&OORPreparationStarted{}, eventOriginLocal},
		{"bind VTXO", clientService, promotion.ID,
			&BindVTXO{}, eventOriginLocal},
		{"install backing", clientService, promotion.ID,
			&BackingSigned{}, eventOriginLocal},
		{"finalize OOR", clientService, promotion.ID,
			&OORFinalized{}, eventOriginLocal},
		{"abort OOR", clientService, promotion.ID,
			&OORAborted{}, eventOriginLocal},
		{"client funding finalized", clientService, promotion.ID,
			&FundingFinalized{
				Party: PartyClient,
			}, eventOriginLocal},
		{"hub funding finalized", clientService, promotion.ID,
			&FundingFinalized{
				Party: PartyHub,
			}, eventOriginPeer},
		{"client recovery ready", clientService, promotion.ID,
			&RecoveryPackageInstalled{
				Party: PartyClient,
			},
			eventOriginLocal},
		{"hub recovery ready", clientService, promotion.ID,
			&RecoveryPackageInstalled{
				Party: PartyHub,
			}, eventOriginPeer},
		{"request close", clientService, promotion.ID,
			&RequestCooperativeClose{}, eventOriginLocal},
		{"publish close", clientService, promotion.ID,
			&CooperativeClosePublished{}, eventOriginLocal},
		{"abort close", clientService, promotion.ID,
			&CooperativeCloseAborted{}, eventOriginLocal},
		{"close signed", clientService, promotion.ID,
			&CooperativeCloseSigned{}, eventOriginLocal},
		{"close receipt", clientService, promotion.ID,
			&CooperativeCloseReady{}, eventOriginLocal},
		{"close finalized", clientService, promotion.ID,
			&CooperativeCloseFinalized{}, eventOriginLocal},
		{"expire", clientService, promotion.ID,
			&ExpirePrePONR{}, eventOriginLocal},
		{"cancel funding", clientService, promotion.ID,
			&FundingCanceled{}, eventOriginLocal},
		{"activate", clientService, promotion.ID,
			&ChannelActive{}, eventOriginLocal},
		{"materialize", clientService, promotion.ID,
			&Materialize{}, eventOriginLocal},
		{"source expiring", clientService, promotion.ID,
			&SourceExpiring{}, eventOriginLocal},
		{"cooperative payout observed", clientService, promotion.ID,
			&CooperativeCloseObserved{}, eventOriginLocal},
		{"source spent", clientService, promotion.ID,
			&SourceSpent{}, eventOriginLocal},
		{"backing published", clientService, promotion.ID,
			&BackingPublished{}, eventOriginLocal},
		{"backing observed", clientService, promotion.ID,
			&BackingObserved{}, eventOriginLocal},
		{"channel closed", clientService, promotion.ID,
			&ChannelClosed{}, eventOriginLocal},
		{
			"fail",
			clientService,
			promotion.ID,
			&Fail{},
			eventOriginLocal,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			require.NoError(
				t,
				test.service.authorizeEvent(
					t.Context(), test.id, test.event,
					test.origin,
				),
			)

			wrongOrigin := eventOriginLocal
			if test.origin == eventOriginLocal {
				wrongOrigin = eventOriginPeer
			}
			require.Error(
				t,
				test.service.authorizeEvent(
					t.Context(), test.id, test.event,
					wrongOrigin,
				),
			)
		})
	}
}

// TestHubPayoutAuthority checks both sides of the no-payout exception.
func TestHubPayoutAuthority(t *testing.T) {
	t.Parallel()

	for _, payout := range []bool{false, true} {
		t.Run(fmt.Sprintf("payout=%t", payout), func(t *testing.T) {
			terms, source, req, client, hub, op :=
				testCooperativeCloseFixture(
					t, KindPromotion, 5_000,
				)
			c := activeCooperativeChannel(t, terms, source)
			service, err := NewService(PartyHub, c, noOpHandlers())
			require.NoError(t, err)
			ctx := t.Context()
			published := &CooperativeClosePublished{}
			check := func(origin eventOrigin) error {
				return service.authorizeEvent(
					ctx, terms.ID, published, origin,
				)
			}
			require.Error(t, check(eventOriginPeer))
			_, _, err = c.Apply(
				ctx, terms.ID, &RequestCooperativeClose{
					Request: req,
				},
			)
			require.NoError(t, err)
			hubShare := terms.Capacity
			if payout {
				hubShare /= 3
			} else {
				hubShare = 0
			}
			template, err := NewCooperativeCloseTemplate(
				terms, source, req, terms.Capacity-hubShare,
				hubShare, 5,
			)
			require.NoError(t, err)
			closeTx := completeTestCooperativeClose(
				t, template, terms, source, req, client, hub,
				op,
			)
			_, _, err = c.Apply(
				ctx, terms.ID, &CooperativeCloseSigned{
					Close: closeTx,
				},
			)
			require.NoError(t, err)
			if payout {
				require.Error(t, check(eventOriginPeer))
				require.NoError(t, check(eventOriginLocal))

				return
			}
			require.NoError(t, check(eventOriginPeer))
			require.Error(t, check(eventOriginLocal))
		})
	}
}

// TestServiceResumeIsolatesChannelFailures proves one corrupt or unavailable
// channel cannot prevent independent durable channels from replaying.
func TestServiceResumeIsolatesChannelFailures(t *testing.T) {
	t.Parallel()

	coordinator, err := NewCoordinator(newMemoryStore())
	require.NoError(t, err)
	first := testTerms(t, KindPromotion)
	second := testTerms(t, KindPromotion)
	second.ID[0] = 2
	second.PendingChannelID[0] = 6
	second.ReservedSCID += 1 << 16
	for _, terms := range []Terms{first, second} {
		_, err := coordinator.Request(t.Context(), terms)
		require.NoError(t, err)
		_, actions, err := coordinator.Apply(
			t.Context(), terms.ID, &BindVTXO{
				Binding: testBinding(terms),
			},
		)
		require.NoError(t, err)
		require.Len(t, actions, 1)
	}

	executor := &recordingResumeExecutor{failID: first.ID}
	service, err := NewService(
		PartyClient, coordinator, ActionHandlers{
			Execute: executor.Execute,
		},
	)
	require.NoError(t, err)
	err = service.Resume(t.Context())

	var failures *ResumeFailures
	require.ErrorAs(t, err, &failures)
	require.Len(t, failures.Failures, 1)
	require.Equal(t, first.ID, failures.Failures[0].ChannelID)
	require.ErrorContains(
		t, failures.Failures[0].Err, "injected channel failure",
	)
	require.ElementsMatch(t, []ID{first.ID, second.ID}, executor.calls)
}

var _ FundingFinalizationSource = (*staticFundingFinalizationSource)(nil)

// stubClientHandlers returns a complete client handler set whose callbacks
// succeed without side effects, so a test can replace only the ones it needs.
func stubClientHandlers() ActionHandlers {
	return ActionHandlers{
		ConfirmBacking: func(chainhash.Hash) error {
			return nil
		},
		CancelChannel: func(context.Context, ID, Terms, VTXOBinding,
			*Backing, string) error {

			return nil
		},
		NegotiateChannel: func(context.Context, ID, Terms,
			VTXOBinding) error {

			return nil
		},
		PrepareChannelRecovery: func(context.Context, ID, Terms,
			VTXOBinding) error {

			return nil
		},
		ValidatePreparedOOR: func(context.Context, Terms,
			VTXOBinding) error {

			return nil
		},
		HandoffChannel: func(wire.OutPoint) error {
			return nil
		},
		EnsureForceCloseChannel: func(wire.OutPoint) error {
			return nil
		},
		NegotiateCooperativeClose: func(context.Context, ID, Terms,
			VTXOBinding, Backing, CooperativeCloseRequest) error {

			return nil
		},
		PublishCooperativeClose: func(context.Context, ID, Terms,
			VTXOBinding, CooperativeClose) error {

			return nil
		},
		FinalizeCooperativeClose: func(context.Context, ID, Terms,
			Backing, VTXOBinding, CooperativeCloseRequest,
			CooperativeClose) error {

			return nil
		},
	}
}

// TestServiceReportsPostPONRFailureOnce proves the commit gate records a
// post-PONR OOR failure as an unknown outcome and reports it once, instead of
// failing every later replay of the same terminal session.
func TestServiceReportsPostPONRFailureOnce(t *testing.T) {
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
	} {
		_, _, err = coordinator.Apply(t.Context(), terms.ID, event)
		require.NoError(t, err)
	}

	// The OOR session failed after the operator co-signed it, so every
	// observation returns the same post-PONR failure.
	commits := 0
	handlers := stubClientHandlers()
	handlers.CommitPreparedOOR = func(context.Context, ID, Terms,
		VTXOBinding) error {

		commits++

		return fmt.Errorf("observe session: %w", ErrOORPostPONRFailure)
	}
	service, err := NewService(PartyClient, coordinator, handlers)
	require.NoError(t, err)

	_, err = service.ApplyPeerEvent(
		t.Context(), terms.ID, &FundingFinalized{
			Party: PartyHub,
		},
	)
	require.ErrorIs(t, err, ErrOORPostPONRFailure)
	require.Equal(t, 1, commits)

	record, err := service.GetChannel(t.Context(), terms.ID)
	require.NoError(t, err)
	require.Equal(t, PhaseBackingReady, record.Snapshot.Phase)
	require.True(t, record.Snapshot.OORUnresolved)

	// Later replays still observe the session and keep failing, so a
	// resume worker retries until an incoming self-transfer resolves
	// it, but they do not record the outcome again.
	for range 2 {
		_, err = service.ResumeChannelAction(t.Context(), terms.ID)
		require.ErrorIs(t, err, ErrOORPostPONRFailure)
		require.ErrorContains(t, err, "awaiting resolution")
	}
	require.Equal(t, 3, commits)
	unchanged, err := service.GetChannel(t.Context(), terms.ID)
	require.NoError(t, err)
	require.Equal(t, record.Revision, unchanged.Revision)
	require.ErrorIs(t, service.Resume(t.Context()), ErrOORPostPONRFailure)
	require.Equal(t, 4, commits)

	// Any other observation error is still reported.
	handlers.CommitPreparedOOR = func(context.Context, ID, Terms,
		VTXOBinding) error {

		return fmt.Errorf("OOR actor unavailable")
	}
	require.NoError(t, service.SetHandlers(handlers))
	_, err = service.ResumeChannelAction(t.Context(), terms.ID)
	require.ErrorContains(t, err, "OOR actor unavailable")
}

// TestCooperativeCloseFailedRequiresLocalClientEvidence proves only the
// client's own close OOR can assert a pre-PONR close failure.
func TestCooperativeCloseFailedRequiresLocalClientEvidence(t *testing.T) {
	t.Parallel()

	terms := testTerms(t, KindPromotion)
	failed := &CooperativeCloseFailed{}
	for _, tc := range []struct {
		party  Party
		origin eventOrigin
		ok     bool
	}{
		{
			party:  PartyClient,
			origin: eventOriginLocal,
			ok:     true,
		},
		{
			party:  PartyClient,
			origin: eventOriginPeer,
		},
		{
			party:  PartyHub,
			origin: eventOriginLocal,
		},
		{
			party:  PartyHub,
			origin: eventOriginPeer,
		},
	} {
		coordinator, err := NewCoordinator(newMemoryStore())
		require.NoError(t, err)
		_, err = coordinator.Request(t.Context(), terms)
		require.NoError(t, err)
		service, err := NewService(tc.party, coordinator)
		require.NoError(t, err)

		err = service.authorizeEvent(
			t.Context(), terms.ID, failed, tc.origin,
		)
		if tc.ok {
			require.NoError(t, err)
		} else {
			require.Error(t, err)
		}
	}
}
