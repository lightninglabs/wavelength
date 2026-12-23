//go:build walletdiff

package difftest

import (
	"context"
	"fmt"
	"testing"

	"github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	btcwalletrpc "github.com/btcsuite/btcwallet/rpc/walletrpc"
	"github.com/stretchr/testify/require"
)

// TestWalletDiffImportRescan imports keys that already hold coins buried
// under later blocks, with a rescan, and checks that both wallets find the
// coins and keep following the chain afterwards.
func TestWalletDiffImportRescan(t *testing.T) {
	forEachConfig(t, "importrescan", runImportRescan)
}

// runImportRescan is the import-rescan scenario on one configuration.
func runImportRescan(t *testing.T, p *pair) {
	p.setStep("create")
	p.startFresh("wallet")
	o, _ := call(p, "NextAddress(0,ext)", nextAddress(0, extKind))
	p.env.h.Faucet(o.Address, btcutil.Amount(10_000_000))
	p.mine(1)
	p.checkState()

	for i := 0; i < 3; i++ {
		p.setStep("import %d", i)
		wif := importKey(t, fmt.Sprintf("%s/rescan/%d", p.cfg, i))
		pkh, err := address.NewAddressPubKeyHash(
			address.Hash160(wif.SerializePubKey()),
			&chaincfg.RegressionNetParams,
		)
		require.NoError(t, err)
		p.env.h.Faucet(pkh.EncodeAddress(), btcutil.Amount(
			5_000_000+int64(i),
		))
		p.mine(3)

		call(p, "ImportPrivateKey(rescan)", func(ctx context.Context,
			d *daemon) (*btcwalletrpc.ImportPrivateKeyResponse,
			error) {

			return d.wallet.ImportPrivateKey(
				ctx, &btcwalletrpc.ImportPrivateKeyRequest{
					Passphrase:    walletPassword,
					Account:       importedAccount,
					PrivateKeyWif: wif.String(),
					Rescan:        true,
				},
			)
		})
		p.mine(1)
		p.checkState()
	}
}
