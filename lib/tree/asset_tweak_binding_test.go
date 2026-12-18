package tree

import (
	"fmt"
	"testing"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightninglabs/wavelength/lib/arkscript"
	"github.com/stretchr/testify/require"
)

// hiddenLeafScript is an immediately spendable tapscript leaf.
var hiddenLeafScript = []byte{txscript.OP_TRUE}

// hiddenLeafTree is a depth-two asset tree over four leaves whose nodes are
// cosigned by the operator and every owner below them.
type hiddenLeafTree struct {
	tree       *Tree
	assetRoots map[*Node]chainhash.Hash
}

// newHiddenLeafTree builds the tree and gives each output the script the
// materializer gives it: P2TR of the spending node's MuSig2 key, tweaked by the
// sweep leaf beside the output's asset root. If hidden is not nil, the output
// that funds it instead commits to an OP_TRUE leaf beside its asset root,
// which is the tree a malicious operator would send.
func newHiddenLeafTree(t *testing.T, hidden func(*Tree) *Node) *hiddenLeafTree {
	t.Helper()

	_, operatorKey := createTestKey(t)
	leaves := make([]LeafDescriptor, 4)
	for i := range leaves {
		_, ownerKey := createTestKey(t)
		leaves[i] = LeafDescriptor{
			Amount: 10_000,
			PkScript: []byte{
				txscript.OP_TRUE, byte(i),
			},
			CoSignerKey: ownerKey,
			AssetAmount: 1,
		}
	}

	sweepLeaf, err := arkscript.UnilateralCSVTimeoutTapLeaf(
		operatorKey, 144,
	)
	require.NoError(t, err)
	sweepRoot := sweepLeaf.TapHash()

	assetTree, err := NewTree(
		wire.OutPoint{
			Hash: chainhash.HashH([]byte("commitment")),
		}, &wire.TxOut{
			Value: sumLeafAmounts(leaves),
		},
		leaves,
		operatorKey,
		sweepRoot[:],
		2,
	)
	require.NoError(t, err)
	require.Equal(t, 3, assetTree.Depth())

	var hiddenNode *Node
	if hidden != nil {
		hiddenNode = hidden(assetTree)
	}

	h := &hiddenLeafTree{
		tree:       assetTree,
		assetRoots: make(map[*Node]chainhash.Hash),
	}
	idx := 0
	for node := range assetTree.Root.NodesIter() {
		h.assetRoots[node] = chainhash.HashH(
			[]byte(
				fmt.Sprintf("asset-root-%d", idx),
			),
		)
		idx++
	}

	// fundingScript is the script of the output that funds node.
	fundingScript := func(node *Node) []byte {
		sibling := sweepRoot
		if node == hiddenNode {
			sibling = txscript.NewBaseTapLeaf(
				hiddenLeafScript,
			).TapHash()
		}
		tweak := arkscript.TapBranchHash(sibling, h.assetRoots[node])
		key, err := ComputeFinalKey(node.CoSigners, tweak[:])
		require.NoError(t, err)
		script, err := txscript.PayToTaprootScript(key)
		require.NoError(t, err)

		return script
	}

	// Rewrite each output top down, since a child's input is its parent's
	// TXID, which commits to the parent's outputs.
	var relink func(node *Node)
	relink = func(node *Node) {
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

	// The operator sends only each node's input asset root. Every tweak is
	// derived from it.
	assetCtx := NewAssetTreeContext()
	assetCtx.SetAssetRef("asset")
	for node := range assetTree.Root.NodesIter() {
		assetRoot := h.assetRoots[node]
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

	return h
}

// fundingOutput returns the outpoint and output that fund node.
func (h *hiddenLeafTree) fundingOutput(t *testing.T, node *Node) (wire.OutPoint,
	*wire.TxOut) {

	t.Helper()

	if node == h.tree.Root {
		return h.tree.BatchOutpoint, h.tree.BatchOutput
	}
	for parent := range h.tree.Root.NodesIter() {
		for outputIdx, child := range parent.Children {
			if child == node {
				return child.Input, parent.Outputs[outputIdx]
			}
		}
	}
	t.Fatalf("node %s has no parent", node.Input)

	return wire.OutPoint{}, nil
}

// spendThroughHiddenLeaf spends node's funding output through the OP_TRUE
// leaf beside its asset root, with no signature from anyone.
func (h *hiddenLeafTree) spendThroughHiddenLeaf(t *testing.T,
	node *Node) error {

	t.Helper()

	outpoint, output := h.fundingOutput(t, node)
	internalKey, err := ComputeInternalKey(node.CoSigners)
	require.NoError(t, err)
	assetRoot := h.assetRoots[node]
	controlBlock := txscript.ControlBlock{
		InternalKey:    internalKey,
		LeafVersion:    txscript.BaseLeafVersion,
		InclusionProof: assetRoot[:],
	}
	controlBlock.OutputKeyYIsOdd = h.outputKeyYIsOdd(
		t, internalKey, controlBlock.RootHash(hiddenLeafScript),
	)
	controlBytes, err := controlBlock.ToBytes()
	require.NoError(t, err)

	spend := wire.NewMsgTx(2)
	spend.AddTxIn(&wire.TxIn{
		PreviousOutPoint: outpoint,
		Witness: wire.TxWitness{
			hiddenLeafScript, controlBytes,
		},
	})
	spend.AddTxOut(arkscript.AnchorOutput())

	prevOuts := txscript.NewCannedPrevOutputFetcher(
		output.PkScript, output.Value,
	)
	engine, err := txscript.NewEngine(
		output.PkScript, spend, 0, txscript.StandardVerifyFlags, nil,
		txscript.NewTxSigHashes(spend, prevOuts), output.Value,
		prevOuts,
	)
	require.NoError(t, err)

	return engine.Execute()
}

// outputKeyYIsOdd reports the parity of the taproot output key for
// internalKey and merkleRoot.
func (h *hiddenLeafTree) outputKeyYIsOdd(t *testing.T,
	internalKey *btcec.PublicKey, merkleRoot []byte) bool {

	t.Helper()

	outputKey := txscript.ComputeTaprootOutputKey(internalKey, merkleRoot)

	// A compressed key with an odd y coordinate is prefixed with 0x03.
	return outputKey.SerializeCompressed()[0] == 0x03
}

// TestAssetTreeRefusesHiddenLeaf builds real MuSig2 asset trees in which the
// output funding the root, a branch, or a leaf commits to an OP_TRUE leaf
// beside its asset root. Anyone could spend such an output as soon as it
// confirms, taking the asset and its Bitcoin carrier before expiry. The
// round-time script check must refuse each of them, while the tree the
// materializer builds passes.
func TestAssetTreeRefusesHiddenLeaf(t *testing.T) {
	t.Parallel()

	bound := newHiddenLeafTree(t, nil)
	require.NoError(t, bound.tree.ValidateScripts())
	require.NoError(t, bound.tree.ValidateValueConservation())

	// The bound tree's outputs cannot be spent through an OP_TRUE leaf.
	require.Error(t, bound.spendThroughHiddenLeaf(t, bound.tree.Root))

	tests := []struct {
		name   string
		hidden func(*Tree) *Node
	}{{
		name: "root",
		hidden: func(tr *Tree) *Node {
			return tr.Root
		},
	}, {
		name: "branch",
		hidden: func(tr *Tree) *Node {
			return tr.Root.Children[1]
		},
	}, {
		name: "leaf",
		hidden: func(tr *Tree) *Node {
			return tr.Root.Children[0].Children[1]
		},
	}}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			h := newHiddenLeafTree(t, test.hidden)
			hidden := test.hidden(h.tree)

			// The hostile tree is otherwise well formed, and the
			// hidden leaf really does let anyone spend the output.
			require.NoError(t, h.tree.ValidateValueConservation())
			require.NoError(t, h.spendThroughHiddenLeaf(t, hidden))

			err := h.tree.ValidateScripts()
			require.ErrorContains(
				t, err, "cosigners and signing tweak",
			)
		})
	}
}
