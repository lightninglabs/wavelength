package arkscript

import (
	"crypto/sha256"
	"testing"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/stretchr/testify/require"
)

// TestCompiledPolicyRootBranchHashes checks that RootBranchHashes exposes the
// exact direct children of the policy's root tap branch for multi-leaf trees
// and reports ok=false for single-leaf trees.
func TestCompiledPolicyRootBranchHashes(t *testing.T) {
	t.Parallel()

	for _, count := range []int{1, 2, 3, 4, 6, 8} {
		leaves := make([]PolicyLeaf, count)
		for i := range count {
			leaves[i] = PolicyLeaf{
				Leaf: txscript.NewBaseTapLeaf(
					[]byte{byte(count - i)},
				),
			}
		}

		policy, err := BuildTree(leaves, &ARKNUMSKey)
		require.NoError(t, err)

		left, right, ok := policy.RootBranchHashes()
		if count == 1 {
			require.False(t, ok)
			continue
		}

		require.True(t, ok)
		branch := TapBranchHash(left, right)
		require.Equal(t, policy.RootHash, branch[:])
	}

	// A hand-constructed or mutated CompiledPolicy whose RootHash does not
	// match its cached branch children must report ok=false.
	leaves := []PolicyLeaf{
		{
			Leaf: txscript.NewBaseTapLeaf([]byte{0x01}),
		},
		{
			Leaf: txscript.NewBaseTapLeaf([]byte{0x02}),
		},
	}
	policy, err := BuildTree(leaves, &ARKNUMSKey)
	require.NoError(t, err)
	policy.RootHash = make([]byte, chainhash.HashSize)
	_, _, ok := policy.RootBranchHashes()
	require.False(t, ok)

	handBuilt := &CompiledPolicy{
		RootHash: make([]byte, chainhash.HashSize),
	}
	_, _, ok = handBuilt.RootBranchHashes()
	require.False(t, ok)
}

// TestComposedVHTLCPolicy verifies that a 6-leaf vHTLC composed with an
// external sibling root produces spend paths whose control blocks bind to the
// composed output script and not to the uncomposed vHTLC script.
func TestComposedVHTLCPolicy(t *testing.T) {
	t.Parallel()

	_, sender := btcec.PrivKeyFromBytes([]byte{0x11})
	_, receiver := btcec.PrivKeyFromBytes([]byte{0x22})
	_, server := btcec.PrivKeyFromBytes([]byte{0x33})

	var preimage lntypes.Preimage
	copy(preimage[:], []byte("0123456789abcdef0123456789abcdef"))
	preimageHash := lntypes.Hash(sha256.Sum256(preimage[:]))

	var wrongPreimage lntypes.Preimage
	copy(wrongPreimage[:], []byte("fedcba9876543210fedcba9876543210"))

	opts := VHTLCOpts{
		Sender:                               sender,
		Receiver:                             receiver,
		Server:                               server,
		PreimageHash:                         preimageHash,
		RefundLocktime:                       500_000,
		UnilateralClaimDelay:                 6,
		UnilateralRefundDelay:                12,
		UnilateralRefundWithoutReceiverDelay: 18,
	}

	vhtlc, err := NewVHTLCPolicy(opts)
	require.NoError(t, err)

	plainScript, err := vhtlc.PkScript()
	require.NoError(t, err)

	externalRoot := chainhash.HashH([]byte("taproot-asset-commitment"))
	otherRoot := chainhash.HashH([]byte("other-asset-commitment"))

	composed, err := vhtlc.ComposeWithSiblingRoot(externalRoot)
	require.NoError(t, err)

	composedScript, err := composed.PkScript()
	require.NoError(t, err)
	require.NotEqual(t, plainScript, composedScript)

	require.True(
		t, vhtlc.Template.MatchesComposedPkScript(
			composedScript, externalRoot,
		),
	)
	require.False(
		t, vhtlc.Template.MatchesComposedPkScript(
			plainScript, externalRoot,
		),
	)
	require.False(
		t, vhtlc.Template.MatchesComposedPkScript(
			composedScript, otherRoot,
		),
	)

	_, err = composed.ClaimPath(wrongPreimage)
	require.ErrorContains(t, err, "preimage does not match")
	_, err = composed.UnilateralClaimPath(wrongPreimage)
	require.ErrorContains(t, err, "preimage does not match")

	claimPath, err := composed.ClaimPath(preimage)
	require.NoError(t, err)
	refundPath, err := composed.RefundPath()
	require.NoError(t, err)
	refundNoRecvPath, err := composed.RefundWithoutReceiverPath()
	require.NoError(t, err)
	uniClaimPath, err := composed.UnilateralClaimPath(preimage)
	require.NoError(t, err)
	uniRefundPath, err := composed.UnilateralRefundPath()
	require.NoError(t, err)
	uniRefundNoRecvPath, err := composed.
		UnilateralRefundWithoutReceiverPath()
	require.NoError(t, err)

	plainClaimPath, err := vhtlc.ClaimPath(preimage)
	require.NoError(t, err)
	plainRefundPath, err := vhtlc.RefundPath()
	require.NoError(t, err)
	plainRefundNoRecvPath, err := vhtlc.RefundWithoutReceiverPath()
	require.NoError(t, err)
	plainUniClaimPath, err := vhtlc.UnilateralClaimPath(preimage)
	require.NoError(t, err)
	plainUniRefundPath, err := vhtlc.UnilateralRefundPath()
	require.NoError(t, err)
	plainUniRefundNoRecvPath, err := vhtlc.
		UnilateralRefundWithoutReceiverPath()
	require.NoError(t, err)

	claimInfo, err := composed.ClaimSpendInfo()
	require.NoError(t, err)
	refundInfo, err := composed.RefundSpendInfo()
	require.NoError(t, err)
	refundNoRecvInfo, err := composed.RefundWithoutReceiverSpendInfo()
	require.NoError(t, err)
	uniClaimInfo, err := composed.UnilateralClaimSpendInfo()
	require.NoError(t, err)
	uniRefundInfo, err := composed.UnilateralRefundSpendInfo()
	require.NoError(t, err)
	uniRefundNoRecvInfo, err := composed.
		UnilateralRefundWithoutReceiverSpendInfo()
	require.NoError(t, err)

	cases := []struct {
		name      string
		path      *SpendPath
		plainPath *SpendPath
		info      *SpendInfo
		wantSeq   uint32
		wantLock  uint32
		wantCond  int
	}{
		{
			name:      "claim",
			path:      claimPath,
			plainPath: plainClaimPath,
			info:      claimInfo,
			wantSeq:   wire.MaxTxInSequenceNum,
			wantCond:  1,
		},
		{
			name:      "refund",
			path:      refundPath,
			plainPath: plainRefundPath,
			info:      refundInfo,
			wantSeq:   wire.MaxTxInSequenceNum,
		},
		{
			name:      "refund_without_receiver",
			path:      refundNoRecvPath,
			plainPath: plainRefundNoRecvPath,
			info:      refundNoRecvInfo,
			wantSeq:   wire.MaxTxInSequenceNum - 1,
			wantLock:  opts.RefundLocktime,
		},
		{
			name:      "unilateral_claim",
			path:      uniClaimPath,
			plainPath: plainUniClaimPath,
			info:      uniClaimInfo,
			wantSeq: blockchain.LockTimeToSequence(
				false, opts.UnilateralClaimDelay,
			),
			wantCond: 1,
		},
		{
			name:      "unilateral_refund",
			path:      uniRefundPath,
			plainPath: plainUniRefundPath,
			info:      uniRefundInfo,
			wantSeq: blockchain.LockTimeToSequence(
				false, opts.UnilateralRefundDelay,
			),
		},
		{
			name:      "unilateral_refund_without_receiver",
			path:      uniRefundNoRecvPath,
			plainPath: plainUniRefundNoRecvPath,
			info:      uniRefundNoRecvInfo,
			wantSeq: blockchain.LockTimeToSequence(
				false,
				opts.UnilateralRefundWithoutReceiverDelay,
			),
			wantLock: opts.RefundLocktime,
		},
	}

	require.Same(t, vhtlc, composed.Policy())

	outputKeyX := composed.OutputKey().SerializeCompressed()[1:]

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, tc.path.Validate())
			require.NoError(
				t, tc.path.VerifyBindsToPkScript(
					composedScript,
				),
			)
			require.Error(
				t, tc.path.VerifyBindsToPkScript(plainScript),
			)
			require.Equal(t, tc.info, tc.path.SpendInfo)
			require.Equal(
				t, tc.plainPath.WitnessScript,
				tc.path.WitnessScript,
			)
			require.Equal(t, tc.wantSeq, tc.path.RequiredSequence)
			require.Equal(t, tc.wantLock, tc.path.RequiredLockTime)
			require.Len(t, tc.path.Conditions, tc.wantCond)

			// Verify the parsed BIP-341 control block appends the
			// external sibling root to the uncomposed proof, hashes
			// up to the exact combined root, and passes full
			// taproot commitment verification (including output key
			// parity bit).
			plainCB, err := txscript.ParseControlBlock(
				tc.plainPath.ControlBlock,
			)
			require.NoError(t, err)
			cb, err := txscript.ParseControlBlock(
				tc.path.ControlBlock,
			)
			require.NoError(t, err)

			wantProof := append(
				append(
					[]byte(nil), plainCB.InclusionProof...,
				),
				externalRoot[:]...,
			)
			require.Equal(t, wantProof, cb.InclusionProof)

			derivedRoot := cb.RootHash(tc.path.WitnessScript)
			require.Equal(
				t, composed.ComposedPolicy().CombinedRoot[:],
				derivedRoot,
			)
			require.NoError(
				t, txscript.VerifyTaprootLeafCommitment(
					cb, outputKeyX, tc.path.WitnessScript,
				),
			)
		})
	}
}
