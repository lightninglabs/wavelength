package waved

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btclog/v2"
	"github.com/google/uuid"
	"github.com/lightninglabs/wavelength/arkchannel"
	"github.com/lightninglabs/wavelength/lib/arkscript"
	"github.com/lightninglabs/wavelength/rpc/arkchannelrpc"
	"github.com/lightninglabs/wavelength/waverpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	// autoChannelInterval is how often the manager looks at the wallet. A
	// phone may show the app for less than a minute, and its chain height
	// catches up only after the first look, so a second one must follow
	// soon. A pass reads local state only.
	autoChannelInterval = 15 * time.Second

	// autoChannelRetryDelay spaces attempts after a failure, so a hub that
	// refuses is not asked at every pass.
	autoChannelRetryDelay = 10 * time.Minute

	// autoChannelStepTimeout bounds the wait for one open or close. The
	// channel's durable driver keeps going after it, and the next pass sees
	// where it got to.
	autoChannelStepTimeout = 2 * time.Minute
)

// arkChannelAutoManager opens, refreshes and closes the wallet's channel for a
// user who turned that on. It stores only the setting. Each pass reads the
// wallet, asks planAutoChannel for one step, and takes it.
type arkChannelAutoManager struct {
	server *Server

	// incoming reads the money that will become a VTXO on its own. Only
	// the status needs it, to tell waiting apart from an empty wallet.
	incoming func(context.Context) (btcutil.Amount, error)

	// wake asks for a pass now. One pending request is enough, because a
	// pass always reads the latest state.
	wake chan struct{}

	mu        sync.Mutex
	lastErr   error
	notBefore time.Time
}

// newArkChannelAutoManager returns a manager that is not running yet.
func newArkChannelAutoManager(server *Server) *arkChannelAutoManager {
	return &arkChannelAutoManager{
		server:   server,
		incoming: server.incomingFunds,
		wake:     make(chan struct{}, 1),
	}
}

// startArkChannelAutoManager runs the manager for as long as the daemon runs.
// It stays idle until the user turns the automatic channel on.
func (s *Server) startArkChannelAutoManager(ctx context.Context) {
	if s.cfg.Swap == nil || s.cfg.Swap.SuppressArkChannelRuntime ||
		s.cfg.Swap.ArkChannelMailbox == nil {
		return
	}
	manager := newArkChannelAutoManager(s)
	s.arkChannelMu.Lock()
	s.arkChannelAuto = manager
	s.arkChannelMu.Unlock()

	s.arkChannelStartupWg.Add(1)
	go func() {
		defer s.arkChannelStartupWg.Done()
		manager.run(ctx)
	}()
}

// incomingFunds sums the money on its way into a VTXO.
func (s *Server) incomingFunds(ctx context.Context) (btcutil.Amount, error) {
	balance, err := (&RPCServer{server: s}).GetBalance(
		ctx,
		&waverpc.GetBalanceRequest{},
	)
	if err != nil {
		return 0, err
	}

	return btcutil.Amount(
		balance.GetBoardingConfirmedSat() +
			balance.GetBoardingUnconfirmedSat() +
			balance.GetBoardingAdoptedSat() +
			balance.GetVtxoPendingSat(),
	), nil
}

// run makes a pass at every interval and wake-up until ctx ends.
func (m *arkChannelAutoManager) run(ctx context.Context) {
	for {
		if err := m.pass(ctx); err != nil && ctx.Err() == nil {
			m.server.log.InfoS(
				ctx,
				"Automatic Ark channel will retry",
				"err", err,
			)
		}

		select {
		case <-ctx.Done():
			return

		case <-m.wake:
		case <-m.server.clk.TickAfter(autoChannelInterval):
		}
	}
}

// pass reads the wallet and takes at most one step.
func (m *arkChannelAutoManager) pass(ctx context.Context) error {
	store := m.server.arkChannelStore
	mode, err := store.Mode(ctx)
	if err != nil || mode == arkchannel.ModeManual {
		return err
	}

	// Opening and closing wait for the operator's answers. A host that
	// paused mailbox intake would only see them time out.
	if !m.server.serverConnected.Load() {
		return nil
	}
	view, err := m.view(ctx, mode)
	if err != nil {
		return err
	}
	plan := planAutoChannel(view)
	if plan.finish {
		return store.FinishClosing(ctx)
	}
	if !plan.acts() || m.backingOff() {
		return nil
	}

	stepCtx, cancel := context.WithTimeout(ctx, autoChannelStepTimeout)
	defer cancel()
	err = m.act(stepCtx, plan)
	if ctx.Err() != nil {
		return nil
	}

	// The host paused intake during the step. Its answer could not arrive,
	// which says nothing about the hub, so the next session tries at once.
	if err != nil && !m.server.serverConnected.Load() {
		return nil
	}
	m.record(err)
	if err == nil {

		// Look again at once. The step may have been the last one, or
		// the wallet may be ready for the next.
		m.requestPass()
	}

	return err
}

// checkAdmission reports whether the wallet may keep a channel for the user. It
// asks the swap server.
func (m *arkChannelAutoManager) checkAdmission(ctx context.Context) error {
	if err := m.checkCloseFloor(); err != nil {
		return err
	}

	return m.server.checkArkChannelAdmission(ctx)
}

// checkCloseFloor refuses operators whose minimum VTXO is above the backing
// fee. That fee lifts a small hub payout to the minimum when a channel closes
// in Ark, so without enough of it a barely used channel could only end on
// chain.
func (m *arkChannelAutoManager) checkCloseFloor() error {
	terms := m.server.loadOperatorTerms()
	if terms.MinVTXOAmountFloor() > arkchannel.DefaultBackingFee {
		return status.Error(
			codes.FailedPrecondition, "the operator's minimum "+
				"VTXO is too large for a channel",
		)
	}

	return nil
}

// act opens or closes the channel named by the plan.
func (m *arkChannelAutoManager) act(ctx context.Context,
	plan autoChannelPlan) error {

	if plan.close != nil {
		rpcServer := &RPCServer{server: m.server}
		controller, err := rpcServer.waitArkChannelController(ctx)
		if err != nil {
			return err
		}
		m.server.log.InfoS(ctx, "Closing Ark channel automatically",
			btclog.Hex("channel_id", plan.close[:]),
		)
		_, err = controller.RefreshChannel(ctx, *plan.close)
		if err != nil {
			return fmt.Errorf("close channel: %w", err)
		}

		return nil
	}

	if err := m.checkCloseFloor(); err != nil {
		return err
	}
	controller, err := m.server.channelActionController(ctx, channelOpen)
	if err != nil {
		return err
	}

	// Starting the runtime can take a while. The user may have turned the
	// setting off since the plan was made.
	mode, err := m.server.arkChannelStore.Mode(ctx)
	if err != nil || mode != arkchannel.ModeAutomatic {
		return err
	}
	m.server.log.InfoS(ctx, "Opening Ark channel automatically")

	// A fresh key per attempt is safe. Once an attempt is stored, the plan
	// waits for it and never starts a second one beside it.
	_, err = controller.PromoteVTXO(ctx, plan.open, uuid.NewString())
	if err != nil {
		return fmt.Errorf("open channel: %w", err)
	}

	return nil
}

// view reads everything the plan depends on.
func (m *arkChannelAutoManager) view(ctx context.Context,
	mode arkchannel.Mode) (autoChannelView, error) {

	s := m.server
	height, _, err := s.chainBackend.BestBlock(ctx)
	if err != nil {
		return autoChannelView{}, fmt.Errorf("read chain height: %w",
			err)
	}
	terms := s.loadOperatorTerms()
	if terms == nil {
		return autoChannelView{}, fmt.Errorf("operator terms are not " +
			"loaded")
	}
	view := autoChannelView{
		mode:    mode,
		height:  height,
		minVTXO: terms.MinVTXOAmountFloor(),
		maxVTXO: terms.MaxVTXOAmount,
		exitDelay: terms.VTXOExitDelay +
			arkscript.DefaultChannelReactionWindow,
		maxHistory: int64(terms.MaxOORLineageVBytes),
	}

	records, err := s.arkChannelStore.ListNonTerminal(ctx)
	if err != nil {
		return autoChannelView{}, err
	}
	for _, record := range records {
		snapshot := record.Snapshot

		// The attempt ended between storing this request and reserving
		// coins for it. Nothing will move it on, and it holds no money,
		// so it must not keep a new attempt waiting.
		if snapshot.Phase == arkchannel.PhaseRequested &&
			!snapshot.OORPreparationStarted {

			continue
		}
		channel, err := m.channel(ctx, record)
		if err != nil {
			return autoChannelView{}, err
		}
		view.channels = append(view.channels, channel)
	}

	// Only a new channel needs the histories, also one that replaces a
	// used-up channel. A phone should not read them at every pass.
	active := slices.DeleteFunc(
		slices.Clone(view.channels), func(c autoChannel) bool {
			return c.phase != arkchannel.PhaseActive
		},
	)
	mayOpen := mode == arkchannel.ModeAutomatic && (len(active) == 0 ||
		slices.ContainsFunc(active, autoChannel.usedUp))
	view.coins, err = s.channelCoins(ctx, mayOpen)
	if err != nil {
		return autoChannelView{}, err
	}

	return view, nil
}

// channel reads what the plan needs to know about one stored channel.
func (m *arkChannelAutoManager) channel(ctx context.Context,
	record arkchannel.Record) (autoChannel, error) {

	snapshot := record.Snapshot
	channel := autoChannel{
		id:       snapshot.Terms.ID,
		phase:    snapshot.Phase,
		capacity: snapshot.Terms.Capacity,
	}
	if snapshot.Phase != arkchannel.PhaseActive {
		return channel, nil
	}

	source, err := m.server.vtxoStore.GetVTXO(ctx, snapshot.Source.OutPoint)
	if err != nil {
		return autoChannel{}, fmt.Errorf("read channel source: %w", err)
	}
	channel.exitHeight, err = arkchannel.SourceMaterializationHeight(
		source.BatchExpiry, snapshot.Terms.VTXO.FunderDelay,
	)
	if err != nil {
		return autoChannel{}, err
	}

	// The endpoint may still be starting or reconnecting. The deadline
	// above does not need it, so leave the balance open rather than failing
	// the pass. A zero here would look like a used-up channel.
	if controller := m.server.getArkChannelController(); controller != nil {
		funds, err := controller.ClientFunds(record)
		if err == nil && funds.Linked {
			channel.spendable = &funds.Spendable
		}
	}

	return channel, nil
}

// setEnabled stores the user's choice and wakes the manager.
func (m *arkChannelAutoManager) setEnabled(ctx context.Context,
	enabled bool) error {

	store := m.server.arkChannelStore
	mode, err := store.Mode(ctx)
	if err != nil {
		return err
	}
	switch {
	case enabled:
		mode = arkchannel.ModeAutomatic

	case mode == arkchannel.ModeAutomatic:
		mode = arkchannel.ModeClosing

	// The setting is already off. In particular, do not close channels
	// that were opened by hand.
	default:
		return nil
	}
	if err := store.SetMode(ctx, mode); err != nil {
		return err
	}

	// A new choice deserves an attempt now, whatever happened before.
	m.record(nil)
	m.requestPass()

	return nil
}

// requestPass asks for a pass now.
func (m *arkChannelAutoManager) requestPass() {
	select {
	case m.wake <- struct{}{}:
	default:
	}
}

// status describes the setting and the current plan.
func (m *arkChannelAutoManager) status(ctx context.Context) (
	*arkchannelrpc.AutomaticChannelStatus, error) {

	mode, err := m.server.arkChannelStore.Mode(ctx)
	if err != nil {
		return nil, err
	}
	resp := &arkchannelrpc.AutomaticChannelStatus{
		Enabled:            mode == arkchannel.ModeAutomatic,
		State:              autoOff,
		RequiredBalanceSat: int64(autoChannelMinBalance),
	}
	if mode == arkchannel.ModeManual {
		resp.Available = m.checkAdmission(ctx) == nil

		return resp, nil
	}

	resp.Available = true
	view, err := m.view(ctx, mode)
	if err != nil {
		return nil, err
	}
	view.incoming, err = m.incoming(ctx)
	if err != nil {
		return nil, err
	}
	plan := planAutoChannel(view)
	resp.State = plan.state
	if plan.exitHeight > view.height {
		resp.BlocksUntilOnChain = uint32(plan.exitHeight - view.height)
	}

	// An old failure is news only while its step is still outstanding.
	m.mu.Lock()
	defer m.mu.Unlock()
	if plan.acts() && m.lastErr != nil {
		resp.State = autoRetrying
		resp.LastError = m.lastErr.Error()
	}

	return resp, nil
}

// record remembers how the last step went and delays the next one if it failed.
func (m *arkChannelAutoManager) record(err error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.lastErr = err
	m.notBefore = time.Time{}
	if err != nil {
		m.notBefore = m.server.clk.Now().Add(autoChannelRetryDelay)
	}
}

// backingOff reports whether it is too early to try again.
func (m *arkChannelAutoManager) backingOff() bool {
	m.mu.Lock()
	defer m.mu.Unlock()

	return m.server.clk.Now().Before(m.notBefore)
}

// getArkChannelAutoManager returns the manager once the wallet is ready.
func (s *Server) getArkChannelAutoManager() *arkChannelAutoManager {
	s.arkChannelMu.RLock()
	defer s.arkChannelMu.RUnlock()

	return s.arkChannelAuto
}

// SetAutomaticChannel turns the automatic channel on or off.
func (s *arkChannelRPCServer) SetAutomaticChannel(ctx context.Context,
	req *arkchannelrpc.SetAutomaticChannelRequest) (
	*arkchannelrpc.SetAutomaticChannelResponse, error) {

	manager := s.server.getArkChannelAutoManager()
	if manager == nil {
		return nil, status.Error(
			codes.Unavailable, "Ark channels are not ready",
		)
	}

	// Refuse to turn on what cannot work. Turning off needs no hub.
	if req.GetEnabled() {
		if err := manager.checkAdmission(ctx); err != nil {
			return nil, err
		}
	}
	if err := manager.setEnabled(ctx, req.GetEnabled()); err != nil {
		return nil, status.Errorf(codes.Internal, "store automatic "+
			"channel setting: %v", err)
	}
	resp, err := manager.status(ctx)
	if err != nil {
		return nil, status.Errorf(codes.Unavailable, "read automatic "+
			"channel status: %v", err)
	}

	return &arkchannelrpc.SetAutomaticChannelResponse{Status: resp}, nil
}

// GetAutomaticChannel reports the setting and what the daemon is doing.
func (s *arkChannelRPCServer) GetAutomaticChannel(ctx context.Context,
	_ *arkchannelrpc.GetAutomaticChannelRequest) (
	*arkchannelrpc.GetAutomaticChannelResponse, error) {

	// A daemon without channel support never gets a manager. Answer it
	// plainly, so that an app can hide the setting instead of retrying.
	if s.server.checkArkChannelConfig() != nil {
		off := &arkchannelrpc.AutomaticChannelStatus{
			State:              autoOff,
			RequiredBalanceSat: int64(autoChannelMinBalance),
		}

		//nolint:nilerr // Missing channel support is an answer.
		return &arkchannelrpc.GetAutomaticChannelResponse{
			Status: off,
		}, nil
	}
	manager := s.server.getArkChannelAutoManager()
	if manager == nil {
		return nil, status.Error(
			codes.Unavailable, "Ark channels are not ready",
		)
	}
	resp, err := manager.status(ctx)
	if err != nil {
		return nil, status.Errorf(codes.Unavailable, "read automatic "+
			"channel status: %v", err)
	}

	return &arkchannelrpc.GetAutomaticChannelResponse{Status: resp}, nil
}
