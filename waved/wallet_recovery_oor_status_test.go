package waved

import (
	"context"
	"testing"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/psbt/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/btcsuite/btclog/v2"
	"github.com/lightninglabs/wavelength/arkrpc"
	"github.com/lightninglabs/wavelength/baselib/actor"
	"github.com/lightninglabs/wavelength/db"
	"github.com/lightninglabs/wavelength/indexer"
	"github.com/lightninglabs/wavelength/internal/expiryfixture"
	"github.com/lightninglabs/wavelength/ledger"
	"github.com/lightninglabs/wavelength/lib/arkscript"
	libtx "github.com/lightninglabs/wavelength/lib/tx"
	oortx "github.com/lightninglabs/wavelength/lib/tx/oor"
	"github.com/lightninglabs/wavelength/lib/tx/psbtutil"
	libtypes "github.com/lightninglabs/wavelength/lib/types"
	mailboxrpc "github.com/lightninglabs/wavelength/mailbox/rpc"
	"github.com/lightninglabs/wavelength/oor"
	"github.com/lightninglabs/wavelength/vtxo"
	"github.com/lightningnetwork/lnd/clock"
	fn "github.com/lightningnetwork/lnd/fn/v2"
	"github.com/lightningnetwork/lnd/input"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

// recoveryReceiptIndexer answers the two queries the OOR receipt scan makes,
// keyed by script the way the operator's index is.
type recoveryReceiptIndexer struct {
	events  map[string]*arkrpc.OORRecipientEvent
	vtxos   map[string]*arkrpc.VTXO
	lastReq proto.Message
}

// SendRPC records the request the next AwaitRPC call answers.
func (s *recoveryReceiptIndexer) SendRPC(_ context.Context,
	_ mailboxrpc.ServiceMethod, req proto.Message,
	_ mailboxrpc.RPCOptions) (mailboxrpc.SendResult, error) {

	s.lastReq = proto.Clone(req)

	return mailboxrpc.SendResult{
		CorrelationID:  "corr-1",
		IdempotencyKey: "idemp-1",
	}, nil
}

// AwaitRPC fills in the response for the recorded request.
func (s *recoveryReceiptIndexer) AwaitRPC(_ context.Context, _ string,
	resp proto.Message) error {

	switch typed := resp.(type) {
	case *arkrpc.ListOORRecipientEventsByScriptResponse:
		req, ok := s.lastReq.(*arkrpc.
			ListOORRecipientEventsByScriptRequest)
		if !ok {
			return nil
		}
		event, ok := s.events[string(req.GetPkScript())]
		if ok && req.GetAfterEventId() < event.GetEventId() {
			typed.Events = append(typed.Events, event)
		}

	case *arkrpc.ListVTXOsByScriptsResponse:
		req, ok := s.lastReq.(*arkrpc.ListVTXOsByScriptsRequest)
		if !ok {
			return nil
		}
		for _, scope := range req.GetScripts() {
			indexed, ok := s.vtxos[string(scope.GetPkScript())]
			if ok {
				typed.Vtxos = append(typed.Vtxos, indexed)
			}
		}
	}

	return nil
}

// recoveryLedgerSink records the receives recovery books.
type recoveryLedgerSink struct {
	actor.TellOnlyRef[ledger.LedgerMsg]

	received []wire.OutPoint
}

// Tell records one booked receive.
func (s *recoveryLedgerSink) Tell(_ context.Context,
	msg ledger.LedgerMsg) error {

	if received, ok := msg.(*ledger.VTXOReceivedMsg); ok {
		s.received = append(s.received, wire.OutPoint{
			Hash:  received.OutpointHash,
			Index: received.OutpointIndex,
		})
	}

	return nil
}

// recoveryReceiptFixture drives the OOR receipt scan for one signed transfer
// that pays two scripts of the recovering wallet.
type recoveryReceiptFixture struct {
	rpc       *RPCServer
	index     *recoveryReceiptIndexer
	store     *db.VTXOPersistenceStore
	packages  *db.OORArtifactPersistenceStore
	handler   *oor.LocalPersistenceOutboxHandler
	ledger    *recoveryLedgerSink
	terms     *libtypes.OperatorTerms
	keys      []*keychain.KeyDescriptor
	scripts   [][]byte
	outpoints []wire.OutPoint
	announced []wire.OutPoint
}

// newRecoveryReceiptFixture builds the transfer and wires the production
// recovery handler to a real store. Status is what the operator reports for
// both outputs.
func newRecoveryReceiptFixture(t *testing.T,
	status arkrpc.VTXOStatus) *recoveryReceiptFixture {

	t.Helper()

	operatorKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	f := &recoveryReceiptFixture{
		index: &recoveryReceiptIndexer{
			events: make(map[string]*arkrpc.OORRecipientEvent),
			vtxos:  make(map[string]*arkrpc.VTXO),
		},
		ledger: &recoveryLedgerSink{},
		terms: &libtypes.OperatorTerms{
			PubKey:        operatorKey.PubKey(),
			VTXOExitDelay: recoveryTestExitDelay,
		},
	}

	// The transfer pays the wallet's first two OOR receive keys.
	const outputValue = btcutil.Amount(5_000)
	backend := &recoveryKeyBackend{}
	outputs := make([]oortx.RecipientOutput, 0, 2)
	for i := uint32(0); i < 2; i++ {
		key, err := backend.DeriveKey(t.Context(), keychain.KeyLocator{
			Family: oorReceiveKeyFamily,
			Index:  i,
		})
		require.NoError(t, err)
		script, err := BuildPubKeyVTXOReceiveScript(
			key.PubKey, f.terms.PubKey, f.terms.VTXOExitDelay,
		)
		require.NoError(t, err)

		f.keys = append(f.keys, key)
		f.scripts = append(f.scripts, script)
		outputs = append(outputs, oortx.RecipientOutput{
			PkScript: script,
			Value:    outputValue,
		})
	}

	ark, checkpoint, funding := signedRecoveryTransfer(
		t, operatorKey, outputs,
	)
	f.indexTransfer(t, ark, checkpoint, funding, status)

	clk := clock.NewDefaultClock()
	sqlDB := db.NewTestDB(t)
	store := db.NewStore(
		sqlDB.DB, sqlDB.Queries, sqlDB.Backend(), btclog.Disabled,
	)
	f.store = store.NewVTXOStore(clk)
	f.packages = store.NewOORArtifactStore(clk)
	f.rpc = NewRPCServer(&Server{
		cfg:         DefaultConfig(),
		log:         btclog.Disabled,
		clk:         clk,
		actorSystem: actor.NewActorSystem(),
		vtxoStore:   f.store,
		expiryAuthenticator: func(context.Context, []vtxo.Ancestry) (
			vtxo.AuthenticatedBatchEvidence, error) {

			return vtxo.AuthenticatedBatchEvidence{
				BatchExpiry:              1000,
				EarliestCommitmentHeight: 700,
			}, nil
		},
	})

	// Keep the production handler and observe only its two outputs: what
	// it announces to the VTXO manager and what it books as received.
	f.handler = f.rpc.recoveryOORHandler(f.terms, f.packages)
	f.handler.LedgerSink = fn.Some[ledger.Sink](f.ledger)
	f.handler.NotifyIncomingVTXOs = func(_ context.Context,
		descs []*vtxo.Descriptor) error {

		for _, desc := range descs {
			f.announced = append(f.announced, desc.Outpoint)
		}

		return nil
	}

	return f
}

// indexTransfer publishes one receipt and one inventory entry per output.
func (f *recoveryReceiptFixture) indexTransfer(t *testing.T,
	ark, checkpoint *psbt.Packet, funding *arkrpc.VTXO,
	status arkrpc.VTXOStatus) {

	t.Helper()

	arkRaw, err := psbtutil.Serialize(ark)
	require.NoError(t, err)
	checkpointRaw, err := psbtutil.Serialize(checkpoint)
	require.NoError(t, err)

	// The builder orders outputs canonically, so look each script up.
	sessionID := ark.UnsignedTx.TxHash()
	for i, script := range f.scripts {
		index, ok := findOutput(ark.UnsignedTx, script)
		require.True(t, ok)
		value := uint64(ark.UnsignedTx.TxOut[index].Value)

		f.outpoints = append(f.outpoints, wire.OutPoint{
			Hash:  sessionID,
			Index: index,
		})
		f.index.events[string(script)] = &arkrpc.OORRecipientEvent{
			RecipientPkScript: script,
			EventId:           uint64(i + 1),
			SessionId:         sessionID[:],
			OutputIndex:       index,
			Value:             value,
			ArkPsbt:           arkRaw,
			CheckpointPsbts: [][]byte{
				checkpointRaw,
			},
		}

		indexed, ok := proto.Clone(funding).(*arkrpc.VTXO)
		require.True(t, ok)
		indexed.Outpoint = &arkrpc.OutPoint{
			Txid: sessionID[:],
			Vout: index,
		}
		indexed.PkScript = script
		indexed.ValueSat = value
		indexed.ChainDepth = 1
		indexed.Status = status
		indexed.AncestryPackages = []*arkrpc.OORSessionPackage{{
			SessionId: sessionID[:],
			ArkPsbt:   arkRaw,
			CheckpointPsbts: [][]byte{
				checkpointRaw,
			},
		}}
		f.index.vtxos[string(script)] = indexed
	}
}

// findOutput returns the index of the output paying script.
func findOutput(tx *wire.MsgTx, script []byte) (uint32, bool) {
	for i, out := range tx.TxOut {
		if string(out.PkScript) == string(script) {
			return uint32(i), true
		}
	}

	return 0, false
}

// scan replays every receipt of the wallet once. Both scripts are registered
// up front, as they are when the operator still lists them for this client.
func (f *recoveryReceiptFixture) scan(t *testing.T) error {
	t.Helper()

	for i, key := range f.keys {
		err := f.packages.UpsertOwnedReceiveScript(
			t.Context(), db.OwnedReceiveScriptRecord{
				PkScript:       f.scripts[i],
				ClientKey:      *key,
				OperatorPubKey: f.terms.PubKey,
				ExitDelay:      recoveryTestExitDelay,
				Source:         db.OwnedReceiveScriptSourceSync,
				CreatedAt:      f.rpc.server.clk.Now(),
			},
		)
		require.NoError(t, err)
	}

	backend := &recoveryKeyBackend{}
	var result WalletRecoveryResult
	for i, key := range f.keys {
		idx := indexer.New(
			f.index, backend.ProofSigner(*key),
			"test-server", "client:test", fn.None[btclog.Logger](),
		)
		err := f.rpc.recoverOOREventsForScript(
			t.Context(), idx, f.scripts[i], func() error {
				return nil
			},
			f.handler,
			&result,
		)
		if err != nil {
			return err
		}
	}
	require.EqualValues(t, len(f.keys), result.OOREvents)

	return nil
}

// signedRecoveryTransfer returns a fully signed transfer paying outputs, its
// checkpoint, and the round leaf that funds it.
func signedRecoveryTransfer(t *testing.T, operatorKey *btcec.PrivateKey,
	outputs []oortx.RecipientOutput) (*psbt.Packet, *psbt.Packet,
	*arkrpc.VTXO) {

	t.Helper()

	senderKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	var amount btcutil.Amount
	for _, output := range outputs {
		amount += output.Value
	}

	// Fund the sender from a signed round leaf, so the checkpoint passes
	// the same funding check a real receipt does.
	senderScript, err := BuildPubKeyVTXOReceiveScript(
		senderKey.PubKey(), operatorKey.PubKey(), recoveryTestExitDelay,
	)
	require.NoError(t, err)
	funding, _ := expiryfixture.Round(
		t, int64(amount), senderScript, 300, 700, 0x11,
	)
	funding.AncestryPaths[0].InputIndices = []uint32{0}
	fundingHash, err := chainhash.NewHash(funding.Outpoint.Txid)
	require.NoError(t, err)
	spent := wire.OutPoint{
		Hash:  *fundingHash,
		Index: funding.Outpoint.Vout,
	}

	ownerLeaf, err := arkscript.MultiSigCollabTapLeaf(
		senderKey.PubKey(), operatorKey.PubKey(),
	)
	require.NoError(t, err)
	tapscript, err := arkscript.VTXOTapScript(
		senderKey.PubKey(), operatorKey.PubKey(), recoveryTestExitDelay,
	)
	require.NoError(t, err)
	checkpoint, err := oortx.BuildCheckpointPSBT(
		arkscript.CheckpointPolicy{
			OperatorKey: operatorKey.PubKey(),
			CSVDelay:    recoveryTestExitDelay,
		}, oortx.CheckpointInput{
			SpentVTXO: oortx.SpentVTXORef{
				Outpoint: spent,
				Output: &wire.TxOut{
					Value:    int64(amount),
					PkScript: senderScript,
				},
			},
			OwnerLeafScript: ownerLeaf.Script,
		},
	)
	require.NoError(t, err)

	transfer := []oor.TransferInput{{
		VTXO: &vtxo.Descriptor{
			Outpoint: spent,
			Amount:   amount,
			PkScript: senderScript,
			ClientKey: keychain.KeyDescriptor{
				PubKey: senderKey.PubKey(),
			},
			OperatorKey:    operatorKey.PubKey(),
			TapScript:      tapscript,
			RelativeExpiry: recoveryTestExitDelay,
		},
		OwnerLeafScript: ownerLeaf.Script,
	}}
	senderSigner := input.NewMockSigner(
		[]*btcec.PrivateKey{senderKey}, nil,
	)

	// The operator signs the checkpoint first, then the sender completes
	// it.
	checkpointInput := checkpoint.PSBT.Inputs[0].WitnessUtxo
	fetcher := txscript.NewCannedPrevOutputFetcher(
		checkpointInput.PkScript, checkpointInput.Value,
	)
	_, spendInfo, err := libtx.NewVTXOCollabSignDescriptor(
		&libtx.VTXOSpendContext{
			Outpoint:  spent,
			Output:    checkpointInput,
			TapScript: tapscript,
		}, keychain.KeyDescriptor{
			PubKey: operatorKey.PubKey(),
		}, 0, txscript.NewTxSigHashes(
			checkpoint.PSBT.UnsignedTx, fetcher,
		),
		fetcher,
	)
	require.NoError(t, err)
	operatorSignTapLeaf(
		t, checkpoint.PSBT, operatorKey, &psbt.TaprootTapLeafScript{
			ControlBlock: spendInfo.ControlBlock,
			Script:       spendInfo.WitnessScript,
			LeafVersion:  txscript.BaseLeafVersion,
		},
	)
	err = oor.SignCheckpointPSBTs(
		senderSigner, transfer, []*psbt.Packet{checkpoint.PSBT},
	)
	require.NoError(t, err)

	ark, err := oortx.BuildArkPSBT([]oortx.CheckpointOutput{{
		Txid:           checkpoint.PSBT.UnsignedTx.TxHash(),
		Output:         checkpoint.PSBT.UnsignedTx.TxOut[0],
		TapTreeEncoded: checkpoint.TapTreeEncoded,
	}}, outputs)
	require.NoError(t, err)
	arkLeaf, err := oortx.BuildTaprootTapLeafScript(
		checkpoint.TapTreeEncoded, ownerLeaf.Script,
	)
	require.NoError(t, err)
	operatorSignTapLeaf(t, ark, operatorKey, arkLeaf)
	err = oor.SignArkPSBT(
		senderSigner, ark, []*psbt.Packet{checkpoint.PSBT}, transfer,
	)
	require.NoError(t, err)

	return ark, checkpoint.PSBT, funding
}

// operatorSignTapLeaf adds the operator's script-path signature for leaf to
// the packet's only input.
func operatorSignTapLeaf(t *testing.T, packet *psbt.Packet,
	operatorKey *btcec.PrivateKey, leaf *psbt.TaprootTapLeafScript) {

	t.Helper()

	in := &packet.Inputs[0]
	in.TaprootLeafScript = []*psbt.TaprootTapLeafScript{leaf}
	fetcher := txscript.NewCannedPrevOutputFetcher(
		in.WitnessUtxo.PkScript, in.WitnessUtxo.Value,
	)
	sig, err := txscript.RawTxInTapscriptSignature(
		packet.UnsignedTx,
		txscript.NewTxSigHashes(packet.UnsignedTx, fetcher), 0,
		in.WitnessUtxo.Value, in.WitnessUtxo.PkScript,
		txscript.NewBaseTapLeaf(leaf.Script), txscript.SigHashDefault,
		operatorKey,
	)
	require.NoError(t, err)
	err = psbtutil.AddTaprootScriptSpendSig(
		in, operatorKey.PubKey(), leaf.Script, sig,
		txscript.SigHashDefault,
	)
	require.NoError(t, err)
}

// TestRecoverOORReceiptsKeepsOperatorStatus verifies that replaying old
// receipts restores only unspent outputs as funds. Consumed outputs keep their
// history but are neither listed as live, announced to the VTXO manager, nor
// booked as received. The transfer pays two of the wallet's own scripts, which
// must not stop the scan. Repeating the scan must not change the outcome.
func TestRecoverOORReceiptsKeepsOperatorStatus(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		reported arkrpc.VTXOStatus
		stored   vtxo.VTXOStatus
	}{
		{
			name:     "live",
			reported: arkrpc.VTXOStatus_VTXO_STATUS_LIVE,
			stored:   vtxo.VTXOStatusLive,
		},
		{
			name:     "spent",
			reported: arkrpc.VTXOStatus_VTXO_STATUS_SPENT,
			stored:   vtxo.VTXOStatusSpent,
		},
		{
			name:     "forfeited",
			reported: arkrpc.VTXOStatus_VTXO_STATUS_FORFEITED,
			stored:   vtxo.VTXOStatusForfeited,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			f := newRecoveryReceiptFixture(t, test.reported)
			var want []wire.OutPoint
			if test.stored == vtxo.VTXOStatusLive {
				want = f.outpoints
			}

			for range 2 {
				require.NoError(t, f.scan(t))
				f.requireRecovered(t, test.stored, want)
			}
		})
	}
}

// TestRecoverOORReceiptsKeepsLocalStatus verifies that a repeated scan does
// not revive an output this wallet spent after its first recovery, even when
// the operator still reports it as live.
func TestRecoverOORReceiptsKeepsLocalStatus(t *testing.T) {
	t.Parallel()

	f := newRecoveryReceiptFixture(
		t, arkrpc.VTXOStatus_VTXO_STATUS_LIVE,
	)
	require.NoError(t, f.scan(t))

	for _, outpoint := range f.outpoints {
		require.NoError(
			t,
			f.store.UpdateVTXOStatus(
				t.Context(), outpoint, vtxo.VTXOStatusSpent,
			),
		)
	}
	f.announced = nil
	f.ledger.received = nil

	require.NoError(t, f.scan(t))
	f.requireRecovered(t, vtxo.VTXOStatusSpent, nil)
}

// uniqueOutpoints returns outpoints without repeats.
func uniqueOutpoints(outpoints []wire.OutPoint) []wire.OutPoint {
	return fn.NewSet(outpoints...).ToSlice()
}

// requireRecovered checks the stored status of every output and that exactly
// the funds outputs are live, announced and booked.
func (f *recoveryReceiptFixture) requireRecovered(t *testing.T,
	status vtxo.VTXOStatus, funds []wire.OutPoint) {

	t.Helper()

	for _, outpoint := range f.outpoints {
		desc, err := f.store.GetVTXO(t.Context(), outpoint)
		require.NoError(t, err)
		require.Equal(t, status, desc.Status)
		require.NotEmpty(t, desc.Ancestry)
	}

	// The receipt's package is kept as evidence in every case.
	_, err := f.packages.GetPackage(t.Context(), f.outpoints[0].Hash)
	require.NoError(t, err)

	live, err := f.store.ListLiveVTXOs(t.Context())
	require.NoError(t, err)
	liveOutpoints := make([]wire.OutPoint, 0, len(live))
	for _, desc := range live {
		liveOutpoints = append(liveOutpoints, desc.Outpoint)
	}
	require.ElementsMatch(t, funds, liveOutpoints)

	// A repeated scan announces a live output again, so compare the sets.
	require.ElementsMatch(t, funds, uniqueOutpoints(f.announced))
	require.ElementsMatch(t, funds, uniqueOutpoints(f.ledger.received))
}
