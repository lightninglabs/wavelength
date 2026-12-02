package round

import (
	"bytes"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightninglabs/wavelength/lib/arkscript"
	"github.com/lightninglabs/wavelength/lib/batchschedule"
	"github.com/lightninglabs/wavelength/lib/types"
	"github.com/lightninglabs/wavelength/rpc/roundpb"
	fn "github.com/lightningnetwork/lnd/fn/v2"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

// TestAssetBoardingProtoRoundTrip preserves the disclosure when captured
// mailbox requests are decoded, without sharing mutable bytes with the wire.
func TestAssetBoardingProtoRoundTrip(t *testing.T) {
	t.Parallel()

	_, owner := btcec.PrivKeyFromBytes([]byte{1})
	_, operator := btcec.PrivKeyFromBytes([]byte{2})
	policy, err := arkscript.EncodeStandardVTXOTemplate(
		owner, operator, 144,
	)
	require.NoError(t, err)

	request := &JoinRoundRequest{
		BatchSlot: fn.Some(batchschedule.Selection{
			ScheduleID: batchschedule.ID{1},
			Cutoff:     time.Unix(1_800_000_000, 0).UTC(),
		}),
		BoardingRequests: []types.BoardingRequest{{
			Outpoint: &wire.OutPoint{
				Index: 1,
			},
			PolicyTemplate: policy,
			AssetRef: "assetid:" +
				"01010101010101010101010101010101" +
				"01010101010101010101010101010101",
			AssetAmount: 42,
			AssetDigest: bytes.Repeat([]byte{2}, 32),
			AssetProof:  []byte("confirmed proof"),
			AssetCommitmentLeafHash: bytes.Repeat(
				[]byte{3}, 32,
			),
			AssetWitness: [][]byte{
				{
					0x51,
				},
				{
					0xc0,
					4,
				},
			},
		}},
	}
	encoded := request.ToProto().UnwrapOrFail(t)
	pbJoin, ok := encoded.(*roundpb.JoinRoundRequest)
	require.True(t, ok)
	require.Empty(
		t, pbJoin.BoardingRequests[0].AssetLeaves, "single-leaf "+
			"boarding must not duplicate proof into asset_leaves",
	)
	snapshot := proto.Clone(encoded)
	var decoded JoinRoundRequest
	require.NoError(t, decoded.FromProto(encoded))
	roundTrip := decoded.ToProto().UnwrapOrFail(t)
	require.True(t, proto.Equal(encoded, roundTrip))

	disclosure := &decoded.BoardingRequests[0]
	disclosure.AssetDigest[0]++
	disclosure.AssetProof[0]++
	disclosure.AssetCommitmentLeafHash[0]++
	disclosure.AssetWitness[0][0]++
	disclosure.AssetWitness[1] = []byte{5}
	require.True(t, proto.Equal(snapshot, encoded))
}

// TestAssetBoardingMultiLeafProtoRoundTrip preserves multiple issuance leaves
// across proto serialization without sharing mutable slices with the wire.
func TestAssetBoardingMultiLeafProtoRoundTrip(t *testing.T) {
	t.Parallel()

	_, owner := btcec.PrivKeyFromBytes([]byte{1})
	_, operator := btcec.PrivKeyFromBytes([]byte{2})
	policy, err := arkscript.EncodeStandardVTXOTemplate(
		owner, operator, 144,
	)
	require.NoError(t, err)

	request := &JoinRoundRequest{
		BatchSlot: fn.Some(batchschedule.Selection{
			ScheduleID: batchschedule.ID{1},
			Cutoff:     time.Unix(1_800_000_000, 0).UTC(),
		}),
		BoardingRequests: []types.BoardingRequest{{
			Outpoint: &wire.OutPoint{
				Index: 2,
			},
			PolicyTemplate: policy,
			AssetRef: "group:" +
				"02020202020202020202020202020202" +
				"0202020202020202020202020202020202",
			AssetAmount: 4_000,
			AssetDigest: bytes.Repeat([]byte{2}, 32),
			AssetCommitmentLeafHash: bytes.Repeat(
				[]byte{3}, 32,
			),
			AssetLeaves: []types.BoardingAssetLeaf{
				{
					Proof: []byte("proof-issuance-1"),
					Witness: [][]byte{
						{
							0x51,
						},
						{
							0xc0,
							0x01,
						},
					},
				},
				{
					Proof: []byte("proof-issuance-2"),
					Witness: [][]byte{
						{
							0x51,
						},
						{
							0xc0,
							0x02,
						},
					},
				},
			},
		}},
	}

	encoded := request.ToProto().UnwrapOrFail(t)
	pbReq, ok := encoded.(*roundpb.JoinRoundRequest)
	require.True(t, ok)
	pbBoard := pbReq.BoardingRequests[0]
	require.Len(t, pbBoard.AssetLeaves, 2)
	require.Empty(t, pbBoard.AssetProof)
	require.Empty(t, pbBoard.AssetWitness)

	snapshot := proto.Clone(encoded)
	var decoded JoinRoundRequest
	require.NoError(t, decoded.FromProto(encoded))

	got := &decoded.BoardingRequests[0]
	require.Len(t, got.AssetLeaves, 2)
	require.Equal(
		t, request.BoardingRequests[0].AssetLeaves, got.AssetLeaves,
	)
	require.Empty(t, got.AssetProof)
	require.Empty(t, got.AssetWitness)

	roundTrip := decoded.ToProto().UnwrapOrFail(t)
	require.True(t, proto.Equal(encoded, roundTrip))

	got.AssetLeaves[0].Proof[0]++
	got.AssetLeaves[0].Witness[0][0]++
	require.True(t, proto.Equal(snapshot, encoded))

	// A proto with an empty leaf entry is rejected.
	var bad JoinRoundRequest
	assetRef := request.BoardingRequests[0].AssetRef
	err = bad.FromProto(&roundpb.JoinRoundRequest{
		BoardingRequests: []*roundpb.BoardingRequest{{
			PolicyTemplate:          policy,
			AssetRef:                assetRef,
			AssetAmount:             4_000,
			AssetDigest:             bytes.Repeat([]byte{2}, 32),
			AssetCommitmentLeafHash: bytes.Repeat([]byte{3}, 32),
			AssetLeaves: []*roundpb.BoardingAssetLeaf{{
				Proof: []byte("missing-witness"),
			}},
		}},
	})
	require.Error(t, err)
}

// TestAssetBoardingProtoRejectsMalformedClaim checks both transport boundaries
// before a caller can use a truncated commitment as a fixed-length hash.
func TestAssetBoardingProtoRejectsMalformedClaim(t *testing.T) {
	t.Parallel()
	_, owner := btcec.PrivKeyFromBytes([]byte{1})
	_, operator := btcec.PrivKeyFromBytes([]byte{2})
	policy, err := arkscript.EncodeStandardVTXOTemplate(
		owner, operator, 144,
	)
	require.NoError(t, err)
	for _, assetRef := range []string{"", "asset-a"} {
		request := &JoinRoundRequest{
			BoardingRequests: []types.BoardingRequest{{
				PolicyTemplate:          policy,
				AssetRef:                assetRef,
				AssetAmount:             1,
				AssetDigest:             make([]byte, 32),
				AssetCommitmentLeafHash: make([]byte, 31),
			}},
		}
		require.True(t, request.ToProto().IsErr())
		var decoded JoinRoundRequest
		err := decoded.FromProto(&roundpb.JoinRoundRequest{
			BoardingRequests: []*roundpb.BoardingRequest{{
				PolicyTemplate:          policy,
				AssetRef:                assetRef,
				AssetAmount:             1,
				AssetDigest:             make([]byte, 32),
				AssetCommitmentLeafHash: make([]byte, 31),
			}},
		})
		require.Error(t, err)
	}
}
