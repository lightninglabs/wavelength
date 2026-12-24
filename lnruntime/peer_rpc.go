package lnruntime

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/psbt/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/google/uuid"
	"github.com/lightninglabs/wavelength/arkchannel"
	mailboxrpc "github.com/lightninglabs/wavelength/mailbox/rpc"
	"github.com/lightninglabs/wavelength/rpc/arkchannelrpc"
	"github.com/lightningnetwork/lnd/input"
	"github.com/lightningnetwork/lnd/lntypes"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const peerControlService = "arkchannelrpc.ArkChannelPeerService"

var peerControlMethods = map[string]struct{}{
	"GetPeerInfo":           {},
	"GetChannelState":       {},
	"SyncFunding":           {},
	"CooperativeClose":      {},
	"AbortCooperativeClose": {},
	"QuotePayment":          {},
	"PreparePayment":        {},
	"CancelPayment":         {},
}

// IsPeerControlRoute reports whether one mailbox route belongs to the unified
// Ark channel peer protocol.
func IsPeerControlRoute(service, method string) bool {
	if service != peerControlService {
		return false
	}
	_, ok := peerControlMethods[method]

	return ok
}

// PeerControlOwnsReplay reports whether the channel FSM or read-only handler
// owns idempotent replay for the route, allowing the outer execution journal to
// skip storing a request/response envelope. AbortCooperativeClose stays
// journaled so a delayed abort cannot cancel a later unsigned close attempt.
func PeerControlOwnsReplay(service, method string) bool {
	if !IsPeerControlRoute(service, method) {
		return false
	}

	switch method {
	case "GetPeerInfo", "GetChannelState", "CooperativeClose",
		"QuotePayment":
		return true

	default:
		return false
	}
}

// OutgoingPaymentPreparation fixes the fee-inclusive private amount and
// channel bindings before dispatch. For multipart holds the first channel
// is repeated in Parts, which accounts for the complete private amount.
type OutgoingPaymentPreparation struct {
	PaymentHash   lntypes.Hash
	PrivateAmount btcutil.Amount
	Fee           btcutil.Amount
	ChannelID     arkchannel.ID
	ReservedSCID  uint64
	Parts         []arkchannel.PaymentPart
	PaymentAddr   [32]byte
}

// PaymentBridgeCoordinator is the narrow swap-server-owned public Lightning
// boundary exposed to one authenticated private channel endpoint.
type PaymentBridgeCoordinator interface {
	// QuoteOutgoingPayment returns the hub's fee for an invoice. It must
	// not store anything or reserve liquidity.
	QuoteOutgoingPayment(context.Context, [33]byte, string,
		...arkchannel.PaymentPart) (btcutil.Amount, error)

	PrepareOutgoingPayment(context.Context, [33]byte, string,
		btcutil.Amount,
		...arkchannel.PaymentPart) (OutgoingPaymentPreparation, error)

	CancelOutgoingPayment(context.Context, [33]byte, lntypes.Hash,
		string) error

	RegisterIncomingPayment(context.Context, [33]byte, lntypes.Hash,
		btcutil.Amount, uint64) (arkchannel.ID, error)

	CancelIncomingPayment(context.Context, [33]byte, lntypes.Hash,
		string) error
}

// FundingPeerInfo contains immutable hub policy needed to construct a client
// funded channel intent.
type FundingPeerInfo struct {
	HubNodeKey       [33]byte
	HubArkKey        [33]byte
	HubChannelKey    [33]byte
	ArkOperatorKey   [33]byte
	ChannelDelay     uint32
	FunderDelay      uint32
	MinimumExitDelay uint32
}

// Validate rejects incomplete channel policy before terms are registered.
func (i FundingPeerInfo) Validate() error {
	for name, key := range map[string][33]byte{
		"hub node":     i.HubNodeKey,
		"hub Ark":      i.HubArkKey,
		"hub channel":  i.HubChannelKey,
		"Ark operator": i.ArkOperatorKey,
	} {
		if _, err := parseCompressedKey(name, key); err != nil {
			return err
		}
	}
	if i.ChannelDelay == 0 || i.FunderDelay <= i.ChannelDelay ||
		i.MinimumExitDelay == 0 {
		return fmt.Errorf("invalid Ark channel delay policy")
	}

	return nil
}

// PeerChannelState is the hub's authoritative durable snapshot plus live native
// lnd readiness barriers returned by GetChannelState.
type PeerChannelState struct {
	Snapshot         arkchannel.Snapshot
	Revision         uint64
	FundingFinalized bool
	ChannelActive    bool
}

// ProcessFundingPeer is the authenticated coordination surface used by one
// channel-creation process.
type ProcessFundingPeer interface {
	GetPeerInfo(context.Context) (FundingPeerInfo, error)

	GetChannelState(context.Context,
		arkchannel.ID) (PeerChannelState, error)

	RegisterPromotion(context.Context,
		arkchannel.Terms) (arkchannel.Record, error)

	BindPreparedOOR(context.Context, arkchannel.ID,
		arkchannel.VTXOBinding) (arkchannel.Record, error)
}

// ProcessPaymentPeer is the private-channel payment surface exposed by the
// authenticated hub endpoint.
type ProcessPaymentPeer interface {
	QuoteOutgoingPayment(context.Context, string,
		...arkchannel.PaymentPart) (btcutil.Amount, error)

	PrepareOutgoingPayment(context.Context, string, btcutil.Amount,
		...arkchannel.PaymentPart) (OutgoingPaymentPreparation, error)

	CancelOutgoingPayment(context.Context, lntypes.Hash, string) error

	RegisterIncomingPayment(context.Context, lntypes.Hash, btcutil.Amount,
		uint64) (arkchannel.ID, error)

	CancelIncomingPayment(context.Context, lntypes.Hash, string) error
}

// MailboxPeerClient adapts the ArkChannelPeerService mailbox
// client to funding, recovery, cooperative close, and payment bridge callers.
type MailboxPeerClient struct {
	client *arkchannelrpc.ArkChannelPeerServiceMailboxClient
}

// NewMailboxPeerClient constructs a typed peer client over mailbox RPC.
func NewMailboxPeerClient(client mailboxrpc.RPCClient) (*MailboxPeerClient,
	error) {

	if client == nil {
		return nil, fmt.Errorf("Ark channel peer mailbox client is " +
			"required")
	}

	return &MailboxPeerClient{
		client: arkchannelrpc.NewArkChannelPeerServiceMailboxClient(
			client,
		),
	}, nil
}

// GetPeerInfo loads the hub's immutable channel policy.
func (p *MailboxPeerClient) GetPeerInfo(ctx context.Context) (FundingPeerInfo,
	error) {

	resp, err := p.client.GetPeerInfo(
		ctx, &arkchannelrpc.GetPeerInfoRequest{},
	)
	if err != nil {
		return FundingPeerInfo{}, err
	}

	return fundingPeerInfoFromRPC(resp)
}

// GetChannelState loads the hub's durable snapshot and live native barriers.
func (p *MailboxPeerClient) GetChannelState(ctx context.Context,
	id arkchannel.ID) (PeerChannelState, error) {

	resp, err := p.client.GetChannelState(
		ctx, &arkchannelrpc.GetChannelStateRequest{
			ChannelId: id[:],
		},
	)
	if err != nil {
		return PeerChannelState{}, err
	}
	snapshot, err := arkchannel.DecodeSnapshot(resp.GetSnapshotTlv())
	if err != nil {
		return PeerChannelState{}, fmt.Errorf("decode peer channel "+
			"state: %w", err)
	}
	if snapshot.Terms.ID != id {
		return PeerChannelState{}, fmt.Errorf("hub returned another " +
			"channel")
	}

	return PeerChannelState{
		Snapshot:         snapshot,
		Revision:         resp.GetRevision(),
		FundingFinalized: resp.GetFundingFinalized(),
		ChannelActive:    resp.GetChannelActive(),
	}, nil
}

// RegisterPromotion registers immutable terms before wallet VTXO preparation.
func (p *MailboxPeerClient) RegisterPromotion(ctx context.Context,
	terms arkchannel.Terms) (arkchannel.Record, error) {

	resp, err := p.client.SyncFunding(
		ctx, &arkchannelrpc.SyncFundingRequest{
			ChannelId: terms.ID[:],
			Step: &arkchannelrpc.SyncFundingRequest_Register{
				Register: channelTermsToRPC(terms),
			},
		}, fundingRPCOptions(terms.ID, "register"),
	)
	if err != nil {
		return arkchannel.Record{}, err
	}

	return recordSummaryFromRPC(terms, resp.GetChannel())
}

// BindPreparedOOR installs the prepared VTXO output before BOLT open_channel.
func (p *MailboxPeerClient) BindPreparedOOR(ctx context.Context,
	id arkchannel.ID, binding arkchannel.VTXOBinding) (arkchannel.Record,
	error) {

	resp, err := p.client.SyncFunding(
		ctx, &arkchannelrpc.SyncFundingRequest{
			ChannelId: id[:],
			Step: &arkchannelrpc.SyncFundingRequest_BindOor{
				BindOor: channelBindingToRPC(binding),
			},
		}, fundingRPCOptions(id, "bind"),
	)
	if err != nil {
		return arkchannel.Record{}, err
	}
	if resp.GetChannel() == nil {
		return arkchannel.Record{}, fmt.Errorf("funding peer " +
			"returned an empty channel")
	}

	return arkchannel.Record{Revision: resp.GetChannel().GetRevision()}, nil
}

// SignBacking asks the hub to validate and sign the funding PSBT against its
// already-stored channel terms, binding, and native lnd reservation.
func (p *MailboxPeerClient) SignBacking(ctx context.Context, id arkchannel.ID,
	_ arkchannel.Terms, _ arkchannel.VTXOBinding, packet *psbt.Packet) (
	input.Signature, error) {

	if packet == nil {
		return nil, fmt.Errorf("lnd funding PSBT is required")
	}
	var encoded bytes.Buffer
	if err := packet.Serialize(&encoded); err != nil {
		return nil, err
	}
	resp, err := p.client.SyncFunding(
		ctx, &arkchannelrpc.SyncFundingRequest{
			ChannelId: id[:],
			Step: &arkchannelrpc.SyncFundingRequest_SignBackingPsbt{
				SignBackingPsbt: encoded.Bytes(),
			},
		}, fundingRPCOptions(id, "sign-backing"),
	)
	if err != nil {
		return nil, err
	}

	return schnorr.ParseSignature(resp.GetSignature())
}

// InstallBacking registers the signed backing transaction on the hub.
func (p *MailboxPeerClient) InstallBacking(ctx context.Context,
	id arkchannel.ID, _ arkchannel.Terms, _ arkchannel.VTXOBinding,
	backing arkchannel.Backing) error {

	_, err := p.client.SyncFunding(
		ctx, &arkchannelrpc.SyncFundingRequest{
			ChannelId: id[:],
			Step: &arkchannelrpc.SyncFundingRequest_InstallBacking{
				InstallBacking: channelBackingToRPC(backing),
			},
		}, fundingRPCOptions(id, "install-backing"),
	)

	return err
}

// InstallRecoveryPackage installs the finalized recovery package on the hub and
// records both endpoints' recovery readiness in one call.
func (p *MailboxPeerClient) InstallRecoveryPackage(ctx context.Context,
	id arkchannel.ID, _ arkchannel.Terms, _ arkchannel.VTXOBinding,
	recovery arkchannel.RecoveryPackage) error {

	msg, err := ChannelRecoveryToRPC(recovery)
	if err != nil {
		return err
	}
	_, err = p.client.SyncFunding(
		ctx, &arkchannelrpc.SyncFundingRequest{
			ChannelId: id[:],
			Step: &arkchannelrpc.SyncFundingRequest_InstallRecovery{
				InstallRecovery: msg,
			},
		}, fundingRPCOptions(id, "install-recovery"),
	)

	return err
}

// FundingFinalized queries the hub's native pending-open durability barrier.
func (p *MailboxPeerClient) FundingFinalized(ctx context.Context,
	terms arkchannel.Terms, backing arkchannel.Backing) (bool, error) {

	state, err := p.GetChannelState(ctx, terms.ID)
	if err != nil {
		return false, err
	}
	if state.Snapshot.Terms != terms || state.Snapshot.Backing == nil ||
		!sameFundingBacking(*state.Snapshot.Backing, backing) {
		return false, fmt.Errorf("hub backing does not match local " +
			"channel")
	}

	return state.FundingFinalized, nil
}

// ChannelActive queries the hub's active native link state.
func (p *MailboxPeerClient) ChannelActive(ctx context.Context,
	terms arkchannel.Terms, backing arkchannel.Backing) (bool, error) {

	state, err := p.GetChannelState(ctx, terms.ID)
	if err != nil {
		return false, err
	}
	if state.Snapshot.Terms != terms || state.Snapshot.Backing == nil ||
		!sameFundingBacking(*state.Snapshot.Backing, backing) {
		return false, fmt.Errorf("hub backing does not match local " +
			"channel")
	}

	return state.ChannelActive, nil
}

// ApplyChannelEvent records one cross-endpoint funding barrier on the hub.
func (p *MailboxPeerClient) ApplyChannelEvent(ctx context.Context,
	id arkchannel.ID, event arkchannel.Event) (arkchannel.Record, error) {

	rpcEvent, step, err := channelEventToRPC(event)
	if err != nil {
		return arkchannel.Record{}, err
	}
	resp, err := p.client.SyncFunding(
		ctx, &arkchannelrpc.SyncFundingRequest{
			ChannelId: id[:],
			Step: &arkchannelrpc.SyncFundingRequest_ApplyEvent{
				ApplyEvent: rpcEvent,
			},
		}, fundingRPCOptions(id, step),
	)
	if err != nil {
		return arkchannel.Record{}, err
	}
	if resp.GetChannel() == nil {
		return arkchannel.Record{}, fmt.Errorf("funding peer " +
			"returned an empty channel")
	}

	return arkchannel.Record{Revision: resp.GetChannel().GetRevision()}, nil
}

// GetCooperativeCloseTerms quotes the hub's payout destination without
// quiescing either channel endpoint.
func (p *MailboxPeerClient) GetCooperativeCloseTerms(ctx context.Context,
	id arkchannel.ID, clientScript []byte) (
	arkchannel.CooperativeCloseRequest, error) {

	step := &arkchannelrpc.CooperativeCloseRPCRequest_GetTermsClientScript{
		GetTermsClientScript: append([]byte(nil), clientScript...),
	}
	resp, err := p.client.CooperativeClose(
		ctx, &arkchannelrpc.CooperativeCloseRPCRequest{
			ChannelId: id[:],
			Step:      step,
		}, closeRPCOptions(id, "terms"),
	)
	if err != nil {
		return arkchannel.CooperativeCloseRequest{}, err
	}
	req := arkchannel.CooperativeCloseRequest{
		Initiator: arkchannel.PartyClient,
		ClientDeliveryScript: append(
			[]byte(nil), resp.GetClientDeliveryScript()...,
		),
		HubDeliveryScript: append(
			[]byte(nil), resp.GetHubDeliveryScript()...,
		),
	}
	if err := req.Validate(); err != nil {
		return arkchannel.CooperativeCloseRequest{}, err
	}

	return req, nil
}

// CompleteCooperativeClose asks the hub to quiesce, verify clean balances, and
// return its compact 3-of-3 OOR authorization.
func (p *MailboxPeerClient) CompleteCooperativeClose(ctx context.Context,
	id arkchannel.ID, terms arkchannel.Terms, source arkchannel.VTXOBinding,
	request arkchannel.CooperativeCloseRequest,
	proposal arkchannel.CooperativeCloseProposal) (
	arkchannel.CooperativeClose, error) {

	signReq := &arkchannelrpc.CooperativeCloseSign{
		ClientDeliveryScript: request.ClientDeliveryScript,
		HubDeliveryScript:    request.HubDeliveryScript,
		CommitmentHeight:     proposal.CommitmentHeight,
		ClientBalanceSat:     int64(proposal.ClientBalance),
		HubBalanceSat:        int64(proposal.HubBalance),
		HubOutputFloorSat:    int64(request.HubOutputFloor),
	}
	resp, err := p.client.CooperativeClose(
		ctx, &arkchannelrpc.CooperativeCloseRPCRequest{
			ChannelId: id[:],
			Step: &arkchannelrpc.CooperativeCloseRPCRequest_Sign{
				Sign: signReq,
			},
		}, closeRPCOptions(id, "complete"),
	)
	if err != nil {
		return arkchannel.CooperativeClose{}, err
	}
	txID, err := rpcHash("cooperative close txid", resp.GetTxid())
	if err != nil {
		return arkchannel.CooperativeClose{}, err
	}
	clientBal, err := rpcAmount(
		"client balance", resp.GetClientBalanceSat(),
	)
	if err != nil {
		return arkchannel.CooperativeClose{}, err
	}
	hubBal, err := rpcAmount("hub balance", resp.GetHubBalanceSat())
	if err != nil {
		return arkchannel.CooperativeClose{}, err
	}
	template, err := arkchannel.NewCooperativeCloseTemplate(
		terms, source, request, clientBal, hubBal,
		resp.GetCommitmentHeight(),
	)
	if err != nil {
		return arkchannel.CooperativeClose{}, err
	}

	return arkchannel.CooperativeClose{
		Proposal:    template.Proposal(),
		Transaction: append([]byte(nil), resp.GetSignatures()...),
		TxID:        txID,
	}, nil
}

// ConfirmCooperativeClose proves durable client receipt of hub signatures.
func (p *MailboxPeerClient) ConfirmCooperativeClose(ctx context.Context,
	id arkchannel.ID, receipt chainhash.Hash) error {

	step := &arkchannelrpc.CooperativeCloseRPCRequest_ConfirmReceipt{
		ConfirmReceipt: receipt[:],
	}
	_, err := p.client.CooperativeClose(
		ctx, &arkchannelrpc.CooperativeCloseRPCRequest{
			ChannelId: id[:],
			Step:      step,
		}, closeRPCOptions(id, "confirm"),
	)

	return err
}

// PublishCooperativeClose reports the finalized OOR txid and waits for hub
// archival.
func (p *MailboxPeerClient) PublishCooperativeClose(ctx context.Context,
	id arkchannel.ID, txID chainhash.Hash) (chainhash.Hash, error) {

	step := &arkchannelrpc.CooperativeCloseRPCRequest_PublishTxid{
		PublishTxid: txID[:],
	}
	resp, err := p.client.CooperativeClose(
		ctx, &arkchannelrpc.CooperativeCloseRPCRequest{
			ChannelId: id[:],
			Step:      step,
		}, closeRPCOptions(id, "publish"),
	)
	if err != nil {
		return chainhash.Hash{}, err
	}
	if !resp.GetHubFinalized() {
		return chainhash.Hash{}, fmt.Errorf("hub did not finalize " +
			"cooperative close")
	}

	return rpcHash("cooperative close settlement txid", resp.GetTxid())
}

// AbortCooperativeClose releases the hub's quiescence barrier before signing.
// Each abort decision uses a fresh idempotency key so a new close attempt
// cannot consume a cached abort response from an earlier aborted close.
func (p *MailboxPeerClient) AbortCooperativeClose(ctx context.Context,
	id arkchannel.ID) error {

	_, err := p.client.AbortCooperativeClose(
		ctx, &arkchannelrpc.AbortCooperativeCloseRequest{
			ChannelId: id[:],
		}, closeRPCOptions(id, "abort/"+uuid.NewString()),
	)

	return err
}

// QuoteOutgoingPayment asks the hub for its current fee on an invoice. It
// reserves nothing on either side. A hub without the method refuses the route.
func (p *MailboxPeerClient) QuoteOutgoingPayment(ctx context.Context,
	paymentRequest string, available ...arkchannel.PaymentPart) (
	btcutil.Amount, error) {

	resp, err := p.client.QuotePayment(
		ctx, &arkchannelrpc.QuotePaymentRequest{
			PaymentRequest: paymentRequest,
			Liquidity: &arkchannelrpc.PaymentLiquidity{
				Available: PaymentPartsToRPC(available),
			},
		},
	)
	if err != nil {
		return 0, err
	}
	fee := btcutil.Amount(resp.GetFeeSat())
	if fee < 0 || fee > btcutil.MaxSatoshi {
		return 0, fmt.Errorf("payment fee %d sat is out of range", fee)
	}

	return fee, nil
}

// PrepareOutgoingPayment asks the hub to quote and install a private hold leg.
func (p *MailboxPeerClient) PrepareOutgoingPayment(ctx context.Context,
	paymentRequest string, maxFee btcutil.Amount,
	available ...arkchannel.PaymentPart) (OutgoingPaymentPreparation,
	error) {

	if maxFee < 0 {
		return OutgoingPaymentPreparation{}, fmt.Errorf("maximum fee " +
			"cannot be negative")
	}
	dir := &arkchannelrpc.PreparePaymentRequest_Outgoing{
		Outgoing: &arkchannelrpc.PrepareOutgoingPayment{
			PaymentRequest: paymentRequest,
			MaxFeeSat:      uint64(maxFee),
			Liquidity: &arkchannelrpc.PaymentLiquidity{
				Available: PaymentPartsToRPC(available),
			},
		},
	}
	resp, err := p.client.PreparePayment(
		ctx, &arkchannelrpc.PreparePaymentRequest{
			Direction: dir,
		},
	)
	if err != nil {
		return OutgoingPaymentPreparation{}, err
	}
	hash, err := rpcPaymentHash(resp.GetPaymentHash())
	if err != nil {
		return OutgoingPaymentPreparation{}, err
	}
	amount, err := positiveRPCAmount(
		"private payment amount", resp.GetPrivateAmountSat(),
	)
	if err != nil {
		return OutgoingPaymentPreparation{}, err
	}
	if resp.GetFeeSat() < 0 {
		return OutgoingPaymentPreparation{}, fmt.Errorf("payment fee " +
			"cannot be negative")
	}
	id, err := rpcChannelID(resp.GetChannelId())
	if err != nil {
		return OutgoingPaymentPreparation{}, err
	}
	if resp.GetReservedScid() == 0 {
		return OutgoingPaymentPreparation{}, fmt.Errorf("private " +
			"payment SCID is required")
	}

	prep := OutgoingPaymentPreparation{
		PaymentHash:   hash,
		PrivateAmount: amount,
		Fee:           btcutil.Amount(resp.GetFeeSat()),
		ChannelID:     id,
		ReservedSCID:  resp.GetReservedScid(),
	}
	if err := prep.decodePaymentSplit(resp); err != nil {
		return OutgoingPaymentPreparation{}, err
	}

	return prep, nil
}

// CancelOutgoingPayment releases an unused outgoing hold invoice.
func (p *MailboxPeerClient) CancelOutgoingPayment(ctx context.Context,
	hash lntypes.Hash, reason string) error {

	return p.cancelPayment(ctx, hash, false, reason)
}

// RegisterIncomingPayment binds a public receive route to an active channel.
func (p *MailboxPeerClient) RegisterIncomingPayment(ctx context.Context,
	hash lntypes.Hash, amount btcutil.Amount, reservedSCID uint64) (
	arkchannel.ID, error) {

	if amount <= 0 || reservedSCID == 0 {
		return arkchannel.ID{}, fmt.Errorf("incoming payment amount " +
			"and SCID are required")
	}
	dir := &arkchannelrpc.PreparePaymentRequest_Incoming{
		Incoming: &arkchannelrpc.RegisterIncomingPayment{
			PaymentHash:  hash[:],
			AmountSat:    int64(amount),
			ReservedScid: reservedSCID,
		},
	}
	resp, err := p.client.PreparePayment(
		ctx, &arkchannelrpc.PreparePaymentRequest{
			Direction: dir,
		},
	)
	if err != nil {
		return arkchannel.ID{}, err
	}
	id, err := rpcChannelID(resp.GetChannelId())
	if err != nil || id == (arkchannel.ID{}) {
		return arkchannel.ID{}, fmt.Errorf("hub did not select an " +
			"active channel")
	}

	return id, nil
}

// CancelIncomingPayment releases a registered receive route before settlement.
func (p *MailboxPeerClient) CancelIncomingPayment(ctx context.Context,
	hash lntypes.Hash, reason string) error {

	return p.cancelPayment(ctx, hash, true, reason)
}

func (p *MailboxPeerClient) cancelPayment(ctx context.Context,
	hash lntypes.Hash, incoming bool, reason string) error {

	if reason == "" {
		return fmt.Errorf("payment cancellation reason is required")
	}
	step := "cancel-outgoing-payment"
	if incoming {
		step = "cancel-incoming-payment"
	}
	resp, err := p.client.CancelPayment(
		ctx, &arkchannelrpc.CancelPaymentRequest{
			PaymentHash: hash[:],
			Incoming:    incoming,
			Reason:      reason,
		}, fundingRPCOptions(arkchannel.ID(hash), step),
	)
	if err != nil {
		return err
	}
	if !resp.GetCancelled() {
		return fmt.Errorf("payment was not cancelled")
	}

	return nil
}

// PeerRPCServerConfig contains one authenticated client's hub-side channel
// services.
type PeerRPCServerConfig struct {
	RemoteNode [33]byte
	Info       FundingPeerInfo
	Service    *arkchannel.Service
	Funding    *NativeFundingEndpoint
	Node       *NativeNode
	Recovery   ChannelRecoveryManager
	Close      *HubCooperativeCloseProcess
	Bridge     PaymentBridgeCoordinator
}

// PeerRPCServer serves the ArkChannelPeerService for one
// authenticated client.
type PeerRPCServer struct {
	cfg PeerRPCServerConfig
}

// NewPeerRPCServer constructs one authenticated peer control service.
func NewPeerRPCServer(cfg PeerRPCServerConfig) (*PeerRPCServer, error) {
	_, err := parseCompressedKey("remote node", cfg.RemoteNode)
	if err != nil {
		return nil, err
	}
	if cfg.Service == nil {
		return nil, fmt.Errorf("channel service is required")
	}
	if cfg.Funding != nil {
		if err := cfg.Info.Validate(); err != nil {
			return nil, err
		}
		if cfg.Node == nil || cfg.Recovery == nil {
			return nil, fmt.Errorf("complete native channel " +
				"process is required")
		}
		if cfg.Funding.party != arkchannel.PartyHub {
			return nil, fmt.Errorf("peer service requires a hub " +
				"endpoint")
		}
	}

	return &PeerRPCServer{cfg: cfg}, nil
}

// GetPeerInfo returns immutable hub channel policy.
func (s *PeerRPCServer) GetPeerInfo(context.Context,
	*arkchannelrpc.GetPeerInfoRequest) (*arkchannelrpc.GetPeerInfoResponse,
	error) {

	i := s.cfg.Info

	return &arkchannelrpc.GetPeerInfoResponse{
		HubNodeKey:     i.HubNodeKey[:],
		HubArkKey:      i.HubArkKey[:],
		HubChannelKey:  i.HubChannelKey[:],
		ArkOperatorKey: i.ArkOperatorKey[:],
		ChannelDelay:   i.ChannelDelay,
		FunderDelay:    i.FunderDelay,
		MinExitDelay:   i.MinimumExitDelay,
	}, nil
}

// GetChannelState returns the durable snapshot TLV plus live native lnd
// finalization and activation status.
func (s *PeerRPCServer) GetChannelState(ctx context.Context,
	req *arkchannelrpc.GetChannelStateRequest) (
	*arkchannelrpc.GetChannelStateResponse, error) {

	id, record, err := s.channel(ctx, req.GetChannelId())
	if err != nil {
		return nil, err
	}

	var finalized, active bool
	if backing := record.Snapshot.Backing; backing != nil {
		if s.cfg.Funding == nil {
			return nil, status.Error(
				codes.FailedPrecondition,
				"native funding is unavailable",
			)
		}
		finalized, err = s.cfg.Funding.FundingFinalized(
			ctx, record.Snapshot.Terms, *backing,
		)
		if err != nil {
			return nil, err
		}
		if finalized {
			active, err = s.cfg.Funding.ChannelActive(
				ctx, record.Snapshot.Terms, *backing,
			)
			if err != nil {
				return nil, err
			}
		}
		// Reload so the snapshot reflects any barrier recorded above.
		record, err = s.cfg.Service.GetChannel(ctx, id)
		if err != nil {
			return nil, err
		}
	}

	blob, err := arkchannel.EncodeSnapshot(record.Snapshot)
	if err != nil {
		return nil, err
	}

	return &arkchannelrpc.GetChannelStateResponse{
		SnapshotTlv:      blob,
		Revision:         record.Revision,
		FundingFinalized: finalized,
		ChannelActive:    active,
	}, nil
}

// SyncFunding executes one funding step against the hub's stored channel state.
func (s *PeerRPCServer) SyncFunding(ctx context.Context,
	req *arkchannelrpc.SyncFundingRequest) (
	*arkchannelrpc.SyncFundingResponse, error) {

	if req == nil || req.GetStep() == nil {
		return nil, status.Error(
			codes.InvalidArgument, "funding step is required",
		)
	}
	if s.cfg.Funding == nil {
		return nil, status.Error(
			codes.FailedPrecondition,
			"native funding is unavailable",
		)
	}

	switch step := req.GetStep().(type) {
	case *arkchannelrpc.SyncFundingRequest_Register:
		terms, err := channelTermsFromRPC(step.Register)
		if err != nil {
			return nil, status.Error(
				codes.InvalidArgument, err.Error(),
			)
		}
		if err := s.validateTerms(terms); err != nil {
			return nil, status.Error(
				codes.PermissionDenied, err.Error(),
			)
		}
		if rawID := req.GetChannelId(); len(rawID) != 0 {
			id, err := rpcChannelID(rawID)
			if err != nil {
				return nil, status.Error(
					codes.InvalidArgument, err.Error(),
				)
			}
			if id != terms.ID {
				return nil, status.Error(
					codes.InvalidArgument, "channel ID "+
						"does not match "+
						"registration terms",
				)
			}
		}
		record, err := s.cfg.Service.RegisterPromotion(ctx, terms)
		if err != nil {
			return nil, err
		}

		return &arkchannelrpc.SyncFundingResponse{
			Channel: ArkChannelRecordToRPC(record),
		}, nil

	case *arkchannelrpc.SyncFundingRequest_BindOor:
		id, record, err := s.channel(ctx, req.GetChannelId())
		if err != nil {
			return nil, err
		}
		binding, err := channelBindingFromRPC(
			step.BindOor, record.Snapshot.Terms,
		)
		if err != nil {
			return nil, status.Error(
				codes.InvalidArgument, err.Error(),
			)
		}
		if err := binding.Validate(record.Snapshot.Terms); err != nil {
			return nil, status.Error(
				codes.InvalidArgument, err.Error(),
			)
		}
		if bound := record.Snapshot.Source; bound != nil &&
			!sameFundingSource(*bound, binding) {
			return nil, status.Error(
				codes.FailedPrecondition,
				"channel already bound to another source",
			)
		}
		record, err = s.cfg.Service.ApplyPeerEvent(
			ctx, id, &arkchannel.BindVTXO{
				Binding: binding,
			},
		)
		if err != nil {
			return nil, err
		}

		return &arkchannelrpc.SyncFundingResponse{
			Channel: ArkChannelRecordToRPC(record),
		}, nil

	case *arkchannelrpc.SyncFundingRequest_SignBackingPsbt:
		return s.syncFundingSignBacking(
			ctx, req.GetChannelId(), step.SignBackingPsbt,
		)

	case *arkchannelrpc.SyncFundingRequest_InstallBacking:
		return s.syncFundingInstallBacking(
			ctx, req.GetChannelId(), step.InstallBacking,
		)

	case *arkchannelrpc.SyncFundingRequest_InstallRecovery:
		if s.cfg.Recovery == nil {
			return nil, status.Error(
				codes.FailedPrecondition,
				"channel recovery is unavailable",
			)
		}

		return s.syncFundingInstallRecovery(
			ctx, req.GetChannelId(), step.InstallRecovery,
		)

	case *arkchannelrpc.SyncFundingRequest_ApplyEvent:
		id, _, err := s.channel(ctx, req.GetChannelId())
		if err != nil {
			return nil, err
		}
		event, err := channelEventFromRPC(step.ApplyEvent)
		if err != nil {
			return nil, status.Error(
				codes.InvalidArgument, err.Error(),
			)
		}
		record, err := s.cfg.Funding.ApplyChannelEvent(ctx, id, event)
		if err != nil {
			return nil, err
		}

		return &arkchannelrpc.SyncFundingResponse{
			Channel: ArkChannelRecordToRPC(record),
		}, nil

	default:
		return nil, status.Errorf(codes.InvalidArgument, "unsupported "+
			"funding step %T", step)
	}
}

func (s *PeerRPCServer) syncFundingSignBacking(ctx context.Context, rawID,
	rawPSBT []byte) (*arkchannelrpc.SyncFundingResponse, error) {

	_, record, err := s.boundChannel(ctx, rawID)
	if err != nil {
		return nil, err
	}
	terms := record.Snapshot.Terms.Clone()
	source := record.Snapshot.Source.Clone()
	packet, err := psbt.NewFromRawBytes(bytes.NewReader(rawPSBT), false)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "decode lnd "+
			"funding PSBT: %v", err)
	}
	template, err := arkchannel.NewBackingTemplate(packet, terms, source)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	point := template.ChannelPoint()
	if record.Snapshot.Phase != arkchannel.PhaseNegotiating ||
		(record.Snapshot.Backing != nil &&
			record.Snapshot.Backing.ChannelPoint != point) ||
		(record.AuthorizedBackingTxID != nil &&
			*record.AuthorizedBackingTxID != point.Hash) {
		return nil, status.Error(
			codes.FailedPrecondition,
			"funding backing does not match channel FSM",
		)
	}
	sig, err := s.cfg.Funding.signBackingTemplate(
		ctx, terms, source, template,
	)
	if err != nil {
		return nil, err
	}

	return &arkchannelrpc.SyncFundingResponse{
		Signature: sig.Serialize(),
	}, nil
}

func (s *PeerRPCServer) syncFundingInstallBacking(ctx context.Context,
	rawID []byte, msg *arkchannelrpc.ChannelBacking) (
	*arkchannelrpc.SyncFundingResponse, error) {

	id, record, err := s.boundChannel(ctx, rawID)
	if err != nil {
		return nil, err
	}
	backing, err := channelBackingFromRPC(msg)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if record.Snapshot.Backing != nil &&
		!sameFundingBacking(*record.Snapshot.Backing, backing) {
		return nil, status.Error(
			codes.FailedPrecondition,
			"funding backing does not match channel FSM",
		)
	}
	if record.Snapshot.Backing != nil &&
		record.Snapshot.Phase != arkchannel.PhaseNegotiating {

		if record.Snapshot.Phase == arkchannel.PhaseCancelling ||
			record.Snapshot.Phase == arkchannel.PhaseFailed {
			return nil, status.Error(
				codes.FailedPrecondition,
				"cannot install abandoned backing",
			)
		}

		return &arkchannelrpc.SyncFundingResponse{
			Channel: ArkChannelRecordToRPC(record),
		}, nil
	}
	if record.Snapshot.Phase != arkchannel.PhaseNegotiating ||
		record.AuthorizedBackingTxID == nil ||
		*record.AuthorizedBackingTxID != backing.ChannelPoint.Hash ||
		len(record.FundingSignature) == 0 {
		return nil, status.Error(
			codes.FailedPrecondition,
			"funding backing has no matching signing authorization",
		)
	}
	if err := s.cfg.Funding.InstallBacking(
		ctx, id, record.Snapshot.Terms.Clone(),
		record.Snapshot.Source.Clone(), backing,
	); err != nil {
		return nil, err
	}

	return &arkchannelrpc.SyncFundingResponse{}, nil
}

func (s *PeerRPCServer) syncFundingInstallRecovery(ctx context.Context,
	rawID []byte, msg *arkchannelrpc.ChannelRecoveryPackage) (
	*arkchannelrpc.SyncFundingResponse, error) {

	id, record, err := s.boundChannel(ctx, rawID)
	if err != nil {
		return nil, err
	}
	terms := record.Snapshot.Terms.Clone()
	source := record.Snapshot.Source.Clone()
	recovery, err := ChannelRecoveryFromRPC(msg, source)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if err := s.cfg.Recovery.InstallRecoveryPackage(
		ctx, id, terms, source, recovery,
	); err != nil {
		return nil, err
	}
	if _, err := s.cfg.Service.ApplyPeerEvent(
		ctx, id, &arkchannel.RecoveryPackageInstalled{
			Party: arkchannel.PartyClient,
		},
	); err != nil {
		return nil, err
	}
	record, err = s.cfg.Service.ApplyLocalEvent(
		ctx, id, &arkchannel.RecoveryPackageInstalled{
			Party: s.cfg.Funding.party,
		},
	)
	if err != nil {
		return nil, err
	}

	return &arkchannelrpc.SyncFundingResponse{
		Channel: ArkChannelRecordToRPC(record),
	}, nil
}

// CooperativeClose executes one idempotent cooperative-close step on the hub.
func (s *PeerRPCServer) CooperativeClose(ctx context.Context,
	req *arkchannelrpc.CooperativeCloseRPCRequest) (
	*arkchannelrpc.CooperativeCloseRPCResponse, error) {

	if s.cfg.Close == nil {
		return nil, fmt.Errorf("cooperative close service is " +
			"unavailable")
	}
	if req == nil || req.GetStep() == nil {
		return nil, fmt.Errorf("cooperative close step is required")
	}

	switch step := req.GetStep().(type) {
	case *arkchannelrpc.CooperativeCloseRPCRequest_GetTermsClientScript:
		id, _, err := s.channel(ctx, req.GetChannelId())
		if err != nil {
			return nil, err
		}
		closeReq, err := s.cfg.Close.GetCooperativeCloseTerms(
			ctx, id, step.GetTermsClientScript,
		)
		if err != nil {
			return nil, err
		}

		return &arkchannelrpc.CooperativeCloseRPCResponse{
			ClientDeliveryScript: closeReq.ClientDeliveryScript,
			HubDeliveryScript:    closeReq.HubDeliveryScript,
		}, nil

	case *arkchannelrpc.CooperativeCloseRPCRequest_Sign:
		id, record, err := s.boundChannel(ctx, req.GetChannelId())
		if err != nil {
			return nil, err
		}
		closeReq := arkchannel.CooperativeCloseRequest{
			Initiator: arkchannel.PartyClient,
			ClientDeliveryScript: append(
				[]byte(nil),
				step.Sign.GetClientDeliveryScript()...,
			),
			HubDeliveryScript: append(
				[]byte(nil),
				step.Sign.GetHubDeliveryScript()...,
			),
			HubOutputFloor: btcutil.Amount(
				step.Sign.GetHubOutputFloorSat(),
			),
		}
		if err := closeReq.Validate(); err != nil {
			return nil, err
		}
		clientBal, err := rpcAmount(
			"client balance", step.Sign.GetClientBalanceSat(),
		)
		if err != nil {
			return nil, err
		}
		hubBal, err := rpcAmount(
			"hub balance", step.Sign.GetHubBalanceSat(),
		)
		if err != nil {
			return nil, err
		}
		template, err := arkchannel.NewCooperativeCloseTemplate(
			record.Snapshot.Terms, *record.Snapshot.Source,
			closeReq, clientBal, hubBal,
			step.Sign.GetCommitmentHeight(),
		)
		if err != nil {
			return nil, err
		}
		settlement, err := s.cfg.Close.CompleteCooperativeClose(
			ctx, id, closeReq, template.Proposal(),
		)
		if errors.Is(err, ErrCooperativeCloseRejected) {
			return nil, status.Error(
				codes.FailedPrecondition, err.Error(),
			)
		}
		if err != nil {
			return nil, err
		}

		proposal := settlement.Proposal

		return &arkchannelrpc.CooperativeCloseRPCResponse{
			Signatures:       settlement.Transaction,
			Txid:             settlement.TxID[:],
			CommitmentHeight: proposal.CommitmentHeight,
			ClientBalanceSat: int64(proposal.ClientBalance),
			HubBalanceSat:    int64(proposal.HubBalance),
		}, nil

	case *arkchannelrpc.CooperativeCloseRPCRequest_ConfirmReceipt:
		id, _, err := s.channel(ctx, req.GetChannelId())
		if err != nil {
			return nil, err
		}
		receipt, err := rpcHash(
			"cooperative close receipt", step.ConfirmReceipt,
		)
		if err != nil {
			return nil, err
		}
		if err := s.cfg.Close.ConfirmCooperativeClose(
			ctx, id, receipt,
		); err != nil {
			return nil, err
		}

		return &arkchannelrpc.CooperativeCloseRPCResponse{}, nil

	case *arkchannelrpc.CooperativeCloseRPCRequest_PublishTxid:
		id, _, err := s.channel(ctx, req.GetChannelId())
		if err != nil {
			return nil, err
		}
		txID, err := rpcHash(
			"cooperative close settlement txid", step.PublishTxid,
		)
		if err != nil {
			return nil, err
		}
		observed, err := s.cfg.Close.HandlePublishCooperativeClose(
			ctx, id, txID,
		)
		if err != nil {
			return nil, err
		}

		return &arkchannelrpc.CooperativeCloseRPCResponse{
			Txid:         observed[:],
			HubFinalized: true,
		}, nil

	default:
		return nil, fmt.Errorf("unsupported cooperative close step %T",
			step)
	}
}

// AbortCooperativeClose releases the hub's quiescence barrier before signing.
func (s *PeerRPCServer) AbortCooperativeClose(ctx context.Context,
	req *arkchannelrpc.AbortCooperativeCloseRequest) (
	*arkchannelrpc.AbortCooperativeCloseResponse, error) {

	if s.cfg.Close == nil {
		return nil, fmt.Errorf("cooperative close service is " +
			"unavailable")
	}
	id, _, err := s.channel(ctx, req.GetChannelId())
	if err != nil {
		return nil, err
	}
	if err := s.cfg.Close.AbortCooperativeClose(ctx, id); err != nil {
		return nil, err
	}
	record, err := s.cfg.Service.GetChannel(ctx, id)
	if err != nil {
		return nil, err
	}

	return &arkchannelrpc.AbortCooperativeCloseResponse{
		Channel: ArkChannelRecordToRPC(record),
	}, nil
}

// QuotePayment prices an outgoing payment without changing any state.
func (s *PeerRPCServer) QuotePayment(ctx context.Context,
	req *arkchannelrpc.QuotePaymentRequest) (
	*arkchannelrpc.QuotePaymentResponse, error) {

	if s.cfg.Bridge == nil {
		return nil, fmt.Errorf("public Lightning bridge is unavailable")
	}
	if req.GetPaymentRequest() == "" {
		return nil, fmt.Errorf("payment request is required")
	}
	offers, err := paymentOffersFromRPC(req.GetLiquidity())
	if err != nil {
		return nil, err
	}
	fee, err := s.cfg.Bridge.QuoteOutgoingPayment(
		ctx, s.cfg.RemoteNode, req.GetPaymentRequest(), offers...,
	)
	if err != nil {
		return nil, err
	}

	return &arkchannelrpc.QuotePaymentResponse{FeeSat: int64(fee)}, nil
}

// PreparePayment delegates outgoing quote/hold or incoming receive registration
// to the operator's durable payment bridge.
func (s *PeerRPCServer) PreparePayment(ctx context.Context,
	req *arkchannelrpc.PreparePaymentRequest) (
	*arkchannelrpc.PreparePaymentResponse, error) {

	if s.cfg.Bridge == nil {
		return nil, fmt.Errorf("public Lightning bridge is unavailable")
	}
	if req == nil || req.GetDirection() == nil {
		return nil, fmt.Errorf("payment direction is required")
	}

	switch dir := req.GetDirection().(type) {
	case *arkchannelrpc.PreparePaymentRequest_Outgoing:
		if dir.Outgoing.GetPaymentRequest() == "" {
			return nil, fmt.Errorf("payment request is required")
		}
		if dir.Outgoing.GetMaxFeeSat() > uint64(btcutil.MaxSatoshi) {
			return nil, fmt.Errorf("maximum fee exceeds maximum " +
				"money")
		}
		offers, err := paymentOffersFromRPC(dir.Outgoing.GetLiquidity())
		if err != nil {
			return nil, err
		}
		prep, err := s.cfg.Bridge.PrepareOutgoingPayment(
			ctx, s.cfg.RemoteNode, dir.Outgoing.GetPaymentRequest(),
			btcutil.Amount(
				dir.Outgoing.GetMaxFeeSat(),
			),
			offers...,
		)
		if err != nil {
			return nil, err
		}

		resp := &arkchannelrpc.PreparePaymentResponse{
			PaymentHash:      prep.PaymentHash[:],
			PrivateAmountSat: int64(prep.PrivateAmount),
			FeeSat:           int64(prep.Fee),
			ChannelId:        prep.ChannelID[:],
			ReservedScid:     prep.ReservedSCID,
		}
		if len(prep.Parts) > 0 {
			resp.Parts = PaymentPartsToRPC(prep.Parts)
			resp.PaymentAddr = prep.PaymentAddr[:]
		}

		return resp, nil

	case *arkchannelrpc.PreparePaymentRequest_Incoming:
		hash, err := rpcPaymentHash(dir.Incoming.GetPaymentHash())
		if err != nil {
			return nil, err
		}
		amount, err := positiveRPCAmount(
			"incoming payment amount", dir.Incoming.GetAmountSat(),
		)
		if err != nil {
			return nil, err
		}
		if dir.Incoming.GetReservedScid() == 0 {
			return nil, fmt.Errorf("incoming payment SCID is " +
				"required")
		}
		channelID, err := s.cfg.Bridge.RegisterIncomingPayment(
			ctx, s.cfg.RemoteNode, hash, amount,
			dir.Incoming.GetReservedScid(),
		)
		if err != nil {
			return nil, err
		}
		if channelID == (arkchannel.ID{}) {
			return nil, fmt.Errorf("active channel is required")
		}

		return &arkchannelrpc.PreparePaymentResponse{
			ChannelId: channelID[:],
		}, nil

	default:
		return nil, fmt.Errorf("unsupported payment direction %T", dir)
	}
}

// CancelPayment cancels an outgoing or incoming bridge reservation before
// settlement starts.
func (s *PeerRPCServer) CancelPayment(ctx context.Context,
	req *arkchannelrpc.CancelPaymentRequest) (
	*arkchannelrpc.CancelPaymentResponse, error) {

	if s.cfg.Bridge == nil {
		return nil, fmt.Errorf("public Lightning bridge is unavailable")
	}
	hash, err := rpcPaymentHash(req.GetPaymentHash())
	if err != nil {
		return nil, err
	}
	if req.GetReason() == "" {
		return nil, fmt.Errorf("cancellation reason is required")
	}
	if req.GetIncoming() {
		err = s.cfg.Bridge.CancelIncomingPayment(
			ctx, s.cfg.RemoteNode, hash, req.GetReason(),
		)
	} else {
		err = s.cfg.Bridge.CancelOutgoingPayment(
			ctx, s.cfg.RemoteNode, hash, req.GetReason(),
		)
	}
	if err != nil {
		return nil, err
	}

	return &arkchannelrpc.CancelPaymentResponse{Cancelled: true}, nil
}

func (s *PeerRPCServer) channel(ctx context.Context, rawID []byte) (
	arkchannel.ID, arkchannel.Record, error) {

	id, err := rpcChannelID(rawID)
	if err != nil {
		return arkchannel.ID{}, arkchannel.Record{}, status.Error(
			codes.InvalidArgument, err.Error(),
		)
	}
	record, err := s.cfg.Service.GetChannel(ctx, id)
	if errors.Is(err, arkchannel.ErrNotFound) {
		return arkchannel.ID{}, arkchannel.Record{}, status.Error(
			codes.NotFound, "channel not found",
		)
	}
	if err != nil {
		return arkchannel.ID{}, arkchannel.Record{}, err
	}
	if record.Snapshot.Terms.ID != id ||
		record.Snapshot.Terms.ClientNodeKey != s.cfg.RemoteNode {
		return arkchannel.ID{}, arkchannel.Record{}, status.Error(
			codes.PermissionDenied,
			"channel does not belong to authenticated peer",
		)
	}

	return id, record, nil
}

func (s *PeerRPCServer) boundChannel(ctx context.Context, rawID []byte) (
	arkchannel.ID, arkchannel.Record, error) {

	id, record, err := s.channel(ctx, rawID)
	if err != nil {
		return arkchannel.ID{}, arkchannel.Record{}, err
	}
	if record.Snapshot.Source == nil {
		return arkchannel.ID{}, arkchannel.Record{}, status.Error(
			codes.FailedPrecondition,
			"channel has no bound prepared OOR source",
		)
	}

	return id, record, nil
}

func (s *PeerRPCServer) validateTerms(terms arkchannel.Terms) error {
	i := s.cfg.Info
	if terms.ClientNodeKey != s.cfg.RemoteNode ||
		terms.HubNodeKey != i.HubNodeKey ||
		terms.VTXO.HubArkKey != i.HubArkKey ||
		terms.VTXO.HubChannelKey != i.HubChannelKey ||
		terms.VTXO.ArkOperatorKey != i.ArkOperatorKey ||
		terms.VTXO.ChannelDelay != i.ChannelDelay ||
		terms.VTXO.FunderDelay != i.FunderDelay ||
		terms.VTXO.MinExitDelay != i.MinimumExitDelay {
		return fmt.Errorf("channel terms do not match hub policy")
	}
	if terms.Kind != arkchannel.KindPromotion ||
		terms.Funder != arkchannel.PartyClient {
		return fmt.Errorf("hub admits only client-funded promotions")
	}

	return nil
}

func fundingRPCOptions(id arkchannel.ID, step string) mailboxrpc.RPCOptions {
	return mailboxrpc.RPCOptions{
		IdempotencyKey: "ark-funding/" + hex.EncodeToString(id[:]) +
			"/" + step,
	}
}

func closeRPCOptions(id arkchannel.ID, step string) mailboxrpc.RPCOptions {
	return mailboxrpc.RPCOptions{
		IdempotencyKey: "ark-close/" + hex.EncodeToString(id[:]) + "/" +
			step,
	}
}

func fundingPeerInfoFromRPC(resp *arkchannelrpc.GetPeerInfoResponse) (
	FundingPeerInfo, error) {

	if resp == nil {
		return FundingPeerInfo{}, fmt.Errorf("funding peer info is " +
			"required")
	}
	info := FundingPeerInfo{
		ChannelDelay:     resp.GetChannelDelay(),
		FunderDelay:      resp.GetFunderDelay(),
		MinimumExitDelay: resp.GetMinExitDelay(),
	}
	for name, pair := range map[string]struct {
		dst []byte
		src []byte
	}{
		"hub node key": {
			info.HubNodeKey[:],
			resp.GetHubNodeKey(),
		},
		"hub Ark key": {
			info.HubArkKey[:],
			resp.GetHubArkKey(),
		},
		"hub channel key": {
			info.HubChannelKey[:], resp.GetHubChannelKey(),
		},
		"Ark operator key": {
			info.ArkOperatorKey[:], resp.GetArkOperatorKey(),
		},
	} {
		if err := copyFixed(name, pair.dst, pair.src); err != nil {
			return FundingPeerInfo{}, err
		}
	}

	return info, info.Validate()
}

func channelTermsToRPC(t arkchannel.Terms) *arkchannelrpc.ChannelTerms {
	return &arkchannelrpc.ChannelTerms{
		ChannelId:        t.ID[:],
		Kind:             uint32(t.Kind),
		Funder:           uint32(t.Funder),
		PendingChannelId: t.PendingChannelID[:],
		ReservedScid:     t.ReservedSCID,
		CapacitySat:      int64(t.Capacity),
		ClientNodeKey:    t.ClientNodeKey[:],
		HubNodeKey:       t.HubNodeKey[:],
		ClientArkKey:     t.VTXO.ClientArkKey[:],
		HubArkKey:        t.VTXO.HubArkKey[:],
		ArkOperatorKey:   t.VTXO.ArkOperatorKey[:],
		ClientChannelKey: t.VTXO.ClientChannelKey[:],
		HubChannelKey:    t.VTXO.HubChannelKey[:],
		FunderKey:        t.VTXO.FunderKey[:],
		ChannelDelay:     t.VTXO.ChannelDelay,
		FunderDelay:      t.VTXO.FunderDelay,
		MinExitDelay:     t.VTXO.MinExitDelay,
	}
}

func channelTermsFromRPC(m *arkchannelrpc.ChannelTerms) (arkchannel.Terms,
	error) {

	if m == nil {
		return arkchannel.Terms{}, fmt.Errorf("channel terms are " +
			"required")
	}
	if m.GetKind() > math.MaxUint8 || m.GetFunder() > math.MaxUint8 {
		return arkchannel.Terms{}, fmt.Errorf("channel role out of " +
			"range")
	}
	capacity, err := rpcAmount("channel capacity", m.GetCapacitySat())
	if err != nil {
		return arkchannel.Terms{}, err
	}
	terms := arkchannel.Terms{
		Kind:         arkchannel.Kind(m.GetKind()),
		Funder:       arkchannel.Party(m.GetFunder()),
		ReservedSCID: m.GetReservedScid(),
		Capacity:     capacity,
		VTXO: arkchannel.VTXOTerms{
			ChannelDelay: m.GetChannelDelay(),
			FunderDelay:  m.GetFunderDelay(),
			MinExitDelay: m.GetMinExitDelay(),
		},
	}
	for name, pair := range map[string]struct {
		dst []byte
		src []byte
	}{
		"channel ID": {
			terms.ID[:],
			m.GetChannelId(),
		},
		"pending channel ID": {
			terms.PendingChannelID[:], m.GetPendingChannelId(),
		},
		"client node key": {
			terms.ClientNodeKey[:], m.GetClientNodeKey(),
		},
		"hub node key": {
			terms.HubNodeKey[:],
			m.GetHubNodeKey(),
		},
		"client Ark key": {
			terms.VTXO.ClientArkKey[:], m.GetClientArkKey(),
		},
		"hub Ark key": {
			terms.VTXO.HubArkKey[:],
			m.GetHubArkKey(),
		},
		"Ark operator key": {
			terms.VTXO.ArkOperatorKey[:], m.GetArkOperatorKey(),
		},
		"client channel key": {
			terms.VTXO.ClientChannelKey[:], m.GetClientChannelKey(),
		},
		"hub channel key": {
			terms.VTXO.HubChannelKey[:], m.GetHubChannelKey(),
		},
		"funder key": {
			terms.VTXO.FunderKey[:],
			m.GetFunderKey(),
		},
	} {
		if err := copyFixed(name, pair.dst, pair.src); err != nil {
			return arkchannel.Terms{}, err
		}
	}

	return terms, terms.Validate()
}

func channelBindingToRPC(
	b arkchannel.VTXOBinding) *arkchannelrpc.ChannelVTXOBinding {

	return &arkchannelrpc.ChannelVTXOBinding{
		OorSessionId:   b.OORSessionID[:],
		OutpointIndex:  b.OutPoint.Index,
		AmountSat:      int64(b.Amount),
		ArkTransaction: b.ArkTransaction,
	}
}

func channelBindingFromRPC(m *arkchannelrpc.ChannelVTXOBinding,
	terms arkchannel.Terms) (arkchannel.VTXOBinding, error) {

	if m == nil {
		return arkchannel.VTXOBinding{}, fmt.Errorf("channel VTXO " +
			"binding is required")
	}
	var sessionID [32]byte
	if err := copyFixed(
		"OOR session ID", sessionID[:], m.GetOorSessionId(),
	); err != nil {
		return arkchannel.VTXOBinding{}, err
	}
	amount, err := rpcAmount("VTXO amount", m.GetAmountSat())
	if err != nil {
		return arkchannel.VTXOBinding{}, err
	}
	policy, pkScript, err := terms.VTXO.Artifacts()
	if err != nil {
		return arkchannel.VTXOBinding{}, err
	}

	return arkchannel.VTXOBinding{
		OORSessionID: sessionID,
		OutPoint: wire.OutPoint{
			Hash:  chainhash.Hash(sessionID),
			Index: m.GetOutpointIndex(),
		},
		Amount:         amount,
		ArkTransaction: append([]byte(nil), m.GetArkTransaction()...),
		PolicyTemplate: policy,
		PkScript:       pkScript,
	}, nil
}

func channelBackingToRPC(b arkchannel.Backing) *arkchannelrpc.ChannelBacking {
	return &arkchannelrpc.ChannelBacking{
		Transaction:       b.Transaction,
		ChannelPointTxid:  b.ChannelPoint.Hash[:],
		ChannelPointIndex: b.ChannelPoint.Index,
	}
}

func channelBackingFromRPC(m *arkchannelrpc.ChannelBacking) (arkchannel.Backing,
	error) {

	if m == nil {
		return arkchannel.Backing{}, fmt.Errorf("channel backing is " +
			"required")
	}
	txID, err := rpcHash("channel point txid", m.GetChannelPointTxid())
	if err != nil {
		return arkchannel.Backing{}, err
	}

	return arkchannel.Backing{
		Transaction: append([]byte(nil), m.GetTransaction()...),
		ChannelPoint: wire.OutPoint{
			Hash:  txID,
			Index: m.GetChannelPointIndex(),
		},
	}, nil
}

func channelEventToRPC(event arkchannel.Event) (*arkchannelrpc.ChannelEvent,
	string, error) {

	switch e := event.(type) {
	case *arkchannel.FundingFinalized:
		return &arkchannelrpc.ChannelEvent{
			EventType: arkchannelrpc.ChannelEventType_CHANNEL_EVENT_TYPE_FUNDING_FINALIZED, //nolint:ll
			Party:     uint32(e.Party),
		}, "funding-finalized-" + e.Party.String(), nil

	case *arkchannel.OORFinalized:
		return &arkchannelrpc.ChannelEvent{
			EventType:    arkchannelrpc.ChannelEventType_CHANNEL_EVENT_TYPE_OOR_FINALIZED, //nolint:ll
			OorSessionId: e.SessionID[:],
		}, "oor-finalized", nil

	case *arkchannel.RecoveryPackageInstalled:
		return &arkchannelrpc.ChannelEvent{
			EventType: arkchannelrpc.ChannelEventType_CHANNEL_EVENT_TYPE_RECOVERY_PACKAGE_INSTALLED, //nolint:ll
			Party:     uint32(e.Party),
		}, "recovery-installed-" + e.Party.String(), nil

	case *arkchannel.OORAborted:
		return &arkchannelrpc.ChannelEvent{
			EventType:     arkchannelrpc.ChannelEventType_CHANNEL_EVENT_TYPE_OOR_ABORTED, //nolint:ll
			OorSessionId:  e.SessionID[:],
			FailureReason: e.Reason,
		}, "oor-aborted", nil

	default:
		return nil, "", fmt.Errorf("unsupported peer channel event %T",
			event)
	}
}

func channelEventFromRPC(m *arkchannelrpc.ChannelEvent) (arkchannel.Event,
	error) {

	if m == nil {
		return nil, fmt.Errorf("channel event is required")
	}

	switch m.GetEventType() {
	case arkchannelrpc.ChannelEventType_CHANNEL_EVENT_TYPE_FUNDING_FINALIZED: //nolint:ll
		party, err := rpcParty(m.GetParty())
		if err != nil {
			return nil, err
		}

		return &arkchannel.FundingFinalized{Party: party}, nil

	case arkchannelrpc.ChannelEventType_CHANNEL_EVENT_TYPE_OOR_FINALIZED:
		var sessionID [32]byte
		if err := copyFixed(
			"OOR session ID", sessionID[:], m.GetOorSessionId(),
		); err != nil {
			return nil, err
		}

		return &arkchannel.OORFinalized{SessionID: sessionID}, nil

	case arkchannelrpc.ChannelEventType_CHANNEL_EVENT_TYPE_RECOVERY_PACKAGE_INSTALLED: //nolint:ll
		party, err := rpcParty(m.GetParty())
		if err != nil {
			return nil, err
		}
		if party != arkchannel.PartyClient {
			return nil, fmt.Errorf("invalid recovery party %v",
				party)
		}

		return &arkchannel.RecoveryPackageInstalled{Party: party}, nil

	case arkchannelrpc.ChannelEventType_CHANNEL_EVENT_TYPE_OOR_ABORTED:
		var sessionID [32]byte
		if err := copyFixed(
			"OOR session ID", sessionID[:], m.GetOorSessionId(),
		); err != nil {
			return nil, err
		}

		return &arkchannel.OORAborted{
			SessionID: sessionID,
			Reason:    m.GetFailureReason(),
		}, nil

	default:
		return nil, fmt.Errorf("unsupported channel event type %v",
			m.GetEventType())
	}
}

func rpcParty(raw uint32) (arkchannel.Party, error) {
	if raw > math.MaxUint8 {
		return 0, fmt.Errorf("channel party out of range")
	}

	return arkchannel.Party(raw), nil
}

// ArkChannelRecordToRPC converts the compact durable channel summary exposed
// by local and peer process RPCs.
func ArkChannelRecordToRPC(record arkchannel.Record) *arkchannelrpc.ArkChannel {
	snapshot := record.Snapshot
	channel := &arkchannelrpc.ArkChannel{
		ChannelId:    snapshot.Terms.ID[:],
		Kind:         snapshot.Terms.Kind.String(),
		Phase:        arkChannelPublicPhase(snapshot),
		Funder:       snapshot.Terms.Funder.String(),
		CapacitySat:  int64(snapshot.Terms.Capacity),
		Revision:     record.Revision,
		ReservedScid: snapshot.Terms.ReservedSCID,
	}
	if snapshot.Source != nil {
		channel.SourceOutpoint = snapshot.Source.OutPoint.String()
	}
	if snapshot.Backing != nil {
		channel.ChannelPoint = snapshot.Backing.ChannelPoint.String()
	}
	if snapshot.CooperativeClose != nil {
		channel.RefreshOorTxid = snapshot.CooperativeClose.TxID[:]
	}

	return channel
}

func arkChannelPublicPhase(snapshot arkchannel.Snapshot) string {
	switch snapshot.Phase {
	case arkchannel.PhaseCoopClosing:
		return "refreshing"

	case arkchannel.PhaseCoopCloseSigned:
		return "refresh_authorized"

	case arkchannel.PhaseCoopClosePublished:
		return "refresh_oor_finalized"

	case arkchannel.PhaseClosed:
		if snapshot.CooperativeClose != nil {
			return "refreshed"
		}

		return snapshot.Phase.String()

	default:
		return snapshot.Phase.String()
	}
}

// ChannelRecoveryToRPC serializes the endpoint-neutral recovery package.
func ChannelRecoveryToRPC(recovery arkchannel.RecoveryPackage) (
	*arkchannelrpc.ChannelRecoveryPackage, error) {

	if recovery.Descriptor.ChainDepth > math.MaxInt32 {
		return nil, fmt.Errorf("channel recovery chain depth is out " +
			"of range")
	}
	desc := recovery.Descriptor
	message := &arkchannelrpc.ChannelRecoveryPackage{
		SourceDescriptor: &arkchannelrpc.ChannelRecoveryDescriptor{
			RoundId:             desc.RoundID,
			CommitmentTxid:      desc.CommitmentTxID[:],
			BatchExpiry:         desc.BatchExpiry,
			ChainDepth:          int32(desc.ChainDepth),
			CreatedHeight:       desc.CreatedHeight,
			ConstructionVersion: desc.ConstructionVersion,
		},
		OorPackages: make(
			[]*arkchannelrpc.ChannelRecoveryOORPackage, 0,
			len(recovery.Packages),
		),
	}
	for i := range desc.Ancestry {
		entry := desc.Ancestry[i]
		message.SourceDescriptor.Ancestry = append(
			message.SourceDescriptor.Ancestry,
			&arkchannelrpc.ChannelRecoveryAncestry{
				TreePath:         entry.TreePath,
				CommitmentTxid:   entry.CommitmentTxID[:],
				InputIndices:     entry.InputIndices,
				TreeDepth:        entry.TreeDepth,
				CommitmentHeight: entry.CommitmentHeight,
			},
		)
	}
	for i := range recovery.Packages {
		entry := recovery.Packages[i]
		message.OorPackages = append(
			message.OorPackages,
			&arkchannelrpc.ChannelRecoveryOORPackage{
				SessionId:       entry.SessionID[:],
				Direction:       entry.Direction,
				ArkPsbt:         entry.ArkPSBT,
				CheckpointPsbts: entry.Checkpoints,
			},
		)
	}

	return message, nil
}

// ChannelRecoveryFromRPC parses one recovery package and validates its target
// binding before storage sees any artifact.
func ChannelRecoveryFromRPC(message *arkchannelrpc.ChannelRecoveryPackage,
	source arkchannel.VTXOBinding) (arkchannel.RecoveryPackage, error) {

	if message == nil || message.GetSourceDescriptor() == nil {
		return arkchannel.RecoveryPackage{}, fmt.Errorf("channel " +
			"recovery package is required")
	}
	descMessage := message.GetSourceDescriptor()
	commitmentTxID, err := rpcHash(
		"recovery commitment txid", descMessage.GetCommitmentTxid(),
	)
	if err != nil {
		return arkchannel.RecoveryPackage{}, err
	}
	recovery := arkchannel.RecoveryPackage{
		Descriptor: arkchannel.RecoveryDescriptor{
			RoundID:             descMessage.GetRoundId(),
			CommitmentTxID:      commitmentTxID,
			BatchExpiry:         descMessage.GetBatchExpiry(),
			ChainDepth:          int(descMessage.GetChainDepth()),
			CreatedHeight:       descMessage.GetCreatedHeight(),
			ConstructionVersion: descMessage.GetConstructionVersion(), //nolint:ll
		},
	}
	for i, entry := range descMessage.GetAncestry() {
		if entry == nil {
			return arkchannel.RecoveryPackage{}, fmt.Errorf(
				"channel recovery ancestry %d is nil", i)
		}
		txID, err := rpcHash(
			"recovery ancestry commitment txid",
			entry.GetCommitmentTxid(),
		)
		if err != nil {
			return arkchannel.RecoveryPackage{}, err
		}
		recovery.Descriptor.Ancestry = append(
			recovery.Descriptor.Ancestry,
			arkchannel.RecoveryAncestry{
				TreePath: append(
					[]byte(nil), entry.GetTreePath()...,
				),
				CommitmentTxID: txID,
				InputIndices: append(
					[]uint32(nil),
					entry.GetInputIndices()...,
				),
				TreeDepth:        entry.GetTreeDepth(),
				CommitmentHeight: entry.GetCommitmentHeight(),
			},
		)
	}
	for i, entry := range message.GetOorPackages() {
		if entry == nil {
			return arkchannel.RecoveryPackage{}, fmt.Errorf(
				"channel recovery OOR package %d is nil", i)
		}
		sessionID, err := rpcHash(
			"recovery OOR session ID", entry.GetSessionId(),
		)
		if err != nil {
			return arkchannel.RecoveryPackage{}, err
		}
		checkpoints := make([][]byte, len(entry.GetCheckpointPsbts()))
		for j := range entry.GetCheckpointPsbts() {
			checkpoints[j] = append(
				[]byte(nil), entry.GetCheckpointPsbts()[j]...,
			)
		}
		recovery.Packages = append(
			recovery.Packages, arkchannel.RecoveryOORPackage{
				SessionID: sessionID,
				Direction: entry.GetDirection(),
				ArkPSBT: append(
					[]byte(nil), entry.GetArkPsbt()...,
				),
				Checkpoints: checkpoints,
			},
		)
	}
	if err := recovery.Validate(source); err != nil {
		return arkchannel.RecoveryPackage{}, err
	}

	return recovery, nil
}

// OORRecoverySourceToRPC serializes one exact finalized OOR output.
func OORRecoverySourceToRPC(source arkchannel.OORRecoverySource) (
	*arkchannelrpc.OORRecoverySource, error) {

	if err := source.Validate(); err != nil {
		return nil, err
	}

	return &arkchannelrpc.OORRecoverySource{
		Txid:        source.OutPoint.Hash[:],
		OutputIndex: source.OutPoint.Index,
		AmountSat:   int64(source.Amount),
		PkScript:    append([]byte(nil), source.PkScript...),
	}, nil
}

// OORRecoverySourceFromRPC parses one exact finalized OOR output.
func OORRecoverySourceFromRPC(message *arkchannelrpc.OORRecoverySource) (
	arkchannel.OORRecoverySource, error) {

	if message == nil {
		return arkchannel.OORRecoverySource{}, fmt.Errorf("OOR " +
			"recovery source is required")
	}
	txID, err := rpcHash("OOR recovery txid", message.GetTxid())
	if err != nil {
		return arkchannel.OORRecoverySource{}, err
	}
	source := arkchannel.OORRecoverySource{
		OutPoint: wire.OutPoint{
			Hash:  txID,
			Index: message.GetOutputIndex(),
		},
		Amount:   btcutil.Amount(message.GetAmountSat()),
		PkScript: append([]byte(nil), message.GetPkScript()...),
	}
	if err := source.Validate(); err != nil {
		return arkchannel.OORRecoverySource{}, err
	}

	return source, nil
}

func recordSummaryFromRPC(terms arkchannel.Terms,
	message *arkchannelrpc.ArkChannel) (arkchannel.Record, error) {

	if message == nil {
		return arkchannel.Record{}, fmt.Errorf("funding peer " +
			"returned an empty channel")
	}
	id, err := rpcChannelID(message.GetChannelId())
	if err != nil {
		return arkchannel.Record{}, err
	}
	if id != terms.ID {
		return arkchannel.Record{}, fmt.Errorf("funding peer " +
			"returned another channel")
	}

	return arkchannel.Record{
		Snapshot: arkchannel.Snapshot{
			Terms: terms,
		},
		Revision: message.GetRevision(),
	}, nil
}

func rpcChannelID(raw []byte) (arkchannel.ID, error) {
	var id arkchannel.ID
	if err := copyFixed("channel id", id[:], raw); err != nil {
		return id, err
	}

	return id, nil
}

func rpcPaymentHash(raw []byte) (lntypes.Hash, error) {
	var hash lntypes.Hash
	if err := copyFixed("payment hash", hash[:], raw); err != nil {
		return lntypes.Hash{}, err
	}

	return hash, nil
}

func rpcHash(name string, raw []byte) (chainhash.Hash, error) {
	var hash chainhash.Hash
	if err := copyFixed(name, hash[:], raw); err != nil {
		return chainhash.Hash{}, err
	}

	return hash, nil
}

func rpcAmount(name string, value int64) (btcutil.Amount, error) {
	if value < 0 {
		return 0, fmt.Errorf("%s must not be negative", name)
	}

	return btcutil.Amount(value), nil
}

func positiveRPCAmount(name string, value int64) (btcutil.Amount, error) {
	amount, err := rpcAmount(name, value)
	if err != nil {
		return 0, err
	}
	if amount == 0 {
		return 0, fmt.Errorf("%s must be positive", name)
	}

	return amount, nil
}

func copyFixed(name string, dst, src []byte) error {
	if len(src) != len(dst) {
		return fmt.Errorf("%s must be %d bytes", name, len(dst))
	}
	copy(dst, src)

	return nil
}

func parseCompressedKey(name string, key [33]byte) (*btcec.PublicKey, error) {
	parsed, err := btcec.ParsePubKey(key[:])
	if err != nil {
		return nil, fmt.Errorf("invalid %s key: %w", name, err)
	}

	return parsed, nil
}

var (
	_ ProcessFundingPeer          = (*MailboxPeerClient)(nil)
	_ ProcessPaymentPeer          = (*MailboxPeerClient)(nil)
	_ RecoveryCounterparty        = (*MailboxPeerClient)(nil)
	_ ProcessCooperativeClosePeer = (*MailboxPeerClient)(nil)
)

var _ arkchannelrpc.ArkChannelPeerServiceMailboxServer = (*PeerRPCServer)(nil)
