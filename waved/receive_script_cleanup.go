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

	// receiveScriptCleanupBuffer bounds queued post-commit cleanup work.
	receiveScriptCleanupBuffer = 16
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

// queueReceiveScriptCleanup hands off committed outputs without waiting for
// the indexer. A full queue is safe because the periodic sweep reads the rows.
func (s *Server) queueReceiveScriptCleanup(descs []*vtxo.Descriptor) {
	if len(descs) == 0 {
		return
	}

	select {
	case s.receiveScriptCleanupRequests <- descs:
	default:
	}
}

// receiveScriptUnregister removes one observed registration generation.
type receiveScriptUnregister func(context.Context, db.OwnedReceiveScriptRecord,
	time.Time) (bool, error)

// receiveScriptRemover shares the RPC's keyed lock so a renewal cannot cross
// the check, remote unregister and conditional local write.
func (r *RPCServer) receiveScriptRemover(idx *indexer.Client,
	store receiveScriptCleanupStore,
	signerFactory OORReceiveScriptSignerFactory) receiveScriptUnregister {

	return func(ctx context.Context, rec db.OwnedReceiveScriptRecord,
		now time.Time) (bool, error) {

		if rec.IdempotencyKey != "" {
			release, err := r.acquireReceiveScriptLock(
				ctx, rec.IdempotencyKey,
			)
			if err != nil {
				return false, err
			}
			defer release()

			current, err := store.LookupOwnedReceiveScript(
				ctx, rec.PkScript,
			)
			if err != nil {
				return false, err
			}
			rpcKey := current.RegistrationRPCKey
			if rpcKey != rec.RegistrationRPCKey {

				// Let the next pass select the renewed row.
				return false, nil
			}
			rec = *current
		}

		return UnregisterOwnedOORReceiveScript(
			ctx, idx, store, signerFactory, rec, now,
		)
	}
}

// retiresOnMaterialization reports whether any output at rec's script proves
// its payout landed. Only OOR change qualifies: the wallet's own submission
// first reveals that script. Other single-use scripts are handed to a payer in
// advance, who could pay a dust output there before the real payout.
func retiresOnMaterialization(rec *db.OwnedReceiveScriptRecord) bool {
	return rec.SingleUse && rec.IdempotencyKey == "" &&
		rec.RegistrationLabel == defaultOORChangeScriptLabel
}

// unregisterMaterializedReceiveScripts unregisters OOR change scripts
// corresponding to newly materialized VTXOs.
func unregisterMaterializedReceiveScripts(ctx context.Context,
	store receiveScriptCleanupStore, remove receiveScriptUnregister,
	descs []*vtxo.Descriptor, now time.Time, log btclog.Logger) int {

	if len(descs) == 0 {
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
			!retiresOnMaterialization(rec) {

			continue
		}

		removed, err := remove(ctx, *rec, now)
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
//  1. Unregisters OOR change scripts that already materialized a VTXO
//     (recovering from crashes or transient errors in the immediate hook).
//  2. Unregisters scripts that terminal swap rows establish are retired.
//  3. Reclaims legacy change scripts proven by outgoing dispatch records.
func sweepReceiveScriptRegistrations(ctx context.Context,
	store receiveScriptCleanupStore, remove receiveScriptUnregister,
	retiredSwaps RetiredSwapScriptProvider, now time.Time,
	grace time.Duration, log btclog.Logger) int {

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
			ctx, remove, materialized, seen, now, log,
		)
	}

	if retiredSwaps != nil && ctx.Err() == nil {
		unregistered += sweepRetiredSwapScripts(
			ctx, store, remove, retiredSwaps, seen, now, grace, log,
		)
	}

	if ctx.Err() == nil {
		unregistered += sweepLegacyChangeScripts(
			ctx, store, remove, seen, now, log,
		)
	}

	if unregistered > 0 {
		log.InfoS(ctx, "Unregistered stale receive scripts on indexer",
			slog.Int("count", unregistered),
		)
	}

	return unregistered
}

// unregisterPendingMaterializedScripts unregisters OOR change scripts that
// already have a materialized VTXO row and records them in seen.
func unregisterPendingMaterializedScripts(ctx context.Context,
	remove receiveScriptUnregister,
	records []db.OwnedReceiveScriptRecord, seen map[string]struct{},
	now time.Time, log btclog.Logger) int {

	unregistered := 0
	for _, rec := range records {
		if ctx.Err() != nil {
			return unregistered
		}

		if rec.UnregisteredAt.IsSome() ||
			!retiresOnMaterialization(&rec) {

			continue
		}

		seen[string(rec.PkScript)] = struct{}{}

		removed, err := remove(ctx, rec, now)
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
	store receiveScriptCleanupStore, remove receiveScriptUnregister,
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
			ctx, store, remove, seen, scripts, source.materialized,
			now, log,
		)
	}

	return unregistered
}

// unregisterRetiredScripts uses terminal swap state or durable OOR output
// provenance as evidence that these exact destinations can be retired.
func unregisterRetiredScripts(ctx context.Context,
	store receiveScriptCleanupStore, remove receiveScriptUnregister,
	seen map[string]struct{},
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

		removed, err := remove(ctx, *rec, now)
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
func sweepLegacyChangeScripts(ctx context.Context,
	store receiveScriptCleanupStore, remove receiveScriptUnregister,
	seen map[string]struct{},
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
		ctx, store, remove, seen, scripts, false, now, log,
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

// runReceiveScriptJanitor services committed outputs and periodically scans
// the durable inventory after wallet services publish readiness.
func (s *Server) runReceiveScriptJanitor(ctx context.Context,
	requests <-chan []*vtxo.Descriptor) {

	select {
	case <-s.DaemonReady():
	case <-ctx.Done():
		return
	}

	if ctx.Err() != nil || s.indexer == nil || s.rpcServer == nil {
		return
	}
	store := s.newOORReceiveScriptStore()
	if store == nil {
		return
	}
	signerFactory, err := s.indexerProofSignerFactory()
	if err != nil {
		return
	}

	remove := s.rpcServer.receiveScriptRemover(
		s.indexer, store, signerFactory,
	)
	ticker := time.NewTicker(receiveScriptJanitorInterval)
	defer ticker.Stop()

	sweep := func(ctx context.Context) {
		passCtx, cancel := context.WithTimeout(
			ctx, receiveScriptJanitorSweepTimeout,
		)
		defer cancel()

		sweepReceiveScriptRegistrations(
			passCtx, store, remove, s.retiredSwapScriptProvider(),
			s.clk.Now(), expiredReceiveSwapUnregisterGrace, s.log,
		)
	}
	sweep(ctx)

	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
			return

		case <-ticker.C:
			sweep(ctx)

		case descs := <-requests:
			passCtx, cancel := context.WithTimeout(
				ctx, receiveScriptJanitorSweepTimeout,
			)
			unregisterMaterializedReceiveScripts(
				passCtx, store, remove, descs, s.clk.Now(),
				s.log,
			)
			cancel()
		}
	}
}

// startReceiveScriptJanitor starts one daemon-owned worker. Its cleanup
// cancels and joins even if wallet startup fails before publishing readiness.
func (s *Server) startReceiveScriptJanitor(runCtx context.Context) func() {
	requests := make(chan []*vtxo.Descriptor, receiveScriptCleanupBuffer)
	s.receiveScriptCleanupRequests = requests

	ctx, cancel := context.WithCancel(runCtx)
	done := make(chan struct{})
	go func() {
		defer close(done)

		s.runReceiveScriptJanitor(ctx, requests)
	}()

	return func() {
		cancel()
		<-done
	}
}
