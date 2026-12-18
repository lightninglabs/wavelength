package waved

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/btcsuite/btclog/v2"
	"github.com/lightninglabs/wavelength/arkchannel"
	"github.com/lightninglabs/wavelength/arkchannel/oorbridge"
	"github.com/lightninglabs/wavelength/channelruntime"
	"github.com/lightninglabs/wavelength/db"
	"github.com/lightninglabs/wavelength/lnruntime"
	"github.com/lightningnetwork/lnd/clock"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/stretchr/testify/require"
)

// testPrePONROORController returns one configured abort result.
type testPrePONROORController struct {
	aborts int
	result oorbridge.TerminalResult
}

// ValidatePreparedOOR accepts a fixture already validated by the FSM.
func (*testPrePONROORController) ValidatePreparedOOR(context.Context,
	arkchannel.Terms, arkchannel.VTXOBinding) error {

	return nil
}

// AbortPreparedOORResult records one definitive pre-PONR abort.
func (c *testPrePONROORController) AbortPreparedOORResult(context.Context,
	arkchannel.ID, arkchannel.Terms, arkchannel.VTXOBinding, string) (
	oorbridge.TerminalResult, error) {

	c.aborts++

	return c.result, nil
}

// TestMaintainPrePONRExpiresAbsentPreparation proves an armed request releases
// its durable FSM reservation without selecting replacement wallet inputs.
func TestMaintainPrePONRExpiresAbsentPreparation(t *testing.T) {
	t.Parallel()

	now := time.Unix(10_000, 0).UTC()
	controller, coordinator, terms, closeStore := testPrePONRController(
		t, now, oorbridge.PreparationLookup{
			Status: oorbridge.PreparationAbsent,
		},
	)
	defer closeStore()

	record, err := coordinator.Request(t.Context(), terms)
	require.NoError(t, err)
	_, _, err = coordinator.Apply(
		t.Context(), terms.ID, &arkchannel.OORPreparationStarted{},
	)
	require.NoError(t, err)
	require.True(t, record.PrePONRStartedAt.IsZero())
	record, _, err = coordinator.Apply(
		t.Context(), terms.ID, &arkchannel.ExpirePrePONR{
			Reason: arkChannelPrePONRExpiryReason,
		},
	)
	require.NoError(t, err)
	require.Equal(t, arkchannel.PhaseCancelling, record.Snapshot.Phase)

	err = controller.maintainPrePONRChannels(
		t.Context(), nil, now.Add(defaultArkChannelPrePONRTimeout),
	)
	require.NoError(t, err)
	record, err = coordinator.Get(t.Context(), terms.ID)
	require.NoError(t, err)
	require.Equal(t, arkchannel.PhaseFailed, record.Snapshot.Phase)
	require.Equal(t, arkChannelPrePONRExpiryReason,
		record.Snapshot.Failure)
}

// TestMaintainPrePONRRecoversThenAbortsPreparedOOR proves restart maintenance
// binds the deterministic winner before recording its authoritative abort.
func TestMaintainPrePONRRecoversThenAbortsPreparedOOR(t *testing.T) {
	t.Parallel()

	now := time.Unix(20_000, 0).UTC()
	terms := testPrePONRTerms(t)
	binding := testPrePONRBinding(t, terms)
	controller, coordinator, _, closeStore := testPrePONRController(
		t, now, oorbridge.PreparationLookup{
			Status: oorbridge.PreparationPrepared, Binding: binding,
		},
	)
	defer closeStore()
	resultController, ok :=
		controller.prePONROOR.(*testPrePONROORController)
	require.True(t, ok)

	_, err := coordinator.Request(t.Context(), terms)
	require.NoError(t, err)
	_, _, err = coordinator.Apply(
		t.Context(), terms.ID, &arkchannel.OORPreparationStarted{},
	)
	require.NoError(t, err)
	pending, actions, err := coordinator.Apply(
		t.Context(), terms.ID, &arkchannel.Fail{
			Reason: "interrupted",
		},
	)
	require.NoError(t, err)
	require.Empty(t, actions)
	require.Equal(t, arkchannel.PhaseCancelling, pending.Snapshot.Phase)

	err = controller.maintainPrePONRChannels(
		t.Context(), nil, now.Add(defaultArkChannelPrePONRTimeout),
	)
	require.NoError(t, err)
	record, err := coordinator.Get(t.Context(), terms.ID)
	require.NoError(t, err)
	require.Equal(t, arkchannel.PhaseCancelling, record.Snapshot.Phase)
	require.NotNil(t, record.Snapshot.Source)
	require.True(t, record.Snapshot.OORAborted)
	require.Equal(t, 1, resultController.aborts)
}

// TestDeliveryAfterMaterialization verifies a previously accepted invoice can
// still identify its channel while lnd resolves the commitment on chain.
func TestDeliveryAfterMaterialization(t *testing.T) {
	t.Parallel()

	store, coordinator := testArkChannelResumeStore(t, t.TempDir())
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	terms := testPrePONRTerms(t)
	client, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	hub, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	copy(
		terms.VTXO.ClientChannelKey[:],
		client.PubKey().SerializeCompressed(),
	)
	copy(terms.VTXO.HubChannelKey[:], hub.PubKey().SerializeCompressed())
	active := persistClientActiveRecord(t, coordinator, terms, client, hub)
	cfg := channelruntime.EndpointConfig{
		Store: store.NewArkChannelStore(clock.NewDefaultClock()),
	}
	controller := &ClientArkChannelController{
		Endpoint: channelruntime.NewStubEndpoint(
			arkchannel.PartyClient, cfg, channelruntime.Keys{},
			coordinator, nil, nil,
		),
	}
	scid := lnwire.NewShortChanIDFromInt(terms.ReservedSCID)
	for _, event := range []arkchannel.Event{
		&arkchannel.Materialize{},
		&arkchannel.BackingObserved{
			TxID: active.Snapshot.Backing.ChannelPoint.Hash,
		},
		&arkchannel.ChannelClosed{},
	} {
		_, _, err := coordinator.Apply(t.Context(), terms.ID, event)
		require.NoError(t, err)
		record, err := controller.deliveringChannel(t.Context(), scid)
		require.NoError(t, err)
		require.Equal(t, terms.ID, record.Snapshot.Terms.ID)
	}
	scid.TxIndex++
	_, err = controller.deliveringChannel(t.Context(), scid)
	require.ErrorIs(t, err, arkchannel.ErrNotFound)
}

// testPrePONRController constructs a SQL-backed coordinator at a stable time.
func testPrePONRController(t *testing.T, now time.Time,
	lookup oorbridge.PreparationLookup) (*ClientArkChannelController,
	*arkchannel.Coordinator, arkchannel.Terms, func()) {

	t.Helper()
	raw, err := db.NewStoreFromConfig(
		db.DefaultConfig(
			t.TempDir(),
		),
		btclog.Disabled,
	)
	require.NoError(t, err)
	testClock := clock.NewTestClock(now)
	channelStore := raw.NewArkChannelStore(testClock)
	coordinator, err := arkchannel.NewCoordinator(channelStore)
	require.NoError(t, err)
	resultController := &testPrePONROORController{
		result: oorbridge.TerminalResult{
			Aborted: true, Reason: arkChannelPrePONRExpiryReason,
		},
	}
	ep := channelruntime.NewStubEndpoint(
		arkchannel.PartyClient,
		channelruntime.EndpointConfig{
			Clock: testClock, Log: btclog.Disabled,
		},
		channelruntime.Keys{}, coordinator, nil, nil,
	)
	controller := &ClientArkChannelController{
		Endpoint:   ep,
		prePONROOR: resultController,
		cfg: ClientArkChannelControllerConfig{
			LookupOOR: func(context.Context, arkchannel.Terms,
				btcutil.Amount) (oorbridge.PreparationLookup,
				error) {

				return lookup, nil
			},
		},
	}

	return controller, coordinator, testPrePONRTerms(t), func() {
		require.NoError(t, raw.Close())
	}
}

type arkChannelResumeInventory struct {
	arkchannel.Store
	records []arkchannel.Record
	err     error
}

func (s arkChannelResumeInventory) ListNonTerminal(context.Context) (
	[]arkchannel.Record, error) {

	return s.records, s.err
}

func testArkChannelResumeStore(t *testing.T,
	dir string) (*db.Store, *arkchannel.Coordinator) {

	t.Helper()
	raw, err := db.NewStoreFromConfig(
		db.DefaultConfig(dir), btclog.Disabled,
	)
	require.NoError(t, err)
	coordinator, err := arkchannel.NewCoordinator(
		raw.NewArkChannelStore(
			clock.NewDefaultClock(),
		),
	)
	require.NoError(t, err)

	return raw, coordinator
}

// testPrePONRTerms creates valid client-funded promotion terms.
func testPrePONRTerms(t *testing.T) arkchannel.Terms {
	t.Helper()

	newKey := func() [33]byte {
		privateKey, err := btcec.NewPrivateKey()
		require.NoError(t, err)
		var key [33]byte
		copy(key[:], privateKey.PubKey().SerializeCompressed())

		return key
	}

	return arkchannel.Terms{
		ID: arkchannel.ID{
			1,
			2,
			3,
		}, Kind: arkchannel.KindPromotion,
		Funder: arkchannel.PartyClient,
		PendingChannelID: [32]byte{
			4,
			5,
			6,
		},
		ReservedSCID: lnwire.ShortChannelID{
			BlockHeight: 16_000_000, TxIndex: 1,
		}.ToUint64(),
		Capacity:      100_000,
		ClientNodeKey: newKey(),
		HubNodeKey:    newKey(),
		VTXO: arkchannel.VTXOTerms{
			ClientArkKey: newKey(), HubArkKey: newKey(),
			ArkOperatorKey: newKey(), ClientChannelKey: newKey(),
			HubChannelKey: newKey(), FunderKey: newKey(),
			ChannelDelay: 144, FunderDelay: 576, MinExitDelay: 144,
		},
	}
}

// testPrePONRBinding creates the exact prepared channel-policy output.
func testPrePONRBinding(t *testing.T,
	terms arkchannel.Terms) arkchannel.VTXOBinding {

	t.Helper()
	policy, pkScript, err := terms.VTXO.Artifacts()
	require.NoError(t, err)
	tx := wire.NewMsgTx(2)
	tx.AddTxIn(&wire.TxIn{PreviousOutPoint: wire.OutPoint{
		Hash: chainhash.Hash{10},
	}})
	tx.AddTxOut(&wire.TxOut{Value: int64(
		terms.Capacity + arkchannel.DefaultBackingFee,
	), PkScript: pkScript})
	var raw bytes.Buffer
	require.NoError(t, tx.Serialize(&raw))
	sessionID := [32]byte(tx.TxHash())

	return arkchannel.VTXOBinding{
		OORSessionID: sessionID,
		OutPoint: wire.OutPoint{
			Hash: chainhash.Hash(sessionID),
		},
		Amount:         terms.Capacity + arkchannel.DefaultBackingFee,
		ArkTransaction: raw.Bytes(), PolicyTemplate: policy,
		PkScript: pkScript,
	}
}

var _ prePONRResultController = (*testPrePONROORController)(nil)

// bindingPeer accepts the remote half of a prepared OOR binding.
type bindingPeer struct {
	lnruntime.ProcessFundingPeer

	binds int
}

// BindPreparedOOR records one remote binding.
func (p *bindingPeer) BindPreparedOOR(context.Context, arkchannel.ID,
	arkchannel.VTXOBinding) (arkchannel.Record, error) {

	p.binds++

	return arkchannel.Record{}, nil
}

// TestPrePONRReaperSkipsRunningPreparation proves the pre-PONR reaper does
// not fail a row whose preparation is still running. If the lease elapses
// after StartOORPreparation but before the source is bound, the lookup sees
// no preparation yet. Failing the row then strands the inputs the running
// call is about to lock, and leaves the hub row it binds in Negotiating.
func TestPrePONRReaperSkipsRunningPreparation(t *testing.T) {
	t.Parallel()

	now := time.Unix(30_000, 0).UTC()
	controller, coordinator, terms, closeStore := testPrePONRController(
		t, now, oorbridge.PreparationLookup{
			Status: oorbridge.PreparationAbsent,
		},
	)
	defer closeStore()
	binding := testPrePONRBinding(t, terms)
	service, err := arkchannel.NewService(
		arkchannel.PartyClient, coordinator, arkchannel.ActionHandlers{
			Execute: func(context.Context, arkchannel.ID,
				arkchannel.Action) error {

				return nil
			},
			ValidatePreparedOOR: func(context.Context,
				arkchannel.Terms,
				arkchannel.VTXOBinding) error {

				return nil
			},
		},
	)
	require.NoError(t, err)
	peer := &bindingPeer{}
	controller.remote = peer
	controller.cfg.PrepareOOR = func(ctx context.Context,
		_ arkchannel.Terms, _ btcutil.Amount) (arkchannel.VTXOBinding,
		error) {

		// The lease elapses while the operator prepares the OOR.
		err := controller.maintainPrePONRChannels(
			ctx, service, now.Add(defaultArkChannelPrePONRTimeout),
		)
		if err != nil {
			return arkchannel.VTXOBinding{}, err
		}

		return binding, nil
	}

	_, err = service.RegisterPromotion(t.Context(), terms)
	require.NoError(t, err)
	require.NoError(
		t,
		controller.prepareAndBind(
			t.Context(), service, terms,
		),
	)
	record, err := coordinator.Get(t.Context(), terms.ID)
	require.NoError(t, err)
	require.Equal(t, arkchannel.PhaseNegotiating, record.Snapshot.Phase)
	require.NotNil(t, record.Snapshot.Source)
	require.Equal(t, 1, peer.binds)

	// Once the window closes, the reaper owns the bound row again.
	err = controller.maintainPrePONRChannels(
		t.Context(), service, now.Add(defaultArkChannelPrePONRTimeout),
	)
	require.NoError(t, err)
	record, err = coordinator.Get(t.Context(), terms.ID)
	require.NoError(t, err)
	require.Equal(t, arkchannel.PhaseCancelling, record.Snapshot.Phase)
	require.True(t, record.Snapshot.OORAborted)
}

// TestPromotionRetryRefusesReapedRow proves a PromoteVTXO retry cannot prepare
// fresh inputs for a row the reaper already failed. A first attempt records
// the start and then fails to prepare; once its lease elapses the reaper fails
// the row. The retry must stop at StartOORPreparation instead of preparing,
// binding at the hub, and leaving the inputs behind a failed local row.
func TestPromotionRetryRefusesReapedRow(t *testing.T) {
	t.Parallel()

	now := time.Unix(40_000, 0).UTC()
	controller, coordinator, terms, closeStore := testPrePONRController(
		t, now, oorbridge.PreparationLookup{
			Status: oorbridge.PreparationAbsent,
		},
	)
	defer closeStore()
	service, err := arkchannel.NewService(
		arkchannel.PartyClient, coordinator, arkchannel.ActionHandlers{
			Execute: func(context.Context, arkchannel.ID,
				arkchannel.Action) error {

				return nil
			},
			ValidatePreparedOOR: func(context.Context,
				arkchannel.Terms,
				arkchannel.VTXOBinding) error {

				return nil
			},
		},
	)
	require.NoError(t, err)
	peer := &bindingPeer{}
	controller.remote = peer
	prepares := 0
	binding := testPrePONRBinding(t, terms)
	controller.cfg.PrepareOOR = func(context.Context, arkchannel.Terms,
		btcutil.Amount) (arkchannel.VTXOBinding, error) {

		prepares++
		if prepares == 1 {
			return arkchannel.VTXOBinding{}, errors.New(
				"operator unavailable")
		}

		return binding, nil
	}

	_, err = service.RegisterPromotion(t.Context(), terms)
	require.NoError(t, err)
	err = controller.prepareAndBind(t.Context(), service, terms)
	require.ErrorContains(t, err, "operator unavailable")
	err = controller.maintainPrePONRChannels(
		t.Context(), service, now.Add(defaultArkChannelPrePONRTimeout),
	)
	require.NoError(t, err)
	record, err := coordinator.Get(t.Context(), terms.ID)
	require.NoError(t, err)
	require.Equal(t, arkchannel.PhaseFailed, record.Snapshot.Phase)

	err = controller.prepareAndBind(t.Context(), service, terms)
	require.ErrorContains(t, err, "cannot start OOR preparation")
	require.Equal(t, 1, prepares)
	require.Zero(t, peer.binds)
}
