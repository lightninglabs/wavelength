# Lean Asset Model

## Purpose

Lean 4 statements of the pure Taproot Asset rules: carrier planning, Bitcoin
floors, unit conservation, asset tree checks, VTXO admission and selection,
and proof path capacity. Each rule is transcribed from a Go function, and the
model's vectors are replayed against that function.

## Key Types

- `planAssetCarriers` / `requiredCarrierLeaseSat` — carrier planning and the
  lease it needs (`Assets/Carrier.lean`).
- `effectiveAssetCarrierFloor` / `boardingAmounts` — Bitcoin floors and the
  boarding split (`Assets/Floors.lean`).
- `accum` — the per-key `uint64` ledger every conservation check folds with
  (`Assets/Ledger.lean`).
- `validateIssuance` / `checkLeafOutputs` / `validateForfeit` — unit
  conservation (`Assets/Conservation.lean`).
- `TNode` / `Tweak` — an abstract asset tree whose tweaks name the script
  leaves they commit to (`Assets/Tree.lean`).
- `checkForfeitAdmission` / `onPendingForfeit` / `select` — VTXO admission,
  the FSM's reservation answers, and asset selection (`Assets/Vtxo.lean`).

## Relationships

- **Depends on**: nothing outside the Lean core library.
- **Depended on by**: the `TestLeanAssetVectors` replays in `lib/tx/oor`,
  `lib/types`, `lib/tree`, `round`, `tapassets`, `vtxo`, and `waved`, through
  `internal/leanvectors`.

## Invariants

- A vector's expectation is the intended rule. Where production differs, the
  vector is a known divergence in its package's replay and a finding in
  `FINDINGS.md`.
- `vectors.jsonl` and `axioms.txt` are generated; `check.sh` fails if either
  differs from what the model emits.
- Every replay's divergences must equal its `leanKnownDivergences` exactly, so
  a fixed gap must also drop its entry.

## Deep Docs

- [`README.md`](README.md) — files, abstraction, vector kinds, commands.
- [`FINDINGS.md`](FINDINGS.md) — failing properties with counterexamples.
