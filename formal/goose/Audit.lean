import Carrier
import Lease
import Transfer
import Lean

/-!
The axiom audit. Every Go specification and every corollary may depend only
on Lean's three standard axioms. `sorryAx` from an unfinished proof, or a
declared axiom, fails the build.

The generated `GeneratedProof` modules declare their untranslated types with
`sorry`; none of the theorems below may reach those declarations.
-/

open Lean Elab Command in
run_cmd do
  for name in [``Perennial.wp_RequiredCarrierLeaseSat, ``Perennial.wp_PlanAssetCarriers,
      ``Perennial.wp_requiredAssetOORLeaseSat, ``Perennial.planResult_ok,
      ``Perennial.planResult_rejects, ``Perennial.amountResult_ok,
      ``Perennial.go_plan_closed_sum, ``Perennial.go_deltas_balance,
      ``Perennial.go_plan_at_required, ``Perennial.go_plan_below_required,
      ``Perennial.plan_above_required, ``Perennial.go_plan_above_required] do
    let deps ← liftCoreM (collectAxioms name)
    let extra := deps.filter fun ax => ![``propext, ``Classical.choice, ``Quot.sound].contains ax
    unless extra.isEmpty do
      throwError "{name} uses unexpected axioms {extra}"
