package lnruntime

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/btcsuite/btclog/v2"
	"github.com/lightninglabs/wavelength/arkchannel"
	clientdb "github.com/lightninglabs/wavelength/db"
	mailboxrpc "github.com/lightninglabs/wavelength/mailbox/rpc"
	"github.com/lightninglabs/wavelength/rpc/arkchannelrpc"
	"github.com/lightningnetwork/lnd/clock"
	lndfunding "github.com/lightningnetwork/lnd/funding"
	"github.com/lightningnetwork/lnd/input"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/stretchr/testify/require"
)

// closeSettleFunc is the client's ordinary OOR settlement callback.
type closeSettleFunc func(context.Context, arkchannel.ID, arkchannel.Terms,
	arkchannel.VTXOBinding, arkchannel.CooperativeCloseRequest,
	arkchannel.CooperativeClose) error

// inArkCloseHarness is one active channel between two composed native nodes,
// with durable stores, production close processes, and a loopback peer RPC.
type inArkCloseHarness struct {
	id arkchannel.ID

	hubStore    *clientdb.ArkChannelStoreDB
	clientStore *clientdb.ArkChannelStoreDB

	hubService    *arkchannel.Service
	clientService *arkchannel.Service

	hubClose    *HubCooperativeCloseProcess
	clientClose *ClientCooperativeCloseProcess

	// published counts force-close handoffs the client FSM requested.
	published atomic.Int32

	hub    *fundingFlowNode
	client *fundingFlowNode

	// outputFloor is the smallest VTXO the client knows the operator takes.
	outputFloor atomic.Int64

	// rejectOutputs, when set, is the hub's payout policy.
	rejectOutputs atomic.Pointer[outputPolicy]

	// rejectHubDelivery makes the hub's wallet disown its payout script.
	rejectHubDelivery atomic.Bool

	// hubSettled, when set, runs before the hub records a close.
	hubSettled func(context.Context, arkchannel.ID,
		arkchannel.CooperativeClose) error
}

// outputPolicy validates a cooperative close payout.
type outputPolicy func(arkchannel.CooperativeCloseProposal) error

// harnessActionExecutor dispatches the close actions to the production
// process and records, without executing, a force-close handoff.
type harnessActionExecutor struct {
	close     *cooperativeCloseActionExecutor
	published *atomic.Int32
}

// Execute dispatches one durable action.
func (e *harnessActionExecutor) Execute(ctx context.Context, id arkchannel.ID,
	action arkchannel.Action) error {

	if _, ok := action.(*arkchannel.PublishChannel); ok {
		e.published.Add(1)

		return nil
	}

	return e.close.Execute(ctx, id, action)
}

// newInArkCloseHarness activates one channel and wires both close processes.
// wrapPeer may replace the client's view of the hub, and settle is the
// client's OOR settlement.
func newInArkCloseHarness(t *testing.T, pendingID lndfunding.PendingChanID,
	settle closeSettleFunc,
	wrapPeer func(ProcessCooperativeClosePeer) ProcessCooperativeClosePeer,
) *inArkCloseHarness {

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

	clientArkKey := testIntentKey(t)
	hubArkKey := testIntentKey(t)
	operatorArkKey := testIntentKey(t)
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

	newStore := func() *clientdb.ArkChannelStoreDB {
		raw := clientdb.NewTestDB(t)

		return clientdb.NewStore(
			raw.DB, raw.Queries, raw.Backend(), btclog.Disabled,
		).NewArkChannelStore(clock.NewDefaultClock())
	}
	h := &inArkCloseHarness{
		id:          record.Snapshot.Terms.ID,
		hubStore:    newStore(),
		clientStore: newStore(),
		hub:         hub,
		client:      client,
	}
	_, err := h.hubStore.Create(t.Context(), flow.hubSink.record.Snapshot)
	require.NoError(t, err)
	_, err = h.clientStore.Create(
		t.Context(), flow.clientSink.record.Snapshot,
	)
	require.NoError(t, err)
	hubFSM, err := arkchannel.NewCoordinator(h.hubStore)
	require.NoError(t, err)
	clientFSM, err := arkchannel.NewCoordinator(h.clientStore)
	require.NoError(t, err)

	hubValidate := exactCooperativeCloseDeliveryValidator(
		request.HubDeliveryScript,
	)
	h.hubService, err = arkchannel.NewService(arkchannel.PartyHub, hubFSM)
	require.NoError(t, err)
	hubDelivery := &stableCooperativeCloseDelivery{
		script: request.HubDeliveryScript,
	}
	h.hubClose, err = NewHubCooperativeCloseProcess(
		HubCooperativeCloseConfig{
			Runtime: hub.runtime,
			Sink:    h.hubService,
			Signer: input.NewMockSigner(
				[]*btcec.PrivateKey{hubArkKey}, nil,
			),
			KeyDesc: keychain.KeyDescriptor{
				PubKey: hubArkKey.PubKey(),
			},
			Delivery: hubDelivery.CooperativeCloseDelivery,
			ValidateDelivery: func(ctx context.Context,
				id arkchannel.ID, script []byte) error {

				if h.rejectHubDelivery.Load() {
					return errors.New("hub payout script " +
						"is no longer wallet owned")
				}

				return hubValidate(ctx, id, script)
			},
			ValidateOutputs: func(
				p arkchannel.CooperativeCloseProposal) error {

				reject := h.rejectOutputs.Load()
				if reject != nil {
					return (*reject)(p)
				}

				return nil
			},
			ObserveOOR: func(context.Context, wire.OutPoint) (bool,
				error) {

				return true, nil
			},
			DefendOOR: func(context.Context, wire.OutPoint) error {
				return nil
			},
			Settled: func(ctx context.Context, id arkchannel.ID,
				settlement arkchannel.CooperativeClose) error {

				if h.hubSettled == nil {
					return nil
				}

				return h.hubSettled(ctx, id, settlement)
			},
		},
	)
	require.NoError(t, err)
	require.NoError(
		t,
		h.hubService.SetHandlers(
			arkchannel.ActionHandlers{
				Execute: (&cooperativeCloseActionExecutor{
					closer: h.hubClose,
				}).Execute,
			},
		),
	)
	hubRPC, err := NewPeerRPCServer(PeerRPCServerConfig{
		RemoteNode: record.Snapshot.Terms.ClientNodeKey,
		Service:    h.hubService,
		Close:      h.hubClose,
	})
	require.NoError(t, err)
	mux := mailboxrpc.NewServeMux()
	arkchannelrpc.RegisterArkChannelPeerServiceMailboxServer(mux, hubRPC)
	mailboxPeer, err := NewMailboxPeerClient(
		newLoopbackCooperativeCloseRPC(mux),
	)
	require.NoError(t, err)
	var peer ProcessCooperativeClosePeer = mailboxPeer
	if wrapPeer != nil {
		peer = wrapPeer(peer)
	}

	h.clientService, err = arkchannel.NewService(
		arkchannel.PartyClient, clientFSM,
	)
	require.NoError(t, err)
	clientDelivery := &stableCooperativeCloseDelivery{
		script: request.ClientDeliveryScript,
	}
	h.clientClose, err = NewClientCooperativeCloseProcess(
		ClientCooperativeCloseConfig{
			Runtime:  client.runtime,
			Sink:     h.clientService,
			Peer:     peer,
			Delivery: clientDelivery.CooperativeCloseDelivery,
			ValidateDelivery: exactCooperativeCloseDeliveryValidator( //nolint:ll
				request.ClientDeliveryScript,
			),
			Settle: settle,
			OutputFloor: func() (btcutil.Amount, error) {
				return btcutil.Amount(
					h.outputFloor.Load(),
				), nil
			},
		},
	)
	require.NoError(t, err)
	require.NoError(
		t,
		h.clientService.SetHandlers(
			arkchannel.ActionHandlers{
				Execute: (&harnessActionExecutor{
					close: &cooperativeCloseActionExecutor{
						closer: h.clientClose,
					},
					published: &h.published,
				}).Execute,
			},
		),
	)

	return h
}

// phases returns the durable client and hub phases.
func (h *inArkCloseHarness) phases(t *testing.T) (arkchannel.Phase,
	arkchannel.Phase) {

	t.Helper()

	client, err := h.clientStore.Get(t.Context(), h.id)
	require.NoError(t, err)
	hub, err := h.hubStore.Get(t.Context(), h.id)
	require.NoError(t, err)

	return client.Snapshot.Phase, hub.Snapshot.Phase
}
