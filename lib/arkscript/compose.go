package arkscript

import (
	"bytes"
	"fmt"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/txscript/v2"
)

// ComposedPolicy represents a policy that combines an Ark policy root with
// an external root (e.g., from Taproot Assets).
type ComposedPolicy struct {
	// InternalKey is the (unspendable) internal key for this policy.
	InternalKey *btcec.PublicKey

	// PolicyRoot is the merkle root of the Ark policy subtree.
	PolicyRoot chainhash.Hash

	// ExternalRoot is the externally provided root to combine with.
	ExternalRoot chainhash.Hash

	// CombinedRoot is the final merkle root after composition.
	CombinedRoot chainhash.Hash

	// ArkPolicy is the underlying Ark policy for spend info retrieval.
	ArkPolicy *CompiledPolicy
}

// OutputKey computes the taproot output key for this composed policy.
func (c *ComposedPolicy) OutputKey() *btcec.PublicKey {
	return txscript.ComputeTaprootOutputKey(
		c.InternalKey, c.CombinedRoot[:],
	)
}

// PkScript returns the P2TR output script for this composed policy.
func (c *ComposedPolicy) PkScript() ([]byte, error) {
	if c == nil || c.InternalKey == nil {
		return nil, fmt.Errorf("compose: policy is nil")
	}

	return txscript.PayToTaprootScript(c.OutputKey())
}

// SpendInfoForNode returns the composed witness-level spend info (script +
// control block including the external sibling root) for the leaf
// corresponding to the given AST node.
func (c *ComposedPolicy) SpendInfoForNode(node Node) (*SpendInfo, error) {
	if c == nil || c.ArkPolicy == nil {
		return nil, fmt.Errorf("compose: policy is nil")
	}

	script, err := node.Script()
	if err != nil {
		return nil, err
	}

	idx := c.ArkPolicy.ScriptIndex(script)
	if idx < 0 {
		return nil, fmt.Errorf("node script not found in tree")
	}

	return c.SpendInfo(idx)
}

// SpendPathForNode returns a full composed SpendPath for the leaf
// corresponding to the given AST node, including tx-context (sequence and
// locktime) derived from the AST and any provided condition witnesses.
func (c *ComposedPolicy) SpendPathForNode(node Node, conditions [][]byte) (
	*SpendPath, error) {

	info, err := c.SpendInfoForNode(node)
	if err != nil {
		return nil, err
	}

	return &SpendPath{
		SpendInfo:        info,
		RequiredSequence: DeriveSequence(node),
		RequiredLockTime: ExtractAbsoluteLockTime(node),
		Conditions:       cloneWitnessItems(conditions),
	}, nil
}

// MatchesComposedPkScript compiles the policy, composes it with the given
// external sibling root (for example, a commitment leaf hash from a verified
// Taproot Asset proof), and checks whether the resulting P2TR script equals
// pkScript. Callers must authenticate externalRoot through an asset proof
// verifier rather than trusting an arbitrary caller-supplied hash.
func (p *PolicyTemplate) MatchesComposedPkScript(pkScript []byte,
	externalRoot chainhash.Hash) bool {

	compiled, err := p.Compile()
	if err != nil {
		return false
	}

	composed, err := ComposeWithSiblingRoot(compiled, externalRoot)
	if err != nil {
		return false
	}

	composedScript, err := composed.PkScript()
	if err != nil {
		return false
	}

	return bytes.Equal(composedScript, pkScript)
}

// SpendInfo returns the spend information for a leaf in the Ark policy
// subtree. The control block's merkle proof will include the external root
// as an additional sibling at the root level.
func (c *ComposedPolicy) SpendInfo(leafIndex int) (*SpendInfo, error) {
	// Get the base spend info from the Ark policy.
	info, err := c.ArkPolicy.SpendInfo(leafIndex)
	if err != nil {
		return nil, err
	}

	// Rebuild the control block with the composed root.
	// The original control block has:
	//   - 1 byte: control byte
	//   - 32 bytes: internal key
	//   - N * 32 bytes: merkle proof siblings
	//
	// For composed policies, we need to add the external root as an
	// additional sibling at the end of the proof.

	if len(info.ControlBlock) < 33 {
		return nil, fmt.Errorf("invalid control block length")
	}

	// Extract control byte and internal key.
	controlByte := info.ControlBlock[0]
	internalKeyBytes := info.ControlBlock[1:33]
	originalProof := info.ControlBlock[33:]

	// Recalculate control byte parity for the new output key.
	outputKey := c.OutputKey()
	outputKeyParity := outputKey.SerializeCompressed()[0] == 0x03

	newControlByte := controlByte & 0xfe // Clear parity bit
	if outputKeyParity {
		newControlByte |= 0x01
	}

	// Build new control block with external root appended.
	newControlBlock := make([]byte, 0, 33+len(originalProof)+32)
	newControlBlock = append(newControlBlock, newControlByte)
	newControlBlock = append(newControlBlock, internalKeyBytes...)
	newControlBlock = append(newControlBlock, originalProof...)
	newControlBlock = append(newControlBlock, c.ExternalRoot[:]...)

	return &SpendInfo{
		WitnessScript: info.WitnessScript,
		ControlBlock:  newControlBlock,
	}, nil
}

// ComposeWithSiblingRoot combines an Ark policy with an external root.
// The combined root is computed as:
//
//	TapBranchHash(min(policyRoot, extRoot), max(policyRoot, extRoot))
//
// The internal key must be unspendable (no key-path spend).
func ComposeWithSiblingRoot(policy *CompiledPolicy,
	externalRoot chainhash.Hash) (*ComposedPolicy, error) {

	if policy == nil {
		return nil, fmt.Errorf("compose: policy is nil")
	}

	// Get the policy root.
	var policyRoot chainhash.Hash
	copy(policyRoot[:], policy.RootHash)

	// Compute combined root: TapBranchHash(min, max).
	combinedRoot := tapBranchHashCompose(policyRoot, externalRoot)

	return &ComposedPolicy{
		InternalKey:  policy.InternalKey,
		PolicyRoot:   policyRoot,
		ExternalRoot: externalRoot,
		CombinedRoot: combinedRoot,
		ArkPolicy:    policy,
	}, nil
}

// TapBranchHash computes the BIP-341 TapBranch hash combining two taproot
// subtree or leaf hashes in lexicographical order.
func TapBranchHash(a, b chainhash.Hash) chainhash.Hash {
	// Sort lexicographically per BIP-341.
	if bytes.Compare(a[:], b[:]) > 0 {
		a, b = b, a
	}

	return *chainhash.TaggedHash(chainhash.TagTapBranch, a[:], b[:])
}

// tapBranchHashCompose computes the BIP-341 TapBranch hash for combining two
// roots.
func tapBranchHashCompose(a, b chainhash.Hash) chainhash.Hash {
	return TapBranchHash(a, b)
}

// PolicyRoot returns just the policy root hash from a compiled policy.
// This can be used when the caller needs to provide the root for external
// composition. The policy must not be nil.
func PolicyRoot(policy *CompiledPolicy) chainhash.Hash {
	if policy == nil {
		return chainhash.Hash{}
	}

	var root chainhash.Hash
	copy(root[:], policy.RootHash)

	return root
}
