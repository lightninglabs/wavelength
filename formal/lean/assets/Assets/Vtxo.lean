import Assets.Ledger

/-
VTXO admission, the FSM's asset guard, asset VTXO selection, and the proof
path room an out-of-round transfer needs.

Transcribes `vtxo/forfeit_admission.go` (`CheckForfeitAdmission`), the
`PendingForfeitEvent` and `SpendReserveEvent` handlers in
`vtxo/transitions.go`, `vtxo/asset_selection.go`
(`SelectAssetVTXOCandidates`), and `tapassets/oor_transfer.go`
(`ValidateOORPathCapacity`).
-/
set_option linter.deprecated false

namespace Assets

/-! ## Admission and the FSM asset guard -/

/-- Status is a VTXO actor state, named by its durable status. -/
inductive Status where
  | live
  | pendingForfeit
  | forfeiting
  | forfeited
  | spent
  | unilateralExit
  | failed
  | spending
  | expired
  deriving DecidableEq, Repr

/-- allStatuses lists every modelled status. -/
def allStatuses : List Status :=
  [.live, .pendingForfeit, .forfeiting, .forfeited, .spent, .unilateralExit,
   .failed, .spending, .expired]

/-- AdmitErr names each rejection of `CheckForfeitAdmission`. -/
inductive AdmitErr where
  | inFlight
  | locked
  | exitInFlight
  | terminal
  /-- assetTransition: the intended refusal of an asset VTXO's leave. -/
  | assetTransition
  deriving DecidableEq, Repr

/--
checkForfeitAdmission is `CheckForfeitAdmission`. It reads only the status:
an asset VTXO is admitted exactly like a Bitcoin one. That is right for its
own contract, since an asset-preserving forfeit reserves with
`AllowAssetTransition` set; the gap is in the leave callers below, which use
it as their whole admission rule.
-/
def checkForfeitAdmission (s : Status) (_isAsset : Bool) :
    Except AdmitErr Unit :=
  match s with
  | .live | .expired => .ok ()
  | .pendingForfeit | .forfeiting => .error .inFlight
  | .spending => .error .locked
  | .unilateralExit => .error .exitInFlight
  | _ => .error .terminal

/-- Outcome is how the FSM answers one reservation event. -/
inductive Outcome where
  /-- moved: the VTXO moved to the given status. -/
  | moved (s : Status)
  /-- stayed: the event was accepted as a self-loop. -/
  | stayed
  /-- assetGuard: `ErrAssetVTXORequiresTransition`. -/
  | assetGuard
  /-- inFlight: `ErrForfeitInFlight`. -/
  | inFlight
  /-- refused: any other error. -/
  | refused
  deriving DecidableEq, Repr

/-- onPendingForfeit is the FSM's answer to `PendingForfeitEvent`. -/
def onPendingForfeit (s : Status) (isAsset allow : Bool) : Outcome :=
  match s with
  | .live | .expired =>
    if isAsset && !allow then .assetGuard else .moved .pendingForfeit
  | .pendingForfeit | .forfeiting => .inFlight
  | .spending => .refused
  | .unilateralExit | .spent | .forfeited | .failed => .stayed

/--
onSpendReserve is the FSM's answer to `SpendReserveEvent`. Expired and the
exiting and terminal states self-loop; the reserved states refuse.
-/
def onSpendReserve (s : Status) (isAsset allow : Bool) : Outcome :=
  match s with
  | .live => if isAsset && !allow then .assetGuard else .moved .spending
  | .expired | .unilateralExit | .spent | .forfeited | .failed => .stayed
  | .pendingForfeit | .forfeiting | .spending => .refused

/-- Outcome.consumes holds when the event moves the VTXO into a spend. -/
def Outcome.consumes : Outcome → Bool
  | .moved .pendingForfeit | .moved .forfeiting | .moved .spending => true
  | _ => false

/--
asset_guard: no reservation event without `AllowAssetTransition` moves an
asset VTXO into a forfeit or a spend, from any state.
-/
theorem asset_guard (s : Status) :
    (onPendingForfeit s true false).consumes = false ∧
      (onSpendReserve s true false).consumes = false := by
  cases s <;> decide

/--
sweepListed holds for the statuses `ListLiveVTXOs` returns, the candidates a
sweep of every VTXO starts from.
-/
def sweepListed : Status → Bool
  | .live | .pendingForfeit | .forfeiting | .spending => true
  | _ => false

/--
leaveAdmissionIntended is the intended admission for a leave or a sweep-all:
admit exactly what the FSM would then reserve.
-/
def leaveAdmissionIntended (s : Status) (isAsset : Bool) :
    Except AdmitErr Unit :=
  match checkForfeitAdmission s isAsset with
  | .error e => .error e
  | .ok () =>
    if onPendingForfeit s isAsset false = .moved .pendingForfeit then .ok ()
    else .error .assetTransition

/--
leaveAdmission is what the daemon's leave callers (`admitLeaveTargets` and
`sweepAllTargets`) admit through `checkLeaveAdmission`:
`CheckForfeitAdmission`, then a refusal of any asset VTXO it admits. They
then reserve with `AllowAssetTransition` unset.
-/
def leaveAdmission (s : Status) (isAsset : Bool) : Except AdmitErr Unit :=
  match checkForfeitAdmission s isAsset with
  | .error e => .error e
  | .ok () => if isAsset then .error .assetTransition else .ok ()

/--
AdmissionSound is the intended property: whatever the leave callers admit,
the FSM reserves.
-/
def AdmissionSound : Prop :=
  ∀ s isAsset, leaveAdmission s isAsset = .ok () →
    onPendingForfeit s isAsset false = .moved .pendingForfeit

/--
admission_sound: the leave callers admit only what the FSM then reserves, so
a leave of every VTXO no longer fails whole on a live asset VTXO.
-/
theorem admission_sound : AdmissionSound := by
  intro s isAsset h
  cases s <;> cases isAsset <;>
    simp_all [leaveAdmission, checkForfeitAdmission, onPendingForfeit]

/--
leaveAdmission_eq_intended: the leave callers' rule is the intended one, so
the `leave` vectors, which carry the intended rule, also pin the callers.
-/
theorem leaveAdmission_eq_intended (s : Status) (isAsset : Bool) :
    leaveAdmission s isAsset = leaveAdmissionIntended s isAsset := by
  cases s <;> cases isAsset <;> rfl

/-- admission_sound_btc: for Bitcoin VTXOs the advisory check is sound. -/
theorem admission_sound_btc (s : Status) :
    leaveAdmission s false = .ok () →
      onPendingForfeit s false false = .moved .pendingForfeit := by
  cases s <;> simp [leaveAdmission, checkForfeitAdmission, onPendingForfeit]

/-- leaveIntended_sound: the intended check satisfies the property. -/
theorem leaveIntended_sound (s : Status) (isAsset : Bool)
    (h : leaveAdmissionIntended s isAsset = .ok ()) :
    onPendingForfeit s isAsset false = .moved .pendingForfeit := by
  unfold leaveAdmissionIntended at h
  split at h
  · simp at h
  · split at h
    · assumption
    · simp at h

/-! ## Asset VTXO selection -/

/-- Cand is one candidate descriptor. -/
structure Cand where
  /-- idx orders equal amounts, as Go's outpoint tie break does. -/
  idx : Nat
  /-- amount is `TaprootAssetAmount`. -/
  amount : Nat
  /-- root: the descriptor has a Taproot Asset root. -/
  root : Bool
  /-- refMatch: the descriptor's ref matches, ignoring case. -/
  refMatch : Bool
  /-- pkg: the descriptor has a sealed package. -/
  pkg : Bool
  /-- depth is the unconfirmed step count of its proof path. -/
  depth : Nat
  deriving DecidableEq, Repr

/-- Cand.spendable is `isSpendableAssetDescriptor`. -/
def Cand.spendable (c : Cand) : Bool :=
  c.root && c.refMatch && decide (0 < c.amount) && c.pkg

/-- before is the selection order: larger amount first, then lower index. -/
def before (a b : Cand) : Bool :=
  decide (a.amount > b.amount) || (decide (a.amount = b.amount) && decide (a.idx ≤ b.idx))

/-- order is the sorted spendable candidates. -/
def order (cs : List Cand) : List Cand :=
  (cs.filter Cand.spendable).mergeSort before

/-- LoopRes is the outcome of the selection loop. -/
inductive LoopRes where
  | done (sel : List Cand) (total : Nat)
  | overflow
  | exhausted
  deriving Repr

/-- selLoop is the largest-first loop of `SelectAssetVTXOCandidates`. -/
def selLoop (target maxIn : Nat) : List Cand → List Cand → Nat → LoopRes
  | [], _, _ => .exhausted
  | c :: cs, sel, t =>
    if sel.length ≥ maxIn then .exhausted
    else if c.amount > u64max - t then .overflow
    else if t + c.amount ≥ target then .done (sel ++ [c]) (t + c.amount)
    else selLoop target maxIn cs (sel ++ [c]) (t + c.amount)

/-- SelErr names each rejection of `SelectAssetVTXOCandidates`. -/
inductive SelErr where
  | noTarget
  | noMax
  | overflow
  | capped
  | short
  /-- pathCapacity: a selected piece has no room for two more steps. -/
  | pathCapacity
  deriving DecidableEq, Repr

/-- amtSum is the unit total of candidates. -/
def amtSum : List Cand → Nat
  | [] => 0
  | c :: cs => c.amount + amtSum cs

/-- satSum is Go's saturating uncapped total. -/
def satSum (cs : List Cand) : Nat := min (amtSum cs) u64max

/--
select is `SelectAssetVTXOCandidates` with a nil `hasRoom`, returning indices
and total.
-/
def select (cs : List Cand) (target maxIn : Nat) :
    Except SelErr (List Nat × Nat) :=
  if target = 0 then .error .noTarget
  else if maxIn = 0 then .error .noMax
  else
    let l := order cs
    match selLoop target maxIn l [] 0 with
    | .done sel t => .ok (sel.map (·.idx), t)
    | .overflow => .error .overflow
    | .exhausted =>
      if l.length > maxIn ∧ satSum l ≥ target then .error .capped
      else .error .short

/-- maxPathDepth is `customanchor.ProofPathMaxDepth`. -/
def maxPathDepth : Nat := 64

/-- Cand.hasRoom: the piece's path can take the checkpoint and Ark steps. -/
def Cand.hasRoom (c : Cand) : Bool := decide (c.depth + 2 ≤ maxPathDepth)

/--
selectRoom is `SelectAssetVTXOCandidates` with the daemon's `hasRoom`, which
applies the transfer builder's path check: it selects among the pieces with
room only.
-/
def selectRoom (cs : List Cand) (target maxIn : Nat) :
    Except SelErr (List Nat × Nat) :=
  select (cs.filter Cand.hasRoom) target maxIn

/--
selectThenBuild is the production composition: select among the pieces with
room, then the transfer builder refuses a selected piece without room for
two steps.
-/
def selectThenBuild (cs : List Cand) (target maxIn : Nat) :
    Except SelErr (List Nat × Nat) :=
  match selectRoom cs target maxIn with
  | .error e => .error e
  | .ok (sel, t) =>
    if sel.all (fun i => cs.any (fun c => c.idx == i && c.hasRoom)) then
      .ok (sel, t)
    else .error .pathCapacity

/-- before_trans: the selection order is transitive. -/
theorem before_trans (a b c : Cand) :
    before a b = true → before b c = true → before a c = true := by
  simp [before]; omega

/-- before_total: the selection order is total. -/
theorem before_total (a b : Cand) : (before a b || before b a) = true := by
  simp [before]; omega

/-- order_sorted: the selection order is by non-increasing amount. -/
theorem order_sorted (cs : List Cand) :
    (order cs).Pairwise (fun a b => b.amount ≤ a.amount) := by
  have := List.pairwise_mergeSort before_trans before_total
    (cs.filter Cand.spendable)
  refine this.imp ?_
  intro a b h
  simp [before] at h
  omega

/--
topk: in a list sorted by non-increasing amount, no sublist of at most `k`
candidates holds more than the first `k`.
-/
theorem topk {l : List Cand}
    (hs : l.Pairwise (fun a b => b.amount ≤ a.amount)) :
    ∀ {s : List Cand} {k : Nat}, s.Sublist l → s.length ≤ k →
      amtSum s ≤ amtSum (l.take k) := by
  induction l with
  | nil =>
    intro s k hsub _
    rw [List.sublist_nil.1 hsub]; simp [amtSum]
  | cons x l ih =>
    intro s k hsub hlen
    have ⟨hx, hl⟩ := List.pairwise_cons.1 hs
    cases k with
    | zero =>
      have : s = [] := List.eq_nil_of_length_eq_zero (by omega)
      subst this; simp [amtSum]
    | succ k =>
      simp only [List.take_succ_cons, amtSum]
      cases hsub with
      | cons _ h =>
        cases s with
        | nil => simp [amtSum]
        | cons y s =>
          have hy : y ∈ l := h.subset (by simp)
          have := hx y hy
          have hs' := List.sublist_of_cons_sublist h
          have := ih hl hs' (k := k) (by simp at hlen; omega)
          simp only [amtSum]; omega
      | cons_cons _ h =>
        have := ih hl h (k := k) (by simp at hlen; omega)
        simp only [amtSum]; omega

/--
selLoop_done: the loop returns a selection whenever the first `maxIn - |sel|`
remaining candidates reach the target and nothing overflows.
-/
theorem selLoop_done {target maxIn : Nat} {l : List Cand} :
    ∀ {sel : List Cand} {t : Nat}, t < target →
      target ≤ t + amtSum (l.take (maxIn - sel.length)) →
      t + amtSum l ≤ u64max →
      ∃ sel' t', selLoop target maxIn l sel t = .done sel' t' := by
  induction l with
  | nil => intro sel t h1 h2 _; simp [amtSum] at h2; omega
  | cons c cs ih =>
    intro sel t h1 h2 h3
    unfold selLoop
    split
    · rename_i hm
      have : maxIn - sel.length = 0 := by omega
      rw [this] at h2; simp [amtSum] at h2; omega
    · simp only [amtSum] at h3
      rw [if_neg (by omega)]
      split
      · exact ⟨_, _, rfl⟩
      · rename_i hm hlt
        apply ih (by omega) _ (by omega)
        obtain ⟨m, hm'⟩ : ∃ m, maxIn - sel.length = m + 1 := ⟨_, (Nat.succ_pred_eq_of_pos (by omega)).symm⟩
        rw [hm'] at h2
        simp only [List.take_succ_cons, amtSum] at h2
        simp only [List.length_append, List.length_singleton]
        have : maxIn - (sel.length + 1) = m := by omega
        rw [this]; omega

/--
select_complete: if any at most `maxIn` spendable candidates cover the
target, and the spendable total fits in `uint64`, selection succeeds. Every
subset of the candidates is a sublist of their selection order, so the
hypothesis covers every choice.
-/
theorem select_complete {cs s : List Cand} {target maxIn : Nat}
    (ht : 0 < target) (hm : 0 < maxIn) (hsub : s.Sublist (order cs))
    (hlen : s.length ≤ maxIn) (hcov : target ≤ amtSum s)
    (hb : amtSum (order cs) ≤ u64max) :
    ∃ r, select cs target maxIn = .ok r := by
  have htop := topk (order_sorted cs) hsub hlen
  obtain ⟨sel, t, hd⟩ := selLoop_done (target := target) (maxIn := maxIn)
    (l := order cs) (sel := []) (t := 0) ht
    (by simp; omega) (by omega)
  unfold select
  rw [if_neg (by omega), if_neg (by omega)]
  simp only
  rw [hd]
  exact ⟨_, rfl⟩

/--
SelectionComplete is the intended property: if some at most `maxIn` pieces
with room for the transfer cover the target, the transfer gets built.
-/
def SelectionComplete : Prop :=
  ∀ cs target maxIn, 0 < target → 0 < maxIn →
    (∃ s, s.Sublist (order (cs.filter Cand.hasRoom)) ∧ s.length ≤ maxIn ∧
      target ≤ amtSum s) →
    amtSum cs ≤ u64max →
    ∃ r, selectThenBuild cs target maxIn = .ok r

/-- amtSum_perm: reordering candidates keeps their unit total. -/
theorem amtSum_perm {a b : List Cand} (h : a.Perm b) :
    amtSum a = amtSum b := by
  induction h with
  | nil => rfl
  | cons x _ ih => simp [amtSum, ih]
  | swap x y l => simp [amtSum]; omega
  | trans _ _ ih1 ih2 => omega

/-- amtSum_sublist: dropping candidates never raises their unit total. -/
theorem amtSum_sublist {a b : List Cand} (h : a.Sublist b) :
    amtSum a ≤ amtSum b := by
  induction h with
  | slnil => simp [amtSum]
  | cons x _ ih => simp [amtSum]; omega
  | cons_cons x _ ih => simp [amtSum]; omega

/-- mem_order: a candidate in the selection order is one of the inputs. -/
theorem mem_order {c : Cand} {cs : List Cand} (h : c ∈ order cs) :
    c ∈ cs := by
  unfold order at h
  exact (List.mem_filter.1 ((List.mergeSort_perm _ _).mem_iff.1 h)).1

/-- selLoop_mem: the loop selects only what it started with or was given. -/
theorem selLoop_mem {target maxIn : Nat} :
    ∀ {l sel : List Cand} {t : Nat} {sel' : List Cand} {t' : Nat},
      selLoop target maxIn l sel t = .done sel' t' →
      ∀ c ∈ sel', c ∈ sel ∨ c ∈ l := by
  intro l
  induction l with
  | nil => intro sel t sel' t' h; simp [selLoop] at h
  | cons x xs ih =>
    intro sel t sel' t' h c hc
    unfold selLoop at h
    split at h
    · simp at h
    · split at h
      · simp at h
      · split at h
        · simp only [LoopRes.done.injEq] at h
          obtain ⟨rfl, -⟩ := h
          simp at hc
          rcases hc with hc | hc
          · exact .inl hc
          · exact .inr (by simp [hc])
        · rcases ih h c hc with hc' | hc'
          · simp at hc'
            rcases hc' with hc' | hc'
            · exact .inl hc'
            · exact .inr (by simp [hc'])
          · exact .inr (by simp [hc'])

/--
selection_complete: `SelectionComplete` holds. Selection draws only from the
pieces with room, so it succeeds whenever they cover the target
(`select_complete`), and the builder then refuses none of what it took.
-/
theorem selection_complete : SelectionComplete := by
  intro cs target maxIn ht hm ⟨s, hsub, hlen, hcov⟩ hb
  have hbl : amtSum (order (cs.filter Cand.hasRoom)) ≤ u64max := by
    have := amtSum_sublist
      ((List.filter_sublist (p := Cand.spendable)
        (l := cs.filter Cand.hasRoom)).trans
        (List.filter_sublist (l := cs)))
    rw [order, amtSum_perm (List.mergeSort_perm _ _)]
    omega
  have htop := topk (order_sorted (cs.filter Cand.hasRoom)) hsub hlen
  obtain ⟨sel, t, hd⟩ := selLoop_done (target := target) (maxIn := maxIn)
    (l := order (cs.filter Cand.hasRoom)) (sel := []) (t := 0) ht
    (by simp; omega) (by omega)
  have hall : (sel.map (·.idx)).all
      (fun i => cs.any (fun c => c.idx == i && c.hasRoom)) = true := by
    simp only [List.all_eq_true, List.mem_map, List.any_eq_true,
      Bool.and_eq_true, beq_iff_eq]
    rintro i ⟨c, hc, rfl⟩
    rcases selLoop_mem hd c hc with hc' | hc'
    · simp at hc'
    · have := List.mem_filter.1 (mem_order hc')
      exact ⟨c, this.1, rfl, this.2⟩
  refine ⟨(sel.map (·.idx), t), ?_⟩
  unfold selectThenBuild selectRoom select
  rw [if_neg (by omega), if_neg (by omega)]
  simp only
  rw [hd]
  simp only
  rw [if_pos hall]

/-- deepFirst is one deep piece of 10 units beside two shallow 5s. -/
def deepFirst : List Cand :=
  [⟨0, 10, true, true, true, 63⟩, ⟨1, 5, true, true, true, 0⟩,
   ⟨2, 5, true, true, true, 0⟩]

/-- deepShallow is the two shallow pieces of `deepFirst`. -/
def deepShallow : List Cand :=
  [⟨1, 5, true, true, true, 0⟩, ⟨2, 5, true, true, true, 0⟩]

/-- order_deepFirst: `deepFirst` is already in selection order. -/
theorem order_deepFirst : order deepFirst = deepFirst := by
  unfold order
  rw [show deepFirst.filter Cand.spendable = deepFirst by rfl]
  exact List.mergeSort_of_pairwise (by decide)

/-- order_deepShallow: the pieces with room are already in order. -/
theorem order_deepShallow :
    order (deepFirst.filter Cand.hasRoom) = deepShallow := by
  unfold order
  rw [show (deepFirst.filter Cand.hasRoom).filter Cand.spendable =
    deepShallow by rfl]
  exact List.mergeSort_of_pairwise (by decide)

/--
deepFirst_built: depth-blind selection takes the deep piece alone, which the
transfer refuses on every retry; selection among the pieces with room takes
the two shallow pieces, and the transfer is built.
-/
theorem deepFirst_built :
    select deepFirst 10 2 = .ok ([0], 10) ∧
      selectThenBuild deepFirst 10 2 = .ok ([1, 2], 10) := by
  constructor
  · unfold select
    rw [order_deepFirst]
    rfl
  · unfold selectThenBuild selectRoom select
    rw [order_deepShallow]
    rfl

/-! ## Proof path room for an out-of-round transfer -/

/-- maxStepSize is `customanchor.ProofPathMaxStepSize`. -/
def maxStepSize : Nat := 4 * 1024 * 1024

/-- maxPathSize is `customanchor.ProofPathMaxSize`. -/
def maxPathSize : Nat := 64 * 1024 * 1024

/-- levelOverhead is `proofPathLevelOverhead`. -/
def levelOverhead : Nat := 48

/-- pathSize is `proofPathSize` for a path without co-input paths. -/
def pathSize (base : Nat) (steps : List Nat) : Nat :=
  levelOverhead + base + (steps.map (4 + ·)).sum

/-- PathErr names each rejection of `ValidateOORPathCapacity`. -/
inductive PathErr where
  | depth
  | size
  deriving DecidableEq, Repr

/-- oorPathCapacity is `ValidateOORPathCapacity`. -/
def oorPathCapacity (base : Nat) (steps : List Nat) : Except PathErr Unit :=
  if steps.length + 2 > maxPathDepth then .error .depth
  else if pathSize base steps + 2 * (4 + maxStepSize) > maxPathSize then
    .error .size
  else .ok ()

/--
capacity_room: a path without co-input paths that the transfer admits stays
within tap-sdk's depth and size bounds after any two more steps of at most
the maximum step size. Merges, whose co-input paths `proofPathSize` recurses
into, are not modelled.
-/
theorem capacity_room {base : Nat} {steps : List Nat} {a b : Nat}
    (h : oorPathCapacity base steps = .ok ()) (ha : a ≤ maxStepSize)
    (hb : b ≤ maxStepSize) :
    (steps ++ [a, b]).length ≤ maxPathDepth ∧
      pathSize base (steps ++ [a, b]) ≤ maxPathSize := by
  unfold oorPathCapacity at h
  split at h
  · simp at h
  · split at h
    · simp at h
    · rename_i h1 h2
      simp [pathSize] at h2 ⊢
      omega

end Assets
