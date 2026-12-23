# swapwallet

## Purpose

Daemon-side implementation of the `wavewalletrpc.WalletService` gRPC
subserver. It composes the swap subsystem (`swapclientserver`), the
cooperative-leave RPC, the daemon's wallet/admin surface, the boarding
ledger, the `credit` durable-actor subsystem, and the unilateral-exit
registry into one flat user-facing API: the seven wallet verbs (Create,
Unlock, Send, Recv, List, Balance, Exit) plus the supporting Deposit /
Status / SubscribeWallet methods. Sends/receives that fall below the
effective operator VTXO floor (`max(dust_limit, min_vtxo_amount_sat)`) or are
otherwise credit-eligible are routed through the credit registry
transparently — the caller only sees wallet vocabulary.

The whole package lives behind `//go:build wavewalletrpc && swapruntime` so
default builds avoid the swap executor's dependency graph.

Pending deposits and cooperative sends gain scheduled batch timing during
activity reconciliation (`batch_wait.go`). Correlate deposits by boarding
address and sends by input outpoint. Store changes on the existing entry and
resumable event stream; clear the window after leaving assembly. The live round
snapshot has a five-second deadline and uses the existing 60-second reconciler.
A failed snapshot logs at Debug and never blocks lifecycle projection. Preserve
stored waits under the projector lock for that pass; a successful empty snapshot
or terminal activity state clears them.

## Key Types

- `Service` — gRPC handler implementing `wavewalletrpc.WalletServiceServer`.
  Thin facade: each method dispatches to `router`, `receiver`,
  `history`, or admin proxy helpers; no business logic lives here.
- `Runtime` — Owns the in-process swap lifecycle: synchronous
  resume-on-startup, deadline watcher (overlays stuck entries as
  FAILED), monitor loop (fans normalized updates to subscribers).
  Anchored to the daemon root context so an RPC client disconnect can
  never cancel in-flight work.
- `Deps` — Composition struct: `SwapBackend` (in-Go swap runtime),
  `SwapService` (gRPC-shaped swap subserver handle), `RPCServer`
  (narrow waverpc contract), `CreditRegistry` (lazy `actor.ActorRef` into
  the `credit` durable-actor subsystem; nil disables credit-backed routing),
  `ChainParams` (Bitcoin network — used to
  validate BOLT-11 invoice decoding in `PrepareSend` so a cross-network
  invoice is rejected before a send intent is issued), `ActivityStore`
  (canonical activity-log projector), plus wallet-level
  deadline, list-limit, and subscribe-buffer knobs.
- `RPCServer` interface — Narrow contract over `*waved.RPCServer`
  covering every waverpc/waved method swapwallet composes against:
  LeaveVTXOs, SendOnChain, SendOOR, ListVTXOs, ListTransactions, GetInfo,
  EstimateFee, GetBalance, NewAddress, NewWalletAddress, ListWalletUnspent,
  GenSeed, InitWallet, UnlockWallet, Unroll, GetUnrollStatus, ExitSummary,
  GetExitPlan, SweepWallet, JoinNextRound. The admin-shape methods
  (GenSeed/InitWallet/UnlockWallet/Unroll/GetUnrollStatus) are reachable
  BEFORE the swap runtime is live.
- `WalletEntry` (re-exported from wavewalletrpc) — Flat row type the entire
  history/streaming surface returns. Every internal correlator
  (session_id, round_id, settlement_type, mailbox subtype) is dropped
  before responding.
- `ListView` (re-exported from wavewalletrpc) — Selects between Activity
  (merged WalletEntry stream), VTXOs (live inventory), and Onchain
  (boarding + sweep) views. Default is Activity.

## Relationships

- **Depends on**:
  - `rpc/wavewalletrpc` (generated gRPC stubs and request/response shapes)
  - `waverpc` (admin RPCs proxied by Create/Unlock/Exit and the
    backends consumed for LeaveVTXOs, SendOOR, ListVTXOs, ListTransactions,
    GetBalance, NewAddress, and optional ListRounds)
  - `rpc/swapclientrpc` (swap-subsystem gRPC shape; ListSwaps,
    StartPay, StartReceive)
  - `swapclientserver` (typed `Backend` handle and runtime resume)
  - `credit` (`CreditMsg`/`CreditResp`, `StartCreditPayRequest`,
    `ListCreditOpsRequest` — durable credit-backed pay/recv routing and the
    credit projector poll)
  - `waved` (`SwapBackend`, `ActivityStore` interfaces)
  - `ledger` (account name constants for OOR ledger projection)
  - `btclog/v2` (subsystem logger)
- **Depended on by**:
  - `cmd/waved` (`wavewalletrpc.go` registers the subserver behind the
    wavewalletrpc build tag)
  - `sdk/wavewalletdk` (gomobile-friendly SDK wraps the same gRPC service)
- **Sends**:
  - → waverpc (in-process via RPCServer):
    `InitWalletRequest`, `UnlockWalletRequest`, `GenSeedRequest`,
    `UnrollRequest`, `GetUnrollStatusRequest`, `LeaveVTXOsRequest`,
    `SendOnChainRequest`, `SendOORRequest`, `JoinNextRoundRequest`,
    `ListVTXOsRequest`, `ListTransactionsRequest`, `NewAddressRequest`,
    `GetBalanceRequest`, `GetInfoRequest`, optional `ListRoundsRequest`
  - → swapclientrpc (in-process via SwapService): `StartPayRequest`,
    `StartReceiveRequest`, `ListSwapsRequest`, `SubscribeSwapsRequest`
- **Receives**:
  - ← API: `wavewalletrpc.{Create,Unlock,PrepareSend,Send,Recv,List,Balance,
    Deposit,Status,GetExitPlan,SweepWallet,Exit,ExitStatus,ExitSummary,
    SubscribeWallet,InspectActivity}Request`
- **Messages to/from**: Sends `credit.StartCreditPayRequest` /
  `credit.ListCreditOpsRequest` -> `credit` registry actor (via
  `Deps.CreditRegistry.Ask`); the credit projector loop polls
  `ListCreditOpsResponse` <- `credit` to fan terminal credit-op state onto
  `WalletEntry` rows.

## Invariants

- Admin handlers (`Create`/`Unlock`/`Exit`/`ExitStatus`) are
  admin-shape: they reach waverpc via the injected `RPCServer` and
  DO NOT depend on `Runtime`, router, recv, or history. Create and
  Unlock must work before the swap subsystem is live.
- `forceUnroll` rejects `onchain_address` combined with `force_unroll_ack`,
  and the message must keep naming **which** field to clear. Stating the
  constraint alone invites clearing `onchain_address`, which silently
  converts a cooperative leave into a unilateral exit — the more dangerous
  of the two, and not what a caller who supplied a destination asked for.
  `cmd/wavecli`'s `--onchain-address` / `--force-unroll-ack` check carries
  the same wording; keep them in step.
- `getExitPlan` forwards `ExitPlanEntry.RoundCommitment` (via `errorString`)
  and maps `unroll.ExitRoundCommitted` to
  `EXIT_INFEASIBILITY_REASON_ROUND_COMMITTED`. This is an advisory, not a
  per-entry error — the entry stays priced, because a committed VTXO is
  still exitable by the manual path and that exit is the only recovery when
  the operator is unreachable.
- **Receive routing reads the VTXO floor, not the dust limit.**
  `receiveVTXOFloor` returns `max(ServerInfo.dust_limit,
  ServerInfo.min_vtxo_amount_sat)` from the daemon's `GetInfo` snapshot.
  Unlike the credit boundary (`swapclientserver.creditDaemonBridge.VTXOFloor`,
  which fails closed on a live-terms refresh), this lookup is **advisory and
  falls open**: an unavailable snapshot logs a warning and plans with floor
  `0`, so the receive proceeds down the normal vHTLC path. That is safe
  because the swap server re-checks its own live floor before funding — a
  stale local snapshot can misroute a receive, never mint a sub-floor VTXO.
- **A keyed receive is bound where it is admitted.** `Recv.request_id` is
  stored on the swap receive row or used as the credit op key
  (`recv:<request_id>`). `Recv` first reads both through the same lookup as
  `LookupRecv`, so a retry that would route to the other backend still
  returns the original, and a changed amount or memo is rejected.
  `LookupRecv` only reads. Keyed `Recv` and `LookupRecv` share a per-ID
  lock held until the backend answers (the credit await ignores caller
  cancellation), so NotFound never races an in-flight create.
- Credit-backed routing is nil-safe: `Deps.CreditRegistry == nil` disables
  credit-only sends (falls back with `ErrSwapBackendUnavailable`) and the
  credit projector loop is a no-op, so builds without the credit subsystem
  wired pay nothing extra.
- Invoice credit is opt-in through two independent `PrepareSend` caps.
  `max_credit_sat` bounds the applied credit plus any shortfall the eventual
  payment must reserve; `max_credit_topup_sat` bounds new Ark value moved into
  server credit. Both default to zero. A top-up may exceed its shortfall only
  for the server's minimum-output rounding, must remain within the explicit
  top-up cap, and is included in `expected_total_outflow_sat` with checked
  arithmetic.
- **An invoice has one payment owner at a time.** `PrepareSend` previews a
  channel payment when `Deps.ChannelPayments` can quote one, and a swap
  otherwise. `Send` stores the pending row, with `rail` set to
  `SEND_RAIL_CHANNEL`, before it pays (`channel_send.go`). While that marker
  is on a pending or complete row, no second payment of the hash is accepted.
  Both `PrepareSend` and `Send` check it, because a preview from before the
  channel was up can be sent later. Clear it only by handing the row to a swap.
  The row keeps the fee the user confirmed, and the swap may not exceed it.
- **Channel transfers are not activity.** `hideChannelTransfers` drops the
  out-of-round transfers that fund or close the wallet's own channels, by
  transaction ID from `Deps.ChannelTransfers`. A failed lookup fails the read,
  because showing them would report money the user never spent.
- **Every send that spends VTXOs calls `freeFunds` first**
  (`channel_funds.go`), right before it hands the send to its backend. With the
  automatic channel on, the channel holds the whole balance, and only this gets
  it back. Decide at `Send`, not from the preview, which may be minutes old. A
  preview adds `channelPayouts` when the live coins fall short, and for a sweep.
  Those coins have no outpoint, so never pass them to a backend.
- **Never start a swap because a channel payment returned an error.** The HTLC
  may still be in flight. Only `waved.ErrLightningPaymentFailed` from
  `ResolveArkChannelPayment` proves that no money moved. The same rule covers
  a restart, which resumes marked rows and never offers a new HTLC.
- A pay is **credit-only** (owned solely by the credit projector) when the
  server pins it to credit or `creditCoversSat` (overflow-safe) shows applied
  credit + planned top-up covers the full principal; otherwise it is
  **mixed** and the swap monitor loop stays the single terminal authority for
  the shared payment-hash row — the credit projector must never emit for a
  mixed pay.
- **The legacy credit-receive activity repair is the one sanctioned
  terminal-row rewrite.** `ProjectEntry`'s monotonic terminal-to-pending guard
  otherwise makes a FAILED activity row immutable, which would permanently
  strand a receive that an older client false-failed under the retired poll cap
  (see `credit`'s server-authority invariant). `projectCreditEntry` grants one
  narrowly scoped repair attempt, and only for a resumed non-terminal
  `credit.KindReceive` op: `repairLegacyCreditReceiveActivity` reopens the row
  only when the stored entry is RECV, FAILED, and carries a
  `failure_reason` exactly equal to `credit.LegacyReceivePollCapError`. Any
  other row — including a receive that failed for a real reason — falls through
  to the ordinary projector untouched.
- The repair takes `projectMu` itself and calls `project`/`emit` directly
  rather than reusing `projectEmitLocked`, so the global project-then-emit
  ordering still holds across both paths. The store's
  `RepairCreditReceivePollCap` commits the guarded row update and the
  corrective pending event in one transaction, so history stays append-only —
  the reopen is recorded as an event, not by erasing the failure.
- The credit projector polls on a coarse 5s tick
  (`creditProjectInterval`) and only re-emits an operation when its
  `credit.State` changed since the last poll, keyed by `OpID` in an
  in-process (non-durable) map that starts empty on restart.
- Background goroutines (monitor loop, deadline watcher, resume
  sweep) are anchored to the daemon root context, NEVER to RPC-call
  contexts. An RPC client disconnect cannot cancel in-flight work.
- `WalletEntry.id` is the stable canonical id across the entire pending
  → terminal lifecycle for SEND-invoice and RECV (Lightning
  payment_hash), on-chain-send / cooperative-leave EXIT (the daemon's
  leave-job id / `send_job_id`), and DEPOSIT (`deposit-<address>`, keyed
  on the allocated boarding address surfaced on the confirmed history
  row). A unilateral EXIT still keys by the consumed VTXO outpoint. The
  pending → COMPLETE transition for EXIT/DEPOSIT lands via the
  derive/backfill pass; live cross-restart reconciliation is C2. See
  `doc.go`.
- Onchain SEND is routed through `RPCServer.SendOnChain` which delegates to
  `wallet.SendOnChainRequest`. Two modes: **sweep-all** (non-empty
  `SweepOutpoints` — drains those VTXOs exactly, no change, leave output
  absorbs fee under the #270 handshake) and **bounded** (selects VTXOs to
  cover `TargetAmountSat` + headroom, produces a change VTXO). The router
  calls `listLiveVTXOsForLeave` for sweep-all enumeration.
- `SendResponse.actual_amount_sat` carries the true outflow for sweep-all
  sends and SHOULD be echoed back before the send is treated as confirmed.
- **The on-chain leave preview quotes every selected input, not the
  destination amount.** Each forfeited VTXO pays its own fixed operator
  components even when they all belong to one wallet, and a bounded send that
  returns change prices the wrong principal if quoted once on the destination.
  `quoteOnchainInputs` therefore calls `EstimateFee` per distinct
  `(amount, remaining_blocks)` pair — memoized, with `remaining_blocks` derived
  from `batch_expiry - block_height` and clamped to a minimum of 1 (zero would
  mean "full default lifetime" to the operator) — and sums the results.
- **A partial operator sum can never masquerade as a complete quote.** Missing
  chain height, a missing batch expiry or amount on any input, an
  `EstimateFee` failure, or an overflowing total discards the *entire* remote
  estimate and falls back to the batch-size-1 `localOnchainFeeFloor`, reported
  as `LOCAL_ONLY`. The one exception is an input the operator flags
  `below_dust_warning`: that fails the preview with `FailedPrecondition` rather
  than falling back, because substituting a local floor would hide an operator
  quote already known to be uneconomic.
- **Sweep-all is not affordable by construction.** The preview rejects a sweep
  whose leave output would drop below `max(dust_limit, 1)` after fees, the same
  way a bounded send is rejected when the selected total cannot cover amount
  plus fee.
- **Ledger-derived transitions are stamped with arrival time, not source
  time.** A projection carrying its source row's creation time would sort as
  older than the row it replaces and stay invisible to recency ordering,
  pollers, and subscriber payloads. `stampLateTransition` advances
  `updated_at_unix` past the stored row's value when the derived value does
  not, and clamps to the stored value so a stepped-back wall clock never
  regresses it.
- **Cooperative-leave EXIT fee**: at completion
  (`applyCooperativeLeaveForfeited`), the forfeited source VTXO's
  settlement carries the forfeit round's operator fee (from the daemon
  ledger via the `ListVTXOsByStatus` fee join), which is stamped onto
  `WalletEntry.fee_sat`. A sweep-all row (marked via
  `OnchainAddressRequest.sweep_all`, set by `leaveEntryStub`) also nets
  the fee back out of its gross pending amount, so every completed EXIT
  reads amount = destination-received, fee = cost on top.
- **Unilateral EXIT fee**: `applyUnrollStatus` applies the same shape on
  a COMPLETED unroll: `GetUnrollStatusResponse.exit_cost_sat` (the
  ledger's confirmed onchain_fee_paid exit leg) becomes `fee_sat` and is
  netted out of the row's gross VTXO amount. Zero cost (old daemon, or
  an exit predating exit-cost accounting) leaves the row untouched.
- **Onchain SEND is a one-shot**: after the intent is accepted the router
  immediately calls `JoinNextRound` so the queued leave intent is committed
  to the next round without a separate CLI step. If the implicit join fails,
  the error carries the explicit recovery hint (`ark rounds join`) so the
  leave intent — already queued in the round actor — is not stranded silently.
- **Refresh joins the round it queued.** `RefreshVTXOs` only reserves the
  inputs and queues the intent, leaving the round assembling, so `refresh`
  calls `JoinNextRound` after a non-dry-run result that queued at least one
  outpoint, and returns a join failure with its gRPC code. Without the join an
  expired VTXO stays reserved and is never re-issued. A dry run and an empty
  selection never join. A failed join is not rolled back: the daemon has no
  way to drop one queued intent, so the error says the refresh stays queued
  until the next round join or a daemon restart, whose orphaned-forfeit sweep
  releases the reservation. Retrying Refresh does not help, because the
  reserved VTXOs are no longer live.
- `ListView` defaults to Activity. Only Activity honors
  `pending_only` and `kinds`; those filters are ignored for VTXOs
  and Onchain.
- VTXOs view filters out terminal internal states (FORFEITED, SPENT,
  FAILED) so the wallet view stays focused on actionable VTXOs.
- The runtime's deadline overlay elevates stuck PENDING entries to
  FAILED with `failure_reason="timed_out"` BEFORE filtering, so a
  stuck row appears as FAILED even when the caller asks for
  `pending_only=false`.
- **DEPOSIT rows backed by the `wallet_utxo_created` ledger event**
  mirror the ledger confirmation status and are keyed
  `deposit-<address>` from the confirmed row's
  `TransactionHistoryEntry.boarding_address`; every UTXO paid to that
  address is SUMMED into one row (`sumDepositsByAddress`) so a reused
  address shows its total. `Deposit` does NOT project a row — allocating
  an address is not a pending deposit — it only returns that id so a
  caller can correlate the eventual confirmed row. Before confirmation,
  the in-process daemon address registry is correlated with zero-conf wallet
  UTXOs so the live overlay normally uses the same `deposit-<address>` id.
  Older embeddings and ambiguous multi-address balances retain the ephemeral
  aggregate `boarding-unconfirmed` fallback. Neither live overlay is projected
  into the store or resumable event log.
- **`Balance` projection** maps waverpc fields onto the wavewalletrpc
  shape: `confirmed_sat` is VTXO-only (`vtxo_balance_sat`),
  `pending_in_sat` sums `boarding_confirmed_sat +
  boarding_unconfirmed_sat + boarding_adopted_sat`, and
  `pending_out_sat` sums `boarding_pending_sweep_sat +
  vtxo_pending_sat + vtxo_unilateral_exit_sat`. The two VTXO buckets
  carry value locked in an in-flight round / OOR spend and in a
  unilateral on-chain exit; folding them into `pending_out_sat` keeps
  the balance from momentarily reading zero mid-refresh, mid-spend, or
  mid-leave. Confirmed-but-not-yet-boarded UTXOs must NOT inflate
  `confirmed_sat` (issue #502), and adopted-but-not-yet-live VTXOs
  must stay pending inbound until commitment confirmation (issue #542).
  `channel_sat` and `channel_spendable_sat` carry the wallet's Ark channel
  money. They must stay out of `confirmed_sat`: swaps and on-chain sends
  select VTXOs, and reach this money only through `freeFunds`. A wallet
  total is `confirmed_sat + channel_sat`.
  Optional remote credit enrichment has its own short deadline and degrades to
  the local satoshi snapshot with a warning when unavailable; a stalled credit
  connection must never hold an otherwise valid wallet refresh open
  indefinitely.

## Deep Docs

- [docs/wavewalletrpc_build.md](../docs/wavewalletrpc_build.md) — Build modes,
  make targets, what the wavewalletrpc tag enables.
- [docs/wavewalletdk_integration.md](../docs/wavewalletdk_integration.md) —
  How `sdk/wavewalletdk` wraps the same gRPC service for embedded hosts.
- [docs/swap_background_execution.md](../docs/swap_background_execution.md)
  — Daemon-side swap lifecycle the runtime composes over.
- [rpc/wavewalletrpc/CLAUDE.md](../rpc/wavewalletrpc/CLAUDE.md) — Proto schema
  and per-message invariants.
- [ARCHITECTURE.md](../ARCHITECTURE.md) — System-wide package map.

## Bounded canonical activity reads

Finite embedded activity batches join event positions to current canonical
rows. A captured ceiling bounds replay; the host persists explicit NextCursor
and deduplicates by canonical identity. Capturing a cursor does not reconcile
sources. Both direct SDK callbacks join shutdown before releasing the store.
See [finite activity reads](../docs/canonical-activity-batches.md).

## Targeted receipt classification

Invoice receipt lookup validates typed swap/credit sources, original admission
time, Bitcoin invoice/hash/principal and current canonical status. It projects
through the existing sink; differing source/canonical snapshots remain pending.
Raw Ark inventory, assets, deposits and internal funding are outside this seam.
See [receipt sources](../docs/lightning-receipt-source.md).

## Warm receipt windows

Host mode transitions retain the daemon and join ingress ownership. Restricted
pumps validate full batches before waiter delivery; request provenance comes
from send-time registration. Targeted resume only re-arms existing receives.
See [warm invoice recovery](../docs/mobile-receipt-window.md).

## Amountless invoice sends

Invoice prepare accepts a positive caller `amt_sat` when the signed invoice
omits its amount. It preserves fixed invoice amounts and carries the chosen
amount in both quote and single-use dispatch. Credit actors retain their full
principal before dispatch. See [amountless invoices](../docs/amountless-invoices.md).
