//go:build walletdiff

package difftest

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	btcwalletrpc "github.com/btcsuite/btcwallet/rpc/walletrpc"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

// TestWalletDiffUpgrade builds history in a wallet the old daemon created,
// opens a copy of its data directory with the new daemon, and compares the
// two from then on. It ends by opening the directory the new daemon used
// with the old daemon again, to record whether a downgrade still works.
func TestWalletDiffUpgrade(t *testing.T) {
	forEachConfig(t, "upgrade", runUpgrade)
}

// must runs one RPC on a single daemon and fails the test on error.
func must[T proto.Message](t *testing.T, d *daemon,
	fn func(ctx context.Context, d *daemon) (T, error)) T {

	t.Helper()

	resp, err := runOn(d, fn)
	require.NoError(t, err, "%s\n%s", d.side, d.logTail(20))

	return resp
}

// buildHistory gives one daemon's wallet a history that touches every kind
// of record the wallet keeps: external and internal addresses, a second
// named account, confirmed deposits to both accounts, a confirmed spend
// with change, and an imported key holding coins.
func buildHistory(t *testing.T, env *chainEnv, d *daemon, label string) {
	t.Helper()

	must(t, d, nextAddress(0, extKind))
	deposit := must(t, d, nextAddress(0, extKind)).Address
	must(t, d, nextAddress(0, intKind))
	must(t, d, func(ctx context.Context,
		d *daemon) (*btcwalletrpc.NextAccountResponse, error) {

		return d.wallet.NextAccount(
			ctx, &btcwalletrpc.NextAccountRequest{
				Passphrase:  walletPassword,
				AccountName: "savings",
			},
		)
	})
	savings := must(t, d, nextAddress(1, extKind)).Address

	env.h.Faucet(deposit, btcutil.Amount(100_000_000))
	env.h.Faucet(savings, btcutil.Amount(40_000_000))
	env.h.Generate(1)
	waitHeight(t, env, d)
	waitBalance(t, d, 0, 100_000_000)

	f := must(t, d, fund(0, 25_000_000, 1, true))
	unsigned := buildSpend(t, f, destScript(label), 25_000_000, 2_000)
	signed := must(t, d, sign(unsigned, walletPassword))
	must(t, d, publish(signed.Transaction))

	wif := importKey(t, label)
	must(t, d, func(ctx context.Context,
		d *daemon) (*btcwalletrpc.ImportPrivateKeyResponse, error) {

		return d.wallet.ImportPrivateKey(
			ctx, &btcwalletrpc.ImportPrivateKeyRequest{
				Passphrase:    walletPassword,
				Account:       importedAccount,
				PrivateKeyWif: wif.String(),

				// The key holds nothing yet. A rescan
				// here is covered by the basic and
				// import-rescan scenarios.
				Rescan: false,
			},
		)
	})
	pkh, err := address.NewAddressPubKeyHash(
		address.Hash160(wif.SerializePubKey()),
		&chaincfg.RegressionNetParams,
	)
	require.NoError(t, err)
	env.h.Faucet(pkh.EncodeAddress(), btcutil.Amount(15_000_000))
	env.h.Generate(1)
	waitHeight(t, env, d)
}

// waitBalance waits until one account holds at least min confirmed
// satoshis. Height alone is not enough: neutrino credits a deposit only
// once its recovery scan reaches the block.
func waitBalance(t *testing.T, d *daemon, account uint32, min int64) {
	t.Helper()

	require.Eventually(t, func() bool {
		resp, err := runOn(d, balance(account, 1))

		return err == nil && resp.Spendable >= min
	}, 2*time.Minute, 250*time.Millisecond, "%s account %d never held "+
		"%d sat\n%s", d.side, account, min, d.logTail(20))
}

// waitHeight waits until one daemon reports bitcoind's tip height.
func waitHeight(t *testing.T, env *chainEnv, d *daemon) {
	t.Helper()

	want := int32(env.h.BlockCount())
	require.Eventually(t, func() bool {
		resp, err := runOn(d, accounts)

		return err == nil && resp.CurrentBlockHeight == want
	}, 2*time.Minute, 250*time.Millisecond, "%s never reached %d\n%s",
		d.side, want, d.logTail(20))
}

// copyDataDir copies a stopped daemon's data directory, leaving out its
// log and config, which each daemon writes for itself.
func copyDataDir(t *testing.T, from, to string) {
	t.Helper()

	err := filepath.WalkDir(from, func(path string, e fs.DirEntry,
		err error) error {

		if err != nil {
			return err
		}
		rel, err := filepath.Rel(from, path)
		if err != nil {
			return err
		}
		if rel == "stdout.log" || rel == "waved.conf" {
			return nil
		}
		dst := filepath.Join(to, rel)
		if e.IsDir() {
			return os.MkdirAll(dst, 0o700)
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}

		return os.WriteFile(dst, raw, 0o600)
	})
	require.NoError(t, err)
}

// runUpgrade is the upgrade scenario on one configuration.
func runUpgrade(t *testing.T, p *pair) {
	label := p.scenario + "/" + p.cfg.String()

	p.setStep("old builds history")
	mnemonic := testMnemonic(t, label, time.Now().Add(-time.Hour))
	p.old.t = t
	p.old.start()
	p.old.initWallet(mnemonic)
	buildHistory(t, p.env, p.old, label)
	p.old.stop()

	p.setStep("new opens a copy")
	require.NoError(t, os.RemoveAll(p.new.dir))
	require.NoError(t, os.MkdirAll(p.new.dir, 0o700))
	copyDataDir(t, p.old.dir, p.new.dir)
	for _, d := range p.sides() {
		d.t = t
		d.start()
		d.unlock()
	}
	p.checkState()
	for _, acct := range []uint32{0, 1} {
		call(p, "NextAddress(ext)", nextAddress(acct, extKind))
		call(p, "NextAddress(int)", nextAddress(acct, intKind))
	}

	p.setStep("both continue")
	o, _ := call(p, "NextAddress(0,ext)", nextAddress(0, extKind))
	p.env.h.Faucet(o.Address, btcutil.Amount(30_000_000))
	p.mine(1)
	p.checkState()
	f, _ := call(p, "FundTransaction(0,0.6BTC)", fund(
		0, 60_000_000, 1, true,
	))
	require.NotNil(t, f)
	unsigned := buildSpend(t, f, destScript(label+"/2"), 60_000_000, 3_000)
	signed, _ := call(p, "SignTransaction", sign(unsigned, walletPassword))
	require.NotNil(t, signed)
	call(p, "PublishTransaction", publish(signed.Transaction))
	p.mine(1)
	p.checkState()

	p.setStep("restart")
	p.restartBoth()
	p.checkState()

	p.setStep("downgrade")
	p.new.stop()
	down := &daemon{
		t:    t,
		side: "old-on-new-dir",
		bin:  p.old.bin,
		dir:  p.new.dir,
		cfg:  p.cfg,
		env:  p.env,
	}
	err := down.tryStart()
	if err == nil {
		err = down.tryUnlock()
	}
	if err != nil {
		// A refused downgrade is recorded, not failed: the fleet
		// treats the move to the managed wallet as one-way.
		p.rep.add(divergence{
			Scenario: p.scenario,
			Config:   p.cfg.String(),
			Step:     p.step,
			Op:       "OpenWithOldDaemon",
			Kind:     kindWaived,
			Reasons: []string{"downgrade: old waved could not " +
				"open a wallet the new daemon has used; " +
				"rollback is not supported"},
			New: result{Code: "Failed", Msg: err.Error()},
		})
		t.Logf("downgrade refused: %v", err)

		return
	}

	// The downgraded daemon must agree with old on its own directory.
	// Its streams start now, so old's start over too.
	p.old.closeStreams()
	p.old.openStreams()
	p.new = down
	p.checkState()
}
