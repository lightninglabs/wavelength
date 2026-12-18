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
pre-PONR expiry, chain observations, and mismatched payloads. This
over-approximates the environment, so a snapshot that cannot move here cannot
move in production either.

The property is false. `progress_fails` proves it, and `progress.tsv` lists
every failing snapshot and world over the 1,836 valid snapshots and the six
combinations of session fates.

## 1. BackingReady is a dead end after a post-PONR funding OOR failure

Class: liveness gap in production code.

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
transaction ID. If that session ends in `oor.Failed`, before or after its
point of no return, `waitForOORCompletion` returns an error and no channel
event is applied. Each retry reads the same failed session.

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

## No other dead ends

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
- `progressFuel` bounds the same-phase search at 12 steps. The two dead-end
  classes are proved for unbounded sequences.
