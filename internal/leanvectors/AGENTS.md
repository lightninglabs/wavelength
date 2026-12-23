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
- `Divergence` — A known disagreement: the exact difference the replay
  reports and the reason for the gap.
- `CheckDivergences(t, observed, known)` — Requires the observed
  divergences to equal the known list exactly, each with its recorded
  difference.

## Relationships

- **Depends on**: `testify/require`; reads
  `formal/lean/assets/vectors.jsonl`.
- **Depended on by**: the `TestLeanAssetVectors` replays in `lib/tx/oor`,
  `lib/types`, `waved`, `tapassets`, `round`, `lib/tree`, and `vtxo`.

## Invariants

- A divergence that disappears or changes its difference fails the replay
  just like a new one, so each known list stays exact and a fix cannot be
  recorded as a different disagreement under the same ID.

## Deep Docs

- [`formal/lean/assets/README.md`](../../formal/lean/assets/README.md) —
  model scope, theorems, and the vector bridge.
