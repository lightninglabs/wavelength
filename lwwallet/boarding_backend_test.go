package lwwallet

import (
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btclog/v2"
	"github.com/btcsuite/btcwallet/waddrmgr"
	"github.com/lightninglabs/wavelength/lib/arkscript"
	fn "github.com/lightningnetwork/lnd/fn/v2"
	"github.com/stretchr/testify/require"
)

// TestBoardingBackendDuplicateImportRestoresTracking verifies restart recovery
// for lwwallet's in-memory boarding-address filter. btcwallet persists the
// imported script, but the address filter starts empty after process restart,
// so duplicate imports must still repopulate it.
func TestBoardingBackendDuplicateImportRestoresTracking(t *testing.T) {
	t.Parallel()

	var seed [32]byte
	for i := range seed {
		seed[i] = byte(i + 1)
	}

	esplora := newTestEsplora(t)

	w, err := New(Config{
		Seed:           seed[:],
		WalletPassword: []byte("test-wallet-password"),
		EsploraURL:     esplora.URL,
		ChainParams:    &chaincfg.RegressionNetParams,
		PollInterval:   time.Hour,
		RecoveryWindow: 10,
		DBDir:          t.TempDir(),
		Log:            fn.None[btclog.Logger](),
	})
	require.NoError(t, err)
	require.NoError(t, w.Start())
	t.Cleanup(w.Stop)

	privKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	script := &waddrmgr.Tapscript{
		Type:          waddrmgr.TaprootFullKeyOnly,
		FullOutputKey: privKey.PubKey(),
	}

	backend := w.BoardingBackend()
	addr, err := backend.ImportTaprootScript(t.Context(), script)
	require.NoError(t, err)
	require.Contains(t, backend.SnapshotAddrs(), addr.String())

	backend.Mu.Lock()
	for key := range backend.ImportedAddrs {
		delete(backend.ImportedAddrs, key)
	}
	backend.Mu.Unlock()

	duplicateAddr, err := backend.ImportTaprootScript(t.Context(), script)
	require.NoError(t, err)
	require.Equal(t, addr.String(), duplicateAddr.String())
	require.Contains(t, backend.SnapshotAddrs(), addr.String())

	// Real boarding scripts carry both leaves and a cached signing
	// root. Exercise the managed wallet's KVDB encode/decode path.
	operator, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	tree, err := arkscript.VTXOTapScript(
		privKey.PubKey(), operator.PubKey(), 144,
	)
	require.NoError(t, err)
	outputKey, err := tree.TaprootKey()
	require.NoError(t, err)
	root := append([]byte(nil), tree.RootHash...)
	require.Len(t, root, 32)
	for range 2 {
		addr, err := backend.ImportTaprootScript(t.Context(), tree)
		require.NoError(t, err)
		require.Equal(
			t, schnorr.SerializePubKey(outputKey),
			addr.ScriptAddress(),
		)
		require.Equal(t, root, tree.RootHash)
		require.Contains(t, backend.SnapshotAddrs(), addr.String())
	}
}
