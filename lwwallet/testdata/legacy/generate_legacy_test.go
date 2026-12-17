// Copy this file into lwwallet at 2b8fa80a36a71d542c465ad3465c2e55cf4209c6.
// Run go test ./lwwallet -run '^TestWriteLegacyWallets$' -count=1 -v.
// Only synthetic regtest keys are used. Never fund these wallets.
package lwwallet

import (
	"bytes"
	"compress/gzip"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	btcwalletbase "github.com/btcsuite/btcwallet/wallet"
	"github.com/btcsuite/btcwallet/walletdb"
	"github.com/btcsuite/btcwallet/wtxmgr"
	"os"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/lightninglabs/wavelength/lib/arkscript"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/stretchr/testify/require"
)

// TestWriteLegacyWallets saves both legacy databases after a full tree
// import. Generate these with the old loader and its original dependencies.
func TestWriteLegacyWallets(t *testing.T) {
	server := newTestEsplora(t)
	for _, backend := range testWalletDBBackends {
		cfg := testWalletConfig(
			server.URL, t.TempDir(), bytes.Repeat([]byte{7}, 32),
			[]byte("upgrade-test"),
		)
		cfg.DBBackend = backend
		w, err := New(cfg)
		require.NoError(t, err)
		require.NoError(t, w.Start())
		key, err := w.DeriveKey(t.Context(), keychain.KeyLocator{
			Family: keychain.KeyFamilyNodeKey,
		})
		require.NoError(t, err)
		operator, _ := btcec.PrivKeyFromBytes([]byte{3})
		tree, err := arkscript.VTXOTapScript(
			key.PubKey, operator.PubKey(), 144,
		)
		require.NoError(t, err)
		require.Len(t, tree.RootHash, 32)
		addr, err := w.BoardingBackend().ImportTaprootScript(
			t.Context(), tree,
		)
		require.NoError(t, err)
		t.Logf("%s identity=%x address=%s", backend,
			key.PubKey.SerializeCompressed(), addr)
		script, err := txscript.PayToAddrScript(addr)
		require.NoError(t, err)
		fundLegacyTree(t, w, script)
		w.Stop()

		path, err := walletDBPath(cfg)
		require.NoError(t, err)
		db, err := os.ReadFile(path)
		require.NoError(t, err)
		out, err := os.Create(backend + ".gz")
		require.NoError(t, err)
		writer := gzip.NewWriter(out)
		_, err = writer.Write(db)
		require.NoError(t, err)
		require.NoError(t, writer.Close())
		require.NoError(t, out.Close())
	}
}

// fundLegacyTree creates a synthetic regtest credit for the imported tree.
func fundLegacyTree(t *testing.T, w *Wallet,
	pkScript []byte) wire.OutPoint {

	t.Helper()

	const amount = 1_000_000
	tx := &wire.MsgTx{
		TxIn: []*wire.TxIn{
			{},
		},
		TxOut: []*wire.TxOut{
			wire.NewTxOut(amount, pkScript),
		},
	}

	internal, ok := w.BtcWallet.InternalWallet().(*btcwalletbase.Wallet)
	require.True(t, ok, "unexpected internal wallet type")

	var buf bytes.Buffer
	require.NoError(t, tx.Serialize(&buf))
	rec, err := wtxmgr.NewTxRecord(buf.Bytes(), time.Unix(1, 0))
	require.NoError(t, err)

	block := &wtxmgr.BlockMeta{
		Block: wtxmgr.Block{
			Hash:   *chaincfg.RegressionNetParams.GenesisHash,
			Height: 0,
		},
		Time: time.Unix(1, 0),
	}

	require.NoError(
		t,
		walletdb.Update(
			internal.Database(),
			func(dbtx walletdb.ReadWriteTx) error {
				ns := dbtx.ReadWriteBucket([]byte("wtxmgr"))
				if err := internal.TxStore.InsertTx(
					ns, rec, block,
				); err != nil {
					return err
				}

				return internal.TxStore.AddCredit(
					ns, rec, block, 0, false,
				)
			},
		),
	)

	return wire.OutPoint{Hash: tx.TxHash(), Index: 0}
}
