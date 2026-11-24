# swapclientserver

## Purpose

Optional daemon-side swap client subserver, built only with the `swapruntime`
build tag. Translates `swapclientrpc` control-plane RPC calls into
`sdk/swaps` operations, owns the process-local worker registry for pay and
receive sessions, and resumes all persisted pending swaps when the daemon
starts. Swap FSM transitions, mailbox receive-event handling, and swap server
protocol behavior remain entirely inside `sdk/swaps` and `swapdk-server`.

## Key Types

- `swapClientService` — Private gRPC server implementation of
  `swapclientrpc.SwapClientServiceServer`. Owns `rootCtx` (daemon lifetime,
  not per-RPC), the process-local `active` worker map, and the `subscribers`
  map for `SubscribeSwaps` streaming.
- `swapRuntimeClient` — Narrow interface over `sdk/swaps.SwapClient` that the
  subserver uses for all RPC handlers and worker restarts. Methods:
  `QuotePayViaLightning`, `StartPayViaLightning`, `StartReceiveViaLightning`,
  `ResumePayViaLightning`, `ResumeReceiveViaLightning`, `GetSwapSummary`,
  `ListSwapSummaries`. Credit operations (`CreateCredit`, `RedeemCredit`,
  `ListCredits`) are optional and reached via runtime type assertion, not
  part of the interface. Keeps the subserver unit-testable without running
  real swap FSMs.
- `swapClientAdapter` — Thin production adapter that forwards calls to
  `*swaps.SwapClient`.
- `paySwapSession` / `receiveSwapSession` — Minimal session interfaces
  (`PaymentHash`, `Wait`, and `Invoice` for receive) that the daemon
  goroutines drive. Production implementations are `sdk/swaps.PaySession` and
  `*receiveSessionAdapter`.
- `receiveSessionAdapter` — Adds method accessors over
  `sdk/swaps.ReceiveSession` so both production code and tests share the same
  interface without exposing struct fields.
- `arkChannelPaymentBridge` — Adapts the SDK's channel-payment boundary to the
  daemon-owned native lnd controller through direct `waved.RPCServer` calls.
  It prepares, registers, waits, settles, and cancels incoming channel
  payments without an in-process gRPC loop.
- `creditServerBridge` / `creditDaemonBridge` — Adapt the subserver and the
  in-process Ark/daemon facade to the `credit` package's `CreditServer` /
  `CreditDaemon` interfaces, so the credit durable-actor subsystem reuses this
  package's account-key resolution, payment-hash dedup, and worker registry
  instead of duplicating them. `creditDaemonBridge.VTXOFloor` forwards to
  `waved.RPCServer.OperatorVTXOFloor` — a live, authenticated operator-terms
  refresh, not the daemon's bootstrap `GetInfo` snapshot.
- `Register(ctx, grpcServer, rpcServer, cfg)` — Top-level entry point called
  by a `swapruntime`-tagged `waved` binary. Opens the daemon-owned SQLite
  swap store, dials `swapdk-server`, creates an in-process Ark SDK facade over
  `waved.RPCServer`, wires `swaps.NewSwapClientWithStore`, installs a
  `MailboxOutSwapEventReceiver` (empty mailbox ID — receiver derives the
  per-swap mailbox from client identity + payment hash) on the
  `SwapClient` so out-swap HTLC events flow over the mailbox transport,
  installs the channel bridge for durable settlement but admits new channel
  invoices only when `SwapConfig.ArkChannelsEnabled` is true, and publishes the
  authenticated swap-server mailbox as `cfg.Swap.ArkChannelMailbox` for the
  daemon-owned channel process. Cleanup clears that mailbox handle,
  publishes `cfg.Swap.Backend`/`CreditServer`/`CreditDaemon` bridges,
  registers the gRPC subserver, calls `resumePending` (unless
  `cfg.Swap.SuppressResume`), and returns a cleanup function.

## RPC Methods

| RPC | Description |
|-----|-------------|
| `QuotePay` | Preview a pay swap without creating durable state or a worker |
| `StartPay` | Persist a pay swap, start or reuse its daemon worker, return summary |
| `StartReceive` | Persist a receive swap, start or reuse its daemon worker, return invoice + summary |
| `CreateCredit` | Start a durable server-owned credit funding operation |
| `RedeemCredit` | Materialize available credits back into an Ark output |
| `ListCredits` | Return the server-authoritative credit account snapshot |
| `ResumeSwap` | Manual wake-up for a persisted swap (idempotent if worker already active) |
| `ListSwaps` | List persisted swap summaries; optionally filter to pending only |
| `GetSwap` | Fetch one persisted summary by hex payment hash |
| `SubscribeSwaps` | Stream coarse summary updates; optionally emit existing rows first |

## Relationships

- **Depends on**: `sdk/swaps` (swap FSM, `SwapClient`, `Store`, session,
  credit types), `sdk/ark` (`WrapDaemonServer`, in-process Ark facade),
  `arkchannel` (channel IDs returned by the payment bridge), `mailbox/pb`
  (method identities used by reconnect admission),
  `waved` (`RPCServer`, `Config`, `SwapConfig`, `SwapSubsystem`), `credit`
  (`CreditServer`/`CreditDaemon` interfaces bridged for the credit actor
  subsystem), `rpc/swapclientrpc` (generated gRPC stubs + proto types).
- **Depended on by**: `cmd/waved` (calls `swapclientserver.Register` when
  built with the `swapruntime` tag), `cmd/wavecli/waveclicommands`
  (swap RPC CLI commands under `swapruntime`).
- **Sends**: daemon-root context to `sdk/swaps` session workers via
  `ResumePayViaLightning` / `ResumeReceiveViaLightning` — CLI disconnect does
  not cancel the worker because the subserver uses `rootCtx`, not the RPC
  context.
- **Receives**: ← API: `QuotePay`, `StartPay`, `StartReceive`, `CreateCredit`,
  `RedeemCredit`, `ListCredits`, `ResumeSwap`, `ListSwaps`, `GetSwap`,
  `SubscribeSwaps` from gRPC callers.

## Invariants

- Worker ownership is process-local and mutex-guarded: at most one goroutine
  drives a given payment hash at any time. `markActive` is the admission gate;
  `markInactive` releases it on goroutine exit.
- A process-local resume or `Wait` error is not itself terminal. The worker
  reads the durable summary and retries while the FSM remains pending; it
  releases ownership only after terminal state, successful completion, missing
  durable state, or daemon shutdown. `runSwapWorker` is the shared retry loop
  for both directions; `workerRetryDelay` defaults to one second and remains a
  service field so tests can shorten it without moving retry policy into the
  swap FSM.
- The daemon uses `rootCtx` (not the individual RPC contexts) for all
  `ResumePayViaLightning` / `ResumeReceiveViaLightning` calls. A CLI
  disconnect does not cancel an admitted swap.
- `SubscribeSwaps` subscribers are best-effort, buffered (16), and
  non-blocking. Slow subscribers may miss a terminal-state update; they can
  recover current state with `GetSwap` or `ListSwaps`.
- `Register` calls `resumePending` synchronously before returning (unless
  `cfg.Swap.SuppressResume`, in which case a higher subserver drives
  `ResumePending` itself) so the daemon gRPC server begins accepting calls
  with persisted receives admitted to the bounded worker pool or FIFO.
  At most `MaxActiveReceiveSwaps` (default 128) receive workers run, with
  another 128 payment hashes queued. Failed workers move to a separate bounded
  retry FIFO after a pause. Enqueueing the retry and releasing its active
  ownership happen under one lock before another worker can restart it. The
  released slot goes to queued receives. Excess retries are rediscovered from
  durable state after the earlier backlog. A
  single refill owner scans durable summaries; its creation-time/payment-hash
  cursor visits overflow before retrying older failed workers. New receives
  cannot bypass either backlog.
  Failed scans retry on the daemon context; shutdown starts no queued work.
- Swap state, persistence, and protocol behavior are never duplicated in this
  layer — they stay in `sdk/swaps`. This package is a worker registry and RPC
  facade only.
- Wallet seed recovery invokes `RecoverVHTLCs`, which persists recovered SDK
  sessions and schedules `resumePending` on the daemon context even when the
  discovery scan returns partial progress and an error. Wallet creation's
  cancellation must not cancel the refund/claim workers or block their next
  maturity/grace poll. Startup resumes the same durable rows after restart.
- `idempotency_key` on `StartPay` is reserved and returns `Unimplemented`.
  On `StartReceive` it is stored on the receive's admission row, which
  allows one receive per key; `GetSwap.receive_idempotency_key` reads it
  back. `CreateCredit` / `RedeemCredit` require a caller-supplied
  `idempotency_key`.
- `CreateCredit`/`RedeemCredit`/`ListCredits` type-assert `s.client` for the
  optional credit methods and return `Unimplemented` if the underlying
  `swapRuntimeClient` does not support credits.
- `creditDaemonBridge.VTXOFloor` **fails closed**: it returns an error rather
  than a zero floor when the operator terms cannot be refreshed. The credit
  actor treats that as "do not materialize", so a stalled or unreachable
  operator suppresses redemption instead of minting a VTXO below the live
  minimum. Do not add a zero/dust fallback here — the effective floor is
  `max(dust_limit, min_vtxo_amount_sat)` and it can be raised by the operator
  at any time.
- `newSwapServerClients` wires **two** independent daemon-backed signers into
  every swap-server transport: `RPCServer.SignMailboxAuth` for the mailbox
  edge's `x-mailbox-auth-sig` header, and `RPCServer.SignCreditAccountAuth`
  for account-scoped credit requests. The REST arm must use
  `swaps.NewAuthenticatedRESTSwapServerConn` (not `NewRESTSwapServerConn`,
  which is unauthenticated and send-only), or every receive and credit call
  fails closed at the SDK with "credit account authorization signer is
  required".
- Under `js && wasm`, `ensureSwapDBDir` creates the swap database's parent
  directory and treats only `ENOSYS` — the browser's stub filesystem — as
  "no filesystem here". It mirrors `waved.ensureDataDir`; keep the two in
  step, since a Node host given an unwritable path should fail there rather
  than at the first database open.
- `swapServerOperationWaitsForReady` enables gRPC reconnect waiting only for
  methods that create or advance durable protocol state. Mailbox `Send` is
  included because a receive acknowledgement must survive a reconnect;
  mailbox `Pull`, quote RPCs, and credit snapshots remain fail-fast. New
  state-changing RPCs must be classified explicitly.
- `StartReceive(active_channel_only=true)` requires the opt-in daemon bridge.
  It must reserve an existing active channel or fail without an invoice.
  An ordinary `StartReceive` never calls the channel bridge, even when the
  daemon flag is enabled.
- `SetOutSwapEventReceiver` must run before any receive worker is started:
  `SwapClient` captures the receiver into the per-swap worker at start time,
  so a late install would leave already-running workers using whatever
  receiver was previously installed. `Register` therefore installs the
  mailbox receiver immediately after `NewSwapClientWithStore`, before
  `resumePending` revives persisted sessions.

## Deep Docs

- [docs/daemon_cli_guide.md](../docs/daemon_cli_guide.md) — Daemon setup and
  CLI reference.
- [ARCHITECTURE.md](../ARCHITECTURE.md) — System-wide package map.

## Notification source registration

The optional source registrar shares the configured gRPC swap connection and
requires `SwapConfig.NotificationIssuer`, a compressed public identity pin.
`Register` publishes its callback through the daemon's synchronized programmatic
hook before serving calls. An empty pin or unsupported transport leaves
registration unsupported. Challenges cannot choose their own trusted issuer.
See [notification sources](../docs/notification-sources.md).

## Warm receipt windows

Host mode transitions retain the daemon and join ingress ownership. Restricted
pumps validate full batches before waiter delivery; request provenance comes
from send-time registration. Targeted resume only re-arms existing receives.
See [warm invoice recovery](../docs/mobile-receipt-window.md).
