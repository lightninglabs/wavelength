/-
Minimal JSON rendering for the conformance vectors. Every string the model
renders is a plain ASCII identifier, so no escaping is needed.
-/
namespace Assets

/-- jstr renders a string literal. -/
def jstr (s : String) : String := "\"" ++ s ++ "\""

/-- jint renders an integer. -/
def jint (i : Int) : String := toString i

/-- jnat renders a natural number. -/
def jnat (n : Nat) : String := toString n

/-- jbool renders a boolean. -/
def jbool (b : Bool) : String := if b then "true" else "false"

/-- jarr renders an array of rendered values. -/
def jarr (xs : List String) : String := "[" ++ ",".intercalate xs ++ "]"

/-- jobj renders an object from rendered values. -/
def jobj (kvs : List (String × String)) : String :=
  "{" ++ ",".intercalate (kvs.map fun (k, v) => jstr k ++ ":" ++ v) ++ "}"

/-- jerr renders a rejection by its class name. -/
def jerr (name : String) : String := jobj [("err", jstr name)]

/-- jok renders an accepted result. -/
def jok (v : String) : String := jobj [("ok", v)]

/--
numbered tags each rendered vector body with a stable ID built from its kind
and position, so a Go divergence list can name it.
-/
def numbered (kind : String) (bodies : List (List (String × String))) :
    List String :=
  (List.range bodies.length).zip bodies |>.map fun (i, kvs) =>
    jobj ([("id", jstr s!"{kind}/{i}"), ("kind", jstr kind)] ++ kvs)

/-- named renders one vector with a hand-picked ID. -/
def named (kind name : String) (kvs : List (String × String)) : String :=
  jobj ([("id", jstr s!"{kind}/{name}"), ("kind", jstr kind)] ++ kvs)

end Assets
