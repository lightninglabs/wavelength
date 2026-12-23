//go:build wavewalletrpc && swapruntime

package swapwallet

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/lightninglabs/wavelength/rpc/swapclientrpc"
	"github.com/lightninglabs/wavelength/rpc/wavewalletrpc"
	"github.com/lightninglabs/wavelength/waverpc"
	"google.golang.org/protobuf/encoding/protojson"
)

// defaultCreditReadTimeout bounds optional remote credit enrichment during a
// balance read. The local satoshi balance remains useful when this call times
// out, so refresh paths must not wait on remote connectivity indefinitely.
const defaultCreditReadTimeout = 2 * time.Second

// Service implements the daemon-side WalletService gRPC handler. It is a
// thin facade: every method translates the proto request into typed internal
// calls (router, recv, history, runtime) and returns a normalized response.
// No business logic lives here.
type Service struct {
	wavewalletrpc.UnimplementedWalletServiceServer

	deps    *Deps
	runtime *Runtime
	router  *router
	recv    *receiver
	history *history

	creditReadTimeout time.Duration
}

// newService builds the Service handle given its composed dependencies and
// runtime owner. The internal router, receiver, and history hold the
// dispatch logic for Send, Recv, and List respectively; service.go remains
// pure wiring.
func newService(deps *Deps, runtime *Runtime) *Service {
	return &Service{
		deps:              deps,
		runtime:           runtime,
		router:            newRouter(deps, runtime),
		recv:              newReceiver(deps, runtime),
		history:           newHistory(deps, runtime),
		creditReadTimeout: defaultCreditReadTimeout,
	}
}

// earmarkedCreditSat reports the credit balance reserved by live prepared
// credit-backed sends. The daemon wires it into the credit auto-redeem
// interlock so the sweep never redeems credits a prepared-but-unsent send is
// about to spend. It satisfies credit.EarmarkFunc.
func (s *Service) earmarkedCreditSat(context.Context) (uint64, error) {
	return s.router.intents.earmarkedCreditSat(), nil
}

// Create initializes a new wallet from a freshly generated aezeed
// mnemonic. The handler is admin-shape — it runs BEFORE the swap runtime
// is live — so it does not depend on Runtime, router, recv, or history.
func (s *Service) Create(ctx context.Context,
	req *wavewalletrpc.CreateRequest) (*wavewalletrpc.CreateResponse,
	error) {

	return s.create(ctx, req)
}

// Unlock decrypts the on-disk wallet seed and starts the wallet
// subsystem. Admin-shape handler; does not depend on Runtime.
func (s *Service) Unlock(ctx context.Context,
	req *wavewalletrpc.UnlockRequest) (*wavewalletrpc.UnlockResponse,
	error) {

	return s.unlock(ctx, req)
}

// PrepareSend validates and previews an outbound payment, returning a
// short-lived intent that Send can consume.
func (s *Service) PrepareSend(ctx context.Context,
	req *wavewalletrpc.PrepareSendRequest) (
	*wavewalletrpc.PrepareSendResponse, error) {

	if err := s.requireWalletReady(ctx); err != nil {
		return nil, err
	}

	return s.router.PrepareSend(ctx, req)
}

// Send dispatches a previously prepared outbound payment. Invoice intents
// route through the daemon-owned swap subserver; onchain intents route through
// the existing LeaveVTXOs cooperative-exit RPC.
func (s *Service) Send(ctx context.Context, req *wavewalletrpc.SendRequest) (
	*wavewalletrpc.SendResponse, error) {

	if err := s.requireWalletReady(ctx); err != nil {
		return nil, err
	}

	return s.router.Send(ctx, req)
}

// Exit queues cooperative leave by default, or starts forced unroll when the
// request carries the exact acknowledgement string.
func (s *Service) Exit(ctx context.Context, req *wavewalletrpc.ExitRequest) (
	*wavewalletrpc.ExitResponse, error) {

	return s.exit(ctx, req)
}

// Refresh re-issues VTXOs into a new batch, resetting their expiry. It is
// the wallet-facing route to the recovery a wallet needs after missing a
// refresh window: an expired VTXO holds no spendable value until it has
// been re-issued, and this is what re-issues it.
func (s *Service) Refresh(ctx context.Context,
	req *wavewalletrpc.RefreshRequest) (*wavewalletrpc.RefreshResponse,
	error) {

	return s.refresh(ctx, req)
}

// GetExitPlan previews whether the backing wallet has enough confirmed fee
// inputs for unilateral exit and returns a backing-wallet funding address when
// more fee inputs are needed.
func (s *Service) GetExitPlan(ctx context.Context,
	req *wavewalletrpc.GetExitPlanRequest) (
	*wavewalletrpc.GetExitPlanResponse, error) {

	return s.getExitPlan(ctx, req)
}

// ExportExit exports signed ancestry and an optional final timeout sweep
// for an externally funded unroll.
func (s *Service) ExportExit(ctx context.Context,
	req *wavewalletrpc.ExportExitRequest) (
	*wavewalletrpc.ExportExitResponse, error) {

	return s.exportExit(ctx, req)
}

// ExportExits exports several targets with a common deduplicated graph.
func (s *Service) ExportExits(ctx context.Context,
	req *wavewalletrpc.ExportExitsRequest) (
	*wavewalletrpc.ExportExitsResponse, error) {

	return s.exportExits(ctx, req)
}

// SweepWallet previews or broadcasts a normal backing-wallet sweep. Boarding
// UTXOs remain owned by the dedicated boarding-sweep flow.
func (s *Service) SweepWallet(ctx context.Context,
	req *wavewalletrpc.SweepWalletRequest) (
	*wavewalletrpc.SweepWalletResponse, error) {

	return s.sweepWallet(ctx, req)
}

// ExitStatus reports the current phase of an exit (unroll) job for the
// specified VTXO outpoint by proxying waverpc.GetUnrollStatus.
func (s *Service) ExitStatus(ctx context.Context,
	req *wavewalletrpc.ExitStatusRequest) (
	*wavewalletrpc.ExitStatusResponse, error) {

	return s.exitStatus(ctx, req)
}

// ExitSummary reports the wallet-wide portfolio of in-progress exits by
// proxying the daemon's aggregate exit view.
func (s *Service) ExitSummary(ctx context.Context,
	req *wavewalletrpc.ExitSummaryRequest) (
	*wavewalletrpc.ExitSummaryResponse, error) {

	return s.exitSummary(ctx, req)
}

// Recv opens an out-swap via the daemon-owned swap subserver and returns the
// daemon-signed BOLT-11 invoice plus the initial WalletEntry. The invoice
// is signed with a payment-scoped daemon-managed auth key (PR #337);
// nothing in the wallet layer generates or holds raw private keys.
func (s *Service) Recv(ctx context.Context, req *wavewalletrpc.RecvRequest) (
	*wavewalletrpc.RecvResponse, error) {

	if err := s.requireWalletReady(ctx); err != nil {
		return nil, err
	}

	return s.recv.Recv(ctx, req)
}

// LookupRecv returns the result of an earlier Recv made with the same
// request_id. It only reads.
func (s *Service) LookupRecv(ctx context.Context,
	req *wavewalletrpc.LookupRecvRequest) (*wavewalletrpc.RecvResponse,
	error) {

	if err := s.requireWalletReady(ctx); err != nil {
		return nil, err
	}

	return s.recv.LookupRecv(ctx, req)
}

// RecvOnActiveChannel issues an invoice only against existing inbound capacity.
func (s *Service) RecvOnActiveChannel(ctx context.Context,
	req *wavewalletrpc.RecvRequest) (*wavewalletrpc.RecvResponse, error) {

	if err := s.requireWalletReady(ctx); err != nil {
		return nil, err
	}

	return s.recv.receive(ctx, req, true)
}

// List returns the unified, normalized wallet history merged across the
// swap subserver and the daemon's ledger/sweep stores.
func (s *Service) List(ctx context.Context, req *wavewalletrpc.ListRequest) (
	*wavewalletrpc.ListResponse, error) {

	return s.history.List(ctx, req)
}

// Deposit returns a fresh boarding onchain address by delegating to the
// daemon's existing NewAddress RPC. The wallet layer never derives keys or
// constructs scripts itself.
func (s *Service) Deposit(ctx context.Context,
	req *wavewalletrpc.DepositRequest) (*wavewalletrpc.DepositResponse,
	error) {

	if err := s.requireWalletReady(ctx); err != nil {
		return nil, err
	}

	addrResp, err := s.deps.RPCServer.NewAddress(
		ctx, &waverpc.NewAddressRequest{},
	)
	if err != nil {
		return nil, fmt.Errorf("new boarding address: %w", err)
	}

	// The returned entry is keyed by the address-scoped id the confirmed
	// deposit will later carry (deposit-<address>), so a caller can
	// correlate this response with the eventual activity row. It is
	// deliberately NOT projected into the store: merely allocating an
	// address is not a pending deposit (no funds are in flight), so
	// persisting it would strand a PENDING row for every unfunded address a
	// user ever requests. A deposit becomes an activity row only once the
	// daemon records the incoming UTXO (at confirmation); before that,
	// unconfirmed boarding funds surface via Balance.
	createdAt := nowUnix()
	requestPhase := wavewalletrpc.
		WalletEntryPhase_WALLET_ENTRY_PHASE_REQUEST_CREATED
	entry := &wavewalletrpc.WalletEntry{
		Id:            fmt.Sprintf("deposit-%s", addrResp.GetAddress()),
		Kind:          wavewalletrpc.EntryKind_ENTRY_KIND_DEPOSIT,
		Status:        wavewalletrpc.EntryStatus_ENTRY_STATUS_PENDING,
		AmountSat:     int64(req.GetAmtSatHint()),
		Counterparty:  "boarding",
		CreatedAtUnix: createdAt,
		UpdatedAtUnix: createdAt,
		Request:       requestFromOnchainAddress(addrResp.GetAddress()),
		Progress: &wavewalletrpc.WalletEntryProgress{
			Phase:      requestPhase,
			PhaseLabel: "address_issued",
		},
	}

	return &wavewalletrpc.DepositResponse{
		OnchainAddress: addrResp.GetAddress(),
		Entry:          entry,
	}, nil
}

// requireWalletReady rejects wallet verbs that need unlocked key material
// before they can reach swap or address-generation code paths.
func (s *Service) requireWalletReady(ctx context.Context) error {
	if s == nil || s.deps == nil || s.deps.RPCServer == nil {
		return statusSwapBackendUnavailable()
	}

	info, err := s.deps.RPCServer.GetInfo(
		ctx, &waverpc.GetInfoRequest{},
	)
	if err != nil {
		return fmt.Errorf("get info: %w", err)
	}

	switch info.GetWalletState() {
	case waverpc.WalletState_WALLET_STATE_READY:
		return nil

	case waverpc.WalletState_WALLET_STATE_NONE:
		return waverpc.WalletNotReadyStateError(
			"wallet is not ready", waverpc.WalletNotReadyStateNone,
		)

	case waverpc.WalletState_WALLET_STATE_LOCKED:
		return waverpc.WalletNotReadyStateError(
			"wallet is not ready",
			waverpc.WalletNotReadyStateLocked,
		)

	case waverpc.WalletState_WALLET_STATE_SYNCING:
		return waverpc.WalletNotReadyStateError(
			"wallet is not ready",
			waverpc.WalletNotReadyStateSyncing,
		)

	default:
		return waverpc.WalletNotReadyStateError(
			"wallet is not ready",
			waverpc.WalletNotReadyStateUnknown,
		)
	}
}

// Balance composes the unified balance summary by reading the daemon's
// existing GetBalance RPC and projecting its fields onto the flat
// confirmed/pending shape exposed by the wallet layer.
func (s *Service) Balance(ctx context.Context,
	req *wavewalletrpc.BalanceRequest) (*wavewalletrpc.BalanceResponse,
	error) {

	return s.fetchBalance(ctx)
}

// Status returns wallet readiness, network, balance summary, and pending
// count in one shot by composing over the daemon's existing GetInfo,
// GetBalance, and the swap subserver's ListSwaps (pending_only).
func (s *Service) Status(ctx context.Context,
	req *wavewalletrpc.StatusRequest) (*wavewalletrpc.StatusResponse,
	error) {

	if s.deps.RPCServer == nil {
		return nil, statusSwapBackendUnavailable()
	}

	info, err := s.deps.RPCServer.GetInfo(
		ctx, &waverpc.GetInfoRequest{},
	)
	if err != nil {
		return nil, fmt.Errorf("get info: %w", err)
	}

	bal, err := s.fetchBalance(ctx)
	if err != nil {
		return nil, err
	}

	pendingCount, err := s.countPendingEntries(ctx)
	if err != nil {
		return nil, err
	}

	state := info.GetWalletState()

	return &wavewalletrpc.StatusResponse{
		// Ready collapses to "wallet fully usable for signing".
		Ready: state == waverpc.WalletState_WALLET_STATE_READY,

		// Unlocked retains the legacy wallet-exists signal exposed
		// by this field. Use Ready to determine whether wallet RPCs
		// are currently usable.
		Unlocked: state ==
			waverpc.WalletState_WALLET_STATE_LOCKED ||
			state == waverpc.WalletState_WALLET_STATE_SYNCING ||
			state == waverpc.WalletState_WALLET_STATE_READY,

		Network:      info.GetNetwork(),
		Balance:      bal,
		PendingCount: pendingCount,
	}, nil
}

// SubscribeWallet streams activity updates and is resumable: each response
// carries the monotonic event_seq of the update as its cursor, and a client
// reconnects with SubscribeWalletRequest.cursor set to the last value it
// processed to replay everything after it without gaps.
//
// Replay start:
//   - cursor > 0: replay events after cursor, then stream live.
//   - cursor == 0 && include_existing: replay the full history, then live.
//   - cursor == 0 && !include_existing: stream live only.
//
// A slow consumer that overflows the send buffer receives a SubscribeGap
// rather than losing updates silently; it reconciles via List and resumes from
// the cursor. Without a canonical store the stream degrades to the legacy
// live-only behaviour (an optional List snapshot, then best-effort updates).
func (s *Service) SubscribeWallet(req *wavewalletrpc.SubscribeWalletRequest,
	stream wavewalletrpc.WalletService_SubscribeWalletServer) error {

	ctx := stream.Context()

	kindFilter, err := buildKindFilter(req.GetKinds())
	if err != nil {
		return err
	}

	// Subscribe BEFORE the replay/snapshot so live updates that fire during
	// it are buffered rather than lost; the cursor dedupes the overlap.
	sub := s.runtime.subscribe()
	defer s.runtime.unsubscribe(sub)

	store := s.deps.ActivityStore

	// lastSeq is the highest cursor sent so far. It bounds the live loop's
	// dedup against the replay and is the resume point advertised in a gap.
	var lastSeq int64
	switch {
	case store != nil:
		from, replay := replayStart(req)
		if replay {
			last, replayErr := s.replayEvents(
				ctx, stream, from, kindFilter,
			)
			if replayErr != nil {
				return replayErr
			}
			lastSeq = last
		}

	case req.GetIncludeExisting():
		// Legacy no-store fallback: a one-shot List snapshot with no
		// cursor, then best-effort live updates.
		if err := s.streamListSnapshot(ctx, stream, req); err != nil {
			return err
		}
	}

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()

		case upd, ok := <-sub.ch:
			if !ok {
				return nil
			}

			// A consumer that fell behind is told to reconcile
			// rather than silently missing the dropped updates.
			if sub.overflowed.Swap(false) {
				if err := stream.Send(
					gapResponse(lastSeq),
				); err != nil {
					return err
				}
			}

			// With a store, skip anything the replay already sent;
			// the no-store path has no cursor, so it forwards all.
			if store != nil && upd.seq <= lastSeq {
				continue
			}
			if !kindAllowed(kindFilter, upd.entry) {
				continue
			}

			if err := stream.Send(
				entryResponse(upd.seq, upd.entry),
			); err != nil {
				return err
			}
			if upd.seq > lastSeq {
				lastSeq = upd.seq
			}
		}
	}
}

// replayStart resolves where a resumable subscribe replays from. A non-zero
// cursor resumes strictly after it; a zero cursor with include_existing
// replays the full history; a zero cursor without it skips replay and streams
// live only.
func replayStart(req *wavewalletrpc.SubscribeWalletRequest) (int64, bool) {
	switch {
	case req.GetCursor() > 0:
		return req.GetCursor(), true

	case req.GetIncludeExisting():
		return 0, true

	default:
		return 0, false
	}
}

// replayEvents pages the append-only event log from cursor and streams each
// transition, returning the highest event_seq sent. The client's cursor
// selects the start and every row past it is new: the sequence is monotonic
// but not contiguous, so a burned value is simply absent, never a dropped
// event.
func (s *Service) replayEvents(ctx context.Context,
	stream wavewalletrpc.WalletService_SubscribeWalletServer, from int64,
	kindFilter map[wavewalletrpc.EntryKind]struct{}) (int64, error) {

	store := s.deps.ActivityStore
	limit := int32(s.deps.resolveMaxListLimit())
	cursor := from
	for {
		events, err := store.PullEvents(ctx, cursor, limit)
		if err != nil {
			return cursor, fmt.Errorf("subscribe replay: %w", err)
		}
		if len(events) == 0 {
			return cursor, nil
		}

		for _, ev := range events {
			cursor = ev.EventSeq

			entry, err := walletEntryFromEventJSON(ev.EntryJson)
			if err != nil {
				// A single corrupt row must not kill the
				// stream; the cursor has already advanced past
				// it.
				s.deps.resolveLog().WarnS(ctx, "Subscribe "+
					"replay skipped: decode failed", err)

				continue
			}
			if !kindAllowed(kindFilter, entry) {
				continue
			}
			if err := stream.Send(
				entryResponse(ev.EventSeq, entry),
			); err != nil {
				return cursor, err
			}
		}

		if len(events) < int(limit) {
			return cursor, nil
		}
	}
}

// streamListSnapshot sends the current activity snapshot as cursor-0 entry
// responses. It is the no-store legacy path: without an event log there is no
// resumable cursor, so a fresh List stands in for the replay.
func (s *Service) streamListSnapshot(ctx context.Context,
	stream wavewalletrpc.WalletService_SubscribeWalletServer,
	req *wavewalletrpc.SubscribeWalletRequest) error {

	// Use the configured hard cap rather than the default page size so a
	// wallet with more than defaultListLimit entries gets a complete
	// snapshot; a truncated one would let the subscriber observe live
	// updates referencing rows it never saw.
	snapshot, err := s.history.List(ctx, &wavewalletrpc.ListRequest{
		View:  wavewalletrpc.ListView_LIST_VIEW_ACTIVITY,
		Kinds: req.GetKinds(),
		Limit: s.deps.resolveMaxListLimit(),
	})
	if err != nil {
		return fmt.Errorf("snapshot: %w", err)
	}

	for _, e := range snapshot.GetActivity().GetEntries() {
		if err := stream.Send(entryResponse(0, e)); err != nil {
			return err
		}
	}

	return nil
}

// kindAllowed reports whether entry passes the kind filter. A nil/empty filter
// admits every kind.
func kindAllowed(filter map[wavewalletrpc.EntryKind]struct{},
	entry *wavewalletrpc.WalletEntry) bool {

	if len(filter) == 0 {
		return true
	}
	_, ok := filter[entry.GetKind()]

	return ok
}

// walletEntryFromEventJSON reconstructs the emitted WalletEntry from an event
// row's protojson snapshot.
func walletEntryFromEventJSON(entryJSON string) (*wavewalletrpc.WalletEntry,
	error) {

	var entry wavewalletrpc.WalletEntry
	opts := protojson.UnmarshalOptions{DiscardUnknown: true}
	if err := opts.Unmarshal([]byte(entryJSON), &entry); err != nil {
		return nil, err
	}

	return &entry, nil
}

// entryResponse wraps a projected activity row and its cursor as a stream item.
func entryResponse(cursor int64,
	row *wavewalletrpc.WalletEntry) *wavewalletrpc.SubscribeWalletResponse {

	return &wavewalletrpc.SubscribeWalletResponse{
		Cursor: cursor,
		Update: &wavewalletrpc.SubscribeWalletResponse_Entry{
			Entry: row,
		},
	}
}

// gapResponse signals the consumer fell behind the live buffer. It carries the
// resume cursor: the consumer reconciles current state via List, then resumes
// the subscription from it.
func gapResponse(cursor int64) *wavewalletrpc.SubscribeWalletResponse {
	return &wavewalletrpc.SubscribeWalletResponse{
		Cursor: cursor,
		Update: &wavewalletrpc.SubscribeWalletResponse_Gap{
			Gap: &wavewalletrpc.SubscribeGap{
				Reason: "subscriber fell behind the live " +
					"buffer; reconcile via List and " +
					"resume from cursor",
			},
		},
	}
}

// fetchBalance is the shared helper that pulls the daemon's GetBalance and
// projects its richer breakdown onto the flat wallet shape. Optional credit
// enrichment has its own short deadline; when it is unavailable, the method
// still returns the authoritative local satoshi balance.
func (s *Service) fetchBalance(ctx context.Context) (
	*wavewalletrpc.BalanceResponse, error) {

	if s.deps.RPCServer == nil {
		return nil, statusSwapBackendUnavailable()
	}

	bal, err := s.deps.RPCServer.GetBalance(
		ctx, &waverpc.GetBalanceRequest{},
	)
	if err != nil {
		return nil, fmt.Errorf("get balance: %w", err)
	}

	// confirmed_sat is the spendable VTXO balance only — funds the
	// user can actually send right now. Boarding-confirmed funds
	// are NOT spendable as VTXOs until `ark board` registers them
	// into a round, so they belong in pending_in_sat alongside
	// boarding-unconfirmed. Once a round checkpoint adopts the boarding
	// UTXO, the funding output disappears from ListUnspent before the
	// resulting VTXO becomes live; keep that adopted amount in
	// pending_in_sat so the user does not see balance drop to zero
	// during commitment confirmation. The daemon's GetBalance shape
	// returns total_confirmed_sat = vtxo_balance_sat +
	// boarding_confirmed_sat; mapping that conflated total onto
	// confirmed_sat would tell the user they have spendable balance
	// immediately after a faucet deposit, before any round commit, which
	// the proto contract (and the `send` verb's runtime check)
	// explicitly disallow.
	// pending_out_sat sums outbound and in-flight value: the boarding
	// sweep plus both in-flight VTXO buckets. confirmed_sat is VTXO-live
	// only.
	resp := &wavewalletrpc.BalanceResponse{
		ConfirmedSat: bal.GetVtxoBalanceSat(),
		PendingInSat: bal.GetBoardingConfirmedSat() +
			bal.GetBoardingUnconfirmedSat() +
			bal.GetBoardingAdoptedSat(),
		PendingOutSat: bal.GetBoardingPendingSweepSat() +
			bal.GetVtxoPendingSat() +
			bal.GetVtxoUnilateralExitSat(),

		// Channel money stays out of confirmed_sat. Swaps and on-chain
		// sends draw on VTXOs, so a caller sizing one of those must not
		// count it.
		ChannelSat:          bal.GetArkChannelSat(),
		ChannelSpendableSat: bal.GetArkChannelSpendableSat(),
		ChannelIncomplete:   bal.GetArkChannelIncomplete(),
	}
	payouts, err := s.deps.channelPayouts(ctx)
	if err != nil {
		s.deps.resolveLog().DebugS(ctx, "Channel payouts not known yet",
			slog.String("err", err.Error()),
		)
		resp.ChannelIncomplete = true
	}
	for _, payout := range payouts {
		resp.ChannelPayoutsSat = append(
			resp.ChannelPayoutsSat, payout.GetAmountSat(),
		)
	}

	if s.deps.SwapService == nil {
		return resp, nil
	}

	creditCtx, cancel := context.WithTimeout(
		ctx, s.creditReadTimeout,
	)
	defer cancel()

	credits, err := s.deps.SwapService.ListCredits(
		creditCtx, &swapclientrpc.ListCreditsRequest{
			Limit: 1,
		},
	)
	if err != nil {
		s.deps.resolveLog().WarnS(
			ctx,
			"Credit balance enrichment skipped",
			err,
		)

		return resp, nil
	}

	resp.CreditAvailableSat = credits.GetAvailableSat()
	resp.CreditReservedSat = credits.GetReservedSat()

	return resp, nil
}

// countPendingEntries returns the wallet-level count of in-flight entries. It
// delegates to the history merger's full-feed pending count rather than a
// List page total, which is capped at one page under cursor pagination.
func (s *Service) countPendingEntries(ctx context.Context) (uint32, error) {
	count, err := s.history.countPending(ctx)
	if err != nil {
		return 0, fmt.Errorf("count pending: %w", err)
	}

	return count, nil
}
