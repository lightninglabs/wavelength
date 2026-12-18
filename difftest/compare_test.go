//go:build walletdiff

package difftest

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

// result is one side's answer in canonical form: the response as JSON with
// sorted keys and every field present, or the gRPC status code of the error.
// Error messages are not compared, since the two implementations word them
// differently; they are kept for the report.
type result struct {
	Resp any    `json:"resp,omitempty"`
	Code string `json:"code,omitempty"`
	Msg  string `json:"msg,omitempty"`
}

// canon converts a response and error into a result.
func canon(t *testing.T, msg proto.Message, err error) result {
	t.Helper()

	if err != nil {
		st := status.Convert(err)

		return result{Code: st.Code().String(), Msg: st.Message()}
	}

	raw, err := protojson.MarshalOptions{
		UseProtoNames:   true,
		EmitUnpopulated: true,
	}.Marshal(msg)
	require.NoError(t, err)

	// Round trip through a generic value so every comparison and report
	// sees the same key order.
	var v any
	require.NoError(t, json.Unmarshal(raw, &v))

	return result{Resp: v}
}

// same reports whether two results compare equal: equal codes for errors,
// equal canonical JSON otherwise.
func same(a, b result) bool {
	if a.Code != "" || b.Code != "" {
		return a.Code == b.Code
	}

	return jsonEqual(a.Resp, b.Resp)
}

// jsonEqual compares two generic JSON values.
func jsonEqual(a, b any) bool {
	ja, errA := json.Marshal(a)
	jb, errB := json.Marshal(b)

	return errA == nil && errB == nil && string(ja) == string(jb)
}

// clone deep-copies a generic JSON value so a normalizer cannot change the
// raw result kept for the report.
func clone(v any) any {
	raw, err := json.Marshal(v)
	if err != nil {
		return v
	}
	var out any
	if err := json.Unmarshal(raw, &out); err != nil {
		return v
	}

	return out
}

// normalizer rewrites both sides of one operation before they are compared
// again. It exists for differences that are intended and harmless, and its
// reason is written to the report every time it is needed.
type normalizer struct {
	name   string
	reason string

	// ops limits the normalizer to these operations. Empty means all.
	ops []string

	// apply rewrites a canonical response in place and returns the new
	// value.
	apply func(v any) any
}

// waiver accepts a remaining difference between the two sides of one
// operation. It must say why the difference is acceptable.
type waiver struct {
	name   string
	reason string
	ops    []string

	// match reports whether the waiver covers this difference.
	match func(oldR, newR result) bool
}

// covers reports whether an op list includes op.
func covers(ops []string, op string) bool {
	if len(ops) == 0 {
		return true
	}
	for _, o := range ops {
		if o == op {
			return true
		}
	}

	return false
}

// divergence is one difference between the two sides, explained or not.
type divergence struct {
	Scenario string   `json:"scenario"`
	Config   string   `json:"config"`
	Step     string   `json:"step"`
	Op       string   `json:"op"`
	Kind     string   `json:"kind"`
	Reasons  []string `json:"reasons,omitempty"`
	Old      result   `json:"old"`
	New      result   `json:"new"`
}

// Divergence kinds.
const (
	kindNormalized  = "normalized"
	kindWaived      = "waived"
	kindUnexplained = "unexplained"
)

// report collects every divergence of a run and writes divergences.json.
type report struct {
	mu   sync.Mutex
	path string
	divs []divergence
}

// newReport writes its file into dir when the test ends, pass or fail.
func newReport(t *testing.T, dir string) *report {
	t.Helper()

	r := &report{path: filepath.Join(dir, "divergences.json")}
	t.Cleanup(func() {
		if err := r.write(); err != nil {
			t.Logf("write %s: %v", r.path, err)
		}
	})

	return r
}

// add records a divergence.
func (r *report) add(d divergence) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.divs = append(r.divs, d)
}

// write saves the report.
func (r *report) write() error {
	r.mu.Lock()
	defer r.mu.Unlock()

	divs := r.divs
	if divs == nil {
		divs = []divergence{}
	}
	raw, err := json.MarshalIndent(divs, "", "  ")
	if err != nil {
		return err
	}

	return os.WriteFile(r.path, raw, 0o600)
}

// judge compares two results. It returns the divergence kind, or "" when
// the results are equal outright, and the reasons that explained it.
func judge(op string, oldR, newR result, norms []normalizer,
	waivers []waiver) (string, []string) {

	if same(oldR, newR) {
		return "", nil
	}

	// Normalizers apply only to successful responses on both sides.
	// Waivers then see the normalized answers.
	var reasons []string
	normOld, normNew := oldR, newR
	if oldR.Code == "" && newR.Code == "" {
		o, n := clone(oldR.Resp), clone(newR.Resp)
		for _, nz := range norms {
			if !covers(nz.ops, op) {
				continue
			}
			o2, n2 := nz.apply(o), nz.apply(n)
			if !jsonEqual(o2, o) || !jsonEqual(n2, n) {
				reasons = append(
					reasons, nz.name+": "+nz.reason,
				)
			}
			o, n = o2, n2
		}
		if jsonEqual(o, n) {
			return kindNormalized, reasons
		}
		normOld.Resp, normNew.Resp = o, n
	}

	for _, w := range waivers {
		if covers(w.ops, op) && w.match(normOld, normNew) {
			return kindWaived, append(
				reasons, w.name+": "+w.reason,
			)
		}
	}

	return kindUnexplained, reasons
}
