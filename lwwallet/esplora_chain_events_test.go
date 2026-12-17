package lwwallet

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	btcaddr "github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/btcsuite/btclog/v2"
	"github.com/btcsuite/btcwallet/chain"
	"github.com/stretchr/testify/require"
)

// TestEsploraManagerChainEvents checks the managed KVDB syncer records a
// payment and its confirmed spend, then follows a competing branch.
func TestEsploraManagerChainEvents(t *testing.T) {
	t.Parallel()

	stub := newRawBlockStubChain(0)
	server := newIndexServer(t, 0, stub.handler(t))
	cfg := testWalletConfig(
		server.URL, t.TempDir(),
		bytes.Repeat(
			[]byte{1}, 32,
		),
		[]byte("test-password"),
	)
	w, err := New(cfg)
	require.NoError(t, err)
	require.NoError(t, w.Start())
	t.Cleanup(w.Stop)

	// This includes real key derivation and a full recovery scan on
	// rollback. Use the test runner's budget, not the channel timeout.
	ctx := t.Context()
	require.NoError(t, w.BtcWallet.WaitForSync(ctx))
	// A tip at the same height on a different fork is not a committed
	// match. Hold the poller there without delivering a wallet event.
	w.tipPoller.mu.Lock()
	w.tipPoller.tipHash[0] ^= 1
	w.tipPoller.mu.Unlock()
	waitCtx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	err = w.WaitForSync(waitCtx)
	cancel()
	w.tipPoller.mu.Lock()
	w.tipPoller.tipHash[0] ^= 1
	w.tipPoller.mu.Unlock()
	require.ErrorIs(t, err, context.DeadlineExceeded)

	addr, err := w.NewAddress(ctx)
	require.NoError(t, err)
	script, err := txscript.PayToAddrScript(addr)
	require.NoError(t, err)
	funding := payTo(script, 50_000)
	funding.TxIn[0].PreviousOutPoint = wire.OutPoint{
		Hash: chainhash.Hash{
			1,
		},
	}
	installSpendWatchBlock(stub, 1, funding)
	w.tipPoller.poll()
	require.NoError(t, w.WaitForSync(ctx))
	balance, err := w.BtcWallet.ConfirmedBalance(1, "")
	require.NoError(t, err)
	require.EqualValues(t, 50_000, balance)

	external, _ := testScript(t, 9)
	for i, amount := range []int64{49_000, 48_000} {
		spend := payTo(external, amount)
		spend.TxIn[0].PreviousOutPoint = wire.OutPoint{
			Hash: funding.TxHash(),
		}
		installSpendWatchBlock(stub, 2, spend)
		if i > 0 {
			// A strictly longer branch makes the height barrier
			// wait for the replacement instead of the old tip.
			stub.reveal(3)
		}
		w.tipPoller.poll()
		require.NoError(t, w.WaitForSync(ctx), "spend %d", i)
		hash := spend.TxHash()
		detail, err := w.BtcWallet.GetTransactionDetails(&hash)
		require.NoError(t, err)
		require.NotNil(t, detail.BlockHash)
		require.Equal(t, stub.hashFor(2), *detail.BlockHash)
		balance, err = w.BtcWallet.ConfirmedBalance(1, "")
		require.NoError(t, err)
		require.Zero(t, balance)
	}
}

// TestEsploraCancelRequests interrupts recovery HTTP before Manager.Stop
// without closing or disabling the live block stream.
func TestEsploraCancelRequests(t *testing.T) {
	t.Parallel()

	started := make(chan struct{})
	release := make(chan struct{})
	stub := newRawBlockStubChain(0)
	mux := http.NewServeMux()
	mux.HandleFunc("/", stub.handler(t))
	mux.HandleFunc("/block-height/99", func(_ http.ResponseWriter,
		req *http.Request) {

		close(started)
		select {
		case <-req.Context().Done():
		case <-release:
		}
	})
	srv := mockEsploraServer(t, mux.ServeHTTP)
	defer close(release)
	svc := startEventChain(t, srv.URL)
	sub := svc.SubscribeChainEvents(t.Context())
	require.NoError(t, svc.NotifyBlocks())

	result := make(chan error, 1)
	go func() {
		_, err := svc.GetBlockHash(99)
		result <- err
	}()
	select {
	case <-started:
	case <-time.After(reorgTestTimeout):
		t.Fatal("request did not start")
	}

	svc.cancelRequests()
	select {
	case err := <-result:
		require.ErrorIs(t, err, context.Canceled)

	case <-time.After(reorgTestTimeout):
		t.Fatal("request did not stop")
	}

	stub.reveal(1)
	svc.tipPoller.poll()
	require.Equal(t, stub.hashFor(1), nextChainEvent(t, sub).Block.Hash)
}

// newEventChain starts a service on a mutable genesis-only chain.
func newEventChain(t *testing.T) (*EsploraChainService, *rawBlockStubChain) {
	t.Helper()

	stub := newRawBlockStubChain(0)
	srv := mockEsploraServer(t, stub.handler(t))

	return startEventChain(t, srv.URL), stub
}

// startEventChain uses the lifecycle fixture's idle poller. Tests poll
// explicitly after changing the served chain.
func startEventChain(t *testing.T, url string) *EsploraChainService {
	t.Helper()

	cfg := testWalletConfig(url, "", nil, nil)
	client := NewEsploraClient(url, btclog.Disabled)
	poller := NewTipPoller(client, cfg.PollInterval, btclog.Disabled)
	require.NoError(t, poller.Start())
	t.Cleanup(poller.Stop)

	svc := NewEsploraChainService(client, poller, btclog.Disabled)
	require.NoError(t, svc.Start(t.Context()))
	t.Cleanup(func() {
		svc.Stop()
		svc.WaitForShutdown()
	})

	return svc
}

// nextChainEvent bounds the wait for an ordered event from the poller.
func nextChainEvent(t *testing.T, sub chain.EventSubscription) chain.Event {
	t.Helper()

	select {
	case event, ok := <-sub.BlockEvents():
		require.True(t, ok, "subscription ended: %v", sub.Err())

		return event

	case <-time.After(reorgTestTimeout):
		t.Fatal("missing chain event")

		return chain.Event{}
	}
}

// TestEsploraScopedChainEvents exercises live discovery, scriptless output
// watches, legacy isolation, and a competing spend after a same-height fork.
func TestEsploraScopedChainEvents(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	svc, stub := newEventChain(t)
	owner := svc.SubscribeChainEvents(ctx)
	restored := svc.SubscribeChainEvents(ctx)
	other := svc.SubscribeChainEvents(ctx)
	script, addr := testScript(t, 1)
	external, _ := testScript(t, 2)
	funding := payTo(script, 50_000)
	coin := wire.OutPoint{Hash: funding.TxHash()}

	require.NoError(t, owner.WatchAddrs(ctx, []btcaddr.Address{addr}))
	require.NoError(
		t,
		restored.WatchOutputs(
			ctx, []chain.WatchedOutput{
				{OutPoint: coin},
			},
		),
	)
	require.ErrorIs(
		t,
		other.WatchAddrs(
			ctx, []btcaddr.Address{
				addr, nil,
			},
		),
		chain.ErrInvalidParam,
	)
	require.NoError(t, svc.NotifySpent([]*wire.OutPoint{&coin}))
	require.NoError(t, svc.NotifyBlocks())
	requireNotification[chain.ClientConnected](t, svc.Notifications())

	installSpendWatchBlock(stub, 1, funding)
	svc.tipPoller.poll()
	got := nextChainEvent(t, owner)
	require.Equal(t, chain.EventBlockConnected, got.Type)
	require.Equal(t, stub.hashFor(0), got.PrevBlock)
	require.Equal(t, stub.hashFor(1), got.Block.Hash)
	require.Len(t, got.RelevantTxs, 1)
	require.Equal(t, funding.TxHash(), got.RelevantTxs[0].Hash)
	require.Empty(t, nextChainEvent(t, restored).RelevantTxs)
	require.Empty(t, nextChainEvent(t, other).RelevantTxs)
	require.Empty(t, readSpendWatchBlock(t, svc).RelevantTxs)

	for i, amount := range []int64{49_000, 48_000} {
		oldTip, _, err := svc.GetBestBlock()
		require.NoError(t, err)
		spend := payTo(external, amount)
		spend.TxIn[0].PreviousOutPoint = coin
		installSpendWatchBlock(stub, 2, spend)
		svc.tipPoller.poll()

		if i > 0 {
			for _, sub := range []chain.EventSubscription{
				owner, restored, other,
			} {
				detach := nextChainEvent(t, sub)
				require.Equal(
					t, chain.EventBlockDisconnected,
					detach.Type,
				)
				require.Equal(t, *oldTip, detach.Block.Hash)
				require.Empty(t, detach.RelevantTxs)
			}
			requireNotification[chain.BlockDisconnected](
				t, svc.Notifications(),
			)
		}

		for _, sub := range []chain.EventSubscription{owner, restored} {
			event := nextChainEvent(t, sub)
			require.Equal(t, chain.EventBlockConnected, event.Type)
			require.Equal(t, stub.hashFor(1), event.PrevBlock)
			require.Equal(t, stub.hashFor(2), event.Block.Hash)
			require.Len(t, event.RelevantTxs, 1)
			require.Equal(
				t, spend.TxHash(), event.RelevantTxs[0].Hash,
			)
		}

		require.Empty(t, nextChainEvent(t, other).RelevantTxs)
		require.Len(t, readSpendWatchBlock(t, svc).RelevantTxs, 1)
	}
}

// TestEsploraRescanFindsSameBlockSpend checks that index order cannot hide
// a changeless child of a newly discovered credit.
func TestEsploraRescanFindsSameBlockSpend(t *testing.T) {
	t.Parallel()

	idx := newFakeIndex()
	script, addr := testScript(t, 3)
	external, _ := testScript(t, 4)
	parent := payTo(script, 50_000)
	child := payTo(external, 49_000)
	child.TxIn[0].PreviousOutPoint = wire.OutPoint{Hash: parent.TxHash()}
	meta := idx.addBlock(t, 1, parent, child)
	idx.addTx(t, parent, 1, meta.Hash)
	idx.addTx(t, child, 1, meta.Hash, script)
	svc := idx.serve(t)
	require.NoError(t, svc.Rescan(&meta.Hash, []btcaddr.Address{addr}, nil))
	got := readSpendWatchBlock(t, svc)
	require.Len(t, got.RelevantTxs, 2)
	require.Equal(t, parent.TxHash(), got.RelevantTxs[0].Hash)
	require.Equal(t, child.TxHash(), got.RelevantTxs[1].Hash)
	require.Zero(t, idx.rawBlockFetches)
}

// TestEsploraEventFetchFailure verifies that the syncer learns about a
// failed fetch without waiting for another tip. Legacy delivery still fills
// the pinned gap before announcing the next height.
func TestEsploraEventFetchFailure(t *testing.T) {
	t.Parallel()

	svc, stub := newEventChain(t)
	sub := svc.SubscribeChainEvents(t.Context())
	script, addr := testScript(t, 5)
	addrs := []btcaddr.Address{addr}
	require.NoError(t, sub.WatchAddrs(t.Context(), addrs))
	require.NoError(t, svc.NotifyBlocks())
	requireNotification[chain.ClientConnected](t, svc.Notifications())

	funding := payTo(script, 50_000)
	installSpendWatchBlock(stub, 1, funding)
	stub.failRawForHeight(1, 1)
	svc.tipPoller.poll()
	select {
	case <-sub.Done():
	case <-time.After(reorgTestTimeout):
		t.Fatal("failed block fetch did not retire reader")
	}
	require.ErrorContains(t, sub.Err(), "block at 1")
	require.Empty(t, sub.BlockEvents())
	requireCursor(t, svc, 0)

	require.NoError(t, svc.WatchAddrsFromTip(t.Context(), addrs))
	stub.reveal(2)
	svc.tipPoller.poll()
	first := readSpendWatchBlock(t, svc)
	require.Len(t, first.RelevantTxs, 1)
	require.Equal(t, funding.TxHash(), first.RelevantTxs[0].Hash)
	require.Equal(t, int32(2), readSpendWatchBlock(t, svc).Block.Height)
}

// TestEsploraEventBackpressure pins the managed-only startup bound, lossless
// legacy activation, and retirement of just the overflowing managed reader.
func TestEsploraEventBackpressure(t *testing.T) {
	t.Parallel()

	svc, stub := newEventChain(t)
	fast := svc.SubscribeChainEvents(t.Context())
	slow := svc.SubscribeChainEvents(t.Context())
	require.NoError(t, svc.NotifyBlocks())
	last := int32(cap(slow.BlockEvents()) + 1)
	for _, end := range []int32{last / 2, last} {
		_, start, err := svc.GetBestBlock()
		require.NoError(t, err)
		stub.reveal(end)
		svc.tipPoller.poll()
		for h := start + 1; h <= end; h++ {
			got := nextChainEvent(t, fast)
			require.Equal(t, h, got.Block.Height)
			require.Equal(t, stub.hashFor(h-1), got.PrevBlock)
		}

		if start == 0 {
			require.Len(t, svc.Notifications(), 20)
			requireNotification[chain.ClientConnected](
				t, svc.Notifications(),
			)
			for len(svc.Notifications()) > 0 {
				<-svc.Notifications()
			}

			continue
		}

		for h := start + 1; h <= end; h++ {
			got := readSpendWatchBlock(t, svc)
			require.Equal(t, h, got.Block.Height)
		}
	}
	require.ErrorIs(t, slow.Err(), chain.ErrEventSubscriptionBufferFull)
	require.Equal(t, cap(slow.BlockEvents()), len(slow.BlockEvents()))
	require.NoError(t, fast.Err())
}

// TestEsploraEventRetirement checks context cancellation, explicit removal,
// source shutdown and watch requests against a retired reader.
func TestEsploraEventRetirement(t *testing.T) {
	t.Parallel()

	svc, _ := newEventChain(t)
	ctx, cancel := context.WithCancel(t.Context())
	sub := svc.SubscribeChainEvents(ctx)
	cancel()
	select {
	case <-sub.Done():
	case <-time.After(reorgTestTimeout):
		t.Fatal("idle cancellation did not retire reader")
	}
	require.ErrorIs(t, sub.Err(), context.Canceled)
	require.ErrorIs(t, sub.WatchOutputs(t.Context(), nil), context.Canceled)
	require.ErrorIs(t, svc.WatchAddrsFromTip(ctx, nil), context.Canceled)
	require.ErrorIs(
		t, svc.SubscribeChainEvents(ctx).Err(), context.Canceled,
	)

	sub = svc.SubscribeChainEvents(t.Context())
	sub.Cancel()
	sub.Cancel()
	require.ErrorIs(t, sub.Err(), context.Canceled)

	sub = svc.SubscribeChainEvents(t.Context())
	svc.Stop()
	svc.WaitForShutdown()
	require.NoError(t, sub.Err())
	_, open := <-sub.Done()
	require.False(t, open)
	_, open = <-sub.MempoolTxns()
	require.False(t, open)
	_, open = <-sub.BlockEvents()
	require.False(t, open)
}

// TestEsploraBlockHeight checks hash validation and error propagation for
// history queries, including an endpoint returning another block's metadata.
func TestEsploraBlockHeight(t *testing.T) {
	t.Parallel()

	svc, stub := newEventChain(t)
	stub.reveal(1)
	hash := stub.hashFor(1)
	height, err := svc.GetBlockHeight(&hash)
	require.NoError(t, err)
	require.EqualValues(t, 1, height)
	_, err = svc.GetBlockHeight(nil)
	require.ErrorIs(t, err, chain.ErrInvalidParam)

	unknown := chainhash.Hash{1}
	_, err = svc.GetBlockHeight(&unknown)
	require.ErrorContains(t, err, "404")

	badID := func(w http.ResponseWriter, _ *http.Request) {
		_, err := w.Write([]byte(`{"id":"01","height":1}`))
		require.NoError(t, err)
	}
	srv := mockEsploraServer(t, badID)
	bad := NewEsploraChainService(
		NewEsploraClient(srv.URL, btclog.Disabled), nil,
		btclog.Disabled,
	)
	_, err = bad.GetBlockHeight(&hash)
	require.ErrorContains(t, err, "block id mismatch")
}

// TestEsploraManagedBatches checks ordered, complete reads and explicit
// errors for unavailable filters and failed block fetches.
func TestEsploraManagedBatches(t *testing.T) {
	t.Parallel()

	svc, stub := newEventChain(t)
	stub.reveal(2)
	hashes, err := svc.GetBlockHashes(1, 2)
	require.NoError(t, err)
	require.Equal(
		t, []chainhash.Hash{stub.hashFor(1), stub.hashFor(2)}, hashes,
	)
	_, err = svc.GetBlockHashes(2, 1)
	require.ErrorIs(t, err, chain.ErrInvalidParam)
	_, err = svc.GetCFilter(&hashes[0], wire.GCSFilterRegular)
	require.ErrorIs(t, err, errors.ErrUnsupported)
	_, err = svc.GetCFilters(hashes, wire.GCSFilterRegular)
	require.ErrorIs(t, err, errors.ErrUnsupported)

	stub.failRawForHeight(2, 1)
	blocks, err := svc.GetBlocks(hashes)
	require.Error(t, err)
	require.Nil(t, blocks)
	hashes[0], hashes[1] = hashes[1], hashes[0]
	blocks, err = svc.GetBlocks(hashes)
	require.NoError(t, err)
	headers, err := svc.GetBlockHeaders(hashes)
	require.NoError(t, err)
	for i, hash := range hashes {
		require.Equal(t, hash, blocks[i].BlockHash())
		require.Equal(t, hash, headers[i].BlockHash())
	}
}
