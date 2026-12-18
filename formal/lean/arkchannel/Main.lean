import ArkChannel

open ArkChannel

/--
main emits the conformance vectors, or with `progress` the dead-end report,
computed by the same definitions the theorems are about.
-/
def main (args : List String) : IO Unit := do
  match args with
  | ["progress"] => progressReport.forM IO.println
  | [] => vectors.forM IO.println
  | _ => throw (IO.userError "usage: arkVectors [progress]")
