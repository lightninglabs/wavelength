# Formal Models

## Purpose

Machine-checked protocol and implementation invariants that complement the
state-space exploration under `p-models/`.

## Key Areas

- `lean/forfeitsigning/` proves that the receive-side forfeit signing gate can
  admit a request only after authority is published and every funded identity
  field matches.
- `lean/assets/` states the pure Taproot Asset rules (carrier planning,
  floors, unit conservation, tree checks, VTXO admission and selection) and
  replays its vectors against the Go functions in seven packages.
- `goose/` translates the carrier planning functions with Goose and proves in
  Perennial that the Go bodies compute the asset model's carrier functions
  for every input.

## Invariants

- A proof artifact must identify the production boundary it constrains.
- Executable bridge vectors must be checked against production code so an
  abstract proof cannot silently drift from its implementation.
- Counterexamples for the unsafe rule belong beside the positive proof.

## Deep Docs

- [`lean/forfeitsigning/README.md`](lean/forfeitsigning/README.md) — proof
  statement, abstraction boundary, and verification commands.
- [`lean/assets/README.md`](lean/assets/README.md) — asset model scope,
  vector bridge, and commands; findings in
  [`lean/assets/FINDINGS.md`](lean/assets/FINDINGS.md).
- [`goose/README.md`](goose/README.md) — Go proof statements, trust
  boundary, and the cost of the Perennial build.
