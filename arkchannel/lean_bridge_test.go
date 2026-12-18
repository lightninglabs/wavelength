package arkchannel

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/psbt/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

// leanVectorsPath is the conformance vector file emitted by the Lean model in
// formal/lean/arkchannel.
var leanVectorsPath = filepath.Join(
	"..", "formal", "lean", "arkchannel", "vectors.jsonl",
)

// leanKnownDivergences lists every vector on which the Go state machine is
// known to disagree with the Lean model, keyed by vector ID, with the reason.
// The replay requires this list to be exact, so a divergence that disappears
// fails the test just like a new one.
var leanKnownDivergences = map[string]string{}

// leanErrorPatterns maps each Lean rejection site to the exact error message
// that site produces in state.go.
var leanErrorPatterns = map[string]*regexp.Regexp{
	"prepPhase": leanPattern(
		`cannot start OOR preparation from \S+`,
	),
	"receiptMismatch": leanPattern(
		`receipt does not match signed settlement`,
	),
	"receiptPhase": leanPattern(`cannot accept close receipt from \S+`),
	"boundOther":   leanPattern(`channel already bound to another VTXO`),
	"bindPhase":    leanPattern(`cannot bind VTXO from \S+`),
	"finFundingNoSource": leanPattern(
		`cannot finalize funding before VTXO binding`,
	),
	"finFundingNoBacking": leanPattern(
		`cannot finalize funding before signed backing`,
	),
	"finFundingAbandoned": leanPattern(
		`cannot finalize abandoned channel`,
	),
	"backingNoSource": leanPattern(
		`cannot record backing before VTXO binding`,
	),
	"backingAbandoned": leanPattern(
		`cannot record backing for abandoned channel`,
	),
	"backingOther": leanPattern(`channel already has another backing`),
	"cancelPhase": leanPattern(
		`cannot finish funding cancellation from \S+`,
	),
	"cancelBeforeAbort": leanPattern(
		`cannot finish funding cancellation before OOR abort`,
	),
	"oorFinNoSource": leanPattern(
		`cannot finalize OOR before VTXO binding`,
	),
	"oorFinSession": leanPattern(
		`finalized OOR session does not match channel source`,
	),
	"oorFinAborted": leanPattern(
		`cannot finalize an aborted OOR transfer`,
	),
	"oorFinPhase": leanPattern(`cannot finalize OOR from \S+`),
	"recoveryNotReady": leanPattern(
		`cannot install channel recovery before finalized backing`,
	),
	"recoveryAbandoned": leanPattern(
		`cannot install recovery for abandoned channel`,
	),
	"spendIncomplete": leanPattern(`source spend evidence is incomplete`),
	"spendNotReady": leanPattern(
		`cannot handle source spend before recovery is ready`,
	),
	"spendPhase": leanPattern(`cannot handle source spend from \S+`),
	"expiringNotReady": leanPattern(
		`source expiry requires finalized funding and local recovery`,
	),
	"expiringPhase": leanPattern(
		`cannot protect expiring source from \S+`,
	),
	"abortNoSource": leanPattern(`cannot abort OOR before VTXO binding`),
	"abortSession": leanPattern(
		`aborted OOR session does not match channel source`,
	),
	"abortFinalized": leanPattern(
		`cannot abort a finalized OOR transfer`,
	),
	"abortPhase":  leanPattern(`cannot abort OOR from \S+`),
	"abortReason": leanPattern(`OOR abort reason is required`),
	"activePhase": leanPattern(`cannot activate channel from \S+`),
	"activePoint": leanPattern(
		`lnd activated an unexpected channel point`,
	),
	"materializePhase": leanPattern(`cannot materialize channel from \S+`),
	"publishPhase":     leanPattern(`cannot publish backing from \S+`),
	"publishMismatch": leanPattern(
		`published backing transaction does not match`,
	),
	"observeMismatch": leanPattern(
		`observed backing transaction does not match`,
	),
	"observeNotReady": leanPattern(
		`backing observed before recovery is ready`,
	),
	"observePhase": leanPattern(`cannot observe backing from \S+`),
	"closedPhase":  leanPattern(`cannot close channel from \S+`),
	"requestOther": leanPattern(
		`channel already has another cooperative close request`,
	),
	"requestPhase": leanPattern(
		`cannot cooperatively close channel from \S+`,
	),
	"signedNoRequest": leanPattern(
		`cooperative close request is missing`,
	),
	"signedPhase": leanPattern(
		`cannot authorize cooperative close from \S+`,
	),
	"signedOther": leanPattern(
		`channel already has another cooperative close authorization`,
	),
	"coopPublishedMissing": leanPattern(
		`authorized cooperative close is missing`,
	),
	"coopPublishedMismatch": leanPattern(
		`finalized cooperative close does not match`,
	),
	"coopFinalizePhase": leanPattern(
		`cannot finalize cooperative close from \S+`,
	),
	"coopObservedMismatch": leanPattern(
		`observed cooperative payout does not match authorization`,
	),
	"coopObservedPhase": leanPattern(
		`unexpected observed cooperative payout phase`,
	),
	"coopAbortPhase": leanPattern(
		`cannot abort cooperative close from \S+`,
	),
	"expiryReason": leanPattern(`expiry reason is required`),
	"failedOther": leanPattern(
		`channel already failed for another reason`,
	),
	"cancellingOther": leanPattern(
		`channel already cancelling for another reason`,
	),
	"safetyBoundary": leanPattern(
		`cannot fail channel after safety boundary`,
	),
	"failReason":       leanPattern(`failure reason is required`),
	"vBackingNoSource": leanPattern(`backing has no bound VTXO`),
	"vFactsNoSource":   leanPattern(`funding facts require a bound VTXO`),
	"vFinNoBacking": leanPattern(
		`funding finalization requires signed backing`,
	),
	"vPhaseNeedsBacking": leanPattern(
		`phase \S+ requires finalized backing`,
	),
	"vOORFinNoBacking": leanPattern(
		`OOR finalization requires finalized backing`,
	),
	"vFinAndAborted": leanPattern(
		`OOR transfer cannot be finalized and aborted`,
	),
	"vRecoveryNoBacking": leanPattern(
		`channel recovery requires finalized backing`,
	),
	"vConflictNotReady": leanPattern(
		`source conflict requires ready recovery`,
	),
	"vPublishedPhase": leanPattern(
		`published backing requires on-chain phase`,
	),
	"vCloseNoRequest": leanPattern(
		`cooperative close has no request or source`,
	),
	"vCoopClosingNoRequest": leanPattern(
		`invalid cooperative close negotiation`,
	),
	"vCoopNoClose": leanPattern(`cooperative close lacks authorization`),
	"vPhaseCloseFacts": leanPattern(
		`phase \S+ has cooperative close facts`,
	),
	"vAbandonedNoReason": leanPattern(
		`abandoned channel requires a reason`,
	),
	"vReasonNotFailed": leanPattern(
		`non-failed channel cannot have a failure reason`,
	),
	"vRequestedBound": leanPattern(
		`requested channel already has a bound VTXO`,
	),
	"vRequestedFacts": leanPattern(`requested channel has advanced facts`),
	"vNegotiatingUnbound": leanPattern(
		`negotiating channel has no bound VTXO`,
	),
	"vNegotiatingOOR": leanPattern(
		`negotiating channel has terminal OOR facts`,
	),
	"vBackingReadyOOR": leanPattern(
		`backing-ready channel has terminal OOR facts`,
	),
	"vBackingReadyRecovered": leanPattern(
		`recovery-ready channel must be activating`,
	),
	"vUnilateralNotReady": leanPattern(
		`unilateral recovery requires finalized funding and an ` +
			`installed exit`,
	),
	"vAdvancedNotReady": leanPattern(
		`channel advanced before OOR finalization and recovery ` +
			`installation`,
	),
	"vCancellingNoPrep": leanPattern(
		`cancelling channel has no preparation`,
	),
	"vFailedCrossed": leanPattern(
		`failed channel crossed the safety boundary`,
	),
	"vFailedNotAborted": leanPattern(
		`failed channel did not abort prepared OOR`,
	),
	"vOnChainUnpublished": leanPattern(
		`on-chain phase requires published backing`,
	),
}

// leanPattern anchors one error message pattern.
func leanPattern(pattern string) *regexp.Regexp {
	return regexp.MustCompile("^" + pattern + "$")
}

// leanConflict is the fixed source conflict used for every abstract conflict
// flag and every complete SourceSpent event.
var leanConflict = SourceConflict{
	OutPoint: wire.OutPoint{
		Hash:  chainhash.Hash{0xaa},
		Index: 1,
	},
	SpendingTxID: chainhash.Hash{0xbb},
}

// leanFixture holds the concrete payload behind every Lean atom. Backings are
// indexed by source and variant, and close authorizations by source, request,
// and variant, because each payload is only valid for the source and request
// it was built against.
type leanFixture struct {
	terms    Terms
	sources  [2]VTXOBinding
	backings [2][2]Backing
	requests [2]CooperativeCloseRequest
	closes   [2][2][2]CooperativeClose
}

// newLeanFixture builds real signed payloads for every atom the Lean model
// uses.
func newLeanFixture(t testing.TB) *leanFixture {
	t.Helper()

	terms, source, request, clientKey, hubKey, operatorKey :=
		testCooperativeCloseFixture(asTestingT(t), KindPromotion, 5_000)

	f := &leanFixture{terms: terms}
	f.sources[0] = source
	f.sources[1] = leanAlternateSource(t, source)
	f.requests[0] = request
	f.requests[1] = CooperativeCloseRequest{
		Initiator:            PartyClient,
		ClientDeliveryScript: testCooperativeOwnerKey(3),
		HubDeliveryScript:    testCooperativeOwnerKey(2),
	}
	require.NoError(t, f.requests[1].Validate())

	for s := range f.sources {
		for v := range f.backings[s] {
			f.backings[s][v] = leanBacking(
				t, terms, f.sources[s], byte(v+1),
			)
		}
		for r := range f.requests {
			for v := range f.closes[s][r] {
				f.closes[s][r][v] = leanClose(
					t, terms, f.sources[s], f.requests[r],
					v, clientKey, hubKey, operatorKey,
				)
			}
		}
	}

	return f
}

// asTestingT narrows a testing.TB to the *testing.T the shared fixtures take.
func asTestingT(t testing.TB) *testing.T {
	tt, ok := t.(*testing.T)
	if !ok {
		panic("Lean fixtures require *testing.T")
	}

	return tt
}

// leanAlternateSource derives a second valid prepared output for the same
// terms by spending a different Ark input.
func leanAlternateSource(t testing.TB, source VTXOBinding) VTXOBinding {
	t.Helper()

	tx := wire.NewMsgTx(2)
	require.NoError(
		t,
		tx.Deserialize(
			bytes.NewReader(source.ArkTransaction),
		),
	)
	tx.TxIn[0].PreviousOutPoint.Index = 7

	var raw bytes.Buffer
	require.NoError(t, tx.Serialize(&raw))
	txid := tx.TxHash()
	source.OORSessionID = [32]byte(txid)
	source.OutPoint.Hash = txid
	source.ArkTransaction = raw.Bytes()

	return source
}

// leanBacking builds a signed backing for one source. The variant changes the
// funding output script, which changes the backing transaction ID.
func leanBacking(t testing.TB, terms Terms, source VTXOBinding,
	variant byte) Backing {

	t.Helper()

	packet, err := psbt.New(nil, []*wire.TxOut{{
		Value:    int64(terms.Capacity),
		PkScript: []byte{0x51, 0x20, variant},
	}}, 2, 0, nil)
	require.NoError(t, err)
	template, err := NewBackingTemplate(packet, terms, source)
	require.NoError(t, err)
	clientSig := signBacking(
		asTestingT(t), template, terms, PartyClient,
		testPolicyPrivateKey(terms.Kind, 4),
	)
	hubSig := signBacking(
		asTestingT(t), template, terms, PartyHub,
		testPolicyPrivateKey(terms.Kind, 5),
	)
	backing, err := template.Complete(terms, source, clientSig, hubSig)
	require.NoError(t, err)

	return backing
}

// leanClose builds the hub's close authorization for one source and request.
// Variant 0 pays the hub a third of the capacity; variant 1 pays it nothing,
// which is the case where the client may report the finalized close.
func leanClose(t testing.TB, terms Terms, source VTXOBinding,
	request CooperativeCloseRequest, variant int, clientKey, hubKey,
	operatorKey *btcec.PrivateKey) CooperativeClose {

	t.Helper()

	hubShare := terms.Capacity / 3
	if variant == 1 {
		hubShare = 0
	}
	template, err := NewCooperativeCloseTemplate(
		terms, source, request, terms.Capacity-hubShare, hubShare, 5,
	)
	require.NoError(t, err)

	return completeTestCooperativeClose(
		asTestingT(t), template, terms, source, request, clientKey,
		hubKey, operatorKey,
	)
}

// leanReason maps a Lean reason atom to a failure string.
func leanReason(atom int) string {
	if atom == 0 {
		return ""
	}

	return fmt.Sprintf("lean reason %d", atom)
}

// leanSnap is a parsed abstract snapshot.
type leanSnap struct {
	phase    Phase
	flags    [9]bool
	source   int
	backing  int
	request  int
	close    int
	failure  int
	rendered string
}

// leanPhaseByName resolves a durable phase name.
func leanPhaseByName(name string) (Phase, bool) {
	for phase := PhaseRequested; phase <= PhaseCoopClosePublished; phase++ {
		if phase.String() == name {
			return phase, true
		}
	}

	return 0, false
}

// parseLeanAtom parses an optional atom, where -1 means absent.
func parseLeanAtom(text string) (int, error) {
	if text == "-" {
		return -1, nil
	}

	return strconv.Atoi(text)
}

// parseLeanSnap parses the canonical snapshot text emitted by Lean.
func parseLeanSnap(text string) (leanSnap, error) {
	parts := strings.Split(text, "/")
	if len(parts) != 7 || len(parts[1]) != 9 {
		return leanSnap{}, fmt.Errorf("malformed snapshot %q", text)
	}
	phase, ok := leanPhaseByName(parts[0])
	if !ok {
		return leanSnap{}, fmt.Errorf("unknown phase %q", parts[0])
	}

	snap := leanSnap{phase: phase, rendered: text}
	for i, flag := range parts[1] {
		snap.flags[i] = flag == '1'
	}

	atoms := []*int{
		&snap.source, &snap.backing, &snap.request, &snap.close,
	}
	for i, atom := range atoms {
		value, err := parseLeanAtom(parts[i+2])
		if err != nil {
			return leanSnap{}, err
		}
		*atom = value
	}

	failure, err := strconv.Atoi(parts[6])
	if err != nil {
		return leanSnap{}, err
	}
	snap.failure = failure

	return snap, nil
}

// atomOr returns the atom, or zero when it is absent. Payloads are always
// built against the snapshot's own source and request, or the canonical one.
func atomOr(atom int) int {
	if atom < 0 {
		return 0
	}

	return atom
}

// snapshot builds the concrete snapshot behind one abstract snapshot.
func (f *leanFixture) snapshot(abs leanSnap) Snapshot {
	src := atomOr(abs.source)
	req := atomOr(abs.request)
	snapshot := Snapshot{
		Terms:                 f.terms.Clone(),
		Phase:                 abs.phase,
		OORPreparationStarted: abs.flags[0],
		ClientFinalized:       abs.flags[1],
		HubFinalized:          abs.flags[2],
		OORFinalized:          abs.flags[3],
		OORAborted:            abs.flags[4],
		ClientRecoveryReady:   abs.flags[5],
		HubRecoveryReady:      abs.flags[6],
		BackingPublished:      abs.flags[8],
		Failure:               leanReason(abs.failure),
	}
	if abs.source >= 0 {
		source := f.sources[abs.source].Clone()
		snapshot.Source = &source
	}
	if abs.backing >= 0 {
		backing := f.backings[src][abs.backing].Clone()
		snapshot.Backing = &backing
	}
	if abs.flags[7] {
		conflict := leanConflict
		snapshot.SourceConflict = &conflict
	}
	if abs.request >= 0 {
		request := f.requests[abs.request].Clone()
		snapshot.CooperativeCloseRequest = &request
	}
	if abs.close >= 0 {
		settlement := f.closes[src][req][abs.close].Clone()
		snapshot.CooperativeClose = &settlement
	}

	return snapshot
}

// abstract renders a concrete snapshot in the Lean text form. A payload that
// matches no fixture renders as `?`, which can never equal a Lean result.
func (f *leanFixture) abstract(snapshot Snapshot) string {
	flags := []bool{
		snapshot.OORPreparationStarted, snapshot.ClientFinalized,
		snapshot.HubFinalized, snapshot.OORFinalized,
		snapshot.OORAborted, snapshot.ClientRecoveryReady,
		snapshot.HubRecoveryReady, snapshot.SourceConflict != nil,
		snapshot.BackingPublished,
	}
	var flagText strings.Builder
	for _, flag := range flags {
		if flag {
			flagText.WriteByte('1')
		} else {
			flagText.WriteByte('0')
		}
	}

	source, src := "-", 0
	if snapshot.Source != nil {
		source = "?"
		for i := range f.sources {
			if bindingsEqual(f.sources[i], *snapshot.Source) {
				source, src = strconv.Itoa(i), i
			}
		}
	}
	backing := "-"
	if snapshot.Backing != nil {
		backing = "?"
		for i, candidate := range f.backings[src] {
			if backingsEqual(candidate, *snapshot.Backing) {
				backing = strconv.Itoa(i)
			}
		}
	}
	request, req := "-", 0
	if snapshot.CooperativeCloseRequest != nil {
		request = "?"
		for i := range f.requests {
			if cooperativeCloseRequestsEqual(
				f.requests[i],
				*snapshot.CooperativeCloseRequest,
			) {

				request, req = strconv.Itoa(i), i
			}
		}
	}
	closeText := "-"
	if snapshot.CooperativeClose != nil {
		closeText = "?"
		for i := range f.closes[src][req] {
			if cooperativeClosesEqual(
				f.closes[src][req][i],
				*snapshot.CooperativeClose,
			) {

				closeText = strconv.Itoa(i)
			}
		}
	}
	failure := "?"
	for atom := range 3 {
		if leanReason(atom) == snapshot.Failure {
			failure = strconv.Itoa(atom)
		}
	}

	return strings.Join([]string{
		snapshot.Phase.String(), flagText.String(), source, backing,
		request, closeText, failure,
	}, "/")
}

// flipHash returns a different hash for a mismatching identifier.
func flipHash(hash [32]byte, hit bool) [32]byte {
	if !hit {
		hash[31] ^= 0xff
	}

	return hash
}

// event builds the concrete event behind one Lean event against the payloads
// of the snapshot it is applied to.
func (f *leanFixture) event(pre leanSnap, text string) (Event, error) {
	parts := strings.Split(text, ":")
	args := make([]int, 0, len(parts)-1)
	party := PartyClient
	for _, arg := range parts[1:] {
		switch arg {
		case "client":
			party = PartyClient

			continue

		case "hub":
			party = PartyHub

			continue
		}
		value, err := strconv.Atoi(arg)
		if err != nil {
			return nil, err
		}
		args = append(args, value)
	}
	arg := func(i int) int {
		return args[i]
	}
	hit := func(i int) bool {
		return args[i] == 1
	}

	src := atomOr(pre.source)
	req := atomOr(pre.request)
	backing := f.backings[src][atomOr(pre.backing)]
	settlement := f.closes[src][req][atomOr(pre.close)]
	session := f.sources[src].OORSessionID

	switch parts[0] {
	case "oor_preparation_started":
		return &OORPreparationStarted{}, nil

	case "expire_pre_ponr":
		return &ExpirePrePONR{
			Reason:            leanReason(arg(0)),
			PreparationAbsent: hit(1),
		}, nil

	case "bind_vtxo":
		return &BindVTXO{Binding: f.sources[arg(0)].Clone()}, nil

	case "funding_finalized":
		return &FundingFinalized{Party: party}, nil

	case "backing_signed":
		return &BackingSigned{
			Backing: f.backings[src][arg(0)].Clone(),
		}, nil

	case "funding_canceled":
		return &FundingCanceled{}, nil

	case "oor_finalized":
		return &OORFinalized{SessionID: flipHash(session, hit(0))}, nil

	case "recovery_package_installed":
		return &RecoveryPackageInstalled{Party: party}, nil

	case "oor_aborted":
		return &OORAborted{
			SessionID: flipHash(session, hit(0)),
			Reason:    leanReason(arg(1)),
		}, nil

	case "channel_active":
		return &ChannelActive{
			ChannelPointHash: flipHash(
				backing.ChannelPoint.Hash, hit(0),
			),
			ChannelPointIndex: backing.ChannelPoint.Index,
		}, nil

	case "materialize":
		return &Materialize{}, nil

	case "source_spent":
		if !hit(0) {
			return &SourceSpent{}, nil
		}

		return &SourceSpent{
			OutPoint:     leanConflict.OutPoint,
			SpendingTxID: leanConflict.SpendingTxID,
		}, nil

	case "source_expiring":
		return &SourceExpiring{}, nil

	case "cooperative_close_observed":
		return &CooperativeCloseObserved{
			TxID: flipHash(settlement.TxID, hit(0)),
		}, nil

	case "backing_published":
		return &BackingPublished{
			TxID: flipHash(backing.ChannelPoint.Hash, hit(0)),
		}, nil

	case "backing_observed":
		return &BackingObserved{
			TxID: flipHash(backing.ChannelPoint.Hash, hit(0)),
		}, nil

	case "channel_closed":
		return &ChannelClosed{}, nil

	case "request_cooperative_close":
		return &RequestCooperativeClose{
			Request: f.requests[arg(0)].Clone(),
		}, nil

	case "cooperative_close_signed":
		return &CooperativeCloseSigned{
			Close: f.closes[src][req][arg(0)].Clone(),
		}, nil

	case "cooperative_close_ready":
		return &CooperativeCloseReady{
			Receipt: flipHash(
				settlement.AuthorizationReceipt(), hit(0),
			),
		}, nil

	case "cooperative_close_published":
		return &CooperativeClosePublished{
			TxID: flipHash(settlement.TxID, hit(0)),
		}, nil

	case "cooperative_close_finalized":
		return &CooperativeCloseFinalized{}, nil

	case "cooperative_close_aborted":
		return &CooperativeCloseAborted{}, nil

	case "fail":
		return &Fail{Reason: leanReason(arg(0))}, nil

	default:
		return nil, fmt.Errorf("unknown Lean event %q", text)
	}
}

// leanActionName renders an action kind in the Lean naming.
func leanActionName(actions []Action) string {
	if len(actions) == 0 {
		return ""
	}
	if len(actions) > 1 {
		return "multiple"
	}

	switch actions[0].(type) {
	case *NegotiateFunding:
		return "negotiate_funding"

	case *CommitOOR:
		return "commit_oor"

	case *PrepareRecovery:
		return "prepare_recovery"

	case *AbortOOR:
		return "abort_oor"

	case *ActivateChannel:
		return "activate_channel"

	case *CancelFunding:
		return "cancel_funding"

	case *PublishChannel:
		return "publish_channel"

	case *ForceCloseChannel:
		return "force_close_channel"

	case *NegotiateCooperativeClose:
		return "negotiate_cooperative_close"

	case *PublishCooperativeClose:
		return "publish_cooperative_close"

	case *FinalizeCooperativeClose:
		return "finalize_cooperative_close"

	default:
		return fmt.Sprintf("%T", actions[0])
	}
}

// leanResult is one Lean function result: an error class, or a value.
type leanResult struct {
	Err     string  `json:"err"`
	Changed *bool   `json:"changed"`
	Next    string  `json:"next"`
	Action  *string `json:"action"`
}

// leanVector is one line of the Lean conformance vector file.
type leanVector struct {
	Kind    string     `json:"kind"`
	Code    int        `json:"code"`
	Name    *string    `json:"name"`
	Pre     string     `json:"pre"`
	Snap    string     `json:"snap"`
	Event   string     `json:"event"`
	Apply   leanResult `json:"apply"`
	Step    leanResult `json:"step"`
	Persist bool       `json:"persist"`
	Result  leanResult `json:"result"`
	Local   string     `json:"local"`
	Origin  string     `json:"origin"`
	Allow   bool       `json:"allow"`
}

// checkLeanError compares a Go error against a Lean error class.
func checkLeanError(class string, err error) string {
	pattern, ok := leanErrorPatterns[class]
	if !ok {
		return fmt.Sprintf("unmapped Lean error class %q", class)
	}
	if err == nil {
		return fmt.Sprintf("want error %s, got success", class)
	}
	if !pattern.MatchString(err.Error()) {
		return fmt.Sprintf("want error %s, got %q", class, err)
	}

	return ""
}

// leanStepOutcome is the Go side of one step vector, rendered in the Lean
// form so the replay and the differential oracle compare the same text.
type leanStepOutcome struct {
	applyErr     error
	applyChanged bool
	applyNext    string
	stepErr      error
	stepNext     string
	action       string
	persist      bool
}

// runStep evaluates applyEvent and ProcessEvent for one abstract transition.
func (f *leanFixture) runStep(t testing.TB, pre leanSnap,
	eventText string) leanStepOutcome {

	t.Helper()

	snapshot := f.snapshot(pre)
	event, err := f.event(pre, eventText)
	require.NoError(t, err)

	var out leanStepOutcome
	next := snapshot.Clone()
	out.applyChanged, out.applyErr = applyEvent(&next, event)
	if out.applyErr == nil {
		out.applyNext = f.abstract(next)
	}

	state := &channelState{snapshot: snapshot.Clone()}
	transition, err := state.ProcessEvent(
		t.Context(), event, &Environment{
			ChannelID: f.terms.ID,
		},
	)
	out.stepErr = err
	if err != nil {
		return out
	}
	nextState, ok := transition.NextState.(State)
	require.True(t, ok)
	stepped := nextState.Snapshot()
	out.stepNext = f.abstract(stepped)
	out.action = leanActionName(emittedActions(transition))
	out.persist = !snapshotsEqual(snapshot, stepped)

	return out
}

// compareLeanStep returns every disagreement between a Go outcome and one
// Lean step vector.
func compareLeanStep(vector leanVector, out leanStepOutcome) []string {
	var diffs []string
	add := func(format string, args ...any) {
		diffs = append(diffs, fmt.Sprintf(format, args...))
	}

	if vector.Apply.Err != "" {
		if msg := checkLeanError(
			vector.Apply.Err, out.applyErr,
		); msg != "" {

			add("apply: %s", msg)
		}
	} else {
		switch {
		case out.applyErr != nil:
			add("apply: unexpected error %q", out.applyErr)

		case vector.Apply.Changed == nil ||
			*vector.Apply.Changed != out.applyChanged:

			add("apply: changed=%t", out.applyChanged)

		case vector.Apply.Next != out.applyNext:
			add(
				"apply: next %s, want %s", out.applyNext,
				vector.Apply.Next,
			)
		}
	}

	if vector.Step.Err != "" {
		if msg := checkLeanError(
			vector.Step.Err, out.stepErr,
		); msg != "" {

			add("step: %s", msg)
		}

		return diffs
	}
	if out.stepErr != nil {
		add("step: unexpected error %q", out.stepErr)

		return diffs
	}
	if vector.Step.Next != out.stepNext {
		add("step: next %s, want %s", out.stepNext, vector.Step.Next)
	}
	wantAction := ""
	if vector.Step.Action != nil {
		wantAction = *vector.Step.Action
	}
	if wantAction != out.action {
		add("step: action %q, want %q", out.action, wantAction)
	}
	if vector.Persist != out.persist {
		add(
			"coordinator: persist=%t, want %t", out.persist,
			vector.Persist,
		)
	}

	return diffs
}

// replayLeanPending compares PendingAction against one pending vector.
func (f *leanFixture) replayLeanPending(vector leanVector) []string {
	abs, err := parseLeanSnap(vector.Snap)
	if err != nil {
		return []string{err.Error()}
	}
	action, err := PendingAction(f.snapshot(abs))
	if vector.Result.Err != "" {
		if msg := checkLeanError(vector.Result.Err, err); msg != "" {
			return []string{"pending: " + msg}
		}

		return nil
	}
	if err != nil {
		return []string{
			fmt.Sprintf("pending: unexpected error %q", err),
		}
	}

	want := ""
	if vector.Result.Action != nil {
		want = *vector.Result.Action
	}
	var actions []Action
	if action != nil {
		actions = []Action{action}
	}
	if got := leanActionName(actions); got != want {
		return []string{fmt.Sprintf("pending: %q, want %q", got, want)}
	}

	return nil
}

// replayLeanPhase compares the persisted phase decoding of one code.
func (f *leanFixture) replayLeanPhase(vector leanVector) []string {
	phase := Phase(vector.Code)
	want := "unknown"
	if vector.Name != nil {
		want = *vector.Name
	}
	var diffs []string
	if phase.String() != want {
		diffs = append(
			diffs,
			fmt.Sprintf(
				"phase %d: name %q, want %q", vector.Code,
				phase.String(), want,
			),
		)
	}

	// Only the decoded range may pass the phase-range check; any other
	// rejection comes from facts the initial snapshot lacks.
	snapshot := Snapshot{Terms: f.terms.Clone(), Phase: phase}
	err := validateSnapshot(snapshot)
	unknown := err != nil && strings.HasPrefix(
		err.Error(),
		"unknown channel phase",
	)
	if unknown != (vector.Name == nil) {
		diffs = append(
			diffs, fmt.Sprintf("phase %d: validate %v",
				vector.Code, err),
		)
	}

	return diffs
}

// replayLeanAuth compares Service.authorizeEvent against one decision.
func (f *leanFixture) replayLeanAuth(t testing.TB, vector leanVector) []string {
	t.Helper()

	abs, err := parseLeanSnap(vector.Snap)
	require.NoError(t, err)
	coordinator, err := NewCoordinator(newMemoryStore())
	require.NoError(t, err)
	_, err = coordinator.store.Create(t.Context(), f.snapshot(abs))
	require.NoError(t, err)

	party := PartyClient
	if vector.Local == "hub" {
		party = PartyHub
	}
	service, err := NewService(party, coordinator, noOpHandlers())
	require.NoError(t, err)

	origin := eventOriginLocal
	if vector.Origin == "peer" {
		origin = eventOriginPeer
	}
	event, err := f.event(abs, vector.Event)
	require.NoError(t, err)

	err = service.authorizeEvent(t.Context(), f.terms.ID, event, origin)
	if (err == nil) != vector.Allow {
		return []string{fmt.Sprintf("auth: allow=%t, err=%v",
			vector.Allow, err)}
	}

	return nil
}

// readLeanVectors loads the checked-in Lean vectors.
func readLeanVectors(t testing.TB) []leanVector {
	t.Helper()

	file, err := os.Open(leanVectorsPath)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, file.Close())
	})

	var vectors []leanVector
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		var vector leanVector
		require.NoError(t, json.Unmarshal(scanner.Bytes(), &vector))
		vectors = append(vectors, vector)
	}
	require.NoError(t, scanner.Err())

	return vectors
}

// leanVectorID names a vector for the divergence list.
func leanVectorID(vector leanVector) string {
	switch vector.Kind {
	case "step":
		return "step " + vector.Pre + " " + vector.Event

	case "pending":
		return "pending " + vector.Snap

	case "phase":
		return fmt.Sprintf("phase %d", vector.Code)

	default:
		return fmt.Sprintf("auth %s %s %s %s", vector.Local,
			vector.Origin, vector.Snap, vector.Event)
	}
}

// TestArkChannelLeanVectors replays every vector emitted by the Lean model
// of the channel state machine through the production applyEvent,
// ProcessEvent, PendingAction, validateSnapshot, Phase decoding, and
// authorizeEvent. The set of disagreements must equal leanKnownDivergences
// exactly.
func TestArkChannelLeanVectors(t *testing.T) {
	t.Parallel()

	fixture := newLeanFixture(t)
	vectors := readLeanVectors(t)

	counts := make(map[string]int)
	divergences := make(map[string]string)
	for _, vector := range vectors {
		counts[vector.Kind]++

		var diffs []string
		switch vector.Kind {
		case "step":
			pre, err := parseLeanSnap(vector.Pre)
			require.NoError(t, err)
			diffs = compareLeanStep(
				vector, fixture.runStep(t, pre, vector.Event),
			)

		case "pending":
			diffs = fixture.replayLeanPending(vector)

		case "phase":
			diffs = fixture.replayLeanPhase(vector)

		case "auth":
			diffs = fixture.replayLeanAuth(t, vector)

		default:
			t.Fatalf("unknown Lean vector kind %q", vector.Kind)
		}
		if len(diffs) > 0 {
			divergences[leanVectorID(vector)] = strings.Join(
				diffs, "; ",
			)
		}
	}

	for _, kind := range []string{"step", "pending", "phase", "auth"} {
		require.Positive(t, counts[kind], "no %s vectors", kind)
	}

	var unexpected, vanished []string
	for id, diff := range divergences {
		if _, ok := leanKnownDivergences[id]; !ok {
			unexpected = append(unexpected, id+": "+diff)
		}
	}
	for id := range leanKnownDivergences {
		if _, ok := divergences[id]; !ok {
			vanished = append(vanished, id)
		}
	}
	sort.Strings(unexpected)
	sort.Strings(vanished)
	require.Empty(t, unexpected, "new divergences from the Lean model")
	require.Empty(t, vanished, "known divergences no longer reproduce")
}
