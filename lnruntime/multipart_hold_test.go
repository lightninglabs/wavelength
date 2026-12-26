package lnruntime

import (
	"context"
	"testing"
	"time"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/lightninglabs/wavelength/arkchannel"
	"github.com/lightningnetwork/lnd/channeldb"
	"github.com/lightningnetwork/lnd/clock"
	"github.com/lightningnetwork/lnd/graph/db/models"
	"github.com/lightningnetwork/lnd/htlcswitch/hop"
	"github.com/lightningnetwork/lnd/invoices"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/lightningnetwork/lnd/record"
	"github.com/lightningnetwork/lnd/routing/route"
	"github.com/stretchr/testify/require"
)

// TestMultipartHoldInvoice exercises the native LND registry through partial
// admission, full acceptance, replay by a fresh endpoint and cancellation.
func TestMultipartHoldInvoice(t *testing.T) {
	t.Parallel()

	db := channeldb.OpenForTesting(t, t.TempDir())
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	testClock := clock.NewTestClock(time.Now())
	watcher := invoices.NewInvoiceExpiryWatcher(
		testClock, defaultOutgoingRejectDelta, 800_000,
		&chainhash.Hash{}, newRuntimeNotifier(800_000),
	)
	registry := invoices.NewRegistry(db, watcher, &invoices.RegistryConfig{
		Clock:            testClock,
		HtlcHoldDuration: invoices.DefaultHtlcHoldDuration,
		HtlcInterceptor:  invoices.NewHtlcModificationInterceptor(),
	})
	require.NoError(t, registry.Start())
	t.Cleanup(func() { require.NoError(t, registry.Stop()) })

	hub, peer := testIntentKey(t), testIntentKey(t)
	cfg := NativeNodeConfig{
		Party:         arkchannel.PartyHub,
		RemoteNodeKey: peer.PubKey(),
		IdentityKey: keychain.KeyDescriptor{
			PubKey: hub.PubKey(),
		},
	}
	node := &NativeNode{runtime: &Runtime{invoices: registry}, cfg: cfg}
	parts := []arkchannel.PaymentPart{
		{
			ChannelID: arkchannel.ID{
				1,
			},
			ReservedSCID: 42,
			Amount:       1_200,
		},
		{
			ChannelID: arkchannel.ID{
				2,
			},
			ReservedSCID: 43,
			Amount:       800,
		},
	}
	records := make([]arkchannel.Record, len(parts))
	for i, part := range parts {
		records[i].Snapshot = arkchannel.Snapshot{
			Phase:   arkchannel.PhaseActive,
			Backing: &arkchannel.Backing{},
			Terms: arkchannel.Terms{
				ID:            part.ChannelID,
				ReservedSCID:  part.ReservedSCID,
				ClientNodeKey: route.NewVertex(peer.PubKey()),
				HubNodeKey:    route.NewVertex(hub.PubKey()),
				VTXO: arkchannel.VTXOTerms{
					ChannelDelay: 144,
					FunderDelay:  576 + uint32(i)*100,
				},
			},
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	hash, addr := (&lntypes.Preimage{99}).Hash(), [32]byte{123}
	const amount = 2_000
	var rejected *PaymentNotStartedError
	add := func(address [32]byte) error {
		return node.AddMultipartHoldInvoice(ctx, hash, amount, address)
	}
	require.ErrorAs(t, add([32]byte{}), &rejected)
	require.NoError(t, add(addr))
	require.NoError(t, add(addr))
	require.ErrorAs(t, add([32]byte{1}), &rejected)
	require.ErrorAs(t, node.AddHoldInvoice(ctx, hash, amount), &rejected)

	// A bare hash cannot be used to replace both negotiated HTLCs.
	resolution, err := registry.NotifyExitHopHtlc(
		hash, 2_000_000, 801_000, 800_000, models.CircuitKey{
			ChanID: lnwire.NewShortChanIDFromInt(42),
		},
		make(chan interface{}, 1),
		nil,
		&hop.Payload{},
	)
	require.NoError(t, err)
	require.IsType(t, &invoices.HtlcFailResolution{}, resolution)

	accept := func(part arkchannel.PaymentPart, expiry uint32) {
		t.Helper()
		resolution, err := registry.NotifyExitHopHtlc(
			hash, lnwire.NewMSatFromSatoshis(part.Amount),
			expiry, 800_000, models.CircuitKey{
				ChanID: lnwire.NewShortChanIDFromInt(
					part.ReservedSCID,
				),
				HtlcID: 1,
			},
			make(chan interface{}, 1), nil,
			&hop.Payload{MPP: record.NewMPP(2_000_000, addr)},
		)
		require.NoError(t, err)
		require.Nil(t, resolution)
	}
	restored := &NativeNode{runtime: node.runtime, cfg: cfg}
	deadline := func() (uint32, error) {
		return restored.AcceptedMultipartInvoiceDeadline(
			ctx, records, hash, amount, addr, parts,
		)
	}
	accept(parts[0], 801_000)
	_, err = deadline()
	require.ErrorAs(t, err, &rejected)

	accept(parts[1], 801_100)
	require.NoError(
		t, node.WaitMultipartInvoiceAccepted(
			ctx, records, hash, amount, addr, parts,
		),
	)
	limit, err := deadline()
	require.NoError(t, err)
	require.Equal(t, uint32(801_000-676-40-3), limit)

	// Advance past both timestamp expiries. The younger open invoice
	// acts as a barrier proving that the earlier timestamp was handled.
	// Only the block height may force cancellation of an accepted hold.
	open := lntypes.Hash{34}
	require.NoError(t, node.AddHoldInvoice(ctx, open, amount))
	for _, h := range []lntypes.Hash{hash, open} {
		invoice, err := node.lookupInvoice(ctx, h)
		require.NoError(t, err)
		require.False(t, invoice.IsKeysend())
	}
	testClock.SetTime(time.Now().Add(2 * time.Hour))
	require.Eventually(t, func() bool {
		invoice, err := node.lookupInvoice(ctx, open)

		return err == nil && invoice.State == invoices.ContractCanceled
	}, time.Second, time.Millisecond)
	_, err = deadline()
	require.NoError(t, err)

	// Reassigning even one channel or changing the distribution while
	// preserving the total must prevent a fresh public dispatch.
	records[1].Snapshot.Terms.ClientNodeKey[5] ^= 1
	_, err = deadline()
	require.ErrorAs(t, err, &rejected)
	records[1].Snapshot.Terms.ClientNodeKey[5] ^= 1
	parts[0].Amount++
	parts[1].Amount--
	_, err = deadline()
	require.ErrorAs(t, err, &rejected)
	parts[0].Amount--
	parts[1].Amount++

	restored.cfg.RemoteNodeKey = testIntentKey(t).PubKey()
	_, err = deadline()
	require.ErrorContains(t, err, "owner")
	restored.cfg = cfg
	require.NoError(t, node.CancelInvoice(ctx, hash))
	_, err = deadline()
	require.ErrorAs(t, err, &rejected)
}
