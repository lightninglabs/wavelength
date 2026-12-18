//go:build leanoracle

package arkchannel

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"pgregory.net/rapid"
)

// leanOracleEnv overrides the path of the Lean oracle executable.
const leanOracleEnv = "ARKCHANNEL_LEAN_ORACLE"

// leanOracleDefault is where `lake build` places the oracle executable.
var leanOracleDefault = filepath.Join(
	"..", "formal", "lean", "arkchannel", ".lake", "build", "bin",
	"arkOracle",
)

// leanOracle drives the Lean model as one long-lived process that answers a
// query per line, so each comparison costs a pipe round trip rather than a
// process start.
type leanOracle struct {
	in  io.WriteCloser
	out *bufio.Reader
}

// startLeanOracle starts the oracle, or skips the test when it has not been
// built.
func startLeanOracle(t *testing.T) *leanOracle {
	t.Helper()

	// An explicitly configured oracle must exist, so a mistyped path
	// cannot turn the differential tests into silent skips.
	path := os.Getenv(leanOracleEnv)
	if path != "" {
		_, err := os.Stat(path)
		require.NoError(t, err, "%s does not name the oracle",
			leanOracleEnv)
	}
	if path == "" {
		path = leanOracleDefault
	}
	if _, err := os.Stat(path); err != nil {
		t.Skipf("Lean oracle %s not built: run lake build in "+
			"formal/lean/arkchannel", path)
	}

	cmd := exec.Command(path)
	in, err := cmd.StdinPipe()
	require.NoError(t, err)
	out, err := cmd.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	t.Cleanup(func() {
		_ = in.Close()
		_ = cmd.Wait()
	})

	return &leanOracle{in: in, out: bufio.NewReader(out)}
}

// query sends one tab-separated query and decodes the vector it returns.
func (o *leanOracle) query(t testing.TB, fields ...string) leanVector {
	t.Helper()

	_, err := fmt.Fprintln(o.in, strings.Join(fields, "\t"))
	require.NoError(t, err)
	line, err := o.out.ReadBytes('\n')
	require.NoError(t, err)

	var vector leanVector
	require.NoError(t, json.Unmarshal(line, &vector), string(line))
	require.NotEmpty(t, vector.Kind, string(line))

	return vector
}

// leanDomain lists the event encodings and the valid snapshot encodings,
// taken from the checked-in vectors so the Go side never hard-codes the
// model's domain.
func leanDomain(t *testing.T) ([]string, []string) {
	t.Helper()

	var events, valid []string
	seen := make(map[string]bool)
	for _, vector := range readLeanVectors(t) {
		switch vector.Kind {
		case "step":
			if !seen[vector.Event] {
				seen[vector.Event] = true
				events = append(events, vector.Event)
			}

		case "pending":
			if vector.Result.Err == "" {
				valid = append(valid, vector.Snap)
			}
		}
	}
	require.NotEmpty(t, events)
	require.NotEmpty(t, valid)

	return events, valid
}

// compareOracleStep compares one transition between the oracle and Go and
// returns the oracle's vector.
func compareOracleStep(t testing.TB, oracle *leanOracle,
	fixture *leanFixture, snap, event string) (leanVector, []string) {

	t.Helper()

	vector := oracle.query(t, "step", snap, event)
	pre, err := parseLeanSnap(snap)
	require.NoError(t, err)

	return vector, compareLeanStep(vector, fixture.runStep(t, pre, event))
}

// TestArkChannelLeanOracleExhaustive compares every event from every valid
// snapshot of the model's domain, which the checked-in vectors cover only
// along the canonical reachable graph.
func TestArkChannelLeanOracleExhaustive(t *testing.T) {
	oracle := startLeanOracle(t)
	fixture := newLeanFixture(t)
	events, valid := leanDomain(t)

	var failures []string
	for _, snap := range valid {
		for _, event := range events {
			_, diffs := compareOracleStep(
				t, oracle, fixture, snap, event,
			)
			if len(diffs) > 0 {
				failures = append(failures, fmt.Sprintf(
					"%s %s: %s", snap, event,
					strings.Join(diffs, "; "),
				))
			}
		}
	}
	require.Empty(t, failures)
}

// TestArkChannelLeanOracleSequences drives random event sequences from a new
// channel through both the Go state machine and the Lean model. At every
// visited snapshot it compares all events, and it prefers accepted events so
// sequences reach deep phases instead of stalling on rejections.
func TestArkChannelLeanOracleSequences(t *testing.T) {
	oracle := startLeanOracle(t)
	fixture := newLeanFixture(t)
	events, _ := leanDomain(t)

	// Infrastructure failures (oracle I/O, fixtures) use the outer test;
	// rapid only draws inputs and reports model disagreements.
	rapid.Check(t, func(rt *rapid.T) {
		snap := "requested/000000000/-/-/-/-/0"
		steps := rapid.IntRange(1, 40).Draw(rt, "steps")
		trace := []string{snap}
		for range steps {
			var accepted []string
			nexts := make(map[string]string)
			for _, event := range events {
				vector, diffs := compareOracleStep(
					t, oracle, fixture, snap, event,
				)
				if len(diffs) > 0 {
					rt.Fatalf("trace %v, event %s: %s",
						trace, event,
						strings.Join(diffs, "; "))
				}
				if vector.Step.Err == "" {
					accepted = append(accepted, event)
					nexts[event] = vector.Step.Next
				}
			}

			event := rapid.SampledFrom(events).Draw(rt, "event")
			preferAccepted := rapid.IntRange(0, 9).Draw(
				rt, "preferAccepted",
			) < 8
			if preferAccepted && len(accepted) > 0 {
				event = rapid.SampledFrom(accepted).Draw(
					rt, "acceptedEvent",
				)
			}
			trace = append(trace, event)
			if next, ok := nexts[event]; ok {
				snap = next
			}
		}
	})
}

// TestArkChannelLeanOracleValidation compares PendingAction and
// validateSnapshot on arbitrary abstract snapshots, most of which are
// invalid, so every rejection order is checked against the model.
func TestArkChannelLeanOracleValidation(t *testing.T) {
	oracle := startLeanOracle(t)
	fixture := newLeanFixture(t)

	phases := make([]string, 0, PhaseCoopClosePublished)
	for phase := PhaseRequested; phase <= PhaseCoopClosePublished; phase++ {
		phases = append(phases, phase.String())
	}
	atoms := []string{"-", "0", "1"}

	rapid.Check(t, func(rt *rapid.T) {
		var flags strings.Builder
		for i := range 9 {
			if rapid.Bool().Draw(rt, fmt.Sprintf("flag%d", i)) {
				flags.WriteByte('1')
			} else {
				flags.WriteByte('0')
			}
		}
		snap := strings.Join([]string{
			rapid.SampledFrom(phases).Draw(rt, "phase"),
			flags.String(),
			rapid.SampledFrom(atoms).Draw(rt, "source"),
			rapid.SampledFrom(atoms).Draw(rt, "backing"),
			rapid.SampledFrom(atoms).Draw(rt, "request"),
			rapid.SampledFrom(atoms).Draw(rt, "close"),
			rapid.SampledFrom([]string{"0", "1", "2"}).Draw(
				rt, "failure",
			),
		}, "/")

		vector := oracle.query(t, "pending", snap)
		if diffs := fixture.replayLeanPending(vector); len(diffs) > 0 {
			rt.Fatalf("%s: %s", snap, strings.Join(diffs, "; "))
		}
	})
}
