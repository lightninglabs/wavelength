package swaps

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btclog/v2"
	tapsdk "github.com/lightninglabs/tap-sdk"
	"github.com/lightninglabs/wavelength/lib/arkscript"
	"github.com/lightninglabs/wavelength/lib/swaprecovery"
	"github.com/lightninglabs/wavelength/swaprpc"
	"github.com/lightninglabs/wavelength/waverpc"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/zpay32"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func testCanonicalAssetRef(t *testing.T, fill byte) string {
	t.Helper()

	var id tapsdk.AssetID
	for i := range id {
		id[i] = fill
	}

	return tapsdk.AssetRefFromAssetID(id).String()
}

func testAssetRoot(fill byte) [32]byte {
	var root [32]byte
	for i := range root {
		root[i] = fill
	}

	return root
}

// testAssetArkLedger models the shared indexed Ark state and OOR execution
// seen by both sender and receiver daemons in end-to-end in-Ark asset tests.
type testAssetArkLedger struct {
	mu sync.Mutex

	operatorKey *btcec.PublicKey
	blockHeight uint32
	carrierSat  int64
	assetRoot   [32]byte
	sealedPkg   []byte

	verifyErr error

	liveByScript   map[string]*VTXOInfo
	spentByScript  map[string]*VTXOInfo
	oorPackages    map[string]*OORPackageInfo
	oorSessions    map[string]*waverpc.OORSessionInfo
	customSendReqs []CustomInput
	policySendReqs int
	verifyCalls    int
}

func newTestAssetArkLedger(t *testing.T,
	operatorKey *btcec.PublicKey) *testAssetArkLedger {

	t.Helper()

	return &testAssetArkLedger{
		operatorKey:   operatorKey,
		blockHeight:   100,
		carrierSat:    1000,
		assetRoot:     testAssetRoot(0x42),
		sealedPkg:     []byte("verified-sealed-ark-asset-package-v1"),
		liveByScript:  make(map[string]*VTXOInfo),
		spentByScript: make(map[string]*VTXOInfo),
		oorPackages:   make(map[string]*OORPackageInfo),
		oorSessions:   make(map[string]*waverpc.OORSessionInfo),
	}
}

func (l *testAssetArkLedger) setHeight(h uint32) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.blockHeight = h
}

func (l *testAssetArkLedger) height() uint32 {
	l.mu.Lock()
	defer l.mu.Unlock()

	return l.blockHeight
}

// testAssetDaemon wraps testDaemonConn with AssetDaemonConn methods backed by
// a shared testAssetArkLedger and a real BIP-340 identity private key.
type testAssetDaemon struct {
	*testDaemonConn
	t       *testing.T
	privKey *btcec.PrivateKey
	ledger  *testAssetArkLedger

	mu                     sync.Mutex
	armReqs                []*waverpc.ArmVHTLCRecoveryRequest
	cancelCallsCount       int
	failCancelCount        int
	customSendCalls        int
	customSendKeys         []string
	customKeyReplays       map[string]*AssetOORSendResult
	failCustomPrePON       int
	dropNextCustomReply    int
	failReceiveScriptCount int
	pendingPolicyReplies   int
	contradictLiveOutpoint string
	contradictLiveAmount   *int64
	readinessErr           error
	hideLiveRow            bool
	batchExpiry            int32
	fundedAssetRef         string
	fundedAssetAmount      uint64
}

func newTestAssetDaemon(t *testing.T, privKey *btcec.PrivateKey,
	ledger *testAssetArkLedger) *testAssetDaemon {

	t.Helper()

	destKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	destScript, err := txscript.PayToTaprootScript(destKey.PubKey())
	require.NoError(t, err)

	base := &testDaemonConn{
		identityKey: privKey.PubKey(),
		operatorKey: ledger.operatorKey,
		blockHeight: ledger.height(),
		receiveInfo: &ReceiveInfo{
			PubKeyXOnly: schnorr.SerializePubKey(destKey.PubKey()),
			PkScript:    destScript,
		},
	}

	return &testAssetDaemon{
		testDaemonConn:   base,
		t:                t,
		privKey:          privKey,
		ledger:           ledger,
		customKeyReplays: make(map[string]*AssetOORSendResult),
		batchExpiry:      1000,
	}
}

func (d *testAssetDaemon) CheckInArkAssetSwapReadiness(_ context.Context,
	_ string) error {

	d.mu.Lock()
	defer d.mu.Unlock()

	return d.readinessErr
}

func (d *testAssetDaemon) BlockHeight(_ context.Context) (uint32, error) {
	return d.ledger.height(), nil
}

func (d *testAssetDaemon) SignIdentitySchnorr(_ context.Context, message,
	tag []byte) ([]byte, error) {

	digest := chainhash.TaggedHash(tag, message)
	sig, err := schnorr.Sign(d.privKey, digest[:])
	if err != nil {
		return nil, err
	}

	return sig.Serialize(), nil
}

func (d *testAssetDaemon) ArmVHTLCRecovery(_ context.Context,
	req *waverpc.ArmVHTLCRecoveryRequest) (
	*waverpc.ArmVHTLCRecoveryResponse, error) {

	d.mu.Lock()
	defer d.mu.Unlock()

	d.armReqs = append(d.armReqs, req)

	return &waverpc.ArmVHTLCRecoveryResponse{
		RecoveryId: fmt.Sprintf("rec-%d", len(d.armReqs)),
		Created:    true,
	}, nil
}

func (d *testAssetDaemon) CancelVHTLCRecovery(_ context.Context,
	_ *waverpc.CancelVHTLCRecoveryRequest) (
	*waverpc.CancelVHTLCRecoveryResponse, error) {

	d.mu.Lock()
	defer d.mu.Unlock()

	d.cancelCallsCount++
	if d.failCancelCount > 0 {
		d.failCancelCount--

		return nil, status.Error(
			codes.Unavailable, "transient cancel recovery error",
		)
	}

	return &waverpc.CancelVHTLCRecoveryResponse{}, nil
}

func (d *testAssetDaemon) AllocateReceiveScriptWithKey(ctx context.Context,
	label, key string) (*ReceiveInfo, error) {

	d.mu.Lock()
	if d.failReceiveScriptCount > 0 {
		d.failReceiveScriptCount--
		d.mu.Unlock()

		return nil, status.Error(
			codes.Unavailable, "operator receive script limit",
		)
	}
	d.mu.Unlock()

	return d.testDaemonConn.AllocateReceiveScriptWithKey(ctx, label, key)
}

func (d *testAssetDaemon) AllocateSingleUseReceiveScript(ctx context.Context,
	label, key string, register bool) (*ReceiveInfo, error) {

	d.mu.Lock()
	if d.failReceiveScriptCount > 0 {
		d.failReceiveScriptCount--
		d.mu.Unlock()

		return nil, status.Error(
			codes.Unavailable, "operator receive script limit",
		)
	}
	d.mu.Unlock()

	return d.testDaemonConn.AllocateSingleUseReceiveScript(
		ctx, label, key, register,
	)
}

func (d *testAssetDaemon) AllocateReceiveScript(ctx context.Context,
	label string) (*ReceiveInfo, error) {

	d.mu.Lock()
	if d.failReceiveScriptCount > 0 {
		d.failReceiveScriptCount--
		d.mu.Unlock()

		return nil, status.Error(
			codes.Unavailable, "operator receive script limit",
		)
	}
	d.mu.Unlock()

	return d.testDaemonConn.AllocateReceiveScript(ctx, label)
}

func (d *testAssetDaemon) GetOORSession(_ context.Context, sessionID string) (
	*waverpc.OORSessionInfo, error) {

	d.ledger.mu.Lock()
	defer d.ledger.mu.Unlock()

	if info, ok := d.ledger.oorSessions[sessionID]; ok {
		return info, nil
	}

	return &waverpc.OORSessionInfo{
		SessionId: sessionID,
		Status:    waverpc.OORSessionStatus_OOR_SESSION_STATUS_PENDING,
	}, nil
}

func (d *testAssetDaemon) SendAssetOORWithPolicyOptionsDetails(
	_ context.Context, assetRef string, assetAmount uint64,
	recipientPolicyTemplate []byte, opts OORSendOptions) (
	*AssetOORSendResult, error) {

	if opts.IdempotencyKey == "" {
		return nil, fmt.Errorf("funding idempotency key is required")
	}

	d.mu.Lock()
	returnPending := false
	if d.pendingPolicyReplies > 0 {
		d.pendingPolicyReplies--
		returnPending = true
	}
	d.mu.Unlock()

	if returnPending {
		txidBytes := sha256.Sum256(
			[]byte("fund:" + opts.IdempotencyKey),
		)

		return &AssetOORSendResult{
			SessionID: hex.EncodeToString(txidBytes[:]),
		}, nil
	}

	d.ledger.mu.Lock()
	defer d.ledger.mu.Unlock()

	if opts.ExistingOnly && d.ledger.policySendReqs == 0 {
		return nil, status.Error(codes.NotFound, "no existing send")
	}
	if !opts.ExistingOnly && !opts.AdmissionDeadline.IsZero() &&
		!time.Now().Before(opts.AdmissionDeadline) {
		return nil, status.Error(
			codes.FailedPrecondition, "admission deadline reached",
		)
	}

	d.mu.Lock()
	d.fundedAssetRef = assetRef
	d.fundedAssetAmount = assetAmount
	d.mu.Unlock()

	tmpl, err := arkscript.DecodePolicyTemplate(recipientPolicyTemplate)
	if err != nil {
		return nil, fmt.Errorf("decode policy template: %w", err)
	}
	compiled, err := tmpl.Compile()
	if err != nil {
		return nil, fmt.Errorf("compile policy template: %w", err)
	}
	var root chainhash.Hash
	copy(root[:], d.ledger.assetRoot[:])
	composed, err := arkscript.ComposeWithSiblingRoot(compiled, root)
	if err != nil {
		return nil, fmt.Errorf("compose policy: %w", err)
	}
	pkScript, err := composed.PkScript()
	if err != nil {
		return nil, fmt.Errorf("composed pkScript: %w", err)
	}

	d.ledger.policySendReqs++
	txidBytes := sha256.Sum256([]byte("fund:" + opts.IdempotencyKey))
	txid := hex.EncodeToString(txidBytes[:])
	outpoint := fmt.Sprintf("%s:0", txid)
	scriptHex := hex.EncodeToString(pkScript)

	d.ledger.liveByScript[scriptHex] = &VTXOInfo{
		Outpoint:    outpoint,
		AmountSat:   d.ledger.carrierSat,
		BatchExpiry: d.batchExpiry,
		PkScript:    append([]byte(nil), pkScript...),
	}
	oorCompleted := waverpc.OORSessionStatus_OOR_SESSION_STATUS_COMPLETED
	d.ledger.oorSessions[txid] = &waverpc.OORSessionInfo{
		SessionId: txid,
		Status:    oorCompleted,
	}

	assetRootCopy := append([]byte(nil), d.ledger.assetRoot[:]...)

	return &AssetOORSendResult{
		SessionID:           txid,
		RecipientOutpoint:   outpoint,
		RecipientCarrierSat: uint64(d.ledger.carrierSat),
		TaprootAssetRoot:    assetRootCopy,
		RecipientPkScript:   append([]byte(nil), pkScript...),
	}, nil
}

func (d *testAssetDaemon) SendAssetOORWithCustomInputs(_ context.Context,
	assetRef string, assetAmount uint64, recipientPubKey []byte,
	inputs []CustomInput, idempotencyKey string) (*AssetOORSendResult,
	error) {

	if !bytes.Equal(recipientPubKey, d.receiveInfo.PubKeyXOnly) {
		return nil, fmt.Errorf("custom spend recipient key does not " +
			"match wallet receive key")
	}

	d.mu.Lock()
	d.customSendCalls++
	d.customSendKeys = append(d.customSendKeys, idempotencyKey)
	if idempotencyKey != "" {
		if prev, ok := d.customKeyReplays[idempotencyKey]; ok {
			d.mu.Unlock()
			copyRes := *prev

			return &copyRes, nil
		}
	}
	failPrePONR := false
	if d.failCustomPrePON > 0 {
		d.failCustomPrePON--
		failPrePONR = true
	}
	d.mu.Unlock()

	d.ledger.mu.Lock()
	defer d.ledger.mu.Unlock()

	if len(inputs) != 1 {
		return nil, fmt.Errorf("expected 1 custom input, got %d",
			len(inputs))
	}
	in := inputs[0]
	if len(in.TaprootAssetSealedPackage) == 0 {
		return nil, fmt.Errorf("missing sealed package on custom input")
	}
	if !bytes.Equal(in.TaprootAssetRoot, d.ledger.assetRoot[:]) {
		return nil, fmt.Errorf("unexpected taproot asset root on " +
			"custom input")
	}
	if in.TaprootAssetRef != assetRef ||
		in.TaprootAssetAmount != assetAmount {
		return nil, fmt.Errorf("custom input asset metadata mismatch")
	}

	d.ledger.customSendReqs = append(d.ledger.customSendReqs, in)

	spendPath, err := arkscript.DecodeSpendPath(in.SpendPath)
	if err != nil {
		return nil, fmt.Errorf("decode spend path: %w", err)
	}
	if err := spendPath.VerifyBindsToPkScript(in.PkScript); err != nil {
		return nil, fmt.Errorf("spend path does not bind to composed "+
			"pkScript: %w", err)
	}

	txidBytes := sha256.Sum256([]byte("spend:" + idempotencyKey))
	txid := hex.EncodeToString(txidBytes[:])

	if failPrePONR {
		failedStatus := waverpc.OORSessionStatus_OOR_SESSION_STATUS_FAILED //nolint:ll
		d.ledger.oorSessions[txid] = &waverpc.OORSessionInfo{
			SessionId:        txid,
			Status:           failedStatus,
			FailureReason:    "simulated pre-PONR operator hiccup",
			FailedBeforePonr: true,
		}
		failedRes := &AssetOORSendResult{
			SessionID:        txid,
			Failed:           true,
			FailedBeforePONR: true,
		}
		if idempotencyKey != "" {
			d.mu.Lock()
			d.customKeyReplays[idempotencyKey] = failedRes
			d.mu.Unlock()
		}

		// Return the submitted session ID on the first try (matching
		// async daemon admission whose OOR session then fails before
		// PONR); subsequent retries with the same key replay failedRes!
		return &AssetOORSendResult{
			SessionID: txid,
			SpentOutpoints: []string{
				in.Outpoint,
			},
		}, nil
	}

	scriptHex := hex.EncodeToString(in.PkScript)

	delete(d.ledger.liveByScript, scriptHex)
	d.ledger.spentByScript[scriptHex] = &VTXOInfo{
		Outpoint:    in.Outpoint,
		AmountSat:   in.AmountSat,
		PkScript:    append([]byte(nil), in.PkScript...),
		SpentByTxID: txid,
	}

	// If the spend path carries a 32-byte hashlock preimage in its
	// condition witness, expose a finalized checkpoint PSBT carrying that
	// preimage for the sender to extract via
	// GetIndexedOORSessionWithPolicy.
	var checkpoints [][]byte
	for _, elem := range spendPath.Conditions {
		if len(elem) == lntypes.PreimageSize {
			checkpoints = append(
				checkpoints,
				testCheckpointPSBTWithPreimage(d.t, elem),
			)

			break
		}
	}
	d.ledger.oorPackages[txid] = &OORPackageInfo{
		CheckpointPSBTs: checkpoints,
	}
	oorCompleted := waverpc.OORSessionStatus_OOR_SESSION_STATUS_COMPLETED
	d.ledger.oorSessions[txid] = &waverpc.OORSessionInfo{
		SessionId: txid,
		Status:    oorCompleted,
	}

	res := &AssetOORSendResult{
		SessionID: txid,
		SpentOutpoints: []string{
			in.Outpoint,
		},
	}
	dropReply := false
	d.mu.Lock()
	if idempotencyKey != "" {
		d.customKeyReplays[idempotencyKey] = res
	}
	if d.dropNextCustomReply > 0 {
		d.dropNextCustomReply--
		dropReply = true
	}
	d.mu.Unlock()
	if dropReply {
		return nil, status.Error(
			codes.Unavailable, "simulated lost custom send reply",
		)
	}

	return res, nil
}

func (d *testAssetDaemon) WaitIndexedAssetVTXO(_ context.Context, pkScript, _,
	taprootAssetRoot []byte, _ string, _ uint64, state waverpc.VTXOStatus,
	_ time.Duration) (*VerifiedIndexedAssetVTXO, bool, error) {

	d.ledger.mu.Lock()
	defer d.ledger.mu.Unlock()

	d.ledger.verifyCalls++
	if d.ledger.verifyErr != nil {
		return nil, false, d.ledger.verifyErr
	}
	if !bytes.Equal(taprootAssetRoot, d.ledger.assetRoot[:]) {
		return nil, false, status.Error(
			codes.DataLoss, "taproot asset root mismatch",
		)
	}

	scriptHex := hex.EncodeToString(pkScript)
	var vtxo *VTXOInfo
	if state == waverpc.VTXOStatus_VTXO_STATUS_SPENT {
		vtxo = d.ledger.spentByScript[scriptHex]
	} else {
		vtxo = d.ledger.liveByScript[scriptHex]
	}
	if vtxo == nil {
		return nil, false, nil
	}

	vtxoCopy := *vtxo

	return &VerifiedIndexedAssetVTXO{
		VTXO:          &vtxoCopy,
		SealedPackage: append([]byte(nil), d.ledger.sealedPkg...),
	}, false, nil
}

func (d *testAssetDaemon) WaitIndexedVTXOWithAssetRoot(_ context.Context,
	pkScript, _, taprootAssetRoot []byte, state waverpc.VTXOStatus,
	_ time.Duration) (*VTXOInfo, bool, error) {

	d.mu.Lock()
	hideLive := d.hideLiveRow
	contradictOP := d.contradictLiveOutpoint
	contradictAmt := d.contradictLiveAmount
	d.mu.Unlock()
	if hideLive && state == waverpc.VTXOStatus_VTXO_STATUS_LIVE {
		return nil, false, nil
	}
	if contradictOP != "" && state == waverpc.VTXOStatus_VTXO_STATUS_LIVE {
		amt := d.ledger.carrierSat
		if contradictAmt != nil {
			amt = *contradictAmt
		}

		return &VTXOInfo{
			Outpoint:  contradictOP,
			AmountSat: amt,
			PkScript:  append([]byte(nil), pkScript...),
		}, false, nil
	}

	d.ledger.mu.Lock()
	defer d.ledger.mu.Unlock()

	if !bytes.Equal(taprootAssetRoot, d.ledger.assetRoot[:]) {
		return nil, false, nil
	}

	scriptHex := hex.EncodeToString(pkScript)
	var vtxo *VTXOInfo
	if state == waverpc.VTXOStatus_VTXO_STATUS_SPENT {
		vtxo = d.ledger.spentByScript[scriptHex]
	} else {
		vtxo = d.ledger.liveByScript[scriptHex]
	}
	if vtxo == nil {
		return nil, false, nil
	}

	vtxoCopy := *vtxo
	if state == waverpc.VTXOStatus_VTXO_STATUS_LIVE &&
		contradictAmt != nil {

		vtxoCopy.AmountSat = *contradictAmt
	}

	return &vtxoCopy, false, nil
}

func (d *testAssetDaemon) GetIndexedOORSessionWithPolicy(_ context.Context, _,
	_, taprootAssetRoot []byte, sessionTxID string) (*OORPackageInfo,
	error) {

	d.ledger.mu.Lock()
	defer d.ledger.mu.Unlock()

	if !bytes.Equal(taprootAssetRoot, d.ledger.assetRoot[:]) {
		return nil, status.Error(codes.NotFound, "unknown asset root")
	}

	pkg, ok := d.ledger.oorPackages[sessionTxID]
	if !ok {
		return nil, status.Error(codes.NotFound, "session not found")
	}

	return pkg, nil
}

var _ AssetDaemonConn = (*testAssetDaemon)(nil)

// testInArkAssetSwapServer implements SwapServerConn, AssetSwapServerConn,
// OutSwapEventReceiver, and IncomingVHTLCEventReceiver in memory for
// end-to-end sender + receiver tests.
type testInArkAssetSwapServer struct {
	*testSwapServerConn
	t           *testing.T
	chainParams *chaincfg.Params

	mu              sync.Mutex
	intents         map[lntypes.Hash]*testAssetReceiveIntent
	publishedCh     map[lntypes.Hash]chan *IncomingVHTLCNotification
	publishCalls    int
	failFirstPub    atomic.Bool
	permFailPublish atomic.Bool
	hangPublish     atomic.Bool
	refundLocktime  uint32
}

type testAssetReceiveIntent struct {
	receiverKey   *btcec.PublicKey
	invoicePubKey *btcec.PublicKey
	assetTermsSig []byte
	senderKey     *btcec.PublicKey
	assetRef      string
	assetAmount   uint64
	expiry        time.Time
	vhtlcCfg      VHTLCConfig
}

func newTestInArkAssetSwapServer(t *testing.T,
	chainParams *chaincfg.Params) *testInArkAssetSwapServer {

	t.Helper()

	return &testInArkAssetSwapServer{
		testSwapServerConn: &testSwapServerConn{},
		t:                  t,
		chainParams:        chainParams,
		intents: make(
			map[lntypes.Hash]*testAssetReceiveIntent,
		),
		publishedCh: make(
			map[lntypes.Hash]chan *IncomingVHTLCNotification,
		),
		refundLocktime: 500,
	}
}

func (s *testInArkAssetSwapServer) RequestAssetChannelID(_ context.Context,
	vhtlcPubkey *btcec.PublicKey, paymentHash lntypes.Hash, assetRef string,
	assetAmount uint64, expirySeconds uint32,
	ownerProof *swaprpc.SwapOwnerProof, _, assetTermsSig []byte) (
	*OutSwapQuote, error) {

	if ownerProof == nil || len(ownerProof.GetSignature()) != 64 {
		return nil, fmt.Errorf("missing request-channel-id owner proof")
	}
	invPubKey, err := swaprecovery.VerifyAssetTermsSignature(
		assetTermsSig, nil, *s.chainParams.GenesisHash, paymentHash,
		assetRef, assetAmount, vhtlcPubkey.SerializeCompressed(),
	)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid "+
			"asset terms sig: %v", err)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	s.intents[paymentHash] = &testAssetReceiveIntent{
		receiverKey:   vhtlcPubkey,
		invoicePubKey: invPubKey,
		assetTermsSig: append([]byte(nil), assetTermsSig...),
		assetRef:      assetRef,
		assetAmount:   assetAmount,
		expiry: time.Now().Add(
			time.Duration(expirySeconds) * time.Second,
		),
	}
	if _, ok := s.publishedCh[paymentHash]; !ok {
		s.publishedCh[paymentHash] = make(
			chan *IncomingVHTLCNotification, 1,
		)
	}

	return &OutSwapQuote{
		SettlementType: SettlementTypeInArk,
		AssetRef:       assetRef,
		AssetAmount:    assetAmount,
	}, nil
}

func (s *testInArkAssetSwapServer) QuoteInSwap(ctx context.Context,
	invoice string, _ uint64) (*InSwapQuote, error) {

	return s.QuoteInSwapWithAmount(ctx, invoice, 0, nil, 0, 0)
}

func (s *testInArkAssetSwapServer) QuoteInSwapWithAmount(_ context.Context,
	invoice string, _ uint64, _ []byte, _, _ uint64) (*InSwapQuote, error) {

	decoded, err := zpay32.Decode(invoice, s.chainParams)
	if err != nil {
		return nil, err
	}
	hash := lntypes.Hash(*decoded.PaymentHash)

	s.mu.Lock()
	defer s.mu.Unlock()

	intent, ok := s.intents[hash]
	if !ok {
		return nil, status.Error(codes.NotFound, "intent not found")
	}

	if decoded.Destination == nil ||
		!decoded.Destination.IsEqual(intent.invoicePubKey) {
		return nil, status.Error(
			codes.InvalidArgument,
			"invoice destination does not match signed asset terms",
		)
	}

	return &InSwapQuote{
		PaymentHash:         hash,
		SettlementType:      SettlementTypeInArk,
		FeeSat:              0,
		Expiry:              intent.expiry,
		AssetRef:            intent.assetRef,
		AssetAmount:         intent.assetAmount,
		ReceiverVHTLCPubkey: intent.receiverKey,
		AssetTermsSignature: append(
			[]byte(nil), intent.assetTermsSig...,
		),
	}, nil
}

func (s *testInArkAssetSwapServer) CreateInSwap(ctx context.Context,
	invoice string, maxFeeSat uint64, clientVhtlcPubkey *btcec.PublicKey,
	ownerProof *swaprpc.SwapOwnerProof) (*InSwapConfig, error) {

	return s.CreateInSwapWithAmount(
		ctx, invoice, maxFeeSat, clientVhtlcPubkey, nil, 0, ownerProof,
		0,
	)
}

func (s *testInArkAssetSwapServer) CreateInSwapWithAmount(_ context.Context,
	invoice string, _ uint64, clientVhtlcPubkey *btcec.PublicKey, _ []byte,
	_ uint64, _ *swaprpc.SwapOwnerProof, _ uint64) (*InSwapConfig, error) {

	decoded, err := zpay32.Decode(invoice, s.chainParams)
	if err != nil {
		return nil, err
	}
	hash := lntypes.Hash(*decoded.PaymentHash)

	s.mu.Lock()
	defer s.mu.Unlock()

	intent, ok := s.intents[hash]
	if !ok {
		return nil, status.Error(codes.NotFound, "intent not found")
	}

	if decoded.Destination == nil ||
		!decoded.Destination.IsEqual(intent.invoicePubKey) {
		return nil, status.Error(
			codes.InvalidArgument,
			"invoice destination does not match signed asset terms",
		)
	}

	senderKeyBytes := clientVhtlcPubkey.SerializeCompressed()
	intent.senderKey = clientVhtlcPubkey
	intent.vhtlcCfg = VHTLCConfig{
		RefundLocktime:                       s.refundLocktime,
		UnilateralClaimDelay:                 12,
		UnilateralRefundDelay:                24,
		UnilateralRefundWithoutReceiverDelay: 36,
		SwapServerPubkey:                     senderKeyBytes,
	}

	return &InSwapConfig{
		PaymentHash:    hash,
		AmountSat:      0,
		FeeSat:         0,
		ServerPubkey:   intent.receiverKey,
		VHTLCConfig:    intent.vhtlcCfg,
		Expiry:         intent.expiry,
		SettlementType: SettlementTypeInArk,
		AssetRef:       intent.assetRef,
		AssetAmount:    intent.assetAmount,
		AssetTermsSignature: append(
			[]byte(nil), intent.assetTermsSig...,
		),
	}, nil
}

func (s *testInArkAssetSwapServer) PublishInArkHTLC(ctx context.Context,
	paymentHash lntypes.Hash, clientVhtlcPubkey *btcec.PublicKey,
	ownerProof *swaprpc.SwapOwnerProof, vhtlcOutpoint string,
	vhtlcAmountSat uint64, taprootAssetRoot []byte) error {

	s.mu.Lock()
	s.publishCalls++
	s.mu.Unlock()

	if s.hangPublish.Load() {
		<-ctx.Done()

		return ctx.Err()
	}
	if s.permFailPublish.Load() {
		return status.Error(
			codes.PermissionDenied, "permanent publish rejection",
		)
	}
	if s.failFirstPub.CompareAndSwap(true, false) {
		return status.Error(
			codes.Unavailable, "transient publish error",
		)
	}

	// Verify the sender's BIP-340 Schnorr owner proof byte-for-byte.
	if err := verifyPublishInArkHtlcProof(
		ownerProof, clientVhtlcPubkey, paymentHash, vhtlcOutpoint,
		vhtlcAmountSat, taprootAssetRoot,
	); err != nil {
		return status.Errorf(codes.PermissionDenied, "%v", err)
	}

	s.mu.Lock()
	intent, ok := s.intents[paymentHash]
	ch := s.publishedCh[paymentHash]
	s.mu.Unlock()
	if !ok {
		return status.Error(codes.NotFound, "intent not found")
	}

	notif := &IncomingVHTLCNotification{
		InArk: &InArkHtlcEvent{
			PaymentHash:    paymentHash,
			AmountSat:      int64(vhtlcAmountSat),
			SenderPubkey:   clientVhtlcPubkey,
			VHTLCConfig:    intent.vhtlcCfg,
			VHTLCOutpoint:  vhtlcOutpoint,
			VHTLCAmountSat: int64(vhtlcAmountSat),
			AssetRef:       intent.assetRef,
			AssetAmount:    intent.assetAmount,
			TaprootAssetRoot: append(
				[]byte(nil), taprootAssetRoot...,
			),
		},
		AckCursor: 1,
		Ack: func(context.Context) error {
			return nil
		},
	}

	select {
	case ch <- notif:
	default:
	}

	return nil
}

func (s *testInArkAssetSwapServer) WaitOutSwapHtlc(ctx context.Context,
	_ lntypes.Hash, _ *btcec.PublicKey) (*OutSwapHtlcNotification, error) {

	<-ctx.Done()

	return nil, ctx.Err()
}

func (s *testInArkAssetSwapServer) AckOutSwapHtlc(_ context.Context,
	_ lntypes.Hash, _ *btcec.PublicKey, _ uint64) error {

	return nil
}

func (s *testInArkAssetSwapServer) WaitIncomingVHTLC(ctx context.Context,
	paymentHash lntypes.Hash, _ *btcec.PublicKey) (
	*IncomingVHTLCNotification, error) {

	s.mu.Lock()
	ch, ok := s.publishedCh[paymentHash]
	s.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("no mailbox for payment hash")
	}

	select {
	case <-ctx.Done():
		return nil, ctx.Err()

	case notif := <-ch:
		return notif, nil
	}
}

func verifyPublishInArkHtlcProof(proof *swaprpc.SwapOwnerProof,
	senderKey *btcec.PublicKey, paymentHash lntypes.Hash,
	vhtlcOutpoint string, vhtlcAmountSat uint64,
	taprootAssetRoot []byte) error {

	if proof == nil {
		return fmt.Errorf("owner proof is required")
	}
	if !bytes.Equal(
		proof.GetClientIdentityPubkey(),
		senderKey.SerializeCompressed(),
	) {
		return fmt.Errorf("owner proof pubkey mismatch")
	}
	msg := swapRecoveryAuthMessage(
		swapRecoveryAuthPublishInArkHtlc,
		proof.GetClientIdentityPubkey(), proof.GetTimestampUnix(),
		proof.GetNonce(), paymentHash[:], []byte(vhtlcOutpoint),
		recoveryUint64Field(vhtlcAmountSat), taprootAssetRoot,
	)
	digest := chainhash.TaggedHash([]byte(swapRecoveryAuthTag), msg)
	sig, err := schnorr.ParseSignature(proof.GetSignature())
	if err != nil {
		return fmt.Errorf("parse signature: %w", err)
	}
	if !sig.Verify(digest[:], senderKey) {
		return fmt.Errorf("invalid schnorr signature")
	}

	return nil
}

var (
	_ AssetSwapServerConn        = (*testInArkAssetSwapServer)(nil)
	_ IncomingVHTLCEventReceiver = (*testInArkAssetSwapServer)(nil)
)

// TestInArkAssetSwapEndToEndHappyPath exercises the complete same-Ark Taproot
// Asset BOLT-11 swap between a receiver and a sender: receive intent,
// amountless route-hint-free invoice, quote, create, asset vHTLC funding,
// PublishInArkHtlc with owner proof, receiver verification + recovery arming +
// composed ClaimPath claim, sender spent observation + checkpoint preimage
// extraction, and recovery cancellation on both sides.
func TestInArkAssetSwapEndToEndHappyPath(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	chainParams := &chaincfg.RegressionNetParams
	assetRef := testCanonicalAssetRef(t, 0xab)
	const assetAmount uint64 = 250_000

	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	receiverPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	senderPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	invPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	ledger := newTestAssetArkLedger(t, operatorPriv.PubKey())
	server := newTestInArkAssetSwapServer(t, chainParams)

	receiverDaemon := newTestAssetDaemon(t, receiverPriv, ledger)
	senderDaemon := newTestAssetDaemon(t, senderPriv, ledger)

	receiverStore := newTestSwapStore(t)
	senderStore := newTestSwapStore(t)

	invGen := NewEphemeralInvoiceGenerator(invPriv, func() (uint32, error) {
		return ledger.height(), nil
	}, chainParams)

	receiverClient := NewSwapClientWithStore(
		server, receiverDaemon, btclog.Disabled, invGen, receiverStore,
	)
	receiverClient.SetChainParams(chainParams)
	receiverClient.SetOutSwapEventReceiver(server)
	receiverClient.waitPollInterval = 5 * time.Millisecond
	receiverClient.claimRetryDelay = 5 * time.Millisecond

	senderClient := NewSwapClientWithStore(
		server, senderDaemon, btclog.Disabled, nil, senderStore,
	)
	senderClient.SetChainParams(chainParams)
	senderClient.waitPollInterval = 5 * time.Millisecond

	// 1. Receiver creates an amountless, route-hint-free BOLT-11 invoice.
	recvSession, err := receiverClient.StartReceiveAssetInArk(
		ctx, strings.ToUpper(assetRef), assetAmount, "coffee",
		30*time.Minute,
	)
	require.NoError(t, err)
	require.Equal(t, ReceiveStateInvoiceCreated, recvSession.State())
	require.Equal(t, assetRef, recvSession.AssetRef())
	require.Equal(t, assetAmount, recvSession.AssetAmount())
	require.NotEmpty(t, recvSession.Invoice)

	decoded, err := zpay32.Decode(recvSession.Invoice, chainParams)
	require.NoError(t, err)
	require.Nil(t, decoded.MilliSat, "asset invoice must be amountless")
	require.Empty(
		t, decoded.RouteHints, "asset invoice must have no route hints",
	)
	require.Equal(
		t, recvSession.PaymentHash, lntypes.Hash(*decoded.PaymentHash),
	)

	// 2. Sender previews the invoice via QuotePayInArkAsset.
	quote, err := senderClient.QuotePayInArkAsset(ctx, recvSession.Invoice)
	require.NoError(t, err)
	require.Equal(t, SettlementTypeInArk, quote.SettlementType)
	require.Equal(t, assetRef, quote.AssetRef)
	require.Equal(t, assetAmount, quote.AssetAmount)
	require.Zero(t, quote.FeeSat)
	require.Zero(t, quote.InvoiceAmountSat)

	// 3. Drive receiver Wait and sender StartPayInArkAsset + Wait
	// concurrently.
	type recvOutcome struct {
		res *ReceiveResult
		err error
	}
	recvCh := make(chan recvOutcome, 1)
	go func() {
		res, err := recvSession.Wait(ctx)
		recvCh <- recvOutcome{res: res, err: err}
	}()

	paySession, err := senderClient.StartPayInArkAsset(
		ctx, recvSession.Invoice, assetRef, assetAmount,
	)
	require.NoError(t, err)
	require.Equal(t, PayStateSwapCreated, paySession.State())
	require.Equal(t, assetRef, paySession.AssetRef())
	require.Equal(t, assetAmount, paySession.AssetAmount())

	payRes, err := paySession.Wait(ctx)
	require.NoError(t, err)
	require.Equal(t, PayStateCompleted, paySession.State())
	require.Equal(t, recvSession.PaymentHash, payRes.PaymentHash)
	require.Equal(t, recvSession.Preimage, payRes.Preimage)
	require.Equal(t, assetRef, payRes.AssetRef)
	require.Equal(t, assetAmount, payRes.AssetAmount)
	require.Zero(t, payRes.FeeSat)

	recvOut := <-recvCh
	require.NoError(t, recvOut.err)
	require.Equal(t, ReceiveStateCompleted, recvSession.State())
	require.Equal(t, recvSession.PaymentHash, recvOut.res.PaymentHash)
	require.Equal(t, recvSession.Preimage, recvOut.res.Preimage)
	require.Equal(t, SettlementTypeInArk, recvOut.res.SettlementType)
	require.Equal(t, assetRef, recvOut.res.AssetRef)
	require.Equal(t, assetAmount, recvOut.res.AssetAmount)
	require.Equal(t, ledger.carrierSat, recvOut.res.AmountSat)

	// Verify both sides armed asset-aware recovery and cancelled it on
	// completion.
	receiverDaemon.mu.Lock()
	require.Len(t, receiverDaemon.armReqs, 1)
	require.Equal(
		t, ledger.assetRoot[:],
		receiverDaemon.armReqs[0].GetTaprootAssetRoot(),
	)
	require.Equal(
		t, assetRef, receiverDaemon.armReqs[0].GetTaprootAssetRef(),
	)
	require.Equal(
		t, assetAmount,
		receiverDaemon.armReqs[0].GetTaprootAssetAmount(),
	)
	require.Equal(t, 1, receiverDaemon.cancelCallsCount)
	receiverDaemon.mu.Unlock()

	senderDaemon.mu.Lock()
	require.Len(t, senderDaemon.armReqs, 1)
	require.Equal(
		t, ledger.assetRoot[:],
		senderDaemon.armReqs[0].GetTaprootAssetRoot(),
	)
	require.Equal(
		t, assetRef, senderDaemon.armReqs[0].GetTaprootAssetRef(),
	)
	require.Equal(
		t, assetAmount, senderDaemon.armReqs[0].GetTaprootAssetAmount(),
	)
	require.Equal(t, 1, senderDaemon.cancelCallsCount)
	senderDaemon.mu.Unlock()

	// Verify persisted summaries preserve asset metadata.
	recvSummary, err := receiverClient.GetSwapSummary(
		ctx, recvSession.PaymentHash,
	)
	require.NoError(t, err)
	require.Equal(t, assetRef, recvSummary.AssetRef)
	require.Equal(t, assetAmount, recvSummary.AssetAmount)
	require.Equal(t, SettlementTypeInArk, recvSummary.SettlementType)
	require.Equal(t, ReceiveStateCompleted.String(), recvSummary.State)

	paySummary, err := senderClient.GetSwapSummary(
		ctx, recvSession.PaymentHash,
	)
	require.NoError(t, err)
	require.Equal(t, assetRef, paySummary.AssetRef)
	require.Equal(t, assetAmount, paySummary.AssetAmount)
	require.Equal(t, SettlementTypeInArk, paySummary.SettlementType)
	require.Equal(t, PayStateCompleted.String(), paySummary.State)
	require.NotNil(t, paySummary.Preimage)
	require.Equal(t, recvSession.Preimage, *paySummary.Preimage)
}

// TestInArkAssetSwapTimeoutRefund verifies that when an in-Ark asset receiver
// never claims, the sender waits until RefundLocktime, fetches the verified
// sealed asset package via WaitIndexedAssetVTXO, refunds via composed
// RefundWithoutReceiverPath() + SendAssetOORWithCustomInputs, cancels recovery,
// and finishes in PayStateRefunded.
func TestInArkAssetSwapTimeoutRefund(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	chainParams := &chaincfg.RegressionNetParams
	assetRef := testCanonicalAssetRef(t, 0xcd)
	const assetAmount uint64 = 50_000

	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	receiverPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	senderPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	invPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	ledger := newTestAssetArkLedger(t, operatorPriv.PubKey())
	server := newTestInArkAssetSwapServer(t, chainParams)
	server.refundLocktime = 200

	receiverDaemon := newTestAssetDaemon(t, receiverPriv, ledger)
	senderDaemon := newTestAssetDaemon(t, senderPriv, ledger)

	invGen := NewEphemeralInvoiceGenerator(invPriv, func() (uint32, error) {
		return ledger.height(), nil
	}, chainParams)

	receiverClient := NewSwapClient(
		server, receiverDaemon, btclog.Disabled, invGen,
	)
	receiverClient.SetChainParams(chainParams)

	senderClient := NewSwapClientWithStore(
		server, senderDaemon, btclog.Disabled, nil, newTestSwapStore(t),
	)
	senderClient.SetChainParams(chainParams)
	senderClient.waitPollInterval = 5 * time.Millisecond
	senderClient.fundingResumeGracePeriod = 5 * time.Millisecond

	recvSession, err := receiverClient.StartReceiveAssetInArk(
		ctx, assetRef, assetAmount, "timeout test", 30*time.Minute,
	)
	require.NoError(t, err)

	paySession, err := senderClient.StartPayInArkAsset(
		ctx, recvSession.Invoice, assetRef, assetAmount,
	)
	require.NoError(t, err)

	// Advance height once the sender has published the vHTLC and entered
	// WaitingForClaim.
	go func() {
		for {
			server.mu.Lock()
			pub := server.publishCalls
			server.mu.Unlock()
			if pub > 0 {
				ledger.setHeight(200)

				return
			}
			select {
			case <-ctx.Done():
				return

			case <-time.After(5 * time.Millisecond):
			}
		}
	}()

	_, err = paySession.Wait(ctx)
	require.ErrorIs(t, err, ErrSwapRefunded)
	require.Equal(t, PayStateRefunded, paySession.State())

	// Confirm the refund used the verified sealed package and composed
	// RefundWithoutReceiverPath(), and cancelled recovery.
	ledger.mu.Lock()
	require.Len(t, ledger.customSendReqs, 1)
	require.Equal(
		t, ledger.sealedPkg,
		ledger.customSendReqs[0].TaprootAssetSealedPackage,
	)
	require.Equal(
		t, assetRef, ledger.customSendReqs[0].TaprootAssetRef,
	)
	require.Equal(
		t, assetAmount, ledger.customSendReqs[0].TaprootAssetAmount,
	)
	ledger.mu.Unlock()

	senderDaemon.mu.Lock()
	require.Equal(t, 1, senderDaemon.cancelCallsCount)
	senderDaemon.mu.Unlock()
}

// TestInArkAssetSecurityRejections verifies every cross-rail, parameter
// mismatch, and failed asset-package verification guard on both sender and
// receiver paths.
func TestInArkAssetSecurityRejections(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	chainParams := &chaincfg.RegressionNetParams
	assetRefA := testCanonicalAssetRef(t, 0x11)
	assetRefB := testCanonicalAssetRef(t, 0x22)
	const assetAmount uint64 = 1000

	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	receiverPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	senderPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	invPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	ledger := newTestAssetArkLedger(t, operatorPriv.PubKey())
	server := newTestInArkAssetSwapServer(t, chainParams)
	receiverDaemon := newTestAssetDaemon(t, receiverPriv, ledger)
	senderDaemon := newTestAssetDaemon(t, senderPriv, ledger)
	invGen := NewEphemeralInvoiceGenerator(invPriv, func() (uint32, error) {
		return ledger.height(), nil
	}, chainParams)

	receiverClient := NewSwapClient(
		server, receiverDaemon, btclog.Disabled, invGen,
	)
	receiverClient.SetChainParams(chainParams)
	receiverClient.SetOutSwapEventReceiver(server)
	receiverClient.waitPollInterval = 5 * time.Millisecond

	senderClient := NewSwapClient(
		server, senderDaemon, btclog.Disabled, nil,
	)
	senderClient.SetChainParams(chainParams)
	senderClient.waitPollInterval = 5 * time.Millisecond

	recvSession, err := receiverClient.StartReceiveAssetInArk(
		ctx, assetRefA, assetAmount, "sec", 30*time.Minute,
	)
	require.NoError(t, err)

	// 1. Plain BTC StartPayViaLightning* rejects an asset
	// CreateInSwapResponse (even if a caller passes a sat amount override).
	_, err = senderClient.StartPayViaLightningWithAmount(
		ctx, recvSession.Invoice, 10, 0, 5000,
	)
	require.Error(t, err)
	require.Contains(t, err.Error(), "StartPayInArkAsset")

	// 2. Plain BTC QuotePayViaLightningWithAmount rejects an asset
	// QuoteInSwapResponse.
	_, err = senderClient.QuotePayViaLightningWithAmount(
		ctx, recvSession.Invoice, 10, 0, 5000,
	)
	require.Error(t, err)
	require.Contains(t, err.Error(), "QuotePayInArkAsset")

	// 3. StartPayInArkAsset rejects asset ref mismatch and amount mismatch.
	_, err = senderClient.StartPayInArkAsset(
		ctx, recvSession.Invoice, assetRefB, assetAmount,
	)
	require.Error(t, err)
	require.Contains(t, err.Error(), "does not match expected")

	_, err = senderClient.StartPayInArkAsset(
		ctx, recvSession.Invoice, assetRefA, assetAmount+1,
	)
	require.Error(t, err)
	require.Contains(t, err.Error(), "does not match expected")

	// 4. Sat-denominated BOLT-11 invoice is rejected by QuotePayInArkAsset
	// and StartPayInArkAsset.
	hint := &RouteHint{
		NodeID:          operatorPriv.PubKey().SerializeCompressed(),
		ChannelID:       12345,
		FeeBaseMsat:     1000,
		FeePropPpm:      10,
		CltvExpiryDelta: 40,
	}
	satInv, _, err := invGen.CreateInvoice(
		ctx, btcutil.Amount(5000),
		"sats", hint, time.Hour, nil,
	)
	require.NoError(t, err)

	_, err = senderClient.QuotePayInArkAsset(
		ctx, string(satInv.PaymentRequest),
	)
	require.Error(t, err)
	require.Contains(t, err.Error(), "amountless")

	_, err = senderClient.StartPayInArkAsset(
		ctx, string(satInv.PaymentRequest), assetRefA, assetAmount,
	)
	require.Error(t, err)
	require.Contains(t, err.Error(), "amountless")

	// 5. Quote/Config validators reject non-zero fee and non-InArk
	// settlement types.
	badQuote := &InSwapQuote{
		PaymentHash:    recvSession.PaymentHash,
		SettlementType: SettlementTypeLightning,
		FeeSat:         0,
		AssetRef:       assetRefA,
		AssetAmount:    assetAmount,
	}
	require.Error(
		t, validateInArkAssetPreview(
			recvSession.Invoice, badQuote, chainParams,
		),
	)
	badQuote.SettlementType = SettlementTypeInArk
	badQuote.FeeSat = 1
	require.Error(
		t, validateInArkAssetPreview(
			recvSession.Invoice, badQuote, chainParams,
		),
	)

	badCfg := &InSwapConfig{
		PaymentHash:    recvSession.PaymentHash,
		SettlementType: SettlementTypeLightning,
		FeeSat:         0,
		ServerPubkey:   receiverPriv.PubKey(),
		AssetRef:       assetRefA,
		AssetAmount:    assetAmount,
	}
	require.Error(
		t, validateInArkAssetSwapConfig(
			recvSession.Invoice, assetRefA, assetAmount, badCfg,
			chainParams,
		),
	)
	badCfg.SettlementType = SettlementTypeInArk
	badCfg.FeeSat = 5
	require.Error(
		t, validateInArkAssetSwapConfig(
			recvSession.Invoice, assetRefA, assetAmount, badCfg,
			chainParams,
		),
	)

	// 6. Receiver refuses InArkHtlcEvent with mismatched asset_ref,
	// mismatched asset_amount, zero taproot_asset_root, or plain BTC event.
	validCfg := VHTLCConfig{
		RefundLocktime:                       500,
		UnilateralClaimDelay:                 12,
		UnilateralRefundDelay:                24,
		UnilateralRefundWithoutReceiverDelay: 36,
		SwapServerPubkey: senderPriv.
			PubKey().
			SerializeCompressed(),
	}
	badEvents := []struct {
		name  string
		event *InArkHtlcEvent
	}{
		{
			name: "mismatched asset ref",
			event: &InArkHtlcEvent{
				PaymentHash:      recvSession.PaymentHash,
				SenderPubkey:     senderPriv.PubKey(),
				VHTLCConfig:      validCfg,
				AssetRef:         assetRefB,
				AssetAmount:      assetAmount,
				TaprootAssetRoot: ledger.assetRoot[:],
			},
		},
		{
			name: "mismatched asset amount",
			event: &InArkHtlcEvent{
				PaymentHash:      recvSession.PaymentHash,
				SenderPubkey:     senderPriv.PubKey(),
				VHTLCConfig:      validCfg,
				AssetRef:         assetRefA,
				AssetAmount:      assetAmount + 10,
				TaprootAssetRoot: ledger.assetRoot[:],
			},
		},
		{
			name: "zero taproot asset root",
			event: &InArkHtlcEvent{
				PaymentHash:      recvSession.PaymentHash,
				SenderPubkey:     senderPriv.PubKey(),
				VHTLCConfig:      validCfg,
				AssetRef:         assetRefA,
				AssetAmount:      assetAmount,
				TaprootAssetRoot: make([]byte, 32),
			},
		},
		{
			name: "plain btc event on asset receive",
			event: &InArkHtlcEvent{
				PaymentHash:  recvSession.PaymentHash,
				AmountSat:    1000,
				SenderPubkey: senderPriv.PubKey(),
				VHTLCConfig:  validCfg,
			},
		},
	}
	for _, tc := range badEvents {
		sCopy := *recvSession
		err := sCopy.acceptInArkHtlcEvent(ctx, tc.event, 1)
		require.Error(t, err, tc.name)
		require.Equal(t, ReceiveStateFailed, sCopy.State(), tc.name)
	}

	// Plain BTC receive rejects asset InArkHtlcEvent.
	btcRecv := &ReceiveSession{
		client:         receiverClient,
		PaymentHash:    recvSession.PaymentHash,
		amountSat:      5000,
		state:          ReceiveStateInvoiceCreated,
		clientPubKey:   receiverPriv.PubKey(),
		operatorPubKey: operatorPriv.PubKey(),
	}
	err = btcRecv.acceptInArkHtlcEvent(ctx, &InArkHtlcEvent{
		PaymentHash:      recvSession.PaymentHash,
		SenderPubkey:     senderPriv.PubKey(),
		VHTLCConfig:      validCfg,
		AssetRef:         assetRefA,
		AssetAmount:      assetAmount,
		TaprootAssetRoot: ledger.assetRoot[:],
	}, 1)
	require.Error(t, err)
	require.Equal(t, ReceiveStateFailed, btcRecv.State())

	// Asset receive rejects Lightning OutSwapHtlcEvent.
	sOutCopy := *recvSession
	err = sOutCopy.acceptOutSwapHtlcEvent(ctx, &OutSwapHtlcEvent{
		PaymentHash: recvSession.PaymentHash,
	}, nil, 1)
	require.Error(t, err)
	require.Equal(t, ReceiveStateFailed, sOutCopy.State())

	// 7. Receiver refuses to release preimage if WaitIndexedAssetVTXO fails
	// cryptographic verification (codes.DataLoss).
	ledger.mu.Lock()
	ledger.verifyErr = status.Error(
		codes.DataLoss, "invalid asset transfer proof",
	)
	ledger.mu.Unlock()

	sVerify := *recvSession
	err = sVerify.acceptInArkHtlcEvent(ctx, &InArkHtlcEvent{
		PaymentHash:      recvSession.PaymentHash,
		SenderPubkey:     senderPriv.PubKey(),
		VHTLCConfig:      validCfg,
		AssetRef:         assetRefA,
		AssetAmount:      assetAmount,
		TaprootAssetRoot: ledger.assetRoot[:],
	}, 1)
	require.NoError(t, err)
	require.Equal(t, ReceiveStateHTLCEventAccepted, sVerify.State())

	_, err = sVerify.Wait(ctx)
	require.Error(t, err)
	require.Equal(t, ReceiveStateFailed, sVerify.State())

	receiverDaemon.mu.Lock()
	require.Zero(
		t, receiverDaemon.customSendCalls,
		"receiver must never release preimage when verification fails",
	)
	receiverDaemon.mu.Unlock()
}

// TestInArkAssetStoreRoundTripAndPublishResume verifies SQLite migration 6
// persistence for both receive and pay asset sessions, sender crash recovery
// between SendAssetOOR and PublishInArkHtlc, and receiver restart recovery
// re-fetching the verified sealed package via WaitIndexedAssetVTXO.
func TestInArkAssetStoreRoundTripAndPublishResume(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	chainParams := &chaincfg.RegressionNetParams
	assetRef := testCanonicalAssetRef(t, 0x77)
	const assetAmount uint64 = 42_000

	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	receiverPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	senderPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	invPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	ledger := newTestAssetArkLedger(t, operatorPriv.PubKey())
	server := newTestInArkAssetSwapServer(t, chainParams)
	// Simulate a failure on the very first PublishInArkHtlc call after
	// SendAssetOOR succeeds.
	server.failFirstPub.Store(true)

	receiverDaemon := newTestAssetDaemon(t, receiverPriv, ledger)
	senderDaemon := newTestAssetDaemon(t, senderPriv, ledger)

	receiverStore := newTestSwapStore(t)
	senderStore := newTestSwapStore(t)

	invGen := NewEphemeralInvoiceGenerator(invPriv, func() (uint32, error) {
		return ledger.height(), nil
	}, chainParams)

	receiverClient := NewSwapClientWithStore(
		server, receiverDaemon, btclog.Disabled, invGen, receiverStore,
	)
	receiverClient.SetChainParams(chainParams)
	receiverClient.SetOutSwapEventReceiver(server)
	receiverClient.waitPollInterval = 5 * time.Millisecond
	receiverClient.claimRetryDelay = 5 * time.Millisecond

	senderClient := NewSwapClientWithStore(
		server, senderDaemon, btclog.Disabled, nil, senderStore,
	)
	senderClient.SetChainParams(chainParams)
	senderClient.waitPollInterval = 5 * time.Millisecond

	recvSession, err := receiverClient.StartReceiveAssetInArk(
		ctx, assetRef, assetAmount, "crash resume", 30*time.Minute,
	)
	require.NoError(t, err)

	paySession, err := senderClient.StartPayInArkAsset(
		ctx, recvSession.Invoice, assetRef, assetAmount,
	)
	require.NoError(t, err)

	// Advance sender past funding into WaitingForClaim; publication is
	// best-effort inside WaitingForClaim so the session enters
	// WaitingForClaim immediately with htlcPublished == false and
	// taproot_asset_root persisted.
	err = paySession.runUntil(ctx, PayStateWaitingForClaim)
	require.NoError(t, err)
	require.Equal(t, PayStateWaitingForClaim, paySession.State())
	require.False(t, paySession.htlcPublished)

	// Reload the sender session from SQLite as if the process restarted.
	reloadedPay, err := senderClient.ResumePayViaLightning(
		ctx, recvSession.PaymentHash,
	)
	require.NoError(t, err)
	require.Equal(t, PayStateWaitingForClaim, reloadedPay.State())
	require.Equal(t, assetRef, reloadedPay.assetRef)
	require.Equal(t, assetAmount, reloadedPay.assetAmount)
	require.Equal(t, ledger.assetRoot[:], reloadedPay.taprootAssetRoot)
	require.False(t, reloadedPay.htlcPublished)

	// Drive best-effort publication twice: first hits the injected
	// transient error without failing the swap, second succeeds and
	// persists htlcPublished == true!
	reloadedPay.tryPublishInArkHTLCBestEffort(ctx)
	require.False(t, reloadedPay.htlcPublished)
	reloadedPay.tryPublishInArkHTLCBestEffort(ctx)
	require.True(t, reloadedPay.htlcPublished)

	reloadedAfterPub, err := senderClient.ResumePayViaLightning(
		ctx, recvSession.PaymentHash,
	)
	require.NoError(t, err)
	require.True(t, reloadedAfterPub.htlcPublished)

	// Receiver accepts event and observes funding, then "restarts" before
	// claiming (clearing the in-memory sealed package!).
	_, _, err = recvSession.WaitForFunding(ctx)
	require.NoError(t, err)
	require.Equal(t, ReceiveStateVHTLCFunded, recvSession.State())

	reloadedRecv, err := receiverClient.ResumeReceiveViaLightning(
		ctx, recvSession.PaymentHash,
	)
	require.NoError(t, err)
	require.Equal(t, ReceiveStateVHTLCFunded, reloadedRecv.State())
	require.Equal(t, assetRef, reloadedRecv.assetRef)
	require.Equal(t, assetAmount, reloadedRecv.assetAmount)
	require.Equal(t, ledger.assetRoot[:], reloadedRecv.taprootAssetRoot)
	require.Empty(
		t, reloadedRecv.assetSealedPackage,
		"sealed package must not be stored in SQLite",
	)

	// Resumed receiver re-fetches verified sealed package via
	// WaitIndexedAssetVTXO and completes claim; resumed sender observes
	// preimage and completes!
	recvRes, err := reloadedRecv.Wait(ctx)
	require.NoError(t, err)
	require.Equal(t, ReceiveStateCompleted, reloadedRecv.State())
	require.Equal(t, recvSession.Preimage, recvRes.Preimage)

	payRes, err := reloadedAfterPub.Wait(ctx)
	require.NoError(t, err)
	require.Equal(t, PayStateCompleted, reloadedAfterPub.State())
	require.Equal(t, recvSession.Preimage, payRes.Preimage)

	server.mu.Lock()
	require.Equal(t, 2, server.publishCalls)
	server.mu.Unlock()
}

// testGRPCAssetSwapServiceClient is a lightweight swaprpc.SwapServiceClient
// stub for testing GRPCSwapServerConn's RequestAssetChannelID,
// PublishInArkHTLC, and proto mappers.
type testGRPCAssetSwapServiceClient struct {
	swaprpc.SwapServiceClient

	lastReqChannel *swaprpc.RequestChannelIdRequest
	reqChannelResp *swaprpc.RequestChannelIdResponse
	lastPublishReq *swaprpc.PublishInArkHtlcRequest
	quoteResp      *swaprpc.QuoteInSwapResponse
	createResp     *swaprpc.CreateInSwapResponse
}

func (c *testGRPCAssetSwapServiceClient) RequestChannelId(_ context.Context,
	in *swaprpc.RequestChannelIdRequest, _ ...grpc.CallOption) (
	*swaprpc.RequestChannelIdResponse, error) {

	c.lastReqChannel = in

	return c.reqChannelResp, nil
}

func (c *testGRPCAssetSwapServiceClient) PublishInArkHtlc(_ context.Context,
	in *swaprpc.PublishInArkHtlcRequest, _ ...grpc.CallOption) (
	*swaprpc.PublishInArkHtlcResponse, error) {

	c.lastPublishReq = in

	return &swaprpc.PublishInArkHtlcResponse{}, nil
}

func (c *testGRPCAssetSwapServiceClient) QuoteInSwap(_ context.Context,
	_ *swaprpc.QuoteInSwapRequest, _ ...grpc.CallOption) (
	*swaprpc.QuoteInSwapResponse, error) {

	return c.quoteResp, nil
}

func (c *testGRPCAssetSwapServiceClient) CreateInSwap(_ context.Context,
	_ *swaprpc.CreateInSwapRequest, _ ...grpc.CallOption) (
	*swaprpc.CreateInSwapResponse, error) {

	return c.createResp, nil
}

// TestGRPCSwapServerConnAssetRPCs verifies GRPCSwapServerConn's asset receive
// registration, PublishInArkHtlc, and proto mappers for QuoteInSwap,
// CreateInSwap, and InArkHtlcEvent.
func TestGRPCSwapServerConnAssetRPCs(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	assetRef := testCanonicalAssetRef(t, 0x55)
	const assetAmount uint64 = 77_000
	assetRoot := testAssetRoot(0x99)

	clientPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	receiverPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	var paymentHash lntypes.Hash
	paymentHash[0] = 0x33

	inArkSettlement := swaprpc.SettlementType_SETTLEMENT_TYPE_IN_ARK
	stub := &testGRPCAssetSwapServiceClient{
		reqChannelResp: &swaprpc.RequestChannelIdResponse{
			SettlementType: inArkSettlement,
			AssetRef:       assetRef,
			AssetAmount:    assetAmount,
		},
		quoteResp: &swaprpc.QuoteInSwapResponse{
			PaymentHash:    paymentHash[:],
			SettlementType: inArkSettlement,
			Expiry: timestamppb.New(
				time.Now().Add(time.Hour),
			),
			AssetRef:    assetRef,
			AssetAmount: assetAmount,
			ReceiverVhtlcPubkey: receiverPriv.
				PubKey().
				SerializeCompressed(),
			AssetTermsSignature: bytes.Repeat([]byte{0x1b}, 65),
		},
		createResp: &swaprpc.CreateInSwapResponse{
			PaymentHash:    paymentHash[:],
			SettlementType: inArkSettlement,
			ServerPubkey: receiverPriv.
				PubKey().
				SerializeCompressed(),
			Expiry: timestamppb.New(
				time.Now().Add(time.Hour),
			),
			VhtlcConfig: &swaprpc.VHTLCConfig{
				RefundLocktime:                       500,
				UnilateralClaimDelay:                 12,
				UnilateralRefundDelay:                24,
				UnilateralRefundWithoutReceiverDelay: 36,
				SwapserverPubkey: clientPriv.
					PubKey().
					SerializeCompressed(),
			},
			AssetRef:            assetRef,
			AssetAmount:         assetAmount,
			AssetTermsSignature: bytes.Repeat([]byte{0x1b}, 65),
		},
	}

	conn := newSwapServerConn(stub)
	conn.creditAccountSigner = func(_ context.Context, _ []byte,
		digest [32]byte, _ int64, _ [creditAccountNonceSize]byte) (
		*schnorr.Signature, error) {

		return schnorr.Sign(clientPriv, digest[:])
	}

	// RequestAssetChannelID sends AssetRef, AssetAmount, AmountSat=0,
	// SupportsInArkCredit=false, and accepts empty RouteHintPaths.
	outQuote, err := conn.RequestAssetChannelID(
		ctx, clientPriv.PubKey(), paymentHash, assetRef, assetAmount,
		1800, nil, nil,
		bytes.Repeat(
			[]byte{0x1b}, 65,
		),
	)
	require.NoError(t, err)
	require.Equal(t, SettlementTypeInArk, outQuote.SettlementType)
	require.Equal(t, assetRef, outQuote.AssetRef)
	require.Equal(t, assetAmount, outQuote.AssetAmount)
	require.Empty(t, outQuote.RouteHintPaths)
	require.Zero(t, stub.lastReqChannel.GetAmountSat())
	require.False(t, stub.lastReqChannel.GetSupportsInArkCredit())
	require.Equal(t, assetRef, stub.lastReqChannel.GetAssetRef())
	require.Equal(t, assetAmount, stub.lastReqChannel.GetAssetAmount())

	// QuoteInSwap maps asset fields with zero sat amounts.
	inQuote, err := conn.QuoteInSwap(ctx, "lnbcrt1dummy", 0)
	require.NoError(t, err)
	require.Equal(t, SettlementTypeInArk, inQuote.SettlementType)
	require.Equal(t, assetRef, inQuote.AssetRef)
	require.Equal(t, assetAmount, inQuote.AssetAmount)
	require.Zero(t, inQuote.AmountSat)

	// CreateInSwap maps asset fields with zero sat amount.
	inCfg, err := conn.CreateInSwap(
		ctx, "lnbcrt1dummy", 0, clientPriv.PubKey(), nil,
	)
	require.NoError(t, err)
	require.Equal(t, SettlementTypeInArk, inCfg.SettlementType)
	require.Equal(t, assetRef, inCfg.AssetRef)
	require.Equal(t, assetAmount, inCfg.AssetAmount)

	// PublishInArkHTLC passes signed owner proof and composed metadata.
	daemon := newTestAssetDaemon(
		t, clientPriv,
		newTestAssetArkLedger(
			t, receiverPriv.PubKey(),
		),
	)
	proof, err := newPublishInArkHtlcOwnerProof(
		ctx, daemon, clientPriv.PubKey(), paymentHash, "aaaa:0", 1000,
		assetRoot, 1700000000,
	)
	require.NoError(t, err)
	require.NoError(
		t,
		verifyPublishInArkHtlcProof(
			proof, clientPriv.PubKey(), paymentHash, "aaaa:0", 1000,
			assetRoot[:],
		),
	)

	err = conn.PublishInArkHTLC(
		ctx, paymentHash, clientPriv.PubKey(), proof, "aaaa:0", 1000,
		assetRoot[:],
	)
	require.NoError(t, err)
	require.Equal(t, "aaaa:0", stub.lastPublishReq.GetVhtlcOutpoint())
	require.EqualValues(t, 1000, stub.lastPublishReq.GetVhtlcAmountSat())
	require.Equal(
		t, assetRoot[:], stub.lastPublishReq.GetTaprootAssetRoot(),
	)

	// inArkHtlcEventFromProto maps asset fields cleanly and rejects
	// partial/invalid asset payloads.
	ev, err := inArkHtlcEventFromProto(&swaprpc.InArkHtlcEvent{
		PaymentHash:  paymentHash[:],
		SenderPubkey: clientPriv.PubKey().SerializeCompressed(),
		VhtlcConfig: &swaprpc.VHTLCConfig{
			RefundLocktime:                       500,
			UnilateralClaimDelay:                 12,
			UnilateralRefundDelay:                24,
			UnilateralRefundWithoutReceiverDelay: 36,
			SwapserverPubkey: clientPriv.
				PubKey().
				SerializeCompressed(),
		},
		AssetRef:         strings.ToUpper(assetRef),
		AssetAmount:      assetAmount,
		TaprootAssetRoot: assetRoot[:],
	})
	require.NoError(t, err)
	require.Equal(t, assetRef, ev.AssetRef)
	require.Equal(t, assetAmount, ev.AssetAmount)
	require.Equal(t, assetRoot[:], ev.TaprootAssetRoot)

	_, err = inArkHtlcEventFromProto(&swaprpc.InArkHtlcEvent{
		PaymentHash:  paymentHash[:],
		SenderPubkey: clientPriv.PubKey().SerializeCompressed(),
		VhtlcConfig: &swaprpc.VHTLCConfig{
			RefundLocktime:                       500,
			UnilateralClaimDelay:                 12,
			UnilateralRefundDelay:                24,
			UnilateralRefundWithoutReceiverDelay: 36,
			SwapserverPubkey: clientPriv.
				PubKey().
				SerializeCompressed(),
		},
		AssetRef:    assetRef,
		AssetAmount: assetAmount,
		// Missing TaprootAssetRoot must fail closed.
	})
	require.Error(t, err)
	require.False(t, errors.Is(err, context.Canceled))
}

// TestInArkAssetPermanentPublishFailureStillRefunds verifies that a permanent
// PublishInArkHtlc rejection never blocks claim detection or locktime refunds.
func TestInArkAssetPermanentPublishFailureStillRefunds(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	chainParams := &chaincfg.RegressionNetParams
	assetRef := testCanonicalAssetRef(t, 0x61)
	const assetAmount uint64 = 12_000

	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	receiverPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	senderPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	invPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	ledger := newTestAssetArkLedger(t, operatorPriv.PubKey())
	server := newTestInArkAssetSwapServer(t, chainParams)
	server.refundLocktime = 200
	server.permFailPublish.Store(true)

	receiverDaemon := newTestAssetDaemon(t, receiverPriv, ledger)
	senderDaemon := newTestAssetDaemon(t, senderPriv, ledger)

	invGen := NewEphemeralInvoiceGenerator(invPriv, func() (uint32, error) {
		return ledger.height(), nil
	}, chainParams)

	receiverClient := NewSwapClient(
		server, receiverDaemon, btclog.Disabled, invGen,
	)
	receiverClient.SetChainParams(chainParams)
	receiverClient.SetOutSwapEventReceiver(server)

	senderClient := NewSwapClientWithStore(
		server, senderDaemon, btclog.Disabled, nil, newTestSwapStore(t),
	)
	senderClient.SetChainParams(chainParams)
	senderClient.waitPollInterval = 5 * time.Millisecond
	senderClient.fundingResumeGracePeriod = 5 * time.Millisecond

	recvSession, err := receiverClient.StartReceiveAssetInArk(
		ctx, assetRef, assetAmount, "perm pub fail", 30*time.Minute,
	)
	require.NoError(t, err)

	paySession, err := senderClient.StartPayInArkAsset(
		ctx, recvSession.Invoice, assetRef, assetAmount,
	)
	require.NoError(t, err)

	require.NoError(t, paySession.runUntil(ctx, PayStateWaitingForClaim))
	require.Equal(t, PayStateWaitingForClaim, paySession.State())

	// Advance height past refund locktime even though PublishInArkHtlc
	// permanently rejects; payer must still complete its timeout refund.
	ledger.setHeight(250)
	_, err = paySession.Wait(ctx)
	require.ErrorIs(t, err, ErrSwapRefunded)
	require.Equal(t, PayStateRefunded, paySession.State())
	require.Equal(t, 1, server.publishCalls)
}

// TestInArkAssetWithheldLiveRowArmsLocallyAndRefunds verifies that when the
// operator withholds the LIVE indexer row after SendAssetOOR succeeds, the
// payer arms refund recovery immediately from SendAssetOOR's local carrier
// amount and does not fail terminally when the locktime approaches.
func TestInArkAssetWithheldLiveRowArmsLocallyAndRefunds(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	chainParams := &chaincfg.RegressionNetParams
	assetRef := testCanonicalAssetRef(t, 0x62)
	const assetAmount uint64 = 15_000

	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	receiverPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	senderPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	invPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	ledger := newTestAssetArkLedger(t, operatorPriv.PubKey())
	server := newTestInArkAssetSwapServer(t, chainParams)
	server.refundLocktime = 200

	receiverDaemon := newTestAssetDaemon(t, receiverPriv, ledger)
	senderDaemon := newTestAssetDaemon(t, senderPriv, ledger)
	// Hide LIVE rows on the sender's indexer queries during funding.
	senderDaemon.hideLiveRow = true

	invGen := NewEphemeralInvoiceGenerator(invPriv, func() (uint32, error) {
		return ledger.height(), nil
	}, chainParams)

	receiverClient := NewSwapClient(
		server, receiverDaemon, btclog.Disabled, invGen,
	)
	receiverClient.SetChainParams(chainParams)
	receiverClient.SetOutSwapEventReceiver(server)

	senderClient := NewSwapClientWithStore(
		server, senderDaemon, btclog.Disabled, nil, newTestSwapStore(t),
	)
	senderClient.SetChainParams(chainParams)
	senderClient.waitPollInterval = 5 * time.Millisecond
	senderClient.fundingResumeGracePeriod = 5 * time.Millisecond

	recvSession, err := receiverClient.StartReceiveAssetInArk(
		ctx, assetRef, assetAmount, "withheld live", 30*time.Minute,
	)
	require.NoError(t, err)

	paySession, err := senderClient.StartPayInArkAsset(
		ctx, recvSession.Invoice, assetRef, assetAmount,
	)
	require.NoError(t, err)

	// Funding succeeds and arms recovery locally without the LIVE row.
	require.NoError(t, paySession.runUntil(ctx, PayStateWaitingForClaim))
	require.Equal(t, PayStateWaitingForClaim, paySession.State())
	require.NotEmpty(t, paySession.refundRecoveryID)
	require.Equal(t, ledger.carrierSat, paySession.vhtlcAmount)
	require.Len(t, senderDaemon.armReqs, 1)

	// Once refundLocktime is reached and the indexer surfaces the live row
	// for sealed-package lookup, the payer completes the timeout refund.
	senderDaemon.mu.Lock()
	senderDaemon.hideLiveRow = false
	senderDaemon.mu.Unlock()
	ledger.setHeight(250)

	_, err = paySession.Wait(ctx)
	require.ErrorIs(t, err, ErrSwapRefunded)
	require.Equal(t, PayStateRefunded, paySession.State())
}

// TestInArkAssetReadinessPreflight verifies that an unready daemon
// (missing defaultexitaddress or older Unimplemented daemon) is rejected
// upfront before RequestAssetChannelID or CreateInSwap is ever called.
func TestInArkAssetReadinessPreflight(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	chainParams := &chaincfg.RegressionNetParams
	assetRef := testCanonicalAssetRef(t, 0x63)

	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	receiverPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	senderPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	invPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	ledger := newTestAssetArkLedger(t, operatorPriv.PubKey())
	server := newTestInArkAssetSwapServer(t, chainParams)

	receiverDaemon := newTestAssetDaemon(t, receiverPriv, ledger)
	senderDaemon := newTestAssetDaemon(t, senderPriv, ledger)

	invGen := NewEphemeralInvoiceGenerator(invPriv, func() (uint32, error) {
		return ledger.height(), nil
	}, chainParams)

	receiverClient := NewSwapClient(
		server, receiverDaemon, btclog.Disabled, invGen,
	)
	receiverClient.SetChainParams(chainParams)
	senderClient := NewSwapClient(
		server, senderDaemon, btclog.Disabled, nil,
	)
	senderClient.SetChainParams(chainParams)

	// Receiver without exit address fails before registering an intent.
	receiverDaemon.readinessErr = status.Error(
		codes.FailedPrecondition, "missing defaultexitaddress",
	)
	_, err = receiverClient.StartReceiveAssetInArk(
		ctx, assetRef, 5_000, "no exit addr", time.Hour,
	)
	require.ErrorContains(t, err, "readiness check failed")
	require.Empty(t, server.intents)

	// Once receiver is ready, issue a valid invoice.
	receiverDaemon.readinessErr = nil
	recvSession, err := receiverClient.StartReceiveAssetInArk(
		ctx, assetRef, 5_000, "ready", time.Hour,
	)
	require.NoError(t, err)

	// Payer with Unimplemented daemon fails before CreateInSwap or funding.
	senderDaemon.readinessErr = status.Error(
		codes.Unimplemented, "old daemon",
	)
	_, err = senderClient.StartPayInArkAsset(
		ctx, recvSession.Invoice, assetRef, 5_000,
	)
	require.ErrorContains(t, err, "readiness check failed")
	require.Zero(t, ledger.policySendReqs)
}

// TestInArkAssetClaimAndRefundKeyRotation verifies that after a proven
// pre-PONR failure on claim or refund, the SDK rotates the persisted attempt
// counter so the next submission uses a fresh idempotency key and succeeds.
func TestInArkAssetClaimAndRefundKeyRotation(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	chainParams := &chaincfg.RegressionNetParams
	assetRef := testCanonicalAssetRef(t, 0x64)
	const assetAmount uint64 = 20_000

	// 1. Claim side: first claim fails pre-PONR; second uses rotated key
	// and completes cleanly.
	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	receiverPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	senderPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	invPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	ledger := newTestAssetArkLedger(t, operatorPriv.PubKey())
	server := newTestInArkAssetSwapServer(t, chainParams)
	receiverDaemon := newTestAssetDaemon(t, receiverPriv, ledger)
	receiverDaemon.failCustomPrePON = 1
	senderDaemon := newTestAssetDaemon(t, senderPriv, ledger)

	invGen := NewEphemeralInvoiceGenerator(invPriv, func() (uint32, error) {
		return ledger.height(), nil
	}, chainParams)

	receiverClient := NewSwapClientWithStore(
		server, receiverDaemon, btclog.Disabled, invGen,
		newTestSwapStore(t),
	)
	receiverClient.SetChainParams(chainParams)
	receiverClient.SetOutSwapEventReceiver(server)
	receiverClient.waitPollInterval = 5 * time.Millisecond
	receiverClient.claimRetryDelay = 5 * time.Millisecond

	senderClient := NewSwapClientWithStore(
		server, senderDaemon, btclog.Disabled, nil, newTestSwapStore(t),
	)
	senderClient.SetChainParams(chainParams)
	senderClient.waitPollInterval = 5 * time.Millisecond
	senderClient.fundingResumeGracePeriod = 5 * time.Millisecond

	recvSession, err := receiverClient.StartReceiveAssetInArk(
		ctx, assetRef, assetAmount, "rotate claim", 30*time.Minute,
	)
	require.NoError(t, err)

	paySession, err := senderClient.StartPayInArkAsset(
		ctx, recvSession.Invoice, assetRef, assetAmount,
	)
	require.NoError(t, err)

	recvErrCh := make(chan error, 1)
	go func() {
		_, rErr := recvSession.Wait(ctx)
		recvErrCh <- rErr
	}()

	payRes, err := paySession.Wait(ctx)
	require.NoError(t, err)
	require.NoError(t, <-recvErrCh)
	require.Equal(t, recvSession.Preimage, payRes.Preimage)
	require.Equal(t, uint32(2), recvSession.claimAttempt)
	require.GreaterOrEqual(t, len(receiverDaemon.customSendKeys), 2)
	lastClaimKey := receiverDaemon.customSendKeys[len(
		receiverDaemon.customSendKeys,
	)-1]
	require.NotEqual(t, receiverDaemon.customSendKeys[0], lastClaimKey)

	// 2. Refund side: first refund fails pre-PONR; second uses rotated key
	// and refunds cleanly.
	ledger2 := newTestAssetArkLedger(t, operatorPriv.PubKey())
	server2 := newTestInArkAssetSwapServer(t, chainParams)
	server2.refundLocktime = 200
	receiverDaemon2 := newTestAssetDaemon(t, receiverPriv, ledger2)
	senderDaemon2 := newTestAssetDaemon(t, senderPriv, ledger2)
	senderDaemon2.failCustomPrePON = 1

	receiverClient2 := NewSwapClient(
		server2, receiverDaemon2, btclog.Disabled, invGen,
	)
	receiverClient2.SetChainParams(chainParams)
	senderClient2 := NewSwapClientWithStore(
		server2, senderDaemon2, btclog.Disabled, nil,
		newTestSwapStore(t),
	)
	senderClient2.SetChainParams(chainParams)
	senderClient2.waitPollInterval = 5 * time.Millisecond

	recvSession2, err := receiverClient2.StartReceiveAssetInArk(
		ctx, assetRef, assetAmount, "rotate refund", 30*time.Minute,
	)
	require.NoError(t, err)

	paySession2, err := senderClient2.StartPayInArkAsset(
		ctx, recvSession2.Invoice, assetRef, assetAmount,
	)
	require.NoError(t, err)
	require.NoError(t, paySession2.runUntil(ctx, PayStateWaitingForClaim))

	ledger2.setHeight(250)
	_, err = paySession2.Wait(ctx)
	require.ErrorIs(t, err, ErrSwapRefunded)
	require.Equal(t, PayStateRefunded, paySession2.State())
	require.Equal(t, uint32(1), paySession2.refundAttempt)
	require.GreaterOrEqual(t, len(senderDaemon2.customSendKeys), 2)
	lastRefundKey := senderDaemon2.customSendKeys[len(
		senderDaemon2.customSendKeys,
	)-1]
	require.NotEqual(t, senderDaemon2.customSendKeys[0], lastRefundKey)
}

// TestInArkAssetLookupErrorAfterFundingNeverFailsReceive verifies that once
// funding has been cryptographically verified, a lookup error during claim
// refresh never terminally fails the receive session.
func TestInArkAssetLookupErrorAfterFundingNeverFailsReceive(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	chainParams := &chaincfg.RegressionNetParams
	assetRef := testCanonicalAssetRef(t, 0x65)
	const assetAmount uint64 = 18_000

	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	receiverPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	senderPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	invPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	ledger := newTestAssetArkLedger(t, operatorPriv.PubKey())
	server := newTestInArkAssetSwapServer(t, chainParams)
	receiverDaemon := newTestAssetDaemon(t, receiverPriv, ledger)
	senderDaemon := newTestAssetDaemon(t, senderPriv, ledger)

	invGen := NewEphemeralInvoiceGenerator(invPriv, func() (uint32, error) {
		return ledger.height(), nil
	}, chainParams)

	receiverClient := NewSwapClientWithStore(
		server, receiverDaemon, btclog.Disabled, invGen,
		newTestSwapStore(t),
	)
	receiverClient.SetChainParams(chainParams)
	receiverClient.SetOutSwapEventReceiver(server)
	receiverClient.waitPollInterval = 5 * time.Millisecond
	receiverClient.claimRetryDelay = 5 * time.Millisecond

	senderClient := NewSwapClientWithStore(
		server, senderDaemon, btclog.Disabled, nil, newTestSwapStore(t),
	)
	senderClient.SetChainParams(chainParams)
	senderClient.waitPollInterval = 5 * time.Millisecond
	senderClient.fundingResumeGracePeriod = 5 * time.Millisecond

	recvSession, err := receiverClient.StartReceiveAssetInArk(
		ctx, assetRef, assetAmount, "lookup err after fund",
		30*time.Minute,
	)
	require.NoError(t, err)

	paySession, err := senderClient.StartPayInArkAsset(
		ctx, recvSession.Invoice, assetRef, assetAmount,
	)
	require.NoError(t, err)
	require.NoError(t, paySession.runUntil(ctx, PayStateWaitingForClaim))
	paySession.tryPublishInArkHTLCBestEffort(ctx)
	require.True(t, paySession.htlcPublished)

	_, _, err = recvSession.WaitForFunding(ctx)
	require.NoError(t, err)
	require.Equal(t, ReceiveStateVHTLCFunded, recvSession.State())

	// Inject a malicious FailedPrecondition lookup error during claim
	// refresh; receiver must retain its cached sealed package and complete
	// rather than failing terminally.
	ledger.mu.Lock()
	ledger.verifyErr = status.Error(
		codes.FailedPrecondition, "operator error after funding",
	)
	ledger.mu.Unlock()

	_, err = recvSession.Wait(ctx)
	require.NoError(t, err)
	require.Equal(t, ReceiveStateCompleted, recvSession.State())
}

// TestInArkAssetSignedTermsRejectsDishonestServer verifies that a swap server
// that inflates asset_amount or substitutes its own receiver vHTLC key is
// rejected cryptographically by QuotePayInArkAsset and StartPayInArkAsset.
func TestInArkAssetSignedTermsRejectsDishonestServer(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	chainParams := &chaincfg.RegressionNetParams
	assetRef := testCanonicalAssetRef(t, 0x66)
	const assetAmount uint64 = 42_000

	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	receiverPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	senderPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	attackerPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	invPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	ledger := newTestAssetArkLedger(t, operatorPriv.PubKey())
	server := newTestInArkAssetSwapServer(t, chainParams)
	receiverDaemon := newTestAssetDaemon(t, receiverPriv, ledger)
	senderDaemon := newTestAssetDaemon(t, senderPriv, ledger)

	invGen := NewEphemeralInvoiceGenerator(invPriv, func() (uint32, error) {
		return ledger.height(), nil
	}, chainParams)

	receiverClient := NewSwapClient(
		server, receiverDaemon, btclog.Disabled, invGen,
	)
	receiverClient.SetChainParams(chainParams)
	senderClient := NewSwapClient(
		server, senderDaemon, btclog.Disabled, nil,
	)
	senderClient.SetChainParams(chainParams)

	recvSession, err := receiverClient.StartReceiveAssetInArk(
		ctx, assetRef, assetAmount, "signed terms", time.Hour,
	)
	require.NoError(t, err)

	// 1. Honest server quote passes signature verification.
	quote, err := senderClient.QuotePayInArkAsset(ctx, recvSession.Invoice)
	require.NoError(t, err)
	require.Equal(t, assetAmount, quote.AssetAmount)

	// 2. Dishonest server inflates amount 10x -> rejected at quote & start!
	server.mu.Lock()
	intent := server.intents[recvSession.PaymentHash]
	intent.assetAmount = assetAmount * 10
	server.mu.Unlock()

	_, err = senderClient.QuotePayInArkAsset(ctx, recvSession.Invoice)
	require.ErrorContains(t, err, "terms signature")
	_, err = senderClient.StartPayInArkAsset(
		ctx, recvSession.Invoice, assetRef, assetAmount*10,
	)
	require.ErrorContains(t, err, "terms signature")

	// 3. Dishonest server restores amount but swaps receiver vHTLC key ->
	// rejected at quote & start!
	server.mu.Lock()
	intent.assetAmount = assetAmount
	intent.receiverKey = attackerPriv.PubKey()
	server.mu.Unlock()

	_, err = senderClient.QuotePayInArkAsset(ctx, recvSession.Invoice)
	require.ErrorContains(t, err, "terms signature")
	_, err = senderClient.StartPayInArkAsset(
		ctx, recvSession.Invoice, assetRef, assetAmount,
	)
	require.ErrorContains(t, err, "terms signature")
}

// TestInArkAssetRejectsUnsafeTimingAndExpiringBatch verifies that
// the receiver refuses an unsafe claim recovery window or an expiring batch
// before releasing the preimage, replays a claim whose first response was lost
// even after the pre-reveal window closes, and rejects retrying the same
// invoice with altered terms.
func TestInArkAssetRejectsUnsafeTimingAndExpiringBatch(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	chainParams := &chaincfg.RegressionNetParams
	assetRef := testCanonicalAssetRef(t, 0x67)
	const assetAmount uint64 = 10_000

	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	receiverPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	senderPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	invPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	ledger := newTestAssetArkLedger(t, operatorPriv.PubKey())
	server := newTestInArkAssetSwapServer(t, chainParams)
	receiverDaemon := newTestAssetDaemon(t, receiverPriv, ledger)
	senderDaemon := newTestAssetDaemon(t, senderPriv, ledger)

	invGen := NewEphemeralInvoiceGenerator(invPriv, func() (uint32, error) {
		return ledger.height(), nil
	}, chainParams)

	receiverClient := NewSwapClientWithStore(
		server, receiverDaemon, btclog.Disabled, invGen,
		newTestSwapStore(t),
	)
	receiverClient.SetChainParams(chainParams)
	senderClient := NewSwapClientWithStore(
		server, senderDaemon, btclog.Disabled, nil, newTestSwapStore(t),
	)
	senderClient.SetChainParams(chainParams)

	recvSession, err := receiverClient.StartReceiveAssetInArk(
		ctx, assetRef, assetAmount, "timing check", time.Hour,
	)
	require.NoError(t, err)

	// 1. Unsafe claim window (height 100, refundLocktime 120, claimDelay
	// 12 -> insufficient margin) is rejected before accepting the event.
	unsafeEv := &InArkHtlcEvent{
		PaymentHash:  recvSession.PaymentHash,
		AmountSat:    1000,
		SenderPubkey: senderPriv.PubKey(),
		VHTLCConfig: VHTLCConfig{
			RefundLocktime:                       120,
			UnilateralClaimDelay:                 12,
			UnilateralRefundDelay:                24,
			UnilateralRefundWithoutReceiverDelay: 36,
			SwapServerPubkey: senderPriv.
				PubKey().
				SerializeCompressed(),
		},
		AssetRef:         assetRef,
		AssetAmount:      assetAmount,
		TaprootAssetRoot: ledger.assetRoot[:],
	}
	err = recvSession.acceptInArkHtlcEvent(ctx, unsafeEv, 1)
	require.Error(t, err)
	require.Equal(t, ReceiveStateFailed, recvSession.State())

	// 2. Expiring batch is rejected before claiming.
	recvSession2, err := receiverClient.StartReceiveAssetInArk(
		ctx, assetRef, assetAmount, "expiring batch", time.Hour,
	)
	require.NoError(t, err)
	recvSession2.vhtlcConfig = VHTLCConfig{
		RefundLocktime:       500,
		UnilateralClaimDelay: 12,
	}
	err = recvSession2.validateReceiveFunding(ctx, &VTXOInfo{
		Outpoint:    "aaaa:0",
		AmountSat:   1000,
		BatchExpiry: 110, // height=100 + claimDelay=12 + buffer=1 = 113
	})
	require.Error(t, err)
	require.Equal(t, ReceiveStateFailed, recvSession2.State())

	// 3. Durable asset pay authorization prevents retrying with
	// different terms even after an initial mismatch before row write.
	_, err = senderClient.StartPayInArkAsset(
		ctx, recvSession2.Invoice, assetRef, assetAmount+999,
	)
	require.Error(t, err)
	_, err = senderClient.StartPayInArkAsset(
		ctx, recvSession2.Invoice, assetRef, assetAmount,
	)
	require.ErrorIs(t, err, ErrPayAuthorizationMismatch)

	// 4. Pre-reveal check refuses to reveal the preimage if the block
	// height advanced past the safe recovery window or batch expiry after
	// funding was accepted.
	recvSession3, err := receiverClient.StartReceiveAssetInArk(
		ctx, assetRef, assetAmount, "late reveal", time.Hour,
	)
	require.NoError(t, err)
	paySession3, err := senderClient.StartPayInArkAsset(
		ctx, recvSession3.Invoice, assetRef, assetAmount,
	)
	require.NoError(t, err)
	require.NoError(t, paySession3.runUntil(ctx, PayStateWaitingForClaim))
	paySession3.tryPublishInArkHTLCBestEffort(ctx)
	require.NoError(t, recvSession3.runUntil(ctx, ReceiveStateVHTLCFunded))

	// Advance height so remaining window < exitAncestry + claimDelay +
	// recoveryMargin (even though height < refundLocktime=500).
	ledger.setHeight(450)
	_, err = recvSession3.claimAssetReceiveVHTLC(ctx)
	require.ErrorIs(t, err, errReceiveCooperativeDeadline)
	require.Zero(t, receiverDaemon.customSendCalls)
	require.Zero(t, recvSession3.claimAttempt)

	// 5. Pre-reveal batch expiry check refuses to reveal when the refund
	// locktime still has enough margin, but batch expiry no longer leaves
	// the full claim recovery budget.
	ledger.setHeight(100)
	senderDaemon.batchExpiry = 400
	recvSession4, err := receiverClient.StartReceiveAssetInArk(
		ctx, assetRef, assetAmount, "late batch expiry", time.Hour,
	)
	require.NoError(t, err)
	paySession4, err := senderClient.StartPayInArkAsset(
		ctx, recvSession4.Invoice, assetRef, assetAmount,
	)
	require.NoError(t, err)
	require.NoError(t, paySession4.runUntil(ctx, PayStateWaitingForClaim))
	paySession4.tryPublishInArkHTLCBestEffort(ctx)
	require.NoError(t, recvSession4.runUntil(ctx, ReceiveStateVHTLCFunded))

	// At height 395, refundLocktime (500) still has 105 blocks (>= 96),
	// while batchExpiry (400) is only 5 blocks away.
	ledger.setHeight(395)
	_, err = recvSession4.claimAssetReceiveVHTLC(ctx)
	require.ErrorIs(t, err, errReceiveCooperativeDeadline)
	require.Zero(t, receiverDaemon.customSendCalls)
	require.Zero(t, recvSession4.claimAttempt)

	// 6. Once the first claim attempt is durably recorded and sent, a lost
	// response leaves claimSessionID empty but claimAttempt == 1. Even if
	// the chain advances past the safe pre-reveal window before retry, the
	// receiver must replay under the same idempotency key rather than
	// refusing after the preimage may already be exposed.
	ledger.setHeight(100)
	senderDaemon.batchExpiry = 1000
	receiverClient.claimMaxAttempts = 1
	receiverDaemon.mu.Lock()
	receiverDaemon.dropNextCustomReply = 1
	receiverDaemon.mu.Unlock()

	recvSession5, err := receiverClient.StartReceiveAssetInArk(
		ctx, assetRef, assetAmount, "lost claim reply", time.Hour,
	)
	require.NoError(t, err)
	paySession5, err := senderClient.StartPayInArkAsset(
		ctx, recvSession5.Invoice, assetRef, assetAmount,
	)
	require.NoError(t, err)
	require.NoError(t, paySession5.runUntil(ctx, PayStateWaitingForClaim))
	paySession5.tryPublishInArkHTLCBestEffort(ctx)
	require.NoError(t, recvSession5.runUntil(ctx, ReceiveStateVHTLCFunded))

	_, err = recvSession5.claimAssetReceiveVHTLC(ctx)
	require.Error(t, err)
	require.NotErrorIs(t, err, errReceiveCooperativeDeadline)
	require.Empty(t, recvSession5.claimSessionID)
	require.Equal(t, uint32(1), recvSession5.claimAttempt)

	// Advance past the pre-reveal safe window (still before refundLocktime
	// 500) and verify replay recovers the accepted claim session.
	ledger.setHeight(450)
	replayedSessionID, err := recvSession5.claimAssetReceiveVHTLC(ctx)
	require.NoError(t, err)
	require.NotEmpty(t, replayedSessionID)
	require.Equal(t, uint32(1), recvSession5.claimAttempt)
	require.Len(t, receiverDaemon.customSendKeys, 2)
	require.Equal(
		t, receiverDaemon.customSendKeys[0],
		receiverDaemon.customSendKeys[1],
	)
}

// TestInArkAssetPendingFundingReplayRecovers verifies that a "pending"
// SendAssetOOR reply (session ID without outpoint or taproot asset root) does
// not strand the payer: retries keep probing until complete metadata arrives
// and the payment can refund cleanly.
func TestInArkAssetPendingFundingReplayRecovers(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	chainParams := &chaincfg.RegressionNetParams
	assetRef := testCanonicalAssetRef(t, 0x71)
	const assetAmount uint64 = 12_000

	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	receiverPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	senderPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	invPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	ledger := newTestAssetArkLedger(t, operatorPriv.PubKey())
	server := newTestInArkAssetSwapServer(t, chainParams)
	server.refundLocktime = 200

	receiverDaemon := newTestAssetDaemon(t, receiverPriv, ledger)
	senderDaemon := newTestAssetDaemon(t, senderPriv, ledger)
	senderDaemon.pendingPolicyReplies = 2

	invGen := NewEphemeralInvoiceGenerator(invPriv, func() (uint32, error) {
		return ledger.height(), nil
	}, chainParams)

	receiverClient := NewSwapClient(
		server, receiverDaemon, btclog.Disabled, invGen,
	)
	receiverClient.SetChainParams(chainParams)
	receiverClient.SetOutSwapEventReceiver(server)

	senderClient := NewSwapClientWithStore(
		server, senderDaemon, btclog.Disabled, nil, newTestSwapStore(t),
	)
	senderClient.SetChainParams(chainParams)
	senderClient.waitPollInterval = 5 * time.Millisecond
	senderClient.fundingResumeGracePeriod = 5 * time.Millisecond

	recvSession, err := receiverClient.StartReceiveAssetInArk(
		ctx, assetRef, assetAmount, "pending replay", 30*time.Minute,
	)
	require.NoError(t, err)

	paySession, err := senderClient.StartPayInArkAsset(
		ctx, recvSession.Invoice, assetRef, assetAmount,
	)
	require.NoError(t, err)

	// First two attempts return pending (session ID without outpoint/root)
	// as retryable errors; the third recovers full metadata and advances
	// to WaitingForClaim.
	require.Eventually(t, func() bool {
		err := paySession.runUntil(ctx, PayStateWaitingForClaim)
		if err == nil {
			return true
		}
		var retryable *retryableActionError
		require.ErrorAs(t, err, &retryable)

		return false
	}, 2*time.Second, 5*time.Millisecond)
	require.NotEmpty(t, paySession.vhtlcOutpoint)
	require.NotEmpty(t, paySession.taprootAssetRoot)
	require.Equal(t, assetRef, senderDaemon.fundedAssetRef)
	require.Equal(t, assetAmount, senderDaemon.fundedAssetAmount)

	ledger.setHeight(250)
	_, err = paySession.Wait(ctx)
	require.ErrorIs(t, err, ErrSwapRefunded)
	require.Equal(t, PayStateRefunded, paySession.State())
}

// TestInArkAssetRefundAddressFailureAndHungPublish verifies that transient
// refund-address allocation failures stay retryable, hung PublishInArkHtlc
// calls time out without blocking refunds, and contradicting LIVE indexer rows
// are ignored instead of forcing NeedsIntervention.
func TestInArkAssetRefundAddressFailureAndHungPublish(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	chainParams := &chaincfg.RegressionNetParams
	assetRef := testCanonicalAssetRef(t, 0x72)
	const assetAmount uint64 = 9_000

	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	receiverPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	senderPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	invPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	ledger := newTestAssetArkLedger(t, operatorPriv.PubKey())
	server := newTestInArkAssetSwapServer(t, chainParams)
	server.refundLocktime = 200
	server.hangPublish.Store(true)

	receiverDaemon := newTestAssetDaemon(t, receiverPriv, ledger)
	senderDaemon := newTestAssetDaemon(t, senderPriv, ledger)
	senderDaemon.contradictLiveOutpoint = "fake-contradicting-outpoint:9"

	invGen := NewEphemeralInvoiceGenerator(invPriv, func() (uint32, error) {
		return ledger.height(), nil
	}, chainParams)

	receiverClient := NewSwapClient(
		server, receiverDaemon, btclog.Disabled, invGen,
	)
	receiverClient.SetChainParams(chainParams)
	receiverClient.SetOutSwapEventReceiver(server)

	senderClient := NewSwapClientWithStore(
		server, senderDaemon, btclog.Disabled, nil, newTestSwapStore(t),
	)
	senderClient.SetChainParams(chainParams)
	senderClient.waitPollInterval = 5 * time.Millisecond
	senderClient.fundingResumeGracePeriod = 5 * time.Millisecond
	senderClient.publishHTLCTimeout = 25 * time.Millisecond

	recvSession, err := receiverClient.StartReceiveAssetInArk(
		ctx, assetRef, assetAmount, "hung pub + refund retry",
		30*time.Minute,
	)
	require.NoError(t, err)

	paySession, err := senderClient.StartPayInArkAsset(
		ctx, recvSession.Invoice, assetRef, assetAmount,
	)
	require.NoError(t, err)

	// Fail receive script allocation during initial arming (retryable) and
	// twice more when refunding so both arming and completeRefund retry.
	senderDaemon.mu.Lock()
	senderDaemon.failReceiveScriptCount = 1
	senderDaemon.mu.Unlock()

	require.Eventually(t, func() bool {
		err := paySession.runUntil(ctx, PayStateWaitingForClaim)
		if err == nil {
			return true
		}
		var retryable *retryableActionError
		require.ErrorAs(t, err, &retryable)

		return false
	}, 2*time.Second, 5*time.Millisecond)

	// A contradicting LIVE indexer row (wrong outpoint, 0-sat decoy at a
	// wrong outpoint, or wrong carrier amount at the local outpoint) must
	// be ignored rather than moving the session to RefundInitiated or
	// NeedsIntervention.
	funded, obsErr := paySession.observeLiveVHTLC(ctx)
	require.NoError(t, obsErr)
	require.False(t, funded)
	require.Equal(t, PayStateWaitingForClaim, paySession.State())

	zeroSat := int64(0)
	senderDaemon.mu.Lock()
	senderDaemon.contradictLiveAmount = &zeroSat
	senderDaemon.mu.Unlock()
	funded, obsErr = paySession.observeLiveVHTLC(ctx)
	require.NoError(t, obsErr)
	require.False(t, funded)
	require.Equal(t, PayStateWaitingForClaim, paySession.State())

	wrongCarrierSat := int64(777)
	senderDaemon.mu.Lock()
	senderDaemon.contradictLiveOutpoint = ""
	senderDaemon.contradictLiveAmount = &wrongCarrierSat
	senderDaemon.mu.Unlock()
	funded, obsErr = paySession.observeLiveVHTLC(ctx)
	require.NoError(t, obsErr)
	require.False(t, funded)
	require.Equal(t, PayStateWaitingForClaim, paySession.State())

	// Clear the contradicting row, fail CancelVHTLCRecovery once when the
	// completed refund reconciles, and advance past refundLocktime; even
	// with PublishInArkHtlc hanging on every poll, the 25ms timeout lets
	// the loop reach Refunding, retry recovery cancellation, and finish
	// Refunded.
	senderDaemon.mu.Lock()
	senderDaemon.contradictLiveAmount = nil
	senderDaemon.failCancelCount = 1
	senderDaemon.mu.Unlock()
	ledger.setHeight(250)

	// First Wait reaches Refunding, completes the refund session, and hits
	// the transient CancelVHTLCRecovery failure as a retryable error
	// without entering a terminal failure state.
	var retryable *retryableActionError
	_, err = paySession.Wait(ctx)
	require.ErrorAs(t, err, &retryable)
	require.Equal(t, PayStateRefundInitiated, paySession.State())

	// Retry recovers recovery cancellation and finishes PayStateRefunded.
	_, err = paySession.Wait(ctx)
	require.ErrorIs(t, err, ErrSwapRefunded)
	require.Equal(t, PayStateRefunded, paySession.State())
	require.Positive(t, server.publishCalls)
	senderDaemon.mu.Lock()
	cancelCalls := senderDaemon.cancelCallsCount
	senderDaemon.mu.Unlock()
	require.GreaterOrEqual(t, cancelCalls, 2)

	// Verify completeRefund also treats refund-address allocation failures
	// as retryable when arming never persisted a refund address beforehand.
	ledger.setHeight(100)
	recvSession2, err := receiverClient.StartReceiveAssetInArk(
		ctx, assetRef, assetAmount, "completeRefund addr retry",
		30*time.Minute,
	)
	require.NoError(t, err)
	paySession2, err := senderClient.StartPayInArkAsset(
		ctx, recvSession2.Invoice, assetRef, assetAmount,
	)
	require.NoError(t, err)

	// Fail receive script allocation continuously across funding arming so
	// no refund address is saved before reaching RefundInitiated.
	senderDaemon.mu.Lock()
	senderDaemon.failReceiveScriptCount = 10
	senderDaemon.mu.Unlock()
	err = paySession2.runUntil(ctx, PayStateWaitingForClaim)
	require.ErrorAs(t, err, &retryable)
	require.Empty(t, paySession2.refundReceivePubKey)
	require.NotEmpty(t, paySession2.vhtlcOutpoint)

	require.NoError(
		t, paySession2.initiateRefund(
			ctx, "timeout without prior refund address",
		),
	)
	ledger.setHeight(250)
	senderDaemon.mu.Lock()
	senderDaemon.failReceiveScriptCount = 2
	senderDaemon.mu.Unlock()

	// First completeRefund call hits s.refundPubKey(ctx) and returns a
	// retryable error without entering PayStateFailed; Wait then retries
	// until allocation succeeds and finishes PayStateRefunded.
	err = paySession2.completeRefund(ctx)
	require.ErrorAs(t, err, &retryable)
	require.Equal(t, PayStateRefundInitiated, paySession2.State())

	_, err = paySession2.Wait(ctx)
	require.ErrorIs(t, err, ErrSwapRefunded)
	require.Equal(t, PayStateRefunded, paySession2.State())
	require.NotEmpty(t, paySession2.refundReceivePubKey)
}
