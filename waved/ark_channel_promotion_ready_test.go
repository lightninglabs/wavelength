package waved

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"

	"github.com/lightninglabs/wavelength/arkchannel"
	"github.com/lightninglabs/wavelength/channelruntime"
	"github.com/lightninglabs/wavelength/lnruntime"
	"github.com/stretchr/testify/require"
)

type promotionLookupStore struct {
	arkchannel.Store
	record arkchannel.Record
}

func (s *promotionLookupStore) Get(ctx context.Context, id arkchannel.ID) (
	arkchannel.Record, error) {

	if id != s.record.Snapshot.Terms.ID {
		return arkchannel.Record{}, arkchannel.ErrNotFound
	}

	return s.record, ctx.Err()
}

type promotionStatusPeer struct {
	lnruntime.ProcessFundingPeer

	t       *testing.T
	id      arkchannel.ID
	terms   arkchannel.Terms
	phase   arkchannel.Phase
	reads   int
	readErr error
	onRead  func() error
}

func (p *promotionStatusPeer) GetChannelState(ctx context.Context,
	id arkchannel.ID) (lnruntime.PeerChannelState, error) {

	require.Equal(p.t, p.id, id)
	p.reads++
	if p.readErr != nil {
		return lnruntime.PeerChannelState{}, p.readErr
	}
	if p.onRead != nil {
		if err := p.onRead(); err != nil {
			return lnruntime.PeerChannelState{}, err
		}
	}

	return lnruntime.PeerChannelState{
		Snapshot: arkchannel.Snapshot{
			Terms: p.terms,
			Phase: p.phase,
		},
	}, ctx.Err()
}

// TestPromotionWaitsForHubActivation exercises explicit promotion replay
// without a funding peer, payment bridge or writable store.
func TestPromotionWaitsForHubActivation(t *testing.T) {
	t.Parallel()
	synctest.Test(t, testPromotionWaitsForHubActivation)
}

func testPromotionWaitsForHubActivation(t *testing.T) {
	epCfg := channelruntime.EndpointConfig{
		IdentityKey: testKeyDescriptor(t, 1),
	}
	keys := channelruntime.Keys{
		Ark:     testKeyDescriptor(t, 2),
		Backing: testKeyDescriptor(t, 3),
		Funder:  testKeyDescriptor(t, 4),
	}
	c := &ClientArkChannelController{
		Endpoint: channelruntime.NewStubEndpoint(
			arkchannel.PartyClient, epCfg, keys, nil, nil,
			&lnruntime.NativeNode{},
		),
	}
	const key = "replay"
	id, pending, scid := c.promotionIdentifiers(key)
	info := fundingPeerFromTerms(testPrePONRTerms(t))
	terms, err := c.newClientFundedTerms(id, pending, scid, 200_000, info)
	require.NoError(t, err)
	c.clientPeer.nodeKey = terms.HubNodeKey
	store := &promotionLookupStore{record: arkchannel.Record{
		Snapshot: arkchannel.Snapshot{
			Phase: arkchannel.PhaseActive, Terms: terms,
			Source:  &arkchannel.VTXOBinding{},
			Backing: &arkchannel.Backing{},
		},
	}}
	store.record.Snapshot.Backing.ChannelPoint.Index = 17
	coord, err := arkchannel.NewCoordinator(store)
	require.NoError(t, err)
	service, err := arkchannel.NewService(
		arkchannel.PartyClient, coord, arkchannel.ActionHandlers{
			Execute: func(_ context.Context, _ arkchannel.ID,
				action arkchannel.Action) error {

				t.Fatalf("unexpected channel action on "+
					"replay: %T", action)

				return nil
			},
		},
	)
	require.NoError(t, err)
	c.Endpoint = channelruntime.NewStubEndpoint(
		arkchannel.PartyClient, epCfg, keys, coord, service,
		&lnruntime.NativeNode{},
	)
	p := &promotionStatusPeer{
		t: t, id: id, terms: terms, phase: arkchannel.PhaseActivating,
	}
	c.remote = p
	promote := func(ctx context.Context) (arkchannel.Record, error) {
		return c.PromoteVTXO(ctx, terms.Capacity, key)
	}

	offline := errors.New("peer unavailable")
	p.readErr = offline
	record, err := promote(t.Context())
	require.ErrorIs(t, err, offline)
	require.Zero(t, record)

	p.readErr = nil
	ctx, cancel := context.WithCancel(t.Context())
	p.onRead = func() error {
		cancel()

		return nil
	}
	_, err = promote(ctx)
	require.ErrorIs(t, err, context.Canceled)

	before := p.reads
	p.onRead = func() error {
		if p.reads >= before+2 {
			p.phase = arkchannel.PhaseActive
		}

		return nil
	}
	record, err = promote(t.Context())
	require.NoError(t, err)
	require.Equal(t, store.record, record)
	require.Equal(t, before+2, p.reads)

	// The hub can persist activation even if its reply is lost.
	p.phase = arkchannel.PhaseActivating
	p.onRead = func() error {
		p.phase = arkchannel.PhaseActive

		return offline
	}
	_, err = promote(t.Context())
	require.ErrorIs(t, err, offline)
	p.onRead = nil
	before = p.reads
	record, err = promote(t.Context())
	require.NoError(t, err)
	require.Equal(t, store.record, record)
	require.Equal(t, before+1, p.reads)
}
