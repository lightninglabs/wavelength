# txconfirm

## Purpose

Generic "broadcast this signed tx, tell me when it confirms, and fee-bump
it via CPFP until it does" actor. Subsystem-neutral: no unroll/, vtxo/,
oor/, or round/ semantics leak in. Callers submit a signed v3/TRUC parent
via `EnsureConfirmedReq` and receive a terminal `TxConfirmed` or `TxFailed`
notification. Dedup is by txid: two callers asking to confirm the same
txid share a single confirmation watch, broadcast attempt, and CPFP child,
but each still receives its own terminal notification.

## Key Types

For field-level detail, use `go doc github.com/lightninglabs/wavelength/txconfirm.<Symbol>`.

- `TxBroadcasterActor` (`actor.go`) — message-driven orchestrator. Holds
  a txid-keyed tracked-tx map, runs a protofsm lifecycle per txid, and
  fans chainsource callbacks (confirmations, block epochs) into per-txid
  transitions.
- `CPFPBroadcaster` (`broadcaster.go`) — actor-free helper for broadcast
  mechanics: direct submission for txs without anchors, CPFP child
  construction for anchor parents, fee estimation, script-aware child
  vsize estimation, fee-input selection / reservation, BIP-125 Rule 3/4
  floor enforcement, and optional `TestMempoolAccept` preflight. Usable
  standalone for callers needing only the broadcast primitives. **Not
  safe for concurrent use** — `TxBroadcasterActor` serializes access.
  Constructed via `NewCPFPBroadcaster(BroadcasterConfig)`.
- `BroadcasterConfig` — `ChainSource`, `Wallet`, optional `Log`,
  `MaxFeeRateSatPerVByte` (default 100),
  `IncrementalRelayFeeSatPerVByte` (default 1; should match the node's
  `-incrementalrelayfee`), `PreSubmitTestMempoolAccept` (opt-in),
  `FeeInputJournal` (optional).
- `BroadcastRequest` / `BroadcastResult` — `CPFPBroadcaster.Submit`
  I/O. Request carries the signed parent `Tx` and a `Label`.
- Exported helpers usable standalone: `BuildCPFPChild`,
  `EstimatePackageFee`, `EstimateWeight`, `SelectFeeInput`.
- `Wallet` — interface required by the broadcaster: `ListUnspent`,
  `NewWalletPkScript`, `FinalizePsbt`, plus `wallet.OutputLeaser`
  (`LeaseOutput` / `ReleaseOutput`) for cross-subsystem UTXO lock
  coordination.
- `EnsureConfirmedReq` / `EnsureConfirmedResp` — public Ask API:
  register interest in a txid with `TargetConfs`, `ConfirmationPkScript`,
  `RetryUntilAccepted`, and a subscriber. An Ask error means the subscriber was not retained:
  no later notification arrives and the caller must re-send
  `EnsureConfirmedReq` to attach.
- `CancelInterestReq` / `CancelInterestResp` — drop a subscriber; the
  last subscriber's cancel tears down tracking.
- `BumpNowReq` / `BumpNowResp` — operator "bump this stuck tx now" Ask:
  forces an immediate CPFP bump at a supplied fee rate (clamped to the
  broadcaster's max) instead of waiting for the next interval. An entry
  holding an unapplied terminal transition answers `Bumped: false` instead
  of broadcasting again.
- `TxConfirmed` / `TxFailed` — terminal `Notification` types delivered
  to each subscriber. `TxFailed.Class` carries a `BroadcastFailureClass`:
  unknown, explicit fee rejection, or permanent invalidity. The conservative
  `ClassifyBroadcastFailure` helper recognizes RPC/HTTP reason strings;
  known/accepted outcomes must be handled first.
- `NewServiceKey` / `LookupRef` — actor-system service-key helpers
  (`ServiceKeyName = "txconfirm"`) so callers resolve the shared actor
  ref via the receptionist instead of holding a direct reference.
- `TxState` — `New`, `Broadcasting`, `AwaitingConfirmation`,
  `FeeBumping`, `Confirmed`, `Failed`. `Broadcasting` covers BOTH the
  initial attempt and the "reached no mempool, retrying" case;
  `AwaitingConfirmation` is reported only once the tx (or a redundant
  parent) is actually in a mempool.
- Sentinels: `ErrNonTRUCParent`, `ErrCPFPFeeInputUnavailable`,
  `ErrEnsureParamsMismatch`, `ErrFeeInputProducesDust`.
- `Config.BroadcastFailureAlertThreshold` — consecutive no-mempool
  failures before the operator escalation fires (default 3). Time to
  first alert ≈ threshold × `FeeBumpIntervalBlocks` blocks.
- Internal fee-input fanout FSM (`fee_bump_fsm_*.go`, driven from
  `fee_input_actor.go`) — when a CPFP broadcast fails with
  `ErrCPFPFeeInputUnavailable`, the actor fans a wallet self-payment
  out to fresh confirmed UTXOs, watches it via chainsource, and
  retries every stuck `Broadcasting` parent once it confirms.

## Relationships

- **Depends on**: `baselib/actor`, `baselib/protofsm`, `chainsource`
  (confirmation watches, block epochs, broadcast, package submission,
  fee estimation, preflight), `wallet` (`Utxo`, `OutputLeaser`,
  `LockID`), `lib/tx/arktx` (`TxVersion` constant, `IsAnchorOutput`).
- **Depended on by**: `unroll` (exit-tx confirmation), `wallet`
  (`wallet_sweep_actor.go` / `boarding_sweep_actor.go` confirm their
  sweep txs through `EnsureConfirmedReq` + `MapNotification`),
  `waved` (wiring/registration).
- **Sends → `chainsource`** (Ask): `BestHeightRequest`,
  `SubscribeBlocksRequest`, `RegisterConfRequest`,
  `UnsubscribeBlocksRequest`, `UnregisterConfRequest`, `BroadcastTxRequest`,
  `SubmitPackageRequest`, `TestMempoolAcceptRequest`,
  `FeeEstimateRequest`.
- **Sends → `Wallet`** (direct): `ListUnspent`, `NewWalletPkScript`,
  `FinalizePsbt`, `LeaseOutput`, `ReleaseOutput`.
- **Sends → caller subscriber** (Tell): `TxConfirmed`, `TxFailed`.
- **Receives ← `chainsource`** (mapped Tell refs): `BlockEpoch` →
  `blockEpochObservedMsg`; `ConfirmationEvent` →
  `confirmationObservedMsg`.
- **Receives ← API**: `EnsureConfirmedReq`, `CancelInterestReq`.

## Invariants

- LND-backed wallets implement `FeeInputConfirmer`: validate only the selected
  fee coin's confirmation against the active chain before signing. An orphaned
  new coin is skipped for this attempt; unavailable evidence stops the attempt.
  Cached replacement inputs are rechecked. A stale cached coin must not block
  another healthy cached or fresh coin. Retire its fee-input cache and lease
  while retaining parent tracking and accepted fee history. Unknown evidence
  preserves the reservation. A later confirmation restores eligibility through
  fresh wallet enumeration. Unknown confirmation evidence is distinct from fee
  shortage:
  it must not start fanout or direct-parent fallback.

- **Direct rejection classification.** Explicit fee or structural rejection
  of an anchorless candidate produces `TxFailed` even with
  `RetryUntilAccepted`. The signing owner can reprice a fee-rejected candidate;
  unchanged-byte retry cannot repair it. `TxFailed.Class` is recomputed from
  the stable stored reason on notification redelivery. Known/accepted outcomes
  are handled before classification.
- **Retry by contract.** Other errors on an anchor parent or a request with
  `RetryUntilAccepted` keep it in `Broadcasting` and retry at
  `FeeBumpIntervalBlocks`, with operator escalation after repeated failure.
  Anchor package fee rejection keeps its CPFP recovery path. A rejected
  child with a reported replacement fee floor stays in `Broadcasting` and
  retries above that floor. A structural
  `ErrNonTRUCParent` still fails; `ErrParentAlreadyBroadcast` advances to
  `AwaitingConfirmation`. Ordinary anchorless requests retain terminal failure
  by default, except for ambiguous missing/spent inputs. Those retain the
  signed candidate and confirmation watch and use the existing block-paced
  retry and escalation path, even without `RetryUntilAccepted`. The same tx
  may already be mined while its notification is still queued. Pending
  fee-input fanouts likewise retain their candidate/watch on these errors;
  they must not rebuild merely because a confirmed rebroadcast was ambiguous.
  A lost first split receipt retains the signed bytes, watches their local
  txid and excludes the original split inputs from other fee children.
  The daemon journals the signed split, assignments and height hint before
  first submit. Startup restores its input exclusions and confirmation watch.
  A committed save with a lost receipt is retried with the same bytes.
  A confirmed split whose journal clear fails retries on a later block.
  Pending fanouts also retain their reservations on transport or unclassified
  rebroadcast failures. The operational error stays visible, and retries
  remain block-paced; only an explicit rejection uses the rebuild path.
- **Strict dedup check**: two `EnsureConfirmedReq` for the same txid
  must agree on `TargetConfs`, `ConfirmationPkScript`, and
  `RetryUntilAccepted`; mismatches
  return `ErrEnsureParamsMismatch` rather than silently reusing the
  existing watch.
- **Setup errors stay retryable.** Setup includes the block subscription,
  confirmation watch and first transition from `New` to `Broadcasting`.
  If any step fails before submission, unwind the incomplete tracker and
  return an Ask error. A queued confirmation must never reach a tracker in
  `New`. Cleanup uses a detached, one-second context to unregister an
  attempted watch even if the request was cancelled. An existing shared
  block subscription stays active.
- **An Ask error never promises a notification.** State-read and broadcast
  errors return through the Ask after removing that request's subscriber.
  The caller must retry `EnsureConfirmedReq` to attach again. After an
  ambiguous broadcast result, the detached tracker keeps its confirmation
  watch until confirmation arrives or the next actor tick reconciles its
  pending terminal transition. An immediate retry returns another Ask error
  rather than attaching to that pending transition.
- **Reported state is proven, never guessed.** Response paths use the state
  established by a successful FSM transition. They never substitute
  `TxStateFailed` when a state query fails, and they do not perform a second
  query after a successful submission merely to build the response.
- **Failed terminal transitions are retried before broadcast.** A background
  path retains the terminal reason when its FSM transition fails. Block and
  fee-input retry paths apply that transition before attempting another
  broadcast. Confirmation or other forward progress clears the stale reason;
  only a transaction still in `Broadcasting` may be failed by the retry.
- **The per-txid FSM outlives the creating Ask.** `newTrackedTx` starts the
  state machine without the caller's cancellation or database transaction.
  Explicit setup cleanup, terminal eviction, cancellation, and actor shutdown
  stop it.
- **The fanout FSM is actor-owned.** Its first demand may arrive in an Ask.
  It starts without that turn's cancellation or database transaction and
  remains usable on later blocks. The actor joins each accepted transition
  despite caller cancellation before touching shared reservations again,
  then applies its outbox with a fresh bounded context. Each transition's IO
  has a 30-second ceiling. Shutdown joins the turn before stopping the worker;
  it cannot rely on OnStop to interrupt an in-flight transition.
- **TRUC version gate**: `CPFPBroadcaster.Submit` rejects parents whose
  `Tx.Version != arktx.TxVersion` (v3). Pattern-based anchor detection
  on non-v3 parents is structurally unsafe.
- **Replacement floor**: every fee bump runs through
  `applyReplacementFloor` before selecting a fee input, enforcing
  BIP-125 Rule 4 (strictly higher feerate) and Rule 3 (strictly higher
  absolute fee by at least `IncrementalRelayFeeSatPerVByte *
  packageVSize`) against the last successful submission for the same
  parent txid. Fee constraints learned from a foreign child use separate
  fields and are clamped to `MaxFeeRateSatPerVByte` before wallet input
  selection. This keeps fees bounded while retries continue to reach Core
  and detect when the conflict disappears.
- **Per-parent fee-input reservation**: each parent txid reserves the
  wallet UTXO(s) it has committed to. Reservations survive block
  boundaries and release only on eviction (terminal state) or when
  the CPFP child never reaches the mempool (fallback / preflight
  reject / package error). A parent IS allowed to re-pick UTXOs from
  its own reserved set — TRUC package RBF requires the new child to
  double-spend the previous child's fee input. Every failure arm after
  selection releases only a freshly selected input: an input carried over
  from an accepted package stays reserved, because the wallet stops
  listing it while the earlier child spends it in the mempool. The
  exception is a child rejected for missing or spent inputs: our own live
  child would draw a replacement error instead, so the input is gone and is
  released.
- **A live child's fee input survives a restart.** With
  `BroadcasterConfig.FeeInputJournal` set (waved uses the
  `txconfirm_fee_inputs` table), every confirmed reservation is recorded and
  removed on release, consumption by a fee split, or `Evict` (terminal state
  or the last cancel). Shutdown and an unwound setup call `Release` instead,
  which keeps the records for the next process. A parent's
  records are loaded once per process, before its first fee-input selection,
  so a replacement child can double-spend an input the wallet no longer
  lists. A recorded input another parent now holds is skipped, and a
  restored input is leased again. Journal errors are logged; the in-memory
  reservation stays authoritative.
- **An abandoned fee input is released, unless it was carried over.**
  When script-class reselection inside `broadcastWithCPFP` picks a
  different outpoint than the one first reserved, the original is
  released (reservation + wallet lease) so it does not stay locked for
  the parent's whole lifetime while nothing spends it (#664). The
  exception is an input **carried over from a prior committed bump**,
  which must stay reserved because the replacement child has to keep
  double-spending it. `feeOutpointReserved` draws that line by probing
  `parentStates` *before* the re-reservation; it deliberately does not
  create a parent state entry, so the probe cannot leak an empty shell.
- **Wallet-level lease coordination**: every reserved fee UTXO is
  also leased via `Wallet.LeaseOutput` (caller-scoped
  `txconfirmLockID`) and released on eviction/fallback. Lease errors
  are soft — the in-memory reservation map is the source of truth —
  but the lease closes a narrow cross-subsystem race.
- **Child vsize is script-aware**: `estimateChildVSize` uses
  `input.TxWeightEstimator` with the actual fee-input and change
  pkScripts (P2TR, P2WKH, nested-P2WKH, …). Unknown script classes
  fall back to P2WKH (which over-estimates for P2TR, safe for Rule 4).
- **Child fee input signals RBF** (`MaxTxInSequenceNum - 2 =
  0xfffffffd`) belt-and-suspenders; the anchor input keeps the
  sentinel sequence value.
- **PSBT finalization matches by outpoint, not position**:
  `signCPFPChild` locates the wallet-owned input by
  `PreviousOutPoint`, so wallets that reorder inputs (e.g. BIP-69) or
  add fee-bump inputs do not panic or silently mis-wire witnesses.
- **Service-key symmetry**: `RegisterConfRequest` and
  `UnregisterConfRequest` both carry `PkScript` so chainsource's
  txid+script keyed service-actor lookup resolves symmetrically.
- **Terminal eviction**: on Confirmed or Failed, the actor delivers
  terminal notifications first. If a subscriber is slow or transiently
  fails, the tracked entry is retained without a conf watch and
  retried on later actor ticks. Once every subscriber is notified or
  cancelled, the actor stops the per-txid FSM goroutine, releases
  per-parent broadcaster state (fee-bump history + reservations +
  wallet leases), and deletes the tracked-tx entry. Late callers
  after eviction re-register from scratch and receive an immediate
  `TxConfirmed` via the normal path if the tx is already on chain.
- **A stopped subscriber is dropped, not retried.** Terminal delivery is
  three-valued (`terminalNotifyOutcome`: `Pending` / `Delivered` /
  `SubscriberStopped`), not a bool. A `Tell` failing with
  `actor.ErrActorTerminated` or `actor.ErrMailboxClosed` can never succeed,
  so the subscriber is removed immediately rather than being retained for the
  reorg-aware `TxReorged` / `TxFinalized` tail — otherwise a dead subscriber
  keeps a confirmed entry (and its fee-input reservations and wallet leases)
  alive forever while `retryLifecycleNotifications` re-warns every tick. On
  the confirmed path, removal goes through `handleCancel`, so a dead *final*
  subscriber also releases the entry's resources. Only `Pending` — a
  transient failure or a delivery still running on the bounded async path —
  keeps `pendingConfirmed` set for the next tick. The same split applies on
  the deferred `handleTerminalNotifyResult` path, where a post-timeout stop
  is logged at debug and cancelled rather than warned.
- **Classify an existing-parent child failure by recovery action.** During an
  initial broadcast, if Core reports a replacement fee constraint, retain the
  strongest floor and keep the entry in `Broadcasting`; the next interval
  must construct a bounded replacement. `ErrParentAlreadyBroadcast` is
  reserved for a spent or missing anchor where no actionable floor exists,
  so the entry advances to
  `AwaitingConfirmation`. Both
  `recordInitialBroadcastOutcome` and the later fee-bump path log this sentinel
  at debug — keep the two consistent if either is touched. A later fee bump
  with `ErrConflictingChildRejected` also logs at debug: the parent is live
  and the learned fee floor guides its next retry. Unrelated bump failures
  still warn; initial no-mempool failures retain their escalation threshold.
  Regression coverage checks severity together with the learned floor,
  confirmation watch, retry spacing and eventual confirmation. A log-only
  absence assertion would also pass if the diagnostic were deleted.
- **Attach never inserts a dead subscriber**: `attachExistingSubscriber` only
  writes the subscriber into `entry.subscribers` on `Delivered` or `Pending`.
  On `SubscriberStopped` there is no tracked interest to unwind, because it
  was never recorded.

## Deep Docs

- [`doc.go`](doc.go) — Package-level overview covering architecture,
  lifecycle, CPFP correctness invariants, PSBT finalization,
  service-key round trip, and eviction.
- [ARCHITECTURE.md](../ARCHITECTURE.md) — System-wide package map.
