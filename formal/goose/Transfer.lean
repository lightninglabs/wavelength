import Assets.CarrierTheorems
import Spec
import Arith

/-!
The asset model's carrier theorems, restated for the values the Go functions
return.

`wp_PlanAssetCarriers` and `wp_requiredAssetOORLeaseSat` end in
`PlanResult` and `AmountResult`. The lemmas here turn those relations back
into the model's equations, so `plan_closed_sum`, `deltas_balance`,
`plan_at_required` and `plan_below_required` apply to the Go results without
restating the Go code.
-/

namespace Perennial
open github_com.lightninglabs.wavelength.lib.tx.oor

variable [GooseExts]

/-- planResult_ok: a nil error from `PlanAssetCarriers` means the model
accepts the request with the plan Go returned. -/
theorem planResult_ok {r : Assets.PlanReq} {p : CarrierPlan}
    (h : PlanResult r p interface.nil) : Assets.planAssetCarriers r = .ok (planOf p) := by
  unfold PlanResult at h
  split at h
  · rename_i q hq; rw [hq, h.2]
  · exact absurd rfl h.1

/-- planResult_rejects: a non-nil error from `PlanAssetCarriers` means the
model rejects the request. -/
theorem planResult_rejects {r : Assets.PlanReq} {p : CarrierPlan} {err : GoInterface}
    (h : PlanResult r p err) (he : err ≠ interface.nil) :
    ∃ x, Assets.planAssetCarriers r = .error x := by
  unfold PlanResult at h
  split at h
  · exact absurd h.1 he
  · rename_i x hx; exact ⟨x, hx⟩

/-- amountResult_ok: a nil error from an amount function means the model
returns the amount Go returned. -/
theorem amountResult_ok {m : Except Assets.CarrierErr Int} {r : w64}
    (h : AmountResult m r interface.nil) : m = .ok (sint.Z r) := by
  unfold AmountResult at h
  split at h
  · rw [h.2]
  · exact absurd rfl h.1

omit [GooseExts] in
/-- plan_above_required: the planner also accepts any lease above the
client's request, as long as the lease is at most `MaxSatoshi` and the float
change it produces stays within `MaxSatoshi`. -/
theorem plan_above_required {cs : List Int} {n f r L : Int} (hne : cs ≠ [])
    (h : Assets.requiredAssetOORLeaseSat cs n f = .ok r) (hL : r ≤ L)
    (hmax : L ≤ Assets.maxSat) (hch : L - f * n + Assets.intSum cs ≤ Assets.maxSat) :
    ∃ p, Assets.planAssetCarriers ⟨cs, n, f, L⟩ = .ok p := by
  rcases hreq : Assets.requiredCarrierLeaseSat n f with e | floors
  · simp [Assets.requiredAssetOORLeaseSat, hreq] at h
  have hq := Assets.required_ok hreq
  rcases hs : Assets.sumCarriers 0 0 cs with e | rcl
  · rw [lease_sum hreq, hs] at h; simp at h
  have hs' := Assets.sumCarriers_ok (by decide) hs
  have hr : floors ≤ r ∧ f ≤ r - floors + rcl := by
    rw [lease_sum hreq, hs] at h
    by_cases h1 : rcl ≥ f
    · simp only [h1, ite_true, Except.ok.injEq] at h
      omega
    · by_cases h2 : f - rcl > Assets.maxSat - floors
      · simp only [h1, h2, ite_true, ite_false] at h
        cases h
      · simp only [h1, h2, ite_false, Except.ok.injEq] at h
        omega
  have hne' : (⟨cs, n, f, L⟩ : Assets.PlanReq).inputs ≠ [] := hne
  exact ⟨_, plan_ok (r := ⟨cs, n, f, L⟩) hne' (show 0 < L by omega) hmax hreq
    (show floors ≤ L by omega) hs (show ¬ rcl > Assets.maxSat - (L - floors) by omega)
    (show ¬ L - floors + rcl < f by omega)⟩

/-- go_plan_closed_sum: an accepted Go plan balances. The carriers and the
lease pay for the leaf outputs and the operator change, every carrier was
valid, and the change is at least the output floor. -/
theorem go_plan_closed_sum {req : CarrierPlanRequest} {ins : List CarrierInput}
    {p : CarrierPlan} (h : PlanResult (planReq req ins) p interface.nil) :
    Assets.intSum (carriers ins) + sint.Z req.LeaseValue' =
        sint.Z p.NewAssetLeafTotal' + sint.Z p.OperatorChange' ∧
      sint.Z p.NewAssetLeafTotal' = sint.Z req.OutputFloor' * sint.Z req.NewAssetLeafCount' ∧
      sint.Z p.NewAssetLeafCarrier' = sint.Z req.OutputFloor' ∧
      sint.Z req.OutputFloor' ≤ sint.Z p.OperatorChange' ∧
      sint.Z p.OperatorChange' ≤ Assets.maxSat ∧
      sint.Z p.ReclaimedCarriers' = Assets.intSum (carriers ins) ∧
      Assets.validCarriers (carriers ins) ∧
      0 < sint.Z req.LeaseValue' ∧ sint.Z req.LeaseValue' ≤ Assets.maxSat ∧
      sint.Z p.NewAssetLeafTotal' ≤ sint.Z req.LeaseValue' :=
  Assets.plan_closed_sum (planResult_ok h)

/-- go_deltas_balance: the Bitcoin changes of the sender, the recipient and
the operator float sum to zero for every plan Go accepts. -/
theorem go_deltas_balance {req : CarrierPlanRequest} {ins : List CarrierInput}
    {p : CarrierPlan} (h : PlanResult (planReq req ins) p interface.nil) :
    Assets.senderDelta (planReq req ins) (planOf p) + Assets.recipientDelta (planOf p) +
        Assets.floatDelta (planReq req ins) (planOf p) = 0 ∧
      Assets.floatDelta (planReq req ins) (planOf p) =
        Assets.intSum (carriers ins) - sint.Z req.OutputFloor' * sint.Z req.NewAssetLeafCount' :=
  Assets.deltas_balance (planResult_ok h)

/-- go_plan_at_required: for a non-empty carrier list, the operator's
`PlanAssetCarriers` accepts a lease equal to the value the client's
`requiredAssetOORLeaseSat` returns, with the same carriers, leaf count and
floor. -/
theorem go_plan_at_required {req : CarrierPlanRequest} {ins : List CarrierInput}
    {r : w64} {p : CarrierPlan} {err : GoInterface} (hne : ins ≠ [])
    (hr : AmountResult (Assets.requiredAssetOORLeaseSat (carriers ins)
      (sint.Z req.NewAssetLeafCount') (sint.Z req.OutputFloor')) r interface.nil)
    (hl : req.LeaseValue' = r) (hp : PlanResult (planReq req ins) p err) :
    err = interface.nil := by
  have hcs : carriers ins ≠ [] := by simpa [carriers] using hne
  obtain ⟨q, hq⟩ := Assets.plan_at_required hcs (amountResult_ok hr)
  have hq' : Assets.planAssetCarriers (planReq req ins) = .ok q := by
    rw [← hq, planReq, hl]
  unfold PlanResult at hp
  rw [hq'] at hp
  exact hp.1

/-- go_plan_above_required: the operator's `PlanAssetCarriers` also accepts
a larger lease than the client computes, up to `MaxSatoshi`, while the float
change `lease - floors + reclaimed` stays within `MaxSatoshi`. -/
theorem go_plan_above_required {req : CarrierPlanRequest} {ins : List CarrierInput}
    {r : w64} {p : CarrierPlan} {err : GoInterface} (hne : ins ≠ [])
    (hr : AmountResult (Assets.requiredAssetOORLeaseSat (carriers ins)
      (sint.Z req.NewAssetLeafCount') (sint.Z req.OutputFloor')) r interface.nil)
    (hl : sint.Z r ≤ sint.Z req.LeaseValue') (hmax : sint.Z req.LeaseValue' ≤ Assets.maxSat)
    (hch : sint.Z req.LeaseValue' - sint.Z req.OutputFloor' * sint.Z req.NewAssetLeafCount' +
      Assets.intSum (carriers ins) ≤ Assets.maxSat)
    (hp : PlanResult (planReq req ins) p err) :
    err = interface.nil := by
  have hcs : carriers ins ≠ [] := by simpa [carriers] using hne
  obtain ⟨q, hq⟩ := plan_above_required hcs (amountResult_ok hr) hl hmax hch
  unfold PlanResult at hp
  rw [show planReq req ins = ⟨carriers ins, sint.Z req.NewAssetLeafCount',
    sint.Z req.OutputFloor', sint.Z req.LeaseValue'⟩ from rfl, hq] at hp
  exact hp.1

/-- go_plan_below_required: every lease below the one the client computes
is rejected by the operator's `PlanAssetCarriers`. -/
theorem go_plan_below_required {req : CarrierPlanRequest} {ins : List CarrierInput}
    {r : w64} {p : CarrierPlan} {err : GoInterface}
    (hr : AmountResult (Assets.requiredAssetOORLeaseSat (carriers ins)
      (sint.Z req.NewAssetLeafCount') (sint.Z req.OutputFloor')) r interface.nil)
    (hl : sint.Z req.LeaseValue' < sint.Z r) (hp : PlanResult (planReq req ins) p err) :
    err ≠ interface.nil := by
  have hb := Assets.plan_below_required (amountResult_ok hr) hl
  unfold PlanResult at hp
  split at hp
  · rename_i q hq; exact absurd hq (hb q)
  · exact hp.1

end Perennial
