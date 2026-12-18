//go:build walletdiff

package difftest

import (
	"os"
	"testing"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/stretchr/testify/require"
)

// TestWalletDiffReorg reorganizes the chain under both wallets three ways:
// a reorg that mines the same transactions again at new heights, one that
// returns a confirmed deposit to the mempool, and one where a confirmed
// spend loses to a competing spend of the same coins.
func TestWalletDiffReorg(t *testing.T) {
	forEachConfig(t, "reorg", runReorg)
}

// runReorg is the reorg scenario on one configuration.
func runReorg(t *testing.T, p *pair) {
	if skipSQLiteReorg(p.cfg) {
		t.Skip(sqliteReorgSkip)
	}

	label := p.scenario + "/" + p.cfg.String()

	p.setStep("create")
	p.startFresh("wallet")
	for i := 0; i < 2; i++ {
		o, _ := call(p, "NextAddress(0,ext)", nextAddress(0, extKind))
		p.env.h.Faucet(o.Address, btcutil.Amount(50_000_000))
	}
	p.mine(1)
	p.checkState()

	p.setStep("reorg mines the spend again")
	require.NotNil(t, p.spend(0, 20_000_000, 2_000, destScript(label)))
	p.mine(1)
	p.checkState()
	p.env.h.Reorg(2, 3)
	p.checkState()

	p.setStep("reorg returns a deposit to the mempool")
	o, _ := call(p, "NextAddress(0,ext)", nextAddress(0, extKind))
	depositID := p.env.h.Faucet(o.Address, btcutil.Amount(7_000_000))
	p.mine(1)
	p.checkState()
	p.env.invalidateTip(t, 1)
	p.env.generateBlock(t)
	p.env.generateBlock(t)
	require.True(t, p.env.mempoolHas(t, depositID),
		"deposit should be back in the mempool")
	p.checkState()
	p.mine(1)
	p.checkState()

	p.setStep("confirmed spend loses to a competitor")

	// Build two payments of the same coins and sign both while the
	// coins are unspent: the first confirms, then a reorg replaces it
	// with the second.
	f, _ := call(p, "FundTransaction", fund(0, 15_000_000, 1, true))
	require.NotNil(t, f)
	first := buildSpend(t, f, destScript(label+"/first"), 15_000_000, 2_000)
	second := buildSpend(
		t, f, destScript(label+"/second"), 15_000_000, 5_000,
	)
	signedFirst, _ := call(p, "SignTransaction", sign(
		first, walletPassword,
	))
	signedSecond, _ := call(p, "SignTransaction", sign(
		second, walletPassword,
	))
	require.NotNil(t, signedFirst)
	require.NotNil(t, signedSecond)
	call(p, "PublishTransaction", publish(signedFirst.Transaction))
	p.mine(1)
	p.checkState()

	p.env.invalidateTip(t, 1)
	competitor := decodeTx(t, signedSecond.Transaction)
	p.env.generateBlock(t, competitor)
	p.env.generateBlock(t)
	require.False(t, p.env.mempoolHas(
		t, decodeTx(t, signedFirst.Transaction).TxHash().String(),
	), "the losing spend should have left the mempool")
	p.waitSynced()
	p.checkState()

	p.setStep("reorg out the tip seen at subscription")

	// The streams reopen on restart while the tip holds a wallet spend.
	// A reorg then disconnects a block mined before the subscription,
	// which a stream that only remembers tips it saw cannot detach.
	require.NotNil(t, p.spend(0, 3_000_000, 2_000, destScript(label+"/tip")))
	p.mine(1)
	p.checkState()
	p.restartBoth()
	p.waitSynced()
	p.resetStreams()
	p.env.invalidateTip(t, 1)
	p.env.generateBlock(t)
	p.env.generateBlock(t)
	p.checkState()
	p.mine(1)
	p.checkState()

	p.setStep("after the reorgs")
	p.restartBoth()
	p.checkState()
	call(p, "NextAddress(0,int)", nextAddress(0, intKind))
}

// sqliteReorgSkip says why reorgs are not compared on the SQLite wallet
// database. Before #1731, the SQLite cursor lost its position on a Seek
// past the last key, so wtxmgr's rollback removed nothing: the old build
// keeps reorged-out transactions mined in orphaned blocks and can stop
// following the chain, and a new build without the fix never syncs past
// the fork. Comparing against that baseline only reports its bug.
const sqliteReorgSkip = "reorgs are not compared on sqlite: the baseline " +
	"keeps orphaned blocks in its transaction store (#1731); set " +
	"WALLETDIFF_SQLITE_REORG=1 when both builds carry the fix"

// skipSQLiteReorg reports whether reorgs are left out for cfg.
func skipSQLiteReorg(cfg daemonConfig) bool {
	return cfg.dbBackend == "sqlite" &&
		os.Getenv("WALLETDIFF_SQLITE_REORG") != "1"
}
