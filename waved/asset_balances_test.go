package waved

import (
	"database/sql"
	"math"
	"strings"
	"testing"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btclog/v2"
	"github.com/google/uuid"
	tapsdk "github.com/lightninglabs/tap-sdk"
	"github.com/lightninglabs/wavelength/db"
	"github.com/lightninglabs/wavelength/lib/actormsg"
	"github.com/lightninglabs/wavelength/lib/types"
	"github.com/lightninglabs/wavelength/round"
	"github.com/lightninglabs/wavelength/vtxo"
	"github.com/lightninglabs/wavelength/waverpc"
	"github.com/lightningnetwork/lnd/clock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
)

// assetHolding creates a locally persisted asset VTXO with a composed script.
func assetHolding(t *testing.T, id byte, amount uint64) *vtxo.Descriptor {
	t.Helper()
	d := newRefreshEstimateVTXO(t, id, 1000, 900)
	root := chainhash.Hash{id}
	d.TaprootAssetRoot = &root
	d.TaprootAssetRef = tapsdk.
		AssetRefFromAssetID(tapsdk.AssetID{id}).
		String()
	d.TaprootAssetAmount = amount
	d.TaprootAssetSealedPackage = []byte{1}
	var err error
	d.PkScript, err = d.EffectivePkScript()
	require.NoError(t, err)

	return d
}

// TestLiveAssetBalances separates assets from carrier sats and Bitcoin, and
// excludes pending/terminal holdings without truncating uint64 quantities.
func TestLiveAssetBalances(t *testing.T) {
	t.Parallel()
	first := assetHolding(t, 1, math.MaxUint64)
	second := assetHolding(t, 2, 23)
	more := assetHolding(t, 2, 17)
	pending := assetHolding(t, 1, 1)
	pending.Status = vtxo.VTXOStatusSpending
	bitcoin := newRefreshEstimateVTXO(t, 3, 5000, 900)
	holdings := []*vtxo.Descriptor{second, bitcoin, pending, first, more}
	balances, err := assetBalances(holdings)
	require.NoError(t, err)
	require.Len(t, balances, 2)
	require.Less(t, balances[0].AssetRef, balances[1].AssetRef)
	byRef := map[string]*waverpc.AssetBalance{}
	for _, balance := range balances {
		byRef[balance.AssetRef] = balance
	}
	require.Equal(
		t, uint64(math.MaxUint64), byRef[first.TaprootAssetRef].Amount,
	)
	require.EqualValues(t, 1000, byRef[first.TaprootAssetRef].CarrierSat)
	require.EqualValues(t, 40, byRef[second.TaprootAssetRef].Amount)
	require.EqualValues(t, 2000, byRef[second.TaprootAssetRef].CarrierSat)
	require.EqualValues(t, 5000, vtxo.SumSpendableBalance(holdings))
	encoded, err := protojson.Marshal(
		&waverpc.GetBalanceResponse{
			AssetBalances: balances,
		},
	)
	require.NoError(t, err)
	require.Contains(t, string(encoded), `"18446744073709551615"`)
}

// TestAssetBalancesInFlight reports pending and exiting holdings in their own
// fields instead of dropping them, and keeps the three groups apart.
func TestAssetBalancesInFlight(t *testing.T) {
	t.Parallel()

	live := assetHolding(t, 1, 10)
	pending := assetHolding(t, 1, 5)
	pending.Status = vtxo.VTXOStatusForfeiting
	pending.Amount = 700
	spending := assetHolding(t, 1, 2)
	spending.Status = vtxo.VTXOStatusSpending
	exiting := assetHolding(t, 1, 3)
	exiting.Status = vtxo.VTXOStatusUnilateralExit
	exiting.Amount = 600

	// An asset with no live holding is still listed.
	onlyExit := assetHolding(t, 2, 9)
	onlyExit.Status = vtxo.VTXOStatusUnilateralExit

	// Terminal and failed holdings are not the wallet's any more.
	spent := assetHolding(t, 1, 100)
	spent.Status = vtxo.VTXOStatusSpent

	balances, err := assetBalances([]*vtxo.Descriptor{
		live, pending, spending, exiting, onlyExit, spent,
	})
	require.NoError(t, err)
	require.Len(t, balances, 2)

	byRef := map[string]*waverpc.AssetBalance{}
	for _, balance := range balances {
		byRef[balance.AssetRef] = balance
	}

	first := byRef[live.TaprootAssetRef]
	require.EqualValues(t, 10, first.Amount)
	require.EqualValues(t, 1000, first.CarrierSat)
	require.EqualValues(t, 7, first.PendingAmount)
	require.EqualValues(t, 1700, first.PendingCarrierSat)
	require.EqualValues(t, 3, first.ExitingAmount)
	require.EqualValues(t, 600, first.ExitingCarrierSat)

	second := byRef[onlyExit.TaprootAssetRef]
	require.Zero(t, second.Amount)
	require.Zero(t, second.CarrierSat)
	require.EqualValues(t, 9, second.ExitingAmount)
	require.EqualValues(t, 1000, second.ExitingCarrierSat)
}

// TestLiveAssetBalanceErrors rejects corrupt records and arithmetic overflow.
func TestLiveAssetBalanceErrors(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		mutate func(*vtxo.Descriptor)
	}{
		{
			"root",
			func(d *vtxo.Descriptor) {
				d.TaprootAssetRoot = nil
			},
		},
		{
			"reference",
			func(d *vtxo.Descriptor) {
				d.TaprootAssetRef = ""
			},
		},
		{
			"encoding",
			func(d *vtxo.Descriptor) {
				d.TaprootAssetRef = "invalid"
			},
		},
		{
			"amount",
			func(d *vtxo.Descriptor) {
				d.TaprootAssetAmount = 0
			},
		},
		{
			"carrier",
			func(d *vtxo.Descriptor) {
				d.Amount = -1
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			d := assetHolding(t, 1, 1)
			test.mutate(d)
			_, err := assetBalances([]*vtxo.Descriptor{d})
			require.Error(t, err)
		})
	}
	_, err := assetBalances([]*vtxo.Descriptor{
		assetHolding(t, 1, math.MaxUint64), assetHolding(t, 1, 1),
	})
	require.ErrorContains(t, err, "overflow")
	carrier := assetHolding(t, 1, 1)
	carrier.Amount = math.MaxInt64
	_, err = assetBalances(
		[]*vtxo.Descriptor{carrier, assetHolding(t, 1, 1)},
	)
	require.ErrorContains(t, err, "overflow")
}

// TestListAssetVTXOs preserves metadata across SQL reload and pending rounds,
// applying the same reference filter to both sources.
func TestListAssetVTXOs(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	stored := assetHolding(t, 1, math.MaxUint64)
	store := newListVTXOsStore(t)
	require.NoError(t, store.SaveVTXO(ctx, stored))
	require.NoError(t, store.SaveVTXO(ctx, assetHolding(t, 2, 100)))
	require.NoError(
		t,
		store.SaveVTXO(
			ctx, newRefreshEstimateVTXO(t, 3, 1000, 900),
		),
	)
	roundID := round.RoundID(uuid.New())
	request := types.VTXORequest{
		Amount:      2000,
		OwnerKey:    localOwnerKey(t),
		AssetRef:    stored.TaprootAssetRef,
		AssetAmount: 42,
	}
	state := &round.InputSigSentState{
		RoundID: roundID,
		Intents: round.Intents{
			VTXOs: []types.VTXORequest{
				request,
			},
		},
	}
	system := newRoundActorWithStates(t, map[string]round.FSMStateInfo{
		roundID.String(): {RoundID: roundID, State: state},
	})
	defer func() {
		require.NoError(t, system.Shutdown(ctx))
	}()
	server := newListVTXOsServer(store, system)
	req := &waverpc.ListVTXOsRequest{
		AssetRef: stored.TaprootAssetRef,
		Statuses: []waverpc.VTXOStatus{
			waverpc.VTXOStatus_VTXO_STATUS_LIVE,
			waverpc.VTXOStatus_VTXO_STATUS_PENDING_ROUND,
		},
	}
	result, err := server.ListVTXOs(ctx, req)
	require.NoError(t, err)
	require.Len(t, result.Vtxos, 2)
	require.EqualValues(t, 42, result.Vtxos[0].AssetAmount)
	require.Equal(t, stored.TaprootAssetRef, result.Vtxos[0].AssetRef)
	require.Equal(t, uint64(math.MaxUint64), result.Vtxos[1].AssetAmount)
	require.Len(t, result.Vtxos[1].AssetRoot, 64)
	req.MinAmountSat = 1500
	result, err = server.ListVTXOs(ctx, req)
	require.NoError(t, err)
	require.Len(t, result.Vtxos, 1)
	require.EqualValues(t, 42, result.Vtxos[0].AssetAmount)
	for _, invalid := range []string{
		"invalid",
		strings.ToUpper(stored.TaprootAssetRef),
	} {
		req.AssetRef = invalid
		_, err := server.ListVTXOs(ctx, req)
		require.Equal(t, codes.InvalidArgument, status.Code(err))
	}
}

// TestFillVTXOBalancesInFlightAssets drives the GetBalance VTXO fields over
// stored holdings and checks that a pending or exiting asset VTXO appears in
// asset_balances while its carrier stays out of every Bitcoin field.
func TestFillVTXOBalancesInFlightAssets(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	rpc := newBalanceRPCServer(t)
	store := newListVTXOsStore(t)
	rpc.server.vtxoStore = store

	// Each holding is a distinct asset, since one outpoint backs one
	// holding.
	live := assetHolding(t, 1, 10)
	pending := assetHolding(t, 2, 5)
	pending.Status = vtxo.VTXOStatusSpending
	exiting := assetHolding(t, 3, 3)
	exiting.Status = vtxo.VTXOStatusUnilateralExit

	// A vHTLC recovery target exits too, but it is not wallet inventory:
	// the Bitcoin exit total leaves it out, and so must the asset view.
	recovery := assetHolding(t, 4, 7)
	recovery.Status = vtxo.VTXOStatusUnilateralExit
	exitDB := db.NewTestDB(t)
	rpc.server.ueStore = db.NewUnilateralExitPersistenceStore(
		db.NewTransactionExecutor(
			exitDB.BaseDB,
			func(tx *sql.Tx) db.UnilateralExitStore {
				return exitDB.WithTx(tx)
			},
			btclog.Disabled,
		),
		clock.NewDefaultClock(),
	)
	require.NoError(
		t,
		rpc.server.ueStore.UpsertJob(
			ctx, db.UnilateralExitJobRecord{
				TargetOutpoint: recovery.Outpoint,
				ExitPolicyKind: string(
					actormsg.ExitPolicyVHTLCClaim,
				),
			},
		),
	)

	for _, d := range []*vtxo.Descriptor{
		live, pending, exiting, recovery,
	} {
		require.NoError(t, store.SaveVTXO(ctx, d))
		require.NoError(
			t, store.UpdateVTXOStatus(ctx, d.Outpoint, d.Status),
		)
	}

	resp := &waverpc.GetBalanceResponse{}
	require.NoError(t, rpc.fillVTXOBalances(ctx, resp))

	require.Zero(t, resp.VtxoBalanceSat)
	require.Zero(t, resp.VtxoPendingSat)
	require.Zero(t, resp.VtxoUnilateralExitSat)
	require.Len(t, resp.AssetBalances, 3)

	byRef := map[string]*waverpc.AssetBalance{}
	for _, balance := range resp.AssetBalances {
		byRef[balance.AssetRef] = balance
	}

	require.NotContains(t, byRef, recovery.TaprootAssetRef)

	got := byRef[live.TaprootAssetRef]
	require.EqualValues(t, 10, got.Amount)
	require.EqualValues(t, 1000, got.CarrierSat)
	require.Zero(t, got.PendingAmount+got.ExitingAmount)

	got = byRef[pending.TaprootAssetRef]
	require.Zero(t, got.Amount)
	require.EqualValues(t, 5, got.PendingAmount)
	require.EqualValues(t, 1000, got.PendingCarrierSat)

	got = byRef[exiting.TaprootAssetRef]
	require.Zero(t, got.Amount)
	require.EqualValues(t, 3, got.ExitingAmount)
	require.EqualValues(t, 1000, got.ExitingCarrierSat)
}
