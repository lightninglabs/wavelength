# oor

## Purpose

Client-side out-of-round (OOR) VTXO transfer coordination: lets a client send
VTXOs to one or more recipients without waiting for a normal round, while
keeping transaction construction deterministic and resume semantics
crash-safe. Built on `baselib/protofsm`: I/O is modeled as outbox requests
that a durable actor executes and feeds back as events.

## Key Types

For field-level detail, use `go doc github.com/lightninglabs/wavelength/oor.<Symbol>`.

- `OORSessionActor` — one durable actor per OOR session (outgoing or
  incoming). Its `driveOutbox` switch handles every outbox event inline
  (signs Ark/checkpoint PSBTs, enqueues transport to `serverconn`,
  materializes incoming VTXOs, schedules retries) on the Read/Commit turn;
  there is no separate signing actor.
- `OORRegistryActor` — durable coordinator registered under the OOR service
  key. Routes messages to the owning session's child, lazily spawns
  children, dedups outgoing transfers by idempotency key, reaps terminated
  children, and respawns/resumes non-terminal sessions on boot.
- `Session` / `ReceiveSession` — outgoing/incoming FSM state containers;
  `OutgoingSnapshot` / `IncomingSnapshot` are their durable, versioned
  serializations.
- `OutboxHandler` / `LocalPersistenceOutboxHandler` — handles the local
  persistence outbox events (mark-inputs-spent, incoming metadata query,
  VTXO materialization, ack); everything else is handled inline by the
  session actor. Its optional `LedgerSink` books the receives it
  materializes for callers that are not the durable session actor —
  wallet recovery is the one such caller in production, and without it a
  recovered daemon holds VTXOs its ledger never saw arrive. Inside the
  actor the session behaviour stages its own `VTXOReceivedMsg`, so the
  sink fires only on the `notifyIncoming` path.
- `OORCarrierLease` — Validated reservation of one operator carrier-float VTXO
  (`ToTransferInput` converts it into an `OperatorFunded` `TransferInput`
  enforcing float/operator key separation).
- `PreparedSubmitPackage` — Pre-committed asset OOR graph handed into the FSM;
  `AttachTapLeafScripts` derives composed control blocks for asset checkpoints
  via `BuildComposedTaprootTapLeafScript` and validates every binding against
  the checkpoint `pkScript`.
- `ReceiveLimits` / `DefaultReceiveLimits` — defense-in-depth bounds on
  incoming receive (`MaxCheckpoints`, `MaxVTXOMatches`, `MaxMailboxItems`,
  `MaxMailboxScriptBytes`, `MaxConcurrentIncomingSessions`).
- `ErrIdempotencyKeyConflict` — caller-visible outgoing admission conflict
  when a deterministic session cannot retain the supplied key; `waved` maps it
  to `codes.AlreadyExists` after releasing freshly selected inputs.
- `FillOutgoingSummary(summary, record) error` — fills a `SessionSummary`'s
  consumed inputs and retry diagnostics from one outgoing registry snapshot.
  Exported so the SQL-backed status RPCs can reuse the registry actor's exact
  decoding rather than reimplementing it, and it returns the decode error
  instead of logging, so each caller chooses: the registry behavior
  (`fillOutgoingSummary`) logs a `Warn` and keeps the coarse metadata, and the
  status RPC does the same after it has already selected a bounded page. It
  is a no-op for an incoming record or an empty snapshot. Call it only on an
  already-bounded page — it decodes a snapshot per record.

## Relationships

- **Depends on**: `baselib/protofsm` (FSM), `baselib/actor` (durable actor
  framework), `serverconn` (submit/finalize/query transport), `vtxo`
  (materialization + status), `ledger` (`Sink`, accounting emission),
  `timeout` (`TimeoutActor` retry scheduling), `lib/arkscript` (checkpoint
  policy, collab tapleaf), `arkrpc` (indexer response types), `lnd/input`
  (signer interface for inline Ark/checkpoint signing).
- **Depended on by**: `waved` (spawns the registry, wires config, drives
  RPCs and event routing).
- **Messages to/from**: Sends `SendSubmitPackageRequest` /
  `SendFinalizePackageRequest` / `SendIncomingAckRequest` and durable query
  requests (`QueryIncomingTransferRequest`, `QueryIncomingMetadataRequest`)
  -> `serverconn`; `MaterializeIncomingVTXOsRequest` -> wallet/VTXO store;
  `VTXOSentMsg`/`VTXOReceivedMsg` -> `ledger` (when `LedgerSink` is set).
  Every incoming materialization is sourced `SourceOOR` with the session
  id stamped on the message; the ledger recognises the sender's own
  change coming back (a session it already booked an outgoing send for)
  from its own rows and cancels it on `transfers_out` instead of
  inflating gross receives, so the classification needs neither a caller
  idempotency key nor the session row's pre-flip direction.
  Receives `SubmitAcceptedEvent` / `FinalizeAcceptedEvent` /
  `ResolveIncomingTransferRequest` <- `serverconn` event router;
  `StartTransferRequest` / `DriveEventRequest` / `ListSessionsRequest` <-
  `waved` RPC layer.

## Invariants

- Indexed VTXOs pass `vtxo.IndexedAncestryFromRPC` before new acceptance.
  It verifies signed tree/transaction paths to the exact target outpoint,
  value, and script. OOR inventory includes `ancestry_packages` to connect
  round leaves to the target. Sweep expiry is then derived separately from
  locally confirmed batch outputs. A valid unrelated batch cannot authorize
  a received target. Existing persisted live rows are outside this check.

- Checkpoint collab output is 2-of-2
  (`arkscript.MultiSigCollabTapLeaf(clientKey, operatorKey)`), never
  single-sig; resumed custom-spend inputs are re-verified against the VTXO
  pkScript before signing.
- Outgoing and incoming OOR admission executes every Ark input witness in the
  exact package the client carries forward or persists.
- Point-of-no-return is server co-signing of the checkpoint transaction(s):
  after that, the client must resume with byte-identical co-signed PSBTs
  (deterministic construction), not re-derive them.
- Signing is inline and durable-by-construction: the session actor signs
  within its Read/Commit turn, so the signed transport outbox commits in the
  same transaction as the FSM advance.
- Transport sends (submit/finalize/ack) are delivered into `serverconn`'s
  durable mailbox inside the OOR commit transaction; the actual wire send
  happens later on serverconn's own egress turn and is retried there — OOR
  does not run a separate outbox publisher for transport.
- Incoming receive never performs a synchronous unary RPC inside the durable
  actor's DB transaction; both phase-1 hint resolution and phase-2
  authoritative metadata lookup go through durable `serverconn` query
  messages and return as fresh events. Multi-output transfers owned by the
  same wallet (such as multiple self-addressed outputs in one OOR
  session) serialize distinct per-script `IncomingHintKey{ScriptHash, EventID}`
  hints per session (because operators number `recipient_event_id` per
  `pk_script` starting at 1): concurrent distinct hints park in FIFO order on
  `parkedSelfHints` and redrive at terminal reap, `ReceiveCompleted.CompletedHints`
  (TLV `27`), `ActiveScriptHash` (TLV `29`), and `MaterializedPlainScripts`
  (TLV `31`) keep already-materialized plain Bitcoin scripts dormant without
  reopening while letting distinct unmaterialized hints run fresh passes
  (preserving prior `ReceiveCompleted` if a follow-up pass fails).
- Incoming batch expiry and Taproot Asset packages are authenticated by
  `AuthenticateIncomingMetadataRequest` before materialization opens its DB
  transaction. Indexer expiry and creation-height scalars are replaced by
  the earliest sweep maturity and confirmation height from the same local
  evidence. For asset-bearing incoming outputs, `VerifyIncomingAssetPackage`
  verifies the sealed Ark package against the asset backend and authenticated
  lineage synchronously outside the actor's SQLite write lock (marking
  `AssetVerified = true`); per-output asset verification failures or a nil
  verifier (assets disabled) are isolated to the affected asset output so
  sibling plain Bitcoin outputs still materialize. `handleMaterializeIncoming`
  refuses to store unverified asset outputs, skips persisting/notifying
  already-terminal stored VTXO rows, persists `TaprootAssetRoot`/`Ref`/`Amount`/
  `TaprootAssetSealedPackage` (with canonical lowercased `Ref`) on the
  materialized `vtxo.Descriptor`, and checks asset equality on duplicate-VTXO
  idempotency. `QueryIncomingMetadataRequest` passes each asset recipient's
  uncomposed `RoutingPkScript()` in `SignerScripts` parallel to its composed
  `PkScript`. Proof-backend and chain failures retry with bounded backoff;
  structural/malformed asset errors (`ErrInvalidIncomingAssetPackage`) and
  contradictory authenticated heights fail terminally before persistence. The
  descriptor's relative expiry comes from its matching policy template,
  not from operator configuration. Custom policies consider only canonical
  block-mode CSV sequences; CLTV non-final sentinels are not block delays.
- `StartTransferRequest.PreparedSubmit` (optional odd TLV type `11`) forwards a
  pre-built `*PreparedSubmitPackage` through `OORRegistryActor` into
  `StartTransferEvent.PreparedSubmit` for asset OOR transfers.
- Snapshots are versioned per direction (`OutgoingSnapshot.Version = 9`,
  `IncomingSnapshot.Version = 1`); restore rejects a zero or unknown future
  version and `encodeOutgoingSnapshot` enforces `maxOORMessageSize` (16 MiB)
  at encode time so unreadable snapshots are never persisted. Outgoing v5 adds
  the `FirstRejectUnixNanos` record (bounded transient submit-reject retry
  window); a pre-v5 snapshot decodes it to 0 (a fresh window). Outgoing v6
  adds the `FailedPrePONR` record. Outgoing v7 adds optional
  `RecipientOutputs`, `TaprootAssetTransfer`, and per-input Taproot Asset /
  `OperatorFunded` records; restoring an active
  session with asset or operator-funded inputs requires a matching
  `TaprootAssetTransfer` container. V9 retains the released record numbers;
  the decoder also recognizes historical channel preview layouts.
- Plain Bitcoin OOR (`StartTransferEvent.PreparedSubmit == nil`) fails closed
  on asset-bearing inputs, `OperatorFunded` inputs, and asset recipients.
  `PreparedSubmitPackage` is cloned on entry to `Idle.ProcessEvent` and
  validated against the session checkpoint policy, duplicate outpoints,
  checkpoint values, and fee-less value conservation before any signing begins.
- `OperatorFunded` carrier-float inputs carry no local `ClientKey`, validate
  their policy owner key against the operator's advertised
  `oor_carrier_pubkey`, and are skipped by local signing (`SignArkPSBT`,
  `SignCheckpointPSBTs`). Before client signing,
  `validateSingleOperatorCheckpointSignature` verifies both the operator and
  float-owner signatures (pinned to `SIGHASH_DEFAULT`) as a liveness and
  completeness check; because the operator controls both keys of its leased
  float VTXO, operator-funded asset OOR outputs remain operator-trusted until
  refreshed in a round. Float inputs are excluded from spend completion
  (`WalletInputOutpoints`), pre-PONR releases (`prePONRInputOutpoints` /
  `prePONRReserveEpochs`), ledger accounting (`queueVTXOSent`), outgoing
  session summaries (`FillOutgoingSummary`), and consumed-input package
  bindings (`persistOutgoingPackage`, which preserves original input indices).
- Standard (non-custom-spend) asset-bearing `TransferInput` spends keep
  `VTXO.TapScript` nil (matching `db.VTXOStore` and incoming asset
  materialization) and derive composed control blocks through
  `arkscript.ComposeWithSiblingRoot` in `EffectiveSpendPath`, used uniformly
  by checkpoint signing and operator-signature verification. Custom-spend
  paths supply their own explicit `SpendPath`.
- `Failed.PrePONR` is true only when an outgoing session failed from Idle,
  `Prepared`, `AwaitingArkSignatures`, or `AwaitingSubmitAccepted`, before the operator
  co-signed a spend. A failure from `AwaitingCheckpointSignatures`,
  `AwaitingFinalizeAccepted`, or `AwaitingLocalVTXOUpdate` leaves it false
  because the outputs may exist, as does a pre-v6 failed snapshot.
  `OutgoingFailedBeforePONR` reads it from a persisted record.
- `StartTransferRequest.IdempotencyKey` dedup reads
  `oor_dispatch_attempts`, not the mutable session row. The table has one row
  per caller key and one caller key per deterministic session id. Once the
  first submit is durably queued, terminal failure and incoming self-transfer
  progress cannot release or replace that identity.
- After deterministic session construction, `handleStartTransfer` rejects a
  non-empty caller key when the same session id is pending or durably bound
  under another key, or when a durable keyless session already owns that id.
  It rejects before forwarding to the child so a caller never receives success
  under a key that exact replay cannot find. The narrow exception is a failed
  outgoing legacy/keyless row with no immutable attempt: a keyed retry rebuilds
  the same deterministic session, and its first new submit checkpoint binds
  the key and request before transport enqueue.
- `SendOOR` builds `DispatchRequestData` where both caller recipients and the
  optional wallet change output are known. The proof binds only caller
  recipients to their positions in the full canonical output list, then rides
  the durable start message and snapshot to the first submit-capable state.
  `UpsertSession` inserts it with the immutable attempt in the same transaction
  as the snapshot and first transport enqueue. Exact replay rejects a changed
  caller count, amount, or script. Later states cannot replace the proof.
- `MaxConcurrentIncomingSessions` (default 1024) is enforced in the
  registry's `ensureChild` choke point, the only path that makes a session
  resident, so every admission path (RPC, routed message, boot restore)
  shares the same bound.
- Over-cap rejection on a Tell-driven routed path is a **postpone**, not a
  failure: being at the cap is a not-now condition that clears when a resident
  session terminates and is reaped, so nacking the routed hint would spend one
  of its finite attempts (and eventually dead-letter a valid incoming
  transfer) for a condition it did not cause. `handleResolveIncoming`,
  `handleDriveEvent`'s lazy restore, and `handleResumeSession` wrap the
  rejection as `fmt.Errorf("%w: %w", errIncomingAdmissionCapped,
  actor.Postpone(incomingCapBackoff))`, so the consume path releases the
  delivery on a 5s backoff with attempts intact while boot restore's skip
  check keeps matching the sentinel. The Ask-driven `StartTransferRequest` is
  deliberately excluded (it is outgoing, so the incoming cap never applies,
  and a postponed Ask gets ordinary error treatment anyway), and boot restore
  keeps skipping over-cap rows rather than aborting.
- The over-cap postpone is **bounded** by `overCapPostponeHorizon` (10m),
  measured against `actor.DeliveryEnqueuedAt` (the durable mailbox row's
  `created_at`, which no release rewrites). Past the horizon `postponeOverCap`
  returns the plain sentinel so the ordinary nack path dead-letters the hint
  into a visible, requeue-able table. The bound is required, not cosmetic:
  postpone removes the attempt-based give-up, and every redelivery of a capped
  hint re-runs `validateIncomingAdmission` (an ownership DB query) and
  `resolveSelfTransfer` (a registry-row read) before the cap rejects it again,
  so an unbounded postpone would let an operator streaming fabricated session
  ids pin a permanent churn queue on the single-worker registry. The age must
  come from the row and never from a per-session map, since the session ids in
  that stream are operator-chosen and the map would itself be the unbounded
  resource. `incomingCapBackoff` (5s) is a floor on the redelivery gap, not the
  gap: a postponed row is rediscovered by the idle poll backoff, so the
  effective wait is roughly 5 to 35 seconds.
- A deferred self-transfer hint postpones on `selfHintRedeliveryBackoff` (30s
  flat) rather than riding a custom never-dead-letter `TellRetryPolicy`. That
  policy never achieved its intent: the registry runs the Read/Commit path,
  whose `finishNonTx` tail releases via `Delivery.Nack`, and `Nack` checks
  `ShouldDeadLetter` before releasing, so the tenth deferral dead-lettered the
  hint no matter what the policy answered. This adopter deliberately has no
  time horizon: the hint names the wallet's own change output, so discarding it
  while its outgoing session is still pending is worse than retaining it. The
  terminal-reap redrive is the normal recovery path, and the durable 30s copy
  covers a crash or missed redrive. If the outgoing session never becomes
  terminal, the hint remains in the registry mailbox and does not enter
  `dead_letters`; operators should watch the age of non-terminal outgoing OOR
  sessions and inspect that mailbox when one is stuck. The registry uses the
  default Tell retry policy for every other failure.
- Witness/script decode bounds mirror consensus limits:
  `maxConditionWitnessItems = 64` items of at most 520 bytes each (Bitcoin's
  `MAX_SCRIPT_ELEMENT_SIZE`), enforced on both encode and decode.
- Terminal rows (completed and failed) are retained in
  `oor_session_registry` for status/diagnostics; reaping only removes the
  in-memory child, never the row.
- Pending submit retries persist their delay and typed rejection reason in the
  outgoing snapshot. `GetOORSession` exposes the reason while status remains
  pending, so callers can distinguish a recoverable chain pause from failure.
- Outgoing finalize ordering: input-spend completion runs inline with no OOR
  writer transaction held, because its write commits in the VTXO manager's
  own transaction; awaiting that second writer under a held OOR writer lock
  would deadlock the single SQLite/Postgres writer.
- The registry's detached-continuation wait on a spawned child (`OnComplete`)
  is bounded solely by wrapping `DetachedAsk.CallerCtx` in
  `context.WithTimeout(detachedWaitTimeout)` (5m); the phantom-reap guard
  keys off that wrapped context's error, not the raw caller ctx, so a
  timed-out wait is treated as a benign hang-up and never reaps a
  still-signing session.
- Idempotency-key dedup on Postgres is a commit-race, not only a pre-check:
  losing children collide on a unique identity constraint in `commitAck`,
  roll back, and redeliver. The redelivered `resolveKeyDedup` sees the
  immutable winner and consumes cleanly as `Existing`.
- `handleStartTransfer` answers `Existing: true` for a resident outgoing
  child only after confirming a durable row via `GetSession`; a row-less
  phantom (pending async reap via `SessionTerminalNotification`) is dropped
  synchronously and falls through to a fresh admission instead of wedging a
  same-input retry.
- A late duplicate server push for a terminal, already-reaped session routes
  through the registry; `handleDriveEvent` acks it as an idempotent no-op
  (`sessionIsTerminal`) rather than erroring, since only a genuinely-unknown
  session should Nack.
- Incoming resolve/metadata retries give up terminally once their persisted
  attempt counts reach `maxResolveRetries` / `maxMetadataRetries` (20),
  freeing the session's concurrency slot instead of pinning a child forever
  on operator silence.
- An RPC error answer to either incoming query never fails the session. The
  `waved` route logs and acks it, so the already armed retry timer re-issues
  the query under the same bound as silence. The transfer is final by then, so
  a terminal failure would hide a wallet-owned VTXO until a seed restore.
- Incoming ancestor packages are capped at `maxAncestorPackages = 64`
  checkpoints, and indexer-supplied `tree_depth` is cross-checked against the
  reconstructed path via `arkrpc.ValidateAncestryPathDepth`.
- Server-side lineage-cap rejection surfaces as a typed `*ErrLineageTooLarge`
  via `ClassifySubmitError`, so wallet callers can switch on the cause
  without depending on the `oorpb` proto type.

## Deep Docs

- [oor/doc.go](doc.go) — Package overview.
- [docs/oor_subsystem.md](../docs/oor_subsystem.md) — Per-session actor
  design in full.
- [ARCHITECTURE.md](../ARCHITECTURE.md) — System-wide package map.

## Shutdown ownership

Daemon shutdown joins native workers and detached database/notification work
before closing shared stores. Child lifetime accounting survives removal from
the registry's active map. A caller's wait deadline does not release the daemon
cleanup owner. See [domain shutdown ownership](../docs/domain-shutdown.md).
