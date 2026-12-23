# sdk/swaps

## Purpose

High-level client SDK for Lightning-to-Ark (receive) and Ark-to-Lightning
(pay) atomic swaps via virtual HTLCs (vHTLCs). Orchestrates two durable
FSM-driven flows using the Loop FSM engine, coordinating with a remote
swap server and the local Ark daemon to fund, claim, or refund on-chain
vHTLCs. With `NewSwapClientWithStore`, persists every state transition in
an isolated SQLite database; `NewSwapClient` retains state in memory.
`StartReceiveViaArkChannel` issues a separate invoice for settlement on an
existing active channel. `StartReceiveViaLightning` uses ordinary swap settlement.
Also handles same-Ark (in-Ark) vHTLC settlement where sender and receiver
settle a vHTLC inside the same Ark instance without bridging through
Lightning.

## Key Types

For field-level detail, use `go doc github.com/lightninglabs/wavelength/sdk/swaps.<Symbol>`.

- `SwapClient` — top-level entry point. Constructed via `NewSwapClient`
  (no persistence) or `NewSwapClientWithStore` (SQLite-backed). Holds
  an `OutSwapEventReceiver` overridable via
  `SetOutSwapEventReceiver` and an optional daemon-owned
  `ArkChannelPaymentBridge` installed via
  `SetArkChannelPaymentBridge`.
- `SwapClient.CheckArkChannels` calls the swap transport's `GetInfo` for
  explicit channel operations. A disabled hub, missing discovery RPC or
  mismatched network fails before allocating a receive route. Ordinary
  invoices and recovered sessions skip this check.
- `PaySession` — Ark-to-Lightning pay FSM:
  `Created → SwapCreated → FundingInitiated → VHTLCFunded →
  WaitingForClaim → Completed` (or `Expired` / `RefundInitiated →
  Refunded` / `NeedsIntervention` / `Failed`).
- `ReceiveSession` — Lightning-to-Ark receive FSM:
  `Created → InvoiceCreated → HTLCEventAccepted → VHTLCFunded →
  ClaimInitiated → Completed` (or `Expired` / `NeedsIntervention` /
  `Failed`). `HTLCEventAccepted` becomes authoritative after the configured
  persistence step succeeds. With a store it is a crash-durable checkpoint,
  so funding detection resumes without re-driving mailbox delivery.
  A channel-enabled receive may
  instead move directly from `InvoiceCreated` to `Completed` after an active
  channel is recorded and its private hold invoice is settled.
- `MailboxOutSwapEventReceiver` — mailbox-backed receiver. Pulls
  out-swap HTLC events from a `mailbox/pb` edge keyed by a per-session
  mailbox ID derived from the client identity key and payment hash.
  Implements both `OutSwapEventReceiver` and
  `IncomingVHTLCEventReceiver`. Drives `AckUpTo` only after the
  caller durably accepts the event.
- `ReceiveAuthKey` — interface combining
  `keychain.SingleKeyMessageSigner` and `sphinx.SingleKeyECDH`. Used
  to sign receive invoices and decode the forwarded final-hop onion.
  Backed by `daemonReceiveAuthKey`, which delegates to `DaemonConn`
  RPCs rather than holding a raw private key in the SDK.
- `IncomingVHTLCNotification` — unified type carrying either a
  Lightning-backed `OutSwapHtlcEvent` or a same-Ark `InArkHtlcEvent`,
  plus `AckCursor` and an `Ack` hook.
- `InArkHtlcEvent` — same-Ark vHTLC event (payment hash, amount,
  sender pubkey, vHTLC config, optional indexed outpoint/amount).
  A credit-shaped event additionally carries `RequestedAmountSat` +
  `AttachedCreditSat`: the swap server funds the padded vHTLC of a
  credit-attach receive, the session validates the triplet like the
  out-swap path, and (unlike the legacy direct p2p rail) still sends
  the out-swap ACK that gates the server's funding.
- `OutSwapHtlcNotification` — wraps a mailbox `OutSwapHtlcEvent`
  with `AckCursor` and `Ack`.
- `IncomingVHTLCEventReceiver` — interface for receivers that
  handle both Lightning-backed and same-Ark vHTLC events; implemented
  by `MailboxOutSwapEventReceiver`.
- `SettlementType` — Identifies the selected rail:
  `SettlementTypeLightning`, `SettlementTypeInArk`,
  `SettlementTypeCredit`, `SettlementTypeMixed`, and
  `SettlementTypeArkChannel`. The Ark-channel value is a receive outcome; pay
  quote validation rejects it.
- `ArkChannelPaymentBridge` — Narrow daemon-owned boundary with prepare,
  register, wait, settle, and cancel operations for an incoming payment. The
  SDK owns receive orchestration and persistence, while the daemon and lnd own
  the native invoice and preimage release on the registered channel.
- `Store` — isolated SQLite persistence. Runs its own migration table
  (`swap_client_schema_migrations`) separate from the main daemon DB.
- `SwapServerConn` / `GRPCSwapServerConn` — remote swap-server gRPC
  (`RequestChannelID`, `CreateInSwap`). Built by `NewGRPCSwapServerConn`
  (optional variadic credit signer), `NewRESTSwapServerConn`
  (unauthenticated, send-only), or `NewAuthenticatedRESTSwapServerConn`.
- `CreditAccountAuthorizationSigner` — `func(ctx, accountKey []byte,
  requestDigest [32]byte, expiresAtUnix int64, nonce [32]byte)
  (*schnorr.Signature, error)`. Signs one canonical account request with the
  wallet identity key; the signer must reject `accountKey` unless it names
  that identity key. Production implementation is
  `waved.RPCServer.SignCreditAccountAuth`, wired by `swapclientserver`.
- `DaemonConn` — wallet operations (OOR sends, VTXO lookups, key
  queries, receive-auth signing/ECDH, VHTLC recovery arm/escalate/
  cancel, forfeit signing) provided by the Ark daemon. Includes
  `ReceiveAuthKey`, `SignReceiveAuthMessage[Compact]`,
  `ReceiveAuthECDH`, and `SignVTXOForfeit`.
- `InvoiceCreator` — BOLT-11 invoice building interface; `CreateInvoiceWithKey`
  for invoices signed with a `ReceiveAuthKey`. `InvoiceGenerator` is the
  production implementation (delegates to lnd's `invoicesrpc.AddInvoice`);
  `DirectInvoiceCreator` and `NewEphemeralInvoiceGenerator` are
  source-compatible wrappers around it. Creators can report their final
  hop delta with `MinFinalCLTVDelta()`. Only include it in a receive
  request when discovery confirms support, before signing that request.
  Omit the field for unknown creators and older peers.
- `PayState` / `ReceiveState` — typed FSM enums with `IsTerminal()` /
  `String()`. `ReceiveState` includes `ReceiveStateHTLCEventAccepted`.
- `VHTLCConfig`, `InSwapConfig`, `RouteHint` — server-negotiation
  DTOs. `SwapSummary` — flat list view for persisted sessions; receive rows
  include `ChannelID` for the existing channel and `ReservedSCID` for the
  virtual SCID advertised in the invoice.
- `ReceiveResult` — Successful receive result. Channel settlements return a
  nonzero `ChannelID` and `SettlementTypeArkChannel`; vHTLC settlements return
  their claimed `VTXOOutpoint` instead.
- `RecoveryPolicy` / `DefaultRecoveryPolicy` — governs auto-escalation
  from cooperative vHTLC retry to daemon-owned on-chain recovery
  (arm/escalate/cancel via `DaemonConn`'s VHTLC recovery RPCs). Also
  supplies the receive-side timing admission budget:
  `ExitAncestryDelayBlocks` (default
  `DefaultRecoveryExitAncestryDelayBlocks` = 72 — the conservative
  block budget for confirming the vHTLC's commitment-tree and OOR
  ancestry before its own claim CSV starts) and
  `MinRecoveryMarginBlocks` (default `DefaultRecoveryMinMarginBlocks`
  = 12). `WithDefaults()` fills any zero field.
- `ForfeitSignaturePayload` / `ForfeitParticipantSignature` /
  `OutSwapForfeitSignatureReceiver` / `OutSwapForfeitSignatureNotification`
  — server-pushed out-swap vHTLC refresh signing requests.
  `ForfeitSignaturePayloadFromVTXORequest` converts the `vtxo` package's
  connector-bound sign request into the swap-server transcript shape;
  `SignVTXOForfeitRequestFromPayload` maps it back to the daemon's local
  signing RPC.
- `CreateCreditRequest` / `RedeemCreditRequest` / `CreditOperation` /
  `CreditRedemption` / `CreditSnapshot` / `CreditLedgerEntry` —
  server-authoritative "credit" account (a dust-clearing sat balance,
  not a VTXO) accessed via `SwapClient.CreateCredit` / `RedeemCredit` /
  `ListCredits`; requires the configured `SwapServerConn` to also
  implement the unexported `creditServerConn` interface.
- `OutSwapMailboxID` — derives a per-receive mailbox ID from the
  client identity key and invoice payment hash.
- Error sentinels (exported): `ErrSwapExpired`, `ErrSwapRefunded`,
  `ErrSwapSummaryNotFound`. Internal classifiers
  (`interventionError`, `failureError`, `retryableActionError`) live
  in `errors.go`.

## Relationships

- **Depends on**: `lib/arkscript` (vHTLC policy + claim/refund
  tapscript paths, plus the shared `VHTLCTiming` admission model),
  `arkchannel` (channel identifiers returned by the payment bridge),
  `sdk/ark` (type aliases), `swaprpc` (gRPC stubs),
  `vtxo` (forfeit sign-request conversion), `mailbox/pb` (edge
  pull/ack), `serverconn` + `serverconn/mailboxpull` (`CompoundMailboxID`,
  `PubKeyMailboxID`, mailbox pull backoff), `db` + `db/migrate` +
  `db/sqlc`, `sdk/swaps/sqlc`, `rpc/restclient` (REST swap-server conn),
  `loop/fsm` (FSM engine), `lightning-onion` (Sphinx ECDH).
- **Depended on by**: `swapclientserver` (RPC surface backing the
  daemon's `pay`/`receive`/credit gRPC and CLI commands).

## Sends / Receives

Both FSMs tick via `loopfsm.StateMachine.SendEvent(ctx, OnAdvance,
nil)`. Pay calls `DaemonConn.SendOORWithPolicyOptionsDetails` with the
stable `in-swap-funding:<payment_hash>` key and buffered admission
deadline to fund and
`SendOORWithCustomInputs` to refund. Receive calls
`SendOORWithCustomInputs` to claim via the preimage spend path.

Receive waits for either a Lightning-backed out-swap event or a
same-Ark vHTLC event: if `outEvents` implements
`IncomingVHTLCEventReceiver`, `WaitIncomingVHTLC` is called;
otherwise the flow falls back to `WaitOutSwapHtlc` and converts the
result into an `IncomingVHTLCNotification`.

Explicit channel receive installs a private hold invoice and registers its hash,
amount, and virtual SCID with the hub before it publishes the invoice. The hub
must return an active channel ID. The SDK waits for acceptance on that exact
channel; it never starts a vHTLC listener for the same invoice.

## Invariants

- `mutateAndPersist` is the only way to change session state — it
  snapshots before mutation and rolls back on store failure. **Never
  write `s.state = …` directly outside this wrapper.**
- OOR session IDs must be persisted before transitioning; failure
  wraps in `newRetryableActionError` so the FSM retries rather than
  advancing past a durable boundary.
- Pay-side funding transport failures and incomplete replay metadata remain
  retryable in `FundingInitiated`. Every retry uses the same payment-scoped OOR
  key, and the exact recipient outpoint is required before funding metadata is
  persisted or refund recovery is armed.
- Once the buffered funding admission deadline closes, pay-side retries set
  `ExistingOnly`: an existing keyed winner is recovered and protected, a
  daemon `NotFound` expires the swap, and unavailable or pending results remain
  retryable. A post-deadline reconciliation must never admit a new vHTLC.
- **An inconclusive live observation must not end the claim wait.**
  `waitForClaimPreimage` treats a `retryableActionError` from
  `tryCooperativeRefund` as "keep polling": it logs at debug and falls
  through to the locktime check and the next tick. Only a refund that
  actually completed (`refunded` true *and* a nil error) returns. A pending
  or unavailable funding lookup is not evidence that the vHTLC is unfunded,
  so it may neither abort claim monitoring nor authorize a refund.
- **An accepted refund stays authoritative while indexing catches up.**
  `completeRefund` wraps an `observeRefundOutput` failure in
  `newRetryableActionError` only while `refundSessionID` is empty. Once a
  cooperative refund has been co-signed, the durable OOR session —
  reconciled by `reconcilePayRefundSession` — decides the outcome, and a
  refund output the indexer has not materialized yet must never trigger a
  second submission.
- The store is optional — both `NewSwapClient` and
  `NewSwapClientWithStore` are valid; `persist()` is a no-op when
  `store == nil`. A successful mutation is authoritative in both modes, but
  only a stored mutation survives a process crash.
- Amount mismatch on a live vHTLC triggers `RefundInitiated` (pay) or
  `Failed` (receive) **immediately** — never `NeedsIntervention`.
- `NeedsIntervention` is reserved for anomalous server behavior
  (e.g., vHTLC spent without a matching preimage). It is applied where the
  condition is detected, so every caller of the same lookup inherits it,
  including the claim-send and restored-claim paths.
- **A receive claim lookup failure is never a claim outcome.** The restored
  `ClaimInitiated` reconciliation wraps indexer lookups in
  `newRetryableLookupError`, and the daemon calls that prepare the claim
  destination and arm claim recovery wrap their transport failures in
  `newRetryableActionError`. Both keep the durable row claimable instead of
  persisting `Failed`, while an error that already carries an intervention
  classification passes through unchanged.
- **A failed block-height lookup is never chain state.** Every height-dependent
  timing check either retries (`newRetryableActionError`) or defers its
  absolute deadline, never proceeding on a substituted or zero height.
  Claim monitoring still applies its wall-clock deadline and persists refund
  intent when that deadline expires. GetInfo-backed identity and operator-key
  lookup failures during pay and receive setup also remain retryable.
- `PaySession` / `ReceiveSession` are NOT goroutine-safe; `Wait`,
  `Claim`, `WaitForFunding`, and `State` must not be called
  concurrently.
- Preimage extraction uses a multi-strategy scan of finalized
  checkpoint PSBTs (final witness, condition witness, taproot spend
  sig) to tolerate indexer-version differences. Only accepted when
  `SHA256(preimage) == paymentHash`.
- Mailbox `Ack` must be called only after the caller has validated the event
  and crossed its configured persistence step. `AckCursor` is
  `eventSeq + 1`; the accepted state is crash-durable only with a store.
- A receive session must not sign an out-swap forfeit refresh before funding
  is authoritative. The request payment hash, vHTLC outpoint, amount, script,
  and policy template must match the funded session exactly, and the policy
  template must contain that same payment hash. Rejected requests remain
  unacknowledged so mailbox retry can re-deliver them after funding crosses
  the configured persistence step. That record survives a crash only with a
  store.
- `ReceiveAuthKey` signing/ECDH is always delegated to the daemon;
  the SDK never holds the raw private key for receive-auth.
- Keep the payment bridge installed to recover existing invoices. Only
  explicit channel receives need admission; ordinary receives never use it.
  Channel registration must succeed before the caller receives the invoice.
  Expiry or cancellation releases the registration and the private hold invoice.
- The channel ID is persisted at registration. After lnd accepts the HTLC
  on that channel, the SDK records `SettlementTypeArkChannel` before
  releasing the preimage. A restart retries that settlement decision.
- Receive rows encode `reserved_scid` as 8-byte big-endian data and
  `channel_id` as 32 bytes; empty values mean unset. Row restoration rejects
  any other width. Migration 5 also stores
  `channel_receive_enabled` so ownership survives restart.
- `SettlementTypeArkChannel` is receive-only. `validateInSwapPreview` and
  `validateInSwapQuote` reject it for Ark-to-Lightning pay quotes.
- Error sentinels (`ErrSwapExpired`, `ErrSwapRefunded`,
  `ErrSwapSummaryNotFound`) are exported; callers use `errors.Is`.
- The credit ledger is server-authoritative; local state only records
  what the wallet asked for. Always treat `ListCredits` as the source
  of truth after a retry or restart, not any locally cached operation.
- `RecoveryPolicy.MaxFeeRateSatPerKW` is captured at arm time and
  stored on the recovery row, so a later, looser default cannot
  silently raise the exit-spend fee cap for an already-armed job.
- **vHTLC timing is validated at the admission boundary, via
  `lib/arkscript`.** `vhtlcTiming(VHTLCConfig)` projects the wire DTO into
  `arkscript.VHTLCTiming`. Pay-side `createSwap` calls `ValidateOrder()`
  before it will fund. Fresh pay-side funding calls `ValidateRefundWindow`
  with one-week CLTV and sender-only CSV limits; previously initiated funding
  still reconciles, but an out-of-window legacy session can only query an
  existing keyed transfer.
  Receive-side `validateReceiveClaimWindow` calls
  `ValidateClaimWindow` with the current daemon height and the recovery
  policy's `ExitAncestryDelayBlocks` / `MinRecoveryMarginBlocks`, at the
  moment a server event first asks the receiver to accept a policy. Never
  re-derive these thresholds locally — the shared model is the one place
  the branch ordering and window arithmetic live.
- **A retryable backend failure must not durably reject a swap.**
  `validateReceiveClaimWindow` wraps `BlockHeight` errors (and a missing
  daemon conn) in `newRetryableActionError`, and
  `failReceiveTimingAdmission` returns those untouched instead of calling
  `failTerminal`. Only a timing tuple actually evaluated against chain state
  fails the session. A node that cannot reach its backend is not a node
  holding a bad vHTLC.
- **Pre-funded in-Ark claims are warned about, not rejected.** For a
  credit-shaped `InArkHtlcEvent` (`RequestedAmountSat > 0 ||
  AttachedCreditSat > 0`) a bad claim window fails the session, because the
  rejection lands *before* the ACK that triggers server-side funding. For a
  legacy direct-p2p in-Ark event the sender has already funded the vHTLC, so
  refusing it cannot undo the exposure and would only forfeit a still-available
  cooperative claim: the session logs `Receive vHTLC has limited recovery
  window` at warn (or debug when the window could not be evaluated) and
  proceeds. Out-swap HTLC events always fail closed — nothing is funded yet.
- `SwapClient.waitForVHTLC` returns the full `*VTXOInfo` (not a detached
  outpoint/amount pair) so funding validation sees the whole observed VTXO;
  `validateReceiveFunding` requires it to be non-nil.
- **Account-scoped requests are signed, and the signature is per request.**
  `authorizeCreditAccountRequest` stamps a fresh `CreditAccountAuthorization`
  (1 min TTL, 32 bytes of `crypto/rand` nonce) onto `RequestChannelId`,
  `CreateInSwap`, `QuoteInSwap`, `CreateCredit`, `RedeemCredit`, and
  `ListCredits` before they go out. It is not memoized the way the mailbox
  auth signature is: the digest commits to the whole request body, so it
  changes with every call by construction.
- **`RequestChannelID` always requires a signer; the in-swap paths require
  one only when an account key is supplied.** A send-only caller that never
  touches credits can construct an unauthenticated conn, but a receive route
  is account-scoped and fails closed with "credit account authorization
  signer is required" rather than reaching the server unsigned. A nil
  signature from a present signer is likewise rejected.
- `authNow` and `authRand` are struct fields (production values installed by
  `newSwapServerConn`) so tests can pin the expiry and nonce; production code
  must not reach past them to `time.Now` / `crypto/rand` directly.

## Seed Recovery Contract

`RecoverableSwapPageServerConn` adds audience discovery and bounded listing
without expanding the core connection interface. Fetch
`GetSwapRecoveryInfo` over authenticated TLS, compare the genesis hash with
local chain parameters, and sign each exact page. The server verifies its
own daemon identity and network, not caller-supplied audience values.
`ListRecoverableSwaps` is only the legacy default first-page wrapper.

REST creation probes `GetSwapRecoveryInfo` before signing requests that carry
recovery metadata. A missing route (HTTP 404) or `Unimplemented` omits those
fields before account authorization, since old JSON gateways discard them.
Other errors propagate without retrying creation or downgrading ownership.
Missing REST recovery discovery is optional during restore. Legacy swaps stay
usable but do not gain server-backed seed recovery. gRPC needs no creation
probe because protobuf preserves unknown fields.

A page defaults to 100 rows and cannot exceed 500. Ordering is direction,
then payment hash. Keep the continuation token opaque, stop at an empty
token, and start each new scan with an empty token. There is no creation-time
or expiry cutoff for potentially late-funded in-swaps. The server excludes
unfunded out-swaps and open receive intents: recovery supports funded
vHTLCs, not resuming unpaid invoices or the invoice/ACK handshake. Those
invoices time out and fail back. Clients must validate live funding and
script ownership independently before reconstructing durable swap sessions.

`RecoverSwapserverVHTLCs` requires a configured swap store and persists new
pay sessions at `RefundInitiated` and receive sessions at `VHTLCFunded`.
Never reconstruct a pay session at `Created` or a funding state. Normal
workers retry exact-checkpoint cooperative refunds, wait for timeout maturity,
and attempt cooperative claims before the opt-in exit policy. Availability
flags are hints; the server must still authorize each exact refund spend.
Cooperative claim attempts stop at the refund safety cutoff without revealing
the preimage. New automatic exits require a readable height and enough time
for ancestry plus claim CSV before the refund leaf opens. Deadline pressure
uses the latest viable exit start, not the refund height. Too-late live
hashlocks remain pending for explicit intervention; refund maturity alone does
not prove a spend, and manual exits still require operator assessment.
Restored receives require live funding to equal the advertised vHTLC total,
including attached credit, before deriving a preimage or admitting a session.
Matching daemon jobs are looked up through the unique request-ID index,
including terminal jobs; restore never lists every job for each server row.
Recovery counters count restored sessions, not completed settlement.
Existing local sessions retain ownership. Matching terminal daemon recovery
jobs require explicit intervention before retry; do not allocate a different
destination against their deterministic request ID or reactivate cancellation.

Owner proofs are timestamp-bounded bearer credentials under
`wavelength-swap-recovery-owner-v1`. Identical retries remain valid; the
nonce is a salt, not a consumed challenge. Never log proofs. Each list proof
binds the compressed server identity, genesis hash, raw page size (including
zero), and exact token. No prerelease domain compatibility is supported.

For an lnd-backed wallet, `waved` restricts its public identity-signing RPC
to this tag and derives preimages internally. This is an application policy,
not an lnd signer restriction. Access to lnd's raw `SignMessage` or
`DeriveSharedKey` APIs can bypass that policy: a caller can sign owner
proofs or derive preimages from public recovery parameters and the wallet's
keys. Treat those signer credentials, and any remote signer, as trusted
wallet-secret access. Do not expose them to the swap server or untrusted
plugins. See [seed restore](../../docs/seed_restore_recovery.md).

## Deep Docs

- [docs/swap_system.md](../../docs/swap_system.md) — Full walkthrough of
  the vHTLC swap system, from CLI to wire.
- [docs/credit_system.md](../../docs/credit_system.md) — Credit ledger
  semantics and dust-clearing model.
- [ARCHITECTURE.md](../../ARCHITECTURE.md) — System-wide package map.

## Payer-chosen invoice amounts

`QuotePayViaLightningWithAmount` and `StartPayViaLightningWithAmount` carry
the whole-satoshi payer amount separately from the signed invoice. Quote and
config validation bind the returned principal to it. Schema 3 retains this
amount in immutable pay authorization before remote admission and reloads it on
session reconstruction. Fixed invoices normalize to the existing zero-override
wire contract. See [amountless invoices](../../docs/amountless-invoices.md).

## In-Ark Taproot Asset Invoices

Same-Ark direct vHTLC BOLT-11 Taproot Asset invoices settle inside one Ark
instance without external Lightning routing:

- Optional extension interfaces keep existing mock `DaemonConn`,
  `SwapServerConn`, and `InvoiceCreator` implementations source-compatible:
  `AssetDaemonConn` (implemented by `*sdk/ark.Client` and forwarded by
  `swapclientserver`'s `liveOperatorDaemonConn`), `AssetSwapServerConn`
  (implemented by `*GRPCSwapServerConn`), and `InArkAssetInvoiceCreator`
  (implemented by `*InvoiceGenerator` and `*DirectInvoiceCreator`).
- Receiver (`StartReceiveAssetInArk` / `ReceiveAssetInArk`): preflights
  daemon readiness (`CheckInArkAssetSwapReadiness`) before registering an
  in-Ark-only receive intent via `RequestAssetChannelID` with a receiver-signed
  `asset_terms_signature` (`wavelength-in-ark-asset-terms-v1`), creates a
  signed, amountless, route-hint-free BOLT-11 invoice via
  `CreateInArkAssetInvoiceWithKey`, rejects unsafe claim recovery windows and
  expiring batches before revealing the preimage, composes the accepted vHTLC
  policy with `event.TaprootAssetRoot`, requires cryptographically verified
  funding via `WaitIndexedAssetVTXO` before arming recovery or releasing the
  preimage, never terminally fails after funding is verified on refresh lookup
  errors, and claims via `composedPolicy.ClaimPath(preimage)` +
  `SendAssetOORWithCustomInputs` with a persisted `claim_attempt` counter that
  rotates only after proven pre-PONR failures.
- Sender (`QuotePayInArkAsset` / `StartPayInArkAsset` / `PayInArkAsset`):
  requires amountless invoices, verifies the receiver's
  `asset_terms_signature` against the BOLT-11 destination pubkey at both quote
  and create time, preflights daemon readiness and persists a durable asset
  pay authorization before `CreateInSwap`, funds via
  `SendAssetOORWithPolicyOptionsDetails`, verifies `RecipientPkScript` matches
  `composedPolicy.PkScript()`, arms asset refund recovery immediately from
  `RecipientCarrierSat` returned by `SendAssetOOR` without waiting on the
  operator indexer, publishes composed metadata best-effort via
  `PublishInArkHTLC` inside `WaitingForClaim` (never gating claim observation
  or locktime refunds), observes claim preimages via
  `WaitIndexedVTXOWithAssetRoot` + `GetIndexedOORSessionWithPolicy` (using a
  standard participant `script_scope` proof), and refunds at `RefundLocktime`
  using a verified sealed package from `WaitIndexedAssetVTXO` +
  `composedPolicy.RefundWithoutReceiverPath()` +
  `SendAssetOORWithCustomInputs` with a persisted `refund_attempt` counter.
- Plain Bitcoin `QuotePayViaLightning*` / `StartPayViaLightning*` reject asset
  server responses, and receive sessions reject cross-rail Bitcoin/asset HTLC
  events.
- Schema 6 adds `asset_ref`, `asset_amount`, and `taproot_asset_root` to
  `receive_swaps` and `pay_swaps`, `claim_attempt` to `receive_swaps`,
  `htlc_published` and `refund_attempt` to `pay_swaps`, and `asset_ref` /
  `asset_amount` to `pay_authorizations`.
