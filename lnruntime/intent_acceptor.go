package lnruntime

import (
	"bytes"
	"context"
	"fmt"

	"github.com/btcsuite/btclog/v2"
	"github.com/lightninglabs/wavelength/arkchannel"
	"github.com/lightningnetwork/lnd/chanacceptor"
	"github.com/lightningnetwork/lnd/lnwallet"
	"github.com/lightningnetwork/lnd/lnwire"
)

// ChannelIntentSource resolves the durable Ark intent named by lnd's pending
// channel ID.
type ChannelIntentSource interface {
	FindByPendingChannelID(context.Context,
		[32]byte) (arkchannel.Record, error)
}

type channelAcceptResponse = chanacceptor.ChannelAcceptResponse

// IntentAcceptor admits only inbound lnd funding messages authorized by a
// source-bound Ark channel intent.
type IntentAcceptor struct {
	localParty arkchannel.Party
	intents    ChannelIntentSource

	// log reports policy rejections. It is never nil.
	log btclog.Logger
}

// SetLogger directs the acceptor's rejection logs to log. A nil logger
// restores the silent default.
func (a *IntentAcceptor) SetLogger(log btclog.Logger) {
	if log == nil {
		log = btclog.Disabled
	}
	a.log = log
}

// NewIntentAcceptor constructs an intent-backed native lnd channel acceptor.
func NewIntentAcceptor(localParty arkchannel.Party,
	intents ChannelIntentSource) (*IntentAcceptor, error) {

	if localParty != arkchannel.PartyClient &&
		localParty != arkchannel.PartyHub {
		return nil, fmt.Errorf("local channel party is required")
	}
	if intents == nil {
		return nil, fmt.Errorf("channel intent source is required")
	}

	return &IntentAcceptor{
		localParty: localParty,
		intents:    intents,
		log:        btclog.Disabled,
	}, nil
}

// Accept validates an incoming single-funder channel against the durable Ark
// intent before lnd allocates any responder state.
func (a *IntentAcceptor) Accept(
	req *chanacceptor.ChannelAcceptRequest) *channelAcceptResponse {

	terms, err := a.terms(req)
	if err != nil {
		// lnd reports every acceptor rejection to the remote peer as an
		// internal error, so this is the only place the reason is
		// visible. A rejection is a policy decision, not an alert.
		a.logRejection(req, err)

		return chanacceptor.NewChannelAcceptResponse(
			false, err, nil, 0, 0, 0, 0, 0, 0, false,
		)
	}
	reserve := defaultRemoteReserve(
		terms.Capacity, lnwallet.DustLimitUnknownWitness(),
	)

	return chanacceptor.NewChannelAcceptResponse(
		true, nil, nil, nativeChannelCSVDelay, nativeChannelMaxHTLCs, 1,
		reserve, defaultRemoteMaxValue(terms.Capacity),
		nativeChannelMinHTLC, false,
	)
}

// logRejection records why an inbound open_channel was refused, keyed by the
// pending channel ID and the remote key so it can be matched to the opener.
func (a *IntentAcceptor) logRejection(req *chanacceptor.ChannelAcceptRequest,
	err error) {

	var (
		pendingID [32]byte
		remote    []byte
	)
	if req != nil && req.OpenChanMsg != nil {
		pendingID = req.OpenChanMsg.PendingChannelID
	}
	if req != nil && req.Node != nil {
		remote = req.Node.SerializeCompressed()
	}
	a.log.InfoS(context.Background(), "Rejected inbound Ark channel open",
		btclog.Hex("pending_channel_id", pendingID[:]),
		btclog.Hex("remote_key", remote),
		btclog.Fmt("local_party", "%v", a.localParty),
		btclog.Fmt("reason", "%v", err),
	)
}

// ValidateOpenRequest checks locally initiated funding against the same
// durable, globally unambiguous intent used for inbound acceptance. Call it
// before lnd allocates a wallet reservation, not after sending open_channel.
func (a *IntentAcceptor) ValidateOpenRequest(ctx context.Context,
	req FundingOpenRequest) error {

	if req.Peer == nil {
		return fmt.Errorf("funding peer is required")
	}
	record, err := a.intents.FindByPendingChannelID(
		ctx, req.PendingChannelID,
	)
	if err != nil {
		return err
	}
	snapshot := record.Snapshot
	terms := snapshot.Terms
	if err := terms.Validate(); err != nil {
		return err
	}
	if snapshot.Source == nil || snapshot.Backing != nil ||
		record.AuthorizedBackingTxID != nil ||
		snapshot.Phase != arkchannel.PhaseNegotiating {
		return fmt.Errorf("channel intent cannot start native funding")
	}
	if a.localParty != arkchannel.PartyClient ||
		req.Peer.PubKey() != terms.HubNodeKey ||
		req.Capacity != terms.Capacity ||
		req.PushAmount != terms.InitialPushAmount() {
		return fmt.Errorf("funding request does not match channel " +
			"intent")
	}

	return nil
}

// terms validates an inbound request and returns its durable channel terms.
func (a *IntentAcceptor) terms(req *chanacceptor.ChannelAcceptRequest) (
	arkchannel.Terms, error) {

	if req == nil || req.Node == nil || req.OpenChanMsg == nil {
		return arkchannel.Terms{}, fmt.Errorf("complete channel " +
			"request is required")
	}
	open := req.OpenChanMsg
	record, err := a.intents.FindByPendingChannelID(
		context.Background(), open.PendingChannelID,
	)
	if err != nil {
		return arkchannel.Terms{}, fmt.Errorf("find channel intent: %w",
			err)
	}
	snapshot := record.Snapshot
	if snapshot.Source == nil {
		return arkchannel.Terms{}, fmt.Errorf("channel intent has no " +
			"bound VTXO")
	}
	if snapshot.Phase != arkchannel.PhaseNegotiating ||
		snapshot.Backing != nil || record.AuthorizedBackingTxID != nil {
		return arkchannel.Terms{}, fmt.Errorf("channel intent phase "+
			"%s cannot accept funding", snapshot.Phase)
	}
	terms := snapshot.Terms
	if err := terms.Validate(); err != nil {
		return arkchannel.Terms{}, err
	}
	if a.localParty != arkchannel.PartyHub {
		return arkchannel.Terms{}, fmt.Errorf("local opener must " +
			"initiate the channel")
	}

	nodeKey := req.Node.SerializeCompressed()
	if !bytes.Equal(nodeKey, terms.ClientNodeKey[:]) {
		return arkchannel.Terms{}, fmt.Errorf("channel initiator " +
			"does not match intent")
	}
	if open.FundingAmount != terms.Capacity {
		return arkchannel.Terms{}, fmt.Errorf("channel capacity %d "+
			"does not match intent %d", open.FundingAmount,
			terms.Capacity)
	}
	expectedPush := lnwire.NewMSatFromSatoshis(terms.InitialPushAmount())
	if open.PushAmount != expectedPush {
		return arkchannel.Terms{}, fmt.Errorf("channel push amount %d "+
			"does not match intent %d", open.PushAmount,
			expectedPush)
	}
	if open.ChannelFlags&lnwire.FFAnnounceChannel != 0 {
		return arkchannel.Terms{}, fmt.Errorf("Ark channel must be " +
			"private")
	}
	if !isNativeChannelType(open.ChannelType) {
		return arkchannel.Terms{}, fmt.Errorf("Ark channel requires " +
			"the static-remote-key anchor commitment type")
	}
	expectedDust := lnwallet.DustLimitUnknownWitness()
	if open.DustLimit != expectedDust {
		return arkchannel.Terms{}, fmt.Errorf("channel dust limit %d "+
			"does not match required %d", open.DustLimit,
			expectedDust)
	}
	if open.CsvDelay != nativeChannelCSVDelay {
		return arkchannel.Terms{}, fmt.Errorf("channel CSV delay %d "+
			"does not match required %d", open.CsvDelay,
			nativeChannelCSVDelay)
	}
	expectedReserve := defaultRemoteReserve(terms.Capacity, expectedDust)
	if open.ChannelReserve != expectedReserve {
		return arkchannel.Terms{}, fmt.Errorf("channel reserve %d "+
			"does not match required %d", open.ChannelReserve,
			expectedReserve)
	}
	expectedMaxValue := defaultRemoteMaxValue(terms.Capacity)
	if open.MaxValueInFlight != expectedMaxValue {
		return arkchannel.Terms{}, fmt.Errorf("channel in-flight "+
			"limit %d does not match required %d",
			open.MaxValueInFlight, expectedMaxValue)
	}
	if open.HtlcMinimum != nativeChannelMinHTLC {
		return arkchannel.Terms{}, fmt.Errorf("channel minimum HTLC "+
			"%d does not match required %d", open.HtlcMinimum,
			nativeChannelMinHTLC)
	}
	if open.MaxAcceptedHTLCs != nativeChannelMaxHTLCs {
		return arkchannel.Terms{}, fmt.Errorf("channel HTLC limit %d "+
			"does not match required %d", open.MaxAcceptedHTLCs,
			nativeChannelMaxHTLCs)
	}

	return terms, nil
}

var _ chanacceptor.ChannelAcceptor = (*IntentAcceptor)(nil)
