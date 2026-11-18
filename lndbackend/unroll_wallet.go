package lndbackend

import (
	"bytes"
	"context"
	"fmt"
	"time"

	"github.com/btcsuite/btcd/psbt/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightninglabs/lndclient"
	"github.com/lightninglabs/wavelength/wallet"
	"github.com/lightningnetwork/lnd/lnrpc"
	"github.com/lightningnetwork/lnd/lnrpc/walletrpc"
	"github.com/lightningnetwork/lnd/lnwallet/chainfee"
)

// UnrollWallet composes the LND-backed signing/key-derivation wallet with the
// boarding backend's account-scoped UTXO, PSBT, and lease operations for
// unilateral exit and CPFP fee management.
type UnrollWallet struct {
	*ClientWallet
	BoardingBackend *BoardingBackend

	// OnWalletScript is optionally invoked whenever NewWalletPkScript mints
	// a taproot destination script so accounting can recognize it.
	OnWalletScript func(context.Context, []byte)
}

// NewUnrollWallet constructs an UnrollWallet from LND RPC clients.
func NewUnrollWallet(signer lndclient.SignerClient,
	walletKit lndclient.WalletKitClient, chainKit lndclient.ChainKitClient,
	opts ...Option) *UnrollWallet {

	return &UnrollWallet{
		ClientWallet: NewClientWallet(signer, walletKit),
		BoardingBackend: NewBoardingBackend(
			walletKit, chainKit, opts...,
		),
	}
}

// ListUnspent returns UTXOs from the boarding backend's configured LND wallet
// account only.
func (w *UnrollWallet) ListUnspent(ctx context.Context, minConfs,
	maxConfs int32) ([]*wallet.Utxo, error) {

	return w.BoardingBackend.ListUnspentWalletAccount(
		ctx, minConfs, maxConfs,
	)
}

// FeeInputConfirmed verifies the selected LND coin against the active chain.
func (w *UnrollWallet) FeeInputConfirmed(ctx context.Context,
	outpoint wire.OutPoint) (bool, error) {

	return w.BoardingBackend.FeeInputConfirmed(ctx, outpoint)
}

// NewWalletPkScript returns a fresh wallet-managed taproot pkScript suitable
// for change and sweep outputs.
func (w *UnrollWallet) NewWalletPkScript(ctx context.Context) ([]byte, error) {
	addr, err := w.BoardingBackend.WalletKit().NextAddr(
		ctx, w.BoardingBackend.Account(),
		walletrpc.AddressType_TAPROOT_PUBKEY, true,
	)
	if err != nil {
		return nil, fmt.Errorf("LND NextAddr: %w", err)
	}

	pkScript, err := txscript.PayToAddrScript(addr)
	if err != nil {
		return nil, fmt.Errorf("pay to addr script: %w", err)
	}

	if w.OnWalletScript != nil {
		w.OnWalletScript(ctx, pkScript)
	}

	return pkScript, nil
}

// FinalizePsbt signs and finalizes a PSBT using LND's WalletKit.
func (w *UnrollWallet) FinalizePsbt(ctx context.Context, packetBytes []byte) (
	*wire.MsgTx, error) {

	packet, err := psbt.NewFromRawBytes(
		bytes.NewReader(packetBytes), false,
	)
	if err != nil {
		return nil, fmt.Errorf("parse PSBT: %w", err)
	}

	_, finalTx, err := w.BoardingBackend.WalletKit().FinalizePsbt(
		ctx, packet, w.BoardingBackend.Account(),
	)
	if err != nil {
		return nil, fmt.Errorf("LND FinalizePsbt: %w", err)
	}

	return finalTx, nil
}

// SignInputs signs and finalizes the inputs whose derivation info lnd can
// derive, and leaves every other input as it is.
func (w *UnrollWallet) SignInputs(ctx context.Context,
	packet *psbt.Packet) error {

	signed, err := w.BoardingBackend.WalletKit().SignPsbt(ctx, packet)
	if err != nil {
		return fmt.Errorf("LND SignPsbt: %w", err)
	}
	if err := finalizeSignedInputs(signed); err != nil {
		return err
	}
	*packet = *signed

	return nil
}

// FundPsbt funds and finalizes a fanout transaction through LND WalletKit.
func (w *UnrollWallet) FundPsbt(ctx context.Context, packetBytes []byte,
	feeRateSatPerVByte int64, lockID wallet.LockID,
	lockExpiry time.Duration) (*wire.MsgTx, error) {

	packet, err := psbt.NewFromRawBytes(
		bytes.NewReader(packetBytes), false,
	)
	if err != nil {
		return nil, fmt.Errorf("parse PSBT: %w", err)
	}
	_, err = w.FundTemplate(
		ctx, packet, chainfee.SatPerKWeight(feeRateSatPerVByte*250),
		lockID, lockExpiry,
	)
	if err != nil {
		return nil, err
	}

	var buf bytes.Buffer
	if err := packet.Serialize(&buf); err != nil {
		return nil, fmt.Errorf("serialize funded PSBT: %w", err)
	}

	return w.FinalizePsbt(ctx, buf.Bytes())
}

// FundTemplate adds wallet inputs and change to an outputs-only template
// without signing it, and leases the inputs under lockID. It returns the
// change output's index, or -1 when the template needs no change.
func (w *UnrollWallet) FundTemplate(ctx context.Context, packet *psbt.Packet,
	feeRate chainfee.SatPerKWeight, lockID wallet.LockID,
	lockExpiry time.Duration) (int32, error) {

	var template bytes.Buffer
	if err := packet.Serialize(&template); err != nil {
		return 0, fmt.Errorf("serialize PSBT template: %w", err)
	}
	req := &walletrpc.FundPsbtRequest{
		Template: &walletrpc.FundPsbtRequest_Psbt{
			Psbt: template.Bytes(),
		},
		Fees: &walletrpc.FundPsbtRequest_SatPerKw{
			SatPerKw: uint64(feeRate),
		},
		Account:  w.BoardingBackend.Account(),
		MinConfs: 1,
		CoinSelectionStrategy: lnrpc.
			CoinSelectionStrategy_STRATEGY_LARGEST,
		CustomLockId:          lockID[:],
		LockExpirationSeconds: uint64(lockExpiry.Seconds()),
	}

	if w.BoardingBackend.IsDefaultAccount() {
		req.ChangeType =
			walletrpc.ChangeAddressType_CHANGE_ADDRESS_TYPE_P2TR
	}

	funded, changeIndex, _, err := w.BoardingBackend.WalletKit().FundPsbt(
		ctx, req,
	)
	if err != nil {
		return 0, fmt.Errorf("LND FundPsbt: %w", err)
	}
	*packet = *funded

	return changeIndex, nil
}

// LeaseOutput forwards the CPFP fee-input lease to the LND boarding backend.
func (w *UnrollWallet) LeaseOutput(ctx context.Context, id wallet.LockID,
	op wire.OutPoint, expiry time.Duration) (time.Time, error) {

	return w.BoardingBackend.LeaseOutput(ctx, id, op, expiry)
}

// ReleaseOutput forwards the unlock to the LND boarding backend.
func (w *UnrollWallet) ReleaseOutput(ctx context.Context, id wallet.LockID,
	op wire.OutPoint) error {

	return w.BoardingBackend.ReleaseOutput(ctx, id, op)
}

func finalizeSignedInputs(packet *psbt.Packet) error {
	for idx := range packet.Inputs {
		input := &packet.Inputs[idx]
		if len(input.FinalScriptWitness) != 0 ||
			(len(input.TaprootKeySpendSig) == 0 &&
				len(input.PartialSigs) == 0) {

			continue
		}
		ok, err := psbt.MaybeFinalize(packet, idx)
		if err != nil {
			return fmt.Errorf("finalize input %d: %w", idx, err)
		}
		if !ok {
			return fmt.Errorf("input %d is not finalizable", idx)
		}
	}

	return nil
}
