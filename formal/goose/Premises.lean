import GeneratedProof.github_com.lightninglabs.wavelength.lib.tx.oor

/-!
The assumptions the Go proofs make beyond Goose and Perennial's semantics.

`ErrorfSpec` is the only assumption about a library call. Goose translates
`fmt` here as identifiers only, so `fmt.Errorf` has no body in the proofs,
and every theorem that reaches a call takes `ErrorfSpec` as a hypothesis. It
covers the calls the carrier code makes: any format string, with arguments
that are all `int`, `int64` or `btcutil.Amount` values. For those, Go's
`fmt.Errorf` reads its argument slice, gives it back unchanged and returns a
non-nil error. Formatting an integer reads no memory beyond the slice, which
is why the premise is limited to integer arguments: a value whose `String`
or `Error` method dereferences a pointer would need more than the slice.
Nothing is assumed about the message.

The package initialisation predicates are `True`. The carrier functions read
no package variables, so no fact about initialised state is needed.
-/

namespace Perennial
noncomputable section
open Iris Iris.BI Iris.ProgramLogic Iris.Std Iris.ProofMode

variable [GooseExts] [GooseSemantics] [GooseInterp] [go_gctx : GoGlobalContext]
variable {hlc : HasLC} {GF : BundledGFunctors} [hG : HeapGS hlc GF]

instance : IsPkgInit (IProp GF) pkg_id.fmt := define_is_pkg_init iprop(True)
instance : GetIsPkgInitWf (IProp GF) pkg_id.fmt := build_get_is_pkg_init_wf
instance : IsPkgInit (IProp GF) pkg_id.github_com.btcsuite.btcd.btcutil.v2 :=
  define_is_pkg_init iprop(True)
instance : GetIsPkgInitWf (IProp GF) pkg_id.github_com.btcsuite.btcd.btcutil.v2 :=
  build_get_is_pkg_init_wf
instance : IsPkgInit (IProp GF) pkg_id.github_com.lightninglabs.wavelength.lib.tx.oor :=
  define_is_pkg_init iprop(True)
instance : GetIsPkgInitWf (IProp GF) pkg_id.github_com.lightninglabs.wavelength.lib.tx.oor :=
  build_get_is_pkg_init_wf

/-- IntArg holds for an `fmt` argument that is a 64-bit integer boxed as
`int`, `int64` or `btcutil.Amount`. -/
def IntArg (x : GoInterface) : Prop :=
  ∃ v : w64, x = interface.mkOk go.int #v ∨ x = interface.mkOk go.int64 #v ∨
    x = interface.mkOk github_com.btcsuite.btcd.btcutil.v2.Amount.ty #v

omit [GooseSemantics] [GooseInterp] in
@[simp] theorem intArg_int (v : w64) : IntArg (interface.mkOk go.int #v) :=
  ⟨v, Or.inl rfl⟩

omit [GooseSemantics] [GooseInterp] in
@[simp] theorem intArg_int64 (v : w64) : IntArg (interface.mkOk go.int64 #v) :=
  ⟨v, Or.inr (Or.inl rfl)⟩

omit [GooseSemantics] [GooseInterp] in
@[simp] theorem intArg_amount (v : w64) :
    IntArg (interface.mkOk github_com.btcsuite.btcd.btcutil.v2.Amount.ty #v) :=
  ⟨v, Or.inr (Or.inr rfl)⟩

variable [sem : go.Semantics]

/-- ErrorfSpec: `fmt.Errorf(format, args...)` with integer arguments
returns a non-nil error and gives back its argument slice. -/
abbrev ErrorfSpec : Prop :=
  ∀ (format : GoString) (args : GoSlice) (xs : List GoInterface) (dq : DFrac),
    {{ (args ↦*{dq} xs ∗ ⌜∀ x ∈ xs, IntArg x⌝ : IProp GF) }}
      (App (App (Val (@! fmt.Errorf)) (Val #format)) (Val #args))
    {{ (e : GoInterfaceOk), RET #(interface.ok e); args ↦*{dq} xs }}

end

end Perennial
