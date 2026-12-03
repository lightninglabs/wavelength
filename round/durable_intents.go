package round

import (
	"bytes"
	"fmt"
	"io"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightninglabs/wavelength/lib/arkscript"
	"github.com/lightninglabs/wavelength/lib/types"
	"github.com/lightningnetwork/lnd/tlv"
)

// durableIntents preserves the positional relationship between requests and
// accepted quote amounts. Network encodings omit wallet ownership metadata.
type durableIntents struct {
	Boarding     []byte
	VTXOs        []byte
	Leaves       []byte
	Forfeits     []byte
	QuotedLeaves []byte
}

// records assigns stable fields to the complete local intent package.
func (d *durableIntents) records() []tlv.Record {
	return []tlv.Record{
		tlv.MakePrimitiveRecord(3, &d.Boarding),
		tlv.MakePrimitiveRecord(5, &d.VTXOs),
		tlv.MakePrimitiveRecord(7, &d.Leaves),
		tlv.MakePrimitiveRecord(9, &d.Forfeits),
		tlv.MakePrimitiveRecord(11, &d.QuotedLeaves),
	}
}

// encodeDurableIntents records an admitted intent and its fee authorization.
func encodeDurableIntents(intents Intents) ([]byte, error) {
	var d durableIntents
	var err error
	d.Boarding, err = encodeDurableList(
		intents.Boarding, encodeDurableBoarding,
	)
	if err != nil {
		return nil, err
	}
	d.VTXOs, err = encodeDurableList(intents.VTXOs, encodeDurableVTXO)
	if err != nil {
		return nil, err
	}
	d.Leaves, err = encodeDurableList(intents.Leaves, encodeDurableLeave)
	if err != nil {
		return nil, err
	}
	d.Forfeits, err = encodeDurableList(
		intents.Forfeits, encodeDurableForfeit,
	)
	if err != nil {
		return nil, err
	}
	d.QuotedLeaves, err = encodeDurableList(
		intents.QuotedLeaveAmounts, encodeDurableAmount,
	)
	if err != nil {
		return nil, err
	}

	return encodeDurableFields(d.records()...)
}

// decodeDurableIntents restores requests without deriving or normalizing keys.
func decodeDurableIntents(raw []byte,
	params *chaincfg.Params) (Intents, error) {

	var intents Intents
	var d durableIntents
	var err error
	if err = decodeDurableFields(raw, d.records()...); err != nil {
		return intents, err
	}
	intents.Boarding, err = decodeDurableList(
		d.Boarding, func(raw []byte) (BoardingIntent, error) {
			return decodeDurableBoarding(raw, params)
		},
	)
	if err != nil {
		return intents, err
	}
	intents.VTXOs, err = decodeDurableList(d.VTXOs, decodeDurableVTXO)
	if err != nil {
		return intents, err
	}
	intents.Leaves, err = decodeDurableList(d.Leaves, decodeDurableLeave)
	if err != nil {
		return intents, err
	}
	intents.Forfeits, err = decodeDurableList(
		d.Forfeits, decodeDurableForfeit,
	)
	if err != nil {
		return intents, err
	}
	intents.QuotedLeaveAmounts, err = decodeDurableList(
		d.QuotedLeaves, decodeDurableAmount,
	)

	return intents, err
}

// encodeDurableList delimits every entry, preserving order and nil elements.
func encodeDurableList[T any](values []T,
	encode func(T) ([]byte, error)) ([]byte, error) {

	var raw bytes.Buffer
	for _, value := range values {
		entry, err := encode(value)
		if err != nil {
			return nil, err
		}
		if err := wire.WriteVarBytes(&raw, 0, entry); err != nil {
			return nil, err
		}
	}

	return raw.Bytes(), nil
}

// decodeDurableList bounds allocations by the remaining checkpoint bytes.
func decodeDurableList[T any](raw []byte,
	decode func([]byte) (T, error)) ([]T, error) {

	var values []T
	reader := bytes.NewReader(raw)
	for reader.Len() > 0 {
		entry, err := wire.ReadVarBytes(
			reader, 0,
			uint32(
				reader.Len(),
			),
			"durable intent entry",
		)
		if err != nil {
			return nil, err
		}
		value, err := decode(entry)
		if err != nil {
			return nil, err
		}
		values = append(values, value)
	}

	return values, nil
}

// encodeDurableFields serializes a nested record using the same TLV contract.
func encodeDurableFields(records ...tlv.Record) ([]byte, error) {
	stream, err := tlv.NewStream(records...)
	if err != nil {
		return nil, err
	}
	var raw bytes.Buffer
	if err := stream.Encode(&raw); err != nil {
		return nil, err
	}

	return raw.Bytes(), nil
}

// decodeDurableFields validates framing before any blob allocation and requires
// every field emitted by this version. Missing records cannot silently restore
// zero-valued ownership or signing state. Unknown fields remain
// forward-readable.
func decodeDurableFields(raw []byte, records ...tlv.Record) error {
	return decodeDurableFieldsWithOptional(raw, records, nil)
}

// decodeDurableFieldsWithOptional validates TLV framing before allocating and
// decodes required plus optional records. Every required record must be present
// in the payload, while optional records may be omitted by older checkpoints
// and unknown fields remain forward-readable.
func decodeDurableFieldsWithOptional(raw []byte,
	required, optional []tlv.Record) error {

	reader := bytes.NewReader(raw)
	var scratch [8]byte
	for reader.Len() > 0 {
		if _, err := tlv.ReadVarInt(reader, &scratch); err != nil {
			return err
		}
		length, err := tlv.ReadVarInt(reader, &scratch)
		if err != nil {
			return err
		}
		if length > uint64(reader.Len()) {
			return fmt.Errorf("checkpoint record length %d "+
				"exceeds %d remaining bytes", length,
				reader.Len())
		}
		if _, err := reader.Seek(
			int64(length), io.SeekCurrent,
		); err != nil {
			return err
		}
	}
	all := make([]tlv.Record, 0, len(required)+len(optional))
	all = append(all, required...)
	all = append(all, optional...)
	stream, err := tlv.NewStream(all...)
	if err != nil {
		return err
	}
	parsed, err := stream.DecodeWithParsedTypes(bytes.NewReader(raw))
	if err != nil {
		return err
	}
	for _, record := range required {
		if _, ok := parsed[record.Type()]; !ok {
			return fmt.Errorf("missing checkpoint field %d",
				record.Type())
		}
	}

	return nil
}

// encodeDurableAmount retains signed values until normal admission validation.
func encodeDurableAmount(amount int64) ([]byte, error) {
	value := uint64(amount)

	return encodeDurableFields(tlv.MakePrimitiveRecord(1, &value))
}

// decodeDurableAmount restores the original signed bit pattern.
func decodeDurableAmount(raw []byte) (int64, error) {
	var value uint64
	err := decodeDurableFields(raw, tlv.MakePrimitiveRecord(1, &value))

	return int64(value), err
}

// encodeDurableLeave distinguishes an absent request from an absent output.
func encodeDurableLeave(leave *types.LeaveRequest) ([]byte, error) {
	if leave == nil {
		return nil, nil
	}
	var flags uint8
	var amount uint64
	var script []byte
	if leave.IsChange {
		flags |= 1
	}
	if leave.DestinationOwnWallet {
		flags |= 4
	}
	if leave.Output != nil {
		flags |= 2
		amount = uint64(leave.Output.Value)
		script = leave.Output.PkScript
	}

	return encodeDurableFields(
		tlv.MakePrimitiveRecord(1, &flags),
		tlv.MakePrimitiveRecord(3, &amount),
		tlv.MakePrimitiveRecord(5, &script),
	)
}

// decodeDurableLeave preserves placeholder positions in assembling intents.
func decodeDurableLeave(raw []byte) (*types.LeaveRequest, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var flags uint8
	var amount uint64
	var script []byte
	err := decodeDurableFields(
		raw, tlv.MakePrimitiveRecord(1, &flags),
		tlv.MakePrimitiveRecord(3, &amount),
		tlv.MakePrimitiveRecord(5, &script),
	)
	if err != nil {
		return nil, err
	}
	if flags & ^uint8(7) != 0 {
		return nil, fmt.Errorf("unknown leave flags")
	}
	leave := &types.LeaveRequest{
		IsChange:             flags&1 != 0,
		DestinationOwnWallet: flags&4 != 0,
	}
	if flags&2 != 0 {
		leave.Output = wire.NewTxOut(int64(amount), script)
	}

	return leave, nil
}

// encodeDurableForfeit retains the local amount and asset metadata omitted by
// the join wire.
func encodeDurableForfeit(req types.ForfeitRequest) ([]byte, error) {
	if err := req.ValidateAssetFields(); err != nil {
		return nil, err
	}
	var point []byte
	if req.VTXOOutpoint != nil {
		point = durableOutpoint(*req.VTXOOutpoint)
	}
	amount := uint64(req.Amount)
	auth, err := encodeDurableSpend(req.AuthSpend)
	if err != nil {
		return nil, err
	}
	spend, err := encodeDurableSpend(req.ForfeitSpend)
	if err != nil {
		return nil, err
	}

	records := []tlv.Record{
		tlv.MakePrimitiveRecord(1, &point),
		tlv.MakePrimitiveRecord(3, &amount),
		tlv.MakePrimitiveRecord(5, &auth),
		tlv.MakePrimitiveRecord(7, &spend),
	}
	if req.AssetRef != "" {
		assetRef := []byte(req.AssetRef)
		assetAmount := req.AssetAmount
		records = append(
			records, tlv.MakePrimitiveRecord(9, &assetRef),
			tlv.MakePrimitiveRecord(11, &assetAmount),
		)
	}
	if req.IsCustom {
		isCustom := uint8(1)
		records = append(
			records, tlv.MakePrimitiveRecord(13, &isCustom),
		)
	}

	return encodeDurableFields(records...)
}

// decodeDurableForfeit restores both authorization and collaborative paths as
// well as optional local asset metadata and custom-input ownership.
func decodeDurableForfeit(raw []byte) (types.ForfeitRequest, error) {
	var req types.ForfeitRequest
	var point, auth, spend, assetRef []byte
	var amount, assetAmount uint64
	var isCustom uint8
	err := decodeDurableFieldsWithOptional(
		raw,
		[]tlv.Record{
			tlv.MakePrimitiveRecord(1, &point),
			tlv.MakePrimitiveRecord(3, &amount),
			tlv.MakePrimitiveRecord(5, &auth),
			tlv.MakePrimitiveRecord(7, &spend),
		},
		[]tlv.Record{
			tlv.MakePrimitiveRecord(9, &assetRef),
			tlv.MakePrimitiveRecord(11, &assetAmount),
			tlv.MakePrimitiveRecord(13, &isCustom),
		},
	)
	if err != nil {
		return req, err
	}
	req.Amount = btcutil.Amount(int64(amount))
	req.AssetRef = string(assetRef)
	req.AssetAmount = assetAmount
	req.IsCustom = isCustom != 0
	if err := req.ValidateAssetFields(); err != nil {
		return req, err
	}
	if len(point) != 0 {
		outpoint, err := parseDurableOutpoint(point)
		if err != nil {
			return req, err
		}
		req.VTXOOutpoint = &outpoint
	}
	if len(auth) != 0 {
		req.AuthSpend, err = arkscript.DecodeSpendPath(auth)
		if err != nil {
			return req, err
		}
	}
	if len(spend) != 0 {
		req.ForfeitSpend, err = arkscript.DecodeSpendPath(spend)
		if err != nil {
			return req, err
		}
	}
	// Legacy checkpoints written before TLV 13 existed inferred custom
	// ownership from AuthSpend/ForfeitSpend on plain Bitcoin forfeits.
	if !req.IsCustom && req.AssetRef == "" &&
		(req.AuthSpend != nil || req.ForfeitSpend != nil) {

		req.IsCustom = true
	}

	return req, nil
}

// encodeDurableSpend leaves standard-wallet paths absent until resolved by
// the normal transition from the canonical VTXO descriptor.
func encodeDurableSpend(path *arkscript.SpendPath) ([]byte, error) {
	if path == nil {
		return nil, nil
	}

	return path.Encode()
}
