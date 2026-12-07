package unrollpolicy

import (
	"testing"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	tapsdk "github.com/lightninglabs/tap-sdk"
	"github.com/lightninglabs/wavelength/unroll"
	"github.com/lightninglabs/wavelength/vhtlcrecovery"
	"github.com/lightninglabs/wavelength/vtxo"
	"github.com/stretchr/testify/require"
)

// TestAssetVHTLCExitSpendPolicy verifies that composed asset vHTLC recovery
// policies bind strictly to the composed P2TR script, expose cloned composed
// exit spend paths and signing keys, reject timestamp refund locktimes, and
// refuse plain Bitcoin BuildSpendTx sweeps.
func TestAssetVHTLCExitSpendPolicy(t *testing.T) {
	t.Parallel()

	root := chainhash.HashH([]byte("asset-vhtlc-policy-root"))
	assetRef := tapsdk.AssetRefFromAssetID(tapsdk.AssetID{0xAA}).String()

	t.Run("claim composes spend path and refuses plain sweep", func(
		t *testing.T) {

		t.Parallel()

		job, preimage, _, receiverSigner := testPolicyJob(
			t, vhtlcrecovery.ActionClaim,
		)
		uncomposedTarget := testPolicyTargetOutput(t, job)

		job.TaprootAssetRoot = &root
		job.TaprootAssetRef = assetRef
		job.TaprootAssetAmount = 500

		basePolicy, err := policyFromJob(job)
		require.NoError(t, err)
		composed, err := basePolicy.ComposeWithSiblingRoot(root)
		require.NoError(t, err)
		composedPkScript, err := composed.PkScript()
		require.NoError(t, err)
		composedTarget := wire.NewTxOut(
			job.VTXOAmountSat, composedPkScript,
		)

		policy, err := NewClaimExitSpendPolicy(job, preimage)
		require.NoError(t, err)
		require.NoError(t, policy.ValidateTarget(composedTarget))
		require.Error(t, policy.ValidateTarget(uncomposedTarget))

		spendPath := policy.ExitSpendPath()
		require.NotNil(t, spendPath)
		require.NoError(
			t, spendPath.VerifyBindsToPkScript(composedPkScript),
		)
		require.Error(
			t, spendPath.VerifyBindsToPkScript(
				uncomposedTarget.PkScript,
			),
		)
		require.Len(t, spendPath.Conditions, 1)
		require.Equal(t, preimage[:], spendPath.Conditions[0])
		require.NotNil(t, policy.SignerKeyDescriptor().PubKey)

		// ExitSpendPath must return a defensive clone so mutating the
		// caller's copy does not corrupt the policy.
		spendPath.Conditions[0][0] ^= 0xff
		spendPath.WitnessScript[0] ^= 0xff
		freshPath := policy.ExitSpendPath()
		require.Equal(t, preimage[:], freshPath.Conditions[0])
		require.NoError(
			t, freshPath.VerifyBindsToPkScript(composedPkScript),
		)

		// Plain Bitcoin sweep must be refused for asset vHTLCs.
		_, err = policy.BuildSpendTx(
			t.Context(), unroll.ExitSpendRequest{
				TargetOutpoint:      job.VTXOOutpoint,
				TargetOutput:        composedTarget,
				DestinationPkScript: []byte{txscript.OP_TRUE},
				FeeRateSatPerVByte:  2,
				Signer:              receiverSigner,
			},
		)
		require.ErrorIs(t, err, vtxo.ErrAssetVTXORequiresTransition)
	})

	t.Run("refund without receiver composes CLTV+CSV path", func(
		t *testing.T) {

		t.Parallel()

		job, _, senderSigner, _ := testPolicyJob(
			t, vhtlcrecovery.ActionRefundWithoutReceiver,
		)
		uncomposedTarget := testPolicyTargetOutput(t, job)

		job.TaprootAssetRoot = &root
		job.TaprootAssetRef = assetRef
		job.TaprootAssetAmount = 500

		basePolicy, err := policyFromJob(job)
		require.NoError(t, err)
		composed, err := basePolicy.ComposeWithSiblingRoot(root)
		require.NoError(t, err)
		composedPkScript, err := composed.PkScript()
		require.NoError(t, err)
		composedTarget := wire.NewTxOut(
			job.VTXOAmountSat, composedPkScript,
		)

		policy, err := NewRefundWithoutReceiverExitSpendPolicy(job)
		require.NoError(t, err)
		require.NoError(t, policy.ValidateTarget(composedTarget))
		require.Error(t, policy.ValidateTarget(uncomposedTarget))
		require.Equal(
			t, uint32(job.RefundLocktime),
			policy.RequiredLockTime(),
		)

		spendPath := policy.ExitSpendPath()
		require.NotNil(t, spendPath)
		require.NoError(
			t, spendPath.VerifyBindsToPkScript(composedPkScript),
		)
		require.Equal(
			t, uint32(job.RefundLocktime),
			spendPath.RequiredLockTime,
		)

		_, err = policy.BuildSpendTx(
			t.Context(), unroll.ExitSpendRequest{
				TargetOutpoint:      job.VTXOOutpoint,
				TargetOutput:        composedTarget,
				DestinationPkScript: []byte{txscript.OP_TRUE},
				FeeRateSatPerVByte:  2,
				CurrentHeight:       job.RefundLocktime,
				Signer:              senderSigner,
			},
		)
		require.ErrorIs(t, err, vtxo.ErrAssetVTXORequiresTransition)

		// Timestamp RefundLocktime (>= 500_000_000) must be rejected
		// on refund_without_receiver because unroll CLTV maturity
		// comparisons are block-height based, while plain claim jobs
		// (which have no CLTV) remain accepted.
		tsJob := job
		tsJob.RefundLocktime = txscript.LockTimeThreshold
		_, err = NewRefundWithoutReceiverExitSpendPolicy(tsJob)
		require.ErrorContains(t, err, "block-height")

		plainClaimJob, preimage, _, _ := testPolicyJob(
			t, vhtlcrecovery.ActionClaim,
		)
		plainClaimJob.RefundLocktime = txscript.LockTimeThreshold
		_, err = NewClaimExitSpendPolicy(plainClaimJob, preimage)
		require.NoError(t, err)
	})
}
