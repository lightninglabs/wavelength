import Assets.Ledger

/-
Asset unit conservation checks.

Transcribes `tapassets/tree_materializer.go` (`validateIssuanceConservation`),
`tapassets/vtxo_verifier.go` (`checkLeafOutputs`), and `round/transitions.go`
(`validateAssetForfeitConservation`). Each is a per-key `uint64` ledger from
`Assets.Ledger`; amounts are `uint64` in Go and lie in `[0, MaxUint64]` here.
-/
set_option linter.deprecated false

namespace Assets

/-! ## Issuance conservation across a tree node -/

/-- IssErr names each rejection site of `validateIssuanceConservation`. -/
inductive IssErr where
  /-- inOverflow: one issuance's input amounts overflow `uint64`. -/
  | inOverflow
  /-- unknown: an output carries an issuance no input carries. -/
  | unknown
  /-- outOverflow: one issuance's output amounts overflow `uint64`. -/
  | outOverflow
  /-- mismatch: an issuance's output total differs from its input total. -/
  | mismatch
  deriving DecidableEq, Repr

/-- addAll adds every piece. -/
def addAll : Piece → Step IssErr := fun _ => .add

/-- knownOut adds an output whose issuance some input carries. -/
def knownOut (ins : List Piece) : Piece → Step IssErr := fun p =>
  if ins.any (·.key == p.key) then .add else .fail .unknown

/-- sumKey is the total amount of issuance `k` in `ps`. -/
def sumKey (k : Nat) (ps : List Piece) : Nat := sumAdd addAll k ps

/-- validateIssuance is `validateIssuanceConservation`. -/
def validateIssuance (ins outs : List Piece) : Except IssErr Unit :=
  match accum addAll .inOverflow zeroMap ins with
  | .error e => .error e
  | .ok expected =>
    match accum (knownOut ins) .outOverflow zeroMap outs with
    | .error e => .error e
    | .ok actual =>
      if ins.all (fun p => actual p.key == expected p.key) then .ok ()
      else .error .mismatch

/--
issuance_conserved: an accepted node conserves every issuance exactly, and
creates no issuance its inputs lack.
-/
theorem issuance_conserved {ins outs : List Piece}
    (h : validateIssuance ins outs = .ok ()) :
    (∀ k, sumKey k ins = sumKey k outs) ∧
      (∀ p ∈ outs, ∃ q ∈ ins, q.key = p.key) := by
  unfold validateIssuance at h
  split at h
  · simp at h
  · rename_i expected he
    split at h
    · simp at h
    · rename_i actual ha
      split at h
      · rename_i hall
        have ⟨he1, _⟩ := accum_ok he
        have ⟨ha1, ha2⟩ := accum_ok ha
        have hknown : ∀ p ∈ outs, ∃ q ∈ ins, q.key = p.key := by
          intro p hp
          have := ha2 p hp
          unfold knownOut at this
          split at this
          · rename_i hany
            simp at hany
            obtain ⟨q, hq, hk⟩ := hany
            exact ⟨q, hq, hk⟩
          · simp [Step.isFail] at this
        have hadd : ∀ p ∈ outs, (knownOut ins p).isAdd = (addAll p).isAdd := by
          intro p hp
          have := ha2 p hp
          unfold knownOut at this ⊢
          split at this
          · simp [Step.isAdd, addAll, *]
          · simp [Step.isFail] at this
        refine ⟨fun k => ?_, hknown⟩
        have hout : sumKey k outs = actual k := by
          rw [ha1 k]; simp [zeroMap, sumKey, sumAdd_congr hadd]
        have hin : sumKey k ins = expected k := by
          rw [he1 k]; simp [zeroMap, sumKey]
        rw [hout, hin]
        by_cases hk : ∃ q ∈ ins, q.key = k
        · obtain ⟨q, hq, rfl⟩ := hk
          simp at hall
          exact (hall q hq).symm
        · have hk' : ∀ q ∈ ins, q.key ≠ k := fun q hq he => hk ⟨q, hq, he⟩
          have h0 : expected k = 0 := by
            rw [he1 k]; simp [zeroMap, sumAdd_absent hk']
          have hk'' : ∀ q ∈ outs, q.key ≠ k := by
            intro q hq hqk
            obtain ⟨r, hr, hrk⟩ := hknown q hq
            exact hk' r hr (hrk.trans hqk)
          have h1 : actual k = 0 := by
            rw [ha1 k]; simp [zeroMap, sumAdd_absent hk'']
          omega
      · simp at h

/--
issuance_complete: a node that conserves every issuance, creates none, and
keeps every issuance total within `uint64` is accepted.
-/
theorem issuance_complete {ins outs : List Piece}
    (hc : ∀ k, sumKey k ins = sumKey k outs)
    (hk : ∀ p ∈ outs, ∃ q ∈ ins, q.key = p.key)
    (hb : ∀ k, sumKey k ins ≤ u64max) :
    validateIssuance ins outs = .ok () := by
  have hadd : ∀ p ∈ outs, (knownOut ins p).isAdd = (addAll p).isAdd := by
    intro p hp
    obtain ⟨q, hq, hqk⟩ := hk p hp
    have : ins.any (·.key == p.key) = true := by
      simp; exact ⟨q, hq, hqk⟩
    simp [knownOut, this, Step.isAdd, addAll]
  have hnf : ∀ p ∈ outs, (knownOut ins p).isFail = false := by
    intro p hp
    obtain ⟨q, hq, hqk⟩ := hk p hp
    have : ins.any (·.key == p.key) = true := by
      simp; exact ⟨q, hq, hqk⟩
    simp [knownOut, this, Step.isFail]
  obtain ⟨e, he⟩ := accum_complete (c := addAll) (o := IssErr.inOverflow)
    (m := zeroMap) (ps := ins) (fun _ _ => rfl)
    (fun k => by simpa [zeroMap, sumKey] using hb k)
  obtain ⟨a, ha⟩ := accum_complete (c := knownOut ins)
    (o := IssErr.outOverflow) (m := zeroMap) (ps := outs) hnf
    (fun k => by
      have := hb k
      rw [hc k] at this
      simpa [zeroMap, sumKey, sumAdd_congr hadd] using this)
  have ⟨he1, _⟩ := accum_ok he
  have ⟨ha1, _⟩ := accum_ok ha
  unfold validateIssuance
  rw [he]
  simp only
  rw [ha]
  simp only
  rw [if_pos]
  simp only [List.all_eq_true, beq_iff_eq]
  intro p _
  rw [ha1, he1]
  simp only [zeroMap, Nat.zero_add]
  rw [sumAdd_congr hadd]
  exact (hc p.key).symm

/-! ## Asset outputs of a VTXO leaf -/

/-- maxTransitionInputs is `MaxTransitionInputs`: one input plus 15 co-paths. -/
def maxTransitionInputs : Nat := 16

/-- LeafOut abstracts one asset output of a sealed leaf package. -/
structure LeafOut where
  /-- inVTXO: the output is anchored in the leaf's VTXO outpoint. -/
  inVTXO : Bool
  /-- refOK: the output holds the requested asset. -/
  refOK : Bool
  /-- opTrue: the output is OP_TRUE locked with a witness. -/
  opTrue : Bool
  /-- rootOK: the output commits to the leaf's asset root. -/
  rootOK : Bool
  /-- amount is the output's unit count. -/
  amount : Nat
  deriving DecidableEq, Repr

/-- LeafErr names each rejection site of `checkLeafOutputs`. -/
inductive LeafErr where
  | noOutputs
  | tooMany
  | notInVTXO (i : Nat)
  | wrongAsset (i : Nat)
  | notOpTrue (i : Nat)
  | wrongRoot (i : Nat)
  | overflow
  | total
  deriving DecidableEq, Repr

/-- checkOutputs is the per-output loop, `i` the index of the head. -/
def checkOutputs : Nat → Nat → List LeafOut → Except LeafErr Nat
  | _, total, [] => .ok total
  | i, total, o :: rest =>
    if !o.inVTXO then .error (.notInVTXO i)
    else if !o.refOK then .error (.wrongAsset i)
    else if !o.opTrue then .error (.notOpTrue i)
    else if !o.rootOK then .error (.wrongRoot i)
    else if o.amount > u64max - total then .error .overflow
    else checkOutputs (i + 1) (total + o.amount) rest

/-- checkLeafOutputs is `checkLeafOutputs`. -/
def checkLeafOutputs (outs : List LeafOut) (want : Nat) : Except LeafErr Unit :=
  if outs.length = 0 then .error .noOutputs
  else if outs.length > maxTransitionInputs then .error .tooMany
  else match checkOutputs 0 0 outs with
    | .error e => .error e
    | .ok total => if total = want then .ok () else .error .total

/-- outSum is the unit total of a leaf's asset outputs. -/
def outSum : List LeafOut → Nat
  | [] => 0
  | o :: rest => o.amount + outSum rest

/-- checkOutputs_ok: an accepted loop returns the exact total of good outputs. -/
theorem checkOutputs_ok {outs : List LeafOut} :
    ∀ {i t s : Nat}, checkOutputs i t outs = .ok s →
      s = t + outSum outs ∧
        ∀ o ∈ outs, o.inVTXO ∧ o.refOK ∧ o.opTrue ∧ o.rootOK := by
  induction outs with
  | nil => intro i t s h; simp [checkOutputs] at h; simp [h, outSum]
  | cons o rest ih =>
    intro i t s h
    unfold checkOutputs at h
    split at h; · simp at h
    split at h; · simp at h
    split at h; · simp at h
    split at h; · simp at h
    split at h; · simp at h
    rename_i h1 h2 h3 h4 _
    have ⟨hs, hall⟩ := ih h
    refine ⟨by simp [outSum]; omega, ?_⟩
    intro x hx
    simp at hx
    rcases hx with rfl | hx
    · simp_all
    · exact hall x hx

/--
leafOutputs_sound: an accepted leaf has between 1 and 16 asset outputs, each
anchored in the VTXO, holding the asset, OP_TRUE locked, and committing to
the leaf root, and they hold exactly the expected units.
-/
theorem leafOutputs_sound {outs : List LeafOut} {want : Nat}
    (h : checkLeafOutputs outs want = .ok ()) :
    0 < outs.length ∧ outs.length ≤ maxTransitionInputs ∧
      (∀ o ∈ outs, o.inVTXO ∧ o.refOK ∧ o.opTrue ∧ o.rootOK) ∧
      outSum outs = want := by
  unfold checkLeafOutputs at h
  split at h; · simp at h
  split at h; · simp at h
  split at h
  · simp at h
  · rename_i total hc
    split at h
    · rename_i heq
      have ⟨hs, hall⟩ := checkOutputs_ok hc
      refine ⟨by omega, by omega, hall, by omega⟩
    · simp at h

/-! ## Asset forfeit coverage in a round -/

/-- ForfErr names each rejection site of `validateAssetForfeitConservation`. -/
inductive ForfErr where
  /-- fields: a forfeit sets exactly one of asset ref and amount. -/
  | fields
  | forfeitOverflow
  | boardOverflow
  | outputOverflow
  /-- under: an asset's outputs do not cover its forfeits and boardings. -/
  | under
  deriving DecidableEq, Repr

/-- forfeitStep validates the asset fields and skips plain forfeits. -/
def forfeitStep : Piece → Step ForfErr := fun p =>
  if (p.key == 0) != (p.amount == 0) then .fail .fields
  else if p.key = 0 then .skip
  else .add

/-- boardStep adds an asset boarding whose asset some forfeit carries. -/
def boardStep (forfeits : List Piece) : Piece → Step ForfErr := fun p =>
  if p.key = 0 ∨ p.amount = 0 then .skip
  else if forfeits.any (fun f => f.key == p.key && f.key != 0) then .add
  else .skip

/-- outputStep adds every asset output. -/
def outputStep : Piece → Step ForfErr := fun p =>
  if p.key = 0 ∨ p.amount = 0 then .skip else .add

/-- validateForfeit is `validateAssetForfeitConservation`. -/
def validateForfeit (forfeits boards outputs : List Piece) :
    Except ForfErr Unit :=
  match accum forfeitStep .forfeitOverflow zeroMap forfeits with
  | .error e => .error e
  | .ok forfeited =>
    if forfeits.all (·.key == 0) then .ok ()
    else match accum (boardStep forfeits) .boardOverflow forfeited boards with
      | .error e => .error e
      | .ok required =>
        match accum outputStep .outputOverflow zeroMap outputs with
        | .error e => .error e
        | .ok returned =>
          if forfeits.all (fun f => f.key == 0 || required f.key ≤ returned f.key)
          then .ok ()
          else .error .under

/--
forfeit_covered: in an accepted round every forfeited asset's outputs cover
its forfeited units plus the units boarded for it.
-/
theorem forfeit_covered {fs bs vs : List Piece}
    (h : validateForfeit fs bs vs = .ok ()) :
    ∀ f ∈ fs, f.key ≠ 0 →
      sumAdd forfeitStep f.key fs + sumAdd (boardStep fs) f.key bs ≤
        sumAdd outputStep f.key vs := by
  intro f hf hk
  unfold validateForfeit at h
  split at h
  · simp at h
  · rename_i forfeited hfo
    have ⟨hfo1, _⟩ := accum_ok hfo
    split at h
    · rename_i hall
      simp at hall
      exact absurd (hall f hf) hk
    · split at h
      · simp at h
      · rename_i required hbo
        have ⟨hbo1, _⟩ := accum_ok hbo
        split at h
        · simp at h
        · rename_i returned hvo
          have ⟨hvo1, _⟩ := accum_ok hvo
          split at h
          · rename_i hcov
            simp at hcov
            have := hcov f hf
            simp [hk] at this
            rw [hbo1, hvo1, hfo1] at this
            simpa [zeroMap] using this
          · simp at h

end Assets
