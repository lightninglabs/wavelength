package vtxo

import (
	"errors"
	"testing"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// makeAssetDescriptor creates a live test asset VTXO descriptor for assetRef
// carrying assetUnits and carrierSat.
func makeAssetDescriptor(t *testing.T, assetRef string, assetUnits uint64,
	carrierSat btcutil.Amount, idx uint32) *Descriptor {

	t.Helper()

	desc := makeDescriptor(t, carrierSat, idx)
	root := chainhash.HashH([]byte{byte(idx + 1), byte(assetUnits)})
	desc.TaprootAssetRoot = &root
	desc.TaprootAssetRef = assetRef
	desc.TaprootAssetAmount = assetUnits
	desc.TaprootAssetSealedPackage = []byte("sealed-pkg-" + assetRef)

	return desc
}

// TestSelectAssetVTXOCandidates verifies largest-first merging, asset
// isolation (ignoring plain Bitcoin, other assets, and unpackaged VTXOs), and
// the max-inputs merge cap.
func TestSelectAssetVTXOCandidates(t *testing.T) {
	t.Parallel()

	const assetA = "asset-a"
	const assetB = "asset-b"

	btcOnly := makeDescriptor(t, 50_000, 1)
	otherAsset := makeAssetDescriptor(t, assetB, 900, 1_000, 2)
	noPkg := makeAssetDescriptor(t, assetA, 800, 1_000, 3)
	noPkg.TaprootAssetSealedPackage = nil

	aSmall := makeAssetDescriptor(t, assetA, 100, 1_000, 4)
	aMed := makeAssetDescriptor(t, assetA, 300, 1_000, 5)
	aLarge := makeAssetDescriptor(t, assetA, 500, 1_000, 6)

	candidates := []*Descriptor{
		btcOnly, otherAsset, noPkg, aSmall, aMed, aLarge,
	}

	selected, total, err := SelectAssetVTXOCandidates(
		candidates, assetA, 750, 8, nil,
	)
	require.NoError(t, err)
	require.EqualValues(t, 800, total)
	require.Len(t, selected, 2)
	require.Equal(t, aLarge.Outpoint, selected[0].Outpoint)
	require.Equal(t, aMed.Outpoint, selected[1].Outpoint)

	// Enforcing maxInputs = 1 fails with ErrInsufficientSpendableFunds
	// even though uncapped live balance exceeds the target.
	_, _, err = SelectAssetVTXOCandidates(
		candidates, assetA, 750, 1, nil,
	)
	require.ErrorIs(t, err, ErrInsufficientSpendableFunds)
	require.ErrorContains(t, err, "top 1")

	// Requesting more than total live balance fails.
	_, _, err = SelectAssetVTXOCandidates(
		candidates, assetA, 1_000, 8, nil,
	)
	require.ErrorIs(t, err, ErrInsufficientSpendableFunds)
}

// errNoRoom stands in for the transfer builder's proof path refusal.
var errNoRoom = errors.New("no proof path room")

// roomExcept returns an AssetTransferRoom that refuses exactly the given
// outpoints.
func roomExcept(deep ...*Descriptor) AssetTransferRoom {
	return func(desc *Descriptor) error {
		for _, d := range deep {
			if d.Outpoint == desc.Outpoint {
				return errNoRoom
			}
		}

		return nil
	}
}

// TestSelectAssetVTXOCandidatesSkipsNoRoom verifies that selection skips a
// VTXO the transfer builder would refuse for lack of proof path room. The
// largest VTXO is too deep; selecting it made every retry fail even though
// the two smaller ones cover the target.
func TestSelectAssetVTXOCandidatesSkipsNoRoom(t *testing.T) {
	t.Parallel()

	const assetRef = "asset-a"

	deep := makeAssetDescriptor(t, assetRef, 10, 1_000, 1)
	shallow1 := makeAssetDescriptor(t, assetRef, 5, 1_000, 2)
	shallow2 := makeAssetDescriptor(t, assetRef, 5, 1_000, 3)
	candidates := []*Descriptor{deep, shallow1, shallow2}

	selected, total, err := SelectAssetVTXOCandidates(
		candidates, assetRef, 10, 2, roomExcept(deep),
	)
	require.NoError(t, err)
	require.EqualValues(t, 10, total)
	require.Len(t, selected, 2)
	require.NotContains(t, selected, deep)

	// When only VTXOs without room could cover the target, the shortfall
	// names the units set aside.
	_, _, err = SelectAssetVTXOCandidates(
		candidates, assetRef, 11, 3, roomExcept(deep),
	)
	require.ErrorIs(t, err, ErrInsufficientSpendableFunds)
	require.ErrorContains(
		t, err, "10 units in 1 VTXOs have no proof path room",
	)
}

// TestManagerSelectAndReserveAssetSpend verifies that the manager selects,
// merges, and reserves matching live asset VTXOs while isolating them from
// plain Bitcoin and other assets, and classifies reserved asset VTXOs as
// locked liquidity.
func TestManagerSelectAndReserveAssetSpend(t *testing.T) {
	t.Parallel()

	const assetRef = "asset-usd"

	btc := makeDescriptor(t, 100_000, 0)
	a1 := makeAssetDescriptor(t, assetRef, 400, 1_000, 1)
	a2 := makeAssetDescriptor(t, assetRef, 300, 1_000, 2)
	other := makeAssetDescriptor(t, "asset-eur", 900, 1_000, 3)

	all := []*Descriptor{btc, a1, a2, other}
	mgr, store := newTestManager(t, all)

	store.On("ListVTXOsByStatus", mock.Anything, VTXOStatusLive).
		Return(all, nil).Twice()
	store.On("ListLiveVTXOs", mock.Anything).Return(all, nil).Once()

	res := mgr.handleSelectAndReserveAssetSpend(
		t.Context(), &SelectAndReserveAssetSpendRequest{
			AssetRef:     assetRef,
			TargetAmount: 650,
			MaxInputs:    8,
		},
	)
	require.True(t, res.IsOk(), "unexpected error: %v", res.Err())

	respVal, _ := res.Unpack()
	resp, ok := respVal.(*SelectAndReserveAssetSpendResponse)
	require.True(t, ok)
	require.EqualValues(t, 700, resp.TotalAssetSelected)
	require.Len(t, resp.SelectedVTXOs, 2)
	require.Equal(t, a1.Outpoint, resp.SelectedVTXOs[0].Outpoint)
	require.Equal(t, a2.Outpoint, resp.SelectedVTXOs[1].Outpoint)
	require.NotZero(t, resp.SelectedVTXOs[0].ReserveEpoch)
	require.NotZero(t, resp.SelectedVTXOs[1].ReserveEpoch)

	// A second selection while both asset VTXOs are reserved in memory
	// classifies the shortfall as temporarily locked liquidity.
	res2 := mgr.handleSelectAndReserveAssetSpend(
		t.Context(), &SelectAndReserveAssetSpendRequest{
			AssetRef:     assetRef,
			TargetAmount: 100,
			MaxInputs:    8,
		},
	)
	require.True(t, res2.IsErr())
	require.ErrorIs(t, res2.Err(), ErrVTXOLiquidityLocked)
}

// TestManagerSelectAndReserveAssetSpendSkipsNoRoom verifies the manager
// applies its AssetTransferRoom to selection and reserves only VTXOs the
// transfer builder can spend.
func TestManagerSelectAndReserveAssetSpendSkipsNoRoom(t *testing.T) {
	t.Parallel()

	const assetRef = "asset-usd"

	deep := makeAssetDescriptor(t, assetRef, 10, 1_000, 1)
	shallow1 := makeAssetDescriptor(t, assetRef, 5, 1_000, 2)
	shallow2 := makeAssetDescriptor(t, assetRef, 5, 1_000, 3)

	all := []*Descriptor{deep, shallow1, shallow2}
	mgr, store := newTestManager(t, all)
	mgr.cfg.AssetTransferRoom = roomExcept(deep)

	store.On("ListVTXOsByStatus", mock.Anything, VTXOStatusLive).
		Return(all, nil).Once()

	res := mgr.handleSelectAndReserveAssetSpend(
		t.Context(), &SelectAndReserveAssetSpendRequest{
			AssetRef:     assetRef,
			TargetAmount: 10,
			MaxInputs:    2,
		},
	)
	require.True(t, res.IsOk(), "unexpected error: %v", res.Err())

	respVal, _ := res.Unpack()
	resp, ok := respVal.(*SelectAndReserveAssetSpendResponse)
	require.True(t, ok)
	require.EqualValues(t, 10, resp.TotalAssetSelected)
	require.Len(t, resp.SelectedVTXOs, 2)
	for _, sel := range resp.SelectedVTXOs {
		require.NotEqual(t, deep.Outpoint, sel.Outpoint)
	}
}

// TestManagerSelectAndReserveAssetSpendExactOutpoints verifies exact-outpoint
// asset reservation assigns real epochs, blocks double-reservation, and
// rejects non-live, plain Bitcoin, missing, and duplicate inputs.
func TestManagerSelectAndReserveAssetSpendExactOutpoints(t *testing.T) {
	t.Parallel()

	const assetRef = "asset-usd"

	liveAsset := makeAssetDescriptor(t, assetRef, 400, 1_000, 1)
	spentAsset := makeAssetDescriptor(t, assetRef, 300, 1_000, 2)
	spentAsset.Status = VTXOStatusSpent
	exitingAsset := makeAssetDescriptor(t, assetRef, 200, 1_000, 3)
	exitingAsset.Status = VTXOStatusUnilateralExit
	btcOnly := makeDescriptor(t, 50_000, 4)

	mgr, store := newTestManager(t, []*Descriptor{liveAsset})

	store.On("GetVTXO", mock.Anything, liveAsset.Outpoint).
		Return(liveAsset, nil)
	store.On("GetVTXO", mock.Anything, spentAsset.Outpoint).
		Return(spentAsset, nil)
	store.On("GetVTXO", mock.Anything, exitingAsset.Outpoint).
		Return(exitingAsset, nil)
	store.On("GetVTXO", mock.Anything, btcOnly.Outpoint).
		Return(btcOnly, nil)

	// Non-live stored rows are rejected.
	resSpent := mgr.handleSelectAndReserveAssetSpend(
		t.Context(), &SelectAndReserveAssetSpendRequest{
			Outpoints: []wire.OutPoint{spentAsset.Outpoint},
		},
	)
	require.True(t, resSpent.IsErr())
	require.ErrorIs(t, resSpent.Err(), ErrInsufficientSpendableFunds)

	resExit := mgr.handleSelectAndReserveAssetSpend(
		t.Context(), &SelectAndReserveAssetSpendRequest{
			Outpoints: []wire.OutPoint{exitingAsset.Outpoint},
		},
	)
	require.True(t, resExit.IsErr())
	require.ErrorIs(t, resExit.Err(), ErrInsufficientSpendableFunds)

	// Plain Bitcoin VTXOs are rejected.
	resBTC := mgr.handleSelectAndReserveAssetSpend(
		t.Context(), &SelectAndReserveAssetSpendRequest{
			Outpoints: []wire.OutPoint{btcOnly.Outpoint},
		},
	)
	require.True(t, resBTC.IsErr())

	// Duplicate outpoints are rejected.
	resDup := mgr.handleSelectAndReserveAssetSpend(
		t.Context(), &SelectAndReserveAssetSpendRequest{
			Outpoints: []wire.OutPoint{
				liveAsset.Outpoint, liveAsset.Outpoint,
			},
		},
	)
	require.True(t, resDup.IsErr())

	// Live asset VTXO reserves with a non-zero epoch.
	resOK := mgr.handleSelectAndReserveAssetSpend(
		t.Context(), &SelectAndReserveAssetSpendRequest{
			Outpoints: []wire.OutPoint{liveAsset.Outpoint},
		},
	)
	require.True(t, resOK.IsOk(), "unexpected error: %v", resOK.Err())
	respVal, _ := resOK.Unpack()
	resp, ok := respVal.(*SelectAndReserveAssetSpendResponse)
	require.True(t, ok)
	require.Len(t, resp.SelectedVTXOs, 1)
	require.Equal(t, liveAsset.Outpoint, resp.SelectedVTXOs[0].Outpoint)
	require.NotZero(t, resp.SelectedVTXOs[0].ReserveEpoch)
	require.EqualValues(t, 400, resp.TotalAssetSelected)

	// Re-reserving the same outpoint fails with ErrVTXOLiquidityLocked.
	resAgain := mgr.handleSelectAndReserveAssetSpend(
		t.Context(), &SelectAndReserveAssetSpendRequest{
			Outpoints: []wire.OutPoint{liveAsset.Outpoint},
		},
	)
	require.True(t, resAgain.IsErr())
	require.ErrorIs(t, resAgain.Err(), ErrVTXOLiquidityLocked)
}
