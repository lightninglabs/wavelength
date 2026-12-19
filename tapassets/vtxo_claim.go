package tapassets

import (
	"bytes"
	"fmt"
	"sort"

	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightninglabs/tap-sdk/customanchor"
)

// AssetVTXOClaimInput is one asset piece of an asset VTXO, as a claim of the
// VTXO takes it from the VTXO's sealed package. A VTXO holds one piece per
// issuance of its asset.
type AssetVTXOClaimInput struct {
	// Amount is the number of units the piece holds.
	Amount uint64

	// ProofPath ends in the piece. Every step confirms once the VTXO's
	// tree path is on chain.
	ProofPath *customanchor.ProofPath

	// OPTrueWitness spends the piece under its OP_TRUE script key.
	OPTrueWitness [][]byte
}

// DecodeAssetVTXOClaimInputs reads the asset pieces of the asset VTXO at leaf
// from the sealed package of the leaf's transaction.
func DecodeAssetVTXOClaimInputs(sealedPackage []byte,
	leaf wire.OutPoint) ([]AssetVTXOClaimInput, error) {

	committed, err := decodeSealedPackage(sealedPackage)
	if err != nil {
		return nil, err
	}
	inputs, err := claimInputsFromCommit(committed, leaf)
	if err != nil {
		return nil, err
	}
	for idx := range inputs {
		if err := inputs[idx].ProofPath.Validate(); err != nil {
			return nil, fmt.Errorf("asset VTXO proof path %d: %w",
				idx, err)
		}
	}

	return inputs, nil
}

// CheckAssetVTXOTransferRoom reports whether every piece of the asset VTXO at
// leaf can take the checkpoint and Ark steps of an out-of-round transfer. It
// decodes the pieces as an asset transfer does and applies the same
// ValidateOORPathCapacity check that BuildOORTransfer applies, so asset
// selection can skip a VTXO the builder would refuse instead of choosing it
// on every retry.
func CheckAssetVTXOTransferRoom(sealedPackage []byte,
	leaf wire.OutPoint) error {

	pieces, err := DecodeAssetVTXOClaimInputs(sealedPackage, leaf)
	if err != nil {
		return err
	}

	return checkTransferRoom(pieces)
}

// checkTransferRoom applies the OOR path capacity check to every piece of an
// asset VTXO and names the first piece without room.
func checkTransferRoom(pieces []AssetVTXOClaimInput) error {
	for idx := range pieces {
		err := ValidateOORPathCapacity(pieces[idx].ProofPath)
		if err != nil {
			return fmt.Errorf("piece %d: %w", idx, err)
		}
	}

	return nil
}

// claimInputsFromCommit extends the proof path of each leaf asset's input
// with the leaf transition.
func claimInputsFromCommit(committed *commitResult,
	leaf wire.OutPoint) ([]AssetVTXOClaimInput, error) {

	var inputs []AssetVTXOClaimInput
	for idx := range committed.outputs {
		output := &committed.outputs[idx]
		if output.anchorOutpoint != sdkOutpoint(leaf) {
			continue
		}

		claimInput, err := claimInputFromOutput(committed, output)
		if err != nil {
			return nil, fmt.Errorf("asset output %d in %v: %w", idx,
				leaf, err)
		}
		inputs = append(inputs, *claimInput)
	}
	if len(inputs) == 0 {
		return nil, fmt.Errorf("sealed package holds no asset in %v",
			leaf)
	}

	return inputs, nil
}

// claimInputFromOutput extends the proof path of one leaf asset's input with
// the leaf transition. A transition that merges inputs extends the path of its
// first virtual input, which its proof spends, and carries the other inputs'
// paths as co-input paths.
func claimInputFromOutput(committed *commitResult,
	output *commitOutput) (*AssetVTXOClaimInput, error) {

	if output.scriptMode != customanchor.AssetScriptOPTrue ||
		len(output.opTrueWitness) == 0 {
		return nil, fmt.Errorf("asset is not OP_TRUE locked")
	}

	var inputs []*commitInput
	for idx := range committed.inputs {
		candidate := &committed.inputs[idx]
		if candidate.packetRole == output.packetRole &&
			candidate.packetIndex == output.packetIndex {

			inputs = append(inputs, candidate)
		}
	}
	if len(inputs) == 0 {
		return nil, fmt.Errorf("leaf transition has no asset input")
	}
	sort.Slice(inputs, func(i, j int) bool {
		return inputs[i].virtualInputIndex < inputs[j].virtualInputIndex
	})
	for idx, input := range inputs {
		if input.virtualInputIndex != uint32(idx) {
			return nil, fmt.Errorf("leaf transition input " +
				"indexes are not contiguous")
		}
		if input.issuanceID != output.issuanceID {
			return nil, fmt.Errorf("leaf transition input %d has "+
				"another issuance", idx)
		}
	}

	path, err := inputProofPath(inputs[0].proofSource)
	if err != nil {
		return nil, err
	}
	step := customanchor.ProofPathStep{
		TransitionProof: bytes.Clone(output.proofBlob),
	}
	for _, input := range inputs[1:] {
		coPath, err := inputProofPath(input.proofSource)
		if err != nil {
			return nil, err
		}
		step.CoInputPaths = append(step.CoInputPaths, coPath)
	}
	path.Steps = append(path.Steps, step)

	return &AssetVTXOClaimInput{
		Amount:        output.amount,
		ProofPath:     path,
		OPTrueWitness: cloneByteSlices(output.opTrueWitness),
	}, nil
}
