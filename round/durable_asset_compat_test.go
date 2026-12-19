package round

import (
	"strings"
	"testing"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	tapsdk "github.com/lightninglabs/tap-sdk"
	"github.com/lightninglabs/wavelength/lib/actormsg"
	"github.com/lightninglabs/wavelength/lib/arkscript"
	"github.com/lightninglabs/wavelength/lib/types"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/lightningnetwork/lnd/tlv"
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

	// Full asset refresh round-trips through durable encode/decode.
	raw, err := encodeDurableRefresh(baseReq)
	require.NoError(t, err)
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

	// Plain Bitcoin refresh omits optional TLVs 21-25 and decodes cleanly.
	btcReq := *baseReq
	btcReq.AssetRef = ""
	btcReq.AssetAmount = 0
	btcReq.AuthSpend = nil
	btcRaw, err := encodeDurableRefresh(&btcReq)
	require.NoError(t, err)
	restoredBTC, err := decodeDurableRefresh(btcRaw)
	require.NoError(t, err)
	require.Empty(t, restoredBTC.AssetRef)
	require.Zero(t, restoredBTC.AssetAmount)
	require.Nil(t, restoredBTC.AuthSpend)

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

	paidQuote := quoteFromIntents(t, intents, 10)
	paidQuote.VTXOQuotes[0].AmountSat = 320
	require.IsType(
		t, &QuoteRejected{},
		evaluateQuote(
			t.Context(), env, RoundID{}, intents, paidQuote,
		),
	)
}
