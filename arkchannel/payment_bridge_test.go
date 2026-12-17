package arkchannel

import (
	"testing"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/stretchr/testify/require"
)

// TestPaymentBridgeOutgoing proves the public preimage is durable before the
// private source can settle.
func TestPaymentBridgeOutgoing(t *testing.T) {
	snapshot, preimage := testPaymentBridgeSnapshot(t, PaymentOutgoing)
	state, err := NewPaymentBridgeState(snapshot)
	require.NoError(t, err)

	state = applyPaymentEvent(t, state, &PaymentSourcePrepared{})
	require.Equal(t, PaymentSourceReady, state.Snapshot().Phase)
	state = applyPaymentEvent(t, state, &PaymentSourceHTLCLocked{})
	require.Equal(t, PaymentSourceLocked, state.Snapshot().Phase)
	state = applyPaymentEvent(t, state, &PaymentDestinationStarted{
		ChannelID:       snapshot.ChannelID,
		DestinationSCID: snapshot.ReservedSCID,
	})
	require.Equal(t, PaymentDestinationInFlight, state.Snapshot().Phase)
	state = applyPaymentEvent(t, state, &PaymentDestinationSettled{
		Preimage: preimage,
	})
	require.Equal(t, PaymentPreimageKnown, state.Snapshot().Phase)
	require.Equal(t, preimage, *state.Snapshot().Preimage)
	state = applyPaymentEvent(t, state, &PaymentSourceSettled{})
	require.True(t, state.IsTerminal())
	require.Equal(t, PaymentCompleted, state.Snapshot().Phase)
}

// TestPaymentBridgeRequiresActiveChannel verifies an incoming registration
// cannot defer channel selection until the public HTLC arrives.
func TestPaymentBridgeRequiresActiveChannel(t *testing.T) {
	snapshot, _ := testPaymentBridgeSnapshot(t, PaymentIncoming)
	snapshot.ChannelID = ID{}
	_, err := NewPaymentBridgeState(snapshot)
	require.ErrorContains(t, err, "requires an active channel")
}

// TestPaymentBridgeCancelsRegisteredReceive verifies an unpaid channel
// reservation can terminate without a public circuit or destination dispatch.
func TestPaymentBridgeCancelsRegisteredReceive(t *testing.T) {
	snapshot, _ := testPaymentBridgeSnapshot(t, PaymentIncoming)
	state, err := NewPaymentBridgeState(snapshot)
	require.NoError(t, err)

	state = applyPaymentEvent(t, state, &PaymentDestinationFailed{
		Reason: "invoice expired",
	})
	state = applyPaymentEvent(t, state, &PaymentSourceFailed{})
	require.Equal(t, PaymentFailed, state.Snapshot().Phase)
	require.True(t, state.IsTerminal())
}

// TestPaymentBridgeRejectsFailureAfterPreimage proves a bridge never converts
// a known preimage into a failure path that could lose the source payment.
func TestPaymentBridgeRejectsFailureAfterPreimage(t *testing.T) {
	snapshot, preimage := testPaymentBridgeSnapshot(t, PaymentIncoming)
	state, err := NewPaymentBridgeState(snapshot)
	require.NoError(t, err)

	state = applyPaymentEvent(t, state, &PaymentSourceHTLCLocked{
		Circuit: &PaymentCircuit{
			IncomingChannelID: 1, IncomingHTLCID: 2,
			OutgoingSCID:   snapshot.ReservedSCID,
			IncomingExpiry: 1200,
		},
	})
	state = applyPaymentEvent(t, state, &PaymentDestinationStarted{
		ChannelID:       ID{2},
		DestinationSCID: snapshot.ReservedSCID + 1,
	})
	require.Equal(t, snapshot.ReservedSCID, state.Snapshot().ReservedSCID)
	require.Equal(
		t, snapshot.ReservedSCID+1, state.Snapshot().DestinationSCID,
	)
	state = applyPaymentEvent(t, state, &PaymentDestinationSettled{
		Preimage: preimage,
	})

	_, err = state.ProcessEvent(
		t.Context(), &PaymentDestinationFailed{
			Reason: "late failure",
		}, &PaymentBridgeEnvironment{
			PaymentHash: snapshot.PaymentHash,
		},
	)
	require.ErrorContains(t, err, "cannot fail after preimage")

	lock := &PaymentSourceHTLCLocked{Circuit: state.Snapshot().Circuit}
	state = applyPaymentEvent(t, state, lock)
	require.Equal(t, PaymentPreimageKnown, state.Snapshot().Phase)
	state = applyPaymentEvent(t, state, &PaymentInterventionRequired{
		Reason: "source unresolved",
	})
	state = applyPaymentEvent(t, state, &PaymentDestinationSettled{
		Preimage: preimage,
	})
	require.Equal(t, PaymentNeedsIntervention, state.Snapshot().Phase)
}

// TestPaymentBridgeRejectsInvalidCircuit checks both delivery and restart.
func TestPaymentBridgeRejectsInvalidCircuit(t *testing.T) {
	snapshot, _ := testPaymentBridgeSnapshot(t, PaymentIncoming)
	state, err := NewPaymentBridgeState(snapshot)
	require.NoError(t, err)
	for _, circuit := range []PaymentCircuit{
		{
			OutgoingSCID:   snapshot.ReservedSCID,
			IncomingExpiry: 1200,
		},
		{
			IncomingChannelID: 1,
			OutgoingSCID:      snapshot.ReservedSCID,
		},
		{
			IncomingChannelID: 1,
			OutgoingSCID:      43,
			IncomingExpiry:    1200,
		},
	} {
		_, err := state.ProcessEvent(
			t.Context(), &PaymentSourceHTLCLocked{
				Circuit: &circuit,
			},
			nil,
		)
		require.ErrorContains(t, err, "payment circuit")
		bad := state.Snapshot()
		bad.Phase, bad.Circuit = PaymentSourceLocked, &circuit
		_, err = RestorePaymentBridgeState(bad)
		require.ErrorContains(t, err, "payment circuit")
	}
}

// TestPaymentBridgeRejectedHold needs no source cleanup on a definite refusal.
func TestPaymentBridgeRejectedHold(t *testing.T) {
	snapshot, _ := testPaymentBridgeSnapshot(t, PaymentOutgoing)
	state, err := NewPaymentBridgeState(snapshot)
	require.NoError(t, err)
	state = applyPaymentEvent(t, state, &PaymentSourceUnavailable{
		Reason: "hold rejected",
	})
	require.Equal(t, PaymentFailed, state.Snapshot().Phase)
	require.True(t, state.IsTerminal())
}

// TestPaymentBridgeOutgoingSourceUnavailable proves client-side failure before
// the hold invoice locks cannot dispatch the public destination payment.
func TestPaymentBridgeOutgoingSourceUnavailable(t *testing.T) {
	snapshot, _ := testPaymentBridgeSnapshot(t, PaymentOutgoing)
	state, err := NewPaymentBridgeState(snapshot)
	require.NoError(t, err)
	state = applyPaymentEvent(t, state, &PaymentSourcePrepared{})
	state = applyPaymentEvent(t, state, &PaymentSourceUnavailable{
		Reason: "private route failed",
	})

	require.Equal(t, PaymentSourceFailing, state.Snapshot().Phase)
	require.Equal(t, "private route failed", state.Snapshot().Failure)

	_, err = state.ProcessEvent(
		t.Context(), &PaymentDestinationStarted{
			ChannelID:       snapshot.ChannelID,
			DestinationSCID: snapshot.ReservedSCID,
		}, &PaymentBridgeEnvironment{PaymentHash: snapshot.PaymentHash},
	)
	require.Error(t, err)
}

// TestSamePaymentBridgeTerms excludes worker-owned lifecycle fields while
// retaining all caller-owned reservation terms.
func TestSamePaymentBridgeTerms(t *testing.T) {
	snapshot, preimage := testPaymentBridgeSnapshot(t, PaymentIncoming)
	advanced := snapshot.Clone()
	advanced.Phase = PaymentPreimageKnown
	advanced.DestinationSCID = 44
	advanced.Circuit = &PaymentCircuit{IncomingChannelID: 1}
	advanced.Preimage = &preimage

	require.True(t, SamePaymentBridgeTerms(snapshot, advanced))
	advanced.ChannelID = ID{3}
	require.False(t, SamePaymentBridgeTerms(snapshot, advanced))
	advanced = snapshot.Clone()
	advanced.SourceAmount++
	require.False(t, SamePaymentBridgeTerms(snapshot, advanced))
	advanced = snapshot.Clone()
	advanced.PrivateCLTVDeltaBlocks++
	require.False(t, SamePaymentBridgeTerms(snapshot, advanced))
}

// TestPaymentBridgeRejectsChannelSubstitution verifies dispatch cannot move
// a held public payment to another channel.
func TestPaymentBridgeRejectsChannelSubstitution(t *testing.T) {
	snapshot, _ := testPaymentBridgeSnapshot(t, PaymentIncoming)
	state, err := NewPaymentBridgeState(snapshot)
	require.NoError(t, err)
	state = applyPaymentEvent(
		t, state, &PaymentSourceHTLCLocked{
			Circuit: &PaymentCircuit{
				IncomingChannelID: 1, IncomingExpiry: 1200,
				OutgoingSCID: snapshot.ReservedSCID,
			},
		},
	)
	_, err = state.ProcessEvent(t.Context(), &PaymentDestinationStarted{
		ChannelID: ID{3}, DestinationSCID: 43,
	}, &PaymentBridgeEnvironment{PaymentHash: snapshot.PaymentHash})
	require.ErrorContains(t, err, "changed channel")
}

func applyPaymentEvent(t *testing.T, state PaymentBridgeState,
	event PaymentBridgeEvent) PaymentBridgeState {

	t.Helper()
	transition, err := state.ProcessEvent(
		t.Context(), event, &PaymentBridgeEnvironment{
			PaymentHash: state.Snapshot().PaymentHash,
		},
	)
	require.NoError(t, err)
	next, ok := transition.NextState.(PaymentBridgeState)
	require.True(t, ok)

	return next
}

func testPaymentBridgeSnapshot(t *testing.T,
	direction PaymentDirection) (PaymentBridgeSnapshot, lntypes.Preimage) {

	t.Helper()
	clientKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	preimage := lntypes.Preimage{1, 2, 3}
	var clientNode [33]byte
	copy(clientNode[:], clientKey.PubKey().SerializeCompressed())
	snapshot := PaymentBridgeSnapshot{
		Direction: direction, PaymentHash: preimage.Hash(),
		ClientNodeKey: clientNode, ReservedSCID: 42,
		SourceAmount:      btcutil.Amount(2_100),
		DestinationAmount: btcutil.Amount(2_000),
		ServerFee:         btcutil.Amount(60),
		RoutingFeeBudget:  btcutil.Amount(40),
	}
	if direction == PaymentOutgoing {
		snapshot.ChannelID = ID{1}
		snapshot.PublicInvoice = "lnbcrt1test"
	} else {
		snapshot.ChannelID = ID{2}
		snapshot.SourceAmount = snapshot.DestinationAmount
		snapshot.PrivateCLTVDeltaBlocks = 616
		snapshot.ServerFee = 0
		snapshot.RoutingFeeBudget = 0
	}

	return snapshot, preimage
}
