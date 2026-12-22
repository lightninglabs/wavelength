package swaps

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/ecdsa"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/btcsuite/btclog/v2"
	"github.com/lightninglabs/wavelength/arkchannel"
	"github.com/lightninglabs/wavelength/lib/arkscript"
	"github.com/lightninglabs/wavelength/lib/swaprecovery"
	"github.com/lightninglabs/wavelength/swaprpc"
	"github.com/lightninglabs/wavelength/vtxo"
	"github.com/lightninglabs/wavelength/waverpc"
	"github.com/lightningnetwork/lnd/invoices"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type testInvoiceCreator struct {
	lastExpiry    time.Duration
	invoice       *invoices.Invoice
	paymentHash   lntypes.Hash
	createErr     error
	lastAuthKey   keychain.SingleKeyMessageSigner
	lastMemo      string
	authKeys      []keychain.SingleKeyMessageSigner
	lastHintPaths [][]*RouteHint
}

// CreateInvoice returns the preconfigured invoice and payment hash.
func (c *testInvoiceCreator) CreateInvoice(_ context.Context, _ btcutil.Amount,
	memo string, _ *RouteHint, _ time.Duration,
	preimage *lntypes.Preimage) (*invoices.Invoice, lntypes.Hash, error) {

	c.lastMemo = memo
	if preimage != nil {
		c.paymentHash = lntypes.Hash(
			sha256.Sum256(preimage[:]),
		)
	}

	return c.invoice, c.paymentHash, c.createErr
}

// CreateInvoiceWithKey returns the preconfigured invoice and payment hash.
func (c *testInvoiceCreator) CreateInvoiceWithKey(ctx context.Context,
	amount btcutil.Amount, memo string, hint *RouteHint,
	expiry time.Duration, authKey keychain.SingleKeyMessageSigner,
	preimage *lntypes.Preimage) (*invoices.Invoice, lntypes.Hash, error) {

	c.lastAuthKey = authKey
	c.authKeys = append(c.authKeys, authKey)

	return c.CreateInvoice(ctx, amount, memo, hint, expiry, preimage)
}

// CreateInvoiceWithKeyRouteHintPaths records the alternative paths and
// returns the preconfigured invoice for multi-path receive tests.
func (c *testInvoiceCreator) CreateInvoiceWithKeyRouteHintPaths(
	ctx context.Context, amount btcutil.Amount, memo string,
	hintPaths [][]*RouteHint, expiry time.Duration,
	authKey keychain.SingleKeyMessageSigner, preimage *lntypes.Preimage) (
	*invoices.Invoice, lntypes.Hash, error) {

	c.lastExpiry = expiry
	c.lastHintPaths = hintPaths

	var hint *RouteHint
	if len(hintPaths) > 0 && len(hintPaths[0]) > 0 {
		firstPath := hintPaths[0]
		hint = firstPath[len(firstPath)-1]
	}

	return c.CreateInvoiceWithKey(
		ctx, amount, memo, hint, expiry, authKey, preimage,
	)
}

// TestStartReceiveRejectsInvalidAmount verifies invalid amounts are rejected
// before the SDK requests route metadata or creates an invoice.
func TestStartReceiveRejectsInvalidAmount(t *testing.T) {
	t.Parallel()

	client := &SwapClient{}

	_, err := client.StartReceiveViaLightning(t.Context(), 0)
	require.ErrorContains(t, err, "receive amount must be positive")

	_, err = client.StartReceiveViaLightning(t.Context(), -1)
	require.ErrorContains(t, err, "receive amount must be positive")

	_, err = client.StartReceiveViaLightning(
		t.Context(), btcutil.MaxSatoshi+1,
	)
	require.ErrorContains(t, err, "exceeds max bitcoin supply")
}

// TestStartReceiveRejectsPayerFeeOverflow verifies quoted route fees must fit
// the signed SQLite column before a receive session can be persisted.
func TestStartReceiveRejectsPayerFeeOverflow(t *testing.T) {
	t.Parallel()

	clientPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	serverPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	creator := &testInvoiceCreator{
		invoice: &invoices.Invoice{
			PaymentRequest: []byte("lnrtest1swap"),
		},
	}
	serverPubKey := serverPriv.PubKey().SerializeCompressed()
	serverConn := &testSwapServerConn{
		hint: &RouteHint{
			NodeID:          serverPubKey,
			ChannelID:       99,
			FeeBaseMsat:     1,
			FeePropPpm:      2,
			CltvExpiryDelta: 40,
		},
		payerFeeMsat: uint64(math.MaxInt64) + 1,
	}
	daemonConn := &testDaemonConn{
		identityKey: clientPriv.PubKey(),
		operatorKey: operatorPriv.PubKey(),
	}

	client := NewSwapClientWithStore(
		serverConn, daemonConn, nil, creator, newTestSwapStore(t),
	)
	_, err = client.StartReceiveViaLightning(
		t.Context(), btcutil.Amount(42_000),
	)
	require.ErrorContains(t, err, "payer fee")
	require.ErrorContains(t, err, "overflows int64")
}

// TestStartReceiveBindsQuotedVHTLCAmount verifies invoice admission binds the
// promised vHTLC funding to the requested principal plus attached credit. It
// also reloads accepted sessions to prove the durable reconstruction uses the
// same amount as fresh admission.
func TestStartReceiveBindsQuotedVHTLCAmount(t *testing.T) {
	t.Parallel()

	const amountSat = uint64(42_000)

	tests := []struct {
		name               string
		requestedAmountSat uint64
		attachedCreditSat  uint64
		vhtlcAmountSat     uint64
		wantExpectedSat    uint64
		wantErr            string
	}{
		{
			name:            "legacy omitted amounts",
			wantExpectedSat: amountSat,
		},
		{
			name:               "zero credit",
			requestedAmountSat: amountSat,
			vhtlcAmountSat:     amountSat,
			wantExpectedSat:    amountSat,
		},
		{
			name:               "zero credit underfunded",
			requestedAmountSat: amountSat,
			vhtlcAmountSat:     1,
			wantErr:            "does not equal requested amount",
		},
		{
			name:               "attached credit",
			requestedAmountSat: amountSat,
			attachedCreditSat:  800,
			vhtlcAmountSat:     amountSat + 800,
			wantExpectedSat:    amountSat + 800,
		},
		{
			name:               "attached credit underfunded",
			requestedAmountSat: amountSat,
			attachedCreditSat:  800,
			vhtlcAmountSat:     amountSat,
			wantErr:            "does not equal requested amount",
		},
		{
			name:               "attached credit overflow",
			requestedAmountSat: amountSat,
			attachedCreditSat:  math.MaxUint64,
			vhtlcAmountSat:     amountSat,
			wantErr:            "attached credit overflows",
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			clientPriv, err := btcec.NewPrivateKey()
			require.NoError(t, err)

			operatorPriv, err := btcec.NewPrivateKey()
			require.NoError(t, err)

			serverPriv, err := btcec.NewPrivateKey()
			require.NoError(t, err)

			creator := &testInvoiceCreator{
				invoice: &invoices.Invoice{
					PaymentRequest: []byte("lnrtest1swap"),
				},
			}
			serverConn := &testSwapServerConn{
				hint: &RouteHint{
					NodeID: serverPriv.PubKey().
						SerializeCompressed(),
					ChannelID:       99,
					FeeBaseMsat:     1,
					FeePropPpm:      2,
					CltvExpiryDelta: 40,
				},
				requestedAmountSat: testCase.requestedAmountSat,
				attachedCreditSat:  testCase.attachedCreditSat,
				vhtlcAmountSat:     testCase.vhtlcAmountSat,
			}
			daemonConn := &testDaemonConn{
				identityKey: clientPriv.PubKey(),
				operatorKey: operatorPriv.PubKey(),
			}
			client := NewSwapClientWithStore(
				serverConn, daemonConn, nil, creator,
				newTestSwapStore(t),
			)

			session, err := client.StartReceiveViaLightning(
				t.Context(), btcutil.Amount(amountSat),
			)
			if testCase.wantErr != "" {
				require.ErrorContains(t, err, testCase.wantErr)
				require.Nil(t, session)
				require.Nil(t, creator.lastHintPaths)

				return
			}

			require.NoError(t, err)
			require.Equal(
				t, testCase.wantExpectedSat,
				session.expectedVHTLCSat,
			)

			resumed, err := client.ResumeReceiveViaLightning(
				t.Context(), session.PaymentHash,
			)
			require.NoError(t, err)
			require.Equal(
				t, testCase.wantExpectedSat,
				resumed.expectedVHTLCSat,
			)
		})
	}
}

// TestStartReceiveDerivesReceiveAuthKeyPerPaymentHash verifies new receive
// sessions use payment-scoped auth keys.
func TestStartReceiveDerivesReceiveAuthKeyPerPaymentHash(t *testing.T) {
	t.Parallel()

	clientPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	serverPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	creator := &testInvoiceCreator{
		invoice: &invoices.Invoice{
			PaymentRequest: []byte("lnrtest1swap"),
		},
	}
	serverPubKey := serverPriv.PubKey().SerializeCompressed()
	serverConn := &testSwapServerConn{
		hint: &RouteHint{
			NodeID:          serverPubKey,
			ChannelID:       99,
			FeeBaseMsat:     1,
			FeePropPpm:      2,
			CltvExpiryDelta: 40,
		},
	}
	daemonConn := &testDaemonConn{
		identityKey: clientPriv.PubKey(),
		operatorKey: operatorPriv.PubKey(),
	}

	client := NewSwapClient(serverConn, daemonConn, nil, creator)
	for i := 0; i < 2; i++ {
		_, err := client.StartReceiveViaLightning(
			t.Context(), btcutil.Amount(42_000),
			"coffee",
		)
		require.NoError(t, err)
	}

	require.Equal(t, "coffee", creator.lastMemo)
	require.NotNil(t, serverConn.lastVhtlcPubkey)
	require.True(t, serverConn.lastVhtlcPubkey.IsEqual(clientPriv.PubKey()))
	require.Len(t, creator.authKeys, 2)
	require.NotSame(t, creator.authKeys[0], creator.authKeys[1])
	require.False(
		t,
		creator.authKeys[0].PubKey().IsEqual(
			creator.authKeys[1].PubKey(),
		),
	)
}

// TestArkChannelReceiveSettlesDirectly proves invoice creation installs and
// registers the private destination before publication, and raises the final
// route-hint delta so the hub's incoming HTLC can nest private delivery.
func TestArkChannelReceiveSettlesDirectly(t *testing.T) {
	t.Parallel()

	clientPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	serverPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	creator := &testInvoiceCreator{invoice: &invoices.Invoice{
		PaymentRequest: []byte("lnrtest1channel"),
	}}
	serverConn := &testSwapServerConn{hint: &RouteHint{
		NodeID:    serverPriv.PubKey().SerializeCompressed(),
		ChannelID: 99, CltvExpiryDelta: 40,
	}}
	channelID := arkchannel.ID{1, 2, 3}
	now := time.Now().Truncate(time.Second)
	start := now
	bridge := &testArkChannelPaymentBridge{
		waitChannelID: channelID,
		onRegister: func() {
			now = now.Add(3 * time.Second)
		},
	}
	client := NewSwapClient(
		serverConn, &testDaemonConn{
			identityKey: clientPriv.PubKey(),
			operatorKey: operatorPriv.PubKey(),
			receiveAllocErr: errors.New(
				"channel receive must not allocate a " +
					"vHTLC claim",
			),
		}, nil, creator,
	)
	client.SetArkChannelPaymentBridge(bridge, true)
	client.SetOutSwapEventReceiver(nil)
	client.now = func() time.Time { return now }

	session, err := client.StartReceiveViaArkChannel(
		t.Context(), btcutil.Amount(42_000),
	)
	require.NoError(t, err)
	require.Equal(t, session.Preimage, bridge.preparePreimage)
	require.Equal(t, btcutil.Amount(42_000), bridge.prepareAmount)
	require.Equal(t, session.PaymentHash, bridge.registerHash)
	require.Equal(t, uint64(99), bridge.registerSCID)
	require.True(t, session.channelReceiveEnabled)
	require.Equal(t, start.Add(time.Hour), session.deadline)
	require.Equal(t, time.Hour-3*time.Second, creator.lastExpiry)
	require.Len(t, creator.lastHintPaths, 1)
	require.Equal(
		t, uint32(616), creator.lastHintPaths[0][0].CltvExpiryDelta,
	)

	result, err := session.Wait(t.Context())
	require.NoError(t, err)
	require.Equal(t, SettlementTypeArkChannel, result.SettlementType)
	require.Equal(t, [32]byte(channelID), result.ChannelID)
	require.EqualValues(t, 42_000, result.AmountSat)
	require.Equal(t, ReceiveStateCompleted, session.State())
	require.False(t, session.channelReceiveEnabled)
	require.Equal(t, 1, bridge.settleCalls)
	require.Equal(t, session.Preimage, bridge.settlePreimage)
	require.Zero(t, bridge.cancelCalls)
}

// TestArkChannelReceiveRejectsDifferentChannel proves a valid HTLC on another
// native channel cannot authorize releasing this invoice's preimage.
func TestArkChannelReceiveRejectsDifferentChannel(t *testing.T) {
	bridge := &testArkChannelPaymentBridge{waitChannelID: arkchannel.ID{2}}
	session := &ReceiveSession{
		client: &SwapClient{
			channelBridge: bridge,
		},
		state:                 ReceiveStateInvoiceCreated,
		channelReceiveEnabled: true, channelID: arkchannel.ID{
			1,
		},
	}
	err := session.waitForHTLCEvent(t.Context())
	require.ErrorContains(t, err, "different channel")
	require.Zero(t, bridge.settleCalls)
}

// TestArkChannelReceiveInvoiceFailureCancelsRegistration proves a successful
// channel registration cannot survive failure before invoice publication.
func TestArkChannelReceiveInvoiceFailureCancelsRegistration(t *testing.T) {
	t.Parallel()

	clientPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	serverPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	createErr := errors.New("invoice publication failed")
	creator := &testInvoiceCreator{createErr: createErr}
	serverConn := &testSwapServerConn{hint: &RouteHint{
		NodeID:    serverPriv.PubKey().SerializeCompressed(),
		ChannelID: 99, CltvExpiryDelta: 40,
	}}
	bridge := &testArkChannelPaymentBridge{}
	client := NewSwapClient(
		serverConn, &testDaemonConn{
			identityKey: clientPriv.PubKey(),
			operatorKey: operatorPriv.PubKey(),
		}, nil, creator,
	)
	client.SetArkChannelPaymentBridge(bridge, true)

	_, err = client.StartReceiveViaArkChannel(
		t.Context(), btcutil.Amount(42_000),
	)
	require.ErrorIs(t, err, createErr)
	require.NotZero(t, bridge.registerSCID)
	require.Equal(t, 1, bridge.cancelCalls)
	require.Equal(t, bridge.registerHash, bridge.cancelHash)
	require.Equal(
		t, arkChannelReceiveSetupFailureReason, bridge.cancelReason,
	)
}

// TestRaiseFinalRouteHintCLTV proves channel receive raises only final virtual
// hops, retains an already safer delta, and rejects values BOLT 11 cannot
// encode.
func TestRaiseFinalRouteHintCLTV(t *testing.T) {
	t.Parallel()

	paths := [][]*RouteHint{
		{
			{
				ChannelID:       1,
				CltvExpiryDelta: 20,
			},
			{
				ChannelID:       99,
				CltvExpiryDelta: 40,
			},
		},
		{
			{
				ChannelID:       99,
				CltvExpiryDelta: 700,
			},
		},
	}
	require.NoError(t, raiseFinalRouteHintCLTV(paths, 616))
	require.Equal(t, uint32(20), paths[0][0].CltvExpiryDelta)
	require.Equal(t, uint32(616), paths[0][1].CltvExpiryDelta)
	require.Equal(t, uint32(700), paths[1][0].CltvExpiryDelta)

	require.Error(t, raiseFinalRouteHintCLTV(paths, 0))
	require.Error(t, raiseFinalRouteHintCLTV(paths, 1<<16))

	invalid := [][]*RouteHint{
		{
			{
				CltvExpiryDelta: 40,
			},
		},
		{},
	}
	require.Error(t, raiseFinalRouteHintCLTV(invalid, 616))
	require.Equal(t, uint32(40), invalid[0][0].CltvExpiryDelta)
}

// TestArkChannelReceiveSetupFailsClosed verifies registration failure cannot
// return a usable vHTLC invoice.
func TestArkChannelReceiveSetupFailsClosed(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		prepareErr   error
		registerErr  error
		wantRegister bool
	}{
		{
			name:       "prepare unavailable",
			prepareErr: errors.New("daemon unavailable"),
		},
		{
			name:         "register unavailable",
			registerErr:  errors.New("hub unavailable"),
			wantRegister: true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			clientPriv, err := btcec.NewPrivateKey()
			require.NoError(t, err)
			operatorPriv, err := btcec.NewPrivateKey()
			require.NoError(t, err)
			serverPriv, err := btcec.NewPrivateKey()
			require.NoError(t, err)
			creator := &testInvoiceCreator{
				invoice: &invoices.Invoice{
					PaymentRequest: []byte(
						"lnrtest1unpublished",
					),
				},
			}
			serverConn := &testSwapServerConn{hint: &RouteHint{
				NodeID: serverPriv.
					PubKey().
					SerializeCompressed(),
				ChannelID: 99, CltvExpiryDelta: 40,
			}}
			bridge := &testArkChannelPaymentBridge{
				prepareErr:  test.prepareErr,
				registerErr: test.registerErr,
			}
			client := NewSwapClient(
				serverConn, &testDaemonConn{
					identityKey: clientPriv.PubKey(),
					operatorKey: operatorPriv.PubKey(),
				}, nil, creator,
			)
			client.SetArkChannelPaymentBridge(bridge, true)

			session, err := client.StartReceiveViaArkChannel(
				t.Context(), btcutil.Amount(42_000),
			)
			require.Error(t, err)
			require.Nil(t, session)
			require.Empty(t, creator.lastHintPaths)
			require.Equal(
				t, test.wantRegister, bridge.registerSCID != 0,
			)
			require.Equal(t, 1, bridge.cancelCalls)
			require.Equal(
				t, arkChannelReceiveSetupFailureReason,
				bridge.cancelReason,
			)

			// The same client can request a separate ordinary
			// invoice.
			session, err = client.StartReceiveViaLightning(
				t.Context(), 42_000,
			)
			require.NoError(t, err)
			require.NotEmpty(t, session.Invoice)
			require.False(t, session.channelReceiveEnabled)
			require.NotEqual(
				t, session.PaymentHash, bridge.cancelHash,
			)
			require.Equal(t, 1, bridge.cancelCalls)
		})
	}
}

// TestArkChannelReceiveTerminalFailureCancelsPrivateRail verifies a terminal
// non-channel result cannot leave its hold invoice eligible for later payment.
func TestArkChannelReceiveTerminalFailureCancelsPrivateRail(t *testing.T) {
	t.Parallel()

	bridge := &testArkChannelPaymentBridge{}
	client := NewSwapClient(nil, nil, nil, nil)
	client.SetArkChannelPaymentBridge(bridge, true)
	session := &ReceiveSession{
		client: client,
		PaymentHash: lntypes.Hash{
			10,
			11,
			12,
		},
		state:                 ReceiveStateInvoiceCreated,
		channelReceiveEnabled: true,
	}
	cause := errors.New("invalid channel payment")

	err := session.failTerminal(
		t.Context(), cause.Error(), cause, nil,
	)
	require.ErrorIs(t, err, cause)
	require.Equal(t, ReceiveStateFailed, session.State())
	require.False(t, session.channelReceiveEnabled)
	require.Equal(t, 1, bridge.cancelCalls)
	require.Equal(
		t, arkChannelReceiveTerminalReason, bridge.cancelReason,
	)
}

// TestArkChannelWaitRecovery distinguishes a transient subscription error
// from a durable native invoice expiration before the public deadline.
func TestArkChannelWaitRecovery(t *testing.T) {
	t.Parallel()

	bridge := &testArkChannelPaymentBridge{
		waitErr: errors.New("subscription unavailable"),
	}
	client := NewSwapClient(nil, nil, nil, nil)
	client.SetArkChannelPaymentBridge(bridge, true)
	session := &ReceiveSession{
		client: client, channelID: arkchannel.ID{
			1,
		},
		channelReceiveEnabled: true, state: ReceiveStateInvoiceCreated,
		deadline: time.Now().Add(time.Hour),
	}
	err := session.waitForArkChannel(t.Context())
	var retryable *retryableActionError
	require.ErrorAs(t, err, &retryable)
	require.Zero(t, bridge.cancelCalls)
	require.Equal(t, ReceiveStateInvoiceCreated, session.State())

	bridge.waitErr = arkchannel.ErrHoldInvoiceExpired
	_, err = session.Wait(t.Context())
	require.ErrorIs(t, err, errSwapExpired)
	require.Equal(t, ReceiveStateExpired, session.State())
	require.Equal(t, 1, bridge.cancelCalls)
	require.Zero(t, bridge.settleCalls)
}

// TestArkChannelReceiveExpiryCancelsRegistration verifies an unpaid channel
// invoice expires without touching the vHTLC event receiver.
func TestArkChannelReceiveExpiryCancelsRegistration(t *testing.T) {
	bridge := &testArkChannelPaymentBridge{wait: make(chan struct{})}
	client := NewSwapClient(nil, nil, nil, nil)
	client.SetArkChannelPaymentBridge(bridge, true)
	client.overdueReceivePollWindow = time.Millisecond
	session := &ReceiveSession{
		client: client, channelID: arkchannel.ID{
			1,
		},
		channelReceiveEnabled: true, state: ReceiveStateInvoiceCreated,
		deadline: time.Now().Add(-time.Second),
	}
	_, err := session.Wait(t.Context())
	require.ErrorIs(t, err, errSwapExpired)
	require.Equal(t, ReceiveStateExpired, session.State())
	require.Equal(t, 1, bridge.cancelCalls)
	require.Zero(t, bridge.settleCalls)
}

// TestStartReceiveEmbedsAllRouteHintPaths verifies every alternative
// route-hint path from the quote flows through to invoice creation when all
// paths terminate at the same virtual channel.
func TestStartReceiveEmbedsAllRouteHintPaths(t *testing.T) {
	t.Parallel()

	clientPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	backendOnePriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	backendTwoPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	creator := &testInvoiceCreator{
		invoice: &invoices.Invoice{
			PaymentRequest: []byte("lnrtest1swap"),
		},
	}
	hintPaths := [][]*RouteHint{{{
		NodeID:          backendOnePriv.PubKey().SerializeCompressed(),
		ChannelID:       99,
		FeeBaseMsat:     1,
		FeePropPpm:      2,
		CltvExpiryDelta: 40,
	}}, {{
		NodeID:          backendTwoPriv.PubKey().SerializeCompressed(),
		ChannelID:       99,
		FeeBaseMsat:     1,
		FeePropPpm:      2,
		CltvExpiryDelta: 40,
	}}}
	serverConn := &testSwapServerConn{
		hintPaths: hintPaths,
	}
	daemonConn := &testDaemonConn{
		identityKey: clientPriv.PubKey(),
		operatorKey: operatorPriv.PubKey(),
	}

	client := NewSwapClient(serverConn, daemonConn, nil, creator)
	_, err = client.StartReceiveViaLightning(
		t.Context(), btcutil.Amount(42_000),
	)
	require.NoError(t, err)
	require.Equal(t, hintPaths, creator.lastHintPaths)
}

// TestStartReceiveRejectsDivergentRouteHintPaths verifies a quote whose
// alternative paths terminate at different virtual channels is rejected
// before an invoice is created, as is a quote carrying an empty path.
func TestStartReceiveRejectsDivergentRouteHintPaths(t *testing.T) {
	t.Parallel()

	clientPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	backendPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	backendPub := backendPriv.PubKey().SerializeCompressed()
	pathToChannel := func(channelID uint64) []*RouteHint {
		return []*RouteHint{{
			NodeID:          backendPub,
			ChannelID:       channelID,
			FeeBaseMsat:     1,
			FeePropPpm:      2,
			CltvExpiryDelta: 40,
		}}
	}

	creator := &testInvoiceCreator{
		invoice: &invoices.Invoice{
			PaymentRequest: []byte("lnrtest1swap"),
		},
	}
	serverConn := &testSwapServerConn{
		hintPaths: [][]*RouteHint{
			pathToChannel(99), pathToChannel(100),
		},
	}
	daemonConn := &testDaemonConn{
		identityKey: clientPriv.PubKey(),
		operatorKey: operatorPriv.PubKey(),
	}

	client := NewSwapClient(serverConn, daemonConn, nil, creator)
	_, err = client.StartReceiveViaLightning(
		t.Context(), btcutil.Amount(42_000),
	)
	require.ErrorContains(
		t, err, "route hint path 1 terminates at channel 100, want 99",
	)
	require.Nil(t, creator.lastHintPaths)

	serverConn.hintPaths = [][]*RouteHint{pathToChannel(99), {}}
	_, err = client.StartReceiveViaLightning(
		t.Context(), btcutil.Amount(42_000),
	)
	require.ErrorContains(t, err, "route hint path 1 is empty")
	require.Nil(t, creator.lastHintPaths)
}

// TestAcceptInArkHtlcEventBuildsSenderReceiverPolicy verifies a pre-funded
// same-Ark receive keeps its cooperative claim even when the unilateral exit
// window is already too short for new funding admission.
func TestAcceptInArkHtlcEventBuildsSenderReceiverPolicy(t *testing.T) {
	t.Parallel()

	senderPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	receiverPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	preimage := lntypes.Preimage{1, 2, 3}
	hash := preimage.Hash()
	var logOutput bytes.Buffer
	log := btclog.NewSLogger(
		btclog.NewDefaultHandler(
			&logOutput, btclog.WithNoTimestamp(),
		),
	)
	cfg := VHTLCConfig{
		RefundLocktime:                       180,
		UnilateralClaimDelay:                 6,
		UnilateralRefundDelay:                5,
		UnilateralRefundWithoutReceiverDelay: 7,
		SwapServerPubkey: senderPriv.PubKey().
			SerializeCompressed(),
	}
	session := &ReceiveSession{
		client: &SwapClient{
			daemon: &testDaemonConn{
				blockHeight: 100,
			},
			log: log,
		},
		amountSat:      btcutil.Amount(42_000),
		state:          ReceiveStateInvoiceCreated,
		PaymentHash:    hash,
		clientPubKey:   receiverPriv.PubKey(),
		operatorPubKey: operatorPriv.PubKey(),
	}

	err = session.acceptInArkHtlcEvent(t.Context(), &InArkHtlcEvent{
		PaymentHash:  hash,
		AmountSat:    42_000,
		SenderPubkey: senderPriv.PubKey(),
		VHTLCConfig:  cfg,
	}, 0)
	require.NoError(t, err)

	refundNoReceiverDelay := cfg.UnilateralRefundWithoutReceiverDelay
	expected, err := arkscript.NewVHTLCPolicy(arkscript.VHTLCOpts{
		Sender:                               senderPriv.PubKey(),
		Receiver:                             receiverPriv.PubKey(),
		Server:                               operatorPriv.PubKey(),
		PreimageHash:                         hash,
		RefundLocktime:                       cfg.RefundLocktime,
		UnilateralClaimDelay:                 cfg.UnilateralClaimDelay,
		UnilateralRefundDelay:                cfg.UnilateralRefundDelay,
		UnilateralRefundWithoutReceiverDelay: refundNoReceiverDelay,
	})
	require.NoError(t, err)

	expectedScript, err := expected.PkScript()
	require.NoError(t, err)
	require.Equal(t, expectedScript, session.vhtlcPkScript)
	require.True(t, session.swapServerPubKey.IsEqual(senderPriv.PubKey()))
	require.Contains(
		t, logOutput.String(),
		"Receive vHTLC has limited recovery window",
	)
}

// TestAcceptInArkHtlcEventRejectsUnsafeCreditWindow verifies the
// swap-server-funded same-Ark rail still applies the full timing admission
// budget before its acknowledgement can trigger funding.
func TestAcceptInArkHtlcEventRejectsUnsafeCreditWindow(t *testing.T) {
	t.Parallel()

	senderPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	receiverPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	preimage := lntypes.Preimage{4, 5, 6}
	hash := preimage.Hash()
	session := &ReceiveSession{
		client: &SwapClient{
			daemon: &testDaemonConn{
				blockHeight: 205,
			},
			log: btclog.Disabled,
		},
		amountSat:         btcutil.Amount(300),
		attachedCreditSat: 800,
		expectedVHTLCSat:  1_100,
		state:             ReceiveStateInvoiceCreated,
		PaymentHash:       hash,
		clientPubKey:      receiverPriv.PubKey(),
		operatorPubKey:    operatorPriv.PubKey(),
	}
	cfg := VHTLCConfig{
		RefundLocktime:                       300,
		UnilateralClaimDelay:                 12,
		UnilateralRefundDelay:                24,
		UnilateralRefundWithoutReceiverDelay: 36,
		SwapServerPubkey: senderPriv.PubKey().
			SerializeCompressed(),
	}

	err = session.acceptInArkHtlcEvent(
		t.Context(), &InArkHtlcEvent{
			PaymentHash:        hash,
			AmountSat:          1_100,
			RequestedAmountSat: 300,
			AttachedCreditSat:  800,
			SenderPubkey:       senderPriv.PubKey(),
			VHTLCConfig:        cfg,
		}, 1,
	)
	require.ErrorContains(t, err, "timing window is invalid")
	require.Equal(t, ReceiveStateFailed, session.State())
}

// TestAcceptInArkHtlcEventRejectsCreditBoundSession verifies a session whose
// route quote attached credit (or padded the expected vHTLC above the invoice
// amount) fails fast on an in-ark event instead of committing to the direct
// p2p rail. The p2p vHTLC is funded entirely by the sender, so it can never
// carry the server's custodial credit top-up; accepting the event would leave
// the session polling a vHTLC that can never be funded while silently
// skipping the out-swap ACK the server is waiting on.
func TestAcceptInArkHtlcEventRejectsCreditBoundSession(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name              string
		attachedCreditSat uint64
		expectedVHTLCSat  uint64
		wantReason        string
	}{
		{
			name:              "attached credit",
			attachedCreditSat: 500,
			expectedVHTLCSat:  1_000,
			wantReason:        "credit-attach receive plan",
		},
		{
			name:             "padded vhtlc plan",
			expectedVHTLCSat: 1_000,
			wantReason:       "padded vHTLC receive plan",
		},
	}

	for _, testCase := range testCases {
		testCase := testCase
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			senderPriv, err := btcec.NewPrivateKey()
			require.NoError(t, err)

			receiverPriv, err := btcec.NewPrivateKey()
			require.NoError(t, err)

			operatorPriv, err := btcec.NewPrivateKey()
			require.NoError(t, err)

			preimage := lntypes.Preimage{4, 5, 6}
			hash := preimage.Hash()
			cfg := VHTLCConfig{
				RefundLocktime:                       900,
				UnilateralClaimDelay:                 5,
				UnilateralRefundDelay:                6,
				UnilateralRefundWithoutReceiverDelay: 7,
				SwapServerPubkey: senderPriv.PubKey().
					SerializeCompressed(),
			}
			session := &ReceiveSession{
				client: &SwapClient{
					daemon: &testDaemonConn{},
					log:    btclog.Disabled,
				},
				amountSat:         btcutil.Amount(500),
				attachedCreditSat: testCase.attachedCreditSat,
				expectedVHTLCSat:  testCase.expectedVHTLCSat,
				state:             ReceiveStateInvoiceCreated,
				PaymentHash:       hash,
				clientPubKey:      receiverPriv.PubKey(),
				operatorPubKey:    operatorPriv.PubKey(),
			}

			err = session.acceptInArkHtlcEvent(
				t.Context(), &InArkHtlcEvent{
					PaymentHash:  hash,
					AmountSat:    500,
					SenderPubkey: senderPriv.PubKey(),
					VHTLCConfig:  cfg,
				}, 0,
			)
			require.ErrorContains(t, err, testCase.wantReason)
			require.Equal(
				t, ReceiveStateFailed, session.State(),
			)

			// The session must not have committed to the in-ark
			// rail on the way down.
			require.NotEqual(
				t, SettlementTypeInArk, session.settlementType,
			)
		})
	}
}

// TestReceiveSessionSkipsServerAckForSameArkHTLCEvent verifies the server ACK
// is only sent for Lightning-backed out-swaps. Same-Ark receives use the same
// durable mailbox cursor machinery, but the swap server does not fund those
// vHTLCs and must not receive an out-swap funding ACK.
func TestReceiveSessionSkipsServerAckForSameArkHTLCEvent(t *testing.T) {
	t.Parallel()

	clientPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	senderPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	creator := &testInvoiceCreator{
		invoice: &invoices.Invoice{
			PaymentRequest: []byte("lnrtest1swap"),
		},
	}
	serverPubKey := senderPriv.PubKey().SerializeCompressed()
	serverConn := &testSwapServerConn{
		hint: &RouteHint{
			NodeID:          serverPubKey,
			ChannelID:       99,
			FeeBaseMsat:     1,
			FeePropPpm:      2,
			CltvExpiryDelta: 40,
		},
		cfg: &VHTLCConfig{
			RefundLocktime:                       300,
			UnilateralClaimDelay:                 12,
			UnilateralRefundDelay:                24,
			UnilateralRefundWithoutReceiverDelay: 36,
			SwapServerPubkey:                     serverPubKey,
		},
	}

	daemonConn := &testDaemonConn{
		identityKey: clientPriv.PubKey(),
		operatorKey: operatorPriv.PubKey(),
		blockHeight: 100,
	}

	client := NewSwapClient(serverConn, daemonConn, nil, creator)
	useTestOnionDecoder(client, 42_000)

	session, err := client.StartReceiveViaLightning(
		t.Context(), btcutil.Amount(42_000),
	)
	require.NoError(t, err)

	ackCalls := 0
	client.outEvents = &testIncomingEventReceiver{
		notification: &IncomingVHTLCNotification{
			InArk: &InArkHtlcEvent{
				PaymentHash:  session.PaymentHash,
				AmountSat:    42_000,
				SenderPubkey: senderPriv.PubKey(),
				VHTLCConfig:  *serverConn.cfg,
			},
			AckCursor: 23,
			Ack: func(context.Context) error {
				ackCalls++

				return nil
			},
		},
	}

	err = session.waitForHTLCEvent(t.Context())
	require.NoError(t, err)
	require.Equal(t, ReceiveStateHTLCEventAccepted, session.State())
	require.Equal(t, SettlementTypeInArk, session.settlementType)
	require.Equal(t, 1, ackCalls)
	require.Zero(t, serverConn.serverAckCalls)
	require.Zero(t, session.pendingHTLCAckCursor)
}

// TestReceiveSessionAcksServerForCreditAssistedOutSwap verifies a
// credit-assisted receive still follows the server-funded out-swap ACK path.
func TestReceiveSessionAcksServerForCreditAssistedOutSwap(t *testing.T) {
	t.Parallel()

	clientPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	serverPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	preimage := lntypes.Preimage{0x7, 0x8, 0x9}
	hash := preimage.Hash()
	serverConn := &testSwapServerConn{}
	daemonConn := &testDaemonConn{}
	client := NewSwapClient(serverConn, daemonConn, nil, nil)
	useTestOnionDecoder(client, 300)

	cfg := VHTLCConfig{}
	cfg.RefundLocktime = 300
	cfg.UnilateralClaimDelay = 12
	cfg.UnilateralRefundDelay = 24
	cfg.UnilateralRefundWithoutReceiverDelay = 36
	cfg.SwapServerPubkey = serverPriv.PubKey().SerializeCompressed()

	ackCalls := 0
	client.outEvents = &testIncomingEventReceiver{
		notification: &IncomingVHTLCNotification{
			OutSwap: &OutSwapHtlcEvent{
				PaymentHash:        hash,
				AmountSat:          1_100,
				RequestedAmountSat: 300,
				AttachedCreditSat:  800,
				VHTLCConfig:        cfg,
			},
			AckCursor: 24,
			Ack: func(context.Context) error {
				ackCalls++

				return nil
			},
		},
	}

	session := &ReceiveSession{
		client:            client,
		amountSat:         300,
		expectedVHTLCSat:  1_100,
		attachedCreditSat: 800,
		settlementType:    SettlementTypeMixed,
		state:             ReceiveStateInvoiceCreated,
		PaymentHash:       hash,
		clientPubKey:      clientPriv.PubKey(),
		operatorPubKey:    operatorPriv.PubKey(),
	}

	err = session.waitForHTLCEvent(t.Context())
	require.NoError(t, err)
	require.Equal(t, ReceiveStateHTLCEventAccepted, session.State())
	require.Equal(t, 1, ackCalls)
	require.Equal(t, 1, serverConn.serverAckCalls)
	require.Equal(t, hash, serverConn.lastServerAckHash)
	require.True(
		t,
		serverConn.lastServerAckPubkey.IsEqual(
			clientPriv.PubKey(),
		),
	)
	require.NotNil(t, serverConn.lastServerAckSig)
	require.Equal(t, 1, daemonConn.ackSignCalls)
	require.Equal(t, hash, daemonConn.lastAckSignHash)
	require.Equal(t, uint64(1_100), daemonConn.lastAckSignAmount)
	require.Equal(t, session.vhtlcPkScript, daemonConn.lastAckSignScript)
	require.Zero(t, session.pendingHTLCAckCursor)
}

// TestReceiveSessionAcksServerForCreditAssistedInArk verifies the
// swap-server-funded in-ark leg does not take the direct p2p ACK bypass.
func TestReceiveSessionAcksServerForCreditAssistedInArk(t *testing.T) {
	t.Parallel()

	clientPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	serverPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	preimage := lntypes.Preimage{0x0a, 0x0b, 0x0c}
	hash := preimage.Hash()
	serverConn := &testSwapServerConn{}
	daemonConn := &testDaemonConn{}
	client := NewSwapClient(serverConn, daemonConn, nil, nil)

	cfg := VHTLCConfig{
		RefundLocktime:                       300,
		UnilateralClaimDelay:                 12,
		UnilateralRefundDelay:                24,
		UnilateralRefundWithoutReceiverDelay: 36,
		SwapServerPubkey: serverPriv.PubKey().
			SerializeCompressed(),
	}

	ackCalls := 0
	client.outEvents = &testIncomingEventReceiver{
		notification: &IncomingVHTLCNotification{
			InArk: &InArkHtlcEvent{
				PaymentHash:        hash,
				AmountSat:          1_100,
				RequestedAmountSat: 300,
				AttachedCreditSat:  800,
				SenderPubkey:       serverPriv.PubKey(),
				VHTLCConfig:        cfg,
			},
			AckCursor: 25,
			Ack: func(context.Context) error {
				ackCalls++

				return nil
			},
		},
	}

	session := &ReceiveSession{
		client:            client,
		amountSat:         300,
		expectedVHTLCSat:  1_100,
		attachedCreditSat: 800,
		state:             ReceiveStateInvoiceCreated,
		PaymentHash:       hash,
		clientPubKey:      clientPriv.PubKey(),
		operatorPubKey:    operatorPriv.PubKey(),
	}

	err = session.waitForHTLCEvent(t.Context())
	require.NoError(t, err)
	require.Equal(t, ReceiveStateHTLCEventAccepted, session.State())
	require.Equal(t, SettlementTypeInArk, session.settlementType)
	require.Equal(t, 1, ackCalls)
	require.Equal(t, 1, serverConn.serverAckCalls)
	require.Equal(t, hash, serverConn.lastServerAckHash)
	require.True(
		t,
		serverConn.lastServerAckPubkey.IsEqual(
			clientPriv.PubKey(),
		),
	)
	require.NotNil(t, serverConn.lastServerAckSig)
	require.Equal(t, 1, daemonConn.ackSignCalls)
	require.Equal(t, hash, daemonConn.lastAckSignHash)
	require.Equal(t, uint64(1_100), daemonConn.lastAckSignAmount)
	require.Equal(t, session.vhtlcPkScript, daemonConn.lastAckSignScript)
	require.Zero(t, session.pendingHTLCAckCursor)
}

// TestReceiveSessionHandlesOutSwapForfeitSignatureRequest verifies the
// receive side signs a mailbox forfeit-signature request locally, submits the
// signature to the swap server, then acknowledges the mailbox event.
func TestReceiveSessionHandlesOutSwapForfeitSignatureRequest(t *testing.T) {
	t.Parallel()

	paymentHash := lntypes.Hash{0x01, 0x02, 0x03}
	payload := testReceiveForfeitSignaturePayload(t, paymentHash)
	daemonConn := &testDaemonConn{
		signForfeitResp: &waverpc.SignVTXOForfeitResponse{
			Pubkey:    []byte("participant-pubkey"),
			Signature: []byte("participant-signature"),
		},
	}
	serverConn := &testSwapServerConn{}
	session := &ReceiveSession{
		client: NewSwapClient(serverConn, daemonConn, nil, nil),
		state:  ReceiveStateVHTLCFunded,

		PaymentHash:         paymentHash,
		vhtlcOutpoint:       payload.VHTLCOutpoint,
		vhtlcAmount:         payload.VHTLCAmountSat,
		vhtlcPkScript:       payload.VHTLCPkScript,
		vhtlcPolicyTemplate: payload.VHTLCPolicyTemplate,
	}
	publishTestReceiveForfeitBinding(t, session)

	acked := false
	responder := testReceiveForfeitResponder(t, session)
	err := responder.handleOutSwapForfeitSignatureRequest(
		t.Context(), &OutSwapForfeitSignatureNotification{
			Payload: payload,
			Ack: func(context.Context) error {
				acked = true

				return nil
			},
		},
	)
	require.NoError(t, err)

	require.Equal(t, 1, daemonConn.signForfeitCalls)
	require.Equal(
		t, payload.VHTLCOutpoint,
		daemonConn.lastSignForfeit.GetVtxoOutpoint(),
	)
	require.Equal(
		t, payload.VHTLCAmountSat,
		daemonConn.lastSignForfeit.GetVtxoAmountSat(),
	)
	require.Equal(
		t, payload.ForfeitSpendPath,
		daemonConn.lastSignForfeit.GetSpendPath(),
	)
	require.Equal(
		t, payload.UnsignedForfeitTx,
		daemonConn.lastSignForfeit.GetUnsignedForfeitTx(),
	)

	require.Equal(t, 1, serverConn.submitForfeitCalls)
	require.Same(t, payload, serverConn.lastSubmitForfeitPayload)
	require.Equal(
		t, []byte("participant-pubkey"),
		serverConn.lastSubmitForfeitSig.PubKey,
	)
	require.Equal(
		t, []byte("participant-signature"),
		serverConn.lastSubmitForfeitSig.Signature,
	)
	require.True(t, acked)
}

// TestReceiveSessionKeepsOutSwapForfeitRequestUnackedOnSubmitFailure verifies
// retry safety: if the server submission fails, the mailbox event is left
// unacknowledged so the receiver can retry it.
func TestReceiveSessionKeepsOutSwapForfeitRequestUnackedOnSubmitFailure(
	t *testing.T) {

	t.Parallel()

	paymentHash := lntypes.Hash{0x04, 0x05, 0x06}
	payload := testReceiveForfeitSignaturePayload(t, paymentHash)
	daemonConn := &testDaemonConn{
		signForfeitResp: &waverpc.SignVTXOForfeitResponse{
			Pubkey:    []byte("participant-pubkey"),
			Signature: []byte("participant-signature"),
		},
	}
	serverConn := &testSwapServerConn{
		submitForfeitErr: errors.New("submit unavailable"),
	}
	session := &ReceiveSession{
		client: NewSwapClient(serverConn, daemonConn, nil, nil),
		state:  ReceiveStateVHTLCFunded,

		PaymentHash:         paymentHash,
		vhtlcOutpoint:       payload.VHTLCOutpoint,
		vhtlcAmount:         payload.VHTLCAmountSat,
		vhtlcPkScript:       payload.VHTLCPkScript,
		vhtlcPolicyTemplate: payload.VHTLCPolicyTemplate,
	}
	publishTestReceiveForfeitBinding(t, session)

	acked := false
	responder := testReceiveForfeitResponder(t, session)
	err := responder.handleOutSwapForfeitSignatureRequest(
		t.Context(), &OutSwapForfeitSignatureNotification{
			Payload: payload,
			Ack: func(context.Context) error {
				acked = true

				return nil
			},
		},
	)
	require.ErrorContains(t, err, "submit out-swap forfeit signature")
	require.Equal(t, 1, daemonConn.signForfeitCalls)
	require.Equal(t, 1, serverConn.submitForfeitCalls)
	require.False(t, acked)
}

// TestReceiveSessionResubmitsOutSwapForfeitSignatureAfterAckFailure verifies a
// successful server submission is retried when the following mailbox ACK
// fails. The daemon may produce different valid Schnorr bytes on redelivery,
// so the SDK must submit the newly signed response before ACKing again.
func TestReceiveSessionResubmitsOutSwapForfeitSignatureAfterAckFailure(
	t *testing.T) {

	t.Parallel()

	paymentHash := lntypes.Hash{0x05, 0x06, 0x07}
	payload := testReceiveForfeitSignaturePayload(t, paymentHash)
	daemonConn := &testDaemonConn{
		signForfeitResps: []*waverpc.SignVTXOForfeitResponse{
			{
				Pubkey:    []byte("participant-pubkey"),
				Signature: []byte("first-valid-signature"),
			},
			{
				Pubkey:    []byte("participant-pubkey"),
				Signature: []byte("second-valid-signature"),
			},
		},
	}
	serverConn := &testSwapServerConn{}
	session := &ReceiveSession{
		client: NewSwapClient(serverConn, daemonConn, nil, nil),
		state:  ReceiveStateVHTLCFunded,

		PaymentHash:         paymentHash,
		vhtlcOutpoint:       payload.VHTLCOutpoint,
		vhtlcAmount:         payload.VHTLCAmountSat,
		vhtlcPkScript:       payload.VHTLCPkScript,
		vhtlcPolicyTemplate: payload.VHTLCPolicyTemplate,
	}
	publishTestReceiveForfeitBinding(t, session)

	ackFailure := errors.New("ack unavailable")
	ackErrs := []error{ackFailure, nil}
	ackCalls := 0
	notification := &OutSwapForfeitSignatureNotification{
		Payload: payload,
		Ack: func(context.Context) error {
			ackCalls++
			err := ackErrs[0]
			ackErrs = ackErrs[1:]

			return err
		},
	}
	responder := testReceiveForfeitResponder(t, session)

	err := responder.handleOutSwapForfeitSignatureRequest(
		t.Context(), notification,
	)
	require.ErrorIs(t, err, ackFailure)
	require.Equal(t, 1, daemonConn.signForfeitCalls)
	require.Equal(t, 1, serverConn.submitForfeitCalls)
	require.Equal(t, 1, ackCalls)
	require.Equal(
		t, []byte("first-valid-signature"),
		serverConn.lastSubmitForfeitSig.Signature,
	)

	err = responder.handleOutSwapForfeitSignatureRequest(
		t.Context(), notification,
	)
	require.NoError(t, err)
	require.Equal(t, 2, daemonConn.signForfeitCalls)
	require.Equal(t, 2, serverConn.submitForfeitCalls)
	require.Equal(t, 2, ackCalls)
	require.Equal(
		t, []byte("second-valid-signature"),
		serverConn.lastSubmitForfeitSig.Signature,
	)
}

// TestReceiveSessionRejectsUnboundOutSwapForfeitSignatureRequest verifies a
// receive signs only after funding is authoritative and every vHTLC identity
// field is bound to the funded session.
func TestReceiveSessionRejectsUnboundOutSwapForfeitSignatureRequest(
	t *testing.T) {

	t.Parallel()

	paymentHash := lntypes.Hash{0x07, 0x08, 0x09}
	payload := testReceiveForfeitSignaturePayload(t, paymentHash)

	tests := []struct {
		name   string
		mutate func(*ReceiveSession, *ForfeitSignaturePayload)
	}{
		{
			name: "funding not authoritative",
			mutate: func(session *ReceiveSession,
				_ *ForfeitSignaturePayload) {

				session.state = ReceiveStateHTLCEventAccepted
			},
		},
		{
			name: "missing funded outpoint",
			mutate: func(session *ReceiveSession,
				_ *ForfeitSignaturePayload) {

				session.vhtlcOutpoint = ""
			},
		},
		{
			name: "missing funded amount",
			mutate: func(session *ReceiveSession,
				_ *ForfeitSignaturePayload) {

				session.vhtlcAmount = 0
			},
		},
		{
			name: "missing funded script",
			mutate: func(session *ReceiveSession,
				_ *ForfeitSignaturePayload) {

				session.vhtlcPkScript = nil
			},
		},
		{
			name: "missing funded policy",
			mutate: func(session *ReceiveSession,
				_ *ForfeitSignaturePayload) {

				session.vhtlcPolicyTemplate = nil
			},
		},
		{
			name: "outpoint mismatch",
			mutate: func(_ *ReceiveSession,
				payload *ForfeitSignaturePayload) {

				payload.VHTLCOutpoint = "different:0"
			},
		},
		{
			name: "amount mismatch",
			mutate: func(_ *ReceiveSession,
				payload *ForfeitSignaturePayload) {

				payload.VHTLCAmountSat++
			},
		},
		{
			name: "script mismatch",
			mutate: func(_ *ReceiveSession,
				payload *ForfeitSignaturePayload) {

				payload.VHTLCPkScript = []byte{
					0x51,
				}
			},
		},
		{
			name: "policy mismatch",
			mutate: func(_ *ReceiveSession,
				payload *ForfeitSignaturePayload) {

				payload.VHTLCPolicyTemplate = []byte{
					0x01,
				}
			},
		},
		{
			name: "template hash mismatch",
			mutate: func(session *ReceiveSession,
				payload *ForfeitSignaturePayload) {

				differentHash := lntypes.Hash{
					0xaa,
					0xbb,
					0xcc,
				}
				session.PaymentHash = differentHash
				payload.PaymentHash = differentHash
			},
		},
		{
			name: "malformed bound policy",
			mutate: func(session *ReceiveSession,
				payload *ForfeitSignaturePayload) {

				malformed := []byte{
					0x01,
				}
				session.vhtlcPolicyTemplate = malformed
				payload.VHTLCPolicyTemplate = malformed
			},
		},
	}

	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			testPayload := *payload
			signForfeitResp := &waverpc.SignVTXOForfeitResponse{
				Pubkey: []byte("participant-pubkey"),
				Signature: []byte(
					"participant-signature",
				),
			}
			daemonConn := &testDaemonConn{
				signForfeitResp: signForfeitResp,
			}
			serverConn := &testSwapServerConn{}
			policyTemplate := payload.VHTLCPolicyTemplate
			session := &ReceiveSession{
				client: NewSwapClient(
					serverConn, daemonConn, nil, nil,
				),
				state:               ReceiveStateVHTLCFunded,
				PaymentHash:         paymentHash,
				vhtlcOutpoint:       payload.VHTLCOutpoint,
				vhtlcAmount:         payload.VHTLCAmountSat,
				vhtlcPkScript:       payload.VHTLCPkScript,
				vhtlcPolicyTemplate: policyTemplate,
			}
			test.mutate(session, &testPayload)
			session.forfeitBindingGate =
				newReceiveForfeitBindingGate()
			session.publishReceiveForfeitBinding()

			acked := false
			notification := &OutSwapForfeitSignatureNotification{
				Payload: &testPayload,
				Ack: func(context.Context) error {
					acked = true

					return nil
				},
			}
			responder := testReceiveForfeitResponder(t, session)
			err := responder.handleOutSwapForfeitSignatureRequest(
				t.Context(), notification,
			)
			require.Error(t, err)
			require.Zero(t, daemonConn.signForfeitCalls)
			require.Zero(t, serverConn.submitForfeitCalls)
			require.False(t, acked)
		})
	}
}

// TestReceiveForfeitBindingWaitsForPersistence verifies a funding snapshot is
// not visible to the mailbox responder when its store write fails. The same
// request succeeds after a later durable transition publishes the binding.
func TestReceiveForfeitBindingWaitsForPersistence(t *testing.T) {
	t.Parallel()

	paymentHash := lntypes.Hash{0x10, 0x11, 0x12}
	payload := testReceiveForfeitSignaturePayload(t, paymentHash)
	serverConn := &testSwapServerConn{}
	daemonConn := &testDaemonConn{
		signForfeitResp: &waverpc.SignVTXOForfeitResponse{
			Pubkey:    []byte("participant-pubkey"),
			Signature: []byte("participant-signature"),
		},
	}
	client := NewSwapClientWithStore(
		serverConn, daemonConn, nil, nil, newTestSwapStore(t),
	)
	clientPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	session := &ReceiveSession{
		client:              client,
		state:               ReceiveStateHTLCEventAccepted,
		PaymentHash:         paymentHash,
		clientPubKey:        clientPriv.PubKey(),
		operatorPubKey:      operatorPriv.PubKey(),
		vhtlcPkScript:       bytes.Clone(payload.VHTLCPkScript),
		vhtlcPolicyTemplate: bytes.Clone(payload.VHTLCPolicyTemplate),
		forfeitBindingGate:  newReceiveForfeitBindingGate(),
		payerFeeMsat:        math.MaxInt64 + 1,
	}
	responder := testReceiveForfeitResponder(t, session)

	mutationEntered := make(chan struct{})
	continueMutation := make(chan struct{})
	mutationResult := make(chan error, 1)
	go func() {
		mutationResult <- session.mutateAndPersist(
			t.Context(), func() error {
				session.vhtlcOutpoint = payload.VHTLCOutpoint
				session.vhtlcAmount = payload.VHTLCAmountSat
				if err := session.transition(
					receiveEventVHTLCFunded,
				); err != nil {
					return err
				}

				close(mutationEntered)
				<-continueMutation

				return nil
			},
		)
	}()
	<-mutationEntered

	acked := false
	notification := &OutSwapForfeitSignatureNotification{
		Payload: payload,
		Ack: func(context.Context) error {
			acked = true

			return nil
		},
	}
	err = responder.handleOutSwapForfeitSignatureRequest(
		t.Context(), notification,
	)
	require.ErrorContains(t, err, "not authoritative")
	require.Zero(t, daemonConn.signForfeitCalls)
	require.Zero(t, serverConn.submitForfeitCalls)
	require.False(t, acked)
	close(continueMutation)
	err = <-mutationResult
	require.ErrorContains(t, err, "overflows int64")
	require.Equal(t, ReceiveStateHTLCEventAccepted, session.state)

	session.payerFeeMsat = 0
	err = session.mutateAndPersist(t.Context(), func() error {
		session.vhtlcOutpoint = payload.VHTLCOutpoint
		session.vhtlcAmount = payload.VHTLCAmountSat

		return session.transition(receiveEventVHTLCFunded)
	})
	require.NoError(t, err)
	require.NoError(
		t,
		responder.handleOutSwapForfeitSignatureRequest(
			t.Context(), notification,
		),
	)
	require.EqualValues(t, 1, daemonConn.signForfeitCalls)
	require.EqualValues(t, 1, serverConn.submitForfeitCalls)
	require.True(t, acked)

	refreshedPayload := *payload
	refreshedPayload.VHTLCOutpoint = chainhash.Hash{
		0xcc,
	}.String() + ":1"
	refreshedPayload.VHTLCAmountSat++
	err = session.rememberReceiveFunding(
		t.Context(), refreshedPayload.VHTLCOutpoint,
		refreshedPayload.VHTLCAmountSat,
	)
	require.NoError(t, err)

	acked = false
	err = responder.handleOutSwapForfeitSignatureRequest(
		t.Context(), notification,
	)
	require.ErrorContains(t, err, "vHTLC outpoint mismatch")
	require.EqualValues(t, 1, daemonConn.signForfeitCalls)
	require.EqualValues(t, 1, serverConn.submitForfeitCalls)
	require.False(t, acked)

	notification.Payload = &refreshedPayload
	require.NoError(
		t,
		responder.handleOutSwapForfeitSignatureRequest(
			t.Context(), notification,
		),
	)
	require.EqualValues(t, 2, daemonConn.signForfeitCalls)
	require.EqualValues(t, 2, serverConn.submitForfeitCalls)
	require.True(t, acked)

	resumed, err := client.ResumeReceiveViaLightning(
		t.Context(), paymentHash,
	)
	require.NoError(t, err)
	resumedResponder := testReceiveForfeitResponder(t, resumed)
	require.NoError(
		t,
		resumedResponder.handleOutSwapForfeitSignatureRequest(
			t.Context(), notification,
		),
	)
	require.EqualValues(t, 3, daemonConn.signForfeitCalls)
	require.EqualValues(t, 3, serverConn.submitForfeitCalls)
}

// TestForfeitSignaturePayloadFromVTXORequest verifies the pay-side signer
// callback converts the vtxo manager's request into the exact swap-server
// payload shape, including the payment hash embedded in the vHTLC template.
func TestForfeitSignaturePayloadFromVTXORequest(t *testing.T) {
	t.Parallel()

	sender, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	receiver, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	operator, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	preimage := lntypes.Preimage{0x09, 0x08, 0x07}
	paymentHash := preimage.Hash()
	policy, err := arkscript.NewVHTLCPolicy(arkscript.VHTLCOpts{
		Sender:                               sender.PubKey(),
		Receiver:                             receiver.PubKey(),
		Server:                               operator.PubKey(),
		PreimageHash:                         paymentHash,
		RefundLocktime:                       300,
		UnilateralClaimDelay:                 10,
		UnilateralRefundDelay:                11,
		UnilateralRefundWithoutReceiverDelay: 12,
	})
	require.NoError(t, err)
	pkScript, err := policy.PkScript()
	require.NoError(t, err)
	template, err := policy.Template.Encode()
	require.NoError(t, err)
	spendPath, err := policy.RefundPath()
	require.NoError(t, err)
	encodedSpendPath, err := spendPath.Encode()
	require.NoError(t, err)

	vtxoHash := chainhash.Hash{0xaa}
	connectorHash := chainhash.Hash{0xbb}
	forfeitTx := wire.NewMsgTx(2)
	forfeitTx.AddTxIn(&wire.TxIn{
		PreviousOutPoint: wire.OutPoint{
			Hash:  vtxoHash,
			Index: 2,
		},
	})
	forfeitTx.AddTxOut(&wire.TxOut{
		Value:    40_000,
		PkScript: []byte{0x51},
	})
	serializedTx, err := serializeForfeitTx(forfeitTx)
	require.NoError(t, err)

	req := &vtxo.ForfeitParticipantSignRequest{
		VTXO: &vtxo.Descriptor{
			Outpoint: wire.OutPoint{
				Hash:  vtxoHash,
				Index: 2,
			},
			Amount:         42_000,
			PkScript:       pkScript,
			PolicyTemplate: template,
		},
		SpendPath: spendPath,
		ForfeitTx: forfeitTx,
		ConnectorOutpoint: wire.OutPoint{
			Hash:  connectorHash,
			Index: 1,
		},
		ConnectorAmount: 1_000,
		ConnectorPkScript: []byte{
			0x20,
			0x01,
		},
		ServerForfeitPkScript: []byte{
			0x20,
			0x02,
		},
	}

	payload, err := ForfeitSignaturePayloadFromVTXORequest(req)
	require.NoError(t, err)

	require.NotEmpty(t, payload.RequestID)
	require.Equal(t, paymentHash, payload.PaymentHash)
	require.Equal(t, req.VTXO.Outpoint.String(), payload.VHTLCOutpoint)
	require.Equal(t, int64(req.VTXO.Amount), payload.VHTLCAmountSat)
	require.Equal(t, pkScript, payload.VHTLCPkScript)
	require.Equal(t, template, payload.VHTLCPolicyTemplate)
	require.Equal(t, encodedSpendPath, payload.ForfeitSpendPath)
	require.Equal(t, serializedTx, payload.UnsignedForfeitTx)
	require.Equal(
		t, req.ConnectorOutpoint.String(), payload.ConnectorOutpoint,
	)
	require.Equal(t, req.ConnectorAmount, payload.ConnectorAmountSat)
	require.Equal(t, req.ConnectorPkScript, payload.ConnectorPkScript)
	require.Equal(
		t, req.ServerForfeitPkScript, payload.ServerForfeitPkScript,
	)

	payloadAgain, err := ForfeitSignaturePayloadFromVTXORequest(req)
	require.NoError(t, err)
	require.Equal(t, payload.RequestID, payloadAgain.RequestID)
}

// testReceiveForfeitSignaturePayload builds a complete request bound to the
// supplied receive payment hash.
func testReceiveForfeitSignaturePayload(t *testing.T,
	paymentHash lntypes.Hash) *ForfeitSignaturePayload {

	t.Helper()

	sender, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	receiver, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	operator, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	policy, err := arkscript.NewVHTLCPolicy(arkscript.VHTLCOpts{
		Sender:                               sender.PubKey(),
		Receiver:                             receiver.PubKey(),
		Server:                               operator.PubKey(),
		PreimageHash:                         paymentHash,
		RefundLocktime:                       300,
		UnilateralClaimDelay:                 10,
		UnilateralRefundDelay:                11,
		UnilateralRefundWithoutReceiverDelay: 12,
	})
	require.NoError(t, err)
	template, err := policy.Template.Encode()
	require.NoError(t, err)
	pkScript, err := policy.PkScript()
	require.NoError(t, err)

	return &ForfeitSignaturePayload{
		RequestID:   []byte("request-id"),
		PaymentHash: paymentHash,
		VHTLCOutpoint: chainhash.Hash{
			0xaa,
		}.String() + ":0",
		VHTLCAmountSat:      42_000,
		VHTLCPkScript:       pkScript,
		VHTLCPolicyTemplate: template,
		ForfeitSpendPath: []byte{
			0x03,
			0x04,
		},
		UnsignedForfeitTx: []byte{
			0x05,
			0x06,
		},
		ConnectorOutpoint: chainhash.Hash{
			0xbb,
		}.String() + ":1",
		ConnectorAmountSat: 1_000,
		ConnectorPkScript: []byte{
			0x07,
			0x08,
		},
		ServerForfeitPkScript: []byte{
			0x09,
			0x0a,
		},
	}
}

// publishTestReceiveForfeitBinding marks a hand-built test session as if its
// complete funding snapshot had crossed the persistence boundary.
func publishTestReceiveForfeitBinding(t *testing.T, session *ReceiveSession) {
	t.Helper()

	session.forfeitBindingGate = newReceiveForfeitBindingGate()
	session.publishReceiveForfeitBinding()
	_, err := session.forfeitBindingGate.load()
	require.NoError(t, err)
}

// testReceiveForfeitResponder captures the dependencies that the production
// mailbox goroutine captures before the mutable session state machine runs.
func testReceiveForfeitResponder(t *testing.T,
	session *ReceiveSession) *receiveForfeitResponder {

	t.Helper()
	require.NotNil(t, session)
	require.NotNil(t, session.client)
	require.NotNil(t, session.forfeitBindingGate)

	return &receiveForfeitResponder{
		client:      session.client,
		bindingGate: session.forfeitBindingGate,
	}
}

type testSwapServerConn struct {
	hint               *RouteHint
	hintPaths          [][]*RouteHint
	payerFeeMsat       uint64
	requestedAmountSat uint64
	attachedCreditSat  uint64
	vhtlcAmountSat     uint64
	cfg                *VHTLCConfig
	htlcAmountSat      uint64
	waitErr            error
	ackErr             error
	ackErrs            []error
	serverAckErr       error
	serverAckErrs      []error
	ackCursor          uint64
	waitCalls          int
	ackCalls           int
	serverAckCalls     int
	lastAckCursor      uint64

	lastVhtlcPubkey     *btcec.PublicKey
	lastAmountSat       btcutil.Amount
	lastServerAckHash   lntypes.Hash
	lastServerAckPubkey *btcec.PublicKey
	lastServerAckSig    *schnorr.Signature

	lastSupportsInArkCredit bool

	submitForfeitErr         error
	submitForfeitCalls       int
	lastSubmitForfeitPayload *ForfeitSignaturePayload
	lastSubmitForfeitSig     *ForfeitParticipantSignature

	recoverableRows      []*swaprpc.RecoverableSwap
	recoverableErr       error
	lastOwnerProof       *swaprpc.SwapOwnerProof
	lastRecoveryParams   []byte
	lastRecoverableProof *swaprpc.SwapOwnerProof
}

// GetInfo makes the test peer available for explicit channel invoices.
func (s *testSwapServerConn) GetInfo(context.Context) (*swaprpc.GetInfoResponse,
	error) {

	return &swaprpc.GetInfoResponse{ArkChannelsEnabled: true}, nil
}

type testArkChannelPaymentBridge struct {
	onRegister       func()
	preparePreimage  lntypes.Preimage
	prepareAmount    btcutil.Amount
	prepareErr       error
	registerHash     lntypes.Hash
	registerAmount   btcutil.Amount
	registerSCID     uint64
	registerCLTV     uint32
	registerErr      error
	waitChannelID    arkchannel.ID
	waitErr          error
	wait             <-chan struct{}
	settlePreimage   lntypes.Preimage
	settleCalls      int
	settleErr        error
	cancelHash       lntypes.Hash
	cancelReason     string
	cancelCalls      int
	cancelErr        error
	cancelContextErr error
}

func (b *testArkChannelPaymentBridge) PrepareIncomingPayment(_ context.Context,
	preimage lntypes.Preimage, amount btcutil.Amount) error {

	b.preparePreimage = preimage
	b.prepareAmount = amount

	return b.prepareErr
}

func (b *testArkChannelPaymentBridge) RegisterIncomingPayment(_ context.Context,
	hash lntypes.Hash, amount btcutil.Amount, scid uint64) (arkchannel.ID,
	uint32, error) {

	b.registerHash = hash
	b.registerAmount = amount
	b.registerSCID = scid
	if b.onRegister != nil {
		b.onRegister()
	}

	delta := b.registerCLTV
	if delta == 0 {
		delta = 616
	}

	id := b.waitChannelID
	if id == (arkchannel.ID{}) {
		id = arkchannel.ID{1}
	}

	return id, delta, b.registerErr
}

func (b *testArkChannelPaymentBridge) WaitIncomingPayment(ctx context.Context,
	_ lntypes.Hash) (arkchannel.ID, error) {

	if b.wait != nil {
		select {
		case <-ctx.Done():
			return arkchannel.ID{}, ctx.Err()

		case <-b.wait:
		}
	}

	return b.waitChannelID, b.waitErr
}

// SettleIncomingPayment records the selected channel result in tests.
func (b *testArkChannelPaymentBridge) SettleIncomingPayment(_ context.Context,
	preimage lntypes.Preimage) error {

	b.settleCalls++
	b.settlePreimage = preimage

	return b.settleErr
}

// CancelIncomingPayment records release of the unused channel rail in tests.
func (b *testArkChannelPaymentBridge) CancelIncomingPayment(ctx context.Context,
	hash lntypes.Hash, reason string) error {

	b.cancelCalls++
	b.cancelHash = hash
	b.cancelReason = reason
	b.cancelContextErr = ctx.Err()

	return b.cancelErr
}

type testIncomingEventReceiver struct {
	notification *IncomingVHTLCNotification
}

type blockingOutSwapEventReceiver struct{}

// WaitOutSwapHtlc blocks until its caller cancels the receive wait.
func (r *blockingOutSwapEventReceiver) WaitOutSwapHtlc(ctx context.Context,
	_ lntypes.Hash, _ *btcec.PublicKey) (*OutSwapHtlcNotification, error) {

	<-ctx.Done()

	return nil, ctx.Err()
}

// AckOutSwapHtlc rejects an acknowledgment because this receiver never
// delivers an event.
func (r *blockingOutSwapEventReceiver) AckOutSwapHtlc(_ context.Context,
	_ lntypes.Hash, _ *btcec.PublicKey, _ uint64) error {

	return fmt.Errorf("unexpected out-swap ack")
}

// WaitOutSwapHtlc is unused when the incoming vHTLC path is available.
func (r *testIncomingEventReceiver) WaitOutSwapHtlc(context.Context,
	lntypes.Hash, *btcec.PublicKey) (*OutSwapHtlcNotification, error) {

	return nil, fmt.Errorf("unexpected out-swap wait")
}

// AckOutSwapHtlc is unused when the incoming vHTLC path is available.
func (r *testIncomingEventReceiver) AckOutSwapHtlc(context.Context,
	lntypes.Hash, *btcec.PublicKey, uint64) error {

	return fmt.Errorf("unexpected out-swap ack")
}

// WaitIncomingVHTLC returns the configured incoming vHTLC notification.
func (r *testIncomingEventReceiver) WaitIncomingVHTLC(context.Context,
	lntypes.Hash, *btcec.PublicKey) (*IncomingVHTLCNotification, error) {

	return r.notification, nil
}

// RequestChannelID returns the preconfigured out-swap route hint paths, or
// a single path wrapping the lone configured hint.
func (c *testSwapServerConn) RequestChannelID(_ context.Context,
	vhtlcPubkey *btcec.PublicKey, _ lntypes.Hash, amountSat btcutil.Amount,
	_ uint32, supportsInArkCredit bool, ownerProof *swaprpc.SwapOwnerProof,
	preimageRecoveryParams []byte) (*OutSwapQuote, error) {

	c.lastVhtlcPubkey = vhtlcPubkey
	c.lastAmountSat = amountSat
	c.lastSupportsInArkCredit = supportsInArkCredit
	c.lastOwnerProof = ownerProof
	c.lastRecoveryParams = append([]byte(nil), preimageRecoveryParams...)

	hintPaths := c.hintPaths
	if hintPaths == nil {
		hintPaths = [][]*RouteHint{{
			c.hint,
		}}
	}

	return &OutSwapQuote{
		RouteHintPaths:     hintPaths,
		ReceiveAmountSat:   amountSat,
		PayerFeeMsat:       c.payerFeeMsat,
		RequestedAmountSat: c.requestedAmountSat,
		AttachedCreditSat:  c.attachedCreditSat,
		VHTLCAmountSat:     c.vhtlcAmountSat,
	}, nil
}

// WaitOutSwapHtlc returns the preconfigured out-swap HTLC event.
func (c *testSwapServerConn) WaitOutSwapHtlc(_ context.Context,
	hash lntypes.Hash, _ *btcec.PublicKey) (*OutSwapHtlcNotification,
	error) {

	c.waitCalls++
	if c.waitErr != nil {
		return nil, c.waitErr
	}

	amountSat := c.htlcAmountSat
	if amountSat == 0 {
		amountSat = 42_000
	}
	ackCursor := c.ackCursor
	if ackCursor == 0 {
		ackCursor = 8
	}

	return &OutSwapHtlcNotification{
		Event: &OutSwapHtlcEvent{
			PaymentHash: hash,
			AmountSat:   int64(amountSat),
			VHTLCConfig: *c.cfg,
		},
		AckCursor: ackCursor,
		Ack: func(ctx context.Context) error {
			return c.AckOutSwapHtlc(
				ctx, hash, nil, ackCursor,
			)
		},
	}, nil
}

// AckOutSwapHtlc records the preconfigured out-swap HTLC ack request.
func (c *testSwapServerConn) AckOutSwapHtlc(_ context.Context, _ lntypes.Hash,
	_ *btcec.PublicKey, cursor uint64) error {

	c.ackCalls++
	c.lastAckCursor = cursor
	if len(c.ackErrs) > 0 {
		err := c.ackErrs[0]
		c.ackErrs = c.ackErrs[1:]

		return err
	}

	return c.ackErr
}

// AcknowledgeOutSwapHTLC records the server-side durable acceptance ACK.
func (c *testSwapServerConn) AcknowledgeOutSwapHTLC(_ context.Context,
	paymentHash lntypes.Hash, vhtlcPubkey *btcec.PublicKey,
	ackSignature *schnorr.Signature) error {

	c.serverAckCalls++
	c.lastServerAckHash = paymentHash
	c.lastServerAckPubkey = vhtlcPubkey
	c.lastServerAckSig = ackSignature
	if len(c.serverAckErrs) > 0 {
		err := c.serverAckErrs[0]
		c.serverAckErrs = c.serverAckErrs[1:]

		return err
	}

	return c.serverAckErr
}

// CreateInSwap is unused in these tests.
func (c *testSwapServerConn) CreateInSwap(context.Context, string, uint64,
	*btcec.PublicKey, *swaprpc.SwapOwnerProof) (*InSwapConfig, error) {

	return nil, nil
}

// ListRecoverableSwaps returns the configured recoverable swap rows.
func (c *testSwapServerConn) ListRecoverableSwaps(_ context.Context,
	proof *swaprpc.SwapOwnerProof) ([]*swaprpc.RecoverableSwap, error) {

	c.lastRecoverableProof = proof
	if c.recoverableErr != nil {
		return nil, c.recoverableErr
	}

	return append(
		[]*swaprpc.RecoverableSwap(nil), c.recoverableRows...,
	), nil
}

// QuoteInSwap is unused in these tests.
func (c *testSwapServerConn) QuoteInSwap(context.Context, string, uint64) (
	*InSwapQuote, error) {

	return nil, nil
}

// AuthorizeInSwapRefund is unused in these tests.
func (c *testSwapServerConn) AuthorizeInSwapRefund(context.Context,
	lntypes.Hash, string, int64, []byte, []byte, []byte) (
	*InSwapRefundAuthorization, error) {

	return nil, fmt.Errorf("unexpected in-swap refund authorization")
}

// SignInSwapForfeit is unused in these tests.
func (c *testSwapServerConn) SignInSwapForfeit(context.Context,
	*ForfeitSignaturePayload) (*ForfeitParticipantSignature, error) {

	return nil, fmt.Errorf("unexpected in-swap forfeit signature request")
}

// SubmitOutSwapForfeitSignature records the submitted forfeit signature.
func (c *testSwapServerConn) SubmitOutSwapForfeitSignature(
	_ context.Context,
	payload *ForfeitSignaturePayload,
	sig *ForfeitParticipantSignature,
) error {

	c.submitForfeitCalls++
	c.lastSubmitForfeitPayload = payload
	c.lastSubmitForfeitSig = sig

	return c.submitForfeitErr
}

// Close closes the server connection.
func (c *testSwapServerConn) Close() error {
	return nil
}

// useTestOnionDecoder installs a deterministic final-hop onion decoder for
// unit tests that exercise receive lifecycle behavior with a fake server.
func useTestOnionDecoder(client *SwapClient, amount btcutil.Amount) {
	client.decodeOutSwapOnion = func(ReceiveAuthKey, lntypes.Hash, []byte) (
		*decodedOutSwapOnion, error) {

		msat := lnwire.NewMSatFromSatoshis(amount)

		return &decodedOutSwapOnion{
			amountToForward: msat,
			totalAmount:     msat,
			hasMPP:          true,
		}, nil
	}
}

// useMappedOnionDecoder installs a deterministic final-hop onion decoder that
// returns one payload per test onion blob.
func useMappedOnionDecoder(client *SwapClient,
	payloads map[string]*decodedOutSwapOnion) {

	client.decodeOutSwapOnion = func(_ ReceiveAuthKey, _ lntypes.Hash,
		onion []byte) (*decodedOutSwapOnion, error) {

		payload, ok := payloads[string(onion)]
		if !ok {
			return nil, fmt.Errorf("unexpected onion %x", onion)
		}

		return payload, nil
	}
}

// TestReceiveSessionAcceptsCreditAssistedOutSwapHTLC verifies the client checks
// the funded vHTLC against the server's planned invoice amount plus attached
// credits while the onion payload still commits to the invoice amount.
func TestReceiveSessionAcceptsCreditAssistedOutSwapHTLC(t *testing.T) {
	t.Parallel()

	clientPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	serverPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	preimage := lntypes.Preimage{0x1, 0x2, 0x3}
	hash := preimage.Hash()
	client := NewSwapClient(
		nil, &testDaemonConn{
			blockHeight: 100,
		},
		nil,
		nil,
	)
	useTestOnionDecoder(client, 300)

	session := &ReceiveSession{
		client:            client,
		amountSat:         300,
		expectedVHTLCSat:  1_100,
		attachedCreditSat: 800,
		settlementType:    SettlementTypeMixed,
		state:             ReceiveStateInvoiceCreated,
		PaymentHash:       hash,
		clientPubKey:      clientPriv.PubKey(),
		operatorPubKey:    operatorPriv.PubKey(),
	}
	cfg := VHTLCConfig{
		RefundLocktime:                       900,
		UnilateralClaimDelay:                 5,
		UnilateralRefundDelay:                6,
		UnilateralRefundWithoutReceiverDelay: 7,
		SwapServerPubkey: serverPriv.PubKey().
			SerializeCompressed(),
	}

	err = session.acceptOutSwapHtlcEvent(
		t.Context(), &OutSwapHtlcEvent{
			PaymentHash:        hash,
			AmountSat:          1_100,
			RequestedAmountSat: 300,
			AttachedCreditSat:  800,
			VHTLCConfig:        cfg,
		}, &daemonReceiveAuthKey{}, 0,
	)
	require.NoError(t, err)
	require.Equal(t, ReceiveStateHTLCEventAccepted, session.State())
	require.Equal(t, SettlementTypeMixed, session.settlementType)
}

// TestReceiveSessionRejectsUnsafeVHTLCClaimWindow verifies a receive refuses
// a server event whose refund path can mature before the receiver can expose
// and claim the vHTLC through its unilateral exit ancestry.
func TestReceiveSessionRejectsUnsafeVHTLCClaimWindow(t *testing.T) {
	t.Parallel()

	clientPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	serverPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	preimage := lntypes.Preimage{0x9, 0x8, 0x7}
	client := NewSwapClient(
		nil, &testDaemonConn{
			blockHeight: 100,
		},
		nil,
		nil,
	)
	useTestOnionDecoder(client, 42_000)

	session := &ReceiveSession{
		client:         client,
		amountSat:      42_000,
		state:          ReceiveStateInvoiceCreated,
		PaymentHash:    preimage.Hash(),
		clientPubKey:   clientPriv.PubKey(),
		operatorPubKey: operatorPriv.PubKey(),
	}
	cfg := VHTLCConfig{
		RefundLocktime:                       140,
		UnilateralClaimDelay:                 144,
		UnilateralRefundDelay:                144,
		UnilateralRefundWithoutReceiverDelay: 256,
		SwapServerPubkey: serverPriv.PubKey().
			SerializeCompressed(),
	}

	err = session.acceptOutSwapHtlcEvent(
		t.Context(), &OutSwapHtlcEvent{
			PaymentHash: preimage.Hash(),
			AmountSat:   42_000,
			VHTLCConfig: cfg,
		}, &daemonReceiveAuthKey{}, 0,
	)
	require.ErrorContains(t, err, "timing window is invalid")
	require.ErrorContains(t, err, "refund window 40")
	require.Equal(t, ReceiveStateFailed, session.State())
}

// TestReceiveSessionRetriesAdmissionHeightLookup verifies backend availability
// cannot be confused with a timing tuple that was evaluated and rejected.
func TestReceiveSessionRetriesAdmissionHeightLookup(t *testing.T) {
	t.Parallel()

	heightErr := errors.New("block height unavailable")
	session := &ReceiveSession{
		client: NewSwapClient(
			nil, &testDaemonConn{
				blockHeightErr: heightErr,
			}, nil, nil,
		),
		state: ReceiveStateInvoiceCreated,
	}

	err := session.validateReceiveClaimWindow(
		t.Context(), VHTLCConfig{},
	)
	err = session.failReceiveTimingAdmission(
		t.Context(),
		"vHTLC timing window is invalid", err,
	)

	var retryable *retryableActionError
	require.ErrorAs(t, err, &retryable)
	require.ErrorIs(t, err, heightErr)
	require.Equal(t, ReceiveStateInvoiceCreated, session.State())
}

// TestReceiveSessionUsesFullClaimWindowOnlyAtAdmission verifies an accepted
// receive keeps its full admission budget separate from the narrower
// cooperative-claim cutoff, without expiring a funded recovery obligation.
func TestReceiveSessionUsesFullClaimWindowOnlyAtAdmission(t *testing.T) {
	t.Parallel()

	newSession := func(t *testing.T, refundLocktime uint32) (
		*ReceiveSession, *testDaemonConn) {

		clientPriv, err := btcec.NewPrivateKey()
		require.NoError(t, err)

		operatorPriv, err := btcec.NewPrivateKey()
		require.NoError(t, err)

		serverPriv, err := btcec.NewPrivateKey()
		require.NoError(t, err)

		preimage := lntypes.Preimage{0x6, 0x5, 0x4}
		daemon := &testDaemonConn{blockHeight: 100}
		client := NewSwapClient(nil, daemon, nil, nil)
		useTestOnionDecoder(client, 42_000)

		session := &ReceiveSession{
			client:         client,
			amountSat:      42_000,
			state:          ReceiveStateInvoiceCreated,
			PaymentHash:    preimage.Hash(),
			clientPubKey:   clientPriv.PubKey(),
			operatorPubKey: operatorPriv.PubKey(),
		}
		cfg := VHTLCConfig{
			RefundLocktime:                       refundLocktime,
			UnilateralClaimDelay:                 144,
			UnilateralRefundDelay:                144,
			UnilateralRefundWithoutReceiverDelay: 256,
			SwapServerPubkey: serverPriv.PubKey().
				SerializeCompressed(),
		}
		err = session.acceptOutSwapHtlcEvent(
			t.Context(), &OutSwapHtlcEvent{
				PaymentHash: preimage.Hash(),
				AmountSat:   42_000,
				VHTLCConfig: cfg,
			}, &daemonReceiveAuthKey{}, 0,
		)
		require.NoError(t, err)

		return session, daemon
	}

	t.Run("cooperative window stays open", func(t *testing.T) {
		session, daemon := newSession(t, 329)
		heightErr := errors.New("block height unavailable")
		daemon.blockHeightErr = heightErr

		require.NoError(
			t,
			session.ensureReceiveFundingStillPossible(
				t.Context(),
			),
		)
		err := session.ensureReceiveClaimStillPossible(t.Context())
		var retryable *retryableActionError
		require.ErrorAs(t, err, &retryable)
		require.ErrorIs(t, err, heightErr)
		require.Equal(t, ReceiveStateHTLCEventAccepted, session.State())

		daemon.blockHeightErr = nil
		daemon.blockHeight = 101

		require.NoError(
			t,
			session.ensureReceiveFundingStillPossible(
				t.Context(),
			),
		)
		require.NoError(
			t,
			session.ensureReceiveClaimStillPossible(
				t.Context(),
			),
		)
		err = session.validateReceiveFunding(
			t.Context(), &VTXOInfo{
				Outpoint:  "funding:0",
				AmountSat: 42_000,
			},
		)
		require.NoError(t, err)

		daemon.blockHeight = 328
		err = session.ensureReceiveClaimStillPossible(t.Context())
		require.ErrorIs(t, err, errReceiveCooperativeDeadline)
		require.Equal(t, ReceiveStateHTLCEventAccepted, session.State())
	})
}

// TestReceiveSessionRejectsCreditAssistedFundingMismatch verifies a
// credit-assisted receive cannot be accepted if the event funds only the
// invoice amount instead of the invoice amount plus attached credits.
func TestReceiveSessionRejectsCreditAssistedFundingMismatch(t *testing.T) {
	t.Parallel()

	preimage := lntypes.Preimage{0x4, 0x5, 0x6}
	session := &ReceiveSession{
		client:            NewSwapClient(nil, nil, nil, nil),
		amountSat:         300,
		expectedVHTLCSat:  1_100,
		attachedCreditSat: 800,
		state:             ReceiveStateInvoiceCreated,
		PaymentHash:       preimage.Hash(),
	}

	err := session.acceptOutSwapHtlcEvent(
		t.Context(), &OutSwapHtlcEvent{
			PaymentHash:        preimage.Hash(),
			AmountSat:          300,
			RequestedAmountSat: 300,
			AttachedCreditSat:  800,
		}, &daemonReceiveAuthKey{}, 0,
	)
	require.ErrorContains(t, err, "expected vHTLC amount 1100")
	require.Equal(t, ReceiveStateFailed, session.State())
}

// TestReceiveSessionValidateOnionPayloadAcceptsMPPParts verifies the client
// accepts a complete multi-part payment set where each shard forwards less
// than the invoice amount but all shards commit to the same MPP total.
func TestReceiveSessionValidateOnionPayloadAcceptsMPPParts(t *testing.T) {
	t.Parallel()

	var paymentAddr [32]byte
	copy(paymentAddr[:], bytes.Repeat([]byte{7}, 32))

	client := &SwapClient{}
	useMappedOnionDecoder(client, map[string]*decodedOutSwapOnion{
		"a": {
			amountToForward: 21_000_000,
			totalAmount:     42_000_000,
			paymentAddr:     paymentAddr,
			hasMPP:          true,
		},
		"b": {
			amountToForward: 21_000_000,
			totalAmount:     42_000_000,
			paymentAddr:     paymentAddr,
			hasMPP:          true,
		},
	})

	session := &ReceiveSession{
		client:      client,
		amountSat:   42_000,
		paymentAddr: paymentAddr,
	}
	event := &OutSwapHtlcEvent{
		Parts: []OutSwapHtlcPart{{
			AmountMsat: 21_000_000,
			OnionBlob:  []byte("a"),
		}, {
			AmountMsat: 21_000_000,
			OnionBlob:  []byte("b"),
		}},
	}

	err := session.validateOnionPayload(event, &daemonReceiveAuthKey{})
	require.NoError(t, err)
}

// TestReceiveSessionValidateOnionPayloadKeepsLegacySinglePart verifies an
// event without explicit parts still validates the legacy single-onion field.
func TestReceiveSessionValidateOnionPayloadKeepsLegacySinglePart(t *testing.T) {
	t.Parallel()

	var paymentAddr [32]byte
	copy(paymentAddr[:], bytes.Repeat([]byte{8}, 32))

	client := &SwapClient{}
	useMappedOnionDecoder(client, map[string]*decodedOutSwapOnion{
		"legacy": {
			amountToForward: 42_000_000,
			totalAmount:     42_000_000,
			paymentAddr:     paymentAddr,
			hasMPP:          true,
		},
	})

	session := &ReceiveSession{
		client:      client,
		amountSat:   42_000,
		paymentAddr: paymentAddr,
	}
	event := &OutSwapHtlcEvent{
		OnionBlob: []byte("legacy"),
	}

	err := session.validateOnionPayload(event, &daemonReceiveAuthKey{})
	require.NoError(t, err)
}

// TestReceiveSessionValidateOnionPayloadRejectsLegacyUnderpay verifies a
// legacy single-onion event must still forward the full invoice amount on
// its own.
func TestReceiveSessionValidateOnionPayloadRejectsLegacyUnderpay(t *testing.T) {
	t.Parallel()

	var paymentAddr [32]byte
	copy(paymentAddr[:], bytes.Repeat([]byte{8}, 32))

	client := &SwapClient{}
	useMappedOnionDecoder(client, map[string]*decodedOutSwapOnion{
		"legacy": {
			amountToForward: 41_000_000,
			totalAmount:     42_000_000,
			paymentAddr:     paymentAddr,
			hasMPP:          true,
		},
	})

	session := &ReceiveSession{
		client:      client,
		amountSat:   42_000,
		paymentAddr: paymentAddr,
	}
	event := &OutSwapHtlcEvent{
		OnionBlob: []byte("legacy"),
	}

	err := session.validateOnionPayload(event, &daemonReceiveAuthKey{})
	require.ErrorContains(t, err, "does not match part amount")
}

// TestReceiveSessionValidateOnionPayloadRejectsBadMPPParts verifies malformed
// MPP sets are rejected before the receiver acknowledges the server event.
func TestReceiveSessionValidateOnionPayloadRejectsBadMPPParts(t *testing.T) {
	t.Parallel()

	var paymentAddr [32]byte
	copy(paymentAddr[:], bytes.Repeat([]byte{9}, 32))

	var otherAddr [32]byte
	copy(otherAddr[:], bytes.Repeat([]byte{10}, 32))

	tests := []struct {
		name     string
		payloads map[string]*decodedOutSwapOnion
		parts    []OutSwapHtlcPart
		wantErr  string
	}{{
		name: "payment address mismatch",
		payloads: map[string]*decodedOutSwapOnion{
			"a": {
				amountToForward: 42_000_000,
				totalAmount:     42_000_000,
				paymentAddr:     otherAddr,
				hasMPP:          true,
			},
		},
		parts: []OutSwapHtlcPart{{
			AmountMsat: 42_000_000,
			OnionBlob:  []byte("a"),
		}},
		wantErr: "payment address mismatch",
	}, {
		name: "total mismatch",
		payloads: map[string]*decodedOutSwapOnion{
			"a": {
				amountToForward: 42_000_000,
				totalAmount:     41_000_000,
				paymentAddr:     paymentAddr,
				hasMPP:          true,
			},
		},
		parts: []OutSwapHtlcPart{{
			AmountMsat: 42_000_000,
			OnionBlob:  []byte("a"),
		}},
		wantErr: "total amount",
	}, {
		name: "sum mismatch",
		payloads: map[string]*decodedOutSwapOnion{
			"a": {
				amountToForward: 20_000_000,
				totalAmount:     42_000_000,
				paymentAddr:     paymentAddr,
				hasMPP:          true,
			},
			"b": {
				amountToForward: 21_000_000,
				totalAmount:     42_000_000,
				paymentAddr:     paymentAddr,
				hasMPP:          true,
			},
		},
		parts: []OutSwapHtlcPart{{
			AmountMsat: 20_000_000,
			OnionBlob:  []byte("a"),
		}, {
			AmountMsat: 21_000_000,
			OnionBlob:  []byte("b"),
		}},
		wantErr: "amounts sum",
	}, {
		name: "part amount mismatch",
		payloads: map[string]*decodedOutSwapOnion{
			"a": {
				amountToForward: 21_000_000,
				totalAmount:     42_000_000,
				paymentAddr:     paymentAddr,
				hasMPP:          true,
			},
		},
		parts: []OutSwapHtlcPart{{
			AmountMsat: 20_000_000,
			OnionBlob:  []byte("a"),
		}},
		wantErr: "does not match part amount",
	}, {
		name: "missing MPP record",
		payloads: map[string]*decodedOutSwapOnion{
			"a": {
				amountToForward: 42_000_000,
				totalAmount:     42_000_000,
				paymentAddr:     paymentAddr,
			},
		},
		parts: []OutSwapHtlcPart{{
			AmountMsat: 42_000_000,
			OnionBlob:  []byte("a"),
		}},
		wantErr: "missing MPP payment address",
	}, {
		name: "zero amount part",
		payloads: map[string]*decodedOutSwapOnion{
			"a": {
				amountToForward: 0,
				totalAmount:     42_000_000,
				paymentAddr:     paymentAddr,
				hasMPP:          true,
			},
		},
		parts: []OutSwapHtlcPart{{
			AmountMsat: 0,
			OnionBlob:  []byte("a"),
		}},
		wantErr: "forwards zero amount",
	}, {
		name: "part amount above invoice",
		payloads: map[string]*decodedOutSwapOnion{
			"a": {
				amountToForward: 43_000_000,
				totalAmount:     42_000_000,
				paymentAddr:     paymentAddr,
				hasMPP:          true,
			},
		},
		parts: []OutSwapHtlcPart{{
			AmountMsat: 43_000_000,
			OnionBlob:  []byte("a"),
		}},
		wantErr: "exceeds invoice amount",
	}}

	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			client := &SwapClient{}
			useMappedOnionDecoder(client, test.payloads)
			session := &ReceiveSession{
				client:      client,
				amountSat:   42_000,
				paymentAddr: paymentAddr,
			}
			event := &OutSwapHtlcEvent{
				Parts: test.parts,
			}

			err := session.validateOnionPayload(
				event, &daemonReceiveAuthKey{},
			)
			require.ErrorContains(t, err, test.wantErr)
		})
	}
}

// acceptTestOutSwapHtlcEvent moves a receive session through the durable
// mailbox-event boundary without waiting for the test server receiver.
func acceptTestOutSwapHtlcEvent(t *testing.T, client *SwapClient,
	session *ReceiveSession, cfg VHTLCConfig) {

	t.Helper()

	authKey, err := client.receiveAuthKey(
		t.Context(), session.PaymentHash,
	)
	require.NoError(t, err)

	err = session.acceptOutSwapHtlcEvent(
		t.Context(),
		&OutSwapHtlcEvent{
			PaymentHash: session.PaymentHash,
			AmountSat:   int64(session.amountSat),
			VHTLCConfig: cfg,
		},
		authKey,
		0,
	)
	require.NoError(t, err)
	require.Equal(t, ReceiveStateHTLCEventAccepted, session.State())
}

// TestReceiveIncomingVHTLCNotificationRejectsMissingAckCursor verifies ack
// metadata is checked before the event is durably accepted.
func TestReceiveIncomingVHTLCNotificationRejectsMissingAckCursor(t *testing.T) {
	t.Parallel()

	clientPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	ack := func(context.Context) error {
		return nil
	}
	session := &ReceiveSession{
		client: &SwapClient{
			outEvents: &testIncomingEventReceiver{
				notification: &IncomingVHTLCNotification{
					OutSwap: &OutSwapHtlcEvent{},
					Ack:     ack,
				},
			},
		},
		state:        ReceiveStateInvoiceCreated,
		clientPubKey: clientPriv.PubKey(),
	}

	notification, err := session.waitIncomingVHTLCNotification(t.Context())
	require.NoError(t, err)
	err = validateIncomingVHTLCAck(notification)
	require.ErrorContains(t, err, "incoming vHTLC ack cursor")
	require.Equal(t, ReceiveStateInvoiceCreated, session.State())
	require.Zero(t, session.pendingHTLCAckCursor)
}

// TestCancelVHTLCRecoveryIgnoresNotFound verifies stale local swap metadata can
// forget a recovery id that no longer exists in the daemon's durable recovery
// table.
func TestCancelVHTLCRecoveryIgnoresNotFound(t *testing.T) {
	t.Parallel()

	daemonConn := &testDaemonConn{
		cancelErr: status.Error(codes.NotFound, "missing recovery"),
	}

	err := cancelVHTLCRecovery(
		t.Context(), daemonConn, "missing-recovery",
		recoveryReasonClaimAccepted, "",
	)
	require.NoError(t, err)
	require.Equal(t, 1, daemonConn.cancelCalls)
	require.Equal(
		t, "missing-recovery", daemonConn.lastCancel.GetRecoveryId(),
	)
}

// TestWaitForVHTLCFallsBackToLocalVTXOOnUnregisteredScript verifies same-Ark
// p2p receives can proceed from the daemon-local OOR materialization path when
// the proof-gated indexer lookup is not registered for the receiver principal.
func TestWaitForVHTLCFallsBackToLocalVTXOOnUnregisteredScript(t *testing.T) {
	t.Parallel()

	pkScript := bytes.Repeat([]byte{0x02}, 34)
	localVTXO := VTXOInfo{
		Outpoint:  "local-vhtlc:0",
		AmountSat: 42_000,
		PkScript:  pkScript,
	}
	daemonConn := &testDaemonConn{
		liveVTXOs: []VTXOInfo{
			localVTXO,
		},
		liveLookupErr: status.Error(
			codes.Internal, "indexer query failed: rpc error: "+
				"code = Unauthenticated desc = script not "+
				"registered for principal",
		),
	}
	client := NewSwapClient(nil, daemonConn, nil, nil)

	funding, err := client.waitForVHTLC(
		t.Context(), pkScript, nil, time.Time{}, nil,
	)
	require.NoError(t, err)
	require.Equal(t, localVTXO.Outpoint, funding.Outpoint)
	require.Equal(t, localVTXO.AmountSat, funding.AmountSat)
	require.Equal(t, 1, daemonConn.liveLookupCalls)
}

// unregisteredScriptIndexerErr returns the indexer rejection a receiver sees
// while the swap server has funded the vHTLC but the operator's indexer has not
// yet exposed a live VTXO row queryable under the receiver principal. The
// string mirrors the wording the daemon surfaces from the operator so the
// classifier under test matches what production observes.
func unregisteredScriptIndexerErr() error {
	return status.Error(
		codes.Internal, "indexer query failed: rpc error: code = "+
			"Unauthenticated desc = script not registered for "+
			"principal",
	)
}

// TestWaitForVHTLCRetriesThroughIndexerRowLag is the #538 regression: a fresh
// offchain receive must survive the pre-funded window. The swap server
// publishes the HTLC event and funds the vHTLC, but the receiver can poll the
// indexer before the matching row is queryable, so the first polls come back
// "script not registered for principal". The poll must treat that as transient
// and keep retrying until the row lands, rather than failing the receive.
func TestWaitForVHTLCRetriesThroughIndexerRowLag(t *testing.T) {
	t.Parallel()

	pkScript := bytes.Repeat([]byte{0x02}, 34)
	funded := &VTXOInfo{
		Outpoint:  "funding:0",
		AmountSat: 5_000,
	}

	// The indexer rejects the first three polls (row not yet materialized)
	// then returns the funded vHTLC on the fourth.
	const lagPolls = 3
	daemonConn := &testDaemonConn{
		liveLookupHook: func(call int) (*VTXOInfo, error) {
			if call <= lagPolls {
				return nil, unregisteredScriptIndexerErr()
			}

			return funded, nil
		},
	}
	client := NewSwapClient(nil, daemonConn, nil, nil)
	client.waitPollInterval = time.Millisecond

	fundingInfo, err := client.waitForVHTLC(
		t.Context(), pkScript, nil, time.Time{}, nil,
	)
	require.NoError(t, err)
	require.Equal(t, funded.Outpoint, fundingInfo.Outpoint)
	require.Equal(t, funded.AmountSat, fundingInfo.AmountSat)
	require.Equal(t, lagPolls+1, daemonConn.liveLookupCalls)
}

// TestWaitForVHTLCExpiresOnPersistentUnregisteredScript covers the durable
// termination boundary that the retry behavior relies on. When the queried
// script never gains a row — for example a client/server lib/arkscript skew
// where the funded output lives at a different pkScript — the poll must not
// loop forever. The refund-locktime guard ends the wait with ErrSwapExpired
// once the refund path has matured, never reporting false funding.
func TestWaitForVHTLCExpiresOnPersistentUnregisteredScript(t *testing.T) {
	t.Parallel()

	pkScript := bytes.Repeat([]byte{0x03}, 34)

	// Best height is already past the refund locktime (minus the one-block
	// safety buffer), so the guard expires the wait on the first poll.
	daemonConn := &testDaemonConn{
		blockHeight:   200,
		liveLookupErr: unregisteredScriptIndexerErr(),
	}
	client := NewSwapClient(nil, daemonConn, nil, nil)
	client.waitPollInterval = time.Millisecond

	session := &ReceiveSession{
		client: client,
		PaymentHash: lntypes.Hash{
			0x01,
		},
		vhtlcConfig: VHTLCConfig{
			RefundLocktime: 144,
		},
	}

	_, err := client.waitForVHTLC(
		t.Context(), pkScript, nil, time.Time{},
		session.ensureReceiveFundingStillPossible,
	)
	require.ErrorIs(t, err, ErrSwapExpired)
	require.Equal(t, 1, daemonConn.liveLookupCalls)
}

type testSendPolicyHook func(call int, idempotencyKey string) (
	*OORSendResult, error)

type testDaemonConn struct {
	identityKey           *btcec.PublicKey
	operatorKey           *btcec.PublicKey
	identityKeyErr        error
	operatorKeyErr        error
	blockHeight           uint32
	blockHeightErr        error
	liveVTXOs             []VTXOInfo
	spentVTXOs            []VTXOInfo
	vhtlc                 *VTXOInfo
	liveByPkScript        map[string]*VTXOInfo
	spentVTXO             *VTXOInfo
	indexedPackage        *OORPackageInfo
	indexedPackages       []*OORPackageInfo
	receiveInfo           *ReceiveInfo
	receiveAuthKey        []byte
	receiveAuthErr        error
	receiveAllocErr       error
	receiveAllocCalls     int
	deferReceiveScript    bool
	receiveDeferredCalls  int
	lastReceiveAllocLabel string
	lastReceiveAllocKey   string
	sendSessionID         string
	sendOutpoint          string
	preparedOOR           *PreparedOOR
	prepareOOREErr        error
	sendPolicyErr         error
	sendPolicyHook        testSendPolicyHook
	sendCustomErr         error
	oorSession            *waverpc.OORSessionInfo
	oorSessionErr         error
	listSpentErr          error
	liveLookupErr         error
	liveLookupHook        func(call int) (*VTXOInfo, error)
	spentLookupErr        error
	spentLookupHook       func(call int) (*VTXOInfo, error)
	spentLookupBlock      time.Duration
	spendOnCustom         bool
	onSendCustom          func()
	skipLiveOnCustom      bool
	sendPolicyCalls       int
	sendPolicyKeys        []string
	sendPolicyOpts        []OORSendOptions
	sendCustomCalls       int
	oorSessionCalls       int
	liveLookupCalls       int
	spentLookupCalls      int
	lastSendPolicy        []byte
	lastClaimPubKey       []byte
	lastClaimInput        []CustomInput
	lastOORSessionID      string
	armRecoveryResp       *waverpc.ArmVHTLCRecoveryResponse
	armRecoveryErr        error
	escalateResp          *waverpc.EscalateVHTLCRecoveryResponse
	escalateErr           error
	cancelResp            *waverpc.CancelVHTLCRecoveryResponse
	cancelErr             error
	statusResp            *waverpc.GetVHTLCRecoveryStatusResponse
	statusErr             error
	armRecoveryCalls      int
	escalateCalls         int
	cancelCalls           int
	statusCalls           int
	lastArmRecovery       *waverpc.ArmVHTLCRecoveryRequest
	lastEscalate          *waverpc.EscalateVHTLCRecoveryRequest
	lastCancel            *waverpc.CancelVHTLCRecoveryRequest
	lastStatus            *waverpc.GetVHTLCRecoveryStatusRequest
	signForfeitResp       *waverpc.SignVTXOForfeitResponse
	signForfeitResps      []*waverpc.SignVTXOForfeitResponse
	signForfeitErr        error
	signForfeitCalls      int
	lastSignForfeit       *waverpc.SignVTXOForfeitRequest
	ackSignErr            error
	ackSignCalls          int
	lastAckSignHash       lntypes.Hash
	lastAckSignAmount     uint64
	lastAckSignScript     []byte

	identityPriv        *btcec.PrivateKey
	listRecoveriesResp  *waverpc.ListVHTLCRecoveriesResponse
	listRecoveriesErr   error
	identitySignature   []byte
	identitySignErr     error
	listRecoveriesCalls int
	armRecoveries       []*waverpc.ArmVHTLCRecoveryRequest
	lastListRecoveries  *waverpc.ListVHTLCRecoveriesRequest
}

// DeriveSwapPreimage models deterministic wallet derivation with a fixed test
// ECDH base. The dedicated daemon tests exercise actual backend key operations.
func (d *testDaemonConn) DeriveSwapPreimage(_ context.Context, params []byte) (
	lntypes.Preimage, error) {

	base := sha256.Sum256(d.receiveAuthKey)
	if d.identityPriv != nil {
		base = sha256.Sum256(d.identityPriv.Serialize())
	}

	return swaprecovery.Derive(
		params, *chaincfg.RegressionNetParams.GenesisHash, base,
	)
}

// SignIdentitySchnorr signs a tagged message with deterministic test identity
// material.
func (d *testDaemonConn) SignIdentitySchnorr(_ context.Context, message,
	tag []byte) ([]byte, error) {

	if d.identitySignErr != nil {
		return nil, d.identitySignErr
	}
	if d.identitySignature != nil {
		return append([]byte(nil), d.identitySignature...), nil
	}

	privKey := d.identityPriv
	if privKey == nil {
		seed := d.receiveAuthKey
		if len(seed) == 0 {
			seed = bytes.Repeat([]byte{1}, 32)
		}

		privKey, _ = btcec.PrivKeyFromBytes(seed)
	}

	digest := chainhash.TaggedHash(tag, message)
	sig, err := schnorr.Sign(privKey, digest[:])
	if err != nil {
		return nil, err
	}

	return sig.Serialize(), nil
}

// BlockHeight returns the configured best block height.
func (d *testDaemonConn) BlockHeight(context.Context) (uint32, error) {
	return d.blockHeight, d.blockHeightErr
}

// SendOORWithPolicyOptionsDetails records the requested output policy template
// and caller-owned admission options.
func (d *testDaemonConn) SendOORWithPolicyOptionsDetails(_ context.Context,
	_ int64, recipientPolicyTemplate []byte, opts OORSendOptions) (
	*OORSendResult, error) {

	d.sendPolicyCalls++
	d.sendPolicyKeys = append(d.sendPolicyKeys, opts.IdempotencyKey)
	d.sendPolicyOpts = append(d.sendPolicyOpts, opts)
	d.lastSendPolicy = append(
		[]byte(nil), recipientPolicyTemplate...,
	)
	if d.sendPolicyHook != nil {
		return d.sendPolicyHook(d.sendPolicyCalls, opts.IdempotencyKey)
	}

	if d.sendPolicyErr != nil {
		return nil, d.sendPolicyErr
	}

	return &OORSendResult{
		SessionID:         d.sendSessionID,
		RecipientOutpoint: d.sendOutpoint,
	}, nil
}

// SendOORWithCustomInputs records the claim request.
func (d *testDaemonConn) SendOORWithCustomInputs(_ context.Context,
	recipientPubKey []byte, _ int64, inputs []CustomInput) (string, error) {

	d.sendCustomCalls++
	if d.onSendCustom != nil {
		d.onSendCustom()
	}
	d.lastClaimPubKey = append([]byte(nil), recipientPubKey...)
	d.lastClaimInput = append([]CustomInput(nil), inputs...)
	if d.spendOnCustom && len(inputs) > 0 {
		d.spentVTXO = &VTXOInfo{
			Outpoint:    inputs[0].Outpoint,
			AmountSat:   inputs[0].AmountSat,
			SpentByTxID: d.sendSessionID,
		}
		d.vhtlc = nil

		// skipLiveOnCustom models indexer lag: the vHTLC spend is
		// observable but the created refund output is not yet indexed
		// as a live VTXO, forcing the refund to complete via the spent
		// vHTLC observation path.
		pubKey, err := schnorr.ParsePubKey(recipientPubKey)
		if err == nil && !d.skipLiveOnCustom {
			pkScript, scriptErr := txscript.PayToTaprootScript(
				pubKey,
			)
			if scriptErr == nil {
				if d.liveByPkScript == nil {
					d.liveByPkScript = make(
						map[string]*VTXOInfo,
					)
				}

				d.liveByPkScript[hex.EncodeToString(pkScript)] =
					&VTXOInfo{
						Outpoint: d.sendSessionID +
							":0",
						AmountSat: inputs[0].AmountSat,
						PkScript:  pkScript,
					}
			}
		}

		d.oorSession = &waverpc.OORSessionInfo{
			SessionId: d.sendSessionID,
			Status: waverpc.
				OORSessionStatus_OOR_SESSION_STATUS_COMPLETED,
			ConsumedOutpoints: []string{
				inputs[0].Outpoint,
			},
			CreatedOutpoints: []string{
				d.sendSessionID + ":0",
			},
		}
	}

	return d.sendSessionID, d.sendCustomErr
}

// completedClaimOOR is the daemon status of a claim OOR that has finished.
func completedClaimOOR() *waverpc.OORSessionInfo {
	return &waverpc.OORSessionInfo{
		SessionId: "claim-session",
		Status: waverpc.
			OORSessionStatus_OOR_SESSION_STATUS_COMPLETED,
	}
}

// GetOORSession returns the configured local OOR session status.
func (d *testDaemonConn) GetOORSession(_ context.Context, sessionID string) (
	*waverpc.OORSessionInfo, error) {

	d.oorSessionCalls++
	d.lastOORSessionID = sessionID
	if d.oorSessionErr != nil {
		return nil, d.oorSessionErr
	}

	return d.oorSession, nil
}

// ArmVHTLCRecovery records the daemon recovery arm request.
func (d *testDaemonConn) ArmVHTLCRecovery(_ context.Context,
	req *waverpc.ArmVHTLCRecoveryRequest) (
	*waverpc.ArmVHTLCRecoveryResponse, error) {

	d.armRecoveryCalls++
	d.lastArmRecovery = req
	d.armRecoveries = append(d.armRecoveries, req)
	if d.armRecoveryErr != nil {
		return nil, d.armRecoveryErr
	}
	if d.armRecoveryResp != nil {
		return d.armRecoveryResp, nil
	}

	return &waverpc.ArmVHTLCRecoveryResponse{
		RecoveryId: fmt.Sprintf("recovery-%d", d.armRecoveryCalls),
		Created:    true,
		Status: &waverpc.VHTLCRecoveryStatus{
			RecoveryId: fmt.Sprintf(
				"recovery-%d", d.armRecoveryCalls,
			),
			State: recoveryStateArmed,
		},
	}, nil
}

// EscalateVHTLCRecovery records the daemon recovery escalation request.
func (d *testDaemonConn) EscalateVHTLCRecovery(_ context.Context,
	req *waverpc.EscalateVHTLCRecoveryRequest) (
	*waverpc.EscalateVHTLCRecoveryResponse, error) {

	d.escalateCalls++
	d.lastEscalate = req
	if d.escalateErr != nil {
		return nil, d.escalateErr
	}
	if d.escalateResp != nil {
		return d.escalateResp, nil
	}

	return &waverpc.EscalateVHTLCRecoveryResponse{
		Status: &waverpc.VHTLCRecoveryStatus{
			RecoveryId: req.GetRecoveryId(),
			State:      recoveryStateUnrollStarted,
		},
	}, nil
}

// CancelVHTLCRecovery records the daemon recovery cancellation request.
func (d *testDaemonConn) CancelVHTLCRecovery(_ context.Context,
	req *waverpc.CancelVHTLCRecoveryRequest) (
	*waverpc.CancelVHTLCRecoveryResponse, error) {

	d.cancelCalls++
	d.lastCancel = req
	if d.cancelErr != nil {
		return nil, d.cancelErr
	}
	if d.cancelResp != nil {
		return d.cancelResp, nil
	}

	return &waverpc.CancelVHTLCRecoveryResponse{
		Status: &waverpc.VHTLCRecoveryStatus{
			RecoveryId: req.GetRecoveryId(),
			State:      recoveryStateCancelled,
		},
	}, nil
}

// GetVHTLCRecoveryStatus records the daemon recovery status request.
func (d *testDaemonConn) GetVHTLCRecoveryStatus(_ context.Context,
	req *waverpc.GetVHTLCRecoveryStatusRequest) (
	*waverpc.GetVHTLCRecoveryStatusResponse, error) {

	d.statusCalls++
	d.lastStatus = req
	if d.statusErr != nil {
		return nil, d.statusErr
	}
	if req.GetRequestId() != "" {
		for _, existing := range d.listRecoveriesResp.GetStatuses() {
			if existing.GetRequestId() == req.GetRequestId() {
				return &waverpc.GetVHTLCRecoveryStatusResponse{
					Found: true, Status: existing,
				}, nil
			}
		}

		return &waverpc.GetVHTLCRecoveryStatusResponse{}, nil
	}
	if d.statusResp != nil {
		return d.statusResp, nil
	}

	return &waverpc.GetVHTLCRecoveryStatusResponse{
		Found: false,
	}, nil
}

// SignVTXOForfeit records the daemon forfeit-signature request.
func (d *testDaemonConn) SignVTXOForfeit(_ context.Context,
	req *waverpc.SignVTXOForfeitRequest) (*waverpc.SignVTXOForfeitResponse,
	error) {

	d.signForfeitCalls++
	d.lastSignForfeit = &waverpc.SignVTXOForfeitRequest{
		VtxoOutpoint:       req.GetVtxoOutpoint(),
		VtxoAmountSat:      req.GetVtxoAmountSat(),
		VtxoPkScript:       bytes.Clone(req.GetVtxoPkScript()),
		VtxoPolicyTemplate: bytes.Clone(req.GetVtxoPolicyTemplate()),
		SpendPath:          bytes.Clone(req.GetSpendPath()),
		UnsignedForfeitTx:  bytes.Clone(req.GetUnsignedForfeitTx()),
		ConnectorOutpoint:  req.GetConnectorOutpoint(),
		ConnectorAmountSat: req.GetConnectorAmountSat(),
		ConnectorPkScript:  bytes.Clone(req.GetConnectorPkScript()),
		ServerForfeitPkScript: bytes.Clone(
			req.GetServerForfeitPkScript(),
		),
	}
	if d.signForfeitErr != nil {
		return nil, d.signForfeitErr
	}
	if len(d.signForfeitResps) > 0 {
		resp := d.signForfeitResps[0]
		d.signForfeitResps = d.signForfeitResps[1:]

		return resp, nil
	}
	if d.signForfeitResp != nil {
		return d.signForfeitResp, nil
	}

	return &waverpc.SignVTXOForfeitResponse{
		Pubkey:    []byte("participant-pubkey"),
		Signature: []byte("participant-signature"),
	}, nil
}

// ListVHTLCRecoveries records the daemon recovery list request.
func (d *testDaemonConn) ListVHTLCRecoveries(_ context.Context,
	req *waverpc.ListVHTLCRecoveriesRequest) (
	*waverpc.ListVHTLCRecoveriesResponse, error) {

	d.listRecoveriesCalls++
	d.lastListRecoveries = req
	if d.listRecoveriesErr != nil {
		return nil, d.listRecoveriesErr
	}
	if d.listRecoveriesResp != nil {
		return d.listRecoveriesResp, nil
	}

	return &waverpc.ListVHTLCRecoveriesResponse{}, nil
}

// PrepareOORWithCustomInputs records the requested package and returns
// deterministic signing material for tests.
func (d *testDaemonConn) PrepareOORWithCustomInputs(_ context.Context,
	recipientPubKey []byte, _ int64, inputs []CustomInput) (*PreparedOOR,
	error) {

	if d.prepareOOREErr != nil {
		return nil, d.prepareOOREErr
	}
	if d.preparedOOR != nil {
		return d.preparedOOR, nil
	}
	if len(inputs) == 0 {
		return nil, fmt.Errorf("custom input is required")
	}

	return &PreparedOOR{
		ArkPSBT: []byte("ark"),
		CustomInputs: []PreparedOORCustomInput{{
			Outpoint:       inputs[0].Outpoint,
			CheckpointPSBT: []byte("checkpoint"),
			WitnessScript:  []byte("witness"),
			SigningPubKeys: [][]byte{
				append([]byte(nil), recipientPubKey...),
			},
		}},
		SessionID: d.sendSessionID,
	}, nil
}

// IdentityPubKey returns the configured client key.
func (d *testDaemonConn) IdentityPubKey(context.Context) (*btcec.PublicKey,
	error) {

	return d.identityKey, d.identityKeyErr
}

// SignOutSwapHTLCAck signs accepted terms with a deterministic test key.
func (d *testDaemonConn) SignOutSwapHTLCAck(_ context.Context,
	paymentHash lntypes.Hash, amountSat uint64, vhtlcPkScript []byte) (
	*schnorr.Signature, error) {

	d.ackSignCalls++
	d.lastAckSignHash = paymentHash
	d.lastAckSignAmount = amountSat
	d.lastAckSignScript = bytes.Clone(vhtlcPkScript)
	if d.ackSignErr != nil {
		return nil, d.ackSignErr
	}

	keyBytes := sha256.Sum256([]byte("test out-swap ack identity"))
	privKey, _ := btcec.PrivKeyFromBytes(keyBytes[:])
	digest := swaprpc.OutSwapHTLCAckDigest(
		privKey.PubKey(), paymentHash, amountSat, vhtlcPkScript,
	)

	return schnorr.Sign(privKey, digest[:])
}

// OperatorPubKey returns the configured operator key.
func (d *testDaemonConn) OperatorPubKey(context.Context) (*btcec.PublicKey,
	error) {

	return d.operatorKey, d.operatorKeyErr
}

// receiveAuthPrivKey derives the configured deterministic receive-auth key.
func (d *testDaemonConn) receiveAuthPrivKey(paymentHash lntypes.Hash) (
	*btcec.PrivateKey, error) {

	if d.receiveAuthErr != nil {
		return nil, d.receiveAuthErr
	}

	if len(d.receiveAuthKey) == 0 {
		key := sha256.Sum256(
			append(
				[]byte("test receive auth key"),
				paymentHash[:]...,
			),
		)

		privKey, _ := btcec.PrivKeyFromBytes(key[:])

		return privKey, nil
	}

	privKey, _ := btcec.PrivKeyFromBytes(d.receiveAuthKey)

	return privKey, nil
}

// ReceiveAuthKey returns the configured deterministic receive-auth pubkey.
func (d *testDaemonConn) ReceiveAuthKey(_ context.Context,
	paymentHash lntypes.Hash) (*btcec.PublicKey, error) {

	privKey, err := d.receiveAuthPrivKey(paymentHash)
	if err != nil {
		return nil, err
	}

	return privKey.PubKey(), nil
}

// SignReceiveAuthMessage signs a message with the deterministic receive-auth
// key.
func (d *testDaemonConn) SignReceiveAuthMessage(_ context.Context,
	paymentHash lntypes.Hash, message []byte, doubleHash bool) (
	*ecdsa.Signature, error) {

	privKey, err := d.receiveAuthPrivKey(paymentHash)
	if err != nil {
		return nil, err
	}

	return keychain.NewPrivKeyMessageSigner(
		privKey, keychain.KeyLocator{},
	).SignMessage(message, doubleHash)
}

// SignReceiveAuthMessageCompact signs a message with the deterministic
// receive-auth key and returns the compact signature.
func (d *testDaemonConn) SignReceiveAuthMessageCompact(_ context.Context,
	paymentHash lntypes.Hash, message []byte, doubleHash bool) ([]byte,
	error) {

	privKey, err := d.receiveAuthPrivKey(paymentHash)
	if err != nil {
		return nil, err
	}

	return keychain.NewPrivKeyMessageSigner(
		privKey, keychain.KeyLocator{},
	).SignMessageCompact(message, doubleHash)
}

// ReceiveAuthECDH derives one Sphinx shared secret with the deterministic
// receive-auth key.
func (d *testDaemonConn) ReceiveAuthECDH(_ context.Context,
	paymentHash lntypes.Hash, pubKey *btcec.PublicKey) ([32]byte, error) {

	privKey, err := d.receiveAuthPrivKey(paymentHash)
	if err != nil {
		return [32]byte{}, err
	}

	var pubJ btcec.JacobianPoint
	pubKey.AsJacobian(&pubJ)

	var ecdhPoint btcec.JacobianPoint
	btcec.ScalarMultNonConst(&privKey.Key, &pubJ, &ecdhPoint)

	ecdhPoint.ToAffine()
	ecdhPubKey := btcec.NewPublicKey(&ecdhPoint.X, &ecdhPoint.Y)

	return sha256.Sum256(ecdhPubKey.SerializeCompressed()), nil
}

// ListLiveVTXOs returns configured daemon-local live VTXOs.
func (d *testDaemonConn) ListLiveVTXOs(context.Context) ([]VTXOInfo, error) {
	return append([]VTXOInfo(nil), d.liveVTXOs...), nil
}

// ListSpentVTXOs returns the configured local spent VTXOs.
func (d *testDaemonConn) ListSpentVTXOs(context.Context) ([]VTXOInfo, error) {
	return append([]VTXOInfo(nil), d.spentVTXOs...), d.listSpentErr
}

// FindLiveVTXOByPkScript returns the preconfigured vHTLC.
func (d *testDaemonConn) FindLiveVTXOByPkScript(_ context.Context,
	pkScript []byte) (*VTXOInfo, error) {

	d.liveLookupCalls++
	if d.liveLookupHook != nil {
		return d.liveLookupHook(d.liveLookupCalls)
	}
	if d.liveLookupErr != nil {
		return nil, d.liveLookupErr
	}

	if d.liveByPkScript != nil {
		scriptKey := hex.EncodeToString(pkScript)
		if vtxo := d.liveByPkScript[scriptKey]; vtxo != nil {
			return vtxo, nil
		}
	}
	if d.receiveInfo != nil &&
		bytes.Equal(d.receiveInfo.PkScript, pkScript) {
		return nil, nil
	}
	if d.vhtlc != nil && len(d.vhtlc.PkScript) != 0 &&
		!bytes.Equal(d.vhtlc.PkScript, pkScript) {
		return nil, nil
	}

	return d.vhtlc, nil
}

// FindSpentVTXOByPkScript returns the configured spent vHTLC. When
// spentLookupBlock is set, the call waits for the caller's context to expire
// before returning the configured error so test cases can exercise the bounded
// reconcile timeout. A spentLookupHook overrides both and receives the call
// index, so a test can script one transient failure.
func (d *testDaemonConn) FindSpentVTXOByPkScript(ctx context.Context,
	_ []byte) (*VTXOInfo, error) {

	d.spentLookupCalls++

	if d.spentLookupBlock > 0 {
		timer := time.NewTimer(d.spentLookupBlock)
		defer timer.Stop()

		select {
		case <-ctx.Done():
		case <-timer.C:
		}
	}

	if d.spentLookupHook != nil {
		return d.spentLookupHook(d.spentLookupCalls)
	}

	return d.spentVTXO, d.spentLookupErr
}

// GetIndexedOORSession returns the preconfigured indexed package.
func (d *testDaemonConn) GetIndexedOORSession(context.Context, []byte, string) (
	*OORPackageInfo, error) {

	if len(d.indexedPackages) > 0 {
		pkg := d.indexedPackages[0]
		d.indexedPackages = d.indexedPackages[1:]

		return pkg, nil
	}

	return d.indexedPackage, nil
}

// AllocateReceiveScript returns the configured receive info.
func (d *testDaemonConn) AllocateReceiveScript(ctx context.Context,
	label string) (*ReceiveInfo, error) {

	return d.AllocateReceiveScriptWithKey(ctx, label, "")
}

// AllocateReceiveScriptWithKey returns the configured receive info while
// recording the caller's label and idempotency key.
func (d *testDaemonConn) AllocateReceiveScriptWithKey(_ context.Context, label,
	idempotencyKey string) (*ReceiveInfo, error) {

	d.receiveAllocCalls++
	d.lastReceiveAllocLabel = label
	d.lastReceiveAllocKey = idempotencyKey
	if d.receiveAllocErr != nil {
		return nil, d.receiveAllocErr
	}
	if d.receiveInfo == nil {
		if d.identityKey == nil {
			return nil, nil
		}

		pkScript, err := txscript.PayToTaprootScript(d.identityKey)
		if err != nil {
			return nil, err
		}

		return &ReceiveInfo{
			PkScript:    pkScript,
			PubKeyXOnly: schnorr.SerializePubKey(d.identityKey),
		}, nil
	}

	return &ReceiveInfo{
		PkScript:    append([]byte(nil), d.receiveInfo.PkScript...),
		PubKeyXOnly: append([]byte(nil), d.receiveInfo.PubKeyXOnly...),
	}, nil
}

// AllocateSingleUseReceiveScript can model local-only setup and a separate
// indexer registration attempt while the wallet retains the same key.
func (d *testDaemonConn) AllocateSingleUseReceiveScript(ctx context.Context,
	label, idempotencyKey string, deferRegistration bool) (*ReceiveInfo,
	error) {

	if !d.deferReceiveScript || !deferRegistration {
		return d.AllocateReceiveScriptWithKey(
			ctx, label, idempotencyKey,
		)
	}

	d.receiveDeferredCalls++
	info := *d.receiveInfo
	info.RegistrationDeferred = true

	return &info, nil
}

// TestReceiveSessionWaitClaimsVHTLC asserts the SDK owns the route-hint,
// invoice, wait, and claim-path logic for out-swaps.
func TestReceiveSessionWaitClaimsVHTLC(t *testing.T) {
	t.Parallel()

	clientPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	serverPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	creator := &testInvoiceCreator{
		invoice: &invoices.Invoice{
			PaymentRequest: []byte("lnrtest1swap"),
		},
		paymentHash: lntypes.Hash{},
	}
	serverPubKey := serverPriv.PubKey().SerializeCompressed()
	authPrivKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	serverConn := &testSwapServerConn{
		hint: &RouteHint{
			NodeID:          serverPubKey,
			ChannelID:       99,
			FeeBaseMsat:     1,
			FeePropPpm:      2,
			CltvExpiryDelta: 40,
		},
		cfg: &VHTLCConfig{
			RefundLocktime:                       300,
			UnilateralClaimDelay:                 12,
			UnilateralRefundDelay:                24,
			UnilateralRefundWithoutReceiverDelay: 36,
			SwapServerPubkey:                     serverPubKey,
		},
	}

	daemonConn := &testDaemonConn{
		oorSession:  completedClaimOOR(),
		identityKey: clientPriv.PubKey(),
		operatorKey: operatorPriv.PubKey(),
		vhtlc: &VTXOInfo{
			Outpoint:  "txid:0",
			AmountSat: 42_000,
		},
		receiveAuthKey: authPrivKey.Serialize(),
		receiveInfo: &ReceiveInfo{
			PkScript: []byte{
				0x51,
			},
			PubKeyXOnly: schnorr.SerializePubKey(
				clientPriv.PubKey(),
			),
		},
		sendSessionID: "claim-session",
	}

	client := NewSwapClient(serverConn, daemonConn, nil, creator)
	useTestOnionDecoder(client, 42_000)
	client.waitPollInterval = time.Millisecond

	session, err := client.StartReceiveViaLightning(
		t.Context(), btcutil.Amount(42_000),
	)
	require.NoError(t, err)
	require.Equal(t, "lnrtest1swap", session.Invoice)
	require.Equal(
		t,
		lntypes.Hash(
			sha256.Sum256(session.Preimage[:]),
		),
		session.PaymentHash,
	)
	require.True(
		t,
		creator.lastAuthKey.PubKey().IsEqual(
			authPrivKey.PubKey(),
		),
	)
	require.NotNil(t, serverConn.lastVhtlcPubkey)
	require.True(t, serverConn.lastVhtlcPubkey.IsEqual(clientPriv.PubKey()))

	result, err := session.Wait(t.Context())
	require.NoError(t, err)
	require.Equal(t, "txid:0", result.VTXOOutpoint)
	require.EqualValues(t, 42_000, result.AmountSat)

	require.Len(t, daemonConn.lastClaimInput, 1)
	require.Equal(t, "txid:0", daemonConn.lastClaimInput[0].Outpoint)
	require.NotEmpty(t, daemonConn.lastClaimInput[0].VTXOPolicyTemplate)
	require.NotEmpty(t, daemonConn.lastClaimInput[0].SpendPath)
	require.Equal(
		t, daemonConn.receiveInfo.PubKeyXOnly,
		daemonConn.lastClaimPubKey,
	)
}

// TestReceiveSessionVHTLCInfoWaitsForAcceptedEvent asserts callers get a
// clear error instead of a nil-policy panic before the mailbox event arrives.
func TestReceiveSessionVHTLCInfoWaitsForAcceptedEvent(t *testing.T) {
	t.Parallel()

	clientPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	serverPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	creator := &testInvoiceCreator{
		invoice: &invoices.Invoice{
			PaymentRequest: []byte("lnrtest1swap"),
		},
	}
	serverPubKey := serverPriv.PubKey().SerializeCompressed()
	cfg := VHTLCConfig{
		RefundLocktime:                       300,
		UnilateralClaimDelay:                 12,
		UnilateralRefundDelay:                24,
		UnilateralRefundWithoutReceiverDelay: 36,
		SwapServerPubkey:                     serverPubKey,
	}
	serverConn := &testSwapServerConn{
		hint: &RouteHint{
			NodeID:          serverPubKey,
			ChannelID:       99,
			FeeBaseMsat:     1,
			FeePropPpm:      2,
			CltvExpiryDelta: 40,
		},
		cfg: &cfg,
	}
	daemonConn := &testDaemonConn{
		identityKey: clientPriv.PubKey(),
		operatorKey: operatorPriv.PubKey(),
	}

	client := NewSwapClient(serverConn, daemonConn, nil, creator)
	useTestOnionDecoder(client, 42_000)

	session, err := client.StartReceiveViaLightning(
		t.Context(), btcutil.Amount(42_000),
	)
	require.NoError(t, err)

	_, err = session.VHTLCInfo()
	require.ErrorContains(
		t, err, "out-swap HTLC event has not been accepted yet",
	)

	acceptTestOutSwapHtlcEvent(t, client, session, cfg)

	info, err := session.VHTLCInfo()
	require.NoError(t, err)
	require.NotEmpty(t, info.PkScript)
	require.NotEmpty(t, info.ClaimScript)
}

// TestReceiveSessionRejectsInvalidOnion asserts the SDK refuses to claim a
// mailbox-notified vHTLC when final-hop onion validation fails.
func TestReceiveSessionRejectsInvalidOnion(t *testing.T) {
	t.Parallel()

	store := newTestSwapStore(t)

	clientPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	serverPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	creator := &testInvoiceCreator{
		invoice: &invoices.Invoice{
			PaymentRequest: []byte("lnrtest1swap"),
		},
	}
	serverPubKey := serverPriv.PubKey().SerializeCompressed()
	serverConn := &testSwapServerConn{
		hint: &RouteHint{
			NodeID:          serverPubKey,
			ChannelID:       99,
			FeeBaseMsat:     1,
			FeePropPpm:      2,
			CltvExpiryDelta: 40,
		},
		cfg: &VHTLCConfig{
			RefundLocktime:                       300,
			UnilateralClaimDelay:                 12,
			UnilateralRefundDelay:                24,
			UnilateralRefundWithoutReceiverDelay: 36,
			SwapServerPubkey:                     serverPubKey,
		},
	}

	daemonConn := &testDaemonConn{
		identityKey: clientPriv.PubKey(),
		operatorKey: operatorPriv.PubKey(),
		vhtlc: &VTXOInfo{
			Outpoint:  "txid:0",
			AmountSat: 42_000,
		},
	}

	client := NewSwapClientWithStore(
		serverConn, daemonConn, nil, creator, store,
	)
	client.decodeOutSwapOnion = func(ReceiveAuthKey, lntypes.Hash, []byte) (
		*decodedOutSwapOnion, error) {

		return nil, errors.New("bad onion")
	}

	session, err := client.StartReceiveViaLightning(
		t.Context(), btcutil.Amount(42_000),
	)
	require.NoError(t, err)

	_, err = session.Wait(t.Context())
	require.ErrorContains(t, err, "out-swap HTLC onion validation failed")
	require.Equal(t, ReceiveStateFailed, session.State())
	require.Zero(t, daemonConn.sendCustomCalls)

	resumed, err := client.ResumeReceiveViaLightning(
		t.Context(), session.PaymentHash,
	)
	require.NoError(t, err)
	require.Equal(t, ReceiveStateFailed, resumed.State())
}

// TestReceiveSessionResumeFromStore asserts the SDK can reload a persisted
// receive session from the isolated swap database and finish the claim path.
func TestReceiveSessionResumeFromStore(t *testing.T) {
	t.Parallel()

	store := newTestSwapStore(t)

	clientPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	serverPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	creator := &testInvoiceCreator{
		invoice: &invoices.Invoice{
			PaymentRequest: []byte("lnrtest1swap"),
		},
	}
	serverPubKey := serverPriv.PubKey().SerializeCompressed()

	serverConn := &testSwapServerConn{
		hint: &RouteHint{
			NodeID:          serverPubKey,
			ChannelID:       99,
			FeeBaseMsat:     1,
			FeePropPpm:      2,
			CltvExpiryDelta: 40,
		},
		payerFeeMsat: 123_000,
		cfg: &VHTLCConfig{
			RefundLocktime:                       300,
			UnilateralClaimDelay:                 12,
			UnilateralRefundDelay:                24,
			UnilateralRefundWithoutReceiverDelay: 36,
			SwapServerPubkey:                     serverPubKey,
		},
	}

	daemonConn := &testDaemonConn{
		oorSession:  completedClaimOOR(),
		identityKey: clientPriv.PubKey(),
		operatorKey: operatorPriv.PubKey(),
		receiveInfo: &ReceiveInfo{
			PkScript: []byte{
				0x51,
			},
			PubKeyXOnly: schnorr.SerializePubKey(
				clientPriv.PubKey(),
			),
		},
		sendSessionID: "claim-session",
	}

	client := NewSwapClientWithStore(
		serverConn, daemonConn, nil, creator, store,
	)
	useTestOnionDecoder(client, 42_000)
	client.waitPollInterval = time.Millisecond

	session, err := client.StartReceiveViaLightning(
		t.Context(), btcutil.Amount(42_000),
	)
	require.NoError(t, err)
	require.EqualValues(t, 42_000, serverConn.lastAmountSat)
	require.EqualValues(t, 123_000, session.payerFeeMsat)
	require.Equal(t, 0, daemonConn.receiveAllocCalls)

	daemonConn.vhtlc = &VTXOInfo{
		Outpoint:  "resume-txid:1",
		AmountSat: 42_000,
	}

	resumedClient := NewSwapClientWithStore(
		serverConn, daemonConn, nil, creator, store,
	)
	useTestOnionDecoder(resumedClient, 42_000)
	resumedClient.waitPollInterval = time.Millisecond

	resumed, err := resumedClient.ResumeReceiveViaLightning(
		t.Context(), session.PaymentHash,
	)
	require.NoError(t, err)
	require.Equal(t, ReceiveStateInvoiceCreated, resumed.State())
	require.EqualValues(t, 123_000, resumed.payerFeeMsat)

	result, err := resumed.Wait(t.Context())
	require.NoError(t, err)
	require.Equal(t, "resume-txid:1", result.VTXOOutpoint)
	require.EqualValues(t, 42_000, result.AmountSat)
	require.Len(t, daemonConn.lastClaimInput, 1)
	require.Equal(
		t, daemonConn.receiveInfo.PubKeyXOnly,
		daemonConn.lastClaimPubKey,
	)
	require.Equal(t, 1, daemonConn.receiveAllocCalls)
}

// TestReceiveSessionCancelDoesNotPersistFailed asserts caller cancellation
// does not durably mark a persisted receive session as Failed.
func TestReceiveSessionCancelDoesNotPersistFailed(t *testing.T) {
	t.Parallel()

	store := newTestSwapStore(t)

	clientPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	serverPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	creator := &testInvoiceCreator{
		invoice: &invoices.Invoice{
			PaymentRequest: []byte("lnrtest1swap"),
		},
	}
	serverPubKey := serverPriv.PubKey().SerializeCompressed()

	serverConn := &testSwapServerConn{
		hint: &RouteHint{
			NodeID:          serverPubKey,
			ChannelID:       99,
			FeeBaseMsat:     1,
			FeePropPpm:      2,
			CltvExpiryDelta: 40,
		},
		cfg: &VHTLCConfig{
			RefundLocktime:                       300,
			UnilateralClaimDelay:                 12,
			UnilateralRefundDelay:                24,
			UnilateralRefundWithoutReceiverDelay: 36,
			SwapServerPubkey:                     serverPubKey,
		},
	}

	daemonConn := &testDaemonConn{
		identityKey: clientPriv.PubKey(),
		operatorKey: operatorPriv.PubKey(),
	}

	client := NewSwapClientWithStore(
		serverConn, daemonConn, nil, creator, store,
	)
	useTestOnionDecoder(client, 42_000)
	client.waitPollInterval = time.Millisecond

	session, err := client.StartReceiveViaLightning(
		t.Context(), btcutil.Amount(42_000),
	)
	require.NoError(t, err)

	waitCtx, cancel := context.WithTimeout(
		t.Context(), 100*time.Millisecond,
	)
	defer cancel()

	_, err = session.Wait(waitCtx)
	require.ErrorIs(t, err, context.DeadlineExceeded)

	resumedClient := NewSwapClientWithStore(
		serverConn, daemonConn, nil, creator, store,
	)
	useTestOnionDecoder(resumedClient, 42_000)
	resumed, err := resumedClient.ResumeReceiveViaLightning(
		t.Context(), session.PaymentHash,
	)
	require.NoError(t, err)
	require.Equal(t, ReceiveStateHTLCEventAccepted, resumed.State())
}

// TestReceiveSessionResumesAfterAckedHTLCEvent asserts a receive can recover
// when it crashes after acking the mailbox event but before funding is indexed.
func TestReceiveSessionResumesAfterAckedHTLCEvent(t *testing.T) {
	t.Parallel()

	store := newTestSwapStore(t)

	clientPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	serverPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	creator := &testInvoiceCreator{
		invoice: &invoices.Invoice{
			PaymentRequest: []byte("lnrtest1swap"),
		},
	}
	serverPubKey := serverPriv.PubKey().SerializeCompressed()
	cfg := &VHTLCConfig{
		RefundLocktime:                       300,
		UnilateralClaimDelay:                 12,
		UnilateralRefundDelay:                24,
		UnilateralRefundWithoutReceiverDelay: 36,
		SwapServerPubkey:                     serverPubKey,
	}
	serverConn := &testSwapServerConn{
		hint: &RouteHint{
			NodeID:          serverPubKey,
			ChannelID:       99,
			FeeBaseMsat:     1,
			FeePropPpm:      2,
			CltvExpiryDelta: 40,
		},
		cfg: cfg,
	}

	daemonConn := &testDaemonConn{
		identityKey: clientPriv.PubKey(),
		operatorKey: operatorPriv.PubKey(),
		blockHeight: 100,
	}

	client := NewSwapClientWithStore(
		serverConn, daemonConn, nil, creator, store,
	)
	useTestOnionDecoder(client, 42_000)
	client.waitPollInterval = time.Millisecond

	session, err := client.StartReceiveViaLightning(
		t.Context(), btcutil.Amount(42_000),
	)
	require.NoError(t, err)

	err = session.waitForHTLCEvent(t.Context())
	require.NoError(t, err)
	require.Equal(t, ReceiveStateHTLCEventAccepted, session.State())
	require.Equal(t, 1, serverConn.waitCalls)
	require.Equal(t, 1, serverConn.ackCalls)
	require.Equal(t, uint64(8), serverConn.lastAckCursor)
	require.Equal(t, 1, serverConn.serverAckCalls)
	require.Equal(t, session.PaymentHash, serverConn.lastServerAckHash)
	require.True(
		t, session.clientPubKey.IsEqual(serverConn.lastServerAckPubkey),
	)
	require.NotNil(t, serverConn.lastServerAckSig)
	require.Equal(t, 1, daemonConn.ackSignCalls)
	require.Equal(t, uint64(42_000), daemonConn.lastAckSignAmount)
	require.Equal(t, session.vhtlcPkScript, daemonConn.lastAckSignScript)
	require.Zero(t, session.pendingHTLCAckCursor)

	resumeServer := &testSwapServerConn{
		waitErr: errors.New("unexpected mailbox wait"),
	}
	resumedClient := NewSwapClientWithStore(
		resumeServer, daemonConn, nil, creator, store,
	)
	resumedClient.waitPollInterval = time.Millisecond

	resumed, err := resumedClient.ResumeReceiveViaLightning(
		t.Context(), session.PaymentHash,
	)
	require.NoError(t, err)
	require.Equal(t, ReceiveStateHTLCEventAccepted, resumed.State())

	daemonConn.vhtlc = &VTXOInfo{
		Outpoint:  "resume-txid:1",
		AmountSat: 42_000,
	}

	outpoint, amount, err := resumed.WaitForFunding(t.Context())
	require.NoError(t, err)
	require.Equal(t, "resume-txid:1", outpoint)
	require.EqualValues(t, 42_000, amount)
	require.Zero(t, resumeServer.waitCalls)
	require.Zero(t, resumeServer.ackCalls)
	require.Zero(t, resumeServer.serverAckCalls)
}

// TestReceiveSessionWaitForFundingSurvivesIndexerRowLag is the end-to-end #538
// regression. A fresh offchain receive accepts the swap server's HTLC event and
// then waits for funding; the indexer rejects the first polls because the
// funded vHTLC row is still materializing. The session must keep polling and
// reach VHTLCFunded once the row lands, rather than failing the receive
// outright.
func TestReceiveSessionWaitForFundingSurvivesIndexerRowLag(t *testing.T) {
	t.Parallel()

	clientPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	serverPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	creator := &testInvoiceCreator{
		invoice: &invoices.Invoice{
			PaymentRequest: []byte("lnrtest1swap"),
		},
	}
	serverPubKey := serverPriv.PubKey().SerializeCompressed()
	serverConn := &testSwapServerConn{
		hint: &RouteHint{
			NodeID:          serverPubKey,
			ChannelID:       99,
			FeeBaseMsat:     1,
			FeePropPpm:      2,
			CltvExpiryDelta: 40,
		},
		cfg: &VHTLCConfig{
			RefundLocktime:                       300,
			UnilateralClaimDelay:                 12,
			UnilateralRefundDelay:                24,
			UnilateralRefundWithoutReceiverDelay: 36,
			SwapServerPubkey:                     serverPubKey,
		},
	}

	// The first two funding polls hit the pre-funded window; the third
	// observes the materialized vHTLC. Best height stays well below the
	// refund locktime so the guard never expires the wait.
	const lagPolls = 2
	funded := &VTXOInfo{
		Outpoint:  "lagged-txid:0",
		AmountSat: 42_000,
	}
	daemonConn := &testDaemonConn{
		identityKey: clientPriv.PubKey(),
		operatorKey: operatorPriv.PubKey(),
		blockHeight: 100,
		liveLookupHook: func(call int) (*VTXOInfo, error) {
			if call <= lagPolls {
				return nil, unregisteredScriptIndexerErr()
			}

			return funded, nil
		},
	}

	client := NewSwapClient(serverConn, daemonConn, nil, creator)
	useTestOnionDecoder(client, 42_000)
	client.waitPollInterval = time.Millisecond

	session, err := client.StartReceiveViaLightning(
		t.Context(), btcutil.Amount(42_000),
	)
	require.NoError(t, err)

	err = session.waitForHTLCEvent(t.Context())
	require.NoError(t, err)
	require.Equal(t, ReceiveStateHTLCEventAccepted, session.State())

	outpoint, amount, err := session.WaitForFunding(t.Context())
	require.NoError(t, err)
	require.Equal(t, funded.Outpoint, outpoint)
	require.EqualValues(t, funded.AmountSat, amount)
	require.Equal(t, lagPolls+1, daemonConn.liveLookupCalls)
}

// TestReceiveSessionRetriesAcceptedHTLCAckOnResume asserts mailbox ack errors
// after event acceptance are retried from the durable accepted-event state.
func TestReceiveSessionRetriesAcceptedHTLCAckOnResume(t *testing.T) {
	t.Parallel()

	store := newTestSwapStore(t)

	clientPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	serverPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	creator := &testInvoiceCreator{
		invoice: &invoices.Invoice{
			PaymentRequest: []byte("lnrtest1swap"),
		},
	}
	serverPubKey := serverPriv.PubKey().SerializeCompressed()
	cfg := &VHTLCConfig{
		RefundLocktime:                       300,
		UnilateralClaimDelay:                 12,
		UnilateralRefundDelay:                24,
		UnilateralRefundWithoutReceiverDelay: 36,
		SwapServerPubkey:                     serverPubKey,
	}
	ackErr := errors.New("temporary ack failure")
	serverConn := &testSwapServerConn{
		hint: &RouteHint{
			NodeID:          serverPubKey,
			ChannelID:       99,
			FeeBaseMsat:     1,
			FeePropPpm:      2,
			CltvExpiryDelta: 40,
		},
		cfg: cfg,
		ackErrs: []error{
			ackErr,
		},
		ackCursor: 12,
	}

	daemonConn := &testDaemonConn{
		identityKey: clientPriv.PubKey(),
		operatorKey: operatorPriv.PubKey(),
		blockHeight: 100,
	}

	client := NewSwapClientWithStore(
		serverConn, daemonConn, nil, creator, store,
	)
	useTestOnionDecoder(client, 42_000)
	client.waitPollInterval = time.Millisecond

	session, err := client.StartReceiveViaLightning(
		t.Context(), btcutil.Amount(42_000),
	)
	require.NoError(t, err)

	err = session.waitForHTLCEvent(t.Context())
	require.ErrorIs(t, err, ackErr)
	require.Equal(t, ReceiveStateHTLCEventAccepted, session.State())
	require.EqualValues(t, 12, session.pendingHTLCAckCursor)
	require.Equal(t, 1, serverConn.waitCalls)
	require.Equal(t, 1, serverConn.ackCalls)
	require.Equal(t, uint64(12), serverConn.lastAckCursor)
	require.Zero(t, serverConn.serverAckCalls)

	resumeServer := &testSwapServerConn{
		waitErr: errors.New("unexpected mailbox wait"),
	}
	resumedClient := NewSwapClientWithStore(
		resumeServer, daemonConn, nil, creator, store,
	)
	resumedClient.waitPollInterval = time.Millisecond

	resumed, err := resumedClient.ResumeReceiveViaLightning(
		t.Context(), session.PaymentHash,
	)
	require.NoError(t, err)
	require.Equal(t, ReceiveStateHTLCEventAccepted, resumed.State())
	require.EqualValues(t, 12, resumed.pendingHTLCAckCursor)

	daemonConn.vhtlc = &VTXOInfo{
		Outpoint:  "resume-txid:1",
		AmountSat: 42_000,
	}

	outpoint, amount, err := resumed.WaitForFunding(t.Context())
	require.NoError(t, err)
	require.Equal(t, "resume-txid:1", outpoint)
	require.EqualValues(t, 42_000, amount)
	require.Zero(t, resumeServer.waitCalls)
	require.Equal(t, 1, resumeServer.ackCalls)
	require.Equal(t, uint64(12), resumeServer.lastAckCursor)
	require.Equal(t, 1, resumeServer.serverAckCalls)
	require.Equal(t, session.PaymentHash, resumeServer.lastServerAckHash)
	require.True(
		t,
		resumed.clientPubKey.IsEqual(resumeServer.lastServerAckPubkey),
	)
	require.Zero(t, resumed.pendingHTLCAckCursor)

	reloaded, err := resumedClient.ResumeReceiveViaLightning(
		t.Context(), session.PaymentHash,
	)
	require.NoError(t, err)
	require.Zero(t, reloaded.pendingHTLCAckCursor)
}

// TestReceiveSessionRetriesAcceptedHTLCServerAckOnResume asserts server-side
// ACK errors after mailbox cursor ACK are retried from the durable accepted
// event state. This is the client's crash-safe boundary for telling the swap
// server it can now fund the vHTLC.
func TestReceiveSessionRetriesAcceptedHTLCServerAckOnResume(t *testing.T) {
	t.Parallel()

	store := newTestSwapStore(t)

	clientPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	serverPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	creator := &testInvoiceCreator{
		invoice: &invoices.Invoice{
			PaymentRequest: []byte("lnrtest1swap"),
		},
	}
	serverPubKey := serverPriv.PubKey().SerializeCompressed()
	cfg := &VHTLCConfig{
		RefundLocktime:                       300,
		UnilateralClaimDelay:                 12,
		UnilateralRefundDelay:                24,
		UnilateralRefundWithoutReceiverDelay: 36,
		SwapServerPubkey:                     serverPubKey,
	}
	serverAckErr := errors.New("temporary server ack failure")
	serverConn := &testSwapServerConn{
		hint: &RouteHint{
			NodeID:          serverPubKey,
			ChannelID:       99,
			FeeBaseMsat:     1,
			FeePropPpm:      2,
			CltvExpiryDelta: 40,
		},
		cfg: cfg,
		serverAckErrs: []error{
			serverAckErr,
		},
		ackCursor: 12,
	}

	daemonConn := &testDaemonConn{
		identityKey: clientPriv.PubKey(),
		operatorKey: operatorPriv.PubKey(),
		blockHeight: 100,
	}

	client := NewSwapClientWithStore(
		serverConn, daemonConn, nil, creator, store,
	)
	useTestOnionDecoder(client, 42_000)
	client.waitPollInterval = time.Millisecond

	session, err := client.StartReceiveViaLightning(
		t.Context(), btcutil.Amount(42_000),
	)
	require.NoError(t, err)

	err = session.waitForHTLCEvent(t.Context())
	require.ErrorIs(t, err, serverAckErr)
	require.Equal(t, ReceiveStateHTLCEventAccepted, session.State())
	require.EqualValues(t, 12, session.pendingHTLCAckCursor)
	require.Equal(t, 1, serverConn.waitCalls)
	require.Equal(t, 1, serverConn.ackCalls)
	require.Equal(t, 1, serverConn.serverAckCalls)
	require.Equal(t, session.PaymentHash, serverConn.lastServerAckHash)
	require.True(
		t, session.clientPubKey.IsEqual(serverConn.lastServerAckPubkey),
	)

	resumeServer := &testSwapServerConn{
		waitErr: errors.New("unexpected mailbox wait"),
	}
	resumedClient := NewSwapClientWithStore(
		resumeServer, daemonConn, nil, creator, store,
	)
	resumedClient.waitPollInterval = time.Millisecond

	resumed, err := resumedClient.ResumeReceiveViaLightning(
		t.Context(), session.PaymentHash,
	)
	require.NoError(t, err)
	require.Equal(t, ReceiveStateHTLCEventAccepted, resumed.State())
	require.EqualValues(t, 12, resumed.pendingHTLCAckCursor)

	daemonConn.vhtlc = &VTXOInfo{
		Outpoint:  "resume-txid:1",
		AmountSat: 42_000,
	}

	outpoint, amount, err := resumed.WaitForFunding(t.Context())
	require.NoError(t, err)
	require.Equal(t, "resume-txid:1", outpoint)
	require.EqualValues(t, 42_000, amount)
	require.Zero(t, resumeServer.waitCalls)
	require.Equal(t, 1, resumeServer.ackCalls)
	require.Equal(t, 1, resumeServer.serverAckCalls)
	require.Zero(t, resumed.pendingHTLCAckCursor)
}

// TestReceiveSessionClassifiesOutSwapServerAckStatus verifies the receiver
// keeps retrying server ACK statuses that mean "not ready yet", but stops when
// the swap server authoritatively rejects the ACK for a permanent reason.
func TestReceiveSessionClassifiesOutSwapServerAckStatus(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		code      codes.Code
		wantState ReceiveState
	}{
		{
			name:      "not published retryable",
			code:      codes.FailedPrecondition,
			wantState: ReceiveStateHTLCEventAccepted,
		},
		{
			name:      "missing swap terminal",
			code:      codes.NotFound,
			wantState: ReceiveStateFailed,
		},
	}

	for _, test := range tests {
		test := test

		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			store := newTestSwapStore(t)

			clientPriv, err := btcec.NewPrivateKey()
			require.NoError(t, err)

			operatorPriv, err := btcec.NewPrivateKey()
			require.NoError(t, err)

			serverPriv, err := btcec.NewPrivateKey()
			require.NoError(t, err)

			creator := &testInvoiceCreator{
				invoice: &invoices.Invoice{
					PaymentRequest: []byte("lnrtest1swap"),
				},
			}
			serverPubKey := serverPriv.
				PubKey().
				SerializeCompressed()
			cfg := &VHTLCConfig{
				RefundLocktime:        300,
				UnilateralClaimDelay:  12,
				UnilateralRefundDelay: 24,
			}
			cfg.UnilateralRefundWithoutReceiverDelay = 36
			cfg.SwapServerPubkey = serverPubKey
			serverConn := &testSwapServerConn{
				hint: &RouteHint{
					NodeID:          serverPubKey,
					ChannelID:       99,
					FeeBaseMsat:     1,
					FeePropPpm:      2,
					CltvExpiryDelta: 40,
				},
				cfg: cfg,
				serverAckErr: status.Error(
					test.code, "ack rejected",
				),
				ackCursor: 12,
			}
			daemonConn := &testDaemonConn{
				identityKey: clientPriv.PubKey(),
				operatorKey: operatorPriv.PubKey(),
				blockHeight: 100,
			}

			client := NewSwapClientWithStore(
				serverConn, daemonConn, nil, creator, store,
			)
			useTestOnionDecoder(client, 42_000)
			client.waitPollInterval = time.Millisecond

			session, err := client.StartReceiveViaLightning(
				t.Context(), btcutil.Amount(42_000),
			)
			require.NoError(t, err)

			_, _, err = session.WaitForFunding(t.Context())
			require.Error(t, err)
			require.ErrorContains(t, err, "ack rejected")
			require.Equal(t, test.wantState, session.State())
			require.Equal(t, 1, serverConn.serverAckCalls)
		})
	}
}

// TestReceiveSessionExpiresAtRefundLocktimeWithoutFunding asserts a resumed
// receive does not wait for the longer invoice deadline after the server-side
// refund window has opened and no live vHTLC can still be claimed.
func TestReceiveSessionExpiresAtRefundLocktimeWithoutFunding(t *testing.T) {
	t.Parallel()

	store := newTestSwapStore(t)

	clientPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	serverPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	creator := &testInvoiceCreator{
		invoice: &invoices.Invoice{
			PaymentRequest: []byte("lnrtest1swap"),
		},
	}
	serverPubKey := serverPriv.PubKey().SerializeCompressed()

	serverConn := &testSwapServerConn{
		hint: &RouteHint{
			NodeID:          serverPubKey,
			ChannelID:       99,
			FeeBaseMsat:     1,
			FeePropPpm:      2,
			CltvExpiryDelta: 40,
		},
		cfg: &VHTLCConfig{
			RefundLocktime:                       144,
			UnilateralClaimDelay:                 12,
			UnilateralRefundDelay:                24,
			UnilateralRefundWithoutReceiverDelay: 36,
			SwapServerPubkey:                     serverPubKey,
		},
	}

	daemonConn := &testDaemonConn{
		identityKey: clientPriv.PubKey(),
		operatorKey: operatorPriv.PubKey(),
	}

	client := NewSwapClientWithStore(
		serverConn, daemonConn, nil, creator, store,
	)
	useTestOnionDecoder(client, 42_000)
	client.waitPollInterval = time.Millisecond

	session, err := client.StartReceiveViaLightning(
		t.Context(), btcutil.Amount(42_000),
	)
	require.NoError(t, err)
	acceptTestOutSwapHtlcEvent(t, client, session, *serverConn.cfg)

	daemonConn.blockHeight = 143

	resumed, err := client.ResumeReceiveViaLightning(
		t.Context(), session.PaymentHash,
	)
	require.NoError(t, err)
	require.Equal(t, ReceiveStateHTLCEventAccepted, resumed.State())

	_, _, err = resumed.WaitForFunding(t.Context())
	require.ErrorIs(t, err, errSwapExpired)
	require.ErrorContains(
		t, err, "refund locktime 144 is imminent or reached",
	)
	require.Equal(t, ReceiveStateExpired, resumed.State())

	reloaded, err := client.ResumeReceiveViaLightning(
		t.Context(), session.PaymentHash,
	)
	require.NoError(t, err)
	require.Equal(t, ReceiveStateExpired, reloaded.State())

	_, err = reloaded.Wait(t.Context())
	require.ErrorIs(t, err, errSwapExpired)
}

// TestReceiveSessionExpiresUnpaidInvoiceAtDeadline asserts an unpaid receive
// stops waiting for the mailbox event once the persisted invoice deadline
// elapses.
func TestReceiveSessionExpiresUnpaidInvoiceAtDeadline(t *testing.T) {
	t.Parallel()

	store := newTestSwapStore(t)

	clientPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	serverPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	creator := &testInvoiceCreator{
		invoice: &invoices.Invoice{
			PaymentRequest: []byte("lnrtest1swap"),
		},
	}
	serverPubKey := serverPriv.PubKey().SerializeCompressed()
	serverConn := &testSwapServerConn{
		hint: &RouteHint{
			NodeID:          serverPubKey,
			ChannelID:       99,
			FeeBaseMsat:     1,
			FeePropPpm:      2,
			CltvExpiryDelta: 40,
		},
		cfg: &VHTLCConfig{
			RefundLocktime:                       300,
			UnilateralClaimDelay:                 12,
			UnilateralRefundDelay:                24,
			UnilateralRefundWithoutReceiverDelay: 36,
			SwapServerPubkey:                     serverPubKey,
		},
	}
	daemonConn := &testDaemonConn{
		identityKey: clientPriv.PubKey(),
		operatorKey: operatorPriv.PubKey(),
	}

	client := NewSwapClientWithStore(
		serverConn, daemonConn, nil, creator, store,
	)
	client.outEvents = &blockingOutSwapEventReceiver{}
	useTestOnionDecoder(client, 42_000)

	session, err := client.StartReceiveViaLightning(
		t.Context(), btcutil.Amount(42_000),
	)
	require.NoError(t, err)
	deadline := time.Now().Add(-time.Second)
	require.NoError(
		t,
		session.mutateAndPersist(
			t.Context(),
			func() error {
				session.deadline = deadline

				return nil
			},
		),
	)
	// Keep the client's fake clock before the persisted deadline so the
	// test takes the invoice-deadline branch, while the real context
	// deadline is already elapsed. This avoids a millisecond-scale
	// wall-clock race.
	client.now = func() time.Time {
		return deadline.Add(-time.Second)
	}

	_, err = session.Wait(t.Context())
	require.ErrorIs(t, err, errSwapExpired)
	require.Equal(t, ReceiveStateExpired, session.State())

	resumed, err := client.ResumeReceiveViaLightning(
		t.Context(), session.PaymentHash,
	)
	require.NoError(t, err)
	require.Equal(t, ReceiveStateExpired, resumed.State())

	pending, err := client.ListPendingReceiveSessions(t.Context())
	require.NoError(t, err)
	require.Empty(t, pending)
}

// TestReceiveSessionOverdueInvoiceAcceptsDeliveredEvent asserts an already
// delivered mailbox event wins over the invoice deadline during resume.
func TestReceiveSessionOverdueInvoiceAcceptsDeliveredEvent(t *testing.T) {
	t.Parallel()

	store := newTestSwapStore(t)

	clientPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	serverPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	creator := &testInvoiceCreator{
		invoice: &invoices.Invoice{
			PaymentRequest: []byte("lnrtest1swap"),
		},
	}
	serverPubKey := serverPriv.PubKey().SerializeCompressed()
	serverConn := &testSwapServerConn{
		hint: &RouteHint{
			NodeID:          serverPubKey,
			ChannelID:       99,
			FeeBaseMsat:     1,
			FeePropPpm:      2,
			CltvExpiryDelta: 40,
		},
		cfg: &VHTLCConfig{
			RefundLocktime:                       300,
			UnilateralClaimDelay:                 12,
			UnilateralRefundDelay:                24,
			UnilateralRefundWithoutReceiverDelay: 36,
			SwapServerPubkey:                     serverPubKey,
		},
	}
	daemonConn := &testDaemonConn{
		identityKey: clientPriv.PubKey(),
		operatorKey: operatorPriv.PubKey(),
	}

	client := NewSwapClientWithStore(
		serverConn, daemonConn, nil, creator, store,
	)
	// Expire the polling context synchronously. The cached event is
	// already delivered, so acceptance must use the caller's context.
	client.overdueReceivePollWindow = 0
	useTestOnionDecoder(client, 42_000)

	session, err := client.StartReceiveViaLightning(
		t.Context(), btcutil.Amount(42_000),
	)
	require.NoError(t, err)
	require.NoError(
		t,
		session.mutateAndPersist(
			t.Context(),
			func() error {
				session.deadline = time.Now().Add(-time.Second)

				return nil
			},
		),
	)

	resumed, err := client.ResumeReceiveViaLightning(
		t.Context(), session.PaymentHash,
	)
	require.NoError(t, err)
	require.Equal(t, ReceiveStateInvoiceCreated, resumed.State())

	// A backend failure during acceptance must stay retryable even though
	// the already-delivered event outlived the polling deadline.
	daemonConn.blockHeightErr = errors.New("block height unavailable")
	err = resumed.waitForHTLCEvent(t.Context())
	require.ErrorContains(t, err, "block height unavailable")
	require.NotErrorIs(t, err, errSwapExpired)
	require.Equal(t, ReceiveStateInvoiceCreated, resumed.State())
	daemonConn.blockHeightErr = nil

	err = resumed.waitForHTLCEvent(t.Context())
	require.NoError(t, err)
	require.Equal(t, ReceiveStateHTLCEventAccepted, resumed.State())
}

// TestReceiveSessionFailsOnAmountMismatch asserts the client stops with an
// ordinary terminal failure when the funded vHTLC amount does not match the
// amount it expected.
func TestReceiveSessionFailsOnAmountMismatch(t *testing.T) {
	t.Parallel()

	store := newTestSwapStore(t)

	clientPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	serverPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	creator := &testInvoiceCreator{
		invoice: &invoices.Invoice{
			PaymentRequest: []byte("lnrtest1swap"),
		},
	}
	serverPubKey := serverPriv.PubKey().SerializeCompressed()

	serverConn := &testSwapServerConn{
		hint: &RouteHint{
			NodeID:          serverPubKey,
			ChannelID:       99,
			FeeBaseMsat:     1,
			FeePropPpm:      2,
			CltvExpiryDelta: 40,
		},
		cfg: &VHTLCConfig{
			RefundLocktime:                       300,
			UnilateralClaimDelay:                 12,
			UnilateralRefundDelay:                24,
			UnilateralRefundWithoutReceiverDelay: 36,
			SwapServerPubkey:                     serverPubKey,
		},
	}

	daemonConn := &testDaemonConn{
		identityKey: clientPriv.PubKey(),
		operatorKey: operatorPriv.PubKey(),
		blockHeight: 100,
		vhtlc: &VTXOInfo{
			Outpoint:  "funding:0",
			AmountSat: 41_999,
		},
	}

	client := NewSwapClientWithStore(
		serverConn, daemonConn, nil, creator, store,
	)
	useTestOnionDecoder(client, 42_000)
	client.waitPollInterval = time.Millisecond

	session, err := client.StartReceiveViaLightning(
		t.Context(), btcutil.Amount(42_000),
	)
	require.NoError(t, err)

	_, err = session.Wait(t.Context())
	require.ErrorContains(t, err, "does not match expected vHTLC amount")

	resumed, err := client.ResumeReceiveViaLightning(
		t.Context(), session.PaymentHash,
	)
	require.NoError(t, err)
	require.Equal(t, ReceiveStateFailed, resumed.State())
	require.Contains(
		t, resumed.TerminalReason(),
		"does not match expected vHTLC amount",
	)
	require.Empty(t, resumed.InterventionReason())
	require.Equal(t, "funding:0", resumed.vhtlcOutpoint)
	require.EqualValues(t, 41_999, resumed.vhtlcAmount)
}

// TestReceiveSessionWaitReconcilesBeforeExpiry asserts a funded vHTLC wins over
// the local receive deadline so index lag does not falsely expire the session.
func TestReceiveSessionWaitReconcilesBeforeExpiry(t *testing.T) {
	t.Parallel()

	clientPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	serverPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	creator := &testInvoiceCreator{
		invoice: &invoices.Invoice{
			PaymentRequest: []byte("lnrtest1swap"),
		},
	}
	serverPubKey := serverPriv.PubKey().SerializeCompressed()
	serverConn := &testSwapServerConn{
		hint: &RouteHint{
			NodeID:          serverPubKey,
			ChannelID:       99,
			FeeBaseMsat:     1,
			FeePropPpm:      2,
			CltvExpiryDelta: 40,
		},
		cfg: &VHTLCConfig{
			RefundLocktime:                       300,
			UnilateralClaimDelay:                 12,
			UnilateralRefundDelay:                24,
			UnilateralRefundWithoutReceiverDelay: 36,
			SwapServerPubkey:                     serverPubKey,
		},
	}
	daemonConn := &testDaemonConn{
		oorSession:  completedClaimOOR(),
		identityKey: clientPriv.PubKey(),
		operatorKey: operatorPriv.PubKey(),
		blockHeight: 100,
		vhtlc: &VTXOInfo{
			Outpoint:  "funding:0",
			AmountSat: 42_000,
		},
		receiveInfo: &ReceiveInfo{
			PkScript: []byte{
				0x51,
			},
			PubKeyXOnly: schnorr.SerializePubKey(
				clientPriv.PubKey(),
			),
		},
		sendSessionID: "claim-session",
	}

	client := NewSwapClient(serverConn, daemonConn, nil, creator)
	useTestOnionDecoder(client, 42_000)
	session, err := client.StartReceiveViaLightning(
		t.Context(), btcutil.Amount(42_000),
	)
	require.NoError(t, err)
	session.deadline = time.Now().Add(-time.Second)

	result, err := session.Wait(t.Context())
	require.NoError(t, err)
	require.Equal(t, "funding:0", result.VTXOOutpoint)
	require.EqualValues(t, 42_000, result.AmountSat)
}

// TestReceiveSessionClaimBeforeHTLCEventFailsClearly asserts manual claims
// cannot proceed before mailbox metadata identifies the concrete vHTLC.
func TestReceiveSessionClaimBeforeHTLCEventFailsClearly(t *testing.T) {
	t.Parallel()

	store := newTestSwapStore(t)

	clientPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	serverPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	creator := &testInvoiceCreator{
		invoice: &invoices.Invoice{
			PaymentRequest: []byte("lnrtest1swap"),
		},
	}
	serverPubKey := serverPriv.PubKey().SerializeCompressed()
	serverConn := &testSwapServerConn{
		hint: &RouteHint{
			NodeID:          serverPubKey,
			ChannelID:       99,
			FeeBaseMsat:     1,
			FeePropPpm:      2,
			CltvExpiryDelta: 40,
		},
		cfg: &VHTLCConfig{
			RefundLocktime:                       300,
			UnilateralClaimDelay:                 12,
			UnilateralRefundDelay:                24,
			UnilateralRefundWithoutReceiverDelay: 36,
			SwapServerPubkey:                     serverPubKey,
		},
	}
	daemonConn := &testDaemonConn{
		identityKey: clientPriv.PubKey(),
		operatorKey: operatorPriv.PubKey(),
		blockHeight: 100,
		receiveInfo: &ReceiveInfo{
			PkScript: []byte{
				0x51,
			},
			PubKeyXOnly: schnorr.SerializePubKey(
				clientPriv.PubKey(),
			),
		},
		sendSessionID: "claim-session",
	}

	client := NewSwapClientWithStore(
		serverConn, daemonConn, nil, creator, store,
	)
	useTestOnionDecoder(client, 42_000)
	session, err := client.StartReceiveViaLightning(
		t.Context(), btcutil.Amount(42_000),
	)
	require.NoError(t, err)

	_, err = session.Claim(t.Context(), "funding:0", 42_000)
	require.ErrorContains(
		t, err, "before out-swap HTLC event is accepted",
	)
	require.Equal(t, ReceiveStateInvoiceCreated, session.State())
	require.Zero(t, daemonConn.sendCustomCalls)
}

// TestReceiveSessionClaimFailsOnAmountMismatch asserts manual claims use the
// same amount guard as automatic funding observation after the HTLC event is
// accepted.
func TestReceiveSessionClaimFailsOnAmountMismatch(t *testing.T) {
	t.Parallel()

	store := newTestSwapStore(t)

	clientPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	serverPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	creator := &testInvoiceCreator{
		invoice: &invoices.Invoice{
			PaymentRequest: []byte("lnrtest1swap"),
		},
	}
	serverPubKey := serverPriv.PubKey().SerializeCompressed()
	cfg := VHTLCConfig{
		RefundLocktime:                       300,
		UnilateralClaimDelay:                 12,
		UnilateralRefundDelay:                24,
		UnilateralRefundWithoutReceiverDelay: 36,
		SwapServerPubkey:                     serverPubKey,
	}
	serverConn := &testSwapServerConn{
		hint: &RouteHint{
			NodeID:          serverPubKey,
			ChannelID:       99,
			FeeBaseMsat:     1,
			FeePropPpm:      2,
			CltvExpiryDelta: 40,
		},
		cfg: &cfg,
	}
	daemonConn := &testDaemonConn{
		identityKey: clientPriv.PubKey(),
		operatorKey: operatorPriv.PubKey(),
		blockHeight: 100,
		receiveInfo: &ReceiveInfo{
			PkScript: []byte{
				0x51,
			},
			PubKeyXOnly: schnorr.SerializePubKey(
				clientPriv.PubKey(),
			),
		},
		sendSessionID: "claim-session",
	}

	client := NewSwapClientWithStore(
		serverConn, daemonConn, nil, creator, store,
	)
	useTestOnionDecoder(client, 42_000)
	session, err := client.StartReceiveViaLightning(
		t.Context(), btcutil.Amount(42_000),
	)
	require.NoError(t, err)
	acceptTestOutSwapHtlcEvent(t, client, session, cfg)

	_, err = session.Claim(t.Context(), "funding:0", 41_999)
	require.ErrorContains(t, err, "does not match expected vHTLC amount")
	require.Equal(t, ReceiveStateFailed, session.State())
	require.Contains(
		t, session.TerminalReason(),
		"does not match expected vHTLC amount",
	)
	require.Empty(t, session.InterventionReason())
	require.Zero(t, daemonConn.sendCustomCalls)
}

// TestReceiveSessionFreshClaimBoundsSpentLookup asserts the first claim attempt
// does not spend the caller's whole context on optional duplicate-claim
// reconciliation.
func TestReceiveSessionFreshClaimBoundsSpentLookup(t *testing.T) {
	t.Parallel()

	senderPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	receiverPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	preimage, err := NewPreimage()
	require.NoError(t, err)

	policy, err := arkscript.NewVHTLCPolicy(arkscript.VHTLCOpts{
		Sender:   senderPriv.PubKey(),
		Receiver: receiverPriv.PubKey(),
		Server:   operatorPriv.PubKey(),
		PreimageHash: lntypes.Hash(
			sha256.Sum256(preimage[:]),
		),
		RefundLocktime:                       300,
		UnilateralClaimDelay:                 12,
		UnilateralRefundDelay:                24,
		UnilateralRefundWithoutReceiverDelay: 36,
	})
	require.NoError(t, err)

	policyTemplate, err := encodeVHTLCPolicyTemplate(policy)
	require.NoError(t, err)

	pkScript, err := policy.PkScript()
	require.NoError(t, err)

	daemonConn := &testDaemonConn{
		oorSession:  completedClaimOOR(),
		blockHeight: 100,
		receiveInfo: &ReceiveInfo{
			PkScript: []byte{
				0x51,
			},
			PubKeyXOnly: schnorr.SerializePubKey(
				receiverPriv.PubKey(),
			),
		},
		sendSessionID:  "claim-session",
		spentLookupErr: context.DeadlineExceeded,
	}

	client := NewSwapClient(nil, daemonConn, nil, nil)
	session := &ReceiveSession{
		client:              client,
		state:               ReceiveStateVHTLCFunded,
		Preimage:            preimage,
		PaymentHash:         preimage.Hash(),
		clientPubKey:        receiverPriv.PubKey(),
		swapServerPubKey:    senderPriv.PubKey(),
		operatorPubKey:      operatorPriv.PubKey(),
		vhtlcPolicy:         policy,
		vhtlcPolicyTemplate: policyTemplate,
		vhtlcPkScript:       pkScript,
		vhtlcConfig: VHTLCConfig{
			RefundLocktime: 300,
		},
		vhtlcOutpoint: "funding:0",
		vhtlcAmount:   42_000,
	}

	_, err = session.Claim(t.Context(), "funding:0", 42_000)
	require.NoError(t, err)
	require.Equal(t, ReceiveStateCompleted, session.State())
	require.Equal(t, 1, daemonConn.sendCustomCalls)
	require.Equal(t, 1, daemonConn.spentLookupCalls)
	require.Equal(t, 1, daemonConn.armRecoveryCalls)
	require.Equal(
		t, recoveryDirectionReceive, daemonConn.lastArmRecovery.
			GetDirection(),
	)
	require.Equal(
		t, recoveryActionClaim, daemonConn.lastArmRecovery.
			GetAction(),
	)
	require.Equal(
		t, "funding:0", daemonConn.lastArmRecovery.
			GetVtxoOutpoint(),
	)
	require.Equal(
		t, int32(300), daemonConn.lastArmRecovery.
			GetRefundLocktime(),
	)
	require.Equal(t, 1, daemonConn.cancelCalls)
}

// TestReceiveSessionClaimFollowsRefreshedLiveVHTLC verifies a delayed receive
// claim does not keep spending the original vHTLC outpoint after a cooperative
// refresh. Refresh preserves the vHTLC script and amount but creates a new live
// output, so the claim path must re-resolve the live script before submitting
// the custom-input spend.
func TestReceiveSessionClaimFollowsRefreshedLiveVHTLC(t *testing.T) {
	t.Parallel()

	senderPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	receiverPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	preimage, err := NewPreimage()
	require.NoError(t, err)

	policy, err := arkscript.NewVHTLCPolicy(arkscript.VHTLCOpts{
		Sender:   senderPriv.PubKey(),
		Receiver: receiverPriv.PubKey(),
		Server:   operatorPriv.PubKey(),
		PreimageHash: lntypes.Hash(
			sha256.Sum256(preimage[:]),
		),
		RefundLocktime:                       300,
		UnilateralClaimDelay:                 12,
		UnilateralRefundDelay:                24,
		UnilateralRefundWithoutReceiverDelay: 36,
	})
	require.NoError(t, err)

	policyTemplate, err := encodeVHTLCPolicyTemplate(policy)
	require.NoError(t, err)

	pkScript, err := policy.PkScript()
	require.NoError(t, err)

	refreshed := &VTXOInfo{
		Outpoint:  "refreshed:0",
		AmountSat: 42_000,
		PkScript:  pkScript,
	}
	daemonConn := &testDaemonConn{
		oorSession: completedClaimOOR(),
		// The full unilateral window is already closed here, but the
		// cooperative claim remains uncontested until height 300.
		blockHeight: 205,
		receiveInfo: &ReceiveInfo{
			PkScript: []byte{
				0x51,
			},
			PubKeyXOnly: schnorr.SerializePubKey(
				receiverPriv.PubKey(),
			),
		},
		sendSessionID: "claim-session",
		liveByPkScript: map[string]*VTXOInfo{
			hex.EncodeToString(pkScript): refreshed,
		},
	}

	client := NewSwapClient(nil, daemonConn, nil, nil)
	session := &ReceiveSession{
		client:              client,
		state:               ReceiveStateVHTLCFunded,
		Preimage:            preimage,
		PaymentHash:         preimage.Hash(),
		clientPubKey:        receiverPriv.PubKey(),
		swapServerPubKey:    senderPriv.PubKey(),
		operatorPubKey:      operatorPriv.PubKey(),
		vhtlcPolicy:         policy,
		vhtlcPolicyTemplate: policyTemplate,
		vhtlcPkScript:       pkScript,
		vhtlcConfig: VHTLCConfig{
			RefundLocktime: 300,
		},
		vhtlcOutpoint: "original:0",
		vhtlcAmount:   43_000,
	}

	result, err := session.Claim(t.Context(), "original:0", 42_000)
	require.NoError(t, err)
	require.Equal(t, ReceiveStateCompleted, session.State())
	require.Equal(t, refreshed.Outpoint, result.VTXOOutpoint)
	require.Equal(t, refreshed.Outpoint, session.vhtlcOutpoint)
	require.Equal(t, 1, daemonConn.sendCustomCalls)
	require.Len(t, daemonConn.lastClaimInput, 1)
	require.Equal(
		t, refreshed.Outpoint, daemonConn.lastClaimInput[0].Outpoint,
	)
	require.Equal(
		t, refreshed.AmountSat, daemonConn.lastClaimInput[0].AmountSat,
	)
}

// TestReceiveSessionFreshClaimBoundsSpentLookupGRPCDeadline mirrors
// TestReceiveSessionFreshClaimBoundsSpentLookup but the daemon returns the
// gRPC status form of DeadlineExceeded rather than context.DeadlineExceeded.
// The bounded reconcile must still swallow it so the bounded check stays
// agnostic to the wire encoding the caller's transport happens to use.
func TestReceiveSessionFreshClaimBoundsSpentLookupGRPCDeadline(t *testing.T) {
	t.Parallel()

	senderPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	receiverPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	preimage, err := NewPreimage()
	require.NoError(t, err)

	policy, err := arkscript.NewVHTLCPolicy(arkscript.VHTLCOpts{
		Sender:   senderPriv.PubKey(),
		Receiver: receiverPriv.PubKey(),
		Server:   operatorPriv.PubKey(),
		PreimageHash: lntypes.Hash(
			sha256.Sum256(preimage[:]),
		),
		RefundLocktime:                       300,
		UnilateralClaimDelay:                 12,
		UnilateralRefundDelay:                24,
		UnilateralRefundWithoutReceiverDelay: 36,
	})
	require.NoError(t, err)

	policyTemplate, err := encodeVHTLCPolicyTemplate(policy)
	require.NoError(t, err)

	pkScript, err := policy.PkScript()
	require.NoError(t, err)

	grpcDeadline := status.Error(
		codes.DeadlineExceeded, context.DeadlineExceeded.Error(),
	)

	daemonConn := &testDaemonConn{
		oorSession:  completedClaimOOR(),
		blockHeight: 100,
		receiveInfo: &ReceiveInfo{
			PkScript: []byte{
				0x51,
			},
			PubKeyXOnly: schnorr.SerializePubKey(
				receiverPriv.PubKey(),
			),
		},
		sendSessionID: "claim-session",
		spentLookupErr: fmt.Errorf(
			"get indexed vtxo by script: %w", grpcDeadline,
		),
		spentLookupBlock: 50 * time.Millisecond,
	}

	client := NewSwapClient(nil, daemonConn, nil, nil)
	client.waitPollInterval = 5 * time.Millisecond

	session := &ReceiveSession{
		client:              client,
		state:               ReceiveStateVHTLCFunded,
		Preimage:            preimage,
		PaymentHash:         preimage.Hash(),
		clientPubKey:        receiverPriv.PubKey(),
		swapServerPubKey:    senderPriv.PubKey(),
		operatorPubKey:      operatorPriv.PubKey(),
		vhtlcPolicy:         policy,
		vhtlcPolicyTemplate: policyTemplate,
		vhtlcPkScript:       pkScript,
		vhtlcConfig: VHTLCConfig{
			RefundLocktime: 300,
		},
		vhtlcOutpoint: "funding:0",
		vhtlcAmount:   42_000,
	}

	_, err = session.Claim(t.Context(), "funding:0", 42_000)
	require.NoError(t, err)
	require.Equal(t, ReceiveStateCompleted, session.State())
	require.Equal(t, 1, daemonConn.sendCustomCalls)
	require.Equal(t, 1, daemonConn.spentLookupCalls)
}

// TestReceiveSessionWithholdsLateCooperativePreimage keeps a live funded
// hashlock pending without disclosing its preimage to a competing refund.
func TestReceiveSessionWithholdsLateCooperativePreimage(t *testing.T) {
	t.Parallel()

	senderPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	receiverPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	preimage, err := NewPreimage()
	require.NoError(t, err)

	policy, err := arkscript.NewVHTLCPolicy(arkscript.VHTLCOpts{
		Sender:   senderPriv.PubKey(),
		Receiver: receiverPriv.PubKey(),
		Server:   operatorPriv.PubKey(),
		PreimageHash: lntypes.Hash(
			sha256.Sum256(preimage[:]),
		),
		RefundLocktime:                       144,
		UnilateralClaimDelay:                 12,
		UnilateralRefundDelay:                24,
		UnilateralRefundWithoutReceiverDelay: 36,
	})
	require.NoError(t, err)

	policyTemplate, err := encodeVHTLCPolicyTemplate(policy)
	require.NoError(t, err)

	pkScript, err := policy.PkScript()
	require.NoError(t, err)

	daemonConn := &testDaemonConn{
		blockHeight: 144,
		identityKey: receiverPriv.PubKey(),
		operatorKey: operatorPriv.PubKey(),
		oorSession:  completedClaimOOR(),
		vhtlc: &VTXOInfo{
			Outpoint:  "funding:0",
			AmountSat: 42_000,
		},
		receiveInfo: &ReceiveInfo{
			PkScript: []byte{
				0x51,
			},
			PubKeyXOnly: schnorr.SerializePubKey(
				receiverPriv.PubKey(),
			),
		},
		sendSessionID: "claim-session",
	}

	client := NewSwapClient(nil, daemonConn, nil, nil)
	session := &ReceiveSession{
		client:              client,
		state:               ReceiveStateVHTLCFunded,
		Preimage:            preimage,
		PaymentHash:         preimage.Hash(),
		clientPubKey:        receiverPriv.PubKey(),
		swapServerPubKey:    senderPriv.PubKey(),
		operatorPubKey:      operatorPriv.PubKey(),
		vhtlcPolicy:         policy,
		vhtlcPolicyTemplate: policyTemplate,
		vhtlcPkScript:       pkScript,
		vhtlcConfig: VHTLCConfig{
			RefundLocktime:                       144,
			UnilateralClaimDelay:                 12,
			UnilateralRefundDelay:                24,
			UnilateralRefundWithoutReceiverDelay: 36,
		},
		vhtlcOutpoint: "funding:0",
		vhtlcAmount:   42_000,
	}

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	_, err = session.Claim(ctx, "funding:0", 42_000)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Equal(t, ReceiveStateClaimInitiated, session.State())
	require.Zero(t, daemonConn.sendCustomCalls)
	require.Zero(t, daemonConn.escalateCalls)
}

// TestReceiveSessionClaimRecoveryCompletionWinsAfterRefundLocktime asserts
// daemon-owned recovery can complete a receive session even after the
// cooperative claim locktime gate would otherwise expire new claim attempts.
func TestReceiveSessionClaimRecoveryCompletionWinsAfterRefundLocktime(
	t *testing.T) {

	t.Parallel()

	senderPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	receiverPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	preimage, err := NewPreimage()
	require.NoError(t, err)

	policy, err := arkscript.NewVHTLCPolicy(arkscript.VHTLCOpts{
		Sender:   senderPriv.PubKey(),
		Receiver: receiverPriv.PubKey(),
		Server:   operatorPriv.PubKey(),
		PreimageHash: lntypes.Hash(
			sha256.Sum256(preimage[:]),
		),
		RefundLocktime:                       144,
		UnilateralClaimDelay:                 12,
		UnilateralRefundDelay:                24,
		UnilateralRefundWithoutReceiverDelay: 36,
	})
	require.NoError(t, err)

	policyTemplate, err := encodeVHTLCPolicyTemplate(policy)
	require.NoError(t, err)

	pkScript, err := policy.PkScript()
	require.NoError(t, err)

	recoveryID := "claim-recovery"
	daemonConn := &testDaemonConn{
		blockHeight: 144,
		receiveInfo: &ReceiveInfo{
			PkScript: []byte{
				0x51,
			},
			PubKeyXOnly: schnorr.SerializePubKey(
				receiverPriv.PubKey(),
			),
		},
		statusResp: &waverpc.GetVHTLCRecoveryStatusResponse{
			Found: true,
			Status: &waverpc.VHTLCRecoveryStatus{
				RecoveryId: recoveryID,
				State:      recoveryStateCompleted,
			},
		},
	}

	client := NewSwapClient(nil, daemonConn, nil, nil)
	session := &ReceiveSession{
		client:              client,
		state:               ReceiveStateVHTLCFunded,
		Preimage:            preimage,
		PaymentHash:         preimage.Hash(),
		vhtlcPolicy:         policy,
		vhtlcPolicyTemplate: policyTemplate,
		vhtlcPkScript:       pkScript,
		vhtlcConfig: VHTLCConfig{
			RefundLocktime:                       144,
			UnilateralClaimDelay:                 12,
			UnilateralRefundDelay:                24,
			UnilateralRefundWithoutReceiverDelay: 36,
		},
		vhtlcOutpoint:   "funding:0",
		vhtlcAmount:     42_000,
		claimRecoveryID: recoveryID,
	}

	result, err := session.Claim(t.Context(), "funding:0", 42_000)
	require.NoError(t, err)
	require.Equal(t, ReceiveStateCompleted, session.State())
	require.Equal(t, "funding:0", result.VTXOOutpoint)
	require.Equal(t, recoveryID, daemonConn.lastStatus.GetRecoveryId())
	require.Equal(t, 1, daemonConn.statusCalls)
	require.Zero(t, daemonConn.sendCustomCalls)
}

// TestReceiveSessionClaimRejectsSpentVHTLCWithoutPreimage asserts the client
// does not submit a claim once the indexed vHTLC spend lacks the invoice
// preimage, and parks the swap for operator attention because that is the
// anomalous condition NeedsIntervention exists for.
func TestReceiveSessionClaimRejectsSpentVHTLCWithoutPreimage(t *testing.T) {
	t.Parallel()

	senderPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	receiverPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	preimage, err := NewPreimage()
	require.NoError(t, err)

	policy, err := arkscript.NewVHTLCPolicy(arkscript.VHTLCOpts{
		Sender:   senderPriv.PubKey(),
		Receiver: receiverPriv.PubKey(),
		Server:   operatorPriv.PubKey(),
		PreimageHash: lntypes.Hash(
			sha256.Sum256(preimage[:]),
		),
		RefundLocktime:                       300,
		UnilateralClaimDelay:                 12,
		UnilateralRefundDelay:                24,
		UnilateralRefundWithoutReceiverDelay: 36,
	})
	require.NoError(t, err)

	policyTemplate, err := encodeVHTLCPolicyTemplate(policy)
	require.NoError(t, err)

	pkScript, err := policy.PkScript()
	require.NoError(t, err)

	daemonConn := &testDaemonConn{
		blockHeight: 100,
		spentVTXO: &VTXOInfo{
			Outpoint:    "funding:0",
			AmountSat:   42_000,
			SpentByTxID: "refund-session",
		},
	}

	client := NewSwapClient(nil, daemonConn, nil, nil)
	session := &ReceiveSession{
		client:              client,
		state:               ReceiveStateVHTLCFunded,
		Preimage:            preimage,
		PaymentHash:         preimage.Hash(),
		vhtlcPolicy:         policy,
		vhtlcPolicyTemplate: policyTemplate,
		vhtlcPkScript:       pkScript,
		vhtlcConfig: VHTLCConfig{
			RefundLocktime: 300,
		},
		vhtlcOutpoint: "funding:0",
		vhtlcAmount:   42_000,
	}

	_, err = session.Claim(t.Context(), "funding:0", 42_000)
	require.ErrorIs(t, err, errReceiveVHTLCSpentWithoutPreimage)
	require.Equal(t, ReceiveStateNeedsIntervention, session.State())
	require.NotEmpty(t, session.InterventionReason())
	require.Zero(t, daemonConn.sendCustomCalls)
}

// TestReceiveSessionClaimIDPreventsDuplicateClaim asserts a resumed
// ClaimInitiated session with an accepted claim id completes without
// submitting another custom-input spend.
func TestReceiveSessionClaimIDPreventsDuplicateClaim(t *testing.T) {
	t.Parallel()

	store := newTestSwapStore(t)

	clientPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	serverPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	creator := &testInvoiceCreator{
		invoice: &invoices.Invoice{
			PaymentRequest: []byte("lnrtest1swap"),
		},
	}
	serverPubKey := serverPriv.PubKey().SerializeCompressed()
	serverConn := &testSwapServerConn{
		hint: &RouteHint{
			NodeID:          serverPubKey,
			ChannelID:       99,
			FeeBaseMsat:     1,
			FeePropPpm:      2,
			CltvExpiryDelta: 40,
		},
		cfg: &VHTLCConfig{
			RefundLocktime:                       300,
			UnilateralClaimDelay:                 12,
			UnilateralRefundDelay:                24,
			UnilateralRefundWithoutReceiverDelay: 36,
			SwapServerPubkey:                     serverPubKey,
		},
	}
	daemonConn := &testDaemonConn{
		oorSession:  completedClaimOOR(),
		identityKey: clientPriv.PubKey(),
		operatorKey: operatorPriv.PubKey(),
		blockHeight: 100,
	}

	client := NewSwapClientWithStore(
		serverConn, daemonConn, nil, creator, store,
	)
	useTestOnionDecoder(client, 42_000)
	session, err := client.StartReceiveViaLightning(
		t.Context(), btcutil.Amount(42_000),
	)
	require.NoError(t, err)
	acceptTestOutSwapHtlcEvent(t, client, session, *serverConn.cfg)
	err = session.mutateAndPersist(t.Context(), func() error {
		session.vhtlcOutpoint = "funding:0"
		session.vhtlcAmount = 42_000

		return session.transition(receiveEventVHTLCFunded)
	})
	require.NoError(t, err)
	err = session.mutateAndPersist(t.Context(), func() error {
		session.claimSessionID = "claim-session"

		return session.transition(receiveEventClaimInitiated)
	})
	require.NoError(t, err)

	resumed, err := client.ResumeReceiveViaLightning(
		t.Context(), session.PaymentHash,
	)
	require.NoError(t, err)
	result, err := resumed.Wait(t.Context())
	require.NoError(t, err)
	require.Equal(t, "funding:0", result.VTXOOutpoint)
	require.Zero(t, daemonConn.sendCustomCalls)
}

// TestReceiveSessionClaimReturnsLastSendError asserts claim retry exhaustion
// reports the daemon's last send error instead of a stale outer error.
func TestReceiveSessionClaimReturnsLastSendError(t *testing.T) {
	t.Parallel()

	senderPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	receiverPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	preimage, err := NewPreimage()
	require.NoError(t, err)

	policy, err := arkscript.NewVHTLCPolicy(arkscript.VHTLCOpts{
		Sender:   senderPriv.PubKey(),
		Receiver: receiverPriv.PubKey(),
		Server:   operatorPriv.PubKey(),
		PreimageHash: lntypes.Hash(
			sha256.Sum256(preimage[:]),
		),
		RefundLocktime:                       300,
		UnilateralClaimDelay:                 12,
		UnilateralRefundDelay:                24,
		UnilateralRefundWithoutReceiverDelay: 36,
	})
	require.NoError(t, err)

	policyTemplate, err := encodeVHTLCPolicyTemplate(policy)
	require.NoError(t, err)

	pkScript, err := policy.PkScript()
	require.NoError(t, err)

	sendErr := errors.New("daemon send failed")
	daemonConn := &testDaemonConn{
		receiveInfo: &ReceiveInfo{
			PkScript: []byte{
				0x51,
			},
			PubKeyXOnly: schnorr.SerializePubKey(
				receiverPriv.PubKey(),
			),
		},
		sendCustomErr: sendErr,
	}

	client := NewSwapClient(nil, daemonConn, nil, nil)
	client.claimMaxAttempts = 2
	client.claimRetryDelay = time.Nanosecond

	_, err = client.claimReceiveVHTLC(
		t.Context(), preimage.Hash(), preimage, policy, policyTemplate,
		pkScript, "funding:0", 42_000,
		schnorr.SerializePubKey(
			receiverPriv.PubKey(),
		),
	)
	require.ErrorIs(t, err, sendErr)
	require.ErrorContains(t, err, "claim vHTLC")
	require.NotContains(t, err.Error(), "<nil>")
	require.Equal(t, 2, daemonConn.sendCustomCalls)
}

// TestReceiveSessionAcksServerForCreditShapedInArkEvent verifies a
// credit-shaped in-ark event (the swap-server-funded leg of a credit-attach
// receive) is accepted against the session's route quote triplet and, unlike
// the legacy direct p2p rail, still sends the out-swap server ACK that gates
// the server's funding.
func TestReceiveSessionAcksServerForCreditShapedInArkEvent(t *testing.T) {
	t.Parallel()

	clientPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	serverPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	preimage := lntypes.Preimage{0xa, 0xb, 0xc}
	hash := preimage.Hash()
	serverConn := &testSwapServerConn{}
	daemonConn := &testDaemonConn{}
	client := NewSwapClient(serverConn, daemonConn, nil, nil)

	cfg := VHTLCConfig{
		RefundLocktime:                       300,
		UnilateralClaimDelay:                 12,
		UnilateralRefundDelay:                24,
		UnilateralRefundWithoutReceiverDelay: 36,
		SwapServerPubkey: serverPriv.PubKey().
			SerializeCompressed(),
	}

	ackCalls := 0
	client.outEvents = &testIncomingEventReceiver{
		notification: &IncomingVHTLCNotification{
			InArk: &InArkHtlcEvent{
				PaymentHash:        hash,
				AmountSat:          1_100,
				RequestedAmountSat: 300,
				AttachedCreditSat:  800,
				SenderPubkey:       serverPriv.PubKey(),
				VHTLCConfig:        cfg,
			},
			AckCursor: 25,
			Ack: func(context.Context) error {
				ackCalls++

				return nil
			},
		},
	}

	session := &ReceiveSession{
		client:            client,
		amountSat:         300,
		expectedVHTLCSat:  1_100,
		attachedCreditSat: 800,
		settlementType:    SettlementTypeMixed,
		state:             ReceiveStateInvoiceCreated,
		PaymentHash:       hash,
		clientPubKey:      clientPriv.PubKey(),
		operatorPubKey:    operatorPriv.PubKey(),
	}

	err = session.waitForHTLCEvent(t.Context())
	require.NoError(t, err)
	require.Equal(t, ReceiveStateHTLCEventAccepted, session.State())
	require.Equal(t, SettlementTypeInArk, session.settlementType)
	require.Equal(t, 1, ackCalls)
	require.Equal(t, 1, serverConn.serverAckCalls)
	require.Zero(t, session.pendingHTLCAckCursor)

	// The claim policy commits to the swap server as the vHTLC sender and
	// the Ark operator in the server slot, identical to the out-swap
	// shape.
	expected, err := arkscript.NewVHTLCPolicy(arkscript.VHTLCOpts{
		Sender:                serverPriv.PubKey(),
		Receiver:              clientPriv.PubKey(),
		Server:                operatorPriv.PubKey(),
		PreimageHash:          hash,
		RefundLocktime:        cfg.RefundLocktime,
		UnilateralClaimDelay:  cfg.UnilateralClaimDelay,
		UnilateralRefundDelay: cfg.UnilateralRefundDelay,
		UnilateralRefundWithoutReceiverDelay: cfg.
			UnilateralRefundWithoutReceiverDelay,
	})
	require.NoError(t, err)

	expectedScript, err := expected.PkScript()
	require.NoError(t, err)
	require.Equal(t, expectedScript, session.vhtlcPkScript)
}

// TestAcceptInArkHtlcEventRejectsMismatchedCreditShape verifies every leg of
// the credit-shaped triplet validation fails the session terminally on a
// mismatch against the route quote.
func TestAcceptInArkHtlcEventRejectsMismatchedCreditShape(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name              string
		attachedCreditSat uint64
		expectedVHTLCSat  uint64
		event             InArkHtlcEvent
		wantReason        string
	}{
		{
			name:              "requested amount mismatch",
			attachedCreditSat: 500,
			expectedVHTLCSat:  1_000,
			event: InArkHtlcEvent{
				AmountSat:          1_000,
				RequestedAmountSat: 400,
				AttachedCreditSat:  500,
			},
			wantReason: "requested amount 400 does not match",
		},
		{
			name:              "attached credit mismatch",
			attachedCreditSat: 500,
			expectedVHTLCSat:  1_000,
			event: InArkHtlcEvent{
				AmountSat:          1_000,
				RequestedAmountSat: 500,
				AttachedCreditSat:  600,
			},
			wantReason: "attached credit 600 does not match",
		},
		{
			name:              "padded amount mismatch",
			attachedCreditSat: 500,
			expectedVHTLCSat:  1_000,
			event: InArkHtlcEvent{
				AmountSat:          900,
				RequestedAmountSat: 500,
				AttachedCreditSat:  500,
			},
			wantReason: "does not match expected vHTLC amount",
		},
		{
			name: "credit shape against plain session",
			event: InArkHtlcEvent{
				AmountSat:          1_000,
				RequestedAmountSat: 500,
				AttachedCreditSat:  500,
			},
			wantReason: "without a credit-attach plan",
		},
	}

	for _, testCase := range testCases {
		testCase := testCase
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			senderPriv, err := btcec.NewPrivateKey()
			require.NoError(t, err)

			receiverPriv, err := btcec.NewPrivateKey()
			require.NoError(t, err)

			operatorPriv, err := btcec.NewPrivateKey()
			require.NoError(t, err)

			preimage := lntypes.Preimage{0xd, 0xe, 0xf}
			hash := preimage.Hash()
			session := &ReceiveSession{
				client: &SwapClient{
					daemon: &testDaemonConn{},
					log:    btclog.Disabled,
				},
				amountSat:         btcutil.Amount(500),
				attachedCreditSat: testCase.attachedCreditSat,
				expectedVHTLCSat:  testCase.expectedVHTLCSat,
				state:             ReceiveStateInvoiceCreated,
				PaymentHash:       hash,
				clientPubKey:      receiverPriv.PubKey(),
				operatorPubKey:    operatorPriv.PubKey(),
			}

			event := testCase.event
			event.PaymentHash = hash
			event.SenderPubkey = senderPriv.PubKey()
			event.VHTLCConfig = VHTLCConfig{
				RefundLocktime:                       900,
				UnilateralClaimDelay:                 5,
				UnilateralRefundDelay:                6,
				UnilateralRefundWithoutReceiverDelay: 7,
				SwapServerPubkey: senderPriv.PubKey().
					SerializeCompressed(),
			}

			err = session.acceptInArkHtlcEvent(
				t.Context(), &event, 0,
			)
			require.ErrorContains(t, err, testCase.wantReason)
			require.Equal(t, ReceiveStateFailed, session.State())
		})
	}
}

// TestRequestChannelIDAdvertisesInArkCreditByReceiver verifies the in-ark
// credit capability is only advertised when the wired event receiver can
// actually pull in-ark events; an out-swap-only receiver must not invite the
// server onto a rail it can never surface.
func TestRequestChannelIDAdvertisesInArkCreditByReceiver(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name      string
		outEvents OutSwapEventReceiver
		want      bool
	}{
		{
			name:      "incoming vhtlc receiver",
			outEvents: &testIncomingEventReceiver{},
			want:      true,
		},
		{
			name:      "out-swap only receiver",
			outEvents: &blockingOutSwapEventReceiver{},
			want:      false,
		},
	}

	for _, testCase := range testCases {
		testCase := testCase
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			clientPriv, err := btcec.NewPrivateKey()
			require.NoError(t, err)

			serverPriv, err := btcec.NewPrivateKey()
			require.NoError(t, err)

			creator := &testInvoiceCreator{
				invoice: &invoices.Invoice{
					PaymentRequest: []byte("lnrtest1swap"),
				},
			}
			serverConn := &testSwapServerConn{
				hint: &RouteHint{
					NodeID: serverPriv.PubKey().
						SerializeCompressed(),
					ChannelID:       99,
					FeeBaseMsat:     1,
					FeePropPpm:      2,
					CltvExpiryDelta: 40,
				},
			}
			daemonConn := &testDaemonConn{
				identityKey: clientPriv.PubKey(),
				blockHeight: 100,
			}

			client := NewSwapClient(
				serverConn, daemonConn, nil, creator,
			)
			client.outEvents = testCase.outEvents

			_, err = client.StartReceiveViaLightning(
				t.Context(), btcutil.Amount(42_000),
			)
			require.NoError(t, err)
			require.Equal(
				t, testCase.want,
				serverConn.lastSupportsInArkCredit,
			)
		})
	}
}

// TestReceiveSessionUnpaidExpiryAllocatesNoReceiveScript verifies that an
// unpaid receive invoice never allocates a wallet receive script before it
// expires, preventing unpaid probes from exhausting the per-principal operator
// registration limit.
func TestReceiveSessionUnpaidExpiryAllocatesNoReceiveScript(t *testing.T) {
	t.Parallel()

	clientPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	serverPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	store := newTestSwapStore(t)

	creator := &testInvoiceCreator{
		invoice: &invoices.Invoice{
			PaymentRequest: []byte("lnrtest1unpaid"),
		},
	}
	serverConn := &testSwapServerConn{
		hint: &RouteHint{
			NodeID: serverPriv.
				PubKey().
				SerializeCompressed(),
			ChannelID:       77,
			FeeBaseMsat:     1,
			FeePropPpm:      2,
			CltvExpiryDelta: 40,
		},
	}
	daemonConn := &testDaemonConn{
		identityKey: clientPriv.PubKey(),
		operatorKey: operatorPriv.PubKey(),
	}

	now := time.Unix(1_700_000_000, 0).UTC()
	client := NewSwapClientWithStore(
		serverConn, daemonConn, nil, creator, store,
	)
	client.now = func() time.Time { return now }
	client.overdueReceivePollWindow = 5 * time.Millisecond
	client.waitPollInterval = time.Millisecond
	client.outEvents = &blockingOutSwapEventReceiver{}

	session, err := client.StartReceiveViaLightning(
		t.Context(), btcutil.Amount(10_000),
	)
	require.NoError(t, err)
	require.Equal(t, 0, daemonConn.receiveAllocCalls)
	require.Empty(t, session.claimReceivePubKey)
	require.Empty(t, session.claimReceiveScript)

	// Advance past the invoice deadline so Wait expires the receive without
	// ever receiving an HTLC or funding a vHTLC.
	now = now.Add(2 * time.Hour)
	_, err = session.Wait(t.Context())
	require.ErrorIs(t, err, errSwapExpired)
	require.Equal(t, ReceiveStateExpired, session.State())
	require.Equal(t, 0, daemonConn.receiveAllocCalls)
}

// TestReceiveSessionClaimAllocatesReceiveScriptIdempotently verifies that a
// funded receive lazily allocates its claim script with the dedicated label and
// payment-hash idempotency key, and reuses it across recovery arming and claim.
func TestReceiveSessionClaimAllocatesReceiveScriptIdempotently(t *testing.T) {
	t.Parallel()

	clientPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	serverPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	store := newTestSwapStore(t)

	creator := &testInvoiceCreator{
		invoice: &invoices.Invoice{
			PaymentRequest: []byte("lnrtest1paid"),
		},
	}
	serverPubKey := serverPriv.PubKey().SerializeCompressed()
	serverConn := &testSwapServerConn{
		hint: &RouteHint{
			NodeID:          serverPubKey,
			ChannelID:       88,
			FeeBaseMsat:     1,
			FeePropPpm:      2,
			CltvExpiryDelta: 40,
		},
		cfg: &VHTLCConfig{
			RefundLocktime:                       500,
			UnilateralClaimDelay:                 64,
			UnilateralRefundDelay:                128,
			UnilateralRefundWithoutReceiverDelay: 192,
			SwapServerPubkey:                     serverPubKey,
		},
	}
	daemonConn := &testDaemonConn{
		oorSession:         completedClaimOOR(),
		identityKey:        clientPriv.PubKey(),
		operatorKey:        operatorPriv.PubKey(),
		sendSessionID:      "claim-session-lazy",
		deferReceiveScript: true,
		vhtlc: &VTXOInfo{
			Outpoint:  "lazy-vhtlc:0",
			AmountSat: 42_000,
		},
		receiveInfo: &ReceiveInfo{
			PkScript: []byte{
				0x51, 0x20, 0xaa, 0xbb,
			},
			PubKeyXOnly: schnorr.SerializePubKey(
				clientPriv.PubKey(),
			),
		},
	}

	client := NewSwapClientWithStore(
		serverConn, daemonConn, nil, creator, store,
	)
	useTestOnionDecoder(client, 42_000)
	client.waitPollInterval = time.Millisecond

	session, err := client.StartReceiveViaLightning(
		t.Context(), btcutil.Amount(42_000),
	)
	require.NoError(t, err)
	require.Equal(t, 0, daemonConn.receiveAllocCalls)
	require.Equal(t, 0, daemonConn.receiveDeferredCalls)

	// A full indexer quota leaves the funded swap with a durable recovery
	// job and a locally owned destination. Retrying can activate that
	// destination after the operator has room.
	daemonConn.receiveAllocErr = errors.New("registration quota exhausted")
	_, _, err = session.WaitForFunding(t.Context())
	require.NoError(t, err)
	require.Equal(t, 1, daemonConn.receiveDeferredCalls)
	require.Equal(t, 0, daemonConn.receiveAllocCalls)
	require.Equal(t, 1, daemonConn.armRecoveryCalls)
	require.Equal(
		t, daemonConn.receiveInfo.PkScript,
		daemonConn.lastArmRecovery.GetDestinationScript(),
	)
	require.Empty(t, session.claimReceiveScript)

	_, err = session.Wait(t.Context())
	require.ErrorContains(t, err, "registration quota exhausted")
	require.NotEmpty(t, session.claimRecoveryID)
	require.Equal(t, 0, daemonConn.sendCustomCalls)
	daemonConn.receiveAllocErr = nil

	// Simulate a transient write failure after the indexer succeeds.
	tx, err := store.DB().BeginTx(t.Context(), nil)
	require.NoError(t, err)
	require.NoError(t, tx.Rollback())
	queries := store.queries
	store.queries = queries.WithTx(tx)
	err = session.ensureClaimReceiveInfo(t.Context())
	store.queries = queries
	var retryable *retryableActionError
	require.ErrorAs(t, err, &retryable)
	require.Empty(t, session.claimReceiveScript)

	res, err := session.Wait(t.Context())
	require.NoError(t, err)
	require.Equal(t, "lazy-vhtlc:0", res.VTXOOutpoint)
	require.Equal(t, 3, daemonConn.receiveAllocCalls)
	require.Equal(t, 1, daemonConn.armRecoveryCalls)
	require.Equal(
		t, swapReceiveClaimScriptLabel,
		daemonConn.lastReceiveAllocLabel,
	)
	require.Equal(
		t, fmt.Sprintf("%s:%x", swapReceiveClaimScriptLabel,
			session.PaymentHash[:]),
		daemonConn.lastReceiveAllocKey,
	)
}
