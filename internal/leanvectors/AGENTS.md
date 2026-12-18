# internal/leanvectors

## Purpose

Test support for the Lean asset model in `formal/lean/assets`: loads its
emitted conformance vectors and checks a package's replay against that
package's exact list of known divergences.

## Key Types

- `Vector` — One vector: stable `ID`, `Kind`, and the raw JSON object.
- `Result` — An expected outcome: an accepted value or a rejection class.
- `Load(t, kinds...)` — Reads the vectors of the named kinds and fails the
  test if a kind has none.
- `CheckDivergences(t, observed, known)` — Requires the observed
  divergences to equal the known list exactly.

## Relationships

- **Depends on**: `testify/require`; reads
  `formal/lean/assets/vectors.jsonl`.
- **Depended on by**: the `TestLeanAssetVectors` replays in `lib/tx/oor`,
  `lib/types`, `waved`, `tapassets`, `round`, `lib/tree`, and `vtxo`.

## Invariants

- A divergence that disappears fails the replay just like a new one, so
  each known list stays exact.

## Deep Docs

- [`formal/lean/assets/README.md`](../../formal/lean/assets/README.md) —
  model scope, theorems, and the vector bridge.
