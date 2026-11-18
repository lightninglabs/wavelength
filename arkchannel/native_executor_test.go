package arkchannel

import (
	"context"
	"testing"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

type actionHandlerHarness struct {
	confirmed    chainhash.Hash
	negotiatedID ID
	committedID  ID
	abortedID    ID
	cancelledID  ID
	publishedID  ID
	recoveryID   ID
	handedOff    wire.OutPoint
	forceClosed  wire.OutPoint
	closeID      ID
	validations  int
}

func (h *actionHandlerHarness) handlers() ActionHandlers {
	return ActionHandlers{
		ConfirmBacking: func(txID chainhash.Hash) error {
			h.confirmed = txID

			return nil
		},
		CancelChannel: func(_ context.Context, id ID, _ Terms,
			_ VTXOBinding, _ *Backing, _ string) error {

			h.cancelledID = id

			return nil
		},
		NegotiateChannel: func(_ context.Context, id ID, _ Terms,
			_ VTXOBinding) error {

			h.negotiatedID = id

			return nil
		},
		PrepareChannelRecovery: func(_ context.Context, id ID, _ Terms,
			_ VTXOBinding) error {

			h.recoveryID = id

			return nil
		},
		ValidatePreparedOOR: func(context.Context, Terms,
			VTXOBinding) error {

			h.validations++

			return nil
		},
		CommitPreparedOOR: func(_ context.Context, id ID, _ Terms,
			_ VTXOBinding) error {

			h.committedID = id

			return nil
		},
		AbortPreparedOOR: func(_ context.Context, id ID, _ Terms,
			_ VTXOBinding, _ string) error {

			h.abortedID = id

			return nil
		},
		HandoffChannel: func(point wire.OutPoint) error {
			h.handedOff = point

			return nil
		},
		MaterializeChannel: func(_ context.Context, id ID, _ Terms,
			_ VTXOBinding, _ Backing) error {

			h.publishedID = id

			return nil
		},
		EnsureForceCloseChannel: func(point wire.OutPoint) error {
			h.forceClosed = point

			return nil
		},
		NegotiateCooperativeClose: func(_ context.Context, id ID,
			_ Terms, _ VTXOBinding, _ Backing,
			_ CooperativeCloseRequest) error {

			h.closeID = id

			return nil
		},
		PublishCooperativeClose: func(_ context.Context, id ID, _ Terms,
			_ VTXOBinding, _ CooperativeClose) error {

			h.closeID = id

			return nil
		},
		FinalizeCooperativeClose: func(_ context.Context, id ID,
			_ Terms, _ Backing, _ VTXOBinding,
			_ CooperativeCloseRequest, _ CooperativeClose) error {

			h.closeID = id

			return nil
		},
	}
}

func TestActionHandlersRouteSubsystemBoundaries(t *testing.T) {
	t.Parallel()

	coord, err := NewCoordinator(newMemoryStore())
	require.NoError(t, err)
	h := &actionHandlerHarness{}
	service, err := NewService(PartyClient, coord, h.handlers())
	require.NoError(t, err)

	terms := testTerms(t, KindPromotion)
	source := testBinding(terms)
	backing := testBacking(t, terms, source)

	require.NoError(
		t,
		service.executeAction(
			t.Context(), terms.ID, &NegotiateFunding{
				Terms:  terms,
				Source: source,
			},
		),
	)
	require.Equal(t, terms.ID, h.negotiatedID)

	require.NoError(
		t,
		service.executeAction(
			t.Context(), terms.ID, &CommitOOR{
				Terms:  terms,
				Source: source,
			},
		),
	)
	require.Equal(t, terms.ID, h.committedID)

	require.NoError(
		t,
		service.executeAction(
			t.Context(), terms.ID, &AbortOOR{
				Terms:  terms,
				Source: source,
				Reason: "peer rejected",
			},
		),
	)
	require.Equal(t, terms.ID, h.abortedID)

	require.NoError(
		t,
		service.executeAction(
			t.Context(), terms.ID, &CancelFunding{
				Terms:   terms,
				Backing: &backing,
			},
		),
	)
	require.Equal(t, terms.ID, h.cancelledID)

	require.NoError(
		t,
		service.executeAction(
			t.Context(), terms.ID, &ActivateChannel{
				Terms:   terms,
				Backing: backing,
			},
		),
	)
	require.Equal(t, backing.ChannelPoint.Hash, h.confirmed)

	require.NoError(
		t,
		service.executeAction(
			t.Context(), terms.ID, &PublishChannel{
				Terms:   terms,
				Source:  source,
				Backing: backing,
			},
		),
	)
	require.Equal(t, terms.ID, h.publishedID)
	require.Equal(t, backing.ChannelPoint, h.handedOff)
}

func TestActionHandlersFenceOORActionsToFunder(t *testing.T) {
	t.Parallel()

	coord, err := NewCoordinator(newMemoryStore())
	require.NoError(t, err)
	h := &actionHandlerHarness{}
	handlers := h.handlers()
	handlers.NegotiateChannel = nil
	handlers.PrepareChannelRecovery = nil
	service, err := NewService(PartyHub, coord, handlers)
	require.NoError(t, err)

	terms := testTerms(t, KindPromotion)
	source := testBinding(terms)
	require.NoError(
		t,
		service.validatePreparedOOR(
			t.Context(), terms, source,
		),
	)
	require.Zero(t, h.validations)

	for _, action := range []Action{
		&NegotiateFunding{
			Terms:  terms,
			Source: source,
		},
		&PrepareRecovery{
			Terms:  terms,
			Source: source,
		},
		&CommitOOR{
			Terms:  terms,
			Source: source,
		},
		&AbortOOR{
			Terms:  terms,
			Source: source,
			Reason: "test abort",
		},
	} {
		require.NoError(
			t,
			service.executeAction(
				t.Context(), terms.ID, action,
			),
		)
	}
	require.Zero(t, h.negotiatedID)
	require.Zero(t, h.recoveryID)
	require.Zero(t, h.committedID)
	require.Zero(t, h.abortedID)

	backing := testBacking(t, terms, source)
	require.NoError(
		t,
		service.executeAction(
			t.Context(), terms.ID, &PublishChannel{
				Terms:   terms,
				Source:  source,
				Backing: backing,
			},
		),
	)
	require.Equal(t, backing.ChannelPoint, h.handedOff)
	require.Equal(t, terms.ID, h.publishedID)
}
