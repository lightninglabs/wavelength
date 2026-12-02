# sdk/wavewalletdk

## Purpose

Wallet-shaped SDK facade for host apps that want a small, stable Go API over
an embedded `waved` client daemon. `Start` boots the daemon in-process,
dials it over a private `bufconn` gRPC transport, and exposes typed methods
that mirror the seven core CLI verbs (create, unlock, send, recv, list,
balance, exit) plus supporting subscribe/deposit/status.

Wallet methods are gated behind the `wavewalletrpc` build tag (transitively
requires `swapruntime`): stub builds compile, but wallet methods return
`ErrWalletRPCUnavailable` synchronously.

## Key Types

For field-level detail, use `go doc github.com/lightninglabs/wavelength/sdk/wavewalletdk.<Symbol>`.

- `Client` — concurrency-safe wallet handle owning the embedded daemon
  lifecycle, the private `bufconn` gRPC connection, and the
  waverpc/wavewalletrpc/swapclientrpc clients. `Stop`/`Close` are
  idempotent aliases. `CloseContext` bounds a caller wait while this handle
  retains the single cleanup owner until actual completion.
- `Config` — embedded daemon + wallet facade config. Two usage modes:
  zero-value plus convenience fields (`DataDir`, `Network`,
  `ServerAddress`, …), or a caller-owned `DaemonConfig` plus only the
  convenience fields the host wants to override. Convenience booleans
  (`AllowMainnet`, `ServerInsecure`, `SwapServerInsecure`,
  `EagerRoundJoin`) are plain enable-only `bool`s — `true` forces the
  value, zero defers to `DaemonConfig` (no tri-state). To force a
  `false`, set `DaemonConfig` directly or use the matching `Option`.
- `DefaultConfig` — `Config` populated from `waved.DefaultConfig()`.
- `ExternalSeedWalletRequest` / `ExternalSeedWalletOpenResult` — 16 bytes of
  already-derived aezeed entropy with optional identity and recovery inputs,
  and the resulting identity and recovery counters. No mnemonic is returned.
- `Start(ctx, cfg, opts...)` — boots the embedded daemon, dials it,
  waits for gRPC readiness, and returns a ready `*Client`. The daemon
  lifetime is owned by wavewalletdk's `runCtx`, not the caller's `ctx`, so
  a tight startup deadline cancels dialing only.
- `StartExternalSeedWallet(ctx, cfg, req, opts...)` /
  `StartExternalSeedWalletWithContexts(startCtx, openCtx, cfg, req, opts...)`
  — starts at an explicit `Config.DataDir`, imports or unlocks the wallet, and
  returns the ready client and open result. The two-context form separates the
  daemon boot deadline from wallet opening and recovery.
- `Connect(ctx, ConnectConfig)` — dials an already-running external
  daemon instead of embedding one. `ConnectConfig.Transport` selects
  `TransportGRPC` (default) or `TransportREST`; `Insecure`,
  `TLSCertPath`, and `MacaroonPath` configure auth. `Client.Stop`/
  `Close` on a `Connect`-built client releases only the transport, not
  a daemon runtime.
- `Option` — functional option accepted as variadic trailing args.
  Options apply **after** the `Config`/`DaemonConfig` merge and after
  `configureSwapRuntime` / `configureWalletRPC`, so they can override
  values seeded by `waved.DefaultConfig` or carried on a caller-owned
  `DaemonConfig`. Current options: `WithEagerRoundJoinDisabled()` forces
  `daemonCfg.EagerRoundJoin = false`, and
  `WithMaxPaymentCLTVDisabled()` forces `daemonCfg.MaxPaymentCLTV = 0`.
  Both exist because the matching `Config` fields are enable-only.
- DTOs (wrapper-owned, isolated from proto enums): `Info` / `ServerInfo`
  (including the advisory free-refresh window), `Balance`,
  `CreateWalletResult`, `UnlockWalletResult`, `ReceiveRequest`/`Result`
  (returns invoice + initial `Entry`), the two-step send DTOs
  `PrepareSendRequest`/`PrepareSendResult` and
  `SendPreparedRequest`/`SendResult` (`PrepareSend` quotes and returns a
  single-use `SendIntentID`; `SendPrepared` dispatches it and returns
  `Entry` + `ActualAmountSat`, which equals the requested amount for a
  bounded send and the swept total for sweep-all; invoice credit and new
  credit top-ups are independently opt-in through zero-default caps),
  `DepositRequest`/`Result` (boarding
  address + initial `Entry`), `ListRequest`, `ListResult` (tagged union
  on `View`, populates one of `Activity`/`VTXOs`/`Onchain`),
  `ActivityList`, `VTXOInventory`, `OnchainHistory`, `Entry`
  (optional `Progress *EntryProgress` and `Request *EntryRequest`
  sub-objects, both nil when absent; `Request` is a `Type`-tagged
  union over lightning/onchain/ark), `WalletVTXO`, `OnchainTx`.
- `ExitRequest` / `ExitResult` / `ExitStatusRequest` /
  `ExitStatusResult` / `ExitJobStatus` — exit DTOs. `ExitRequest`
  carries the target outpoint plus an optional on-chain `Destination`
  for cooperative leave; when omitted, the daemon generates an
  internal backing-wallet address. The SDK delegates exit policy to
  `wavewalletrpc.Exit`, which queues cooperative leave by default and
  starts unilateral unroll only when `ForceUnrollAck` carries the
  daemon's exact acknowledgement string. `Destination` and
  `ForceUnrollAck` are mutually exclusive. `ExitResult.Cooperative`
  reports the path taken; `QueuedOutpoints` echoes cooperative
  selection; `Created`/`ActorID` describe a forced unilateral job.
  `CooperativeError` and `ExitPathUnilateralFallback` are retained for
  source compatibility with the old fallback result shape but are not
  populated by current behavior. Status strings are the wrapper-owned
  lowercase set
  (`pending`/`materializing`/`csv_pending`/`sweeping`/`completed`/`failed`/`unspecified`).
- `ExitBatchRequest` / `ExitBatchResult` — one cooperative request for exact
  `Outpoints` and a common optional `Destination`. Ordered `Results` preserve
  each input's `Outpoint`, `Outcome` (`accepted` / `failed` / `unknown`) and
  `Error`. `Destination` in the result is the actual common address. There is
  no retry, unilateral fallback, or all-or-nothing guarantee. Unknown results
  and transport errors require reconciliation before a new submission.
- `GetExitPlanRequest`/`Result`, `ExitPlanEntry` — previews backing-wallet
  funding needed before `Exit` can start, per outpoint and aggregated.
  `ExitPlanEntry.RoundCommitment` names the cooperative round holding the
  VTXO (empty when none). It is **advisory, not an error**: the entry is
  still fully priced and the manual exit still performs it, so the funding
  figures stay the ones a recovery needs. `Err` is reserved for entries that
  could not be answered at all.
- `ExitInfeasibilityReason` — string enum mirroring `unroll`'s reasons.
  `ExitInfeasibilityReasonRoundCommitted` (`"round_committed"`) is the only
  value not produced by the funding assessment; it accompanies a non-empty
  `RoundCommitment`.
- `ExitSummaryRequest`/`Result`, `ExitSummaryEntry` — wallet-wide
  portfolio of in-progress (non-terminal) exits plus aggregate totals.
- `SweepWalletRequest`/`Result`, `WalletSweepInput` — preview or
  broadcast a full backing-wallet sweep to one destination address.
- `CreditPreview`, `SendRail`, `SendQuoteStatus` — embedded in
  `PrepareSendResult`; describe whether a prepared send will draw on
  sat-native server credits and how complete the prepare-time quote is.
- Asset types and methods (`assets.go`) — `NewAssetFundingAddress`,
  `ListOwnedAssets`, `DepositAsset`, `ListAssetDeposits` and
  `BoardAssetDeposit` wrap the daemon's asset RPCs with wrapper-owned DTOs
  (`AssetFundingAddress`, `OwnedAsset`, `AssetDeposit`). They call
  `waverpc` directly, so they do not depend on the `wavewalletrpc` tag.
  Asset amounts are `AssetUnits`, which encode as decimal strings in JSON,
  since they can exceed the largest integer JavaScript reads exactly from a
  JSON number. `OwnedAsset` and a confirmed `AssetReceive` carry the `Name`
  and the `DecimalDisplay` that the issuance declares, for showing units.
  `AssetDeposit.ClaimTxid` and `Claimed` report a deposit claimed back to
  the asset backend's wallet, which does not board.
  `Config.AssetsEnabled` turns on Taproot Assets in the daemon and
  `Config.AssetGroupKeys` lists the groups it trusts; zero values keep the
  daemon configuration.
  `NewAssetAddress`, `ListAssetAddresses`, `ListAssetReceives` and
  `SyncAssetReceives` receive at a Taproot Asset address (`AssetAddress`,
  `AssetReceive`). The wallet has one address per asset, which a sender pays
  any number of times. `Config.AssetCourierAddr` names the proof courier of
  those addresses and `Config.AssetCourierEndpoints` the couriers reached at
  another host or with their own TLS certificate; the daemon names no
  courier by default, and a browser host receives at no address.
  `EstimateAssetSend`, `SendAsset` and `ListAssetSends` pay a Taproot Asset
  address (`AssetSendEstimate`, `AssetSend`). `SendAsset` takes a
  `RequestID`, and a retry with the same ID returns the first send. The
  backing wallet pays for the anchor transaction; an estimate for a wallet
  that holds too little reports the shortfall and an address to fund. A
  browser host pays no address.
- `ErrWalletRPCUnavailable` — sentinel returned by every wallet method
  on builds without the `wavewalletrpc` tag.
- `ErrSwapRuntimeUnavailable` — back-compat alias for
  `ErrWalletRPCUnavailable`.

## RPC Methods (host-facing API)

| Method | Description |
|--------|-------------|
| `GetInfo` | Daemon readiness snapshot (version, network, identity, wallet/server readiness). |
| `CreateWallet` | Create or import the embedded wallet (auto-generates seed when mnemonic empty); proxies waverpc. |
| `UnlockWallet` | Unlock an existing wallet; proxies waverpc. |
| `Balance` | Flat balance (`confirmed_sat`, `pending_in_sat`, `pending_out_sat`). |
| `Deposit` | Allocate a fresh boarding address (`recv --onchain` from CLI). |
| `Receive` | Open a Lightning invoice receive (`recv --offchain`). Returns `{Invoice, Entry}`. |
| `PrepareSend` | Validate + quote an outbound payment; returns a single-use `SendIntentID`. |
| `SendPrepared` | Dispatch a prepared send (consumes `SendIntentID`). Returns `{Entry, ActualAmountSat}`. |
| `List` | Unified history view (Activity / VTXOs / Onchain) as a tagged-union `ListResult`. |
| `Exit` | Trigger cooperative leave or unilateral unroll for a VTXO. |
| `ExitBatch` | Submit an exact cooperative selection once and preserve every input outcome. |
| `ExitStatus` | Query the phase of an exit job. |
| `ExitSummary` | Wallet-wide portfolio of in-progress exits plus aggregate totals. |
| `GetExitPlan` | Preview backing-wallet funding needed before `Exit` can start. |
| `SweepWallet` | Preview or broadcast a full backing-wallet sweep. |
| `Status` | Wallet readiness, balance, pending-entry count. |
| `Subscribe` | Stream wallet activity (`Entry`) updates. |
| `Stop` / `Close` | Shut down the embedded daemon, or release the transport for a `Connect`-built client. |
| `Wait` | Single shared channel yielding the daemon's terminal run error. |
| `GRPCConn` / `ArkRPC` / `SwapRPC` / `WalletRPC` / `BtcwalletRPC` / `BtcwalletVersionRPC` | Escape hatches to the underlying private gRPC conn and raw clients. |

## Relationships

- **Depends on**: `waved` (embedded daemon runtime), `waverpc`
  (wallet, balance, info, address RPCs + direct paths for
  `CreateWallet`/`UnlockWallet`), `rpc/wavewalletrpc` (unified wallet API
  the seven verbs target), `rpc/swapclientrpc` (raw-swap escape hatch),
  `rpc/restclient` (REST transport for `Connect`), `rpcauth` (macaroon /
  TLS-cert helpers for `Connect`), `swapclientserver` (registered as
  daemon-side swap subserver in `swapruntime` builds), `swapwallet`
  (daemon-side wavewalletrpc subserver in `wavewalletrpc` builds),
  `google.golang.org/grpc/test/bufconn`.
- **Depended on by**: host Go apps directly, and `sdk/wavewalletdk/mobile`
  (gomobile bridge consumed by `cmd/wavewalletdk-wasm` and React
  Native/mobile hosts).
- **Sends** → `waved` (in-process via bufconn): all daemon RPCs are
  routed across the private gRPC connection, not the daemon's public
  listener.
- **Receives** ← host application calls. wavewalletdk registers no RPC
  handlers; it only consumes them.

## Invariants

- `Client` is safe for concurrent use.
- Daemon lifetime is owned by wavewalletdk's `runCtx`, not the caller's
  `Start` ctx. A startup deadline cancels dialing, not the daemon.
  `Stop`/`Close` is the only correct termination path (the
  `//nolint:contextcheck` on `Start` guards this).
- `Start` blocks until either gRPC reports `Ready`, the daemon exits
  early with an error, or the caller's startup `ctx` cancels.
- `Config.MaxPaymentCLTV` is the embedded/mobile convenience override for the
  daemon's automatic-refresh payment reserve. Zero preserves a caller-owned
  daemon value and the swap-enabled 480-block default. To force an explicit
  zero, pass `wavewalletdk.WithMaxPaymentCLTVDisabled()` to `Start`; the mobile
  JSON adapter does this when `max_payment_cltv` is present with value zero.
- A caller-supplied `DaemonConfig` is deep-copied via
  `cloneDaemonConfig` before mutation (`RPC.Listener` is replaced;
  `RPCServiceRegistrars` may be appended). New reference-typed fields
  added to `waved.Config` require matching clone logic.
- `Config.EagerRoundJoin` flips the embedded daemon's flag so
  confirmed deposits and cooperative-leave intents auto-trigger a
  round join without the host chasing the FSM forward. The
  wavewalletrpc-tagged embedded build already defaults this to `true`
  via `waved.DefaultConfig` (see `waved/config_wavewalletrpc.go`), so
  leaving the convenience field zero is correct for nearly every
  host. To force eager round-join OFF, pass
  `wavewalletdk.WithEagerRoundJoinDisabled()` to `Start`; it applies
  after the convenience merge and `configureWalletRPC` so the
  disable wins over the build-tag default and any `DaemonConfig`
  value.
- Secret-bearing slices (`SeedEntropy`, `SeedPassphrase`, `WalletPassword`,
  `Mnemonic`) are cloned at the SDK boundary via `bytes.Clone` /
  `append` before being handed to the RPC layer, so host apps can zero
  their copies on return without racing the marshaller.
- External-seed startup leaves `Start` unchanged. It accepts only `lwwallet` or
  `btcwallet`, requires the final `Config.DataDir`, and assigns no derivation,
  account, or directory semantics to the entropy.
- The client is published only after wallet-dependent actors and mailbox
  ingress start. Earlier failure stops the new daemon. Optional recovery runs
  only after identity verification and may retry a partial scan.
- Wallet methods fail with `ErrWalletRPCUnavailable` synchronously at
  the wrapper boundary on builds without the `wavewalletrpc` tag, before
  any RPC is attempted. `ErrSwapRuntimeUnavailable` is an alias for
  source-level compatibility with older swap-only callers.
- `Entry.Kind`/`Entry.Status` / `Entry.Progress.Phase` /
  `Entry.Request.Type` / `ListResult.View` / `WalletVTXO.Status` /
  `OnchainTx.Kind` / `ExitJobStatus` are wrapper-owned lowercase
  strings (not proto enums). Projection lives in `convert.go`,
  intentionally decoupled from proto enum renumbering.
- `ListResult` is a discriminated union: read the variant named by
  `View` and treat the others as `nil`. Exhaustiveness is not
  enforced at compile time — switch on `View` rather than chaining
  nil checks.
- `Entry.Progress` and `Entry.Request` are optional pointers: both are
  `nil` when the daemon supplied no progress hint / persisted no
  request, so nil-check before dereferencing. `Entry.Request` is a
  discriminated union — read the variant named by `Type`
  (`lightning`/`onchain`/`ark`) and treat the other fields as zero,
  the same idiom as `ListResult.View`.
- `Wait()` is single-reader: same shared channel on every call. The
  channel delivers the daemon's terminal run error then closes; a
  closed channel reads as the zero error indefinitely.
- `Subscribe` returns an unbuffered updates channel so a slow consumer
  applies backpressure end-to-end; the errs channel is cap-1 for a
  single terminal error.
- New options should follow the "apply after merge" placement so
  override semantics stay consistent.

## Deep Docs

- [docs/wavewalletdk_integration.md](../../docs/wavewalletdk_integration.md) —
  Integration flow, startup/config examples, swap accounting, host
  wrapper guidance.
- [docs/sdk_layered_architecture.md](../../docs/sdk_layered_architecture.md)
  — Layering rationale; wavewalletdk sits one layer above `sdk/ark` for
  wallet-shaped hosts.
- [sdk/ark/CLAUDE.md](../ark/CLAUDE.md) — Lower-level Ark SDK facade.
- [sdk/swaps/CLAUDE.md](../swaps/CLAUDE.md) — Swap FSM and durable
  session semantics. Reach the underlying swap RPC client via
  `Client.SwapRPC()` when needed.
- [swapwallet/CLAUDE.md](../../swapwallet/CLAUDE.md) — Daemon-side
  wavewalletrpc subserver.
- [swapclientserver/CLAUDE.md](../../swapclientserver/CLAUDE.md) —
  Daemon-side swap subserver (`-tags swapruntime`).
- [ARCHITECTURE.md](../../ARCHITECTURE.md) — System-wide package map.

## Notification source registration

`SetNotificationSubscription` accepts `NotificationSourceOperator` (also the
empty default) or `NotificationSourceSwapServer`. Each configured source needs
its own fresh signed registration. `Config.SwapNotificationIssuer` pins the
swap source identity. Unknown selectors reject before signing; remote handles
have no local signer. See [notification sources](../../docs/notification-sources.md).

## Shutdown ownership

A Close/Stop timeout does not release an embedded daemon. Retain the handle and
re-wait CloseContext before reopening its data directory. Direct notification,
recovery and readiness callbacks share one admission gate: Close cancels their
contexts and joins their final access before daemon cleanup. Unpublished startup
failure also joins cleanup before returning. This proves SDK handle ownership;
it does not assert that all daemon actors are suspend-safe. See
[shutdown ownership](../../docs/sdk-shutdown-ownership.md).

## Bounded canonical activity reads

Finite embedded activity batches join event positions to current canonical
rows. A captured ceiling bounds replay; the host persists explicit NextCursor
and deduplicates by canonical identity. Capturing a cursor does not reconcile
sources. Both direct SDK callbacks join shutdown before releasing the store.
See [finite activity reads](../../docs/canonical-activity-batches.md).

## Enrolled invoice receipts

Receive returns a typed local ReceiptReference. ReadLightningReceipts checks
at most 64 explicitly enrolled sources under direct-call shutdown ownership.
Only agreeing committed source/canonical completion permits presentation.
See [receipt sources](../../docs/lightning-receipt-source.md).

## Warm receipt windows

Host mode transitions retain the daemon and join ingress ownership. Restricted
pumps validate full batches before waiter delivery; request provenance comes
from send-time registration. Targeted resume only re-arms existing receives.
See [warm invoice recovery](../../docs/mobile-receipt-window.md).

## Bounded warm maintenance

The host maintenance window first pumps native durable round work, then
samples current-tip expiry for at most 64 persisted VTXO IDs. It drives existing
owners outside the manager turn and retains a finite keyset cursor across
windows. A failed or foreground-only first pump still permits the bounded scan
while the host context is live. It shares
the receipt controller's mode lease, cancellation fence and final-access join.
It performs no startup repair and produces no payment proof. See
[background windows](../../docs/mobile-receipt-window.md).

## Single-batch host intake

`ProcessNext(ctx, id)` uses the same durable-runtime and mode-ownership gate as
receipt windows, but performs one restricted batch without receipt lookup,
maintenance or polling sleeps. Hosts pause foreground ingress, serialize
state-creating calls, pass unique IDs and use `CancelReceiptWindow(id)` for
early expiry. A successful nonempty result proves recoverable handoff and its
remote ACK. It does not prove domain completion, awaiting-peer or safe
suspension. See [ingress ownership](../../docs/sdk-wake-ingress-architecture.md).

See [single-batch host intake](../../docs/sdk-process-next.md) for the API contract.

## Targeted background work

`RunWorkWindow` accepts a unique window ID and 0..64 trusted local receive
references. It shares native ownership, cancellation and final-access joins.
The first restricted pump precedes one targeted re-arm per distinct reference,
even if intake requires foreground. It never reads receipts, starts pays or
returns presentation proof. Zero references is ordinary maintenance. Hosts own
selected-wallet enrollment independently of optional banners. See the existing
background-window guide for legacy-reference and device acceptance limits.

## Invoice inspection

`DecodeInvoice` validates BOLT11 locally against an explicit network without a
running wallet. `InvoiceDetails.AmountSat == nil` denotes an amountless invoice;
invalid and expired invoices return errors. `PrepareSendRequest.AmountSat`
supplies the chosen whole-satoshi amount for such invoices. See
[amountless invoices](../../docs/amountless-invoices.md).
