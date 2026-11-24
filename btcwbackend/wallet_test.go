//go:build !js || !wasm

package btcwbackend

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btclog/v2"
	basewallet "github.com/btcsuite/btcwallet/wallet"
	"github.com/btcsuite/btcwallet/walletdb"
	"github.com/lightninglabs/wavelength/lwwallet"
	"github.com/lightninglabs/wavelength/walletcore"
	"github.com/stretchr/testify/require"
)

// requireDBUnlocked checks the real file lock without waiting through
// the production timeout on a leaked handle.
func requireDBUnlocked(t *testing.T, dir, file string) {
	t.Helper()

	db, err := walletdb.Open(
		"bdb", filepath.Join(dir, file), true, time.Second, false,
	)
	require.NoError(t, err, file)
	require.NoError(t, db.Close())
}

// TestManagedWalletLifecycle exercises create, failed unlock and retry
// against a single caller-owned Neutrino service.
func TestManagedWalletLifecycle(t *testing.T) {
	// Give the offline regtest chain a fresh tip so the actual notifier
	// can start without waiting for a peer to mine a block.
	params := chaincfg.RegressionNetParams
	genesis := *params.GenesisBlock
	genesis.Header.Timestamp = time.Now().Truncate(time.Second)
	hash := genesis.BlockHash()
	params.GenesisBlock = &genesis
	params.GenesisHash = &hash

	dir := t.TempDir()
	svc, err := NewNeutrinoService(
		dir, &params, nil, nil, false, "", "", btclog.Disabled,
		WithoutGlobalDependencyLoggers(),
	)
	require.NoError(t, err)
	require.NoError(t, svc.Start(t.Context()))
	t.Cleanup(func() { require.NoError(t, svc.Stop()) })
	require.True(t, svc.ChainService().IsCurrent())

	cfg := Config{Config: walletcore.Config{
		ChainParams:    &params,
		DBDir:          dir,
		Birthday:       time.Now(),
		WalletPassword: []byte("test password"),
	}}
	_, err = NewWithNeutrino(cfg, svc)
	require.ErrorIs(t, err, ErrWalletNotFound)

	cfg.Seed = make([]byte, walletcore.SeedLen)
	w, err := NewWithNeutrino(cfg, svc)
	require.NoError(t, err)
	t.Cleanup(w.Stop)
	require.NotNil(t, w.ChainBackend())
	require.Nil(t, w.BoardingBackend())
	require.Nil(t, w.KeyRing())
	require.Nil(t, w.BtcWallet)
	require.Nil(t, w.Signer)

	// A status probe and a duplicate create must not take the lock.
	exists, err := WalletExists(cfg)
	require.NoError(t, err)
	require.True(t, exists)
	_, err = NewWithNeutrino(cfg, svc)
	require.ErrorIs(t, err, ErrWalletExists)
	w.Stop()
	requireDBUnlocked(t, dir, basewallet.WalletDBName)
	requireDBUnlocked(t, dir, hintCacheDBName)

	cfg.Seed = nil
	wrong := cfg
	wrong.WalletPassword = []byte("wrong password")
	w, err = NewWithNeutrino(wrong, svc)
	require.NoError(t, err)
	t.Cleanup(w.Stop)
	require.ErrorContains(t, w.Start(), "start btcwallet")
	require.Nil(t, w.BoardingBackend())
	require.Nil(t, w.KeyRing())
	requireDBUnlocked(t, dir, basewallet.WalletDBName)
	requireDBUnlocked(t, dir, hintCacheDBName)

	w, err = NewWithNeutrino(cfg, svc)
	require.NoError(t, err)
	t.Cleanup(w.Stop)
	require.NoError(t, w.Start())
	require.NotNil(t, w.KeyRing())
	require.NotNil(t, w.Signer)
	require.NotNil(t, w.BoardingBackend())
	require.Same(t, w.BtcWallet, w.BoardingBackend().BtcWallet)
	w.Stop()
	requireDBUnlocked(t, dir, basewallet.WalletDBName)
	requireDBUnlocked(t, dir, hintCacheDBName)

	// The shared service still owns its open database.
	_, err = svc.BestBlock()
	require.NoError(t, err)
}

// TestOwnedNeutrinoCleanup checks that a failed header import and a
// later backend construction failure do not lock out another attempt.
func TestOwnedNeutrinoCleanup(t *testing.T) {
	dir := t.TempDir()
	cfg := Config{
		Config: walletcore.Config{
			ChainParams:    &chaincfg.RegressionNetParams,
			DBDir:          dir,
			Seed:           make([]byte, walletcore.SeedLen),
			Birthday:       time.Now(),
			WalletPassword: []byte("test password"),
		},
		DisableGlobalLoggers: true,
		BlockHeadersSource:   filepath.Join(dir, "missing.blocks"),
		FilterHeadersSource:  filepath.Join(dir, "missing.filters"),
	}

	_, err := New(cfg)
	require.ErrorContains(t, err, "start neutrino service")
	requireDBUnlocked(t, dir, neutrinoDBName)

	cfg.BlockHeadersSource = ""
	cfg.FilterHeadersSource = ""
	cfg.FeeMinUpdateTimeout = DefaultFeeMaxUpdateTimeout
	_, err = New(cfg)
	require.ErrorContains(t, err, "create fee estimator")
	requireDBUnlocked(t, dir, basewallet.WalletDBName)
	requireDBUnlocked(t, dir, hintCacheDBName)
	requireDBUnlocked(t, dir, neutrinoDBName)

	cfg.FeeMinUpdateTimeout = 0
	cfg.Seed = nil
	w, err := New(cfg)
	require.NoError(t, err)
	t.Cleanup(w.Stop)

	// Simulate daemon shutdown before the notifier becomes current.
	require.NoError(t, w.ChainBackend().Stop())
	require.ErrorIs(t, w.Start(), errChainBackendStopped)
	requireDBUnlocked(t, dir, basewallet.WalletDBName)
	requireDBUnlocked(t, dir, hintCacheDBName)
	requireDBUnlocked(t, dir, neutrinoDBName)
}

// TestWalletExistsRefusesSQLiteWallet asserts that the probe refuses a
// directory holding a wallet written by lwwallet's SQLite backend.
// btcwallet only knows the BoltDB file name, so it would otherwise see
// an empty directory and create a second wallet beside the existing one.
// The zero-length file a failed first SQLite open leaves behind holds no
// wallet and must not block anything.
func TestWalletExistsRefusesSQLiteWallet(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		contents []byte
		wantErr  string
	}{{
		name:     "sqlite wallet",
		contents: []byte("database"),
		wantErr:  "lwwallet's SQLite backend",
	}, {
		name: "empty sqlite file",
	}}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			dbDir := t.TempDir()
			sqlitePath, _, err := lwwallet.SQLiteWalletDBExists(
				dbDir,
			)
			require.NoError(t, err)
			require.NoError(
				t, os.WriteFile(
					sqlitePath, tc.contents, 0600,
				),
			)

			exists, err := WalletExists(Config{
				Config: walletcore.Config{
					ChainParams: &chaincfg.
						RegressionNetParams,
					DBDir: dbDir,
				},
			})
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)

				return
			}

			require.NoError(t, err)
			require.False(t, exists)
			require.NoFileExists(
				t, filepath.Join(dbDir, "wallet.db"),
			)
		})
	}
}
