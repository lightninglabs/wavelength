//go:build walletdiff

package difftest

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// defaultNormalizers lists the harmless differences that are rewritten away
// before two answers are compared again. Each one is reported every time it
// is needed.
func defaultNormalizers() []normalizer {
	return append(streamNormalizers(), normalizer{
		name: "receive-time",
		reason: "an unmined transaction's timestamp and a selected " +
			"output's receive_time are the wall-clock time the " +
			"daemon first saw it; the harness publishes to the " +
			"two daemons seconds apart, so only presence is " +
			"compared",
		ops: []string{"GetTransactions", "FundTransaction",
			"FundTransaction(0,0.3BTC)",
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
	})
}

// streamNormalizers rewrite the notification log both sides collect.
func streamNormalizers() []normalizer {
	ops := []string{"Notifications"}

	return []normalizer{{
		name: "stream-blocks",
		reason: "old announces each block once with all its wallet " +
			"transactions; new, on the managed wallet's per-" +
			"transaction events, announces a block once empty " +
			"from its tip subscription and again once per " +
			"wallet transaction, in either order. Old also " +
			"re-announces every block from genesis during an " +
			"import rescan. Attaches are merged per block and " +
			"empty blocks dropped; detaches stay in order",
		ops:   ops,
		apply: mergeBlockAttaches,
	}, {
		name: "account-counts",
		reason: "old's account notifications carry the external " +
			"key count from before each derivation and none " +
			"for internal derivations; new's carry the counts " +
			"after it, which match Accounts on both sides. " +
			"Only the account numbers and names announced are " +
			"compared",
		ops:   ops,
		apply: accountNames,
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
		ops: []string{"FundTransaction", "FundTransaction(0,0.6BTC)",
			"FundTransaction(0,0.3BTC)",
			"FundTransaction(1,0.1BTC,nochange)"},
		match: func(oldR, newR result) bool {
			return validSelection(oldR) && validSelection(newR) &&
				sameField(oldR, newR, "change_pk_script")
		},
	}, {
		name: "stream-gaps",
		reason: "old's spentness stream ignored the account filter, " +
			"announcing other accounts' outputs, never " +
			"announced a spend, and announced an output once; " +
			"new announces account 0's outputs, their spends, " +
			"and an output again each time its transaction " +
			"confirms. Old also left out transactions a reorg " +
			"returned to the mempool, which new announces as " +
			"unmined, as the proto describes, and announced " +
			"nothing when only a change address was derived. " +
			"One gap is new's: it cannot detach a block mined " +
			"before the subscription, because it never " +
			"announced it, so a reorg of that block reaches " +
			"the client only as the replacement attach. An " +
			"import rescan on new also announces the wallet's " +
			"earlier transactions again in the blocks it " +
			"revisits; old announced only the imported key's. " +
			"Accepted when new attached every block and " +
			"transaction old did, new's detaches are a " +
			"subsequence of old's, the error logs agree, new " +
			"announced every account old did, new announced " +
			"spentness whenever old did, every output new " +
			"calls unspent old announced too or belongs to a " +
			"transaction new announced in the same window, and " +
			"new's unmined set contains old's",
		ops: []string{"Notifications"},
		match: func(oldR, newR result) bool {
			return streamGaps(oldR, newR)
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

// mergeBlockAttaches rewrites a notification log's chain events: attaches
// of one block merge into its first position with the union of their
// transactions, attaches that carry no wallet transaction are dropped, and
// detaches stay in place.
func mergeBlockAttaches(v any) any {
	m, ok := v.(map[string]any)
	if !ok {
		return v
	}

	var out []any
	pos := make(map[string]int)
	txs := make(map[string]map[string]bool)
	for _, e := range list(m["chain"]) {
		ev, _ := e.(string)
		var height, hash, body string
		if n, _ := fmt.Sscanf(ev, "attach %s %s", &height,
			&hash); n != 2 {

			out = append(out, ev)
			continue
		}
		if i := strings.Index(ev, "["); i >= 0 {
			body = strings.TrimSuffix(ev[i+1:], "]")
		}
		key := height + " " + hash
		if _, ok := pos[key]; !ok {
			pos[key] = len(out)
			txs[key] = make(map[string]bool)
			out = append(out, key)
		}
		for _, tx := range strings.Split(body, "; ") {
			if tx != "" {
				txs[key][tx] = true
			}
		}
	}

	var chain []any
	for _, e := range out {
		key, _ := e.(string)
		set, isAttach := txs[key]
		if !isAttach {
			chain = append(chain, key)
			continue
		}
		if len(set) == 0 {
			continue
		}
		sorted := make([]string, 0, len(set))
		for tx := range set {
			sorted = append(sorted, tx)
		}
		sort.Strings(sorted)
		chain = append(chain, "attach "+key+" ["+
			strings.Join(sorted, "; ")+"]")
	}
	m["chain"] = chain

	return m
}

// accountNames reduces a notification log's account events to the
// distinct account numbers and names announced.
func accountNames(v any) any {
	m, ok := v.(map[string]any)
	if !ok {
		return v
	}

	seen := make(map[string]bool)
	var names []string
	for _, e := range list(m["accounts"]) {
		ev, _ := e.(string)
		f := strings.Fields(ev)
		if len(f) < 2 {
			continue
		}
		key := f[0] + " " + f[1]
		if !seen[key] {
			seen[key] = true
			names = append(names, key)
		}
	}
	sort.Strings(names)
	out := make([]any, 0, len(names))
	for _, n := range names {
		out = append(out, n)
	}
	m["accounts"] = out

	return m
}

// streamGaps reports whether two normalized notification logs differ
// only in the known stream gaps, mostly old's. See the
// stream-gaps waiver.
func streamGaps(oldR, newR result) bool {
	om, okO := oldR.Resp.(map[string]any)
	nm, okN := newR.Resp.(map[string]any)
	if !okO || !okN {
		return false
	}
	if !jsonEqual(om["errors"], nm["errors"]) {
		return false
	}
	if !chainCovers(list(om["chain"]), list(nm["chain"])) {
		return false
	}

	set := func(v any) map[string]bool {
		out := make(map[string]bool)
		for _, e := range list(v) {
			ev, _ := e.(string)
			out[ev] = true
		}

		return out
	}

	// Old announces no internal derivation, so new may announce an
	// account old left out, but never omit one old announced.
	newAccounts := set(nm["accounts"])
	for ev := range set(om["accounts"]) {
		if !newAccounts[ev] {
			return false
		}
	}

	// Old's events for outputs this window's transactions place in
	// another account are its ignored filter, not something new missed.
	oldSpent, newSpent := set(om["spentness"]), set(nm["spentness"])
	owners := outputAccounts(om, nm)
	oldOwn := 0
	for ev := range oldSpent {
		op, _, _ := strings.Cut(ev, " ")
		if acct, ok := owners[op]; !ok || acct == "0" {
			oldOwn++
		}
	}
	if oldOwn > 0 && len(newSpent) == 0 {
		return false
	}
	announced := announcedTxids(nm)
	for ev := range newSpent {
		if !strings.HasSuffix(ev, " unspent") || oldSpent[ev] {
			continue
		}
		txid, _, _ := strings.Cut(ev, ":")
		if !announced[txid] {
			return false
		}
	}

	newUnmined := set(nm["unmined"])
	for ev := range set(om["unmined"]) {
		if !newUnmined[ev] {
			return false
		}
	}

	return true
}

// chainCovers reports whether a normalized chain log sub keeps every
// block and transaction full attached, adds only attached transactions,
// and detaches a subsequence of full's detaches in the same order.
func chainCovers(full, sub []any) bool {
	split := func(log []any) ([]string, map[string]map[string]bool) {
		var detaches []string
		attaches := make(map[string]map[string]bool)
		for _, e := range log {
			ev, _ := e.(string)
			if strings.HasPrefix(ev, "detach ") {
				detaches = append(detaches, ev)
				continue
			}
			block, body, _ := strings.Cut(ev, " [")
			txs := make(map[string]bool)
			body = strings.TrimSuffix(body, "]")
			for _, tx := range strings.Split(body, "; ") {
				if tx != "" {
					txs[tx] = true
				}
			}
			attaches[block] = txs
		}

		return detaches, attaches
	}

	fullDet, fullAtt := split(full)
	subDet, subAtt := split(sub)

	for block, txs := range fullAtt {
		got, ok := subAtt[block]
		if !ok {
			return false
		}
		for tx := range txs {
			if !got[tx] {
				return false
			}
		}
	}

	j := 0
	for _, d := range fullDet {
		if j < len(subDet) && subDet[j] == d {
			j++
		}
	}

	return j == len(subDet)
}

// txBodies returns the transactions a normalized notification log
// attached to a block or announced as unmined, one string each.
func txBodies(m map[string]any) []string {
	var out []string
	for _, e := range list(m["chain"]) {
		ev, _ := e.(string)
		i := strings.Index(ev, "[")
		if !strings.HasPrefix(ev, "attach ") || i < 0 {
			continue
		}
		body := strings.TrimSuffix(ev[i+1:], "]")
		for _, tx := range strings.Split(body, "; ") {
			if tx != "" {
				out = append(out, tx)
			}
		}
	}
	for _, e := range list(m["unmined"]) {
		ev, _ := e.(string)
		out = append(out, ev)
	}

	return out
}

// announcedTxids returns the ids of the transactions a normalized
// notification log announced.
func announcedTxids(m map[string]any) map[string]bool {
	out := make(map[string]bool)
	for _, tx := range txBodies(m) {
		if f := strings.Fields(tx); len(f) > 0 {
			out[f[0]] = true
		}
	}

	return out
}

// outputAccounts maps "txid:index" to the account the logs' transaction
// summaries credit that output to, as their outN=account/internal fields
// record it.
func outputAccounts(logs ...map[string]any) map[string]string {
	out := make(map[string]string)
	for _, m := range logs {
		for _, tx := range txBodies(m) {
			f := strings.Fields(tx)
			if len(f) == 0 {
				continue
			}
			for _, field := range f[1:] {
				idx, rest, ok := strings.Cut(field, "=")
				if !ok || !strings.HasPrefix(idx, "out") {
					continue
				}
				acct, _, _ := strings.Cut(rest, "/")
				out[f[0]+":"+strings.TrimPrefix(idx, "out")] =
					acct
			}
		}
	}

	return out
}
