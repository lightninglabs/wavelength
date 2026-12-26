package lnruntime

import (
	"testing"

	"github.com/lightninglabs/wavelength/arkchannel"
	"github.com/lightninglabs/wavelength/rpc/arkchannelrpc"
	"github.com/stretchr/testify/require"
)

// TestDecodePaymentSplit exercises the peer boundary before any private
// HTLC can be offered for an incomplete or inconsistent response.
func TestDecodePaymentSplit(t *testing.T) {
	t.Parallel()
	parts := []arkchannel.PaymentPart{
		{
			ChannelID: arkchannel.ID{
				1,
			},
			ReservedSCID: 10,
			Amount:       1234,
		},
		{
			ChannelID: arkchannel.ID{
				2,
			},
			ReservedSCID: 20,
			Amount:       345,
		},
	}
	addr := [32]byte{123}
	prep := OutgoingPaymentPreparation{
		PrivateAmount: 1579,
		ChannelID:     parts[0].ChannelID,
		ReservedSCID:  parts[0].ReservedSCID,
	}
	response := &arkchannelrpc.PreparePaymentResponse{}
	require.NoError(t, prep.decodePaymentSplit(response))
	require.Empty(t, prep.Parts)
	response.Parts = PaymentPartsToRPC(parts)
	require.Error(t, prep.decodePaymentSplit(response))
	response.PaymentAddr = make([]byte, 32)
	require.Error(t, prep.decodePaymentSplit(response))
	response.PaymentAddr = addr[:]
	require.NoError(t, prep.decodePaymentSplit(response))
	require.Equal(t, parts, prep.Parts)
	require.Equal(t, addr, prep.PaymentAddr)

	prep.ChannelID = parts[1].ChannelID
	require.Error(t, prep.decodePaymentSplit(response))
	response.Parts[0].AmountSat++
	require.ErrorContains(t, prep.decodePaymentSplit(response), "exceed")
	response.Parts[0].ChannelId = nil
	require.ErrorContains(t, prep.decodePaymentSplit(response), "32 bytes")

	_, err := PaymentPartsFromRPC(
		make(
			[]*arkchannelrpc.PaymentPart,
			arkchannel.MaxPaymentParts+1,
		),
	)
	require.ErrorContains(t, err, "too many")
	empty, err := PaymentPartsFromRPC(nil)
	require.NoError(t, err)
	require.NotNil(t, empty, "empty offers must stay distinct from legacy")
}
