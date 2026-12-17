package waved

import (
	"bytes"
	"context"
	"fmt"
	"testing"

	"github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcwallet/rpc/walletrpc"
	"github.com/btcsuite/btcwallet/waddrmgr"
	"github.com/btcsuite/btcwallet/walletdb"
	"github.com/lightninglabs/wavelength/walletcore"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// TestBtcwalletImportPrivateKey checks that even on an already unlocked
// wallet, the RPC needs the correct passphrase and imports a spendable
// key, rather than registering just the public key for tracking.
func TestBtcwalletImportPrivateKey(t *testing.T) {
	t.Parallel()

	p, pass := newNativeWalletRPC(t)
	w, err := p.nativeWallet()
	require.NoError(t, err)

	for _, compressed := range []bool{false, true} {
		key, err := btcec.NewPrivateKey()
		require.NoError(t, err)
		wif, err := btcutil.NewWIF(key, w.ChainParams, compressed)
		require.NoError(t, err)

		req := &walletrpc.ImportPrivateKeyRequest{
			Account:       waddrmgr.ImportedAddrAccount,
			PrivateKeyWif: wif.String(),
			Passphrase:    bytes.Clone(pass),
			Rescan:        compressed,
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		_, err = p.ImportPrivateKey(ctx, req)
		require.Equal(t, codes.Canceled, status.Code(err))
		require.Equal(t, make([]byte, len(pass)), req.Passphrase)

		req.Passphrase = []byte("not the wallet password")
		_, err = p.ImportPrivateKey(t.Context(), req)
		require.Equal(t, codes.InvalidArgument, status.Code(err))

		req.Passphrase = bytes.Clone(pass)
		_, err = p.ImportPrivateKey(t.Context(), req)
		require.NoError(t, err)

		pk, err := address.NewAddressPubKey(
			wif.SerializePubKey(), w.ChainParams,
		)
		require.NoError(t, err)
		addr := pk.AddressPubKeyHash()
		err = walletdb.View(
			w.Database(),
			func(tx walletdb.ReadTx) error {
				ns := tx.ReadBucket(waddrmgr.NamespaceKey)
				a, err := w.AddressStore().Address(ns, addr)
				if err != nil {
					return err
				}

				pub, ok := a.(waddrmgr.ManagedPubKeyAddress)
				require.True(t, ok)
				require.True(t, pub.Imported())
				priv, err := pub.PrivKey()
				if err != nil {
					return err
				}
				require.Equal(
					t, key.Serialize(), priv.Serialize(),
				)

				return nil
			},
		)
		require.NoError(t, err)
	}
}

// TestCommittedImportError distinguishes a failure after the durable
// write from a cancellation that prevented the write.
func TestCommittedImportError(t *testing.T) {
	t.Parallel()

	for _, step := range []error{
		walletcore.ErrImportWatch, walletcore.ErrImportRescan,
	} {
		for _, cause := range []error{
			context.Canceled, context.DeadlineExceeded,
		} {
			err := nativeAccountError(
				fmt.Errorf("%w: %w", step, cause),
			)
			require.Equal(
				t, codes.FailedPrecondition, status.Code(err),
			)
			require.Equal(
				t, step.Error(), status.Convert(err).Message(),
			)
		}
	}
}
