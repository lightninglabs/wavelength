# lib/tree

## Purpose

VTXO tree construction, materialization, and MuSig2 signing session management.
Builds the Merkle-like transaction tree structure used in Ark rounds, from leaf
descriptors through branch nodes to the batch output.

## Key Types

- `Tree` — Complete VTXO or connector tree: root outpoint, root output, optional 32-byte `BatchAssetRoot` (Taproot Asset commitment sibling composed beside `SweepTapscriptRoot` in `BatchOutput` for asset trees), node hierarchy, and traversal helpers. `Verify` checks structure plus value flow; `ValidateValueConservation` exposes the funding check separately for callers that have already bound `BatchOutput` to an authoritative prevout. Built via `BuildVTXOTree` or `BuildConnectorTree`.
- `Node` — Single tree node representing a transaction in the tree (branch or leaf).
- `LeafDescriptor` — Describes a single VTXO leaf: amount, owner pubkeys, cosigner keys, CSV delay.
- `VTXODescriptor` — Interface for VTXO metadata needed by tree construction (amount, cosigners, owner key).
- `ConnectorDescriptor` — Describes a connector output for forfeit transaction construction.
- `Structure` — Intermediate tree layout built by `BuildStructure` before materialization.
- `StructureConfig` — Configuration for tree building (radix, partition weight function).
- `SignerSession` — MuSig2 signing session for tree transactions, wrapping `input.MuSig2Signer`.
- `Materializer` / `BTCMaterializer` — Interface and implementation for materializing tree nodes into actual Bitcoin transactions.
- `TreeAssembler` — Two-pass builder (`BuildStructure` then `Materialize`) driven by `TreeConfig`.
- `AssetTreeContext` — Side table attached to a `Tree` (`Tree.AssetContext`)
  holding everything an asset-carrying tree needs beyond the Bitcoin structure:
  the `AssetRef`, each node's input asset root (the Taproot Asset commitment
  leaf hash of the output it spends), the per-node asset amount, and the
  per-leaf asset commitment root and sealed transfer package. It holds no
  tweaks: `Tree.SigningTweak` derives them. Builders populate it before
  sharing the tree; `Validate(root)` checks it against the node graph. `nil` (or
  `IsEmpty`) means a Bitcoin-only tree.
- `Queue[T]` — Generic queue used internally for BFS tree traversal.

## Relationships

- **Depends on**: `lib/arkscript` (taproot script construction, policy templates, `SpendInfo`).
- **Depended on by**: `round` (tree construction/validation), `oor` (tree references), `db` (tree serialization).

## Invariants

- `DefaultRadix` is 2 (binary tree). Each internal node has at most 2 children.
- `NumLeafOutputs` is 2 per leaf transaction (VTXO output + sweep output).
- Cosigner keys must be deduplicated (`UniqueCosigners`) before computing the final MuSig2 key.
- Tree materialization is deterministic given the same leaf descriptors and operator key.
- `ValidateVTXODescriptors` / `ValidateConnectorDescriptor` must pass before tree construction.
- `Tree.Verify` requires a non-nil `BatchOutput`, checks that every reachable
  node spends its declared parent output, enforces monetary bounds, and
  requires each node to preserve the parent's exact value. Tree transactions
  pay zero fee for v3 ephemeral-anchor relay. Callers accepting an untrusted
  tree must bind `BatchOutput` to the authoritative commitment output before
  calling `Verify` or `ValidateValueConservation`. Extracted client paths retain
  every node output but prune unrelated child nodes, so value validation sums
  all outputs and recurses only into retained children. The traversal rejects
  cycles and nodes shared by multiple parents. `Node.Verify` checks only
  parent-child outpoint topology and is not a trust-boundary validator.
- **An asset tree signs under the asset signing tweak, not the sweep root.**
  When `Tree.AssetContext` is non-nil, each node's `FinalKey` is computed from
  its cosigners and `Tree.SigningTweak(node)`, which is
  `AssetSigningTweak(SweepTapscriptRoot, InputAssetRoot(node.Input))`, a
  TapBranch of the sweep leaf and the asset commitment. The Bitcoin-only path
  uses `SweepTapscriptRoot`. Mixing the two produces a key that verifies
  against neither. No caller may accept a tweak as given: one taken from the
  wire can commit to any script, such as an OP_TRUE leaf that lets anyone
  spend the output before expiry.
- **Every retained child edge binds its parent output script to the child.**
  `ValidateChildScripts` recomputes each child key from its declared cosigners
  and `Tree.SigningTweak`, then requires the parent output at that child's
  index to pay the recomputed taproot script. `ValidateScripts` applies the
  same rule to the batch output as well. Structural outpoint links and value
  conservation do not establish this ownership relation.
- **The script check binds the tweak to the asset root, and the asset proof
  binds the asset root to the commitment.** `AssetSigningTweak` hashes an
  opaque 32-byte asset root, so `ValidateScripts` alone accepts a root of
  `TapBranch(OP_TRUE leaf, commitment leaf)`, an output anyone can spend. The
  client's asset VTXO check (`tapassets.VTXOVerifier`) closes this at round
  time: its proof path holds one verified step per output from the batch
  output down to the VTXO, and each step proves the commitment leaf `C` beside
  one sibling `S` in that exact output. Taproot's commitment binding then
  forces `TapBranch(C, S) = TapBranch(sweep, A)`, so `{C, S} = {sweep, A}`,
  and since `C` is not the sweep leaf, `A = C`. Neither check suffices alone:
  without the script check an operator can hide a leaf beside `C` as `S`.
  `TestAssetRootBoundByAnchorProof` (`tapassets`) pins both halves. Only a
  client with an asset request runs that proof, so the round refuses an asset
  tree for a Bitcoin request.
- **Cache-aliasing invariant**: a `*Tree` is effectively immutable once published from
  a builder or resolver. Multiple downstream consumers may share the same `*Tree`
  pointer through caches and ancestry-fragment slices. Silently mutating a shared
  tree's nodes or root would corrupt every aliasing reader. Callers that need to
  transform a tree must clone it first.

## Deep Docs

- [lib/CLAUDE.md](../CLAUDE.md) — Parent lib package overview.
- [ARCHITECTURE.md](../../ARCHITECTURE.md) — System-wide package map.
