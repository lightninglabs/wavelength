package lnruntime

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/psbt/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/btcsuite/btclog/v2"
	"github.com/lightninglabs/wavelength/arkchannel"
	clientdb "github.com/lightninglabs/wavelength/db"
	mailboxrpc "github.com/lightninglabs/wavelength/mailbox/rpc"
	"github.com/lightninglabs/wavelength/rpc/arkchannelrpc"
	"github.com/lightningnetwork/lnd/channeldb"
	"github.com/lightningnetwork/lnd/chanstate"
	"github.com/lightningnetwork/lnd/clock"
	lndfunding "github.com/lightningnetwork/lnd/funding"
	"github.com/lightningnetwork/lnd/graph/db/models"
	"github.com/lightningnetwork/lnd/htlcswitch"
	"github.com/lightningnetwork/lnd/input"
	"github.com/lightningnetwork/lnd/invoices"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/lightningnetwork/lnd/lnpeer"
	"github.com/lightningnetwork/lnd/lntest/mock"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/lnwallet"
	"github.com/lightningnetwork/lnd/lnwallet/chainfee"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/lightningnetwork/lnd/routing/route"
	"github.com/stretchr/testify/require"
)

const testFundingCapacity = btcutil.Amount(200_000)

type fundingFinalization struct {
	channelPoint wire.OutPoint
}

// fundingFlowNode contains one composed runtime and the callbacks used to
// observe native lnd funding and channel-link activation.
type fundingFlowNode struct {
	key      *btcec.PrivateKey
	db       *channeldb.DB
	runtime  *Runtime
	notifier *VirtualFundingNotifier
	peer     *Peer

	// outbox carries this node's messages to its peer.
	outbox *fundingFlowTransport

	finalized chan fundingFinalization
	links     chan *chanstate.OpenChannel
	failures  chan error
	intents   *staticIntentSource

	restoreAddsDisabled atomic.Bool
}

// fundingNegotiationSink models the already-tested durable channel FSM while
// this component test exercises the production native funding coordinator.
type fundingNegotiationSink struct {
	mu     sync.Mutex
	node   *fundingFlowNode
	party  arkchannel.Party
	record arkchannel.Record
}

// fundingFlowHub combines the real lnd responder with the fixture archive.
type fundingFlowHub struct {
	*NativeFundingEndpoint
	*noOpChannelRecoveryManager
}

// noOpChannelRecoveryManager satisfies composition in lnd-focused tests. The
// durable recovery archive and activation barrier are exercised separately.
type noOpChannelRecoveryManager struct{}

// ExportRecoveryPackage returns an unused package in these funding tests.
func (*noOpChannelRecoveryManager) ExportRecoveryPackage(context.Context,
	arkchannel.ID, arkchannel.Terms, arkchannel.VTXOBinding) (
	arkchannel.RecoveryPackage, error) {

	return arkchannel.RecoveryPackage{}, nil
}

// InstallRecoveryPackage accepts the unused package in these funding tests.
func (*noOpChannelRecoveryManager) InstallRecoveryPackage(context.Context,
	arkchannel.ID, arkchannel.Terms, arkchannel.VTXOBinding,
	arkchannel.RecoveryPackage) error {

	return nil
}

// activeFundingFlow is one fully activated unpublished channel and the two
// endpoint snapshots that authorized it.
type activeFundingFlow struct {
	hubChannel    *chanstate.OpenChannel
	clientChannel *chanstate.OpenChannel
	hubSink       *fundingNegotiationSink
	clientSink    *fundingNegotiationSink
}

// cooperativeCloseActionExecutor keeps this composed test focused on the
// direct-close actions while using the production process and services.
type cooperativeCloseActionExecutor struct {
	closer interface {
		NegotiateCooperativeClose(context.Context, arkchannel.ID,
			arkchannel.Terms, arkchannel.VTXOBinding,
			arkchannel.Backing,
			arkchannel.CooperativeCloseRequest) error

		PublishCooperativeClose(context.Context, arkchannel.ID,
			arkchannel.Terms, arkchannel.VTXOBinding,
			arkchannel.CooperativeClose) error

		FinalizeCooperativeClose(context.Context, arkchannel.ID,
			arkchannel.Terms, arkchannel.Backing,
			arkchannel.VTXOBinding,
			arkchannel.CooperativeCloseRequest,
			arkchannel.CooperativeClose) error
	}
	negotiations atomic.Uint32
}

// Execute dispatches the three durable cooperative-close actions.
func (e *cooperativeCloseActionExecutor) Execute(ctx context.Context,
	id arkchannel.ID, action arkchannel.Action) error {

	switch action := action.(type) {
	case *arkchannel.NegotiateCooperativeClose:
		e.negotiations.Add(1)

		return e.closer.NegotiateCooperativeClose(
			ctx, id, action.Terms, action.Source, action.Backing,
			action.Request,
		)

	case *arkchannel.PublishCooperativeClose:
		return e.closer.PublishCooperativeClose(
			ctx, id, action.Terms, action.Source, action.Close,
		)

	case *arkchannel.FinalizeCooperativeClose:
		return e.closer.FinalizeCooperativeClose(
			ctx, id, action.Terms, action.Backing, action.Source,
			action.Request, action.Close,
		)

	default:
		return fmt.Errorf("unexpected cooperative close action %T",
			action)
	}
}

// blockingCooperativeClosePublisher models the ordinary OOR completion barrier
// so the test can prove lnd remains open until replacement VTXOs finalize.
type blockingCooperativeClosePublisher struct {
	published chan arkchannel.CooperativeClose
	confirm   chan struct{}
}

// cooperativeCloseSigningOrder records which policy role signs the exact
// settlement transaction first.
type cooperativeCloseSigningOrder struct {
	mu    sync.Mutex
	calls []string
}

// recordingCooperativeCloseSigner wraps an ordinary lnd signer without
// changing any signing behavior.
type recordingCooperativeCloseSigner struct {
	input.Signer

	label string
	order *cooperativeCloseSigningOrder
}

// SignOutputRaw records the role and delegates the signature operation.
func (s *recordingCooperativeCloseSigner) SignOutputRaw(tx *wire.MsgTx,
	desc *input.SignDescriptor) (input.Signature, error) {

	s.order.mu.Lock()
	s.order.calls = append(s.order.calls, s.label)
	s.order.mu.Unlock()

	return s.Signer.SignOutputRaw(tx, desc)
}

// snapshot returns an isolated signing order.
func (o *cooperativeCloseSigningOrder) snapshot() []string {
	o.mu.Lock()
	defer o.mu.Unlock()

	return append([]string(nil), o.calls...)
}

// exactCooperativeCloseDeliveryValidator models a wallet ownership lookup for
// one expected payout script.
func exactCooperativeCloseDeliveryValidator(
	expected []byte) func(context.Context, arkchannel.ID, []byte) error {

	return func(_ context.Context, _ arkchannel.ID, script []byte) error {
		if !bytes.Equal(script, expected) {
			return fmt.Errorf("payout script is not wallet owned")
		}

		return nil
	}
}

// SettleCooperativeClose validates the exact OOR authorization and waits for
// the simulated durable OOR completion.
func (p *blockingCooperativeClosePublisher) SettleCooperativeClose(
	ctx context.Context, _ arkchannel.ID, _ arkchannel.Terms,
	_ arkchannel.VTXOBinding, _ arkchannel.CooperativeCloseRequest,
	settlement arkchannel.CooperativeClose) error {

	if settlement.TxID == (chainhash.Hash{}) {
		return fmt.Errorf("cooperative close OOR session ID is empty")
	}

	select {
	case p.published <- settlement:
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case <-p.confirm:
		return nil

	case <-ctx.Done():
		return ctx.Err()
	}
}

// GetChannel returns the intent checked before a negotiation attempt.
func (s *fundingNegotiationSink) GetChannel(_ context.Context,
	id arkchannel.ID) (arkchannel.Record, error) {

	s.mu.Lock()
	defer s.mu.Unlock()
	if id != s.record.Snapshot.Terms.ID {
		return arkchannel.Record{}, arkchannel.ErrNotFound
	}

	return s.record, nil
}

// Apply records funding facts and releases virtual confirmation only after
// both native lnd endpoints have finalized their initial commitments.
func (s *fundingNegotiationSink) Apply(_ context.Context, id arkchannel.ID,
	event arkchannel.Event) (arkchannel.Record, error) {

	s.mu.Lock()
	defer s.mu.Unlock()
	if id != s.record.Snapshot.Terms.ID {
		return arkchannel.Record{}, fmt.Errorf("unexpected channel ID")
	}

	snapshot := &s.record.Snapshot
	switch event := event.(type) {
	case *arkchannel.BackingSigned:
		backing := event.Backing.Clone()
		snapshot.Backing = &backing

	case *arkchannel.FundingFinalized:
		if event.Party == arkchannel.PartyClient {
			snapshot.ClientFinalized = true
		} else {
			snapshot.HubFinalized = true
		}
		if snapshot.ClientFinalized && snapshot.HubFinalized &&
			snapshot.Terms.Funder == s.party {

			snapshot.OORFinalized = true
			snapshot.ClientRecoveryReady = true
			snapshot.HubRecoveryReady = true
			if err := s.node.runtime.Funding().ConfirmBacking(
				snapshot.Backing.ChannelPoint.Hash,
			); err != nil {
				return arkchannel.Record{}, err
			}
		}

	case *arkchannel.OORFinalized:
		if event.SessionID != snapshot.Source.OORSessionID {
			return arkchannel.Record{}, fmt.Errorf("unexpected " +
				"OOR session")
		}
		snapshot.OORFinalized = true
		snapshot.ClientRecoveryReady = true
		snapshot.HubRecoveryReady = true
		if err := s.node.runtime.Funding().ConfirmBacking(
			snapshot.Backing.ChannelPoint.Hash,
		); err != nil {
			return arkchannel.Record{}, err
		}

	case *arkchannel.ChannelActive:
		snapshot.Phase = arkchannel.PhaseActive

	default:
		return arkchannel.Record{}, fmt.Errorf("unexpected channel "+
			"event %T", event)
	}
	s.record.Revision++

	return s.record, nil
}

// ApplyLocalEvent records one locally observed funding fact.
func (s *fundingNegotiationSink) ApplyLocalEvent(ctx context.Context,
	id arkchannel.ID, event arkchannel.Event) (arkchannel.Record, error) {

	return s.Apply(ctx, id, event)
}

// ApplyPeerEvent records one authenticated peer funding fact.
func (s *fundingNegotiationSink) ApplyPeerEvent(ctx context.Context,
	id arkchannel.ID, event arkchannel.Event) (arkchannel.Record, error) {

	return s.Apply(ctx, id, event)
}

// fundingFlowTransport preserves lnd wire ordering over an in-memory version
// of the application transport used between Wavelength and the swap server.
type fundingFlowTransport struct {
	remote *fundingFlowNode
	queue  chan []lnwire.Message

	// reestablishes feeds one goroutine that hands each
	// channel_reestablish to the remote in order, as the durable
	// ingress's per-channel lane does, retrying while the remote link
	// is rebuilt.
	reestablishes chan fundingFlowReestablish
	quit          chan struct{}
	wg            sync.WaitGroup
	stop          sync.Once

	// held models an offline receiver: admitted batches wait in pending,
	// as they would in the durable mailbox, until release.
	holdMu  sync.Mutex
	held    bool
	pending [][]lnwire.Message

	// plainReestablish and replyReestablish count the channel_reestablish
	// messages handed to the remote runtime.
	plainReestablish atomic.Int32
	replyReestablish atomic.Int32
}

// newFundingFlowTransport starts a FIFO delivery loop that models the
// production mailbox boundary: durable admission completes before the remote
// lnd subsystem handles the message.
func newFundingFlowTransport(remote *fundingFlowNode) *fundingFlowTransport {
	transport := &fundingFlowTransport{
		remote:        remote,
		queue:         make(chan []lnwire.Message, 100),
		reestablishes: make(chan fundingFlowReestablish, 100),
		quit:          make(chan struct{}),
	}
	transport.wg.Add(2)
	go transport.deliver()
	go transport.deliverReestablishes()

	return transport
}

// SendMessages admits one ordered message batch without synchronously calling
// into the remote lnd runtime.
func (t *fundingFlowTransport) SendMessages(_ bool,
	messages ...lnwire.Message) error {

	batch := append([]lnwire.Message(nil), messages...)

	t.holdMu.Lock()
	defer t.holdMu.Unlock()
	if t.held {
		t.pending = append(t.pending, batch)

		return nil
	}

	return t.enqueue(batch)
}

// enqueue hands one batch to the delivery loop.
func (t *fundingFlowTransport) enqueue(batch []lnwire.Message) error {
	select {
	case t.queue <- batch:
		return nil

	case <-t.quit:
		return fmt.Errorf("funding flow transport stopped")
	}
}

// hold keeps later batches from reaching the remote until release.
func (t *fundingFlowTransport) hold() {
	t.holdMu.Lock()
	defer t.holdMu.Unlock()

	t.held = true
}

// release delivers held batches in their admission order and resumes direct
// delivery.
func (t *fundingFlowTransport) release() error {
	t.holdMu.Lock()
	defer t.holdMu.Unlock()

	t.held = false
	for _, batch := range t.pending {
		if err := t.enqueue(batch); err != nil {
			return err
		}
	}
	t.pending = nil

	return nil
}

// heldReestablishes counts the channel_reestablish messages waiting for
// release.
func (t *fundingFlowTransport) heldReestablishes() int {
	t.holdMu.Lock()
	defer t.holdMu.Unlock()

	count := 0
	for _, batch := range t.pending {
		for _, message := range batch {
			switch message.(type) {
			case *lnwire.ChannelReestablish, *ReestablishReply:
				count++
			}
		}
	}

	return count
}

// Stop terminates the delivery loop.
func (t *fundingFlowTransport) Stop() {
	t.stop.Do(func() {
		close(t.quit)
		t.wg.Wait()
	})
}

// deliver handles admitted batches in FIFO order on the remote side.
func (t *fundingFlowTransport) deliver() {
	defer t.wg.Done()

	for {
		select {
		case messages := <-t.queue:
			if err := t.dispatch(messages...); err != nil {
				select {
				case t.remote.failures <- err:
				case <-t.quit:
				}
			}

		case <-t.quit:
			return
		}
	}
}

// dispatch routes funding messages to funding.Manager and commitment updates
// to the native channel link.
func (t *fundingFlowTransport) dispatch(messages ...lnwire.Message) error {
	for _, message := range messages {
		switch message := message.(type) {
		case *lnwire.OpenChannel, *lnwire.AcceptChannel,
			*lnwire.FundingCreated, *lnwire.FundingSigned,
			*lnwire.ChannelReady, *lnwire.Warning, *lnwire.Error:

			if err := t.remote.runtime.HandlePeerMessage(
				context.Background(), message, t.remote.peer,
			); err != nil {
				return err
			}

		case lnwire.LinkUpdater:
			if err := t.remote.runtime.HandleChannelMessage(
				message, t.remote.peer,
			); err != nil {
				return err
			}

		case *lnwire.ChannelReestablish:
			t.plainReestablish.Add(1)
			t.queueReestablish(message, false)

		case *ReestablishReply:
			t.replyReestablish.Add(1)
			t.queueReestablish(message.ChannelReestablish, true)

		case *lnwire.NodeAnnouncement1, *lnwire.ChannelAnnouncement1,
			*lnwire.ChannelUpdate1:

			// Private runtimes have no graph or gossiper.

		default:
			return fmt.Errorf("unexpected lnd message %T", message)
		}
	}

	return nil
}

// fail reports a delivery failure unless the transport is stopping.
func (t *fundingFlowTransport) fail(err error) {
	select {
	case t.remote.failures <- err:
	case <-t.quit:
	}
}

// fundingFlowReestablish is one channel_reestablish awaiting delivery.
type fundingFlowReestablish struct {
	message *lnwire.ChannelReestablish
	reply   bool
}

// queueReestablish hands one channel_reestablish to the ordered reestablish
// delivery loop, so it never blocks the loop for other messages.
func (t *fundingFlowTransport) queueReestablish(
	message *lnwire.ChannelReestablish, reply bool) {

	select {
	case t.reestablishes <- fundingFlowReestablish{message, reply}:
	case <-t.quit:
	}
}

// deliverReestablishes delivers queued reestablishes one at a time. Two
// reestablishes for one channel must not race inside the remote runtime,
// because production delivers them serially on the channel's lane.
func (t *fundingFlowTransport) deliverReestablishes() {
	defer t.wg.Done()

	for {
		select {
		case next := <-t.reestablishes:
			t.deliverReestablish(next.message, next.reply)

		case <-t.quit:
			return
		}
	}
}

// deliverReestablish models durable mailbox retry while the remote runtime is
// still rebuilding its link during a simultaneous restart.
func (t *fundingFlowTransport) deliverReestablish(
	message *lnwire.ChannelReestablish, reply bool) {

	deadline := time.After(5 * time.Second)
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()

	for {
		err := t.remote.runtime.HandleChannelReestablish(
			context.Background(), message, reply, t.remote.peer,
			func(*chanstate.OpenChannel) (LinkConfig, error) {
				cfg := testLinkConfig(
					t.remote.peer, t.remote.failures,
				)
				cfg.AddsDisabled = t.remote.
					restoreAddsDisabled.Load()

				return cfg, nil
			},
		)
		if err == nil {
			return
		}
		if !errors.Is(err, htlcswitch.ErrChannelLinkNotFound) {
			t.fail(err)

			return
		}

		select {
		case <-ticker.C:
		case <-deadline:
			t.fail(err)

			return

		case <-t.quit:
			return
		}
	}
}

// TestNativeFundingFlowPaysBothDirections proves the composed funding manager
// negotiates an unpublished channel and hands it to the same native links used
// by lnd's invoice and payment lifecycles.
func TestNativeFundingFlowPaysBothDirections(t *testing.T) {
	t.Parallel()

	alice := newFundingFlowNode(t, arkchannel.PartyClient)
	bob := newFundingFlowNode(t, arkchannel.PartyHub)
	connectFundingFlowNodes(t, alice, bob)
	require.NoError(t, alice.runtime.Start())
	require.NoError(t, bob.runtime.Start())
	t.Cleanup(func() {
		require.NoError(t, alice.runtime.Stop())
		require.NoError(t, bob.runtime.Stop())
	})

	pendingID := lndfunding.PendingChanID{1, 3, 3, 7}
	record := fundingIntentRecord(t, bob, alice, pendingID)
	flow := activateFundingFlowChannel(t, bob, alice, record)
	aliceSink := flow.clientSink
	bobSink := flow.hubSink
	require.NotNil(t, aliceSink.record.Snapshot.Backing)
	require.Equal(
		t, arkchannel.PhaseActive, aliceSink.record.Snapshot.Phase,
	)
	require.Equal(t, arkchannel.PhaseActive,
		bobSink.record.Snapshot.Phase)
	aliceChannel := flow.clientChannel
	bobChannel := flow.hubChannel
	require.Equal(
		t, aliceChannel.FundingOutpoint, bobChannel.FundingOutpoint,
	)
	for _, channel := range []*chanstate.OpenChannel{
		aliceChannel, bobChannel,
	} {
		require.Equal(
			t, nativeChannelDBType(channel.IsInitiator),
			channel.ChanType,
		)
		require.NoError(
			t, validateNativeChannelConfig(
				"local", channel.LocalChanCfg, channel.Capacity,
			),
		)
		require.NoError(
			t, validateNativeChannelConfig(
				"remote", channel.RemoteChanCfg,
				channel.Capacity,
			),
		)
	}
	require.False(t, aliceChannel.IsPending)
	require.False(t, bobChannel.IsPending)
	require.Positive(t, aliceChannel.LocalCommitment.LocalBalance)
	require.Zero(t, bobChannel.LocalCommitment.LocalBalance)
	bobLink, err := bob.runtime.GetLink(bobChannel.ShortChanID())
	require.NoError(t, err)
	require.Zero(t, bobLink.Bandwidth())
	aliceLink, err := alice.runtime.GetLink(aliceChannel.ShortChanID())
	require.NoError(t, err)
	require.GreaterOrEqual(
		t, aliceLink.Bandwidth(), lnwire.MilliSatoshi(30_000_000),
	)

	const firstAmount = lnwire.MilliSatoshi(30_000_000)
	payRuntimeInvoice(t, alice, bob, firstAmount, lntypes.Preimage{1, 2, 3})
	for _, node := range []*fundingFlowNode{alice, bob} {
		_, err := node.runtime.QuiesceChannel(
			t.Context(), aliceChannel.FundingOutpoint,
		)
		require.NoError(t, err)
	}
	alice.runtime.ResumeChannel(aliceChannel.FundingOutpoint)
	bob.runtime.ResumeChannel(bobChannel.FundingOutpoint)

	// Restart only Bob's link. Alice recycles its still-live link when the
	// mailbox delivers Bob's new channel_reestablish handshake.
	bob.runtime.RemoveLink(bobChannel.FundingOutpoint)
	restored, err := bob.runtime.RestorePeerLinks(
		bob.peer, func(*chanstate.OpenChannel) (LinkConfig, error) {
			return testLinkConfig(bob.peer, bob.failures), nil
		},
	)
	require.NoError(t, err)
	require.Len(t, restored, 1)
	recycleDeadline := time.After(5 * time.Second)
	recycleTicker := time.NewTicker(10 * time.Millisecond)
	defer recycleTicker.Stop()
	for {
		newAliceLink, linkErr := alice.runtime.GetLink(
			aliceChannel.ShortChanID(),
		)
		if linkErr == nil && newAliceLink != aliceLink {
			break
		}
		select {
		case failure := <-alice.failures:
			require.NoError(t, failure)

		case failure := <-bob.failures:
			require.NoError(t, failure)

		case <-recycleTicker.C:
		case <-recycleDeadline:
			t.Fatal("live peer did not recycle its channel link")
		}
	}

	const returnAmount = lnwire.MilliSatoshi(10_000_000)
	payRuntimeInvoice(
		t, bob, alice, returnAmount, lntypes.Preimage{7, 8, 9},
	)

	aliceClean, err := alice.runtime.QuiesceChannel(
		t.Context(), aliceChannel.FundingOutpoint,
	)
	require.NoError(t, err)
	bobClean, err := bob.runtime.QuiesceChannel(
		t.Context(), bobChannel.FundingOutpoint,
	)
	require.NoError(t, err)
	require.Equal(t, aliceClean.ChannelPoint, bobClean.ChannelPoint)
	require.Equal(t, aliceClean.LocalBalance, bobClean.RemoteBalance)
	require.Equal(t, aliceClean.RemoteBalance, bobClean.LocalBalance)
	require.Equal(t, aliceClean.Capacity, bobClean.Capacity)
	require.Equal(
		t, aliceClean.CommitmentHeight, bobClean.CommitmentHeight,
	)
}

// TestCleanChannelSnapshotRestoresFunderCommitmentFee verifies a zero-fee Ark
// close returns lnd's reserved commitment fee and anchors to the Ark funder.
func TestCleanChannelSnapshotRestoresFunderCommitmentFee(t *testing.T) {
	t.Parallel()
	hub := newFundingFlowNode(t, arkchannel.PartyHub)
	client := newFundingFlowNode(
		t, arkchannel.PartyClient,
	)
	connectFundingFlowNodes(t, hub, client)
	require.NoError(t, hub.runtime.Start())
	require.NoError(t, client.runtime.Start())
	t.Cleanup(func() {
		require.NoError(t, hub.runtime.Stop())
		require.NoError(t, client.runtime.Stop())
	})

	record := fundingIntentRecord(
		t, hub, client, lndfunding.PendingChanID{9, 1, 1},
	)
	flow := activateFundingFlowChannel(
		t, hub, client, record,
	)

	hubClean, err := hub.runtime.QuiesceChannel(
		t.Context(), flow.hubChannel.FundingOutpoint,
	)
	require.NoError(t, err)
	clientClean, err := client.runtime.QuiesceChannel(
		t.Context(), flow.clientChannel.FundingOutpoint,
	)
	require.NoError(t, err)

	assertCleanChannelAllocation(
		t, hub.runtime, flow.hubChannel, hubClean,
	)
	assertCleanChannelAllocation(
		t, client.runtime, flow.clientChannel, clientClean,
	)
	require.Equal(
		t, hubClean.LocalBalance,
		clientClean.RemoteBalance,
	)
	require.Equal(
		t, hubClean.RemoteBalance,
		clientClean.LocalBalance,
	)

	require.Zero(t, hubClean.LocalBalance)
	require.Equal(
		t, testFundingCapacity, hubClean.RemoteBalance,
	)
}

// assertCleanChannelAllocation pins lnd's commitment accounting against the
// zero-fee balances returned to Ark.
func assertCleanChannelAllocation(t *testing.T, runtime *Runtime,
	state *chanstate.OpenChannel, clean CleanChannelState) {

	t.Helper()

	persisted, err := runtime.cfg.DB.ChannelStateDB().FetchChannel(
		state.FundingOutpoint,
	)
	require.NoError(t, err)
	require.Equal(t, state.IsInitiator, persisted.IsInitiator)
	require.True(t, persisted.ChanType.HasAnchors())
	snapshot := persisted.Snapshot()
	require.Positive(t, snapshot.CommitFee)
	funderCredit := snapshot.CommitFee + 2*lnwallet.AnchorSize
	expectedLocal := snapshot.LocalBalance.ToSatoshis()
	expectedRemote := snapshot.RemoteBalance.ToSatoshis()
	if persisted.IsInitiator {
		expectedLocal += funderCredit
	} else {
		expectedRemote += funderCredit
	}

	require.Equal(t, expectedLocal, clean.LocalBalance)
	require.Equal(t, expectedRemote, clean.RemoteBalance)
	require.Equal(t, snapshot.Capacity, clean.Capacity)
	require.Equal(t, clean.Capacity,
		clean.LocalBalance+clean.RemoteBalance)
	require.Equal(t, persisted.IsInitiator, clean.LocalInitiator)
}

// TestQuiesceChannelDrainsHTLC proves LND's flush barrier waits for settlement
// and restores traffic when the caller cancels before a clean commitment.
func TestQuiesceChannelDrainsHTLC(t *testing.T) {
	t.Parallel()

	hub := newFundingFlowNode(t, arkchannel.PartyHub)
	client := newFundingFlowNode(t, arkchannel.PartyClient)
	connectFundingFlowNodes(t, hub, client)
	require.NoError(t, hub.runtime.Start())
	require.NoError(t, client.runtime.Start())
	t.Cleanup(func() {
		require.NoError(t, hub.runtime.Stop())
		require.NoError(t, client.runtime.Stop())
	})
	record := fundingIntentRecord(
		t, hub, client, lndfunding.PendingChanID{3, 1, 9, 2},
	)
	flow := activateFundingFlowChannel(t, hub, client, record)
	payRuntimeInvoice(t, client, hub, 30_000_000, lntypes.Preimage{4, 3, 2})
	hubNode := &NativeNode{
		runtime: hub.runtime, peer: hub.peer,
		cfg: NativeNodeConfig{
			Party:         arkchannel.PartyHub,
			RemoteNodeKey: client.key.PubKey(),
			Chain: fixedHeightChain{
				height: 800_000,
			},
			IdentityKey: keychain.KeyDescriptor{
				PubKey: hub.key.PubKey(),
			},
		},
	}
	clientNode := &NativeNode{runtime: client.runtime}
	preimage := lntypes.Preimage{3, 1, 9, 2}
	require.NoError(
		t,
		clientNode.AddHoldInvoice(
			t.Context(), preimage.Hash(), 10_000,
		),
	)
	t.Cleanup(func() {
		_ = clientNode.CancelInvoice(t.Context(), preimage.Hash())
	})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, err := hubNode.PayInvoiceResult(
			ctx, flow.hubSink.record, preimage.Hash(), 10_000,
		)
		result <- err
	}()
	_, err := clientNode.WaitInvoiceAcceptedChannel(ctx, preimage.Hash())
	require.NoError(t, err)

	closeCtx, closeCancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer closeCancel()
	point := flow.hubChannel.FundingOutpoint
	_, err = hub.runtime.QuiesceChannel(closeCtx, point)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	_, err = hub.runtime.cleanChannelState(point)
	require.Error(t, err, "durable HTLCs must also block offline close")
	link, err := hub.runtime.GetLink(flow.hubChannel.ShortChanID())
	require.NoError(t, err)
	require.False(t, link.IsFlushing(htlcswitch.Incoming))
	require.False(t, link.IsFlushing(htlcswitch.Outgoing))

	// A durable close owns a separate hold. Neither a timed-out retry
	// nor cleanup of an ordinary flush can release it.
	for range 2 {
		drainCtx, cancel := context.WithTimeout(
			ctx, 20*time.Millisecond,
		)
		_, err := hub.runtime.quiesceChannel(drainCtx, point, true)
		cancel()
		require.ErrorIs(t, err, context.DeadlineExceeded)
		hub.runtime.ResumeChannel(point)
		require.True(t, link.IsFlushing(htlcswitch.Incoming))
		require.True(t, link.IsFlushing(htlcswitch.Outgoing))
	}

	require.NoError(t, clientNode.SettleHoldInvoice(ctx, preimage))
	select {
	case err := <-result:
		require.NoError(t, err)

	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	clean, err := hub.runtime.QuiesceChannel(ctx, point)
	require.NoError(t, err)
	require.Equal(t, clean.Capacity, clean.LocalBalance+clean.RemoteBalance)
	require.True(t, link.IsFlushing(htlcswitch.Incoming))
	require.True(t, link.IsFlushing(htlcswitch.Outgoing))
}

// TestQuiesceChannelWithStoppedLink proves cooperative close does not depend
// on a link callback after the link has stopped servicing callback requests.
func TestQuiesceChannelWithStoppedLink(t *testing.T) {
	t.Parallel()

	hub := newFundingFlowNode(t, arkchannel.PartyHub)
	client := newFundingFlowNode(t, arkchannel.PartyClient)
	connectFundingFlowNodes(t, hub, client)
	require.NoError(t, hub.runtime.Start())
	require.NoError(t, client.runtime.Start())
	t.Cleanup(func() {
		require.NoError(t, hub.runtime.Stop())
		require.NoError(t, client.runtime.Stop())
	})

	record := fundingIntentRecord(
		t, hub, client, lndfunding.PendingChanID{7, 3, 1, 8},
	)
	flow := activateFundingFlowChannel(t, hub, client, record)
	link, err := hub.runtime.GetLink(flow.hubChannel.ShortChanID())
	require.NoError(t, err)
	stoppable, ok := link.(interface{ Stop() })
	require.True(t, ok)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	// Occupy the real message loop without sending any updates. The
	// atomic hold and then the shutdown signal must both leave the
	// balance reader waiting until this already-admitted work finishes.
	entered, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	err = link.OnFlushedOnce(ctx, func() {
		close(entered)
		<-release
	})
	require.NoError(t, err)
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	point := flow.hubChannel.FundingOutpoint
	assertWaiting := func() {
		t.Helper()
		short, cancel := context.WithTimeout(ctx, 25*time.Millisecond)
		defer cancel()

		_, err := hub.runtime.quiesceChannel(short, point, true)
		require.ErrorIs(t, err, context.DeadlineExceeded)
	}
	assertWaiting()
	stopped := make(chan struct{})
	go func() {
		stoppable.Stop()
		close(stopped)
	}()
	err = link.OnFlushedOnce(ctx, func() {})
	require.ErrorIs(t, err, htlcswitch.ErrLinkShuttingDown)
	assertWaiting()
	unblock()
	select {
	case <-stopped:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}

	clean, err := hub.runtime.quiesceChannel(ctx, point, true)
	require.NoError(t, err)
	require.Equal(t, flow.hubChannel.Capacity, clean.Capacity)

	hub.runtime.RemoveLink(flow.hubChannel.FundingOutpoint)
	restored, err := hub.runtime.QuiesceChannel(
		ctx, flow.hubChannel.FundingOutpoint,
	)
	require.NoError(t, err)
	require.Equal(t, clean, restored)
}

// TestNativeFundingFlowRestoresQuiescedLinks proves a restart in any durable
// cooperative-close phase installs both links with new HTLC adds disabled.
func TestNativeFundingFlowRestoresQuiescedLinks(t *testing.T) {
	t.Parallel()

	hub := newFundingFlowNode(t, arkchannel.PartyHub)
	client := newFundingFlowNode(t, arkchannel.PartyClient)
	connectFundingFlowNodes(t, hub, client)
	require.NoError(t, hub.runtime.Start())
	require.NoError(t, client.runtime.Start())
	t.Cleanup(func() {
		require.NoError(t, hub.runtime.Stop())
		require.NoError(t, client.runtime.Stop())
	})

	record := fundingIntentRecord(
		t, hub, client, lndfunding.PendingChanID{8, 1, 7, 2},
	)
	flow := activateFundingFlowChannel(t, hub, client, record)
	hub.restoreAddsDisabled.Store(true)
	client.restoreAddsDisabled.Store(true)
	client.runtime.RemoveLink(flow.clientChannel.FundingOutpoint)
	active, err := client.runtime.Funding().ChannelActive(
		t.Context(), flow.clientSink.record.Snapshot.Terms,
		*flow.clientSink.record.Snapshot.Backing,
	)
	require.NoError(t, err)
	require.False(
		t, active,
		"an open database row without a link is not payment-ready",
	)

	restored, err := client.runtime.RestorePeerLinks(
		client.peer,
		func(*chanstate.OpenChannel) (LinkConfig, error) {
			cfg := testLinkConfig(client.peer, client.failures)
			cfg.ShouldHoldExternalClose = func(
				point wire.OutPoint) (bool, error) {

				target := flow.clientChannel.FundingOutpoint

				return point == target, nil
			}

			return cfg, nil
		},
	)
	require.NoError(t, err)
	require.Len(t, restored, 1)

	require.Eventually(t, func() bool {
		for _, node := range []*fundingFlowNode{hub, client} {
			channels, err := node.db.ChannelStateDB().
				FetchAllOpenChannels()
			if err != nil || len(channels) != 1 {
				return false
			}
			link, err := node.runtime.GetLink(
				channels[0].ShortChanID(),
			)
			if err != nil ||
				!link.IsFlushing(htlcswitch.Incoming) ||
				!link.IsFlushing(htlcswitch.Outgoing) {
				return false
			}
		}

		return true
	}, 5*time.Second, 10*time.Millisecond)

	active, err = client.runtime.Funding().ChannelActive(
		t.Context(), flow.clientSink.record.Snapshot.Terms,
		*flow.clientSink.record.Snapshot.Backing,
	)
	require.NoError(t, err)
	require.False(
		t, active,
		"a quiesced link is registered but not forwarding-eligible",
	)

	client.runtime.ResumeChannel(flow.clientChannel.FundingOutpoint)
	link, err := client.runtime.GetLink(flow.clientChannel.ShortChanID())
	require.NoError(t, err)
	require.True(t, link.IsFlushing(htlcswitch.Incoming))
	require.True(t, link.IsFlushing(htlcswitch.Outgoing))

	// A replayed abort cannot release the restored authorization. A
	// durable unsigned abort, on the other hand, restores this link.
	activeRecord := flow.clientSink.record
	sink := &archivedCloseSink{record: activeRecord}
	endpoint := &coopCloseEndpoint{
		runtime: client.runtime, sink: sink,
	}
	sink.record.Snapshot.Phase = arkchannel.PhaseCoopClosing
	sink.record.Snapshot.CooperativeClose = &arkchannel.CooperativeClose{}
	resume := func() error {
		return endpoint.resumeAbortedClose(
			t.Context(), activeRecord.Snapshot.Terms.ID,
			*activeRecord.Snapshot.Backing,
		)
	}
	require.Error(t, resume())
	require.True(t, link.IsFlushing(htlcswitch.Incoming))
	require.True(t, link.IsFlushing(htlcswitch.Outgoing))
	sink.record = activeRecord
	require.NoError(t, resume())
	require.Eventually(t, func() bool {
		active, err := client.runtime.Funding().ChannelActive(
			t.Context(), flow.clientSink.record.Snapshot.Terms,
			*flow.clientSink.record.Snapshot.Backing,
		)

		return err == nil && active
	}, 5*time.Second, 10*time.Millisecond)
}

// TestRestorePeerLinksIsolatesChannelFailures verifies one channel's broken
// application config does not roll back another restored link for its peer.
func TestRestorePeerLinksIsolatesChannelFailures(t *testing.T) {
	t.Parallel()

	hub := newFundingFlowNode(t, arkchannel.PartyHub)
	client := newFundingFlowNode(t, arkchannel.PartyClient)
	connectFundingFlowNodes(t, hub, client)
	require.NoError(t, hub.runtime.Start())
	require.NoError(t, client.runtime.Start())
	t.Cleanup(func() {
		require.NoError(t, hub.runtime.Stop())
		require.NoError(t, client.runtime.Stop())
	})

	first := activateFundingFlowChannel(
		t, hub, client,
		fundingIntentRecord(
			t, hub, client, lndfunding.PendingChanID{4, 1},
		),
	)
	_ = awaitFinalized(t, hub, nil)
	_ = awaitFinalized(t, client, nil)
	secondRecord := fundingIntentRecord(
		t, hub, client, lndfunding.PendingChanID{4, 2},
	)
	secondRecord.Snapshot.Terms.ID[0] = 2
	secondRecord.Snapshot.Terms.ReservedSCID = lnwire.ShortChannelID{
		BlockHeight: 16_000_001,
		TxIndex:     2,
	}.ToUint64()
	secondRecord.Snapshot.Source = testIntentBinding(
		t, secondRecord.Snapshot.Terms, testFundingCapacity+1_000, 1,
	)
	second := activateFundingFlowChannel(t, hub, client, secondRecord)

	failedPoint := first.clientChannel.FundingOutpoint
	healthyPoint := second.clientChannel.FundingOutpoint
	client.runtime.RemoveLink(failedPoint)
	client.runtime.RemoveLink(healthyPoint)

	restored, err := client.runtime.RestorePeerLinks(
		client.peer,
		func(state *chanstate.OpenChannel) (LinkConfig, error) {
			if state.FundingOutpoint == failedPoint {
				return LinkConfig{}, fmt.Errorf("damaged " +
					"channel config")
			}

			return testLinkConfig(client.peer, client.failures), nil
		},
	)
	var restoreErr *PeerLinkRestoreError
	require.ErrorAs(t, err, &restoreErr)
	require.Len(t, restoreErr.Failures, 1)
	require.Equal(t, failedPoint, restoreErr.Failures[0].ChannelPoint)
	require.Len(t, restored, 1)
	require.Equal(
		t, healthyPoint, restored[0].StateSnapshot().ChannelPoint,
	)

	_, err = client.runtime.GetLink(second.clientChannel.ShortChanID())
	require.NoError(t, err)
	_, err = client.runtime.GetLink(first.clientChannel.ShortChanID())
	require.ErrorIs(t, err, htlcswitch.ErrChannelLinkNotFound)
}

// TestNativeFundingFlowInArkCooperativeClose proves an active unpublished
// channel can carry payments in both directions and then settle its clean lnd
// balances with an ordinary OOR package over the channel VTXO's 3-of-3 path.
// The backing channel point never becomes an input to the close package.
func TestNativeFundingFlowInArkCooperativeClose(t *testing.T) {
	t.Parallel()

	hub := newFundingFlowNode(t, arkchannel.PartyHub)
	client := newFundingFlowNode(t, arkchannel.PartyClient)
	connectFundingFlowNodes(t, hub, client)
	require.NoError(t, hub.runtime.Start())
	require.NoError(t, client.runtime.Start())
	t.Cleanup(func() {
		require.NoError(t, hub.runtime.Stop())
		require.NoError(t, client.runtime.Stop())
	})

	clientArkKey := testIntentKey(t)
	hubArkKey := testIntentKey(t)
	operatorArkKey := testIntentKey(t)
	pendingID := lndfunding.PendingChanID{4, 8, 1, 5}
	record := fundingIntentRecord(t, hub, client, pendingID)
	record.Snapshot.Terms.VTXO.ClientArkKey = compressedIntentKey(
		clientArkKey,
	)
	record.Snapshot.Terms.VTXO.HubArkKey = compressedIntentKey(hubArkKey)
	record.Snapshot.Terms.VTXO.ArkOperatorKey = compressedIntentKey(
		operatorArkKey,
	)
	record.Snapshot.Source = testIntentBinding(
		t, record.Snapshot.Terms, testFundingCapacity+1_000, 1,
	)
	request := arkchannel.CooperativeCloseRequest{
		Initiator:            arkchannel.PartyClient,
		ClientDeliveryScript: client.key.PubKey().SerializeCompressed(),
		HubDeliveryScript:    hub.key.PubKey().SerializeCompressed(),
	}
	flow := activateFundingFlowChannel(t, hub, client, record)
	channelPoint := flow.hubChannel.FundingOutpoint
	require.Equal(t, channelPoint, flow.clientChannel.FundingOutpoint)
	require.Zero(t, flow.hubChannel.LocalCommitment.LocalBalance)
	require.Positive(t, flow.clientChannel.LocalCommitment.LocalBalance)

	payRuntimeInvoice(
		t, client, hub, lnwire.MilliSatoshi(30_000_000),
		lntypes.Preimage{1, 4, 1, 5},
	)
	payRuntimeInvoice(
		t, hub, client, lnwire.MilliSatoshi(10_000_000),
		lntypes.Preimage{9, 2, 6, 5},
	)

	hubRawStore := clientdb.NewTestDB(t)
	clientRawStore := clientdb.NewTestDB(t)
	hubStore := clientdb.NewStore(
		hubRawStore.DB, hubRawStore.Queries, hubRawStore.Backend(),
		btclog.Disabled,
	).NewArkChannelStore(clock.NewDefaultClock())
	clientStore := clientdb.NewStore(
		clientRawStore.DB, clientRawStore.Queries,
		clientRawStore.Backend(), btclog.Disabled,
	).NewArkChannelStore(clock.NewDefaultClock())
	_, err := hubStore.Create(t.Context(), flow.hubSink.record.Snapshot)
	require.NoError(t, err)
	_, err = clientStore.Create(
		t.Context(), flow.clientSink.record.Snapshot,
	)
	require.NoError(t, err)
	hubFSM, err := arkchannel.NewCoordinator(hubStore)
	require.NoError(t, err)
	clientFSM, err := arkchannel.NewCoordinator(clientStore)
	require.NoError(t, err)

	signingOrder := &cooperativeCloseSigningOrder{}
	publisher := &blockingCooperativeClosePublisher{
		published: make(chan arkchannel.CooperativeClose, 1),
		confirm:   make(chan struct{}),
	}
	defended := make(chan wire.OutPoint, 1)
	var observations atomic.Int32
	hubDelivery := &stableCooperativeCloseDelivery{
		script: request.HubDeliveryScript,
	}
	hubService, err := arkchannel.NewService(arkchannel.PartyHub, hubFSM)
	require.NoError(t, err)
	hubClose, err := NewHubCooperativeCloseProcess(
		HubCooperativeCloseConfig{
			Runtime: hub.runtime,
			Sink:    hubService,
			Signer: &recordingCooperativeCloseSigner{
				Signer: input.NewMockSigner(
					[]*btcec.PrivateKey{hubArkKey}, nil,
				),
				label: "hub",
				order: signingOrder,
			},
			KeyDesc: keychain.KeyDescriptor{
				PubKey: hubArkKey.PubKey(),
			},
			Delivery: hubDelivery.CooperativeCloseDelivery,
			ValidateDelivery: exactCooperativeCloseDeliveryValidator( //nolint:ll
				request.HubDeliveryScript,
			),
			ObserveOOR: func(context.Context, wire.OutPoint) (bool,
				error) {

				observations.Add(1)

				return true, nil
			},
			DefendOOR: func(_ context.Context,
				outpoint wire.OutPoint) error {

				defended <- outpoint

				return nil
			},
		},
	)
	require.NoError(t, err)
	hubActionExecutor := &cooperativeCloseActionExecutor{
		closer: hubClose,
	}
	require.NoError(
		t,
		hubService.SetHandlers(
			arkchannel.ActionHandlers{
				Execute: hubActionExecutor.Execute,
			},
		),
	)
	hubRPC, err := NewPeerRPCServer(PeerRPCServerConfig{
		RemoteNode: record.Snapshot.Terms.ClientNodeKey,
		Service:    hubService,
		Close:      hubClose,
	})
	require.NoError(t, err)
	mux := mailboxrpc.NewServeMux()
	arkchannelrpc.RegisterArkChannelPeerServiceMailboxServer(mux, hubRPC)
	mailboxPeer, err := NewMailboxPeerClient(
		newLoopbackCooperativeCloseRPC(mux),
	)
	require.NoError(t, err)
	lossyPeer := &lossyCooperativeClosePeer{
		ProcessCooperativeClosePeer: mailboxPeer,
		loseBegin:                   true,
		loseComplete:                true,
		failPublish:                 true,
		losePublish:                 true,
	}
	clientDelivery := &stableCooperativeCloseDelivery{
		script: request.ClientDeliveryScript,
	}
	clientService, err := arkchannel.NewService(
		arkchannel.PartyClient, clientFSM,
	)
	require.NoError(t, err)
	clientClose, err := NewClientCooperativeCloseProcess(
		ClientCooperativeCloseConfig{
			Runtime:  client.runtime,
			Sink:     clientService,
			Peer:     lossyPeer,
			Delivery: clientDelivery.CooperativeCloseDelivery,
			ValidateDelivery: exactCooperativeCloseDeliveryValidator( //nolint:ll
				request.ClientDeliveryScript,
			),
			Settle: publisher.SettleCooperativeClose,
			OutputFloor: func() (btcutil.Amount, error) {
				return 0, nil
			},
		},
	)
	require.NoError(t, err)
	require.NoError(
		t,
		clientService.SetHandlers(
			arkchannel.ActionHandlers{
				Execute: (&cooperativeCloseActionExecutor{
					closer: clientClose,
				}).Execute,
			},
		),
	)

	_, err = clientClose.RequestCooperativeClose(
		t.Context(), record.Snapshot.Terms.ID,
	)
	require.ErrorContains(t, err, "lost begin response")
	require.Equal(t, 1, clientDelivery.callCount())
	untouched, err := hubStore.Get(t.Context(), record.Snapshot.Terms.ID)
	require.NoError(t, err)
	require.Equal(t, arkchannel.PhaseActive, untouched.Snapshot.Phase)
	require.Nil(t, untouched.Snapshot.CooperativeCloseRequest)
	require.Zero(
		t, hubActionExecutor.negotiations.Load(),
		"quoting payout terms must not quiesce a link",
	)

	_, err = clientClose.RequestCooperativeClose(
		t.Context(), record.Snapshot.Terms.ID,
	)
	require.ErrorContains(t, err, "lost complete response")
	require.Equal(t, 2, clientDelivery.callCount())

	// The client received nothing, but the hub must already hold the
	// exact hub authorization. OOR signing cannot start until the client
	// recovers it and completes the durable acknowledgement barrier.
	hubCompleted, err := hubStore.Get(
		t.Context(), record.Snapshot.Terms.ID,
	)
	require.NoError(t, err)
	clientWaiting, err := clientStore.Get(
		t.Context(), record.Snapshot.Terms.ID,
	)
	require.NoError(t, err)
	require.NotNil(t, hubCompleted.Snapshot.CooperativeClose)
	require.Equal(
		t, arkchannel.PhaseCoopClosing, hubCompleted.Snapshot.Phase,
	)
	require.Nil(t, clientWaiting.Snapshot.CooperativeClose)
	require.Equal(
		t, []string{"hub", "hub"},
		signingOrder.snapshot(),
	)
	select {
	case <-publisher.published:
		t.Fatal("cooperative close OOR started before client recovery")

	default:
	}

	// Each step normally finishes within seconds. The limit only has to
	// catch a hang, so leave room for the race detector on a busy machine.
	const closeTimeout = time.Minute

	closeResult := make(chan error, 1)
	go func() {
		_, closeErr := clientClose.RequestCooperativeClose(
			t.Context(), record.Snapshot.Terms.ID,
		)
		closeResult <- closeErr
	}()

	var settlement arkchannel.CooperativeClose
	select {
	case settlement = <-publisher.published:
	case err := <-closeResult:
		require.NoError(t, err)
		t.Fatal("cooperative close completed without OOR settlement")

	case <-time.After(closeTimeout):
		t.Fatal("timeout waiting for cooperative OOR settlement")
	}
	require.Equal(
		t, []string{"hub", "hub"},
		signingOrder.snapshot(),
	)
	require.NoError(
		t, settlement.Validate(
			record.Snapshot.Terms, *record.Snapshot.Source, request,
		),
	)
	_, _, err = settlement.Signatures()
	require.NoError(t, err)
	require.NotEqual(t, channelPoint.Hash, settlement.TxID)

	// OOR submission has started, but lnd must retain both open-channel
	// records until the OOR actor reports durable completion.
	for _, node := range []*fundingFlowNode{hub, client} {
		_, err := node.db.ChannelStateDB().FetchChannel(channelPoint)
		require.NoError(t, err)
	}
	hubSigned, err := hubStore.Get(t.Context(), record.Snapshot.Terms.ID)
	require.NoError(t, err)
	clientSigned, err := clientStore.Get(
		t.Context(), record.Snapshot.Terms.ID,
	)
	require.NoError(t, err)
	require.Equal(
		t, arkchannel.PhaseCoopCloseSigned, hubSigned.Snapshot.Phase,
	)
	require.Equal(
		t, arkchannel.PhaseCoopCloseSigned, clientSigned.Snapshot.Phase,
	)

	close(publisher.confirm)
	select {
	case err := <-closeResult:
		require.ErrorContains(t, err, "publish interruption")

	case <-time.After(closeTimeout):
		t.Fatal("timeout finalizing cooperative OOR close")
	}
	clientPublished, err := clientStore.Get(
		t.Context(), record.Snapshot.Terms.ID,
	)
	require.NoError(t, err)
	require.Equal(
		t, arkchannel.PhaseCoopClosePublished,
		clientPublished.Snapshot.Phase,
	)
	hubWaiting, err := hubStore.Get(
		t.Context(), record.Snapshot.Terms.ID,
	)
	require.NoError(t, err)
	require.Equal(
		t, arkchannel.PhaseCoopCloseSigned, hubWaiting.Snapshot.Phase,
	)
	for _, node := range []*fundingFlowNode{hub, client} {
		_, err := node.db.ChannelStateDB().FetchChannel(channelPoint)
		require.NoError(t, err)
	}

	// The hub recovers its own terminal OOR result before the client
	// retries.
	hubRecovered, err := hubService.ResumeChannelAction(
		t.Context(), record.Snapshot.Terms.ID,
	)
	require.NoError(t, err)
	require.Equal(t, arkchannel.PhaseClosed, hubRecovered.Snapshot.Phase)
	require.Equal(t, 2, clientDelivery.callCount())
	_, err = clientClose.RequestCooperativeClose(
		t.Context(), record.Snapshot.Terms.ID,
	)
	require.ErrorContains(t, err, "lost archival reply")
	hubArchived, err := hubStore.Get(t.Context(), record.Snapshot.Terms.ID)
	require.NoError(t, err)
	require.Equal(t, arkchannel.PhaseClosed, hubArchived.Snapshot.Phase)
	closed, err := clientClose.RequestCooperativeClose(
		t.Context(), record.Snapshot.Terms.ID,
	)
	require.NoError(t, err)
	require.Equal(t, arkchannel.PhaseClosed, closed.Snapshot.Phase)
	require.EqualValues(t, 1, observations.Load())

	for party, state := range map[arkchannel.Party]struct {
		node  *fundingFlowNode
		store *clientdb.ArkChannelStoreDB
	}{
		arkchannel.PartyHub: {
			node: hub, store: hubStore,
		},
		arkchannel.PartyClient: {
			node: client, store: clientStore,
		},
	} {
		closedRecord, err := state.store.Get(
			t.Context(), record.Snapshot.Terms.ID,
		)
		require.NoError(t, err)
		require.Equal(
			t, arkchannel.PhaseClosed, closedRecord.Snapshot.Phase,
		)
		_, err = state.node.db.ChannelStateDB().FetchChannel(
			channelPoint,
		)
		require.ErrorIs(t, err, channeldb.ErrChannelNotFound)
		closedChannel, err := state.node.db.
			ChannelStateDB().
			FetchClosedChannel(&channelPoint)
		require.NoError(t, err)
		require.Equal(
			t, channeldb.CooperativeClose, closedChannel.CloseType,
		)
		require.Equal(t, settlement.TxID, closedChannel.ClosingTXID)
		expectedBalance := settlement.Proposal.ClientBalance
		if party == arkchannel.PartyHub {
			expectedBalance = settlement.Proposal.HubBalance
		}
		require.Equal(t, expectedBalance, closedChannel.SettledBalance)
	}
	expectedHubReplacement, err := settlement.ReplacementOutPoint(
		record.Snapshot.Terms, *record.Snapshot.Source, request,
		arkchannel.PartyHub,
	)
	require.NoError(t, err)
	_, err = hubService.ApplyLocalEvent(
		t.Context(), record.Snapshot.Terms.ID,
		&arkchannel.SourceSpent{
			OutPoint:     record.Snapshot.Source.OutPoint,
			SpendingTxID: chainhash.Hash{9, 9, 9},
		},
	)
	require.NoError(t, err)
	select {
	case outpoint := <-defended:
		require.Equal(t, expectedHubReplacement, outpoint)

	case <-time.After(time.Second):
		t.Fatal("hub replacement was not defended")
	}
	_ = clientService
}

// TestNativeFundingFlowPromotesClientVTXO proves the same prepared-OOR flow
// opens a client-funded channel with all initial liquidity on the client side.
func TestNativeFundingFlowPromotesClientVTXO(t *testing.T) {
	t.Parallel()
	testNativeFundingFlowPromotesClientVTXO(t)
}

// testNativeFundingFlowPromotesClientVTXO exercises ordinary wallet-VTXO
// promotion across both native endpoints.
func testNativeFundingFlowPromotesClientVTXO(t *testing.T) {
	t.Helper()

	hub := newFundingFlowNode(t, arkchannel.PartyHub)
	client := newFundingFlowNode(t, arkchannel.PartyClient)
	connectFundingFlowNodes(t, hub, client)
	require.NoError(t, hub.runtime.Start())
	require.NoError(t, client.runtime.Start())
	t.Cleanup(func() {
		require.NoError(t, hub.runtime.Stop())
		require.NoError(t, client.runtime.Stop())
	})

	pendingID := lndfunding.PendingChanID{7, 2, 0, 4}
	record := fundingIntentRecord(t, hub, client, pendingID)
	record.Snapshot.Terms.Capacity = testFundingCapacity
	record.Snapshot.Source = testIntentBinding(
		t, record.Snapshot.Terms, testFundingCapacity+1_000, 1,
	)
	hub.intents.record = record
	client.intents.record = record

	hubSink := &fundingNegotiationSink{
		node: hub, party: arkchannel.PartyHub, record: record,
	}
	clientSink := &fundingNegotiationSink{
		node: client, party: arkchannel.PartyClient, record: record,
	}
	hubEndpoint, err := NewNativeFundingEndpoint(
		arkchannel.PartyHub, hub.runtime.Funding(),
		input.NewMockSigner(
			[]*btcec.PrivateKey{hub.key}, nil,
		),
		keychain.KeyDescriptor{
			PubKey: hub.key.PubKey(),
		}, hubSink,
	)
	require.NoError(t, err)
	clientEndpoint, err := NewNativeFundingEndpoint(
		arkchannel.PartyClient, client.runtime.Funding(),
		input.NewMockSigner(
			[]*btcec.PrivateKey{client.key}, nil,
		),
		keychain.KeyDescriptor{
			PubKey: client.key.PubKey(),
		}, clientSink,
	)
	require.NoError(t, err)
	archive := &noOpChannelRecoveryManager{}
	negotiator, err := NewChannelNegotiator(
		clientEndpoint, fundingFlowHub{hubEndpoint, archive},
		client.peer, archive,
	)
	require.NoError(t, err)
	require.NoError(
		t,
		negotiator.NegotiateChannel(
			t.Context(), record.Snapshot.Terms.ID,
			record.Snapshot.Terms, *record.Snapshot.Source,
		),
	)

	hubChannel := awaitLink(t, hub)
	clientChannel := awaitLink(t, client)
	require.Equal(
		t, clientChannel.FundingOutpoint, hubChannel.FundingOutpoint,
	)
	require.Positive(t, clientChannel.LocalCommitment.LocalBalance)
	require.Zero(t, hubChannel.LocalCommitment.LocalBalance)
}

// activateFundingFlowChannel negotiates and activates one native lnd channel
// against the exact prepared OOR channel-policy output in record.
func activateFundingFlowChannel(t *testing.T, hub, client *fundingFlowNode,
	record arkchannel.Record) activeFundingFlow {

	t.Helper()

	hub.intents.record = record
	client.intents.record = record
	hubSink := &fundingNegotiationSink{
		node: hub, party: arkchannel.PartyHub, record: record,
	}
	clientSink := &fundingNegotiationSink{
		node: client, party: arkchannel.PartyClient, record: record,
	}
	hubEndpoint, err := NewNativeFundingEndpoint(
		arkchannel.PartyHub, hub.runtime.Funding(),
		input.NewMockSigner(
			[]*btcec.PrivateKey{hub.key}, nil,
		),
		keychain.KeyDescriptor{
			PubKey: hub.key.PubKey(),
		}, hubSink,
	)
	require.NoError(t, err)
	clientEndpoint, err := NewNativeFundingEndpoint(
		arkchannel.PartyClient, client.runtime.Funding(),
		input.NewMockSigner(
			[]*btcec.PrivateKey{client.key}, nil,
		),
		keychain.KeyDescriptor{
			PubKey: client.key.PubKey(),
		}, clientSink,
	)
	require.NoError(t, err)
	archive := &noOpChannelRecoveryManager{}
	negotiator, err := NewChannelNegotiator(
		clientEndpoint, fundingFlowHub{hubEndpoint, archive},
		client.peer, archive,
	)
	require.NoError(t, err)
	require.NoError(
		t,
		negotiator.NegotiateChannel(
			t.Context(), record.Snapshot.Terms.ID,
			record.Snapshot.Terms, *record.Snapshot.Source,
		),
	)
	require.Equal(t, arkchannel.PhaseActive, hubSink.record.Snapshot.Phase)
	require.Equal(
		t, arkchannel.PhaseActive, clientSink.record.Snapshot.Phase,
	)
	hubChannel := awaitLink(t, hub)
	clientChannel := awaitLink(t, client)
	require.Equal(
		t, hubChannel.FundingOutpoint, clientChannel.FundingOutpoint,
	)
	require.False(t, hubChannel.IsPending)
	require.False(t, clientChannel.IsPending)

	return activeFundingFlow{
		hubChannel:    hubChannel,
		clientChannel: clientChannel,
		hubSink:       hubSink,
		clientSink:    clientSink,
	}
}

// TestNativeFundingCancellationAfterFinalization proves a prepared OOR
// transfer can abort after both lnd databases persist the channel but before
// Ark commits it.
func TestNativeFundingCancellationAfterFinalization(t *testing.T) {
	t.Parallel()

	alice := newFundingFlowNode(t, arkchannel.PartyClient)
	bob := newFundingFlowNode(t, arkchannel.PartyHub)
	connectFundingFlowNodes(t, alice, bob)
	require.NoError(t, alice.runtime.Start())
	require.NoError(t, bob.runtime.Start())
	t.Cleanup(func() {
		require.NoError(t, alice.runtime.Stop())
		require.NoError(t, bob.runtime.Stop())
	})

	pendingID := lndfunding.PendingChanID{8, 6, 7, 5}
	record := fundingIntentRecord(t, bob, alice, pendingID)
	alice.intents.record = record
	bob.intents.record = record

	flow, err := alice.runtime.Funding().OpenChannel(FundingOpenRequest{
		Peer:             alice.peer,
		PendingChannelID: pendingID,
		Capacity:         testFundingCapacity,
		PushAmount:       record.Snapshot.Terms.InitialPushAmount(),
	})
	require.NoError(t, err)
	packet := awaitFundingPSBT(t, flow)
	funding, _ := completeChannelBacking(
		t, packet, record, bob, alice,
	)
	require.NoError(t, bob.runtime.Funding().RegisterBacking(funding))
	require.NoError(
		t, alice.runtime.Funding().FinalizeBacking(
			pendingID, packet, funding,
		),
	)
	_ = awaitFinalized(t, alice, flow.Errors)
	_ = awaitFinalized(t, bob, nil)

	channelPoint := wire.OutPoint{
		Hash:  funding.Transaction.TxHash(),
		Index: funding.OutputIndex,
	}
	for _, node := range []*fundingFlowNode{alice, bob} {
		require.NoError(
			t, node.runtime.Funding().CancelBacking(
				pendingID, &channelPoint, nil,
			),
		)
		_, err := node.db.ChannelStateDB().FetchChannel(channelPoint)
		require.ErrorIs(t, err, channeldb.ErrChannelNotFound)
		_, err = node.db.ChannelStateDB().FetchClosedChannel(
			&channelPoint,
		)
		require.NoError(t, err)
		require.NoError(
			t, node.runtime.Funding().CancelBacking(
				pendingID, &channelPoint, nil,
			),
		)
		require.Error(
			t, node.runtime.Funding().ConfirmBacking(
				channelPoint.Hash,
			),
		)
	}
}

// newFundingFlowNode constructs one runtime before its transport-backed peer
// is connected.
func newFundingFlowNode(t *testing.T,
	localParty arkchannel.Party) *fundingFlowNode {

	t.Helper()

	nodeKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	db, err := clientdb.OpenChannelDB(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, db.Close())
	})
	node := &fundingFlowNode{
		key:       nodeKey,
		db:        db,
		finalized: make(chan fundingFinalization, 1),
		links:     make(chan *chanstate.OpenChannel, 1),
		failures:  make(chan error, 2),
		intents:   &staticIntentSource{},
	}
	baseNotifier := newRuntimeNotifier(800_000)
	node.notifier, err = NewVirtualFundingNotifier(baseNotifier)
	require.NoError(t, err)
	keyRing := &mock.SecretKeyRing{RootKey: nodeKey}
	walletController := &mock.WalletController{RootKey: nodeKey}
	signer := mock.NewSingleSigner(nodeKey)
	intentAcceptor, err := NewIntentAcceptor(localParty, node.intents)
	require.NoError(t, err)
	node.runtime, err = NewRuntime(RuntimeConfig{
		DB:           db,
		Chain:        fixedHeightChain{height: 800_000},
		Notifier:     node.notifier,
		OnionKey:     &keychain.PrivKeyECDH{PrivKey: nodeKey},
		Signer:       signer,
		FeeEstimator: chainfee.NewStaticEstimator(1_250, 253),
		WitnessBeacon: &runtimeWitnessBeacon{
			cache: db.NewWitnessCache(),
		},
		SelfNode: route.NewVertex(nodeKey.PubKey()),
		Funding: &FundingConfig{
			WalletController: walletController,
			KeyRing:          keyRing,
			NetParams:        &chaincfg.RegressionNetParams,
			IdentityKey: keychain.KeyDescriptor{
				KeyLocator: keychain.KeyLocator{
					Family: keychain.KeyFamilyNodeKey,
				},
				PubKey: nodeKey.PubKey(),
			},
			ChannelAcceptor: intentAcceptor,
			RoutingPolicy: models.ForwardingPolicy{
				MinHTLCOut:    1,
				TimeLockDelta: 18,
			},
			NotifyWhenOnline: func(_ [33]byte,
				peerChan chan<- lnpeer.Peer) {

				peerChan <- node.peer
			},
			WatchNewChannel: func(*chanstate.OpenChannel,
				*btcec.PublicKey) error {

				return nil
			},
			NotifyPendingOpen: func(channelPoint wire.OutPoint,
				_ *chanstate.OpenChannel, _ *btcec.PublicKey) {

				node.finalized <- fundingFinalization{
					channelPoint: channelPoint,
				}
			},
		},
	})
	require.NoError(t, err)

	return node
}

// connectFundingFlowNodes creates each endpoint's view of the single logical
// peer and installs newly opened channels into its native switch.
func connectFundingFlowNodes(t *testing.T, alice, bob *fundingFlowNode) {
	t.Helper()

	alice.peer = newFundingFlowPeer(t, alice, bob)
	bob.peer = newFundingFlowPeer(t, bob, alice)
}

// newFundingFlowPeer adapts one side of the direct application transport.
func newFundingFlowPeer(t *testing.T, local, remote *fundingFlowNode) *Peer {
	t.Helper()

	transport := newFundingFlowTransport(remote)
	t.Cleanup(transport.Stop)
	local.outbox = transport

	var peer *Peer
	peer, err := NewPeer(PeerConfig{
		RemoteKey: remote.key.PubKey(),
		Transport: transport,
		AddChannel: func(channel *lnpeer.NewChannel,
			_ <-chan struct{}) error {

			_, err := local.runtime.AddLink(
				channel.OpenChannel,
				testLinkConfig(peer, local.failures),
			)
			if err != nil {
				return err
			}
			local.links <- channel.OpenChannel

			return nil
		},
	})
	require.NoError(t, err)

	return peer
}

// awaitFundingPSBT waits until lnd has negotiated both multisig keys and asks
// Ark to construct the external backing transaction.
func awaitFundingPSBT(t *testing.T, flow *FundingFlow) *psbt.Packet {
	t.Helper()

	for {
		select {
		case update := <-flow.Updates:
			psbtUpdate := update.GetPsbtFund()
			if psbtUpdate == nil {
				continue
			}
			packet, err := psbt.NewFromRawBytes(
				bytes.NewReader(psbtUpdate.Psbt), false,
			)
			require.NoError(t, err)

			return packet

		case err := <-flow.Errors:
			require.NoError(t, err)

		case <-time.After(10 * time.Second):
			t.Fatal("timeout waiting for lnd funding PSBT")
		}
	}
}

// fundingIntentRecord binds the lnd node and materialization keys to one exact
// prepared OOR output.
func fundingIntentRecord(t *testing.T, hub, client *fundingFlowNode,
	pendingID lndfunding.PendingChanID) arkchannel.Record {

	t.Helper()

	record, _ := testExplicitFundingRecord(t)
	record.Snapshot.Terms.PendingChannelID = pendingID
	record.Snapshot.Terms.Capacity = testFundingCapacity
	record.Snapshot.Terms.HubNodeKey = compressedIntentKey(hub.key)
	record.Snapshot.Terms.ClientNodeKey = compressedIntentKey(client.key)
	record.Snapshot.Terms.VTXO.HubChannelKey = compressedIntentKey(hub.key)
	record.Snapshot.Terms.VTXO.ClientChannelKey = compressedIntentKey(
		client.key,
	)
	record.Snapshot.Source = testIntentBinding(
		t, record.Snapshot.Terms, testFundingCapacity+1_000, 1,
	)

	return record
}

// completeChannelBacking has both parties validate their local lnd funding
// reservation, then signs the real channel-policy VTXO spend.
func completeChannelBacking(t *testing.T, packet *psbt.Packet,
	record arkchannel.Record, hub,
	client *fundingFlowNode) (VirtualFunding, arkchannel.Backing) {

	t.Helper()
	terms := record.Snapshot.Terms
	template, err := arkchannel.NewBackingTemplate(
		packet, terms, *record.Snapshot.Source,
	)
	require.NoError(t, err)

	for _, node := range []*fundingFlowNode{hub, client} {
		expected, err := node.runtime.Funding().ExpectedFundingOutput(
			terms.PendingChannelID,
		)
		require.NoError(t, err)
		require.NoError(t, template.ValidateFundingOutput(expected))
	}

	sign := func(party arkchannel.Party,
		key *btcec.PrivateKey) input.Signature {

		desc, err := template.SignDescriptor(
			terms, party, keychain.KeyDescriptor{
				PubKey: key.PubKey(),
			},
		)
		require.NoError(t, err)
		sig, err := input.NewMockSigner(
			[]*btcec.PrivateKey{key}, nil,
		).SignOutputRaw(template.Packet().UnsignedTx, desc)
		require.NoError(t, err)

		return sig
	}
	backing, err := template.Complete(
		terms, *record.Snapshot.Source,
		sign(arkchannel.PartyClient, client.key),
		sign(arkchannel.PartyHub, hub.key),
	)
	require.NoError(t, err)
	funding, err := virtualFundingFromBacking(terms, backing)
	require.NoError(t, err)

	return funding, backing
}

// awaitFinalized waits for lnd's commitment-signature safety barrier.
func awaitFinalized(t *testing.T, node *fundingFlowNode,
	fundingErrors <-chan error) fundingFinalization {

	t.Helper()

	select {
	case pendingID := <-node.finalized:
		return pendingID

	case err := <-node.failures:
		require.NoError(t, err)

	case err := <-fundingErrors:
		require.NoError(t, err)

	case <-time.After(10 * time.Second):
		t.Fatal("timeout waiting for lnd funding finalization")
	}

	return fundingFinalization{}
}

// awaitLink waits until funding.Manager hands the open channel to the peer.
func awaitLink(t *testing.T, node *fundingFlowNode) *chanstate.OpenChannel {
	t.Helper()

	select {
	case channel := <-node.links:
		return channel

	case err := <-node.failures:
		require.NoError(t, err)

	case <-time.After(10 * time.Second):
		t.Fatal("timeout waiting for lnd channel link")
	}

	return nil
}

// payRuntimeInvoice sends a fixed one-hop payment through lnd's native
// control tower, switch, channel links, and invoice registry.
func payRuntimeInvoice(t *testing.T, payer, payee *fundingFlowNode,
	amount lnwire.MilliSatoshi, preimage lntypes.Preimage) {

	t.Helper()

	_, err := payee.runtime.Invoices().AddInvoice(
		t.Context(), &invoices.Invoice{
			CreationDate: time.Now(),
			Terms: invoices.ContractTerm{
				FinalCltvDelta:  18,
				Expiry:          time.Hour,
				PaymentPreimage: &preimage,
				Value:           amount,
				Features:        emptyFeatureVector(),
			},
		}, preimage.Hash(),
	)
	require.NoError(t, err)

	channels, err := payer.db.ChannelStateDB().FetchAllOpenChannels()
	require.NoError(t, err)
	require.Len(t, channels, 1)
	scid := channels[0].ShortChanID().ToUint64()
	// Link replacement completes before its channel_reestablish handshake.
	// Wait for native eligibility rather than dispatching into that gap.
	require.Eventually(t, func() bool {
		link, err := payer.runtime.GetLink(channels[0].ShortChanID())

		return err == nil && link.EligibleToForward()
	}, 5*time.Second, 10*time.Millisecond)
	paymentRoute := &route.Route{
		TotalTimeLock: 800_040,
		TotalAmount:   amount,
		SourcePubKey:  route.NewVertex(payer.key.PubKey()),
		Hops: []*route.Hop{
			{
				PubKeyBytes: route.NewVertex(
					payee.key.PubKey(),
				),
				ChannelID:        scid,
				OutgoingTimeLock: 800_040,
				AmtToForward:     amount,
				LegacyPayload:    true,
			},
		},
	}

	result := make(chan error, 1)
	go func() {
		attempt, sendErr := payer.runtime.Payments().SendToOperator(
			t.Context(), preimage.Hash(), paymentRoute, nil,
		)
		if sendErr == nil && attempt.Settle == nil {
			sendErr = fmt.Errorf("payment attempt did not settle")
		}
		result <- sendErr
	}()

	select {
	case err := <-result:
		require.NoError(t, err)

	case err := <-payer.failures:
		require.NoError(t, err)

	case err := <-payee.failures:
		require.NoError(t, err)

	case <-time.After(10 * time.Second):
		t.Fatal("native lnd channel payment did not complete")
	}

	assertInvoiceSettled(t, payee.runtime, preimage.Hash())
}
