# lib/tx/oor

## Purpose

OOR-specific transaction builders and validators for out-of-round transfer
packages. Combines checkpoint and Ark transaction construction, validates the
structural relationships between them, and provides serialization for submit and
finalize packages.

## Key Types

- `SubmitPackage` — v0 OOR submit payload: Ark tx PSBT plus checkpoint PSBTs.
  SessionID derived from unsigned Ark txid.
- `FinalizePackage` — v0 OOR finalize payload: Ark tx PSBT plus finalized
  checkpoint PSBTs with tap tree metadata.
- `ValidatedSubmitPackage` — Output of structural validation ensuring canonical
  ordering, checkpoint/input matching, and witness UTXO presence.
- `CheckpointOutput` / `RecipientOutput` / `CheckpointInput` — Builder inputs
  for PSBT construction.
- `RecipientAsset` — The Taproot Asset an Ark recipient output carries
  (non-zero asset root, ref, units). An asset output pays to its policy
  composed with the asset root; `ValidateAsset` checks that and
  `RoutingPkScript` returns the uncomposed policy script that addresses the
  owner.
- `TaprootAssetTransfer` — Versioned (`TaprootAssetTransferVersion = 0`, magic
  `WAVTAPOR`), SHA-256-checksummed container (checksum covers header, slot
  lengths, checkpoint slots, and Ark package) of opaque sealed checkpoint and
  Ark asset packages. Requires at least one non-empty checkpoint slot (empty
  slots mark plain Bitcoin checkpoints such as an operator carrier float).
  Capped at `MaxTaprootAssetPackageBytes` (2 MiB) per package and
  `MaxTaprootAssetTransferBytes` (3 MiB) total encoded size so every valid
  container fits inside the 4 MiB mailbox transport and 16 MiB OOR snapshot
  TLV limits.
- `CarrierInput` / `CarrierPlanRequest` / `CarrierPlan` — Closed-sum carrier
  accounting inputs and output plan for operator-funded asset OOR transfers
  under the unified carrier pool (all spent asset carriers reclaim into
  operator float change).
- `CheckpointArtifact` — Wraps checkpoint PSBT with tap tree sidecar metadata.

## Key Functions

- `BuildArkPSBT` — Constructs deterministic Ark PSBT spending checkpoint
  outputs, enforcing fee-less transfers and canonical ordering.
- `BuildCheckpointPSBT` — Wraps checkpoint.BuildPSBT with tap tree metadata.
- `BuildComposedTaprootTapLeafScript` — Builds a BIP-341 tapleaf control block
  for an asset checkpoint output composed via `ComposeWithSiblingRoot`.
- `PlanAssetCarriers` / `RequiredCarrierLeaseSat` / `ValidateCarrierFloatKeys`
  / `ParseCarrierPubKey` — Computes exact operator float change (reclaiming all
  spent asset input carriers into the carrier pool with zero sender Bitcoin
  change output), enforces the output floor on operator change, validates
  33-byte compressed carrier pubkeys, and enforces float/operator x-only key
  separation.
- `ValidateSubmitPackage` / `ValidateSubmitPackageSigned` — Structural (resp.
  signature+VM) validators for a submit package.
- `ValidateFinalizePackage` / `ValidateFinalizePackageSigned` — Structural
  (resp. signature+VM) validators for a finalize package.
- `(*SubmitPackage).Validate` / `(*FinalizePackage).Validate` — Convenience
  wrappers around the structural validators above.
- `MarshalSubmitPackage` / `UnmarshalSubmitPackage` — Versioned TLV
  encode/decode for a submit package.

## Relationships

- **Depends on**: `lib/arkscript` (policy types, spend helpers), `lib/tx/arktx` (validation, TxVersion),
  `lib/tx/checkpoint` (BuildPSBT, Input/SpentVTXORef aliases),
  `lib/tx/psbtutil` (Serialize/Parse).
- **Depended on by**: `oor` (session state machine), `rpc/oorpb` (wire
  payloads), `waved` (RPC server), `unroll` (proof assembly).

## Invariants

- `SubmitPackage.SessionID` is stable (derived from unsigned Ark txid) across
  restarts and retries.
- Checkpoint set must exactly match Ark input references (no missing, no extra).
- Each Ark input spends checkpoint output index 0 (canonical v0 mapping).
- Witness UTXOs must be present in Ark PSBT inputs (package is self-contained).
- Each checkpoint PSBT output must carry standard PSBT tap tree metadata
  (`TaprootTapTree`); required for finalization and script-VM validation.
- Fee-less constraint: sum(checkpoint inputs) == sum(recipient outputs excluding
  anchor).
- Anchor output always last with value 0.

## Deep Docs

- [ARCHITECTURE.md](../../../ARCHITECTURE.md) — System-wide package map.
