#!/usr/bin/env bash
# Build the Lean Ark channel model, verify its proofs, vectors, and progress
# report, and replay the vectors against the Go state machine.
#
# Set ARKCHANNEL_LEAN_ORACLE=1 to also run the build-tagged differential
# tests that drive the Go state machine and the Lean oracle side by side.

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/../../.." && pwd)"
SCRATCH="$(mktemp -d)"
trap 'rm -rf "${SCRATCH}"' EXIT

cd "${SCRIPT_DIR}"

if ! command -v lake >/dev/null 2>&1; then
    echo "Error: Lake is required. Install elan from https://lean-lang.org/."
    exit 1
fi

lake build
lake env lean Axioms.lean > "${SCRATCH}/axioms.txt"
if ! cmp -s axioms.txt "${SCRATCH}/axioms.txt"; then
    echo "Error: Lean proof axiom dependencies do not match axioms.txt."
    diff -u axioms.txt "${SCRATCH}/axioms.txt" || true
    exit 1
fi

lake exe arkVectors > "${SCRATCH}/vectors.jsonl"
if ! cmp -s vectors.jsonl "${SCRATCH}/vectors.jsonl"; then
    echo "Error: Lean vectors do not match vectors.jsonl."
    diff -u vectors.jsonl "${SCRATCH}/vectors.jsonl" | head -40 || true
    exit 1
fi

lake exe arkVectors progress > "${SCRATCH}/progress.tsv"
if ! cmp -s progress.tsv "${SCRATCH}/progress.tsv"; then
    echo "Error: Lean progress report does not match progress.tsv."
    diff -u progress.tsv "${SCRATCH}/progress.tsv" || true
    exit 1
fi

cd "${REPO_ROOT}"
go test ./arkchannel -count=1 -run '^TestArkChannelLeanVectors$'

if [[ "${ARKCHANNEL_LEAN_ORACLE:-}" == "1" ]]; then
    ARKCHANNEL_LEAN_ORACLE="${SCRIPT_DIR}/.lake/build/bin/arkOracle" \
        go test -tags leanoracle ./arkchannel -count=1 -timeout 30m \
        -run '^TestArkChannelLeanOracle'
fi
