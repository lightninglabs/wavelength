package channelruntime

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lightninglabs/wavelength/arkchannel"
	"github.com/lightninglabs/wavelength/chainbackends"
	"github.com/lightninglabs/wavelength/lnruntime"
	"github.com/stretchr/testify/require"
)

// TestEndpointNotifierOwnership keeps the shared hub adapter running while
// a stopped client releases its registrations and refuses new workers.
func TestEndpointNotifierOwnership(t *testing.T) {
	t.Parallel()

	notifier, err := chainbackends.NewBackendChainNotifier(
		heightOnlyChainBackend{},
	)
	require.NoError(t, err)
	for _, party := range []arkchannel.Party{
		arkchannel.PartyHub, arkchannel.PartyClient,
	} {
		ep := &Endpoint{
			party: party,
			cfg: EndpointConfig{
				ChainNotifier: notifier,
			},
		}
		ep.InitLifecycle(t.Context())
		require.NoError(t, ep.Stop())
		require.Equal(
			t, party == arkchannel.PartyHub, notifier.Started(),
		)
		require.False(
			t, ep.StartLifecycleWorker(func(context.Context) {
				t.Error("admitted a worker after Stop")
			}),
		)
	}
}

// quiesceRecovery records an unexpected release of the recovery lifecycle.
type quiesceRecovery struct {
	RecoveryController
	stopped atomic.Bool
}

// Stop records terminal teardown, which quiescing must not perform.
func (r *quiesceRecovery) Stop() {
	r.stopped.Store(true)
}

// TestNativeArkChannelQuiesceRetainsLifecycle verifies controller workers are
// joined while every object required by native shutdown remains available.
func TestNativeArkChannelQuiesceRetainsLifecycle(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	recovery := &quiesceRecovery{}
	node := &lnruntime.NativeNode{}
	service := &arkchannel.Service{}
	coordinator := &arkchannel.Coordinator{}
	controller := &Endpoint{
		cfg: EndpointConfig{
			Recovery: recovery,
		},
		node: node, service: service, coordinator: coordinator,
		lifecycleCtx: ctx, lifecycleCancel: cancel,
	}
	canceled := make(chan struct{})
	release := make(chan struct{})
	controller.lifecycleWG.Add(1)
	go func() {
		defer controller.lifecycleWG.Done()
		<-ctx.Done()
		close(canceled)
		<-release
	}()
	done := make(chan struct{})
	go func() {
		controller.Quiesce()
		close(done)
	}()
	select {
	case <-canceled:
	case <-time.After(time.Second):
		t.Fatal("controller worker was not canceled")
	}
	select {
	case <-done:
		t.Fatal("quiesce returned before its worker joined")

	default:
	}
	close(release)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("quiesce did not join its worker")
	}
	require.Same(t, node, controller.node)
	require.Same(t, service, controller.service)
	require.Same(t, coordinator, controller.coordinator)
	require.Same(t, recovery, controller.cfg.Recovery)
	require.False(t, recovery.stopped.Load())
	require.True(t, controller.stopped)
	controller.Quiesce()
}
