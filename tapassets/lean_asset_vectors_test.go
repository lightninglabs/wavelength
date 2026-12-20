package tapassets

import (
	"fmt"
	"regexp"
	"strings"
	"testing"

	tapsdk "github.com/lightninglabs/tap-sdk"
	"github.com/lightninglabs/tap-sdk/customanchor"
	"github.com/lightninglabs/wavelength/internal/leanvectors"
)

// leanKnownDivergences lists every Lean vector on which the conservation
// checks are known to disagree with the model, keyed by vector ID, with the
// reason. It is empty: the model transcribes both checks exactly.
var leanKnownDivergences = map[string]leanvectors.Divergence{}

// leanConservationErrors maps each Lean rejection class without an index to
// the message its Go site produces.
var leanConservationErrors = map[string]*regexp.Regexp{
	"inOverflow": regexp.MustCompile(`^asset input amount overflow$`),
	"unknown": regexp.MustCompile(
		`^asset output has an unknown issuance$`,
	),
	"outOverflow": regexp.MustCompile(`^asset output amount overflow$`),
	"mismatch": regexp.MustCompile(
		`^asset issuance amount \d+, want \d+$`,
	),
	"noOutputs": regexp.MustCompile(
		`^sealed package has no asset outputs$`,
	),
	"tooMany": regexp.MustCompile(
		`^asset VTXO carries \d+ issuance pieces, limit 16: `,
	),
	"overflow": regexp.MustCompile(`^asset output amount overflow$`),
	"total": regexp.MustCompile(
		`^asset VTXO holds \d+ units, want \d+$`,
	),
	"depth": regexp.MustCompile(
		`^asset proofs exceed the bounds of an OOR transfer: \d+ ` +
			`unconfirmed steps$`,
	),
	"size": regexp.MustCompile(
		`^asset proofs exceed the bounds of an OOR transfer: proof ` +
			`path is too large$`,
	),
}

// leanIndexedErrors maps each Lean rejection class that names an output
// index to the message its Go site produces, with %s for the index.
var leanIndexedErrors = map[string]string{
	"notInVTXO":  `^asset output %s is not in the VTXO$`,
	"wrongAsset": `^asset output %s holds \S+, want \S+$`,
	"notOpTrue":  `^asset output %s is not OP_TRUE locked$`,
	"wrongRoot": `^asset output %s does not commit to the leaf ` +
		`asset root$`,
}

// matchLeanConservationError reports how err differs from the Lean
// rejection class, or the empty string when it matches.
func matchLeanConservationError(class string, err error) string {
	if err == nil {
		return "accepted, want " + class
	}

	pattern, ok := leanConservationErrors[class]
	if name, idx, found := strings.Cut(class, ":"); found {
		var format string
		format, ok = leanIndexedErrors[name]
		if ok {
			pattern = regexp.MustCompile(fmt.Sprintf(format, idx))
		}
	}
	if !ok {
		return "unknown Lean error class " + class
	}
	if !pattern.MatchString(err.Error()) {
		return fmt.Sprintf("error %q, want %s", err, class)
	}

	return ""
}

// matchLeanResult compares a Go error against a vector's expected result.
func matchLeanResult(result leanvectors.Result, err error) string {
	if result.Err != nil {
		return matchLeanConservationError(*result.Err, err)
	}
	if err != nil {
		return fmt.Sprintf("rejected with %q, want acceptance", err)
	}

	return ""
}

// leanIssuanceID renders a Lean issuance key as a distinct asset ID.
func leanIssuanceID(key uint64) tapsdk.AssetID {
	return tapsdk.AssetID{0x10, byte(key)}
}

// leanIssuanceVector is one issuance conservation vector.
type leanIssuanceVector struct {
	Inputs  [][2]uint64        `json:"inputs"`
	Outputs [][2]uint64        `json:"outputs"`
	Result  leanvectors.Result `json:"result"`
}

// replayIssuanceVector replays one validateIssuanceConservation vector.
func replayIssuanceVector(t *testing.T, vector leanvectors.Vector) string {
	var v leanIssuanceVector
	vector.Decode(t, &v)

	sources := make([]*assetSpendSource, 0, len(v.Inputs))
	for _, piece := range v.Inputs {
		sources = append(sources, &assetSpendSource{
			issuanceID:    leanIssuanceID(piece[0]),
			issuanceKnown: true,
			amount:        piece[1],
		})
	}
	outputs := make([]commitOutput, 0, len(v.Outputs))
	for _, piece := range v.Outputs {
		outputs = append(outputs, commitOutput{
			issuanceID: leanIssuanceID(piece[0]),
			amount:     piece[1],
		})
	}

	return matchLeanResult(
		v.Result, validateIssuanceConservation(sources, outputs),
	)
}

// leanLeafOutput is one leaf asset output in the vector encoding.
type leanLeafOutput struct {
	InVTXO bool   `json:"in_vtxo"`
	RefOK  bool   `json:"ref_ok"`
	OpTrue bool   `json:"op_true"`
	RootOK bool   `json:"root_ok"`
	Amount uint64 `json:"amount"`
}

// leanLeafVector is one checkLeafOutputs vector.
type leanLeafVector struct {
	Outputs []leanLeafOutput   `json:"outputs"`
	Want    uint64             `json:"want"`
	Result  leanvectors.Result `json:"result"`
}

// replayLeafVector replays one checkLeafOutputs vector. Each abstract flag
// picks either the leaf's own value or a different one for that field.
func replayLeafVector(t *testing.T, vector leanvectors.Vector) string {
	var v leanLeafVector
	vector.Decode(t, &v)

	ref := tapsdk.AssetRefFromAssetID(tapsdk.AssetID{0xAA})
	otherRef := tapsdk.AssetRefFromAssetID(tapsdk.AssetID{0xBB})
	leafOutpoint := tapsdk.Outpoint{Txid: tapsdk.Hash{0x01}, Index: 0}
	otherOutpoint := tapsdk.Outpoint{Txid: tapsdk.Hash{0x01}, Index: 1}
	leafRoot := tapsdk.Hash{0x0C}
	otherRoot := tapsdk.Hash{0x0D}

	committed := &commitResult{}
	for idx, out := range v.Outputs {
		output := commitOutput{
			anchorOutpoint: leafOutpoint,
			assetRef:       ref,
			scriptMode:     customanchor.AssetScriptOPTrue,
			opTrueWitness: [][]byte{
				{
					0x01,
				},
			},
			taprootAssetRoot: leafRoot,
			amount:           out.Amount,
		}
		if !out.InVTXO {
			output.anchorOutpoint = otherOutpoint
		}
		if !out.RefOK {
			output.assetRef = otherRef
		}
		// checkLeafOutputs refuses an output that is not an OP_TRUE
		// script key or that has no OP_TRUE witness, so alternate
		// between the two ways of failing that test.
		if !out.OpTrue && idx%2 == 0 {
			output.scriptMode = scriptExternal
		}
		if !out.OpTrue && idx%2 == 1 {
			output.opTrueWitness = nil
		}
		if !out.RootOK {
			output.taprootAssetRoot = otherRoot
		}
		committed.outputs = append(committed.outputs, output)
	}

	return matchLeanResult(
		v.Result, checkLeafOutputs(
			committed, ref, v.Want, leafOutpoint, leafRoot,
		),
	)
}

// replayPathCapacityVector builds a proof path with a confirmed base proof
// and unconfirmed steps of the vector's sizes, and runs
// validateOORPathCapacity on it. The bytes are placeholders: the check reads
// only lengths. Every base proof is a prefix of one shared buffer.
func replayPathCapacityVector(t *testing.T, vector leanvectors.Vector,
	buf []byte) string {

	var v struct {
		Base   int                `json:"base"`
		Steps  []int              `json:"steps"`
		Result leanvectors.Result `json:"result"`
	}
	vector.Decode(t, &v)

	path := &customanchor.ProofPath{ConfirmedBaseProof: buf[:v.Base]}
	for _, size := range v.Steps {
		path.Steps = append(path.Steps, customanchor.ProofPathStep{
			TransitionProof: buf[:size],
		})
	}

	return matchLeanResult(v.Result, validateOORPathCapacity(path))
}

// TestLeanAssetVectors replays the Lean conservation vectors through
// validateIssuanceConservation and checkLeafOutputs, and the path capacity
// vectors through validateOORPathCapacity. The set of disagreements must
// equal leanKnownDivergences exactly.
func TestLeanAssetVectors(t *testing.T) {
	t.Parallel()

	vectors := leanvectors.Load(
		t, "issuance", "leaf_outputs", "path_capacity",
	)
	buf := make([]byte, customanchor.ProofPathMaxSize)

	divergences := make(map[string]string)
	for _, vector := range vectors {
		var diff string
		switch vector.Kind {
		case "issuance":
			diff = replayIssuanceVector(t, vector)

		case "leaf_outputs":
			diff = replayLeafVector(t, vector)

		case "path_capacity":
			diff = replayPathCapacityVector(t, vector, buf)
		}
		if diff != "" {
			divergences[vector.ID] = diff
		}
	}

	leanvectors.CheckDivergences(t, divergences, leanKnownDivergences)
}
