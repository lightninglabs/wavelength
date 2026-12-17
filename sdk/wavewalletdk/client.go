package wavewalletdk

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	btcwalletrpc "github.com/btcsuite/btcwallet/rpc/walletrpc"
	"github.com/lightninglabs/wavelength/db"
	mailboxpb "github.com/lightninglabs/wavelength/mailbox/pb"
	"github.com/lightninglabs/wavelength/rpc/restclient"
	"github.com/lightninglabs/wavelength/rpc/swapclientrpc"
	"github.com/lightninglabs/wavelength/rpc/wavewalletrpc"
	"github.com/lightninglabs/wavelength/rpcauth"
	"github.com/lightninglabs/wavelength/waved"
	"github.com/lightninglabs/wavelength/waverpc"
	"google.golang.org/grpc"
)

const defaultCloseTimeout = 5 * time.Second

// ErrClientClosed rejects new direct wallet callbacks once cleanup begins.
var ErrClientClosed = errors.New("wallet client is closing or closed")

// Client is the wallet-facing SDK handle. It is safe for concurrent use.
type Client struct {
	conn   grpc.ClientConnInterface
	daemon waverpc.DaemonServiceClient
	swaps  swapclientrpc.SwapClientServiceClient
	wallet wavewalletrpc.WalletServiceClient
	btcw   btcwalletrpc.WalletServiceClient
	btcwV  btcwalletrpc.VersionServiceClient

	canWallet bool
	waitCh    <-chan error

	// waitWalletServicesReady is installed only by Start. It waits until
	// wallet-dependent actors and mailbox ingress are online, and returns
	// the first startup error before that boundary. Remote clients
	// intentionally leave it nil.
	waitWalletServicesReady func(context.Context) error

	// recoverWalletState is installed only by Start, which owns a waved
	// Server in this process. Remote clients intentionally leave it nil.
	recoverWalletState func(context.Context, uint32) (
		*waved.WalletRecoveryResult, error)

	// setNotificationSubscription is local-only and borrows the embedded
	// daemon signer without exporting mailbox key material.
	setNotificationSubscription func(context.Context,
		*mailboxpb.NotificationSubscriptionMutation) (
		*mailboxpb.NotificationSubscriptionResponse, error)

	// setSwapNotificationSubscription borrows the separately configured
	// source.
	setSwapNotificationSubscription func(context.Context,
		*mailboxpb.NotificationSubscriptionMutation) (
		*mailboxpb.NotificationSubscriptionResponse, error)

	// Feed registration borrows configured source signers and transports.
	setFeedGrant func(context.Context, *mailboxpb.FeedGrantMutation) (
		*mailboxpb.FeedGrantResponse, error)
	setSwapFeedGrant func(context.Context, *mailboxpb.FeedGrantMutation) (
		*mailboxpb.FeedGrantResponse, error)

	// Activity replay borrows the embedded canonical store. Direct
	// callbacks participate in localCalls, so Close cannot release their
	// daemon owner.
	readActivityBatch func(context.Context, int64, int64, int32) (
		db.ActivityBatch, error)
	activityCursor  func(context.Context) (int64, error)
	readVTXOAnchors func(context.Context, string) ([]waved.VTXOAnchor,
		error)
	readOORAmount func(context.Context, string, bool) (
		*int64, error)
	readOORDiagnosticPackages func(context.Context, []string) (
		map[string]db.OORDiagnosticPackage, error)
	readLightningReceipts func(context.Context,
		waved.LightningReceiptRequest) ([]waved.LightningReceipt, error)

	processNext func(context.Context, string) (
		waved.IngressStepResult, error)
	setHostForeground func(context.Context, bool) error
	runReceiptWindow  func(context.Context, waved.ReceiptWindowRequest) (
		waved.ReceiptWindowResult, error)
	cancelReceiptWindow  func(context.Context, string) error
	runMaintenanceWindow func(context.Context, string) (
		waved.ReceiptWindowResult, error)

	runWorkWindow func(context.Context, waved.WorkWindowRequest) (
		waved.ReceiptWindowResult, error)

	closeFn   func(context.Context) error
	closeOnce sync.Once
	closeErr  error
	closeDone chan struct{}

	// localMu serializes callback admission with shutdown. Direct embedded
	// callbacks bypass the private gRPC server and need their own join
	// owner.
	localMu       sync.Mutex
	localStopping bool
	//nolint:containedctx // Handle-owned callback root.
	localCtx    context.Context
	localCancel context.CancelFunc
	localCalls  sync.WaitGroup
}

// Connect returns a wavewalletdk client connected to an external daemon.
func Connect(ctx context.Context, cfg ConnectConfig) (*Client, error) {
	if cfg.Address == "" {
		return nil, fmt.Errorf("address is required")
	}

	switch cfg.Transport {
	case "", TransportGRPC:
		return connectGRPC(ctx, cfg)

	case TransportREST:
		return connectREST(ctx, cfg)

	default:
		return nil, fmt.Errorf("unknown wavewalletdk transport %q",
			cfg.Transport)
	}
}

func connectREST(ctx context.Context, cfg ConnectConfig) (*Client, error) {
	opts, err := connectRESTOptions(cfg)
	if err != nil {
		return nil, err
	}

	transport := restclient.New(cfg.Address, opts...)
	daemon := restclient.NewDaemonServiceClientFromClient(transport)
	swaps := restclient.NewSwapClientServiceClientFromClient(transport)
	wallet := restclient.NewWalletServiceClientFromClient(transport)

	if _, err := daemon.GetInfo(
		ctx, &waverpc.GetInfoRequest{},
	); err != nil {
		return nil, fmt.Errorf("wait for wallet daemon readiness: %w",
			err)
	}

	closeFn := func(context.Context) error {
		return nil
	}

	return newClientWithRPC(
		nil, daemon, swaps, wallet, true, closedWaitChan(), closeFn,
	), nil
}

// connectRESTOptions returns HTTP and macaroon options for REST transports.
func connectRESTOptions(cfg ConnectConfig) ([]restclient.Option, error) {
	httpClient := cfg.HTTPClient
	if httpClient == nil && cfg.TLSCertPath != "" {
		var err error
		httpClient, err = rpcauth.HTTPClientForCert(cfg.TLSCertPath)
		if err != nil {
			return nil, err
		}
	}

	opts := []restclient.Option{
		restclient.WithHTTPClient(httpClient),
	}

	if cfg.MacaroonPath != "" {
		macHex, err := rpcauth.HexFromFile(cfg.MacaroonPath)
		if err != nil {
			return nil, err
		}

		opts = append(
			opts, restclient.WithHeader(
				rpcauth.MacaroonMetadataKey, macHex,
			),
		)
	}

	return opts, nil
}

// Stop shuts down the embedded daemon or releases the remote transport.
func (c *Client) Stop() error {
	return c.close()
}

// Close is an alias for Stop for callers that expect io-style cleanup.
func (c *Client) Close() error {
	return c.close()
}

// Wait returns a channel that yields the embedded daemon's terminal run error.
func (c *Client) Wait() <-chan error {
	if c == nil || c.waitCh == nil {
		return closedWaitChan()
	}

	return c.waitCh
}

// GRPCConn returns the private gRPC client connection used by wavewalletdk.
func (c *Client) GRPCConn() grpc.ClientConnInterface {
	if c == nil {
		return nil
	}

	return c.conn
}

// WalletRPC returns the wallet RPC client for advanced callers.
func (c *Client) WalletRPC() wavewalletrpc.WalletServiceClient {
	if c == nil {
		return nil
	}

	return c.wallet
}

// BtcwalletRPC returns btcsuite btcwallet's native WalletService client.
func (c *Client) BtcwalletRPC() btcwalletrpc.WalletServiceClient {
	if c == nil {
		return nil
	}

	return c.btcw
}

// BtcwalletVersionRPC returns btcsuite btcwallet's VersionService client.
func (c *Client) BtcwalletVersionRPC() btcwalletrpc.VersionServiceClient {
	if c == nil {
		return nil
	}

	return c.btcwV
}

// ArkRPC returns the raw daemon RPC client for advanced callers.
func (c *Client) ArkRPC() waverpc.DaemonServiceClient {
	if c == nil {
		return nil
	}

	return c.daemon
}

// SwapRPC returns the raw daemon-owned swap RPC client for advanced callers.
func (c *Client) SwapRPC() swapclientrpc.SwapClientServiceClient {
	if c == nil {
		return nil
	}

	return c.swaps
}

// GetInfo returns the current daemon readiness snapshot.
func (c *Client) GetInfo(ctx context.Context) (*Info, error) {
	resp, err := c.daemon.GetInfo(ctx, &waverpc.GetInfoRequest{})
	if err != nil {
		return nil, fmt.Errorf("get daemon info: %w", err)
	}

	info := &Info{
		Version:         resp.GetVersion(),
		Commit:          resp.GetCommit(),
		Network:         resp.GetNetwork(),
		BlockHeight:     resp.GetBlockHeight(),
		ServerConnected: resp.GetServerConnected(),
		WalletType:      resp.GetWalletType(),
		WalletState:     WalletState(resp.GetWalletState()),
		IdentityPubKey:  resp.GetIdentityPubkey(),
	}

	if resp.ServerInfo != nil {
		serverInfo := resp.ServerInfo
		freeRefreshWindow := serverInfo.GetFreeRefreshWindowBlocks()
		info.ServerInfo = &ServerInfo{
			FreeRefreshWindowBlocks: freeRefreshWindow,
		}
	}

	return info, nil
}

// GenerateSeed prepares fresh aezeed recovery words without creating a wallet.
// Only an uninitialized self-managed wallet supports this operation. Abandoned
// words can be discarded safely; the daemon does not retain them. Back up the
// returned words before supplying them to CreateWallet.
func (c *Client) GenerateSeed(ctx context.Context, req GenerateSeedRequest) (
	*GenerateSeedResult, error) {

	seed, err := c.daemon.GenSeed(ctx, &waverpc.GenSeedRequest{
		SeedPassphrase: bytes.Clone(req.SeedPassphrase),
	})
	if err != nil {
		return nil, fmt.Errorf("generate wallet seed: %w", err)
	}

	return &GenerateSeedResult{
		Mnemonic: append([]string(nil), seed.GetMnemonic()...),
	}, nil
}

// CreateWallet creates or imports the embedded daemon wallet. When Mnemonic is
// empty, its generated words are returned only after initialization succeeds.
// Backup-first hosts should use GenerateSeed before calling this method.
func (c *Client) CreateWallet(ctx context.Context, req CreateWalletRequest) (
	*CreateWalletResult, error) {

	mnemonic := append([]string(nil), req.Mnemonic...)
	var encipheredSeed []byte

	if len(mnemonic) == 0 {
		seed, err := c.daemon.GenSeed(ctx, &waverpc.GenSeedRequest{
			SeedPassphrase: bytes.Clone(req.SeedPassphrase),
		})
		if err != nil {
			return nil, fmt.Errorf("generate wallet seed: %w", err)
		}

		mnemonic = append([]string(nil), seed.GetMnemonic()...)
		encipheredSeed = bytes.Clone(seed.GetEncipheredSeed())
	}

	initResp, err := c.daemon.InitWallet(ctx,
		&waverpc.InitWalletRequest{
			Mnemonic:       mnemonic,
			SeedPassphrase: bytes.Clone(req.SeedPassphrase),
			WalletPassword: bytes.Clone(req.WalletPassword),
			RecoverState:   req.RecoverState,
			RecoveryWindow: req.RecoveryWindow,
		},
	)
	if err != nil {
		return nil, fmt.Errorf("initialize wallet: %w", err)
	}

	return &CreateWalletResult{
		Mnemonic:       mnemonic,
		EncipheredSeed: encipheredSeed,
		IdentityPubKey: initResp.GetIdentityPubkey(),
		RecoveryRan:    initResp.GetRecoveryRan(),
		RecoveredBoardingAddresses: initResp.
			GetRecoveredBoardingAddresses(),
		RecoveredBoardingUTXOs: initResp.
			GetRecoveredBoardingUtxos(),
		RecoveredVTXOs: initResp.GetRecoveredVtxos(),
		RecoveredOORReceiveScripts: initResp.
			GetRecoveredOorReceiveScripts(),
		RecoveredOORRecipientEvents: initResp.GetRecoveredOorEvents(),
		RecoveredVHTLCs:             initResp.GetRecoveredVhtlcs(),
		RecoveredVHTLCRefunds: initResp.
			GetRecoveredVhtlcRefunds(),
		RecoveredVHTLCClaims: initResp.GetRecoveredVhtlcClaims(),
	}, nil
}

// initFromMnemonic runs the daemon InitWallet step for an already-derived
// mnemonic, returning the daemon identity pubkey. The passkey import path uses
// it; CreateWallet inlines its own InitWallet call.
func (c *Client) initFromMnemonic(ctx context.Context, mnemonic []string,
	seedPassphrase, walletPassword []byte) (string, error) {

	initResp, err := c.daemon.InitWallet(ctx,
		&waverpc.InitWalletRequest{
			Mnemonic:       mnemonic,
			SeedPassphrase: bytes.Clone(seedPassphrase),
			WalletPassword: bytes.Clone(walletPassword),
		},
	)
	if err != nil {
		return "", fmt.Errorf("initialize wallet: %w", err)
	}

	return initResp.GetIdentityPubkey(), nil
}

// UnlockWallet unlocks an existing embedded daemon wallet.
func (c *Client) UnlockWallet(ctx context.Context, req UnlockWalletRequest) (
	*UnlockWalletResult, error) {

	resp, err := c.daemon.UnlockWallet(ctx,
		&waverpc.UnlockWalletRequest{
			WalletPassword: bytes.Clone(req.WalletPassword),
		},
	)
	if err != nil {
		return nil, fmt.Errorf("unlock wallet: %w", err)
	}

	return &UnlockWalletResult{
		IdentityPubKey: resp.GetIdentityPubkey(),
	}, nil
}

// Balance returns the wallet-level balance summary.
func (c *Client) Balance(ctx context.Context) (*Balance, error) {
	if err := c.requireWalletRPC(); err != nil {
		return nil, err
	}

	resp, err := c.wallet.Balance(ctx, &wavewalletrpc.BalanceRequest{})
	if err != nil {
		return nil, fmt.Errorf("get wallet balance: %w", err)
	}

	balance := balanceFromProto(resp)

	return &balance, nil
}

// Refresh re-issues VTXOs into a new batch, resetting their expiry.
//
// This is the recovery path for a wallet that was offline through its
// refresh window: an expired VTXO holds no spendable value until it has
// been re-issued, so its balance reads zero with the funds still
// recoverable behind it. The daemon accepts expired VTXOs here as well
// as live ones.
func (c *Client) Refresh(ctx context.Context, req RefreshRequest) (
	*RefreshResult, error) {

	if err := c.requireWalletRPC(); err != nil {
		return nil, err
	}

	resp, err := c.wallet.Refresh(ctx, &wavewalletrpc.RefreshRequest{
		Outpoints: req.Outpoints,
		DryRun:    req.DryRun,
	})
	if err != nil {
		return nil, fmt.Errorf("refresh vtxos: %w", err)
	}

	result := &RefreshResult{
		QueuedOutpoints: resp.GetQueuedOutpoints(),
		DryRun:          resp.GetDryRun(),
	}
	if estimate := resp.GetFeeEstimate(); estimate != nil {
		result.FeeEstimate = &RefreshFeeEstimate{
			FreeRefreshEligible: estimate.GetFreeRefreshEligible(),
			EstimateError:       estimate.GetEstimateError(),
		}
		if estimate.EstimatedTotalFeeSat != nil {
			total := estimate.GetEstimatedTotalFeeSat()
			result.FeeEstimate.TotalFeeSat = &total
		}
	}

	return result, nil
}

// Deposit allocates a fresh tracked boarding address.
func (c *Client) Deposit(ctx context.Context, req DepositRequest) (
	*DepositResult, error) {

	if err := c.requireWalletRPC(); err != nil {
		return nil, err
	}

	resp, err := c.wallet.Deposit(ctx, &wavewalletrpc.DepositRequest{
		AmtSatHint: req.AmountSatHint,
	})
	if err != nil {
		return nil, fmt.Errorf("create wallet deposit: %w", err)
	}

	return &DepositResult{
		Address: resp.GetOnchainAddress(),
		Entry:   entryFromProto(resp.GetEntry()),
	}, nil
}

// Receive creates a Lightning invoice payable into the wallet.
func (c *Client) Receive(ctx context.Context, req ReceiveRequest) (
	*ReceiveResult, error) {

	return c.receive(ctx, req, false)
}

// ReceiveOnActiveChannel creates an invoice backed only by existing channel
// liquidity. Neither an old daemon nor an unavailable channel triggers a retry.
func (c *Client) ReceiveOnActiveChannel(ctx context.Context,
	req ReceiveRequest) (*ReceiveResult, error) {

	return c.receive(ctx, req, true)
}

// receive keeps result and receipt mapping identical for both invoice paths.
func (c *Client) receive(ctx context.Context, req ReceiveRequest,
	activeChannelOnly bool) (*ReceiveResult, error) {

	if err := c.requireWalletRPC(); err != nil {
		return nil, err
	}
	if req.AmountSat == 0 {
		return nil, fmt.Errorf("amount_sat must be positive")
	}

	recv := c.wallet.Recv
	if activeChannelOnly {
		recv = c.wallet.RecvOnActiveChannel
	}
	resp, err := recv(ctx, &wavewalletrpc.RecvRequest{
		AmtSat:    req.AmountSat,
		Memo:      req.Memo,
		RequestId: req.RequestID,
	})
	if err != nil {
		if activeChannelOnly {
			return nil, fmt.Errorf("create active-channel receive "+
				"invoice: %w", err)
		}

		return nil, fmt.Errorf("create receive invoice: %w", err)
	}

	return receiveResultFromProto(resp), nil
}

// LookupReceive returns the result of an earlier Receive made with requestID,
// including its receipt reference. It only reads, and waits for a Receive still
// running under the ID. ErrReceiveNotFound means no pending or completed
// receive exists under the ID; start any new receive under a fresh ID.
func (c *Client) LookupReceive(ctx context.Context, requestID string) (
	*ReceiveResult, error) {

	if err := c.requireWalletRPC(); err != nil {
		return nil, err
	}

	resp, err := c.wallet.LookupRecv(ctx, &wavewalletrpc.LookupRecvRequest{
		RequestId: requestID,
	})
	if err != nil {
		return nil, fmt.Errorf("look up receive: %w", err)
	}

	return receiveResultFromProto(resp), nil
}

// receiveResultFromProto converts a Recv or LookupRecv response, deriving the
// typed receipt source from the backend that admitted the receive.
func receiveResultFromProto(resp *wavewalletrpc.RecvResponse) *ReceiveResult {
	source := LightningReceiptSwap
	sourceID := resp.GetEntry().GetId()
	if creditReceive := resp.GetCreditReceive(); creditReceive != nil {
		source = LightningReceiptCredit
		sourceID = creditReceive.GetOperationId()
	}

	return &ReceiveResult{
		Invoice: resp.GetInvoice(), Entry: entryFromProto(
			resp.GetEntry(),
		),
		ReceiptReference: &LightningReceiptReference{
			Source: source,
			ID:     sourceID,
		},
	}
}

// PrepareSend validates and previews an outbound wallet payment.
func (c *Client) PrepareSend(ctx context.Context, req PrepareSendRequest) (
	*PrepareSendResult, error) {

	if err := c.requireWalletRPC(); err != nil {
		return nil, err
	}

	if req.MaxAmount {
		return c.prepareMaxSend(ctx, req)
	}

	protoReq := &wavewalletrpc.PrepareSendRequest{
		AmtSat:            req.AmountSat,
		Note:              req.Note,
		MaxFeeSat:         req.MaxFeeSat,
		SweepAll:          req.SweepAll,
		MaxCreditSat:      req.MaxCreditSat,
		MaxCreditTopupSat: req.MaxCreditTopupSat,
	}
	invoice := strings.TrimSpace(req.Invoice)
	onchainAddress := strings.TrimSpace(req.OnchainAddress)
	switch {
	case invoice != "" && onchainAddress != "":
		return nil, fmt.Errorf("set invoice or onchain_address, not " +
			"both")

	case invoice != "":
		protoReq.Destination = &wavewalletrpc.
			PrepareSendRequest_Invoice{
			Invoice: invoice,
		}

	case onchainAddress != "":
		protoReq.Destination = &wavewalletrpc.
			PrepareSendRequest_OnchainAddress{
			OnchainAddress: onchainAddress,
		}

	default:
		return nil, fmt.Errorf("invoice or onchain_address is required")
	}

	resp, err := c.wallet.PrepareSend(ctx, protoReq)
	if err != nil {
		return nil, fmt.Errorf("prepare wallet payment: %w", err)
	}

	return prepareSendResultFromProto(resp), nil
}

// SendPrepared dispatches a previously prepared outbound wallet payment.
func (c *Client) SendPrepared(ctx context.Context, req SendPreparedRequest) (
	*SendResult, error) {

	if err := c.requireWalletRPC(); err != nil {
		return nil, err
	}
	if strings.TrimSpace(req.SendIntentID) == "" {
		return nil, fmt.Errorf("send_intent_id is required")
	}

	resp, err := c.wallet.Send(ctx, &wavewalletrpc.SendRequest{
		SendIntentId: strings.TrimSpace(req.SendIntentID),
	})
	if err != nil {
		return nil, fmt.Errorf("send wallet payment: %w", err)
	}

	return &SendResult{
		Entry:           entryFromProto(resp.GetEntry()),
		ActualAmountSat: resp.GetActualAmountSat(),
	}, nil
}

// List returns the unified wallet view selected by req.View. The
// response carries exactly one of Activity, VTXOs, or Onchain
// populated; callers should switch on the returned View to pick the
// right field.
func (c *Client) List(ctx context.Context, req ListRequest) (*ListResult,
	error) {

	if err := c.requireWalletRPC(); err != nil {
		return nil, err
	}

	view := req.View
	if view == "" {
		view = ListViewActivity
	}
	protoView, err := listViewToProto(view)
	if err != nil {
		return nil, err
	}

	kinds, err := entryKindsToProto(req.Kinds)
	if err != nil {
		return nil, err
	}

	resp, err := c.wallet.List(ctx, &wavewalletrpc.ListRequest{
		View:        protoView,
		PendingOnly: req.PendingOnly,
		Kinds:       kinds,
		Limit:       req.Limit,
		Offset:      req.Offset,
		Cursor:      req.Cursor,
	})
	if err != nil {
		return nil, fmt.Errorf("list wallet entries: %w", err)
	}

	return listResultFromProto(view, resp), nil
}

// Exit requests wallet-facing exit for a single VTXO outpoint. The daemon
// queues cooperative leave by default, generating an internal destination when
// req.Destination is empty. Unilateral unroll is reachable only when
// req.ForceUnrollAck carries the daemon's exact acknowledgement string.
func (c *Client) Exit(ctx context.Context, req ExitRequest) (*ExitResult,
	error) {

	if err := c.requireWalletRPC(); err != nil {
		return nil, err
	}
	if req.Outpoint == "" {
		return nil, fmt.Errorf("outpoint is required")
	}

	dest := strings.TrimSpace(req.Destination)
	ack := strings.TrimSpace(req.ForceUnrollAck)
	if dest != "" && ack != "" {
		return nil, fmt.Errorf("destination cannot be combined with " +
			"force_unroll_ack")
	}

	sweepAddress := strings.TrimSpace(req.SweepAddress)
	if sweepAddress != "" || req.FeeRateSatPerVByte != 0 {
		// The versioned acknowledgement makes older daemons fail closed
		// rather than admitting an exit with the default destination.
		if ack != "I_KNOW_WHAT_I_AM_DOING" {
			return nil, fmt.Errorf("custom exit options require " +
				"unilateral acknowledgement")
		}
		ack += "_WITH_CUSTOM_EXIT_OPTIONS"
	}

	resp, err := c.wallet.Exit(ctx, &wavewalletrpc.ExitRequest{
		Outpoint:           req.Outpoint,
		OnchainAddress:     dest,
		ForceUnrollAck:     ack,
		SweepAddress:       sweepAddress,
		FeeRateSatPerVbyte: req.FeeRateSatPerVByte,
	})
	if err != nil {
		return nil, fmt.Errorf("exit: %w", err)
	}

	switch resp.GetMode() {
	case wavewalletrpc.ExitMode_EXIT_MODE_COOPERATIVE:
		return &ExitResult{
			Path:            ExitPathCooperative,
			Cooperative:     true,
			QueuedOutpoints: resp.GetQueuedOutpoints(),
		}, nil

	case wavewalletrpc.ExitMode_EXIT_MODE_UNILATERAL:
		return &ExitResult{
			Path:    ExitPathUnilateral,
			Created: resp.GetCreated(),
			ActorID: resp.GetActorId(),
		}, nil

	default:
		return nil, fmt.Errorf("exit: daemon returned unknown mode %v",
			resp.GetMode())
	}
}

// ExitStatus reports the current phase of an exit job for the
// specified VTXO outpoint. Found is false when no job exists for the
// outpoint; the call does not return an error in that case.
func (c *Client) ExitStatus(ctx context.Context, req ExitStatusRequest) (
	*ExitStatusResult, error) {

	if err := c.requireWalletRPC(); err != nil {
		return nil, err
	}
	if req.Outpoint == "" {
		return nil, fmt.Errorf("outpoint is required")
	}

	resp, err := c.wallet.ExitStatus(ctx, &wavewalletrpc.ExitStatusRequest{
		Outpoint: req.Outpoint,
		Detailed: req.Detailed,
	})
	if err != nil {
		return nil, fmt.Errorf("exit status: %w", err)
	}

	return exitStatusResultFromProto(resp), nil
}

// ExitSummary returns the wallet-wide portfolio of in-progress exits plus
// aggregate totals: the amount still being recovered, the estimated fees, and
// the estimated net recoverable. Completed and failed exits are omitted.
func (c *Client) ExitSummary(ctx context.Context, _ ExitSummaryRequest) (
	*ExitSummaryResult, error) {

	if err := c.requireWalletRPC(); err != nil {
		return nil, err
	}

	resp, err := c.wallet.ExitSummary(
		ctx, &wavewalletrpc.ExitSummaryRequest{},
	)
	if err != nil {
		return nil, fmt.Errorf("exit summary: %w", err)
	}

	return exitSummaryFromProto(resp), nil
}

// GetExitPlan previews whether the backing wallet is ready to start a
// unilateral exit for a slice of VTXOs.
func (c *Client) GetExitPlan(ctx context.Context, req GetExitPlanRequest) (
	*GetExitPlanResult, error) {

	if err := c.requireWalletRPC(); err != nil {
		return nil, err
	}
	if len(req.Outpoints) == 0 {
		return nil, fmt.Errorf("outpoints is required")
	}

	resp, err := c.wallet.GetExitPlan(
		ctx, &wavewalletrpc.GetExitPlanRequest{
			Outpoints:          req.Outpoints,
			ConfTarget:         req.ConfTarget,
			SweepAddress:       strings.TrimSpace(req.SweepAddress),
			FeeRateSatPerVbyte: req.FeeRateSatPerVByte,
		},
	)
	if err != nil {
		return nil, fmt.Errorf("get exit plan: %w", err)
	}

	return exitPlanFromProto(resp), nil
}

// SweepWallet previews or broadcasts a sweep of confirmed backing-wallet
// funds to the caller-supplied address.
func (c *Client) SweepWallet(ctx context.Context, req SweepWalletRequest) (
	*SweepWalletResult, error) {

	if err := c.requireWalletRPC(); err != nil {
		return nil, err
	}
	if strings.TrimSpace(req.DestinationAddress) == "" {
		return nil, fmt.Errorf("destination_address is required")
	}

	resp, err := c.wallet.SweepWallet(
		ctx, &wavewalletrpc.SweepWalletRequest{
			DestinationAddress: strings.TrimSpace(
				req.DestinationAddress,
			),
			Broadcast:          req.Broadcast,
			FeeRateSatPerVbyte: req.FeeRateSatPerVByte,
			ConfTarget:         req.ConfTarget,
		},
	)
	if err != nil {
		return nil, fmt.Errorf("sweep wallet: %w", err)
	}

	return sweepWalletFromProto(resp), nil
}

// Status returns wallet readiness, balance, and pending activity counts.
func (c *Client) Status(ctx context.Context) (*Status, error) {
	if err := c.requireWalletRPC(); err != nil {
		return nil, err
	}

	resp, err := c.wallet.Status(ctx, &wavewalletrpc.StatusRequest{})
	if err != nil {
		return nil, fmt.Errorf("get wallet status: %w", err)
	}

	return &Status{
		Ready:        resp.GetReady(),
		Unlocked:     resp.GetUnlocked(),
		Network:      resp.GetNetwork(),
		Balance:      balanceFromProto(resp.GetBalance()),
		PendingCount: resp.GetPendingCount(),
	}, nil
}

// Subscribe streams normalized wallet activity entries until ctx ends.
func (c *Client) Subscribe(ctx context.Context, req SubscribeRequest) (
	<-chan Entry, <-chan error, error) {

	if err := c.requireWalletRPC(); err != nil {
		return nil, nil, err
	}

	kinds, err := entryKindsToProto(req.Kinds)
	if err != nil {
		return nil, nil, err
	}

	stream, err := c.wallet.SubscribeWallet(
		ctx, &wavewalletrpc.SubscribeWalletRequest{
			IncludeExisting: req.IncludeExisting,
			Kinds:           kinds,
			Cursor:          req.Cursor,
		},
	)
	if err != nil {
		return nil, nil, fmt.Errorf("subscribe wallet: %w", err)
	}

	updates := make(chan Entry)
	errs := make(chan error, 1)
	go func() {
		defer close(updates)
		defer close(errs)

		for {
			resp, err := stream.Recv()
			if err != nil {
				if errors.Is(err, io.EOF) {
					return
				}

				errs <- fmt.Errorf("receive wallet update: %w",
					err)

				return
			}

			// A gap tells the consumer it fell behind the live
			// stream. Surface it as a typed terminal error carrying
			// the resume cursor: the host opens a new subscription
			// with SubscribeRequest.Cursor set to it, and the
			// replay is gap-free rather than silently dropping
			// updates.
			if gap := resp.GetGap(); gap != nil {
				errs <- &SubscribeGapError{
					Cursor: resp.GetCursor(),
					Reason: gap.GetReason(),
				}

				return
			}

			protoEntry := resp.GetEntry()
			if protoEntry == nil {
				continue
			}

			// Stamp the event-log cursor so the host can persist it
			// and resume from it on reconnect.
			entry := entryFromProto(protoEntry)
			entry.Cursor = resp.GetCursor()

			select {
			case updates <- entry:
			case <-ctx.Done():
				errs <- fmt.Errorf("wallet subscription "+
					"closed: %w", ctx.Err())

				return
			}
		}
	}()

	return updates, errs, nil
}

// requireWalletRPC fails fast when the embedded build cannot register
// wavewalletrpc before any RPC is attempted.
func (c *Client) requireWalletRPC() error {
	if c == nil || !c.canWallet {
		return ErrWalletRPCUnavailable
	}

	return nil
}

// newClient assembles all RPC clients that share one gRPC connection.
func newClient(conn grpc.ClientConnInterface, canWallet bool,
	waitCh <-chan error, closeFn func(context.Context) error) *Client {

	return newClientWithRPC(
		conn, waverpc.NewDaemonServiceClient(conn),
		swapclientrpc.NewSwapClientServiceClient(conn),
		wavewalletrpc.NewWalletServiceClient(conn), canWallet, waitCh,
		closeFn,
	)
}

func newClientWithRPC(conn grpc.ClientConnInterface,
	daemon waverpc.DaemonServiceClient,
	swaps swapclientrpc.SwapClientServiceClient,
	wallet wavewalletrpc.WalletServiceClient, canWallet bool,
	waitCh <-chan error, closeFn func(context.Context) error) *Client {

	var btcw btcwalletrpc.WalletServiceClient
	var btcwV btcwalletrpc.VersionServiceClient
	if conn != nil {
		btcw = btcwalletrpc.NewWalletServiceClient(conn)
		btcwV = btcwalletrpc.NewVersionServiceClient(conn)
	}

	return &Client{
		conn:      conn,
		daemon:    daemon,
		swaps:     swaps,
		wallet:    wallet,
		btcw:      btcw,
		btcwV:     btcwV,
		canWallet: canWallet,
		waitCh:    waitCh,
		closeFn:   closeFn,
	}
}

// close retains the historical five-second caller wait. A timeout leaves
// cleanup owned by this handle; callers may re-wait with CloseContext.
func (c *Client) close() error {
	ctx, cancel := context.WithTimeout(
		context.Background(), defaultCloseTimeout,
	)
	defer cancel()

	return c.CloseContext(ctx)
}

// CloseContext starts cleanup once and waits for actual completion or ctx.
// Expiring ctx stops only this wait. It never abandons cleanup or caches a
// timeout as the terminal result. Retain the handle and re-wait before opening
// another daemon on the same directory. Completion means the embedded Run
// returned; it does not certify that every daemon subsystem is suspend-safe.
//
//nolint:contextcheck // Cleanup belongs to the handle, not this waiter.
func (c *Client) CloseContext(ctx context.Context) error {
	if c == nil {
		return nil
	}
	c.closeOnce.Do(func() {
		c.localMu.Lock()
		c.localStopping = true
		if c.localCancel != nil {
			c.localCancel()
		}
		c.closeDone = make(chan struct{})
		c.localMu.Unlock()

		// The handle owns cleanup until it returns. A caller's short
		// wait must never allow an in-process callback to race closed
		// wallet resources.
		go func() {
			c.localCalls.Wait()
			if c.closeFn != nil {
				c.closeErr = c.closeFn(context.Background())
			}
			close(c.closeDone)
		}()
	})
	select {
	case <-c.closeDone:
		return c.closeErr

	default:
	}
	select {
	case <-c.closeDone:
		return c.closeErr

	case <-ctx.Done():
		return ctx.Err()
	}
}

// beginLocalCall admits one direct embedded callback before shutdown closes
// admission. Its context is cancelled by either the caller or this handle.
// release must follow the callback's final resource access, even on failure.
func (c *Client) beginLocalCall(ctx context.Context) (context.Context, func(),
	error) {

	c.localMu.Lock()
	defer c.localMu.Unlock()
	if c.localStopping {
		return nil, nil, ErrClientClosed
	}
	if c.localCtx == nil {
		// This root belongs to the handle, not the first caller that
		// uses it.
		c.localCtx, c.localCancel = context.WithCancel(
			context.Background(),
		)
	}
	callCtx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(c.localCtx, cancel)
	c.localCalls.Add(1)

	return callCtx, func() {
		stop()
		cancel()
		c.localCalls.Done()
	}, nil
}
