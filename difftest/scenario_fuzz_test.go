//go:build walletdiff

package difftest

import (
	"context"
	"fmt"
	"math/rand/v2"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	btcwalletrpc "github.com/btcsuite/btcwallet/rpc/walletrpc"
	"github.com/stretchr/testify/require"
)

// TestWalletDiffFuzz runs a seeded random sequence of wallet operations,
// deposits, mining, restarts and reorgs against both daemons, and compares
// their full state after every step.
//
// WALLETDIFF_SEED fixes the sequence (it is logged when unset),
// WALLETDIFF_STEPS sets its length (default 30), and WALLETDIFF_ONLY=3,7
// runs only those steps. Each step draws from its own generator seeded by
// the seed and the step number, so a step makes the same choices whether
// or not the steps before it ran, as far as the wallet state allows.
func TestWalletDiffFuzz(t *testing.T) {
	seed := envUint(t, "WALLETDIFF_SEED", uint64(time.Now().UnixNano()))
	steps := int(envUint(t, "WALLETDIFF_STEPS", 30))
	only := envSteps(t, "WALLETDIFF_ONLY")
	t.Logf("WALLETDIFF_SEED=%d WALLETDIFF_STEPS=%d", seed, steps)

	forEachConfig(t, "fuzz", func(t *testing.T, p *pair) {
		f := &fuzzer{p: p, seed: seed, accounts: []uint32{0}}
		p.setStep("create")
		p.startFresh(fmt.Sprintf("wallet/%d", seed))
		p.checkState()

		for i := 0; i < steps; i++ {
			if only != nil && !only[i] {
				continue
			}
			f.step(i)
			p.checkState()
		}
	})
}

// envUint reads an unsigned integer from the environment.
func envUint(t *testing.T, key string, def uint64) uint64 {
	t.Helper()

	v := os.Getenv(key)
	if v == "" {
		return def
	}
	n, err := strconv.ParseUint(v, 10, 64)
	require.NoError(t, err, key)

	return n
}

// envSteps reads a comma-separated list of step numbers, or nil.
func envSteps(t *testing.T, key string) map[int]bool {
	t.Helper()

	v := os.Getenv(key)
	if v == "" {
		return nil
	}
	out := make(map[int]bool)
	for _, s := range strings.Split(v, ",") {
		n, err := strconv.Atoi(strings.TrimSpace(s))
		require.NoError(t, err, key)
		out[n] = true
	}

	return out
}

// fuzzer holds what the random sequence knows about the wallets.
type fuzzer struct {
	p    *pair
	seed uint64
	rng  *rand.Rand

	// accounts are the account numbers created so far.
	accounts []uint32

	// imports counts the keys imported so far.
	imports int
}

// action is one kind of fuzz step and its weight.
type action struct {
	name   string
	weight int
	run    func(f *fuzzer, i int)
}

// actions is the fuzz step menu.
var actions = []action{
	{"address", 3, (*fuzzer).address},
	{"deposit", 4, (*fuzzer).deposit},
	{"mine", 3, (*fuzzer).mine},
	{"spend", 4, (*fuzzer).spend},
	{"account", 1, (*fuzzer).account},
	{"rename", 1, (*fuzzer).rename},
	{"import", 1, (*fuzzer).importKey},
	{"restart", 1, (*fuzzer).restart},
	{"reorg", 1, (*fuzzer).reorg},
	{"unconfirm", 1, (*fuzzer).unconfirm},
}

// step runs step i.
func (f *fuzzer) step(i int) {
	f.rng = rand.New(rand.NewPCG(f.seed, uint64(i)))

	total := 0
	for _, a := range actions {
		total += a.weight
	}
	pick := f.rng.IntN(total)
	for _, a := range actions {
		if pick < a.weight {
			f.p.setStep("step %d: %s", i, a.name)
			a.run(f, i)

			return
		}
		pick -= a.weight
	}
}

// account picks one of the known accounts.
func (f *fuzzer) pickAccount() uint32 {
	return f.accounts[f.rng.IntN(len(f.accounts))]
}

// address derives an external or internal address on both.
func (f *fuzzer) address(int) {
	acct := f.pickAccount()
	kind, name := extKind, "ext"
	if f.rng.IntN(3) == 0 {
		kind, name = intKind, "int"
	}
	call(f.p, fmt.Sprintf("NextAddress(%s)", name), nextAddress(
		acct, kind,
	))
}

// deposit pays a fresh address of a random account from bitcoind.
func (f *fuzzer) deposit(int) {
	acct := f.pickAccount()
	o, _ := call(f.p, "NextAddress(ext)", nextAddress(acct, extKind))
	if o == nil {
		return
	}
	amt := 1_000_000 + f.rng.Int64N(60_000_000)
	f.p.env.h.Faucet(o.Address, btcutil.Amount(amt))
	if f.rng.IntN(2) == 0 {
		f.p.mine(1)
	}
}

// mine mines one to three blocks.
func (f *fuzzer) mine(int) {
	f.p.mine(1 + f.rng.IntN(3))
}

// spend pays part of a random account's confirmed balance away.
func (f *fuzzer) spend(i int) {
	acct := f.pickAccount()
	bal, _ := runOn(f.p.old, balance(acct, 1))
	if bal == nil || bal.Spendable < 200_000 {
		f.p.t.Logf("account %d has %v spendable, skipping", acct, bal)

		return
	}
	amt := 100_000 + f.rng.Int64N(bal.Spendable/2)
	dest := destScript(fmt.Sprintf("fuzz/%d/%d", f.seed, i))
	f.p.spend(acct, amt, 1_000+f.rng.Int64N(4_000), dest)
	if f.rng.IntN(2) == 0 {
		f.p.mine(1)
	}
}

// account creates a named account, up to four.
func (f *fuzzer) account(i int) {
	if len(f.accounts) >= 4 {
		f.address(i)

		return
	}
	resp, _ := call(f.p, "NextAccount", func(ctx context.Context,
		d *daemon) (*btcwalletrpc.NextAccountResponse, error) {

		return d.wallet.NextAccount(
			ctx, &btcwalletrpc.NextAccountRequest{
				Passphrase:  walletPassword,
				AccountName: fmt.Sprintf("acct%d", i),
			},
		)
	})
	if resp != nil {
		f.accounts = append(f.accounts, resp.AccountNumber)
	}
}

// rename renames a random account, or tries an invalid rename.
func (f *fuzzer) rename(i int) {
	acct := f.pickAccount()
	name := fmt.Sprintf("renamed%d", i)
	if f.rng.IntN(3) == 0 {
		name = "default"
	}
	call(f.p, "RenameAccount", func(ctx context.Context,
		d *daemon) (*btcwalletrpc.RenameAccountResponse, error) {

		return d.wallet.RenameAccount(
			ctx, &btcwalletrpc.RenameAccountRequest{
				AccountNumber: acct,
				NewName:       name,
			},
		)
	})
}

// importKey imports a fresh key, sometimes funding it first so the import
// has to rescan for it.
func (f *fuzzer) importKey(i int) {
	f.imports++
	wif := importKey(f.p.t, fmt.Sprintf("fuzz/%d/%d", f.seed, i))
	pkh, err := address.NewAddressPubKeyHash(
		address.Hash160(wif.SerializePubKey()),
		&chaincfg.RegressionNetParams,
	)
	require.NoError(f.p.t, err)

	fundFirst := f.rng.IntN(2) == 0
	if fundFirst {
		f.p.env.h.Faucet(pkh.EncodeAddress(), btcutil.Amount(3_000_000))
		f.p.mine(1)
	}
	call(f.p, "ImportPrivateKey", func(ctx context.Context,
		d *daemon) (*btcwalletrpc.ImportPrivateKeyResponse, error) {

		return d.wallet.ImportPrivateKey(
			ctx, &btcwalletrpc.ImportPrivateKeyRequest{
				Passphrase:    walletPassword,
				Account:       importedAccount,
				PrivateKeyWif: wif.String(),
				Rescan:        fundFirst,
			},
		)
	})
	if !fundFirst {
		f.p.env.h.Faucet(pkh.EncodeAddress(), btcutil.Amount(3_000_000))
		f.p.mine(1)
	}
}

// restart restarts both daemons.
func (f *fuzzer) restart(int) {
	f.p.restartBoth()
}

// reorg replaces the last one to three blocks with a longer branch that
// mines their transactions again.
func (f *fuzzer) reorg(int) {
	if skipSQLiteReorg(f.p.cfg) {
		f.p.t.Log(sqliteReorgSkip)
		return
	}

	depth := 1 + f.rng.IntN(3)
	f.p.env.h.Reorg(depth, depth+1)
	f.p.waitSynced()
}

// unconfirm replaces the tip with two empty blocks, which returns the tip's
// transactions to the mempool, and sometimes mines them again.
func (f *fuzzer) unconfirm(int) {
	t := f.p.t
	if skipSQLiteReorg(f.p.cfg) {
		t.Log(sqliteReorgSkip)
		return
	}

	f.p.env.invalidateTip(t, 1)
	f.p.env.generateBlock(t)
	f.p.env.generateBlock(t)
	f.p.waitSynced()
	if f.rng.IntN(2) == 0 {
		f.p.checkState()
		f.p.mine(1)
	}
}
