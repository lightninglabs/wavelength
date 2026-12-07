package waved

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/btcsuite/btclog/v2"
	tapsdk "github.com/lightninglabs/tap-sdk"
	"github.com/lightninglabs/wavelength/arkrpc"
	"github.com/lightninglabs/wavelength/db"
	"github.com/lightninglabs/wavelength/internal/expiryfixture"
	oortx "github.com/lightninglabs/wavelength/lib/tx/oor"
	"github.com/lightninglabs/wavelength/lib/tx/psbtutil"
	"github.com/lightninglabs/wavelength/oor"
	"github.com/lightninglabs/wavelength/tapassets"
	"github.com/lightninglabs/wavelength/unroll"
	"github.com/lightninglabs/wavelength/vhtlcrecovery"
	"github.com/lightninglabs/wavelength/vhtlcrecovery/unrollpolicy"
	"github.com/lightninglabs/wavelength/vtxo"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/stretchr/testify/require"
)

var testVHTLCAssetRef = tapsdk.AssetRefFromAssetID(
	tapsdk.AssetID{0x77, 0x88, 0x99},
)

type staticRecoveryJobLoader struct {
	jobs map[string]*vhtlcrecovery.RecoveryJob
}

func (l *staticRecoveryJobLoader) GetRecovery(_ context.Context, id string) (
	*vhtlcrecovery.RecoveryJob, error) {

	job, ok := l.jobs[id]
	if !ok {
		return nil, vtxo.ErrVTXONotFound
	}

	return job, nil
}

type staticPreimageResolver struct {
	preimage lntypes.Preimage
}

func (r staticPreimageResolver) ResolvePreimage(context.Context, []byte,
	lntypes.Hash) (lntypes.Preimage, error) {

	return r.preimage, nil
}

// newTestAssetVHTLCTransferContainer wraps an inner Ark package payload inside
// a valid versioned oortx.TaprootAssetTransfer (WAVTAPOR) container.
func newTestAssetVHTLCTransferContainer(t *testing.T, arkPkg []byte) []byte {
	t.Helper()

	container := &oortx.TaprootAssetTransfer{
		Version: oortx.TaprootAssetTransferVersion,
		CheckpointPackages: [][]byte{
			[]byte("sealed-cp-package"),
		},
		ArkPackage: arkPkg,
	}
	rawTransfer, err := container.MarshalBinary()
	require.NoError(t, err)

	return rawTransfer
}

func newTestAssetVHTLCRecoveryJob(t *testing.T, action string) (
	vhtlcrecovery.RecoveryJob, lntypes.Preimage, []byte, []byte) {

	t.Helper()

	senderPriv, _ := btcec.PrivKeyFromBytes(bytes.Repeat([]byte{0x41}, 32))
	receiverPriv, _ := btcec.PrivKeyFromBytes(
		bytes.Repeat(
			[]byte{0x42}, 32,
		),
	)
	serverPriv, _ := btcec.PrivKeyFromBytes(bytes.Repeat([]byte{0x43}, 32))
	preimage := lntypes.Preimage(sha256.Sum256([]byte("waved-vhtlc-asset")))
	preimageHash := preimage.Hash()
	assetRoot := chainhash.HashH([]byte("waved-vhtlc-asset-root"))

	exitKind, err := vhtlcrecovery.ExitPolicyKindForAction(action)
	require.NoError(t, err)

	job := vhtlcrecovery.RecoveryJob{
		ID:        "rec-" + action,
		RequestID: "req-" + action,
		SwapID:    []byte("swap-asset-1"),
		Direction: vhtlcrecovery.DirectionPay,
		Action:    action,
		State:     vhtlcrecovery.StateArmed,
		VTXOOutpoint: wire.OutPoint{
			Hash: chainhash.Hash{
				0x55,
			},
		},
		VTXOAmountSat:      1_000,
		TaprootAssetRoot:   &assetRoot,
		TaprootAssetRef:    testVHTLCAssetRef.String(),
		TaprootAssetAmount: 400,
		SenderPubkey: senderPriv.
			PubKey().
			SerializeCompressed(),
		ReceiverPubkey: receiverPriv.
			PubKey().
			SerializeCompressed(),
		ServerPubkey: serverPriv.
			PubKey().
			SerializeCompressed(),
		RefundLocktime:                       500_000,
		UnilateralClaimDelay:                 10,
		UnilateralRefundDelay:                20,
		UnilateralRefundWithoutReceiverDelay: 30,
		PreimageHash:                         preimageHash[:],
		SignerKeyFamily:                      100,
		SignerKeyIndex:                       5,
		DestinationScript: []byte{
			0x51,
		},
		MaxFeeRateSatPerKWeight: 5_000,
		ExitPolicyKind:          exitKind,
	}

	policy, err := recoveryPolicy(job)
	require.NoError(t, err)
	uncomposedPkScript, err := policy.PkScript()
	require.NoError(t, err)
	composed, err := policy.ComposeWithSiblingRoot(assetRoot)
	require.NoError(t, err)
	composedPkScript, err := composed.PkScript()
	require.NoError(t, err)

	return job, preimage, composedPkScript, uncomposedPkScript
}

// TestRecoveryDescriptorAssetVHTLC verifies that recovery target validation
// and descriptor materialization match composed asset vHTLC scripts, preserve
// canonical Taproot Asset metadata and sealed packages, and refuse plain
// Bitcoin recovery against asset outputs.
func TestRecoveryDescriptorAssetVHTLC(t *testing.T) {
	t.Parallel()

	job, _, composedScript, uncomposedScript :=
		newTestAssetVHTLCRecoveryJob(t, vhtlcrecovery.ActionClaim)
	arkPkg := []byte("sealed-ark-vhtlc-package")

	serverKey, err := btcec.ParsePubKey(job.ServerPubkey)
	require.NoError(t, err)

	meta := &vtxo.Descriptor{
		Outpoint:    job.VTXOOutpoint,
		Amount:      1_000,
		PkScript:    composedScript,
		OperatorKey: serverKey,
		Ancestry: []vtxo.Ancestry{
			{
				TreeDepth: 1,
			},
		},
		RoundID: "round-asset-vhtlc",
		CommitmentTxID: chainhash.Hash{
			0x66,
		},
		BatchExpiry:               1_000,
		CreatedHeight:             100,
		TaprootAssetRef:           strings.ToUpper(job.TaprootAssetRef),
		TaprootAssetSealedPackage: arkPkg,
	}

	desc, err := recoveryDescriptor(job, meta)
	require.NoError(t, err)
	require.NotNil(t, desc.TaprootAssetRoot)
	require.Equal(t, *job.TaprootAssetRoot, *desc.TaprootAssetRoot)
	require.Equal(t, testVHTLCAssetRef.String(), desc.TaprootAssetRef)
	require.Equal(t, uint64(400), desc.TaprootAssetAmount)
	require.Equal(t, arkPkg, desc.TaprootAssetSealedPackage)

	// Uncomposed target script must fail for an asset recovery job.
	badScriptMeta := *meta
	badScriptMeta.PkScript = uncomposedScript
	_, err = recoveryDescriptor(job, &badScriptMeta)
	require.Error(t, err)

	// Plain Bitcoin recovery job must fail closed on an asset descriptor.
	plainJob := job
	plainJob.TaprootAssetRoot = nil
	plainJob.TaprootAssetRef = ""
	plainJob.TaprootAssetAmount = 0
	assetMeta := *meta
	assetMeta.PkScript = uncomposedScript
	assetMeta.TaprootAssetRoot = job.TaprootAssetRoot
	_, err = recoveryDescriptor(plainJob, &assetMeta)
	require.ErrorIs(t, err, vtxo.ErrAssetVTXORequiresTransition)
}

// TestAssetVTXOClaimerVHTLCExitPolicy verifies that assetVTXOClaimer resolves
// composed vHTLC unilateral claim and refund-without-receiver spend paths via
// ExitSpendPolicyResolver, enforces CLTV locktime maturity before claiming,
// and wraps permanent configuration/state errors with ErrAssetClaimPermanent.
func TestAssetVTXOClaimerVHTLCExitPolicy(t *testing.T) {
	t.Parallel()

	claimJob, preimage, claimScript, _ := newTestAssetVHTLCRecoveryJob(
		t, vhtlcrecovery.ActionClaim,
	)
	refundJob, _, refundScript, _ := newTestAssetVHTLCRecoveryJob(
		t, vhtlcrecovery.ActionRefundWithoutReceiver,
	)

	resolver := unrollpolicy.ExitSpendPolicyResolver{
		Jobs: &staticRecoveryJobLoader{
			jobs: map[string]*vhtlcrecovery.RecoveryJob{
				claimJob.ID:  &claimJob,
				refundJob.ID: &refundJob,
			},
		},
		Preimage: staticPreimageResolver{
			preimage: preimage,
		},
	}
	claimer := &assetVTXOClaimer{exitPolicyResolver: resolver}

	// Claim resolves composed UnilateralClaimPath with preimage.
	claimOut := wire.NewTxOut(1_000, claimScript)
	claimDesc := &vtxo.Descriptor{
		Outpoint:           claimJob.VTXOOutpoint,
		Amount:             1_000,
		PkScript:           claimScript,
		TaprootAssetRoot:   claimJob.TaprootAssetRoot,
		TaprootAssetRef:    claimJob.TaprootAssetRef,
		TaprootAssetAmount: claimJob.TaprootAssetAmount,
	}
	resolvedClaim, err := claimer.resolveAssetExitSpend(
		t.Context(), unroll.AssetClaimRequest{
			VTXO:          claimDesc,
			CurrentHeight: 100,
			ExitPolicyKind: unroll.ExitPolicyKind(
				vhtlcrecovery.ExitPolicyKindClaim,
			),
			ExitPolicyRef: claimJob.ID,
		}, claimOut,
	)
	require.NoError(t, err)
	require.NoError(
		t, resolvedClaim.spendPath.VerifyBindsToPkScript(claimScript),
	)
	require.Equal(t, preimage[:], resolvedClaim.spendPath.Conditions[0])
	require.Equal(
		t, claimJob.ReceiverPubkey,
		resolvedClaim.ownerKey.PubKey.SerializeCompressed(),
	)

	// Missing sealed package must fail permanently rather than retrying
	// indefinitely on every block.
	_, err = claimer.claimRequest(t.Context(), unroll.AssetClaimRequest{
		VTXO:          claimDesc,
		CurrentHeight: 100,
		ExitPolicyKind: unroll.ExitPolicyKind(
			vhtlcrecovery.ExitPolicyKindClaim,
		),
		ExitPolicyRef: claimJob.ID,
	})
	require.ErrorIs(t, err, unroll.ErrAssetClaimPermanent)

	// Missing exitPolicyResolver for a custom policy must fail permanently.
	noResolverClaimer := &assetVTXOClaimer{}
	_, err = noResolverClaimer.resolveAssetExitSpend(
		t.Context(), unroll.AssetClaimRequest{
			VTXO:          claimDesc,
			CurrentHeight: 100,
			ExitPolicyKind: unroll.ExitPolicyKind(
				vhtlcrecovery.ExitPolicyKindClaim,
			),
			ExitPolicyRef: claimJob.ID,
		}, claimOut,
	)
	require.ErrorIs(t, err, unroll.ErrAssetClaimPermanent)

	// Refund-without-receiver must defer before CLTV locktime matures.
	refundOut := wire.NewTxOut(1_000, refundScript)
	refundDesc := &vtxo.Descriptor{
		Outpoint:           refundJob.VTXOOutpoint,
		Amount:             1_000,
		PkScript:           refundScript,
		TaprootAssetRoot:   refundJob.TaprootAssetRoot,
		TaprootAssetRef:    refundJob.TaprootAssetRef,
		TaprootAssetAmount: refundJob.TaprootAssetAmount,
	}
	refundKind := unroll.ExitPolicyKind(
		vhtlcrecovery.ExitPolicyKindRefundWithoutReceiver,
	)
	_, err = claimer.resolveAssetExitSpend(
		t.Context(), unroll.AssetClaimRequest{
			VTXO:           refundDesc,
			CurrentHeight:  refundJob.RefundLocktime - 1,
			ExitPolicyKind: refundKind,
			ExitPolicyRef:  refundJob.ID,
		}, refundOut,
	)
	require.ErrorIs(t, err, unroll.ErrExitSpendNotMatured)
	require.NotErrorIs(t, err, unroll.ErrAssetClaimPermanent)

	// Once height reaches RefundLocktime, refund resolves composed spend.
	resolvedRefund, err := claimer.resolveAssetExitSpend(
		t.Context(), unroll.AssetClaimRequest{
			VTXO:           refundDesc,
			CurrentHeight:  refundJob.RefundLocktime,
			ExitPolicyKind: refundKind,
			ExitPolicyRef:  refundJob.ID,
		}, refundOut,
	)
	require.NoError(t, err)
	require.NoError(
		t, resolvedRefund.spendPath.VerifyBindsToPkScript(refundScript),
	)
	require.Equal(
		t, uint32(refundJob.RefundLocktime),
		resolvedRefund.spendPath.RequiredLockTime,
	)
	require.Equal(
		t, refundJob.SenderPubkey,
		resolvedRefund.ownerKey.PubKey.SerializeCompressed(),
	)
}

// indexedAssetRecoveryFixture builds a foreign-funded composed asset vHTLC
// recovery fixture carrying a real WAVTAPOR container wrapping a synthetic
// inner ArkPackage payload.
func indexedAssetRecoveryFixture(t *testing.T) (vhtlcrecovery.RecoveryJob,
	*arkrpc.VTXO, []byte, lntypes.Preimage) {

	t.Helper()

	sender, _ := btcec.PrivKeyFromBytes(bytes.Repeat([]byte{0x11}, 32))
	receiver, _ := btcec.PrivKeyFromBytes(bytes.Repeat([]byte{0x22}, 32))
	operator, _ := btcec.PrivKeyFromBytes(bytes.Repeat([]byte{0x33}, 32))
	preimage := lntypes.Preimage(sha256.Sum256([]byte("asset-rec-preimg")))
	hash := preimage.Hash()
	assetRoot := chainhash.HashH([]byte("indexed-asset-vhtlc-root"))

	job := vhtlcrecovery.RecoveryJob{
		ID:                 "foreign-asset-claim",
		Action:             vhtlcrecovery.ActionClaim,
		VTXOAmountSat:      1_000,
		TaprootAssetRoot:   &assetRoot,
		TaprootAssetRef:    testVHTLCAssetRef.String(),
		TaprootAssetAmount: 400,
		SenderPubkey: sender.
			PubKey().
			SerializeCompressed(),
		ReceiverPubkey: receiver.
			PubKey().
			SerializeCompressed(),
		ServerPubkey: operator.
			PubKey().
			SerializeCompressed(),
		PreimageHash:                         hash[:],
		RefundLocktime:                       500,
		UnilateralClaimDelay:                 6,
		UnilateralRefundDelay:                12,
		UnilateralRefundWithoutReceiverDelay: 18,
		SignerKeyFamily:                      7,
		SignerKeyIndex:                       2,
	}
	job.ExitPolicyKind = vhtlcrecovery.ExitPolicyKindClaim

	policy, err := recoveryPolicy(job)
	require.NoError(t, err)
	composed, err := policy.ComposeWithSiblingRoot(assetRoot)
	require.NoError(t, err)
	targetScript, err := composed.PkScript()
	require.NoError(t, err)

	key, pub := btcec.PrivKeyFromBytes(bytes.Repeat([]byte{0x44}, 32))
	parentScript, err := txscript.PayToTaprootScript(
		txscript.ComputeTaprootKeyNoScript(pub),
	)
	require.NoError(t, err)
	candidate, _ := expiryfixture.Round(
		t, 1_000, parentScript, 144, 100, 12,
	)
	var parentID chainhash.Hash
	copy(parentID[:], candidate.Outpoint.Txid)
	parent := wire.OutPoint{Hash: parentID}
	previous := &wire.TxOut{Value: 1_000, PkScript: parentScript}
	checkpoint := signedRecoveryPacket(
		t, parent, previous, parentScript, key,
	)
	checkpointID := checkpoint.UnsignedTx.TxHash()
	ark := signedRecoveryPacket(
		t, wire.OutPoint{
			Hash: checkpointID,
		},
		previous,
		targetScript,
		key,
	)
	arkID := ark.UnsignedTx.TxHash()
	job.VTXOOutpoint = wire.OutPoint{Hash: arkID}

	arkRaw, err := psbtutil.Serialize(ark)
	require.NoError(t, err)
	checkpointRaw, err := psbtutil.Serialize(checkpoint)
	require.NoError(t, err)

	arkPkg := []byte("sealed-ark-vhtlc-package")
	rawTransfer := newTestAssetVHTLCTransferContainer(t, arkPkg)

	candidate.Outpoint = &arkrpc.OutPoint{Txid: arkID[:]}
	candidate.PkScript = targetScript
	candidate.ChainDepth = 1
	candidate.AncestryPackages = []*arkrpc.OORSessionPackage{{
		SessionId: arkID[:],
		ArkPsbt:   arkRaw,
		CheckpointPsbts: [][]byte{
			checkpointRaw,
		},
		TaprootAssetTransfer: rawTransfer,
	}}

	return job, candidate, arkPkg, preimage
}

// TestIndexedAssetVHTLCRecovery verifies the asset vHTLC recovery materializer
// boundary: gating on assetsEnabled, fetching composed scopes via
// fetchIndexedRecoveryTarget, unwrapping WAVTAPOR into the inner ArkPackage,
// requiring verifyAssetPackage before SaveVTXO, rejecting empty/raw-container
// packages, surviving restart without the indexer, and resolving the composed
// exit spend path against the persisted descriptor.
func TestIndexedAssetVHTLCRecovery(t *testing.T) {
	t.Parallel()

	job, candidate, expectedArkPkg, preimage :=
		indexedAssetRecoveryFixture(t)

	// 1. Refuse asset recovery when assetsEnabled is false.
	disabledMat := newIndexedRecoveryMaterializer(t, candidate)
	disabledMat.assetsEnabled = false
	err := disabledMat.EnsureRecoveryTarget(t.Context(), job)
	require.ErrorIs(t, err, vtxo.ErrAssetVTXORequiresTransition)
	_, err = disabledMat.vtxos.GetVTXO(t.Context(), job.VTXOOutpoint)
	require.ErrorIs(t, err, vtxo.ErrVTXONotFound)

	// 2. Refuse local-only asset recovery when no sealed package exists
	// and no indexer fetcher is configured.
	localOnly := newIndexedRecoveryMaterializer(t, candidate)
	localOnly.assetsEnabled = true
	localOnly.fetchTarget = nil
	err = localOnly.EnsureRecoveryTarget(t.Context(), job)
	require.ErrorContains(t, err, "missing sealed package")
	_, err = localOnly.vtxos.GetVTXO(t.Context(), job.VTXOOutpoint)
	require.ErrorIs(t, err, vtxo.ErrVTXONotFound)

	// 3. Sealed-package guard rejects empty bytes and raw WAVTAPOR
	// containers before SaveVTXO.
	require.Error(
		t,
		validateRecoveryAssetSealedPackage(
			&vtxo.Descriptor{
				Outpoint: job.VTXOOutpoint,
			},
		),
	)
	rawContainerBytes := candidate.AncestryPackages[0].TaprootAssetTransfer
	require.ErrorContains(
		t,
		validateRecoveryAssetSealedPackage(
			&vtxo.Descriptor{
				Outpoint:                  job.VTXOOutpoint,
				TaprootAssetSealedPackage: rawContainerBytes,
			},
		),
		"raw transfer container",
	)

	// 4. fetchIndexedRecoveryTarget builds an authenticated exact-policy
	// query committing both PolicyTemplate and TaprootAssetRoot for the
	// composed script.
	rpcSrv, stub := newRecoveryScanServer(t, candidate.PkScript, candidate)
	fetched, err := rpcSrv.server.fetchIndexedRecoveryTarget(
		t.Context(), job,
	)
	require.NoError(t, err)
	require.Equal(t, candidate.Outpoint, fetched.Outpoint)
	idxReq, ok := stub.lastReq.(*arkrpc.ListVTXOsByScriptsRequest)
	require.True(t, ok)
	require.Len(t, idxReq.GetScripts(), 1)
	require.Equal(
		t, candidate.PkScript, idxReq.GetScripts()[0].GetPkScript(),
	)
	proofMsg := idxReq.GetScripts()[0].GetTaprootSchnorr().GetMessage()
	require.Contains(t, string(proofMsg), string(job.TaprootAssetRoot[:]))

	// 5. Indexed materialization unwraps WAVTAPOR -> inner ArkPackage,
	// invokes verifyAssetPackage, persists to SQLite, and survives restart.
	m := newIndexedRecoveryMaterializer(t, candidate)
	m.assetsEnabled = true
	var verifiedTransfer *oortx.TaprootAssetTransfer
	m.verifyAssetPackage = func(_ context.Context,
		req oor.IncomingAssetVerification) error {

		verifiedTransfer = req.TaprootAssetTransfer
		require.Equal(
			t, job.VTXOOutpoint.Index, req.Recipient.OutputIndex,
		)
		require.NotNil(t, req.Recipient.Asset)
		require.Equal(
			t, testVHTLCAssetRef.String(), req.Recipient.Asset.Ref,
		)
		require.Equal(
			t, job.TaprootAssetAmount, req.Recipient.Asset.Amount,
		)
		require.Equal(
			t, *job.TaprootAssetRoot, req.Recipient.Asset.Root,
		)

		return nil
	}

	require.NoError(t, m.EnsureRecoveryTarget(t.Context(), job))
	require.NotNil(t, verifiedTransfer)
	require.Equal(t, expectedArkPkg, verifiedTransfer.ArkPackage)

	desc, err := m.vtxos.GetVTXO(t.Context(), job.VTXOOutpoint)
	require.NoError(t, err)
	require.Equal(t, vtxo.VTXOStatusUnilateralExit, desc.Status)
	require.NotNil(t, desc.TaprootAssetRoot)
	require.Equal(t, *job.TaprootAssetRoot, *desc.TaprootAssetRoot)
	require.Equal(t, testVHTLCAssetRef.String(), desc.TaprootAssetRef)
	require.Equal(t, uint64(400), desc.TaprootAssetAmount)
	require.Equal(t, expectedArkPkg, desc.TaprootAssetSealedPackage)
	require.NotEqual(
		t, candidate.AncestryPackages[0].TaprootAssetTransfer,
		desc.TaprootAssetSealedPackage,
	)

	// assetVTXOClaimer resolves the composed spend path against the
	// persisted descriptor.
	claimer := &assetVTXOClaimer{
		exitPolicyResolver: unrollpolicy.ExitSpendPolicyResolver{
			Jobs: &staticRecoveryJobLoader{
				jobs: map[string]*vhtlcrecovery.RecoveryJob{
					job.ID: &job,
				},
			},
			Preimage: staticPreimageResolver{
				preimage: preimage,
			},
		},
	}
	resolved, err := claimer.resolveAssetExitSpend(
		t.Context(), unroll.AssetClaimRequest{
			VTXO:          desc,
			CurrentHeight: 100,
			ExitPolicyKind: unroll.ExitPolicyKind(
				job.ExitPolicyKind,
			),
			ExitPolicyRef: job.ID,
		}, wire.NewTxOut(int64(desc.Amount), desc.PkScript),
	)
	require.NoError(t, err)
	require.NoError(
		t, resolved.spendPath.VerifyBindsToPkScript(desc.PkScript),
	)

	// After restart with the indexer offline, the persisted sealed package
	// allows idempotent re-materialization.
	restarted := newVHTLCRecoveryTargetMaterializer(
		m.vtxos, m.packages, btclog.Disabled,
	)
	restarted.assetsEnabled = true
	restarted.fetchTarget = func(context.Context,
		vhtlcrecovery.RecoveryJob) (*arkrpc.VTXO, error) {

		return nil, fmt.Errorf("indexer offline")
	}
	require.NoError(t, restarted.EnsureRecoveryTarget(t.Context(), job))

	// 6. Negative cases must fail closed before SaveVTXO.
	negCases := []struct {
		name   string
		mutate func(*vhtlcrecovery.RecoveryJob, *arkrpc.VTXO,
			*vhtlcRecoveryTargetMaterializer)
	}{
		{
			name: "missing transfer container",
			mutate: func(_ *vhtlcrecovery.RecoveryJob,
				v *arkrpc.VTXO,
				_ *vhtlcRecoveryTargetMaterializer) {

				v.AncestryPackages[0].TaprootAssetTransfer = nil
			},
		},
		{
			name: "raw ArkPackage instead of WAVTAPOR",
			mutate: func(_ *vhtlcrecovery.RecoveryJob,
				v *arkrpc.VTXO,
				_ *vhtlcRecoveryTargetMaterializer) {

				v.AncestryPackages[0].TaprootAssetTransfer =
					expectedArkPkg
			},
		},
		{
			name: "missing verifier fails closed",
			mutate: func(_ *vhtlcrecovery.RecoveryJob,
				_ *arkrpc.VTXO,
				mat *vhtlcRecoveryTargetMaterializer) {

				mat.verifyAssetPackage = nil
			},
		},
		{
			name: "verifier rejects transfer",
			mutate: func(_ *vhtlcrecovery.RecoveryJob,
				_ *arkrpc.VTXO,
				mat *vhtlcRecoveryTargetMaterializer) {

				mat.verifyAssetPackage = func(context.Context,
					oor.IncomingAssetVerification) error {

					return errors.New("bad asset proof")
				}
			},
		},
	}
	for _, tc := range negCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			j, cand, _, _ := indexedAssetRecoveryFixture(t)
			mat := newIndexedRecoveryMaterializer(t, cand)
			mat.assetsEnabled = true
			mat.verifyAssetPackage = func(context.Context,
				oor.IncomingAssetVerification) error {

				return nil
			}
			tc.mutate(&j, cand, mat)

			err := mat.EnsureRecoveryTarget(t.Context(), j)
			require.Error(t, err)
			_, getErr := mat.vtxos.GetVTXO(
				t.Context(), j.VTXOOutpoint,
			)
			require.ErrorIs(t, getErr, vtxo.ErrVTXONotFound)
		})
	}
}

type errRecoveryJobLoader struct {
	err error
}

func (l errRecoveryJobLoader) GetRecovery(context.Context, string) (
	*vhtlcrecovery.RecoveryJob, error) {

	return nil, l.err
}

// TestAssetVTXOClaimerErrorClassification verifies that transient store,
// context, and late-registered preimage resolver errors remain retryable,
// while missing jobs, policy mismatches, and deterministic claimer errors
// classify as ErrAssetClaimPermanent.
func TestAssetVTXOClaimerErrorClassification(t *testing.T) {
	t.Parallel()

	job, _, script, _ := newTestAssetVHTLCRecoveryJob(
		t, vhtlcrecovery.ActionClaim,
	)
	out := wire.NewTxOut(1_000, script)
	desc := &vtxo.Descriptor{
		Outpoint:           job.VTXOOutpoint,
		Amount:             1_000,
		PkScript:           script,
		TaprootAssetRoot:   job.TaprootAssetRoot,
		TaprootAssetRef:    job.TaprootAssetRef,
		TaprootAssetAmount: job.TaprootAssetAmount,
	}
	req := unroll.AssetClaimRequest{
		VTXO:           desc,
		CurrentHeight:  100,
		ExitPolicyKind: unroll.ExitPolicyKind(job.ExitPolicyKind),
		ExitPolicyRef:  job.ID,
	}

	// Transient store timeout must NOT be marked permanent.
	transientStore := &assetVTXOClaimer{
		exitPolicyResolver: unrollpolicy.ExitSpendPolicyResolver{
			Jobs: errRecoveryJobLoader{
				err: context.DeadlineExceeded,
			},
		},
	}
	_, err := transientStore.resolveAssetExitSpend(t.Context(), req, out)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.NotErrorIs(t, err, unroll.ErrAssetClaimPermanent)

	// Unregistered swap preimage resolver (boot race) must NOT be
	// permanent.
	unregisteredPreimage := &assetVTXOClaimer{
		exitPolicyResolver: unrollpolicy.ExitSpendPolicyResolver{
			Jobs: &staticRecoveryJobLoader{
				jobs: map[string]*vhtlcrecovery.RecoveryJob{
					job.ID: &job,
				},
			},
			Preimage: &unrollpolicy.PreimageResolverRegistry{},
		},
	}
	_, err = unregisteredPreimage.resolveAssetExitSpend(
		t.Context(), req, out,
	)
	require.ErrorIs(t, err, unrollpolicy.ErrPreimageResolverNotRegistered)
	require.NotErrorIs(t, err, unroll.ErrAssetClaimPermanent)

	// Missing recovery job row IS permanent.
	missingJob := &assetVTXOClaimer{
		exitPolicyResolver: unrollpolicy.ExitSpendPolicyResolver{
			Jobs: errRecoveryJobLoader{
				err: db.ErrVHTLCRecoveryJobNotFound,
			},
		},
	}
	_, err = missingJob.resolveAssetExitSpend(t.Context(), req, out)
	require.ErrorIs(t, err, unroll.ErrAssetClaimPermanent)

	// Policy kind mismatch IS permanent.
	wrongKind := req
	wrongKind.ExitPolicyKind = unroll.ExitPolicyKind(
		vhtlcrecovery.ExitPolicyKindRefundWithoutReceiver,
	)
	kindMismatch := &assetVTXOClaimer{
		exitPolicyResolver: unrollpolicy.ExitSpendPolicyResolver{
			Jobs: &staticRecoveryJobLoader{
				jobs: map[string]*vhtlcrecovery.RecoveryJob{
					job.ID: &job,
				},
			},
		},
	}
	_, err = kindMismatch.resolveAssetExitSpend(t.Context(), wrongKind, out)
	require.ErrorIs(t, err, unroll.ErrAssetClaimPermanent)

	// Deterministic tapassets.Claimer errors classify as permanent while
	// transient backend errors do not.
	require.True(
		t,
		isPermanentClaimerErr(
			fmt.Errorf("wrap: %w",
				tapassets.ErrClaimWitnessInvalid),
		),
	)
	require.True(
		t,
		isPermanentClaimerErr(
			fmt.Errorf("wrap: %w",
				tapassets.ErrClaimJournalConflict),
		),
	)
	require.False(t, isPermanentClaimerErr(errors.New("tapd offline")))
}
