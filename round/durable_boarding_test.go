package round

import (
	"bytes"
	"testing"
	"time"

	btcaddr "github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/btcsuite/btcwallet/waddrmgr"
	"github.com/lightninglabs/wavelength/lib/arkscript"
	"github.com/lightninglabs/wavelength/lib/types"
	"github.com/lightninglabs/wavelength/wallet"
	fn "github.com/lightningnetwork/lnd/fn/v2"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/stretchr/testify/require"
)

// durableBoardingFixture populates every wallet and request field, including
// the asset disclosure that must survive a checkpoint before a join retry.
func durableBoardingFixture(t testing.TB) BoardingIntent {
	t.Helper()
	_, owner := btcec.PrivKeyFromBytes(bytes.Repeat([]byte{3}, 32))
	_, operator := btcec.PrivKeyFromBytes(bytes.Repeat([]byte{4}, 32))
	address, err := btcaddr.NewAddressTaproot(
		schnorr.SerializePubKey(owner), &chaincfg.RegressionNetParams,
	)
	require.NoError(t, err)
	point := wire.OutPoint{Hash: chainhash.Hash{1}, Index: 2}
	requestPoint := wire.OutPoint{Hash: chainhash.Hash{3}, Index: 4}
	tx := wire.NewMsgTx(2)
	tx.AddTxIn(wire.NewTxIn(&point, []byte{}, nil))
	tx.AddTxOut(wire.NewTxOut(5000, []byte{0x51}))
	script := &waddrmgr.Tapscript{
		Type:           waddrmgr.TaprootFullKeyOnly,
		FullOutputKey:  owner,
		RevealedScript: []byte{},
		RootHash:       []byte{},
	}
	merkle, err := types.NewTxMerkleProof([]*wire.MsgTx{tx}, 0)
	require.NoError(t, err)
	internal, err := schnorr.ParsePubKey(schnorr.SerializePubKey(owner))
	require.NoError(t, err)
	proof := types.TxProof{
		MsgTx: *tx, InternalKey: *internal, MerkleRoot: bytes.Repeat(
			[]byte{1}, 32,
		),
		BlockHeader: wire.BlockHeader{
			Timestamp: time.Unix(1700000000, 0),
		},
		BlockHeight: 101, MerkleProof: *merkle, ClaimedOutPoint: point,
	}
	original := BoardingIntent{
		BoardingIntent: wallet.BoardingIntent{
			Address: wallet.BoardingAddress{
				Address:   address,
				Tapscript: script,
				KeyDesc: keychain.KeyDescriptor{
					KeyLocator: keychain.KeyLocator{
						Family: 7,
						Index:  19,
					},
					PubKey: owner,
				},
				OperatorKey: operator, ExitDelay: 144,
			},
			Outpoint: point,
			ChainInfo: wallet.BoardingChainInfo{
				ConfHeight: -1, ConfHash: chainhash.Hash{
					5,
				}, ConfTx: tx,
				OutPoint: requestPoint, Amount: -7,
				TxProof: fn.Some(proof),
			},
			Status: wallet.BoardingStatus(2),
		},
		AuthSpend: &arkscript.SpendPath{
			SpendInfo: &arkscript.SpendInfo{
				WitnessScript: []byte{
					0x51,
				},
				ControlBlock: bytes.Repeat([]byte{3}, 33),
			},
			RequiredSequence: 7, RequiredLockTime: 9,
			Conditions: [][]byte{
				{
					1,
				},
				{
					2,
					3,
				},
			},
		},
		Request: types.BoardingRequest{
			Outpoint: &requestPoint, PolicyTemplate: []byte{
				1,
				2,
			},
			ClientKey: operator, OperatorKey: owner, ExitDelay: 288,
			TxProof:  fn.Some(proof),
			AssetRef: "asset-ref", AssetAmount: 23,
			AssetDigest: bytes.Repeat([]byte{5}, 32),
			AssetProof: []byte{
				6,
				7,
			},
			AssetCommitmentLeafHash: bytes.Repeat([]byte{8}, 32),
			AssetWitness: [][]byte{
				{
					9,
				},
				{},
				{
					10,
					11,
				},
			},
			AssetLeaves: []types.BoardingAssetLeaf{
				{
					Proof: []byte{
						6,
						7,
					},
					Witness: [][]byte{
						{
							9,
						},
						{
							10,
							11,
						},
					},
				},
				{
					Proof: []byte{
						12,
						13,
					},
					Witness: [][]byte{
						{
							14,
						},
						{
							15,
							16,
						},
					},
				},
			},
		},
	}
	requireDurableFixtureFields(
		t, &original, &original.BoardingIntent, &original.Address,
		&original.ChainInfo, &original.Request,
	)

	return original
}

// TestDurableBoardingLocalMetadata keeps wallet ownership separate from the
// submitted request, including asset disclosure, chain and input points.
func TestDurableBoardingLocalMetadata(t *testing.T) {
	original := durableBoardingFixture(t)
	raw, err := encodeDurableBoarding(original)
	require.NoError(t, err)
	restored, err := decodeDurableBoarding(
		raw, &chaincfg.RegressionNetParams,
	)
	require.NoError(t, err)
	require.Equal(t, original, restored)
	again, err := encodeDurableBoarding(restored)
	require.NoError(t, err)
	require.Equal(t, raw, again)

	// Empty assembling fields must remain empty through persistence.
	raw, err = encodeDurableBoarding(BoardingIntent{})
	require.NoError(t, err)
	restored, err = decodeDurableBoarding(raw, nil)
	require.NoError(t, err)
	require.Equal(t, BoardingIntent{
		Request: types.BoardingRequest{
			PolicyTemplate: []byte{}, AssetDigest: []byte{},
			AssetProof: []byte{}, AssetCommitmentLeafHash: []byte{},
		},
	}, restored)
}

// TestDurableBoardingIndependentProofs retains both proof snapshots even when
// the request and wallet have observed different confirmation blocks.
func TestDurableBoardingIndependentProofs(t *testing.T) {
	_, key := btcec.PrivKeyFromBytes(bytes.Repeat([]byte{8}, 32))
	tx := wire.NewMsgTx(2)
	tx.AddTxIn(wire.NewTxIn(&wire.OutPoint{Index: 1}, nil, nil))
	tx.AddTxOut(wire.NewTxOut(9000, []byte{0x51}))
	merkle, err := types.NewTxMerkleProof([]*wire.MsgTx{tx}, 0)
	require.NoError(t, err)
	chainProof := types.TxProof{
		MsgTx: *tx, InternalKey: *key,
		BlockHeader: wire.BlockHeader{
			Timestamp: time.Unix(1700000000, 0),
		},
		BlockHeight: 100, MerkleProof: *merkle,
		ClaimedOutPoint: wire.OutPoint{
			Hash: tx.TxHash(),
		},
	}
	requestProof := chainProof
	requestProof.BlockHeight = 101
	requestProof.BlockHeader.Nonce = 17
	original := BoardingIntent{
		BoardingIntent: wallet.BoardingIntent{
			ChainInfo: wallet.BoardingChainInfo{
				TxProof: fn.Some(chainProof),
			},
		},
		Request: types.BoardingRequest{
			TxProof: fn.Some(requestProof),
		},
	}
	raw, err := encodeDurableBoarding(original)
	require.NoError(t, err)
	restored, err := decodeDurableBoarding(raw, nil)
	require.NoError(t, err)
	require.True(t, restored.ChainInfo.TxProof.IsSome())
	require.True(t, restored.Request.TxProof.IsSome())
	chain := restored.ChainInfo.TxProof.UnwrapOr(types.TxProof{})
	request := restored.Request.TxProof.UnwrapOr(types.TxProof{})
	require.Equal(t, chainProof.BlockHeight, chain.BlockHeight)
	require.Equal(t, requestProof.BlockHeight, request.BlockHeight)
	require.Equal(
		t, chainProof.BlockHeader.BlockHash(),
		chain.BlockHeader.BlockHash(),
	)
	require.Equal(
		t, requestProof.BlockHeader.BlockHash(),
		request.BlockHeader.BlockHash(),
	)
	again, err := encodeDurableBoarding(restored)
	require.NoError(t, err)
	require.Equal(t, raw, again)
}
