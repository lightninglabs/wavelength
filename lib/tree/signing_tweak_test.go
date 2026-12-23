package tree

import (
	"bytes"
	"sort"
	"testing"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/schnorr/musig2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightningnetwork/lnd/input"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/stretchr/testify/require"
)

// recordingMuSig2Signer records each session's taproot tweak.
type recordingMuSig2Signer struct {
	*mockMuSig2Signer

	tweaks [][]byte
}

// MuSig2CreateSession records the taproot tweak before creating a session.
func (r *recordingMuSig2Signer) MuSig2CreateSession(version input.MuSig2Version,
	keyLoc keychain.KeyLocator, signers []*btcec.PublicKey,
	tweaks *input.MuSig2Tweaks, otherNonces [][musig2.PubNonceSize]byte,
	localNonces *musig2.Nonces) (*input.MuSig2SessionInfo, error) {

	r.tweaks = append(
		r.tweaks,
		append(
			[]byte(nil), tweaks.TaprootTweak...,
		),
	)

	return r.mockMuSig2Signer.MuSig2CreateSession(
		version, keyLoc, signers, tweaks, otherNonces, localNonces,
	)
}

// containsTweak reports whether the recorded tweaks include the given one.
func containsTweak(recorded [][]byte, want []byte) bool {
	for _, tweak := range recorded {
		if bytes.Equal(tweak, want) {
			return true
		}
	}

	return false
}

// newTweakTestPath builds a two-node path cosigned by pubKey.
func newTweakTestPath(t *testing.T, pubKey *btcec.PublicKey) (*Node,
	wire.OutPoint, wire.OutPoint) {

	t.Helper()

	leaf := createSimpleLeaf(
		"tweak-leaf", 1_000, []*btcec.PublicKey{pubKey},
	)
	root := createSimpleLeaf(
		"tweak-root", 1_000, []*btcec.PublicKey{pubKey},
	)
	root.Children = map[uint32]*Node{0: leaf}

	rootTXID, err := root.TXID()
	require.NoError(t, err)
	leaf.Input = wire.OutPoint{Hash: rootTXID, Index: 0}

	return root, root.Input, leaf.Input
}

// TestSignerSessionAssetTweaks tests that an asset tree signs each node under
// the tweak derived from the sweep root and the node's input asset root.
func TestSignerSessionAssetTweaks(t *testing.T) {
	t.Parallel()

	privKey, pubKey := createTestKey(t)
	sweepRoot := bytes.Repeat([]byte{0x01}, 32)
	rootAssetRoot := bytes.Repeat([]byte{0xAA}, 32)
	leafAssetRoot := bytes.Repeat([]byte{0xBB}, 32)

	// newSession signs a two-node asset path whose context records the
	// given input asset roots.
	newSession := func(t *testing.T, withLeafRoot bool) (
		*recordingMuSig2Signer, error) {

		root, rootOutpoint, leafOutpoint := newTweakTestPath(t, pubKey)
		assetCtx := NewAssetTreeContext()
		assetCtx.SetInputAssetRoot(rootOutpoint, rootAssetRoot)
		if withLeafRoot {
			assetCtx.SetInputAssetRoot(leafOutpoint, leafAssetRoot)
		}
		assetTree := &Tree{
			Root: root,
			BatchOutput: &wire.TxOut{
				Value: 5_000,
			},
			SweepTapscriptRoot: sweepRoot,
			AssetContext:       assetCtx,
		}

		signer := &recordingMuSig2Signer{
			mockMuSig2Signer: newMockMuSig2Signer(privKey),
		}
		_, err := assetTree.NewTreeSignerSession(
			signer, &keychain.KeyDescriptor{
				PubKey: pubKey,
			},
		)

		return signer, err
	}

	t.Run("derived tweak covers every node", func(t *testing.T) {
		t.Parallel()

		signer, err := newSession(t, true)
		require.NoError(t, err)

		rootTweak, err := AssetSigningTweak(sweepRoot, rootAssetRoot)
		require.NoError(t, err)
		leafTweak, err := AssetSigningTweak(sweepRoot, leafAssetRoot)
		require.NoError(t, err)

		require.Len(t, signer.tweaks, 2)
		require.True(t, containsTweak(signer.tweaks, rootTweak))
		require.True(t, containsTweak(signer.tweaks, leafTweak))
		require.False(t, containsTweak(signer.tweaks, sweepRoot))
	})

	t.Run("missing input asset root rejected", func(t *testing.T) {
		t.Parallel()

		_, err := newSession(t, false)
		require.ErrorContains(t, err, "asset root must be 32 bytes")
	})
}

// TestComputeInternalKey tests untweaked MuSig2 key aggregation.
func TestComputeInternalKey(t *testing.T) {
	t.Parallel()

	_, err := ComputeInternalKey(nil)
	require.ErrorContains(t, err, "no cosigners")

	_, single := createTestKey(t)
	got, err := ComputeInternalKey([]*btcec.PublicKey{single})
	require.NoError(t, err)
	require.True(t, single.IsEqual(got))

	cosigners := make([]*btcec.PublicKey, 3)
	for i := range cosigners {
		_, cosigners[i] = createTestKey(t)
	}
	tweak := bytes.Repeat([]byte{0x42}, 32)

	internal, err := ComputeInternalKey(cosigners)
	require.NoError(t, err)
	final, err := ComputeFinalKey(cosigners, tweak)
	require.NoError(t, err)

	derived := txscript.ComputeTaprootOutputKey(internal, tweak)
	require.Equal(
		t, final.SerializeCompressed()[1:],
		derived.SerializeCompressed()[1:],
	)
}

// TestNodeSignerSessionDoesNotReorderCosigners tests cosigner slice ownership.
func TestNodeSignerSessionDoesNotReorderCosigners(t *testing.T) {
	t.Parallel()

	privKey, pubKey := createTestKey(t)
	_, secondKey := createTestKey(t)
	_, thirdKey := createTestKey(t)
	cosigners := []*btcec.PublicKey{pubKey, secondKey, thirdKey}
	sort.Slice(cosigners, func(i, j int) bool {
		return bytes.Compare(
			cosigners[i].SerializeCompressed(),
			cosigners[j].SerializeCompressed(),
		) > 0
	})
	original := append([]*btcec.PublicKey(nil), cosigners...)

	node := &Node{CoSigners: cosigners}
	_, err := node.NewSignerSession(
		&keychain.KeyDescriptor{
			PubKey: pubKey,
		},
		newMockMuSig2Signer(privKey),
		nil,
	)
	require.NoError(t, err)
	require.Equal(t, original, node.CoSigners)
}
