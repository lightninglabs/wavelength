# tla-models/arkchannel

## Purpose

Exhaustively model one Ark channel between the client endpoint and the hub
across promotion, funding, the OOR point of no return, the recovery-package
barrier, activation, cooperative close, force close, and crash recovery.

## Key Files

- `ArkChannel.tla` contains the PlusCal algorithm, its generated TLA+
  translation, and every checked property.
- `CurrentFunding.cfg`, `CurrentClose.cfg`, and `CurrentChain.cfg` model the
  code as it is, with funding, cooperative close, and chain faults enabled.
- `ProposedFunding.cfg`, `ProposedClose.cfg`, and `ProposedChain.cfg` enable
  the same faults against the proposed design changes.
- `expected.txt` lists every configuration, specification, and property that
  `scripts/check.sh` runs, with the expected outcome of each run.

## Invariants

- A configuration changes constants only. Both versions share the
  transition system; `Version` guards each proposed change.
- Edit the PlusCal algorithm, never the translation, and regenerate the
  translation with `pcal.trans -nocfg`.
- Each TLC run checks one property, so one violation cannot mask another.
- Every expected violation in `expected.txt` has its counterexample
  explained in `README.md`. A Current run that starts to pass, or a Proposed
  run that starts to fail, is a test failure.

## Deep Docs

- [`README.md`](README.md) maps model actions to Go functions and explains
  each Current counterexample.
- [`docs/ark-channel-lifecycle.md`](../../docs/ark-channel-lifecycle.md)
  describes the implemented lifecycle.
