package waved

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lightninglabs/wavelength/arkchannel"
	"github.com/lightninglabs/wavelength/arkchannel/oorbridge"
	"github.com/lightninglabs/wavelength/channelruntime"
	"github.com/lightninglabs/wavelength/lnruntime"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/stretchr/testify/require"
)

type recordingProcessPaymentPeer struct {
	lnruntime.ProcessPaymentPeer

	cancelContextErr error
	cancelHash       lntypes.Hash
	cancelReason     string
	cancelErr        error
}

// CancelOutgoingPayment records the cleanup context and requested failure.
func (p *recordingProcessPaymentPeer) CancelOutgoingPayment(ctx context.Context,
	hash lntypes.Hash, reason string) error {

	p.cancelContextErr = ctx.Err()
	p.cancelHash = hash
	p.cancelReason = reason

	return p.cancelErr
}

// TestCancelOutgoingPaymentDetachesFromRequest proves every successful
// preparation gets a cleanup attempt even after its request is canceled.
func TestCancelOutgoingPaymentDetachesFromRequest(t *testing.T) {
	t.Parallel()

	requestCtx, cancel := context.WithCancel(t.Context())
	cancel()
	cause := errors.New("private payment failed")
	hash := lntypes.Hash{1, 2, 3}
	peer := &recordingProcessPaymentPeer{}
	controller := &ClientArkChannelController{paymentPeer: peer}

	err := controller.cancelOutgoingPayment(requestCtx, hash, cause)
	require.ErrorIs(t, err, cause)
	require.NoError(t, peer.cancelContextErr)
	require.Equal(t, hash, peer.cancelHash)
	require.Equal(t, cause.Error(), peer.cancelReason)

	peer.cancelErr = errors.New("cleanup failed")
	err = controller.cancelOutgoingPayment(requestCtx, hash, cause)
	require.ErrorIs(t, err, cause)
	require.ErrorIs(t, err, peer.cancelErr)
}

// TestEnsureClientStartedSharesProcessAttempt proves one canceled request does
// not cancel startup that another caller is waiting on.
func TestEnsureClientStartedSharesProcessAttempt(t *testing.T) {
	t.Parallel()

	startupErr := errors.New("startup failed")
	started := make(chan struct{})
	release := make(chan struct{})
	var starts atomic.Int32
	controller := &ClientArkChannelController{
		Endpoint: channelruntime.NewStubEndpoint(
			arkchannel.PartyClient, channelruntime.EndpointConfig{},
			channelruntime.Keys{}, nil, nil, nil,
		),
		clientStarter: func(ctx context.Context) error {
			if starts.Add(1) == 1 {
				close(started)
			}

			select {
			case <-release:
				return startupErr

			case <-ctx.Done():
				return ctx.Err()
			}
		},
	}
	controller.InitLifecycle(t.Context())
	t.Cleanup(func() {
		require.NoError(t, controller.Stop())
	})

	requestCtx, cancel := context.WithCancel(t.Context())
	firstResult := make(chan error, 1)
	go func() {
		firstResult <- controller.ensureClientStarted(requestCtx)
	}()
	<-started
	cancel()
	require.ErrorIs(t, <-firstResult, context.Canceled)

	secondResult := make(chan error, 1)
	go func() {
		secondResult <- controller.ensureClientStarted(t.Context())
	}()
	require.Never(t, func() bool {
		return starts.Load() != 1
	}, 25*time.Millisecond, time.Millisecond)
	close(release)
	require.ErrorIs(t, <-secondResult, startupErr)
	require.Equal(t, int32(1), starts.Load())
}

// TestArkChannelControllerStopCancelsStartup verifies concurrent shutdown is
// idempotent and waits for a process-owned startup attempt to exit.
func TestArkChannelControllerStopCancelsStartup(t *testing.T) {
	t.Parallel()

	started := make(chan struct{})
	controller := &ClientArkChannelController{
		Endpoint: channelruntime.NewStubEndpoint(
			arkchannel.PartyClient, channelruntime.EndpointConfig{},
			channelruntime.Keys{}, nil, nil, nil,
		),
		clientStarter: func(ctx context.Context) error {
			close(started)
			<-ctx.Done()

			return ctx.Err()
		},
	}
	controller.InitLifecycle(t.Context())
	startResult := make(chan error, 1)
	go func() {
		startResult <- controller.ensureClientStarted(t.Context())
	}()
	<-started

	var shutdown sync.WaitGroup
	shutdown.Add(2)
	errs := make(chan error, 2)
	for range 2 {
		go func() {
			defer shutdown.Done()

			errs <- controller.Stop()
		}()
	}
	shutdown.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	require.ErrorIs(t, <-startResult, context.Canceled)
}

// TestArkChannelControllerStartsForExistingState proves startup recovery does
// not wait for a new RPC when the durable store already owns a channel.
func TestArkChannelControllerStartsForExistingState(t *testing.T) {
	t.Parallel()

	now := time.Unix(30_000, 0).UTC()
	controller, coordinator, terms, closeStore := testPrePONRController(
		t, now, oorbridge.PreparationLookup{
			Status: oorbridge.PreparationAbsent,
		},
	)
	t.Cleanup(closeStore)
	_, err := coordinator.Request(t.Context(), terms)
	require.NoError(t, err)
	controller.InitLifecycle(t.Context())
	started := make(chan struct{})
	controller.clientStarter = func(ctx context.Context) error {
		close(started)
		<-ctx.Done()

		return ctx.Err()
	}
	controller.Start()

	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("existing Ark channel did not trigger client startup")
	}
	require.NoError(t, controller.Stop())
}

// TestPromotionIdentifiersAreStableAndScoped verifies a retried creation gets
// the same protocol identity without colliding across daemon identities.
func TestPromotionIdentifiersAreStableAndScoped(t *testing.T) {
	t.Parallel()

	first := &ClientArkChannelController{
		Endpoint: channelruntime.NewStubEndpoint(
			arkchannel.PartyClient,
			channelruntime.EndpointConfig{
				IdentityKey: testKeyDescriptor(t, 70),
			},
			channelruntime.Keys{}, nil, nil, nil,
		),
	}
	second := &ClientArkChannelController{
		Endpoint: channelruntime.NewStubEndpoint(
			arkchannel.PartyClient,
			channelruntime.EndpointConfig{
				IdentityKey: testKeyDescriptor(t, 71),
			},
			channelruntime.Keys{}, nil, nil, nil,
		),
	}

	firstID, firstPending, firstSCID :=
		first.promotionIdentifiers("invoice-42")
	retryID, retryPending, retrySCID :=
		first.promotionIdentifiers("invoice-42")
	require.Equal(t, firstID, retryID)
	require.Equal(t, firstPending, retryPending)
	require.Equal(t, firstSCID, retrySCID)
	reservedSCID := lnwire.NewShortChanIDFromInt(firstSCID)
	require.NotZero(t, reservedSCID.BlockHeight)
	require.Zero(t, reservedSCID.TxPosition)

	otherKeyID, _, _ := first.promotionIdentifiers("invoice-43")
	otherIdentityID, _, _ := second.promotionIdentifiers("invoice-42")
	require.NotEqual(t, firstID, otherKeyID)
	require.NotEqual(t, firstID, otherIdentityID)
}

// TestNewPromotionTermsRequiresIdempotencyKey verifies the controller cannot
// reintroduce an unrecoverable random channel identity below the RPC layer.
func TestNewPromotionTermsRequiresIdempotencyKey(t *testing.T) {
	t.Parallel()

	controller := &ClientArkChannelController{}
	_, _, err := controller.newPromotionTerms(t.Context(), 100_000, "")
	require.ErrorContains(t, err, "idempotency key is required")
}

// TestResumeBoundPromotionReturnsActiveRecord verifies an RPC replay does not
// re-enter the prepared-OOR admission path after channel activation.
func TestResumeBoundPromotionReturnsActiveRecord(t *testing.T) {
	t.Parallel()

	record := arkchannel.Record{Snapshot: arkchannel.Snapshot{
		Terms: arkchannel.Terms{
			ID: arkchannel.ID{
				1,
			},
		},
		Phase: arkchannel.PhaseActive,
	}}
	controller := &ClientArkChannelController{}

	actual, err := controller.resumeBoundPromotion(t.Context(), record)
	require.NoError(t, err)
	require.Equal(t, record, actual)
}

// TestWaitPromotionCompletionBlocksTransitionalRecord verifies idempotent RPC
// replay cannot report successful creation while the durable FSM is pending.
func TestWaitPromotionCompletionBlocksTransitionalRecord(t *testing.T) {
	t.Parallel()

	now := time.Unix(41_000, 0).UTC()
	controller, coordinator, terms, closeStore := testPrePONRController(
		t, now, oorbridge.PreparationLookup{},
	)
	t.Cleanup(closeStore)
	_, err := coordinator.Request(t.Context(), terms)
	require.NoError(t, err)

	service, err := arkchannel.NewService(
		controller.Party(), coordinator, arkchannel.ActionHandlers{
			Execute: func(context.Context, arkchannel.ID,
				arkchannel.Action) error {

				return nil
			},
		},
	)
	require.NoError(t, err)
	controller.Endpoint = channelruntime.NewStubEndpoint(
		controller.Party(), controller.Config(), controller.Keys(),
		coordinator, service, nil,
	)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = controller.waitPromotionCompletion(ctx, terms.ID)
	require.ErrorIs(t, err, context.Canceled)
}
