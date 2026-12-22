package waved

import (
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/psbt/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/btcsuite/btclog/v2"
	"github.com/lightninglabs/wavelength/db"
	"github.com/lightninglabs/wavelength/lib/arkscript"
	"github.com/lightninglabs/wavelength/lib/types"
	"github.com/lightninglabs/wavelength/vtxo"
	"github.com/lightningnetwork/lnd/clock"
	"github.com/stretchr/testify/require"
)

// TestChannelCoinHistory checks that a coin's history covers the round it came
// from and every transfer since, and that two coins of one transfer do not
// count it twice.
func TestChannelCoinHistory(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	operator, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	server := &Server{
		log: btclog.Disabled, db: db.NewTestSqliteDB(t),
		clk: clock.NewTestClock(time.Now()),
	}
	server.vtxoStore = db.NewStore(
		server.db.DB, server.db.Queries, server.db.Backend(),
		server.log,
	).NewVTXOStore(server.clk)

	// The round's tree has one signed transaction.
	root, _ := newSendOORTestVTXO(t, operator.PubKey(), 0x51, 90_000)
	round := recoveryTestFragment(root.CommitmentTxID, 0)
	digest := chainhash.HashB([]byte("tree"))
	signature, err := schnorr.Sign(operator, digest)
	require.NoError(t, err)
	round.TreePath.Root.Outputs = []*wire.TxOut{
		wire.NewTxOut(int64(root.Amount), root.PkScript),
		arkscript.AnchorOutput(),
	}
	round.TreePath.Root.AddSignature(signature)
	root.Ancestry = []vtxo.Ancestry{round}

	// One transfer spends that coin and pays two outputs to the wallet.
	checkpoint := wire.NewMsgTx(3)
	checkpoint.AddTxIn(wire.NewTxIn(&root.Outpoint, nil, nil))
	checkpoint.AddTxOut(
		wire.NewTxOut(int64(root.Amount), root.PkScript),
	)
	checkpoint.AddTxOut(arkscript.AnchorOutput())
	checkpointID := checkpoint.TxHash()

	transfer := wire.NewMsgTx(3)
	transfer.AddTxIn(
		wire.NewTxIn(
			wire.NewOutPoint(&checkpointID, 0), nil, nil,
		),
	)
	amounts := []btcutil.Amount{60_000, 30_000}
	coins := make([]*vtxo.Descriptor, len(amounts))
	for i, amount := range amounts {
		coins[i], _ = newSendOORTestVTXO(
			t, operator.PubKey(), byte(0x60+i), amount,
		)
		transfer.AddTxOut(
			wire.NewTxOut(
				int64(amount), coins[i].PkScript,
			),
		)
	}
	transfer.AddTxOut(arkscript.AnchorOutput())

	checkpointPacket, err := psbt.NewFromUnsignedTx(checkpoint)
	require.NoError(t, err)
	transferPacket, err := psbt.NewFromUnsignedTx(transfer)
	require.NoError(t, err)
	store := (&RPCServer{server: server}).newLocalOORArtifactStore()
	require.NoError(
		t,
		store.UpsertPackage(
			ctx, db.OORPackageDirectionOutgoing, transfer.TxHash(),
			transferPacket, []*psbt.Packet{checkpointPacket},
		),
	)
	for i, coin := range coins {
		coin.Outpoint = wire.OutPoint{
			Hash: transfer.TxHash(), Index: uint32(i),
		}
		coin.Ancestry = root.Ancestry
		coin.ChainDepth = 1
		require.NoError(t, server.vtxoStore.SaveVTXO(ctx, coin))
	}

	// Until the wallet has linked a coin to its transfer, its history is
	// unknown. The coin is still listed.
	listed, err := server.channelCoins(ctx, true)
	require.NoError(t, err)
	require.Len(t, listed, len(coins))
	require.Nil(t, listed[0].history)
	for i, coin := range coins {
		require.NoError(
			t,
			store.UpsertBinding(
				ctx, coin.Outpoint, transfer.TxHash(),
				uint32(i), db.OORPackageLinkKindCreatedOutput,
			),
		)
	}

	listed, err = server.channelCoins(ctx, true)
	require.NoError(t, err)
	require.Len(t, listed, len(coins))
	want := coinHistory{}
	tree, err := round.TreePath.Root.ToSignedTx()
	require.NoError(t, err)
	for _, tx := range []*wire.MsgTx{tree, checkpoint, transfer} {
		want.add(tx)
	}
	require.Len(t, want, 3)
	for _, coin := range listed {
		require.Equal(t, want, coin.history)
	}

	// What the planner expects of one more transfer covers a real one. A
	// close adds the same again.
	added := want[checkpointID] + want[transfer.TxHash()]
	require.GreaterOrEqual(
		t, int64(autoTransferInputVBytes+autoTransferVBytes), added,
	)

	// Without histories, the listing does not read the transfers.
	listed, err = server.channelCoins(ctx, false)
	require.NoError(t, err)
	require.Len(t, listed, len(coins))
	require.Nil(t, listed[0].history)
}

// TestSelectArkChannelCoinsHistory verifies that a coin that arrived after the
// channel was planned cannot get into it with a history that would keep the
// channel from closing.
func TestSelectArkChannelCoinsHistory(t *testing.T) {
	t.Parallel()

	h := newAutoHarness(t)
	h.fund(t, 100_000)
	operator, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	save := func(tag byte, expiry int32, depth int) wire.OutPoint {
		coin, _ := newSendOORTestVTXO(
			t, operator.PubKey(), tag, 100_000,
		)
		coin.BatchExpiry = expiry
		coin.ChainDepth = depth
		require.NoError(t, h.coins.SaveVTXO(t.Context(), coin))

		return coin.Outpoint
	}
	late := save(0x93, autoTestHeight+3_000, 1)

	// Its history is unknown here, and its expiry puts it first.
	terms := &types.OperatorTerms{MinVTXOAmount: 1_000}
	selected, err := h.server.selectArkChannelCoins(
		t.Context(), 100_000, terms,
	)
	require.NoError(t, err)
	require.Equal(t, []wire.OutPoint{late}, selected)

	terms.MaxOORLineageVBytes = 25_000
	selected, err = h.server.selectArkChannelCoins(
		t.Context(), 100_000, terms,
	)
	require.NoError(t, err)
	require.Len(t, selected, 1)
	require.NotEqual(t, late, selected[0])

	// One coin adds 520 vbytes for the two transfers, and two add 670.
	save(0x94, autoTestHeight+2_016, 0)
	terms.MaxOORLineageVBytes = 669
	_, err = h.server.selectArkChannelCoins(t.Context(), 200_000, terms)
	require.ErrorContains(t, err, "leaves no room to close")
	terms.MaxOORLineageVBytes = 670
	selected, err = h.server.selectArkChannelCoins(
		t.Context(), 200_000, terms,
	)
	require.NoError(t, err)
	require.Len(t, selected, 2)
}
