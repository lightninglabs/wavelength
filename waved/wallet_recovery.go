package waved

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/psbt/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightninglabs/wavelength/arkrpc"
	"github.com/lightninglabs/wavelength/baselib/actor"
	"github.com/lightninglabs/wavelength/build"
	"github.com/lightninglabs/wavelength/db"
	"github.com/lightninglabs/wavelength/indexer"
	"github.com/lightninglabs/wavelength/ledger"
	"github.com/lightninglabs/wavelength/lib/arkscript"
	libtypes "github.com/lightninglabs/wavelength/lib/types"
	mailboxrpc "github.com/lightninglabs/wavelength/mailbox/rpc"
	"github.com/lightninglabs/wavelength/oor"
	"github.com/lightninglabs/wavelength/vtxo"
	"github.com/lightninglabs/wavelength/wallet"
	"github.com/lightninglabs/wavelength/waverpc"
	fn "github.com/lightningnetwork/lnd/fn/v2"
	"github.com/lightningnetwork/lnd/keychain"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	recoveryVTXOPageSize = 128
	recoveryOORPageSize  = 128

	recoveryIndexerRetryAttempts = 8
	recoveryIndexerRetryBase     = 150 * time.Millisecond
	recoveryIndexerRetryMax      = 5 * time.Second

	// Swap recovery must not hold ordinary wallet restore indefinitely.
	recoverySwapTimeout = 30 * time.Second
)

// recoveryIndexedVTXOFamilies lists the key families seed recovery scans
// against the operator's indexer. OOR receive scripts must be included: a
// VTXO settled into a round after an OOR receive stays on its OOR receive
// script, and the mailbox replay pass never learns whether the operator
// still holds it.
var recoveryIndexedVTXOFamilies = []keychain.KeyFamily{
	libtypes.VTXOOwnerKeyFamily,
	oorReceiveKeyFamily,
}

// WalletRecoveryResult reports the state discovered by one idempotent wallet
// recovery scan. Counters describe artifacts found and persisted during that
// scan; on a retry, some artifacts may already have existed locally.
type WalletRecoveryResult struct {
	BoardingAddresses uint32
	BoardingUTXOs     uint32
	VTXOs             uint32
	OORReceiveScripts uint32
	OOREvents         uint32
	VHTLCs            uint32
	VHTLCRefunds      uint32
	VHTLCClaims       uint32
}

// RecoverWalletState reruns the daemon's idempotent seed-recovery scan. It is
// intended for in-process embedders that need to retry recovery after wallet
// initialization succeeded but the original scan did not.
func (s *Server) RecoverWalletState(ctx context.Context, window uint32) (
	*WalletRecoveryResult, error) {

	if s == nil {
		return nil, fmt.Errorf("wallet server is nil")
	}
	if s.rpcServer == nil {
		return nil, fmt.Errorf("wallet RPC server is not running")
	}

	return s.rpcServer.recoverWalletState(ctx, window)
}

// retryRecoveryIndexerRPC retries recovery and maintenance calls that hit the
// operator's per-client query limiter.
//
// Seed recovery walks the whole recovery window one script at a time, so it is
// the heaviest indexer client the daemon has and the one most likely to be
// shed. Each re-issue therefore has to look like a retry to the operator
// rather than like a fresh query: the call receives the RPCOptions carrying
// the logical request's stable idempotency key, and must forward them to the
// indexer client so the operator can dedup the attempt instead of re-running
// it.
func retryRecoveryIndexerRPC(ctx context.Context,
	call func(mailboxrpc.RPCOptions) error) error {

	return mailboxrpc.Retry(
		ctx, mailboxrpc.RetryPolicy{
			MaxAttempts: recoveryIndexerRetryAttempts,
			BaseDelay:   recoveryIndexerRetryBase,
			MaxDelay:    recoveryIndexerRetryMax,
		},
		func(_ context.Context, opts mailboxrpc.RPCOptions) error {
			return call(opts)
		},
	)
}

func (r WalletRecoveryResult) apply(resp *waverpc.InitWalletResponse) {
	resp.RecoveryRan = true
	resp.RecoveredBoardingAddresses = r.BoardingAddresses
	resp.RecoveredBoardingUtxos = r.BoardingUTXOs
	resp.RecoveredVtxos = r.VTXOs
	resp.RecoveredOorReceiveScripts = r.OORReceiveScripts
	resp.RecoveredOorEvents = r.OOREvents
	resp.RecoveredVhtlcs = r.VHTLCs
	resp.RecoveredVhtlcRefunds = r.VHTLCRefunds
	resp.RecoveredVhtlcClaims = r.VHTLCClaims
}

func (r *RPCServer) recoverWalletState(ctx context.Context, window uint32) (
	*WalletRecoveryResult, error) {

	if window == 0 {
		window = r.server.cfg.Wallet.RecoveryWindow
	}
	if window == 0 {
		window = DefaultRecoveryWindow
	}

	if r.server.proofKeyBackend == nil {
		return nil, fmt.Errorf("wallet backend not initialized")
	}

	// InitWallet stores the seed before this point, which lets the daemon
	// start wallet-backed services on a separate goroutine. Recovery needs
	// the actors and mailbox ingress, but not the later authenticated terms
	// refresh or wallet-ready hooks, so wait on the precise service
	// boundary.
	if err := r.server.WaitForWalletServicesReady(ctx); err != nil {
		return nil, fmt.Errorf("wait for wallet-ready services: %w",
			err)
	}

	if r.server.indexer == nil {
		return nil, fmt.Errorf("indexer client not initialized")
	}

	terms, err := r.server.fetchOperatorTerms(ctx)
	if err != nil {
		return nil, err
	}

	var result WalletRecoveryResult
	if err := r.recoverBoardingKeys(
		ctx, terms, window, &result,
	); err != nil {
		return nil, fmt.Errorf("recover boarding keys: %w", err)
	}
	for _, family := range recoveryIndexedVTXOFamilies {
		if err := r.recoverIndexedVTXOs(
			ctx, terms, family, window, &result,
		); err != nil {
			return nil, fmt.Errorf("recover indexed VTXOs for key "+
				"family %d: %w", family, err)
		}
	}
	if err := r.recoverOORReceiveScripts(
		ctx, terms, window, &result,
	); err != nil {
		return nil, fmt.Errorf("recover OOR receive scripts: %w", err)
	}
	r.recoverSwapVHTLCs(ctx, &result)
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	return &result, nil
}

// recoverSwapVHTLCs delegates swap-server-owned vHTLC discovery to the
// configured swap runtime after the wallet seed is available for signing.
// This optional phase preserves core and partial results on backend failure.
func (r *RPCServer) recoverSwapVHTLCs(ctx context.Context,
	result *WalletRecoveryResult) {

	if r.server.cfg.Swap == nil || r.server.cfg.Swap.Backend == nil {
		return
	}

	swapCtx, cancel := context.WithTimeout(ctx, recoverySwapTimeout)
	defer cancel()
	recovered, err := r.server.cfg.Swap.Backend.RecoverVHTLCs(swapCtx)
	if err != nil {
		r.server.log.WarnS(ctx, "Optional swap recovery incomplete",
			err,
		)
	}
	if recovered == nil {
		return
	}

	result.VHTLCs += recovered.RecoveredVHTLCs
	result.VHTLCRefunds += recovered.RecoveredVHTLCRefunds
	result.VHTLCClaims += recovered.RecoveredVHTLCClaims

}

func (r *RPCServer) recoverBoardingKeys(ctx context.Context,
	terms *libtypes.OperatorTerms, window uint32,
	result *WalletRecoveryResult) error {

	backend, err := r.server.recoveryBoardingBackend()
	if err != nil {
		return err
	}

	store := r.server.newBoardingStore()
	recoveredScripts := make(map[string]struct{}, window)

	for i := uint32(0); i < window; i++ {
		keyDesc, err := r.server.proofKeyBackend.DeriveKey(
			ctx, keychain.KeyLocator{
				Family: wallet.BoardingKeyFamily,
				Index:  i,
			},
		)
		if err != nil {
			return fmt.Errorf("derive boarding key %d: %w", i, err)
		}

		tapscript, err := arkscript.VTXOTapScript(
			keyDesc.PubKey, terms.PubKey, terms.BoardingExitDelay,
		)
		if err != nil {
			return fmt.Errorf("build boarding tapscript %d: %w", i,
				err)
		}

		addr, err := backend.ImportTaprootScript(ctx, tapscript)
		if err != nil {
			return fmt.Errorf("import boarding script %d: %w", i,
				err)
		}

		boardingAddr := &wallet.BoardingAddress{
			Address:     addr,
			Tapscript:   tapscript,
			KeyDesc:     *keyDesc,
			OperatorKey: terms.PubKey,
			ExitDelay:   terms.BoardingExitDelay,
		}
		if err := store.InsertBoardingAddress(
			ctx, boardingAddr,
		); err != nil {
			return fmt.Errorf("persist boarding address %d: %w", i,
				err)
		}

		pkScript, err := txscript.PayToAddrScript(addr)
		if err != nil {
			return fmt.Errorf("derive boarding pk script %d: %w", i,
				err)
		}
		recoveredScripts[string(pkScript)] = struct{}{}
		result.BoardingAddresses++
	}

	utxos, err := backend.ListUnspent(
		ctx, wallet.MinBoardingConfs, wallet.MaxConfsForListUnspent,
	)
	if err != nil {
		return fmt.Errorf("list boarding UTXOs: %w", err)
	}

	for _, utxo := range utxos {
		if _, ok := recoveredScripts[string(utxo.PkScript)]; ok {
			result.BoardingUTXOs++
		}
	}

	return nil
}

func (s *Server) recoveryBoardingBackend() (wallet.BoardingBackend, error) {
	switch s.cfg.Wallet.Type {
	case WalletTypeLwwallet:
		if !s.lwWallet.IsSome() {
			return nil, fmt.Errorf("lwwallet not initialized")
		}

		return s.lwWallet.UnsafeFromSome().BoardingBackend(), nil

	case WalletTypeBtcwallet:
		if !s.btcwWallet.IsSome() {
			return nil, fmt.Errorf("btcwallet not initialized")
		}

		return s.btcwWallet.UnsafeFromSome().BoardingBackend(), nil

	default:
		return nil, fmt.Errorf("wallet type %s does not support seed "+
			"recovery", s.cfg.Wallet.Type)
	}
}

// recoverIndexedVTXOs scans one key family and accepts outputs only after
// target-proof and expiry authentication. Invalid entries do not stop later
// recovery; the first error is returned so an incomplete scan can be retried.
func (r *RPCServer) recoverIndexedVTXOs(ctx context.Context,
	terms *libtypes.OperatorTerms, family keychain.KeyFamily, window uint32,
	result *WalletRecoveryResult) error {

	var firstEvidenceErr error
	for i := uint32(0); i < window; i++ {
		keyDesc, err := r.server.proofKeyBackend.DeriveKey(
			ctx, keychain.KeyLocator{
				Family: family,
				Index:  i,
			},
		)
		if err != nil {
			return fmt.Errorf("derive VTXO key %d: %w", i, err)
		}

		pkScript, err := BuildPubKeyVTXOReceiveScript(
			keyDesc.PubKey, terms.PubKey, terms.VTXOExitDelay,
		)
		if err != nil {
			return fmt.Errorf("build VTXO script %d: %w", i, err)
		}

		idx := r.server.indexer.WithSigner(
			r.server.proofKeyBackend.ProofSigner(*keyDesc),
		)
		expiresAt := r.server.clk.Now().Add(
			defaultOORRegistrationTTL,
		)
		err = retryRecoveryIndexerRPC(ctx, func(
			opts mailboxrpc.RPCOptions) error {

			_, err := idx.RegisterReceiveScriptTaproot(
				ctx, pkScript, expiresAt, "seed-recovery-vtxo",
				opts,
			)

			return err
		})
		if err != nil && status.Code(err) != codes.AlreadyExists {
			return fmt.Errorf("register VTXO script %d: %w", i, err)
		}

		cursor := []byte(nil)
		for {
			var resp *arkrpc.ListVTXOsByScriptsResponse
			err := retryRecoveryIndexerRPC(ctx, func(
				opts mailboxrpc.RPCOptions) error {

				var err error
				resp, err = idx.ListVTXOsByScriptsTaproot(
					ctx,
					[]indexer.TaprootScriptScope{{
						PkScript: pkScript,
					}},
					cursor, recoveryVTXOPageSize,
					nil, opts,
				)

				return err
			})
			if err != nil {
				return fmt.Errorf("list VTXOs for key %d: %w",
					i, err)
			}

			vtxos := vtxo.FlattenListVTXOsByScriptsResponse(
				resp,
			)
			for _, indexed := range vtxos {
				indexedScript := indexed.GetPkScript()
				if !bytes.Equal(indexedScript, pkScript) {
					continue
				}

				desc, ok, err := recoveryDescriptorFromIndexer(
					indexed, *keyDesc, terms,
				)
				if err != nil {
					if firstEvidenceErr == nil {
						firstEvidenceErr = fmt.Errorf(
							"convert VTXO for key "+
								"%d: %w",
							i, err)
					}

					continue
				}
				if !ok {
					continue
				}

				if r.server.expiryAuthenticator == nil {
					return fmt.Errorf("expiry " +
						"authenticator not initialized")
				}
				evidence, err := r.server.expiryAuthenticator(
					ctx, desc.Ancestry,
				)
				if err != nil {
					if firstEvidenceErr == nil {
						firstEvidenceErr = fmt.Errorf(
							"authenticate VTXO %s "+
								"expiry: %w",
							desc.Outpoint, err)
					}
					r.server.log.WarnS(
						ctx, "Skipping recovered VTXO with "+
							"unauthenticated expiry", err,
						"outpoint", desc.Outpoint.String(),
					)

					continue
				}
				desc.BatchExpiry = evidence.BatchExpiry
				desc.CreatedHeight =
					evidence.EarliestCommitmentHeight

				saved, err := r.saveRecoveredVTXO(ctx, desc)
				if errors.Is(
					err, db.ErrVTXOCommitmentConflict,
				) {

					if firstEvidenceErr == nil {
						firstEvidenceErr = err
					}

					continue
				}
				if err != nil {
					return err
				}
				if saved {
					result.VTXOs++
				}
			}

			cursor = resp.GetNextCursor()
			if len(cursor) == 0 {
				break
			}
		}
	}

	return firstEvidenceErr
}

// recoveryDescriptorFromIndexer binds the indexed output to signed ancestry
// and reconstructs its local receive policy. The caller must authenticate the
// batch confirmation before persisting the descriptor.
func recoveryDescriptorFromIndexer(indexed *arkrpc.VTXO,
	keyDesc keychain.KeyDescriptor, terms *libtypes.OperatorTerms) (
	*vtxo.Descriptor, bool, error) {

	status, ok := recoveryVTXOStatus(indexed.GetStatus())
	if !ok {
		return nil, false, nil
	}

	outpoint, err := recoveryOutpoint(indexed.GetOutpoint())
	if err != nil {
		return nil, false, err
	}

	// Fail closed on a construction version this build does not understand
	// rather than silently recovering the VTXO as V1. The stamp is
	// write-once, so mis-recording a V2 VTXO as V1 here would permanently
	// defeat every later load guard (strictly worse than a missing guard).
	constructionVersion := arkrpc.ConstructionVersion(
		indexed.GetConstructionVersion(),
	)
	if err := arkrpc.ValidateConstructionVersion(
		constructionVersion,
	); err != nil {
		return nil, false, fmt.Errorf("vtxo %s: %w", outpoint, err)
	}

	operatorKey := terms.PubKey
	if len(indexed.GetOperatorPubkey()) > 0 {
		operatorKey, err = btcec.ParsePubKey(
			indexed.GetOperatorPubkey(),
		)
		if err != nil {
			return nil, false, fmt.Errorf("parse operator key: %w",
				err)
		}
	}

	// The indexer's relative_expiry is the batch's relative expiry, not
	// the script's exit delay. The matched pk script was derived with
	// terms.VTXOExitDelay, so the tapscript must use the same delay or the
	// operator rejects every join naming this VTXO.
	exitDelay := terms.VTXOExitDelay

	tapscript, err := arkscript.VTXOTapScript(
		keyDesc.PubKey, operatorKey, exitDelay,
	)
	if err != nil {
		return nil, false, fmt.Errorf("build tapscript: %w", err)
	}

	policyTemplate, err := arkscript.EncodeStandardVTXOTemplate(
		keyDesc.PubKey, operatorKey, exitDelay,
	)
	if err != nil {
		return nil, false, fmt.Errorf("encode policy: %w", err)
	}

	ancestry, chainDepth, err :=
		vtxo.IndexedAncestryAndChainDepthFromRPC(indexed)
	if err != nil {
		return nil, false, fmt.Errorf("convert ancestry: %w", err)
	}

	commitmentTxID, err := vtxo.PrimaryCommitment(
		ancestry, indexed.GetCommitmentTxid(),
	)
	if err != nil {
		return nil, false, err
	}

	return &vtxo.Descriptor{
		Outpoint:       outpoint,
		Amount:         btcutil.Amount(indexed.GetValueSat()),
		PolicyTemplate: policyTemplate,
		PkScript:       append([]byte(nil), indexed.GetPkScript()...),
		ClientKey:      keyDesc,
		OperatorKey:    operatorKey,
		TapScript:      tapscript,
		Ancestry:       ancestry,
		RoundID:        indexed.GetRoundId(),
		CommitmentTxID: commitmentTxID,
		BatchExpiry:    0,
		RelativeExpiry: exitDelay,
		ChainDepth:     int(chainDepth),
		CreatedHeight:  indexed.GetCreatedHeight(),
		Status:         status,

		// Thread the operator's stamped construction version onto the
		// recovered descriptor so both sides agree on the rules this
		// VTXO must be spent under. Versions are zero-indexed, so an
		// omitted indexer field reads as V1.
		ConstructionVersion: constructionVersion,
	}, true, nil
}

func recoveryOutpoint(op *arkrpc.OutPoint) (wire.OutPoint, error) {
	if op == nil {
		return wire.OutPoint{}, fmt.Errorf("outpoint missing")
	}

	txid, err := chainhash.NewHash(op.GetTxid())
	if err != nil {
		return wire.OutPoint{}, fmt.Errorf("parse outpoint txid: %w",
			err)
	}

	return wire.OutPoint{
		Hash:  *txid,
		Index: op.GetVout(),
	}, nil
}

func recoveryVTXOStatus(status arkrpc.VTXOStatus) (vtxo.VTXOStatus, bool) {
	switch status {
	case arkrpc.VTXOStatus_VTXO_STATUS_UNCONFIRMED,
		arkrpc.VTXOStatus_VTXO_STATUS_LIVE:
		return vtxo.VTXOStatusLive, true

	case arkrpc.VTXOStatus_VTXO_STATUS_PENDING_FORFEIT:
		return vtxo.VTXOStatusPendingForfeit, true

	case arkrpc.VTXOStatus_VTXO_STATUS_FORFEITING:
		return vtxo.VTXOStatusForfeiting, true

	case arkrpc.VTXOStatus_VTXO_STATUS_UNILATERAL_EXIT:
		return vtxo.VTXOStatusUnilateralExit, true

	default:
		return vtxo.VTXOStatusLive, false
	}
}

// saveRecoveredVTXO publishes the durable descriptor after a successful save.
// A previous write satisfies a failed retry only for the same commitment.
func (r *RPCServer) saveRecoveredVTXO(ctx context.Context,
	desc *vtxo.Descriptor) (bool, error) {

	if r.server.vtxoStore == nil {
		return false, fmt.Errorf("VTXO store not initialized")
	}

	saveErr := r.server.vtxoStore.SaveVTXO(ctx, desc)
	if errors.Is(saveErr, db.ErrVTXOCommitmentConflict) {
		return false, saveErr
	}
	stored, err := r.server.vtxoStore.GetVTXO(ctx, desc.Outpoint)
	if err != nil {
		return false, errors.Join(saveErr, err)
	}
	if stored == nil || stored.CommitmentTxID != desc.CommitmentTxID ||
		stored.Amount != desc.Amount ||
		!bytes.Equal(stored.PkScript, desc.PkScript) {
		return false, errors.Join(
			saveErr, fmt.Errorf("recovered VTXO %s differs from "+
				"stored descriptor", desc.Outpoint),
		)
	}

	// A matching duplicate can satisfy a failed write. An output retired
	// before this scan must not be announced to the manager as live.
	if saveErr == nil && !stored.Status.IsTerminal() {
		err := r.notifyRecoveredVTXOs(ctx, []*vtxo.Descriptor{stored})

		return err == nil, err
	}

	return false, nil
}

func (r *RPCServer) notifyRecoveredVTXOs(ctx context.Context,
	descs []*vtxo.Descriptor) error {

	if len(descs) == 0 || !r.server.vtxoMgrRef.IsSome() {
		return nil
	}

	var notifyErr error
	r.server.vtxoMgrRef.WhenSome(func(ref actor.ActorRef[
		vtxo.ManagerMsg, vtxo.ManagerResp,
	]) {

		notifyErr = ref.Tell(
			ctx, &vtxo.VTXOsMaterializedNotification{
				VTXOs: descs,
			},
		)
	})
	if notifyErr != nil {
		return fmt.Errorf("notify VTXO manager: %w", notifyErr)
	}

	return nil
}

func (r *RPCServer) recoverOORReceiveScripts(ctx context.Context,
	terms *libtypes.OperatorTerms, window uint32,
	result *WalletRecoveryResult) error {

	var registered *arkrpc.ListMyReceiveScriptsResponse
	err := retryRecoveryIndexerRPC(ctx, func(
		opts mailboxrpc.RPCOptions) error {

		var err error
		registered, err = r.server.indexer.ListMyReceiveScripts(
			ctx, opts,
		)

		return err
	})
	if err != nil {
		return fmt.Errorf("list registered receive scripts: %w", err)
	}

	registeredScripts := make(
		map[string]struct{},
		len(
			registered.GetScripts(),
		),
	)
	for _, script := range registered.GetScripts() {
		registeredScripts[string(script.GetPkScript())] = struct{}{}
	}

	packageStore := r.newLocalOORArtifactStore()
	handler := r.recoveryOORHandler(terms, packageStore)

	for i := uint32(0); i < window; i++ {
		keyDesc, err := r.server.proofKeyBackend.DeriveKey(
			ctx, keychain.KeyLocator{
				Family: oorReceiveKeyFamily,
				Index:  i,
			},
		)
		if err != nil {
			return fmt.Errorf("derive OOR key %d: %w", i, err)
		}

		pkScript, err := BuildPubKeyVTXOReceiveScript(
			keyDesc.PubKey, terms.PubKey, terms.VTXOExitDelay,
		)
		if err != nil {
			return fmt.Errorf("build OOR script %d: %w", i, err)
		}

		scriptPersisted := false
		persistScript := func() error {
			if scriptPersisted {
				return nil
			}

			source := db.OwnedReceiveScriptSourceSync
			err := packageStore.UpsertOwnedReceiveScript(
				ctx, db.OwnedReceiveScriptRecord{
					PkScript:       pkScript,
					ClientKey:      *keyDesc,
					OperatorPubKey: terms.PubKey,
					ExitDelay: int64(
						terms.VTXOExitDelay,
					),
					Source:     source,
					CreatedAt:  r.server.clk.Now(),
					LastUsedAt: fn.None[time.Time](),
				},
			)
			if err != nil {
				return fmt.Errorf("persist OOR script %d: %w",
					i, err)
			}

			scriptPersisted = true
			result.OORReceiveScripts++

			return nil
		}

		if _, ok := registeredScripts[string(pkScript)]; ok {
			if err := persistScript(); err != nil {
				return err
			}
		}

		idx := r.server.indexer.WithSigner(
			r.server.proofKeyBackend.ProofSigner(*keyDesc),
		)
		if err := r.recoverOOREventsForScript(
			ctx, idx, pkScript, persistScript, handler, result,
		); err != nil {
			return fmt.Errorf("recover OOR events for key %d: %w",
				i, err)
		}
	}

	return nil
}

// recoveryOORHandler wires the same expiry and persistence boundaries used
// by live OOR receive into the indexed event replay path.
func (r *RPCServer) recoveryOORHandler(
	terms *libtypes.OperatorTerms,
	packageStore *db.OORArtifactPersistenceStore,
) *oor.LocalPersistenceOutboxHandler {

	return &oor.LocalPersistenceOutboxHandler{
		Store:                      r.server.vtxoStore,
		PackageStore:               packageStore,
		OperatorKey:                terms.PubKey,
		ExitDelay:                  terms.VTXOExitDelay,
		AuthenticateIncomingExpiry: r.server.expiryAuthenticator,
		VerifyIncomingAssetPackage: r.server.incomingAssetVerifier(),

		// Recovery materializes receives without going through the
		// session actor, so the ledger emission the session behaviour
		// normally stages has to come from the handler itself. Without
		// it a recovered wallet holds VTXOs its ledger never saw
		// arrive.
		LedgerSink: fn.Some(ledger.NewSink(r.server.actorSystem)),
		NotifyIncomingVTXOs: func(ctx context.Context,
			descs []*vtxo.Descriptor) error {

			return r.notifyRecoveredVTXOs(ctx, descs)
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

			_ = ctx
			_ = sessionID
			_ = recipient
			_ = ark
			_ = finalCheckpoints

			return oor.IncomingVTXOMetadata{}, fmt.Errorf(
				"unexpected generic resolver call")
		},
	}
}

func (r *RPCServer) recoverOOREventsForScript(ctx context.Context,
	idx *indexer.Client, pkScript []byte, ensureScript func() error,
	handler *oor.LocalPersistenceOutboxHandler,
	result *WalletRecoveryResult) error {

	var afterEventID uint64
	for {
		var resp *arkrpc.ListOORRecipientEventsByScriptResponse
		err := retryRecoveryIndexerRPC(ctx, func(
			opts mailboxrpc.RPCOptions) error {

			var err error
			resp, err = idx.ListOORRecipientEventsByScriptTaproot(
				ctx, pkScript, afterEventID,
				recoveryOORPageSize, opts,
			)

			return err
		})
		if err != nil {
			return err
		}

		for _, event := range resp.GetEvents() {
			if event == nil {
				continue
			}

			if err := ensureScript(); err != nil {
				return err
			}

			err := r.materializeRecoveredOOREvent(
				ctx, idx, event, handler,
			)
			if err != nil {
				if errors.Is(
					err, oor.ErrInvalidIncomingAssetPackage,
				) {

					r.server.log.InfoS(
						ctx, "Skipping unverifiable "+
							"asset OOR event "+
							"during recovery",
						slog.Uint64(
							"event_id",
							event.GetEventId(),
						),
						slog.String(
							"reason", err.Error(),
						),
					)

					continue
				}

				return err
			}
			result.OOREvents++
		}

		nextCursor := resp.GetNextCursor()
		if nextCursor == 0 || nextCursor == afterEventID {
			break
		}

		afterEventID = nextCursor
	}

	return nil
}

// materializeRecoveredOOREvent replays a recovered package with freshly
// authenticated target ancestry and expiry. Existing package and descriptor
// persistence keep redelivery idempotent.
func (r *RPCServer) materializeRecoveredOOREvent(ctx context.Context,
	idx *indexer.Client, event *arkrpc.OORRecipientEvent,
	handler *oor.LocalPersistenceOutboxHandler) error {

	sessionHash, err := chainhash.NewHash(event.GetSessionId())
	if err != nil {
		return fmt.Errorf("parse OOR session id: %w", err)
	}
	sessionID := oor.SessionID(*sessionHash)

	incoming, err := oor.IncomingTransferEventFromResponse(
		sessionID, event.GetEventId(),
		&arkrpc.ListOORRecipientEventsByScriptResponse{
			Events: []*arkrpc.OORRecipientEvent{event},
		},
	)
	if err != nil {
		return fmt.Errorf("decode incoming event: %w", err)
	}

	recipients := oor.CloneArkRecipients(incoming.Recipients)
	if len(recipients) == 0 {
		recipients, err = oor.ExtractArkRecipients(incoming.ArkPSBT)
		if err != nil {
			return fmt.Errorf("extract recipients: %w", err)
		}
	}

	// One transfer can pay several of our scripts, but the event only
	// proves ownership of a single output. Each other output has its own
	// event under its own script, so hand the materializer just this one.
	// Passing the rest would make it demand metadata this scan step cannot
	// resolve.
	var eventRecipients []oor.ArkRecipientOutput
	metadataMatches := make(
		[]oor.IncomingMetadataMatch, 0, len(recipients),
	)
	for _, recipient := range recipients {
		if !bytes.Equal(
			recipient.PkScript, event.GetRecipientPkScript(),
		) ||
			recipient.OutputIndex != event.GetOutputIndex() {

			continue
		}

		// Recovery resolves metadata for every event it replays, so
		// this is as much of the recovery scan as the listing calls
		// above and has to survive a shed the same way. Left
		// single-shot it was the one call in the flow that turned an
		// operator's "slow down" into a failed InitWallet, and the
		// natural response to that is to re-run recovery from the
		// top, which re-mints a key for every script in the window.
		metadata, err := resolveIncomingMetadataWithRetry(
			build.ContextWithLogger(
				ctx, r.server.subLogger(Subsystem),
			),
			idx,
			sessionID,
			recipient,
			r.server.cfg.OORReceiveLimits(),
			retryRecoveryIndexerRPC,
		)
		if err != nil {
			return err
		}

		if r.server.expiryAuthenticator == nil {
			return fmt.Errorf("expiry authenticator not " +
				"initialized")
		}
		evidence, err := r.server.expiryAuthenticator(
			ctx, metadata.Ancestry,
		)
		if err != nil {
			return fmt.Errorf("authenticate recovered OOR output "+
				"%d expiry: %w", recipient.OutputIndex, err)
		}
		metadata.BatchExpiry = evidence.BatchExpiry
		metadata.CreatedHeight = evidence.EarliestCommitmentHeight
		metadata.ExpiryAuthenticated = true

		eventRecipients = append(eventRecipients, recipient)
		metadataMatches = append(metadataMatches,
			oor.IncomingMetadataMatch{
				OutputIndex: recipient.OutputIndex,
				Metadata:    metadata,
			},
		)
	}

	if len(eventRecipients) == 0 {
		return fmt.Errorf("incoming event output %d does not match "+
			"the transfer's recipients", event.GetOutputIndex())
	}

	_, err = handler.Handle(
		ctx, sessionID, &oor.MaterializeIncomingVTXOsRequest{
			SessionID:            sessionID,
			ArkPSBT:              incoming.ArkPSBT,
			FinalCheckpointPSBTs: incoming.FinalCheckpointPSBTs,
			Recipients:           eventRecipients,
			MetadataMatches:      metadataMatches,
			AncestorPackages:     incoming.AncestorPackages,
			TaprootAssetTransfer: incoming.TaprootAssetTransfer,
		},
	)
	if err != nil {
		return fmt.Errorf("materialize incoming event: %w", err)
	}

	return nil
}
