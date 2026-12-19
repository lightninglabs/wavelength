package waved

import (
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightninglabs/wavelength/internal/leanvectors"
	oortx "github.com/lightninglabs/wavelength/lib/tx/oor"
	"github.com/lightninglabs/wavelength/lib/types"
	"github.com/lightninglabs/wavelength/vtxo"
	"github.com/stretchr/testify/require"
)

// leanKnownDivergences lists every Lean vector on which the daemon's asset
// helpers are known to disagree with the model, keyed by vector ID, with the
// exact difference the replay reports. The model's expectation is the
// intended rule where it differs from the transcription.
var leanKnownDivergences = map[string]leanvectors.Divergence{
	"leave/live-asset": {
		Diff: `leave "", want "assetTransition"; swept true, ` +
			`want false`,
		Reason: "admitLeaveTargets and sweepAllTargets admit a live " +
			"asset VTXO through CheckForfeitAdmission, then the " +
			"wallet reserves it without AllowAssetTransition, " +
			"which the FSM refuses, failing the whole leave",
	},
	"leave/expired-asset": {
		Diff: `leave "", want "assetTransition"`,
		Reason: "admitLeaveTargets admits an expired asset VTXO " +
			"that the FSM then refuses the same way",
	},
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

// leanLeaveStatuses maps the Lean status names to durable statuses.
var leanLeaveStatuses = map[string]vtxo.VTXOStatus{
	"live":            vtxo.VTXOStatusLive,
	"pending_forfeit": vtxo.VTXOStatusPendingForfeit,
	"forfeiting":      vtxo.VTXOStatusForfeiting,
	"forfeited":       vtxo.VTXOStatusForfeited,
	"spent":           vtxo.VTXOStatusSpent,
	"unilateral_exit": vtxo.VTXOStatusUnilateralExit,
	"failed":          vtxo.VTXOStatusFailed,
	"spending":        vtxo.VTXOStatusSpending,
	"expired":         vtxo.VTXOStatusExpired,
}

// leanLeaveVector is one leave admission vector.
type leanLeaveVector struct {
	Status string             `json:"status"`
	Asset  bool               `json:"asset"`
	Result leanvectors.Result `json:"result"`
	Swept  bool               `json:"swept"`
}

// leanLeaveClass names the class of an explicit leave's admission error by
// the sentinel its message carries. Any other refusal that mentions an asset
// counts as the intended asset refusal, whatever its wording.
func leanLeaveClass(err error) string {
	if err == nil {
		return ""
	}

	msg := err.Error()
	for _, class := range []struct {
		sentinel error
		name     string
	}{
		{
			vtxo.ErrForfeitInFlight,
			"inFlight",
		},
		{
			vtxo.ErrVTXOLiquidityLocked,
			"locked",
		},
		{
			vtxo.ErrExitInFlight,
			"exitInFlight",
		},
		{
			vtxo.ErrVTXOTerminal,
			"terminal",
		},
	} {
		if strings.Contains(msg, class.sentinel.Error()) {
			return class.name
		}
	}
	if strings.Contains(strings.ToLower(msg), "asset") {
		return "assetTransition"
	}

	return "unknown: " + msg
}

// replayLeaveVectors stores one VTXO per vector in the vector's status, then
// runs the daemon's two leave admission paths over them: admitLeaveTargets in
// strict mode, as an explicit leave of that outpoint does, and
// sweepAllTargets, which a sweep of every VTXO uses. The store holds plain
// live VTXOs from every Bitcoin vector, so the sweep always has a target.
func replayLeaveVectors(t *testing.T,
	vectors []leanvectors.Vector) map[string]string {

	r, store := newLeaveAdmissionServer(t)

	specs := make([]leanLeaveVector, len(vectors))
	outpoints := make([]wire.OutPoint, len(vectors))
	for i, vector := range vectors {
		vector.Decode(t, &specs[i])

		status, ok := leanLeaveStatuses[specs[i].Status]
		require.True(t, ok, "unknown Lean status %q", specs[i].Status)

		desc := newRefreshEstimateVTXO(t, byte(i+1), 50_000, 900)
		if specs[i].Asset {
			desc.TaprootAssetRoot = &chainhash.Hash{0x01}
			desc.TaprootAssetRef = "asset"
			desc.TaprootAssetAmount = 10
			desc.TaprootAssetSealedPackage = []byte{0x01}

			var err error
			desc.PkScript, err = desc.EffectivePkScript()
			require.NoError(t, err)
		}
		require.NoError(t, store.SaveVTXO(t.Context(), desc))
		require.NoError(
			t,
			store.UpdateVTXOStatus(
				t.Context(), desc.Outpoint, status,
			),
		)
		outpoints[i] = desc.Outpoint
	}

	swept, err := r.sweepAllTargets(t.Context())
	require.NoError(t, err)

	divergences := make(map[string]string)
	for i, vector := range vectors {
		_, _, err := r.admitLeaveTargets(
			t.Context(), []wire.OutPoint{outpoints[i]}, true,
		)
		got := leanLeaveClass(err)

		want := ""
		if specs[i].Result.Err != nil {
			want = *specs[i].Result.Err
		}

		var diffs []string
		if got != want {
			diffs = append(
				diffs, fmt.Sprintf("leave %q, want %q", got,
					want),
			)
		}
		gotSwept := slices.Contains(swept, outpoints[i])
		if gotSwept != specs[i].Swept {
			diffs = append(
				diffs, fmt.Sprintf("swept %v, want %v",
					gotSwept, specs[i].Swept),
			)
		}
		if len(diffs) > 0 {
			divergences[vector.ID] = strings.Join(diffs, "; ")
		}
	}

	return divergences
}

// TestLeanAssetVectors replays the Lean vectors for the daemon's carrier
// lease request, direct-deposit boarding split, and leave admission. The set
// of disagreements must equal leanKnownDivergences exactly.
func TestLeanAssetVectors(t *testing.T) {
	t.Parallel()

	vectors := leanvectors.Load(t, "required_asset", "boarding")
	leave := leanvectors.Load(t, "leave")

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
	maps.Copy(divergences, replayLeaveVectors(t, leave))

	leanvectors.CheckDivergences(t, divergences, leanKnownDivergences)
}
