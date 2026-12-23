package lnruntime

import (
	"context"
	"testing"
	"time"

	"github.com/lightninglabs/wavelength/arkchannel"
	lndfunding "github.com/lightningnetwork/lnd/funding"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/stretchr/testify/require"
)

// TestMultipartPaymentOverNativeChannels pays more than either channel can
// carry. Both native links must commit their HTLCs before the hub can release
// the preimage. Replaying the payment must return the same durable result.
func TestMultipartPaymentOverNativeChannels(t *testing.T) {
	t.Parallel()

	hub := newFundingFlowNode(t, arkchannel.PartyHub)
	client := newFundingFlowNode(t, arkchannel.PartyClient)
	connectFundingFlowNodes(t, hub, client)
	for _, node := range []*fundingFlowNode{hub, client} {
		node.finalized = make(chan fundingFinalization, 2)
		require.NoError(t, node.runtime.Start())
		t.Cleanup(func() { require.NoError(t, node.runtime.Stop()) })
	}

	var hubRecords, clientRecords []arkchannel.Record
	for i := range 2 {
		intent := fundingIntentRecord(
			t, hub, client, lndfunding.PendingChanID{byte(i + 1)},
		)
		terms := &intent.Snapshot.Terms
		terms.ID = arkchannel.ID{byte(i + 1)}
		terms.ReservedSCID += uint64(i) << 16
		flow := activateFundingFlowChannel(t, hub, client, intent)
		hubRecords = append(hubRecords, flow.hubSink.record)
		clientRecords = append(clientRecords, flow.clientSink.record)
	}

	native := func(local, remote *fundingFlowNode,
		party arkchannel.Party) *NativeNode {

		return &NativeNode{
			runtime: local.runtime, peer: local.peer, db: local.db,
			cfg: NativeNodeConfig{
				Party:         party,
				RemoteNodeKey: remote.key.PubKey(),
				Chain: fixedHeightChain{
					height: 800_000,
				},
				IdentityKey: keychain.KeyDescriptor{
					PubKey: local.key.PubKey(),
				},
			},
		}
	}
	payer := native(client, hub, arkchannel.PartyClient)
	receiver := native(hub, client, arkchannel.PartyHub)

	// Use all spendable liquidity of the first link and only the
	// remaining amount on the second link.
	const amount = 250_000
	parts := payer.PaymentOffers(clientRecords)
	require.Len(t, parts, 2)
	require.Equal(t, clientRecords[0].Snapshot.Terms.ID, parts[0].ChannelID)
	require.Less(t, parts[0].Amount, testFundingCapacity)
	require.GreaterOrEqual(t, parts[1].Amount, amount-parts[0].Amount)
	parts[1].Amount = amount - parts[0].Amount

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	preimage, addr := lntypes.Preimage{61}, [32]byte{62}
	hash := preimage.Hash()
	require.NoError(
		t, receiver.AddMultipartHoldInvoice(
			ctx, hash, amount, addr,
		),
	)

	paid := make(chan error, 1)
	var result lntypes.Preimage
	go func() {
		var err error
		result, err = payer.PayMultipartInvoice(
			ctx, clientRecords, hash, amount, addr, parts,
		)
		paid <- err
	}()
	accepted := make(chan error, 1)
	go func() {
		accepted <- receiver.WaitMultipartInvoiceAccepted(
			ctx, hubRecords, hash, amount, addr, parts,
		)
	}()
	select {
	case err := <-accepted:
		require.NoError(t, err)

	case err := <-paid:
		t.Fatalf("payment finished before source acceptance: %v", err)

	case err := <-client.failures:
		t.Fatal(err)

	case err := <-hub.failures:
		t.Fatal(err)

	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}

	require.NoError(t, receiver.SettleHoldInvoice(ctx, preimage))
	select {
	case err := <-paid:
		require.NoError(t, err)
		require.Equal(t, preimage, result)

	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}

	replay, err := payer.PayMultipartInvoice(
		ctx, clientRecords, hash, amount, addr, parts,
	)
	require.NoError(t, err)
	require.Equal(t, preimage, replay)
	payment, err := payer.runtime.Payments().ControlTower().FetchPayment(
		ctx, hash,
	)
	require.NoError(t, err)
	require.Len(t, payment.GetHTLCs(), 2)
}
