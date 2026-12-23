package tapassets

import (
	"bytes"
	"testing"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightninglabs/taproot-assets/asset"
	"github.com/lightninglabs/taproot-assets/commitment"
	"github.com/lightninglabs/taproot-assets/proof"
	"github.com/lightninglabs/wavelength/lib/arkscript"
	"github.com/lightninglabs/wavelength/lib/tree"
	"github.com/stretchr/testify/require"
)

// opTrueLeaf is an immediately spendable tapscript leaf.
var opTrueLeaf = txscript.NewBaseTapLeaf([]byte{txscript.OP_TRUE})

// realCommitment is a real Taproot Asset commitment holding one asset, and
// the proof of that asset inside it.
type realCommitment struct {
	asset      *asset.Asset
	commitment *commitment.TapCommitment
	proof      *commitment.Proof
}

// newRealCommitment commits a random asset the way tapd anchors one.
func newRealCommitment(t *testing.T) *realCommitment {
	t.Helper()

	newAsset := asset.RandAsset(t, asset.Normal)
	version := commitment.TapCommitmentV2
	tapCommitment, err := commitment.FromAssets(&version, newAsset)
	require.NoError(t, err)
	_, commitmentProof, err := tapCommitment.Proof(
		newAsset.TapCommitmentKey(), newAsset.AssetCommitmentKey(),
	)
	require.NoError(t, err)

	return &realCommitment{
		asset:      newAsset,
		commitment: tapCommitment,
		proof:      commitmentProof,
	}
}

// leafHash is the commitment's tapscript leaf hash, the asset root an honest
// operator sends for the output.
func (c *realCommitment) leafHash() chainhash.Hash {
	return c.commitment.TapLeaf().TapHash()
}

// hiddenRoot is the asset root a malicious operator sends instead: a branch
// that hides an OP_TRUE leaf beside the real commitment leaf.
func (c *realCommitment) hiddenRoot() chainhash.Hash {
	return arkscript.TapBranchHash(opTrueLeaf.TapHash(), c.leafHash())
}

// verifyInclusion runs tapd's proof checks for the asset anchored in output
// under internalKey, with sibling beside the commitment leaf. Every step of a
// client's proof path runs these checks on the step's anchor output. They
// read only the output's key, so a one-output transaction stands in for the
// round transaction, which the client binds separately by its TXID.
func (c *realCommitment) verifyInclusion(output *wire.TxOut,
	internalKey *btcec.PublicKey,
	sibling *commitment.TapscriptPreimage) error {

	assetProof := &proof.Proof{
		AnchorTx: wire.MsgTx{
			Version: 2,
			TxOut: []*wire.TxOut{
				output,
			},
		},
		Asset: *c.asset.Copy(),
		InclusionProof: proof.TaprootProof{
			OutputIndex: 0,
			InternalKey: internalKey,
			CommitmentProof: &proof.CommitmentProof{
				Proof:              *c.proof,
				TapSiblingPreimage: sibling,
			},
		},
	}
	_, err := assetProof.VerifyProofs()

	return err
}

// hashNode is a tapscript node known only by its hash, enough to serialize a
// branch preimage.
type hashNode chainhash.Hash

// TapHash returns the node's hash.
func (h hashNode) TapHash() chainhash.Hash {
	return chainhash.Hash(h)
}

// Left returns nil, since only the node's hash is known.
func (h hashNode) Left() txscript.TapNode {
	return nil
}

// Right returns nil, since only the node's hash is known.
func (h hashNode) Right() txscript.TapNode {
	return nil
}

// boundOutput is one asset-bearing output with a fixed script beside its asset
// root: the sweep leaf for a tree output, or the VTXO policy for a leaf's VTXO.
type boundOutput struct {
	// output is the output being proven.
	output *wire.TxOut

	// internalKey is the output's taproot internal key.
	internalKey *btcec.PublicKey

	// fixedRoot is the tapscript root of the script beside the asset
	// root, which the client derives itself.
	fixedRoot chainhash.Hash

	// fixedSibling is that script as the tapd sibling preimage an honest
	// operator attaches to the output's proof.
	fixedSibling *commitment.TapscriptPreimage
}

// spendThroughOPTrue spends the output through an OP_TRUE leaf hidden one
// level below the asset root, next to the commitment leaf, with no signature
// from anyone.
func (b *boundOutput) spendThroughOPTrue(t *testing.T,
	commitmentLeaf chainhash.Hash) error {

	t.Helper()

	// The OP_TRUE leaf sits at depth two: its sibling is the commitment
	// leaf, and their branch's sibling is the fixed script.
	controlBlock := txscript.ControlBlock{
		InternalKey: b.internalKey,
		LeafVersion: txscript.BaseLeafVersion,
		InclusionProof: bytes.Join(
			[][]byte{
				commitmentLeaf[:],
				b.fixedRoot[:],
			},
			nil,
		),
	}
	outputKey := txscript.ComputeTaprootOutputKey(
		b.internalKey, controlBlock.RootHash(opTrueLeaf.Script),
	)

	// A compressed key with an odd y coordinate is prefixed with 0x03.
	controlBlock.OutputKeyYIsOdd = outputKey.SerializeCompressed()[0] ==
		0x03
	controlBytes, err := controlBlock.ToBytes()
	require.NoError(t, err)

	spend := wire.NewMsgTx(2)
	spend.AddTxIn(&wire.TxIn{
		Witness: wire.TxWitness{
			opTrueLeaf.Script, controlBytes,
		},
	})
	spend.AddTxOut(arkscript.AnchorOutput())

	prevOuts := txscript.NewCannedPrevOutputFetcher(
		b.output.PkScript, b.output.Value,
	)
	engine, err := txscript.NewEngine(
		b.output.PkScript, spend, 0, txscript.StandardVerifyFlags, nil,
		txscript.NewTxSigHashes(spend, prevOuts), b.output.Value,
		prevOuts,
	)
	require.NoError(t, err)

	return engine.Execute()
}

// siblingCandidates are the tapscript siblings an operator could attach to a
// proof for an output hiding an OP_TRUE leaf: the honest sibling, the OP_TRUE
// leaf itself, the branch of both, and none.
func (b *boundOutput) siblingCandidates(
	t *testing.T) map[string]*commitment.TapscriptPreimage {

	t.Helper()

	opTrue, err := commitment.NewPreimageFromLeaf(opTrueLeaf)
	require.NoError(t, err)
	both := commitment.NewPreimageFromBranch(
		txscript.NewTapBranch(
			hashNode(b.fixedRoot), opTrueLeaf,
		),
	)

	return map[string]*commitment.TapscriptPreimage{
		"fixed sibling":   b.fixedSibling,
		"op_true sibling": opTrue,
		"branch sibling":  &both,
		"no sibling":      nil,
	}
}

// assetRootTree is a depth-two asset tree over four leaves whose outputs
// commit to real Taproot Asset commitments beside the sweep leaf.
type assetRootTree struct {
	tree        *tree.Tree
	sweepLeaf   txscript.TapLeaf
	commitments map[*tree.Node]*realCommitment
	assetRoots  map[*tree.Node]chainhash.Hash
}

// newAssetRootTree builds the tree the way the materializer does: each output
// pays the spending node's MuSig2 key tweaked by TapBranch(sweep leaf, asset
// root), and the context carries each node's input asset root. If hidden is
// not nil, the operator sends the hidden root for the output funding that
// node and tweaks the output to match, so every tweak still derives from the
// wire.
func newAssetRootTree(t *testing.T,
	hidden func(*tree.Tree) *tree.Node) *assetRootTree {

	t.Helper()

	operatorKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	leaves := make([]tree.LeafDescriptor, 4)
	var total btcutil.Amount
	for i := range leaves {
		ownerKey, err := btcec.NewPrivateKey()
		require.NoError(t, err)
		leaves[i] = tree.LeafDescriptor{
			Amount: 10_000,
			PkScript: []byte{
				txscript.OP_TRUE, byte(i),
			},
			CoSignerKey: ownerKey.PubKey(),
			AssetAmount: 1,
		}
		total += leaves[i].Amount
	}

	sweepLeaf, err := arkscript.UnilateralCSVTimeoutTapLeaf(
		operatorKey.PubKey(), 144,
	)
	require.NoError(t, err)
	sweepRoot := sweepLeaf.TapHash()

	assetTree, err := tree.NewTree(
		wire.OutPoint{
			Hash: chainhash.HashH([]byte("commitment")),
		}, &wire.TxOut{
			Value: int64(total),
		},
		leaves,
		operatorKey.PubKey(),
		sweepRoot[:],
		2,
	)
	require.NoError(t, err)
	require.Equal(t, 3, assetTree.Depth())

	var hiddenNode *tree.Node
	if hidden != nil {
		hiddenNode = hidden(assetTree)
	}

	r := &assetRootTree{
		tree:        assetTree,
		sweepLeaf:   sweepLeaf,
		commitments: make(map[*tree.Node]*realCommitment),
		assetRoots:  make(map[*tree.Node]chainhash.Hash),
	}
	for node := range assetTree.Root.NodesIter() {
		anchored := newRealCommitment(t)
		r.commitments[node] = anchored
		r.assetRoots[node] = anchored.leafHash()
		if node == hiddenNode {
			r.assetRoots[node] = anchored.hiddenRoot()
		}
	}

	// fundingScript is the script of the output that funds node, tweaked
	// by the asset root the operator sends for it.
	fundingScript := func(node *tree.Node) []byte {
		assetRoot := r.assetRoots[node]
		tweak, err := tree.AssetSigningTweak(
			sweepRoot[:], assetRoot[:],
		)
		require.NoError(t, err)
		key, err := tree.ComputeFinalKey(node.CoSigners, tweak)
		require.NoError(t, err)
		script, err := txscript.PayToTaprootScript(key)
		require.NoError(t, err)

		return script
	}

	// Rewrite each output top down, since a child's input is its parent's
	// TXID, which commits to the parent's outputs.
	var relink func(node *tree.Node)
	relink = func(node *tree.Node) {
		for outputIdx, child := range node.Children {
			node.Outputs[outputIdx].PkScript = fundingScript(child)
		}
		txid, err := node.TXID()
		require.NoError(t, err)
		for outputIdx, child := range node.Children {
			child.Input = wire.OutPoint{
				Hash:  txid,
				Index: outputIdx,
			}
			relink(child)
		}
	}
	assetTree.BatchOutput.PkScript = fundingScript(assetTree.Root)
	relink(assetTree.Root)

	assetCtx := tree.NewAssetTreeContext()
	assetCtx.SetAssetRef("asset")
	for node := range assetTree.Root.NodesIter() {
		assetRoot := r.assetRoots[node]
		assetCtx.SetInputAssetRoot(node.Input, assetRoot[:])
		assetCtx.SetNodeAssetAmount(
			node,
			uint64(
				len(
					node.GetLeafNodes(),
				),
			),
		)
		if node.IsLeaf() {
			leafRoot := chainhash.HashH(assetRoot[:])
			assetCtx.SetLeafAssetRoot(node.Input, leafRoot[:])
		}
	}
	assetTree.AssetContext = assetCtx

	return r
}

// fundingOutput returns the output that funds node, with the key and sweep
// leaf an honest proof of it carries.
func (r *assetRootTree) fundingOutput(t *testing.T,
	node *tree.Node) *boundOutput {

	t.Helper()

	internalKey, err := tree.ComputeInternalKey(node.CoSigners)
	require.NoError(t, err)
	sweepPreimage, err := commitment.NewPreimageFromLeaf(r.sweepLeaf)
	require.NoError(t, err)
	bound := &boundOutput{
		internalKey:  internalKey,
		fixedRoot:    r.sweepLeaf.TapHash(),
		fixedSibling: sweepPreimage,
	}

	if node == r.tree.Root {
		bound.output = r.tree.BatchOutput

		return bound
	}
	for parent := range r.tree.Root.NodesIter() {
		for outputIdx, child := range parent.Children {
			if child == node {
				bound.output = parent.Outputs[outputIdx]

				return bound
			}
		}
	}
	t.Fatalf("node %s has no parent", node.Input)

	return nil
}

// newVTXOOutput builds a leaf's VTXO output: the client's standard VTXO
// policy composed beside assetRoot, as the client derives it from the leaf
// asset root the operator sends.
func newVTXOOutput(t *testing.T, assetRoot chainhash.Hash) *boundOutput {
	t.Helper()

	clientKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	operatorKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	policyBytes, err := arkscript.EncodeStandardVTXOTemplate(
		clientKey.PubKey(), operatorKey.PubKey(), 144,
	)
	require.NoError(t, err)
	template, err := arkscript.DecodePolicyTemplate(policyBytes)
	require.NoError(t, err)
	compiled, err := template.Compile()
	require.NoError(t, err)
	composed, err := arkscript.ComposeWithSiblingRoot(compiled, assetRoot)
	require.NoError(t, err)
	pkScript, err := composed.PkScript()
	require.NoError(t, err)

	// An honest operator anchors the asset with the policy's root branch
	// as the commitment leaf's sibling.
	left, right, ok := compiled.RootBranchHashes()
	require.True(t, ok)
	policyBranch := txscript.NewTapBranch(hashNode(left), hashNode(right))
	require.Equal(
		t, composed.PolicyRoot, policyBranch.TapHash(),
		"policy branch must rebuild the policy root",
	)
	policyPreimage := commitment.NewPreimageFromBranch(policyBranch)

	return &boundOutput{
		output: &wire.TxOut{
			Value:    10_000,
			PkScript: pkScript,
		},
		internalKey:  composed.InternalKey,
		fixedRoot:    composed.PolicyRoot,
		fixedSibling: &policyPreimage,
	}
}

// TestAssetRootBoundByAnchorProof shows how a client's round checks bind the
// asset root the operator sends for each output on its path. The tree's
// script check derives every tweak as TapBranch(sweep leaf, asset root), but
// the asset root is an opaque hash: an operator can send TapBranch(OP_TRUE
// leaf, real commitment leaf), tweak the output to match, and the output is
// then spendable by anyone through the OP_TRUE leaf. The client refuses such
// a tree because every step of its asset's proof path, one per output from
// the batch output down to the VTXO, must prove the asset's commitment leaf
// beside a single sibling in that output. Taproot's commitment binding forces
// TapBranch(commitment leaf, sibling) to equal TapBranch(sweep leaf, asset
// root), so the asset root must be the commitment leaf itself. No sibling an
// operator can attach makes the proof verify against the hostile output.
func TestAssetRootBoundByAnchorProof(t *testing.T) {
	t.Parallel()

	treeTests := []struct {
		name   string
		hidden func(*tree.Tree) *tree.Node
	}{{
		name: "batch output",
		hidden: func(tr *tree.Tree) *tree.Node {
			return tr.Root
		},
	}, {
		name: "branch output",
		hidden: func(tr *tree.Tree) *tree.Node {
			return tr.Root.Children[1]
		},
	}, {
		name: "leaf output",
		hidden: func(tr *tree.Tree) *tree.Node {
			return tr.Root.Children[0].Children[1]
		},
	}}

	// The honest tree passes the script check, every output's proof
	// verifies with the sweep leaf as its sibling, and no output can be
	// spent through an OP_TRUE leaf.
	honest := newAssetRootTree(t, nil)
	require.NoError(t, honest.tree.ValidateScripts())
	for _, test := range treeTests {
		node := test.hidden(honest.tree)
		output := honest.fundingOutput(t, node)
		anchored := honest.commitments[node]
		require.NoError(
			t, anchored.verifyInclusion(
				output.output, output.internalKey,
				output.fixedSibling,
			),
			test.name,
		)
		require.Error(
			t,
			output.spendThroughOPTrue(
				t, anchored.leafHash(),
			),
			test.name,
		)
	}

	for _, test := range treeTests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			hostile := newAssetRootTree(t, test.hidden)
			node := test.hidden(hostile.tree)
			output := hostile.fundingOutput(t, node)
			anchored := hostile.commitments[node]

			// The hostile tree passes the script check, because
			// its tweak really is TapBranch(sweep leaf, asset
			// root), and the hidden leaf lets anyone spend the
			// output.
			require.NoError(t, hostile.tree.ValidateScripts())
			require.NoError(
				t,
				output.spendThroughOPTrue(
					t, anchored.leafHash(),
				),
			)

			// No proof of the asset in that output verifies.
			for name, sibling := range output.siblingCandidates(t) {
				err := anchored.verifyInclusion(
					output.output, output.internalKey,
					sibling,
				)
				require.ErrorContains(
					t, err, "invalid inclusion proof", name,
				)
			}
		})
	}

	// The VTXO output composes the client's own policy beside the leaf
	// asset root, so the same binding holds with the policy in place of
	// the sweep leaf.
	t.Run("vtxo output", func(t *testing.T) {
		t.Parallel()

		anchored := newRealCommitment(t)
		honestVTXO := newVTXOOutput(t, anchored.leafHash())
		require.NoError(
			t, anchored.verifyInclusion(
				honestVTXO.output, honestVTXO.internalKey,
				honestVTXO.fixedSibling,
			),
		)
		require.Error(
			t,
			honestVTXO.spendThroughOPTrue(
				t, anchored.leafHash(),
			),
		)

		hostileVTXO := newVTXOOutput(t, anchored.hiddenRoot())
		require.NoError(
			t,
			hostileVTXO.spendThroughOPTrue(
				t, anchored.leafHash(),
			),
		)
		for name, sibling := range hostileVTXO.siblingCandidates(t) {
			err := anchored.verifyInclusion(
				hostileVTXO.output, hostileVTXO.internalKey,
				sibling,
			)
			require.ErrorContains(
				t, err, "invalid inclusion proof", name,
			)
		}
	})
}
