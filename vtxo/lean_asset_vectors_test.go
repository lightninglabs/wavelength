package vtxo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"testing"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightninglabs/tap-sdk/customanchor"
	"github.com/lightninglabs/wavelength/internal/leanvectors"
	"github.com/stretchr/testify/require"
)

// leanKnownDivergences lists every Lean vector on which this package is known
// to disagree with the model, keyed by vector ID, with the exact difference
// the replay reports.
var leanKnownDivergences = map[string]leanvectors.Divergence{
	"admission/live-asset": {
		Diff: `admission "", want "assetTransition"`,
		Reason: "CheckForfeitAdmission admits a live asset VTXO " +
			"for a leave, but the FSM refuses a " +
			"PendingForfeitEvent without AllowAssetTransition",
	},
	"admission/expired-asset": {
		Diff: `admission "", want "assetTransition"`,
		Reason: "CheckForfeitAdmission admits an expired asset " +
			"VTXO for a leave, which the FSM refuses the same way",
	},
	"select_bounded/deep-largest": {
		Diff: leanDepthRefused,
		Reason: "selection orders by units alone and takes a " +
			"piece with no room for two more proof steps",
	},
	"select_bounded/deep-tie": {
		Diff: leanDepthRefused,
		Reason: "selection breaks the unit tie toward a piece with " +
			"no room for two more proof steps",
	},
}

// leanDepthRefused is the difference the replay reports when the transfer
// refuses a selected piece the intended selection would have skipped.
const leanDepthRefused = `rejected with "no room for two proof steps", ` +
	`want acceptance`

// leanVTXOStatuses maps the Lean status names to durable statuses.
var leanVTXOStatuses = map[string]VTXOStatus{
	"live":            VTXOStatusLive,
	"pending_forfeit": VTXOStatusPendingForfeit,
	"forfeiting":      VTXOStatusForfeiting,
	"forfeited":       VTXOStatusForfeited,
	"spent":           VTXOStatusSpent,
	"unilateral_exit": VTXOStatusUnilateralExit,
	"failed":          VTXOStatusFailed,
	"spending":        VTXOStatusSpending,
	"expired":         VTXOStatusExpired,
}

// leanAssetRef is the asset reference every selection vector asks for.
const leanAssetRef = "asset"

// leanDescriptor builds a descriptor in the given status, carrying an asset
// root when isAsset is set.
func leanDescriptor(t *testing.T, status string, isAsset bool) *Descriptor {
	s, ok := leanVTXOStatuses[status]
	require.True(t, ok, "unknown Lean status %q", status)

	desc := &Descriptor{Status: s}
	if isAsset {
		desc.TaprootAssetRoot = &chainhash.Hash{0x01}
	}

	return desc
}

// leanAdmissionClass names the class of a CheckForfeitAdmission result.
func leanAdmissionClass(err error) string {
	switch {
	case err == nil:
		return ""

	case errors.Is(err, ErrForfeitInFlight):
		return "inFlight"

	case errors.Is(err, ErrVTXOLiquidityLocked):
		return "locked"

	case errors.Is(err, ErrExitInFlight):
		return "exitInFlight"

	case errors.Is(err, ErrAssetVTXORequiresTransition):
		return "assetTransition"

	default:
		return "terminal"
	}
}

// leanState builds the FSM state a descriptor's status names.
func leanState(desc *Descriptor) VTXOState {
	switch desc.Status {
	case VTXOStatusLive:
		return &LiveState{VTXO: desc}

	case VTXOStatusPendingForfeit:
		return &PendingForfeitState{VTXO: desc}

	case VTXOStatusForfeiting:
		return &ForfeitingState{VTXO: desc}

	case VTXOStatusForfeited:
		return &ForfeitedState{VTXO: desc}

	case VTXOStatusSpent:
		return &SpentState{VTXO: desc}

	case VTXOStatusUnilateralExit:
		return &UnilateralExitState{VTXO: desc}

	case VTXOStatusFailed:
		return &FailedState{VTXO: desc}

	case VTXOStatusSpending:
		return &SpendingState{VTXO: desc}

	default:
		return &ExpiredState{VTXO: desc}
	}
}

// leanOutcome renders how a state answered one event, as the model names it.
func leanOutcome(state VTXOState, transition *VTXOStateTransition,
	err error) string {

	switch {
	case errors.Is(err, ErrAssetVTXORequiresTransition):
		return "assetGuard"

	case errors.Is(err, ErrForfeitInFlight):
		return "inFlight"

	case err != nil:
		return "refused"

	case transition.NextState == state:
		return "stayed"
	}

	switch transition.NextState.(type) {
	case *PendingForfeitState:
		return "moved:pending_forfeit"

	case *SpendingState:
		return "moved:spending"

	default:
		return fmt.Sprintf("moved:%T", transition.NextState)
	}
}

// leanCandidate is one selection candidate.
type leanCandidate struct {
	Idx      uint32 `json:"idx"`
	Amount   uint64 `json:"amount"`
	Root     bool   `json:"root"`
	RefMatch bool   `json:"ref_match"`
	Pkg      bool   `json:"pkg"`
	Depth    int    `json:"depth"`
}

// leanSelectVector is one selection vector.
type leanSelectVector struct {
	Candidates []leanCandidate    `json:"candidates"`
	Target     uint64             `json:"target"`
	MaxInputs  int                `json:"max_inputs"`
	Result     leanvectors.Result `json:"result"`
}

// leanSelection is a successful selection, by candidate index.
type leanSelection struct {
	Selected []uint32 `json:"selected"`
	Total    uint64   `json:"total"`
}

// leanSelectErrors maps each Lean selection error class to its message.
var leanSelectErrors = map[string]*regexp.Regexp{
	"noTarget": regexp.MustCompile(`^target asset amount must be ` +
		`positive$`),
	"noMax": regexp.MustCompile(`^max asset inputs must be positive$`),
	"overflow": regexp.MustCompile(`^selected asset amount overflows ` +
		`uint64$`),
	"capped": regexp.MustCompile(`^insufficient spendable funds: top ` +
		`\d+ asset VTXOs`),
	"short": regexp.MustCompile(`^insufficient spendable funds: need ` +
		`\d+ asset units`),
	"pathCapacity": regexp.MustCompile(`^no room for two proof steps$`),
}

// errLeanPathCapacity stands for the transfer builder's refusal of a selected
// piece whose proof path cannot take two more steps.
var errLeanPathCapacity = errors.New("no room for two proof steps")

// leanCandidates builds the descriptors of a selection vector and records
// each one's proof path depth. A matching reference alternates case, since
// selection matches it case-insensitively.
func leanCandidates(cs []leanCandidate) ([]*Descriptor, map[uint32]int) {
	descs := make([]*Descriptor, 0, len(cs))
	depths := make(map[uint32]int, len(cs))
	for _, c := range cs {
		desc := &Descriptor{
			Outpoint: wire.OutPoint{
				Index: c.Idx,
			},
			Status:             VTXOStatusLive,
			TaprootAssetRef:    "other",
			TaprootAssetAmount: c.Amount,
		}
		if c.Root {
			desc.TaprootAssetRoot = &chainhash.Hash{0x01}
		}
		if c.RefMatch {
			desc.TaprootAssetRef = leanAssetRef
			if c.Idx%2 == 1 {
				desc.TaprootAssetRef = "ASSET"
			}
		}
		if c.Pkg {
			desc.TaprootAssetSealedPackage = []byte{0x01}
		}
		descs = append(descs, desc)
		depths[c.Idx] = c.Depth
	}

	return descs, depths
}

// leanSelect runs SelectAssetVTXOCandidates on a vector. With bounded set, it
// then applies the out-of-round transfer's refusal of any selected piece that
// has no room for two more unconfirmed steps, the depth bound the
// path_capacity vectors check against validateOORPathCapacity.
func leanSelect(v leanSelectVector, bounded bool) (*leanSelection, error) {
	descs, depths := leanCandidates(v.Candidates)
	selected, total, err := SelectAssetVTXOCandidates(
		descs, leanAssetRef, v.Target, v.MaxInputs,
	)
	if err != nil {
		return nil, err
	}

	out := &leanSelection{Selected: []uint32{}, Total: total}
	for _, desc := range selected {
		idx := desc.Outpoint.Index
		if bounded &&
			depths[idx]+2 > customanchor.ProofPathMaxDepth {
			return nil, errLeanPathCapacity
		}
		out.Selected = append(out.Selected, idx)
	}

	return out, nil
}

// matchLeanSelect compares a selection against a vector's expectation.
func matchLeanSelect(t *testing.T, want leanvectors.Result, got *leanSelection,
	err error) string {

	if want.Err != nil {
		if err == nil {
			return fmt.Sprintf("selected %v, want %s", got.Selected,
				*want.Err)
		}
		pattern, ok := leanSelectErrors[*want.Err]
		require.True(t, ok, "unknown Lean error class %s", *want.Err)
		if !pattern.MatchString(err.Error()) {
			return fmt.Sprintf("error %q, want %s", err, *want.Err)
		}

		return ""
	}
	if err != nil {
		return fmt.Sprintf("rejected with %q, want acceptance", err)
	}

	var expected leanSelection
	require.NoError(t, json.Unmarshal(want.OK, &expected))
	require.NotNil(t, expected.Selected)
	if fmt.Sprint(expected) != fmt.Sprint(*got) {
		return fmt.Sprintf("selected %v, want %v", *got, expected)
	}

	return ""
}

// TestLeanAssetVectors replays the Lean VTXO vectors: leave admission against
// the intended rule that admits only what the FSM then reserves, the FSM's
// answers to PendingForfeitEvent and SpendReserveEvent, asset selection, and
// depth-aware selection against the intended rule that selects only among
// pieces with room for the transfer. The set of disagreements must equal
// leanKnownDivergences exactly.
func TestLeanAssetVectors(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	divergences := make(map[string]string)
	record := func(id, diff string) {
		if diff != "" {
			divergences[id] = diff
		}
	}

	for _, vector := range leanvectors.Load(t, "admission") {
		var v struct {
			Status string             `json:"status"`
			Asset  bool               `json:"asset"`
			Result leanvectors.Result `json:"result"`
		}
		vector.Decode(t, &v)

		got := leanAdmissionClass(
			CheckForfeitAdmission(
				leanDescriptor(t, v.Status,
					v.Asset),
			),
		)
		want := ""
		if v.Result.Err != nil {
			want = *v.Result.Err
		}
		if got != want {
			record(
				vector.ID, fmt.Sprintf("admission %q, want %q",
					got, want),
			)
		}
	}

	for _, vector := range leanvectors.Load(
		t, "fsm_pending_forfeit", "fsm_spend_reserve",
	) {

		var v struct {
			Status  string `json:"status"`
			Asset   bool   `json:"asset"`
			Allow   bool   `json:"allow"`
			Outcome string `json:"outcome"`
		}
		vector.Decode(t, &v)

		var event VTXOEvent = &PendingForfeitEvent{
			AllowAssetTransition: v.Allow,
		}
		if vector.Kind == "fsm_spend_reserve" {
			event = &SpendReserveEvent{
				AllowAssetTransition: v.Allow,
			}
		}

		state := leanState(leanDescriptor(t, v.Status, v.Asset))
		transition, err := state.ProcessEvent(
			ctx, event, &VTXOEnvironment{},
		)
		got := leanOutcome(state, transition, err)
		if got != v.Outcome {
			record(
				vector.ID, fmt.Sprintf("outcome %s, want %s",
					got, v.Outcome),
			)
		}
	}

	for _, vector := range leanvectors.Load(
		t, "select", "select_bounded",
	) {

		var v leanSelectVector
		vector.Decode(t, &v)

		got, err := leanSelect(v, vector.Kind == "select_bounded")
		record(vector.ID, matchLeanSelect(t, v.Result, got, err))
	}

	leanvectors.CheckDivergences(t, divergences, leanKnownDivergences)
}
