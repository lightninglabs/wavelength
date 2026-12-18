import ArkChannel.Model
import ArkChannel.Enum
import ArkChannel.Codec

/-
Vector selection. Step vectors cover every event, with every abstract
parameter, from every snapshot reachable from `initial` through canonical
payloads. The oracle executable covers the rest of the valid domain.
-/
namespace ArkChannel

/--
canonical keeps one binding, backing, request, and non-empty reason, so the
explored graph stays small while every event is still replayed against it.
-/
def canonical : Event → Bool
  | .bindVTXO 1 | .backingSigned 1 | .requestCooperativeClose 1 => false
  | .expirePrePONR 2 _ | .oorAborted _ 2 | .fail 2 => false
  | _ => true

/-- canonicalSuccessors lists the snapshots one canonical event away. -/
def canonicalSuccessors (s : Snap) : List Snap :=
  (allEvents.filter canonical).filterMap fun e =>
    match step s e with
    | .ok (next, _) => some next
    | .error _ => none

/-- exploreCanonical runs a fuel-bounded breadth-first search. -/
def exploreCanonical : Nat → List Snap → List Snap → List Snap
  | 0, known, _ => known
  | fuel + 1, known, frontier =>
    let fresh := (frontier.flatMap canonicalSuccessors).eraseDups.filter
      (fun s => !known.contains s)
    if fresh.isEmpty then known
    else exploreCanonical fuel (known ++ fresh) fresh

/-- canonicalReachable lists the canonical reachable snapshots in BFS order. -/
def canonicalReachable : List Snap :=
  exploreCanonical 64 [initial] [initial]

/-- validationErrors lists every error class `validate` can return. -/
def validationErrors : List Err :=
  [.vBackingNoSource, .vFactsNoSource, .vFinNoBacking, .vPhaseNeedsBacking,
   .vOORFinNoBacking, .vFinAndAborted, .vRecoveryNoBacking,
   .vConflictNotReady, .vPublishedPhase, .vCloseNoRequest,
   .vCoopClosingNoRequest, .vCoopNoClose, .vPhaseCloseFacts,
   .vAbandonedNoReason, .vReasonNotFailed, .vRequestedBound,
   .vRequestedFacts, .vNegotiatingUnbound, .vNegotiatingOOR,
   .vBackingReadyOOR, .vBackingReadyRecovered, .vUnilateralNotReady,
   .vAdvancedNotReady, .vCancellingNoPrep, .vFailedCrossed,
   .vFailedNotAborted, .vOnChainUnpublished]

/-- errorOf returns the validation error class, if any. -/
def errorOf (s : Snap) : Option Err :=
  match validate s with
  | .ok () => none
  | .error e => some e

/--
invalidSamples picks the first few snapshots, in enumeration order, that
fail with each validation error class.
-/
def invalidSamples (perClass : Nat) : List Snap :=
  let tagged := allSnaps.filterMap fun s => (errorOf s).map (s, ·)
  validationErrors.flatMap fun err =>
    ((tagged.filter (·.2 == err)).take perClass).map (·.1)

/-- authSnaps are the snapshots whose close authorization `authorize` reads. -/
def authSnaps : List Snap :=
  [initial] ++ [0, 1].map fun close =>
    { initial with
      phase := .coopCloseSigned, prep := true, source := some 0,
      backing := some 0, clientFin := true, hubFin := true, oorFin := true,
      clientRec := true, hubRec := true, request := some 0,
      close := some close }

/-- authVector renders one authorization decision. -/
def authVector (p : Party) (o : Origin) (s : Snap) (e : Event) : String :=
  "{\"kind\":\"auth\",\"local\":" ++ jstr p.name ++ ",\"origin\":" ++
    jstr (if o == .local then "local" else "peer") ++ ",\"snap\":" ++
    jstr s.encode ++ ",\"event\":" ++ jstr e.encode ++ ",\"allow\":" ++
    jbool (authorize p o s e) ++ "}"

/-- pendingVector renders one `PendingAction` result. -/
def pendingVector (s : Snap) : String :=
  "{\"kind\":\"pending\",\"snap\":" ++ jstr s.encode ++ ",\"result\":" ++
    pendingJson s ++ "}"

/-- phaseVector renders one persisted phase decoding. -/
def phaseVector (n : Nat) : String :=
  let name := match Phase.ofNat? n with
    | none => "null"
    | some p => jstr p.name
  "{\"kind\":\"phase\",\"code\":" ++ toString n ++ ",\"name\":" ++ name ++ "}"

/-- vectors lists every emitted conformance vector. -/
def vectors : List String :=
  ((List.range 16 ++ [255]).map phaseVector) ++
  (canonicalReachable.flatMap fun s => allEvents.map (stepVector s)) ++
  (validSnaps.map pendingVector) ++
  ((invalidSamples 3).map pendingVector) ++
  ([Party.client, .hub].flatMap fun p =>
    [Origin.local, .peer].flatMap fun o =>
      authSnaps.flatMap fun s => allEvents.map (authVector p o s))

end ArkChannel
