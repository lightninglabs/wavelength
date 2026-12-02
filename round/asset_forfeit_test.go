package round

import (
	"bytes"
	"math"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/psbt/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightninglabs/wavelength/lib/tx"
	"github.com/lightninglabs/wavelength/lib/types"
	"github.com/lightninglabs/wavelength/rpc/roundpb"
	"github.com/lightningnetwork/lnd/tlv"
	"github.com/stretchr/testify/require"
)

// TestConnectorLeafInfoForfeitPenaltyPkScriptFromProto verifies that an
// optional per-input P2TR forfeit penalty script round-trips through FromProto
// and that non-P2TR scripts are rejected.
func TestConnectorLeafInfoForfeitPenaltyPkScriptFromProto(t *testing.T) {
	t.Parallel()

	_, anchorKey := btcec.PrivKeyFromBytes([]byte{0x55})
	p2trScript, err := txscript.PayToTaprootScript(anchorKey)
	require.NoError(t, err)

	vtxoOP := wire.OutPoint{Hash: chainhash.HashH([]byte("vtxo")), Index: 0}
	connOP := wire.OutPoint{Hash: chainhash.HashH([]byte("conn")), Index: 1}
	opKey := roundpb.OutpointToMapKey(vtxoOP)

	tx := wire.NewMsgTx(3)
	tx.AddTxOut(&wire.TxOut{Value: 1_000, PkScript: p2trScript})
	pkt, err := psbt.NewFromUnsignedTx(tx)
	require.NoError(t, err)
	var psbtBuf bytes.Buffer
	require.NoError(t, pkt.Serialize(&psbtBuf))

	makeBatch := func(penaltyScript []byte) *roundpb.ClientBatchInfo {
		return &roundpb.ClientBatchInfo{
			RoundId:   make([]byte, 16),
			BatchPsbt: psbtBuf.Bytes(),
			ConnectorLeafMap: map[string]*roundpb.ConnectorLeafInfo{
				opKey: {
					LeafOutpoint: roundpb.OutpointToProto(
						connOP,
					),
					LeafOutput: &roundpb.TxOut{
						Value:    330,
						PkScript: p2trScript,
					},
					ForfeitPenaltyPkScript: penaltyScript,
				},
			},
		}
	}

	var valid CommitmentTxBuilt
	require.NoError(t, valid.FromProto(makeBatch(p2trScript)))
	require.Equal(
		t, p2trScript, valid.ForfeitMappings[vtxoOP].
			ForfeitPenaltyPkScript,
	)

	var invalid CommitmentTxBuilt
	err = invalid.FromProto(makeBatch([]byte{0x00, 0x14, 0xaa, 0xbb}))
	require.ErrorContains(t, err, "forfeit_penalty_pk_script is not P2TR")
}

// TestDurableForfeitRequestAllowAssetTransition verifies durable TLV
// round-tripping of ForfeitRequestToVTXO with and without AllowAssetTransition.
func TestDurableForfeitRequestAllowAssetTransition(t *testing.T) {
	t.Parallel()

	_, anchorKey := btcec.PrivKeyFromBytes([]byte{0x56})
	p2trScript, err := txscript.PayToTaprootScript(anchorKey)
	require.NoError(t, err)

	for _, allowAsset := range []bool{false, true} {
		orig := &ForfeitRequestToVTXO{
			VTXOOutpoint: wire.OutPoint{
				Hash: chainhash.HashH([]byte("v")), Index: 0,
			},
			RoundID: "round-1",
			ConnectorOutpoint: wire.OutPoint{
				Hash: chainhash.HashH([]byte("c")), Index: 1,
			},
			ConnectorPkScript:     p2trScript,
			ConnectorAmount:       330,
			ServerForfeitPkScript: p2trScript,
			AllowAssetTransition:  allowAsset,
		}

		raw, err := encodeDurableForfeitRequest(orig)
		require.NoError(t, err)

		decodedMsg, err := decodeDurableForfeitRequest(raw)
		require.NoError(t, err)
		decoded, ok := decodedMsg.(*ForfeitRequestToVTXO)
		require.True(t, ok)
		require.Equal(t, allowAsset, decoded.AllowAssetTransition)
		require.Equal(
			t, orig.ServerForfeitPkScript,
			decoded.ServerForfeitPkScript,
		)
	}
}

// TestDurableConnectorForfeitPenaltyPkScript verifies that durable connector
// checkpoint serialization preserves ForfeitPenaltyPkScript when present and
// remains backward-compatible when omitted.
func TestDurableConnectorForfeitPenaltyPkScript(t *testing.T) {
	t.Parallel()

	_, anchorKey := btcec.PrivKeyFromBytes([]byte{0x57})
	p2trScript, err := txscript.PayToTaprootScript(anchorKey)
	require.NoError(t, err)

	for _, penalty := range [][]byte{nil, p2trScript} {
		orig := &ConnectorLeafInfo{
			LeafIndex: 2,
			ConnectorOutpoint: wire.OutPoint{
				Hash: chainhash.HashH([]byte("c")), Index: 0,
			},
			ConnectorPkScript:      p2trScript,
			ConnectorAmount:        330,
			VTXOAmount:             1_000,
			RootOutputIndex:        1,
			NumLeaves:              4,
			Radix:                  2,
			ForfeitPenaltyPkScript: penalty,
		}

		raw, err := encodeDurableConnector(orig)
		require.NoError(t, err)
		decoded, err := decodeDurableConnector(raw)
		require.NoError(t, err)
		require.Equal(t, penalty, decoded.ForfeitPenaltyPkScript)
	}
}

// TestForfeitSignaturesCollectingValidatesPerInputPenaltyScript verifies that
// ForfeitSignaturesCollectingState validates a returned forfeit transaction
// against ConnectorLeafInfo.ForfeitPenaltyPkScript rather than the default
// round forfeit script.
func TestForfeitSignaturesCollectingValidatesPerInputPenaltyScript(
	t *testing.T) {

	t.Parallel()

	_, forfeitKey := btcec.PrivKeyFromBytes([]byte{0x61})
	_, anchorKey := btcec.PrivKeyFromBytes([]byte{0x62})
	assetPenaltyScript, err := txscript.PayToTaprootScript(anchorKey)
	require.NoError(t, err)
	defaultPenaltyScript, err := forfeitPenaltyScript(forfeitKey)
	require.NoError(t, err)
	require.NotEqual(t, defaultPenaltyScript, assetPenaltyScript)

	commitTx := wire.NewMsgTx(3)
	commitTx.AddTxOut(
		&wire.TxOut{
			Value:    1_000,
			PkScript: assetPenaltyScript,
		},
	)
	commitPkt, err := psbt.NewFromUnsignedTx(commitTx)
	require.NoError(t, err)

	vtxoOP := wire.OutPoint{Hash: chainhash.HashH([]byte("v")), Index: 0}
	connOP := wire.OutPoint{Hash: chainhash.HashH([]byte("c")), Index: 1}
	state := &ForfeitSignaturesCollectingState{
		RoundID: RoundID{
			1,
		},
		CommitmentTx: commitPkt,
		ForfeitKey:   forfeitKey,
		Intents: Intents{
			Forfeits: []types.ForfeitRequest{{
				VTXOOutpoint: &vtxoOP,
				Amount:       1_000,
				AssetRef:     "aabbcc",
				AssetAmount:  500,
			}},
		},
		ExpectedForfeits: map[wire.OutPoint]*ConnectorLeafInfo{
			vtxoOP: {
				ConnectorOutpoint:      connOP,
				ConnectorPkScript:      defaultPenaltyScript,
				ConnectorAmount:        330,
				VTXOAmount:             1_000,
				ForfeitPenaltyPkScript: assetPenaltyScript,
			},
		},
		CollectedForfeits: make(
			map[wire.OutPoint]*ForfeitSignatureResponse,
		),
	}

	// A forfeit paying the default round script must be rejected when a
	// per-input override was assigned.
	wrongTx, err := tx.BuildForfeitTx(
		&vtxoOP, 1_000, &connOP, 330, defaultPenaltyScript,
	)
	require.NoError(t, err)
	h := newTestHarness(t)
	tr, err := state.ProcessEvent(t.Context(), &ForfeitSignatureResponse{
		RoundID:      state.RoundID.String(),
		VTXOOutpoint: vtxoOP,
		ForfeitTx:    wrongTx,
	}, h.env)
	require.NoError(t, err)
	failed, ok := tr.NextState.(*ClientFailedState)
	require.True(t, ok, "expected ClientFailedState, got %T", tr.NextState)
	require.Contains(t, failed.Reason, "invalid forfeit tx")

	// A forfeit paying the assigned per-input asset penalty script passes
	// validation.
	h.setupMockRoundStoreForCheckpoint()
	validTx, err := tx.BuildForfeitTx(
		&vtxoOP, 1_000, &connOP, 330, assetPenaltyScript,
	)
	require.NoError(t, err)
	tr, err = state.ProcessEvent(t.Context(), &ForfeitSignatureResponse{
		RoundID:      state.RoundID.String(),
		VTXOOutpoint: vtxoOP,
		ForfeitTx:    validTx,
	}, h.env)
	require.NoError(t, err)
	_, ok = tr.NextState.(*InputSigSentState)
	require.True(t, ok, "expected InputSigSentState, got %T", tr.NextState)

	// A plain Bitcoin forfeit must reject an operator-supplied penalty
	// script override so the server cannot redirect BTC forfeits away from
	// the round forfeit key.
	btcState := *state
	btcState.Intents = Intents{
		Forfeits: []types.ForfeitRequest{{
			VTXOOutpoint: &vtxoOP,
			Amount:       1_000,
		}},
	}
	btcState.CollectedForfeits = make(
		map[wire.OutPoint]*ForfeitSignatureResponse,
	)
	tr, err = btcState.ProcessEvent(t.Context(), &ForfeitSignatureResponse{
		RoundID:      btcState.RoundID.String(),
		VTXOOutpoint: vtxoOP,
		ForfeitTx:    validTx,
	}, h.env)
	require.NoError(t, err)
	failed, ok = tr.NextState.(*ClientFailedState)
	require.True(t, ok, "expected ClientFailedState, got %T", tr.NextState)
	require.ErrorContains(
		t, failed.Error,
		"unexpected forfeit penalty script override for Bitcoin VTXO",
	)
}

// TestResolveForfeitPenaltyScript verifies that client-local ForfeitRequest
// asset metadata governs penalty-script overrides and AllowAssetTransition.
func TestResolveForfeitPenaltyScript(t *testing.T) {
	t.Parallel()

	_, defaultKey := btcec.PrivKeyFromBytes([]byte{0x71})
	defaultScript, err := txscript.PayToTaprootScript(defaultKey)
	require.NoError(t, err)
	_, assetKey := btcec.PrivKeyFromBytes([]byte{0x72})
	assetScript, err := txscript.PayToTaprootScript(assetKey)
	require.NoError(t, err)

	// Plain BTC forfeit without override uses default script, opt-in false.
	gotScript, allowAsset, err := resolveForfeitPenaltyScript(
		defaultScript, &ConnectorLeafInfo{}, types.ForfeitRequest{},
	)
	require.NoError(t, err)
	require.Equal(t, defaultScript, gotScript)
	require.False(t, allowAsset)

	// Plain BTC forfeit rejects operator-supplied penalty override.
	_, _, err = resolveForfeitPenaltyScript(
		defaultScript, &ConnectorLeafInfo{
			ForfeitPenaltyPkScript: assetScript,
		},
		types.ForfeitRequest{},
	)
	require.ErrorContains(t, err, "unexpected forfeit penalty script")

	// Asset forfeit without operator penalty override fails fast.
	assetReq := types.ForfeitRequest{
		AssetRef:    "aabbcc",
		AssetAmount: 500,
	}
	_, _, err = resolveForfeitPenaltyScript(
		defaultScript, &ConnectorLeafInfo{}, assetReq,
	)
	require.ErrorContains(
		t, err, "asset forfeit requires per-input penalty script",
	)

	// Asset forfeit with P2TR override selects override and sets opt-in.
	gotScript, allowAsset, err = resolveForfeitPenaltyScript(
		defaultScript, &ConnectorLeafInfo{
			ForfeitPenaltyPkScript: assetScript,
		},
		assetReq,
	)
	require.NoError(t, err)
	require.Equal(t, assetScript, gotScript)
	require.True(t, allowAsset)

	// Half-set asset fields fail closed.
	_, _, err = resolveForfeitPenaltyScript(
		defaultScript, &ConnectorLeafInfo{
			ForfeitPenaltyPkScript: assetScript,
		}, types.ForfeitRequest{
			AssetRef: "aabbcc",
		},
	)
	require.ErrorContains(t, err, "must both be set")
}

// TestValidateAssetForfeitConservation verifies that asset forfeits are only
// admitted when verified asset VTXO outputs cover all forfeited (and boarded)
// units, blocking leave-only and under-covered rounds.
func TestValidateAssetForfeitConservation(t *testing.T) {
	t.Parallel()

	// Covered refresh (case-insensitive AssetRef) passes.
	err := validateAssetForfeitConservation(Intents{
		Forfeits: []types.ForfeitRequest{{
			AssetRef:    "AABBCC",
			AssetAmount: 500,
		}},
		VTXOs: []types.VTXORequest{{
			AssetRef:    "aabbcc",
			AssetAmount: 500,
		}},
	})
	require.NoError(t, err)

	// Leave-only / BTC-only round forfeiting an asset fails closed.
	err = validateAssetForfeitConservation(Intents{
		Forfeits: []types.ForfeitRequest{{
			AssetRef:    "aabbcc",
			AssetAmount: 500,
		}},
	})
	require.ErrorContains(t, err, "asset forfeit conservation failed")

	// Under-covered mixed board+forfeit round fails closed.
	err = validateAssetForfeitConservation(Intents{
		Boarding: []BoardingIntent{{
			Request: types.BoardingRequest{
				AssetRef:    "aabbcc",
				AssetAmount: 300,
			},
		}},
		Forfeits: []types.ForfeitRequest{{
			AssetRef:    "aabbcc",
			AssetAmount: 500,
		}},
		VTXOs: []types.VTXORequest{{
			AssetRef:    "aabbcc",
			AssetAmount: 500,
		}},
	})
	require.ErrorContains(
		t, err, "required 800 exceeds verified output 500",
	)

	// Overflow on forfeited units fails closed.
	err = validateAssetForfeitConservation(Intents{
		Forfeits: []types.ForfeitRequest{
			{AssetRef: "aabbcc", AssetAmount: math.MaxUint64},
			{AssetRef: "aabbcc", AssetAmount: 1},
		},
	})
	require.ErrorContains(t, err, "overflow")
}

// TestBuildForfeitCollectionOutboxFailFast verifies that
// buildForfeitCollectionOutbox refuses an asset forfeit missing its operator
// penalty script and refuses a BTC forfeit carrying an unexpected override.
func TestBuildForfeitCollectionOutboxFailFast(t *testing.T) {
	t.Parallel()

	_, forfeitKey := btcec.PrivKeyFromBytes([]byte{0x73})
	_, anchorKey := btcec.PrivKeyFromBytes([]byte{0x74})
	assetPenaltyScript, err := txscript.PayToTaprootScript(anchorKey)
	require.NoError(t, err)

	vtxoOP := wire.OutPoint{Hash: chainhash.HashH([]byte("v")), Index: 0}
	connOP := wire.OutPoint{Hash: chainhash.HashH([]byte("c")), Index: 1}
	roundID := RoundID{2}

	intents := Intents{
		Forfeits: []types.ForfeitRequest{{
			VTXOOutpoint: &vtxoOP,
			Amount:       1_000,
			AssetRef:     "aabbcc",
			AssetAmount:  500,
		}},
		VTXOs: []types.VTXORequest{{
			AssetRef:    "aabbcc",
			AssetAmount: 500,
		}},
	}
	mappings := map[wire.OutPoint]*ConnectorLeafInfo{
		vtxoOP: {
			ConnectorOutpoint: connOP,
			ConnectorPkScript: assetPenaltyScript,
			ConnectorAmount:   330,
			VTXOAmount:        1_000,
		},
	}

	// Missing penalty script override fails fast before any message is
	// emitted.
	_, err = buildForfeitCollectionOutbox(
		forfeitKey, roundID, intents, mappings, time.Minute,
	)
	require.ErrorContains(
		t, err, "asset forfeit requires per-input penalty script",
	)

	// Providing the P2TR override produces StartTimeoutReq + opted-in
	// ForfeitRequestToVTXO.
	mappings[vtxoOP].ForfeitPenaltyPkScript = assetPenaltyScript
	outbox, err := buildForfeitCollectionOutbox(
		forfeitKey, roundID, intents, mappings, time.Minute,
	)
	require.NoError(t, err)
	require.Len(t, outbox, 2)
	reqMsg, ok := outbox[1].(*ForfeitRequestToVTXO)
	require.True(t, ok)
	require.True(t, reqMsg.AllowAssetTransition)
	require.Equal(t, assetPenaltyScript, reqMsg.ServerForfeitPkScript)
}

// TestDurableForfeitAssetFieldsRoundTrip verifies that durable ForfeitRequest
// serialization preserves optional AssetRef and AssetAmount, accepts pre-PR
// 4-record payloads, and rejects malformed half-set records.
func TestDurableForfeitAssetFieldsRoundTrip(t *testing.T) {
	t.Parallel()

	vtxoOP := wire.OutPoint{Hash: chainhash.HashH([]byte("df")), Index: 3}
	for _, tc := range []types.ForfeitRequest{
		{
			VTXOOutpoint: &vtxoOP,
			Amount:       2_000,
		},
		{
			VTXOOutpoint: &vtxoOP,
			Amount:       1_000,
			AssetRef:     "deadbeef",
			AssetAmount:  750,
		},
	} {
		raw, err := encodeDurableForfeit(tc)
		require.NoError(t, err)
		decoded, err := decodeDurableForfeit(raw)
		require.NoError(t, err)
		require.Equal(t, tc, decoded)
	}

	// Simulate a pre-PR checkpoint with only records 1, 3, 5, 7.
	point := durableOutpoint(vtxoOP)
	amount := uint64(2_000)
	var empty []byte
	legacyRaw, err := encodeDurableFields(
		tlv.MakePrimitiveRecord(1, &point),
		tlv.MakePrimitiveRecord(3, &amount),
		tlv.MakePrimitiveRecord(5, &empty),
		tlv.MakePrimitiveRecord(7, &empty),
	)
	require.NoError(t, err)
	legacyDecoded, err := decodeDurableForfeit(legacyRaw)
	require.NoError(t, err)
	require.Equal(t, vtxoOP, *legacyDecoded.VTXOOutpoint)
	require.Empty(t, legacyDecoded.AssetRef)
	require.Zero(t, legacyDecoded.AssetAmount)

	// Half-set asset fields fail closed on both encode and decode.
	_, err = encodeDurableForfeit(types.ForfeitRequest{
		VTXOOutpoint: &vtxoOP,
		AssetRef:     "deadbeef",
	})
	require.ErrorContains(t, err, "must both be set")

	refOnly := []byte("deadbeef")
	corruptRaw, err := encodeDurableFields(
		tlv.MakePrimitiveRecord(1, &point),
		tlv.MakePrimitiveRecord(3, &amount),
		tlv.MakePrimitiveRecord(5, &empty),
		tlv.MakePrimitiveRecord(7, &empty),
		tlv.MakePrimitiveRecord(9, &refOnly),
	)
	require.NoError(t, err)
	_, err = decodeDurableForfeit(corruptRaw)
	require.ErrorContains(t, err, "must both be set")
}

// TestDurableClientStateForfeitPenaltyRoundTrip verifies that full
// encodeClientState / decodeClientState checkpoint serialization preserves
// ForfeitPenaltyPkScript and ForfeitRequest asset metadata.
func TestDurableClientStateForfeitPenaltyRoundTrip(t *testing.T) {
	t.Parallel()

	_, forfeitKey := btcec.PrivKeyFromBytes([]byte{0x75})
	_, anchorKey := btcec.PrivKeyFromBytes([]byte{0x76})
	assetPenaltyScript, err := txscript.PayToTaprootScript(anchorKey)
	require.NoError(t, err)

	commitTx := wire.NewMsgTx(3)
	commitTx.AddTxOut(
		&wire.TxOut{
			Value:    1_000,
			PkScript: assetPenaltyScript,
		},
	)
	commitPkt, err := psbt.NewFromUnsignedTx(commitTx)
	require.NoError(t, err)

	vtxoOP := wire.OutPoint{Hash: chainhash.HashH([]byte("cs-v")), Index: 0}
	connOP := wire.OutPoint{Hash: chainhash.HashH([]byte("cs-c")), Index: 1}
	orig := &ForfeitSignaturesCollectingState{
		RoundID: RoundID{
			3,
		},
		CommitmentTx: commitPkt,
		ForfeitKey:   forfeitKey,
		Intents: Intents{
			Forfeits: []types.ForfeitRequest{{
				VTXOOutpoint: &vtxoOP,
				Amount:       1_000,
				AssetRef:     "cafebabe",
				AssetAmount:  420,
			}},
		},
		ExpectedForfeits: map[wire.OutPoint]*ConnectorLeafInfo{
			vtxoOP: {
				ConnectorOutpoint:      connOP,
				ConnectorPkScript:      assetPenaltyScript,
				ConnectorAmount:        330,
				VTXOAmount:             1_000,
				ForfeitPenaltyPkScript: assetPenaltyScript,
			},
		},
		CollectedForfeits: make(
			map[wire.OutPoint]*ForfeitSignatureResponse,
		),
	}

	raw, err := encodeClientState(orig)
	require.NoError(t, err)
	decodedState, _, err := decodeClientState(
		raw, &chaincfg.RegressionNetParams,
	)
	require.NoError(t, err)

	restored, ok := decodedState.(*ForfeitSignaturesCollectingState)
	require.True(t, ok)
	require.Equal(
		t, assetPenaltyScript,
		restored.ExpectedForfeits[vtxoOP].ForfeitPenaltyPkScript,
	)
	require.Len(t, restored.Intents.Forfeits, 1)
	require.Equal(t, "cafebabe", restored.Intents.Forfeits[0].AssetRef)
	require.EqualValues(t, 420, restored.Intents.Forfeits[0].AssetAmount)
}
