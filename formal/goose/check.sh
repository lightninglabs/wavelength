#!/bin/sh
# Replay the Goose translation of the carrier planner, then check the Go
# proofs and the axiom audit against a pinned Perennial checkout.
#
# Usage: check.sh PERENNIAL [--update]
#
# With --update the committed snapshots are replaced by the fresh
# translation before the proofs are checked. Use it after a change to a
# translated Go package, then review the snapshot diff.
set -eu
root=$(CDPATH='' cd -- "$(dirname -- "$0")/../.." && pwd)
here="$root/formal/goose"
assets="$root/formal/lean/assets"
perennial=$(CDPATH='' cd -- "${1:?supply the pinned Perennial checkout}" && pwd)
rev=4b18a8f4bb14e57a2eec31007f881afa45711f2e
update=${2:-}

cd "$perennial"
if [ "$(git rev-parse HEAD)" != "$rev" ] || ! git diff --quiet HEAD -- .; then
	echo "Expected Perennial at $rev with unchanged tracked files." >&2
	exit 1
fi
cmp lean-toolchain "$assets/lean-toolchain"

out=$(mktemp -d)
trap 'rm -rf "$out"' EXIT
go build -o "$out/" ./goose/cmd/goose ./goose/cmd/proofgen
lake build Perennial.Golang.Theory Perennial.Proof.ProofPrelude
export LEAN_PATH="$out:$(lake env printenv LEAN_PATH)"

# The fmt and btcutil translations hold only the names the carrier code
# uses, so each local root keeps them apart from Perennial's own models.
#
# The waved translation is not compared or committed. Goose declares every
# top-level name of a package it reads, so a snapshot of waved would change
# with any unrelated edit there. It is compiled from this run's output
# instead, so the proof still runs against the current source.
waved=github_com/lightninglabs/wavelength/waved
translate() {
	(cd "$root" && "$out/$1" -out "$out/$2" -configdir "$here/Code" \
		-dir "$root" -lean-root fmt= \
		-lean-root github.com/btcsuite/btcd/btcutil/v2= \
		-lean-root github.com/lightninglabs/wavelength= \
		fmt github.com/btcsuite/btcd/btcutil/v2 ./lib/tx/oor ${3:-})
	if [ "$update" = --update ]; then
		find "$here/$2" -name '*.lean' -delete
		(cd "$out/$2" && find . -name '*.lean' ! -path "./$waved.lean" |
			cpio -pdm "$here/$2" 2>/dev/null)
	fi
	diff -r -x '*.toml' -x waved.lean "$here/$2" "$out/$2"
}
translate goose Code ./waved
translate proofgen GeneratedProof

mkdir -p "$out/Assets"
for name in Carrier CarrierTheorems; do
	lean -DwarningAsError=true --root="$assets" \
		-o "$out/Assets/$name.olean" "$assets/Assets/$name.lean"
done

# Generated modules declare the types Goose leaves untranslated with
# sorry, so they build without warningAsError. Audit.lean checks that no
# proof below depends on them.
generated() {
	lean --root="$1" -o "$out/$2.olean" "$1/$2.lean" |
		grep -v 'declaration uses .sorry.' || true
	test -f "$out/$2.olean"
}
for pkg in fmt github_com/btcsuite/btcd/btcutil/v2 \
	github_com/lightninglabs/wavelength/lib/tx/oor; do
	generated "$here" "Code/$pkg"
done
generated "$out" "Code/$waved"
for pkg in fmt github_com/btcsuite/btcd/btcutil/v2 \
	github_com/lightninglabs/wavelength/lib/tx/oor; do
	generated "$here" "GeneratedProof/$pkg"
done

for name in Arith Spec Premises Carrier Lease Transfer Audit; do
	lean -DwarningAsError=true --root="$here" \
		-o "$out/$name.olean" "$here/$name.lean"
done
echo "Verified the translation, the Go proofs and the axiom audit."
