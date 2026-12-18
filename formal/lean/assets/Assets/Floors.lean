import Assets.Carrier

/-
Carrier floors and the direct-deposit boarding split.

Transcribes `lib/types/boarding.go` (`MinVTXOAmountFloor`,
`EffectiveAssetCarrierFloor`) and `waved/asset_deposits.go`
(`boardingAmounts`). Terms come from the operator's `GetInfo` answer, which
`operatorTermsFromResponse` copies without bounding the dust limit, the VTXO
minimum, or the operator fee. The model takes every amount in
`[0, MaxSatoshi]`, where no Go `int64` operation wraps.
-/
set_option linter.deprecated false

namespace Assets

/-- Terms is the slice of `types.OperatorTerms` the floors read. -/
structure Terms where
  /-- dust is `DustLimit`. -/
  dust : Int
  /-- minVTXO is `MinVTXOAmount`. -/
  minVTXO : Int
  /-- assetFloor is `AssetCarrierFloor`. -/
  assetFloor : Int
  /-- minOperatorFee is `MinOperatorFee`. -/
  minOperatorFee : Int
  deriving DecidableEq, Repr

/-- taprootDust is `taprootDustFloorSat`, the P2TR dust threshold. -/
def taprootDust : Int := 330

/-- minVTXOAmountFloor is `MinVTXOAmountFloor`. -/
def minVTXOAmountFloor (t : Terms) : Int :=
  if t.minVTXO < t.dust then t.dust else t.minVTXO

/-- effectiveAssetCarrierFloor is `EffectiveAssetCarrierFloor`. -/
def effectiveAssetCarrierFloor (t : Terms) : Int :=
  if t.assetFloor > 0 then max t.assetFloor taprootDust
  else if minVTXOAmountFloor t > 0 then max (minVTXOAmountFloor t) taprootDust
  else 0

/--
boardingAmounts is `boardingAmounts`: the asset VTXO's satoshis and the
optional Bitcoin change VTXO, or `none` when the operator advertises no
positive carrier floor or the deposit cannot pay the floor and the fee.
-/
def boardingAmounts (t : Terms) (value roundFee : Int) : Option (Int × Int) :=
  let floor := effectiveAssetCarrierFloor t
  let fee := max roundFee t.minOperatorFee
  if floor ≤ 0 then none
  else if value < floor + fee then none
  else if value - fee ≥ floor + minVTXOAmountFloor t then
    some (floor, value - fee - floor)
  else some (value - fee, 0)

/-- minFloor_spec: the VTXO floor is the larger of the minimum and dust. -/
theorem minFloor_spec (t : Terms) :
    minVTXOAmountFloor t = max t.minVTXO t.dust := by
  unfold minVTXOAmountFloor
  split <;> omega

/--
effectiveFloor_zero_or_dust: the effective asset carrier floor is either zero
(nothing advertised) or at least the P2TR dust threshold.
-/
theorem effectiveFloor_zero_or_dust (t : Terms) :
    effectiveAssetCarrierFloor t = 0 ∨ taprootDust ≤ effectiveAssetCarrierFloor t := by
  unfold effectiveAssetCarrierFloor
  split
  · right; omega
  · split
    · right; omega
    · left; rfl

/--
effectiveFloor_zero_iff: the floor is zero exactly when the operator
advertises no positive asset floor, VTXO minimum, or dust limit.
-/
theorem effectiveFloor_zero_iff (t : Terms) :
    effectiveAssetCarrierFloor t = 0 ↔
      t.assetFloor ≤ 0 ∧ t.minVTXO ≤ 0 ∧ t.dust ≤ 0 := by
  have := minFloor_spec t
  unfold effectiveAssetCarrierFloor taprootDust
  split
  · omega
  · split <;> omega

/--
boarding_split: an accepted split pays exactly the deposit less the fee,
gives the asset VTXO at least the floor, and creates Bitcoin change only
when it reaches the VTXO floor, in which case the asset VTXO gets exactly
the floor.
-/
theorem boarding_split {t : Terms} {value roundFee a c : Int}
    (h : boardingAmounts t value roundFee = some (a, c)) :
    a + c = value - max roundFee t.minOperatorFee ∧
      effectiveAssetCarrierFloor t ≤ a ∧
      (c = 0 ∨ (minVTXOAmountFloor t ≤ c ∧ a = effectiveAssetCarrierFloor t)) := by
  unfold boardingAmounts at h
  simp only at h
  split at h
  · simp at h
  · split at h
    · simp at h
    · split at h
      · simp at h
        obtain ⟨rfl, rfl⟩ := h
        omega
      · simp at h
        obtain ⟨rfl, rfl⟩ := h
        omega

/--
boarding_complete: with a positive carrier floor, a deposit that covers the
floor and the fee always boards.
-/
theorem boarding_complete {t : Terms} {value roundFee : Int}
    (hf : 0 < effectiveAssetCarrierFloor t)
    (h : effectiveAssetCarrierFloor t + max roundFee t.minOperatorFee ≤ value) :
    (boardingAmounts t value roundFee).isSome := by
  unfold boardingAmounts
  simp only
  rw [if_neg (by omega), if_neg (by omega)]
  split <;> rfl

/--
DustCarrier is the intended property that every boarded asset VTXO carries
at least the P2TR dust threshold.
-/
def DustCarrier : Prop :=
  ∀ t value roundFee a c, 0 ≤ t.dust → 0 ≤ t.minVTXO → 0 ≤ t.assetFloor →
    0 ≤ t.minOperatorFee → 0 ≤ roundFee →
    boardingAmounts t value roundFee = some (a, c) → taprootDust ≤ a

/-- zeroTerms advertises no dust limit, VTXO minimum, asset floor, or fee. -/
def zeroTerms : Terms := ⟨0, 0, 0, 0⟩

/--
zeroFloor_refused: with zero terms a 1,010-satoshi deposit and a 1,000-satoshi
fee no longer board; before the fix they boarded a zero-satoshi asset VTXO
and 10 satoshis of change.
-/
theorem zeroFloor_refused : boardingAmounts zeroTerms 1010 1000 = none := by
  decide

/--
dustCarrier_holds: `DustCarrier` holds. A positive effective floor is at
least the dust threshold, and a zero floor fails closed.
-/
theorem dustCarrier_holds : DustCarrier := by
  intro t value roundFee a c _ _ _ _ _ h
  have := (boarding_split h).2.1
  have hf : effectiveAssetCarrierFloor t ≠ 0 := by
    intro h0
    simp [boardingAmounts, h0] at h
  rcases effectiveFloor_zero_or_dust t with h0 | h0
  · exact absurd h0 hf
  · omega

/--
boardingIntended is the split the intended property admits: it fails closed
on a zero effective floor, as the asset out-of-round path does with its
`outputFloor <= 0` check, and otherwise equals `boardingAmounts`.
-/
def boardingIntended (t : Terms) (value roundFee : Int) : Option (Int × Int) :=
  if effectiveAssetCarrierFloor t = 0 then none
  else boardingAmounts t value roundFee

/-- boardingIntended_dust: the intended split satisfies `DustCarrier`. -/
theorem boardingIntended_dust {t : Terms} {value roundFee a c : Int}
    (h : boardingIntended t value roundFee = some (a, c)) : taprootDust ≤ a := by
  unfold boardingIntended at h
  split at h
  · simp at h
  · rename_i hz
    have := (boarding_split h).2.1
    rcases effectiveFloor_zero_or_dust t with h0 | h0 <;> omega

/--
boardingIntended_eq: the intended split is the production split, so the
`boarding` vectors, which carry the intended split, pin production.
-/
theorem boardingIntended_eq (t : Terms) (value roundFee : Int) :
    boardingIntended t value roundFee = boardingAmounts t value roundFee := by
  unfold boardingIntended
  split
  · rename_i h0
    simp [boardingAmounts, h0]
  · rfl

end Assets
