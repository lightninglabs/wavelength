# db

## Purpose

Database abstractions and persistent storage for all wavelength state:
boarding intents, boarding sweeps, rounds, VTXOs, OOR sessions, Ark channel
coordination, actor delivery checkpoints, and client-side fee accounting.
Supports SQLite and PostgreSQL backends.

## Key Types

For field-level detail, use `go doc github.com/lightninglabs/wavelength/db.<Symbol>`.

- `BatchedTx[Q]` — generic interface for atomic transactions (`ExecTx`,
  `Backend`).
- `BoardingStore` / `BoardingWalletStore` — interface + concrete
  sqlc-backed store for boarding addresses, intents, and the aggregate
  sweep lifecycle (consumed by `wallet.BoardingStore`). Sweep ops:
  `Create/MarkPublished/MarkFailed/List/ListPending/MarkInputSpent`,
  plus `FinalizeBoardingSweepInputs`, which marks a finalized sweep's
  inputs spent and runs a caller callback inside that same write
  transaction (via `ExecTxCtx`), so the sweep's ledger enqueue commits
  with the input rows or rolls back with them. `InsertBoardingIntents`
  takes the same callback for the same reason: the wallet enqueues a
  detected deposit's `UTXOCreatedMsg` from it, so the deposit leg and
  the intent row are one durable fact. Both callbacks must be pure with
  respect to in-memory state — `ExecTxCtx` re-runs the body on a
  serialization or busy error at commit time.
- `NewBoardingSweep` / `BoardingSweepRecord` /
  `BoardingSweepInputRecord` — control-plane domain types. Sweep
  statuses: `pending`, `published`, `confirmed`, `external_resolved`,
  `failed`. Input statuses: `pending`, `published`, `spent`,
  `external_spent`, `failed`.
- `RoundStore` / `RoundPersistenceStore` — round-state interface +
  concrete `BatchedTx[RoundStore]`-backed store
  (`InsertRound`/`Get`/`GetByCommitmentTxid`/`ListActive`/`ListByStatus`/
  `UpdateStatus`/`Finalize`/`FailRound` plus boarding-intent /
  VTXO-request / client-tree queries).
- `RoundPersistenceStore.FailRound(ctx, roundID)` — terminal-failure
  counterpart to `FinalizeRound`. In one transaction it moves the round
  row to `failed` and returns every boarding intent that round adopted
  to `confirmed`. It is the exact inverse of the `CommitState`
  checkpoint write, and shares that write's transaction for the same
  reason: the round row and the intent statuses are a single fact about
  where the deposit lives.
- `RoundSummary` / `VTXOSummary` — lightweight projections for
  paginated listing (avoids deserializing full trees).
- `VTXOPersistenceStore` — VTXO descriptor store
  (`InsertClientVTXO`, `FetchByOutpoint`). Persists `ChainDepth`.
- `OORArtifactStore`, `OwnedReceiveScriptStore` — OOR session state
  and locally owned receive-script metadata.
- `OwnedReceiveScriptRecord` — one owned receive-script row. Its
  `IdempotencyKey`, `RegistrationLabel`, `RegistrationExpiresAt`, and
  `RegistrationRPCKey` fields define a retry-safe allocation;
  `RegistrationCompletedAt` is set only after the indexer acknowledges that
  remote request. Legacy rows and internal registrations leave the replay
  identity empty, which keeps fresh allocation as the default.
- Idempotent receive-script admission on `OORArtifactPersistenceStore`:
  `AdmitIdempotentOwnedReceiveScript` selects the durable winner,
  `LookupOwnedReceiveScriptByIdempotencyKey` loads it,
  `RenewOwnedReceiveScriptRegistration` replaces an expired remote window by
  compare-and-swap, and `MarkOwnedReceiveScriptRegistered` records remote
  acknowledgement for the current request key. Bounds are
  `MaxOwnedReceiveScriptIdempotencyKeyBytes = 128` and
  `MaxOwnedReceiveScriptRegistrationTTL = 30 * 24h`. Reusing a key with a
  different label fails with `ErrOwnedReceiveScriptReplayMismatch`.
- `OORSessionRegistryStoreDB` / `OORSessionRegistryRecord` — control-plane
  registry of per-session durable OOR actors
  (`UpsertSession`/`GetSession`/`ListSessions`/`ListNonTerminal`). One mutable
  row per session id is shared by both lifecycle directions.
- `OORDispatchAttemptRecord` — immutable keyed outgoing identity, loaded by
  idempotency key or session id. It stores the canonical recipient record
  before the first transport enqueue and remains authoritative after the
  mutable session row becomes terminal or changes direction.
- `ArkChannelStoreDB` — implements `arkchannel.Store` (constructed via
  `Store.NewArkChannelStore(clk)` / `NewArkChannelStore`). One revisioned
  `ark_channels` row per channel holds only facts that cross the Ark and lnd
  databases: immutable terms, lifecycle phase, prepared OOR source, backing
  transaction and channel point, per-party finalization and recovery flags,
  and the cooperative-close request and result. Methods: `Create` (insert at
  revision one, `ON CONFLICT (channel_id) DO NOTHING`), `Get`,
  `GetByPendingChannelID`, `GetByChannelPoint`, `ListNonTerminal`, and
  `CompareAndSwap`. `Create` and `CompareAndSwap` run each snapshot through
  `arkchannel.RestoreState`, so the store cannot write a row that the domain
  FSM would refuse to restore. `arkchannel.ErrNotFound` and
  `arkchannel.ErrConflict` report typed misses; a write that affects no rows
  is a conflict, not a silent success.
- `LedgerStoreDB` — implements `ledger.LedgerStore`. Wraps
  `sqlc.InsertClientLedgerEntry` (ON CONFLICT DO NOTHING followed by an exact
  winner-payload comparison, so contradictory key reuse fails). Joins the
  outer actor transaction via
  `actor.TxFromContext`. Read API:
  `GetAccountBalance`/`GetTotalOperatorFeesPaid`/`ListLedgerEntries[…]`/
  `CountLedgerEntries`/`ListAccounts`. `ListLedgerEntriesAfterIDWithFeesTotal`
  is the cursor read behind `GetFeeHistory`: entries with `entry_id` above
  the cursor in ascending order, optionally filtered by event type, plus the
  fees-paid total from the same read transaction. New rows never shift an
  earlier page, which offset pagination cannot promise.
- `UTXOAuditStoreDB` — implements `ledger.UTXOAuditStore` via
  `sqlc.InsertWalletUTXOLog` (ON CONFLICT DO NOTHING).
- `UnilateralExitStore` / `UnilateralExitPersistenceStore` —
  control-plane store: `Upsert` / `Get` / `ListNonTerminal` /
  `MarkTerminal`.
- `UnilateralExitJobRecord` — row: `TargetOutpoint`, `ActorID`,
  `Status`, `Trigger`, `LastError`, `SweepTxid`, `Created/UpdatedAt`.
- `UnilateralExitJobStatus` — `Pending(0)`, `Materializing(1)`,
  `CSVPending(2)`, `Sweeping(3)`, `Completed(4)`, `Failed(5)`,
  `SweepBroadcasting(6)`, `FailedRecoverable(7)`. **Append-only**: new
  values are added at the end so a row's numeric meaning never shifts.
  `FailedRecoverable` is a terminal failure that left no on-chain
  footprint, so boot-time reconciliation may roll the VTXO back to live;
  it is excluded from `ListNonTerminalUnilateralExitJobs` alongside `4`
  and `5` (wavelength#602).
- `UnilateralExitJobTrigger` — `Manual(0)`, `CriticalExpiry(1)`,
  `Restart(2)`, `FraudSpend(3)`.
- `VHTLCRecoveryStoreDB` — durable vHTLC recovery store. Persists
  armed and escalated recovery jobs with request-id idempotency,
  explicit vHTLC script parameters, fee cap, unroll target linkage,
  exact exit transaction artifacts, and terminal/cancellation state.
- `ancestryTreeCache` — process-local LRU decode cache (≤ 4096
  entries) for finalized VTXO ancestry trees (immutable once
  committed). `groupAncestryRowsWithCache` /
  `loadAncestryPathsWithCache` accept the cache to avoid
  re-deserializing the same fragment across `ListLiveVTXOs` batches.
- `BackfillVTXOCommitmentHeights` — atomically fills legacy zero heights from
  indexed ancestry. Fragments are matched by a backfill-only key (commitment
  transaction plus serialized tree path, excluding derived `FinalKey` caches
  omitted by the indexer RPC), then a height-only update changes
  the matching row without rewriting any local proof columns. It never
  overwrites a known height. The caller supplies the current local chain tip;
  the store rejects a candidate above that tip. Creation height is not a
  confirmation ceiling: the caller authenticates a later single-fragment
  candidate against its local chain backend before persistence. Any
  missing, duplicate, heightless, or out-of-bounds indexed fragment aborts the
  full repair, and empty local ancestry is an error rather than a silent no-op.
  Returns the number of local fragments repaired.
- `isDBClosedError(err) bool` — classifies teardown-path errors for
  demotion to debug-level logging.
- `MaxTreeDeserializeDepth = 32` / `MaxTreeChildrenPerNode = 64` —
  safety bounds enforced during `DeserializeTree`.
- `resolveInputPackage` / `loadPackageBundleBySessionID` — two-stage
  OOR ancestry resolver (`oor_unroll_resolver.go`).
- `OORStatusStore` / `OORStatusSummary` / `OORStatusCursor`
  (`oor_status_store.go`) — read-only, page-bounded status projection behind
  the `ListOORSessions` / `GetOORSession` RPCs. `List` selects scalar metadata
  for one newest-first page in a single read snapshot and hydrates bindings
  and outgoing diagnostics only for the selected sessions; it never loads Ark
  PSBTs or checkpoint rows. `OORStatusCursor` carries both `CreatedAt` (Unix
  seconds) and `SessionID`, so continuation does not require the cursor row to
  still exist. A nil cursor starts at the newest session; direction zero and
  status `-1` disable their respective filters; a non-positive limit is an
  error.
- `AssetDepositStore` / `AssetDeposit` — direct Taproot Assets V2 boarding
  deposits: the stored deposit metadata, the published composed output and
  pre-signed `SIGHASH_NONE` boarding witness(es), and the confirmed proofs.
  Reusing a request ID for a different request fails with
  `ErrAssetDepositMismatch`; repeating a lifecycle update is a no-op.
  `AssetDeposit.RoundBoarding` turns a confirmed deposit into a round boarding
  input, and `AssetDepositRound` names the round that spends it.
  `AssetDepositClaim` is a deposit's one claim to an external Taproot Assets
  V2 destination address: `claiming` once signed, `claimed` once the asset
  backend confirms it.
  Recording a different claim transaction fails with
  `ErrAssetDepositMismatch`.
- `AssetEngineStore` — the store of tap-sdk's embedded asset engine
  (`embedded.Store`): derived keys, script keys, proof files of asset
  outputs with their `owned` and `spent` flags, and published transfers. A
  transfer row carries the engine's own payload as an opaque blob. An
  unknown key, an absent journal entry and a recorded transfer are answers:
  they are returned after the transaction, never from inside it, so the
  executor logs no warning. The same store keeps the asset deposit journal
  (`LoadJournalEntry` / `StoreJournalEntry`) for the asset engine. It is
  also the engine's `embedded.AddressStore`: the Taproot Asset addresses the
  engine created and the transfers announced to them. `ListAddresses`
  orders by creation time and then by insertion, because two addresses can
  share a creation time. A receive row is one announcement, keyed by anchor
  outpoint, address script key and announcement hash, so one output can
  have several rows. `UpdateReceive` writes the proofs in the transaction
  that moves the receive, so the wallet holds a receive's assets exactly
  when the receive reads confirmed.
- `LatestMigrationVersion = 44` — current schema version.
- `PendingIntentPersistenceStore` — implements `wallet.PendingIntentStore`,
  the persistence half of the generic restart-safe intent outbox (header
  `pending_intents` + per-kind detail tables + `pending_intent_anchors`).
  Maps the sealed `wallet.PendingIntentPayload` concrete types to/from typed
  detail columns (no blob). Intents are written before the wallet publishes
  them to the round actor; `CommitState` clears anchors by outpoint
  (boarding outpoints AND forfeited VTXO outpoints) inside the
  point-of-no-return round checkpoint transaction, then sweeps orphaned
  detail rows and headers, so replay-after-adoption is structurally
  impossible. Methods: `UpsertPendingIntent` (header + detail + anchors
  atomically; anchor rebind sweeps anchor-less older intents),
  `ListPendingIntents` (per kind, with anchors), `DeletePendingIntent`,
  `ClearPendingIntentsByKind`.
- `PendingIntentStore` / `BatchedPendingIntentStore` — internal sqlc-backed
  query interfaces for the pending-intent tables.
- `SpendingReservationPersistenceStore` — Persists the durable index of VTXO
  outpoints reserved by an active spend owner (e.g. an outgoing OOR session).
  A row exists IFF the owning session was durably checkpointed, so a startup
  sweep can deterministically release orphaned Spending VTXOs with no row.
  Methods: `UpsertReservation(ctx, outpoint, ownerKind, ownerID)` (upserts a
  row), `ListReservedOutpoints(ctx)` (returns all reserved outpoints for the
  startup sweep). Implements both `oor.ReservationStore` and
  `vtxo.SpendingReservationStore`.
- `SpendingReservationStore` / `BatchedSpendingReservationStore` — Internal
  sqlc-backed query interfaces for the reservation table.
- `ActivityPersistenceStore` / `ActivityStore` — canonical activity-log store
  + its sqlc-backed query interface. `ProjectEntry` is the monotonic
  projector (it suppresses no-op re-projections and refuses
  terminal-to-pending regressions); `GetEntry` reads one canonical row;
  `AppendActivityEvent` extends the immutable event log.
- `ActivityPersistenceStore.RepairCreditReceivePollCap(ctx, p, failedStatus,
  legacyFailureReason)` — the single sanctioned exception to that monotonic
  rule, for the false receive failure older clients wrote under the retired
  credit poll cap. The guarded current-state update and the corrective
  pending event commit in one transaction, so the reopen is *appended* to
  history rather than erasing the failure. The SQL guard is what keeps the
  exception narrow: the update matches only an inbound receive row whose
  status and failure reason equal the caller-supplied legacy pair, so
  `ProjectEntry`'s terminal-to-pending rule is never relaxed for any other
  row. A zero row count is not an error — it means the row was already
  repaired or never legacy — and the caller sees `eventSeq == 0`.

## Relationships

- **Depends on**: `baselib/actor` (DeliveryStore interface), `db/sqlc`
  (generated query layer), `db/actordelivery` (actor delivery
  persistence), `ledger` (interfaces + domain types), `wallet` (domain
  types for boarding sweeps and the pending-intent outbox), `vtxo`
  (VTXO/ancestry domain types), `round` (round-state domain types),
  `vhtlcrecovery` (recovery-job domain types), `arkchannel` (Ark channel
  snapshot and record types plus its `Store` interface).
- **Depended on by**: `round`, `vtxo`, `oor`, `wallet`, `arkchannel` (storage
  interfaces), `waved` (wires DB backends).

## Invariants

- Native `OpenSQLiteDatabase` supports `ReadOnly: true` via an escaped file URI
  with `mode=ro`. Report callers leave `TxLockImmediate` false and avoid
  daemon initialization pragmas. Ordinary daemon connections retain their
  existing writable/immediate defaults. Browser-backed handles reject this
  option rather than silently allowing writes.

- Asset VTXO rows persist the commitment root, opaque asset reference,
  uint64 units, and optional sealed leaf package. These fields are one
  identity: writes and reads reject incomplete state or a composed-script
  mismatch. Minimal replays preserve the identity; conflicting replays fail.
  Bitcoin selection omits asset rows. Asset descriptors do not expose a
  plain standard-policy `TapScript`.

- `owned_wallet_scripts` is written at mint time, never inferred. It is the
  only ownership oracle the client has, because the three wallet backends
  answer script ownership differently or not at all. An absent script means
  "not known to be ours", which books a destination as a genuine outflow.
  There is no backfill: the table starts empty on an upgraded database and
  fills as the daemon mints, so scripts minted before migration `000022`
  read as foreign for good.
- `ledger_deposit_funding_inputs` is ledger-internal plumbing, not an audit
  trail. It records which outpoints funded which boarding deposit, with no
  amount, so the two independent messages describing a recycled own-wallet
  coin can reconcile whichever order they commit in. Foreign inputs are
  recorded too, because ownership can become known later; that is exactly why
  it is not a `wallet_utxo_log` row.
- **Never write raw SQL in Go** — add queries to `db/sqlc/queries/`,
  regenerate with `make sqlc`.
- Transaction atomicity: entire checkpoint succeeds or none.
- Boarding intents persist from registration until round completion
  or failure.
- A dead round returns its adopted boarding intents to `confirmed`, not
  `failed` (wavelength#1051). A round that never broadcast its
  commitment leaves the boarding UTXO exactly as it was, so `confirmed`
  is the truthful status: it returns the deposit to the boardable pool
  and makes it sweepable again, since `boardingIntentSweepable` excludes
  `adopted` and would otherwise never sweep the intent, CSV expiry or
  not.
- `FailRound` is safe to call on any round, because two guards decide
  whether anything moves. The round update matches only a row still at
  `input_sig_sent`, and the deposits are released only if it did, so a
  round whose commitment confirmed keeps its intents (they remain
  literally `adopted`; the listing queries hide them by joining on round
  status rather than by rewriting them). The intent update is scoped to
  that round's own adopted intents, so it can neither release a deposit
  another round has since taken nor clobber a sweep already in flight.
- `boarding_sweeps` rows are never deleted; the daemon resumes
  spend-watch and rebroadcast on restart from
  `ListPendingBoardingSweeps`. `MarkBoardingSweepFailed` restores
  each intent's previous status atomically within the same
  transaction.
- `idx_boarding_sweep_inputs_active_outpoint` (UNIQUE on
  `(outpoint_hash, outpoint_index)` WHERE status IN
  `('pending','published')`) prevents two concurrent sweeps from
  racing on the same boarding UTXO.
- `idx_owned_receive_scripts_idempotency_key` (UNIQUE on `idempotency_key`
  WHERE `idempotency_key IS NOT NULL`) admits exactly one durable receive-script
  allocation per RPC retry key while leaving legacy and internal registrations
  unconstrained.
- Default retry logic: 10 retries with exponential backoff (40ms →
  3s cap).
- SQLite `busy_timeout = 30 000 ms` under WAL mode tolerates
  multi-actor contention bursts.
- Postgres test fixture slots bound Docker startup and migrations only. Helpers
  release the slot before returning the initialized store; retaining it until
  test cleanup can deadlock Go's parallel-test barrier.
- `ledger_entries.entry_id` and `wallet_utxo_log.entry_id` use
  `INTEGER PRIMARY KEY AUTOINCREMENT` to prevent rowid reuse after
  deletion, preserving append-only ordering.
- Per-subsystem logging via the instance logger, not the global
  package logger.
- `oor_dispatch_attempts` is the permanent identity boundary for keyed sends.
  Its primary key admits one session per caller key, and its unique
  `session_id` admits one caller key per deterministic operation. A failure,
  terminal update, or incoming self-transfer never releases a dispatched key.
- `request_data` is the versioned canonical output-index, value, and pkScript
  record. The first submit-capable checkpoint inserts it in the same
  transaction as the mutable snapshot and first transport enqueue. A repeated
  insert must match both session id and bytes or the full transaction fails.
- `ListNonTerminalOORSessionRegistry` intentionally filters on the mutable
  session row's current `status`.
  `oorRegistryBehavior.resolveSelfTransfer` defers a self-transfer incoming
  hint until the outgoing lifecycle is terminal, and
  `sessionBehavior.restore` independently rejects an earlier direction
  replacement. After takeover, the incoming lifecycle's current status and
  snapshot are the state that boot restore must resume; the separate dispatch
  row still answers keyed replay.
- **An Ark channel's materialization identities are unique in the database,
  not just in Go.** `idx_ark_channels_reserved_scid` (UNIQUE on
  `reserved_scid`) and `idx_ark_channels_source` (UNIQUE on
  `(oor_session_id, source_index)` where both are non-NULL) ensure that a
  reserved virtual SCID and a prepared OOR output each identify exactly one
  channel. `pending_channel_id` is unique for the same reason on lnd's funding
  correlation ID, and `idx_ark_channels_channel_point` keeps one channel per
  funding outpoint. SQL enforcement prevents peer-supplied identities from
  binding two channels to the same materialization.
- `ark_channels` mutations compare and swap on `revision`, which starts at one
  and is incremented by the update. A zero-row update means that the caller's
  expected revision is stale, so the store returns
  `arkchannel.ErrConflict`. Immutable terms are absent from the update and
  cannot be rewritten by a stale writer.
- `pre_ponr_started_at` uses
  `COALESCE(pre_ponr_started_at, <arg>)`. The first checkpoint after OOR
  preparation begins stamps it, while later state changes preserve it. This
  keeps pre-point-of-no-return expiry tied to the age of preparation instead
  of the most recent write.
- `ListNonTerminalArkChannels` keeps a cooperatively closed channel (phase 8)
  resumable while `cooperative_close_txid IS NOT NULL`. Its signed replacement
  VTXOs still require source-ancestry defense, so restart recovery must keep
  observing it. Only phase 10 (failed) and a closed channel without a recorded
  close transaction drop out.
- `unilateral_exit_jobs.exit_policy_kind` and `exit_policy_ref`
  persist the durable final spend policy identity. Standard timeout
  jobs use `standard_vtxo_timeout` with an empty ref; policy-specific
  jobs store their registered kind plus the domain-owned durable ref
  needed to reconstruct the same spend policy after restart.

- **OOR status pages are ordered newest-first with a stored-ID tie-break,
  and the cursor is opaque and versioned.** Creation time alone is not a
  total order (ties are routine), so the page is ordered by
  `(created_at DESC, session_id DESC)` using the *stored* byte order, not the
  displayed hash. Registry creation time stays stable when artifacts arrive
  later; a package-only session uses its package creation time. Registry and
  package-only candidate pages are merged so one session can never occupy two
  positions, and package direction and completion still override registry
  metadata before filters and limits are applied. When the registry fills the
  candidate page, its oldest timestamp bounds the package-only candidates —
  older packages cannot outrank a full page — but a *partial* registry page
  is left unbounded so the optimization cannot skip results. Only the final
  merge and payload hydration are page-bounded; filters and overlapping-package
  exclusion may still scan scalar entries.

### CGO SQLite (`sqlite_driver_cgo.go`, `sqlite_open_cgo.go`)

Built under `(!js || !wasm) && sqlite_cgo`. Android selects it because
modernc/libc issues raw Linux syscalls that Android's application sandbox can
block; the tag also allows host testing of the same path.

- **The driver is registered under its own name (`wavelength-sqlite3`), not as
  mattn's stock driver.** sqlc emits PostgreSQL-style `$N` placeholders, and
  SQLite assigns `$N` slots by *first appearance* while modernc treats `N` as
  the argument ordinal. `sqliteNumberedParams` rewrites `$N` to `?N`, which
  preserves the ordinal even for reordered or repeated parameters. The rewrite
  is wrapped around `Prepare`, `PrepareContext`, `ExecContext`, *and*
  `QueryContext`, because `database/sql`'s fast paths bypass explicit
  preparation; registering a separate driver is what guarantees every
  connection the pool opens later keeps these semantics.
- The `sqliteTokens` regexp exists so the rewrite cannot corrupt a query:
  literals, quoted/bracketed/backticked identifiers, comments, ordinary
  identifiers, and SQLite's Tcl-style named parameters (`$name::suffix(value)`)
  are all matched as whole tokens and passed through untouched.
- **Unknown pragmas fail the open.** mattn silently ignores unrecognized DSN
  keys, so `openSQLiteDatabase` allow-lists exactly `foreign_keys`,
  `journal_mode`, `busy_timeout`, `synchronous`, and `fullfsync` and returns an
  error for anything else — a new setting must never lose its semantics by
  being quietly dropped.
- `fullfsync` has no mattn DSN option, so the driver parses `_fullfsync` out of
  the DSN itself and applies the embedded `sqlite_fullfsync.sql` to **every**
  new handle, which is what makes the Darwin durability barrier survive a
  pooled connection being replaced. An unrecognized value is an error rather
  than a silent "off".

### js/wasm SQLite (`sqlite_open_wasm.go`)

- **Two hosts, one driver.** The VFS name comes from
  `internal/wasmhost.SQLiteVFS()`: `nodefs` under Node, `opfs` in a
  browser. Under Node the configured path is passed through as-is
  (it is already unique and findable on disk); in a browser it is
  mangled by `browserSQLiteFileName` into a stable origin-local name,
  so two networks' `client.db` cannot silently collide within one
  origin.
- **`require_persistent=true` is mandatory.** The daemon's databases
  are the only record of VTXO, swap, and round state — there is no
  server to re-fetch them from. Refusing an in-memory substitute makes
  a storage failure a startup error rather than a wallet that looks
  healthy and forgets everything on exit.
- **`locking_mode=EXCLUSIVE` is what makes WAL reachable**, not an
  optimization. Neither wasm VFS implements `xShmMap`, so the only WAL
  available is the mode SQLite documents for hosts without shared
  memory, where an EXCLUSIVE connection keeps the WAL index on the
  heap. The driver hoists the locking mode ahead of the journal mode
  for that reason and reads the effective mode back, so a regression
  fails the open instead of quietly running on the rollback journal
  with `synchronous` tuned for WAL.
- `journal_mode` travels as its own DSN key rather than in the pragma
  list, because only that route is checked against the mode SQLite
  actually ended up in. `fullfsync` is dropped: it is a Darwin-only
  barrier that neither wasm VFS can express.
- The handle is single-connection (`SetMaxOpenConns(1)`); multiple SQL
  connections would race the same database through one worker.

### Migration baseline

The migration history was squashed to a domain-grouped baseline ahead of
the public release, so each file lays down one domain of the schema
rather than replaying feature-development order. New migrations append
after the baseline; bump `LatestMigrationVersion` in `db/migrations.go`
when adding one.

- `000001_init` — `chain_info`, the normalized `internal_keys`
  registry, and macaroon root keys.
- `000002_boarding` — boarding statuses / addresses / intents
  (including the SPV `tx_proof` column) plus `boarding_sweeps` /
  `boarding_sweep_inputs`. The sweep-input FK on `previous_status`
  enforces the rollback contract without Go-side re-validation, and
  the partial unique index on active sweep inputs prevents two
  concurrent sweeps racing on the same boarding UTXO.
- `000003_rounds` — round FSM persistence: `rounds`,
  `round_boarding_intents`, `round_vtxo_requests`,
  `round_client_trees`, `client_tree_txids`.
- `000004_vtxos` — `vtxos` plus the normalized `vtxo_ancestry_paths`
  side table. Routine queries skip the ancestry join; the unroller
  loads ancestry only when resolving an exit.
- `000005_oor` — OOR artifact store (packages, checkpoints, VTXO
  bindings), receiver-side polling state, and the
  `oor_session_registry` that owns per-session durable actors.
- `000006_accounting` — chart of accounts and `ledger_entries` with
  three partial unique indexes for idempotent replay plus first-class
  `chain_txid` / `chain_vout` / `confirmation_height` columns, and the
  append-only `wallet_utxo_log` audit log.
- `000007_unilateral_exit` — `unilateral_exit_jobs` (with the durable
  `exit_policy_kind` / `exit_policy_ref` identity) and
  `vhtlc_recovery_jobs`. The vHTLC uniqueness key is
  `(swap_id, action, vtxo_txid, vtxo_vout)` so a refreshed vHTLC (new
  outpoint) arms a new recovery generation instead of colliding with
  the prior job.
- `000008_intents` — `spending_reservations` (a row exists IFF the
  owning spend session was durably checkpointed; supports the startup
  orphan sweep in `vtxo.Manager.sweepOrphanedReservations`) plus the
  pending-intent outbox supertype/subtype set: `pending_intent_kinds`,
  `pending_intents` header, `pending_board_intents` /
  `pending_send_intents` detail tables, and `pending_intent_anchors`.
- `000009_credit_operations` — client-side credit orchestration
  operations keyed by stable idempotency keys.
- `000010_activity_log` — canonical activity feed: `activity_entries`
  current-state projection plus the `activity_events` append-only
  transition log.
- `000011_pending_intent_status` — terminal-failure status for the
  pending-intent outbox.
- `000012_exit_funding_addresses` — persisted per-outpoint exit-plan
  funding addresses.
- `000013_ancestry_commitment_height` — per-fragment commitment
  confirmation height on `vtxo_ancestry_paths` (unroller watch-height
  floor).
- `000014_ancestry_multi_fragment` — drops the per-commitment UNIQUE
  constraint on `vtxo_ancestry_paths`: fragment identity is
  (commitment_txid, tree_path), so an OOR spend of inputs at different
  leaves of one commitment tree persists one row per leaf.
- `000015_ledger_round_uuid` — adds `ledger_entries.round_uuid`, the
  canonical TEXT UUID mirror of the raw 16-byte `round_id` BLOB, plus a
  partial index. The ledger and the round tables historically stored the
  same identifier in different encodings, and no BLOB↔TEXT conversion
  exists in the SQL dialect subset shared by SQLite and Postgres; the
  TEXT mirror makes ledger rows joinable against `rounds.round_id` /
  `vtxos.forfeit_round_id` (e.g. the `ListVTXOsByStatus` settlement fee
  join). New inserts stamp it via `roundUUIDText`; existing rows are
  backfilled by the version-15 Go post-migration step
  (`backfillLedgerRoundUUIDs` in `post_migration_checks.go`), wired into
  both store constructors via `makePostStepCallbacks` (its first
  production user). A crash between the post-step and the clean
  SetVersion leaves the migration dirty and the next boot fails with
  ErrDirty; forcing the version and re-running is safe because the
  backfill guards on `round_uuid IS NULL` and re-executes as a no-op.
- `000016_round_sweep_delay` — adds `rounds.sweep_delay`. A round is
  checkpointed at `input_sig_sent` and can confirm after a restart; the
  confirmation handler derives each new VTXO's absolute batch expiry as
  `confirmation_height + sweep_delay`, so a delay held only in memory made
  a resumed round stamp `BatchExpiry == CreatedHeight` and the wallet read
  the VTXO back as already expired. `InsertRound` only adopts a non-zero
  incoming value, since the delay is fixed for the life of a round and a
  later checkpoint must not clear what an earlier one recorded. Rows
  predating the column read back zero, which the confirmation path treats
  as "unknown" and leaves the expiry unstamped rather than wrong.
- `000017_idempotent_receive_scripts` — adds retry identity, immutable
  registration terms, a stable remote RPC key, and completion evidence to
  `owned_receive_scripts`. The partial unique index admits one durable
  allocation per non-null idempotency key.
- `000018_oor_outgoing_replay` — adds `oor_dispatch_attempts`, an immutable
  key/session/canonical-request table separate from the mutable lifecycle row.
  SQL cannot normalize opaque legacy snapshots, so migration backfills one
  conservative key/session binding with `request_data = NULL`; this prevents a
  duplicate send but cannot recover recipient outpoints. If legacy failed and
  non-failed rows reused one key, the non-failed row wins deterministically.
  The down migration only drops the new table.
- `000019_ledger_idempotency_domains` — rewrites legacy 36-byte refresh-send
  and unilateral-exit keys into versioned operation-and-leg domains. Its Go
  post-step detects the old refresh/exit collision and reconstructs the
  missing net exit-send row from the surviving refresh-send and exit-fee rows,
  repairing the overstated VTXO balance atomically with the key rewrite.
- `000042_ark_channels` — creates the channel record and its uniqueness and
  recovery indexes. It stores signed Ark backing, each peer's recovery
  readiness, observed source spends, preparation start time, and cooperative
  settlement. Lightning commitments, HTLCs and payment attempts stay in lnd.
- `000043_oor_package_assets` — creates `oor_package_assets` (keyed by
  `session_id`, cascading delete from `oor_packages`) to store an immutable,
  optional versioned Taproot Asset transfer container alongside an outgoing
  finalized OOR package. Loaded lazily via `GetPackageAssetTransfer`.
- `000044_round_vtxo_request_assets` — adds `asset_ref` and `asset_amount`
  to `round_vtxo_requests`, set together or not at all, so a round restored
  after its signature checkpoint keeps the asset each requested output
  carries. The amount is an eight-byte big-endian uint64 like every other
  asset amount column. Older rows read as Bitcoin requests.
- `000045_ark_channel_mode` — creates the one-row `ark_channel_mode` table with
  the wallet's choice of who opens and closes channels. A missing row reads as
  manual. `FinishClosing` moves closing to manual with a conditional update, so
  it cannot undo a user who turned channels on again.

- `000021_round_admission_deadlines` — records accepted attempt expiry and
  closure separately from signature checkpoints. Deadline constraints only
  shorten the saved budget. Startup closes interrupted admissions without
  changing checkpoints or releasing reservations; the existing VTXO recovery
  boundary remains authoritative. `CommitState` closes admission atomically
  with its signature-bearing checkpoint.

- `000020_taproot_asset_vtxo_state` — asset-bearing VTXO columns: commitment
  root, opaque asset reference, uint64 units, and the optional sealed leaf
  package. The four fields are one identity (see the asset invariant above).

- `000022_owned_wallet_scripts` — the mint-time ownership oracle backing
  `owned_wallet_scripts`. It starts empty on an upgraded database and is
  deliberately not backfilled.

- `000023_deposit_funding_inputs` — `ledger_deposit_funding_inputs`, the
  amount-less record of which outpoints funded which boarding deposit, so two
  independent messages about a recycled own-wallet coin reconcile in either
  commit order.

- `000024_round_output_provenance` — retains each requested output's local
  accounting origin and optional refresh source outpoint in the signature
  checkpoint. Recovery preserves boarding, refresh, transfer, and automatic
  refresh classification, including distinct refreshes with identical scripts.
  Legacy requests retain unknown origin and no source; no pairing is guessed.

- `000025_oor_status_cursor` — creation-time indexes and scalar status views
  backing the newest-first OOR status page. It adds no writer and changes no
  transfer payload: the views exist so a status read can order and paginate on
  scalars before hydrating any package detail.

- `000026_activity_preimage` — nullable `activity_entries.preimage` BLOB so
  `List` and `InspectActivity` return the send preimage. Rows written earlier
  stay NULL until the projector re-projects them; the upsert COALESCEs the
  column so a projection without a preimage never erases a stored one.

- `000027_activity_batch_wait` — mutable JSON display metadata for pending
  batch registration. An empty value clears the window; changes update the
  existing activity row and append one resumable event.

- `000028_asset_deposits` — `asset_deposits`, kept apart from the boarding
  tables so Bitcoin boarding and sweeps never select an asset output. Status
  moves `funding` → `published` → `confirmed`; check constraints require the
  output and claim from `published` and the proof at `confirmed`.

- `000029_round_asset_deposits` — `round_asset_deposits`, which links a
  deposit to the round that checkpointed with it as a boarding input, with the
  client's input signature. `CommitState` writes it in place of
  `round_boarding_intents` for asset inputs, and round restore rebuilds the
  intent from the deposit row. A deposit is free to board again once every
  round that took it reads `failed`.

- `000030_asset_deposit_claims` — `asset_deposit_claims`, one claim per
  deposit that exits it to an external Taproot Assets V2 address through the
  owner's exit path.
  It is a separate table so the deposit's own status constraint is untouched.

- `000031_asset_engine` — the embedded asset engine's tables:
  `asset_engine_keys`, `asset_engine_script_keys`, `asset_engine_proofs` and
  `asset_engine_transfers`, plus `asset_journal`, the deposit journal of the
  asset engine. They live in the daemon's database because a browser has
  one exclusive connection and no files.

- `000032_asset_engine_addresses` — `asset_engine_addresses` and
  `asset_engine_receives`, the asset engine's Taproot Asset addresses and
  the transfers announced to them. Both carry an auto-increment key that
  orders rows of the same creation time. The receive state has no upper
  bound in the schema, because the engine defines the states.

- `000033_fee_input_split` stores the signed wallet split and its output
  assignments until the broadcaster reconciles it.

## Deep Docs

- [ARCHITECTURE.md](../ARCHITECTURE.md) — System-wide package map.
- [docs/postgres_isolation.md](../docs/postgres_isolation.md) — Isolation
  policy: read-only Postgres transactions run at `REPEATABLE READ` with
  `READ ONLY` (no `SIRead` predicate locks, never a 40001), writers stay
  `SERIALIZABLE`. Also holds the write-path snapshot-isolation audit and the
  inventory of partial unique indexes that any new `ON CONFLICT`
  target has to be checked against, along with the caveat that a conflict
  target can also miss a plain unique constraint declared inline in a
  `CREATE TABLE`.

## Bounded canonical activity reads

Finite embedded activity batches join event positions to current canonical
rows. A captured ceiling bounds replay; the host persists explicit NextCursor
and deduplicates by canonical identity. Capturing a cursor does not reconcile
sources. Both direct SDK callbacks join shutdown before releasing the store.
See [finite activity reads](../docs/canonical-activity-batches.md).

## Bounded warm maintenance

The host maintenance window first pumps native durable round work, then
samples current-tip expiry for at most 64 persisted VTXO IDs. It drives existing
owners outside the manager turn and retains a finite keyset cursor across
windows. A failed or foreground-only first pump still permits the bounded scan
while the host context is live. It shares
the receipt controller's mode lease, cancellation fence and final-access join.
It performs no startup repair and produces no payment proof. See
[background windows](../docs/mobile-receipt-window.md).

## Asset vHTLC recovery persistence

Migration `000036_vhtlc_recovery_assets` adds nullable `taproot_asset_root`
(32-byte `BLOB`), `taproot_asset_ref` (1..512-byte `TEXT`), and
`taproot_asset_amount` (8-byte big-endian `BLOB` for full `uint64` range)
columns to `vhtlc_recovery_jobs` with `CHECK` constraints enforcing the
all-or-none triple and byte lengths. `VHTLCRecoveryStoreDB` validates
completeness, rejects all-zero roots, canonicalizes `TaprootAssetRef` via
`tapsdk.ParseAssetRef`, and includes all three fields in `sameArmParameters`
idempotency checks.
