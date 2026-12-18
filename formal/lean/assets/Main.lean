import Assets

open Assets

/--
main emits the conformance vectors, one JSON object per line, computed by the
same definitions the theorems are about.
-/
def main : IO Unit :=
  (carrierVectors ++ conservationVectors ++ treeVectors ++ vtxoVectors).forM IO.println
