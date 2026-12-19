import Assets.Ledger

/-
Asset VTXO tree checks and the tweak binding they omit.

Transcribes `lib/tree/asset_tree_context.go` (`AssetTreeContext.Validate`),
`lib/tree/value.go` (`ValidateValueConservation`), and `lib/tree/scripts.go`
(`ValidateChildScripts`) over an abstract tree, as they stood before the tweak
binding fix. Production now derives every tweak as
TapBranch(sweepLeaf, nodeAssetRoot) from a recorded asset root, so its
script check (`ValidateScripts`) matches `validateScriptsIntended`; the Go
replay of the vectors is the evidence.

Every node output of an asset tree is P2TR(MuSig2(cosigners), tweak), where
the tweak is the taproot merkle root of the output's script tree. The
materializer builds that root as TapBranch(sweepLeaf, nodeAssetRoot)
(`tapassets/tree_materializer.go`), so the only script paths are the
operator's time-locked sweep leaf and the asset commitment, which has no
spendable script. The Go checks before the fix required only that each tweak
be 32 bytes and each child output script match the child's own tweak, so
nothing tied the tweak to that script tree. The model makes the script tree
explicit: `Tweak.paths` lists the script leaves a tweak commits to.
-/
set_option linter.deprecated false

namespace Assets

/-- ScriptLeaf is a script path an output's tweak can commit to. -/
inductive ScriptLeaf where
  /-- sweep is the operator's CSV-locked sweep leaf. -/
  | sweep
  /-- assetCommitment is the Taproot Asset commitment, never spendable. -/
  | assetCommitment
  /-- opTrue is an immediately spendable leaf. -/
  | opTrue
  /-- unknown is a leaf the client cannot see behind an opaque hash. -/
  | unknown
  deriving DecidableEq, Repr

/-- Tweak is a node's signing tweak, as the client receives it. -/
inductive Tweak where
  /-- bound is TapBranch(sweepLeaf, nodeAssetRoot), the intended tweak. -/
  | bound
  /-- spendable is TapBranch(OP_TRUE leaf, nodeAssetRoot). -/
  | spendable
  /-- opaque is a 32-byte value with no known preimage. -/
  | opaque
  /-- short is a tweak that is not 32 bytes. -/
  | short
  deriving DecidableEq, Repr

/-- Tweak.paths lists the script leaves a tweak commits to. -/
def Tweak.paths : Tweak → List ScriptLeaf
  | .bound => [.sweep, .assetCommitment]
  | .spendable => [.opTrue, .assetCommitment]
  | .opaque => [.unknown]
  | .short => []

/--
ScriptLeaf.timeLocked holds for leaves that give no one but the owner a path
before batch expiry: the sweep leaf is CSV locked and the asset commitment
has no script.
-/
def ScriptLeaf.timeLocked : ScriptLeaf → Bool
  | .sweep | .assetCommitment => true
  | .opTrue | .unknown => false

/-- RootKind is a node's leaf asset root entry in the context. -/
inductive RootKind where
  | absent
  | present
  | short
  deriving DecidableEq, Repr

/-- TNode is one tree transaction. -/
inductive TNode where
  /--
  mk carries the node's subtree asset amount, its signing tweak, its leaf
  asset root entry, the Bitcoin slack (output total less input value), and
  its children in output index order.
  -/
  | mk (amount : Nat) (tweak : Tweak) (root : RootKind) (slack : Int)
      (children : List TNode)
  deriving Repr

/-- TreeErr names each rejection site of the three tree checks. -/
inductive TreeErr where
  | noAmount
  | tweakLength
  | leafRoot
  | branchRoot
  | amountOverflow
  | childExceeds
  | valueExceeds
  | valueShort
  /-- unbound: the intended check, a tweak with a non-time-locked path. -/
  | unbound
  deriving DecidableEq, Repr

mutual
/-- validateNode is `AssetTreeContext.validateNode`. -/
def validateNode : TNode → Except TreeErr Nat
  | .mk amount tweak root _ children =>
    if amount = 0 then .error .noAmount
    else if tweak = .short then .error .tweakLength
    else match children with
      | [] => if root = .present then .ok amount else .error .leafRoot
      | c :: cs =>
        if root ≠ .absent then .error .branchRoot
        else match validateChildren (c :: cs) 0 with
          | .error e => .error e
          | .ok total =>
            if total > amount then .error .childExceeds else .ok amount

/-- validateChildren is the child loop of `validateNode`. -/
def validateChildren : List TNode → Nat → Except TreeErr Nat
  | [], acc => .ok acc
  | c :: cs, acc =>
    match validateNode c with
    | .error e => .error e
    | .ok a =>
      if a > u64max - acc then .error .amountOverflow
      else validateChildren cs (acc + a)
end

mutual
/-- validateValue is `validateNodeValueConservation` in preorder. -/
def validateValue : TNode → Except TreeErr Unit
  | .mk _ _ _ slack children =>
    if slack > 0 then .error .valueExceeds
    else if slack < 0 then .error .valueShort
    else validateValues children

/-- validateValues checks each child in output index order. -/
def validateValues : List TNode → Except TreeErr Unit
  | [] => .ok ()
  | c :: cs =>
    match validateValue c with
    | .error e => .error e
    | .ok () => validateValues cs
end

/--
validateScripts is `ValidateChildScripts` with the asset context set: the
context check, then each child's output script against its own tweak. The
Go bridge always builds each parent output from the child's tweak, so the
script comparison passes and only the context check can reject.
-/
def validateScripts (t : TNode) : Except TreeErr Unit :=
  match validateNode t with
  | .error e => .error e
  | .ok _ => .ok ()

mutual
/-- allTimeLocked holds when every node's tweak paths are all time locked. -/
def allTimeLocked : TNode → Bool
  | .mk _ tweak _ _ children =>
    tweak.paths.all ScriptLeaf.timeLocked && allTimeLockedList children

/-- allTimeLockedList is `allTimeLocked` over a child list. -/
def allTimeLockedList : List TNode → Bool
  | [] => true
  | c :: cs => allTimeLocked c && allTimeLockedList cs
end

/--
validateScriptsIntended is the intended check: production's, then every
node's tweak must commit only to time-locked paths.
-/
def validateScriptsIntended (t : TNode) : Except TreeErr Unit :=
  match validateScripts t with
  | .error e => .error e
  | .ok () => if allTimeLocked t then .ok () else .error .unbound

/--
intended_timeLocked: a tree the intended check accepts gives no party but the
owner a script path before expiry at any node.
-/
theorem intended_timeLocked {t : TNode}
    (h : validateScriptsIntended t = .ok ()) : allTimeLocked t = true := by
  unfold validateScriptsIntended at h
  split at h
  · simp at h
  · split at h
    · assumption
    · simp at h

/-- bound_timeLocked: the materializer's tweak is time locked. -/
theorem bound_timeLocked : Tweak.bound.paths.all ScriptLeaf.timeLocked := by
  decide

/--
spendableTree is a two-leaf tree whose root output commits to an OP_TRUE
leaf beside its asset root. Every amount, root entry, and value balances.
-/
def spendableTree : TNode :=
  .mk 10 .spendable .absent 0
    [.mk 5 .bound .present 0 [], .mk 5 .bound .present 0 []]

/--
production_accepts_spendable: the production checks accept `spendableTree`
although its root output is spendable by anyone through the OP_TRUE leaf.
-/
theorem production_accepts_spendable :
    validateScripts spendableTree = .ok () ∧
      validateValue spendableTree = .ok () ∧
      allTimeLocked spendableTree = false :=
  ⟨by rfl, by rfl, by rfl⟩

/-- tweak_unbound: the production check does not imply time-locked paths. -/
theorem tweak_unbound : ¬ ∀ t, validateScripts t = .ok () →
    allTimeLocked t = true := by
  intro h
  have := h spendableTree production_accepts_spendable.1
  rw [production_accepts_spendable.2.2] at this
  contradiction

end Assets
