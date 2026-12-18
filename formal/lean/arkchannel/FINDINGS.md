# Ark Channel Model Findings

This file records what the Lean model of `arkchannel/state.go` found. Each
finding names the property, the concrete counterexample, and the theorem or
checked report that pins it.

Snapshots are written in the model's text encoding:
`phase/flags/source/backing/request/close/failure`. The nine flags are, in
order, OORPreparationStarted, ClientFinalized, HubFinalized, OORFinalized,
OORAborted, ClientRecoveryReady, HubRecoveryReady, SourceConflict != nil, and
BackingPublished. `-` is an absent payload and failure `0` is the empty
reason.

## Progress property

`Progress` (in `ArkChannel/Progress.lean`) states that every snapshot
`validateSnapshot` accepts that is not terminal has a sequence of deliverable
events that changes its phase. An event is deliverable unless the fate of an
OOR session rules it out:

- OORFinalized and RecoveryPackageInstalled need a finalized funding session.
  The recovery package is exported from the completed session.
- OORAborted needs a session that failed before its point of no return, or a
  commit that was never issued (Requested, Negotiating, Cancelling).
- CooperativeClosePublished and CooperativeCloseObserved need a finalized
  close session.

Every other event is always deliverable, including operator commands, Fail,
pre-PONR expiry, chain observations, and mismatched payloads. For a fixed pair
of session fates this over-approximates the environment, so a snapshot that
cannot move here cannot move in production while those fates hold. The model
treats each fate as permanent; finding 1 names the one production path that
can change a post-PONR failure into a finalized result.

The property quantifies over unbounded event sequences. It is false:
`progress_fails` proves it from `backingReady_dead_end`, and `progress.tsv` lists
every failing snapshot and world over the 1,836 valid snapshots and the six
combinations of session fates.

## 1. BackingReady is a dead end after a post-PONR funding OOR failure

Class: liveness gap in production code, when the funding transfer has no
change output or the operator never finalized it.

Counterexample, reached by the open flow `oor_preparation_started`,
`bind_vtxo:0`, `backing_signed:0`, `funding_finalized:client`,
`funding_finalized:hub` (`stuckBackingReady_reachable`):

```
backing_ready/111000000/0/0/-/-/0
```

That is: Phase BackingReady, OORPreparationStarted, the bound prepared output,
the signed backing, both lnd finalizations, and nothing else. PendingAction is
CommitOOR (`stuckBackingReady_pending`).

The funding OOR session then ends in `oor.Failed{PrePONR: false}`, which the
OOR actor reaches from `AwaitingCheckpointSignatures`,
`AwaitingFinalizeAccepted`, or `AwaitingLocalVTXOUpdate`.
`oorbridge.terminalResult` maps that state to `ErrOORPostPONRFailure`, which is
returned as an error, so no channel event is applied. From here, every
deliverable event either fails or leaves the phase unchanged:

| Event | Result |
|---|---|
| `fail:r` | `cannot fail channel after safety boundary` |
| `expire_pre_ponr:r:*` | unchanged; replays CommitOOR |
| `source_spent:1` | `cannot handle source spend before recovery is ready` |
| `source_expiring` | `source expiry requires finalized funding and local recovery` |
| `backing_observed:1` | `backing observed before recovery is ready` |
| `materialize` | `cannot materialize channel from backing_ready` |
| `oor_finalized`, `recovery_package_installed` | not deliverable: the session did not complete |
| `oor_aborted` | not deliverable: the session failed after its point of no return |
| funding and binding replays | unchanged; replays CommitOOR |

`backingReady_dead_end` proves the stronger statement for every finite event
sequence: from any valid BackingReady snapshot without OORFinalized, under a
post-PONR funding failure, the phase stays BackingReady and PendingAction
stays CommitOOR. Every resume replays CommitOOR, which fails again with the
same error.

One production path can still rescue the row, and the model does not include
it. When the funding inputs exceed the channel amount, the transfer pays change
back to the client, so it is a self-transfer. If the operator did finalize,
its incoming hint for the change output replaces the failed outgoing session
with an incoming session under the same session ID (`resolveSelfTransfer` in
`oor/registry.go` accepts any terminal outgoing row). The next CommitOOR replay
then reads a receive state, which `terminalResult` reports as finalized, and
OORFinalized moves the row on. The dead end therefore holds when the transfer
has no change output, or when the operator never finalized it. The first case
is the worse one: the channel-policy output may exist, and nothing tells the
client.

`progress.tsv` lists 32 such snapshots for each close fate. They differ in
OORPreparationStarted, the payload atoms, and the two recovery flags. The hub
can record the client's recovery package before its own OORFinalized, so
BackingReady without OORFinalized can carry recovery flags. Neither flag moves
the phase, because `advance` requires OORFinalized.

The hub's row stays in the same class. The hub learns OORFinalized only from
the client, which never sends it.

Consequences: the source VTXO stays reserved, lnd's pending channel is never
abandoned, the source expiry guard skips the row because OORFinalized is
false, and the only operator signal is a repeating error. Recording
OORAborted by hand would let the row cancel, but the channel-policy output
may exist, so that is not a safe repair.

## 2. CoopCloseSigned after a failed close OOR waits for an external event

Class: liveness gap in production code, bounded by source expiry.

Counterexample:

```
coop_close_authorized/111101100/0/0/0/0/0
```

That is: Phase CoopCloseSigned, a finalized and recovered channel, close
request 0, and close authorization 0. PendingAction is
PublishCooperativeClose.

`SettleCooperativeClose` starts the close session with the fixed idempotency
key `ark-channel-close:<channel id>`, and the session ID must equal the close
transaction ID. If that session ends in `oor.Failed`, `waitForOORCompletion`
returns an error and no channel event is applied. A retry reads the same
failed session when the session failed after dispatch and before its point of
no return, which is the case where no outputs exist. A session that failed
before its first dispatch is re-admitted under the same key, and a session
that failed after its point of no return can be replaced by the client's
incoming self-transfer if the operator finalized and the client has an output.

`signed_step_prompt` proves that, while the close session is failed, every
deliverable event that is not external leaves the channel in CoopCloseSigned:
`materialize` and `cooperative_close_aborted` are refused once the close is
signed, and `fail` is refused after the safety boundary. The only exits are
external: `source_expiring` at the materialization deadline
(`sourceExpiring_materializes`), `source_spent` if an ancestor is spent, or
`backing_observed` if the backing confirms. `progress.tsv` lists 64 such
snapshots as `external_only`.

A channel whose cooperative close fails is therefore not lost, but it stays
frozen, replaying a failing close, until the source batch nears expiry. A
close that failed before its point of no return could safely return the
channel to Active, but the state machine has no event for that once the
authorization is recorded.

## No other dead ends among valid snapshots

The sweep in `progress.tsv` finds no other valid non-terminal snapshot that
cannot change phase, and no other snapshot that changes phase only through an
external event, in any world consistent with it.

## Abstraction limits

- Payload validity (binding, backing, close request, and close authorization
  signatures and scripts) is assumed. The Go bridge builds real signed
  payloads, so validation code runs, but the model does not explore invalid
  payloads.
- The progress environment treats action outcomes other than OOR session
  fates as always achievable. An unroll that never completes, or lnd never
  activating the channel, is outside this model.
- `progressFuel` bounds the same-phase search the sweep uses at 12 steps. The
  two dead-end classes are proved for unbounded sequences.
- The model only sees what the state machine accepts. Phases whose exit depends
  on a subsystem that can fail permanently look movable here. Three such shapes
  were found by reading the code and are not checked by the model:
  Materializing after a terminal unroll failure (only an observed backing moves
  it), Activating when lnd never reports the channel active (only source expiry
  or a spend moves it), and CoopCloseSigned when settlement fails before commit,
  for example because the client's delivery policy no longer matches the
  operator terms.
