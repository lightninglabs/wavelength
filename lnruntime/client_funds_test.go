package lnruntime

import (
	"context"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/lightninglabs/wavelength/arkchannel"
	"github.com/lightningnetwork/lnd/channeldb"
	lndfunding "github.com/lightningnetwork/lnd/funding"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/stretchr/testify/require"
)

// TestClientFunds follows the client's money through a payment, a lost link,
// and a close on a real channel pair.
func TestClientFunds(t *testing.T) {
	t.Parallel()

	const amount = btcutil.Amount(10_000)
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
		t, hub, client, lndfunding.PendingChanID{6, 1},
	)
	flow := activateFundingFlowChannel(t, hub, client, record)
	record = flow.clientSink.record

	hubNode := &NativeNode{runtime: hub.runtime}
	node := &NativeNode{
		db: client.db, runtime: client.runtime, peer: client.peer,
		cfg: NativeNodeConfig{
			Party:         arkchannel.PartyClient,
			RemoteNodeKey: hub.key.PubKey(),
			Chain: fixedHeightChain{
				height: 800_000,
			},
			IdentityKey: keychain.KeyDescriptor{
				PubKey: client.key.PubKey(),
			},
		},
	}
	funds := func() ClientFunds {
		funds, err := node.ClientFunds(record)
		require.NoError(t, err)

		return funds
	}

	// The client funds the whole channel, so it owns the entire source
	// VTXO. Reserves keep part of it from being sent.
	source := record.Snapshot.Source.Amount
	require.Eventually(t, func() bool {
		return funds().Spendable > 0
	}, 5*time.Second, 10*time.Millisecond)
	opened := funds()
	require.True(t, opened.Linked)
	require.Equal(t, source, opened.Total)
	require.Less(t, opened.Spendable, record.Snapshot.Terms.Capacity)

	// An HTLC in flight leaves the client's total at once.
	preimage := lntypes.Preimage{6, 1}
	require.NoError(
		t,
		hubNode.AddHoldInvoice(
			t.Context(), preimage.Hash(), amount,
		),
	)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, err := node.PayInvoiceResult(
			ctx, record, preimage.Hash(), amount,
		)
		result <- err
	}()
	_, err := hubNode.WaitInvoiceAcceptedChannel(ctx, preimage.Hash())
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		return funds().Total == source-amount
	}, 5*time.Second, 10*time.Millisecond)

	require.NoError(t, hubNode.SettleHoldInvoice(ctx, preimage))
	require.NoError(t, <-result)
	require.Eventually(t, func() bool {
		return funds().Spendable > 0
	}, 5*time.Second, 10*time.Millisecond)
	paid := funds()
	require.Equal(t, source-amount, paid.Total)
	require.LessOrEqual(t, paid.Spendable, opened.Spendable-amount)

	// A closing channel cannot send, but the money is still the client's.
	record.Snapshot.Phase = arkchannel.PhaseCoopClosing
	require.Equal(t, ClientFunds{Total: paid.Total}, funds())
	record.Snapshot.Phase = arkchannel.PhaseActive

	// The same holds when the hub is unreachable and the link is gone.
	client.runtime.RemoveLink(flow.clientChannel.FundingOutpoint)
	require.Equal(t, ClientFunds{Total: paid.Total}, funds())

	// lnd archives a force-closed channel when its commitment confirms. The
	// money stays visible until the timelocked output is swept.
	const settled = btcutil.Amount(30_000)
	record.Snapshot.Phase = arkchannel.PhaseOnChain
	channelPoint := flow.clientChannel.FundingOutpoint
	require.NoError(
		t,
		flow.clientChannel.CloseChannel(
			&channeldb.ChannelCloseSummary{
				ChanPoint:         channelPoint,
				RemotePub:         hub.key.PubKey(),
				CloseType:         channeldb.LocalForceClose,
				SettledBalance:    settled,
				TimeLockedBalance: settled,
				IsPending:         true,
			},
		),
	)
	require.Equal(t, ClientFunds{Total: settled}, funds())
	require.NoError(
		t,
		client.db.ChannelStateDB().MarkChanFullyClosed(&channelPoint),
	)
	require.Zero(t, funds())

	// An unknown channel must not look like an empty one.
	record.Snapshot.Backing.ChannelPoint.Index++
	_, err = node.ClientFunds(record)
	require.ErrorIs(t, err, channeldb.ErrClosedChannelNotFound)

	record.Snapshot.Backing = nil
	_, err = node.ClientFunds(record)
	require.ErrorContains(t, err, "no backing")
}
