package lwwallet

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btclog/v2"
	"github.com/btcsuite/btcwallet/wallet"
	fn "github.com/lightningnetwork/lnd/fn/v2"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/stretchr/testify/require"
)

// TestWalletStopDuringSync holds the wallet one block behind while the
// backend shuts down. Pending readers must not outlive the poller.
func TestWalletStopDuringSync(t *testing.T) {
	server := newTestEsplora(t)
	cfg := testWalletConfig(
		server.URL, t.TempDir(),
		bytes.Repeat(
			[]byte{1}, 32,
		),
		[]byte("sync-stop-password"),
	)
	w, err := New(cfg)
	require.NoError(t, err)
	require.NoError(t, w.Start())
	w.tipPoller.mu.Lock()
	w.tipPoller.tipHeight++
	w.tipPoller.mu.Unlock()

	done := make(chan error, 1)
	go func() {
		done <- w.WaitForSync(t.Context())
	}()
	w.Stop()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)

	case <-time.After(5 * time.Second):
		t.Fatal("sync waiter did not exit on shutdown")
	}
	require.NoError(t, w.StopWallet())
	require.Error(t, w.StartWallet(t.Context()))
}

// newTestEsplora spins up a minimal Esplora stub that serves a static
// genesis-only chain, which is all wallet lifecycle tests need.
func newTestEsplora(t *testing.T) *httptest.Server {
	t.Helper()

	tipHash := chaincfg.RegressionNetParams.GenesisHash.String()
	genesis := chaincfg.RegressionNetParams.GenesisBlock
	handler := func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/blocks/tip/height":
			_, err := w.Write([]byte("0"))
			require.NoError(t, err)

		case "/block-height/0":
			_, err := w.Write([]byte(tipHash))
			require.NoError(t, err)

		case "/block/" + tipHash:
			err := json.NewEncoder(w).Encode(esploraBlock{
				ID:        tipHash,
				Height:    0,
				Timestamp: genesis.Header.Timestamp.Unix(),
			})
			require.NoError(t, err)

		case "/block/" + tipHash + "/header":
			// A genesis-only wallet has no later checkpoint to
			// stamp, so Manager locates the birthday by header.
			err := genesis.Header.Serialize(hex.NewEncoder(w))
			require.NoError(t, err)

		default:
			// Start-block discovery probes the wallet's
			// scripts; a genesis-only chain has seen none.
			if isScriptStatsPath(r.URL.Path) {
				_, _ = w.Write([]byte(emptyScriptStats))

				return
			}

			http.NotFound(w, r)
		}
	}
	esplora := httptest.NewServer(http.HandlerFunc(handler))
	t.Cleanup(esplora.Close)

	return esplora
}

// testWalletConfig returns a lifecycle-test config for the given
// database directory, seed, and password, using the platform's default
// wallet database backend.
func testWalletConfig(esploraURL, dbDir string, seed, password []byte) Config {
	return Config{
		Seed:           seed,
		WalletPassword: password,
		EsploraURL:     esploraURL,
		ChainParams:    &chaincfg.RegressionNetParams,
		PollInterval:   time.Hour,
		RecoveryWindow: 10,
		DBDir:          dbDir,
		Log:            fn.None[btclog.Logger](),
	}
}

// TestWalletCreateOpenLifecycle verifies the create/open contract: a
// seed creates the wallet database under the supplied passphrase, and
// subsequent opens need only the passphrase. Every supported wallet
// database backend has to satisfy the same contract, so the test runs
// once per backend the platform offers.
func TestWalletCreateOpenLifecycle(t *testing.T) {
	t.Parallel()

	for _, backend := range testWalletDBBackends {
		t.Run(backend, func(t *testing.T) {
			t.Parallel()

			testWalletCreateOpenLifecycle(t, backend)
		})
	}
}

// testWalletCreateOpenLifecycle drives the create/open contract against
// one wallet database backend.
func testWalletCreateOpenLifecycle(t *testing.T, backend string) {
	esplora := newTestEsplora(t)
	dbDir := t.TempDir()

	var seed [32]byte
	for i := range seed {
		seed[i] = byte(i + 1)
	}
	password := []byte("lifecycle-password")

	walletConfig := func(seed []byte) Config {
		cfg := testWalletConfig(esplora.URL, dbDir, seed, password)
		cfg.DBBackend = backend

		return cfg
	}

	// Opening before any wallet exists must fail loudly rather than
	// silently creating a wallet with a random seed.
	_, err := New(walletConfig(nil))
	require.ErrorIs(t, err, ErrWalletNotFound)

	// Create the wallet from the seed.
	exists, err := WalletExists(walletConfig(nil))
	require.NoError(t, err)
	require.False(t, exists)

	w, err := New(walletConfig(seed[:]))
	require.NoError(t, err)
	require.NoError(t, w.Start())

	// Derive a fixed key as a wallet identity fingerprint. DeriveKey
	// (unlike NewAddress) is deterministic for a fixed locator, so it
	// proves the reopened wallet is backed by the same seed.
	identityLoc := keychain.KeyLocator{
		Family: keychain.KeyFamilyNodeKey,
		Index:  0,
	}
	firstKey, err := w.DeriveKey(t.Context(), identityLoc)
	require.NoError(t, err)

	w.Stop()

	exists, err = WalletExists(walletConfig(nil))
	require.NoError(t, err)
	require.True(t, exists)

	// Re-creating over an existing wallet database must be refused:
	// btcwallet would silently ignore the new seed and open the old
	// wallet.
	_, err = New(walletConfig(seed[:]))
	require.ErrorIs(t, err, ErrWalletExists)

	// Reopen with the passphrase only and confirm it is the same
	// wallet by deriving the same address chain.
	w, err = New(walletConfig(nil))
	require.NoError(t, err)
	require.NoError(t, w.Start())
	t.Cleanup(w.Stop)

	reopenedKey, err := w.DeriveKey(t.Context(), identityLoc)
	require.NoError(t, err)
	require.Equal(
		t, firstKey.PubKey.SerializeCompressed(),
		reopenedKey.PubKey.SerializeCompressed(),
	)
}

// TestWalletWrongPasswordRetry verifies that a failed unlock (wrong
// private passphrase) closes the wallet database again so an immediate
// retry with the correct password succeeds instead of deadlocking on
// the database's exclusive lock. Every backend holds such a lock, so
// the test runs once per backend the platform offers.
func TestWalletWrongPasswordRetry(t *testing.T) {
	t.Parallel()

	for _, backend := range testWalletDBBackends {
		t.Run(backend, func(t *testing.T) {
			t.Parallel()

			testWalletWrongPasswordRetry(t, backend)
		})
	}
}

// testWalletWrongPasswordRetry drives the wrong-password retry against
// one wallet database backend.
func testWalletWrongPasswordRetry(t *testing.T, backend string) {
	esplora := newTestEsplora(t)
	dbDir := t.TempDir()

	var seed [32]byte
	for i := range seed {
		seed[i] = byte(i + 2)
	}
	password := []byte("correct-password")

	walletConfig := func(seed, password []byte) Config {
		cfg := testWalletConfig(esplora.URL, dbDir, seed, password)
		cfg.DBBackend = backend

		return cfg
	}

	w, err := New(walletConfig(seed[:], password))
	require.NoError(t, err)
	require.NoError(t, w.Start())
	w.Stop()

	// A wrong passphrase opens the database in New (the public
	// passphrase is static) and fails at Start when btcwallet
	// unlocks the private key material.
	w, err = New(walletConfig(nil, []byte("wrong-password")))
	require.NoError(t, err)
	err = w.Start()
	require.ErrorIs(t, err, wallet.ErrInvalidPassphrase)

	// The failed Start must have unwound cleanly: retrying with the
	// correct password would block on the database's file lock if the
	// database were still open.
	w, err = New(walletConfig(nil, password))
	require.NoError(t, err)
	require.NoError(t, w.Start())
	t.Cleanup(w.Stop)
}

// emptyScriptStats is the Esplora stats document for a script the index
// has never seen.
const emptyScriptStats = `{"chain_stats":{"tx_count":0},` +
	`"mempool_stats":{"tx_count":0}}`

// isScriptStatsPath reports whether path is an Esplora script stats probe,
// /scripthash/:hash with nothing after it.
func isScriptStatsPath(path string) bool {
	hash, ok := strings.CutPrefix(path, "/scripthash/")

	return ok && hash != "" && !strings.Contains(hash, "/")
}
