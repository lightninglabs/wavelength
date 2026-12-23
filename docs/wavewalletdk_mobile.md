# wavewalletdk on mobile (gomobile)
For the cooperative multi-input ABI, results and retry rules, see
[cooperative exit batches](cooperative-exit-batches.md).


`sdk/wavewalletdk/mobile` is a [gomobile](https://pkg.go.dev/golang.org/x/mobile/cmd/gomobile)-safe
facade over the wallet SDK. It lets an Android (Kotlin/Java) or iOS
(Swift/ObjC) host drive an embedded `waved` wallet **in-process** — no
separate daemon binary, no open socket — by reusing the private `bufconn` gRPC
transport that [`wavewalletdk.Start`](../sdk/wavewalletdk/embedded.go) already sets up.

The exported functions and browser global are low-level binding APIs. Host SDKs
should wrap them with typed lifecycle methods.

It borrows the *bytes-out* idea from `lightninglabs/falafel` and `lnd/mobile`
**without** the protoc generator or their callback interfaces, because the
`wavewalletdk` facade already owns the wiring and `wavewalletdk.Start` returns once gRPC
is serving (`lnd.Main` blocks forever, so lnd needs a callback — we do not).

## Why a separate package

`gomobile bind` only carries a narrow set of types across the FFI boundary:
signed ints, floats, `string`, `bool`, `[]byte`, and interfaces/structs whose
members are all of those. It cannot carry `context.Context`, channels, maps,
`uint*`, `time.Time`, slices other than `[]byte`, or tagged-union structs — all
of which appear throughout `wavewalletdk`'s public API. So `mobile` is a flat
translation layer; it never exposes the rich `wavewalletdk` types directly.

The package is gated behind three build tags — `mobile`, `wavewalletrpc`, and
`swapruntime` — so it only compiles into a `gomobile bind` output. An ordinary
`go build ./...` sees only the unconstrained `doc.go`.

## The payload contract (hybrid)

| Shape | Convention | Verbs |
|-------|-----------|-------|
| RPC verbs | **JSON `[]byte` in / out** (throwing) | `GetInfo`, `GenerateSeed`, `CreateWallet`, `UnlockWallet`, `OpenWalletFromPasskey`, `Balance`, `Deposit`, `Receive`, `PrepareSend`, `SendPrepared`, `List`, `Exit`, `ExitStatus`, `ExitSummary`, `GetExitPlan`, `Refresh`, `SweepWallet`, `Status`, `NewAssetBoardingAddress`, `ListAssetBoardingAddresses`, `SyncAssetDeposits`, `ListAssetDeposits`, `BoardAssetDeposit`, `ClaimAssetDeposit` |
| Lifecycle JSON | **JSON `[]byte` in / out** (throwing) | `StartExternalSeedWallet` |
| Streaming | **pull handle** `Subscription{ next() []byte; close() }` | `Subscribe` |
| Hot-path scalars | **plain `int64`/`bool`** | `ConfirmedBalanceSat`, `PendingInboundSat`, `WalletReady`, `IsRunning` |

There are **no host-implemented callback interfaces**. Unary verbs are ordinary
throwing calls; streaming is pull-based. The host owns its own threads — which
is where Kotlin coroutines / Swift `async` live anyway.

JSON (not protobuf) keeps hosts free of a protobuf runtime: decode with
`kotlinx.serialization` on Android or `Codable` on iOS.

Mind the field names. The verb DTOs in `sdk/wavewalletdk/types.go` carry **no**
`json:"…"` tags, so `encoding/json` uses the Go field names verbatim: the wire
keys are PascalCase (`Version`, `ConfirmedSat`, `AmountSat`, `IdentityPubKey`),
not snake_case. Host models must map those exact names (e.g. `@SerialName`
/ `CodingKeys`), or fields silently decode as zero. Two exceptions: the
`Start` config, a dedicated tagged struct (`config.go`) that is snake_case
(`data_dir`, `wallet_esplora_url`, …), and `OpenWalletFromPasskey`, whose
request is a small camelCase-tagged struct (`prfOutput`). Every other request
decodes into the matching `wavewalletdk.*Request` DTO, so it follows the
PascalCase rule. `Receive` additionally accepts `TimeoutSeconds`: zero or an
omitted field selects a 20-second default, and values above five minutes are
rejected. A binding-owned deadline or lifecycle cancellation returns an error
beginning `receive outcome uncertain; reconcile Activity before retrying`. It
does not prove that the receive session was not created. The host must reconcile
the authoritative Activity view and recover any matching invoice before
deliberately asking to create another one. Repeatable reads (`GetInfo`,
`Balance`, `List`, `ExitStatus`, `ExitSummary`, `GetExitPlan`, `Status`,
`AutomaticChannel`, and the scalar balance/readiness helpers) use a 10-second binding-owned deadline because
gomobile cannot carry a caller `context.Context`; these reads are safe for the
host to request again after timeout.

`StartExternalSeedWallet` is another explicit exception in the private binding
ABI. Its startup envelope is snake_case (`config`, `seed_entropy`,
`expected_identity_pubkey`, `recover_state`, and `recovery_window`). In JSON,
`seed_entropy` is standard base64 because the Go field is `[]byte`. The response
is the PascalCase `ExternalSeedWalletOpenResult`. Typed SDKs map their public
request types onto this wire shape.

## Ark channel operations

Set `"ark_channels_enabled": true` in the startup config (nested `config`
for `StartExternalSeedWallet`). Use `"wallet_type": "lwwallet"`. With
`host_driven_ingress`, which also needs `durable_round_runtime`, channels start
at the first `SetHostForeground(true)`;
see [channels in a mobile app](ark-channel-lifecycle.md#channels-in-a-mobile-app).
In WASM set both `server_transport` and
`swap_server_transport` to `"rest"` and use browser-trusted HTTPS endpoints
in production; the browser cannot pin PEM files. Keep the wallet running
while serving invoices.

The host sets this flag at wallet startup, not on an ordinary invoice.
Mobile and WASM both decode it into `wavewalletdk.Config.ArkChannelsEnabled`;
an embedded Go host may set that field directly. Omitted or false leaves
new channel operations disabled. Even with it set, only an explicit open or
the automatic channel setting creates a channel. Existing obligations in the same data directory restore
without opting in again.

**Embedded dependencies.** The daemon, mobile bindings and WASM wallet use
the same LND runtime even when new channel operations are disabled.
Wavelength pins both `github.com/lightningnetwork/lnd` and its separate
`kvdb` module to commit `788452b1193b` on
[`wavelength-chans`](https://github.com/lightningnetwork/lnd/tree/788452b1193b).
This revision builds on LND `v0.22.0-beta` and includes the channel runtime
changes. The matching `sqldb` module is `v1.1.3`.

When embedding Wavelength, remove any previous LND, KVDB and btcwallet
overrides. LND requires `kvdb v1.7.4`, which Go selects ahead of the channel
branch's pseudo-version. The branch adds the external SQL driver support
used by the wallet. Go ignores replacements in dependencies, so add the
same replacement to your application's main module. If you also use the
protobuf hex display fork, update it to `v1.36.11-hex-display` for LND's
`proto.CloneOf` calls.

```sh
go mod edit -replace=github.com/lightningnetwork/lnd/kvdb@v1.7.4=github.com/lightningnetwork/lnd/kvdb@v1.7.4-0.20261221124639-788452b1193b
```

Check that both LND and the effective KVDB replacement resolve to
`788452b1193b` before building. If another dependency selects a newer
KVDB version, the version-specific replacement no longer applies.

```sh
GOWORK=off go list -m github.com/lightningnetwork/lnd \
  github.com/lightningnetwork/lnd/kvdb github.com/lightningnetwork/lnd/sqldb
```

These pins do not affect a client that connects to an already-built daemon
over RPC.

| Go mobile binding | WASM worker method | Request JSON |
| --- | --- | --- |
| `SetAutomaticChannel` | `setAutomaticChannel` | `{"Enabled":true}` |
| `AutomaticChannel` | `automaticChannel` | none |
| `PromoteVTXO` | `promoteVTXO` | `{"AmountSat":50000,"IdempotencyKey":"order-17-channel"}` |
| `PayOnActiveChannel` | `payOnActiveChannel` | `{"Invoice":"<BOLT-11>","MaxFeeSat":10}` |
| `ReceiveOnActiveChannel` | `receiveOnActiveChannel` | `{"AmountSat":1000,"Memo":"refund","TimeoutSeconds":30}` |

**Automatic channel.** Most apps need only the first two calls. Show the
setting when `Available` is true, call `SetAutomaticChannel` when the user
changes it, and read `AutomaticChannel` to describe what the wallet is doing.
Opening, refreshing and closing then happen in the background, and ordinary
prepared sends use the channel. The [lifecycle guide](ark-channel-lifecycle.md#the-automatic-channel)
explains the limits.

| `State` | What the user is waiting for |
| --- | --- |
| `off` | Nothing. |
| `needs_balance` | The balance is below `RequiredBalanceSat`. |
| `waiting_for_funds` | Incoming funds have to confirm. |
| `waiting_for_refresh` | The balance has to be refreshed first. |
| `setting_up` | A channel is opening. |
| `ready` | Nothing. Sends can use the channel. |
| `refreshing` | The channel is closing so that its money can be refreshed. |
| `moving_on_chain` | The channel's money returns after the exit delays. |
| `turning_off` | The last channel is closing. |
| `retrying` | The last step failed and will run again. `LastError` is for logs. |

A later version may add states. Show one that you do not know as `setting_up`.

`BlocksUntilOnChain` counts down to the point where an open channel goes on
chain. Run a background work window from time to time and the wallet closes the
channel before that, without the user. The system decides whether an app gets a
window, so keep a local reminder for the last hours before that point.

`PromoteVTXO` returns `ChannelID`, `Phase`, and `CapacitySat`. Channel pay
returns `PaymentHash`, `Preimage`, `ChannelID`, `PrivateAmountSat`, and
`FeeSat`. For a split send, `Parts` lists each contribution as
`{"ChannelID":"<hex>","AmountSat":150500}`. Their sum is `PrivateAmountSat`
and already includes the fee. The top-level `ChannelID` identifies the first
part. IDs and preimages are hex strings. Channel receive returns the same
invoice, entry and receipt reference as `Receive`, with the same deadline
and uncertainty contract. Never retry a timed-out payment on a different rail.
Neither receiving nor ordinary prepared sends will implicitly promote funds.
An ordinary prepared send does spend an active channel that can pay it.
See the [ordered payment flow](wavewalletdk_integration.md#payments-on-an-existing-ark-channel).

## Maximum send

For an amountless BOLT-11 payment, `PrepareSend` accepts `MaxAmount: true`
with `AmountSat: 0`. The SDK reads live Bitcoin VTXOs, what the automatic
channel would pay out, and repeatable fee quotes. It respects both credit caps
and the minimum change policy, then creates one ordinary prepared intent.
Render its returned `AmountSat` and fees before calling `SendPrepared`. A
fixed-amount invoice cannot use Max. An unavailable or changed quote fails
preparation instead of substituting a guessed amount, and so does a channel
balance that cannot be read yet. This needs an updated binding; the remote
services use their existing RPCs.

A mismatched final prepare returns `ErrMaxQuoteChanged` without giving the
host a sendable intent. The unused daemon intent expires after five minutes.
Until then its credit earmark delays automatic redemption only. It reserves
neither spend inputs nor server credit and does not reduce subsequent quotes.


## Refresh

The wallet refreshes VTXOs on its own, but only when it is free. To refresh
when the operator charges a fee, call `Refresh` yourself, in two steps:

1. Call it with `DryRun: true`. Leave `Outpoints` empty to pick every live or
   expired VTXO, or list them as `txid:index`. You get back the VTXOs it would
   refresh in `QueuedOutpoints`, and the fee in `FeeEstimate`, which has
   `TotalFeeSat`, `FreeRefreshEligible` and `EstimateError`.
2. Show the user the fee. If they agree, call `Refresh` again without
   `DryRun`, with `QueuedOutpoints` as `Outpoints`.

Good to know:

- The fee is an estimate. The operator sets the real fee when the round
  closes, so it can differ.
- If `TotalFeeSat` is null, the wallet could not get a quote, and
  `EstimateError` says why. Do not show this as a free refresh.
- If nothing is selected, `QueuedOutpoints` and `FeeEstimate` are null.
- A dry run times out after 10 seconds. A real refresh waits for the next
  round and has no time limit.
- If the real call fails with "refresh queued but joining the next round
  failed", do not retry. The refresh is still queued and goes out with the
  next round. Restarting the wallet cancels it and frees the VTXOs.

## Lifecycle

These signatures document the generated binding:

```go
// Start boots the daemon and blocks until gRPC is serving (or errors).
// Call it off the main thread.
func Start(cfgJSON string) error

// StartExternalSeedWallet starts at a host-selected final data directory, then
// imports or unlocks exactly 16 bytes of already-derived entropy. It returns
// ExternalSeedWalletOpenResult JSON.
func StartExternalSeedWallet(reqJSON []byte) ([]byte, error)

// Stop cancels the daemon and waits up to five seconds. A timeout retains the
// stopping owner; repeat Stop to re-wait before starting another instance.
func Stop() error
```

- **Synchronous.** `Start` blocks until the embedded daemon's private gRPC
  transport reports ready, then returns; the daemon keeps running on its own
  goroutine. The host must call it on a background thread
  (`withContext(Dispatchers.IO)` / a Swift `Task`).
- **Singleton-guarded** by a four-state lifecycle (stopped / starting / started
  / stopping): a second `Start` before `Stop` returns an error instead of
  booting a second daemon. A `Stop` that races an in-progress `Start` cancels
  the boot, and that `Start` tears down any client it produced rather than
  leaking it. A panic in the boot path is recovered into the returned error; an
  unrecovered panic would kill the host process across the boundary.
- A Stop timeout ends only that caller's wait. Startup and cleanup retain the
  singleton until they actually return. Start rejects during that interval.
  Repeated Stop waits the same cleanup. Pending waits return the stable prefix
  `wavewalletdk mobile stop pending; call Stop again:` with the context error. `IsRunning` reports only starting or
  started, so false is not proof that cleanup has finished.
- The wrapper owns an internal `context.Context` created in `Start` and
  cancelled by `Stop`, so the mobile API never has to express a `context.Context`
  and in-flight RPCs / subscriptions unwind on shutdown.
- The startup deadline bounds daemon readiness only. External-seed opening and
  recovery use the lifecycle context cancelled by `Stop`.
- The portable Go binding cannot observe an iOS or Android application
  lifecycle. A host that leaves the embedded daemon alive while its process is
  suspended also leaves external gRPC connections frozen on their old network
  path. After a real background/resume transition, call `Stop` and `Start`
  (then unlock the same durable wallet) so external transports are re-dialled.
  The lifecycle state machine prevents overlapping daemon instances; it does
  not infer foreground state for the host.

### External seed wallets

`StartExternalSeedWallet` accepts a nested config and exactly 16 bytes of
already-derived entropy. The host owns seed derivation and account directories;
`config.data_dir` is the final wallet directory. The method supports
`lwwallet` and `btcwallet`, while legacy `Start` remains unchanged.

The request uses snake_case keys and standard base64 for `seed_entropy`:

```json
{
  "config": {
    "data_dir": "/data/user/0/<app>/files/wavelength/wallets/<id>",
    "network": "signet",
    "wallet_type": "lwwallet"
  },
  "seed_entropy": "ABEiM0RVZneImaq7zN3u/w==",
  "expected_identity_pubkey": "optional identity pinned after first use",
  "recover_state": false,
  "recovery_window": 0
}
```

The client becomes active only after wallet services are ready; an earlier
failure stops the daemon and resets the singleton. `recover_state` is a
per-start request and runs only after `expected_identity_pubkey` matches. A
partial recovery is safe to retry. The response contains identity and recovery
counters, not an internal mnemonic.

Mobile and WASM expose one active client per binding instance. Call `Stop`
before reusing that instance for another final directory.

### Streaming

```go
// Subscribe opens a wallet activity stream and returns a pull handle.
func Subscribe(reqJSON []byte) (*Subscription, error)

func (s *Subscription) Next() ([]byte, error) // blocks; io.EOF at clean end
func (s *Subscription) Close() error          // cancels a blocked Next
```

The host loops `next()` on a background thread; this maps directly to a Kotlin
`Flow` or a Swift `AsyncStream`. `Stop` also ends every open subscription.

## Config

`Start` takes a JSON string decoded into a flat, scalar-only config
(`config.go`, `mobileConfig`). It is the JSON-friendly subset of
`wavewalletdk.Config`: it omits `DaemonConfig *waved.Config` and
`LogWriter io.Writer`, expresses durations as integer seconds, and follows the
same enable-only / non-empty overlay semantics (the zero value defers to the
`wavewalletrpc` build defaults). An empty string boots from
`wavewalletdk.DefaultConfig`.

For unattended expiry maintenance, `auto_refresh_fee_floor_sat` sets the fixed
allowance and `auto_refresh_fee_rate_ppm` sets the proportional allowance in
one budget curve. The larger allowance applies and is always clamped by
`max_operator_fee_sat`. Zero/zero leaves only the global limit in force.

Empty `server_address` and `swap_server_address` values select the endpoint
for the configured network and transport. They don't disable either service.
Set the fields explicitly when a mobile host needs a custom or local endpoint.

On mainnet, omitting `wallet_esplora_url` selects the
[default Esplora endpoint](signet.md#mainnet-esplora-and-fee-estimates)
for `lwwallet`. This endpoint has no availability guarantee. Set
`wallet_esplora_url` to a compatible Esplora base URL to override it for
both chain data and fee estimates.

```json
{
  "data_dir": "/data/user/0/<app>/files/wavewalletdk",
  "network": "regtest",
  "server_address": "10.0.2.2:9000",
  "server_insecure": true,
  "wallet_type": "lwwallet",
  "wallet_esplora_url": "http://10.0.2.2:3000"
}
```

(`10.0.2.2` is the Android emulator's alias for the host loopback.)

`"assets_enabled": true` runs the Taproot Assets engine inside the daemon, on
the wallet's seed and database, so a phone or a browser tab verifies and boards
assets with no other daemon beside it. `asset_group_keys` lists the asset groups
it trusts as hex compressed public keys. Omitting `assets_enabled` keeps assets
disabled. The asset verbs take and return the `wavewalletdk` asset types
(`NewAssetBoardingAddressRequest`, `AssetBoardingAddress`,
`BoardAssetDepositRequest`, `ClaimAssetDepositRequest`, `AssetDeposit`); keys
are hex strings. Asset amounts (`AssetAmount`) are decimal strings, because an
asset amount can exceed the largest integer JavaScript reads exactly from a JSON
number; Bitcoin amounts stay numbers.

`asset_courier_addr` names the proof courier of the wallet's direct Taproot
Assets V2 boarding addresses, as `authmailbox+universerpc://host:port`. With it,
`NewAssetBoardingAddress` returns the wallet's reusable V2 boarding address for
an asset, and the daemon receives transfers paid to it from external wallets:
the sender announces a transfer in the courier's mailbox, which the daemon reads
while the app runs. `asset_courier_endpoints` lists the couriers the app reaches
at another host or with a TLS certificate file of its own, each as
`host:port=target` or `host:port=target=tlscertpath`.
`ListAssetBoardingAddresses` and `ListAssetDeposits` return
`AssetBoardingAddress` and `AssetDeposit` arrays. `SyncAssetDeposits` polls the
mailboxes once, verifies and pre-signs newly confirmed deposits, and returns the
updated `AssetDeposit` array; an app calls it when returning to the foreground,
where no mailbox connection survived. `BoardAssetDeposit` joins the next round
with a confirmed deposit, and `ClaimAssetDeposit` sweeps an unboarded confirmed
deposit to an external V2 address once its boarding CSV delay matures. A browser
opens no connection to a courier, so direct boarding address and courier sync
verbs are not part of the WebAssembly host.

## Building the bindings

Prerequisites:

- **gomobile** at a recent version: `go install golang.org/x/mobile/cmd/{gomobile,gobind}@latest`.
- **Android SDK + NDK** (the `android` CLI installs them under
  `~/Library/Android/sdk`): `android sdk install platform-tools ndk/<version>`.
- A **modern JDK** (8 is too old; use 17+). Point `JAVA_HOME` at it.
- Build with `GOPATH` *not* equal to `GOROOT` (gomobile and the linter both
  dislike `GOPATH==GOROOT`).

```bash
make mobile-android       # -> sdk/wavewalletdk/mobile/build/android/Wavewalletdk.aar
make mobile-ios           # -> sdk/wavewalletdk/mobile/build/ios/Wavewalletdk.xcframework
make mobile target=all
```

These call [`gen_bindings.sh`](../sdk/wavewalletdk/mobile/gen_bindings.sh), which
runs `gomobile bind` with `-tags="mobile wavewalletrpc swapruntime"`. Android
adds `sqlite_cgo`, `-androidapi 21`, and a 16KB-page-size `-extldflags` (for newer
Android devices). The generated Java package is
`engineering.lightning.wavewalletdk`.

The `sqlite_cgo` tag selects `github.com/mattn/go-sqlite3` for the main database,
actor-delivery migrations, and swap database. It compiles SQLite against the
Android NDK's C library, avoiding the raw Linux syscalls in modernc/libc that
Android's application sandbox can block. It requires CGO, which `gomobile bind`
already enables. The schema, generated sqlc queries, and SDK API are unchanged;
SDK consumers pick up the driver by using the rebuilt Android `.aar`.

iOS and desktop builds keep modernc; browser builds keep the WASM driver. The
CGO adapter preserves `fullfsync` on every connection, including replacement
connections from the pool. This retains the configured durability barrier
when testing on Darwin; the setting has no effect on Android. The build tag
can also be used on a development host to exercise the Android database path:

```bash
CGO_ENABLED=1 go test -tags="mobile wavewalletrpc swapruntime sqlite_cgo" \
  ./db/... ./sdk/swaps/... ./sdk/wavewalletdk/mobile/...
```

Host tests cover database behavior, but Android support also requires running
the rebuilt SDK in an Android app process. In particular, check startup,
write/reopen persistence, and restart on the x86_64 emulator that exposed the
seccomp failure; a test binary launched through `adb shell` does not exercise
the same application sandbox.

PR CI also cross-compiles and links the mobile test binary for Android arm64
with the NDK and `sqlite_cgo`. The companion SDK smoke test runs the rebuilt
bindings inside Android and iOS app processes.

> The embedded build pulls in `btcwallet`/`neutrino`/`lnd`, so the `.aar` is
> large. Measure binary size before shipping.

### Publishing

The commands above are for local development. On a `v*` release tag, CI builds
both bindings and attaches `Wavewalletdk.aar` and
`Wavewalletdk.xcframework.tar.gz` to the GitHub release automatically (see the
`publish` job in [`mobile-bindings.yml`](../.github/workflows/mobile-bindings.yml)).
The browser wasm runtime is published separately to the hosted bucket via
`make wasm-publish`. Both flows are documented in
[`docs/release.md`](release.md#publishing-the-wasm-and-mobile-binding-assets).

## Sample app

The sample Android app (and, later, iOS app + idiomatic Kotlin/Swift wrappers)
lives in a separate repo: **[lightninglabs/wavelength-mobile](https://github.com/lightninglabs/wavelength-mobile)**.
It consumes the `.aar` this repo produces via a `scripts/fetch-aar.sh` that
calls `make mobile-android` against a sibling `wavelength` checkout. See that
repo's README and `docs/signet.md` for the end-to-end run (emulator, signet
sync).

SDK component install (one time), for reference:

```bash
android sdk install platform-tools emulator platforms/android-36 \
  build-tools/36.1.0 ndk/29.0.14206865 \
  system-images/android-36/google_apis/arm64-v8a
```

From Kotlin, the generated package exposes the free functions as static methods
on a `Mobile` class (package `engineering.lightning.wavewalletdk.mobile`):

```kotlin
import engineering.lightning.wavewalletdk.mobile.Mobile

// Start blocks until gRPC is serving, so run it off the main thread.
withContext(Dispatchers.IO) { Mobile.start(configJson) }

val balanceJson = Mobile.balance()        // ByteArray of wavewalletdk.Balance JSON
val confirmed = Mobile.confirmedBalanceSat() // Long, no JSON decode

// Streaming as a Flow:
fun walletActivity() = flow {
    val sub = Mobile.subscribe(ByteArray(0))
    try {
        while (true) emit(String(sub.next())) // io.EOF throws -> loop ends
    } finally {
        sub.close()
    }
}.flowOn(Dispatchers.IO)
```

No interfaces to implement. A thin wrapper that maps these throwing calls to
Swift `async` is the iOS sibling; both are optional — the generated API is
callable as-is.

## Not yet wired

- A host-driven `ProcessNextMsg` mailbox pump (issue #713 open question #2)
  cooperative with OS suspension. The package currently relies on the embedded
  daemon's always-on background ingress loop.
- Reference Kotlin/Swift ergonomic wrappers (sketched above, not shipped).

## Read-only diagnostics

`DiagnosticRead` accepts a JSON object with `View` and optional `Outpoint`,
`RoundID`, `History` and `PageToken`. The view is one of `info`, `balance`,
`vtxos`, `vtxo`, `anchors`, `rounds`, `round`, `oor`, `swaps` or `credits`.
This is a finite read-only dispatch table, not arbitrary RPC execution. It does
not start a wallet or submit payments, refreshes or exits. Each call inherits
the active mobile lifecycle and the ten-second read deadline.

RPC responses use protobuf JSON field names and integer-string conventions.
The `anchors` view returns ordinary SDK JSON fields: `Outpoint`, `AmountSat`,
`PkScript` and `ConfirmationHeight`. A VTXO can have several Bitcoin anchors;
shared tree fragments are deduplicated by the actual Bitcoin outpoint. These
are recorded ancestry outputs, not evidence they are currently unspent.
Missing ancestry returns an empty list, never an invented output index.
The direct Go `Client.VTXOAnchors` method retains the embedded daemon until
its final store access, including when shutdown cancels the call.

Inventory reads skip checkpoint PSBT loading. `History` explicitly includes
spent and forfeited records; the default includes current and pending-round
states. Round lists support the daemon's opaque continuation token. Swap
inspection omits invoice and preimage fields. Hosts must preserve their normal
wallet authentication gate before displaying or sharing diagnostics.

The `oor` view accepts `PageToken` and returns `next_page_token`. Each session
may have a `diagnostic` object. `kind` is `stored_package` for a package with
unproven wallet involvement, `recovery_package` for verified ancestry of a
wallet package on the page, or `lightning_receive_claim` for an exact link to
a Lightning receive. Keep records with absent or unfamiliar kinds visible.

A claim includes the redacted `related_swap` summary and, when known, its
`claimed_amount_sat` as an integer string. The amount is the confirmed local
wallet output total. The ordinary `amount_sat` keeps its existing transfer
semantics. Each amount is optional and has a separate read failure flag. The
page-level `diagnostic` can also report `package_evidence_unavailable` or
`swap_evidence_unavailable` while returning the OOR statuses.

## Optional native log capture

Set `diagnostic_logs: true` in the mobile startup config to capture native logs.
It defaults to false, including external-seed startup, whose opt-in belongs in
its nested `config` object. Logging does not change the configured verbosity.
`DiagnosticLogs` returns `Entries` with `ID`, `Time` (Unix milliseconds),
`Level`, `Source` and `Message`, plus `HistoryUnavailable` when persistent
capture is unavailable. The existing stdout logger remains active.

Capture stores at most 2,000 records in memory, truncates each message to
4 KiB, and rotates two files of at most 1 MiB each under
`<data_dir>/diagnostics/<network>/native.jsonl`. Directories and files use
0700 and 0600 permissions. Common credential-bearing records are omitted
before persistence. Storage errors leave memory capture usable and never
prevent wallet startup. Hosts own backup exclusion, screen authentication,
filtering and explicit user-controlled export. Capture contains this daemon's
logs, not other apps' or the device's system-wide Console output.

Diagnostic inventory supplements the lightweight list with authoritative expiry
reads under one shared ten-second deadline and one chain-height snapshot. OOR
records add `amount_sat` when persisted source data proves it: outgoing caller
recipients exclude change; incoming local output bindings exclude spent inputs.
Missing legacy or pending amounts stay absent, not zero. No PSBT is materialized
for these amounts and no arbitrary RPC is exposed.

## Bounded work windows

`RunWorkWindow(requestJSON, timeoutSeconds)` shares host foreground exclusion,
unique-ID cancellation and shutdown ownership with `RunReceiptWindow`.
`timeoutSeconds` must be 1 through 30. The request is:

```json
{
  "window_id": "a-new-host-invocation-id",
  "references": [{"source": "lightning_swap", "id": "existing-local-source-id"}]
}
```

Use zero through 64 references from trusted local invoice enrollment for the
selected wallet. Sources are `lightning_swap` and `credit_receive`; IDs must
contain 1 through 128 bytes. A push never supplies a source reference. The first
restricted mailbox pump precedes a one-time targeted receive re-arm, including
when the pump requests foreground. No history scan or pay worker is started.
The result always contains an empty receipt list and cannot authorize a banner.
Use `CancelReceiptWindow` with that invocation ID at OS expiry and retain the
native owner until the call finishes. See [execution windows](mobile-receipt-window.md).

### Backup before initialization

`GenerateSeed({})` returns `{ "Mnemonic": [...] }` without creating a wallet.
Its optional `SeedPassphrase` uses the usual base64 byte encoding. The call
uses the lifecycle-derived ten-second deadline and is allowed only before a
self-managed wallet exists. Keep its result private and volatile, obtain
backup acknowledgment, then pass the exact `Mnemonic` to `CreateWallet`.
Abandoning generation creates no wallet; initialization errors must still be
reconciled with `GetInfo` because the wallet database may already exist.
