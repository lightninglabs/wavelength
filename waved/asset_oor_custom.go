package waved

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"math"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/psbt/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	tapsdk "github.com/lightninglabs/tap-sdk"
	"github.com/lightninglabs/tap-sdk/customanchor"
	"github.com/lightninglabs/wavelength/arkrpc"
	"github.com/lightninglabs/wavelength/channelruntime"
	"github.com/lightninglabs/wavelength/db"
	"github.com/lightninglabs/wavelength/indexer"
	"github.com/lightninglabs/wavelength/internal/indexerlimits"
	"github.com/lightninglabs/wavelength/lib/arkscript"
	oortx "github.com/lightninglabs/wavelength/lib/tx/oor"
	"github.com/lightninglabs/wavelength/lib/tx/psbtutil"
	"github.com/lightninglabs/wavelength/lib/types"
	"github.com/lightninglabs/wavelength/oor"
	"github.com/lightninglabs/wavelength/tapassets"
	"github.com/lightninglabs/wavelength/vtxo"
	"github.com/lightninglabs/wavelength/wallet"
	"github.com/lightninglabs/wavelength/waverpc"
	"github.com/lightningnetwork/lnd/keychain"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	// maxLocalOORPackageWalkDepth bounds recursive local OOR package
	// ancestor traversal for inline custom asset inputs.
	maxLocalOORPackageWalkDepth = 64
)

// rejectPlainOORAssetFields returns an InvalidArgument status error if any
// custom input carries Taproot Asset fields, which are only accepted by
// SendAssetOOR.
func rejectPlainOORAssetFields(inputs []*waverpc.CustomOORInput) error {
	for i, ci := range inputs {
		if customInputHasAssetFields(ci) {
			return status.Errorf(codes.InvalidArgument, "custom "+
				"input %d: Taproot Asset fields are only "+
				"supported by SendAssetOOR", i)
		}
	}

	return nil
}

// assetRefsEquivalent reports whether two serialized asset references refer to
// the same canonical Taproot Asset (using SDK group-key equivalence).
func assetRefsEquivalent(a, b string) bool {
	refA, errA := tapsdk.ParseAssetRef(a)
	refB, errB := tapsdk.ParseAssetRef(b)
	if errA != nil || errB != nil {
		return false
	}

	return refA.Equivalent(refB)
}

// parseCustomAssetReplayInputs validates custom_inputs shape before
// idempotency replay so malformed inputs or mismatched custom outpoints/spend
// paths never silently replay an earlier session.
func parseCustomAssetReplayInputs(inputs []*waverpc.CustomOORInput) (
	[]wire.OutPoint, []oor.OutgoingAssetReplayCustomInput, error) {

	if len(inputs) == 0 {
		return nil, nil, nil
	}
	if len(inputs) > tapassets.MaxOORAssetInputs {
		return nil, nil, status.Errorf(codes.InvalidArgument, "at "+
			"most %d custom asset inputs are supported, got %d",
			tapassets.MaxOORAssetInputs, len(inputs))
	}

	outpoints, exactManagedInputs, err := classifyCustomOORInputs(inputs)
	if err != nil {
		return nil, nil, status.Errorf(codes.InvalidArgument, "%v", err)
	}
	if exactManagedInputs {
		msg := "custom_inputs require explicit policy and " +
			"spend_path; outpoint-only selection is unsupported"

		return nil, nil, status.Error(codes.InvalidArgument, msg)
	}

	replayInputs := make(
		[]oor.OutgoingAssetReplayCustomInput, 0, len(inputs),
	)
	for i, ci := range inputs {
		if ci == nil {
			return nil, nil, status.Errorf(codes.InvalidArgument,
				"custom input %d is nil", i)
		}
		if ci.GetPreserveSourceOwners() {
			return nil, nil, status.Errorf(codes.InvalidArgument,
				"custom input %d: preserve_source_owners is "+
					"not supported for SendAssetOOR", i)
		}
		if len(ci.GetPayoutSignatures()) > 0 {
			return nil, nil, status.Errorf(codes.InvalidArgument,
				"custom input %d: payout_signatures are not "+
					"supported for SendAssetOOR", i)
		}
		if len(ci.GetExternalSignatures()) > 0 {
			return nil, nil, status.Errorf(codes.InvalidArgument,
				"custom input %d: external_signatures are not "+
					"supported for SendAssetOOR", i)
		}
		if len(ci.GetSpendPath()) == 0 {
			return nil, nil, status.Errorf(codes.InvalidArgument,
				"custom input %d (%s): spend_path is required",
				i, outpoints[i])
		}
		replayInputs = append(
			replayInputs, oor.OutgoingAssetReplayCustomInput{
				Outpoint: outpoints[i],
				SpendPathHash: chainhash.HashH(
					ci.GetSpendPath(),
				),
			},
		)
	}

	return outpoints, replayInputs, nil
}

// outgoingAssetReplayCustomInputsEqual reports whether two custom-input replay
// identity slices match in length, outpoints, and spend-path hashes.
func outgoingAssetReplayCustomInputsEqual(
	a, b []oor.OutgoingAssetReplayCustomInput) bool {

	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}

	return true
}

// resolvedCustomAssetInput holds a validated custom asset OOR input prior to
// sealed-package decoding and proof-verifier construction.
type resolvedCustomAssetInput struct {
	desc              *vtxo.Descriptor
	transferInput     oor.TransferInput
	inlinePackage     bool
	storedLive        bool
	isHashLockClaim   bool
	minRefundLocktime uint32
}

// customAssetInputVerifierFunc verifies one custom asset input against its
// resolved commitment lineage and OOR package evidence prior to leasing.
type customAssetInputVerifierFunc func(context.Context, int,
	tapsdk.AssetRef, resolvedCustomAssetInput,
	[]tapassets.AssetVTXOClaimInput, *customAssetInputEvidence,
	customanchor.ConfirmedProofVerifier,
	tapassets.ProofChainVerifier) error

// customAssetInputEvidence holds the authenticated Bitcoin commitment lineage
// and OOR package chain used to verify one custom asset input before leasing.
type customAssetInputEvidence struct {
	lineage             []tapassets.OORLineageAnchor
	packages            []tapassets.OORPackageTxs
	creatingTx          *wire.MsgTx
	creatingCheckpoints []*wire.MsgTx
	creatingOutput      *wire.TxOut
	creatingAssetRoot   []byte
	ancestorPackages    []tapassets.OORPackageTxs
}

// previewCustomAssetOOR runs the exact same validation, maturity, package
// decoding, and proof-verification pipeline as SendAssetOOR without reserving
// VTXOs, leasing a carrier float, or submitting a transfer.
func (r *RPCServer) previewCustomAssetOOR(ctx context.Context,
	parsedRef tapsdk.AssetRef, amount uint64,
	currentOperatorKey *btcec.PublicKey, exitDelay uint32,
	customInputs []*waverpc.CustomOORInput) (*waverpc.SendAssetOORResponse,
	error) {

	built, totalSelected, err := r.prepareCustomAssetOORInputs(
		ctx, parsedRef, amount, currentOperatorKey, exitDelay,
		customInputs,
	)
	if err != nil {
		return nil, err
	}

	var reclaimed btcutil.Amount
	for _, carrier := range built.carriers {
		reclaimed += carrier.Amount
	}

	return &waverpc.SendAssetOORResponse{
		Status:              "preview",
		SelectedInputCount:  uint32(len(built.assetInputs)),
		AssetChangeAmount:   totalSelected - amount,
		ReclaimedCarrierSat: int64(reclaimed),
		SpentOutpoints: transferInputOutpointStrings(
			built.transferInputs,
		),
	}, nil
}

// prepareCustomAssetOORInputs validates explicit custom inputs, enforces
// stored status rules, amount coverage, canonical spend-path tx-context and
// spendability, CLTV maturity and claim-before-refund safety, group trust,
// sealed-package decoding, proof-path room, and pre-lease Taproot Asset proof
// verification. Shared identically by dry_run preview and real SendAssetOOR.
func (r *RPCServer) prepareCustomAssetOORInputs(ctx context.Context,
	parsedRef tapsdk.AssetRef, amount uint64, operatorKey *btcec.PublicKey,
	exitDelay uint32, customInputs []*waverpc.CustomOORInput) (
	*assetOORInputs, uint64, error) {

	resolved, totalSelected, err := r.resolveCustomAssetOORInputs(
		ctx, parsedRef, operatorKey, exitDelay, customInputs,
	)
	if err != nil {
		return nil, 0, err
	}
	if totalSelected < amount {
		return nil, 0, status.Errorf(codes.InvalidArgument, "custom "+
			"inputs hold %d asset units, need %d", totalSelected,
			amount)
	}

	transfers := make([]oor.TransferInput, 0, len(resolved))
	for i := range resolved {
		transfers = append(transfers, resolved[i].transferInput)
	}
	if err := r.requireCustomSpendsMature(ctx, transfers); err != nil {
		return nil, 0, err
	}
	if err := r.requireCustomClaimsBeforeRefundLocktime(
		ctx, resolved,
	); err != nil {
		return nil, 0, err
	}

	// Trust grouped assets in the embedded engine BEFORE verifying proofs
	// so both send and dry_run can validate grouped-asset vHTLCs that this
	// daemon has not previously held.
	if err := trustAssetGroup(
		r.server.embeddedAssets, parsedRef.String(),
	); err != nil {
		return nil, 0, status.Errorf(codes.InvalidArgument, "trust "+
			"asset group: %v", err)
	}

	built, err := r.loadCustomAssetOORInputs(ctx, parsedRef, resolved)
	if err != nil {
		return nil, 0, err
	}

	return built, totalSelected, nil
}

// lockExactAssetOORInputs reserves locally stored Live custom asset inputs
// through the wallet/VTXO manager so they transition into SpendingState with
// monotonic reservation epochs and complete/release cleanly through the OOR
// session lifecycle.
func (r *RPCServer) lockExactAssetOORInputs(ctx context.Context,
	storedOutpoints []wire.OutPoint, inputs []oor.TransferInput) (
	*wallet.SelectAndLockVTXOsResponse, error) {

	if len(storedOutpoints) == 0 {
		return nil, nil
	}

	wRef, err := r.walletActor()
	if err != nil {
		return nil, err
	}

	selectFuture := wRef.Ask(ctx, &wallet.SelectAndLockAssetVTXOsRequest{
		Outpoints: storedOutpoints,
	})
	selectResp, err := selectFuture.Await(ctx).Unpack()
	if err != nil {
		if isAwaitContextError(ctx, err) {
			r.cleanupCanceledAssetSelection(ctx, selectFuture)
		}

		return nil, status.Errorf(vtxoAdmissionCode(err), "reserve "+
			"stored custom asset VTXOs failed: %v", err)
	}

	lockedAsset, ok := selectResp.(*wallet.SelectAndLockAssetVTXOsResponse)
	if !ok {
		return nil, status.Errorf(codes.Internal, "unexpected "+
			"response type: %T", selectResp)
	}

	epochs := make(map[wire.OutPoint]uint64, len(lockedAsset.SelectedVTXOs))
	for _, sv := range lockedAsset.SelectedVTXOs {
		epochs[sv.Outpoint] = sv.ReserveEpoch
	}
	for i := range inputs {
		if epoch, ok := epochs[inputs[i].VTXO.Outpoint]; ok {
			inputs[i].ReserveEpoch = epoch
		}
	}

	return toCompatLockedVTXOs(lockedAsset), nil
}

// loadCustomAssetOORInputs decodes each resolved custom asset input's sealed
// Ark asset package, resolves its authenticated commitment lineage and OOR
// package chain, and verifies its Taproot Asset proofs before leasing a
// carrier float.
func (r *RPCServer) loadCustomAssetOORInputs(ctx context.Context,
	parsedRef tapsdk.AssetRef, resolved []resolvedCustomAssetInput) (
	*assetOORInputs, error) {

	out := &assetOORInputs{
		assetInputs: make(
			[]tapassets.OORAssetInput, 0, len(resolved),
		),
		transferInputs: make([]oor.TransferInput, 0, len(resolved)),
		carriers:       make([]oortx.CarrierInput, 0, len(resolved)),
	}

	for i, item := range resolved {
		pieces, err := r.decodeAssetVTXOPieces(
			item.desc.TaprootAssetSealedPackage, item.desc.Outpoint,
			item.desc.TaprootAssetAmount,
		)
		if err != nil {
			code := codes.FailedPrecondition
			if item.inlinePackage {
				code = codes.InvalidArgument
			}

			return nil, status.Errorf(code, "custom input %d: %v",
				i, err)
		}

		for pIdx := range pieces {
			if pieces[pIdx].ProofPath == nil {
				continue
			}
			if err := tapassets.ValidateOORPathCapacity(
				pieces[pIdx].ProofPath,
			); err != nil {

				msg := "custom input %d (%s): piece %d has " +
					"no proof path room: %v"

				return nil, status.Errorf(
					codes.FailedPrecondition, msg, i,
					item.desc.Outpoint, pIdx, err)
			}
		}

		evidence, verifier, chainVerifier, err := r.
			buildCustomAssetInputProofVerifier(
				ctx, item.desc,
			)
		if err != nil {
			return nil, err
		}

		if err := r.verifyCustomAssetInputPreLease(
			ctx, i, parsedRef, item, pieces, evidence, verifier,
			chainVerifier,
		); err != nil {
			return nil, err
		}

		out.assetInputs = append(
			out.assetInputs, tapassets.OORAssetInput{
				Checkpoint: oortx.CheckpointInput{
					SpentVTXO: oortx.SpentVTXORef{
						Outpoint: item.desc.Outpoint,
						Output: wire.NewTxOut(
							int64(item.desc.Amount),
							item.desc.PkScript,
						),
					},
					OwnerLeafScript: item.transferInput.
						OwnerLeafScript,
					OwnerLeafPolicy: item.transferInput.
						OwnerLeafPolicy,
				},
				Pieces:      pieces,
				Verifier:    verifier,
				CustomSpend: item.transferInput.CustomSpend,
			},
		)
		out.transferInputs = append(
			out.transferInputs, item.transferInput,
		)
		out.carriers = append(out.carriers, oortx.CarrierInput{
			Amount: item.desc.Amount,
		})
		if item.storedLive {
			out.storedOutpoints = append(
				out.storedOutpoints, item.desc.Outpoint,
			)
		}
	}

	return out, nil
}

// verifyCustomAssetInputPreLease checks the input's Bitcoin anchor output and
// verifies its Taproot Asset proof paths against the authenticated lineage and
// OOR package chain before leasing any carrier float or exposing a preimage.
func (r *RPCServer) verifyCustomAssetInputPreLease(ctx context.Context, idx int,
	parsedRef tapsdk.AssetRef, item resolvedCustomAssetInput,
	pieces []tapassets.AssetVTXOClaimInput,
	evidence *customAssetInputEvidence,
	verifier customanchor.ConfirmedProofVerifier,
	chainVerifier tapassets.ProofChainVerifier) error {

	invalidCode := codes.FailedPrecondition
	if item.inlinePackage {
		invalidCode = codes.InvalidArgument
	}

	switch {
	case evidence != nil && evidence.creatingTx != nil:
		if int(item.desc.Outpoint.Index) >=
			len(evidence.creatingTx.TxOut) {
			return status.Errorf(invalidCode, "custom input %d "+
				"(%s): outpoint index out of range in "+
				"creating tx", idx, item.desc.Outpoint)
		}
		txOut := evidence.creatingTx.TxOut[item.desc.Outpoint.Index]
		if btcutil.Amount(txOut.Value) != item.desc.Amount {
			return status.Errorf(invalidCode, "custom input %d "+
				"(%s): amount_sat %d does not match creating "+
				"output value %d", idx, item.desc.Outpoint,
				item.desc.Amount, txOut.Value)
		}
		if !bytes.Equal(txOut.PkScript, item.desc.PkScript) {
			return status.Errorf(invalidCode, "custom input %d "+
				"(%s): pk_script does not match "+
				"creating output", idx, item.desc.Outpoint)
		}

	case evidence != nil && evidence.creatingOutput != nil:
		if btcutil.Amount(evidence.creatingOutput.Value) !=
			item.desc.Amount {
			return status.Errorf(invalidCode, "custom input %d "+
				"(%s): amount_sat %d does not match creating "+
				"output value %d", idx, item.desc.Outpoint,
				item.desc.Amount, evidence.creatingOutput.Value)
		}
		if !bytes.Equal(
			evidence.creatingOutput.PkScript, item.desc.PkScript,
		) {
			return status.Errorf(invalidCode, "custom input %d "+
				"(%s): pk_script does not match "+
				"creating output", idx, item.desc.Outpoint)
		}
		if len(evidence.creatingAssetRoot) > 0 &&
			!bytes.Equal(
				evidence.creatingAssetRoot,
				item.desc.TaprootAssetRoot[:],
			) {
			return status.Errorf(invalidCode, "custom input %d "+
				"(%s): taproot_asset_root does not match "+
				"creating output", idx, item.desc.Outpoint)
		}

	default:
		return status.Errorf(codes.FailedPrecondition, "custom input "+
			"%d (%s): creating output not found in lineage or OOR "+
			"packages", idx, item.desc.Outpoint)
	}

	if r.assetCustomInputVerifierOverride != nil {
		return r.assetCustomInputVerifierOverride(
			ctx, idx, parsedRef, item, pieces, evidence, verifier,
			chainVerifier,
		)
	}

	if evidence != nil && evidence.creatingTx != nil {
		vtxoVerifier, err := tapassets.NewVTXOVerifier(chainVerifier)
		if err != nil {
			return status.Errorf(codes.Internal, "custom input %d "+
				"(%s): create VTXO verifier: %v", idx,
				item.desc.Outpoint, err)
		}
		err = vtxoVerifier.VerifyOORAssetVTXO(
			ctx, tapassets.VerifyOORAssetVTXORequest{
				ArkTx:         evidence.creatingTx,
				CheckpointTxs: evidence.creatingCheckpoints,
				AncestorPackages: evidence.
					ancestorPackages,
				Lineage:     evidence.lineage,
				Outpoint:    item.desc.Outpoint,
				AssetRef:    parsedRef.String(),
				AssetAmount: item.desc.TaprootAssetAmount,
				AssetRoot:   *item.desc.TaprootAssetRoot,
				SealedArkPackage: item.desc.
					TaprootAssetSealedPackage,
			},
		)
		if err != nil {
			if errors.Is(err, tapassets.ErrInvalidOORAssetPackage) {
				return status.Errorf(invalidCode, "custom "+
					"input %d (%s): verify sealed asset "+
					"package: %v", idx, item.desc.Outpoint,
					err)
			}

			return status.Errorf(codes.Internal, "custom input %d "+
				"(%s): verify sealed asset package: %v", idx,
				item.desc.Outpoint, err)
		}

		return nil
	}

	// Round-confirmed asset VTXO (no creating OOR tx): verify every piece
	// validates against the commitment lineage and carries the requested
	// asset reference and unit amount before leasing.
	paths := make([]*customanchor.ProofPath, 0, len(pieces))
	for pIdx, piece := range pieces {
		if piece.ProofPath == nil {
			return status.Errorf(invalidCode, "custom input %d "+
				"(%s): piece %d missing proof path", idx,
				item.desc.Outpoint, pIdx)
		}
		if err := piece.ProofPath.Validate(); err != nil {
			return status.Errorf(invalidCode, "custom input %d "+
				"(%s): piece %d invalid proof path: %v", idx,
				item.desc.Outpoint, pIdx, err)
		}
		paths = append(paths, piece.ProofPath)
	}

	summaries, err := customanchor.VerifyAnchorProofPaths(
		ctx, paths, verifier,
	)
	if err != nil {
		return status.Errorf(invalidCode, "custom input %d (%s): "+
			"verify asset proof paths: %v", idx, item.desc.Outpoint,
			err)
	}
	for pIdx, summary := range summaries {
		if !summary.AssetRef.Equivalent(parsedRef) {
			return status.Errorf(invalidCode, "custom input %d "+
				"(%s): piece %d holds %s, want %s", idx,
				item.desc.Outpoint, pIdx, summary.AssetRef,
				parsedRef)
		}
		if summary.Amount != pieces[pIdx].Amount {
			return status.Errorf(invalidCode, "custom input %d "+
				"(%s): piece %d proven amount %d does not "+
				"match %d", idx, item.desc.Outpoint, pIdx,
				summary.Amount, pieces[pIdx].Amount)
		}
	}

	return nil
}

// resolveCustomAssetOORInputs validates all explicit custom asset OOR inputs
// and returns the resolved entries plus their total asset unit amount.
func (r *RPCServer) resolveCustomAssetOORInputs(ctx context.Context,
	parsedRef tapsdk.AssetRef, currentOperatorKey *btcec.PublicKey,
	exitDelay uint32, customInputs []*waverpc.CustomOORInput) (
	[]resolvedCustomAssetInput, uint64, error) {

	clientKey := r.server.loadClientKeyDesc()
	resolved := make([]resolvedCustomAssetInput, 0, len(customInputs))
	var totalSelected uint64

	for i, ci := range customInputs {
		item, err := r.resolveCustomAssetOORInput(
			ctx, i, parsedRef, clientKey, currentOperatorKey,
			exitDelay, ci,
		)
		if err != nil {
			return nil, 0, err
		}
		if item.desc.TaprootAssetAmount > math.MaxUint64-totalSelected {
			return nil, 0, status.Errorf(codes.InvalidArgument,
				"custom input %d asset amount overflow", i)
		}
		totalSelected += item.desc.TaprootAssetAmount
		resolved = append(resolved, item)
	}

	return resolved, totalSelected, nil
}

// resolveCustomAssetOORInput validates one explicit CustomOORInput against the
// requested asset, operator policy invariants, composed output script, spend
// path binding, canonical leaf tx-context, and any locally stored VTXO record.
func (r *RPCServer) resolveCustomAssetOORInput(ctx context.Context, idx int,
	parsedRef tapsdk.AssetRef, clientKey keychain.KeyDescriptor,
	currentOperatorKey *btcec.PublicKey, exitDelay uint32,
	ci *waverpc.CustomOORInput) (resolvedCustomAssetInput, error) {

	if ci == nil {
		return resolvedCustomAssetInput{}, status.Errorf(
			codes.InvalidArgument, "custom input %d is nil", idx)
	}
	if ci.GetPreserveSourceOwners() {
		return resolvedCustomAssetInput{}, status.Errorf(
			codes.InvalidArgument, "custom input %d: "+
				"preserve_source_owners is not supported for "+
				"SendAssetOOR", idx)
	}
	if len(ci.GetPayoutSignatures()) > 0 {
		msg := "custom input %d: payout_signatures are not supported " +
			"for SendAssetOOR"

		return resolvedCustomAssetInput{}, status.Errorf(
			codes.InvalidArgument, msg, idx)
	}
	if len(ci.GetExternalSignatures()) > 0 {
		msg := "custom input %d: external_signatures are not " +
			"supported for SendAssetOOR"

		return resolvedCustomAssetInput{}, status.Errorf(
			codes.InvalidArgument, msg, idx)
	}

	outpoint, err := parseOutpointString(ci.GetOutpoint())
	if err != nil {
		return resolvedCustomAssetInput{}, status.Errorf(
			codes.InvalidArgument, "custom input %d: parse "+
				"outpoint %q: %v", idx, ci.GetOutpoint(), err)
	}

	template, compiled, err := parseCustomAssetPolicyTemplate(
		ci.GetVtxoPolicyTemplate(), currentOperatorKey,
	)
	if err != nil {
		return resolvedCustomAssetInput{}, status.Errorf(
			codes.InvalidArgument, "custom input %d (%s): %v", idx,
			outpoint, err)
	}

	if len(ci.GetSpendPath()) == 0 {
		return resolvedCustomAssetInput{}, status.Errorf(
			codes.InvalidArgument, "custom input %d (%s): "+
				"spend_path is required", idx, outpoint)
	}
	spendPath, err := arkscript.DecodeSpendPath(ci.GetSpendPath())
	if err != nil {
		return resolvedCustomAssetInput{}, status.Errorf(
			codes.InvalidArgument, "custom input %d (%s): decode "+
				"spend_path: %v", idx, outpoint, err)
	}
	if err := spendPath.Validate(); err != nil {
		return resolvedCustomAssetInput{}, status.Errorf(
			codes.InvalidArgument, "custom input %d (%s): invalid "+
				"spend_path: %v", idx, outpoint, err)
	}

	desc, inlinePkg, storedLive, err := r.mergeCustomAssetDescriptor(
		ctx, outpoint, parsedRef, clientKey, currentOperatorKey,
		exitDelay, ci,
	)
	if err != nil {
		return resolvedCustomAssetInput{}, err
	}

	composed, err := arkscript.ComposeWithSiblingRoot(
		compiled, *desc.TaprootAssetRoot,
	)
	if err != nil {
		msg := "custom input %d (%s): compose policy with " +
			"taproot_asset_root: %v"

		return resolvedCustomAssetInput{}, status.Errorf(
			codes.InvalidArgument, msg, idx, outpoint, err)
	}
	expectedPkScript, err := composed.PkScript()
	if err != nil {
		return resolvedCustomAssetInput{}, status.Errorf(
			codes.InvalidArgument, "custom input %d (%s): derive "+
				"composed pk_script: %v", idx, outpoint, err)
	}
	if !bytes.Equal(expectedPkScript, desc.PkScript) {
		return resolvedCustomAssetInput{}, status.Errorf(
			codes.InvalidArgument, "custom input %d (%s): policy "+
				"template and taproot_asset_root do not match "+
				"pk_script", idx, outpoint)
	}
	if err := spendPath.VerifyBindsToPkScript(desc.PkScript); err != nil {
		msg := "custom input %d (%s): spend_path does not bind to " +
			"pk_script: %v"

		return resolvedCustomAssetInput{}, status.Errorf(
			codes.InvalidArgument, msg, idx, outpoint, err)
	}
	matchedLeaf, isHashLockClaim, err := validateCustomSpendPathContext(
		template, composed, spendPath,
	)
	if err != nil {
		return resolvedCustomAssetInput{}, status.Errorf(
			codes.InvalidArgument, "custom input %d (%s): %v", idx,
			outpoint, err)
	}
	if arkscript.ExtractCSVDelay(matchedLeaf) > 0 {
		return resolvedCustomAssetInput{}, status.Errorf(
			codes.InvalidArgument, "custom input %d (%s): CSV "+
				"leaves are not supported by SendAssetOOR", idx,
			outpoint)
	}

	checkpointOperatorKey := currentOperatorKey
	if checkpointOperatorKey == nil {
		checkpointOperatorKey = desc.OperatorKey
	}
	participantKey := desc.ClientKey.PubKey
	if participantKey == nil {
		participantKey = clientKey.PubKey
	}
	if participantKey == nil {
		msg := "custom input %d (%s): wallet identity key is not " +
			"initialized"

		return resolvedCustomAssetInput{}, status.Errorf(
			codes.FailedPrecondition, msg, idx, outpoint)
	}

	ownerLeaf, ownerLeafPolicy, err := findSettlementOwnerLeaf(
		template, participantKey, checkpointOperatorKey,
		ci.GetSpendPath(),
	)
	if err != nil {
		return resolvedCustomAssetInput{}, status.Errorf(
			codes.InvalidArgument, "custom input %d (%s): derive "+
				"settlement owner leaf: %v", idx, outpoint, err)
	}
	if len(ownerLeaf) == 0 && len(ownerLeafPolicy) == 0 {
		msg := "custom input %d (%s): chosen spend_path leaf must " +
			"be a 2-of-2 local wallet and operator leaf"

		return resolvedCustomAssetInput{}, status.Errorf(
			codes.InvalidArgument, msg, idx, outpoint)
	}

	transferInput := oor.TransferInput{
		VTXO:               desc,
		VTXOPolicyTemplate: bytes.Clone(ci.GetVtxoPolicyTemplate()),
		OwnerLeafScript:    ownerLeaf,
		OwnerLeafPolicy:    ownerLeafPolicy,
		CustomSpend:        spendPath,
	}
	if err := transferInput.Validate(); err != nil {
		return resolvedCustomAssetInput{}, status.Errorf(
			codes.InvalidArgument, "custom input %d (%s): %v", idx,
			outpoint, err)
	}

	return resolvedCustomAssetInput{
		desc:              desc,
		transferInput:     transferInput,
		inlinePackage:     inlinePkg,
		storedLive:        storedLive,
		isHashLockClaim:   isHashLockClaim,
		minRefundLocktime: minPolicyHeightLocktime(template),
	}, nil
}

// validateCustomSpendPathContext verifies that the caller's decoded SpendPath
// matches a real leaf in template, carries the exact canonical BIP 341 control
// block (including output-key Y-parity), locktime, and sequence derived from
// that leaf's AST node, and satisfies any SHA256 hashlock predicate before
// leasing a carrier float.
func validateCustomSpendPathContext(template *arkscript.PolicyTemplate,
	composed *arkscript.ComposedPolicy, spendPath *arkscript.SpendPath) (
	arkscript.Node, bool, error) {

	if spendPath == nil || spendPath.SpendInfo == nil {
		return nil, false, fmt.Errorf("spend_path spend info is " +
			"required")
	}

	for _, leaf := range template.Leaves {
		expected, err := composed.SpendPathForNode(
			leaf.Node, spendPath.Conditions,
		)
		if err != nil || expected.SpendInfo == nil {
			continue
		}
		if !bytes.Equal(
			expected.SpendInfo.WitnessScript,
			spendPath.SpendInfo.WitnessScript,
		) {

			continue
		}
		if !bytes.Equal(
			expected.SpendInfo.ControlBlock,
			spendPath.SpendInfo.ControlBlock,
		) {
			return nil, false, fmt.Errorf("spend_path control " +
				"block does not match composed Taproot " +
				"commitment")
		}
		if spendPath.RequiredLockTime != expected.RequiredLockTime {
			return nil, false, fmt.Errorf("spend_path "+
				"required_lock_time %d does not match leaf "+
				"locktime %d", spendPath.RequiredLockTime,
				expected.RequiredLockTime)
		}
		if spendPath.RequiredSequence != expected.RequiredSequence {
			return nil, false, fmt.Errorf("spend_path "+
				"required_sequence %#x does not match leaf "+
				"sequence %#x", spendPath.RequiredSequence,
				expected.RequiredSequence)
		}
		hasHashLock, err := validateCustomLeafHashLock(
			leaf.Node, spendPath.Conditions,
		)
		if err != nil {
			return nil, false, err
		}

		return leaf.Node, hasHashLock, nil
	}

	return nil, false, fmt.Errorf("spend_path leaf script not found in " +
		"policy_template")
}

// validateCustomLeafHashLock checks any canonical SHA256 preimage predicates
// in node against the caller's witness conditions so missing or wrong
// preimages are rejected before leasing a carrier float.
func validateCustomLeafHashLock(node arkscript.Node,
	conditions [][]byte) (bool, error) {

	var hashes [][]byte
	for cur := node; cur != nil; {
		switch n := cur.(type) {
		case *arkscript.Condition:
			if h, ok := parseSHA256HashLockPredicate(
				n.Predicate,
			); ok {

				hashes = append(hashes, h)
			}
			cur = n.Inner

		case *arkscript.CSV:
			cur = n.Inner

		default:
			cur = nil
		}
	}
	if len(hashes) == 0 {
		return false, nil
	}
	if len(conditions) < len(hashes) {
		return true, fmt.Errorf("spend_path requires %d preimage "+
			"condition(s), got %d", len(hashes), len(conditions))
	}

	for i, wantHash := range hashes {
		preimage := conditions[i]
		if len(preimage) != sha256.Size {
			return true, fmt.Errorf("spend_path preimage %d must "+
				"be %d bytes, got %d", i, sha256.Size,
				len(preimage))
		}
		got := sha256.Sum256(preimage)
		if !bytes.Equal(got[:], wantHash) {
			return true, fmt.Errorf("spend_path preimage %d does "+
				"not match leaf hashlock", i)
		}
	}

	return true, nil
}

// parseSHA256HashLockPredicate extracts the 32-byte hash from arkscript's
// canonical OP_SIZE 32 OP_EQUALVERIFY OP_SHA256 <32-byte hash> OP_EQUALVERIFY
// predicate.
func parseSHA256HashLockPredicate(pred []byte) ([]byte, bool) {
	const sha256PredicateLen = 39
	if len(pred) != sha256PredicateLen {
		return nil, false
	}
	if pred[0] != txscript.OP_SIZE ||
		pred[1] != txscript.OP_DATA_1 ||
		pred[2] != sha256.Size ||
		pred[3] != txscript.OP_EQUALVERIFY ||
		pred[4] != txscript.OP_SHA256 ||
		pred[5] != txscript.OP_DATA_32 ||
		pred[38] != txscript.OP_EQUALVERIFY {
		return nil, false
	}

	return pred[6:38], true
}

// minPolicyHeightLocktime returns the smallest non-zero block-height CLTV
// locktime across all leaves of template, or 0 if none exists.
func minPolicyHeightLocktime(template *arkscript.PolicyTemplate) uint32 {
	var minHeight uint32
	for _, leaf := range template.Leaves {
		lt := arkscript.ExtractAbsoluteLockTime(leaf.Node)
		if lt == 0 || lt >= txscript.LockTimeThreshold {
			continue
		}
		if minHeight == 0 || lt < minHeight {
			minHeight = lt
		}
	}

	return minHeight
}

// requireCustomClaimsBeforeRefundLocktime refuses hashlock claims once a
// policy's CLTV refund locktime has already been reached on chain so a claim
// does not reveal its preimage while the counterparty and operator can already
// take the refund path.
func (r *RPCServer) requireCustomClaimsBeforeRefundLocktime(ctx context.Context,
	resolved []resolvedCustomAssetInput) error {

	var activeClaims []resolvedCustomAssetInput
	for _, item := range resolved {
		if item.isHashLockClaim && item.minRefundLocktime > 0 {
			activeClaims = append(activeClaims, item)
		}
	}
	if len(activeClaims) == 0 || r.server.chainBackend == nil {
		return nil
	}

	tipHeight, _, err := r.server.chainBackend.BestBlock(ctx)
	if err != nil {
		return status.Errorf(codes.Unavailable, "query chain tip for "+
			"claim locktime check: %v", err)
	}
	if tipHeight < 0 {
		return status.Errorf(codes.Internal, "invalid chain tip "+
			"height %d", tipHeight)
	}

	for _, item := range activeClaims {
		if uint32(tipHeight) >= item.minRefundLocktime {
			msg := "custom input %s: claim leaf rejected " +
				"because refund locktime %d has been reached " +
				"at height %d"

			return status.Errorf(codes.FailedPrecondition, msg,
				item.desc.Outpoint, item.minRefundLocktime,
				tipHeight)
		}
	}

	return nil
}

// parseCustomAssetPolicyTemplate decodes, compiles, and validates a custom
// input's uncomposed arkscript policy template against Ark invariants.
func parseCustomAssetPolicyTemplate(rawPolicy []byte,
	operatorKey *btcec.PublicKey) (*arkscript.PolicyTemplate,
	*arkscript.CompiledPolicy, error) {

	if len(rawPolicy) == 0 {
		return nil, nil, fmt.Errorf("vtxo_policy_template is required")
	}

	template, err := arkscript.DecodePolicyTemplate(rawPolicy)
	if err != nil {
		return nil, nil, fmt.Errorf("decode vtxo_policy_template: %w",
			err)
	}
	compiled, err := template.Compile()
	if err != nil {
		return nil, nil, fmt.Errorf("compile vtxo_policy_template: %w",
			err)
	}

	nodes := make([]arkscript.Node, len(template.Leaves))
	for i, leaf := range template.Leaves {
		nodes[i] = leaf.Node
	}
	if err := arkscript.ValidatePolicy(
		nodes, arkscript.PolicyValidationOpts{
			OperatorKey: operatorKey,
		},
	); err != nil {
		return nil, nil, fmt.Errorf("policy violates Ark "+
			"invariants: %w", err)
	}

	return template, compiled, nil
}

// mergeCustomAssetDescriptor merges inline CustomOORInput funding and Taproot
// Asset fields with any locally persisted VTXO descriptor. Locally stored rows
// must be in VTXOStatusLive (rejecting Spent, Spending, Forfeited, Expired,
// and armed/active UnilateralExit recovery targets) so SendAssetOOR never
// double-spends or wedges VTXO actor completion.
func (r *RPCServer) mergeCustomAssetDescriptor(ctx context.Context,
	outpoint wire.OutPoint, parsedRef tapsdk.AssetRef,
	clientKey keychain.KeyDescriptor, currentOperatorKey *btcec.PublicKey,
	exitDelay uint32, ci *waverpc.CustomOORInput) (*vtxo.Descriptor, bool,
	bool, error) {

	if ci.GetAmountSat() < 0 {
		return nil, false, false, status.Errorf(codes.InvalidArgument,
			"custom input %s: amount_sat must not be negative",
			outpoint)
	}
	if (ci.GetAmountSat() > 0) != (len(ci.GetPkScript()) > 0) {
		return nil, false, false, status.Errorf(codes.InvalidArgument,
			"custom input %s: amount_sat and pk_script must be "+
				"set together", outpoint)
	}

	var stored *vtxo.Descriptor
	if r.server.vtxoStore != nil {
		var lookupErr error
		stored, lookupErr = r.server.vtxoStore.GetVTXO(ctx, outpoint)
		if lookupErr != nil &&
			!errors.Is(lookupErr, vtxo.ErrVTXONotFound) {
			return nil, false, false, status.Errorf(codes.Internal,
				"look up custom asset VTXO %s: %v", outpoint,
				lookupErr)
		}
	}

	var (
		desc *vtxo.Descriptor
		err  error
	)
	if stored != nil {
		desc, err = mergeStoredCustomAssetDescriptor(
			outpoint, stored, clientKey, currentOperatorKey,
			exitDelay, ci,
		)
		if err != nil {
			return nil, false, false, err
		}
	} else {
		if ci.GetAmountSat() <= 0 || len(ci.GetPkScript()) == 0 {
			msg := "custom input %s: amount_sat and pk_script " +
				"are required when VTXO is not in the local " +
				"store"

			return nil, false, false, status.Errorf(
				codes.InvalidArgument, msg, outpoint)
		}

		desc = &vtxo.Descriptor{
			Outpoint: outpoint,
			Amount:   btcutil.Amount(ci.GetAmountSat()),
			PkScript: bytes.Clone(ci.GetPkScript()),
			PolicyTemplate: bytes.Clone(
				ci.GetVtxoPolicyTemplate(),
			),
			ClientKey:      clientKey,
			OperatorKey:    currentOperatorKey,
			RelativeExpiry: exitDelay,
		}
	}

	inlinePkg, err := reconcileCustomAssetMetadata(
		desc, stored, parsedRef, ci,
	)
	if err != nil {
		return nil, false, false, err
	}

	return desc, inlinePkg, stored != nil, nil
}

// mergeStoredCustomAssetDescriptor checks that a locally stored custom asset
// VTXO is Live and agrees with any caller-supplied funding fields, returning a
// defensive copy hydrated with fallback keys.
func mergeStoredCustomAssetDescriptor(outpoint wire.OutPoint,
	stored *vtxo.Descriptor, clientKey keychain.KeyDescriptor,
	currentOperatorKey *btcec.PublicKey, exitDelay uint32,
	ci *waverpc.CustomOORInput) (*vtxo.Descriptor, error) {

	if stored.Status != vtxo.VTXOStatusLive {
		return nil, status.Errorf(codes.FailedPrecondition, "custom "+
			"input %s is not spendable: status is %s", outpoint,
			stored.Status)
	}
	if stored.TaprootAssetRoot == nil || stored.TaprootAssetRef == "" ||
		stored.TaprootAssetAmount == 0 {
		return nil, status.Errorf(codes.FailedPrecondition, "custom "+
			"input %s is stored without Taproot Asset metadata",
			outpoint)
	}
	if ci.GetAmountSat() > 0 && int64(stored.Amount) != ci.GetAmountSat() {
		return nil, status.Errorf(codes.InvalidArgument, "custom "+
			"input %s: amount_sat differs from stored VTXO",
			outpoint)
	}
	if len(ci.GetPkScript()) > 0 &&
		!bytes.Equal(stored.PkScript, ci.GetPkScript()) {
		return nil, status.Errorf(codes.InvalidArgument, "custom "+
			"input %s: pk_script differs from stored VTXO",
			outpoint)
	}
	if len(stored.PolicyTemplate) > 0 &&
		!bytes.Equal(
			stored.PolicyTemplate, ci.GetVtxoPolicyTemplate(),
		) {
		return nil, status.Errorf(codes.InvalidArgument, "custom "+
			"input %s: vtxo_policy_template differs from "+
			"stored VTXO", outpoint)
	}

	copied := *stored
	copied.PkScript = bytes.Clone(stored.PkScript)
	copied.PolicyTemplate = bytes.Clone(ci.GetVtxoPolicyTemplate())
	if stored.TaprootAssetRoot != nil {
		rootCopy := *stored.TaprootAssetRoot
		copied.TaprootAssetRoot = &rootCopy
	}
	copied.TaprootAssetSealedPackage = bytes.Clone(
		stored.TaprootAssetSealedPackage,
	)
	if copied.ClientKey.PubKey == nil {
		copied.ClientKey = clientKey
	}
	if copied.OperatorKey == nil {
		copied.OperatorKey = currentOperatorKey
	}
	if copied.RelativeExpiry == 0 {
		copied.RelativeExpiry = exitDelay
	}

	return &copied, nil
}

// reconcileCustomAssetMetadata validates and applies optional inline Taproot
// Asset metadata and sealed package bytes onto desc, falling back to stored
// values when omitted and rejecting partial or conflicting fields.
func reconcileCustomAssetMetadata(desc, stored *vtxo.Descriptor,
	parsedRef tapsdk.AssetRef, ci *waverpc.CustomOORInput) (bool, error) {

	inlineRoot, err := parseOptionalTaprootAssetRoot(
		ci.GetTaprootAssetRoot(),
	)
	if err != nil {
		return false, err
	}
	inlineRefRaw := ci.GetTaprootAssetRef()
	inlineAmt := ci.GetTaprootAssetAmount()
	hasRoot := inlineRoot != nil
	hasRef := inlineRefRaw != ""
	hasAmt := inlineAmt != 0
	if (hasRoot || hasRef || hasAmt) && !(hasRoot && hasRef && hasAmt) {
		return false, status.Errorf(codes.InvalidArgument, "custom "+
			"input %s: taproot_asset_root, taproot_asset_ref, and "+
			"taproot_asset_amount must all be set together or "+
			"all omitted", desc.Outpoint)
	}

	if hasRoot {
		parsedInlineRef, err := tapsdk.ParseAssetRef(inlineRefRaw)
		if err != nil {
			msg := "custom input %s: invalid taproot_asset_ref: %v"

			return false, status.Errorf(codes.InvalidArgument, msg,
				desc.Outpoint, err)
		}
		if !parsedInlineRef.Equivalent(parsedRef) {
			msg := "custom input %s: taproot_asset_ref %s does " +
				"not match request asset_ref %s"

			return false, status.Errorf(codes.InvalidArgument, msg,
				desc.Outpoint, parsedInlineRef.String(),
				parsedRef.String())
		}
		if stored != nil && stored.TaprootAssetRoot != nil &&
			*stored.TaprootAssetRoot != *inlineRoot {
			return false, status.Errorf(codes.InvalidArgument,
				"custom input %s: taproot_asset_root differs "+
					"from stored VTXO", desc.Outpoint)
		}
		if stored != nil && stored.TaprootAssetRef != "" &&
			!assetRefsEquivalent(
				stored.TaprootAssetRef,
				parsedInlineRef.String(),
			) {
			return false, status.Errorf(codes.InvalidArgument,
				"custom input %s: taproot_asset_ref differs "+
					"from stored VTXO", desc.Outpoint)
		}
		if stored != nil && stored.TaprootAssetAmount != 0 &&
			stored.TaprootAssetAmount != inlineAmt {

			msg := "custom input %s: taproot_asset_amount " +
				"differs from stored VTXO"

			return false, status.Errorf(codes.InvalidArgument, msg,
				desc.Outpoint)
		}

		desc.TaprootAssetRoot = inlineRoot
		desc.TaprootAssetRef = parsedInlineRef.String()
		desc.TaprootAssetAmount = inlineAmt
	} else {
		if desc.TaprootAssetRoot == nil || desc.TaprootAssetRef == "" ||
			desc.TaprootAssetAmount == 0 {

			msg := "custom input %s: missing Taproot Asset " +
				"metadata (taproot_asset_root, " +
				"taproot_asset_ref, taproot_asset_amount)"

			return false, status.Errorf(codes.InvalidArgument, msg,
				desc.Outpoint)
		}
		if !assetRefsEquivalent(
			desc.TaprootAssetRef, parsedRef.String(),
		) {
			return false, status.Errorf(codes.InvalidArgument,
				"custom input %s: stored taproot_asset_ref %s "+
					"does not match request asset_ref %s",
				desc.Outpoint, desc.TaprootAssetRef,
				parsedRef.String())
		}
	}

	inlinePkgBytes := ci.GetTaprootAssetSealedPackage()
	if len(inlinePkgBytes) > 0 {
		if stored != nil && len(stored.TaprootAssetSealedPackage) > 0 &&
			!bytes.Equal(
				stored.TaprootAssetSealedPackage,
				inlinePkgBytes,
			) {

			msg := "custom input %s: " +
				"taproot_asset_sealed_package differs from " +
				"stored VTXO"

			return false, status.Errorf(codes.InvalidArgument, msg,
				desc.Outpoint)
		}
		desc.TaprootAssetSealedPackage = bytes.Clone(inlinePkgBytes)

		return true, nil
	}

	if len(desc.TaprootAssetSealedPackage) == 0 {
		return false, status.Errorf(codes.InvalidArgument, "custom "+
			"input %s: missing taproot_asset_sealed_package",
			desc.Outpoint)
	}

	return false, nil
}

// buildCustomAssetInputProofVerifier resolves the authenticated commitment
// lineage and OOR package chain for a custom asset input and constructs its
// ConfirmedProofVerifier. It checks:
//  1. Locally stored descriptor lineage / OOR unroll packages.
//  2. Local OOR packages keyed by session ID (desc.Outpoint.Hash) anchored to
//     locally stored root VTXO descriptors (for sender-authored vHTLCs).
//  3. Authenticated indexer lookup by composed Taproot script scope (for
//     foreign vHTLCs such as a receiver claiming an in-Ark swap).
//
// Returns FailedPrecondition when none of those sources can authenticate the
// input.
func (r *RPCServer) buildCustomAssetInputProofVerifier(ctx context.Context,
	desc *vtxo.Descriptor) (*customAssetInputEvidence,
	customanchor.ConfirmedProofVerifier, tapassets.ProofChainVerifier,
	error) {

	evidence, err := r.resolveCustomAssetInputEvidence(ctx, desc)
	if err != nil {
		return nil, nil, nil, err
	}

	chainVerifier, err := tapassets.NewLocalProofChainVerifier(
		r.server.assetClient,
	)
	if err != nil {
		return nil, nil, nil, status.Errorf(codes.Internal, "create "+
			"proof chain verifier: %v", err)
	}

	verifier, err := tapassets.NewOORProofVerifier(
		chainVerifier, evidence.lineage, evidence.packages,
	)
	if err != nil {
		return nil, nil, nil, status.Errorf(codes.Internal, "build "+
			"proof verifier for custom asset VTXO %s: %v",
			desc.Outpoint, err)
	}

	return evidence, verifier, chainVerifier, nil
}

// resolveCustomAssetInputEvidence collects the commitment lineage and OOR
// package chain needed to verify desc.
func (r *RPCServer) resolveCustomAssetInputEvidence(ctx context.Context,
	desc *vtxo.Descriptor) (*customAssetInputEvidence, error) {

	// Path 1: stored descriptor already carries round lineage or OOR depth.
	lineage := lineageAnchorsFromAncestry(desc.Ancestry)
	if len(lineage) > 0 || desc.ChainDepth > 0 {
		var packages []tapassets.OORPackageTxs
		if desc.ChainDepth > 0 {
			pkgStore := r.newLocalOORArtifactStore()
			if pkgStore == nil {
				msg := "OOR artifact store not initialized " +
					"for OOR asset VTXO %s"

				return nil, status.Errorf(codes.Internal, msg,
					desc.Outpoint)
			}
			resolved, err := pkgStore.ResolveUnrollPackages(
				ctx, desc.Outpoint,
			)
			if err != nil {
				return nil, status.Errorf(codes.Internal,
					"resolve OOR packages for %s: %v",
					desc.Outpoint, err)
			}
			packages, err = oorPackageTxsFromBundles(
				resolved.Packages,
			)
			if err != nil {
				return nil, status.Errorf(codes.Internal, "%v",
					err)
			}
		}

		return buildEvidenceFromPackages(
			desc.Outpoint, lineage, packages,
		), nil
	}

	// Path 2: inline input created by a local OOR session (e.g., sender
	// refunding a vHTLC not stored in vtxoStore).
	if evidence, ok, err := r.resolveLocalInlineOOREvidence(
		ctx, desc.Outpoint,
	); err != nil {
		return nil, err
	} else if ok {
		return evidence, nil
	}

	// Path 3: foreign inline input (e.g., receiver claiming an in-Ark
	// asset vHTLC funded by a counterparty). Fetch signed ancestry and OOR
	// packages from the indexer under the composed Taproot policy scope.
	if evidence, ok, err := r.resolveIndexedInlineOOREvidence(
		ctx, desc,
	); err != nil {
		return nil, err
	} else if ok {
		return evidence, nil
	}

	return nil, status.Errorf(codes.FailedPrecondition, "custom asset "+
		"VTXO %s has no local commitment lineage or OOR package",
		desc.Outpoint)
}

// resolveLocalInlineOOREvidence resolves commitment lineage and OOR packages
// for an inline outpoint whose creating OOR package is stored locally by
// session ID (outpoint.Hash), walking ancestor packages back to locally known
// root VTXO descriptors.
func (r *RPCServer) resolveLocalInlineOOREvidence(ctx context.Context,
	outpoint wire.OutPoint) (*customAssetInputEvidence, bool, error) {

	pkgStore := r.newLocalOORArtifactStore()
	if pkgStore == nil || r.server.vtxoStore == nil {
		return nil, false, nil
	}

	targetPkg, err := pkgStore.GetPackage(ctx, outpoint.Hash)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, status.Errorf(codes.Internal, "load local "+
			"OOR package %s: %v", outpoint.Hash, err)
	}

	var (
		bundles  []*db.OORPackageBundle
		roots    []*vtxo.Descriptor
		seenPkg  = map[chainhash.Hash]struct{}{}
		seenRoot = map[wire.OutPoint]struct{}{}
	)

	var walk func(pkg *db.OORPackageBundle, depth int) error
	walk = func(pkg *db.OORPackageBundle, depth int) error {
		if pkg == nil || pkg.ArkPSBT == nil ||
			pkg.ArkPSBT.UnsignedTx == nil {
			return fmt.Errorf("incomplete local OOR package")
		}
		if depth > maxLocalOORPackageWalkDepth {
			return fmt.Errorf("local OOR package chain exceeds "+
				"depth limit %d", maxLocalOORPackageWalkDepth)
		}
		txid := pkg.ArkPSBT.UnsignedTx.TxHash()
		if _, visited := seenPkg[txid]; visited {
			return nil
		}
		seenPkg[txid] = struct{}{}

		for _, inOp := range channelruntime.RecoveryCheckpointInputs(
			pkg,
		) {
			rootDesc, getErr := r.server.vtxoStore.GetVTXO(
				ctx, inOp,
			)
			if getErr == nil && rootDesc != nil {
				if _, seen := seenRoot[inOp]; !seen {
					seenRoot[inOp] = struct{}{}
					roots = append(roots, rootDesc)
				}
				if err := appendResolvedAncestorBundles(
					ctx, pkgStore, inOp, rootDesc, seenPkg,
					&bundles,
				); err != nil {
					return err
				}

				continue
			}
			if getErr != nil &&
				!errors.Is(getErr, vtxo.ErrVTXONotFound) &&
				!errors.Is(getErr, sql.ErrNoRows) {
				return fmt.Errorf("load root VTXO %s: %w", inOp,
					getErr)
			}

			parentPkg, parentErr := pkgStore.GetPackage(
				ctx, inOp.Hash,
			)
			if errors.Is(parentErr, sql.ErrNoRows) {
				// Counterparty or float inputs may not be in
				// the local VTXO store; continue collecting
				// the wallet's own root ancestry.
				continue
			}
			if parentErr != nil {
				return fmt.Errorf("load parent OOR package "+
					"%s: %w", inOp.Hash, parentErr)
			}
			if err := walk(parentPkg, depth+1); err != nil {
				return err
			}
		}

		bundles = append(bundles, pkg)

		return nil
	}

	if err := walk(targetPkg, 0); err != nil {
		return nil, false, status.Errorf(codes.Internal, "resolve "+
			"local OOR lineage for %s: %v", outpoint, err)
	}
	if len(roots) == 0 {
		return nil, false, nil
	}

	ancestry, err := channelruntime.RecoveryAncestry(roots)
	if err != nil {
		return nil, false, status.Errorf(codes.Internal, "derive root "+
			"ancestry for %s: %v", outpoint, err)
	}
	lineage := lineageAnchorsFromAncestry(ancestry)
	if len(lineage) == 0 {
		return nil, false, nil
	}

	packages, err := oorPackageTxsFromBundles(bundles)
	if err != nil {
		return nil, false, status.Errorf(codes.Internal, "%v", err)
	}

	return buildEvidenceFromPackages(outpoint, lineage, packages),
		true, nil
}

// appendResolvedAncestorBundles appends any unroll ancestor packages for an
// OOR-derived root descriptor without duplicating already-collected sessions.
func appendResolvedAncestorBundles(ctx context.Context,
	pkgStore *db.OORArtifactPersistenceStore, inOp wire.OutPoint,
	rootDesc *vtxo.Descriptor, seenPkg map[chainhash.Hash]struct{},
	bundles *[]*db.OORPackageBundle) error {

	if rootDesc.ChainDepth == 0 {
		return nil
	}

	resolved, err := pkgStore.ResolveUnrollPackages(ctx, inOp)
	if errors.Is(err, types.ErrOORBindingOutpointNotFound) ||
		errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("resolve ancestor packages for %s: %w", inOp,
			err)
	}
	if resolved == nil {
		return nil
	}

	for _, anc := range resolved.Packages {
		if anc == nil || anc.ArkPSBT == nil ||
			anc.ArkPSBT.UnsignedTx == nil {

			continue
		}
		ancID := anc.ArkPSBT.UnsignedTx.TxHash()
		if _, ok := seenPkg[ancID]; ok {
			continue
		}
		seenPkg[ancID] = struct{}{}
		*bundles = append(*bundles, anc)
	}

	return nil
}

// resolveIndexedInlineOOREvidence fetches authenticated round ancestry and OOR
// packages for an inline custom asset VTXO from the indexer using the local
// wallet's composed Taproot policy scope proof.
func (r *RPCServer) resolveIndexedInlineOOREvidence(ctx context.Context,
	desc *vtxo.Descriptor) (*customAssetInputEvidence, bool, error) {

	if r.server.indexer == nil {
		return nil, false, nil
	}

	factory, err := r.server.indexerProofSignerFactory()
	if err != nil {
		return nil, false, status.Errorf(codes.Internal, "build "+
			"indexer proof signer: %v", err)
	}
	idxClient := r.server.indexer.WithSigner(
		factory(
			r.server.loadClientKeyDesc(),
		),
	)

	var (
		cursor    []byte
		scanned   uint64
		candidate *arkrpc.VTXO
	)
	for candidate == nil {
		resp, err := idxClient.ListVTXOsByScriptsTaproot(
			ctx,
			[]indexer.TaprootScriptScope{{
				PkScript:         desc.PkScript,
				PolicyTemplate:   desc.PolicyTemplate,
				TaprootAssetRoot: desc.TaprootAssetRoot,
			}},
			cursor, vtxo.DefaultIncomingAncestryIndexPageSize, nil,
		)
		if err != nil {
			return nil, false, status.Errorf(codes.Unavailable,
				"query indexer for custom asset VTXO %s: %v",
				desc.Outpoint, err)
		}

		page := vtxo.FlattenListVTXOsByScriptsResponse(resp)
		for _, item := range page {
			scanned++
			if scanned > vtxo.DefaultIncomingAncestryMaxScan {
				msg := "indexer scan limit exceeded for " +
					"custom asset VTXO %s"

				return nil, false, status.Errorf(
					codes.FailedPrecondition, msg,
					desc.Outpoint)
			}
			op, ok := indexerVTXOOutpoint(item)
			if ok && op == desc.Outpoint {
				candidate = item

				break
			}
		}
		if candidate != nil {
			break
		}

		next := resp.GetNextCursor()
		if len(page) == 0 || len(next) == 0 ||
			bytes.Equal(next, cursor) {
			return nil, false, nil
		}
		if scanned >= vtxo.DefaultIncomingAncestryMaxScan {
			return nil, false, status.Errorf(
				codes.FailedPrecondition, "indexer scan limit "+
					"exceeded for custom asset VTXO %s",
				desc.Outpoint)
		}
		if err := indexerlimits.ValidateVTXOsByScriptsCursor(
			next,
		); err != nil {
			return nil, false, status.Errorf(codes.Internal,
				"invalid indexer cursor for %s: %v",
				desc.Outpoint, err)
		}
		cursor = bytes.Clone(next)
	}

	if candidate.GetStatus() != arkrpc.VTXOStatus_VTXO_STATUS_LIVE ||
		len(candidate.GetSpentByTxid()) > 0 {

		msg := "custom asset VTXO %s is not live on indexer (status=%s)"

		return nil, false, status.Errorf(codes.FailedPrecondition, msg,
			desc.Outpoint, candidate.GetStatus())
	}
	if btcutil.Amount(candidate.GetValueSat()) != desc.Amount {
		return nil, false, status.Errorf(codes.FailedPrecondition,
			"custom asset VTXO %s amount_sat %d does not match "+
				"indexed value %d", desc.Outpoint, desc.Amount,
			candidate.GetValueSat())
	}
	if !bytes.Equal(candidate.GetPkScript(), desc.PkScript) {
		return nil, false, status.Errorf(codes.FailedPrecondition,
			"custom asset VTXO %s pk_script does not match "+
				"indexed output", desc.Outpoint)
	}
	if len(candidate.GetTaprootAssetRoot()) > 0 &&
		!bytes.Equal(
			candidate.GetTaprootAssetRoot(),
			desc.TaprootAssetRoot[:],
		) {
		return nil, false, status.Errorf(codes.FailedPrecondition,
			"custom asset VTXO %s taproot_asset_root does not "+
				"match indexed VTXO", desc.Outpoint)
	}

	meta, err := customRefreshMetadataFromRPC(candidate)
	if err != nil {
		return nil, false, status.Errorf(codes.FailedPrecondition,
			"decode indexed ancestry for custom asset VTXO %s: %v",
			desc.Outpoint, err)
	}
	if r.server.expiryAuthenticator != nil {
		if _, err := r.server.expiryAuthenticator(
			ctx, meta.Ancestry,
		); err != nil {

			msg := "authenticate indexed ancestry for custom " +
				"asset VTXO %s: %v"

			return nil, false, status.Errorf(
				codes.FailedPrecondition, msg, desc.Outpoint,
				err)
		}
	}
	lineage := lineageAnchorsFromAncestry(meta.Ancestry)
	if len(lineage) == 0 {
		return nil, false, nil
	}

	packages, err := oorPackageTxsFromRPC(candidate.GetAncestryPackages())
	if err != nil {
		return nil, false, status.Errorf(codes.FailedPrecondition,
			"decode indexed OOR packages for custom asset VTXO "+
				"%s: %v", desc.Outpoint, err)
	}

	return buildEvidenceFromPackages(
		desc.Outpoint, lineage, packages,
	), true, nil
}

// oorPackageTxsFromRPC extracts unsigned Ark and checkpoint transactions from
// indexer ancestry package messages.
func oorPackageTxsFromRPC(rpcPkgs []*arkrpc.OORSessionPackage) (
	[]tapassets.OORPackageTxs, error) {

	packages := make([]tapassets.OORPackageTxs, 0, len(rpcPkgs))
	for i, pkg := range rpcPkgs {
		arkPkt, err := psbtutil.Parse(pkg.GetArkPsbt())
		if err != nil {
			return nil, fmt.Errorf("parse indexed ark psbt %d: %w",
				i, err)
		}
		cpPackets := make(
			[]*psbt.Packet, 0,
			len(
				pkg.GetCheckpointPsbts(),
			),
		)
		for j, rawCP := range pkg.GetCheckpointPsbts() {
			cpPkt, err := psbtutil.Parse(rawCP)
			if err != nil {
				return nil, fmt.Errorf("parse indexed "+
					"checkpoint psbt %d/%d: %w", i, j, err)
			}
			cpPackets = append(cpPackets, cpPkt)
		}
		cpTxs, err := unsignedTxsFromPSBTs(cpPackets)
		if err != nil {
			return nil, err
		}
		packages = append(packages, tapassets.OORPackageTxs{
			ArkTx:         arkPkt.UnsignedTx,
			CheckpointTxs: cpTxs,
		})
	}

	return packages, nil
}

// buildEvidenceFromPackages splits a flat OOR package list into the creating
// package (matching targetOutpoint.Hash) and its ancestor packages while
// keeping the full package slice for tapassets.NewOORProofVerifier. When no
// OOR package creates targetOutpoint (round-created VTXO), it locates the
// creating leaf output and asset root from lineage so pre-lease verification
// still binds amount_sat, pk_script, and taproot_asset_root to the creating
// transaction.
func buildEvidenceFromPackages(targetOutpoint wire.OutPoint,
	lineage []tapassets.OORLineageAnchor,
	packages []tapassets.OORPackageTxs) *customAssetInputEvidence {

	ev := &customAssetInputEvidence{
		lineage:  lineage,
		packages: packages,
	}
	for _, pkg := range packages {
		if pkg.ArkTx != nil &&
			pkg.ArkTx.TxHash() == targetOutpoint.Hash {

			ev.creatingTx = pkg.ArkTx
			ev.creatingCheckpoints = pkg.CheckpointTxs

			continue
		}
		ev.ancestorPackages = append(ev.ancestorPackages, pkg)
	}

	if ev.creatingTx == nil {
		ev.creatingOutput, ev.creatingAssetRoot =
			findLineageCreatingOutput(targetOutpoint, lineage)
	}

	return ev
}

// findLineageCreatingOutput scans round tree leaves in lineage for the output
// created at targetOutpoint, returning its TxOut and Taproot Asset root if
// found.
func findLineageCreatingOutput(targetOutpoint wire.OutPoint,
	lineage []tapassets.OORLineageAnchor) (*wire.TxOut, []byte) {

	for _, anc := range lineage {
		if anc.TreePath == nil || anc.TreePath.Root == nil {
			continue
		}
		for leaf := range anc.TreePath.Root.LeavesIter() {
			txid, err := leaf.TXID()
			if err != nil || txid != targetOutpoint.Hash {
				continue
			}
			if int(targetOutpoint.Index) >= len(leaf.Outputs) {
				continue
			}

			return leaf.Outputs[targetOutpoint.Index],
				anc.TreePath.LeafAssetRoot(leaf.Input)
		}
	}

	return nil, nil
}

// transferInputOutpointStrings returns the outpoint strings of inputs in order.
func transferInputOutpointStrings(inputs []oor.TransferInput) []string {
	out := make([]string, 0, len(inputs))
	for i := range inputs {
		if inputs[i].VTXO == nil {
			continue
		}
		out = append(out, inputs[i].VTXO.Outpoint.String())
	}

	return out
}
