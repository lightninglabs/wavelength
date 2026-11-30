package waved

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/psbt/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	tapsdk "github.com/lightninglabs/tap-sdk"
	"github.com/lightninglabs/tap-sdk/embedded"
	"github.com/lightninglabs/wavelength/walletcore"
	"github.com/lightningnetwork/lnd/input"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/lnwallet/chainfee"
)

// anchorInputLockID leases the daemon wallet's coins that pay for the anchor
// transaction of an asset send.
var anchorInputLockID = walletcore.LockID(
	sha256.Sum256(
		[]byte("wavelength/asset-send/anchor-input"),
	),
)

const (
	// anchorInputLeaseExpiry bounds how long a send holds the coins it
	// funds with, should the daemon stop before it publishes or releases
	// them.
	anchorInputLeaseExpiry = 10 * time.Minute

	// anchorFallbackFeeRate is the fee rate of a send on regtest or
	// simnet when the chain backend has no estimate, as there often is
	// none: 2 sat/vB, as exit sweeps use.
	anchorFallbackFeeRate = chainfee.SatPerKWeight(500)

	// anchorMinFunding is the smallest shortfall a send reports, since a
	// smaller payment to a Taproot address does not relay.
	anchorMinFunding = btcutil.Amount(330)
)

// assetSender pays Taproot Asset addresses: the asset engine with a send
// configuration.
type assetSender interface {
	// SendAsset pays the recipients of a request in one transfer.
	SendAsset(ctx context.Context,
		req *tapsdk.SendAssetRequest) (*tapsdk.AssetTransfer, error)

	// EstimateSend reports what a send costs, and makes none.
	EstimateSend(ctx context.Context,
		req *tapsdk.SendAssetRequest) (*embedded.SendEstimate, error)
}

// A compile-time check that the asset engine pays addresses.
var _ assetSender = (*embedded.Client)(nil)

// anchorFundsError reports a daemon wallet that holds too little to pay for
// the anchor transaction of an asset send.
type anchorFundsError struct {
	// needed is what the wallet must hold to pay for the transaction.
	needed btcutil.Amount

	// available is what the wallet holds in coins it can spend.
	available btcutil.Amount

	// feeRate is the fee rate the transaction pays.
	feeRate chainfee.SatPerKWeight

	err error
}

// Error describes the shortfall.
func (e *anchorFundsError) Error() string {
	return fmt.Sprintf("the daemon wallet holds %d sat of the %d sat an "+
		"asset send needs: %v", int64(e.available), int64(e.needed),
		e.err)
}

// Unwrap returns the wallet's funding error.
func (e *anchorFundsError) Unwrap() error {
	return e.err
}

// shortfall is what the wallet lacks, at least an amount that relays. Coins
// of that value fund the send, since needed counts the fee of the coin that
// pays them.
func (e *anchorFundsError) shortfall() btcutil.Amount {
	return max(e.needed-e.available, anchorMinFunding)
}

// anchorWallet pays for the anchor transactions of asset sends from the
// daemon wallet, as depositFunder pays for asset deposits.
type anchorWallet struct {
	funder *depositFunder

	// fallbackFeeRate is the fee rate when the chain backend has no
	// estimate, zero to fail instead.
	fallbackFeeRate chainfee.SatPerKWeight
}

// A compile-time check that anchorWallet is the asset engine's host wallet.
var _ embedded.AnchorWallet = (*anchorWallet)(nil)

// EstimateFeeRate returns the chain backend's fee estimate, or the fallback
// rate when the backend has none.
func (w *anchorWallet) EstimateFeeRate(ctx context.Context, confTarget uint32) (
	tapsdk.FeeRate, error) {

	rate, err := w.funder.FeeRate(ctx, confTarget)
	switch {
	case err != nil && w.fallbackFeeRate != 0 && ctx.Err() == nil:
		rate = w.fallbackFeeRate

	case err != nil:
		return tapsdk.FeeRate{}, err
	}

	return tapsdk.NewFeeRateSatPerKVByte(uint64(rate.FeePerKVByte())), nil
}

// FundAnchor funds the outputs of an anchor transaction from the daemon
// wallet. A wallet that holds too little fails with an anchorFundsError, which
// says how much the send needs.
func (w *anchorWallet) FundAnchor(ctx context.Context, packet *psbt.Packet,
	feeRate tapsdk.FeeRate) (int32, error) {

	rate := chainfee.SatPerKWeight(feeRate.SatPerKWeight())

	// The packet holds the outputs only until the wallet funds it.
	needed := anchorFundingNeeded(packet, rate)

	changeIndex, err := w.funder.FundTemplate(
		ctx, packet, rate, anchorInputLockID, anchorInputLeaseExpiry,
	)
	if err == nil {
		return changeIndex, nil
	}

	available, balanceErr := w.spendable(ctx, rate)
	if balanceErr != nil || available >= needed {
		return 0, err
	}

	return 0, &anchorFundsError{
		needed:    needed,
		available: available,
		feeRate:   rate,
		err:       err,
	}
}

// SignAnchor signs and finalizes the daemon wallet's inputs of an anchor
// transaction.
func (w *anchorWallet) SignAnchor(ctx context.Context,
	packet *psbt.Packet) error {

	return w.funder.SignInputs(ctx, packet)
}

// ReleaseAnchor releases the daemon wallet's coins that FundAnchor leased.
func (w *anchorWallet) ReleaseAnchor(ctx context.Context,
	packet *psbt.Packet) error {

	var errs []error
	for _, txIn := range packet.UnsignedTx.TxIn {
		err := w.funder.ReleaseOutput(
			ctx, anchorInputLockID, txIn.PreviousOutPoint,
		)
		if err != nil {
			errs = append(errs, err)
		}
	}

	return errors.Join(errs...)
}

// spendable sums what the confirmed coins of the daemon wallet add to an
// anchor transaction at feeRate: each coin's value less the fee for spending
// it. A coin worth no more than that fee adds nothing, and only the Taproot
// and P2WPKH coins the wallet signs for count.
func (w *anchorWallet) spendable(ctx context.Context,
	feeRate chainfee.SatPerKWeight) (btcutil.Amount, error) {

	wallet, err := w.funder.wallet()
	if err != nil {
		return 0, err
	}
	utxos, err := wallet.ListUnspent(ctx, 1, math.MaxInt32)
	if err != nil {
		return 0, err
	}

	var total btcutil.Amount
	for _, utxo := range utxos {
		var weight lntypes.WeightUnit
		switch {
		case txscript.IsPayToTaproot(utxo.PkScript):
			weight = 4*input.InputSize +
				input.TaprootKeyPathWitnessSize

		case txscript.IsPayToWitnessPubKeyHash(utxo.PkScript):
			weight = 4*input.InputSize + input.P2WKHWitnessSize

		default:
			continue
		}

		value := utxo.Amount - feeRate.FeeForWeight(weight)
		if value > 0 {
			total += value
		}
	}

	return total, nil
}

// anchorFundingNeeded is what the daemon wallet must hold to fund the outputs
// of an anchor transaction with one Taproot coin and keep a Taproot change
// output.
func anchorFundingNeeded(packet *psbt.Packet,
	feeRate chainfee.SatPerKWeight) btcutil.Amount {

	var (
		estimator input.TxWeightEstimator
		outputs   btcutil.Amount
	)
	estimator.AddTaprootKeySpendInput(txscript.SigHashDefault)
	for _, txOut := range packet.UnsignedTx.TxOut {
		estimator.AddOutput(txOut.PkScript)
		outputs += btcutil.Amount(txOut.Value)
	}
	estimator.AddP2TROutput()

	return outputs + feeRate.FeeForWeight(estimator.Weight())
}

// newAnchorWallet returns the daemon wallet as the asset engine's host wallet.
// The wallet is resolved on each call, because it unlocks after startup.
func (s *Server) newAnchorWallet() *anchorWallet {
	w := &anchorWallet{
		funder: &depositFunder{
			wallet:      s.depositWallet,
			estimateFee: s.estimateDepositFee,
		},
	}

	// A local chain backend often has no fee estimate, and a public one
	// must not have a send pay a rate it did not estimate.
	switch s.cfg.Network {
	case "regtest", "simnet":
		w.fallbackFeeRate = anchorFallbackFeeRate
	}

	return w
}
