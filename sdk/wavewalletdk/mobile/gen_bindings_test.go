//go:build !js && !windows

package mobile

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// fakeGomobile records each bind invocation and emits a single-slice
// xcframework matching gomobile's on-disk layout for that target.
const fakeGomobile = `#!/bin/sh
set -eu
target=""
out=""
tags=""
for arg in "$@"; do
  case "$arg" in
    -target=*) target="${arg#-target=}" ;;
    -tags=*) tags="${arg#-tags=}" ;;
  esac
done
prev=""
for arg in "$@"; do
  if [ "$prev" = "-o" ]; then
    out="$arg"
  fi
  prev="$arg"
done
printf 'gomobile:%s:%s\n' "$target" "$tags" >> "$TEST_LOG"
case "$target" in
  ios/arm64) slice="ios-arm64" ;;
  iossimulator/arm64) slice="ios-arm64-simulator" ;;
  iossimulator/amd64) slice="ios-x86_64-simulator" ;;
  *) echo "unexpected target: $target" >&2; exit 1 ;;
esac
fw="$out/$slice/Wavewalletdk.framework"
mkdir -p "$fw/Headers" "$fw/Modules"
printf '%s\n' "$target" > "$fw/Wavewalletdk"
printf 'header\n' > "$fw/Headers/Wavewalletdk.h"
printf 'module\n' > "$fw/Modules/module.modulemap"
printf 'plist\n' > "$fw/Info.plist"
`

// fakeXcrun implements the lipo -create call used to combine simulator slices.
const fakeXcrun = `#!/bin/sh
set -eu
if [ "$1" != "lipo" ] || [ "$2" != "-create" ]; then
  echo "unexpected xcrun args: $*" >&2
  exit 1
fi
shift 2
inputs=""
out=""
while [ "$#" -gt 0 ]; do
  if [ "$1" = "-output" ]; then
    out="$2"
    shift 2
  else
    inputs="$inputs $1"
    shift
  fi
done
rm -f "$out"
for f in $inputs; do
  cat "$f" >> "$out"
done
printf 'lipo:%s\n' "$(tr '\n' '+' < "$out")" >> "$TEST_LOG"
`

// fakeXcodebuild implements -create-xcframework and copies each input
// framework into the output bundle so the test can inspect the final layout.
const fakeXcodebuild = `#!/bin/sh
set -eu
if [ "$1" != "-create-xcframework" ]; then
  echo "unexpected xcodebuild args: $*" >&2
  exit 1
fi
shift
out=""
idx=0
frameworks=""
while [ "$#" -gt 0 ]; do
  case "$1" in
    -framework)
      frameworks="$frameworks $2"
      shift 2
      ;;
    -output)
      out="$2"
      shift 2
      ;;
    *)
      echo "unexpected xcodebuild flag: $1" >&2
      exit 1
      ;;
  esac
done
if [ -e "$out" ]; then
  echo "output already exists: $out" >&2
  exit 1
fi
mkdir -p "$out"
for fw in $frameworks; do
  idx=$((idx + 1))
  mkdir -p "$out/slice-$idx"
  cp -R "$fw" "$out/slice-$idx/Wavewalletdk.framework"
done
printf 'xcodebuild:%d\n' "$idx" >> "$TEST_LOG"
`

// TestGenBindingsIOSBuildsSlicesSequentially exercises gen_bindings.sh's iOS
// path without invoking real Xcode or Go compilers, verifying sequential
// single-target gomobile builds, simulator lipo merging, stale output cleanup,
// and temporary directory cleanup.
func TestGenBindingsIOSBuildsSlicesSequentially(t *testing.T) {
	root := t.TempDir()
	binDir := filepath.Join(root, "bin")
	buildDir := filepath.Join(root, "build")
	tmpDir := filepath.Join(root, "tmp")
	logFile := filepath.Join(root, "calls.log")

	for _, dir := range []string{binDir, tmpDir} {
		err := os.MkdirAll(dir, 0o700)
		if err != nil {
			t.Fatal(err)
		}
	}

	writeExecutable(t, filepath.Join(binDir, "gomobile"), fakeGomobile)
	writeExecutable(t, filepath.Join(binDir, "xcrun"), fakeXcrun)
	writeExecutable(t, filepath.Join(binDir, "xcodebuild"), fakeXcodebuild)

	// Pre-populate a stale output bundle to ensure build_ios removes it
	// before calling xcodebuild -create-xcframework.
	staleXcf := filepath.Join(buildDir, "ios", "Wavewalletdk.xcframework")
	err := os.MkdirAll(staleXcf, 0o700)
	if err != nil {
		t.Fatal(err)
	}

	scriptPath, err := filepath.Abs("gen_bindings.sh")
	if err != nil {
		t.Fatal(err)
	}

	cmd := exec.CommandContext(t.Context(), "bash", scriptPath, "ios")
	cmd.Env = append(
		os.Environ(), "PATH="+binDir+":"+os.Getenv("PATH"),
		"BUILD_DIR="+buildDir, "TMPDIR="+tmpDir, "TEST_LOG="+logFile,
	)

	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("gen_bindings.sh ios failed: %v\n%s", err, output)
	}

	rawLog, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatal(err)
	}
	gotCalls := strings.Split(strings.TrimSpace(string(rawLog)), "\n")
	wantCalls := []string{
		"gomobile:ios/arm64:mobile wavewalletrpc swapruntime",
		"gomobile:iossimulator/arm64:mobile wavewalletrpc swapruntime",
		"gomobile:iossimulator/amd64:mobile wavewalletrpc swapruntime",
		"lipo:iossimulator/arm64+iossimulator/amd64+",
		"xcodebuild:2",
	}
	if !slices.Equal(gotCalls, wantCalls) {
		t.Fatalf("unexpected tool calls:\ngot:  %v\nwant: %v", gotCalls,
			wantCalls)
	}

	// Verify both final slices carry the expected binaries and headers.
	deviceBin, err := os.ReadFile(
		filepath.Join(
			staleXcf, "slice-1", "Wavewalletdk.framework",
			"Wavewalletdk",
		),
	)
	if err != nil {
		t.Fatal(err)
	}
	if string(deviceBin) != "ios/arm64\n" {
		t.Fatalf("unexpected device binary: %q", string(deviceBin))
	}

	simBin, err := os.ReadFile(
		filepath.Join(
			staleXcf, "slice-2", "Wavewalletdk.framework",
			"Wavewalletdk",
		),
	)
	if err != nil {
		t.Fatal(err)
	}
	wantSim := "iossimulator/arm64\niossimulator/amd64\n"
	if string(simBin) != wantSim {
		t.Fatalf("unexpected simulator binary: got %q, want %q",
			string(simBin), wantSim)
	}

	// Verify the temporary workspace created inside TMPDIR was cleaned up.
	leftover, err := os.ReadDir(tmpDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(leftover) != 0 {
		t.Fatalf("temporary work dir not cleaned up: %v", leftover)
	}
}

// writeExecutable writes a fake tool script with executable permissions.
func writeExecutable(t *testing.T, path, content string) {
	t.Helper()

	err := os.WriteFile(path, []byte(content), 0o700)
	if err != nil {
		t.Fatal(err)
	}
}
