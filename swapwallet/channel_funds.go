//go:build wavewalletrpc && swapruntime

package swapwallet

import (
	"context"
	"fmt"
	"time"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/lightninglabs/wavelength/waverpc"
)

// freeFundsTimeout bounds how long a send waits for a channel to close. A close
// takes a few seconds, so this only ends a send whose hub does not answer.
const freeFundsTimeout = time.Minute

// channelPayouts returns the coins that the wallet would get by closing its
// channels. They have no outpoint yet, so they serve a preview only.
func (d *Deps) channelPayouts(ctx context.Context) ([]*waverpc.VTXO, error) {
	if d.ChannelPayments == nil {
		return nil, nil
	}
	payouts, err := d.ChannelPayments.ListArkChannelPayouts(ctx)
	if err != nil {
		return nil, fmt.Errorf("list channel payouts: %w", err)
	}
	coins := make([]*waverpc.VTXO, 0, len(payouts))
	for _, payout := range payouts {
		coins = append(coins, &waverpc.VTXO{
			AmountSat:   int64(payout.Amount),
			BatchExpiry: payout.BatchExpiry,
		})
	}

	return coins, nil
}

// freeFunds gets amount out of the wallet's channels if its VTXOs do not cover
// it. The caller spends the VTXOs right after.
func (d *Deps) freeFunds(ctx context.Context, amount btcutil.Amount) error {
	if d.ChannelPayments == nil || amount <= 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, freeFundsTimeout)
	defer cancel()
	if err := d.ChannelPayments.FreeWalletFunds(ctx, amount); err != nil {
		return fmt.Errorf("free channel funds: %w", err)
	}

	return nil
}
