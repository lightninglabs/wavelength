package swaps

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"io"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/lightninglabs/wavelength/lib/swaprecovery"
	"github.com/lightninglabs/wavelength/swaprpc"
	"github.com/lightningnetwork/lnd/lntypes"
)

const (
	swapRecoveryAuthTag = swaprecovery.OwnerProofTag

	swapRecoveryAuthList             = "list-recoverable-swaps"
	swapRecoveryAuthCreateIn         = "create-in-swap"
	swapRecoveryAuthRequestChannel   = "request-channel-id"
	swapRecoveryAuthRefundPayout     = "authorize-in-swap-refund-payout"
	swapRecoveryAuthPublishInArkHtlc = "publish-in-ark-htlc"

	swapRecoveryNonceLen = 16
)

// newSwapListOwnerProof scopes the retryable bearer proof to one server,
// network, and exact page request. The nonce is not a single-use challenge.
func newSwapListOwnerProof(ctx context.Context, daemon DaemonConn,
	clientKey, serverKey *btcec.PublicKey, genesis chainhash.Hash,
	pageSize uint32, pageToken []byte, timestampUnix int64) (
	*swaprpc.SwapOwnerProof, error) {

	if serverKey == nil {
		return nil, fmt.Errorf("recovery server identity is required")
	}

	return newSwapOwnerProof(
		ctx, daemon, clientKey, swapRecoveryAuthList, timestampUnix,
		serverKey.SerializeCompressed(), genesis[:],
		recoveryUint64Field(
			uint64(pageSize),
		),
		pageToken,
	)
}

// newPublishInArkHtlcOwnerProof signs the sender's owner proof for
// PublishInArkHtlc, binding the payment hash, funded vHTLC outpoint, carrier
// satoshi amount, and composed Taproot Asset root.
func newPublishInArkHtlcOwnerProof(ctx context.Context, daemon DaemonConn,
	clientKey *btcec.PublicKey, paymentHash lntypes.Hash,
	vhtlcOutpoint string, vhtlcAmountSat uint64, taprootAssetRoot [32]byte,
	timestampUnix int64) (*swaprpc.SwapOwnerProof, error) {

	if vhtlcOutpoint == "" {
		return nil, fmt.Errorf("vHTLC outpoint is required")
	}
	if vhtlcAmountSat == 0 {
		return nil, fmt.Errorf("vHTLC amount must be positive")
	}
	if taprootAssetRoot == ([32]byte{}) {
		return nil, fmt.Errorf("taproot asset root must be non-zero")
	}

	return newSwapOwnerProof(
		ctx, daemon, clientKey, swapRecoveryAuthPublishInArkHtlc,
		timestampUnix, paymentHash[:], []byte(vhtlcOutpoint),
		recoveryUint64Field(vhtlcAmountSat), taprootAssetRoot[:],
	)
}

// newSwapOwnerProof signs one swap recovery owner proof with the daemon
// identity key.
func newSwapOwnerProof(ctx context.Context, daemon DaemonConn,
	clientKey *btcec.PublicKey, kind string, timestampUnix int64,
	fields ...[]byte) (*swaprpc.SwapOwnerProof, error) {

	if daemon == nil {
		return nil, fmt.Errorf("daemon connection is required")
	}
	if clientKey == nil {
		return nil, fmt.Errorf("client identity key is required")
	}
	if timestampUnix < 0 {
		return nil, fmt.Errorf("owner proof timestamp must be " +
			"non-negative")
	}

	nonce := make([]byte, swapRecoveryNonceLen)
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, fmt.Errorf("generate owner proof nonce: %w", err)
	}

	clientKeyBytes := clientKey.SerializeCompressed()
	msg := swapRecoveryAuthMessage(
		kind, clientKeyBytes, timestampUnix, nonce, fields...,
	)
	sig, err := daemon.SignIdentitySchnorr(
		ctx, msg, []byte(swapRecoveryAuthTag),
	)
	if err != nil {
		return nil, fmt.Errorf("sign owner proof: %w", err)
	}
	if len(sig) != 64 {
		return nil, fmt.Errorf("owner proof signature must be 64 bytes")
	}

	return &swaprpc.SwapOwnerProof{
		ClientIdentityPubkey: clientKeyBytes,
		TimestampUnix:        timestampUnix,
		Nonce:                nonce,
		Signature:            sig,
	}, nil
}

// swapRecoveryAuthMessage builds the length-delimited message signed by the
// daemon identity key for swap recovery ownership.
func swapRecoveryAuthMessage(kind string, clientIdentity []byte,
	timestamp int64, nonce []byte, fields ...[]byte) []byte {

	msg := make([]byte, 0, 128)
	msg = appendRecoveryField(msg, []byte(kind))
	msg = appendRecoveryField(msg, clientIdentity)

	var ts [8]byte
	binary.BigEndian.PutUint64(ts[:], uint64(timestamp))
	msg = appendRecoveryField(msg, ts[:])
	msg = appendRecoveryField(msg, nonce)

	for _, field := range fields {
		msg = appendRecoveryField(msg, field)
	}

	return msg
}

// appendRecoveryField adds one length-prefixed field to the signed recovery
// message so adjacent fields cannot be reinterpreted.
func appendRecoveryField(msg []byte, field []byte) []byte {
	var lenBuf [4]byte
	binary.BigEndian.PutUint32(lenBuf[:], uint32(len(field)))

	msg = append(msg, lenBuf[:]...)
	msg = append(msg, field...)

	return msg
}

// recoveryUint64Field encodes numeric RPC fields in the recovery auth message.
func recoveryUint64Field(v uint64) []byte {
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], v)

	return buf[:]
}
