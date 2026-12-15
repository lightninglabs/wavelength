# unroll

## Purpose

Durable per-target unilateral-exit subsystem. One `VTXOUnrollActor` per VTXO
outpoint owns the full exit lifecycle (proof assembly → proof-node
confirmation → CSV maturity → final sweep build → broadcast → confirmation)
on top of a pure `unrollplan.Planner` and the shared `txconfirm` actor. A
thin `UnrollRegistryActor` owns spawn / dedup / terminal bookkeeping and
persists a control-plane record per target to `db` so restart can restore
in-flight jobs.

## Key Types

For field-level detail, use `go doc github.com/lightninglabs/wavelength/unroll.<Symbol>`.

### Per-target actor

- `VTXOUnrollActor` — one durable actor per target outpoint, wrapping
  `baselib/actor.DurableActor[Msg, Resp]`. Owns the FSM session, proof,
  planner, and cached sweep transaction for this VTXO. Runs on the durable
  Read/Commit (`TxBehavior`) path: each checkpoint write is a short,
  lock-releasing Stage ahead of the `txconfirm` IO, and the message is
  consumed in a single lease-fenced Commit so the SQLite writer is never held
  across a cross-actor Ask.
- `Config` — per-actor wiring. Notable: `TargetOutpoint`, `ActorID`,
  `DeliveryStore`, `ProofAssembler`, `VTXOStore`, `TxConfirmRef`,
  `ChainSource`, `Wallet` (`SweepWallet`),
  `LegacyProofScanFloor` (earliest compatible commitment block for the
  configured supported public network; zero keeps block 1),
  `MaxSweepFeeRateSatPerVByte`, `SweepFeeRateFallbackSatPerVByte`
  (explicit caller fallback; zero defers unless the exit policy declares an
  emergency rate for a competing spend),
  `FraudCheckpointSafetyMargin int32`
  (overrides the fraud-triggered unroll backstop margin in blocks;
  zero falls back to the default), `RegistryRef`.
- `behavior` — actor behavior implementing `actor.TxBehavior[Msg, Resp,
  unrollTx]`. Holds `b.sweepTx` (restored from checkpoint on boot) so
  retries and replays reuse the staged candidate under
  `txconfirm`'s txid-keyed dedup. Explicit fee rejection permits a signed
  replacement to the same destination; prior candidates remain checkpointed.
  The `dispatch` method runs the full
  FSM pipeline including Stage writes; `Receive` owns the single
  lease-fenced Commit. It also tracks whether a restored checkpoint still
  needs its first reissue after re-admission.
- `Msg` / `Resp` / `Event` / `OutboxEvent` — sealed durable-mailbox,
  response, FSM event, and FSM outbox interfaces.
- Mailbox messages: `StartUnrollRequest`, `ResumeUnrollRequest`,
  `HeightObservedMsg`, `TxConfirmedMsg`, `TxFailedMsg`,
  `SpendObservedMsg`, `GetStateRequest`. Each ships a per-message TLV
  codec (no JSON) with a pinned record-type layout; round-trips in
  `messages_test.go`.
- `StartTrigger` — `TriggerManual`, `TriggerCriticalExpiry`,
  `TriggerRestart`, `TriggerFraudSpend`.
- `Phase` — control-plane phase: `PhasePending`,
  `PhaseMaterializing`, `PhaseCSVPending`, `PhaseSweepBroadcast`,
  `PhaseSweepConfirmation`, `PhaseCompleted`, `PhaseFailed`.
- `JobState` — durable FSM state (height, trigger, planner state,
  `FailReason`, `SweepAttempts`, `RejectedSweep`, `RepriceAfter`, `RetrySame`).
  Rejected identity and height pace fee retries; `RetrySame` preserves a
  candidate while waiting for spend evidence after replacement failure.

### Registry

- `UnrollRegistryActor` — coordinator over the set of
  `VTXOUnrollActor`s. Handles `EnsureUnrollRequest` /
  `GetStatusRequest` admission, receives `UnrollTerminatedMsg` from
  children, persists records, and runs `RestoreNonTerminal` on boot.
- `RegistryConfig` — `Store`, `DeliveryStore`, `ProofAssembler`,
  `VTXOStore`, `TxConfirmRef`, `ChainSource`, `Wallet`,
  optional `LedgerSink`, `MaxSweepFeeRateSatPerVByte`,
  `LegacyProofScanFloor` (forwarded to every child),
  `SweepFeeRateFallbackSatPerVByte`,
  `ExitSpendPolicyResolver` (optional; reconstructs the exit spend policy
  from `(ExitPolicyKind, ExitPolicyRef)` after restart; nil means every child
  uses the standard VTXO timeout), and optional `VTXOExitObserver`
  (`fn.Option[actor.TellOnlyRef[vtxo.ManagerMsg]]`). When set, each child's
  terminal outcome is forwarded to the VTXO manager as a
  `vtxo.ExitOutcomeNotification` so VTXO lifecycle tracks the unroll's
  terminal on-chain result rather than the user's intent to exit
  (wavelength#602): a clean failure (`!HadOnChainFootprint`) →
  `ExitOutcomeRecoverable` (roll back to live), a completed exit →
  `ExitOutcomeConfirmed` (retire to spent). `UnrollTerminatedMsg` carries
  `HadOnChainFootprint`, computed by `jobHadOnChainFootprint` (any
  confirmed/in-flight proof node or a non-pending sweep). It also carries
  the child's `ExitPolicyKind`, which the child stamps from its own durable
  exit policy (`exitPolicyKind`), so the terminal message is self-contained:
  it stays authoritative after the registry has evicted its in-memory
  `pending` record, which a completed async terminal persist can drop before
  the terminal handoff lands. `handleTerminated` prefers the message's
  `ExitPolicyKind` over the cached record and threads it to the manager via
  `notifyVTXOExit`, so a recovery-only target (a non-standard policy such as
  a vHTLC refund) is held in unilateral-exit rather than relived as a live
  coin on a recoverable failure. The kind is forwarded only to the manager,
  never stamped onto the persisted registry record — the message has no
  policy ref, so stamping its kind would drop the store's durable
  `(ExitPolicyKind, ExitPolicyRef)` identity.
- `RegistryRecord` — control-plane row (`TargetOutpoint`, `ActorID`,
  `Phase`, `Trigger`, `FailReason`, `SweepTxid`, `ExitPolicyKind`,
  `ExitPolicyRef`).
- `RegistryStore` — `UpsertRecord`, `GetRecord`,
  `ListNonTerminalRecords`, `MarkTerminal`. `DBRegistryStore`
  (`db_store.go`) is production. Adapts to
  `db.UnilateralExitStore` via `statusForPhase`/`phaseFromDB` +
  `triggerToDB`/`triggerFromDB` (round-tripped in
  `db_store_test.go`).
- `EnsureUnrollRequest` / `EnsureUnrollResp` — admission API. Must
  include `ExitPolicyKind` and `ExitPolicyRef` for non-standard exits;
  `validateExitPolicyIdentity` checks consistency at admit time. Dedup
  runs against `r.active`, `r.pending`, AND `Store.GetRecord` so a
  repeat after termination returns `Created=false` with the historical
  `ActorID`, never clobbering the sweep txid / failure reason. One
  exception is a **recoverable** terminal failure
  (`RecoverableFailure`): the prior exit failed cleanly with no on-chain
  footprint and the VTXO was rolled back to live (wavelength#602), so
  a fresh `EnsureUnrollRequest` re-admits (spawns a new child,
  overwriting the stale record) instead of deduping — otherwise a
  recovered VTXO could never be unrolled again. Every dedup path
  compares `(ExitPolicyKind, ExitPolicyRef)` against the record bound to
  the target, but only for an admission that names an identity: a
  request that carries a non-standard policy, or a policy-less request
  that inherited an armed recovery obligation, gets
  `ErrExitPolicyMismatch` (`*ExitPolicyMismatchError`) instead of a
  silent `Created=false` when the pair differs. A policy-less request
  that inherits nothing (the manual Unroll RPC, critical expiry, the
  fraud watcher, the boot scan) keeps the historical dedup: the bound
  record drives the target and the identity difference is logged at
  debug, which is also what lets the non-terminal inline restore run for
  those callers. A legacy terminal fee rejection is also resumable after
  validating the saved candidate and policy; the binding check runs
  before that revival rewrites the durable row. Its registry row becomes
  non-terminal before the same actor ID is restored.
- `ArmedExitPolicy` (`ArmedExitPolicyLookup`) — optional admission-time
  lookup of the exit policy identity of an armed recovery obligation for
  a target. A policy-less request inherits that identity rather than
  binding the target to the standard VTXO timeout policy; an explicit
  conflicting identity is rejected with `ErrExitPolicyMismatch`, and a
  lookup error aborts admission. An explicit duplicate that already
  names the identity bound to the target is answered without the lookup,
  so a recovery-store read failure cannot fail an idempotent repeat.
  Recoverable failures require a fresh lookup because their old binding no
  longer owns the target. Wired in `waved` to the vHTLC recovery store.
- `ExitSpendPolicyResolver` — interface for looking up the final spend
  policy by `(ExitPolicyKind, ExitPolicyRef)`. Implemented by
  `vhtlcrecovery/unrollpolicy.ExitSpendPolicyResolver`.

### Feasibility & Funding

- `AssessExitFeasibility(ExitFeasibilityInput) ExitFeasibility` —
  up-front verdict folding wallet-funded CPFP cost (recovery-tx
  ancestry) and VTXO-funded sweep cost into one check, so admission can
  refuse an exit that would leave a dust sweep or burn more in fees
  than the VTXO is worth (wavelength#608) instead of stranding it
  in an exit state after a min-relay-fee broadcast failure.
- `PlanExitFunding(desc, mat, feeRate, ...) ExitFundingPlan` —
  derives the wallet fee-input amount an operator/caller should fund
  before starting the exit; `RecommendedExitFeeInputAmount` reads the
  verdict for the same number.
- `ExitProgress` (in `GetStatusResp`) — `ConfirmedTxs`/`InFlightTxs`/
  `ReadyTxs`/`BlockedTxs` counts over the proof graph, for status
  probes.
- `ExitInfeasibilityReason` — why an exit cannot start. Every value except
  one is produced by the funding assessment. `ExitRoundCommitted` is the
  exception: `waved.GetExitPlan` stamps it from the VTXO's lifecycle state
  (via `vtxo.CheckForfeitAdmission`), and it is **advisory** — the manual
  unroll path still performs the exit, and the funding figures are still
  computed alongside it, because the exit is the only recovery when the
  operator is unreachable and the round's commitment never confirms.

### Support

- `BuildSignedExitSweep` — optionally presigns a zero-fee standard timeout
  sweep with a full destination payout and a P2A anchor for service CPFP. It
  verifies the witness and refuses asset carriers; CSV maturity still gates
  broadcast.
- `BuildSignedAncestry` — validates all ancestry witnesses and input values
  for external export; includes external commitment prevouts and performs no
  funding, broadcast, or local exit admission. See
  [docs/exit_ancestry_export.md](../docs/exit_ancestry_export.md).

- `LocalProofAssembler` — assembles a `recovery.Proof` from the VTXO
  descriptor and its OOR artifact lineage; implements
  `ProofAssembler`. Also exposes `EnsureProofForHarness`, a
  terminal-tolerant sibling of `EnsureProof` that skips ONLY the
  descriptor's terminal-status arm so test harnesses (currently only
  `waved.Server.GetVTXOLineageTx`) can walk the lineage of a
  Spent/Forfeited/Failed VTXO. Production code MUST keep using
  `EnsureProof`; the harness surface is gated by an explicit method
  name (not a flag) so a refactor cannot silently disable the guard.
- `DescriptorLineageResolver` — walks OOR checkpoint artifacts to
  produce the lineage transactions that must confirm before sweep.
  Implements `ResolveLineage` (shape + active-status validation) and
  `ResolveLineageHistorical` (shape only) through a shared
  `resolveValidatedLineage`; the only divergence is whether
  `validateProofDescriptorActive` runs. Iterates `desc.Ancestry` and
  appends every fragment's `TreePath` to `mat.TreePaths` so
  multi-commitment OOR VTXOs surface all required tree paths to the
  planner. `resolveOORArtifacts` cross-checks unresolved checkpoint
  inputs against a `treeTxids` index built from all tree paths
  before declaring fatal gaps — a checkpoint whose earliest parent is
  a tree node is correctly accepted.
- `SweepWallet` — `NewWalletPkScript`, `SignTaprootSpend`.
- `OwnedWalletScriptChecker` — `IsOwnedWalletScript`. Optional; identifies which sweep output paid our own wallet so `exitProceedsMsg` can record the exit's proceeds at a real outpoint instead of assuming an index. Selection fails closed on no registry, no match, or more than one match, and records nothing.
- `safeTxOutPkScript(tx, index)` — bounds-checking helper used at
  every `tx.TxOut[i].PkScript` site; surfaces retryable errors for
  malformed proof artifacts instead of panicking the actor.
- `ensureProofSpendWatches(ctx, txid, node, heightHint)` — registers spend
  watches on proof-node outputs consumed by in-proof children.
  `ensureNodeConfirmed` computes `heightHint` once with
  `proofNodeConfHeightHint` and passes the same floor to these backup watches
  and the direct confirmation watch. Neutrino can miss direct confirmation
  under load; a spend of the parent output proves parent confirmation.
  `proofSpendWatches` map dedups.
- `watchDeferredCheckpoint(ctx, txid, node)` — registers confirmation
  watch for fraud-triggered checkpoints while the actor waits for
  operator confirmation of the proof node.
- `behavior.proofNodeConfHeightHint(ctx, txid)` — confirmation-watch height
  floor for proof-graph nodes. Primary floor is `commitmentHeightFloor()`:
  `min(Descriptor.Ancestry[i].CommitmentHeight)`, but only when EVERY fragment
  has a known (>0) height. A single unknown fragment returns 0 because a min
  over only known fragments would not bound its ancestor. Nothing in a VTXO's
  proof graph confirms before its commitment tx, so complete heights provide
  a tight, provable floor. Without complete heights, the configured public
  network's deployment floor applies. This floor is independent of endpoint
  and operator identity because no compatible operator existed on mainnet,
  testnet3, testnet4, or signet before the chosen network floor.
  `CreatedHeight` cannot safely narrow the scan because an OOR target can be
  created long after its commitment ancestor confirmed, and the descriptor
  carries no maximum bound on that gap. Regtest, simnet, unknown networks,
  zero, block 1, or a floor above the current tip safely resolves to block 1.
  Direct proof confirmations and their backup proof-output spend watches use
  the same floor. The fallback scan can be expensive but cannot silently stall
  the exit. One process-local
  `proofNodeFloorAlertDeduper` is shared by every child of an unroll registry,
  so block-1 fallback emits one Warning per registry and process lifetime.
  Bounded deployment-floor fallback emits one Info per affected target. Each
  affected target also keeps Debug evidence. A restart creates a new deduper
  and warns again if the condition persists.
  Once the daemon is ready, waved attempts a bounded repair from
  authenticated indexed ancestry. Indexed heights must be no greater than the
  local chain tip and, for single-fragment ancestry, the VTXO's known creation
  height. Existing jobs retain the safe fallback; successful repairs apply to
  later admissions and restarts.

## Relationships

- **Depends on**: `baselib/actor` (`DurableActor`, `TLVMessage`,
  codec), `baselib/protofsm`, `lib/recovery`, `unrollplan` (pure
  planner + TLV state codec), `txconfirm` (broadcast + CPFP +
  confirmation), `chainsource` (best-height, spend watch, fee
  estimate), `vtxo` (`Descriptor`, `VTXOStore`), `db`
  (`UnilateralExitStore`, `RegistryRecord` shape), `lib/arkscript`.
- **Depended on by**: `waved` (wires the registry via the lazy
  chain-resolver seam, PR #264), `vhtlcrecovery/coordinator` (admission via
  `EnsureUnrollRequest`), `vhtlcrecovery/unrollpolicy` (implements
  `ExitSpendPolicyResolver` and `ExitSpendPolicy`), `fraud` (admits a
  `TriggerFraudSpend` unroll via `EnsureUnrollRequest` when it detects a
  counterparty spend racing our forfeit).
- **Sends**:
  - → `txconfirm` (Ask): `EnsureConfirmedReq` per proof node and for
    the final sweep; txid dedup makes retries idempotent. Final sweeps set
    `RetryUntilAccepted` on first submit and reissue. Transient failures retry
    unchanged bytes; explicit direct fee rejection returns to the signing owner.
  - → `chainsource` (Ask): `RegisterSpendRequest` on the target
    outpoint to catch external spends, `BestHeightRequest`,
    `FeeEstimateRequest`.
  - → registry (Tell): `UnrollTerminatedMsg` from each child on
    terminal transition.
  - → `ledger` actor (Tell, via `RegistryConfig.LedgerSink`):
    `ExitCostMsg` after the final sweep confirms. The amount is the proof
    target output value and the fee is derived from the persisted sweep tx
    outputs.
  - → `vtxo` (indirect via chain-resolver seam, #264).
  - → `vtxo` manager (Tell, via `RegistryConfig.VTXOExitObserver`):
    `ExitOutcomeNotification` on each child's terminal outcome — the
    reverse feedback edge for wavelength#602.
- **Receives**:
  - ← API (registry): `EnsureUnrollRequest`, `GetStatusRequest`
    (from `waved` RPC via chain resolver).
  - ← registry (internal): `persistActiveRecordMsg`,
    `persistRecordResultMsg`, `UnrollTerminatedMsg`.
  - ← per-target mailbox: all messages listed under Per-target actor.
  - ← `txconfirm` subscriber: `TxConfirmed` / `TxFailed` mapped to
    `TxConfirmedMsg` / `TxFailedMsg`.
  - ← `chainsource` block epochs / spend notifications mapped to
    `HeightObservedMsg` / `SpendObservedMsg`.

## Multi-Tree Ancestry

- `LineageMaterial.TreePaths` is plural; the resolver iterates
  `desc.Ancestry` and appends every fragment's `TreePath` so
  cross-commitment multi-input OOR VTXOs contribute all required
  commitment trees to the planner.
- `validateProofDescriptorShape` checks `len(desc.Ancestry) == 0`
  (was `desc.TreePath == nil`) and validates each fragment
  individually (non-nil `TreePath`, non-nil root, non-zero
  `CommitmentTxID`, non-zero `TreeDepth`).
- `BuildProofFromMaterial` calls `addTreePathNodes` once per tree
  path, tolerating overlapping ancestry (duplicate txids silently
  deduped; conflicting duplicates — same txid, different bytes — are
  rejected).

## Invariants

- **Conflicted exit cleanup outlives the terminal child.** After a source
  conflict, registry-owned workers retry cancellation with the same subscriber
  ID until txconfirm acknowledges it or the registry stops. A timed-out Ask
  may still complete later, so retries must be idempotent. Remove a wallet
  transaction only when txconfirm reports no other subscriber. Each removal
  has its own deadline and up to three attempts after an ambiguous failure.
- **Persist-before-broadcast.** `startSweep` stages the signed candidate and
  prior candidate history before cleanup or `txconfirm.Ask`. A restart or
  route retry reuses that staged transaction and wallet destination.
- **Reject dust before signing.** Standard and vHTLC policies check the
  destination script against `txrules.DefaultRelayFeePerKb`, including a positive payout
  below dust. A shared post-policy check also keeps an unchecked direct
  payout out of persistence and broadcast. `ErrExitSpendDust` defers
  uneconomic quotes without consuming `SweepAttempts`.
  Restored direct dust sweeps are durably marked pending before cancelling
  their txconfirm retry interest, including a staged-but-unsubmitted sweep.
  Cache an acknowledged cancellation for the actor lifetime so later events
  need no confirmation-service RPC. Failures never fill that cache. Restart
  clears it, so cancellation replays on same-height resume; only fee repair
  waits for a later block.
  Keep the signed candidate and source spend watch. On a later block, a
  usable lower-fee candidate may repair the payout to the same destination;
  retain the old signed candidate before submitting the repair. No new
  checkpoint fields or version are needed. Asset claims and anchored exports
  retain their separate fee ownership.
- **Reprice explicit fee rejection or locally detected dust.**
  `TxFailedMsg.Class` distinguishes fee rejection from permanent invalidity
  and unknown errors. Fee rejection records the rejected txid and height
  without consuming `SweepAttempts`.
  A later block and a higher usable estimate permit a new signed candidate
  with the same input, destination, sequence and locktime. For a valid
  existing payout, the absolute fee and feerate must increase within the
  existing cap; dust, unavailable or uneconomic estimates leave the
  obligation pending. The actual policy candidate determines the new fee;
  policies have different size budgets. Replacement estimates never use the
  emergency fallback.
- **Either candidate may confirm.** Cancel the old txconfirm interest before
  submitting a replacement, and attempt wallet removal as best-effort
  housekeeping. Removal errors are logged and do not block submission.
  Retain the old candidate's signed bytes. Confirmed spend evidence selects
  the winning candidate for completion and fee accounting. A replacement's
  failure, even permanent invalidity, cannot prove an earlier candidate
  will never confirm. Keep the obligation pending while that evidence
  arrives. Initial permanent and unknown failures retain bounded retries.
- **One unsigned destination per actor lifetime.** The actor wraps only its
  own sweep builder wallet so dust or signing deferrals reuse one script.
  The configured wallet still derives fresh addresses for other callers.
  After signing, the staged transaction retains its destination on restart.
- **Estimate before construction.** A fee-estimator error leaves the actor in
  `AwaitingSweepBroadcast` without deriving an address or consuming a sweep
  attempt. The next height retries estimation. An explicitly configured local
  network fallback or a policy-owned emergency rate permits construction
  without a fresh estimate; vHTLC policies use the latter because another
  valid leaf can race either recovery action.
- **A confirmed proof node confirms its ancestry.** Proof edges come from
  each node's own inputs, so recording a confirmation also records every
  unrecorded in-proof ancestor. Spend watches and txconfirm report the
  transactions of one block in no fixed order; recording only the reported
  child would fail planner validation and stop the FSM.
- **Reissue fails hard on missing state.** The
  `ReissueInFlightTransactions` and `ReissueSweepConfirmation`
  outbox branches return errors on a missing proof node or nil
  `sweepTx`. A silent `continue` would strand the FSM with no
  pending `txconfirm` subscription.
- **Re-admission resumes restored work.** `restoreCheckpoint` arms an
  actor-lifetime marker when the checkpoint is started. The first admission
  `Start` then uses `Resume` semantics to reissue staged work. The marker
  survives unrelated queued messages and clears only after a successful
  admission commit or an existing live-route retry performs the reissue.
  Later duplicate `Start` messages remain idempotent.
- **Registry dedup covers the whole trail.** `handleEnsure` checks
  `r.active`, `r.pending`, AND `Store.GetRecord` before spawning so
  a repeat for an already-terminal outpoint returns the historical
  `ActorID` and never overwrites stored sweep txid / failure reason.
  A **recoverable** terminal failure is the deliberate exception: the
  VTXO was rolled back to live (wavelength#602), so `handleEnsure`
  falls through both the `r.pending` and `Store.GetRecord` arms to
  re-admit a fresh exit rather than strand the recovered coin. Legacy
  terminal fee failures resume the same obligation after checkpoint and
  policy validation. Readmission waits for the old child to stop and its
  terminal persistence to finish, then persists a non-terminal row before
  spawning. The daemon's existing scan of VTXOs in unilateral exit supplies
  the boot-time Ensure request, including for historical terminal rows.
- **Fail-closed on restore gaps.** `handleEnsure` validates restorable
  non-terminal records via `validateRestorableRecords` before re-admitting
  them; a record with an unrecognized `ExitPolicyKind` or missing ref fails
  closed rather than spawning an actor that cannot build the final spend.
  Fresh admissions persist their pending record before returning. Best-height
  lookup, durable child start, and optional state refinement run outside the
  registry turn under a registry-owned context. Temporary height errors retry
  with capped backoff while the accepted job remains pending. Each lookup is
  bounded and shutdown cancels the retry. Per-exit retries log at debug.
  When the first retry reaches the backoff cap, the registry logs one info
  summary with the count of exits waiting for height, the oldest wait and
  the backend error. Only the last retry to succeed logs recovery. Shutdown
  clears tracking without reporting recovery. `childAdmissionResultMsg`
  serializes their results with terminal bookkeeping; child identity fences
  stale results from a replacement with the same actor ID. Shutdown cancels
  and joins these observers before returning. Restored pending records start
  with their saved policy identity if no child checkpoint exists; an existing
  checkpoint resumes idempotently. Later phases keep the explicit Resume path.
- **Fail-closed admission write.** `handleEnsure` calls
  `Store.UpsertRecord` synchronously and only returns `Created=true`
  after the record is durable. On write failure the spawned child is
  stopped and the caller sees an error. Deterministic backend startup errors
  after admission become failed records and recovery notifications. Child
  cancellation/deadline outcomes remain pending because they cannot prove
  absence of side effects. Subsequent updates stay on the async
  `requestPersist` path so transitions do not hold the registry turn.
- **Durable mailbox messages are TLV, not JSON.** Every message in
  `messages.go` implements `actor.TLVMessage` with a hand-written
  `Encode`/`Decode` driven by `tlv.Stream`. Inner record types start
  at 1 per message (the outer mailbox codec identifies which message).
  The checkpoint codec in `snapshot.go` is also TLV.
- **Checkpoint persists the sweep tx** via `wire.MsgTx.Serialize`
  under `checkpointSweepTxRecordType` so restore produces the exact
  same `b.sweepTx` as the pre-broadcast commit. Version 2 also persists
  rejected-candidate identity, retry height and prior signed candidates.
  Every checkpoint written by this build uses version 2, including exits
  that have not repriced. Version 1 remains readable; older binaries refuse
  version 2, so downgrade requires an explicit recovery plan for any exit
  checkpointed by this build.
- **Phase ↔ DB status mapping is lossless.** `PhaseSweepBroadcast`
  maps to `UnilateralExitJobStatusSweepBroadcasting` (=6) and
  `PhaseSweepConfirmation` to `UnilateralExitJobStatusSweeping` (=3)
  — they used to collide and erase the "built but not yet broadcast"
  vs "broadcast awaiting conf" distinction. `TriggerFraudSpend`
  round-trips through a dedicated
  `UnilateralExitJobTriggerFraudSpend` constant instead of silently
  downgrading to `TriggerManual`.
- **Sweep tx is v3 (TRUC).** `buildSweepTx` creates the sweep with
  `wire.NewMsgTx(arktx.TxVersion)` (= 3). The shared `txconfirm` CPFP
  broadcaster gates parent submission on v3/BIP-431 semantics;
  CSV-relative timelocks work for any `version >= 2` but the
  anchor-detection heuristic requires v3.
- **FSM outbox events are side-effect-only.** `RequestSweepBuild`,
  `EnsureReadyTransactions`, `ReissueInFlightTransactions`, and
  `ReissueSweepConfirmation` never mutate `JobState`; they are
  routed by `behavior.routeOutbox` to `txconfirm.Ask` calls outside
  the FSM.
- **All TxOut indexing goes through `safeTxOutPkScript`** —
  operator-sourced OOR artifacts flow into proof assembly, so a
  zero- or short-output node maps to a retryable error rather than
  a goroutine panic.

## Deep Docs

- [docs/durable_actor_quickstart.md](../docs/durable_actor_quickstart.md)
  — `TLVMessage`, `ActorBehavior`, migration checklist.
- [docs/durable_actor_architecture.md](../docs/durable_actor_architecture.md)
  — CDC pattern and durable mailbox lifecycle.
- [unrollplan/CLAUDE.md](../unrollplan/CLAUDE.md) — pure planner.
- [txconfirm/CLAUDE.md](../txconfirm/CLAUDE.md) — broadcast + CPFP.
- [lib/recovery/CLAUDE.md](../lib/recovery/CLAUDE.md) — immutable
  proof graph.
- [ARCHITECTURE.md](../ARCHITECTURE.md) — system-wide package map.

## Asset carrier safety

Asset-bearing VTXOs require an asset-aware transition. Plain Bitcoin spending,
non-asset forfeit signing, automatic refresh, and expired reclaim refuse them.
An unroll can materialize its presigned path, but its final Bitcoin sweep is
withheld, including a sweep restored from a checkpoint.

With an `AssetClaimer` configured, the matured exit of an asset VTXO is the
claimer's claim instead (`ClaimAssetVTXO(ctx, AssetClaimRequest)` carries the
VTXO descriptor, confirmation height hint, current chain height, and exit
policy kind/ref so custom composed vHTLC exits can resolve
`AssetExitSpendPolicy`, enforce CLTV maturity, and spend the matching composed
exit leaf to an external Taproot Assets V2 destination address, while standard
asset VTXO exits spend their composed CSV exit leaf). `ErrExitSpendNotMatured`
defers cleanly at debug level, `ErrAssetDestinationRequired` parks the matured
exit safely on-chain and sets `ExitProgress.AwaitingAssetDestination` until a
V2 destination is supplied (via `Unroll`/`Exit` or `assets.defaultexitaddress`),
transient claimer/chain/resolver errors retry at the next block, and
`ErrAssetClaimPermanent` drives `SweepBuildFailedEvent` (consuming
`maxSweepAttempts` per the standard sweep-build failure path) so deterministic
configuration or package failures transition to `Failed` and surface in
`last_error`. The claim pays no fee, so `startSweep` hands it to txconfirm
for CPFP
and follows it like a sweep, replacing any staged sweep. The asset backend
leaves the claim's relay to the job, so the job asks txconfirm for
`chainsource.DefaultFinalityDepth` confirmations and stays open, resuming the
relay after a restart, until the claim is final. The VTXO's spend watch sees
the claim at its first confirmation; that does not complete the job, only
txconfirm's report at the finality depth does. The claimer returns the same
claim on every call; one it cannot produce yet is retried at the next block.
A claim books no exit cost, because the carrier's satoshis leave for the
asset wallet, which the ledger does not track. `PlanExitFunding` prices an
asset exit as one more wallet-funded CPFP child and skips the dust and cost
checks, since the exit recovers the asset rather than the carrier's satoshis.
For the same reason it reports a zero `NetRecoveredSat`. Without a claimer
the exit stops before its final spend.

## Shutdown ownership

Daemon shutdown joins native workers and detached database/notification work
before closing shared stores. Child lifetime accounting survives removal from
the registry's active map. A caller's wait deadline does not release the daemon
cleanup owner. See [domain shutdown ownership](../docs/domain-shutdown.md).
