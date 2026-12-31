//go:build wavewalletrpc && swapruntime

package swapwallet

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"strconv"
	"strings"

	btcaddr "github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/lightninglabs/wavelength/credit"
	"github.com/lightninglabs/wavelength/ledger"
	"github.com/lightninglabs/wavelength/rpc/swapclientrpc"
	"github.com/lightninglabs/wavelength/rpc/wavewalletrpc"
	"github.com/lightninglabs/wavelength/sdk/swaps"
	"github.com/lightninglabs/wavelength/waverpc"
	"github.com/lightningnetwork/lnd/fn/v2"
	"google.golang.org/protobuf/proto"
)

// history merges entries from the daemon's existing history surfaces
// (swap subserver ListSwaps + RPCServer.ListTransactions) into the single
// flat WalletEntry shape exposed by wavewalletrpc.WalletService.List.
//
// The merge is deliberately consumer-side: every source already has its
// own canonical persistence (swap DB, ledger entries, boarding_sweeps),
// and swapwallet must not duplicate that state. The merger simply pulls
// the latest pages, normalizes each row to a WalletEntry, applies the
// caller's filters, sorts by updated_at descending, paginates, and applies
// wallet-local deadline projections.
type history struct {
	deps    *Deps
	runtime *Runtime

	// creditTopupLinks memoizes the registry-derived top-up index for the
	// lifetime of this history instance. A history is built once per
	// derive call or reproject pass, so the memo bounds the registry Ask
	// to one per pass. Instances are used single-threaded.
	creditTopupLinks    map[string]creditTopupLink
	creditTopupLinksSet bool

	// internalOORActivityIDs collects synthetic canonical ids for ledger
	// rows proven internal by swap correlation. After a successful derive,
	// the projector removes copies persisted by an older binary.
	internalOORActivityIDs map[string]struct{}

	// oorDispatchKeys memoizes dispatch idempotency-key lookups for the
	// lifetime of this history instance (one derive pass), so a page of
	// raw OOR sends costs at most one registry query per session.
	oorDispatchKeys map[string]string

	// batchWaitUnavailable distinguishes a failed optional lookup from an
	// authoritative empty snapshot for the most recently derived page.
	batchWaitUnavailable bool
}

// newHistory constructs the history merger.
func newHistory(deps *Deps, runtime *Runtime) *history {
	return &history{deps: deps, runtime: runtime}
}

// List dispatches the request to the typed view selected by req.view. The
// default (LIST_VIEW_UNSPECIFIED) is treated as LIST_VIEW_ACTIVITY so older
// callers that omit the field keep getting the unified activity stream.
// Each view is implemented by a dedicated helper; the top-level response
// shape is a oneof so agents see a tagged union, not a polymorphic blob.
func (h *history) List(ctx context.Context, req *wavewalletrpc.ListRequest) (
	*wavewalletrpc.ListResponse, error) {

	if h == nil || h.deps == nil {
		return nil, ErrSwapBackendUnavailable
	}

	switch req.GetView() {
	case wavewalletrpc.ListView_LIST_VIEW_VTXOS:
		body, err := h.listVTXOs(ctx, req)
		if err != nil {
			return nil, err
		}

		return &wavewalletrpc.ListResponse{
			Body: &wavewalletrpc.ListResponse_Vtxos{
				Vtxos: body,
			},
		}, nil

	case wavewalletrpc.ListView_LIST_VIEW_ONCHAIN:
		body, err := h.listOnchain(ctx, req)
		if err != nil {
			return nil, err
		}

		return &wavewalletrpc.ListResponse{
			Body: &wavewalletrpc.ListResponse_Onchain{
				Onchain: body,
			},
		}, nil

	case wavewalletrpc.ListView_LIST_VIEW_ACTIVITY,
		wavewalletrpc.ListView_LIST_VIEW_UNSPECIFIED:

		body, err := h.listActivity(ctx, req)
		if err != nil {
			return nil, err
		}

		return &wavewalletrpc.ListResponse{
			Body: &wavewalletrpc.ListResponse_Activity{
				Activity: body,
			},
		}, nil

	default:
		return nil, fmt.Errorf("unknown list view: %v", req.GetView())
	}
}

// errInvalidActivityCursor is returned when the ACTIVITY cursor token cannot be
// decoded into a keyset position.
var errInvalidActivityCursor = errors.New("invalid activity cursor")

// syntheticBoardingUnconfirmedID is the fallback id of the derive-path-only
// aggregate row used when the daemon cannot correlate the balance with one
// boarding address. The normal in-process path uses deposit-<address>, matching
// both Deposit's response and the later confirmed ledger row.
const syntheticBoardingUnconfirmedID = "boarding-unconfirmed"

// activityScanBudgetFactor bounds how many store rows a single filtered
// ACTIVITY page may scan (and protojson-decode), as a multiple of the page
// limit. Filters (pending_only/kinds) are applied in Go after decode, so a
// highly selective filter over a large table could otherwise scan the whole
// table for one page. When the budget is hit before the page fills, the call
// returns a short page plus a cursor so the caller resumes — bounding the work
// of any one request at the cost of an occasional extra round-trip.
const activityScanBudgetFactor = 8

// listActivity returns an ACTIVITY page read from the canonical activity store,
// newest-first and paged by the opaque cursor. Because the store orders by the
// immutable (created_at_unix, canonical_id) keyset, paging is stable across
// concurrent inserts: it neither skips nor duplicates rows. When no store is
// wired (tests without a database) it falls back to the derive-on-read merge.
func (h *history) listActivity(ctx context.Context,
	req *wavewalletrpc.ListRequest) (*wavewalletrpc.ActivityList, error) {

	if h.deps.ActivityStore == nil {
		return h.deriveActivity(ctx, req)
	}

	limit := h.deps.resolveListLimit(req.GetLimit())
	kindFilter, err := buildKindFilter(req.GetKinds())
	if err != nil {
		return nil, err
	}

	cursorCreated, cursorID, err := decodeActivityCursor(req.GetCursor())
	if err != nil {
		return nil, err
	}

	// A page containing only the ephemeral unconfirmed-boarding row uses
	// that row as its cursor. It is not present in the canonical store, so
	// resume the store scan from its beginning while suppressing the
	// ephemeral row on this and every subsequent page.
	if cursorID == syntheticBoardingUnconfirmedID {
		cursorCreated, cursorID = 0, ""
	}

	pendingOnly := req.GetPendingOnly()

	// Scan the keyset, applying filters in Go, until limit+1 rows match so
	// has_more can be computed with the standard extra-row trick even when
	// filters skip store rows. The keyset advances by the last SCANNED row;
	// next_cursor points at the last RETURNED row so the next page resumes
	// exactly after it.
	matched := make([]*wavewalletrpc.WalletEntry, 0, limit+1)

	// The canonical activity store deliberately excludes the aggregate
	// unconfirmed-boarding row because it has no durable identity to
	// transition after confirmation. Merge that live row into the first
	// page so activity and balance expose the same pending deposit without
	// leaving a stale PENDING row in the store. Subsequent pages omit it so
	// cursor pagination never duplicates the synthetic entry.
	liveOverlayIDs := make(map[string]struct{})
	if req.GetCursor() == "" {
		boarding, err := h.collectPendingBoardingEntries(ctx)
		if err != nil {
			h.deps.resolveLog().DebugS(
				ctx,
				"Pending boarding activity overlay skipped",
				err,
			)
			boarding = nil
		}

		for _, entry := range boarding {
			liveOverlayIDs[entry.GetId()] = struct{}{}
			if matchesActivityFilter(
				entry, pendingOnly, kindFilter,
			) {

				matched = append(matched, entry)
			}
		}
	}

	lastCreated, lastID := cursorCreated, cursorID
	scanBudget := int(limit) * activityScanBudgetFactor
	scanned := 0
	budgetExhausted := false
	for uint32(len(matched)) <= limit {
		batch, err := h.deps.ActivityStore.ListEntries(
			ctx, lastCreated, lastID, int32(limit)+1,
		)
		if err != nil {
			return nil, fmt.Errorf("list activity entries: %w", err)
		}
		if len(batch) == 0 {
			break
		}

		for _, row := range batch {
			lastCreated, lastID = row.CreatedAtUnix, row.CanonicalID
			scanned++

			entry, err := rowToWalletEntry(row)
			if err != nil {
				return nil, fmt.Errorf("decode activity row "+
					"%q: %w", row.CanonicalID, err)
			}
			if !matchesActivityFilter(
				entry, pendingOnly, kindFilter,
			) {

				continue
			}

			matched = append(matched, entry)
			if uint32(len(matched)) > limit {
				break
			}
		}

		// A short page means the store has no more rows to scan.
		if uint32(len(batch)) < uint32(limit)+1 {
			break
		}

		// Stop once the scan budget is spent without filling the page.
		// The last scanned row becomes the resume cursor so the caller
		// continues rather than the server scanning the rest in one
		// call.
		if uint32(len(matched)) <= limit && scanned >= scanBudget {
			budgetExhausted = true

			break
		}
	}

	hasMore := uint32(len(matched)) > limit
	if hasMore {
		matched = matched[:limit]
	}

	var nextCursor string
	switch {
	case hasMore:
		last := matched[len(matched)-1]
		cursorID := last.GetId()
		if _, ok := liveOverlayIDs[cursorID]; ok {
			// The overlay is absent from the canonical store, so
			// its displayed id is not a valid keyset position.
			// Encode the reserved marker that the decode path
			// resets to the store start sentinel.
			cursorID = syntheticBoardingUnconfirmedID
		}
		nextCursor = encodeActivityCursor(
			last.GetCreatedAtUnix(), cursorID,
		)

	case budgetExhausted:
		// The page did not fill but the store is not drained: resume
		// strictly after the last scanned row.
		hasMore = true
		nextCursor = encodeActivityCursor(lastCreated, lastID)
	}

	return &wavewalletrpc.ActivityList{
		Entries:    matched,
		Total:      uint32(len(matched)),
		HasMore:    hasMore,
		NextCursor: nextCursor,
	}, nil
}

// countPending returns the total number of in-flight (PENDING) activity
// entries. When the canonical store is wired it counts rows directly, so the
// result is a true full-feed count instead of the single-page total the
// paginated listActivity path reports. Without a store it derives the merged
// pending set and counts that, matching the deadline-overlay semantics of the
// derive path.
func (h *history) countPending(ctx context.Context) (uint32, error) {
	if h.deps.ActivityStore == nil {
		list, err := h.deriveActivity(ctx, &wavewalletrpc.ListRequest{
			View:        wavewalletrpc.ListView_LIST_VIEW_ACTIVITY,
			PendingOnly: true,
			Limit:       h.deps.resolveMaxListLimit(),
		})
		if err != nil {
			return 0, err
		}

		return list.GetTotal(), nil
	}

	count, err := h.deps.ActivityStore.CountByStatus(
		ctx, int64(wavewalletrpc.EntryStatus_ENTRY_STATUS_PENDING),
	)
	if err != nil {
		return 0, err
	}
	if count < 0 {
		count = 0
	}

	// The aggregate unconfirmed-boarding row is intentionally ephemeral
	// and therefore absent from CountByStatus. Include it in the wallet
	// summary whenever the backing wallet currently reports pending
	// boarding value.
	boarding, err := h.collectPendingBoardingEntries(ctx)
	if err != nil {
		h.deps.resolveLog().DebugS(
			ctx,
			"Pending boarding activity count overlay skipped",
			err,
		)
		boarding = nil
	}
	count += int64(len(boarding))

	return uint32(count), nil
}

// matchesActivityFilter reports whether an entry passes the pending_only and
// kind filters. It is the single-entry form of filterEntries, applied per row
// during the store keyset scan.
func matchesActivityFilter(e *wavewalletrpc.WalletEntry, pendingOnly bool,
	kindFilter map[wavewalletrpc.EntryKind]struct{}) bool {

	if pendingOnly &&
		e.GetStatus() != wavewalletrpc.EntryStatus_ENTRY_STATUS_PENDING {
		return false
	}
	if len(kindFilter) > 0 {
		if _, ok := kindFilter[e.GetKind()]; !ok {
			return false
		}
	}

	return true
}

// encodeActivityCursor encodes the immutable keyset position
// (created_at_unix, canonical_id) as an opaque base64 token.
func encodeActivityCursor(created int64, id string) string {
	raw := strconv.FormatInt(created, 10) + ":" + id

	return base64.RawURLEncoding.EncodeToString([]byte(raw))
}

// decodeActivityCursor decodes a cursor token back into its keyset position. An
// empty cursor decodes to the newest-first start position (0, "").
func decodeActivityCursor(cursor string) (int64, string, error) {
	if cursor == "" {
		return 0, "", nil
	}

	raw, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		return 0, "", fmt.Errorf("%w: %v", errInvalidActivityCursor,
			err)
	}

	created, id, ok := strings.Cut(string(raw), ":")
	if !ok {
		return 0, "", errInvalidActivityCursor
	}

	createdUnix, err := strconv.ParseInt(created, 10, 64)
	if err != nil {
		return 0, "", fmt.Errorf("%w: %v", errInvalidActivityCursor,
			err)
	}

	// A real row always has a positive created_at_unix (ProjectEntry
	// substitutes the clock when a projection omits it), and the
	// empty-cursor "start from newest" sentinel is handled above. So a
	// non-positive decoded timestamp is a forged or corrupt token: reject
	// it loudly rather than let created_at_unix == 0 collide with the
	// return-all sentinel in the keyset query and silently restart paging
	// from the newest row.
	if createdUnix <= 0 {
		return 0, "", errInvalidActivityCursor
	}

	return createdUnix, id, nil
}

// deriveActivity returns the merged WalletEntry stream by re-joining the live
// sources on read. It is the pre-canonical-log path, retained only to seed the
// canonical store during the startup backfill; the RPC read path
// (listActivity) reads the store instead. The page size is capped at the
// daemon-level maximum so a malformed request cannot fan out unbounded work.
func (h *history) deriveActivity(ctx context.Context,
	req *wavewalletrpc.ListRequest) (*wavewalletrpc.ActivityList, error) {

	limit := h.deps.resolveListLimit(req.GetLimit())

	// Pull offset+limit ledger rows so the in-memory paginate below has
	// enough rows for a page past the first window. The daemon clamps the
	// pull further (see collectLedgerEntries).
	pullLimit := req.GetOffset() + limit
	if pullLimit < req.GetOffset() {
		pullLimit = limit
	}
	readLedger := func(ctx context.Context) (
		[]*waverpc.TransactionHistoryEntry, error) {

		return h.listLedgerRows(ctx, pullLimit)
	}

	filtered, err := h.deriveEntries(
		ctx, req.GetKinds(), req.GetPendingOnly(), readLedger,
	)
	if err != nil {
		return nil, err
	}

	total := uint32(len(filtered))
	paged := paginate(filtered, req.GetOffset(), limit)

	return &wavewalletrpc.ActivityList{
		Entries: paged,
		Total:   total,
	}, nil
}

// deriveEntries merges every history source, reading ledger rows through
// readLedger, and returns the filtered rows sorted newest first.
func (h *history) deriveEntries(ctx context.Context,
	kinds []wavewalletrpc.EntryKind, pendingOnly bool,
	readLedger func(context.Context) ([]*waverpc.TransactionHistoryEntry,
		error)) ([]*wavewalletrpc.WalletEntry, error) {

	kindFilter, err := buildKindFilter(kinds)
	if err != nil {
		return nil, err
	}

	var (
		entries          []*wavewalletrpc.WalletEntry
		swapEntries      []*wavewalletrpc.WalletEntry
		swapCorrelations swapOORCorrelations
	)
	swapEntryIDs := make(map[string]struct{})

	if h.shouldInclude(kindFilter, wavewalletrpc.EntryKind_ENTRY_KIND_SEND) ||
		h.shouldInclude(
			kindFilter, wavewalletrpc.EntryKind_ENTRY_KIND_RECV,
		) {

		var err error
		swapEntries, swapCorrelations, err = h.collectSwapEntries(ctx)
		if err != nil {
			return nil, fmt.Errorf("collect swap entries: %w", err)
		}

		for _, entry := range swapEntries {
			swapEntryIDs[entry.GetId()] = struct{}{}
		}
		entries = append(entries, swapEntries...)
	}

	if h.shouldInclude(
		kindFilter, wavewalletrpc.EntryKind_ENTRY_KIND_DEPOSIT,
	) ||
		h.shouldInclude(
			kindFilter, wavewalletrpc.EntryKind_ENTRY_KIND_EXIT,
		) ||
		h.shouldInclude(
			kindFilter, wavewalletrpc.EntryKind_ENTRY_KIND_SEND,
		) {

		ledgerEntries, err := h.collectLedgerEntries(
			ctx, readLedger, swapCorrelations,
			h.collectCreditTopupLinks(ctx),
		)
		if err != nil {
			return nil, fmt.Errorf("collect ledger entries: %w",
				err)
		}

		entries = append(entries, ledgerEntries...)
	}

	if h.shouldInclude(
		kindFilter, wavewalletrpc.EntryKind_ENTRY_KIND_DEPOSIT,
	) {

		pendingBoarding, err := h.collectPendingBoardingEntries(ctx)
		if err != nil {
			return nil, fmt.Errorf("collect pending boarding "+
				"entries: %w", err)
		}

		entries = append(entries, pendingBoarding...)
	}

	if h.shouldInclude(kindFilter, wavewalletrpc.EntryKind_ENTRY_KIND_EXIT) {
		exitEntries, err := h.collectUnilateralExitEntries(ctx)
		if err != nil {
			return nil, fmt.Errorf("collect unilateral exit "+
				"entries: %w", err)
		}
		entries = append(entries, exitEntries...)

		var forfeited map[string]settlement
		if h.hasWalletLocalExitEntries() {
			forfeited, _ = h.collectForfeitedVTXOSettlements(ctx)
		}

		entries = append(
			entries, h.collectWalletLocalPendingEntries(
				ctx, forfeited,
			)...,
		)
	}

	// Apply wallet-level overlay (deadline timeout) BEFORE filtering so
	// a stuck entry appears as FAILED in the wallet view even when the
	// caller asked for pending_only=false.
	h.applyOverlays(entries, swapEntryIDs)

	// Dedupe by canonical id BEFORE filtering and sorting. An OOR-backed
	// SEND surfaces once from collectSwapEntries (swap subsystem) and
	// once from collectLedgerEntries (ledger projection); after the
	// canonical-id projection both rows resolve to the same id, but the
	// merger has them as two distinct rows. Keep the most-recent
	// updated_at (the ledger row may carry a confirmed txid the swap
	// summary does not).
	entries = dedupeByID(entries)

	h.batchWaitUnavailable = false
	if err := h.applyBatchWaits(ctx, entries); err != nil {
		h.batchWaitUnavailable = true
		h.deps.resolveLog().DebugS(
			ctx,
			"Activity batch window lookup skipped",
			err,
		)
	}

	filtered := filterEntries(entries, pendingOnly, kindFilter)

	// Sort by updated_at descending — most recent first.
	sort.SliceStable(filtered, func(i, j int) bool {
		return filtered[i].GetUpdatedAtUnix() >
			filtered[j].GetUpdatedAtUnix()
	})

	return filtered, nil
}

// listVTXOs returns the live VTXO inventory. The daemon's ListVTXOs RPC
// is filtered to live + spendable statuses so the wallet view never
// surfaces internal terminal states (forfeited, spent, failed) the user
// has no agency over.
func (h *history) listVTXOs(ctx context.Context,
	req *wavewalletrpc.ListRequest) (*wavewalletrpc.VTXOInventory, error) {

	if h.deps.RPCServer == nil {
		return nil, ErrSwapBackendUnavailable
	}

	limit := h.deps.resolveListLimit(req.GetLimit())

	resp, err := h.deps.RPCServer.ListVTXOs(
		ctx, &waverpc.ListVTXOsRequest{
			StatusFilter: waverpc.VTXOStatus_VTXO_STATUS_LIVE,
		},
	)
	if err != nil {
		return nil, fmt.Errorf("list vtxos: %w", err)
	}

	all := make([]*wavewalletrpc.WalletVTXO, 0, len(resp.GetVtxos()))
	for _, v := range resp.GetVtxos() {
		w, keep := walletVTXOFromDaemon(v)
		if !keep {
			continue
		}
		all = append(all, w)
	}

	total := uint32(len(all))
	paged := paginateVTXOs(all, req.GetOffset(), limit)

	return &wavewalletrpc.VTXOInventory{
		Vtxos: paged,
		Total: total,
	}, nil
}

// listOnchain returns the on-chain transaction history page. It composes
// the same waverpc.ListTransactions surface the legacy `listtransactions`
// CLI verb used, but flattens the ledger row shape onto the
// wallet-facing OnchainTx type so internal correlators don't leak into
// the user surface.
func (h *history) listOnchain(ctx context.Context,
	req *wavewalletrpc.ListRequest) (*wavewalletrpc.OnchainHistory, error) {

	if h.deps.RPCServer == nil {
		return nil, ErrSwapBackendUnavailable
	}

	limit := h.deps.resolveListLimit(req.GetLimit())

	resp, err := h.deps.RPCServer.ListTransactions(
		ctx, &waverpc.ListTransactionsRequest{
			Limit:  limit,
			Offset: req.GetOffset(),
		},
	)
	if err != nil {
		return nil, fmt.Errorf("list onchain transactions: %w", err)
	}

	txs := make([]*wavewalletrpc.OnchainTx, 0, len(resp.GetTransactions()))
	for _, t := range resp.GetTransactions() {
		// Internal sweep fee legs are not on-chain transactions of
		// their own. Listing them would show a phantom outflow for
		// a cost already reported in fee_sat of the real exit or
		// sweep row.
		if isInternalSweepFeeLeg(t) {
			continue
		}

		txs = append(txs, onchainTxFromLedgerRow(t))
	}

	return &wavewalletrpc.OnchainHistory{
		Txs:     txs,
		Total:   uint32(len(txs)),
		HasMore: resp.GetHasMore(),
	}, nil
}

// collectSwapEntries pulls the latest swap summaries from the swap
// subserver and normalizes them into WalletEntry rows. Pay rows become
// SEND, receive rows become RECV; the underlying SwapDirection enum drives
// the mapping. The full swap set is always queried so terminal swaps can
// still hide their internal OOR ledger rows when callers request --pending.
func (h *history) collectSwapEntries(ctx context.Context) (
	[]*wavewalletrpc.WalletEntry, swapOORCorrelations, error) {

	if h.deps.SwapService == nil {
		return nil, swapOORCorrelations{}, nil
	}

	resp, err := h.deps.SwapService.ListSwaps(
		ctx, &swapclientrpc.ListSwapsRequest{},
	)
	if err != nil {
		return nil, swapOORCorrelations{}, err
	}

	out := make([]*wavewalletrpc.WalletEntry, 0, len(resp.GetSwaps()))
	for _, s := range resp.GetSwaps() {
		// A credit-only pay's SDK swap row records a zero Ark funding
		// amount. Its durable credit operation owns the activity row
		// and retains the invoice principal, so derived history must
		// not race that projector during startup backfill or periodic
		// reconcile.
		if h.runtime != nil &&
			h.runtime.creditProjectorOwnsSwapSummary(s) {

			continue
		}

		// The wallet layer does not surface vHTLC outpoints or
		// session IDs; counterparty for swaps is the payment hash
		// (truncated). History lists swaps in both directions; let
		// direction drive the kind here (callers that own the
		// SEND/RECV intent pass an explicit override on submit).
		entry := swapEntryFromSummary(
			s, "", "",
			wavewalletrpc.EntryKind_ENTRY_KIND_UNSPECIFIED,
		)
		// entry.Id is the swap row's payment_hash — that is the
		// stable wallet-layer canonical id for SEND-invoice and
		// RECV across their entire lifecycle.
		out = append(out, entry)
	}

	return out, swapOORCorrelationsFromSwaps(resp.GetSwaps()), nil
}

// collectPendingBoardingEntries adds a live row for funds seen by the on-chain
// wallet but not yet confirmed into a ledger-backed boarding deposit. When one
// active boarding address accounts for the aggregate zero-conf balance, the
// row immediately uses deposit-<address> so its identity survives confirmation.
// Older embeddings and ambiguous multi-address balances retain the aggregate
// fallback row.
func (h *history) collectPendingBoardingEntries(ctx context.Context) (
	[]*wavewalletrpc.WalletEntry, error) {

	if h.deps.RPCServer == nil {
		return nil, nil
	}

	resp, err := h.deps.RPCServer.GetBalance(
		ctx, &waverpc.GetBalanceRequest{},
	)
	if err != nil {
		return nil, err
	}
	if resp.GetBoardingUnconfirmedSat() <= 0 {
		return nil, nil
	}

	now := nowUnix()
	id := syntheticBoardingUnconfirmedID
	var request *wavewalletrpc.WalletEntryRequest

	provider, ok := h.deps.RPCServer.(activeBoardingAddressProvider)
	if ok && h.deps.ChainParams != nil {
		addresses, err := provider.ListActiveBoardingAddresses(ctx)
		if err != nil {
			return nil, fmt.Errorf("list active boarding "+
				"addresses: %w", err)
		}

		utxos, err := provider.ListUnconfirmedBoardingUTXOs(ctx)
		if err != nil {
			return nil, fmt.Errorf("list unconfirmed boarding "+
				"utxos: %w", err)
		}

		active := make(map[string]struct{}, len(addresses))
		for _, address := range addresses {
			active[address] = struct{}{}
		}

		var address string
		var amount int64
		for _, utxo := range utxos {
			if utxo == nil || utxo.Confirmations != 0 ||
				len(utxo.PkScript) != 34 ||
				utxo.PkScript[0] != 0x51 ||
				utxo.PkScript[1] != 0x20 {

				continue
			}

			derived, err := btcaddr.NewAddressTaproot(
				utxo.PkScript[2:], h.deps.ChainParams,
			)
			if err != nil {
				continue
			}
			derivedString := derived.String()
			if _, ok := active[derivedString]; !ok {
				continue
			}
			if address != "" && address != derivedString {
				address = ""
				break
			}

			address = derivedString
			amount += int64(utxo.Amount)
		}

		if address != "" && amount == resp.GetBoardingUnconfirmedSat() {
			id = fmt.Sprintf("deposit-%s", address)
			request = requestFromOnchainAddress(address)
		}
	}

	return []*wavewalletrpc.WalletEntry{
		{
			Id:            id,
			Kind:          wavewalletrpc.EntryKind_ENTRY_KIND_DEPOSIT,
			Status:        wavewalletrpc.EntryStatus_ENTRY_STATUS_PENDING,
			AmountSat:     resp.GetBoardingUnconfirmedSat(),
			Counterparty:  "boarding",
			CreatedAtUnix: now,
			UpdatedAtUnix: now,
			Request:       request,
			Progress: &wavewalletrpc.WalletEntryProgress{
				Phase: wavewalletrpc.
					WalletEntryPhase_WALLET_ENTRY_PHASE_WAITING_FOR_CONFIRMATION,
				PhaseLabel: "waiting_for_confirmation",
			},
		},
	}, nil
}

// collectUnilateralExitEntries synthesizes activity rows for VTXOs already
// handed to the unroll subsystem. The unroll job store is the durable source
// of truth for unilateral exits; activity consumes it through the existing
// VTXO inventory plus per-outpoint ExitStatus surface.
func (h *history) collectUnilateralExitEntries(ctx context.Context) (
	[]*wavewalletrpc.WalletEntry, error) {

	if h.deps.RPCServer == nil {
		return nil, nil
	}

	resp, err := h.deps.RPCServer.ListVTXOs(
		ctx, &waverpc.ListVTXOsRequest{
			StatusFilter: waverpc.
				VTXOStatus_VTXO_STATUS_UNILATERAL_EXIT,
		},
	)
	if err != nil {
		return nil, fmt.Errorf("list unilateral-exit vtxos: %w", err)
	}

	pendingByID := make(map[string]*wavewalletrpc.WalletEntry)
	if h.runtime != nil {
		for _, entry := range h.runtime.pendingSnapshot() {
			pendingByID[entry.GetId()] = entry
		}
	}

	out := make([]*wavewalletrpc.WalletEntry, 0, len(resp.GetVtxos()))
	for _, vtxo := range resp.GetVtxos() {
		entry := unilateralExitEntryFromVTXO(vtxo)
		if entry.GetId() == "" {
			continue
		}
		if pending := pendingByID[entry.GetId()]; pending != nil {
			if pending.GetCreatedAtUnix() != 0 {
				entry.CreatedAtUnix = pending.GetCreatedAtUnix()
			}
			if pending.GetUpdatedAtUnix() != 0 {
				entry.UpdatedAtUnix = pending.GetUpdatedAtUnix()
			}
		}

		// A per-row GetUnrollStatus error must not abort the whole
		// derive pass: that would block every other terminal flip
		// (deposits, other exits) on this and every reconcile/backfill
		// pass. Log-and-skip like collectWalletLocalPendingEntries; the
		// row stays at its pre-decoration (PENDING) status and is
		// retried next pass.
		if err := h.decorateExitEntry(ctx, entry, nil); err != nil {
			h.deps.resolveLog().DebugS(
				ctx,
				"Unilateral exit status decorate skipped",
				err,
			)
		}

		out = append(out, entry)
	}

	return out, nil
}

// collectWalletLocalPendingEntries returns pending rows created by wallet RPC
// calls before their durable terminal source is available. Cooperative leave
// uses this path immediately after Send returns; unilateral exit uses it until
// the unroll status/VTXO projection catches up.
func (h *history) collectWalletLocalPendingEntries(ctx context.Context,
	forfeited map[string]settlement) []*wavewalletrpc.WalletEntry {

	if h.runtime == nil {
		return nil
	}

	entries := h.runtime.pendingSnapshot()
	for _, entry := range entries {
		if entry.GetKind() != wavewalletrpc.EntryKind_ENTRY_KIND_EXIT {
			continue
		}

		// Status lookup is best-effort for wallet-local entries. A
		// missing unroll job usually means this is a cooperative
		// leave pending row, not a unilateral exit.
		_ = h.decorateExitEntry(ctx, entry, forfeited)
	}

	return entries
}

// hasWalletLocalExitEntries returns true when the runtime has any local EXIT
// row to decorate. It lets the activity list avoid querying terminal VTXOs when
// no cooperative-leave row could use them.
func (h *history) hasWalletLocalExitEntries() bool {
	if h.runtime == nil {
		return false
	}

	for _, entry := range h.runtime.pendingSnapshot() {
		if entry.GetKind() == wavewalletrpc.EntryKind_ENTRY_KIND_EXIT {
			return true
		}
	}

	return false
}

// settlement carries the on-chain coordinates of the round commitment tx that
// forfeited a VTXO. It is correlated to a cooperative-leave EXIT row by the
// consumed VTXO outpoint so a completed leave can be reconciled against the
// chain. The values come from the daemon's per-VTXO settlement fields
// (settlement_txid / settlement_height), which an old daemon leaves empty; a
// zero-value settlement still marks its outpoint as forfeited.
type settlement struct {
	txid   string
	height int32

	// feeSat is the round-level operator fee the daemon's ledger booked
	// for the forfeit round; zero against an old daemon or a fee-free
	// round. Every VTXO forfeited in the same round reports the same
	// figure, so it is stamped onto a leave row, never summed.
	feeSat int64
}

// collectForfeitedVTXOSettlements returns the terminal VTXO outpoints used to
// complete cooperative-leave rows, each mapped to the settling round's txid and
// confirmation height when the daemon reports them. A present key means the
// VTXO is forfeited (the leave round confirmed); the mapped settlement may be
// zero-valued against an old daemon that does not populate the fields.
func (h *history) collectForfeitedVTXOSettlements(ctx context.Context) (
	map[string]settlement, error) {

	if h.deps.RPCServer == nil {
		return nil, nil
	}

	resp, err := h.deps.RPCServer.ListVTXOs(
		ctx, &waverpc.ListVTXOsRequest{
			StatusFilter: waverpc.
				VTXOStatus_VTXO_STATUS_FORFEITED,
		},
	)
	if err != nil {
		return nil, fmt.Errorf("list forfeited vtxos: %w", err)
	}

	settlements := make(map[string]settlement, len(resp.GetVtxos()))
	for _, vtxo := range resp.GetVtxos() {
		if vtxo.GetOutpoint() == "" {
			continue
		}

		// GetSettlement() is nil unless the daemon reported the forfeit
		// round's coordinates; the getters degrade to ""/0, so an old
		// daemon still yields a present key with a zero-value
		// settlement (which marks the outpoint forfeited without
		// stamping a txid).
		settlements[vtxo.GetOutpoint()] = settlement{
			txid:   vtxo.GetSettlement().GetTxid(),
			height: vtxo.GetSettlement().GetHeight(),
			feeSat: vtxo.GetSettlement().GetFeeSat(),
		}
	}

	return settlements, nil
}

// unilateralExitEntryFromVTXO projects a VTXO in UNILATERAL_EXIT into a
// wallet-facing EXIT activity row. The amount is negative because value is
// leaving Ark custody.
func unilateralExitEntryFromVTXO(v *waverpc.VTXO) *wavewalletrpc.WalletEntry {
	if v == nil {
		return nil
	}

	now := nowUnix()

	return &wavewalletrpc.WalletEntry{
		Id:            v.GetOutpoint(),
		Kind:          wavewalletrpc.EntryKind_ENTRY_KIND_EXIT,
		Status:        wavewalletrpc.EntryStatus_ENTRY_STATUS_PENDING,
		AmountSat:     -v.GetAmountSat(),
		Counterparty:  "unilateral",
		CreatedAtUnix: now,
		UpdatedAtUnix: now,
		Progress: &wavewalletrpc.WalletEntryProgress{
			Phase: wavewalletrpc.
				WalletEntryPhase_WALLET_ENTRY_PHASE_SETTLING,
			PhaseLabel:   "unilateral_exit",
			VtxoOutpoint: v.GetOutpoint(),
		},
	}
}

// decorateExitEntry applies the best daemon-backed status available for an EXIT
// entry. Unilateral exits are owned by the unroll job store. Cooperative leaves
// have no unroll job, so when Found=false we fall back to the VTXO terminal
// state for the entry id: a forfeited source VTXO means the leave round
// confirmed and the wallet-local pending row can be shown as complete.
func (h *history) decorateExitEntry(ctx context.Context,
	entry *wavewalletrpc.WalletEntry,
	forfeited map[string]settlement) error {

	if h.deps.RPCServer == nil || entry == nil || entry.GetId() == "" {
		return nil
	}

	// decorateExitEntry only reads/annotates: it never clears the pending
	// map. Clearing a terminal wallet-local EXIT is done exclusively from
	// reprojectActivity, after the terminal row is durably projected
	// (clearProjectedTerminalExit) — decorating happens on the read/derive
	// path too, where clearing a cooperative-leave row (which lives only in
	// the pending map) before it is persisted would strand it forever.

	// GetUnrollStatus is keyed by the VTXO outpoint. A unilateral-exit
	// row's id IS that outpoint; a cooperative-leave row is keyed by the
	// stable send_job_id (a bare hash, not an outpoint) and retains the
	// consumed outpoint in vtxo_outpoint. Query by whichever is a real
	// outpoint so the hash id is never fed to the outpoint-only RPC — doing
	// so returns InvalidArgument, which would abort here and strand the
	// leave row PENDING forever. With no queryable outpoint the row cannot
	// be a unilateral exit, so treat it as a cooperative leave.
	lookup := entry.GetId()
	if !looksLikeOutpoint(lookup) {
		lookup = entry.GetProgress().GetVtxoOutpoint()
	}
	if !looksLikeOutpoint(lookup) {
		decorateCooperativeLeaveEntry(entry, forfeited)

		return nil
	}

	resp, err := h.deps.RPCServer.GetUnrollStatus(
		ctx, &waverpc.GetUnrollStatusRequest{
			Outpoint: lookup,
		},
	)
	if err != nil {
		return fmt.Errorf("get unroll status %s: %w", lookup, err)
	}
	if !resp.GetFound() {
		decorateCooperativeLeaveEntry(entry, forfeited)

		return nil
	}

	applyUnrollStatus(entry, resp)

	return nil
}

// looksLikeOutpoint reports whether s has the txid:vout shape the daemon's
// outpoint parser accepts. A stable send_job_id (bare hex, no colon) does not,
// so this distinguishes a cooperative-leave row keyed by the job id from a
// unilateral-exit or legacy row keyed by the VTXO outpoint, keeping the hash
// id out of the outpoint-only GetUnrollStatus RPC.
func looksLikeOutpoint(s string) bool {
	_, vout, ok := strings.Cut(s, ":")
	if !ok {
		return false
	}
	_, err := strconv.ParseUint(vout, 10, 32)

	return err == nil
}

// decorateCooperativeLeaveEntry completes a wallet-local cooperative leave row
// once the source VTXO is terminally forfeited. This is intentionally
// best-effort: until the daemon persists a leave job that links queued
// outpoints to the commitment tx, a restarted daemon cannot recreate the
// original counterparty/note from the runtime-local row.
func decorateCooperativeLeaveEntry(entry *wavewalletrpc.WalletEntry,
	forfeited map[string]settlement) {

	if entry.GetStatus() != wavewalletrpc.EntryStatus_ENTRY_STATUS_PENDING {
		return
	}

	if forfeited == nil {
		return
	}

	// The row is now keyed by the stable leave-job id, so the forfeit
	// correlation uses the retained consumed outpoint (vtxo_outpoint), not
	// the id. Fall back to the id only for legacy rows still keyed by the
	// outpoint — never to a bare send_job_id hash, which can never be in
	// the forfeited-outpoint set. A matching forfeited VTXO means the round
	// that consumed the queued leave input confirmed.
	outpoint := entry.GetProgress().GetVtxoOutpoint()
	if outpoint == "" && looksLikeOutpoint(entry.GetId()) {
		outpoint = entry.GetId()
	}
	if outpoint == "" {
		return
	}
	settle, ok := forfeited[outpoint]
	if !ok {
		return
	}

	applyCooperativeLeaveForfeited(entry, settle)
}

// applyCooperativeLeaveForfeited projects a forfeited cooperative-leave source
// VTXO onto the original wallet-local EXIT row. When the settlement carries the
// settling round's txid, it is stamped onto the row's progress so the completed
// leave can be reconciled against the chain; an empty txid (old daemon) leaves
// the row complete but without on-chain coordinates, preserving prior behavior.
//
// The settlement also carries the forfeit round's operator fee from the
// daemon's ledger, which is stamped onto the row's fee_sat. A sweep-all row's
// pending amount is the gross outflow with that fee still baked in (the fee is
// unknown until the round seals), so the fee is additionally netted back out
// of the amount, leaving amount = value delivered to the destination and
// fee = cost on top — the same shape a bounded send already has. The
// adjustment operates on the per-derive clone from pendingSnapshot and is
// guarded by the caller's PENDING check, so it applies exactly once per
// derived row.
func applyCooperativeLeaveForfeited(entry *wavewalletrpc.WalletEntry,
	settle settlement) {

	if entry == nil {
		return
	}

	entry.Status = wavewalletrpc.EntryStatus_ENTRY_STATUS_COMPLETE
	entry.FailureReason = ""

	// A zero settlement fee (old daemon, fee-free round) leaves any
	// already-carried fee untouched rather than clobbering it.
	if settle.feeSat > 0 {
		entry.FeeSat = settle.feeSat

		// Clamp at zero so a fee exceeding the gross amount (which no
		// sane round produces, but the figure crosses an RPC boundary)
		// can never flip an outflow row's sign positive.
		sweepAll := entry.GetRequest().GetOnchainAddress().GetSweepAll()
		if sweepAll && entry.AmountSat < 0 {
			entry.AmountSat += settle.feeSat
			if entry.AmountSat > 0 {
				entry.AmountSat = 0
			}
		}
	}

	progress := entry.GetProgress()
	if progress == nil {
		progress = &wavewalletrpc.WalletEntryProgress{}
		entry.Progress = progress
	}
	if progress.GetVtxoOutpoint() == "" {
		progress.VtxoOutpoint = entry.GetId()
	}
	progress.Phase = wavewalletrpc.
		WalletEntryPhase_WALLET_ENTRY_PHASE_CONFIRMED
	progress.PhaseLabel = "confirmed"

	// Stamp the settling round's on-chain coordinates when the daemon
	// reported them. Guard on a non-empty txid so an old daemon that does
	// not populate the settlement fields does not overwrite any coordinates
	// the row already carries with zero values.
	if settle.txid != "" {
		progress.Txid = settle.txid
		progress.ConfirmationHeight = settle.height
	}
}

// listLedgerRows reads the newest limit rows of the daemon's unified
// ledger+sweep history. The daemon clamps limit to its own page maximum, so
// this is a bounded window, not the whole ledger. Returns nil when no RPC
// server is wired.
func (h *history) listLedgerRows(ctx context.Context, limit uint32) (
	[]*waverpc.TransactionHistoryEntry, error) {

	if h.deps.RPCServer == nil {
		return nil, nil
	}

	resp, err := h.deps.RPCServer.ListTransactions(
		ctx, &waverpc.ListTransactionsRequest{
			Limit: limit,
		},
	)
	if err != nil {
		return nil, err
	}

	return resp.GetTransactions(), nil
}

// ledgerTypesForKinds returns the ListTransactions type filters whose rows can
// classify into one of kinds (see classifyLedgerRow). No kinds selects every
// row through the empty filter.
func ledgerTypesForKinds(kinds []wavewalletrpc.EntryKind) []string {
	if len(kinds) == 0 {
		return []string{""}
	}

	var types []string
	add := func(txType string) {
		if !slices.Contains(types, txType) {
			types = append(types, txType)
		}
	}
	for _, kind := range kinds {
		switch kind {
		case wavewalletrpc.EntryKind_ENTRY_KIND_DEPOSIT:
			add("boarding")

		case wavewalletrpc.EntryKind_ENTRY_KIND_EXIT:
			add("sweep")

		case wavewalletrpc.EntryKind_ENTRY_KIND_SEND,
			wavewalletrpc.EntryKind_ENTRY_KIND_RECV:

			add("oor")
		}
	}

	return types
}

// listAllLedgerRows reads every ledger+sweep history row that can classify
// into one of kinds, following the daemon's offset continuation until each
// type filter reports no more rows. Reading whole types keeps rows that project
// together (a transfer and its change, deposits to one address) in one read.
// Returns nil when no RPC server is wired.
func (h *history) listAllLedgerRows(ctx context.Context,
	kinds []wavewalletrpc.EntryKind) ([]*waverpc.TransactionHistoryEntry,
	error) {

	if h.deps.RPCServer == nil {
		return nil, nil
	}

	var rows []*waverpc.TransactionHistoryEntry
	for _, txType := range ledgerTypesForKinds(kinds) {
		typeRows, err := h.listLedgerType(ctx, txType)
		if err != nil {
			return nil, err
		}
		rows = append(rows, typeRows...)
	}

	// The daemon numbers OOR binding rows with a negative entry_id
	// computed per query, so ids read from different pages can collide.
	// OOR correlation indexes rows by entry_id, so give each binding an id
	// unique within this read.
	var bindings int64
	for i, row := range rows {
		if row.GetSource() != ledgerSourceOORBinding {
			continue
		}

		renumbered, ok :=
			proto.Clone(row).(*waverpc.TransactionHistoryEntry)
		if !ok {
			return nil, fmt.Errorf("clone ledger row: "+
				"unexpected type %T", row)
		}
		bindings++
		renumbered.EntryId = -bindings
		rows[i] = renumbered
	}

	return rows, nil
}

// ledgerSourceOORBinding is the history source of an OOR receive the daemon
// reconstructs from a VTXO binding that has no ledger row.
const ledgerSourceOORBinding = "oor_binding"

// ledgerRowKey returns the identity that is stable across history reads, or
// "" for a row without one. Ledger rows keep their positive entry_id. Binding
// rows are keyed by outpoint because their entry_id is renumbered per query.
// Sweep rows carry no entry_id and are deduplicated later by canonical id.
func ledgerRowKey(row *waverpc.TransactionHistoryEntry) string {
	switch {
	case row.GetSource() == ledgerSourceOORBinding:
		return fmt.Sprintf("binding:%s:%d", row.GetTxid(),
			row.GetOutputIndex())

	case row.GetEntryId() > 0:
		return fmt.Sprintf("ledger:%d", row.GetEntryId())

	default:
		return ""
	}
}

// listLedgerType reads every history row of one type filter by following the
// daemon's offset continuation. History is newest first, so a row committed
// while paging shifts older rows down and repeats one at the next page's head;
// rows are deduplicated by ledgerRowKey so a repeat cannot double-count a
// deposit.
func (h *history) listLedgerType(ctx context.Context, txType string) (
	[]*waverpc.TransactionHistoryEntry, error) {

	var (
		rows   []*waverpc.TransactionHistoryEntry
		offset uint32
	)
	seen := make(map[string]struct{})
	for {
		resp, err := h.deps.RPCServer.ListTransactions(
			ctx, &waverpc.ListTransactionsRequest{
				Limit:  h.deps.resolveMaxListLimit(),
				Offset: offset,
				Type:   txType,
			},
		)
		if err != nil {
			return nil, fmt.Errorf("list ledger history type %q "+
				"at offset %d: %w", txType, offset, err)
		}

		for _, row := range resp.GetTransactions() {
			if key := ledgerRowKey(row); key != "" {
				if _, ok := seen[key]; ok {
					continue
				}
				seen[key] = struct{}{}
			}

			rows = append(rows, row)
		}

		if !resp.GetHasMore() {
			return rows, nil
		}

		// A continuation that does not advance would loop forever.
		if resp.GetNextOffset() <= offset {
			return nil, fmt.Errorf("ledger history type %q "+
				"continuation did not advance past offset %d",
				txType, offset)
		}
		offset = resp.GetNextOffset()
	}
}

// collectLedgerEntries reads ledger+sweep rows through readLedger and projects
// each row onto a WalletEntry. Boarding rows become DEPOSIT, sweep rows become
// EXIT, OOR rows become SEND or RECV based on the debit/credit account
// convention. Rows the wallet layer cannot classify are dropped so the user
// surface stays clean. OOR correlation and deposit summing run over the whole
// read, so related rows must arrive in one read to project correctly.
func (h *history) collectLedgerEntries(ctx context.Context,
	readLedger func(context.Context) ([]*waverpc.TransactionHistoryEntry,
		error), correlations swapOORCorrelations,
	creditTopups map[string]creditTopupLink) ([]*wavewalletrpc.WalletEntry,
	error) {

	rows, err := readLedger(ctx)
	if err != nil {
		return nil, err
	}

	oorProjection := projectOORLedgerActivity(rows, correlations)
	if err := hideChannelTransfers(
		ctx, h.deps, rows, oorProjection,
	); err != nil {
		return nil, err
	}
	h.correlateKeyedOORSends(ctx, rows, correlations, oorProjection)
	out := make([]*wavewalletrpc.WalletEntry, 0, len(rows))
	for _, t := range rows {
		if _, ok := oorProjection.hidden[t.GetEntryId()]; ok {
			if _, repair := oorProjection.repairableInternalSend[t.GetEntryId()]; repair {
				h.rememberInternalOORActivity(t)
			}

			continue
		}

		entry, ok := walletEntryFromLedgerRow(t)
		if !ok {
			continue
		}
		entryID := t.GetEntryId()
		if amount, ok := oorProjection.displayAmountByEntryID[entryID]; ok {
			entry.AmountSat = amount
		}
		if link, ok := creditTopupLinkForRow(
			t, -entry.GetAmountSat(), creditTopups,
		); ok {

			decorateCreditTopupEntry(entry, link)
		}

		out = append(out, entry)
	}

	// Confirmed boarding deposits keyed by deposit-<address> (the daemon
	// surfaced the boarding address) are summed per address so multiple
	// UTXOs paid to the same address show their total rather than
	// overwriting each other. See sumDepositsByAddress.
	return sumDepositsByAddress(out), nil
}

// rememberInternalOORActivity records the synthetic canonical id of a hidden
// ledger row so reconciliation can remove a copy persisted by an older binary.
// Stable non-ledger ids are excluded because this repair targets only the
// `ledger-N` artifact produced when a session-keyed send has no txid.
func (h *history) rememberInternalOORActivity(
	row *waverpc.TransactionHistoryEntry) {

	entry, ok := walletEntryFromLedgerRow(row)
	if !ok || !strings.HasPrefix(entry.GetId(), "ledger-") {
		return
	}

	if h.internalOORActivityIDs == nil {
		h.internalOORActivityIDs = make(map[string]struct{})
	}
	h.internalOORActivityIDs[entry.GetId()] = struct{}{}
}

// sortedInternalOORActivityIDs returns the hidden synthetic ids in stable
// order so cleanup and tests are deterministic.
func (h *history) sortedInternalOORActivityIDs() []string {
	ids := make([]string, 0, len(h.internalOORActivityIDs))
	for id := range h.internalOORActivityIDs {
		ids = append(ids, id)
	}
	sort.Strings(ids)

	return ids
}

// sumDepositsByAddress collapses boarding-deposit rows that share a canonical
// id into one row whose amount is the SUM of every UTXO under that id, so a
// reused boarding address (multiple UTXOs → one deposit-<address> id) shows the
// total received instead of a single UTXO's amount. Rows with a unique id
// (older-daemon txid:vout deposits, and every non-deposit row) form a group of
// one and pass through unchanged. The most-recently-updated row in each group
// supplies the non-amount fields (status, phase, txid), so the collapsed row
// reflects the latest deposit's state with the correct running total. Order is
// not preserved; deriveActivity re-sorts by updated_at.
func sumDepositsByAddress(
	entries []*wavewalletrpc.WalletEntry) []*wavewalletrpc.WalletEntry {

	sums := make(map[string]int64)
	rep := make(map[string]*wavewalletrpc.WalletEntry)
	out := make([]*wavewalletrpc.WalletEntry, 0, len(entries))

	for _, e := range entries {
		id := e.GetId()
		if e.GetKind() != wavewalletrpc.EntryKind_ENTRY_KIND_DEPOSIT ||
			id == "" {

			out = append(out, e)

			continue
		}

		sums[id] += e.GetAmountSat()
		if cur, ok := rep[id]; !ok ||
			e.GetUpdatedAtUnix() >= cur.GetUpdatedAtUnix() {

			rep[id] = e
		}
	}

	for id, e := range rep {
		e.AmountSat = sums[id]
		out = append(out, e)
	}

	return out
}

// swapOORCorrelations keeps the swap-side session metadata needed to hide
// internal OOR ledger legs without matching by amount alone.
type swapOORCorrelations struct {
	payAmountsByFundingSession map[string]map[int64]int
	claimSessions              map[string]struct{}
	refundSessions             map[string]struct{}

	// paySwapsByPaymentHash indexes every pay swap by its summary payment
	// hash (natural-order hex, matching lntypes.Hash.String). The keyed
	// correlation uses it to prove an orphaned OOR send was a pay swap's
	// funding leg via the dispatch idempotency key, which the funding
	// flow always carries even when the swap record never persisted its
	// funding session id.
	paySwapsByPaymentHash map[string]struct{}
}

// swapOORCorrelationsFromSwaps indexes swap session ids by the internal OOR leg
// they explain. Pay swaps hide their funding input when the session plus net
// outgoing amount matches the swap amount. Receive swaps hide their claim input
// only when the same claim session materializes a wallet VTXO.
func swapOORCorrelationsFromSwaps(
	swaps []*swapclientrpc.SwapSummary) swapOORCorrelations {

	out := swapOORCorrelations{
		payAmountsByFundingSession: make(map[string]map[int64]int),
		claimSessions:              make(map[string]struct{}),
		refundSessions:             make(map[string]struct{}),
		paySwapsByPaymentHash:      make(map[string]struct{}),
	}

	for _, swap := range swaps {
		switch swap.GetDirection() {
		case swapclientrpc.SwapDirection_SWAP_DIRECTION_PAY:
			if hash := strings.ToLower(
				swap.GetPaymentHash(),
			); hash != "" {

				out.paySwapsByPaymentHash[hash] = struct{}{}
			}

			session := strings.ToLower(swap.GetFundingSessionId())
			amount := swap.GetAmountSat()
			if session != "" && amount > 0 {
				if out.payAmountsByFundingSession[session] == nil {
					out.payAmountsByFundingSession[session] =
						make(map[int64]int)
				}
				out.payAmountsByFundingSession[session][amount]++
			}

			refundSession := strings.ToLower(
				swap.GetRefundSessionId(),
			)
			if refundSession != "" {
				out.refundSessions[refundSession] = struct{}{}
			}

		case swapclientrpc.SwapDirection_SWAP_DIRECTION_RECEIVE:
			session := strings.ToLower(swap.GetClaimSessionId())
			if session == "" {
				continue
			}
			out.claimSessions[session] = struct{}{}
		}
	}

	return out
}

type oorLedgerActivityProjection struct {
	hidden                 map[int64]struct{}
	displayAmountByEntryID map[int64]int64
	repairableInternalSend map[int64]struct{}
}

// projectOORLedgerActivity returns the wallet-facing projection for OOR ledger
// rows. Accounting rows stay gross; this helper only hides internal rows and
// computes display amounts for activity.
func projectOORLedgerActivity(rows []*waverpc.TransactionHistoryEntry,
	correlations swapOORCorrelations) oorLedgerActivityProjection {

	receivedBySession := make(map[string]int64)
	receiveRowsBySession := make(
		map[string][]*waverpc.TransactionHistoryEntry,
	)
	var claimOutputSessions map[string]struct{}
	for _, row := range rows {
		session, ok := oorReceiveSessionID(row)
		if !ok {
			continue
		}

		receivedBySession[session] += row.GetAmountSat()
		receiveRowsBySession[session] = append(
			receiveRowsBySession[session], row,
		)

		if receiveMatchesClaimOutput(row, correlations.claimSessions) {
			if claimOutputSessions == nil {
				claimOutputSessions = make(map[string]struct{})
			}
			claimOutputSessions[session] = struct{}{}
		}
	}

	projection := oorLedgerActivityProjection{
		hidden:                 make(map[int64]struct{}),
		displayAmountByEntryID: make(map[int64]int64),
		repairableInternalSend: make(map[int64]struct{}),
	}
	for _, row := range rows {
		session, ok := oorSendSessionID(row)
		if !ok {
			continue
		}

		amounts := correlations.payAmountsByFundingSession[session]
		received := receivedBySession[session]
		if received == 0 {
			if internalSwapOORSend(correlations, session) {
				projection.hidden[row.GetEntryId()] = struct{}{}
				projection.repairableInternalSend[row.GetEntryId()] = struct{}{}

				continue
			}

			if consumePayFundingAmount(
				amounts, row.GetAmountSat(),
			) {

				projection.hidden[row.GetEntryId()] = struct{}{}
			}

			continue
		}

		for _, receiveRow := range receiveRowsBySession[session] {
			projection.hidden[receiveRow.GetEntryId()] = struct{}{}
		}

		switch delta := row.GetAmountSat() - received; {
		case delta == 0 && internalZeroDeltaSession(
			correlations, claimOutputSessions, session,
		):

			projection.hidden[row.GetEntryId()] = struct{}{}

		case delta > 0:
			if !consumePayFundingAmount(amounts, delta) {
				projection.displayAmountByEntryID[row.GetEntryId()] =
					-delta

				continue
			}
			projection.hidden[row.GetEntryId()] = struct{}{}
		}
	}

	return projection
}

// consumePayFundingAmount matches one pay-swap amount against an OOR send leg.
// The amount can be either the net send delta after wallet change, or the full
// send amount when the selected input produced no change.
func consumePayFundingAmount(amounts map[int64]int, amount int64) bool {
	if amounts[amount] == 0 {
		return false
	}

	amounts[amount]--

	return true
}

// hideChannelTransfers hides the transfers that fund and close the wallet's own
// channels. The money never left the wallet, so showing them would turn an
// opening into a large payment and a refresh into a second one back.
func hideChannelTransfers(ctx context.Context, deps *Deps,
	rows []*waverpc.TransactionHistoryEntry,
	projection oorLedgerActivityProjection) error {

	if deps.ChannelTransfers == nil {
		return nil
	}
	txids, err := deps.ChannelTransfers(ctx)
	if err != nil {
		return fmt.Errorf("list channel transfers: %w", err)
	}
	internal := make(map[string]struct{}, len(txids))
	for _, txid := range txids {
		internal[txid.String()] = struct{}{}
	}

	for _, row := range rows {
		session, ok := oorSendSessionID(row)
		if !ok {
			session, ok = oorReceiveSessionID(row)
		}
		if !ok || !sessionInSet(internal, session) {
			continue
		}
		projection.hidden[row.GetEntryId()] = struct{}{}
		projection.repairableInternalSend[row.GetEntryId()] = struct{}{}
	}

	return nil
}

// internalSwapOORSend reports whether a session-keyed OOR outflow is the
// claim or refund leg of an existing swap activity row. These sessions remain
// internal even when the claimed or refunded output has no separate ledger
// receive row to pair with the send.
func internalSwapOORSend(correlations swapOORCorrelations,
	session string) bool {

	return sessionInSet(correlations.claimSessions, session) ||
		sessionInSet(correlations.refundSessions, session)
}

// parseInSwapFundingHash extracts the payment hash an in-swap funding
// dispatch idempotency key commits to. lntypes.Hash.String renders
// natural-order hex, matching the swap summary's PaymentHash, so the
// parsed value indexes paySwapsByPaymentHash directly.
func parseInSwapFundingHash(key string) (string, bool) {
	hash, ok := strings.CutPrefix(
		key, swaps.InSwapFundingIdempotencyKeyPrefix,
	)
	if !ok || len(hash) != 64 {
		return "", false
	}
	if _, err := hex.DecodeString(hash); err != nil {
		return "", false
	}

	return strings.ToLower(hash), true
}

// dispatchKeyForSession resolves and memoizes the idempotency key an OOR
// session was dispatched with. Errors are not memoized, so later lookups can
// retry a transient failure.
func (h *history) dispatchKeyForSession(ctx context.Context, session string) (
	string, error) {

	if h.oorDispatchKeys == nil {
		h.oorDispatchKeys = make(map[string]string)
	}
	if key, ok := h.oorDispatchKeys[session]; ok {
		return key, nil
	}

	key, err := h.deps.OORDispatch.DispatchIdempotencyKey(ctx, session)
	if err != nil {
		return "", err
	}

	h.oorDispatchKeys[session] = key

	return key, nil
}

// correlateKeyedOORSends uses durable dispatch keys to hide swap funding sends
// and authorize startup repair, including rows already hidden by structured
// correlation. The funding key names the pay swap even when its record lacks
// the funding session id. Missing or unavailable dispatch evidence leaves the
// structured projection unchanged.
func (h *history) correlateKeyedOORSends(ctx context.Context,
	rows []*waverpc.TransactionHistoryEntry,
	correlations swapOORCorrelations,
	projection oorLedgerActivityProjection) {

	if h == nil || h.deps == nil || h.deps.OORDispatch == nil ||
		len(correlations.paySwapsByPaymentHash) == 0 {
		return
	}

	for _, row := range rows {
		entryID := row.GetEntryId()

		// Structured funding correlation hides a row without
		// necessarily authorizing repair. Resolve those rows too so an
		// older stored projection can be removed once dispatch evidence
		// proves it internal.
		if _, ok := projection.repairableInternalSend[entryID]; ok {
			continue
		}

		session, ok := oorSendSessionID(row)
		if !ok {
			continue
		}

		key, err := h.dispatchKeyForSession(ctx, session)
		if err != nil {
			if h.deps.Log != nil {
				h.deps.Log.DebugS(ctx, "Unable to resolve OOR "+
					"dispatch key for activity correlation",
					slog.String("err", err.Error()),
					slog.String("session_id", session),
				)
			}

			continue
		}

		hash, ok := parseInSwapFundingHash(key)
		if !ok {
			continue
		}

		if _, ok := correlations.paySwapsByPaymentHash[hash]; !ok {
			continue
		}

		projection.hidden[entryID] = struct{}{}
		projection.repairableInternalSend[entryID] = struct{}{}
	}
}

// internalZeroDeltaSession reports whether a balanced same-session OOR
// send+receive pair belongs to a swap-internal claim or refund. Those rows
// are already represented by the swap entry itself.
func internalZeroDeltaSession(correlations swapOORCorrelations,
	claimOutputSessions map[string]struct{}, session string) bool {

	return internalSwapOORSend(correlations, session) ||
		sessionInSet(claimOutputSessions, session)
}

// receiveMatchesClaimOutput reports whether an OOR receive row materialized
// the output produced by a receive-swap claim. Some ledgers record the OOR
// session id separately from the materialized output txid, while the swap
// summary stores the claim id as the output txid. Matching both keeps the
// internal send leg hidden in either shape.
func receiveMatchesClaimOutput(row *waverpc.TransactionHistoryEntry,
	claimSessions map[string]struct{}) bool {

	if len(claimSessions) == 0 {
		return false
	}

	if row == nil {
		return false
	}

	txid := strings.ToLower(row.GetTxid())
	if txid == "" {
		return false
	}

	return sessionInSet(claimSessions, txid)
}

// sessionInSet reports whether a normalized OOR session id appears in set.
func sessionInSet(set map[string]struct{}, session string) bool {
	_, ok := set[session]

	return ok
}

// creditTopupLink correlates one ledger OOR-send row to the credit pay
// operation whose Ark top-up it funded.
type creditTopupLink struct {
	paymentHash string

	// topupSat is the top-up amount recorded on the pay operation. A row
	// only matches when its outflow equals this amount, so a session-id
	// collision with an unrelated transfer cannot mislabel the feed.
	topupSat int64
}

// collectCreditTopupLinks asks the credit registry for the durable operation
// snapshot and indexes pay operations by their delegated top-up OOR session
// id. The raw ledger row of a credit top-up otherwise surfaces as an
// unexplained outgoing transfer (issue #989): the sats leave the VTXO balance
// through a plain OOR send whose ledger row carries no hint that it funded
// the credit account backing a sub-dust payment. Both hex orientations of
// each session id are indexed so the lookup is independent of the display
// convention the registry recorded. Transient registry errors degrade to an
// unlabeled feed rather than failing the listing.
func (h *history) collectCreditTopupLinks(
	ctx context.Context) map[string]creditTopupLink {

	if h.creditTopupLinksSet {
		return h.creditTopupLinks
	}
	h.creditTopupLinksSet = true

	if h.deps == nil || h.deps.CreditRegistry == nil {
		return nil
	}

	resp, err := h.deps.CreditRegistry.Ask(
		ctx, &credit.ListCreditOpsRequest{PendingOnly: false},
	).Await(ctx).Unpack()
	if err != nil {
		h.deps.resolveLog().DebugS(
			ctx,
			"Credit top-up labeling skipped: registry list failed",
			slog.String("err", err.Error()),
		)

		return nil
	}
	list, ok := resp.(*credit.ListCreditOpsResponse)
	if !ok {
		h.deps.resolveLog().DebugS(ctx,
			"Credit top-up labeling skipped: unexpected registry "+
				"response",
			slog.String("response_type", fmt.Sprintf("%T", resp)),
		)

		return nil
	}

	out := make(map[string]creditTopupLink)
	for i := range list.Ops {
		op := list.Ops[i]
		if op.Kind != credit.KindPay || op.OORSessionID == "" {
			continue
		}

		link := creditTopupLink{
			paymentHash: strings.TrimPrefix(op.OpKey, "pay:"),
			topupSat:    op.TopupSat,
		}

		key := strings.ToLower(op.OORSessionID)
		out[key] = link

		raw, err := hex.DecodeString(key)
		if err != nil || len(raw) != chainhash.HashSize {
			continue
		}
		if hash, err := chainhash.NewHash(raw); err == nil {
			out[strings.ToLower(hash.String())] = link
		}
	}

	h.creditTopupLinks = out

	return out
}

// creditTopupLinkForRow resolves the credit pay operation funded by one
// ledger OOR-send row, when one exists.
func creditTopupLinkForRow(row *waverpc.TransactionHistoryEntry,
	netOutflowSat int64,
	links map[string]creditTopupLink) (creditTopupLink, bool) {

	if len(links) == 0 {
		return creditTopupLink{}, false
	}

	session, ok := oorSendSessionID(row)
	if !ok {
		return creditTopupLink{}, false
	}

	link, ok := links[strings.ToLower(session)]
	if !ok {
		return creditTopupLink{}, false
	}

	// Match the wallet-facing outflow after self-change, not the gross
	// input spent by the ledger row. A mismatch still rejects unrelated
	// transfers even when their session id resolves to a credit operation.
	if link.topupSat > 0 && netOutflowSat != link.topupSat {
		return creditTopupLink{}, false
	}

	return link, true
}

// decorateCreditTopupEntry relabels the ledger row of a credit top-up
// transfer so it reads as the credit-funding leg of a payment instead of an
// unexplained outgoing transfer. The amount is left untouched: the row
// records the real VTXO outflow, while the surplus above the paid amount
// remains visible as the wallet's credit balance.
func decorateCreditTopupEntry(entry *wavewalletrpc.WalletEntry,
	link creditTopupLink) {

	if entry == nil {
		return
	}

	entry.Counterparty = creditCounterparty
	if entry.Progress == nil {
		entry.Progress = &wavewalletrpc.WalletEntryProgress{}
	}
	entry.Progress.PhaseLabel = creditTopupPhaseLabel
	if link.paymentHash != "" {
		entry.Progress.PaymentHash = link.paymentHash
	}
}

// oorSendSessionID extracts the session id from a ledger row that spends a VTXO
// through OOR.
func oorSendSessionID(row *waverpc.TransactionHistoryEntry) (string, bool) {
	if row == nil || row.GetType() != "oor" ||
		row.GetSubtype() != ledger.EventVTXOSent ||
		row.GetDebitAccount() != ledger.AccountTransfersOut ||
		row.GetCreditAccount() != ledger.AccountVTXOBalance ||
		row.GetAmountSat() <= 0 ||
		len(row.GetSessionId()) != chainhash.HashSize {
		return "", false
	}

	hash, err := chainhash.NewHash(row.GetSessionId())
	if err != nil {
		return "", false
	}

	return hash.String(), true
}

// oorReceiveSessionID extracts the session id from a ledger row that receives a
// VTXO through OOR.
func oorReceiveSessionID(row *waverpc.TransactionHistoryEntry) (string, bool) {
	session, _, ok := oorReceiveRef(row)

	return session, ok
}

// oorReceiveRef extracts the OOR output reference from structured ledger
// fields.
func oorReceiveRef(row *waverpc.TransactionHistoryEntry) (string, uint32,
	bool) {

	if row == nil || row.GetType() != "oor" ||
		row.GetSubtype() != ledger.EventVTXOReceived ||
		row.GetDebitAccount() != ledger.AccountVTXOBalance ||
		row.GetCreditAccount() != ledger.AccountTransfersIn ||
		row.GetAmountSat() <= 0 {
		return "", 0, false
	}

	var session string
	if len(row.GetSessionId()) > 0 {
		if len(row.GetSessionId()) != chainhash.HashSize {
			return "", 0, false
		}

		hash, err := chainhash.NewHash(row.GetSessionId())
		if err != nil {
			return "", 0, false
		}

		session = hash.String()
	} else {
		session = strings.ToLower(row.GetTxid())
		if len(session) != 64 {
			return "", 0, false
		}
		if _, err := hex.DecodeString(session); err != nil {
			return "", 0, false
		}
	}

	if row.GetOutputIndex() < 0 {
		return "", 0, false
	}

	return session, uint32(row.GetOutputIndex()), true
}

// applyOverlays elevates entries to FAILED in place when the runtime has
// flagged them past their wallet-level deadline. The underlying swap or
// ledger row is left alone; the elevation is a wallet-surface projection.
func (h *history) applyOverlays(entries []*wavewalletrpc.WalletEntry,
	swapEntryIDs map[string]struct{}) {

	for _, e := range entries {
		if e.GetStatus() != wavewalletrpc.EntryStatus_ENTRY_STATUS_PENDING {
			continue
		}
		if _, ok := swapEntryIDs[e.GetId()]; ok {
			continue
		}
		ov, ok := h.runtime.overlayFor(e.GetId())
		if !ok {
			continue
		}
		e.Status = ov.status
		if ov.failureReason != "" {
			e.FailureReason = ov.failureReason
		}
		e.FailureCode = failureCodePtr(ov.failureCode)
	}
}

// shouldInclude reports whether a kind should be queried based on the
// caller's kindFilter. An empty filter means include everything.
func (h *history) shouldInclude(filter map[wavewalletrpc.EntryKind]struct{},
	kind wavewalletrpc.EntryKind) bool {

	if len(filter) == 0 {
		return true
	}
	_, ok := filter[kind]

	return ok
}

// buildKindFilter materializes a set from the caller's repeated EntryKind
// filter. An empty input yields a nil set so the merger treats the call as
// "all kinds."
func buildKindFilter(kinds []wavewalletrpc.EntryKind,
) (map[wavewalletrpc.EntryKind]struct{}, error) {

	if len(kinds) == 0 {
		return nil, nil
	}

	out := make(map[wavewalletrpc.EntryKind]struct{}, len(kinds))
	for _, k := range kinds {
		switch k {
		case wavewalletrpc.EntryKind_ENTRY_KIND_SEND,
			wavewalletrpc.EntryKind_ENTRY_KIND_RECV,
			wavewalletrpc.EntryKind_ENTRY_KIND_DEPOSIT,
			wavewalletrpc.EntryKind_ENTRY_KIND_EXIT:

		default:
			return nil, fmt.Errorf("%w: %v", ErrUnsupportedKind, k)
		}
		out[k] = struct{}{}
	}

	return out, nil
}

// filterEntries applies pending_only and kind filters in one pass.
func filterEntries(entries []*wavewalletrpc.WalletEntry, pendingOnly bool,
	kindFilter map[wavewalletrpc.EntryKind]struct{}) []*wavewalletrpc.WalletEntry {

	out := entries[:0]
	for _, e := range entries {
		if pendingOnly && e.GetStatus() !=
			wavewalletrpc.EntryStatus_ENTRY_STATUS_PENDING {

			continue
		}
		if len(kindFilter) > 0 {
			if _, ok := kindFilter[e.GetKind()]; !ok {
				continue
			}
		}
		out = append(out, e)
	}

	return out
}

// dedupeByID collapses entries that share a canonical id, keeping the
// most-recent UpdatedAtUnix. Rows without an id (e.g. ledger fallbacks
// that synthesize "ledger-N") are never deduped; collapsing them by ""
// would silently merge unrelated rows.
//
// Returns a fresh slice; the input slice is sorted in place but not
// otherwise mutated. The caller (history.List) re-sorts after filtering
// anyway, so the local sort here is not load-bearing for output order —
// it only governs which duplicate wins.
func dedupeByID(
	entries []*wavewalletrpc.WalletEntry) []*wavewalletrpc.WalletEntry {

	if len(entries) <= 1 {
		return entries
	}

	// Sort by updated_at desc so the first occurrence of each id is the
	// most-recent one; the set lookup then keeps it.
	sort.SliceStable(entries, func(i, j int) bool {
		return entries[i].GetUpdatedAtUnix() >
			entries[j].GetUpdatedAtUnix()
	})

	seen := fn.NewSet[string]()
	out := make([]*wavewalletrpc.WalletEntry, 0, len(entries))
	for _, e := range entries {
		id := e.GetId()
		if id == "" {
			out = append(out, e)

			continue
		}
		if seen.Contains(id) {
			continue
		}
		seen.Add(id)
		out = append(out, e)
	}

	return out
}

// paginate slices entries by offset and limit, returning a fresh slice so
// the caller cannot mutate the merger's internal buffer.
func paginate(entries []*wavewalletrpc.WalletEntry, offset,
	limit uint32) []*wavewalletrpc.WalletEntry {

	if offset >= uint32(len(entries)) {
		return nil
	}
	end := offset + limit
	if end > uint32(len(entries)) {
		end = uint32(len(entries))
	}
	page := make([]*wavewalletrpc.WalletEntry, 0, end-offset)
	page = append(page, entries[offset:end]...)

	return page
}

// walletEntryFromLedgerRow projects one ledger/sweep row onto a WalletEntry.
// Returns (entry, true) when the row maps onto a user-facing wallet
// operation; (nil, false) when the row should be hidden from the wallet
// view (e.g. internal fee accounting rows we don't yet model).
func walletEntryFromLedgerRow(t *waverpc.TransactionHistoryEntry) (
	*wavewalletrpc.WalletEntry, bool) {

	if t == nil {
		return nil, false
	}

	kind, direction, ok := classifyLedgerRow(t)
	if !ok {
		return nil, false
	}

	id := ledgerActivityID(t, kind)
	if id == "" {
		// Fall back to entry_id for ledger-backed rows so every
		// WalletEntry has a stable id.
		id = fmt.Sprintf("ledger-%d", t.GetEntryId())
	}

	amount := t.GetAmountSat() * direction

	return &wavewalletrpc.WalletEntry{
		Id:            id,
		Kind:          kind,
		Status:        statusForLedgerRow(t),
		AmountSat:     amount,
		FeeSat:        t.GetFeeSat(),
		Counterparty:  ledgerCounterparty(t, kind),
		CreatedAtUnix: t.GetCreatedAtUnixS(),
		UpdatedAtUnix: t.GetCreatedAtUnixS(),
		// A confirmed boarding deposit carries its allocated address as
		// a structured onchain-address request, so a client reads the
		// deposit address from request.onchain_address rather than
		// parsing it out of the deposit-<address> id. Nil for every
		// non-deposit row and for an older daemon that does not surface
		// boarding_address.
		Request:  requestFromOnchainAddress(t.GetBoardingAddress()),
		Progress: progressFromLedgerRow(t),
	}, true
}

// ledgerActivityID returns the stable activity id for one ledger-backed row.
// A confirmed boarding-deposit (wallet_utxo_created) row is keyed by
// deposit-<boarding_address> when the daemon surfaces the address, so it shares
// the id of the pending row Deposit projected and upserts onto it. It falls
// back to txid:vout for an older daemon that does not set boarding_address, and
// then to the bare txid. Because the key is the address, multiple UTXOs paid to
// the same (single-use-by-design) boarding address collapse into one row; the
// ledger and the ONCHAIN view retain the per-UTXO truth.
func ledgerActivityID(t *waverpc.TransactionHistoryEntry,
	kind wavewalletrpc.EntryKind) string {

	if t == nil || t.GetTxid() == "" {
		return ""
	}

	if kind == wavewalletrpc.EntryKind_ENTRY_KIND_DEPOSIT &&
		t.GetSubtype() == ledger.EventWalletUTXOCreated {

		// Prefer the address-scoped id so the confirmed deposit row
		// shares a canonical id with the pending deposit-<address> row
		// projected by Deposit, letting the store upsert flip it to
		// COMPLETE. Fall back to txid:vout for older daemons that do
		// not surface the boarding address on the history row.
		if addr := t.GetBoardingAddress(); addr != "" {
			return fmt.Sprintf("deposit-%s", addr)
		}
		if t.GetOutputIndex() >= 0 {
			return fmt.Sprintf("%s:%d", t.GetTxid(),
				t.GetOutputIndex())
		}
	}

	return t.GetTxid()
}

// statusForLedgerRow folds the ledger row's confirmation_status into the
// flat EntryStatus the API surfaces. Detailed lifecycle context stays in
// WalletEntry.progress and InspectActivity; confirmed on-chain deposits stay
// pending while they are still waiting to board into a confirmed round.
func statusForLedgerRow(
	t *waverpc.TransactionHistoryEntry) wavewalletrpc.EntryStatus {

	if t.GetType() == "oor" && t.GetConfirmationStatus() == "recorded" {
		return wavewalletrpc.EntryStatus_ENTRY_STATUS_COMPLETE
	}

	return statusFromLedgerConfirmation(t.GetConfirmationStatus())
}

// progressFromLedgerRow projects ledger confirmation metadata onto
// WalletEntryProgress.
func progressFromLedgerRow(
	t *waverpc.TransactionHistoryEntry) *wavewalletrpc.WalletEntryProgress {

	if t == nil {
		return nil
	}

	phase, label := phaseFromLedgerConfirmation(t.GetConfirmationStatus())
	if t.GetType() == "oor" && t.GetConfirmationStatus() == "recorded" {
		phase = wavewalletrpc.WalletEntryPhase_WALLET_ENTRY_PHASE_CONFIRMED
		label = "confirmed"
	}

	return &wavewalletrpc.WalletEntryProgress{
		Phase:              phase,
		PhaseLabel:         label,
		Txid:               t.GetTxid(),
		ConfirmationHeight: t.GetConfirmationHeight(),
	}
}

// isInternalSweepFeeLeg reports whether a ledger history row is one of the
// sweep-typed pure fee accounting legs: the unilateral exit cost
// (onchain_fee_paid) or the boarding-sweep chain cost
// (boarding_sweep_fee_paid). These legs are not transactions of their own:
// the real exit or sweep row already reports their cost in fee_sat, so
// surfacing them would show the fee a second time as a separate outflow.
// Both the activity and the onchain-history projections use this predicate
// so they cannot drift.
//
// The match is deliberately on the subtype rather than on the sweep type
// alone: a vtxo_sent row with a chain txid and no round or session is also
// typed sweep, and that row is the user-visible exit itself.
func isInternalSweepFeeLeg(t *waverpc.TransactionHistoryEntry) bool {
	if t.GetType() != "sweep" {
		return false
	}

	switch t.GetSubtype() {
	case ledger.EventOnchainFeePaid, ledger.EventBoardingSweepFeePaid:
		return true

	default:
		return false
	}
}

// classifyLedgerRow maps a ledger row's type+subtype+account triple onto
// a WalletEntry kind and an amount-sign direction (+1 incoming, -1
// outgoing). Returns ok=false for rows that don't map onto a user-facing
// wallet operation (internal fee bookkeeping, intermediate states).
func classifyLedgerRow(t *waverpc.TransactionHistoryEntry) (
	wavewalletrpc.EntryKind, int64, bool) {

	switch t.GetType() {
	case "boarding":
		// The boarding type covers both the confirmed-deposit row
		// (wallet_utxo_created) and the round's boarding_fee_paid
		// accounting leg. Only the former is a user-facing deposit —
		// surfacing the fee leg would fabricate a phantom DEPOSIT row
		// for the fee amount; the fee itself is already attributed to
		// the real deposit row's fee_sat by the history SQL.
		if t.GetSubtype() == ledger.EventBoardingFeePaid {
			return wavewalletrpc.EntryKind_ENTRY_KIND_UNSPECIFIED,
				0, false
		}

		return wavewalletrpc.EntryKind_ENTRY_KIND_DEPOSIT, +1, true

	case "sweep":
		// The sweep type covers tracked boarding-sweep transactions AND
		// two pure fee accounting legs. The legs would surface as
		// permanently PENDING phantom EXIT rows for the fee amount, so
		// hide them; see isInternalSweepFeeLeg.
		if isInternalSweepFeeLeg(t) {
			return wavewalletrpc.EntryKind_ENTRY_KIND_UNSPECIFIED,
				0, false
		}

		return wavewalletrpc.EntryKind_ENTRY_KIND_EXIT, -1, true

	case "oor":
		// The ledger books OOR receives as
		// `debit vtxo_balance, credit transfers_in` and OOR sends
		// as `debit transfers_out, credit vtxo_balance` (see
		// ledger/handlers.go handleVTXOReceived/handleVTXOSent).
		// Classify the wallet direction off the counterparty side
		// so we don't depend on which leg the daemon row carries.
		switch {
		case t.GetCreditAccount() == ledger.AccountTransfersIn:
			return wavewalletrpc.EntryKind_ENTRY_KIND_RECV, +1, true

		case t.GetDebitAccount() == ledger.AccountTransfersOut:
			return wavewalletrpc.EntryKind_ENTRY_KIND_SEND, -1, true
		}

		// OOR rows without a recognisable counterparty account are
		// internal bookkeeping — hide them from the wallet view.
		return wavewalletrpc.EntryKind_ENTRY_KIND_UNSPECIFIED, 0, false

	default:
		// Round-level and other rows are not yet modeled as wallet
		// operations in v1.
		return wavewalletrpc.EntryKind_ENTRY_KIND_UNSPECIFIED, 0, false
	}
}

// statusFromLedgerConfirmation maps the ledger row's confirmation_status
// string onto the flat wallet status.
func statusFromLedgerConfirmation(s string) wavewalletrpc.EntryStatus {
	switch s {
	case "confirmed", "swept":
		return wavewalletrpc.EntryStatus_ENTRY_STATUS_COMPLETE

	case "failed":
		return wavewalletrpc.EntryStatus_ENTRY_STATUS_FAILED

	default:
		return wavewalletrpc.EntryStatus_ENTRY_STATUS_PENDING
	}
}

// phaseFromLedgerConfirmation maps the ledger confirmation string to the
// normalized wallet phase and label.
func phaseFromLedgerConfirmation(s string) (wavewalletrpc.WalletEntryPhase,
	string) {

	switch s {
	case "boarding":
		return wavewalletrpc.WalletEntryPhase_WALLET_ENTRY_PHASE_SETTLING,
			"boarding"

	case "confirmed", "swept":
		return wavewalletrpc.WalletEntryPhase_WALLET_ENTRY_PHASE_CONFIRMED,
			"confirmed"

	case "failed":
		return wavewalletrpc.WalletEntryPhase_WALLET_ENTRY_PHASE_FAILED,
			"failed"

	default:
		return wavewalletrpc.WalletEntryPhase_WALLET_ENTRY_PHASE_PAYMENT_DETECTED,
			"payment_detected"
	}
}

// ledgerCounterparty renders a short, display-friendly counterparty for a
// ledger-derived WalletEntry. For DEPOSIT rows it returns the literal
// "boarding"; for EXIT rows it returns the txid (truncated); for SEND/RECV
// OOR rows it returns the txid or an empty string when the row carries
// none.
func ledgerCounterparty(t *waverpc.TransactionHistoryEntry,
	kind wavewalletrpc.EntryKind) string {

	switch kind {
	case wavewalletrpc.EntryKind_ENTRY_KIND_DEPOSIT:
		return "boarding"

	case wavewalletrpc.EntryKind_ENTRY_KIND_EXIT:
		return truncate(t.GetTxid(), truncatedCounterpartyLen)

	default:
		return truncate(t.GetTxid(), truncatedCounterpartyLen)
	}
}
