# waveclicommands

## Purpose

Importable cobra command definitions for the `wavecli` CLI. Separated from
the `wavecli` main package so test harnesses and other binaries can
embed the same command tree.

## CLI Surface

The CLI surface is organized into cobra command groups that shape the
default `--help` face:

1. **Wallet verbs (group "Wallet", implicit, no parent)** — the everyday
   commands that map 1:1 to what a user does day-to-day. All are
   wavewalletrpc-backed.
2. **Daemon introspection (group "Introspection")** — getinfo,
   bakemacaroon, schema, mcp (the built-in `help` command is grouped here
   too).
3. **Advanced subtrees (`ark`, `channel`, `dev`, `recovery`)** — raw
   waverpc/arkchannelrpc/devrpc commands for power users and operator
   runbooks.
   Hidden from the default `--help` via cobra `Hidden` (not a build tag),
   so they stay compiled and fully runnable in the shipped binary;
   `WAVELENGTH_DEV=1` reveals them under an "Advanced" group. The env var only
   changes visibility — it never gates execution. `ark.*` stays on the
   `schema`/MCP surfaces; `dev` is reachable only as the generated (hidden)
   CLI subtree — it is not registered in `schema`/MCP — and `channel` and
   `recovery` are exposed on neither.

The `swap.*` verbs were retired: `send`/`recv --offchain` and `activity`
cover them (the swapruntime daemon runtime that powers those verbs is
unchanged).

### Top-level wallet verbs

| Command | RPC | Description |
|---------|-----|-------------|
| `create` | `wavewalletrpc.Create` | Initialize a new wallet (proxies GenSeed + InitWallet). Password from WAVED_WALLET_PASSWORD / --wallet-password-file / explicit --password-stdin |
| `unlock` | `wavewalletrpc.Unlock` | Unlock an existing wallet (proxies UnlockWallet) |
| `send <dest>` | `wavewalletrpc.Send` | Outbound payment. `--offchain` (default) for a BOLT-11 invoice via the swap subsystem; `--onchain` for an atomic on-chain send (`--sweep-all` drains). No prefix sniff |
| `recv` | `wavewalletrpc.Recv` / `wavewalletrpc.Deposit` | Inbound. `--offchain` (default) returns a Lightning invoice; `--onchain` returns a boarding address |
| `activity` | `wavewalletrpc.List` | Unified wallet activity view. Defaults to table output; global `--json` or `--format json` returns structured JSON. `--pending` and `--kind` narrow rows |
| `activity inspect <id>` | `wavewalletrpc.InspectActivity` | Correlated swap/VTXO/ledger detail for one activity entry |
| `balance` | `wavewalletrpc.Balance` | Flat balance (confirmed_sat, pending_in_sat, pending_out_sat) |
| `exit --outpoint TXID:VOUT` | `wavewalletrpc.Exit` | Queue a cooperative leave by default; unilateral unroll only fires with `--force-unroll-ack I_KNOW_WHAT_I_AM_DOING` |
| `exit status --outpoint TXID:VOUT` | `wavewalletrpc.ExitStatus` | Query an exit/unroll job's status (proxies GetUnrollStatus) |
| `exit summary` | `wavewalletrpc.ExitSummary` | Aggregate totals across all in-progress exits |
| `exit plan --outpoint ...` | `wavewalletrpc.GetExitPlan` | Preview backing-wallet funding readiness for one or more exits |
| `exit export --outpoint ...` | `wavewalletrpc.ExportExit` | Export signed ancestry; `--sweep-address` adds an anchored final sweep; `--output` creates a private JSON file |
| `wallet-sweep --destination ADDR` | `wavewalletrpc.SweepWallet` | Preview, or with `--broadcast --yes` publish, a sweep of confirmed backing-wallet UTXOs (boarding outputs excluded; see `ark sweep`) |

### Daemon introspection

| Command | RPC | Description |
|---------|-----|-------------|
| `getinfo` | `waverpc.GetInfo` | Daemon readiness, version, network, wallet state |
| `bakemacaroon` | `waverpc.BakeMacaroon` | Provision a scoped credential from known entity/action or exact URI permissions |
| `schema` | (local) | JSON method registry for curated wallet/ark CLI commands and MCP tools |
| `mcp` | (local) | MCP server exposing the schema as tools |

### `ark.*` advanced commands

The everyday wallet verbs compose `wavewalletrpc` end-to-end; the `ark`
parent surfaces the raw waverpc methods underlying them for callers
who want direct access.

| Command | RPC | Description |
|---------|-----|-------------|
| `ark vtxos {list,refresh,leave}` | `ListVTXOs` / `RefreshVTXOs` / `LeaveVTXOs` | VTXO inventory and lifecycle |
| `ark rounds {get,join,list,watch}` | `GetRound` / (join) / `ListRounds` / `WatchRounds` | Round FSM state; `join` commits queued intents into the next round (`vtxos refresh`/`leave` call it automatically); `watch --max-events`/`--for` bounds streams for machines |
| `ark oor {receive,get,list}` | `NewReceiveScript` / `GetOORSession` / `ListOORSessions` | Receive-script allocation and OOR session inspection; `receive --idempotency-key` replays the allocation already made for that key |
| `ark board` | `Board` | Trigger boarding with confirmed UTXOs |
| `ark sweep [list]` | `SweepBoardingUTXOs` / `ListBoardingSweeps` | Boarding-timeout sweeps; broadcasting requires interactive approval or `--yes` |
| `ark fees {estimate,history}` | `EstimateFee` / `GetFeeHistory` | Fee estimation and history; `history` pages newest-first with `--offset`, or ascending by `entry_id` with `--after-entry-id`/`--event-type` (cursor mode, cannot be combined with `--offset`) |
| `ark listtransactions` | `ListTransactions` | Raw paginated transaction history |
| `ark send {inround,oor}` | `SendVTXO` / `SendOOR` | Raw in-round / OOR send; real transfers require interactive approval or `--yes` |

### `channel.*` advanced commands

Development control surface for native Ark-backed Lightning channels,
served by `arkchannelrpc.ArkChannelService` on the daemon's local listener.
Every command prints the raw protobuf JSON response.

| Command | RPC | Description |
|---------|-----|-------------|
| `channel create <amount-sat>` | `PromoteVTXO` | Promote wallet value into a channel; the daemon derives the protocol terms from capacity |
| `channel auto [on\|off]` | `GetAutomaticChannel`, `SetAutomaticChannel` | Show or change whether the wallet keeps a channel open on its own; a change needs `--yes` or a prompt |
| `channel get <channel-id>` | `GetChannel` | Show one durable channel snapshot and live balances when available |
| `channel list` | `ListChannels` | List channels that still need recovery, observation, or operator action |
| `channel receive <amount-sat>` | `StartReceive` | Issue an invoice on an existing active channel; requires `--swap.arkchannelsenabled` |
| `channel pay <bolt11>` | `PayLightningInvoice` | Hold the private channel leg while the hub pays a public Lightning invoice; `--max-fee-sat` defaults to 1,000 |
| `channel close <channel-id>` | `RequestCooperativeClose` | Start or resume the client-owned cooperative close |
| `channel force-close <channel-id>` | `MaterializeAndForceClose` | Publish the Ark ancestry, signed backing, and latest commitment |

### `recovery.*` advanced commands

Manual control of daemon-owned vHTLC recovery rows; normal swap clients
let the swap FSM arm and cancel recovery automatically.

| Command | RPC | Description |
|---------|-----|-------------|
| `recovery list` | `ListVHTLCRecoveries` | List recovery rows (ARMED rows are dormant) |
| `recovery status [id]` | `GetVHTLCRecoveryStatus` | Show one recovery row |
| `recovery escalate [id]` | `EscalateVHTLCRecovery` | Start on-chain unroll for an armed row; requires `--yes` on non-TTY stdin |
| `recovery cancel [id]` | `CancelVHTLCRecovery` | Record that cooperative settlement won; drop the armed row |

### `dev.*` advanced commands

Generated low-level daemon RPC CLI; see [`devrpc/`](devrpc/). Hidden from
the default `--help` (revealed with `WAVELENGTH_DEV=1`) but always runnable.

## Key Helpers

For field-level detail, use `go doc github.com/lightninglabs/wavelength/cmd/wavecli/waveclicommands.<Symbol>`.

- `NewRootCmd()` — top-level cobra command with all subcommands
  registered.
- `getDaemonConn()` / `getDaemonClient()` — TLS-by-default daemon
  gRPC dial; `--no-tls` opts out for local dev.
- `rpcContext()` — derives a cancellable finite daemon-RPC context with the
  global `--timeout` deadline (30 seconds by default; zero disables it).
  Deliberately live streams such as `ark rounds watch` instead use `--for`,
  `--max-events`, or caller cancellation.
- `withWalletClient()` — maps `codes.Unimplemented` to
  `errWalletRPCDisabled` (with a pointer to `docs/wavewalletrpc_build.md`)
  for daemons built without the wavewalletrpc tag.
- `parseRequest()` — generic `--request-json`-or-flags proto request parser
  (consumed by `ark.*` commands).
- `snakeToKebabFlags()` — global flag normalizer: help and schemas use
  kebab-case while snake_case remains a silent compatibility alias.
- `methodRegistry()` / `schemaMethod` / `schemaParam` —
  machine-readable schema for curated wallet/ark commands; shared source of
  truth for `schema` and MCP tool definitions. Built from the
  `walletAdmin`/`walletPayment`/`walletQuery`/`arkBase`/`arkVTXO`/
  `arkSend`/`arkObservable` sub-registries. MCP-only methods use
  `mcp_only`; tools whose arguments differ from the CLI use `mcp_params`.
- `schema_parity_test.go` walks the real cobra tree and an in-memory real MCP
  server. Every visible local flag on the curated wallet/ark surface must
  match the registry name and type, and `MCPTool` must match the exact live
  tool set.
- `buildMCPServer()` — constructs the MCP server and registers every
  exposed RPC as a typed tool; split from `mcpServe` (which owns the
  daemon dial and stdio transport) so the tool surface is testable.
- `readPassword()` — reads wallet password from
  `WAVED_WALLET_PASSWORD` → `--wallet-password-file` → explicit
  `--password-stdin` → TTY. **Never implicitly from stdin or from CLI
  args.**
- `validateDestination()` / `validateOutpoint()` /
  `validateFreeText()` — input hardening shared across the top-level
  wallet verbs (reject control chars, query/fragment chars, malformed
  outpoints, ambiguous flag combos).

## Relationships

- **Depends on**:
  - `rpc/wavewalletrpc` (generated stubs for the top-level wallet verbs;
    `WalletService` / `WalletInspectionService` clients).
  - `waverpc` (generated stubs for `ark.*`, `recovery.*`, getinfo).
  - `rpc/arkchannelrpc` (generated `ArkChannelService` stubs for
    `channel.*`).
  - `cmd/wavecli/waveclicommands/devrpc` (the generated `dev`
    subtree; its registry references `swapclientrpc` service
    descriptors).
- **Depended on by**: `cmd/wavecli` (main entry point).

## Invariants

- Activity table, expanded, and inspection views show scheduled waiting
  metadata for pending entries. In tables, render ID-labelled details after
  flushing all rows to preserve column alignment. Window and join times are
  UTC; absent metadata and terminal entries do not display a wait.


- The top-level wallet verbs ALWAYS register at the root regardless
  of build tags; if the daemon lacks the wavewalletrpc tag, gRPC
  `Unimplemented` is mapped to `errWalletRPCDisabled` with an
  actionable message pointing at the build doc.
- The `--offchain` / `--onchain` flags on `send` and `recv` are
  mutually exclusive; if neither is set, offchain is the default. The
  CLI does NOT sniff the destination string — the daemon performs
  the authoritative parse.
- Offchain credit use is explicit: `send` defaults `--max-credit` and
  `--max-credit-topup` to zero, and rejects either flag on the onchain path.
  The MCP `send.prepare` tool exposes the same independent limits as
  `max_credit_sat` and `max_credit_topup_sat`.
- The wallet password is NEVER read from argv. The supported sources
  are `WAVED_WALLET_PASSWORD` (highest priority), then
  `--wallet-password-file`, explicit `--password-stdin`, then an
  interactive prompt.
- Global `--no-input` and `CI=true` disable interactive prompts without
  suppressing command output. Explicit password sources still work.
- JSON output (`stdout`) and diagnostic output (`stderr`) are kept on
  separate streams so shell pipelines can consume the JSON body while
  a human reading the terminal sees informative warnings.
- Failure envelopes always include a stable `retryable` boolean and add
  actionable `remediation` where the caller can recover. Invalid input exits
  2, authentication failures 3, missing resources 4, and non-interactive
  confirmation requirements 5. Successful dry runs exit 0.
- The everyday wallet `send` MCP tool is two-phase: `send.prepare`
  validates and returns a short-lived, single-use `send_intent_id`; `send`
  accepts only that id and consumes the exact prepared intent, so an agent
  cannot dispatch that payment without first previewing it. The raw
  `ark.send.*` advanced MCP tools are NOT two-phase — they move funds in one
  call, gated only by their optional `dry_run` flag.
- `exit` defaults to a cooperative leave; it only starts a unilateral
  on-chain unroll when `--force-unroll-ack` matches the literal string
  `I_KNOW_WHAT_I_AM_DOING`, and that flag is mutually exclusive with
  `--onchain-address`. Because the verb is named `exit` but queues a
  cooperative leave by default, `printExitModeNotice` states on **stderr**
  which of the two actually ran and how to follow it — stdout keeps its
  machine-readable JSON. `EXIT_MODE_UNSPECIFIED` (a daemon older than the
  field) prints nothing rather than guessing; the whole point of the notice
  is to be right about which exit ran. The mutual-exclusion error names
  which flag to drop and why, since stating the constraint alone invites
  dropping `--onchain-address` and silently getting the more dangerous
  unilateral exit (`swapwallet.forceUnroll` carries the same wording).
- `channel.*` dials `ArkChannelService` through the same `getDaemonConn`
  transport as the other local commands. `parseChannelID` accepts either
  32-byte hex or the base64 representation printed by protobuf JSON;
  amounts must be positive signed 64-bit integers.
- Every channel mutation (`create`, `send`, `receive`, `pay`, `close`,
  `force-close`, `auto on`, and `auto off`) requires interactive confirmation or `--yes`. These
  development commands remain outside the `schema` and MCP surfaces.
- `channel create` sends a mandatory idempotency key. The caller may supply
  `--idempotency-key`; otherwise the CLI generates one, prints it on stderr,
  and reuses it while retrying transient transport and admission failures.
- `recovery escalate` refuses to run on non-interactive stdin unless
  `--yes` is passed — it never blocks on a y/N prompt an agent can't
  answer.
- **`ark vtxos list` defaults to the inventory set, not everything.** With no
  `--status`, the daemon lists every VTXO except forfeited and spent ones,
  newest first; only `live` entries are spendable. `--status` is repeatable and
  rejects `UNSPECIFIED`; `--all` expands to every concrete status and is
  mutually exclusive with `--status`. OOR checkpoint PSBTs are large, so the
  CLI sets `exclude_checkpoint_psbts` unless the caller is in the plain default
  listing or names `oor_final_checkpoint_psbts` in `--fields` — `--all` alone
  does not pull them.
- `ark vtxos refresh` is gated on fee consent: a real refresh fetches
  the dry-run estimate and prompts with it on a TTY, and refuses on
  non-interactive stdin without `--yes` (same posture as `leave --all`
  and `recovery escalate`). The MCP tool enforces the same contract
  through its `yes` argument — no prompt exists there, so a bare real
  refresh returns an immediate actionable error. `--dry-run` previews
  the itemized advisory estimate and never prompts. A failed estimate
  degrades to a "still charged the seal-time fee" warning and its
  total is absent on the wire (explicit proto presence) — it never
  blocks the flow and is never rendered as a zero fee.

## Deep Docs

- [docs/daemon_cli_guide.md](../../../docs/daemon_cli_guide.md) — Full CLI
  reference.
- [docs/wavewalletrpc_build.md](../../../docs/wavewalletrpc_build.md) — Build
  modes and what the wavewalletrpc tag enables.
- [rpc/wavewalletrpc/CLAUDE.md](../../../rpc/wavewalletrpc/CLAUDE.md) — Proto
  schema and per-message invariants.
- [swapwallet/CLAUDE.md](../../../swapwallet/CLAUDE.md) — Daemon-side
  implementation of the wallet verbs.
- [ARCHITECTURE.md](../../../ARCHITECTURE.md) — System-wide package map.
