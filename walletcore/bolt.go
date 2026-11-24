//go:build !js || !wasm

package walletcore

import (
	"os"
	"path/filepath"
	"time"

	"github.com/btcsuite/btcwallet/wallet"
	"github.com/btcsuite/btcwallet/walletdb"
	_ "github.com/btcsuite/btcwallet/walletdb/bdb"
)

// OpenBolt opens the existing native store or creates it when a seed
// was explicitly supplied. Missing wallets must not be silently created.
func OpenBolt(dir string, create bool) (walletdb.DB, error) {
	const timeout = 60 * time.Second

	path := filepath.Join(dir, wallet.WalletDBName)
	if !create {
		return walletdb.Open("bdb", path, false, timeout, false)
	}

	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}

	return walletdb.Create("bdb", path, false, timeout, false)
}
