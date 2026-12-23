package round

import (
	"fmt"
	"regexp"
	"strconv"
	"testing"

	"github.com/lightninglabs/wavelength/internal/leanvectors"
	"github.com/lightninglabs/wavelength/lib/types"
)

// leanKnownDivergences lists every Lean vector on which the forfeit
// conservation check is known to disagree with the model, keyed by vector
// ID, with the reason. It is empty: the model transcribes the check exactly.
var leanKnownDivergences = map[string]leanvectors.Divergence{}

// leanForfeitErrors maps each Lean rejection class to the message its Go
// site produces.
var leanForfeitErrors = map[string]*regexp.Regexp{
	"fields": regexp.MustCompile(
		`^forfeit asset ref and amount must both be set or both be ` +
			`empty$`,
	),
	"forfeitOverflow": regexp.MustCompile(
		`^forfeited asset amount overflow for \S+$`,
	),
	"boardOverflow": regexp.MustCompile(
		`^boarded asset amount overflow for \S+$`,
	),
	"outputOverflow": regexp.MustCompile(
		`^output asset amount overflow for \S+$`,
	),
	"under": regexp.MustCompile(
		`^asset forfeit conservation failed for \S+: required \d+ ` +
			`exceeds verified output \d+$`,
	),
}

// leanForfeitVector is one validateAssetForfeitConservation vector.
type leanForfeitVector struct {
	Forfeits [][2]uint64        `json:"forfeits"`
	Boarding [][2]uint64        `json:"boarding"`
	Outputs  [][2]uint64        `json:"outputs"`
	Result   leanvectors.Result `json:"result"`
}

// leanAssetRef renders a Lean asset key as a ref, with key zero meaning no
// asset. Odd positions use upper case, because the check compares refs case
// insensitively and the model treats both spellings as one key.
func leanAssetRef(key uint64, position int) string {
	if key == 0 {
		return ""
	}

	prefix := "asset"
	if position%2 == 1 {
		prefix = "ASSET"
	}

	return prefix + strconv.FormatUint(key, 10)
}

// replayForfeitVector replays one validateAssetForfeitConservation vector.
func replayForfeitVector(t *testing.T, vector leanvectors.Vector) string {
	var v leanForfeitVector
	vector.Decode(t, &v)

	var intents Intents
	for i, piece := range v.Forfeits {
		intents.Forfeits = append(
			intents.Forfeits, types.ForfeitRequest{
				AssetRef:    leanAssetRef(piece[0], i),
				AssetAmount: piece[1],
			},
		)
	}
	for i, piece := range v.Boarding {
		intents.Boarding = append(intents.Boarding, BoardingIntent{
			Request: types.BoardingRequest{
				AssetRef:    leanAssetRef(piece[0], i+1),
				AssetAmount: piece[1],
			},
		})
	}
	for i, piece := range v.Outputs {
		intents.VTXOs = append(intents.VTXOs, types.VTXORequest{
			AssetRef:    leanAssetRef(piece[0], i),
			AssetAmount: piece[1],
		})
	}

	err := validateAssetForfeitConservation(intents)
	if v.Result.Err == nil {
		if err != nil {
			return fmt.Sprintf("rejected with %q, want acceptance",
				err)
		}

		return ""
	}
	if err == nil {
		return "accepted, want " + *v.Result.Err
	}
	pattern, ok := leanForfeitErrors[*v.Result.Err]
	if !ok {
		return "unknown Lean error class " + *v.Result.Err
	}
	if !pattern.MatchString(err.Error()) {
		return fmt.Sprintf("error %q, want %s", err, *v.Result.Err)
	}

	return ""
}

// TestLeanAssetVectors replays the Lean forfeit conservation vectors
// through validateAssetForfeitConservation. The set of disagreements must
// equal leanKnownDivergences exactly.
func TestLeanAssetVectors(t *testing.T) {
	t.Parallel()

	divergences := make(map[string]string)
	for _, vector := range leanvectors.Load(t, "forfeit") {
		if diff := replayForfeitVector(t, vector); diff != "" {
			divergences[vector.ID] = diff
		}
	}

	leanvectors.CheckDivergences(t, divergences, leanKnownDivergences)
}
