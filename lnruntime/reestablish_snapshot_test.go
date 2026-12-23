package lnruntime

import (
	"testing"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/lightninglabs/wavelength/arkchannel"
	"github.com/lightningnetwork/lnd/chanstate"
	lndfunding "github.com/lightningnetwork/lnd/funding"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/stretchr/testify/require"
)

// TestReestablishRecyclesFromPostStopState proves the recycled link is built
// from the channel state the old link left durable. The old link keeps
// signing commitments after the ownership read, and a link built from that
// earlier snapshot would accept the peer's retransmitted revocation and
// rewrite an existing forwarding package.
func TestReestablishRecyclesFromPostStopState(t *testing.T) {
	t.Parallel()

	hub := newFundingFlowNode(t, arkchannel.PartyHub)
	client := newFundingFlowNode(t, arkchannel.PartyClient)
	connectFundingFlowNodes(t, hub, client)
	require.NoError(t, hub.runtime.Start())
	require.NoError(t, client.runtime.Start())
	t.Cleanup(func() {
		require.NoError(t, hub.runtime.Stop())
		require.NoError(t, client.runtime.Stop())
	})
	record := fundingIntentRecord(
		t, hub, client, lndfunding.PendingChanID{9, 1, 7, 6, 1},
	)
	flow := activateFundingFlowChannel(t, hub, client, record)
	id := lnwire.NewChanIDFromOutPoint(flow.hubChannel.FundingOutpoint)

	before, err := hub.db.ChannelStateDB().FetchOpenChannels(
		client.key.PubKey(),
	)
	require.NoError(t, err)
	require.Len(t, before, 1)
	staleHeight := before[0].RemoteCommitment.CommitHeight

	// Advance the channel after the ownership read, as a queued
	// revoke_and_ack would, so the old link signs a newer commitment.
	message := &lnwire.ChannelReestablish{ChanID: id}
	hub.runtime.afterReestablishSnapshot = func() {
		payRuntimeInvoice(
			t, client, hub, 30_000_000, lntypes.Preimage{9, 1, 7},
		)
		states, err := client.db.ChannelStateDB().FetchOpenChannels(
			hub.key.PubKey(),
		)
		require.NoError(t, err)
		require.Len(t, states, 1)
		sync, err := states[0].ChanSyncMsg()
		require.NoError(t, err)
		*message = *sync
	}

	var built *chanstate.OpenChannel
	err = hub.runtime.HandleChannelReestablish(
		t.Context(), message, false, hub.peer,
		func(state *chanstate.OpenChannel) (LinkConfig, error) {
			built = state

			return testLinkConfig(hub.peer, hub.failures), nil
		},
	)
	require.NoError(t, err)
	require.NotNil(t, built)

	durable, err := hub.db.ChannelStateDB().FetchOpenChannels(
		client.key.PubKey(),
	)
	require.NoError(t, err)
	require.Len(t, durable, 1)
	require.Equal(
		t, durable[0].LocalCommitment.CommitHeight,
		built.LocalCommitment.CommitHeight,
	)
	require.Equal(
		t, durable[0].RemoteCommitment.CommitHeight,
		built.RemoteCommitment.CommitHeight,
	)
	require.Greater(t, built.RemoteCommitment.CommitHeight, staleHeight)
}

// TestExternalCloseArchivesPostStopState proves the archived close summary
// carries the channel state the stopped link left durable, even when the link
// advanced the channel after the first read.
func TestExternalCloseArchivesPostStopState(t *testing.T) {
	t.Parallel()

	hub := newFundingFlowNode(t, arkchannel.PartyHub)
	client := newFundingFlowNode(t, arkchannel.PartyClient)
	connectFundingFlowNodes(t, hub, client)
	require.NoError(t, hub.runtime.Start())
	require.NoError(t, client.runtime.Start())
	t.Cleanup(func() {
		require.NoError(t, hub.runtime.Stop())
		require.NoError(t, client.runtime.Stop())
	})
	record := fundingIntentRecord(
		t, hub, client, lndfunding.PendingChanID{9, 1, 7, 6, 2},
	)
	flow := activateFundingFlowChannel(t, hub, client, record)
	point := flow.hubChannel.FundingOutpoint

	var want *lnwire.ChannelReestablish
	hub.runtime.beforeExternalCloseRemoveLink = func() {
		payRuntimeInvoice(
			t, client, hub, 30_000_000, lntypes.Preimage{9, 1, 8},
		)
		fresh, err := hub.db.ChannelStateDB().FetchChannel(point)
		require.NoError(t, err)
		want, err = fresh.ChanSyncMsg()
		require.NoError(t, err)
	}
	require.NoError(
		t,
		hub.runtime.FinalizeExternalCooperativeClose(
			point, chainhash.Hash{1}, 0, true,
		),
	)
	require.NotNil(t, want)

	closed, err := hub.db.ChannelStateDB().FetchClosedChannel(&point)
	require.NoError(t, err)
	require.NotNil(t, closed.LastChanSyncMsg)
	require.Equal(
		t, want.NextLocalCommitHeight,
		closed.LastChanSyncMsg.NextLocalCommitHeight,
	)
	require.Equal(
		t, want.RemoteCommitTailHeight,
		closed.LastChanSyncMsg.RemoteCommitTailHeight,
	)
}

// TestExternalCloseArchivedDuringLinkStop proves a close that another caller
// finished while the link stopped is accepted as the idempotent result.
func TestExternalCloseArchivedDuringLinkStop(t *testing.T) {
	t.Parallel()

	hub := newFundingFlowNode(t, arkchannel.PartyHub)
	client := newFundingFlowNode(t, arkchannel.PartyClient)
	connectFundingFlowNodes(t, hub, client)
	require.NoError(t, hub.runtime.Start())
	require.NoError(t, client.runtime.Start())
	t.Cleanup(func() {
		require.NoError(t, hub.runtime.Stop())
		require.NoError(t, client.runtime.Stop())
	})
	record := fundingIntentRecord(
		t, hub, client, lndfunding.PendingChanID{9, 1, 7, 6, 3},
	)
	flow := activateFundingFlowChannel(t, hub, client, record)
	point := flow.hubChannel.FundingOutpoint
	txid := chainhash.Hash{2}

	hub.runtime.beforeExternalCloseRemoveLink = func() {
		hub.runtime.beforeExternalCloseRemoveLink = nil
		require.NoError(
			t, hub.runtime.FinalizeExternalCooperativeClose(
				point, txid, 0, true,
			),
		)
	}
	require.NoError(
		t, hub.runtime.FinalizeExternalCooperativeClose(
			point, txid, 0, true,
		),
	)
}
