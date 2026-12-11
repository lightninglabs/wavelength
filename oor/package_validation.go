package oor

import (
	"bytes"
	"fmt"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/psbt/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightninglabs/wavelength/lib/tx/arktx"
	oortx "github.com/lightninglabs/wavelength/lib/tx/oor"
	"github.com/lightninglabs/wavelength/vtxo"
)

// validateIncomingPackage executes the supplied witnesses before a package
// enters the receive state machine. Checkpoint execution uses the supplied
// previous outputs here. Materialization binds them to authenticated ancestry
// once the wallet has resolved the recipient metadata.
func validateIncomingPackage(label string, sessionID SessionID,
	ark *psbt.Packet, checkpoints []*psbt.Packet) error {

	if sessionID == (SessionID{}) {
		return fmt.Errorf("%s session id must be provided", label)
	}

	if ark == nil || ark.UnsignedTx == nil {
		return fmt.Errorf("%s ark psbt must be provided", label)
	}

	txid := ark.UnsignedTx.TxHash()
	if SessionID(txid) != sessionID {
		return fmt.Errorf("%s session id does not match ark txid",
			label)
	}

	err := oortx.ValidateFinalizePackageSigned(ark, checkpoints)
	if err != nil {
		return fmt.Errorf("%s finalize package invalid: %w", label, err)
	}

	// Validate the same Ark PSBT that will be saved for later use.
	_, err = oortx.ValidateSubmitPackageSigned(ark, checkpoints)
	if err != nil {
		return fmt.Errorf("%s ark package invalid: %w", label, err)
	}

	return nil
}

// validateIncomingPackageGraph validates that incoming ancestor artifacts are
// finalized packages and that each supplied ancestor is reachable from the
// received package's checkpoint-input chain. This avoids persisting unrelated
// operator/indexer-supplied packages as recovery material.
func validateIncomingPackageGraph(root PackageArtifact,
	ancestors []PackageArtifact) error {

	if err := validateIncomingPackage(
		"incoming package", root.SessionID, root.ArkPSBT,
		root.FinalCheckpointPSBTs,
	); err != nil {
		return err
	}

	ancestorBySession := make(map[SessionID]PackageArtifact, len(ancestors))
	for i := range ancestors {
		ancestor := ancestors[i]
		label := fmt.Sprintf("ancestor package %d", i)

		if err := validateIncomingPackage(
			label, ancestor.SessionID, ancestor.ArkPSBT,
			ancestor.FinalCheckpointPSBTs,
		); err != nil {
			return err
		}

		if ancestor.SessionID == root.SessionID {
			return fmt.Errorf("%s duplicates incoming package",
				label)
		}

		if _, ok := ancestorBySession[ancestor.SessionID]; ok {
			return fmt.Errorf("duplicate ancestor package %s",
				ancestor.SessionID.String())
		}

		ancestorBySession[ancestor.SessionID] = ancestor
	}

	reachable := make(map[SessionID]struct{}, len(ancestors))
	walkPackageAncestors(root, ancestorBySession, reachable)

	for i := range ancestors {
		ancestor := ancestors[i]
		if _, ok := reachable[ancestor.SessionID]; !ok {
			return fmt.Errorf("ancestor package %s is not "+
				"consumed by incoming package chain",
				ancestor.SessionID.String())
		}
	}

	return nil
}

// walkPackageAncestors marks ancestor packages reachable from pkg's finalized
// checkpoints by following checkpoint input prevouts that spend ancestor Ark
// outputs.
func walkPackageAncestors(pkg PackageArtifact,
	ancestorBySession map[SessionID]PackageArtifact,
	reachable map[SessionID]struct{}) {

	for i := range pkg.FinalCheckpointPSBTs {
		checkpoint := pkg.FinalCheckpointPSBTs[i]
		if checkpoint == nil || checkpoint.UnsignedTx == nil ||
			len(checkpoint.UnsignedTx.TxIn) == 0 {

			continue
		}

		// Finalized OOR checkpoints are single-input collab spends.
		// The sender builds one checkpoint per input VTXO.
		prevOut := checkpoint.UnsignedTx.TxIn[0].PreviousOutPoint
		parentID := SessionID(prevOut.Hash)
		ancestor, ok := ancestorBySession[parentID]
		if !ok {
			continue
		}

		if !validAncestorOutput(
			ancestor.ArkPSBT, checkpoint, prevOut.Index,
		) {

			continue
		}

		if _, ok := reachable[parentID]; ok {
			continue
		}

		reachable[parentID] = struct{}{}
		walkPackageAncestors(ancestor, ancestorBySession, reachable)
	}
}

// validAncestorOutput reports whether a checkpoint input's declared witness
// UTXO equals the real non-anchor Ark output in the referenced ancestor.
func validAncestorOutput(ark, checkpoint *psbt.Packet,
	outputIndex uint32) bool {

	if ark == nil || ark.UnsignedTx == nil || checkpoint == nil ||
		len(checkpoint.Inputs) != 1 {
		return false
	}

	return matchesFundingOutput(
		ark.UnsignedTx.TxOut, outputIndex,
		checkpoint.Inputs[0].WitnessUtxo,
	)
}

// matchesFundingOutput compares the script and value used by the script engine
// with the non-anchor output at the referenced index of its parent transaction.
func matchesFundingOutput(outputs []*wire.TxOut, index uint32,
	claimed *wire.TxOut) bool {

	if index >= uint32(len(outputs)) || claimed == nil {
		return false
	}
	actual := outputs[index]

	return actual != nil && !arktx.IsAnchorOutput(actual) &&
		actual.Value == claimed.Value &&
		bytes.Equal(actual.PkScript, claimed.PkScript)
}

// validateCheckpointFunding binds the checked package witnesses to the actual
// funding outputs. Round inputs come from authenticated tree leaves. Chained
// inputs come from ancestor Ark transactions, whose checkpoints must also
// trace back to those trees.
func validateCheckpointFunding(checkpoints []*psbt.Packet,
	ancestors []PackageArtifact, ancestry []vtxo.Ancestry) error {

	parents := make(map[chainhash.Hash][]*wire.TxOut)
	for _, fragment := range ancestry {
		if fragment.TreePath == nil || fragment.TreePath.Root == nil {
			return fmt.Errorf("missing checkpoint funding tree")
		}
		for leaf := range fragment.TreePath.Root.LeavesIter() {
			txid, err := leaf.TXID()
			if err != nil {
				return err
			}
			parents[txid] = leaf.Outputs
		}
	}
	for _, ancestor := range ancestors {
		tx := ancestor.ArkPSBT.UnsignedTx
		parents[tx.TxHash()] = tx.TxOut
	}

	// The graph check executed each witness using WitnessUtxo. Match all
	// inputs to their real parents before trusting that result.
	check := func(packets []*psbt.Packet) error {
		for _, packet := range packets {
			for i, input := range packet.UnsignedTx.TxIn {
				prev := input.PreviousOutPoint
				claimed := packet.Inputs[i].WitnessUtxo
				if !matchesFundingOutput(
					parents[prev.Hash], prev.Index, claimed,
				) {
					return fmt.Errorf("checkpoint funding "+
						"output %s does not match "+
						"ancestry", prev)
				}
			}
		}

		return nil
	}
	for _, ancestor := range ancestors {
		if err := check(ancestor.FinalCheckpointPSBTs); err != nil {
			return err
		}
	}

	return check(checkpoints)
}

// packageArtifactForValidation projects package fields into the common
// validation shape.
func packageArtifactForValidation(sessionID SessionID, ark *psbt.Packet,
	checkpoints []*psbt.Packet) PackageArtifact {

	return PackageArtifact{
		SessionID:            sessionID,
		ArkPSBT:              ark,
		FinalCheckpointPSBTs: checkpoints,
	}
}
