# Lean Ark Channel State Machine Model

This Lean project models the pure Ark channel state machine in
`arkchannel/state.go`, proves its safety properties, states a progress
property that it fails, and ties the model to the Go code with conformance
vectors and a differential oracle.

## What Is Modelled

`ArkChannel/Model.lean` transcribes, one function per Go function:

- the 13 persisted phases and their `uint8` codes;
- every snapshot fact the state machine reads: preparation, binding, backing,
  both funding finalizations, OOR finalized and aborted, both recovery
  packages, the source conflict, backing publication, the cooperative close
  request and authorization, and the failure reason;
- every event, through `applyEvent` and each `apply*` helper, with one error
  constructor per rejection site;
- `advance`, `PendingAction`, and `validateSnapshot` as an ordered check list,
  so the first failing check is the one Go reports;
- `ProcessEvent`, including the rule that suppresses the action when the
  phase did not move unless the event is SourceSpent, OORFinalized, or
  OORAborted, or it bound a source while cancelling;
- whether an accepted event changes the snapshot, which the bridge checks
  with the `snapshotsEqual` helper the `Coordinator` uses to decide whether to
  persist, and `Service.authorizeEvent` by origin and party.

Signed payloads become small atoms that are always valid for the snapshot
they apply to. Identifiers that Go compares by equality (session IDs,
channel points, transaction IDs, receipts) become a match flag on the event.
The Go bridge replays every event with real signed fixtures built for the
snapshot's own source and request, so payload validation always runs but only
its accepting branch is exercised; rejection of invalid payloads stays covered
by the package's own tests.

## Theorems

`ArkChannel/Theorems.lean` proves, for all snapshots and events:

| Theorem | Statement |
|---|---|
| `step_valid` | every accepted event yields a snapshot `validateSnapshot` accepts |
| `step_activation_barrier` | Active and Activating imply OOR finalized, both recovery packages, finalized backing |
| `step_terminal` | no accepted event leaves Closed or Failed |
| `fail_refused_after_boundary` | Fail is refused after Negotiating unless already abandoned |
| `expiry_inert_after_boundary` | a stale pre-PONR expiry is a no-op after Negotiating |
| `source_events_need_oor_finalized` | SourceSpent and SourceExpiring act only once OOR is finalized |
| `sourceExpiring_materializes` | every funded, recoverable phase from BackingReady to CoopCloseSigned can materialize |
| `phase_roundtrip`, `phase_codes` | codes 1..13 round-trip and no other `uint8` decodes |
| `client_events_rejected_from_hub` and two siblings | event authority by origin and party |

`ArkChannel/Progress.lean` states `Progress`: every valid non-terminal
snapshot can change phase through deliverable events. `progress_fails`
proves it false, `backingReady_dead_end` proves the dead end for every event
sequence, and `signed_step_prompt` proves the cooperative close finding. See
[`FINDINGS.md`](FINDINGS.md).

`Axioms.lean` prints the axioms of every load-bearing result. They use only
`propext` and `Quot.sound`; `check.sh` rejects any change to that report.

## Implementation Bridge

1. `lake exe arkVectors` emits `vectors.jsonl`: every event from every
   canonical reachable snapshot, `PendingAction` for every valid snapshot and
   for invalid samples of each validation error, phase decoding, and the
   authorization matrix.
2. `arkchannel/lean_bridge_test.go` replays them through `applyEvent`,
   `ProcessEvent`, `PendingAction`, `validateSnapshot`, `Phase.String`, and
   `authorizeEvent`, and matches each Lean error class to the exact Go error.
   Its `leanKnownDivergences` list must equal the observed disagreements
   exactly; it is empty.
3. `lake exe arkVectors progress` emits `progress.tsv`, the exhaustive list of
   dead ends and external-only snapshots.
4. `arkchannel/lean_oracle_test.go`, behind the `leanoracle` build tag,
   drives the `arkOracle` executable as a long-lived process. It compares all
   91,800 valid snapshot and event pairs, random event sequences from a new
   channel, and random (mostly invalid) snapshots for validation order.

## Verification

The project pins Lean `v4.34.1` and has no package dependencies. From the
repository root:

```shell
./formal/lean/arkchannel/check.sh
```

This builds the model, checks axioms, regenerates and compares the vectors and
the progress report, and runs the Go replay. To add the differential tests
(about two minutes):

```shell
ARKCHANNEL_ORACLE_DIFF=1 ./formal/lean/arkchannel/check.sh
```
