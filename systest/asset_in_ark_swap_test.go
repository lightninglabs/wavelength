//go:build systest

package systest

import (
	"bytes"
	"context"
	"encoding/hex"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btclog/v2"
	tapsdk "github.com/lightninglabs/tap-sdk"
	"github.com/lightninglabs/wavelength/harness"
	"github.com/lightninglabs/wavelength/lib/swaprecovery"
	sdkark "github.com/lightninglabs/wavelength/sdk/ark"
	"github.com/lightninglabs/wavelength/sdk/swaps"
	"github.com/lightninglabs/wavelength/swaprpc"
	"github.com/lightninglabs/wavelength/waverpc"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/zpay32"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// TestInArkAssetSwapEndToEnd exercises the full in-Ark Taproot Asset BOLT-11
// swap lifecycle across real waved daemons, real embedded tapd asset
// verification, real SQLite swap stores, real gRPC swap transport, and the
// strict indexer proof contract:
//   - Preflight readiness rejects missing default exit address and succeeds
//     once configured.
//   - Phase 1: Bob creates an amountless BOLT-11 invoice with receiver-signed
//     asset terms; Alice quotes, pays (merging two asset VTXOs into a composed
//     asset vHTLC), publishes post-funding metadata; Bob verifies the indexed
//     asset package on his embedded tapd engine and claims; Alice extracts
//     Bob's preimage from the claim session fetched via GetOORSessionByTxid
//     with a script_scope proof (strictly rejecting policy_scope / TLV 12/14).
//   - Phase 2: Bob issues a second asset invoice and stays offline; Alice
//     funds the composed asset vHTLC from her change VTXO, regtest mines past
//     refund_locktime, and Alice completes the timeout refund into her wallet.
func TestInArkAssetSwapEndToEnd(t *testing.T) {
	ParallelN(t)

	h := NewSysTestHarness(t, func(opts *harness.Options) {
		opts.StartTapd = true
	})
	h.Harness.FundOperatorLND(btcutilSatoshiPerBitcoin)

	issuer := newAssetTestTapd(t, h)
	ref := mintV1AssetTestAsset(
		t, h, issuer, assetOORLeaf0Units+assetOORLeaf1Units,
	)

	op := newAssetOORTestOperator(t, ref)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()

	// Create valid regtest Taproot Assets V2 exit addresses for Alice and
	// Bob so CheckInArkAssetSwapReadiness passes once configured.
	issuerWallet := tapsdk.NewWallet(
		issuer, tapsdk.Network("regtest"),
		tapsdk.WithAuthMailboxCourier(
			h.Harness.TapdUniverseHost(),
		),
	)
	aliceExitAddr, err := issuerWallet.NewReceiveAddress(ctx, ref)
	require.NoError(t, err)
	bobExitAddr, err := issuerWallet.NewReceiveAddress(ctx, ref)
	require.NoError(t, err)

	// Start Alice initially without defaultexitaddress to verify preflight
	// readiness fails before any swap session or funds move.
	aliceDir := t.TempDir()
	bobDir := t.TempDir()
	alice := startEmbeddedAssetDaemonAt(t, h, aliceDir, op.mailboxAddr)
	_, err = alice.client.CheckInArkAssetSwapReadiness(
		ctx, &waverpc.CheckInArkAssetSwapReadinessRequest{
			AssetRef: ref.String(),
		},
	)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	require.ErrorContains(t, err, "defaultexitaddress")

	aliceRecv0, err := alice.client.NewReceiveScript(
		ctx, &waverpc.NewReceiveScriptRequest{
			Label: "alice-leaf-0",
		},
	)
	require.NoError(t, err)
	aliceRecv1, err := alice.client.NewReceiveScript(
		ctx, &waverpc.NewReceiveScriptRequest{
			Label: "alice-leaf-1",
		},
	)
	require.NoError(t, err)
	alice.stop()

	aliceKey0 := lookupOwnedReceiveKey(
		t, alice.cfg, aliceRecv0.PkScriptHex,
	)
	aliceKey1 := lookupOwnedReceiveKey(
		t, alice.cfg, aliceRecv1.PkScriptHex,
	)

	roundFixture := buildRealAssetOORRoundFixture(
		t, h, issuer, ref, op, aliceKey0, aliceKey1,
	)
	op.installRoundFixture(roundFixture)
	seedRealAssetVTXOs(t, alice.cfg, op, roundFixture)

	// Restart Alice and start Bob with configured default exit addresses.
	alice = startEmbeddedAssetDaemonWithExitAddrAt(
		t, h, aliceDir, op.mailboxAddr, aliceExitAddr.Encoded,
	)
	bob := startEmbeddedAssetDaemonWithExitAddrAt(
		t, h, bobDir, op.mailboxAddr, bobExitAddr.Encoded,
	)

	require.Eventually(t, func() bool {
		return len(listAllVTXOs(t, alice.client)) == 2
	}, 30*time.Second, 200*time.Millisecond,
		"Alice never loaded seeded asset VTXOs")

	// Dial both real daemons through sdk/ark.DialRemote.
	aliceArk, err := sdkark.DialRemote(ctx, sdkark.RemoteConfig{
		Address:       alice.server.RPCAddr().String(),
		AllowInsecure: true,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = aliceArk.Close() })

	bobArk, err := sdkark.DialRemote(ctx, sdkark.RemoteConfig{
		Address:       bob.server.RPCAddr().String(),
		AllowInsecure: true,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = bobArk.Close() })

	// Start an in-process gRPC SwapServiceServer coordinating in-Ark asset
	// intents and relaying PublishInArkHtlc events to Bob's receiver.
	swapSrv := startSystestInArkAssetSwapServer(
		t, &chaincfg.RegressionNetParams,
	)

	aliceSwapConn := swaps.NewGRPCSwapServerConn(
		swapSrv.conn, aliceArk.SignCreditAccountAuth,
	)
	bobSwapConn := swaps.NewGRPCSwapServerConn(
		swapSrv.conn, bobArk.SignCreditAccountAuth,
	)

	aliceStore, err := swaps.NewSqliteStore(
		&swaps.SqliteStoreConfig{
			DatabaseFileName: filepath.Join(
				t.TempDir(),
				"alice-swaps.db",
			),
		}, btclog.Disabled,
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = aliceStore.Close() })

	bobStore, err := swaps.NewSqliteStore(
		&swaps.SqliteStoreConfig{
			DatabaseFileName: filepath.Join(
				t.TempDir(),
				"bob-swaps.db",
			),
		}, btclog.Disabled,
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = bobStore.Close() })

	bobPlumbingKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	bobInvGen := swaps.NewEphemeralInvoiceGenerator(
		bobPlumbingKey,
		func() (uint32, error) {
			info, err := bobArk.GetInfo(ctx)
			if err != nil {
				return 0, err
			}

			return info.BlockHeight, nil
		},
		&chaincfg.RegressionNetParams,
	)

	aliceSwaps := swaps.NewSwapClientWithStore(
		aliceSwapConn, aliceArk,
		btclog.NewSLogger(
			btclog.NewDefaultHandler(os.Stderr).SubSystem("ASWP"),
		),
		nil,
		aliceStore,
	)
	aliceSwaps.SetChainParams(&chaincfg.RegressionNetParams)

	bobSwaps := swaps.NewSwapClientWithStore(
		bobSwapConn, bobArk,
		btclog.NewSLogger(
			btclog.NewDefaultHandler(os.Stderr).SubSystem("BSWP"),
		),
		bobInvGen,
		bobStore,
	)
	bobSwaps.SetChainParams(&chaincfg.RegressionNetParams)
	bobSwaps.SetOutSwapEventReceiver(swapSrv)

	// Phase 1: Full in-Ark Taproot Asset BOLT-11 payment (550 units).
	aliceInfo, err := alice.client.GetInfo(ctx, &waverpc.GetInfoRequest{})
	require.NoError(t, err)
	swapSrv.setRefundLocktime(aliceInfo.BlockHeight + 144)

	recvSession, err := bobSwaps.StartReceiveAssetInArk(
		ctx, ref.String(), assetOORSendUnits, "systest in-ark asset "+
			"payment", time.Hour,
	)
	require.NoError(t, err)
	require.NotEmpty(t, recvSession.Invoice)

	quote, err := aliceSwaps.QuotePayInArkAsset(ctx, recvSession.Invoice)
	require.NoError(t, err)
	require.Equal(t, swaps.SettlementTypeInArk, quote.SettlementType)
	require.Equal(t, ref.String(), quote.AssetRef)
	require.Equal(t, assetOORSendUnits, quote.AssetAmount)

	paySession, err := aliceSwaps.StartPayInArkAsset(
		ctx, recvSession.Invoice, ref.String(), assetOORSendUnits,
	)
	require.NoError(t, err)

	var (
		recvResult *swaps.ReceiveResult
		recvErr    error
		payResult  *swaps.PayResult
		payErr     error
		wg         sync.WaitGroup
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		recvResult, recvErr = recvSession.Wait(ctx)
	}()
	go func() {
		defer wg.Done()
		payResult, payErr = paySession.Wait(ctx)
	}()
	wg.Wait()

	require.NoError(t, recvErr)
	require.NoError(t, payErr)
	require.NotNil(t, recvResult)
	require.NotNil(t, payResult)
	require.Equal(t, swaps.ReceiveStateCompleted, recvSession.State())
	require.Equal(t, swaps.PayStateCompleted, paySession.State())
	require.Equal(t, recvSession.Preimage, payResult.Preimage)

	// Confirm Bob materialized the claimed 550-unit asset VTXO in his
	// daemon wallet.
	require.Eventually(t, func() bool {
		for _, v := range listAllVTXOs(t, bob.client) {
			if v.Status == waverpc.VTXOStatus_VTXO_STATUS_LIVE &&
				v.AssetRef == ref.String() &&
				v.AssetAmount == assetOORSendUnits {
				return true
			}
		}

		return false
	}, 30*time.Second, 200*time.Millisecond,
		"Bob never materialized claimed 550-unit asset VTXO")

	// Phase 2: In-Ark Taproot Asset timeout refund (150 change units).
	const changeUnits = assetOORLeaf0Units + assetOORLeaf1Units -
		assetOORSendUnits
	require.Eventually(t, func() bool {
		for _, v := range listAllVTXOs(t, alice.client) {
			if v.Status == waverpc.VTXOStatus_VTXO_STATUS_LIVE &&
				v.AssetRef == ref.String() &&
				v.AssetAmount == changeUnits {
				return true
			}
		}

		return false
	}, 30*time.Second, 200*time.Millisecond,
		"Alice never materialized 150-unit asset change VTXO")

	aliceInfo, err = alice.client.GetInfo(ctx, &waverpc.GetInfoRequest{})
	require.NoError(t, err)
	refundLocktime := aliceInfo.BlockHeight + 4
	swapSrv.setRefundLocktime(refundLocktime)

	// Bob creates the invoice but intentionally stays offline (never calls
	// Wait) so Alice's funded composed asset vHTLC reaches refundLocktime.
	offlineRecv, err := bobSwaps.StartReceiveAssetInArk(
		ctx, ref.String(), changeUnits, "systest offline receiver "+
			"refund", time.Hour,
	)
	require.NoError(t, err)

	refundPaySession, err := aliceSwaps.StartPayInArkAsset(
		ctx, offlineRecv.Invoice, ref.String(), changeUnits,
	)
	require.NoError(t, err)

	refundDone := make(chan struct{})
	var (
		refundRes *swaps.PayResult
		refundErr error
	)
	go func() {
		defer close(refundDone)
		refundRes, refundErr = refundPaySession.Wait(ctx)
	}()

	// Wait until Alice has funded the vHTLC and published it, then mine
	// blocks past refundLocktime so Alice's FSM triggers the timeout
	// refund.
	require.Eventually(t, func() bool {
		return swapSrv.wasPublished(offlineRecv.PaymentHash)
	}, 30*time.Second, 200*time.Millisecond,
		"Alice never funded and published timeout refund vHTLC")

	h.Harness.GenerateAndWait(4)
	require.Eventually(t, func() bool {
		info, infoErr := alice.client.GetInfo(
			ctx, &waverpc.GetInfoRequest{},
		)

		return infoErr == nil && info.BlockHeight >= refundLocktime
	}, 30*time.Second, 200*time.Millisecond,
		"Alice never observed block height >= %d", refundLocktime)

	select {
	case <-refundDone:
	case <-ctx.Done():
		t.Fatalf("timed out waiting for Alice timeout refund: %v",
			ctx.Err())
	}

	require.ErrorIs(t, refundErr, swaps.ErrSwapRefunded)
	require.Nil(t, refundRes)
	require.Equal(t, swaps.PayStateRefunded, refundPaySession.State())

	// Confirm Alice materialized the refunded 150-unit asset VTXO.
	require.Eventually(t, func() bool {
		for _, v := range listAllVTXOs(t, alice.client) {
			if v.Status == waverpc.VTXOStatus_VTXO_STATUS_LIVE &&
				v.AssetRef == ref.String() &&
				v.AssetAmount == changeUnits {
				return true
			}
		}

		return false
	}, 30*time.Second, 200*time.Millisecond,
		"Alice never materialized refunded 150-unit asset VTXO")
}

// btcutilSatoshiPerBitcoin avoids duplicating the 1e8 funding constant.
const btcutilSatoshiPerBitcoin = 100_000_000

type systestAssetIntent struct {
	receiverKey   *btcec.PublicKey
	invoicePubKey *btcec.PublicKey
	assetTermsSig []byte
	senderKey     *btcec.PublicKey
	assetRef      string
	assetAmount   uint64
	expiry        time.Time
	vhtlcCfg      *swaprpc.VHTLCConfig
	published     bool
}

// systestInArkAssetSwapServer is a lightweight real gRPC SwapServiceServer
// used in TestInArkAssetSwapEndToEnd to exercise real protobuf serialization,
// signed asset terms verification, and PublishInArkHtlc delivery.
type systestInArkAssetSwapServer struct {
	swaprpc.UnimplementedSwapServiceServer

	chainParams *chaincfg.Params
	serverKey   *btcec.PrivateKey
	conn        *grpc.ClientConn

	mu             sync.Mutex
	refundLocktime uint32
	intents        map[lntypes.Hash]*systestAssetIntent
	publishedCh    map[lntypes.Hash]chan *swaps.IncomingVHTLCNotification
}

func startSystestInArkAssetSwapServer(t *testing.T,
	chainParams *chaincfg.Params) *systestInArkAssetSwapServer {

	t.Helper()

	serverKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	srv := &systestInArkAssetSwapServer{
		chainParams: chainParams,
		serverKey:   serverKey,
		intents:     make(map[lntypes.Hash]*systestAssetIntent),
		publishedCh: make(
			map[lntypes.Hash]chan *swaps.IncomingVHTLCNotification,
		),
	}

	grpcServer := grpc.NewServer()
	swaprpc.RegisterSwapServiceServer(grpcServer, srv)
	go func() {
		_ = grpcServer.Serve(lis)
	}()
	t.Cleanup(func() {
		grpcServer.Stop()
		_ = lis.Close()
	})

	conn, err := grpc.NewClient(
		lis.Addr().String(),
		grpc.WithTransportCredentials(
			insecure.NewCredentials(),
		),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	srv.conn = conn

	return srv
}

func (s *systestInArkAssetSwapServer) setRefundLocktime(locktime uint32) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refundLocktime = locktime
}

func (s *systestInArkAssetSwapServer) wasPublished(hash lntypes.Hash) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	intent := s.intents[hash]

	return intent != nil && intent.published
}

func (s *systestInArkAssetSwapServer) RequestChannelId(_ context.Context,
	req *swaprpc.RequestChannelIdRequest) (
	*swaprpc.RequestChannelIdResponse, error) {

	var paymentHash lntypes.Hash
	copy(paymentHash[:], req.GetPaymentHash())

	receiverKey, err := btcec.ParsePubKey(req.GetClientVhtlcPubkey())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid "+
			"receiver key: %v", err)
	}
	parsedRef, err := tapsdk.ParseAssetRef(req.GetAssetRef())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid "+
			"asset ref: %v", err)
	}
	invPubKey, err := swaprecovery.VerifyAssetTermsSignature(
		req.GetAssetTermsSignature(), nil, *s.chainParams.GenesisHash,
		paymentHash, parsedRef.String(), req.GetAssetAmount(),
		receiverKey.SerializeCompressed(),
	)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid "+
			"asset terms signature: %v", err)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	s.intents[paymentHash] = &systestAssetIntent{
		receiverKey:   receiverKey,
		invoicePubKey: invPubKey,
		assetTermsSig: bytes.Clone(req.GetAssetTermsSignature()),
		assetRef:      parsedRef.String(),
		assetAmount:   req.GetAssetAmount(),
		expiry: time.Now().Add(
			time.Duration(req.GetExpirySeconds()) * time.Second,
		),
	}
	if _, ok := s.publishedCh[paymentHash]; !ok {
		s.publishedCh[paymentHash] = make(
			chan *swaps.IncomingVHTLCNotification, 1,
		)
	}

	return &swaprpc.RequestChannelIdResponse{
		SettlementType: swaprpc.SettlementType_SETTLEMENT_TYPE_IN_ARK,
		AssetRef:       parsedRef.String(),
		AssetAmount:    req.GetAssetAmount(),
	}, nil
}

func (s *systestInArkAssetSwapServer) QuoteInSwap(_ context.Context,
	req *swaprpc.QuoteInSwapRequest) (*swaprpc.QuoteInSwapResponse, error) {

	decoded, err := zpay32.Decode(req.GetInvoice(), s.chainParams)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "decode "+
			"invoice: %v", err)
	}
	hash := lntypes.Hash(*decoded.PaymentHash)

	s.mu.Lock()
	intent := s.intents[hash]
	s.mu.Unlock()
	if intent == nil {
		return nil, status.Error(codes.NotFound, "intent not found")
	}
	if !decoded.Destination.IsEqual(intent.invoicePubKey) {
		return nil, status.Error(
			codes.InvalidArgument, "invoice destination mismatch",
		)
	}

	inArkType := swaprpc.SettlementType_SETTLEMENT_TYPE_IN_ARK

	return &swaprpc.QuoteInSwapResponse{
		PaymentHash:         hash[:],
		SettlementType:      inArkType,
		Expiry:              timestamppb.New(intent.expiry),
		AssetRef:            intent.assetRef,
		AssetAmount:         intent.assetAmount,
		ReceiverVhtlcPubkey: intent.receiverKey.SerializeCompressed(),
		AssetTermsSignature: bytes.Clone(intent.assetTermsSig),
	}, nil
}

func (s *systestInArkAssetSwapServer) CreateInSwap(_ context.Context,
	req *swaprpc.CreateInSwapRequest) (*swaprpc.CreateInSwapResponse,
	error) {

	decoded, err := zpay32.Decode(req.GetInvoice(), s.chainParams)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "decode "+
			"invoice: %v", err)
	}
	hash := lntypes.Hash(*decoded.PaymentHash)

	senderKey, err := btcec.ParsePubKey(req.GetClientVhtlcPubkey())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid "+
			"sender key: %v", err)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	intent := s.intents[hash]
	if intent == nil {
		return nil, status.Error(codes.NotFound, "intent not found")
	}
	if !decoded.Destination.IsEqual(intent.invoicePubKey) {
		return nil, status.Error(
			codes.InvalidArgument, "invoice destination mismatch",
		)
	}

	receiverBytes := intent.receiverKey.SerializeCompressed()
	inArkType := swaprpc.SettlementType_SETTLEMENT_TYPE_IN_ARK
	intent.senderKey = senderKey
	intent.vhtlcCfg = &swaprpc.VHTLCConfig{
		RefundLocktime:                       s.refundLocktime,
		UnilateralClaimDelay:                 assetOORExitDelay,
		UnilateralRefundDelay:                assetOORExitDelay + 5,
		UnilateralRefundWithoutReceiverDelay: assetOORExitDelay + 10,
		SwapserverPubkey:                     receiverBytes,
	}

	return &swaprpc.CreateInSwapResponse{
		PaymentHash:         hash[:],
		ServerPubkey:        receiverBytes,
		VhtlcConfig:         intent.vhtlcCfg,
		Expiry:              timestamppb.New(intent.expiry),
		SettlementType:      inArkType,
		AssetRef:            intent.assetRef,
		AssetAmount:         intent.assetAmount,
		AssetTermsSignature: bytes.Clone(intent.assetTermsSig),
	}, nil
}

func (s *systestInArkAssetSwapServer) PublishInArkHtlc(_ context.Context,
	req *swaprpc.PublishInArkHtlcRequest) (
	*swaprpc.PublishInArkHtlcResponse, error) {

	var hash lntypes.Hash
	copy(hash[:], req.GetPaymentHash())

	s.mu.Lock()
	intent := s.intents[hash]
	ch := s.publishedCh[hash]
	if intent == nil {
		s.mu.Unlock()

		return nil, status.Error(codes.NotFound, "intent not found")
	}
	if !intent.published {
		intent.published = true
		assetRootCopy := bytes.Clone(req.GetTaprootAssetRoot())
		event := &swaps.InArkHtlcEvent{
			PaymentHash:      hash,
			VHTLCOutpoint:    req.GetVhtlcOutpoint(),
			AmountSat:        int64(req.GetVhtlcAmountSat()),
			VHTLCAmountSat:   int64(req.GetVhtlcAmountSat()),
			SenderPubkey:     intent.senderKey,
			AssetRef:         intent.assetRef,
			AssetAmount:      intent.assetAmount,
			TaprootAssetRoot: assetRootCopy,
			VHTLCConfig: swaps.VHTLCConfig{
				RefundLocktime: intent.vhtlcCfg.RefundLocktime,
				UnilateralClaimDelay: intent.vhtlcCfg.
					UnilateralClaimDelay,
				UnilateralRefundDelay: intent.vhtlcCfg.
					UnilateralRefundDelay,
				UnilateralRefundWithoutReceiverDelay: intent.
					vhtlcCfg.
					UnilateralRefundWithoutReceiverDelay,
				SwapServerPubkey: intent.senderKey.
					SerializeCompressed(),
			},
		}
		select {
		case ch <- &swaps.IncomingVHTLCNotification{InArk: event}:
		default:
		}
	}
	s.mu.Unlock()

	return &swaprpc.PublishInArkHtlcResponse{}, nil
}

func (s *systestInArkAssetSwapServer) WaitOutSwapHtlc(ctx context.Context,
	_ lntypes.Hash, _ *btcec.PublicKey) (*swaps.OutSwapHtlcNotification,
	error) {

	<-ctx.Done()

	return nil, ctx.Err()
}

func (s *systestInArkAssetSwapServer) AckOutSwapHtlc(context.Context,
	lntypes.Hash, *btcec.PublicKey, uint64) error {

	return nil
}

func (s *systestInArkAssetSwapServer) WaitIncomingVHTLC(ctx context.Context,
	paymentHash lntypes.Hash, _ *btcec.PublicKey) (
	*swaps.IncomingVHTLCNotification, error) {

	s.mu.Lock()
	ch := s.publishedCh[paymentHash]
	s.mu.Unlock()
	if ch == nil {
		return nil, fmt.Errorf("no incoming channel for %s",
			hex.EncodeToString(paymentHash[:]))
	}

	select {
	case notif := <-ch:
		return notif, nil

	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

var (
	_ swaps.OutSwapEventReceiver       = (*systestInArkAssetSwapServer)(nil)
	_ swaps.IncomingVHTLCEventReceiver = (*systestInArkAssetSwapServer)(nil)
)
