/-
Per-key `uint64` accumulation, the loop shape every asset conservation check
in Go shares: walk a list of pieces, classify each as added, skipped, or
rejected, and add the added amounts into a map keyed by issuance or asset
reference, rejecting a sum that would exceed `math.MaxUint64`.

Maps are total functions `Nat → Nat` (an absent Go key reads as zero) and
keys are naturals: the Go bridge renders each key to an asset ID or ref.
-/
set_option linter.deprecated false

namespace Assets

/-- u64max is `math.MaxUint64`. -/
def u64max : Nat := 2 ^ 64 - 1

/-- Piece is one keyed amount: an asset piece, forfeit, boarding, or output. -/
structure Piece where
  /-- key is the issuance ID or normalized asset ref; zero is "none". -/
  key : Nat
  /-- amount is the `uint64` unit count. -/
  amount : Nat
  deriving DecidableEq, Repr

/-- Step is how a loop treats one piece. -/
inductive Step (E : Type) where
  /-- add: the amount joins the running sum for its key. -/
  | add
  /-- skip: the piece is ignored, as Go's `continue`. -/
  | skip
  /-- fail: the loop returns this rejection. -/
  | fail (e : E)

/-- Step.isAdd reports whether a step adds its amount. -/
def Step.isAdd {E : Type} : Step E → Bool
  | .add => true
  | _ => false

/-- Step.isFail reports whether a step rejects. -/
def Step.isFail {E : Type} : Step E → Bool
  | .fail _ => true
  | _ => false

/-- bump adds one piece's amount to its key. -/
def bump (m : Nat → Nat) (p : Piece) : Nat → Nat :=
  fun k => if k = p.key then m k + p.amount else m k

/--
accum is the loop: the first rejecting piece, or the first add that would
overflow its key's running sum, stops it.
-/
def accum {E : Type} (classify : Piece → Step E) (overflow : E) :
    (Nat → Nat) → List Piece → Except E (Nat → Nat)
  | m, [] => .ok m
  | m, p :: ps =>
    match classify p with
    | .fail e => .error e
    | .skip => accum classify overflow m ps
    | .add =>
      if p.amount > u64max - m p.key then .error overflow
      else accum classify overflow (bump m p) ps

/-- sumAdd is the total of the added amounts for key `k`. -/
def sumAdd {E : Type} (classify : Piece → Step E) (k : Nat) :
    List Piece → Nat
  | [] => 0
  | p :: ps =>
    (if (classify p).isAdd ∧ p.key = k then p.amount else 0) +
      sumAdd classify k ps

/-- zeroMap is the empty Go map. -/
def zeroMap : Nat → Nat := fun _ => 0

/--
accum_ok: an accepted loop adds exactly the added amounts for every key and
no piece rejected.
-/
theorem accum_ok {E : Type} {c : Piece → Step E} {o : E} {ps : List Piece} :
    ∀ {m m' : Nat → Nat}, accum c o m ps = .ok m' →
      (∀ k, m' k = m k + sumAdd c k ps) ∧ (∀ p ∈ ps, (c p).isFail = false) := by
  induction ps with
  | nil =>
    intro m m' h
    simp [accum] at h
    subst h
    simp [sumAdd]
  | cons p ps ih =>
    intro m m' h
    unfold accum at h
    split at h
    · simp at h
    · rename_i hc
      have ⟨h1, h2⟩ := ih h
      refine ⟨fun k => ?_, ?_⟩
      · rw [h1 k]; simp [sumAdd, hc, Step.isAdd]
      · intro q hq
        simp at hq
        rcases hq with rfl | hq
        · simp [hc, Step.isFail]
        · exact h2 q hq
    · rename_i hc
      split at h
      · simp at h
      · have ⟨h1, h2⟩ := ih h
        refine ⟨fun k => ?_, ?_⟩
        · rw [h1 k]
          simp only [bump, sumAdd, hc, Step.isAdd]
          by_cases hk : k = p.key
          · subst hk; simp; omega
          · simp [hk, Ne.symm hk]
        · intro q hq
          simp at hq
          rcases hq with rfl | hq
          · simp [hc, Step.isFail]
          · exact h2 q hq

/--
accum_complete: a loop over non-rejecting pieces whose per-key totals fit in
`uint64` is accepted.
-/
theorem accum_complete {E : Type} {c : Piece → Step E} {o : E}
    {ps : List Piece} :
    ∀ {m : Nat → Nat}, (∀ p ∈ ps, (c p).isFail = false) →
      (∀ k, m k + sumAdd c k ps ≤ u64max) →
      ∃ m', accum c o m ps = .ok m' := by
  induction ps with
  | nil => intro m _ _; exact ⟨m, rfl⟩
  | cons p ps ih =>
    intro m hf hb
    have hrest : ∀ q ∈ ps, (c q).isFail = false :=
      fun q hq => hf q (by simp [hq])
    have hp := hf p (by simp)
    unfold accum
    split
    · rename_i e hc; simp [hc, Step.isFail] at hp
    · rename_i hc
      apply ih hrest
      intro k
      have := hb k
      simp [sumAdd, hc, Step.isAdd] at this
      exact this
    · rename_i hc
      have hpk := hb p.key
      simp [sumAdd, hc, Step.isAdd] at hpk
      rw [if_neg (by omega)]
      apply ih hrest
      intro k
      have := hb k
      simp only [sumAdd, hc, Step.isAdd] at this
      simp only [bump]
      by_cases hk : k = p.key
      · subst hk; simp at this; simp; omega
      · simp [hk, Ne.symm hk] at this ⊢; exact this

/-- sumAdd_congr: the total depends only on which pieces add. -/
theorem sumAdd_congr {E F : Type} {c : Piece → Step E} {d : Piece → Step F}
    {k : Nat} {ps : List Piece}
    (h : ∀ p ∈ ps, (c p).isAdd = (d p).isAdd) :
    sumAdd c k ps = sumAdd d k ps := by
  induction ps with
  | nil => rfl
  | cons p ps ih =>
    simp only [sumAdd]
    rw [h p (by simp), ih (fun q hq => h q (by simp [hq]))]

/-- sumAdd_absent: a key no added piece carries sums to zero. -/
theorem sumAdd_absent {E : Type} {c : Piece → Step E} {k : Nat}
    {ps : List Piece} (h : ∀ p ∈ ps, p.key ≠ k) : sumAdd c k ps = 0 := by
  induction ps with
  | nil => rfl
  | cons p ps ih =>
    simp only [sumAdd]
    rw [ih (fun q hq => h q (by simp [hq]))]
    have := h p (by simp)
    simp [this]

end Assets
