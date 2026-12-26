package waved

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/lightninglabs/wavelength/arkchannel"
	"github.com/lightninglabs/wavelength/arkchannel/oorbridge"
	"github.com/lightninglabs/wavelength/channelruntime"
	"github.com/lightninglabs/wavelength/lnruntime"
	mailboxrpc "github.com/lightninglabs/wavelength/mailbox/rpc"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/lnwire"
)

// ErrInsufficientArkChannelLiquidity aliases the shared channelruntime
// insufficient-liquidity sentinel error.
var ErrInsufficientArkChannelLiquidity = channelruntime.ErrInsufficientLiquidity

const (
	arkChannelPaymentCleanupTimeout = 30 * time.Second

	// arkChannelPaymentPrepareTimeout bounds how long a payment waits for
	// the hub before any HTLC exists. The caller can then pay another way.
	arkChannelPaymentPrepareTimeout   = 15 * time.Second
	maxArkChannelIdempotencyKeyLength = 128
)

// LightningPaymentResult is the atomic public-payment result returned after
// the private source settled with the same preimage.
type LightningPaymentResult struct {
	PaymentHash   lntypes.Hash
	Preimage      lntypes.Preimage
	PrivateAmount btcutil.Amount
	Fee           btcutil.Amount
	ChannelID     arkchannel.ID
	Parts         []arkchannel.PaymentPart
}

// ClientArkChannelControllerConfig contains the shared endpoint config plus the
// client-only OOR, peer-transport, and promotion dependencies.
type ClientArkChannelControllerConfig struct {
	Endpoint   channelruntime.EndpointConfig
	Peer       lnruntime.ProcessCooperativeClosePeer
	PeerRPC    mailboxrpc.RPCClient
	PeerSender lnruntime.PeerEventSender
	OOR        *oorbridge.Controller
	PrepareOOR ArkChannelOORPreparer
	LookupOOR  ArkChannelOORLookup
}

// ClientArkChannelController owns the client-side lazy native Ark channel
// endpoint inside waved.
type ClientArkChannelController struct {
	*channelruntime.Endpoint

	cfg         ClientArkChannelControllerConfig
	prePONROOR  prePONRResultController
	remote      lnruntime.ProcessFundingPeer
	fundingPeer lnruntime.RecoveryCounterparty
	paymentPeer lnruntime.ProcessPaymentPeer
	clientPeer  clientArkChannelPeer

	mu           sync.RWMutex
	clientClose  *lnruntime.ClientCooperativeCloseProcess
	startAttempt *arkChannelStartAttempt

	// preparing marks channels whose OOR preparation window is owned by a
	// PromoteVTXO call or the pre-PONR reaper.
	preparing sync.Map

	workersOnce   sync.Once
	clientStarter func(context.Context) error
}

// arkChannelStartAttempt is one shared client endpoint startup result.
type arkChannelStartAttempt struct {
	done chan struct{}
	err  error
}

// NewClientArkChannelController constructs a lazy client endpoint. Startup
// restores existing channels locally. First use authenticates hub policy over
// the mailbox before starting native lnd components.
func NewClientArkChannelController(ctx context.Context,
	cfg ClientArkChannelControllerConfig) (*ClientArkChannelController,
	error) {

	if err := validateClientArkChannelConfig(cfg); err != nil {
		return nil, err
	}
	ep, err := channelruntime.NewEndpoint(
		ctx, arkchannel.PartyClient, cfg.Endpoint,
	)
	if err != nil {
		return nil, err
	}
	remote, err := lnruntime.NewMailboxPeerClient(cfg.PeerRPC)
	if err != nil {
		_ = ep.Stop()

		return nil, err
	}
	c := &ClientArkChannelController{
		Endpoint:    ep,
		cfg:         cfg,
		prePONROOR:  cfg.OOR,
		remote:      remote,
		fundingPeer: remote,
		paymentPeer: remote,
	}
	ep.BeforeResume = func(ctx context.Context, service *arkchannel.Service,
		id arkchannel.ID) error {

		record, err := service.GetChannel(ctx, id)
		if err != nil {
			return err
		}

		return c.maintainPrePONRChannel(
			ctx, service, record, ep.Config().Clock.Now(),
		)
	}
	ep.OnStop = func() {
		c.mu.Lock()
		c.clientClose = nil
		c.mu.Unlock()
	}

	return c, nil
}

func validateClientArkChannelConfig(
	cfg ClientArkChannelControllerConfig) error {

	if err := cfg.Endpoint.Validate(); err != nil {
		return err
	}
	switch {
	case cfg.Peer == nil || cfg.PeerRPC == nil || cfg.PeerSender == nil:
		return fmt.Errorf("Ark channel peer transport is required")

	case cfg.OOR == nil:
		return fmt.Errorf("Ark channel OOR and unroller are required")

	case cfg.PrepareOOR == nil:
		return fmt.Errorf("Ark channel OOR preparer is required")

	case cfg.LookupOOR == nil:
		return fmt.Errorf("Ark channel OOR lookup is required")

	default:
		return nil
	}
}

// clientNode snapshots the running node once. Shutdown can detach it
// between an earlier readiness check and a second call to Node.
func (c *ClientArkChannelController) clientNode(ctx context.Context) (
	*lnruntime.NativeNode, error) {

	if err := c.ensureClientStarted(ctx); err != nil {
		return nil, err
	}
	node := c.Node()
	if node == nil || c.IsStopped() {
		return nil, fmt.Errorf("Ark channel controller is stopped")
	}

	return node, nil
}

// ensureClientStarted loads hub policy and starts the local native endpoint.
func (c *ClientArkChannelController) ensureClientStarted(
	ctx context.Context) error {

	if c.Node() != nil {
		return nil
	}
	c.mu.Lock()
	if c.IsStopped() {
		c.mu.Unlock()

		return fmt.Errorf("Ark channel controller is stopped")
	}
	if c.LifecycleCtx() == nil {
		c.mu.Unlock()

		return fmt.Errorf("Ark channel controller is not started")
	}
	attempt := c.startAttempt
	if attempt == nil {
		attempt = &arkChannelStartAttempt{done: make(chan struct{})}
		c.startAttempt = attempt
		c.mu.Unlock()
		run := func(lifecycleCtx context.Context) {
			c.runClientStart(lifecycleCtx, attempt)
		}
		//nolint:contextcheck // startup uses the controller lifecycle
		if !c.StartLifecycleWorker(run) {
			c.finishClientStart(
				attempt, fmt.Errorf("Ark channel controller "+
					"is stopped"),
			)
		}
	} else {
		c.mu.Unlock()
	}

	select {
	case <-attempt.done:
		return attempt.err

	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *ClientArkChannelController) runClientStart(
	lifecycleCtx context.Context, attempt *arkChannelStartAttempt) {

	startCtx, cancel := context.WithTimeout(
		lifecycleCtx, defaultArkChannelClientStartTimeout,
	)
	defer cancel()

	starter := c.startClient
	if c.clientStarter != nil {
		starter = c.clientStarter
	}
	c.finishClientStart(attempt, starter(startCtx))
}

// finishClientStart releases waiters even if shutdown closed worker
// admission after the attempt was published.
func (c *ClientArkChannelController) finishClientStart(
	attempt *arkChannelStartAttempt, err error) {

	c.mu.Lock()
	attempt.err = err
	if c.startAttempt == attempt {
		c.startAttempt = nil
	}
	close(attempt.done)
	c.mu.Unlock()
}

func (c *ClientArkChannelController) startClient(ctx context.Context) error {
	delivery, err := c.RefreshDelivery()
	if err != nil {
		return err
	}
	peer, err := c.clientStartupPeer(ctx)
	if err != nil {
		return err
	}
	remoteKey, err := btcec.ParsePubKey(peer.nodeKey[:])
	if err != nil {
		return err
	}
	node, err := c.NewNode(
		ctx, remoteKey, c.cfg.PeerSender, peer.materializationDelta,
		nil,
	)
	if err != nil {
		return err
	}
	negotiator, err := node.NewNegotiator(
		c.fundingPeer, c.Config().Recovery,
	)
	if err != nil {
		_ = node.Stop()

		return err
	}
	service := c.Service()
	clientClose, err := lnruntime.NewClientCooperativeCloseProcess(
		lnruntime.ClientCooperativeCloseConfig{
			Runtime:          node.Runtime(),
			Sink:             service,
			Peer:             c.cfg.Peer,
			Delivery:         delivery.CooperativeCloseDelivery,
			ValidateDelivery: delivery.ValidateCooperativeCloseDelivery, //nolint:ll
			ValidateOutputs:  delivery.ValidateCooperativeCloseOutputs,  //nolint:ll
			OutputFloor:      delivery.CooperativeCloseOutputFloor,
			Settle: func(ctx context.Context, id arkchannel.ID,
				terms arkchannel.Terms,
				source arkchannel.VTXOBinding,
				request arkchannel.CooperativeCloseRequest,
				settlement arkchannel.CooperativeClose) error {

				return c.cfg.OOR.SettleCooperativeClose(
					ctx, id, terms, source, request,
					settlement, c.Keys().Ark,
					delivery.CooperativeCloseDelivery,
				)
			},
		},
	)
	if err != nil {
		_ = node.Stop()

		return err
	}
	h := c.CommonHandlers(node)
	h.CancelChannel = negotiator.CancelChannel
	h.NegotiateChannel = negotiator.NegotiateChannel
	h.PrepareChannelRecovery = negotiator.PrepareChannelRecovery
	h.FinishActivation = negotiator.FinishActivation
	h.ValidatePreparedOOR = c.cfg.OOR.ValidatePreparedOOR
	h.CommitPreparedOOR = c.cfg.OOR.CommitPreparedOOR
	h.AbortPreparedOOR = c.cfg.OOR.AbortPreparedOOR
	h.NegotiateCooperativeClose = clientClose.NegotiateCooperativeClose
	h.PublishCooperativeClose = clientClose.PublishCooperativeClose
	h.FinalizeCooperativeClose = clientClose.FinalizeCooperativeClose
	if err := service.SetHandlers(h); err != nil {
		_ = node.Stop()

		return err
	}
	if c.IsStopped() {
		_ = node.Stop()

		return fmt.Errorf("Ark channel controller is stopped")
	}
	if err := channelruntime.TolerateFailures(
		ctx, channelruntime.RestoreBackings(ctx, node, service),
		c.Config().Log, "Ark channel backing restore failed",
	); err != nil {

		_ = node.Stop()

		return err
	}
	if err := node.Start(); err != nil {
		_ = node.Stop()

		return err
	}
	if err := channelruntime.TolerateFailures(
		ctx, c.RestoreRecoveryWatches(ctx, service), c.Config().Log,
		"Ark channel recovery watch restore failed",
	); err != nil {

		_ = node.Stop()

		return err
	}
	resumeIDs, err := channelruntime.ResumeIDs(ctx, service)
	if err != nil {
		_ = node.Stop()

		return err
	}
	c.mu.Lock()
	if err := c.SetNode(node); err != nil {
		c.mu.Unlock()
		_ = node.Stop()

		return err
	}
	c.clientPeer = peer
	c.clientClose = clientClose
	c.mu.Unlock()
	//nolint:contextcheck // recovery uses the controller lifecycle
	c.StartResume(service, node, resumeIDs)
	//nolint:contextcheck // expiry protection owns the controller lifecycle
	c.StartLifecycleWorker(func(ctx context.Context) {
		c.RunSourceExpiryGuard(ctx, service, node)
	})
	//nolint:contextcheck // resume ownership shares the lifecycle
	c.StartLifecycleWorker(func(ctx context.Context) {
		c.RunResumeOwner(ctx, service, node)
	})

	return nil
}

// PromoteVTXO prepares and activates one client-funded OOR channel.
func (c *ClientArkChannelController) PromoteVTXO(ctx context.Context,
	amount btcutil.Amount, idempotencyKey string) (arkchannel.Record,
	error) {

	if amount <= 0 {
		return arkchannel.Record{}, fmt.Errorf("channel amount must " +
			"be positive")
	}
	if idempotencyKey == "" {
		return arkchannel.Record{}, fmt.Errorf("idempotency key is " +
			"required")
	}
	if len(idempotencyKey) > maxArkChannelIdempotencyKeyLength {
		return arkchannel.Record{}, fmt.Errorf("idempotency key "+
			"exceeds %d bytes", maxArkChannelIdempotencyKeyLength)
	}
	if err := c.ensureClientStarted(ctx); err != nil {
		return arkchannel.Record{}, err
	}
	terms, existing, err := c.newPromotionTerms(
		ctx, amount, idempotencyKey,
	)
	if err != nil {
		return arkchannel.Record{}, err
	}
	if existing != nil && existing.Snapshot.Source != nil {
		if _, err := c.resumeBoundPromotion(
			ctx, *existing,
		); err != nil {
			return arkchannel.Record{}, err
		}

		return c.waitPromotionCompletion(ctx, terms.ID)
	}
	service := c.Service()
	if service == nil {
		return arkchannel.Record{}, fmt.Errorf("channel service " +
			"stopped")
	}
	if _, err := c.remote.RegisterPromotion(ctx, terms); err != nil {
		return arkchannel.Record{}, err
	}
	if _, err := service.RegisterPromotion(ctx, terms); err != nil {
		return arkchannel.Record{}, err
	}
	if err := c.prepareAndBind(ctx, service, terms); err != nil {
		return arkchannel.Record{}, err
	}

	return c.waitPromotionCompletion(ctx, terms.ID)
}

// prepareAndBind prepares the funding OOR and binds it on both endpoints while
// it owns the channel's preparation window. Until the local binding is
// durable, the row only records that a preparation started, which the
// pre-PONR reaper cannot tell apart from an abandoned one. The reaper skips an
// owned channel, so it cannot fail the row under a preparation that is about
// to succeed and leave its inputs locked behind a failed row.
func (c *ClientArkChannelController) prepareAndBind(ctx context.Context,
	service *arkchannel.Service, terms arkchannel.Terms) error {

	if _, busy := c.preparing.LoadOrStore(terms.ID, struct{}{}); busy {
		return fmt.Errorf("channel OOR preparation already in progress")
	}
	defer c.preparing.Delete(terms.ID)

	if _, err := service.StartOORPreparation(ctx, terms.ID); err != nil {
		return err
	}
	binding, err := c.cfg.PrepareOOR(
		ctx, terms, arkchannel.DefaultBackingFee,
	)
	if err != nil {
		return err
	}
	if _, err := c.remote.BindPreparedOOR(
		ctx, terms.ID, binding,
	); err != nil {
		return err
	}
	_, err = service.BindPreparedOOR(ctx, terms.ID, binding)

	return err
}

func (c *ClientArkChannelController) waitPromotionCompletion(
	ctx context.Context, id arkchannel.ID) (arkchannel.Record, error) {

	ticker := time.NewTicker(arkChannelControllerPollInterval)
	defer ticker.Stop()

	service := c.Service()
	if service == nil {
		return arkchannel.Record{}, fmt.Errorf("channel service " +
			"stopped")
	}
	for {
		record, err := service.GetChannel(ctx, id)
		if err != nil {
			return arkchannel.Record{}, err
		}
		switch record.Snapshot.Phase {
		case arkchannel.PhaseActive:
			ready, err := c.hubPromotionReady(ctx, record.Snapshot)
			if err != nil {
				return arkchannel.Record{}, err
			}
			if ready {
				return service.GetChannel(ctx, id)
			}

		case arkchannel.PhaseFailed:
			return arkchannel.Record{}, fmt.Errorf("channel "+
				"promotion failed: %s", record.Snapshot.Failure)

		case arkchannel.PhaseRequested,
			arkchannel.PhaseNegotiating,
			arkchannel.PhaseBackingReady,
			arkchannel.PhaseActivating,
			arkchannel.PhaseCancelling:

		default:
			return record, nil
		}

		select {
		case <-ctx.Done():
			return arkchannel.Record{}, ctx.Err()

		case <-ticker.C:
		}
	}
}

func (c *ClientArkChannelController) resumeBoundPromotion(ctx context.Context,
	record arkchannel.Record) (arkchannel.Record, error) {

	switch record.Snapshot.Phase {
	case arkchannel.PhaseNegotiating, arkchannel.PhaseBackingReady,
		arkchannel.PhaseActivating, arkchannel.PhaseCancelling:

		service := c.Service()
		if service == nil {
			return arkchannel.Record{}, fmt.Errorf("channel " +
				"service stopped")
		}

		return service.ResumeChannelAction(
			ctx, record.Snapshot.Terms.ID,
		)

	default:
		return record, nil
	}
}

func (c *ClientArkChannelController) newPromotionTerms(ctx context.Context,
	amount btcutil.Amount, idempotencyKey string) (arkchannel.Terms,
	*arkchannel.Record, error) {

	if idempotencyKey == "" {
		return arkchannel.Terms{}, nil, fmt.Errorf("idempotency key " +
			"is required")
	}
	id, pending, scid := c.promotionIdentifiers(idempotencyKey)

	record, err := c.Coordinator().Get(ctx, id)
	if err == nil {
		terms := record.Snapshot.Terms
		info := fundingPeerFromTerms(terms)
		expected, err := c.newClientFundedTerms(
			id, pending, scid, amount, info,
		)
		if err != nil {
			return arkchannel.Terms{}, nil, err
		}
		c.mu.RLock()
		peerNodeKey := c.clientPeer.nodeKey
		c.mu.RUnlock()
		if terms != expected || terms.HubNodeKey != peerNodeKey {
			return arkchannel.Terms{}, nil, fmt.Errorf(
				"idempotency key is already bound to " +
					"different channel terms")
		}

		return terms, &record, nil
	}
	if !errors.Is(err, arkchannel.ErrNotFound) {
		return arkchannel.Terms{}, nil, err
	}
	c.mu.RLock()
	peer := c.clientPeer
	c.mu.RUnlock()
	info, err := peer.promotionPolicy(ctx, c.remote)
	if err != nil {
		return arkchannel.Terms{}, nil, err
	}
	terms, err := c.newClientFundedTerms(id, pending, scid, amount, info)

	return terms, nil, err
}

func (c *ClientArkChannelController) promotionIdentifiers(
	idempotencyKey string) (arkchannel.ID, [32]byte, uint64) {

	identityBytes := c.Config().IdentityKey.PubKey.SerializeCompressed()
	derive := func(label string) [32]byte {
		hash := sha256.New()
		_, _ = hash.Write(
			[]byte("wavelength/ark-channel/promotion/v1/"),
		)
		_, _ = hash.Write([]byte(label))
		_, _ = hash.Write([]byte{0})
		_, _ = hash.Write(identityBytes)
		_, _ = hash.Write([]byte{0})
		_, _ = hash.Write([]byte(idempotencyKey))
		var result [32]byte
		copy(result[:], hash.Sum(nil))

		return result
	}
	id := arkchannel.ID(derive("channel-id"))
	pending := derive("pending-channel-id")
	scidSeed := derive("reserved-scid")
	blockHeight := uint32(scidSeed[0])<<16 |
		uint32(scidSeed[1])<<8 | uint32(scidSeed[2])
	txIndex := uint32(scidSeed[3])<<16 |
		uint32(scidSeed[4])<<8 | uint32(scidSeed[5])
	if blockHeight == 0 {
		blockHeight = 1
	}
	if txIndex == 0 {
		txIndex = 1
	}
	scid := lnwire.ShortChannelID{
		BlockHeight: blockHeight, TxIndex: txIndex, TxPosition: 0,
	}.ToUint64()

	return id, pending, scid
}

func (c *ClientArkChannelController) newClientFundedTerms(id arkchannel.ID,
	pending [32]byte, scid uint64, amount btcutil.Amount,
	info lnruntime.FundingPeerInfo) (arkchannel.Terms, error) {

	keys := c.Keys()
	terms := arkchannel.Terms{
		ID:               id,
		Kind:             arkchannel.KindPromotion,
		Funder:           arkchannel.PartyClient,
		PendingChannelID: pending,
		ReservedSCID:     scid,
		Capacity:         amount,
		VTXO: arkchannel.VTXOTerms{
			ChannelDelay: info.ChannelDelay,
			FunderDelay:  info.FunderDelay,
			MinExitDelay: info.MinimumExitDelay,
		},
	}
	copy(
		terms.ClientNodeKey[:],
		c.Config().IdentityKey.PubKey.SerializeCompressed(),
	)
	terms.HubNodeKey = info.HubNodeKey
	copy(terms.VTXO.ClientArkKey[:], keys.Ark.PubKey.SerializeCompressed())
	terms.VTXO.HubArkKey = info.HubArkKey
	terms.VTXO.ArkOperatorKey = info.ArkOperatorKey
	copy(
		terms.VTXO.ClientChannelKey[:],
		keys.Backing.PubKey.SerializeCompressed(),
	)
	terms.VTXO.HubChannelKey = info.HubChannelKey
	copy(terms.VTXO.FunderKey[:], keys.Funder.PubKey.SerializeCompressed())

	return terms, terms.Validate()
}

// PayLightningInvoice asks the hub to dispatch one public invoice only after
// the complete private payment is held. Check the prepared hash, total
// and fee against the caller's terms before offering any HTLC.
func (c *ClientArkChannelController) PayLightningInvoice(ctx context.Context,
	paymentRequest string, maxFee btcutil.Amount) (LightningPaymentResult,
	error) {

	terms, err := newChannelPaymentTerms(
		paymentRequest, maxFee, c.cfg.Endpoint.NetParams,
	)
	if err != nil {
		return LightningPaymentResult{}, err
	}
	prepareCtx, cancel := context.WithTimeout(
		ctx, arkChannelPaymentPrepareTimeout,
	)
	defer cancel()
	node, err := c.clientNode(prepareCtx)
	if err != nil {
		return LightningPaymentResult{}, err
	}
	offers, err := c.paymentOffers(prepareCtx, node)
	if err != nil {
		return LightningPaymentResult{}, err
	}
	preparation, err := c.paymentPeer.PrepareOutgoingPayment(
		prepareCtx, paymentRequest, maxFee, offers...,
	)
	if err != nil {
		return LightningPaymentResult{}, err
	}
	if err := terms.validate(preparation); err != nil {
		return LightningPaymentResult{}, c.cancelOutgoingPayment(
			ctx, preparation.PaymentHash, err,
		)
	}

	preimage, err := c.payPrivateSource(ctx, node, preparation)
	if err != nil {
		return LightningPaymentResult{}, c.cancelOutgoingPayment(
			ctx, preparation.PaymentHash, err,
		)
	}
	if preimage.Hash() != preparation.PaymentHash {
		err := fmt.Errorf("payment preimage does not match preparation")

		return LightningPaymentResult{}, c.cancelOutgoingPayment(
			ctx, preparation.PaymentHash, err,
		)
	}

	return LightningPaymentResult{
		PaymentHash:   preparation.PaymentHash,
		Preimage:      preimage,
		PrivateAmount: preparation.PrivateAmount,
		Fee:           preparation.Fee,
		ChannelID:     preparation.ChannelID,
		Parts:         preparation.Parts,
	}, nil
}

// ErrLightningPaymentFailed means that a channel payment is over and no money
// left the channel. The caller may pay the invoice another way.
var ErrLightningPaymentFailed = errors.New("channel payment failed")

// ResolveLightningPayment waits for the outcome of a payment that
// PayLightningInvoice started, possibly before a restart. lnd's own record
// decides, because an error from PayLightningInvoice can leave an HTLC in
// flight. Any error other than ErrLightningPaymentFailed says nothing about the
// payment, so the caller must ask again.
func (c *ClientArkChannelController) ResolveLightningPayment(
	ctx context.Context, paymentRequest string) (LightningPaymentResult,
	error) {

	terms, err := newChannelPaymentTerms(
		paymentRequest, 0, c.cfg.Endpoint.NetParams,
	)
	if err != nil {
		return LightningPaymentResult{}, err
	}
	node, err := c.clientNode(ctx)
	if err != nil {
		return LightningPaymentResult{}, err
	}

	preimage, private, err := node.WaitPayment(ctx, terms.hash)
	var (
		failed     *lnruntime.TerminalPaymentError
		notStarted *lnruntime.PaymentNotStartedError
	)
	switch {
	case errors.As(err, &failed), errors.As(err, &notStarted):
		return LightningPaymentResult{}, fmt.Errorf("%w: %w",
			ErrLightningPaymentFailed, err)

	case err != nil:
		return LightningPaymentResult{}, err
	}

	return LightningPaymentResult{
		PaymentHash:   terms.hash,
		Preimage:      preimage,
		PrivateAmount: private,
		Fee:           private - terms.amount,
	}, nil
}

// paymentOffers loads the same live links for preview and preparation.
// A quote must not start a stopped endpoint.
func (c *ClientArkChannelController) paymentOffers(ctx context.Context,
	node *lnruntime.NativeNode) ([]arkchannel.PaymentPart, error) {

	if node == nil {
		return nil, nil
	}
	records, err := c.ListChannels(ctx)
	if err != nil {
		return nil, err
	}

	return node.PaymentOffers(records), nil
}

// payPrivateSource loads the frozen channel bindings even on replay, when
// the original liquidity may already be committed to this payment.
func (c *ClientArkChannelController) payPrivateSource(ctx context.Context,
	node *lnruntime.NativeNode, prep lnruntime.OutgoingPaymentPreparation) (
	lntypes.Preimage, error) {

	if len(prep.Parts) == 0 {
		record, err := c.GetChannel(ctx, prep.ChannelID)
		if err != nil {
			return lntypes.Preimage{}, err
		}
		if record.Snapshot.Terms.ReservedSCID != prep.ReservedSCID {
			return lntypes.Preimage{}, fmt.Errorf("payment " +
				"preparation changed channel SCID")
		}

		return node.PayInvoiceResult(
			ctx, record, prep.PaymentHash, prep.PrivateAmount,
		)
	}

	records := make([]arkchannel.Record, len(prep.Parts))
	for i, part := range prep.Parts {
		record, err := c.GetChannel(ctx, part.ChannelID)
		if err != nil {
			return lntypes.Preimage{}, err
		}
		records[i] = record
	}

	return node.PayMultipartInvoice(
		ctx, records, prep.PaymentHash, prep.PrivateAmount,
		prep.PaymentAddr, prep.Parts,
	)
}

// cancelOutgoingPayment gives the hub a bounded chance to release any
// incomplete hold after the caller's context has ended.
func (c *ClientArkChannelController) cancelOutgoingPayment(ctx context.Context,
	hash lntypes.Hash, cause error) error {

	cleanupCtx, cancel := context.WithTimeout(
		context.WithoutCancel(ctx), arkChannelPaymentCleanupTimeout,
	)
	defer cancel()

	err := c.paymentPeer.CancelOutgoingPayment(
		cleanupCtx, hash, cause.Error(),
	)
	if err != nil {
		return errors.Join(
			cause, fmt.Errorf("cancel outgoing payment: %w", err),
		)
	}

	return cause
}

// PrepareIncomingPayment installs the known-preimage native invoice before a
// route hint can be exposed to an external payer.
func (c *ClientArkChannelController) PrepareIncomingPayment(ctx context.Context,
	preimage lntypes.Preimage, amount btcutil.Amount) error {

	node, err := c.clientNode(ctx)
	if err != nil {
		return err
	}
	_, err = node.AddInvoiceWithPreimage(ctx, amount, preimage, true)

	return err
}

// RegisterIncomingPayment binds the advertised future SCID to this
// authenticated endpoint after the private invoice is durable.
func (c *ClientArkChannelController) RegisterIncomingPayment(
	ctx context.Context, hash lntypes.Hash, amount btcutil.Amount,
	reservedSCID uint64) (arkchannel.ID, uint32, error) {

	if err := c.ensureClientStarted(ctx); err != nil {
		return arkchannel.ID{}, 0, err
	}
	id, err := c.paymentPeer.RegisterIncomingPayment(
		ctx, hash, amount, reservedSCID,
	)
	if err != nil {
		return arkchannel.ID{}, 0, err
	}
	record, err := c.GetChannel(ctx, id)
	if err != nil {
		return arkchannel.ID{}, 0, err
	}
	if record.Snapshot.Phase != arkchannel.PhaseActive {
		return arkchannel.ID{}, 0, fmt.Errorf("registered channel is " +
			"not active")
	}
	delta, err := lnruntime.ArkChannelReceiveCLTVDelta(
		record.Snapshot.Terms.VTXO,
	)

	return id, delta, err
}

// WaitIncomingPayment waits for the private hold invoice and returns the
// channel that delivered it without releasing the shared preimage.
func (c *ClientArkChannelController) WaitIncomingPayment(ctx context.Context,
	hash lntypes.Hash) (arkchannel.ID, error) {

	node, err := c.clientNode(ctx)
	if err != nil {
		return arkchannel.ID{}, err
	}
	incomingSCID, err := node.WaitInvoiceAcceptedChannel(ctx, hash)
	if err != nil {
		return arkchannel.ID{}, err
	}
	record, err := c.deliveringChannel(ctx, incomingSCID)
	if err != nil {
		return arkchannel.ID{}, err
	}

	return record.Snapshot.Terms.ID, nil
}

// deliveringChannel resolves the immutable SCID even after the channel
// leaves the active phase. The session verifies the registered channel
// ID before settlement. Only admission requires an active link.
func (c *ClientArkChannelController) deliveringChannel(ctx context.Context,
	scid lnwire.ShortChannelID) (arkchannel.Record, error) {

	if scid == (lnwire.ShortChannelID{}) {
		return arkchannel.Record{}, fmt.Errorf("incoming payment " +
			"channel SCID is empty")
	}
	record, err := c.Config().Store.GetBySCID(ctx, scid.ToUint64())
	if err != nil {
		return arkchannel.Record{}, err
	}
	if record.Snapshot.Terms.ReservedSCID != scid.ToUint64() ||
		record.Snapshot.Backing == nil {
		return arkchannel.Record{}, fmt.Errorf("unknown delivery " +
			"channel")
	}

	return record, nil
}

// SettleIncomingPayment releases the private hold invoice after the SDK
// durably records acceptance on the registered channel.
func (c *ClientArkChannelController) SettleIncomingPayment(ctx context.Context,
	preimage lntypes.Preimage) error {

	node, err := c.clientNode(ctx)
	if err != nil {
		return err
	}

	return node.SettleHoldInvoice(ctx, preimage)
}

// CancelIncomingPayment cancels the registration and its private hold invoice.
func (c *ClientArkChannelController) CancelIncomingPayment(ctx context.Context,
	hash lntypes.Hash, reason string) error {

	if reason == "" {
		return fmt.Errorf("incoming payment cancellation reason is " +
			"required")
	}
	node, err := c.clientNode(ctx)
	if err != nil {
		return err
	}
	// Revoke locally before a network call can exhaust the cleanup
	// deadline. Never cancel the hub leg after releasing funds.
	if err := node.CancelInvoice(ctx, hash); err != nil {
		return fmt.Errorf("cancel incoming hold invoice: %w", err)
	}
	if err := c.paymentPeer.CancelIncomingPayment(
		ctx, hash, reason,
	); err != nil {
		return fmt.Errorf("cancel hub incoming payment: %w", err)
	}

	return nil
}

// MaterializeAndForceClose asks lnd to force close. Its blocking publication
// barrier materializes the client-funded backing first.
func (c *ClientArkChannelController) MaterializeAndForceClose(
	ctx context.Context, id arkchannel.ID) (arkchannel.Record,
	chainhash.Hash, chainhash.Hash, error) {

	node, err := c.clientNode(ctx)
	if err != nil {
		return arkchannel.Record{}, chainhash.Hash{},
			chainhash.Hash{}, err
	}
	record, err := c.GetChannel(ctx, id)
	if err != nil {
		return arkchannel.Record{}, chainhash.Hash{},
			chainhash.Hash{}, err
	}
	if record.Snapshot.Backing == nil {
		return arkchannel.Record{}, chainhash.Hash{}, chainhash.Hash{},
			fmt.Errorf("materialized channel backing is missing")
	}
	backing := record.Snapshot.Backing.Clone()
	closeTx, forceErr := node.ForceCloseChannel(backing.ChannelPoint)
	if forceErr == nil && closeTx == nil {
		return arkchannel.Record{}, chainhash.Hash{},
			chainhash.Hash{}, fmt.Errorf("lnd returned no " +
				"force-close transaction")
	}
	closeTxID, waitErr := node.WaitForceCloseResult(
		ctx, backing.ChannelPoint,
	)
	if waitErr != nil {
		if forceErr != nil {
			return arkchannel.Record{}, chainhash.Hash{},
				chainhash.Hash{}, fmt.Errorf("force close "+
					"channel: %w; reconcile peer close: %v",
					forceErr, waitErr)
		}

		return arkchannel.Record{}, chainhash.Hash{}, chainhash.Hash{},
			fmt.Errorf("reconcile force close: %w", waitErr)
	}
	record, err = c.GetChannel(ctx, id)
	if err != nil {
		return arkchannel.Record{}, chainhash.Hash{},
			chainhash.Hash{}, err
	}

	return record, backing.ChannelPoint.Hash, closeTxID, nil
}

// RefreshChannel starts the client-owned 3-of-3 in-Ark refresh process.
func (c *ClientArkChannelController) RefreshChannel(ctx context.Context,
	id arkchannel.ID) (arkchannel.Record, error) {

	if err := c.ensureClientStarted(ctx); err != nil {
		return arkchannel.Record{}, err
	}
	c.mu.RLock()
	clientClose := c.clientClose
	c.mu.RUnlock()
	if clientClose == nil {
		return arkchannel.Record{}, fmt.Errorf("channel close " +
			"unavailable")
	}

	return clientClose.RequestCooperativeClose(ctx, id)
}

// ChannelBalance ensures the lazy client node is started before reading lnd
// balances.
func (c *ClientArkChannelController) ChannelBalance(ctx context.Context,
	id arkchannel.ID) (btcutil.Amount, btcutil.Amount, error) {

	if err := c.ensureClientStarted(ctx); err != nil {
		return 0, 0, err
	}

	return c.Endpoint.ChannelBalance(ctx, id)
}

// PeerMessageHandler ensures the lazy client node is started before forwarding
// authenticated BOLT messages into native lnd.
func (c *ClientArkChannelController) PeerMessageHandler() lnruntime.PeerEventHandler { //nolint:ll

	return func(ctx context.Context, message lnwire.Message) error {
		if err := c.ensureClientStarted(ctx); err != nil {
			return fmt.Errorf("start native Ark channel "+
				"endpoint: %w", err)
		}

		return c.DispatchPeerMessage(ctx, message)
	}
}

var _ ArkChannelController = (*ClientArkChannelController)(nil)
