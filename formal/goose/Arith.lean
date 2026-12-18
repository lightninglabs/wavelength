import Assets.Carrier
import Perennial.Golang.Theory

/-!
Facts about 64-bit signed words and about the Lean carrier planner that the
Go proofs share.

Perennial represents a Go `int64` or `btcutil.Amount` as a `w64` read through
`sint.Z`. Each word lemma states the range in which a Go operation cannot wrap,
so the proofs can replace it with exact integer arithmetic. The planner lemmas
unfold `planAssetCarriers` and `requiredAssetOORLeaseSat` one check at a time,
in the order the Go bodies run them.
-/

namespace Perennial
open Assets

/-! ## Signed words -/

/-- bmod64_small: reduction modulo `2^64` is the identity on the `int64`
range. Every `BitVec.toInt` arithmetic lemma ends in this reduction. -/
theorem bmod64_small {x : Int} (h1 : -2^63 ≤ x) (h2 : x < 2^63) :
    x.bmod (2^64) = x := by
  rw [Int.bmod_def]
  split <;> omega

/-- sint_lt_pow: a signed word is below `2^63`. -/
theorem sint_lt_pow (x : w64) : sint.Z x < 2^63 := by
  change x.toInt < 2^63
  simpa using BitVec.toInt_lt (x := x)

/-- sint_nat_one and sint_nat_two let `simp` read the indices of a
two- or three-element argument slice literal. -/
@[simp] theorem sint_nat_one : sint.nat (1#64) = 1 := rfl

@[simp] theorem sint_nat_two : sint.nat (2#64) = 2 := rfl

/-- sint_maxSat: the constant Goose emits for `btcutil.MaxSatoshi` denotes
`maxSat`. -/
theorem sint_maxSat : sint.Z (W64 2100000000000000) = maxSat := by
  unfold maxSat; rfl

/-- sint_maxSat': the same constant after `simp` normalises the literal. -/
theorem sint_maxSat' : sint.Z (2100000000000000#64) = maxSat := by
  unfold maxSat; rfl

/-- sint_sdiv_maxSat: Go's truncating `MaxSatoshi / n` equals the Lean
model's Euclidean division when `n` is positive, because the dividend is
non-negative. -/
theorem sint_sdiv_maxSat {n : w64} (h : 0 < sint.Z n) :
    sint.Z (BitVec.sdiv (W64 2100000000000000) n) = maxSat / sint.Z n := by
  change (BitVec.sdiv (W64 2100000000000000) n).toInt = _
  rw [BitVec.toInt_sdiv]
  change ((sint.Z (W64 2100000000000000)).tdiv (sint.Z n)).bmod _ = _
  rw [sint_maxSat, Int.tdiv_eq_ediv]
  have h0 : 0 ≤ maxSat := by decide
  have hle : maxSat / sint.Z n ≤ maxSat := Int.ediv_le_self _ h0
  have hge : 0 ≤ maxSat / sint.Z n := Int.ediv_nonneg h0 (by omega)
  have hc : 0 ≤ maxSat ∨ sint.Z n ∣ maxSat := Or.inl h0
  simp only [hc, ite_true, Int.add_zero]
  exact bmod64_small (by unfold maxSat at *; omega) (by unfold maxSat at *; omega)

/-- sint_mul_fits: a product in `[0, MaxSatoshi]` does not wrap. -/
theorem sint_mul_fits {f n : w64} (h1 : 0 ≤ sint.Z f * sint.Z n)
    (h2 : sint.Z f * sint.Z n ≤ maxSat) :
    sint.Z (f * n) = sint.Z f * sint.Z n := by
  change (f * n).toInt = f.toInt * n.toInt
  change 0 ≤ f.toInt * n.toInt at h1
  change f.toInt * n.toInt ≤ maxSat at h2
  rw [BitVec.toInt_mul]
  exact bmod64_small (by unfold maxSat at *; omega) (by unfold maxSat at *; omega)

/-- sint_add_fits: a sum in the `int64` range does not wrap. -/
theorem sint_add_fits {a b : w64} (h1 : -2^63 ≤ sint.Z a + sint.Z b)
    (h2 : sint.Z a + sint.Z b < 2^63) :
    sint.Z (a + b) = sint.Z a + sint.Z b := by
  change (a + b).toInt = _
  rw [BitVec.toInt_add]
  exact bmod64_small h1 h2

/-- sint_sub_fits: a difference in the `int64` range does not wrap. -/
theorem sint_sub_fits {a b : w64} (h1 : -2^63 ≤ sint.Z a - sint.Z b)
    (h2 : sint.Z a - sint.Z b < 2^63) :
    sint.Z (a - b) = sint.Z a - sint.Z b := by
  change (a - b).toInt = _
  rw [BitVec.toInt_sub]
  exact bmod64_small h1 h2

/-- sub_bounded: `a - b` with `0 ≤ b ≤ a ≤ MaxSatoshi` does not wrap. -/
theorem sub_bounded {a b : w64} (h0 : 0 ≤ sint.Z b) (h1 : sint.Z b ≤ sint.Z a)
    (h2 : sint.Z a ≤ maxSat) : sint.Z (a - b) = sint.Z a - sint.Z b := by
  unfold maxSat at h2
  exact sint_sub_fits (by omega) (by omega)

/-- add_bounded: a sum of two non-negative words that stays within
`MaxSatoshi` does not wrap. -/
theorem add_bounded {a b : w64} (h0 : 0 ≤ sint.Z a) (h1 : 0 ≤ sint.Z b)
    (h2 : sint.Z a + sint.Z b ≤ maxSat) : sint.Z (a + b) = sint.Z a + sint.Z b := by
  unfold maxSat at h2
  exact sint_add_fits (by omega) (by omega)

/-- maxSat_sub: the guard `MaxSatoshi - x` for `x` in `[0, MaxSatoshi]`
does not wrap. -/
theorem maxSat_sub {x : w64} (h0 : 0 ≤ sint.Z x) (h1 : sint.Z x ≤ maxSat) :
    sint.Z (W64 2100000000000000 - x) = maxSat - sint.Z x := by
  rw [sint_sub_fits] <;> rw [sint_maxSat] <;> unfold maxSat at * <;> omega

/-- acc_add: adding a valid carrier to a valid running sum does not wrap,
even before the overflow guard is consulted, because both lie in
`[0, MaxSatoshi]`. -/
theorem acc_add {acc a : w64} (h0 : 0 ≤ sint.Z acc) (h1 : sint.Z acc ≤ maxSat)
    (ha0 : 0 < sint.Z a) (ha1 : sint.Z a ≤ maxSat) :
    sint.Z (acc + a) = sint.Z acc + sint.Z a := by
  unfold maxSat at h1 ha1
  exact sint_add_fits (by omega) (by omega)

/-- idx_succ: a loop index below a slice length can be incremented. -/
theorem idx_succ {j m : w64} (h0 : 0 ≤ sint.Z j) (h : sint.Z j < sint.Z m) :
    sint.Z (j + W64 1) = sint.Z j + 1 ∧ sint.nat (j + W64 1) = sint.nat j + 1 := by
  have hm := sint_lt_pow m
  have h1 : sint.Z (j + W64 1) = sint.Z j + 1 := by
    have : sint.Z (W64 1) = 1 := rfl
    rw [sint_add_fits] <;> rw [this] <;> omega
  refine ⟨h1, ?_⟩
  unfold sint.nat
  change (sint.Z (j + W64 1)).toNat = (sint.Z j).toNat + 1
  rw [h1]
  omega

/-! ## The carrier loop -/

/-- drop_some: the suffix at an index that holds `a` starts with `a`. -/
theorem drop_some {L : List Int} {j : Nat} {a : Int} (h : L[j]? = some a) :
    L.drop j = a :: L.drop (j + 1) := by
  obtain ⟨hlt, rfl⟩ := List.getElem?_eq_some_iff.mp h
  exact List.drop_eq_getElem_cons hlt

/-- sum_invalid: the loop rejects a carrier outside `(0, MaxSatoshi]`. -/
theorem sum_invalid {i : Nat} {acc a : Int} {rest : List Int} (h : a ≤ 0 ∨ a > maxSat) :
    sumCarriers i acc (a :: rest) = .error (.inputInvalid i) := by
  simp [sumCarriers, h]

/-- sum_overflow: the loop rejects a carrier that would push the sum past
`MaxSatoshi`. -/
theorem sum_overflow {i : Nat} {acc a : Int} {rest : List Int}
    (hv : ¬(a ≤ 0 ∨ a > maxSat)) (h : a > maxSat - acc) :
    sumCarriers i acc (a :: rest) = .error .reclaimedOverflow := by
  simp only [sumCarriers, hv, h, ite_true, ite_false]

/-- sum_step: an accepted carrier is added and the loop moves on. -/
theorem sum_step {i : Nat} {acc a : Int} {rest : List Int}
    (hv : ¬(a ≤ 0 ∨ a > maxSat)) (h : ¬ a > maxSat - acc) :
    sumCarriers i acc (a :: rest) = sumCarriers (i + 1) (acc + a) rest := by
  simp only [sumCarriers, hv, h, ite_false]

/-! ## The planner after its request checks -/

/-- plan_sum: once the request checks pass, `planAssetCarriers` is decided by
the carrier loop and the two float change checks. -/
theorem plan_sum {r : PlanReq} {floors : Int} (hne : r.inputs ≠ [])
    (hl0 : 0 < r.lease) (hl1 : r.lease ≤ maxSat)
    (hreq : requiredCarrierLeaseSat r.n r.floor = .ok floors) (hlf : floors ≤ r.lease) :
    planAssetCarriers r =
      match sumCarriers 0 0 r.inputs with
      | .error e => .error e
      | .ok reclaimed =>
        if reclaimed > maxSat - (r.lease - floors) then .error .changeOverflow
        else if r.lease - floors + reclaimed < r.floor then .error .changeBelowFloor
        else .ok ⟨r.floor, floors, reclaimed, r.lease - floors + reclaimed⟩ := by
  unfold planAssetCarriers
  simp only [hne, ite_false, show ¬(r.lease ≤ 0 ∨ r.lease > maxSat) by omega, hreq,
    show ¬ r.lease < floors by omega]
  rfl

section after_checks
variable {r : PlanReq} {floors rcl : Int} (hne : r.inputs ≠ [])
  (hl0 : 0 < r.lease) (hl1 : r.lease ≤ maxSat)
  (hreq : requiredCarrierLeaseSat r.n r.floor = .ok floors) (hlf : floors ≤ r.lease)

include hne hl0 hl1 hreq hlf in
/-- plan_sum_error: a loop rejection is the planner's rejection. -/
theorem plan_sum_error {e : CarrierErr} (hs : sumCarriers 0 0 r.inputs = .error e) :
    planAssetCarriers r = .error e := by
  rw [plan_sum hne hl0 hl1 hreq hlf, hs]

variable (hs : sumCarriers 0 0 r.inputs = .ok rcl)
include hne hl0 hl1 hreq hlf hs

/-- plan_change_overflow: the float change would exceed `MaxSatoshi`. -/
theorem plan_change_overflow (h1 : rcl > maxSat - (r.lease - floors)) :
    planAssetCarriers r = .error .changeOverflow := by
  rw [plan_sum hne hl0 hl1 hreq hlf, hs]
  simp only [h1, ite_true]

/-- plan_change_below: the float change is below the output floor. -/
theorem plan_change_below (h1 : ¬ rcl > maxSat - (r.lease - floors))
    (h2 : r.lease - floors + rcl < r.floor) :
    planAssetCarriers r = .error .changeBelowFloor := by
  rw [plan_sum hne hl0 hl1 hreq hlf, hs]
  simp only [h1, h2, ite_true, ite_false]

/-- plan_ok: every check passes and the plan is returned. -/
theorem plan_ok (h1 : ¬ rcl > maxSat - (r.lease - floors))
    (h2 : ¬ r.lease - floors + rcl < r.floor) :
    planAssetCarriers r = .ok ⟨r.floor, floors, rcl, r.lease - floors + rcl⟩ := by
  rw [plan_sum hne hl0 hl1 hreq hlf, hs]
  simp only [h1, h2, ite_false]

end after_checks

/-- lease_sum: once the floor sum is accepted, the client's lease request is
decided by the carrier loop and the top-up. -/
theorem lease_sum {cs : List Int} {n f floors : Int}
    (h : requiredCarrierLeaseSat n f = .ok floors) :
    requiredAssetOORLeaseSat cs n f =
      match sumCarriers 0 0 cs with
      | .error e => .error e
      | .ok reclaimed =>
        if reclaimed ≥ f then .ok floors
        else if f - reclaimed > maxSat - floors then .error .requiredOverflow
        else .ok (floors + (f - reclaimed)) := by
  unfold requiredAssetOORLeaseSat
  rw [h]
  rfl

end Perennial
