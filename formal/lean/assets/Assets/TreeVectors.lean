import Assets.Tree
import Assets.Json

/-
Asset tree vectors. Three shapes (a lone leaf, a root with two leaves, and a
depth-two tree with four leaves) each get every single-node mutation of the
amount, tweak length, root entry, and Bitcoin slack. Named vectors place a
spendable or opaque tweak at the root, a branch, and a leaf of the deep
shape; the checks before the tweak binding fix accepted those, and the
intended check, which production now matches, refuses them.
-/
namespace Assets

/-- Mods overrides one node of a shape. -/
structure Mods where
  amount : Option Nat := none
  tweak : Tweak := .bound
  root : Option RootKind := none
  slack : Int := 0

/-- leafNode builds a leaf of `a` units with its overrides. -/
def leafNode (m : Mods) (a : Nat) : TNode :=
  .mk (m.amount.getD a) m.tweak (m.root.getD .present) m.slack []

/-- branchNode builds a branch over its children with its overrides. -/
def branchNode (m : Mods) (sum : Nat) (cs : List TNode) : TNode :=
  .mk (m.amount.getD sum) m.tweak (m.root.getD .absent) m.slack cs

/-- leafAmount is the leaf amount the shapes use. -/
def leafAmount : Nat := 5

/-- shape1 is a lone leaf. -/
def shape1 (f : Nat → Mods) : TNode := leafNode (f 0) leafAmount

/-- shape2 is a root over two leaves, preorder indices 0, 1, 2. -/
def shape2 (f : Nat → Mods) : TNode :=
  branchNode (f 0) (2 * leafAmount)
    [leafNode (f 1) leafAmount, leafNode (f 2) leafAmount]

/-- shape3 is a root over two branches of two leaves, preorder 0 to 6. -/
def shape3 (f : Nat → Mods) : TNode :=
  branchNode (f 0) (4 * leafAmount)
    [branchNode (f 1) (2 * leafAmount)
       [leafNode (f 2) leafAmount, leafNode (f 3) leafAmount],
     branchNode (f 4) (2 * leafAmount)
       [leafNode (f 5) leafAmount, leafNode (f 6) leafAmount]]

/-- modAt applies `m` at preorder index `i` and nothing elsewhere. -/
def modAt (i : Nat) (m : Mods) : Nat → Mods := fun j => if j = i then m else {}

/-- Tweak.name is the vector encoding of a tweak. -/
def Tweak.name : Tweak → String
  | .bound => "bound"
  | .spendable => "spendable"
  | .opaque => "opaque"
  | .short => "short"

/-- RootKind.name is the vector encoding of a root entry. -/
def RootKind.name : RootKind → String
  | .absent => "absent"
  | .present => "present"
  | .short => "short"

/-- TNode.render renders a tree in preorder. -/
partial def TNode.render : TNode → String
  | .mk amount tweak root slack children =>
    jobj [("amount", jnat amount), ("tweak", jstr tweak.name),
      ("root", jstr root.name), ("slack", jint slack),
      ("children", jarr (children.map TNode.render))]

/-- TreeErr.name is the class name the Go bridge maps to an error. -/
def TreeErr.name : TreeErr → String
  | .noAmount => "noAmount"
  | .tweakLength => "tweakLength"
  | .leafRoot => "leafRoot"
  | .branchRoot => "branchRoot"
  | .amountOverflow => "amountOverflow"
  | .childExceeds => "childExceeds"
  | .valueExceeds => "valueExceeds"
  | .valueShort => "valueShort"
  | .unbound => "unbound"

/-- renderTreeResult renders a tree check result. -/
def renderTreeResult : Except TreeErr Unit → String
  | .ok () => jok "null"
  | .error e => jerr e.name

/-- treeBody renders one tree vector's fields. -/
def treeBody (t : TNode) : List (String × String) :=
  [("tree", t.render), ("value", renderTreeResult (validateValue t)),
   ("scripts", renderTreeResult (validateScriptsIntended t))]

/-- mutations are the single-node overrides applied at every index. -/
def mutations : List Mods :=
  [{}, { amount := some 0 }, { tweak := .short }, { root := some .absent },
   { root := some .present }, { root := some .short }, { slack := 1 },
   { slack := -1 }]

/-- branchMutations move a branch amount above and below its children. -/
def branchMutations (sum : Nat) : List Mods :=
  [{ amount := some (sum + 1) }, { amount := some (sum - 1) }]

/-- shapeVectors lists every single-node mutation of the three shapes. -/
def shapeVectors : List TNode :=
  (mutations.map fun m => shape1 (modAt 0 m)) ++
  ([0, 1, 2].flatMap fun i => mutations.map fun m => shape2 (modAt i m)) ++
  ((branchMutations 10).map fun m => shape2 (modAt 0 m)) ++
  ([0, 1, 2, 3, 4, 5, 6].flatMap fun i =>
    mutations.map fun m => shape3 (modAt i m)) ++
  ((branchMutations 20).map fun m => shape3 (modAt 0 m)) ++
  ((branchMutations 10).map fun m => shape3 (modAt 1 m))

/-- overflowTree puts `u64max` and one unit under a `u64max` root. -/
def overflowTree : TNode :=
  shape2 fun i => match i with
    | 0 => { amount := some u64max }
    | 1 => { amount := some u64max }
    | _ => {}

/-- treeVectors covers the three tree checks and the tweak binding. -/
def treeVectors : List String :=
  numbered "asset_tree" (shapeVectors.map treeBody) ++
  [named "asset_tree" "amount-overflow" (treeBody overflowTree),
   named "asset_tree" "spendable-root"
     (treeBody (shape3 (modAt 0 { tweak := .spendable }))),
   named "asset_tree" "spendable-branch"
     (treeBody (shape3 (modAt 1 { tweak := .spendable }))),
   named "asset_tree" "spendable-leaf"
     (treeBody (shape3 (modAt 3 { tweak := .spendable }))),
   named "asset_tree" "opaque-branch"
     (treeBody (shape3 (modAt 4 { tweak := .opaque })))]

end Assets
