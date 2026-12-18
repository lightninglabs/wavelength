import ArkChannel

open ArkChannel

/--
main emits the conformance vectors computed by the same definitions the
theorems are about.
-/
def main : IO Unit :=
  vectors.forM IO.println
