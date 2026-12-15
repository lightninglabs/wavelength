package tapassets

import (
	"context"
	"crypto/sha256"
	"testing"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	tapsdk "github.com/lightninglabs/tap-sdk"
	"github.com/lightninglabs/wavelength/lib/arkscript"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/stretchr/testify/require"
)

type fakeDirectAddrClient struct {
	req  *tapsdk.NewAddressRequest
	resp *tapsdk.Address
	err  error
}

func (f *fakeDirectAddrClient) NewAddr(_ context.Context,
	req *tapsdk.NewAddressRequest) (*tapsdk.Address, error) {

	f.req = req
	if f.err != nil {
		return nil, f.err
	}

	return f.resp, nil
}

// TestBuildDirectBoardingTapscriptSiblingMatchesArkscript verifies that the
// serialized TapscriptPreimage sibling produced for a V2 direct boarding
// address reproduces the exact TapBranch root and P2TR output script computed
// by arkscript.ComposedBoardingScript.
func TestBuildDirectBoardingTapscriptSiblingMatchesArkscript(t *testing.T) {
	t.Parallel()

	ownerPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	const exitDelay = uint32(144)
	policyTemplate, sibling, err := BuildDirectBoardingTapscriptSibling(
		ownerPriv.PubKey(), operatorPriv.PubKey(), exitDelay,
	)
	require.NoError(t, err)
	// Standard 2-leaf policy serializes as a TapBranch preimage:
	// type byte (0x01) || leftHash (32B) || rightHash (32B) = 65 bytes.
	require.Len(t, sibling, 1+2*chainhash.HashSize)
	require.Equal(t, tapBranchPreimageType, sibling[0])

	var leftHash, rightHash chainhash.Hash
	copy(leftHash[:], sibling[1:1+chainhash.HashSize])
	copy(rightHash[:], sibling[1+chainhash.HashSize:])
	branch := txscript.NewTapBranch(
		txscript.TapLeaf{}, txscript.TapLeaf{},
	)
	_ = branch

	// Compose the sibling TapBranch hash with a synthetic Taproot Asset
	// commitment root and compare against arkscript.ComposedBoardingScript.
	var siblingRoot chainhash.Hash
	if string(leftHash[:]) < string(rightHash[:]) {
		siblingRoot = *chainhash.TaggedHash(
			chainhash.TagTapBranch, leftHash[:], rightHash[:],
		)
	} else {
		siblingRoot = *chainhash.TaggedHash(
			chainhash.TagTapBranch, rightHash[:], leftHash[:],
		)
	}

	assetRoot := sha256.Sum256([]byte("synthetic-taproot-asset-root"))
	var combinedRoot chainhash.Hash
	if string(assetRoot[:]) < string(siblingRoot[:]) {
		combinedRoot = *chainhash.TaggedHash(
			chainhash.TagTapBranch, assetRoot[:], siblingRoot[:],
		)
	} else {
		combinedRoot = *chainhash.TaggedHash(
			chainhash.TagTapBranch, siblingRoot[:], assetRoot[:],
		)
	}
	outputKey := txscript.ComputeTaprootOutputKey(
		&arkscript.ARKNUMSKey, combinedRoot[:],
	)
	expectedScript, err := txscript.PayToTaprootScript(outputKey)
	require.NoError(t, err)

	arkScript, arkInternalKey, arkCombinedRoot, err :=
		arkscript.ComposedBoardingScript(policyTemplate, assetRoot)
	require.NoError(t, err)
	require.True(t, arkInternalKey.IsEqual(&arkscript.ARKNUMSKey))
	require.Equal(t, [32]byte(combinedRoot), arkCombinedRoot)
	require.Equal(t, expectedScript, arkScript)
}

// TestNewDirectBoardingAddressPassesNUMSAndSibling verifies that
// NewDirectBoardingAddress creates a V2 amount-zero address with ARKNUMSKey
// as InternalKey and the encoded Ark boarding TapscriptSibling.
func TestNewDirectBoardingAddressPassesNUMSAndSibling(t *testing.T) {
	t.Parallel()

	ownerPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	groupPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	groupPub, err := tapsdk.ParsePubKey(
		groupPriv.PubKey().SerializeCompressed(),
	)
	require.NoError(t, err)
	assetRef := tapsdk.AssetRefFromGroupKey(groupPub)

	const courierAddr = "authmailbox+universerpc://courier:10029"
	client := &fakeDirectAddrClient{
		resp: &tapsdk.Address{
			Encoded:          "taprt1qdirectboardingaddr",
			AssetRef:         assetRef,
			ProofCourierAddr: courierAddr,
		},
	}

	res, err := NewDirectBoardingAddress(
		t.Context(), client, &DirectBoardingAddressRequest{
			AssetRef: assetRef.String(),
			OwnerKey: keychain.KeyDescriptor{
				KeyLocator: keychain.KeyLocator{
					Family: 100,
					Index:  7,
				},
				PubKey: ownerPriv.PubKey(),
			},
			OperatorKey:      operatorPriv.PubKey(),
			ExitDelay:        144,
			ProofCourierAddr: courierAddr,
		},
	)
	require.NoError(t, err)
	require.Equal(t, "taprt1qdirectboardingaddr", res.Address)
	require.Equal(t, assetRef.String(), res.AssetRef)
	require.NotNil(t, client.req)
	require.NotNil(t, client.req.AddressVersion)
	require.Equal(t, tapsdk.AddressVersionV2, *client.req.AddressVersion)
	require.Zero(t, client.req.Amount)
	require.NotNil(t, client.req.InternalKey)
	require.Equal(
		t, arkscript.ARKNUMSKey.SerializeCompressed(),
		client.req.InternalKey.RawKeyBytes[:],
	)
	require.Equal(t, res.TapscriptSibling, client.req.TapscriptSibling)

	op := wire.OutPoint{
		Hash:  chainhash.HashH([]byte("direct-deposit")),
		Index: 1,
	}
	digest1 := DirectBoardingAddressDigest(op)
	digest2 := DirectBoardingAddressDigest(op)
	require.NotEqual(t, [32]byte{}, digest1)
	require.Equal(t, digest1, digest2)
}

// TestIsSingleInputSigHashNoneWitness checks classification of 65-byte
// SIGHASH_NONE Schnorr witnesses vs OP_TRUE tapscript witnesses.
func TestIsSingleInputSigHashNoneWitness(t *testing.T) {
	t.Parallel()

	sigNone := make([]byte, 65)
	sigNone[64] = byte(txscript.SigHashNone)
	require.True(t, IsSingleInputSigHashNoneWitness([][]byte{sigNone}))

	sigAll := make([]byte, 65)
	sigAll[64] = byte(txscript.SigHashAll)
	require.False(t, IsSingleInputSigHashNoneWitness([][]byte{sigAll}))

	sigDefault := make([]byte, 64)
	require.False(t, IsSingleInputSigHashNoneWitness([][]byte{sigDefault}))

	opTrue := [][]byte{{0x51}, make([]byte, 33)}
	require.False(t, IsSingleInputSigHashNoneWitness(opTrue))
}
