package lnruntime

import (
	"testing"
	"time"

	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightninglabs/wavelength/arkchannel"
	lndfunding "github.com/lightningnetwork/lnd/funding"
	"github.com/stretchr/testify/require"
)

// TestCancelBackingAfterPeerErrorDroppedIntent proves a responder settles its
// cancellation once lnd dropped the reservation on the opener's funding error.
// The restart path reaches the same result through a detached backing.
func TestCancelBackingAfterPeerErrorDroppedIntent(t *testing.T) {
	t.Parallel()

	alice := newFundingFlowNode(t, arkchannel.PartyClient)
	bob := newFundingFlowNode(t, arkchannel.PartyHub)
	connectFundingFlowNodes(t, alice, bob)
	require.NoError(t, alice.runtime.Start())
	require.NoError(t, bob.runtime.Start())
	t.Cleanup(func() {
		require.NoError(t, alice.runtime.Stop())
		require.NoError(t, bob.runtime.Stop())
	})

	pendingID := lndfunding.PendingChanID{1, 7, 4, 4}
	record := fundingIntentRecord(t, bob, alice, pendingID)
	alice.intents.record = record
	bob.intents.record = record

	flow, err := alice.runtime.Funding().OpenChannel(FundingOpenRequest{
		Peer:             alice.peer,
		PendingChannelID: pendingID,
		Capacity:         testFundingCapacity,
		PushAmount:       record.Snapshot.Terms.InitialPushAmount(),
	})
	require.NoError(t, err)
	packet := awaitFundingPSBT(t, flow)
	funding, _ := completeChannelBacking(t, packet, record, bob, alice)
	require.NoError(t, bob.runtime.Funding().RegisterBacking(funding))
	point := wire.OutPoint{
		Hash:  funding.Transaction.TxHash(),
		Index: funding.OutputIndex,
	}

	// The opener cancels first. Its lnd fails the flow and sends a funding
	// error that makes the responder's lnd cancel its reservation.
	bobKey, aliceKey := bob.key.PubKey(), alice.key.PubKey()
	require.NoError(
		t, alice.runtime.Funding().CancelBacking(
			pendingID, &point, bobKey,
		),
	)
	require.Eventually(t, func() bool {
		return !bob.runtime.Funding().IsPendingChannel(
			pendingID, bob.peer,
		)
	}, 5*time.Second, 10*time.Millisecond)

	// Without the remote key the intent's absence stays unproven.
	require.ErrorContains(
		t, bob.runtime.Funding().CancelBacking(pendingID, &point, nil),
		"reconcile missing funding intent",
	)

	require.NoError(
		t, bob.runtime.Funding().CancelBacking(
			pendingID, &point, aliceKey,
		),
	)
	require.NoError(
		t, bob.runtime.Funding().CancelBacking(
			pendingID, &point, aliceKey,
		),
	)
	reservation := bob.runtime.Funding().localPendingIDs[pendingID]
	require.Equal(t, point, reservation.detached)
}
