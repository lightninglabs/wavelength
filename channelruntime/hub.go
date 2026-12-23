package channelruntime

import (
	"context"
	"fmt"
	"sync"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightninglabs/wavelength/arkchannel"
	"github.com/lightninglabs/wavelength/lib/arkscript"
	"github.com/lightninglabs/wavelength/lnruntime"
	"github.com/lightninglabs/wavelength/rpc/arkchannelrpc"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/lnwire"
)

// HubConfig contains the hub-only signer, callbacks, and authenticated client
// transport needed to compose one peer-scoped operator endpoint.
type HubConfig struct {
	Endpoint EndpointConfig

	RemoteNode    [33]byte
	PeerSender    lnruntime.PeerEventSender
	Info          lnruntime.FundingPeerInfo
	CloseObserver func(context.Context, wire.OutPoint) (bool, error)
	CloseDefender func(context.Context, wire.OutPoint) error

	// CloseSettled is optional. The hub gives back here what the client
	// added to its payout, see lnruntime.HubCooperativeCloseConfig.Settled.
	CloseSettled func(context.Context, arkchannel.ID,
		arkchannel.CooperativeClose) error

	PaymentBridge lnruntime.PaymentBridgeCoordinator

	// NodeFactory attaches this peer to a process-owned native engine.
	// Nil retains a dedicated engine and database.
	NodeFactory lnruntime.NativeNodeFactory

	// RecoveryDeltaFloor covers the longest persisted obligation across
	// every peer sharing the engine, including peers not yet attached.
	RecoveryDeltaFloor uint32

	// DeferStart lets the process prepare every durable peer and backing
	// before any shared lnd funding or on-chain restoration starts.
	DeferStart bool
}

// HubController owns one authenticated client's hub-side Ark FSM and modular
// lnd endpoint inside swapd.
type HubController struct {
	*Endpoint

	peerInfo      lnruntime.FundingPeerInfo
	paymentBridge lnruntime.PaymentBridgeCoordinator
	deferStart    bool

	closeMu  sync.RWMutex
	hubClose *lnruntime.HubCooperativeCloseProcess

	startMu sync.Mutex
	started bool
}

// NewHubFundingPeerInfo derives the immutable channel policy advertised by an
// operator Wavelength process.
func NewHubFundingPeerInfo(ctx context.Context,
	cfg EndpointConfig) (lnruntime.FundingPeerInfo, error) {

	if err := cfg.Validate(); err != nil {
		return lnruntime.FundingPeerInfo{}, err
	}
	if cfg.OperatorTerms == nil || cfg.OperatorTerms.PubKey == nil {
		return lnruntime.FundingPeerInfo{}, fmt.Errorf("Ark operator " +
			"terms are required")
	}
	keys, err := DeriveKeys(ctx, cfg, arkchannel.PartyHub)
	if err != nil {
		return lnruntime.FundingPeerInfo{}, err
	}
	channelDelay := cfg.OperatorTerms.VTXOExitDelay
	if channelDelay > ^uint32(0)-arkscript.DefaultChannelReactionWindow {
		return lnruntime.FundingPeerInfo{}, fmt.Errorf("Ark channel " +
			"delay exceeds sequence range")
	}
	info := lnruntime.FundingPeerInfo{
		ChannelDelay: channelDelay,
		FunderDelay: channelDelay +
			arkscript.DefaultChannelReactionWindow,
		MinimumExitDelay: channelDelay,
	}
	copy(info.HubNodeKey[:], cfg.IdentityKey.PubKey.SerializeCompressed())
	copy(info.HubArkKey[:], keys.Ark.PubKey.SerializeCompressed())
	copy(info.HubChannelKey[:], keys.Backing.PubKey.SerializeCompressed())
	copy(
		info.ArkOperatorKey[:],
		cfg.OperatorTerms.PubKey.SerializeCompressed(),
	)

	return info, info.Validate()
}

// NewHubController eagerly composes one authenticated client endpoint for
// the swap server's channel directory.
func NewHubController(ctx context.Context,
	cfg HubConfig) (*HubController, error) {

	if _, err := btcec.ParsePubKey(cfg.RemoteNode[:]); err != nil {
		return nil, fmt.Errorf("parse client channel node: %w", err)
	}
	if cfg.PeerSender == nil || cfg.CloseObserver == nil ||
		cfg.CloseDefender == nil {
		return nil, fmt.Errorf("complete hub channel process is " +
			"required")
	}
	if err := cfg.Info.Validate(); err != nil {
		return nil, err
	}
	ep, err := NewEndpoint(ctx, arkchannel.PartyHub, cfg.Endpoint)
	if err != nil {
		return nil, err
	}
	c := &HubController{
		Endpoint:      ep,
		peerInfo:      cfg.Info,
		paymentBridge: cfg.PaymentBridge,
		deferStart:    cfg.DeferStart,
	}
	ep.OnStop = func() {
		c.closeMu.Lock()
		c.hubClose = nil
		c.closeMu.Unlock()
	}
	if err := c.prepare(ctx, cfg); err != nil {
		ep.lifecycleCancel()

		return nil, err
	}

	return c, nil
}

func (c *HubController) prepare(ctx context.Context, cfg HubConfig) error {
	remoteKey, err := btcec.ParsePubKey(cfg.RemoteNode[:])
	if err != nil {
		return err
	}
	records, err := c.Coordinator().ListNonTerminal(ctx)
	if err != nil {
		return err
	}
	delta := MaterializationDelta(
		records, max(c.peerInfo.FunderDelay, cfg.RecoveryDeltaFloor),
	)
	node, err := c.NewNode(
		ctx, remoteKey, cfg.PeerSender, delta, cfg.NodeFactory,
	)
	if err != nil {
		return err
	}
	delivery, err := c.RefreshDelivery()
	if err != nil {
		_ = node.Stop()

		return err
	}
	hubClose, err := lnruntime.NewHubCooperativeCloseProcess(
		lnruntime.HubCooperativeCloseConfig{
			Runtime:          node.Runtime(),
			Sink:             c.Service(),
			Signer:           c.Config().Wallet.BtcWallet,
			KeyDesc:          c.Keys().Ark,
			Delivery:         delivery.CooperativeCloseDelivery,
			ValidateDelivery: delivery.ValidateCooperativeCloseDelivery, //nolint:ll
			ValidateOutputs:  delivery.ValidateCooperativeCloseOutputs,  //nolint:ll
			ObserveOOR:       cfg.CloseObserver,
			DefendOOR:        cfg.CloseDefender,
			Settled:          cfg.CloseSettled,
		},
	)
	if err != nil {
		_ = node.Stop()

		return err
	}
	h := c.CommonHandlers(node)
	h.CancelChannel = node.FundingEndpoint().CancelChannel
	h.NegotiateCooperativeClose = hubClose.NegotiateCooperativeClose
	h.PublishCooperativeClose = hubClose.PublishCooperativeClose
	h.FinalizeCooperativeClose = hubClose.FinalizeCooperativeClose
	if err := c.Service().SetHandlers(h); err != nil {
		_ = node.Stop()

		return err
	}
	if err := TolerateFailures(
		ctx, RestoreBackingRecords(node, records), c.Config().Log,
		"Ark channel backing restore failed",
	); err != nil {

		_ = node.Stop()

		return err
	}
	if err := c.SetNode(node); err != nil {
		_ = node.Stop()

		return err
	}
	c.closeMu.Lock()
	c.hubClose = hubClose
	c.closeMu.Unlock()
	if c.deferStart {
		return nil
	}
	if err := c.Start(ctx); err != nil {
		_ = node.Stop()

		return err
	}

	return nil
}

// Start activates a prepared hub peer after all durable peers are registered.
func (c *HubController) Start(ctx context.Context) error {
	c.startMu.Lock()
	defer c.startMu.Unlock()
	service, node, err := c.ready()
	if err != nil {
		return err
	}
	if c.started {
		return nil
	}
	if err := node.Start(); err != nil {
		return err
	}
	if err := TolerateFailures(
		ctx, c.RestoreRecoveryWatches(ctx, service), c.Config().Log,
		"Ark channel recovery watch restore failed",
	); err != nil {
		return err
	}
	resumeIDs, err := ResumeIDs(ctx, service)
	if err != nil {
		return err
	}
	//nolint:contextcheck // recovery uses the controller lifecycle
	c.StartResume(service, node, resumeIDs)
	//nolint:contextcheck // expiry protection owns the controller lifecycle
	started := c.StartLifecycleWorker(func(ctx context.Context) {
		c.RunSourceExpiryGuard(ctx, service, node)
	})
	if !started {
		return fmt.Errorf("hub Ark channel endpoint stopped during " +
			"startup")
	}
	//nolint:contextcheck // resume ownership shares the lifecycle
	c.StartLifecycleWorker(func(ctx context.Context) {
		c.RunResumeOwner(ctx, service, node)
	})
	c.started = true

	return nil
}

// ready snapshots both dependencies before dispatch. Quiesce retains them
// for native shutdown but no longer accepts new bridge work.
func (c *HubController) ready() (*arkchannel.Service, *lnruntime.NativeNode,
	error) {

	c.mu.RLock()
	defer c.mu.RUnlock()

	if c.stopped || c.service == nil || c.node == nil {
		return nil, nil, fmt.Errorf("hub Ark channel endpoint is not " +
			"ready")
	}

	return c.service, c.node, nil
}

// PeerMessageHandler dispatches authenticated BOLT messages into native lnd.
func (c *HubController) PeerMessageHandler() lnruntime.PeerEventHandler {
	return func(ctx context.Context, message lnwire.Message) error {
		return c.DispatchPeerMessage(ctx, message)
	}
}

// PeerService returns the unified generated peer control protocol bound to the
// authenticated client.
func (c *HubController) PeerService(remoteNode [33]byte) (
	arkchannelrpc.ArkChannelPeerServiceMailboxServer, error) {

	service, node, err := c.ready()
	if err != nil {
		return nil, err
	}
	c.closeMu.RLock()
	hubClose := c.hubClose
	c.closeMu.RUnlock()
	if hubClose == nil {
		return nil, fmt.Errorf("hub Ark channel endpoint is not ready")
	}

	return lnruntime.NewPeerRPCServer(
		lnruntime.PeerRPCServerConfig{
			RemoteNode: remoteNode,
			Info:       c.peerInfo,
			Service:    service,
			Funding:    node.FundingEndpoint(),
			Node:       node,
			Recovery:   c.Config().Recovery,
			Close:      hubClose,
			Bridge:     c.paymentBridge,
		},
	)
}

// SelectActiveChannel finds an ordinary native channel with enough balance on
// the requested local or remote side.
func (c *HubController) SelectActiveChannel(ctx context.Context,
	amount btcutil.Amount, localSends bool) (arkchannel.Record, error) {

	if amount <= 0 {
		return arkchannel.Record{}, fmt.Errorf("payment amount must " +
			"be positive")
	}
	service, node, err := c.ready()
	if err != nil {
		return arkchannel.Record{}, err
	}
	records, err := service.ListChannels(ctx)
	if err != nil {
		return arkchannel.Record{}, err
	}
	for _, record := range records {
		if record.Snapshot.Phase != arkchannel.PhaseActive {
			continue
		}
		local, remote, err := node.ChannelBalance(record)
		if err != nil {
			continue
		}
		available := remote
		if localSends {
			available = local
		}
		if available >= amount {
			return record, nil
		}
	}

	return arkchannel.Record{}, fmt.Errorf("%w for %d sat",
		ErrInsufficientLiquidity, amount)
}

// AddHoldInvoice registers the private source for an outgoing bridge.
func (c *HubController) AddHoldInvoice(ctx context.Context, hash lntypes.Hash,
	amount btcutil.Amount) error {

	_, node, err := c.ready()
	if err != nil {
		return err
	}

	return node.AddHoldInvoice(ctx, hash, amount)
}

// AddInvoiceWithPreimage registers a private hold destination for an incoming
// bridge.
func (c *HubController) AddInvoiceWithPreimage(ctx context.Context,
	preimage lntypes.Preimage, amount btcutil.Amount) error {

	_, node, err := c.ready()
	if err != nil {
		return err
	}
	_, err = node.AddInvoiceWithPreimage(ctx, amount, preimage, true)

	return err
}

// WaitInvoiceAccepted waits for a private hold invoice HTLC.
func (c *HubController) WaitInvoiceAccepted(ctx context.Context,
	hash lntypes.Hash) error {

	_, node, err := c.ready()
	if err != nil {
		return err
	}

	return node.WaitInvoiceAccepted(ctx, hash)
}

// AcceptedInvoiceDeadline derives the public dispatch ceiling from the
// accepted native HTLC.
func (c *HubController) AcceptedInvoiceDeadline(ctx context.Context,
	id arkchannel.ID, hash lntypes.Hash, amount btcutil.Amount) (uint32,
	error) {

	service, node, err := c.ready()
	if err != nil {
		return 0, err
	}
	record, err := service.GetChannel(ctx, id)
	if err != nil {
		return 0, err
	}

	return node.AcceptedInvoiceDeadline(ctx, record, hash, amount)
}

// WaitInvoiceSettled waits for an incoming private destination to settle.
func (c *HubController) WaitInvoiceSettled(ctx context.Context,
	hash lntypes.Hash) error {

	_, node, err := c.ready()
	if err != nil {
		return err
	}

	return node.WaitInvoiceSettled(ctx, hash)
}

// SettleHoldInvoice releases a private hold invoice with its shared preimage.
func (c *HubController) SettleHoldInvoice(ctx context.Context,
	preimage lntypes.Preimage) error {

	_, node, err := c.ready()
	if err != nil {
		return err
	}

	return node.SettleHoldInvoice(ctx, preimage)
}

// CancelInvoice fails a private hold invoice before its preimage is released.
func (c *HubController) CancelInvoice(ctx context.Context,
	hash lntypes.Hash) error {

	_, node, err := c.ready()
	if err != nil {
		return err
	}

	return node.CancelInvoice(ctx, hash)
}

// LookupChannelPayment reads the durable result without requiring the original
// channel to still have an active link.
func (c *HubController) LookupChannelPayment(ctx context.Context,
	id arkchannel.ID, hash lntypes.Hash, amount btcutil.Amount) (
	lntypes.Preimage, bool, error) {

	service, node, err := c.ready()
	if err != nil {
		return lntypes.Preimage{}, false, err
	}
	record, err := service.GetChannel(ctx, id)
	if err != nil {
		return lntypes.Preimage{}, false, err
	}

	return node.LookupChannelPayment(ctx, record, hash, amount)
}

// PayHash sends or resumes one same-hash payment over a selected private
// channel and returns the destination preimage.
func (c *HubController) PayHash(ctx context.Context, id arkchannel.ID,
	hash lntypes.Hash, amount btcutil.Amount, maxExpiryHeight uint32) (
	lntypes.Preimage, error) {

	service, node, err := c.ready()
	if err != nil {
		return lntypes.Preimage{}, err
	}
	record, err := service.GetChannel(ctx, id)
	if err != nil {
		return lntypes.Preimage{}, err
	}

	return node.PayInvoiceResultBefore(
		ctx, record, hash, amount, maxExpiryHeight,
	)
}
