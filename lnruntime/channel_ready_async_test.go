package lnruntime

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/btcsuite/btcd/wire/v2"
	"github.com/btcsuite/btclog/v2"
	"github.com/lightninglabs/wavelength/arkchannel"
	"github.com/lightninglabs/wavelength/baselib/actor"
	"github.com/lightninglabs/wavelength/db"
	"github.com/lightninglabs/wavelength/db/actordelivery"
	adsqlc "github.com/lightninglabs/wavelength/db/actordelivery/sqlc"
	mailboxpb "github.com/lightninglabs/wavelength/mailbox/pb"
	"github.com/lightningnetwork/lnd/clock"
	lndfunding "github.com/lightningnetwork/lnd/funding"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

// TestChannelReadyDoesNotBlockPeerLane proves a peer's channel_ready that
// arrives before this node's backing is virtually confirmed stays unacked
// while lnd parks it, and completes after confirmation.
func TestChannelReadyDoesNotBlockPeerLane(t *testing.T) {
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

	pendingID := lndfunding.PendingChanID{1, 7, 4, 3}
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
	require.NoError(
		t, alice.runtime.Funding().FinalizeBacking(
			pendingID, packet, funding,
		),
	)
	_ = awaitFinalized(t, alice, flow.Errors)
	_ = awaitFinalized(t, bob, nil)

	// Bob has not confirmed the backing, so lnd's discovery signal for the
	// channel has not fired and channel_ready parks behind it. The channel
	// itself is known, so the message must not be dropped as stale.
	point := wire.OutPoint{
		Hash:  funding.Transaction.TxHash(),
		Index: funding.OutputIndex,
	}
	chanID := lnwire.NewChanIDFromOutPoint(point)
	_, err = bob.db.ChannelStateDB().FetchChannelByID(chanID)
	require.NoError(t, err)
	ready := lnwire.NewChannelReady(chanID, testIntentKey(t).PubKey())

	// The caller's context ends the wait, and the error keeps the durable
	// envelope unacked so the message survives a crash in this window.
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	err = bob.runtime.HandlePeerMessage(ctx, ready, bob.peer)
	require.ErrorIs(t, err, context.DeadlineExceeded)

	// Once the backing is confirmed, the redelivered message completes.
	require.NoError(
		t, bob.runtime.Funding().ConfirmBacking(point.Hash),
	)
	done := make(chan error, 1)
	go func() {
		done <- bob.runtime.HandlePeerMessage(
			t.Context(), ready, bob.peer,
		)
	}()
	select {
	case err := <-done:
		require.NoError(t, err)

	case <-time.After(5 * time.Second):
		t.Fatal("redelivered channel_ready did not complete")
	}
}

// TestChannelReadyLane proves a parked channel_ready cannot hold the peer's
// shared funding lane, and that it stays ordered after its funding_signed.
func TestChannelReadyLane(t *testing.T) {
	t.Parallel()

	id := lnwire.ChannelID{7}
	key := testIntentKey(t).PubKey()
	shared, ok := peerMessageLane("peer", &lnwire.OpenChannel{})
	require.True(t, ok)
	ready, ok := peerMessageLane("peer", lnwire.NewChannelReady(id, key))
	require.True(t, ok)
	signed, ok := peerMessageLane("peer", &lnwire.FundingSigned{ChanID: id})
	require.True(t, ok)
	other, ok := peerMessageLane(
		"peer",
		lnwire.NewChannelReady(
			lnwire.ChannelID{8}, key,
		),
	)
	require.True(t, ok)

	require.Equal(t, signed, ready)
	require.NotEqual(t, shared, ready)
	require.NotEqual(t, other, ready)
}

// TestHeldChannelReadyLeavesWorkersFree proves a peer that opens many
// channels cannot take every ingress worker with channel_ready messages that
// wait for confirmation: an unrelated lane still makes progress.
func TestHeldChannelReadyLeavesWorkersFree(t *testing.T) {
	t.Parallel()

	rawStore := db.NewTestDB(t)
	actorQueries := adsqlc.New(rawStore.DB)
	actorDB := db.NewTransactionExecutor(
		rawStore.BaseDB,
		func(tx *sql.Tx) actordelivery.ActorDeliveryQueries {
			return actorQueries.WithTx(tx)
		},
		btclog.Disabled,
	)
	store := actordelivery.NewTxAwareActorDeliveryStore(
		actorDB, rawStore.BaseDB, clock.NewDefaultClock(),
	)

	funding := &FundingRuntime{}
	peerKey := testIntentKey(t).PubKey()
	release := make(chan struct{})
	pinged := make(chan struct{}, 1)
	ingress, err := newPeerMessageIngress(
		PeerMessageIngressConfig{
			ActorID: "test-held-ready",
			Store:   store,
			Handler: func(ctx context.Context,
				message lnwire.Message) error {

				if _, ok := message.(*lnwire.ChannelReady); ok {
					return funding.waitHeld(
						ctx, peerKey, func() error {
							<-release

							return nil
						},
					)
				}
				pinged <- struct{}{}

				return nil
			},
		},
		func(error, int) (bool, time.Duration) {
			return true, 10 * time.Millisecond
		},
	)
	require.NoError(t, err)
	t.Cleanup(func() {
		close(release)
		ctx, cancel := context.WithTimeout(
			context.Background(), 5*time.Second,
		)
		defer cancel()

		require.NoError(t, ingress.StopAndWait(ctx))
	})

	dispatch := ingress.Dispatcher()
	send := func(message lnwire.Message) {
		payload, err := MarshalPeerMessage(message)
		require.NoError(t, err)
		body, err := anypb.New(&wrapperspb.BytesValue{Value: payload})
		require.NoError(t, err)
		require.NoError(
			t,
			store.ExecTx(
				t.Context(), false,
				func(txCtx context.Context,
					_ actor.DeliveryStore) error {

					return dispatch(
						txCtx, &mailboxpb.Envelope{
							Body: body,
						},
					)
				},
			),
		)
	}

	// More held channel_ready messages than the ingress has workers.
	for i := 0; i < 2*peerMessageWorkers; i++ {
		id := lnwire.ChannelID{byte(i + 1)}
		send(lnwire.NewChannelReady(id, peerKey))
	}
	send(lnwire.NewPing(0))

	select {
	case <-pinged:
	case <-time.After(5 * time.Second):
		t.Fatal("held channel_ready messages starved another lane")
	}
}
