//go:build walletdiff

package difftest

import (
	"context"
	"crypto/sha256"
	"os"
	"testing"
	"time"

	"github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	btcwalletrpc "github.com/btcsuite/btcwallet/rpc/walletrpc"
	"github.com/lightninglabs/wavelength/walletcore"
	"github.com/stretchr/testify/require"
)

const (
	extKind = btcwalletrpc.NextAddressRequest_BIP0044_EXTERNAL
	intKind = btcwalletrpc.NextAddressRequest_BIP0044_INTERNAL

	// importedAccount is btcwallet's account number for imported keys.
	importedAccount = 1<<31 - 1
)

// configs is the backend matrix every scenario runs over.
var configs = []daemonConfig{
	{walletType: "lwwallet", dbBackend: "bolt"},
	{walletType: "lwwallet", dbBackend: "sqlite"},
	{walletType: "btcwallet", dbBackend: "bolt"},
}

// forEachConfig runs a scenario once per backend configuration on one
// shared chain. Each configuration gets its own seed, so their wallets
// never see each other's coins.
func forEachConfig(t *testing.T, scenario string,
	run func(t *testing.T, p *pair)) {

	env := newChainEnv(t)
	rep := newReport(t, env.workDir)

	for _, cfg := range configs {
		ok := t.Run(cfg.String(), func(t *testing.T) {
			if only := os.Getenv("WALLETDIFF_CONFIG"); only != "" &&
				only != cfg.String() {

				t.Skipf("WALLETDIFF_CONFIG=%s", only)
			}

			p := newPair(t, env, rep, scenario, cfg)
			p.t = t
			run(t, p)
		})
		if !ok && !continueOnDivergence {
			return
		}
	}
}

// startFresh starts both daemons and creates the same wallet on each.
func (p *pair) startFresh(label string) {
	p.t.Helper()

	mnemonic := testMnemonic(
		p.t, p.scenario+"/"+p.cfg.String()+"/"+label,
		time.Now().Add(-time.Hour),
	)
	for _, d := range p.sides() {
		d.t = p.t
		d.start()
		d.initWallet(mnemonic)
	}
}

// restartBoth restarts and unlocks both daemons.
func (p *pair) restartBoth() {
	p.t.Helper()

	for _, d := range p.sides() {
		d.restart()
		d.unlock()
	}
}

// destScript is a fixed P2WPKH script outside both wallets.
func destScript(label string) []byte {
	sum := sha256.Sum256([]byte("walletdiff/dest/" + label))
	script := append([]byte{txscript.OP_0, 20}, sum[:20]...)

	return script
}

// importKey is a fixed private key both wallets import.
func importKey(t *testing.T, label string) *btcutil.WIF {
	t.Helper()

	sum := sha256.Sum256([]byte("walletdiff/import/" + label))
	priv, _ := btcec.PrivKeyFromBytes(sum[:])
	wif, err := btcutil.NewWIF(priv, &chaincfg.RegressionNetParams, true)
	require.NoError(t, err)

	return wif
}

// TestWalletDiffBasic drives every WalletService method on a fresh wallet:
// addresses and accounts, deposits, coin selection, signing, publishing,
// key import and passphrase changes, then a restart.
func TestWalletDiffBasic(t *testing.T) {
	forEachConfig(t, "basic", runBasic)
}

// runBasic is the basic scenario on one configuration.
func runBasic(t *testing.T, p *pair) {
	p.setStep("create")
	p.startFresh("wallet")
	call(p, "Network", func(ctx context.Context,
		d *daemon) (*btcwalletrpc.NetworkResponse, error) {

		return d.wallet.Network(ctx, networkReq())
	})
	p.checkState()

	p.setStep("addresses")
	var deposit string
	for i := 0; i < 3; i++ {
		o, _ := call(p, "NextAddress(0,ext)", nextAddress(0, extKind))
		deposit = o.Address
	}
	for i := 0; i < 2; i++ {
		call(p, "NextAddress(0,int)", nextAddress(0, intKind))
	}
	call(p, "NextAddress(99,ext)", nextAddress(99, extKind))

	p.setStep("accounts")
	call(p, "NextAccount", func(ctx context.Context,
		d *daemon) (*btcwalletrpc.NextAccountResponse, error) {

		return d.wallet.NextAccount(
			ctx, &btcwalletrpc.NextAccountRequest{
				Passphrase:  walletPassword,
				AccountName: "savings",
			},
		)
	})
	call(p, "NextAccount(wrongpass)", func(ctx context.Context,
		d *daemon) (*btcwalletrpc.NextAccountResponse, error) {

		return d.wallet.NextAccount(
			ctx, &btcwalletrpc.NextAccountRequest{
				Passphrase:  []byte("not-the-password"),
				AccountName: "other",
			},
		)
	})
	call(p, "NextAccount(dup)", func(ctx context.Context,
		d *daemon) (*btcwalletrpc.NextAccountResponse, error) {

		return d.wallet.NextAccount(
			ctx, &btcwalletrpc.NextAccountRequest{
				Passphrase:  walletPassword,
				AccountName: "savings",
			},
		)
	})
	for _, name := range []string{"default", "savings", "nope"} {
		name := name
		call(p, "AccountNumber("+name+")", func(ctx context.Context,
			d *daemon) (*btcwalletrpc.AccountNumberResponse,
			error) {

			return d.wallet.AccountNumber(
				ctx, &btcwalletrpc.AccountNumberRequest{
					AccountName: name,
				},
			)
		})
	}
	rename := func(acct uint32, name string) func(context.Context,
		*daemon) (*btcwalletrpc.RenameAccountResponse, error) {

		return func(ctx context.Context,
			d *daemon) (*btcwalletrpc.RenameAccountResponse,
			error) {

			return d.wallet.RenameAccount(
				ctx, &btcwalletrpc.RenameAccountRequest{
					AccountNumber: acct,
					NewName:       name,
				},
			)
		}
	}
	call(p, "RenameAccount(1,spending)", rename(1, "spending"))
	call(p, "RenameAccount(1,default)", rename(1, "default"))
	call(p, "RenameAccount(7,x)", rename(7, "x"))
	savings, _ := call(p, "NextAddress(1,ext)", nextAddress(1, extKind))
	p.checkState()

	p.setStep("deposit")
	p.env.h.Faucet(deposit, btcutil.Amount(100_000_000))
	p.env.h.Faucet(savings.Address, btcutil.Amount(50_000_000))
	p.checkState()
	p.mine(1)
	p.checkState()

	p.setStep("spend")
	dest := destScript(p.cfg.String())
	f, _ := call(p, "FundTransaction(0,0.3BTC)", fund(
		0, 30_000_000, 1, true,
	))
	call(p, "FundTransaction(0,10BTC)", fund(0, 1_000_000_000, 1, true))
	call(p, "FundTransaction(1,0.1BTC,nochange)", fund(
		1, 10_000_000, 1, false,
	))
	require.NotNil(t, f)
	unsigned := buildSpend(t, f, dest, 30_000_000, 2_000)
	call(p, "SignTransaction(wrongpass)", sign(
		unsigned, []byte("not-the-password"),
	))
	signed, _ := call(p, "SignTransaction", sign(unsigned, walletPassword))
	require.NotNil(t, signed)
	call(p, "PublishTransaction(garbage)", publish([]byte{0x01, 0x02}))
	call(p, "PublishTransaction", publish(signed.Transaction))
	p.checkState()
	p.mine(1)
	p.checkState()

	p.setStep("import")
	wif := importKey(t, p.cfg.String())
	importReq := func(acct uint32, rescan bool) func(context.Context,
		*daemon) (*btcwalletrpc.ImportPrivateKeyResponse, error) {

		return func(ctx context.Context,
			d *daemon) (*btcwalletrpc.ImportPrivateKeyResponse,
			error) {

			return d.wallet.ImportPrivateKey(
				ctx, &btcwalletrpc.ImportPrivateKeyRequest{
					Passphrase:    walletPassword,
					Account:       acct,
					PrivateKeyWif: wif.String(),
					Rescan:        rescan,
				},
			)
		}
	}
	call(p, "ImportPrivateKey(0)", importReq(0, false))
	call(p, "ImportPrivateKey(imported)", importReq(importedAccount, true))
	call(p, "ImportPrivateKey(imported,dup)", importReq(
		importedAccount, false,
	))
	pkh, err := address.NewAddressPubKeyHash(
		address.Hash160(wif.SerializePubKey()),
		&chaincfg.RegressionNetParams,
	)
	require.NoError(t, err)
	p.env.h.Faucet(pkh.EncodeAddress(), btcutil.Amount(20_000_000))
	p.mine(1)
	p.checkState()

	p.setStep("passphrase")
	change := func(key btcwalletrpc.ChangePassphraseRequest_Key,
		from, to []byte) func(context.Context,
		*daemon) (*btcwalletrpc.ChangePassphraseResponse, error) {

		return func(ctx context.Context,
			d *daemon) (*btcwalletrpc.ChangePassphraseResponse,
			error) {

			return d.wallet.ChangePassphrase(
				ctx, &btcwalletrpc.ChangePassphraseRequest{
					Key:           key,
					OldPassphrase: from,
					NewPassphrase: to,
				},
			)
		}
	}
	priv := btcwalletrpc.ChangePassphraseRequest_PRIVATE
	pub := btcwalletrpc.ChangePassphraseRequest_PUBLIC
	newPass := []byte("walletdiff-password-2")
	call(p, "ChangePassphrase(priv,wrong)", change(
		priv, []byte("nope-nope-nope"), newPass,
	))
	call(p, "ChangePassphrase(priv)", change(priv, walletPassword, newPass))
	call(p, "SignTransaction(oldpass)", sign(unsigned, walletPassword))
	call(p, "SignTransaction(newpass)", sign(unsigned, newPass))
	call(p, "ChangePassphrase(priv,back)", change(
		priv, newPass, walletPassword,
	))
	pubPass := walletcore.PublicWalletPassphrase
	call(p, "ChangePassphrase(pub,wrong)", change(
		pub, []byte("public"), []byte("public2"),
	))
	call(p, "ChangePassphrase(pub)", change(
		pub, pubPass, []byte("public2"),
	))
	call(p, "ChangePassphrase(pub,back)", change(
		pub, []byte("public2"), pubPass,
	))

	p.setStep("restart")
	p.restartBoth()
	p.checkState()
	call(p, "NextAddress(0,ext)", nextAddress(0, extKind))
	call(p, "NextAddress(1,int)", nextAddress(1, intKind))
}
