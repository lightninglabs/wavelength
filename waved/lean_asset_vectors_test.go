package waved

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/lightninglabs/wavelength/internal/leanvectors"
	oortx "github.com/lightninglabs/wavelength/lib/tx/oor"
	"github.com/lightninglabs/wavelength/lib/types"
)

// leanKnownDivergences lists every Lean vector on which the daemon's asset
// helpers are known to disagree with the model, keyed by vector ID, with the
// exact difference the replay reports. The model's expectation is the
// intended rule where it differs from the transcription.
var leanKnownDivergences = map[string]leanvectors.Divergence{
	"boarding/zero-floor": {
		Diff: "boarded (0, 10), want cannotFund",
		Reason: "boardingAmounts does not fail closed on a zero " +
			"effective asset carrier floor: operator terms with " +
			"no dust limit, VTXO minimum, or asset floor board " +
			"a 0-sat asset VTXO and 10 sat of change from a " +
			"1,010-sat deposit",
	},
}

// leanRequiredErrors maps the Lean rejection classes requiredAssetOORLeaseSat
// can return to the messages it, or the floor helper it calls, produces.
var leanRequiredErrors = map[string]*regexp.Regexp{
	"leafCount": regexp.MustCompile(
		`^new asset leaf count must be positive$`,
	),
	"floorRange": regexp.MustCompile(
		`^carrier output floor must be in \(0, \d+\]$`,
	),
	"floorOverflow": regexp.MustCompile(`^carrier floor sum overflows$`),
	"reclaimedOverflow": regexp.MustCompile(
		`^reclaimed carrier sum overflows$`,
	),
	"requiredOverflow": regexp.MustCompile(
		`^required carrier lease overflows$`,
	),
}

// leanRequiredAssetVector is one requiredAssetOORLeaseSat vector.
type leanRequiredAssetVector struct {
	Inputs []int64            `json:"inputs"`
	N      int                `json:"n"`
	Floor  int64              `json:"floor"`
	Result leanvectors.Result `json:"result"`
}

// leanBoardingVector is one boardingAmounts vector.
type leanBoardingVector struct {
	Terms struct {
		Dust           int64 `json:"dust"`
		MinVTXO        int64 `json:"min_vtxo"`
		AssetFloor     int64 `json:"asset_floor"`
		MinOperatorFee int64 `json:"min_operator_fee"`
	} `json:"terms"`
	Value    int64              `json:"value"`
	RoundFee int64              `json:"round_fee"`
	Result   leanvectors.Result `json:"result"`
}

// matchLeanRequiredError reports how err differs from the Lean rejection
// class, or the empty string when it matches.
func matchLeanRequiredError(class string, err error) string {
	if err == nil {
		return "accepted, want " + class
	}

	pattern, ok := leanRequiredErrors[class]
	if idx, found := strings.CutPrefix(class, "inputInvalid:"); found {
		pattern = regexp.MustCompile(
			`^asset input ` + idx +
				` carrier value -?\d+ is invalid$`,
		)
		ok = true
	}
	if !ok {
		return "unknown Lean error class " + class
	}
	if !pattern.MatchString(err.Error()) {
		return fmt.Sprintf("error %q, want %s", err, class)
	}

	return ""
}

// replayRequiredAssetVector replays one requiredAssetOORLeaseSat vector.
func replayRequiredAssetVector(t *testing.T, vector leanvectors.Vector) string {
	var v leanRequiredAssetVector
	vector.Decode(t, &v)

	carriers := make([]oortx.CarrierInput, 0, len(v.Inputs))
	for _, amount := range v.Inputs {
		carriers = append(carriers, oortx.CarrierInput{
			Amount: btcutil.Amount(amount),
		})
	}
	got, err := requiredAssetOORLeaseSat(
		carriers, v.N, btcutil.Amount(v.Floor),
	)
	if v.Result.Err != nil {
		return matchLeanRequiredError(*v.Result.Err, err)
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

// replayBoardingVector replays one boardingAmounts vector.
func replayBoardingVector(t *testing.T, vector leanvectors.Vector) string {
	var v leanBoardingVector
	vector.Decode(t, &v)

	terms := &types.OperatorTerms{
		DustLimit:         btcutil.Amount(v.Terms.Dust),
		MinVTXOAmount:     btcutil.Amount(v.Terms.MinVTXO),
		AssetCarrierFloor: btcutil.Amount(v.Terms.AssetFloor),
		MinOperatorFee:    btcutil.Amount(v.Terms.MinOperatorFee),
	}
	asset, change, ok := boardingAmounts(
		terms, btcutil.Amount(v.Value), btcutil.Amount(v.RoundFee),
	)
	if v.Result.Err != nil {
		if ok {
			return fmt.Sprintf("boarded (%d, %d), want %s", asset,
				change, *v.Result.Err)
		}

		return ""
	}
	if !ok {
		return fmt.Sprintf("refused, want %s", v.Result.OK)
	}

	var want struct {
		Asset  int64 `json:"asset"`
		Change int64 `json:"change"`
	}
	if err := json.Unmarshal(v.Result.OK, &want); err != nil {
		return "bad expected split: " + err.Error()
	}
	if int64(asset) != want.Asset || int64(change) != want.Change {
		return fmt.Sprintf("boarded (%d, %d), want (%d, %d)", asset,
			change, want.Asset, want.Change)
	}

	return ""
}

// TestLeanAssetVectors replays the Lean vectors for the daemon's carrier
// lease request and direct-deposit boarding split. The set of disagreements
// must equal leanKnownDivergences exactly.
func TestLeanAssetVectors(t *testing.T) {
	t.Parallel()

	vectors := leanvectors.Load(t, "required_asset", "boarding")

	divergences := make(map[string]string)
	for _, vector := range vectors {
		var diff string
		switch vector.Kind {
		case "required_asset":
			diff = replayRequiredAssetVector(t, vector)

		case "boarding":
			diff = replayBoardingVector(t, vector)
		}
		if diff != "" {
			divergences[vector.ID] = diff
		}
	}

	leanvectors.CheckDivergences(t, divergences, leanKnownDivergences)
}
