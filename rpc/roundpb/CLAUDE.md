# rpc/roundpb

## Purpose

Generated protobuf/gRPC stubs for the round protocol, plus hand-written
support code: `service.go` (mailbox method name constants), `convert.go`
(proto <-> Go domain-type conversions, including the security-sensitive
`TreeFromProto` VTXO-tree deserializer), `batch_slot.go` (scheduled-batch
slot selection conversions), and `version.go` (the round flow version guard).

## Key Types

All `*.pb.go` files are generated — never edit directly; regenerate with
`make rpc`. The hand-written files define:

- `ServiceName` — Fully-qualified protobuf service name
  (`"round.v1.RoundService"`) used for mailbox event routing.
- Server→client push method names: `MethodJoinAck`, `MethodBatchInfo`,
  `MethodAwaitingInputSigs`, `MethodAggNonces`, `MethodAggSigs`,
  `MethodRoundFailed`, `MethodError`, `MethodJoinRoundQuote`.
- Client→server method names: `MethodJoinRound`, `MethodAcceptQuote`,
  `MethodRejectQuote`, `MethodSubmitNonces`, `MethodSubmitPartialSigs`,
  `MethodSubmitForfeitSigs` (boarding input sigs),
  `MethodSubmitVTXOForfeitSigs` (VTXO forfeit sigs).
- `TreeFromProto` / `TreeToProto` — Convert between `*VTXOTree` proto and
  `lib/tree.Tree`; `TreeFromProto` takes `WithMaxTreeNodes` to bound the
  deserialized node count (`DefaultMaxTreeNodes` = 5,000). Both carry a
  `lib/tree.AssetTreeContext` across the wire via `VTXOTree.asset_ref` and the
  per-node `input_asset_root` / `asset_amount` / `asset_commitment_root` fields,
  and `TreeFromProto` recomputes every node's `FinalKey` (it no longer returns
  nodes with a nil `FinalKey` for the caller to materialize).
- `OutpointFromProto`/`ToProto`, `TxOutFromProto`/`ToProto`,
  `PSBTFromBytes`/`ToBytes`, `MsgTxFromBytes`/`ToBytes`,
  `SchnorrSigFromBytes`/`ToBytes` — wire/proto ⇄ Go conversions for the
  round protocol's payload types.
- `SelectionFromProto` / `SelectionToProto` (`batch_slot.go`) — convert a
  join's scheduled-slot choice between `*BatchSlotSelection` and
  `fn.Option[batchschedule.Selection]`. The `nil` message and `fn.None` are
  the same fact in two encodings: the join requests event-driven timing and
  carries no slot at all, so a legacy join round-trips unchanged.
  `SelectionFromProto` rebuilds the schedule ID through
  `batchschedule.IDFromBytes` and the cutoff through
  `batchschedule.SelectionFromUnix`, so a malformed ID or cutoff is a decode
  error rather than a silently accepted slot.
- `FlowVersion` / `FlowVersionV1` / `ValidateFlowVersion` — the per-round
  choreography version stamped by the operator and validated by the
  client; fails closed on any version this build does not understand.

`MethodSubmitForfeitSigs` and `MethodSubmitVTXOForfeitSigs` are distinct
wire methods for two different payload types; see `round/CLAUDE.md` for
the `SubmitForfeitSigRequest` vs `SubmitVTXOForfeitSigsToServer`
distinction.

## Relationships

- **Depends on**: `lib/tree`, `lib/types` (conversion targets in
  `convert.go`), `lib/batchschedule` (conversion targets in `batch_slot.go`),
  `github.com/lightninglabs/tap-sdk` (`ParseAssetRef`, for
  canonical asset-reference validation); otherwise generated proto types only.
- **Depended on by**: `round` (outbox routing, proto conversions, flow
  version), `db` (persisting round/VTXO proto blobs), `waved` (proto
  conversion, flow version).

## Invariants

- **Never edit generated code** — regenerate via `make rpc`.
- Method name constants in `service.go` must match the proto service
  definition; mismatches silently drop events at the mailbox router.
- `TreeFromProto` enforces a pre-order invariant (child index > parent
  index), a **single-parent** invariant (no node may be named as a child
  twice), and bounds on child/output indices; this is what prevents a
  malicious server from encoding cycles, shared children, or
  out-of-range references in a `VTXOTree` and DoS-ing tree traversal. Do
  not relax these checks. The pre-order check alone does **not** imply
  single-parent: two parents at indices 0 and 1 can both name child 5
  and both satisfy `childIdx > i`, which decodes a DAG whose shared
  subtree every recursive walk re-visits once per path reaching it.
- `TreeFromProto` additionally requires every node other than the root
  to be claimed exactly once, so the decoded shape is a single connected
  tree rather than a forest. Without it a sender can pad a message up to
  the node cap with nodes no walk from `Root` reaches, each of which is
  still deserialized and run through `tree.ComputeFinalKey`.
- Before parsing keys or allocating node outputs, `TreeFromProto` enforces
  aggregate limits defaulting to 10,000 outputs and 50,000 co-signers. The node
  cap defaults to 5,000; positive node options scale all three budgets. Explicit
  zero disables the per-tree node cap while keeping default aggregate work
  budgets. Batch conversion applies these budgets across all paths
  before parsing its commitment transaction.
- The same three structural invariants plus a node cap
  (`DefaultMaxTreePathNodes`) are enforced by `arkrpc.TreePathToTree`,
  the sibling decoder on the untrusted indexer receive path. Keep the
  two in step: a shape rejected by one and accepted by the other is a
  gap, not a difference in trust level.
- **Asset trees are all-or-nothing on the wire.** Any per-node asset field
  (`input_asset_root`, `asset_amount`, `asset_commitment_root`) without a
  `VTXOTree.asset_ref` is rejected, so a sender cannot smuggle asset material
  into a tree that decodes as Bitcoin-only. `asset_ref` must round-trip
  `tapsdk.ParseAssetRef` in canonical encoding — a non-canonical spelling of the
  same asset is rejected rather than normalized, so two encodings can never
  produce two identities for one asset. `TreeToProto` runs the same validation
  on the way out, so a malformed asset context fails at the sender.
- **Asset nodes derive `FinalKey` from the asset signing tweak.** When an asset
  context is present, `TreeFromProto` tweaks with `Tree.SigningTweak(node)`,
  which is `TapBranch(sweep_tapscript_root, input_asset_root)`, instead of
  `sweep_tapscript_root` alone. Using the sweep root on an asset tree yields
  keys that fail `VerifySigned`. The wire carries no tweak: field 7, the old
  `signing_tweak`, is reserved, because a tweak taken as given can hide a
  script path beside the sweep leaf.
- `ValidateFlowVersion` must reject any `FlowVersion` other than the
  versions this build implements (currently only `FlowVersionV1`); never
  make it permissive by default.

## Deep Docs

- [rpc/CLAUDE.md](../CLAUDE.md) — Parent rpc package overview.
- [ARCHITECTURE.md](../../ARCHITECTURE.md) — System-wide package map.

`JoinRoundRequest.supports_round_retry` negotiates bounded survivor recovery.
`ClientRoundFailedResp.replacement_round_id` explicitly abandons the old
unfinalized attempt and offers a fresh one; `retry_attempt` must advance once
and never exceed the client's hard limit. Empty replacement metadata retains
the ordinary terminal-failure behavior for older peers.
