//go:build !js || !wasm

package btcwbackend

import (
	"bytes"
	"context"
	"math"
	"testing"

	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/btcsuite/btclog/v2"
	basewallet "github.com/btcsuite/btcwallet/wallet"
	"github.com/lightninglabs/wavelength/walletcore"
	"github.com/lightningnetwork/lnd/lnwallet/btcwallet"
	"github.com/stretchr/testify/require"
)

// boardingWallet supplies managed wallet snapshots without a peer.
type boardingWallet struct {
	btcwallet.ManagedWallet

	synced bool
	query  basewallet.UtxoQuery
	utxos  []*basewallet.Utxo
	tx     basewallet.TxDetail
}

// SyncInfo reports whether wallet discovery has finished.
func (w *boardingWallet) SyncInfo(ctx context.Context) (*basewallet.SyncInfo,
	error) {

	return &basewallet.SyncInfo{Synced: w.synced}, ctx.Err()
}

// ListUnspent records the confirmation bounds sent to btcwallet.
func (w *boardingWallet) ListUnspent(ctx context.Context,
	query basewallet.UtxoQuery) ([]*basewallet.Utxo, error) {

	w.query = query

	return w.utxos, ctx.Err()
}

// GetTx returns the configured transaction only for its own hash.
func (w *boardingWallet) GetTx(ctx context.Context, hash chainhash.Hash) (
	*basewallet.TxDetail, error) {

	if w.tx.Hash != hash {
		return nil, basewallet.ErrTxNotFound
	}

	return &w.tx, ctx.Err()
}

// adapter wires just the read side of the boarding backend.
func (w *boardingWallet) adapter() *BoardingBackendAdapter {
	return &BoardingBackendAdapter{
		BoardingBackendBase: walletcore.BoardingBackendBase{
			Log: btclog.Disabled,
		},
		managed:     w,
		chainParams: &chaincfg.RegressionNetParams,
	}
}

// TestManagedListUnspent keeps watched outputs without depending on
// address conversion or the in-memory set of imported scripts.
func TestManagedListUnspent(t *testing.T) {
	t.Parallel()

	maturity := int32(chaincfg.RegressionNetParams.CoinbaseMaturity)
	w := &boardingWallet{utxos: []*basewallet.Utxo{{
		OutPoint: wire.OutPoint{
			Hash: chainhash.Hash{
				1,
			},
			Index: 3,
		},
		PkScript: []byte{
			0x51,
			0x20,
			0x42,
		},
		Amount:        123456789,
		Confirmations: 3,
	}, {
		Locked:        true,
		Confirmations: 4,
	}, {
		IsCoinbase:    true,
		Confirmations: maturity - 1,
	}, {
		IsCoinbase:    true,
		Confirmations: maturity,
	}}}
	b := w.adapter()
	ctx := t.Context()
	_, err := b.ListUnspent(ctx, 2, 0)
	require.ErrorContains(t, err, "btcwallet chain sync in progress")
	require.Zero(t, w.query)

	w.synced = true
	got, err := b.ListUnspent(ctx, 2, 0)
	require.NoError(t, err)
	require.Equal(t, basewallet.UtxoQuery{
		MinConfs: 2,
		MaxConfs: math.MaxInt32,
	}, w.query)
	require.Len(t, got, 2)
	require.Equal(t, w.utxos[0].OutPoint, got[0].Outpoint)
	require.Equal(t, w.utxos[0].PkScript, got[0].PkScript)
	require.Equal(t, w.utxos[0].Amount, got[0].Amount)
	require.Equal(t, w.utxos[0].Confirmations, got[0].Confirmations)
	require.Equal(t, maturity, got[1].Confirmations)
}

// TestManagedGetTransaction checks witness and confirmation metadata
// from a single managed wallet read.
func TestManagedGetTransaction(t *testing.T) {
	t.Parallel()

	tx := wire.NewMsgTx(2)
	tx.AddTxIn(
		wire.NewTxIn(
			&wire.OutPoint{
				Index: 1,
			},
			nil,
			wire.TxWitness{{1, 2}},
		),
	)
	tx.AddTxOut(wire.NewTxOut(100, []byte{0x51}))
	var buf bytes.Buffer
	require.NoError(t, tx.Serialize(&buf))

	w := &boardingWallet{tx: basewallet.TxDetail{
		Hash:  tx.TxHash(),
		RawTx: buf.Bytes(),
	}}
	b := w.adapter()
	ctx := t.Context()
	info, err := b.GetTransaction(ctx, tx.TxHash())
	require.NoError(t, err)
	require.Equal(t, tx.WitnessHash(), info.Tx.WitnessHash())
	require.Nil(t, info.BlockHash)
	require.Equal(t, int32(-1), info.BlockHeight)

	w.tx.Block = &basewallet.BlockDetails{
		Hash: chainhash.Hash{
			2,
		},
		Height: 3,
	}
	info, err = b.GetTransaction(ctx, tx.TxHash())
	require.NoError(t, err)
	require.Equal(t, &w.tx.Block.Hash, info.BlockHash)
	require.Equal(t, w.tx.Block.Height, info.BlockHeight)

	_, err = b.GetTransaction(ctx, chainhash.Hash{})
	require.ErrorContains(t, err, "not found in wallet")

	w.tx.RawTx = nil
	_, err = b.GetTransaction(ctx, tx.TxHash())
	require.ErrorContains(t, err, "decode transaction")
}
