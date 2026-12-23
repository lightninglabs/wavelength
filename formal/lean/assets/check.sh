#!/usr/bin/env bash
# Build the Lean asset model, verify its proofs and vectors, and replay the
# vectors against the Go functions they model.

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/../../.." && pwd)"
SCRATCH="$(mktemp -d)"
trap 'rm -rf "${SCRATCH}"' EXIT

# GO_PACKAGES lists every package with a TestLeanAssetVectors replay.
GO_PACKAGES=(
    ./lib/tx/oor
    ./lib/tree
    ./lib/types
    ./round
    ./tapassets
    ./vtxo
    ./waved
)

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

lake exe assetVectors > "${SCRATCH}/vectors.jsonl"
if ! cmp -s vectors.jsonl "${SCRATCH}/vectors.jsonl"; then
    echo "Error: Lean vectors do not match vectors.jsonl."
    diff -u vectors.jsonl "${SCRATCH}/vectors.jsonl" | head -40 || true
    exit 1
fi

# Every vector kind needs a replay that loads it, or its vectors check
# nothing. The loaded kinds are the string arguments of leanvectors.Load.
loaded="$(
    for pkg in "${GO_PACKAGES[@]}"; do
        perl -0ne 'while (/leanvectors\.Load\(\s*t,([^)]*)\)/g) {
            print "$1\n" }' "${REPO_ROOT}/${pkg}/lean_asset_vectors_test.go"
    done | grep -oE '"[a-z_]+"' | tr -d '"' | sort -u
)"
for kind in $(sed -n 's/.*"kind":"\([^"]*\)".*/\1/p' vectors.jsonl | sort -u); do
    if ! grep -qx "${kind}" <<<"${loaded}"; then
        echo "Error: no Go replay loads vector kind ${kind}."
        exit 1
    fi
done

cd "${REPO_ROOT}"
go test "${GO_PACKAGES[@]}" -count=1 -run '^TestLeanAssetVectors$' \
    2>&1 | tee "${SCRATCH}/go-test.txt"
if grep -qE 'no tests to run|no test files' "${SCRATCH}/go-test.txt"; then
    echo "Error: a package listed in GO_PACKAGES has no TestLeanAssetVectors."
    exit 1
fi
