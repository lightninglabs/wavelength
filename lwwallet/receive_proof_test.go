package lwwallet

import (
	"bytes"
	"testing"

	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/lightninglabs/wavelength/indexer"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/stretchr/testify/require"
)

// TestRestoredReceiveProof signs with a persisted OOR descriptor on a
// fresh wallet restored from the same seed. No new receive key should
// be allocated just to answer an incoming transfer query.
func TestRestoredReceiveProof(t *testing.T) {
	t.Parallel()

	const family = keychain.KeyFamily(987_200)
	server := newTestEsplora(t)
	open := func() *Wallet {
		cfg := testWalletConfig(
			server.URL, t.TempDir(),
			bytes.Repeat(
				[]byte{9}, 32,
			),
			[]byte("proof-test"),
		)
		w, err := New(cfg)
		require.NoError(t, err)
		require.NoError(t, w.Start())
		t.Cleanup(w.Stop)

		return w
	}

	ctx := t.Context()
	original := open()
	desc, err := original.DeriveNextKey(ctx, family)
	require.NoError(t, err)

	restored := open()
	signer := indexer.NewKeyRingSchnorrSigner(restored.KeyRing(), *desc)
	message := []byte("offline receive query")
	tag := []byte("test-receive-proof")
	raw, err := signer.SignSchnorrMessage(ctx, nil, message, tag)
	require.NoError(t, err)
	sig, err := schnorr.ParseSignature(raw)
	require.NoError(t, err)
	digest := chainhash.TaggedHash(tag, message)
	require.True(t, sig.Verify(digest[:], desc.PubKey))

	next, err := restored.DeriveNextKey(ctx, family)
	require.NoError(t, err)
	require.Equal(t, desc.KeyLocator, next.KeyLocator)
}
