package waved

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/psbt/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/btcsuite/btclog/v2"
	btcwalletpkg "github.com/btcsuite/btcwallet/wallet"
	"github.com/btcsuite/btcwallet/wtxmgr"
	"github.com/lightninglabs/lndclient"
	tapsdk "github.com/lightninglabs/tap-sdk"
	"github.com/lightninglabs/tap-sdk/embedded"
	"github.com/lightninglabs/wavelength/arkchannel/unrollbridge"
	"github.com/lightninglabs/wavelength/arkrpc"
	"github.com/lightninglabs/wavelength/baselib/actor"
	"github.com/lightninglabs/wavelength/btcwbackend"
	"github.com/lightninglabs/wavelength/build"
	"github.com/lightninglabs/wavelength/chainbackends"
	"github.com/lightninglabs/wavelength/chainbackends/lndsubmitter"
	"github.com/lightninglabs/wavelength/chainfees"
	"github.com/lightninglabs/wavelength/chainsource"
	"github.com/lightninglabs/wavelength/credit"
	"github.com/lightninglabs/wavelength/db"
	"github.com/lightninglabs/wavelength/db/actordelivery"
	"github.com/lightninglabs/wavelength/fraud"
	"github.com/lightninglabs/wavelength/indexer"
	"github.com/lightninglabs/wavelength/ledger"
	"github.com/lightninglabs/wavelength/lib/actormsg"
	"github.com/lightninglabs/wavelength/lib/recovery"
	"github.com/lightninglabs/wavelength/lib/types"
	"github.com/lightninglabs/wavelength/lndbackend"
	"github.com/lightninglabs/wavelength/lnruntime"
	"github.com/lightninglabs/wavelength/lwwallet"
	mailboxpb "github.com/lightninglabs/wavelength/mailbox/pb"
	mailboxrpc "github.com/lightninglabs/wavelength/mailbox/rpc"
	"github.com/lightninglabs/wavelength/metrics"
	"github.com/lightninglabs/wavelength/oor"
	"github.com/lightninglabs/wavelength/proofkeys"
	"github.com/lightninglabs/wavelength/round"
	"github.com/lightninglabs/wavelength/rpc/arkchannelrpc"
	"github.com/lightninglabs/wavelength/rpc/oorpb"
	"github.com/lightninglabs/wavelength/rpc/roundpb"
	"github.com/lightninglabs/wavelength/rpcauth"
	"github.com/lightninglabs/wavelength/serverconn"
	"github.com/lightninglabs/wavelength/timeout"
	"github.com/lightninglabs/wavelength/txconfirm"
	"github.com/lightninglabs/wavelength/unroll"
	"github.com/lightninglabs/wavelength/vhtlcrecovery/coordinator"
	"github.com/lightninglabs/wavelength/vhtlcrecovery/unrollpolicy"
	"github.com/lightninglabs/wavelength/vtxo"
	"github.com/lightninglabs/wavelength/wallet"
	"github.com/lightninglabs/wavelength/walletcore"
	"github.com/lightninglabs/wavelength/waverpc"
	lndbuild "github.com/lightningnetwork/lnd/build"
	"github.com/lightningnetwork/lnd/clock"
	fn "github.com/lightningnetwork/lnd/fn/v2"
	"github.com/lightningnetwork/lnd/input"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/lightningnetwork/lnd/lnrpc"
	"github.com/lightningnetwork/lnd/lnrpc/signrpc"
	"github.com/lightningnetwork/lnd/lnrpc/walletrpc"
	"github.com/lightningnetwork/lnd/lnwallet"
	"github.com/lightningnetwork/lnd/lnwallet/chainfee"
	"github.com/lightningnetwork/lnd/signal"
	"google.golang.org/grpc"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
)

// WalletState represents the lifecycle state of the wallet subsystem.
// In self-managed wallet modes, the daemon transitions through these
// states during startup as seed material is discovered, decrypted, and
// made safe for wallet RPCs. The underlying type is int32 so it can be
// stored in an atomic.Int32 for lock-free concurrent access.
type WalletState int32

const (
	// WalletStateNone indicates no wallet has been created yet.
	// The daemon accepts GenSeed and InitWallet RPCs in this state.
	WalletStateNone WalletState = iota

	// WalletStateLocked indicates a wallet database exists but the
	// wallet has not been unlocked. The daemon accepts UnlockWallet
	// RPCs in this state.
	WalletStateLocked

	// WalletStateUnlocking indicates one InitWallet or UnlockWallet
	// RPC has claimed the wallet and is creating or opening the
	// wallet database. This state is internal and reports as LOCKED
	// on the public GetInfo surface.
	WalletStateUnlocking

	// WalletStateSyncing indicates the wallet seed has been decrypted
	// and the wallet backend has started, but the backing chain source
	// has not caught up enough for wallet RPCs to be safe.
	WalletStateSyncing

	// WalletStateReady indicates the wallet is initialized and
	// operational. All wallet RPCs (GetBalance, NewAddress, etc.)
	// are available.
	WalletStateReady
)

// String returns a stable name for logging and RPC precondition errors.
func (s WalletState) String() string {
	switch s {
	case WalletStateNone:
		return "none"

	case WalletStateLocked:
		return "locked"

	case WalletStateUnlocking:
		return "unlocking"

	case WalletStateSyncing:
		return "syncing"

	case WalletStateReady:
		return "ready"

	default:
		return "unknown"
	}
}

const (
	// arkServiceName is the protobuf service name for ArkService
	// events pushed by the server indexer.
	arkServiceName = "arkrpc.ArkService"

	// indexerProofServerID is the operator identifier currently used by
	// the daemon indexer service when verifying taproot proof messages.
	//
	// This is intentionally decoupled from mailbox transport IDs:
	// remote mailbox IDs can be per-client routing endpoints (for
	// auto-registration), while proof server ID is a logical operator
	// identity shared by all clients.
	indexerProofServerID = "lumosd"

	// MethodIncomingOOR is the routing method name for incoming
	// OOR transfer notifications pushed by the server indexer.
	MethodIncomingOOR = "IncomingOOR"

	// MethodIncomingVTXO is the routing method name for incoming
	// VTXO lifecycle events pushed by the server indexer.
	MethodIncomingVTXO = "IncomingVTXO"
)

// Main is the true entry point for the daemon. It is called after CLI flag
// parsing, config validation, and signal interception are complete.
func Main(cfg *Config, interceptor signal.Interceptor) error {
	srv, err := NewServer(cfg)
	if err != nil {
		return err
	}

	return srv.RunUntilShutdown(interceptor)
}

// Server is the top-level daemon orchestrator. It owns the wallet
// backend (lnd or lwwallet), the mailbox transport runtime, the
// indexer client, and the daemon's own gRPC server.
type Server struct {
	cfg *Config
	clk clock.Clock

	logManager *lndbuild.SubLoggerManager
	loggers    SubLoggers
	log        btclog.Logger

	db            *db.SqliteStore
	deliveryStore actor.DeliveryStore
	vtxoStore     *db.VTXOPersistenceStore
	activityStore *db.ActivityPersistenceStore
	roundStore    *db.RoundPersistenceStore
	ueStore       *db.UnilateralExitPersistenceStore

	// oorSessionStore exposes the OOR session-registry control-plane rows
	// for direct RPC reads (idempotency pre-flight); the OOR registry
	// actor owns all writes.
	oorSessionStore oor.SessionRegistryStore

	// oorTerminalWaiters holds only active RPC registrations. Durable
	// status remains authoritative across restart or missed notifications.
	oorTerminalWaiters oorTerminalWaiters

	// metricsSrv is the optional Prometheus metrics HTTP server. It is
	// nil until startMetricsServer runs and stays effectively disabled
	// (no listener) unless Metrics.ListenAddr is set.
	metricsSrv *metrics.Server

	// metricsSink is the fire-and-forget reference to the metrics actor
	// for event-driven lifecycle counters. It is None unless the metrics
	// server is enabled, so emission sites skip cleanly when metrics are
	// off.
	metricsSink fn.Option[metrics.Sink]

	// lnd holds the lndclient connection when wallet.type is "lnd".
	// It is None in lwwallet mode.
	lnd fn.Option[*lndclient.GrpcLndServices]

	// assetVTXOVerifier verifies asset VTXOs through the configured asset
	// backend. It is nil when assets are disabled.
	assetVTXOVerifier round.AssetVTXOVerifier

	// assetClient is the asset backend, nil when assets are disabled.
	assetClient tapsdk.Client

	// embeddedAssets is the asset engine, nil when assets are disabled.
	embeddedAssets *embedded.Client

	// assetAddresses is set when the asset engine creates Taproot Asset
	// addresses and receives at them.
	assetAddresses bool

	// assetSender pays Taproot Asset addresses from the asset engine,
	// with the daemon wallet paying for the anchor transactions. It is nil
	// unless the engine has a send configuration.
	assetSender assetSender

	// assetClaimer claims asset deposits and asset VTXOs back to the
	// asset wallet of the asset backend, nil when assets are disabled.
	assetClaimer assetClaimer

	// assetDeposits funds asset deposits, nil when assets are disabled.
	assetDeposits *assetDepositService

	// assetClaimSubscriber receives txconfirm notifications for asset
	// deposit claims.
	assetClaimSubscriber claimNotifications

	// lwWallet holds the lightweight wallet instance when
	// wallet.type is "lwwallet". It is None in lnd mode.
	lwWallet fn.Option[*lwwallet.Wallet]

	// btcwWallet holds the neutrino-backed wallet instance when
	// wallet.type is "btcwallet". It is None in other modes.
	btcwWallet fn.Option[*btcwbackend.Wallet]

	// neutrinoSvc holds the pre-started neutrino chain service
	// when wallet.type is "btcwallet". Started early in daemon
	// startup (before seed is available) so P2P peer connection
	// and header sync can proceed in parallel. Reused by
	// startBtcwallet when the wallet is finally unlocked.
	neutrinoSvc fn.Option[*btcwbackend.NeutrinoService]

	// runCtx is the context that spans the server's entire Run
	// lifecycle. It is set at the start of run() and cancelled
	// when the daemon shuts down. Background goroutines that
	// must outlive RPC handlers but not the daemon should
	// select on runCtx.Done().
	runCtx context.Context //nolint:containedctx

	// fatalCancel cancels runCtx with a cause when a subsystem reports an
	// unrecoverable failure. run() returns that cause so the process exits
	// non-zero and the orchestrator restarts it with fresh state. It is set
	// once at the start of run() before any subsystem starts.
	fatalCancel context.CancelCauseFunc

	// walletState tracks the lifecycle state of the wallet
	// subsystem. In lnd mode this is always WalletStateReady
	// after successful lnd connection. In lwwallet mode it
	// transitions through None → Locked → Ready. Stored as
	// atomic.Int32 for lock-free concurrent access from gRPC
	// handler goroutines and the startup goroutine. State
	// transitions use CompareAndSwap to prevent TOCTOU races.
	walletState atomic.Int32

	// walletReadyOnce ensures the walletReady channel is closed
	// exactly once, preventing a double-close panic if
	// markWalletReady is called concurrently.
	walletReadyOnce sync.Once

	// walletReady is closed when the wallet subsystem has been
	// fully initialized and is ready to service requests. RPC
	// handlers that require wallet access select on this channel.
	walletReady chan struct{}

	// walletServicesReady is resolved after wallet-dependent actors and
	// mailbox routing are initialized (host-driven intake may be paused).
	// The first result is sticky: failures
	// before that boundary are published to waiters, while later startup
	// failures cannot replace a successful result.
	walletServicesReady     chan struct{}
	walletServicesReadyErr  error
	walletServicesReadyOnce sync.Once

	// onlineStartup gates policy-sensitive intent replay after host
	// ingress.
	onlineStartup walletOnlineStartup

	// daemonReady is closed when all startup steps have
	// completed: wallet initialized, mailbox routing and local hooks
	// started. Host-driven intake still waits for an explicit foreground
	// call, including authenticated policy refresh and intent replay. Test
	// harnesses should wait on this before issuing RPCs that
	// require the full stack.
	daemonReady     chan struct{}
	daemonReadyOnce sync.Once

	// actorProbes are published by closing daemonReady after actor startup.
	actorProbes []actorProbe

	// chainParams identifies the active Bitcoin network. In lnd
	// mode this is populated from the lnd connection; in lwwallet
	// mode it is derived from the config's network string.
	chainParams *chaincfg.Params

	// clientKeyDescMu guards clientKeyDesc. GetInfo is callable while
	// wallet startup derives the descriptor, so status reads and startup
	// publication must synchronize even though all later consumers run
	// after bootstrap.
	clientKeyDescMu sync.RWMutex

	// clientKeyDesc is the client's identity key descriptor, derived during
	// wallet initialization.
	clientKeyDesc keychain.KeyDescriptor

	// localMailboxID caches the pubkey-derived mailbox ID for
	// this client, avoiding repeated hex encoding of the
	// identity key.
	localMailboxID string

	// remoteMailboxID is the operator's operator:client mailbox, the only
	// destination for answers to inbound requests.
	remoteMailboxID string

	// authSigHex caches the hex-encoded Schnorr auth signature
	// so response envelopes can include it without re-computing.
	authSigHex string

	// mailboxAuthSigsMu guards mailboxAuthSigs.
	mailboxAuthSigsMu sync.Mutex

	// mailboxAuthSigs memoizes the mailbox auth signature per
	// recipient mailbox ID. The signed digest covers the identity
	// key and the recipient and nothing else, so one signature
	// stays valid for the life of the key; signing per RPC would
	// put a wallet round-trip in front of every Pull on a
	// long-poll loop.
	mailboxAuthSigs map[string]*schnorr.Signature

	// tlsLeafSPKI is the DER-encoded SubjectPublicKeyInfo of the
	// P-256 client TLS leaf certificate this daemon dialed with.
	// It is captured during dialServer and used to compute the
	// secp256k1 → TLS-leaf binding signature that the server
	// verifies against the leaf it observes on the connection
	// (issue #448). Empty when TLS is disabled (Server.Insecure).
	tlsLeafSPKI []byte

	// tlsBindSigHex caches the hex-encoded Schnorr signature
	// binding the client's secp256k1 identity to its TLS leaf
	// SPKI, so direct (non-connector) response envelope sends
	// can attach the binding header without re-signing.
	tlsBindSigHex string

	// runtime is published by bootstrap under operatorConnMu. Goroutines
	// other than bootstrap read it through loadRuntime.
	runtime *serverconn.Runtime
	ark     *arkrpc.ArkServiceMailboxClient
	indexer *indexer.Client

	outboxPublisher *actor.OutboxPublisher

	// proofKeyBackend derives wallet-managed keys and produces proof
	// signers for daemon-owned receive scripts and indexer identity.
	proofKeyBackend proofkeys.Backend

	// operatorTerms caches the operator policy fetched during daemon
	// bootstrap so local RPC callers can inspect the current server
	// terms. It is stored atomically because startup writes race with
	// concurrent GetInfo RPC reads.
	operatorTerms atomic.Pointer[types.OperatorTerms]

	// operatorTermsUpdateMu serializes the authenticated terms refresh
	// with direct operator-key refreshes. Readers continue to use the
	// atomic snapshot above without taking this lock.
	operatorTermsUpdateMu sync.Mutex

	// hasPersonalizedLimits records whether the authenticated terms differ
	// from the anonymous policy. Direct GetInfo responses may replace
	// global limits, but must not overwrite policy resolved for this
	// identity.
	hasPersonalizedLimits atomic.Bool

	// arkProtocolVersion is the Ark protocol version negotiated during
	// bootstrap and bound to the mailbox runtime for its lifetime. Later
	// refresh-only GetInfo calls pin this version and never change it; a
	// fresh negotiation only happens on a daemon restart. It is zero until
	// negotiation completes, and atomic because RPCs can read it while
	// startup is still publishing it.
	arkProtocolVersion atomic.Uint32

	// serverConnected reports whether mailbox ingress is currently
	// running against the Ark operator. It flips true once ingress
	// starts successfully and flips false again during shutdown.
	serverConnected atomic.Bool

	actorSystem  *actor.ActorSystem
	chainBackend chainsource.ChainBackend

	// expiryAuthenticator is published with the chain-source actor and
	// reused by every new-VTXO acceptance path. Existing persisted VTXOs
	// are intentionally left unchanged.
	expiryAuthenticator oor.IncomingExpiryAuthenticator
	walletRef           fn.Option[actor.ActorRef[
		wallet.WalletMsg, wallet.WalletResp,
	]]
	// durableRoundActor owns the opt-in persistent round consumer
	// lifecycle.
	durableRoundActor *round.DurableRoundClientActor

	incomingVTXOActor *actor.DurableActor[
		*vtxo.IncomingVTXOMsg, vtxo.IncomingVTXOResp,
	]
	oorRegistry              *oor.OORRegistryActor
	creditRegistry           *credit.Registry
	vhtlcRecoveryStore       *db.VHTLCRecoveryStoreDB
	arkChannelStore          *db.ArkChannelStoreDB
	arkChannelMu             sync.RWMutex
	arkChannelController     ArkChannelController
	arkChannelMailboxRuntime *serverconn.Runtime
	arkChannelPeerIngress    *lnruntime.PeerMessageIngress
	arkChannelStartupWg      sync.WaitGroup
	arkChannelStart          func()
	arkChannelReady          chan struct{}
	arkChannelDone           <-chan struct{}
	arkChannelRecoveryNeeded bool
	vhtlcRecovery            *coordinator.Service
	vhtlcRecoveryTarget      *vhtlcRecoveryTargetMaterializer
	vhtlcPreimages           *unrollpolicy.PreimageResolverRegistry

	// ledgerStore exposes the client-side ledger DB adapter for
	// read-only RPC handlers (GetFeeHistory). Writes go through
	// the ledger actor; this field is for queries only.
	ledgerStore *db.LedgerStoreDB

	// ledgerActor is the durable client-side accounting actor. It is
	// retained so the daemon can stop it during shutdown; the durable
	// mailbox is the registered delivery path (producers Tell its ref via
	// the ledger service key), so unlike the receptionist registration it
	// is not managed by the actor system's stoppable set.
	ledgerActor *ledger.LedgerActor

	// boardingSweepStore exposes the boarding-sweep DB adapter for
	// read-only RPC handlers (ListBoardingSweeps). All mutating writes
	// happen inside the wallet actor; this field is for pure CRUD reads
	// so the RPC layer does not need to take an actor mailbox hop.
	boardingSweepStore *db.BoardingWalletStore

	// vtxoMgrRef is the VTXO manager actor ref used by the RPC
	// layer to route manual unroll through the VTXO lifecycle.
	vtxoMgrRef fn.Option[actor.ActorRef[
		vtxo.ManagerMsg, vtxo.ManagerResp,
	]]

	// proofAssembler is the local recovery-proof assembler shared with
	// the unroll registry. Stashed on the Server so harness-only
	// accessors (see GetVTXOLineageTx) can build the same proof DAG
	// the registry would build, without re-deriving the wiring. The
	// field is typed as harnessProofAssembler — a narrow interface
	// that exposes ONLY the terminal-tolerant entry point.
	proofAssembler harnessProofAssembler

	// channelFundingProofs uses the registry's production capability.
	// Unlike the harness accessor, it rejects terminal wallet inputs.
	channelFundingProofs unroll.ProofAssembler

	// unrollRegistryRef is the actor ref for the unilateral-exit registry.
	// Set during daemon initialization when the unroll subsystem is wired.
	unrollRegistryRef fn.Option[actor.ActorRef[
		unroll.RegistryMsg, unroll.RegistryResp,
	]]
	unrollRegistry *unroll.UnrollRegistryActor

	// fraudWatcherRef is the passive recipient-fraud watcher. It arms
	// ancestry spend watches for received OOR VTXOs and starts unroll jobs
	// only after a watched ancestor materializes.
	fraudWatcherRef fn.Option[actor.ActorRef[fraud.Msg, fraud.Resp]]
	fraudWatcher    *fraud.WatcherActor

	// lazyChainResolver is the forwarding ref that connects the
	// VTXO manager's critical-expiry path to the unroll manager.
	// Created before the VTXO manager so actors can reference it
	// immediately, then wired to the real target once the unroll
	// subsystem is initialized.
	lazyChainResolver *vtxo.LazyChainResolver

	// serverConn is assigned once during bootstrap, before publishing
	// serverConnected=true. Concurrent status readers must observe that
	// publication before reading this field. Shutdown closes the connection
	// without replacing it.
	serverConn        *grpc.ClientConn
	arkClient         arkrpc.ArkServiceClient
	mailboxClient     mailboxpb.MailboxServiceClient
	serverConnCleanup func() error

	// operatorConnMu guards bootstrap's writes of serverConn, arkClient
	// and runtime against RPCs and shutdown, which can read them while
	// bootstrap is still running.
	operatorConnMu sync.RWMutex

	// swapNotificationMu protects the source callback published by the
	// optional swap subserver. Registration is independent of mailbox
	// ingress readiness.
	swapNotificationMu        sync.RWMutex
	swapNotificationRegistrar NotificationRegistrar

	// swapFeedRegistrar delegates observation to a subscriber mailbox key.
	// swapNotificationMu owns both configured source callbacks.
	swapFeedRegistrar FeedGrantRegistrar

	// lightningReceiptMu owns the optional local wallet-layer adapter.
	lightningReceiptMu     sync.RWMutex
	lightningReceiptLookup LightningReceiptLookup
	lightningReceiptResume func(context.Context,
		LightningReceiptReference) error

	// hostControllerMu publishes the one ingress mode owner after
	// bootstrap.
	hostControllerMu sync.Mutex
	hostController   *receiptWindowController

	rpcAddrMu   sync.RWMutex
	rpcAddr     net.Addr
	gatewayAddr net.Addr

	grpcServer *grpc.Server
	gateway    *gatewayServer
	rpcServer  *RPCServer
	mailboxMux *mailboxrpc.ServeMux

	forfeitSignatures *forfeitSignatureBroker
}

// NewServer allocates a Server from a validated Config. The server is inert
// until RunUntilShutdown is called. The wallet and wallet-services readiness
// signals and recovery preimage registry are initialized here so RPC handlers
// and embedded clients can use them immediately.
func NewServer(cfg *Config) (*Server, error) {
	return &Server{
		cfg:                 cfg,
		clk:                 clock.NewDefaultClock(),
		walletReady:         make(chan struct{}),
		walletServicesReady: make(chan struct{}),
		daemonReady:         make(chan struct{}),
		vhtlcPreimages:      &unrollpolicy.PreimageResolverRegistry{},
		forfeitSignatures:   newForfeitSignatureBroker(),
	}, nil
}

// subLogger returns the configured subsystem logger, or a disabled logger
// when logging has not been initialized or the requested tag is unknown.
func (s *Server) subLogger(tag string) btclog.Logger {
	if s.loggers == nil {
		return btclog.Disabled
	}

	logger, ok := s.loggers[tag]
	if !ok || logger == nil {
		return btclog.Disabled
	}

	return logger
}

// isWalletReady returns true if the wallet subsystem has been fully
// initialized. This is a non-blocking check.
func (s *Server) isWalletReady() bool {
	select {
	case <-s.walletReady:
		return true

	default:
		return false
	}
}

// WalletLifecycleState returns the current wallet lifecycle state. Used
// by RPC handlers that need to distinguish locked from not-yet-created
// for tri-state UI surfaces (vs the binary isWalletReady predicate).
func (s *Server) WalletLifecycleState() WalletState {
	return WalletState(s.walletState.Load())
}

// WalletType returns the configured wallet backend type string.
func (s *Server) WalletType() string {
	return s.cfg.Wallet.Type
}

// loadClientKeyDesc returns the identity descriptor most recently published
// by wallet startup. The returned descriptor is a value copy whose public-key
// pointer is immutable.
func (s *Server) loadClientKeyDesc() keychain.KeyDescriptor {
	s.clientKeyDescMu.RLock()
	defer s.clientKeyDescMu.RUnlock()

	return s.clientKeyDesc
}

// storeClientKeyDesc publishes the stable identity descriptor derived during
// wallet startup so pre-ready status requests cannot race its initialization.
func (s *Server) storeClientKeyDesc(desc keychain.KeyDescriptor) {
	s.clientKeyDescMu.Lock()
	defer s.clientKeyDescMu.Unlock()

	s.clientKeyDesc = desc
}

// markWalletReady atomically stores WalletStateReady and closes the
// walletReady channel, signaling to all waiting RPC handlers that the
// wallet is operational. The channel close is guarded by sync.Once to
// prevent a double-close panic if this method is called concurrently.
func (s *Server) markWalletReady() {
	s.walletState.Store(int32(WalletStateReady))

	s.walletReadyOnce.Do(func() {
		close(s.walletReady)
	})
}

// markWalletServicesReady publishes the first wallet-services startup result.
// A nil error means wallet-dependent actors and mailbox ingress are online.
// Once that boundary is crossed, authenticated terms refreshes and wallet-ready
// hooks cannot replace success with their later errors.
func (s *Server) markWalletServicesReady(err error) {
	s.walletServicesReadyOnce.Do(func() {
		s.walletServicesReadyErr = err
		close(s.walletServicesReady)
	})
}

// markWalletServicesStopped resolves an unfinished readiness wait when the
// daemon run loop exits before wallet-dependent services come online. A prior
// readiness result remains sticky and cannot be replaced during shutdown.
func (s *Server) markWalletServicesStopped(runErr, contextErr error) {
	if runErr == nil {
		runErr = contextErr
	}
	if runErr == nil {
		runErr = errors.New("daemon stopped")
	}

	s.markWalletServicesReady(
		fmt.Errorf("daemon exited before wallet services were "+
			"ready: %w", runErr),
	)
}

// WaitForWalletServicesReady waits until wallet-dependent actors and mailbox
// ingress are online, or returns the first error encountered before that
// boundary. It intentionally does not wait for authenticated terms refreshes,
// pending-intent replay, or wallet-ready hooks.
func (s *Server) WaitForWalletServicesReady(ctx context.Context) error {
	if s == nil || s.walletServicesReady == nil {
		return errors.New("wallet services readiness signal " +
			"unavailable")
	}

	select {
	case <-s.walletServicesReady:
		return s.walletServicesReadyErr

	case <-ctx.Done():
		// Prefer a result published concurrently with cancellation so a
		// completed startup is not reported as cancelled.
		select {
		case <-s.walletServicesReady:
			return s.walletServicesReadyErr

		default:
			return ctx.Err()
		}
	}
}

// markDaemonReady closes the daemonReady channel, signaling that all
// startup steps (wallet + mailbox + actors) have completed.
func (s *Server) markDaemonReady() {
	s.daemonReadyOnce.Do(func() {
		close(s.daemonReady)
	})
}

// DaemonReady returns a channel that is closed when the daemon has
// fully started: wallet initialized, mailbox connected, and all
// actors registered. Test harnesses should wait on this before
// issuing RPCs that require the full stack.
func (s *Server) DaemonReady() <-chan struct{} {
	return s.daemonReady
}

// GetStoredVTXO returns the persisted VTXO descriptor for the given
// outpoint. This method exists for test harnesses only; it lets
// server-side integration tests inspect locally stored partial-unroll
// state without reaching into internal daemon fields.
func (s *Server) GetStoredVTXO(ctx context.Context, outpoint wire.OutPoint) (
	*vtxo.Descriptor, error) {

	if s.vtxoStore == nil {
		return nil, fmt.Errorf("client daemon VTXO store not " +
			"initialized")
	}

	return s.vtxoStore.GetVTXO(ctx, outpoint)
}

// harnessProofAssembler is the narrow capability the daemon stashes
// for harness-only lineage walks. It exposes only the
// terminal-tolerant entry point so production paths cannot
// accidentally call it through this field — production proof
// assembly flows through the unroll registry's own ProofAssembler
// reference, which uses EnsureProof and keeps the terminal-status
// guard in force.
type harnessProofAssembler interface {
	// EnsureProofForHarness builds a recovery proof for target even
	// if the underlying VTXO has transitioned to a terminal status.
	// Test-harness only.
	EnsureProofForHarness(ctx context.Context,
		target wire.OutPoint) (*recovery.Proof, error)
}

// VTXOLineageEntry is one parent transaction in a VTXO's recovery
// lineage, returned by GetVTXOLineageTx. Each entry exposes the tx
// that creates the queried outpoint plus the input outpoints of that
// tx so callers can recursively walk up to the on-chain batch root.
//
// This type is a TEST-HARNESS surface. It exists so integration tests
// can grab raw lineage tx bytes and force-broadcast them to provoke
// server-side fraud-response paths (e.g. a previous owner attempting
// to unroll a forfeited VTXO). Production code MUST NOT depend on it.
type VTXOLineageEntry struct {
	// Outpoint is the outpoint that was queried.
	Outpoint wire.OutPoint

	// Tx is the recovery transaction whose txid equals Outpoint.Hash —
	// i.e. the tx that creates Outpoint. Nil when OnChainRoot is true.
	Tx *wire.MsgTx

	// Kind classifies Tx (tree branch / tree leaf / checkpoint / ark)
	// for caller convenience. Zero value when Tx is nil.
	Kind recovery.NodeKind

	// ParentOutpoints lists the input outpoints of Tx in input order.
	// Callers can recursively call GetVTXOLineageTx with each to walk
	// further up the lineage. Empty when Tx is nil.
	ParentOutpoints []wire.OutPoint

	// OnChainRoot reports that Outpoint refers to an output of a tx
	// that anchors the recovery DAG and is already on chain (the
	// batch tx). When true, no recovery broadcast is needed for this
	// outpoint — it is the lineage root.
	OnChainRoot bool
}

// GetVTXOLineageTx returns the recovery transaction that creates
// queryOutpoint within the recovery lineage of vtxoOutpoint, plus the
// outpoints of that tx's parents so callers can recursively walk
// toward the on-chain batch root.
//
// Recursion contract: the caller starts by calling with
// (vtxo, vtxo). The returned entry's Tx is the ark tx (or VTX leaf,
// for round-born VTXOs) that creates the VTXO output, and
// ParentOutpoints lists the inputs of that tx. The caller then calls
// again with (vtxo, parent) for each parent outpoint to fetch the
// next tx up. When an outpoint's parent is the on-chain batch tx,
// OnChainRoot is true and Tx is nil — broadcast stops there.
//
// Terminal targets are supported: this routes through the assembler's
// terminal-tolerant entry point, so a VTXO that has already been
// spent or forfeited still has its historical lineage walkable. That
// is the whole reason the harness path exists — fraud-response itests
// need to drive a previous owner unilaterally broadcasting a VTXO
// they no longer own.
//
// This method is a TEST-HARNESS accessor. It is intended for
// integration tests that need to force-broadcast lineage txs to
// exercise server-side fraud-response paths (e.g. simulating a
// previous owner unilaterally unrolling a forfeited VTXO). Production
// code MUST NOT call it.
func (s *Server) GetVTXOLineageTx(ctx context.Context,
	vtxoOutpoint, queryOutpoint wire.OutPoint) (*VTXOLineageEntry, error) {

	if s.proofAssembler == nil {
		return nil, fmt.Errorf("client daemon proof assembler not " +
			"initialized")
	}

	// Build (or fetch the cached) recovery proof for the lineage
	// rooted at vtxoOutpoint. The assembler is the same one the
	// unroll registry uses, so the graph here matches what a real
	// unroll would walk — except the harness entry point also
	// tolerates terminal-status descriptors.
	proof, err := s.proofAssembler.EnsureProofForHarness(
		ctx, vtxoOutpoint,
	)
	if err != nil {
		return nil, fmt.Errorf("build recovery proof for vtxo %s: %w",
			vtxoOutpoint, err)
	}

	// A queried outpoint's "parent tx" is the tx whose txid equals
	// the outpoint's hash. If the proof has a node for that txid we
	// found the recovery tx; otherwise the queried outpoint refers
	// to an output of a tx outside the proof — typically the on-chain
	// batch tx that anchors the lineage roots.
	node, ok := proof.Node(queryOutpoint.Hash)
	if !ok {
		return &VTXOLineageEntry{
			Outpoint:    queryOutpoint,
			OnChainRoot: true,
		}, nil
	}

	parents := make([]wire.OutPoint, len(node.Tx.TxIn))
	for i, in := range node.Tx.TxIn {
		parents[i] = in.PreviousOutPoint
	}

	return &VTXOLineageEntry{
		Outpoint:        queryOutpoint,
		Tx:              node.Tx,
		Kind:            node.Kind,
		ParentOutpoints: parents,
	}, nil
}

// RPCAddr returns the bound daemon gRPC listener address once startup has
// progressed far enough to create the listener.
func (s *Server) RPCAddr() net.Addr {
	s.rpcAddrMu.RLock()
	defer s.rpcAddrMu.RUnlock()

	return s.rpcAddr
}

// RPCGatewayAddr returns the bound daemon HTTP gateway listener address once
// startup has progressed far enough to create the listener.
func (s *Server) RPCGatewayAddr() net.Addr {
	s.rpcAddrMu.RLock()
	defer s.rpcAddrMu.RUnlock()

	return s.gatewayAddr
}

// loadOperatorTerms returns the latest cached operator terms snapshot, if one
// has been fetched during this daemon session.
func (s *Server) loadOperatorTerms() *types.OperatorTerms {
	return s.operatorTerms.Load()
}

// storeOperatorTerms replaces the cached operator terms snapshot. Bootstrap
// and live operator-key lookups both use this cache so ordinary status readers
// observe the same operator policy used by policy-building paths.
func (s *Server) storeOperatorTerms(terms *types.OperatorTerms) {
	s.operatorTerms.Store(terms)
}

// vtxoExpiryConfig returns the wallet expiry policy wired to the latest
// cached operator terms. The operator hint may change after bootstrap, so the
// callback resolves the atomic snapshot when each VTXO evaluates a block.
func (s *Server) vtxoExpiryConfig() *vtxo.ExpiryConfig {
	cfg := vtxo.DefaultExpiryConfig()
	if s.cfg != nil {
		cfg.MaxPaymentCLTV = s.cfg.MaxPaymentCLTV
	}
	cfg.MinRefreshAmount = func() btcutil.Amount {
		return s.loadOperatorTerms().MinVTXOAmountFloor()
	}
	cfg.FreeRefreshWindow = func() uint32 {
		terms := s.loadOperatorTerms()
		if terms == nil {
			return 0
		}

		return terms.FreeRefreshWindowBlocks
	}

	return cfg
}

// fetchCurrentOperatorPubKey issues a fresh GetInfo round-trip to the
// operator and returns the operator's current long-term public key. The
// daemon-startup OperatorTerms cache is also refreshed as a side effect so
// other readers see the same snapshot. Used to plumb a live operator-key
// lookup into the wallet and VTXO subsystems so refresh emissions build
// the NEW VTXO output's policy template against the operator's join-time
// key — VTXOs commit to their operator key for life, so the new output's
// key is chosen at join time and stays stable on that VTXO forever.
func (s *Server) fetchCurrentOperatorPubKey(ctx context.Context) (
	*btcec.PublicKey, error) {

	s.operatorTermsUpdateMu.Lock()
	defer s.operatorTermsUpdateMu.Unlock()

	terms, err := s.fetchOperatorTerms(ctx)
	if err != nil {
		return nil, fmt.Errorf("fetch operator terms: %w", err)
	}

	// Direct GetInfo does not carry a mailbox identity, so retain the
	// personalized limits learned through the authenticated startup
	// refresh while updating the operator's shared terms.
	if s.hasPersonalizedLimits.Load() {
		if cached := s.loadOperatorTerms(); cached != nil {
			terms.MaxVTXOAmount = cached.MaxVTXOAmount
			terms.MaxUserBalance = cached.MaxUserBalance
		}
	}

	// Refresh the cache so unrelated readers (e.g. GetInfo) reflect the
	// snapshot the refresh path used. The cache was previously only
	// hydrated at daemon startup, which is what made it the wrong source
	// of truth in the first place.
	s.storeOperatorTerms(terms)

	return terms.PubKey, nil
}

// oorCompleteSpend routes OOR spend completion through the VTXO manager
// so each consumed VTXO transitions to SpentState via its own FSM,
// rather than writing VTXOStatusSpent directly to the store. The
// synchronous Ask intentionally keeps the OOR transaction in scope: the
// manager and VTXO actor complete before the durable OOR turn can
// commit or roll back, avoiding a second SQLite writer inside the same
// local completion step.
func (s *Server) oorCompleteSpend(ctx context.Context,
	outpoints []wire.OutPoint) error {

	mgrKey := actormsg.VTXOManagerServiceKey()
	result := mgrKey.Ref(s.actorSystem).Ask(
		ctx, &actormsg.CompleteSpendRequest{
			Outpoints: outpoints,
		},
	).Await(ctx)

	_, err := result.Unpack()

	return err
}

// oorReleaseSpend is the mirror of oorCompleteSpend for the failure
// path: a session that fails terminally before the server co-signs
// releases its input reservation through the manager so each VTXO actor
// transitions from SpendingState back to LiveState.
func (s *Server) oorReleaseSpend(ctx context.Context, outpoints []wire.OutPoint,
	reserveEpochs map[wire.OutPoint]uint64) error {

	mgrKey := actormsg.VTXOManagerServiceKey()
	result := mgrKey.Ref(s.actorSystem).Ask(
		ctx, &actormsg.ReleaseSpendRequest{
			Outpoints:     outpoints,
			ReserveEpochs: reserveEpochs,
		},
	).Await(ctx)

	_, err := result.Unpack()

	return err
}

// fetchCachedOperatorTerms returns the cached operator terms snapshot,
// falling back to a fresh GetInfo round-trip when the daemon-startup
// cache has not been hydrated yet. The boarding limit clamp consumes
// this: terms change rarely enough that the cache is an acceptable
// source, and the operator re-validates every limit server-side
// regardless.
func (s *Server) fetchCachedOperatorTerms(ctx context.Context) (
	*types.OperatorTerms, error) {

	if terms := s.loadOperatorTerms(); terms != nil {
		return terms, nil
	}

	terms, err := s.fetchOperatorTerms(ctx)
	if err != nil {
		return nil, err
	}
	s.storeOperatorTerms(terms)

	return terms, nil
}

// fetchLiveVTXOBalance sums the wallet's non-terminal VTXO holdings for
// the boarding headroom computation. The full non-terminal set (Live,
// PendingForfeit, Forfeiting, Spending, Expired) is deliberately counted
// rather than just the spendable subset: in-flight outbound value still
// occupies the user's balance until it terminally leaves, so counting
// it keeps back-to-back boards from overshooting the operator's cap.
//
// Expired value is counted for the same reason even though it is not
// spendable. The operator still owes it — the owner can reclaim it by
// refreshing the VTXO into a round — so leaving it out would let a client
// board up to the cap, then reclaim on top and end up above it.
//
// We use the "light" variant: balance summing only reads each
// descriptor's amount, so we skip the ancestry side-table join whose
// TLV tree fragments grow with OOR chain depth and sort through SQLite's
// external sorter on every call. The underlying row set is identical to
// ListLiveVTXOs.
func (s *Server) fetchLiveVTXOBalance(ctx context.Context) (btcutil.Amount,
	error) {

	if s.vtxoStore == nil {
		return 0, fmt.Errorf("vtxo store is not initialized")
	}

	descs, err := s.vtxoStore.ListRecoverableVTXOsLight(ctx)
	if err != nil {
		return 0, err
	}

	return vtxo.SumBalance(descs), nil
}

// serverConnectionUp composes the two signals behind GetInfo's
// server_connected: the mailbox-ingress lifecycle signal (ingress started,
// no incompatibility, not shut down) and, when a direct gRPC connection
// exists, its live transport state. Without a direct connection (REST
// transport) there is no transport state to observe, so the ingress signal
// alone decides, matching monitorOperatorConnection. Extracted as a pure
// function for tests.
func serverConnectionUp(ingressUp, hasDirectConn bool,
	connState connectivity.State) bool {

	if !ingressUp {
		return false
	}
	if !hasDirectConn {
		return true
	}

	return connState == connectivity.Ready
}

// isServerConnected reports whether the daemon's connection to the Ark
// server is currently up: mailbox ingress is running AND, for a direct
// gRPC connection, the transport is Ready. A silent network drop is only
// visible after gRPC detects it; RPC failures alone need not leave Ready.
// The dialer's operatorKeepaliveParams requests a ping after 30 seconds
// without activity and closes an unresponsive transport 10 seconds later.
func (s *Server) isServerConnected() bool {
	// The ingress flag publishes the connection assigned by asynchronous
	// wallet bootstrap. Do not read serverConn before observing it: GetInfo
	// can run while bootstrap is still assigning the connection.
	if !s.serverConnected.Load() {
		return false
	}

	conn := s.serverConn
	var state connectivity.State
	if conn != nil {
		state = conn.GetState()
	}

	return serverConnectionUp(
		true, conn != nil, state,
	)
}

// setServerConnected updates the mailbox-ingress connectivity signal used by
// GetInfo.
func (s *Server) setServerConnected(connected bool) {
	s.serverConnected.Store(connected)
}

// operatorConnPollInterval is how often monitorOperatorConnection samples
// the direct gRPC connection's transport state to keep the
// ServerConnectionUp gauge and ServerSyncTimestamp live. It is a balance
// between detecting an operator outage promptly and not busy-polling the
// gRPC connectivity API.
const operatorConnPollInterval = 15 * time.Second

// operatorTermsRefreshTimeout bounds the authenticated startup GetInfo. The
// refresh remains fatal because starting with anonymous policy can size a
// Board incorrectly, but a stalled mailbox must not hang startup forever.
const operatorTermsRefreshTimeout = 30 * time.Second

// oorTransientRejectRetryDelay is how long the OOR FSM waits before re-driving
// a submit that the operator rejected with a transient code. The wait only
// needs to outlast the transient condition clearing — the operator's chain
// backend catching up to a block this client already saw, the recipient's
// mailbox balance draining, or the operator's internal fault clearing —
// typically seconds to a few minutes, so a short delay keeps the swap
// responsive while being long enough to avoid hammering the operator with
// resubmits between blocks. The (idempotent) submit is re-driven on this
// cadence, but the total retrying is now bounded by the
// OORConfig.MaxTransientSubmitRetry cumulative-window cap enforced in the FSM
// (see handleSubmitOutboxError), so a genuinely-stuck input or a never-draining
// recipient balance gives up instead of retrying forever.
const oorTransientRejectRetryDelay = 15 * time.Second

// oorRejectRetry decides how a classified OOR submit rejection is driven
// through the session FSM. Three typed rejections are transient and retried
// on the oorTransientRejectRetryDelay cadence (bounded by the FSM's
// cumulative retry-window cap):
//
//   - ErrInputNotSpendable: the operator has not yet caught up to the input's
//     round-commitment confirmation that this client already observed, so the
//     same submit succeeds once its chain view catches up.
//   - ErrUserBalanceExceeded: the recipient mailbox's aggregate balance is over
//     the operator's cap, so the same-shape resubmit succeeds once the
//     recipient's balance drops.
//   - ErrOperatorInternal: the operator hit a transient internal fault while
//     validating the package (e.g. a backing store was momentarily
//     unavailable), so the identical resubmit succeeds once the fault clears.
//
// Every other typed rejection (lineage-too-large, output-policy, and
// unspecified) is terminal for the same submit shape, so it drives the session
// to failure without a retry.
func oorRejectRetry(classified error) (bool, time.Duration) {
	switch {
	case errors.Is(classified, &oor.ErrInputNotSpendable{}):
		return true, oorTransientRejectRetryDelay

	case errors.Is(classified, &oor.ErrUserBalanceExceeded{}):
		return true, oorTransientRejectRetryDelay

	case errors.Is(classified, &oor.ErrOperatorInternal{}):
		return true, oorTransientRejectRetryDelay

	default:
		return false, 0
	}
}

// monitorOperatorConnection keeps the ServerConnectionUp gauge and the
// ServerSyncTimestamp in step with the live health of the direct gRPC
// connection to the ark operator. The bootstrap stamp in
// connectAndBootstrapMailbox only proves the link came up once; this
// watcher is what lets the gauge fall back to 0 when the operator
// becomes unreachable and refreshes the sync timestamp while the link
// stays Ready, so "connection down" and "no recent contact" alerts can
// fire. It runs until the daemon context is cancelled, at which point it
// marks the connection down so a clean shutdown does not leave a stale 1.
func (s *Server) monitorOperatorConnection(ctx context.Context) {
	// Without a direct gRPC connection (e.g. REST transport) there is
	// no connectivity state to observe; leave the bootstrap stamp as-is.
	if s.serverConn == nil {
		return
	}

	ticker := time.NewTicker(operatorConnPollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			// The daemon is shutting down: the operator connection
			// is no longer up.
			metrics.ServerConnectionUp.Set(0)

			return

		case <-ticker.C:
			// A Ready transport is the live proof the operator is
			// reachable; any other state (connecting, transient
			// failure, idle, shutdown) means we have lost contact.
			if s.serverConn.GetState() == connectivity.Ready {
				metrics.ServerConnectionUp.Set(1)
				metrics.ServerSyncTimestamp.SetToCurrentTime()
			} else {
				metrics.ServerConnectionUp.Set(0)
			}
		}
	}
}

// openRPCListener returns the daemon RPC listener. Embedders can inject a
// pre-created listener through the config, while the standalone daemon path
// binds a fresh TCP listener on ListenAddr. If both are provided, the injected
// listener takes precedence because the embedder already owns the transport.
func (s *Server) openRPCListener() (net.Listener, error) {
	if s.cfg.RPC.Listener != nil {
		s.rpcAddrMu.Lock()
		s.rpcAddr = s.cfg.RPC.Listener.Addr()
		s.rpcAddrMu.Unlock()

		return s.cfg.RPC.Listener, nil
	}

	lis, err := net.Listen("tcp", s.cfg.RPC.ListenAddr)
	if err != nil {
		return nil, fmt.Errorf("unable to listen on %s: %w",
			s.cfg.RPC.ListenAddr, err)
	}

	s.rpcAddrMu.Lock()
	s.rpcAddr = lis.Addr()
	s.rpcAddrMu.Unlock()

	return lis, nil
}

// RunUntilShutdown starts all subsystems and blocks until the shutdown
// interceptor fires or a fatal error occurs. The startup sequence
// branches on the configured wallet type: in lnd mode, the daemon
// connects to an external lnd node and derives all backends from it;
// in lwwallet mode, the daemon starts an in-process wallet and may
// need to wait for wallet creation or unlock via RPC.
func (s *Server) RunUntilShutdown(interceptor signal.Interceptor) error {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Cancel the context when the interceptor fires so blocking
	// calls (like lndclient chain sync) unblock promptly.
	go func() {
		select {
		case <-interceptor.ShutdownChannel():
			cancel()

		case <-ctx.Done():
		}
	}()

	// Build a shutdown callback from the interceptor for the
	// logging subsystem.
	shutdownFn := func() {
		if !interceptor.Listening() {
			return
		}

		interceptor.RequestShutdown()
	}

	return s.run(ctx, shutdownFn)
}

// RunWithContext starts all subsystems and blocks until the given
// context is cancelled. This is the harness-friendly entry point:
// callers manage daemon lifecycle via context cancellation instead
// of requiring a signal.Interceptor (which is process-global).
// The derived cancel function is passed as shutdownFn so that
// critical log events can trigger graceful shutdown.
func (s *Server) RunWithContext(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	return s.run(ctx, cancel)
}

// run is the shared core startup logic for both RunUntilShutdown
// and RunWithContext. The shutdownFn is wired into the logging
// subsystem so critical log events can trigger daemon shutdown.
func (s *Server) run(parentCtx context.Context, shutdownFn func()) error {
	// Publish the fatal cancel before starting any subsystem. The derived
	// context also withdraws health immediately, without a separate latch.
	ctx, cancelCause := context.WithCancelCause(parentCtx)
	defer cancelCause(nil)
	s.fatalCancel = cancelCause

	var runErr error
	defer func() {
		s.markWalletServicesStopped(runErr, ctx.Err())
	}()

	runErr = s.runInner(ctx, shutdownFn)

	// Preserve the fatal cause even if cancellation interrupted startup
	// and runInner returned a wrapped context.Canceled error instead.
	if cause := context.Cause(ctx); errors.Is(cause, errFatalSubsystem) {
		runErr = cause
	}

	return runErr
}

// runInner performs the daemon startup, service, and shutdown sequence.
//
//nolint:funlen
func (s *Server) runInner(ctx context.Context, shutdownFn func()) error {
	// Store the run context so background goroutines (like the
	// btcwallet sync poller) can outlive individual RPC
	// handlers but still shut down with the daemon.
	s.runCtx = ctx

	// -------------------------------------------------------
	// 0. Initialize the logging backend and subsystem loggers.
	// -------------------------------------------------------
	// Create a log handler writing to stdout. The SubLoggerManager
	// manages per-subsystem loggers and supports runtime level changes.
	logWriter := s.cfg.LogWriter
	if logWriter == nil {
		logWriter = os.Stdout
	}

	logHandler := btclog.NewDefaultHandler(logWriter)
	s.logManager = lndbuild.NewSubLoggerManager(logHandler)

	// Register all subsystem loggers with the manager so later instance
	// wiring can attach explicit loggers without relying on package-
	// level globals.
	s.loggers = SetupLoggersWithShutdownFn(s.logManager, shutdownFn)
	s.log = s.subLogger(Subsystem)

	// Apply the configured debug level. A bare level like "info"
	// sets all subsystems. A comma-separated list like
	// "ROND=debug,OORC=trace,info" applies per-subsystem overrides
	// with the bare value as the default.
	if err := s.applyDebugLevel(); err != nil {
		return fmt.Errorf("invalid debug level: %w", err)
	}

	s.log.InfoS(ctx, "Starting waved",
		slog.String("version", build.Version()),
		slog.String("commit", build.CommitHash),
		slog.String("network", s.cfg.Network),
		slog.String("wallet_type", s.cfg.Wallet.Type),
	)

	if s.cfg.AutoRefreshFeeFloorSat != 0 ||
		s.cfg.AutoRefreshFeeRatePPM != 0 {

		s.log.InfoS(ctx, "Ignoring deprecated automatic refresh fee "+
			"allowances; automatic refresh requires zero fees",
			slog.Int64(
				"autorefreshfeefloorsat",
				s.cfg.AutoRefreshFeeFloorSat,
			),
			slog.Uint64(
				"autorefreshfeerateppm",
				uint64(s.cfg.AutoRefreshFeeRatePPM),
			),
		)
	}

	// -------------------------------------------------------
	// Optional pprof debug server (disabled by default).
	// -------------------------------------------------------
	// pprof exposes sensitive runtime/debug data, so it only starts when
	// the operator sets an explicit listen address. It runs on its own
	// private HTTP mux/listener — never on the gRPC/gateway servers — and
	// is torn down with a bounded graceful shutdown like the other
	// long-running listeners.
	pprofSrv := newPprofServer(&s.cfg.Pprof, s.subLogger(PprofSubsystem))
	if err := pprofSrv.Start(ctx); err != nil {
		return fmt.Errorf("start pprof server: %w", err)
	}
	//nolint:contextcheck // shutdown uses bounded process-root context
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(
			context.Background(), DefaultShutdownTimeout,
		)
		defer cancel()

		if err := pprofSrv.Stop(shutdownCtx); err != nil {
			s.log.WarnS(shutdownCtx, "pprof server shutdown failed",
				err,
			)
		}
	}()

	stopHealth, err := s.startHealthServer(ctx)
	if err != nil {
		return err
	}
	defer stopHealth()

	// Derive chain params from the config network string. In lnd
	// mode this is overwritten by the lnd connection's chain
	// params, but we need it early for lwwallet mode.
	chainParams, err := networkToChainParams(s.cfg.Network)
	if err != nil {
		return fmt.Errorf("invalid network: %w", err)
	}
	s.chainParams = chainParams

	// -------------------------------------------------------
	// 1. Initialize wallet backend (lnd or lwwallet).
	// -------------------------------------------------------
	switch s.cfg.Wallet.Type {
	case WalletTypeLnd:
		if err := s.initLndBackend(ctx); err != nil {
			return err
		}
		defer s.lnd.UnsafeFromSome().Close()

	case WalletTypeLwwallet:
		// In lwwallet mode, we attempt auto-unlock here.
		// If no seed is available yet (no env var, no seed
		// file, or no password for unlock), the daemon
		// continues startup with the wallet in a non-ready
		// state and waits for InitWallet or UnlockWallet
		// RPCs.
		if err := s.tryAutoUnlockLwwallet(ctx); err != nil {
			return err
		}

	case WalletTypeBtcwallet:
		// Register neutrino cleanup before auto-unlock pre-starts
		// it so it fires even if auto-unlock or a later startup
		// step (dialServer, actor system init) fails before the
		// main defer block.
		defer func() {
			s.neutrinoSvc.WhenSome(
				func(svc *btcwbackend.NeutrinoService) {
					_ = svc.Stop()
				},
			)
		}()

		// In btcwallet mode, use the same auto-unlock flow
		// as lwwallet but start a neutrino-backed wallet.
		if err := s.tryAutoUnlockBtcwallet(ctx); err != nil {
			return err
		}

	default:
		return fmt.Errorf("unknown wallet type %q", s.cfg.Wallet.Type)
	}

	// NOTE: Identity key derivation, server connection, and
	// mailbox transport wiring are deferred to
	// connectAndBootstrapMailbox(), which runs either
	// synchronously (LND, wallet always ready) or
	// asynchronously after wallet unlock (lwwallet/btcwallet).
	// The gRPC server must start first so InitWallet/
	// UnlockWallet RPCs can arrive.

	// -------------------------------------------------------
	// 3. Initialize the actor system.
	// -------------------------------------------------------
	//nolint:contextcheck // actor system owns process-root lifecycle
	s.actorSystem = actor.NewActorSystemWithConfig(actor.SystemConfig{
		MailboxCapacity: actor.DefaultConfig().MailboxCapacity,
		Log:             fn.Some(s.subLogger(actor.Subsystem)),
	})
	//nolint:contextcheck // shutdown uses owned process-root context
	defer func() {
		if s.actorSystem == nil {
			return
		}

		shutdownCtx := context.Background()

		//nolint:contextcheck // owned shutdown
		if err := s.actorSystem.Shutdown(shutdownCtx); err != nil {
			s.log.WarnS(shutdownCtx, "Actor system shutdown "+
				"did not complete cleanly", err)
		}
	}()
	//nolint:contextcheck // shutdown uses owned process-root context
	defer func() {
		shutdownCtx := context.Background()

		// RPC ingress has already joined. Detached continuations still
		// own wallet refs and must finish before actors or stores
		// disappear.
		if s.rpcServer != nil {
			s.rpcServer.cleanupWorkers.Wait()
		}
		if s.unrollRegistry != nil {
			s.unrollRegistry.Stop()
		}

		if s.fraudWatcher != nil {
			s.fraudWatcher.Stop()
		}

		if s.oorRegistry != nil {
			s.oorRegistry.StopAndWait()
		}

		if s.incomingVTXOActor != nil {
			//nolint:contextcheck // owned shutdown
			err := s.incomingVTXOActor.StopAndWait(shutdownCtx)
			if err != nil {
				s.log.WarnS(ctx, "Incoming VTXO actor shutdown "+
					"failed", err)
			}
		}

		if s.durableRoundActor != nil {
			if err := s.durableRoundActor.StopAndWait(
				shutdownCtx,
			); err != nil {

				s.log.WarnS(
					ctx,
					"Durable round shutdown failed",
					err,
				)
			}
		}
		if s.creditRegistry != nil {
			s.creditRegistry.Stop()
		}

		if s.outboxPublisher != nil {
			s.outboxPublisher.Stop()
		}
		if rt := s.loadRuntime(); rt != nil {
			s.setServerConnected(false)
			//nolint:contextcheck // owned shutdown
			_ = rt.StopAndWait(shutdownCtx)
		}
		if s.actorSystem != nil {
			//nolint:contextcheck // owned shutdown
			err := s.actorSystem.Shutdown(shutdownCtx)
			if err != nil {
				s.log.WarnS(ctx, "Actor system shutdown failed",
					err,
				)
			}
		}

		// Stop the ledger actor only after the actor system has drained
		// the producer actors (round, OOR, VTXO, wallet) above. The
		// ledger is not in the actor system's stoppable set -- we
		// register only its durable ref -- so it must be stopped here
		// explicitly. Doing it after actorSystem.Shutdown closes the
		// window where a still-running producer's best-effort
		// accounting Tell would hit a cancelled ledger context and be
		// dropped before it is persisted. It still runs before db.Close
		// below so the actor's in-flight ledger writes drain first.
		if s.ledgerActor != nil {
			//nolint:contextcheck // owned shutdown
			err := s.ledgerActor.OnStop(shutdownCtx)
			if err != nil {
				s.log.WarnS(ctx, "Ledger actor shutdown failed",
					err,
				)
			}
		}

		s.btcwWallet.WhenSome(
			func(w *btcwbackend.Wallet) {
				w.Stop()
			},
		)
		s.lwWallet.WhenSome(
			func(w *lwwallet.Wallet) {
				w.Stop()
			},
		)

		if s.chainBackend != nil {
			_ = s.chainBackend.Stop()
		}
		if s.serverConnCleanup != nil {
			_ = s.serverConnCleanup()
		} else if s.serverConn != nil {
			_ = s.serverConn.Close()
		}
		if s.db != nil {
			_ = s.db.Close()
		}
	}()

	s.log.InfoS(ctx, "Actor system initialized")

	// Register the shared timeout actor. This provides wall-clock
	// timer scheduling for any subsystem that needs deadlines.
	// Start receives the registered ref so the actor's clock-driven
	// fire callbacks can self-tell through the actor system mailbox.
	timeoutBehavior := timeout.NewActorWithConfig(timeout.Config{
		Log: fn.Some(s.subLogger(timeout.Subsystem)),
	})
	timeoutRef := actor.RegisterWithSystem(
		s.actorSystem, "timeout",
		actor.NewServiceKey[timeout.Msg, timeout.Resp]("timeout"),
		timeoutBehavior,
	)
	timeoutBehavior.Start(timeoutRef)

	// -------------------------------------------------------
	// 4. Create and register the chain source actor.
	// -------------------------------------------------------
	if err := s.initChainBackend(ctx); err != nil {
		return err
	}

	// For btcwallet mode when the wallet is not yet unlocked,
	// s.chainBackend is nil because neutrino requires the full
	// service to be running. In this case, chain source actor
	// registration is deferred until startBtcwallet populates
	// s.chainBackend. The wallet-dependent actors (which are
	// the only consumers) are also deferred behind walletReady.
	var chainSourceRef actor.ActorRef[
		chainsource.ChainSourceMsg, chainsource.ChainSourceResp,
	]
	if s.chainBackend != nil {
		chainSourceRef = s.registerChainSourceActor(ctx)
	}

	// -------------------------------------------------------
	// 5. Open the database and create the delivery store.
	// -------------------------------------------------------
	if err := s.initDatabase(ctx); err != nil {
		return err
	}

	// Create the VTXO store for RPC queries (ListVTXOs, GetBalance).
	dbStore := db.NewStore(
		s.db.DB, s.db.Queries, s.db.Backend(),
		s.subLogger(db.Subsystem),
	)
	s.vtxoStore = dbStore.NewVTXOStore(s.clk)
	s.arkChannelStore = dbStore.NewArkChannelStore(s.clk)
	s.arkChannelRecoveryNeeded, err = channelRecoveryRequired(
		ctx, s.cfg.Swap, s.arkChannelStore.ListNonTerminal,
	)
	if err != nil {
		return err
	}

	// Build the activity-log store for the wavewalletrpc subserver.
	s.activityStore = dbStore.NewActivityStore(s.clk)
	s.cfg.ActivityStore = s.activityStore

	// The asset engine lives in the database, so it is created
	// here, still before any round can need it.
	stopEmbeddedAssets, err := s.initEmbeddedAssets(ctx, dbStore)
	if err != nil {
		return err
	}
	defer stopEmbeddedAssets()

	stopAssetDeposits, err := s.startAssetDeposits(ctx, dbStore)
	if err != nil {
		return err
	}
	defer stopAssetDeposits()

	// -------------------------------------------------------
	// Optional Prometheus metrics server (disabled by default).
	// -------------------------------------------------------
	// The /metrics endpoint exposes operational and balance data, so it
	// only starts when the operator sets an explicit listen address. It
	// runs on its own private HTTP mux/listener and is torn down with a
	// bounded graceful shutdown like the other long-running listeners.
	// Started here, once the VTXO store exists, so the scrape-driven
	// collector has a backing store before the first scrape.
	if err := s.startMetricsServer(ctx); err != nil {
		return fmt.Errorf("start metrics server: %w", err)
	}
	//nolint:contextcheck // shutdown uses bounded process-root context
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(
			context.Background(), DefaultShutdownTimeout,
		)
		defer cancel()

		if err := s.stopMetricsServer(shutdownCtx); err != nil {
			s.log.WarnS(shutdownCtx, "Metrics server shutdown "+
				"failed", err)
		}
	}()

	// Start the ledger accounting actor. This must happen after
	// the DB and delivery store are ready but does not depend on
	// the wallet being unlocked.
	if err := s.initLedgerActor(ctx); err != nil {
		return err
	}

	// -------------------------------------------------------
	// 6. Start the daemon's own gRPC server and mailbox mux.
	// -------------------------------------------------------
	s.rpcServer = NewRPCServer(s)

	authService, serverOptions, err := s.localRPCServerOptions(ctx)
	if err != nil {
		return err
	}
	if authService != nil {
		defer func() {
			if err := authService.Stop(); err != nil {
				s.log.WarnS(ctx, "RPC auth shutdown failed",
					err,
				)
			}
		}()
	}

	// Register the DaemonService for local gRPC access (CLI, GUI).
	s.grpcServer = grpc.NewServer(serverOptions...)
	waverpc.RegisterDaemonServiceServer(
		s.grpcServer, s.rpcServer,
	)
	waverpc.RegisterMacaroonServiceServer(
		s.grpcServer, s.rpcServer,
	)
	arkchannelrpc.RegisterArkChannelServiceServer(
		s.grpcServer, &arkChannelRPCServer{
			server: s,
		},
	)
	if cleanup := registerBtcwalletRPC(s.grpcServer, s); cleanup != nil {
		defer cleanup()
	}

	// Publish a lazy credit-registry reference before the swap registrars
	// run so the wavewalletrpc subserver can route credit-backed Send/Recv
	// through the credit subsystem. The service-key ref resolves at Ask
	// time, after initCreditRegistry registers the registry under the key.
	if s.cfg.Swap != nil {
		s.cfg.Swap.CreditRegistry = credit.NewServiceKey().Ref(
			s.actorSystem,
		)
	}

	for _, registrar := range s.cfg.RPCServiceRegistrars {
		cleanup, err := registrar(ctx, s.grpcServer, s.rpcServer, s.cfg)
		if err != nil {
			return err
		}
		if cleanup != nil {
			defer cleanup()
		}
	}
	// The Ark channel runtime borrows the swap registrar's mailbox
	// transport. Register this defer after registrar cleanup defers so it
	// runs first.
	defer func() {
		s.arkChannelMu.Lock()
		s.arkChannelStart = nil
		s.arkChannelMu.Unlock()
		s.arkChannelStartupWg.Wait()
		joinCtx := context.WithoutCancel(ctx)
		if err := s.stopArkChannelProcess(joinCtx); err != nil {
			s.log.WarnS(joinCtx, "Ark channel shutdown failed", err)
		}
	}()
	activePermissions, err := registeredRPCPermissions(s.grpcServer)
	// Preserve the no-auth development mode's support for custom services
	// without daemon-defined permissions. When authentication is enabled,
	// every registered method must remain covered and startup fails closed.
	if err != nil && authService != nil {
		return err
	}
	s.rpcServer.configureMacaroonManager(
		authService, activePermissions,
	)

	// Register the DaemonService for mailbox RPC access. The
	// ServeMux handles incoming KIND_REQUEST envelopes routed
	// by the serverconn ingress loop. The RPCServer implements
	// both the gRPC and mailbox server interfaces, so the same
	// handler serves both transports.
	s.mailboxMux = mailboxrpc.NewServeMux()
	waverpc.RegisterDaemonServiceMailboxServer(
		s.mailboxMux, &rpcMailboxAdapter{
			RPCServer: s.rpcServer,
		},
	)

	lis, err := s.openRPCListener()
	if err != nil {
		return err
	}

	s.gateway = newGatewayServer(
		s.cfg.RPC.Gateway, lis.Addr().String(), s.rpcServer, s.cfg,
		s.cfg.RPCGatewayRegistrars, s.log,
	)
	if err := s.gateway.Start(ctx); err != nil {
		_ = lis.Close()

		return err
	}
	s.rpcAddrMu.Lock()
	s.gatewayAddr = s.gateway.Addr()
	s.rpcAddrMu.Unlock()

	//nolint:contextcheck // shutdown uses bounded process-root context
	defer func() {
		shutdownCtx, shutdownCancel := context.WithTimeout(
			context.Background(), DefaultShutdownTimeout,
		)
		defer shutdownCancel()

		if err := s.gateway.Stop(shutdownCtx); err != nil {
			s.log.WarnS(shutdownCtx, "HTTP gateway shutdown failed",
				err,
			)
		}
	}()

	go func() {
		s.log.InfoS(ctx, "gRPC server listening",
			slog.String("addr", lis.Addr().String()),
		)

		if err := s.grpcServer.Serve(lis); err != nil {
			s.log.ErrorS(ctx, "gRPC server error", err)

			// Serve returning a non-nil error means the daemon
			// lost its inbound RPC listener (a clean shutdown
			// returns nil); count it as a background-task failure
			// so an operator can alert on it.
			s.emitMetric(ctx, &metrics.BackgroundTaskErrorMsg{
				Task: "server_grpc_listen",
			})
		}
	}()
	defer func() {
		stopped := make(chan struct{})

		go func() {
			s.grpcServer.GracefulStop()
			close(stopped)
		}()

		select {
		case <-stopped:
		case <-time.After(DefaultShutdownTimeout):
			s.grpcServer.Stop()
			<-stopped
		}
	}()

	// -------------------------------------------------------
	// 7-11. Mailbox transport + wallet-dependent actors.
	// -------------------------------------------------------
	// The mailbox transport requires the identity key (derived
	// from the wallet) and the operator pubkey (fetched via
	// direct gRPC). In LND mode the wallet is always ready, so
	// this runs synchronously. In lwwallet/btcwallet mode the
	// wallet may not be unlocked yet, so everything is deferred
	// to a background goroutine that fires after walletReady.
	// Maintenance waits for full readiness and is cancelled and joined
	// before the deferred resource teardown, even if startup fails.
	stopHeightRepair := s.startLegacyCommitmentHeightRepair(
		ctx, retryRecoveryIndexerRPC,
	)
	defer stopHeightRepair()

	// A wallet-ready hook can fail after the channel startup supervisor
	// begins retrying. Cancel even on that exit before joining either.
	walletCtx, stopWallet := context.WithCancel(ctx)
	var deferredWg sync.WaitGroup
	defer func() {
		stopWallet()
		deferredWg.Wait()
	}()
	if s.isWalletReady() {
		err := s.startWalletReadyServices(
			walletCtx, chainSourceRef, timeoutRef,
		)
		if err != nil {
			return err
		}
	} else {
		// Launch a goroutine that waits for the wallet to
		// become ready (via InitWallet or UnlockWallet RPC)
		// and then bootstraps the full mailbox + actor stack.
		// The WaitGroup ensures the goroutine completes (or
		// is cancelled) before RunWithContext returns and
		// defers start tearing down resources.
		deferredWg.Add(1)
		go func() {
			defer deferredWg.Done()

			select {
			case <-s.walletReady:
			case <-walletCtx.Done():
				return
			}

			// For btcwallet mode, the chain source actor
			// was deferred because s.chainBackend was nil
			// at startup. Now that startBtcwallet has run,
			// register it before starting dependent actors.
			if chainSourceRef == nil {
				chainSourceRef = s.registerChainSourceActor(
					ctx,
				)
			}

			err := s.startWalletReadyServices(
				walletCtx, chainSourceRef, timeoutRef,
			)
			if err != nil {
				if ctx.Err() != nil {
					return
				}

				s.log.ErrorS(
					ctx,
					"Failed to start wallet-ready services",
					err,
				)

				return
			}
		}()

		s.log.InfoS(ctx, "Wallet not ready, waiting for "+
			"InitWallet or UnlockWallet RPC",
			slog.Int("state", int(
				s.walletState.Load(),
			)))
	}

	s.log.InfoS(ctx, "Daemon ready")

	// -------------------------------------------------------
	// 12. Block until shutdown.
	// -------------------------------------------------------
	<-ctx.Done()

	s.log.InfoS(ctx, "Shutting down waved")

	return nil
}

// errFatalSubsystem distinguishes explicit escalation from parent cancellation,
// including when a backend's fatal error itself wraps context.Canceled.
var errFatalSubsystem = errors.New("fatal subsystem failure")

// errArkVersionNotNegotiated is returned by an operator terms refresh that
// runs before startup has bound an Ark protocol version. Callers may retry
// once negotiation completes.
var errArkVersionNotNegotiated = errors.New("ark protocol version not " +
	"negotiated yet")

// signalFatal cancels the run context with an unrecoverable-failure cause so
// run() returns it and the process exits non-zero. It is safe to call from any
// subsystem goroutine and is a no-op before run() has wired fatalCancel.
func (s *Server) signalFatal(err error) {
	if s.fatalCancel != nil {
		s.fatalCancel(errors.Join(errFatalSubsystem, err))
	}
}

// startWalletReadyServices starts the services that need wallet-derived keys
// and chain access.
func (s *Server) startWalletReadyServices(ctx context.Context,
	chainSourceRef actor.ActorRef[
		chainsource.ChainSourceMsg, chainsource.ChainSourceResp,
	], timeoutRef actor.TellOnlyRef[timeout.Msg]) error {

	if err := s.deriveIdentityKeyEarly(ctx); err != nil {
		s.markWalletServicesReady(err)

		return fmt.Errorf("derive identity key: %w", err)
	}
	if s.arkChannelRecoveryNeeded {
		if err := s.startOfflineChannelRecovery(
			ctx, chainSourceRef,
		); err != nil {

			s.markWalletServicesReady(err)

			return err
		}
	}
	if err := s.connectAndBootstrapMailbox(ctx); err != nil {
		s.markWalletServicesReady(err)

		return err
	}

	if err := s.startWalletDependentActors(
		ctx, chainSourceRef, timeoutRef,
	); err != nil {

		s.markWalletServicesReady(err)

		return err
	}

	if err := s.startMailboxIngress(ctx); err != nil {
		s.markWalletServicesReady(err)

		return err
	}
	s.markWalletServicesReady(nil)

	return s.finishWalletStartup(ctx)
}

// finishWalletStartup starts local recovery even when host intake is paused.
// Ordinary daemons preserve authenticated policy/replay before subserver hooks.
func (s *Server) finishWalletStartup(ctx context.Context) error {
	s.armArkChannelStartup(ctx)
	if !s.cfg.HostDrivenIngress {
		if err := s.finishWalletOnlineStartup(ctx); err != nil {
			return err
		}
	}

	if err := s.runWalletReadyHooks(ctx); err != nil {
		return err
	}
	s.markDaemonReady()

	return nil
}

// runWalletReadyHooks runs optional post-wallet-unlock hooks in registration
// order after wallet-dependent actors are initialized. In host-driven mode
// intake remains paused; local source recovery and activity backfill must not
// depend on a foreground mailbox session.
func (s *Server) runWalletReadyHooks(ctx context.Context) error {
	for _, hook := range s.cfg.WalletReadyHooks {
		if hook == nil {
			continue
		}
		if err := hook(ctx); err != nil {
			return fmt.Errorf("wallet-ready hook: %w", err)
		}
	}

	return nil
}

// initLndBackend connects to the lnd node and populates the server's
// lnd connection, chain params, and marks the wallet as ready.
func (s *Server) initLndBackend(ctx context.Context) error {
	s.log.InfoS(ctx, "Connecting to lnd",
		"host", s.cfg.Lnd.Host)

	lndServices, err := s.connectLnd(ctx)
	if err != nil {
		return fmt.Errorf("unable to connect to lnd: %w", err)
	}
	s.lnd = fn.Some(lndServices)
	s.refreshProofKeyBackend()

	// Use lnd's chain params as the authoritative source.
	s.chainParams = lndServices.ChainParams

	s.log.InfoS(ctx, "Connected to lnd",
		"alias", lndServices.NodeAlias,
		"pubkey", lndServices.NodePubkey,
	)

	if err := s.validateLndAccount(ctx, lndServices); err != nil {
		return err
	}

	// In lnd mode the wallet is immediately ready.
	s.markWalletReady()

	return nil
}

// validateLndAccount refuses to start when the configured lnd account cannot
// serve this daemon, rather than letting the daemon boot and fail later.
//
// Every misconfiguration here surfaces late and badly otherwise, and one of
// them is silent. A name that does not exist makes lnd's ListUnspent filter
// every output away rather than error, so the exit preflight simply concludes
// there is nothing to spend. An account under the wrong key scope is worse
// than that: coin selection and signing resolve it by name across all scopes
// and work fine, while address derivation pins the taproot scope and fails —
// so the daemon runs until the moment a unilateral exit or a boarding sweep
// needs a fresh script. A watch-only account fails later still, at signing,
// once inputs are already leased, unless lnd signs through a remote signer,
// which is the one case where a watch-only account is usable.
//
// One lookup filtered by both name and address type distinguishes all three.
// A watch-only account on a remote-signing lnd costs one more lookup, of the
// default account, to tell that case from a node with local keys.
//
// NOTE: this confirms the taproot-scoped account exists, which is what address
// derivation needs. It does not rule out the same name also existing under
// another key scope, in which case funding's lookupFirstCustomAccount could
// resolve to the other one. lnd only allowed that on older versions, so it is
// not guarded against here.
func (s *Server) validateLndAccount(ctx context.Context,
	lnd *lndclient.GrpcLndServices) error {

	account := s.lndWalletAccount()
	if account == lndbackend.DefaultWalletAccount {
		return nil
	}

	err := checkLndAccount(ctx, lnd.WalletKit, account)
	if err != nil {
		return err
	}

	s.log.InfoS(ctx, "Using lnd wallet account",
		"account", account)

	return nil
}

// refreshProofKeyBackend resolves the active wallet backend to the shared
// proof-key capability used by daemon-owned receive scripts and indexer proof
// generation.
func (s *Server) refreshProofKeyBackend() {
	switch s.cfg.Wallet.Type {
	case WalletTypeLnd:
		if s.lnd.IsSome() {
			lndSvc := s.lnd.UnsafeFromSome()
			s.proofKeyBackend = lndbackend.NewProofKeyBackend(
				lndSvc.WalletKit, lndSvc.Signer,
			)

			return
		}

	case WalletTypeLwwallet:
		if s.lwWallet.IsSome() {
			s.proofKeyBackend = s.lwWallet.UnsafeFromSome()

			return
		}

	case WalletTypeBtcwallet:
		if s.btcwWallet.IsSome() {
			s.proofKeyBackend = s.btcwWallet.UnsafeFromSome()

			return
		}
	}

	s.proofKeyBackend = nil
}

// tryAutoUnlockLwwallet attempts to initialize the lwwallet backend
// at startup without user interaction. It checks for a seed in the
// environment variable first, then probes for an existing wallet
// database that can be opened with a password from the environment or
// a password file. If no password source is available, the daemon
// starts with the wallet in a non-ready state awaiting the InitWallet
// or UnlockWallet RPC. Other failures are logged and leave the wallet
// in the same state. Only a failed wallet database probe and a refused
// env-seed password are returned, which stops startup.
func (s *Server) tryAutoUnlockLwwallet(ctx context.Context) error {
	// Check for a raw seed in the environment (dev/CI path).
	envSeed, err := LoadSeedFromEnv()
	if err != nil {
		s.log.WarnS(ctx, "Invalid seed in environment variable",
			err)

		return nil
	}

	// Probe for an existing wallet database. This decides between
	// the create path (seed required) and the open path (password
	// only).
	//
	// A failed probe stops startup. Without an answer the daemon
	// would come up with no wallet, and a host that onboards whenever
	// it sees that state would hand the user a fresh seed for a
	// directory that may well hold a funded wallet, such as one
	// written by the other database backend.
	exists, err := s.selfManagedWalletExists(ctx)
	if err != nil {
		return fmt.Errorf("probe wallet database: %w", err)
	}

	// Any existing database means the wallet is at least Locked, so
	// a failed auto-unlock below leaves UnlockWallet as the recovery
	// path rather than wedging the daemon in None.
	if exists {
		s.walletState.Store(int32(WalletStateLocked))
	}

	if envSeed != nil {
		s.log.InfoS(ctx, "Loaded seed from environment variable")
		defer zeroBytes(envSeed[:])

		// The env-seed path is create-or-open: the first run
		// creates the wallet database, later runs open it. The
		// database passphrase comes from the password env var
		// when set, else an insecure dev-only fallback.
		seed := envSeed[:]
		if exists {
			seed = nil
		}

		password, err := envSeedWalletPassword(
			ctx, s.log, s.cfg.Network, s.cfg.AllowInsecureMainnet,
		)
		if err != nil {
			return err
		}

		birthday, err := LoadSeedBirthdayFromEnv()
		if err != nil {
			s.log.ErrorS(ctx, "Invalid seed birthday", err)

			return nil
		}

		if err := s.startLwwallet(
			ctx, seed, password, birthday,
		); err != nil {

			s.log.ErrorS(
				ctx,
				"Failed to start lwwallet from env seed",
				err,
			)

			return nil
		}

		return nil
	}

	if !exists {
		s.log.InfoS(
			ctx, "No wallet found, awaiting InitWallet RPC",
		)

		s.walletState.Store(int32(WalletStateNone))

		return nil
	}

	// A wallet database exists (state already marked Locked above).
	// Try to find a password for auto-unlock: check env var first,
	// then password file.
	password, ok := LoadPasswordFromEnv()
	if !ok && s.cfg.Wallet.PasswordFile != "" {
		var err error
		password, err = LoadPasswordFromFile(
			s.cfg.Wallet.PasswordFile,
		)
		if err != nil {
			s.log.WarnS(ctx, "Failed to read wallet password file",
				err,
			)

			return nil
		}

		ok = true
	}

	if !ok {
		s.log.InfoS(
			ctx, "Wallet found but no password available, "+
				"awaiting UnlockWallet RPC",
		)

		return nil
	}

	s.log.InfoS(ctx, "Auto-unlocking lwwallet")

	// The zero birthday is inert on this path: a nil seed opens the
	// existing database, and btcwallet only reads the birthday on the
	// create branch.
	if err := s.startLwwallet(
		ctx, nil, password, time.Time{},
	); err != nil {

		s.log.ErrorS(ctx, "Failed to start lwwallet", err)
	}

	return nil
}

// startLwwallet creates and starts the lightweight wallet. A non-nil
// seed creates a new wallet database encrypted under the given
// password; a nil seed opens the existing database, with the password
// checked against the private passphrase it was created with. On
// success it populates s.lwWallet and marks the wallet as ready.
//
//nolint:contextcheck // wallet backend owns lifecycle after daemon startup
func (s *Server) startLwwallet(ctx context.Context, seed []byte,
	walletPassword []byte, birthday time.Time) error {

	networkDir := s.cfg.NetworkDir()

	pollInterval := s.cfg.Wallet.PollInterval
	if pollInterval == 0 {
		pollInterval = DefaultEsploraPollInterval
	}

	recoveryWindow := s.cfg.Wallet.RecoveryWindow
	if recoveryWindow == 0 {
		recoveryWindow = DefaultRecoveryWindow
	}

	w, err := lwwallet.New(lwwallet.Config{
		Seed:           seed,
		WalletPassword: walletPassword,
		Birthday:       birthday,
		EsploraURL:     s.cfg.Wallet.EsploraURL,
		ChainParams:    s.chainParams,
		PollInterval:   pollInterval,
		RecoveryWindow: recoveryWindow,
		DBDir:          networkDir,
		DBBackend:      s.cfg.Wallet.DBBackend,
		Log:            fn.Some(s.subLogger(lwwallet.Subsystem)),
	})
	if err != nil {
		return fmt.Errorf("create lwwallet: %w", err)
	}

	if err := w.Start(); err != nil {
		return fmt.Errorf("start lwwallet: %w", err)
	}

	s.lwWallet = fn.Some(w)
	s.refreshProofKeyBackend()

	// Wire up the chain backend reference if it was deferred at
	// startup because the wallet was not yet available. The wallet's
	// chain backend was already started inside w.Start() above
	// (lwwallet.Wallet.Start calls chainBackend.Start as part of its
	// startup sequence). Calling Start a second time here would
	// subscribe to the shared TipPoller again and spawn a duplicate
	// handleTipEvents goroutine, which would double block-epoch
	// notifications and confirmation/spend re-checks.
	if s.chainBackend == nil {
		s.chainBackend = w.ChainBackend()
	}

	// Refresh the RPC clients once the wallet is available so the
	// indexer client picks up the wallet-backed identity key and signer
	// before any deferred wallet-dependent actors start.
	if s.runtime != nil {
		s.initRPCClients(ctx)
	}

	s.log.InfoS(ctx, "Lightweight wallet started")

	s.markWalletReady()

	return nil
}

// tryAutoUnlockBtcwallet attempts to initialize the btcwallet+neutrino
// backend at startup without user interaction. It follows the same
// pattern as tryAutoUnlockLwwallet: check for a seed in the
// environment, then probe for an existing wallet database to open
// with a password.
//
// Neutrino is started eagerly before checking for a wallet seed so
// that P2P peer connection and header sync can proceed in parallel
// while the daemon waits for the InitWallet or UnlockWallet RPC.
// The pre-started service is stored in s.neutrinoSvc and reused by
// startBtcwallet when the seed becomes available. As with
// tryAutoUnlockLwwallet, only a failed wallet database probe and a
// refused env-seed password are returned.
func (s *Server) tryAutoUnlockBtcwallet(ctx context.Context) error {
	// Start neutrino early so it can connect to P2P peers and
	// sync headers while we wait for the wallet seed. This
	// dramatically reduces the time startBtcwallet needs when
	// the UnlockWallet RPC finally arrives.
	if err := s.preStartNeutrino(ctx); err != nil {
		s.log.ErrorS(ctx,
			"Failed to pre-start neutrino service", err)

		// Non-fatal: startBtcwallet will create its own
		// neutrino service if s.neutrinoSvc is nil.
	}

	// Check for a raw seed in the environment (dev/CI path).
	envSeed, err := LoadSeedFromEnv()
	if err != nil {
		s.log.WarnS(ctx,
			"Invalid seed in environment variable", err)

		return nil
	}

	// Probe for an existing wallet database. This decides between
	// the create path (seed required) and the open path (password
	// only).
	//
	// A failed probe stops startup. Without an answer the daemon
	// would come up with no wallet, and a host that onboards whenever
	// it sees that state would hand the user a fresh seed for a
	// directory that may well hold a funded wallet, such as one
	// written by the other database backend.
	exists, err := s.selfManagedWalletExists(ctx)
	if err != nil {
		return fmt.Errorf("probe wallet database: %w", err)
	}

	// Any existing database means the wallet is at least Locked, so
	// a failed auto-unlock below leaves UnlockWallet as the recovery
	// path rather than wedging the daemon in None.
	if exists {
		s.walletState.Store(int32(WalletStateLocked))
	}

	if envSeed != nil {
		s.log.InfoS(ctx,
			"Loaded seed from environment variable")
		defer zeroBytes(envSeed[:])

		// The env-seed path is create-or-open: the first run
		// creates the wallet database, later runs open it. The
		// database passphrase comes from the password env var
		// when set, else an insecure dev-only fallback.
		seed := envSeed[:]
		if exists {
			seed = nil
		}

		password, err := envSeedWalletPassword(
			ctx, s.log, s.cfg.Network, s.cfg.AllowInsecureMainnet,
		)
		if err != nil {
			return err
		}

		// A raw hex seed carries no birthday, so without an
		// explicit one btcwallet resolves the birthday block to
		// genesis and scans the whole chain. Unlike the lwwallet
		// sibling there is no address index to recover the real
		// start height from here, so the operator has to supply
		// it. Unset stays genesis-anchored: slow, never wrong.
		birthday, err := LoadSeedBirthdayFromEnv()
		if err != nil {
			s.log.ErrorS(ctx, "Invalid seed birthday", err)

			return nil
		}

		if err := s.startBtcwallet(
			ctx, seed, password, birthday,
		); err != nil {

			s.log.ErrorS(
				ctx,
				"Failed to start btcwallet from env seed",
				err,
			)

			return nil
		}

		return nil
	}

	if !exists {
		s.log.InfoS(
			ctx, "No wallet found, awaiting InitWallet RPC",
		)

		s.walletState.Store(int32(WalletStateNone))

		return nil
	}

	// A wallet database exists (state already marked Locked above).
	// Try to find a password for auto-unlock.
	password, ok := LoadPasswordFromEnv()
	if !ok && s.cfg.Wallet.PasswordFile != "" {
		var err error
		password, err = LoadPasswordFromFile(
			s.cfg.Wallet.PasswordFile,
		)
		if err != nil {
			s.log.WarnS(ctx, "Failed to read wallet password file",
				err,
			)

			return nil
		}

		ok = true
	}

	if !ok {
		s.log.InfoS(
			ctx, "Wallet found but no password available, "+
				"awaiting UnlockWallet RPC",
		)

		return nil
	}

	s.log.InfoS(ctx, "Auto-unlocking btcwallet")

	// The zero birthday is inert on this path: a nil seed opens the
	// existing database, and btcwallet only reads the birthday on the
	// create branch.
	if err := s.startBtcwallet(
		ctx, nil, password, time.Time{},
	); err != nil {

		s.log.ErrorS(ctx,
			"Failed to start btcwallet", err)
	}

	return nil
}

// preStartNeutrino creates and starts the neutrino chain service
// early so it can begin P2P peer connection and header/filter sync
// while the daemon waits for a wallet seed. The started service is
// stored in s.neutrinoSvc for reuse by startBtcwallet.
func (s *Server) preStartNeutrino(ctx context.Context) error {
	walletLog := s.subLogger(btcwbackend.Subsystem)

	neutrinoDataDir := s.cfg.Wallet.BtcwalletDataDir
	if neutrinoDataDir == "" {
		neutrinoDataDir = s.cfg.NetworkDir()
	}

	var neutrinoOpts []btcwbackend.NeutrinoServiceOption
	if s.cfg.Wallet.DisableGlobalLoggers {
		neutrinoOpts = append(
			neutrinoOpts,
			btcwbackend.WithoutGlobalDependencyLoggers(),
		)
	}

	svc, err := btcwbackend.NewNeutrinoService(
		neutrinoDataDir, s.chainParams, s.cfg.Wallet.BtcwalletPeers,
		s.cfg.Wallet.BtcwalletAddPeers, s.cfg.Wallet.PersistFilters,
		s.cfg.Wallet.BtcwBlockSource, s.cfg.Wallet.BtcwFilterSource,
		walletLog, neutrinoOpts...,
	)
	if err != nil {
		return fmt.Errorf("create neutrino service: %w", err)
	}

	if err := svc.Start(ctx); err != nil {
		return fmt.Errorf("start neutrino service: %w", err)
	}

	s.neutrinoSvc = fn.Some(svc)
	s.log.InfoS(ctx,
		"Neutrino service pre-started for P2P sync")

	return nil
}

// startBtcwallet creates and starts the neutrino-backed wallet. A
// non-nil seed creates a new wallet database encrypted under the given
// password; a nil seed opens the existing database, with the password
// checked against the private passphrase it was created with. If a
// neutrino service was pre-started via preStartNeutrino, it is reused;
// otherwise a new one is created. On success it populates s.btcwWallet
// and marks the wallet as ready.
//
//nolint:contextcheck // wallet backend owns lifecycle after daemon startup
func (s *Server) startBtcwallet(ctx context.Context, seed []byte,
	walletPassword []byte, birthday time.Time) error {

	networkDir := s.cfg.NetworkDir()

	recoveryWindow := s.cfg.Wallet.RecoveryWindow
	if recoveryWindow == 0 {
		recoveryWindow = DefaultRecoveryWindow
	}

	cfg := btcwbackend.Config{
		Config: walletcore.Config{
			Seed:           seed,
			WalletPassword: walletPassword,
			Birthday:       birthday,
			ChainParams:    s.chainParams,
			RecoveryWindow: recoveryWindow,
			DBDir:          networkDir,
			Log: fn.Some(
				s.subLogger(btcwbackend.Subsystem),
			),
		},
		NeutrinoDataDir:      s.cfg.Wallet.BtcwalletDataDir,
		ConnectPeers:         s.cfg.Wallet.BtcwalletPeers,
		AddPeers:             s.cfg.Wallet.BtcwalletAddPeers,
		BlockHeadersSource:   s.cfg.Wallet.BtcwBlockSource,
		FilterHeadersSource:  s.cfg.Wallet.BtcwFilterSource,
		FeeURL:               s.cfg.Wallet.FeeURL,
		PackageSubmitter:     s.cfg.PackageSubmitter,
		PersistFilters:       s.cfg.Wallet.PersistFilters,
		DisableGlobalLoggers: s.cfg.Wallet.DisableGlobalLoggers,
	}

	// Reuse the pre-started neutrino service if available.
	// Otherwise, create a new one (fallback for callers that
	// skip preStartNeutrino).
	var (
		w   *btcwbackend.Wallet
		err error
	)
	if s.neutrinoSvc.IsSome() {
		svc := s.neutrinoSvc.UnsafeFromSome()
		w, err = btcwbackend.NewWithNeutrino(cfg, svc)
	} else {
		w, err = btcwbackend.New(cfg)
	}
	if err != nil {
		return fmt.Errorf("create btcwallet: %w", err)
	}

	// Register the wallet and its chain backend before the blocking
	// Start() below. Start() now waits for neutrino to become current
	// before starting the block notifier, which can take tens of
	// seconds on a fresh daemon. If the daemon shuts down during that
	// wait, the deferred cleanup must be able to reach
	// ChainBackend.Stop() — the only thing that unblocks the wait — so
	// s.chainBackend has to be set first. w.ChainBackend() is valid
	// before Start(), and w.Start() starts this same backend internally.
	s.btcwWallet = fn.Some(w)
	if s.chainBackend == nil {
		s.chainBackend = w.ChainBackend()
	}

	if err := w.Start(); err != nil {
		return fmt.Errorf("start btcwallet: %w", err)
	}

	s.refreshProofKeyBackend()

	// Refresh the RPC clients once the wallet is available so the
	// indexer client picks up the wallet-backed identity key and
	// signer before any deferred wallet-dependent actors start.
	if s.runtime != nil {
		s.initRPCClients(ctx)
	}

	s.log.InfoS(
		ctx, "Neutrino-backed wallet started, waiting for initial "+
			"sync in background",
	)
	s.walletState.Store(int32(WalletStateSyncing))

	// Wait for btcwallet to fully sync with the chain before
	// marking the wallet ready. This includes the recovery scan
	// (when recoveryWindow > 0) which downloads and checks compact
	// block filters for all existing blocks. Without this wait,
	// the daemon would accept requests while btcwallet's chain
	// notification handler is blocked in syncWithChain, causing
	// newly mined blocks to be missed.
	//
	// The goroutine polls until sync completes or the daemon
	// shuts down. We use s.walletReady as the success signal
	// (closed by markWalletReady) and a server-scoped quit
	// channel so the goroutine doesn't outlive the daemon.
	//
	// We must NOT use the caller's ctx here: the RPC context
	// is cancelled when the handler returns, but the sync
	// goroutine must outlive the RPC. Instead, we select on
	// the server's runCtx (the context passed to Run, which
	// lives until daemon shutdown).
	runCtx := s.runCtx
	go func() {
		ticker := time.NewTicker(500 * time.Millisecond)
		defer ticker.Stop()

		logInterval := 30 * time.Second
		lastLog := time.Now()

		for {
			select {
			case <-runCtx.Done():
				return

			case <-ticker.C:
			}

			synced, bestTimestamp, err := w.IsSynced()
			if err != nil {
				continue
			}

			if !synced {
				if time.Since(lastLog) >= logInterval {
					s.log.InfoS(
						runCtx, "Waiting for "+
							"neutrino wallet sync",
					)
					lastLog = time.Now()
				}

				continue
			}

			height, _, hErr := w.ChainBackend().BestBlock(
				runCtx,
			)
			if hErr != nil || height == 0 {
				continue
			}

			s.log.InfoS(runCtx,
				"Neutrino initial sync complete",
				slog.Int("height",
					int(height)),
				slog.Int64("best_time",
					bestTimestamp),
			)

			s.markWalletReady()

			return
		}
	}()

	return nil
}

// registerChainSourceActor creates and registers the chain source
// actor with the current s.chainBackend. The caller must ensure
// s.chainBackend is non-nil before calling this.
func (s *Server) registerChainSourceActor(
	ctx context.Context) actor.ActorRef[
	chainsource.ChainSourceMsg, chainsource.ChainSourceResp,
] {

	chainActor := chainsource.NewChainSourceActor(
		chainsource.ChainSourceConfig{
			Backend: s.chainBackend,
			System:  s.actorSystem,
			// Enable height-based Done synthesis at the default
			// safety depth. Without this, conf/spend sub-actors
			// driven through lndclient (whose Done channel is
			// allocated-but-never-written) would never receive a
			// finality signal, and reorg-aware consumers like
			// txconfirm would leak watch state forever.
			FinalityDepth: chainsource.DefaultFinalityDepth,
			OnFatal:       fn.Some(s.signalFatal),
		},
	)

	ref := actor.RegisterWithSystem(
		s.actorSystem, "chain-source", chainsource.ChainSourceKey,
		chainActor,
	)

	s.log.InfoS(ctx, "Chain source actor registered")

	return ref
}

// lndFeeEstimator builds the chain fee estimator for the lnd wallet backend.
// By default it returns the WalletKit-backed estimator with last-good fallback.
// When the mempool.space provider is enabled, it instead returns a
// minimum-selecting estimator composed over a fail-fast WalletKit estimator and
// a mempool.space estimator, so the lower of the two live rates wins.
func (s *Server) lndFeeEstimator(ctx context.Context,
	walletKit lndclient.WalletKitClient) (chainfee.Estimator, error) {

	if !s.cfg.MempoolSpaceFeeEnabled() {
		return chainbackends.NewLndClientFeeEstimator(walletKit)
	}

	// Inside the selector the WalletKit child must fail fast: a stale
	// fallback rate could otherwise beat the mempool.space live estimate.
	walletKitEst, err := chainfees.NewWalletKitEstimator(
		walletKit, s.subLogger(chainbackends.LndClientSubsystem),
	)
	if err != nil {
		return nil, fmt.Errorf("create walletkit fee estimator: %w",
			err)
	}

	mempoolEst, err := chainfees.NewMempoolSpaceEstimator(
		chainfees.MempoolSpaceConfig{
			URL:    s.cfg.MempoolSpaceFeeURL(),
			Params: s.chainParams,
			Log:    s.subLogger(chainfees.Subsystem),
		},
	)
	if err != nil {
		return nil, fmt.Errorf("create mempool.space fee estimator: %w",
			err)
	}

	estimator, err := chainfees.NewMinEstimator(
		s.subLogger(chainfees.Subsystem),
		chainfees.NamedEstimator{
			Name:      "walletkit",
			Estimator: walletKitEst,
		},
		chainfees.NamedEstimator{
			Name:      "mempoolspace",
			Estimator: mempoolEst,
		},
	)
	if err != nil {
		return nil, fmt.Errorf("create min fee estimator: %w", err)
	}

	s.log.InfoS(
		ctx, "mempool.space fee provider enabled; lnd fee "+
			"estimator selects the minimum of the local and "+
			"mempool.space rates",
	)

	return estimator, nil
}

// initChainBackend creates and starts the chain backend appropriate
// for the configured wallet type. In lnd mode it uses the lndclient
// chain notifier and fee estimator. In lwwallet mode it uses the
// lwwallet's Esplora-backed chain backend.
func (s *Server) initChainBackend(ctx context.Context) error {
	// alreadyStarted tracks whether the chain backend was
	// obtained from an already-running lwwallet, in which case
	// we must not call Start() again (it is not idempotent and
	// would create duplicate polling loops).
	var alreadyStarted bool

	switch s.cfg.Wallet.Type {
	case WalletTypeLnd:
		lndSvc := s.lnd.UnsafeFromSome()
		notifier := chainbackends.NewLndClientChainNotifier(
			chainbackends.LndClientChainNotifierConfig{
				LND:     &lndSvc.LndServices,
				OnFatal: fn.Some(s.signalFatal),
				Log: fn.Some(
					s.subLogger(
						chainbackends.
							LndClientSubsystem,
					),
				),
			},
		)
		feeEstimator, err := s.lndFeeEstimator(ctx, lndSvc.WalletKit)
		if err != nil {
			return fmt.Errorf("create lnd fee estimator: %w", err)
		}
		backend := chainbackends.NewLNDBackend(
			notifier, feeEstimator,
			chainbackends.NewLndClientTxBroadcaster(
				lndSvc.WalletKit,
			),
		)
		backend.Log = fn.Some(s.subLogger(chainbackends.Subsystem))

		// Wire v3 CPFP package relay. An explicitly injected submitter
		// (bitcoind) takes precedence; otherwise relay through lnd's
		// own WalletKit.SubmitPackage so an lnd-backed daemon needs no
		// separate bitcoind RPC or Esplora endpoint to broadcast its
		// zero-fee unilateral-exit parents (wavelength#590/#678).
		switch {
		case s.cfg.PackageSubmitter != nil:
			backend.SetPackageSubmitter(s.cfg.PackageSubmitter)

		default:
			backend.SetPackageSubmitter(
				lndsubmitter.New(lndSvc.WalletKit),
			)
		}

		s.chainBackend = backend

	case WalletTypeLwwallet:
		// If the lwwallet is already started (auto-unlock
		// succeeded), use its chain backend. Otherwise defer
		// chain backend creation to startLwwallet so that the
		// wallet's TipPoller, EsploraClient, and ChainBackend
		// are all owned by the wallet — running a standalone
		// EsploraClient + TipPoller here in the interactive-
		// unlock path would silently double the Esplora call
		// rate and pin s.chainBackend to an orphan that the
		// wallet never replaces.
		if s.lwWallet.IsSome() {
			w := s.lwWallet.UnsafeFromSome()
			s.chainBackend = w.ChainBackend()
			alreadyStarted = true
		} else {

			// Defer chain backend start to startLwwallet.
			// Skip the Start() call below; mirrors the
			// btcwallet path. The chain source actor
			// registration in Run is also deferred via
			// the same chainBackend == nil check.
			return nil
		}

	case WalletTypeBtcwallet:
		// If the btcwallet is already started (auto-unlock
		// succeeded), use its chain backend. Otherwise the
		// chain backend will be initialized in
		// startBtcwallet when the wallet is created via
		// InitWallet/UnlockWallet RPC, since neutrino
		// requires the full service to be running.
		if s.btcwWallet.IsSome() {
			w := s.btcwWallet.UnsafeFromSome()
			s.chainBackend = w.ChainBackend()
			alreadyStarted = true
		} else {

			// Defer chain backend start to
			// startBtcwallet. Skip the Start() call
			// below.
			return nil
		}

	default:
		return fmt.Errorf("unknown wallet type %q", s.cfg.Wallet.Type)
	}

	if !alreadyStarted {
		if err := s.chainBackend.Start(); err != nil {
			return fmt.Errorf("unable to start chain backend: %w",
				err)
		}
	}

	s.log.InfoS(ctx, "Chain backend started",
		"type", s.cfg.Wallet.Type)

	return nil
}

// startWalletDependentActors initializes and registers the wallet,
// round, and OOR actors. This is called either synchronously during
// startup (when the wallet is immediately ready) or asynchronously
// after an InitWallet/UnlockWallet RPC in lwwallet mode.
func (s *Server) startWalletDependentActors(ctx context.Context,
	chainSourceRef actor.ActorRef[
		chainsource.ChainSourceMsg, chainsource.ChainSourceResp,
	],
	timeoutRef actor.TellOnlyRef[timeout.Msg]) error {

	// -------------------------------------------------------
	// 9. Register the wallet (boarding) actor.
	// -------------------------------------------------------
	walletRef, err := s.initWalletActor(ctx, chainSourceRef)
	if err != nil {
		return err
	}
	s.walletRef = fn.Some(walletRef)

	// -------------------------------------------------------
	// 10. Start the VTXO manager before the round actor so
	//     the manager ref can be passed directly in the round
	//     config, avoiding a post-Start mutation.
	// -------------------------------------------------------
	if err := s.ensureLocalVTXOManager(ctx, chainSourceRef); err != nil {
		return err
	}
	vtxoManagerRef := s.vtxoMgrRef.UnsafeFromSome()

	roundVTXOManager := actor.NewMapInputRef(
		vtxoManagerRef, mapRoundVTXOManagerMsg,
	)

	// -------------------------------------------------------
	// 11. Register the round client actor.
	// -------------------------------------------------------
	_, err = s.initRoundActor(
		ctx, chainSourceRef, walletRef, timeoutRef, roundVTXOManager,
	)
	if err != nil {
		return err
	}

	// Apply the already-synchronized chain tip only after the round actor
	// is available. This lets VTXOs that expired while the client was
	// offline enter the ordinary refresh flow without racing the round
	// service during actor recovery.
	if err := s.reconcileVTXOExpiry(ctx, vtxoManagerRef); err != nil {
		s.log.WarnS(ctx, "Failed to reconcile VTXO expiry", err)
	}

	// -------------------------------------------------------
	// 12. Register the unilateral-exit subsystem.
	// -------------------------------------------------------
	if s.unrollRegistry == nil {
		if err := s.initUnrollSubsystem(
			ctx, chainSourceRef,
		); err != nil {
			return err
		}
	}

	// -------------------------------------------------------
	// 13. Resume persisted boarding sweeps now that txconfirm has
	//     registered with the receptionist. Asking from here (not
	//     from inside wallet.Ark.Start) closes the race where the
	//     wallet would otherwise dispatch its own resume before
	//     txconfirm.LookupRef can resolve, silently orphaning every
	//     in-flight sweep across the restart boundary.
	// -------------------------------------------------------
	if err := s.resumeBoardingSweeps(ctx, walletRef); err != nil {
		s.log.WarnS(ctx, "Failed to resume persisted boarding sweeps",
			err,
		)
	}

	// -------------------------------------------------------
	// 14. Register the OOR client actor.
	// -------------------------------------------------------
	if err := s.initOORActor(ctx, vtxoManagerRef); err != nil {
		return err
	}

	// -------------------------------------------------------
	// 14b. Start the credit durable-actor subsystem when the swap
	// runtime published its credit bridges. By this point both the
	// actor infrastructure and cfg.Swap.* (populated by the swap
	// subserver registrar above) are ready.
	// -------------------------------------------------------
	if err := s.initCreditRegistry(ctx); err != nil {
		return err
	}

	s.log.InfoS(ctx, "Wallet-dependent actors started")

	return nil
}

// reconcileVTXOExpiry asks the VTXO manager to apply the current chain tip to
// all actors recovered during startup. Failure is non-fatal because ordinary
// block subscriptions continue to drive expiry after startup.
func (s *Server) reconcileVTXOExpiry(ctx context.Context,
	managerRef actor.ActorRef[vtxo.ManagerMsg, vtxo.ManagerResp]) error {

	_, err := vtxo.ReconcileExpiry(ctx, managerRef)
	if err != nil {
		return fmt.Errorf("ask VTXO expiry reconcile: %w", err)
	}

	return nil
}

// replayPendingIntents Asks the wallet actor to replay any persisted user
// intent (Board, SendOnChain, ...) across daemon restart. Called once during
// startup, after the round-client actor has registered and authenticated
// operator terms have replaced the anonymous bootstrap snapshot, so the
// wallet's replayers can resolve the round actor without racing and size a
// recovered Board from the caller's effective policy.
//
// A failure here does not block daemon startup: a fresh RPC by the
// user overwrites the pending intents, and a future restart re-tries
// the replay. Returning the error lets the caller decide whether to
// surface it.
func (s *Server) replayPendingIntents(ctx context.Context,
	walletRef actor.ActorRef[wallet.WalletMsg, wallet.WalletResp]) error {

	future := walletRef.Ask(ctx, &wallet.ReplayPendingIntentsRequest{})
	result := future.Await(ctx)
	if result.IsErr() {
		return fmt.Errorf("ask replay pending intents: %w",
			result.Err())
	}

	return nil
}

// resumeBoardingSweeps Asks the wallet actor to re-arm chainsource spend
// watches and re-submit each persisted pending boarding sweep to the
// txconfirm broadcaster. Called once during startup, after both the wallet
// actor and the txconfirm broadcaster are registered, so the wallet's
// resume handler can resolve txconfirm via the receptionist without
// racing.
//
// A failure here does not block daemon startup: the resume handler logs
// per-sweep failures and the operator can issue a fresh sweep RPC if
// recovery is needed. Returning the error lets the caller decide whether
// to surface it.
func (s *Server) resumeBoardingSweeps(ctx context.Context,
	walletRef actor.ActorRef[wallet.WalletMsg, wallet.WalletResp]) error {

	future := walletRef.Ask(ctx, &wallet.ResumeBoardingSweepsRequest{})
	result := future.Await(ctx)
	if result.IsErr() {
		return fmt.Errorf("ask resume boarding sweeps: %w",
			result.Err())
	}

	return nil
}

// startMailboxIngress starts mailbox ingress once all actor dispatch targets
// have been registered.
func (s *Server) startMailboxIngress(ctx context.Context) error {
	if s.cfg != nil && s.cfg.HostDrivenIngress {
		if !s.cfg.DurableRoundRuntime {
			return fmt.Errorf("host-driven ingress requires " +
				"durable round runtime")
		}
		s.setServerConnected(false)

		return nil
	}

	// Mark connected BEFORE starting ingress. An incompatibility that lands
	// concurrently (e.g. the ingress loop immediately hits a permanent
	// version error) invokes the compatibility callback, which writes
	// server_connected=false. Because that write necessarily happens after
	// this unconditional true, the false always wins and we never leave a
	// stale "connected" after an incompatibility. On a synchronous start
	// failure we clear it back to false ourselves.
	s.setServerConnected(true)

	if err := s.runtime.StartIngress(ctx); err != nil {
		s.setServerConnected(false)

		return fmt.Errorf("start serverconn ingress: %w", err)
	}

	return nil
}

// applyDebugLevel parses the DebugLevel config string and applies it to
// the log manager. A bare level like "info" sets all subsystems globally.
// A comma-separated list like "ROND=debug,OORC=trace,info" applies
// per-subsystem overrides on top of the global default. Parsing uses a
// two-pass approach: first the last bare value (without '=') is applied
// as the global default for all subsystems, then per-subsystem overrides
// are applied. This ensures ordering does not matter — "ROND=debug,info"
// and "info,ROND=debug" produce the same result.
func (s *Server) applyDebugLevel() error {
	debugLevel := s.cfg.DebugLevel
	if debugLevel == "" {
		debugLevel = DefaultDebugLevel
	}

	// Check if this is a simple global level (no commas, no '=').
	if !strings.Contains(debugLevel, ",") &&
		!strings.Contains(debugLevel, "=") {

		_, ok := btclog.LevelFromString(debugLevel)
		if !ok {
			return fmt.Errorf("unknown log level %q", debugLevel)
		}

		s.logManager.SetLogLevels(debugLevel)

		return nil
	}

	// Two-pass parse of comma-separated subsystem=level pairs.
	// Pass 1 finds the last bare level (global default) and
	// validates all entries. Pass 2 applies per-subsystem
	// overrides on top of the global default, ensuring that
	// "ROND=debug,info" and "info,ROND=debug" behave identically.
	parts := strings.Split(debugLevel, ",")

	type subsystemLevel struct {
		subsystem string
		level     string
	}

	var (
		globalLevel string
		overrides   []subsystemLevel
	)

	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}

		if !strings.Contains(part, "=") {
			// Bare level — candidate for global default.
			_, ok := btclog.LevelFromString(part)
			if !ok {
				return fmt.Errorf("unknown log level %q", part)
			}

			globalLevel = part

			continue
		}

		// Subsystem=level pair.
		kv := strings.SplitN(part, "=", 2)
		if len(kv) != 2 {
			return fmt.Errorf("malformed debug level %q", part)
		}

		subsystem := strings.TrimSpace(kv[0])
		level := strings.TrimSpace(kv[1])

		_, ok := btclog.LevelFromString(level)
		if !ok {
			return fmt.Errorf("unknown log level %q for "+
				"subsystem %q", level, subsystem)
		}

		overrides = append(overrides, subsystemLevel{
			subsystem: subsystem,
			level:     level,
		})
	}

	// Apply global default first so it doesn't clobber
	// per-subsystem overrides.
	if globalLevel != "" {
		s.logManager.SetLogLevels(globalLevel)
	}

	for _, o := range overrides {
		s.logManager.SetLogLevel(o.subsystem, o.level)
	}

	return nil
}

// connectLnd establishes a connection to the lnd node using the lndclient
// SDK. The call blocks until lnd is fully synced and the wallet is unlocked.
func (s *Server) connectLnd(ctx context.Context) (*lndclient.GrpcLndServices,
	error) {

	network, err := networkToLndclient(s.cfg.Network)
	if err != nil {
		return nil, err
	}

	rpcTimeout := s.cfg.Lnd.RPCTimeout
	if rpcTimeout == 0 {
		rpcTimeout = DefaultRPCTimeout
	}

	return lndclient.NewLndServices(&lndclient.LndServicesConfig{
		LndAddress:            s.cfg.Lnd.Host,
		Network:               network,
		CustomMacaroonPath:    s.cfg.Lnd.MacaroonPath,
		TLSPath:               s.cfg.Lnd.TLSPath,
		BlockUntilChainSynced: true,
		BlockUntilUnlocked:    true,
		CallerCtx:             ctx,
		RPCTimeout:            rpcTimeout,
	})
}

// operatorKeepaliveParams bounds how long the operator connection can sit on
// a network path that silently drops packets (a stale conntrack entry after
// the operator restarts, a NAT timeout, etc.) before gRPC notices and
// re-dials. Without an explicit keepalive, grpc-go never pings an idle
// connection, so a peer that vanishes without sending a TCP RST can leave the
// channel reporting READY indefinitely while every RPC on it hangs.
var operatorKeepaliveParams = keepalive.ClientParameters{
	Time:                30 * time.Second,
	Timeout:             10 * time.Second,
	PermitWithoutStream: true,
}

// dialServer establishes a gRPC connection to the ark operator's mailbox
// edge server. When TLSCertPath is set, the connection uses a custom cert
// pool anchored to that certificate. When Insecure is set, TLS is disabled
// entirely (for regtest/development only).
func (s *Server) dialServer() (*grpc.ClientConn, error) {
	dialOpts := []grpc.DialOption{
		grpc.WithKeepaliveParams(operatorKeepaliveParams),
	}

	// Instrument the operator connection with client-side gRPC metrics
	// (per-method request count, error rate, handling-time histograms).
	// The shared GRPCClientMetrics collector is registered with the
	// Prometheus registry only when the metrics server is enabled, but
	// the interceptors are always installed: an unregistered collector
	// simply accumulates samples nobody scrapes, so this keeps the dial
	// path uniform without coupling it to the metrics opt-in.
	dialOpts = append(
		dialOpts,
		grpc.WithChainUnaryInterceptor(
			metrics.GRPCClientMetrics.UnaryClientInterceptor(),
		),
		grpc.WithChainStreamInterceptor(
			metrics.GRPCClientMetrics.StreamClientInterceptor(),
		),
	)

	clientCerts, err := s.serverClientTLSCerts()
	if err != nil {
		return nil, err
	}

	switch {
	case s.cfg.Server.Insecure:
		dialOpts = append(
			dialOpts,
			grpc.WithTransportCredentials(
				insecure.NewCredentials(),
			),
		)

	case s.cfg.Server.TLSCertPath != "":
		certBytes, err := os.ReadFile(s.cfg.Server.TLSCertPath)
		if err != nil {
			return nil, fmt.Errorf("unable to read server TLS "+
				"cert: %w", err)
		}

		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(certBytes) {
			return nil, fmt.Errorf("unable to parse server TLS "+
				"cert at %s", s.cfg.Server.TLSCertPath)
		}

		creds := credentials.NewTLS(&tls.Config{
			RootCAs:      pool,
			Certificates: clientCerts,
			MinVersion:   tls.VersionTLS12,
		})
		dialOpts = append(
			dialOpts, grpc.WithTransportCredentials(creds),
		)

	default:
		// Use the system certificate pool when no explicit cert
		// is provided.
		creds := credentials.NewTLS(&tls.Config{
			Certificates: clientCerts,
			MinVersion:   tls.VersionTLS12,
		})
		dialOpts = append(
			dialOpts, grpc.WithTransportCredentials(creds),
		)
	}

	if s.cfg.Server.MacaroonPath != "" {
		macaroonOpt, err := rpcauth.DialOptionFromFile(
			s.cfg.Server.MacaroonPath,
		)
		if err != nil {
			return nil, err
		}

		dialOpts = append(dialOpts, macaroonOpt)
	}

	return grpc.NewClient(s.cfg.ArkServerAddress(), dialOpts...)
}

// newMailboxEdge creates a MailboxServiceClient from the established server
// connection. The runtime uses this to send and pull envelopes through the
// operator's mailbox edge service.
func (s *Server) newMailboxEdge() mailboxpb.MailboxServiceClient {
	if s.mailboxClient != nil {
		if s.cfg.MailboxEdgeFactory != nil {
			return s.cfg.MailboxEdgeFactory(
				s.serverConn, s.mailboxClient,
			)
		}

		return s.mailboxClient
	}

	// A raw client here would reach the operator with no x-mailbox-auth-sig
	// header, which is exactly what an operator running requiredirectauth
	// rejects. connectOperatorClients already wraps the client it builds,
	// and it runs before this on every production path, so this arm is
	// latent today; wrapping it too means a future caller that reaches
	// newMailboxEdge with no mailboxClient set cannot silently lose the
	// header.
	base := serverconn.NewAuthenticatedMailboxClient(
		mailboxpb.NewMailboxServiceClient(s.serverConn),
		s.mailboxAuthSigner(),
	)
	if s.cfg.MailboxEdgeFactory != nil {
		return s.cfg.MailboxEdgeFactory(s.serverConn, base)
	}

	return base
}

// buildRPCDispatchers creates the dispatcher map for inbound envelopes.
// KIND_REQUEST envelopes are bridged to the local ServeMux (e.g.,
// DaemonService.GetInfo). KIND_EVENT envelopes for server-push OOR responses
// are routed to the OOR actor via the EventRouter and service key lookup.
//
// It also returns the set of routes that must be dispatched outside the
// ingress loop's folded write transaction. Every route bridged to the ServeMux
// belongs in that set: those dispatchers answer over the network via
// Edge.Send, so leaving one out would hold the SQLite writer lock (or a
// SERIALIZABLE Postgres snapshot) open across a round trip to the operator.
func (s *Server) buildRPCDispatchers(edge mailboxpb.MailboxServiceClient) (
	map[mailboxrpc.ServiceMethod]serverconn.EnvelopeDispatcher,
	serverconn.RouteSet) {

	// Create a catch-all dispatcher that routes any inbound
	// KIND_REQUEST to the ServeMux. We register one entry per
	// known service/method pair so the ingress loop's dispatch
	// table matches.
	dispatch := func(
		ctx context.Context, env *mailboxpb.Envelope,
	) error {

		return s.handleInboundRPC(ctx, edge, env)
	}

	// Build event-based dispatch routes for server-push events
	// that target durable actors via service key lookup.
	eventRouter := s.buildEventRoutes()

	// Start with the event router's dispatch map, then layer
	// on the RPC dispatch entries.
	dispatchers := eventRouter.AsDispatcherMap()

	// Register each mux-bridged route in both maps at once so a future
	// route cannot pick up the dispatcher without also being marked
	// non-transactional.
	nonTxRoutes := make(serverconn.RouteSet)
	addMuxRoute := func(service, method string) {
		key := mailboxrpc.ServiceMethod{
			Service: service,
			Method:  method,
		}

		dispatchers[key] = dispatch
		nonTxRoutes[key] = struct{}{}
	}

	// DaemonService.GetInfo — server queries client status.
	addMuxRoute("waverpc.DaemonService", "GetInfo")

	// TODO(roasbeef): Add indexer and wallet service methods
	// here once their clients are initialized (e.g.,
	// WalletService.SignVTXO, RoundService.SubmitNonces).

	return dispatchers, nonTxRoutes
}

// buildEventRoutes registers typed event routes for server-push envelopes.
// Each route maps a (service, method) pair to a durable actor via the
// EventRouter, which handles proto deserialization, domain adaptation, and
// durable Tell delivery.
func (s *Server) buildEventRoutes() *serverconn.EventRouter {
	router := serverconn.NewEventRouter(s.actorSystem)

	s.registerOOREventRoutes(router)
	s.registerRoundEventRoutes(router)
	s.registerIncomingVTXOEventRoute(router)

	return router
}

// registerIncomingVTXOEventRoute registers the IncomingVTXO push event
// route. When the server publishes a VTXO_CREATED event for a round
// leaf matching a registered receive script, this route dispatches it
// to the incoming VTXO handler actor for materialization.
func (s *Server) registerIncomingVTXOEventRoute(
	router *serverconn.EventRouter) {

	vtxoKey := vtxo.IncomingVTXOServiceKey()

	serverconn.AddRoute(router, serverconn.EventRouteConfig[
		*vtxo.IncomingVTXOMsg, vtxo.IncomingVTXOResp,
	]{
		Service: arkServiceName,
		Method:  MethodIncomingVTXO,
		NewEvent: func() proto.Message {
			return &arkrpc.IncomingVTXOEvent{}
		},
		Key: vtxoKey,
		Adapt: func(p proto.Message) (*vtxo.IncomingVTXOMsg, error) {
			evt, ok := p.(*arkrpc.IncomingVTXOEvent)
			if !ok {
				// A malformed push never reaches the handler,
				// so count the failed receive here at the
				// boundary.
				s.emitMetric(
					context.Background(),
					&metrics.OORTransferReceivedMsg{
						Status: "failed",
					},
				)

				return nil,
					fmt.Errorf("expected "+
						"IncomingVTXOEvent, got %T", p)
			}

			// The "materialized" / handler-side "failed" outcomes
			// are emitted by the IncomingVTXOHandler itself, which
			// is the only place that knows whether the event was
			// relevant and the save succeeded. Counting here at
			// adapt time would report a materialization before the
			// handler verified ownership and persisted the VTXO.
			return &vtxo.IncomingVTXOMsg{
				Event: evt,
			}, nil
		},
	})
}

// oorSessionResolveKey maps a session-addressed OOR drive event to its
// per-session service key so the ingress fast path can tell it straight into
// the live session actor's durable mailbox, skipping the registry hop. Only
// DriveEventRequest fast-paths: admission messages (incoming hints) must
// always route through the registry, which owns the ownership gate and the
// self-transfer invariant; a fast-path miss (no live child) likewise falls
// back to the registry.
func oorSessionResolveKey(msg oor.OORDurableMsg) (
	actor.ServiceKey[oor.OORDurableMsg, oor.ActorResp], bool) {

	drive, ok := msg.(*oor.DriveEventRequest)
	if !ok {
		return actor.ServiceKey[oor.OORDurableMsg, oor.ActorResp]{},
			false
	}

	return oor.SessionServiceKey(drive.SessionID), true
}

// registerOOREventRoutes registers OOR mailbox service event routes with the
// EventRouter. When the server pushes SubmitPackage or FinalizePackage
// response events, the router decodes the oorpb proto, adapts it into a
// DriveEventRequest, and Tell's it to the OOR actor via service key -- the
// per-session fast path delivers straight to a live session's durable
// mailbox, with the durable registry as the admission fallback.
func (s *Server) registerOOREventRoutes(router *serverconn.EventRouter) { //nolint:funlen,ll
	oorKey := oor.NewServiceKey()
	limits := s.cfg.OORReceiveLimits()

	// SubmitPackage: server accepted the submit and returned co-signed
	// checkpoint PSBTs. Adapt into a DriveEventRequest carrying a
	// SubmitAcceptedEvent so the OOR FSM can advance.
	serverconn.AddRoute(router, serverconn.EventRouteConfig[
		oor.OORDurableMsg, oor.ActorResp,
	]{
		Service: oorpb.ServiceName,
		Method:  oorpb.MethodSubmitPackage,
		NewEvent: func() proto.Message {
			return &oorpb.SubmitPackageResponse{}
		},
		Key:        oorKey,
		ResolveKey: oorSessionResolveKey,
		Adapt: func(p proto.Message) (oor.OORDurableMsg, error) {
			resp, ok := p.(*oorpb.SubmitPackageResponse)
			if !ok {
				return nil, fmt.Errorf("expected "+
					"SubmitPackageResponse, got %T", p)
			}

			sessionID, ark, checkpoints, err :=
				oorpb.ParseSubmitPackageResponse(resp)

			// A typed server-side rejection (e.g.
			// OOR_REJECT_LINEAGE_TOO_LARGE) routes through the
			// FSM's existing OutboxErrorEvent path rather than
			// bubbling out as an Adapt error. The serverconn
			// ingress dispatcher aborts the batch on any Adapt
			// error and stalls the cursor on the offending
			// envelope, so a sticky rejection would replay
			// indefinitely. Emitting an OutboxErrorEvent with
			// Retryable=false advances the cursor cleanly and
			// drives the session to terminal Failed via the
			// existing handleOutboxError path, where the
			// wallet caller already routes on the typed cause.
			var rejected *oorpb.SubmitRejectedError
			if errors.As(err, &rejected) {
				const submitOutbox = "SendSubmitPackageRequest"

				// Route the typed code through the client
				// classifier so the session failure reason
				// carries the typed cause (lineage cap,
				// output policy, ...) rather than the raw
				// proto enum text. The classified error is
				// what GetOORSession / ListOORSessions
				// surface to the user as failure_reason.
				classified := oor.ClassifySubmitError(
					rejected,
				)

				// oorRejectRetry decides which typed rejections
				// are transient and re-driven after a delay;
				// the rest are terminal for the same submit
				// shape and drive the session to Failed.
				retryable, retryAfter := oorRejectRetry(
					classified,
				)

				return &oor.DriveEventRequest{
					SessionID: oor.SessionID(sessionID),
					Event: &oor.OutboxErrorEvent{
						OutboxType:  submitOutbox,
						Retryable:   retryable,
						RetryAfter:  retryAfter,
						ErrorReason: classified.Error(),
					},
				}, nil
			}
			if err != nil {
				return nil, fmt.Errorf("parse submit "+
					"response: %w", err)
			}

			return &oor.DriveEventRequest{
				SessionID: oor.SessionID(sessionID),
				Event: &oor.SubmitAcceptedEvent{
					SessionID: oor.SessionID(
						sessionID,
					),
					ArkPSBT:                 ark,
					CoSignedCheckpointPSBTs: checkpoints,
				},
			}, nil
		},
	})

	// FinalizePackage: server accepted the finalize. Adapt into a
	// DriveEventRequest carrying a FinalizeAcceptedEvent so the OOR
	// FSM can advance to the terminal Completed state.
	serverconn.AddRoute(router, serverconn.EventRouteConfig[
		oor.OORDurableMsg, oor.ActorResp,
	]{
		Service: oorpb.ServiceName,
		Method:  oorpb.MethodFinalizePackage,
		NewEvent: func() proto.Message {
			return &oorpb.FinalizePackageResponse{}
		},
		Key:        oorKey,
		ResolveKey: oorSessionResolveKey,
		Adapt: func(p proto.Message) (oor.OORDurableMsg, error) {
			resp, ok := p.(*oorpb.FinalizePackageResponse)
			if !ok {
				return nil, fmt.Errorf("expected "+
					"FinalizePackageResponse, got %T", p)
			}

			sessionID, err :=
				oorpb.ParseFinalizePackageResponse(resp)
			if err != nil {
				return nil, fmt.Errorf("parse finalize "+
					"response: %w", err)
			}

			return &oor.DriveEventRequest{
				SessionID: oor.SessionID(sessionID),
				Event:     &oor.FinalizeAcceptedEvent{},
			}, nil
		},
	})

	// ListVTXOsByScripts response: server returned authoritative incoming
	// metadata for a durable OOR receive session query.
	serverconn.AddEnvelopeRoute(router, serverconn.EnvelopeRouteConfig[
		oor.OORDurableMsg, oor.ActorResp,
	]{
		Service: "arkrpc.IndexerService",
		Method:  "ListVTXOsByScripts",
		NewEvent: func() proto.Message {
			return &arkrpc.ListVTXOsByScriptsResponse{}
		},
		Key:        oorKey,
		ResolveKey: oorSessionResolveKey,
		Adapt: func(env *mailboxpb.Envelope, p proto.Message) (
			oor.OORDurableMsg, error) {

			if env == nil || env.Rpc == nil {
				return nil, fmt.Errorf("incoming metadata " +
					"response envelope must be provided")
			}

			// This route is shared with live, in-memory unary
			// callers of ListVTXOsByScripts. By the time a response
			// reaches durable dispatch without the OOR metadata
			// correlation prefix it is either a stale response from
			// a prior process or a malformed metadata ID; in both
			// cases we consume and ack it so ingress can advance
			// rather than wedging on a response we cannot adapt.
			if !oor.IsIncomingMetadataCorrelationID(
				env.Rpc.CorrelationId,
			) {

				s.log.DebugS(context.Background(),
					"Acking response without OOR "+
						"correlation prefix",
					slog.String(
						"correlation_id",
						env.Rpc.CorrelationId,
					),
					slog.String("service", env.Rpc.Service),
					slog.String("method", env.Rpc.Method))

				return nil, serverconn.ErrEnvelopeHandled
			}

			sessionID, err := oor.ParseIncomingMetadataCorrelationID( //nolint:ll
				env.Rpc.CorrelationId,
			)
			if err != nil {
				return nil, err
			}

			if rpcErr := mailboxrpc.DecodeErrorHeaders(
				env.Headers,
			); rpcErr != nil {
				return &oor.DriveEventRequest{
					SessionID: sessionID,
					Event: &oor.FailEvent{
						Reason: fmt.Sprintf(
							"query incoming "+
								"metadata: %v", //nolint:ll
							rpcErr,
						),
					},
				}, nil
			}

			resp, ok := p.(*arkrpc.ListVTXOsByScriptsResponse)
			if !ok {
				return nil, fmt.Errorf("expected "+
					"ListVTXOsByScriptsResponse, got %T", p)
			}

			matches, err := incomingMetadataMatchesFromResponse(
				sessionID, resp, limits,
			)
			if err != nil {
				return nil, err
			}

			return &oor.DriveEventRequest{
				SessionID: sessionID,
				Event: &oor.IncomingMetadataResolvedEvent{
					Matches: matches,
				},
			}, nil
		},
	})

	// ListOORRecipientEventsByScript response: server resolved the
	// lightweight incoming transfer hint into the full Ark package for a
	// durable OOR receive session query.
	serverconn.AddEnvelopeRoute(router, serverconn.EnvelopeRouteConfig[
		oor.OORDurableMsg, oor.ActorResp,
	]{
		Service: "arkrpc.IndexerService",
		Method:  "ListOORRecipientEventsByScript",
		NewEvent: func() proto.Message {
			return &arkrpc.ListOORRecipientEventsByScriptResponse{}
		},
		Key:        oorKey,
		ResolveKey: oorSessionResolveKey,
		Adapt: func(env *mailboxpb.Envelope, p proto.Message) (
			oor.OORDurableMsg, error) {

			if env == nil || env.Rpc == nil {
				return nil, fmt.Errorf("incoming resolve " +
					"response envelope must be provided")
			}

			// As with the ListVTXOsByScripts route above, this
			// route is shared with live, in-memory unary callers.
			// A response that reaches durable dispatch without the
			// OOR resolve correlation prefix is a stale or
			// malformed response we cannot adapt; consume and ack
			// it so ingress advances instead of wedging.
			if !oor.IsIncomingResolveCorrelationID(
				env.Rpc.CorrelationId,
			) {

				s.log.DebugS(context.Background(),
					"Acking response without OOR "+
						"correlation prefix",
					slog.String(
						"correlation_id",
						env.Rpc.CorrelationId,
					),
					slog.String("service", env.Rpc.Service),
					slog.String("method", env.Rpc.Method))

				return nil, serverconn.ErrEnvelopeHandled
			}

			sessionID, recipientEventID, err :=
				oor.ParseIncomingResolveCorrelationID(
					env.Rpc.CorrelationId,
				)
			if err != nil {
				return nil, err
			}

			if rpcErr := mailboxrpc.DecodeErrorHeaders(
				env.Headers,
			); rpcErr != nil {
				return &oor.DriveEventRequest{
					SessionID: sessionID,
					Event: &oor.FailEvent{
						Reason: fmt.Sprintf(
							"resolve incoming "+
								"transfer: %v", //nolint:ll
							rpcErr,
						),
					},
				}, nil
			}

			resp, ok := p.(*arkrpc.ListOORRecipientEventsByScriptResponse) //nolint:ll
			if !ok {
				return nil, fmt.Errorf("expected "+
					"ListOORRecipientEventsByScriptRespon"+
					"se, got %T", p)
			}

			return adaptResolveIncomingResult(
				sessionID, recipientEventID, resp, limits,
			), nil
		},
	})

	// IncomingOOR: server notifies the client about an incoming
	// OOR transfer via the indexer's ArkService. Persist only the
	// lightweight notification hint here; the durable OOR actor
	// performs the follow-up indexer query from its own worker
	// context. This avoids deadlocking mailbox ingress on a unary
	// response that must be delivered by the same runtime.
	serverconn.AddRoute(router, serverconn.EventRouteConfig[
		oor.OORDurableMsg, oor.ActorResp,
	]{
		Service: arkServiceName,
		Method:  MethodIncomingOOR,
		NewEvent: func() proto.Message {
			return &arkrpc.IncomingOOREvent{}
		},
		Key: oorKey,
		Adapt: func(p proto.Message) (oor.OORDurableMsg, error) {
			evt, ok := p.(*arkrpc.IncomingOOREvent)
			if !ok {
				return nil, fmt.Errorf("expected "+
					"IncomingOOREvent, got %T", p)
			}

			return oor.NewResolveIncomingTransferRequest(evt)
		},
	})

	// TODO(roasbeef): Register an IncomingAck route once the
	// oorpb proto defines an ack RPC. SendIncomingAckRequest is
	// classified as a transport event but currently has no
	// server-push response route.
}

// adaptResolveIncomingResult converts a phase-1 resolve response body into the
// durable event that drives the incoming session. A body that parses but is
// semantically invalid (empty events, recipient/session mismatch, unparseable
// PSBT, over-cap checkpoints/ancestors) is an operator-attributable failure for
// a known session, not an un-routable envelope: it is mapped to a FailEvent
// that drives the session to terminal Failed (making the child reap-eligible)
// instead of bubbling an Adapt error. An Adapt error here would replay the
// offending envelope indefinitely, wedging all subsequent OOR mailbox ingress
// and leaving the session stuck in ReceiveResolving. This mirrors the submit
// path's OutboxErrorEvent treatment, which exists for the same cursor-stall
// reason.
func adaptResolveIncomingResult(sessionID oor.SessionID,
	recipientEventID uint64,
	resp *arkrpc.ListOORRecipientEventsByScriptResponse,
	limits oor.ReceiveLimits) *oor.DriveEventRequest {

	incomingEvent, err := oor.IncomingTransferEventFromResponseWithLimits(
		sessionID, recipientEventID, resp, limits,
	)
	if err != nil {
		return &oor.DriveEventRequest{
			SessionID: sessionID,
			Event: &oor.FailEvent{
				Reason: fmt.Sprintf("resolve incoming "+
					"transfer: %v", err),
			},
		}
	}

	return &oor.DriveEventRequest{
		SessionID: sessionID,
		Event:     incomingEvent,
	}
}

// incomingMetadataMatchesFromResponse keeps registerOOREventRoutes below the
// line-length limit while preserving the configured OOR receive caps.
func incomingMetadataMatchesFromResponse(sessionID oor.SessionID,
	resp *arkrpc.ListVTXOsByScriptsResponse,
	limits oor.ReceiveLimits) ([]oor.IncomingMetadataMatch, error) {

	return oor.IncomingMetadataMatchesFromResponseWithLimits(
		sessionID, resp, limits,
	)
}

// registerRoundEventRoutes registers round protocol server-push event
// routes with the EventRouter. When the server pushes round lifecycle
// events (batch built, nonces aggregated, etc.), the router decodes
// the roundpb proto, calls FromProto on the domain event type, wraps
// it in a ServerMessageNotification, and Tell's it to the round actor.
func (s *Server) registerRoundEventRoutes(router *serverconn.EventRouter) {
	roundKey := round.NewServiceKey()

	// Build tree deserialization options from the daemon config.
	// This caps the maximum node count in VTXO trees received
	// from the server, preventing memory exhaustion.
	var treeOpts []roundpb.TreeFromProtoOption
	if s.cfg.Server.MaxTreeNodes > 0 {
		treeOpts = append(
			treeOpts, roundpb.WithMaxTreeNodes(
				s.cfg.Server.MaxTreeNodes,
			),
		)
	}

	// addRoundRoute is a helper that registers a push event route.
	// It creates a fresh domain event via newEvent, deserializes
	// the proto into it via FromProto, then wraps it in a
	// ServerMessageNotification for delivery to the round actor.
	addRoundRoute := func(method string,
		newProto func() proto.Message,
		newEvent func() round.ClientEvent) {

		adapt := roundEventAdapt(method, newEvent)
		if s.cfg.DurableRoundRuntime {
			adapt = func(payload proto.Message) (
				actormsg.RoundReceivable, error) {

				return round.NewServerMessageNotification(
					method, payload, treeOpts...,
				)
			}
		}

		serverconn.AddRoute(
			router,
			serverconn.EventRouteConfig[
				actormsg.RoundReceivable,
				actormsg.RoundActorResp,
			]{
				Service:  roundpb.ServiceName,
				Method:   method,
				NewEvent: newProto,
				Key:      roundKey,
				Adapt:    adapt,
			},
		)
	}

	// JoinAck: server accepted the client's join request.
	addRoundRoute(
		roundpb.MethodJoinAck,
		func() proto.Message {
			return &roundpb.ClientSuccessResp{}
		},
		func() round.ClientEvent {
			return &round.RoundJoined{}
		},
	)

	// JoinRoundQuote: server fanned out the seal-time fee quote
	// for this client. The FSM's IntentSentState transitions into
	// QuoteReceivedState on delivery, evaluates the quote against
	// env.MaxOperatorFee, and emits either JoinRoundAcceptOutbox
	// or JoinRoundRejectOutbox to close the handshake (#270).
	addRoundRoute(
		roundpb.MethodJoinRoundQuote,
		func() proto.Message {
			return &roundpb.JoinRoundQuote{}
		},
		func() round.ClientEvent {
			return &round.JoinRoundQuoteReceived{}
		},
	)

	// BatchInfo: server built the commitment transaction.
	addRoundRoute(
		roundpb.MethodBatchInfo,
		func() proto.Message {
			return &roundpb.ClientBatchInfo{}
		},
		func() round.ClientEvent {
			return &round.CommitmentTxBuilt{
				TreeOpts: treeOpts,
			}
		},
	)

	// AwaitingInputSigs: server needs boarding input signatures.
	addRoundRoute(
		roundpb.MethodAwaitingInputSigs,
		func() proto.Message {
			return &roundpb.ClientAwaitingInputSigsResp{}
		},
		func() round.ClientEvent {
			return &round.AwaitingBoardingSigs{}
		},
	)

	// AggNonces: server sends aggregated MuSig2 nonces.
	addRoundRoute(
		roundpb.MethodAggNonces,
		func() proto.Message {
			return &roundpb.ClientVTXOAggNonces{}
		},
		func() round.ClientEvent {
			return &round.NoncesAggregated{}
		},
	)

	// AggSigs: server sends final aggregated signatures.
	addRoundRoute(
		roundpb.MethodAggSigs,
		func() proto.Message {
			return &roundpb.ClientVTXOAggSigs{}
		},
		func() round.ClientEvent {
			return &round.OperatorSigned{}
		},
	)

	// RoundFailed: server reports the round has failed.
	addRoundRoute(
		roundpb.MethodRoundFailed,
		func() proto.Message {
			return &roundpb.ClientRoundFailedResp{}
		},
		func() round.ClientEvent {
			return &round.BoardingFailed{}
		},
	)

	// Error: server reports a general error condition.
	addRoundRoute(
		roundpb.MethodError,
		func() proto.Message {
			return &roundpb.ClientErrorResp{}
		},
		func() round.ClientEvent {
			return &round.BoardingFailed{}
		},
	)

	// RoundStatusReport: server answers a QueryRoundStatus probe with
	// the authoritative lifecycle status of a round. InputSigSentState
	// consumes it to decide whether releasing forfeit reservations is
	// safe after a post-signing round failure (wavelength#844).
	addRoundRoute(
		roundpb.MethodRoundStatusReport,
		func() proto.Message {
			return &roundpb.ClientRoundStatusReport{}
		},
		func() round.ClientEvent {
			return &round.RoundStatusReported{}
		},
	)
}

// roundEventAdapt returns an Adapt closure for a round push event.
// The closure creates a fresh domain event, populates it via FromProto,
// and wraps it in a ServerMessageNotification.
func roundEventAdapt(method string,
	newEvent func() round.ClientEvent,
) func(proto.Message) (actormsg.RoundReceivable, error) {

	return func(p proto.Message) (actormsg.RoundReceivable, error) {
		ev := newEvent()

		inbound, ok := ev.(serverconn.InboundServerMessage)
		if !ok {
			return nil, fmt.Errorf("event %T does not implement "+
				"InboundServerMessage", ev)
		}

		if err := inbound.FromProto(p); err != nil {
			return nil, fmt.Errorf("FromProto %s/%s: %w",
				roundpb.ServiceName, method, err)
		}

		return &round.ServerMessageNotification{
			Message: ev,
		}, nil
	}
}

// handleInboundRPC dispatches a single inbound KIND_REQUEST envelope through
// the ServeMux and sends the response back as a KIND_RESPONSE envelope via
// the edge client.
func (s *Server) handleInboundRPC(ctx context.Context,
	edge mailboxpb.MailboxServiceClient, env *mailboxpb.Envelope) error {

	if env.Rpc == nil {
		return fmt.Errorf("missing envelope rpc metadata")
	}
	if env.Body == nil {
		return fmt.Errorf("missing envelope body")
	}

	// Dispatch through the mux to the registered handler.
	respMsg, err := s.mailboxMux.ServeRPC(
		ctx, env.Rpc.Service, env.Rpc.Method, env.Body.Value,
	)

	var (
		body    *anypb.Any
		headers map[string]string
	)

	if err != nil {
		// Transport the error via grpc_status headers so the
		// caller sees a proper gRPC status error.
		headers = mailboxrpc.EncodeErrorHeaders(err)
		body = &anypb.Any{}
	} else if body, err = anypb.New(respMsg); err != nil {
		headers = mailboxrpc.EncodeErrorHeaders(
			fmt.Errorf("wrap response in Any: %w", err),
		)
		body = &anypb.Any{}
	}

	// Include the auth signature in response headers so the
	// server can verify identity on all envelopes. Also include
	// the TLS-binding signature so the server can complete
	// first-contact registration even if this response is the
	// first envelope it sees from us.
	if headers == nil {
		headers = make(map[string]string, 2)
	}
	if s.authSigHex != "" {
		headers[serverconn.AuthHeaderKey] = s.authSigHex
	}
	if s.tlsBindSigHex != "" {
		headers[serverconn.TLSBindHeaderKey] = s.tlsBindSigHex
	}

	// The answer goes to the operator, whatever the request's ReplyTo
	// names: it carries this client's mailbox auth headers.
	responseEnv := &mailboxpb.Envelope{
		Sender:    s.localMailboxID,
		Recipient: s.remoteMailboxID,
		Headers:   headers,
		Body:      body,
		Rpc: &mailboxpb.RpcMeta{
			Kind:          mailboxpb.RpcMeta_KIND_RESPONSE,
			CorrelationId: env.Rpc.CorrelationId,
			Service:       env.Rpc.Service,
			Method:        env.Rpc.Method,
		},
	}

	// Stamp the runtime-bound version pair rather than copying the
	// caller-controlled inbound versions, so responses always carry this
	// client's negotiated mailbox transport and Ark protocol versions.
	s.runtime.StampEnvelope(responseEnv)

	resp, err := edge.Send(ctx, &mailboxpb.SendRequest{
		Envelope: responseEnv,
	})

	return serverconn.SendResponseError("send RPC response", resp, err)
}

// initDatabase opens the SQLite database and creates the actor
// delivery store used by the serverconn runtime for at-least-once
// envelope delivery.
//
//nolint:contextcheck // database constructor owns migration startup context
func (s *Server) initDatabase(ctx context.Context) error {
	networkDir := s.cfg.NetworkDir()

	if err := ensureDataDir(networkDir); err != nil {
		return fmt.Errorf("unable to create data dir: %w", err)
	}

	sqliteCfg := db.DefaultSqliteConfig(networkDir)
	sqliteCfg.NoFullfsync = s.cfg.DB.Sqlite.NoFullfsync

	// An empty level keeps the DefaultSqliteConfig default ("normal"); a
	// non-empty operator override is validated in NewSqliteStore.
	if s.cfg.DB.Sqlite.Synchronous != "" {
		sqliteCfg.Synchronous = s.cfg.DB.Sqlite.Synchronous
	}

	var err error
	s.db, err = db.NewSqliteStore(
		sqliteCfg, s.subLogger(db.Subsystem),
	)
	if err != nil {
		return fmt.Errorf("unable to open database: %w", err)
	}

	s.deliveryStore, err = actordelivery.NewTxAwareDeliveryStoreFromDB(
		s.db.DB, s.db.Backend(), s.clk, s.subLogger(actor.Subsystem),
	)
	if err != nil {
		return fmt.Errorf("unable to create delivery store: %w", err)
	}

	s.log.InfoS(ctx, "Database initialized",
		slog.String("path", sqliteCfg.DatabaseFileName),
	)

	return nil
}

// initLedgerActor creates and starts the client-side ledger
// accounting actor with both the double-entry ledger store and
// the UTXO audit log store.
func (s *Server) initLedgerActor(ctx context.Context) error {
	dbStore := db.NewStore(
		s.db.DB, s.db.Queries, s.db.Backend(),
		s.subLogger(db.Subsystem),
	)

	ledgerStore := db.NewLedgerStoreDB(dbStore)
	auditStore := db.NewUTXOAuditStoreDB(dbStore)

	// Stash the ledger store so the RPC layer can query it
	// directly for paginated history without going through the
	// ledger actor (which is write-only / fire-and-forget).
	s.ledgerStore = ledgerStore

	ledgerActor := ledger.NewLedgerActor(
		ledger.ActorConfig{
			Log: fn.Some(
				s.subLogger(ledger.Subsystem),
			),
			DeliveryStore:  s.deliveryStore,
			LedgerStore:    ledgerStore,
			UTXOAuditStore: auditStore,
		},
	)

	if err := ledgerActor.Start(ctx); err != nil {
		return fmt.Errorf("start ledger actor: %w", err)
	}
	s.ledgerActor = ledgerActor

	// Register the durable actor's ref with the receptionist so producers
	// Tell the durable mailbox via the ledger service key (mirroring OOR
	// and serverconn). The actor runs the Read/Commit execution path, so
	// each accounting event commits its ledger legs and the mailbox ack in
	// one lease-fenced transaction. Lifecycle is owned by the daemon: the
	// actor is stopped explicitly during shutdown (it is not in the actor
	// system's stoppable set, since we register only its ref, not an
	// in-memory actor).
	ledgerKey := ledger.NewServiceKey()
	if err := actor.RegisterWithReceptionist(
		s.actorSystem.Receptionist(), ledgerKey, ledgerActor.Ref(),
	); err != nil {
		return fmt.Errorf("register ledger actor: %w", err)
	}

	s.log.InfoS(ctx, "Ledger accounting actor started")

	return nil
}

// initRPCClients creates the Ark and indexer mailbox RPC clients. Both
// use the runtime's unary facade to issue RPCs to the server through
// the mailbox transport.
//
//nolint:contextcheck // RPC facades own mailbox-backed lifecycles
func (s *Server) initRPCClients(ctx context.Context) {
	s.ark = arkrpc.NewArkServiceMailboxClient(s.runtime.Unary())

	dbStore := db.NewStore(
		s.db.DB, s.db.Queries, s.db.Backend(),
		s.subLogger(db.Subsystem),
	)
	packageStore := dbStore.NewOORArtifactStore(s.clk)

	// Determine the node identity pubkey for indexer registration.
	// In lnd mode this comes from the lnd connection. In lwwallet
	// mode, the identity is derived from the wallet keyring once
	// the wallet is ready.
	//
	// The indexer client itself must prove control over multiple owned
	// receive scripts, so it uses a dynamic signer that resolves the
	// correct wallet key from the persisted owned-script map for each
	// pkScript.
	var signer indexer.SchnorrSigner
	signerFactory, err := s.indexerProofSignerFactory()
	if err != nil {
		s.log.WarnS(ctx, "Unable to initialize indexer signer factory",
			err,
		)
	} else {
		_, identitySigner, err := s.IndexerProofKey(
			ctx, keychain.KeyLocator{
				Family: identityKeyFamily,
				Index:  0,
			},
		)
		if err != nil {
			s.log.WarnS(
				ctx,
				"Unable to derive identity key for indexer",
				err,
			)
		} else {
			// clientKeyDesc is deliberately not published here.
			// deriveIdentityKeyEarly has already stored the
			// descriptor for this exact locator, and it errors out
			// rather than leaving the field unset, so this would
			// only re-store the same value after StartEgress has
			// begun using the descriptor to sign outbound
			// envelopes.
			signer = NewFallbackSchnorrSigner(
				NewOwnedReceiveScriptSigner(
					packageStore, signerFactory,
				),
				identitySigner,
			)
		}
	}

	// The indexer principal is the client's pubkey-derived
	// mailbox ID, used in proof-of-control signatures.
	identityDesc := s.loadClientKeyDesc()
	principal := serverconn.PubKeyMailboxID(identityDesc.PubKey)

	s.indexer = indexer.New(
		s.runtime.Unary(), signer, indexerProofServerID, principal,
		fn.Some(
			s.subLogger(indexer.Subsystem),
		),
	)

	s.log.InfoS(ctx, "RPC clients initialized")
}

// startActorOutboxPublisher registers the serverconn durable actor under the
// type-erased key used by the actor outbox publisher, then starts the shared
// publisher loop. This drains the generic transactional outbox for the
// framework's durable ask-response handoff (the OOR registry's detached-promise
// settle path). OOR transport (submit / finalize / ack) does NOT use this path:
// it Tells the serverconn durable actor directly inside the OOR commit tx.
//
//nolint:contextcheck // outbox publisher owns lifecycle after startup
func (s *Server) startActorOutboxPublisher(ctx context.Context) error {
	if s.runtime == nil {
		return fmt.Errorf("serverconn runtime must be initialized")
	}

	if s.actorSystem == nil {
		return fmt.Errorf("actor system must be initialized")
	}

	if s.deliveryStore == nil {
		return fmt.Errorf("delivery store must be initialized")
	}

	serverConnRef := s.runtime.Ref()
	erasingRef := actor.TypeAssertingRef[
		actor.Message,
		serverconn.ServerConnMsg,
		serverconn.ServerConnResp,
	](
		serverConnRef,
	)

	key := actor.NewServiceKey[actor.Message, any](serverConnRef.ID())
	if err := actor.RegisterWithReceptionist(
		s.actorSystem.Receptionist(), key, erasingRef,
	); err != nil {
		return fmt.Errorf("register serverconn outbox target: %w", err)
	}

	codec := serverconn.NewServerConnCodec()
	round.RegisterDurableClientMessages(codec)
	// The shared publisher decodes serverconn outbox entries and durable
	// ask responses. MustRegister panics if a future TLV type collides
	// across those message sets.
	codec.MustRegister(actor.AskResponseMsgType, func() actor.TLVMessage {
		return &actor.AskResponse{}
	})

	cfg := actor.DefaultOutboxPublisherConfig(
		s.deliveryStore, codec, s.actorSystem,
	)
	s.outboxPublisher = actor.NewOutboxPublisher(cfg)
	s.outboxPublisher.Start()

	s.log.InfoS(ctx, "Actor outbox publisher started",
		slog.String("serverconn_target", serverConnRef.ID()),
	)

	return nil
}

// connectAndNegotiate connects to the ark operator's mailbox edge server
// and negotiates the Ark protocol version over the direct ArkService. It is
// the only step of the mailbox bootstrap that waits on the operator.
func (s *Server) connectAndNegotiate(ctx context.Context) (
	*arkVersionNegotiation, error) {

	s.log.InfoS(ctx, "Connecting to ark server",
		"host", s.cfg.ArkServerAddress(),
	)

	operatorClients, err := s.connectOperatorClients()
	if err != nil {
		return nil, fmt.Errorf("unable to connect to server: %w", err)
	}
	s.publishOperatorClients(operatorClients)
	s.mailboxClient = operatorClients.mailbox
	s.serverConnCleanup = operatorClients.cleanup

	s.log.InfoS(ctx, "Connected to ark server")

	// Negotiate the Ark protocol version via direct ArkService before
	// wiring the mailbox transport. This is the sole negotiation owner: it
	// selects the runtime version and caches the initial operator terms so
	// the round actor never renegotiates.
	negotiation, err := s.negotiateArkBootstrap(
		ctx, clientSupportedArkVersions(),
	)
	if err != nil {
		return nil, fmt.Errorf("negotiate ark protocol version: %w",
			err)
	}

	return negotiation, nil
}

// connectAndBootstrapMailbox derives the identity key, connects to the
// ark operator, fetches the operator pubkey, and wires the mailbox
// transport runtime. This is called synchronously for LND (wallet
// always ready) or after walletReady fires for lwwallet/btcwallet.
//
//nolint:contextcheck // mailbox runtime owns lifecycle after bootstrap
func (s *Server) connectAndBootstrapMailbox(ctx context.Context) error {
	negotiation, err := s.connectAndNegotiateWithRetry(ctx)
	if err != nil {
		return err
	}

	operatorPubKey := negotiation.operatorPubKey

	// Cache the negotiation outcome before constructing the runtime so
	// every later consumer reads the bound version and initial terms
	// instead of issuing a second negotiating call.
	s.arkProtocolVersion.Store(negotiation.selectedArkVersion)
	s.storeOperatorTerms(negotiation.terms)

	s.log.InfoS(ctx, "Negotiated ark protocol version",
		slog.Uint64(
			"ark_protocol_version",
			uint64(negotiation.selectedArkVersion),
		),
		slog.String(
			"operator_mailbox_id",
			serverconn.PubKeyMailboxID(operatorPubKey),
		),
	)

	// A successful direct GetInfo round-trip is the earliest proof the
	// operator connection is healthy, so mark it up and stamp the sync
	// time. These gauges are safe to set unconditionally: they are
	// registered only when the metrics server is enabled, and writing a
	// gauge that nobody scrapes is harmless.
	metrics.ServerConnectionUp.Set(1)
	metrics.ServerSyncTimestamp.SetToCurrentTime()

	// Keep those gauges honest for the rest of the daemon's life: the
	// one-shot stamp above only proves the link came up once. The
	// watcher drives the gauge back to 0 when the operator becomes
	// unreachable and refreshes the sync timestamp while the link is
	// healthy, so "connection down" and "no recent contact" alerts
	// actually fire. Gated on metrics being enabled to avoid a needless
	// goroutine on the disabled path. It runs on runCtx so it lives for
	// the daemon's lifetime and unwinds on shutdown.
	if s.metricsSink.IsSome() {
		go s.monitorOperatorConnection(s.runCtx)
	}

	// Build the mailbox transport runtime.
	edge := s.newMailboxEdge()
	dispatchers, nonTxRoutes := s.buildRPCDispatchers(edge)

	// Derive compound mailbox ID: operator:client.
	identityDesc := s.loadClientKeyDesc()
	s.localMailboxID = serverconn.PubKeyMailboxID(identityDesc.PubKey)
	operatorMBID := serverconn.PubKeyMailboxID(operatorPubKey)
	remoteMailboxID := serverconn.CompoundMailboxID(
		operatorMBID, s.localMailboxID,
	)
	s.remoteMailboxID = remoteMailboxID

	// Sign the Schnorr auth proving key ownership, bound to
	// the compound recipient mailbox. This goes through the memo so
	// the per-RPC signer installed on the mailbox edge serves the
	// same signature from memory rather than signing a second time.
	authSig, err := s.mailboxAuthSig(ctx, remoteMailboxID)
	if err != nil {
		return fmt.Errorf("sign mailbox auth: %w", err)
	}

	s.authSigHex = hex.EncodeToString(authSig.Serialize())

	// When TLS is enabled (production / regtest with mTLS), bind
	// the secp256k1 identity to the TLS leaf the server will
	// observe. The server uses this on first-contact Send to
	// reject envelopes whose claimed sender is not actually the
	// owner of the connection's TLS leaf, closing the
	// registration-time replay window described in issue #448.
	var tlsBindSig *schnorr.Signature
	if len(s.tlsLeafSPKI) > 0 {
		tlsBindSig, err = s.signMailboxTLSBind(ctx, s.tlsLeafSPKI)
		if err != nil {
			return fmt.Errorf("sign mailbox tls bind: %w", err)
		}

		s.tlsBindSigHex = hex.EncodeToString(
			tlsBindSig.Serialize(),
		)
	}

	connCfg := serverconn.DefaultConnectorConfig()
	connCfg.Edge = edge
	connCfg.LocalMailboxID = s.localMailboxID
	connCfg.RemoteMailboxID = remoteMailboxID

	// Only the operator, under its own key or as this client's per-client
	// runtime, and its indexer write to this client's mailbox. Envelopes
	// from any other sender are dropped.
	connCfg.InboundSenders = []string{
		remoteMailboxID, operatorMBID, serverconn.IndexerMailboxID,
	}

	// Bind the runtime to the negotiated Ark protocol version.
	// DefaultConnectorConfig already binds mailbox transport v1.
	connCfg.ArkProtocolVersion = s.arkProtocolVersion.Load()
	connCfg.Store = s.deliveryStore
	connCfg.Dispatchers = dispatchers
	connCfg.NonTxRoutes = nonTxRoutes
	connCfg.AuthSignature = authSig
	connCfg.TLSBindSignature = tlsBindSig
	connCfg.InitAuthHeader()
	connCfg.DurableUnaryBuilder = &serverDurableUnaryBuilder{
		server: s,
	}
	connCfg.Log = fn.Some(s.subLogger(serverconn.Subsystem))
	connCfg.OnIncompatible = s.onServerIncompatible

	rt, err := serverconn.NewRuntime(connCfg)
	if err != nil {
		return fmt.Errorf("unable to create serverconn runtime: %w",
			err)
	}
	s.publishRuntime(rt)

	// Start durable egress immediately so unary sends and actor outbox
	// delivery can begin, but defer ingress until wallet-dependent actors
	// are registered. On restart the remote mailbox may already contain
	// queued server-push envelopes targeting the round or OOR actors.
	s.runtime.StartEgress()

	if err := s.startActorOutboxPublisher(ctx); err != nil {
		return err
	}

	s.log.InfoS(ctx, "Mailbox transport runtime started",
		slog.String("local_mailbox", s.localMailboxID),
		slog.String("remote_mailbox", remoteMailboxID),
	)

	// Create RPC clients that use the mailbox transport.
	s.initRPCClients(ctx)

	return nil
}

// initWalletActor creates, registers, and starts the boarding wallet
// actor. The wallet manages key derivation, address creation, and
// boarding UTXO tracking. It receives block epoch notifications from
// the chain source actor and can forward confirmation events to
// registered notifiers (e.g., the round actor).
//
// The boarding backend is selected based on the wallet type: in lnd
// mode it uses lndbackend.BoardingBackend, in lwwallet mode it uses
// the lwwallet's BoardingBackendAdapter.
//
//nolint:contextcheck // wallet actor owns lifecycle after registration
func (s *Server) initWalletActor(ctx context.Context,
	chainSourceRef actor.ActorRef[
		chainsource.ChainSourceMsg, chainsource.ChainSourceResp,
	]) (actor.ActorRef[wallet.WalletMsg, wallet.WalletResp], error) {

	dbStore := db.NewStore(
		s.db.DB, s.db.Queries, s.db.Backend(),
		s.subLogger(db.Subsystem),
	)
	boardingStore := dbStore.NewBoardingStore(s.chainParams, s.clk)

	// Select the boarding backend based on wallet type.
	var boardingBackend wallet.BoardingBackend
	switch s.cfg.Wallet.Type {
	case WalletTypeLnd:
		lndSvc := s.lnd.UnsafeFromSome()
		backend := lndbackend.NewBoardingBackend(
			lndSvc.WalletKit, lndSvc.ChainKit,
			lndbackend.WithAccount(
				s.lndWalletAccount(),
			),
		)
		backend.Log = fn.Some(s.subLogger(lndbackend.Subsystem))
		boardingBackend = backend

	case WalletTypeLwwallet:
		w := s.lwWallet.UnsafeFromSome()
		boardingBackend = w.BoardingBackend()

	case WalletTypeBtcwallet:
		w := s.btcwWallet.UnsafeFromSome()
		boardingBackend = w.BoardingBackend()
	}

	// Adapt the VTXO persistence store to the wallet's VTXOReader
	// interface. The wallet uses this to load VTXO descriptors when
	// building intent packages for round registration.
	vtxoReader := wallet.VTXOReaderFunc(func(ctx context.Context,
		op wire.OutPoint) (*wallet.VTXODescriptor, error) {

		desc, err := s.vtxoStore.GetVTXO(ctx, op)
		if err != nil {
			return nil, err
		}

		return &wallet.VTXODescriptor{
			Outpoint:           desc.Outpoint,
			Amount:             desc.Amount,
			PolicyTemplate:     desc.PolicyTemplate,
			PkScript:           desc.PkScript,
			Expiry:             desc.RelativeExpiry,
			ClientKey:          desc.ClientKey,
			OperatorKey:        desc.OperatorKey,
			TaprootAssetRoot:   desc.TaprootAssetRoot,
			TaprootAssetRef:    desc.TaprootAssetRef,
			TaprootAssetAmount: desc.TaprootAssetAmount,
		}, nil
	})

	// The boarding-sweep adapter doubles as both the SweepSigner used
	// by the wallet actor and the unroll.SweepWallet used by the
	// unilateral-exit registry. It is also reused as the txconfirm
	// Wallet inside initUnrollSubsystem, so the lndUnrollWallet /
	// lwUnrollWallet / btcwUnrollWallet selection is identical.
	sweepSigner, err := s.newSweepWallet()
	if err != nil {
		var zero actor.ActorRef[
			wallet.WalletMsg, wallet.WalletResp,
		]

		return zero, fmt.Errorf("unable to build boarding sweep "+
			"signer: %w", err)
	}

	// The same per-backend adapter that signs boarding sweeps also backs
	// the general backing-wallet sweep flow inside the wallet actor. The
	// adapter satisfies wallet.WalletBackingSweeper structurally (it
	// implements txconfirm.Wallet), but the newSweepWallet return type is
	// the narrower unroll.SweepWallet, so reinterpret it through the
	// broader interface here.
	walletSweeper, ok := sweepSigner.(wallet.WalletBackingSweeper)
	if !ok {
		var zero actor.ActorRef[
			wallet.WalletMsg, wallet.WalletResp,
		]

		return zero, fmt.Errorf("wallet sweep signer does not " +
			"satisfy WalletBackingSweeper")
	}

	s.boardingSweepStore = s.newBoardingStore()
	walletActor := wallet.NewArk(
		boardingBackend, boardingStore, vtxoReader, chainSourceRef,
		s.actorSystem,
		fn.Some(
			ledger.NewSink(s.actorSystem),
		),
		s.subLogger(wallet.Subsystem),
		wallet.WithBoardingSweep(
			s.boardingSweepStore, sweepSigner, s.chainParams,
		),
		wallet.WithWalletSweep(
			walletSweeper, s.unrollMaxFeeRate(),
		),
		wallet.WithClock(s.clk),
		wallet.WithEagerRoundJoin(s.cfg.EagerRoundJoin),
		wallet.WithFetchOperatorKey(s.fetchCurrentOperatorPubKey),
		wallet.WithMetricsSink(s.metricsSink),
		wallet.WithFetchOperatorTerms(s.fetchCachedOperatorTerms),
		wallet.WithFetchLiveBalance(s.fetchLiveVTXOBalance),
		wallet.WithOwnedWalletScripts(
			s.ownedWalletScripts(),
		),
	)
	walletKey := actor.NewServiceKey[
		wallet.WalletMsg, wallet.WalletResp,
	](
		"boarding-wallet",
	)
	walletRef := actor.RegisterWithSystem(
		s.actorSystem, "boarding-wallet", walletKey, walletActor,
	)

	if err := walletActor.Start(ctx, walletRef); err != nil {
		var zero actor.ActorRef[
			wallet.WalletMsg, wallet.WalletResp,
		]

		return zero, fmt.Errorf("unable to start wallet actor: %w", err)
	}

	s.log.InfoS(ctx, "Wallet actor registered and started")

	return walletRef, nil
}

// signingWorkerCount resolves automatic signing concurrency by wallet
// backend. Only the profiled lwwallet path enables automatic parallelism;
// remote lnd and btcwallet signing remain serial until benchmarked separately.
func signingWorkerCount(walletType string, configured int) int {
	if configured > 0 {
		return configured
	}

	switch walletType {
	case WalletTypeLwwallet:
		return DefaultLwwalletSigningWorkers

	default:
		return 1
	}
}

// initRoundActor creates, registers, and starts the round client
// actor. The round actor manages client-side participation in Ark
// rounds: boarding intent submission, MuSig2 nonce exchange, partial
// signing, and forfeit signing. It requires the operator's terms
// (fetched from the server) and references to the chain source and
// wallet actors.
//
//nolint:contextcheck // round actor owns lifecycle after registration
func (s *Server) initRoundActor(ctx context.Context,
	chainSourceRef actor.ActorRef[
		chainsource.ChainSourceMsg, chainsource.ChainSourceResp,
	],
	walletRef actor.ActorRef[
		wallet.WalletMsg, wallet.WalletResp,
	],
	timeoutRef actor.TellOnlyRef[timeout.Msg],
	vtxoManager actor.TellOnlyRef[round.VTXOManagerMsg],
) (*round.RoundClientActor, error) {

	// Select the client wallet (signing) backend based on
	// wallet type. In lnd mode, signing goes through lnd's
	// remote signer. In lwwallet mode, signing is in-process
	// via btcwallet.
	var clientWallet round.ClientWallet
	switch s.cfg.Wallet.Type {
	case WalletTypeLnd:
		lndSvc := s.lnd.UnsafeFromSome()
		lndWallet := lndbackend.NewClientWallet(
			lndSvc.Signer, lndSvc.WalletKit,
		)
		lndWallet.Log = fn.Some(s.subLogger(lndbackend.Subsystem))
		clientWallet = lndWallet

	case WalletTypeLwwallet:
		clientWallet = s.lwWallet.UnsafeFromSome()

	case WalletTypeBtcwallet:
		clientWallet = s.btcwWallet.UnsafeFromSome()
	}

	signingWorkers := signingWorkerCount(
		s.cfg.Wallet.Type, s.cfg.SigningWorkers,
	)

	dbStore := db.NewStore(
		s.db.DB, s.db.Queries, s.db.Backend(),
		s.subLogger(db.Subsystem),
	)
	roundStore := dbStore.NewRoundStore(s.chainParams, s.clk)
	s.roundStore = roundStore

	// Consume the operator terms cached by the bootstrap negotiation
	// instead of issuing a second negotiating GetInfo call. The bootstrap
	// is the sole version owner, so the round actor must not renegotiate.
	operatorTerms := s.loadOperatorTerms()
	if operatorTerms == nil {
		return nil, fmt.Errorf("operator terms not cached: bootstrap " +
			"negotiation must run before the round actor starts")
	}

	// Maximum operator fee the client is willing to pay per
	// round, sourced from the daemon config. Config.Validate
	// enforces a positive value so we never silently accept an
	// unbounded fee; fall back to the module default if a test
	// harness supplies a zero here rather than running through
	// config validation.
	maxOperatorFee := btcutil.Amount(s.cfg.MaxOperatorFeeSat)
	if maxOperatorFee <= 0 {
		maxOperatorFee = btcutil.Amount(DefaultMaxOperatorFeeSat)
	}

	// Build the owned-script checker from the OOR artifact store.
	// This allows the round FSM to determine which VTXOs belong
	// to the local wallet by looking up registered receive scripts.
	var scriptChecker round.OwnedScriptChecker
	var scriptRegistrar round.OwnedScriptRegistrar
	if s.db != nil {
		oorStore := db.NewStore(
			s.db.DB, s.db.Queries, s.db.Backend(),
			s.log,
		).NewOORArtifactStore(s.clk)

		scriptChecker = &ownedScriptCheckerAdapter{
			store: oorStore,
		}
		scriptRegistrar = &ownedScriptRegistrarAdapter{
			store:       oorStore,
			operatorKey: operatorTerms.PubKey,
			exitDelay:   operatorTerms.VTXOExitDelay,
		}
	}

	// Host-driven intake may have only fifteen seconds after a push.
	// Preserve the opening margin and spread joins over one more second.
	var registrationWakeJitter time.Duration
	if s.cfg.HostDrivenIngress {
		registrationWakeJitter = time.Second
	}

	roundCfg := &round.RoundClientConfig{
		Name:                   "round-client",
		RegistrationWakeJitter: registrationWakeJitter,
		Logger:                 s.subLogger(round.Subsystem),
		Wallet:                 clientWallet,
		SigningExecutor: round.NewSigningExecutor(
			signingWorkers,
		),
		RoundStore:    roundStore,
		VTXOStore:     roundStore,
		OperatorTerms: operatorTerms,
		OperatorTermsSource: &roundTermsSource{
			server: s,
		},
		ServerConn:     s.runtime.TellRef(),
		ChainSource:    chainSourceRef,
		WalletActor:    walletRef,
		ChainParams:    s.chainParams,
		ActorSystem:    s.actorSystem,
		TimeoutActor:   timeoutRef,
		MaxOperatorFee: maxOperatorFee,
		AutoRefreshFeeFloor: btcutil.Amount(
			s.cfg.AutoRefreshFeeFloorSat,
		),
		AutoRefreshFeeRatePPM: s.cfg.AutoRefreshFeeRatePPM,
		VTXOManager:           vtxoManager,
		DropCustomForfeitSigningContexts: s.
			dropCustomForfeitSigningContexts,
		OwnedScriptChecker:   scriptChecker,
		OwnedScriptRegistrar: scriptRegistrar,
		AssetVTXOVerifier:    s.assetVTXOVerifier,
		LedgerSink:           fn.Some(ledger.NewSink(s.actorSystem)),
		MetricsSink:          s.metricsSink,
		ForfeitCollectionTimeout: s.cfg.
			ForfeitCollectionTimeout,
		RegistrationTimeout: s.cfg.RegistrationTimeout,
		AdmissionTimeout:    s.cfg.AdmissionTimeout,
		Now:                 s.clk.Now,
	}

	if s.cfg.DurableRoundRuntime {
		roundCfg.MaxTreeNodes = s.cfg.Server.MaxTreeNodes

		return nil, s.startDurableRoundActor(ctx, roundCfg)
	}
	checkpoint, err := s.deliveryStore.LoadCheckpoint(ctx, roundCfg.Name)
	if err != nil {
		return nil, fmt.Errorf("check round runtime ownership: %w", err)
	}
	if checkpoint != nil {
		return nil, fmt.Errorf("wallet has a durable round " +
			"checkpoint; enable DurableRoundRuntime to resume it")
	}
	roundActor, err := round.NewRoundClientActor(
		roundCfg,
	).Unpack()
	if err != nil {
		return nil, fmt.Errorf("unable to create round actor: %w", err)
	}

	roundKey := round.NewServiceKey()
	roundRef := actor.RegisterWithSystem(
		s.actorSystem, "round-client", roundKey, roundActor,
	)

	// The round actor needs its own SelfRef for receiving
	// asynchronous notifications (e.g., chain confirmations).
	// We set it after registration since it's a circular dep.
	roundCfg.SelfRef = roundRef
	s.actorProbes = append(
		s.actorProbes,
		func(ctx context.Context) (uint64, error) {
			return actor.Probe(ctx, roundRef)
		},
	)

	if err := roundActor.Start(ctx); err != nil {
		return nil, fmt.Errorf("unable to start round actor: %w", err)
	}

	s.log.InfoS(ctx, "Round actor registered and started")

	return roundActor, nil
}

// dropCustomForfeitSigningContexts clears queued custom-refresh signing
// metadata after the round actor rolls back a custom forfeit reservation.
func (s *Server) dropCustomForfeitSigningContexts(_ context.Context,
	outpoints []wire.OutPoint) error {

	if s.forfeitSignatures == nil {
		return nil
	}

	s.forfeitSignatures.deleteContexts(outpoints)

	return nil
}

// ensureLocalVTXOManager starts the wallet inventory once, including when
// channel protection needs it before the operator becomes reachable.
func (s *Server) ensureLocalVTXOManager(ctx context.Context,
	chainSourceRef actor.ActorRef[
		chainsource.ChainSourceMsg, chainsource.ChainSourceResp,
	]) error {

	if s.vtxoMgrRef.IsSome() {
		return nil
	}
	s.expiryAuthenticator = NewBatchExpiryAuthenticator(
		chainSourceRef, s.cfg.legacyProofScanFloor(),
	)
	s.lazyChainResolver = vtxo.NewLazyChainResolver()
	ref, err := s.initVTXOManager(ctx, chainSourceRef, s.lazyChainResolver)
	if err != nil {
		return err
	}
	s.vtxoMgrRef = fn.Some(ref)

	return nil
}

// startOfflineChannelRecovery restores local signing, chain observation and
// unroll workers before the first network negotiation can block. Recovery
// uses durable channel terms; only online operations require a live peer.
func (s *Server) startOfflineChannelRecovery(ctx context.Context,
	chainSourceRef actor.ActorRef[
		chainsource.ChainSourceMsg, chainsource.ChainSourceResp,
	]) error {

	if err := s.ensureLocalVTXOManager(ctx, chainSourceRef); err != nil {
		return err
	}
	if err := s.initUnrollSubsystem(ctx, chainSourceRef); err != nil {
		return err
	}
	if err := s.unrollRegistry.RestoreNonTerminal(ctx); err != nil {
		return fmt.Errorf("restore offline unroll jobs: %w", err)
	}

	return s.initLocalChannelController(ctx)
}

// initVTXOManager creates, registers, and starts the VTXO manager actor.
// The manager recovers persisted VTXOs on startup and spawns one VTXO actor
// per live descriptor.
func (s *Server) initVTXOManager(ctx context.Context,
	chainSourceRef actor.ActorRef[
		chainsource.ChainSourceMsg, chainsource.ChainSourceResp,
	],
	chainResolver actor.TellOnlyRef[vtxo.ExpiringNotification],
) (actor.ActorRef[vtxo.ManagerMsg, vtxo.ManagerResp], error) {

	var vtxoWallet vtxo.VTXOWallet
	switch s.cfg.Wallet.Type {
	case WalletTypeLnd:
		lndSvc := s.lnd.UnsafeFromSome()
		lndWallet := lndbackend.NewClientWallet(
			lndSvc.Signer, lndSvc.WalletKit,
		)
		lndWallet.Log = fn.Some(s.subLogger(lndbackend.Subsystem))
		vtxoWallet = lndWallet

	case WalletTypeLwwallet:
		vtxoWallet = s.lwWallet.UnsafeFromSome()

	case WalletTypeBtcwallet:
		vtxoWallet = s.btcwWallet.UnsafeFromSome()
	}

	dbStore := db.NewStore(
		s.db.DB, s.db.Queries, s.db.Backend(),
		s.subLogger(db.Subsystem),
	)
	vtxoStore := dbStore.NewVTXOStore(s.clk)
	roundStore := dbStore.NewRoundStore(s.chainParams, s.clk)
	ueStore := dbStore.NewUnilateralExitStore(s.clk)
	reservationStore := dbStore.NewSpendingReservationStore(s.clk)
	roundActor := round.NewServiceKey().Ref(s.actorSystem)
	ledgerSink := ledger.NewSink(s.actorSystem)
	criticalExitAssessor := s.rpcServer.assessAutomaticCriticalExit
	timeoutRef := actor.NewServiceKey[timeout.Msg, timeout.Resp](
		"timeout",
	).Ref(s.actorSystem)

	managerConfig := &vtxo.ManagerConfig{
		Store:            vtxoStore,
		ReservationStore: reservationStore,
		Wallet:           vtxoWallet,
		ChainSource:      chainSourceRef,
		ActorSystem:      s.actorSystem,
		ChainParams:      s.chainParams,
		ExpiryConfig:     s.vtxoExpiryConfig(),
		RepairCreatedHeight: func(ctx context.Context,
			desc *vtxo.Descriptor) (int32, error) {

			return vtxo.RepairCreatedHeight(
				ctx, desc, s.expiryAuthenticator, vtxoStore,
			)
		},
		Log:                      fn.Some(s.subLogger(vtxo.Subsystem)),
		RoundActor:               roundActor,
		TimeoutActor:             timeoutRef,
		LedgerSink:               fn.Some(ledgerSink),
		ChainResolver:            chainResolver,
		RefreshFeeQuoter:         s.autoRefreshFeeQuoter(),
		CriticalExitAssessor:     criticalExitAssessor,
		FetchOperatorKey:         s.fetchCurrentOperatorPubKey,
		ForfeitParticipantSigner: s.forfeitSignatures.sign,
		TerminalVTXOObserver: func(ctx context.Context,
			outpoint wire.OutPoint) error {

			return s.untrackFraudVTXO(ctx, outpoint)
		},
		ExitOutcomeResolver: func(ctx context.Context,
			outpoint wire.OutPoint) (
			fn.Option[vtxo.ExitOutcomeResolution], error) {

			return resolveExitOutcome(ctx, ueStore, outpoint)
		},
		HasForfeitRoundCheckpoint: roundStore.HasForfeitRoundCheckpoint,
		LookupForfeitSettlement:   roundStore.LookupForfeitSettlement,
	}
	managerConfig.DeferAutomaticRefreshUntilRoundReady = true
	manager := vtxo.NewManager(managerConfig)
	managerKey := actor.NewServiceKey[vtxo.ManagerMsg, vtxo.ManagerResp](
		"vtxo-manager",
	)
	managerRef := actor.RegisterWithSystem(
		s.actorSystem, "vtxo-manager", managerKey, manager,
	)

	err := manager.Start(ctx, managerRef)
	if err != nil {
		s.actorSystem.StopAndRemoveActor("vtxo-manager")

		var zero actor.ActorRef[vtxo.ManagerMsg, vtxo.ManagerResp]

		return zero, fmt.Errorf("unable to start vtxo manager: %w", err)
	}

	s.actorProbes = append(
		s.actorProbes,
		func(ctx context.Context) (uint64, error) {
			return actor.Probe(ctx, managerRef)
		},
	)

	s.log.InfoS(ctx, "VTXO manager registered and started")

	return managerRef, nil
}

// resolveExitOutcome maps the persisted unroll job for an exiting VTXO to the
// terminal outcome that the VTXO manager should apply at startup.
func resolveExitOutcome(ctx context.Context,
	ueStore *db.UnilateralExitPersistenceStore,
	outpoint wire.OutPoint) (fn.Option[vtxo.ExitOutcomeResolution], error) {

	if ueStore == nil {
		return fn.None[vtxo.ExitOutcomeResolution](), nil
	}

	job, err := ueStore.GetJob(ctx, outpoint)
	if errors.Is(err, db.ErrUnilateralExitJobNotFound) {
		return fn.None[vtxo.ExitOutcomeResolution](), nil
	}
	if err != nil {
		return fn.None[vtxo.ExitOutcomeResolution](), err
	}

	switch job.Status {
	case db.UnilateralExitJobStatusCompleted:
		return fn.Some(vtxo.ExitOutcomeResolution{
			Outcome: vtxo.ExitOutcomeConfirmed,
			Reason:  job.LastError,
			ExitPolicyKind: actormsg.ExitPolicyKind(
				job.ExitPolicyKind,
			),
		}), nil

	case db.UnilateralExitJobStatusFailedRecoverable:
		return fn.Some(vtxo.ExitOutcomeResolution{
			Outcome: vtxo.ExitOutcomeRecoverable,
			Reason:  job.LastError,
			ExitPolicyKind: actormsg.ExitPolicyKind(
				job.ExitPolicyKind,
			),
		}), nil

	case db.UnilateralExitJobStatusFailedConflicted:
		return fn.Some(vtxo.ExitOutcomeResolution{
			Outcome: vtxo.ExitOutcomeConflicted,
			Reason:  job.LastError,
			ExitPolicyKind: actormsg.ExitPolicyKind(
				job.ExitPolicyKind,
			),
		}), nil

	default:
		return fn.None[vtxo.ExitOutcomeResolution](), nil
	}
}

// Compile-time check that the db reservation store satisfies the OOR runtime's
// reservation interface. The assertion lives here because db cannot import oor
// (it would form an import cycle), so the structural match is pinned at the
// wiring site instead.
var _ oor.ReservationStore = (*db.SpendingReservationPersistenceStore)(nil)

// initOORActor creates and starts the OOR (out-of-round) client actor.
//
// The OOR actor manages outgoing off-chain transfers: it drives the
// client-side FSM that builds Ark packages, signs checkpoints, and
// coordinates with the server via the serverconn transport. Transport
// outbox events (submit, finalize, ack) are routed through the
// ServerConn reference, while local events (signing, persistence) are
// handled by a layered OutboxHandler stack:
//
//   - LocalPersistenceOutboxHandler: marks inputs spent, materializes
//     incoming VTXOs, handles incoming ack.
//   - SigningOutboxHandler (Next delegate): signs Ark and checkpoint
//     PSBTs, schedules retries.
//
//nolint:contextcheck // OOR actors own lifecycle after registration
func (s *Server) initOORActor(ctx context.Context,
	vtxoManagerRef actor.TellOnlyRef[vtxo.ManagerMsg]) error {

	dbStore := db.NewStore(
		s.db.DB, s.db.Queries, s.db.Backend(),
		s.subLogger(db.Subsystem),
	)

	oorSigner, err := s.oorSigner()
	if err != nil {
		return err
	}

	vtxoStore := dbStore.NewVTXOStore(s.clk)
	packageStore := dbStore.NewOORArtifactStore(s.clk)
	reservationStore := dbStore.NewSpendingReservationStore(s.clk)

	operatorTerms := s.loadOperatorTerms()
	if operatorTerms == nil {
		return fmt.Errorf("operator terms not initialized")
	}

	if operatorTerms.PubKey == nil {
		return fmt.Errorf("operator terms missing operator pubkey")
	}

	// Create the timeout actor for scheduling retry timers. When a
	// retry timer fires, the callback ref transforms the expiry into
	// a DriveEventRequest and Tell's it back to the OOR actor.
	// Register through the actor system so the timeout actor's
	// AfterFunc callbacks self-tell through a real mailbox; the
	// signing handler holds the ActorRef and Tells schedule requests
	// rather than calling Receive directly.
	oorTimeoutBehavior := timeout.NewActorWithConfig(timeout.Config{
		Log: fn.Some(s.subLogger(timeout.Subsystem)),
	})
	oorTimeoutKey := actor.NewServiceKey[timeout.Msg, timeout.Resp](
		"oor-timeout",
	)
	oorTimeoutRef := actor.RegisterWithSystem(
		s.actorSystem, "oor-timeout", oorTimeoutKey, oorTimeoutBehavior,
	)
	oorTimeoutBehavior.Start(oorTimeoutRef)

	signingHandler := &oor.SigningOutboxHandler{
		Signer:       oorSigner,
		TimeoutActor: oorTimeoutRef,
	}
	oorKey := oor.NewServiceKey()

	// The per-session OOR actors handle wallet signing inline, so there is
	// no separate signing-effect actor. signingHandler remains the Next
	// delegate of the local-persistence handler for retry scheduling.

	outboxHandler := &oor.LocalPersistenceOutboxHandler{
		Next:                       signingHandler,
		Store:                      vtxoStore,
		PackageStore:               packageStore,
		OperatorKey:                operatorTerms.PubKey,
		ExitDelay:                  operatorTerms.VTXOExitDelay,
		AuthenticateIncomingExpiry: s.expiryAuthenticator,
		VerifyIncomingAssetPackage: s.incomingAssetVerifier(),
		NotifyIncomingVTXOs: func(ctx context.Context,
			descs []*vtxo.Descriptor) error {

			return vtxoManagerRef.Tell(
				ctx,
				&vtxo.VTXOsMaterializedNotification{
					VTXOs: descs,
				},
			)
		},
		ResolveIncomingClientKey: func(ctx context.Context,
			recipient oor.ArkRecipientOutput) (
			keychain.KeyDescriptor, error) {

			return ResolveOwnedReceiveScriptKey(
				ctx, packageStore, recipient,
			)
		},
		ResolveIncomingMetadata: func(ctx context.Context,
			sessionID oor.SessionID,
			recipient oor.ArkRecipientOutput, ark *psbt.Packet,
			finalCheckpoints []*psbt.Packet) (
			oor.IncomingVTXOMetadata, error) {

			_ = ark
			_ = finalCheckpoints

			return ResolveIncomingMetadataFromIndexerWithLimits(
				build.ContextWithLogger(
					ctx, s.subLogger(Subsystem),
				),
				s.indexer,
				sessionID,
				recipient,
				s.cfg.OORReceiveLimits(),
			)
		},
	}

	// The retry callback resolves the OOR service key (now owned by the
	// registry) lazily at Tell time, so it is safe to build before the
	// registry registers. A timeout expiry maps to a DriveEventRequest with
	// RetryDueEvent that the registry routes to the right session.
	oorCallbackRef := oor.NewRetryCallbackRef(oorKey.Ref(s.actorSystem))
	signingHandler.CallbackRef = oorCallbackRef

	// Stash the session-registry store on the server so RPC handlers can
	// run read-only control-plane lookups (idempotency pre-flight) without
	// a registry-actor round trip.
	registryStore := dbStore.NewOORSessionRegistryStore(s.clk)
	s.oorSessionStore = registryStore

	s.oorRegistry, err = oor.NewOORRegistryActor(oor.OORRegistryConfig{
		TerminalObserver: s.oorTerminalWaiters.notify,
		Log:              fn.Some(s.subLogger(oor.Subsystem)),
		Signer:           oorSigner,
		IncomingHandler:  outboxHandler,
		RegistryStore:    registryStore,
		DeliveryStore:    s.deliveryStore,
		ServerConn:       s.runtime.TellRef(),
		VTXOManager:      vtxoManagerRef,
		SpendCompleter:   s.oorCompleteSpend,
		SpendReleaser:    s.oorReleaseSpend,
		ReservationStore: reservationStore,
		PackageStore:     packageStore,
		VTXOStore:        vtxoStore,
		LedgerSink:       fn.Some(ledger.NewSink(s.actorSystem)),
		IncomingVTXOObserver: func(ctx context.Context,
			descs []*vtxo.Descriptor) error {

			return s.trackIncomingFraudVTXOs(ctx, descs)
		},
		Limits:       s.cfg.OORReceiveLimits(),
		TimeoutActor: oorTimeoutRef,
		CallbackRef:  oorCallbackRef,
		ActorSystem:  s.actorSystem,

		// Share the daemon's single clock so the FSM's bounded
		// transient submit-reject retry window is deterministic and
		// testable, and inject the configured retry-budget cap.
		Clock:                   s.clk,
		MaxTransientSubmitRetry: s.cfg.OORMaxTransientSubmitRetry(),
	})
	if err != nil {
		return err
	}

	// Restore any in-flight per-session actors from the control-plane store
	// so sessions interrupted by a restart resume.
	if err := s.oorRegistry.RestoreNonTerminal(ctx); err != nil {
		return err
	}

	s.log.InfoS(ctx, "OOR registry started")

	// Register the incoming VTXO handler actor. This handles
	// IncomingVTXOEvent push notifications from the indexer and
	// materializes VTXOs for registered receive scripts.
	//
	// The ancestry fetcher is wired so the materialized descriptor carries
	// authenticated expiry evidence and the round commit tree fragments
	// needed for unilateral exit. A wiring failure leaves relevant durable
	// events pending rather than accepting incomplete safety metadata.
	var ancestryFetcher vtxo.IncomingAncestryFetcher
	incomingSignerFactory, fetcherErr := s.indexerProofSignerFactory()
	if fetcherErr != nil {
		s.log.WarnS(ctx,
			"Incoming VTXO acceptance disabled; ancestry fetch "+
				"cannot be authenticated",
			fetcherErr,
		)
	} else {
		ancestryFetcher, fetcherErr = incomingAncestryFetcher(
			s.indexer, incomingSignerFactory, s.expiryAuthenticator,
		)
		if fetcherErr != nil {
			s.log.WarnS(ctx,
				"Incoming VTXO acceptance disabled; ancestry "+
					"fetch cannot be authenticated",
				fetcherErr,
			)
		} else {
			ancestryFetcher = incomingAncestryFetcherWithTimeout(
				ancestryFetcher,
				incomingExpiryAuthenticationTimeout,
			)
		}
	}

	incomingVTXOStore := dbStore.NewVTXOStore(s.clk)
	err = s.startIncomingVTXOActor(vtxo.IncomingVTXOHandlerConfig{
		Log: fn.Some(s.subLogger(Subsystem)),
		ScriptStore: &ownedScriptLookupAdapter{
			store: packageStore,
		},
		VTXOStore:       incomingVTXOStore,
		VTXOManager:     vtxoManagerRef,
		AncestryFetcher: ancestryFetcher,
		MetricsSink:     s.metricsSink,
	})
	if err != nil {
		return err
	}

	s.log.InfoS(ctx, "Incoming VTXO handler started")

	return nil
}

// startIncomingVTXOActor starts and registers the durable incoming-event
// consumer. The server retains it for ordered shutdown before the actor system.
func (s *Server) startIncomingVTXOActor(
	cfg vtxo.IncomingVTXOHandlerConfig) error {

	incomingActor, err := vtxo.NewIncomingVTXODurableActor(
		cfg, s.deliveryStore,
	)
	if err != nil {
		return fmt.Errorf("create incoming VTXO actor: %w", err)
	}
	incomingActor.Start()
	s.incomingVTXOActor = incomingActor

	incomingKey := vtxo.IncomingVTXOServiceKey()
	if err := actor.RegisterWithReceptionist(
		s.actorSystem.Receptionist(), incomingKey, incomingActor.Ref(),
	); err != nil {

		incomingActor.Stop()
		s.incomingVTXOActor = nil

		return fmt.Errorf("register incoming VTXO actor: %w", err)
	}

	return nil
}

// oorSigner returns the wallet signer used for OOR checkpoint inputs.
func (s *Server) oorSigner() (input.Signer, error) {
	switch s.cfg.Wallet.Type {
	case WalletTypeLnd:
		lndSvc := s.lnd.UnsafeFromSome()
		lndWallet := lndbackend.NewClientWallet(
			lndSvc.Signer, lndSvc.WalletKit,
		)
		lndWallet.Log = fn.Some(s.subLogger(lndbackend.Subsystem))

		return lndWallet, nil

	case WalletTypeLwwallet:
		return s.lwWallet.UnsafeFromSome(), nil

	case WalletTypeBtcwallet:
		return s.btcwWallet.UnsafeFromSome(), nil

	default:
		return nil, fmt.Errorf("unsupported wallet type %v",
			s.cfg.Wallet.Type)
	}
}

// Compile-time assertions: every round.VTXOManagerMsg implementor must
// also satisfy vtxo.ManagerMsg. This makes the runtime assertion in
// mapRoundVTXOManagerMsg infallible.
var _ vtxo.ManagerMsg = (*round.VTXOCreatedNotification)(nil)
var _ vtxo.ManagerMsg = (*round.VTXOTerminatedMsg)(nil)

// The round actor releases forfeit-reserved inputs on registration timeout by
// Telling an actormsg.ReleaseForfeitRequest through the same bridged
// VTXOManager ref, so it too must satisfy vtxo.ManagerMsg.
var _ vtxo.ManagerMsg = (*actormsg.ReleaseForfeitRequest)(nil)

// mapRoundVTXOManagerMsg adapts round-owned manager notifications into the
// concrete message type accepted by the VTXO manager actor.
func mapRoundVTXOManagerMsg(msg round.VTXOManagerMsg) vtxo.ManagerMsg {
	// The compile-time assertions above guarantee this succeeds for
	// all concrete types that implement round.VTXOManagerMsg.
	mapped, ok := msg.(vtxo.ManagerMsg)
	if !ok {
		panic(fmt.Sprintf("unexpected VTXO manager msg type: %T", msg))
	}

	return mapped
}

// fetchOperatorTerms refreshes the operator's shared terms over the direct
// ArkService connection. It is refresh-only: it is NOT a negotiation.
// connectAndBootstrapMailbox is the sole owner of Ark protocol version
// selection, so this call pins the runtime-bound version by sending it as the
// singleton supported list and rejects any response that selects a different
// or zero version. It never mutates the runtime version.
//
// The operator client is published before bootstrap stores the negotiated
// version. A refresh in that window returns errArkVersionNotNegotiated
// without contacting the operator; callers can retry after negotiation.
//
// The terms include the operator pubkey, sweep delay, VTXO exit delay,
// forfeit script, dust limit, and fee rate.
func (s *Server) fetchOperatorTerms(ctx context.Context) (*types.OperatorTerms,
	error) {

	client := s.operatorArkClient()
	if client == nil {
		return nil, fmt.Errorf("operator connection not initialized")
	}

	// Pin the runtime-bound version: send it as the singleton supported
	// list so a conforming operator re-selects exactly this version.
	//
	// RPCs such as wallet status can get here while startup is still
	// negotiating. A zero version would get selection zero back, meaning
	// no common version, so refuse until one is bound rather than accept
	// that reply as terms. Check the reply against this same read: a
	// later read may see a newly bound version.
	boundVersion := s.arkProtocolVersion.Load()
	if boundVersion == 0 {
		return nil, errArkVersionNotNegotiated
	}

	resp, err := client.GetInfo(ctx, &arkrpc.GetInfoRequest{
		SupportedArkVersions: []uint32{
			boundVersion,
		},
	})
	if err != nil {
		return nil, fmt.Errorf("GetInfo RPC: %w", err)
	}

	return s.operatorTermsFromRefreshResponse(ctx, resp, boundVersion)
}

// operatorTermsFromRefreshResponse validates that a refresh kept
// boundVersion, the version its request pinned, then parses the returned
// terms.
func (s *Server) operatorTermsFromRefreshResponse(ctx context.Context,
	resp *arkrpc.GetInfoResponse, boundVersion uint32) (
	*types.OperatorTerms, error) {

	// A refresh that selects a different version is a terminal
	// compatibility failure: the runtime is bound for its lifetime, so the
	// runtime must be torn down and renegotiated. Drive the connector to
	// its incompatible state and surface the typed error.
	if statusErr := serverconn.ValidateRefreshSelection(
		resp, boundVersion,
	); statusErr != nil {

		if rt := s.loadRuntime(); rt != nil {
			rt.MarkIncompatible(ctx, statusErr)
		}

		return nil, statusErr
	}

	return operatorTermsFromResponse(resp)
}

// refreshAuthenticatedOperatorTerms replaces the anonymous bootstrap terms
// with the policy resolved for this daemon's authenticated mailbox identity.
// It must run only after mailbox ingress starts, otherwise a unary response
// cannot be delivered to the waiting facade.
func (s *Server) refreshAuthenticatedOperatorTerms(ctx context.Context) error {
	s.operatorTermsUpdateMu.Lock()
	defer s.operatorTermsUpdateMu.Unlock()

	// Guard on the raw mailbox-ingress lifecycle signal, not the composed
	// GetInfo connectivity: this refresh must run whenever ingress is up,
	// including while the transport is briefly reconnecting.
	if !s.serverConnected.Load() {
		return fmt.Errorf("mailbox ingress not running")
	}
	if s.ark == nil {
		return fmt.Errorf("authenticated operator client not " +
			"initialized")
	}

	boundVersion := s.arkProtocolVersion.Load()
	if boundVersion == 0 {
		return errArkVersionNotNegotiated
	}

	resp, err := s.ark.GetInfo(ctx, &arkrpc.GetInfoRequest{
		SupportedArkVersions: []uint32{boundVersion},
	})
	if err != nil {
		return fmt.Errorf("authenticated GetInfo RPC: %w", err)
	}

	terms, err := s.operatorTermsFromRefreshResponse(
		ctx, resp, boundVersion,
	)
	if err != nil {
		return fmt.Errorf("validate authenticated operator terms: %w",
			err)
	}

	// Only protect the personalized fields from later anonymous refreshes
	// when authentication actually changed their values. Standard clients
	// can therefore continue to learn global limit updates at runtime.
	if anonymous := s.loadOperatorTerms(); anonymous != nil {
		s.hasPersonalizedLimits.Store(
			terms.MaxVTXOAmount != anonymous.MaxVTXOAmount ||
				terms.MaxUserBalance !=
					anonymous.MaxUserBalance,
		)
	}

	s.storeOperatorTerms(terms)

	return nil
}

// deriveIdentityKeyEarly derives the client's identity key before the
// mailbox transport starts. In LND mode the key is derived from the
// connected LND wallet. In lwwallet/btcwallet mode the key is derived
// from the respective wallet keyring if already unlocked.
func (s *Server) deriveIdentityKeyEarly(ctx context.Context) error {
	var (
		derived bool
		lndErr  error
		lwErr   error
		btcwErr error
	)

	s.lnd.WhenSome(func(lndSvc *lndclient.GrpcLndServices) {
		desc, err := lndSvc.WalletKit.DeriveKey(ctx,
			&keychain.KeyLocator{
				Family: identityKeyFamily,
				Index:  0,
			},
		)
		if err != nil {
			lndErr = fmt.Errorf("lnd: %w", err)

			s.log.WarnS(
				ctx,
				"Unable to derive identity key from lnd",
				err,
			)

			return
		}

		s.storeClientKeyDesc(*desc)
		derived = true
	})

	if derived {
		return nil
	}

	s.lwWallet.WhenSome(func(w *lwwallet.Wallet) {
		desc, err := w.DeriveKey(ctx, keychain.KeyLocator{
			Family: identityKeyFamily,
			Index:  0,
		})
		if err != nil {
			lwErr = fmt.Errorf("lwwallet: %w", err)

			s.log.WarnS(ctx,
				"Unable to derive identity key from "+
					"lwwallet", err,
			)

			return
		}

		s.storeClientKeyDesc(*desc)
		derived = true
	})

	if derived {
		return nil
	}

	s.btcwWallet.WhenSome(func(w *btcwbackend.Wallet) {
		desc, err := w.KeyRing().DeriveKey(keychain.KeyLocator{
			Family: identityKeyFamily,
			Index:  0,
		})
		if err != nil {
			btcwErr = fmt.Errorf("btcwallet: %w", err)

			s.log.WarnS(ctx,
				"Unable to derive identity key from "+
					"btcwallet", err,
			)

			return
		}

		s.storeClientKeyDesc(desc)
		derived = true
	})

	if !derived {
		errs := []error{lndErr, lwErr, btcwErr}
		var errMsgs []string
		for _, e := range errs {
			if e != nil {
				errMsgs = append(errMsgs, e.Error())
			}
		}

		if len(errMsgs) > 0 {
			return fmt.Errorf("derive identity key: %s",
				strings.Join(errMsgs, "; "))
		}

		return fmt.Errorf("no wallet backend available to derive " +
			"identity key")
	}

	identityDesc := s.loadClientKeyDesc()
	s.log.InfoS(ctx, "Derived client identity key",
		slog.String(
			"mailbox_id", serverconn.PubKeyMailboxID(
				identityDesc.PubKey,
			),
		))

	return nil
}

// signMailboxAuth computes the Schnorr auth signature for the
// client's identity key bound to the given recipient mailbox ID.
// The signature is included in every outbound envelope header so
// the server can verify the client's identity during registration.
func (s *Server) signMailboxAuth(ctx context.Context,
	recipientMailboxID string) (*schnorr.Signature, error) {

	identityDesc := s.loadClientKeyDesc()
	msg := serverconn.MailboxAuthMessage(
		identityDesc.PubKey, recipientMailboxID,
	)
	tag := []byte(serverconn.MailboxAuthTagStr)

	return s.signTaggedSchnorr(ctx, msg, tag, "mailbox auth")
}

// signMailboxTLSBind signs the BIP-340 tagged digest binding the
// client's secp256k1 mailbox identity to the SubjectPublicKeyInfo
// of the active TLS leaf certificate. The signature is sent in the
// x-mailbox-tls-bind-sig header on every outbound envelope so the
// server can verify, on first contact, that the secp256k1 holder
// chose this exact TLS leaf — preventing a captured Send from
// being replayed across a different TLS connection (issue #448).
func (s *Server) signMailboxTLSBind(ctx context.Context, tlsLeafSPKI []byte) (
	*schnorr.Signature, error) {

	identityDesc := s.loadClientKeyDesc()
	msg := serverconn.MailboxTLSBindMessage(
		identityDesc.PubKey, tlsLeafSPKI,
	)
	tag := []byte(serverconn.MailboxTLSBindTagStr)

	return s.signTaggedSchnorr(ctx, msg, tag, "mailbox tls bind")
}

// signTaggedSchnorr produces a BIP-340 tagged Schnorr signature over
// msg under the client's identity key, dispatching to whichever
// wallet backend is configured (LND, lwwallet, or btcwallet). The
// opName label is woven into error messages so callers can tell
// which signing purpose (e.g. "mailbox auth", "mailbox tls bind")
// the failure originated from. Private key material never leaves
// the wallet — LND signs via its tagged SignMessage RPC, and the
// keyring-backed wallets sign via SignMessageSchnorr.
func (s *Server) signTaggedSchnorr(ctx context.Context, msg, tag []byte,
	opName string) (*schnorr.Signature, error) {

	var (
		sig *schnorr.Signature
		err error
	)
	identityDesc := s.loadClientKeyDesc()

	// In LND mode, use lnd's tagged Schnorr signing RPC. We pass the
	// raw message and tag so LND computes the BIP-340 tagged hash
	// internally, avoiding double-hashing.
	s.lnd.WhenSome(func(lndSvc *lndclient.GrpcLndServices) {
		var rawSig []byte
		rawSig, err = lndSvc.Signer.SignMessage(
			ctx, msg, identityDesc.KeyLocator,
			lndclient.SignSchnorr(nil), withSchnorrTag(tag),
		)
		if err != nil {
			err = fmt.Errorf("lnd sign %s: %w", opName, err)

			return
		}

		sig, err = schnorr.ParseSignature(rawSig)
	})

	if sig != nil || err != nil {
		return sig, err
	}

	// In lwwallet mode, use the keyring's Schnorr signing directly
	// — no private key extraction needed.
	s.lwWallet.WhenSome(func(w *lwwallet.Wallet) {
		sig, err = s.signTaggedSchnorrViaKeyRing(
			w.KeyRing(), msg, tag, opName,
		)
	})

	if sig != nil || err != nil {
		return sig, err
	}

	// In btcwallet mode, use the neutrino-backed keyring's Schnorr
	// signing — same interface, no private key extraction.
	s.btcwWallet.WhenSome(func(w *btcwbackend.Wallet) {
		sig, err = s.signTaggedSchnorrViaKeyRing(
			w.KeyRing(), msg, tag, opName,
		)
	})

	if sig == nil && err == nil {
		return nil, fmt.Errorf("no wallet backend available to sign %s",
			opName)
	}

	return sig, err
}

// signTaggedSchnorrViaKeyRing signs msg using the keyring's
// SignMessageSchnorr method with the supplied BIP-340 tag, avoiding
// any private key extraction. opName is woven into the error
// message so the caller can tell which signing purpose failed.
func (s *Server) signTaggedSchnorrViaKeyRing(keyRing keychain.SecretKeyRing,
	msg, tag []byte, opName string) (*schnorr.Signature, error) {

	identityDesc := s.loadClientKeyDesc()
	sig, err := keyRing.SignMessageSchnorr(
		identityDesc.KeyLocator, msg, false, nil, tag,
	)
	if err != nil {
		return nil, fmt.Errorf("keyring sign %s: %w", opName, err)
	}

	return sig, nil
}

// withSchnorrTag applies a BIP-340 tag to lnd's SignMessage request.
func withSchnorrTag(tag []byte) lndclient.SignMessageOption {
	return func(req *signrpc.SignMessageReq) {
		req.Tag = tag
	}
}

// networkToLndclient maps our network string to the lndclient network type.
func networkToLndclient(network string) (lndclient.Network, error) {
	switch network {
	case "mainnet":
		return lndclient.NetworkMainnet, nil

	case "testnet":
		return lndclient.NetworkTestnet, nil

	case "testnet4":
		return lndclient.NetworkTestnet4, nil

	case "regtest":
		return lndclient.NetworkRegtest, nil

	case "simnet":
		return lndclient.NetworkSimnet, nil

	case "signet":
		return lndclient.NetworkSignet, nil

	default:
		return "", fmt.Errorf("unknown network %q", network)
	}
}

// lndWalletAccount returns the lnd wallet account this daemon spends from,
// falling back to lnd's built-in account when none is configured.
func (s *Server) lndWalletAccount() string {
	if s.cfg.Lnd == nil || s.cfg.Lnd.Account == "" {
		return lndbackend.DefaultWalletAccount
	}

	return s.cfg.Lnd.Account
}

// lndUnrollWallet composes the LND-backed signing/key-derivation wallet
// with the boarding backend's ListUnspent to satisfy the
// UnilateralExitWallet interface needed by the package executor.
type lndUnrollWallet struct {
	*lndbackend.ClientWallet
	boardingBackend *lndbackend.BoardingBackend

	// scripts records every destination script this adapter mints, so the
	// accounting can later recognise an output paying one of them as ours.
	scripts ownedWalletScriptRegistrar
}

var _ txconfirm.FeeInputConfirmer = (*lndUnrollWallet)(nil)

// ListUnspent returns UTXOs from the boarding backend's configured LND wallet
// account only.
//
// The boarding backend's unfiltered enumeration also surfaces imported
// watch-only script outputs (boarding and exit scripts tracked via
// ImportTaprootScript). Those are not signable by LND's FinalizePsbt, so
// offering them as CPFP fee inputs makes the child PSBT unsignable and the
// fee bump fails with "PSBT is not finalizable". Restricting fee selection
// to the wallet's own account keeps selection aligned with what the finalize
// path can actually sign, mirroring the lwwallet and btcwallet adapters.
func (w *lndUnrollWallet) ListUnspent(ctx context.Context, minConfs,
	maxConfs int32) ([]*wallet.Utxo, error) {

	return w.boardingBackend.ListUnspentWalletAccount(
		ctx, minConfs, maxConfs,
	)
}

// FeeInputConfirmed verifies the selected LND coin against the active chain.
func (w *lndUnrollWallet) FeeInputConfirmed(ctx context.Context,
	outpoint wire.OutPoint) (bool, error) {

	return w.boardingBackend.FeeInputConfirmed(ctx, outpoint)
}

// NewWalletPkScript returns a fresh wallet-managed taproot pkScript suitable
// for change and sweep outputs.
func (w *lndUnrollWallet) NewWalletPkScript(ctx context.Context) ([]byte,
	error) {

	addr, err := w.boardingBackend.WalletKit().NextAddr(
		ctx, w.boardingBackend.Account(),
		walletrpc.AddressType_TAPROOT_PUBKEY, true,
	)
	if err != nil {
		return nil, fmt.Errorf("LND NextAddr: %w", err)
	}

	pkScript, err := txscript.PayToAddrScript(addr)
	if err != nil {
		return nil, fmt.Errorf("pay to addr script: %w", err)
	}

	recordOwnedWalletScript(ctx, w.scripts, pkScript)

	return pkScript, nil
}

// FinalizePsbt signs and finalizes a PSBT using LND's WalletKit.
func (w *lndUnrollWallet) FinalizePsbt(ctx context.Context,
	packetBytes []byte) (*wire.MsgTx, error) {

	packet, err := psbt.NewFromRawBytes(
		bytes.NewReader(packetBytes), false,
	)
	if err != nil {
		return nil, fmt.Errorf("parse PSBT: %w", err)
	}

	_, finalTx, err := w.boardingBackend.WalletKit().FinalizePsbt(
		ctx, packet, w.boardingBackend.Account(),
	)
	if err != nil {
		return nil, fmt.Errorf("LND FinalizePsbt: %w", err)
	}

	return finalTx, nil
}

// SignInputs signs and finalizes the inputs whose derivation info lnd can
// derive, and leaves every other input as it is.
func (w *lndUnrollWallet) SignInputs(ctx context.Context,
	packet *psbt.Packet) error {

	signed, err := w.boardingBackend.WalletKit().SignPsbt(ctx, packet)
	if err != nil {
		return fmt.Errorf("LND SignPsbt: %w", err)
	}
	if err := finalizeSignedInputs(signed); err != nil {
		return err
	}
	*packet = *signed

	return nil
}

// FundPsbt funds and finalizes a fanout transaction through LND WalletKit.
func (w *lndUnrollWallet) FundPsbt(ctx context.Context, packetBytes []byte,
	feeRateSatPerVByte int64, lockID wallet.LockID,
	lockExpiry time.Duration) (*wire.MsgTx, error) {

	packet, err := psbt.NewFromRawBytes(
		bytes.NewReader(packetBytes), false,
	)
	if err != nil {
		return nil, fmt.Errorf("parse PSBT: %w", err)
	}
	_, err = w.FundTemplate(
		ctx, packet, chainfee.SatPerKWeight(feeRateSatPerVByte*250),
		lockID, lockExpiry,
	)
	if err != nil {
		return nil, err
	}

	var buf bytes.Buffer
	if err := packet.Serialize(&buf); err != nil {
		return nil, fmt.Errorf("serialize funded PSBT: %w", err)
	}

	return w.FinalizePsbt(ctx, buf.Bytes())
}

// FundTemplate adds wallet inputs and change to an outputs-only template
// without signing it, and leases the inputs under lockID. It returns the
// change output's index, or -1 when the template needs no change.
func (w *lndUnrollWallet) FundTemplate(ctx context.Context, packet *psbt.Packet,
	feeRate chainfee.SatPerKWeight, lockID wallet.LockID,
	lockExpiry time.Duration) (int32, error) {

	var template bytes.Buffer
	if err := packet.Serialize(&template); err != nil {
		return 0, fmt.Errorf("serialize PSBT template: %w", err)
	}
	req := &walletrpc.FundPsbtRequest{
		Template: &walletrpc.FundPsbtRequest_Psbt{
			Psbt: template.Bytes(),
		},
		Fees: &walletrpc.FundPsbtRequest_SatPerKw{
			SatPerKw: uint64(feeRate),
		},
		Account:  w.boardingBackend.Account(),
		MinConfs: 1,
		CoinSelectionStrategy: lnrpc.
			CoinSelectionStrategy_STRATEGY_LARGEST,
		CustomLockId:          lockID[:],
		LockExpirationSeconds: uint64(lockExpiry.Seconds()),
	}

	// The default account spans all key scopes, so LND needs to be told
	// which one to take change from, and without an explicit type it
	// defaults that account's change scope to BIP-0084. Asking for taproot
	// keeps the change output P2TR, which matters because that output
	// later becomes a fee input for a v3 CPFP child that needs a
	// Schnorr-signable one. A custom account lives in exactly one key
	// scope, which already fixes its change type, and LND rejects the
	// request outright if a change type is supplied alongside one.
	if w.boardingBackend.IsDefaultAccount() {
		req.ChangeType =
			walletrpc.ChangeAddressType_CHANGE_ADDRESS_TYPE_P2TR
	}

	funded, changeIndex, _, err := w.boardingBackend.WalletKit().FundPsbt(
		ctx, req,
	)
	if err != nil {
		return 0, fmt.Errorf("LND FundPsbt: %w", err)
	}
	*packet = *funded

	return changeIndex, nil
}

// LeaseOutput forwards the CPFP fee-input lease to the LND boarding backend,
// so txconfirm's cross-subsystem UTXO coordination uses the same WalletKit
// lock that boarding and other subsystems already honor.
func (w *lndUnrollWallet) LeaseOutput(ctx context.Context, id wallet.LockID,
	op wire.OutPoint, expiry time.Duration) (time.Time, error) {

	return w.boardingBackend.LeaseOutput(ctx, id, op, expiry)
}

// ReleaseOutput forwards the unlock to the LND boarding backend.
func (w *lndUnrollWallet) ReleaseOutput(ctx context.Context, id wallet.LockID,
	op wire.OutPoint) error {

	return w.boardingBackend.ReleaseOutput(ctx, id, op)
}

// lwUnrollWallet adapts the lightweight wallet for the
// UnilateralExitWallet interface needed by the package executor.
// It embeds the lwwallet (which already satisfies input.Signer)
// and adds the ListUnspent and FinalizePsbt methods.
type lwUnrollWallet struct {
	*lwwallet.Wallet

	// scripts records every destination script this adapter mints; see
	// lndUnrollWallet.scripts.
	scripts ownedWalletScriptRegistrar
}

// ListUnspent returns confirmed wallet UTXOs from btcwallet,
// converting lnwallet.Utxo to wallet.Utxo.
//
// We intentionally restrict CPFP fee selection to the default backing-wallet
// account. The lightweight wallet can also expose imported/custom-scope
// witness outputs that are not suitable fee inputs for this finalize path.
//
// WaitForSync is called first to close the race between the chain source
// actor (which may trigger the next broadcast immediately after a
// confirmation) and btcwallet's asynchronous block processing. Without
// this, change outputs from a prior CPFP may not yet be visible.
func (w *lwUnrollWallet) ListUnspent(ctx context.Context, minConfs,
	maxConfs int32) ([]*wallet.Utxo, error) {

	if err := w.Wallet.WaitForSync(ctx); err != nil {
		return nil, fmt.Errorf("wait for wallet sync: %w", err)
	}

	// Restrict CPFP fee selection to the default account. Imported,
	// watch-only taproot outputs (e.g. boarding outputs imported via
	// ImportTaprootScript) live in the imported account: they carry no
	// BIP32 derivation and no spendable key, so the FinalizePsbt path
	// cannot sign them and finalization fails with "PSBT is not
	// finalizable". The default-account filter already surfaces every
	// wallet-derived (key-spendable) fee input, so a broader all-accounts
	// query would only readmit the unspendable imported outputs we must
	// avoid.
	lnUtxos, err := w.Wallet.BtcWallet.ListUnspentWitness(
		minConfs, maxConfs, lnwallet.DefaultAccountName,
	)
	if err != nil {
		return nil, err
	}

	result := make([]*wallet.Utxo, 0, len(lnUtxos))
	for _, u := range lnUtxos {
		result = append(result, &wallet.Utxo{
			Outpoint:      u.OutPoint,
			PkScript:      u.PkScript,
			Amount:        u.Value,
			Confirmations: int32(u.Confirmations),
		})
	}

	return result, nil
}

// NewWalletPkScript returns a fresh wallet-managed taproot pkScript suitable
// for change and sweep outputs.
func (w *lwUnrollWallet) NewWalletPkScript(ctx context.Context) ([]byte,
	error) {

	addr, err := w.Wallet.NewAddress(ctx)
	if err != nil {
		return nil, fmt.Errorf("new address: %w", err)
	}

	pkScript, err := txscript.PayToAddrScript(addr)
	if err != nil {
		return nil, fmt.Errorf("pay to addr script: %w", err)
	}

	recordOwnedWalletScript(ctx, w.scripts, pkScript)

	return pkScript, nil
}

// FinalizePsbt signs and finalizes a PSBT via btcwallet.
func (w *lwUnrollWallet) FinalizePsbt(_ context.Context, packetBytes []byte) (
	*wire.MsgTx, error) {

	packet, err := psbt.NewFromRawBytes(
		bytes.NewReader(packetBytes), false,
	)
	if err != nil {
		return nil, fmt.Errorf("parse PSBT: %w", err)
	}

	if err := w.Wallet.FinalizePsbtDirect(
		packet,
	); err != nil {
		return nil, fmt.Errorf("btcwallet FinalizePsbt: %w", err)
	}

	finalTx, err := psbt.Extract(packet)
	if err != nil {
		return nil, fmt.Errorf("extract finalized tx: %w", err)
	}

	return finalTx, nil
}

// SignInputs signs and finalizes the inputs whose derivation info btcwallet
// can derive, and leaves every other input as it is.
func (w *lwUnrollWallet) SignInputs(_ context.Context,
	packet *psbt.Packet) error {

	if _, err := w.Wallet.BtcWallet.SignPsbt(packet); err != nil {
		return fmt.Errorf("btcwallet SignPsbt: %w", err)
	}

	return finalizeSignedInputs(packet)
}

// FundPsbt funds and finalizes a fanout transaction through btcwallet.
func (w *lwUnrollWallet) FundPsbt(ctx context.Context, packetBytes []byte,
	feeRateSatPerVByte int64, lockID wallet.LockID,
	lockExpiry time.Duration) (*wire.MsgTx, error) {

	packet, err := psbt.NewFromRawBytes(
		bytes.NewReader(packetBytes), false,
	)
	if err != nil {
		return nil, fmt.Errorf("parse PSBT: %w", err)
	}
	_, err = w.FundTemplate(
		ctx, packet, chainfee.SatPerKWeight(feeRateSatPerVByte*250),
		lockID, lockExpiry,
	)
	if err != nil {
		return nil, err
	}

	var buf bytes.Buffer
	if err := packet.Serialize(&buf); err != nil {
		return nil, fmt.Errorf("serialize funded PSBT: %w", err)
	}

	return w.FinalizePsbt(ctx, buf.Bytes())
}

// FundTemplate adds wallet inputs and change to an outputs-only template
// without signing it, and leases the inputs under lockID. It returns the
// change output's index, or -1 when the template needs no change.
func (w *lwUnrollWallet) FundTemplate(ctx context.Context, packet *psbt.Packet,
	feeRate chainfee.SatPerKWeight, lockID wallet.LockID,
	lockExpiry time.Duration) (int32, error) {

	changeIndex, err := w.Wallet.BtcWallet.FundPsbt(
		packet, 1, feeRate, lnwallet.DefaultAccountName, nil,
		btcwalletpkg.CoinSelectionLargest, nil,
	)
	if err != nil {
		return 0, fmt.Errorf("btcwallet FundPsbt: %w", err)
	}

	// BtcWallet.FundPsbt may also install wallet-internal locks. The
	// lease below is the cross-subsystem ownership record; any
	// wallet-internal lock is left to btcwallet's own expiry.
	err = leaseFundedInputs(ctx, w, packet, lockID, lockExpiry)
	if err != nil {
		return 0, err
	}

	return changeIndex, nil
}

// LeaseOutput forwards the CPFP fee-input lease down to btcwallet. The
// wavelength-local wallet.LockID is reinterpreted as wtxmgr.LockID (both are
// [32]byte) so the same lock survives restart and release.
func (w *lwUnrollWallet) LeaseOutput(_ context.Context, id wallet.LockID,
	op wire.OutPoint, expiry time.Duration) (time.Time, error) {

	return w.Wallet.BtcWallet.LeaseOutput(wtxmgr.LockID(id), op, expiry)
}

// ReleaseOutput forwards the unlock to btcwallet. The LockID must match the
// one used at lease time.
func (w *lwUnrollWallet) ReleaseOutput(_ context.Context, id wallet.LockID,
	op wire.OutPoint) error {

	return w.Wallet.BtcWallet.ReleaseOutput(wtxmgr.LockID(id), op)
}

// btcwUnrollWallet adapts the neutrino-backed btcwallet for the
// unroll broadcaster and executor wallet interfaces.
type btcwUnrollWallet struct {
	*btcwbackend.Wallet

	// scripts records every destination script this adapter mints; see
	// lndUnrollWallet.scripts.
	scripts ownedWalletScriptRegistrar
}

// ListUnspent returns confirmed wallet UTXOs from btcwallet, converting
// lnwallet.Utxo to wallet.Utxo.
//
// We intentionally restrict CPFP fee selection to the default backing-wallet
// account. Imported/custom-scope witness outputs are not valid fee inputs for
// this finalize path.
func (w *btcwUnrollWallet) ListUnspent(_ context.Context, minConfs,
	maxConfs int32) ([]*wallet.Utxo, error) {

	lnUtxos, err := w.Wallet.BtcWallet.ListUnspentWitness(
		minConfs, maxConfs, lnwallet.DefaultAccountName,
	)
	if err != nil {
		return nil, err
	}

	result := make([]*wallet.Utxo, 0, len(lnUtxos))
	for _, u := range lnUtxos {
		result = append(result, &wallet.Utxo{
			Outpoint:      u.OutPoint,
			PkScript:      u.PkScript,
			Amount:        u.Value,
			Confirmations: int32(u.Confirmations),
		})
	}

	return result, nil
}

// NewWalletPkScript returns a fresh wallet-managed taproot pkScript suitable
// for change and sweep outputs.
func (w *btcwUnrollWallet) NewWalletPkScript(ctx context.Context) ([]byte,
	error) {

	addr, err := w.Wallet.NewAddress(ctx)
	if err != nil {
		return nil, fmt.Errorf("new address: %w", err)
	}

	pkScript, err := txscript.PayToAddrScript(addr)
	if err != nil {
		return nil, fmt.Errorf("pay to addr script: %w", err)
	}

	recordOwnedWalletScript(ctx, w.scripts, pkScript)

	return pkScript, nil
}

// FinalizePsbt signs and finalizes a PSBT via btcwallet.
func (w *btcwUnrollWallet) FinalizePsbt(_ context.Context, packetBytes []byte) (
	*wire.MsgTx, error) {

	packet, err := psbt.NewFromRawBytes(
		bytes.NewReader(packetBytes), false,
	)
	if err != nil {
		return nil, fmt.Errorf("parse PSBT: %w", err)
	}

	if err := w.Wallet.BtcWallet.FinalizePsbt(
		packet, lnwallet.DefaultAccountName,
	); err != nil {
		return nil, fmt.Errorf("btcwallet FinalizePsbt: %w", err)
	}

	finalTx, err := psbt.Extract(packet)
	if err != nil {
		return nil, fmt.Errorf("extract finalized tx: %w", err)
	}

	return finalTx, nil
}

// SignInputs signs and finalizes the inputs whose derivation info btcwallet
// can derive, and leaves every other input as it is.
func (w *btcwUnrollWallet) SignInputs(_ context.Context,
	packet *psbt.Packet) error {

	if _, err := w.Wallet.BtcWallet.SignPsbt(packet); err != nil {
		return fmt.Errorf("btcwallet SignPsbt: %w", err)
	}

	return finalizeSignedInputs(packet)
}

// FundPsbt funds and finalizes a fanout transaction through btcwallet.
func (w *btcwUnrollWallet) FundPsbt(ctx context.Context, packetBytes []byte,
	feeRateSatPerVByte int64, lockID wallet.LockID,
	lockExpiry time.Duration) (*wire.MsgTx, error) {

	packet, err := psbt.NewFromRawBytes(
		bytes.NewReader(packetBytes), false,
	)
	if err != nil {
		return nil, fmt.Errorf("parse PSBT: %w", err)
	}
	_, err = w.FundTemplate(
		ctx, packet, chainfee.SatPerKWeight(feeRateSatPerVByte*250),
		lockID, lockExpiry,
	)
	if err != nil {
		return nil, err
	}

	var buf bytes.Buffer
	if err := packet.Serialize(&buf); err != nil {
		return nil, fmt.Errorf("serialize funded PSBT: %w", err)
	}

	return w.FinalizePsbt(ctx, buf.Bytes())
}

// FundTemplate adds wallet inputs and change to an outputs-only template
// without signing it, and leases the inputs under lockID. It returns the
// change output's index, or -1 when the template needs no change.
func (w *btcwUnrollWallet) FundTemplate(ctx context.Context,
	packet *psbt.Packet, feeRate chainfee.SatPerKWeight,
	lockID wallet.LockID, lockExpiry time.Duration) (int32, error) {

	changeIndex, err := w.Wallet.BtcWallet.FundPsbt(
		packet, 1, feeRate, lnwallet.DefaultAccountName, nil,
		btcwalletpkg.CoinSelectionLargest, nil,
	)
	if err != nil {
		return 0, fmt.Errorf("btcwallet FundPsbt: %w", err)
	}

	// BtcWallet.FundPsbt may also install wallet-internal locks. The
	// lease below is the cross-subsystem ownership record; any
	// wallet-internal lock is left to btcwallet's own expiry.
	err = leaseFundedInputs(ctx, w, packet, lockID, lockExpiry)
	if err != nil {
		return 0, err
	}

	return changeIndex, nil
}

// LeaseOutput forwards the CPFP fee-input lease down to the neutrino-backed
// btcwallet. The wavelength-local wallet.LockID is reinterpreted as
// wtxmgr.LockID.
func (w *btcwUnrollWallet) LeaseOutput(_ context.Context, id wallet.LockID,
	op wire.OutPoint, expiry time.Duration) (time.Time, error) {

	return w.Wallet.BtcWallet.LeaseOutput(wtxmgr.LockID(id), op, expiry)
}

// ReleaseOutput forwards the unlock to btcwallet.
func (w *btcwUnrollWallet) ReleaseOutput(_ context.Context, id wallet.LockID,
	op wire.OutPoint) error {

	return w.Wallet.BtcWallet.ReleaseOutput(wtxmgr.LockID(id), op)
}

// finalizeSignedInputs finalizes every input a wallet signed and that is not
// final yet.
func finalizeSignedInputs(packet *psbt.Packet) error {
	for idx := range packet.Inputs {
		input := &packet.Inputs[idx]
		if len(input.FinalScriptWitness) != 0 ||
			(len(input.TaprootKeySpendSig) == 0 &&
				len(input.PartialSigs) == 0) {

			continue
		}
		ok, err := psbt.MaybeFinalize(packet, idx)
		if err != nil {
			return fmt.Errorf("finalize input %d: %w", idx, err)
		}
		if !ok {
			return fmt.Errorf("input %d is not finalizable", idx)
		}
	}

	return nil
}

// leaseFundedInputs leases every input of a funded template, or none of them:
// a failed lease releases the ones taken before it, which would otherwise stay
// locked until they expire.
func leaseFundedInputs(ctx context.Context, leaser walletcore.OutputLeaser,
	packet *psbt.Packet, lockID wallet.LockID,
	lockExpiry time.Duration) error {

	for idx, txIn := range packet.UnsignedTx.TxIn {
		_, err := leaser.LeaseOutput(
			ctx, lockID, txIn.PreviousOutPoint, lockExpiry,
		)
		if err == nil {
			continue
		}

		for _, leased := range packet.UnsignedTx.TxIn[:idx] {
			_ = leaser.ReleaseOutput(
				context.WithoutCancel(ctx), lockID,
				leased.PreviousOutPoint,
			)
		}

		return fmt.Errorf("lease funded input: %w", err)
	}

	return nil
}

// feeSplitInputScript looks up the funding script in wallet history even
// after a competing spend has removed the input from ListUnspent.
func feeSplitInputScript(
	backend wallet.BoardingBackend,
) func(context.Context, wire.OutPoint) ([]byte, error) {

	return func(ctx context.Context, op wire.OutPoint) ([]byte, error) {
		info, err := backend.GetTransaction(ctx, op.Hash)
		if err != nil {
			return nil, err
		}
		if info == nil || info.Tx == nil ||
			uint64(op.Index) >= uint64(len(info.Tx.TxOut)) {
			return nil, fmt.Errorf("missing fee split input %s", op)
		}

		return info.Tx.TxOut[op.Index].PkScript, nil
	}
}

// initUnrollSubsystem registers shared tx confirmation, the unroll registry,
// and recovery services before mailbox ingress. Durable replay and the VTXO
// expiry handoff wait until ingress can answer authenticated material lookups.
//
//nolint:contextcheck // unroll actors own lifecycle after registration
func (s *Server) initUnrollSubsystem(ctx context.Context,
	chainSourceRef actor.ActorRef[
		chainsource.ChainSourceMsg, chainsource.ChainSourceResp,
	]) error {

	dbStore := db.NewStore(
		s.db.DB, s.db.Queries, s.db.Backend(),
		s.subLogger(db.Subsystem),
	)
	ueStore := dbStore.NewUnilateralExitStore(s.clk)
	s.ueStore = ueStore
	recoveryStore := dbStore.NewVHTLCRecoveryStore(s.clk)
	s.vhtlcRecoveryStore = recoveryStore
	channelStore := s.arkChannelStore
	preimages := s.vhtlcPreimages
	vtxoStore := dbStore.NewVTXOStore(s.clk)

	// Build the wallet adapter shared by txconfirm and unroll
	// sweep signing.
	var splitBackend wallet.BoardingBackend
	var unrollWallet interface {
		txconfirm.Wallet
		unroll.SweepWallet
	}

	switch s.cfg.Wallet.Type {
	case WalletTypeLnd:
		lndSvc := s.lnd.UnsafeFromSome()
		clientWallet := lndbackend.NewClientWallet(
			lndSvc.Signer, lndSvc.WalletKit,
		)
		boardingBackend := lndbackend.NewBoardingBackend(
			lndSvc.WalletKit, lndSvc.ChainKit,
			lndbackend.WithAccount(
				s.lndWalletAccount(),
			),
		)
		w := &lndUnrollWallet{
			ClientWallet:    clientWallet,
			boardingBackend: boardingBackend,
			scripts:         s.ownedWalletScripts(),
		}
		unrollWallet = w
		splitBackend = boardingBackend

	case WalletTypeLwwallet:
		lww := s.lwWallet.UnsafeFromSome()
		w := &lwUnrollWallet{
			Wallet:  lww,
			scripts: s.ownedWalletScripts(),
		}
		unrollWallet = w
		splitBackend = lww.BoardingBackend()

	case WalletTypeBtcwallet:
		btcw := s.btcwWallet.UnsafeFromSome()
		w := &btcwUnrollWallet{
			Wallet:  btcw,
			scripts: s.ownedWalletScripts(),
		}
		unrollWallet = w
		splitBackend = btcw.BoardingBackend()
	}

	// 1. Create and register the shared tx confirmation actor.
	split, err := dbStore.Queries().LoadWalletFeeSplit(ctx)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("load wallet fee split: %w", err)
	}
	txConfirm := txconfirm.NewTxBroadcasterActor(txconfirm.Config{
		FeeSplitJournal:       dbStore.Queries(),
		FeeSplitInputScript:   feeSplitInputScript(splitBackend),
		ChainSource:           chainSourceRef,
		Wallet:                unrollWallet,
		Log:                   fn.Some(s.subLogger("TXCF")),
		MaxFeeRateSatPerVByte: s.unrollMaxFeeRate(),
		FeeBumpIntervalBlocks: s.unrollBumpAfterBlocks(),
	})
	if len(split) > 0 {
		if err := txConfirm.RestoreFeeSplit(split); err != nil {
			return fmt.Errorf("restore wallet fee split: %w", err)
		}
	}
	txConfirmKey := txconfirm.NewServiceKey()
	txConfirmRef := actor.RegisterWithSystem(
		s.actorSystem, txconfirm.ServiceKeyName, txConfirmKey,
		txConfirm,
	)
	txConfirm.SetSelfRef(txConfirmRef)
	if len(split) > 0 {
		if _, err := txConfirmRef.
			Ask(ctx, &txconfirm.ResumeFeeSplit{}).
			Await(ctx).
			Unpack(); err != nil {
			return fmt.Errorf("resume wallet fee split: %w", err)
		}
	}

	// The unroll children use this ref to submit proof/sweep txs. In tests
	// it may be wrapped to reject broadcasts pre-mempool so the
	// wavelength#602 no-footprint failure can be reproduced
	// end-to-end. Production leaves it untouched.
	unrollTxConfirmRef := s.maybeFaultyUnrollTxConfirm(txConfirmRef)

	// 2. Create and register the unroll registry.
	oorStore := dbStore.NewOORArtifactStore(s.clk)
	proofAssembler := &unroll.LocalProofAssembler{
		VTXOStore:     vtxoStore,
		ArtifactStore: oorStore,
	}
	s.proofAssembler = proofAssembler
	s.channelFundingProofs = proofAssembler
	legacyProofScanFloor := s.cfg.legacyProofScanFloor()

	// Adapt the VTXO manager ref into a tell-only exit observer so the
	// unroll registry can report each job's terminal outcome back to the
	// VTXO lifecycle (recover-to-live on a clean failure, retire-to-spent
	// on a confirmed exit). See wavelength#602.
	var exitObserver fn.Option[actor.TellOnlyRef[vtxo.ManagerMsg]]
	s.vtxoMgrRef.WhenSome(func(
		ref actor.ActorRef[vtxo.ManagerMsg, vtxo.ManagerResp]) {

		exitObserver = fn.Some[actor.TellOnlyRef[vtxo.ManagerMsg]](ref)
	})

	// A closed database yields None, which the exit path reads as "cannot
	// identify which sweep output paid our wallet" and records nothing.
	unrollOwnedScripts := fn.None[unroll.OwnedWalletScriptChecker]()
	if scripts := s.ownedWalletScripts(); scripts != nil {
		unrollOwnedScripts = fn.Some[unroll.OwnedWalletScriptChecker](
			scripts,
		)
	}

	registry := unroll.NewUnrollRegistryActor(unroll.RegistryConfig{
		Store: &unroll.DBRegistryStore{
			UEStore: ueStore,
		},
		DeliveryStore:  s.deliveryStore,
		ProofAssembler: proofAssembler,
		VTXOStore:      vtxoStore,
		TxConfirmRef:   unrollTxConfirmRef,
		ChainSource:    chainSourceRef,
		Wallet:         unrollWallet,
		LedgerSink: fn.Some(
			ledger.NewSink(s.actorSystem),
		),
		OwnedWalletScripts:         unrollOwnedScripts,
		Log:                        fn.Some(s.subLogger("UNRL")),
		MaxSweepFeeRateSatPerVByte: s.unrollMaxFeeRate(),
		SweepFeeRateFallbackSatPerVByte: s.
			unrollSweepFeeRateFallback(),
		ExitSpendPolicyResolver: unroll.PolicyResolvers{
			unrollpolicy.ExitSpendPolicyResolver{
				Jobs:     recoveryStore,
				Preimage: preimages,
			},
			unrollbridge.Resolver{Channels: channelStore},
		},
		AssetClaimer: s.unrollAssetClaimer(chainSourceRef),
		ArmedExitPolicy: func(ctx context.Context,
			target wire.OutPoint) (unroll.ExitPolicyKind, string,
			bool, error) {

			return armedRecoveryExitPolicy(
				ctx, recoveryStore, target,
			)
		},
		VTXOExitObserver:     exitObserver,
		LegacyProofScanFloor: legacyProofScanFloor,
	})
	s.unrollRegistry = registry
	s.unrollRegistryRef = fn.Some(registry.Ref())

	if !s.vtxoMgrRef.IsSome() {
		return fmt.Errorf("VTXO manager not initialized for vhtlc " +
			"recovery")
	}
	materializer := newVHTLCRecoveryTargetMaterializer(
		vtxoStore, oorStore, s.subLogger(VHTLCRecoverySubsystem),
	)
	materializer.fetchTarget = s.fetchIndexedRecoveryTarget
	materializer.authenticateExpiry = s.expiryAuthenticator
	recoverySvc, err := coordinator.NewService(coordinator.ServiceConfig{
		Store:  recoveryStore,
		Unroll: coordinator.NewActorUnrollRegistry(registry.Ref()),
		Exiter: managerExitAdmitter{
			mgr: s.vtxoMgrRef.UnsafeFromSome(),
		},
		Log: fn.Some(
			s.subLogger(VHTLCRecoverySubsystem),
		),
		TargetMaterializer: materializer,
	})
	if err != nil {
		return err
	}
	s.vhtlcRecovery = recoverySvc
	s.vhtlcRecoveryTarget = materializer

	err = s.initFraudWatcher(ctx, chainSourceRef)
	if err != nil {
		return err
	}

	s.log.InfoS(ctx, "Unroll subsystem registered")

	return nil
}

// restoreUnrollSubsystem drives durable jobs only after mailbox ingress is
// available. Keep the policy-bearing recovery admission before generic orphan
// reconciliation so a restarted vHTLC cannot inherit the standard exit leaf.
func (s *Server) restoreUnrollSubsystem(ctx context.Context) error {
	registry := s.unrollRegistry
	recoverySvc := s.vhtlcRecovery
	recoveryStore := s.vhtlcRecoveryStore
	if registry == nil || recoverySvc == nil || recoveryStore == nil {
		return fmt.Errorf("unroll subsystem was not registered")
	}

	// 3. Restore non-terminal jobs from durable state. A failure here
	// is fatal at boot: any non-terminal record we silently drop is a
	// VTXO that already transitioned to unilateral_exit but whose
	// recovery actor will not be respawned by RestoreNonTerminal or
	// re-driven by handleEnsure (the dormant non-terminal record makes
	// EnsureUnroll return Created=false). The previous WarnS-only
	// posture let unilateral-exit recovery sit dormant until manual
	// intervention; for VTXOs near expiry that translates to lost
	// funds. Fail closed so the operator notices.
	if err := registry.RestoreNonTerminal(ctx); err != nil {
		return fmt.Errorf("restore non-terminal unroll jobs: %w", err)
	}

	// 3a. Restore in-flight vHTLC recovery jobs BEFORE the generic orphan
	// scan below, and before the chain resolver is wired. Restore drives
	// each job through the VTXO manager's force-exit, which emits the
	// admission notification carrying the job's exit policy (e.g. a vHTLC
	// refund). While the chain resolver target is still unset, those
	// notifications are buffered by the LazyChainResolver and replayed to
	// the registry the instant it is wired (step 4). That replay is what
	// makes the policy-bearing admission reach the registry first.
	// Admission now also inherits an armed obligation's policy for a
	// policy-less request and rejects a conflicting identity, but keeping
	// the replayed admission ahead of the generic orphan scan (step 5)
	// means the scan stays a no-op for these targets instead of racing the
	// recovery. Restore failures are non-fatal; the job is retried on the
	// next escalation or restart.
	if err := recoverySvc.RestoreNonTerminal(ctx); err != nil {
		s.log.WarnS(ctx, "Failed to restore vhtlc recovery jobs",
			err)
	}

	// 4. Wire the VTXO manager's ChainResolver to the unroll registry so
	// critical expiry triggers automatic unroll.
	chainResolverRef := actor.NewMapInputRef(
		registry.Ref(),
		func(msg vtxo.ExpiringNotification) unroll.RegistryMsg {
			req := ensureUnrollFromExpiring(msg)
			if s.cfg.UnrollAdmissionHook != nil {
				s.cfg.UnrollAdmissionHook(req)
			}

			return req
		},
	)

	// Set the real target on the lazy chain resolver created before
	// the VTXO manager. All existing VTXO actors already hold a
	// reference to the lazy resolver; setting the target here wires
	// the critical-expiry path through to the unroll manager.
	if s.lazyChainResolver != nil {
		// Set has no context argument; replay intentionally detaches
		// buffered admissions, whose durable rows survive startup.
		//nolint:contextcheck
		s.lazyChainResolver.Set(chainResolverRef)
	}

	// 5. Convergent boot-time recovery for VTXOs that are already in
	// VTXOStatusUnilateralExit in the VTXO store but have no matching
	// unroll registry record. The two writes are not atomic: the VTXO
	// actor flips status in its own DB tx and then Tells the chain
	// resolver, which eventually triggers a separate registry UpsertRecord.
	// A crash, full mailbox, or context cancel between those steps leaves
	// the VTXO terminal-from-the-manager's perspective (it will not respawn
	// a child actor) while the registry has nothing to drive forward.
	// Without this scan such a VTXO stays stranded until the next manual
	// EnsureUnroll. The scan is convergent: EnsureUnrollRequest dedups
	// against r.active / r.pending / store.GetRecord, so a target that
	// already has a record (e.g. a vHTLC recovery whose refund-policy
	// admission was just replayed by the Set above) is a benign no-op that
	// preserves the existing policy.
	//
	// The registry binds the first exit policy identity a target is
	// admitted under and rejects a later conflicting one. The scan names
	// no policy, so admission inherits the identity of an armed recovery
	// obligation through the ArmedExitPolicy lookup wired above. That
	// covers a vHTLC target whose RestoreNonTerminal call failed (a
	// transient error leaves it UnilateralExit on disk with no record):
	// the scan re-admits it under the right policy even when it does
	// create the record. The ordering above stays as belt-and-suspenders.
	// Per-target failures are collected and returned after the scan so
	// startup fails closed instead of serving traffic with a
	// known-stranded VTXO. A policy mismatch is only non-fatal when a
	// live child is confirmed to be driving the bound record.
	if err := s.recoverOrphanedUnrollJobs(
		ctx, s.vtxoStore, registry, recoveryStore,
	); err != nil {
		return fmt.Errorf("recover orphaned unroll jobs: %w", err)
	}

	s.log.InfoS(ctx, "Unroll subsystem initialized")

	return nil
}

// ensureUnrollFromExpiring maps a VTXO manager ExpiringNotification into the
// unroll registry's EnsureUnrollRequest. It is the seam that converts the
// string-typed trigger and optional exit policy carried on the notification
// (kept string-typed to avoid a vtxo->unroll import cycle) back into the
// unroll package's own types. A None ExitPolicy leaves the registry on its
// standard VTXO timeout policy.
func ensureUnrollFromExpiring(
	msg vtxo.ExpiringNotification) *unroll.EnsureUnrollRequest {

	req := &unroll.EnsureUnrollRequest{
		Outpoint: msg.VTXO.Outpoint,
		Trigger:  unrollStartTrigger(msg.Trigger),
	}

	msg.ExitPolicy.WhenSome(func(p actormsg.ExitPolicy) {
		req.ExitPolicyKind = unroll.ExitPolicyKind(p.Kind)
		req.ExitPolicyRef = string(p.Ref)
	})

	return req
}

// unrollStartTrigger converts the string-typed UnrollTrigger that rides the
// ForceUnroll path back into the unroll package's StartTrigger. The trigger is
// carried as a string on the vtxo/actormsg side to avoid an import cycle
// (unroll already imports vtxo); this bridge is the seam where both packages
// are in scope. An empty/unknown trigger admits as critical expiry, preserving
// the auto-expiry default and the historical behavior of manual exits, which
// carried no explicit trigger.
func unrollStartTrigger(t actormsg.UnrollTrigger) unroll.StartTrigger {
	switch t {
	case actormsg.UnrollTriggerManual:
		return unroll.TriggerManual

	case actormsg.UnrollTriggerFraudSpend:
		return unroll.TriggerFraudSpend

	case actormsg.UnrollTriggerCriticalExpiry:
		return unroll.TriggerCriticalExpiry

	default:
		return unroll.TriggerCriticalExpiry
	}
}

// armedRecoveryExitPolicy returns the exit policy identity of the
// non-terminal vHTLC recovery obligation for one target outpoint, if there is
// one. The unroll registry consults it on every admission so a policy-less
// writer -- the manual Unroll RPC, the fraud watcher, or critical expiry --
// cannot bind a recovery target to the standard VTXO timeout policy: a vHTLC
// commitment output has no standard owner-timeout leaf, so such an exit could
// never be swept. A terminal recovery no longer owns its target and is
// ignored.
//
// TODO(unroll): this lists every non-terminal recovery row per admission, on
// the registry's actor goroutine. Follow-up: add a
// GetNonTerminalVHTLCRecoveryByOutpoint query (there is none in
// db/sqlc/queries/vhtlc_recovery_jobs.sql) and enforce that at most one
// non-terminal row can exist per outpoint -- today the first match wins
// without that check.
func armedRecoveryExitPolicy(ctx context.Context, store coordinator.Store,
	target wire.OutPoint) (unroll.ExitPolicyKind, string, bool, error) {

	jobs, err := store.ListNonTerminalRecoveries(ctx)
	if err != nil {
		return "", "", false, err
	}

	for _, job := range jobs {
		if job.VTXOOutpoint != target {
			continue
		}

		return unroll.ExitPolicyKind(job.ExitPolicyKind), job.ID, true,
			nil
	}

	return "", "", false, nil
}

// failConflictingRecovery marks the recovery obligation behind a rejected
// admission as terminally failed, but only after confirming that a live
// child is driving the bound exit. A dormant record cannot make the scan
// succeed: the target would remain stranded and the recovery would lose its
// restart retry. The scan's request names no policy, so the
// requested identity is the one admission inherited from the armed obligation,
// and its ref names the row to fail. It mirrors the outcome the recovery
// coordinator's post-admission guard produces, so a boot-time policy
// disagreement leaves one clear terminal signal instead of an obligation that
// can never be admitted. A rejected request that carries no ref named no
// recovery obligation, so there is nothing to fail.
func failConflictingRecovery(ctx context.Context, store coordinator.Store,
	registry coordinator.UnrollRegistry,
	mismatch *unroll.ExitPolicyMismatchError) error {

	status, err := registry.GetStatus(ctx, mismatch.Target)
	if err != nil {
		return fmt.Errorf("verify conflicting unroll: %w", err)
	}
	if status == nil || !status.Found || !status.Active {
		return fmt.Errorf("bound unroll is not active: %w", mismatch)
	}

	if mismatch.RequestedRef == "" {
		return nil
	}

	return store.FailRecovery(ctx, mismatch.RequestedRef, mismatch)
}

// recoverOrphanedUnrollJobs closes the atomicity gap between the VTXO
// store's status flip to VTXOStatusUnilateralExit and the unroll
// registry's UpsertRecord (#400). It lists every VTXO that the store
// believes is already exiting and admits an EnsureUnrollRequest for
// each so the registry's dedup path (r.active / r.pending /
// Store.GetRecord) either confirms an existing record or spawns a
// fresh recovery actor.
//
// Whole-scan failures (e.g. the VTXO store query itself errors) are
// fatal at the caller: without a recovery scan we have no other
// trigger for an orphaned VTXO until the next manual EnsureUnroll.
// Per-target failures are collected and returned after the scan so startup
// fails closed instead of serving traffic while known unilateral-exit VTXOs
// remain stranded.
//
// A policy mismatch is non-fatal only when a status probe confirms that a
// live child is driving the bound record. In that case the scan logs the
// disagreement, terminal-fails the conflicting recovery row, and skips the
// target. If no child is active, the scan preserves the recovery obligation
// and fails startup rather than reporting a stranded target as recovered.
func (s *Server) recoverOrphanedUnrollJobs(ctx context.Context,
	vtxoStore vtxo.VTXOStore, registry *unroll.UnrollRegistryActor,
	recoveryStore coordinator.Store) error {

	descs, err := vtxoStore.ListVTXOsByStatus(
		ctx, vtxo.VTXOStatusUnilateralExit,
	)
	if err != nil {
		return fmt.Errorf("list unilateral-exit VTXOs: %w", err)
	}

	if len(descs) == 0 {
		return nil
	}

	ref := registry.Ref()
	recovered := 0
	var recoveryErrs []error
	for _, desc := range descs {
		op := desc.Outpoint

		// A vHTLC recovery target carries a non-standard exit policy.
		// The request names none here: admission resolves the policy
		// through the registry's ArmedExitPolicy lookup, which returns
		// the identity of the non-terminal recovery obligation for
		// this target. A standard witness against a vHTLC taproot tree
		// would never sweep, so inheriting that identity is what keeps
		// the scan from binding the target to the standard timeout.
		//
		// The trigger is not recovered the way the exit policy is. A
		// target that was force-exited under TriggerFraudSpend but
		// crashed in the gap between the VTXO status flip and the
		// registry admission has no registry record, so it re-admits
		// here as TriggerRestart. The only effect is that its ready
		// checkpoints are broadcast immediately instead of deferred to
		// the recipient's fraud backstop window (see
		// unroll.shouldSubmitReadyFrontier): earlier fees, same funds
		// outcome, no missed deadline. The exit policy is recoverable
		// because it lives in the recovery store; the fraud trigger has
		// no such durable home. A faithful fix would stamp the trigger
		// onto the VTXO row in the same transaction that flips it to
		// UnilateralExit and read it back off the listed descriptors
		// here, which is a schema change left as separable follow-up
		// tracked in wavelength#914.
		ensureReq := &unroll.EnsureUnrollRequest{
			Outpoint: op,
			Trigger:  unroll.TriggerRestart,
		}

		resp, askErr := ref.Ask(ctx, ensureReq).Await(ctx).Unpack()
		if askErr != nil {
			// A conflicting durable record may have failed
			// restoration. Confirm a live child before treating the
			// target as driven or retiring the recovery obligation.
			var mismatch *unroll.ExitPolicyMismatchError
			if errors.As(askErr, &mismatch) {
				s.log.WarnS(ctx, "Orphaned unroll job exit "+
					"policy conflicts with the policy "+
					"already bound to the target", askErr,
					slog.String(
						"outpoint",
						mismatch.Target.String(),
					),
					slog.String(
						"bound_policy_kind",
						string(mismatch.BoundKind),
					),
					slog.String(
						"bound_policy_ref",
						mismatch.BoundRef,
					),
					slog.String(
						"requested_policy_kind",
						string(mismatch.RequestedKind),
					),
					slog.String(
						"requested_policy_ref",
						mismatch.RequestedRef,
					),
				)

				failErr := failConflictingRecovery(
					ctx, recoveryStore,
					coordinator.NewActorUnrollRegistry(ref),
					mismatch,
				)
				if failErr != nil {
					s.log.WarnS(ctx, "Unable to resolve orphaned "+
						"unroll policy conflict",
						failErr,
						slog.String(
							"outpoint", op.String(),
						),
					)
					recoveryErrs = append(
						recoveryErrs,
						fmt.Errorf(
							"%s: %w", op.String(),
							failErr,
						),
					)
				}

				continue
			}

			s.log.WarnS(ctx, "Failed to recover orphaned "+
				"unroll job; VTXO remains stranded until "+
				"next boot", askErr,
				slog.String("outpoint", op.String()),
			)

			if ctx.Err() != nil {
				return fmt.Errorf("orphan recovery aborted: %w",
					ctx.Err())
			}

			recoveryErrs = append(
				recoveryErrs,
				fmt.Errorf(
					"%s: %w", op.String(), askErr,
				),
			)

			continue
		}

		// EnsureUnrollRequest is defined to return *EnsureUnrollResp
		// on success, so a successful Ask + a different concrete
		// type would mean the registry contract changed without
		// this call site catching up. Treat it as a recovery
		// failure rather than silently mis-counting.
		ensureResp, ok := resp.(*unroll.EnsureUnrollResp)
		if !ok {
			s.log.WarnS(ctx, "Unroll registry returned an "+
				"unexpected response type during orphan "+
				"recovery; treating as failure", nil,
				slog.String("outpoint", op.String()),
				slog.String(
					"response_type",
					fmt.Sprintf("%T", resp),
				),
			)

			recoveryErrs = append(
				recoveryErrs,
				fmt.Errorf(
					"%s: unexpected response type %T",
					op.String(), resp,
				),
			)

			continue
		}
		if ensureResp.Created {
			recovered++
		}
	}

	if recovered > 0 {
		s.log.InfoS(ctx, "Recovered orphaned unroll jobs",
			slog.Int("count", recovered),
			slog.Int("scanned", len(descs)),
		)
	}
	if len(recoveryErrs) > 0 {
		return fmt.Errorf("recover %d orphaned unroll job(s): %w",
			len(recoveryErrs), errors.Join(recoveryErrs...))
	}

	return nil
}

// maybeFaultyUnrollTxConfirm returns the given tx-confirmation ref unchanged
// in production. When the test-only Config.FailUnrollBroadcastReason is set,
// it wraps the ref so the unroll subsystem's broadcasts are rejected before
// they reach the mempool, reproducing the wavelength#602 no-footprint
// exit failure.
func (s *Server) maybeFaultyUnrollTxConfirm(
	ref actor.ActorRef[txconfirm.Msg, txconfirm.Resp],
) actor.ActorRef[txconfirm.Msg, txconfirm.Resp] {

	if s.cfg.FailUnrollBroadcastReason == "" {
		return ref
	}

	return &faultyUnrollTxConfirm{
		inner:  ref,
		reason: s.cfg.FailUnrollBroadcastReason,
	}
}

// faultyUnrollTxConfirm is a TEST-ONLY decorator that rejects every
// EnsureConfirmedReq with a failed state, simulating a proof tx that cannot
// enter the mempool. All other messages (and Tell) pass through to the real
// tx-confirmation actor. Because the rejection is returned before any
// broadcast, the unroll job fails terminally with no on-chain footprint,
// which is exactly the recoverable case the VTXO manager rolls back to live.
type faultyUnrollTxConfirm struct {
	inner  actor.ActorRef[txconfirm.Msg, txconfirm.Resp]
	reason string
}

// ID implements actor.BaseActorRef.
func (f *faultyUnrollTxConfirm) ID() string { return f.inner.ID() }

// Tell forwards fire-and-forget messages to the real actor.
func (f *faultyUnrollTxConfirm) Tell(ctx context.Context,
	msg txconfirm.Msg) error {

	return f.inner.Tell(ctx, msg)
}

// TryTell forwards non-blocking fire-and-forget messages to the real actor.
func (f *faultyUnrollTxConfirm) TryTell(ctx context.Context,
	msg txconfirm.Msg) error {

	return f.inner.TryTell(ctx, msg)
}

// Ask rejects confirmation requests with a failed state and forwards
// everything else to the real actor.
func (f *faultyUnrollTxConfirm) Ask(ctx context.Context,
	msg txconfirm.Msg) actor.Future[txconfirm.Resp] {

	req, ok := msg.(*txconfirm.EnsureConfirmedReq)
	if !ok {
		return f.inner.Ask(ctx, msg)
	}

	promise := actor.NewPromise[txconfirm.Resp]()
	promise.Complete(
		fn.Ok[txconfirm.Resp](
			&txconfirm.EnsureConfirmedResp{
				Txid:    req.Tx.TxHash(),
				State:   txconfirm.TxStateFailed,
				Created: true,
			},
		),
	)

	return promise.Future()
}

// initFraudWatcher creates the passive recipient-fraud watcher and restores
// watches for live OOR VTXOs after daemon restart. The live VTXO set is
// sourced from the VTXO manager (the authoritative runtime view) so the
// watcher arms exactly the same set of VTXOs the manager has spawned
// child actors for, rather than reading the store directly.
func (s *Server) initFraudWatcher(ctx context.Context,
	chainSourceRef actor.ActorRef[
		chainsource.ChainSourceMsg, chainsource.ChainSourceResp,
	],
) error {

	if !s.vtxoMgrRef.IsSome() {
		return fmt.Errorf("VTXO manager not initialized")
	}

	//nolint:contextcheck // watcher owns its own root context lifecycle
	watcher := fraud.NewWatcherActor(fraud.WatcherConfig{
		ChainSource:    chainSourceRef,
		VTXOManagerRef: s.vtxoMgrRef.UnsafeFromSome(),
		Log:            fn.Some(s.subLogger(fraud.Subsystem)),
	})
	s.fraudWatcher = watcher
	s.fraudWatcherRef = fn.Some(watcher.Ref())

	resp, err := s.vtxoMgrRef.UnsafeFromSome().Ask(
		ctx, &vtxo.ListLiveDescriptorsRequest{},
	).Await(ctx).Unpack()
	if err != nil {
		return fmt.Errorf("list live VTXOs for fraud restore: %w", err)
	}
	listResp, ok := resp.(*vtxo.ListLiveDescriptorsResponse)
	if !ok {
		return fmt.Errorf("unexpected VTXO manager response %T", resp)
	}

	return s.trackIncomingFraudVTXOs(ctx, listResp.Descriptors)
}

// trackIncomingFraudVTXOs arms recipient fraud watches for materialized OOR
// VTXOs that still depend on preconfirmed ancestry.
func (s *Server) trackIncomingFraudVTXOs(ctx context.Context,
	descs []*vtxo.Descriptor) error {

	if !s.fraudWatcherRef.IsSome() {
		return fmt.Errorf("recipient fraud watcher not initialized")
	}

	return fraud.TrackVTXOs(
		ctx, s.fraudWatcherRef.UnsafeFromSome(), descs,
	)
}

// untrackFraudVTXO releases recipient fraud watcher interest for one VTXO.
func (s *Server) untrackFraudVTXO(ctx context.Context,
	outpoint wire.OutPoint) error {

	if !s.fraudWatcherRef.IsSome() {
		return nil
	}

	notifyCtx := context.WithoutCancel(ctx)

	return s.fraudWatcherRef.UnsafeFromSome().Tell(
		notifyCtx, &fraud.UntrackRequest{
			TargetOutpoint: outpoint,
		},
	)
}

// unrollMaxFeeRate returns the configured max fee rate or zero to let
// the executor use its own default.
func (s *Server) unrollMaxFeeRate() int64 {
	if s.cfg != nil && s.cfg.Unroll != nil &&
		s.cfg.Unroll.MaxFeeRateSatPerVByte > 0 {
		return s.cfg.Unroll.MaxFeeRateSatPerVByte
	}

	return 0
}

// unrollSweepFeeRateFallback returns a fixed estimator-error fallback only on
// regtest and simnet, where the caller controls block production and can safely
// confirm a low-fee transaction. Public networks return zero so standard sweep
// construction waits for a real estimate instead of caching an anchorless
// transaction that cannot be fee-bumped.
func (s *Server) unrollSweepFeeRateFallback() int64 {
	const localFeeRateSatPerVByte int64 = 2

	if s.cfg != nil && (s.cfg.Network == "regtest" ||
		s.cfg.Network == "simnet") {
		return localFeeRateSatPerVByte
	}

	return 0
}

// unrollBumpAfterBlocks returns the configured fee-bump cadence (in
// blocks) for the shared txconfirm actor used by the unroll subsystem,
// or zero to let txconfirm fall back to DefaultFeeBumpIntervalBlocks.
func (s *Server) unrollBumpAfterBlocks() int32 {
	if s.cfg.Unroll != nil && s.cfg.Unroll.BumpAfterBlocks > 0 {
		return s.cfg.Unroll.BumpAfterBlocks
	}

	return 0
}
