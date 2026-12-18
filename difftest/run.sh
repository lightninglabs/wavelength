#!/usr/bin/env bash
# Build waved at two revisions and run the wallet differential tests.
#
#   OLD_REF=<rev> NEW_REF=<rev> OUT=/tmp/walletdiff ./difftest/run.sh \
#       -run TestWalletDiffBasic
#
# OLD_REF defaults to 2b8fa80a (the last main before the managed wallet),
# NEW_REF to HEAD. Extra arguments go to `go test`.
set -euo pipefail

repo=$(git rev-parse --show-toplevel)
old_ref=${OLD_REF:-2b8fa80a}
new_ref=${NEW_REF:-HEAD}
out=${OUT:-$(mktemp -d -t walletdiff)}
mkdir -p "$out/bin"

build() {
	local ref=$1 bin=$2 tree
	tree=$(mktemp -d -t walletdiff-src)
	git -C "$repo" worktree add --detach --quiet "$tree" "$ref"
	(cd "$tree" && go build -o "$bin" ./cmd/waved)
	git -C "$repo" worktree remove --force "$tree"
}

build "$old_ref" "$out/bin/waved-old"
build "$new_ref" "$out/bin/waved-new"

cd "$repo"
WAVED_OLD="$out/bin/waved-old" WAVED_NEW="$out/bin/waved-new" \
	go test -tags walletdiff -count=1 -v -timeout 90m ./difftest/ \
	"$@" -args -walletdiff.out="$out"

echo "Divergence reports are under $out/*/divergences.json"
