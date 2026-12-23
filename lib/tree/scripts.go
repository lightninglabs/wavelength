package tree

import (
	"bytes"
	"fmt"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/lightninglabs/wavelength/lib/arkscript"
)

// AssetSigningTweak returns the taproot tweak of an asset tree output: the
// merkle root of a script tree whose only leaves are the operator's sweep leaf
// and the output's Taproot Asset commitment leaf. Every asset tree output,
// the batch output included, is built this way, so the sweep leaf is the only
// script path that can move it before the cosigners do. Callers derive tweaks
// through this function rather than accepting one, because a tweak taken as
// given can hide any other script, such as an OP_TRUE leaf that lets anyone
// spend the output once it confirms.
func AssetSigningTweak(sweepRoot, assetRoot []byte) ([]byte, error) {
	if len(sweepRoot) != chainhash.HashSize {
		return nil, fmt.Errorf("sweep tapscript root must be %d "+
			"bytes, got %d", chainhash.HashSize, len(sweepRoot))
	}
	if len(assetRoot) != chainhash.HashSize {
		return nil, fmt.Errorf("asset root must be %d bytes, got %d",
			chainhash.HashSize, len(assetRoot))
	}

	tweak := arkscript.TapBranchHash(
		chainhash.Hash(sweepRoot), chainhash.Hash(assetRoot),
	)

	return tweak[:], nil
}

// SigningTweak returns the taproot tweak of the output that funds node. A
// Bitcoin tree tweaks every output with the sweep tapscript root. An asset
// tree derives each tweak from the sweep tapscript root and the asset root
// recorded for the node's input, so the tree has no way to carry a tweak that
// commits to anything else.
func (t *Tree) SigningTweak(node *Node) ([]byte, error) {
	if t.AssetContext == nil {
		return t.SweepTapscriptRoot, nil
	}

	tweak, err := AssetSigningTweak(
		t.SweepTapscriptRoot, t.AssetContext.InputAssetRoot(node.Input),
	)
	if err != nil {
		return nil, fmt.Errorf("node %s signing tweak: %w", node.Input,
			err)
	}

	return tweak, nil
}

// ValidateScripts verifies that every output the tree spends, the batch
// output included, is P2TR of the spending transaction's cosigners under that
// transaction's signing tweak. BatchOutput is supplied with the tree, so
// callers that accept an untrusted tree must also bind it to the real
// commitment output.
func (t *Tree) ValidateScripts() error {
	if err := t.validateScriptInputs(); err != nil {
		return err
	}
	if t.BatchOutput == nil {
		return fmt.Errorf("batch output is nil")
	}

	expectedScript, err := t.fundingScript(t.Root)
	if err != nil {
		return fmt.Errorf("derive root script: %w", err)
	}
	if !bytes.Equal(t.BatchOutput.PkScript, expectedScript) {
		return fmt.Errorf("batch output script does not match root " +
			"cosigners and signing tweak")
	}

	return t.validateNodeChildScripts(t.Root)
}

// ValidateChildScripts verifies that every retained child can spend the
// parent output that funds it, using the same rule as ValidateScripts. It
// leaves the batch output to the caller.
func (t *Tree) ValidateChildScripts() error {
	if err := t.validateScriptInputs(); err != nil {
		return err
	}

	return t.validateNodeChildScripts(t.Root)
}

// validateScriptInputs checks what the script checks read before they derive
// any key: the root and, for an asset tree, a complete asset context.
func (t *Tree) validateScriptInputs() error {
	if t == nil {
		return fmt.Errorf("tree is nil")
	}
	if t.Root == nil {
		return fmt.Errorf("tree root is nil")
	}

	if t.AssetContext != nil {
		if err := t.AssetContext.Validate(t.Root); err != nil {
			return fmt.Errorf("asset tree context: %w", err)
		}
	}

	return nil
}

// fundingScript derives the P2TR script of the output that funds node from
// the node's cosigners and signing tweak.
func (t *Tree) fundingScript(node *Node) ([]byte, error) {
	tweak, err := t.SigningTweak(node)
	if err != nil {
		return nil, err
	}

	finalKey, err := ComputeFinalKey(node.CoSigners, tweak)
	if err != nil {
		return nil, fmt.Errorf("derive key: %w", err)
	}

	return txscript.PayToTaprootScript(finalKey)
}

// validateNodeChildScripts verifies one node's retained child outputs before
// descending into each child subtree.
func (t *Tree) validateNodeChildScripts(node *Node) error {
	for _, outputIdx := range sortedChildIndices(node.Children) {
		if uint64(outputIdx) >= uint64(len(node.Outputs)) {
			return fmt.Errorf("child references non-existent "+
				"output index %d", outputIdx)
		}

		child := node.Children[outputIdx]
		if child == nil {
			return fmt.Errorf("child at output index %d is nil",
				outputIdx)
		}

		expectedScript, err := t.fundingScript(child)
		if err != nil {
			return fmt.Errorf("derive child script at output "+
				"index %d: %w", outputIdx, err)
		}

		parentOutput := node.Outputs[outputIdx]
		if parentOutput == nil {
			return fmt.Errorf("output %d is nil", outputIdx)
		}
		if !bytes.Equal(parentOutput.PkScript, expectedScript) {
			return fmt.Errorf("output %d script does not match "+
				"child cosigners and signing tweak", outputIdx)
		}

		if err := t.validateNodeChildScripts(child); err != nil {
			return fmt.Errorf("child at output index %d: %w",
				outputIdx, err)
		}
	}

	return nil
}
