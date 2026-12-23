package vtxo

import (
	"testing"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/stretchr/testify/require"
)

// TestSumSpendableBalance verifies that SumSpendableBalance counts only
// Live VTXOs, excluding the other non-terminal states that ListLiveVTXOs
// returns for actor recovery (PendingForfeit, Forfeiting, Spending). This
// is the regression behind wavelength #584, where a stuck Spending
// VTXO and a PendingForfeit VTXO were summed into vtxo_balance_sat and
// made the spendable balance look non-zero when it was actually zero.
func TestSumSpendableBalance(t *testing.T) {
	t.Parallel()

	descs := []*Descriptor{
		{
			Amount: 1_000,
			Status: VTXOStatusLive,
		},
		{
			Amount: 2_000,
			Status: VTXOStatusLive,
		},
		{
			Amount: 5_000,
			Status: VTXOStatusPendingForfeit,
		},
		{
			Amount: 7_000,
			Status: VTXOStatusForfeiting,
		},
		{
			Amount: 4_834_745,
			Status: VTXOStatusSpending,
		},
	}

	// Only the two Live VTXOs are spendable.
	require.Equal(
		t, btcutil.Amount(3_000), SumSpendableBalance(descs),
	)

	// SumBalance over the same set sums everything, demonstrating why
	// GetBalance must not use it for the spendable figure.
	require.Equal(
		t, btcutil.Amount(4_849_745), SumBalance(descs),
	)
}

// TestSumSpendableBalanceAllNonSpendable confirms the issue's pathological
// case: a set containing no Live VTXOs (only a Spending + PendingForfeit
// reservation) reports zero spendable balance, not the inflated total.
func TestSumSpendableBalanceAllNonSpendable(t *testing.T) {
	t.Parallel()

	descs := []*Descriptor{
		{
			Amount: 4_834_745,
			Status: VTXOStatusSpending,
		},
		{
			Amount: 5_000,
			Status: VTXOStatusPendingForfeit,
		},
	}

	require.Zero(t, SumSpendableBalance(descs))
	require.Equal(t, btcutil.Amount(4_839_745), SumBalance(descs))
}

// TestSumSpendableBalanceEmpty guards the empty-input case.
func TestSumSpendableBalanceEmpty(t *testing.T) {
	t.Parallel()

	require.Zero(t, SumSpendableBalance(nil))
	require.Zero(t, SumSpendableBalance([]*Descriptor{}))
}

// TestSumPendingBalance checks that only PendingForfeit, Forfeiting, and
// Spending are summed, excluding Live, Expired, RecoveryOnly, and the terminal
// states.
func TestSumPendingBalance(t *testing.T) {
	t.Parallel()

	descs := []*Descriptor{
		{
			Amount: 1_000,
			Status: VTXOStatusLive,
		},
		{
			Amount: 5_000,
			Status: VTXOStatusPendingForfeit,
		},
		{
			Amount: 7_000,
			Status: VTXOStatusForfeiting,
		},
		{
			Amount: 9_000,
			Status: VTXOStatusSpending,
		},
		{
			Amount: 11_000,
			Status: VTXOStatusUnilateralExit,
		},
		{
			Amount: 13_000,
			Status: VTXOStatusForfeited,
		},
		{
			Amount: 17_000,
			Status: VTXOStatusSpent,
		},
		{
			Amount: 19_000,
			Status: VTXOStatusFailed,
		},
		{
			Amount: 23_000,
			Status: VTXOStatusExpired,
		},
		{
			Amount: 29_000,
			Status: VTXOStatusRecoveryOnly,
		},
	}

	require.Equal(
		t, btcutil.Amount(21_000), SumPendingBalance(descs),
	)

	// Spendable and pending partition the live set with nothing dropped.
	liveSet := []*Descriptor{
		{
			Amount: 1_000,
			Status: VTXOStatusLive,
		},
		{
			Amount: 2_000,
			Status: VTXOStatusLive,
		},
		{
			Amount: 5_000,
			Status: VTXOStatusPendingForfeit,
		},
		{
			Amount: 7_000,
			Status: VTXOStatusForfeiting,
		},
		{
			Amount: 9_000,
			Status: VTXOStatusSpending,
		},
	}
	spendable := SumSpendableBalance(liveSet)
	pending := SumPendingBalance(liveSet)
	require.Equal(t, btcutil.Amount(3_000), spendable)
	require.Equal(t, btcutil.Amount(21_000), pending)
	require.Equal(t, SumBalance(liveSet), spendable+pending)
}

// TestBitcoinBalancesExcludeAssetCarriers checks that the Bitcoin balance
// sums leave out asset carriers in every state, as SumSpendableBalance does
// for live ones, so a carrier doesn't enter the Bitcoin views while its VTXO
// is pending or exiting.
func TestBitcoinBalancesExcludeAssetCarriers(t *testing.T) {
	t.Parallel()

	root := chainhash.Hash{0x01}
	var descs []*Descriptor
	for _, status := range []VTXOStatus{
		VTXOStatusLive, VTXOStatusPendingForfeit,
		VTXOStatusForfeiting, VTXOStatusSpending,
		VTXOStatusUnilateralExit,
	} {
		descs = append(descs, &Descriptor{
			Amount: 1_000,
			Status: status,
		}, &Descriptor{
			Amount:           330,
			Status:           status,
			TaprootAssetRoot: &root,
		})
	}

	require.Equal(t, btcutil.Amount(1_000), SumSpendableBalance(descs))
	require.Equal(t, btcutil.Amount(3_000), SumPendingBalance(descs))
	require.Equal(t, btcutil.Amount(5_000), SumBitcoinBalance(descs))
}

// TestSumPendingBalanceEmpty guards the empty-input case.
func TestSumPendingBalanceEmpty(t *testing.T) {
	t.Parallel()

	require.Zero(t, SumPendingBalance(nil))
	require.Zero(t, SumPendingBalance([]*Descriptor{}))
}

// TestInventoryStatusesHidesConsumedOnly verifies that only Forfeited and
// Spent are missing from the inventory set.
func TestInventoryStatusesHidesConsumedOnly(t *testing.T) {
	t.Parallel()

	hidden := map[VTXOStatus]bool{
		VTXOStatusForfeited: true,
		VTXOStatusSpent:     true,
	}

	listed := make(map[VTXOStatus]bool)
	for _, s := range InventoryStatuses() {
		require.False(t, listed[s], "duplicate status %v", s)
		listed[s] = true
	}

	for s := VTXOStatusLive; s <= VTXOStatusExpired; s++ {
		require.Equal(t, !hidden[s], listed[s], "status %v", s)
	}
}
