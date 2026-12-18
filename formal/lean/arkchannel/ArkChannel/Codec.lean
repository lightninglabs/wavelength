import ArkChannel.Model
import ArkChannel.Enum

/-
Text encodings shared by the vector emitter, the oracle executable, and the Go
bridge. A snapshot is `phase/flags/source/backing/request/close/failure`,
where `flags` lists prep, client finalized, hub finalized, OOR finalized, OOR
aborted, client recovery, hub recovery, conflict, and backing published as
`0`/`1`, and an absent atom is `-`. An event is its snake case name followed by
colon separated arguments.
-/
namespace ArkChannel

/-- bit renders one flag. -/
def bit (b : Bool) : String :=
  if b then "1" else "0"

/-- atom renders an optional payload atom. -/
def atom : Option Nat → String
  | none => "-"
  | some n => toString n

/-- Snap.encode renders the canonical snapshot text. -/
def Snap.encode (s : Snap) : String :=
  let flags := String.join ([s.prep, s.clientFin, s.hubFin, s.oorFin,
    s.oorAborted, s.clientRec, s.hubRec, s.conflict, s.published].map bit)
  s!"{s.phase.name}/{flags}/{atom s.source}/{atom s.backing}/" ++
    s!"{atom s.request}/{atom s.close}/{s.failure}"

/-- Party.name is the durable party name. -/
def Party.name : Party → String
  | .client => "client"
  | .hub => "hub"

/-- Event.encode renders the canonical event text. -/
def Event.encode : Event → String
  | .oorPreparationStarted => "oor_preparation_started"
  | .expirePrePONR r a => s!"expire_pre_ponr:{r}:{bit a}"
  | .bindVTXO b => s!"bind_vtxo:{b}"
  | .fundingFinalized p => s!"funding_finalized:{p.name}"
  | .backingSigned b => s!"backing_signed:{b}"
  | .fundingCanceled => "funding_canceled"
  | .oorFinalized m => s!"oor_finalized:{bit m}"
  | .recoveryPackageInstalled p => s!"recovery_package_installed:{p.name}"
  | .oorAborted m r => s!"oor_aborted:{bit m}:{r}"
  | .channelActive m => s!"channel_active:{bit m}"
  | .materialize => "materialize"
  | .sourceSpent c => s!"source_spent:{bit c}"
  | .sourceExpiring => "source_expiring"
  | .cooperativeCloseObserved m => s!"cooperative_close_observed:{bit m}"
  | .backingPublished m => s!"backing_published:{bit m}"
  | .backingObserved m => s!"backing_observed:{bit m}"
  | .channelClosed => "channel_closed"
  | .requestCooperativeClose r => s!"request_cooperative_close:{r}"
  | .cooperativeCloseSigned c => s!"cooperative_close_signed:{c}"
  | .cooperativeCloseReady m => s!"cooperative_close_ready:{bit m}"
  | .cooperativeClosePublished m => s!"cooperative_close_published:{bit m}"
  | .cooperativeCloseFinalized => "cooperative_close_finalized"
  | .cooperativeCloseAborted => "cooperative_close_aborted"
  | .fail r => s!"fail:{r}"

/-- Action.name is the snake case action kind. -/
def Action.name : Action → String
  | .negotiateFunding => "negotiate_funding"
  | .commitOOR => "commit_oor"
  | .prepareRecovery => "prepare_recovery"
  | .abortOOR => "abort_oor"
  | .activateChannel => "activate_channel"
  | .cancelFunding => "cancel_funding"
  | .publishChannel => "publish_channel"
  | .forceCloseChannel => "force_close_channel"
  | .negotiateCooperativeClose => "negotiate_cooperative_close"
  | .publishCooperativeClose => "publish_cooperative_close"
  | .finalizeCooperativeClose => "finalize_cooperative_close"

/-- Err.name is the constructor name the Go bridge maps to a message. -/
def Err.name (e : Err) : String :=
  match (reprStr e).splitOn "." with
  | [] => reprStr e
  | parts => parts.getLast!

/-- decodeEvent parses the canonical event text against `allEvents`. -/
def decodeEvent (text : String) : Option Event :=
  allEvents.find? (·.encode == text)

/-- phaseOfName parses a durable phase name. -/
def phaseOfName (name : String) : Option Phase :=
  Phase.all.find? (·.name == name)

/-- decodeAtom parses an optional atom. -/
def decodeAtom (text : String) : Option (Option Nat) :=
  if text == "-" then some none else text.toNat?.map some

/-- decodeSnap parses the canonical snapshot text. -/
def decodeSnap (text : String) : Option Snap := do
  let parts := text.splitOn "/"
  if parts.length != 7 then none
  let phase ← phaseOfName parts[0]!
  let flags := parts[1]!.toList.map (· == '1')
  if flags.length != 9 then none
  let source ← decodeAtom parts[2]!
  let backing ← decodeAtom parts[3]!
  let request ← decodeAtom parts[4]!
  let close ← decodeAtom parts[5]!
  let failure ← parts[6]!.toNat?
  pure {
    phase, prep := flags[0]!, source, backing, clientFin := flags[1]!,
    hubFin := flags[2]!, oorFin := flags[3]!, oorAborted := flags[4]!,
    clientRec := flags[5]!, hubRec := flags[6]!, conflict := flags[7]!,
    published := flags[8]!, request, close, failure }

/-- jstr renders a JSON string; encodings never need escaping. -/
def jstr (s : String) : String :=
  "\"" ++ s ++ "\""

/-- jbool renders a JSON Boolean. -/
def jbool (b : Bool) : String :=
  if b then "true" else "false"

/-- applyJson renders the result of `applyEvent`. -/
def applyJson (s : Snap) (e : Event) : String :=
  match applyEvent s e with
  | .error err => "{\"err\":" ++ jstr err.name ++ "}"
  | .ok (c, n) =>
    "{\"changed\":" ++ jbool c ++ ",\"next\":" ++ jstr n.encode ++ "}"

/-- actionJson renders an optional action. -/
def actionJson : Option Action → String
  | none => "null"
  | some a => jstr a.name

/-- stepJson renders the result of `ProcessEvent`. -/
def stepJson (s : Snap) (e : Event) : String :=
  match step s e with
  | .error err => "{\"err\":" ++ jstr err.name ++ "}"
  | .ok (n, a) =>
    "{\"next\":" ++ jstr n.encode ++ ",\"action\":" ++ actionJson a ++ "}"

/-- stepVector renders one full transition vector. -/
def stepVector (s : Snap) (e : Event) : String :=
  "{\"kind\":\"step\",\"pre\":" ++ jstr s.encode ++ ",\"event\":" ++
    jstr e.encode ++ ",\"apply\":" ++ applyJson s e ++ ",\"step\":" ++
    stepJson s e ++ ",\"persist\":" ++ jbool (coordinatorPersists s e) ++ "}"

/-- pendingJson renders the result of `PendingAction`. -/
def pendingJson (s : Snap) : String :=
  match pendingAction s with
  | .error err => "{\"err\":" ++ jstr err.name ++ "}"
  | .ok a => "{\"action\":" ++ actionJson a ++ "}"

end ArkChannel
