import ArkChannel.Model

/-
Safety theorems for the executable model. Every theorem quantifies over all
snapshots and events, not a bounded enumeration.
-/
set_option linter.unusedSimpArgs false

namespace ArkChannel

/-- pendingAction_valid: a returned pending action implies a valid snapshot. -/
theorem pendingAction_valid {s : Snap} {a : Option Action}
    (h : pendingAction s = .ok a) : validate s = .ok () := by
  unfold pendingAction at h
  split at h <;> simp_all

/-- advance_valid: advance returns only snapshots `validate` accepts. -/
theorem advance_valid {s s' : Snap} {a : Option Action}
    (h : advance s = .ok (s', a)) : validate s' = .ok () := by
  unfold advance at h
  simp only at h
  split at h
  · simp at h
  · rename_i hp
    simp at h
    obtain ⟨rfl, rfl⟩ := h
    exact pendingAction_valid hp

/-- step_valid: every accepted event yields a snapshot `validate` accepts. -/
theorem step_valid {s s' : Snap} {e : Event} {a : Option Action}
    (h : step s e = .ok (s', a)) : validate s' = .ok () := by
  unfold step at h
  split at h
  · simp at h
  · split at h
    · simp at h
    · rename_i hp
      simp at h
      obtain ⟨rfl, -⟩ := h
      exact pendingAction_valid hp
  · split at h
    · simp at h
    · rename_i hadv
      simp only at h
      split at h <;> simp at h <;> obtain ⟨rfl, -⟩ := h <;>
        exact advance_valid hadv

end ArkChannel

namespace ArkChannel

/-- firstFailure_ok: validation succeeds exactly when no check fires. -/
theorem firstFailure_ok {l : List (Bool × Err)} :
    firstFailure l = .ok () ↔ ∀ p ∈ l, p.1 = false := by
  induction l with
  | nil => simp [firstFailure]
  | cons hd tl ih =>
    obtain ⟨b, e⟩ := hd
    cases b <;> simp [firstFailure, ih]

/-- validate_ok: the conjunction form of `validate`. -/
theorem validate_ok {s : Snap} :
    validate s = .ok () ↔ ∀ p ∈ checks s, p.1 = false := by
  simp [validate, firstFailure_ok]

/--
validate_activation_barrier: Active and Activating snapshots always carry the
finalized OOR transfer, both installed recovery packages, and the finalized
backing.
-/
theorem validate_activation_barrier {s : Snap} (h : validate s = .ok ())
    (hp : s.phase = .active ∨ s.phase = .activating) :
    s.oorFin = true ∧ s.clientRec = true ∧ s.hubRec = true ∧
      backingReady s = true := by
  rw [validate_ok] at h
  rcases hp with hp | hp <;>
    simp [checks, phaseChecks, closeChecks, hp, advancedReady, recoveryReady,
      requiresBacking] at h <;> simp_all


/-- pendingAction_of_valid: a valid snapshot always yields its phase action. -/
theorem pendingAction_of_valid {s : Snap} (h : validate s = .ok ()) :
    pendingAction s = .ok (pendingActionOf s) := by
  simp [pendingAction, h]

/--
step_changed evaluates `ProcessEvent` for an event that changed a fact,
including the action-suppression rule.
-/
theorem step_changed {s n : Snap} {e : Event}
    (ha : applyEvent s e = .ok (true, n))
    (hv : validate (advancePhase n) = .ok ()) :
    step s e = .ok (advancePhase n,
      if (advancePhase n).phase == s.phase && !keepsAction e &&
          !(s.source.isNone && (advancePhase n).source.isSome &&
            (advancePhase n).phase == .cancelling)
      then none else pendingActionOf (advancePhase n)) := by
  simp only [step, ha, advance, pendingAction_of_valid hv]
  split <;> simp_all

/-- step_unchanged: an idempotent event replays the pending action. -/
theorem step_unchanged {s n : Snap} {e : Event}
    (ha : applyEvent s e = .ok (false, n)) (hv : validate n = .ok ()) :
    step s e = .ok (n, pendingActionOf n) := by
  simp only [step, ha, pendingAction_of_valid hv]

/--
sourceExpiring_materializes: every funded, recoverable channel in a
non-terminal phase before materialization accepts SourceExpiring, moves to
Materializing, and emits PublishChannel.
-/
theorem sourceExpiring_materializes {s : Snap} (h : validate s = .ok ())
    (hp : s.phase = .backingReady ∨ s.phase = .activating ∨
      s.phase = .active ∨ s.phase = .coopClosing ∨
      s.phase = .coopCloseSigned)
    (hf : s.oorFin = true) (hr : recoveryAvailable s = true) :
    ∃ s', step s .sourceExpiring = .ok (s', some .publishChannel) ∧
      s'.phase = .materializing := by
  let m : Snap :=
    if s.close.isNone then { clearClose s with phase := .materializing }
    else { s with phase := .materializing }
  have hm : m.phase = .materializing := by
    simp only [m]; split <;> rfl
  have ha : applyEvent s .sourceExpiring = .ok (true, m) := by
    rcases hp with hp | hp | hp | hp | hp <;> cases hc : s.close <;>
      simp [applyEvent, applySourceExpiring, hp, hf, hr, changed, m, hc,
        clearClose]
  have hadv : advancePhase m = m := by
    simp [advancePhase, hm]
  have hv : validate m = .ok () := by
    rw [validate_ok] at h ⊢
    rcases hp with hp | hp | hp | hp | hp <;>
    · cases hc : s.close <;>
      simp [checks, phaseChecks, closeChecks, hp, advancedReady, recoveryReady,
        recoveryAvailable, requiresBacking, backingReady, hc] at h hr <;>
      simp [m, checks, phaseChecks, closeChecks, hc, clearClose,
        recoveryAvailable, requiresBacking, backingReady] <;>
      cases hcr : s.clientRec <;> cases hhr : s.hubRec <;>
      cases hrq : s.request <;> simp_all
  refine ⟨m, ?_, hm⟩
  rw [step_changed ha (by rw [hadv]; exact hv), hadv]
  rcases hp with hp | hp | hp | hp | hp <;>
    simp [hm, hp, keepsAction, pendingActionOf]

/-- applyEvent_terminal: no event moves a Closed or Failed snapshot. -/
theorem applyEvent_terminal {s n : Snap} {e : Event} {c : Bool}
    (ht : s.phase = .closed ∨ s.phase = .failed)
    (h : applyEvent s e = .ok (c, n)) : n.phase = s.phase := by
  rcases ht with hp | hp <;> cases e <;>
    simp [applyEvent, applyOORPreparationStarted, applyPrePONRExpiry,
      applyBinding, applyFundingFinalized, applyBacking, applyFundingCanceled,
      applyOORFinalized, applyRecoveryPackageInstalled, applyOORAborted,
      applyChannelActive, applyMaterialize, applySourceSpent,
      applySourceExpiring, applyCooperativeCloseObserved,
      applyBackingPublished, applyBackingObserved, applyChannelClosed,
      applyCooperativeCloseRequest, applyCooperativeCloseSigned,
      applyCloseReceipt, applyCooperativeClosePublished,
      applyCooperativeCloseFinalized, applyCooperativeCloseAborted,
      applyFailure, unchanged, changed, clearClose, hp] at h <;>
    (repeat' split at h) <;> (try simp at h) <;>
    (try obtain ⟨-, rfl⟩ := h) <;> simp_all

/-- advance_eq: advance only derives the phase. -/
theorem advance_eq {s s' : Snap} {a : Option Action}
    (h : advance s = .ok (s', a)) : s' = advancePhase s := by
  unfold advance at h
  simp only at h
  split at h
  · simp at h
  · simp at h
    exact h.1.symm

/-- step_terminal: no accepted event leaves a terminal phase. -/
theorem step_terminal {s s' : Snap} {e : Event} {a : Option Action}
    (ht : s.phase.isTerminal = true) (h : step s e = .ok (s', a)) :
    s'.phase = s.phase := by
  have ht' : s.phase = .closed ∨ s.phase = .failed := by
    revert ht; cases s.phase <;> simp [Phase.isTerminal]
  unfold step at h
  split at h
  · simp at h
  · rename_i next hae
    split at h
    · simp at h
    · simp at h
      obtain ⟨rfl, -⟩ := h
      exact applyEvent_terminal ht' hae
  · rename_i next hae
    have hn := applyEvent_terminal ht' hae
    split at h
    · simp at h
    · rename_i next' _ hadv
      have hnext := advance_eq hadv
      have hphase : next'.phase = s.phase := by
        rw [hnext]
        rcases ht' with hp | hp <;> simp [advancePhase, hn, hp]
      simp only at h
      split at h <;> simp at h <;> obtain ⟨rfl, -⟩ := h <;> exact hphase

/--
step_activation_barrier: any accepted event that leaves the channel Active
or Activating leaves it with the finalized OOR transfer, both recovery
packages, and the finalized backing.
-/
theorem step_activation_barrier {s s' : Snap} {e : Event}
    {a : Option Action} (h : step s e = .ok (s', a))
    (hp : s'.phase = .active ∨ s'.phase = .activating) :
    s'.oorFin = true ∧ s'.clientRec = true ∧ s'.hubRec = true ∧
      backingReady s' = true :=
  validate_activation_barrier (step_valid h) hp

/--
fail_refused_after_boundary: a generic failure is refused in every phase that
is not Requested, Negotiating, or already abandoned. The OOR commit action is
durable from BackingReady on, so only OORAborted may cancel it.
-/
theorem fail_refused_after_boundary {s : Snap} {r : Nat}
    (hp : s.phase ≠ .requested ∧ s.phase ≠ .negotiating ∧
      s.phase ≠ .cancelling ∧ s.phase ≠ .failed) :
    step s (.fail r) = .error .safetyBoundary := by
  obtain ⟨h1, h2, h3, h4⟩ := hp
  simp [step, applyEvent, applyFailure, h1, h2, h3, h4]

/--
expiry_inert_after_boundary: pre-PONR expiry is an idempotent no-op once the
channel is past Negotiating and not cancelling, so a stale timer loses its
race against the commit gate.
-/
theorem expiry_inert_after_boundary {s : Snap} {r : Nat} {absent : Bool}
    (hr : r ≠ 0)
    (hp : s.phase ≠ .requested ∧ s.phase ≠ .negotiating ∧
      s.phase ≠ .cancelling) :
    applyEvent s (.expirePrePONR r absent) = .ok (false, s) := by
  obtain ⟨h1, h2, h3⟩ := hp
  cases absent <;>
    simp [applyEvent, applyPrePONRExpiry, hr, h1, h2, h3, unchanged]

/--
source_events_need_oor_finalized: before the OOR transfer is finalized,
SourceSpent and SourceExpiring either fail or replay the existing pending
action on an unchanged snapshot. They never record a conflict or start
materialization.
-/
theorem source_events_need_oor_finalized {s s' : Snap} {e : Event}
    {a : Option Action} (hf : s.oorFin = false)
    (he : (∃ c, e = .sourceSpent c) ∨ e = .sourceExpiring)
    (h : step s e = .ok (s', a)) : s' = s ∧ pendingAction s = .ok a := by
  have hae : applyEvent s e = .ok (false, s) ∨
      ∃ err, applyEvent s e = .error err := by
    rcases he with ⟨c, rfl⟩ | rfl
    · cases c <;> cases hc : s.conflict <;>
        simp [applyEvent, applySourceSpent, hf, hc, unchanged]
    · cases hp : s.phase <;>
        simp [applyEvent, applySourceExpiring, hf, hp, unchanged]
  rcases hae with hae | ⟨err, hae⟩
  · unfold step at h
    rw [hae] at h
    simp only at h
    split at h
    · simp at h
    · rename_i hp
      simp at h
      obtain ⟨rfl, rfl⟩ := h
      exact ⟨rfl, hp⟩
  · simp [step, hae] at h

/-- phase_roundtrip: every phase survives its persisted encoding. -/
theorem phase_roundtrip (p : Phase) : Phase.ofNat? p.toNat = some p := by
  cases p <;> rfl

set_option maxRecDepth 100000 in
/--
phase_codes: exactly the persisted values 1 through 13 decode, over the whole
`uint8` domain the Go type admits.
-/
theorem phase_codes :
    ∀ n, n < 256 → ((Phase.ofNat? n).isSome ↔ 1 ≤ n ∧ n ≤ 13) := by
  decide

/--
client_events_rejected_from_hub: the client-only cooperative close events
and the funder's OOR facts cannot be asserted by the hub, whether the hub
records them locally or a client endpoint receives them from its peer.
-/
theorem client_events_rejected_from_hub (s : Snap) (e : Event)
    (he : match e with
      | .oorPreparationStarted | .bindVTXO _ | .backingSigned _
      | .oorFinalized _ | .oorAborted _ _ | .requestCooperativeClose _
      | .cooperativeCloseReady _ | .cooperativeCloseAborted
      | .fundingFinalized .client | .recoveryPackageInstalled .client => True
      | _ => False) :
    authorize .hub .local s e = false ∧
      authorize .client .peer s e = false := by
  cases e <;> simp_all [authorize, actor, Party.other] <;>
    rename_i p <;> cases p <;> simp_all

/--
hub_events_rejected_from_client: the hub's own funding and recovery facts
cannot be asserted by the client, locally or as the hub endpoint's peer.
-/
theorem hub_events_rejected_from_client (s : Snap) (e : Event)
    (he : e = .fundingFinalized .hub ∨ e = .recoveryPackageInstalled .hub) :
    authorize .client .local s e = false ∧
      authorize .hub .peer s e = false := by
  rcases he with rfl | rfl <;> simp [authorize, actor, Party.other]

/--
local_evidence_never_from_peer: every event that carries local subsystem
evidence is rejected from the peer, on both endpoints.
-/
theorem local_evidence_never_from_peer (p : Party) (s : Snap) (e : Event)
    (he : match e with
      | .expirePrePONR _ _ | .fundingCanceled | .channelActive _
      | .materialize | .sourceExpiring | .cooperativeCloseSigned _
      | .cooperativeCloseFinalized | .cooperativeCloseObserved _
      | .sourceSpent _ | .backingPublished _ | .backingObserved _
      | .channelClosed | .fail _ => True
      | _ => False) :
    authorize p .peer s e = false := by
  cases e <;> simp_all [authorize]

end ArkChannel
