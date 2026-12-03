package tapassets

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/psbt/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	tapsdk "github.com/lightninglabs/tap-sdk"
	"github.com/lightninglabs/tap-sdk/customanchor"
	"github.com/lightninglabs/wavelength/lib/arkscript"
	oortx "github.com/lightninglabs/wavelength/lib/tx/oor"
	"github.com/lightninglabs/wavelength/lib/tx/psbtutil"
)

const (
	// MaxOORAssetInputs bounds the asset VTXOs one transfer merges. Every
	// new asset VTXO carries the proof history of each merged VTXO, so the
	// bound keeps those proofs small. It stays below MaxTransitionInputs,
	// since a transfer merges one piece per VTXO and issuance.
	MaxOORAssetInputs = 8

	// maxOORAssetOutputs bounds the new asset VTXOs of one transfer: a
	// recipient and the sender's asset change.
	maxOORAssetOutputs = 2

	// proofPathLevelOverhead is the encoded size tap-sdk counts for one
	// proof path level besides its proofs: a header and a checksum.
	proofPathLevelOverhead = 48

	// maxOOROrderingNonces bounds the key domains tried for an Ark
	// transaction whose asset outputs sort canonically.
	maxOOROrderingNonces = 64

	// maxOOROrderingRounds bounds the reorderings tried per key domain.
	maxOOROrderingRounds = 4
)

var (
	// ErrOOROrderingUnresolved means no tried key domain gave an Ark
	// transaction whose composed asset outputs sort into the order they
	// were committed in.
	ErrOOROrderingUnresolved = errors.New("asset OOR outputs do not " +
		"converge to a canonical order")

	// ErrOORProofLimit means the transfer would give a new asset VTXO a
	// proof path beyond tap-sdk's bounds: too many unconfirmed steps,
	// co-input paths nested too deep, or too many bytes.
	ErrOORProofLimit = errors.New("asset proofs exceed the bounds of an " +
		"OOR transfer")
)

// OORAssetInput is one asset VTXO an OOR transfer spends.
type OORAssetInput struct {
	// Checkpoint names the VTXO and its collaborative leaf, which the
	// checkpoint output commits to.
	Checkpoint oortx.CheckpointInput

	// Pieces are the VTXO's asset pieces, one per issuance, as
	// DecodeAssetVTXOClaimInputs reads them from the VTXO's sealed
	// package.
	Pieces []AssetVTXOClaimInput

	// Verifier verifies the pieces' proof paths.
	Verifier customanchor.ConfirmedProofVerifier

	// CustomSpend optionally supplies the non-standard spend path (e.g. a
	// composed vHTLC claim or timeout refund leaf) whose CLTV locktime and
	// CSV sequence constraints must be stamped onto the checkpoint and Ark
	// transactions before asset commitment.
	CustomSpend *arkscript.SpendPath
}

// OORAssetOutput is one asset VTXO an OOR transfer creates.
type OORAssetOutput struct {
	// PolicyTemplate is the encoded Ark policy of the new VTXO.
	PolicyTemplate []byte

	// Amount is the number of asset units the VTXO receives.
	Amount uint64

	// Value is the VTXO's Bitcoin carrier.
	Value btcutil.Amount
}

// OORTransferRequest describes the asset transitions of one OOR transfer.
type OORTransferRequest struct {
	// AssetRef names the asset the transfer moves.
	AssetRef tapsdk.AssetRef

	// Digest scopes the OP_TRUE script keys of the transfer's asset
	// outputs. Distinct transfers use distinct digests.
	Digest tapsdk.Hash

	// CheckpointPolicy is the operator's checkpoint policy.
	CheckpointPolicy arkscript.CheckpointPolicy

	// Inputs are the asset VTXOs the transfer spends, at most
	// MaxOORAssetInputs. The Ark transition merges their pieces of each
	// issuance.
	Inputs []OORAssetInput

	// Checkpoints are the transfer's checkpoint outputs that carry no
	// asset, such as a Bitcoin VTXO or a leased carrier.
	Checkpoints []oortx.CheckpointOutput

	// AssetOutputs are the asset VTXOs the transfer creates. Their
	// amounts consume the inputs' asset amount exactly.
	AssetOutputs []OORAssetOutput

	// Outputs are the transfer's outputs that carry no asset.
	Outputs []oortx.RecipientOutput
}

// OORTransfer is the asset side of one OOR transfer: the checkpoint and Ark
// transactions with their sealed asset transitions.
type OORTransfer struct {
	// Checkpoints are the checkpoint transactions of the asset inputs, in
	// request order. Their outputs commit to the asset, but their tap tree
	// metadata holds the checkpoint policy alone.
	Checkpoints []*oortx.CheckpointArtifact

	// CheckpointAssetRoots are the asset roots the checkpoint outputs
	// commit to, in request order. A checkpoint output pays to its policy
	// root and this root as siblings, so a spend of it composes its
	// control block with arkscript.ComposeWithSiblingRoot.
	CheckpointAssetRoots []chainhash.Hash

	// CheckpointPackages are the sealed checkpoint transitions, in request
	// order.
	CheckpointPackages [][]byte

	// Ark is the unsigned Ark transaction.
	Ark *psbt.Packet

	// ArkPackage is the sealed Ark transition. DecodeAssetVTXOClaimInputs
	// reads every new asset VTXO's pieces from it.
	ArkPackage []byte

	// Recipients are the Ark transaction's outputs before its anchor, asset
	// outputs with their asset.
	Recipients []oortx.RecipientOutput
}

// oorTransferDriver is the tap-sdk seam of an OOR transfer.
type oorTransferDriver interface {
	assetTreeDriver

	Preview(context.Context, *customanchor.Request,
		customanchor.ConfirmedProofVerifier) (
		[]outputCommitmentPreview,
		error,
	)
}

// BuildOORTransfer commits the asset transitions of an OOR transfer: one per
// asset input from its VTXO to its checkpoint output, then one from the
// checkpoint outputs to the new asset VTXOs, which merges the inputs' pieces
// of each issuance. The caller signs and submits the transactions, and keeps
// the result until the transfer settles.
func BuildOORTransfer(ctx context.Context, wallet *tapsdk.Wallet,
	req OORTransferRequest) (*OORTransfer, error) {

	return buildOORTransfer(ctx, &sdkDriver{wallet: wallet}, req)
}

func buildOORTransfer(ctx context.Context, driver oorTransferDriver,
	req OORTransferRequest) (*OORTransfer, error) {

	if err := req.validate(); err != nil {
		return nil, err
	}

	result := &OORTransfer{}
	checkpoints := make(
		[]oortx.CheckpointOutput, 0,
		len(req.Inputs)+len(req.Checkpoints),
	)
	txContexts := make(map[chainhash.Hash]oorTxContext, len(req.Inputs))
	var sources []*assetSpendSource
	for idx := range req.Inputs {
		checkpoint, err := commitOORCheckpoint(
			ctx, driver, req, &req.Inputs[idx],
		)
		if err != nil {
			return nil, fmt.Errorf("asset input %d checkpoint: %w",
				idx, err)
		}

		result.Checkpoints = append(
			result.Checkpoints, checkpoint.artifact,
		)
		result.CheckpointAssetRoots = append(
			result.CheckpointAssetRoots, checkpoint.assetRoot,
		)
		result.CheckpointPackages = append(
			result.CheckpointPackages, checkpoint.packageBytes,
		)
		checkpoints = append(checkpoints, checkpoint.output)
		if req.Inputs[idx].CustomSpend != nil {
			txContexts[checkpoint.output.Txid] =
				checkpoint.txContext
		}
		sources = append(sources, checkpoint.sources...)
	}
	checkpoints = append(checkpoints, req.Checkpoints...)
	if err := validateOORMerges(sources); err != nil {
		return nil, err
	}

	ark, err := commitOORArk(
		ctx, driver, req, checkpoints, txContexts, sources,
	)
	if err != nil {
		return nil, fmt.Errorf("asset Ark transition: %w", err)
	}
	result.Ark = ark.packet
	result.ArkPackage = ark.packageBytes
	result.Recipients = ark.recipients

	return result, nil
}

// validateOORCustomSpend verifies an optional custom spend path and confirms
// that it binds to the spent VTXO's pkScript before committing any asset state.
func validateOORCustomSpend(idx int, input *OORAssetInput) error {
	if input.CustomSpend == nil {
		return nil
	}
	if err := input.CustomSpend.Validate(); err != nil {
		return fmt.Errorf("asset input %d custom spend: %w", idx, err)
	}
	if input.Checkpoint.SpentVTXO.Output == nil {
		return fmt.Errorf("asset input %d custom spend requires spent "+
			"VTXO output", idx)
	}
	if err := input.CustomSpend.VerifyBindsToPkScript(
		input.Checkpoint.SpentVTXO.Output.PkScript,
	); err != nil {
		return fmt.Errorf("asset input %d custom spend does not bind "+
			"to spent VTXO pkScript: %w", idx, err)
	}

	return nil
}

// validate checks the request before anything is committed.
func (r *OORTransferRequest) validate() error {
	switch {
	case r.AssetRef == "":
		return fmt.Errorf("asset ref is required")

	case r.Digest == (tapsdk.Hash{}):
		return fmt.Errorf("transfer digest is required")

	case len(r.Inputs) == 0:
		return fmt.Errorf("asset inputs are required")

	case len(r.Inputs) > MaxOORAssetInputs:
		return fmt.Errorf("a transfer spends at most %d asset "+
			"VTXOs, got %d", MaxOORAssetInputs, len(r.Inputs))

	case len(r.AssetOutputs) == 0:
		return fmt.Errorf("asset outputs are required")

	case len(r.AssetOutputs) > maxOORAssetOutputs:
		return fmt.Errorf("a transfer creates at most %d asset "+
			"outputs, got %d", maxOORAssetOutputs,
			len(r.AssetOutputs))
	}

	var inputTotal uint64
	spent := make(map[wire.OutPoint]struct{}, len(r.Inputs))
	for idx := range r.Inputs {
		input := &r.Inputs[idx]
		vtxo := input.Checkpoint.SpentVTXO.Outpoint
		if _, ok := spent[vtxo]; ok {
			return fmt.Errorf("asset input %d spends %v twice", idx,
				vtxo)
		}
		spent[vtxo] = struct{}{}
		if input.Verifier == nil {
			return fmt.Errorf("asset input %d verifier is required",
				idx)
		}
		if err := validateOORCustomSpend(idx, input); err != nil {
			return err
		}
		if len(input.Pieces) == 0 {
			return fmt.Errorf("asset input %d holds no asset", idx)
		}
		if len(input.Pieces) > MaxTransitionInputs {
			return fmt.Errorf("%w: asset input %d holds %d pieces",
				ErrTooManyTransitionInputs, idx,
				len(input.Pieces))
		}
		for pieceIdx := range input.Pieces {
			piece := &input.Pieces[pieceIdx]
			if piece.Amount == 0 || piece.ProofPath == nil ||
				len(piece.OPTrueWitness) == 0 {
				return fmt.Errorf("asset input %d piece %d is "+
					"incomplete", idx, pieceIdx)
			}
			err := validateOORPathCapacity(piece.ProofPath)
			if err != nil {
				return fmt.Errorf("asset input %d piece %d: %w",
					idx, pieceIdx, err)
			}
			if piece.Amount > math.MaxUint64-inputTotal {
				return fmt.Errorf("asset input amount overflow")
			}
			inputTotal += piece.Amount
		}
	}

	var outputTotal uint64
	for idx := range r.AssetOutputs {
		output := &r.AssetOutputs[idx]
		switch {
		case output.Amount == 0:
			return fmt.Errorf("asset output %d amount must be "+
				"positive", idx)

		case output.Value <= 0:
			return fmt.Errorf("asset output %d carrier must be "+
				"positive", idx)

		case len(output.PolicyTemplate) == 0:
			return fmt.Errorf("asset output %d policy is required",
				idx)
		}
		if output.Amount > math.MaxUint64-outputTotal {
			return fmt.Errorf("asset output amount overflow")
		}
		outputTotal += output.Amount
	}
	if inputTotal != outputTotal {
		return fmt.Errorf("asset outputs hold %d units, inputs hold %d",
			outputTotal, inputTotal)
	}

	// The Ark transaction locates each output by value and script, so no
	// two outputs may share both. An asset output is located by its
	// uncomposed policy script.
	type outputKey struct {
		value  btcutil.Amount
		script string
	}
	seen := make(map[outputKey]struct{})
	addOutput := func(value btcutil.Amount, script []byte) error {
		key := outputKey{value: value, script: string(script)}
		if _, ok := seen[key]; ok {
			return fmt.Errorf("two outputs pay %d to one script",
				value)
		}
		seen[key] = struct{}{}

		return nil
	}
	for idx := range r.AssetOutputs {
		output := &r.AssetOutputs[idx]
		anchor, err := policyAnchor(output.PolicyTemplate)
		if err != nil {
			return fmt.Errorf("asset output %d: %w", idx, err)
		}
		err = addOutput(output.Value, anchor.UncomposedPkScript)
		if err != nil {
			return err
		}
	}
	for idx := range r.Outputs {
		output := &r.Outputs[idx]
		if output.Asset != nil {
			return fmt.Errorf("output %d carries an asset", idx)
		}
		if err := addOutput(output.Value, output.PkScript); err != nil {
			return err
		}
		if _, _, err := plainOutputTaprootMetadata(
			*output,
		); err != nil {
			return fmt.Errorf("output %d: %w", idx, err)
		}
	}

	return nil
}

// oorTxContext carries transaction-level locktime and input sequence
// constraints derived from a custom spend path.
type oorTxContext struct {
	lockTime uint32
	sequence uint32
}

// oorCustomSpendSequence returns the tx input sequence required by spendPath.
// CLTV paths require a non-final sequence even without an explicit CSV delay.
func oorCustomSpendSequence(spendPath *arkscript.SpendPath) uint32 {
	switch {
	case spendPath == nil:
		return wire.MaxTxInSequenceNum

	case spendPath.RequiredSequence != 0:
		return spendPath.RequiredSequence

	case spendPath.RequiredLockTime != 0:
		return wire.MaxTxInSequenceNum - 1

	default:
		return wire.MaxTxInSequenceNum
	}
}

// applyOORCustomSpendContext stamps a custom spend path's locktime and input
// sequence onto tx before asset commitment.
func applyOORCustomSpendContext(tx *wire.MsgTx,
	spendPath *arkscript.SpendPath) oorTxContext {

	if tx == nil || spendPath == nil {
		return oorTxContext{sequence: wire.MaxTxInSequenceNum}
	}

	if spendPath.RequiredLockTime != 0 {
		tx.LockTime = spendPath.RequiredLockTime
	}
	seq := oorCustomSpendSequence(spendPath)
	for i := range tx.TxIn {
		tx.TxIn[i].Sequence = seq
	}

	return oorTxContext{
		lockTime: spendPath.RequiredLockTime,
		sequence: seq,
	}
}

// applyOORArkTxContext mirrors per-checkpoint custom spend locktime and
// sequence constraints onto the Ark transaction after checkpoint sorting,
// rejecting incompatible mixed block-height and timestamp locktimes.
func applyOORArkTxContext(tx *wire.MsgTx,
	txContexts map[chainhash.Hash]oorTxContext) error {

	if tx == nil || len(txContexts) == 0 {
		return nil
	}

	var hasHeightLock, hasTimeLock bool
	for i := range tx.TxIn {
		meta, ok := txContexts[tx.TxIn[i].PreviousOutPoint.Hash]
		if !ok {
			continue
		}
		if meta.lockTime > 0 {
			if meta.lockTime >= txscript.LockTimeThreshold {
				hasTimeLock = true
			} else {
				hasHeightLock = true
			}
			if hasHeightLock && hasTimeLock {
				return fmt.Errorf("cannot mix block-height " +
					"and timestamp locktimes in one Ark " +
					"transaction")
			}
			if meta.lockTime > tx.LockTime {
				tx.LockTime = meta.lockTime
			}
		}
		tx.TxIn[i].Sequence = meta.sequence
	}

	return nil
}

// oorCheckpoint is one committed checkpoint transition.
type oorCheckpoint struct {
	artifact     *oortx.CheckpointArtifact
	output       oortx.CheckpointOutput
	assetRoot    chainhash.Hash
	packageBytes []byte
	sources      []*assetSpendSource
	txContext    oorTxContext
}

// commitOORCheckpoint moves an asset VTXO's pieces into its checkpoint output.
func commitOORCheckpoint(ctx context.Context, driver oorTransferDriver,
	req OORTransferRequest, input *OORAssetInput) (*oorCheckpoint, error) {

	template, err := oortx.BuildCheckpointPSBT(
		req.CheckpointPolicy, input.Checkpoint,
	)
	if err != nil {
		return nil, err
	}
	txCtx := applyOORCustomSpendContext(
		template.PSBT.UnsignedTx, input.CustomSpend,
	)
	tapscript, err := arkscript.CheckpointTapScript(
		req.CheckpointPolicy, template.OwnerLeafScript,
	)
	if err != nil {
		return nil, err
	}
	anchor, err := anchorPlan(&arkscript.ARKNUMSKey, tapscript.Leaves)
	if err != nil {
		return nil, err
	}

	vtxo := input.Checkpoint.SpentVTXO
	sources := make([]*assetSpendSource, len(input.Pieces))
	assetInputs := make([]customanchor.AssetInput, len(input.Pieces))
	var amount uint64
	for idx := range input.Pieces {
		piece := &input.Pieces[idx]
		sources[idx] = &assetSpendSource{
			proofPath: piece.ProofPath.Clone(),
			witness: customanchor.AssetWitnessPlan{
				Mode:  witnessCallerProvided,
				Stack: cloneByteSlices(piece.OPTrueWitness),
			},
			verifier:       input.Verifier,
			amount:         piece.Amount,
			anchorOutpoint: sdkOutpoint(vtxo.Outpoint),
		}
		assetInputs[idx], err = sources[idx].customInput(
			oorCheckpointInputID(idx), req.AssetRef,
		)
		if err != nil {
			return nil, err
		}
		amount += piece.Amount
	}

	anchorBytes, err := psbtutil.Serialize(template.PSBT)
	if err != nil {
		return nil, err
	}
	value := template.PSBT.UnsignedTx.TxOut[0].Value
	request := &customanchor.Request{
		Inputs: assetInputs,
		Outputs: []customanchor.AssetOutput{{
			ID:                oorCheckpointOutputID,
			AssetRef:          req.AssetRef,
			Amount:            amount,
			AnchorOutputIndex: 0,
			AnchorValueSat:    uint64(value),
			Script: opTrueScript(
				req.Digest, fmt.Sprintf("oor/checkpoint/%s",
					vtxo.Outpoint),
			),
			Anchor: anchor,
		}},
		AnchorPSBT:    anchorBytes,
		Funding:       callerFundedExact(),
		PassiveAssets: passiveReject(),
		LossPolicy:    lossReject(),
		SigningPlans:  callerSignedPlans(1),
	}

	committed, err := driver.Commit(ctx, request, &assetSourceVerifier{
		sources: sources,
	})
	if err != nil {
		return nil, err
	}

	specs := []oorOutputSpec{{
		index:       0,
		logicalID:   oorCheckpointOutputID,
		amount:      amount,
		value:       value,
		internalKey: &arkscript.ARKNUMSKey,
		leaves:      tapscript.Leaves,
	}}
	inputIDs := make([]string, len(sources))
	for idx := range sources {
		inputIDs[idx] = oorCheckpointInputID(idx)
	}
	committedTx, roots, err := validateOORCommit(
		committed, req.AssetRef, template.PSBT.UnsignedTx, sources,
		inputIDs, specs,
	)
	if err != nil {
		return nil, err
	}
	issuances := make(map[tapsdk.AssetID]struct{}, len(sources))
	for _, source := range sources {
		if _, ok := issuances[source.issuanceID]; ok {
			return nil, fmt.Errorf("asset VTXO holds two pieces " +
				"of one issuance")
		}
		issuances[source.issuanceID] = struct{}{}
	}

	artifact := *template
	artifact.PSBT, err = psbtutil.Parse(committed.anchorPSBT)
	if err != nil {
		return nil, err
	}
	artifact.PSBT.Inputs[0].WitnessUtxo = vtxo.Output
	artifact.PSBT.Outputs[0].TaprootTapTree = bytes.Clone(
		template.TapTreeEncoded,
	)
	output, err := artifact.ToCheckpointOutput()
	if err != nil {
		return nil, err
	}

	childSources, err := oorChildSources(
		sources, committed, committedTx, 0,
	)
	if err != nil {
		return nil, err
	}

	return &oorCheckpoint{
		artifact:     &artifact,
		output:       output,
		assetRoot:    roots[0],
		packageBytes: bytes.Clone(committed.packageBytes),
		sources:      childSources,
		txContext:    txCtx,
	}, nil
}

// oorArk is the committed Ark transition.
type oorArk struct {
	packet       *psbt.Packet
	packageBytes []byte
	recipients   []oortx.RecipientOutput
}

// oorArkOutput is one asset output of the Ark transaction.
type oorArkOutput struct {
	request     *OORAssetOutput
	routing     []byte
	internalKey *btcec.PublicKey
	leaves      []txscript.TapLeaf
}

// commitOORArk moves the checkpoint outputs' asset into the new asset VTXOs.
//
// The Ark transaction orders outputs by value and script, and an asset
// output's script commits to an asset root that depends on the output order
// through the split commitment. A key domain is therefore accepted only once
// the previewed scripts sort into the order they were previewed in.
func commitOORArk(ctx context.Context, driver oorTransferDriver,
	req OORTransferRequest, checkpoints []oortx.CheckpointOutput,
	txContexts map[chainhash.Hash]oorTxContext,
	sources []*assetSpendSource) (*oorArk, error) {

	outputs := make([]oorArkOutput, len(req.AssetOutputs))
	for idx := range req.AssetOutputs {
		output := &req.AssetOutputs[idx]
		anchor, err := policyAnchor(output.PolicyTemplate)
		if err != nil {
			return nil, fmt.Errorf("asset output %d: %w", idx, err)
		}
		outputs[idx] = oorArkOutput{
			request:     output,
			routing:     anchor.UncomposedPkScript,
			internalKey: anchor.InternalKey,
			leaves:      anchor.TapLeaves,
		}
	}

	assetInputs := make([]customanchor.AssetInput, len(sources))
	for idx := range sources {
		assetInput, err := sources[idx].customInput(
			oorArkInputID(idx), req.AssetRef,
		)
		if err != nil {
			return nil, err
		}
		assetInputs[idx] = assetInput
	}
	verifier := &assetSourceVerifier{sources: sources}

	for nonce := range maxOOROrderingNonces {
		scripts := make([][]byte, len(outputs))
		for idx := range outputs {
			scripts[idx] = outputs[idx].routing
		}

		for range maxOOROrderingRounds {
			plan, err := planOORArk(
				req, nonce, checkpoints, txContexts, outputs,
				scripts, assetInputs,
			)
			if err != nil {
				return nil, err
			}
			previews, err := driver.Preview(
				ctx, plan.request, verifier,
			)
			if err != nil {
				return nil, err
			}
			composed, err := plan.composedScripts(previews)
			if err != nil {
				return nil, err
			}
			if !sameScripts(composed, scripts) {
				scripts = composed
				continue
			}

			return commitPlannedOORArk(
				ctx, driver, req, plan, txContexts, sources,
				verifier,
			)
		}
	}

	return nil, ErrOOROrderingUnresolved
}

// oorArkPlan is one candidate Ark transition.
type oorArkPlan struct {
	request    *customanchor.Request
	template   *psbt.Packet
	recipients []oortx.RecipientOutput
	specs      []oorOutputSpec
	outputs    []oorArkOutput
}

// planOORArk lays out the Ark transaction with asset outputs sorted under the
// given scripts, and hands tap-sdk their uncomposed scripts.
func planOORArk(req OORTransferRequest, nonce int,
	checkpoints []oortx.CheckpointOutput,
	txContexts map[chainhash.Hash]oorTxContext, outputs []oorArkOutput,
	scripts [][]byte,
	assetInputs []customanchor.AssetInput) (*oorArkPlan, error) {

	recipients := make(
		[]oortx.RecipientOutput, 0, len(outputs)+len(req.Outputs),
	)
	for idx := range outputs {
		recipients = append(recipients, oortx.RecipientOutput{
			PkScript: bytes.Clone(scripts[idx]),
			Value:    outputs[idx].request.Value,
		})
	}
	recipients = append(recipients, req.Outputs...)

	template, err := oortx.BuildArkPSBT(checkpoints, recipients)
	if err != nil {
		return nil, err
	}
	if err := applyOORArkTxContext(
		template.UnsignedTx, txContexts,
	); err != nil {
		return nil, err
	}

	plan := &oorArkPlan{
		template:   template,
		recipients: oortx.CanonicalRecipientOutputs(recipients),
		outputs:    outputs,
	}
	assetOutputs := make([]customanchor.AssetOutput, len(outputs))
	for idx := range outputs {
		output := &outputs[idx]
		index, err := oortx.RecipientOutputIndex(
			recipients, recipients[idx],
		)
		if err != nil {
			return nil, fmt.Errorf("asset output %d: %w", idx, err)
		}
		template.UnsignedTx.TxOut[index].PkScript = bytes.Clone(
			output.routing,
		)

		anchor, err := anchorPlan(output.internalKey, output.leaves)
		if err != nil {
			return nil, fmt.Errorf("asset output %d: %w", idx, err)
		}
		logicalID := oorArkOutputID(idx)
		assetOutputs[idx] = customanchor.AssetOutput{
			ID:                logicalID,
			AssetRef:          req.AssetRef,
			Amount:            output.request.Amount,
			AnchorOutputIndex: index,
			AnchorValueSat:    uint64(output.request.Value),
			Script: opTrueScript(
				req.Digest, fmt.Sprintf("oor/ark/%d/%d", nonce,
					idx),
			),
			Anchor: anchor,
		}
		plan.specs = append(plan.specs, oorOutputSpec{
			index:       index,
			logicalID:   logicalID,
			amount:      output.request.Amount,
			value:       int64(output.request.Value),
			internalKey: output.internalKey,
			leaves:      output.leaves,
		})
	}

	// Populate BIP-371 Taproot internal key and tap tree on every plain
	// P2TR output so the asset engine can construct Taproot exclusion
	// proofs when committing the Ark transaction.
	for idx := range req.Outputs {
		plain := &req.Outputs[idx]
		internalKey, tapTree, err := plainOutputTaprootMetadata(*plain)
		if err != nil {
			return nil, fmt.Errorf("output %d: %w", idx, err)
		}
		if len(internalKey) == 0 {
			continue
		}

		index, err := oortx.RecipientOutputIndex(recipients, *plain)
		if err != nil {
			return nil, fmt.Errorf("output %d: %w", idx, err)
		}
		template.Outputs[index].TaprootInternalKey = internalKey
		template.Outputs[index].TaprootTapTree = tapTree
	}

	anchorBytes, err := psbtutil.Serialize(template)
	if err != nil {
		return nil, err
	}
	plan.request = &customanchor.Request{
		Inputs:        assetInputs,
		Outputs:       assetOutputs,
		AnchorPSBT:    anchorBytes,
		Funding:       callerFundedExact(),
		PassiveAssets: passiveReject(),
		LossPolicy:    lossReject(),
		SigningPlans: callerSignedPlans(
			len(template.UnsignedTx.TxIn),
		),
	}

	return plan, nil
}

// composedScripts returns the scripts the previewed roots give the asset
// outputs, in request order.
func (p *oorArkPlan) composedScripts(previews []outputCommitmentPreview) (
	[][]byte, error) {

	scripts := make([][]byte, len(p.specs))
	for idx := range p.specs {
		spec := &p.specs[idx]
		preview, err := previewedOutput(
			previews, spec.logicalID, spec.index,
		)
		if err != nil {
			return nil, err
		}
		scripts[idx], err = composedScript(
			spec.internalKey, preview.merkleRoot,
		)
		if err != nil {
			return nil, err
		}
	}

	return scripts, nil
}

// commitPlannedOORArk commits an Ark transition whose previewed scripts sort
// into its layout, and fills in the asset outputs.
func commitPlannedOORArk(ctx context.Context, driver oorTransferDriver,
	req OORTransferRequest, plan *oorArkPlan,
	txContexts map[chainhash.Hash]oorTxContext, sources []*assetSpendSource,
	verifier customanchor.ConfirmedProofVerifier) (*oorArk, error) {

	committed, err := driver.Commit(ctx, plan.request, verifier)
	if err != nil {
		return nil, err
	}

	inputIDs := make([]string, len(sources))
	for idx := range sources {
		inputIDs[idx] = oorArkInputID(idx)
	}
	committedTx, roots, err := validateOORCommit(
		committed, req.AssetRef, plan.template.UnsignedTx, sources,
		inputIDs, plan.specs,
	)
	if err != nil {
		return nil, err
	}

	if err := validateOORClaimPaths(
		committed, committedTx.TxHash(), plan.specs,
	); err != nil {
		return nil, err
	}

	recipients := plan.recipients
	for idx := range plan.specs {
		spec := &plan.specs[idx]
		recipient := &recipients[spec.index]
		recipient.PkScript = bytes.Clone(
			committedTx.TxOut[spec.index].PkScript,
		)
		recipient.VTXOPolicyTemplate = bytes.Clone(
			plan.outputs[idx].request.PolicyTemplate,
		)
		recipient.Asset = &oortx.RecipientAsset{
			Root:   roots[idx],
			Ref:    string(req.AssetRef),
			Amount: spec.amount,
		}
	}

	var checkpoints []oortx.CheckpointOutput
	for idx := range plan.template.UnsignedTx.TxIn {
		checkpoints = append(checkpoints, oortx.CheckpointOutput{
			Txid: plan.template.UnsignedTx.TxIn[idx].
				PreviousOutPoint.Hash,
			Output: plan.template.Inputs[idx].WitnessUtxo,
		})
	}
	ark, err := oortx.BuildArkPSBT(checkpoints, recipients)
	if err != nil {
		return nil, fmt.Errorf("committed Ark outputs are not "+
			"canonical: %w", err)
	}
	if err := applyOORArkTxContext(ark.UnsignedTx, txContexts); err != nil {
		return nil, err
	}
	if ark.UnsignedTx.TxHash() != committedTx.TxHash() {
		return nil, fmt.Errorf("committed Ark transaction is not " +
			"canonical")
	}

	return &oorArk{
		packet:       ark,
		packageBytes: bytes.Clone(committed.packageBytes),
		recipients:   recipients,
	}, nil
}

// oorOutputSpec describes one asset output a transition must commit.
type oorOutputSpec struct {
	index       uint32
	logicalID   string
	amount      uint64
	value       int64
	internalKey *btcec.PublicKey
	leaves      []txscript.TapLeaf
}

// validateOORCommit checks a committed transition against its template and
// returns the committed transaction with each spec's asset root.
func validateOORCommit(committed *commitResult, assetRef tapsdk.AssetRef,
	template *wire.MsgTx, sources []*assetSpendSource, inputIDs []string,
	specs []oorOutputSpec) (*wire.MsgTx, []chainhash.Hash, error) {

	switch {
	case committed == nil:
		return nil, nil, fmt.Errorf("asset commit result is required")

	case committed.fundingMode != customanchor.FundingCallerFundedExact:
		return nil, nil, fmt.Errorf("unexpected funding mode %d",
			committed.fundingMode)

	case committed.actualFeeSat != 0:
		return nil, nil, fmt.Errorf("OOR transactions pay no "+
			"fee, got %d", committed.actualFeeSat)
	}

	if err := validateOORCommitInputs(
		committed.inputs, assetRef, sources, inputIDs,
	); err != nil {
		return nil, nil, err
	}
	if err := validateIssuanceConservation(
		sources, committed.outputs,
	); err != nil {
		return nil, nil, err
	}

	packet, err := psbtutil.Parse(committed.anchorPSBT)
	if err != nil {
		return nil, nil, err
	}
	committedTx := packet.UnsignedTx
	expected := template.Copy()

	var specOutputs int
	roots := make([]chainhash.Hash, len(specs))
	for idx := range specs {
		spec := &specs[idx]
		var outputs []*commitOutput
		for outIdx := range committed.outputs {
			output := &committed.outputs[outIdx]
			if output.logicalOutputID == spec.logicalID {
				outputs = append(outputs, output)
			}
		}
		if len(outputs) == 0 {
			return nil, nil, fmt.Errorf("asset commit misses "+
				"output %q", spec.logicalID)
		}
		specOutputs += len(outputs)

		if int(spec.index) >= len(committedTx.TxOut) {
			return nil, nil, fmt.Errorf("committed transaction "+
				"misses output %d", spec.index)
		}
		if err := validateOOROutputs(
			assetRef, committedTx, spec, outputs,
		); err != nil {
			return nil, nil, err
		}

		script, err := composedScript(
			spec.internalKey, outputs[0].taprootMerkleRoot,
		)
		if err != nil {
			return nil, nil, err
		}
		roots[idx] = chainhash.Hash(outputs[0].taprootAssetRoot)
		policyScript, err := composedPolicyScript(
			spec.internalKey, spec.leaves, roots[idx],
		)
		if err != nil {
			return nil, nil, err
		}
		if !bytes.Equal(script, policyScript) ||
			!bytes.Equal(
				committedTx.TxOut[spec.index].PkScript, script,
			) {
			return nil, nil, fmt.Errorf("output %d does not "+
				"commit to its policy and asset root",
				spec.index)
		}
		expected.TxOut[spec.index].PkScript = script
	}
	if specOutputs != len(committed.outputs) {
		return nil, nil, fmt.Errorf("asset commit has %d "+
			"outputs, want %d", len(committed.outputs), specOutputs)
	}

	var expectedBuf, committedBuf bytes.Buffer
	if err := expected.Serialize(&expectedBuf); err != nil {
		return nil, nil, err
	}
	if err := committedTx.Serialize(&committedBuf); err != nil {
		return nil, nil, err
	}
	if !bytes.Equal(expectedBuf.Bytes(), committedBuf.Bytes()) {
		return nil, nil, fmt.Errorf("committed transaction diverges " +
			"from its template")
	}

	return committedTx, roots, nil
}

// validateOORCommitInputs checks the committed asset inputs against their
// sources and records each source's issuance.
func validateOORCommitInputs(committed []commitInput, assetRef tapsdk.AssetRef,
	sources []*assetSpendSource, inputIDs []string) error {

	if len(committed) != len(sources) {
		return fmt.Errorf("asset commit has %d inputs, want %d",
			len(committed), len(sources))
	}
	byID := make(map[string]*commitInput, len(committed))
	for idx := range committed {
		assetInput := &committed[idx]
		if _, ok := byID[assetInput.logicalInputID]; ok {
			return fmt.Errorf("asset commit repeats input %q",
				assetInput.logicalInputID)
		}
		byID[assetInput.logicalInputID] = assetInput
	}

	for idx, source := range sources {
		assetInput, ok := byID[inputIDs[idx]]
		if !ok {
			return fmt.Errorf("asset commit misses input %q",
				inputIDs[idx])
		}
		if assetInput.anchorOutpoint != source.anchorOutpoint {
			return fmt.Errorf("asset input %d outpoint mismatch",
				idx)
		}
		if !assetInput.assetRef.Equivalent(assetRef) {
			return fmt.Errorf("asset input %d ref mismatch", idx)
		}
		if assetInput.amount != source.amount {
			return fmt.Errorf("asset input %d amount %d, want %d",
				idx, assetInput.amount, source.amount)
		}
		if source.issuanceKnown &&
			assetInput.issuanceID != source.issuanceID {
			return fmt.Errorf("asset input %d issuance mismatch",
				idx)
		}
		source.issuanceID = assetInput.issuanceID
		source.issuanceKnown = true
	}

	return nil
}

// validateOOROutputs checks the pieces committed to one asset output.
func validateOOROutputs(assetRef tapsdk.AssetRef, committedTx *wire.MsgTx,
	spec *oorOutputSpec, outputs []*commitOutput) error {

	wantOutpoint := sdkOutpoint(wire.OutPoint{
		Hash:  committedTx.TxHash(),
		Index: spec.index,
	})
	issuances := make(map[tapsdk.AssetID]struct{}, len(outputs))
	var total uint64
	for _, output := range outputs {
		switch {
		case output.anchorOutputIndex != spec.index:
			return fmt.Errorf("output %q anchored at %d, want %d",
				spec.logicalID, output.anchorOutputIndex,
				spec.index)

		case output.anchorOutpoint != wantOutpoint:
			return fmt.Errorf("output %d anchor outpoint mismatch",
				spec.index)

		case output.anchorValueSat != spec.value:
			return fmt.Errorf("output %d carrier %d, want %d",
				spec.index, output.anchorValueSat, spec.value)

		case !output.assetRef.Equivalent(assetRef):
			return fmt.Errorf("output %d asset ref mismatch",
				spec.index)

		case output.scriptMode != customanchor.AssetScriptOPTrue:
			return fmt.Errorf("output %d script mode %d is "+
				"not OP_TRUE", spec.index, output.scriptMode)

		case len(output.opTrueWitness) == 0 ||
			len(output.proofBlob) == 0:
			return fmt.Errorf("output %d misses witness or proof",
				spec.index)

		case output.taprootAssetRoot != outputs[0].taprootAssetRoot ||
			output.taprootMerkleRoot !=
				outputs[0].taprootMerkleRoot:
			return fmt.Errorf("output %d has inconsistent roots",
				spec.index)

		case output.taprootAssetRoot == (tapsdk.Hash{}):
			return fmt.Errorf("output %d misses its asset root",
				spec.index)
		}
		if _, ok := issuances[output.issuanceID]; ok {
			return fmt.Errorf("output %d repeats an issuance",
				spec.index)
		}
		issuances[output.issuanceID] = struct{}{}
		if output.amount > math.MaxUint64-total {
			return fmt.Errorf("output %d amount overflow",
				spec.index)
		}
		total += output.amount
	}
	if total != spec.amount {
		return fmt.Errorf("output %d holds %d units, want %d",
			spec.index, total, spec.amount)
	}

	return nil
}

// oorChildSources extends each source's proof path with the transition that
// moved its issuance into the output at index.
func oorChildSources(sources []*assetSpendSource, committed *commitResult,
	committedTx *wire.MsgTx, index uint32) ([]*assetSpendSource, error) {

	byIssuance := make(map[tapsdk.AssetID]*assetSpendSource, len(sources))
	for _, source := range sources {
		byIssuance[source.issuanceID] = source
	}

	serializedTx := serializeTx(committedTx)
	var children []*assetSpendSource
	for idx := range committed.outputs {
		output := committed.outputs[idx]
		if output.anchorOutputIndex != index {
			continue
		}
		source := byIssuance[output.issuanceID]
		if source == nil {
			return nil, fmt.Errorf("output %d has an unknown "+
				"issuance", index)
		}
		child, err := source.appendTransition(output, serializedTx)
		if err != nil {
			return nil, err
		}
		children = append(children, child)
	}
	if len(children) != len(sources) {
		return nil, fmt.Errorf("output %d holds %d issuances, want %d",
			index, len(children), len(sources))
	}

	return children, nil
}

// validateOORPathCapacity checks that a piece's proof path can take the
// checkpoint and Ark transitions. tap-sdk enforces the exact bounds; this
// refuses a path that has no room before anything is committed.
func validateOORPathCapacity(path *customanchor.ProofPath) error {
	if len(path.Steps)+2 > customanchor.ProofPathMaxDepth {
		return fmt.Errorf("%w: %d unconfirmed steps", ErrOORProofLimit,
			len(path.Steps))
	}

	budget := uint64(2 * (4 + customanchor.ProofPathMaxStepSize))
	if proofPathSize(path)+budget > customanchor.ProofPathMaxSize {
		return fmt.Errorf("%w: proof path is too large",
			ErrOORProofLimit)
	}

	return nil
}

// validateOORMerges checks, before the Ark transition is committed, that the
// pieces it merges into one transition fit a single proof path. Any merged
// piece may become a co-input path, one level deeper than its own.
func validateOORMerges(sources []*assetSpendSource) error {
	byIssuance := make(map[tapsdk.AssetID][]*assetSpendSource)
	for _, source := range sources {
		byIssuance[source.issuanceID] = append(
			byIssuance[source.issuanceID], source,
		)
	}

	for _, merged := range byIssuance {
		if len(merged) < 2 {
			continue
		}
		if len(merged) > MaxTransitionInputs {
			return fmt.Errorf("%w: %d pieces of one issuance",
				ErrTooManyTransitionInputs, len(merged))
		}

		size := uint64(4 + customanchor.ProofPathMaxStepSize)
		for _, source := range merged {
			nesting := proofPathNesting(source.proofPath)
			if nesting+1 > customanchor.ProofPathMaxCoPathDepth {
				return fmt.Errorf("%w: a merged piece nests "+
					"%d co-input levels", ErrOORProofLimit,
					nesting)
			}
			size += 4 + proofPathSize(source.proofPath)
		}
		if size > customanchor.ProofPathMaxSize {
			return fmt.Errorf("%w: merged proof paths are "+
				"too large", ErrOORProofLimit)
		}
	}

	return nil
}

// validateOORClaimPaths checks that every new asset VTXO of a committed Ark
// transition reads proof paths within tap-sdk's bounds from its package, so
// its owner can decode and claim it.
func validateOORClaimPaths(committed *commitResult, txid chainhash.Hash,
	specs []oorOutputSpec) error {

	for idx := range specs {
		outpoint := wire.OutPoint{Hash: txid, Index: specs[idx].index}
		pieces, err := claimInputsFromCommit(committed, outpoint)
		if err != nil {
			return err
		}
		for pieceIdx := range pieces {
			err := checkProofPathBounds(
				pieces[pieceIdx].ProofPath, 0,
			)
			if err != nil {
				return fmt.Errorf("%w: output %d piece %d: %w",
					ErrOORProofLimit, specs[idx].index,
					pieceIdx, err)
			}
		}
	}

	return nil
}

// checkProofPathBounds checks the bounds tap-sdk puts on the shape of a proof
// path at a co-input nesting level, without decoding its proofs.
func checkProofPathBounds(path *customanchor.ProofPath, nesting int) error {
	switch {
	case nesting > customanchor.ProofPathMaxCoPathDepth:
		return fmt.Errorf("co-input paths nest %d levels", nesting)

	case len(path.ConfirmedBaseProof) >
		customanchor.ProofPathMaxConfirmedProofSize:
		return fmt.Errorf("confirmed proof is too large")

	case len(path.Steps) > customanchor.ProofPathMaxDepth:
		return fmt.Errorf("%d unconfirmed steps", len(path.Steps))
	}
	if nesting == 0 && proofPathSize(path) > customanchor.ProofPathMaxSize {
		return fmt.Errorf("proof path is too large")
	}

	for idx := range path.Steps {
		step := &path.Steps[idx]
		switch {
		case len(step.TransitionProof) >
			customanchor.ProofPathMaxStepSize:
			return fmt.Errorf("step %d proof is too large", idx)

		case len(step.CoInputPaths) >
			customanchor.ProofPathMaxStepCoPaths:
			return fmt.Errorf("step %d merges %d co-inputs", idx,
				len(step.CoInputPaths))
		}
		for _, coPath := range step.CoInputPaths {
			err := checkProofPathBounds(coPath, nesting+1)
			if err != nil {
				return err
			}
		}
	}

	return nil
}

// proofPathSize returns the encoded size tap-sdk counts for a proof path and
// every co-input path in it.
func proofPathSize(path *customanchor.ProofPath) uint64 {
	size := uint64(proofPathLevelOverhead + len(path.ConfirmedBaseProof))
	for idx := range path.Steps {
		step := &path.Steps[idx]
		size += uint64(4 + len(step.TransitionProof))
		for _, coPath := range step.CoInputPaths {
			size += 4 + proofPathSize(coPath)
		}
	}

	return size
}

// proofPathNesting returns how many co-input levels lie below a proof path.
func proofPathNesting(path *customanchor.ProofPath) int {
	var nesting int
	for idx := range path.Steps {
		for _, coPath := range path.Steps[idx].CoInputPaths {
			nesting = max(nesting, 1+proofPathNesting(coPath))
		}
	}

	return nesting
}

// policyAnchor returns the Taproot material of an encoded Ark policy.
func policyAnchor(encoded []byte) (TreeLeafAnchor, error) {
	template, err := arkscript.DecodePolicyTemplate(encoded)
	if err != nil {
		return TreeLeafAnchor{}, fmt.Errorf("decode policy: %w", err)
	}
	policy, err := template.Compile()
	if err != nil {
		return TreeLeafAnchor{}, fmt.Errorf("compile policy: %w", err)
	}
	pkScript, err := template.PkScript()
	if err != nil {
		return TreeLeafAnchor{}, fmt.Errorf("policy script: %w", err)
	}
	leaves := make([]txscript.TapLeaf, len(policy.Leaves))
	for idx := range policy.Leaves {
		leaves[idx] = policy.Leaves[idx].Leaf
	}

	return TreeLeafAnchor{
		UncomposedPkScript: pkScript,
		InternalKey:        policy.InternalKey,
		TapLeaves:          leaves,
	}, nil
}

// plainOutputTaprootMetadata derives the BIP-371 PSBT Taproot internal key and
// depth-first tap tree for a plain (non-asset) P2TR output from its Ark policy
// template. Non-P2TR outputs need no exclusion proof metadata and return nil.
func plainOutputTaprootMetadata(output oortx.RecipientOutput) ([]byte, []byte,
	error) {

	if !txscript.IsPayToTaproot(output.PkScript) {
		return nil, nil, nil
	}
	if len(output.VTXOPolicyTemplate) == 0 {
		return nil, nil, fmt.Errorf("plain P2TR output requires a " +
			"policy template for taproot exclusion proof")
	}

	template, err := arkscript.DecodePolicyTemplate(
		output.VTXOPolicyTemplate,
	)
	if err != nil {
		return nil, nil, fmt.Errorf("decode plain output policy: %w",
			err)
	}
	policy, err := template.Compile()
	if err != nil {
		return nil, nil, fmt.Errorf("compile plain output policy: %w",
			err)
	}
	expectedScript, err := template.PkScript()
	if err != nil {
		return nil, nil, fmt.Errorf("derive plain output script: %w",
			err)
	}
	if !bytes.Equal(expectedScript, output.PkScript) {
		return nil, nil, fmt.Errorf("plain output policy script does " +
			"not match pkScript")
	}

	tapTree, err := encodeBIP371TapTree(policy)
	if err != nil {
		return nil, nil, fmt.Errorf("encode plain output BIP-371 tap "+
			"tree: %w", err)
	}

	return schnorr.SerializePubKey(policy.InternalKey), tapTree, nil
}

// encodeBIP371TapTree serializes a compiled Ark policy's script tree in the
// BIP-371 PSBT_OUT_TAP_TREE depth-first tuple format
// (depth || leaf_version || compact_size(script) || script).
func encodeBIP371TapTree(policy *arkscript.CompiledPolicy) ([]byte, error) {
	if policy == nil || len(policy.Leaves) == 0 {
		return nil, fmt.Errorf("compiled policy has no leaves")
	}

	var buf bytes.Buffer
	for idx, leaf := range policy.Leaves {
		info, err := policy.SpendInfo(idx)
		if err != nil {
			return nil, fmt.Errorf("leaf %d spend info: %w", idx,
				err)
		}
		cb, err := txscript.ParseControlBlock(info.ControlBlock)
		if err != nil {
			return nil, fmt.Errorf("leaf %d control block: %w", idx,
				err)
		}
		if len(cb.InclusionProof)%chainhash.HashSize != 0 {
			return nil, fmt.Errorf("leaf %d invalid inclusion "+
				"proof length %d", idx, len(cb.InclusionProof))
		}
		depth := len(cb.InclusionProof) / chainhash.HashSize
		if depth > txscript.ControlBlockMaxNodeCount {
			return nil, fmt.Errorf("leaf %d depth %d exceeds "+
				"maximum %d", idx, depth,
				txscript.ControlBlockMaxNodeCount)
		}

		buf.WriteByte(byte(depth))
		buf.WriteByte(byte(leaf.Leaf.LeafVersion))
		err = wire.WriteVarInt(
			&buf, 0,
			uint64(
				len(leaf.Leaf.Script),
			),
		)
		if err != nil {
			return nil, fmt.Errorf("leaf %d script length: %w", idx,
				err)
		}
		buf.Write(leaf.Leaf.Script)
	}

	return buf.Bytes(), nil
}

// composedPolicyScript returns the script of the policy leaves composed with
// an asset root.
func composedPolicyScript(internalKey *btcec.PublicKey,
	leaves []txscript.TapLeaf, assetRoot chainhash.Hash) ([]byte, error) {

	policyLeaves := make([]arkscript.PolicyLeaf, len(leaves))
	for idx := range leaves {
		policyLeaves[idx] = arkscript.PolicyLeaf{Leaf: leaves[idx]}
	}
	policy, err := arkscript.BuildTree(policyLeaves, internalKey)
	if err != nil {
		return nil, err
	}
	composed, err := arkscript.ComposeWithSiblingRoot(policy, assetRoot)
	if err != nil {
		return nil, err
	}

	return txscript.PayToTaprootScript(composed.OutputKey())
}

// opTrueScript locks an asset output under a deterministic OP_TRUE key.
func opTrueScript(digest tapsdk.Hash,
	domain string) customanchor.AssetScriptPlan {

	return customanchor.AssetScriptPlan{
		Mode: customanchor.AssetScriptOPTrue,
		OPTrue: &customanchor.AssetOPTrueScriptPlan{
			InternalKey: tapsdk.KeyDescriptor{
				RawKeyBytes: deterministicKey(digest, domain),
			},
		},
	}
}

// callerSignedPlans declares every anchor input signed by the caller.
func callerSignedPlans(inputs int) []customanchor.InputSigningPlan {
	plans := make([]customanchor.InputSigningPlan, inputs)
	for idx := range plans {
		plans[idx] = customanchor.InputSigningPlan{
			InputIndex:   uint32(idx),
			CallerSigned: &customanchor.CallerSignedPlan{},
		}
	}

	return plans
}

func passiveReject() customanchor.PassiveAssets {
	return customanchor.PassiveAssets{Policy: customanchor.PassiveReject}
}

func lossReject() customanchor.LossPolicy {
	return customanchor.LossPolicy{Mode: customanchor.LossReject}
}

// sameScripts reports whether two script lists are equal.
func sameScripts(a, b [][]byte) bool {
	if len(a) != len(b) {
		return false
	}
	for idx := range a {
		if !bytes.Equal(a[idx], b[idx]) {
			return false
		}
	}

	return true
}

const oorCheckpointOutputID = "wavelength-oor-checkpoint"

func oorCheckpointInputID(idx int) string {
	return fmt.Sprintf("wavelength-oor-checkpoint-input-%d", idx)
}

func oorArkInputID(idx int) string {
	return fmt.Sprintf("wavelength-oor-ark-input-%d", idx)
}

func oorArkOutputID(idx int) string {
	return fmt.Sprintf("wavelength-oor-ark-output-%d", idx)
}
