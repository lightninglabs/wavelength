import ArkChannel

open ArkChannel

/--
answer evaluates one oracle query. `step <snap> <event>` returns the step
vector and `pending <snap>` returns the pending action result.
-/
def answer (line : String) : String :=
  match line.splitOn "\t" with
  | ["step", snap, event] =>
    match decodeSnap snap, decodeEvent event with
    | some s, some e => stepVector s e
    | _, _ => "{\"error\":\"bad step query\"}"
  | ["pending", snap] =>
    match decodeSnap snap with
    | some s => pendingVector s
    | none => "{\"error\":\"bad pending query\"}"
  | _ => "{\"error\":\"unknown query\"}"

/--
main answers one tab-separated query per input line until end of input, so
a differential test can drive the executable model as a long-lived process.
-/
partial def main : IO Unit := do
  let stdin ← IO.getStdin
  let stdout ← IO.getStdout
  let rec loop : IO Unit := do
    let line ← stdin.getLine
    if line.isEmpty then return
    stdout.putStrLn (answer line.trimAsciiEnd.toString)
    stdout.flush
    loop
  loop
