package lnruntime

import (
	"context"
	"database/sql"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/btcsuite/btclog/v2"
	"github.com/lightninglabs/wavelength/baselib/actor"
	"github.com/lightninglabs/wavelength/db"
	"github.com/lightninglabs/wavelength/db/actordelivery"
	adsqlc "github.com/lightninglabs/wavelength/db/actordelivery/sqlc"
	mailboxpb "github.com/lightninglabs/wavelength/mailbox/pb"
	"github.com/lightningnetwork/lnd/clock"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/anypb"
)

// TestPeerMessageIngressDefersLNDUntilCommit proves mailbox ingress only
// stages BOLT traffic in the outer transaction. Native lnd may synchronously
// produce a durable reply, so its handler must not run while that transaction
// still owns SQLite's writer lock.
func TestPeerMessageIngressDefersLNDUntilCommit(t *testing.T) {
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

	handled := make(chan *lnwire.Ping, 1)
	ingress, err := NewPeerMessageIngress(PeerMessageIngressConfig{
		ActorID: "test-peer-ingress",
		Store:   store,
		Handler: func(_ context.Context, message lnwire.Message) error {
			ping, ok := message.(*lnwire.Ping)
			if !ok {
				return nil
			}
			handled <- ping

			return nil
		},
	})
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(
			context.Background(), 5*time.Second,
		)
		defer cancel()

		require.NoError(t, ingress.StopAndWait(ctx))
	})
	payload, err := MarshalPeerMessage(lnwire.NewPing(11))
	require.NoError(t, err)
	body, err := anypb.New(PeerEvent{Payload: payload}.Envelope())
	require.NoError(t, err)
	envelope := &mailboxpb.Envelope{Body: body}

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	staged := make(chan struct{})
	releaseCommit := make(chan struct{})
	dispatchResult := make(chan error, 1)
	dispatch := ingress.Dispatcher()
	go func() {
		dispatchResult <- store.ExecTx(
			ctx, false, func(txCtx context.Context,
				_ actor.DeliveryStore) error {

				if err := dispatch(
					txCtx, envelope,
				); err != nil {
					return err
				}
				close(staged)

				select {
				case <-releaseCommit:
					return nil

				case <-txCtx.Done():
					return txCtx.Err()
				}
			},
		)
	}()

	select {
	case <-staged:
	case <-ctx.Done():
		t.Fatal("peer message was not staged")
	}

	select {
	case <-handled:
		t.Fatal("lnd handler ran before ingress transaction committed")

	case <-time.After(100 * time.Millisecond):
	}

	close(releaseCommit)
	select {
	case err := <-dispatchResult:
		require.NoError(t, err)

	case <-ctx.Done():
		t.Fatal("ingress transaction did not commit")
	}

	select {
	case ping := <-handled:
		require.EqualValues(t, 11, ping.NumPongBytes)

	case <-ctx.Done():
		t.Fatal("committed peer message was not handled")
	}
}

// TestPeerMessageIngressParksOrderedLane proves an obsolete open does not
// block funding, but ChannelReady cannot overtake a retrying FundingSigned.
func TestPeerMessageIngressParksOrderedLane(t *testing.T) {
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

	const failuresBeforeReady = 7
	attempts := 0
	handled := make(chan lnwire.MessageType, 2)
	ingress, err := newPeerMessageIngress(
		PeerMessageIngressConfig{
			ActorID: "test-peer-ingress-park",
			Store:   store,
			Handler: func(_ context.Context,
				message lnwire.Message) error {

				switch message.(type) {
				case *lnwire.OpenChannel:
					// A consumed duplicate open returns
					// nil and does not block the lane.
					return nil

				case *lnwire.FundingSigned:
					attempts++
					if attempts <= failuresBeforeReady {
						return fmt.Errorf(
							"endpoint unavailable")
					}
				}
				handled <- message.MsgType()

				return nil
			},
		},
		func(error, int) (bool, time.Duration) {
			return true, time.Millisecond
		},
	)
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(
			context.Background(), 5*time.Second,
		)
		defer cancel()

		require.NoError(t, ingress.StopAndWait(ctx))
	})
	dispatch := ingress.Dispatcher()
	key := testIntentKey(t).PubKey()
	id := lnwire.ChannelID{1}
	for _, message := range []lnwire.Message{
		&lnwire.OpenChannel{
			FundingKey: key, RevocationPoint: key,
			PaymentPoint: key, DelayedPaymentPoint: key,
			HtlcPoint: key, FirstCommitmentPoint: key,
		},
		&lnwire.FundingSigned{
			ChanID: id,
		},
		lnwire.NewChannelReady(id, key),
	} {
		payload, err := MarshalPeerMessage(message)
		require.NoError(t, err)
		body, err := anypb.New(PeerEvent{Payload: payload}.Envelope())
		require.NoError(t, err)
		err = store.ExecTx(
			t.Context(), false,
			func(txCtx context.Context,
				_ actor.DeliveryStore) error {

				return dispatch(txCtx, &mailboxpb.Envelope{
					Body: body,
				})
			},
		)
		require.NoError(t, err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	for _, expected := range []lnwire.MessageType{
		lnwire.MsgFundingSigned, lnwire.MsgChannelReady,
	} {
		select {
		case actual := <-handled:
			require.Equal(t, expected, actual)

		case <-ctx.Done():
			t.Fatal("parked peer message did not resume")
		}
	}
	require.Equal(t, failuresBeforeReady+1, attempts)
	deadLetters, err := store.ListDeadLetters(
		t.Context(),
		"test-peer-ingress-park", 10,
	)
	require.NoError(t, err)
	require.Empty(t, deadLetters)
}

// TestPeerMessageIngressIsolatesChannelLanes proves a blocked channel keeps
// its own FIFO order without delaying another channel on the same peer.
func TestPeerMessageIngressIsolatesChannelLanes(t *testing.T) {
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

	channelA := lnwire.ChannelID{1}
	channelB := lnwire.ChannelID{2}
	blocked := make(chan struct{})
	release := make(chan struct{})
	handled := make(chan *lnwire.UpdateFee, 3)
	var blockOnce sync.Once
	ingress, err := newPeerMessageIngress(
		PeerMessageIngressConfig{
			ActorID: "test-peer-ingress-lanes",
			Store:   store,
			Handler: func(_ context.Context,
				message lnwire.Message) error {

				update, ok := message.(*lnwire.UpdateFee)
				if !ok {
					return nil
				}
				if update.ChanID == channelA &&
					update.FeePerKw == 1 {

					blockOnce.Do(func() { close(blocked) })
					<-release
				}
				handled <- update

				return nil
			},
		},
		func(error, int) (bool, time.Duration) {
			return true, time.Millisecond
		},
	)
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(
			context.Background(), 5*time.Second,
		)
		defer cancel()

		require.NoError(t, ingress.StopAndWait(ctx))
	})
	var releaseOnce sync.Once
	t.Cleanup(func() {
		releaseOnce.Do(func() { close(release) })
	})

	dispatch := ingress.Dispatcher()
	dispatchUpdate := func(channelID lnwire.ChannelID, fee uint32) {
		payload, err := MarshalPeerMessage(&lnwire.UpdateFee{
			ChanID: channelID, FeePerKw: fee,
		})
		require.NoError(t, err)
		body, err := anypb.New(PeerEvent{Payload: payload}.Envelope())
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

	dispatchUpdate(channelA, 1)
	select {
	case <-blocked:
	case <-time.After(5 * time.Second):
		t.Fatal("first channel did not enter its blocked handler")
	}
	dispatchUpdate(channelA, 2)
	dispatchUpdate(channelB, 3)

	select {
	case update := <-handled:
		require.Equal(t, channelB, update.ChanID)
		require.EqualValues(t, 3, update.FeePerKw)

	case <-time.After(5 * time.Second):
		t.Fatal("independent channel was blocked by its peer")
	}

	releaseOnce.Do(func() { close(release) })
	for _, expectedFee := range []uint32{1, 2} {
		select {
		case update := <-handled:
			require.Equal(t, channelA, update.ChanID)
			require.Equal(t, expectedFee, update.FeePerKw)

		case <-time.After(5 * time.Second):
			t.Fatal("channel FIFO did not resume")
		}
	}
}

// TestPeerMessageLaneRejectsUnsupportedMessages verifies a decoded BOLT
// message outside the modular runtime is classified for immediate discard.
func TestPeerMessageLaneRejectsUnsupportedMessages(t *testing.T) {
	t.Parallel()

	lane, supported := peerMessageLane(
		"test-peer",
		lnwire.NewShutdown(
			lnwire.ChannelID{1}, lnwire.DeliveryAddress{0x51},
		),
	)
	require.False(t, supported)
	require.Empty(t, lane)
}

// TestPeerMessageLaneNativeFunding keeps both sides of lnd's opening
// handshake in ordered funding FIFOs, but excludes the retired custom protocol.
func TestPeerMessageLaneNativeFunding(t *testing.T) {
	t.Parallel()

	for _, message := range []lnwire.Message{
		&lnwire.OpenChannel{}, &lnwire.AcceptChannel{},
		&lnwire.FundingCreated{}, &lnwire.Warning{}, &lnwire.Error{},
	} {
		lane, supported := peerMessageLane("test-peer", message)
		require.True(t, supported)
		require.Equal(t, "test-peer:funding", lane)
	}

	// funding_signed and channel_ready share a per-channel lane, so a
	// channel_ready that lnd parks cannot hold the shared one.
	id := lnwire.ChannelID{1}
	for _, message := range []lnwire.Message{
		&lnwire.FundingSigned{
			ChanID: id,
		},
		&lnwire.ChannelReady{
			ChanID: id,
		},
	} {
		lane, supported := peerMessageLane("test-peer", message)
		require.True(t, supported)
		require.Equal(t, "test-peer:funding:"+id.String(), lane)
	}

	message, err := lnwire.NewCustom(42069, []byte{1})
	require.NoError(t, err)
	lane, supported := peerMessageLane("test-peer", message)
	require.False(t, supported)
	require.Empty(t, lane)
}

// TestPeerMessageRetryPolicyNeverAdvances verifies the production policy
// always parks, including after attempt counts that previously dead-lettered.
func TestPeerMessageRetryPolicyNeverAdvances(t *testing.T) {
	t.Parallel()

	for _, attempts := range []int{0, 5, 100, 1_000_000} {
		retry, delay := parkPeerMessageRetryPolicy(
			fmt.Errorf("endpoint unavailable"), attempts,
		)
		require.True(t, retry)
		require.Positive(t, delay)
		require.LessOrEqual(t, delay, peerMessageMaxRetryDelay)
	}
}

// TestPeerMessageIngressKeepsReestablishReply proves the reply mark survives
// the durable ingress queue, and that a reply shares its channel's FIFO lane
// with plain channel_reestablish messages and commitment updates.
func TestPeerMessageIngressKeepsReestablishReply(t *testing.T) {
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

	handled := make(chan lnwire.Message, 2)
	ingress, err := NewPeerMessageIngress(PeerMessageIngressConfig{
		ActorID: "test-peer-ingress-reply",
		Store:   store,
		Handler: func(_ context.Context, message lnwire.Message) error {
			handled <- message

			return nil
		},
	})
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(
			context.Background(), 5*time.Second,
		)
		defer cancel()

		require.NoError(t, ingress.StopAndWait(ctx))
	})

	id := lnwire.ChannelID{7}
	reestablish := &lnwire.ChannelReestablish{
		ChanID:                    id,
		NextLocalCommitHeight:     4,
		LocalUnrevokedCommitPoint: testIntentKey(t).PubKey(),
	}
	dispatch := ingress.Dispatcher()
	for _, reply := range []bool{true, false} {
		payload, err := MarshalPeerMessage(reestablish)
		require.NoError(t, err)
		body, err := anypb.New(
			PeerEvent{
				Payload: payload, ReestablishReply: reply,
			}.Envelope(),
		)
		require.NoError(t, err)
		err = store.ExecTx(
			t.Context(), false,
			func(txCtx context.Context,
				_ actor.DeliveryStore) error {

				return dispatch(txCtx, &mailboxpb.Envelope{
					Body: body,
				})
			},
		)
		require.NoError(t, err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	for _, wantReply := range []bool{true, false} {
		select {
		case message := <-handled:
			_, reply := message.(*ReestablishReply)
			require.Equal(t, wantReply, reply)

		case <-ctx.Done():
			t.Fatal("staged reestablish was not handled")
		}
	}

	replyLane, supported := peerMessageLane(
		"test-peer", &ReestablishReply{
			ChannelReestablish: reestablish,
		},
	)
	require.True(t, supported)
	plainLane, _ := peerMessageLane("test-peer", reestablish)
	updateLane, _ := peerMessageLane(
		"test-peer", &lnwire.UpdateFee{
			ChanID: id,
		},
	)
	require.Equal(t, plainLane, replyLane)
	require.Equal(t, updateLane, replyLane)
}
