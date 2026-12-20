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
	"github.com/lightninglabs/wavelength/tapassets"
	"github.com/stretchr/testify/require"
)

// leanKnownDivergences lists every Lean vector on which this package is known
// to disagree with the model, keyed by vector ID, with the exact difference
// the replay reports. It is empty.
//
// The admission vectors pin CheckForfeitAdmission to its own status-only
// contract, which asset-preserving forfeits share, so they agree; admitting
// asset VTXOs to a leave is pinned on the daemon's leave callers in the waved
// replay.
//
// The select_room vectors replay selection with the daemon's path check,
// composed with the transfer builder's refusal of a piece without room. Both
// run tapassets.ValidateOORPathCapacity on a proof path of the candidate's
// depth, so the replay checks the production rule, not a copy of it.
var leanKnownDivergences = map[string]leanvectors.Divergence{}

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
	"pathCapacity": regexp.MustCompile(`^build: asset proofs exceed ` +
		`the bounds of an OOR transfer`),
}

// leanCandidates builds the descriptors of a selection vector. A matching
// reference alternates case, since selection matches it case-insensitively.
func leanCandidates(cs []leanCandidate) []*Descriptor {
	descs := make([]*Descriptor, 0, len(cs))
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
	}

	return descs
}

// leanProofPath builds a proof path with depth unconfirmed steps. The bytes
// are placeholders: the path check reads only the step count and sizes.
func leanProofPath(depth int) *customanchor.ProofPath {
	path := &customanchor.ProofPath{ConfirmedBaseProof: []byte{0x01}}
	for range depth {
		path.Steps = append(path.Steps, customanchor.ProofPathStep{
			TransitionProof: []byte{0x01},
		})
	}

	return path
}

// leanPathRoom returns the daemon's AssetTransferRoom for a vector's
// candidates: the transfer builder's path check on a path of each
// candidate's depth.
func leanPathRoom(cs []leanCandidate) AssetTransferRoom {
	depths := make(map[uint32]int, len(cs))
	for _, c := range cs {
		depths[c.Idx] = c.Depth
	}

	return func(desc *Descriptor) error {
		return tapassets.ValidateOORPathCapacity(
			leanProofPath(depths[desc.Outpoint.Index]),
		)
	}
}

// leanSelect runs SelectAssetVTXOCandidates on a vector. With room set it
// selects with that path check, then refuses the selection as the transfer
// builder would if any selected piece has no room.
func leanSelect(v leanSelectVector,
	room AssetTransferRoom) (*leanSelection, error) {

	selected, total, err := SelectAssetVTXOCandidates(
		leanCandidates(v.Candidates), leanAssetRef, v.Target,
		v.MaxInputs, room,
	)
	if err != nil {
		return nil, err
	}
	for _, desc := range selected {
		if room == nil {
			break
		}
		if err := room(desc); err != nil {
			return nil, fmt.Errorf("build: %w", err)
		}
	}

	out := &leanSelection{Selected: []uint32{}, Total: total}
	for _, desc := range selected {
		out.Selected = append(out.Selected, desc.Outpoint.Index)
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

// TestLeanAssetVectors replays the Lean VTXO vectors: CheckForfeitAdmission
// against its status-only contract, the FSM's answers to PendingForfeitEvent
// and SpendReserveEvent, and asset selection with and without the daemon's
// path check. The set of disagreements must
// equal leanKnownDivergences exactly.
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

	for _, vector := range leanvectors.Load(t, "select", "select_room") {
		var v leanSelectVector
		vector.Decode(t, &v)

		var room AssetTransferRoom
		if vector.Kind == "select_room" {
			room = leanPathRoom(v.Candidates)
		}
		got, err := leanSelect(v, room)
		record(vector.ID, matchLeanSelect(t, v.Result, got, err))
	}

	leanvectors.CheckDivergences(t, divergences, leanKnownDivergences)
}
