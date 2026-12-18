# Asset Model Findings

This file records what the Lean asset model found. Each finding names the
intended property, the counterexample, its classification, the theorem that
pins it, the vectors that tie it to production, and the code involved.
Properties that hold are listed in `README.md` and proved in the model.

## 1. Asset tree tweaks are not bound to the sweep leaf (fixed)

Class: production gap in client tree validation, under a malicious or faulty
operator. Fixed: every asset tree tweak is now derived, never received.

Intended property: every output of an asset VTXO tree can be spent only
cooperatively, by the tree's MuSig2 key, or by the operator's time-locked
sweep. For a node output this means its taproot tweak equals
`TapBranch(sweepLeaf, nodeAssetRoot)`, which is how
`tapassets/tree_materializer.go` builds it.

Production before the fix: the asset tree context stored a signing tweak per
node, taken from the wire unchanged, and checked only that it was 32 bytes.
`Tree.ValidateChildScripts` and the round-time root check derived each
output's expected script from that same tweak, so a tweak and the output it
produced always agreed, whatever the tweak committed to. Only the incoming and
indexed ancestry path recomputed the batch output as P2TR(cosigners,
TapBranch(sweepRoot, BatchAssetRoot)) (`validateExpiryFragment`,
`vtxo/authenticated_expiry.go`), and nothing recomputed a branch or a leaf.

Counterexample: a balanced tree whose root tweak is
`TapBranch(OP_TRUE leaf, rootAssetRoot)`. Value conservation, the asset
context, and the child scripts all passed, and anyone could spend the output
that funds the root through the OP_TRUE leaf as soon as the commitment
transaction confirmed. The same held for a branch or a leaf, and for an opaque
tweak with no known preimage, which can hide any script tree.

Fix: the asset tree context records each node's input asset root, the
commitment leaf hash of the output the node spends, and no tweak. The round
wire carries `input_asset_root` and reserves the old `signing_tweak` field.
`tree.AssetSigningTweak` computes `TapBranch(sweepRoot, assetRoot)`, and
every site that needs an asset tweak calls it: `Tree.SigningTweak` (signing,
`FinalKey` on decode), `Tree.ValidateScripts` (the batch output and every
child output, called by the round-time binding check), the ancestry check
`validateExpiryFragment`, and the server's tree materializer. An output that
commits to any other script tree no longer matches the script derived for it.

Theorems: `production_accepts_spendable`, `tweak_unbound`,
`intended_timeLocked` (`Assets/Tree.lean`). The first two describe the check
as it stood before the fix; `Tree.lean` transcribes that check.

Vectors: `asset_tree/spendable-root`, `asset_tree/spendable-branch`,
`asset_tree/spendable-leaf`, `asset_tree/opaque-branch`. They were known
divergences in `lib/tree/lean_asset_vectors_test.go`; the replay now runs
`Tree.ValidateScripts` and agrees with the intended check on all of them.
`TestAssetTreeRefusesHiddenLeaf` (`lib/tree`) spends a real MuSig2 tree's
output through the hidden OP_TRUE leaf at the root, a branch, and a leaf, and
shows the script check refuses each tree.

Residual, closed by the asset proof: the derived tweak binds each output to
`TapBranch(sweepLeaf, A)`, but `A` is still an opaque hash from the wire. An
operator could send `A = TapBranch(OP_TRUE leaf, C)` for a real commitment
leaf `C`, tweak the output to match, and pass `Tree.ValidateScripts`; the
OP_TRUE leaf at depth two would let anyone spend the output. The client
refuses such a tree at round time, before it sends nonces or signs any tree
transaction or forfeit, because its asset VTXO check binds `A` for every
output on its path:

- `CommitmentTxReceivedState` runs the script check
  (`round/transitions.go`, `verifyVTXOTreeRoot`), then `validateRequestedVTXO`,
  which composes the VTXO output from the client's own policy and the leaf
  asset root, then `verifyRequestedAssetVTXO`, which calls
  `VTXOVerifier.VerifyAssetVTXO` (`tapassets/vtxo_verifier.go`).
- `VerifyAssetVTXO` verifies the proof path of every asset output in the
  leaf with tap-sdk's `customanchor.VerifyAnchorProofPaths`, and
  `checkProvenOutput` requires each path to end in the VTXO's outpoint.
- tap-sdk verifies every unconfirmed step of a path with tapd's
  `Proof.Verify`, whose inclusion check derives the step's output key from its
  internal key, the commitment leaf `C`, and one sibling `S`, and compares it
  with the anchor transaction's output. The step must spend the previous
  step's anchor, and `roundProofVerifier.VerifyUnconfirmedAnchor` requires its
  transaction to be the commitment transaction or a node transaction of the
  client's path, by TXID, and its anchor to be the batch outpoint, a node
  input, or the VTXO.
- Each node transaction has one input, the output that funds it. A path that
  ends in the VTXO must therefore hold one verified step per output: the
  batch output, every branch output down to the leaf, and the VTXO.

At each such output, Taproot's commitment binding forces the proof's internal
key and `TapBranch(C, S)` to equal the tree's MuSig2 key and
`TapBranch(sweepLeaf, A)`, so `{C, S} = {sweepLeaf, A}`. `C` is a tapd
commitment leaf, not the sweep leaf, so `A = C`. The VTXO output is the same
with the client's policy root in place of the sweep leaf. The two checks need
each other: a tapd-valid output that hides an OP_TRUE leaf as `C`'s sibling
fails the script check, and an output that hides it beside `C` inside `A`
fails the proof. `TestAssetRootBoundByAnchorProof` (`tapassets`) builds the
hostile output at the batch output, a branch output, a leaf's funding output,
and the VTXO, spends each through its OP_TRUE leaf, and shows that the
script check accepts each tree while no sibling makes the asset's tapd
inclusion proof verify against it. The binding rests on tap-sdk verifying
every step's inclusion proof; the server builds `A` from tapd's commitment
leaf, so it needs no change.

The proof binds `A` only for a client that runs it, which is a client with an
asset VTXO request. A Bitcoin client's leaf could otherwise be placed in an
asset tree with `A = TapBranch(OP_TRUE leaf, x)` on its path: the script check
passes, no proof runs, and the client would sign a tree whose funding output
anyone can spend. `validateRequestedVTXO` (`round/transitions.go`) therefore
refuses any tree with an asset context for a Bitcoin request, in
`CommitmentTxReceivedState`, before any nonce or signature. Each request is
still matched to a tree of its own kind, so a round with both kinds of tree
is unaffected. `TestCommitmentTxReceivedRefusesBitcoinVTXOInAssetTree`
(`round`) builds this tree, spends its batch output through the hidden leaf,
and shows the client fails the round instead of advancing to signing.

## 2. Leave admission accepts asset VTXOs that the FSM then refuses

Status: fixed. Both callers now admit through `checkLeaveAdmission`
(`waved/rpc_leave_admission.go`), which refuses an asset VTXO that
`CheckForfeitAdmission` admits. A leave of every VTXO and a sweep of every
VTXO skip it, and an explicit leave of it fails with
`ErrAssetVTXORequiresTransition`. The text below describes the code before
the fix.

Class: production bug (liveness). A leave of every VTXO, a sweep of every
VTXO, or an explicit leave of an asset VTXO fails as a whole whenever an asset
VTXO is among the targets.

Intended property: whatever the daemon's leave callers admit, the VTXO FSM
then reserves.

Production: both leave callers use `CheckForfeitAdmission`
(`vtxo/forfeit_admission.go:21`) as their whole admission rule, and it reads
only the status, admitting `Live` and `Expired`.

- `admitLeaveTargets` (`waved/rpc_leave_admission.go:79`), called from
  `LeaveVTXOs` (`waved/rpc_server.go:2638`) for selection=all or for explicit
  outpoints. The wallet reserves the admitted set with a
  `ReserveForfeitRequest` that leaves `AllowAssetTransition` unset
  (`wallet/wallet.go:2468`). The dry-run preview runs the same filter, so it
  lists outpoints the real dispatch then refuses.
- `sweepAllTargets` (`waved/rpc_leave_admission.go:158`), for a sweep of every
  VTXO, reserved the same way (`wallet/wallet.go:3513`).

The FSM refuses a `PendingForfeitEvent` without the flag for an asset VTXO in
both states (`vtxo/transitions.go:206`, `vtxo/transitions.go:1869`), and the
manager rolls back the whole reservation on the first refusal
(`vtxo/manager.go:3253`).

`CheckForfeitAdmission` itself is right for its contract: asset-preserving
forfeits share it and reserve with the flag set (`wallet/wallet.go:1845`). The
fix belongs in the two waved callers, which should refuse or skip asset VTXOs,
so the vectors pin the gap there.

Counterexample: a live asset VTXO. Both callers admit it, and
`LiveState.ProcessEvent(PendingForfeitEvent{AllowAssetTransition: false})`
returns `ErrAssetVTXORequiresTransition`. An expired asset VTXO is admitted by
an explicit leave and refused the same way; a sweep does not list it.

Theorems: `admission_sound` (proves `AdmissionSound` for the fixed callers;
before the fix `admission_unsound` refuted it), `leaveAdmission_eq_intended`
(the callers' rule is the intended one), `asset_guard` (no
reservation without the flag moves an asset VTXO into a forfeit or a spend,
from any state), `admission_sound_btc` (the callers' rule is sound for Bitcoin
VTXOs), `leaveIntended_sound` (`Assets/Vtxo.lean`).

Vectors: `leave/live-asset` and `leave/expired-asset` were known divergences
in `waved/lean_asset_vectors_test.go`, which runs both callers over a stored
VTXO in every status. The fix cleared both, and every `leave` vector now
agrees.
The `admission` vectors pin `CheckForfeitAdmission` to its own contract, and
the FSM agrees with the model on all 36 `PendingForfeitEvent` and 36
`SpendReserveEvent` combinations of state, kind, and flag.

## 3. Asset selection ignores proof path depth

Status: fixed. `SelectAssetVTXOCandidates` takes an `AssetTransferRoom`
check and skips the candidates it refuses. The daemon passes one that decodes
the VTXO's pieces and applies `ValidateOORPathCapacity`, the builder's own
check, in both the VTXO manager and the dry-run preview. The text below
describes the code before the fix.

Class: policy gap (liveness). It needs a piece whose proof path is within two
steps of tap-sdk's depth bound, so it is rare, but selection is deterministic,
so a transfer that hits it fails on every retry.

Intended property: if some set of at most `maxInputs` pieces, each with room
for two more unconfirmed steps, covers the target, the out-of-round transfer
gets built.

Production: `SelectAssetVTXOCandidates` (`vtxo/asset_selection.go:21`) sorts by
units, then outpoint (`vtxo/asset_selection.go:47`), and takes the largest
pieces first. `BuildOORTransfer` then refuses any selected piece whose path
cannot take two more steps (`ValidateOORPathCapacity`,
`tapassets/oor_transfer.go:1219`, called at `tapassets/oor_transfer.go:312`).

Counterexample: pieces of 10 units at depth 63 and of 5 and 5 units at depth
0, target 10, at most 2 inputs. Selection takes the deep 10 alone and the
transfer refuses it, while the two shallow pieces cover the target. A tie of
three 5-unit pieces where the first by outpoint is deep fails the same way.

Theorems: `selection_complete` proves `SelectionComplete` for the fixed
selection (before the fix `selection_incomplete` refuted it), and
`deepFirst_built` shows the counterexample now builds. On units alone selection is complete (`select_complete`),
and a path without co-input paths that the capacity check admits stays within
tap-sdk's depth and size bounds after two more steps (`capacity_room`);
merges are not modelled (`Assets/Vtxo.lean`).

Vectors: the 90 `select_room` vectors replay selection with the daemon's
room check composed with the builder's refusal, both through
`ValidateOORPathCapacity`; without the fix 70 of them diverge. The 350 plain
selection vectors and the 10 path capacity vectors agree with production.

## 4. Boarding does not fail closed on a zero carrier floor

Status: fixed. `boardingAmounts` now refuses a zero effective carrier floor,
as the out-of-round path does. The text below describes the code before the
fix.

Class: policy gap, reachable only with operator terms that set no dust limit,
no minimum VTXO amount, and no asset carrier floor.

Intended property: an asset VTXO is never boarded with a Bitcoin carrier below
the dust limit.

Production: `EffectiveAssetCarrierFloor` (`lib/types/boarding.go:141`) is zero
when every term it reads is zero. The out-of-round path refuses a floor of
zero or less (`waved/asset_oor.go:214`), but `boardingAmounts`
(`waved/asset_deposits.go:507`, called at `waved/asset_deposits.go:282`) uses
the floor directly, and the client takes operator terms as received.

Counterexample: zero terms, a 1,010-sat deposit, and a 1,000-sat round fee
board a 0-sat asset VTXO and 10 sat of change.

Theorems: `dustCarrier_holds` proves `DustCarrier` for the fixed split
(before the fix `dustCarrier_fails` refuted it), `zeroFloor_refused` shows the
counterexample is now refused, and `boardingIntended_eq` shows the intended
split is the production split (`Assets/Floors.lean`).

Vectors: `boarding/zero-floor` was a known divergence in
`waved/lean_asset_vectors_test.go`; the fix cleared it, and all 2,257
boarding vectors agree.

## Dismissed

- `AssetTreeContext.Validate` lets a parent's asset amount exceed the sum of
  its children's. The check is `<=` by design, and each leaf's sealed package
  binds its amount separately. The tree vectors include such parents as
  accepted.
- `requiredAssetOORLeaseSat` accepts an empty carrier list that
  `PlanAssetCarriers` rejects. Selection always supplies at least one input,
  so the case is unreachable.
