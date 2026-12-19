package tree

import (
	"bytes"
	"fmt"
	"regexp"
	"testing"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightninglabs/wavelength/internal/leanvectors"
	"github.com/lightninglabs/wavelength/internal/testutils"
	"github.com/lightninglabs/wavelength/lib/arkscript"
	"github.com/stretchr/testify/require"
)

// leanKnownDivergences lists every Lean vector on which the asset tree
// checks are known to disagree with the model, keyed by vector ID, with the
// exact difference the replay reports. Each entry is a tree whose node
// signing tweak commits to a script leaf other than the operator's sweep
// leaf. AssetTreeContext.Validate only checks that a tweak is 32 bytes, and
// ValidateChildScripts derives each child's expected output script from that
// same tweak, so the client accepts an output that anyone can spend through
// the extra leaf before expiry.
var leanKnownDivergences = map[string]leanvectors.Divergence{
	"asset_tree/spendable-root": {
		Diff: leanUnboundAccepted,
		Reason: "root tweak commits to an OP_TRUE leaf beside its " +
			"asset root",
	},
	"asset_tree/spendable-branch": {
		Diff: leanUnboundAccepted,
		Reason: "branch tweak commits to an OP_TRUE leaf beside " +
			"its asset root",
	},
	"asset_tree/spendable-leaf": {
		Diff: leanUnboundAccepted,
		Reason: "leaf tweak commits to an OP_TRUE leaf beside its " +
			"asset root",
	},
	"asset_tree/opaque-branch": {
		Diff: leanUnboundAccepted,
		Reason: "branch tweak is an opaque 32-byte value with no " +
			"sweep leaf preimage",
	},
}

// leanUnboundAccepted is the difference the replay reports when the child
// script check accepts a tree the intended check refuses as unbound.
const leanUnboundAccepted = "scripts accepted, want unbound"

// leanTreeErrors maps each Lean tree rejection class to the message its Go
// site produces. The checks wrap these with the path to the failing node.
var leanTreeErrors = map[string]*regexp.Regexp{
	"noAmount": regexp.MustCompile(`node \S+ has no asset amount$`),
	"tweakLength": regexp.MustCompile(
		`node \S+ signing tweak must be 32 bytes$`,
	),
	"leafRoot": regexp.MustCompile(
		`leaf \S+ asset commitment root must be 32 bytes$`,
	),
	"branchRoot": regexp.MustCompile(
		`branch \S+ has an asset commitment root$`,
	),
	"amountOverflow": regexp.MustCompile(
		`asset amount overflow at node \S+$`,
	),
	"childExceeds": regexp.MustCompile(
		`node \S+ child asset total \d+ exceeds parent amount \d+$`,
	),
	"valueExceeds": regexp.MustCompile(
		`output value \d+ exceeds input value \d+$`,
	),
	"valueShort": regexp.MustCompile(
		`output value \d+ does not equal input value \d+$`,
	),

	// unbound has no production site yet. Any rejection that names the
	// node's signing tweak counts, so a fix that refuses an unbound tweak
	// clears the known divergences rather than moving them.
	"unbound": regexp.MustCompile(`signing tweak`),
}

// leanTreeNode is one node of a tree vector, children in output order.
type leanTreeNode struct {
	Amount   uint64         `json:"amount"`
	Tweak    string         `json:"tweak"`
	Root     string         `json:"root"`
	Slack    int64          `json:"slack"`
	Children []leanTreeNode `json:"children"`
}

// leanTreeVector is one asset tree vector.
type leanTreeVector struct {
	Tree    leanTreeNode       `json:"tree"`
	Value   leanvectors.Result `json:"value"`
	Scripts leanvectors.Result `json:"scripts"`
}

// leanLeafValue is the Bitcoin value of every leaf VTXO output.
const leanLeafValue = 1000

// leanTapBranch returns the BIP-341 TapBranch hash of two child hashes.
func leanTapBranch(a, b chainhash.Hash) chainhash.Hash {
	if bytes.Compare(a[:], b[:]) > 0 {
		a, b = b, a
	}

	return *chainhash.TaggedHash(chainhash.TagTapBranch, a[:], b[:])
}

// leanTreeBuilder turns an abstract tree vector into a real tree.
type leanTreeBuilder struct {
	t        *testing.T
	operator *btcec.PublicKey
	ctx      *AssetTreeContext
	next     int
}

// builtNode is a node whose input is assigned once its parent's TXID is
// known.
type builtNode struct {
	node     *Node
	spec     leanTreeNode
	index    int
	tweak    []byte
	value    int64
	children []*builtNode
}

// tweakFor renders the abstract tweak of node index as bytes. The bound
// tweak is the one the asset tree materializer builds: the sweep leaf beside
// the node's asset root.
func (b *leanTreeBuilder) tweakFor(kind string, index int) []byte {
	assetRoot := chainhash.HashH(
		[]byte(
			fmt.Sprintf("asset-root-%d", index),
		),
	)
	sweepLeaf := txscript.NewBaseTapLeaf([]byte{
		txscript.OP_16, txscript.OP_CHECKSEQUENCEVERIFY,
		txscript.OP_DROP, txscript.OP_TRUE,
	}).TapHash()
	opTrueLeaf := txscript.NewBaseTapLeaf([]byte{txscript.OP_TRUE}).
		TapHash()

	var tweak chainhash.Hash
	switch kind {
	case "bound":
		tweak = leanTapBranch(sweepLeaf, assetRoot)

	case "spendable":
		tweak = leanTapBranch(opTrueLeaf, assetRoot)

	case "opaque":
		tweak = chainhash.HashH([]byte(fmt.Sprintf("opaque-%d", index)))

	case "short":
		return bytes.Repeat([]byte{0x01}, chainhash.HashSize-1)

	default:
		b.t.Fatalf("unknown Lean tweak %q", kind)
	}

	return tweak[:]
}

// build creates the node, its outputs, and its subtree, bottom up, and
// returns it with the value of the input it must spend.
func (b *leanTreeBuilder) build(spec leanTreeNode) *builtNode {
	index := b.next
	b.next++

	owner, _ := testutils.CreateKey(int32(index + 2))
	built := &builtNode{
		node: &Node{
			CoSigners: []*btcec.PublicKey{
				b.operator,
				owner,
			},
			Children: make(map[uint32]*Node),
		},
		spec:  spec,
		index: index,
		tweak: b.tweakFor(spec.Tweak, index),
	}

	var total int64
	if len(spec.Children) == 0 {
		built.node.Outputs = append(
			built.node.Outputs,
			wire.NewTxOut(
				leanLeafValue,
				append(
					[]byte{
						txscript.OP_1,
						txscript.OP_DATA_32,
					},
					bytes.Repeat([]byte{0x02}, 32)...,
				),
			),
		)
		total = leanLeafValue
	}
	for idx, childSpec := range spec.Children {
		child := b.build(childSpec)
		built.children = append(built.children, child)
		built.node.Children[uint32(idx)] = child.node
		built.node.Outputs = append(
			built.node.Outputs,
			wire.NewTxOut(
				child.value, b.childScript(child),
			),
		)
		total += child.value
	}
	built.node.Outputs = append(
		built.node.Outputs, arkscript.AnchorOutput(),
	)

	// The slack is the output total less the input value, so a non-zero
	// slack makes this node, and only this node, unbalanced.
	built.value = total - spec.Slack

	return built
}

// childScript is the parent output that funds child: P2TR of the child's
// cosigners under the child's own tweak, as ValidateChildScripts expects. A
// tweak it cannot use gets a placeholder, which the context check rejects
// first.
func (b *leanTreeBuilder) childScript(child *builtNode) []byte {
	key, err := ComputeFinalKey(child.node.CoSigners, child.tweak)
	if err != nil {
		return []byte{txscript.OP_1, txscript.OP_DATA_32}
	}
	script, err := txscript.PayToTaprootScript(key)
	require.NoError(b.t, err)

	return script
}

// assign sets each node's input top down and records its asset context.
func (b *leanTreeBuilder) assign(built *builtNode, input wire.OutPoint) {
	built.node.Input = input
	b.ctx.SetNodeAssetAmount(built.node, built.spec.Amount)
	b.ctx.SetSigningTweak(input, built.tweak)

	assetRoot := chainhash.HashH(
		[]byte(
			fmt.Sprintf("asset-root-%d", built.index),
		),
	)
	switch built.spec.Root {
	case "present":
		b.ctx.SetLeafAssetRoot(input, assetRoot[:])

	case "short":
		b.ctx.SetLeafAssetRoot(input, assetRoot[:chainhash.HashSize-1])
	}

	txid, err := built.node.TXID()
	require.NoError(b.t, err)
	for idx, child := range built.children {
		b.assign(child, wire.OutPoint{Hash: txid, Index: uint32(idx)})
	}
}

// buildLeanTree materializes a tree vector.
func buildLeanTree(t *testing.T, spec leanTreeNode) *Tree {
	operator, _ := testutils.CreateKey(1)
	builder := &leanTreeBuilder{
		t:        t,
		operator: operator,
		ctx:      NewAssetTreeContext(),
	}
	builder.ctx.SetAssetRef("asset")

	root := builder.build(spec)
	batchOutpoint := wire.OutPoint{
		Hash: chainhash.HashH([]byte("batch")), Index: 0,
	}
	builder.assign(root, batchOutpoint)

	return &Tree{
		Root:          root.node,
		BatchOutpoint: batchOutpoint,
		BatchOutput: wire.NewTxOut(
			root.value, builder.childScript(root),
		),
		AssetContext: builder.ctx,
	}
}

// matchLeanTreeResult compares a Go error against a vector's expected
// result.
func matchLeanTreeResult(check string, result leanvectors.Result,
	err error) string {

	if result.Err == nil {
		if err != nil {
			return fmt.Sprintf("%s rejected with %q, want "+
				"acceptance", check, err)
		}

		return ""
	}
	if err == nil {
		return fmt.Sprintf("%s accepted, want %s", check, *result.Err)
	}

	pattern, ok := leanTreeErrors[*result.Err]
	if !ok {
		return fmt.Sprintf("%s: unknown Lean error class %s", check,
			*result.Err)
	}
	if !pattern.MatchString(err.Error()) {
		return fmt.Sprintf("%s error %q, want %s", check, err,
			*result.Err)
	}

	return ""
}

// TestLeanAssetVectors replays the Lean asset tree vectors through
// ValidateValueConservation and ValidateChildScripts, which runs
// AssetTreeContext.Validate first. The scripts expectation is the intended
// check, which also requires every node tweak to commit only to the sweep
// leaf and the node's asset root. The set of disagreements must equal
// leanKnownDivergences exactly.
func TestLeanAssetVectors(t *testing.T) {
	t.Parallel()

	divergences := make(map[string]string)
	for _, vector := range leanvectors.Load(t, "asset_tree") {
		var v leanTreeVector
		vector.Decode(t, &v)

		tree := buildLeanTree(t, v.Tree)
		diff := matchLeanTreeResult(
			"value", v.Value, tree.ValidateValueConservation(),
		)
		if scriptsDiff := matchLeanTreeResult(
			"scripts", v.Scripts, tree.ValidateChildScripts(),
		); scriptsDiff != "" {

			diff += scriptsDiff
		}
		if diff != "" {
			divergences[vector.ID] = diff
		}
	}

	leanvectors.CheckDivergences(t, divergences, leanKnownDivergences)
}
