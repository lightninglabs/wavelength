package waved

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/wire/v2"
	tapsdk "github.com/lightninglabs/tap-sdk"
	"github.com/lightninglabs/wavelength/arkrpc"
	"github.com/lightninglabs/wavelength/lib/types"
	"github.com/lightninglabs/wavelength/vtxo"
	"github.com/lightninglabs/wavelength/waverpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

const errAssetRefreshNeedsBTCOrFreeWindow = "asset VTXO refresh requires at " +
	"least one plain Bitcoin VTXO in the selection to fund round fees " +
	"unless all selected VTXOs are inside the free refresh window"

// refreshOperatorTermsTimeout bounds the best-effort GetInfo refresh used to
// validate asset refresh policy so a slow or unresponsive operator never
// consumes the caller's RPC deadline before falling back to cached terms.
const refreshOperatorTermsTimeout = time.Second

// refreshQuoteKey dedupes operator EstimateFee calls across the selected
// VTXOs. The operator quote is a pure function of (amount, remaining
// blocks) — VTXOs from the same round share an expiry, so a wallet-wide
// dry run typically collapses to a handful of distinct quotes instead of
// one round-trip per VTXO.
type refreshQuoteKey struct {
	amountSat       int64
	remainingBlocks uint32
}

// refreshDryRunPreview services the dry_run branch of RefreshVTXOs: it
// resolves the selected VTXOs against the SQL store, echoes the preview
// outpoint list, and attaches the advisory fee estimate. It runs before
// the wallet-ready gate (mirroring the LeaveVTXOs dry-run ordering) so
// callers can preview a refresh — including its cost — without an
// unlocked wallet; everything it needs is the SQL VTXO view, the chain
// tip, and the operator connection.
func (r *RPCServer) refreshDryRunPreview(ctx context.Context,
	explicit []wire.OutPoint, all bool) (*waverpc.RefreshVTXOsResponse,
	error) {

	// A store-less daemon (partially wired setups, tests) cannot
	// resolve amounts or lifetimes: keep the pre-existing preview
	// echo for explicit outpoints and degrade the estimate instead
	// of dropping the echo along with it. The selection=all echo is
	// empty here by construction, matching the LeaveVTXOs nil-store
	// tolerance.
	if r.server.vtxoStore == nil {
		outpointStrs := make([]string, 0, len(explicit))
		for _, op := range explicit {
			outpointStrs = append(
				outpointStrs,
				fmt.Sprintf("%s:%d", op.Hash, op.Index),
			)
		}

		resp := &waverpc.RefreshVTXOsResponse{
			QueuedOutpoints: outpointStrs,
			Status:          "preview",
		}
		if len(explicit) > 0 {
			resp.FeeEstimate = &waverpc.RefreshFeeEstimate{
				EstimateError: "VTXO store unavailable; " +
					"fee estimate not computed",
			}
		}

		return resp, nil
	}

	descs, err := r.resolveRefreshPreviewTargets(ctx, explicit, all)
	if err != nil {
		return nil, err
	}

	outpointStrs := make([]string, 0, len(descs))
	for _, desc := range descs {
		outpointStrs = append(
			outpointStrs, fmt.Sprintf("%s:%d", desc.Outpoint.Hash,
				desc.Outpoint.Index),
		)
	}

	resp := &waverpc.RefreshVTXOsResponse{
		QueuedOutpoints: outpointStrs,
		Status:          "preview",
	}

	// An empty selection (refresh --all with no live VTXOs) has
	// nothing to price: leave fee_estimate unset rather than
	// attaching a vacuous zero-fee estimate a caller could misread
	// as "free".
	if len(descs) > 0 {
		resp.FeeEstimate = r.estimateRefreshFees(ctx, descs)
	}

	return resp, nil
}

// assetsEnabled reports whether Taproot Asset support is enabled in the daemon
// configuration.
func (r *RPCServer) assetsEnabled() bool {
	return r != nil && r.server != nil && r.server.cfg != nil &&
		r.server.cfg.Assets != nil && r.server.cfg.Assets.Enabled
}

// validateAssetRefreshTarget checks that an explicitly requested asset VTXO can
// be refreshed under the current daemon configuration and operator terms.
func validateAssetRefreshTarget(desc *vtxo.Descriptor, op wire.OutPoint,
	assetsOn bool, terms *types.OperatorTerms) error {

	if desc.TaprootAssetRoot == nil {
		return nil
	}
	if !assetsOn {
		return status.Errorf(codes.InvalidArgument, "asset VTXO %s:%d "+
			"refresh requires assets to be enabled", op.Hash,
			op.Index)
	}
	if desc.Status != vtxo.VTXOStatusLive {
		return status.Errorf(codes.FailedPrecondition, "asset VTXO "+
			"%s:%d is not live (status %v) and cannot be refreshed",
			op.Hash, op.Index, desc.Status)
	}
	if desc.TaprootAssetRef == "" || desc.TaprootAssetAmount == 0 {
		return status.Errorf(codes.FailedPrecondition, "asset VTXO "+
			"%s:%d is missing asset metadata", op.Hash, op.Index)
	}
	if _, err := tapsdk.ParseAssetRef(desc.TaprootAssetRef); err != nil {
		return status.Errorf(codes.FailedPrecondition, "asset VTXO "+
			"%s:%d has invalid asset ref: %v", op.Hash, op.Index,
			err)
	}
	if terms == nil || !operatorAdmitsAsset(terms, desc.TaprootAssetRef) {
		return status.Errorf(codes.FailedPrecondition, "asset VTXO "+
			"%s:%d asset %s is not admitted by the operator",
			op.Hash, op.Index, desc.TaprootAssetRef)
	}
	if floor := terms.EffectiveAssetCarrierFloor(); floor > 0 &&
		desc.Amount < floor {
		return status.Errorf(codes.FailedPrecondition, "asset VTXO "+
			"%s:%d carrier %d sat is below operator asset carrier "+
			"floor %d sat", op.Hash, op.Index, desc.Amount, floor)
	}

	return nil
}

// isRefreshableAssetTarget reports whether an asset VTXO is eligible for
// inclusion in a --all refresh selection.
func isRefreshableAssetTarget(desc *vtxo.Descriptor, assetsOn bool,
	terms *types.OperatorTerms) bool {

	if !assetsOn ||
		desc.Status != vtxo.VTXOStatusLive ||
		desc.TaprootAssetRef == "" ||
		desc.TaprootAssetAmount == 0 ||
		terms == nil ||
		!operatorAdmitsAsset(terms, desc.TaprootAssetRef) {
		return false
	}
	if floor := terms.EffectiveAssetCarrierFloor(); floor > 0 &&
		desc.Amount < floor {
		return false
	}

	return true
}

// hasPlainBTCDescriptor reports whether descs includes at least one non-asset
// VTXO capable of absorbing seal-time round fees.
func hasPlainBTCDescriptor(descs []*vtxo.Descriptor) bool {
	for _, desc := range descs {
		if desc.TaprootAssetRoot == nil {
			return true
		}
	}

	return false
}

// refreshOperatorTermsBestEffort refreshes cached operator terms when the
// operator connection is active and version-negotiated, so RefreshVTXOs
// checks free-window eligibility, asset admission, and carrier floor against
// current operator policy rather than a stale startup snapshot. If the
// operator is unreachable (e.g., offline preview), it falls back to the cached
// snapshot; the round FSM remains the fail-closed zero-fee enforcer at seal
// time.
func (r *RPCServer) refreshOperatorTermsBestEffort(
	ctx context.Context) *types.OperatorTerms {

	if r.server != nil && r.server.operatorArkClient() != nil &&
		r.server.arkProtocolVersion.Load() != 0 {

		fetchCtx, cancel := context.WithTimeout(
			ctx, refreshOperatorTermsTimeout,
		)
		defer cancel()

		if _, err := r.server.fetchCurrentOperatorPubKey(
			fetchCtx,
		); err != nil {

			r.server.log.DebugS(
				ctx, "Using cached operator terms for refresh "+
					"selection",
				slog.String("error", err.Error()),
			)
		}
	}

	return r.server.loadOperatorTerms()
}

// loadFreeRefreshWindowContext returns the current chain height and the
// operator's advertised free refresh window when the operator offers a
// positive free refresh window. When the operator advertises no free window,
// it returns (0, 0, nil). When a positive window is configured but the chain
// tip cannot be read, it returns a non-nil error so callers can surface
// Unavailable instead of misreporting a caller selection error.
func (r *RPCServer) loadFreeRefreshWindowContext(ctx context.Context,
	terms *types.OperatorTerms) (int32, uint32, error) {

	if terms == nil || terms.FreeRefreshWindowBlocks == 0 {
		return 0, 0, nil
	}

	height, err := r.currentBlockHeight(ctx)
	if err != nil {
		return 0, 0, err
	}
	if height <= 0 {
		return 0, 0, fmt.Errorf("chain height %d is not positive",
			height)
	}

	return height, terms.FreeRefreshWindowBlocks, nil
}

// allInFreeRefreshWindow reports whether every descriptor in descs falls
// strictly inside the operator's advertised free refresh window. It returns a
// non-nil error when a positive free window is configured but the chain tip is
// unavailable to verify membership.
func (r *RPCServer) allInFreeRefreshWindow(ctx context.Context,
	descs []*vtxo.Descriptor, terms *types.OperatorTerms) (bool, error) {

	height, window, err := r.loadFreeRefreshWindowContext(ctx, terms)
	if err != nil {
		return false, err
	}
	if window == 0 {
		return false, nil
	}

	for _, desc := range descs {
		if !vtxo.InFreeRefreshWindow(desc, height, window) {
			return false, nil
		}
	}

	return len(descs) > 0, nil
}

// resolveRefreshPreviewTargets maps the request selection onto full VTXO
// descriptors so the preview can price each target without the caller
// supplying amounts or lifetimes. Explicit outpoints are validated
// against the store: an unknown or non-live outpoint is a caller
// mistake and surfaces as InvalidArgument, because the real refresh can
// never execute it — a preview that echoed and priced it anyway would
// defeat dry_run's role as the validity probe behind the CLI's consent
// prompt. The caller guarantees a non-nil vtxoStore.
func (r *RPCServer) resolveRefreshPreviewTargets(ctx context.Context,
	explicit []wire.OutPoint, all bool) ([]*vtxo.Descriptor, error) {

	assetsOn := r.assetsEnabled()
	terms := r.server.loadOperatorTerms()
	if assetsOn {
		terms = r.refreshOperatorTermsBestEffort(ctx)
	}

	if all {
		// Read the recoverable set rather than the live one so
		// "refresh all" also reclaims expired VTXOs. An expired VTXO
		// is exactly what a user wants swept up here: it holds no
		// spendable value until it is reissued, and forfeiting it in
		// a round is the only way to get that value back.
		candidates, err := r.server.vtxoStore.ListRecoverableVTXOs(ctx)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "list "+
				"recoverable VTXOs: %v", err)
		}

		// Keep only VTXOs actually in LiveState or ExpiredState,
		// matching the real refresh path's filter: anything already
		// on its way through a round must not be double-counted in
		// the preview either.
		descs := make([]*vtxo.Descriptor, 0, len(candidates))
		for _, desc := range candidates {
			switch desc.Status {
			case vtxo.VTXOStatusLive, vtxo.VTXOStatusExpired:
			default:
				continue
			}

			// Skip asset VTXOs during --all refresh when assets
			// are disabled, the VTXO is expired, metadata is
			// incomplete, or the operator does not admit the asset,
			// so a plain Bitcoin --all never fails on an
			// unrefreshable asset carrier.
			if desc.TaprootAssetRoot != nil &&
				!isRefreshableAssetTarget(
					desc, assetsOn, terms,
				) {

				continue
			}

			descs = append(descs, desc)
		}

		// Asset refresh outputs are fixed at their carrier amount and
		// require a plain Bitcoin VTXO in the same selection to absorb
		// seal-time round fees unless the refresh qualifies for the
		// operator's free refresh window. When no plain Bitcoin VTXO
		// is present, keep only asset VTXOs strictly inside the free
		// refresh window so --all refreshes eligible free-window
		// assets and degrades to an empty selection otherwise.
		if !hasPlainBTCDescriptor(descs) {
			height, window, err := r.loadFreeRefreshWindowContext(
				ctx, terms,
			)
			if err != nil {
				r.server.log.InfoS(ctx, "Skipping asset-only "+
					"free-window refresh: chain height "+
					"unavailable",
					slog.String("error", err.Error()),
				)

				return []*vtxo.Descriptor{}, nil
			}
			if window == 0 {
				return []*vtxo.Descriptor{}, nil
			}

			free := make([]*vtxo.Descriptor, 0, len(descs))
			for _, desc := range descs {
				if vtxo.InFreeRefreshWindow(
					desc, height, window,
				) {

					free = append(free, desc)
				}
			}

			return free, nil
		}

		return descs, nil
	}

	descs := make([]*vtxo.Descriptor, 0, len(explicit))
	for _, op := range explicit {
		desc, err := r.server.vtxoStore.GetVTXO(ctx, op)
		if err != nil {
			if errors.Is(err, vtxo.ErrVTXONotFound) {
				return nil, status.Errorf(codes.InvalidArgument,
					"unknown VTXO outpoint %s:%d", op.Hash,
					op.Index)
			}

			return nil, status.Errorf(codes.Internal, "get VTXO "+
				"%s:%d: %v", op.Hash, op.Index, err)
		}

		// GetVTXO resolves rows in any lifecycle state; the --all
		// branch filters to Live and Expired, and the explicit
		// branch must match — a spent or in-flight VTXO would
		// preview as refreshable (and be priced) while the real
		// dispatch is guaranteed to fail on it.
		//
		// Expired is accepted because refreshing an expired VTXO is
		// exactly how its owner recovers the value: the operator
		// admits the forfeit, the round reissues the amount, and the
		// dispatch below succeeds. Rejecting it here would make the
		// recovery path unreachable through the RPC even though every
		// layer beneath it supports the flow.
		switch desc.Status {
		case vtxo.VTXOStatusLive, vtxo.VTXOStatusExpired:
		default:
			return nil, status.Errorf(codes.InvalidArgument,
				"VTXO %s:%d is not refreshable (status %v)",
				op.Hash, op.Index, desc.Status)
		}

		if err := validateAssetRefreshTarget(
			desc, op, assetsOn, terms,
		); err != nil {
			return nil, err
		}

		descs = append(descs, desc)
	}

	if len(descs) > 0 && !hasPlainBTCDescriptor(descs) {
		eligible, err := r.allInFreeRefreshWindow(ctx, descs, terms)
		if err != nil {
			return nil, status.Errorf(codes.Unavailable, "chain "+
				"height unavailable to verify free refresh "+
				"window: %v", err)
		}
		if !eligible {
			return nil, status.Error(
				codes.InvalidArgument,
				errAssetRefreshNeedsBTCOrFreeWindow,
			)
		}
	}

	return descs, nil
}

// degradeRefreshEstimate marks the estimate as degraded with the given
// caller-safe message. The locally computed waiver verdict survives
// degradation: a waiver-eligible selection keeps its explicit zero
// total, while any other degraded estimate leaves the total absent so a
// missing number can never be misread as a free refresh.
func degradeRefreshEstimate(est *waverpc.RefreshFeeEstimate,
	msg string) *waverpc.RefreshFeeEstimate {

	est.EstimateError = msg
	if est.FreeRefreshEligible {
		est.EstimatedTotalFeeSat = proto.Int64(0)
	}

	return est
}

// refreshQuoteSane rejects operator quotes carrying negative,
// beyond-money-supply, or internally inconsistent values. Such a quote
// is operator nonsense; it is contained here so a broken (or hostile)
// operator can neither render negative components, poison the
// selection total, nor advertise an itemization that doesn't reconcile
// with the total the seal charges.
func refreshQuoteSane(quote *arkrpc.EstimateFeeResponse) bool {
	// Bound every component individually before summing: three
	// values each capped at MaxSatoshi cannot overflow int64, so
	// the reconciliation below is wrap-free.
	maxSat := int64(btcutil.MaxSatoshi)
	components := []int64{
		quote.LiquidityFeeSat,
		quote.OnchainShareSat,
		quote.MarginSat,
	}
	var sum int64
	for _, c := range components {
		if c < 0 || c > maxSat {
			return false
		}
		sum += c
	}

	// The operator's fee schedule defines total_fee_sat as exactly
	// liquidity + on-chain share + margin; a quote whose parts
	// don't sum to its total is as nonsensical as a negative one.
	return quote.TotalFeeSat == sum && quote.TotalFeeSat <= maxSat
}

// estimateRefreshFees builds the advisory RefreshFeeEstimate for the
// resolved targets. The estimate is strictly best-effort: any failure to
// reach the chain backend or the operator sets estimate_error and
// returns whatever facts are known locally (amounts, remaining
// lifetimes, free-window membership) instead of failing the preview —
// dry_run must keep working as a validity probe in degraded mode.
//
// The free-refresh waiver is applied here rather than by the
// operator: the operator's EstimateFee prices every refresh as paid, so
// quoting a free late refresh through it alone would over-quote. The
// daemon knows the advertised window (cached operator terms), each
// VTXO's remaining lifetime, and that a RefreshVTXOs selection is
// exactly the pure one-for-one renewal shape the waiver requires, so
// eligibility is computable locally. Per-outpoint rows keep the
// ordinary paid quote (components sum to the row total) and only the
// selection-level total reflects the waiver, mirroring the operator's
// all-or-nothing seal-time rule.
func (r *RPCServer) estimateRefreshFees(ctx context.Context,
	descs []*vtxo.Descriptor) *waverpc.RefreshFeeEstimate {

	est := &waverpc.RefreshFeeEstimate{}

	// The advertised free-refresh window rides on the cached
	// operator terms; a cold cache reads as "no window", which only
	// ever over-quotes (waiver missed, never invented).
	var window uint32
	if terms := r.server.loadOperatorTerms(); terms != nil {
		window = terms.FreeRefreshWindowBlocks
	}

	height, err := r.currentBlockHeight(ctx)
	if err != nil {
		r.server.log.WarnS(ctx, "Refresh fee estimate: chain "+
			"height unavailable", err)

		// Without the chain tip neither remaining lifetimes nor
		// window membership can be computed; return the
		// amount-only rows so the caller still sees what was
		// selected.
		for _, desc := range descs {
			est.Outpoints = append(
				est.Outpoints, &waverpc.OutpointFeeEstimate{
					Outpoint: fmt.Sprintf(
						"%s:%d", desc.Outpoint.Hash,
						desc.Outpoint.Index,
					),
					AmountSat: int64(desc.Amount),
				},
			)
		}

		return degradeRefreshEstimate(
			est,
			"chain height unavailable; fee estimate not computed",
		)
	}

	// First pass: per-outpoint facts the daemon knows locally. The
	// quote's remaining-blocks figure is clamped to 1 because the
	// operator treats zero as "use the full sweep-delay lifetime",
	// which would massively over-quote an expiring VTXO; window
	// membership uses the unclamped value. Expired VTXOs are also
	// waiver-eligible when their expiry is usable: recovery is an exact
	// ordinary refresh and must not charge value the operator already owes
	// back to the client.
	allWaiverEligible := true
	for _, desc := range descs {
		remaining := vtxo.BlocksUntilExpiry(desc, height)
		clamped := remaining
		if clamped < 1 {
			clamped = 1
		}

		inWindow := vtxo.InFreeRefreshWindow(desc, height, window)
		expired := vtxo.HasUsableBatchExpiry(desc) && remaining <= 0
		if !inWindow && !expired {
			allWaiverEligible = false
		}

		est.Outpoints = append(
			est.Outpoints, &waverpc.OutpointFeeEstimate{
				Outpoint: fmt.Sprintf(
					"%s:%d", desc.Outpoint.Hash,
					desc.Outpoint.Index,
				),
				AmountSat:           int64(desc.Amount),
				RemainingBlocks:     uint32(clamped),
				InFreeRefreshWindow: inWindow,
			},
		)
	}
	est.FreeRefreshEligible = allWaiverEligible

	// Second pass: fetch and validate the operator quotes, deduped
	// on (amount, remaining blocks), and pre-compute the selection
	// total. Every quote is vetted before any component is written
	// to a row, so a mid-selection failure degrades all-or-nothing —
	// rows either all carry components or none do, which is exactly
	// what estimate_error promises the caller.
	quotes := make(map[refreshQuoteKey]*arkrpc.EstimateFeeResponse)

	var total int64
	for _, row := range est.Outpoints {
		key := refreshQuoteKey{
			amountSat:       row.AmountSat,
			remainingBlocks: row.RemainingBlocks,
		}

		quote, ok := quotes[key]
		if !ok {
			var err error
			quote, err = r.server.quoteOperatorFeeBreakdown(
				ctx, key.amountSat, false, /* isBoarding */
				key.remainingBlocks,
			)
			if err != nil {
				r.server.log.WarnS(ctx, "Refresh fee "+
					"estimate: operator quote "+
					"unavailable", err)

				// Match the EstimateFee proxy's
				// sanitization stance: log the upstream
				// detail, never echo operator-internal
				// error text to the caller.
				return degradeRefreshEstimate(
					est,
					"operator fee estimate unavailable",
				)
			}

			if !refreshQuoteSane(quote) {
				r.server.log.WarnS(ctx, "Refresh fee "+
					"estimate: operator returned "+
					"nonsense fee",
					fmt.Errorf("total_fee_sat=%d for %s",
						quote.TotalFeeSat, row.Outpoint))

				return degradeRefreshEstimate(
					est, "operator fee estimate invalid",
				)
			}

			quotes[key] = quote
		}

		// Each vetted quote is bounded by MaxSatoshi, but a large
		// selection could still wrap the sum; a total beyond the
		// money supply is as nonsensical as a negative quote.
		total += quote.TotalFeeSat
		if total > int64(btcutil.MaxSatoshi) {
			r.server.log.WarnS(ctx, "Refresh fee estimate: "+
				"selection total overflows",
				fmt.Errorf("total=%d", total))

			return degradeRefreshEstimate(
				est, "operator fee estimate invalid",
			)
		}
	}

	// Third pass: apply the fully vetted quotes to the rows.
	for _, row := range est.Outpoints {
		quote := quotes[refreshQuoteKey{
			amountSat:       row.AmountSat,
			remainingBlocks: row.RemainingBlocks,
		}]

		row.LiquidityFeeSat = quote.LiquidityFeeSat
		row.OnchainShareSat = quote.OnchainShareSat
		row.MarginSat = quote.MarginSat
		row.TotalFeeSat = quote.TotalFeeSat
		row.BelowDustWarning = quote.BelowDustWarning
	}

	if est.FreeRefreshEligible {
		est.EstimatedTotalFeeSat = proto.Int64(0)
	} else {
		est.EstimatedTotalFeeSat = proto.Int64(total)
	}

	return est
}
