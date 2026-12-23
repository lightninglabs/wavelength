import Assets.Conservation
import Assets.Json

/-
Conservation vectors. Keys are small naturals; key zero is "no asset" in the
forfeit check. The lists put the `uint64` overflow edge, empty lists, zero
amounts, repeated issuances, and unknown issuances next to ordinary cases.
-/
namespace Assets

/-- Piece.render renders a piece as `[key, amount]`. -/
def Piece.render (p : Piece) : String := jarr [jnat p.key, jnat p.amount]

/-- renderPieces renders a list of pieces. -/
def renderPieces (ps : List Piece) : String := jarr (ps.map Piece.render)

/-- IssErr.name is the class name the Go bridge maps to an error. -/
def IssErr.name : IssErr → String
  | .inOverflow => "inOverflow"
  | .unknown => "unknown"
  | .outOverflow => "outOverflow"
  | .mismatch => "mismatch"

/-- LeafErr.name is the class name the Go bridge maps to an error. -/
def LeafErr.name : LeafErr → String
  | .noOutputs => "noOutputs"
  | .tooMany => "tooMany"
  | .notInVTXO i => s!"notInVTXO:{i}"
  | .wrongAsset i => s!"wrongAsset:{i}"
  | .notOpTrue i => s!"notOpTrue:{i}"
  | .wrongRoot i => s!"wrongRoot:{i}"
  | .overflow => "overflow"
  | .total => "total"

/-- ForfErr.name is the class name the Go bridge maps to an error. -/
def ForfErr.name : ForfErr → String
  | .fields => "fields"
  | .forfeitOverflow => "forfeitOverflow"
  | .boardOverflow => "boardOverflow"
  | .outputOverflow => "outputOverflow"
  | .under => "under"

/-- renderUnit renders a unit result with the given error namer. -/
def renderUnit {E : Type} (name : E → String) : Except E Unit → String
  | .ok () => jok "null"
  | .error e => jerr (name e)

/-- pc builds a piece. -/
def pc (k a : Nat) : Piece := ⟨k, a⟩

/-- issuanceInputs are the input sets of the issuance grid. -/
def issuanceInputs : List (List Piece) :=
  [[], [pc 1 5], [pc 1 5, pc 1 3], [pc 1 5, pc 2 7], [pc 1 u64max],
   [pc 1 u64max, pc 1 1], [pc 1 0]]

/-- issuanceOutputs are the output sets of the issuance grid. -/
def issuanceOutputs : List (List Piece) :=
  [[], [pc 1 5], [pc 1 8], [pc 1 3, pc 1 5], [pc 1 5, pc 2 7],
   [pc 2 7, pc 1 5], [pc 1 5, pc 2 6], [pc 3 1], [pc 1 u64max],
   [pc 1 u64max, pc 1 1], [pc 1 0], [pc 1 5, pc 1 0]]

/-- issuanceVectors covers `validateIssuanceConservation`. -/
def issuanceVectors : List String :=
  numbered "issuance" <| issuanceInputs.flatMap fun ins =>
    issuanceOutputs.map fun outs =>
      [("inputs", renderPieces ins), ("outputs", renderPieces outs),
       ("result", renderUnit IssErr.name (validateIssuance ins outs))]

/-- LeafOut.render renders one leaf asset output. -/
def LeafOut.render (o : LeafOut) : String :=
  jobj [("in_vtxo", jbool o.inVTXO), ("ref_ok", jbool o.refOK),
    ("op_true", jbool o.opTrue), ("root_ok", jbool o.rootOK),
    ("amount", jnat o.amount)]

/-- good is a well-formed leaf asset output of `a` units. -/
def good (a : Nat) : LeafOut := ⟨true, true, true, true, a⟩

/-- leafOutputSets are the output lists of the leaf grid. -/
def leafOutputSets : List (List LeafOut) :=
  [[], [good 5], [good 5, good 3], [good 0], [good u64max],
   [good u64max, good 1], List.replicate 16 (good 1),
   List.replicate 17 (good 1),
   [{ good 5 with inVTXO := false }], [{ good 5 with refOK := false }],
   [{ good 5 with opTrue := false }], [{ good 5 with rootOK := false }],
   [good 5, { good 3 with rootOK := false, opTrue := false }],
   [{ good 5 with refOK := false, inVTXO := false }]]

/-- leafVectors covers `checkLeafOutputs`. -/
def leafVectors : List String :=
  numbered "leaf_outputs" <| leafOutputSets.flatMap fun outs =>
    [0, 5, 8, 16, u64max].map fun want =>
      [("outputs", jarr (outs.map LeafOut.render)), ("want", jnat want),
       ("result", renderUnit LeafErr.name (checkLeafOutputs outs want))]

/-- forfeitSets are the forfeit lists of the forfeit grid. -/
def forfeitSets : List (List Piece) :=
  [[], [pc 0 0], [pc 1 10], [pc 1 10, pc 0 0], [pc 1 10, pc 2 4],
   [pc 1 0], [pc 0 5], [pc 1 u64max, pc 1 1]]

/-- boardSets are the boarding lists of the forfeit grid. -/
def boardSets : List (List Piece) :=
  [[], [pc 1 5], [pc 2 5], [pc 0 5], [pc 1 0], [pc 1 u64max]]

/-- outputSets are the VTXO request lists of the forfeit grid. -/
def outputSets : List (List Piece) :=
  [[], [pc 1 10], [pc 1 9], [pc 1 15], [pc 1 10, pc 2 4], [pc 2 4],
   [pc 1 6, pc 1 4], [pc 0 0, pc 1 10], [pc 1 u64max, pc 1 1]]

/-- forfeitVectors covers `validateAssetForfeitConservation`. -/
def forfeitVectors : List String :=
  numbered "forfeit" <| forfeitSets.flatMap fun fs =>
    boardSets.flatMap fun bs => outputSets.map fun vs =>
      [("forfeits", renderPieces fs), ("boarding", renderPieces bs),
       ("outputs", renderPieces vs),
       ("result", renderUnit ForfErr.name (validateForfeit fs bs vs))]

/-- conservationVectors lists every conservation vector. -/
def conservationVectors : List String :=
  issuanceVectors ++ leafVectors ++ forfeitVectors

end Assets
