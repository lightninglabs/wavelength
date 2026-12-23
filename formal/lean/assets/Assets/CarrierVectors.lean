import Assets.Carrier
import Assets.Floors
import Assets.Json

/-
Carrier and floor conformance vectors. The grids put every boundary the Go
checks compare against (zero, one, the dust floor, `MaxSatoshi`, one past it,
and the overflow edge of the floor sum) next to ordinary values.
-/
namespace Assets

/-- CarrierErr.name is the class name the Go bridge maps to an error. -/
def CarrierErr.name : CarrierErr → String
  | .leafCount => "leafCount"
  | .floorRange => "floorRange"
  | .floorOverflow => "floorOverflow"
  | .noInputs => "noInputs"
  | .leaseRange => "leaseRange"
  | .leaseBelowFloors => "leaseBelowFloors"
  | .inputInvalid i => s!"inputInvalid:{i}"
  | .reclaimedOverflow => "reclaimedOverflow"
  | .changeOverflow => "changeOverflow"
  | .changeBelowFloor => "changeBelowFloor"
  | .requiredOverflow => "requiredOverflow"

/-- renderInt renders an `Except CarrierErr Int` result. -/
def renderInt : Except CarrierErr Int → String
  | .ok v => jok (jint v)
  | .error e => jerr e.name

/-- Plan.render renders an accepted plan. -/
def Plan.render (p : Plan) : String :=
  jobj [("leaf", jint p.leaf), ("total", jint p.total),
    ("reclaimed", jint p.reclaimed), ("change", jint p.change)]

/-- renderPlan renders a plan result. -/
def renderPlan : Except CarrierErr Plan → String
  | .ok p => jok p.render
  | .error e => jerr e.name

/-- carrierInputs are the input carrier lists the grid plans against. -/
def carrierInputs : List (List Int) :=
  [[], [1], [330], [1000], [330, 330], [100, 250], [maxSat], [maxSat, 1],
   [maxSat - 330, 330], [0], [-5], [100, 0], [maxSat + 1]]

/--
leafCounts are the new asset leaf counts in the grid. The negative count only
reaches `RequiredCarrierLeaseSat`'s first guard, so only its own grid uses it.
-/
def leafCounts : List Int := [0, 1, 2, 3]

/-- floors are the output floors in the grid; see `leafCounts`. -/
def floors : List Int :=
  [0, 1, 330, 1000, maxSat / 2, maxSat / 2 + 1, maxSat, maxSat + 1]

/--
leasesFor lists fixed lease values plus the edges around the client's own
requested lease for these inputs.
-/
def leasesFor (cs : List Int) (n f : Int) : List Int :=
  let fixed := [0, 330, 660, 1000, maxSat, maxSat + 1]
  let edge := match requiredAssetOORLeaseSat cs n f with
    | .ok r => [r - 1, r, r + 1]
    | .error _ => []
  (fixed ++ edge).eraseDups

/-- requiredVectors covers `RequiredCarrierLeaseSat`. -/
def requiredVectors : List String :=
  numbered "required" <| (-1 :: leafCounts).flatMap fun n =>
    (-330 :: floors).map fun f =>
      [("n", jint n), ("floor", jint f),
       ("result", renderInt (requiredCarrierLeaseSat n f))]

/-- requiredAssetVectors covers `requiredAssetOORLeaseSat`. -/
def requiredAssetVectors : List String :=
  numbered "required_asset" <| carrierInputs.flatMap fun cs =>
    leafCounts.flatMap fun n => floors.map fun f =>
      [("inputs", jarr (cs.map jint)), ("n", jint n), ("floor", jint f),
       ("result", renderInt (requiredAssetOORLeaseSat cs n f))]

/-- planVectors covers `PlanAssetCarriers`. -/
def planVectors : List String :=
  numbered "plan" <| carrierInputs.flatMap fun cs =>
    leafCounts.flatMap fun n => floors.flatMap fun f =>
      (leasesFor cs n f).map fun l =>
        [("inputs", jarr (cs.map jint)), ("n", jint n), ("floor", jint f),
         ("lease", jint l),
         ("result", renderPlan (planAssetCarriers ⟨cs, n, f, l⟩))]

/-- Terms.render renders the floor terms. -/
def Terms.render (t : Terms) : String :=
  jobj [("dust", jint t.dust), ("min_vtxo", jint t.minVTXO),
    ("asset_floor", jint t.assetFloor),
    ("min_operator_fee", jint t.minOperatorFee)]

/-- termsGrid lists every combination of the floor terms in the grid. -/
def termsGrid : List Terms :=
  [0, 1, 330, 546].flatMap fun d => [0, 330, 1000].flatMap fun m =>
    [0, 1, 330, 1000].flatMap fun a => [0, 100].map fun fee => ⟨d, m, a, fee⟩

/-- floorVectors covers `MinVTXOAmountFloor` and `EffectiveAssetCarrierFloor`. -/
def floorVectors : List String :=
  numbered "floor" <| termsGrid.map fun t =>
    [("terms", t.render), ("min_vtxo_floor", jint (minVTXOAmountFloor t)),
     ("asset_floor_effective", jint (effectiveAssetCarrierFloor t))]

/-- renderBoarding renders a boarding split. -/
def renderBoarding : Option (Int × Int) → String
  | none => jerr "cannotFund"
  | some (a, c) => jok (jobj [("asset", jint a), ("change", jint c)])

/--
boardingVectors covers `boardingAmounts` with the intended split as the
expectation, which `boardingIntended_eq` shows is the production split. The
grid skips zero-floor terms, and one named vector pins the zero-floor
refusal.
-/
def boardingVectors : List String :=
  let grid := termsGrid.filter (effectiveAssetCarrierFloor · ≠ 0)
  (numbered "boarding" <| grid.flatMap fun t =>
    [0, 329, 330, 1000, 1330, 1999, 2000, 10000].flatMap fun v =>
      [0, 100, 1000].map fun fee =>
        [("terms", t.render), ("value", jint v), ("round_fee", jint fee),
         ("result", renderBoarding (boardingIntended t v fee))]) ++
  [named "boarding" "zero-floor"
    [("terms", zeroTerms.render), ("value", jint 1010),
     ("round_fee", jint 1000),
     ("result", renderBoarding (boardingIntended zeroTerms 1010 1000))]]

/-- carrierVectors lists every carrier and floor vector. -/
def carrierVectors : List String :=
  requiredVectors ++ requiredAssetVectors ++ planVectors ++ floorVectors ++
    boardingVectors

end Assets
