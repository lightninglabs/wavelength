package lnruntime

import (
	"context"
	"errors"
	"fmt"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/lightninglabs/wavelength/arkchannel"
	fn "github.com/lightningnetwork/lnd/fn/v2"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/lnwire"
	paymentsdb "github.com/lightningnetwork/lnd/payments/db"
	"github.com/lightningnetwork/lnd/record"
	"github.com/lightningnetwork/lnd/routing"
	"github.com/lightningnetwork/lnd/routing/route"
	"github.com/lightningnetwork/lnd/routing/shards"
)

// multipartPayment binds the complete plan to the authenticated peer before
// looking up any payment by hash in the shared control tower.
func (n *NativeNode) multipartPayment(records []arkchannel.Record,
	hash lntypes.Hash, amount btcutil.Amount, addr [32]byte,
	parts []arkchannel.PaymentPart) (privatePayment, error) {

	if hash == (lntypes.Hash{}) || addr == ([32]byte{}) ||
		len(records) != len(parts) {
		return privatePayment{}, fmt.Errorf("invalid multipart payment")
	}
	if err := arkchannel.ValidatePaymentParts(parts, amount); err != nil {
		return privatePayment{}, err
	}

	key := privatePayment{
		hash:   hash,
		addr:   addr,
		amount: lnwire.NewMSatFromSatoshis(amount),
		parts:  make(map[uint64]lnwire.MilliSatoshi, len(parts)),
	}
	for i, part := range parts {
		channel, err := n.privatePayment(records[i], hash, part.Amount)
		if err != nil {
			return privatePayment{}, err
		}
		if part.ChannelID != records[i].Snapshot.Terms.ID ||
			part.ReservedSCID != channel.scid {
			return privatePayment{}, fmt.Errorf("multipart " +
				"channel does not match preparation")
		}
		key.local, key.peer = channel.local, channel.peer
		key.parts[channel.scid] = channel.amount
	}

	return key, nil
}

// PayMultipartInvoice sends one private payment over the prepared client
// channels. Each channel contributes one HTLC to the same hold invoice.
// Replays attach to the native payment even after its links have closed.
func (n *NativeNode) PayMultipartInvoice(ctx context.Context,
	records []arkchannel.Record, hash lntypes.Hash, amount btcutil.Amount,
	addr [32]byte, parts []arkchannel.PaymentPart) (lntypes.Preimage,
	error) {

	if n.cfg.Party != arkchannel.PartyClient {
		return lntypes.Preimage{}, fmt.Errorf("client payment required")
	}
	key, err := n.multipartPayment(records, hash, amount, addr, parts)
	if err != nil {
		return lntypes.Preimage{}, err
	}
	preimage, found, err := n.existingPaymentResult(ctx, key)
	if err != nil || found {
		return preimage, err
	}

	// Complete admission on every link before exposing any shard. A
	// concurrent spend can still race us, so lnd owns actual admission.
	for i := range records {
		if err := n.WaitChannelActive(ctx, records[i]); err != nil {
			return lntypes.Preimage{}, err
		}
		scid := parts[i].ReservedSCID
		link, err := n.runtime.GetLink(
			lnwire.NewShortChanIDFromInt(scid),
		)
		if err != nil {
			return lntypes.Preimage{}, err
		}
		if err := link.MayAddOutgoingHtlc(key.parts[scid]); err != nil {
			return lntypes.Preimage{}, err
		}
	}

	_, height, err := n.cfg.Chain.GetBestBlock()
	if err != nil {
		return lntypes.Preimage{}, fmt.Errorf("read payment height: %w",
			err)
	}
	if height < 0 {
		return lntypes.Preimage{}, fmt.Errorf("invalid payment height")
	}
	session, err := key.multipartSession(records, uint32(height))
	if err != nil {
		return lntypes.Preimage{}, err
	}
	err = n.runtime.Payments().startMultipart(ctx, key, session)
	if err != nil {
		return lntypes.Preimage{}, err
	}

	preimage, found, err = n.existingPaymentResult(ctx, key)
	if err == nil && !found {
		return lntypes.Preimage{}, fmt.Errorf("missing native payment")
	}

	return preimage, err
}

// multipartSession supplies one fixed route per channel. Embedding the empty
// recovery session preserves lnd's terminal no-route result on exhaustion.
type multipartSession struct {
	routing.PaymentSession
	routes    []*route.Route
	remaining lnwire.MilliSatoshi
}

// multipartSession uses the longest recovery horizon for every shard, since
// the earliest expiring HTLC limits the lifetime of the entire hold.
func (p privatePayment) multipartSession(records []arkchannel.Record,
	height uint32) (*multipartSession, error) {

	var expiry uint32
	for i := range records {
		lockTime, err := arkChannelPaymentLockTime(
			height, records[i].Snapshot.Terms.VTXO, 0,
			arkchannel.PartyClient,
		)
		if err != nil {
			return nil, err
		}
		expiry = max(expiry, lockTime)
	}

	session := &multipartSession{
		PaymentSession: (fixedRouteSessionSource{}).
			NewPaymentSessionEmpty(),
		remaining: p.amount,
	}
	for i := range records {
		scid := records[i].Snapshot.Terms.ReservedSCID
		amt := p.parts[scid]
		session.routes = append(session.routes, &route.Route{
			TotalTimeLock: expiry,
			TotalAmount:   amt,
			SourcePubKey:  p.local,
			Hops: []*route.Hop{{
				PubKeyBytes:      p.peer,
				ChannelID:        scid,
				OutgoingTimeLock: expiry,
				AmtToForward:     amt,
				MPP: record.NewMPP(
					p.amount, p.addr,
				),
			}},
		})
	}

	return session, nil
}

// RequestRoute consumes each prepared channel at most once. A changed
// remaining amount means an earlier shard failed, invalidating the split.
func (s *multipartSession) RequestRoute(maxAmt, feeLimit lnwire.MilliSatoshi,
	activeShards, height uint32, custom lnwire.CustomRecords) (*route.Route,
	error) {

	if len(s.routes) == 0 || maxAmt != s.remaining {
		return s.PaymentSession.RequestRoute(
			maxAmt, feeLimit, activeShards, height, custom,
		)
	}
	next := s.routes[0]
	s.routes = s.routes[1:]
	s.remaining -= next.TotalAmount

	return next, nil
}

// startMultipart hands lnd one payment lifecycle and a finite set of routes.
// Serialize initialization with shutdown and concurrent calls for this hash.
// The tower permits restarting failed payments, so check again under the lock.
func (p *FixedRoutePayments) startMultipart(ctx context.Context,
	key privatePayment, session *multipartSession) error {

	p.mu.Lock()
	defer p.mu.Unlock()

	if !p.started || p.stopped {
		return fmt.Errorf("fixed-route payments unavailable")
	}
	_, err := p.control.FetchPayment(ctx, key.hash)
	if !errors.Is(err, paymentsdb.ErrPaymentNotInitiated) {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	payment := &routing.LightningPayment{
		Target:      key.peer,
		Amount:      key.amount,
		PaymentAddr: fn.Some(key.addr),
		MaxParts:    uint32(len(key.parts)),
	}
	if err := payment.SetPaymentHash(key.hash); err != nil {
		return err
	}
	info := &paymentsdb.PaymentCreationInfo{
		PaymentIdentifier: key.hash,
		Value:             key.amount,
		CreationTime:      p.clock.Now(),
	}
	if err := p.control.InitPayment(ctx, key.hash, info); err != nil {
		return err
	}

	// The router joins its collectors on shutdown. Cancellation can
	// prevent new attempts but must not drop results of existing ones.
	p.router.SendPaymentAsync(
		ctx, payment, session,
		shards.NewSimpleShardTracker(key.hash, nil),
	)

	return nil
}
