package lwwallet

import (
	"context"
	"testing"
	"time"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/stretchr/testify/require"
)

// fakeSyncWaiter commits instantly but reports live readiness only once the
// test releases it.
type fakeSyncWaiter struct {
	live chan struct{}
}

func (f *fakeSyncWaiter) WaitForBlock(context.Context, int32,
	chainhash.Hash) error {

	return nil
}

func (f *fakeSyncWaiter) WaitForSync(ctx context.Context) error {
	select {
	case <-f.live:
		return nil

	case <-ctx.Done():
		return ctx.Err()
	}
}

// TestWaitForLiveTipWaitsForLiveReady checks the barrier does not return on
// the wallet's committed block alone. A wallet that committed the tip but has
// not marked live delivery ready fails lnd's inbound funding sync check, which
// lnd reports to the remote peer as a generic internal error.
func TestWaitForLiveTipWaitsForLiveReady(t *testing.T) {
	t.Parallel()

	waiter := &fakeSyncWaiter{live: make(chan struct{})}

	// While the wallet is committed but not live-ready, the barrier must
	// keep waiting until the caller gives up.
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	err := waitForLiveTip(ctx, waiter, 1, chainhash.Hash{})
	require.ErrorIs(t, err, context.DeadlineExceeded)

	// Once the wallet is live-ready the barrier returns.
	close(waiter.live)
	require.NoError(
		t,
		waitForLiveTip(
			t.Context(), waiter, 1, chainhash.Hash{},
		),
	)
}
