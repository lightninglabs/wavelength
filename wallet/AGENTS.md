# wallet

## Purpose

Manages on-chain boarding addresses (2-of-2 multisig with operator + CSV
timeout), monitors for confirmed boarding UTXOs, composes cooperative
intent packages, and gates round registration through the VTXO manager
admission APIs. The wallet actor owns VTXO selection and locking for
refresh, leave, OOR spend, and directed send flows.

## Key Types

- `Ark` — Main actor managing boarding addresses, UTXO enumeration, confirmation polling, boarding sweeps, admission forwarding, and VTXO selection/locking. Holds a `ledgerSink` field (`fn.Option[ledger.Sink]`) used by wallet UTXO and boarding-sweep paths to Tell accounting messages to the ledger actor.
- `NewArk` — Constructor; takes the `ledgerSink` as a **required** argument (`fn.Option[ledger.Sink]`) rather than a setter, so every call site is forced to make an explicit emission choice. Production passes `fn.Some(ledger.NewSink(actorSystem))`; harnesses and unit tests that do not register a ledger actor pass `fn.None[ledger.Sink]()`.
- `emitUTXOCreated(ctx, utxo, blockHeight, classification) error` — Internal helper that null-safely builds a `ledger.UTXOCreatedMsg` from a wallet `Utxo` and Tells it to `ledgerSink`. Negative block heights clamp to `0` rather than wrapping under a direct `uint32` cast; nil `utxo` and `fn.None` sink are silent no-ops. A refused enqueue is **returned**, not logged: `processUtxo` runs this inside `InsertBoardingIntents`'s transaction so the deposit leg and the intent row commit together.
- `LockID` — Type alias for `walletcore.LockID`, a `[32]byte` caller-scoped output lease identifier used to associate leased UTXOs with a specific subsystem (`txconfirmLockID` in `txconfirm`, etc.).
- `OutputLeaser` — Type alias for `walletcore.OutputLeaser`: `LeaseOutput(ctx, lockID, outpoint, expiry)` and `ReleaseOutput(ctx, lockID, outpoint)`. Implemented by all three `BoardingBackend` implementations (`btcwbackend`, `lndbackend`, `lwwallet`) to coordinate cross-subsystem UTXO reservation.
- `BoardingBackend` — Interface for wallet integration (key derivation, taproot import, ListUnspent). `GetTransaction` returns `*TxInfo` (containing tx, block hash, and block height).
- `TxInfo` — Struct wrapping a confirmed transaction with its block hash and block height. Returned by `BoardingBackend.GetTransaction`.
- `BoardingStore` — Interface for persisting boarding addresses and intents.
- `VTXOReader` — Read-only interface for loading VTXO descriptors by outpoint. Wallet uses this to build intent packages without importing `vtxo` directly.
- `VTXODescriptor` — Wallet-level VTXO descriptor (outpoint, amount, pkscript, tree, expiry, plus optional `TaprootAssetRoot`/`TaprootAssetRef`/`TaprootAssetAmount` and `IsAsset()`). Avoids direct dependency on `vtxo.Descriptor`.
- `SelectedVTXO` — Describes a VTXO selected and locked for use as a transfer input (outpoint, amount, pkscript). Breaks the vtxo → round → wallet import cycle.
- `CreateBoardingAddressRequest` / `CreateBoardingAddressResponse` — Ask-request for deriving new address.
- `BlockEpochNotification` — Tell-message from chain source triggering UTXO polling.
- `BoardingUtxoConfirmedEvent` — Tell-message sent when a VTXO confirms.
- `BoardRequest` / `BoardResponse` — Ask-request from RPC to trigger boarding flow.
- `GetBoardingBalanceResponse` — Balance breakdown with fields: `Balance` (confirmed), `UtxoCount`, `UnconfirmedBalance` (zero-conf), `UnconfirmedUtxoCount`, `AdoptedBalance` (accepted into round, VTXOs not yet live), `PendingSweepBalance`, `SweepPendingCount`.
- `RefreshVTXOsRequest` — Ask-request to select wallet-owned VTXOs for refresh
  (`TargetOutpoints`, `ForceRefresh`) and compose the intent package; the
  server is the fee authority at seal time (#270), so no per-input fee is
  pre-quoted on this path.
- `CustomRefreshInput` / `CustomRefreshOutput` / `RefreshCustomVTXOsRequest` /
  `DropCustomRefreshVTXOsRequest` — Custom-policy refresh path for
  caller-supplied VTXOs outside the wallet's live coin set (e.g. vHTLC
  contract outputs). The wallet does not select these from live balance; it
  validates the input/output pairing and activates temporary `PendingForfeit`
  signer actors on the VTXO manager (`ActivateCustomForfeitInputsRequest`) so
  the later connector-bound forfeit can be locally signed.
  `CustomRefreshOutput.FixedAmount` pins the replacement value exactly so a
  contract output (e.g. a vHTLC) can't have its amount shrunk to pay round
  fees. `DropCustomRefreshVTXOsRequest` releases the temporary signer actors
  when round registration never starts.
- `SelectAndLockVTXOsRequest` — Ask-request to select and lock VTXOs for OOR spend. `MinChangeAmount`, when positive, asks selection to avoid a non-zero residual below that amount (exact spends still valid).
- `SelectAndLockAssetVTXOsRequest` / `SelectedAssetVTXO` /
  `SelectAndLockAssetVTXOsResponse` — Ask-request forwarding to the VTXO
  manager's `SelectAndReserveAssetSpendRequest` to select and reserve live
  asset VTXOs matching one canonical `AssetRef` (or exact `Outpoints` for
  stored custom-input spends) for an OOR asset send.
- `LeaveVTXOsRequest` — Ask-request to select VTXOs for cooperative leave. Carries a singular `DestOutput *wire.TxOut` plus a per-outpoint `DestOutputs map[wire.OutPoint]*wire.TxOut` override map; the handler picks `DestOutputs[op]` when set and falls back to `DestOutput`. Per-input operator fees are no longer pre-quoted on the client — under the #270 seal-time fee handshake the server stamps the residual onto the IsChange=true leave output at seal time, so the wallet ships the full forfeited amount on each leave output.
- `CompleteSpendVTXOsRequest` — Tell-message to finalize spend and release locks.
- `UnlockVTXOsRequest` — Tell-message to release locked VTXOs on failure.
- `SendRecipient` — Describes a single directed send destination (pkscript, amount, recipient client key).
- `SendVTXOsRequest` / `SendVTXOsResponse` — Ask-request for in-round directed sends. Validates each recipient amount is within `(0, MaxSatoshi]` and that the running total never overflows `int64`, atomically selects and reserves VTXOs via `SelectAndReserveForfeitRequest`, builds forfeit + recipient VTXO intents, and registers with the round actor. Supports dry-run mode for previewing coin selection without committing. Reserved VTXOs are released via a deferred cleanup that uses `context.WithoutCancel` so cleanup survives caller disconnect; on success, a `committed` flag is set to skip the release.
- `SendOnChainRequest` — Ask-request to plan and submit an atomic on-chain payment from VTXOs. Supports two modes: bounded send (`TargetAmountSat` > 0, empty `SweepOutpoints`) and sweep-all (`SweepOutpoints` non-empty). Bounded mode selects VTXOs with headroom for `OperatorFee + DustLimit` and creates a change VTXO. Sweep-all drains the exact outpoints to the destination with no change. Supports `DryRun` mode.
- `SendOnChainResponse` — Response to `SendOnChainRequest`: `Status`
  (Submitted/Preview), `IntentID` (`PendingIntentID`, a deterministic hash of
  the consumed outpoints; zero on dry-run), `ActualAmountSat`,
  `SelectedOutpoints`, `TotalSelected`, `ChangeAmount`.
- `boardingClamp` / `clampBoardingAmount` — Applies the operator's advertised
  `MaxVTXOAmount`/`MaxUserBalance` terms to a confirmed boarding balance
  before boarding: clips the boarded amount to remaining cap headroom, splits
  it into `[floor, maxVTXO]`-sized VTXO outputs, and routes the clipped
  remainder to a change leave output (or, when no even split is possible,
  a sub-dust remainder to miner fee via `DustToFee`). Errors:
  `ErrBoardingCapReached`, `ErrBoardAmountBelowFloor`,
  `ErrTooManyBoardOutputs` (per-VTXO maximum would require more than
  `maxBoardOutputs` pieces), `ErrMaxVTXOBelowFloor`.
- `WithFetchOperatorTerms` — `ArkOption` wiring the closure `handleBoard` uses
  to fetch operator terms and clamp boarding via `applyBoardingLimits`; nil
  (default) preserves unbounded boarding.
- `WithMetricsSink` — `ArkOption` wiring an optional `metrics.Sink` so the
  boarding-sweep watcher reports terminal sweep failures via
  `waved_background_task_errors_total`; a no-op when omitted.
- `SendOnChainStatus` — Terminal outcome enum: `SendOnChainStatusSubmitted` (intent queued for next round), `SendOnChainStatusPreview` (dry-run preview, no commitment).
- `GetConfirmedBoardingIntentsRequest` / `GetConfirmedBoardingIntentsResponse` — Ask-request to retrieve currently confirmed boarding intents (used by the RPC/CLI layer to report boarding balance with policy metadata).
- `VTXODescriptor.EffectivePolicyTemplate` — Decodes the serialized `PolicyTemplate` field on the wallet-level VTXO descriptor using `lib/arkscript`.

## Relationships

- **Depends on**: `baselib/actor` (actor system), `chainsource` (block epoch notifications), `lib/actormsg` (VTXO manager / round admission types, incl. custom-forfeit activation), `lib/arkscript` (custom-refresh spend paths), `lib/types` (`Ancestry`, `LeaveRequest`, `OperatorTerms`), `lib/tx/arktx` (tx version constant), `walletcore` (`LockID`/`OutputLeaser` aliases, `Utxo`), `txconfirm` (boarding-sweep confirmation tracking), `ledger` (`Sink` alias for emission + `UTXOCreatedMsg` / `ClassificationDeposit` constants), `metrics` (optional background-task-error sink).
- **Depended on by**: `round` (boarding intents, types: `BoardingAddress`, `SelectedVTXO`), `db` (persistence), `waved` (wiring).
- **Sends**:
  - → `round` (via registered notifier): `BoardingUtxoConfirmedEvent`
  - → `round` (via `lib/actormsg`): `TriggerBoardMsg` (VTXO amounts for
    boarding, the named `Outpoints` this trigger covers, and an optional
    `Change` leave when operator limits clip the confirmed balance),
    `RegisterIntentMsg` (pre-composed cooperative intents with
    forfeits + VTXOs/leaves); `TriggerRegistration=true` for directed sends
    so the round FSM advances from `PendingRoundAssembly` immediately,
    `false` for refresh/leave batching
  - → `vtxo` manager (via `lib/actormsg`): `SelectAndReserveSpendRequest`, `ReleaseSpendRequest`, `CompleteSpendRequest`, `ReserveForfeitRequest`, `ReleaseForfeitRequest`, `SelectAndReserveForfeitRequest`, `ActivateCustomForfeitInputsRequest`, `DropCustomForfeitInputsRequest` (custom refresh signer activation/teardown)
  - → `ledger` actor (via `ledger.Sink` Tell, when `fn.Some`): `UTXOCreatedMsg` on every processed confirmed wallet UTXO, tagged `ClassificationDeposit`. `handleUTXOCreated` expands this into both a `wallet_utxo_log` audit row AND a double-entry deposit leg (debit `wallet_balance`, credit `opening_balance`). `processUtxo` enqueues it from inside `BoardingStore.InsertBoardingIntents`'s transaction, so a refused enqueue rolls the intent back and leaves the UTXO out of `seenUtxos` for the next tip tick — the deposit leg is the only producer of that UTXO's `wallet_balance` debit, while the later boarding leg credits `wallet_balance` unconditionally. Finalized boarding sweeps emit a single `BoardingSweepConfirmedMsg` (txid, chain cost, per-input list, destination) that the ledger expands into the fee, per-input, and destination clearing legs inside one Commit, so `wallet_clearing` is updated atomically. `commitFinalizedSweep` enqueues that message from inside `BoardingSweepStore.FinalizeBoardingSweepInputs`'s transaction, so a refused enqueue rolls the input reconcile back and the next start re-drives the sweep instead of overstating `wallet_balance`.
  - → `round` (via `lib/types.VTXORequest.Origin`): wallet intent composition tags each locally-owned VTXO output with a `VTXOOrigin` classifier so the round actor's downstream ledger emission dispatches to the correct `Source`. Refresh outputs and directed-send self-change get `VTXOOriginRoundRefresh`; boarding-path tagging lives in `round.handleTriggerBoard` (`VTXOOriginRoundBoarding`).
- **Receives**:
  - ← `chainsource`: `BlockEpochNotification` (triggers UTXO polling)
  - ← `round`: `RegisterConfirmationNotifierRequest`, `UnregisterConfirmationNotifierRequest`
  - ← API: `CreateBoardingAddressRequest`, `GetActiveBoardingAddressesRequest`, `GetBoardingBalanceRequest`, `GetConfirmedBoardingIntentsRequest`, `RefreshVTXOsRequest`, `RefreshCustomVTXOsRequest`, `DropCustomRefreshVTXOsRequest`, `SelectAndLockVTXOsRequest`, `LeaveVTXOsRequest`, `BoardRequest`, `CompleteSpendVTXOsRequest`, `UnlockVTXOsRequest`, `SendVTXOsRequest`, `SendOnChainRequest`

## Invariants

- UTXO confirmation requires `MinBoardingConfs` (1) on-chain confirmations.
- `ListUnspent` runs at most once per tip-tick, against the latest known chain tip. The first scan of a tip marks it processed and kicks the boarding-sweep resume. Because a backend can lag the block epoch, the scan alone repeats at the same tip on the ticks in `tipRescanTicks` (1, 3, 7 and 15). A UTXO that surfaces later is found at the next tip. A scan can cost one network request per watched address, so keep the schedule short.
- Notifier registration captures `minConf` parameter per actor; different actors can require different confirmation depths.
- Cooperative admission (refresh/leave) must reserve forfeit inputs through the VTXO manager before sending `RegisterIntentMsg` to the round actor. For asset VTXO refreshes (`handleRefreshVTXOs`), the wallet parses and canonicalizes `TaprootAssetRef` (`tapsdk.ParseAssetRef`), builds a composed BIP-322 `AuthSpend` (`arkscript.ComposedBoardingExitSpend` verified against `vtxo.PkScript`) with `IsCustom: false`, tags each replacement `VTXORequest` with `RefreshSourceOutpoint`, marks asset replacements `FixedAmount: true`, rejects asset-only batches before reserving unless `RefreshVTXOsRequest.AllowFreeAssetOnly` is set by a caller that verified every selected VTXO is inside the operator's free refresh window (round fees otherwise require a plain Bitcoin VTXO), and splits `ReserveForfeitRequest` into separate plain-BTC (`AllowAssetTransition: false`) and asset (`AllowAssetTransition: true`) reservations with detached `context.WithoutCancel` rollback on partial or intent-registration failure. `handleRefreshCustomVTXOs` marks custom forfeits `IsCustom: true`.
- `WithEagerRoundJoin(true)` opts the wallet into "drive round-joining without a second RPC" semantics. Two sites change: `handleBlockEpoch` inline-calls `handleBoard` after a scan finds at least one new boarding UTXO (one `TriggerBoardMsg` per scan, not per UTXO), and `handleLeaveVTXOs` forwards its `RegisterIntentMsg` with `TriggerRegistration=true` so the leave moves the round FSM out of `PendingRoundAssembly` immediately. Default off preserves the operator-driven batched semantics that `wavecli` and server hosts rely on; `sdk/wavewalletdk` flips it on via `waved.Config.EagerRoundJoin` for wallet-shaped SDK hosts.
- The deposit leg and the boarding intent are one durable fact. `seenUtxos`
  permanently suppresses re-detection of a processed outpoint, so a deposit
  leg dropped after the intent committed could never be re-emitted while the
  later boarding leg still credits `wallet_balance`. `processUtxo` therefore
  enqueues `UTXOCreatedMsg` inside `InsertBoardingIntents`'s transaction and
  only adds to `seenUtxos` once that transaction commits.
- Leave destinations are booked as foreign unless the `owned_wallet_scripts` registry says the daemon minted them. `destinationIsOwnWallet` fails closed on every path — no registry wired, an empty script, a lookup error, an unknown script — because a leave must not fail over an accounting flag and overstating ownership would understate what the client paid out.
- The boarding-limit change leave stays unflagged on purpose: it pays a boarding script whose later `UTXOCreatedMsg` deposit leg already books the return. `boardingChangeLeave` verifies the destination against the boarding-address registry and fails the board rather than silently losing that deposit leg if a refactor changes the destination.
- A boarding deposit reports facts, it does not judge them. `processUtxo` attaches the funding transaction's previous outpoints to the deposit's `UTXOCreatedMsg` and lets the ledger actor decide which of them it already credited; the wallet reads no audit rows and depends on no message ordering.
- The change credit for a partial spend of those proceeds is enqueued inside the same `InsertBoardingIntents` transaction as the deposit leg. A crash between them would leave the client understated with no producer left to correct it, since `seenUtxos` permanently suppresses re-detection.
- If round registration fails after successful admission, the wallet releases the forfeit reservation so VTXOs return to LiveState.
- Directed sends use `SelectAndReserveForfeitRequest` (cooperative forfeit path) rather than the OOR spend path. The wallet builds recipient VTXOs with the recipient's key as `OwnerKey` and derives a separate ephemeral `SigningKey` for MuSig2 tree construction.
- Local ownership of a round-produced VTXO is no longer tracked with a per-intent `IsOwner` flag. `types.VTXORequest` / `round.VTXOIntent` no longer carry `IsOwner`; at round confirmation time the round FSM asks a `round.OwnedScriptChecker` (backed in production by the OOR owned-receive-scripts store) which pkScripts to persist as local balance. The wallet's only job is to supply the correct `OwnerKey` per intent — local-origin owner keys keep their populated `KeyLocator` so `handleRegisterIntent` registers them via `OwnedScriptRegistrar`, while remote recipients carry a zero `KeyLocator` and are intentionally left unregistered.
- `handleSendVTXOs` uses a `defer`-based release rather than a `releaseAndFail` helper: any error path (including dry-run) falls through to the deferred release, and the `committed` flag is set only after the round actor accepts the intent. Context is preserved via `context.WithoutCancel` so cleanup is not dropped when the caller disconnects.
- `handleSendVTXOs` rejects pre-flight any directed send with multiple recipients and exactly-zero change residual under the #270 seal-time fee handshake. The server is the amount authority and absorbs the operator fee out of the designated `IsChange=true` slot; if there is no residual to absorb the fee against, the server has no slack to deduct fees without silently shifting them onto a recipient leg. The wallet refuses the request rather than letting the server pick the loser.
- `VTXOReader` / `VTXODescriptor` / `SelectedVTXO` break the vtxo → round → wallet import cycle by providing wallet-level types that don't reference `vtxo.Descriptor` directly.
- The wallet tracks, in memory, boarding outpoints already handed to the round
  actor via `TriggerBoardMsg` that have not yet left the confirmed set, and
  excludes them from later triggers. This keeps a second per-block trigger
  (fired when a new deposit confirms before an earlier boarding round adopts
  its input) from re-registering an already-in-flight outpoint under a fresh
  owner key, which previously produced a quote pkScript-echo mismatch and
  failed the round.
- `applyBoardingLimits`/`clampBoardingAmount` clip a confirmed boarding
  balance to the operator's `MaxVTXOAmount`/`MaxUserBalance` terms and, when
  clipped, mint a change leave output back to a fresh boarding script so the
  remainder re-confirms as a new boardable intent. A sub-floor leftover that
  cannot form an even `[floor, maxVTXO]` split is burned to miner fee
  (`DustToFee`) rather than minted as a dust VTXO.
- The round FSM's `IntentRequested` transition sums VTXO-request and
  leave-output values together and hard-fails only if that combined total
  is zero; an individual leave output (e.g. an `IsChange=true` slot the
  server re-stamps at seal time under the #270 fee handshake) may itself
  be zero-value as long as the intent's combined total is not.
- Per-subsystem logging via `build.LoggerFromContext` (no global mutable loggers).

## Deep Docs

- [ARCHITECTURE.md](../ARCHITECTURE.md) — System-wide package map.
