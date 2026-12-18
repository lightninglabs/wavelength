import Assets.CarrierTheorems
import Arith
import Spec
import Premises
import Carrier
import Code.github_com.lightninglabs.wavelength.waved

/-!
A weakest-precondition specification of the Goose translation of
`waved.requiredAssetOORLeaseSat`, the lease a client asks the operator for
before an asset transfer.

The proof reuses `wp_RequiredCarrierLeaseSat` for the floor sum, then follows
the same carrier loop as `PlanAssetCarriers` and the top-up branch.
-/

namespace Perennial
noncomputable section
open Iris Iris.BI Iris.ProgramLogic Iris.Std Iris.ProofMode
open github_com.lightninglabs.wavelength.lib.tx.oor

variable [GooseExts] [GooseSemantics] [GooseInterp] [go_gctx : GoGlobalContext]
variable {hlc : HasLC} {GF : BundledGFunctors} [hG : HeapGS hlc GF]
variable [sem : go.Semantics]
variable [package_sem : github_com.lightninglabs.wavelength.waved.Assumptions]

instance : IsPkgInit (IProp GF) pkg_id.github_com.lightninglabs.wavelength.waved :=
  define_is_pkg_init iprop(True)
instance : GetIsPkgInitWf (IProp GF) pkg_id.github_com.lightninglabs.wavelength.waved :=
  build_get_is_pkg_init_wf

/-- wp_requiredAssetOORLeaseSat: `requiredAssetOORLeaseSat(carriers, n,
floor)` returns what `Assets.requiredAssetOORLeaseSat` computes on the
carrier values and the signed arguments, for every input, and leaves the
carrier slice unchanged. -/
theorem wp_requiredAssetOORLeaseSat (errorf : ErrorfSpec (GF := GF)) (cs : GoSlice)
    (ins : List CarrierInput) (dq : DFrac) (n floor : w64) :
    {{ isPkgInit (PROP := IProp GF) pkg_id.github_com.lightninglabs.wavelength.waved ∗
        cs ↦*{dq} ins }}
      (App (App (App (Val (@! github_com.lightninglabs.wavelength.waved.requiredAssetOORLeaseSat))
        (Val #cs)) (Val #n)) (Val #floor))
    {{ (r : w64) (err : GoInterface), RET (PairV #r #err);
      cs ↦*{dq} ins ∗
      ⌜AmountResult (Assets.requiredAssetOORLeaseSat (carriers ins) (sint.Z n) (sint.Z floor))
        r err⌝ }} := by
  wp_start as Hins
  ihave %hlen := ownSlice_len _ _ _ $$ Hins
  wp_auto
  wp_apply wp_RequiredCarrierLeaseSat errorf as %floors %err %hreq
  unfold AmountResult at hreq
  rcases hr : Assets.requiredCarrierLeaseSat (sint.Z n) (sint.Z floor) with x | v <;>
    rw [hr] at hreq
  · obtain ⟨he, rfl⟩ := hreq
    cases err with
    | nil => exact absurd rfl he
    | ok e' =>
    wp_auto
    iapply HΦ
    iframe
    ipureintro
    simp [AmountResult, Assets.requiredAssetOORLeaseSat, hr]
  · obtain ⟨rfl, hv⟩ := hreq
    have hq := Assets.required_ok hr
    wp_auto
    rename_i key_ptr
    irename : (key_ptr ↦ zero_val w64 : IProp GF) => key
    ihave HI : iprop(∃ (j acc k : w64) (cin : CarrierInput),
        "i" ∷ i_ptr ↦ j ∗ "reclaimed" ∷ reclaimed_ptr ↦ acc ∗ "cur" ∷ c_ptr ↦ cin ∗
        "key" ∷ key_ptr ↦ k ∗
        "%Hj" ∷ ⌜0 ≤ sint.Z j ∧ sint.Z j ≤ (ins.length : Int)⌝ ∗
        "%Hacc" ∷ ⌜0 ≤ sint.Z acc ∧ sint.Z acc ≤ Assets.maxSat ∧
          Assets.sumCarriers 0 0 (carriers ins) =
            Assets.sumCarriers (sint.nat j) (sint.Z acc)
              ((carriers ins).drop (sint.nat j))⌝)
      $$ [i reclaimed c key]
    · iexists (W64 0), (W64 0), (W64 0), _
      iframe
      ipureintro
      refine ⟨⟨by decide, by simp⟩, by decide, by decide, rfl⟩
    wp_for HI
    have hlen' : (ins.length : Int) = sint.Z cs.len := by
      rw [hlen.1]; word
    wp_if_destruct
    · have hjlt : sint.Z j < sint.Z cs.len := Hif
      have lt : sint.nat j < ins.length := by word
      obtain ⟨c, hc⟩ : ∃ c, ins[sint.nat j]? = some c := ⟨_, List.getElem?_eq_getElem lt⟩
      simp only [show 0 ≤ sint.Z j ∧ sint.Z j < sint.Z cs.len from ⟨Hj.1, Hif⟩]
      wp_apply wp_load_slice_index cs (sint.Z j) ins dq c Hj.1 $$ [Hins] as Hins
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
        rw [lease_sum hr]
        show match Assets.sumCarriers 0 0 (carriers ins) with
          | _ => _
        rw [Hacc.2.2, hd, sum_invalid (Or.inl (by simpa using Hif))]
        exact ⟨by simp, rfl⟩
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
          rw [lease_sum hr]
          show match Assets.sumCarriers 0 0 (carriers ins) with
            | _ => _
          rw [Hacc.2.2, hd, sum_invalid (Or.inr (by simpa [sint_maxSat'] using Hif))]
          exact ⟨by simp, rfl⟩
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
            rw [lease_sum hr]
            show match Assets.sumCarriers 0 0 (carriers ins) with
              | _ => _
            rw [Hacc.2.2, hd, sum_overflow hv' Hif]
            exact ⟨by simp, rfl⟩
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
      have hres : Assets.requiredAssetOORLeaseSat (carriers ins)
          (sint.Z n) (sint.Z floor) =
          if sint.Z acc ≥ sint.Z floor then .ok v
          else if sint.Z floor - sint.Z acc > Assets.maxSat - v then .error .requiredOverflow
          else .ok (v + (sint.Z floor - sint.Z acc)) := by
        rw [lease_sum hr, hdone]
      have hacc0 := Hacc.1
      have hacc1 := Hacc.2.1
      clear hdone Hacc Hj
      wp_if_destruct
      · iapply HΦ
        iframe
        ipureintro
        simp only [hres, ge_iff_le, Hif, ite_true]
        exact ⟨rfl, hv⟩
      · have hlt : sint.Z acc < sint.Z floor := Int.not_le.mp Hif
        clear Hif
        rw [sub_bounded hacc0 (Int.le_of_lt hlt) hq.2.2.2.1,
          maxSat_sub (by omega) (by omega), hv]
        wp_if_destruct
        · ihave Hnil := ownSlice_nil (V := GoInterface) (GF := GF) (DFrac.own 1)
          wp_apply errorf _ _ _ _ $$ [Hnil] as %e -
          · isplit
            · iexact Hnil
            · ipureintro; simp
          iapply HΦ
          iframe
          ipureintro
          have h1 : ¬ sint.Z floor ≤ sint.Z acc := Int.not_le.mpr hlt
          simp only [hres, ge_iff_le, h1, Hif, ite_true, ite_false]
          exact ⟨by simp, rfl⟩
        · have hle : sint.Z floor - sint.Z acc ≤ Assets.maxSat - v := Int.not_lt.mp Hif
          clear Hif
          iapply HΦ
          iframe
          ipureintro
          have h1 : ¬ sint.Z floor ≤ sint.Z acc := Int.not_le.mpr hlt
          have h2 : ¬ sint.Z floor - sint.Z acc > Assets.maxSat - v := Int.not_lt.mpr hle
          simp only [hres, ge_iff_le, h1, h2, ite_false]
          refine ⟨rfl, ?_⟩
          rw [add_bounded (by omega) (by rw [sub_bounded hacc0 (Int.le_of_lt hlt) hq.2.2.2.1]; omega)
            (by rw [sub_bounded hacc0 (Int.le_of_lt hlt) hq.2.2.2.1]; omega),
            sub_bounded hacc0 (Int.le_of_lt hlt) hq.2.2.2.1, hv]

end
end Perennial
