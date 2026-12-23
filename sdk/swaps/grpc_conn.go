package swaps

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"math"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/btcsuite/btcd/btcutil/v2"
	tapsdk "github.com/lightninglabs/tap-sdk"
	"github.com/lightninglabs/wavelength/rpc/restclient"
	"github.com/lightninglabs/wavelength/swaprpc"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/lnwire"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// GRPCSwapServerConn implements SwapServerConn using the shared generated
// swaprpc client stubs.
type GRPCSwapServerConn struct {
	client              swaprpc.SwapServiceClient
	creditAccountSigner CreditAccountAuthorizationSigner
	authNow             func() time.Time
	authRand            io.Reader
	isREST              bool
}

const wireCreditFundingLightningReceive = swaprpc.
	CreditFundingSource_CREDIT_FUNDING_SOURCE_LIGHTNING_RECEIVE

// NewGRPCSwapServerConn creates a gRPC-backed SwapServerConn from one connected
// gRPC client connection. A signer is required for receive and credit-account
// operations; send-only callers that do not use credits may omit it.
func NewGRPCSwapServerConn(conn grpc.ClientConnInterface,
	creditSigner ...CreditAccountAuthorizationSigner) *GRPCSwapServerConn {

	serverConn := newSwapServerConn(swaprpc.NewSwapServiceClient(conn))
	if len(creditSigner) > 0 {
		serverConn.creditAccountSigner = creditSigner[0]
	}

	return serverConn
}

// NewRESTSwapServerConn creates an unauthenticated REST-backed SwapServerConn
// for one grpc-gateway base address. It supports send operations that do not
// use credits; receive and credit-account operations require the authenticated
// constructor.
func NewRESTSwapServerConn(addr string,
	opts ...restclient.Option) *GRPCSwapServerConn {

	serverConn := newSwapServerConn(
		restclient.NewSwapServiceClient(addr, opts...),
	)
	serverConn.isREST = true

	return serverConn
}

// NewAuthenticatedRESTSwapServerConn creates a REST-backed SwapServerConn
// that signs account-scoped credit requests.
func NewAuthenticatedRESTSwapServerConn(addr string,
	creditSigner CreditAccountAuthorizationSigner,
	opts ...restclient.Option) *GRPCSwapServerConn {

	serverConn := NewRESTSwapServerConn(addr, opts...)
	serverConn.creditAccountSigner = creditSigner

	return serverConn
}

// newSwapServerConn creates the shared transport wrapper with production
// clock and entropy sources.
func newSwapServerConn(client swaprpc.SwapServiceClient) *GRPCSwapServerConn {
	return &GRPCSwapServerConn{
		client:   client,
		authNow:  time.Now,
		authRand: defaultCreditAccountAuthRand(),
	}
}

// GetInfo reads the swap server's current feature settings. Normalize a
// missing REST discovery route to the gRPC method's absence.
func (g *GRPCSwapServerConn) GetInfo(ctx context.Context) (
	*swaprpc.GetInfoResponse, error) {

	info, err := g.client.GetInfo(ctx, &swaprpc.GetInfoRequest{})
	if g.isREST && status.Code(err) == codes.NotFound {
		return nil, status.Error(
			codes.Unimplemented,
			"swap server does not expose GetInfo",
		)
	}

	return info, err
}

// RequestChannelID asks the swap server for one route hint for a
// Lightning-to-Ark receive flow. Receive routes are account-scoped and always
// require a credit-account authorization signer.
func (g *GRPCSwapServerConn) RequestChannelID(ctx context.Context,
	vhtlcPubkey *btcec.PublicKey, paymentHash lntypes.Hash,
	amountSat btcutil.Amount, expirySeconds uint32,
	supportsInArkCredit bool, ownerProof *swaprpc.SwapOwnerProof,
	preimageRecoveryParams []byte) (*OutSwapQuote, error) {

	return g.requestChannelID(
		ctx, vhtlcPubkey, paymentHash, amountSat, expirySeconds,
		supportsInArkCredit, ownerProof, preimageRecoveryParams, nil, 0,
		true,
	)
}

// requestChannelID registers a receive route and checks that the service
// accepted its routing key before the wallet creates a probe-capable invoice.
func (g *GRPCSwapServerConn) requestChannelID(ctx context.Context,
	vhtlcPubkey *btcec.PublicKey, paymentHash lntypes.Hash,
	amountSat btcutil.Amount, expirySeconds uint32,
	supportsInArkCredit bool, ownerProof *swaprpc.SwapOwnerProof,
	preimageRecoveryParams []byte, routingKey *invoiceRoutingKey,
	minFinalDelta uint32, checkRecoveryMetadata bool) (*OutSwapQuote,
	error) {

	if vhtlcPubkey == nil {
		return nil, fmt.Errorf("vHTLC pubkey must be provided")
	}
	if amountSat <= 0 {
		return nil, fmt.Errorf("receive amount must be positive")
	}

	req := &swaprpc.RequestChannelIdRequest{
		ExpirySeconds: expirySeconds,
		ClientVhtlcPubkey: vhtlcPubkey.
			SerializeCompressed(),
		PaymentHash: append(
			[]byte(nil), paymentHash[:]...,
		),
		AmountSat:           uint64(amountSat),
		SupportsInArkCredit: supportsInArkCredit,
		MinFinalCltvDelta:   minFinalDelta,
		OwnerProof:          ownerProof,
		PreimageRecoveryParams: append(
			[]byte(nil), preimageRecoveryParams...,
		),
	}
	if checkRecoveryMetadata &&
		(ownerProof != nil || len(preimageRecoveryParams) != 0) {

		supported, err := g.supportsRecoveryMetadata(ctx)
		if err != nil {
			return nil, err
		}
		if !supported {
			req.OwnerProof = nil
			req.PreimageRecoveryParams = nil
		}
	}
	if routingKey != nil {
		req.InvoiceRoutingKey = routingKey.PrivKey.Serialize()
	}
	if err := g.authorizeCreditAccountRequest(ctx, req); err != nil {
		return nil, err
	}

	resp, err := g.client.RequestChannelId(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("RequestChannelId RPC: %w", err)
	}
	if routingKey != nil && !bytes.Equal(
		resp.GetInvoiceRoutingPubkey(),
		routingKey.PubKey().SerializeCompressed(),
	) {
		return nil, fmt.Errorf("invoice routing key not acknowledged "+
			"for payment hash %s", paymentHash)
	}

	hintPaths, err := routeHintPathsFromProto(resp.GetRouteHintPaths())
	if err != nil {
		return nil, err
	}
	if len(hintPaths) == 0 {
		return nil, fmt.Errorf("route hint paths must be provided")
	}

	settlementType, err := settlementTypeFromProto(resp.GetSettlementType())
	if err != nil {
		return nil, err
	}

	requestedAmountSat := resp.GetRequestedAmountSat()
	if requestedAmountSat == 0 {
		requestedAmountSat = uint64(amountSat)
	}
	vhtlcAmountSat := resp.GetVhtlcAmountSat()
	if vhtlcAmountSat == 0 {
		vhtlcAmountSat = requestedAmountSat
	}

	return &OutSwapQuote{
		RouteHintPaths:     hintPaths,
		ReceiveAmountSat:   btcutil.Amount(requestedAmountSat),
		PayerFeeMsat:       resp.GetPayerFeeMsat(),
		RequestedAmountSat: requestedAmountSat,
		AvailableCreditSat: resp.GetAvailableCreditSat(),
		AttachedCreditSat:  resp.GetAttachedCreditSat(),
		VHTLCAmountSat:     vhtlcAmountSat,
		DustLimitSat:       resp.GetDustLimitSat(),
		SettlementType:     settlementType,
	}, nil
}

// RequestAssetChannelID registers an in-Ark-only Taproot Asset receive intent
// on the swap server without allocating a Lightning virtual channel route.
func (g *GRPCSwapServerConn) RequestAssetChannelID(ctx context.Context,
	vhtlcPubkey *btcec.PublicKey, paymentHash lntypes.Hash, assetRef string,
	assetAmount uint64, expirySeconds uint32,
	ownerProof *swaprpc.SwapOwnerProof, preimageRecoveryParams,
	assetTermsSignature []byte) (*OutSwapQuote, error) {

	if vhtlcPubkey == nil {
		return nil, fmt.Errorf("vHTLC pubkey must be provided")
	}
	parsedRef, err := tapsdk.ParseAssetRef(assetRef)
	if err != nil {
		return nil, fmt.Errorf("invalid asset ref: %w", err)
	}
	if assetAmount == 0 || assetAmount > maxInt64Uint {
		return nil, fmt.Errorf("asset amount must be a positive int64")
	}

	req := &swaprpc.RequestChannelIdRequest{
		ExpirySeconds: expirySeconds,
		ClientVhtlcPubkey: vhtlcPubkey.
			SerializeCompressed(),
		PaymentHash: append(
			[]byte(nil), paymentHash[:]...,
		),
		AmountSat:           0,
		SupportsInArkCredit: false,
		OwnerProof:          ownerProof,
		PreimageRecoveryParams: append(
			[]byte(nil), preimageRecoveryParams...,
		),
		AssetRef:    parsedRef.String(),
		AssetAmount: assetAmount,
		AssetTermsSignature: append(
			[]byte(nil), assetTermsSignature...,
		),
	}
	if ownerProof != nil || len(preimageRecoveryParams) != 0 {
		supported, err := g.supportsRecoveryMetadata(ctx)
		if err != nil {
			return nil, err
		}
		if !supported {
			req.OwnerProof = nil
			req.PreimageRecoveryParams = nil
		}
	}
	if err := g.authorizeCreditAccountRequest(ctx, req); err != nil {
		return nil, err
	}

	resp, err := g.client.RequestChannelId(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("RequestChannelId RPC: %w", err)
	}

	settlementType, err := settlementTypeFromProto(resp.GetSettlementType())
	if err != nil {
		return nil, err
	}
	if settlementType != SettlementTypeInArk {
		return nil, fmt.Errorf("asset receive intent must return "+
			"in_ark settlement, got %q", settlementType)
	}

	respRef, err := tapsdk.ParseAssetRef(resp.GetAssetRef())
	if err != nil {
		return nil, fmt.Errorf("invalid response asset ref: %w", err)
	}
	if respRef != parsedRef {
		return nil, fmt.Errorf("response asset ref %q does not match "+
			"requested %q", respRef.String(), parsedRef.String())
	}
	if resp.GetAssetAmount() != assetAmount {
		return nil, fmt.Errorf("response asset amount %d does not "+
			"match requested %d", resp.GetAssetAmount(),
			assetAmount)
	}

	var hintPaths [][]*RouteHint
	if len(resp.GetRouteHintPaths()) > 0 {
		hintPaths, err = routeHintPathsFromProto(
			resp.GetRouteHintPaths(),
		)
		if err != nil {
			return nil, err
		}
	}

	return &OutSwapQuote{
		RouteHintPaths: hintPaths,
		PayerFeeMsat:   resp.GetPayerFeeMsat(),
		SettlementType: settlementType,
		AssetRef:       respRef.String(),
		AssetAmount:    resp.GetAssetAmount(),
	}, nil
}

// PublishInArkHTLC delivers post-funding composed asset vHTLC metadata to the
// receiver's mailbox via the swap server.
func (g *GRPCSwapServerConn) PublishInArkHTLC(ctx context.Context,
	paymentHash lntypes.Hash, clientVhtlcPubkey *btcec.PublicKey,
	ownerProof *swaprpc.SwapOwnerProof, vhtlcOutpoint string,
	vhtlcAmountSat uint64, taprootAssetRoot []byte) error {

	if clientVhtlcPubkey == nil {
		return fmt.Errorf("client vHTLC pubkey must be provided")
	}
	if ownerProof == nil {
		return fmt.Errorf("owner proof must be provided")
	}
	if vhtlcOutpoint == "" {
		return fmt.Errorf("vHTLC outpoint must be provided")
	}
	if vhtlcAmountSat == 0 {
		return fmt.Errorf("vHTLC amount must be positive")
	}
	if !isNonZeroAssetRoot(taprootAssetRoot) {
		return fmt.Errorf("taproot asset root must be 32 non-zero " +
			"bytes")
	}

	_, err := g.client.PublishInArkHtlc(
		ctx, &swaprpc.PublishInArkHtlcRequest{
			PaymentHash: append(
				[]byte(nil), paymentHash[:]...,
			),
			ClientVhtlcPubkey: clientVhtlcPubkey.
				SerializeCompressed(),
			OwnerProof:     ownerProof,
			VhtlcOutpoint:  vhtlcOutpoint,
			VhtlcAmountSat: vhtlcAmountSat,
			TaprootAssetRoot: append(
				[]byte(nil), taprootAssetRoot...,
			),
		},
	)
	if err != nil {
		return fmt.Errorf("PublishInArkHtlc RPC: %w", err)
	}

	return nil
}

// AcknowledgeOutSwapHTLC tells the swap server this receiver validated and
// durably accepted the out-swap HTLC event.
func (g *GRPCSwapServerConn) AcknowledgeOutSwapHTLC(ctx context.Context,
	paymentHash lntypes.Hash, vhtlcPubkey *btcec.PublicKey,
	ackSignature *schnorr.Signature) error {

	if vhtlcPubkey == nil {
		return fmt.Errorf("vHTLC pubkey must be provided")
	}
	if ackSignature == nil {
		return fmt.Errorf("acknowledgement signature must be provided")
	}

	_, err := g.client.AcknowledgeOutSwapHtlc(
		ctx, &swaprpc.AcknowledgeOutSwapHtlcRequest{
			PaymentHash: append(
				[]byte(nil), paymentHash[:]...,
			),
			ClientVhtlcPubkey: vhtlcPubkey.
				SerializeCompressed(),
			AcknowledgementSignature: ackSignature.Serialize(),
		},
	)
	if err != nil {
		return fmt.Errorf("AcknowledgeOutSwapHtlc RPC: %w", err)
	}

	return nil
}

// CreateInSwap initiates one Ark-to-Lightning swap on the swap server.
func (g *GRPCSwapServerConn) CreateInSwap(ctx context.Context, invoice string,
	maxFeeSat uint64, clientVhtlcPubkey *btcec.PublicKey,
	ownerProof *swaprpc.SwapOwnerProof) (*InSwapConfig, error) {

	return g.CreateInSwapWithCredits(
		ctx, invoice, maxFeeSat, clientVhtlcPubkey, nil, 0, ownerProof,
	)
}

// CreateInSwapWithCredits initiates one Ark-to-Lightning swap and authorizes
// the server to reserve credits from accountPubKey when maxCreditSat is
// non-zero. Zero forbids credit, including mandatory credit.
func (g *GRPCSwapServerConn) CreateInSwapWithCredits(ctx context.Context,
	invoice string, maxFeeSat uint64, clientVhtlcPubkey *btcec.PublicKey,
	accountPubKey []byte, maxCreditSat uint64,
	ownerProof *swaprpc.SwapOwnerProof) (*InSwapConfig, error) {

	return g.CreateInSwapWithAmount(
		ctx, invoice, maxFeeSat, clientVhtlcPubkey, accountPubKey,
		maxCreditSat, ownerProof, 0,
	)
}

// CreateInSwapWithAmount carries a payer amount separately from the signed
// invoice.
func (g *GRPCSwapServerConn) CreateInSwapWithAmount(ctx context.Context,
	invoice string, maxFeeSat uint64, clientVhtlcPubkey *btcec.PublicKey,
	accountPubKey []byte, maxCreditSat uint64,
	ownerProof *swaprpc.SwapOwnerProof, amountSat uint64) (*InSwapConfig,
	error) {

	if clientVhtlcPubkey == nil {
		return nil, fmt.Errorf("client vHTLC pubkey must be provided")
	}

	req := &swaprpc.CreateInSwapRequest{
		Invoice:   invoice,
		MaxFeeSat: maxFeeSat,
		ClientVhtlcPubkey: clientVhtlcPubkey.
			SerializeCompressed(),
		AccountPubkey: append([]byte(nil), accountPubKey...),
		MaxCreditSat:  maxCreditSat,
		OwnerProof:    ownerProof,
		AmountSat:     amountSat,
	}
	if ownerProof != nil {
		supported, err := g.supportsRecoveryMetadata(ctx)
		if err != nil {
			return nil, err
		}
		if !supported {
			req.OwnerProof = nil
		}
	}
	if len(accountPubKey) > 0 {
		if err := g.authorizeCreditAccountRequest(
			ctx, req,
		); err != nil {
			return nil, err
		}
	}

	resp, err := g.client.CreateInSwap(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("CreateInSwap RPC: %w", err)
	}

	return inSwapConfigFromProto(resp)
}

// ListRecoverableSwaps returns owner-scoped recovery candidates from the swap
// server.
func (g *GRPCSwapServerConn) ListRecoverableSwaps(ctx context.Context,
	ownerProof *swaprpc.SwapOwnerProof) ([]*swaprpc.RecoverableSwap,
	error) {

	resp, err := g.ListRecoverableSwapsPage(ctx, ownerProof, 0, nil)
	if err != nil {
		return nil, err
	}

	return resp.GetSwaps(), nil
}

// GetSwapRecoveryInfo fetches the signing audience over the configured server
// transport. The caller must compare its network with local chain parameters.
func (g *GRPCSwapServerConn) GetSwapRecoveryInfo(ctx context.Context) (
	*swaprpc.GetSwapRecoveryInfoResponse, error) {

	resp, err := g.client.GetSwapRecoveryInfo(
		ctx, &swaprpc.GetSwapRecoveryInfoRequest{},
	)
	if err != nil {
		// Older JSON gateways have no recovery route. Normalize only
		// this optional capability, not NotFound from ordinary swap
		// requests.
		if g.isREST && status.Code(err) == codes.NotFound {
			return nil, status.Error(
				codes.Unimplemented,
				"swap recovery discovery is not supported",
			)
		}

		return nil, fmt.Errorf("GetSwapRecoveryInfo RPC: %w", err)
	}

	return resp, nil
}

// supportsRecoveryMetadata probes only REST: old JSON gateways discard unknown
// fields, which would invalidate the account signature over the request. Check
// before signing instead of retrying a possibly admitted creation request.
func (g *GRPCSwapServerConn) supportsRecoveryMetadata(ctx context.Context) (
	bool, error) {

	if !g.isREST {
		return true, nil
	}

	_, err := g.GetSwapRecoveryInfo(ctx)
	if status.Code(err) == codes.Unimplemented {
		return false, nil
	}

	return err == nil, err
}

// SupportsRefundPayout checks the peer's advertised refund package capability.
// An older peer without discovery keeps the checkpoint-only contract.
func (g *GRPCSwapServerConn) SupportsRefundPayout(ctx context.Context) (bool,
	error) {

	info, err := g.GetSwapRecoveryInfo(ctx)
	if status.Code(err) == codes.Unimplemented {
		return false, nil
	}
	if err != nil {
		return false, err
	}

	return info.GetSupportsRefundPayout(), nil
}

// ListRecoverableSwapsPage sends the exact signed pagination fields without
// normalizing defaults, since zero and an explicit default sign differently.
func (g *GRPCSwapServerConn) ListRecoverableSwapsPage(ctx context.Context,
	ownerProof *swaprpc.SwapOwnerProof, pageSize uint32, pageToken []byte) (
	*swaprpc.ListRecoverableSwapsResponse, error) {

	resp, err := g.client.ListRecoverableSwaps(
		ctx, &swaprpc.ListRecoverableSwapsRequest{
			OwnerProof: ownerProof,
			PageSize:   pageSize,
			PageToken:  pageToken,
		},
	)
	if err != nil {
		return nil, fmt.Errorf("ListRecoverableSwaps RPC: %w", err)
	}

	return resp, nil
}

// QuoteInSwap previews one Ark-to-Lightning swap on the swap server without
// creating durable state.
func (g *GRPCSwapServerConn) QuoteInSwap(ctx context.Context, invoice string,
	maxFeeSat uint64) (*InSwapQuote, error) {

	return g.QuoteInSwapWithCredits(ctx, invoice, maxFeeSat, nil, 0)
}

// QuoteInSwapWithCredits previews one Ark-to-Lightning swap with optional
// credit use.
func (g *GRPCSwapServerConn) QuoteInSwapWithCredits(ctx context.Context,
	invoice string, maxFeeSat uint64, accountPubKey []byte,
	maxCreditSat uint64) (*InSwapQuote, error) {

	return g.QuoteInSwapWithAmount(
		ctx, invoice, maxFeeSat, accountPubKey, maxCreditSat, 0,
	)
}

// QuoteInSwapWithAmount previews the exact payer-selected amount.
func (g *GRPCSwapServerConn) QuoteInSwapWithAmount(ctx context.Context,
	invoice string, maxFeeSat uint64, accountPubKey []byte, maxCreditSat,
	amountSat uint64) (*InSwapQuote, error) {

	req := &swaprpc.QuoteInSwapRequest{
		Invoice:       invoice,
		MaxFeeSat:     maxFeeSat,
		AccountPubkey: append([]byte(nil), accountPubKey...),
		MaxCreditSat:  maxCreditSat,
		AmountSat:     amountSat,
	}
	if len(accountPubKey) > 0 {
		if err := g.authorizeCreditAccountRequest(
			ctx, req,
		); err != nil {
			return nil, err
		}
	}

	resp, err := g.client.QuoteInSwap(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("QuoteInSwap RPC: %w", err)
	}

	return inSwapQuoteFromProto(resp)
}

// CreateCredit starts one server-owned credit funding operation.
func (g *GRPCSwapServerConn) CreateCredit(ctx context.Context,
	accountPubKey []byte, req CreateCreditRequest) (*CreditOperation,
	error) {

	source, err := creditFundingSourceToProto(req.Source)
	if err != nil {
		return nil, err
	}

	protoReq := &swaprpc.CreateCreditRequest{
		AccountPubkey:  append([]byte(nil), accountPubKey...),
		IdempotencyKey: req.IdempotencyKey,
		Source:         source,
		AmountSat:      req.AmountSat,
		Memo:           req.Memo,
	}
	if err := g.authorizeCreditAccountRequest(ctx, protoReq); err != nil {
		return nil, err
	}

	resp, err := g.client.CreateCredit(ctx, protoReq)
	if err != nil {
		return nil, fmt.Errorf("CreateCredit RPC: %w", err)
	}

	op := creditOperationFromCreate(resp)

	return &op, nil
}

// RedeemCredit materializes available credits back into an Ark output.
func (g *GRPCSwapServerConn) RedeemCredit(ctx context.Context,
	accountPubKey []byte, req RedeemCreditRequest) (*CreditRedemption,
	error) {

	protoReq := &swaprpc.RedeemCreditRequest{
		AccountPubkey:  append([]byte(nil), accountPubKey...),
		IdempotencyKey: req.IdempotencyKey,
		AmountSat:      req.AmountSat,
		DestinationPubkey: append(
			[]byte(nil), req.DestinationPubKey...,
		),
	}
	if err := g.authorizeCreditAccountRequest(ctx, protoReq); err != nil {
		return nil, err
	}

	resp, err := g.client.RedeemCredit(ctx, protoReq)
	if err != nil {
		return nil, fmt.Errorf("RedeemCredit RPC: %w", err)
	}

	op := CreditOperation{
		OperationID: resp.GetOperationId(),
		Type:        CreditOperationRedemption,
		State:       creditStateFromProto(resp.GetState()),
		AmountSat:   resp.GetRedeemedSat(),
		SessionID:   resp.GetSessionId(),
	}

	return &CreditRedemption{
		Operation:   op,
		DebitedSat:  resp.GetDebitedSat(),
		RedeemedSat: resp.GetRedeemedSat(),
		SessionID:   resp.GetSessionId(),
	}, nil
}

// ListCredits returns the account's server-authoritative credit snapshot.
func (g *GRPCSwapServerConn) ListCredits(ctx context.Context,
	accountPubKey []byte, limit uint32) (*CreditSnapshot, error) {

	req := &swaprpc.ListCreditsRequest{
		AccountPubkey: append([]byte(nil), accountPubKey...),
		Limit:         limit,
	}
	if err := g.authorizeCreditAccountRequest(ctx, req); err != nil {
		return nil, err
	}

	resp, err := g.client.ListCredits(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("ListCredits RPC: %w", err)
	}

	snapshot := &CreditSnapshot{
		FinalizedSat: resp.GetFinalizedSat(),
		ReservedSat:  resp.GetReservedSat(),
		AvailableSat: resp.GetAvailableSat(),
	}
	for _, op := range resp.GetOperations() {
		snapshot.Operations = append(
			snapshot.Operations, creditOperationFromProto(op),
		)
	}
	for _, entry := range resp.GetLedgerEntries() {
		snapshot.LedgerEntries = append(
			snapshot.LedgerEntries,
			creditLedgerEntryFromProto(entry),
		)
	}

	return snapshot, nil
}

// AuthorizeInSwapRefund asks the swap server to sign one prepared cooperative
// in-swap refund.
func (g *GRPCSwapServerConn) AuthorizeInSwapRefund(ctx context.Context,
	paymentHash lntypes.Hash, vhtlcOutpoint string, vhtlcAmountSat int64,
	vhtlcPolicyTemplate, refundSpendPath, checkpointPSBT []byte) (
	*InSwapRefundAuthorization, error) {

	if vhtlcOutpoint == "" {
		return nil, fmt.Errorf("vHTLC outpoint must be provided")
	}
	if vhtlcAmountSat <= 0 {
		return nil, fmt.Errorf("vHTLC amount must be positive")
	}

	return g.authorizeRefund(
		ctx, &swaprpc.AuthorizeInSwapRefundRequest{
			PaymentHash:    append([]byte(nil), paymentHash[:]...),
			VhtlcOutpoint:  vhtlcOutpoint,
			VhtlcAmountSat: uint64(vhtlcAmountSat),
			VhtlcPolicyTemplate: append(
				[]byte(nil), vhtlcPolicyTemplate...,
			),
			RefundSpendPath: append(
				[]byte(nil), refundSpendPath...,
			),
			CheckpointPsbt: append([]byte(nil), checkpointPSBT...),
		},
	)
}

// AuthorizeInSwapRefundPackage requests both signatures for an exact refund.
// A legacy peer may ignore the new fields; the SDK must not publish a
// checkpoint-only response as a cooperative refund.
func (g *GRPCSwapServerConn) AuthorizeInSwapRefundPackage(ctx context.Context,
	req *swaprpc.AuthorizeInSwapRefundRequest) (*InSwapRefundAuthorization,
	error) {

	if len(req.GetArkPsbt()) == 0 || len(req.GetCheckpointPsbt()) == 0 ||
		len(req.GetRefundPubkey()) == 0 || req.GetOwnerProof() == nil {
		return nil, fmt.Errorf("incomplete refund payout package")
	}
	auth, err := g.authorizeRefund(ctx, req)
	if err != nil {
		return nil, err
	}
	if auth.PayoutSignature == nil {
		return nil, status.Error(
			codes.FailedPrecondition,
			"peer did not authorize the full refund payout",
		)
	}

	return auth, nil
}

// authorizeRefund preserves the shared wire method and both distinct
// signatures without inferring peer capabilities from the transport type.
func (g *GRPCSwapServerConn) authorizeRefund(ctx context.Context,
	req *swaprpc.AuthorizeInSwapRefundRequest) (*InSwapRefundAuthorization,
	error) {

	resp, err := g.client.AuthorizeInSwapRefund(ctx, req)
	if err != nil {
		return nil, err
	}

	sig := resp.GetSignature()
	if sig == nil {
		return nil, fmt.Errorf("AuthorizeInSwapRefund RPC returned " +
			"empty signature")
	}

	result := &InSwapRefundAuthorization{
		Signature:     refundSignatureFromProto(sig),
		FailureReason: resp.GetFailureReason(),
	}
	if payout := resp.GetPayoutSignature(); payout != nil {
		sig := refundSignatureFromProto(payout)
		result.PayoutSignature = &sig
	}

	return result, nil
}

// refundSignatureFromProto separates the two signing targets from the
// transport response before they are attached to the wallet's package.
func refundSignatureFromProto(
	sig *swaprpc.TaprootScriptSignature) TaprootScriptSignature {

	return TaprootScriptSignature{
		PubKey:        append([]byte(nil), sig.GetPubkey()...),
		WitnessScript: append([]byte(nil), sig.GetWitnessScript()...),
		Signature:     append([]byte(nil), sig.GetSignature()...),
		SigHash:       sig.GetSighash(),
	}
}

// SignInSwapForfeit asks the swap server to sign its participant share for one
// exact in-swap refresh forfeit transaction.
func (g *GRPCSwapServerConn) SignInSwapForfeit(ctx context.Context,
	payload *ForfeitSignaturePayload) (*ForfeitParticipantSignature,
	error) {

	protoPayload, err := forfeitSignaturePayloadToProto(payload)
	if err != nil {
		return nil, err
	}

	resp, err := g.client.SignInSwapForfeit(
		ctx, &swaprpc.SignInSwapForfeitRequest{
			Payload: protoPayload,
		},
	)
	if err != nil {
		return nil, fmt.Errorf("SignInSwapForfeit RPC: %w", err)
	}

	sig, err := forfeitParticipantSignatureFromProto(resp.GetSignature())
	if err != nil {
		return nil, fmt.Errorf("SignInSwapForfeit RPC returned "+
			"invalid signature: %w", err)
	}

	return sig, nil
}

// SubmitOutSwapForfeitSignature submits the receiver participant signature for
// one mailbox-delivered out-swap refresh request.
func (g *GRPCSwapServerConn) SubmitOutSwapForfeitSignature(ctx context.Context,
	payload *ForfeitSignaturePayload,
	signature *ForfeitParticipantSignature) error {

	protoPayload, err := forfeitSignaturePayloadToProto(payload)
	if err != nil {
		return err
	}
	protoSignature, err := forfeitParticipantSignatureToProto(signature)
	if err != nil {
		return err
	}

	_, err = g.client.SubmitOutSwapForfeitSignature(
		ctx, &swaprpc.SubmitOutSwapForfeitSignatureRequest{
			Payload:   protoPayload,
			Signature: protoSignature,
		},
	)
	if err != nil {
		return fmt.Errorf("SubmitOutSwapForfeitSignature RPC: %w", err)
	}

	return nil
}

// Close is a no-op because the caller owns the underlying grpc.ClientConn.
func (g *GRPCSwapServerConn) Close() error {
	return nil
}

// routeHintFromProto converts one generated swaprpc route hint into the local
// SDK shape.
func routeHintFromProto(hint *swaprpc.RouteHint) (*RouteHint, error) {
	if hint == nil {
		return nil, fmt.Errorf("route hint must be provided")
	}

	routeHint := &RouteHint{
		NodeID:          append([]byte(nil), hint.GetNodeId()...),
		ChannelID:       hint.GetChannelId(),
		FeeBaseMsat:     hint.GetFeeBaseMsat(),
		FeePropPpm:      hint.GetFeeProportionalPpm(),
		CltvExpiryDelta: hint.GetCltvExpiryDelta(),
	}

	if err := validateRouteHint(routeHint); err != nil {
		return nil, err
	}

	return routeHint, nil
}

// routeHintPathsFromProto converts every alternative route-hint path from a
// RequestChannelId response into the SDK shape. The swap server returns one
// path per Lightning backend; each path must carry at least one hop.
func routeHintPathsFromProto(protoPaths []*swaprpc.RouteHintPath) (
	[][]*RouteHint, error) {

	hintPaths := make([][]*RouteHint, 0, len(protoPaths))
	for i, protoPath := range protoPaths {
		hintPath, err := routeHintPathFromProto(protoPath.GetHops())
		if err != nil {
			return nil, fmt.Errorf("route hint path %d: %w", i, err)
		}
		if len(hintPath) == 0 {
			return nil, fmt.Errorf("route hint path %d is empty", i)
		}

		hintPaths = append(hintPaths, hintPath)
	}

	return hintPaths, nil
}

// routeHintPathFromProto converts one generated route-hint path into the SDK
// shape while preserving hop order.
func routeHintPathFromProto(hints []*swaprpc.RouteHint) ([]*RouteHint, error) {
	if len(hints) == 0 {
		return nil, nil
	}

	routeHintPath := make([]*RouteHint, 0, len(hints))
	for i, hint := range hints {
		routeHint, err := routeHintFromProto(hint)
		if err != nil {
			return nil, fmt.Errorf("route hint path hop %d: %w", i,
				err)
		}

		routeHintPath = append(routeHintPath, routeHint)
	}

	return routeHintPath, nil
}

// vhtlcConfigFromProto converts one generated swaprpc vHTLC config into the
// local SDK shape.
func vhtlcConfigFromProto(cfg *swaprpc.VHTLCConfig) (*VHTLCConfig, error) {
	if cfg == nil {
		return nil, fmt.Errorf("vHTLC config must be provided")
	}

	if cfg.GetRefundLocktime() == 0 {
		return nil, fmt.Errorf("vHTLC refund locktime must be set")
	}

	if cfg.GetUnilateralClaimDelay() == 0 {
		return nil, fmt.Errorf("vHTLC unilateral claim delay must be " +
			"set")
	}

	if cfg.GetUnilateralRefundDelay() == 0 {
		return nil, fmt.Errorf("vHTLC unilateral refund delay must " +
			"be set")
	}

	if cfg.GetUnilateralRefundWithoutReceiverDelay() == 0 {
		return nil, fmt.Errorf("vHTLC unilateral " +
			"refund-without-receiver delay must be set")
	}

	if len(cfg.GetSwapserverPubkey()) == 0 {
		return nil, fmt.Errorf("vHTLC swap server pubkey must be set")
	}

	return &VHTLCConfig{
		RefundLocktime:        cfg.GetRefundLocktime(),
		UnilateralClaimDelay:  cfg.GetUnilateralClaimDelay(),
		UnilateralRefundDelay: cfg.GetUnilateralRefundDelay(),
		UnilateralRefundWithoutReceiverDelay: cfg.
			GetUnilateralRefundWithoutReceiverDelay(),
		SwapServerPubkey: append(
			[]byte(nil), cfg.GetSwapserverPubkey()...,
		),
	}, nil
}

// outSwapHtlcEventFromProto converts one generated funded-HTLC event into the
// local SDK shape.
func outSwapHtlcEventFromProto(event *swaprpc.OutSwapHtlcEvent) (
	*OutSwapHtlcEvent, error) {

	if event == nil {
		return nil, fmt.Errorf("out-swap HTLC event must be provided")
	}
	if len(event.GetPaymentHash()) != lntypes.HashSize {
		return nil, fmt.Errorf("out-swap event payment hash must be "+
			"%d bytes", lntypes.HashSize)
	}
	if event.GetAmountSat() > math.MaxInt64 {
		return nil, fmt.Errorf("out-swap event amount exceeds int64")
	}

	var paymentHash lntypes.Hash
	copy(paymentHash[:], event.GetPaymentHash())

	cfg, err := vhtlcConfigFromProto(event.GetVhtlcConfig())
	if err != nil {
		return nil, err
	}

	var parts []OutSwapHtlcPart
	for _, part := range event.GetParts() {
		if part == nil {
			return nil, fmt.Errorf("out-swap event part must be " +
				"provided")
		}
		if len(part.GetOnionBlob()) == 0 {
			return nil, fmt.Errorf("out-swap event part missing " +
				"onion blob")
		}

		parts = append(parts, OutSwapHtlcPart{
			AmountMsat: lnwire.MilliSatoshi(part.GetAmountMsat()),
			OnionBlob: append(
				[]byte(nil), part.GetOnionBlob()...,
			),
		})
	}

	return &OutSwapHtlcEvent{
		PaymentHash:        paymentHash,
		AmountSat:          int64(event.GetAmountSat()),
		RequestedAmountSat: event.GetRequestedAmountSat(),
		AttachedCreditSat:  event.GetAttachedCreditSat(),
		OnionBlob: append(
			[]byte(nil), event.GetOnionBlob()...,
		),
		VHTLCConfig: *cfg,
		Parts:       parts,
	}, nil
}

// inArkHtlcEventFromProto converts one generated p2p event into the local SDK
// shape.
func inArkHtlcEventFromProto(event *swaprpc.InArkHtlcEvent) (*InArkHtlcEvent,
	error) {

	if event == nil {
		return nil, fmt.Errorf("in-ark HTLC event must be provided")
	}
	if len(event.GetPaymentHash()) != lntypes.HashSize {
		return nil, fmt.Errorf("in-ark event payment hash must be "+
			"%d bytes", lntypes.HashSize)
	}
	if event.GetAmountSat() > math.MaxInt64 ||
		event.GetVhtlcAmountSat() > math.MaxInt64 {
		return nil, fmt.Errorf("in-ark event amount exceeds int64")
	}

	var paymentHash lntypes.Hash
	copy(paymentHash[:], event.GetPaymentHash())

	senderKey, err := btcec.ParsePubKey(event.GetSenderPubkey())
	if err != nil {
		return nil, fmt.Errorf("parse in-ark sender pubkey: %w", err)
	}

	cfg, err := vhtlcConfigFromProto(event.GetVhtlcConfig())
	if err != nil {
		return nil, err
	}

	assetRef := event.GetAssetRef()
	assetAmount := event.GetAssetAmount()
	assetRoot := append([]byte(nil), event.GetTaprootAssetRoot()...)
	if assetRef != "" || assetAmount != 0 || len(assetRoot) != 0 {
		parsedRef, err := tapsdk.ParseAssetRef(assetRef)
		if err != nil {
			return nil, fmt.Errorf("in-ark event invalid "+
				"asset ref: %w", err)
		}
		if assetAmount == 0 || assetAmount > maxInt64Uint {
			return nil, fmt.Errorf("in-ark event asset amount " +
				"must be a positive int64")
		}
		if !isNonZeroAssetRoot(assetRoot) {
			return nil, fmt.Errorf("in-ark event taproot asset " +
				"root must be 32 non-zero bytes")
		}
		assetRef = parsedRef.String()
	}

	return &InArkHtlcEvent{
		PaymentHash:        paymentHash,
		AmountSat:          int64(event.GetAmountSat()),
		SenderPubkey:       senderKey,
		VHTLCConfig:        *cfg,
		VHTLCOutpoint:      event.GetVhtlcOutpoint(),
		VHTLCAmountSat:     int64(event.GetVhtlcAmountSat()),
		RequestedAmountSat: event.GetRequestedAmountSat(),
		AttachedCreditSat:  event.GetAttachedCreditSat(),
		AssetRef:           assetRef,
		AssetAmount:        assetAmount,
		TaprootAssetRoot:   assetRoot,
	}, nil
}

// forfeitSignaturePayloadToProto converts the SDK signing transcript into the
// wire shape used by the swap server.
func forfeitSignaturePayloadToProto(payload *ForfeitSignaturePayload) (
	*swaprpc.ForfeitSignaturePayload, error) {

	if payload == nil {
		return nil, fmt.Errorf("forfeit signature payload must be " +
			"provided")
	}
	if len(payload.RequestID) == 0 {
		return nil, fmt.Errorf("forfeit signature request id must be " +
			"provided")
	}
	if payload.VHTLCOutpoint == "" {
		return nil, fmt.Errorf("vHTLC outpoint must be provided")
	}
	if payload.VHTLCAmountSat <= 0 {
		return nil, fmt.Errorf("vHTLC amount must be positive")
	}
	if payload.ConnectorOutpoint == "" {
		return nil, fmt.Errorf("connector outpoint must be provided")
	}
	if payload.ConnectorAmountSat <= 0 {
		return nil, fmt.Errorf("connector amount must be positive")
	}

	return &swaprpc.ForfeitSignaturePayload{
		RequestId: append([]byte(nil), payload.RequestID...),
		PaymentHash: append(
			[]byte(nil), payload.PaymentHash[:]...,
		),
		VhtlcOutpoint:       payload.VHTLCOutpoint,
		VhtlcAmountSat:      uint64(payload.VHTLCAmountSat),
		VhtlcPkScript:       bytes.Clone(payload.VHTLCPkScript),
		VhtlcPolicyTemplate: bytes.Clone(payload.VHTLCPolicyTemplate),
		ForfeitSpendPath: append(
			[]byte(nil), payload.ForfeitSpendPath...,
		),
		UnsignedForfeitTx: append(
			[]byte(nil), payload.UnsignedForfeitTx...,
		),
		ConnectorOutpoint:  payload.ConnectorOutpoint,
		ConnectorAmountSat: uint64(payload.ConnectorAmountSat),
		ConnectorPkScript: append(
			[]byte(nil), payload.ConnectorPkScript...,
		),
		ServerForfeitPkScript: append(
			[]byte(nil), payload.ServerForfeitPkScript...,
		),
	}, nil
}

// forfeitSignaturePayloadFromProto converts a wire signing transcript into the
// SDK shape used by receive sessions.
func forfeitSignaturePayloadFromProto(
	payload *swaprpc.ForfeitSignaturePayload) (*ForfeitSignaturePayload,
	error) {

	if payload == nil {
		return nil, fmt.Errorf("forfeit signature payload must be " +
			"provided")
	}
	if len(payload.GetRequestId()) == 0 {
		return nil, fmt.Errorf("forfeit signature request id must be " +
			"provided")
	}
	if len(payload.GetPaymentHash()) != lntypes.HashSize {
		return nil, fmt.Errorf("forfeit signature payment hash must "+
			"be %d bytes", lntypes.HashSize)
	}
	if payload.GetVhtlcOutpoint() == "" {
		return nil, fmt.Errorf("vHTLC outpoint must be provided")
	}
	if payload.GetVhtlcAmountSat() == 0 ||
		payload.GetVhtlcAmountSat() > math.MaxInt64 {
		return nil, fmt.Errorf("vHTLC amount must fit positive int64")
	}
	if payload.GetConnectorOutpoint() == "" {
		return nil, fmt.Errorf("connector outpoint must be provided")
	}
	if payload.GetConnectorAmountSat() == 0 ||
		payload.GetConnectorAmountSat() > math.MaxInt64 {
		return nil, fmt.Errorf("connector amount must fit positive " +
			"int64")
	}

	var paymentHash lntypes.Hash
	copy(paymentHash[:], payload.GetPaymentHash())

	return &ForfeitSignaturePayload{
		RequestID:      append([]byte(nil), payload.GetRequestId()...),
		PaymentHash:    paymentHash,
		VHTLCOutpoint:  payload.GetVhtlcOutpoint(),
		VHTLCAmountSat: int64(payload.GetVhtlcAmountSat()),
		VHTLCPkScript:  bytes.Clone(payload.GetVhtlcPkScript()),
		VHTLCPolicyTemplate: append(
			[]byte(nil), payload.GetVhtlcPolicyTemplate()...,
		),
		ForfeitSpendPath: append(
			[]byte(nil), payload.GetForfeitSpendPath()...,
		),
		UnsignedForfeitTx: append(
			[]byte(nil), payload.GetUnsignedForfeitTx()...,
		),
		ConnectorOutpoint:  payload.GetConnectorOutpoint(),
		ConnectorAmountSat: int64(payload.GetConnectorAmountSat()),
		ConnectorPkScript: append(
			[]byte(nil), payload.GetConnectorPkScript()...,
		),
		ServerForfeitPkScript: append(
			[]byte(nil), payload.GetServerForfeitPkScript()...,
		),
	}, nil
}

// forfeitParticipantSignatureToProto converts a participant signature into the
// generated wire shape.
func forfeitParticipantSignatureToProto(sig *ForfeitParticipantSignature) (
	*swaprpc.ForfeitParticipantSignature, error) {

	if sig == nil {
		return nil, fmt.Errorf("forfeit participant signature must " +
			"be provided")
	}
	if len(sig.PubKey) == 0 {
		return nil, fmt.Errorf("forfeit participant pubkey must be " +
			"provided")
	}
	if len(sig.Signature) == 0 {
		return nil, fmt.Errorf("forfeit participant signature bytes " +
			"must be provided")
	}

	return &swaprpc.ForfeitParticipantSignature{
		Pubkey:    append([]byte(nil), sig.PubKey...),
		Signature: append([]byte(nil), sig.Signature...),
	}, nil
}

// forfeitParticipantSignatureFromProto converts one generated participant
// signature into the SDK shape.
func forfeitParticipantSignatureFromProto(
	sig *swaprpc.ForfeitParticipantSignature) (*ForfeitParticipantSignature,
	error) {

	if sig == nil {
		return nil, fmt.Errorf("forfeit participant signature must " +
			"be provided")
	}
	if len(sig.GetPubkey()) == 0 {
		return nil, fmt.Errorf("forfeit participant pubkey must be " +
			"provided")
	}
	if len(sig.GetSignature()) == 0 {
		return nil, fmt.Errorf("forfeit participant signature bytes " +
			"must be provided")
	}

	return &ForfeitParticipantSignature{
		PubKey:    append([]byte(nil), sig.GetPubkey()...),
		Signature: append([]byte(nil), sig.GetSignature()...),
	}, nil
}

// inSwapConfigFromProto converts one generated in-swap response into the local
// SDK shape.
func inSwapConfigFromProto(resp *swaprpc.CreateInSwapResponse) (*InSwapConfig,
	error) {

	if resp == nil {
		return nil, fmt.Errorf("in-swap response must be provided")
	}

	if len(resp.GetPaymentHash()) != lntypes.HashSize {
		return nil, fmt.Errorf("in-swap response payment hash must be "+
			"%d bytes", lntypes.HashSize)
	}

	var paymentHash lntypes.Hash
	copy(paymentHash[:], resp.GetPaymentHash())

	if resp.GetExpiry() == nil {
		return nil, fmt.Errorf("in-swap response missing expiry")
	}

	expiryTime := resp.GetExpiry().AsTime()
	if expiryTime.IsZero() {
		return nil, fmt.Errorf("in-swap response expiry must be " +
			"non-zero")
	}

	settlementType, err := settlementTypeFromProto(
		resp.GetSettlementType(),
	)
	if err != nil {
		return nil, err
	}

	creditQuote := creditQuoteFromProto(resp.GetCreditQuote())
	if settlementType == SettlementTypeCredit {
		if resp.GetAmountSat() != 0 {
			return nil, fmt.Errorf("credit in-swap response " +
				"amount must be zero")
		}

		preimage, err := lntypes.MakePreimage(resp.GetPreimage())
		if err != nil {
			return nil, fmt.Errorf("parse credit pay preimage: %w",
				err)
		}
		if preimage.Hash() != paymentHash {
			return nil, fmt.Errorf("credit pay preimage does not " +
				"match payment hash")
		}

		return &InSwapConfig{
			PaymentHash:    paymentHash,
			AmountSat:      0,
			FeeSat:         resp.GetFeeSat(),
			Expiry:         expiryTime,
			SettlementType: settlementType,
			CreditQuote:    creditQuote,
			Preimage:       &preimage,
		}, nil
	}

	assetRef := resp.GetAssetRef()
	assetAmount := resp.GetAssetAmount()
	isAsset := assetRef != "" || assetAmount != 0
	if isAsset {
		if settlementType != SettlementTypeInArk {
			return nil, fmt.Errorf("asset in-swap response must "+
				"use in_ark settlement, got %q", settlementType)
		}
		parsedRef, err := tapsdk.ParseAssetRef(assetRef)
		if err != nil {
			return nil, fmt.Errorf("in-swap response invalid "+
				"asset ref: %w", err)
		}
		if assetAmount == 0 || assetAmount > maxInt64Uint {
			return nil, fmt.Errorf("in-swap response asset " +
				"amount must be a positive int64")
		}
		assetRef = parsedRef.String()
	}

	if !isAsset && resp.GetAmountSat() == 0 {
		return nil, fmt.Errorf("in-swap response amount must be " +
			"positive")
	}
	if resp.GetAmountSat() > math.MaxInt64 {
		return nil, fmt.Errorf("in-swap response amount exceeds " +
			"int64 range")
	}
	if len(resp.GetServerPubkey()) == 0 {
		return nil, fmt.Errorf("in-swap response missing server pubkey")
	}

	serverPubkey, err := btcec.ParsePubKey(resp.GetServerPubkey())
	if err != nil {
		return nil, fmt.Errorf("parse server pubkey: %w", err)
	}

	cfg, err := vhtlcConfigFromProto(resp.GetVhtlcConfig())
	if err != nil {
		return nil, err
	}

	return &InSwapConfig{
		PaymentHash:    paymentHash,
		AmountSat:      int64(resp.GetAmountSat()),
		FeeSat:         resp.GetFeeSat(),
		ServerPubkey:   serverPubkey,
		VHTLCConfig:    *cfg,
		Expiry:         expiryTime,
		SettlementType: settlementType,
		CreditQuote:    creditQuote,
		AssetRef:       assetRef,
		AssetAmount:    assetAmount,
		AssetTermsSignature: append(
			[]byte(nil), resp.GetAssetTermsSignature()...,
		),
	}, nil
}

// inSwapQuoteFromProto converts one generated in-swap quote into the local SDK
// shape.
func inSwapQuoteFromProto(resp *swaprpc.QuoteInSwapResponse) (*InSwapQuote,
	error) {

	if resp == nil {
		return nil, fmt.Errorf("in-swap quote response must be " +
			"provided")
	}

	if len(resp.GetPaymentHash()) != lntypes.HashSize {
		return nil, fmt.Errorf("in-swap quote payment hash must be "+
			"%d bytes", lntypes.HashSize)
	}

	assetRef := resp.GetAssetRef()
	assetAmount := resp.GetAssetAmount()
	isAsset := assetRef != "" || assetAmount != 0

	if !isAsset && resp.GetInvoiceAmountSat() == 0 {
		return nil, fmt.Errorf("in-swap quote invoice amount must be " +
			"positive")
	}

	if resp.GetFeeSat() > maxInt64Uint {
		return nil, fmt.Errorf("in-swap quote fee exceeds int64 range")
	}

	if resp.GetInvoiceAmountSat() > maxInt64Uint-resp.GetFeeSat() {
		return nil, fmt.Errorf("in-swap quote amount exceeds int64 " +
			"range")
	}

	if resp.GetExpiry() == nil {
		return nil, fmt.Errorf("in-swap quote missing expiry")
	}

	expiryTime := resp.GetExpiry().AsTime()
	if expiryTime.IsZero() {
		return nil, fmt.Errorf("in-swap quote expiry must be non-zero")
	}

	settlementType, err := settlementTypeFromProto(
		resp.GetSettlementType(),
	)
	if err != nil {
		return nil, err
	}

	creditQuote := creditQuoteFromProto(resp.GetCreditQuote())
	if isAsset {
		canonicalRef, err := validateAssetInSwapQuoteProto(
			resp, settlementType, assetRef, assetAmount,
		)
		if err != nil {
			return nil, err
		}
		assetRef = canonicalRef
	} else if err := validateBitcoinInSwapQuoteProto(
		resp, settlementType, creditQuote,
	); err != nil {
		return nil, err
	}

	var (
		paymentHash        lntypes.Hash
		receiverVHTLCKey   *btcec.PublicKey
		assetTermsSigBytes []byte
	)
	copy(paymentHash[:], resp.GetPaymentHash())
	if isAsset {
		if len(resp.GetReceiverVhtlcPubkey()) == 0 {
			return nil, fmt.Errorf("in-swap asset quote missing " +
				"receiver vHTLC pubkey")
		}
		var err error
		receiverVHTLCKey, err = btcec.ParsePubKey(
			resp.GetReceiverVhtlcPubkey(),
		)
		if err != nil {
			return nil, fmt.Errorf("parse in-swap quote receiver "+
				"vHTLC pubkey: %w", err)
		}
		assetTermsSigBytes = append(
			[]byte(nil), resp.GetAssetTermsSignature()...,
		)
	}

	return &InSwapQuote{
		PaymentHash:         paymentHash,
		InvoiceAmountSat:    resp.GetInvoiceAmountSat(),
		AmountSat:           resp.GetAmountSat(),
		FeeSat:              resp.GetFeeSat(),
		Expiry:              expiryTime,
		SettlementType:      settlementType,
		ExceedsMaxFee:       resp.GetExceedsMaxFee(),
		CreditQuote:         creditQuote,
		AssetRef:            assetRef,
		AssetAmount:         assetAmount,
		ReceiverVHTLCPubkey: receiverVHTLCKey,
		AssetTermsSignature: assetTermsSigBytes,
	}, nil
}

// validateAssetInSwapQuoteProto validates asset-specific quote fields and
// returns the canonical asset reference string.
func validateAssetInSwapQuoteProto(resp *swaprpc.QuoteInSwapResponse,
	settlementType SettlementType, assetRef string,
	assetAmount uint64) (string, error) {

	if settlementType != SettlementTypeInArk {
		return "", fmt.Errorf("asset in-swap quote must use in_ark "+
			"settlement, got %q", settlementType)
	}
	parsedRef, err := tapsdk.ParseAssetRef(assetRef)
	if err != nil {
		return "", fmt.Errorf("in-swap quote invalid asset ref: %w",
			err)
	}
	if assetAmount == 0 || assetAmount > maxInt64Uint {
		return "", fmt.Errorf("in-swap quote asset amount must be a " +
			"positive int64")
	}
	if resp.GetFeeSat() != 0 {
		return "", fmt.Errorf("in-ark asset quote fee must be zero")
	}

	return parsedRef.String(), nil
}

// validateBitcoinInSwapQuoteProto validates sat-denominated quote totals for
// plain Bitcoin settlements.
func validateBitcoinInSwapQuoteProto(resp *swaprpc.QuoteInSwapResponse,
	settlementType SettlementType, creditQuote *CreditQuote) error {

	switch settlementType {
	case SettlementTypeCredit:
		if resp.GetAmountSat() != 0 {
			return fmt.Errorf("credit in-swap quote amount must " +
				"be zero")
		}

	case SettlementTypeMixed:
		if creditQuote == nil {
			return fmt.Errorf("mixed in-swap quote missing " +
				"credit quote")
		}
		if resp.GetAmountSat() != creditQuote.ArkFundingSat {
			return fmt.Errorf("mixed in-swap quote amount %d does "+
				"not equal ark funding %d", resp.GetAmountSat(),
				creditQuote.ArkFundingSat)
		}

	default:
		if resp.GetAmountSat() == 0 {
			return fmt.Errorf("in-swap quote amount must be " +
				"positive")
		}

		expectedAmount := resp.GetInvoiceAmountSat() + resp.GetFeeSat()
		if resp.GetAmountSat() != expectedAmount {
			return fmt.Errorf("in-swap quote amount %d does not "+
				"equal invoice amount %d plus fee %d",
				resp.GetAmountSat(), resp.GetInvoiceAmountSat(),
				resp.GetFeeSat())
		}
	}

	return nil
}

func creditFundingSourceToProto(source CreditFundingSource) (
	swaprpc.CreditFundingSource, error) {

	switch source {
	case CreditFundingLightningReceive:
		return wireCreditFundingLightningReceive, nil

	case CreditFundingArkTopUp:
		wireSource := swaprpc.
			CreditFundingSource_CREDIT_FUNDING_SOURCE_ARK_TOPUP

		return wireSource, nil

	default:
		return 0, fmt.Errorf("unknown credit funding source %q", source)
	}
}

func creditOperationFromCreate(
	resp *swaprpc.CreateCreditResponse) CreditOperation {

	if resp == nil {
		return CreditOperation{}
	}

	op := CreditOperation{
		OperationID: resp.GetOperationId(),
		Type:        CreditOperationFunding,
		State:       creditStateFromProto(resp.GetState()),
		AmountSat:   resp.GetAmountSat(),
		PaymentHash: creditPaymentHashFromProto(
			resp.GetPaymentHash(),
		),
		Invoice: resp.GetInvoice(),
		DestinationKey: append(
			[]byte(nil), resp.GetDestinationPubkey()...,
		),
	}
	if expiresAt := resp.GetExpiresAt(); expiresAt != nil {
		expires := expiresAt.AsTime()
		op.ExpiresAt = &expires
	}

	return op
}

func creditOperationFromProto(resp *swaprpc.CreditOperation) CreditOperation {
	if resp == nil {
		return CreditOperation{}
	}

	op := CreditOperation{
		OperationID: resp.GetOperationId(),
		Type:        creditTypeFromProto(resp.GetType()),
		State:       creditStateFromProto(resp.GetState()),
		AmountSat:   resp.GetAmountSat(),
		PaymentHash: creditPaymentHashFromProto(
			resp.GetPaymentHash(),
		),
		Invoice: resp.GetInvoice(),
		DestinationKey: append(
			[]byte(nil), resp.GetDestinationPubkey()...,
		),
		SessionID: resp.GetSessionId(),
		LastError: resp.GetLastError(),
	}
	if createdAt := resp.GetCreatedAt(); createdAt != nil {
		op.CreatedAt = createdAt.AsTime()
	}
	if updatedAt := resp.GetUpdatedAt(); updatedAt != nil {
		op.UpdatedAt = updatedAt.AsTime()
	}
	if completedAt := resp.GetCompletedAt(); completedAt != nil {
		completed := completedAt.AsTime()
		op.CompletedAt = &completed
	}

	return op
}

func creditLedgerEntryFromProto(
	resp *swaprpc.CreditLedgerEntry) CreditLedgerEntry {

	if resp == nil {
		return CreditLedgerEntry{}
	}

	entry := CreditLedgerEntry{
		EntryID:     resp.GetEntryId(),
		OperationID: resp.GetOperationId(),
		Direction:   resp.GetDirection(),
		AmountSat:   resp.GetAmountSat(),
	}
	if createdAt := resp.GetCreatedAt(); createdAt != nil {
		entry.CreatedAt = createdAt.AsTime()
	}

	return entry
}

func creditPaymentHashFromProto(raw []byte) *lntypes.Hash {
	if len(raw) != lntypes.HashSize {
		return nil
	}

	var hash lntypes.Hash
	copy(hash[:], raw)

	return &hash
}

func creditTypeFromProto(typ swaprpc.CreditOperationType) CreditOperationType {
	switch typ {
	case swaprpc.CreditOperationType_CREDIT_OPERATION_TYPE_FUNDING:
		return CreditOperationFunding

	case swaprpc.CreditOperationType_CREDIT_OPERATION_TYPE_PAY:
		return CreditOperationPay

	case swaprpc.CreditOperationType_CREDIT_OPERATION_TYPE_REDEMPTION:
		return CreditOperationRedemption

	case swaprpc.CreditOperationType_CREDIT_OPERATION_TYPE_RECEIVE:
		return CreditOperationReceive

	default:
		return ""
	}
}

func creditStateFromProto(
	state swaprpc.CreditOperationState) CreditOperationState {

	switch state {
	case swaprpc.CreditOperationState_CREDIT_OPERATION_STATE_CREATED:
		return CreditStateCreated

	case swaprpc.
		CreditOperationState_CREDIT_OPERATION_STATE_AWAITING_PAYMENT:
		return CreditStateAwaitingPayment

	case swaprpc.CreditOperationState_CREDIT_OPERATION_STATE_CREDITED:
		return CreditStateCredited

	case swaprpc.CreditOperationState_CREDIT_OPERATION_STATE_RESERVED:
		return CreditStateReserved

	case swaprpc.
		CreditOperationState_CREDIT_OPERATION_STATE_PAYING_LIGHTNING:
		return CreditStatePayingLightning

	case swaprpc.CreditOperationState_CREDIT_OPERATION_STATE_DEBITED:
		return CreditStateDebited

	case swaprpc.CreditOperationState_CREDIT_OPERATION_STATE_SENDING_OOR:
		return CreditStateSendingOOR

	case swaprpc.CreditOperationState_CREDIT_OPERATION_STATE_REDEEMED:
		return CreditStateRedeemed

	case swaprpc.CreditOperationState_CREDIT_OPERATION_STATE_RELEASED:
		return CreditStateReleased

	case swaprpc.CreditOperationState_CREDIT_OPERATION_STATE_EXPIRED:
		return CreditStateExpired

	case swaprpc.CreditOperationState_CREDIT_OPERATION_STATE_FAILED:
		return CreditStateFailed

	default:
		return ""
	}
}

func creditQuoteFromProto(resp *swaprpc.CreditQuote) *CreditQuote {
	if resp == nil {
		return nil
	}

	return &CreditQuote{
		MustUseCredit:      resp.GetMustUseCredit(),
		CreditAppliedSat:   resp.GetCreditAppliedSat(),
		CreditShortfallSat: resp.GetCreditShortfallSat(),
		CreditTopupSat:     resp.GetCreditTopupSat(),
		ArkFundingSat:      resp.GetArkFundingSat(),
	}
}

// settlementTypeFromProto converts the wire settlement enum, treating
// unspecified as Lightning for compatibility with older test fixtures.
func settlementTypeFromProto(wireType swaprpc.SettlementType) (SettlementType,
	error) {

	switch wireType {
	case swaprpc.SettlementType_SETTLEMENT_TYPE_UNSPECIFIED,
		swaprpc.SettlementType_SETTLEMENT_TYPE_LIGHTNING:
		return SettlementTypeLightning, nil

	case swaprpc.SettlementType_SETTLEMENT_TYPE_IN_ARK:
		return SettlementTypeInArk, nil

	case swaprpc.SettlementType_SETTLEMENT_TYPE_CREDIT:
		return SettlementTypeCredit, nil

	case swaprpc.SettlementType_SETTLEMENT_TYPE_MIXED:
		return SettlementTypeMixed, nil

	default:
		return "", fmt.Errorf("unknown settlement type %v", wireType)
	}
}

// isNonZeroAssetRoot reports whether raw is a 32-byte non-zero Taproot Asset
// commitment sibling root.
func isNonZeroAssetRoot(raw []byte) bool {
	if len(raw) != 32 {
		return false
	}
	var zero [32]byte

	return !bytes.Equal(raw, zero[:])
}

// Ensure GRPCSwapServerConn satisfies the SwapServerConn and
// AssetSwapServerConn interfaces.
var (
	_ SwapServerConn      = (*GRPCSwapServerConn)(nil)
	_ AssetSwapServerConn = (*GRPCSwapServerConn)(nil)
)
