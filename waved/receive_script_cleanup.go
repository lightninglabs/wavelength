package waved

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"time"

	"github.com/btcsuite/btclog/v2"
	"github.com/lightninglabs/wavelength/db"
	"github.com/lightninglabs/wavelength/db/sqlc"
	"github.com/lightninglabs/wavelength/indexer"
	"github.com/lightninglabs/wavelength/oor"
	"github.com/lightninglabs/wavelength/vtxo"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	// receiveScriptJanitorInterval is how often the background janitor
	// sweeps materialized and retired wallet destinations that are still
	// registered on the indexer.
	receiveScriptJanitorInterval = 10 * time.Minute

	// receiveScriptJanitorSweepTimeout bounds one janitor sweep pass so a
	// slow or offline indexer cannot wedge shutdown or overlap passes.
	receiveScriptJanitorSweepTimeout = 2 * time.Minute

	// expiredReceiveSwapUnregisterGrace is how long past a terminal
	// unfunded receive swap's invoice deadline the janitor waits before
	// unregistering its legacy claim receive script.
	expiredReceiveSwapUnregisterGrace = time.Hour
)

// RetiredSwapScriptProvider supplies destinations owned by terminal swaps.
// Legacy rows can be retired using swap state even without single-use tags.
type RetiredSwapScriptProvider interface {
	ListExpiredUnfundedReceiveScripts(ctx context.Context,
		cutoff time.Time) ([][]byte, error)

	ListCompletedReceiveClaimScripts(ctx context.Context) ([][]byte, error)

	ListCompletedPayRefundScripts(ctx context.Context) ([][]byte, error)
}

// receiveScriptCleanupStore is the narrow store surface needed by post-
// materialization unregistration and the periodic receive-script janitor.
type receiveScriptCleanupStore interface {
	ownedReceiveScriptLookup
	ownedReceiveScriptUnregisterMarker

	ListMaterializedPendingUnregister(ctx context.Context) (
		[]db.OwnedReceiveScriptRecord, error)

	HasMaterializedReceiveOutput(ctx context.Context,
		pkScript []byte) (bool, error)

	ListLegacyReceiveScriptChangeCandidates(ctx context.Context) (
		[]sqlc.ListLegacyReceiveScriptChangeCandidatesRow, error)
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

// RegisterRetiredSwapScriptProvider wires the optional swap-store source of
// retired payout destinations for background unregistration.
func (r *RPCServer) RegisterRetiredSwapScriptProvider(
	provider RetiredSwapScriptProvider) error {

	if r == nil || r.server == nil {
		return status.Errorf(codes.Unavailable, "server not "+
			"initialized")
	}

	r.server.setRetiredSwapScriptProvider(provider)

	return nil
}

// setRetiredSwapScriptProvider stores provider under a lock so startup
// and background sweeps observe it safely.
func (s *Server) setRetiredSwapScriptProvider(
	provider RetiredSwapScriptProvider) {

	s.retiredSwapScriptsMu.Lock()
	s.retiredSwapScripts = provider
	s.retiredSwapScriptsMu.Unlock()
}

// retiredSwapScriptProvider returns the registered swap-store provider, or nil
// when the swap runtime is not attached.
func (s *Server) retiredSwapScriptProvider() RetiredSwapScriptProvider {
	s.retiredSwapScriptsMu.Lock()
	defer s.retiredSwapScriptsMu.Unlock()

	return s.retiredSwapScripts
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

		if rec.UnregisteredAt.IsSome() || !rec.SingleUse {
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
//  2. Unregisters scripts that terminal swap rows establish are retired.
//  3. Reclaims legacy change scripts proven by outgoing dispatch records.
func sweepReceiveScriptRegistrations(ctx context.Context, idx *indexer.Client,
	store receiveScriptCleanupStore,
	signerFactory OORReceiveScriptSignerFactory,
	retiredSwaps RetiredSwapScriptProvider, now time.Time,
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

	if retiredSwaps != nil && ctx.Err() == nil {
		unregistered += sweepRetiredSwapScripts(
			ctx, idx, store, signerFactory, retiredSwaps, seen, now,
			grace, log,
		)
	}

	if ctx.Err() == nil {
		unregistered += sweepLegacyChangeScripts(
			ctx, idx, store, signerFactory, seen, now, log,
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

		if rec.UnregisteredAt.IsSome() || !rec.SingleUse {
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

// sweepRetiredSwapScripts checks each terminal payout source independently so
// a failed query cannot prevent the others from returning quota.
func sweepRetiredSwapScripts(ctx context.Context,
	idx *indexer.Client, store receiveScriptCleanupStore,
	signerFactory OORReceiveScriptSignerFactory,
	swaps RetiredSwapScriptProvider, seen map[string]struct{},
	now time.Time, grace time.Duration, log btclog.Logger) int {

	sources := []struct {
		list         func(context.Context) ([][]byte, error)
		materialized bool
	}{
		{list: func(ctx context.Context) ([][]byte, error) {
			return swaps.ListExpiredUnfundedReceiveScripts(
				ctx, now.Add(-grace),
			)
		}},
		{
			list: swaps.ListCompletedPayRefundScripts,
		},
		{
			list:         swaps.ListCompletedReceiveClaimScripts,
			materialized: true,
		},
	}

	unregistered := 0
	for _, source := range sources {
		scripts, err := source.list(ctx)
		if err != nil {
			log.DebugS(ctx, "Failed to list retired swap scripts",
				slog.String("err", err.Error()),
			)

			continue
		}

		unregistered += unregisterRetiredScripts(
			ctx, idx, store, signerFactory, seen, scripts,
			source.materialized, now, log,
		)
	}

	return unregistered
}

// unregisterRetiredScripts uses terminal swap state or durable OOR output
// provenance as evidence that these exact destinations can be retired.
func unregisterRetiredScripts(ctx context.Context, idx *indexer.Client,
	store receiveScriptCleanupStore,
	signerFactory OORReceiveScriptSignerFactory, seen map[string]struct{},
	scripts [][]byte, requireMaterialized bool, now time.Time,
	log btclog.Logger) int {

	unregistered := 0
	for _, pkScript := range scripts {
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
				log.DebugS(ctx, "Failed to look up retired "+
					"receive script",
					slog.String("err", err.Error()),
					btclog.Hex("pk_script", pkScript),
				)
			}

			continue
		}

		if rec.UnregisteredAt.IsSome() {
			continue
		}

		if requireMaterialized {
			materialized, err := store.HasMaterializedReceiveOutput(
				ctx, pkScript,
			)
			if err != nil {
				log.DebugS(ctx, "Failed to check retired "+
					"receive output",
					slog.String("err", err.Error()),
				)
			}
			if err != nil || !materialized {
				continue
			}
		}

		removed, err := UnregisterOwnedOORReceiveScript(
			ctx, idx, store, signerFactory, *rec, now,
		)
		if err != nil {
			log.DebugS(ctx, "Failed to unregister retired "+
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

// sweepLegacyChangeScripts retires materialized change destinations identified
// by a durable dispatch proof. Unkeyed sends lack a caller-recipient proof, so
// their old registrations must age out naturally.
func sweepLegacyChangeScripts(ctx context.Context, idx *indexer.Client,
	store receiveScriptCleanupStore,
	signerFactory OORReceiveScriptSignerFactory, seen map[string]struct{},
	now time.Time, log btclog.Logger) int {

	candidates, err := store.ListLegacyReceiveScriptChangeCandidates(ctx)
	if err != nil {
		log.DebugS(ctx, "Failed to list legacy change candidates",
			slog.String("err", err.Error()),
		)

		return 0
	}

	var scripts [][]byte
	for _, candidate := range candidates {
		if isLegacyChangeOutput(candidate) {
			scripts = append(scripts, candidate.PkScript)
		}
	}

	return unregisterRetiredScripts(
		ctx, idx, store, signerFactory, seen, scripts, false, now, log,
	)
}

// isLegacyChangeOutput checks whether the owned output was added by the daemon
// beyond the recorded caller recipients of the outgoing transfer.
func isLegacyChangeOutput(
	candidate sqlc.ListLegacyReceiveScriptChangeCandidatesRow) bool {

	if candidate.OutpointIndex < 0 {
		return false
	}

	index := uint32(candidate.OutpointIndex)
	if oor.IsOutgoingAssetReplayData(candidate.RequestData) {
		replay, err := oor.DecodeOutgoingAssetReplayData(
			candidate.RequestData,
		)

		return err == nil && replay.OutputIndex != index &&
			(replay.AssetChangeAmount > 0 ||
				replay.SenderBtcChangeSat > 0)
	}

	recipients, err := oor.OutgoingReplayRecipients(candidate.RequestData)
	if err != nil || len(recipients) == 0 {
		return false
	}
	for _, recipient := range recipients {
		if recipient.OutputIndex == index {
			return false
		}
	}

	return true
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
		s.retiredSwapScriptProvider(), s.clk.Now(),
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
