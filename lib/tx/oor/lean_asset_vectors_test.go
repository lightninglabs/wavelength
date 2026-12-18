package oor

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/lightninglabs/wavelength/internal/leanvectors"
)

// leanKnownDivergences lists every Lean vector on which the carrier planner
// is known to disagree with the model, keyed by vector ID, with the reason.
// It is empty: the model transcribes both functions exactly.
var leanKnownDivergences = map[string]leanvectors.Divergence{}

// leanCarrierErrors maps each Lean carrier rejection class to the message
// that rejection site produces in carrier.go.
var leanCarrierErrors = map[string]*regexp.Regexp{
	"leafCount": regexp.MustCompile(
		`^new asset leaf count must be positive$`,
	),
	"floorRange": regexp.MustCompile(
		`^carrier output floor must be in \(0, \d+\]$`,
	),
	"floorOverflow": regexp.MustCompile(`^carrier floor sum overflows$`),
	"noInputs": regexp.MustCompile(
		`^at least one asset input carrier is required$`,
	),
	"leaseRange": regexp.MustCompile(
		`^carrier lease value must be in \(0, \d+\]$`,
	),
	"leaseBelowFloors": regexp.MustCompile(
		`^carrier float lease value -?\d+ sat is below the \d+ sat ` +
			`needed for \d+ asset leaves$`,
	),
	"reclaimedOverflow": regexp.MustCompile(
		`^reclaimed carrier sum overflows$`,
	),
	"changeOverflow": regexp.MustCompile(
		`^operator float change overflows$`,
	),
	"changeBelowFloor": regexp.MustCompile(
		`^operator float change \d+ sat is below output floor \d+ ` +
			`sat$`,
	),
}

// leanCarrierVector is the union of the carrier vector shapes.
type leanCarrierVector struct {
	Inputs []int64            `json:"inputs"`
	N      int                `json:"n"`
	Floor  int64              `json:"floor"`
	Lease  int64              `json:"lease"`
	Result leanvectors.Result `json:"result"`
}

// leanPlan is an accepted plan in the vector encoding.
type leanPlan struct {
	Leaf      int64 `json:"leaf"`
	Total     int64 `json:"total"`
	Reclaimed int64 `json:"reclaimed"`
	Change    int64 `json:"change"`
}

// matchLeanCarrierError reports how err differs from the Lean rejection
// class, or the empty string when it matches.
func matchLeanCarrierError(class string, err error) string {
	if err == nil {
		return "accepted, want " + class
	}

	// The per-input class carries the input index, which the Go message
	// names.
	if idx, ok := strings.CutPrefix(class, "inputInvalid:"); ok {
		pattern := regexp.MustCompile(
			`^asset input ` + idx +
				` carrier value -?\d+ is invalid$`,
		)
		if pattern.MatchString(err.Error()) {
			return ""
		}

		return fmt.Sprintf("error %q, want %s", err, class)
	}

	pattern, ok := leanCarrierErrors[class]
	if !ok {
		return "unknown Lean error class " + class
	}
	if !pattern.MatchString(err.Error()) {
		return fmt.Sprintf("error %q, want %s", err, class)
	}

	return ""
}

// replayRequiredVector replays one RequiredCarrierLeaseSat vector.
func replayRequiredVector(t *testing.T, vector leanvectors.Vector) string {
	var v leanCarrierVector
	vector.Decode(t, &v)

	got, err := RequiredCarrierLeaseSat(v.N, btcutil.Amount(v.Floor))
	if v.Result.Err != nil {
		return matchLeanCarrierError(*v.Result.Err, err)
	}
	if err != nil {
		return fmt.Sprintf("rejected with %q, want %s", err,
			v.Result.OK)
	}

	var want int64
	if err := json.Unmarshal(v.Result.OK, &want); err != nil {
		return "bad expected value: " + err.Error()
	}
	if int64(got) != want {
		return fmt.Sprintf("got %d, want %d", got, want)
	}

	return ""
}

// replayPlanVector replays one PlanAssetCarriers vector.
func replayPlanVector(t *testing.T, vector leanvectors.Vector) string {
	var v leanCarrierVector
	vector.Decode(t, &v)

	inputs := make([]CarrierInput, 0, len(v.Inputs))
	for _, amount := range v.Inputs {
		inputs = append(inputs, CarrierInput{
			Amount: btcutil.Amount(amount),
		})
	}
	got, err := PlanAssetCarriers(CarrierPlanRequest{
		Inputs:            inputs,
		NewAssetLeafCount: v.N,
		OutputFloor:       btcutil.Amount(v.Floor),
		LeaseValue:        btcutil.Amount(v.Lease),
	})
	if v.Result.Err != nil {
		return matchLeanCarrierError(*v.Result.Err, err)
	}
	if err != nil {
		return fmt.Sprintf("rejected with %q, want %s", err,
			v.Result.OK)
	}

	var want leanPlan
	if err := json.Unmarshal(v.Result.OK, &want); err != nil {
		return "bad expected plan: " + err.Error()
	}
	gotPlan := leanPlan{
		Leaf:      int64(got.NewAssetLeafCarrier),
		Total:     int64(got.NewAssetLeafTotal),
		Reclaimed: int64(got.ReclaimedCarriers),
		Change:    int64(got.OperatorChange),
	}
	if gotPlan != want {
		return fmt.Sprintf("got plan %+v, want %+v", gotPlan, want)
	}

	return ""
}

// TestLeanAssetVectors replays the Lean carrier planning vectors through
// RequiredCarrierLeaseSat and PlanAssetCarriers. The set of disagreements
// must equal leanKnownDivergences exactly.
func TestLeanAssetVectors(t *testing.T) {
	t.Parallel()

	vectors := leanvectors.Load(t, "required", "plan")

	divergences := make(map[string]string)
	for _, vector := range vectors {
		var diff string
		switch vector.Kind {
		case "required":
			diff = replayRequiredVector(t, vector)

		case "plan":
			diff = replayPlanVector(t, vector)
		}
		if diff != "" {
			divergences[vector.ID] = diff
		}
	}

	leanvectors.CheckDivergences(t, divergences, leanKnownDivergences)
}
