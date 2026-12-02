package arkscript

import (
	"fmt"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/lightningnetwork/lnd/lntypes"
)

// VHTLCOpts contains the parameters for constructing a vHTLC policy.
type VHTLCOpts struct {
	// Sender is the party initiating the HTLC (payer).
	Sender *btcec.PublicKey

	// Receiver is the party receiving the HTLC payment (payee).
	Receiver *btcec.PublicKey

	// Server is the Ark operator key.
	Server *btcec.PublicKey

	// PreimageHash is the SHA256 of the preimage.
	// This matches the Lightning Network payment hash format:
	// paymentHash = SHA256(preimage).
	PreimageHash lntypes.Hash

	// RefundLocktime is the absolute locktime for refund without
	// receiver (CLTV).
	RefundLocktime uint32

	// UnilateralClaimDelay is the CSV delay for unilateral claim path.
	UnilateralClaimDelay uint32

	// UnilateralRefundDelay is the CSV delay for unilateral refund
	// path.
	UnilateralRefundDelay uint32

	// UnilateralRefundWithoutReceiverDelay is the CSV delay for
	// unilateral refund without receiver.
	UnilateralRefundWithoutReceiverDelay uint32
}

// VHTLCPolicy represents a compiled vHTLC taproot policy with 6 leaves:
// 3 collaborative (operator-cosigned) and 3 unilateral exit paths.
// Named accessors provide typed spend info with correct tx-context
// requirements derived from each closure's AST.
type VHTLCPolicy struct {
	// Template is the semantic policy template for this vHTLC.
	Template *PolicyTemplate

	// CompiledPolicy is the underlying compiled taproot tree.
	*CompiledPolicy

	// PreimageHash is the SHA256 hash the claim paths are locked to.
	PreimageHash lntypes.Hash

	// ClaimClosure through UnilateralRefundWithoutReceiverClosure
	// are the semantic AST nodes for each of the 6 leaves, used for
	// programmatic access and tx-context derivation. Canonical leaf
	// indices are derived on the fly via ScriptIndex.
	ClaimClosure                           Node
	RefundClosure                          Node
	RefundWithoutReceiverClosure           Node
	UnilateralClaimClosure                 Node
	UnilateralRefundClosure                Node
	UnilateralRefundWithoutReceiverClosure Node
}

// NewVHTLCPolicy constructs a vHTLC policy using the AST closure system.
// Timing suitability depends on the lifecycle boundary and current chain
// height, so callers admitting a new policy must separately use
// VHTLCTiming.ValidateOrder, ValidateClaimWindow, or ValidateRefundWindow.
// Keeping policy reconstruction separate lets already-funded policies retain
// their available spend paths even when their timing is no longer admissible.
//
// The vHTLC has 6 leaves:
//  1. Claim (collab): HashLock(preimage) + Multisig([receiver, server])
//  2. Refund (collab): Multisig([sender, receiver, server])
//  3. RefundWithoutReceiver (collab): CLTV(locktime) +
//     Multisig([sender, server])
//  4. UnilateralClaim (exit): CSV(delay) + HashLock(preimage) +
//     Checksig(receiver)
//  5. UnilateralRefund (exit): CSV(delay) + Multisig([sender, receiver])
//  6. UnilateralRefundWithoutReceiver (exit): CSV(delay) + CLTV(locktime)
//     + Checksig(sender)
func NewVHTLCPolicy(opts VHTLCOpts) (*VHTLCPolicy, error) {
	if err := opts.validate(); err != nil {
		return nil, err
	}

	claimPredicate, err := sha256Condition(opts.PreimageHash[:])
	if err != nil {
		return nil, err
	}

	refundPredicate, err := AbsoluteLockTimeCondition(opts.RefundLocktime)
	if err != nil {
		return nil, err
	}

	// 1. Claim: SHA256(preimage) + Multisig([receiver, server]).
	claimClosure := &Condition{
		Predicate: claimPredicate,
		Inner: &Multisig{
			Keys: []*btcec.PublicKey{
				opts.Receiver, opts.Server,
			},
		},
	}

	// 2. Refund: Multisig([sender, receiver, server]).
	refundClosure := &Multisig{
		Keys: []*btcec.PublicKey{
			opts.Sender, opts.Receiver, opts.Server,
		},
	}

	// 3. RefundWithoutReceiver: CLTV(locktime) +
	// Multisig([sender, server]).
	refundWithoutReceiverClosure := &Condition{
		Predicate: refundPredicate,
		Inner: &Multisig{
			Keys: []*btcec.PublicKey{
				opts.Sender, opts.Server,
			},
		},
	}

	// The delay fields on VHTLCOpts are raw block counts; wrap them with
	// blockchain.LockTimeToSequence so the CSV leaf explicitly stores the
	// BIP-68 block-mode encoding rather than relying on the identity
	// collapse of "raw blocks == encoded sequence" that only holds for
	// small values in block mode.
	claimSeq := blockchain.LockTimeToSequence(
		false, opts.UnilateralClaimDelay,
	)
	refundSeq := blockchain.LockTimeToSequence(
		false, opts.UnilateralRefundDelay,
	)
	refundNoRecvSeq := blockchain.LockTimeToSequence(
		false, opts.UnilateralRefundWithoutReceiverDelay,
	)

	// 4. UnilateralClaim: CSV(delay) + SHA256(preimage) +
	// Multisig([receiver]).
	unilateralClaimClosure := &CSV{
		Lock: claimSeq,
		Inner: &Condition{
			Predicate: claimPredicate,
			Inner: &Multisig{
				Keys: []*btcec.PublicKey{
					opts.Receiver,
				},
			},
		},
	}

	// 5. UnilateralRefund: CSV(delay) + Multisig([sender, receiver]).
	unilateralRefundClosure := &CSV{
		Lock: refundSeq,
		Inner: &Multisig{
			Keys: []*btcec.PublicKey{
				opts.Sender, opts.Receiver,
			},
		},
	}

	// 6. UnilateralRefundWithoutReceiver: CSV(delay) +
	// CLTV(locktime) + Multisig([sender]).
	unilateralRefundWithoutReceiverClosure := &CSV{
		Lock: refundNoRecvSeq,
		Inner: &Condition{
			Predicate: refundPredicate,
			Inner: &Multisig{
				Keys: []*btcec.PublicKey{
					opts.Sender,
				},
			},
		},
	}

	// Build the template and compile. Compile() handles leaf
	// compilation, canonical sorting, and tree construction.
	closures := []Node{
		claimClosure,
		refundClosure,
		refundWithoutReceiverClosure,
		unilateralClaimClosure,
		unilateralRefundClosure,
		unilateralRefundWithoutReceiverClosure,
	}

	leafTemplates := make([]LeafTemplate, len(closures))
	for i, node := range closures {
		leafTemplates[i] = LeafTemplate{Node: node}
	}

	template := &PolicyTemplate{Leaves: leafTemplates}

	policy, err := template.Compile()
	if err != nil {
		return nil, fmt.Errorf("compile vhtlc: %w", err)
	}

	return &VHTLCPolicy{
		Template:       template,
		CompiledPolicy: policy,
		PreimageHash:   opts.PreimageHash,

		ClaimClosure:                 claimClosure,
		RefundClosure:                refundClosure,
		RefundWithoutReceiverClosure: refundWithoutReceiverClosure,
		UnilateralClaimClosure:       unilateralClaimClosure,
		UnilateralRefundClosure:      unilateralRefundClosure,

		UnilateralRefundWithoutReceiverClosure: unilateralRefundWithoutReceiverClosure, //nolint:ll
	}, nil
}

// ClaimSpendInfo returns the spend information for the Claim path.
func (p *VHTLCPolicy) ClaimSpendInfo() (*SpendInfo, error) {
	return p.CompiledPolicy.SpendInfoForNode(p.ClaimClosure)
}

// RefundSpendInfo returns the spend information for the Refund path.
func (p *VHTLCPolicy) RefundSpendInfo() (*SpendInfo, error) {
	return p.CompiledPolicy.SpendInfoForNode(p.RefundClosure)
}

// RefundWithoutReceiverSpendInfo returns the spend information for the
// RefundWithoutReceiver path.
func (p *VHTLCPolicy) RefundWithoutReceiverSpendInfo() (*SpendInfo, error) {
	return p.CompiledPolicy.SpendInfoForNode(
		p.RefundWithoutReceiverClosure,
	)
}

// UnilateralClaimSpendInfo returns the spend information for the
// UnilateralClaim path.
func (p *VHTLCPolicy) UnilateralClaimSpendInfo() (*SpendInfo, error) {
	return p.CompiledPolicy.SpendInfoForNode(
		p.UnilateralClaimClosure,
	)
}

// UnilateralRefundSpendInfo returns the spend information for the
// UnilateralRefund path.
func (p *VHTLCPolicy) UnilateralRefundSpendInfo() (*SpendInfo, error) {
	return p.CompiledPolicy.SpendInfoForNode(
		p.UnilateralRefundClosure,
	)
}

// UnilateralRefundWithoutReceiverSpendInfo returns the spend information
// for the UnilateralRefundWithoutReceiver path.
func (p *VHTLCPolicy) UnilateralRefundWithoutReceiverSpendInfo() (*SpendInfo,
	error) {

	return p.CompiledPolicy.SpendInfoForNode(
		p.UnilateralRefundWithoutReceiverClosure,
	)
}

// ClaimPath returns a SpendPath for claiming via the hashlock leaf.
// The preimage's SHA256 must match the policy's PreimageHash.
func (p *VHTLCPolicy) ClaimPath(preimage lntypes.Preimage) (*SpendPath, error) {
	if !preimage.Matches(p.PreimageHash) {
		return nil, fmt.Errorf("preimage does not match policy hash")
	}

	return p.CompiledPolicy.SpendPathForNode(
		p.ClaimClosure, [][]byte{
			preimage[:],
		},
	)
}

// UnilateralClaimPath returns a SpendPath for claiming via the receiver-only
// CSV hashlock leaf. The preimage's SHA256 must match the policy's
// PreimageHash.
func (p *VHTLCPolicy) UnilateralClaimPath(preimage lntypes.Preimage) (
	*SpendPath, error) {

	if !preimage.Matches(p.PreimageHash) {
		return nil, fmt.Errorf("preimage does not match policy hash")
	}

	return p.CompiledPolicy.SpendPathForNode(
		p.UnilateralClaimClosure, [][]byte{
			preimage[:],
		},
	)
}

// RefundPath returns a SpendPath for the cooperative refund.
func (p *VHTLCPolicy) RefundPath() (*SpendPath, error) {
	return p.CompiledPolicy.SpendPathForNode(
		p.RefundClosure, nil,
	)
}

// RefundWithoutReceiverPath returns a SpendPath for the CLTV-gated
// refund without receiver.
func (p *VHTLCPolicy) RefundWithoutReceiverPath() (*SpendPath, error) {
	return p.CompiledPolicy.SpendPathForNode(
		p.RefundWithoutReceiverClosure, nil,
	)
}

// UnilateralRefundPath returns a SpendPath for the unilateral CSV refund leaf.
func (p *VHTLCPolicy) UnilateralRefundPath() (*SpendPath, error) {
	return p.CompiledPolicy.SpendPathForNode(
		p.UnilateralRefundClosure, nil,
	)
}

// UnilateralRefundWithoutReceiverPath returns a SpendPath for the sender-only
// CSV+CLTV refund leaf.
func (p *VHTLCPolicy) UnilateralRefundWithoutReceiverPath() (*SpendPath,
	error) {

	return p.CompiledPolicy.SpendPathForNode(
		p.UnilateralRefundWithoutReceiverClosure, nil,
	)
}

// PkScript returns the P2TR pkScript for the vHTLC output.
func (p *VHTLCPolicy) PkScript() ([]byte, error) {
	return txscript.PayToTaprootScript(p.OutputKey())
}

// ComposedVHTLCPolicy combines a 6-leaf VHTLCPolicy with an external tapscript
// sibling root (for example, a Taproot Asset commitment leaf hash). Every spend
// path accessor produces control blocks that bind to the composed output
// script.
type ComposedVHTLCPolicy struct {
	// vhtlc is the underlying 6-leaf vHTLC policy. Unexported so callers
	// cannot accidentally invoke uncomposed spend path accessors on it.
	vhtlc *VHTLCPolicy

	// composed is the taproot tree combining the vHTLC policy root with
	// the external sibling root.
	composed *ComposedPolicy
}

// ComposeWithSiblingRoot combines this vHTLC policy with an external sibling
// root under a single top-level TapBranch.
func (p *VHTLCPolicy) ComposeWithSiblingRoot(externalRoot chainhash.Hash) (
	*ComposedVHTLCPolicy, error) {

	if p == nil {
		return nil, fmt.Errorf("vhtlc: policy is nil")
	}

	composed, err := ComposeWithSiblingRoot(p.CompiledPolicy, externalRoot)
	if err != nil {
		return nil, err
	}

	return &ComposedVHTLCPolicy{
		vhtlc:    p,
		composed: composed,
	}, nil
}

// Policy returns the underlying uncomposed 6-leaf vHTLC policy for read-only
// parameter inspection. Use the methods on ComposedVHTLCPolicy to derive spend
// paths that bind to the composed output script.
func (c *ComposedVHTLCPolicy) Policy() *VHTLCPolicy {
	return c.vhtlc
}

// ComposedPolicy returns the underlying ComposedPolicy tree.
func (c *ComposedVHTLCPolicy) ComposedPolicy() *ComposedPolicy {
	return c.composed
}

// OutputKey computes the taproot output key for the composed vHTLC output.
func (c *ComposedVHTLCPolicy) OutputKey() *btcec.PublicKey {
	return c.composed.OutputKey()
}

// PkScript returns the P2TR pkScript for the composed vHTLC output.
func (c *ComposedVHTLCPolicy) PkScript() ([]byte, error) {
	return c.composed.PkScript()
}

// ClaimSpendInfo returns composed spend info for the collaborative Claim leaf.
func (c *ComposedVHTLCPolicy) ClaimSpendInfo() (*SpendInfo, error) {
	return c.composed.SpendInfoForNode(c.vhtlc.ClaimClosure)
}

// RefundSpendInfo returns composed spend info for the collaborative Refund
// leaf.
func (c *ComposedVHTLCPolicy) RefundSpendInfo() (*SpendInfo, error) {
	return c.composed.SpendInfoForNode(c.vhtlc.RefundClosure)
}

// RefundWithoutReceiverSpendInfo returns composed spend info for the CLTV
// collaborative RefundWithoutReceiver leaf.
func (c *ComposedVHTLCPolicy) RefundWithoutReceiverSpendInfo() (*SpendInfo,
	error) {

	return c.composed.SpendInfoForNode(
		c.vhtlc.RefundWithoutReceiverClosure,
	)
}

// UnilateralClaimSpendInfo returns composed spend info for the unilateral
// Claim leaf.
func (c *ComposedVHTLCPolicy) UnilateralClaimSpendInfo() (*SpendInfo, error) {
	return c.composed.SpendInfoForNode(
		c.vhtlc.UnilateralClaimClosure,
	)
}

// UnilateralRefundSpendInfo returns composed spend info for the unilateral
// Refund leaf.
func (c *ComposedVHTLCPolicy) UnilateralRefundSpendInfo() (*SpendInfo, error) {
	return c.composed.SpendInfoForNode(
		c.vhtlc.UnilateralRefundClosure,
	)
}

// UnilateralRefundWithoutReceiverSpendInfo returns composed spend info for
// the unilateral RefundWithoutReceiver leaf.
func (c *ComposedVHTLCPolicy) UnilateralRefundWithoutReceiverSpendInfo() (
	*SpendInfo, error) {

	return c.composed.SpendInfoForNode(
		c.vhtlc.UnilateralRefundWithoutReceiverClosure,
	)
}

// ClaimPath returns a composed SpendPath for claiming via the collaborative
// hashlock leaf.
func (c *ComposedVHTLCPolicy) ClaimPath(preimage lntypes.Preimage) (*SpendPath,
	error) {

	if !preimage.Matches(c.vhtlc.PreimageHash) {
		return nil, fmt.Errorf("preimage does not match policy hash")
	}

	return c.composed.SpendPathForNode(
		c.vhtlc.ClaimClosure, [][]byte{
			preimage[:],
		},
	)
}

// UnilateralClaimPath returns a composed SpendPath for claiming via the
// receiver-only CSV hashlock leaf.
func (c *ComposedVHTLCPolicy) UnilateralClaimPath(preimage lntypes.Preimage) (
	*SpendPath, error) {

	if !preimage.Matches(c.vhtlc.PreimageHash) {
		return nil, fmt.Errorf("preimage does not match policy hash")
	}

	return c.composed.SpendPathForNode(
		c.vhtlc.UnilateralClaimClosure, [][]byte{
			preimage[:],
		},
	)
}

// RefundPath returns a composed SpendPath for the collaborative refund leaf.
func (c *ComposedVHTLCPolicy) RefundPath() (*SpendPath, error) {
	return c.composed.SpendPathForNode(c.vhtlc.RefundClosure, nil)
}

// RefundWithoutReceiverPath returns a composed SpendPath for the CLTV-gated
// collaborative refund without receiver leaf.
func (c *ComposedVHTLCPolicy) RefundWithoutReceiverPath() (*SpendPath, error) {
	return c.composed.SpendPathForNode(
		c.vhtlc.RefundWithoutReceiverClosure, nil,
	)
}

// UnilateralRefundPath returns a composed SpendPath for the unilateral CSV
// refund leaf.
func (c *ComposedVHTLCPolicy) UnilateralRefundPath() (*SpendPath, error) {
	return c.composed.SpendPathForNode(
		c.vhtlc.UnilateralRefundClosure, nil,
	)
}

// UnilateralRefundWithoutReceiverPath returns a composed SpendPath for the
// sender-only CSV+CLTV refund leaf.
func (c *ComposedVHTLCPolicy) UnilateralRefundWithoutReceiverPath() (*SpendPath,
	error) {

	return c.composed.SpendPathForNode(
		c.vhtlc.UnilateralRefundWithoutReceiverClosure, nil,
	)
}

// validate checks that all required fields are populated.
func (opts *VHTLCOpts) validate() error {
	switch {
	case opts.Sender == nil:
		return fmt.Errorf("vhtlc: sender key is nil")

	case opts.Receiver == nil:
		return fmt.Errorf("vhtlc: receiver key is nil")

	case opts.Server == nil:
		return fmt.Errorf("vhtlc: server key is nil")

	case opts.PreimageHash == lntypes.Hash{}:
		return fmt.Errorf("vhtlc: preimage hash must not be zero")

	case opts.RefundLocktime == 0:
		return fmt.Errorf("vhtlc: refund locktime must be non-zero")

	case opts.UnilateralClaimDelay == 0:
		return fmt.Errorf("vhtlc: unilateral claim delay must be " +
			"non-zero")

	case opts.UnilateralRefundDelay == 0:
		return fmt.Errorf("vhtlc: unilateral refund delay must be " +
			"non-zero")

	case opts.UnilateralRefundWithoutReceiverDelay == 0:
		return fmt.Errorf("vhtlc: unilateral refund without receiver " +
			"delay must be non-zero")
	}

	delays := []struct {
		name  string
		value uint32
	}{
		{
			"unilateral claim delay",
			opts.UnilateralClaimDelay,
		},
		{
			"unilateral refund delay",
			opts.UnilateralRefundDelay,
		},
		{
			"unilateral refund without receiver delay",
			opts.UnilateralRefundWithoutReceiverDelay,
		},
	}
	for _, delay := range delays {
		if err := validateCSVLock(delay.value); err != nil {
			return fmt.Errorf("vhtlc: invalid %s: %w", delay.name,
				err)
		}
	}

	return nil
}

// sha256Condition builds the canonical script prefix for
// SHA256(<witness_item>) == hash with a fixed 32-byte witness item.
func sha256Condition(hash []byte) ([]byte, error) {
	if len(hash) != 32 {
		return nil, fmt.Errorf("sha256 condition requires 32-byte "+
			"hash, got %d", len(hash))
	}

	builder := txscript.NewScriptBuilder()
	builder.AddOp(txscript.OP_SIZE)
	builder.AddInt64(32)
	builder.AddOp(txscript.OP_EQUALVERIFY)
	builder.AddOp(txscript.OP_SHA256)
	builder.AddData(hash)
	builder.AddOp(txscript.OP_EQUALVERIFY)

	return builder.Script()
}
