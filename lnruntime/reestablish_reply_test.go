package lnruntime

import (
	"testing"
	"time"

	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightninglabs/wavelength/arkchannel"
	"github.com/lightningnetwork/lnd/chanstate"
	lndfunding "github.com/lightningnetwork/lnd/funding"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/stretchr/testify/require"
)

// reestablishCounts records the channel_reestablish messages each runtime
// received, split by the reply mark.
type reestablishCounts struct {
	hubPlain    int32
	hubReply    int32
	clientPlain int32
	clientReply int32
}

// readReestablishCounts reads the delivery counters of both directions.
func readReestablishCounts(hub, client *fundingFlowNode) reestablishCounts {
	return reestablishCounts{
		hubPlain:    client.outbox.plainReestablish.Load(),
		hubReply:    client.outbox.replyReestablish.Load(),
		clientPlain: hub.outbox.plainReestablish.Load(),
		clientReply: hub.outbox.replyReestablish.Load(),
	}
}

// replyFlowChannel opens one channel between a fresh hub and client and
// advances it past its first commitment, so that a restored link does not
// also resend channel_ready.
func replyFlowChannel(t *testing.T, pendingID lndfunding.PendingChanID) (
	*fundingFlowNode, *fundingFlowNode, wire.OutPoint) {

	t.Helper()

	hub := newFundingFlowNode(t, arkchannel.PartyHub)
	client := newFundingFlowNode(t, arkchannel.PartyClient)
	connectFundingFlowNodes(t, hub, client)
	require.NoError(t, hub.runtime.Start())
	require.NoError(t, client.runtime.Start())
	t.Cleanup(func() {
		require.NoError(t, hub.runtime.Stop())
		require.NoError(t, client.runtime.Stop())
	})

	record := fundingIntentRecord(t, hub, client, pendingID)
	flow := activateFundingFlowChannel(t, hub, client, record)
	payRuntimeInvoice(
		t, client, hub, 10_000_000, lntypes.Preimage{pendingID[0], 1},
	)
	require.Equal(
		t, reestablishCounts{}, readReestablishCounts(hub, client),
	)

	return hub, client, flow.hubChannel.FundingOutpoint
}

// restartFundingFlowLink models one runtime restart for a channel: the old
// link and its awaiting flag go away, and a restored link awaits the peer's
// channel_reestablish and sends its own.
func restartFundingFlowLink(t *testing.T, node *fundingFlowNode,
	point wire.OutPoint) {

	t.Helper()

	node.runtime.RemoveLink(point)
	restored, err := node.runtime.RestorePeerLinks(
		node.peer,
		func(*chanstate.OpenChannel) (LinkConfig, error) {
			return testLinkConfig(node.peer, node.failures), nil
		},
	)
	require.NoError(t, err)
	require.Len(t, restored, 1)
}

// awaitsReestablish reports whether the runtime's link for the channel still
// waits for the peer's channel_reestablish.
func awaitsReestablish(node *fundingFlowNode, point wire.OutPoint) bool {
	node.runtime.reestablishMu.Lock()
	defer node.runtime.reestablishMu.Unlock()

	_, ok := node.runtime.awaitingReestablish[lnwire.NewChanIDFromOutPoint(
		point,
	)]

	return ok
}

// requireReestablishSettles checks that the exchange reaches exactly want,
// that no further channel_reestablish follows, and that both links carry a
// payment in each direction afterwards.
func requireReestablishSettles(t *testing.T, hub, client *fundingFlowNode,
	point wire.OutPoint, want reestablishCounts, tag byte) {

	t.Helper()

	// Poll on this goroutine: the counts must reach want and then hold
	// for a second, which a replacement loop never does.
	deadline := time.Now().Add(10 * time.Second)
	last := readReestablishCounts(hub, client)
	for last != want && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
		last = readReestablishCounts(hub, client)
	}
	require.Equal(t, want, last, "reestablish counts did not settle")
	for quiet := time.Now().Add(time.Second); time.Now().Before(quiet); {
		time.Sleep(10 * time.Millisecond)
		require.Equal(t, want, readReestablishCounts(hub, client))
	}
	require.False(t, awaitsReestablish(hub, point))
	require.False(t, awaitsReestablish(client, point))

	payRuntimeInvoice(t, client, hub, 5_000_000, lntypes.Preimage{tag, 2})
	payRuntimeInvoice(t, hub, client, 5_000_000, lntypes.Preimage{tag, 3})
	require.Equal(t, want, readReestablishCounts(hub, client))
	require.Empty(t, hub.failures)
	require.Empty(t, client.failures)
}

// TestReestablishStaleAfterDoubleRestart reproduces issue #1742. The client
// restarts twice while the hub is offline, so a reestablish from its first,
// dead incarnation is still queued when the hub returns. Without the reply
// mark the extra message makes the two runtimes replace each other's links
// forever. With it, the hub replaces its link once and its reply is dropped.
func TestReestablishStaleAfterDoubleRestart(t *testing.T) {
	t.Parallel()

	hub, client, point := replyFlowChannel(
		t, lndfunding.PendingChanID{0x17, 4, 2},
	)

	// The hub goes offline, and the client restarts twice. Each restored
	// client link queues one channel_reestablish for the hub.
	client.outbox.hold()
	restartFundingFlowLink(t, client, point)
	require.Eventually(t, func() bool {
		return client.outbox.heldReestablishes() == 1
	}, 5*time.Second, 10*time.Millisecond)
	restartFundingFlowLink(t, client, point)
	require.Eventually(t, func() bool {
		return client.outbox.heldReestablishes() == 2
	}, 5*time.Second, 10*time.Millisecond)

	// The hub starts. Its restored link's reestablish completes the
	// client's handshake before the hub reads its queued mail.
	restartFundingFlowLink(t, hub, point)
	require.Eventually(t, func() bool {
		return hub.outbox.plainReestablish.Load() == 1 &&
			!awaitsReestablish(client, point)
	}, 5*time.Second, 10*time.Millisecond)

	// One queued reestablish completes the hub's handshake. The other
	// finds no awaiting link, so the hub replaces its link once, and the
	// client drops the replacement's reply.
	require.NoError(t, client.outbox.release())
	requireReestablishSettles(t, hub, client, point, reestablishCounts{
		hubPlain:    2,
		clientPlain: 1,
		clientReply: 1,
	}, 0x17)
}

// TestReestablishOneRestartPeerOnline is a control: the client restarts while
// the hub is online. The hub replaces its link, and its reply completes the
// client's handshake, so exactly one message crosses in each direction.
func TestReestablishOneRestartPeerOnline(t *testing.T) {
	t.Parallel()

	hub, client, point := replyFlowChannel(
		t, lndfunding.PendingChanID{0x18, 4, 2},
	)

	restartFundingFlowLink(t, client, point)
	requireReestablishSettles(t, hub, client, point, reestablishCounts{
		hubPlain:    1,
		clientReply: 1,
	}, 0x18)
}

// TestReestablishOneRestartPeerOffline is a control: the client restarts while
// the hub is offline, then the hub restarts. Each restored link's plain
// reestablish completes the other's handshake, and no link is replaced.
func TestReestablishOneRestartPeerOffline(t *testing.T) {
	t.Parallel()

	hub, client, point := replyFlowChannel(
		t, lndfunding.PendingChanID{0x19, 4, 2},
	)

	client.outbox.hold()
	restartFundingFlowLink(t, client, point)
	require.Eventually(t, func() bool {
		return client.outbox.heldReestablishes() == 1
	}, 5*time.Second, 10*time.Millisecond)
	restartFundingFlowLink(t, hub, point)
	require.Eventually(t, func() bool {
		return hub.outbox.plainReestablish.Load() == 1 &&
			!awaitsReestablish(client, point)
	}, 5*time.Second, 10*time.Millisecond)

	require.NoError(t, client.outbox.release())
	requireReestablishSettles(t, hub, client, point, reestablishCounts{
		hubPlain:    1,
		clientPlain: 1,
	}, 0x19)
}

// TestReestablishReplyNotAwaitedIsDropped proves a reply that finds no
// awaiting link is consumed without replacing the live link, so it can never
// start another exchange.
func TestReestablishReplyNotAwaitedIsDropped(t *testing.T) {
	t.Parallel()

	hub, client, point := replyFlowChannel(
		t, lndfunding.PendingChanID{0x1a, 4, 2},
	)
	states, err := client.db.ChannelStateDB().FetchOpenChannels(
		hub.key.PubKey(),
	)
	require.NoError(t, err)
	require.Len(t, states, 1)
	sync, err := states[0].ChanSyncMsg()
	require.NoError(t, err)
	live, err := hub.runtime.GetLink(states[0].ShortChanID())
	require.NoError(t, err)

	err = hub.runtime.HandleChannelReestablish(
		t.Context(), sync, true, hub.peer,
		func(*chanstate.OpenChannel) (LinkConfig, error) {
			t.Fatal("unawaited reply recycled the link")

			return LinkConfig{}, nil
		},
	)
	require.NoError(t, err)

	current, err := hub.runtime.GetLink(states[0].ShortChanID())
	require.NoError(t, err)
	require.Same(t, live, current)
	requireReestablishSettles(
		t, hub, client, point, reestablishCounts{}, 0x1a,
	)
}
