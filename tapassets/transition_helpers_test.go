package tapassets

import (
	"crypto/sha256"
	"testing"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/lightninglabs/wavelength/lib/arkscript"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/stretchr/testify/require"
)

// TestAnchorPlanPolicyLayout verifies that anchorPlan matches the Ark policy
// root for every leaf count: using TapLeaves when tap-sdk's pair-then-merge
// layout matches arkscript's split-at-n/2 layout, and falling back to a
// serialized TapBranch sibling otherwise.
func TestAnchorPlanPolicyLayout(t *testing.T) {
	t.Parallel()

	leaves := func(scripts ...byte) []txscript.TapLeaf {
		result := make([]txscript.TapLeaf, len(scripts))
		for idx, script := range scripts {
			result[idx] = txscript.NewBaseTapLeaf([]byte{script})
		}

		return result
	}

	tests := []struct {
		name           string
		leaves         []txscript.TapLeaf
		wantSerialized bool
	}{
		{
			name:   "one leaf",
			leaves: leaves(1),
		},
		{
			name:   "two leaves",
			leaves: leaves(2, 1),
		},
		{
			name:           "three leaves",
			leaves:         leaves(1, 2, 3),
			wantSerialized: true,
		},
		{
			name:   "four leaves",
			leaves: leaves(1, 2, 3, 4),
		},
		{
			name:           "four leaves out of order",
			leaves:         leaves(1, 3, 2, 4),
			wantSerialized: true,
		},
		{
			name:           "six leaves",
			leaves:         leaves(1, 2, 3, 4, 5, 6),
			wantSerialized: true,
		},
		{
			name:   "eight leaves",
			leaves: leaves(1, 2, 3, 4, 5, 6, 7, 8),
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			plan, err := anchorPlan(
				&arkscript.ARKNUMSKey, test.leaves,
			)
			require.NoError(t, err)
			require.NoError(t, plan.Tapscript.Validate())

			policyLeaves := make(
				[]arkscript.PolicyLeaf, len(test.leaves),
			)
			for idx := range test.leaves {
				policyLeaves[idx].Leaf = test.leaves[idx]
			}
			policy, err := arkscript.BuildTree(
				policyLeaves, &arkscript.ARKNUMSKey,
			)
			require.NoError(t, err)

			if test.wantSerialized {
				require.Empty(t, plan.Tapscript.TapLeaves)
				raw := plan.Tapscript.SerializedSibling
				require.Len(t, raw, 1+2*chainhash.HashSize)
				require.Equal(t, tapBranchPreimageType, raw[0])

				var left, right chainhash.Hash
				copy(left[:], raw[1:1+chainhash.HashSize])
				copy(right[:], raw[1+chainhash.HashSize:])
				root := arkscript.TapBranchHash(left, right)
				require.Equal(t, policy.RootHash, root[:])

				return
			}

			require.Empty(t, plan.Tapscript.SerializedSibling)
			planLeaves := make(
				[]txscript.TapLeaf,
				len(plan.Tapscript.TapLeaves),
			)
			for idx, leaf := range plan.Tapscript.TapLeaves {
				planLeaves[idx] = txscript.NewBaseTapLeaf(
					leaf.Script,
				)
			}
			root := txscript.AssembleTaprootScriptTree(
				planLeaves...,
			).RootNode.TapHash()
			require.Equal(t, policy.RootHash, root[:])
		})
	}
}

// TestAnchorPlanComposedVHTLC checks that a real 6-leaf vHTLC produces a
// serialized branch sibling whose composed output key matches
// VHTLCPolicy.ComposeWithSiblingRoot.
func TestAnchorPlanComposedVHTLC(t *testing.T) {
	t.Parallel()

	_, sender := btcec.PrivKeyFromBytes([]byte{0x11})
	_, receiver := btcec.PrivKeyFromBytes([]byte{0x22})
	_, server := btcec.PrivKeyFromBytes([]byte{0x33})

	var preimage lntypes.Preimage
	copy(preimage[:], []byte("0123456789abcdef0123456789abcdef"))

	vhtlc, err := arkscript.NewVHTLCPolicy(arkscript.VHTLCOpts{
		Sender:   sender,
		Receiver: receiver,
		Server:   server,
		PreimageHash: lntypes.Hash(
			sha256.Sum256(preimage[:]),
		),
		RefundLocktime:                       500_000,
		UnilateralClaimDelay:                 6,
		UnilateralRefundDelay:                12,
		UnilateralRefundWithoutReceiverDelay: 18,
	})
	require.NoError(t, err)

	tapLeaves := make([]txscript.TapLeaf, len(vhtlc.Leaves))
	for i, l := range vhtlc.Leaves {
		tapLeaves[i] = l.Leaf
	}

	plan, err := anchorPlan(&arkscript.ARKNUMSKey, tapLeaves)
	require.NoError(t, err)
	require.NoError(t, plan.Tapscript.Validate())
	require.Empty(t, plan.Tapscript.TapLeaves)

	raw := plan.Tapscript.SerializedSibling
	require.Len(t, raw, 1+2*chainhash.HashSize)
	require.Equal(t, tapBranchPreimageType, raw[0])

	var left, right chainhash.Hash
	copy(left[:], raw[1:1+chainhash.HashSize])
	copy(right[:], raw[1+chainhash.HashSize:])
	siblingRoot := arkscript.TapBranchHash(left, right)

	assetRoot := chainhash.HashH([]byte("taproot-asset-commitment"))
	combinedRoot := arkscript.TapBranchHash(siblingRoot, assetRoot)
	anchorKey := txscript.ComputeTaprootOutputKey(
		&arkscript.ARKNUMSKey, combinedRoot[:],
	)
	anchorScript, err := txscript.PayToTaprootScript(anchorKey)
	require.NoError(t, err)

	composed, err := vhtlc.ComposeWithSiblingRoot(assetRoot)
	require.NoError(t, err)
	composedScript, err := composed.PkScript()
	require.NoError(t, err)
	require.Equal(t, composedScript, anchorScript)

	claimPath, err := composed.ClaimPath(preimage)
	require.NoError(t, err)
	require.NoError(t, claimPath.VerifyBindsToPkScript(anchorScript))
}
