import ArkChannel.Model
import ArkChannel.Enum
import ArkChannel.Theorems
import ArkChannel.Codec

set_option linter.unusedSimpArgs false

/-
Progress model. The environment is every event some subsystem can deliver,
constrained only by the fate of the two OOR sessions the channel depends on.
Every other event (operator commands, chain observations, timers, failures,
and mismatched payloads) is assumed deliverable at any time. Within a fixed
pair of session fates this over-approximates the environment, so a snapshot
that cannot move under it cannot move in production while those fates hold.
A fate is not always permanent: when the funding OOR pays change back to the
client and the operator did finalize, an incoming self-transfer hint replaces
the failed outgoing session and the bridge then reports it as finalized.
FINDINGS.md scopes the dead end accordingly.
-/
namespace ArkChannel

/--
OORFate is the terminal state the funding OOR session reaches once the
channel commits it. `oorbridge.terminalResult` turns `finalized` into the
OORFinalized event and `abortedPrePONR` into OORAborted. A failure after the
OOR point of no return becomes `ErrOORPostPONRFailure`, which is returned as
an error and produces no channel event.
-/
inductive OORFate where
  | finalized
  | abortedPrePONR
  | failedPostPONR
  deriving DecidableEq, Repr, Inhabited

/--
CloseFate is the terminal state of the cooperative close OOR session that
`SettleCooperativeClose` commits. Only `finalized` produces the
CooperativeClosePublished event; a failed session returns an error.
-/
inductive CloseFate where
  | finalized
  | failed
  deriving DecidableEq, Repr, Inhabited

/-- World fixes the fate of both OOR sessions. -/
structure World where
  oor : OORFate
  close : CloseFate
  deriving DecidableEq, Repr, Inhabited

/-- worlds lists every combination of session fates. -/
def worlds : List World :=
  [OORFate.finalized, .abortedPrePONR, .failedPostPONR].flatMap fun oor =>
    [CloseFate.finalized, .failed].map fun close => { oor, close }

/--
consistent requires the world to agree with facts already recorded: a
finalized or aborted transfer fixes the funding fate, and a channel that
recorded the finalized close fixes the close fate.
-/
def consistent (w : World) (s : Snap) : Bool :=
  (!s.oorFin || w.oor == .finalized) &&
    (!s.oorAborted || w.oor == .abortedPrePONR) &&
    (s.phase != .coopClosePublished || w.close == .finalized)

/--
commitPending reports phases where the commit action has not been issued, so
an abort still precedes the OOR point of no return.
-/
def commitPending (s : Snap) : Bool :=
  s.phase == .requested || s.phase == .negotiating || s.phase == .cancelling

/--
deliverable says whether some subsystem can deliver an event to a snapshot.
OORFinalized and the recovery packages need a finalized funding session (the
package is exported from the completed session). OORAborted needs an aborted
session or a commit that was never issued. The close events need a finalized
close session.
-/
def deliverable (w : World) (s : Snap) : Event → Bool
  | .oorFinalized _ => w.oor == .finalized
  | .recoveryPackageInstalled _ => w.oor == .finalized
  | .oorAborted _ _ => w.oor == .abortedPrePONR || commitPending s
  | .cooperativeClosePublished _ | .cooperativeCloseObserved _ =>
    w.close == .finalized
  | _ => true

/--
external marks events that only time or a third party produces: batch expiry,
a spend of a source ancestor, and an observed backing transaction.
-/
def external : Event → Bool
  | .sourceExpiring | .sourceSpent _ | .backingObserved _ => true
  | _ => false

/-- runEvent applies one event if deliverable; a rejected event is a no-op. -/
def runEvent (w : World) (s : Snap) (e : Event) : Snap :=
  if deliverable w s e then
    match step s e with
    | .ok (next, _) => next
    | .error _ => s
  else s

/-- run applies a sequence of events in order. -/
def run (w : World) (s : Snap) (es : List Event) : Snap :=
  es.foldl (runEvent w) s

/--
movesWithin searches breadth first for an event sequence of at most `fuel`
steps, drawn from `events`, that leaves the phase of `origin`.
-/
def movesWithin (events : List Event) (w : World) (origin : Phase) :
    Nat → List Snap → List Snap → Bool
  | 0, _, _ => false
  | fuel + 1, seen, frontier =>
    let next := frontier.flatMap fun s =>
      (events.filter (deliverable w s)).filterMap fun e =>
        match step s e with
        | .ok (n, _) => some n
        | .error _ => none
    if next.any (·.phase != origin) then true
    else
      let fresh := next.eraseDups.filter (fun n => !seen.contains n)
      if fresh.isEmpty then false
      else movesWithin events w origin fuel (seen ++ fresh) fresh

/-- progressFuel bounds the same-phase search; it exceeds every phase's span. -/
def progressFuel : Nat := 12

/-- moves reports whether any deliverable sequence changes the phase. -/
def moves (w : World) (s : Snap) : Bool :=
  movesWithin allEvents w s.phase progressFuel [s] [s]

/--
movesPromptly reports whether a sequence without external events changes the
phase, so progress does not wait on batch expiry or a third-party spend.
-/
def movesPromptly (w : World) (s : Snap) : Bool :=
  movesWithin (allEvents.filter (!external ·)) w s.phase progressFuel [s] [s]

/--
Progress is the liveness property under test: every valid non-terminal
snapshot, in every world consistent with it, has a finite deliverable event
sequence that changes its phase. `moves` is the bounded search the sweep uses;
a `true` answer is a witness sequence, so the sweep never hides a dead end
that `moves` reports as movable.
-/
def Progress : Prop :=
  ∀ s w, isValid s = true → consistent w s = true →
    s.phase.isTerminal = false → ∃ es, (run w s es).phase ≠ s.phase

/-- deadEnds lists every valid non-terminal snapshot and world that cannot move. -/
def deadEnds : List (Snap × World) :=
  validSnaps.flatMap fun s =>
    (worlds.filter fun w =>
      consistent w s && !s.phase.isTerminal && !moves w s).map (s, ·)

/--
slowStates lists every valid non-terminal snapshot and world that can move
only through an external event.
-/
def slowStates : List (Snap × World) :=
  validSnaps.flatMap fun s =>
    (worlds.filter fun w =>
      consistent w s && !s.phase.isTerminal && moves w s &&
        !movesPromptly w s).map (s, ·)

/-- postPONRWorld is the world where the funding commit fails after PONR. -/
def postPONRWorld : World :=
  { oor := .failedPostPONR, close := .finalized }

/--
fundingTrace is the open flow up to the commit gate: bind the prepared
output, record the signed backing, and collect both lnd finalizations.
-/
def fundingTrace : List Event :=
  [.oorPreparationStarted, .bindVTXO 0, .backingSigned 0,
   .fundingFinalized .client, .fundingFinalized .hub]

/--
stuckBackingReady is the concrete counterexample: the snapshot the open flow
reaches when the commit action is pending.
-/
def stuckBackingReady : Snap :=
  { initial with
    phase := .backingReady, prep := true, source := some 0,
    backing := some 0, clientFin := true, hubFin := true }

/-- stuckBackingReady_reachable: the open flow reaches the counterexample. -/
theorem stuckBackingReady_reachable :
    run postPONRWorld initial fundingTrace = stuckBackingReady := by
  decide

/-- stuckBackingReady_valid: `validateSnapshot` accepts the counterexample. -/
theorem stuckBackingReady_valid : isValid stuckBackingReady = true := by
  decide

/-- stuckBackingReady_pending: its replayed action is CommitOOR. -/
theorem stuckBackingReady_pending :
    pendingAction stuckBackingReady = .ok (some .commitOOR) := by
  rfl

/--
StuckClass is the set of valid BackingReady snapshots whose funding OOR has
not finalized. Every such snapshot replays CommitOOR.
-/
def StuckClass (s : Snap) : Prop :=
  s.phase = .backingReady ∧ s.oorFin = false ∧ validate s = .ok ()

/-- stuck_facts extracts the cooperative close and conflict facts. -/
theorem stuck_facts {s : Snap} (h : StuckClass s) :
    s.request = none ∧ s.close = none ∧ s.conflict = false ∧
      s.oorAborted = false ∧ backingReady s = true := by
  obtain ⟨hp, hf, hv⟩ := h
  rw [validate_ok] at hv
  simp [checks, closeChecks, phaseChecks, hp, requiresBacking] at hv
  cases hc : s.close <;> cases hq : s.request <;> simp_all [backingReady]

/--
stuck_step: under a post-PONR funding failure, every deliverable event either
fails or leaves the snapshot in the stuck class.
-/
theorem stuck_step {s s' : Snap} {e : Event} {a : Option Action}
    (h : StuckClass s) (hd : deliverable postPONRWorld s e = true)
    (hs : step s e = .ok (s', a)) : StuckClass s' := by
  obtain ⟨hq, hc, hk, hab, hb⟩ := stuck_facts h
  obtain ⟨hp, hf, _⟩ := h
  have hb' : s.source.isSome = true ∧ s.backing.isSome = true ∧
      s.clientFin = true ∧ s.hubFin = true := by
    simpa [backingReady, Bool.and_eq_true, and_assoc] using hb
  obtain ⟨hsrc, hbk, hcf, hhf⟩ := hb'
  have happ : ∀ c n, applyEvent s e = .ok (c, n) →
      n.phase = .backingReady ∧ n.oorFin = false := by
    intro c n ha
    cases e <;>
      simp [deliverable, postPONRWorld, commitPending, hp] at hd <;>
      simp [applyEvent, applyOORPreparationStarted, applyPrePONRExpiry,
        applyBinding, applyFundingFinalized, applyBacking,
        applyFundingCanceled, applyOORFinalized,
        applyRecoveryPackageInstalled, applyOORAborted, applyChannelActive,
        applyMaterialize, applySourceSpent, applySourceExpiring,
        applyCooperativeCloseObserved, applyBackingPublished,
        applyBackingObserved, applyChannelClosed,
        applyCooperativeCloseRequest, applyCooperativeCloseSigned,
        applyCloseReceipt, applyCooperativeClosePublished,
        applyCooperativeCloseFinalized, applyCooperativeCloseAborted,
        applyFailure, unchanged, changed, clearClose, hp, hf, hq, hc, hk,
        hab] at ha <;>
      (repeat' split at ha) <;> (try simp at ha) <;>
      (try obtain ⟨-, rfl⟩ := ha) <;> simp_all
  refine ⟨?_, ?_, step_valid hs⟩
  all_goals
    unfold step at hs
    split at hs
    · simp at hs
    · rename_i n ha
      split at hs
      · simp at hs
      · simp at hs
        obtain ⟨rfl, -⟩ := hs
        simp [happ _ _ ha]
    · rename_i n ha
      have hn := happ _ _ ha
      split at hs
      · simp at hs
      · rename_i n' _ hadv
        have hnext := advance_eq hadv
        simp only at hs
        split at hs <;> simp at hs <;> obtain ⟨rfl, -⟩ := hs <;>
          simp [hnext, advancePhase, hn]

/-- stuck_runEvent: one delivered or rejected event keeps the stuck class. -/
theorem stuck_runEvent {s : Snap} (e : Event) (h : StuckClass s) :
    StuckClass (runEvent postPONRWorld s e) := by
  unfold runEvent
  split
  · rename_i hd
    split
    · rename_i n a hs
      exact stuck_step h hd hs
    · exact h
  · exact h

/--
backingReady_dead_end: after a post-PONR failure of the funding OOR, no
sequence of deliverable events ever moves the channel out of BackingReady,
and the channel keeps replaying CommitOOR, which keeps failing.
-/
theorem backingReady_dead_end {s : Snap} (h : StuckClass s)
    (es : List Event) :
    (run postPONRWorld s es).phase = .backingReady ∧
      pendingAction (run postPONRWorld s es) = .ok (some .commitOOR) := by
  have hc : StuckClass (run postPONRWorld s es) := by
    unfold run
    induction es generalizing s with
    | nil => exact h
    | cons e es ih => exact ih (stuck_runEvent e h)
  obtain ⟨hp, hf, hv⟩ := hc
  exact ⟨hp, by simp [pendingAction, hv, pendingActionOf, hp, hf]⟩

/--
progress_fails: the Progress property does not hold. The open flow reaches
`stuckBackingReady`, which is valid and non-terminal, and no deliverable
event sequence moves it once the funding OOR fails after PONR.
-/
theorem progress_fails : ¬ Progress := by
  intro hprog
  obtain ⟨es, hne⟩ := hprog stuckBackingReady postPONRWorld
    stuckBackingReady_valid (by decide) (by decide)
  have hc : StuckClass stuckBackingReady := ⟨rfl, rfl, rfl⟩
  exact hne ((backingReady_dead_end hc es).1.trans rfl)

/-- closeFailedWorld is the world where the close OOR fails after commit. -/
def closeFailedWorld : World :=
  { oor := .finalized, close := .failed }

/--
SignedClass is the set of valid CoopCloseSigned snapshots. Every member
replays PublishCooperativeClose.
-/
def SignedClass (s : Snap) : Prop :=
  s.phase = .coopCloseSigned ∧ validate s = .ok ()

/--
signed_step_prompt: when the close OOR fails, no deliverable event other than
an external one (source expiry, a source spend, or an observed backing) moves
a CoopCloseSigned channel.
-/
theorem signed_step_prompt {s s' : Snap} {e : Event} {a : Option Action}
    (h : SignedClass s) (hd : deliverable closeFailedWorld s e = true)
    (hx : external e = false) (hs : step s e = .ok (s', a)) :
    SignedClass s' := by
  obtain ⟨hp, hv⟩ := h
  have hv' := hv
  rw [validate_ok] at hv'
  simp [checks, closeChecks, phaseChecks, hp, requiresBacking, advancedReady,
    recoveryReady] at hv'
  have happ : ∀ c n, applyEvent s e = .ok (c, n) →
      n.phase = .coopCloseSigned := by
    intro c n ha
    cases e <;>
      simp [deliverable, closeFailedWorld, external] at hd hx <;>
      simp [applyEvent, applyOORPreparationStarted, applyPrePONRExpiry,
        applyBinding, applyFundingFinalized, applyBacking,
        applyFundingCanceled, applyOORFinalized,
        applyRecoveryPackageInstalled, applyOORAborted, applyChannelActive,
        applyMaterialize, applySourceSpent, applySourceExpiring,
        applyCooperativeCloseObserved, applyBackingPublished,
        applyBackingObserved, applyChannelClosed,
        applyCooperativeCloseRequest, applyCooperativeCloseSigned,
        applyCloseReceipt, applyCooperativeClosePublished,
        applyCooperativeCloseFinalized, applyCooperativeCloseAborted,
        applyFailure, unchanged, changed, clearClose, hp] at ha <;>
      (repeat' split at ha) <;> (try simp at ha) <;>
      (try obtain ⟨-, rfl⟩ := ha) <;> simp_all
  refine ⟨?_, step_valid hs⟩
  unfold step at hs
  split at hs
  · simp at hs
  · rename_i n ha
    split at hs
    · simp at hs
    · simp at hs
      obtain ⟨rfl, -⟩ := hs
      exact happ _ _ ha
  · rename_i n ha
    have hn := happ _ _ ha
    split at hs
    · simp at hs
    · rename_i n' _ hadv
      have hnext := advance_eq hadv
      simp only at hs
      split at hs <;> simp at hs <;> obtain ⟨rfl, -⟩ := hs <;>
        simp [hnext, advancePhase, hn]

/-- worldName renders a progress world. -/
def worldName (w : World) : String :=
  let oor := match w.oor with
    | .finalized => "oor_finalized"
    | .abortedPrePONR => "oor_aborted_pre_ponr"
    | .failedPostPONR => "oor_failed_post_ponr"
  let close := match w.close with
    | .finalized => "close_finalized"
    | .failed => "close_failed"
  s!"{oor},{close}"

/--
progressReport lists every dead end and every snapshot that moves only through
an external event, so a model or code change that adds or removes one is a
reviewed diff.
-/
def progressReport : List String :=
  (deadEnds.map fun (s, w) => s!"dead_end\t{worldName w}\t{s.encode}") ++
  (slowStates.map fun (s, w) => s!"external_only\t{worldName w}\t{s.encode}")

end ArkChannel
