# chainsource

## Purpose

Chain backend abstraction layer providing a blockchain interface for fee
estimation, broadcasting, and event-driven monitoring of confirmations, spends,
and new blocks. Exposes a full actor message hierarchy for bidirectional actor
communication alongside the raw registration API.

## Key Types

- `BlockHeaderSource` — Optional backend interface:
  `BlockHeaderByHeight` returns the best-chain header at a height. The
  Esplora and neutrino backends implement it; the asset engine
  verifies proofs against it.
- `ChainBackend` — Interface: `EstimateFee`, `BestBlock`, `BroadcastTx`,
  `TestMempoolAccept`, `RegisterConf/Spend/Blocks`, `SubmitPackage`,
  `Start/Stop`. Implemented by `chainbackends`, `btcwbackend`, `lwwallet`.
- `ChainSourceActor` — Actor registered under `ChainSourceKey`; dispatches
  each RegisterConf/RegisterSpend/SubscribeBlocks request to a dedicated
  sub-actor (`ConfActor`, `SpendActor`, `BlockEpochActor`).
- `ChainSourceMsg`/`ChainSourceResp`, `ConfMsg`/`ConfResp`,
  `SpendMsg`/`SpendResp`, `EpochMsg`/`EpochResp` — Sealed request/response
  interfaces for the top-level actor and its three sub-actor kinds
  (e.g. `RegisterConfRequest`, `SubscribeBlocksRequest`,
  `SubmitPackageRequest`, each with a matching `...Response`).
- `ConfirmationEvent`, `SpendEvent`, `BlockEpoch` — Notification payloads,
  delivered via a buffered channel on the returned `*Registration` or, when
  `NotifyActor` is set on the request, an actor `Tell`.
- `MapConfirmationEvent`/`MapSpendEvent`/`MapBlockEpoch` — Generic adapters
  wrapping a target `TellOnlyRef[Out]` so callers can subscribe with their
  own event type instead of the chainsource one.
- `IsIgnorableBroadcastError`, `IsIgnorableMempoolRejectReason` — Classify
  "already known/confirmed" rebroadcast errors/reject reasons as non-fatal.
  The classifier prefers typed `btcwallet/chain` sentinels and keeps its
  fallback substring list limited to messages that identify the submitted
  transaction.

## Relationships

- **Depends on**: `baselib/actor` (ActorSystem, ActorBehavior, ServiceKey),
  `build` (logger-from-context helper).
- **Depended on by**: `round`, `vtxo`, `wallet`, `fraud`, `txconfirm`,
  `unroll` (monitoring), `chainbackends`, `btcwbackend`, `lwwallet` (each
  implements `ChainBackend`), `waved` (wiring).

## Invariants

- Each monitoring request spawns a dedicated sub-actor (no shared state between
  monitors).
- Registration channels are buffered. A closed block queue can represent
  slow-consumer overflow and an omitted reorg. Conf/spend finality must re-arm
  and refresh the live tip instead of synthesizing Done from its buffered
  heights after detecting closure.
- Confirmation sub-actors support two notification modes: Future-based (blocking
  await) and actor-based (async `Tell` via `NotifyActor`). Callers use the actor
  mode when blocking inside a durable actor transaction is unsafe.
- **A closed conf/spend stream fails a Future but heals an actor-mode watch.**
  The lnd backend closes every stream on a restart or gRPC reset. An actor-mode
  `ConfActor`/`SpendActor` first applies the Reorged/Done signals the old
  stream queued, then re-registers the same watch on its monitor goroutine with
  capped backoff (`ReconnectBackoff`, 1 s to 30 s) until it succeeds or its
  context ends. Unregistration and shutdown both cancel that context, so a
  stopped watch is never re-armed. The replacement replays the spend or
  confirmation if it still stands, so the subscriber may see it twice;
  finality counts only from the replayed event.
- **A spent input is not proof the broadcast succeeded.** Only evidence that
  identifies the submitted transaction as already known or confirmed is
  ignorable. A message that merely says an output is spent is ambiguous
  because a conflicting transaction may have spent it. `handleBroadcastTx`
  falls back to `TestMempoolAccept` for read-only evidence and propagates the
  publication error when the backend cannot provide that evidence. An
  insufficient-fee error is not a duplicate, and an allowed mempool dry run
  proves only that a transaction could be accepted, not that it was published.
- **An actor-mode subscription dies with its notify target.** In actor mode the
  `NotifyActor` ref *is* the subscription's owner, so when a `Tell` fails with
  `actor.ErrActorTerminated` or `actor.ErrMailboxClosed`, `BlockEpochActor`
  cancels its own component-owned context and returns instead of logging a
  warning per block forever. Transient `Tell` errors are still only logged and
  retried on the next epoch — only the two "this ref can never accept
  anything again" sentinels end the subscription.

## Deep Docs

- [ARCHITECTURE.md](../ARCHITECTURE.md) — System-wide package map.
