package swaps

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/ecdsa"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/psbt/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	swapsqlc "github.com/lightninglabs/wavelength/sdk/swaps/sqlc"
	"github.com/lightninglabs/wavelength/swaprpc"
	"github.com/lightninglabs/wavelength/waverpc"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/zpay32"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	// testInSwapAmountSat is the total vHTLC amount returned by the fake
	// swap server.
	testInSwapAmountSat = 42_000

	// testInSwapFeeSat is the swap server fee returned by the fake swap
	// server.
	testInSwapFeeSat = 123

	// testInSwapInvoiceSat is the original Lightning invoice amount.
	testInSwapInvoiceSat = testInSwapAmountSat - testInSwapFeeSat
)

type testInSwapServerConn struct {
	cfg                 *InSwapConfig
	quote               *InSwapQuote
	quoteErr            error
	quoteCalls          int
	quoteInvoice        string
	quoteMaxFeeSat      uint64
	payerAmountSat      uint64
	createCalls         int
	createAccountKey    []byte
	createMaxCreditSat  uint64
	refundAuthorization *InSwapRefundAuthorization
	refundAuthorizeErr  error
	refundAuthorizeReq  *swaprpc.AuthorizeInSwapRefundRequest
}

// testRefundAuthorization distinguishes the two tapscript signing targets.
func testRefundAuthorization(key *btcec.PublicKey) *InSwapRefundAuthorization {
	return &InSwapRefundAuthorization{
		Signature: TaprootScriptSignature{
			PubKey:        key.SerializeCompressed(),
			WitnessScript: []byte("witness"),
			Signature:     []byte("server-sig"),
		},
		PayoutSignature: &TaprootScriptSignature{
			PubKey:        key.SerializeCompressed(),
			WitnessScript: []byte("payout-leaf"),
			Signature:     []byte("payout-sig"),
		},
		FailureReason: "payment failed",
	}
}

type failAtExecDBTX struct {
	db     *sql.DB
	err    error
	failAt int
	calls  int
}

func (f *failAtExecDBTX) ExecContext(ctx context.Context, query string,
	args ...interface{}) (sql.Result, error) {

	f.calls++
	if f.calls == f.failAt {
		return nil, f.err
	}

	return f.db.ExecContext(ctx, query, args...)
}

func (f *failAtExecDBTX) PrepareContext(ctx context.Context, query string) (
	*sql.Stmt, error) {

	return f.db.PrepareContext(ctx, query)
}

func (f *failAtExecDBTX) QueryContext(ctx context.Context, query string,
	args ...interface{}) (*sql.Rows, error) {

	return f.db.QueryContext(ctx, query, args...)
}

func (f *failAtExecDBTX) QueryRowContext(ctx context.Context, query string,
	args ...interface{}) *sql.Row {

	return f.db.QueryRowContext(ctx, query, args...)
}

// RequestChannelID is unused in these tests.
func (c *testInSwapServerConn) RequestChannelID(_ context.Context,
	_ *btcec.PublicKey, _ lntypes.Hash, _ btcutil.Amount, _ uint32, _ bool,
	_ *swaprpc.SwapOwnerProof, _ []byte) (*OutSwapQuote, error) {

	return nil, nil
}

// AcknowledgeOutSwapHTLC is unused in these tests.
func (c *testInSwapServerConn) AcknowledgeOutSwapHTLC(context.Context,
	lntypes.Hash, *btcec.PublicKey, *schnorr.Signature) error {

	return nil
}

// CreateInSwap returns the preconfigured in-swap config.
func (c *testInSwapServerConn) CreateInSwap(context.Context, string, uint64,
	*btcec.PublicKey, *swaprpc.SwapOwnerProof) (*InSwapConfig, error) {

	c.createCalls++

	return c.cfg, nil
}

// CreateInSwapWithCredits returns the preconfigured in-swap config and records
// the credit account options passed by the client.
func (c *testInSwapServerConn) CreateInSwapWithCredits(_ context.Context,
	_ string, _ uint64, _ *btcec.PublicKey, accountKey []byte,
	maxCreditSat uint64, _ *swaprpc.SwapOwnerProof) (*InSwapConfig, error) {

	c.createCalls++
	c.createAccountKey = append([]byte(nil), accountKey...)
	c.createMaxCreditSat = maxCreditSat

	return c.cfg, nil
}

// ListRecoverableSwaps is unused in these tests.
func (c *testInSwapServerConn) ListRecoverableSwaps(context.Context,
	*swaprpc.SwapOwnerProof) ([]*swaprpc.RecoverableSwap, error) {

	return nil, nil
}

// QuoteInSwap returns the preconfigured in-swap quote.
func (c *testInSwapServerConn) QuoteInSwap(_ context.Context, invoice string,
	maxFeeSat uint64) (*InSwapQuote, error) {

	c.quoteCalls++
	c.quoteInvoice = invoice
	c.quoteMaxFeeSat = maxFeeSat
	if c.quoteErr != nil {
		return nil, c.quoteErr
	}

	return c.quote, nil
}

// AuthorizeInSwapRefund rejects unexpected use of the checkpoint-only path.
func (c *testInSwapServerConn) AuthorizeInSwapRefund(context.Context,
	lntypes.Hash, string, int64, []byte, []byte, []byte) (
	*InSwapRefundAuthorization, error) {

	return nil, errors.New("unexpected checkpoint-only refund request")
}

// SupportsRefundPayout identifies this fixture as an explicitly capable peer.
func (*testInSwapServerConn) SupportsRefundPayout(context.Context) (bool,
	error) {

	return true, nil
}

// AuthorizeInSwapRefundPackage records the complete transcript for assertions.
func (c *testInSwapServerConn) AuthorizeInSwapRefundPackage(_ context.Context,
	req *swaprpc.AuthorizeInSwapRefundRequest) (*InSwapRefundAuthorization,
	error) {

	c.refundAuthorizeReq = req
	if c.refundAuthorizeErr != nil {
		return nil, c.refundAuthorizeErr
	}
	if c.refundAuthorization != nil {
		return c.refundAuthorization, nil
	}

	return nil, status.Error(codes.FailedPrecondition, "refund unavailable")
}

// SignInSwapForfeit is unused in these tests.
func (c *testInSwapServerConn) SignInSwapForfeit(context.Context,
	*ForfeitSignaturePayload) (*ForfeitParticipantSignature, error) {

	return nil, errors.New("unexpected in-swap forfeit signature request")
}

// SubmitOutSwapForfeitSignature is unused in these tests.
func (c *testInSwapServerConn) SubmitOutSwapForfeitSignature(context.Context,
	*ForfeitSignaturePayload, *ForfeitParticipantSignature) error {

	return errors.New("unexpected out-swap forfeit signature submission")
}

// Close closes the server connection.
func (c *testInSwapServerConn) Close() error {
	return nil
}

// testPayInvoice creates a regtest BOLT-11 invoice for the supplied preimage
// and amount.
func testPayInvoice(t *testing.T, preimage lntypes.Preimage,
	amountSat btcutil.Amount) string {

	t.Helper()

	invoiceKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	creator := NewEphemeralInvoiceGenerator(
		invoiceKey, nil, &chaincfg.RegressionNetParams,
	)

	invoice, hash, err := creator.CreateInvoice(
		t.Context(), amountSat, "pay", &RouteHint{
			NodeID: invoiceKey.
				PubKey().
				SerializeCompressed(),
			ChannelID:       1,
			CltvExpiryDelta: 40,
		},
		time.Hour, &preimage,
	)
	require.NoError(t, err)
	require.Equal(t, preimage.Hash(), hash)

	return string(invoice.PaymentRequest)
}

// testValidPayInvoice creates the standard pay-side test invoice.
func testValidPayInvoice(t *testing.T, preimage lntypes.Preimage) string {
	t.Helper()

	return testPayInvoice(
		t, preimage, btcutil.Amount(testInSwapInvoiceSat),
	)
}

// testAmountlessPayInvoice creates a valid regtest BOLT-11 invoice without an
// amount.
func testAmountlessPayInvoice(t *testing.T, preimage lntypes.Preimage) string {
	t.Helper()

	invoiceKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	invoice, err := zpay32.NewInvoice(
		&chaincfg.RegressionNetParams, preimage.Hash(), time.Now(),
		zpay32.Description("pay"),
	)
	require.NoError(t, err)

	paymentRequest, err := invoice.Encode(zpay32.MessageSigner{
		SignCompact: func(msg []byte) ([]byte, error) {
			return ecdsa.SignCompact(invoiceKey, msg, true), nil
		},
	})
	require.NoError(t, err)

	return paymentRequest
}

// configureTestPayClient sets the regtest invoice network on a test client.
func configureTestPayClient(client *SwapClient) *SwapClient {
	client.SetChainParams(&chaincfg.RegressionNetParams)

	return client
}

// testInSwapConfig returns a valid fake in-swap quote for the standard pay
// invoice used by the tests.
func testInSwapConfig(serverPubkey *btcec.PublicKey, preimage lntypes.Preimage,
	expiry time.Time) *InSwapConfig {

	return &InSwapConfig{
		PaymentHash:  preimage.Hash(),
		AmountSat:    testInSwapAmountSat,
		FeeSat:       testInSwapFeeSat,
		ServerPubkey: serverPubkey,
		VHTLCConfig: VHTLCConfig{
			RefundLocktime:                       144,
			UnilateralClaimDelay:                 12,
			UnilateralRefundDelay:                24,
			UnilateralRefundWithoutReceiverDelay: 36,
		},
		Expiry: expiry,
	}
}

// cloneInSwapConfig returns a shallow copy of cfg for validation tests that
// mutate one quoted field at a time.
func cloneInSwapConfig(cfg *InSwapConfig) *InSwapConfig {
	clone := *cfg

	return &clone
}

// TestQuotePayViaLightningReturnsBoundPreview verifies the non-mutating quote
// path validates the server preview without creating an in-swap.
func TestQuotePayViaLightningReturnsBoundPreview(t *testing.T) {
	t.Parallel()

	preimage, err := NewPreimage()
	require.NoError(t, err)
	invoice := testValidPayInvoice(t, preimage)

	expiry := time.Now().Add(time.Minute)
	serverConn := &testInSwapServerConn{
		quote: &InSwapQuote{
			PaymentHash:      preimage.Hash(),
			InvoiceAmountSat: testInSwapInvoiceSat,
			AmountSat:        testInSwapAmountSat,
			FeeSat:           testInSwapFeeSat,
			Expiry:           expiry,
			SettlementType:   SettlementTypeLightning,
			ExceedsMaxFee:    true,
		},
	}
	client := configureTestPayClient(
		NewSwapClient(serverConn, nil, nil, nil),
	)

	quote, err := client.QuotePayViaLightning(
		t.Context(), invoice, testInSwapFeeSat-1,
	)
	require.NoError(t, err)
	require.Equal(t, preimage.Hash(), quote.PaymentHash)
	require.Equal(t, uint64(testInSwapInvoiceSat),
		quote.InvoiceAmountSat)
	require.Equal(t, uint64(testInSwapAmountSat), quote.AmountSat)
	require.Equal(t, uint64(testInSwapFeeSat), quote.FeeSat)
	require.True(t, quote.ExceedsMaxFee)
	require.Equal(t, SettlementTypeLightning, quote.SettlementType)
	require.Equal(t, 1, serverConn.quoteCalls)
	require.Equal(t, invoice, serverConn.quoteInvoice)
	require.Equal(t, uint64(testInSwapFeeSat-1),
		serverConn.quoteMaxFeeSat)
	require.Zero(t, serverConn.createCalls)
}

// TestValidateInSwapPreviewAllowsCreditOnlyZeroAmount verifies credit-only
// quotes can report zero Ark funding while still binding to the invoice.
func TestValidateInSwapPreviewAllowsCreditOnlyZeroAmount(t *testing.T) {
	t.Parallel()

	preimage, err := NewPreimage()
	require.NoError(t, err)
	invoice := testValidPayInvoice(t, preimage)

	quote := &InSwapQuote{
		PaymentHash:      preimage.Hash(),
		InvoiceAmountSat: testInSwapInvoiceSat,
		AmountSat:        0,
		FeeSat:           0,
		Expiry:           time.Now().Add(time.Minute),
		SettlementType:   SettlementTypeCredit,
		CreditQuote: &CreditQuote{
			MustUseCredit:    true,
			CreditAppliedSat: uint64(testInSwapInvoiceSat),
		},
	}

	err = validateInSwapPreview(
		invoice, quote, testInSwapInvoiceSat,
		&chaincfg.RegressionNetParams,
	)
	require.NoError(t, err)
}

// TestInSwapValidationRejectsArkChannelSettlement verifies the receive-only
// settlement result cannot be supplied as a pay-side quote.
func TestInSwapValidationRejectsArkChannelSettlement(t *testing.T) {
	t.Parallel()

	serverPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	preimage, err := NewPreimage()
	require.NoError(t, err)
	invoice := testValidPayInvoice(t, preimage)

	quote := &InSwapQuote{
		PaymentHash:      preimage.Hash(),
		InvoiceAmountSat: testInSwapInvoiceSat,
		AmountSat:        testInSwapAmountSat,
		FeeSat:           testInSwapFeeSat,
		Expiry:           time.Now().Add(time.Minute),
		SettlementType:   SettlementTypeArkChannel,
	}
	err = validateInSwapPreview(
		invoice, quote, 0, &chaincfg.RegressionNetParams,
	)
	require.ErrorContains(t, err, "unknown in-swap settlement type")

	cfg := testInSwapConfig(
		serverPriv.PubKey(), preimage, time.Now().Add(time.Minute),
	)
	cfg.SettlementType = SettlementTypeArkChannel
	err = validateInSwapQuote(
		invoice, testInSwapFeeSat, 0, cfg,
		&chaincfg.RegressionNetParams,
	)
	require.ErrorContains(t, err, "unknown in-swap settlement type")
}

// TestValidateInSwapQuoteRejectsServerMismatches verifies the client treats
// the swap server response as a quote that must match the caller's invoice.
func TestValidateInSwapQuoteRejectsServerMismatches(t *testing.T) {
	t.Parallel()

	serverPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	preimage, err := NewPreimage()
	require.NoError(t, err)
	invoice := testValidPayInvoice(t, preimage)

	cfg := testInSwapConfig(
		serverPriv.PubKey(), preimage, time.Now().Add(time.Minute),
	)
	err = validateInSwapQuote(
		invoice, testInSwapFeeSat, 0, cfg,
		&chaincfg.RegressionNetParams,
	)
	require.NoError(t, err)

	otherPreimage, err := NewPreimage()
	require.NoError(t, err)

	tests := []struct {
		name        string
		invoice     string
		maxFeeSat   uint64
		chainParams *chaincfg.Params
		mutate      func(*InSwapConfig)
		wantErr     string
	}{{
		name:        "missing chain params",
		invoice:     invoice,
		maxFeeSat:   testInSwapFeeSat,
		chainParams: nil,
		wantErr:     "chain params",
	}, {
		name:        "wrong network",
		invoice:     invoice,
		maxFeeSat:   testInSwapFeeSat,
		chainParams: &chaincfg.MainNetParams,
		wantErr:     "decode invoice",
	}, {
		name:        "payment hash mismatch",
		invoice:     invoice,
		maxFeeSat:   testInSwapFeeSat,
		chainParams: &chaincfg.RegressionNetParams,
		mutate: func(cfg *InSwapConfig) {
			cfg.PaymentHash = otherPreimage.Hash()
		},
		wantErr: "payment hash does not match",
	}, {
		name:        "fee above caller limit",
		invoice:     invoice,
		maxFeeSat:   testInSwapFeeSat - 1,
		chainParams: &chaincfg.RegressionNetParams,
		wantErr:     "exceeds max fee",
	}, {
		name:        "fee overflows int64",
		invoice:     invoice,
		maxFeeSat:   ^uint64(0),
		chainParams: &chaincfg.RegressionNetParams,
		mutate: func(cfg *InSwapConfig) {
			cfg.FeeSat = maxInt64Uint + 1
		},
		wantErr: "fee overflows int64 range",
	}, {
		name:        "amount below invoice plus fee",
		invoice:     invoice,
		maxFeeSat:   testInSwapFeeSat,
		chainParams: &chaincfg.RegressionNetParams,
		mutate: func(cfg *InSwapConfig) {
			cfg.AmountSat--
		},
		wantErr: "does not equal invoice amount",
	}, {
		name:        "amount above invoice plus fee",
		invoice:     invoice,
		maxFeeSat:   testInSwapFeeSat,
		chainParams: &chaincfg.RegressionNetParams,
		mutate: func(cfg *InSwapConfig) {
			cfg.AmountSat++
		},
		wantErr: "does not equal invoice amount",
	}}

	for _, test := range tests {
		test := test

		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			cfg := cloneInSwapConfig(cfg)
			if test.mutate != nil {
				test.mutate(cfg)
			}

			err := validateInSwapQuote(
				test.invoice, test.maxFeeSat, 0, cfg,
				test.chainParams,
			)
			require.ErrorContains(t, err, test.wantErr)
		})
	}
}

// TestValidateInSwapQuoteRejectsAmountlessInvoice verifies pay swaps require a
// payer-chosen amount because the client cannot infer it from a server quote.
func TestValidateInSwapQuoteRejectsAmountlessInvoice(t *testing.T) {
	t.Parallel()

	serverPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	preimage, err := NewPreimage()
	require.NoError(t, err)
	invoice := testAmountlessPayInvoice(t, preimage)

	cfg := testInSwapConfig(
		serverPriv.PubKey(), preimage, time.Now().Add(time.Minute),
	)
	err = validateInSwapQuote(
		invoice, testInSwapFeeSat, 0, cfg,
		&chaincfg.RegressionNetParams,
	)
	require.ErrorContains(t, err, "invoice amount")
}

// TestPaySessionRejectsUnboundInSwapQuote verifies quote validation runs
// before the client funds the server-returned vHTLC.
func TestPaySessionRejectsUnboundInSwapQuote(t *testing.T) {
	t.Parallel()

	clientPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	serverPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	preimage, err := NewPreimage()
	require.NoError(t, err)
	invoice := testValidPayInvoice(t, preimage)

	otherPreimage, err := NewPreimage()
	require.NoError(t, err)

	cfg := testInSwapConfig(
		serverPriv.PubKey(), otherPreimage, time.Now().Add(time.Minute),
	)
	serverConn := &testInSwapServerConn{
		cfg: cfg,
	}

	daemonConn := &testDaemonConn{
		identityKey: clientPriv.PubKey(),
		operatorKey: operatorPriv.PubKey(),
	}

	client := configureTestPayClient(
		NewSwapClient(serverConn, daemonConn, nil, nil),
	)

	session, err := client.StartPayViaLightning(
		t.Context(), invoice, testInSwapFeeSat,
	)
	require.Nil(t, session)
	require.ErrorContains(t, err, "payment hash does not match")
	require.Zero(t, daemonConn.sendPolicyCalls)
}

// TestPaySessionRejectsUnorderedVHTLC verifies a newly proposed policy is
// rejected before the client derives or funds its output.
func TestPaySessionRejectsUnorderedVHTLC(t *testing.T) {
	t.Parallel()

	clientPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	serverPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	preimage, err := NewPreimage()
	require.NoError(t, err)
	invoice := testValidPayInvoice(t, preimage)
	cfg := testInSwapConfig(
		serverPriv.PubKey(), preimage, time.Now().Add(time.Minute),
	)
	cfg.VHTLCConfig.UnilateralClaimDelay = 25
	cfg.VHTLCConfig.UnilateralRefundDelay = 24

	serverConn := &testInSwapServerConn{cfg: cfg}
	daemonConn := &testDaemonConn{
		identityKey: clientPriv.PubKey(),
		operatorKey: operatorPriv.PubKey(),
	}
	client := configureTestPayClient(
		NewSwapClient(serverConn, daemonConn, nil, nil),
	)

	session, err := client.StartPayViaLightning(
		t.Context(), invoice, testInSwapFeeSat,
	)
	require.Nil(t, session)
	require.ErrorContains(t, err, "unilateral claim delay 25 exceeds")
	require.Zero(t, daemonConn.sendPolicyCalls)
}

// TestPaySessionCreditOnlyStartCompletesWithoutVHTLC verifies credit-only
// pays can complete during creation without forcing the Loop FSM through a
// vHTLC funding state.
func TestPaySessionCreditOnlyStartCompletesWithoutVHTLC(t *testing.T) {
	t.Parallel()

	clientPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	preimage, err := NewPreimage()
	require.NoError(t, err)
	invoice := testValidPayInvoice(t, preimage)
	creditSat := uint64(testInSwapInvoiceSat)

	serverConn := &testInSwapServerConn{
		cfg: &InSwapConfig{
			PaymentHash:    preimage.Hash(),
			AmountSat:      0,
			FeeSat:         0,
			SettlementType: SettlementTypeCredit,
			CreditQuote: &CreditQuote{
				MustUseCredit:    true,
				CreditAppliedSat: creditSat,
			},
			Preimage: &preimage,
			Expiry:   time.Now().Add(time.Minute),
		},
	}

	daemonConn := &testDaemonConn{
		identityKey: clientPriv.PubKey(),
	}

	client := configureTestPayClient(
		NewSwapClient(serverConn, daemonConn, nil, nil),
	)

	session, err := client.StartPayViaLightningWithCredits(
		t.Context(), invoice, testInSwapFeeSat, creditSat,
	)
	require.NoError(t, err)
	require.Equal(t, PayStateCompleted, session.State())
	require.Zero(t, daemonConn.sendPolicyCalls)
	require.Equal(t, 1, serverConn.createCalls)
	require.Equal(
		t, clientPriv.PubKey().SerializeCompressed(),
		serverConn.createAccountKey,
	)
	require.Equal(t, creditSat, serverConn.createMaxCreditSat)

	result, err := session.Wait(t.Context())
	require.NoError(t, err)
	require.Equal(t, preimage.Hash(), result.PaymentHash)
	require.Equal(t, preimage, result.Preimage)
}

// TestPaySessionCreditOnlyStartPersistsPreimage pins the write order the
// wallet's credit projector relies on: by the time
// StartPayViaLightningWithCredits returns for a credit-settled pay (the call
// the credit FSM makes before it begins polling for settlement), the swap row
// is durable and already carries the preimage.
func TestPaySessionCreditOnlyStartPersistsPreimage(t *testing.T) {
	t.Parallel()

	clientPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	preimage, err := NewPreimage()
	require.NoError(t, err)
	invoice := testValidPayInvoice(t, preimage)
	creditSat := uint64(testInSwapInvoiceSat)

	serverConn := &testInSwapServerConn{
		cfg: &InSwapConfig{
			PaymentHash:    preimage.Hash(),
			SettlementType: SettlementTypeCredit,
			CreditQuote: &CreditQuote{
				MustUseCredit:    true,
				CreditAppliedSat: creditSat,
			},
			Preimage: &preimage,
			Expiry:   time.Now().Add(time.Minute),
		},
	}
	daemonConn := &testDaemonConn{identityKey: clientPriv.PubKey()}

	store := newTestSwapStore(t)
	client := configureTestPayClient(
		NewSwapClientWithStore(serverConn, daemonConn, nil, nil, store),
	)

	_, err = client.StartPayViaLightningWithCredits(
		t.Context(), invoice, testInSwapFeeSat, creditSat,
	)
	require.NoError(t, err)

	hash := preimage.Hash()
	row, err := store.queries.GetPaySwap(t.Context(), hash[:])
	require.NoError(t, err)
	require.Equal(t, preimage[:], row.Preimage)
}

// TestPayViaLightningReturnsClaimPreimage asserts the SDK recovers the
// preimage from the spending OOR package after the vHTLC is claimed.
func TestPayViaLightningReturnsClaimPreimage(t *testing.T) {
	t.Parallel()

	clientPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	serverPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	preimage, err := NewPreimage()
	require.NoError(t, err)
	invoice := testValidPayInvoice(t, preimage)

	serverConn := &testInSwapServerConn{
		cfg: &InSwapConfig{
			PaymentHash:  preimage.Hash(),
			AmountSat:    testInSwapAmountSat,
			FeeSat:       testInSwapFeeSat,
			ServerPubkey: serverPriv.PubKey(),
			VHTLCConfig: VHTLCConfig{
				RefundLocktime:                       144,
				UnilateralClaimDelay:                 12,
				UnilateralRefundDelay:                24,
				UnilateralRefundWithoutReceiverDelay: 36,
			},
			Expiry: time.Now().Add(time.Minute),
		},
	}

	daemonConn := &testDaemonConn{
		identityKey:   clientPriv.PubKey(),
		operatorKey:   operatorPriv.PubKey(),
		sendSessionID: "funding-session",
		sendOutpoint:  "funding-session:0",
		spentVTXO: &VTXOInfo{
			SpentByTxID: "0123456789abcdef0123456789abcdef" +
				"0123456789abcdef0123456789abcdef",
		},
		indexedPackage: &OORPackageInfo{
			CheckpointPSBTs: [][]byte{
				testCheckpointPSBTWithPreimage(
					t, preimage[:],
				),
			},
		},
	}

	client := configureTestPayClient(
		NewSwapClient(serverConn, daemonConn, nil, nil),
	)
	client.waitPollInterval = time.Millisecond
	client.fundingExpiryBuffer = 0

	result, err := client.PayViaLightning(
		t.Context(), invoice, testInSwapFeeSat,
	)
	require.NoError(t, err)
	require.Equal(t, preimage.Hash(), result.PaymentHash)
	require.Equal(t, preimage, result.Preimage)
	require.Equal(t, "funding-session", result.FundingSessionID)
	require.EqualValues(t, testInSwapFeeSat, result.FeeSat)
	require.NotEmpty(t, daemonConn.lastSendPolicy)
	require.Equal(
		t, []string{inSwapFundingIdempotencyKey(preimage.Hash())},
		daemonConn.sendPolicyKeys,
	)
}

// TestPayViaLightningRequiresClaimPreimage asserts the pay FSM never treats an
// absent live vHTLC as completion unless the claim preimage is actually
// indexed.
func TestPayViaLightningRequiresClaimPreimage(t *testing.T) {
	t.Parallel()

	clientPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	serverPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	preimage, err := NewPreimage()
	require.NoError(t, err)
	invoice := testValidPayInvoice(t, preimage)

	serverConn := &testInSwapServerConn{
		cfg: &InSwapConfig{
			PaymentHash:  preimage.Hash(),
			AmountSat:    testInSwapAmountSat,
			FeeSat:       testInSwapFeeSat,
			ServerPubkey: serverPriv.PubKey(),
			VHTLCConfig: VHTLCConfig{
				RefundLocktime:                       144,
				UnilateralClaimDelay:                 12,
				UnilateralRefundDelay:                24,
				UnilateralRefundWithoutReceiverDelay: 36,
			},
			Expiry: time.Now().Add(200 * time.Millisecond),
		},
	}

	daemonConn := &testDaemonConn{
		identityKey:   clientPriv.PubKey(),
		operatorKey:   operatorPriv.PubKey(),
		sendSessionID: "funding-session",
		sendOutpoint:  "funding-session:0",
	}

	client := configureTestPayClient(
		NewSwapClient(serverConn, daemonConn, nil, nil),
	)
	client.waitPollInterval = time.Millisecond

	result, err := client.PayViaLightning(
		t.Context(), invoice, testInSwapFeeSat,
	)
	require.ErrorIs(t, err, errSwapExpired)
	require.Nil(t, result)
}

// TestPaySessionFailsFastWhenFundingOORRejected asserts that when the operator
// rejects the vHTLC funding OOR (so no vHTLC is ever created), the pay session
// fails fast with the operator's reason instead of polling for a claim that can
// never arrive and then attempting to refund a non-existent vHTLC. This is the
// in-Ark wedge from darepo-client#938: the funding OOR fails asynchronously
// after submit, and the indexer's "script not registered for principal"
// rejection cannot by itself distinguish a rejected funding OOR from a
// funded-but-not-locally-queryable one — the daemon's OOR session status can.
func TestPaySessionFailsFastWhenFundingOORRejected(t *testing.T) {
	t.Parallel()

	clientPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	serverPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	preimage, err := NewPreimage()
	require.NoError(t, err)
	invoice := testValidPayInvoice(t, preimage)

	serverConn := &testInSwapServerConn{
		cfg: &InSwapConfig{
			PaymentHash:  preimage.Hash(),
			AmountSat:    testInSwapAmountSat,
			FeeSat:       testInSwapFeeSat,
			ServerPubkey: serverPriv.PubKey(),
			VHTLCConfig: VHTLCConfig{
				RefundLocktime:                       144,
				UnilateralClaimDelay:                 12,
				UnilateralRefundDelay:                24,
				UnilateralRefundWithoutReceiverDelay: 36,
			},
			// Generous expiry so the swap can only terminate via
			// the funding-rejection guard, never via a deadline.
			Expiry: time.Now().Add(time.Hour),
		},
	}

	// Model the operator rejecting the funding OOR: the daemon's durable
	// OOR session reports FAILED with a reason, while the vHTLC stays
	// unqueryable via the indexer ("script not registered for principal"),
	// exactly as a same-Ark receiver's vHTLC appears to the payer.
	const rejectReason = "recipient script not registered for principal"
	daemonConn := &testDaemonConn{
		identityKey:   clientPriv.PubKey(),
		operatorKey:   operatorPriv.PubKey(),
		blockHeight:   100,
		sendSessionID: "funding-session",
		sendOutpoint:  "funding:0",
		liveLookupErr: errors.New(
			"indexer query failed: script not registered for " +
				"principal",
		),
		oorSession: &waverpc.OORSessionInfo{
			Status: waverpc.
				OORSessionStatus_OOR_SESSION_STATUS_FAILED,
			FailureReason:    rejectReason,
			FailedBeforePonr: true,
		},
	}

	store := newTestSwapStore(t)
	client := configureTestPayClient(
		NewSwapClientWithStore(serverConn, daemonConn, nil, nil, store),
	)
	client.waitPollInterval = time.Millisecond
	client.refundLocktimeBuffer = 0

	session, err := client.StartPayViaLightning(
		t.Context(), invoice, testInSwapFeeSat,
	)
	require.NoError(t, err)

	_, err = session.Wait(t.Context())

	// The swap fails fast with the operator's rejection reason surfaced,
	// rather than expiring or refunding.
	require.Error(t, err)
	require.NotErrorIs(t, err, errSwapExpired)
	require.NotErrorIs(t, err, ErrSwapRefunded)
	require.Contains(t, err.Error(), "funding OOR rejected")
	require.Contains(t, err.Error(), rejectReason)

	// The session ends in the terminal failed state.
	require.Equal(t, PayStateFailed, session.State())

	// Fail-fast: it never attempted to refund a non-existent vHTLC...
	require.Zero(t, daemonConn.sendCustomCalls)

	// ...and it cancelled the refund recovery that was armed optimistically
	// from the local funding metadata.
	require.GreaterOrEqual(t, daemonConn.cancelCalls, 1)
}

// TestPaySessionKeepsRecoveryWhenFundingOORFailsPastPONR asserts that a funding
// OOR the daemon reports as failed without proving it failed before the point
// of no return does not fail the swap or cancel refund recovery. Past that
// point the operator holds a co-signed spend, so the vHTLC may exist, and
// cancelling recovery would strand it. This covers a post-PONR failure and a
// daemon that does not report the flag.
func TestPaySessionKeepsRecoveryWhenFundingOORFailsPastPONR(t *testing.T) {
	t.Parallel()

	clientPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	serverPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	preimage, err := NewPreimage()
	require.NoError(t, err)
	invoice := testValidPayInvoice(t, preimage)

	serverConn := &testInSwapServerConn{
		cfg: testInSwapConfig(
			serverPriv.PubKey(), preimage,
			time.Now().Add(time.Hour),
		),
	}
	daemonConn := &testDaemonConn{
		identityKey:   clientPriv.PubKey(),
		operatorKey:   operatorPriv.PubKey(),
		blockHeight:   100,
		sendSessionID: "funding-session",
		sendOutpoint:  "funding:0",
		liveLookupErr: errors.New(
			"indexer query failed: script not registered for " +
				"principal",
		),
		oorSession: &waverpc.OORSessionInfo{
			Status: waverpc.
				OORSessionStatus_OOR_SESSION_STATUS_FAILED,
			FailureReason: "finalize lost",
		},
	}

	store := newTestSwapStore(t)
	client := configureTestPayClient(
		NewSwapClientWithStore(serverConn, daemonConn, nil, nil, store),
	)
	client.waitPollInterval = time.Millisecond
	client.refundLocktimeBuffer = 0

	session, err := client.StartPayViaLightning(
		t.Context(), invoice, testInSwapFeeSat,
	)
	require.NoError(t, err)

	_, err = session.Wait(t.Context())
	require.ErrorContains(t, err, "after the point of no return")
	require.ErrorContains(t, err, "finalize lost")

	// The swap needs intervention rather than failing, and the refund
	// recovery armed from the local funding metadata is left in place.
	require.Equal(t, PayStateNeedsIntervention, session.State())
	require.Equal(t, 1, daemonConn.armRecoveryCalls)
	require.Zero(t, daemonConn.cancelCalls)
	require.Zero(t, daemonConn.sendCustomCalls)
}

// TestPaySessionFundingAdmissionRejectionIsTerminal asserts that a daemon
// rejection raised before any input is selected (insufficient funds, locked
// liquidity, or sub-minimum change) fails the pay swap terminally. The swap
// must not stay resumable, because a later restart would otherwise pay an
// invoice the caller abandoned.
func TestPaySessionFundingAdmissionRejectionIsTerminal(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		code codes.Code
		msg  string
	}{
		{
			name: "insufficient funds",
			code: codes.ResourceExhausted,
			msg:  "insufficient spendable funds: need 2000",
		},
		{
			name: "locked liquidity",
			code: codes.Aborted,
			msg:  "vtxo liquidity temporarily locked",
		},
		{
			name: "sub-minimum change",
			code: codes.OutOfRange,
			msg: "change below minimum vtxo amount: change 969 " +
				"is below minimum change amount 1000",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			store := newTestSwapStore(t)

			clientPriv, err := btcec.NewPrivateKey()
			require.NoError(t, err)

			operatorPriv, err := btcec.NewPrivateKey()
			require.NoError(t, err)

			serverPriv, err := btcec.NewPrivateKey()
			require.NoError(t, err)

			preimage, err := NewPreimage()
			require.NoError(t, err)
			invoice := testValidPayInvoice(t, preimage)

			start := time.Unix(1_700_000_000, 0)
			serverConn := &testInSwapServerConn{
				cfg: testInSwapConfig(
					serverPriv.PubKey(), preimage,
					start.Add(time.Hour),
				),
			}
			daemonConn := &testDaemonConn{
				identityKey: clientPriv.PubKey(),
				operatorKey: operatorPriv.PubKey(),
				blockHeight: 100,
			}

			// The probe finds no in-flight attempt for the key.
			daemonConn.sendPolicyHook = func(call int, _ string) (
				*OORSendResult, error) {

				opts := daemonConn.sendPolicyOpts[call-1]
				if opts.ExistingOnly {
					return nil, status.Error(
						codes.NotFound,
						"no active OOR transfer",
					)
				}

				return nil, status.Error(tc.code, tc.msg)
			}

			client := configureTestPayClient(
				NewSwapClientWithStore(
					serverConn, daemonConn, nil, nil, store,
				),
			)
			client.now = func() time.Time { return start }

			session, err := client.StartPayViaLightning(
				t.Context(), invoice, testInSwapFeeSat,
			)
			require.NoError(t, err)

			_, err = session.Wait(t.Context())
			require.Error(t, err)
			require.Contains(t, err.Error(), tc.msg)
			require.Equal(t, PayStateFailed, session.State())
			require.True(
				t, daemonConn.sendPolicyOpts[1].ExistingOnly,
			)
			require.Equal(t, 2, daemonConn.sendPolicyCalls)

			// The terminal failure is what subscribers see.
			summary, err := client.GetSwapSummary(
				t.Context(), preimage.Hash(),
			)
			require.NoError(t, err)
			require.False(t, summary.Pending)

			// A restart must not pick the swap back up.
			pending, err := client.ListSwapSummaries(
				t.Context(), true,
			)
			require.NoError(t, err)
			require.Empty(t, pending)

			resumed, err := client.ResumePayViaLightning(
				t.Context(), preimage.Hash(),
			)
			require.NoError(t, err)
			require.Equal(t, PayStateFailed, resumed.State())
			require.Equal(t, 2, daemonConn.sendPolicyCalls)
		})
	}
}

// TestPaySessionFundingRejectionAdoptsInFlightAttempt asserts that an
// admission rejection does not fail the swap when the existing-only probe finds
// the swap's own accepted attempt. The first send's response was lost and its
// attempt row is not yet committed, so the keyed replay misses it and the
// selection sees the attempt's own locked inputs.
func TestPaySessionFundingRejectionAdoptsInFlightAttempt(t *testing.T) {
	t.Parallel()

	for _, code := range []codes.Code{
		codes.Aborted, codes.ResourceExhausted, codes.OutOfRange,
	} {
		t.Run(code.String(), func(t *testing.T) {
			t.Parallel()

			store := newTestSwapStore(t)

			clientPriv, err := btcec.NewPrivateKey()
			require.NoError(t, err)

			operatorPriv, err := btcec.NewPrivateKey()
			require.NoError(t, err)

			serverPriv, err := btcec.NewPrivateKey()
			require.NoError(t, err)

			preimage, err := NewPreimage()
			require.NoError(t, err)
			invoice := testValidPayInvoice(t, preimage)

			start := time.Unix(1_700_000_000, 0)
			serverConn := &testInSwapServerConn{
				cfg: testInSwapConfig(
					serverPriv.PubKey(), preimage,
					start.Add(time.Hour),
				),
			}
			daemonConn := &testDaemonConn{
				identityKey: clientPriv.PubKey(),
				operatorKey: operatorPriv.PubKey(),
				blockHeight: 100,
			}
			daemonConn.sendPolicyHook = func(call int, _ string) (
				*OORSendResult, error) {

				opts := daemonConn.sendPolicyOpts[call-1]
				if opts.ExistingOnly {
					return &OORSendResult{
						SessionID:         "own",
						RecipientOutpoint: "own:0",
					}, nil
				}

				return nil, status.Error(
					code, "own attempt holds the inputs",
				)
			}

			client := configureTestPayClient(
				NewSwapClientWithStore(
					serverConn, daemonConn, nil, nil, store,
				),
			)
			client.waitPollInterval = time.Millisecond
			client.now = func() time.Time { return start }

			session, err := client.StartPayViaLightning(
				t.Context(), invoice, testInSwapFeeSat,
			)
			require.NoError(t, err)

			err = session.runUntil(
				t.Context(), PayStateWaitingForClaim,
			)
			require.NoError(t, err)
			require.Equal(
				t, PayStateWaitingForClaim, session.State(),
			)

			require.Equal(t, 2, daemonConn.sendPolicyCalls)
			require.True(
				t, daemonConn.sendPolicyOpts[1].ExistingOnly,
			)
			require.Equal(
				t, "own", session.fundingSessionID,
			)
			require.Equal(t, "own:0", session.vhtlcOutpoint)
		})
	}
}

// TestPaySessionRefundsFundedVHTLCOnTimeout asserts a pay session
// automatically sweeps its funded vHTLC back through the sender refund path
// once the server claim deadline elapses.
func TestPaySessionRefundsFundedVHTLCOnTimeout(t *testing.T) {
	t.Parallel()

	store := newTestSwapStore(t)

	clientPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	refundScript, err := txscript.PayToTaprootScript(clientPriv.PubKey())
	require.NoError(t, err)

	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	serverPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	preimage, err := NewPreimage()
	require.NoError(t, err)
	invoice := testValidPayInvoice(t, preimage)

	now := time.Unix(1_700_000_000, 0)
	serverConn := &testInSwapServerConn{
		cfg: &InSwapConfig{
			PaymentHash:  preimage.Hash(),
			AmountSat:    testInSwapAmountSat,
			FeeSat:       testInSwapFeeSat,
			ServerPubkey: serverPriv.PubKey(),
			VHTLCConfig: VHTLCConfig{
				RefundLocktime:                       100,
				UnilateralClaimDelay:                 12,
				UnilateralRefundDelay:                24,
				UnilateralRefundWithoutReceiverDelay: 36,
			},
			Expiry: now.Add(time.Millisecond),
		},
	}

	daemonConn := &testDaemonConn{
		identityKey:   clientPriv.PubKey(),
		operatorKey:   operatorPriv.PubKey(),
		blockHeight:   100,
		sendSessionID: "refund-session",
		vhtlc: &VTXOInfo{
			Outpoint:  "funding:0",
			AmountSat: testInSwapAmountSat,
		},
		receiveInfo: &ReceiveInfo{
			PubKeyXOnly: schnorr.SerializePubKey(
				clientPriv.PubKey(),
			),
			PkScript: refundScript,
		},
		spendOnCustom: true,
	}

	client := configureTestPayClient(
		NewSwapClientWithStore(
			serverConn, daemonConn, nil, nil, store,
		),
	)
	client.waitPollInterval = time.Millisecond
	client.refundLocktimeBuffer = 0
	client.now = func() time.Time { return now }

	session, err := client.StartPayViaLightning(
		t.Context(), invoice, testInSwapFeeSat,
	)
	require.NoError(t, err)

	client.now = func() time.Time {
		return now.Add(2 * time.Millisecond)
	}

	_, err = session.Wait(t.Context())
	require.ErrorIs(t, err, ErrSwapRefunded)
	require.Equal(t, 1, daemonConn.sendCustomCalls)
	require.NotEmpty(t, daemonConn.lastClaimInput[0].SpendPath)

	resumed, err := client.ResumePayViaLightning(
		t.Context(), preimage.Hash(),
	)
	require.NoError(t, err)
	require.Equal(t, PayStateRefunded, resumed.State())
	require.Equal(t, "refund-session", resumed.refundSessionID)
}

// TestPaySessionCooperativeRefundsBeforeTimeout asserts a pay session can
// sweep a funded vHTLC immediately once the swap server has safely failed the
// Lightning payment and signs the exact prepared refund checkpoint.
func TestPaySessionCooperativeRefundsBeforeTimeout(t *testing.T) {
	t.Parallel()

	store := newTestSwapStore(t)

	clientPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	refundScript, err := txscript.PayToTaprootScript(clientPriv.PubKey())
	require.NoError(t, err)

	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	serverPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	preimage, err := NewPreimage()
	require.NoError(t, err)
	invoice := testValidPayInvoice(t, preimage)

	serverConn := &testInSwapServerConn{
		cfg: &InSwapConfig{
			PaymentHash:  preimage.Hash(),
			AmountSat:    testInSwapAmountSat,
			FeeSat:       testInSwapFeeSat,
			ServerPubkey: serverPriv.PubKey(),
			VHTLCConfig: VHTLCConfig{
				RefundLocktime:                       100,
				UnilateralClaimDelay:                 12,
				UnilateralRefundDelay:                24,
				UnilateralRefundWithoutReceiverDelay: 36,
			},
			Expiry: time.Now().Add(time.Minute),
		},
		refundAuthorization: testRefundAuthorization(
			serverPriv.PubKey(),
		),
	}

	daemonConn := &testDaemonConn{
		identityPriv:  clientPriv,
		identityKey:   clientPriv.PubKey(),
		operatorKey:   operatorPriv.PubKey(),
		blockHeight:   50,
		sendSessionID: "refund-session",
		vhtlc: &VTXOInfo{
			Outpoint:  "funding:0",
			AmountSat: testInSwapAmountSat,
		},
		receiveInfo: &ReceiveInfo{
			PubKeyXOnly: schnorr.SerializePubKey(
				clientPriv.PubKey(),
			),
			PkScript: refundScript,
		},
		spendOnCustom: true,
	}

	client := configureTestPayClient(
		NewSwapClientWithStore(
			serverConn, daemonConn, nil, nil, store,
		),
	)
	client.waitPollInterval = time.Millisecond
	client.refundLocktimeBuffer = 0

	session, err := client.StartPayViaLightning(
		t.Context(), invoice, testInSwapFeeSat,
	)
	require.NoError(t, err)

	_, err = session.Wait(t.Context())
	require.ErrorIs(t, err, ErrSwapRefunded)
	require.Equal(t, 1, daemonConn.sendCustomCalls)
	require.NotNil(t, serverConn.refundAuthorizeReq)
	require.Equal(
		t, "funding:0",
		serverConn.refundAuthorizeReq.GetVhtlcOutpoint(),
	)
	require.EqualValues(
		t, testInSwapAmountSat,
		serverConn.refundAuthorizeReq.GetVhtlcAmountSat(),
	)
	require.Equal(
		t, []byte("checkpoint"),
		serverConn.refundAuthorizeReq.GetCheckpointPsbt(),
	)
	require.Equal(
		t, []byte("ark"), serverConn.refundAuthorizeReq.GetArkPsbt(),
	)
	req := serverConn.refundAuthorizeReq
	proof := req.GetOwnerProof()
	require.NotNil(t, proof)
	require.Equal(
		t, daemonConn.receiveInfo.PubKeyXOnly, req.GetRefundPubkey(),
	)
	authorization, err := schnorr.ParseSignature(proof.GetSignature())
	require.NoError(t, err)
	message := swapRecoveryAuthMessage(
		swapRecoveryAuthRefundPayout, proof.GetClientIdentityPubkey(),
		proof.GetTimestampUnix(), proof.GetNonce(),
		req.GetPaymentHash(), req.GetCheckpointPsbt(), req.GetArkPsbt(),
		req.GetRefundPubkey(),
	)
	digest := chainhash.TaggedHash([]byte(swapRecoveryAuthTag), message)
	require.True(t, authorization.Verify(digest[:], clientPriv.PubKey()))
	require.Len(t, daemonConn.lastClaimInput, 1)
	require.True(t, daemonConn.lastClaimInput[0].PreserveSourceOwners)
	require.Len(t, daemonConn.lastClaimInput[0].PayoutSignatures, 1)
	require.Equal(
		t, []byte("payout-sig"),
		daemonConn.lastClaimInput[0].PayoutSignatures[0].Signature,
	)
	require.Len(t, daemonConn.lastClaimInput[0].ExternalSignatures, 1)
	require.Equal(
		t, []byte("server-sig"),
		daemonConn.lastClaimInput[0].ExternalSignatures[0].Signature,
	)

	resumed, err := client.ResumePayViaLightning(
		t.Context(), preimage.Hash(),
	)
	require.NoError(t, err)
	require.Equal(t, PayStateRefunded, resumed.State())
	require.Equal(t, "refund-session", resumed.refundSessionID)
}

// TestPaySessionCooperativeRefundUsesLocalFundingMetadata asserts the refund
// path can proceed from the persisted funding response when the authoritative
// indexer rejects the vHTLC script lookup for the client's principal.
func TestPaySessionCooperativeRefundUsesLocalFundingMetadata(t *testing.T) {
	t.Parallel()

	store := newTestSwapStore(t)

	clientPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	refundScript, err := txscript.PayToTaprootScript(clientPriv.PubKey())
	require.NoError(t, err)

	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	serverPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	preimage, err := NewPreimage()
	require.NoError(t, err)
	invoice := testValidPayInvoice(t, preimage)

	serverConn := &testInSwapServerConn{
		cfg: &InSwapConfig{
			PaymentHash:  preimage.Hash(),
			AmountSat:    testInSwapAmountSat,
			FeeSat:       testInSwapFeeSat,
			ServerPubkey: serverPriv.PubKey(),
			VHTLCConfig: VHTLCConfig{
				RefundLocktime:                       100,
				UnilateralClaimDelay:                 12,
				UnilateralRefundDelay:                24,
				UnilateralRefundWithoutReceiverDelay: 36,
			},
			Expiry: time.Now().Add(time.Minute),
		},
		refundAuthorization: testRefundAuthorization(
			serverPriv.PubKey(),
		),
	}

	daemonConn := &testDaemonConn{
		identityKey:   clientPriv.PubKey(),
		operatorKey:   operatorPriv.PubKey(),
		blockHeight:   50,
		sendSessionID: "refund-session",
		sendOutpoint:  "funding:0",
		receiveInfo: &ReceiveInfo{
			PubKeyXOnly: schnorr.SerializePubKey(
				clientPriv.PubKey(),
			),
			PkScript: refundScript,
		},
		spendOnCustom: true,
	}
	daemonConn.liveLookupHook = func(call int) (*VTXOInfo, error) {
		if call <= 2 {
			return nil, unregisteredScriptIndexerErr()
		}

		scriptKey := hex.EncodeToString(refundScript)
		if vtxo := daemonConn.liveByPkScript[scriptKey]; vtxo != nil {
			return vtxo, nil
		}

		return nil, nil
	}

	client := configureTestPayClient(
		NewSwapClientWithStore(
			serverConn, daemonConn, nil, nil, store,
		),
	)
	client.waitPollInterval = time.Millisecond
	client.refundLocktimeBuffer = 0

	session, err := client.StartPayViaLightning(
		t.Context(), invoice, testInSwapFeeSat,
	)
	require.NoError(t, err)

	_, err = session.Wait(t.Context())
	require.ErrorIs(t, err, ErrSwapRefunded)
	require.Equal(t, 1, daemonConn.sendPolicyCalls)
	require.GreaterOrEqual(t, daemonConn.liveLookupCalls, 1)
	require.Equal(t, 1, daemonConn.sendCustomCalls)
	require.NotNil(t, serverConn.refundAuthorizeReq)
	require.Equal(
		t, "funding:0",
		serverConn.refundAuthorizeReq.GetVhtlcOutpoint(),
	)
	require.EqualValues(
		t, testInSwapAmountSat,
		serverConn.refundAuthorizeReq.GetVhtlcAmountSat(),
	)
	require.Equal(t, "funding:0", session.vhtlcOutpoint)
	require.EqualValues(t, testInSwapAmountSat, session.vhtlcAmount)
}

// TestPaySessionCooperativeRefundWaitsForOutputBeforeTerminal verifies the
// client does not make a refund-accepted swap terminal before wallet recovery
// is visible. A caller retrying the same invoice should still see this swap as
// pending until the refund output or spent vHTLC is indexed.
func TestPaySessionCooperativeRefundWaitsForOutputBeforeTerminal(t *testing.T) {
	t.Parallel()

	store := newTestSwapStore(t)

	clientPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	refundScript, err := txscript.PayToTaprootScript(clientPriv.PubKey())
	require.NoError(t, err)

	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	serverPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	preimage, err := NewPreimage()
	require.NoError(t, err)
	invoice := testValidPayInvoice(t, preimage)

	serverConn := &testInSwapServerConn{
		cfg: &InSwapConfig{
			PaymentHash:  preimage.Hash(),
			AmountSat:    testInSwapAmountSat,
			FeeSat:       testInSwapFeeSat,
			ServerPubkey: serverPriv.PubKey(),
			VHTLCConfig: VHTLCConfig{
				RefundLocktime:                       100,
				UnilateralClaimDelay:                 12,
				UnilateralRefundDelay:                24,
				UnilateralRefundWithoutReceiverDelay: 36,
			},
			Expiry: time.Now().Add(time.Minute),
		},
		refundAuthorization: testRefundAuthorization(
			serverPriv.PubKey(),
		),
	}

	daemonConn := &testDaemonConn{
		identityKey:   clientPriv.PubKey(),
		operatorKey:   operatorPriv.PubKey(),
		blockHeight:   50,
		sendSessionID: "refund-session",
		sendOutpoint:  "funding:0",
		receiveInfo: &ReceiveInfo{
			PubKeyXOnly: schnorr.SerializePubKey(
				clientPriv.PubKey(),
			),
			PkScript: refundScript,
		},
	}
	daemonConn.liveLookupHook = func(call int) (*VTXOInfo, error) {
		if daemonConn.sendCustomCalls == 0 {
			return nil, unregisteredScriptIndexerErr()
		}

		return nil, nil
	}

	client := configureTestPayClient(
		NewSwapClientWithStore(
			serverConn, daemonConn, nil, nil, store,
		),
	)
	client.waitPollInterval = 5 * time.Millisecond
	client.refundLocktimeBuffer = 0

	session, err := client.StartPayViaLightning(
		t.Context(), invoice, testInSwapFeeSat,
	)
	require.NoError(t, err)

	err = session.runUntil(t.Context(), PayStateWaitingForClaim)
	require.NoError(t, err)
	require.Equal(t, PayStateWaitingForClaim, session.State())

	refunded, err := session.tryCooperativeRefund(t.Context())
	require.NoError(t, err)
	require.True(t, refunded)
	require.Equal(t, PayStateRefundInitiated, session.State())
	require.Equal(t, "refund-session", session.refundSessionID)
	require.Equal(t, 1, daemonConn.sendCustomCalls)
	require.NotNil(t, serverConn.refundAuthorizeReq)

	waitCtx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
	defer cancel()

	err = session.completeRefund(waitCtx)
	require.NoError(t, err)
	require.Equal(t, PayStateRefundInitiated, session.State())
	require.Equal(t, 1, daemonConn.oorSessionCalls)
	require.Equal(t, "refund-session", daemonConn.lastOORSessionID)

	daemonConn.oorSession = &waverpc.OORSessionInfo{
		SessionId: "refund-session",
		Status: waverpc.
			OORSessionStatus_OOR_SESSION_STATUS_COMPLETED,
		Phase: "completed",
	}

	err = session.completeRefund(t.Context())
	require.NoError(t, err)
	require.Equal(t, PayStateRefunded, session.State())
	require.Equal(t, 1, daemonConn.cancelCalls)
	require.Equal(
		t, recoveryReasonRefundSessionCompleted,
		daemonConn.lastCancel.GetReason(),
	)
}

// TestPaySessionCooperativeRefundIgnoresServerUnavailable asserts a pay
// session keeps waiting when refund authorization is not available from the
// swap server, such as while the swap daemon is restarting or when talking to
// an older server that does not implement the RPC.
func TestPaySessionCooperativeRefundIgnoresServerUnavailable(t *testing.T) {
	t.Parallel()

	store := newTestSwapStore(t)

	clientPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	refundScript, err := txscript.PayToTaprootScript(clientPriv.PubKey())
	require.NoError(t, err)

	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	serverPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	preimage, err := NewPreimage()
	require.NoError(t, err)
	invoice := testValidPayInvoice(t, preimage)

	serverConn := &testInSwapServerConn{
		cfg: &InSwapConfig{
			PaymentHash:  preimage.Hash(),
			AmountSat:    testInSwapAmountSat,
			FeeSat:       testInSwapFeeSat,
			ServerPubkey: serverPriv.PubKey(),
			VHTLCConfig: VHTLCConfig{
				RefundLocktime:                       100,
				UnilateralClaimDelay:                 12,
				UnilateralRefundDelay:                24,
				UnilateralRefundWithoutReceiverDelay: 36,
			},
			Expiry: time.Now().Add(time.Minute),
		},
	}

	daemonConn := &testDaemonConn{
		identityKey: clientPriv.PubKey(),
		operatorKey: operatorPriv.PubKey(),
		blockHeight: 50,
		vhtlc: &VTXOInfo{
			Outpoint:  "funding:0",
			AmountSat: testInSwapAmountSat,
		},
		receiveInfo: &ReceiveInfo{
			PubKeyXOnly: schnorr.SerializePubKey(
				clientPriv.PubKey(),
			),
			PkScript: refundScript,
		},
	}

	client := configureTestPayClient(
		NewSwapClientWithStore(
			serverConn, daemonConn, nil, nil, store,
		),
	)
	client.waitPollInterval = time.Millisecond
	client.refundLocktimeBuffer = 0

	session, err := client.StartPayViaLightning(
		t.Context(), invoice, testInSwapFeeSat,
	)
	require.NoError(t, err)

	err = session.runUntil(t.Context(), PayStateWaitingForClaim)
	require.NoError(t, err)

	for _, code := range []codes.Code{
		codes.Unavailable,
		codes.Unimplemented,
	} {
		serverConn.refundAuthorizeErr = status.Error(
			code, "refund authorization unavailable",
		)

		refunded, err := session.tryCooperativeRefund(t.Context())
		require.NoError(t, err)
		require.False(t, refunded)
		require.Equal(t, PayStateWaitingForClaim, session.State())
		require.Zero(t, daemonConn.sendCustomCalls)
	}
}

// TestPaySessionCooperativeRefundKeepsAcceptedSessionOnPersistFailure asserts
// the accepted daemon OOR session id stays in memory if the following swap DB
// write fails. The next tick must advance from the remembered accepted session
// instead of submitting a second custom-input refund spend.
func TestPaySessionCooperativeRefundKeepsAcceptedSessionOnPersistFailure(
	t *testing.T) {

	t.Parallel()

	store := newTestSwapStore(t)

	clientPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	refundScript, err := txscript.PayToTaprootScript(clientPriv.PubKey())
	require.NoError(t, err)

	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	serverPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	preimage, err := NewPreimage()
	require.NoError(t, err)
	invoice := testValidPayInvoice(t, preimage)

	serverConn := &testInSwapServerConn{
		cfg: &InSwapConfig{
			PaymentHash:  preimage.Hash(),
			AmountSat:    testInSwapAmountSat,
			FeeSat:       testInSwapFeeSat,
			ServerPubkey: serverPriv.PubKey(),
			VHTLCConfig: VHTLCConfig{
				RefundLocktime:                       100,
				UnilateralClaimDelay:                 12,
				UnilateralRefundDelay:                24,
				UnilateralRefundWithoutReceiverDelay: 36,
			},
			Expiry: time.Now().Add(time.Minute),
		},
		refundAuthorization: testRefundAuthorization(
			serverPriv.PubKey(),
		),
	}

	daemonConn := &testDaemonConn{
		identityKey:   clientPriv.PubKey(),
		operatorKey:   operatorPriv.PubKey(),
		blockHeight:   50,
		sendSessionID: "refund-session",
		vhtlc: &VTXOInfo{
			Outpoint:  "funding:0",
			AmountSat: testInSwapAmountSat,
		},
		receiveInfo: &ReceiveInfo{
			PubKeyXOnly: schnorr.SerializePubKey(
				clientPriv.PubKey(),
			),
			PkScript: refundScript,
		},
	}

	client := configureTestPayClient(
		NewSwapClientWithStore(
			serverConn, daemonConn, nil, nil, store,
		),
	)
	client.waitPollInterval = time.Millisecond
	client.refundLocktimeBuffer = 0

	session, err := client.StartPayViaLightning(
		t.Context(), invoice, testInSwapFeeSat,
	)
	require.NoError(t, err)

	err = session.runUntil(t.Context(), PayStateWaitingForClaim)
	require.NoError(t, err)

	_, err = session.refundPubKey(t.Context())
	require.NoError(t, err)
	funded, err := session.observeRefundableVHTLC(t.Context())
	require.NoError(t, err)
	require.True(t, funded)

	persistErr := errors.New("persist failed")
	failingDB := &failAtExecDBTX{
		db:     store.db,
		err:    persistErr,
		failAt: 2,
	}
	store.queries = swapsqlc.New(failingDB)

	refunded, err := session.tryCooperativeRefund(t.Context())
	require.ErrorContains(t, err, "persist failed")
	require.False(t, refunded)
	require.Equal(t, "refund-session", session.refundSessionID)
	require.Equal(t, "payment failed", session.interventionReason)
	require.Equal(t, PayStateWaitingForClaim, session.State())
	require.Equal(t, 1, daemonConn.sendCustomCalls)
	require.Equal(t, 2, failingDB.calls)

	refunded, err = session.tryCooperativeRefund(t.Context())
	require.NoError(t, err)
	require.True(t, refunded)
	require.Equal(t, "refund-session", session.refundSessionID)
	require.Equal(t, PayStateRefundInitiated, session.State())
	require.Equal(t, 1, daemonConn.sendCustomCalls)
}

// TestPaySessionResumeAfterAcceptedRefundFindsOutput exercises the crash window
// after the daemon has accepted a cooperative refund OOR but before the swap DB
// write records the refund session id. A restarted client in that window
// reloads the pay session with an empty refundSessionID, while the
// wallet/indexer may already report the vHTLC as spent by the accepted refund.
// The important invariant is that this spent-without-preimage observation must
// not force NeedsIntervention if the persisted refund destination output is
// live; instead the client should reconcile the refund as terminally recovered
// and avoid submitting a second custom-input spend.
func TestPaySessionResumeAfterAcceptedRefundFindsOutput(t *testing.T) {
	t.Parallel()

	store := newTestSwapStore(t)

	clientPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	refundScript, err := txscript.PayToTaprootScript(clientPriv.PubKey())
	require.NoError(t, err)

	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	serverPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	preimage, err := NewPreimage()
	require.NoError(t, err)
	invoice := testValidPayInvoice(t, preimage)

	serverConn := &testInSwapServerConn{
		cfg: &InSwapConfig{
			PaymentHash:  preimage.Hash(),
			AmountSat:    testInSwapAmountSat,
			FeeSat:       testInSwapFeeSat,
			ServerPubkey: serverPriv.PubKey(),
			VHTLCConfig: VHTLCConfig{
				RefundLocktime:                       100,
				UnilateralClaimDelay:                 12,
				UnilateralRefundDelay:                24,
				UnilateralRefundWithoutReceiverDelay: 36,
			},
			Expiry: time.Now().Add(time.Minute),
		},
		refundAuthorization: testRefundAuthorization(
			serverPriv.PubKey(),
		),
	}

	daemonConn := &testDaemonConn{
		identityKey:   clientPriv.PubKey(),
		operatorKey:   operatorPriv.PubKey(),
		blockHeight:   50,
		sendSessionID: "refund-session",
		vhtlc: &VTXOInfo{
			Outpoint:  "funding:0",
			AmountSat: testInSwapAmountSat,
		},
		receiveInfo: &ReceiveInfo{
			PubKeyXOnly: schnorr.SerializePubKey(
				clientPriv.PubKey(),
			),
			PkScript: refundScript,
		},
		spendOnCustom: true,
	}

	client := configureTestPayClient(
		NewSwapClientWithStore(
			serverConn, daemonConn, nil, nil, store,
		),
	)
	client.waitPollInterval = time.Millisecond
	client.refundLocktimeBuffer = 0

	session, err := client.StartPayViaLightning(
		t.Context(), invoice, testInSwapFeeSat,
	)
	require.NoError(t, err)

	err = session.runUntil(t.Context(), PayStateWaitingForClaim)
	require.NoError(t, err)

	_, err = session.refundPubKey(t.Context())
	require.NoError(t, err)
	funded, err := session.observeRefundableVHTLC(t.Context())
	require.NoError(t, err)
	require.True(t, funded)

	persistErr := errors.New("persist failed")
	failingDB := &failAtExecDBTX{
		db:     store.db,
		err:    persistErr,
		failAt: 2,
	}
	store.queries = swapsqlc.New(failingDB)

	refunded, err := session.tryCooperativeRefund(t.Context())
	require.ErrorContains(t, err, "persist failed")
	require.False(t, refunded)
	require.Equal(t, 1, daemonConn.sendCustomCalls)
	require.Equal(t, PayStateWaitingForClaim, session.State())

	daemonConn.liveByPkScript = map[string]*VTXOInfo{
		hex.EncodeToString(refundScript): {
			Outpoint:  daemonConn.sendSessionID + ":0",
			AmountSat: testInSwapAmountSat,
			PkScript:  refundScript,
		},
	}

	store.queries = swapsqlc.New(store.db)
	resumedClient := configureTestPayClient(
		NewSwapClientWithStore(
			serverConn, daemonConn, nil, nil, store,
		),
	)
	resumedClient.waitPollInterval = time.Millisecond
	resumedClient.refundLocktimeBuffer = 0

	resumed, err := resumedClient.ResumePayViaLightning(
		t.Context(), preimage.Hash(),
	)
	require.NoError(t, err)
	require.Equal(t, PayStateWaitingForClaim, resumed.State())
	require.Empty(t, resumed.refundSessionID)
	require.NotEmpty(t, resumed.refundReceiveScript)

	refundOutput, err := resumed.observeRefundOutput(t.Context())
	require.NoError(t, err)
	require.NotNil(t, refundOutput)

	_, err = resumed.Wait(t.Context())
	require.ErrorIs(t, err, ErrSwapRefunded)
	require.Equal(t, PayStateRefunded, resumed.State())
	require.Equal(t, 1, daemonConn.sendCustomCalls)

	reloaded, err := resumedClient.ResumePayViaLightning(
		t.Context(), preimage.Hash(),
	)
	require.NoError(t, err)
	require.Equal(t, PayStateRefunded, reloaded.State())
}

// TestPaySessionResumeAfterAcceptedRefundUsesSpentVHTLCFallback exercises the
// same accepted-refund restart window as
// TestPaySessionResumeAfterAcceptedRefundFindsOutput, but with the wallet
// indexer lagging on the newly-created refund output. In that case the funded
// vHTLC spend is already visible without a claim preimage, while the refund
// destination script returns no live output yet. The session must still treat
// the spend as a successful cooperative refund, because the pre-locktime refund
// path requires the client, operator, and server signatures. This pins the
// fallback that prevents a recovered refund from being misclassified as
// NeedsIntervention during restart reconciliation.
func TestPaySessionResumeAfterAcceptedRefundUsesSpentVHTLCFallback(
	t *testing.T) {

	t.Parallel()

	store := newTestSwapStore(t)

	clientPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	refundScript, err := txscript.PayToTaprootScript(clientPriv.PubKey())
	require.NoError(t, err)

	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	serverPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	preimage, err := NewPreimage()
	require.NoError(t, err)
	invoice := testValidPayInvoice(t, preimage)

	serverConn := &testInSwapServerConn{
		cfg: &InSwapConfig{
			PaymentHash:  preimage.Hash(),
			AmountSat:    testInSwapAmountSat,
			FeeSat:       testInSwapFeeSat,
			ServerPubkey: serverPriv.PubKey(),
			VHTLCConfig: VHTLCConfig{
				RefundLocktime:                       100,
				UnilateralClaimDelay:                 12,
				UnilateralRefundDelay:                24,
				UnilateralRefundWithoutReceiverDelay: 36,
			},
			Expiry: time.Now().Add(time.Minute),
		},
		refundAuthorization: testRefundAuthorization(
			serverPriv.PubKey(),
		),
	}

	daemonConn := &testDaemonConn{
		identityKey:   clientPriv.PubKey(),
		operatorKey:   operatorPriv.PubKey(),
		blockHeight:   50,
		sendSessionID: "refund-session",
		vhtlc: &VTXOInfo{
			Outpoint:  "funding:0",
			AmountSat: testInSwapAmountSat,
		},
		receiveInfo: &ReceiveInfo{
			PubKeyXOnly: schnorr.SerializePubKey(
				clientPriv.PubKey(),
			),
			PkScript: refundScript,
		},
		spendOnCustom: true,
	}

	client := configureTestPayClient(
		NewSwapClientWithStore(
			serverConn, daemonConn, nil, nil, store,
		),
	)
	client.waitPollInterval = time.Millisecond
	client.refundLocktimeBuffer = 0

	session, err := client.StartPayViaLightning(
		t.Context(), invoice, testInSwapFeeSat,
	)
	require.NoError(t, err)

	err = session.runUntil(t.Context(), PayStateWaitingForClaim)
	require.NoError(t, err)

	_, err = session.refundPubKey(t.Context())
	require.NoError(t, err)
	funded, err := session.observeRefundableVHTLC(t.Context())
	require.NoError(t, err)
	require.True(t, funded)

	persistErr := errors.New("persist failed")
	failingDB := &failAtExecDBTX{
		db:     store.db,
		err:    persistErr,
		failAt: 2,
	}
	store.queries = swapsqlc.New(failingDB)

	refunded, err := session.tryCooperativeRefund(t.Context())
	require.ErrorContains(t, err, "persist failed")
	require.False(t, refunded)
	require.Equal(t, 1, daemonConn.sendCustomCalls)
	require.Equal(t, PayStateWaitingForClaim, session.State())

	daemonConn.liveByPkScript = nil

	store.queries = swapsqlc.New(store.db)
	resumedClient := configureTestPayClient(
		NewSwapClientWithStore(
			serverConn, daemonConn, nil, nil, store,
		),
	)
	resumedClient.waitPollInterval = time.Millisecond
	resumedClient.refundLocktimeBuffer = 0

	resumed, err := resumedClient.ResumePayViaLightning(
		t.Context(), preimage.Hash(),
	)
	require.NoError(t, err)
	require.Equal(t, PayStateWaitingForClaim, resumed.State())
	require.Empty(t, resumed.refundSessionID)
	require.NotEmpty(t, resumed.refundReceiveScript)

	refundOutput, err := resumed.observeRefundOutput(t.Context())
	require.NoError(t, err)
	require.Nil(t, refundOutput)

	_, err = resumed.Wait(t.Context())
	require.ErrorIs(t, err, ErrSwapRefunded)
	require.Equal(t, PayStateRefunded, resumed.State())
	require.Equal(t, "refund-session", resumed.refundSessionID)
	require.Equal(t, 1, daemonConn.sendCustomCalls)

	reloaded, err := resumedClient.ResumePayViaLightning(
		t.Context(), preimage.Hash(),
	)
	require.NoError(t, err)
	require.Equal(t, PayStateRefunded, reloaded.State())
}

// TestPaySessionObserveRefundOutputIgnoresWrongAmount verifies that a live VTXO
// at the persisted refund destination script is treated as "not our refund
// output" when its amount does not match the funded vHTLC amount. The lookup
// can race unrelated wallet state or future same-script activity. Retrying a
// permanent amount-mismatch error would wedge the pay FSM forever, while
// returning nil lets the caller keep reconciling through the spent-vHTLC
// fallback or normal polling instead.
func TestPaySessionObserveRefundOutputIgnoresWrongAmount(t *testing.T) {
	t.Parallel()

	refundScript := []byte{0x51, 0x20, 0x99}
	daemonConn := &testDaemonConn{
		liveByPkScript: map[string]*VTXOInfo{
			hex.EncodeToString(refundScript): {
				Outpoint:  "refund:0",
				AmountSat: testInSwapAmountSat - 1,
				PkScript:  refundScript,
			},
		},
	}
	preimage, err := NewPreimage()
	require.NoError(t, err)

	session := &paySession{
		client: configureTestPayClient(
			NewSwapClient(nil, daemonConn, nil, nil),
		),
		cfg: &InSwapConfig{
			PaymentHash: preimage.Hash(),
		},
		refundReceiveScript: refundScript,
		vhtlcOutpoint:       "funding:0",
		vhtlcAmount:         testInSwapAmountSat,
	}

	refundOutput, err := session.observeRefundOutput(t.Context())
	require.NoError(t, err)
	require.Nil(t, refundOutput)
	require.Equal(t, 1, daemonConn.liveLookupCalls)
}

// TestPaySessionObservesRetiredRefundScript proves an already-spent local
// payout can reconcile the swap after indexer access is removed.
func TestPaySessionObservesRetiredRefundScript(t *testing.T) {
	t.Parallel()

	refundScript := []byte{0x51, 0x20, 0x99}
	payout := VTXOInfo{
		Outpoint: "refund:0", AmountSat: testInSwapAmountSat,
		PkScript: refundScript,
	}
	daemon := &testDaemonConn{
		spentVTXOs: []VTXOInfo{
			payout,
		},
		liveLookupErr: status.Error(
			codes.PermissionDenied, unregisteredScriptErrText,
		),
	}
	session := &paySession{
		client:              NewSwapClient(nil, daemon, nil, nil),
		refundReceiveScript: refundScript,
		vhtlcOutpoint:       "funding:0",
		vhtlcAmount:         testInSwapAmountSat,
	}

	got, err := session.observeRefundOutput(t.Context())
	require.NoError(t, err)
	require.Equal(t, &payout, got)
}

// TestPaySessionRefundLocktimePollInterval documents the timeout-refund polling
// schedule used while a vHTLC is known but the refund branch is not yet
// spendable. Far from the refund locktime, the client should reduce noisy
// wallet and indexer polling by backing off from the normal SDK interval. Near
// the locktime, and once the locktime is reached, the helper must return the
// normal poll interval so the client remains responsive around the first height
// where a timeout refund can be submitted.
func TestPaySessionRefundLocktimePollInterval(t *testing.T) {
	t.Parallel()

	session := &paySession{
		client: &SwapClient{
			waitPollInterval: 2 * time.Second,
		},
		cfg: &InSwapConfig{
			VHTLCConfig: VHTLCConfig{
				RefundLocktime: 200,
			},
		},
	}

	require.Equal(
		t, time.Minute, session.refundLocktimePollInterval(50),
	)
	require.Equal(
		t, 20*time.Second, session.refundLocktimePollInterval(180),
	)
	require.Equal(
		t, 2*time.Second, session.refundLocktimePollInterval(197),
	)
	require.Equal(
		t, 2*time.Second, session.refundLocktimePollInterval(200),
	)
}

// TestPaySessionRefundsWhenRefundLocktimePassesBeforeClaim asserts that a
// funded pay session does not wait for the wall-clock swap deadline after the
// Ark refund locktime matures. The client should durably enter the refund path
// and sweep the vHTLC back as soon as the timeout branch is spendable.
func TestPaySessionRefundsWhenRefundLocktimePassesBeforeClaim(t *testing.T) {
	t.Parallel()
	for _, settlement := range []SettlementType{
		SettlementTypeLightning, SettlementTypeInArk,
	} {
		t.Run(string(settlement), func(t *testing.T) {
			testPayRefundAfterLocktime(t, settlement)
		})
	}
}

// testPayRefundAfterLocktime checks the full timeout refund for one settlement
// path, including durable recovery and the submitted custom-input spend.
func testPayRefundAfterLocktime(t *testing.T, settlement SettlementType) {
	t.Helper()

	store := newTestSwapStore(t)

	clientPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	refundScript, err := txscript.PayToTaprootScript(clientPriv.PubKey())
	require.NoError(t, err)

	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	serverPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	preimage, err := NewPreimage()
	require.NoError(t, err)
	invoice := testValidPayInvoice(t, preimage)

	serverConn := &testInSwapServerConn{
		cfg: &InSwapConfig{
			SettlementType: settlement,
			PaymentHash:    preimage.Hash(),
			AmountSat:      testInSwapAmountSat,
			FeeSat:         testInSwapFeeSat,
			ServerPubkey:   serverPriv.PubKey(),
			VHTLCConfig: VHTLCConfig{
				RefundLocktime:                       100,
				UnilateralClaimDelay:                 12,
				UnilateralRefundDelay:                24,
				UnilateralRefundWithoutReceiverDelay: 36,
			},
			Expiry: time.Now().Add(time.Minute),
		},
	}

	daemonConn := &testDaemonConn{
		identityKey:   clientPriv.PubKey(),
		operatorKey:   operatorPriv.PubKey(),
		blockHeight:   99,
		sendSessionID: "refund-session",
		vhtlc: &VTXOInfo{
			Outpoint:  "funding:0",
			AmountSat: testInSwapAmountSat,
		},
		receiveInfo: &ReceiveInfo{
			PubKeyXOnly: schnorr.SerializePubKey(
				clientPriv.PubKey(),
			),
			PkScript: refundScript,
		},
		spendOnCustom: true,
	}

	client := configureTestPayClient(
		NewSwapClientWithStore(
			serverConn, daemonConn, nil, nil, store,
		),
	)
	client.waitPollInterval = time.Millisecond
	client.refundLocktimeBuffer = 0

	session, err := client.StartPayViaLightning(
		t.Context(), invoice, testInSwapFeeSat,
	)
	require.NoError(t, err)

	err = session.runUntil(t.Context(), PayStateWaitingForClaim)
	require.NoError(t, err)
	require.Equal(t, PayStateWaitingForClaim, session.State())

	daemonConn.blockHeight = 100

	_, err = session.Wait(t.Context())
	require.ErrorIs(t, err, ErrSwapRefunded)
	require.Equal(t, 1, daemonConn.sendCustomCalls)
	require.Equal(t, 1, daemonConn.armRecoveryCalls)
	require.Equal(
		t, recoveryDirectionPay, daemonConn.lastArmRecovery.
			GetDirection(),
	)
	require.Equal(
		t, recoveryActionRefundWithoutReceiver,
		daemonConn.lastArmRecovery.GetAction(),
	)
	require.Equal(
		t, "funding:0", daemonConn.lastArmRecovery.
			GetVtxoOutpoint(),
	)
	require.Equal(
		t, int32(100), daemonConn.lastArmRecovery.
			GetRefundLocktime(),
	)
	require.Equal(
		t, int32(36), daemonConn.lastArmRecovery.
			GetUnilateralRefundWithoutReceiverDelay(),
	)
	require.Equal(t, 1, daemonConn.cancelCalls)

	resumed, err := client.ResumePayViaLightning(
		t.Context(), preimage.Hash(),
	)
	require.NoError(t, err)
	require.Equal(t, PayStateRefunded, resumed.State())
	require.Equal(t, "refund-session", resumed.refundSessionID)
}

// TestPaySessionRefundCancelsRecoveryWhenSpendObservedBeforeIndex asserts that
// when a timeout refund completes via the spent vHTLC observation (the refund
// output has not yet been indexed as a live VTXO), the pay session still
// cancels the recovery that was armed at funding time. Otherwise the
// daemon-owned recovery row would be left dangling after the swap is refunded.
func TestPaySessionRefundCancelsRecoveryWhenSpendObservedBeforeIndex(
	t *testing.T) {

	t.Parallel()

	store := newTestSwapStore(t)

	clientPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	refundScript, err := txscript.PayToTaprootScript(clientPriv.PubKey())
	require.NoError(t, err)

	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	serverPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	preimage, err := NewPreimage()
	require.NoError(t, err)
	invoice := testValidPayInvoice(t, preimage)

	serverConn := &testInSwapServerConn{
		cfg: &InSwapConfig{
			PaymentHash:  preimage.Hash(),
			AmountSat:    testInSwapAmountSat,
			FeeSat:       testInSwapFeeSat,
			ServerPubkey: serverPriv.PubKey(),
			VHTLCConfig: VHTLCConfig{
				RefundLocktime:                       100,
				UnilateralClaimDelay:                 12,
				UnilateralRefundDelay:                24,
				UnilateralRefundWithoutReceiverDelay: 36,
			},
			Expiry: time.Now().Add(time.Minute),
		},
	}

	daemonConn := &testDaemonConn{
		identityKey:   clientPriv.PubKey(),
		operatorKey:   operatorPriv.PubKey(),
		blockHeight:   99,
		sendSessionID: "refund-session",
		vhtlc: &VTXOInfo{
			Outpoint:  "funding:0",
			AmountSat: testInSwapAmountSat,
		},
		receiveInfo: &ReceiveInfo{
			PubKeyXOnly: schnorr.SerializePubKey(
				clientPriv.PubKey(),
			),
			PkScript: refundScript,
		},
		spendOnCustom: true,

		// Observe the vHTLC spend but never index the refund output, so
		// the refund completes through markRefunded rather than
		// markRefundOutputIndexed.
		skipLiveOnCustom: true,
	}

	client := configureTestPayClient(
		NewSwapClientWithStore(
			serverConn, daemonConn, nil, nil, store,
		),
	)
	client.waitPollInterval = time.Millisecond
	client.refundLocktimeBuffer = 0

	session, err := client.StartPayViaLightning(
		t.Context(), invoice, testInSwapFeeSat,
	)
	require.NoError(t, err)

	err = session.runUntil(t.Context(), PayStateWaitingForClaim)
	require.NoError(t, err)
	require.Equal(t, PayStateWaitingForClaim, session.State())

	daemonConn.blockHeight = 100

	_, err = session.Wait(t.Context())
	require.ErrorIs(t, err, ErrSwapRefunded)
	require.Equal(t, 1, daemonConn.sendCustomCalls)
	require.Equal(t, 1, daemonConn.armRecoveryCalls)

	// The armed recovery must be cancelled even though the terminal state
	// was reached via the spent vHTLC observation.
	require.Equal(t, 1, daemonConn.cancelCalls)
	require.Equal(
		t, recoveryReasonRefundSpendObserved,
		daemonConn.lastCancel.GetReason(),
	)

	// The unilateral timeout refund is not a cooperative settlement, so no
	// cooperative txid is reported (a non-txid value would be rejected by
	// the daemon).
	require.Empty(t, daemonConn.lastCancel.GetCooperativeTxid())
}

// TestPaySessionResumeFromStore asserts the SDK can reload a persisted pay
// session from the isolated swap database and finish once the claim preimage is
// indexed.
func TestPaySessionResumeFromStore(t *testing.T) {
	t.Parallel()

	store := newTestSwapStore(t)

	clientPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	serverPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	preimage, err := NewPreimage()
	require.NoError(t, err)
	invoice := testValidPayInvoice(t, preimage)

	serverConn := &testInSwapServerConn{
		cfg: &InSwapConfig{
			PaymentHash:  preimage.Hash(),
			AmountSat:    testInSwapAmountSat,
			FeeSat:       testInSwapFeeSat,
			ServerPubkey: serverPriv.PubKey(),
			VHTLCConfig: VHTLCConfig{
				RefundLocktime:                       144,
				UnilateralClaimDelay:                 12,
				UnilateralRefundDelay:                24,
				UnilateralRefundWithoutReceiverDelay: 36,
			},
			Expiry: time.Now().Add(time.Minute),
		},
	}

	daemonConn := &testDaemonConn{
		identityKey:   clientPriv.PubKey(),
		operatorKey:   operatorPriv.PubKey(),
		sendSessionID: "funding-session",
		sendOutpoint:  "funding-session:0",
	}

	client := configureTestPayClient(
		NewSwapClientWithStore(
			serverConn, daemonConn, nil, nil, store,
		),
	)
	client.waitPollInterval = time.Millisecond

	session, err := client.StartPayViaLightning(
		t.Context(), invoice, testInSwapFeeSat,
	)
	require.NoError(t, err)
	require.Equal(t, PayStateSwapCreated, session.State())

	daemonConn.spentVTXO = &VTXOInfo{
		SpentByTxID: "0123456789abcdef0123456789abcdef" +
			"0123456789abcdef0123456789abcdef",
	}
	daemonConn.indexedPackage = &OORPackageInfo{
		CheckpointPSBTs: [][]byte{
			testCheckpointPSBTWithPreimage(t, preimage[:]),
		},
	}

	resumedClient := configureTestPayClient(
		NewSwapClientWithStore(
			serverConn, daemonConn, nil, nil, store,
		),
	)
	resumedClient.waitPollInterval = time.Millisecond

	resumed, err := resumedClient.ResumePayViaLightning(
		t.Context(), preimage.Hash(),
	)
	require.NoError(t, err)
	require.Equal(t, PayStateSwapCreated, resumed.State())

	result, err := resumed.Wait(t.Context())
	require.NoError(t, err)
	require.Equal(t, preimage.Hash(), result.PaymentHash)
	require.Equal(t, preimage, result.Preimage)
	require.Equal(t, "funding-session", result.FundingSessionID)
}

// TestPaySessionCancelDoesNotPersistFailed asserts caller cancellation does
// not durably mark a persisted pay session as Failed while it is waiting for
// funding or claim reconciliation.
func TestPaySessionCancelDoesNotPersistFailed(t *testing.T) {
	t.Parallel()

	store := newTestSwapStore(t)

	clientPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	serverPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	preimage, err := NewPreimage()
	require.NoError(t, err)
	invoice := testValidPayInvoice(t, preimage)

	serverConn := &testInSwapServerConn{
		cfg: &InSwapConfig{
			PaymentHash:  preimage.Hash(),
			AmountSat:    testInSwapAmountSat,
			FeeSat:       testInSwapFeeSat,
			ServerPubkey: serverPriv.PubKey(),
			VHTLCConfig: VHTLCConfig{
				RefundLocktime:                       144,
				UnilateralClaimDelay:                 12,
				UnilateralRefundDelay:                24,
				UnilateralRefundWithoutReceiverDelay: 36,
			},
			Expiry: time.Now().Add(time.Minute),
		},
	}

	daemonConn := &testDaemonConn{
		identityKey:   clientPriv.PubKey(),
		operatorKey:   operatorPriv.PubKey(),
		sendSessionID: "funding-session",
		sendOutpoint:  "funding-session:0",
	}

	client := configureTestPayClient(
		NewSwapClientWithStore(
			serverConn, daemonConn, nil, nil, store,
		),
	)
	client.waitPollInterval = time.Millisecond

	session, err := client.StartPayViaLightning(
		t.Context(), invoice, testInSwapFeeSat,
	)
	require.NoError(t, err)

	waitCtx, cancel := context.WithTimeout(
		t.Context(), 5*time.Millisecond,
	)
	defer cancel()

	_, err = session.Wait(waitCtx)
	require.ErrorIs(t, err, context.DeadlineExceeded)

	resumedClient := configureTestPayClient(
		NewSwapClientWithStore(
			serverConn, daemonConn, nil, nil, store,
		),
	)
	resumed, err := resumedClient.ResumePayViaLightning(
		t.Context(), preimage.Hash(),
	)
	require.NoError(t, err)
	require.NotEqual(t, PayStateFailed, resumed.State())
	require.NotEqual(t, PayStateNeedsIntervention, resumed.State())
}

// TestPaySessionUsesFundingResponseOutpointWhenIndexerRejectsLiveLookup
// asserts the pay FSM can adopt its funded vHTLC from local OOR metadata
// instead of depending on the remote pkScript indexer to reveal the outpoint.
func TestPaySessionUsesFundingResponseOutpointWhenIndexerRejectsLiveLookup(
	t *testing.T) {

	t.Parallel()

	store := newTestSwapStore(t)

	clientPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	serverPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	preimage, err := NewPreimage()
	require.NoError(t, err)
	invoice := testValidPayInvoice(t, preimage)

	serverConn := &testInSwapServerConn{
		cfg: &InSwapConfig{
			PaymentHash:  preimage.Hash(),
			AmountSat:    testInSwapAmountSat,
			FeeSat:       testInSwapFeeSat,
			ServerPubkey: serverPriv.PubKey(),
			VHTLCConfig: VHTLCConfig{
				RefundLocktime:                       144,
				UnilateralClaimDelay:                 12,
				UnilateralRefundDelay:                24,
				UnilateralRefundWithoutReceiverDelay: 36,
			},
			Expiry: time.Now().Add(time.Minute),
		},
	}

	daemonConn := &testDaemonConn{
		identityKey:   clientPriv.PubKey(),
		operatorKey:   operatorPriv.PubKey(),
		blockHeight:   100,
		sendSessionID: "funding-session",
		sendOutpoint:  "funding-session:0",
		liveLookupErr: status.Error(
			codes.Unauthenticated,
			"script not registered for principal",
		),
	}

	client := configureTestPayClient(
		NewSwapClientWithStore(
			serverConn, daemonConn, nil, nil, store,
		),
	)
	client.waitPollInterval = time.Millisecond

	session, err := client.StartPayViaLightning(
		t.Context(), invoice, testInSwapFeeSat,
	)
	require.NoError(t, err)

	err = session.runUntil(t.Context(), PayStateWaitingForClaim)
	require.NoError(t, err)
	require.Equal(t, PayStateWaitingForClaim, session.State())
	require.Equal(t, "funding-session", session.fundingSessionID)
	require.Equal(t, "funding-session:0", session.vhtlcOutpoint)
	require.EqualValues(t, testInSwapAmountSat, session.vhtlcAmount)
	require.Equal(t, 1, daemonConn.sendPolicyCalls)
	require.Equal(t, 1, daemonConn.liveLookupCalls)
	require.Equal(t, 1, daemonConn.armRecoveryCalls)
	require.Equal(
		t, "funding-session:0",
		daemonConn.lastArmRecovery.GetVtxoOutpoint(),
	)

	reloaded, err := client.ResumePayViaLightning(
		t.Context(), preimage.Hash(),
	)
	require.NoError(t, err)
	require.Equal(t, PayStateWaitingForClaim, reloaded.State())
	require.Equal(t, "funding-session:0", reloaded.vhtlcOutpoint)
}

// TestPaySessionResumeFundingGraceSkipsImmediateResend asserts a resumed pay
// session in the accepted-but-not-yet-persisted funding window does not
// immediately resend funding while the ambiguity grace period is still active.
func TestPaySessionResumeFundingGraceSkipsImmediateResend(t *testing.T) {
	t.Parallel()

	store := newTestSwapStore(t)

	clientPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	serverPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	preimage, err := NewPreimage()
	require.NoError(t, err)
	invoice := testValidPayInvoice(t, preimage)

	now := time.Unix(1_700_000_000, 0)
	grace := 50 * time.Millisecond

	serverConn := &testInSwapServerConn{
		cfg: &InSwapConfig{
			PaymentHash:  preimage.Hash(),
			AmountSat:    testInSwapAmountSat,
			FeeSat:       testInSwapFeeSat,
			ServerPubkey: serverPriv.PubKey(),
			VHTLCConfig: VHTLCConfig{
				RefundLocktime:                       144,
				UnilateralClaimDelay:                 12,
				UnilateralRefundDelay:                24,
				UnilateralRefundWithoutReceiverDelay: 36,
			},
			Expiry: now.Add(time.Minute),
		},
	}

	daemonConn := &testDaemonConn{
		identityKey:   clientPriv.PubKey(),
		operatorKey:   operatorPriv.PubKey(),
		sendSessionID: "funding-session",
		sendOutpoint:  "funding-session:0",
	}

	client := configureTestPayClient(
		NewSwapClientWithStore(
			serverConn, daemonConn, nil, nil, store,
		),
	)
	client.waitPollInterval = time.Millisecond
	client.fundingResumeGracePeriod = grace
	client.now = func() time.Time { return now }

	session, err := client.StartPayViaLightning(
		t.Context(), invoice, testInSwapFeeSat,
	)
	require.NoError(t, err)

	err = session.mutateAndPersist(t.Context(), func() error {
		return session.transition(payEventFundingInitiated)
	})
	require.NoError(t, err)

	resumedClient := configureTestPayClient(
		NewSwapClientWithStore(
			serverConn, daemonConn, nil, nil, store,
		),
	)
	resumedClient.waitPollInterval = time.Millisecond
	resumedClient.fundingResumeGracePeriod = grace
	resumedClient.now = func() time.Time { return now }

	resumed, err := resumedClient.ResumePayViaLightning(
		t.Context(), preimage.Hash(),
	)
	require.NoError(t, err)
	require.Equal(t, PayStateFundingInitiated, resumed.State())

	waitCtx, cancel := context.WithTimeout(
		t.Context(), 100*time.Millisecond,
	)
	defer cancel()

	_, err = resumed.Wait(waitCtx)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Equal(t, 0, daemonConn.sendPolicyCalls)
	require.Equal(t, PayStateFundingInitiated, resumed.State())
}

// TestPaySessionResumeFundingGraceEventuallyRetries asserts a resumed pay
// session retries funding after the ambiguity grace period elapses without the
// vHTLC appearing.
func TestPaySessionResumeFundingGraceEventuallyRetries(t *testing.T) {
	t.Parallel()

	store := newTestSwapStore(t)

	clientPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	serverPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	preimage, err := NewPreimage()
	require.NoError(t, err)
	invoice := testValidPayInvoice(t, preimage)

	start := time.Unix(1_700_000_000, 0)
	grace := 10 * time.Millisecond

	serverConn := &testInSwapServerConn{
		cfg: &InSwapConfig{
			PaymentHash:  preimage.Hash(),
			AmountSat:    testInSwapAmountSat,
			FeeSat:       testInSwapFeeSat,
			ServerPubkey: serverPriv.PubKey(),
			VHTLCConfig: VHTLCConfig{
				RefundLocktime:                       144,
				UnilateralClaimDelay:                 12,
				UnilateralRefundDelay:                24,
				UnilateralRefundWithoutReceiverDelay: 36,
			},
			Expiry: start.Add(time.Minute),
		},
	}

	daemonConn := &testDaemonConn{
		identityKey:   clientPriv.PubKey(),
		operatorKey:   operatorPriv.PubKey(),
		sendSessionID: "funding-session",
		sendOutpoint:  "funding-session:0",
	}

	client := configureTestPayClient(
		NewSwapClientWithStore(
			serverConn, daemonConn, nil, nil, store,
		),
	)
	client.waitPollInterval = time.Millisecond
	client.fundingResumeGracePeriod = grace
	client.now = func() time.Time { return start }

	session, err := client.StartPayViaLightning(
		t.Context(), invoice, testInSwapFeeSat,
	)
	require.NoError(t, err)

	err = session.mutateAndPersist(t.Context(), func() error {
		return session.transition(payEventFundingInitiated)
	})
	require.NoError(t, err)

	resumedClient := configureTestPayClient(
		NewSwapClientWithStore(
			serverConn, daemonConn, nil, nil, store,
		),
	)
	resumedClient.waitPollInterval = time.Millisecond
	resumedClient.fundingResumeGracePeriod = grace
	resumedClient.now = func() time.Time {
		return start.Add(2 * grace)
	}

	resumed, err := resumedClient.ResumePayViaLightning(
		t.Context(), preimage.Hash(),
	)
	require.NoError(t, err)

	err = resumed.runUntil(t.Context(), PayStateWaitingForClaim)
	require.NoError(t, err)
	require.Equal(t, 1, daemonConn.sendPolicyCalls)
	require.Equal(t, PayStateWaitingForClaim, resumed.State())
	require.Equal(
		t, []string{inSwapFundingIdempotencyKey(preimage.Hash())},
		daemonConn.sendPolicyKeys,
	)

	reloaded, err := resumedClient.ResumePayViaLightning(
		t.Context(), preimage.Hash(),
	)
	require.NoError(t, err)
	require.Equal(t, "funding-session", reloaded.fundingSessionID)
	require.Equal(t, "funding-session:0", reloaded.vhtlcOutpoint)
	require.Equal(t, PayStateWaitingForClaim, reloaded.State())
}

// TestPaySessionFundingReplayAfterLostResponse verifies an accepted funding
// OOR whose RPC response is lost is recovered under the same payment-scoped
// idempotency key. After restart, the SDK must obtain the original
// session/outpoint, observe the authoritative Lightning preimage, and persist
// completion. A second restart must return that result without repeating any
// funding or recovery side effect.
func TestPaySessionFundingReplayAfterLostResponse(t *testing.T) {
	t.Parallel()

	store := newTestSwapStore(t)

	clientPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	serverPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	preimage, err := NewPreimage()
	require.NoError(t, err)
	invoice := testValidPayInvoice(t, preimage)

	start := time.Unix(1_700_000_000, 0)
	grace := 10 * time.Millisecond
	serverConn := &testInSwapServerConn{
		cfg: &InSwapConfig{
			PaymentHash:  preimage.Hash(),
			AmountSat:    testInSwapAmountSat,
			FeeSat:       testInSwapFeeSat,
			ServerPubkey: serverPriv.PubKey(),
			VHTLCConfig: VHTLCConfig{
				RefundLocktime:                       200,
				UnilateralClaimDelay:                 12,
				UnilateralRefundDelay:                24,
				UnilateralRefundWithoutReceiverDelay: 36,
			},
			Expiry: start.Add(time.Minute),
		},
	}

	accepted := make(map[string]*OORSendResult)
	daemonConn := &testDaemonConn{
		identityKey: clientPriv.PubKey(),
		operatorKey: operatorPriv.PubKey(),
		blockHeight: 100,
	}
	daemonConn.sendPolicyHook = func(call int, idempotencyKey string) (
		*OORSendResult, error) {

		if result, ok := accepted[idempotencyKey]; ok {
			resultCopy := *result
			if call == 2 {
				// Model the daemon finding the keyed winner
				// before its snapshot metadata can be returned.
				// The SDK must retain FundingInitiated and
				// replay, not persist a session that it cannot
				// safely refund.
				resultCopy.RecipientOutpoint = ""
			}

			return &resultCopy, nil
		}

		accepted[idempotencyKey] = &OORSendResult{
			SessionID:         "funding-session",
			RecipientOutpoint: "funding-session:0",
		}

		// Model Waved durably accepting the OOR before the caller's
		// deadline wins the response race.
		return nil, status.Error(
			codes.DeadlineExceeded,
			"funding accepted but response lost",
		)
	}

	client := configureTestPayClient(
		NewSwapClientWithStore(
			serverConn, daemonConn, nil, nil, store,
		),
	)
	client.waitPollInterval = time.Millisecond
	client.fundingResumeGracePeriod = grace
	client.now = func() time.Time { return start }

	session, err := client.StartPayViaLightning(
		t.Context(), invoice, testInSwapFeeSat,
	)
	require.NoError(t, err)

	_, err = session.Wait(t.Context())
	require.ErrorContains(t, err, "funding accepted but response lost")
	require.Equal(t, PayStateFundingInitiated, session.State())
	require.Empty(t, session.fundingSessionID)
	require.Empty(t, session.vhtlcOutpoint)
	require.Len(t, accepted, 1)
	require.Equal(t, 1, daemonConn.sendPolicyCalls)

	resumedClient := configureTestPayClient(
		NewSwapClientWithStore(
			serverConn, daemonConn, nil, nil, store,
		),
	)
	resumedClient.waitPollInterval = time.Millisecond
	resumedClient.fundingResumeGracePeriod = grace
	resumedClient.now = func() time.Time {
		return start.Add(time.Minute)
	}
	resumedClient.fundingResumeGracePeriod = 2 * time.Minute

	resumed, err := resumedClient.ResumePayViaLightning(
		t.Context(), preimage.Hash(),
	)
	require.NoError(t, err)
	require.Equal(t, PayStateFundingInitiated, resumed.State())

	err = resumed.runUntil(t.Context(), PayStateWaitingForClaim)
	require.ErrorContains(t, err, "empty recipient outpoint")
	require.Equal(t, PayStateFundingInitiated, resumed.State())
	require.Empty(t, resumed.fundingSessionID)
	require.Empty(t, resumed.vhtlcOutpoint)
	require.Len(t, accepted, 1)
	require.Equal(t, 2, daemonConn.sendPolicyCalls)

	err = resumed.runUntil(t.Context(), PayStateWaitingForClaim)
	require.NoError(t, err)
	require.Equal(t, "funding-session", resumed.fundingSessionID)
	require.Equal(t, "funding-session:0", resumed.vhtlcOutpoint)
	require.EqualValues(t, testInSwapAmountSat, resumed.vhtlcAmount)
	require.Len(t, accepted, 1)
	require.Equal(t, 3, daemonConn.sendPolicyCalls)
	require.Equal(t, 1, daemonConn.armRecoveryCalls)

	wantKey := inSwapFundingIdempotencyKey(preimage.Hash())
	require.Equal(
		t, []string{wantKey, wantKey, wantKey},
		daemonConn.sendPolicyKeys,
	)
	require.Len(t, daemonConn.sendPolicyOpts, 3)
	require.False(t, daemonConn.sendPolicyOpts[0].ExistingOnly)
	require.True(t, daemonConn.sendPolicyOpts[1].ExistingOnly)
	require.True(t, daemonConn.sendPolicyOpts[2].ExistingOnly)
	for _, opts := range daemonConn.sendPolicyOpts {
		require.Equal(
			t, start.Add(55*time.Second), opts.AdmissionDeadline,
		)
	}

	// The server settles the Lightning invoice and claims the funded vHTLC.
	// Model the authoritative indexer exposing both the spend and its
	// checkpoint preimage after the SDK has recovered from the lost
	// response.
	daemonConn.spentVTXO = &VTXOInfo{
		Outpoint:  "funding-session:0",
		AmountSat: testInSwapAmountSat,
		SpentByTxID: "0123456789abcdef0123456789abcdef" +
			"0123456789abcdef0123456789abcdef",
	}
	daemonConn.indexedPackage = &OORPackageInfo{
		CheckpointPSBTs: [][]byte{
			testCheckpointPSBTWithPreimage(t, preimage[:]),
		},
	}

	result, err := resumed.Wait(t.Context())
	require.NoError(t, err)
	require.Equal(t, preimage.Hash(), result.PaymentHash)
	require.Equal(t, preimage, result.Preimage)
	require.Equal(t, "funding-session", result.FundingSessionID)
	require.Equal(t, PayStateCompleted, resumed.State())
	require.Len(t, accepted, 1)
	require.Equal(t, 3, daemonConn.sendPolicyCalls)
	require.Equal(t, 1, daemonConn.armRecoveryCalls)
	require.Equal(t, 1, daemonConn.cancelCalls)

	summary, err := resumedClient.GetSwapSummary(
		t.Context(), preimage.Hash(),
	)
	require.NoError(t, err)
	require.Equal(t, PayStateCompleted.String(), summary.State)
	require.False(t, summary.Pending)
	require.NotNil(t, summary.Preimage)
	require.Equal(t, preimage, *summary.Preimage)
	require.Equal(t, "funding-session", summary.FundingSessionID)
	require.Equal(t, "funding-session:0", summary.VHTLCOutpoint)

	// A daemon restart after terminal persistence must only reload the
	// completed result. It must not re-submit funding or re-arm/cancel the
	// recovery actor.
	terminalClient := configureTestPayClient(
		NewSwapClientWithStore(
			serverConn, daemonConn, nil, nil, store,
		),
	)
	terminal, err := terminalClient.ResumePayViaLightning(
		t.Context(), preimage.Hash(),
	)
	require.NoError(t, err)

	terminalCtx, cancelTerminal := context.WithTimeout(
		t.Context(), time.Second,
	)
	defer cancelTerminal()

	terminalResult, err := terminal.Wait(terminalCtx)
	require.NoError(t, err)
	require.Equal(t, result, terminalResult)
	require.Equal(t, PayStateCompleted, terminal.State())
	require.Len(t, accepted, 1)
	require.Equal(t, 3, daemonConn.sendPolicyCalls)
	require.Equal(t, 1, daemonConn.armRecoveryCalls)
	require.Equal(t, 1, daemonConn.cancelCalls)
}

// TestPaySessionFailedFundingReplay verifies how a keyed funding replay that
// reports a durably failed OOR resolves a swap whose first attempt's response
// was lost. Only a failure proven to be before the point of no return may fail
// the swap. A post-PONR failure, or one from a daemon that does not report the
// distinction, may have created the vHTLC, so it must not reach Failed and
// instead needs intervention.
func TestPaySessionFailedFundingReplay(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		replay    *OORSendResult
		wantState PayState
	}{
		{
			name: "failed before ponr fails the swap",
			replay: &OORSendResult{
				SessionID:        "funding-session",
				Failed:           true,
				FailedBeforePONR: true,
			},
			wantState: PayStateFailed,
		},
		{
			name: "failed after ponr needs intervention",
			replay: &OORSendResult{
				SessionID: "funding-session",
				Failed:    true,
			},
			wantState: PayStateNeedsIntervention,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			store := newTestSwapStore(t)

			clientPriv, err := btcec.NewPrivateKey()
			require.NoError(t, err)

			operatorPriv, err := btcec.NewPrivateKey()
			require.NoError(t, err)

			serverPriv, err := btcec.NewPrivateKey()
			require.NoError(t, err)

			preimage, err := NewPreimage()
			require.NoError(t, err)
			invoice := testValidPayInvoice(t, preimage)

			start := time.Unix(1_700_000_000, 0)
			serverConn := &testInSwapServerConn{
				cfg: testInSwapConfig(
					serverPriv.PubKey(), preimage,
					start.Add(time.Minute),
				),
			}
			daemonConn := &testDaemonConn{
				identityKey: clientPriv.PubKey(),
				operatorKey: operatorPriv.PubKey(),
				blockHeight: 100,
			}
			daemonConn.sendPolicyHook = func(call int, _ string) (
				*OORSendResult, error) {

				// The first attempt is accepted by the daemon
				// but its response is lost, so no session id
				// is ever persisted. Every later attempt
				// replays the durably failed OOR.
				if call == 1 {
					return nil, status.Error(
						codes.DeadlineExceeded,
						"response lost",
					)
				}

				replay := *test.replay

				return &replay, nil
			}

			client := configureTestPayClient(
				NewSwapClientWithStore(
					serverConn, daemonConn, nil, nil, store,
				),
			)
			client.fundingResumeGracePeriod = time.Millisecond
			client.now = func() time.Time { return start }

			session, err := client.StartPayViaLightning(
				t.Context(), invoice, testInSwapFeeSat,
			)
			require.NoError(t, err)

			_, err = session.Wait(t.Context())
			require.ErrorContains(t, err, "response lost")
			require.Equal(
				t, PayStateFundingInitiated, session.State(),
			)
			require.Empty(t, session.fundingSessionID)

			resumedClient := configureTestPayClient(
				NewSwapClientWithStore(
					serverConn, daemonConn, nil, nil, store,
				),
			)
			resumedClient.now = func() time.Time {
				return start.Add(30 * time.Second)
			}
			resumedClient.fundingResumeGracePeriod = 1

			resumed, err := resumedClient.ResumePayViaLightning(
				t.Context(), preimage.Hash(),
			)
			require.NoError(t, err)

			_, err = resumed.Wait(t.Context())
			require.ErrorContains(t, err, "point of no return")
			require.Equal(t, test.wantState, resumed.State())
			require.Equal(t, 2, daemonConn.sendPolicyCalls)

			// Neither outcome persists funding metadata or arms
			// refund recovery for an outpoint that was never
			// learned.
			require.Empty(t, resumed.fundingSessionID)
			require.Empty(t, resumed.vhtlcOutpoint)
			require.Equal(t, 0, daemonConn.armRecoveryCalls)

			summary, err := resumedClient.GetSwapSummary(
				t.Context(), preimage.Hash(),
			)
			require.NoError(t, err)
			require.Equal(
				t, test.wantState.String(), summary.State,
			)
			require.False(t, summary.Pending)

			// A restart reloads the terminal row and must not send
			// again.
			terminalClient := configureTestPayClient(
				NewSwapClientWithStore(
					serverConn, daemonConn, nil, nil, store,
				),
			)
			terminal, err := terminalClient.ResumePayViaLightning(
				t.Context(), preimage.Hash(),
			)
			require.NoError(t, err)
			require.Equal(t, test.wantState, terminal.State())
			require.Equal(t, 2, daemonConn.sendPolicyCalls)
		})
	}
}

// TestPaySessionExpiresAfterAuthoritativeFundingMiss verifies an ambiguous
// FundingInitiated session only expires after Waved authoritatively reports
// that no transfer won the key. The post-deadline call must be read-only so
// recovering a stale session can never create an already-expired vHTLC.
func TestPaySessionExpiresAfterAuthoritativeFundingMiss(t *testing.T) {
	t.Parallel()

	store := newTestSwapStore(t)

	clientPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	serverPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	preimage, err := NewPreimage()
	require.NoError(t, err)
	invoice := testValidPayInvoice(t, preimage)

	start := time.Unix(1_700_000_000, 0)
	serverConn := &testInSwapServerConn{
		cfg: testInSwapConfig(
			serverPriv.PubKey(), preimage, start.Add(time.Minute),
		),
	}
	daemonConn := &testDaemonConn{
		identityKey: clientPriv.PubKey(),
		operatorKey: operatorPriv.PubKey(),
		blockHeight: 100,
		sendPolicyHook: func(int, string) (*OORSendResult, error) {
			return nil, status.Error(
				codes.NotFound, "no accepted funding transfer",
			)
		},
	}

	client := configureTestPayClient(
		NewSwapClientWithStore(
			serverConn, daemonConn, nil, nil, store,
		),
	)
	client.now = func() time.Time { return start }

	session, err := client.StartPayViaLightning(
		t.Context(), invoice, testInSwapFeeSat,
	)
	require.NoError(t, err)

	err = session.mutateAndPersist(t.Context(), func() error {
		return session.transition(payEventFundingInitiated)
	})
	require.NoError(t, err)

	resumedClient := configureTestPayClient(
		NewSwapClientWithStore(
			serverConn, daemonConn, nil, nil, store,
		),
	)
	resumedClient.now = func() time.Time {
		return start.Add(time.Minute)
	}
	resumedClient.fundingResumeGracePeriod = 2 * time.Minute

	resumed, err := resumedClient.ResumePayViaLightning(
		t.Context(), preimage.Hash(),
	)
	require.NoError(t, err)

	_, err = resumed.Wait(t.Context())
	require.ErrorIs(t, err, errSwapExpired)
	require.Equal(t, PayStateExpired, resumed.State())
	require.Empty(t, resumed.fundingSessionID)
	require.Empty(t, resumed.vhtlcOutpoint)
	require.Equal(t, 0, daemonConn.armRecoveryCalls)
	require.Equal(t, 1, daemonConn.sendPolicyCalls)
	require.Equal(
		t,
		inSwapFundingIdempotencyKey(
			preimage.Hash(),
		),
		daemonConn.sendPolicyOpts[0].IdempotencyKey,
	)
	require.Equal(
		t, start.Add(55*time.Second),
		daemonConn.sendPolicyOpts[0].AdmissionDeadline,
	)
	require.True(t, daemonConn.sendPolicyOpts[0].ExistingOnly)

	// A later restart must preserve the authoritative failure and must not
	// create a funding intent while reloading the terminal row.
	terminalClient := configureTestPayClient(
		NewSwapClientWithStore(
			serverConn, daemonConn, nil, nil, store,
		),
	)
	terminal, err := terminalClient.ResumePayViaLightning(
		t.Context(), preimage.Hash(),
	)
	require.NoError(t, err)

	terminalCtx, cancelTerminal := context.WithTimeout(
		t.Context(), time.Second,
	)
	defer cancelTerminal()

	_, err = terminal.Wait(terminalCtx)
	require.ErrorIs(t, err, errSwapExpired)
	require.Equal(t, PayStateExpired, terminal.State())
	require.Equal(t, 0, daemonConn.armRecoveryCalls)
	require.Equal(t, 1, daemonConn.sendPolicyCalls)

	summary, err := terminalClient.GetSwapSummary(
		t.Context(), preimage.Hash(),
	)
	require.NoError(t, err)
	require.Equal(t, PayStateExpired.String(), summary.State)
	require.False(t, summary.Pending)
	require.Nil(t, summary.Preimage)
}

// TestPaySessionRefundsAmountMismatch asserts the client preserves mismatch
// context while still sweeping the funded vHTLC back once refund matures.
func TestPaySessionRefundsAmountMismatch(t *testing.T) {
	t.Parallel()

	store := newTestSwapStore(t)

	clientPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	refundScript, err := txscript.PayToTaprootScript(clientPriv.PubKey())
	require.NoError(t, err)

	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	serverPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	preimage, err := NewPreimage()
	require.NoError(t, err)
	invoice := testValidPayInvoice(t, preimage)

	serverConn := &testInSwapServerConn{
		cfg: &InSwapConfig{
			PaymentHash:  preimage.Hash(),
			AmountSat:    testInSwapAmountSat,
			FeeSat:       testInSwapFeeSat,
			ServerPubkey: serverPriv.PubKey(),
			VHTLCConfig: VHTLCConfig{
				RefundLocktime:                       144,
				UnilateralClaimDelay:                 12,
				UnilateralRefundDelay:                24,
				UnilateralRefundWithoutReceiverDelay: 36,
			},
			Expiry: time.Now().Add(time.Minute),
		},
	}

	daemonConn := &testDaemonConn{
		identityKey: clientPriv.PubKey(),
		operatorKey: operatorPriv.PubKey(),
		blockHeight: 144,
		vhtlc: &VTXOInfo{
			Outpoint:  "funding:0",
			AmountSat: 41_999,
		},
		receiveInfo: &ReceiveInfo{
			PubKeyXOnly: schnorr.SerializePubKey(
				clientPriv.PubKey(),
			),
			PkScript: refundScript,
		},
		sendSessionID: "refund-session",
		spendOnCustom: true,
	}

	client := configureTestPayClient(
		NewSwapClientWithStore(
			serverConn, daemonConn, nil, nil, store,
		),
	)
	client.waitPollInterval = time.Millisecond

	session, err := client.StartPayViaLightning(
		t.Context(), invoice, testInSwapFeeSat,
	)
	require.NoError(t, err)

	_, err = session.Wait(t.Context())
	require.ErrorIs(t, err, ErrSwapRefunded)

	resumed, err := client.ResumePayViaLightning(
		t.Context(), preimage.Hash(),
	)
	require.NoError(t, err)
	require.Equal(t, PayStateRefunded, resumed.State())
	require.Contains(t, resumed.TerminalReason(), "does not match quote")
	require.Empty(t, resumed.InterventionReason())
	require.Equal(t, "funding:0", resumed.vhtlcOutpoint)
	require.EqualValues(t, 41_999, resumed.vhtlcAmount)
	require.Equal(t, "refund-session", resumed.refundSessionID)
}

// TestPaySessionFailsNearRefundLocktime asserts the client refuses to submit
// pay-side funding when the refund locktime is already imminent.
func TestPaySessionFailsNearRefundLocktime(t *testing.T) {
	t.Parallel()

	store := newTestSwapStore(t)

	clientPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	serverPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	preimage, err := NewPreimage()
	require.NoError(t, err)
	invoice := testValidPayInvoice(t, preimage)

	serverConn := &testInSwapServerConn{
		cfg: &InSwapConfig{
			PaymentHash:  preimage.Hash(),
			AmountSat:    testInSwapAmountSat,
			FeeSat:       testInSwapFeeSat,
			ServerPubkey: serverPriv.PubKey(),
			VHTLCConfig: VHTLCConfig{
				RefundLocktime:                       100,
				UnilateralClaimDelay:                 12,
				UnilateralRefundDelay:                24,
				UnilateralRefundWithoutReceiverDelay: 36,
			},
			Expiry: time.Now().Add(time.Minute),
		},
	}

	daemonConn := &testDaemonConn{
		identityKey: clientPriv.PubKey(),
		operatorKey: operatorPriv.PubKey(),
		blockHeight: 99,
	}

	client := configureTestPayClient(
		NewSwapClientWithStore(
			serverConn, daemonConn, nil, nil, store,
		),
	)
	client.waitPollInterval = time.Millisecond

	session, err := client.StartPayViaLightning(
		t.Context(), invoice, testInSwapFeeSat,
	)
	require.NoError(t, err)

	_, err = session.Wait(t.Context())
	require.ErrorContains(t, err, "refund locktime")
	require.Equal(t, 0, daemonConn.sendPolicyCalls)

	resumed, err := client.ResumePayViaLightning(
		t.Context(), preimage.Hash(),
	)
	require.NoError(t, err)
	require.Equal(t, PayStateFailed, resumed.State())
	require.Contains(t, resumed.TerminalReason(), "refund locktime")
	require.Empty(t, resumed.InterventionReason())
}

// TestPaySessionBoundsNewRefundWindow verifies that a fresh pay session never
// funds a vHTLC whose sender-only refund is too far away, while an accepted
// window still submits funding.
func TestPaySessionBoundsNewRefundWindow(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		locktime  uint32
		senderCSV uint32
		wantErr   bool
	}{
		{
			name:     "normal quote",
			locktime: 612,
		},
		{
			name:     "exact ceiling",
			locktime: 1108,
		},
		{
			name:      "sender CSV at ceiling",
			locktime:  612,
			senderCSV: 1008,
		},
		{
			name:      "sender CSV past ceiling",
			locktime:  612,
			senderCSV: 1009,
			wantErr:   true,
		},
		{
			name:      "sender CSV maximum",
			locktime:  612,
			senderCSV: 65_535,
			wantErr:   true,
		},
		{
			name:     "one block past ceiling",
			locktime: 1109,
			wantErr:  true,
		},
		{
			name:     "far future",
			locktime: 1_500_100,
			wantErr:  true,
		},
		{
			name:     "timestamp",
			locktime: 500_000_000,
			wantErr:  true,
		},
	}

	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			clientPriv, err := btcec.NewPrivateKey()
			require.NoError(t, err)
			operatorPriv, err := btcec.NewPrivateKey()
			require.NoError(t, err)
			serverPriv, err := btcec.NewPrivateKey()
			require.NoError(t, err)
			preimage, err := NewPreimage()
			require.NoError(t, err)
			invoice := testValidPayInvoice(t, preimage)

			serverConn := &testInSwapServerConn{
				cfg: testInSwapConfig(
					serverPriv.PubKey(), preimage,
					time.Now().Add(time.Minute),
				),
			}
			serverConn.cfg.VHTLCConfig.RefundLocktime =
				test.locktime
			if test.senderCSV != 0 {
				serverConn.cfg.VHTLCConfig.
					UnilateralRefundWithoutReceiverDelay =
					test.senderCSV
			}
			daemonConn := &testDaemonConn{
				identityKey:   clientPriv.PubKey(),
				operatorKey:   operatorPriv.PubKey(),
				blockHeight:   100,
				sendSessionID: "funding-session",
				sendOutpoint:  "funding-session:0",
			}
			store := newTestSwapStore(t)
			client := configureTestPayClient(
				NewSwapClientWithStore(
					serverConn, daemonConn, nil, nil, store,
				),
			)

			session, err := client.StartPayViaLightning(
				t.Context(), invoice, testInSwapFeeSat,
			)
			require.NoError(t, err)
			err = session.fundOrAdoptVHTLC(t.Context())
			if !test.wantErr {
				require.NoError(t, err)
				require.Equal(t, 1, daemonConn.sendPolicyCalls)
				sendOpts := daemonConn.sendPolicyOpts[0]
				require.False(t, sendOpts.ExistingOnly)

				return
			}

			require.ErrorContains(t, err, "unsafe refund window")
			require.Zero(t, daemonConn.sendPolicyCalls)
			require.Equal(t, PayStateFailed, session.State())
			resumed, err := client.ResumePayViaLightning(
				t.Context(), preimage.Hash(),
			)
			require.NoError(t, err)
			require.Equal(t, PayStateFailed, resumed.State())
		})
	}
}

// TestPaySessionReconcilesLegacyUnsafeRefundFunding covers a pre-upgrade
// funding intent that may or may not have reached the daemon before exit.
func TestPaySessionReconcilesLegacyUnsafeRefundFunding(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name      string
		locktime  uint32
		senderCSV uint32
		accepted  bool
	}{
		{
			name:     "far locktime with no prior send",
			locktime: 1_500_100,
		},
		{
			name:     "far locktime accepted after first probe",
			locktime: 1_500_100,
			accepted: true,
		},
		{
			name:      "long sender CSV with no prior send",
			locktime:  612,
			senderCSV: 65_535,
		},
	} {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			clientPriv, err := btcec.NewPrivateKey()
			require.NoError(t, err)
			operatorPriv, err := btcec.NewPrivateKey()
			require.NoError(t, err)
			serverPriv, err := btcec.NewPrivateKey()
			require.NoError(t, err)
			preimage, err := NewPreimage()
			require.NoError(t, err)
			invoice := testValidPayInvoice(t, preimage)
			fundingResult := &OORSendResult{
				SessionID:         "funding-session",
				RecipientOutpoint: "funding-session:0",
			}
			now := time.Now()
			serverConn := &testInSwapServerConn{
				cfg: testInSwapConfig(
					serverPriv.PubKey(), preimage,
					now.Add(time.Minute),
				),
			}
			serverConn.cfg.VHTLCConfig.RefundLocktime =
				test.locktime
			if test.senderCSV != 0 {
				serverConn.cfg.VHTLCConfig.
					UnilateralRefundWithoutReceiverDelay =
					test.senderCSV
			}
			daemonConn := &testDaemonConn{
				identityKey: clientPriv.PubKey(),
				operatorKey: operatorPriv.PubKey(),
				blockHeight: 100,
				sendPolicyHook: func(call int, _ string) (
					*OORSendResult, error) {

					if call == 1 || !test.accepted {
						return nil, status.Error(
							codes.NotFound,
							"no accepted funding",
						)
					}

					return fundingResult, nil
				},
			}
			store := newTestSwapStore(t)
			client := configureTestPayClient(
				NewSwapClientWithStore(
					serverConn, daemonConn, nil, nil, store,
				),
			)
			client.now = func() time.Time { return now }
			session, err := client.StartPayViaLightning(
				t.Context(), invoice, testInSwapFeeSat,
			)
			require.NoError(t, err)
			transitionToFunding := func() error {
				return session.transition(
					payEventFundingInitiated,
				)
			}
			err = session.mutateAndPersist(
				t.Context(), transitionToFunding,
			)
			require.NoError(t, err)

			resumedClient := configureTestPayClient(
				NewSwapClientWithStore(
					serverConn, daemonConn, nil, nil, store,
				),
			)
			resumedClient.now = func() time.Time { return now }
			resumed, err := resumedClient.ResumePayViaLightning(
				t.Context(), preimage.Hash(),
			)
			require.NoError(t, err)
			require.NoError(
				t,
				resumed.ensureFundingStillSafe(
					t.Context(),
				),
			)
			require.NoError(
				t,
				resumed.ensureFundingSubmitted(
					t.Context(), true,
				),
			)
			require.Equal(
				t, PayStateFundingInitiated, resumed.State(),
			)
			require.True(
				t, daemonConn.sendPolicyOpts[0].ExistingOnly,
			)

			if test.accepted {
				require.NoError(
					t,
					resumed.ensureFundingSubmitted(
						t.Context(), true,
					),
				)
				require.Equal(
					t, PayStateVHTLCFunded, resumed.State(),
				)
				require.Equal(t, 1, daemonConn.armRecoveryCalls)
			} else {
				now = now.Add(2 * time.Minute)
				err = resumed.ensureFundingSubmitted(
					t.Context(), true,
				)
				require.ErrorIs(t, err, errSwapExpired)
				require.Equal(
					t, PayStateExpired, resumed.State(),
				)
			}
			require.True(
				t, daemonConn.sendPolicyOpts[1].ExistingOnly,
			)
			require.Equal(t, 2, daemonConn.sendPolicyCalls)

			reloaded, err := resumedClient.ResumePayViaLightning(
				t.Context(), preimage.Hash(),
			)
			require.NoError(t, err)
			require.Equal(t, resumed.State(), reloaded.State())
			if test.accepted {
				require.Equal(
					t, fundingResult.SessionID,
					reloaded.fundingSessionID,
				)
				require.Equal(
					t, fundingResult.RecipientOutpoint,
					reloaded.vhtlcOutpoint,
				)
			}
		})
	}
}

// TestPaySessionExpiresBeforeUnsafeLateFunding asserts the client refuses to
// start funding when the persisted funding deadline is already effectively
// exhausted.
func TestPaySessionExpiresBeforeUnsafeLateFunding(t *testing.T) {
	t.Parallel()

	store := newTestSwapStore(t)

	clientPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	serverPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	preimage, err := NewPreimage()
	require.NoError(t, err)
	invoice := testValidPayInvoice(t, preimage)

	now := time.Unix(1_700_000_000, 0)

	serverConn := &testInSwapServerConn{
		cfg: &InSwapConfig{
			PaymentHash:  preimage.Hash(),
			AmountSat:    testInSwapAmountSat,
			FeeSat:       testInSwapFeeSat,
			ServerPubkey: serverPriv.PubKey(),
			VHTLCConfig: VHTLCConfig{
				RefundLocktime:                       200,
				UnilateralClaimDelay:                 12,
				UnilateralRefundDelay:                24,
				UnilateralRefundWithoutReceiverDelay: 36,
			},
			Expiry: now.Add(2 * time.Second),
		},
	}

	daemonConn := &testDaemonConn{
		identityKey: clientPriv.PubKey(),
		operatorKey: operatorPriv.PubKey(),
		blockHeight: 100,
	}

	client := configureTestPayClient(
		NewSwapClientWithStore(
			serverConn, daemonConn, nil, nil, store,
		),
	)
	client.now = func() time.Time { return now }
	client.fundingExpiryBuffer = 5 * time.Second

	session, err := client.StartPayViaLightning(
		t.Context(), invoice, testInSwapFeeSat,
	)
	require.NoError(t, err)

	_, err = session.Wait(t.Context())
	require.ErrorIs(t, err, errSwapExpired)
	require.Equal(t, 0, daemonConn.sendPolicyCalls)

	resumed, err := client.ResumePayViaLightning(
		t.Context(), preimage.Hash(),
	)
	require.NoError(t, err)
	require.Equal(t, PayStateExpired, resumed.State())
}

// TestPaySessionNeedsInterventionOnSpentWithoutPreimage asserts the client
// preserves operator context when the funded vHTLC is authoritatively spent
// but no matching claim preimage can be recovered.
func TestPaySessionNeedsInterventionOnSpentWithoutPreimage(t *testing.T) {
	t.Parallel()

	store := newTestSwapStore(t)

	clientPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	serverPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	preimage, err := NewPreimage()
	require.NoError(t, err)
	invoice := testValidPayInvoice(t, preimage)

	serverConn := &testInSwapServerConn{
		cfg: &InSwapConfig{
			PaymentHash:  preimage.Hash(),
			AmountSat:    testInSwapAmountSat,
			FeeSat:       testInSwapFeeSat,
			ServerPubkey: serverPriv.PubKey(),
			VHTLCConfig: VHTLCConfig{
				RefundLocktime:                       200,
				UnilateralClaimDelay:                 12,
				UnilateralRefundDelay:                24,
				UnilateralRefundWithoutReceiverDelay: 36,
			},
			Expiry: time.Now().Add(time.Minute),
		},
	}

	daemonConn := &testDaemonConn{
		identityKey:   clientPriv.PubKey(),
		operatorKey:   operatorPriv.PubKey(),
		blockHeight:   100,
		sendSessionID: "funding-session",
		sendOutpoint:  "funding:0",
	}

	client := configureTestPayClient(
		NewSwapClientWithStore(
			serverConn, daemonConn, nil, nil, store,
		),
	)
	client.waitPollInterval = time.Millisecond

	session, err := client.StartPayViaLightning(
		t.Context(), invoice, testInSwapFeeSat,
	)
	require.NoError(t, err)

	err = session.runUntil(t.Context(), PayStateWaitingForClaim)
	require.NoError(t, err)

	// This case exercises an unattributed spend before any local refund
	// destination exists. The ordinary funding path allocates that
	// destination while arming recovery, so clear it to preserve the
	// anomaly this regression is specifically about.
	session.refundReceivePubKey = nil
	session.refundReceiveScript = nil

	daemonConn.spentVTXO = &VTXOInfo{
		Outpoint:    "funding:0",
		AmountSat:   testInSwapAmountSat,
		SpentByTxID: "deadbeef",
	}
	daemonConn.indexedPackage = &OORPackageInfo{}

	_, err = session.Wait(t.Context())
	require.ErrorContains(t, err, "spent without claim preimage")

	resumed, err := client.ResumePayViaLightning(
		t.Context(), preimage.Hash(),
	)
	require.NoError(t, err)
	require.Equal(t, PayStateNeedsIntervention, resumed.State())
	require.Contains(
		t, resumed.InterventionReason(),
		"spent without claim preimage",
	)
	require.Equal(t, "funding:0", resumed.vhtlcOutpoint)
	require.EqualValues(t, testInSwapAmountSat, resumed.vhtlcAmount)
}

// TestWaitForInSwapClaimObservationToleratesPreimageLag asserts an indexed
// spend does not become NeedsIntervention before the preimage lookup retry
// window has a chance to catch up.
func TestWaitForInSwapClaimObservationToleratesPreimageLag(t *testing.T) {
	t.Parallel()

	preimage, err := NewPreimage()
	require.NoError(t, err)

	daemonConn := &testDaemonConn{
		spentVTXO: &VTXOInfo{
			Outpoint:  "funding:0",
			AmountSat: testInSwapAmountSat,
			SpentByTxID: "0123456789abcdef0123456789abcdef" +
				"0123456789abcdef0123456789abcdef",
		},
		indexedPackages: []*OORPackageInfo{
			{},
			{
				CheckpointPSBTs: [][]byte{
					testCheckpointPSBTWithPreimage(
						t, preimage[:],
					),
				},
			},
		},
	}

	client := NewSwapClient(nil, daemonConn, nil, nil)
	foundPreimage, spentVTXO, err := client.waitForInSwapClaimObservation(
		t.Context(), preimage.Hash(), []byte{0x51},
	)
	require.NoError(t, err)
	require.Nil(t, spentVTXO)
	require.Equal(t, preimage, *foundPreimage)
}

// TestFindInSwapClaimObservationPropagatesListSpentError asserts reconciliation
// does not silently swallow local spent-VTXO query failures.
func TestFindInSwapClaimObservationPropagatesListSpentError(t *testing.T) {
	t.Parallel()

	preimage, err := NewPreimage()
	require.NoError(t, err)

	daemonConn := &testDaemonConn{
		listSpentErr: errors.New("spent lookup failed"),
	}

	client := NewSwapClient(nil, daemonConn, nil, nil)

	foundPreimage, spentVTXO, err := client.findInSwapClaimObservation(
		t.Context(), preimage.Hash(), []byte{0x51},
	)
	require.Nil(t, foundPreimage)
	require.Nil(t, spentVTXO)
	require.ErrorContains(t, err, "spent lookup failed")
}

// TestWaitForSpentVTXOPreimageUsesSpendingSession asserts the SDK fetches the
// checkpoints of the OOR session that spent the funded vHTLC when the spent
// vHTLC's own package does not carry the preimage.
func TestWaitForSpentVTXOPreimageUsesSpendingSession(t *testing.T) {
	t.Parallel()

	preimage, err := NewPreimage()
	require.NoError(t, err)

	daemonConn := &testDaemonConn{
		spentVTXO: &VTXOInfo{
			SpentByTxID: "0123456789abcdef0123456789abcdef" +
				"0123456789abcdef0123456789abcdef",
		},
		indexedPackage: &OORPackageInfo{
			CheckpointPSBTs: [][]byte{
				testCheckpointPSBTWithPreimage(
					t, preimage[:],
				),
			},
		},
	}

	client := NewSwapClient(nil, daemonConn, nil, nil)
	client.waitPollInterval = time.Millisecond

	result, err := client.waitForSpentVTXOPreimage(
		t.Context(), preimage.Hash(), []byte{0x51},
		time.Now().Add(time.Second),
	)
	require.NoError(t, err)
	require.Equal(t, preimage, *result)
}

// TestWaitForSpentVTXOPreimageUsesLocalSpentPackages asserts the SDK prefers
// locally persisted spent-VTXO checkpoints when they already carry the claim
// preimage.
func TestWaitForSpentVTXOPreimageUsesLocalSpentPackages(t *testing.T) {
	t.Parallel()

	preimage, err := NewPreimage()
	require.NoError(t, err)

	daemonConn := &testDaemonConn{
		spentVTXOs: []VTXOInfo{{
			PkScript: []byte{
				0x51,
			},
			FinalCheckpointPSBTs: [][]byte{
				testCheckpointPSBTWithPreimage(
					t, preimage[:],
				),
			},
		}},
	}

	client := NewSwapClient(nil, daemonConn, nil, nil)
	client.waitPollInterval = time.Millisecond

	result, err := client.waitForSpentVTXOPreimage(
		t.Context(), preimage.Hash(), []byte{0x51},
		time.Now().Add(time.Second),
	)
	require.NoError(t, err)
	require.Equal(t, preimage, *result)
}

// TestWaitForSpentVTXOPreimageFallsBackToLivePackages asserts the SDK can
// recover the claim preimage from a received live VTXO package when the spent
// vHTLC itself is not exposed as a local spent VTXO.
func TestWaitForSpentVTXOPreimageFallsBackToLivePackages(t *testing.T) {
	t.Parallel()

	preimage, err := NewPreimage()
	require.NoError(t, err)

	daemonConn := &testDaemonConn{
		liveVTXOs: []VTXOInfo{{
			FinalCheckpointPSBTs: [][]byte{
				testCheckpointPSBTWithPreimage(
					t, preimage[:],
				),
			},
		}},
	}

	client := NewSwapClient(nil, daemonConn, nil, nil)
	client.waitPollInterval = time.Millisecond

	result, err := client.waitForSpentVTXOPreimage(
		t.Context(), preimage.Hash(), []byte{0x51},
		time.Now().Add(time.Second),
	)
	require.NoError(t, err)
	require.Equal(t, preimage, *result)
}

// testCheckpointPSBTWithPreimage encodes one finalized checkpoint PSBT that
// carries preimage in a taproot script-spend signature slot.
func testCheckpointPSBTWithPreimage(t *testing.T, preimage []byte) []byte {
	t.Helper()

	tx := wire.NewMsgTx(2)
	tx.AddTxIn(&wire.TxIn{})
	tx.AddTxOut(&wire.TxOut{
		Value:    1,
		PkScript: []byte{0x51},
	})

	packet, err := psbt.NewFromUnsignedTx(tx)
	require.NoError(t, err)

	var witness bytes.Buffer
	err = wire.WriteVarInt(&witness, 0, 1)
	require.NoError(t, err)

	err = wire.WriteVarBytes(&witness, 0, preimage)
	require.NoError(t, err)

	packet.Inputs[0].FinalScriptWitness = witness.Bytes()

	var buf bytes.Buffer
	err = packet.Serialize(&buf)
	require.NoError(t, err)

	return buf.Bytes()
}

// TestEnsureFundingStillSafeRetriesUnknownHeight verifies a failed best-block
// lookup never refuses funding: the safety check retries instead of treating an
// unavailable height as chain state.
func TestEnsureFundingStillSafeRetriesUnknownHeight(t *testing.T) {
	t.Parallel()

	heightErr := errors.New("block height unavailable")
	daemon := &testDaemonConn{
		blockHeightErr: heightErr,
	}
	session := &paySession{
		client: NewSwapClient(nil, daemon, nil, nil),
		cfg: &InSwapConfig{
			VHTLCConfig: VHTLCConfig{
				RefundLocktime: 300,
			},
		},
	}

	err := session.ensureFundingStillSafe(t.Context())

	var retryable *retryableActionError
	require.ErrorAs(t, err, &retryable)
	require.ErrorIs(t, err, heightErr)
	require.Equal(t, PayState(0), session.state)
}

// TestPayRefundWaitsWhenHeightLookupFails verifies a failed best-block lookup
// during the timeout-refund wait keeps the funded pay swap retryable and its
// durable state pending, instead of failing a swap whose vHTLC is still
// refundable.
func TestPayRefundWaitsWhenHeightLookupFails(t *testing.T) {
	t.Parallel()

	store := newTestSwapStore(t)

	clientPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	refundScript, err := txscript.PayToTaprootScript(clientPriv.PubKey())
	require.NoError(t, err)

	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	serverPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	preimage, err := NewPreimage()
	require.NoError(t, err)
	invoice := testValidPayInvoice(t, preimage)

	serverConn := &testInSwapServerConn{
		cfg: &InSwapConfig{
			PaymentHash:  preimage.Hash(),
			AmountSat:    testInSwapAmountSat,
			FeeSat:       testInSwapFeeSat,
			ServerPubkey: serverPriv.PubKey(),
			VHTLCConfig: VHTLCConfig{
				RefundLocktime:                       100,
				UnilateralClaimDelay:                 12,
				UnilateralRefundDelay:                24,
				UnilateralRefundWithoutReceiverDelay: 36,
			},
			Expiry: time.Now().Add(time.Minute),
		},
	}

	daemonConn := &testDaemonConn{
		identityKey: clientPriv.PubKey(),
		operatorKey: operatorPriv.PubKey(),
		blockHeight: 50,
		vhtlc: &VTXOInfo{
			Outpoint:  "funding:0",
			AmountSat: testInSwapAmountSat,
		},
		receiveInfo: &ReceiveInfo{
			PubKeyXOnly: schnorr.SerializePubKey(
				clientPriv.PubKey(),
			),
			PkScript: refundScript,
		},
	}

	client := configureTestPayClient(
		NewSwapClientWithStore(
			serverConn, daemonConn, nil, nil, store,
		),
	)
	client.waitPollInterval = time.Millisecond
	client.refundLocktimeBuffer = 0

	session, err := client.StartPayViaLightning(
		t.Context(), invoice, testInSwapFeeSat,
	)
	require.NoError(t, err)

	err = session.runUntil(t.Context(), PayStateWaitingForClaim)
	require.NoError(t, err)

	// The vHTLC is funded and far from its refund locktime, so only the
	// unavailable height can stop the refund wait.
	heightErr := errors.New("block height unavailable")
	daemonConn.blockHeightErr = heightErr

	err = session.completeRefund(t.Context())
	var retryable *retryableActionError
	require.ErrorAs(t, err, &retryable)
	require.ErrorIs(t, err, heightErr)
	require.Equal(t, PayStateWaitingForClaim, session.State())
	require.Zero(t, daemonConn.sendCustomCalls)

	// The durable row is still pending, so a restarted process keeps
	// driving the swap instead of finding a terminal failure.
	restored, err := client.ResumePayViaLightning(
		t.Context(), session.cfg.PaymentHash,
	)
	require.NoError(t, err)
	require.Equal(t, PayStateWaitingForClaim, restored.State())
}

// TestInArkSkipsCooperativeRefund verifies same-Ark settlement never probes
// funding or prepares an early refund, while an accepted refund still resumes.
func TestInArkSkipsCooperativeRefund(t *testing.T) {
	t.Parallel()

	// A nil daemon makes an accidental funding/refund RPC fail immediately.
	client := NewSwapClient(nil, nil, nil, nil)
	session := &paySession{
		client: client,
		cfg: &InSwapConfig{
			SettlementType: SettlementTypeInArk,
		},
		state: PayStateWaitingForClaim,
	}
	refunded, err := session.tryCooperativeRefund(t.Context())
	require.NoError(t, err)
	require.False(t, refunded)
	require.Equal(t, PayStateWaitingForClaim, session.state)

	// Existing accepted refunds retain their recovery path even if a
	// restored row identifies same-Ark settlement.
	session.refundSessionID = "accepted-refund"
	session.state = PayStateRefundInitiated
	refunded, err = session.tryCooperativeRefund(t.Context())
	require.NoError(t, err)
	require.True(t, refunded)
}
