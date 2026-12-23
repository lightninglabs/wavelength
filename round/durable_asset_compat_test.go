package round

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/btcsuite/btclog/v2"
	"github.com/google/uuid"
	tapsdk "github.com/lightninglabs/tap-sdk"
	"github.com/lightninglabs/wavelength/baselib/protofsm"
	"github.com/lightninglabs/wavelength/lib/actormsg"
	"github.com/lightninglabs/wavelength/lib/arkscript"
	"github.com/lightninglabs/wavelength/lib/types"
	"github.com/lightninglabs/wavelength/wallet"
	fn "github.com/lightningnetwork/lnd/fn/v2"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/lightningnetwork/lnd/tlv"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// TestDurableAssetAuthorizationPath preserves the real composed asset leaf,
// including its control block, so cold restore cannot select a different join
// authorization path from the one proved by the asset boarding constructor.
func TestDurableAssetAuthorizationPath(t *testing.T) {
	owner, _ := btcec.PrivKeyFromBytes([]byte{11})
	operator, _ := btcec.PrivKeyFromBytes([]byte{12})
	deposit := newTestAssetBoarding(t, owner.PubKey(), operator.PubKey())
	intent, err := NewAssetBoardingIntent(
		deposit, &chaincfg.RegressionNetParams,
	)
	require.NoError(t, err)
	encoded, err := encodeDurableBoarding(intent)
	require.NoError(t, err)
	restored, err := decodeDurableBoarding(
		encoded, &chaincfg.RegressionNetParams,
	)
	require.NoError(t, err)
	require.NotNil(t, restored.AuthSpend)
	before, err := intent.AuthSpend.Encode()
	require.NoError(t, err)
	after, err := restored.AuthSpend.Encode()
	require.NoError(t, err)
	require.Equal(t, before, after)
	require.NoError(
		t, restored.AuthSpend.VerifyBindsToPkScript(deposit.PkScript),
	)
}

// TestDurableLegacyVersionOneState keeps existing Bitcoin checkpoint decoding
// while new writers use version two to prevent old readers dropping AuthSpend.
func TestDurableLegacyVersionOneState(t *testing.T) {
	raw, err := encodeClientState(&Idle{})
	require.NoError(t, err)
	var record clientStateRecord
	require.NoError(t, decodeDurableFields(raw, record.records()...))
	require.EqualValues(t, 2, record.Version)
	record.Version = 1
	legacy, err := encodeDurableFields(record.records()...)
	require.NoError(t, err)
	state, lost, err := decodeClientState(
		legacy, &chaincfg.RegressionNetParams,
	)
	require.NoError(t, err)
	require.False(t, lost)
	require.IsType(t, &Idle{}, state)
	record.Version = 3
	unknown, err := encodeDurableFields(record.records()...)
	require.NoError(t, err)
	_, _, err = decodeClientState(unknown, &chaincfg.RegressionNetParams)
	require.ErrorContains(t, err, "unknown client state version")
}

// TestDurableMissingAssetAuthorizationFailsClosed models a version-one
// prototype snapshot that retained asset disclosure but omitted AuthSpend.
// Restore must refuse it rather than substitute the standard Bitcoin leaf.
func TestDurableMissingAssetAuthorizationFailsClosed(t *testing.T) {
	legacy := durableBoarding{AssetRef: []byte("legacy-asset")}
	raw, err := encodeDurableFields(legacy.records()...)
	require.NoError(t, err)
	_, err = decodeDurableBoarding(raw, &chaincfg.RegressionNetParams)
	require.ErrorContains(t, err, "missing authorization path")
	intent := durableBoardingFixture(t)
	intent.AuthSpend = nil
	_, err = encodeDurableBoarding(intent)
	require.ErrorContains(t, err, "requires authorization path")
}

// TestDurableLegacyBoardingWithoutAuthRecord uses the exact original record
// identities, omitting record 51 entirely rather than writing an empty value.
// Bitcoin intent ownership survives; an asset disclosure still fails closed.
func TestDurableLegacyBoardingWithoutAuthRecord(t *testing.T) {
	intent := durableBoardingFixture(t)
	intent.AuthSpend = nil
	intent.Request.AssetRef = ""
	intent.Request.AssetAmount = 0
	intent.Request.AssetDigest = nil
	intent.Request.AssetProof = nil
	intent.Request.AssetCommitmentLeafHash = nil
	intent.Request.AssetWitness = nil
	raw, err := encodeDurableBoarding(intent)
	require.NoError(t, err)
	var record durableBoarding
	require.NoError(t, decodeDurableFields(raw, record.records()...))
	legacyRecords := make([]tlv.Record, 0, 25)
	for _, field := range record.records() {
		if field.Type() <= 49 {
			legacyRecords = append(legacyRecords, field)
		}
	}
	legacy, err := encodeDurableFields(legacyRecords...)
	require.NoError(t, err)
	restored, err := decodeDurableBoarding(
		legacy, &chaincfg.RegressionNetParams,
	)
	require.NoError(t, err)
	require.Equal(t, intent.Outpoint, restored.Outpoint)
	require.Equal(t, intent.Address.KeyDesc, restored.Address.KeyDesc)
	require.Nil(t, restored.AuthSpend)
	// Exercise the outer version-one decoder with a nonempty boarding list.
	stateRaw, err := encodeClientState(
		&PendingRoundAssembly{
			Boarding: []BoardingIntent{intent},
		},
	)
	require.NoError(t, err)
	var stateRecord clientStateRecord
	require.NoError(
		t,
		decodeDurableFields(
			stateRaw, stateRecord.records()...,
		),
	)
	var intentsRecord durableIntents
	require.NoError(
		t,
		decodeDurableFields(
			stateRecord.Intents, intentsRecord.records()...,
		),
	)
	intentsRecord.Boarding, err = encodeDurableList(
		[][]byte{legacy}, durableBlob,
	)
	require.NoError(t, err)
	stateRecord.Intents, err = encodeDurableFields(
		intentsRecord.records()...,
	)
	require.NoError(t, err)
	stateRecord.Version = 1
	stateRaw, err = encodeDurableFields(stateRecord.records()...)
	require.NoError(t, err)
	state, lost, err := decodeClientState(
		stateRaw, &chaincfg.RegressionNetParams,
	)
	require.NoError(t, err)
	require.False(t, lost)
	assembly, ok := state.(*PendingRoundAssembly)
	require.True(t, ok)
	require.Equal(t, intent.Outpoint, assembly.Boarding[0].Outpoint)
	record.AssetRef = []byte("asset")
	legacyRecords = record.records()[:25]
	legacy, err = encodeDurableFields(legacyRecords...)
	require.NoError(t, err)
	_, err = decodeDurableBoarding(legacy, &chaincfg.RegressionNetParams)
	require.ErrorContains(t, err, "missing authorization path")
}

// TestDurableAssetRefreshRequestRoundTrip verifies that asset metadata and
// composed BIP-322 AuthSpend survive durable RefreshVTXORequest encoding,
// legacy checkpoints without optional TLV tags 21-25 still decode cleanly,
// and partial or non-canonical asset refresh payloads fail closed.
func TestDurableAssetRefreshRequestRoundTrip(t *testing.T) {
	t.Parallel()

	owner, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	operator, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	policy, err := arkscript.EncodeStandardVTXOTemplate(
		owner.PubKey(), operator.PubKey(), 144,
	)
	require.NoError(t, err)

	assetRoot := chainhash.HashH([]byte("asset-auto-refresh-root"))
	authSpend, err := arkscript.ComposedBoardingExitSpend(
		owner.PubKey(), operator.PubKey(), 144, assetRoot,
	)
	require.NoError(t, err)
	assetRef := tapsdk.AssetRefFromAssetID(tapsdk.AssetID{0x42}).String()

	baseReq := &RefreshVTXORequest{
		VTXOOutpoint: wire.OutPoint{
			Hash:  chainhash.HashH([]byte("asset-refresh-vtxo")),
			Index: 1,
		},
		Amount:         330,
		OperatorFee:    0,
		Automatic:      true,
		BatchExpiry:    1_000,
		TriggerHeight:  900,
		ExpandCohort:   true,
		OperatorKey:    operator.PubKey(),
		PolicyTemplate: policy,
		OwnerKey: keychain.KeyDescriptor{
			KeyLocator: keychain.KeyLocator{
				Family: 7,
				Index:  3,
			},
			PubKey: owner.PubKey(),
		},
		AssetRef:    assetRef,
		AssetAmount: 500,
		AuthSpend:   authSpend,
	}

	// Full asset refresh round-trips through durable encode/decode and sets
	// durableRefreshFlagAsset so older daemons fail closed on unknown flags
	// instead of silently decoding an asset refresh as plain Bitcoin.
	raw, err := encodeDurableRefresh(baseReq)
	require.NoError(t, err)
	var encodedRecord durableRefresh
	require.NoError(
		t,
		decodeDurableFieldsWithOptional(
			raw, encodedRecord.records(),
			encodedRecord.optionalRecords(),
		),
	)
	require.NotZero(
		t, encodedRecord.Flags&durableRefreshFlagAsset,
		"asset refresh must set bit 2 so older readers fail closed",
	)
	require.NotZero(
		t, encodedRecord.Flags & ^uint8(3),
		"legacy bitmask check must reject asset refresh records",
	)
	restored, err := decodeDurableRefresh(raw)
	require.NoError(t, err)
	require.Equal(t, baseReq.VTXOOutpoint, restored.VTXOOutpoint)
	require.Equal(t, baseReq.Amount, restored.Amount)
	require.Equal(t, baseReq.AssetRef, restored.AssetRef)
	require.Equal(t, baseReq.AssetAmount, restored.AssetAmount)
	require.NotNil(t, restored.AuthSpend)
	wantAuth, err := authSpend.Encode()
	require.NoError(t, err)
	gotAuth, err := restored.AuthSpend.Encode()
	require.NoError(t, err)
	require.Equal(t, wantAuth, gotAuth)

	// Plain Bitcoin refresh omits optional TLVs 21-25 and leaves bit 2
	// clear so pre-asset checkpoints remain byte-identical.
	btcReq := *baseReq
	btcReq.AssetRef = ""
	btcReq.AssetAmount = 0
	btcReq.AuthSpend = nil
	btcRaw, err := encodeDurableRefresh(&btcReq)
	require.NoError(t, err)
	var btcRecord durableRefresh
	require.NoError(
		t,
		decodeDurableFieldsWithOptional(
			btcRaw, btcRecord.records(),
			btcRecord.optionalRecords(),
		),
	)
	require.Zero(t, btcRecord.Flags&durableRefreshFlagAsset)
	restoredBTC, err := decodeDurableRefresh(btcRaw)
	require.NoError(t, err)
	require.Empty(t, restoredBTC.AssetRef)
	require.Zero(t, restoredBTC.AssetAmount)
	require.Nil(t, restoredBTC.AuthSpend)

	// Flag/payload mismatches fail closed on decode.
	strippedFlag := encodedRecord
	strippedFlag.Flags &^= durableRefreshFlagAsset
	strippedRecs := append(
		strippedFlag.records(), strippedFlag.optionalRecords()...,
	)
	strippedRaw, err := encodeDurableFields(strippedRecs...)
	require.NoError(t, err)
	_, err = decodeDurableRefresh(strippedRaw)
	require.ErrorContains(t, err, "inconsistent asset refresh flags")

	flagOnly := btcRecord
	flagOnly.Flags |= durableRefreshFlagAsset
	flagOnlyRaw, err := encodeDurableFields(flagOnly.records()...)
	require.NoError(t, err)
	_, err = decodeDurableRefresh(flagOnlyRaw)
	require.ErrorContains(t, err, "inconsistent asset refresh flags")

	// Partial and non-canonical asset payloads fail closed on encode.
	badMissingAuth := *baseReq
	badMissingAuth.AuthSpend = nil
	_, err = encodeDurableRefresh(&badMissingAuth)
	require.ErrorContains(t, err, "composed authorization spend path")

	badMissingAmount := *baseReq
	badMissingAmount.AssetAmount = 0
	_, err = encodeDurableRefresh(&badMissingAmount)
	require.ErrorContains(t, err, "asset_ref and positive asset_amount")

	badAuthOnly := btcReq
	badAuthOnly.AuthSpend = authSpend
	_, err = encodeDurableRefresh(&badAuthOnly)
	require.ErrorContains(t, err, "asset_ref and positive asset_amount")

	badNonCanonical := *baseReq
	badNonCanonical.AssetRef = strings.ToUpper(assetRef)
	_, err = encodeDurableRefresh(&badNonCanonical)
	require.ErrorContains(t, err, "canonical encoding")
}

// TestAssetAutoRefreshCohortAssemblyAndRollback verifies that an asset
// RefreshVTXOCohortRequest assembles a fixed-amount asset VTXO request plus
// wallet-owned asset forfeit (IsCustom=false, AuthSpend set), promotes its
// change marker for a free-window zero-fee quote, and rolls back reservations
// when an asset refresh request is malformed.
func TestAssetAutoRefreshCohortAssemblyAndRollback(t *testing.T) {
	t.Parallel()

	owner, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	operator, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	policy, err := arkscript.EncodeStandardVTXOTemplate(
		owner.PubKey(), operator.PubKey(), 144,
	)
	require.NoError(t, err)

	assetRoot := chainhash.HashH([]byte("asset-cohort-root"))
	authSpend, err := arkscript.ComposedBoardingExitSpend(
		owner.PubKey(), operator.PubKey(), 144, assetRoot,
	)
	require.NoError(t, err)
	assetRef := tapsdk.AssetRefFromAssetID(tapsdk.AssetID{0x55}).String()
	op := wire.OutPoint{
		Hash:  chainhash.HashH([]byte("asset-cohort-op")),
		Index: 0,
	}

	req := &RefreshVTXORequest{
		VTXOOutpoint:   op,
		Amount:         330,
		Automatic:      true,
		BatchExpiry:    1_000,
		TriggerHeight:  900,
		OperatorKey:    operator.PubKey(),
		PolicyTemplate: policy,
		OwnerKey: keychain.KeyDescriptor{
			KeyLocator: keychain.KeyLocator{
				Family: 7,
				Index:  1,
			},
			PubKey: owner.PubKey(),
		},
		AssetRef:    assetRef,
		AssetAmount: 750,
		AuthSpend:   authSpend,
	}

	// Malformed request (missing AuthSpend) must reject and release the
	// reservation back to the VTXO manager.
	hBad := newActorTestHarness(t)
	badReq := *req
	badReq.AuthSpend = nil
	res := hBad.actor.handleRefreshVTXOCohortRequest(
		hBad.ctx, &RefreshVTXOCohortRequest{
			Requests: []*RefreshVTXORequest{&badReq},
		},
	)
	require.ErrorContains(t, res.Err(), "composed authorization spend path")
	msgs := hBad.vtxoManager.getMessages()
	require.Len(t, msgs, 1)
	release, ok := msgs[0].(*actormsg.ReleaseForfeitRequest)
	require.True(t, ok)
	require.Equal(t, []wire.OutPoint{op}, release.Outpoints)

	// Valid asset auto-refresh cohort enters PendingRoundAssembly with
	// asset metadata preserved and IsCustom=false.
	h := newActorTestHarness(t)
	res = h.actor.handleRefreshVTXOCohortRequest(
		h.ctx, &RefreshVTXOCohortRequest{
			Requests: []*RefreshVTXORequest{req},
		},
	)
	require.NoError(t, res.Err())
	require.Len(t, h.actor.rounds, 1)

	var assembly *PendingRoundAssembly
	for _, r := range h.actor.rounds {
		st, err := fsmState(h.ctx, r.FSM)
		require.NoError(t, err)
		assembly, ok = st.(*PendingRoundAssembly)
		require.True(t, ok)
	}
	require.Len(t, assembly.Forfeits, 1)
	require.Len(t, assembly.VTXOs, 1)
	require.False(t, assembly.Forfeits[0].IsCustom)
	require.Equal(t, assetRef, assembly.Forfeits[0].AssetRef)
	require.EqualValues(t, 750, assembly.Forfeits[0].AssetAmount)
	require.NotNil(t, assembly.Forfeits[0].AuthSpend)
	require.True(t, assembly.VTXOs[0].FixedAmount)
	require.Equal(t, types.VTXOOriginAutoRefresh, assembly.VTXOs[0].Origin)
	require.Equal(t, assetRef, assembly.VTXOs[0].AssetRef)
	require.EqualValues(t, 750, assembly.VTXOs[0].AssetAmount)
	require.Equal(t, btcutil.Amount(330), assembly.VTXOs[0].Amount)

	// Running change designation promotes the sole asset output to
	// IsChange=true, FixedAmount=false and evaluateQuote accepts 0-fee
	// quotes while rejecting non-zero fees.
	vtxoReqs := append([]types.VTXORequest(nil), assembly.VTXOs...)
	signingKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	vtxoReqs[0].SigningKey = keychain.KeyDescriptor{
		PubKey: signingKey.PubKey(),
	}
	designateChangeMarker(vtxoReqs, nil)
	designateAssetRefreshChangeMarker(nil, vtxoReqs, nil)
	require.True(t, vtxoReqs[0].IsChange)
	require.False(t, vtxoReqs[0].FixedAmount)

	intents := Intents{
		Forfeits: assembly.Forfeits,
		VTXOs:    vtxoReqs,
	}
	env := quoteReceivedTestEnv(1_000_000)
	env.OperatorTerms = &types.OperatorTerms{
		MinVTXOAmount:     1_000,
		AssetCarrierFloor: 330,
	}
	zeroQuote := quoteFromIntents(t, intents, 0)
	require.IsType(
		t, &QuoteAccepted{},
		evaluateQuote(
			t.Context(), env, RoundID{}, intents, zeroQuote,
		),
	)

	// Use a carrier strictly above AssetCarrierFloor (330) so a paid quote
	// is rejected by the zero-fee guard rather than the carrier floor.
	paidIntents := intents.Clone()
	paidIntents.Forfeits[0].Amount = 500
	paidIntents.VTXOs[0].Amount = 500
	paidQuote := quoteFromIntents(t, paidIntents, 10)
	paidQuote.VTXOQuotes[0].AmountSat = 490
	decision := evaluateQuote(
		t.Context(), env, RoundID{}, paidIntents, paidQuote,
	)
	rejected, ok := decision.(*QuoteRejected)
	require.True(t, ok)
	require.Contains(
		t, rejected.Reason, "automatic refresh requires zero fee",
	)
}

// TestPendingRoundAssemblyAssetOnlyRefreshPromotionAndQuote drives the real
// PendingRoundAssembly -> IntentRequested -> QuoteReceivedState FSM path for
// both manual and automatic asset-only refreshes, verifying change promotion on
// the wire JoinRoundOutbox, zero-fee acceptance, and paid-quote rollback.
func TestPendingRoundAssemblyAssetOnlyRefreshPromotionAndQuote(t *testing.T) {
	t.Parallel()

	assetRef := tapsdk.AssetRefFromAssetID(tapsdk.AssetID{0x61}).String()

	for _, tc := range []struct {
		name       string
		origin     types.VTXOOrigin
		wantReason string
	}{
		{
			name:       "manual asset-only refresh",
			origin:     types.VTXOOriginRoundRefresh,
			wantReason: "asset-only refresh requires zero fee",
		},
		{
			name:       "automatic asset-only refresh",
			origin:     types.VTXOOriginAutoRefresh,
			wantReason: "automatic refresh requires zero fee",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			owner, err := btcec.NewPrivateKey()
			require.NoError(t, err)
			operator, err := btcec.NewPrivateKey()
			require.NoError(t, err)
			policy, err := arkscript.EncodeStandardVTXOTemplate(
				owner.PubKey(), operator.PubKey(), 144,
			)
			require.NoError(t, err)
			op := wire.OutPoint{
				Hash:  chainhash.HashH([]byte(tc.name)),
				Index: 0,
			}

			h := newTestHarness(t)
			h.env.DisableJoinRequestAuth = true
			h.env.OperatorTerms = &types.OperatorTerms{
				MinVTXOAmount:     1_000,
				AssetCarrierFloor: 330,
			}
			h.vtxoStore.On("GetVTXO", mock.Anything, op).Return(
				&ClientVTXO{
					Outpoint: op,
					Amount:   500,
				}, nil,
			).Maybe()
			h.withState(&PendingRoundAssembly{
				Forfeits: []types.ForfeitRequest{{
					VTXOOutpoint: &op,
					Amount:       500,
					AssetRef:     assetRef,
					AssetAmount:  400,
				}},
				VTXOs: []types.VTXORequest{{
					Amount:                500,
					PolicyTemplate:        policy,
					FixedAmount:           true,
					Origin:                tc.origin,
					RefreshSourceOutpoint: &op,
					AssetRef:              assetRef,
					AssetAmount:           400,
				}},
			})

			transition, err := h.sendEvent(&IntentRequested{})
			require.NoError(t, err)
			require.NotNil(t, transition)

			sent := assertStateType[*IntentSentState](h)
			require.Len(t, sent.Intents.VTXOs, 1)
			require.True(t, sent.Intents.VTXOs[0].IsChange)
			require.False(t, sent.Intents.VTXOs[0].FixedAmount)

			outbox := transition.NewEvents.UnwrapOr(
				ClientEmittedEvent{},
			).Outbox
			var joinOut *JoinRoundRequest
			for _, msg := range outbox {
				if j, ok := msg.(*JoinRoundRequest); ok {
					joinOut = j
					break
				}
			}
			require.NotNil(t, joinOut)
			require.Len(t, joinOut.VTXORequests, 1)
			require.True(t, joinOut.VTXORequests[0].IsChange)
			require.False(t, joinOut.VTXORequests[0].FixedAmount)

			// Zero-fee quote is accepted into RoundJoinedState.
			zeroQuote := quoteFromIntents(t, sent.Intents, 0)
			hAccept := newTestHarness(t)
			hAccept.env.OperatorTerms = h.env.OperatorTerms
			hAccept.vtxoStore.On(
				"GetVTXO", mock.Anything, op,
			).Return(
				&ClientVTXO{
					Outpoint: op,
					Amount:   500,
				}, nil,
			).Maybe()
			hAccept.withState(&QuoteReceivedState{
				RoundID: RoundID{},
				Intents: sent.Intents,
				Quote:   zeroQuote,
			})
			decision := evaluateQuote(
				t.Context(), hAccept.env, RoundID{},
				sent.Intents, zeroQuote,
			)
			require.IsType(t, &QuoteAccepted{}, decision)
			_, err = hAccept.sendEvent(decision)
			require.NoError(t, err)
			assertStateType[*RoundJoinedState](hAccept)

			// Paid quote above carrier floor is rejected by the
			// zero-fee guard and releases the forfeit reservation.
			paidQuote := quoteFromIntents(t, sent.Intents, 10)
			paidQuote.VTXOQuotes[0].AmountSat = 490
			hReject := newTestHarness(t)
			hReject.env.OperatorTerms = h.env.OperatorTerms
			hReject.vtxoStore.On(
				"GetVTXO", mock.Anything, op,
			).Return(
				&ClientVTXO{
					Outpoint: op,
					Amount:   500,
				}, nil,
			).Maybe()
			hReject.withState(&QuoteReceivedState{
				RoundID: RoundID{},
				Intents: sent.Intents,
				Quote:   paidQuote,
			})
			decision = evaluateQuote(
				t.Context(), hReject.env, RoundID{},
				sent.Intents, paidQuote,
			)
			rejected, ok := decision.(*QuoteRejected)
			require.True(t, ok)
			require.Contains(t, rejected.Reason, tc.wantReason)

			rejectTr, err := hReject.sendEvent(rejected)
			require.NoError(t, err)
			assertStateType[*ClientFailedState](hReject)
			rejectOutbox := rejectTr.NewEvents.UnwrapOr(
				ClientEmittedEvent{},
			).Outbox
			require.Len(t, rejectOutbox, 2)
			rel, ok := rejectOutbox[0].(*ReleaseForfeitReservation)
			require.True(t, ok)
			require.Equal(t, []wire.OutPoint{op}, rel.Outpoints)
			require.IsType(
				t, &JoinRoundRejectOutbox{}, rejectOutbox[1],
			)
		})
	}
}

// TestAssetRefreshAssemblyIsolation verifies that asset-only refreshes (both
// automatic and manual) never share a PendingRoundAssembly with plain Bitcoin
// refreshes, leaves, or foreign assets, while same-asset automatic cohorts
// still coalesce up to the proof budget.
func TestAssetRefreshAssemblyIsolation(t *testing.T) {
	t.Parallel()

	owner, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	operator, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	policy, err := arkscript.EncodeStandardVTXOTemplate(
		owner.PubKey(), operator.PubKey(), 144,
	)
	require.NoError(t, err)

	assetRefA := tapsdk.AssetRefFromAssetID(tapsdk.AssetID{0x71}).String()
	assetRefB := tapsdk.AssetRefFromAssetID(tapsdk.AssetID{0x72}).String()

	makeCohortReq := func(tag string, idx uint32, amount int64,
		assetRef string, assetAmt uint64) *RefreshVTXORequest {

		t.Helper()

		req := &RefreshVTXORequest{
			VTXOOutpoint: wire.OutPoint{
				Hash:  chainhash.HashH([]byte(tag)),
				Index: idx,
			},
			Amount:         amount,
			Automatic:      true,
			BatchExpiry:    1_000,
			TriggerHeight:  900,
			OperatorKey:    operator.PubKey(),
			PolicyTemplate: policy,
			OwnerKey: keychain.KeyDescriptor{
				KeyLocator: keychain.KeyLocator{
					Family: 7,
					Index:  idx,
				},
				PubKey: owner.PubKey(),
			},
		}
		if assetRef != "" {
			root := chainhash.HashH([]byte(tag + ":" + assetRef))
			auth, err := arkscript.ComposedBoardingExitSpend(
				owner.PubKey(), operator.PubKey(), 144, root,
			)
			require.NoError(t, err)
			req.AssetRef = assetRef
			req.AssetAmount = assetAmt
			req.AuthSpend = auth
		}

		return req
	}

	t.Run("asset assembly isolates BTC, foreign asset, and manual "+
		"findAssemblingRound while coalescing same asset", func(
		t *testing.T) {

		t.Parallel()

		h := newActorTestHarness(t)
		asset1 := makeCohortReq("asset-a-1", 0, 330, assetRefA, 100)
		asset2 := makeCohortReq("asset-a-2", 1, 330, assetRefA, 200)
		foreign := makeCohortReq("asset-b-1", 2, 330, assetRefB, 300)
		btc := makeCohortReq("btc-1", 3, 10_000, "", 0)

		res := h.actor.handleRefreshVTXOCohortRequest(
			h.ctx, &RefreshVTXOCohortRequest{
				Requests: []*RefreshVTXORequest{asset1},
			},
		)
		require.NoError(t, res.Err())
		require.Len(t, h.actor.rounds, 1)

		// Plain BTC automatic cohort defers and releases instead of
		// co-batching with the asset cohort.
		res = h.actor.handleRefreshVTXOCohortRequest(
			h.ctx, &RefreshVTXOCohortRequest{
				Requests: []*RefreshVTXORequest{btc},
			},
		)
		require.NoError(t, res.Err())
		msgs := h.vtxoManager.getMessages()
		require.Len(t, msgs, 1)
		rel, ok := msgs[0].(*actormsg.ReleaseForfeitRequest)
		require.True(t, ok)
		require.Equal(
			t, []wire.OutPoint{btc.VTXOOutpoint}, rel.Outpoints,
		)

		// Foreign asset automatic cohort also defers and releases.
		res = h.actor.handleRefreshVTXOCohortRequest(
			h.ctx, &RefreshVTXOCohortRequest{
				Requests: []*RefreshVTXORequest{foreign},
			},
		)
		require.NoError(t, res.Err())
		msgs = h.vtxoManager.getMessages()
		require.Len(t, msgs, 2)
		rel, ok = msgs[1].(*actormsg.ReleaseForfeitRequest)
		require.True(t, ok)
		require.Equal(
			t, []wire.OutPoint{foreign.VTXOOutpoint}, rel.Outpoints,
		)

		// Same-asset automatic cohort coalesces cleanly.
		res = h.actor.handleRefreshVTXOCohortRequest(
			h.ctx, &RefreshVTXOCohortRequest{
				Requests: []*RefreshVTXORequest{asset2},
			},
		)
		require.NoError(t, res.Err())
		require.Len(t, h.actor.rounds, 1)
		for _, r := range h.actor.rounds {
			st, err := fsmState(h.ctx, r.FSM)
			require.NoError(t, err)
			assembly, ok := st.(*PendingRoundAssembly)
			require.True(t, ok)
			require.Len(t, assembly.Forfeits, 2)
			require.Len(t, assembly.VTXOs, 2)
		}

		// A user intent arriving while the automatic asset cohort is
		// waiting preempts the auto cohort, releasing its forfeits and
		// keeping at most one open assembly.
		require.Nil(t, h.actor.findAssemblingRound(h.ctx))
		require.Empty(t, h.actor.rounds)
		msgs = h.vtxoManager.getMessages()
		require.Len(t, msgs, 3)
		rel, ok = msgs[2].(*actormsg.ReleaseForfeitRequest)
		require.True(t, ok)
		require.ElementsMatch(
			t, []wire.OutPoint{
				asset1.VTXOOutpoint, asset2.VTXOOutpoint,
			}, rel.Outpoints,
		)
	})

	t.Run("single assembly invariant across manual and auto intents", func(
		t *testing.T) {

		t.Parallel()

		h := newActorTestHarness(t)
		btcAuto := makeCohortReq("btc-open", 0, 10_000, "", 0)
		assetAuto := makeCohortReq("asset-auto", 1, 330, assetRefA, 100)

		res := h.actor.handleRefreshVTXOCohortRequest(
			h.ctx, &RefreshVTXOCohortRequest{
				Requests: []*RefreshVTXORequest{btcAuto},
			},
		)
		require.NoError(t, res.Err())
		require.Len(t, h.actor.rounds, 1)

		// Asset automatic cohort defers rather than joining BTC auto.
		res = h.actor.handleRefreshVTXOCohortRequest(
			h.ctx, &RefreshVTXOCohortRequest{
				Requests: []*RefreshVTXORequest{assetAuto},
			},
		)
		require.NoError(t, res.Err())
		msgs := h.vtxoManager.getMessages()
		require.Len(t, msgs, 1)

		// Manual asset-only refresh preempts the waiting automatic BTC
		// cohort instead of opening a second concurrent assembly.
		manualOp1 := wire.OutPoint{
			Hash:  chainhash.HashH([]byte("manual-asset-1")),
			Index: 2,
		}
		manualOp2 := wire.OutPoint{
			Hash:  chainhash.HashH([]byte("manual-asset-2")),
			Index: 3,
		}
		manualForeignOp := wire.OutPoint{
			Hash:  chainhash.HashH([]byte("manual-asset-b")),
			Index: 4,
		}
		manualBTCOp := wire.OutPoint{
			Hash:  chainhash.HashH([]byte("manual-btc")),
			Index: 5,
		}
		makeManualAssetPkg := func(op wire.OutPoint,
			ref string) *IntentPackage {

			v := types.VTXORequest{
				Amount:         330,
				PolicyTemplate: policy,
				FixedAmount:    true,
				Origin:         types.VTXOOriginRoundRefresh,
				AssetRef:       ref,
				AssetAmount:    250,
			}

			f := types.ForfeitRequest{
				VTXOOutpoint: &op,
				Amount:       330,
				AssetRef:     ref,
				AssetAmount:  250,
				AuthSpend:    assetAuto.AuthSpend,
			}

			return &IntentPackage{
				Intents: Intents{
					Forfeits: []types.ForfeitRequest{
						f,
					},
					VTXOs: []types.VTXORequest{
						v,
					},
				},
			}
		}

		res = h.actor.handleRegisterIntent(
			h.ctx, &RegisterIntentRequest{
				Package: makeManualAssetPkg(
					manualOp1, assetRefA,
				),
			},
		)
		require.NoError(t, res.Err())
		require.Len(t, h.actor.rounds, 1)
		msgs = h.vtxoManager.getMessages()
		require.Len(t, msgs, 2)
		preempted, ok := msgs[1].(*actormsg.ReleaseForfeitRequest)
		require.True(t, ok)
		require.Equal(
			t, []wire.OutPoint{btcAuto.VTXOOutpoint},
			preempted.Outpoints,
		)

		// Same-asset manual refresh coalesces into the open assembly.
		res = h.actor.handleRegisterIntent(
			h.ctx, &RegisterIntentRequest{
				Package: makeManualAssetPkg(
					manualOp2, assetRefA,
				),
			},
		)
		require.NoError(t, res.Err())
		require.Len(t, h.actor.rounds, 1)

		// Foreign-asset manual refresh fails closed with conflict.
		res = h.actor.handleRegisterIntent(
			h.ctx, &RegisterIntentRequest{
				Package: makeManualAssetPkg(
					manualForeignOp, assetRefB,
				),
			},
		)
		require.ErrorIs(t, res.Err(), ErrRoundAssemblyConflict)
		require.Len(t, h.actor.rounds, 1)

		// Plain BTC manual refresh fails closed with conflict while
		// the manual asset-only assembly is still open.
		btcManualVTXO := types.VTXORequest{
			Amount:         10_000,
			PolicyTemplate: policy,
			Origin:         types.VTXOOriginRoundRefresh,
		}
		btcManualPkg := &IntentPackage{
			Intents: Intents{
				Forfeits: []types.ForfeitRequest{{
					VTXOOutpoint: &manualBTCOp,
					Amount:       10_000,
				}},
				VTXOs: []types.VTXORequest{
					btcManualVTXO,
				},
			},
		}
		res = h.actor.handleRegisterIntent(
			h.ctx, &RegisterIntentRequest{
				Package: btcManualPkg,
			},
		)
		require.ErrorIs(t, res.Err(), ErrRoundAssemblyConflict)
		require.Len(t, h.actor.rounds, 1)

		// Checkpoint round-trip preserves asset-only isolation without
		// extra round metadata (L-1).
		for _, r := range h.actor.rounds {
			raw, err := encodeDurableRound(h.ctx, r)
			require.NoError(t, err)
			restored, err := decodeDurableRound(raw, h.actor.env)
			require.NoError(t, err)
			assembly, ok := restored.state.(*PendingRoundAssembly)
			require.True(t, ok)
			ref, isAuto, isAssetOnly := assemblyAssetRefreshRef(
				assembly,
			)
			require.True(t, isAssetOnly)
			require.False(t, isAuto)
			require.Equal(t, assetRefA, ref)
			require.Len(t, assembly.Forfeits, 2)
		}
	})

	t.Run("reverse conflict: manual BTC blocks manual asset-only", func(
		t *testing.T) {

		t.Parallel()

		h := newActorTestHarness(t)
		btcOp := wire.OutPoint{
			Hash:  chainhash.HashH([]byte("btc-first")),
			Index: 0,
		}
		assetOp := wire.OutPoint{
			Hash:  chainhash.HashH([]byte("asset-second")),
			Index: 1,
		}
		assetAuto := makeCohortReq("auth", 9, 330, assetRefA, 100)

		btcVTXO := types.VTXORequest{
			Amount:         10_000,
			PolicyTemplate: policy,
			Origin:         types.VTXOOriginRoundRefresh,
		}
		btcPkg := &IntentPackage{
			Intents: Intents{
				Forfeits: []types.ForfeitRequest{{
					VTXOOutpoint: &btcOp,
					Amount:       10_000,
				}},
				VTXOs: []types.VTXORequest{
					btcVTXO,
				},
			},
		}
		res := h.actor.handleRegisterIntent(
			h.ctx, &RegisterIntentRequest{
				Package: btcPkg,
			},
		)
		require.NoError(t, res.Err())
		require.Len(t, h.actor.rounds, 1)

		assetForfeit := types.ForfeitRequest{
			VTXOOutpoint: &assetOp,
			Amount:       330,
			AssetRef:     assetRefA,
			AssetAmount:  250,
			AuthSpend:    assetAuto.AuthSpend,
		}
		assetVTXO := types.VTXORequest{
			Amount:         330,
			PolicyTemplate: policy,
			FixedAmount:    true,
			Origin:         types.VTXOOriginRoundRefresh,
			AssetRef:       assetRefA,
			AssetAmount:    250,
		}
		assetPkg := &IntentPackage{
			Intents: Intents{
				Forfeits: []types.ForfeitRequest{
					assetForfeit,
				},
				VTXOs: []types.VTXORequest{
					assetVTXO,
				},
			},
		}
		res = h.actor.handleRegisterIntent(
			h.ctx, &RegisterIntentRequest{
				Package: assetPkg,
			},
		)
		require.ErrorIs(t, res.Err(), ErrRoundAssemblyConflict)
		require.Len(t, h.actor.rounds, 1)
	})

	t.Run("auto timer defers when another join is already active", func(
		t *testing.T) {

		t.Parallel()

		h := newActorTestHarness(t)
		asset1 := makeCohortReq("asset-timer", 0, 330, assetRefA, 100)

		res := h.actor.handleRefreshVTXOCohortRequest(
			h.ctx, &RefreshVTXOCohortRequest{
				Requests: []*RefreshVTXORequest{asset1},
			},
		)
		require.NoError(t, res.Err())
		require.Len(t, h.actor.rounds, 1)

		var assetRoundKey RoundKeyStr
		for k := range h.actor.rounds {
			assetRoundKey = k
		}

		// Inject a separate active unsealed join (IntentSentState).
		sentFSM := protofsm.NewStateMachine(ClientStateMachineCfg{
			Logger: btclog.Disabled,
			ErrorReporter: newLoggerErrorReporter(
				btclog.Disabled,
			),
			InitialState: &IntentSentState{},
			Env:          h.actor.env,
		})
		h.actor.startRoundFSM(h.ctx, &sentFSM)
		t.Cleanup(sentFSM.Stop)
		sentKey := TempRoundKey(uuid.New())
		sentKeyStr := RoundKeyStr(sentKey.KeyString())
		h.actor.rounds[sentKeyStr] = &RoundFSM{
			FSM: &sentFSM,
			Key: sentKey,
		}

		// Firing the automatic refresh timer must NOT send a second
		// join; it removes the auto round and releases its forfeits.
		res = h.actor.handleTimeout(h.ctx, &TimeoutMsg{
			TimeoutID: makeTimeoutID(
				assetRoundKey, TimeoutPhaseRefreshRegistration,
			),
		})
		require.NoError(t, res.Err())
		require.NotContains(t, h.actor.rounds, assetRoundKey)
		require.Contains(t, h.actor.rounds, sentKeyStr)
		msgs := h.vtxoManager.getMessages()
		require.Len(t, msgs, 1)
		rel, ok := msgs[0].(*actormsg.ReleaseForfeitRequest)
		require.True(t, ok)
		require.Equal(
			t, []wire.OutPoint{asset1.VTXOOutpoint}, rel.Outpoints,
		)
	})

	t.Run("pending routing targets assembly for join and sent for "+
		"errors", func(t *testing.T) {
		t.Parallel()

		h := newActorTestHarness(t)
		asmFSM := protofsm.NewStateMachine(ClientStateMachineCfg{
			Logger:        btclog.Disabled,
			ErrorReporter: newLoggerErrorReporter(btclog.Disabled),
			InitialState:  &PendingRoundAssembly{},
			Env:           h.actor.env,
		})
		sentFSM := protofsm.NewStateMachine(ClientStateMachineCfg{
			Logger:        btclog.Disabled,
			ErrorReporter: newLoggerErrorReporter(btclog.Disabled),
			InitialState:  &IntentSentState{},
			Env:           h.actor.env,
		})
		h.actor.startRoundFSM(h.ctx, &asmFSM)
		h.actor.startRoundFSM(h.ctx, &sentFSM)
		t.Cleanup(asmFSM.Stop)
		t.Cleanup(sentFSM.Stop)

		asmKey := TempRoundKey(uuid.New())
		sentKey := TempRoundKey(uuid.New())
		asmRound := &RoundFSM{FSM: &asmFSM, Key: asmKey}
		sentRound := &RoundFSM{FSM: &sentFSM, Key: sentKey}
		h.actor.rounds[RoundKeyStr(asmKey.KeyString())] = asmRound
		h.actor.rounds[RoundKeyStr(sentKey.KeyString())] = sentRound

		for range 20 {
			gotJoin := h.actor.findPendingRoundForEvent(
				h.ctx, &IntentRequested{},
			)
			require.Same(t, asmRound, gotJoin)

			gotErr := h.actor.findPendingRoundForEvent(
				h.ctx, &BoardingFailed{
					RoundID: fn.None[RoundID](),
					Reason:  "asset gate rejected",
				},
			)
			require.Same(t, sentRound, gotErr)
		}
	})

	t.Run("failed manual asset refresh cleans up created idle round", func(
		t *testing.T) {

		t.Parallel()

		h := newActorTestHarness(t)
		h.actor.cfg.OwnedScriptRegistrar = &failingScriptRegistrar{
			err: errors.New("script db down"),
		}
		assetAuto := makeCohortReq("auth-fail", 7, 330, assetRefA, 100)
		manualOp := wire.OutPoint{
			Hash:  chainhash.HashH([]byte("manual-fail")),
			Index: 0,
		}
		v := types.VTXORequest{
			Amount:         330,
			PolicyTemplate: policy,
			FixedAmount:    true,
			Origin:         types.VTXOOriginRoundRefresh,
			AssetRef:       assetRefA,
			AssetAmount:    250,
			OwnerKey:       assetAuto.OwnerKey,
		}
		failForfeit := types.ForfeitRequest{
			VTXOOutpoint: &manualOp,
			Amount:       330,
			AssetRef:     assetRefA,
			AssetAmount:  250,
			AuthSpend:    assetAuto.AuthSpend,
		}
		failPkg := &IntentPackage{
			Intents: Intents{
				Forfeits: []types.ForfeitRequest{
					failForfeit,
				},
				VTXOs: []types.VTXORequest{
					v,
				},
			},
		}
		res := h.actor.handleRegisterIntent(
			h.ctx, &RegisterIntentRequest{
				Package: failPkg,
			},
		)
		require.ErrorContains(t, res.Err(), "script db down")
		require.Empty(t, h.actor.rounds)
	})

	t.Run("refused board drops cleanly and releases wallet outpoints "+
		"without looping", func(t *testing.T) {
		t.Parallel()

		h := newActorTestHarness(t)
		assetAuto := makeCohortReq("auth-board", 8, 330, assetRefA, 100)
		manualOp := wire.OutPoint{
			Hash:  chainhash.HashH([]byte("manual-for-board")),
			Index: 0,
		}
		v := types.VTXORequest{
			Amount:         330,
			PolicyTemplate: policy,
			FixedAmount:    true,
			Origin:         types.VTXOOriginRoundRefresh,
			AssetRef:       assetRefA,
			AssetAmount:    250,
		}
		f := types.ForfeitRequest{
			VTXOOutpoint: &manualOp,
			Amount:       330,
			AssetRef:     assetRefA,
			AssetAmount:  250,
			AuthSpend:    assetAuto.AuthSpend,
		}
		pkg := &IntentPackage{
			Intents: Intents{
				Forfeits: []types.ForfeitRequest{
					f,
				},
				VTXOs: []types.VTXORequest{
					v,
				},
			},
		}
		res := h.actor.handleRegisterIntent(
			h.ctx, &RegisterIntentRequest{
				Package: pkg,
			},
		)
		require.NoError(t, res.Err())
		require.Len(t, h.actor.rounds, 1)

		// Simulate a durable turn processing a queued TriggerBoardMsg
		// reply while the manual asset-only refresh is open.
		deposit := h.newTestBoardingIntent()
		h.actor.durable = true
		h.actor.boardQueue = []*actormsg.TriggerBoardMsg{{
			Amounts: []btcutil.Amount{
				50_000,
			},
			Outpoints: []wire.OutPoint{
				deposit.Outpoint,
			},
		}}
		h.actor.boardFetchInFlight = true
		h.actor.boardFetchID = "fetch-conflict"

		var captured []ClientOutMsg
		h.actor.queueEffect = func(_ context.Context,
			msg ClientOutMsg) error {

			captured = append(captured, msg)

			return nil
		}

		confResp := &wallet.GetConfirmedBoardingIntentsResponse{
			Intents: []wallet.BoardingIntent{
				*deposit,
			},
		}
		res = h.actor.handleBoardingIntentsReply(
			h.ctx, &boardingIntentsReply{
				FetchID: "fetch-conflict",
				Res:     fn.Ok[wallet.WalletResp](confResp),
			},
		)
		require.NoError(t, res.Err())
		require.Empty(t, h.actor.boardQueue)
		require.False(t, h.actor.boardFetchInFlight)
		require.Len(t, h.actor.rounds, 1)
		require.Len(t, captured, 1)
		rel, ok := captured[0].(*releaseBoardingEffect)
		require.True(t, ok)
		require.Equal(
			t, []wire.OutPoint{deposit.Outpoint}, rel.outpoints,
		)
	})

	t.Run("confirming deposit skips second round while manual asset "+
		"refresh is open, and boarding-only assembly is replaceable",
		func(t *testing.T) {
			t.Parallel()

			h := newActorTestHarness(t)
			assetAuto := makeCohortReq(
				"auth-dep", 9, 330, assetRefA, 100,
			)
			manualOp := wire.OutPoint{
				Hash:  chainhash.HashH([]byte("manual-dep")),
				Index: 0,
			}
			v := types.VTXORequest{
				Amount:         330,
				PolicyTemplate: policy,
				FixedAmount:    true,
				Origin:         types.VTXOOriginRoundRefresh,
				AssetRef:       assetRefA,
				AssetAmount:    250,
			}
			f := types.ForfeitRequest{
				VTXOOutpoint: &manualOp,
				Amount:       330,
				AssetRef:     assetRefA,
				AssetAmount:  250,
				AuthSpend:    assetAuto.AuthSpend,
			}

			// First, confirm an unboarded deposit (boarding-only
			// assembly). A manual asset refresh must replace it
			// cleanly rather than getting blocked.
			deposit := h.newTestBoardingIntent()
			res := h.actor.handleWalletBoardingConfirmed(
				h.ctx, &WalletBoardingConfirmed{
					Intent: deposit,
				},
			)
			require.NoError(t, res.Err())
			require.Len(t, h.actor.rounds, 1)

			pkg := &IntentPackage{
				Intents: Intents{
					Forfeits: []types.ForfeitRequest{
						f,
					},
					VTXOs: []types.VTXORequest{
						v,
					},
				},
			}
			res = h.actor.handleRegisterIntent(
				h.ctx, &RegisterIntentRequest{
					Package: pkg,
				},
			)
			require.NoError(t, res.Err())
			require.Len(t, h.actor.rounds, 1)

			// A deposit confirming while the manual asset refresh
			// is open must not create a second assembly.
			res = h.actor.handleWalletBoardingConfirmed(
				h.ctx, &WalletBoardingConfirmed{
					Intent: h.newTestBoardingIntent(),
				},
			)
			require.NoError(t, res.Err())
			require.Len(t, h.actor.rounds, 1)

			// An unboarded boarding-only assembly must also be
			// replaceable by an automatic asset cohort.
			hAuto := newActorTestHarness(t)
			res = hAuto.actor.handleWalletBoardingConfirmed(
				hAuto.ctx, &WalletBoardingConfirmed{
					Intent: hAuto.newTestBoardingIntent(),
				},
			)
			require.NoError(t, res.Err())
			require.Len(t, hAuto.actor.rounds, 1)

			res = hAuto.actor.handleRefreshVTXOCohortRequest(
				hAuto.ctx, &RefreshVTXOCohortRequest{
					Requests: []*RefreshVTXORequest{
						assetAuto,
					},
				},
			)
			require.NoError(t, res.Err())
			require.Len(t, hAuto.actor.rounds, 1)
			require.Empty(t, hAuto.vtxoManager.getMessages())
		})

	t.Run("durable preemption routes release through outbox and excludes "+
		"incoming outpoints", func(t *testing.T) {
		t.Parallel()

		h := newActorTestHarness(t)
		asset1 := makeCohortReq("preempt-1", 0, 330, assetRefA, 100)
		asset2 := makeCohortReq("preempt-2", 1, 330, assetRefA, 200)

		res := h.actor.handleRefreshVTXOCohortRequest(
			h.ctx, &RefreshVTXOCohortRequest{
				Requests: []*RefreshVTXORequest{asset1, asset2},
			},
		)
		require.NoError(t, res.Err())
		require.Len(t, h.actor.rounds, 1)

		// Capture durable turn effects instead of delivering outside
		// the turn, and preempt with a manual refresh reusing asset1.
		var captured []ClientOutMsg
		h.actor.queueEffect = func(_ context.Context,
			msg ClientOutMsg) error {

			captured = append(captured, msg)

			return nil
		}

		v := types.VTXORequest{
			Amount:         330,
			PolicyTemplate: policy,
			FixedAmount:    true,
			Origin:         types.VTXOOriginRoundRefresh,
			AssetRef:       assetRefA,
			AssetAmount:    100,
		}
		f := types.ForfeitRequest{
			VTXOOutpoint: &asset1.VTXOOutpoint,
			Amount:       330,
			AssetRef:     assetRefA,
			AssetAmount:  100,
			AuthSpend:    asset1.AuthSpend,
		}
		manualPkg := &IntentPackage{
			Intents: Intents{
				Forfeits: []types.ForfeitRequest{
					f,
				},
				VTXOs: []types.VTXORequest{
					v,
				},
			},
		}
		res = h.actor.handleRegisterIntent(
			h.ctx, &RegisterIntentRequest{
				Package: manualPkg,
			},
		)
		require.NoError(t, res.Err())
		// Nothing sent directly to VTXOManager outside the turn.
		require.Empty(t, h.vtxoManager.getMessages())

		// Outbox contains ReleaseForfeitReservation for asset2 only
		// (asset1 is claimed by the incoming manual refresh).
		var rel *ReleaseForfeitReservation
		for _, m := range captured {
			if r, ok := m.(*ReleaseForfeitReservation); ok {
				rel = r
			}
		}
		require.NotNil(t, rel)
		require.Equal(
			t, []wire.OutPoint{asset2.VTXOOutpoint}, rel.Outpoints,
		)
	})

	t.Run("asset deposit assembly returns ErrAssetDepositInFlight", func(
		t *testing.T) {

		t.Parallel()

		h := newActorTestHarness(t)
		depFSM := protofsm.NewStateMachine(ClientStateMachineCfg{
			Logger:        btclog.Disabled,
			ErrorReporter: newLoggerErrorReporter(btclog.Disabled),
			InitialState:  &PendingRoundAssembly{},
			Env:           h.actor.env,
		})
		h.actor.startRoundFSM(h.ctx, &depFSM)
		t.Cleanup(depFSM.Stop)
		depKey := TempRoundKey(uuid.New())
		h.actor.rounds[RoundKeyStr(depKey.KeyString())] = &RoundFSM{
			FSM:          &depFSM,
			Key:          depKey,
			AssetDeposit: true,
		}

		btcOp := wire.OutPoint{
			Hash:  chainhash.HashH([]byte("btc-vs-dep")),
			Index: 0,
		}
		btcV := types.VTXORequest{
			Amount:         10_000,
			PolicyTemplate: policy,
			Origin:         types.VTXOOriginRoundRefresh,
		}
		btcPkg := &IntentPackage{
			Intents: Intents{
				Forfeits: []types.ForfeitRequest{{
					VTXOOutpoint: &btcOp,
					Amount:       10_000,
				}},
				VTXOs: []types.VTXORequest{
					btcV,
				},
			},
		}
		res := h.actor.handleRegisterIntent(
			h.ctx, &RegisterIntentRequest{
				Package: btcPkg,
			},
		)
		require.ErrorIs(t, res.Err(), ErrAssetDepositInFlight)
	})
}

type failingScriptRegistrar struct {
	err error
}

func (f *failingScriptRegistrar) RegisterOwnedScript(context.Context, []byte,
	keychain.KeyDescriptor) error {

	return f.err
}
