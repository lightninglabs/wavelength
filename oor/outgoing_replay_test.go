package oor

import (
	"testing"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

// TestOutgoingAssetReplayV5RoundTrip verifies v5 encoding/decoding of
// OutgoingAssetReplay including RecipientCarrierSat, custom inputs, and
// rejection of truncated payloads.
func TestOutgoingAssetReplayV5RoundTrip(t *testing.T) {
	t.Parallel()

	root := chainhash.Hash{0x11, 0x22, 0x33}
	in := OutgoingAssetReplay{
		OutputIndex:        0,
		SelectedInputCount: 2,
		AssetRef: "tapr1qqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqq" +
			"qqqqqqqqqqqqqq5z0q8h",
		AssetAmount:       5_000,
		AssetChangeAmount: 1_500,
		RecipientPolicy: []byte{
			0x51,
			0x20,
			0xaa,
			0xbb,
		},
		TaprootAssetRoot:    &root,
		RecipientCarrierSat: 1_000,
		CustomInputs: []OutgoingAssetReplayCustomInput{{
			Outpoint: wire.OutPoint{
				Hash: chainhash.Hash{
					0x44,
				},
				Index: 1,
			},
			SpendPathHash: chainhash.Hash{
				0x55,
			},
		}},
	}

	raw, err := NewOutgoingAssetReplayData(in)
	require.NoError(t, err)
	require.True(t, IsOutgoingAssetReplayData(raw))
	require.Equal(t, outgoingAssetReplayVersionV5, raw[0])

	got, err := DecodeOutgoingAssetReplayData(raw)
	require.NoError(t, err)
	require.Equal(t, in, got)

	// Truncating the trailing RecipientCarrierSat bytes must fail closed.
	_, err = DecodeOutgoingAssetReplayData(raw[:len(raw)-1])
	require.Error(t, err)

	// Trailing garbage bytes must also fail closed.
	_, err = DecodeOutgoingAssetReplayData(append(raw, 0x00))
	require.Error(t, err)
}
