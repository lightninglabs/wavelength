package oor

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/btcsuite/btcd/chainhash/v2"
	oortx "github.com/lightninglabs/wavelength/lib/tx/oor"
	"github.com/lightningnetwork/lnd/tlv"
	"github.com/stretchr/testify/require"
)

// TestReleasedV7SnapshotRecords constructs the released wire layout without
// using the current snapshot writer. A preview decoder that swaps the meaning
// of 27 and 29 must never interpret a recipient list as proof of failure.
func TestReleasedV7SnapshotRecords(t *testing.T) {
	t.Parallel()

	version := uint64(7)
	session := sessionIDBytes(SessionID(chainhash.Hash{1}))
	phase := []byte(OutgoingPhaseFailed)
	cps, err := encodeLengthPrefixedBlobList(nil)
	require.NoError(t, err)
	inputs, err := encodeTransferInputSnapshots(nil)
	require.NoError(t, err)
	outputs, err := encodeRecipientPayloads([]recipientPayload{{
		PkScript: []byte{0x51}, ValueSat: 321,
	}})
	require.NoError(t, err)
	container := &oortx.TaprootAssetTransfer{
		Version: oortx.TaprootAssetTransferVersion,
		CheckpointPackages: [][]byte{
			[]byte("sealed checkpoint"),
		},
		ArkPackage: []byte("sealed ark"),
	}
	asset, err := container.MarshalBinary()
	require.NoError(t, err)

	for _, failure := range []uint8{0, 1} {
		for _, hasAsset := range []bool{false, true} {
			name := fmt.Sprintf("failure=%d/asset=%t", failure,
				hasAsset)
			t.Run(name, func(t *testing.T) {
				records := []tlv.Record{
					tlv.MakePrimitiveRecord(1, &version),
					tlv.MakePrimitiveRecord(3, &session),
					tlv.MakePrimitiveRecord(5, &phase),
					tlv.MakePrimitiveRecord(9, &cps),
					tlv.MakePrimitiveRecord(11, &inputs),
					tlv.MakePrimitiveRecord(27, &failure),
					tlv.MakePrimitiveRecord(29, &outputs),
				}
				if hasAsset {
					records = append(
						records,
						tlv.MakePrimitiveRecord(
							31, &asset,
						),
					)
				}
				stream, err := tlv.NewStream(records...)
				require.NoError(t, err)
				var raw bytes.Buffer
				require.NoError(t, stream.Encode(&raw))
				snap, err := decodeOutgoingSnapshot(raw.Bytes())
				require.NoError(t, err)
				require.Equal(
					t, failure == 1, snap.FailedPrePONR,
				)
				require.Len(t, snap.RecipientOutputs, 1)
				require.EqualValues(
					t, 321, snap.RecipientOutputs[0].Value,
				)
				require.Equal(
					t, []byte{0x51},
					snap.RecipientOutputs[0].PkScript,
				)
				if hasAsset {
					require.Equal(
						t, asset,
						snap.TaprootAssetTransfer,
					)
				} else {
					require.Nil(
						t, snap.TaprootAssetTransfer,
					)
				}
			})
		}
	}
}
