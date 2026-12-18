# Lean Ark Channel Model

## Purpose

Models the pure Ark channel state machine in `arkchannel/state.go`, proves its
safety properties, records where its progress property fails, and binds the
model to Go through replayed vectors and a differential oracle.

## Key Types

- `Snap` — the abstract durable snapshot; payloads are atoms.
- `Event`, `Action`, `Err` — every event, action kind, and rejection site.
- `applyEvent`, `advance`, `pendingAction`, `validate`, `step` — the
  transcribed state machine; `step` is `ProcessEvent`.
- `authorize` — `Service.authorizeEvent` by origin and party.
- `World`, `deliverable`, `Progress` — the progress environment and property.

## Invariants

- Every rejection site keeps its own `Err` constructor, mapped to the exact Go
  message in `arkchannel/lean_bridge_test.go`.
- `vectors.jsonl`, `progress.tsv`, and `axioms.txt` are generated; `check.sh`
  fails when they drift from the Lean definitions.
- `leanKnownDivergences` in the Go bridge must equal the observed set exactly.

## Deep Docs

- [`README.md`](README.md) — model scope, theorems, bridge, and commands.
- [`FINDINGS.md`](FINDINGS.md) — progress counterexamples.
