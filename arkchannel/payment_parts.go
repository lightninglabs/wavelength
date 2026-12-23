package arkchannel

import (
	"fmt"

	"github.com/btcsuite/btcd/btcutil/v2"
)

// MaxPaymentParts limits the number of links advertised and HTLCs
// committed for one outgoing payment.
const MaxPaymentParts = 16

// PaymentPart binds one contribution to both the durable channel identity
// and the short channel ID used by the native switch.
type PaymentPart struct {
	ChannelID    ID
	ReservedSCID uint64
	Amount       btcutil.Amount
}

// ValidatePaymentOffers checks the sender's advertised spendable amounts
// before looking up any channels. Only a nil list selects legacy preparation.
func ValidatePaymentOffers(offers []PaymentPart) error {
	if len(offers) > MaxPaymentParts {
		return fmt.Errorf("too many payment channels")
	}

	ids := make(map[ID]bool, len(offers))
	scids := make(map[uint64]bool, len(offers))
	for _, p := range offers {
		if p.ChannelID == (ID{}) || p.ReservedSCID == 0 ||
			p.Amount <= 0 || p.Amount > btcutil.MaxSatoshi {
			return fmt.Errorf("invalid channel payment part")
		}
		if ids[p.ChannelID] || scids[p.ReservedSCID] {
			return fmt.Errorf("duplicate payment channel")
		}
		ids[p.ChannelID] = true
		scids[p.ReservedSCID] = true
	}

	return nil
}

// ValidatePaymentParts requires a complete split of the fee-inclusive
// source. Subtract from a bounded total to avoid trusting the peer's sum.
func ValidatePaymentParts(parts []PaymentPart, amount btcutil.Amount) error {
	if len(parts) < 2 || amount <= 0 || amount > btcutil.MaxSatoshi {
		return fmt.Errorf("invalid multipart payment")
	}
	if err := ValidatePaymentOffers(parts); err != nil {
		return err
	}
	for _, p := range parts {
		if p.Amount > amount {
			return fmt.Errorf("payment parts exceed source amount")
		}
		amount -= p.Amount
	}
	if amount != 0 {
		return fmt.Errorf("payment parts do not cover source amount")
	}

	return nil
}
