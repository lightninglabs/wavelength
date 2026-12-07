# tapassets

## Purpose

Builds asset boarding outputs (`Onboarder`), caller-funded batch anchors
(`BatchAnchorCommitter`), and asset VTXO trees (`BuildAssetTree`) through
tap-sdk, and verifies a client's asset VTXO before it signs (`VTXOVerifier`).
Durable journals retain committed packages for restart recovery.

## Key Types

- `Onboarder` — Moves asset wallet inventory into a composed boarding output that
  an `OnboardingFunder` pays for, returns asset change, and journals the owner
  keys, funded template, sealed package, and signed transaction.
- `OnboardingFunder` — The wallet that pays an onboarding's Bitcoin: fee
  estimates, funding an outputs-only template without signing it, leases, and
  signing its own inputs. The asset backend signs the asset anchors at
  publish.
- `Claimer` / `ClaimRequest` — Spends a confirmed composed output through
  its owner's exit leaf and moves the asset to keys the asset wallet derives,
  so it becomes an ordinary holding. The claim keeps the output's full value
  and adds a zero-value P2A anchor, so the caller relays it with a CPFP
  child. The journal pins the derived keys before the commit and the signed
  transaction before the publish. `Prepare` signs a claim without recording
  it in the asset backend, so the caller can record it first. A claimed output holds one input
  per issuance of its asset, and a claim always supplies their proof files
  with the publish, since the backend may never have seen their history. The
  journal's request digest leaves the proof files out, so a proof rebuilt
  after a reorganization still serves a journaled claim.
  `DecodeAssetVTXOClaimInputs` reads, for each issuance an asset VTXO's leaf
  holds, the proof path down to the leaf and the OP_TRUE witness from the
  leaf's sealed package. A leaf transition that merges inputs extends the
  path of its first virtual input, which its proof spends, and carries the
  other inputs' paths as co-input paths.
- `SelectOnboardingProofs` / `ExportOnboardedProofs` — Pick and export the
  confirmed proofs of the spendable asset anchors (BIP-86 and UniquePedersen)
  that fund an onboarding (smallest covering anchor, else a single-issuance
  pool, else largest anchors across issuances up to `MaxTransitionInputs`
  distinct issuances and inputs per issuance), and export every onboarding
  leaf proof once the transfer confirms (`ErrOnboardedProofPending` before).
- `BatchAnchorCommitter` — Creates caller-funded asset batch outputs.
  `DeriveScript` produces the batch output script before funding, `Commit`
  seals the transfer package against a funded PSBT, and `Publish` records the
  finalized anchor PSBT in the asset backend.
- `BatchAnchorRequest` / `BatchAnchorCommit` / `BatchAnchorScript` — The
  request describing the asset move (sources, amount, cosigners, sweep leaf,
  output index), the sealed result, and the derived batch output script with
  its internal key, signing tweak, and Taproot Asset commitment root.
- `BatchAnchorSource` / `BatchAnchorChange` — One confirmed asset input
  (proof file, anchor outpoint, verifier), and the optional surplus output
  returned to the operator's asset wallet via `DeriveBatchAnchorChange`.
- `BuildAssetTree` / `AssetTreeRequest` / `TreeMaterializerConfig` — Builds an
  asset VTXO tree beneath a batch output, returning a `lib/tree.Tree` whose
  node outputs commit to the asset transitions.
- `BuildOORTransfer` / `OORTransferRequest` / `OORTransfer` — Commits the
  asset transitions of an OOR transfer that spends up to
  `MaxOORAssetInputs` asset VTXOs: each VTXO's pieces move into its
  checkpoint output, then the Ark transaction merges them, per issuance, into
  the new asset VTXOs (a recipient and the sender's asset change). Bitcoin
  checkpoints, such as a leased carrier, and Bitcoin outputs ride along
  unchanged. The Ark package holds every new asset VTXO's proof, so
  `DecodeAssetVTXOClaimInputs` reads their pieces from it.
- `TreeRootAssetSource` / `TreeRootAssetInput` — The asset states held by the
  batch output that the tree's root node spends, plus the optional 32-byte
  `BatchAssetRoot` composed beside the sweep leaf in `BatchPkScript`.
  `BatchAnchorCommit.RootSource` feeds straight into
  `TreeMaterializerConfig.Root`.
- `TreeLeafAnchor` / `StandardVTXOLeafAnchor` — Taproot material (uncomposed
  pkScript, internal key, canonical tap leaves) for a leaf VTXO output, before
  the asset root is composed in.
- `VTXOVerifier` — Implements the round package's `AssetVTXOVerifier`. It
  checks the sealed package of a client's asset leaf and verifies the leaf's
  proof path back to the confirmed deposits. `VerifyOORAssetVTXO` verifies one
  output of a sealed OOR Ark package (supporting multi-output Ark transactions
  and merged multi-input `CoInputPaths`) using `NewOORProofVerifier`, which
  restricts unconfirmed anchor steps to transactions present in the
  authenticated commitment-tree lineage and OOR packages.
- `ProofChainVerifier` / `TapdProofChainVerifier` — The asset backend seam:
  chain verification of one confirmed proof file. tapd rejects a grouped
  asset whose group it does not know, and answers a valid proof of an asset
  it has not stored with an error, since it cannot describe the asset. The
  tapd implementation retries a rejected or failed file after inserting its
  issuance proof into tapd's universe. A reissuance carries no group key
  reveal, so tapd first syncs the group's anchor issuance from its federation
  servers.
- `LocalProofChainVerifier` — The asset backend seam for a backend that
  decides on its own chain view and trusted groups, such as tap-sdk's
  embedded engine. It asks the backend once and never writes to it.
- `Store` — Durable, atomic journal persistence for attempts and completed
  transition packages. `ErrStoreNotFound` signals an absent key. Callers own
  workflow serialization and wallet input reservations.

## Relationships

- **Depends on**: `github.com/lightninglabs/tap-sdk` (wallet) and its
  `customanchor` package (custom-anchor requests, proof verifiers),
  `lib/tree` (`Node`, `Tree`, `LeafDescriptor` structures to materialize
  into), `lib/arkscript` (leaf policy construction for
  `StandardVTXOLeafAnchor`), `lib/tx/psbtutil` (PSBT encode/decode).
- **Depended on by**: `waved`, which installs `VTXOVerifier` on the round
  actor when `assets.enabled` is set, and funds asset deposits from its own
  wallet through `Onboarder`.
  Operator-side batch APIs have no production caller in this repository.
- **Sends** / **Receives**: none. This is a synchronous library, not an actor;
  it exchanges no mailbox messages.

## Invariants

- **Journaled commits are replay-safe, not retry-safe.** Every backend commit goes
  through `customAnchorCommitJournal`: the sealed package is written to `Store`
  under a deterministic key before the caller sees it, and a later call with the
  same request digest decodes the journaled package instead of committing again.
  The journal write uses `context.WithoutCancel` plus a bounded timeout, so a
  cancelled request still records what the backend already sealed.
  `BuildOORTransfer` is the exception: its commits are caller-funded and
  lock no coins, so a lost result is rebuilt, and the caller keeps the
  result until the transfer settles.
- **A journal key is bound to one request digest.** The digest is computed over
  the request under a domain-separated hash (`wavelength/asset-tree-request/v0`
  for trees). Loading state whose digest does not match the current request is
  an error, not a silent overwrite — it means the caller changed the request
  under a key that already sealed a different transition.
- **`ErrReconciliationRequired` means "do not retry blindly."** When the backend reports
  a publish attempt with an unknown outcome, `Publish` joins this sentinel onto
  the error. The transaction may already be in flight; the caller must check the
  real outcome before re-publishing. A claim is the exception: once the backend
  reports no record of it, `Claimer` publishes it again, because the backend keys a
  transfer by its anchor transaction and a second publish attaches to the
  first.
- **Value and asset amount must both be conserved.** `AssetTreeRequest` requires
  `BatchOutput.Value` to equal the sum of leaf amounts (node transactions pay
  zero fee, for v3 ephemeral-anchor relay) *and* the leaf asset amounts to sum
  exactly to `AssetAmount`. Every leaf must carry a non-zero asset amount.
- **Batch anchor output indexes must be final before deriving change.**
  `BatchAnchorRequest.OutputIndex` and `BatchAnchorChange.OutputIndex` are
  committed to by the derived script, so the anchor transaction's output layout
  cannot shift after `DeriveScript`.
- **Exactly one of `ProofFile` and `ProofPath` is set** on a
  `TreeRootAssetInput`: a confirmed asset state versus one with unconfirmed
  transitions still in the path.
- An empty `Witness` on a source or root input asks the backend to sign that asset
  input; a non-empty stack is taken as caller-supplied authorization.
- **The funder pays, and the backend only commits.** The funder sees an outputs-only
  template whose asset outputs are reduced, down to dust, by the spent
  anchors' value net of the fee for their key-path weight, so it selects only
  what the anchors leave uncovered; anchor value beyond that goes to its
  change. The Onboarder then lays the transaction out as anchors, funder
  inputs, asset outputs, funder change, and commits it caller-funded exact,
  so the backend adds no input or output. The funder may reorder what it funds; only
  its inputs and change are taken from its template. Each funder input must
  spend a native SegWit output (`NativeSegWitScript`), since a scriptSig
  would change the txid the backend seals. Fee rates stay in sat/kWU throughout.
- **Funded coins are journaled before the commit.** A retry reuses the
  journaled template and renews its leases, so it spends the same coins, and
  a sealed package renews them until it publishes. A refused commit, or a fee
  above `MaxFeeSat`, releases them and clears the template, unless the
  release fails, which keeps the template for the retry. Releases and the
  template's journal write outlive a cancelled caller; an ambiguous commit
  keeps the coins.
- **The backend signs its anchors at publish.** Every anchor has a backend-signed
  plan, so it reaches publication unsigned, and the funder signs and finalizes
  only its own inputs. The funder signs a copy in which the anchors carry no
  derivation info and its inputs carry the derivations journaled with the
  funded template, so a wallet that shares the asset wallet's keys cannot sign an anchor.
  The Onboarder rejects a package that is not caller-funded exact.
- **Anchor leaves match their Ark policy tree.** tap-sdk pairs adjacent
  `TapLeaves`, while arkscript splits a policy's leaves in halves. When both
  layouts produce the same root, `anchorPlan` passes `TapLeaves` directly;
  otherwise (for non-power-of-two policies such as 6-leaf vHTLCs, or
  non-canonical caller order), `anchorPlan` serializes the policy's root
  branch as a TapBranch preimage in `SerializedSibling` so the composed output
  always matches the policy's control blocks.
- **A transition merges at most `MaxTransitionInputs` inputs per issuance.**
  Each extra input becomes a co-input path of the proof path step, which
  tap-sdk bounds. Plans above the bound fail with
  `ErrTooManyTransitionInputs` before the backend seals anything.
- **An asset Ark transaction is still canonical.** It orders outputs by
  value and script like any Ark transaction, but an asset output's script
  commits to a root that depends on the output order through the split
  commitment. `BuildOORTransfer` previews a layout and accepts it only once
  the composed scripts sort into that layout, varying the OP_TRUE key domain
  when the layout does not settle (`ErrOOROrderingUnresolved` after
  `maxOOROrderingNonces`). Two outputs may not pay the same value to the
  same script, where an asset output counts with its uncomposed policy
  script. Every plain (non-asset) P2TR output in `OORTransferRequest.Outputs`
  must carry a matching `VTXOPolicyTemplate` so `planOORArk` can populate
  BIP-371 `TaprootInternalKey` and `TaprootTapTree` on the anchor PSBT for
  Taproot exclusion proofs.
- **An OOR transfer keeps every new proof path within tap-sdk's bounds.**
  Each transfer adds two unconfirmed steps, and a merge nests the other
  VTXOs' paths one level deeper as co-input paths. `BuildOORTransfer`
  refuses, with `ErrOORProofLimit`, a piece without room for two steps
  before any commit, and a merge in which any piece could exceed the
  co-input nesting or size bounds before the Ark commit, since the backend
  picks which input the transition spends. After the Ark commit it checks
  the exact paths every new asset VTXO reads.
- **An asset VTXO is verified against its round, not a wallet.**
  `VTXOVerifier` requires the leaf package to seal the leaf's own
  transaction, and every asset output to land in the VTXO under an OP_TRUE
  script key and commit to the leaf's asset root. Every unconfirmed proof
  step must anchor in the commitment transaction or on the client's tree
  path. Deposits from other clients are not in this wallet, so their anchor
  inventory comes from `customanchor.DeriveConfirmedProofInventory`, and the
  backend only verifies the confirmed proof chain.
- **Custom spend tx-context is stamped before asset commitment.**
  `OORAssetInput.CustomSpend` must bind to `Checkpoint.SpentVTXO.Output.PkScript`
  (`VerifyBindsToPkScript`), rejects mixed block-height and timestamp locktimes
  across Ark inputs, and stamps CLTV `LockTime` and non-final/CSV `Sequence`
  constraints onto both checkpoint and Ark templates before `driver.Commit` so
  composed vHTLC claim and timeout-refund transitions commit against the final
  transaction IDs. `claimTemplate` propagates `ExitSpend.RequiredLockTime` and
  sequence constraints while `Claimer.sign` supplies `ExitSpend.Conditions`
  (e.g. preimage witnesses) on unilateral claims; `claimRequestDigest` folds
  both in only when non-empty so standard deposit and VTXO claim v1 digests
  stay byte-identical across upgrades. `Claimer.sign` verifies the finalized
  witness with `txscript.NewEngine` against the claimed output before
  journaling or publishing (`ErrClaimWitnessInvalid`).

## Deep Docs

- [lib/tree/CLAUDE.md](../lib/tree/CLAUDE.md) — The tree structures this
  package materializes assets into.
- [lib/arkscript/CLAUDE.md](../lib/arkscript/CLAUDE.md) — Policy and taproot
  script construction used for leaf anchors.
- [ARCHITECTURE.md](../ARCHITECTURE.md) — System-wide package map.
