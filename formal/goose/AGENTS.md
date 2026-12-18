# Goose Carrier Proofs

## Purpose

Proofs, in Perennial's Go semantics, that the Goose translations of
`oor.RequiredCarrierLeaseSat`, `oor.PlanAssetCarriers` and
`waved.requiredAssetOORLeaseSat` compute the Lean asset model's carrier
planning functions for every input.

## Key Types

- `PlanResult` / `AmountResult` — how a Go `(result, error)` pair matches a
  model result (`Spec.lean`).
- `ErrorfSpec` — the one library premise: `fmt.Errorf` with integer
  arguments returns a non-nil error (`Premises.lean`).
- `wp_PlanAssetCarriers` / `wp_RequiredCarrierLeaseSat` /
  `wp_requiredAssetOORLeaseSat` — the Go specifications (`Carrier.lean`,
  `Lease.lean`).

## Relationships

- **Depends on**: `formal/lean/assets` (`Assets.Carrier`,
  `Assets.CarrierTheorems`) and a Perennial checkout at the revision pinned in
  `check.sh`.
- **Depended on by**: nothing.

## Invariants

- `Code/` and `GeneratedProof/` hold generated snapshots of `fmt`, `btcutil`
  and `oor`; `check.sh` fails if Goose produces anything else. Regenerate
  with `check.sh PERENNIAL --update`. `waved` is translated fresh on each run
  and never committed.
- Every audited theorem uses only `propext`, `Classical.choice` and
  `Quot.sound` (`Audit.lean`).

## Deep Docs

- [`README.md`](README.md) — statements, trust boundary, commands, cost.
