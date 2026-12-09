package waved

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/lightninglabs/wavelength/arkrpc"
	"github.com/lightninglabs/wavelength/lib/batchschedule"
	oortx "github.com/lightninglabs/wavelength/lib/tx/oor"
	"github.com/lightninglabs/wavelength/lib/types"
	mailboxconn "github.com/lightninglabs/wavelength/mailbox/conn"
	"github.com/lightninglabs/wavelength/serverconn"
	fn "github.com/lightningnetwork/lnd/fn/v2"
)

// arkVersionNegotiation is the outcome of the bootstrap GetInfo negotiation.
// connectAndBootstrapMailbox is the sole owner of this negotiation: it caches
// every value below before constructing the mailbox runtime, so the later
// round-actor initialization and refresh-only GetInfo calls never renegotiate.
type arkVersionNegotiation struct {
	// operatorPubKey is the operator's main public key.
	operatorPubKey *btcec.PublicKey

	// selectedArkVersion is the Ark protocol version to bind to the
	// runtime. It is always non-zero on a successful negotiation.
	selectedArkVersion uint32

	// terms is the initial operator terms parsed from the same response, so
	// the round actor does not need a second negotiating call.
	terms *types.OperatorTerms
}

// operatorTermsFromResponse parses operator terms from a GetInfo response. It
// is shared by the bootstrap negotiation and the refresh-only path so both
// produce identical terms from the same fields.
func operatorTermsFromResponse(resp *arkrpc.GetInfoResponse) (
	*types.OperatorTerms, error) {

	if resp == nil {
		return nil, fmt.Errorf("nil GetInfo response")
	}

	if len(resp.Pubkey) == 0 {
		return nil, fmt.Errorf("operator pubkey is missing")
	}

	pubKey, err := btcec.ParsePubKey(resp.Pubkey)
	if err != nil {
		return nil, fmt.Errorf("parse operator pubkey: %w", err)
	}

	minVTXOAmount := resp.MinVtxoAmountSat
	if minVTXOAmount < resp.DustLimit {
		minVTXOAmount = resp.DustLimit
	}

	vtxoConfirmations := resp.VtxoConfirmations
	if vtxoConfirmations == 0 {
		// Older operators used MinConfirmations for both boarding
		// inputs and commitment outputs. Preserve that behavior until
		// the server explicitly advertises the split policy.
		vtxoConfirmations = resp.MinConfirmations
	}

	schedule, err := arkrpc.ParseBatchSchedule(resp.BatchSchedule)
	if err != nil {
		return nil, fmt.Errorf("batch schedule: %w", err)
	}

	var assetRefs []string
	for _, policy := range resp.Assets {
		if policy.GetAssetRef() != "" {
			assetRefs = append(assetRefs, policy.GetAssetRef())
		}
	}

	var oorCarrierPubKey *btcec.PublicKey
	if len(resp.OorCarrierPubkey) > 0 {
		// Parse leniently so a malformed asset-only carrier key never
		// blocks Bitcoin-only bootstrap or terms refresh; SendAssetOOR
		// fails closed when OORCarrierPubKey is nil.
		if parsed, parseErr := oortx.ParseCarrierPubKey(
			resp.OorCarrierPubkey,
		); parseErr == nil {

			oorCarrierPubKey = parsed
		}
	}

	var assetCarrierFloor btcutil.Amount
	if resp.AssetCarrierFloorSat > 0 {
		if resp.AssetCarrierFloorSat > int64(btcutil.MaxSatoshi) {
			return nil, fmt.Errorf("asset_carrier_floor_sat %d "+
				"exceeds max satoshi",
				resp.AssetCarrierFloorSat)
		}
		if resp.MaxVtxoAmount > 0 &&
			resp.AssetCarrierFloorSat > resp.MaxVtxoAmount {
			return nil, fmt.Errorf("asset_carrier_floor_sat %d "+
				"exceeds max_vtxo_amount %d",
				resp.AssetCarrierFloorSat, resp.MaxVtxoAmount)
		}
		assetCarrierFloor = btcutil.Amount(resp.AssetCarrierFloorSat)
	}

	// The forfeit penalty key, sweep key and sweep delay are no longer
	// global operator terms; they are delivered per round in the batch
	// info, so GetInfo no longer carries them.
	return &types.OperatorTerms{
		BatchSchedule:           schedule,
		PubKey:                  pubKey,
		BoardingExitDelay:       resp.BoardingExitDelay,
		VTXOExitDelay:           resp.VtxoExitDelay,
		DustLimit:               btcutil.Amount(resp.DustLimit),
		MinVTXOAmount:           btcutil.Amount(minVTXOAmount),
		MinBoardingAmount:       btcutil.Amount(resp.MinBoardingAmount),
		MaxVTXOAmount:           btcutil.Amount(resp.MaxVtxoAmount),
		FeeRate:                 btcutil.Amount(resp.FeeRate),
		MinOperatorFee:          btcutil.Amount(resp.MinOperatorFee),
		FreeRefreshWindowBlocks: resp.FreeRefreshWindowBlocks,
		MinConfirmations:        resp.MinConfirmations,
		VTXOConfirmations:       vtxoConfirmations,
		MaxOORLineageVBytes:     resp.MaxOorLineageVbytes,
		MaxUserBalance:          btcutil.Amount(resp.MaxUserBalance),
		AssetRefs:               assetRefs,
		OORCarrierPubKey:        oorCarrierPubKey,
		AssetCarrierFloor:       assetCarrierFloor,
	}, nil
}

// clientSupportedArkVersions returns the Ark protocol versions this client
// advertises during bootstrap, ordered by preference. Production supports only
// v1; no production default advertises a higher version.
func clientSupportedArkVersions() []uint32 {
	return []uint32{arkrpc.ArkProtocolVersionV1}
}

// onServerIncompatible is the connector compatibility callback. When the
// mailbox connector hits its first permanent version error it transitions to a
// terminal incompatible state and invokes this once. We mark the daemon
// disconnected and log the actionable upgrade information. This is an external
// compatibility condition rather than an internal bug, so it logs below error
// level.
func (s *Server) onServerIncompatible(statusErr *mailboxconn.StatusError) {
	s.serverConnected.Store(false)

	ctx := context.Background()

	if statusErr == nil {
		s.log.WarnS(ctx, "Server connection became incompatible", nil)

		return
	}

	s.log.WarnS(ctx, "Server connection became incompatible", statusErr,
		slog.String("code", statusErr.Code()),
		slog.Any(
			"supported_mailbox_versions",
			statusErr.SupportedMailboxVersions(),
		),
		slog.Any(
			"supported_ark_versions",
			statusErr.SupportedArkVersions(),
		),
	)
}

// negotiateArkBootstrap performs the single bootstrap GetInfo call that owns
// Ark protocol version selection. It delegates the version decision to a
// serverconn.ArkVersionNegotiator over the direct ArkService connection, then
// parses the initial operator terms from the same response so the round actor
// never renegotiates.
//
// It returns an error without selecting a version when no compatible version
// exists, so the caller can refuse to create the runtime.
func (s *Server) negotiateArkBootstrap(ctx context.Context,
	clientSupported []uint32) (*arkVersionNegotiation, error) {

	client := s.operatorArkClient()
	if client == nil {
		return nil, fmt.Errorf("operator connection not initialized")
	}

	negotiator := serverconn.NewArkVersionNegotiator(
		client, clientSupported,
	)

	resp, selected, err := negotiator.Bootstrap(ctx)
	if err != nil {
		return nil, err
	}

	terms, err := operatorTermsFromResponse(resp)
	if err != nil {
		return nil, err
	}

	return &arkVersionNegotiation{
		operatorPubKey:     terms.PubKey,
		selectedArkVersion: selected,
		terms:              terms,
	}, nil
}

// clockOffsetLogThreshold is the estimated operator clock offset above which
// a scheduled refresh logs the offset. The offset is still applied; the log
// only helps diagnose a badly skewed host.
const clockOffsetLogThreshold = time.Hour

// roundOperatorTerms returns the operator terms a new registration attempt
// should use. An event-driven operator's cached terms are returned as is. For
// a scheduled operator the terms are fetched fresh, because its published
// slot list rolls forward every interval, and the fetch is timed so the
// attempt can correct for the difference between the local and operator
// clocks when it aims for a registration window.
//
// The returned snapshot is private to the attempt, so it never overwrites a
// concurrent refresh of the shared cache.
func (s *Server) roundOperatorTerms(ctx context.Context) (*types.OperatorTerms,
	error) {

	cached := s.loadOperatorTerms()
	if cached == nil {
		return nil, fmt.Errorf("operator terms unavailable")
	}

	if cached.BatchSchedule.IsNone() {
		return cached, nil
	}

	// Stamp both ends of the round trip as tightly as possible around the
	// RPC; the operator's clock reading falls somewhere between them.
	sent := time.Now()
	terms, err := s.fetchOperatorTerms(ctx)
	received := time.Now()
	if err != nil {
		return nil, err
	}

	// Personalized limits come from the authenticated terms and must not
	// be replaced by the generic values in this response.
	if s.hasPersonalizedLimits.Load() {
		terms.MaxVTXOAmount = cached.MaxVTXOAmount
		terms.MaxUserBalance = cached.MaxUserBalance
	}

	terms.BatchSchedule = fn.MapOption(
		func(p batchschedule.Published) batchschedule.Published {
			offset := batchschedule.EstimateClockOffset(
				p.ServerTime(), sent, received,
			)
			if offset.Abs() > clockOffsetLogThreshold {
				s.log.InfoS(ctx, "Operator clock differs from "+
					"local clock",
					slog.Duration("offset", offset),
				)
			}

			return p.WithClockOffset(offset)
		},
	)(terms.BatchSchedule)

	return terms, nil
}

// roundTermsSource adapts the server's scheduled-terms refresh to the round
// actor's OperatorTermsSource interface.
type roundTermsSource struct {
	server *Server
}

// FreshOperatorTerms fetches the operator terms a new registration attempt
// should use. See Server.roundOperatorTerms.
func (r *roundTermsSource) FreshOperatorTerms(ctx context.Context) (
	*types.OperatorTerms, error) {

	return r.server.roundOperatorTerms(ctx)
}
