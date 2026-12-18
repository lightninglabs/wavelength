/-
Carrier planning for an operator-funded asset out-of-round transfer.

Transcribes `lib/tx/oor/carrier.go` (`RequiredCarrierLeaseSat`,
`PlanAssetCarriers`) and `waved/asset_oor.go` (`requiredAssetOORLeaseSat`).
Satoshi amounts are `Int`. Go's `btcutil.Amount` is an `int64`, and every
input the Go code accepts is first checked to lie in `(0, MaxSatoshi]`, with
every sum guarded against exceeding `MaxSatoshi`, so on the domain where all
inputs lie in `[-MaxSatoshi, MaxSatoshi]` no Go operation wraps and `Int`
arithmetic is exact. The leaf count is a Go `int`, also modelled as `Int`.
-/
namespace Assets

/-- maxSat is `btcutil.MaxSatoshi`. -/
def maxSat : Int := 2100000000000000

/-- CarrierErr names each rejection site in carrier planning. -/
inductive CarrierErr where
  /-- leafCount: the new asset leaf count is not positive. -/
  | leafCount
  /-- floorRange: the output floor is outside `(0, MaxSatoshi]`. -/
  | floorRange
  /-- floorOverflow: the floor sum would exceed `MaxSatoshi`. -/
  | floorOverflow
  /-- noInputs: the transfer spends no asset input carrier. -/
  | noInputs
  /-- leaseRange: the lease value is outside `(0, MaxSatoshi]`. -/
  | leaseRange
  /-- leaseBelowFloors: the lease cannot fund every new leaf. -/
  | leaseBelowFloors
  /-- inputInvalid: input `i` has a carrier outside `(0, MaxSatoshi]`. -/
  | inputInvalid (i : Nat)
  /-- reclaimedOverflow: the summed input carriers exceed `MaxSatoshi`. -/
  | reclaimedOverflow
  /-- changeOverflow: the float change would exceed `MaxSatoshi`. -/
  | changeOverflow
  /-- changeBelowFloor: the float change is below the output floor. -/
  | changeBelowFloor
  /-- requiredOverflow: the client's lease request would overflow. -/
  | requiredOverflow
  deriving DecidableEq, Repr

/--
requiredCarrierLeaseSat is `RequiredCarrierLeaseSat`: the float value that
funds `n` new leaves at `floor` each.
-/
def requiredCarrierLeaseSat (n floor : Int) : Except CarrierErr Int :=
  if n ≤ 0 then .error .leafCount
  else if floor ≤ 0 ∨ floor > maxSat then .error .floorRange
  else if floor > maxSat / n then .error .floorOverflow
  else .ok (floor * n)

/--
sumCarriers is the input loop shared by `PlanAssetCarriers` and
`requiredAssetOORLeaseSat`: each carrier must lie in `(0, MaxSatoshi]` and the
running sum may not exceed `MaxSatoshi`. `i` is the index of the head.
-/
def sumCarriers : Nat → Int → List Int → Except CarrierErr Int
  | _, acc, [] => .ok acc
  | i, acc, a :: rest =>
    if a ≤ 0 ∨ a > maxSat then .error (.inputInvalid i)
    else if a > maxSat - acc then .error .reclaimedOverflow
    else sumCarriers (i + 1) (acc + a) rest

/-- PlanReq is `CarrierPlanRequest`. -/
structure PlanReq where
  /-- inputs are the spent asset carriers. -/
  inputs : List Int
  /-- n is `NewAssetLeafCount`. -/
  n : Int
  /-- floor is `OutputFloor`. -/
  floor : Int
  /-- lease is `LeaseValue`. -/
  lease : Int
  deriving DecidableEq, Repr

/-- Plan is `CarrierPlan`. -/
structure Plan where
  /-- leaf is `NewAssetLeafCarrier`. -/
  leaf : Int
  /-- total is `NewAssetLeafTotal`. -/
  total : Int
  /-- reclaimed is `ReclaimedCarriers`. -/
  reclaimed : Int
  /-- change is `OperatorChange`. -/
  change : Int
  deriving DecidableEq, Repr

/-- planAssetCarriers is `PlanAssetCarriers`, check for check. -/
def planAssetCarriers (r : PlanReq) : Except CarrierErr Plan :=
  if r.inputs = [] then .error .noInputs
  else if r.lease ≤ 0 ∨ r.lease > maxSat then .error .leaseRange
  else match requiredCarrierLeaseSat r.n r.floor with
    | .error e => .error e
    | .ok floors =>
      if r.lease < floors then .error .leaseBelowFloors
      else match sumCarriers 0 0 r.inputs with
        | .error e => .error e
        | .ok reclaimed =>
          if reclaimed > maxSat - (r.lease - floors) then
            .error .changeOverflow
          else if r.lease - floors + reclaimed < r.floor then
            .error .changeBelowFloor
          else .ok ⟨r.floor, floors, reclaimed,
            r.lease - floors + reclaimed⟩

/--
requiredAssetOORLeaseSat is the client's lease request: the floors, topped up
so the float change still reaches the floor when the reclaimed carriers are
below it.
-/
def requiredAssetOORLeaseSat (cs : List Int) (n floor : Int) :
    Except CarrierErr Int :=
  match requiredCarrierLeaseSat n floor with
  | .error e => .error e
  | .ok floors =>
    match sumCarriers 0 0 cs with
    | .error e => .error e
    | .ok reclaimed =>
      if reclaimed ≥ floor then .ok floors
      else if floor - reclaimed > maxSat - floors then
        .error .requiredOverflow
      else .ok (floors + (floor - reclaimed))

/-- intSum is the sum of a list of carriers. -/
def intSum : List Int → Int
  | [] => 0
  | a :: rest => a + intSum rest

/-- validCarriers holds when every carrier lies in `(0, MaxSatoshi]`. -/
def validCarriers (cs : List Int) : Prop :=
  ∀ a ∈ cs, 0 < a ∧ a ≤ maxSat

/--
senderDelta is the sender's Bitcoin change: it gives up every input carrier
and, on a partial send (two new leaves), receives the asset change leaf.
-/
def senderDelta (r : PlanReq) (p : Plan) : Int :=
  -intSum r.inputs + (r.n - 1) * p.leaf

/-- recipientDelta is the recipient's Bitcoin gain: one leaf carrier. -/
def recipientDelta (p : Plan) : Int := p.leaf

/-- floatDelta is the operator float's Bitcoin change across the transfer. -/
def floatDelta (r : PlanReq) (p : Plan) : Int := p.change - r.lease

end Assets
