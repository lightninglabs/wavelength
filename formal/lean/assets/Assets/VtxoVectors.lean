import Assets.Vtxo
import Assets.Json

/-
VTXO vectors: leave admission against the intended rule, the FSM's answers
to the two reservation events, asset selection with and without the
daemon's path check, and the out-of-round path capacity check.
-/
namespace Assets

/-- Status.name is the durable status name `VTXOStatus.String` prints. -/
def Status.name : Status → String
  | .live => "live"
  | .pendingForfeit => "pending_forfeit"
  | .forfeiting => "forfeiting"
  | .forfeited => "forfeited"
  | .spent => "spent"
  | .unilateralExit => "unilateral_exit"
  | .failed => "failed"
  | .spending => "spending"
  | .expired => "expired"

/-- AdmitErr.name is the class name the Go bridge maps to an error. -/
def AdmitErr.name : AdmitErr → String
  | .inFlight => "inFlight"
  | .locked => "locked"
  | .exitInFlight => "exitInFlight"
  | .terminal => "terminal"
  | .assetTransition => "assetTransition"

/-- Outcome.name renders an FSM answer. -/
def Outcome.name : Outcome → String
  | .moved s => s!"moved:{s.name}"
  | .stayed => "stayed"
  | .assetGuard => "assetGuard"
  | .inFlight => "inFlight"
  | .refused => "refused"

/-- kindName names a VTXO's kind in vector IDs. -/
def kindName (isAsset : Bool) : String := if isAsset then "asset" else "btc"

/-- renderAdmit renders an admission result. -/
def renderAdmit : Except AdmitErr Unit → String
  | .ok () => jok "null"
  | .error e => jerr e.name

/--
admissionVectors pin `CheckForfeitAdmission` to its own status-only contract,
which asset-preserving forfeits rely on.
-/
def admissionVectors : List String :=
  allStatuses.flatMap fun s => [false, true].map fun a =>
    named "admission" s!"{s.name}-{kindName a}"
      [("status", jstr s.name), ("asset", jbool a),
       ("result", renderAdmit (checkForfeitAdmission s a))]

/--
leaveVectors cover the daemon's leave callers with the intended rule as the
expectation: an explicit leave admits what the FSM then reserves, and a
sweep of every VTXO includes a listed VTXO exactly when it does.
-/
def leaveVectors : List String :=
  allStatuses.flatMap fun s => [false, true].map fun a =>
    let intended := leaveAdmissionIntended s a
    named "leave" s!"{s.name}-{kindName a}"
      [("status", jstr s.name), ("asset", jbool a),
       ("result", renderAdmit intended),
       ("swept", jbool (sweepListed s && intended matches .ok ()))]

/-- fsmVectors covers the FSM's answers to the two reservation events. -/
def fsmVectors : List String :=
  (allStatuses.flatMap fun s => [false, true].flatMap fun a =>
    [false, true].map fun allow =>
      named "fsm_pending_forfeit" s!"{s.name}-{kindName a}-{allow}"
        [("status", jstr s.name), ("asset", jbool a), ("allow", jbool allow),
         ("outcome", jstr (onPendingForfeit s a allow).name)]) ++
  (allStatuses.flatMap fun s => [false, true].flatMap fun a =>
    [false, true].map fun allow =>
      named "fsm_spend_reserve" s!"{s.name}-{kindName a}-{allow}"
        [("status", jstr s.name), ("asset", jbool a), ("allow", jbool allow),
         ("outcome", jstr (onSpendReserve s a allow).name)])

/-- Cand.render renders one candidate. -/
def Cand.render (c : Cand) : String :=
  jobj [("idx", jnat c.idx), ("amount", jnat c.amount),
    ("root", jbool c.root), ("ref_match", jbool c.refMatch),
    ("pkg", jbool c.pkg), ("depth", jnat c.depth)]

/-- cand builds a spendable shallow candidate. -/
def cand (i a : Nat) : Cand := ⟨i, a, true, true, true, 0⟩

/-- SelErr.name is the class name the Go bridge maps to an error. -/
def SelErr.name : SelErr → String
  | .noTarget => "noTarget"
  | .noMax => "noMax"
  | .overflow => "overflow"
  | .capped => "capped"
  | .short => "short"
  | .pathCapacity => "pathCapacity"

/-- renderSelect renders a selection result. -/
def renderSelect : Except SelErr (List Nat × Nat) → String
  | .ok (sel, t) =>
    jok (jobj [("selected", jarr (sel.map jnat)), ("total", jnat t)])
  | .error e => jerr e.name

/-- candidateSets are the candidate lists of the selection grid. -/
def candidateSets : List (List Cand) :=
  [[], [cand 0 10, cand 1 5, cand 2 5], [cand 0 5, cand 1 5, cand 2 5],
   [cand 0 3, cand 1 9, cand 2 9, cand 3 1],
   [{ cand 0 100 with root := false }, cand 1 7,
    { cand 2 3 with refMatch := false }, cand 3 0,
    { cand 4 4 with pkg := false }, cand 5 6],
   [cand 0 u64max, cand 1 1], [cand 0 (u64max - 1), cand 1 (u64max - 1)]]

/-- selectVectors covers `SelectAssetVTXOCandidates`. -/
def selectVectors : List String :=
  numbered "select" <| candidateSets.flatMap fun cs =>
    [0, 1, 5, 10, 11, 13, 15, 16, 20, u64max].flatMap fun target =>
      [0, 1, 2, 3, 4].map fun maxIn =>
        [("candidates", jarr (cs.map Cand.render)), ("target", jnat target),
         ("max_inputs", jnat maxIn),
         ("result", renderSelect (select cs target maxIn))]

/-- deep builds a spendable candidate at the given proof path depth. -/
def deep (i a d : Nat) : Cand := ⟨i, a, true, true, true, d⟩

/--
roomSets are candidate lists with pieces at and past the path depth bound:
a deep largest piece, a deep piece first in a tie, the boundary depths 62
and 63, no piece with room, and deep pieces beside unspendable ones.
-/
def roomSets : List (List Cand) :=
  [deepFirst, [deep 0 5 63, cand 1 5, cand 2 5],
   [deep 0 10 62, deep 1 10 63, cand 2 4],
   [deep 0 10 63, deep 1 5 64],
   [deep 0 8 63, { cand 1 7 with refMatch := false }, cand 2 3,
    deep 3 6 30]]

/--
selectRoomVectors cover selection with the daemon's path check, composed with
the transfer builder's refusal of a piece without room.
-/
def selectRoomVectors : List String :=
  numbered "select_room" <| roomSets.flatMap fun cs =>
    [1, 5, 10, 11, 15, 20].flatMap fun target =>
      [1, 2, 3].map fun maxIn =>
        [("candidates", jarr (cs.map Cand.render)), ("target", jnat target),
         ("max_inputs", jnat maxIn),
         ("result", renderSelect (selectThenBuild cs target maxIn))]

/-- PathErr.name is the class name the Go bridge maps to an error. -/
def PathErr.name : PathErr → String
  | .depth => "depth"
  | .size => "size"

/-- pathVectors covers `ValidateOORPathCapacity`. -/
def pathVectors : List String :=
  let sizeEdge := maxPathSize - 2 * (4 + maxStepSize) - levelOverhead
  numbered "path_capacity" <|
    [(0, 0), (0, 1), (100, 61), (100, 62), (100, 63), (100, 64),
     (sizeEdge, 0), (sizeEdge + 1, 0), (sizeEdge - 104, 1),
     (sizeEdge - 103, 1)].map fun (base, n) =>
      let steps := List.replicate n 100
      [("base", jnat base), ("steps", jarr (steps.map jnat)),
       ("result", match oorPathCapacity base steps with
         | .ok () => jok "null"
         | .error e => jerr e.name)]

/-- vtxoVectors lists every VTXO and path vector. -/
def vtxoVectors : List String :=
  admissionVectors ++ leaveVectors ++ fsmVectors ++ selectVectors ++
    selectRoomVectors ++ pathVectors

end Assets
