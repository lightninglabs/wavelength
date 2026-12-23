// Package leanvectors loads the conformance vectors that the Lean model in
// formal/lean/assets emits and checks a package's replay of them against its
// exact list of known divergences.
//
// Each Go package that owns a modelled function replays the vector kinds for
// that function. A vector's expected result comes from the Lean model, which
// is either a transcription of the Go function or, where the two are meant to
// differ, the intended rule. A replay that disagrees is a divergence, and the
// set of divergences must equal the package's known list exactly, so a fixed
// gap fails the test just like a new one.
package leanvectors

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"testing"

	"github.com/stretchr/testify/require"
)

// Vector is one conformance vector.
type Vector struct {
	// ID is the stable vector name, `<kind>/<index or name>`.
	ID string `json:"id"`

	// Kind names the modelled function the vector exercises.
	Kind string `json:"kind"`

	// Raw is the full JSON object, for the owning package to decode.
	Raw json.RawMessage `json:"-"`
}

// Result is the expected outcome of a vector: exactly one of OK and Err is
// set.
type Result struct {
	// OK is the accepted value, in the shape the vector kind defines.
	OK json.RawMessage `json:"ok"`

	// Err is the rejection class, which the owning package maps to the
	// error its Go function returns.
	Err *string `json:"err"`
}

// Path returns the location of the emitted vector file.
func Path() string {
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		panic("leanvectors: cannot locate source file")
	}

	return filepath.Join(
		filepath.Dir(file),
		"..", "..", "formal", "lean", "assets", "vectors.jsonl",
	)
}

// Load reads every vector whose kind is one of kinds, in file order, and
// fails the test if any requested kind has no vectors.
func Load(t testing.TB, kinds ...string) []Vector {
	t.Helper()

	want := make(map[string]int, len(kinds))
	for _, kind := range kinds {
		want[kind] = 0
	}

	contents, err := os.ReadFile(Path())
	require.NoError(t, err)

	var vectors []Vector
	for line := range bytes.Lines(contents) {
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}

		var vector Vector
		require.NoError(t, json.Unmarshal(line, &vector))
		if _, ok := want[vector.Kind]; !ok {
			continue
		}
		want[vector.Kind]++
		vector.Raw = append(json.RawMessage(nil), line...)
		vectors = append(vectors, vector)
	}

	for kind, count := range want {
		require.Positivef(t, count, "no Lean vectors of kind %q", kind)
	}

	return vectors
}

// Decode unmarshals the vector into dst and fails the test on error.
func (v Vector) Decode(t testing.TB, dst any) {
	t.Helper()

	require.NoErrorf(t, json.Unmarshal(v.Raw, dst), "decode %s", v.ID)
}

// Divergence is a known disagreement between a replay and the model.
type Divergence struct {
	// Diff is the exact difference the replay reports for the vector, so a
	// change in production behaviour shows up even when the vector still
	// disagrees.
	Diff string

	// Reason explains the gap in production terms.
	Reason string
}

// CheckDivergences requires the observed divergences, keyed by vector ID
// with the replay's difference, to equal the known list exactly: no new
// divergence, none vanished, and each known one reporting exactly its
// recorded difference.
func CheckDivergences(t testing.TB, observed map[string]string,
	known map[string]Divergence) {

	t.Helper()

	var unexpected, vanished, changed []string
	for id, diff := range observed {
		want, ok := known[id]
		switch {
		case !ok:
			unexpected = append(unexpected, id+": "+diff)

		case diff != want.Diff:
			changed = append(
				changed, fmt.Sprintf("%s: got %q, recorded %q",
					id, diff, want.Diff),
			)
		}
	}
	for id := range known {
		if _, ok := observed[id]; !ok {
			vanished = append(vanished, id)
		}
	}
	sort.Strings(unexpected)
	sort.Strings(vanished)
	sort.Strings(changed)

	require.Empty(t, unexpected, "new divergences from the Lean model")
	require.Empty(t, vanished, "known divergences no longer reproduce")
	require.Empty(t, changed, "known divergences changed behaviour")
}
