package waved

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/psbt/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	tapsdk "github.com/lightninglabs/tap-sdk"
	"github.com/lightninglabs/wavelength/wallet"
	"github.com/lightninglabs/wavelength/walletcore"
	"github.com/lightningnetwork/lnd/lnwallet/chainfee"
	"github.com/stretchr/testify/require"
)

// fakeAnchorFundingWallet funds templates with a fixed result and records
// how it was asked to.
type fakeAnchorFundingWallet struct {
	utxos   []*wallet.Utxo
	fundErr error

	feeRate  chainfee.SatPerKWeight
	lockID   walletcore.LockID
	expiry   time.Duration
	released []wire.OutPoint
}

func (w *fakeAnchorFundingWallet) ListUnspent(context.Context, int32, int32) (
	[]*wallet.Utxo, error) {

	return w.utxos, nil
}

func (w *fakeAnchorFundingWallet) FundTemplate(_ context.Context,
	_ *psbt.Packet, feeRate chainfee.SatPerKWeight, lockID wallet.LockID,
	expiry time.Duration) (int32, error) {

	w.feeRate, w.lockID, w.expiry = feeRate, lockID, expiry
	if w.fundErr != nil {
		return 0, w.fundErr
	}

	return 2, nil
}

func (w *fakeAnchorFundingWallet) SignInputs(context.Context,
	*psbt.Packet) error {

	return nil
}

func (w *fakeAnchorFundingWallet) LeaseOutput(context.Context,
	walletcore.LockID, wire.OutPoint, time.Duration) (time.Time, error) {

	return time.Now(), nil
}

func (w *fakeAnchorFundingWallet) ReleaseOutput(_ context.Context,
	id walletcore.LockID, op wire.OutPoint) error {

	if id != anchorInputLockID {
		return errors.New("lease mismatch")
	}
	w.released = append(w.released, op)

	return nil
}

// testAnchorWallet returns an anchor wallet over a fake daemon wallet with a
// fee estimate of 500 sat/kWU.
func testAnchorWallet(w *fakeAnchorFundingWallet) *anchorWallet {
	return &anchorWallet{
		funder: &depositFunder{
			wallet: func() (depositWallet, error) {
				return w, nil
			},
			estimateFee: func(context.Context, uint32) (
				chainfee.SatPerKWeight, error) {

				return 500, nil
			},
		},
	}
}

// testAnchorTemplate returns the outputs of an anchor transaction template.
func testAnchorTemplate(t *testing.T, values ...int64) *psbt.Packet {
	t.Helper()

	pkScript := append(
		[]byte{txscript.OP_1, txscript.OP_DATA_32},
		bytes.Repeat([]byte{0x03}, 32)...,
	)
	tx := wire.NewMsgTx(2)
	for _, value := range values {
		tx.AddTxOut(&wire.TxOut{Value: value, PkScript: pkScript})
	}
	packet, err := psbt.NewFromUnsignedTx(tx)
	require.NoError(t, err)

	return packet
}

// TestAnchorWalletFunds funds an anchor transaction from the daemon wallet
// under the send lease, and converts the chain backend's fee estimate.
func TestAnchorWalletFunds(t *testing.T) {
	t.Parallel()

	funding := &fakeAnchorFundingWallet{}
	w := testAnchorWallet(funding)

	feeRate, err := w.EstimateFeeRate(t.Context(), 6)
	require.NoError(t, err)
	require.EqualValues(t, 500, feeRate.SatPerKWeight())

	changeIndex, err := w.FundAnchor(
		t.Context(), testAnchorTemplate(t, 1_000, 1_000), feeRate,
	)
	require.NoError(t, err)
	require.EqualValues(t, 2, changeIndex)
	require.EqualValues(t, 500, funding.feeRate)
	require.Equal(t, anchorInputLockID, funding.lockID)
	require.Equal(t, anchorInputLeaseExpiry, funding.expiry)

	packet := testAnchorTemplate(t, 1_000)
	coin := testCoin(4, nil).Outpoint
	packet.UnsignedTx.AddTxIn(wire.NewTxIn(&coin, nil, nil))
	require.NoError(t, w.ReleaseAnchor(t.Context(), packet))
	require.Equal(t, []wire.OutPoint{coin}, funding.released)
}

// TestAnchorWalletFallbackFeeRate uses the fallback fee rate when the chain
// backend has no estimate, and fails without one or once the caller's context
// ended.
func TestAnchorWalletFallbackFeeRate(t *testing.T) {
	t.Parallel()

	w := testAnchorWallet(&fakeAnchorFundingWallet{})
	noEstimate := errors.New("no fee estimates available")
	w.funder.estimateFee = func(context.Context, uint32) (
		chainfee.SatPerKWeight, error) {

		return 0, noEstimate
	}

	_, err := w.EstimateFeeRate(t.Context(), 6)
	require.ErrorIs(t, err, noEstimate)

	w.fallbackFeeRate = anchorFallbackFeeRate
	feeRate, err := w.EstimateFeeRate(t.Context(), 6)
	require.NoError(t, err)
	require.EqualValues(t, 2, feeRate.SatPerVByteCeil())

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = w.EstimateFeeRate(ctx, 6)
	require.ErrorIs(t, err, noEstimate)
}

// TestAnchorWalletShortfall reports how much a send needs when the daemon
// wallet's coins cannot pay for the anchor transaction, counting each coin at
// its value less the fee for spending it, and passes any other funding
// failure on as it is.
func TestAnchorWalletShortfall(t *testing.T) {
	t.Parallel()

	taproot := append(
		[]byte{txscript.OP_1, txscript.OP_DATA_32},
		bytes.Repeat([]byte{0x01}, 32)...,
	)
	p2wpkh := append(
		[]byte{txscript.OP_0, txscript.OP_DATA_20},
		bytes.Repeat([]byte{0x03}, 20)...,
	)
	nested := append(
		[]byte{txscript.OP_HASH160, txscript.OP_DATA_20},
		append(bytes.Repeat([]byte{0x02}, 20), txscript.OP_EQUAL)...,
	)
	coin := func(index uint32, pkScript []byte,
		amount btcutil.Amount) *wallet.Utxo {

		utxo := testCoin(index, pkScript)
		utxo.Amount = amount

		return utxo
	}

	// At 2 sat/vB a Taproot coin costs 115 satoshis to spend and a P2WPKH
	// coin 136. The send needs its two outputs and a fee of 394 satoshis
	// for 788 weight units: one Taproot key spend, the outputs and the
	// change.
	feeRate := tapsdk.NewFeeRateSatPerKVByte(2_000)
	fundErr := errors.New("insufficient funds")
	tests := []struct {
		name          string
		coins         []*wallet.Utxo
		wantAvailable btcutil.Amount
		wantShortfall btcutil.Amount
	}{{
		name: "one coin",
		coins: []*wallet.Utxo{
			coin(0, taproot, 10_000), coin(1, nested, 10_000),
		},
		wantAvailable: 9_885,
		wantShortfall: 509,
	}, {
		name: "coin worth less than its fee",
		coins: []*wallet.Utxo{
			coin(0, taproot, 10_000), coin(1, taproot, 100),
		},
		wantAvailable: 9_885,
		wantShortfall: 509,
	}, {
		name: "P2WPKH coin",
		coins: []*wallet.Utxo{
			coin(0, p2wpkh, 10_000),
		},
		wantAvailable: 9_864,
		wantShortfall: 530,
	}, {
		// The coins hold more than the send needs, but not once the
		// fee for spending each is paid, and the shortfall is raised
		// to an amount that relays.
		name: "coins worth less than their fees",
		coins: []*wallet.Utxo{
			coin(0, taproot, 3_500), coin(1, taproot, 3_500),
			coin(2, taproot, 3_500),
		},
		wantAvailable: 10_155,
		wantShortfall: 330,
	}, {
		name: "enough coins",
		coins: []*wallet.Utxo{
			coin(0, taproot, 20_000),
		},
	}}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			w := testAnchorWallet(&fakeAnchorFundingWallet{
				utxos:   tc.coins,
				fundErr: fundErr,
			})
			_, err := w.FundAnchor(
				t.Context(),
				testAnchorTemplate(t, 5_000, 5_000), feeRate,
			)
			require.ErrorIs(t, err, fundErr)

			var short *anchorFundsError
			if tc.wantShortfall == 0 {
				require.False(t, errors.As(err, &short))

				return
			}
			require.ErrorAs(t, err, &short)
			require.Equal(t, btcutil.Amount(10_394), short.needed)
			require.Equal(t, tc.wantAvailable, short.available)
			require.Equal(t, tc.wantShortfall, short.shortfall())
		})
	}
}
