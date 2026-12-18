# tla-models

## Purpose

Executable TLA+ specifications for crash-recovery and cross-transaction
properties whose complete state space is small enough for exhaustive TLC
model checking.

## Key Models

- `durablehandoff/` models a transactional durable-message handoff, rollback
  and retry, restart discovery of delayed and leased rows, and retention of a
  consumer after its domain state becomes terminal.
- `arkchannel/` models one Ark channel between the client and the hub,
  from promotion through funding, the OOR point of no return, activation,
  and cooperative or force close, under crashes and operator failures. It
  checks the code as it is (`Current`) and a proposed design (`Proposed`).
- `scripts/check.sh` runs the durable handoff production profile, proves
  that four deliberately weakened profiles still produce their expected
  counterexamples, and runs every Ark channel property listed in
  `arkchannel/expected.txt`.

## Invariants

- A positive configuration and its counterexample configurations use the same
  transition system. Counterexamples change constants only.
- A negative configuration that unexpectedly passes is a test failure.
- Keep the model finite and exhaustive. Do not replace the checked safety
  properties with sampled simulations.

## Deep Docs

- [`README.md`](README.md) describes the model boundary and local TLC command.
- [`durablehandoff/README.md`](durablehandoff/README.md) maps each action and
  invariant to the durable handoff lifecycle.
- [`arkchannel/README.md`](arkchannel/README.md) maps each action to the Ark
  channel Go code and explains each expected counterexample.
- [`docs/durable_actor_architecture.md`](../docs/durable_actor_architecture.md)
  describes the implementation being modeled.
