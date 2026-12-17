//go:build swapruntime

package swapclientserver

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/ecdsa"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btclog/v2"
	mailboxpb "github.com/lightninglabs/wavelength/mailbox/pb"
	"github.com/lightninglabs/wavelength/rpc/swapclientrpc"
	"github.com/lightninglabs/wavelength/sdk/swaps"
	swapsqlc "github.com/lightninglabs/wavelength/sdk/swaps/sqlc"
	"github.com/lightninglabs/wavelength/serverconn"
	"github.com/lightninglabs/wavelength/swaprpc"
	"github.com/lightninglabs/wavelength/waved"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/lightningnetwork/lnd/zpay32"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// TestRecoverVHTLCsPreservesPartialResults verifies the daemon sees armed rows
// even when another row fails or the bounded recovery context expires.
func TestRecoverVHTLCsPreservesPartialResults(t *testing.T) {
	t.Parallel()

	partial := &swaps.SwapserverRecoveryResult{
		RecoveredVHTLCs:       3,
		RecoveredVHTLCRefunds: 1,
		RecoveredVHTLCClaims:  2,
	}
	lookupErr := errors.New("indexer unavailable")
	tests := []struct {
		name   string
		result *swaps.SwapserverRecoveryResult
		err    error
	}{
		{
			name:   "complete",
			result: partial,
		},
		{
			name:   "partial",
			result: partial,
			err:    lookupErr,
		},
		{
			name: "timeout", result: partial,
			err: context.DeadlineExceeded,
		},
		{
			name: "empty",
		},
		{
			name: "failed",
			err:  lookupErr,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			client := newFakeSwapRuntime()
			client.recoveryResult = test.result
			client.recoveryErr = test.err
			service := newTestSwapClientService(client)
			defer service.cancel()

			result, err := service.RecoverVHTLCs(t.Context())
			require.ErrorIs(t, err, test.err)
			require.NotNil(t, result)
			if test.result == nil {
				require.Empty(t, result)

				return
			}

			require.Equal(t, &waved.SwapRecoveryResult{
				RecoveredVHTLCs:       3,
				RecoveredVHTLCRefunds: 1,
				RecoveredVHTLCClaims:  2,
			}, result)
		})
	}
}

// TestRecoveryResumesBeyondRequestLifetime verifies partial restoration starts
// durable pay and receive workers even when wallet creation's RPC is cancelled.
func TestRecoveryResumesBeyondRequestLifetime(t *testing.T) {
	t.Parallel()
	payHash := testHash(181)
	receiveHash := testHash(182)
	client := newFakeSwapRuntime(
		swaps.SwapSummary{
			Direction:   swaps.SwapDirectionPay,
			PaymentHash: payHash, Pending: true,
		},
		swaps.SwapSummary{
			Direction:   swaps.SwapDirectionReceive,
			PaymentHash: receiveHash, Pending: true,
		},
	)
	client.recoveryResult = &swaps.SwapserverRecoveryResult{
		RecoveredVHTLCs: 2,
	}
	client.recoveryErr = context.Canceled
	service := newTestSwapClientService(client)
	defer service.cancel()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	result, err := service.RecoverVHTLCs(ctx)
	require.ErrorIs(t, err, context.Canceled)
	require.EqualValues(t, 2, result.RecoveredVHTLCs)
	client.awaitPayResume(t, payHash)
	client.awaitReceiveResume(t, receiveHash)
	require.NoError(t, service.rootCtx.Err())
}

func TestResumePendingStartsWorkersAndDedupes(t *testing.T) {
	t.Parallel()

	payHash := testHash(1)
	receiveHash := testHash(2)
	fakeClient := newFakeSwapRuntime(
		swaps.SwapSummary{
			Direction:   swaps.SwapDirectionPay,
			PaymentHash: payHash,
			State:       "funding",
			Pending:     true,
		},
		swaps.SwapSummary{
			Direction:   swaps.SwapDirectionReceive,
			PaymentHash: receiveHash,
			State:       "invoice_created",
			Pending:     true,
		},
	)
	service := newTestSwapClientService(fakeClient)
	defer service.cancel()

	service.resumePending(t.Context())
	fakeClient.awaitPayResume(t, payHash)
	fakeClient.awaitReceiveResume(t, receiveHash)

	_, err := service.ResumeSwap(
		t.Context(), &swapclientrpc.ResumeSwapRequest{
			PaymentHash: hex.EncodeToString(payHash[:]),
			Direction: swapclientrpc.
				SwapDirection_SWAP_DIRECTION_PAY,
		},
	)
	require.NoError(t, err)

	require.Equal(t, 1, fakeClient.payResumeCount(payHash))
	require.Equal(t, 1, fakeClient.receiveResumeCount(receiveHash))
	require.True(t, fakeClient.sawPendingOnlyList())
}

// TestResumePendingBoundsReceiveWorkers verifies restart admission applies the
// same accumulated receive-worker limit as live RPC admission.
func TestResumePendingBoundsReceiveWorkers(t *testing.T) {
	t.Parallel()

	hash1 := testHash(3)
	hash2 := testHash(4)
	fakeClient := newFakeSwapRuntime(
		swaps.SwapSummary{
			Direction:   swaps.SwapDirectionReceive,
			PaymentHash: hash1,
			Pending:     true,
		},
		swaps.SwapSummary{
			Direction:   swaps.SwapDirectionReceive,
			PaymentHash: hash2,
			Pending:     true,
		},
	)
	service := newTestSwapClientService(fakeClient)
	service.maxActiveReceives = 1
	defer service.cancel()

	service.resumePending(t.Context())
	fakeClient.awaitReceiveResume(t, hash1)

	require.Equal(t, 1, fakeClient.receiveResumeCount(hash1))
	require.Equal(t, 0, fakeClient.receiveResumeCount(hash2))

	_, err := service.ResumeSwap(
		t.Context(), &swapclientrpc.ResumeSwapRequest{
			PaymentHash: hex.EncodeToString(hash2[:]),
			Direction: swapclientrpc.
				SwapDirection_SWAP_DIRECTION_RECEIVE,
		},
	)
	require.NoError(t, err)
}

// TestPendingReceiveStartsWhenWorkerFinishes verifies a persisted receive
// queued at the worker limit takes ownership of the slot released by its
// predecessor.
func TestPendingReceiveStartsWhenWorkerFinishes(t *testing.T) {
	t.Parallel()

	firstHash := testHash(30)
	secondHash := testHash(31)
	fakeClient := newFakeSwapRuntime(swaps.SwapSummary{
		Direction:   swaps.SwapDirectionReceive,
		PaymentHash: secondHash,
		Pending:     true,
	})
	service := newTestSwapClientService(fakeClient)
	service.maxActiveReceives = 1
	service.activeReceives = 1
	firstKey := hex.EncodeToString(firstHash[:])
	service.active[firstKey] = struct{}{}
	defer service.cancel()

	require.Equal(
		t, workerQueued, service.enqueuePendingReceive(secondHash),
	)
	service.finishReceiveWorker(firstKey, nil)
	fakeClient.awaitReceiveResume(t, secondHash)

	require.Equal(t, 1, fakeClient.receiveResumeCount(secondHash))
}

// TestPendingReceiveRefillsOverflow verifies a worker completion refills a
// partially drained FIFO from the durable backlog.
func TestPendingReceiveRefillsOverflow(t *testing.T) {
	t.Parallel()

	firstHash := testHash(70)
	overflowHash := testHash(200)
	queueHead := testHash(80)
	fakeClient := newFakeSwapRuntime(
		swaps.SwapSummary{
			Direction:   swaps.SwapDirectionReceive,
			PaymentHash: queueHead,
			Pending:     true,
		},
		swaps.SwapSummary{
			Direction:   swaps.SwapDirectionReceive,
			PaymentHash: overflowHash,
			Pending:     true,
		},
	)
	service := newTestSwapClientService(fakeClient)
	service.maxActiveReceives = 1
	service.activeReceives = 1
	firstKey := hex.EncodeToString(firstHash[:])
	service.active[firstKey] = struct{}{}

	for i := byte(80); i < 144; i++ {
		hash := testHash(i)
		service.pendingReceives = append(service.pendingReceives, hash)
		service.pendingReceiveSet[hex.EncodeToString(hash[:])] =
			struct{}{}
	}
	service.receiveQueueOverflow = true

	service.finishReceiveWorker(firstKey, nil)
	fakeClient.awaitReceiveResume(t, queueHead)
	require.Eventually(t, func() bool {
		service.mu.Lock()
		defer service.mu.Unlock()

		_, queued := service.pendingReceiveSet[hex.EncodeToString(
			overflowHash[:],
		)]

		return queued && !service.receiveRefillRunning
	}, 2*time.Second, 10*time.Millisecond)

	service.mu.Lock()
	service.pendingReceives = nil
	service.pendingReceiveSet = make(map[string]struct{})
	service.receiveQueueOverflow = false
	service.mu.Unlock()
	service.cancel()
}

// TestReservedReceiveReleaseStartsPending verifies a failed pre-creation slot
// reservation cannot strand restart work that arrived while it was held.
func TestReservedReceiveReleaseStartsPending(t *testing.T) {
	t.Parallel()

	hash := testHash(32)
	fakeClient := newFakeSwapRuntime(swaps.SwapSummary{
		Direction:   swaps.SwapDirectionReceive,
		PaymentHash: hash,
		Pending:     true,
	})
	service := newTestSwapClientService(fakeClient)
	service.maxActiveReceives = 1
	defer service.cancel()

	require.True(t, service.reserveReceiveWorker())
	require.Equal(t, workerQueued, service.enqueuePendingReceive(hash))
	service.releaseReceiveWorker()
	fakeClient.awaitReceiveResume(t, hash)

	require.Equal(t, 1, fakeClient.receiveResumeCount(hash))
}

// TestPendingReceiveRefillRetriesAfterFailure verifies the final worker can
// recover durable overflow even when the first rescan fails.
func TestPendingReceiveRefillRetriesAfterFailure(t *testing.T) {
	t.Parallel()

	runningHash := testHash(33)
	pendingHash := testHash(34)
	fakeClient := newFakeSwapRuntime(swaps.SwapSummary{
		Direction:   swaps.SwapDirectionReceive,
		PaymentHash: pendingHash,
		Pending:     true,
	})
	fakeClient.listSummaryErrs = []error{errors.New("temporary list " +
		"failure")}
	service := newTestSwapClientService(fakeClient)
	service.maxActiveReceives = 1
	service.activeReceives = 1
	runningKey := hex.EncodeToString(runningHash[:])
	service.active[runningKey] = struct{}{}
	retry := make(chan struct{})
	service.receiveRefillRetryWait = func(ctx context.Context) bool {
		select {
		case <-retry:
			return true

		case <-ctx.Done():
			return false
		}
	}
	defer service.cancel()

	service.receiveQueueOverflow = true
	service.finishReceiveWorker(runningKey, nil)
	require.Eventually(t, func() bool {
		return fakeClient.listSwapSummaryCount() == 1
	}, 2*time.Second, 10*time.Millisecond)
	require.Zero(t, fakeClient.receiveResumeCount(pendingHash))

	close(retry)
	fakeClient.awaitReceiveResume(t, pendingHash)
	require.Equal(t, 2, fakeClient.listSwapSummaryCount())
}

// TestPendingReceiveRefillStopsOnShutdown verifies a failed rescan does not
// leave its retry goroutine or running marker behind during shutdown.
func TestPendingReceiveRefillStopsOnShutdown(t *testing.T) {
	t.Parallel()

	runningHash := testHash(36)
	fakeClient := newFakeSwapRuntime()
	fakeClient.listSummaryErrs = []error{errors.New("persistent list " +
		"failure")}
	service := newTestSwapClientService(fakeClient)
	service.maxActiveReceives = 1
	service.activeReceives = 1
	runningKey := hex.EncodeToString(runningHash[:])
	service.active[runningKey] = struct{}{}
	service.receiveRefillRetryWait = func(ctx context.Context) bool {
		<-ctx.Done()

		return false
	}

	service.receiveQueueOverflow = true
	service.finishReceiveWorker(runningKey, nil)
	require.Eventually(t, func() bool {
		return fakeClient.listSwapSummaryCount() == 1
	}, 2*time.Second, 10*time.Millisecond)
	service.cancel()
	require.Eventually(t, func() bool {
		service.mu.Lock()
		defer service.mu.Unlock()

		return !service.receiveRefillRunning
	}, 2*time.Second, 10*time.Millisecond)
}

// TestPendingReceiveDoesNotBypassOlderOverflow verifies free capacity cannot
// admit a newly encountered hash ahead of an older durable backlog.
func TestPendingReceiveDoesNotBypassOlderOverflow(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		overflow  bool
		refilling bool
	}{
		{
			name:     "overflow",
			overflow: true,
		},
		{
			name:      "refilling",
			refilling: true,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			hash := testHash(35)
			fakeClient := newFakeSwapRuntime()
			service := newTestSwapClientService(fakeClient)
			service.maxActiveReceives = 2
			service.activeReceives = 1
			service.receiveQueueOverflow = test.overflow
			service.receiveRefillRunning = test.refilling
			defer service.cancel()

			require.Equal(
				t, workerQueued,
				service.enqueuePendingReceive(hash),
			)
			require.Zero(t, fakeClient.receiveResumeCount(hash))
			require.Len(t, service.pendingReceives, 1)
		})
	}
}

// TestStartReceiveReturnsResourceExhaustedAtWorkerLimit verifies admission is
// rejected before the swap runtime creates durable state.
func TestStartReceiveReturnsResourceExhaustedAtWorkerLimit(t *testing.T) {
	t.Parallel()

	fakeClient := newFakeSwapRuntime()
	service := newTestSwapClientService(fakeClient)
	service.maxActiveReceives = 1
	service.activeReceives = 1
	defer service.cancel()

	_, err := service.StartReceive(
		t.Context(), &swapclientrpc.StartReceiveRequest{
			AmountSat: 1,
		},
	)
	require.Equal(t, codes.ResourceExhausted, status.Code(err))
	require.Equal(t, 0, fakeClient.startReceiveCount())
}

// TestStartReceiveReleasesReservationOnCreationFailure verifies a failed SDK
// start does not permanently consume receive-worker capacity.
func TestStartReceiveReleasesReservationOnCreationFailure(t *testing.T) {
	t.Parallel()

	fakeClient := newFakeSwapRuntime()
	service := newTestSwapClientService(fakeClient)
	service.maxActiveReceives = 1
	defer service.cancel()

	_, err := service.StartReceive(
		t.Context(), &swapclientrpc.StartReceiveRequest{
			AmountSat: 1,
		},
	)
	require.Equal(t, codes.Internal, status.Code(err))
	require.Zero(t, service.activeReceives)
	require.True(t, service.reserveReceiveWorker())
}

// TestReceiveWorkerRetriesWhileDurableSwapIsPending verifies a transient
// process-local Wait failure does not strand a resumable receive FSM until the
// daemon restarts. The worker keeps ownership across the retry and resumes the
// same payment hash once more.
func TestReceiveWorkerRetriesWhileDurableSwapIsPending(t *testing.T) {
	t.Parallel()

	receiveHash := testHash(3)
	fakeClient := newFakeSwapRuntime(swaps.SwapSummary{
		Direction:   swaps.SwapDirectionReceive,
		PaymentHash: receiveHash,
		State:       "claim_initiated",
		Pending:     true,
	})
	receiveSessions := map[lntypes.Hash][]receiveSwapSession{
		receiveHash: {
			&fakeReceiveSession{
				hash:    receiveHash,
				waitErr: context.Canceled,
			},
			&fakeReceiveSession{
				hash: receiveHash,
			},
		},
	}
	fakeClient.receiveResumeSessions = receiveSessions
	service := newTestSwapClientService(fakeClient)
	service.workerRetryDelay = 10 * time.Millisecond
	defer service.cancel()

	service.startReceiveWorker(receiveHash)
	fakeClient.awaitReceiveResume(t, receiveHash)
	fakeClient.awaitReceiveResume(t, receiveHash)
	require.Equal(t, 2, fakeClient.receiveResumeCount(receiveHash))
}

// TestReceiveWorkerRetryYieldsToQueuedSwap verifies a failing receive gives
// its worker slot to the durable FIFO before it is tried again.
func TestReceiveWorkerRetryYieldsToQueuedSwap(t *testing.T) {
	t.Parallel()

	failedHash := testHash(40)
	queuedHash := testHash(41)
	queuedDone := make(chan struct{})
	fakeClient := newFakeSwapRuntime(
		swaps.SwapSummary{
			Direction:   swaps.SwapDirectionReceive,
			PaymentHash: failedHash,
			Pending:     true,
		},
		swaps.SwapSummary{
			Direction:   swaps.SwapDirectionReceive,
			PaymentHash: queuedHash,
			Pending:     true,
		},
	)
	receiveSessions := map[lntypes.Hash][]receiveSwapSession{
		failedHash: {
			&fakeReceiveSession{
				hash: failedHash,
				waitErr: errors.New(
					"temporary mailbox disconnect",
				),
			},
		},
	}
	fakeClient.receiveResumeSessions = receiveSessions
	fakeClient.receiveDone = map[lntypes.Hash]chan struct{}{
		queuedHash: queuedDone,
	}
	service := newTestSwapClientService(fakeClient)
	service.maxActiveReceives = 1
	service.workerRetryDelay = 10 * time.Millisecond
	defer service.cancel()

	failedKey := hex.EncodeToString(failedHash[:])
	service.activeReceives = 1
	service.active[failedKey] = struct{}{}
	require.Equal(
		t, workerQueued, service.enqueuePendingReceive(queuedHash),
	)
	service.runReceiveWorker(failedHash, failedKey)
	fakeClient.awaitReceiveResume(t, failedHash)
	fakeClient.awaitReceiveResume(t, queuedHash)
	require.Equal(t, 1, fakeClient.receiveResumeCount(failedHash))

	close(queuedDone)
	fakeClient.awaitReceiveResume(t, failedHash)
	require.Equal(t, 2, fakeClient.receiveResumeCount(failedHash))
}

// TestReceiveWorkerRetryWaitsForOverflow verifies a failed worker stays behind
// durable rows that have not yet fit into the bounded receive FIFO.
func TestReceiveWorkerRetryWaitsForOverflow(t *testing.T) {
	t.Parallel()

	failedHash := testHash(50)
	overflowHash := testHash(51)
	overflowDone := make(chan struct{})
	fakeClient := newFakeSwapRuntime(
		swaps.SwapSummary{
			Direction:   swaps.SwapDirectionReceive,
			PaymentHash: failedHash,
			Pending:     true,
		},
		swaps.SwapSummary{
			Direction:   swaps.SwapDirectionReceive,
			PaymentHash: overflowHash,
			Pending:     true,
		},
	)
	fakeClient.receiveDone = map[lntypes.Hash]chan struct{}{
		overflowHash: overflowDone,
	}
	service := newTestSwapClientService(fakeClient)
	service.maxActiveReceives = 1
	service.activeReceives = 1
	service.receiveQueueOverflow = true
	service.receiveScanCursor = &receiveScanKey{hash: failedHash}
	failedKey := hex.EncodeToString(failedHash[:])
	service.active[failedKey] = struct{}{}
	defer service.cancel()

	service.finishReceiveWorker(failedKey, &failedHash)
	fakeClient.awaitReceiveResume(t, overflowHash)
	require.Zero(t, fakeClient.receiveResumeCount(failedHash))

	close(overflowDone)
	fakeClient.awaitReceiveResume(t, failedHash)
	require.Equal(t, 1, fakeClient.receiveResumeCount(failedHash))
}

// TestReceiveWorkerRetryKeepsOwnershipUntilRelease verifies another worker
// cannot restart a failed receive while its predecessor publishes state.
func TestReceiveWorkerRetryKeepsOwnershipUntilRelease(t *testing.T) {
	t.Parallel()

	failedHash := testHash(52)
	otherHash := testHash(53)
	failedKey := hex.EncodeToString(failedHash[:])
	otherKey := hex.EncodeToString(otherHash[:])
	publishing := make(chan struct{})
	releasePublish := make(chan struct{})
	release := sync.OnceFunc(func() { close(releasePublish) })
	defer release()

	fakeClient := newFakeSwapRuntime(swaps.SwapSummary{
		Direction:   swaps.SwapDirectionReceive,
		PaymentHash: failedHash,
		Pending:     true,
	})
	sessions := map[lntypes.Hash][]receiveSwapSession{
		failedHash: {&fakeReceiveSession{
			hash:    failedHash,
			waitErr: errors.New("temporary driver failure"),
		}},
	}
	fakeClient.receiveResumeSessions = sessions
	fakeClient.receiveDone = map[lntypes.Hash]chan struct{}{
		failedHash: make(chan struct{}),
	}
	fakeClient.getSummaryHook = func(hash lntypes.Hash, call int) {
		if hash == failedHash && call == 2 {
			close(publishing)
			<-releasePublish
		}
	}

	service := newTestSwapClientService(fakeClient)
	service.maxActiveReceives = 2
	service.activeReceives = 2
	service.active[failedKey] = struct{}{}
	service.active[otherKey] = struct{}{}
	service.workerRetryDelay = time.Millisecond
	defer service.cancel()

	service.runReceiveWorker(failedHash, failedKey)
	fakeClient.awaitReceiveResume(t, failedHash)
	select {
	case <-publishing:
	case <-time.After(2 * time.Second):
		t.Fatal("failed worker did not publish its summary")
	}

	service.finishReceiveWorker(otherKey, nil)
	require.Never(t, func() bool {
		return fakeClient.receiveResumeCount(failedHash) > 1
	}, 100*time.Millisecond, 5*time.Millisecond)
	require.Equal(
		t, workerDuplicate, service.markActiveReceive(failedKey, false),
	)

	release()
	fakeClient.awaitReceiveResume(t, failedHash)
	require.Equal(
		t, workerDuplicate, service.markActiveReceive(failedKey, false),
	)
}

// TestReceiveWorkerRetryQueueOverflow verifies the retry FIFO stays bounded
// and a failed hash omitted from it is rediscovered from durable state.
func TestReceiveWorkerRetryQueueOverflow(t *testing.T) {
	t.Parallel()

	omittedHash := testHash(200)
	fakeClient := newFakeSwapRuntime(swaps.SwapSummary{
		Direction:   swaps.SwapDirectionReceive,
		PaymentHash: omittedHash,
		Pending:     true,
	})
	fakeClient.receiveDone = make(map[lntypes.Hash]chan struct{})
	service := newTestSwapClientService(fakeClient)
	service.maxActiveReceives = 1
	service.activeReceives = 1
	omittedKey := hex.EncodeToString(omittedHash[:])
	service.active[omittedKey] = struct{}{}
	defer service.cancel()

	service.retryReceiveSet = make(map[string]struct{})
	firstDone := make(chan struct{})
	for i := range maxPendingReceiveWorkers {
		hash := testHash(byte(i))
		done := make(chan struct{})
		if i == 0 {
			done = firstDone
		} else {
			close(done)
		}
		fakeClient.receiveDone[hash] = done
		service.retryReceives = append(service.retryReceives, hash)
		service.retryReceiveSet[hex.EncodeToString(hash[:])] =
			struct{}{}
	}
	service.finishReceiveWorker(omittedKey, &omittedHash)
	fakeClient.awaitReceiveResume(t, testHash(0))
	require.Len(t, service.retryReceives, maxPendingReceiveWorkers-1)
	require.True(t, service.retryRescanNeeded)
	require.Equal(t, maxPendingReceiveWorkers-1,
		service.retryPassRemaining)

	close(firstDone)
	for i := 1; i < maxPendingReceiveWorkers; i++ {
		fakeClient.awaitReceiveResume(t, testHash(byte(i)))
	}
	fakeClient.awaitReceiveResume(t, omittedHash)
	require.Equal(t, 1, fakeClient.receiveResumeCount(omittedHash))
}

// TestChainParamsForNetworkAcceptsTestNet4 verifies the swapruntime daemon
// subserver accepts every network string the main daemon config advertises.
func TestChainParamsForNetworkAcceptsTestNet4(t *testing.T) {
	t.Parallel()

	params, err := chainParamsForNetwork("testnet4")
	require.NoError(t, err)
	require.Same(t, &chaincfg.TestNet4Params, params)
}

// TestResumeSwapConcurrentCallsStartOnePayWorker drives many manual resume RPCs
// for the same pay swap at the same time. ResumeSwap is allowed to be retried
// by clients, but it must not create parallel FSM drivers for one payment hash.
// The test starts all callers from the same barrier, verifies every RPC still
// returns successfully with the current summary, and then asserts exactly one
// ResumePayViaLightning call was admitted through the active-worker gate.
func TestResumeSwapConcurrentCallsStartOnePayWorker(t *testing.T) {
	t.Parallel()

	payHash := testHash(9)
	fakeClient := newFakeSwapRuntime(swaps.SwapSummary{
		Direction:   swaps.SwapDirectionPay,
		PaymentHash: payHash,
		State:       "waiting_for_claim",
		Pending:     true,
	})
	service := newTestSwapClientService(fakeClient)
	defer service.cancel()

	req := &swapclientrpc.ResumeSwapRequest{
		PaymentHash: hex.EncodeToString(payHash[:]),
		Direction:   swapclientrpc.SwapDirection_SWAP_DIRECTION_PAY,
	}

	const callers = 16
	start := make(chan struct{})
	errs := make(chan error, callers)
	var wg sync.WaitGroup
	for range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()

			<-start
			_, err := service.ResumeSwap(t.Context(), req)
			errs <- err
		}()
	}

	close(start)
	wg.Wait()
	close(errs)

	for err := range errs {
		require.NoError(t, err)
	}

	fakeClient.awaitPayResume(t, payHash)
	require.Equal(t, 1, fakeClient.payResumeCount(payHash))

	select {
	case got := <-fakeClient.payResumeCh:
		t.Fatalf("unexpected duplicate pay resume for %x", got[:])

	case <-time.After(50 * time.Millisecond):
	}
}

// TestSwapStoreDatabasePathDefaultsToNetworkDir verifies a default swap store
// is reset together with the network-scoped daemon DB directory.
func TestSwapStoreDatabasePathDefaultsToNetworkDir(t *testing.T) {
	t.Parallel()

	dataDir := t.TempDir()
	path, err := swapStoreDatabasePath(&waved.Config{
		DataDir: dataDir,
		Network: "signet",
	}, &waved.SwapConfig{})
	require.NoError(t, err)
	require.Equal(
		t, filepath.Join(dataDir, "data", "signet", "swaps.db"), path,
	)
}

// TestSwapStoreDatabasePathUsesValidatedDataDir verifies the default swap store
// follows the daemon's validated data directory, including config-level tilde
// expansion.
func TestSwapStoreDatabasePathUsesValidatedDataDir(t *testing.T) {
	t.Parallel()

	home, err := os.UserHomeDir()
	require.NoError(t, err)

	daemonCfg := waved.DefaultConfig()
	daemonCfg.Network = "regtest"
	daemonCfg.Wallet.EsploraURL = "https://esplora.example/api"
	require.NoError(t, daemonCfg.Validate())

	path, err := swapStoreDatabasePath(daemonCfg, &waved.SwapConfig{})
	require.NoError(t, err)
	require.Equal(
		t, filepath.Join(
			home, ".waved", "data", "regtest", "swaps.db",
		),
		path,
	)
}

// TestSwapStoreDatabasePathExpandsConfiguredHome verifies explicit operator
// paths follow the same leading-tilde behavior as the daemon datadir.
func TestSwapStoreDatabasePathExpandsConfiguredHome(t *testing.T) {
	t.Parallel()

	home, err := os.UserHomeDir()
	require.NoError(t, err)

	daemonCfg := waved.DefaultConfig()
	daemonCfg.DataDir = t.TempDir()
	daemonCfg.Network = "signet"
	daemonCfg.AllowMainnet = false
	daemonCfg.Wallet.EsploraURL = "https://esplora.example/api"
	daemonCfg.Swap.DatabaseFileName = "~/.waved/custom-swaps.db"
	require.NoError(t, daemonCfg.Validate())

	path, err := swapStoreDatabasePath(daemonCfg, daemonCfg.Swap)
	require.NoError(t, err)
	require.Equal(
		t, filepath.Join(home, ".waved", "custom-swaps.db"), path,
	)
}

// TestSwapStoreDatabasePathRequiresDaemonConfig verifies the helper fails
// explicitly if a future call site reaches it without daemon config.
func TestSwapStoreDatabasePathRequiresDaemonConfig(t *testing.T) {
	t.Parallel()

	path, err := swapStoreDatabasePath(nil, &waved.SwapConfig{})
	require.ErrorContains(t, err, "daemon config is required")
	require.Empty(t, path)
}

func TestStartPayReturnsSummaryAndStartsWorker(t *testing.T) {
	t.Parallel()

	payHash := testHash(3)
	fakeClient := newFakeSwapRuntime(
		swaps.SwapSummary{
			Direction:   swaps.SwapDirectionPay,
			PaymentHash: payHash,
			State:       "created",
			Pending:     true,
			AmountSat:   10_000,
			MaxFeeSat:   25,
		},
	)
	fakeClient.startPaySession = &fakePaySession{hash: payHash}
	service := newTestSwapClientService(fakeClient)
	defer service.cancel()

	resp, err := service.StartPay(
		t.Context(), &swapclientrpc.StartPayRequest{
			Invoice:   "lnbc1test",
			MaxFeeSat: 25,
		},
	)
	require.NoError(t, err)
	require.Equal(t, hex.EncodeToString(payHash[:]), resp.GetPaymentHash())
	require.Equal(t, int64(10_000), resp.GetSwap().GetAmountSat())

	fakeClient.awaitPayResume(t, payHash)
	require.Equal(t, 1, fakeClient.startPayCount())
	require.Equal(t, 1, fakeClient.payResumeCount(payHash))
}

// TestQuotePayReturnsRemotePreview verifies the local swap client RPC exposes
// the SDK's non-mutating pay quote without starting a background worker.
func TestQuotePayReturnsRemotePreview(t *testing.T) {
	t.Parallel()

	payHash := testHash(23)
	expiresAt := time.Unix(1_700_200_000, 0)
	fakeClient := newFakeSwapRuntime()
	fakeClient.quotePayResp = &swaps.InSwapQuote{
		PaymentHash:      payHash,
		InvoiceAmountSat: 10_000,
		AmountSat:        10_210,
		FeeSat:           210,
		Expiry:           expiresAt,
		SettlementType:   swaps.SettlementTypeLightning,
		ExceedsMaxFee:    true,
	}
	service := newTestSwapClientService(fakeClient)
	defer service.cancel()

	resp, err := service.QuotePay(
		t.Context(), &swapclientrpc.QuotePayRequest{
			Invoice:   "lnbc1test",
			MaxFeeSat: 1,
		},
	)
	require.NoError(t, err)
	require.Equal(t, hex.EncodeToString(payHash[:]), resp.GetPaymentHash())
	require.Equal(t, uint64(10_000), resp.GetInvoiceAmountSat())
	require.Equal(t, uint64(10_210), resp.GetAmountSat())
	require.Equal(t, uint64(210), resp.GetFeeSat())
	require.Equal(
		t, swapclientrpc.
			SwapSettlementType_SWAP_SETTLEMENT_TYPE_LIGHTNING,
		resp.GetSettlementType(),
	)
	require.Equal(t, expiresAt.Unix(), resp.GetExpiresAtUnix())
	require.True(t, resp.GetExceedsMaxFee())
	require.Equal(t, 1, fakeClient.quotePayCalls)
	require.Equal(t, "lnbc1test", fakeClient.quotePayInvoice)
	require.Equal(t, uint64(1), fakeClient.quotePayMaxFeeSat)
	require.Equal(t, 0, fakeClient.startPayCount())
}

// TestListSwapsPreservesAcceptedReceiveState verifies ListSwaps, which also
// supplies the startup replay, distinguishes an accepted receive from a
// freshly issued invoice and from observed funding.
func TestListSwapsPreservesAcceptedReceiveState(t *testing.T) {
	t.Parallel()

	client := newFakeSwapRuntime(swaps.SwapSummary{
		Direction:   swaps.SwapDirectionReceive,
		PaymentHash: testHash(41),
		State:       swaps.ReceiveStateHTLCEventAccepted.String(),
		Pending:     true,
	})
	service := newTestSwapClientService(client)
	defer service.cancel()

	resp, err := service.ListSwaps(
		t.Context(), &swapclientrpc.ListSwapsRequest{
			PendingOnly: true,
		},
	)
	require.NoError(t, err)
	require.Len(t, resp.GetSwaps(), 1)
	summary := resp.GetSwaps()[0]
	require.Equal(
		t, swapclientrpc.
			SwapState_SWAP_STATE_HTLC_EVENT_ACCEPTED,
		summary.GetState(),
	)
	require.True(t, summary.GetPending())
	require.Empty(t, summary.GetVhtlcOutpoint())
}

// TestStartPayReturnsPendingDuplicateInvoice verifies a repeated StartPay for
// an invoice with a pending local swap returns that durable swap summary before
// it can create another server-side in-swap.
func TestStartPayReturnsPendingDuplicateInvoice(t *testing.T) {
	t.Parallel()

	payHash := testHash(33)
	invoice := testStartPayInvoice(t, payHash, 10_000)
	fakeClient := newFakeSwapRuntime(
		swaps.SwapSummary{
			Direction:   swaps.SwapDirectionPay,
			PaymentHash: payHash,
			Invoice:     invoice,
			State:       "FundingInitiated",
			Pending:     true,
			AmountSat:   10_000,
			MaxFeeSat:   25,
		},
	)
	service := newTestSwapClientService(fakeClient)
	service.chainParams = &chaincfg.RegressionNetParams
	defer service.cancel()

	resp, err := service.StartPay(
		t.Context(), &swapclientrpc.StartPayRequest{
			Invoice:   invoice,
			MaxFeeSat: 25,
		},
	)
	require.NoError(t, err)
	require.Equal(t, hex.EncodeToString(payHash[:]), resp.GetPaymentHash())
	require.True(t, resp.GetSwap().GetPending())
	require.Equal(
		t, swapclientrpc.SwapDirection_SWAP_DIRECTION_PAY,
		resp.GetSwap().GetDirection(),
	)
	require.Equal(
		t, swapclientrpc.SwapState_SWAP_STATE_FUNDING_INITIATED,
		resp.GetSwap().GetState(),
	)

	fakeClient.awaitPayResume(t, payHash)
	require.Equal(t, 0, fakeClient.startPayCount())
	require.Equal(t, 1, fakeClient.payResumeCount(payHash))
}

// TestStartPayIgnoresPendingReceiveDuplicate verifies a receive swap with the
// invoice payment hash does not satisfy the duplicate-pay preflight.
func TestStartPayIgnoresPendingReceiveDuplicate(t *testing.T) {
	t.Parallel()

	receiveHash := testHash(34)
	payHash := testHash(35)
	invoice := testStartPayInvoice(t, receiveHash, 10_000)
	fakeClient := newFakeSwapRuntime(
		swaps.SwapSummary{
			Direction:   swaps.SwapDirectionReceive,
			PaymentHash: receiveHash,
			Invoice:     invoice,
			State:       "VHTLCAccepted",
			Pending:     true,
			AmountSat:   10_000,
		},
		swaps.SwapSummary{
			Direction:   swaps.SwapDirectionPay,
			PaymentHash: payHash,
			Invoice:     invoice,
			State:       "SwapCreated",
			Pending:     true,
			AmountSat:   10_000,
		},
	)
	fakeClient.startPaySession = &fakePaySession{hash: payHash}
	service := newTestSwapClientService(fakeClient)
	service.chainParams = &chaincfg.RegressionNetParams
	defer service.cancel()

	resp, err := service.StartPay(
		t.Context(), &swapclientrpc.StartPayRequest{
			Invoice:   invoice,
			MaxFeeSat: 25,
		},
	)
	require.NoError(t, err)
	require.Equal(t, hex.EncodeToString(payHash[:]), resp.GetPaymentHash())
	require.Equal(
		t, swapclientrpc.SwapDirection_SWAP_DIRECTION_PAY,
		resp.GetSwap().GetDirection(),
	)

	fakeClient.awaitPayResume(t, payHash)
	require.Equal(t, 1, fakeClient.startPayCount())
	require.Equal(t, 1, fakeClient.payResumeCount(payHash))
	require.Equal(t, 0, fakeClient.receiveResumeCount(receiveHash))
}

// TestStartPayPreservesRuntimeStatusCode verifies startup failures keep the
// lower-level gRPC code instead of flattening every error to Internal.
func TestStartPayPreservesRuntimeStatusCode(t *testing.T) {
	t.Parallel()

	fakeClient := newFakeSwapRuntime()
	startPayErr := status.Error(
		codes.AlreadyExists, "receive intent already used",
	)
	fakeClient.startPayErr = startPayErr
	service := newTestSwapClientService(fakeClient)
	defer service.cancel()

	_, err := service.StartPay(
		t.Context(), &swapclientrpc.StartPayRequest{
			Invoice: "lnbc1test",
		},
	)
	require.Error(t, err)
	require.Equal(t, codes.AlreadyExists, status.Code(err))
	require.ErrorIs(t, err, startPayErr)
	require.Contains(t, status.Convert(err).Message(), "start pay swap")
	require.Contains(
		t, status.Convert(err).Message(),
		"receive intent already used",
	)
}

// TestStartPayAllowsInvoiceBelowOperatorDust verifies sub-dust pays are no
// longer rejected by the daemon facade before the swap server can quote a
// credit-backed payment.
func TestStartPayAllowsInvoiceBelowOperatorDust(t *testing.T) {
	t.Parallel()

	fakeClient := newFakeSwapRuntime()
	service := newTestSwapClientService(fakeClient)
	service.chainParams = &chaincfg.RegressionNetParams
	defer service.cancel()

	_, err := service.StartPay(
		t.Context(), &swapclientrpc.StartPayRequest{
			Invoice: testSwapPayInvoice(t, 999),
		},
	)
	require.ErrorContains(t, err, "start pay session not configured")
	require.Equal(t, 1, fakeClient.startPayCount())
}

// TestStartPayDefersMissingChainParamsToRuntime verifies pay invoice amount
// validation no longer requires daemon-local chain params before the swap
// server can quote credit-backed pays.
func TestStartPayDefersMissingChainParamsToRuntime(t *testing.T) {
	t.Parallel()

	fakeClient := newFakeSwapRuntime()
	service := newTestSwapClientService(fakeClient)
	defer service.cancel()

	_, err := service.StartPay(
		t.Context(), &swapclientrpc.StartPayRequest{
			Invoice: testSwapPayInvoice(t, 999),
		},
	)
	require.ErrorContains(t, err, "start pay session not configured")
	require.Equal(t, 1, fakeClient.startPayCount())
}

// TestDisabledChannelReceive preserves the admission error through the RPC.
func TestDisabledChannelReceive(t *testing.T) {
	t.Parallel()

	service := newTestSwapClientService(&swapClientAdapter{
		client: &swaps.SwapClient{},
	})
	defer service.cancel()

	_, err := service.StartReceive(t.Context(),
		&swapclientrpc.StartReceiveRequest{
			AmountSat: 50_000, ActiveChannelOnly: true,
		},
	)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
}

// TestStartReceiveReturnsInvoiceAndStartsWorker verifies receive startup
// returns invoice metadata, forwards the memo, and starts the resume worker.
func TestStartReceiveReturnsInvoiceAndStartsWorker(t *testing.T) {
	t.Parallel()

	receiveHash := testHash(4)
	fakeClient := newFakeSwapRuntime(
		swaps.SwapSummary{
			Direction:   swaps.SwapDirectionReceive,
			PaymentHash: receiveHash,
			State:       "invoice_created",
			Pending:     true,
			AmountSat:   50_000,
		},
	)
	fakeClient.startReceiveSession = &fakeReceiveSession{
		hash:    receiveHash,
		invoice: "lnbc1receive",
	}
	service := newTestSwapClientService(fakeClient)
	defer service.cancel()

	resp, err := service.StartReceive(
		t.Context(), &swapclientrpc.StartReceiveRequest{
			AmountSat: 50_000,
			Memo:      "coffee", ActiveChannelOnly: true,
		},
	)
	require.NoError(t, err)
	require.Equal(
		t, hex.EncodeToString(receiveHash[:]), resp.GetPaymentHash(),
	)
	require.Equal(t, "lnbc1receive", resp.GetInvoice())

	fakeClient.awaitReceiveResume(t, receiveHash)
	require.Equal(t, 1, fakeClient.startReceiveCount())
	require.Equal(t, "coffee", fakeClient.startReceiveMemo)
	require.True(t, fakeClient.startActiveChannel)
	require.Equal(t, 1, fakeClient.receiveResumeCount(receiveHash))

	_, err = service.StartReceive(t.Context(),
		&swapclientrpc.StartReceiveRequest{
			AmountSat:         50_000,
			ActiveChannelOnly: true,
			IdempotencyKey:    "ordinary-receive-key",
		},
	)
	require.Equal(t, codes.Unimplemented, status.Code(err))
	require.Equal(t, 1, fakeClient.startReceiveCount())
}

// TestStartReceiveReturnsCreditAssistedPlan verifies receive startup returns
// the server's credit-assisted plan even before a vHTLC outpoint exists
// locally.
func TestStartReceiveReturnsCreditAssistedPlan(t *testing.T) {
	t.Parallel()

	receiveHash := testHash(49)
	fakeClient := newFakeSwapRuntime(
		swaps.SwapSummary{
			Direction:          swaps.SwapDirectionReceive,
			PaymentHash:        receiveHash,
			State:              "invoice_created",
			Pending:            true,
			AmountSat:          300,
			RequestedAmountSat: 300,
			AvailableCreditSat: 800,
			AttachedCreditSat:  800,
			DustLimitSat:       1_000,
			SettlementType:     swaps.SettlementTypeMixed,
		},
	)
	fakeClient.startReceiveSession = &fakeReceiveSession{
		hash:    receiveHash,
		invoice: "lnbc1receive",
	}
	service := newTestSwapClientService(fakeClient)
	defer service.cancel()

	resp, err := service.StartReceive(
		t.Context(), &swapclientrpc.StartReceiveRequest{
			AmountSat: 300,
		},
	)
	require.NoError(t, err)
	require.Equal(t, 1, fakeClient.startReceiveCount())
	require.Equal(t, uint64(300), resp.GetRequestedAmountSat())
	require.Equal(t, uint64(800), resp.GetAvailableCreditSat())
	require.Equal(t, uint64(800), resp.GetAttachedCreditSat())
	require.Equal(t, uint64(1_100), resp.GetVhtlcAmountSat())
	require.Equal(t, uint64(1_000), resp.GetDustLimitSat())
	require.Equal(
		t, swapclientrpc.SwapSettlementType_SWAP_SETTLEMENT_TYPE_MIXED,
		resp.GetSettlementType(),
	)
}

func TestCreateCreditForwardsLightningReceive(t *testing.T) {
	t.Parallel()

	hash := testHash(50)
	expiresAt := time.Now().Add(time.Hour)
	fakeClient := newFakeSwapRuntime()
	fakeClient.createCreditResp = &swaps.CreditOperation{
		OperationID: "cr_receive",
		State:       swaps.CreditStateAwaitingPayment,
		AmountSat:   123,
		PaymentHash: &hash,
		Invoice:     "lnbc1credit",
		ExpiresAt:   &expiresAt,
	}
	service := newTestSwapClientService(fakeClient)
	defer service.cancel()

	resp, err := service.CreateCredit(
		t.Context(), &swapclientrpc.CreateCreditRequest{
			IdempotencyKey: "idem-recv",
			Source: swapclientrpc.
				CreditFundingSource_CREDIT_FUNDING_SOURCE_LIGHTNING_RECEIVE,
			AmountSat: 123,
			Memo:      "dust receive",
		},
	)
	require.NoError(t, err)
	require.Equal(t, 1, fakeClient.createCreditCalls)
	require.Equal(
		t, swaps.CreditFundingLightningReceive,
		fakeClient.createCreditReq.Source,
	)
	require.Equal(t, "idem-recv", fakeClient.createCreditReq.IdempotencyKey)
	require.Equal(t, uint64(123), fakeClient.createCreditReq.AmountSat)
	require.Equal(t, "cr_receive", resp.GetOperationId())
	require.Equal(t, uint64(123), resp.GetAmountSat())
	require.Equal(t, hex.EncodeToString(hash[:]), resp.GetPaymentHash())
	require.Equal(t, "lnbc1credit", resp.GetInvoice())
	require.Equal(t, expiresAt.Unix(), resp.GetExpiresAtUnix())
}

func TestRedeemCreditForwardsDestination(t *testing.T) {
	t.Parallel()

	fakeClient := newFakeSwapRuntime()
	fakeClient.redeemCreditResp = &swaps.CreditRedemption{
		Operation: swaps.CreditOperation{
			OperationID: "cr_redeem",
			State:       swaps.CreditStateRedeemed,
		},
		DebitedSat:  1_000,
		RedeemedSat: 1_000,
		SessionID:   "oor-session",
	}
	service := newTestSwapClientService(fakeClient)
	defer service.cancel()

	resp, err := service.RedeemCredit(
		t.Context(), &swapclientrpc.RedeemCreditRequest{
			IdempotencyKey:    "idem-redeem",
			AmountSat:         1_000,
			DestinationPubkey: []byte{1, 2, 3},
		},
	)
	require.NoError(t, err)
	require.Equal(t, 1, fakeClient.redeemCreditCalls)
	require.Equal(
		t, "idem-redeem", fakeClient.redeemCreditReq.IdempotencyKey,
	)
	require.Equal(t, uint64(1_000), fakeClient.redeemCreditReq.AmountSat)
	require.Equal(
		t, []byte{1, 2, 3},
		fakeClient.redeemCreditReq.DestinationPubKey,
	)
	require.Equal(t, "cr_redeem", resp.GetOperationId())
	require.Equal(t, uint64(1_000), resp.GetDebitedSat())
	require.Equal(t, uint64(1_000), resp.GetRedeemedSat())
	require.Equal(t, "oor-session", resp.GetSessionId())
}

func TestListCreditsReturnsSnapshot(t *testing.T) {
	t.Parallel()

	hash := testHash(51)
	createdAt := time.Now()
	fakeClient := newFakeSwapRuntime()
	fakeClient.listCreditsResp = &swaps.CreditSnapshot{
		FinalizedSat: 10_000,
		ReservedSat:  3_000,
		AvailableSat: 7_000,
		Operations: []swaps.CreditOperation{{
			OperationID: "cr_pay",
			Type:        swaps.CreditOperationPay,
			State:       swaps.CreditStateDebited,
			AmountSat:   3_000,
			PaymentHash: &hash,
			DestinationKey: []byte{
				4,
				5,
				6,
			},
			CreatedAt: createdAt,
			UpdatedAt: createdAt,
		}},
		LedgerEntries: []swaps.CreditLedgerEntry{{
			EntryID:     "cle_1",
			OperationID: "cr_pay",
			Direction:   "debit",
			AmountSat:   3_000,
			CreatedAt:   createdAt,
		}},
	}
	service := newTestSwapClientService(fakeClient)
	defer service.cancel()

	resp, err := service.ListCredits(
		t.Context(), &swapclientrpc.ListCreditsRequest{
			Limit: 10,
		},
	)
	require.NoError(t, err)
	require.Equal(t, 1, fakeClient.listCreditsCalls)
	require.Equal(t, uint32(10), fakeClient.listCreditsLimit)
	require.Equal(t, uint64(7_000), resp.GetAvailableSat())
	require.Len(t, resp.GetOperations(), 1)
	require.Equal(t, "cr_pay", resp.GetOperations()[0].GetOperationId())
	require.Equal(
		t, hex.EncodeToString(hash[:]),
		resp.GetOperations()[0].GetPaymentHash(),
	)
	require.Len(t, resp.GetLedgerEntries(), 1)
	require.Equal(t, "cle_1", resp.GetLedgerEntries()[0].GetEntryId())
}

func TestResumeSwapValidatesPaymentHashAndDirection(t *testing.T) {
	t.Parallel()

	hash := testHash(5)
	service := newTestSwapClientService(
		newFakeSwapRuntime(
			swaps.SwapSummary{
				Direction:   swaps.SwapDirectionPay,
				PaymentHash: hash,
				State:       "created",
				Pending:     true,
			},
		),
	)
	defer service.cancel()

	_, err := service.ResumeSwap(
		t.Context(), &swapclientrpc.ResumeSwapRequest{
			PaymentHash: "not-hex",
			Direction: swapclientrpc.
				SwapDirection_SWAP_DIRECTION_PAY,
		},
	)
	require.Error(t, err)

	_, err = service.ResumeSwap(
		t.Context(), &swapclientrpc.ResumeSwapRequest{
			PaymentHash: hex.EncodeToString(hash[:]),
		},
	)
	require.Error(t, err)
}

func TestStartPayRejectsReservedIdempotencyKey(t *testing.T) {
	t.Parallel()

	service := newTestSwapClientService(newFakeSwapRuntime())
	defer service.cancel()

	_, err := service.StartPay(
		t.Context(), &swapclientrpc.StartPayRequest{
			Invoice:        "lnbc1test",
			IdempotencyKey: "future-key",
		},
	)
	require.Error(t, err)
}

// TestStartReceiveIdempotencyKeyLookup verifies a receive key reaches the
// store with the request, and GetSwap reads the receive back by that key
// without starting anything.
func TestStartReceiveIdempotencyKeyLookup(t *testing.T) {
	t.Parallel()

	receiveHash := testHash(4)
	summary := swaps.SwapSummary{
		Direction:   swaps.SwapDirectionReceive,
		PaymentHash: receiveHash,
		Invoice:     "lnbc1receive",
		State:       "invoice_created",
		Pending:     true,
		AmountSat:   50_000,
		Memo:        "coffee",
	}
	fakeClient := newFakeSwapRuntime(summary)
	fakeClient.startReceiveSession = &fakeReceiveSession{
		hash:    receiveHash,
		invoice: "lnbc1receive",
	}
	fakeClient.receiveByRequestID = map[string]swaps.SwapSummary{
		"req-1": summary,
	}
	service := newTestSwapClientService(fakeClient)
	defer service.cancel()

	_, err := service.StartReceive(
		t.Context(), &swapclientrpc.StartReceiveRequest{
			AmountSat:      50_000,
			Memo:           "coffee",
			IdempotencyKey: "req-1",
		},
	)
	require.NoError(t, err)
	fakeClient.awaitReceiveResume(t, receiveHash)
	require.Equal(t, "req-1", fakeClient.startReceiveRequestID)

	resp, err := service.GetSwap(
		t.Context(), &swapclientrpc.GetSwapRequest{
			ReceiveIdempotencyKey: "req-1",
		},
	)
	require.NoError(t, err)
	require.Equal(t, "lnbc1receive", resp.GetSwap().GetInvoice())
	require.Equal(t, "coffee", resp.GetSwap().GetMemo())
	require.Equal(t, 1, fakeClient.startReceiveCount())

	_, err = service.GetSwap(
		t.Context(), &swapclientrpc.GetSwapRequest{
			ReceiveIdempotencyKey: "unknown",
		},
	)
	require.Equal(t, codes.NotFound, status.Code(err))
}

// TestSwapSummaryToProtoCopiesDurableFields verifies every durable swap summary
// field copied into the RPC response.
func TestSwapSummaryToProtoCopiesDurableFields(t *testing.T) {
	t.Parallel()

	hash := testHash(6)
	createdAt := time.Unix(100, 0)
	updatedAt := time.Unix(200, 0)
	deadline := time.Unix(300, 0)
	senderSeed := testHash(9)
	_, senderPubKey := btcec.PrivKeyFromBytes(senderSeed[:])
	senderPubKeyHex := hex.EncodeToString(
		senderPubKey.SerializeCompressed(),
	)

	got := swapSummaryToProto(swaps.SwapSummary{
		Direction:        swaps.SwapDirectionReceive,
		PaymentHash:      hash,
		Invoice:          "lnbc1summary",
		State:            "Completed",
		Pending:          false,
		AmountSat:        1_000,
		FeeSat:           20,
		MaxFeeSat:        30,
		VHTLCOutpoint:    "txid:0",
		VHTLCAmountSat:   990,
		FundingSessionID: "funding",
		ClaimSessionID:   "claim",
		RefundSessionID:  "refund",
		TerminalReason:   "done",
		CreatedAt:        createdAt,
		UpdatedAt:        updatedAt,
		Deadline:         deadline,
		RefundLocktime:   42,
		SettlementType:   swaps.SettlementTypeArkChannel,
		ChannelID:        [32]byte{7},
		ReservedSCID:     99,
		SenderPubkey:     senderPubKey,
	})

	require.Equal(
		t, swapclientrpc.SwapDirection_SWAP_DIRECTION_RECEIVE,
		got.GetDirection(),
	)
	require.Equal(t, hex.EncodeToString(hash[:]), got.GetPaymentHash())
	require.Equal(t, "lnbc1summary", got.GetInvoice())
	require.Equal(
		t, swapclientrpc.SwapState_SWAP_STATE_COMPLETED, got.GetState(),
	)
	require.False(t, got.GetPending())
	require.Equal(t, int64(1_000), got.GetAmountSat())
	require.Equal(t, uint64(20), got.GetFeeSat())
	require.Equal(t, uint64(30), got.GetMaxFeeSat())
	require.Equal(t, "txid:0", got.GetVhtlcOutpoint())
	require.Equal(t, int64(990), got.GetVhtlcAmountSat())
	require.Equal(t, "funding", got.GetFundingSessionId())
	require.Equal(t, "claim", got.GetClaimSessionId())
	require.Equal(t, "refund", got.GetRefundSessionId())
	require.Equal(t, "done", got.GetTerminalReason())
	require.Equal(t, createdAt.Unix(), got.GetCreatedAtUnix())
	require.Equal(t, updatedAt.Unix(), got.GetUpdatedAtUnix())
	require.Equal(t, deadline.Unix(), got.GetDeadlineUnix())
	require.Equal(t, uint32(42), got.GetRefundLocktime())
	require.Equal(
		t, swapclientrpc.
			SwapSettlementType_SWAP_SETTLEMENT_TYPE_ARK_CHANNEL,
		got.GetSettlementType(),
	)
	require.Equal(
		t,
		append(
			[]byte{7}, make([]byte, 31)...,
		),
		got.GetChannelId(),
	)
	require.Equal(t, uint64(99), got.GetReservedScid())
	require.Equal(t, senderPubKeyHex, got.GetSenderPubkey())
}

// TestNewSwapClientServiceRequiresRecoveryPreimageRegistry verifies that the
// swap runtime service does not start when the daemon-side vHTLC recovery
// preimage registry is unavailable. Claim recovery depends on this registration
// to look up swap-owned preimages after restart, so accepting a nil daemon
// backend would make recovery appear armed while it could not actually claim.
func TestNewSwapClientServiceRequiresRecoveryPreimageRegistry(t *testing.T) {
	t.Parallel()

	rpcServer := waved.NewRPCServer(nil)
	daemonCfg := &waved.Config{
		DataDir: t.TempDir(),
		Network: "regtest",
		Swap: &waved.SwapConfig{
			ServerAddress:  "localhost:10030",
			ServerInsecure: true,
		},
	}

	service, cleanup, err := newSwapClientService(
		t.Context(), rpcServer, daemonCfg,
	)
	require.Error(t, err)
	require.Contains(t, err.Error(), "register recovery preimage resolver")
	require.Nil(t, service)
	require.Nil(t, cleanup)
}

// TestBindArkChannelMailbox verifies the swap subserver publishes its
// authenticated mailbox for the channel process for exactly its own lifetime.
func TestBindArkChannelMailbox(t *testing.T) {
	t.Parallel()

	cfg := &waved.SwapConfig{}
	client := mailboxpb.NewMailboxServiceClient(nil)
	checkErr := errors.New("discovery offline")
	release := bindArkChannelMailbox(
		cfg, client, func(context.Context) error {
			return checkErr
		},
	)
	require.Equal(t, client, cfg.ArkChannelMailbox)
	require.ErrorIs(t, cfg.CheckArkChannels(t.Context()), checkErr)

	release()
	require.Nil(t, cfg.ArkChannelMailbox)
	require.Nil(t, cfg.CheckArkChannels)
}

// recordingArkChannelBridgeSetter records whether daemon wiring exposes the
// optional direct receive bridge to the swap SDK.
type recordingArkChannelBridgeSetter struct {
	bridge swaps.ArkChannelPaymentBridge
	admit  bool
	calls  int
}

// SetArkChannelPaymentBridge records one bridge installation.
func (s *recordingArkChannelBridgeSetter) SetArkChannelPaymentBridge(
	bridge swaps.ArkChannelPaymentBridge, admit bool) {

	s.bridge = bridge
	s.admit = admit
	s.calls++
}

// TestConfigureArkChannelReceiveBridgeRequiresOptIn keeps the recovery
// bridge available without admitting new invoices on a disabled runtime.
func TestConfigureArkChannelReceiveBridgeRequiresOptIn(t *testing.T) {
	t.Parallel()

	rpcServer := waved.NewRPCServer(nil)
	disabled := &recordingArkChannelBridgeSetter{}
	configureArkChannelReceiveBridge(
		disabled, rpcServer, &waved.SwapConfig{},
	)
	require.Equal(t, 1, disabled.calls)
	require.NotNil(t, disabled.bridge)
	require.False(t, disabled.admit)

	enabled := &recordingArkChannelBridgeSetter{}
	configureArkChannelReceiveBridge(enabled, rpcServer, &waved.SwapConfig{
		ArkChannelsEnabled: true,
	})
	require.Equal(t, 1, enabled.calls)
	require.True(t, enabled.admit)
	bridge, ok := enabled.bridge.(*arkChannelPaymentBridge)
	require.True(t, ok)
	require.Same(t, rpcServer, bridge.rpc)

	suppressed := &recordingArkChannelBridgeSetter{}
	configureArkChannelReceiveBridge(
		suppressed, rpcServer, &waved.SwapConfig{
			ArkChannelsEnabled:        true,
			SuppressArkChannelRuntime: true,
		},
	)
	require.NotNil(t, suppressed.bridge)
	require.False(t, suppressed.admit)
}

// TestDaemonWithLiveOperatorKeyUsesLiveFetcher verifies the daemon-hosted swap
// runtime bypasses the Ark SDK facade's cached operator key.
func TestDaemonWithLiveOperatorKeyUsesLiveFetcher(t *testing.T) {
	t.Parallel()

	stalePriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	stale := &staleOperatorDaemonConn{
		operatorKey: stalePriv.PubKey(),
	}
	daemon := daemonWithLiveOperatorKey(
		stale,
		func(context.Context) (*btcec.PublicKey, error) {
			return operatorPriv.PubKey(), nil
		},
	)

	key, err := daemon.OperatorPubKey(t.Context())
	require.NoError(t, err)
	require.True(t, key.IsEqual(operatorPriv.PubKey()))
	require.False(t, stale.called)
}

type staleOperatorDaemonConn struct {
	swaps.DaemonConn

	operatorKey *btcec.PublicKey
	called      bool
}

// OperatorPubKey returns the stale key that the live wrapper must bypass.
func (s *staleOperatorDaemonConn) OperatorPubKey(context.Context) (
	*btcec.PublicKey, error) {

	s.called = true

	return s.operatorKey, nil
}

func TestNewSwapServerClientsREST(t *testing.T) {
	t.Parallel()

	nodePriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	nodeID := nodePriv.PubKey().SerializeCompressed()
	routeHint := &swaprpc.RouteHint{
		NodeId:             nodeID,
		ChannelId:          42,
		FeeBaseMsat:        1,
		FeeProportionalPpm: 2,
		CltvExpiryDelta:    40,
	}
	channelIDResp := &swaprpc.RequestChannelIdResponse{
		RouteHintPaths: []*swaprpc.RouteHintPath{{
			Hops: []*swaprpc.RouteHint{
				routeHint,
			},
		}},
	}

	server := httptest.NewServer(
		http.HandlerFunc(
			func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set(
					"Content-Type", "application/json",
				)

				var (
					msg        []byte
					marshalErr error
				)
				switch r.URL.Path {
				case "/v1/swap/request-channel-id":
					msg, marshalErr = protojson.Marshal(
						channelIDResp,
					)

				case "/v1/mailbox/pull":
					requireMailboxAuth(t, r)

					msg, marshalErr = protojson.Marshal(
						&mailboxpb.PullResponse{},
					)

				case "/v1/mailbox/send":
					requireMailboxAuth(t, r)

					msg, marshalErr = protojson.Marshal(
						&mailboxpb.SendResponse{},
					)

				case "/v1/mailbox/ack-up-to":
					requireMailboxAuth(t, r)

					msg, marshalErr = protojson.Marshal(
						&mailboxpb.AckUpToResponse{},
					)

				default:
					http.NotFound(w, r)

					return
				}
				require.NoError(t, marshalErr)

				_, err := w.Write(msg)
				require.NoError(t, err)
			},
		),
	)
	defer server.Close()

	clientPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	clients, err := newSwapServerClients(&waved.SwapConfig{
		ServerTransport: waved.RPCTransportREST,
		ServerInsecure:  true,
	}, server.URL, func(_ context.Context, recipient string) (string,
		error) {

		return "auth-" + recipient, nil
	}, testCreditAccountSigner(t, clientPriv), nil)
	require.NoError(t, err)
	require.NotNil(t, clients.server)
	require.NotNil(t, clients.mailbox)
	require.NoError(t, clients.cleanup())

	hint, err := clients.server.RequestChannelID(
		t.Context(), clientPriv.PubKey(), lntypes.Hash{1},
		btcutil.Amount(42_000), 30, true, nil, nil,
	)
	require.NoError(t, err)
	require.Len(t, hint.RouteHintPaths, 1)
	require.Len(t, hint.RouteHintPaths[0], 1)
	require.Equal(t, uint64(42), hint.RouteHintPaths[0][0].ChannelID)
	require.Equal(t, nodeID, hint.RouteHintPaths[0][0].NodeID)

	_, err = clients.mailbox.Pull(
		t.Context(), &mailboxpb.PullRequest{
			MailboxId: "mailbox",
		},
	)
	require.NoError(t, err)

	_, err = clients.mailbox.Send(
		t.Context(), &mailboxpb.SendRequest{
			Envelope: &mailboxpb.Envelope{
				Recipient: "mailbox",
			},
		},
	)
	require.NoError(t, err)

	_, err = clients.mailbox.AckUpTo(
		t.Context(), &mailboxpb.AckUpToRequest{
			MailboxId: "mailbox",
			Cursor:    1,
		},
	)
	require.NoError(t, err)
}

func TestNewSwapServerClientsUnknownTransport(t *testing.T) {
	t.Parallel()

	_, err := newSwapServerClients(&waved.SwapConfig{
		ServerTransport: "webdav",
	}, "localhost:10030", nil, nil, nil)
	require.ErrorContains(t, err, "unknown swap server transport")
}

type lateSwapServiceServer struct {
	swaprpc.UnimplementedSwapServiceServer

	serverPubKey []byte
}

// GetInfo advertises a channel hub once the transport reconnects.
func (s *lateSwapServiceServer) GetInfo(context.Context,
	*swaprpc.GetInfoRequest) (*swaprpc.GetInfoResponse, error) {

	return &swaprpc.GetInfoResponse{ArkChannelsEnabled: true}, nil
}

// CreateInSwap returns one valid response once the fake swap server is
// reachable.
func (s *lateSwapServiceServer) CreateInSwap(context.Context,
	*swaprpc.CreateInSwapRequest) (*swaprpc.CreateInSwapResponse, error) {

	paymentHash := lntypes.Hash{1, 2, 3}

	return &swaprpc.CreateInSwapResponse{
		PaymentHash:  append([]byte(nil), paymentHash[:]...),
		AmountSat:    10_000,
		FeeSat:       100,
		ServerPubkey: append([]byte(nil), s.serverPubKey...),
		VhtlcConfig: &swaprpc.VHTLCConfig{
			RefundLocktime:                       100,
			UnilateralClaimDelay:                 10,
			UnilateralRefundDelay:                20,
			UnilateralRefundWithoutReceiverDelay: 30,
			SwapserverPubkey: append(
				[]byte(nil), s.serverPubKey...,
			),
		},
		Expiry: timestamppb.New(time.Now().Add(time.Hour)),
	}, nil
}

type createInSwapResult struct {
	cfg *swaps.InSwapConfig
	err error
}

// TestSwapServerClientsWaitForLateGRPCServer verifies the daemon-owned gRPC
// swap server clients wait through a startup connection refusal.
func TestSwapServerClientsWaitForLateGRPCServer(t *testing.T) {
	t.Parallel()

	addr := reserveLoopbackAddr(t)
	clientPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	clients, err := newSwapServerClients(
		&waved.SwapConfig{
			ServerTransport: waved.RPCTransportGRPC,
			ServerInsecure:  true,
		},
		addr, func(context.Context, string) (string, error) {
			return "auth", nil
		}, testCreditAccountSigner(t, clientPriv), nil,
	)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, clients.cleanup())
	}()

	clientKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()

	resultChan := make(chan createInSwapResult, 1)
	discovery := make(chan error, 1)
	go func() {
		client := swaps.NewSwapClient(clients.server, nil, nil, nil)
		discovery <- client.CheckArkChannels(ctx)
	}()
	go func() {
		cfg, err := clients.server.CreateInSwap(
			ctx, "invoice", 1_000, clientKey.PubKey(), nil,
		)
		resultChan <- createInSwapResult{
			cfg: cfg,
			err: err,
		}
	}()

	select {
	case result := <-resultChan:
		require.Failf(
			t, "CreateInSwap returned before swap server start",
			"err=%v", result.err,
		)

	case <-time.After(50 * time.Millisecond):
	}

	stopServer := startLateSwapServer(t, addr)
	defer stopServer()

	// The check shares the reconnecting transport. A refusal before the
	// server starts must not surface as a channel operation failure.
	require.NoError(t, <-discovery)

	select {
	case result := <-resultChan:
		require.NoError(t, result.err)
		require.Equal(t, int64(10_000), result.cfg.AmountSat)

	case <-ctx.Done():
		require.FailNow(
			t, "CreateInSwap did not complete after server start",
		)
	}
}

// testCreditAccountSigner returns a deterministic account-request signer for
// swap transport tests.
func testCreditAccountSigner(t *testing.T,
	privKey *btcec.PrivateKey) swaps.CreditAccountAuthorizationSigner {

	t.Helper()

	return func(_ context.Context, accountKey []byte,
		requestDigest [32]byte, expiresAtUnix int64,
		nonce [swaprpc.CreditAccountNonceSize]byte) (*schnorr.Signature,
		error) {

		require.Equal(
			t, privKey.PubKey().SerializeCompressed(), accountKey,
		)
		digest := swaprpc.CreditAccountAuthDigest(
			privKey.PubKey().SerializeCompressed(), requestDigest,
			expiresAtUnix, nonce[:],
		)

		return schnorr.Sign(privKey, digest[:])
	}
}

// TestSwapServerClientsBestEffortReadsFailFast verifies optional read-only
// calls do not consume their parent wallet RPC's deadline while swapd is
// unavailable.
func TestSwapServerClientsBestEffortReadsFailFast(t *testing.T) {
	t.Parallel()

	addr := reserveLoopbackAddr(t)
	clientPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	clients, err := newSwapServerClients(
		&waved.SwapConfig{
			ServerTransport: waved.RPCTransportGRPC,
			ServerInsecure:  true,
		},
		addr, func(context.Context, string) (string, error) {
			return "auth", nil
		}, testCreditAccountSigner(t, clientPriv), nil,
	)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, clients.cleanup())
	}()

	creditClient, ok := clients.server.(interface {
		ListCredits(context.Context, []byte,
			uint32) (*swaps.CreditSnapshot, error)
	})
	require.True(t, ok)

	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()

	_, err = creditClient.ListCredits(
		ctx, clientPriv.PubKey().SerializeCompressed(), 10,
	)
	require.Error(t, err)
	require.Equal(t, codes.Unavailable, status.Code(err))
	require.NoError(t, ctx.Err())
}

// TestSwapServerOperationWaitsForReady verifies the reconnect policy includes
// required admission checks while excluding optional and unrelated RPCs.
func TestSwapServerOperationWaitsForReady(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name   string
		method string
		wait   bool
	}{
		{
			name:   "channel admission",
			method: swaprpc.SwapService_GetInfo_FullMethodName,
			wait:   true,
		},
		{
			name: "request channel ID",
			method: swaprpc.
				SwapService_RequestChannelId_FullMethodName,
			wait: true,
		},
		{
			name:   "create in swap",
			method: swaprpc.SwapService_CreateInSwap_FullMethodName,
			wait:   true,
		},
		{
			name:   "create credit",
			method: swaprpc.SwapService_CreateCredit_FullMethodName,
			wait:   true,
		},
		{
			name:   "redeem credit",
			method: swaprpc.SwapService_RedeemCredit_FullMethodName,
			wait:   true,
		},
		{
			name: "authorize refund",
			method: swaprpc.
				SwapService_AuthorizeInSwapRefund_FullMethodName,
			wait: true,
		},
		{
			name: "acknowledge out swap",
			method: swaprpc.
				SwapService_AcknowledgeOutSwapHtlc_FullMethodName,
			wait: true,
		},
		{
			name: "sign in swap forfeit",
			method: swaprpc.
				SwapService_SignInSwapForfeit_FullMethodName,
			wait: true,
		},
		{
			name: "submit out swap forfeit",
			method: swaprpc.
				SwapService_SubmitOutSwapForfeitSignature_FullMethodName,
			wait: true,
		},
		{
			name:   "quote in swap",
			method: swaprpc.SwapService_QuoteInSwap_FullMethodName,
		},
		{
			name:   "list credits",
			method: swaprpc.SwapService_ListCredits_FullMethodName,
		},
		{
			name:   "mailbox send",
			method: mailboxpb.MailboxService_Send_FullMethodName,
			wait:   true,
		},
		{
			name:   "mailbox pull",
			method: mailboxpb.MailboxService_Pull_FullMethodName,
		},
		{
			name:   "future swap method",
			method: "/swaprpc.SwapService/FutureOperation",
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			require.Equal(
				t, testCase.wait,
				swapServerOperationWaitsForReady(
					testCase.method,
				),
			)
		})
	}
}

// reserveLoopbackAddr returns an unused TCP address and closes its temporary
// listener so the test client can observe a connection refusal.
func reserveLoopbackAddr(t *testing.T) string {
	t.Helper()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	addr := listener.Addr().String()
	require.NoError(t, listener.Close())

	return addr
}

// startLateSwapServer starts the fake swap service on the previously refused
// address.
func startLateSwapServer(t *testing.T, addr string) func() {
	t.Helper()

	listener, err := net.Listen("tcp", addr)
	require.NoError(t, err)

	serverKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	server := grpc.NewServer()
	swaprpc.RegisterSwapServiceServer(server, &lateSwapServiceServer{
		serverPubKey: serverKey.PubKey().SerializeCompressed(),
	})

	serveErr := make(chan error, 1)
	go func() {
		serveErr <- server.Serve(listener)
	}()

	return func() {
		server.Stop()
		require.NoError(t, <-serveErr)
	}
}

func TestDefaultLocalSwapServerUsesInsecureTransport(t *testing.T) {
	t.Parallel()

	cfg := &waved.SwapConfig{}

	require.True(
		t, useInsecureSwapServerTransport(
			cfg, "localhost:10030",
		),
	)
	require.Equal(
		t, "http://localhost:10030",
		swapServerRESTBaseURL(cfg, "localhost:10030"),
	)
}

func TestRemoteSwapServerUsesTLSByDefault(t *testing.T) {
	t.Parallel()

	cfg := &waved.SwapConfig{}

	require.False(
		t, useInsecureSwapServerTransport(
			cfg, "swap.example.com:10030",
		),
	)
	require.Equal(
		t, "https://swap.example.com:10030",
		swapServerRESTBaseURL(cfg, "swap.example.com:10030"),
	)
}

func TestSwapServerTLSCertPathOverridesLocalFallback(t *testing.T) {
	t.Parallel()

	cfg := &waved.SwapConfig{
		ServerTLSCertPath: "/tmp/swapd.pem",
	}

	require.False(
		t, useInsecureSwapServerTransport(
			cfg, "localhost:10030",
		),
	)
	require.Equal(
		t, "https://localhost:10030",
		swapServerRESTBaseURL(cfg, "localhost:10030"),
	)
}

func requireMailboxAuth(t *testing.T, r *http.Request) {
	t.Helper()

	require.Equal(
		t, "auth-mailbox", r.Header.Get(serverconn.AuthHeaderKey),
	)
}

// newTestSwapClientService builds a daemon-owned worker registry with
// production receive limits and a caller-controlled shutdown hook.
func newTestSwapClientService(client swapRuntimeClient) *swapClientService {
	ctx, cancel := context.WithCancel(context.Background())

	return &swapClientService{
		client:            client,
		log:               btclog.Disabled,
		rootCtx:           ctx,
		cancel:            cancel,
		active:            make(map[string]struct{}),
		maxActiveReceives: waved.DefaultMaxActiveReceiveSwaps,
		pendingReceiveSet: make(map[string]struct{}),
		subscribers: make(
			map[chan *swapclientrpc.SwapSummary]struct{},
		),
	}
}

// testStartPayInvoice returns a signed regtest invoice for StartPay tests that
// need the subserver's local payment-hash preflight to decode a real BOLT-11.
func testStartPayInvoice(t *testing.T, hash lntypes.Hash,
	amountSat int64) string {

	t.Helper()

	invoice, err := zpay32.NewInvoice(
		&chaincfg.RegressionNetParams, hash, time.Now(),
		zpay32.Amount(
			lnwire.MilliSatoshi(amountSat*1000),
		),
		zpay32.Description("swapclientserver test invoice"),
	)
	require.NoError(t, err)

	if amountSat == 0 {
		invoice.MilliSat = nil
	}

	privKey, _ := btcec.PrivKeyFromBytes([]byte{77})
	encoded, err := invoice.Encode(zpay32.MessageSigner{
		SignCompact: func(msg []byte) ([]byte, error) {
			digest := sha256.Sum256(msg)

			return ecdsa.SignCompact(privKey, digest[:], true), nil
		},
	})
	require.NoError(t, err)

	return encoded
}

func testHash(seed byte) lntypes.Hash {
	var hash lntypes.Hash
	for i := range hash {
		hash[i] = seed
	}

	return hash
}

func testSwapPayInvoice(t *testing.T, amountSat btcutil.Amount) string {
	t.Helper()

	invoiceKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	preimage := lntypes.Preimage{0x60, 0x6, 0x60, 0x6}
	invoice, err := zpay32.NewInvoice(
		&chaincfg.RegressionNetParams, preimage.Hash(), time.Now(),
		zpay32.Amount(
			lnwire.NewMSatFromSatoshis(amountSat),
		),
		zpay32.Description("pay"),
	)
	require.NoError(t, err)

	paymentRequest, err := invoice.Encode(zpay32.MessageSigner{
		SignCompact: func(msg []byte) ([]byte, error) {
			return ecdsa.SignCompact(invoiceKey, msg, true), nil
		},
	})
	require.NoError(t, err)

	return paymentRequest
}

type fakeSwapRuntime struct {
	mu sync.Mutex

	summaries []swaps.SwapSummary

	startPaySession     paySwapSession
	startReceiveSession receiveSwapSession
	quotePayResp        *swaps.InSwapQuote
	quotePayErr         error
	startPayErr         error
	createCreditResp    *swaps.CreditOperation
	createCreditErr     error
	redeemCreditResp    *swaps.CreditRedemption
	redeemCreditErr     error
	listCreditsResp     *swaps.CreditSnapshot
	listCreditsErr      error
	recoveryResult      *swaps.SwapserverRecoveryResult
	recoveryErr         error

	quotePayCalls     int
	quotePayInvoice   string
	quotePayMaxFeeSat uint64
	startPayMaxFeeSat uint64
	startPayCalls     int
	startReceiveCalls int
	startReceiveMemo  string

	startReceiveRequestID string
	receiveByRequestID    map[string]swaps.SwapSummary
	startActiveChannel    bool
	startReceiveHook      func()
	createCreditCalls     int
	createCreditReq       swaps.CreateCreditRequest
	redeemCreditCalls     int
	redeemCreditReq       swaps.RedeemCreditRequest
	listCreditsCalls      int
	listCreditsLimit      uint32
	getSummaryCalls       int
	getSummaryHook        func(lntypes.Hash, int)
	listPendingOnly       []bool
	listSummaryErrs       []error
	payResumeCalls        map[lntypes.Hash]int
	receiveResumeCalls    map[lntypes.Hash]int
	receiveDone           map[lntypes.Hash]chan struct{}
	receiveResumeSessions map[lntypes.Hash][]receiveSwapSession

	payResumeCh     chan lntypes.Hash
	receiveResumeCh chan lntypes.Hash
}

func newFakeSwapRuntime(summaries ...swaps.SwapSummary) *fakeSwapRuntime {
	return &fakeSwapRuntime{
		summaries:          summaries,
		payResumeCalls:     make(map[lntypes.Hash]int),
		receiveResumeCalls: make(map[lntypes.Hash]int),
		payResumeCh:        make(chan lntypes.Hash, 8),
		receiveResumeCh:    make(chan lntypes.Hash, 8),
	}
}

func (f *fakeSwapRuntime) QuotePayViaLightning(_ context.Context,
	invoice string, maxFeeSat uint64) (*swaps.InSwapQuote, error) {

	f.mu.Lock()
	defer f.mu.Unlock()

	f.quotePayCalls++
	f.quotePayInvoice = invoice
	f.quotePayMaxFeeSat = maxFeeSat
	if f.quotePayErr != nil {
		return nil, f.quotePayErr
	}
	if f.quotePayResp == nil {
		return nil, errors.New("quote pay response not configured")
	}

	return f.quotePayResp, nil
}

func (f *fakeSwapRuntime) StartPayViaLightning(_ context.Context, _ string,
	maxFeeSat uint64) (paySwapSession, error) {

	f.mu.Lock()
	defer f.mu.Unlock()

	f.startPayCalls++
	f.startPayMaxFeeSat = maxFeeSat
	if f.startPayErr != nil {
		return nil, f.startPayErr
	}
	if f.startPaySession == nil {
		return nil, errors.New("start pay session not configured")
	}

	return f.startPaySession, nil
}

func (f *fakeSwapRuntime) StartReceiveViaLightning(_ context.Context,
	requestID string, _ btcutil.Amount, memo string, activeChannel bool) (
	receiveSwapSession, error) {

	f.mu.Lock()
	defer f.mu.Unlock()

	f.startReceiveCalls++
	f.startReceiveMemo = memo
	f.startReceiveRequestID = requestID
	f.startActiveChannel = activeChannel
	if f.startReceiveHook != nil {
		f.startReceiveHook()
	}
	if f.startReceiveSession == nil {
		return nil, errors.New("start receive session not configured")
	}

	return f.startReceiveSession, nil
}

func (f *fakeSwapRuntime) ResumePayViaLightning(ctx context.Context,
	hash lntypes.Hash) (paySwapSession, error) {

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()

	f.payResumeCalls[hash]++
	f.payResumeCh <- hash

	return &fakePaySession{hash: hash}, nil
}

// ResumeReceiveViaLightning records admission and returns a controlled worker.
func (f *fakeSwapRuntime) ResumeReceiveViaLightning(ctx context.Context,
	hash lntypes.Hash) (receiveSwapSession, error) {

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()

	f.receiveResumeCalls[hash]++
	f.receiveResumeCh <- hash
	resumeIndex := f.receiveResumeCalls[hash] - 1
	sessions := f.receiveResumeSessions[hash]
	if resumeIndex < len(sessions) {
		return sessions[resumeIndex], nil
	}

	return &fakeReceiveSession{hash: hash, done: f.receiveDone[hash]}, nil
}

func (f *fakeSwapRuntime) CreateCredit(_ context.Context,
	req swaps.CreateCreditRequest) (*swaps.CreditOperation, error) {

	f.mu.Lock()
	defer f.mu.Unlock()

	f.createCreditCalls++
	f.createCreditReq = req
	if f.createCreditErr != nil {
		return nil, f.createCreditErr
	}

	return f.createCreditResp, nil
}

func (f *fakeSwapRuntime) RedeemCredit(_ context.Context,
	req swaps.RedeemCreditRequest) (*swaps.CreditRedemption, error) {

	f.mu.Lock()
	defer f.mu.Unlock()

	f.redeemCreditCalls++
	f.redeemCreditReq = req
	if f.redeemCreditErr != nil {
		return nil, f.redeemCreditErr
	}

	return f.redeemCreditResp, nil
}

func (f *fakeSwapRuntime) ListCredits(_ context.Context, limit uint32) (
	*swaps.CreditSnapshot, error) {

	f.mu.Lock()
	defer f.mu.Unlock()

	f.listCreditsCalls++
	f.listCreditsLimit = limit
	if f.listCreditsErr != nil {
		return nil, f.listCreditsErr
	}

	return f.listCreditsResp, nil
}

func (f *fakeSwapRuntime) ReceiveSummaryByRequestID(_ context.Context,
	requestID string) (swaps.SwapSummary, error) {

	f.mu.Lock()
	defer f.mu.Unlock()

	summary, ok := f.receiveByRequestID[requestID]
	if !ok {
		return swaps.SwapSummary{}, swaps.ErrSwapSummaryNotFound
	}

	return summary, nil
}

func (f *fakeSwapRuntime) GetSwapSummary(_ context.Context, hash lntypes.Hash) (
	swaps.SwapSummary, error) {

	f.mu.Lock()
	f.getSummaryCalls++
	call := f.getSummaryCalls
	hook := f.getSummaryHook
	for _, summary := range f.summaries {
		if summary.PaymentHash == hash {
			f.mu.Unlock()
			if hook != nil {
				hook(hash, call)
			}

			return summary, nil
		}
	}
	f.mu.Unlock()
	if hook != nil {
		hook(hash, call)
	}

	return swaps.SwapSummary{}, swaps.ErrSwapSummaryNotFound
}

// ListSwapSummaries injects scan failures before returning durable pending
// rows.
func (f *fakeSwapRuntime) ListSwapSummaries(_ context.Context,
	pendingOnly bool) ([]swaps.SwapSummary, error) {

	f.mu.Lock()
	defer f.mu.Unlock()

	f.listPendingOnly = append(f.listPendingOnly, pendingOnly)
	call := len(f.listPendingOnly)
	if call <= len(f.listSummaryErrs) && f.listSummaryErrs[call-1] != nil {
		return nil, f.listSummaryErrs[call-1]
	}

	summaries := make([]swaps.SwapSummary, 0, len(f.summaries))
	for _, summary := range f.summaries {
		if pendingOnly && !summary.Pending {
			continue
		}

		summaries = append(summaries, summary)
	}

	return summaries, nil
}

// RecoverSwapserverVHTLCs exposes partial results and failures independently.
func (f *fakeSwapRuntime) RecoverSwapserverVHTLCs(context.Context) (
	*swaps.SwapserverRecoveryResult, error) {

	return f.recoveryResult, f.recoveryErr
}

func (f *fakeSwapRuntime) awaitPayResume(t *testing.T, hash lntypes.Hash) {
	t.Helper()

	select {
	case got := <-f.payResumeCh:
		require.Equal(t, hash, got)

	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for pay resume")
	}
}

func (f *fakeSwapRuntime) awaitReceiveResume(t *testing.T, hash lntypes.Hash) {
	t.Helper()

	select {
	case got := <-f.receiveResumeCh:
		require.Equal(t, hash, got)

	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for receive resume")
	}
}

// listSwapSummaryCount returns the number of summary scans made by the fake.
func (f *fakeSwapRuntime) listSwapSummaryCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return len(f.listPendingOnly)
}

func (f *fakeSwapRuntime) startPayCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.startPayCalls
}

func (f *fakeSwapRuntime) startReceiveCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.startReceiveCalls
}

func (f *fakeSwapRuntime) payResumeCount(hash lntypes.Hash) int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.payResumeCalls[hash]
}

func (f *fakeSwapRuntime) receiveResumeCount(hash lntypes.Hash) int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.receiveResumeCalls[hash]
}

func (f *fakeSwapRuntime) sawPendingOnlyList() bool {
	f.mu.Lock()
	defer f.mu.Unlock()

	for _, pendingOnly := range f.listPendingOnly {
		if pendingOnly {
			return true
		}
	}

	return false
}

type fakePaySession struct {
	hash lntypes.Hash
}

func (f *fakePaySession) PaymentHash() lntypes.Hash {
	return f.hash
}

func (f *fakePaySession) Wait(ctx context.Context) (*swaps.PayResult, error) {
	<-ctx.Done()

	return nil, ctx.Err()
}

type fakeReceiveSession struct {
	done    <-chan struct{}
	hash    lntypes.Hash
	invoice string
	waitErr error
}

func (f *fakeReceiveSession) PaymentHash() lntypes.Hash {
	return f.hash
}

func (f *fakeReceiveSession) Invoice() string {
	return f.invoice
}

// Wait blocks until shutdown or an injected transient receive failure.
func (f *fakeReceiveSession) Wait(ctx context.Context) (*swaps.ReceiveResult,
	error) {

	if f.waitErr != nil {
		return nil, f.waitErr
	}

	select {
	case <-f.done:
		return nil, nil

	case <-ctx.Done():
	}

	return nil, ctx.Err()
}

// TestRestartReceiveBacklogMakesFIFOProgress proves the bounded scheduler
// reaches overflow even when earlier workers fail and remain durable/pending.
// New admission cannot jump that backlog, and cancellation drains ownership.
func TestRestartReceiveBacklogMakesFIFOProgress(t *testing.T) {
	t.Parallel()

	const count = maxPendingReceiveWorkers + 4
	summaries := make([]swaps.SwapSummary, count)
	done := make(map[lntypes.Hash]chan struct{}, count)
	for i := range summaries {
		hash := testHash(byte(i + 1))
		summaries[i] = swaps.SwapSummary{
			Direction:   swaps.SwapDirectionReceive,
			PaymentHash: hash,
			CreatedAt:   time.Unix(int64(i+1), 0),
			Pending:     true,
		}
		done[hash] = make(chan struct{})
	}
	client := newFakeSwapRuntime(summaries...)
	client.receiveDone = done
	service := newTestSwapClientService(client)
	service.maxActiveReceives = 1
	defer service.cancel()
	service.resumePending(t.Context())

	for i, summary := range summaries {
		client.awaitReceiveResume(t, summary.PaymentHash)
		service.mu.Lock()
		require.Equal(t, 1, service.activeReceives)
		require.LessOrEqual(
			t, len(service.pendingReceives),
			maxPendingReceiveWorkers,
		)
		service.mu.Unlock()
		require.False(t, service.reserveReceiveWorker())
		if i == count-1 {
			break
		}
		close(done[summary.PaymentHash])
	}
	service.cancel()
	require.Eventually(t, func() bool {
		service.mu.Lock()
		defer service.mu.Unlock()

		return service.activeReceives == 0 &&
			!service.receiveRefillRunning
	}, 2*time.Second, time.Millisecond)
}

// TestReceiveScanCursorWrapsAfterRowRemoval proves terminal row removal and
// later pay rows cannot strand an older receive that needs another attempt.
func TestReceiveScanCursorWrapsAfterRowRemoval(t *testing.T) {
	t.Parallel()
	client := newFakeSwapRuntime()
	service := newTestSwapClientService(client)
	defer service.cancel()
	service.receiveRefillRunning = true
	service.receiveScanCursor = &receiveScanKey{
		created: time.Unix(2, 0), hash: testHash(2),
	}
	old := testHash(1)
	service.scanPendingReceives([]swaps.SwapSummary{
		{Direction: swaps.SwapDirectionReceive, PaymentHash: old,
			CreatedAt: time.Unix(1, 0), Pending: true},
		{Direction: swaps.SwapDirectionPay, PaymentHash: testHash(3),
			CreatedAt: time.Unix(3, 0), Pending: true},
	})
	require.Equal(t, []lntypes.Hash{old}, service.pendingReceives)
}

// TestReceiveScanFillsRaisedWorkerLimit proves overflow refills use available
// capacity immediately, without waiting for an invoice worker to terminate.
func TestReceiveScanFillsRaisedWorkerLimit(t *testing.T) {
	t.Parallel()
	const limit = maxPendingReceiveWorkers + 2
	const count = limit + 3
	summaries := make([]swaps.SwapSummary, count)
	for i := range summaries {
		hash := testHash(0)
		hash[0], hash[1] = byte(i), byte(i>>8)
		summaries[i] = swaps.SwapSummary{
			Direction:   swaps.SwapDirectionReceive,
			PaymentHash: hash,
			CreatedAt:   time.Unix(int64(i), 0), Pending: true,
		}
	}
	client := newFakeSwapRuntime(summaries...)
	client.receiveResumeCh = make(chan lntypes.Hash, count)
	service := newTestSwapClientService(client)
	service.maxActiveReceives = limit
	defer service.cancel()
	service.resumePending(t.Context())
	require.Eventually(t, func() bool {
		service.mu.Lock()
		defer service.mu.Unlock()

		return service.activeReceives == limit &&
			!service.receiveRefillRunning
	}, 3*time.Second, time.Millisecond)
	service.mu.Lock()
	require.Len(t, service.pendingReceives, count-limit)
	service.mu.Unlock()
}

// TestResumePendingPaysDuringReceiveRefill proves receive scan ownership does
// not suppress the independent restart path for persisted pays.
func TestResumePendingPaysDuringReceiveRefill(t *testing.T) {
	t.Parallel()
	hash := testHash(241)
	client := newFakeSwapRuntime(swaps.SwapSummary{
		Direction:   swaps.SwapDirectionPay,
		PaymentHash: hash,
		Pending:     true,
	})
	service := newTestSwapClientService(client)
	defer service.cancel()
	service.receiveRefillRunning = true
	service.resumePending(t.Context())
	client.awaitPayResume(t, hash)
}

// TestStartReceiveReturnsPersistedInvoice proves shutdown or a concurrent scan
// taking ownership after creation cannot hide a successfully created invoice.
func TestStartReceiveReturnsPersistedInvoice(t *testing.T) {
	t.Parallel()
	for _, shutdown := range []bool{false, true} {
		t.Run(fmt.Sprintf("shutdown=%t", shutdown), func(t *testing.T) {
			hash := testHash(242)
			client := newFakeSwapRuntime(swaps.SwapSummary{
				Direction:   swaps.SwapDirectionReceive,
				PaymentHash: hash,
				Pending:     true, AmountSat: 10_000,
			})
			client.startReceiveSession = &fakeReceiveSession{
				hash: hash, invoice: "created-invoice",
			}
			service := newTestSwapClientService(client)
			service.maxActiveReceives = 1
			defer service.cancel()
			client.startReceiveHook = func() {
				if shutdown {
					service.cancel()

					return
				}
				service.enqueuePendingReceive(hash)
			}
			resp, err := service.StartReceive(
				t.Context(),
				&swapclientrpc.StartReceiveRequest{
					AmountSat: 10_000,
				},
			)
			require.NoError(t, err)
			require.Equal(t, "created-invoice", resp.GetInvoice())
			if !shutdown {
				client.awaitReceiveResume(t, hash)
			}
		})
	}
}

// authorizationRuntime exercises the production SDK replay validator while
// keeping worker execution deterministic in daemon admission tests.
type authorizationRuntime struct {
	*fakeSwapRuntime
	validator *swaps.SwapClient
}

// ValidatePayAuthorization delegates to the real swap-store authorization
// boundary, including legacy rows without inferred caps.
func (a *authorizationRuntime) ValidatePayAuthorization(ctx context.Context,
	invoice string, maxFeeSat, maxCreditSat uint64) error {

	return a.validator.ValidatePayAuthorization(
		ctx, invoice, maxFeeSat, maxCreditSat,
	)
}

// TestStartPayReattachesLegacyAuthorization uses a pre-upgrade durable pay row
// and the real SDK validator. Daemon dedup returns the existing swap and starts
// its recovery worker without calling create or assigning a new authorization.
func TestStartPayReattachesLegacyAuthorization(t *testing.T) {
	hash := testHash(78)
	invoice := testStartPayInvoice(t, hash, 10000)
	store, err := swaps.NewSqliteStore(&swaps.SqliteStoreConfig{
		DatabaseFileName: filepath.Join(t.TempDir(), "swaps.db"),
	}, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	key := bridgeTestKey().SerializeCompressed()
	require.NoError(
		t,
		store.Queries().UpsertPaySwap(t.Context(),
			swapsqlc.UpsertPaySwapParams{
				PaymentHash:         hash[:],
				Invoice:             invoice,
				MaxFeeSat:           25,
				State:               "FundingInitiated",
				AmountSat:           10000,
				ClientPubkey:        key,
				OperatorPubkey:      key,
				ServerPubkey:        key,
				VhtlcPkscript:       []byte{},
				VhtlcPolicyTemplate: []byte{},
			},
		),
	)
	validator := swaps.NewSwapClientWithStore(
		nil, &bridgeTestDaemon{
			key: bridgeTestKey(),
		},
		nil,
		nil,
		store,
	)
	validator.SetChainParams(&chaincfg.RegressionNetParams)
	runtime := &authorizationRuntime{
		fakeSwapRuntime: newFakeSwapRuntime(swaps.SwapSummary{
			Direction:   swaps.SwapDirectionPay,
			PaymentHash: hash,
			Invoice:     invoice,
			State:       "FundingInitiated",
			Pending:     true,
			AmountSat:   10000,
		}),
		validator: validator,
	}
	service := newTestSwapClientService(runtime)
	service.chainParams = &chaincfg.RegressionNetParams
	t.Cleanup(service.cancel)
	response, err := service.StartPay(
		t.Context(), &swapclientrpc.StartPayRequest{
			Invoice:      invoice,
			MaxFeeSat:    25,
			MaxCreditSat: 500,
		},
	)
	require.NoError(t, err)
	require.Equal(t, hex.EncodeToString(hash[:]), response.PaymentHash)
	runtime.awaitPayResume(t, hash)
	require.Zero(t, runtime.startPayCount())
	_, err = store.Queries().GetPayAuthorization(t.Context(), hash[:])
	require.ErrorIs(t, err, sql.ErrNoRows)
}
