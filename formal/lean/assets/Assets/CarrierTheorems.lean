import Assets.Carrier

/-
Carrier planning theorems. Each quantifies over every request, not a bounded
enumeration.
-/
set_option linter.deprecated false

namespace Assets

/-- intSum_nonneg: valid carriers have a non-negative sum. -/
theorem intSum_nonneg {cs : List Int} (h : validCarriers cs) :
    0 ≤ intSum cs := by
  induction cs with
  | nil => simp [intSum]
  | cons a rest ih =>
    have ha := h a (by simp)
    have hr : validCarriers rest := fun x hx => h x (by simp [hx])
    have := ih hr
    simp [intSum]
    omega

/--
sumCarriers_ok: an accepted carrier loop returns the exact sum, every carrier
is valid, and the sum stays within `MaxSatoshi`.
-/
theorem sumCarriers_ok {cs : List Int} :
    ∀ {i : Nat} {acc s : Int}, acc ≤ maxSat →
      sumCarriers i acc cs = .ok s →
      s = acc + intSum cs ∧ validCarriers cs ∧ s ≤ maxSat := by
  induction cs with
  | nil =>
    intro i acc s hacc h
    simp [sumCarriers] at h
    subst h
    simp [intSum, validCarriers]
    exact hacc
  | cons a rest ih =>
    intro i acc s hacc h
    unfold sumCarriers at h
    split at h
    · simp at h
    · split at h
      · simp at h
      · rename_i hv ho
        have ⟨h1, h2, h3⟩ := ih (by omega) h
        refine ⟨by simp [intSum]; omega, ?_, h3⟩
        intro x hx
        simp at hx
        rcases hx with rfl | hx
        · omega
        · exact h2 x hx

/--
sumCarriers_complete: valid carriers whose sum fits in `MaxSatoshi` are
accepted with that sum.
-/
theorem sumCarriers_complete {cs : List Int} :
    ∀ {i : Nat} {acc : Int}, 0 ≤ acc → validCarriers cs →
      acc + intSum cs ≤ maxSat →
      sumCarriers i acc cs = .ok (acc + intSum cs) := by
  induction cs with
  | nil => intro i acc _ _ _; simp [sumCarriers, intSum]
  | cons a rest ih =>
    intro i acc h0 hv hs
    have ha := hv a (by simp)
    have hr : validCarriers rest := fun x hx => hv x (by simp [hx])
    have hn := intSum_nonneg hr
    simp only [intSum] at hs
    unfold sumCarriers
    rw [if_neg (by omega), if_neg (by omega)]
    rw [ih (by omega) hr (by omega)]
    simp [intSum]
    omega

/--
required_ok: an accepted floor sum is `floor * n`, lies between one floor and
`MaxSatoshi`, and implies a positive count and an in-range floor.
-/
theorem required_ok {n f r : Int} (h : requiredCarrierLeaseSat n f = .ok r) :
    r = f * n ∧ 0 < n ∧ 0 < f ∧ f ≤ maxSat ∧ f ≤ r ∧ r ≤ maxSat := by
  unfold requiredCarrierLeaseSat at h
  split at h
  · simp at h
  · split at h
    · simp at h
    · split at h
      · simp at h
      · rename_i hn hf ho
        simp at h
        subst h
        have hle : f * n ≤ maxSat / n * n :=
          Int.mul_le_mul_of_nonneg_right (by omega) (by omega)
        have hdiv : maxSat / n * n ≤ maxSat :=
          Int.ediv_mul_le maxSat (by omega)
        have hge : f * 1 ≤ f * n :=
          Int.mul_le_mul_of_nonneg_left (by omega) (by omega)
        refine ⟨rfl, by omega, by omega, by omega, by simpa using hge,
          by omega⟩

/--
plan_closed_sum: every accepted plan conserves Bitcoin. The input carriers
plus the lease equal the new leaf carriers plus the float change, every new
leaf gets exactly the floor, and the float change is at least the floor and
at most `MaxSatoshi`.
-/
theorem plan_closed_sum {r : PlanReq} {p : Plan}
    (h : planAssetCarriers r = .ok p) :
    intSum r.inputs + r.lease = p.total + p.change ∧
      p.total = r.floor * r.n ∧ p.leaf = r.floor ∧
      r.floor ≤ p.change ∧ p.change ≤ maxSat ∧
      p.reclaimed = intSum r.inputs ∧ validCarriers r.inputs ∧
      0 < r.lease ∧ r.lease ≤ maxSat ∧ p.total ≤ r.lease := by
  unfold planAssetCarriers at h
  split at h
  · simp at h
  · split at h
    · simp at h
    · split at h
      · simp at h
      · rename_i floors hreq
        have hq := required_ok hreq
        split at h
        · simp at h
        · split at h
          · simp at h
          · rename_i reclaimed hsum
            have hs := sumCarriers_ok (by decide) hsum
            split at h
            · simp at h
            · split at h
              · simp at h
              · simp at h
                subst h
                simp
                refine ⟨by omega, hq.1, by omega, by omega, by omega,
                  hs.2.1, by omega, by omega, by omega⟩

/--
deltas_balance: across an accepted plan the sender, recipient, and operator
float Bitcoin deltas sum to zero, and the float's delta is the reclaimed
carriers less the new leaf carriers.
-/
theorem deltas_balance {r : PlanReq} {p : Plan}
    (h : planAssetCarriers r = .ok p) :
    senderDelta r p + recipientDelta p + floatDelta r p = 0 ∧
      floatDelta r p = intSum r.inputs - r.floor * r.n := by
  have ⟨hsum, htot, hleaf, _⟩ := plan_closed_sum h
  unfold senderDelta recipientDelta floatDelta
  rw [hleaf]
  have : (r.n - 1) * r.floor = r.floor * r.n - r.floor := by
    rw [Int.sub_mul, Int.one_mul, Int.mul_comm]
  constructor <;> omega

/--
plan_at_required: a lease of exactly the client's requested value always
plans, so the client never asks for a lease its own planner refuses.
-/
theorem plan_at_required {cs : List Int} {n f r : Int} (hne : cs ≠ [])
    (h : requiredAssetOORLeaseSat cs n f = .ok r) :
    ∃ p, planAssetCarriers ⟨cs, n, f, r⟩ = .ok p := by
  unfold requiredAssetOORLeaseSat at h
  split at h
  · simp at h
  · rename_i floors hreq
    have hq := required_ok hreq
    split at h
    · simp at h
    · rename_i reclaimed hsum
      have hs := sumCarriers_ok (by decide) hsum
      unfold planAssetCarriers
      simp only [hne, if_false]
      split at h
      · simp at h
        subst h
        rw [if_neg (by omega), hreq]
        simp only
        rw [if_neg (by omega), hsum]
        simp only
        rw [if_neg (by omega), if_neg (by omega)]
        exact ⟨_, rfl⟩
      · split at h
        · simp at h
        · simp at h
          subst h
          rw [if_neg (by omega), hreq]
          simp only
          rw [if_neg (by omega), hsum]
          simp only
          rw [if_neg (by omega), if_neg (by omega)]
          exact ⟨_, rfl⟩

/--
plan_below_required: any lease below the client's requested value fails to
plan, so the request is the minimum workable lease.
-/
theorem plan_below_required {cs : List Int} {n f r L : Int}
    (h : requiredAssetOORLeaseSat cs n f = .ok r) (hL : L < r) :
    ∀ p, planAssetCarriers ⟨cs, n, f, L⟩ ≠ .ok p := by
  intro p hp
  have ⟨hsum', htot, hleaf, hch, _, hrec, _, _, _, hlt⟩ := plan_closed_sum hp
  simp only at hsum' htot hleaf hch hrec hlt
  unfold requiredAssetOORLeaseSat at h
  split at h
  · simp at h
  · rename_i floors hreq
    have hq := required_ok hreq
    split at h
    · simp at h
    · rename_i reclaimed hsum
      have ⟨hs1, _, _⟩ := sumCarriers_ok (by decide) hsum
      have ⟨hq1, _⟩ := hq
      split at h
      · simp at h
        subst h
        omega
      · split at h
        · simp at h
        · simp at h
          subst h
          omega

end Assets
