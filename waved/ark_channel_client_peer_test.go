package waved

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/psbt/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightninglabs/wavelength/arkchannel"
	"github.com/lightninglabs/wavelength/arkchannel/oorbridge"
	"github.com/lightninglabs/wavelength/arkchannel/unrollbridge"
	"github.com/lightninglabs/wavelength/chainbackends"
	"github.com/lightninglabs/wavelength/chainfees"
	"github.com/lightninglabs/wavelength/channelruntime"
	"github.com/lightninglabs/wavelength/lib/types"
	"github.com/lightninglabs/wavelength/lnruntime"
	"github.com/lightningnetwork/lnd/input"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/lightningnetwork/lnd/lnwallet/chainfee"
	"github.com/stretchr/testify/require"
)

type startupFundingPeer struct {
	lnruntime.ProcessFundingPeer
	info    lnruntime.FundingPeerInfo
	err     error
	lookups atomic.Int32
}

// GetPeerInfo counts authenticated policy reads independently from replay.
func (p *startupFundingPeer) GetPeerInfo(context.Context) (
	lnruntime.FundingPeerInfo, error) {

	p.lookups.Add(1)

	return p.info, p.err
}

// BindPreparedOOR leaves one outstanding preparation waiting for the peer.
func (*startupFundingPeer) BindPreparedOOR(ctx context.Context, _ arkchannel.ID,
	_ arkchannel.VTXOBinding) (arkchannel.Record, error) {

	<-ctx.Done()

	return arkchannel.Record{}, ctx.Err()
}

// TestClientStartupPeer pins recovery to the local wallet and one hub. Only
// an empty (not unreadable or inconsistent) inventory permits first use.
func TestClientStartupPeer(t *testing.T) {
	t.Parallel()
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
			arkchannel.PartyClient, epCfg, keys, nil, nil, nil,
		),
	}
	first := testPrePONRTerms(t)
	info := fundingPeerFromTerms(first)
	first, err := c.newClientFundedTerms(
		first.ID, first.PendingChannelID, first.ReservedSCID,
		first.Capacity, info,
	)
	require.NoError(t, err)
	second := first
	second.ID[0]++
	second.VTXO.FunderDelay++
	foreign := first
	foreign.ClientNodeKey = testPrePONRTerms(t).ClientNodeKey
	otherHub := first
	otherHub.HubNodeKey = testPrePONRTerms(t).HubNodeKey
	unavailable := errors.New("peer unavailable")
	for _, tc := range []struct {
		name              string
		rows              []arkchannel.Terms
		storeErr, peerErr error
		calls             int32
		delta             uint32
		wantErr           string
	}{
		{
			name:  "first use",
			calls: 1,
			delta: info.FunderDelay,
		},
		{
			name:    "offline first use",
			calls:   1,
			peerErr: unavailable,
			wantErr: "peer unavailable",
		},
		{
			name: "offline recovery",
			rows: []arkchannel.Terms{
				second,
				first,
			},
			peerErr: unavailable,
			delta:   second.VTXO.FunderDelay,
		},
		{
			name:     "inventory unavailable",
			storeErr: errors.New("store unavailable"),
			wantErr:  "store unavailable",
		},
		{
			name: "different wallet",
			rows: []arkchannel.Terms{
				foreign,
			},
			wantErr: "local wallet",
		},
		{
			name: "different hubs",
			rows: []arkchannel.Terms{
				first,
				otherHub,
			},
			wantErr: "different hub",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inventory := arkChannelResumeInventory{err: tc.storeErr}
			for _, terms := range tc.rows {
				inventory.records = append(
					inventory.records, arkchannel.Record{
						Snapshot: arkchannel.Snapshot{
							Terms: terms,
						},
					},
				)
			}
			remote := &startupFundingPeer{
				info: info,
				err:  tc.peerErr,
			}
			coord, err := arkchannel.NewCoordinator(inventory)
			require.NoError(t, err)
			c.remote = remote
			c.Endpoint = channelruntime.NewStubEndpoint(
				arkchannel.PartyClient, epCfg, keys, coord, nil,
				nil,
			)
			peer, err := c.clientStartupPeer(t.Context())
			require.Equal(t, tc.calls, remote.lookups.Load())
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)

				return
			}
			require.NoError(t, err)
			require.Equal(t, info.HubNodeKey, peer.nodeKey)
			require.Equal(t, tc.delta, peer.materializationDelta)
			if len(tc.rows) == 0 {
				// A fresh process must not reuse its startup
				// policy for a later promotion after the hub
				// rotates keys.
				raw, coordinator := testArkChannelResumeStore(
					t, t.TempDir(),
				)
				t.Cleanup(
					func() {
						require.NoError(t, raw.Close())
					},
				)
				c.Endpoint = channelruntime.NewStubEndpoint(
					arkchannel.PartyClient, epCfg, keys,
					coordinator, nil, nil,
				)
				c.clientPeer = peer
				for _, key := range []string{
					"first",
					"second",
				} {
					vtxo := testPrePONRTerms(t).VTXO
					remote.info.HubArkKey = vtxo.HubArkKey
					actual, old, err := c.newPromotionTerms(
						t.Context(), first.Capacity,
						key,
					)
					require.NoError(t, err)
					require.Nil(t, old)
					require.Equal(
						t, remote.info,
						fundingPeerFromTerms(actual),
					)
				}
				require.EqualValues(t, 3, remote.lookups.Load())

				return
			}
			_, err = peer.promotionPolicy(t.Context(), remote)
			require.ErrorIs(t, err, unavailable)
			remote.err = nil
			_, err = peer.promotionPolicy(t.Context(), remote)
			require.ErrorContains(
				t, err, "running channel endpoint",
			)
			remote.info.FunderDelay = tc.delta
			actual, err := peer.promotionPolicy(t.Context(), remote)
			require.NoError(t, err)
			require.Equal(t, remote.info, actual)
		})
	}
}

type startupRecovery struct {
	channelruntime.RecoveryController
	watches chan []arkchannel.Record
	checked chan arkchannel.ID
}

// RestoreWatches records the inventory handed to recovery after node start.
func (r *startupRecovery) RestoreWatches(_ context.Context,
	rows []arkchannel.Record) error {

	r.watches <- rows

	return nil
}

// Stop leaves the fixture owned by its test.
func (*startupRecovery) Stop() {}

// SourceExpiring records the guard's startup check without forcing a close.
func (r *startupRecovery) SourceExpiring(ctx context.Context,
	terms arkchannel.Terms, _ arkchannel.VTXOBinding, _ int32) (bool,
	error) {

	select {
	case r.checked <- terms.ID:
	case <-ctx.Done():
		return false, ctx.Err()
	}

	return false, nil
}

type startupSender struct{}

// SendPeerEvent leaves the remote link unavailable.
func (startupSender) SendPeerEvent(context.Context, lnruntime.PeerEvent) error {
	return errors.New("peer unavailable")
}

// TestClientStartsNativeRecoveryOffline runs local LND and both maintenance
// workers from reopened SQL state. The unfinished promotion cannot complete
// its peer binding, and no new RPC or inbound peer message triggers startup.
func TestClientStartsNativeRecoveryOffline(t *testing.T) {
	wallet := newFundedLwWallet(t)
	dir := t.TempDir()
	raw, coordinator := testArkChannelResumeStore(t, dir)
	identity, err := wallet.DeriveKey(t.Context(), keychain.KeyLocator{
		Family: keychain.KeyFamilyNodeKey,
	})
	require.NoError(t, err)
	epCfg := channelruntime.EndpointConfig{
		Wallet:         wallet,
		ChainBackend:   wallet.ChainBackend(),
		NetParams:      &chaincfg.RegressionNetParams,
		IdentityKey:    *identity,
		OORDestination: identity.PubKey,
		ChannelDataDir: t.TempDir(),
		OperatorTermsSource: func() *types.OperatorTerms {
			return nil
		},
		Materializer: &unrollbridge.Controller{},
	}.WithDefaults()
	epCfg.ChainNotifier, err = chainbackends.NewBackendChainNotifier(
		epCfg.ChainBackend,
	)
	require.NoError(t, err)
	epCfg.FeeEstimator, err = chainfees.NewBackendEstimator(
		epCfg.ChainBackend, chainfee.FeePerKwFloor,
	)
	require.NoError(t, err)
	keys, err := channelruntime.DeriveKeys(
		t.Context(), epCfg, arkchannel.PartyClient,
	)
	require.NoError(t, err)
	recovery := &startupRecovery{
		watches: make(chan []arkchannel.Record, 1),
		checked: make(chan arkchannel.ID, 1),
	}
	epCfg.Recovery = recovery
	oorCtrl := &oorbridge.Controller{}
	remote := &startupFundingPeer{err: errors.New("peer unavailable")}
	c := &ClientArkChannelController{
		Endpoint: channelruntime.NewStubEndpoint(
			arkchannel.PartyClient, epCfg, keys, coordinator, nil,
			nil,
		),
		cfg: ClientArkChannelControllerConfig{
			Endpoint:   epCfg,
			OOR:        oorCtrl,
			Peer:       &lnruntime.MailboxPeerClient{},
			PeerSender: startupSender{},
		},
		remote: remote, fundingPeer: &lnruntime.MailboxPeerClient{},
		prePONROOR: oorCtrl,
	}
	template := testPrePONRTerms(t)
	const pendingKey = "pending promotion"
	id, pending, scid := c.promotionIdentifiers(pendingKey)
	terms, err := c.newClientFundedTerms(
		id, pending, scid, template.Capacity,
		fundingPeerFromTerms(template),
	)
	require.NoError(t, err)
	_, err = coordinator.Request(t.Context(), terms)
	require.NoError(t, err)
	initial, _, err := coordinator.Apply(
		t.Context(), terms.ID, &arkchannel.BindVTXO{
			Binding: testPrePONRBinding(t, terms),
		},
	)
	require.NoError(t, err)
	clientKey, err := wallet.KeyRing().DerivePrivKey(keys.Backing)
	require.NoError(t, err)
	hubKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	copy(
		template.VTXO.HubChannelKey[:],
		hubKey.PubKey().SerializeCompressed(),
	)
	id, pending, scid = c.promotionIdentifiers("active promotion")
	activeTerms, err := c.newClientFundedTerms(
		id, pending, scid, template.Capacity,
		fundingPeerFromTerms(template),
	)
	require.NoError(t, err)
	active := persistClientActiveRecord(
		t, coordinator, activeTerms, clientKey, hubKey,
	)
	require.NoError(t, raw.Close())
	raw, coordinator = testArkChannelResumeStore(t, dir)
	t.Cleanup(func() { require.NoError(t, raw.Close()) })
	service, err := arkchannel.NewService(
		arkchannel.PartyClient, coordinator,
	)
	require.NoError(t, err)
	c.Endpoint = channelruntime.NewStubEndpoint(
		arkchannel.PartyClient, epCfg, keys, coordinator, service, nil,
	)
	c.InitLifecycle(t.Context())
	t.Cleanup(func() { require.NoError(t, c.Stop()) })
	c.Start()
	select {
	case rows := <-recovery.watches:
		require.ElementsMatch(
			t, []arkchannel.Record{initial, active}, rows,
		)

	case <-time.After(8 * time.Second):
		t.Fatal("local LND did not reach watch restoration")
	}
	select {
	case checked := <-recovery.checked:
		require.Equal(t, activeTerms.ID, checked)

	case <-time.After(3 * time.Second):
		t.Fatal("source expiry guard did not start")
	}
	require.NoError(t, c.ensureClientStarted(t.Context()))
	restored, record, err := c.newPromotionTerms(
		t.Context(), terms.Capacity, pendingKey,
	)
	require.NoError(t, err)
	require.Equal(t, terms, restored)
	require.Equal(t, initial, *record)
	_, _, err = c.newPromotionTerms(
		t.Context(), terms.Capacity+1, pendingKey,
	)
	require.ErrorContains(t, err, "different channel terms")
	require.Zero(t, remote.lookups.Load())
}

func persistClientActiveRecord(t *testing.T,
	coordinator *arkchannel.Coordinator, terms arkchannel.Terms,
	clientKey, hubKey *btcec.PrivateKey) arkchannel.Record {

	t.Helper()
	binding := testPrePONRBinding(t, terms)
	packet, err := psbt.New(nil, []*wire.TxOut{{
		Value: int64(terms.Capacity), PkScript: []byte{0x51, 0x20, 1},
	}}, 2, 0, nil)
	require.NoError(t, err)
	template, err := arkchannel.NewBackingTemplate(packet, terms, binding)
	require.NoError(t, err)
	sign := func(party arkchannel.Party,
		key *btcec.PrivateKey) input.Signature {

		keyDesc := keychain.KeyDescriptor{PubKey: key.PubKey()}
		desc, err := template.SignDescriptor(terms, party, keyDesc)
		require.NoError(t, err)
		sig, err := input.NewMockSigner([]*btcec.PrivateKey{key}, nil).
			SignOutputRaw(template.Packet().UnsignedTx, desc)
		require.NoError(t, err)

		return sig
	}
	backing, err := template.Complete(
		terms, binding, sign(arkchannel.PartyClient, clientKey),
		sign(arkchannel.PartyHub, hubKey),
	)
	require.NoError(t, err)
	_, err = coordinator.Request(t.Context(), terms)
	require.NoError(t, err)
	var record arkchannel.Record
	for _, event := range []arkchannel.Event{
		&arkchannel.BindVTXO{
			Binding: binding,
		},
		&arkchannel.BackingSigned{
			Backing: backing,
		},
		&arkchannel.FundingFinalized{
			Party: arkchannel.PartyClient,
		},
		&arkchannel.FundingFinalized{
			Party: arkchannel.PartyHub,
		},
		&arkchannel.OORFinalized{
			SessionID: binding.OORSessionID,
		},
		&arkchannel.RecoveryPackageInstalled{
			Party: arkchannel.PartyClient,
		},
		&arkchannel.RecoveryPackageInstalled{
			Party: arkchannel.PartyHub,
		},
		&arkchannel.ChannelActive{
			ChannelPointHash:  backing.ChannelPoint.Hash,
			ChannelPointIndex: backing.ChannelPoint.Index,
		},
	} {
		record, _, err = coordinator.Apply(t.Context(), terms.ID, event)
		require.NoError(t, err)
	}
	require.Equal(t, arkchannel.PhaseActive, record.Snapshot.Phase)

	return record
}
