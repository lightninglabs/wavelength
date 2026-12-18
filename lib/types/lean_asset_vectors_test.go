package types

import (
	"fmt"
	"testing"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/lightninglabs/wavelength/internal/leanvectors"
)

// leanKnownDivergences lists every Lean vector on which the floor helpers are
// known to disagree with the model, keyed by vector ID, with the reason. It
// is empty: the model transcribes both helpers exactly.
var leanKnownDivergences = map[string]leanvectors.Divergence{}

// leanTerms is the operator terms slice in the vector encoding.
type leanTerms struct {
	Dust           int64 `json:"dust"`
	MinVTXO        int64 `json:"min_vtxo"`
	AssetFloor     int64 `json:"asset_floor"`
	MinOperatorFee int64 `json:"min_operator_fee"`
}

// leanFloorVector is one floor vector.
type leanFloorVector struct {
	Terms          leanTerms `json:"terms"`
	MinVTXOFloor   int64     `json:"min_vtxo_floor"`
	EffectiveFloor int64     `json:"asset_floor_effective"`
}

// TestLeanAssetVectors replays the Lean floor vectors through
// MinVTXOAmountFloor and EffectiveAssetCarrierFloor. The set of
// disagreements must equal leanKnownDivergences exactly.
func TestLeanAssetVectors(t *testing.T) {
	t.Parallel()

	divergences := make(map[string]string)
	for _, vector := range leanvectors.Load(t, "floor") {
		var v leanFloorVector
		vector.Decode(t, &v)

		terms := &OperatorTerms{
			DustLimit:         btcutil.Amount(v.Terms.Dust),
			MinVTXOAmount:     btcutil.Amount(v.Terms.MinVTXO),
			AssetCarrierFloor: btcutil.Amount(v.Terms.AssetFloor),
			MinOperatorFee: btcutil.Amount(
				v.Terms.MinOperatorFee,
			),
		}
		minFloor := int64(terms.MinVTXOAmountFloor())
		effective := int64(terms.EffectiveAssetCarrierFloor())
		if minFloor != v.MinVTXOFloor ||
			effective != v.EffectiveFloor {

			divergences[vector.ID] = fmt.Sprintf("floors (%d, "+
				"%d), want (%d, %d)", minFloor, effective,
				v.MinVTXOFloor, v.EffectiveFloor)
		}
	}

	leanvectors.CheckDivergences(t, divergences, leanKnownDivergences)
}
