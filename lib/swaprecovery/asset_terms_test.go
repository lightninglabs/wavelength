package swaprecovery

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"testing"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/ecdsa"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/stretchr/testify/require"
)

func TestAssetTermsSignature(t *testing.T) {
	t.Parallel()

	invoicePriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	otherPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	receiverVHTLCPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	attackerVHTLCPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	genesis := *chaincfg.RegressionNetParams.GenesisHash
	paymentHash := lntypes.Hash{0x11, 0x22, 0x33}
	assetRef := "tapr1qqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqq" +
		"qqqqqqqqqqqqqq5z0q8h"
	assetAmount := uint64(42_000)
	receiverKey := receiverVHTLCPriv.PubKey().SerializeCompressed()

	msg, err := AssetTermsMessage(
		genesis, paymentHash, assetRef, assetAmount, receiverKey,
	)
	require.NoError(t, err)

	digest := sha256.Sum256(msg)
	sig := ecdsa.SignCompact(invoicePriv, digest[:], true)

	// Valid verification with expected pubkey and key-recovery-only mode.
	got, err := VerifyAssetTermsSignature(
		sig, invoicePriv.PubKey(), genesis, paymentHash, assetRef,
		assetAmount, receiverKey,
	)
	require.NoError(t, err)
	require.True(t, got.IsEqual(invoicePriv.PubKey()))

	gotAny, err := VerifyAssetTermsSignature(
		sig, nil, genesis, paymentHash, assetRef, assetAmount,
		receiverKey,
	)
	require.NoError(t, err)
	require.True(t, gotAny.IsEqual(invoicePriv.PubKey()))

	// Wrong invoice pubkey must fail.
	_, err = VerifyAssetTermsSignature(
		sig, otherPriv.PubKey(), genesis, paymentHash, assetRef,
		assetAmount, receiverKey,
	)
	require.Error(t, err)

	// Inflated amount must fail.
	_, err = VerifyAssetTermsSignature(
		sig, invoicePriv.PubKey(), genesis, paymentHash, assetRef,
		assetAmount*10, receiverKey,
	)
	require.Error(t, err)

	// Substituted receiver vHTLC pubkey must fail.
	_, err = VerifyAssetTermsSignature(
		sig, invoicePriv.PubKey(), genesis, paymentHash, assetRef,
		assetAmount, attackerVHTLCPriv.PubKey().SerializeCompressed(),
	)
	require.Error(t, err)

	// Different network genesis must fail.
	_, err = VerifyAssetTermsSignature(
		sig, invoicePriv.PubKey(), *chaincfg.MainNetParams.GenesisHash,
		paymentHash, assetRef, assetAmount, receiverKey,
	)
	require.Error(t, err)

	// Uncompressed compact recovery flag must fail.
	uncompressedSig := ecdsa.SignCompact(invoicePriv, digest[:], false)
	_, err = VerifyAssetTermsSignature(
		uncompressedSig, invoicePriv.PubKey(), genesis, paymentHash,
		assetRef, assetAmount, receiverKey,
	)
	require.Error(t, err)

	// Different asset ref must fail.
	_, err = VerifyAssetTermsSignature(
		sig, invoicePriv.PubKey(), genesis, paymentHash, assetRef+"x",
		assetAmount, receiverKey,
	)
	require.Error(t, err)
}

// TestAssetTermsMessageVector pins the exact byte layout of AssetTermsMessage
// so client and swap-server builds cannot silently drift across versions.
func TestAssetTermsMessageVector(t *testing.T) {
	t.Parallel()

	genesis := *chaincfg.RegressionNetParams.GenesisHash
	paymentHash := lntypes.Hash{0x01, 0x02, 0x03, 0x04}
	assetRef := "tapr1test"
	const assetAmount uint64 = 0x0102030405060708
	_, pub := btcec.PrivKeyFromBytes(bytes.Repeat([]byte{0x07}, 32))
	receiverKey := pub.SerializeCompressed()

	got, err := AssetTermsMessage(
		genesis, paymentHash, assetRef, assetAmount, receiverKey,
	)
	require.NoError(t, err)

	// len(tag)=32 || "wavelength-in-ark-asset-terms-v1"
	// || len(genesis)=32 || genesis
	// || len(paymentHash)=32 || paymentHash
	// || len(assetRef)=9 || "tapr1test"
	// || len(assetAmount)=8 || uint64_be(0x0102030405060708)
	// || len(receiverKey)=33 || receiverKey.
	const wantHex = "00000020" +
		"776176656c656e6774682d696e2d6172" +
		"6b2d61737365742d7465726d732d7631" +
		"00000020" +
		"06226e46111a0b59caaf126043eb5bbf" +
		"28c34f3a5e332a1fc7b2b73cf188910f" +
		"00000020" +
		"01020304000000000000000000000000" +
		"00000000000000000000000000000000" +
		"00000009746170723174657374" +
		"000000080102030405060708" +
		"00000021" +
		"02989c0b76cb563971fdc9bef31ec06c" +
		"3560f3249d6ee9e5d83c57625596e05f6f"

	require.Equal(t, wantHex, hex.EncodeToString(got))
}
