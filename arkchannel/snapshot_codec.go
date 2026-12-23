package arkchannel

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightningnetwork/lnd/tlv"
)

// SnapshotCodecVersion is the canonical TLV layout version persisted in SQL.
const SnapshotCodecVersion uint32 = 1

const (
	// Flag bits packed into snapshotFlagsRecord.
	flagOORPreparationStarted uint64 = 1 << iota
	flagClientFinalized
	flagHubFinalized
	flagOORFinalized
	flagOORAborted
	flagClientRecoveryReady
	flagHubRecoveryReady
	flagBackingPublished
	flagOORUnresolved
)

const (
	// Top-level TLV record types for Snapshot persistence.
	snapTypeVersion          tlv.Type = 0
	snapTypePhase            tlv.Type = 2
	snapTypeFlags            tlv.Type = 4
	snapTypeChannelID        tlv.Type = 6
	snapTypeKind             tlv.Type = 8
	snapTypeFunder           tlv.Type = 10
	snapTypePendingChanID    tlv.Type = 12
	snapTypeReservedSCID     tlv.Type = 14
	snapTypeCapacity         tlv.Type = 16
	snapTypeClientNodeKey    tlv.Type = 18
	snapTypeHubNodeKey       tlv.Type = 20
	snapTypeClientArkKey     tlv.Type = 22
	snapTypeHubArkKey        tlv.Type = 24
	snapTypeArkOperatorKey   tlv.Type = 26
	snapTypeClientChannelKey tlv.Type = 28
	snapTypeHubChannelKey    tlv.Type = 30
	snapTypeFunderKey        tlv.Type = 32
	snapTypeChannelDelay     tlv.Type = 34
	snapTypeFunderDelay      tlv.Type = 36
	snapTypeMinExitDelay     tlv.Type = 38
	snapTypeSource           tlv.Type = 41
	snapTypeBacking          tlv.Type = 43
	snapTypeSourceConflict   tlv.Type = 45
	snapTypeCoopCloseRequest tlv.Type = 47
	snapTypeCoopClose        tlv.Type = 49
	snapTypeFailure          tlv.Type = 51
)

// EncodeSnapshot serializes one validated channel snapshot into a versioned
// canonical TLV blob. Derived fields (VTXO policy/pkScript and the canonical
// cooperative-close proposal) are reconstructed and verified on decode.
func EncodeSnapshot(s Snapshot) ([]byte, error) {
	if _, err := RestoreState(s); err != nil {
		return nil, err
	}

	version := SnapshotCodecVersion
	phase := uint8(s.Phase)
	flags := packSnapshotFlags(s)
	kind := uint8(s.Terms.Kind)
	funder := uint8(s.Terms.Funder)
	capacity := uint64(s.Terms.Capacity)

	records := []tlv.Record{
		tlv.MakePrimitiveRecord(snapTypeVersion, &version),
		tlv.MakePrimitiveRecord(snapTypePhase, &phase),
		tlv.MakePrimitiveRecord(snapTypeFlags, &flags),
		tlv.MakePrimitiveRecord(
			snapTypeChannelID, (*[32]byte)(&s.Terms.ID),
		),
		tlv.MakePrimitiveRecord(snapTypeKind, &kind),
		tlv.MakePrimitiveRecord(snapTypeFunder, &funder),
		tlv.MakePrimitiveRecord(
			snapTypePendingChanID, &s.Terms.PendingChannelID,
		),
		tlv.MakePrimitiveRecord(
			snapTypeReservedSCID, &s.Terms.ReservedSCID,
		),
		tlv.MakePrimitiveRecord(snapTypeCapacity, &capacity),
		tlv.MakePrimitiveRecord(
			snapTypeClientNodeKey, &s.Terms.ClientNodeKey,
		),
		tlv.MakePrimitiveRecord(
			snapTypeHubNodeKey, &s.Terms.HubNodeKey,
		),
		tlv.MakePrimitiveRecord(
			snapTypeClientArkKey, &s.Terms.VTXO.ClientArkKey,
		),
		tlv.MakePrimitiveRecord(
			snapTypeHubArkKey, &s.Terms.VTXO.HubArkKey,
		),
		tlv.MakePrimitiveRecord(
			snapTypeArkOperatorKey, &s.Terms.VTXO.ArkOperatorKey,
		),
		tlv.MakePrimitiveRecord(
			snapTypeClientChannelKey,
			&s.Terms.VTXO.ClientChannelKey,
		),
		tlv.MakePrimitiveRecord(
			snapTypeHubChannelKey, &s.Terms.VTXO.HubChannelKey,
		),
		tlv.MakePrimitiveRecord(
			snapTypeFunderKey, &s.Terms.VTXO.FunderKey,
		),
		tlv.MakePrimitiveRecord(
			snapTypeChannelDelay, &s.Terms.VTXO.ChannelDelay,
		),
		tlv.MakePrimitiveRecord(
			snapTypeFunderDelay, &s.Terms.VTXO.FunderDelay,
		),
		tlv.MakePrimitiveRecord(
			snapTypeMinExitDelay, &s.Terms.VTXO.MinExitDelay,
		),
	}

	if s.Source != nil {
		raw, err := encodeVTXOBinding(*s.Source)
		if err != nil {
			return nil, err
		}
		records = append(
			records, tlv.MakePrimitiveRecord(
				snapTypeSource, &raw,
			),
		)
	}
	if s.Backing != nil {
		raw, err := encodeBacking(*s.Backing)
		if err != nil {
			return nil, err
		}
		records = append(
			records, tlv.MakePrimitiveRecord(
				snapTypeBacking, &raw,
			),
		)
	}
	if s.SourceConflict != nil {
		raw := encodeSourceConflict(*s.SourceConflict)
		records = append(
			records, tlv.MakePrimitiveRecord(
				snapTypeSourceConflict, &raw,
			),
		)
	}
	if s.CooperativeCloseRequest != nil {
		raw, err := encodeCoopCloseRequest(*s.CooperativeCloseRequest)
		if err != nil {
			return nil, err
		}
		records = append(
			records, tlv.MakePrimitiveRecord(
				snapTypeCoopCloseRequest, &raw,
			),
		)
	}
	if s.CooperativeClose != nil {
		raw, err := encodeCoopClose(*s.CooperativeClose)
		if err != nil {
			return nil, err
		}
		records = append(
			records, tlv.MakePrimitiveRecord(
				snapTypeCoopClose, &raw,
			),
		)
	}
	if s.Failure != "" {
		failure := []byte(s.Failure)
		records = append(
			records, tlv.MakePrimitiveRecord(
				snapTypeFailure, &failure,
			),
		)
	}

	stream, err := tlv.NewStream(records...)
	if err != nil {
		return nil, fmt.Errorf("build snapshot TLV stream: %w", err)
	}
	var buf bytes.Buffer
	if err := stream.Encode(&buf); err != nil {
		return nil, fmt.Errorf("encode snapshot TLV: %w", err)
	}

	return buf.Bytes(), nil
}

// DecodeSnapshot decodes and validates a versioned snapshot TLV blob.
func DecodeSnapshot(raw []byte) (Snapshot, error) {
	if len(raw) == 0 {
		return Snapshot{}, fmt.Errorf("snapshot blob is empty")
	}

	var (
		version  uint32
		phase    uint8
		flags    uint64
		kind     uint8
		funder   uint8
		capacity uint64
		terms    Terms

		sourceRaw   []byte
		backingRaw  []byte
		conflictRaw []byte
		closeReqRaw []byte
		closeRaw    []byte
		failureRaw  []byte
	)

	stream, err := tlv.NewStream(
		tlv.MakePrimitiveRecord(snapTypeVersion, &version),
		tlv.MakePrimitiveRecord(snapTypePhase, &phase),
		tlv.MakePrimitiveRecord(snapTypeFlags, &flags),
		tlv.MakePrimitiveRecord(
			snapTypeChannelID, (*[32]byte)(&terms.ID),
		),
		tlv.MakePrimitiveRecord(snapTypeKind, &kind),
		tlv.MakePrimitiveRecord(snapTypeFunder, &funder),
		tlv.MakePrimitiveRecord(
			snapTypePendingChanID, &terms.PendingChannelID,
		),
		tlv.MakePrimitiveRecord(
			snapTypeReservedSCID, &terms.ReservedSCID,
		),
		tlv.MakePrimitiveRecord(snapTypeCapacity, &capacity),
		tlv.MakePrimitiveRecord(
			snapTypeClientNodeKey, &terms.ClientNodeKey,
		),
		tlv.MakePrimitiveRecord(snapTypeHubNodeKey, &terms.HubNodeKey),
		tlv.MakePrimitiveRecord(
			snapTypeClientArkKey, &terms.VTXO.ClientArkKey,
		),
		tlv.MakePrimitiveRecord(
			snapTypeHubArkKey, &terms.VTXO.HubArkKey,
		),
		tlv.MakePrimitiveRecord(
			snapTypeArkOperatorKey, &terms.VTXO.ArkOperatorKey,
		),
		tlv.MakePrimitiveRecord(
			snapTypeClientChannelKey, &terms.VTXO.ClientChannelKey,
		),
		tlv.MakePrimitiveRecord(
			snapTypeHubChannelKey, &terms.VTXO.HubChannelKey,
		),
		tlv.MakePrimitiveRecord(
			snapTypeFunderKey, &terms.VTXO.FunderKey,
		),
		tlv.MakePrimitiveRecord(
			snapTypeChannelDelay, &terms.VTXO.ChannelDelay,
		),
		tlv.MakePrimitiveRecord(
			snapTypeFunderDelay, &terms.VTXO.FunderDelay,
		),
		tlv.MakePrimitiveRecord(
			snapTypeMinExitDelay, &terms.VTXO.MinExitDelay,
		),
		tlv.MakePrimitiveRecord(snapTypeSource, &sourceRaw),
		tlv.MakePrimitiveRecord(snapTypeBacking, &backingRaw),
		tlv.MakePrimitiveRecord(snapTypeSourceConflict, &conflictRaw),
		tlv.MakePrimitiveRecord(snapTypeCoopCloseRequest, &closeReqRaw),
		tlv.MakePrimitiveRecord(snapTypeCoopClose, &closeRaw),
		tlv.MakePrimitiveRecord(snapTypeFailure, &failureRaw),
	)
	if err != nil {
		return Snapshot{}, fmt.Errorf("build snapshot decoder: %w", err)
	}

	reader := bytes.NewReader(raw)
	parsed, err := stream.DecodeWithParsedTypes(reader)
	if err != nil {
		return Snapshot{}, fmt.Errorf("decode snapshot TLV: %w", err)
	}
	if reader.Len() != 0 {
		return Snapshot{}, fmt.Errorf("snapshot TLV has %d "+
			"trailing bytes", reader.Len())
	}
	if version != SnapshotCodecVersion {
		return Snapshot{}, fmt.Errorf("unsupported snapshot version %d",
			version)
	}
	if capacity > uint64(btcutil.MaxSatoshi) {
		return Snapshot{}, fmt.Errorf("snapshot capacity %d out "+
			"of range", capacity)
	}

	terms.Kind = Kind(kind)
	terms.Funder = Party(funder)
	terms.Capacity = btcutil.Amount(capacity)

	s := Snapshot{
		Terms:                 terms,
		Phase:                 Phase(phase),
		OORPreparationStarted: flags&flagOORPreparationStarted != 0,
		ClientFinalized:       flags&flagClientFinalized != 0,
		HubFinalized:          flags&flagHubFinalized != 0,
		OORFinalized:          flags&flagOORFinalized != 0,
		OORAborted:            flags&flagOORAborted != 0,
		ClientRecoveryReady:   flags&flagClientRecoveryReady != 0,
		HubRecoveryReady:      flags&flagHubRecoveryReady != 0,
		BackingPublished:      flags&flagBackingPublished != 0,
		OORUnresolved:         flags&flagOORUnresolved != 0,
		Failure:               string(failureRaw),
	}

	if _, ok := parsed[snapTypeSource]; ok {
		src, err := decodeVTXOBinding(sourceRaw, terms)
		if err != nil {
			return Snapshot{}, err
		}
		s.Source = &src
	}
	if _, ok := parsed[snapTypeBacking]; ok {
		backing, err := decodeBacking(backingRaw)
		if err != nil {
			return Snapshot{}, err
		}
		s.Backing = &backing
	}
	if _, ok := parsed[snapTypeSourceConflict]; ok {
		conflict, err := decodeSourceConflict(conflictRaw)
		if err != nil {
			return Snapshot{}, err
		}
		s.SourceConflict = &conflict
	}
	if _, ok := parsed[snapTypeCoopCloseRequest]; ok {
		req, err := decodeCoopCloseRequest(closeReqRaw)
		if err != nil {
			return Snapshot{}, err
		}
		s.CooperativeCloseRequest = &req
	}
	if _, ok := parsed[snapTypeCoopClose]; ok {
		if s.Source == nil || s.CooperativeCloseRequest == nil {
			return Snapshot{}, fmt.Errorf("cooperative close " +
				"requires source and close request")
		}
		settlement, err := decodeCoopClose(
			closeRaw, terms, *s.Source, *s.CooperativeCloseRequest,
		)
		if err != nil {
			return Snapshot{}, err
		}
		s.CooperativeClose = &settlement
	}

	if _, err := RestoreState(s); err != nil {
		return Snapshot{}, fmt.Errorf("validate decoded snapshot: %w",
			err)
	}

	return s, nil
}

func packSnapshotFlags(s Snapshot) uint64 {
	var flags uint64
	if s.OORPreparationStarted {
		flags |= flagOORPreparationStarted
	}
	if s.ClientFinalized {
		flags |= flagClientFinalized
	}
	if s.HubFinalized {
		flags |= flagHubFinalized
	}
	if s.OORFinalized {
		flags |= flagOORFinalized
	}
	if s.OORAborted {
		flags |= flagOORAborted
	}
	if s.ClientRecoveryReady {
		flags |= flagClientRecoveryReady
	}
	if s.HubRecoveryReady {
		flags |= flagHubRecoveryReady
	}
	if s.BackingPublished {
		flags |= flagBackingPublished
	}
	if s.OORUnresolved {
		flags |= flagOORUnresolved
	}

	return flags
}

func encodeVTXOBinding(b VTXOBinding) ([]byte, error) {
	amount := uint64(b.Amount)
	stream, err := tlv.NewStream(
		tlv.MakePrimitiveRecord(0, &b.OORSessionID),
		tlv.MakePrimitiveRecord(2, &b.OutPoint.Index),
		tlv.MakePrimitiveRecord(4, &amount),
		tlv.MakePrimitiveRecord(6, &b.ArkTransaction),
	)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	if err := stream.Encode(&buf); err != nil {
		return nil, err
	}

	return buf.Bytes(), nil
}

func decodeVTXOBinding(raw []byte, terms Terms) (VTXOBinding, error) {
	var (
		sessionID [32]byte
		index     uint32
		amount    uint64
		arkTx     []byte
	)
	stream, err := tlv.NewStream(
		tlv.MakePrimitiveRecord(0, &sessionID),
		tlv.MakePrimitiveRecord(2, &index),
		tlv.MakePrimitiveRecord(4, &amount),
		tlv.MakePrimitiveRecord(6, &arkTx),
	)
	if err != nil {
		return VTXOBinding{}, err
	}
	if err := stream.Decode(bytes.NewReader(raw)); err != nil {
		return VTXOBinding{}, fmt.Errorf("decode VTXO binding: %w", err)
	}
	if amount > uint64(btcutil.MaxSatoshi) {
		return VTXOBinding{}, fmt.Errorf("VTXO amount out of range")
	}
	policy, pkScript, err := terms.VTXO.Artifacts()
	if err != nil {
		return VTXOBinding{}, err
	}

	return VTXOBinding{
		OORSessionID: sessionID,
		OutPoint: wire.OutPoint{
			Hash:  chainhash.Hash(sessionID),
			Index: index,
		},
		Amount:         btcutil.Amount(amount),
		ArkTransaction: arkTx,
		PolicyTemplate: policy,
		PkScript:       pkScript,
	}, nil
}

func encodeBacking(b Backing) ([]byte, error) {
	var txid [32]byte
	copy(txid[:], b.ChannelPoint.Hash[:])
	stream, err := tlv.NewStream(
		tlv.MakePrimitiveRecord(0, &txid),
		tlv.MakePrimitiveRecord(2, &b.ChannelPoint.Index),
		tlv.MakePrimitiveRecord(4, &b.Transaction),
	)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	if err := stream.Encode(&buf); err != nil {
		return nil, err
	}

	return buf.Bytes(), nil
}

func decodeBacking(raw []byte) (Backing, error) {
	var (
		txid  [32]byte
		index uint32
		tx    []byte
	)
	stream, err := tlv.NewStream(
		tlv.MakePrimitiveRecord(0, &txid),
		tlv.MakePrimitiveRecord(2, &index),
		tlv.MakePrimitiveRecord(4, &tx),
	)
	if err != nil {
		return Backing{}, err
	}
	if err := stream.Decode(bytes.NewReader(raw)); err != nil {
		return Backing{}, fmt.Errorf("decode backing: %w", err)
	}

	return Backing{
		Transaction: tx,
		ChannelPoint: wire.OutPoint{
			Hash:  chainhash.Hash(txid),
			Index: index,
		},
	}, nil
}

func encodeSourceConflict(c SourceConflict) []byte {
	var buf [32 + 4 + 32]byte
	copy(buf[0:32], c.OutPoint.Hash[:])
	binary.BigEndian.PutUint32(buf[32:36], c.OutPoint.Index)
	copy(buf[36:68], c.SpendingTxID[:])

	return buf[:]
}

func decodeSourceConflict(raw []byte) (SourceConflict, error) {
	if len(raw) != 68 {
		return SourceConflict{}, fmt.Errorf("source conflict has %d "+
			"bytes, expected 68", len(raw))
	}
	var outHash, spendHash chainhash.Hash
	copy(outHash[:], raw[0:32])
	copy(spendHash[:], raw[36:68])

	return SourceConflict{
		OutPoint: wire.OutPoint{
			Hash:  outHash,
			Index: binary.BigEndian.Uint32(raw[32:36]),
		},
		SpendingTxID: spendHash,
	}, nil
}

func encodeCoopCloseRequest(r CooperativeCloseRequest) ([]byte, error) {
	initiator := uint8(r.Initiator)
	records := []tlv.Record{
		tlv.MakePrimitiveRecord(0, &initiator),
		tlv.MakePrimitiveRecord(2, &r.ClientDeliveryScript),
		tlv.MakePrimitiveRecord(4, &r.HubDeliveryScript),
	}

	// A request without a floor keeps the encoding it had before the field
	// existed.
	hubFloor := uint64(r.HubOutputFloor)
	if hubFloor != 0 {
		records = append(
			records, tlv.MakePrimitiveRecord(6, &hubFloor),
		)
	}
	stream, err := tlv.NewStream(records...)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	if err := stream.Encode(&buf); err != nil {
		return nil, err
	}

	return buf.Bytes(), nil
}

func decodeCoopCloseRequest(raw []byte) (CooperativeCloseRequest, error) {
	var (
		initiator    uint8
		clientScript []byte
		hubScript    []byte
		hubFloor     uint64
	)
	stream, err := tlv.NewStream(
		tlv.MakePrimitiveRecord(0, &initiator),
		tlv.MakePrimitiveRecord(2, &clientScript),
		tlv.MakePrimitiveRecord(4, &hubScript),
		tlv.MakePrimitiveRecord(6, &hubFloor),
	)
	if err != nil {
		return CooperativeCloseRequest{}, err
	}
	if err := stream.Decode(bytes.NewReader(raw)); err != nil {
		return CooperativeCloseRequest{}, fmt.Errorf("decode "+
			"cooperative close request: %w", err)
	}
	if hubFloor > uint64(btcutil.MaxSatoshi) {
		return CooperativeCloseRequest{}, fmt.Errorf("hub output " +
			"floor is out of range")
	}
	req := CooperativeCloseRequest{
		Initiator:            Party(initiator),
		ClientDeliveryScript: clientScript,
		HubDeliveryScript:    hubScript,
		HubOutputFloor:       btcutil.Amount(hubFloor),
	}
	if err := req.Validate(); err != nil {
		return CooperativeCloseRequest{}, err
	}

	return req, nil
}

func encodeCoopClose(c CooperativeClose) ([]byte, error) {
	var txid [32]byte
	copy(txid[:], c.TxID[:])
	clientBal := uint64(c.Proposal.ClientBalance)
	hubBal := uint64(c.Proposal.HubBalance)
	stream, err := tlv.NewStream(
		tlv.MakePrimitiveRecord(0, &txid),
		tlv.MakePrimitiveRecord(2, &c.Transaction),
		tlv.MakePrimitiveRecord(4, &c.Proposal.CommitmentHeight),
		tlv.MakePrimitiveRecord(6, &clientBal),
		tlv.MakePrimitiveRecord(8, &hubBal),
	)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	if err := stream.Encode(&buf); err != nil {
		return nil, err
	}

	return buf.Bytes(), nil
}

func decodeCoopClose(raw []byte, terms Terms, source VTXOBinding,
	req CooperativeCloseRequest) (CooperativeClose, error) {

	var (
		txid         [32]byte
		tx           []byte
		commitHeight uint64
		clientBal    uint64
		hubBal       uint64
	)
	stream, err := tlv.NewStream(
		tlv.MakePrimitiveRecord(0, &txid),
		tlv.MakePrimitiveRecord(2, &tx),
		tlv.MakePrimitiveRecord(4, &commitHeight),
		tlv.MakePrimitiveRecord(6, &clientBal),
		tlv.MakePrimitiveRecord(8, &hubBal),
	)
	if err != nil {
		return CooperativeClose{}, err
	}
	r := bytes.NewReader(raw)
	if err := stream.Decode(r); err != nil && !errors.Is(err, io.EOF) {
		return CooperativeClose{}, fmt.Errorf("decode cooperative "+
			"close: %w", err)
	}
	if clientBal > uint64(btcutil.MaxSatoshi) ||
		hubBal > uint64(btcutil.MaxSatoshi) {
		return CooperativeClose{}, fmt.Errorf("cooperative close " +
			"balance out of range")
	}
	template, err := NewCooperativeCloseTemplate(
		terms, source, req, btcutil.Amount(clientBal),
		btcutil.Amount(hubBal), commitHeight,
	)
	if err != nil {
		return CooperativeClose{}, err
	}
	settlement := CooperativeClose{
		Proposal:    template.Proposal(),
		Transaction: tx,
		TxID:        chainhash.Hash(txid),
	}
	if err := settlement.Validate(terms, source, req); err != nil {
		return CooperativeClose{}, err
	}

	return settlement, nil
}
