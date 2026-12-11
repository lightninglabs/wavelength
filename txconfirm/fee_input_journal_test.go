package txconfirm

import (
	"context"
	"sync"
	"testing"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightninglabs/wavelength/baselib/actor"
	"github.com/lightninglabs/wavelength/chainbackends"
	"github.com/lightninglabs/wavelength/walletcore"
	"github.com/stretchr/testify/require"
)

// memFeeInputJournal is an in-memory FeeInputJournal.
type memFeeInputJournal struct {
	mu     sync.Mutex
	inputs map[chainhash.Hash]map[wire.OutPoint]*FeeInput
}

// newMemFeeInputJournal returns an empty in-memory journal.
func newMemFeeInputJournal() *memFeeInputJournal {
	return &memFeeInputJournal{
		inputs: make(map[chainhash.Hash]map[wire.OutPoint]*FeeInput),
	}
}

// SaveFeeInput records input for parent.
func (j *memFeeInputJournal) SaveFeeInput(_ context.Context,
	parent chainhash.Hash, input *FeeInput) error {

	j.mu.Lock()
	defer j.mu.Unlock()

	if j.inputs[parent] == nil {
		j.inputs[parent] = make(map[wire.OutPoint]*FeeInput)
	}
	j.inputs[parent][input.Outpoint] = cloneFeeInput(input)

	return nil
}

// ListFeeInputs returns the inputs recorded for parent.
func (j *memFeeInputJournal) ListFeeInputs(_ context.Context,
	parent chainhash.Hash) ([]*FeeInput, error) {

	j.mu.Lock()
	defer j.mu.Unlock()

	inputs := make([]*FeeInput, 0, len(j.inputs[parent]))
	for _, input := range j.inputs[parent] {
		inputs = append(inputs, cloneFeeInput(input))
	}

	return inputs, nil
}

// DeleteFeeInput removes one input recorded for parent.
func (j *memFeeInputJournal) DeleteFeeInput(_ context.Context,
	parent chainhash.Hash, op wire.OutPoint) error {

	j.mu.Lock()
	defer j.mu.Unlock()

	delete(j.inputs[parent], op)

	return nil
}

// DeleteFeeInputs removes every input recorded for parent.
func (j *memFeeInputJournal) DeleteFeeInputs(_ context.Context,
	parent chainhash.Hash) error {

	j.mu.Lock()
	defer j.mu.Unlock()

	delete(j.inputs, parent)

	return nil
}

// recorded returns the outpoints recorded for parent.
func (j *memFeeInputJournal) recorded(parent chainhash.Hash) []wire.OutPoint {
	j.mu.Lock()
	defer j.mu.Unlock()

	ops := make([]wire.OutPoint, 0, len(j.inputs[parent]))
	for op := range j.inputs[parent] {
		ops = append(ops, op)
	}

	return ops
}

// TestCPFPBroadcasterRestoresLiveChildFeeInput verifies that after a restart
// a replacement child double-spends the live child's fee input, which the
// wallet no longer lists, and that eviction clears the record.
func TestCPFPBroadcasterRestoresLiveChildFeeInput(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	parent := makeTestTx(true)
	parentTxid := parent.TxHash()
	utxo := makeWalletUTXOWithAmount(10_000_000, 0xf3)
	wallet := &fakeWallet{utxos: []*walletcore.Utxo{utxo}}
	chain := newFakeChainSourceRef(100)
	journal := newMemFeeInputJournal()
	newBroadcaster := func(journal FeeInputJournal) *CPFPBroadcaster {
		return NewCPFPBroadcaster(BroadcasterConfig{
			ChainSource:     chain,
			Wallet:          wallet,
			FeeInputJournal: journal,
		})
	}
	bump := func(b *CPFPBroadcaster, height int32) (*BroadcastResult,
		error) {

		return b.Submit(ctx, height, &BroadcastRequest{
			Tx:                       parent,
			IsFeeBump:                true,
			TargetFeeRateSatPerVByte: 20,
		})
	}

	_, err := newBroadcaster(journal).Submit(
		ctx, 100, &BroadcastRequest{Tx: parent},
	)
	require.NoError(t, err)
	require.Equal(
		t, []wire.OutPoint{utxo.Outpoint}, journal.recorded(parentTxid),
	)

	// The live child spends the coin, so the wallet no longer lists it.
	// Without the journal a restarted broadcaster has nothing to spend.
	wallet.utxos = nil
	_, err = bump(newBroadcaster(nil), 101)
	require.ErrorIs(t, err, ErrCPFPFeeInputUnavailable)

	b := newBroadcaster(journal)
	result, err := bump(b, 101)
	require.NoError(t, err)
	require.NotNil(t, result.ChildTxid)

	chain.mu.Lock()
	last := chain.packageCalls[len(chain.packageCalls)-1]
	chain.mu.Unlock()
	require.Equal(t, *result.ChildTxid, last.Child.TxHash())
	require.Equal(
		t, utxo.Outpoint, childFeeOutpoint(t, last.Child, parentTxid),
	)

	b.Evict(ctx, parentTxid)
	require.Empty(t, journal.recorded(parentTxid))
}

// TestCPFPBroadcasterSkipsRecordedInputHeldElsewhere verifies that a recorded
// input another parent holds after a restart stays with that parent.
func TestCPFPBroadcasterSkipsRecordedInputHeldElsewhere(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	first := makeTestTx(true)
	second := makeTestTx(true)
	second.LockTime = 1
	utxo := makeWalletUTXOWithAmount(10_000_000, 0xf4)
	journal := newMemFeeInputJournal()
	input := feeInputFromWalletUTXO(utxo)
	require.NoError(t, journal.SaveFeeInput(ctx, first.TxHash(), input))

	b := NewCPFPBroadcaster(BroadcasterConfig{
		ChainSource:     newFakeChainSourceRef(100),
		Wallet:          &fakeWallet{},
		FeeInputJournal: journal,
	})
	b.reserveFeeInput(ctx, second.TxHash(), input)

	b.loadJournaledFeeInputs(ctx, first.TxHash())
	state := b.parentStates[first.TxHash()]
	require.NotNil(t, state)
	require.NotContains(t, state.UsedFeeOutpoints, utxo.Outpoint)
	require.Contains(
		t, b.parentStates[second.TxHash()].UsedFeeOutpoints,
		utxo.Outpoint,
	)
}

// TestCPFPBroadcasterReleasesRestoredInputSpentElsewhere verifies that a
// restored input the chain reports spent is released, so the next bump selects
// a fresh coin instead of failing on the same input forever.
func TestCPFPBroadcasterReleasesRestoredInputSpentElsewhere(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	parent := makeTestTx(true)
	parentTxid := parent.TxHash()
	spent := makeWalletUTXOWithAmount(10_000_000, 0xf5)
	fresh := makeWalletUTXOWithAmount(20_000_000, 0xf6)
	journal := newMemFeeInputJournal()
	require.NoError(
		t,
		journal.SaveFeeInput(
			ctx, parentTxid, feeInputFromWalletUTXO(spent),
		),
	)

	wallet := &fakeWallet{utxos: []*walletcore.Utxo{fresh}}
	chain := newFakeChainSourceRef(100)
	chain.packageErr = chainbackends.NewPackageTxError(
		"child", chainhash.Hash{0xf5}, "bad-txns-inputs-missingorspent",
	)
	b := NewCPFPBroadcaster(BroadcasterConfig{
		ChainSource:     chain,
		Wallet:          wallet,
		FeeInputJournal: journal,
	})
	bump := func(height int32) (*BroadcastResult, error) {
		return b.Submit(ctx, height, &BroadcastRequest{
			Tx:                       parent,
			IsFeeBump:                true,
			TargetFeeRateSatPerVByte: 20,
		})
	}

	_, err := bump(101)
	require.Error(t, err)
	leases, _, _ := wallet.leaseSnapshot()
	require.Contains(t, leases, spent.Outpoint)
	require.False(t, b.feeOutpointReserved(parentTxid, spent.Outpoint))
	require.Empty(t, journal.recorded(parentTxid))

	chain.packageErr = nil
	result, err := bump(102)
	require.NoError(t, err)
	require.NotNil(t, result.ChildTxid)

	chain.mu.Lock()
	last := chain.packageCalls[len(chain.packageCalls)-1]
	chain.mu.Unlock()
	require.Equal(
		t, fresh.Outpoint, childFeeOutpoint(t, last.Child, parentTxid),
	)
}

// TestOnStopKeepsRecordedFeeInputs verifies that stopping the actor while a
// child is live keeps the parent's recorded fee input, so the restarted actor
// replaces the child by spending the same input.
func TestOnStopKeepsRecordedFeeInputs(t *testing.T) {
	t.Parallel()

	tx := makeTestTx(true)
	parentTxid := tx.TxHash()
	utxo := makeWalletUTXOWithAmount(10_000_000, 0xf7)
	wallet := &fakeWallet{utxos: []*walletcore.Utxo{utxo}}
	chain := newFakeChainSourceRef(100)
	journal := newMemFeeInputJournal()
	cfg := Config{
		ChainSource:           chain,
		Wallet:                wallet,
		FeeInputJournal:       journal,
		FeeBumpIntervalBlocks: 1,
	}

	ref, behavior := newTestActor(t, cfg)
	mustEnsure(t, ref.Ref(), &EnsureConfirmedReq{
		Tx:         tx,
		Subscriber: actor.NewChannelTellOnlyRef[Notification]("a", 4),
	})
	require.Equal(
		t, []wire.OutPoint{utxo.Outpoint}, journal.recorded(parentTxid),
	)

	require.NoError(t, behavior.OnStop(t.Context()))
	require.Equal(
		t, []wire.OutPoint{utxo.Outpoint}, journal.recorded(parentTxid),
	)

	// The live child spends the coin, so the restarted wallet hides it.
	wallet.mu.Lock()
	wallet.utxos = nil
	wallet.mu.Unlock()

	restarted, _ := newTestActor(t, cfg)
	mustEnsure(t, restarted.Ref(), &EnsureConfirmedReq{
		Tx:         tx,
		Subscriber: actor.NewChannelTellOnlyRef[Notification]("b", 4),
	})

	chain.mu.Lock()
	last := chain.packageCalls[len(chain.packageCalls)-1]
	chain.mu.Unlock()
	require.Equal(
		t, utxo.Outpoint, childFeeOutpoint(t, last.Child, parentTxid),
	)
}
