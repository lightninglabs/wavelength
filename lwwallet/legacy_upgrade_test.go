//go:build !js || !wasm

package lwwallet

import (
	"bytes"
	"compress/gzip"
	"encoding/hex"
	"io"
	"math"
	"os"
	"path/filepath"
	"testing"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcwallet/wallet"
	"github.com/lightninglabs/wavelength/lib/arkscript"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/stretchr/testify/require"
)

// TestLegacyWalletUpgrade opens databases written by the previous loader.
// The full tree in each wallet includes the redundant cached root. The
// managed wallet must find the original identity and its boarding credit.
func TestLegacyWalletUpgrade(t *testing.T) {
	t.Parallel()

	server := newTestEsplora(t)
	for _, backend := range testWalletDBBackends {
		t.Run(backend, func(t *testing.T) {
			cfg := testWalletConfig(
				server.URL, t.TempDir(), nil,
				[]byte("upgrade-test"),
			)
			cfg.DBBackend = backend
			path, err := walletDBPath(cfg)
			require.NoError(t, err)
			fixture, err := os.ReadFile(
				filepath.Join(
					"testdata", "legacy", backend+".gz",
				),
			)
			require.NoError(t, err)
			reader, err := gzip.NewReader(bytes.NewReader(fixture))
			require.NoError(t, err)
			db, err := io.ReadAll(reader)
			require.NoError(t, err)
			require.NoError(t, reader.Close())
			require.NoError(t, os.WriteFile(path, db, 0600))

			exists, err := WalletExists(cfg)
			require.NoError(t, err)
			require.True(t, exists)
			w, err := New(cfg)
			require.NoError(t, err)
			require.NoError(t, w.Start())
			t.Cleanup(w.Stop)

			ctx := t.Context()
			key, err := w.DeriveKey(ctx, keychain.KeyLocator{
				Family: keychain.KeyFamilyNodeKey,
			})
			require.NoError(t, err)
			const identity = "02fbc8fe1741938f86cdb1cb134924b7" +
				"c6e9bb5ad0887efc89928d5fdb13e9f201"
			pub := key.PubKey.SerializeCompressed()
			require.Equal(t, identity, hex.EncodeToString(pub))

			operator, _ := btcec.PrivKeyFromBytes([]byte{3})
			tree, err := arkscript.VTXOTapScript(
				key.PubKey, operator.PubKey(), 144,
			)
			require.NoError(t, err)
			output, err := tree.TaprootKey()
			require.NoError(t, err)
			script, err := txscript.PayToTaprootScript(output)
			require.NoError(t, err)

			native := w.BtcWallet.InternalWallet()
			coins, err := native.ListUnspent(ctx, wallet.UtxoQuery{
				MaxConfs: math.MaxInt32,
			})
			require.NoError(t, err)
			require.Len(t, coins, 1)
			require.EqualValues(t, 1_000_000, coins[0].Amount)
			require.Equal(t, script, coins[0].PkScript)
		})
	}
}
