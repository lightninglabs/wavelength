package arkchannel

import (
	"testing"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/stretchr/testify/require"
)

// TestPaymentBridgeParts protects the complete plan through state changes
// and verifies that the address and each channel are immutable quote terms.
func TestPaymentBridgeParts(t *testing.T) {
	t.Parallel()
	s, _ := testPaymentBridgeSnapshot(t, PaymentOutgoing)
	s.Parts = []PaymentPart{
		{
			ChannelID:    s.ChannelID,
			ReservedSCID: s.ReservedSCID,
			Amount:       1_100,
		},
		{
			ChannelID: ID{
				2,
			},
			ReservedSCID: 43,
			Amount:       1_000,
		},
	}
	s.PaymentAddr = [32]byte{123}
	state, err := NewPaymentBridgeState(s)
	require.NoError(t, err)
	state = applyPaymentEvent(t, state, &PaymentSourcePrepared{})
	terms := state.Snapshot()
	require.True(t, SamePaymentBridgeTerms(s, terms))

	terms.Parts[0].Amount--
	terms.Parts[1].Amount++
	require.NoError(t, terms.Validate())
	require.False(t, SamePaymentBridgeTerms(s, terms))
	require.True(t, SamePaymentBridgeTerms(s, state.Snapshot()))
	terms = state.Snapshot()
	terms.PaymentAddr[0]++
	require.False(t, SamePaymentBridgeTerms(s, terms))

	for _, mutate := range []func(*PaymentBridgeSnapshot){
		func(p *PaymentBridgeSnapshot) {
			p.PaymentAddr = [32]byte{}
		},
		func(p *PaymentBridgeSnapshot) {
			p.Parts = nil
		},
		func(p *PaymentBridgeSnapshot) {
			p.Parts = p.Parts[:1]
		},
		func(p *PaymentBridgeSnapshot) {
			p.ChannelID = ID{
				3,
			}
		},
		func(p *PaymentBridgeSnapshot) {
			p.ReservedSCID++
		},
		func(p *PaymentBridgeSnapshot) {
			p.Parts[1].ChannelID = ID{}
		},
		func(p *PaymentBridgeSnapshot) {
			p.Parts[1].ChannelID = p.ChannelID
		},
		func(p *PaymentBridgeSnapshot) {
			p.Parts[1].ReservedSCID = p.ReservedSCID
		},
		func(p *PaymentBridgeSnapshot) {
			p.Parts[1].Amount++
		},
		func(p *PaymentBridgeSnapshot) {
			p.Parts[1].Amount--
		},
		func(p *PaymentBridgeSnapshot) {
			p.Parts[1].Amount = -1
		},
		func(p *PaymentBridgeSnapshot) {
			p.Parts[1].Amount = btcutil.MaxSatoshi + 1
		},
	} {
		bad := state.Snapshot()
		mutate(&bad)
		require.Error(t, bad.Validate())
	}

	incoming, _ := testPaymentBridgeSnapshot(t, PaymentIncoming)
	incoming.PaymentAddr, incoming.Parts = s.PaymentAddr, s.Parts
	_, err = NewPaymentBridgeState(incoming)
	require.ErrorContains(t, err, "multipart hold terms")
}
