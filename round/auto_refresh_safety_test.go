package round

import (
	"context"
	"errors"
	"math/rand/v2"
	"testing"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightninglabs/wavelength/lib/actormsg"
	"github.com/lightninglabs/wavelength/lib/types"
	"github.com/lightninglabs/wavelength/serverconn"
	"github.com/stretchr/testify/require"
)

// TestEvaluateQuoteRejectsVTXOBelowOperatorMinimum verifies the server cannot
// pay a seal-time fee by shrinking the designated change output below the
// currently negotiated minimum.
func TestEvaluateQuoteRejectsVTXOBelowOperatorMinimum(t *testing.T) {
	t.Parallel()

	intents, _ := buildEchoTestIntents(t)
	quote := quoteFromIntents(t, intents, 35_001)
	quote.VTXOQuotes[1].AmountSat = 29_999

	env := quoteReceivedTestEnv(50_000)
	env.OperatorTerms = &types.OperatorTerms{
		MinVTXOAmount: 30_000,
	}

	decision := evaluateQuote(
		context.Background(), env, RoundID{}, intents, quote,
	)
	rejected, ok := decision.(*QuoteRejected)
	require.True(t, ok)
	require.Contains(t, rejected.Reason, "below operator minimum")
}

// TestQuoteReceivedResealRejectsVTXOBelowOperatorMinimum verifies every new
// seal pass re-runs the minimum-output check instead of trusting pass zero.
func TestQuoteReceivedResealRejectsVTXOBelowOperatorMinimum(t *testing.T) {
	t.Parallel()

	intents, _ := buildEchoTestIntents(t)
	first := quoteFromIntents(t, intents, 5_000)
	first.SealPass = 1
	state := &QuoteReceivedState{
		RoundID: RoundID{},
		Quote:   first,
		Intents: intents,
	}

	reseal := quoteFromIntents(t, intents, 35_001)
	reseal.SealPass = 2
	reseal.VTXOQuotes[1].AmountSat = 29_999

	env := quoteReceivedTestEnv(50_000)
	env.OperatorTerms = &types.OperatorTerms{
		MinVTXOAmount: 30_000,
	}

	transition, err := state.ProcessEvent(
		context.Background(), &JoinRoundQuoteReceived{
			RoundID: RoundID{},
			Quote:   reseal,
		}, env,
	)
	require.NoError(t, err)

	next, ok := transition.NextState.(*QuoteReceivedState)
	require.True(t, ok)
	require.Equal(t, uint32(2), next.Quote.SealPass)

	events := transition.NewEvents.UnwrapOr(ClientEmittedEvent{})
	require.Len(t, events.InternalEvent, 1)
	rejected, ok := events.InternalEvent[0].(*QuoteRejected)
	require.True(t, ok)
	require.Contains(t, rejected.Reason, "below operator minimum")
}

// maintenanceIntents returns a one-for-one cohort with a small fixed output
// and a larger fee-bearing output. The latter must not subsidize automatic
// maintenance merely because the small output retains its full value.
func maintenanceIntents(t *testing.T) Intents {
	t.Helper()

	operator, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	var intents Intents
	for i, amount := range []btcutil.Amount{1_200, 2_738} {
		req := mkReq(t, operator.PubKey(), byte(i+1), true).req
		req.Amount = amount
		req.IsChange = i == 1
		req.Origin = types.VTXOOriginAutoRefresh
		outpoint := wire.OutPoint{Index: uint32(i)}
		intents.Forfeits = append(
			intents.Forfeits, types.ForfeitRequest{
				VTXOOutpoint: &outpoint,
				Amount:       amount,
			},
		)
		intents.VTXOs = append(intents.VTXOs, req)
	}

	return intents
}

// TestAutomaticRefreshRequiresZeroFee checks both default and legacy budget
// settings, mixed-origin intents, and explicitly requested paid refreshes.
func TestAutomaticRefreshRequiresZeroFee(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name         string
		fee          int64
		manual       bool
		mixed        bool
		legacyBudget bool
		accept       bool
	}{
		{
			name:   "free cohort",
			accept: true,
		},
		{
			name: "one sat is not free",
			fee:  1,
		},
		{
			name: "small output hides cohort charge",
			fee:  261,
		},
		{name: "legacy allowance cannot authorize fees", fee: 261,
			legacyBudget: true},
		{name: "manual output cannot absorb automatic fee", fee: 261,
			mixed: true},
		{
			name:   "free mixed refresh is allowed",
			mixed:  true,
			accept: true,
		},
		{name: "manual paid refresh", fee: 261, manual: true,
			accept: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			intents := maintenanceIntents(t)
			for i := range intents.VTXOs {
				if test.manual || (test.mixed && i == 1) {
					intents.VTXOs[i].Origin =
						types.VTXOOriginRoundRefresh
				}
			}
			quote := quoteFromIntents(t, intents, test.fee)
			quote.VTXOQuotes[1].AmountSat -= test.fee
			env := quoteReceivedTestEnv(1_000_000)
			env.OperatorTerms = &types.OperatorTerms{
				MinVTXOAmount: 1_000,
			}
			if test.legacyBudget {
				env.AutoRefreshFeeFloor = 1_000
				env.AutoRefreshFeeRatePPM = 1_000_000
			}

			decision := evaluateQuote(
				t.Context(), env, RoundID{}, intents, quote,
			)
			if test.accept {
				require.IsType(t, &QuoteAccepted{}, decision)

				return
			}
			rejected, ok := decision.(*QuoteRejected)
			require.True(t, ok)
			require.Contains(
				t, rejected.Reason,
				"automatic refresh requires zero fee",
			)
			if test.mixed {
				require.Contains(
					t, rejected.Reason,
					"mixed manual/automatic round",
				)
				require.Contains(
					t, rejected.Reason,
					"retry the manual request separately",
				)
			}
		})
	}
}

// TestAutomaticRefreshPaidResealRollsBack proves that a free first quote
// cannot authorize a later charge and that rejection releases the inputs.
func TestAutomaticRefreshPaidResealRollsBack(t *testing.T) {
	t.Parallel()

	intents := maintenanceIntents(t)
	first := quoteFromIntents(t, intents, 0)
	first.SealPass = 1
	state := &QuoteReceivedState{Intents: intents, Quote: first}
	reseal := quoteFromIntents(t, intents, 261)
	reseal.SealPass = 2
	reseal.VTXOQuotes[1].AmountSat -= 261
	env := quoteReceivedTestEnv(1_000_000)
	transition, err := state.ProcessEvent(
		t.Context(), &JoinRoundQuoteReceived{
			Quote: reseal,
		},
		env,
	)
	require.NoError(t, err)
	events := transition.NewEvents.UnwrapOr(ClientEmittedEvent{})
	require.Len(t, events.InternalEvent, 1)
	decision := events.InternalEvent[0]
	rejected, ok := decision.(*QuoteRejected)
	require.True(t, ok)
	require.Contains(
		t, rejected.Reason, "automatic refresh requires zero fee",
	)

	transition, err = transition.NextState.ProcessEvent(
		t.Context(), decision, env,
	)
	require.NoError(t, err)
	require.IsType(t, &ClientFailedState{}, transition.NextState)
	outbox := transition.NewEvents.UnwrapOr(ClientEmittedEvent{}).Outbox
	require.IsType(t, &JoinRoundRejectOutbox{}, outbox[1])
	require.Len(t, outbox, 2)
	release, ok := outbox[0].(*ReleaseForfeitReservation)
	require.True(t, ok)
	require.ElementsMatch(t, []wire.OutPoint{
		*intents.Forfeits[0].VTXOOutpoint,
		*intents.Forfeits[1].VTXOOutpoint,
	}, release.Outpoints)

	// Exercise delivery, not just outbox shape: a failed server send must
	// not prevent the manager from receiving both local releases.
	h := newActorTestHarness(t)
	sendErr := errors.New("server mailbox unavailable")
	h.actor.cfg.ServerConn = &failedQuoteRejectRef{
		mockServerConnRef: h.serverConn,
		err:               sendErr,
	}
	err = h.actor.processOutbox(h.ctx, outbox)
	require.ErrorIs(t, err, sendErr)
	messages := h.vtxoManager.getMessages()
	require.Len(t, messages, 1)
	request, ok := messages[0].(*actormsg.ReleaseForfeitRequest)
	require.True(t, ok)
	require.ElementsMatch(t, release.Outpoints, request.Outpoints)
}

// failedQuoteRejectRef simulates a server mailbox refusing the reject message.
type failedQuoteRejectRef struct {
	*mockServerConnRef
	err error
}

// Tell fails the remote send while the embedded ref supplies its identity.
func (r *failedQuoteRejectRef) Tell(context.Context,
	serverconn.ServerConnMsg) error {

	return r.err
}

// TestEvaluateQuoteAssetCarrierFloor verifies that quoted asset-bearing VTXOs
// are checked against EffectiveAssetCarrierFloor independently of the plain
// Bitcoin MinVTXOAmountFloor, and that durable terms serialization preserves
// AssetCarrierFloor across restarts.
func TestEvaluateQuoteAssetCarrierFloor(t *testing.T) {
	t.Parallel()

	intents, _ := buildEchoTestIntents(t)
	intents.VTXOs[0].AssetRef = "asset:deadbeef"
	intents.VTXOs[0].Amount = 330
	// Boarding input is 130_000 and leave output is 25_000; 330 + 99_670 +
	// 25_000 + 5_000 fee = 130_000.
	intents.VTXOs[1].Amount = 99_670

	terms := &types.OperatorTerms{
		DustLimit:         1_000,
		MinVTXOAmount:     1_000,
		AssetCarrierFloor: 330,
	}

	// Verify durable round-trip preserves AssetCarrierFloor.
	encoded, err := encodeDurableTerms(terms)
	require.NoError(t, err)
	decoded, err := decodeDurableTerms(encoded)
	require.NoError(t, err)
	require.Equal(t, btcutil.Amount(330), decoded.AssetCarrierFloor)
	require.Equal(
		t, btcutil.Amount(330), decoded.EffectiveAssetCarrierFloor(),
	)

	// Verify checkpoints written before TLV 31 (AssetCarrierFloor) was
	// added still decode cleanly and fall back to MinVTXOAmountFloor.
	legacyTerms := durableTerms{
		DustLimit:     1_000,
		MinVTXOAmount: 1_000,
	}
	legacyRaw, err := encodeDurableFields(legacyTerms.requiredRecords()...)
	require.NoError(t, err)
	legacyDecoded, err := decodeDurableTerms(legacyRaw)
	require.NoError(t, err)
	require.Zero(t, legacyDecoded.AssetCarrierFloor)
	require.Equal(
		t, btcutil.Amount(1_000),
		legacyDecoded.EffectiveAssetCarrierFloor(),
	)

	env := quoteReceivedTestEnv(200_000)
	env.OperatorTerms = decoded

	// 330-sat asset VTXO + plain BTC change >= 1,000 sats is accepted.
	quote := quoteFromIntents(t, intents, 5_000)
	decision := evaluateQuote(
		t.Context(), env, RoundID{}, intents, quote,
	)
	require.IsType(t, &QuoteAccepted{}, decision)

	// Sub-floor asset VTXO (329 sats) is rejected against the 330-sat
	// carrier floor.
	subFloorIntents := intents
	subFloorIntents.VTXOs = append(
		[]types.VTXORequest(nil), intents.VTXOs...,
	)
	subFloorIntents.VTXOs[0].Amount = 329
	subFloorAsset := quoteFromIntents(t, subFloorIntents, 5_001)
	decision = evaluateQuote(
		t.Context(), env, RoundID{}, subFloorIntents, subFloorAsset,
	)
	rejected, ok := decision.(*QuoteRejected)
	require.True(t, ok)
	require.Contains(t, rejected.Reason, "below operator minimum 330")

	// Plain Bitcoin change VTXO below 1,000 sats is still rejected against
	// MinVTXOAmountFloor even when AssetCarrierFloor is 330.
	subFloorBTC := quoteFromIntents(t, intents, 104_340)
	subFloorBTC.VTXOQuotes[0].AmountSat = 330
	subFloorBTC.VTXOQuotes[1].AmountSat = 330
	decision = evaluateQuote(
		t.Context(), env, RoundID{}, intents, subFloorBTC,
	)
	rejected, ok = decision.(*QuoteRejected)
	require.True(t, ok)
	require.Contains(t, rejected.Reason, "below operator minimum 1000")
}

// TestAssetOnlyRefreshRequiresZeroFee verifies that an asset-only refresh
// whose asset output carries IsChange=true accepts zero-fee quotes preserving
// carrier amounts (including at the 330-sat asset carrier floor) and rejects
// any non-zero fee or carrier-amount shift, while leaving paid asset boarding
// unaffected.
func TestAssetOnlyRefreshRequiresZeroFee(t *testing.T) {
	t.Parallel()

	operator, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	makeAssetRefresh := func(amounts ...btcutil.Amount) Intents {
		t.Helper()

		var intents Intents
		for i, amount := range amounts {
			req := mkReq(t, operator.PubKey(), byte(i+1), true).req
			req.Amount = amount
			req.AssetRef = "asset:11"
			req.AssetAmount = 250
			req.FixedAmount = true
			req.Origin = types.VTXOOriginRoundRefresh
			op := wire.OutPoint{Index: uint32(i)}
			intents.Forfeits = append(
				intents.Forfeits, types.ForfeitRequest{
					VTXOOutpoint: &op,
					Amount:       amount,
					AssetRef:     "asset:11",
					AssetAmount:  250,
				},
			)
			intents.VTXOs = append(intents.VTXOs, req)
		}
		designateAssetRefreshChangeMarker(nil, intents.VTXOs, nil)

		return intents
	}

	newEnv := func() *ClientEnvironment {
		env := quoteReceivedTestEnv(1_000_000)
		env.OperatorTerms = &types.OperatorTerms{
			MinVTXOAmount:     1_000,
			AssetCarrierFloor: 330,
		}

		return env
	}

	t.Run("single 330-sat carrier zero fee accepted", func(t *testing.T) {
		t.Parallel()

		intents := makeAssetRefresh(330)
		quote := quoteFromIntents(t, intents, 0)
		decision := evaluateQuote(
			t.Context(), newEnv(), RoundID{}, intents, quote,
		)
		require.IsType(t, &QuoteAccepted{}, decision)
	})

	t.Run("multiple asset carriers zero fee accepted", func(t *testing.T) {
		t.Parallel()

		intents := makeAssetRefresh(330, 1_000)
		quote := quoteFromIntents(t, intents, 0)
		decision := evaluateQuote(
			t.Context(), newEnv(), RoundID{}, intents, quote,
		)
		require.IsType(t, &QuoteAccepted{}, decision)
	})

	t.Run("non-zero fee deducting from asset carrier rejected", func(
		t *testing.T) {

		t.Parallel()

		intents := makeAssetRefresh(1_000)
		quote := quoteFromIntents(t, intents, 100)
		quote.VTXOQuotes[0].AmountSat = 900
		decision := evaluateQuote(
			t.Context(), newEnv(), RoundID{}, intents, quote,
		)
		rejected, ok := decision.(*QuoteRejected)
		require.True(t, ok)
		require.Contains(
			t, rejected.Reason,
			"asset-only refresh requires zero fee",
		)
	})

	t.Run("asset transfer with fee still accepted", func(t *testing.T) {
		t.Parallel()

		intents := makeAssetRefresh(1_000)
		intents.VTXOs[0].Origin = types.VTXOOriginRoundTransfer
		quote := quoteFromIntents(t, intents, 100)
		quote.VTXOQuotes[0].AmountSat = 900
		decision := evaluateQuote(
			t.Context(), newEnv(), RoundID{}, intents, quote,
		)
		require.IsType(t, &QuoteAccepted{}, decision)
	})
}

// TestDesignateAssetRefreshChangeMarkerAndQuoteProperty fuzzes random mixes of
// boarding inputs, leaves, plain BTC outputs, and asset outputs (refresh,
// auto-refresh, transfer) through designateChangeMarker +
// designateAssetRefreshChangeMarker + evaluateQuote to prove two invariants:
// no accepted quote ever alters a fixed asset carrier, and whenever
// hasAssetRefreshChange holds, no accepted quote ever charges a non-zero fee
// or alters any asset carrier amount.
func TestDesignateAssetRefreshChangeMarkerAndQuoteProperty(t *testing.T) {
	t.Parallel()

	operator, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	rng := rand.New(rand.NewPCG(0x1781, 0xfeedface))
	origins := []types.VTXOOrigin{
		types.VTXOOriginRoundRefresh,
		types.VTXOOriginAutoRefresh,
		types.VTXOOriginRoundTransfer,
	}

	env := quoteReceivedTestEnv(1_000_000)
	env.OperatorTerms = &types.OperatorTerms{
		MinVTXOAmount:     1_000,
		AssetCarrierFloor: 330,
	}

	for trial := range 300 {
		var intents Intents
		nVTXOs := 1 + rng.IntN(4)
		for i := range nVTXOs {
			isAsset := rng.IntN(2) == 0
			amt := btcutil.Amount(1_000 + rng.IntN(5_000))
			if isAsset && rng.IntN(2) == 0 {
				amt = btcutil.Amount(330 + rng.IntN(700))
			}

			req := mkReq(
				t, operator.PubKey(), byte(i+1), true,
			).req
			req.Amount = amt
			req.Origin = origins[rng.IntN(len(origins))]
			if isAsset {
				req.AssetRef = "asset:11"
				req.AssetAmount = uint64(100 + rng.IntN(500))
				req.FixedAmount = true
			}

			op := wire.OutPoint{
				Index: uint32(trial*10 + i),
			}
			intents.Forfeits = append(
				intents.Forfeits, types.ForfeitRequest{
					VTXOOutpoint: &op,
					Amount:       amt,
					AssetRef:     req.AssetRef,
					AssetAmount:  req.AssetAmount,
				},
			)
			intents.VTXOs = append(intents.VTXOs, req)
		}

		if rng.IntN(4) == 0 {
			intents.Leaves = append(
				intents.Leaves, &types.LeaveRequest{
					Output: &wire.TxOut{
						Value: 1_500,
						PkScript: append(
							[]byte{0x51, 0x20},
							make([]byte, 32)...,
						),
					},
				},
			)
			op := wire.OutPoint{Index: uint32(trial*10 + 9)}
			intents.Forfeits = append(
				intents.Forfeits, types.ForfeitRequest{
					VTXOOutpoint: &op,
					Amount:       1_500,
				},
			)
		}

		designateChangeMarker(intents.VTXOs, intents.Leaves)
		designateAssetRefreshChangeMarker(
			nil, intents.VTXOs, intents.Leaves,
		)

		for _, fee := range []int64{0, 1, 50, 250} {
			quote := quoteFromIntents(t, intents, fee)
			// Apply fee deduction to the change output (if any) or
			// output 0 to simulate an operator trying to charge a
			// fee on every candidate slot.
			targetIdx := 0
			for i, v := range intents.VTXOs {
				if v.IsChange {
					targetIdx = i
					break
				}
			}
			if quote.VTXOQuotes[targetIdx].AmountSat >= fee {
				quote.VTXOQuotes[targetIdx].AmountSat -= fee
			}

			decision := evaluateQuote(
				t.Context(), env, RoundID{}, intents, quote,
			)
			if _, accepted := decision.(*QuoteAccepted); !accepted {
				continue
			}

			if hasAssetRefreshChange(intents) {
				require.Zero(
					t, quote.OperatorFeeSat, "trial %d "+
						"accepted paid quote on "+
						"asset-only refresh", trial,
				)
				for i, v := range intents.VTXOs {
					if v.AssetRef == "" {
						continue
					}
					quoted := quote.VTXOQuotes[i].AmountSat
					require.Equal(
						t, int64(v.Amount), quoted,
						"trial %d altered carrier",
						trial,
					)
				}
			}
			for i, v := range intents.VTXOs {
				if v.AssetRef != "" && !v.IsChange {
					require.Equal(
						t, int64(v.Amount),
						quote.VTXOQuotes[i].AmountSat,
						"trial %d deducted from "+
							"fixed asset output",
						trial,
					)
				}
			}
		}
	}
}
