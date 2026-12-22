# round

## Purpose

Client-side Ark round participation FSM implementing boarding (on-chain to
off-chain), refresh (VTXO rollover), and leave (off-chain to on-chain exit)
protocols with MuSig2 signing ceremonies.

Scheduled waits publish a value snapshot in
`PendingRoundAssembly.BatchWait` for status readers. Do not read the mutable
`ClientEnvironment.scheduled` from RPC goroutines. The wait is logged once
when selected and is still an in-memory attempt.

## Key Types

For field-level detail, use `go doc github.com/lightninglabs/wavelength/round.<Symbol>`.
This section lists types with the one-line gist plus any non-obvious wiring;
state transitions and validation rules live under [Invariants](#invariants).

### FSM (`states.go`, `events.go`, `outbox_messages.go`)

- `ClientState` — sealed interface for the 15 FSM states: `Idle`,
  `PendingRoundAssembly`, `IntentSentState`, `QuoteReceivedState`,
  `RoundJoinedState`, `CommitmentTxReceivedState`,
  `CommitmentTxValidatedState`, `NoncesSentState`, `NoncesAggregatedState`,
  `PartialSigsSentState`, `ForfeitSignaturesCollectingState`,
  `InputSigSentState`, `ConfirmedState`, `ClientFailedState`,
  `RecoveryInitiatedState`.
- `ScheduledBatchWait` — value snapshot (`Opens`, `Cutoff`, `PlannedJoin`, all
  on the operator clock) stored in `PendingRoundAssembly.BatchWait`. A zero
  `Cutoff` means no scheduled wait has been selected.
- `ClientEvent` — sealed inbound event interface. Notable members:
  `JoinRoundQuoteReceived` (carries reseal `SealPass`), `QuoteAccepted`,
  `QuoteRejected`, `ForfeitCollectionTimedOut`, `ForfeitSignatureResponse`,
  `ConnectorLeafInfo`, `IntentPackage` (atomic delivery of all intent
  types).
- `ClientOutMsg` — sealed outbox interface. Members:
  `JoinRoundAcceptOutbox`, `JoinRoundRejectOutbox`,
  `SubmitForfeitSigRequest`, `StartTimeoutReq`, `CancelTimeoutReq`,
  `RoundCheckpointedNotification`, `RoundCompletedNotification`,
  `RoundFailedNotification`, `ForfeitRequestToVTXO`,
  `ForfeitConfirmedToVTXO`, `ReleaseForfeitReservation`,
  `DropCustomForfeitReservation`. Round-owned releases carry the failed
  round's ID to the VTXO state machine. Pre-signing rollback splits strictly
  on `ForfeitRequest.IsCustom` (persisted via durable TLV record 13, with a
  legacy fallback for pre-TLV-13 plain-BTC custom checkpoints), so
  wallet-owned asset forfeits carrying a composed `AuthSpend` always roll
  back via `ReleaseForfeitReservation` and never `DropCustomForfeitReservation`.
  `PendingRoundAssembly` keeps asset `VTXORequest`s out of uncomposed
  `pkScript` deduplication so same-owner asset and Bitcoin replacements
  deduplicate only by `RefreshSourceOutpoint`.

### Quote & Intent (`interfaces.go`, `events.go`)

- `ClientQuote` — client-side view of `roundpb.JoinRoundQuote`. Threaded
  through `QuoteReceivedState` → `RoundJoinedState` →
  `CommitmentTxReceivedState`. Carries positional `VTXOQuotes` /
  `LeaveQuotes` (server-decided amounts, echoed pkScripts and recipient
  keys), `SealPass`, `OperatorFeeSat`, `QuoteExpiresAt`, `RejectReason`.
- `VTXOQuoteEntry` / `LeaveQuoteEntry` — positional quote entries
  cross-checked by `evaluateQuote` against the intent's positional
  `VTXORequest` / `LeaveRequests`.
- `Intents` — pools of boarding/VTXO/forfeit/leave requests. Field
  `QuotedLeaveAmounts []int64` holds server-authoritative leave amounts
  captured at `QuoteAccepted`; `LeaveAmount(idx)` returns it, falling
  back to the intent target when no quote was accepted.
- `VTXOIntent`, `RoundVTXORequest`, `BoardingIntent`, `ClientVTXO` —
  pre-registration request / signing wrapper / boarding wrapper / full
  owned-VTXO descriptor (the latter carries `Origin`, `CommitmentTxID`,
  `BatchExpiry`, `CreatedHeight`, and `Ancestry []types.Ancestry`).

### Persistence & Wallet Interfaces (`interfaces.go`)

- `ClientEnvironment` — FSM environment (storage access).
- `ClientWallet` — embeds `input.Signer` for MuSig2; adds
  `DeriveNextKey` for VTXO signing keys.
- `OwnedScriptChecker` — `IsOwnedScript(ctx, pkScript) → fn.Result[bool]`.
  Used by the `InputSigSent → Confirmed` transition to decide which
  VTXOs `buildOwnedClientVTXOs` persists. Backed by the OOR artifact
  store in production; `nil` in tests treats every VTXO as owned.
- `OwnedScriptRegistrar` — `RegisterOwnedScript(ctx, pkScript, ownerKey)`.
  Called at intent-build time for change/refresh outputs and inside
  `handleRegisterIntent` for entries with a non-zero `KeyLocator`.
- `VTXOStore`, `RoundStore` — VTXO and round FSM persistence.
  `RoundStore.FailRound(ctx, roundID)` is the terminal-failure
  counterpart to `FinalizeRound`: it retires a checkpointed round's row
  and returns the boarding intents it adopted to the live pool
  (wavelength#1051).

### Actor Layer (`actor.go`, `actor_messages.go`, `vtxo_messages.go`)

- `ClientMsg` / `ClientResp` — marker interfaces for `RoundClientActor`
  inbox/outbox (embed `actormsg.RoundReceivable` /
  `actormsg.RoundActorResp`).
- `WalletBoardingConfirmed` — wraps `wallet.BoardingIntent` so boarding
  confirmations implement `ClientMsg`.
- `ServerMessageNotification` / `ServerMessageResponse` — server-event
  delivery and ack.
- `GetClientStateRequest/Response`, `CancelRoundRequest/Response`,
  `RegisterVTXORequestsRequest/Response`, `RegisterIntentRequest` —
  introspection and command messages.
- `RefreshVTXORequest` — per-VTXO refresh. Under the seal-time fee
  handshake (#270) `OperatorFee` is **advisory only**: the FSM does NOT
  subtract it from `Amount`. For Taproot Asset VTXOs, `RefreshVTXORequest`
  additionally carries canonical `AssetRef`, positive `AssetAmount`, and the
  composed BIP-322 `AuthSpend` (persisted via optional TLV tags 21/23/25 plus
  flags bit 2 `durableRefreshFlagAsset` in `durable_refresh.go` so older
  daemons fail closed on downgrade); `buildVTXORequestFromRefresh`
  stamps `FixedAmount=true` plus asset fields and `handleRefreshVTXOCohortRequest`
  populates `ForfeitRequest.{AuthSpend,AssetRef,AssetAmount}` with `IsCustom=false`.
  Asset-only refresh isolation is derived directly from persisted
  `PendingRoundAssembly` contents (`assemblyAssetRefreshRef`) so durable
  checkpoints preserve it without extra round metadata. At most one open
  `PendingRoundAssembly` is maintained per wallet: waiting automatic
  cohorts are preempted through the turn's outbox (excluding outpoints
  claimed by the incoming intent) when a user intent arrives or if an
  automatic timer fires while another join is active, unboarded deposit-only
  assemblies are replaceable so dust deposits cannot block asset refreshes,
  same-asset manual asset-only refreshes coalesce, conflicting manual
  assemblies fail closed with `ErrRoundAssemblyConflict` (or
  `ErrAssetDepositInFlight` for an open asset deposit; refused board triggers
  drop cleanly and release their outpoints so the durable actor never loops),
  and `findPendingRoundForEvent` routes join triggers to
  `PendingRoundAssembly` and round-ID-less operator rejections to
  `IntentSentState`.
  The actor's `designateChangeMarker` stamps
  exactly one `IsChange=true` across the assembled intent; when a composed
  intent consists strictly of fixed-amount asset refresh outputs with no
  boarding, leave, or plain Bitcoin output, `designateAssetRefreshChangeMarker`
  promotes the largest asset replacement to `IsChange=true, FixedAmount=false`
  and `evaluateQuote` rejects any non-zero realised fee or carrier-amount
  change so a free-window asset-only refresh can never pay fees out of a
  carrier output.
- `ConfirmationEvent`, `TimeoutMsg` — chain confirmation / timeout
  delivery to the actor.
- `boardingIntentsReply` — the wallet's answer to a board trigger's
  confirmed-boarding-intents query, sent by the actor to itself through
  `actor.AskThen`. Internal to the package.
- VTXO-actor messages (`vtxo_messages.go`): `ForfeitRequestEvent`,
  `ForfeitConfirmedEvent`, `BlockEpochEvent`, `SpendReserveEvent`,
  `SpendReleasedEvent`, `SpendCompletedEvent`, `ForfeitReleasedEvent`,
  `ForfeitSignedEvent`, `VTXOFailedEvent`, `ResumeVTXOEvent`,
  `PendingForfeitEvent`, `VTXOTerminatedMsg`.
  `ForfeitReleasedEvent.RoundID` identifies the round releasing the VTXO;
  `SpendReserveEvent.AllowAssetTransition` opts into reserving an asset VTXO
  for an asset-aware OOR spend while keeping plain Bitcoin spends fail-closed.
  `PendingForfeitEvent.AllowAssetTransition` and
  `ForfeitRequestEvent.AllowAssetTransition` opt an asset VTXO into an
  asset-preserving cooperative forfeit while keeping plain Bitcoin forfeits
  fail-closed. The round FSM derives `ForfeitRequestToVTXO.AllowAssetTransition`
  strictly from local `ForfeitRequest` asset metadata (`AssetRef` /
  `AssetAmount`), enforces per-asset conservation against verified output VTXOs
  before emitting any forfeit request, requires a P2TR `ForfeitPenaltyPkScript`
  override for asset inputs, and rejects any `ForfeitPenaltyPkScript` override
  on plain Bitcoin inputs.

### Misc

- `TimeoutPhase` (`fsm_timeouts.go`) — `TimeoutPhaseForfeitCollection`
  (forfeit-signature collection window), `TimeoutPhaseRegistration`
  (IntentSentState admission window; on expiry the FSM fails the round
  recoverably and emits `ReleaseForfeitReservation` so forfeit-reserved
  inputs are not stranded — wavelength#653),
  `TimeoutPhaseRefreshRegistration` (quiet period that coalesces
  expiry-driven refreshes before registering their assembling round), and
  `TimeoutPhaseStatusReconcile` (InputSigSentState liveness clock; on expiry
  the FSM probes the operator with `QueryRoundStatus` and re-arms with
  exponential backoff capped at `statusReconcileMaxBackoffShift` — see the
  reconcile invariant below). Timeout outbox messages
  (`StartTimeoutReq`/`CancelTimeoutReq`) key on `RoundKeyStr` so temp-keyed
  rounds (pre-admission) can be timed.
- `MaxQuoteEntriesPerClient = 1024` (`from_proto.go`) — bounds quote
  entry decoding to reject malformed envelopes before allocating slices.
- `FromProto` methods on `JoinRoundQuoteReceived`, `RoundJoined`,
  `CommitmentTxBuilt`, `AwaitingBoardingSigs`, `NoncesAggregated`,
  `OperatorSigned`, `BoardingFailed`, `JoinRoundRequest` — all
  satisfy the private `inboundServerMessage` interface
  (compile-time-asserted).
- `RoundClientConfig.LedgerSink` — optional `fn.Option[ledger.Sink]`
  plumbed onto the round actor; `emitVTXOsReceived` and `emitRoundFee`
  stage messages per round when `fn.Some`, and `onRoundComplete` hands
  them to the sink inside `RoundStore.FinalizeRound`'s transaction so
  the round row and its accounting commit together (a refused enqueue
  fails finalization and the next start re-drives confirmation).
- `RoundClientConfig.AssetVTXOVerifier` — verifies each asset VTXO's sealed
  package and proof path before the client signs its tree path. When nil,
  rounds with asset requests fail before signing.
- `RoundClientConfig.RegistrationTimeout` — max wall-clock duration to wait in
  `IntentSentState` for the server's `RoundJoined` admission watermark. Scheduled
  attempts count the grace from the selected cutoff so a quote-time wake can
  still deliver admission; event-driven attempts count from send. Zero
  selects `defaultRegistrationTimeout` (60 s); negative disables the timeout
  (round waits indefinitely). Bounds how long forfeit-reserved inputs sit
  stranded when the server never responds (wavelength#653).
- `RoundClientConfig.StatusReconcileTimeout` — how long `InputSigSentState`
  waits with no confirmation, no resolved failure, and no status answer
  before probing the operator with `QueryRoundStatus` (wavelength#844); it
  doubles as the retry interval between probes. Zero selects
  `defaultStatusReconcileTimeout` (90 s); negative disables the reconcile
  entirely, leaving only the wavelength#823 startup sweep.
- `computeClientOperatorFee(intents, ownedVTXOs) int64` —
  Σ(boarding inputs) + Σ(forfeited VTXOs) − Σ(owned output VTXOs) −
  Σ(cooperative leave outputs), clamped to zero. Asset deposit inputs and
  transfer-in VTXOs are left out of both sides. Carried on
  `VTXOCreatedNotification.OperatorFeeSat`.

### Checkpoint format (`durable_state*.go`, `durable_*.go`)

- `encodeClientState` / `decodeClientState` encode the complete current protocol-state union in a versioned local format. They perform no database writes and are not yet selected by the production actor.
- Restoration reports session-dependent signing states. The future durable owner must also retain in-flight signing intent; a false session flag cannot prove that an interrupted transition did no signing work.
- The format preserves local wallet/asset metadata, composed boarding
  authorization spends, selected schedule times, map allocation and
  already-created signing artifacts. Writers use version 2; readers accept
  versions 1 and 2. Missing asset authorization is rejected. Signer-private
  sessions are never encoded.

## Relationships

- **Depends on**: `baselib/protofsm` (FSM engine), `baselib/actor` (actor
  primitives: `ActorRef`, `ActorSystem`, `BaseMessage`), `lib/actormsg`
  (mailbox marker interfaces), `lib/tree`, `lib/types`, `lib/arkscript`,
  `lib/bip322` (join-round BIP-322 auth signing plus `DefaultMaxProofInputs`,
  the cohort admission budget), `rpc/roundpb` (wire proto
  types via `FromProto`), `wallet`, `ledger` (`Sink` + `VTXOReceivedMsg` /
  `Source*` constants), `timeout`, `google/uuid`.
- **Depended on by**: `vtxo`, `db`, `waved`.
- **Sends → `serverconn`**: `JoinRoundRequest`,
  `JoinRoundAcceptOutbox`, `JoinRoundRejectOutbox`,
  `SubmitNoncesRequest`, `SubmitPartialSigRequest`,
  `SubmitForfeitSigRequest`, `SubmitVTXOForfeitSigsToServer`.
- **Sends → `vtxo`**: forfeit/spend/block-epoch events listed above;
  manager-level `VTXOCreatedNotification`, `VTXOTerminatedMsg`.
- **Sends → `wallet`**: `RegisterConfirmationRequest`.
- **Sends → `OwnedScriptRegistrar`** (waved adapter over the OOR
  artifact store): `RegisterOwnedScript(pkScript, ownerKey)`.
- **Sends → `ledger`** (when `LedgerSink` is `fn.Some`), origin-routed
  per owned `ClientVTXO`: `VTXOReceivedMsg{Source=SourceRoundBoarding}`;
  paired `VTXOSentMsg{Outpoint}` +
  `VTXOReceivedMsg{Source=SourceRoundRefresh}`;
  `VTXOReceivedMsg{Source=SourceRoundTransfer}`. One
  `FeePaidMsg{FeeType=FeeTypeRefresh}` per round when
  `OperatorFeeSat > 0` and any refresh-origin VTXO was emitted.
- **Receives ← `serverconn`** (via `ServerMessageNotification`):
  `CommitmentTxBuilt`, `NoncesAggregated`, `OperatorSigned`,
  `RoundJoined`, `BoardingFailed`, `JoinRoundQuoteReceived`.
- **Receives ← `vtxo`**: `ForfeitSignatureResponse` (via manager).
- **Receives ← `wallet`** (via `lib/actormsg`): `RegisterIntentMsg`
  (pre-admitted intent packages), `TriggerBoardMsg`. Boarding UTXO
  confirmations arrive wrapped in `WalletBoardingConfirmed`.
- **Receives ← `timeout`**: `TimeoutMsg`.
- **Receives ← `chainsource`**: `ConfirmationEvent`.

## Invariants

- **A refused input stops only its collecting attempt.** An exiting VTXO
  explicitly refuses `ForfeitRequestEvent`. Its actor sends
  `ForfeitSignatureRejected` through the retained manager relay with the
  request's round ID and input outpoint. The round fails only while collecting
  that expected input and before its signature has arrived. Foreign, duplicate
  and checkpointed-state notices cannot release another owner's inputs.
  See [round input ownership](../docs/round-input-ownership.md).

- **Automatic refresh requires a zero realised fee.** Any auto-origin intent
  makes the entire client round subject to this rule, including mixed rounds
  and every seal pass. Rejections release reservations; manually requested
  paid operations retain the global fee cap. Legacy automatic fee-budget
  fields remain accepted for compatibility but cannot authorize a charge.
- **An automatic refresh cohort is admitted whole, within the verifier's
  proof-input budget.** Each cohort the VTXO manager produces is individually
  bounded, but the round actor could previously merge enough cohorts into one
  assembly to exceed `bip322.DefaultMaxProofInputs` (128) — and retrying that
  same assembly can never pass join authorization.
  `handleRefreshVTXOCohortRequest` therefore routes through
  `findRefreshRound`, which admits the cohort only if the candidate
  `PendingRoundAssembly`'s existing boarding plus forfeit inputs leave room for
  the whole cohort. It returns `errRefreshRoundBusy` when the budget would
  overflow, when the cohort alone exceeds the limit, or when any round is past
  assembly but not yet committed (`IntentSentState`, `QuoteReceivedState`,
  `RoundJoinedState`) — concurrent chunks from one client can replace its
  earlier registration, so the cohort waits until the join is sealed rather
  than emitting a second one. Once a commitment arrives, later maintenance
  proceeds independently of confirmation. A deferred cohort is released through
  `releaseRejectedRefreshCohort` → the non-blocking `deliverForfeitRelease`
  path, so no claim is removed from storage and the VTXO actor's ordinary
  block-based retry and durable startup reconciliation re-drive it. This adds
  no queue, retry identity, or protocol migration.

- **Failed-round reservation release never waits for manager mailbox space.** The manager
  can be blocked relaying into the round mailbox. Reservation release
  uses `TryTell`; if delivery fails transiently, the timeout
  actor retains the exact request and retries with its existing capped backoff.
  Each cleanup has a distinct timer ID, so round-timeout cancellation cannot
  erase it. Cleanup outlives the failed request context. The manager's existing
  round fence and startup orphan-forfeit sweep remain the ownership boundaries.

- **Forfeit releases preserve reservation ownership.** Every round rollback
  stamps its round ID on `ReleaseForfeitReservation`. A `Forfeiting` VTXO
  accepts the release only when that ID matches the round stored with its
  forfeit signature.

- **Scheduled registration** (`scheduled_registration.go`) refreshes terms
  through `OperatorTermsSource` (five-second deadline), selects the next
  published slot on the operator's clock (local time plus the estimated
  offset), and pins a `scheduledAttempt`. The join is sent at a wake time drawn
  uniformly in `[opens+lo, opens+hi]` from `batchschedule.WakeBounds`, never at
  the opening itself, which absorbs clock error and spreads a slot's joins.
  With less than `lo` left before the cutoff, both the wait and the pre-send
  check fail the attempt locally; a pinned slot never slides to a later one.
  The registration timeout expires at this cutoff plus the configured grace,
  using the operator clock offset. Durable replay retains that original
  absolute deadline rather than extending it on each wake or restart.


- **A leave's own-wallet flag is local-only.** `types.LeaveRequest.DestinationOwnWallet` rides from the wallet through `roundLedgerOutflows` into `RoundLedgerOutflow.ProceedsOwnWallet` and on to `ledger.VTXOSentMsg`. It is never serialized onto the join-round wire; the operator has no business knowing whose wallet a leave pays. A nil leave request keeps the conservative false.
- **A flagged leave must be nameable on-chain.** `roundLedgerOutflows` resolves `ProceedsVout` by matching the leave's script and its quoted, fee-adjusted amount (`Intents.LeaveAmount`, the value the commitment transaction actually carries) against the commitment transaction, and drops the flag entirely when there is no commitment tx, no match, or more than one. `emitVTXOsReceived` stages a `leave_proceeds` `UTXOCreatedMsg` at that outpoint so a later boarding deposit funded by those coins can reverse their credit. A proceeds credit with no outpoint could never be reversed, so failing closed is the safe direction.
- **Every VTXO tree edge is script-bound before signing.** Commitment
  validation (`Tree.ValidateScripts`) recomputes the batch output and each
  retained parent output from the spending node's cosigners and the
  applicable Bitcoin or asset signing tweak before creating MuSig2 sessions.
  An asset tweak is always derived as `TapBranch(sweepRoot, inputAssetRoot)`,
  never taken from the operator, so no output can hide a script path beside
  the sweep leaf. A tree with valid outpoint links, values, root, and leaf
  still fails if any output cannot be spent by its declared spender.
- **A Bitcoin VTXO request refuses an asset tree.** An asset tweak hashes
  an operator-sent asset root, and only the asset VTXO proof binds that root
  to a real Taproot Asset commitment. A Bitcoin request runs no asset proof,
  so `validateRequestedVTXO` refuses any tree with an `AssetContext` for it.
  Otherwise an operator could hide an OP_TRUE leaf inside an asset root on a
  Bitcoin client's path, and the client would sign the tree. The check runs
  in `CommitmentTxReceivedState`, before any nonce or signature; a mixed round
  still matches each request to a tree of its own kind.
  `setClientVTXOAssetState` repeats it at confirmation as a second guard.
- **Accepted attempts have a durable deadline.** Admission persists an absolute
  expiry in `round_admission_deadlines` before cancelling registration's timer.
  `AdmissionTimeout` defaults to 30 minutes. Quote expiry only bounds the
  acceptance decision; it never shortens the later signing budget.
  `processPreCheckpointEvent` enforces it across all nine accepted states,
  including internal signing events, and an independent one-second wakeup
  checks for expiry without operator traffic. The process-local monotonic
  cutoff prevents a backward clock correction extending a live attempt;
  absolute checks detect forward corrections. Expiry uses the existing failure
  and reservation rollback path. `InputSigSentState` is outside this boundary.
- **Restart aborts pre-checkpoint signing; it does not resume lost nonces.**
  Startup closes admission records before wallet replay. The VTXO manager's
  existing checkpoint-aware sweep owns safe release. A new authorized attempt
  gets a new round ID; an old admission cannot reopen or renew its deadline.
  Signature checkpoints close admission in the same transaction and retain the
  existing restart/reconciliation behavior. Admission rows must never satisfy
  `HasForfeitRoundCheckpoint`.

- Tree signatures are validated **before** boarding input signatures
  are released (security checkpoint at `InputSigSent`).
- Forfeit signatures are collected **after** VTXO tree signing
  completes — clients only forfeit old VTXOs after verifying the new
  VTXOs are properly signed.
- Aggregated signatures validated on `VTXOTreePaths` are propagated to
  extracted `ClientTrees` via `SubmitTreeSigs` + `VerifySigned`, so
  persisted client trees carry valid signatures for unilateral exit.
- Round state is checkpointed atomically after tree validation — a
  crash before checkpoint means the client has no record of sent
  signatures.
- **The status-reconcile clock is armed for the whole of
  `InputSigSentState`** (wavelength#844, wavelength#1051). Every door into
  that state arms it whenever `env.StatusReconcileTimeout > 0`, and every
  exit disarms it. There are three doors: `forfeitCollectionOutbox`
  (forfeit-bearing rounds), the `PartialSigsSentState` →
  `InputSigSentState` transition (boarding-only rounds, which never enter
  forfeit collection), and the `ListActiveRounds` resume loop in
  `RoundClientActor.Start` on restart. Arming is
  **not** gated on `len(Intents.Forfeits) > 0`: for a forfeit-bearing round
  the probe gates the reservation release on an authoritative dead answer,
  but for *any* round it is the sole liveness clock in the checkpointed
  state — an operator that rolls the round back before broadcast produces
  no confirmation and no failure, so an unarmed boarding-only round strands
  its deposit until the CSV expires.
- **Only an authoritative dead answer retires a round.** The dead-answer
  exit from `InputSigSentState` is the one that emits
  `RoundFailedNotification`, which is what drives the actor's
  `retireFailedRound` and so the durable `FailRound` write. The other
  exits stay silent deliberately: the delivered-failure shortcut is also
  where `handleCancelRound` injects a synthetic `BoardingFailed`, and a
  local cancel proves nothing about the operator, while the confirmation
  exits have a commitment on chain and so a spent deposit. Only the
  operator's dead verdict rules the commitment out, which is the same
  trust boundary the wavelength#844 forfeit release already accepts.
- **Reconcile outbox ordering.** `processOutbox` abandons the rest of the
  outbox on the first failing `Tell`, and the FSM has already checkpointed
  by dispatch time, so the arm (`StartTimeoutReq`) must **lead** the
  fallible sends (`SubmitVTXOForfeitSigsToServer`,
  `SubmitForfeitSigRequest`, `RegisterConfirmationRequest`) — a mid-flight
  send error would otherwise commit the state with no clock. The disarm
  (`CancelTimeoutReq`, via `appendReconcileDisarm` in `fsm_timeouts.go`)
  must **trail** every
  delivery on the exit paths — confirmation notifications, the forfeit
  release, and the terminal job drop — since cleanup must never gate
  delivery. A cancel that never lands only leaks a one-shot timer, which
  fires into a terminal state and self-loops.
- Primary FSM handles interactive phases (through `InputSigSent`); a
  dedicated FSM per round handles confirmation monitoring.
- **Arm timeouts before fallible outbox effects.** `processOutbox` stops at the
  first external effect that errors, so anything ordered after a fallible
  effect may never run. `forfeitCollectionOutbox` therefore emits the
  status-reconciliation `StartTimeoutReq` *before* both
  `SubmitVTXOForfeitSigsToServer` and `RegisterConfirmationRequest`: a
  transient submit failure would otherwise skip the timeout after the forfeit
  signatures had already left the client, stranding the reserved inputs with no
  reconciliation path. The stale forfeit-collection `CancelTimeoutReq` still
  goes first — the two timers use distinct phase keys, so cancelling one does
  not disturb the other. The remaining sequence (VTXO forfeit signatures →
  optional boarding signatures → chain registration) is built by straight
  appends rather than an insertion index, because the index's meaning shifted
  depending on whether the optional timeout message was present.
- **Exactly one commitment confirmation watch per round.** The FSM outbox owns
  steady-state registration: it emits `RegisterConfirmationRequest` after the
  durable `InputSigSent` checkpoint commits, using the validated batch-output
  script and the operator's `MinConfirmations`. Checkpoint handling in
  `processOutbox` only installs the `commitmentTxIndex` routing entry — it must
  not register again. Registering in both places created two notifier
  subscriptions for the same transaction under different caller IDs; both
  delivered the confirmation, the first completed the round, and the second
  then reported the transaction as no longer indexed. Restart recovery still
  re-registers active rounds from durable state in `Start`, so crash recovery
  is unaffected.
- **The finalize callback is pure with respect to the staged ledger set,
  and teardown trails a successful finalize.** `db.ExecTxCtx` re-runs the
  whole callback body when the commit trips a serialization or busy error,
  so `flushStagedLedger` only Tells — it never deletes `stagedLedger[roundID]`.
  `onRoundComplete` drops the staged set, stops the FSM, and removes the
  round from `rounds` / `commitmentTxIndex` only after `FinalizeRound`
  returns nil. Finalization is fallible, and the FSM cannot retry it: by
  then it sits in `ConfirmedState`, where a redelivered confirmation is a
  self-loop that emits no second `RoundCompletedNotification`. So the
  actor owns the retry: a failed finalize records a `pendingFinalize`
  entry and arms a `finalize-retry` timeout (`maxFinalizeRetries`
  doubling attempts from `finalizeRetryBaseDelay`) that re-drives
  `onRoundComplete` directly. Past the bound the entry is dropped and the
  next start rebuilds the round from its `input_sig_sent` row and
  re-drives the confirmation. Either way the round must stay routable and
  its staged accounting reclaimable until a finalize succeeds.
- The round actor does **not** mark VTXOs as `PendingForfeit` — the
  wallet/manager admits VTXOs before sending `RegisterIntentMsg`.
- A round that settles in the terminal `ClientFailedState` (admission
  timeout, server rejection, quote rejection, forfeit-collection timeout,
  etc.) is reaped from the actor's `rounds` map by `reapFailedRounds`,
  swept at the start of the next assembly (`createNewRound`) rather than on
  entry. Deferring the reap keeps the failure observable: `GetClientState`
  (and the `ListRounds` RPC it backs) must be able to report a round as
  FAILED until the client moves on to a fresh round — reaping on entry made
  the terminal state vanish within the same actor turn, so a poller could
  never see it (wavelength#602). Sweeping at the next assembly still
  bounds accumulation to the failures since the last new round, mirroring
  `onRoundComplete` (success) and `handleCancelRound` (explicit cancel).
  Nothing reuses a failed round — `findAssemblingRound` only returns
  `Idle`/`PendingRoundAssembly` rounds, and the FSM's recovery transitions
  have no production producer — so deferred reaping is safe.
- `ClientWallet` provides MuSig2 signing and key derivation; boarding
  address creation is handled by the wallet actor (not the round FSM).
- Persisted VTXO ownership uses `OwnerKey` (not `SigningKey`). For
  directed sends, the sender's signing key participates in MuSig2 tree
  construction but the recipient's owner key determines ownership.
- Local-balance persistence on confirmation is driven by
  `OwnedScriptChecker.IsOwnedScript(pkScript)` — `buildOwnedClientVTXOs`
  skips any VTXO whose pkScript the checker does not recognize. The
  client still co-signs its tree path, so foreign recipients in a
  directed send still get a valid unroll proof. `nil` checker (tests)
  treats every VTXO as owned.
- VTXO pkScripts are registered with `OwnedScriptRegistrar` at
  intent-build time for change/refresh outputs, and inside
  `handleRegisterIntent` for any `RegisterIntentMsg` entry with a
  non-zero `KeyLocator`. Remote recipient keys in directed sends carry
  a zero `KeyLocator` and are intentionally left unregistered.
- Each client sub-tree in the commitment tree must contain exactly one
  non-anchor leaf; `buildOwnedClientVTXOs` fails the transition
  otherwise.
- **VTXO-tree value conservation is checked at commitment admission.**
  `validateVTXOTreeBinding` first byte-binds the server tree's `BatchOutput`
  to the real commitment output, then verifies that the root spends its
  declared `BatchOutpoint` and every reachable node spends the expected parent
  output while preserving its exact value. The zero-fee rule is required for
  v3 ephemeral-anchor relay. The later quote-authoritative leaf check closes
  the value chain from the committed root to the client's accepted amount
  before nonces, signatures, or persistence.
- **Round sweep policy is authenticated before signing.** After the commitment
  output/tree binding check, `validateRoundSweepPolicy` reconstructs the sweep
  leaf from the advertised key and delay and requires its tap hash to match
  every VTXO tree's sweep root. Confirmation persists the absolute expiry as
  `height + delay` with overflow rejection.
- **Seal-time fee handshake (#270)**: the server is the amount
  authority. When `QuoteReceivedState.Quote` is non-nil, it threads
  through `RoundJoinedState` → `CommitmentTxReceivedState`, which
  validates each VTXO leaf and leave output against the quote's
  positional amount (not the intent target). `env.MaxOperatorFee` is
  applied at `QuoteReceivedState` and re-evaluated on every seal pass.
  Quote-less harness paths fall back to intent targets so pre-#270 FSM
  tests keep working.
- **RoundID identity** is asserted at every server-pushed event that
  carries one. `IntentSentState` records the admitted `RoundID` from
  the `RoundJoined` ack onto `AdmittedRoundID` and cross-checks
  `JoinRoundQuoteReceived.RoundID`; `RoundJoinedState` cross-checks
  both `CommitmentTxBuilt.RoundID` and any reseal-after-accept
  `JoinRoundQuoteReceived.RoundID`. The actor routing map is keyed by
  the same RoundID, so these checks agree by construction under normal
  operation — they are defense-in-depth against future routing
  regressions.
- A `JoinRoundQuoteReceived` with a strictly higher `SealPass` replaces
  the current quote and re-evaluates (in `QuoteReceivedState`) or walks
  the FSM back from `RoundJoinedState` to `QuoteReceivedState`. Lower
  or equal `SealPass` is self-loop / stale.
- `ConnectorLeafInfo.VTXOAmount` is populated from local VTXO state
  (not from the server's proto), so the forfeit penalty output equals
  the canonical local value rather than a server-supplied one.
- **Connector ancestry is proven before any forfeit is signed**
  (`validateConnectorAncestry`, wavelength#681). In
  `CommitmentTxReceivedState`, after VTXO-tree validation, each assigned
  connector leaf is checked by deterministically reconstructing its
  connector tree via `tree.BuildConnectorTree` from the commitment-tx
  output at `ConnectorLeafInfo.RootOutputIndex`, the operator key, and
  the server-supplied `NumLeaves`/`Radix`, then asserting the assigned
  leaf is the one at `LeafIndex` (outpoint + output). Because the leaf is
  rebuilt on top of a real commitment output, the connector is only
  spendable once the commitment tx confirms, preserving round atomicity.
  No connector transactions cross the wire — only the four scalars.
- `MaxQuoteEntriesPerClient = 1024` is enforced in `FromProto` before
  allocating quote slices to prevent resource exhaustion.
- `SubmitForfeitSigRequest` (boarding input signatures) is distinct
  from `SubmitVTXOForfeitSigsToServer` (VTXO forfeit signatures) —
  separate mailbox methods, separate proto types.
- `ForfeitRequestToVTXO.ForfeitSpend` overrides the default
  collaborative leaf when the live output uses a custom script policy;
  without it the VTXO actor would build a forfeit against the wrong
  tapscript branch.
- **A board trigger never waits on the wallet inside a turn.** The wallet
  Asks the round actor (`RegisterIntentMsg` and others) from its own
  handlers, so a round turn parked on the wallet would close a circular
  wait. `handleTriggerBoard` validates the amounts, appends to
  `boardQueue`, and sends the wallet query with `actor.AskThen`;
  `handleBoardingIntentsReply` runs the registration in a later turn. At
  most one query is in flight, which keeps registrations serialized (two
  concurrent fetches could let two triggers naming one outpoint both see
  it as confirmed). No FSM or keyring state changes before the reply
  turn. The Ask timeout is `WalletAskTimeout`. AskThen always delivers
  one reply (the answer or an ask-timeout error) to a live actor, so
  queue entries are never expired. Start's registration Ask is still a
  blocking Ask, but Start runs on the boot goroutine, not the receive
  goroutine, and `RegisterWithSystem` starts the receive loop first, so
  the wallet's Asks are served concurrently and no circular wait forms.

## Deep Docs

- [round/README.md](README.md) — Full state machine walkthrough with
  diagrams.
- [ARCHITECTURE.md](../ARCHITECTURE.md) — System-wide package map.

## Asset leaf persistence

Locally owned asset leaves retain their verified reference, amount,
commitment root, and sealed package in `ClientVTXO`. Confirmation writes persist that identity before notifying the VTXO
manager, and both round recovery and manager notification preserve it. Missing or mismatched tree
metadata prevents a leaf from entering wallet inventory.

`JoinRoundRequest` proto conversion preserves the boarding asset disclosure
in both directions, cloning proof, digest, commitment, and witness bytes.

## Asset deposits

`RegisterAssetBoardingRequest` registers an asset deposit with a new round as
one intent package: the deposit's boarding intent, a fixed asset VTXO that
carries its units, and a BTC change VTXO that takes the rest of its value
after the round fee. The same turn sends `IntentRequested` to that round, so
a cancelled caller cannot leave the deposit queued without a join. The round
is marked `RoundFSM.AssetDeposit`, and `findAssemblingRound` and
`findRefreshRound` never add intents to it: a Bitcoin boarding input in the
same round would flow into the change VTXO and be booked as a transfer in.
`NewAssetBoardingIntent` builds the intent only when the boarding policy and
commitment leaf reproduce the deposit script, and sets
`BoardingIntent.AuthSpend` to the composed exit spend, which join-round
authorization uses in place of the plain exit leaf. Both VTXOs are booked as
transfers in, because the deposit's satoshis come from outside the
daemon's ledger. For the same reason the
deposit and those VTXOs stay out of `computeClientOperatorFee`, so the
deposit's share of the round fee is not booked, and `roundOperatorFeeType`
reports a boarding fee only for Bitcoin boarding inputs, whose fee comes out
of `wallet_balance`. A deposit that any tracked round already spends is
refused with `ErrBoardingInFlight`. While another round has a join in flight
(requested and not yet given a commitment), the deposit is refused with
`ErrRoundBusy`, because the operator keeps one registration per client. A
round whose state cannot be read fails the check with neither error. If the
package or the join fails, the round is dropped so a retry is not refused.

`ReserveAssetDepositClaimRequest` reserves a deposit for a claim. The actor
refuses it with `ErrBoardingInFlight` while a tracked round that has not yet
signed spends the deposit, and afterwards refuses to board the deposit with
`ErrDepositClaimed`. Both checks run in the actor's turn, so no new round
takes a claimed deposit. A round in `InputSigSentState` does not block the
reservation: its operator holds the input signature and may never broadcast
or answer, and the caller claims only once the deposit's exit leaf opens.
That claim and the round's commitment spend the same outpoint, so at most
one confirms; the caller retires the claim if the round confirms.
Reservations live in memory; the caller records the claim durably before
publishing it and refuses to board a recorded claim.

## Bounded survivor replacements

Joins advertise `supports_round_retry`. Durable owners never advertise it,
because their checkpoint cannot carry replacement lineage, and apply any offer
as a plain abort. An authenticated replacement failure
names a fresh round ID and the next bounded ordinal. `survivor_retry.go` retires
any old checkpoint, cleans sessions, preserves the original admission budget,
and starts with original intents awaiting a fresh quote. Forfeit reservations
transfer directly at the next connector-bound signature; predecessor IDs are
local authority, never client-supplied network claims. Pending cleanup has five
local reminders. Old server events and local forfeit replies are fenced while
cleanup is pending and after the handoff. Do not reuse transcript material or
renew the admission deadline when changing round IDs.

Replacement attempts start in IntentSentState with an admitted ID, so a fresh
quote must pass the normal fee policy before any commitment is processed.
Refused offers and exhausted local cleanup take the ordinary failure path.
Do not renew a missing admission budget after restart. Buffered quote effects
are retained across bounded local delivery retries, and old confirmation routes
are removed at handoff. Ordinary boarding also checks stateBoarding across all
tracked rounds so retiring a checkpoint cannot register its inputs twice.
The selected confirmation-only assembly may acquire its first outputs; an
assembly with selected outputs or inputs owned by another attempt stays fenced.

An offer for an unknown predecessor is buffered with a count bound until an
outpoint-matched RoundJoined identifies its owner. Never clear the predecessor
ID to route an abort to an arbitrary pending join.
