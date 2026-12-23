//go:build walletdiff

package difftest

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"testing"
	"time"

	"github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

// bitcoind sends one raw RPC to the harness bitcoind.
func (e *chainEnv) bitcoind(t *testing.T, method string,
	params ...any) json.RawMessage {

	t.Helper()

	client, err := e.h.BitcoinRPCClient()
	require.NoError(t, err)
	defer client.Shutdown()

	raw := make([]json.RawMessage, 0, len(params))
	for _, p := range params {
		b, err := json.Marshal(p)
		require.NoError(t, err)
		raw = append(raw, b)
	}
	res, err := client.RawRequest(method, raw)
	require.NoError(t, err, "bitcoind %s", method)

	return res
}

// minerAddress is a fixed address outside every wallet that receives the
// rewards of blocks the harness builds by hand.
func minerAddress(t *testing.T) string {
	t.Helper()

	addr, err := address.NewAddressWitnessPubKeyHash(
		destScript("miner")[2:], &chaincfg.RegressionNetParams,
	)
	require.NoError(t, err)

	return addr.EncodeAddress()
}

// generateBlock mines one block holding exactly the given transactions, in
// order, whatever the mempool holds. It returns the block hash.
func (e *chainEnv) generateBlock(t *testing.T, txs ...*wire.MsgTx) string {
	t.Helper()

	hexes := make([]string, 0, len(txs))
	for _, tx := range txs {
		var buf bytes.Buffer
		require.NoError(t, tx.Serialize(&buf))
		hexes = append(hexes, hex.EncodeToString(buf.Bytes()))
	}

	var res struct {
		Hash string `json:"hash"`
	}
	raw := e.bitcoind(t, "generateblock", minerAddress(t), hexes)
	require.NoError(t, json.Unmarshal(raw, &res))

	return res.Hash
}

// invalidateTip disconnects the best depth blocks. Their transactions return
// to bitcoind's mempool unless they conflict with it.
func (e *chainEnv) invalidateTip(t *testing.T, depth int) {
	t.Helper()

	tip := int64(e.h.BlockCount())
	fork := tip - int64(depth)
	e.bitcoind(t, "invalidateblock", e.h.BlockHash(fork+1))
	require.Eventually(t, func() bool {
		return int64(e.h.BlockCount()) == fork
	}, time.Minute, 100*time.Millisecond)
}

// mempoolHas reports whether bitcoind's mempool holds a transaction.
func (e *chainEnv) mempoolHas(t *testing.T, txid string) bool {
	t.Helper()

	for _, id := range e.h.MempoolTxIDs() {
		if id == txid {
			return true
		}
	}

	return false
}

// decodeTx parses a serialized transaction.
func decodeTx(t *testing.T, raw []byte) *wire.MsgTx {
	t.Helper()

	tx := wire.NewMsgTx(2)
	require.NoError(t, tx.Deserialize(bytes.NewReader(raw)))

	return tx
}
