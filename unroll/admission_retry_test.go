package unroll

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/btcsuite/btcd/wire/v2"
	"github.com/btcsuite/btclog/v2"
	"github.com/lightninglabs/wavelength/baselib/actor"
	chain "github.com/lightninglabs/wavelength/chainsource"
	fn "github.com/lightningnetwork/lnd/fn/v2"
	"github.com/stretchr/testify/require"
)

// unavailableHeight lets several admission workers experience the same
// backend outage while the test controls when lookups succeed again.
type unavailableHeight struct {
	*fakeRegistryChainSourceRef
	down atomic.Bool
}

// Ask fails height lookups until the shared backend recovers.
func (h *unavailableHeight) Ask(ctx context.Context,
	msg chain.ChainSourceMsg) actor.Future[chain.ChainSourceResp] {

	if !h.down.Load() {
		return h.fakeRegistryChainSourceRef.Ask(ctx, msg)
	}

	promise := actor.NewPromise[chain.ChainSourceResp]()
	promise.Complete(
		fn.Err[chain.ChainSourceResp](
			errors.New("chain backend offline"),
		),
	)

	return promise.Future()
}

// TestAdmissionHeightRetryReporting exercises the real retry loop with a
// virtual clock. Only the last worker to recover can end a shared outage.
func TestAdmissionHeightRetryReporting(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var buf bytes.Buffer
		log := btclog.NewSLogger(btclog.NewDefaultHandler(&buf))
		log.SetLevel(btclog.LevelDebug)
		source := &unavailableHeight{
			fakeRegistryChainSourceRef: &fakeRegistryChainSourceRef{
				height: 200,
			},
		}
		r := &registryBehavior{
			cfg: RegistryConfig{
				ChainSource: source,
			},
			log: log,
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		start := func(index uint32) <-chan error {
			done := make(chan error, 1)
			go func() {
				_, err := r.queryAdmissionHeight(
					ctx, wire.OutPoint{
						Index: index,
					},
				)
				done <- err
			}()
			synctest.Wait()

			return done
		}

		// A transient failure leaves only the per-target debug trace.
		source.down.Store(true)
		brief := start(1)
		source.down.Store(false)
		require.NoError(t, <-brief)
		require.NotContains(t, buf.String(), "[INF]")
		require.Contains(t, buf.String(), "actor_id=unroll-")
		buf.Reset()

		// Stagger the workers so the first can recover while the
		// second keeps retrying at the cap. A premature reset would
		// produce another summary for the second worker.
		source.down.Store(true)
		first := start(1)
		time.Sleep(time.Second)
		second := start(2)
		time.Sleep(15 * time.Second)
		source.down.Store(false)
		require.NoError(t, <-first)
		source.down.Store(true)
		time.Sleep(6 * time.Second)
		source.down.Store(false)
		require.NoError(t, <-second)

		output := buf.String()
		require.Equal(t, 1, strings.Count(output, "pending_count="))
		for line := range strings.SplitSeq(output, "\n") {
			if !strings.Contains(line, "pending_count=") {
				continue
			}

			require.Contains(t, line, "[INF]")
			require.Contains(t, line, "pending_count=2")
			require.Contains(t, line, "oldest_wait=7.75s")
			require.Contains(t, line, "chain backend offline")
		}
		require.Equal(t, 1, strings.Count(output, "recovered"))
		buf.Reset()

		// A new outage is reportable. Registry shutdown must release
		// the tracking entry without announcing backend recovery.
		source.down.Store(true)
		third := start(3)
		time.Sleep(10 * time.Second)
		cancel()
		require.ErrorIs(t, <-third, context.Canceled)
		require.Empty(t, r.heightRetryStarts)
		require.Contains(t, buf.String(), "pending_count=1")
		require.NotContains(t, buf.String(), "recovered")
	})
}
