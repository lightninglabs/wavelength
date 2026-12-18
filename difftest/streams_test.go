//go:build walletdiff

package difftest

import (
	"context"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/btcsuite/btcd/chainhash/v2"
	btcwalletrpc "github.com/btcsuite/btcwallet/rpc/walletrpc"
	"google.golang.org/grpc/status"
)

// streamLog is what one daemon's three notification streams reported since
// they were opened, reduced to the parts the two builds must agree on.
//
// Message boundaries are not compared: one build may report two blocks in
// one message where the other sends two. Neither are the unmined snapshots
// and receive times, which depend on when each daemon saw a transaction.
type streamLog struct {
	mu sync.Mutex

	// chain is the ordered list of block attach and detach events, with
	// the wallet transactions each attached block carried.
	chain []string

	// unmined is every unmined wallet transaction announced.
	unmined map[string]bool

	// spentness is every output and spend event for account 0.
	spentness map[string]bool

	// accounts is every account state announced.
	accounts map[string]bool

	// errs holds the status code each stream ended with, if any ended
	// other than by the daemon stopping.
	errs map[string]string
}

// newStreamLog returns an empty log.
func newStreamLog() *streamLog {
	return &streamLog{
		unmined:   make(map[string]bool),
		spentness: make(map[string]bool),
		accounts:  make(map[string]bool),
		errs:      make(map[string]string),
	}
}

// reset empties the log, so the next comparison covers only what was
// reported after this point.
func (l *streamLog) reset() {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.chain = nil
	l.unmined = make(map[string]bool)
	l.spentness = make(map[string]bool)
	l.accounts = make(map[string]bool)
	l.errs = make(map[string]string)
}

// snapshot returns the log as a JSON value with sorted sets.
func (l *streamLog) snapshot() any {
	l.mu.Lock()
	defer l.mu.Unlock()

	keys := func(m map[string]bool) []string {
		out := make([]string, 0, len(m))
		for k := range m {
			out = append(out, k)
		}
		sort.Strings(out)

		return out
	}

	return map[string]any{
		"chain":     append([]string{}, l.chain...),
		"unmined":   keys(l.unmined),
		"spentness": keys(l.spentness),
		"accounts":  keys(l.accounts),
		"errors":    l.errs,
	}
}

// hashStr renders a hash in its usual byte order.
func hashStr(b []byte) string {
	h, err := chainhash.NewHash(b)
	if err != nil {
		return fmt.Sprintf("bad:%x", b)
	}

	return h.String()
}

// txDigest renders the parts of a wallet transaction both builds must
// agree on: its hash, debits, credits and fee.
func txDigest(tx *btcwalletrpc.TransactionDetails) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s fee=%d", hashStr(tx.Hash), tx.Fee)
	for _, d := range tx.Debits {
		fmt.Fprintf(&b, " in%d=%d/%d", d.Index, d.PreviousAccount,
			d.PreviousAmount)
	}
	for _, c := range tx.Credits {
		fmt.Fprintf(&b, " out%d=%d/%t", c.Index, c.Account,
			c.Internal)
	}

	return b.String()
}

// openStreams subscribes to the three notification streams. They end when
// the daemon stops.
//
// WALLETDIFF_NOSTREAMS=1 leaves them closed, which tells whether a problem
// needs a subscriber to appear.
func (d *daemon) openStreams() {
	if os.Getenv("WALLETDIFF_NOSTREAMS") == "1" {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	d.cancelStreams = cancel
	log := newStreamLog()
	d.streams = log

	fail := func(name string, err error) {
		if ctx.Err() != nil {
			return
		}
		log.mu.Lock()
		log.errs[name] = status.Code(err).String()
		log.mu.Unlock()
	}
	go func() {
		s, err := d.wallet.TransactionNotifications(
			ctx, &btcwalletrpc.TransactionNotificationsRequest{},
		)
		for err == nil {
			var m *btcwalletrpc.TransactionNotificationsResponse
			m, err = s.Recv()
			if err != nil {
				break
			}
			log.mu.Lock()
			for _, h := range m.DetachedBlocks {
				log.chain = append(log.chain,
					"detach "+hashStr(h))
			}
			for _, blk := range m.AttachedBlocks {
				txs := make([]string, 0, len(blk.Transactions))
				for _, tx := range blk.Transactions {
					txs = append(txs, txDigest(tx))
				}
				sort.Strings(txs)
				log.chain = append(log.chain, fmt.Sprintf(
					"attach %d %s [%s]", blk.Height,
					hashStr(blk.Hash),
					strings.Join(txs, "; "),
				))
			}
			for _, tx := range m.UnminedTransactions {
				log.unmined[txDigest(tx)] = true
			}
			log.mu.Unlock()
		}
		fail("transactions", err)
	}()

	go func() {
		s, err := d.wallet.SpentnessNotifications(
			ctx, &btcwalletrpc.SpentnessNotificationsRequest{},
		)
		for err == nil {
			var m *btcwalletrpc.SpentnessNotificationsResponse
			m, err = s.Recv()
			if err != nil {
				break
			}
			ev := fmt.Sprintf("%s:%d", hashStr(m.TransactionHash),
				m.OutputIndex)
			if sp := m.Spender; sp != nil {
				ev += fmt.Sprintf(" spent-by %s:%d",
					hashStr(sp.TransactionHash),
					sp.InputIndex)
			} else {
				ev += " unspent"
			}
			log.mu.Lock()
			log.spentness[ev] = true
			log.mu.Unlock()
		}
		fail("spentness", err)
	}()

	go func() {
		s, err := d.wallet.AccountNotifications(
			ctx, &btcwalletrpc.AccountNotificationsRequest{},
		)
		for err == nil {
			var m *btcwalletrpc.AccountNotificationsResponse
			m, err = s.Recv()
			if err != nil {
				break
			}
			ev := fmt.Sprintf("%d %s ext=%d int=%d imp=%d",
				m.AccountNumber, m.AccountName,
				m.ExternalKeyCount, m.InternalKeyCount,
				m.ImportedKeyCount)
			log.mu.Lock()
			log.accounts[ev] = true
			log.mu.Unlock()
		}
		fail("accounts", err)
	}()

	// Give the subscriptions a moment to register before the caller
	// changes anything they should report.
	time.Sleep(500 * time.Millisecond)
}

// closeStreams ends the subscriptions.
func (d *daemon) closeStreams() {
	if d.cancelStreams != nil {
		d.cancelStreams()
		d.cancelStreams = nil
	}
}

// checkStreams compares what both daemons' streams reported since the last
// check, retrying while they catch up, then starts both logs over. Each
// check therefore covers one step, and a difference does not carry into
// every later one.
func (p *pair) checkStreams() {
	p.t.Helper()

	if p.old.streams == nil || p.new.streams == nil {
		return
	}
	defer p.resetStreams()

	deadline := time.Now().Add(settleTimeout)
	for {
		oldR := result{Resp: p.old.streams.snapshot()}
		newR := result{Resp: p.new.streams.snapshot()}
		final := time.Now().After(deadline)
		if p.record("Notifications", oldR, newR, final) || final {
			return
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// resetStreams starts both daemons' stream logs over.
func (p *pair) resetStreams() {
	for _, d := range p.sides() {
		if d.streams != nil {
			d.streams.reset()
		}
	}
}
