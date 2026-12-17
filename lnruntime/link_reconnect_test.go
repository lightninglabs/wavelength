package lnruntime

import (
	"errors"
	"testing"
	"time"

	"github.com/lightninglabs/wavelength/arkchannel"
	"github.com/lightningnetwork/lnd/chanstate"
	lndfunding "github.com/lightningnetwork/lnd/funding"
	"github.com/lightningnetwork/lnd/htlcswitch"
	"github.com/stretchr/testify/require"
)

// TestReconnectNativeLink restores a single failed link after a transient
// configuration error and leaves a replacement untouched on delayed retry.
func TestReconnectNativeLink(t *testing.T) {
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
		t, hub, client, lndfunding.PendingChanID{1, 7},
	)
	flow := activateFundingFlowChannel(t, hub, client, record)
	scid := flow.hubChannel.ShortChanID()
	failed, err := hub.runtime.GetLink(scid)
	require.NoError(t, err)

	node := &NativeNode{runtime: hub.runtime, peer: hub.peer}
	transient := errors.New("temporary configuration failure")
	err = node.reconnectLink(failed, func(*chanstate.OpenChannel) (
		LinkConfig, error) {

		return LinkConfig{}, transient
	})
	require.ErrorIs(t, err, transient)
	_, err = hub.runtime.GetLink(scid)
	require.ErrorIs(t, err, htlcswitch.ErrChannelLinkNotFound)

	config := func(*chanstate.OpenChannel) (LinkConfig, error) {
		return testLinkConfig(hub.peer, hub.failures), nil
	}
	require.NoError(t, node.reconnectLink(failed, config))
	replacement, err := hub.runtime.GetLink(scid)
	require.NoError(t, err)
	require.NotSame(t, failed, replacement)
	require.Eventually(
		t, replacement.EligibleToForward, 5*time.Second,
		10*time.Millisecond,
	)
	require.NoError(t, node.reconnectLink(failed, config))
	current, err := hub.runtime.GetLink(scid)
	require.NoError(t, err)
	require.Same(t, replacement, current)
}
