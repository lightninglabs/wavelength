# vtxo

## Purpose

Per-VTXO lifecycle management using a state machine that monitors expiry,
coordinates refresh (forfeit + new issuance), coordinates forfeit
signing, and tracks cooperative and unilateral spending paths. The
Manager actor is the single admission gate for all VTXO operations. The
VTXO FSM models lifecycle phases only, not business intent like refresh
versus leave. The package also hosts the `IncomingVTXOHandler` actor,
which materializes round-produced VTXOs from indexer push notifications
when the local wallet owns the receive script.

## Key Types

- `VTXOState` — Sealed interface for all states (Live, Spending, Spent, PendingForfeit, Forfeiting, Forfeited, UnilateralExit, Expired, Failed).
- `Descriptor` — Complete VTXO metadata: `Outpoint`, `Amount`, `PolicyTemplate`
  (the authoritative semantic policy for ownership/spend semantics),
  `PkScript`, `ClientKey` (keychain.KeyDescriptor), `OperatorKey`,
  `TapScript`, `Ancestry []Ancestry`, `RoundID`, `CommitmentTxID`,
  `BatchExpiry`, `RelativeExpiry`, `ChainDepth` (OOR hop count),
  `CreatedHeight`, `Status`, `ConstructionVersion` (zero-indexed build-rule
  version stamped at creation; validated only at the ingress edge, trusted
  verbatim once persisted). Use `EffectivePkScript`/`EffectivePolicyTemplate`
  to derive the current script/policy rather than reading `PkScript`
  directly, since custom policies decode through `PolicyTemplate`.
- `Manager` — Actor managing per-VTXO FSM instances, lifecycle, and admission gating. Configured via `ManagerConfig`. Supports `SelectAndReserveAssetSpendRequest` (via `SelectAssetVTXOCandidates`, strictly isolating live asset VTXOs matching one canonical `AssetRef` with sealed packages and, through `ManagerConfig.AssetTransferRoom`, proof path room for a transfer, largest-first up to `MaxInputs`; or explicit exact-outpoint reservation when `Outpoints` is set, rejecting duplicates, missing, non-asset, non-`Live`, and already-reserved outpoints and returning real `ReserveEpoch`s) alongside Bitcoin spend/forfeit selection.
- `ManagerConfig` — Configuration holding Store, Wallet, ChainSource,
  ActorSystem, ChainParams, ExpiryConfig, RoundActor ref, ChainResolver ref,
  `TimeoutActor`, optional `Log`, optional `LedgerSink fn.Option[ledger.Sink]`,
  `ForfeitVTXOActorAskTimeout`, `RefreshFeeQuoter`, `CriticalExitAssessor`,
  `FetchOperatorKey`, `ForfeitParticipantSigner`, `TerminalVTXOObserver`,
  `ExitOutcomeResolver`, and `ReservationStore`. Confirmed exit-cost accounting is emitted by unroll
  after final sweep confirmation. `ForfeitVTXOActorAskTimeout`
  (default 5 s) bounds forfeit and refresh child asks so a blocked child actor
  cannot monopolize the manager until the outer RPC deadline. Zero uses the
  default; negative disables the timeout. Spend-path asks keep the caller's
  context. `FetchOperatorKey` fetches the operator's current long-term key at
  refresh-join time so the new VTXO output's policy binds it (the old VTXO's
  stored key is never reused). `ForfeitParticipantSigner` collects non-local
  participant signatures for custom VTXO policies after connector assignment.
  `TerminalVTXOObserver` fires with the outpoint whenever a VTXO leaves the
  active set. `ExitOutcomeResolver` is called at startup to reconcile VTXOs
  still persisted in `VTXOStatusUnilateralExit` with their terminal job
  outcome. `ReservationStore` is used at startup to sweep orphaned Spending
  VTXOs. `TimeoutActor` is the shared non-blocking callback scheduler every
  spawned child uses to retain a manager notification that could not be
  delivered immediately; it must be running before manager recovery, and a nil
  ref preserves the legacy blocking `Tell`.
- `ExpiryConfig.MinRefreshAmount` / `ExpiryConfig.MinAssetRefreshAmount` /
  `ExpiryConfig.CanAutoRefreshAsset` — operator-term callbacks wired by `waved`.
  Automatic one-for-one refresh preserves each input's amount, so an input
  below its floor (`MinAssetRefreshAmount` for asset carriers when set,
  `MinRefreshAmount` otherwise) stays live for later epochs. Asset-bearing
  VTXOs fail closed unless `CanAutoRefreshAsset` is wired and admits the
  descriptor's asset, metadata and keys are complete and its composed BIP-322
  `AuthSpend` binds to `desc.PkScript` (checked before reservation so custom
  or misbound scripts never churn `PendingForfeit`), and the VTXO is live
  inside `FreeRefreshWindow`; `VTXOActor` attaches canonical `AssetRef`,
  `AssetAmount`, and composed BIP-322 `AuthSpend` onto
  `round.RefreshVTXORequest`, applies a staggered retry cooldown
  (`autoRefreshRetryDelayBlocks + assetAutoRefreshRetryStaggerBlocks`) on
  release to avoid lockstep retries with plain Bitcoin cohorts, and cohort
  expansion groups same-batch siblings strictly within the same kind/asset.
  For automatic asset refresh to fire before unilateral exit, the operator's
  `FreeRefreshWindow` must exceed `CalculateCriticalThreshold(vtxo)`
  (`max(36, 6*depth + RelativeExpiry)`); `VTXOActor` logs once at Info when a
  non-zero window cannot clear the critical threshold. Critical asset exits
  and expired asset VTXOs remain outside automatic refresh.
- `CustomForfeitInput` (`lib/actormsg`) — Describes a caller-supplied VTXO
  outside the wallet's live coin set that still needs a local actor to sign
  the exact round forfeit tx. `ActivateCustomForfeitInputsRequest` (sent by
  `wallet` before round-intent registration) spins up temporary
  `PendingForfeit` actors for these inputs; `DropCustomForfeitInputsRequest`
  (sent by `wallet` and `round` on rejection/rollback) tears them down.
  When an outpoint is untracked in `customForfeitSynthetic` (for example after
  a restart), teardown preserves temporary swap-row deletion while refusing to
  delete any stored VTXO row carrying a `TaprootAssetRoot`.
- `ForfeitParticipantSignRequest` / `ForfeitParticipantSigner` — Request
  describing the exact forfeit tx (connector prevout already assigned) that a
  non-local participant must sign, and the hook that supplies those
  signatures for custom VTXO policies.
- `ExitOutcomeResolution` — Terminal result for an exiting VTXO: `Outcome`
  (`ExitOutcomeRecoverable` or `ExitOutcomeConfirmed`), `Reason`, and
  `ExitPolicyKind` (`actormsg.ExitPolicyKind`) — the exit-spend policy the
  unroll job ran under, so boot reconciliation can tell a recovery-only target
  (a non-standard policy such as a vHTLC refund) apart from a normal wallet coin
  and avoid reliving the former.
- `ExitOutcomeResolver` — Function type
  `func(ctx, wire.OutPoint) (fn.Option[ExitOutcomeResolution], error)`.
  Returns `None` when the job has no terminal result yet.
- `SpendingReservationStore` — Narrow interface the VTXO manager uses for its
  startup orphan sweep: `ListReservedOutpoints(ctx) ([]wire.OutPoint, error)`.
  Intentionally small to avoid coupling vtxo to the concrete db type or oor.
- `VTXOActorConfig.LedgerSink` — Per-VTXO actor field plumbed from the
  manager. The VTXO actor cannot determine the confirmed on-chain miner fee,
  so its `emitExitCost` helper is intentionally empty; unroll emits
  `ExitCostMsg` after the final sweep confirms.
- `CheckForfeitAdmission(desc *Descriptor) error` — advisory pre-check
  answering whether a VTXO may be committed to a *new* cooperative forfeit
  (leave, refresh, or in-round send). `Live` and `Expired` are admissible —
  expired coins are recoverable only by forfeiting them into an ordinary
  round, so refusing them would strand the value permanently. Everything else
  returns a sentinel naming what holds the coin: `ErrForfeitInFlight`
  (`PendingForfeit`/`Forfeiting`, with the round ID once one is stamped),
  `ErrVTXOLiquidityLocked` (`Spending`), `ErrExitInFlight`
  (`UnilateralExit`), or `ErrVTXOTerminal` (terminal, or a nil descriptor).
  Callers: `waved.admitLeaveTargets` and `waved.exitPlanRoundCommitment`.
- `ErrForfeitInFlight` / `ErrExitInFlight` / `ErrVTXOTerminal` /
  `ErrVTXOLiquidityLocked` (`admission_errors.go`) — admission sentinels;
  match with `errors.Is`. `ErrForfeitReleaseRoundMismatch` reports a stale or
  unowned release delivered to a VTXO already forfeiting for another round.
- `VTXOEvent` — Inbound events (BlockEpochEvent, ForfeitRequest, ForfeitConfirmed, SpendReserveEvent, SpendCompletedEvent, etc.).
- `VTXOOutMsg` — Outbound messages (ForfeitRequest, ExpiringNotify, StatusUpdate, Terminated).
- `FilterOptions` / `FilterDescriptors` — VTXO filtering by expiry status, spend state, etc.
- `GetActiveVTXOCountRequest` / `GetActiveVTXOCountResponse` — Ask-message for querying active VTXO count from the manager.
- `ManagerMsg` / `ManagerResp` — Type aliases for `actormsg.VTXOManagerMsg` / `actormsg.VTXOManagerResp` (admission types live in `lib/actormsg` to avoid import cycles).
- `IncomingVTXOHandler` — Actor that consumes `arkrpc.IncomingVTXOEvent` push
  notifications through a durable mailbox, looks up the receive script,
  fetches ancestry, requires a positive chain-authenticated batch expiry,
  persists the descriptor, and tells the manager via
  `VTXOsMaterializedNotification`. Transient failures postpone the durable
  event without consuming its retry budget. Indexer and persistence failures
  are bounded by ten minutes from `actor.DeliveryEnqueuedAt`; past that horizon
  the ordinary Tell retry policy can dead-letter the event. Confirmation waits,
  including incomplete confirmation snapshots, have no wall-clock deadline:
  elapsed time cannot prove a commitment will never confirm, and dead letters
  have no automatic redrive. Both outcomes emit `metrics.DeliveryPostponeMsg`
  with a coarse cause; repeated authentication failures log at `Debug`. The
  push's expiry and relative-expiry scalars are not trusted. Only created
  events are acted on; unknown event kinds and unowned scripts are silently
  ignored.
- `IncomingVTXOMsg` / `IncomingVTXOResp` — Durable actor envelope wrapping an `arkrpc.IncomingVTXOEvent` and the `any`-typed response. Its TLV codec preserves the full protobuf across restart redelivery.
- `IncomingVTXOServiceKey` — Well-known service key (`"incoming-vtxo-handler"`) used by `waved` to register the actor and by `serverconn.EventRouter` to dispatch routed events.
- `OwnedReceiveScript` / `OwnedScriptLookup` — Read-only view of the owned receive scripts store used by the incoming handler. `LookupOwnedReceiveScript` returns `sql.ErrNoRows` for unknown scripts; the handler treats this as "not ours" and exits cleanly.
- `IncomingVTXOStore` — Narrow persistence interface (`SaveVTXO` plus `GetVTXO`) used by the incoming handler. Reload closes the save-before-ack crash window by matching the immutable identity and authenticated expiry, then returning the canonical stored descriptor for manager notification.
- `VTXOsMaterializedNotification` — Manager-facing notification carrying already-persisted descriptors; the manager spawns one actor per descriptor without performing another store write. Used by both the OOR receive path and the new incoming round VTXO handler.
- `LazyChainResolver` — Forwarding `TellOnlyRef[ExpiringNotification]` that buffers notifications until `Set()` wires the real chain-resolver target. Breaks the init-order dependency between the VTXO manager (which spawns `LazyChainResolver` at startup) and the unroll registry (which is wired after the VTXO manager starts). Buffered notifications are replayed in-order on `Set()`.
- `RefreshFeeQuoter` — Function type `func(ctx, amount btcutil.Amount, remainingBlocks uint32) btcutil.Amount`. Optional hook on `VTXOActorConfig`; invoked as an **advisory preview** before each auto-refresh emission to estimate the per-input operator fee for UX surfaces. Under the seal-time fee handshake (#270) the server is the binding fee authority — the quoter's return value is no longer attached to the wire intent. Nil quoter (legacy and test paths) yields `OperatorFee=0` on the harness-local `RefreshVTXORequest`, which has no effect on the round protocol.
- `CriticalExitAssessor` — Function type
  `func(ctx, *Descriptor) (CriticalExitAssessment, error)`. Optional hook on
  `ManagerConfig`, propagated to every spawned `VTXOActor`. Answers whether the
  backing wallet can actually fund and execute the unilateral exit package at
  the current fee rate, *before* a critical-expiry VTXO commits to that path.
  `waved` wires it to `rpcServer.assessAutomaticCriticalExit`, the same
  feasibility model the manual exit RPC uses, so automatic and manual exit
  decisions cannot drift.
- `CriticalExitAssessment` — `{Feasible bool, Reason string}`. `Reason` is a
  short, stable diagnostic recorded in the "Automatic expiry decision" log when
  `Feasible` is false; it is a log field, not a wire value.

## Relationships

- **Depends on**: `baselib/protofsm` (FSM engine), `baselib/actor` (actor system), `lib/types` (`Ancestry`), `lib/arkscript` (taproot construction and policy helpers in `IncomingVTXOHandler`), `lib/actormsg` (admission and custom-forfeit message types), `arkrpc` (`IncomingVTXOEvent`), `chainsource` (block epochs), `coinselect` (largest-first VTXO selection), `metrics` (optional `OORTransferReceivedMsg` sink), `ledger` (`Sink` type for compatibility with manager wiring), `timeout` (non-blocking retry scheduler for manager notifications), `unroll` (via `ExitOutcomeResolver` callback wired by `waved`).
- **Depended on by**: `round` (triggers forfeit requests), `oor` (incoming VTXOs), `wallet` (admission gating), `db` (persistence), `waved` (wiring, owned-script adapters, incoming event route, `CheckForfeitAdmission` for the leave filter and exit-plan advisory, and `assessAutomaticCriticalExit` supplying `CriticalExitAssessor`), `sdk/swaps` (forfeit sign-request conversion).
- **Sends**:
  - → `round` (via manager relay): `RelayToRoundMsg` wrapping `ForfeitSignatureSubmission`
  - → `db` (via outbox): `VTXOStatusUpdate`
  - → `vtxo` manager: `VTXOTerminatedNotification`, `RelayToRoundMsg`, `VTXOsMaterializedNotification` (from `IncomingVTXOHandler`)
  - → `ledger` actor: no direct messages; unroll emits confirmed
    `ExitCostMsg` after sweep confirmation
- **Receives**:
  - ← `round`: `ForfeitRequestEvent`, `ForfeitConfirmedEvent`, `ForfeitSignedEvent`, `ForfeitReleasedEvent`, `BlockEpochEvent`, `PendingForfeitEvent`, `SpendReserveEvent`, `SpendReleasedEvent`, `SpendCompletedEvent`, `ResumeVTXOEvent`
  - ← `wallet` (via `lib/actormsg`): `SelectAndReserveSpendRequest`, `ReleaseSpendRequest`, `CompleteSpendRequest`, `ReserveForfeitRequest`, `ReleaseForfeitRequest`, `SelectAndReserveForfeitRequest`, `ActivateCustomForfeitInputsRequest`, `DropCustomForfeitInputsRequest`
  - ← `round` (via `lib/actormsg`): `DropCustomForfeitInputsRequest` (rollback on rejected round intent)
  - ← `chainsource` (via Manager): `BlockEpochEvent`
  - ← `chainsource` (`BestHeightRequest` the manager sends for it on spawn): `startTipEvent`
  - ← `serverconn` (via `EventRouter` route `MethodIncomingVTXO`): `IncomingVTXOMsg` (wrapping `arkrpc.IncomingVTXOEvent`), routed to `IncomingVTXOHandler`
  - ← `unroll` (via `RegistryConfig.VTXOExitObserver`, forwarded by `waved`): `ExitOutcomeNotification` — terminal exit job result forwarded to reconcile VTXO lifecycle after an unroll completes or fails cleanly

## Multi-Tree Ancestry

- `Descriptor.Ancestry []Ancestry` replaces the singular
  `Descriptor.TreePath` field. Round-direct VTXOs carry a length-1
  slice; multi-input OOR VTXOs carry one entry per distinct
  contributing (commitment tx, tree path) pair. Entries may share a
  commitment txid when the inputs sat at different leaves of one
  commitment tree — each leaf needs its own root-to-leaf path.
- Each `Ancestry` carries `TreePath`, `CommitmentTxID`, `InputIndices`
  (Ark tx input indices the fragment serves), `TreeDepth`, the commitment
  height hint, and the sweep key/delay evidence bound to the tree's sweep
  tapscript root.
- `Descriptor.MaxTreeDepth()` returns `max(TreeDepth)` across the
  ancestry slice for callers that need worst-case unilateral-exit
  timing (e.g. `expiry.go`).
- The DB persistence layer stores ancestry rows in the
  `vtxo_ancestry_paths` side table (migration 000004) keyed by VTXO
  outpoint; routine queries (`ListUnspentVTXOs`, `GetVTXO`) skip the
  ancestry join and only load it when the unroller resolves an exit.

## Invariants

- **A refused input stops only its collecting attempt.** An exiting VTXO
  explicitly refuses `ForfeitRequestEvent`. Its actor sends
  `ForfeitSignatureRejected` through the retained manager relay with the
  request's round ID and input outpoint. The round fails only while collecting
  that expected input and before its signature has arrived. Foreign, duplicate
  and checkpointed-state notices cannot release another owner's inputs.
  See [round input ownership](../docs/round-input-ownership.md).

- Startup checks each recovered VTXO's persisted `ForfeitRoundID` against
  the local consuming round before spawning an actor. A nonzero commitment
  txid and positive confirmation height retire the input as `Forfeited`, even
  when legacy exit recovery left it `Expired`. Lookup and write errors stop
  startup; missing or unconfirmed evidence never terminalizes a claim. The
  same proof check precedes clean-failure and conflicted-exit recovery at
  runtime. A source-batch
  sweep alone does not prove that a VTXO remains unconsumed.

- Indexed VTXOs pass `vtxo.IndexedAncestryFromRPC` before new acceptance.
  It verifies signed tree/transaction paths to the exact target outpoint,
  value, and script. OOR inventory includes `ancestry_packages` to connect
  round leaves to the target. Sweep expiry is then derived separately from
  locally confirmed batch outputs. A valid unrelated batch cannot authorize
  a received target. Existing persisted live rows are outside this check.

- **New incoming expiry is authenticated before persistence.** The thin
  indexer event is only a wake-up hint. `AuthenticateBatchExpiry` reconstructs
  the sweep leaf, recomputes the tree-root output script (combining
  `SweepTapscriptRoot` with `BatchAssetRoot` via `tree.AssetSigningTweak` when
  present on an asset tree), byte-matches that output in a locally confirmed
  commitment transaction, and derives the earliest
  `confirmation height + sweep delay` across ancestry fragments.
  `AuthenticateBatchEvidence` derives creation height from the earliest
  confirmation in the same lookups, replacing the indexer hint before
  persistence. Legacy persisted rows retain the expiry/creation consistency
  guard because they carry no durable authentication marker. Each child actor
  retries a bounded creation-height repair on block epochs when creation
  exceeds expiry, and updates only creation height if confirmed ancestry
  independently reproduces the saved expiry.
  Lookup or save failures leave the durable event pending for retry. Existing
  persisted rows are not rewritten by this path.

- **Expiry is persisted and non-terminal.** `LiveState` + `ExpiryStatusExpired`
  transitions to `ExpiredState` and emits `VTXOStatusUpdate{Expired}`. It does
  NOT emit `VTXOTerminatedNotification`: the value is still recoverable by
  forfeiting the VTXO in an ordinary round, so the actor stays alive to hold
  the descriptor and signing material forfeit needs. `ExpiredState` accepts
  `PendingForfeitEvent`/`ForfeitRequestEvent` (the reclaim path, which reuses
  `LiveState.handleForfeitRequest` verbatim so the two cannot drift), refuses
  `SpendReserveEvent` (nothing left to spend cooperatively until reissued),
  and refuses `ForceUnrollEvent` — an exit started past expiry must confirm
  the whole ancestry and then wait out the exit CSV while racing an
  already-spendable operator sweep, so it burns fees on an exit that cannot
  land.
- **Expired VTXOs are recovered but not spendable.** `ListLiveVTXOs` excludes
  them (it feeds spendable balance and refresh estimation);
  `ListRecoverableVTXOs` includes them and is what `Manager.Start` recovers
  actors from. Coin selection is already `VTXOStatusLive`-scoped via
  `ListSelectionCandidatesByStatus`, so it excludes them by construction.
- VTXO actor state is the single source of truth for availability.
- **An actor classifies its expiry when it starts.** After `Start`, the
  manager asks the chain source for the current tip on the actor's behalf with
  `actor.AskThen`, and the answer comes back as the actor's own
  `startTipEvent`, which `Receive` turns into a `BlockEpochEvent`. Without it,
  an actor spawned after the startup reconcile (every VTXO a recovery scan
  materializes, every OOR receive) waits for the next block, and an already
  expired VTXO counts as spendable until then. The ask never waits on the
  manager's turn. A spawn path that persists the VTXO's status itself after
  spawning (`recoverExitedVTXO`, `conflictExitedVTXO`) sends the ask only once
  that write is done, through `spawnUnclassifiedVTXOActor`; otherwise its
  write could overwrite the status the actor persisted on the tip. An answer
  no newer than an epoch the actor already received is dropped, because the
  ask and the block subscription are separate delivery paths. The tip only
  classifies: an actor outside `LiveState` ignores it, since there an epoch
  can start a reclaim (`ExpiredState`) or an exit (reserved states), which
  must not run the moment an actor is spawned. In `LiveState` the tip runs
  the same bounded legacy creation-height repair a block epoch runs, then is
  applied only when the VTXO has expired at it. A tip inside the refresh or
  critical window would reserve the coin for an automatic refresh or exit,
  so that decision waits for the next block.
- Forfeit transaction is not broadcast until the connector output's round confirms (atomic replacement).
- Refresh is auto-triggered at configurable height before expiry.
- `ExpiryConfig.MaxPaymentCLTV` reserves a total Lightning CLTV window above
  the VTXO-specific critical threshold and `MinRefreshBuffer`. Zero disables
  the payment reserve. The calculation saturates at `math.MaxInt32`, so an
  extreme direct package configuration cannot wrap and postpone refresh. If
  a round-direct VTXO's known batch lifetime cannot satisfy the requested
  reserve plus one healthy retry buffer, the actor logs the mismatch at info
  level when it starts and uses the base refresh policy. OOR descendants keep
  the reserve because one refresh can mint a full-lifetime replacement.
- Automatic refresh waits for the advertised fee-waiver window, including
  cohort admission and unfunded-critical recovery. A disabled window prevents
  pre-expiry automatic refresh. The round layer rejects every nonzero automatic
  fee, including re-quotes and mixed manual/automatic rounds. A nil terms
  callback leaves eligibility to that quote check.
- At the desired maintenance boundary, the actor fetches fresh operator terms
  before reserving inputs. Even a cached late window allows this lookup, so an
  operator can widen its window without restarting the wallet. While waiting,
  each actor polls at most once per six blocks. Entering the cached window or
  becoming eligible through another actor's terms update bypasses the poll
  delay and still fetches the join-time key. Restart and backward epochs allow
  a fresh lookup. Critical-exit assessment still runs on every critical epoch.
  The window never postpones critical-exit handling. Operators must make the waiver wide
  enough for safe maintenance; a late waiver can lead to an on-chain exit.
- **Automatic refresh refuses an impossible replacement output.** One-for-one
  maintenance carries each input's amount into a new output before fees, so an
  input below the operator's current minimum VTXO amount cannot succeed even
  at a zero fee — and because the cohort shares one round, a single
  below-minimum input poisons every otherwise valid sibling. Both
  `LiveState.autoRefreshTransition` (threshold, critical, and cohort paths) and
  `ExpiredState`'s reclaim branch gate on `ExpiryConfig.canAutoRefresh` and
  retain their original state rather than reserving the input. The coin stays
  available for manual aggregation and funded critical exits, which do not use
  this gate. `VTXOActor.preflightAutoRefresh` refreshes operator terms ahead of
  reclaim and the unfunded-critical fallback as well, so a stale high minimum
  cannot permanently suppress later recovery; a terms lookup failure leaves the
  durable row untouched. Quote-time checks still own fee policy.
- **A child must stay responsive while the manager waits on it.** When many
  claims cross their refresh threshold in one block, child relays fill the
  manager mailbox, and a manager parked on a cohort `Ask` against a child that
  is itself parked on a blocking relay `Tell` deadlocks the pair until the ask
  times out. `VTXOActor.deliverManagerNotification` (`manager_delivery.go`)
  therefore tries `TryTell` first and, on a full mailbox, hands the *exact*
  message to the shared `TimeoutActor`, whose callbacks never block. One timer
  entry (keyed by a fresh UUID so a later notification cannot replace
  undelivered work) owns the message across retries, with no parked sender
  goroutine and no larger queue. Terminated/closed mailboxes are returned
  as-is rather than retained, and the notification travels under
  `context.WithoutCancel` because it belongs to the persisted transition, not
  to the receive turn that produced it.
- **A retained automatic relay is fenced to the reservation that emitted it.**
  A deferred leader relay can outlive its own `PendingForfeit` claim, so the
  child wraps it in `deferredRefreshRelay` carrying a child-owned
  `*atomic.Bool`. `VTXOActor.Receive` clears that token once persistence and
  the state transition move the actor out of `PendingForfeit`, and the manager
  checks it before anything else — including cohort markers, since a later
  height may already have replaced the marker for this outpoint. Without the
  fence an old-height notification could resubmit a claim a newer attempt
  already owns.
- **A same-height automatic handoff marker is retained, not consumed.**
  `adoptedAutoRefreshRelays` records every automatic relay the manager handed
  off at a given trigger height, including adopted pending leaders, and
  `consumeAdoptedAutoRefreshRelay` no longer deletes the entry.
  `coordinateAutoRefreshCohort` skips a pending candidate whose marker matches
  the current trigger height, so a later overlapping cohort cannot adopt an
  already-relayed reservation and release it while the first round still owns
  it. Marker retention is bounded by terminal cleanup
  (`handleVTXOTerminated` deletes the entry); a later trigger height and a
  restart both permit retry.
- **Critical expiry means "the unilateral time budget is now active", not
  "exit now".** `ExpiryStatusCritical` used to escalate a `LiveState` or
  `PendingForfeitState` VTXO straight to `UnilateralExitState`. It no longer
  does unconditionally: `VTXOActor.preflightCriticalExit` intercepts the
  `BlockEpochEvent` and consults `CriticalExitAssessor` first. An explicitly
  infeasible verdict (the wallet cannot fund the exit package at the current
  fee rate) is rewritten into the actor-local `criticalRefreshEvent`, which
  attempts free-window cooperative refresh in `LiveState` and keeps `PendingForfeitState`
  waiting on its in-flight round. Entering an exit the wallet cannot pay for
  would abandon a still-available cooperative round for a recovery that cannot
  make progress. `waverpc`'s `VTXO_EXPIRY_STATUS_CRITICAL` comment carries the
  same weakened meaning; do not re-document it as an exit trigger.
- **The viability preflight fails open, and re-runs every block.** A nil
  `CriticalExitAssessor`, an assessor error, and a feasible verdict all leave
  the `BlockEpochEvent` untouched, preserving the direct unilateral-exit
  transition — an unavailable assessment must never suppress the safety path
  (the error case logs at `Warn` precisely because it degrades a safety
  decision). Because the check is redone on each block rather than latched into
  a state, funding the wallet restores the unilateral path with no extra state
  transition, and a permanently unfundable VTXO keeps retrying cooperative
  refresh instead of spinning on an exit that cannot land.
- `criticalRefreshEvent` is **actor-local** and deliberately unexported: it is
  synthesized by the actor's own preflight, never sent across a package
  boundary. External block notifications remain `BlockEpochEvent`.
- Once ForfeitedState is reached, the old VTXO is unspendable; the new VTXO is available only after round confirmation.
- SpendingState is persisted as VTXOStatusSpending and survives restarts.
- OOR completion transitions VTXOs to SpentState through the VTXO actor FSM, not by direct store writes.
- A VTXO in SpendingState cannot be admitted for cooperative consumption, and vice versa.
- The `ExpiringNotification` Tell to the chain resolver is sent outside the
  FSM transition context via a detached goroutine (using `context.WithoutCancel`
  on the actor turn context). This prevents a slow or blocking chain resolver
  from stalling the VTXO actor's turn and delays the notification delivery
  past the FSM transition without affecting the transition outcome.
- **Startup reconcile of unilateral-exit VTXOs.** When `ManagerConfig.ExitOutcomeResolver` is set, `Start` calls `reconcileUnilateralExits` after recovering actors. For each VTXO in `VTXOStatusUnilateralExit`, it resolves the terminal outcome (carrying the resolved `ExitPolicyKind` on the `ExitOutcomeNotification`): `ExitOutcomeRecoverable` (no on-chain footprint) rolls a standard-policy VTXO back to `LiveState` and spawns a fresh actor, but a recovery-only target (`ExitPolicyKind.Valid()`) is held in `UnilateralExitState` rather than relived; `ExitOutcomeConfirmed` retires it to `SpentState`. `None` (job still running) is left untouched.
- **Startup sweep of orphaned Spending VTXOs.** When `ManagerConfig.ReservationStore` is set, `Start` calls `sweepOrphanedReservations` after all actors are recovered. A Spending VTXO with no reservation row in the durable index is provably orphaned (its spend session died before checkpointing) and is released back to `LiveState` via `SpendReleasedEvent`. The sweep aborts entirely if `ListReservedOutpoints` fails to avoid releasing VTXOs an in-flight spend still owns.
- **Startup sweep of orphaned forfeits.** `Start` calls `releaseOrphanedForfeits` after actor recovery. Any VTXO still in `VTXOStatusPendingForfeit` is provably orphaned and returns to `LiveState`. A `Forfeiting` VTXO can also be stranded before signature handoff because actors persist their signed transaction while the round is still collecting peers. The manager releases it only when `forfeit_round_id` is present and the round store explicitly reports no durable checkpoint; a missing binding, lookup error, or existing round row fails closed and retains `Forfeiting`. The release carries the descriptor's `forfeit_round_id`.
- **Forfeit releases are round-fenced after signature handoff.**
  `PendingForfeitState` accepts an unscoped release because no round owns the
  coin yet. `ForfeitingState` accepts a release only when its round ID matches
  `NewRoundID`; a mismatch returns `ErrForfeitReleaseRoundMismatch` and keeps
  the VTXO reserved.
- **Startup expiry reconciliation.** After round registration, `vtxo.ReconcileExpiry` asks the manager to release orphan reservations and snapshot its child references. The daemon then drives the snapshot sequentially outside the manager receive loop, so child refresh relays and termination notifications can drain. Startup still waits for the pass, caller cancellation stops it, and each child ask retains the configured timeout. Child FSMs remain the sole owners of lifecycle transitions and persistence.
- **Confirmed-forfeit startup reconcile.** The caller-owned startup pass first lists recovered `Forfeiting` descriptors and re-drives `ForfeitConfirmedEvent` only when the joined `Settlement` has `Height > 0`, closing a crash between round finalization and the original best-effort confirmation Tell. A missing settlement, height zero, lookup error, missing actor, or actor error fails closed in `Forfeiting`.
- **Round startup relay gate.** Production sets `ManagerConfig.DeferAutomaticRefreshUntilRoundReady` because manager recovery precedes round-actor registration. An automatic refresh relay during that bounded window is not sent to the unresolved service key: its reservation is rolled back and logged at `Debug`, then the post-registration `ReconcileExpiryRequest` opens the gate before releasing and re-driving urgent expiry work at the current tip. Non-critical live refreshes retain their bounded retry cooldown. Manual relays and every routing failure after the gate opens retain the ordinary `Warn` path; do not broaden the startup classification to `ErrNoActorsAvailable` or connection errors in general.
- **Atomic reservation cleanup.** `VTXOStore.UpdateVTXOStatusReleasingReservation` deletes the spending-reservation row in the same transaction as the VTXO status change when a VTXO leaves `SpendingState` (via `SpendReleasedEvent`, `SpendCompletedEvent`, or escalation to `UnilateralExitState`). This prevents the durable index from retaining stale rows that would mask a future orphan on the same outpoint.
- `ForceUnrollEvent` unifies every unilateral-exit trigger (manual `Unroll` RPC, fraud spend, vHTLC recovery) behind the manager's admission gate. It carries a `Trigger actormsg.UnrollTrigger` (zero value admits as critical expiry) and an `ExitPolicy fn.Option[actormsg.ExitPolicy]` (None selects the standard VTXO timeout policy); both ride through to the emitted `ExpiringNotification` so the chain-resolver bridge admits the registry job under the right `StartTrigger` and persists the correct exit-spend policy. It is accepted in `LiveState`, `PendingForfeitState`, `SpendingState`, and `ForfeitingState`: each transitions to `UnilateralExitState` and emits `ExpiringNotification` (trigger + exit policy threaded through) + `VTXOStatusUpdate{UnilateralExit}`. **`ForfeitingState` qualifies that once `forfeitSignatureIssued()`** (`ForfeitTxID` stamped by `ForfeitSignedEvent`, or the retained `ForfeitTx` restored on crash recovery): a `UnrollTriggerCriticalExpiry` event self-loops instead of escalating, because the operator can spend the coin into a connector immediately, so the exit races a transaction that has already won (wavelength#845). That self-loop is neither terminal nor `ExpiredState`, so `handleForceUnroll` detects it explicitly (prior and new state both `*ForfeitingState`) and reports `ForceUnrollResponse{Accepted: false, Reason: "forfeit signature already issued; ..."}` — without that case the caller is told an exit was accepted for a job that was never scheduled. The block-epoch critical-expiry branch carries the same guard — the chain-resolver bridge admits expiry-driven exits through both doors, so guarding one alone would leave the same doomed exit reachable by the other. Manual and fraud-spend triggers still escalate: a fraud spend means the operator has already moved against us, and a manual unroll is an explicit decision that must not be silently dropped (it is also the only lever left if the operator is unreachable and the commitment never confirms, in which case the forfeit can never confirm either and the exit is the correct recovery). It does **not** emit `VTXOTerminatedNotification` on intent — `UnilateralExitState` is **non-terminal**, so the actor stays alive to observe the exit. Truly terminal states (`Spent`, `Forfeited`, `Failed`) self-loop; the manager maps that self-loop back to `ForceUnrollResponse{Accepted: false, Reason: "already terminal"}`. A `ForceUnrollEvent` on a VTXO already in `UnilateralExitState` is an idempotent re-admission, not a no-op: the actor stays in `UnilateralExitState`, does not re-persist the status, and **re-emits** the `ExpiringNotification` under the same trigger/policy so the chain-resolver bridge re-admits the job (the first admission's best-effort Tell can be lost to a crash before the registry writes its record; the registry dedups against a live record, so a redundant re-admit is a benign no-op).
- `UnilateralExitState` is **non-terminal** and observed, not fire-and-forget. The actor survives until the unroll job reports a terminal outcome via the manager's `ExitOutcomeNotification`: `ExitOutcomeRecoverable` (the unroll failed with no on-chain footprint) drives `ExitFailedEvent` → `LiveState` + `VTXOStatusUpdate{Live}`, while `ExitOutcomeConfirmed` (the exit confirmed on-chain) drives `ExitConfirmedEvent` → terminal `SpentState` + `VTXOTerminatedNotification` (the actor is reaped here, gated on a terminal on-chain event rather than the user's intent). A recoverable failure of a **recovery-only** target (`ExitOutcomeNotification.ExitPolicyKind.Valid()`, e.g. a vHTLC refund) is the exception: the manager holds the coin in `UnilateralExitState` rather than reliving it, since it is a swap-contract output, not spendable wallet liquidity, and reliving it would inflate balance and feed coin selection and sweep-all. This guard short-circuits before any store access; the owning recovery subsystem is responsible for retrying or terminal-failing the refund. When the actor is absent (e.g. a daemon restart, since exiting VTXOs are excluded from `ListLiveVTXOs` recovery) the manager re-materializes a live actor from the persisted descriptor (recover) or persists `VTXOStatusSpent` directly (confirm).
- `Manager.handleForceUnroll` uses `Ask` (not `Tell`) so FSM errors and self-loop no-ops surface as structured `ForceUnrollResponse{Accepted, Reason}` instead of a uniform `Accepted:true` that masks work that was never scheduled. Every self-loop `ForceUnrollEvent` case must have a matching branch here; a new one that does not is reported as an accepted exit.
- **A second `PendingForfeitEvent` is refused, in `PendingForfeitState` as well as in `ForfeitingState`.** `Manager.handleReserveForfeit` validates only that an actor exists and that the outpoint is not spend-reserved, then trusts the FSM, so the FSM is the only place a duplicate claim can be caught. `PendingForfeitState` used to self-loop on it as a harmless duplicate, which meant a leave whose advisory `CheckForfeitAdmission` pre-check passed while the coin was live, and which then raced a concurrent claim, was accepted and reported as queued while the first claim's destination is what actually gets paid. Both refusals name the outpoint and state (and the round id, once `ForfeitingState` has one) because they land in front of a user who asked to leave or refresh the coin (wavelength#577). Nothing legitimate re-issues the event: the manager dedups within a request, largest-first selection is `Live`-scoped, and the send-onchain intent replayer's restart-time re-reserve runs after `releaseOrphanedForfeits` has returned orphaned pending forfeits to `Live`.
- When `handleForceUnroll` targets an outpoint with no live actor, `spawnForceUnrollActor` re-materializes an actor from the persisted descriptor so the manager still owns the exit rather than letting the caller admit the unroll behind its back. This is the common shape for the vHTLC recovery target (materialized directly in the store, never admitted through the manager) and any exiting VTXO a restart left out of the live-recovery set. It guards both ends: a missing descriptor returns `ForceUnrollResponse{Accepted: false, Reason: "no such vtxo"}`, and an already-terminal descriptor (`statusToState(...).IsTerminal()`) returns `Reason: "already terminal"` — neither spawns an actor that would immediately reap itself.
- Admission types (`SelectAndReserveSpendRequest`, `SelectAndReserveForfeitRequest`, `ReserveForfeitRequest`, etc.) are defined in `lib/actormsg` and re-exported as type aliases to avoid wallet → vtxo → round → wallet import cycles.
- `selectAndReserveVTXOs` is a shared helper parameterized by `reserveParams` that serves both the OOR spend and cooperative forfeit coin selection paths, avoiding code duplication.
- `IncomingVTXOHandler` only handles `VTXO_EVENT_TYPE_CREATED` events. Other event kinds, missing/short outpoints, empty pkScripts, oversized values (`> int64` or `> MaxSatoshi`), and tapscript derivation failures all return success without persisting — they cannot crash the actor or block the indexer push stream. Real DB lookup/save errors are surfaced.
- Incoming VTXOs are saved with `Status: VTXOStatusLive` only after the ancestry fetcher supplies the commitment-tree proof and chain-authenticated batch expiry. The thin push alone cannot create a live row.
- A received output takes its commitment ID from validated ancestry. If several commitments back the output, the indexed primary ID must match one of them.
- `IncomingVTXOHandler` materializes round tree outputs only. It rejects an indexed target that carries OOR packages, because only the OOR receive path persists the packages that target needs to exit.
- Per-subsystem logging: `ManagerConfig.Log` provides an optional instance logger; falls back to `build.LoggerFromContext` (no global mutable loggers).

## Deep Docs

- [ARCHITECTURE.md](../ARCHITECTURE.md) — System-wide package map.

## Asset carrier safety

Asset-bearing VTXOs require an asset-aware transition. Plain Bitcoin spending,
non-asset forfeit signing, automatic refresh, and expired reclaim refuse them.
An explicit asset-preserving cooperative forfeit (`AllowAssetTransition: true`
with a P2TR penalty script) signs using the composed collaborative spend path
bound to the VTXO's `TaprootAssetRoot`. An unroll can materialize its presigned
path, but its final Bitcoin sweep is withheld, including a sweep restored from
a checkpoint.

For survivor replacements, `ForfeitRequestEvent.ReplacedRoundIDs` comes only
from the local round actor's authenticated lineage. A matching `Forfeiting`
owner may sign the new connector directly into another reserved state. An
unrelated predecessor, stale request or stale release must not transfer/free
that reservation. A failed successor can release an untransferred predecessor
reservation through the same locally authorized lineage.

## Bounded warm maintenance

The host maintenance window first pumps native durable round work, then
samples current-tip expiry for at most 64 persisted VTXO IDs. It drives existing
owners outside the manager turn and retains a finite keyset cursor across
windows. A failed or foreground-only first pump still permits the bounded scan
while the host context is live. It shares
the receipt controller's mode lease, cancellation fence and final-access join.
It performs no startup repair and produces no payment proof. See
[background windows](../docs/mobile-receipt-window.md).
