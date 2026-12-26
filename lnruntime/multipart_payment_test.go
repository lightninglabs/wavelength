package lnruntime

import (
	"context"
	"testing"
	"time"

	"github.com/lightninglabs/wavelength/arkchannel"
	"github.com/lightningnetwork/lnd/channeldb"
	"github.com/lightningnetwork/lnd/htlcswitch"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/lnwire"
	paymentsdb "github.com/lightningnetwork/lnd/payments/db"
	"github.com/lightningnetwork/lnd/routing/route"
	"github.com/stretchr/testify/require"
)

// TestMultipartPaymentLifecycle holds back both switch results until lnd has
// dispatched both attempts. A serial sender would stall on the first shard.
func TestMultipartPaymentLifecycle(t *testing.T) {
	t.Parallel()

	const height = 800_000
	client, hub := testIntentKey(t).PubKey(), testIntentKey(t).PubKey()
	parts := []arkchannel.PaymentPart{
		{
			ChannelID: arkchannel.ID{
				1,
			},
			ReservedSCID: 25,
			Amount:       70,
		},
		{
			ChannelID: arkchannel.ID{
				2,
			},
			ReservedSCID: 26,
			Amount:       30,
		},
	}
	records := make([]arkchannel.Record, len(parts))
	for i, part := range parts {
		records[i].Snapshot = arkchannel.Snapshot{
			Phase:   arkchannel.PhaseClosed,
			Backing: &arkchannel.Backing{},
			Terms: arkchannel.Terms{
				ID:            part.ChannelID,
				ReservedSCID:  part.ReservedSCID,
				ClientNodeKey: route.NewVertex(client),
				HubNodeKey:    route.NewVertex(hub),
				VTXO: arkchannel.VTXOTerms{
					FunderDelay: 100 + uint32(i),
				},
			},
		}
	}

	db := channeldb.OpenForTesting(t, t.TempDir())
	payer := newSettlingPayer(lntypes.Preimage{})
	sent := make(chan uint64, 8)
	probe := dispatchProbe{
		PaymentAttemptDispatcher: payer,
		send: func(_ lnwire.ShortChannelID, id uint64,
			_ *lnwire.UpdateAddHTLC) error {

			payer.mu.Lock()
			defer payer.mu.Unlock()
			payer.results[id] = make(
				chan *htlcswitch.PaymentResult, 1,
			)
			sent <- id

			return nil
		},
	}
	cfg := FixedRoutePaymentsConfig{
		DB: db,
		Chain: fixedHeightChain{
			height: height,
		},
		Payer:    probe,
		SelfNode: route.NewVertex(client),
		GetLink: func(lnwire.ShortChannelID) (htlcswitch.ChannelLink,
			error) {

			return nil, htlcswitch.ErrChannelLinkNotFound
		},
		KeepFailedPaymentAttempts: true,
	}
	start := func() *NativeNode {
		t.Helper()
		payments, err := NewFixedRoutePayments(cfg)
		require.NoError(t, err)
		require.NoError(t, payments.Start())
		t.Cleanup(func() { require.NoError(t, payments.Stop()) })

		return &NativeNode{
			runtime: &Runtime{
				payments: payments,
			},
			cfg: NativeNodeConfig{
				Party: arkchannel.PartyClient,
				IdentityKey: keychain.KeyDescriptor{
					PubKey: client,
				},
				RemoteNodeKey: hub,
			},
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	node := start()
	addr := [32]byte{51}
	var key privatePayment
	startPayment := func(hash lntypes.Hash) {
		t.Helper()
		var err error
		key, err = node.multipartPayment(
			records, hash, 100, addr, parts,
		)
		require.NoError(t, err)
		session, err := key.multipartSession(records, height)
		require.NoError(t, err)
		require.NoError(
			t, node.runtime.payments.startMultipart(
				ctx, key, session,
			),
		)
	}
	result := func() chan *htlcswitch.PaymentResult {
		t.Helper()
		select {
		case id := <-sent:
			payer.mu.Lock()
			defer payer.mu.Unlock()

			return payer.results[id]

		case <-ctx.Done():
			t.Fatal("missing payment shard")

			return nil
		}
	}

	preimage := lntypes.Preimage{99}
	startPayment(preimage.Hash())
	a, b := result(), result()
	startPayment(preimage.Hash())
	payment, err := node.runtime.payments.control.FetchPayment(
		ctx, preimage.Hash(),
	)
	require.NoError(t, err)
	require.Len(t, payment.GetHTLCs(), 2)
	for _, h := range payment.GetHTLCs() {
		require.True(t, key.matchesRoute(&h.Route))
		require.EqualValues(t, height+2*(101+40), h.Route.TotalTimeLock)
		require.Equal(t, preimage.Hash(), *h.Hash)
	}

	checkMultipartResults(t, node, key, payment, preimage)

	// Even when the launch clock fires immediately, a complete set
	// waits for settlement until the caller detaches.
	waitCtx, detach := context.WithTimeout(ctx, 10*time.Millisecond)
	_, _, err = node.waitPaymentResult(waitCtx, key, time.Nanosecond)
	detach()
	require.ErrorIs(t, err, context.DeadlineExceeded)

	// Restart with attempts outstanding. The client has no switch or
	// active links for new sends and can only recover from lnd's tower.
	require.NoError(t, node.runtime.payments.Stop())
	node = start()
	a <- &htlcswitch.PaymentResult{Preimage: preimage}
	b <- &htlcswitch.PaymentResult{Preimage: preimage}
	replay := func(addr [32]byte) (lntypes.Preimage, error) {
		return node.PayMultipartInvoice(
			ctx, records, preimage.Hash(), 100, addr, parts,
		)
	}
	p, err := replay(addr)
	require.NoError(t, err)
	require.Equal(t, preimage, p)
	p, err = replay(addr)
	require.NoError(t, err)
	require.Equal(t, preimage, p)
	require.Empty(t, sent)

	// Wallet recovery has only the invoice hash and needs the full
	// private debit to recover the fee after a restart.
	p, paid, err := node.WaitPayment(ctx, preimage.Hash())
	require.NoError(t, err)
	require.Equal(t, preimage, p)
	require.EqualValues(t, 100, paid)

	_, err = replay([32]byte{52})
	require.Error(t, err)
	parts[0].Amount++
	parts[1].Amount--
	_, err = replay(addr)
	require.Error(t, err)
	parts[0].Amount--
	parts[1].Amount++
	records[1].Snapshot.Terms.HubNodeKey[9] ^= 1
	_, err = replay(addr)
	require.Error(t, err)
	records[1].Snapshot.Terms.HubNodeKey[9] ^= 1

	// A rejected shard lets the caller cancel the hold immediately.
	// LND still owns the other HTLC until its switch result arrives.
	startPayment(lntypes.Hash{5})
	a, b = result(), result()
	b <- &htlcswitch.PaymentResult{Error: htlcswitch.ErrPaymentIDNotFound}
	_, _, err = node.existingPaymentResult(ctx, key)
	require.ErrorContains(t, err, "incomplete private payment")
	a <- &htlcswitch.PaymentResult{Error: htlcswitch.ErrPaymentIDNotFound}
	require.Eventually(t, func() bool {
		p, err := node.runtime.payments.control.FetchPayment(
			ctx, key.hash,
		)

		return err == nil && p.GetStatus() == paymentsdb.StatusFailed
	}, time.Second, time.Millisecond)
	startPayment(key.hash)
	require.Empty(t, sent)
	_, _, err = node.existingPaymentResult(ctx, key)
	var terminal *TerminalPaymentError
	require.ErrorAs(t, err, &terminal)

	// If the asynchronous router stopped between initialization and
	// registration, the caller can cancel the hold without creating
	// more attempts or inventing an outcome in the control tower.
	key.hash = lntypes.Hash{6}
	tower := node.runtime.payments.control
	require.NoError(
		t,
		tower.InitPayment(
			ctx, key.hash, &paymentsdb.PaymentCreationInfo{
				PaymentIdentifier: key.hash,
				Value:             key.amount,
				CreationTime:      time.Now(),
			},
		),
	)
	_, found, err := node.waitPaymentResult(ctx, key, time.Nanosecond)
	require.False(t, found)
	require.ErrorContains(t, err, "multipart registration timed out")
	startPayment(key.hash)
	require.Empty(t, sent)
	payment, err = tower.FetchPayment(ctx, key.hash)
	require.NoError(t, err)
	require.Equal(t, paymentsdb.StatusInitiated, payment.GetStatus())
	waitCtx, detach = context.WithTimeout(ctx, 10*time.Millisecond)
	_, _, err = node.WaitPayment(waitCtx, key.hash)
	detach()
	require.ErrorIs(t, err, context.DeadlineExceeded)
}

// checkMultipartResults verifies that partial and duplicate attempts cannot
// prove full payment even when lnd has recorded the payment as successful.
func checkMultipartResults(t *testing.T, node *NativeNode, key privatePayment,
	payment paymentsdb.DBMPPayment, preimage lntypes.Preimage) {

	t.Helper()

	// A canceled caller prevents more attempts. The full in-flight set
	// may still settle, while an incomplete set cannot.
	reason := paymentsdb.FailureReasonCanceled
	pending := &paymentsdb.MPPayment{
		HTLCs:         payment.GetHTLCs(),
		Status:        paymentsdb.StatusInFlight,
		FailureReason: &reason,
	}
	_, ready, err := key.result(pending)
	require.NoError(t, err)
	require.False(t, ready)
	pending.HTLCs = pending.HTLCs[:1]
	_, _, err = key.result(pending)
	require.ErrorContains(t, err, "incomplete private payment")

	// LND can report success on a single settlement. A private receipt
	// additionally requires one settlement per prepared channel.
	attempt := payment.GetHTLCs()[0]
	attempt.Settle = &paymentsdb.HTLCSettleInfo{Preimage: preimage}
	incomplete := &paymentsdb.MPPayment{
		HTLCs: []paymentsdb.HTLCAttempt{
			attempt,
		},
		Status: paymentsdb.StatusSucceeded,
	}
	_, _, err = key.result(incomplete)
	require.ErrorContains(t, err, "inconsistent private payment")
	_, err = node.settledPaymentAmount(key.hash, incomplete)
	require.Error(t, err)
	incomplete.HTLCs = append(incomplete.HTLCs, attempt)
	_, _, err = key.result(incomplete)
	require.ErrorContains(t, err, "duplicate private payment shard")
	_, err = node.settledPaymentAmount(key.hash, incomplete)
	require.Error(t, err)
}
