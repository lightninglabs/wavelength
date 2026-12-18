import Assets.Carrier
import GeneratedProof.github_com.lightninglabs.wavelength.lib.tx.oor

/-!
What a Go carrier planning result means in terms of the Lean model.

A Go request is read into an `Assets.PlanReq` by taking the signed value of
every `btcutil.Amount` and of the leaf count. A Go result agrees with the
model when a model rejection is a non-nil Go error with zero results, and a
model plan is a nil Go error with the same four amounts. The model's error
kinds are not compared: Go's errors are `fmt.Errorf` strings.
-/

namespace Perennial
noncomputable section
open github_com.lightninglabs.wavelength.lib.tx.oor

variable [GooseExts]

/-- carriers is the list of carrier values the Go inputs hold. -/
def carriers (ins : List CarrierInput) : List Int :=
  ins.map (fun c => sint.Z c.Amount')

/-- planReq is the Lean request a Go request and its inputs denote. -/
def planReq (req : CarrierPlanRequest) (ins : List CarrierInput) : Assets.PlanReq :=
  ⟨carriers ins, sint.Z req.NewAssetLeafCount', sint.Z req.OutputFloor',
    sint.Z req.LeaseValue'⟩

/-- planOf is the Lean plan a Go `CarrierPlan` denotes. -/
def planOf (p : CarrierPlan) : Assets.Plan :=
  ⟨sint.Z p.NewAssetLeafCarrier', sint.Z p.NewAssetLeafTotal',
    sint.Z p.ReclaimedCarriers', sint.Z p.OperatorChange'⟩

/-- AmountResult relates a Go `(btcutil.Amount, error)` pair to a model
result. -/
def AmountResult (m : Except Assets.CarrierErr Int) (r : w64) (err : GoInterface) : Prop :=
  match m with
  | .ok v => err = interface.nil ∧ sint.Z r = v
  | .error _ => err ≠ interface.nil ∧ r = W64 0

/-- PlanResult relates a Go `(CarrierPlan, error)` pair to the model's
plan. -/
def PlanResult (r : Assets.PlanReq) (p : CarrierPlan) (err : GoInterface) : Prop :=
  match Assets.planAssetCarriers r with
  | .ok q => err = interface.nil ∧ planOf p = q
  | .error _ => err ≠ interface.nil ∧ p = zero_val CarrierPlan

/-- planResult_error: a model rejection is met by a non-nil error and the
zero plan. -/
theorem planResult_error {r : Assets.PlanReq} {x : Assets.CarrierErr} {err : GoInterface}
    (h : Assets.planAssetCarriers r = .error x) (he : err ≠ interface.nil) :
    PlanResult r (zero_val CarrierPlan) err := by
  unfold PlanResult; rw [h]; exact ⟨he, rfl⟩

end
end Perennial
