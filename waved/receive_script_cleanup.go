package waved

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"time"

	"github.com/btcsuite/btclog/v2"
	"github.com/lightninglabs/wavelength/db"
	"github.com/lightninglabs/wavelength/indexer"
	"github.com/lightninglabs/wavelength/vtxo"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	// receiveScriptJanitorInterval is how often the background janitor
	// sweeps materialized single-use receive scripts and legacy expired
	// receive-swap claim scripts that are still registered on the indexer.
	receiveScriptJanitorInterval = 10 * time.Minute

	// receiveScriptJanitorSweepTimeout bounds one janitor sweep pass so a
	// slow or offline indexer cannot wedge shutdown or overlap passes.
	receiveScriptJanitorSweepTimeout = 2 * time.Minute

	// expiredReceiveSwapUnregisterGrace is how long past a terminal
	// unfunded receive swap's invoice deadline the janitor waits before
	// unregistering its legacy claim receive script.
	expiredReceiveSwapUnregisterGrace = time.Hour

	// single-use internal receive-script labels that are never handed to
	// external senders and can be unregistered once their VTXO lands.
	swapReceiveClaimScriptLabel = "swap-receive-claim"
	swapPayRefundScriptLabel    = "swap-pay-refund"
	swapRestoreScriptLabel      = "swap-restore"
	creditRedeemScriptLabel     = "credit-redeem"
)

// ExpiredReceiveSwapScriptProvider supplies claim receive scripts belonging to
// terminal receive swaps that expired or failed without ever funding a vHTLC.
// This lets the daemon unregister claim scripts leaked by older versions that
// allocated them eagerly before invoice payment.
type ExpiredReceiveSwapScriptProvider interface {
	ListExpiredUnfundedReceiveScripts(ctx context.Context,
		cutoff time.Time) ([][]byte, error)
}

// receiveScriptCleanupStore is the narrow store surface needed by post-
// materialization unregistration and the periodic receive-script janitor.
type receiveScriptCleanupStore interface {
	ownedReceiveScriptLookup
	ownedReceiveScriptUnregisterMarker

	ListMaterializedPendingUnregister(ctx context.Context) (
		[]db.OwnedReceiveScriptRecord, error)
}

// isSingleUseInternalReceiveScriptLabel reports whether label identifies an
// internal single-use receive script that only ever receives one self-transfer
// or swap/credit payout. User-facing receive scripts ("oor receive", empty, or
// custom labels) return false so they are never auto-unregistered.
func isSingleUseInternalReceiveScriptLabel(label string) bool {
	switch label {
	case defaultOORChangeScriptLabel,
		swapReceiveClaimScriptLabel,
		swapPayRefundScriptLabel,
		swapRestoreScriptLabel,
		creditRedeemScriptLabel:
		return true

	default:
		return false
	}
}

// routingPkScriptForDescriptor returns the base receive pkScript registered in
// owned_receive_scripts for desc. Plain BTC VTXOs match desc.PkScript directly;
// Taproot Asset VTXOs compose an asset commitment beside the base policy, so
// their routing script is derived from the standard VTXO policy keys.
func routingPkScriptForDescriptor(desc *vtxo.Descriptor) []byte {
	if desc == nil {
		return nil
	}

	if desc.TaprootAssetRoot == nil {
		return desc.PkScript
	}

	if desc.ClientKey.PubKey == nil || desc.OperatorKey == nil {
		return desc.PkScript
	}

	routingScript, err := BuildPubKeyVTXOReceiveScript(
		desc.ClientKey.PubKey, desc.OperatorKey, desc.RelativeExpiry,
	)
	if err != nil {
		return desc.PkScript
	}

	return routingScript
}

// RegisterExpiredReceiveSwapScriptProvider wires the optional swap-store source
// of legacy expired unfunded receive-swap claim scripts for background
// unregistration.
func (r *RPCServer) RegisterExpiredReceiveSwapScriptProvider(
	provider ExpiredReceiveSwapScriptProvider) error {

	if r == nil || r.server == nil {
		return status.Errorf(codes.Unavailable, "server not "+
			"initialized")
	}

	r.server.setExpiredReceiveSwapScriptProvider(provider)

	return nil
}

// setExpiredReceiveSwapScriptProvider stores provider under a lock so startup
// and background sweeps observe it safely.
func (s *Server) setExpiredReceiveSwapScriptProvider(
	provider ExpiredReceiveSwapScriptProvider) {

	s.expiredSwapScriptsMu.Lock()
	s.expiredSwapScripts = provider
	s.expiredSwapScriptsMu.Unlock()
}

// expiredSwapScriptProvider returns the registered swap-store provider, or nil
// when the swap runtime is not attached.
func (s *Server) expiredSwapScriptProvider() ExpiredReceiveSwapScriptProvider {
	s.expiredSwapScriptsMu.Lock()
	defer s.expiredSwapScriptsMu.Unlock()

	return s.expiredSwapScripts
}

// newOORReceiveScriptStore builds a store handle over the daemon database for
// receive-script cleanup operations.
func (s *Server) newOORReceiveScriptStore() *db.OORArtifactPersistenceStore {
	if s == nil || s.db == nil || s.clk == nil {
		return nil
	}

	dbStore := db.NewStore(
		s.db.DB, s.db.Queries, s.db.Backend(),
		s.subLogger(db.Subsystem),
	)

	return dbStore.NewOORArtifactStore(s.clk)
}

// unregisterMaterializedSingleUseScripts removes indexer registrations for any
// single-use internal receive scripts whose VTXOs just materialized locally.
// Errors are logged at Debug and ignored because the periodic janitor retries.
func (s *Server) unregisterMaterializedSingleUseScripts(ctx context.Context,
	descs []*vtxo.Descriptor) {

	if s == nil || s.indexer == nil || len(descs) == 0 {
		return
	}

	store := s.newOORReceiveScriptStore()
	if store == nil {
		return
	}

	_, signerFactory, err := s.indexerProofNextKeyOps()
	if err != nil {
		return
	}

	unregisterMaterializedReceiveScripts(
		ctx, s.indexer, store, signerFactory, descs, s.clk.Now(), s.log,
	)
}

// unregisterMaterializedReceiveScripts unregisters single-use internal receive
// scripts corresponding to newly materialized VTXOs.
func unregisterMaterializedReceiveScripts(ctx context.Context,
	idx *indexer.Client, store receiveScriptCleanupStore,
	signerFactory OORReceiveScriptSignerFactory, descs []*vtxo.Descriptor,
	now time.Time, log btclog.Logger) int {

	if idx == nil || store == nil || signerFactory == nil ||
		len(descs) == 0 {
		return 0
	}
	if log == nil {
		log = btclog.Disabled
	}

	seen := make(map[string]struct{}, len(descs))
	unregistered := 0

	for _, desc := range descs {
		if ctx.Err() != nil {
			break
		}

		pkScript := routingPkScriptForDescriptor(desc)
		if len(pkScript) == 0 {
			continue
		}

		key := string(pkScript)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}

		rec, err := store.LookupOwnedReceiveScript(ctx, pkScript)
		if err != nil {
			if !errors.Is(err, sql.ErrNoRows) {
				log.DebugS(ctx, "Failed to look up owned "+
					"receive script after materialization",
					slog.String("err", err.Error()),
					btclog.Hex("pk_script", pkScript),
				)
			}

			continue
		}

		if rec.UnregisteredAt.IsSome() ||
			!isSingleUseInternalReceiveScriptLabel(
				rec.RegistrationLabel,
			) {

			continue
		}

		removed, err := UnregisterOwnedOORReceiveScript(
			ctx, idx, store, signerFactory, *rec, now,
		)
		if err != nil {
			log.DebugS(ctx, "Deferred unregister for materialized "+
				"single-use receive script",
				slog.String("err", err.Error()),
				slog.String("label", rec.RegistrationLabel),
				btclog.Hex("pk_script", pkScript),
			)

			continue
		}

		if removed {
			unregistered++
		}
	}

	if unregistered > 0 {
		log.DebugS(ctx, "Unregistered materialized single-use "+
			"receive scripts",
			slog.Int("count", unregistered),
		)
	}

	return unregistered
}

// sweepReceiveScriptRegistrations performs one full janitor pass:
//  1. Unregisters single-use internal scripts that already materialized a VTXO
//     (recovering from crashes or transient errors in the immediate hook).
//  2. Unregisters claim scripts left behind by terminal unfunded receive swaps
//     past their deadline grace window (cleaning up pre-fix wallets).
func sweepReceiveScriptRegistrations(ctx context.Context, idx *indexer.Client,
	store receiveScriptCleanupStore,
	signerFactory OORReceiveScriptSignerFactory,
	expiredSwaps ExpiredReceiveSwapScriptProvider, now time.Time,
	grace time.Duration, log btclog.Logger) int {

	if idx == nil || store == nil || signerFactory == nil {
		return 0
	}
	if log == nil {
		log = btclog.Disabled
	}

	unregistered := 0
	seen := make(map[string]struct{})

	materialized, err := store.ListMaterializedPendingUnregister(ctx)
	if err != nil {
		log.DebugS(ctx, "Failed to list materialized receive scripts "+
			"pending unregister",
			slog.String("err", err.Error()),
		)
	} else {
		unregistered += unregisterPendingMaterializedScripts(
			ctx, idx, store, signerFactory, materialized, seen, now,
			log,
		)
	}

	if expiredSwaps != nil && ctx.Err() == nil {
		unregistered += sweepExpiredUnfundedReceiveScripts(
			ctx, idx, store, signerFactory, expiredSwaps, seen, now,
			grace, log,
		)
	}

	if unregistered > 0 {
		log.InfoS(ctx, "Unregistered stale receive scripts on indexer",
			slog.Int("count", unregistered),
		)
	}

	return unregistered
}

// unregisterPendingMaterializedScripts unregisters single-use internal scripts
// that already have a materialized VTXO row and records them in seen.
func unregisterPendingMaterializedScripts(ctx context.Context,
	idx *indexer.Client, store receiveScriptCleanupStore,
	signerFactory OORReceiveScriptSignerFactory,
	records []db.OwnedReceiveScriptRecord, seen map[string]struct{},
	now time.Time, log btclog.Logger) int {

	unregistered := 0
	for _, rec := range records {
		if ctx.Err() != nil {
			return unregistered
		}

		if rec.UnregisteredAt.IsSome() ||
			!isSingleUseInternalReceiveScriptLabel(
				rec.RegistrationLabel,
			) {

			continue
		}

		seen[string(rec.PkScript)] = struct{}{}

		removed, err := UnregisterOwnedOORReceiveScript(
			ctx, idx, store, signerFactory, rec, now,
		)
		if err != nil {
			log.DebugS(ctx, "Failed to unregister materialized "+
				"receive script",
				slog.String("err", err.Error()),
				slog.String("label", rec.RegistrationLabel),
				btclog.Hex("pk_script", rec.PkScript),
			)

			continue
		}

		if removed {
			unregistered++
		}
	}

	return unregistered
}

// sweepExpiredUnfundedReceiveScripts unregisters claim scripts left behind by
// terminal unfunded receive swaps past their deadline grace window.
func sweepExpiredUnfundedReceiveScripts(ctx context.Context,
	idx *indexer.Client, store receiveScriptCleanupStore,
	signerFactory OORReceiveScriptSignerFactory,
	expiredSwaps ExpiredReceiveSwapScriptProvider, seen map[string]struct{},
	now time.Time, grace time.Duration, log btclog.Logger) int {

	cutoff := now.Add(-grace)
	expiredScripts, err := expiredSwaps.ListExpiredUnfundedReceiveScripts(
		ctx, cutoff,
	)
	if err != nil {
		log.DebugS(ctx, "Failed to list expired unfunded receive "+
			"swap scripts",
			slog.String("err", err.Error()),
		)

		return 0
	}

	unregistered := 0
	for _, pkScript := range expiredScripts {
		if ctx.Err() != nil {
			return unregistered
		}

		if len(pkScript) == 0 {
			continue
		}

		key := string(pkScript)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}

		rec, err := store.LookupOwnedReceiveScript(ctx, pkScript)
		if err != nil {
			if !errors.Is(err, sql.ErrNoRows) {
				log.DebugS(ctx, "Failed to look up expired "+
					"swap receive script",
					slog.String("err", err.Error()),
					btclog.Hex("pk_script", pkScript),
				)
			}

			continue
		}

		if rec.UnregisteredAt.IsSome() {
			continue
		}

		removed, err := UnregisterOwnedOORReceiveScript(
			ctx, idx, store, signerFactory, *rec, now,
		)
		if err != nil {
			log.DebugS(ctx, "Failed to unregister expired swap "+
				"receive script",
				slog.String("err", err.Error()),
				btclog.Hex("pk_script", pkScript),
			)

			continue
		}

		if removed {
			unregistered++
		}
	}

	return unregistered
}

// runReceiveScriptJanitorSweep executes one bounded janitor sweep against the
// server's live indexer and stores.
func (s *Server) runReceiveScriptJanitorSweep(parentCtx context.Context) {
	if s == nil || s.indexer == nil {
		return
	}

	store := s.newOORReceiveScriptStore()
	if store == nil {
		return
	}

	_, signerFactory, err := s.indexerProofNextKeyOps()
	if err != nil {
		return
	}

	sweepCtx, cancel := context.WithTimeout(
		parentCtx, receiveScriptJanitorSweepTimeout,
	)
	defer cancel()

	sweepReceiveScriptRegistrations(
		sweepCtx, s.indexer, store, signerFactory,
		s.expiredSwapScriptProvider(), s.clk.Now(),
		expiredReceiveSwapUnregisterGrace, s.log,
	)
}

// startReceiveScriptJanitor launches the daemon-owned background janitor loop
// once wallet startup completes. It is tied to s.runCtx so it outlives startup
// RPCs and stops cleanly on daemon shutdown.
func (s *Server) startReceiveScriptJanitor() {
	if s == nil || s.runCtx == nil {
		return
	}

	s.receiveScriptJanitorOnce.Do(func() {
		runCtx := s.runCtx
		go func() {
			s.runReceiveScriptJanitorSweep(runCtx)

			ticker := time.NewTicker(receiveScriptJanitorInterval)
			defer ticker.Stop()

			for {
				select {
				case <-runCtx.Done():
					return

				case <-ticker.C:
					s.runReceiveScriptJanitorSweep(runCtx)
				}
			}
		}()
	})
}
