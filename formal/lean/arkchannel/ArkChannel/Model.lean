/-
Executable model of the pure Ark channel state machine in
`arkchannel/state.go`.

The model keeps every fact the state machine reads and replaces each
cryptographic payload with a small atom. A payload atom is always valid with
respect to the snapshot it is applied to: the Go bridge builds the concrete
binding, backing, close request, or close authorization for the current
source and request. Mismatches that the state machine checks by equality
(session IDs, channel points, transaction IDs, receipts) are modelled as an
explicit `hit` flag on the event.
-/
namespace ArkChannel

/-- Phase mirrors the persisted `arkchannel.Phase` values 1..13. -/
inductive Phase where
  | requested
  | negotiating
  | backingReady
  | activating
  | active
  | materializing
  | onChain
  | closed
  | cancelling
  | failed
  | coopClosing
  | coopCloseSigned
  | coopClosePublished
  deriving DecidableEq, Repr, Inhabited

namespace Phase

/-- all lists every phase in persisted order. -/
def all : List Phase :=
  [requested, negotiating, backingReady, activating, active, materializing,
    onChain, closed, cancelling, failed, coopClosing, coopCloseSigned,
    coopClosePublished]

/-- toNat is the persisted `uint8` value. -/
def toNat : Phase → Nat
  | requested => 1
  | negotiating => 2
  | backingReady => 3
  | activating => 4
  | active => 5
  | materializing => 6
  | onChain => 7
  | closed => 8
  | cancelling => 9
  | failed => 10
  | coopClosing => 11
  | coopCloseSigned => 12
  | coopClosePublished => 13

/-- ofNat? decodes a persisted value and rejects every unknown value. -/
def ofNat? : Nat → Option Phase
  | 1 => some requested
  | 2 => some negotiating
  | 3 => some backingReady
  | 4 => some activating
  | 5 => some active
  | 6 => some materializing
  | 7 => some onChain
  | 8 => some closed
  | 9 => some cancelling
  | 10 => some failed
  | 11 => some coopClosing
  | 12 => some coopCloseSigned
  | 13 => some coopClosePublished
  | _ => none

/-- name is the durable `Phase.String` value. -/
def name : Phase → String
  | requested => "requested"
  | negotiating => "negotiating"
  | backingReady => "backing_ready"
  | activating => "activating"
  | active => "active"
  | materializing => "materializing"
  | onChain => "on_chain"
  | closed => "closed"
  | cancelling => "cancelling"
  | failed => "failed"
  | coopClosing => "coop_closing"
  | coopCloseSigned => "coop_close_authorized"
  | coopClosePublished => "coop_close_oor_finalized"

/-- isTerminal mirrors `Phase.IsTerminal`. -/
def isTerminal (p : Phase) : Bool :=
  p == closed || p == failed

end Phase

/-- Party mirrors `arkchannel.Party`. The funder is always the client. -/
inductive Party where
  | client
  | hub
  deriving DecidableEq, Repr, Inhabited

/-- Party.other is the remote endpoint. -/
def Party.other : Party → Party
  | .client => .hub
  | .hub => .client

/--
Snap is the abstract durable snapshot. `source`, `backing`, `request`, and
`close` hold payload atoms; `failure` is a reason atom where 0 is the empty
string.
-/
structure Snap where
  phase : Phase
  prep : Bool
  source : Option Nat
  backing : Option Nat
  clientFin : Bool
  hubFin : Bool
  oorFin : Bool
  oorAborted : Bool
  clientRec : Bool
  hubRec : Bool
  conflict : Bool
  published : Bool
  request : Option Nat
  close : Option Nat
  failure : Nat
  deriving DecidableEq, Repr, Inhabited

/-- initial is the snapshot created by `NewState`. -/
def initial : Snap where
  phase := .requested
  prep := false
  source := none
  backing := none
  clientFin := false
  hubFin := false
  oorFin := false
  oorAborted := false
  clientRec := false
  hubRec := false
  conflict := false
  published := false
  request := none
  close := none
  failure := 0

/--
closeHubPayout reports whether a close authorization atom pays the hub. Atom
0 splits the capacity, atom 1 gives the whole capacity to the client.
-/
def closeHubPayout (close : Nat) : Bool :=
  close == 0

/--
Event mirrors every `arkchannel.Event`. Reasons are atoms where 0 is the empty
string. A `hit` flag says whether an equality-checked identifier equals
the one derived from the snapshot.
-/
inductive Event where
  | oorPreparationStarted
  | expirePrePONR (reason : Nat) (absent : Bool)
  | bindVTXO (binding : Nat)
  | fundingFinalized (party : Party)
  | backingSigned (backing : Nat)
  | fundingCanceled
  | oorFinalized (hit : Bool)
  | recoveryPackageInstalled (party : Party)
  | oorAborted (hit : Bool) (reason : Nat)
  | channelActive (hit : Bool)
  | materialize
  | sourceSpent (complete : Bool)
  | sourceExpiring
  | cooperativeCloseObserved (hit : Bool)
  | backingPublished (hit : Bool)
  | backingObserved (hit : Bool)
  | channelClosed
  | requestCooperativeClose (request : Nat)
  | cooperativeCloseSigned (close : Nat)
  | cooperativeCloseReady (hit : Bool)
  | cooperativeClosePublished (hit : Bool)
  | cooperativeCloseFinalized
  | cooperativeCloseAborted
  | fail (reason : Nat)
  deriving DecidableEq, Repr, Inhabited

/-- Action mirrors every `arkchannel.Action` by kind. -/
inductive Action where
  | negotiateFunding
  | commitOOR
  | prepareRecovery
  | abortOOR
  | activateChannel
  | cancelFunding
  | publishChannel
  | forceCloseChannel
  | negotiateCooperativeClose
  | publishCooperativeClose
  | finalizeCooperativeClose
  deriving DecidableEq, Repr, Inhabited

/--
Err names one rejection site in `state.go`. The Go bridge maps every
constructor to the exact error message prefix produced at that site.
-/
inductive Err where
  -- applyEvent rejections.
  | prepPhase
  | receiptMismatch
  | receiptPhase
  | boundOther
  | bindPhase
  | finFundingNoSource
  | finFundingNoBacking
  | finFundingAbandoned
  | backingNoSource
  | backingAbandoned
  | backingOther
  | cancelPhase
  | cancelBeforeAbort
  | oorFinNoSource
  | oorFinSession
  | oorFinAborted
  | oorFinPhase
  | recoveryNotReady
  | recoveryAbandoned
  | spendIncomplete
  | spendNotReady
  | spendPhase
  | expiringNotReady
  | expiringPhase
  | abortNoSource
  | abortSession
  | abortFinalized
  | abortPhase
  | abortReason
  | activePhase
  | activePoint
  | materializePhase
  | publishPhase
  | publishMismatch
  | observeMismatch
  | observeNotReady
  | observePhase
  | closedPhase
  | requestOther
  | requestPhase
  | signedNoRequest
  | signedPhase
  | signedOther
  | coopPublishedMissing
  | coopPublishedMismatch
  | coopFinalizePhase
  | coopObservedMismatch
  | coopObservedPhase
  | coopAbortPhase
  | expiryReason
  | failedOther
  | cancellingOther
  | safetyBoundary
  | failReason
  -- validateSnapshot rejections.
  | vBackingNoSource
  | vFactsNoSource
  | vFinNoBacking
  | vPhaseNeedsBacking
  | vOORFinNoBacking
  | vFinAndAborted
  | vRecoveryNoBacking
  | vConflictNotReady
  | vPublishedPhase
  | vCloseNoRequest
  | vCoopClosingNoRequest
  | vCoopNoClose
  | vPhaseCloseFacts
  | vAbandonedNoReason
  | vReasonNotFailed
  | vRequestedBound
  | vRequestedFacts
  | vNegotiatingUnbound
  | vNegotiatingOOR
  | vBackingReadyOOR
  | vBackingReadyRecovered
  | vUnilateralNotReady
  | vAdvancedNotReady
  | vCancellingNoPrep
  | vFailedCrossed
  | vFailedNotAborted
  | vOnChainUnpublished
  deriving DecidableEq, Repr, Inhabited

/-- Result is the outcome of one state machine function. -/
abbrev Result (α : Type) := Except Err α

/-- backingReady mirrors `backingReady` in `state.go`. -/
def backingReady (s : Snap) : Bool :=
  s.source.isSome && s.backing.isSome && s.clientFin && s.hubFin

/-- recoveryAvailable mirrors `recoveryAvailable`: either party installed. -/
def recoveryAvailable (s : Snap) : Bool :=
  s.clientRec || s.hubRec

/-- recoveryReady mirrors `Snapshot.RecoveryReady`: both parties installed. -/
def recoveryReady (s : Snap) : Bool :=
  s.clientRec && s.hubRec

/-- clearClose mirrors `clearCooperativeClose`. -/
def clearClose (s : Snap) : Snap :=
  { s with request := none, close := none }

/-- unchanged is an idempotent `(false, nil)` return. -/
def unchanged (s : Snap) : Result (Bool × Snap) :=
  .ok (false, s)

/-- changed is a `(true, nil)` return with the mutated snapshot. -/
def changed (s : Snap) : Result (Bool × Snap) :=
  .ok (true, s)

/-- applyOORPreparationStarted mirrors the Go function of the same name. -/
def applyOORPreparationStarted (s : Snap) : Result (Bool × Snap) :=
  if s.prep then unchanged s
  else if s.phase != .requested || s.source.isSome then .error .prepPhase
  else changed { s with prep := true }

/-- applyCloseReceipt mirrors the Go function of the same name. -/
def applyCloseReceipt (s : Snap) (hit : Bool) : Result (Bool × Snap) :=
  if s.close.isNone || !hit then .error .receiptMismatch
  else match s.phase with
    | .coopClosing => changed { s with phase := .coopCloseSigned }
    | .coopCloseSigned | .coopClosePublished | .closed => unchanged s
    | _ => .error .receiptPhase

/-- applyBinding mirrors the Go function of the same name. -/
def applyBinding (s : Snap) (binding : Nat) : Result (Bool × Snap) :=
  match s.source with
  | some bound =>
    if bound == binding then
      if s.prep then unchanged s else changed { s with prep := true }
    else .error .boundOther
  | none =>
    if s.phase != .requested && s.phase != .cancelling then .error .bindPhase
    else
      let s := { s with source := some binding, prep := true }
      if s.phase == .requested then changed { s with phase := .negotiating }
      else changed s

/-- applyFundingFinalized mirrors the Go function of the same name. -/
def applyFundingFinalized (s : Snap) (party : Party) : Result (Bool × Snap) :=
  if s.source.isNone then .error .finFundingNoSource
  else if s.backing.isNone then .error .finFundingNoBacking
  else if s.phase == .cancelling || s.phase == .failed then
    .error .finFundingAbandoned
  else match party with
    | .client =>
      if s.clientFin then unchanged s else changed { s with clientFin := true }
    | .hub =>
      if s.hubFin then unchanged s else changed { s with hubFin := true }

/-- applyBacking mirrors the Go function of the same name. -/
def applyBacking (s : Snap) (backing : Nat) : Result (Bool × Snap) :=
  if s.source.isNone then .error .backingNoSource
  else if s.phase == .cancelling || s.phase == .failed then
    .error .backingAbandoned
  else match s.backing with
    | some recorded =>
      if recorded == backing then unchanged s else .error .backingOther
    | none => changed { s with backing := some backing }

/-- applyFundingCanceled mirrors the inline `FundingCanceled` case. -/
def applyFundingCanceled (s : Snap) : Result (Bool × Snap) :=
  if s.phase == .failed then unchanged s
  else if s.phase != .cancelling then .error .cancelPhase
  else if !s.oorAborted then .error .cancelBeforeAbort
  else changed { s with phase := .failed }

/-- applyOORFinalized mirrors the Go function of the same name. -/
def applyOORFinalized (s : Snap) (hit : Bool) : Result (Bool × Snap) :=
  if s.source.isNone then .error .oorFinNoSource
  else if !hit then .error .oorFinSession
  else if s.oorFin then unchanged s
  else if s.oorAborted then .error .oorFinAborted
  else if s.phase != .backingReady || !backingReady s then
    .error .oorFinPhase
  else changed { s with oorFin := true }

/-- applyRecoveryPackageInstalled mirrors the Go function of the same name. -/
def applyRecoveryPackageInstalled (s : Snap) (party : Party) :
    Result (Bool × Snap) :=
  if s.source.isNone || s.backing.isNone || !backingReady s then
    .error .recoveryNotReady
  else if s.oorAborted || s.phase == .cancelling || s.phase == .failed then
    .error .recoveryAbandoned
  else match party with
    | .client =>
      if s.clientRec then unchanged s else changed { s with clientRec := true }
    | .hub =>
      if s.hubRec then unchanged s else changed { s with hubRec := true }

/-- applySourceSpent mirrors the Go function of the same name. -/
def applySourceSpent (s : Snap) (complete : Bool) : Result (Bool × Snap) :=
  if !complete then .error .spendIncomplete
  else if s.conflict then unchanged s
  else if !recoveryAvailable s || !s.oorFin then .error .spendNotReady
  else
    let s := { s with conflict := true }
    match s.phase with
    | .backingReady | .activating | .active =>
      changed { s with phase := .materializing }
    | .coopClosing | .coopCloseSigned =>
      let s := if s.close.isNone then clearClose s else s
      changed { s with phase := .materializing }
    | .materializing | .onChain | .coopClosePublished | .closed => changed s
    | _ => .error .spendPhase

/-- applySourceExpiring mirrors the Go function of the same name. -/
def applySourceExpiring (s : Snap) : Result (Bool × Snap) :=
  match s.phase with
  | .materializing | .onChain | .coopClosePublished | .closed | .failed =>
    unchanged s
  | .backingReady | .activating | .active | .coopClosing | .coopCloseSigned =>
    if !s.oorFin || !recoveryAvailable s then .error .expiringNotReady
    else
      let s := if s.close.isNone then clearClose s else s
      changed { s with phase := .materializing }
  | _ => .error .expiringPhase

/-- applyOORAborted mirrors the Go function of the same name. -/
def applyOORAborted (s : Snap) (hit : Bool) (reason : Nat) :
    Result (Bool × Snap) :=
  if s.source.isNone then .error .abortNoSource
  else if !hit then .error .abortSession
  else if s.oorFin then .error .abortFinalized
  else if s.oorAborted then unchanged s
  else if s.phase != .negotiating && s.phase != .cancelling &&
      s.phase != .backingReady then .error .abortPhase
  else if s.failure == 0 && reason == 0 then .error .abortReason
  else
    let failure := if s.failure == 0 then reason else s.failure
    changed { s with failure := failure, oorAborted := true,
                     phase := .cancelling }

/--
applyChannelActive mirrors the Go function of the same name. The Go code
dereferences the backing in the listed phases, which every valid snapshot
carries.
-/
def applyChannelActive (s : Snap) (hit : Bool) : Result (Bool × Snap) :=
  let settled := match s.phase with
    | .active | .materializing | .onChain | .coopClosing | .coopCloseSigned
    | .coopClosePublished | .closed => true
    | _ => false
  if settled && hit then unchanged s
  else if s.phase != .activating then .error .activePhase
  else if !hit then .error .activePoint
  else if s.conflict then changed { s with phase := .materializing }
  else changed { s with phase := .active }

/-- applyMaterialize mirrors the inline `Materialize` case. -/
def applyMaterialize (s : Snap) : Result (Bool × Snap) :=
  match s.phase with
  | .materializing | .onChain => unchanged s
  | .active => changed { s with phase := .materializing }
  | .coopClosing =>
    let s := if s.close.isNone then clearClose s else s
    changed { s with phase := .materializing }
  | _ => .error .materializePhase

/-- applyBackingPublished mirrors the Go function of the same name. -/
def applyBackingPublished (s : Snap) (hit : Bool) : Result (Bool × Snap) :=
  if s.phase == .onChain && hit then unchanged s
  else if s.phase != .materializing then .error .publishPhase
  else if !hit then .error .publishMismatch
  else changed { s with published := true, phase := .onChain }

/-- applyBackingObserved mirrors the Go function of the same name. -/
def applyBackingObserved (s : Snap) (hit : Bool) : Result (Bool × Snap) :=
  if s.backing.isNone || !hit then .error .observeMismatch
  else if s.phase == .onChain then unchanged s
  else
    let ok := clearClose { s with published := true, phase := .onChain }
    match s.phase with
    | .backingReady =>
      if !s.oorFin || !recoveryAvailable s then .error .observeNotReady
      else changed ok
    | .activating | .active | .materializing | .coopClosing
    | .coopCloseSigned => changed ok
    | _ => .error .observePhase

/-- applyChannelClosed mirrors the inline `ChannelClosed` case. -/
def applyChannelClosed (s : Snap) : Result (Bool × Snap) :=
  if s.phase == .closed then unchanged s
  else if s.phase != .active && s.phase != .onChain then .error .closedPhase
  else changed (clearClose { s with phase := .closed })

/-- applyCooperativeCloseRequest mirrors the Go function of the same name. -/
def applyCooperativeCloseRequest (s : Snap) (request : Nat) :
    Result (Bool × Snap) :=
  match s.request with
  | some recorded =>
    if recorded == request then unchanged s else .error .requestOther
  | none =>
    if s.phase != .active then .error .requestPhase
    else changed { s with request := some request, phase := .coopClosing }

/-- applyCooperativeCloseSigned mirrors the Go function of the same name. -/
def applyCooperativeCloseSigned (s : Snap) (close : Nat) :
    Result (Bool × Snap) :=
  if s.request.isNone || s.source.isNone then .error .signedNoRequest
  else if s.phase != .coopClosing && s.phase != .coopCloseSigned &&
      s.phase != .coopClosePublished && s.phase != .closed then
    .error .signedPhase
  else match s.close with
    | some recorded =>
      if recorded == close then unchanged s else .error .signedOther
    | none => changed { s with close := some close }

/-- applyCooperativeClosePublished mirrors the Go function of the same name. -/
def applyCooperativeClosePublished (s : Snap) (hit : Bool) :
    Result (Bool × Snap) :=
  if s.close.isNone then .error .coopPublishedMissing
  else if !hit then .error .coopPublishedMismatch
  else match s.phase with
    | .materializing | .onChain | .coopClosePublished | .closed => unchanged s
    | .coopCloseSigned => changed { s with phase := .coopClosePublished }
    | _ => .error .coopFinalizePhase

/-- applyCooperativeCloseObserved mirrors the Go function of the same name. -/
def applyCooperativeCloseObserved (s : Snap) (hit : Bool) :
    Result (Bool × Snap) :=
  if s.close.isNone || !hit then .error .coopObservedMismatch
  else match s.phase with
    | .coopClosePublished | .closed => unchanged s
    | .materializing | .onChain =>
      changed { s with published := false, phase := .coopClosePublished }
    | _ => .error .coopObservedPhase

/-- applyCooperativeCloseFinalized mirrors the Go function of the same name. -/
def applyCooperativeCloseFinalized (s : Snap) : Result (Bool × Snap) :=
  if s.close.isNone ||
      (s.phase != .coopClosePublished && s.phase != .closed) then
    .error .coopFinalizePhase
  else if s.phase == .closed then unchanged s
  else changed { s with phase := .closed }

/-- applyCooperativeCloseAborted mirrors the Go function of the same name. -/
def applyCooperativeCloseAborted (s : Snap) : Result (Bool × Snap) :=
  if s.phase == .active && s.request.isNone then unchanged s
  else if s.phase != .coopClosing || s.close.isSome then
    .error .coopAbortPhase
  else changed { s with request := none, phase := .active }

/--
applyFailure mirrors the Go function of the same name, including the refusal
after the safety boundary: only Requested and Negotiating can be abandoned.
-/
def applyFailure (s : Snap) (reason : Nat) : Result (Bool × Snap) :=
  if s.phase == .failed then
    if s.failure == reason then unchanged s else .error .failedOther
  else if s.phase == .cancelling then
    if s.failure == reason then unchanged s else .error .cancellingOther
  else if s.phase != .requested && s.phase != .negotiating then
    .error .safetyBoundary
  else if reason == 0 then .error .failReason
  else if s.source.isNone && !s.prep then
    changed { s with failure := reason, phase := .failed }
  else changed { s with failure := reason, phase := .cancelling }

/-- applyPrePONRExpiry mirrors the Go function of the same name. -/
def applyPrePONRExpiry (s : Snap) (reason : Nat) (absent : Bool) :
    Result (Bool × Snap) :=
  if reason == 0 then .error .expiryReason
  else if absent then
    if s.source.isSome ||
        (s.phase != .requested && s.phase != .cancelling) then unchanged s
    else
      let failure := if s.failure == 0 then reason else s.failure
      changed { s with failure := failure, phase := .failed }
  else if s.phase != .requested && s.phase != .negotiating then unchanged s
  else applyFailure s reason

/-- applyEvent mirrors `applyEvent` in `state.go`. -/
def applyEvent (s : Snap) : Event → Result (Bool × Snap)
  | .oorPreparationStarted => applyOORPreparationStarted s
  | .expirePrePONR reason absent => applyPrePONRExpiry s reason absent
  | .bindVTXO binding => applyBinding s binding
  | .fundingFinalized party => applyFundingFinalized s party
  | .backingSigned backing => applyBacking s backing
  | .fundingCanceled => applyFundingCanceled s
  | .oorFinalized hit => applyOORFinalized s hit
  | .recoveryPackageInstalled party => applyRecoveryPackageInstalled s party
  | .oorAborted hit reason => applyOORAborted s hit reason
  | .channelActive hit => applyChannelActive s hit
  | .materialize => applyMaterialize s
  | .sourceSpent complete => applySourceSpent s complete
  | .sourceExpiring => applySourceExpiring s
  | .cooperativeCloseObserved hit => applyCooperativeCloseObserved s hit
  | .backingPublished hit => applyBackingPublished s hit
  | .backingObserved hit => applyBackingObserved s hit
  | .channelClosed => applyChannelClosed s
  | .requestCooperativeClose request => applyCooperativeCloseRequest s request
  | .cooperativeCloseSigned close => applyCooperativeCloseSigned s close
  | .cooperativeCloseReady hit => applyCloseReceipt s hit
  | .cooperativeClosePublished hit =>
    applyCooperativeClosePublished s hit
  | .cooperativeCloseFinalized => applyCooperativeCloseFinalized s
  | .cooperativeCloseAborted => applyCooperativeCloseAborted s
  | .fail reason => applyFailure s reason

/-- requiresBacking lists the phases `validateSnapshot` binds to backing. -/
def requiresBacking : Phase → Bool
  | .backingReady | .activating | .active | .materializing | .onChain
  | .coopClosing | .coopCloseSigned | .coopClosePublished | .closed => true
  | _ => false

/--
firstFailure returns the error of the first check whose condition holds. Every
validation site in `validateSnapshot` is one ordered `(condition, error)` pair,
so the reported error class is the one Go reports first.
-/
def firstFailure : List (Bool × Err) → Result Unit
  | [] => .ok ()
  | (bad, err) :: rest => if bad then .error err else firstFailure rest

/-- closeChecks mirrors `validateCooperativeCloseSnapshot`. -/
def closeChecks (s : Snap) : List (Bool × Err) :=
  (s.close.isSome && (s.source.isNone || s.request.isNone),
    .vCloseNoRequest) ::
  match s.phase with
  | .materializing | .onChain | .closed => []
  | .coopClosing => [(s.request.isNone, .vCoopClosingNoRequest)]
  | .coopCloseSigned | .coopClosePublished => [(s.close.isNone, .vCoopNoClose)]
  | _ => [(s.request.isSome, .vPhaseCloseFacts)]

/-- advancedReady is the recovery requirement for advanced phases. -/
def advancedReady (s : Snap) : Bool :=
  if s.phase == .closed && s.published then recoveryAvailable s
  else recoveryReady s

/-- phaseChecks mirrors the per-phase switch in `validateSnapshot`. -/
def phaseChecks (s : Snap) : List (Bool × Err) :=
  match s.phase with
  | .requested =>
    [(s.source.isSome, .vRequestedBound),
     (s.backing.isSome || s.clientFin || s.hubFin || s.oorFin ||
       s.oorAborted || s.clientRec || s.hubRec || s.conflict || s.published,
       .vRequestedFacts)]
  | .negotiating =>
    [(s.source.isNone, .vNegotiatingUnbound),
     (s.oorFin || s.oorAborted || s.clientRec || s.hubRec || s.conflict,
       .vNegotiatingOOR)]
  | .backingReady =>
    [(s.oorAborted || s.conflict, .vBackingReadyOOR),
     (s.oorFin && recoveryReady s, .vBackingReadyRecovered)]
  | .materializing | .onChain =>
    [(!s.oorFin || s.oorAborted || !recoveryAvailable s,
      .vUnilateralNotReady)]
  | .activating | .active | .closed | .coopClosing | .coopCloseSigned
  | .coopClosePublished =>
    [(!s.oorFin || s.oorAborted || !advancedReady s, .vAdvancedNotReady)]
  | .cancelling =>
    [(s.source.isNone && !s.prep, .vCancellingNoPrep),
     (s.oorFin || s.published, .vFailedCrossed)]
  | .failed =>
    [(s.oorFin || s.published, .vFailedCrossed),
     (s.source.isSome && !s.oorAborted, .vFailedNotAborted)]

/--
checks lists every `validateSnapshot` condition in Go order, after terms,
binding, backing, and close payload validation, which the atom abstraction
makes valid by construction.
-/
def checks (s : Snap) : List (Bool × Err) :=
  [(s.backing.isSome && s.source.isNone, .vBackingNoSource),
   (s.source.isNone && (s.backing.isSome || s.clientFin || s.hubFin ||
      s.oorFin || s.oorAborted || s.clientRec || s.hubRec || s.conflict),
    .vFactsNoSource),
   (s.backing.isNone && (s.clientFin || s.hubFin), .vFinNoBacking),
   (requiresBacking s.phase && !backingReady s, .vPhaseNeedsBacking),
   (s.oorFin && !backingReady s, .vOORFinNoBacking),
   (s.oorFin && s.oorAborted, .vFinAndAborted),
   ((s.clientRec || s.hubRec) && !backingReady s, .vRecoveryNoBacking),
   (s.conflict && (!recoveryAvailable s || !s.oorFin), .vConflictNotReady),
   (s.published && s.phase != .onChain && s.phase != .closed,
    .vPublishedPhase)] ++
  closeChecks s ++
  [((s.phase == .cancelling || s.phase == .failed) && s.failure == 0,
    .vAbandonedNoReason),
   (s.phase != .cancelling && s.phase != .failed && s.failure != 0,
    .vReasonNotFailed)] ++
  phaseChecks s ++
  [(s.phase == .onChain && !s.published, .vOnChainUnpublished)]

/-- validate mirrors `validateSnapshot`. -/
def validate (s : Snap) : Result Unit :=
  firstFailure (checks s)

/-- isValid is the Boolean form of `validate`. -/
def isValid (s : Snap) : Bool :=
  match validate s with
  | .ok () => true
  | .error _ => false

/-- pendingActionOf is the phase switch of `PendingAction`. -/
def pendingActionOf (s : Snap) : Option Action :=
  match s.phase with
  | .negotiating => some .negotiateFunding
  | .backingReady => some (if s.oorFin then .prepareRecovery else .commitOOR)
  | .activating => some .activateChannel
  | .cancelling =>
    if s.source.isNone then none
    else if !s.oorAborted then some .abortOOR
    else some .cancelFunding
  | .materializing => some .publishChannel
  | .onChain => if s.conflict then some .forceCloseChannel else none
  | .coopClosing => some .negotiateCooperativeClose
  | .coopCloseSigned => some .publishCooperativeClose
  | .coopClosePublished => some .finalizeCooperativeClose
  | .closed =>
    if s.close.isSome && s.conflict then some .publishCooperativeClose
    else none
  | _ => none

/-- pendingAction mirrors `PendingAction`, which validates first. -/
def pendingAction (s : Snap) : Result (Option Action) :=
  match validate s with
  | .error e => .error e
  | .ok () => .ok (pendingActionOf s)

/-- advancePhase is the phase derivation at the top of `advance`. -/
def advancePhase (s : Snap) : Snap :=
  let s :=
    if s.phase == .negotiating && backingReady s then
      { s with phase := .backingReady }
    else s
  if s.phase == .backingReady && s.oorFin && recoveryReady s then
    { s with phase := .activating }
  else s

/-- advance mirrors `advance` in `state.go`. -/
def advance (s : Snap) : Result (Snap × Option Action) :=
  let s := advancePhase s
  match pendingAction s with
  | .error e => .error e
  | .ok action => .ok (s, action)

/--
keepsAction is the event-class exception in `ProcessEvent`: these events emit
their action even when the phase did not move.
-/
def keepsAction : Event → Bool
  | .sourceSpent _ | .oorFinalized _ | .oorAborted _ _ => true
  | _ => false

/--
step mirrors `channelState.ProcessEvent`. An unchanged event replays the
pending action of the (validated) snapshot. A changed event advances and then
suppresses the action when the phase did not move, unless the event is
SourceSpent, OORFinalized, or OORAborted, or the event bound a source while
the channel was cancelling.
-/
def step (s : Snap) (e : Event) : Result (Snap × Option Action) :=
  match applyEvent s e with
  | .error err => .error err
  | .ok (false, next) =>
    match pendingAction next with
    | .error err => .error err
    | .ok action => .ok (next, action)
  | .ok (true, next) =>
    match advance next with
    | .error err => .error err
    | .ok (next', action) =>
      let boundForAbort :=
        s.source.isNone && next'.source.isSome && next'.phase == .cancelling
      if next'.phase == s.phase && !keepsAction e && !boundForAbort then
        .ok (next', none)
      else .ok (next', action)

/-- Origin mirrors `eventOrigin`. -/
inductive Origin where
  | local
  | peer
  deriving DecidableEq, Repr, Inhabited

/-- actor is the party whose evidence the event carries. -/
def actor (localParty : Party) : Origin → Party
  | .local => localParty
  | .peer => localParty.other

/--
authorize mirrors `Service.authorizeEvent`. The funder is always the client,
which `Terms.Validate` enforces.
-/
def authorize (localParty : Party) (origin : Origin) (s : Snap) :
    Event → Bool
  | .oorPreparationStarted | .bindVTXO _ | .backingSigned _
  | .oorFinalized _ | .oorAborted _ _ =>
    actor localParty origin == .client
  | .fundingFinalized party | .recoveryPackageInstalled party =>
    actor localParty origin == party
  | .cooperativeClosePublished _ =>
    match origin with
    | .local =>
      !(localParty == .hub &&
        (match s.close with
         | none => true
         | some close => !closeHubPayout close))
    | .peer =>
      (match s.close with
       | none => false
       | some close => !closeHubPayout close) &&
        actor localParty origin == .client
  | .requestCooperativeClose _ | .cooperativeCloseReady _
  | .cooperativeCloseAborted =>
    actor localParty origin == .client
  | _ => origin == .local

/--
coordinatorPersists mirrors the `snapshotsEqual` check in `Coordinator.apply`:
an accepted event writes a new revision only when the snapshot changed.
-/
def coordinatorPersists (s : Snap) (e : Event) : Bool :=
  match step s e with
  | .ok (next, _) => next != s
  | .error _ => false

end ArkChannel
