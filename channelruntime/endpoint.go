// Package channelruntime owns the daemon-neutral Ark channel runtime shared by
// both the hub (swapd) and client (waved) controllers, including source
// recovery, expiry watching, on-chain handoff, and the hub controller.
package channelruntime

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/btcsuite/btclog/v2"
	"github.com/lightninglabs/wavelength/arkchannel"
	"github.com/lightninglabs/wavelength/arkchannel/unrollbridge"
	"github.com/lightninglabs/wavelength/chainbackends"
	"github.com/lightninglabs/wavelength/chainfees"
	"github.com/lightninglabs/wavelength/chainsource"
	"github.com/lightninglabs/wavelength/db"
	"github.com/lightninglabs/wavelength/lib/arkscript"
	"github.com/lightninglabs/wavelength/lib/types"
	"github.com/lightninglabs/wavelength/lnruntime"
	"github.com/lightninglabs/wavelength/lwwallet"
	"github.com/lightningnetwork/lnd/channeldb"
	"github.com/lightningnetwork/lnd/chanstate"
	"github.com/lightningnetwork/lnd/clock"
	"github.com/lightningnetwork/lnd/contractcourt"
	"github.com/lightningnetwork/lnd/htlcswitch"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/lightningnetwork/lnd/lnwire"
)

// ErrInsufficientLiquidity means no active private channel has enough balance
// on the requested sending side.
var ErrInsufficientLiquidity = fmt.Errorf("insufficient active Ark channel " +
	"liquidity")

const (
	ArkKeyFamily     keychain.KeyFamily = 220
	BackingKeyFamily keychain.KeyFamily = 221
	FunderKeyFamily  keychain.KeyFamily = 223

	DefaultScanInterval  = 30 * time.Second
	DefaultRetryInterval = time.Second
)

// RecoveryController is the endpoint-local source archive, watcher, and unroll
// preparation boundary.
type RecoveryController interface {
	lnruntime.ChannelRecoveryManager
	unrollbridge.SourcePreparer

	RestoreWatches(context.Context, []arkchannel.Record) error

	SourceExpiring(context.Context, arkchannel.Terms,
		arkchannel.VTXOBinding, int32) (bool, error)

	Stop()
}

// EndpointConfig holds the wallet, chain, store, and recovery dependencies
// common to both hub and client native Ark channel controllers.
type EndpointConfig struct {
	Log           btclog.Logger
	Store         *db.ArkChannelStoreDB
	Service       *arkchannel.Service
	Wallet        *lwwallet.Wallet
	ChainBackend  chainsource.ChainBackend
	ChainNotifier *chainbackends.BackendChainNotifier
	FeeEstimator  *chainfees.BackendEstimator
	Materializer  *unrollbridge.Controller
	Recovery      RecoveryController
	OperatorTerms *types.OperatorTerms
	// OperatorTermsSource reads the client's current negotiated policy.
	// Hub controllers use the explicit OperatorTerms snapshot instead.
	OperatorTermsSource func() *types.OperatorTerms
	// RegisterRefreshPolicy registers this wallet's payout script under
	// current operator terms before those terms can be quoted for a close.
	RegisterRefreshPolicy func(context.Context) (
		*types.OperatorTerms, error)
	IdentityKey    keychain.KeyDescriptor
	OORDestination *btcec.PublicKey
	KeyIndex       uint32
	NetParams      *chaincfg.Params
	ChannelDataDir string

	// OpenChannelDB returns a database owned by this endpoint. Nil uses
	// the application SQL backend, including persistent SQLite in WASM.
	OpenChannelDB  func(string) (*channeldb.DB, error)
	Clock          clock.Clock
	RecordObserver arkchannel.RecordObserver
	// SourceExpiryTip returns the shared hub tip and next wakeup. A
	// standalone client subscribes directly to its own chain backend.
	SourceExpiryTip func() (int32, <-chan struct{})
}

// Keys are fixed wallet roles restored by locator on restart.
type Keys struct {
	Ark     keychain.KeyDescriptor
	Backing keychain.KeyDescriptor
	Funder  keychain.KeyDescriptor
}

// Validate rejects incomplete endpoint configuration.
func (cfg EndpointConfig) Validate() error {
	switch {
	case cfg.Store == nil && cfg.Service == nil:
		return fmt.Errorf("Ark channel store is required")

	case cfg.Wallet == nil:
		return fmt.Errorf("Ark channel wallet is required")

	case cfg.ChainBackend == nil || cfg.ChainNotifier == nil:
		return fmt.Errorf("Ark channel chain backend is required")

	case cfg.FeeEstimator == nil:
		return fmt.Errorf("Ark channel fee estimator is required")

	case cfg.Materializer == nil || cfg.Recovery == nil:
		return fmt.Errorf("Ark channel recovery runtime is required")

	case cfg.IdentityKey.PubKey == nil:
		return fmt.Errorf("Ark channel identity key is required")

	case cfg.OORDestination == nil:
		return fmt.Errorf("Ark channel OOR destination key is required")

	case cfg.NetParams == nil:
		return fmt.Errorf("Ark channel network is required")

	case cfg.ChannelDataDir == "":
		return fmt.Errorf("Ark channel data directory is required")

	default:
		return nil
	}
}

// WithDefaults fills default process clocks.
func (cfg EndpointConfig) WithDefaults() EndpointConfig {
	if cfg.Clock == nil {
		cfg.Clock = clock.NewDefaultClock()
	}

	return cfg
}

// DeriveKeys restores stable process-owned policy roles from the wallet.
func DeriveKeys(ctx context.Context, cfg EndpointConfig,
	party arkchannel.Party) (Keys, error) {

	derive := func(family keychain.KeyFamily) (keychain.KeyDescriptor,
		error) {

		desc, err := cfg.Wallet.DeriveKey(
			ctx, keychain.KeyLocator{
				Family: family, Index: cfg.KeyIndex,
			},
		)
		if err != nil {
			return keychain.KeyDescriptor{}, err
		}

		return *desc, nil
	}
	arkKey, err := derive(ArkKeyFamily)
	if err != nil {
		return Keys{}, err
	}
	backingKey, err := derive(BackingKeyFamily)
	if err != nil {
		return Keys{}, err
	}
	keys := Keys{Ark: arkKey, Backing: backingKey}
	if party == arkchannel.PartyClient {
		keys.Funder, err = derive(FunderKeyFamily)
		if err != nil {
			return Keys{}, err
		}
	}

	return keys, nil
}

// MaterializationDelta sizes one native arbitrator for both current admissions
// and every persisted channel it must protect.
func MaterializationDelta(records []arkchannel.Record, floor uint32) uint32 {
	for _, record := range records {
		floor = max(floor, record.Snapshot.Terms.VTXO.FunderDelay)
	}

	return floor
}

// Endpoint owns the shared Ark FSM service, native lnd lifecycle callbacks,
// source recovery watches, and expiry protection used by both hub and client
// controllers.
type Endpoint struct {
	party       arkchannel.Party
	cfg         EndpointConfig
	coordinator *arkchannel.Coordinator
	service     *arkchannel.Service
	keys        Keys

	mu       sync.RWMutex
	node     *lnruntime.NativeNode
	stopped  bool
	resuming map[arkchannel.ID]bool

	lifecycleCtx        context.Context //nolint:containedctx // owned
	lifecycleCancel     context.CancelFunc
	lifecycleWG         sync.WaitGroup
	expiryPayoutWatches sync.Map
	stopOnce            sync.Once
	stopErr             error

	// BeforeResume is an optional hook invoked before replaying a channel's
	// pending action (used by the client to reconcile pre-PONR state).
	BeforeResume func(context.Context, *arkchannel.Service,
		arkchannel.ID) error

	// OnStop is an optional hook invoked inside Stop after node.Stop().
	OnStop func()
}

var _ contractcourt.AuxChannelLifecycle = (*Endpoint)(nil)

// NewEndpoint constructs the shared channel endpoint without starting lnd.
func NewEndpoint(ctx context.Context, party arkchannel.Party,
	cfg EndpointConfig) (*Endpoint, error) {

	cfg = cfg.WithDefaults()
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	service, coordinator, err := resolveService(party, cfg)
	if err != nil {
		return nil, err
	}
	keys, err := DeriveKeys(ctx, cfg, party)
	if err != nil {
		return nil, err
	}
	ep := &Endpoint{
		party: party, cfg: cfg, coordinator: coordinator,
		service: service, keys: keys,
	}
	ep.InitLifecycle(ctx)

	return ep, nil
}

// NewStubEndpoint builds an Endpoint from pre-supplied parts for unit tests
// that exercise controller logic without initializing a wallet or chain.
func NewStubEndpoint(party arkchannel.Party, cfg EndpointConfig, keys Keys,
	coordinator *arkchannel.Coordinator, service *arkchannel.Service,
	node *lnruntime.NativeNode) *Endpoint {

	return &Endpoint{
		party: party, cfg: cfg.WithDefaults(), keys: keys,
		coordinator: coordinator, service: service, node: node,
	}
}

// InitLifecycle creates the process-owned cancellation root used by startup,
// recovery, and maintenance workers.
func (e *Endpoint) InitLifecycle(parent context.Context) {
	e.lifecycleCtx, e.lifecycleCancel = context.WithCancel(
		context.WithoutCancel(parent),
	)
}

// Party returns whether this endpoint is PartyClient or PartyHub.
func (e *Endpoint) Party() arkchannel.Party { return e.party }

// Config returns the endpoint's configuration.
func (e *Endpoint) Config() EndpointConfig { return e.cfg }

// Keys returns the derived Ark, backing, and funder key descriptors.
func (e *Endpoint) Keys() Keys { return e.keys }

// Coordinator returns the underlying durable FSM coordinator.
func (e *Endpoint) Coordinator() *arkchannel.Coordinator {
	return e.coordinator
}

// Service returns the durable Ark channel service.
func (e *Endpoint) Service() *arkchannel.Service {
	e.mu.RLock()
	defer e.mu.RUnlock()

	return e.service
}

// Node returns the active native lnd node, if started.
func (e *Endpoint) Node() *lnruntime.NativeNode {
	e.mu.RLock()
	defer e.mu.RUnlock()

	return e.node
}

// SetNode atomically installs the native node unless the endpoint is stopped.
func (e *Endpoint) SetNode(node *lnruntime.NativeNode) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.stopped {
		return fmt.Errorf("Ark channel controller is stopped")
	}
	e.node = node

	return nil
}

// IsStopped reports whether Quiesce or Stop has been called.
func (e *Endpoint) IsStopped() bool {
	e.mu.RLock()
	defer e.mu.RUnlock()

	return e.stopped
}

// LifecycleCtx returns the endpoint's owned cancellation context.
func (e *Endpoint) LifecycleCtx() context.Context { return e.lifecycleCtx }

// StartLifecycleWorker returns false if the endpoint cannot admit the worker.
// Otherwise the callback runs exactly once and Quiesce joins it.
func (e *Endpoint) StartLifecycleWorker(run func(context.Context)) bool {
	e.mu.Lock()
	if e.stopped || e.lifecycleCtx == nil {
		e.mu.Unlock()

		return false
	}
	ctx := e.lifecycleCtx
	e.lifecycleWG.Add(1)
	e.mu.Unlock()

	go func() {
		defer e.lifecycleWG.Done()
		run(ctx)
	}()

	return true
}

// NewNode composes native lnd state over one authenticated peer sender.
func (e *Endpoint) NewNode(ctx context.Context, remoteKey *btcec.PublicKey,
	sender lnruntime.PeerEventSender, materializationDelta uint32,
	nodeFactory lnruntime.NativeNodeFactory) (*lnruntime.NativeNode,
	error) {

	transport, err := lnruntime.NewDurablePeerTransport(
		lnruntime.DurablePeerTransportConfig{
			Sender: sender,
			CorrelationKey: hex.EncodeToString(
				e.cfg.IdentityKey.PubKey.SerializeCompressed(),
			),
		},
	)
	if err != nil {
		return nil, err
	}
	log := e.cfg.Log
	if log == nil {
		log = btclog.Disabled
	}
	logCtx := context.WithoutCancel(ctx)
	onChannelFailure := func(channelID lnwire.ChannelID,
		scid lnwire.ShortChannelID,
		failure htlcswitch.LinkFailureError) {

		log.WarnS(logCtx, "Native Ark channel link failed",
			failure,
			btclog.Fmt("channel_id", "%x", channelID[:]),
			btclog.Fmt("scid", "%v", scid),
		)
		action := failure.FailureAction
		if !failure.PermanentFailure &&
			action == htlcswitch.LinkFailureDisconnect {

			//nolint:contextcheck // owned by the endpoint
			e.scheduleLinkReconnect(channelID, scid)
		}
	}
	//nolint:contextcheck // link callbacks use the controller lifecycle
	shouldDisableChannelAdds := func(channelPoint wire.OutPoint) (bool,
		error) {

		checkCtx, cancel := context.WithTimeout(
			e.lifecycleCtx, 5*time.Second,
		)
		defer cancel()
		record, err := e.coordinator.FindByChannelPoint(
			checkCtx, channelPoint,
		)
		if err != nil {
			return false, fmt.Errorf("load Ark channel refresh "+
				"lifecycle: %w", err)
		}

		if record.Snapshot.Phase == arkchannel.PhaseMaterializing {
			return true, nil
		}
		if ShouldHoldClose(record.Snapshot) {
			return false, nil
		}
		if record.Snapshot.Source == nil {
			return false, fmt.Errorf("channel source is missing")
		}
		height, _, err := e.cfg.ChainBackend.BestBlock(checkCtx)
		if err != nil {
			return false, err
		}

		return e.cfg.Recovery.SourceExpiring(
			checkCtx, record.Snapshot.Terms,
			*record.Snapshot.Source, height,
		)
	}

	//nolint:contextcheck // link callbacks use the controller lifecycle
	shouldHoldExternalClose := func(point wire.OutPoint) (bool, error) {
		checkCtx, cancel := context.WithTimeout(
			e.lifecycleCtx, 5*time.Second,
		)
		defer cancel()

		record, err := e.coordinator.FindByChannelPoint(checkCtx, point)
		if err != nil {
			return false, err
		}

		return ShouldHoldClose(record.Snapshot), nil
	}

	opener := e.cfg.OpenChannelDB
	if opener == nil {
		opener = db.OpenChannelDB
	}
	nodeCfg := lnruntime.NativeNodeConfig{
		Party:                    e.party,
		Chain:                    e.cfg.Wallet.BtcWallet,
		Notifier:                 e.cfg.ChainNotifier,
		WalletController:         e.cfg.Wallet.BtcWallet,
		KeyRing:                  e.cfg.Wallet.KeyRing(),
		Signer:                   e.cfg.Wallet.BtcWallet,
		FeeEstimator:             e.cfg.FeeEstimator,
		NetParams:                e.cfg.NetParams,
		IdentityKey:              e.cfg.IdentityKey,
		BackingKey:               e.keys.Backing,
		RemoteNodeKey:            remoteKey,
		Transport:                transport,
		Intents:                  e.coordinator,
		EventSink:                e.service,
		Log:                      e.cfg.Log,
		OnChannelFailure:         onChannelFailure,
		MaterializationDelta:     materializationDelta,
		ChannelLifecycle:         e,
		ShouldDisableChannelAdds: shouldDisableChannelAdds,
		ShouldHoldExternalClose:  shouldHoldExternalClose,
	}
	if nodeFactory != nil {
		return nodeFactory(nodeCfg)
	}
	channelDB, err := opener(e.cfg.ChannelDataDir)
	if err != nil {
		return nil, err
	}
	nodeCfg.DB, nodeCfg.OwnsDB = channelDB, true

	return lnruntime.NewNativeNode(nodeCfg)
}

// scheduleLinkReconnect recycles only the failed generation. A mailbox peer
// has no TCP reconnect loop to initiate channel_reestablish on its behalf.
func (e *Endpoint) scheduleLinkReconnect(id lnwire.ChannelID,
	scid lnwire.ShortChannelID) {

	node := e.Node()
	var failed htlcswitch.ChannelLink
	if node != nil {
		failed, _ = node.Runtime().GetLink(scid)
	}
	e.StartLifecycleWorker(func(ctx context.Context) {
		for ctx.Err() == nil {
			// A restored link can fail during client startup before
			// the endpoint has published its native node.
			if node == nil {
				node = e.Node()
				if node != nil {
					failed, _ = node.Runtime().GetLink(scid)
				}
			}
			if node != nil {
				if failed == nil || failed.ChanID() != id {
					return
				}
				err := node.ReconnectLink(failed)
				if err == nil || errors.Is(
					err, htlcswitch.ErrLinkShuttingDown,
				) {
					return
				}
				if e.cfg.Log != nil {
					e.cfg.Log.DebugS(
						ctx,
						"Channel reconnect deferred",
						btclog.Hex("channel_id", id[:]),
						btclog.Fmt("error", "%v", err),
					)
				}
			}

			select {
			case <-ctx.Done():
				return

			case <-e.cfg.Clock.TickAfter(DefaultRetryInterval):
			}
		}
	})
}

// CommonHandlers builds the shared Ark FSM action handlers backed by node and
// the configured materializer.
func (e *Endpoint) CommonHandlers(
	node *lnruntime.NativeNode) arkchannel.ActionHandlers {

	log := e.cfg.Log
	if log == nil {
		log = btclog.Disabled
	}
	handlers := arkchannel.ActionHandlers{
		ConfirmBacking:     node.ConfirmBacking,
		CheckChannelActive: node.CheckChannelActive,
		HandoffChannel:     node.HandoffChannel,
		EnsureForceCloseChannel: func(channelPoint wire.OutPoint) error {
			ctx := e.lifecycleCtx
			log.InfoS(ctx, "Ensuring Ark channel force close",
				btclog.Fmt("channel_point", "%v", channelPoint),
			)
			err := node.EnsureForceCloseChannel(channelPoint)
			if err != nil {
				log.WarnS(ctx, "Ark channel force close failed",
					err,
					btclog.Fmt(
						"channel_point", "%v",
						channelPoint,
					),
				)

				return err
			}
			log.InfoS(ctx, "Ark channel force close ensured",
				btclog.Fmt("channel_point", "%v", channelPoint),
			)

			return nil
		},
	}
	if e.cfg.Materializer != nil {
		handlers.MaterializeChannel =
			e.cfg.Materializer.MaterializeChannel
	}

	return handlers
}

// ChainWatchOwner reports whether lnd or the Ark lifecycle currently owns
// chain observation for a channel.
func (e *Endpoint) ChainWatchOwner(ctx context.Context,
	channel *chanstate.OpenChannel) (contractcourt.ChainWatchOwner, error) {

	record, err := e.coordinator.FindByChannelPoint(
		ctx, channel.FundingOutpoint,
	)
	if err != nil {
		return 0, fmt.Errorf("load Ark channel lifecycle: %w", err)
	}
	if shouldWatchOnChain(record.Snapshot.Phase) {
		// DeriveHeightHint uses the virtual SCID once lnd considers
		// the channel open. Restore its real floor before admission.
		scid := lnwire.NewShortChanIDFromInt(
			record.Snapshot.Terms.ReservedSCID,
		)
		e.cfg.ChainNotifier.RegisterVirtualHeight(
			scid.BlockHeight, channel.BroadcastHeight(),
		)

		return contractcourt.ChainWatchOwnerLnd, nil
	}

	return contractcourt.ChainWatchOwnerAux, nil
}

// PrepareCommitmentPublish persists the backing handoff without waiting for
// blocks on lnd's arbitrator loop. An error keeps publication resumable.
func (e *Endpoint) PrepareCommitmentPublish(ctx context.Context,
	channelPoint wire.OutPoint) error {

	record, err := e.coordinator.FindByChannelPoint(ctx, channelPoint)
	if err != nil {
		return fmt.Errorf("load channel publication lifecycle: %w", err)
	}
	if record.Snapshot.Phase == arkchannel.PhaseOnChain {
		return nil
	}
	service := e.Service()
	if service == nil || e.IsStopped() {
		return fmt.Errorf("Ark channel service is not ready")
	}
	id := record.Snapshot.Terms.ID
	if record.Snapshot.Phase != arkchannel.PhaseMaterializing {
		record, err = service.RecordLocalEvent(
			ctx, id, &arkchannel.Materialize{},
		)
		if err != nil {
			return fmt.Errorf("materialize channel backing: %w",
				err)
		}
		if record.Snapshot.Phase == arkchannel.PhaseOnChain {
			return nil
		}
	}

	// Startup also replays durable handoffs if the node is not yet
	// installed when lnd restores the arbitrator.
	if node := e.Node(); node != nil {
		//nolint:contextcheck // owned by the endpoint
		e.StartResume(service, node, []arkchannel.ID{id})
	}

	return fmt.Errorf("channel backing materialization pending")
}

const finalizationRetry = time.Second

// WaitForChannelFinalization durably records lnd's terminal channel state.
func (e *Endpoint) WaitForChannelFinalization(ctx context.Context,
	channelPoint wire.OutPoint) error {

	for {
		err := e.recordFullyResolvedChannel(ctx, channelPoint)
		if err == nil {
			return nil
		}
		if e.cfg.Log != nil {
			e.cfg.Log.WarnS(ctx, "Unable to finalize Ark channel",
				err,
				btclog.Fmt("channel_point", "%v", channelPoint),
			)
		}
		timer := time.NewTimer(finalizationRetry)
		select {
		case <-timer.C:
			continue

		case <-ctx.Done():
			timer.Stop()

			return ctx.Err()
		}
	}
}

func shouldWatchOnChain(phase arkchannel.Phase) bool {
	switch phase {
	case arkchannel.PhaseActivating, arkchannel.PhaseActive,
		arkchannel.PhaseMaterializing, arkchannel.PhaseOnChain,
		arkchannel.PhaseCoopClosing,
		arkchannel.PhaseCoopCloseSigned,
		arkchannel.PhaseCoopClosePublished:
		return true

	default:
		return false
	}
}

// ShouldHoldClose preserves a released payout even when expiry has handed the
// competing backing to lnd. PhaseOnChain alone is not a hold.
func ShouldHoldClose(s arkchannel.Snapshot) bool {
	if s.CooperativeClose != nil {
		return true
	}
	switch s.Phase {
	case arkchannel.PhaseCoopClosing,
		arkchannel.PhaseCoopCloseSigned,
		arkchannel.PhaseCoopClosePublished:
		return true

	default:
		return false
	}
}

// recordFullyResolvedChannel treats native resolution as independent evidence
// of the backing, even if a remote close beat our own materialization.
func (e *Endpoint) recordFullyResolvedChannel(ctx context.Context,
	channelPoint wire.OutPoint) error {

	record, err := e.coordinator.FindByChannelPoint(ctx, channelPoint)
	if err != nil {
		return fmt.Errorf("load channel resolution lifecycle: %w", err)
	}
	if record.Snapshot.Phase == arkchannel.PhaseClosed {
		return nil
	}

	// Let the FSM check the backing identity, recovery readiness and
	// competing close state rather than maintaining a second phase list.
	if record.Snapshot.Phase != arkchannel.PhaseOnChain {
		record, _, err = e.coordinator.Apply(
			ctx, record.Snapshot.Terms.ID,
			&arkchannel.BackingObserved{
				TxID: channelPoint.Hash,
			},
		)
		if err != nil {
			return fmt.Errorf("record observed channel backing: %w",
				err)
		}

	}

	_, _, err = e.coordinator.Apply(
		ctx, record.Snapshot.Terms.ID, &arkchannel.ChannelClosed{},
	)

	return err
}

// RestoreRecoveryWatches arms persisted ancestry before replaying any channel
// action that could activate or publish native lnd state.
func (e *Endpoint) RestoreRecoveryWatches(ctx context.Context,
	service *arkchannel.Service) error {

	records, err := service.ListChannels(ctx)
	if err != nil {
		return err
	}

	return e.cfg.Recovery.RestoreWatches(ctx, records)
}

// GetChannel returns the endpoint's durable Ark channel record.
func (e *Endpoint) GetChannel(ctx context.Context, id arkchannel.ID) (
	arkchannel.Record, error) {

	return e.coordinator.Get(ctx, id)
}

// ListChannels returns every non-terminal channel owned by this endpoint.
func (e *Endpoint) ListChannels(ctx context.Context) ([]arkchannel.Record,
	error) {

	return e.coordinator.ListNonTerminal(ctx)
}

// ChannelBalance returns lnd's authoritative active-channel balances.
func (e *Endpoint) ChannelBalance(ctx context.Context, id arkchannel.ID) (
	btcutil.Amount, btcutil.Amount, error) {

	node := e.Node()
	if node == nil {
		return 0, 0, fmt.Errorf("native Ark channel endpoint is not " +
			"ready")
	}
	record, err := e.coordinator.Get(ctx, id)
	if err != nil {
		return 0, 0, err
	}

	return node.ChannelBalance(record)
}

// DispatchPeerMessage forwards one authenticated BOLT message into native lnd.
func (e *Endpoint) DispatchPeerMessage(ctx context.Context,
	message lnwire.Message) error {

	log := e.cfg.Log
	if log == nil {
		log = btclog.Disabled
	}
	log.DebugS(ctx, "Dispatching native Ark channel peer message",
		btclog.Fmt("party", "%s", e.party),
		btclog.Fmt("message_type", "%s", message.MsgType()),
	)
	node := e.Node()
	if node == nil {
		return fmt.Errorf("native Ark channel endpoint is not ready")
	}

	return node.PeerMessageHandler()(ctx, message)
}

// Quiesce cancels and joins controller workers without releasing the native
// node, Ark service, recovery controller, or stores.
func (e *Endpoint) Quiesce() {
	e.mu.Lock()
	e.stopped = true
	cancel := e.lifecycleCancel
	e.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	e.lifecycleWG.Wait()
}

// Retire joins all native callbacks before releasing a terminal hub session.
func (e *Endpoint) Retire() error {
	e.Quiesce()
	node := e.Node()
	var err error
	if node != nil {
		err = node.Retire()
	}

	return errors.Join(err, e.Stop())
}

// Stop releases native lnd state before the owning wallet and database stop.
func (e *Endpoint) Stop() error {
	e.stopOnce.Do(func() {
		e.Quiesce()

		node := e.Node()
		if node != nil {
			e.stopErr = node.Stop()
		}
		// Clients own a dedicated adapter. A hub's shared notifier
		// must outlive the retirement of an individual peer.
		notifier := e.cfg.ChainNotifier
		if e.party == arkchannel.PartyClient && notifier != nil {
			e.stopErr = errors.Join(e.stopErr, notifier.Stop())
		}
		e.mu.Lock()
		e.node = nil
		e.service = nil
		e.mu.Unlock()
		if e.OnStop != nil {
			e.OnStop()
		}
		if e.cfg.Recovery != nil {
			e.cfg.Recovery.Stop()
		}
	})

	return e.stopErr
}

// RefreshDelivery returns the ordinary Ark account key that owns this
// endpoint's replacement VTXO after an in-Ark cooperative close.
type RefreshDelivery struct {
	owner          *btcec.PublicKey
	minimum        btcutil.Amount
	maximum        btcutil.Amount
	policySource   func() *types.OperatorTerms
	coordinator    *arkchannel.Coordinator
	registerPolicy func(context.Context) (*types.OperatorTerms, error)
}

// RefreshDelivery binds payout limits without making current client policy a
// prerequisite for restoring unilateral recovery.
func (e *Endpoint) RefreshDelivery() (*RefreshDelivery, error) {
	terms := e.cfg.OperatorTerms
	d := &RefreshDelivery{
		owner:          e.cfg.OORDestination,
		policySource:   e.cfg.OperatorTermsSource,
		coordinator:    e.coordinator,
		registerPolicy: e.cfg.RegisterRefreshPolicy,
	}
	if terms == nil && d.policySource == nil {
		return nil, fmt.Errorf("refresh operator policy is unavailable")
	}
	if terms != nil {
		d.minimum = terms.MinVTXOAmountFloor()
		d.maximum = terms.MaxVTXOAmount
	}

	return d, nil
}

// outputLimits returns the VTXO amounts the operator accepts now.
func (d *RefreshDelivery) outputLimits() (btcutil.Amount, btcutil.Amount,
	error) {

	if d.policySource == nil {
		return d.minimum, d.maximum, nil
	}
	terms := d.policySource()
	if terms == nil {
		return 0, 0, fmt.Errorf("refresh operator policy is " +
			"unavailable")
	}

	return terms.MinVTXOAmountFloor(), terms.MaxVTXOAmount, nil
}

// CooperativeCloseOutputFloor returns the smallest VTXO a close may create.
func (d *RefreshDelivery) CooperativeCloseOutputFloor() (btcutil.Amount,
	error) {

	minimum, _, err := d.outputLimits()

	return minimum, err
}

// ValidateCooperativeCloseOutputs rejects known operator-policy failures before
// either endpoint releases an irreversible authorization.
func (d *RefreshDelivery) ValidateCooperativeCloseOutputs(
	proposal arkchannel.CooperativeCloseProposal) error {

	minimum, maximum, err := d.outputLimits()
	if err != nil {
		return err
	}
	for _, amount := range []btcutil.Amount{
		proposal.ClientOutput, proposal.HubOutput,
	} {
		if amount == 0 {
			continue
		}
		if amount < minimum || (maximum > 0 && amount > maximum) {
			return fmt.Errorf("refresh payout %d outside limits",
				amount)
		}
	}

	return nil
}

// CooperativeCloseDelivery fixes the policy that the local wallet actually
// registered. Keep the original owner-only encoding while policies match.
func (d *RefreshDelivery) CooperativeCloseDelivery(ctx context.Context,
	id arkchannel.ID) ([]byte, error) {

	if d == nil || d.owner == nil {
		return nil, fmt.Errorf("channel refresh OOR owner is required")
	}
	if d.registerPolicy == nil || d.coordinator == nil {
		return nil, fmt.Errorf("refresh registration is unavailable")
	}
	record, err := d.coordinator.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	current, err := d.registerPolicy(ctx)
	if err != nil {
		return nil, err
	}
	if current == nil || current.PubKey == nil ||
		current.VTXOExitDelay == 0 {
		return nil, fmt.Errorf("registered refresh policy is " +
			"incomplete")
	}
	source := record.Snapshot.Terms.VTXO
	if bytes.Equal(
		source.ArkOperatorKey[:], current.PubKey.SerializeCompressed(),
	) && source.MinExitDelay == current.VTXOExitDelay {
		return d.owner.SerializeCompressed(), nil
	}

	return arkscript.EncodeStandardVTXOTemplate(
		d.owner, current.PubKey, current.VTXOExitDelay,
	)
}

// ValidateCooperativeCloseDelivery proves the replacement VTXO is assigned to
// this endpoint's ordinary Ark account.
func (d *RefreshDelivery) ValidateCooperativeCloseDelivery(_ context.Context,
	_ arkchannel.ID, delivery []byte) error {

	owner, err := arkchannel.CooperativeCloseDeliveryOwner(delivery)
	if err != nil {
		return err
	}
	if d == nil || d.owner == nil ||
		!bytes.Equal(
			schnorr.SerializePubKey(d.owner),
			schnorr.SerializePubKey(owner),
		) {
		return fmt.Errorf("channel refresh owner is not the " +
			"configured Ark account")
	}

	return nil
}

// BackingRestorer registers virtual funding before lnd restores pending state.
type BackingRestorer interface {
	RestoreBacking(arkchannel.Terms, arkchannel.Backing) error
}

// RestoreBackings reconstructs the notifier's in-memory map from durable FSM
// records before any lnd subsystem starts.
func RestoreBackings(ctx context.Context, restorer BackingRestorer,
	service *arkchannel.Service) error {

	records, err := service.ListChannels(ctx)
	if err != nil {
		return err
	}

	return RestoreBackingRecords(restorer, records)
}

// RestoreBackingRecords registers every signed backing in one pre-start
// snapshot of the durable channel store.
func RestoreBackingRecords(restorer BackingRestorer,
	records []arkchannel.Record) error {

	failures := make([]arkchannel.ResumeFailure, 0)
	for _, record := range records {
		backing := record.Snapshot.Backing
		if backing == nil ||
			record.Snapshot.Phase == arkchannel.PhaseClosed {

			continue
		}
		if err := restorer.RestoreBacking(
			record.Snapshot.Terms, *backing,
		); err != nil {

			failures = append(failures, arkchannel.ResumeFailure{
				ChannelID: record.Snapshot.Terms.ID,
				Err: fmt.Errorf(
					"restore backing: %w", err,
				),
			})
		}
	}
	if len(failures) > 0 {
		return &arkchannel.ResumeFailures{Failures: failures}
	}

	return nil
}

// TolerateFailures reports durable per-channel failures without tearing down
// independent links that recovered successfully.
func TolerateFailures(ctx context.Context, err error, log btclog.Logger,
	message string) error {

	if err == nil {
		return nil
	}
	var failures *arkchannel.ResumeFailures
	if !errors.As(err, &failures) {
		return err
	}
	if log == nil {
		log = btclog.Disabled
	}
	for _, failure := range failures.Failures {
		log.WarnS(
			ctx, message, failure.Err, btclog.Fmt(
				"channel_id", "%x", failure.ChannelID[:],
			),
		)
	}

	return nil
}

// ForceCloseResumer reconciles one materialized channel with lnd's durable
// commitment-broadcast state.
type ForceCloseResumer interface {
	ResumeForceCloseChannel(wire.OutPoint) error
}

// ResumeOnchainRecords attempts every materialized channel and returns only
// isolated failures after the complete recovery pass.
func ResumeOnchainRecords(node ForceCloseResumer,
	records []arkchannel.Record) error {

	failures := make([]arkchannel.ResumeFailure, 0)
	for _, record := range records {
		if record.Snapshot.Phase != arkchannel.PhaseOnChain {
			continue
		}
		if record.Snapshot.Backing == nil {
			failures = append(failures, arkchannel.ResumeFailure{
				ChannelID: record.Snapshot.Terms.ID,
				Err: fmt.Errorf(
					"materialized channel has no backing",
				),
			})

			continue
		}
		if err := node.ResumeForceCloseChannel(
			record.Snapshot.Backing.ChannelPoint,
		); err != nil {

			failures = append(failures, arkchannel.ResumeFailure{
				ChannelID: record.Snapshot.Terms.ID,
				Err: fmt.Errorf("resume materialized channel: "+
					"%w", err),
			})
		}
	}
	if len(failures) > 0 {
		return &arkchannel.ResumeFailures{Failures: failures}
	}

	return nil
}

func resolveService(party arkchannel.Party, cfg EndpointConfig) (
	*arkchannel.Service, *arkchannel.Coordinator, error) {

	if cfg.Service != nil {
		return cfg.Service, cfg.Service.Coordinator(), nil
	}
	var observers []arkchannel.RecordObserver
	if cfg.RecordObserver != nil {
		observers = append(observers, cfg.RecordObserver)
	}
	coordinator, err := arkchannel.NewCoordinator(cfg.Store, observers...)
	if err != nil {
		return nil, nil, err
	}
	service, err := arkchannel.NewService(party, coordinator)
	if err != nil {
		return nil, nil, err
	}

	return service, coordinator, nil
}
