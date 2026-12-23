package swaprecovery

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"strings"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/ecdsa"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/lightningnetwork/lnd/lntypes"
)

const (
	// AssetTermsTag is the domain separation tag for receiver-signed
	// in-Ark Taproot Asset invoice terms.
	AssetTermsTag = "wavelength-in-ark-asset-terms-v1"

	// CompactSignatureLen is the exact length of a recoverable compact
	// ECDSA signature produced by ecdsa.SignCompact.
	CompactSignatureLen = 65
)

// AssetTermsMessage builds the canonical length-delimited message signed by
// the receiver's BOLT-11 invoice key to authenticate the asset reference,
// asset unit amount, receiver vHTLC public key, payment hash, and Bitcoin
// network without trusting the swap server.
func AssetTermsMessage(genesis chainhash.Hash, paymentHash lntypes.Hash,
	assetRef string, assetAmount uint64,
	receiverVHTLCPubKey []byte) ([]byte, error) {

	if genesis == (chainhash.Hash{}) {
		return nil, fmt.Errorf("genesis hash must be non-zero")
	}
	if paymentHash == (lntypes.Hash{}) {
		return nil, fmt.Errorf("payment hash must be non-zero")
	}
	canonicalRef := strings.ToLower(strings.TrimSpace(assetRef))
	if canonicalRef == "" {
		return nil, fmt.Errorf("asset ref is required")
	}
	if assetAmount == 0 {
		return nil, fmt.Errorf("asset amount must be positive")
	}
	if !btcec.IsCompressedPubKey(receiverVHTLCPubKey) {
		return nil, fmt.Errorf("receiver vHTLC pubkey must be a " +
			"33-byte compressed key")
	}
	parsedKey, err := btcec.ParsePubKey(receiverVHTLCPubKey)
	if err != nil {
		return nil, fmt.Errorf("parse receiver vHTLC pubkey: %w", err)
	}
	compressedKey := parsedKey.SerializeCompressed()

	var amountBuf [8]byte
	binary.BigEndian.PutUint64(amountBuf[:], assetAmount)

	msg := make([]byte, 0, 160+len(canonicalRef))
	msg = appendLengthPrefixed(msg, []byte(AssetTermsTag))
	msg = appendLengthPrefixed(msg, genesis[:])
	msg = appendLengthPrefixed(msg, paymentHash[:])
	msg = appendLengthPrefixed(msg, []byte(canonicalRef))
	msg = appendLengthPrefixed(msg, amountBuf[:])
	msg = appendLengthPrefixed(msg, compressedKey)

	return msg, nil
}

// VerifyAssetTermsSignature recovers the compressed signing public key from a
// compact ECDSA signature over SHA256(AssetTermsMessage(...)) and optionally
// verifies that it matches expectedInvoicePubKey (the BOLT-11 invoice
// destination pubkey).
func VerifyAssetTermsSignature(sig []byte,
	expectedInvoicePubKey *btcec.PublicKey, genesis chainhash.Hash,
	paymentHash lntypes.Hash, assetRef string, assetAmount uint64,
	receiverVHTLCPubKey []byte) (*btcec.PublicKey, error) {

	if len(sig) != CompactSignatureLen {
		return nil, fmt.Errorf("asset terms signature must be %d "+
			"bytes, got %d", CompactSignatureLen, len(sig))
	}

	msg, err := AssetTermsMessage(
		genesis, paymentHash, assetRef, assetAmount,
		receiverVHTLCPubKey,
	)
	if err != nil {
		return nil, err
	}

	digest := sha256.Sum256(msg)
	recovered, compressed, err := ecdsa.RecoverCompact(sig, digest[:])
	if err != nil {
		return nil, fmt.Errorf("recover asset terms signature: %w", err)
	}
	if !compressed {
		return nil, fmt.Errorf("asset terms signature must use " +
			"compressed pubkey recovery")
	}
	if expectedInvoicePubKey != nil &&
		!recovered.IsEqual(expectedInvoicePubKey) {
		return nil, fmt.Errorf("asset terms signature key does not " +
			"match invoice destination pubkey")
	}

	return recovered, nil
}

// appendLengthPrefixed appends a 4-byte big-endian length prefix followed by
// field bytes to dst.
func appendLengthPrefixed(dst, field []byte) []byte {
	var lenBuf [4]byte
	binary.BigEndian.PutUint32(lenBuf[:], uint32(len(field)))

	dst = append(dst, lenBuf[:]...)
	dst = append(dst, field...)

	return dst
}
