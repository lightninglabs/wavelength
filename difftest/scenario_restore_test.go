//go:build walletdiff

package difftest

import (
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/stretchr/testify/require"
)

// TestWalletDiffSeedRestore builds a history on a wallet, then restores its
// seed into a fresh directory with each build and compares what the two
// restored wallets recovered.
func TestWalletDiffSeedRestore(t *testing.T) {
	forEachConfig(t, "restore", runRestore)
}

// runRestore is the seed restore scenario on one configuration.
func runRestore(t *testing.T, p *pair) {
	label := p.scenario + "/" + p.cfg.String()
	mnemonic := testMnemonic(t, label, time.Now().Add(-time.Hour))

	p.setStep("build history")
	for _, d := range p.sides() {
		d.t = t
		d.start()
		d.initWallet(mnemonic)
	}

	// Leave a gap of unused addresses below the funded one, so the
	// restore has to look past them.
	var funded string
	for i := 0; i < 5; i++ {
		o, _ := call(p, "NextAddress(0,ext)", nextAddress(0, extKind))
		funded = o.Address
	}
	p.env.h.Faucet(funded, btcutil.Amount(60_000_000))
	call(p, "NextAddress(0,int)", nextAddress(0, intKind))
	p.mine(1)
	require.NotNil(t, p.spend(0, 25_000_000, 2_000, destScript(label)))
	p.mine(1)
	o, _ := call(p, "NextAddress(0,ext)", nextAddress(0, extKind))
	p.env.h.Faucet(o.Address, btcutil.Amount(9_000_000))
	p.mine(2)
	p.checkState()
	original := p
	for _, d := range original.sides() {
		d.stop()
	}

	p.setStep("restore")
	r := newPair(t, p.env, p.rep, p.scenario+"-restored", p.cfg)
	for _, d := range r.sides() {
		d.t = t
		d.start()
		d.initWallet(mnemonic)
	}
	r.setStep("restored")

	// What a stream reports about the recovery itself depends on whether
	// the recovery scan finished before the subscription, so the
	// comparison starts once both have synced.
	r.waitSynced()
	r.resetStreams()
	r.checkState()
	call(r, "NextAddress(0,ext)", nextAddress(0, extKind))
	call(r, "NextAddress(0,int)", nextAddress(0, intKind))

	r.setStep("restored and restarted")
	r.restartBoth()
	r.checkState()
}
