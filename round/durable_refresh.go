package round

import (
	"fmt"

	"github.com/lightninglabs/wavelength/lib/arkscript"
	"github.com/lightningnetwork/lnd/tlv"
)

const (
	// durableRefreshFlagAutomatic marks expiry-driven maintenance requests.
	durableRefreshFlagAutomatic uint8 = 1 << 0

	// durableRefreshFlagCohort requests manager-side sibling expansion.
	durableRefreshFlagCohort uint8 = 1 << 1

	// durableRefreshFlagAsset marks Taproot Asset refresh records. Setting
	// this bit causes older daemons that only accept bits 0-1 to fail
	// closed instead of silently decoding an asset refresh as plain BTC.
	durableRefreshFlagAsset uint8 = 1 << 2

	durableRefreshKnownFlags = durableRefreshFlagAutomatic |
		durableRefreshFlagCohort | durableRefreshFlagAsset
)

// durableRefresh preserves maintenance provenance and the selected wallet keys.
type durableRefresh struct {
	Outpoint    []byte
	Amount      uint64
	Fee         uint64
	Flags       uint8
	Expiry      uint32
	Height      uint32
	Operator    []byte
	Policy      []byte
	Owner       []byte
	Signer      []byte
	AssetRef    []byte
	AssetAmount uint64
	AuthSpend   []byte
}

// records defines the local refresh payload independently of the join wire.
func (v *durableRefresh) records() []tlv.Record {
	return []tlv.Record{
		tlv.MakePrimitiveRecord(1, &v.Outpoint),
		tlv.MakePrimitiveRecord(3, &v.Amount),
		tlv.MakePrimitiveRecord(5, &v.Fee),
		tlv.MakePrimitiveRecord(7, &v.Flags),
		tlv.MakePrimitiveRecord(9, &v.Expiry),
		tlv.MakePrimitiveRecord(11, &v.Height),
		tlv.MakePrimitiveRecord(13, &v.Operator),
		tlv.MakePrimitiveRecord(15, &v.Policy),
		tlv.MakePrimitiveRecord(17, &v.Owner),
		tlv.MakePrimitiveRecord(19, &v.Signer),
	}
}

// optionalRecords defines optional asset metadata and composed BIP-322
// authorization appended after the legacy refresh fields so older checkpoints
// decode unchanged.
func (v *durableRefresh) optionalRecords() []tlv.Record {
	return []tlv.Record{
		tlv.MakePrimitiveRecord(21, &v.AssetRef),
		tlv.MakePrimitiveRecord(23, &v.AssetAmount),
		tlv.MakePrimitiveRecord(25, &v.AuthSpend),
	}
}

// encodeDurableRefresh freezes a refresh without deriving replacement keys.
func encodeDurableRefresh(req *RefreshVTXORequest) ([]byte, error) {
	if err := validateRefreshAssetFields(req); err != nil {
		return nil, err
	}

	v := durableRefresh{
		Outpoint: durableOutpoint(req.VTXOOutpoint), Amount: uint64(
			req.Amount,
		),
		Fee: uint64(req.OperatorFee), Expiry: uint32(req.BatchExpiry),
		Height: uint32(req.TriggerHeight), Operator: durablePubKey(
			req.OperatorKey,
		),
		Policy: req.PolicyTemplate, Owner: durableKeyDescriptor(
			req.OwnerKey,
		),
		Signer: durableKeyDescriptor(req.SigningKey),
	}
	if req.Automatic {
		v.Flags |= durableRefreshFlagAutomatic
	}
	if req.ExpandCohort {
		v.Flags |= durableRefreshFlagCohort
	}

	records := v.records()
	if req.AssetRef != "" {
		authSpend, err := encodeDurableSpend(req.AuthSpend)
		if err != nil {
			return nil, fmt.Errorf("encode refresh auth spend: %w",
				err)
		}

		v.Flags |= durableRefreshFlagAsset
		v.AssetRef = []byte(req.AssetRef)
		v.AssetAmount = req.AssetAmount
		v.AuthSpend = authSpend
		records = append(records, v.optionalRecords()...)
	}

	return encodeDurableFields(records...)
}

// decodeDurableRefresh retains signed input values for normal validation.
func decodeDurableRefresh(raw []byte) (*RefreshVTXORequest, error) {
	var v durableRefresh
	err := decodeDurableFieldsWithOptional(
		raw, v.records(), v.optionalRecords(),
	)
	if err != nil {
		return nil, err
	}
	if v.Flags & ^durableRefreshKnownFlags != 0 {
		return nil, fmt.Errorf("invalid refresh flags")
	}
	hasAssetFlag := v.Flags&durableRefreshFlagAsset != 0
	hasAssetPayload := len(v.AssetRef) > 0 || v.AssetAmount > 0 ||
		len(v.AuthSpend) > 0
	if hasAssetFlag != hasAssetPayload {
		return nil, fmt.Errorf("inconsistent asset refresh flags")
	}
	point, err := parseDurableOutpoint(v.Outpoint)
	if err != nil {
		return nil, err
	}
	operator, err := parseDurablePubKey(v.Operator)
	if err != nil {
		return nil, err
	}
	owner, err := parseDurableKeyDescriptor(v.Owner)
	if err != nil {
		return nil, err
	}
	signer, err := parseDurableKeyDescriptor(v.Signer)
	if err != nil {
		return nil, err
	}

	var authSpend *arkscript.SpendPath
	if len(v.AuthSpend) != 0 {
		authSpend, err = arkscript.DecodeSpendPath(v.AuthSpend)
		if err != nil {
			return nil, fmt.Errorf("decode refresh auth spend: %w",
				err)
		}
	}

	req := &RefreshVTXORequest{
		VTXOOutpoint: point,
		Amount:       int64(v.Amount), OperatorFee: int64(
			v.Fee,
		),
		BatchExpiry: int32(v.Expiry), TriggerHeight: int32(v.Height),
		Automatic:    v.Flags&durableRefreshFlagAutomatic != 0,
		ExpandCohort: v.Flags&durableRefreshFlagCohort != 0,
		OperatorKey:  operator, PolicyTemplate: v.Policy,
		OwnerKey: owner, SigningKey: signer,
		AssetRef:    string(v.AssetRef),
		AssetAmount: v.AssetAmount,
		AuthSpend:   authSpend,
	}
	if err := validateRefreshAssetFields(req); err != nil {
		return nil, err
	}

	return req, nil
}
