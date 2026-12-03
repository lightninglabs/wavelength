package round

import (
	"context"
	"testing"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/btcsuite/btclog/v2"
	tapsdk "github.com/lightninglabs/tap-sdk"
	"github.com/lightninglabs/wavelength/lib/arkscript"
	"github.com/lightninglabs/wavelength/lib/types"
	"github.com/lightningnetwork/lnd/tlv"
	"github.com/stretchr/testify/require"
)

func testCanonicalAssetRef(seed byte) string {
	return tapsdk.AssetRefFromAssetID(tapsdk.AssetID{seed}).String()
}

func testAssetAuthSpend(t *testing.T, ownerKey, operatorKey *btcec.PublicKey,
	seed byte) *arkscript.SpendPath {

	t.Helper()

	root := chainhash.HashH([]byte{seed})
	spend, err := arkscript.ComposedBoardingExitSpend(
		ownerKey, operatorKey, 144, root,
	)
	require.NoError(t, err)

	return spend
}

// TestAssetForfeitRollbackReleasesInsteadOfDropping verifies that a
// wallet-owned asset forfeit carrying a composed AuthSpend (IsCustom == false)
// always rolls back via ReleaseForfeitReservation and NEVER via
// DropCustomForfeitReservation on pre-signing round failures, while genuinely
// custom forfeits (IsCustom == true) still emit DropCustomForfeitReservation.
func TestAssetForfeitRollbackReleasesInsteadOfDropping(t *testing.T) {
	t.Parallel()

	ownerPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	btcOP := regTimeoutOutpoint(0x11, 0)
	assetOP := regTimeoutOutpoint(0x22, 0)
	customOP := regTimeoutOutpoint(0x33, 0)

	assetAuth := testAssetAuthSpend(
		t, ownerPriv.PubKey(), operatorPriv.PubKey(), 0x44,
	)
	customAuth := testAssetAuthSpend(
		t, ownerPriv.PubKey(), operatorPriv.PubKey(), 0x55,
	)

	forfeits := []types.ForfeitRequest{
		{
			VTXOOutpoint: &btcOP,
			Amount:       50_000,
		},
		{
			VTXOOutpoint: &assetOP,
			Amount:       1_000,
			AuthSpend:    assetAuth,
			AssetRef:     testCanonicalAssetRef(0x22),
			AssetAmount:  500,
			IsCustom:     false,
		},
		{
			VTXOOutpoint: &customOP,
			Amount:       25_000,
			AuthSpend:    customAuth,
			IsCustom:     true,
		},
	}

	env := &ClientEnvironment{Log: btclog.Disabled}

	cases := []struct {
		name  string
		state ClientState
		event ClientEvent
	}{
		{
			name: "registration timeout in IntentSentState",
			state: &IntentSentState{
				Intents: Intents{
					Forfeits: forfeits,
				},
			},
			event: &RegistrationTimedOut{},
		},
		{
			name: "boarding failed in IntentSentState",
			state: &IntentSentState{
				Intents: Intents{
					Forfeits: forfeits,
				},
			},
			event: &BoardingFailed{
				Reason:      "operator rejected intent",
				Recoverable: true,
			},
		},
		{
			name: "quote rejected in QuoteReceivedState",
			state: &QuoteReceivedState{
				RoundID: testRoundIDTr("quote-rej"),
				Intents: Intents{
					Forfeits: forfeits,
				},
			},
			event: &QuoteRejected{
				RoundID: testRoundIDTr("quote-rej"),
				Reason:  "fee too high",
			},
		},
		{
			name: "boarding failed in QuoteReceivedState",
			state: &QuoteReceivedState{
				RoundID: testRoundIDTr("quote-fail"),
				Intents: Intents{
					Forfeits: forfeits,
				},
			},
			event: &BoardingFailed{
				Reason:      "round aborted",
				Recoverable: true,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			tr, err := tc.state.ProcessEvent(
				context.Background(), tc.event, env,
			)
			require.NoError(t, err)
			require.NotNil(t, tr)
			require.IsType(t, &ClientFailedState{}, tr.NextState)
			require.True(t, tr.NewEvents.IsSome())

			outbox := tr.NewEvents.UnwrapOr(
				ClientEmittedEvent{},
			).Outbox

			release, ok := findOutbox[*ReleaseForfeitReservation](
				outbox,
			)
			require.True(t, ok, "expected standard release")
			require.ElementsMatch(
				t, []wire.OutPoint{btcOP, assetOP},
				release.Outpoints,
			)

			drop, ok := findOutbox[*DropCustomForfeitReservation](
				outbox,
			)
			require.True(t, ok, "expected custom drop")
			require.Equal(
				t, []wire.OutPoint{customOP}, drop.Outpoints,
			)
		})
	}
}

// TestDurableForfeitIsCustomRoundTrip verifies that TLV 13 preserves IsCustom
// across checkpoint serialization so wallet-owned asset forfeits with AuthSpend
// never decode as custom forfeits, while legacy pre-TLV-13 plain-BTC custom
// checkpoints retain IsCustom=true.
func TestDurableForfeitIsCustomRoundTrip(t *testing.T) {
	t.Parallel()

	ownerPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	op := regTimeoutOutpoint(0x61, 1)
	authSpend := testAssetAuthSpend(
		t, ownerPriv.PubKey(), operatorPriv.PubKey(), 0x61,
	)

	assetForfeit := types.ForfeitRequest{
		VTXOOutpoint: &op,
		Amount:       1_000,
		AuthSpend:    authSpend,
		AssetRef:     testCanonicalAssetRef(0x61),
		AssetAmount:  250,
		IsCustom:     false,
	}
	rawAsset, err := encodeDurableForfeit(assetForfeit)
	require.NoError(t, err)
	decodedAsset, err := decodeDurableForfeit(rawAsset)
	require.NoError(t, err)
	require.False(t, decodedAsset.IsCustom)
	require.Equal(t, assetForfeit.AssetRef, decodedAsset.AssetRef)
	require.Equal(t, assetForfeit.AssetAmount, decodedAsset.AssetAmount)
	require.NotNil(t, decodedAsset.AuthSpend)

	customForfeit := types.ForfeitRequest{
		VTXOOutpoint: &op,
		Amount:       25_000,
		AuthSpend:    authSpend,
		IsCustom:     true,
	}
	rawCustom, err := encodeDurableForfeit(customForfeit)
	require.NoError(t, err)
	decodedCustom, err := decodeDurableForfeit(rawCustom)
	require.NoError(t, err)
	require.True(t, decodedCustom.IsCustom)
	require.NotNil(t, decodedCustom.AuthSpend)

	// Legacy checkpoint without TLV 13 on a plain-BTC forfeit carrying
	// AuthSpend must still decode with IsCustom=true.
	point := durableOutpoint(op)
	amount := uint64(25_000)
	authBytes, err := authSpend.Encode()
	require.NoError(t, err)
	var empty []byte
	legacyRaw, err := encodeDurableFields(
		tlv.MakePrimitiveRecord(1, &point),
		tlv.MakePrimitiveRecord(3, &amount),
		tlv.MakePrimitiveRecord(5, &authBytes),
		tlv.MakePrimitiveRecord(7, &empty),
	)
	require.NoError(t, err)
	decodedLegacy, err := decodeDurableForfeit(legacyRaw)
	require.NoError(t, err)
	require.True(t, decodedLegacy.IsCustom)
}

// TestPendingRoundAssemblyAssetVTXODedup verifies that PendingRoundAssembly
// keeps multiple same-owner asset and Bitcoin VTXO replacements distinct and
// never collapses an asset replacement with a same-owner plain Bitcoin
// replacement in either arrival order.
func TestPendingRoundAssemblyAssetVTXODedup(t *testing.T) {
	t.Parallel()

	ownerPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	policyTemplate, err := arkscript.EncodeStandardVTXOTemplate(
		ownerPriv.PubKey(), operatorPriv.PubKey(), 144,
	)
	require.NoError(t, err)

	btcOP := regTimeoutOutpoint(0x71, 0)
	assetOP1 := regTimeoutOutpoint(0x72, 0)
	assetOP2 := regTimeoutOutpoint(0x73, 0)

	mkBTC := func(src *wire.OutPoint) types.VTXORequest {
		return types.VTXORequest{
			PolicyTemplate:        policyTemplate,
			Amount:                btcutil.Amount(50_000),
			RefreshSourceOutpoint: src,
		}
	}
	mkAsset := func(src wire.OutPoint, refSeed byte,
		amt uint64) types.VTXORequest {

		srcCopy := src

		return types.VTXORequest{
			PolicyTemplate:        policyTemplate,
			Amount:                btcutil.Amount(1_000),
			FixedAmount:           true,
			RefreshSourceOutpoint: &srcCopy,
			AssetRef:              testCanonicalAssetRef(refSeed),
			AssetAmount:           amt,
		}
	}

	env := &ClientEnvironment{Log: btclog.Disabled}

	t.Run("same owner two assets and one BTC survive", func(t *testing.T) {
		t.Parallel()

		s := &PendingRoundAssembly{}
		tr, err := s.ProcessEvent(
			context.Background(), &IntentPackage{
				VTXOs: []types.VTXORequest{
					mkAsset(assetOP1, 0x01, 100),
					mkAsset(assetOP2, 0x02, 200),
					mkBTC(&btcOP),
				},
			}, env,
		)
		require.NoError(t, err)
		next, ok := tr.NextState.(*PendingRoundAssembly)
		require.True(t, ok)
		require.Len(t, next.VTXOs, 3)

		// Re-submitting the same asset source outpoint deduplicates.
		tr2, err := next.ProcessEvent(
			context.Background(), &IntentPackage{
				VTXOs: []types.VTXORequest{
					mkAsset(assetOP1, 0x01, 100),
				},
			}, env,
		)
		require.NoError(t, err)
		next2, ok := tr2.NextState.(*PendingRoundAssembly)
		require.True(t, ok)
		require.Len(t, next2.VTXOs, 3)
	})

	t.Run("asset first then untagged BTC same owner", func(t *testing.T) {
		t.Parallel()

		s := &PendingRoundAssembly{
			VTXOs: []types.VTXORequest{
				mkAsset(assetOP1, 0x03, 150),
			},
		}
		tr, err := s.ProcessEvent(
			context.Background(), &IntentPackage{
				VTXOs: []types.VTXORequest{
					mkBTC(nil),
				},
			}, env,
		)
		require.NoError(t, err)
		next, ok := tr.NextState.(*PendingRoundAssembly)
		require.True(t, ok)
		require.Len(t, next.VTXOs, 2)
	})

	t.Run("untagged BTC first then asset same owner", func(t *testing.T) {
		t.Parallel()

		s := &PendingRoundAssembly{
			VTXOs: []types.VTXORequest{
				mkBTC(nil),
			},
		}
		tr, err := s.ProcessEvent(
			context.Background(), &IntentPackage{
				VTXOs: []types.VTXORequest{
					mkAsset(assetOP1, 0x04, 250),
				},
			}, env,
		)
		require.NoError(t, err)
		next, ok := tr.NextState.(*PendingRoundAssembly)
		require.True(t, ok)
		require.Len(t, next.VTXOs, 2)
	})
}
