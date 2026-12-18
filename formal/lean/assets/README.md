# Lean Asset Model

This directory holds Lean 4 statements of the pure Taproot Asset rules in
Wavelength: carrier planning, Bitcoin floors, unit conservation, asset tree
checks, VTXO admission and selection, and proof path capacity. Each rule is
transcribed from a Go function, its properties are proved or refuted, and the
model emits conformance vectors that Go tests replay against the production
functions. A replay must disagree with the model on exactly the vectors in its
package's `leanKnownDivergences` list.

Where production differs from the intended rule, the vector's expectation is
the intended rule. The gap then shows up as a known divergence with a
concrete input, and `FINDINGS.md` records it.

## Files

| File | Production boundary | Main results |
|------|---------------------|--------------|
| `Assets/Carrier.lean`, `Assets/CarrierTheorems.lean` | `oortx.PlanAssetCarriers`, `RequiredCarrierLeaseSat`, `waved.requiredAssetOORLeaseSat` | `plan_closed_sum`, `deltas_balance`, `plan_at_required`, `plan_below_required` |
| `Assets/Floors.lean` | `OperatorTerms.MinVTXOAmountFloor`, `EffectiveAssetCarrierFloor`, `waved.boardingAmounts` | `effectiveFloor_zero_iff`, `boarding_split`, `dustCarrier_fails` |
| `Assets/Ledger.lean`, `Assets/Conservation.lean` | `tapassets.validateIssuanceConservation`, `checkLeafOutputs`, `round.validateAssetForfeitConservation` | `issuance_conserved`, `issuance_complete`, `leafOutputs_sound`, `forfeit_covered` |
| `Assets/Tree.lean` | `AssetTreeContext.Validate`, `Tree.ValidateValueConservation`, `Tree.ValidateChildScripts` | `intended_timeLocked`, `production_accepts_spendable`, `tweak_unbound` |
| `Assets/Vtxo.lean` | `vtxo.CheckForfeitAdmission`, the FSM's `PendingForfeitEvent` and `SpendReserveEvent` handlers, `SelectAssetVTXOCandidates`, `tapassets.validateOORPathCapacity` | `asset_guard`, `admission_unsound`, `select_complete`, `selection_incomplete`, `capacity_room` |
| `Assets/*Vectors.lean`, `Assets/Json.lean`, `Main.lean` | Vector emitter | `vectors.jsonl` |
| `Axioms.lean`, `axioms.txt` | Axiom audit | Only `propext`, `Quot.sound`, and `Classical.choice` |

## Abstraction

Satoshi amounts are integers checked against `[-MaxSatoshi, MaxSatoshi]`, and
asset units are naturals checked against the `uint64` maximum, so every Go
overflow guard appears as an explicit branch rather than as wraparound. Maps
keyed by issuance or asset reference are folds over `(key, amount)` lists in
Go iteration order, which matters only for which error is reported first.

The tree model replaces tweak bytes with what the tweak commits to: `bound`
for `TapBranch(sweepLeaf, nodeAssetRoot)`, `spendable` for an OP_TRUE leaf
beside the asset root, `opaque` for 32 bytes with no known preimage, and
`short` for a wrong length. The Go replay builds real MuSig2 trees with real
tweaks of each kind.

Selection candidates carry their proof path depth, and the model composes
selection with the transfer's depth check the way an out-of-round transfer
does: select by units, then refuse a piece without room for two more steps.

## Vector kinds

| Kind | Replayed in | Go function |
|------|-------------|-------------|
| `required`, `plan` | `lib/tx/oor` | `RequiredCarrierLeaseSat`, `PlanAssetCarriers` |
| `floor` | `lib/types` | `MinVTXOAmountFloor`, `EffectiveAssetCarrierFloor` |
| `required_asset`, `boarding` | `waved` | `requiredAssetOORLeaseSat`, `boardingAmounts` |
| `issuance`, `leaf_outputs`, `path_capacity` | `tapassets` | `validateIssuanceConservation`, `checkLeafOutputs`, `validateOORPathCapacity` |
| `forfeit` | `round` | `validateAssetForfeitConservation` |
| `asset_tree` | `lib/tree` | `ValidateValueConservation`, `ValidateChildScripts` |
| `admission`, `fsm_pending_forfeit`, `fsm_spend_reserve`, `select`, `select_bounded` | `vtxo` | `CheckForfeitAdmission`, state `ProcessEvent`, `SelectAssetVTXOCandidates` |

Vector IDs are `kind/index` for grids and `kind/name` for hand-picked cases.
The loader in `internal/leanvectors` fails a replay if a requested kind has no
vectors.

## Known divergences

| Package | Vector | Gap |
|---------|--------|-----|
| `waved` | `boarding/zero-floor` | Boarding does not fail closed on a zero effective carrier floor |
| `lib/tree` | `asset_tree/spendable-root`, `spendable-branch`, `spendable-leaf`, `opaque-branch` | A node signing tweak is not bound to the sweep leaf and the node's asset root |
| `vtxo` | `admission/live-asset`, `admission/expired-asset` | Leave admission admits asset VTXOs the FSM then refuses |
| `vtxo` | `select_bounded/deep-largest`, `select_bounded/deep-tie` | Selection ignores proof path depth |

## Commands

```sh
./formal/lean/assets/check.sh
```

The script builds the model, compares the axiom report with `axioms.txt` and
the emitted vectors with `vectors.jsonl`, then runs `TestLeanAssetVectors` in
every replaying package with `-count=1`. A cold Lean build takes about seven
seconds, emitting the vectors well under a second, and the whole script about
fifty seconds on a laptop, mostly Go compilation.

After changing a model or vector file, regenerate the checked-in outputs:

```sh
cd formal/lean/assets
lake build
lake env lean Axioms.lean > axioms.txt
lake exe assetVectors > vectors.jsonl
```

A replay that newly disagrees with the model, or that stops disagreeing on a
known divergence, fails. Fixing a gap in production therefore means deleting
its entry from `leanKnownDivergences` in the same change.
