import Assets.CarrierTheorems
import Arith
import Spec
import Premises

/-!
Weakest-precondition specifications of the Goose translations of
`oor.RequiredCarrierLeaseSat` and `oor.PlanAssetCarriers`.

Each theorem holds for every value of the Go arguments. The postcondition
says the Go result is the Lean model's result in the sense of `AmountResult`
and `PlanResult`, so the model's theorems in `Assets.CarrierTheorems` hold of
the values the Go code returns. The proofs follow the Go bodies one branch at
a time; each guard is matched to the model's check of the same name.
-/

namespace Perennial
noncomputable section
open Iris Iris.BI Iris.ProgramLogic Iris.Std Iris.ProofMode
open github_com.lightninglabs.wavelength.lib.tx.oor

variable [GooseExts] [GooseSemantics] [GooseInterp] [go_gctx : GoGlobalContext]
variable {hlc : HasLC} {GF : BundledGFunctors} [hG : HeapGS hlc GF]
variable [sem : go.Semantics]
variable [package_sem : github_com.lightninglabs.wavelength.lib.tx.oor.Assumptions]

/-- wp_RequiredCarrierLeaseSat: `RequiredCarrierLeaseSat(n, floor)` returns
what `Assets.requiredCarrierLeaseSat` computes on the signed values of its
arguments, for every pair of 64-bit inputs. -/
theorem wp_RequiredCarrierLeaseSat (errorf : ErrorfSpec (GF := GF)) (n floor : w64) :
    {{ isPkgInit (PROP := IProp GF) pkg_id.github_com.lightninglabs.wavelength.lib.tx.oor }}
      (App (App (Val (@! RequiredCarrierLeaseSat)) (Val #n)) (Val #floor))
    {{ (r : w64) (err : GoInterface), RET (PairV #r #err);
      ⌜AmountResult (Assets.requiredCarrierLeaseSat (sint.Z n) (sint.Z floor)) r err⌝ }} := by
  wp_start
  wp_auto
  wp_if_destruct
  · ihave Hnil := ownSlice_nil (V := GoInterface) (GF := GF) (DFrac.own 1)
    wp_apply errorf _ _ _ _ $$ [Hnil] as %e -
    · isplit
      · iexact Hnil
      · ipureintro; simp
    iapply HΦ
    ipureintro
    have h : sint.Z n ≤ 0 := by simpa using Hif
    simp [AmountResult, Assets.requiredCarrierLeaseSat, h]
  · have hn : 0 < sint.Z n := by simp at Hif; omega
    wp_if_destruct
    · wp_apply wp_slice_literal (V := GoInterface) (t := go.any) _
      isplitr
      · ipureintro; rfl
      iintro %sl ⟨Hsl, -⟩
      wp_apply errorf _ _ _ _ $$ [Hsl] as %e -
      · isplitl [Hsl]
        · iexact Hsl
        · ipureintro; simp
      iapply HΦ
      ipureintro
      have h : sint.Z floor ≤ 0 := by simpa using Hif
      simp [AmountResult, Assets.requiredCarrierLeaseSat, h, show ¬ sint.Z n ≤ 0 by omega]
    · have hf : 0 < sint.Z floor := by simp at Hif; omega
      wp_if_destruct
      · wp_apply wp_slice_literal (V := GoInterface) (t := go.any) _
        isplitr
        · ipureintro; rfl
        iintro %sl ⟨Hsl, -⟩
        wp_apply errorf _ _ _ _ $$ [Hsl] as %e -
        · isplitl [Hsl]
          · iexact Hsl
          · ipureintro; simp
        iapply HΦ
        ipureintro
        have h : Assets.maxSat < sint.Z floor := by
          simpa [sint_maxSat, sint_maxSat'] using Hif
        simp [AmountResult, Assets.requiredCarrierLeaseSat, h, show ¬ sint.Z n ≤ 0 by omega]
      · have hm : sint.Z floor ≤ Assets.maxSat := by
          simp [sint_maxSat'] at Hif; omega
        simp only [show (sint.Z n = 0) = False from eq_false (by omega), ite_false]
        wp_auto
        wp_if_destruct
        · ihave Hnil := ownSlice_nil (V := GoInterface) (GF := GF) (DFrac.own 1)
          wp_apply errorf _ _ _ _ $$ [Hnil] as %e -
          · isplit
            · iexact Hnil
            · ipureintro; simp
          iapply HΦ
          ipureintro
          have h : Assets.maxSat / sint.Z n < sint.Z floor := by
            rw [← sint_sdiv_maxSat hn]; simpa using Hif
          simp [AmountResult, Assets.requiredCarrierLeaseSat, h, show ¬ sint.Z n ≤ 0 by omega,
            show ¬ sint.Z floor ≤ 0 by omega, show ¬ Assets.maxSat < sint.Z floor by omega]
        · iapply HΦ
          ipureintro
          have h : sint.Z floor ≤ Assets.maxSat / sint.Z n := by
            rw [← sint_sdiv_maxSat hn]; simpa using Hif
          have hle : sint.Z floor * sint.Z n ≤ Assets.maxSat / sint.Z n * sint.Z n :=
            Int.mul_le_mul_of_nonneg_right h (by omega)
          have hdiv : Assets.maxSat / sint.Z n * sint.Z n ≤ Assets.maxSat :=
            Int.ediv_mul_le _ (by omega)
          have hpos : 0 ≤ sint.Z floor * sint.Z n := Int.mul_nonneg (by omega) (by omega)
          simp [AmountResult, Assets.requiredCarrierLeaseSat, show ¬ sint.Z n ≤ 0 by omega,
            show ¬ sint.Z floor ≤ 0 by omega, show ¬ Assets.maxSat < sint.Z floor by omega,
            show ¬ Assets.maxSat / sint.Z n < sint.Z floor by omega,
            sint_mul_fits hpos (by omega)]

/-- wp_PlanAssetCarriers: `PlanAssetCarriers(req)` returns what
`Assets.planAssetCarriers` computes on the request's signed amounts and
carrier values, for every request, and leaves the input slice unchanged. -/
theorem wp_PlanAssetCarriers (errorf : ErrorfSpec (GF := GF)) (req : CarrierPlanRequest)
    (ins : List CarrierInput) (dq : DFrac) :
    {{ isPkgInit (PROP := IProp GF) pkg_id.github_com.lightninglabs.wavelength.lib.tx.oor ∗
        req.Inputs' ↦*{dq} ins }}
      (App (Val (@! PlanAssetCarriers)) (Val #req))
    {{ (p : CarrierPlan) (err : GoInterface), RET (PairV #p #err);
      req.Inputs' ↦*{dq} ins ∗ ⌜PlanResult (planReq req ins) p err⌝ }} := by
  wp_start as Hins
  ihave %hlen := ownSlice_len _ _ _ $$ Hins
  wp_auto
  wp_if_destruct
  · ihave Hnil := ownSlice_nil (V := GoInterface) (GF := GF) (DFrac.own 1)
    wp_apply errorf _ _ _ _ $$ [Hnil] as %e -
    · isplit
      · iexact Hnil
      · ipureintro; simp
    iapply HΦ
    iframe
    ipureintro
    apply planResult_error (x := .noInputs) _ (by simp)
    have : ins = [] := by
      apply List.eq_nil_of_length_eq_zero
      rw [hlen.1, Hif]; rfl
    simp [Assets.planAssetCarriers, planReq, carriers, this]
  · have hne : ins ≠ [] := by
      intro h; subst h
      apply Hif
      have := hlen.1
      simp at this
      word
    wp_if_destruct
    · wp_apply wp_slice_literal (V := GoInterface) (t := go.any) _
      isplitr
      · ipureintro; rfl
      iintro %sl ⟨Hsl, -⟩
      wp_apply errorf _ _ _ _ $$ [Hsl] as %e -
      · isplitl [Hsl]
        · iexact Hsl
        · ipureintro; simp
      iapply HΦ
      iframe
      ipureintro
      apply planResult_error (x := .leaseRange) _ (by simp)
      have h : sint.Z req.LeaseValue' ≤ 0 := by simpa using Hif
      simp [Assets.planAssetCarriers, planReq, carriers, hne, h]
    · have hl0 : 0 < sint.Z req.LeaseValue' := by simp at Hif; omega
      wp_if_destruct
      · wp_apply wp_slice_literal (V := GoInterface) (t := go.any) _
        isplitr
        · ipureintro; rfl
        iintro %sl ⟨Hsl, -⟩
        wp_apply errorf _ _ _ _ $$ [Hsl] as %e -
        · isplitl [Hsl]
          · iexact Hsl
          · ipureintro; simp
        iapply HΦ
        iframe
        ipureintro
        apply planResult_error (x := .leaseRange) _ (by simp)
        have h : Assets.maxSat < sint.Z req.LeaseValue' := by
          simpa [sint_maxSat'] using Hif
        simp [Assets.planAssetCarriers, planReq, carriers, hne, h]
      · have hl1 : sint.Z req.LeaseValue' ≤ Assets.maxSat := by
          simp [sint_maxSat'] at Hif; omega
        clear Hif
        wp_apply wp_RequiredCarrierLeaseSat errorf as %floors %err %hreq
        unfold AmountResult at hreq
        rcases hr : Assets.requiredCarrierLeaseSat (sint.Z req.NewAssetLeafCount')
          (sint.Z req.OutputFloor') with x | v <;> rw [hr] at hreq
        · obtain ⟨he, rfl⟩ := hreq
          cases err with
          | nil => exact absurd rfl he
          | ok e' =>
          wp_auto
          iapply HΦ
          iframe
          ipureintro
          apply planResult_error (x := x) _ he
          simp [Assets.planAssetCarriers, planReq, carriers, hne, show ¬ sint.Z req.LeaseValue' ≤ 0 by omega,
            show ¬ Assets.maxSat < sint.Z req.LeaseValue' by omega, hr]
        · obtain ⟨rfl, hv⟩ := hreq
          have hq := Assets.required_ok hr
          wp_auto
          wp_if_destruct
          · wp_apply wp_slice_literal (V := GoInterface) (t := go.any) _
            isplitr
            · ipureintro; rfl
            iintro %sl ⟨Hsl, -⟩
            wp_apply errorf _ _ _ _ $$ [Hsl] as %e -
            · isplitl [Hsl]
              · iexact Hsl
              · ipureintro; simp
            iapply HΦ
            iframe
            ipureintro
            apply planResult_error (x := .leaseBelowFloors) _ (by simp)
            have h : sint.Z req.LeaseValue' < v := by rw [← hv]; simpa using Hif
            simp [Assets.planAssetCarriers, planReq, carriers, hne, show ¬ sint.Z req.LeaseValue' ≤ 0 by omega,
              show ¬ Assets.maxSat < sint.Z req.LeaseValue' by omega, hr, h]
          · have hlf : v ≤ sint.Z req.LeaseValue' := by rw [← hv]; simpa using Hif
            rename_i key_ptr
            irename : (key_ptr ↦ zero_val w64 : IProp GF) => key
            ihave HI : iprop(∃ (j acc k : w64) (cin : CarrierInput),
                "i" ∷ i_ptr ↦ j ∗ "reclaimed" ∷ reclaimed_ptr ↦ acc ∗ "cur" ∷ in_ptr ↦ cin ∗
                "key" ∷ key_ptr ↦ k ∗
                "%Hj" ∷ ⌜0 ≤ sint.Z j ∧ sint.Z j ≤ (ins.length : Int)⌝ ∗
                "%Hacc" ∷ ⌜0 ≤ sint.Z acc ∧ sint.Z acc ≤ Assets.maxSat ∧
                  Assets.sumCarriers 0 0 (carriers ins) =
                    Assets.sumCarriers (sint.nat j) (sint.Z acc)
                      ((carriers ins).drop (sint.nat j))⌝)
              $$ [i reclaimed «in» key]
            · iexists (W64 0), (W64 0), (W64 0), _
              iframe
              ipureintro
              refine ⟨⟨by decide, by simp⟩, by decide, by decide, rfl⟩
            wp_for HI
            have hlen' : (ins.length : Int) = sint.Z req.Inputs'.len := by
              rw [hlen.1]; word
            wp_if_destruct
            · have hjlt : sint.Z j < sint.Z req.Inputs'.len := Hif
              have lt : sint.nat j < ins.length := by word
              obtain ⟨c, hc⟩ : ∃ c, ins[sint.nat j]? = some c := ⟨_, List.getElem?_eq_getElem lt⟩
              simp only [show 0 ≤ sint.Z j ∧ sint.Z j < sint.Z req.Inputs'.len from ⟨Hj.1, Hif⟩]
              wp_apply wp_load_slice_index req.Inputs' (sint.Z j) ins dq c Hj.1 $$ [Hins] as Hins
              · iframe; ipureintro; exact hc
              have hL : (carriers ins)[sint.nat j]? = some (sint.Z c.Amount') := by
                simp [carriers, hc]
              have hd := drop_some hL
              wp_if_destruct
              · wp_apply wp_slice_literal (V := GoInterface) (t := go.any) _
                isplitr
                · ipureintro; rfl
                iintro %sl ⟨Hsl, -⟩
                wp_apply errorf _ _ _ _ $$ [Hsl] as %e -
                · isplitl [Hsl]
                  · iexact Hsl
                  · ipureintro; simp
                wp_for_post
                iapply HΦ
                iframe
                ipureintro
                apply planResult_error (x := .inputInvalid (sint.nat j)) _ (by simp)
                apply plan_sum_error (by simpa [planReq, carriers] using hne) hl0 hl1 hr
                  (by simpa [planReq, carriers] using hlf)
                show Assets.sumCarriers 0 0 (carriers ins) = _
                rw [Hacc.2.2, hd]
                exact sum_invalid (Or.inl (by simpa using Hif))
              · have ha0 : 0 < sint.Z c.Amount' := by simp at Hif; omega
                wp_if_destruct
                · wp_apply wp_slice_literal (V := GoInterface) (t := go.any) _
                  isplitr
                  · ipureintro; rfl
                  iintro %sl ⟨Hsl, -⟩
                  wp_apply errorf _ _ _ _ $$ [Hsl] as %e -
                  · isplitl [Hsl]
                    · iexact Hsl
                    · ipureintro; simp
                  wp_for_post
                  iapply HΦ
                  iframe
                  ipureintro
                  apply planResult_error (x := .inputInvalid (sint.nat j)) _ (by simp)
                  apply plan_sum_error (by simpa [planReq, carriers] using hne) hl0 hl1 hr
                    (by simpa [planReq, carriers] using hlf)
                  show Assets.sumCarriers 0 0 (carriers ins) = _
                  rw [Hacc.2.2, hd]
                  exact sum_invalid (Or.inr (by simpa [sint_maxSat'] using Hif))
                · have ha1 : sint.Z c.Amount' ≤ Assets.maxSat := by
                    simp [sint_maxSat'] at Hif; omega
                  clear Hif
                  rw [maxSat_sub Hacc.1 Hacc.2.1]
                  have hv' : ¬(sint.Z c.Amount' ≤ 0 ∨ sint.Z c.Amount' > Assets.maxSat) :=
                    fun h => h.elim (Int.not_le.mpr ha0) (Int.not_lt.mpr ha1)
                  wp_if_destruct
                  · ihave Hnil := ownSlice_nil (V := GoInterface) (GF := GF) (DFrac.own 1)
                    wp_apply errorf _ _ _ _ $$ [Hnil] as %e -
                    · isplit
                      · iexact Hnil
                      · ipureintro; simp
                    wp_for_post
                    iapply HΦ
                    iframe
                    ipureintro
                    apply planResult_error (x := .reclaimedOverflow) _ (by simp)
                    apply plan_sum_error (by simpa [planReq, carriers] using hne) hl0 hl1 hr
                      (by simpa [planReq, carriers] using hlf)
                    show Assets.sumCarriers 0 0 (carriers ins) = _
                    rw [Hacc.2.2, hd]
                    exact sum_overflow hv' Hif
                  · wp_for_post
                    iframe
                    iexists (j + W64 1), (acc + c.Amount'), j, c
                    iframe
                    ipureintro
                    have hsum := acc_add Hacc.1 Hacc.2.1 ha0 ha1
                    have ⟨hj1, hn1⟩ := idx_succ Hj.1 hjlt
                    have hle : sint.Z c.Amount' ≤ Assets.maxSat - sint.Z acc := Int.not_lt.mp Hif
                    refine ⟨⟨by rw [hj1]; omega, by rw [hj1]; omega⟩, by rw [hsum]; omega,
                      by rw [hsum]; omega, ?_⟩
                    rw [Hacc.2.2, hd, sum_step hv' Hif, hn1, hsum]
            · have hjn : sint.nat j = ins.length := by
                have : sint.Z j = (ins.length : Int) := by omega
                unfold sint.nat; change (sint.Z j).toNat = _; omega
              have hdone : Assets.sumCarriers 0 0 (carriers ins) =
                  .ok (sint.Z acc) := by
                rw [Hacc.2.2, hjn, List.drop_eq_nil_of_le (by simp [carriers])]
                rfl
              have hres : sint.Z (req.LeaseValue' - floors) = sint.Z req.LeaseValue' - v := by
                rw [sub_bounded (by omega) (by omega) hl1, hv]
              have hres1 : sint.Z (W64 2100000000000000 - (req.LeaseValue' - floors)) =
                  Assets.maxSat - (sint.Z req.LeaseValue' - v) := by
                rw [maxSat_sub (by omega) (by omega), hres]
              rw [hres1]
              clear hres1
              have hne' : (planReq req ins).inputs ≠ [] := by simpa [planReq, carriers] using hne
              wp_if_destruct
              · ihave Hnil := ownSlice_nil (V := GoInterface) (GF := GF) (DFrac.own 1)
                wp_apply errorf _ _ _ _ $$ [Hnil] as %e -
                · isplit
                  · iexact Hnil
                  · ipureintro; simp
                iapply HΦ
                iframe
                ipureintro
                apply planResult_error (x := .changeOverflow) _ (by simp)
                exact plan_change_overflow hne' hl0 hl1 hr hlf hdone Hif
              · have hle : sint.Z acc ≤ Assets.maxSat - (sint.Z req.LeaseValue' - v) :=
                  Int.not_lt.mp Hif
                clear Hif
                have hch : sint.Z (req.LeaseValue' - floors + acc) =
                    sint.Z req.LeaseValue' - v + sint.Z acc := by
                  rw [add_bounded (by omega) Hacc.1 (by omega), hres]
                rw [hch]
                wp_if_destruct
                · wp_apply wp_slice_literal (V := GoInterface) (t := go.any) _
                  isplitr
                  · ipureintro; rfl
                  iintro %sl ⟨Hsl, -⟩
                  wp_apply errorf _ _ _ _ $$ [Hsl] as %e -
                  · isplitl [Hsl]
                    · iexact Hsl
                    · ipureintro; simp
                  iapply HΦ
                  iframe
                  ipureintro
                  apply planResult_error (x := .changeBelowFloor) _ (by simp)
                  exact plan_change_below hne' hl0 hl1 hr hlf hdone (Int.not_lt.mpr hle) Hif
                · iapply HΦ
                  iframe
                  ipureintro
                  unfold PlanResult
                  rw [plan_ok hne' hl0 hl1 hr hlf hdone (Int.not_lt.mpr hle) Hif]
                  refine ⟨rfl, ?_⟩
                  simp only [planOf, planReq, hv, hch]

end
end Perennial
