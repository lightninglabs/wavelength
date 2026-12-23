# waved

## Purpose

Top-level daemon orchestrator that wires the wallet backend, mailbox
transport, chain backend, database, and all domain actors into a running
system with a gRPC API.

`ListRounds` and `WatchRounds` expose the assembly waiting reason and selected
batch window from the FSM state snapshot. `round_key` distinguishes temporary
attempts; the watcher compares metadata as well as state.

## Key Types

For field-level detail, use `go doc github.com/lightninglabs/wavelength/waved.<Symbol>`.

- `Server` — main daemon. Owns the wallet, DB, chainsource actor, gRPC
  server, and `ActorSystem`. Caches `localMailboxID` (pubkey-derived),
  `authSigHex` (Schnorr auth), `clientKeyDesc` (the stable daemon identity
  descriptor, behind `clientKeyDescMu`), `mailboxAuthSigs` (per-recipient
  mailbox auth signature memo, behind `mailboxAuthSigsMu`), the Ark channel
  process (`arkChannelController`, `arkChannelMailboxRuntime`, and
  `arkChannelPeerIngress`, behind `arkChannelMu`), and a single
  `clk` (`clock.Clock`) shared by all sub-stores for deterministic time
  injection.
- `RPCServer` — implements the local gRPC `DaemonService` and
  `MacaroonService`. Most write RPCs
  (`Board`, `SendVTXO`, `SendOOR`, `SweepBoardingUTXOs`, `SendOnChain`)
  validate input locally then `Ask` the relevant actor; `GetRound` and
  `ListVTXOs` merge live actor state with persisted SQL rows, while
  `GetFeeHistory` and `ListTransactions` are pure SQL reads
  (`rpc_fees.go`). `GetFeeHistory` has two page modes. Setting
  `after_entry_id` or `event_types` selects ascending cursor mode. Otherwise
  it uses the legacy newest-first offset mode. A request that mixes a
  non-zero `offset` with cursor fields is rejected with `InvalidArgument`.
  The Ark channel funding RPCs in
  `rpc_ark_channel_oor.go` reserve, reconcile, validate, commit, or abort a
  channel OOR. `ExportOORRecoveryPackage` in
  `rpc_ark_channel_recovery.go` exports its immutable recovery lineage.
- `Config` — daemon configuration: wallet backend selection, mailbox/chain
  backend wiring, `OORConfig`/`OORLimitsConfig` (receive safety caps),
  `UnrollConfig` (unilateral-exit fee-bump cadence and cap), `HealthConfig`
  (the opt-in probe listener), and
  `MaxOperatorFeeSat` (the #270 seal-time fee-cap validated in
  `Config.Validate()`).
- `HealthConfig` (`health.go`) — opt-in, macaroon-free HTTP listener serving
  only `GET /readyz` and `GET /livez`. `ListenAddr` enables it; empty (the
  default) disables health serving entirely. It exposes no wallet data and no
  RPC methods, which is what makes serving it unauthenticated acceptable —
  bind it to loopback or a private network anyway.
- `WalletState` — `None` / `Locked` / `Ready` wallet lifecycle.
- `WalletRecoveryResult` — counters returned by the in-process,
  post-unlock recovery hook.
- `UnrollConfig` / `OORConfig` — subsystem tunables; see `Config.Validate()`
  for the invariants each enforces.
- `ArkChannelController` — Process boundary served through
  `arkchannelrpc.ArkChannelService`. It combines channel creation,
  inspection, close, payment, and incoming-payment operations.
- `NativeArkChannelController` — Concrete client or hub endpoint. It owns
  one durable `arkchannel` state machine and one modular lnd channel and
  payment endpoint.
- `ArkChannelControllerConfig` — Wallet, store, chain, OOR, unroll,
  authenticated peer-transport, identity-key, and process-lifecycle
  dependencies for one native endpoint.
- `ArkChannelRecoveryController` — Endpoint-local archive, spend watcher,
  and unroll-preparation boundary used when a virtual channel must be put on
  chain.
- `ArkChannelRecoveryRuntime` — The same recovery boundary composed for a
  host, such as the hub, that owns its database, chain backend, and wallet.

## Relationships

- **Depends on**: `baselib/actor`, `btcwbackend`, `chainbackends`,
  `chainsource`, `lib/actormsg`, `db`, `ledger`, `round`, `txconfirm`,
  `unroll`, `vtxo`, `wallet`, `walletcore`, `oor`, `serverconn`, `indexer`,
  `arkrpc`, `lndbackend`, `fraud`, `gateway`, `rpc/restclient`,
  `vhtlcrecovery`, `vhtlcrecovery/coordinator`, `vhtlcrecovery/unrollpolicy`,
  `arkchannel`, `arkchannel/oorbridge`, `arkchannel/unrollbridge`,
  `lnruntime`, `rpc/arkchannelrpc`, `chainfees`.
- **Depended on by**: `cmd/waved`.

## Invariants

- `lndUnrollWallet.FeeInputConfirmed` forwards the selected CPFP fee coin to
  the boarding backend's active-chain confirmation check. A stale wallet
  listing must not make an orphaned coin eligible for a signed child.

- Indexed VTXOs pass `vtxo.IndexedAncestryFromRPC` before new acceptance.
  It verifies signed tree/transaction paths to the exact target outpoint,
  value, and script. OOR inventory includes `ancestry_packages` to connect
  round leaves to the target. Sweep expiry is then derived separately from
  locally confirmed batch outputs. A valid unrelated batch cannot authorize
  a received target. Existing persisted live rows are outside this check.

- The lnd wallet account (`lnd.account`, empty = lnd's `default`) bounds what
  this daemon may **spend**: `ListWalletUnspent` (fee inputs and the exit
  preflight), `NewWalletAddress` (the deposit address), and the
  `lndUnrollWallet` fund/sign/change triple all resolve it through
  `Server.lndWalletAccount()`. Observation deliberately does not:
  `listBackingWalletUnspent` stays unfiltered because
  `fetchUnconfirmedBoardingBalance` and `ListUnconfirmedBoardingUTXOs` exist
  to see imported boarding scripts, which live in lnd's watch-only account
  and belong to no wallet account. Scoping that dispatcher empties both, and
  does so even with no account configured, since lnd reads an empty account
  as *every* account but `"default"` as a real filter.
- `GetBalance.onchain_wallet_confirmed_sat` and both wallet balance metrics
  report only the account the daemon spends from, on every backend. LND
  goes through `Server.lndWalletBalance`, whose raw call preserves
  lndclient authentication and RPC timeout and sends the same normalized
  account as spending; empty config selects `"default"`, never LND's
  all-accounts balance. The local backends go through `walletcore.Balance`,
  which filters btcwallet to `"default"`. Imported boarding and exit
  scripts sit in the imported account and are excluded everywhere, so the
  wallet figure and `boarding_confirmed_sat` are disjoint; co-tenant
  accounts on a shared lnd node are excluded too. Imported-script
  observation itself stays unscoped.
- `validateLndAccount` refuses to start on a configured account that is
  missing, not taproot-scoped, or watch-only. Without it each of those fails
  later and worse — a missing account silently filters every UTXO away, a
  wrong-scoped one funds and signs but cannot derive a fresh script, and a
  watch-only one fails at signing after inputs are leased. The one exception
  is a remote-signing lnd, detected by its `default` taproot account being
  watch-only itself: there a watch-only account that reports an xpub and
  derivation path is accepted, since lnd signs by sending the signer the path
  it derives from the xpub. A failed, empty, or ambiguous `default` lookup
  fails closed, and waved never creates the account.
- **Health endpoints serve a cached sample; an HTTP request never enqueues
  actor work.** `actorHealth.monitor` is a daemon-lifetime goroutine that
  waits for the startup publication barrier, then every `healthInterval` (5 s)
  runs `sampleActors` against `Server.actorProbes` — `actor.Probe` calls that
  acknowledge a no-op in each core receive loop without touching LND, the
  operator, storage, or any behavior. The whole sample is bounded by
  `healthTimeout` (2 s) and the probes run concurrently, so a busy actor
  cannot consume the deadline before an idle peer is asked. The HTTP handler
  only reads the cached verdict, so a wedged daemon cannot be made worse by
  polling it.
- **Readiness and liveness fail on different evidence, per actor.**
  `/readyz` requires the last sample to have been fully successful *and*
  fresher than `healthFreshness` (interval + timeout), so a sampler that stops
  progressing withdraws readiness rather than serving a stale success.
  `/livez` fails only after an actor records no completed turn for
  `healthLivenessGrace` (2 min) — each actor keeps its own activity clock and
  resets it whenever it answers *or* its completed-turn counter moves, so a
  busy manager cannot mask a stuck round actor and a merely slow actor is not
  reported dead. Before `begin` (pre-startup) and while idle the daemon is
  live but not ready; context cancellation fails both.
- `startHealthServer` binds the listener **before** dependency startup, so a
  locked wallet or an unavailable startup dependency leaves the daemon
  unready instead of unreachable — a supervisor sees `/readyz` fail rather
  than a connection refused, which is what keeps it from restart-looping. The
  returned cleanup is process-owned (the daemon context may already be
  cancelled): it cancels sampling, bounds HTTP shutdown by `healthTimeout`,
  and joins both goroutines.
- `assets.enabled` turns on Taproot Assets: the daemon runs tap-sdk's
  in-process engine, with no other daemon beside it. Off (the default), no
  verifier is installed, so a round that would create an asset VTXO for this
  daemon fails before signing.
- The asset engine (`asset_engine.go`) runs on three daemon
  resources: `db.AssetEngineStore` for its keys, proofs and transfers,
  the daemon wallet for its keys and signatures, and the chain backend
  for headers and broadcast. `assetKeyRing` is both the engine's `KeyRing`
  and its `Signer`: an lnd wallet derives and signs through lnd's wallet
  kit and signer, and a wallet holding the seed signs with its key ring.
  An lnd chain backend serves no headers, so headers then come from lnd's
  chain kit. The chain port serves no header above the backend's best
  block: the lwwallet backend polls its tip and reads headers from Esplora
  directly, and the engine takes a block above the tip for one that left
  the chain. It follows a transfer's confirmation through
  the chain source actor, which orders the events of every backend and
  reports the confirmation final once it is buried; `assetConfWatch` hands
  those events to the engine one at a time, and ends them on a confirmation
  whose block the backend could not fetch, so the engine registers again.
  Each watch registers under a caller ID of its own, because the chain
  source keeps one watch per caller ID, transaction, script and confirmation
  target, and two watches of the engine can name the same transaction.
  It is refused outside regtest. `initEmbeddedAssets` creates it after the
  database opens and before any round starts; the engine opens no listener.
  The wallet may still be locked then, so
  the key ring and chain ports resolve the wallet on each call and return
  `errAssetWalletNotReady` until it is unlocked, and the engine resumes its
  transfers only once `WaitForWalletServicesReady` resolves. The chain port
  reads headers from a backend that implements
  `chainsource.BlockHeaderSource`, or from lnd's chain kit.
- A proof of a grouped asset verifies on the asset engine only for a
  trusted group. Trust comes from `assets.groupkeys`, from the asset of a
  round's asset VTXO (`groupTrustingVerifier`), and from boarding/claim
  requests.
- `assets.courier.addr` names the proof courier of the daemon's Taproot
  Asset direct boarding addresses and has no default. It must be a full
  `authmailbox+universerpc://host:port` address: the engine rejects another
  scheme and completes no missing part, so `validateAssetsConfig` refuses
  anything else when assets are on. `assets.courier.endpoints` lists the
  couriers the daemon reaches at another host or with a certificate file of
  its own (`host:port=target` or `host:port=target=tlscertpath`). They
  become the endpoints of tap-sdk's gRPC courier dialer.
  `assets.defaultexitaddress` optionally names reusable (`amount=0`) external
  Taproot Assets V2 addresses used automatically when an asset VTXO exits
  unilaterally without an explicit per-exit destination.
- `assetReceiveConfig` (`asset_receive_native.go`) hands the engine its
  `embedded.ReceiveConfig`: `db.AssetEngineStore` as address store,
  `assetKeyRing` as `embedded.ReceiveKeys`, and the courier dialer. A daemon
  with assets on gets it also with no courier configured, so it keeps
  receiving at the addresses an earlier configuration created. The js/wasm
  build (`asset_receive_wasm.go`) returns none: a browser creates no address,
  and `Server.assetAddresses` stays false. Once the wallet services are
  ready, `initEmbeddedAssets` calls `ResumeReceives` after `ResumeTransfers`.
  The engine then holds one mailbox stream open per stored address and works
  on the receives an earlier run left unfinished.
- `assetSendConfig` (`asset_receive_native.go`) hands the engine its
  `embedded.SendConfig` with only the proof courier dialer (no host anchor
  wallet). Unilateral claims targeting an external Taproot Assets V2 address
  deliver proofs through the address's courier without making `waved` a plain
  L1 Taproot Asset wallet. The js/wasm build returns nil.
- `assetKeyRing.ECDH` and `SignMessageSchnorr` decrypt a mailbox message and
  answer a mailbox challenge with the script key of a direct boarding address.
  An lnd wallet uses lnd's signer (`DeriveSharedKey`, and `SignMessage` for a
  Schnorr signature with no tag), and a wallet holding the seed its key ring.
- `NewAssetBoardingAddress` returns a composed Taproot Assets V2 address
  (`InternalKey = ARKNUMSKey`, `TapscriptSibling = TapBranch(collab, exit)`)
  for an operator-admitted asset, reusing a stored address for the same
  `(asset, operator key, exit delay, courier)` under `assetDepositService.mu`
  so the engine holds one mailbox stream per asset. `ListAssetBoardingAddresses`
  returns all stored direct boarding addresses oldest first.
- `SyncAssetDeposits` runs one mailbox pass (`embedded.Client.SyncReceives`),
  ingests confirmed receives on direct boarding addresses (`ingestDirectDeposits`),
  verifies complete anchor inventory (`DeriveConfirmedAnchorInventory`) and
  composed boarding script (`arkscript.ComposedBoardingScript`), pre-signs
  1-input `SIGHASH_NONE` asset witnesses (`SignSingleInputSigHashNone`), and
  promotes deposits to `confirmed` once they reach the operator's
  `MinConfirmations` depth. The background deposit watcher polls the same
  ingest pass periodically. Deposits stay out of the Bitcoin boarding tables,
  so Bitcoin boarding and boarding sweeps never select them.
- The engine's `Logger.Errorf` covers every failure the engine retries, a
  dropped mailbox stream included, so `assetEngineLogger` writes it at Info.
- The engine follows a confirmed receive through re-orgs. When the
  confirming block leaves the chain, the receive lists as detected and its
  units leave the wallet. When the anchor transaction confirms again, the
  engine writes the new block into the proof and the units return. The
  engine stops following a receive once the chain source reports its
  confirmation final.
- `BoardAssetDeposit` hands a confirmed deposit to the round actor as a
  `round.RegisterAssetBoardingRequest`; the actor joins a round of the deposit's
  own in the same turn, and the Ask outlives a cancelled caller. When the
  deposit's value after the round fee leaves at least `MinVTXOAmountFloor()`
  above `EffectiveAssetCarrierFloor()`, it requests a fixed asset VTXO at the
  carrier floor plus a BTC change VTXO for the surplus; otherwise (such as a
  standard 1,000-sat V2 transfer), it requests a single asset VTXO marked
  `IsChange=true` whose carrier absorbs the round fee down to the asset carrier
  floor. A deposit that a round checkpointed with, or that a tracked round
  holds, is refused with `AlreadyExists`. Another round's join in flight, or a
  round state the actor cannot read, returns `Unavailable`.
- `ClaimAssetDeposit` spends a confirmed deposit through the owner's
  composed exit leaf once the boarding exit delay has passed. A deposit held
  by a round that confirmed is refused; one held by a round the client signed
  but has not seen confirm is claimed, since its operator may never broadcast
  or answer. The claim and the round's commitment then spend the same
  outpoint, and once the round's confirmation is final the watcher retires
  the claim: it deletes the asset engine's pending transfer for it (the engine
  cannot cancel one; a transfer that already confirmed keeps the claim), stops
  txconfirm tracking the claim, and deletes its row, so no restart resumes it.
  The claim goes directly to the required external Taproot Assets V2
  `destination_address` (validated for `authmailbox+universerpc` courier
  delivery and non-self boarding address). Direct V2 deposits use the embedded backend signer
  (`UseBackendSigner`) for their V2 script keys. `tapassets.Claimer` builds a
  zero-fee v3 claim tx with a P2A anchor, and txconfirm relays it with a CPFP
  child from the daemon wallet. The destination is pinned only after
  eligibility checks pass, and the claim journal (`assetJournal`) pins the
  destination address and signed transaction so retries and restarts resume
  the same claim.
- A claim is reserved and recorded before the asset backend learns of it. The
  round actor reserves the deposit (`round.ReserveAssetDepositClaimRequest`),
  refusing while a round holds it and refusing to board it afterwards, and
  `asset_deposit_claims` records the claim. Board refuses a recorded claim,
  which covers a restart. txconfirm keeps no state across restarts, so the
  deposit watcher hands every pending claim to it again, and marks a claim
  `claimed` only once the backend's transfer for it is
  `chainsource.DefaultFinalityDepth` blocks deep on the best chain.
- One `tapassets.Claimer` (`Server.assetClaimer`, wrapped by
  `groupTrustingClaimer`, which forwards `Prepare`, `Claim`, and `HasJournal`)
  claims both deposits (`deposit/` journal keys) and asset VTXOs (`vtxo/`).
  Both `waverpc.Unroll` (`asset_destination_address`) and `wavewalletrpc.Exit`
  (`sweep_address`) accept an external Taproot Assets V2 destination for asset
  VTXOs, falling back to a matching `assets.defaultexitaddress` (validated at
  engine startup) when unset. Standard autonomous exits (critical expiry, fraud
  watcher) without a recorded or default destination still unroll the leaf onto
  L1 safely, park with `ErrAssetDestinationRequired` before proof-path block
  lookups (surfaced in `GetUnrollStatus` / `ExitStatus` `phase_detail`), and
  complete once the user attaches a V2 destination via `Unroll` or `Exit`.
  Racing vHTLC recoveries cannot park: `ArmVHTLCRecovery` refuses an asset
  VTXO (stored or unmaterialized) without a resolvable destination, rejects
  asset metadata contradicting a stored descriptor upfront, refuses a policy
  and asset root that do not compose the held VTXO's script (or any script,
  for a vHTLC the wallet does not hold; its asset ref and amount are verified
  against the operator's proof when recovery materializes the target), and
  `assetVTXOClaimer` fails non-standard policies permanently (`ErrAssetClaimPermanent`) if no
  destination is available. The unroll registry hands a matured asset VTXO to
  `assetVTXOClaimer`, which resolves that destination address first, takes the
  proof path and witness of each issuance from the VTXO's sealed package, reads
  the block of every transaction on those paths through one-shot chainsource
  confirmations with `IncludeBlock` (bounded by `assetVTXOClaimChainTimeout`),
  and claims directly to the external V2 address with automatic courier proof
  delivery.
- The embedded engine verifies each proof file a claim supplies back to its
  issuance before it records the claim, and a grouped asset verifies only
  for a trusted group. `groupTrustingClaimer` therefore trusts the group of
  the claimed asset before each claim: the group the engine trusted for the
  round is forgotten at a restart, and the exit of an asset VTXO can follow
  one.
- `Server.run` registers a deferred `actorSystem.Shutdown()` **before** the
  deferred `db.Close()` so in-flight actor DB transactions drain before the
  connection pool tears down.
- Wallet transitions `None → Locked → Ready` (or direct to `Ready` if a seed
  is provided). Three wallet backends: LND, lightweight (`lwwallet`), or
  neutrino-backed (`btcwallet` via `btcwbackend`).
- `WaitForWalletServicesReady` resolves after wallet-dependent actors and
  mailbox ingress start, or with the first error before that boundary.
  `DaemonReady` remains the later full-startup signal.
- `Server.RecoverWalletState` is an in-process, post-unlock retry seam. It
  keeps the supplied context through the scan; idempotent writes make a partial
  scan safe to retry.
- Mailbox IDs are derived from identity pubkeys via
  `serverconn.PubKeyMailboxID`, not config strings. The operator's remote
  mailbox ID and pubkey are fetched via direct gRPC (`fetchCurrentOperatorPubKey`)
  before the mailbox runtime starts.
- **Every outbound mailbox edge is wrapped in
  `serverconn.NewAuthenticatedMailboxClient`**, so `Send`, `Pull`, and
  `AckUpTo` all carry `x-mailbox-auth-sig`. The operator authorizes a mailbox
  RPC either from the TLS client certificate bound to the caller's mailbox ID
  or from that header, and an operator terminating TLS at a proxy never sees a
  client certificate — signing unconditionally keeps the operator's TLS
  posture out of client config. Both `connectOperatorClients` arms (gRPC and
  REST) and `newMailboxEdge` wrap; the last is latent today but exists so a
  future caller cannot silently lose the header.
- **Mailbox auth signatures are memoized per recipient** in `mailboxAuthSig`.
  The digest is `TaggedHash("mailbox-auth", identityPubKey ||
  recipientMailboxID)` and does not vary with the request, so one signature
  serves the life of the key; signing per RPC would put a wallet round trip in
  front of every long-poll `Pull`. Two properties are load-bearing:
    - The wallet call happens with `mailboxAuthSigsMu` **released**.
      `sync.Mutex.Lock` is not context-aware, so holding it across the round
      trip would serialize the whole mailbox edge behind one signature and
      stall egress, ingress, heartbeat, and ack together on a wedged wallet.
      Two callers racing a cold recipient may both sign, which is harmless —
      the digest is deterministic.
    - The map **grows with distinct recipients and is never evicted**. The
      operator edge alone contributes two (`Send` addresses the compound
      `operator:client` mailbox; `Pull`/`AckUpTo` address the plain local
      one), and `RPCServer.SignMailboxAuth` adds one per-swap mailbox
      (`client:payment_hash`) per out-swap. This is growth, not a constant.
  The signing round trip is bounded by `mailboxAuthSignTimeout` (30 s) rather
  than inheriting the caller's context, because the ingress puller builds its
  context with no deadline at all.
- Public network endpoint defaults live in `defaultNetworkEndpoints`
  (`config.go`). `mainnet`, `testnet` (testnet3), `testnet4`, and `signet`
  resolve to the Lightning Labs deployments; `regtest`/`simnet` keep the
  historical localhost endpoints, and every other network name resolves to no
  defaults at all. The mainnet **REST** hosts are declared but not yet
  routable — the external NLB and dual-SAN certificates cover only the gRPC
  names — so they stay dark pending the ingress work tracked in
  lightning-infra#3749.
  Changing a default here changes where an existing user's daemon dials on
  restart; treat it as a deployment change, not a constant tweak. The same
  table anchors legacy proof scans at a rounded floor below the first
  supported deployment on each public network. No compatible operator existed
  on mainnet, testnet3, testnet4, or signet before the chosen floor, so the
  floor is independent of endpoint and operator identity. Regtest, simnet, and
  unknown networks keep block 1.
- All sub-stores share the single `s.clk` clock assigned in `NewServer`; new
  code must not call `clock.NewDefaultClock()` directly, use `s.clk`.
- Actor startup order in `startWalletDependentActors`: VTXO manager, then
  round actor, the unroll subsystem (`initUnrollSubsystem`), then the OOR actor
  (`initOORActor`). The VTXO manager is constructed with a
  `vtxo.LazyChainResolver` placeholder. Register all dispatch targets before
  starting mailbox ingress. After ingress, wallet services, and authenticated
  terms are ready, `restoreUnrollSubsystem` replays durable jobs and fills the
  resolver before wallet-ready hooks or daemon readiness. Restoring earlier
  can deadlock on authenticated indexer responses that ingress cannot receive.
  Because recovered VTXO actors can emit automatic refresh work as the manager
  starts, production enables `DeferAutomaticRefreshUntilRoundReady` on the
  manager. The post-round-start `ReconcileExpiryRequest` opens that gate before
  releasing and re-driving urgent expiry work at the current tip. Non-critical
  live refreshes retain their bounded retry cooldown. The gate does not cover
  manual relays or any routing failure after the handshake.
- Ark channel startup runs under an independent supervisor after the wallet
  actors, authenticated mailbox ingress, and operator terms are ready. It is
  enabled only when the swap registrar supplies `SwapConfig.ArkChannelMailbox`;
  the field cannot come from a config file. A transient channel or indexer
  failure is retried without blocking unrelated wallet services.
- Explicit opens and payments use `SwapConfig.CheckArkChannels` before
  accessing the channel controller. The SDK checks channel receives before
  reserving a route. Discovery never gates recovery or force-close.
- `PayLightningInvoice` offers spendable link balances to the hub and
  checks the returned hash, total and fee before sending. A multi-channel
  plan uses one native payment with one fixed route per channel. An
  incomplete hold cannot authorize the public payment.
- `initArkChannelProcess` starts a dedicated durable `serverconn.Runtime`,
  constructs the native controller, starts its peer-message ingress, and
  publishes all three together under `arkChannelMu`. Only then does
  `NativeArkChannelController.Start` launch restart recovery and abandoned
  preparation maintenance.
- Shutdown stops channel peer ingress, the controller, and the channel
  mailbox runtime in that order, before the ordinary mailbox runtime and
  actor system. The channel runtime borrows the swap registrar's transport,
  so its deferred cleanup also runs before registrar cleanup.
- `arkChannelRPCServer` serves `arkchannelrpc.ArkChannelService` on the same
  authenticated local gRPC listener as `DaemonService`. Its methods return
  `Unavailable` until the controller is published. Swap subservers use
  `waitArkChannelController` because they are registered before the optional
  channel process starts.
- The `channel` macaroon entity gates both channel surfaces. `channel:read`
  covers prepared-OOR lookup plus channel inspection; `channel:write` covers
  OOR preparation control and every channel mutation.
- `GetBalance` reports channel money in `ark_channel_sat` and
  `ark_channel_spendable_sat`, never in `vtxo_balance_sat`. It reads lnd's
  stored commitment through `ClientFunds` and must not start the endpoint: a
  balance query cannot wait on the hub. An unreadable channel sets
  `ark_channel_incomplete` instead of failing the request. The coins of a new
  channel are spent a moment before the channel knows it, and count as channel
  money then (`fundingUnnoticed`).
- Money moves between VTXOs and channels while `GetBalance` reads both.
  `readBetweenMoves` repeats the read if a channel changed or a payout arrived
  meanwhile. Keep both reads inside it.
- **The automatic channel stores only its setting.** `arkChannelAutoManager`
  reads the wallet on each pass, and the pure `planAutoChannel` picks at most
  one open or close. Keep decisions in the planner, where property tests cover
  them, and do not store progress. In manual mode, the default, the manager
  must not act: channels opened by hand belong to whoever opened them. Turning
  the setting on hands all of the wallet's channels to the manager.
- **A channel is funded only by coins under its own operator key.** Its recovery
  rejects any other key, and that check runs after the coins are spent. The
  planner and `selectArkChannelCoins` leave coins from before an operator key
  rotation out until their refresh, and `channelSourceAdmissionHeight` makes
  recovery's own check before the funding commits. Compare x-only keys: a round
  and a transfer store the same key with different parity. The planner uses the
  cached terms, so `act` plans again after `registerPayout` refreshed them.
- **Opening and closing the automatic channel take turns with sends.** A pass
  and `FreeWalletFunds` each hold `arkChannelAutoManager.step`, taken before
  they read the wallet, so they never work on the same coins. A freed amount
  stays out of the next channel for `autoChannelSendHold`. If a step hangs for
  `autoChannelSendWait`, a send that the VTXOs cover goes on without it.
  Without a manager, `FreeWalletFunds` returns `Unavailable` unless the setting
  is manual, because the channel may hold the money.
- `ListArkChannelPayouts` counts a channel that does not work yet only while it
  has the wallet's coins (`channelTookCoins`), so that no money counts twice.
- **Host-driven daemons start channels with the first foreground session.**
  `enterForeground` arms them once and asks the manager for a pass on every
  return. The manager does nothing while `serverConnected` is false, because
  opens and closes wait for operator answers that paused intake cannot deliver.
- **A background work window closes a channel that is due, and never opens
  one.** `closeChannelInWindow` runs next to the window's pump and is joined
  before the window ends. The channel workers that it starts belong to the
  daemon. It may use only operator answers that `receiptIngressPolicy` admits,
  so the payout address is registered when the channel opens
  (`registerPayout`), for longer than the channel can live. Never send a request
  whose answer that policy refuses: it stays in the mailbox and blocks later
  windows. Return `errChannelNeedsForeground` instead.
- `NewReceiveScript(identity_key=true)` registers `clientKeyDesc` as a
  restart-stable destination and rejects an accompanying `idempotency_key`.
  Channel startup uses this form for cooperative-close replacement VTXOs so
  the ordinary OOR receive path can recognize them after restart.
- The unroll subsystem resolves vHTLC policy first and Ark channel policy
  second. Channel-policy VTXOs are recovery-only: wallet balance, coin
  selection, refresh, and ordinary VTXO recovery do not treat them as live
  wallet coins.
- The controller scans every 30 seconds for local OOR preparations that
  remain before the signing point of no return for 10 minutes. It reconciles
  the deterministic preparation key before aborting, then records the abort
  before asking lnd to clean up.
- `setupLoggers` installs the lnd channel, switch, invoice, routing, contract,
  sweep, database, and chain-I/O subsystem loggers into waved's logger set.
- After the daemon is ready,
  `startLegacyCommitmentHeightRepair` (`commitment_height_repair.go`) owns
  a daemon-lifetime worker that waits for the full readiness barrier. Each
  pass has a whole-pass timeout; failed or timed-out passes resume after a
  cooldown starting at one minute and doubling up to one hour when no
  progress is made. Durable progress resets the delay to one minute. The
  worker skips completed repairs until no missing heights remain, and logs
  completion only if legacy candidates were observed. Each indexer page
  retries explicit rate limiting with jittered backoff and one stable
  idempotency key per page. Cleanup cancels and joins the worker before
  storage and transport teardown. The repair covers recoverable plus
  `VTXOStatusUnilateralExit` descriptors, and returns before building the
  indexer proof signer or ancestry fetcher when no fragment is missing a
  height. Each remaining candidate fetches authenticated indexed ancestry and
  calls `db.BackfillVTXOCommitmentHeights`, which atomically fills only zero
  heights whose exact local commitment/tree fragment matches. Before fetching,
  the repair reads the local chain tip once; the store rejects every candidate
  above that tip. For single-fragment ancestry, a candidate above the VTXO's
  historical creation height requires a local confirmation of the exact
  commitment at the indexed height. Above-tip candidates are rejected before
  registering a watch. Each target's registration and confirmation wait has a
  ten-second deadline within the pass budget. The watch starts at the old local
  height, is cancelled on every return, and never changes creation or expiry
  metadata. Unavailable or conflicting evidence leaves repair pending.
  LND's notifier retains historical scan progress and results after subscriber
  cancellation; a later pass reuses that work. The Esplora backend looks up
  this non-nil transaction ID directly rather than scanning from the hint.
  A per-target failure does not stop later
  repairs; failures produce one non-fatal Info summary per pass, and full
  completion emits an explicit Info record. The unroll registry
  owns the single process-level Warning for block-1 fallback; bounded
  deployment-floor fallback logs one Info per affected target. Mainnet,
  testnet3, testnet4, and signet use their network floor for every operator.
  Regtest, simnet, unknown networks, and a configured floor above the current
  tip use block 1. Existing unroll jobs keep that fallback for this process,
  while successful repairs apply to later admissions and restarts.
- `batchExpiryAuthenticator` is the shared acceptance boundary for new indexed
  VTXOs. It uses bounded one-shot chain-source confirmation futures, validates
  the confirmed transaction through `vtxo.AuthenticateBatchEvidence`, and
  unregisters each watch. Zero commitment hints use the configured network
  deployment floor only when the local tip has reached it; otherwise they
  use block 1, matching unroll. Nonzero hints pass through unchanged. The
  tip lookup shares the authentication deadline, and failures remain
  retryable. Thin incoming events, OOR receives, indexed recovery,
  and custom refresh metadata use it before persistence or signing. Existing
  rows whose creation height exceeds expiry retry a bounded
  local confirmation check on block epochs. Repair changes only creation
  height and requires the confirmed evidence to reproduce the saved
  expiry; failures preserve the row and manual recovery remains available.
  The single incoming-event actor
  caps its complete indexer-and-chain evidence lookup at 2 seconds and relies
  on durable redelivery; other callers retain the 30-second lookup bound.
  Indexed recovery skips bad
  entries so later VTXOs are examined, then returns the first authentication
  error so a partial scan is never reported as complete.
- `restoreUnrollSubsystem` boot ordering is policy-preserving.
  `recoverySvc.RestoreNonTerminal` (in-flight vHTLC recovery jobs, each
  carrying its durable exit policy) runs **before** the chain resolver is
  `Set()`; the force-exit admissions it drives through the VTXO manager are
  buffered by the `LazyChainResolver` and replayed to the unroll registry the
  instant the resolver is wired. The registry binds the first exit policy
  identity a target is admitted under and rejects a conflicting one, so the
  generic orphan-job scan (`recoverOrphanedUnrollJobs`) runs **after**
  `Set()`. Its admissions name no policy: they inherit the identity of an
  armed recovery obligation through the registry's `ArmedExitPolicy` lookup
  (`armedRecoveryExitPolicy`), so an orphaned recovery target re-admits under
  its own vHTLC exit policy rather than being mislabeled as a standard
  timeout. A scan admission that inherits nothing dedups against the bound
  record and leaves it in force. A mismatch against the policy already bound
  to the target is non-fatal only when a status probe confirms a live child.
  The scan then terminal-fails the conflicting recovery and skips the target.
  A dormant or unreadable bound record fails the boot gate and preserves the
  recovery obligation for retry.
- The chain-resolver→unroll bridge (`ensureUnrollFromExpiring`) maps a VTXO
  `ExpiringNotification`'s trigger and optional exit policy into the registry's
  `EnsureUnrollRequest`. `unrollStartTrigger` converts the string-typed
  `actormsg.UnrollTrigger` (kept string-typed to avoid a `vtxo → unroll` import
  cycle) into `unroll.StartTrigger`; an empty or unknown trigger admits as
  critical expiry. A `None` exit policy leaves the registry on its standard
  VTXO timeout policy.
- The fraud watcher (`initFraudWatcher`) is wired with `VTXOManagerRef`, so
  fraud spends drive exits through the VTXO manager — the same admission path
  as manual, critical-expiry, and vHTLC recovery exits — rather than talking to
  the unroll registry directly.
- A vHTLC recovery target funded by another wallet is fetched with an
  exact-policy indexer proof signed by the local recovery key. Before storing
  foreign packages, the materializer validates the signed path to the exact
  outpoint, amount, and script, and authenticates expiry against local chain
  confirmations. Complete recovery descriptors and signed packages are reused
  locally after restart; foreign inputs never enter coin selection. The first
  remote materialization has a bounded, caller-owned context.
- The vHTLC recovery service is wired with an `Exiter: managerExitAdmitter`, a
  `ForceExit` seam that `Ask`s the VTXO manager to force a materialized
  recovery target into unilateral exit. The target materializer
  (`EnsureRecoveryTarget`) persists the descriptor directly into
  `VTXOStatusUnilateralExit` (not `VTXOStatusSpending`) so the exiting coin is
  excluded from the live/coin-selection query and cannot leak back into a
  cooperative round as a forfeit; the boot-time orphan scan re-admits it on
  restart.
- Boarding-sweep transaction construction, fee estimation, spend watching,
  and startup resumption live inside the **wallet actor**
  (`wallet.Ark.handleSweepBoardingUTXOs` / `handleResumeBoardingSweeps` in
  `wallet/boarding_sweep_actor.go` and `wallet/boarding_sweep.go`), not in
  waved. `RPCServer.SweepBoardingUTXOs` only validates the request and
  `Ask`s the wallet actor; waved supplies the boarding store
  (`newBoardingStore`) and the backend-specific sweep-wallet adapter
  (`newSweepWallet`, one of `lndUnrollWallet` / `lwUnrollWallet` /
  `btcwUnrollWallet`), which is structurally compatible with both
  `unroll.SweepWallet` and the wallet actor's `SweepSigner`.
- `LeaveVTXOs` filters its targets through `admitLeaveTargets` before
  dispatch, which runs `checkLeaveAdmission` over each descriptor:
  `vtxo.CheckForfeitAdmission`, then a refusal of any VTXO that carries
  asset units, which move by asset transfer instead.
  The two selection modes fail in opposite directions on purpose: an
  explicitly named outpoint is refused with `FailedPrecondition` naming
  the round that holds it, since silently dropping it would report a
  queued leave that never happens, while a `selection=all` sweep drops it
  (`ListLiveVTXOs` returns every non-terminal VTXO, so one in-flight coin
  would otherwise sink the batch). Every drop is logged with its outpoint
  and admission error and counted into `skipped_count`, so `queued_count=0`
  over a fully committed wallet stays distinguishable from an empty one.
  The filter is advisory; the VTXO FSM refuses a late claim in both
  `PendingForfeit` and `Forfeiting`.
- `GetExitPlan` reports a round commitment as an **advisory**, never as a
  per-entry error: the entry is still priced, and `CanStart` is lowered
  with `unroll.ExitRoundCommitted` plus a `RoundCommitment` naming the
  coin. This must stay an advisory because `Unroll` short-circuits only on
  `VTXOStatusUnilateralExit` and the FSM escalates a manual trigger from
  both committed states — so the exit being warned about is one the exit
  command performs, and it is the only recovery when the operator is
  unreachable and the commitment never confirms. Failing the entry would
  contradict `Unroll` and withhold the funding figures that recovery needs.
- `RefreshVTXOs` dry-run short-circuits before the wallet-ready gate
  (LeaveVTXOs parity) and attaches a best-effort advisory fee estimate
  (`rpc_refresh_estimate.go`): explicit outpoints are deduped and
  resolve via `vtxoStore.GetVTXO` (unknown or non-live outpoint =
  InvalidArgument, mirroring the --all LiveState filter), operator
  quotes go through the `EstimateFee` proxy deduped on (amount,
  remaining blocks) with remaining clamped to >= 1, and the
  free-refresh waiver is computed locally from the cached operator
  terms (the operator's EstimateFee does not apply it). Estimate
  failures set `estimate_error` and never fail the preview. The real
  refresh path still gates on wallet readiness.
- `SendVTXO` enforces `maxRecipients = 256`, rejects per-recipient amounts
  outside `(0, MaxSatoshi]`, and uses overflow-safe summation; the wallet
  actor repeats these checks as defense-in-depth.
- `SendOOR` with custom inputs serializes concurrent calls on the same
  outpoints via `reserveCustomInputs`; the release function is deferred on
  both success and failure.
- `SendOOR` maps `oor.ErrIdempotencyKeyConflict` to `codes.AlreadyExists`
  after releasing the freshly selected VTXO locks, so it never reports success
  under a caller key the deterministic session cannot retain. This includes a
  keyed retry over a live durable session that was originally admitted
  keylessly. A terminal failed outgoing row with no immutable attempt can be
  rebound only by rebuilding the same deterministic operation; its new key and
  proof still commit before transport enqueue.
- `resolveExistingOORRecipientOutpoints` (the keyed-replay path that rebuilds
  `SendOORResponse.RecipientOutpoints` without reselecting wallet inputs)
  reads the immutable dispatch attempt, not the mutable session snapshot. The
  sender can ingest its own OOR change under the same session id without
  hiding the outgoing identity. The proof covers caller recipients, not the
  separately added wallet change output. Exact recipient reordering returns
  the same distinct outpoints in caller order. A changed count, amount, or
  script is rejected with `codes.AlreadyExists`; malformed durable data is
  `codes.DataLoss`. A legacy binding with no canonical request returns the
  stable session id without recipient outpoints and never sends again. If the
  current outgoing lifecycle is known to have failed, replay returns status
  `failed` without claiming that its recipient outpoints exist. A same-key
  retry that reaches the in-memory admission winner before its attempt commits
  returns the stable session id with no unproven outpoints; a later retry
  resolves them from the committed attempt.
- **`ListOORSessions` / `GetOORSession` read the scalar status store, not the
  session actors.** `rpc_operation_status.go` goes through
  `db.OORStatusStore` so a small status request no longer deserializes
  complete transfer history; package precedence, direction/status filters,
  bindings, and outgoing retry diagnostics (including the malformed-snapshot
  `Warn`, via `oor.FillOutgoingSummary`) are all preserved. Live actor
  summaries are still used by the metrics path. Two behaviour changes are
  deliberate and user-visible: ordering is newest-first by creation time with
  a stored-ID tie-breaker rather than arbitrary displayed-hash order, and
  registry timestamps are now reported for pending sessions too. The page
  cursor is an opaque versioned encoding of both ordering fields; an old
  ID-only cursor is rejected with `InvalidArgument` and a restart instruction,
  because its ordering cannot be safely continued under the new sort.
- The VTXO manager is wired with `TimeoutActor` (the shared `timeout` service
  key) so children can retain manager notifications under mailbox pressure
  instead of parking, and with `ExpiryConfig.MinRefreshAmount` reading
  `loadOperatorTerms().MinVTXOAmountFloor()` so automatic refresh never
  reserves an input that cannot produce a valid replacement output. When
  `Config.Assets.Enabled` is true, `vtxoExpiryConfig` also wires
  `ExpiryConfig.MinAssetRefreshAmount` (`EffectiveAssetCarrierFloor()`) and
  `ExpiryConfig.CanAutoRefreshAsset` (`operatorAdmitsAsset`) from the live
  `loadOperatorTerms()` snapshot so free-window asset VTXOs auto-refresh
  without plain Bitcoin fee funding while disabled daemons fail closed. The
  timeout actor must be running before manager recovery.
- `Unroll` / `GetUnrollStatus` return `codes.Unavailable` (not `Internal`)
  when the unroll subsystem refs are not yet set, so clients can retry.
- `initUnrollSubsystem` configures a fixed 2 sat/vB exit-sweep fallback only
  on regtest and simnet. Public networks pass zero, so a standard-policy
  estimator outage leaves the actor waiting for the next height instead of
  caching an anchorless sweep that cannot be fee-bumped. Race-sensitive
  policies can still declare their own emergency fallback.
- `Unroll` must set `ForceUnrollRequest.Trigger` explicitly to
  `actormsg.UnrollTriggerManual`. The zero value admits as
  `UnrollTriggerCriticalExpiry`, so omitting it records a hand-typed unroll as
  the expiry safety net and the job's persisted provenance names a trigger
  that never fired. The distinction is not cosmetic: `ForfeitingState`
  suppresses a critical-expiry exit once the forfeit signature has issued but
  still honours a manual one.
- `NewReceiveScript` treats a non-empty idempotency key as one durable
  allocation. The owned-script store records the key locator, script, operator
  terms, absolute expiry, stable mailbox RPC key, and completion evidence
  before indexer registration. Pending retry reuses those artifacts; completed
  replay returns without the indexer while its window is active. Expired replay
  atomically persists a new window and remote key before re-registering the
  same script. Empty keys preserve fresh allocation. Concurrent callers on one
  key serialize on `RPCServer.receiveScriptLocks`, a refcounted in-process
  keyed lock, so two retries never drive the same mailbox correlation ID at
  once; the entry is dropped when its last holder or waiter leaves.
  `NewReceiveScriptResponse.expires_at_unix_s` reports the absolute indexer
  registration expiry on both fresh and replayed paths.
- Indexed `GetIndexedVTXOByPkScript` and `GetVTXOExpiryInfo` share the
  policy-authorized indexer lookup and signed-target proof boundary. Reads
  require published wallet-services readiness, not only wallet unlock, so
  indexer and authenticator initialization happens before concurrent RPC use.
  Startup returns `Unavailable`; a missing authenticator after readiness is
  an `Internal` wiring error, not an unknown deadline. Both
  accept an optional canonical policy matching the query script, sign with
  the owned receive key for standard outputs or the daemon identity for custom
  outputs, and set `policy_authorized` only after the indexer
  accepts the query, including empty answers. No receive-script registration
  is created. A matching standard policy supplies the script's exit delay;
  custom or absent policy leaves posture `UNKNOWN`.
  The returned script must match the query, and signed ancestry must fund its
  exact outpoint, value, and script. Package checkpoints must feed their Ark
  transaction, so package count cannot hide serial exit hops. Malformed or
  conflicting evidence returns `DataLoss`, including absent ancestry.
  Only local chain confirmation can establish `BatchExpiry`. Explicitly
  unconfirmed candidates return immediately without a watch. Other candidates,
  including legacy outputs with missing height hints, allow at most two
  seconds of confirmation wait; lookup failure preserves the VTXO with
  `UNKNOWN` posture and zero deadline. Polling after confirmation can classify
  it. Pending outputs map to `PENDING_ROUND`. Historical status and spend
  metadata remain visible when chain confirmation is temporarily unavailable.
- `SignCreditAccountAuthorization` (and the internal
  `RPCServer.SignCreditAccountAuth` behind it) signs a canonical swap
  credit-account request digest with the daemon identity key. It validates
  the digest (32 B), nonce (32 B), and account key (33 B compressed) lengths,
  **requires `account_pubkey` to equal this daemon's own identity key** —
  the daemon signs only for itself, and a mismatch is `InvalidArgument`, not
  `Internal` — and bounds the requested lifetime to
  `(now, now + swaprpc.CreditAccountMaxAuthTTL]`. It is granted under the
  `swap:write` macaroon entity alongside `SignOutSwapHtlcAck`.
- Under `js && wasm`, `ensureDataDir` is no longer an unconditional no-op: it
  calls `os.MkdirAll` and treats only `ENOSYS` (the browser's stub fs) as
  "no filesystem here". Every other error is returned, so a Node host given
  an unwritable path fails at startup rather than at the first database open.
- `OORLimitsConfig.MaxMailboxScriptBytes` must be at least
  `minOORMailboxScriptBytes = 34` (P2TR script length); validated in
  `Config.Validate()`.
- `Config.EagerRoundJoin` defaults via `defaultEagerRoundJoin()`: `false` on
  the standalone build, `true` under the `wavewalletrpc` build tag.
- `registerOOREventRoutes` checks for a typed `*oorpb.SubmitRejectedError`
  before the generic error path, so an OOR rejection drives an
  `OutboxErrorEvent` instead of an `Adapt` error that would stall the
  serverconn ingress cursor on the offending envelope (`server.go`).
  `oorRejectRetry` classifies the event's `Retryable` flag: it is `false`
  (terminal) for every typed reject except the three transient codes,
  `OOR_REJECT_INPUT_NOT_SPENDABLE` (the operator has not yet caught up to the
  input's commitment confirmation), `OOR_REJECT_USER_BALANCE` (the recipient
  mailbox is over its balance cap), and `OOR_REJECT_INTERNAL` (a transient
  internal fault on the operator, e.g. a backing store briefly unavailable),
  which re-drive the submit after `oorTransientRejectRetryDelay`. That retry
  is now bounded: the FSM's
  `AwaitingSubmitAccepted` transition (`handleSubmitOutboxError` in
  `oor/transitions.go`) gives up terminally once the cumulative retry window
  exceeds `OORConfig.MaxTransientSubmitRetry` (default 1h), persisting the
  window start (`FirstRejectUnixNanos`) in the outgoing snapshot (version 5)
  so the bound survives restarts.
- `operatorTermsFromResponse` and daemon `GetInfo` must preserve
  `FreeRefreshWindowBlocks` end to end.
- `GetInfo` returns `Unavailable` when the active wallet's best-block lookup
  fails, preserving the cause for in-process callers. A successful height zero
  remains valid. GetInfo-backed key reads inherit this availability boundary;
  SDK swap setup must keep those failures retryable.
- `arkProtocolVersion` is atomic and zero until negotiation completes,
  because wallet status can refresh operator terms while startup is still
  negotiating. `fetchOperatorTerms` and `refreshAuthenticatedOperatorTerms`
  return `errArkVersionNotNegotiated` while it is zero instead of sending
  version zero, whose reply means no common version. Each reads the version
  once and checks the reply against that read.
  RPC handlers wrap terms failures with `operatorTermsError`, which maps
  this sentinel to `codes.Unavailable` so clients can retry it, and keeps
  every other failure `codes.Internal`.
- `RPCServer.OperatorVTXOFloor` refreshes authenticated operator terms for
  each credit materialization decision and bounds that refresh with
  `operatorTermsRefreshTimeout` (30 s). Its callers use daemon/actor lifetime
  contexts, so removing this local timeout can park boot reconciliation or a
  settled-receive actor turn forever on a stalled operator.
- Startup calls `vtxo.ReconcileExpiry` after round registration and waits for
  the pass before starting the remaining wallet-dependent actors. The helper
  drives recovered children outside the VTXO manager receive loop so their
  refresh relays and termination notifications can drain during the pass.
- Bootstrap publishes `serverConn`, `arkClient` and `runtime` through
  `publishOperatorClients` and `publishRuntime` under `operatorConnMu`.
  RPCs and shutdown can run while bootstrap is in progress, so code off the
  bootstrap goroutine reads them through `operatorArkClient` and
  `loadRuntime`, never the fields directly.
- `deriveIdentityKeyEarly` publishes `clientKeyDesc` before mailbox bootstrap.
  `GetInfo` reuses this descriptor instead of deriving the same key for every
  status request because btcwallet-backed derivation opens a wallet database
  write transaction. Before the descriptor is available, `GetInfo` keeps its
  pre-initialization fallback. All descriptor reads and startup writes go
  through `loadClientKeyDesc` and `storeClientKeyDesc` because `GetInfo` is
  callable while startup is publishing the value.
- The VTXO manager reads `FreeRefreshWindowBlocks` from the latest cached
  operator terms on each expiry check. It delays automatic refresh to the
  window boundary only when the local dynamic critical threshold plus retry
  buffer remains intact. When that cached boundary fires, it fetches a fresh
  `GetInfo` snapshot and rechecks the window before reserving the input.
- `Config.MaxPaymentCLTV` extends that same local safety floor by the largest
  total Lightning CLTV the wallet wants to keep available. Swap-enabled builds
  default to 480 blocks; core builds default to zero. An operator waiver may
  make the earlier refresh free but cannot shorten this payment reserve.

## Deep Docs

- [docs/daemon_cli_guide.md](../docs/daemon_cli_guide.md) — Installation,
  configuration, CLI reference.
- [docs/custom-policy-queries.md](../docs/custom-policy-queries.md)
  — Exact-policy query proofs, capability checks, and negative observations.
- [ARCHITECTURE.md](../ARCHITECTURE.md) — System-wide package map.

## Notification source registration

`RPCServer.RegisterSwapNotificationSource` publishes a configured source callback
under `Server.swapNotificationMu`. `AuthorizeNotificationSubscription` is an
in-process full-request signer bridge with an expected issuer key. It neither
waits for ingress nor exposes a new remote signing RPC. The source owns its
configured transport. See [notification sources](../docs/notification-sources.md).

## Shutdown ownership

Daemon shutdown joins native workers and detached database/notification work
before closing shared stores. Child lifetime accounting survives removal from
the registry's active map. A caller's wait deadline does not release the daemon
cleanup owner. See [domain shutdown ownership](../docs/domain-shutdown.md).

## Bounded canonical activity reads

Finite embedded activity batches join event positions to current canonical
rows. A captured ceiling bounds replay; the host persists explicit NextCursor
and deduplicates by canonical identity. Capturing a cursor does not reconcile
sources. Both direct SDK callbacks join shutdown before releasing the store.
See [finite activity reads](../docs/canonical-activity-batches.md).

## Targeted Lightning receipts

The optional wallet adapter checks at most 64 explicitly enrolled invoice
sources. It validates the full request before invoking source callbacks and
holds callback ownership through final access. Credit reads are local and
target one original operation; no remote RPC is registered. See
[receipt sources](../docs/lightning-receipt-source.md).

## Warm receipt windows

Host mode transitions retain the daemon and join ingress ownership. Restricted
pumps validate full batches before waiter delivery; request provenance comes
from send-time registration. Targeted resume only re-arms existing receives.
See [warm invoice recovery](../docs/mobile-receipt-window.md).

## Bounded warm maintenance

The host maintenance window samples current-tip expiry for at most 64 persisted
VTXO IDs, drives existing owners outside the manager turn and retains a finite
keyset cursor across windows. It first pumps ready native work, then scans once
and continues pumping within the same host deadline. It shares
the receipt controller's mode lease, cancellation fence and final-access join.
It performs no startup repair and produces no payment proof. See
[background windows](../docs/mobile-receipt-window.md).

## Single-batch host intake

`ProcessNext` shares the receipt controller's foreground/window exclusion,
unique-ID cancellation and daemon lifetime. It pumps one restricted batch,
without source enrollment, receipt reads or maintenance. Remote ACK follows
the committed handoff; downstream actor/effect completion is separate. An
empty result supplies no global-idle or awaiting-peer proof. See
[ingress ownership](../docs/sdk-wake-ingress-architecture.md).

See [single-batch host intake](../docs/sdk-process-next.md) for the API contract.

## Targeted background work

`RunWorkWindow` accepts a unique window ID and 0..64 trusted local receive
references. It shares native ownership, cancellation and final-access joins.
The first restricted pump precedes one targeted re-arm per distinct reference,
even if intake requires foreground. It never reads receipts, starts pays or
returns presentation proof. Zero references is ordinary maintenance. Hosts own
selected-wallet enrollment independently of optional banners. See the existing
background-window guide for legacy-reference and device acceptance limits.

## Asset OOR transfers

`RPCServer.SendAssetOOR` (daemon RPC guarded by `entityOOR:write`; no top-level
user CLI command, though reachable via the generated devrpc registry
`wavecli dev daemon send-asset-oor`) sends Taproot Assets out-of-round from
either wallet-selected asset VTXOs or explicit `custom_inputs` (at most
`tapassets.MaxOORAssetInputs` = 8). It validates the request, operator terms
(asset admission + `OORCarrierPubKey`), and destination policy
(`arkscript.ValidatePolicy`), parses `custom_inputs` before checking
idempotency against canonical v2/v3/v4 `oor.OutgoingAssetReplay` identity (v4
binds custom outpoints and spend-path hashes), and returns `spent_outpoints` on
submitted sends, `dry_run` previews, and v4 replays.

For wallet-selected sends, it reserves live asset VTXOs via
`SelectAndLockAssetVTXOsRequest` (with a single deferred detached-context
unlock on failure). For explicit `custom_inputs` (`waved/asset_oor_custom.go`),
`dry_run` and real sends share `prepareCustomAssetOORInputs`: locally stored
rows must be `VTXOStatusLive` with stored asset metadata (rejecting `Spent`,
`Spending`, `Forfeited`, `Expired`, `UnilateralExit`, and plain/unannotated
rows) and are reserved through `SelectAndLockAssetVTXOsRequest.Outpoints` so
they carry real manager epochs; unstored inline inputs resolve commitment
lineage and OOR packages from local session packages (`GetPackage` → root
descriptors) or chain-authenticated indexer lookups
(`ListVTXOsByScriptsTaproot` verified via `expiryAuthenticator` and live
unspent candidate status); chosen spend paths must match a 2-of-2 local wallet
+ operator leaf with exact canonical BIP 341 control block, `RequiredLockTime`,
`RequiredSequence`, non-CSV structure, and valid SHA256 preimage for hashlock
leaves; CLTV maturity, claim-before-refund locktime safety, asset group trust,
proof-path transfer room (`ValidateOORPathCapacity`), creating output
amount/script/root binding, and Taproot Asset proofs (`VerifyOORAssetVTXO` /
`VerifyAnchorProofPaths`) are verified before leasing an operator carrier
float; `reclaimed_carrier_sat` and `spent_outpoints` are returned on both
submit and `dry_run`; and `preserve_source_owners`, `payout_signatures`, and
`external_signatures` are rejected with `InvalidArgument` before idempotency
replay. Plain Bitcoin OOR RPCs (`SendOOR` before replay and including
`dry_run`, `PrepareOOR`, `SignOORCustomInput`) reject `CustomOORInput` asset
fields with `InvalidArgument`.

Both paths lease an operator carrier float via authenticated `LeaseOORCarrier`,
plan carrier allocation (`oortx.PlanAssetCarriers`, reclaiming all spent asset
carriers into operator float change with no sender Bitcoin change output),
build the asset transitions on `s.assetClient` (`tapassets.BuildOORTransfer`)
against lineage-scoped input proof verifiers and current-operator checkpoint
leaves, attach composed tapleaf scripts onto `oor.PreparedSubmitPackage`, and
hand it to `OORRegistryActor`. Incoming asset OOR outputs resolve their signing
key via uncomposed `RoutingPkScript()` (`ResolveOwnedReceiveScriptKey` and
`ScopedVTXOQueryBuilder`), verify the sealed Ark package synchronously outside
the actor DB write transaction (`Server.incomingAssetVerifier` →
`tapassets.VTXOVerifier.VerifyOORAssetVTXO`, wired as `nil` when assets are
disabled so sibling Bitcoin outputs remain unaffected), and persist
`TaprootAssetSealedPackage` on the materialized `vtxo.Descriptor` for
unilateral claims and respends. `RefreshVTXOs` shares `resolveRefreshPreviewTargets`
between dry-run and real refresh (refreshing operator terms best-effort with a
bounded timeout only when `Assets.Enabled` is true): `--all` skips asset VTXOs when `Assets.Enabled`
is false, the VTXO is expired, metadata is incomplete/unadmitted by `OperatorTerms.AssetRefs`,
its carrier is below `EffectiveAssetCarrierFloor()`, or no plain Bitcoin VTXO
is available to fund round fees (except asset VTXOs strictly inside
`OperatorTerms.FreeRefreshWindowBlocks`, which remain eligible for zero-fee
refresh when the chain tip is available); explicit asset outpoints require
`Assets.Enabled` (`InvalidArgument`), live status (`FailedPrecondition`),
valid canonical asset ref admitted by the operator (`FailedPrecondition`),
carrier at or above `EffectiveAssetCarrierFloor()` (`FailedPrecondition`), and
at least one plain Bitcoin VTXO in the selection unless every selected VTXO is
strictly inside the free refresh window (`InvalidArgument`, or `Unavailable`
when a positive window is configured but chain height cannot be read), passing
`wallet.RefreshVTXOsRequest.AllowFreeAssetOnly` when an asset-only selection
is admitted and mapping `round.ErrRoundAssemblyConflict` to `FailedPrecondition`;
and the `wallet.VTXOReader` adapter forwards
`TaprootAssetRoot`, `TaprootAssetRef`, and `TaprootAssetAmount` so `wallet.Ark`
can initiate composed asset refreshes.
