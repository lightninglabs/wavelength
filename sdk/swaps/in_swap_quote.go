package swaps

import (
	"context"
	"fmt"
	"math"

	"github.com/btcsuite/btcd/chaincfg/v2"
	tapsdk "github.com/lightninglabs/tap-sdk"
	"github.com/lightninglabs/wavelength/lib/swaprecovery"
	"github.com/lightninglabs/wavelength/rpc/swapclientrpc"
	"github.com/lightninglabs/wavelength/sdk/bolt11"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/zpay32"
)

// maxInt64Uint is the largest positive int64 value represented as uint64 for
// checked amount conversions.
const maxInt64Uint = uint64(1<<63 - 1)

// decodePayInvoice decodes one pay-side BOLT-11 invoice against the client's
// configured Bitcoin network.
func decodePayInvoice(invoice string,
	chainParams *chaincfg.Params) (*zpay32.Invoice, error) {

	if chainParams == nil {
		return nil, fmt.Errorf("pay invoice chain params are required")
	}

	decoded, err := zpay32.Decode(invoice, chainParams)
	if err != nil {
		return nil, fmt.Errorf("decode invoice: %w", err)
	}

	return decoded, nil
}

func ceilMsatToSat(msat uint64) uint64 {
	if msat == 0 {
		return 0
	}

	return (msat + 999) / 1000
}

// QuotePayViaLightning previews a pay-side in-swap without creating durable
// swap state or starting the pay FSM.
func (c *SwapClient) QuotePayViaLightning(ctx context.Context, invoice string,
	maxFeeSat uint64) (*InSwapQuote, error) {

	return c.QuotePayViaLightningWithCredits(ctx, invoice, maxFeeSat, 0)
}

// QuotePayViaLightningWithCredits previews a pay-side in-swap with optional
// credit use.
func (c *SwapClient) QuotePayViaLightningWithCredits(ctx context.Context,
	invoice string, maxFeeSat uint64, maxCreditSat uint64) (*InSwapQuote,
	error) {

	return c.QuotePayViaLightningWithAmount(
		ctx, invoice, maxFeeSat, maxCreditSat, 0,
	)
}

// QuotePayViaLightningWithAmount previews an amountless invoice at the chosen
// amount.
func (c *SwapClient) QuotePayViaLightningWithAmount(ctx context.Context,
	invoice string, maxFeeSat, maxCreditSat, amountSat uint64) (
	*InSwapQuote, error) {

	if c == nil || c.server == nil {
		return nil, fmt.Errorf("swap server is required")
	}

	decoded, err := decodePayInvoice(invoice, c.chainParams)
	if err != nil {
		return nil, err
	}
	if _, err := bolt11.AmountMSat(decoded, amountSat); err != nil {
		return nil, err
	}
	if decoded.MilliSat != nil {
		amountSat = 0
	}

	var quote *InSwapQuote
	if amountSat != 0 {
		server, ok := c.server.(interface {
			QuoteInSwapWithAmount(context.Context, string, uint64,
				[]byte, uint64, uint64) (*InSwapQuote, error)
		})
		if !ok {
			return nil, fmt.Errorf("swap transport does not " +
				"support payer amounts")
		}
		accountKey, err := c.daemon.IdentityPubKey(ctx)
		if err != nil {
			return nil, err
		}
		quote, err = server.QuoteInSwapWithAmount(
			ctx, invoice, maxFeeSat,
			accountKey.SerializeCompressed(), maxCreditSat,
			amountSat,
		)
		if err != nil {
			return nil, err
		}
	} else if server, ok := c.server.(interface {
		QuoteInSwapWithCredits(context.Context, string, uint64, []byte,
			uint64) (*InSwapQuote, error)
	}); ok {

		accountKey, err := c.daemon.IdentityPubKey(ctx)
		if err != nil {
			return nil, fmt.Errorf("get credit account pubkey: %w",
				err)
		}

		quote, err = server.QuoteInSwapWithCredits(
			ctx, invoice, maxFeeSat,
			accountKey.SerializeCompressed(), maxCreditSat,
		)
		if err != nil {
			return nil, err
		}
	} else {
		var err error
		quote, err = c.server.QuoteInSwap(ctx, invoice, maxFeeSat)
		if err != nil {
			return nil, err
		}
	}

	if err := validateInSwapPreview(
		invoice, quote, maxCreditSat, c.chainParams, amountSat,
	); err != nil {
		return nil, err
	}

	return quote, nil
}

// QuotePayInArkAsset previews a same-Ark Taproot Asset BOLT-11 payment without
// creating durable swap state or notifying the receiver.
func (c *SwapClient) QuotePayInArkAsset(ctx context.Context, invoice string) (
	*InSwapQuote, error) {

	if c == nil || c.server == nil {
		return nil, fmt.Errorf("swap server is required")
	}

	decoded, err := decodePayInvoice(invoice, c.chainParams)
	if err != nil {
		return nil, err
	}
	if decoded.PaymentHash == nil {
		return nil, fmt.Errorf("invoice payment hash is required")
	}
	if decoded.MilliSat != nil {
		return nil, fmt.Errorf("in-Ark asset invoice must be " +
			"amountless")
	}

	quote, err := c.server.QuoteInSwap(ctx, invoice, 0)
	if err != nil {
		return nil, err
	}

	if err := validateInArkAssetPreview(
		invoice, quote, c.chainParams,
	); err != nil {
		return nil, err
	}

	return quote, nil
}

// validateInArkAssetPreview verifies that a server quote for an amountless
// in-Ark asset invoice settles in_ark with zero fee and valid asset terms.
func validateInArkAssetPreview(invoice string, quote *InSwapQuote,
	chainParams *chaincfg.Params) error {

	if quote == nil {
		return fmt.Errorf("in-swap quote is required")
	}

	decoded, err := decodePayInvoice(invoice, chainParams)
	if err != nil {
		return err
	}
	if decoded.PaymentHash == nil {
		return fmt.Errorf("invoice payment hash is required")
	}
	if decoded.MilliSat != nil {
		return fmt.Errorf("in-Ark asset invoice must be amountless")
	}

	invoiceHash := lntypes.Hash(*decoded.PaymentHash)
	if invoiceHash != quote.PaymentHash {
		return fmt.Errorf("in-swap quote payment hash does not match " +
			"invoice")
	}
	if quote.SettlementType != SettlementTypeInArk {
		return fmt.Errorf("in-Ark asset quote must settle "+
			"in_ark, got %q", quote.SettlementType)
	}
	if quote.FeeSat != 0 {
		return fmt.Errorf("in-Ark asset quote fee %d must be zero",
			quote.FeeSat)
	}
	if quote.InvoiceAmountSat != 0 {
		return fmt.Errorf("in-Ark asset quote invoice sat amount %d "+
			"must be zero", quote.InvoiceAmountSat)
	}
	if quote.CreditQuote != nil && (quote.CreditQuote.MustUseCredit ||
		quote.CreditQuote.CreditAppliedSat != 0 ||
		quote.CreditQuote.CreditShortfallSat != 0 ||
		quote.CreditQuote.CreditTopupSat != 0) {
		return fmt.Errorf("in-Ark asset quote cannot use credits")
	}

	parsedRef, err := tapsdk.ParseAssetRef(quote.AssetRef)
	if err != nil {
		return fmt.Errorf("in-Ark asset quote invalid asset ref: %w",
			err)
	}
	if quote.AssetAmount == 0 || quote.AssetAmount > math.MaxInt64 {
		return fmt.Errorf("in-Ark asset quote amount must be a " +
			"positive int64")
	}
	quote.AssetRef = parsedRef.String()

	if decoded.Destination == nil {
		return fmt.Errorf("in-Ark asset invoice missing destination " +
			"pubkey")
	}
	if quote.ReceiverVHTLCPubkey == nil {
		return fmt.Errorf("in-Ark asset quote missing receiver vHTLC " +
			"pubkey")
	}
	if chainParams == nil || chainParams.GenesisHash == nil {
		return fmt.Errorf("chain parameters genesis hash is required")
	}
	if _, err := swaprecovery.VerifyAssetTermsSignature(
		quote.AssetTermsSignature, decoded.Destination,
		*chainParams.GenesisHash, invoiceHash, quote.AssetRef,
		quote.AssetAmount,
		quote.ReceiverVHTLCPubkey.SerializeCompressed(),
	); err != nil {
		return fmt.Errorf("verify in-Ark asset quote terms "+
			"signature: %w", err)
	}

	return nil
}

// validateInArkAssetSwapConfig verifies that a server CreateInSwapResponse for
// an in-Ark asset payment matches the amountless invoice and the caller's
// explicitly confirmed asset ref and amount.
func validateInArkAssetSwapConfig(invoice, expectedAssetRef string,
	expectedAssetAmount uint64, cfg *InSwapConfig,
	chainParams *chaincfg.Params) error {

	if cfg == nil {
		return fmt.Errorf("in-swap config is required")
	}

	decoded, err := decodePayInvoice(invoice, chainParams)
	if err != nil {
		return err
	}
	if decoded.PaymentHash == nil {
		return fmt.Errorf("invoice payment hash is required")
	}
	if decoded.MilliSat != nil {
		return fmt.Errorf("in-Ark asset invoice must be amountless")
	}

	invoiceHash := lntypes.Hash(*decoded.PaymentHash)
	if invoiceHash != cfg.PaymentHash {
		return fmt.Errorf("in-swap payment hash does not match invoice")
	}
	if cfg.SettlementType != SettlementTypeInArk {
		return fmt.Errorf("in-Ark asset swap must settle "+
			"in_ark, got %q", cfg.SettlementType)
	}
	if cfg.FeeSat != 0 {
		return fmt.Errorf("in-Ark asset swap fee %d must be zero",
			cfg.FeeSat)
	}
	if cfg.ServerPubkey == nil {
		return fmt.Errorf("in-Ark asset swap missing receiver pubkey")
	}
	if cfg.CreditQuote != nil && (cfg.CreditQuote.MustUseCredit ||
		cfg.CreditQuote.CreditAppliedSat != 0 ||
		cfg.CreditQuote.CreditShortfallSat != 0 ||
		cfg.CreditQuote.CreditTopupSat != 0) {
		return fmt.Errorf("in-Ark asset swap cannot use credits")
	}

	parsedExpectedRef, err := tapsdk.ParseAssetRef(expectedAssetRef)
	if err != nil {
		return fmt.Errorf("invalid expected asset ref: %w", err)
	}
	parsedRespRef, err := tapsdk.ParseAssetRef(cfg.AssetRef)
	if err != nil {
		return fmt.Errorf("in-Ark asset swap invalid asset ref: %w",
			err)
	}
	if parsedRespRef != parsedExpectedRef {
		return fmt.Errorf("in-Ark asset swap ref %q does not match "+
			"expected %q", parsedRespRef.String(),
			parsedExpectedRef.String())
	}
	if cfg.AssetAmount == 0 || cfg.AssetAmount > math.MaxInt64 {
		return fmt.Errorf("in-Ark asset swap amount must be a " +
			"positive int64")
	}
	if cfg.AssetAmount != expectedAssetAmount {
		return fmt.Errorf("in-Ark asset swap amount %d does not match "+
			"expected %d", cfg.AssetAmount, expectedAssetAmount)
	}
	cfg.AssetRef = parsedRespRef.String()

	if decoded.Destination == nil {
		return fmt.Errorf("in-Ark asset invoice missing destination " +
			"pubkey")
	}
	if chainParams == nil || chainParams.GenesisHash == nil {
		return fmt.Errorf("chain parameters genesis hash is required")
	}
	if _, err := swaprecovery.VerifyAssetTermsSignature(
		cfg.AssetTermsSignature, decoded.Destination,
		*chainParams.GenesisHash, invoiceHash, cfg.AssetRef,
		cfg.AssetAmount, cfg.ServerPubkey.SerializeCompressed(),
	); err != nil {
		return fmt.Errorf("verify in-Ark asset swap terms "+
			"signature: %w", err)
	}

	return nil
}

// validateInSwapPreview verifies that a server quote is bound to the caller's
// invoice and credit cap before the wallet renders a user-visible preview.
func validateInSwapPreview(invoice string, quote *InSwapQuote,
	maxCreditSat uint64, chainParams *chaincfg.Params,
	callerAmount ...uint64) error {

	if quote == nil {
		return fmt.Errorf("in-swap quote is required")
	}
	if quote.AssetRef != "" || quote.AssetAmount != 0 {
		return fmt.Errorf("asset invoice must be quoted with " +
			"QuotePayInArkAsset")
	}
	if quote.InvoiceAmountSat == 0 {
		return fmt.Errorf("in-swap quote invoice amount must be " +
			"positive")
	}
	if quote.AmountSat == 0 &&
		quote.SettlementType != SettlementTypeCredit {
		return fmt.Errorf("in-swap quote amount must be positive")
	}
	if quote.SettlementType == "" {
		return fmt.Errorf("in-swap quote settlement type is required")
	}

	decoded, err := decodePayInvoice(invoice, chainParams)
	if err != nil {
		return err
	}

	if decoded.PaymentHash == nil {
		return fmt.Errorf("invoice payment hash is required")
	}

	invoiceHash := lntypes.Hash(*decoded.PaymentHash)
	if invoiceHash != quote.PaymentHash {
		return fmt.Errorf("in-swap quote payment hash does not match " +
			"invoice")
	}

	amountMsat, err := bolt11.AmountMSat(decoded, firstAmount(callerAmount))
	if err != nil {
		return err
	}

	expectedInvoiceSat := ceilMsatToSat(amountMsat)
	if expectedInvoiceSat != quote.InvoiceAmountSat {
		return fmt.Errorf("in-swap quote invoice amount %d does not "+
			"match invoice amount %d", quote.InvoiceAmountSat,
			expectedInvoiceSat)
	}

	if quote.FeeSat > maxInt64Uint {
		return fmt.Errorf("in-swap quote fee overflows int64 range")
	}

	if expectedInvoiceSat > maxInt64Uint-quote.FeeSat {
		return fmt.Errorf("in-swap quote amount overflows int64 range")
	}

	expectedAmountSat := expectedInvoiceSat + quote.FeeSat
	if err := validatePayCredit(
		quote.SettlementType, quote.CreditQuote, maxCreditSat,
		expectedAmountSat, false,
	); err != nil {
		return err
	}
	switch quote.SettlementType {
	case "", SettlementTypeLightning, SettlementTypeInArk:
	case SettlementTypeArkChannel:
		return fmt.Errorf("ark channel settlement is not valid for " +
			"pay quotes")

	case SettlementTypeCredit:
		expectedAmountSat = 0

	case SettlementTypeMixed:
		if quote.CreditQuote == nil {
			return fmt.Errorf("mixed in-swap quote missing " +
				"credit quote")
		}
		expectedAmountSat = quote.CreditQuote.ArkFundingSat
	}

	if quote.AmountSat != expectedAmountSat {
		return fmt.Errorf("in-swap quote amount %d does not equal "+
			"invoice amount %d plus fee %d", quote.AmountSat,
			expectedInvoiceSat, quote.FeeSat)
	}

	return nil
}

// validateInSwapQuote verifies that the server quote is bound to the caller's
// invoice, fee limit and credit cap before accepting completion or funding.
func validateInSwapQuote(invoice string, maxFeeSat, maxCreditSat uint64,
	cfg *InSwapConfig, chainParams *chaincfg.Params,
	callerAmount ...uint64) error {

	if cfg == nil {
		return fmt.Errorf("in-swap config is required")
	}
	if cfg.AssetRef != "" || cfg.AssetAmount != 0 {
		return fmt.Errorf("asset invoice must be paid with " +
			"StartPayInArkAsset")
	}
	if cfg.AmountSat <= 0 && cfg.SettlementType != SettlementTypeCredit {
		return fmt.Errorf("in-swap amount must be positive")
	}

	decoded, err := decodePayInvoice(invoice, chainParams)
	if err != nil {
		return err
	}

	if decoded.PaymentHash == nil {
		return fmt.Errorf("invoice payment hash is required")
	}

	invoiceHash := lntypes.Hash(*decoded.PaymentHash)
	if invoiceHash != cfg.PaymentHash {
		return fmt.Errorf("in-swap payment hash does not match invoice")
	}

	amountMsat, err := bolt11.AmountMSat(decoded, firstAmount(callerAmount))
	if err != nil {
		return err
	}
	amountSat := ceilMsatToSat(amountMsat)

	if cfg.FeeSat > maxFeeSat {
		return fmt.Errorf("in-swap fee %d exceeds max fee %d",
			cfg.FeeSat, maxFeeSat)
	}

	if cfg.FeeSat > maxInt64Uint {
		return fmt.Errorf("in-swap fee overflows int64 range")
	}

	if amountSat > maxInt64Uint-cfg.FeeSat {
		return fmt.Errorf("in-swap amount overflows int64 range")
	}

	expectedAmountSat := amountSat + cfg.FeeSat
	if err := validatePayCredit(
		cfg.SettlementType, cfg.CreditQuote, maxCreditSat,
		expectedAmountSat, true,
	); err != nil {
		return err
	}
	switch cfg.SettlementType {
	case "", SettlementTypeLightning, SettlementTypeInArk:
	case SettlementTypeArkChannel:
		return fmt.Errorf("ark channel settlement is not valid for " +
			"pay quotes")

	case SettlementTypeCredit:
		if cfg.Preimage == nil {
			return fmt.Errorf("credit in-swap config missing " +
				"preimage")
		}
		if cfg.Preimage.Hash() != cfg.PaymentHash {
			return fmt.Errorf("credit in-swap preimage does not " +
				"match payment hash")
		}
		expectedAmountSat = 0

	case SettlementTypeMixed:
		if cfg.CreditQuote == nil {
			return fmt.Errorf("mixed in-swap config missing " +
				"credit quote")
		}
		expectedAmountSat = cfg.CreditQuote.ArkFundingSat
	}

	if uint64(cfg.AmountSat) != expectedAmountSat {
		return fmt.Errorf("in-swap amount %d does not equal invoice "+
			"amount %d plus fee %d", cfg.AmountSat, amountSat,
			cfg.FeeSat)
	}

	return nil
}

// validatePayCredit binds the server's credit leg to local authorization and
// the invoice plus fee. Preview may include a shortfall; creation must return
// a fully reserved plan. A completed credit pay can report a larger original
// reservation than its final invoice plus charged fee after unused routing
// budget is released. Mandatory credit never expands caller authority.
func validatePayCredit(settlement SettlementType, quote *CreditQuote,
	maxCreditSat, totalSat uint64, completed bool) error {

	switch settlement {
	case "", SettlementTypeLightning, SettlementTypeInArk,
		SettlementTypeCredit, SettlementTypeMixed:
	default:
		return fmt.Errorf("unknown in-swap settlement type %q",
			settlement)
	}

	if quote == nil {
		if settlement == SettlementTypeCredit ||
			settlement == SettlementTypeMixed {
			return fmt.Errorf("credit settlement missing credit " +
				"quote")
		}

		return nil
	}
	applied, shortfall := quote.CreditAppliedSat, quote.CreditShortfallSat
	if applied > maxCreditSat || shortfall > maxCreditSat-applied {
		return fmt.Errorf("%s %d", swapclientrpc.PayCreditCapHint,
			maxCreditSat)
	}
	if completed && (shortfall != 0 || quote.CreditTopupSat != 0) {
		return fmt.Errorf("completed credit reservation contains a " +
			"shortfall or top-up")
	}
	required := applied + shortfall
	switch settlement {
	case SettlementTypeArkChannel:
		return fmt.Errorf("ark channel settlement is not valid for " +
			"pay quotes")

	case SettlementTypeCredit:
		if maxCreditSat == 0 || required < totalSat ||
			(!completed && required != totalSat) ||
			quote.ArkFundingSat != 0 {
			return fmt.Errorf("credit settlement does not cover " +
				"invoice plus fee within authorization")
		}

	case SettlementTypeMixed:
		if applied == 0 || shortfall != 0 || applied >= totalSat ||
			quote.ArkFundingSat != totalSat-applied {
			return fmt.Errorf("mixed credit and Ark funding do " +
				"not equal invoice plus fee")
		}

	case "", SettlementTypeLightning, SettlementTypeInArk:
		if required != 0 || quote.MustUseCredit ||
			quote.CreditTopupSat != 0 {
			return fmt.Errorf("non-credit settlement contains " +
				"credit reservation")
		}

	}

	return nil
}

// firstAmount supplies zero for legacy fixed-amount callers.
func firstAmount(amounts []uint64) uint64 {
	if len(amounts) == 0 {
		return 0
	}

	return amounts[0]
}
