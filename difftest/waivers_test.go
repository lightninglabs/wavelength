//go:build walletdiff

package difftest

import (
	"fmt"
	"strconv"
)

// defaultNormalizers lists the harmless differences that are rewritten away
// before two answers are compared again. Each one is reported every time it
// is needed.
func defaultNormalizers() []normalizer {
	return []normalizer{{
		name: "receive-time",
		reason: "an unmined transaction's timestamp and a selected " +
			"output's receive_time are the wall-clock time the " +
			"daemon first saw it; the harness publishes to the " +
			"two daemons seconds apart, so only presence is " +
			"compared",
		ops: []string{"GetTransactions", "FundTransaction(0,0.3BTC)",
			"FundTransaction(1,0.1BTC,nochange)"},
		apply: func(v any) any {
			m, ok := v.(map[string]any)
			if !ok {
				return v
			}
			for _, tx := range list(m["unmined_transactions"]) {
				markPresent(tx, "timestamp")
			}
			for _, out := range list(m["selected_outputs"]) {
				markPresent(out, "receive_time")
			}

			return m
		},
	}}
}

// defaultWaivers lists the intended behavior changes between the two
// versions.
func defaultWaivers() []waiver {
	return []waiver{{
		name: "duplicate-import-code",
		reason: "importing a key the wallet already has returns " +
			"AlreadyExists instead of Unknown; the import is " +
			"still refused",
		ops:   []string{"ImportPrivateKey(imported,dup)"},
		match: codePair("Unknown", "AlreadyExists"),
	}, {
		name: "coin-order",
		reason: "both sides select coins greedily in the order " +
			"their wallet lists unspent outputs and stop once " +
			"the target is covered; the managed wallet lists " +
			"them in a different order, so with several coins " +
			"the selections can differ. The RPC never promised " +
			"an order; each selection is checked to be valid " +
			"on its own",
		ops: []string{"FundTransaction(0,0.6BTC)",
			"FundTransaction(0,0.3BTC)",
			"FundTransaction(1,0.1BTC,nochange)"},
		match: func(oldR, newR result) bool {
			return validSelection(oldR) && validSelection(newR) &&
				sameField(oldR, newR, "change_pk_script")
		},
	}, {
		name: "fixed-public-passphrase",
		reason: "waved always opens the wallet with the built-in " +
			"public passphrase, so new refuses to change it " +
			"(FailedPrecondition); old accepted the change and " +
			"left a wallet waved could no longer open",
		ops: []string{"ChangePassphrase(pub)",
			"ChangePassphrase(pub,back)",
			"ChangePassphrase(pub,wrong)"},
		match: func(oldR, newR result) bool {
			return newR.Code == "FailedPrecondition" &&
				(oldR.Code == "" ||
					oldR.Code == "InvalidArgument")
		},
	}}
}

// codePair matches one exact pair of status codes.
func codePair(oldCode, newCode string) func(oldR, newR result) bool {
	return func(oldR, newR result) bool {
		return oldR.Code == oldCode && newR.Code == newCode
	}
}

// list returns v as a JSON array, or nil.
func list(v any) []any {
	l, _ := v.([]any)

	return l
}

// markPresent replaces a non-zero field of a JSON object with a marker, so
// that only its presence is compared.
func markPresent(v any, field string) {
	m, ok := v.(map[string]any)
	if !ok {
		return
	}
	if x, ok := m[field]; ok && x != "0" && x != float64(0) && x != nil {
		m[field] = "present"
	}
}

// validSelection reports whether a FundTransaction answer selected distinct,
// positive outputs that add up to its total. Whether the total covers the
// target is checked when the scenario spends the old selection: buildSpend
// and the following SignTransaction and PublishTransaction must succeed.
func validSelection(r result) bool {
	m, ok := r.Resp.(map[string]any)
	if !ok {
		return false
	}
	outs := list(m["selected_outputs"])
	if len(outs) == 0 {
		return false
	}

	seen := make(map[string]bool)
	var sum int64
	for _, o := range outs {
		om, ok := o.(map[string]any)
		if !ok {
			return false
		}
		key := fmt.Sprint(om["transaction_hash"], ":",
			om["output_index"])
		if seen[key] {
			return false
		}
		seen[key] = true

		amt, err := strconv.ParseInt(fmt.Sprint(om["amount"]), 10, 64)
		if err != nil || amt <= 0 {
			return false
		}
		sum += amt
	}

	total, err := strconv.ParseInt(fmt.Sprint(m["total_amount"]), 10, 64)

	return err == nil && total == sum
}

// sameField reports whether two successful answers agree on one field.
func sameField(a, b result, field string) bool {
	am, okA := a.Resp.(map[string]any)
	bm, okB := b.Resp.(map[string]any)

	return okA && okB && jsonEqual(am[field], bm[field])
}
