package lnruntime

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/btcsuite/btclog/v2"
	"github.com/lightninglabs/wavelength/arkchannel"
	"github.com/lightningnetwork/lnd/chainntnfs"
	"github.com/lightningnetwork/lnd/channeldb"
	"github.com/lightningnetwork/lnd/chanstate"
	"github.com/lightningnetwork/lnd/contractcourt"
	"github.com/lightningnetwork/lnd/graph/db/models"
	"github.com/lightningnetwork/lnd/htlcswitch"
	"github.com/lightningnetwork/lnd/input"
	"github.com/lightningnetwork/lnd/invoices"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/lightningnetwork/lnd/lnpeer"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/lnwallet"
	"github.com/lightningnetwork/lnd/lnwallet/chainfee"
	"github.com/lightningnetwork/lnd/lnwire"
	paymentsdb "github.com/lightningnetwork/lnd/payments/db"
	"github.com/lightningnetwork/lnd/routing/route"
)

const (
	maximumBlockHeight = ^uint32(0)

	// arkChannelPaymentCLTVMarginBlocks is the ordinary Lightning reaction
	// margin added after the complete Ark source-recovery delay.
	arkChannelPaymentCLTVMarginBlocks = uint32(40)

	// channelPhaseInterval is how often a payment that waits for its link
	// checks that the channel is still open. The link itself is looked up
	// in memory, but the phase is a database read.
	channelPhaseInterval = time.Second
)

var (
	// ErrPrivatePaymentExpiryNotNested means a private Ark-channel HTLC
	// cannot expire strictly before the public HTLC safety boundary that
	// funds it.
	ErrPrivatePaymentExpiryNotNested = errors.New("private payment " +
		"expiry is not nested inside public payment")
)

// TerminalPaymentError means lnd's control tower has durably terminated a
// payment without a preimage. Retrying the same hash cannot create a new
// attempt, but a higher-level atomic bridge may still choose another rail.
type TerminalPaymentError struct {
	Reason string
}

// Error returns the terminal lnd payment reason.
func (e *TerminalPaymentError) Error() string {
	if e == nil || e.Reason == "" {
		return "native payment failed"
	}

	return "native payment failed: " + e.Reason
}

// PaymentNotStartedError means lnd rejected a route and its control tower
// confirms that no attempt owns the payment hash. A caller may safely choose
// another delivery rail because this node cannot reveal the preimage later.
type PaymentNotStartedError struct {
	Err error
}

// Error returns the underlying route admission failure.
func (e *PaymentNotStartedError) Error() string {
	if e == nil || e.Err == nil {
		return "native payment was not started"
	}

	return "native payment was not started: " + e.Err.Error()
}

// Unwrap exposes the underlying route admission failure.
func (e *PaymentNotStartedError) Unwrap() error {
	if e == nil {
		return nil
	}

	return e.Err
}

// NativeNodeConfig contains the process-owned dependencies for one modular
// lnd channel endpoint.
type NativeNodeConfig struct {
	DB *channeldb.DB

	// OwnsDB transfers cleanup responsibility to the node, including
	// constructor failure. Otherwise the caller retains ownership.
	OwnsDB bool

	Party            arkchannel.Party
	Chain            lnwallet.BlockChainIO
	Notifier         chainntnfs.ChainNotifier
	WalletController lnwallet.WalletController
	KeyRing          keychain.SecretKeyRing
	Signer           input.Signer
	FeeEstimator     chainfee.Estimator
	NetParams        *chaincfg.Params
	IdentityKey      keychain.KeyDescriptor
	BackingKey       keychain.KeyDescriptor
	RemoteNodeKey    *btcec.PublicKey
	Transport        MessageTransport
	Intents          ChannelIntentSource
	EventSink        FundingEventSink

	// Log receives channel acceptor rejection logs. Nil disables them.
	Log btclog.Logger

	// MaterializationDelta reserves the source-recovery window before
	// native Lightning publication deadlines. Zero preserves stock timing
	// for ordinary, already-on-chain runtime users.
	MaterializationDelta uint32

	OnChannelOpened          func(*chanstate.OpenChannel)
	OnChannelFailure         LinkFailureHandler
	OnChannelRestoreFailure  func(wire.OutPoint, error)
	ChannelLifecycle         contractcourt.AuxChannelLifecycle
	ShouldDisableChannelAdds func(wire.OutPoint) (bool, error)
	ShouldHoldExternalClose  func(wire.OutPoint) (bool, error)
}

// NativeNodeFactory attaches a configured peer to an application-owned engine.
type NativeNodeFactory func(NativeNodeConfig) (*NativeNode, error)

// NativeNode attaches a logical peer and funding endpoint to a native engine.
// Standalone nodes own their engine; group members borrow the shared engine.
type NativeNode struct {
	cfg NativeNodeConfig

	db              *channeldb.DB
	closeDB         bool
	notifier        *VirtualFundingNotifier
	runtime         *Runtime
	peer            *Peer
	fundingEndpoint *NativeFundingEndpoint
	shared          *NativeNodeGroup
	ownerCalls      sync.WaitGroup

	mu         sync.Mutex
	started    bool
	stopped    bool
	restoreErr error
}

// NewNativeNode composes one endpoint without starting its lnd goroutines.
func NewNativeNode(cfg NativeNodeConfig) (*NativeNode, error) {
	return newNativeNode(cfg, nil)
}

// newNativeNode attaches a peer to either a dedicated or shared native engine.
func newNativeNode(cfg NativeNodeConfig,
	shared *NativeNodeGroup) (*NativeNode, error) {

	if err := validateNativeNodeConfig(cfg); err != nil {
		if cfg.OwnsDB && cfg.DB != nil {
			_ = cfg.DB.Close()
		}

		return nil, err
	}

	db := cfg.DB
	closeDB := cfg.OwnsDB
	var peer *Peer
	runtime, notifier, err := newNativeRuntime(
		cfg, shared,
		func(remote [33]byte, peerChan chan<- lnpeer.Peer) {
			if shared != nil {
				shared.notifyWhenOnline(remote, peerChan)

				return
			}
			if peer != nil && remote == peer.PubKey() {
				peerChan <- peer
			}
		},
	)
	if err != nil {
		if closeDB {
			_ = db.Close()
		}

		return nil, err
	}
	peer, err = NewPeer(PeerConfig{
		RemoteKey: cfg.RemoteNodeKey,
		Transport: cfg.Transport,
		AddChannel: func(channel *lnpeer.NewChannel,
			_ <-chan struct{}) error {

			if err := runtime.WatchChannel(
				channel.OpenChannel,
			); err != nil {
				return err
			}
			linkConfig, err := runtime.NewOnchainLinkConfig(
				peer, channel.OpenChannel.FundingOutpoint,
				cfg.OnChannelFailure,
			)
			if err != nil {
				return err
			}

			// funding.Manager calls AddNewChannel only after the
			// fresh channel_ready exchange. Reestablishment is
			// reserved for links reconstructed from disk; enabling
			// it here can race a redundant channel_reestablish
			// against this initial link installation.
			linkConfig.SyncStates = false
			linkConfig.ShouldHoldExternalClose =
				cfg.ShouldHoldExternalClose
			if _, err := runtime.AddLink(
				channel.OpenChannel, linkConfig,
			); err != nil {
				return err
			}
			if cfg.OnChannelOpened != nil {
				cfg.OnChannelOpened(channel.OpenChannel)
			}

			return nil
		},
	})
	if err != nil {
		if closeDB {
			_ = db.Close()
		}

		return nil, err
	}

	fundingEndpoint, err := NewNativeFundingEndpoint(
		cfg.Party, runtime.Funding(), cfg.Signer, cfg.BackingKey,
		cfg.EventSink,
	)
	if err != nil {
		if closeDB {
			_ = db.Close()
		}

		return nil, err
	}

	node := &NativeNode{
		cfg: cfg, db: db, closeDB: closeDB, notifier: notifier,
		runtime: runtime, peer: peer,
		fundingEndpoint: fundingEndpoint,
		shared:          shared,
	}
	if shared != nil {
		// Group creation is serialized. Publish the shared engine once;
		// replacing a peer must not race its running resolution
		// workers.
		if shared.runtime == nil {
			shared.notifier, shared.runtime = notifier, runtime
		}
		shared.peersMu.Lock()
		shared.nodes[peer.PubKey()] = node
		shared.peersMu.Unlock()
	}

	return node, nil
}

// newNativeRuntime composes one engine, or reuses the process-owned engine.
// Database cleanup stays with newNativeNode or the shared group's owner.
func newNativeRuntime(cfg NativeNodeConfig, shared *NativeNodeGroup,
	notifyOnline func([33]byte, chan<- lnpeer.Peer)) (*Runtime,
	*VirtualFundingNotifier, error) {

	if shared != nil && shared.runtime != nil {
		return shared.runtime, shared.notifier, nil
	}
	notifier, err := NewVirtualFundingNotifier(cfg.Notifier)
	if err != nil {
		return nil, nil, err
	}
	witnessBeacon, err := NewWitnessBeacon(cfg.DB)
	if err != nil {
		return nil, nil, err
	}
	intents := cfg.Intents
	lifecycle := cfg.ChannelLifecycle
	var channelStore chanstate.Store
	if shared != nil {
		intents, lifecycle = shared, shared
		channelStore = &quarantineStore{
			Store: cfg.DB.ChannelStateDB(), group: shared,
		}
	}
	acceptor, err := NewIntentAcceptor(cfg.Party, intents)
	if err != nil {
		return nil, nil, err
	}
	acceptor.SetLogger(cfg.Log)

	runtime, err := NewRuntime(RuntimeConfig{
		DB:       cfg.DB,
		Chain:    cfg.Chain,
		Notifier: notifier,
		OnionKey: keychain.NewPubKeyECDH(
			cfg.IdentityKey, cfg.KeyRing,
		),
		Signer:        cfg.Signer,
		FeeEstimator:  cfg.FeeEstimator,
		WitnessBeacon: witnessBeacon,
		SelfNode:      route.NewVertex(cfg.IdentityKey.PubKey),
		Funding: &FundingConfig{
			WalletController: cfg.WalletController,
			KeyRing:          cfg.KeyRing,
			NetParams:        cfg.NetParams,
			IdentityKey:      cfg.IdentityKey,
			ChannelAcceptor:  acceptor,
			RoutingPolicy: models.ForwardingPolicy{
				MinHTLCOut:    1,
				TimeLockDelta: 18,
			},
			ChannelStore:     channelStore,
			NotifyWhenOnline: notifyOnline,
			WatchNewChannel: func(*chanstate.OpenChannel,
				*btcec.PublicKey) error {

				return nil
			},
			NotifyPendingOpen: func(wirePoint wire.OutPoint,
				_ *chanstate.OpenChannel, _ *btcec.PublicKey) {

				_ = wirePoint
			},
		},
		Onchain: &OnchainConfig{
			ChannelLifecycle:     lifecycle,
			MaterializationDelta: cfg.MaterializationDelta,
		},
	})
	if err != nil {
		return nil, nil, err
	}

	return runtime, notifier, nil
}

// validateNativeNodeConfig rejects incomplete process composition before a
// channel database is opened.
func validateNativeNodeConfig(cfg NativeNodeConfig) error {
	switch {
	case cfg.Party != arkchannel.PartyClient &&
		cfg.Party != arkchannel.PartyHub:
		return fmt.Errorf("channel party is required")

	case cfg.DB == nil:
		return fmt.Errorf("channel database is required")

	case cfg.Chain == nil:
		return fmt.Errorf("channel chain IO is required")

	case cfg.Notifier == nil:
		return fmt.Errorf("channel notifier is required")

	case cfg.WalletController == nil:
		return fmt.Errorf("channel wallet controller is required")

	case cfg.KeyRing == nil:
		return fmt.Errorf("channel key ring is required")

	case cfg.Signer == nil:
		return fmt.Errorf("channel signer is required")

	case cfg.FeeEstimator == nil:
		return fmt.Errorf("channel fee estimator is required")

	case cfg.NetParams == nil:
		return fmt.Errorf("channel network is required")

	case cfg.IdentityKey.PubKey == nil:
		return fmt.Errorf("channel identity key is required")

	case cfg.BackingKey.PubKey == nil:
		return fmt.Errorf("channel backing key is required")

	case cfg.RemoteNodeKey == nil:
		return fmt.Errorf("remote channel node key is required")

	case cfg.Transport == nil:
		return fmt.Errorf("channel peer transport is required")

	case cfg.Intents == nil:
		return fmt.Errorf("channel intent source is required")

	case cfg.ChannelLifecycle == nil:
		return fmt.Errorf("auxiliary channel lifecycle is required")

	default:
		return nil
	}
}

// Start starts the native lnd channel and payment subsystems.
func (n *NativeNode) Start() error {
	n.mu.Lock()
	if n.started {
		n.mu.Unlock()

		return nil
	}
	if n.stopped {
		n.mu.Unlock()

		return fmt.Errorf("native channel node already stopped")
	}
	start := n.runtime.Start
	if n.shared != nil {
		start = n.shared.start
	}
	if err := start(); err != nil {
		n.mu.Unlock()

		return err
	}
	_, err := n.runtime.RestorePeerLinks(n.peer, n.restoredLinkConfig)
	if err != nil {
		var restoreErr *PeerLinkRestoreError
		if !errors.As(err, &restoreErr) {
			if n.shared == nil {
				_ = n.runtime.Stop()
			}
			n.mu.Unlock()

			return fmt.Errorf("restore native channel links: %w",
				err)
		}
		n.restoreErr = restoreErr
	}
	n.started = true
	restoreErr := n.restoreErr
	reportFailure := n.cfg.OnChannelRestoreFailure
	n.mu.Unlock()

	if reportFailure != nil && restoreErr != nil {
		var failures *PeerLinkRestoreError
		if errors.As(restoreErr, &failures) {
			for _, failure := range failures.Failures {
				reportFailure(failure.ChannelPoint, failure.Err)
			}
		}
	}

	return nil
}

// restoredLinkConfig applies durable Ark admission and cooperative-close state
// whenever lnd reconstructs one persisted channel link.
func (n *NativeNode) restoredLinkConfig(state *chanstate.OpenChannel) (
	LinkConfig, error) {

	owner, err := n.cfg.ChannelLifecycle.ChainWatchOwner(
		context.Background(), state,
	)
	if err != nil {
		return LinkConfig{}, err
	}
	if owner != contractcourt.ChainWatchOwnerLnd {
		return LinkConfig{}, fmt.Errorf("active channel %v is not "+
			"owned by lnd's on-chain lifecycle (owner=%v)",
			state.FundingOutpoint, owner)
	}
	if err := n.runtime.WatchChannel(state); err != nil {
		return LinkConfig{}, err
	}

	linkConfig, err := n.runtime.NewOnchainLinkConfig(
		n.peer, state.FundingOutpoint, n.cfg.OnChannelFailure,
	)
	if err != nil {
		return LinkConfig{}, err
	}
	linkConfig.ShouldHoldExternalClose = n.cfg.ShouldHoldExternalClose
	if n.cfg.ShouldDisableChannelAdds != nil {
		disabled, err := n.cfg.ShouldDisableChannelAdds(
			state.FundingOutpoint,
		)
		if err != nil {
			return LinkConfig{}, err
		}
		linkConfig.AddsDisabled = disabled
	}

	return linkConfig, nil
}

// RestoreError returns the per-channel failures retained during startup.
func (n *NativeNode) RestoreError() error {
	n.mu.Lock()
	defer n.mu.Unlock()

	return n.restoreErr
}

// Stop detaches a group member, or stops a standalone engine and its owned DB.
func (n *NativeNode) Stop() error {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.stopped {
		return nil
	}
	n.stopped = true

	var stopErr error
	if n.started && n.shared == nil {
		stopErr = n.runtime.Stop()
	}
	if n.shared != nil {
		n.shared.createMu.Lock()
		defer n.shared.createMu.Unlock()
		n.peer.Disconnect(fmt.Errorf("native channel peer stopped"))
		if current, err := n.shared.node(n.peer.PubKey()); err == nil &&
			current == n {

			stopErr = n.runtime.RemovePeerLinks(n.peer)
			// Retain the lifecycle owner for chain callbacks until
			// a replacement session is ready. Transport loss does
			// not abandon the persisted channels.
			n.shared.peersMu.Lock()
			close(n.shared.peerChanges)
			n.shared.peerChanges = make(chan struct{})
			n.shared.peersMu.Unlock()
		}
	}
	if n.closeDB {
		if err := n.db.Close(); stopErr == nil {
			stopErr = err
		}
	}

	return stopErr
}

// Runtime returns the native lnd subsystem composition.
func (n *NativeNode) Runtime() *Runtime {
	return n.runtime
}

// Peer returns the transport-backed logical lnd peer.
func (n *NativeNode) Peer() *Peer {
	return n.peer
}

// FundingEndpoint returns this process's validating funding counterparty.
func (n *NativeNode) FundingEndpoint() *NativeFundingEndpoint {
	return n.fundingEndpoint
}

// ConfirmBacking exposes synthetic confirmation for the signed backing.
func (n *NativeNode) ConfirmBacking(txID chainhash.Hash) error {
	return n.runtime.Funding().ConfirmBacking(txID)
}

// errChannelNotYetActive reports that this node's link is not up yet. An
// inline caller leaves the action pending, and the resume worker retries it at
// debug level and re-reads the row each time, so a newer action such as
// source-expiry publication is never queued behind it.
var errChannelNotYetActive = fmt.Errorf("channel link not active yet: %w",
	arkchannel.ErrActionNotReady)

// CheckChannelActive records ChannelActive once this node's own lnd link for
// the exact channel can carry payments, and otherwise returns
// errChannelNotYetActive without waiting. The funder's barrier also polls its
// peer, but a peer whose reply was lost never sees that poll again, so the
// endpoint drives its own half from its durable Activating row.
func (n *NativeNode) CheckChannelActive(ctx context.Context, _ arkchannel.ID,
	terms arkchannel.Terms, backing arkchannel.Backing) error {

	active, err := n.fundingEndpoint.ChannelActive(ctx, terms, backing)
	if err != nil {
		return err
	}
	if !active {
		return errChannelNotYetActive
	}

	return nil
}

// RestoreBacking registers one durable virtual funding transaction before the
// native funding manager restores pending channels from lnd's database.
func (n *NativeNode) RestoreBacking(terms arkchannel.Terms,
	backing arkchannel.Backing) error {

	n.mu.Lock()
	defer n.mu.Unlock()
	if n.started {
		return fmt.Errorf("cannot restore backing after native node " +
			"start")
	}
	if n.stopped {
		return fmt.Errorf("native channel node already stopped")
	}

	return n.runtime.Funding().RestoreBacking(terms, backing)
}

// HandoffChannel verifies lnd owns the chain lifecycle before Ark publishes
// one channel's backing transaction.
func (n *NativeNode) HandoffChannel(channelPoint wire.OutPoint) error {
	return n.runtime.HandoffChannel(channelPoint)
}

// ForceCloseChannel asks lnd to close and resolve one handed-off channel.
func (n *NativeNode) ForceCloseChannel(channelPoint wire.OutPoint) (*wire.MsgTx,
	error) {

	return n.runtime.ForceCloseChannel(channelPoint)
}

// WaitForceCloseResult returns the commitment transaction lnd durably
// classified after either endpoint won a force-close publication race.
func (n *NativeNode) WaitForceCloseResult(ctx context.Context,
	channelPoint wire.OutPoint) (chainhash.Hash, error) {

	return n.runtime.WaitForceCloseResult(ctx, channelPoint)
}

// ResumeForceCloseChannel reconciles an already materialized channel with
// lnd's durable commitment-broadcast state after restart.
func (n *NativeNode) ResumeForceCloseChannel(channelPoint wire.OutPoint) error {
	return n.runtime.ResumeForceCloseChannel(channelPoint)
}

// EnsureForceCloseChannel resumes an interrupted close or initiates one after
// the durable Ark FSM observes peer-driven materialization.
func (n *NativeNode) EnsureForceCloseChannel(channelPoint wire.OutPoint) error {
	return n.runtime.EnsureForceCloseChannel(channelPoint)
}

// NewNegotiator constructs the funder-side coordinator for this node.
func (n *NativeNode) NewNegotiator(remote RecoveryCounterparty,
	recovery ChannelRecoveryManager) (*ChannelNegotiator, error) {

	return NewChannelNegotiator(
		n.fundingEndpoint, remote, n.peer, recovery,
	)
}

// PeerMessageHandler returns the authenticated ingress for native BOLT
// messages.
func (n *NativeNode) PeerMessageHandler() PeerEventHandler {
	return func(ctx context.Context, message lnwire.Message) error {
		switch message := message.(type) {
		case *lnwire.ChannelReestablish:
			return n.runtime.HandleChannelReestablish(
				ctx, message, false, n.peer,
				n.restoredLinkConfig,
			)

		case *ReestablishReply:
			return n.runtime.HandleChannelReestablish(
				ctx, message.ChannelReestablish, true, n.peer,
				n.restoredLinkConfig,
			)

		default:
			return n.runtime.HandlePeerMessage(ctx, message, n.peer)
		}
	}
}

// AddInvoice creates a native lnd invoice and returns its preimage and hash.
func (n *NativeNode) AddInvoice(ctx context.Context, amount btcutil.Amount) (
	lntypes.Preimage, lntypes.Hash, error) {

	if amount <= 0 {
		return lntypes.Preimage{}, lntypes.Hash{}, fmt.Errorf(
			"invoice amount must be positive")
	}
	var preimage lntypes.Preimage
	if _, err := rand.Read(preimage[:]); err != nil {
		return lntypes.Preimage{}, lntypes.Hash{}, err
	}
	hash, err := n.AddInvoiceWithPreimage(ctx, amount, preimage, false)
	if err != nil {
		return lntypes.Preimage{}, lntypes.Hash{}, err
	}

	return preimage, hash, nil
}

// AddInvoiceWithPreimage adds or validates one deterministic native invoice.
// A retry never changes amount, preimage, or hold semantics.
func (n *NativeNode) AddInvoiceWithPreimage(ctx context.Context,
	amount btcutil.Amount, preimage lntypes.Preimage, hold bool) (
	lntypes.Hash, error) {

	if amount <= 0 {
		return lntypes.Hash{}, fmt.Errorf("invoice amount must be " +
			"positive")
	}
	hash := preimage.Hash()
	invoice := &invoices.Invoice{
		Memo:         n.invoiceOwner(),
		CreationDate: time.Now(),
		HodlInvoice:  hold,
		Terms: invoices.ContractTerm{
			FinalCltvDelta:  18,
			Expiry:          time.Hour,
			PaymentPreimage: &preimage,
			Value: lnwire.NewMSatFromSatoshis(
				amount,
			),
			Features: emptyFeatureVector(),
		},
	}
	_, err := n.runtime.Invoices().AddInvoice(ctx, invoice, hash)
	if errors.Is(err, invoices.ErrDuplicateInvoice) {
		existing, lookupErr := n.lookupInvoice(
			ctx, hash,
		)
		if lookupErr != nil {
			return lntypes.Hash{}, lookupErr
		}
		if err := validateNativeInvoice(
			existing, amount, hold,
		); err != nil {
			return lntypes.Hash{}, err
		}

		return hash, nil
	}
	if err != nil {
		return lntypes.Hash{}, err
	}

	return hash, nil
}

// AddHoldInvoice adds or validates a deterministic hash-only hold invoice.
func (n *NativeNode) AddHoldInvoice(ctx context.Context, hash lntypes.Hash,
	amount btcutil.Amount) error {

	return n.addHoldInvoice(ctx, hash, amount, invoices.BlankPayAddr)
}

// addHoldInvoice binds the address on the same database write as the owner.
// Only legacy single-channel holds may be paid without a payment address.
func (n *NativeNode) addHoldInvoice(ctx context.Context, hash lntypes.Hash,
	amount btcutil.Amount, addr [32]byte) error {

	if hash == (lntypes.Hash{}) {
		return fmt.Errorf("payment hash is required")
	}
	if amount <= 0 || amount > btcutil.MaxSatoshi {
		return fmt.Errorf("invalid hold invoice amount")
	}
	features := emptyFeatureVector()
	if addr != invoices.BlankPayAddr {
		features = lnwire.NewFeatureVector(
			lnwire.NewRawFeatureVector(
				lnwire.TLVOnionPayloadRequired,
				lnwire.PaymentAddrRequired, lnwire.MPPRequired,
			),
			lnwire.Features,
		)
	}

	// This private request is identified by its hash in the peer
	// protocol. LND treats an empty request as keysend and force-cancels
	// even an accepted hold at wall-clock expiry. A nonempty reference
	// lets open holds expire normally while accepted ones use the
	// earliest HTLC height. The native registry never decodes it as
	// BOLT 11 and clients receive only the peer protocol terms.
	_, err := n.runtime.Invoices().AddInvoice(ctx, &invoices.Invoice{
		Memo:           n.invoiceOwner(),
		PaymentRequest: fmt.Appendf(nil, "ark:%x", hash[:]),
		CreationDate:   time.Now(),
		HodlInvoice:    true,
		Terms: invoices.ContractTerm{
			FinalCltvDelta: 18,
			Expiry:         time.Hour,
			Value: lnwire.NewMSatFromSatoshis(
				amount,
			),
			Features:    features,
			PaymentAddr: addr,
		},
	}, hash)
	if errors.Is(err, invoices.ErrDuplicateInvoice) {
		existing, lookupErr := n.lookupInvoice(
			ctx, hash,
		)
		if lookupErr != nil {
			return lookupErr
		}
		if err := validateHoldTerms(
			&existing, amount, addr,
		); err != nil {
			return &PaymentNotStartedError{Err: err}
		}

		return nil
	}

	return err
}

// invoiceOwner binds a private hub invoice to its peer in the same LND
// transaction as invoice creation. Client registries are not shared.
func (n *NativeNode) invoiceOwner() []byte {
	if n.cfg.Party != arkchannel.PartyHub {
		return nil
	}

	peer := n.cfg.RemoteNodeKey.SerializeCompressed()

	return fmt.Appendf(nil, "ark:%x", peer)
}

// checkInvoiceOwner guards both replay and subscription updates. On the
// hub, a hash alone is not authority to inspect or resolve an invoice.
func (n *NativeNode) checkInvoiceOwner(invoice *invoices.Invoice) error {
	if invoice == nil || (n.cfg.Party == arkchannel.PartyHub &&
		!bytes.Equal(invoice.Memo, n.invoiceOwner())) {
		return &PaymentNotStartedError{
			Err: fmt.Errorf("private invoice owner mismatch"),
		}
	}

	return nil
}

// lookupInvoice verifies ownership before using a shared registry entry.
func (n *NativeNode) lookupInvoice(ctx context.Context, hash lntypes.Hash) (
	invoices.Invoice, error) {

	invoice, err := n.runtime.Invoices().LookupInvoice(ctx, hash)
	if err != nil {
		return invoices.Invoice{}, err
	}
	if err := n.checkInvoiceOwner(&invoice); err != nil {
		return invoices.Invoice{}, err
	}

	return invoice, nil
}

// validateNativeInvoice rejects hash reuse with different immutable terms.
func validateNativeInvoice(invoice invoices.Invoice, amount btcutil.Amount,
	hold bool) error {

	if invoice.Terms.Value != lnwire.NewMSatFromSatoshis(amount) {
		return fmt.Errorf("native invoice already has another amount")
	}
	if invoice.HodlInvoice != hold {
		return fmt.Errorf("native invoice hold semantics changed")
	}
	if invoice.State == invoices.ContractCanceled {
		return fmt.Errorf("native invoice is canceled")
	}

	return nil
}

// WaitInvoiceAccepted waits for a hold invoice to own at least one accepted
// HTLC. A settled invoice also satisfies this recovery barrier.
func (n *NativeNode) WaitInvoiceAccepted(ctx context.Context,
	hash lntypes.Hash) error {

	_, err := n.WaitInvoiceAcceptedChannel(ctx, hash)

	return err
}

// WaitInvoiceAcceptedChannel waits for a hold invoice and returns the one
// native channel that delivered its accepted HTLCs.
func (n *NativeNode) WaitInvoiceAcceptedChannel(ctx context.Context,
	hash lntypes.Hash) (lnwire.ShortChannelID, error) {

	var channelID lnwire.ShortChannelID
	err := n.waitInvoiceState(ctx, hash, func(invoice *invoices.Invoice) (
		bool, error) {

		switch invoice.State {
		case invoices.ContractAccepted, invoices.ContractPendingSettle,
			invoices.ContractSettled:

			var err error
			channelID, err = acceptedInvoiceChannel(invoice)
			if err != nil {
				return false, err
			}

			return true, nil

		case invoices.ContractCanceled:
			expiry := invoice.CreationDate.Add(invoice.Terms.Expiry)
			if invoice.Terms.Expiry > 0 && !time.Now().Before(
				expiry,
			) {
				return false, &PaymentNotStartedError{
					Err: arkchannel.ErrHoldInvoiceExpired,
				}
			}

			return false, &PaymentNotStartedError{
				Err: fmt.Errorf("native invoice was canceled"),
			}

		default:
			return false, nil
		}
	})
	if err != nil {
		return lnwire.ShortChannelID{}, err
	}

	return channelID, nil
}

// acceptedInvoiceChannel rejects local, missing, or multi-channel delivery so
// callers can bind settlement to one active channel record.
func acceptedInvoiceChannel(invoice *invoices.Invoice) (lnwire.ShortChannelID,
	error) {

	if invoice == nil {
		return lnwire.ShortChannelID{}, fmt.Errorf("native invoice " +
			"is nil")
	}

	var channelID lnwire.ShortChannelID
	found := false
	for circuit, htlc := range invoice.Htlcs {
		if htlc == nil || (htlc.State != invoices.HtlcStateAccepted &&
			htlc.State != invoices.HtlcStatePendingSettle &&
			htlc.State != invoices.HtlcStateSettled) {

			continue
		}
		if circuit.ChanID == (lnwire.ShortChannelID{}) {
			return lnwire.ShortChannelID{}, fmt.Errorf("native " +
				"invoice HTLC has no incoming channel")
		}
		if found && channelID != circuit.ChanID {
			return lnwire.ShortChannelID{}, fmt.Errorf("native " +
				"invoice HTLCs use multiple channels")
		}

		channelID = circuit.ChanID
		found = true
	}
	if !found {
		return lnwire.ShortChannelID{}, fmt.Errorf("native invoice " +
			"has no accepted channel HTLC")
	}

	return channelID, nil
}

// AcceptedInvoiceDeadline reads the native hold invoice immediately before a
// nested public dispatch. The returned absolute height reserves native hold
// cancellation, channel materialization, and Lightning resolution time.
// The invoice database remains authoritative across bridge restarts.
func (n *NativeNode) AcceptedInvoiceDeadline(ctx context.Context,
	record arkchannel.Record, hash lntypes.Hash, amount btcutil.Amount) (
	uint32, error) {

	invoice, err := n.lookupInvoice(ctx, hash)
	if err != nil {
		return 0, err
	}
	expiry, err := acceptedInvoiceExpiry(
		&invoice, lnwire.NewShortChanIDFromInt(
			record.Snapshot.Terms.ReservedSCID,
		),
		amount,
	)
	if err != nil {
		return 0, &PaymentNotStartedError{Err: err}
	}

	return privateInvoiceDeadline(
		expiry, record.Snapshot.Terms.VTXO.FunderDelay,
	)
}

// privateInvoiceDeadline leaves enough time to recover collateral after the
// public payment resolves, including LND's hold invoice cancellation margin.
func privateInvoiceDeadline(expiry, funderDelay uint32) (uint32, error) {
	reserve := uint64(funderDelay) +
		uint64(arkChannelPaymentCLTVMarginBlocks) +
		uint64(defaultOutgoingRejectDelta)
	if reserve >= uint64(expiry) {
		return 0, &PaymentNotStartedError{
			Err: ErrPrivatePaymentExpiryNotNested,
		}
	}

	return expiry - uint32(reserve), nil
}

// acceptedInvoiceExpiry uses the earliest accepted shard, matching LND's hold
// expiry watcher. Canceled shards and invoice final-CLTV preferences do not
// extend collateral lifetime, and a settled invoice cannot fund a new attempt.
func acceptedInvoiceExpiry(invoice *invoices.Invoice,
	expectedChannel lnwire.ShortChannelID,
	amount btcutil.Amount) (uint32, error) {

	if invoice == nil || !invoice.HodlInvoice ||
		invoice.State != invoices.ContractAccepted || amount <= 0 {
		return 0, fmt.Errorf("native source hold invoice is not " +
			"accepted")
	}
	if err := validateNativeInvoice(*invoice, amount, true); err != nil {
		return 0, err
	}
	channelID, err := acceptedInvoiceChannel(invoice)
	if err != nil {
		return 0, err
	}
	if channelID != expectedChannel {
		return 0, fmt.Errorf("native source invoice arrived over " +
			"another channel")
	}
	var expiry uint32
	var accepted lnwire.MilliSatoshi
	for _, htlc := range invoice.Htlcs {
		if htlc == nil || htlc.State != invoices.HtlcStateAccepted {
			continue
		}
		if htlc.Expiry == 0 || htlc.Amt > invoice.Terms.Value-accepted {
			return 0, fmt.Errorf("native source invoice has " +
				"invalid HTLC terms")
		}
		accepted += htlc.Amt
		if expiry == 0 || htlc.Expiry < expiry {
			expiry = htlc.Expiry
		}
	}
	if accepted != invoice.Terms.Value {
		return 0, fmt.Errorf("native source invoice amount is not " +
			"fully locked")
	}

	return expiry, nil
}

// WaitInvoiceSettled waits for the irrevocable outcome of every released
// HTLC, including those still pending when the runtime restarted.
func (n *NativeNode) WaitInvoiceSettled(ctx context.Context,
	hash lntypes.Hash) error {

	return n.waitInvoiceState(ctx, hash, func(invoice *invoices.Invoice) (
		bool, error) {

		switch invoice.State {
		case invoices.ContractSettled:
			return true, nil

		case invoices.ContractCanceled:
			return false, fmt.Errorf("native invoice was canceled")

		default:
			return false, nil
		}
	})
}

// waitInvoiceState subscribes before waiting so no accepted or settled update
// can be lost between a lookup and subscription.
func (n *NativeNode) waitInvoiceState(ctx context.Context, hash lntypes.Hash,
	terminal func(*invoices.Invoice) (bool, error)) error {

	subscription, err := n.runtime.Invoices().SubscribeSingleInvoice(
		ctx, hash,
	)
	if err != nil {
		return err
	}
	defer subscription.Cancel()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()

		case invoice, ok := <-subscription.Updates:
			if !ok {
				return fmt.Errorf("native invoice " +
					"subscription closed")
			}
			if err := n.checkInvoiceOwner(invoice); err != nil {
				return err
			}
			done, err := terminal(invoice)
			if err != nil {
				return err
			}
			if done {
				return nil
			}
		}
	}
}

// SettleHoldInvoice releases the preimage and waits for final settlement.
// On retry, ErrInvoiceAlreadySettled can also mean the preimage was
// released but the last commitment is still outstanding.
func (n *NativeNode) SettleHoldInvoice(ctx context.Context,
	preimage lntypes.Preimage) error {

	if _, err := n.lookupInvoice(ctx, preimage.Hash()); err != nil {
		return err
	}
	err := n.runtime.Invoices().SettleHodlInvoice(ctx, preimage)
	if err != nil && !errors.Is(err, invoices.ErrInvoiceAlreadySettled) {
		return err
	}

	return n.WaitInvoiceSettled(ctx, preimage.Hash())
}

// CancelInvoice fails a native hold invoice while no preimage is known.
func (n *NativeNode) CancelInvoice(ctx context.Context,
	hash lntypes.Hash) error {

	if _, err := n.lookupInvoice(ctx, hash); err != nil {
		if errors.Is(err, invoices.ErrInvoiceNotFound) ||
			errors.Is(err, invoices.ErrNoInvoicesCreated) {
			return nil
		}

		return err
	}
	err := n.runtime.Invoices().CancelInvoice(ctx, hash)
	if errors.Is(err, invoices.ErrInvoiceAlreadyCanceled) {
		return nil
	}

	return err
}

// ChannelBalance returns the latest local and remote balances for an active
// native channel owned by this endpoint.
func (n *NativeNode) ChannelBalance(record arkchannel.Record) (btcutil.Amount,
	btcutil.Amount, error) {

	if record.Snapshot.Phase != arkchannel.PhaseActive ||
		record.Snapshot.Backing == nil {
		return 0, 0, fmt.Errorf("Ark channel is not active")
	}
	terms := record.Snapshot.Terms
	if _, err := n.runtime.GetLink(
		lnwire.NewShortChanIDFromInt(terms.ReservedSCID),
	); err != nil {
		return 0, 0, fmt.Errorf("Ark channel link is inactive: %w", err)
	}
	channel, err := n.db.ChannelStateDB().FetchChannel(
		record.Snapshot.Backing.ChannelPoint,
	)
	if err != nil {
		return 0, 0, err
	}
	if err := channel.Refresh(); err != nil {
		return 0, 0, err
	}
	local, _, err := channel.LatestCommitments()
	if err != nil {
		return 0, 0, err
	}

	return local.LocalBalance.ToSatoshis(),
		local.RemoteBalance.ToSatoshis(), nil
}

// PayInvoiceResult sends or resumes one fixed one-hop payment and returns the
// destination preimage recorded by lnd's control tower.
func (n *NativeNode) PayInvoiceResult(ctx context.Context,
	record arkchannel.Record, hash lntypes.Hash, amount btcutil.Amount) (
	lntypes.Preimage, error) {

	return n.payInvoiceResult(ctx, record, hash, amount, 0)
}

// PayInvoiceResultBefore sends or resumes one fixed one-hop payment, but
// refuses a new attempt whose absolute CLTV expiry height would exceed
// maxExpiryHeight. Existing attempts remain authoritative because they may
// already reveal the preimage.
func (n *NativeNode) PayInvoiceResultBefore(ctx context.Context,
	record arkchannel.Record, hash lntypes.Hash, amount btcutil.Amount,
	maxExpiryHeight uint32) (lntypes.Preimage, error) {

	if maxExpiryHeight == 0 {
		return lntypes.Preimage{}, fmt.Errorf("maximum private " +
			"payment expiry is required")
	}

	return n.payInvoiceResult(
		ctx, record, hash, amount, maxExpiryHeight,
	)
}

// payInvoiceResult owns common replay and dispatch handling. A zero absolute
// expiry height retains the unconstrained behavior used by ordinary private
// payments.
func (n *NativeNode) payInvoiceResult(ctx context.Context,
	record arkchannel.Record, hash lntypes.Hash, amount btcutil.Amount,
	maxExpiryHeight uint32) (lntypes.Preimage, error) {

	key, err := n.privatePayment(record, hash, amount)
	if err != nil {
		return lntypes.Preimage{}, err
	}
	preimage, found, err := n.existingPaymentResult(ctx, key)
	if err != nil {
		return lntypes.Preimage{}, err
	}
	if found {
		return preimage, nil
	}

	attempt, err := n.sendInvoiceAttempt(
		ctx, record, hash, amount, maxExpiryHeight,
	)
	if err == nil && attempt != nil && attempt.Settle != nil {
		if !key.matchesRoute(&attempt.Route) ||
			attempt.Settle.Preimage.Hash() != hash {
			return lntypes.Preimage{}, fmt.Errorf("unexpected " +
				"private payment result")
		}

		return attempt.Settle.Preimage, nil
	}
	if err == nil {
		return lntypes.Preimage{}, fmt.Errorf("native lnd payment " +
			"did not settle")
	}

	// SendToRoute reports an already-known payment on replay. The control
	// tower remains authoritative for whether that attempt settled.
	preimage, found, lookupErr := n.existingPaymentResult(ctx, key)
	if lookupErr != nil {
		return lntypes.Preimage{}, fmt.Errorf("determine native "+
			"payment state after dispatch: %w", lookupErr)
	}
	if found {
		return preimage, nil
	}

	return lntypes.Preimage{}, &PaymentNotStartedError{Err: err}
}

// existingPaymentResult returns a terminal preimage or waits for an in-flight
// payment that survived process restart.
func (n *NativeNode) existingPaymentResult(ctx context.Context,
	key privatePayment) (lntypes.Preimage, bool, error) {

	return n.waitPaymentResult(ctx, key, invoices.DefaultHtlcHoldDuration)
}

// waitPaymentResult bounds registration of a multipart payment by the
// lifetime of an incomplete set at the receiver. The router can stop before
// registering all shards without sending a terminal update. Once the whole
// set is registered, settlement can take longer and lnd owns the outcome.
func (n *NativeNode) waitPaymentResult(ctx context.Context, key privatePayment,
	launchTimeout time.Duration) (lntypes.Preimage, bool, error) {

	control := n.runtime.Payments().ControlTower()
	if err := ctx.Err(); err != nil {
		return lntypes.Preimage{}, false, err
	}
	// LND atomically subscribes and queues the current state, including
	// terminal results. A separate fetch duplicates that lookup and races
	// with settlement.
	subscriber, err := control.SubscribePayment(key.hash)
	if errors.Is(err, paymentsdb.ErrPaymentNotInitiated) {
		return lntypes.Preimage{}, false, nil
	}
	if err != nil {
		return lntypes.Preimage{}, false, err
	}
	defer subscriber.Close()

	var deadline <-chan time.Time
	if key.parts != nil {
		timer := time.NewTimer(launchTimeout)
		defer timer.Stop()
		deadline = timer.C
	}

	for {
		select {
		case <-ctx.Done():
			return lntypes.Preimage{}, false, ctx.Err()

		case <-n.runtime.Payments().done:
			return lntypes.Preimage{}, false, fmt.Errorf(
				"fixed-route payments stopped")

		case <-deadline:
			// A pending update may already include the final
			// shard. Recheck before asking the caller to cancel
			// the incomplete hold. Never fail an HTLC locally.
			payment, err := control.FetchPayment(ctx, key.hash)
			if err != nil {
				return lntypes.Preimage{}, false, err
			}
			if !payment.Terminated() &&
				len(payment.GetHTLCs()) < len(key.parts) {
				return lntypes.Preimage{}, false, fmt.Errorf(
					"multipart registration timed " +
						"out")
			}
			deadline = nil

		case update, ok := <-subscriber.Updates():
			if !ok {
				return lntypes.Preimage{}, false, fmt.Errorf(
					"native payment subscription " +
						"closed")
			}
			payment, ok := update.(paymentsdb.DBMPPayment)
			if !ok {
				continue
			}

			preimage, found, err := key.result(payment)
			if found || err != nil {
				return preimage, found, err
			}
			if len(payment.GetHTLCs()) == len(key.parts) {
				deadline = nil
			}
		}
	}
}

// terminalPaymentPreimage extracts the successful terminal attempt.
func terminalPaymentPreimage(payment paymentsdb.DBMPPayment) (lntypes.Preimage,
	bool, error) {

	attempt, failure := payment.TerminalInfo()
	if failure != nil {
		return lntypes.Preimage{}, false, &TerminalPaymentError{
			Reason: failure.String(),
		}
	}
	if attempt == nil || attempt.Settle == nil {
		return lntypes.Preimage{}, false, fmt.Errorf("native payment " +
			"terminated without preimage")
	}

	return attempt.Settle.Preimage, true, nil
}

// sendInvoiceAttempt constructs and dispatches one private one-hop route.
func (n *NativeNode) sendInvoiceAttempt(ctx context.Context,
	record arkchannel.Record, hash lntypes.Hash, amount btcutil.Amount,
	maxExpiryHeight uint32) (*paymentsdb.HTLCAttempt, error) {

	if record.Snapshot.Phase != arkchannel.PhaseActive ||
		record.Snapshot.Backing == nil {
		return nil, fmt.Errorf("Ark channel is not active")
	}
	if amount <= 0 {
		return nil, fmt.Errorf("payment amount must be positive")
	}

	// A route whose expiry bound no height can satisfy is rejected before
	// waiting on the link. Callers such as a no-new-attempt probe rely on
	// this to learn that nothing was started even while the peer is
	// offline.
	if _, err := n.paymentLockTime(record, maxExpiryHeight); err != nil {
		return nil, err
	}
	if err := n.WaitChannelActive(ctx, record); err != nil {
		return nil, err
	}

	// The wait can span many blocks, so the dispatched lock time is
	// derived from the height after it.
	lockTime, err := n.paymentLockTime(record, maxExpiryHeight)
	if err != nil {
		return nil, err
	}
	terms := record.Snapshot.Terms
	remoteNode := terms.HubNodeKey
	if n.cfg.Party == arkchannel.PartyHub {
		remoteNode = terms.ClientNodeKey
	}
	msat := lnwire.NewMSatFromSatoshis(amount)
	paymentRoute := &route.Route{
		TotalTimeLock: lockTime,
		TotalAmount:   msat,
		SourcePubKey:  route.NewVertex(n.cfg.IdentityKey.PubKey),
		Hops: []*route.Hop{{
			PubKeyBytes:      route.Vertex(remoteNode),
			ChannelID:        terms.ReservedSCID,
			OutgoingTimeLock: lockTime,
			AmtToForward:     msat,
			LegacyPayload:    true,
		}},
	}

	return n.runtime.Payments().SendToOperator(
		ctx, hash, paymentRoute, nil,
	)
}

// paymentLockTime returns the lock time of a private payment dispatched at the
// current best height, or ErrPrivatePaymentExpiryNotNested when it exceeds
// maxExpiryHeight.
func (n *NativeNode) paymentLockTime(record arkchannel.Record,
	maxExpiryHeight uint32) (uint32, error) {

	_, height, err := n.cfg.Chain.GetBestBlock()
	if err != nil {
		return 0, fmt.Errorf("read payment height: %w", err)
	}
	if height < 0 {
		return 0, fmt.Errorf("invalid payment height %d", height)
	}

	return arkChannelPaymentLockTime(
		uint32(height), record.Snapshot.Terms.VTXO, maxExpiryHeight,
		n.cfg.Party,
	)
}

// WaitChannelActive waits for lnd's actual link reestablishment, not merely
// the durable Ark active phase. Admission waits before a payment attempt is
// created, so a local restart cannot terminally fail a never-sent payment. The
// wait ends with an error if the channel starts to close, because its link does
// not come back.
func (n *NativeNode) WaitChannelActive(ctx context.Context,
	record arkchannel.Record) error {

	if record.Snapshot.Phase != arkchannel.PhaseActive ||
		record.Snapshot.Backing == nil {
		return fmt.Errorf("Ark channel is not active")
	}
	channelID := lnwire.NewChanIDFromOutPoint(
		record.Snapshot.Backing.ChannelPoint,
	)
	scid := lnwire.NewShortChanIDFromInt(record.Snapshot.Terms.ReservedSCID)
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	var nextPhaseCheck time.Time
	for {
		link, err := n.runtime.GetLink(scid)
		if err != nil &&
			!errors.Is(err, htlcswitch.ErrChannelLinkNotFound) {
			return err
		}
		if err == nil {
			if link.ChanID() != channelID {
				return fmt.Errorf("channel alias resolves to " +
					"another funding outpoint")
			}
			if link.EligibleToForward() {
				return nil
			}
		}

		// A missing link looks the same whether the peer is offline or
		// the channel closed after the caller read its record.
		if now := time.Now(); !now.Before(nextPhaseCheck) {
			nextPhaseCheck = now.Add(channelPhaseInterval)
			current, err := n.cfg.Intents.FindByPendingChannelID(
				ctx, record.Snapshot.Terms.PendingChannelID,
			)
			if err != nil {
				return fmt.Errorf("read channel phase: %w", err)
			}
			if current.Snapshot.Phase != arkchannel.PhaseActive {
				return fmt.Errorf("Ark channel is not active")
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()

		case <-n.peer.QuitSignal():
			return fmt.Errorf("native channel peer stopped")

		case <-ticker.C:
		}
	}
}

// arkChannelPaymentLockTime keeps a private HTLC enforceable while the Ark
// source follows its non-interactive recovery path onto the chain. The funder
// delay contains both the channel materialization delay and its reaction
// window, so the ordinary Lightning margin starts after that entire horizon.
func arkChannelPaymentLockTime(height uint32, terms arkchannel.VTXOTerms,
	maxExpiryHeight uint32, localParty arkchannel.Party) (uint32, error) {

	delta, err := ArkChannelPaymentCLTVDelta(terms)
	if err != nil {
		return 0, err
	}
	if localParty == arkchannel.PartyClient {
		// The outer private collateral must outlive the nested public
		// dispatch and still leave room for native source recovery.
		delta = uint32(
			min(
				uint64(delta)*2,
				uint64(htlcswitch.DefaultMaxOutgoingCltvExpiry),
			),
		)
	}
	if height > maximumBlockHeight-delta {
		return 0, fmt.Errorf("channel payment locktime overflows")
	}
	lockTime := height + delta
	if maxExpiryHeight != 0 && lockTime > maxExpiryHeight {
		return 0, fmt.Errorf("%w: required expiry %d exceeds "+
			"maximum %d", ErrPrivatePaymentExpiryNotNested,
			lockTime, maxExpiryHeight)
	}

	return lockTime, nil
}

// ArkChannelPaymentCLTVDelta returns the complete relative lifetime in blocks
// required by a private Ark-channel HTLC: source recovery followed by the
// Lightning reaction margin.
func ArkChannelPaymentCLTVDelta(terms arkchannel.VTXOTerms) (uint32, error) {
	if terms.FunderDelay < terms.ChannelDelay {
		return 0, fmt.Errorf("channel funder delay %d is shorter than "+
			"materialization delay %d", terms.FunderDelay,
			terms.ChannelDelay)
	}
	if terms.FunderDelay >
		maximumBlockHeight-arkChannelPaymentCLTVMarginBlocks {
		return 0, fmt.Errorf("channel payment CLTV delta overflows")
	}

	deltaBlocks := terms.FunderDelay + arkChannelPaymentCLTVMarginBlocks
	if deltaBlocks > htlcswitch.DefaultMaxOutgoingCltvExpiry {
		return 0, fmt.Errorf("channel payment CLTV delta %d exceeds "+
			"lnd maximum %d", deltaBlocks,
			htlcswitch.DefaultMaxOutgoingCltvExpiry)
	}

	return deltaBlocks, nil
}

// ArkChannelReceiveCLTVDelta advertises room both for the private payment and
// for learning its outcome through materialization before the public source
// auto-fails. Admission still checks the actual interceptor deadline; an
// invoice route hint is not proof of a backend's timeout configuration.
func ArkChannelReceiveCLTVDelta(terms arkchannel.VTXOTerms) (uint32, error) {
	delta, err := ArkChannelPaymentCLTVDelta(terms)
	if err != nil {
		return 0, err
	}
	hintDelta := uint64(delta)*2 + uint64(arkChannelPaymentCLTVMarginBlocks)
	if hintDelta > uint64(^uint16(0)) {
		return 0, fmt.Errorf("receive channel CLTV delta exceeds " +
			"BOLT route hint limit")
	}

	return uint32(hintDelta), nil
}

// MaxNestedPrivateCLTVExpiry returns the latest absolute private HTLC expiry
// height that is strictly earlier than the public HTLC's settlement boundary.
// The extra block makes the relationship strict rather than racing both
// decisions at the same height.
func MaxNestedPrivateCLTVExpiry(publicExpiryHeight,
	settlementMarginBlocks uint32) (uint32, error) {

	if publicExpiryHeight <= settlementMarginBlocks ||
		publicExpiryHeight-settlementMarginBlocks <= 1 {
		return 0, fmt.Errorf("%w: public expiry %d leaves no "+
			"private window", ErrPrivatePaymentExpiryNotNested,
			publicExpiryHeight)
	}

	return publicExpiryHeight - settlementMarginBlocks - 1, nil
}

// InvoiceSettled reports whether all the invoice HTLCs settled irrevocably.
func (n *NativeNode) InvoiceSettled(ctx context.Context, hash lntypes.Hash) (
	bool, error) {

	invoice, err := n.lookupInvoice(ctx, hash)
	if err != nil {
		return false, err
	}

	return invoice.State == invoices.ContractSettled, nil
}
