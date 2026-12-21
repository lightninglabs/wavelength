//go:build systest

package systest

import (
	"context"
	"crypto/sha256"
	"testing"
	"time"

	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/lightninglabs/wavelength/baselib/actor"
	"github.com/lightninglabs/wavelength/chainsource"
	"github.com/lightninglabs/wavelength/txconfirm"
	"github.com/stretchr/testify/require"
)

// cancelAfterWatch lets the real chain source register the confirmation
// watch, then cancels the first caller before txconfirm sees the reply.
type cancelAfterWatch struct {
	actor.ActorRef[chainsource.ChainSourceMsg, chainsource.ChainSourceResp]

	// cancel interrupts the first request after successful registration.
	cancel context.CancelFunc
}

// Ask returns the completed registration future so cancellation hits the
// next step, not the wait for the watch. All other calls pass through.
func (c *cancelAfterWatch) Ask(ctx context.Context,
	msg chainsource.ChainSourceMsg,
) actor.Future[chainsource.ChainSourceResp] {

	future := c.ActorRef.Ask(ctx, msg)
	_, register := msg.(*chainsource.RegisterConfRequest)
	if register && c.cancel != nil {
		if _, err := future.Await(ctx).Unpack(); err == nil {
			c.cancel()
			c.cancel = nil
		}
	}

	return future
}

// TestTxConfirmStartupRetry mines a transaction before starting the tracker.
// A retry after canceled setup must receive the historical confirmation
// without waiting for another block or restarting the actor.
func TestTxConfirmStartupRetry(t *testing.T) {
	ParallelN(t)

	h := NewSysTestHarness(t)
	client, err := h.Harness.BitcoinRPCClient()
	require.NoError(t, err)
	t.Cleanup(client.Shutdown)

	// A deterministic witness output gives the notifier a unique script
	// to find in the already mined block.
	hash := sha256.Sum256([]byte(t.Name()))
	script, err := txscript.NewScriptBuilder().AddOp(txscript.OP_0).
		AddData(hash[:20]).Script()
	require.NoError(t, err)
	hint := h.Harness.BlockCount()
	tx := h.Harness.SignedV3Tx(script, 50_000)
	_, err = client.SendRawTransaction(tx, false)
	require.NoError(t, err)
	block := h.Harness.Generate(1)[0]
	require.Eventually(t, func() bool {
		info, err := h.Harness.LND.Client.GetInfo(h.Context())

		return err == nil && int64(info.BlockHeight) >= block.Height
	}, txConfirmSystestEventTimeout, 200*time.Millisecond)

	ctx, stop := context.WithTimeout(
		h.Context(), txConfirmSystestEventTimeout,
	)
	defer stop()
	firstCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	source := &cancelAfterWatch{
		ActorRef: h.NewChainSourceActor(),
		cancel:   cancel,
	}
	behavior := txconfirm.NewTxBroadcasterActor(txconfirm.Config{
		ChainSource: source,
	})
	instance := actor.NewActor(actor.ActorConfig[
		txconfirm.Msg, txconfirm.Resp,
	]{
		ID:          "txconfirm-startup",
		Behavior:    behavior,
		MailboxSize: 64,
	})
	behavior.SetSelfRef(instance.TellRef())
	instance.Start()
	t.Cleanup(instance.Stop)

	// Wait on the parent context so the error comes from the actor.
	first := newRecordingNotificationRef("first")
	_, err = instance.Ref().Ask(firstCtx, &txconfirm.EnsureConfirmedReq{
		Tx:         tx,
		HeightHint: hint,
		Subscriber: first,
	}).Await(ctx).Unpack()
	require.ErrorContains(t, err, "start broadcast:")
	require.ErrorIs(t, err, context.Canceled)

	retry := newRecordingNotificationRef("retry")
	resp, err := instance.Ref().Ask(ctx, &txconfirm.EnsureConfirmedReq{
		Tx:         tx,
		HeightHint: hint,
		Subscriber: retry,
	}).Await(ctx).Unpack()
	require.NoError(t, err)
	ensured, ok := resp.(*txconfirm.EnsureConfirmedResp)
	require.True(t, ok)
	require.True(t, ensured.Created)

	notice := retry.await(t)
	confirmed, ok := notice.(*txconfirm.TxConfirmed)
	require.True(t, ok, "expected TxConfirmed, got %T", notice)
	require.Equal(t, tx.TxHash(), confirmed.Txid)
	require.Equal(t, int32(block.Height), confirmed.BlockHeight)
	require.Empty(t, first.msgs)
}
