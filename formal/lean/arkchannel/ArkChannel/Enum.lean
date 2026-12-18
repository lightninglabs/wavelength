import ArkChannel.Model

/-
Bounded enumerations of the abstract domain. Two binding, backing, request,
and close atoms are enough to exercise every equality check, and three reason
atoms cover the empty reason plus two distinct reasons.
-/
namespace ArkChannel

/-- bools is the Boolean domain. -/
def bools : List Bool := [false, true]

/-- atoms is the payload atom domain including absence. -/
def atoms : List (Option Nat) := [none, some 0, some 1]

/-- reasons is the failure reason atom domain; 0 is the empty string. -/
def reasons : List Nat := [0, 1, 2]

/-- allEvents lists every event with every abstract parameter. -/
def allEvents : List Event :=
  [.oorPreparationStarted] ++
  (reasons.flatMap fun r => bools.map fun a => .expirePrePONR r a) ++
  [.bindVTXO 0, .bindVTXO 1,
   .fundingFinalized .client, .fundingFinalized .hub,
   .backingSigned 0, .backingSigned 1,
   .fundingCanceled,
   .oorFinalized true, .oorFinalized false,
   .recoveryPackageInstalled .client, .recoveryPackageInstalled .hub] ++
  (bools.flatMap fun m => reasons.map fun r => .oorAborted m r) ++
  [.channelActive true, .channelActive false,
   .materialize,
   .sourceSpent true, .sourceSpent false,
   .sourceExpiring,
   .cooperativeCloseObserved true, .cooperativeCloseObserved false,
   .backingPublished true, .backingPublished false,
   .backingObserved true, .backingObserved false,
   .channelClosed,
   .requestCooperativeClose 0, .requestCooperativeClose 1,
   .cooperativeCloseSigned 0, .cooperativeCloseSigned 1,
   .cooperativeCloseReady true, .cooperativeCloseReady false,
   .cooperativeClosePublished true, .cooperativeClosePublished false,
   .cooperativeCloseFinalized,
   .cooperativeCloseAborted] ++
  (reasons.map fun r => .fail r)

/-- allSnaps lists every abstract snapshot, valid or not. -/
def allSnaps : List Snap :=
  Phase.all.flatMap fun phase =>
  bools.flatMap fun prep =>
  atoms.flatMap fun source =>
  atoms.flatMap fun backing =>
  bools.flatMap fun clientFin =>
  bools.flatMap fun hubFin =>
  bools.flatMap fun oorFin =>
  bools.flatMap fun oorAborted =>
  bools.flatMap fun clientRec =>
  bools.flatMap fun hubRec =>
  bools.flatMap fun conflict =>
  bools.flatMap fun published =>
  atoms.flatMap fun request =>
  atoms.flatMap fun close =>
  reasons.map fun failure =>
    { phase, prep, source, backing, clientFin, hubFin, oorFin, oorAborted,
      clientRec, hubRec, conflict, published, request, close, failure }

/-- validSnaps lists every snapshot `validateSnapshot` accepts. -/
def validSnaps : List Snap :=
  allSnaps.filter isValid

/--
successors lists every snapshot one accepted event away. Rejected events leave
the durable row untouched, so they add nothing.
-/
def successors (s : Snap) : List Snap :=
  allEvents.filterMap fun e =>
    match step s e with
    | .ok (next, _) => some next
    | .error _ => none

/-- insertNew appends only snapshots that are not already known. -/
def insertNew (known : List Snap) (fresh : List Snap) : List Snap × List Snap :=
  fresh.foldl (init := (known, [])) fun (known, added) s =>
    if known.contains s then (known, added) else (known ++ [s], added ++ [s])

/-- reachableFrom explores breadth first with a fuel bound. -/
def reachableFrom : Nat → List Snap → List Snap → List Snap
  | 0, known, _ => known
  | fuel + 1, known, frontier =>
    let (known, added) := insertNew known (frontier.flatMap successors)
    if added.isEmpty then known else reachableFrom fuel known added

/-- reachable lists every snapshot reachable from `initial`. -/
def reachable : List Snap :=
  reachableFrom 64 [initial] [initial]

end ArkChannel
