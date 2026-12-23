package oor

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"sort"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	oortx "github.com/lightninglabs/wavelength/lib/tx/oor"
)

const (
	// outgoingReplayVersion is the normalized recipient-proof encoding
	// written before an outgoing Bitcoin OOR submit can be dispatched.
	outgoingReplayVersion byte = 1

	// outgoingAssetReplayVersion is the normalized request-identity and
	// summary proof encoding written before an outgoing asset OOR submit
	// can be dispatched. Using a distinct version byte isolates Bitcoin
	// and asset idempotency namespaces cleanly.
	outgoingAssetReplayVersion byte = 2

	// outgoingAssetReplayVersionV3 extends v2 with the trailing 32-byte
	// non-zero Taproot Asset commitment root of the recipient output so
	// idempotent replays preserve the composed output commitment even after
	// the outgoing session reaches a terminal phase.
	outgoingAssetReplayVersionV3 byte = 3

	// outgoingAssetReplayVersionV4 extends v3 with explicit custom-input
	// identities (outpoint + spend-path hash) so idempotency replays
	// reject requests whose custom inputs differ from the original send.
	outgoingAssetReplayVersionV4 byte = 4

	// outgoingAssetReplayVersionV5 extends v4 with the recipient asset
	// output's Bitcoin carrier value in satoshis so callers can arm
	// recovery from local send/replay metadata without waiting on the
	// operator indexer.
	outgoingAssetReplayVersionV5 byte = 5

	// maxOutgoingReplayCustomInputs bounds custom-input replay entries.
	maxOutgoingReplayCustomInputs = 64

	// outgoingAssetReplayCustomInputSize is 32-byte txid + 4-byte vout +
	// 32-byte spend-path hash.
	outgoingAssetReplayCustomInputSize = chainhash.HashSize + 4 +
		chainhash.HashSize

	// maxOutgoingReplayPkScriptSize is Bitcoin's maximum script size. OOR
	// construction validates scripts before this proof is written.
	maxOutgoingReplayPkScriptSize = 10_000

	// maxOutgoingAssetRefSize bounds canonical asset references encoded in
	// outgoing asset replay proofs.
	maxOutgoingAssetRefSize = 256

	outgoingReplayHeaderSize      = 5
	outgoingReplayEntrySize       = 16
	outgoingAssetReplayHeaderSize = 33
)

// NewOutgoingReplayData binds the caller-requested recipients to their
// positions in the full canonical Ark output list. The full list may contain a
// wallet change output that was not part of the caller request.
func NewOutgoingReplayData(recipients, requested []oortx.RecipientOutput) (
	[]byte, error) {

	canonical := oortx.CanonicalRecipientOutputs(recipients)
	used := make([]bool, len(canonical))
	proof := make([]ArkRecipientOutput, 0, len(requested))
	for i := range requested {
		match := -1
		for j := range canonical {
			if used[j] ||

				//nolint:gosec // G602: both are range indexes.
				canonical[j].Value != requested[i].Value ||

				!bytes.Equal(
					canonical[j].PkScript,
					//nolint:gosec // G602: i is ranged.
					requested[i].PkScript,
				) {

				continue
			}

			match = j

			break
		}
		if match == -1 {
			return nil, fmt.Errorf("requested OOR recipient %d is "+
				"not present in the canonical output list", i)
		}

		used[match] = true
		proof = append(proof, ArkRecipientOutput{
			OutputIndex: uint32(match),
			//nolint:gosec // G602: i is ranged.
			Value: requested[i].Value,
			PkScript: append(
				[]byte(nil),
				//nolint:gosec // G602: i is ranged.
				requested[i].PkScript...,
			),
		})
	}

	sort.Slice(proof, func(i, j int) bool {
		return proof[i].OutputIndex < proof[j].OutputIndex
	})

	return encodeOutgoingReplayData(proof), nil
}

// newOutgoingReplayData serializes a canonical recipient list. It remains a
// convenient default for direct OOR callers whose full output list is also the
// caller-requested list.
func newOutgoingReplayData(recipients []oortx.RecipientOutput) ([]byte, error) {
	return NewOutgoingReplayData(recipients, recipients)
}

func encodeOutgoingReplayData(recipients []ArkRecipientOutput) []byte {
	if len(recipients) == 0 {
		return nil
	}

	size := outgoingReplayHeaderSize
	for i := range recipients {
		size += outgoingReplayEntrySize + len(recipients[i].PkScript)
	}

	raw := make([]byte, outgoingReplayHeaderSize, size)
	raw[0] = outgoingReplayVersion
	binary.BigEndian.PutUint32(raw[1:], uint32(len(recipients)))

	var scratch [8]byte
	for i := range recipients {
		binary.BigEndian.PutUint32(
			scratch[:4], recipients[i].OutputIndex,
		)
		raw = append(raw, scratch[:4]...)

		binary.BigEndian.PutUint64(
			scratch[:], uint64(recipients[i].Value),
		)
		raw = append(raw, scratch[:]...)

		binary.BigEndian.PutUint32(
			scratch[:4],
			uint32(
				len(recipients[i].PkScript),
			),
		)
		raw = append(raw, scratch[:4]...)
		raw = append(raw, recipients[i].PkScript...)
	}

	return raw
}

// OutgoingReplayRecipients decodes a normalized outgoing recipient proof. It
// fails closed on unknown versions, malformed positional data, invalid values,
// and trailing bytes so a replay never returns an unproven outpoint.
func OutgoingReplayRecipients(raw []byte) ([]ArkRecipientOutput, error) {
	if len(raw) < outgoingReplayHeaderSize {
		return nil, fmt.Errorf("outgoing replay proof is truncated")
	}
	if raw[0] != outgoingReplayVersion {
		return nil, fmt.Errorf("unknown outgoing replay proof "+
			"version: %d", raw[0])
	}

	count := binary.BigEndian.Uint32(raw[1:outgoingReplayHeaderSize])
	maxCount := (len(raw) - outgoingReplayHeaderSize) /
		(outgoingReplayEntrySize + 1)
	if count == 0 || uint64(count) > uint64(maxCount) {
		return nil, fmt.Errorf("invalid outgoing replay recipient "+
			"count: %d", count)
	}

	offset := outgoingReplayHeaderSize
	recipients := make([]ArkRecipientOutput, 0, int(count))
	for i := uint32(0); i < count; i++ {
		if len(raw)-offset < outgoingReplayEntrySize {
			return nil, fmt.Errorf("outgoing replay recipient %d "+
				"is truncated", i)
		}

		outputIndex := binary.BigEndian.Uint32(raw[offset:])
		offset += 4
		if i > 0 && outputIndex <= recipients[i-1].OutputIndex {
			return nil, fmt.Errorf("outgoing replay recipient %d "+
				"has non-increasing output index %d", i,
				outputIndex)
		}

		value := binary.BigEndian.Uint64(raw[offset:])
		offset += 8
		if value == 0 || value > uint64(btcutil.MaxSatoshi) {
			return nil, fmt.Errorf("outgoing replay recipient %d "+
				"has invalid value %d", i, value)
		}

		scriptSize := binary.BigEndian.Uint32(raw[offset:])
		offset += 4
		if scriptSize == 0 ||
			scriptSize > maxOutgoingReplayPkScriptSize {
			return nil, fmt.Errorf("outgoing replay recipient %d "+
				"has invalid pkScript size %d", i, scriptSize)
		}
		if uint32(len(raw)-offset) < scriptSize {
			return nil, fmt.Errorf("outgoing replay recipient %d "+
				"pkScript is truncated", i)
		}

		pkScript := append(
			[]byte(nil), raw[offset:offset+int(scriptSize)]...,
		)
		offset += int(scriptSize)
		recipients = append(recipients, ArkRecipientOutput{
			OutputIndex: outputIndex,
			Value:       btcutil.Amount(value),
			PkScript:    pkScript,
		})
	}

	if offset != len(raw) {
		return nil, fmt.Errorf("outgoing replay proof has %d "+
			"trailing bytes", len(raw)-offset)
	}

	return recipients, nil
}

// OutgoingAssetReplayCustomInput binds one explicit custom asset input's
// outpoint and spend-path digest into an idempotency replay record.
type OutgoingAssetReplayCustomInput struct {
	Outpoint      wire.OutPoint
	SpendPathHash chainhash.Hash
}

// OutgoingAssetReplay binds an asset OOR idempotency attempt to its canonical
// request parameters and response summary so replays verify identity and return
// the original figures instead of newly built or blank values.
type OutgoingAssetReplay struct {
	OutputIndex        uint32
	SelectedInputCount uint32
	AssetRef           string
	AssetAmount        uint64
	AssetChangeAmount  uint64
	// SenderBtcChangeSat is a retained v2 wire slot kept at zero for new
	// sends so historical replay rows decode cleanly.
	SenderBtcChangeSat int64
	RecipientPolicy    []byte
	// TaprootAssetRoot is the optional 32-byte non-zero Taproot Asset
	// commitment sibling root composed into the recipient output. When set
	// without CustomInputs, NewOutgoingAssetReplayData encodes v3; when
	// CustomInputs is non-empty, it encodes v4; otherwise it emits v2.
	TaprootAssetRoot *chainhash.Hash
	// CustomInputs holds the caller-specified custom asset inputs when the
	// send overrode wallet selection. Empty for wallet-selected sends.
	CustomInputs []OutgoingAssetReplayCustomInput
	// RecipientCarrierSat is the Bitcoin carrier satoshi value locked on
	// the recipient asset output. When positive, NewOutgoingAssetReplayData
	// encodes v5.
	RecipientCarrierSat uint64
}

// IsOutgoingAssetReplayData reports whether raw is an asset OOR replay proof.
func IsOutgoingAssetReplayData(raw []byte) bool {
	return len(raw) > 0 && (raw[0] == outgoingAssetReplayVersion ||
		raw[0] == outgoingAssetReplayVersionV3 ||
		raw[0] == outgoingAssetReplayVersionV4 ||
		raw[0] == outgoingAssetReplayVersionV5)
}

// NewOutgoingAssetReplayData validates and serializes an asset OOR replay
// proof.
func NewOutgoingAssetReplayData(r OutgoingAssetReplay) ([]byte, error) {
	switch {
	case r.AssetRef == "" || len(r.AssetRef) > maxOutgoingAssetRefSize:
		return nil, fmt.Errorf("invalid asset replay ref length %d",
			len(r.AssetRef))

	case r.AssetAmount == 0:
		return nil, fmt.Errorf("asset replay amount must be positive")

	case r.SenderBtcChangeSat < 0 ||
		r.SenderBtcChangeSat > btcutil.MaxSatoshi:
		return nil, fmt.Errorf("invalid asset replay sender BTC "+
			"change %d", r.SenderBtcChangeSat)

	case len(r.RecipientPolicy) == 0 ||
		len(r.RecipientPolicy) > maxOutgoingReplayPkScriptSize:
		return nil, fmt.Errorf("invalid asset replay recipient policy "+
			"length %d", len(r.RecipientPolicy))

	case r.TaprootAssetRoot != nil &&
		*r.TaprootAssetRoot == (chainhash.Hash{}):
		return nil, fmt.Errorf("asset replay taproot asset root must " +
			"be non-zero")

	case len(r.CustomInputs) > maxOutgoingReplayCustomInputs:
		return nil, fmt.Errorf("asset replay custom input count %d "+
			"exceeds limit %d", len(r.CustomInputs),
			maxOutgoingReplayCustomInputs)

	case r.RecipientCarrierSat > uint64(btcutil.MaxSatoshi):
		return nil, fmt.Errorf("invalid asset replay recipient "+
			"carrier sat %d", r.RecipientCarrierSat)
	}

	version := outgoingAssetReplayVersion
	totalLen := outgoingAssetReplayHeaderSize + 4 + len(r.AssetRef) +
		4 + len(r.RecipientPolicy)
	switch {
	case r.RecipientCarrierSat > 0:
		version = outgoingAssetReplayVersionV5
		totalLen += 1 + 4 +
			len(r.CustomInputs)*outgoingAssetReplayCustomInputSize +
			8
		if r.TaprootAssetRoot != nil {
			totalLen += chainhash.HashSize
		}

	case len(r.CustomInputs) > 0:
		version = outgoingAssetReplayVersionV4
		totalLen += 1 + 4 +
			len(r.CustomInputs)*outgoingAssetReplayCustomInputSize
		if r.TaprootAssetRoot != nil {
			totalLen += chainhash.HashSize
		}

	case r.TaprootAssetRoot != nil:
		version = outgoingAssetReplayVersionV3
		totalLen += chainhash.HashSize
	}
	raw := make([]byte, 0, totalLen)
	raw = append(raw, version)

	var scratch [8]byte
	binary.BigEndian.PutUint32(scratch[:4], r.OutputIndex)
	raw = append(raw, scratch[:4]...)

	binary.BigEndian.PutUint32(scratch[:4], r.SelectedInputCount)
	raw = append(raw, scratch[:4]...)

	binary.BigEndian.PutUint64(scratch[:], r.AssetAmount)
	raw = append(raw, scratch[:]...)

	binary.BigEndian.PutUint64(scratch[:], r.AssetChangeAmount)
	raw = append(raw, scratch[:]...)

	binary.BigEndian.PutUint64(scratch[:], uint64(r.SenderBtcChangeSat))
	raw = append(raw, scratch[:]...)

	binary.BigEndian.PutUint32(scratch[:4], uint32(len(r.AssetRef)))
	raw = append(raw, scratch[:4]...)
	raw = append(raw, r.AssetRef...)

	binary.BigEndian.PutUint32(scratch[:4], uint32(len(r.RecipientPolicy)))
	raw = append(raw, scratch[:4]...)
	raw = append(raw, r.RecipientPolicy...)

	switch version {
	case outgoingAssetReplayVersionV3:
		raw = append(raw, r.TaprootAssetRoot[:]...)

	case outgoingAssetReplayVersionV4, outgoingAssetReplayVersionV5:
		if r.TaprootAssetRoot != nil {
			raw = append(raw, 1)
			raw = append(raw, r.TaprootAssetRoot[:]...)
		} else {
			raw = append(raw, 0)
		}
		binary.BigEndian.PutUint32(
			scratch[:4],
			uint32(
				len(r.CustomInputs),
			),
		)
		raw = append(raw, scratch[:4]...)
		for _, ci := range r.CustomInputs {
			raw = append(raw, ci.Outpoint.Hash[:]...)
			binary.BigEndian.PutUint32(
				scratch[:4], ci.Outpoint.Index,
			)
			raw = append(raw, scratch[:4]...)
			raw = append(raw, ci.SpendPathHash[:]...)
		}
		if version == outgoingAssetReplayVersionV5 {
			binary.BigEndian.PutUint64(
				scratch[:], r.RecipientCarrierSat,
			)
			raw = append(raw, scratch[:]...)
		}
	}

	return raw, nil
}

// DecodeOutgoingAssetReplayData decodes a v2, v3, v4, or v5 asset OOR replay
// proof.
func DecodeOutgoingAssetReplayData(raw []byte) (OutgoingAssetReplay, error) {
	var out OutgoingAssetReplay
	if len(raw) < outgoingAssetReplayHeaderSize+8 {
		return out, fmt.Errorf("asset outgoing replay proof is " +
			"truncated")
	}
	version := raw[0]
	if version != outgoingAssetReplayVersion &&
		version != outgoingAssetReplayVersionV3 &&
		version != outgoingAssetReplayVersionV4 &&
		version != outgoingAssetReplayVersionV5 {
		return out, fmt.Errorf("unknown asset outgoing replay proof "+
			"version: %d", version)
	}

	offset := 1
	out.OutputIndex = binary.BigEndian.Uint32(raw[offset:])
	offset += 4

	out.SelectedInputCount = binary.BigEndian.Uint32(raw[offset:])
	offset += 4

	out.AssetAmount = binary.BigEndian.Uint64(raw[offset:])
	offset += 8
	if out.AssetAmount == 0 {
		return OutgoingAssetReplay{}, fmt.Errorf("asset replay " +
			"amount must be positive")
	}

	out.AssetChangeAmount = binary.BigEndian.Uint64(raw[offset:])
	offset += 8

	senderChange := binary.BigEndian.Uint64(raw[offset:])
	offset += 8
	if senderChange > uint64(btcutil.MaxSatoshi) {
		return OutgoingAssetReplay{}, fmt.Errorf("invalid asset "+
			"replay sender BTC change %d", senderChange)
	}
	out.SenderBtcChangeSat = int64(senderChange)

	if len(raw)-offset < 4 {
		return OutgoingAssetReplay{}, fmt.Errorf("asset replay ref " +
			"length is truncated")
	}
	refLen := binary.BigEndian.Uint32(raw[offset:])
	offset += 4
	if refLen == 0 || refLen > maxOutgoingAssetRefSize ||
		uint32(len(raw)-offset) < refLen {
		return OutgoingAssetReplay{}, fmt.Errorf("invalid asset "+
			"replay ref length %d", refLen)
	}
	out.AssetRef = string(raw[offset : offset+int(refLen)])
	offset += int(refLen)

	if len(raw)-offset < 4 {
		return OutgoingAssetReplay{}, fmt.Errorf("asset replay " +
			"policy length is truncated")
	}
	policyLen := binary.BigEndian.Uint32(raw[offset:])
	offset += 4
	if policyLen == 0 || policyLen > maxOutgoingReplayPkScriptSize ||
		uint32(len(raw)-offset) < policyLen {
		return OutgoingAssetReplay{}, fmt.Errorf("invalid asset "+
			"replay policy length %d", policyLen)
	}
	out.RecipientPolicy = append(
		[]byte(nil), raw[offset:offset+int(policyLen)]...,
	)
	offset += int(policyLen)

	switch version {
	case outgoingAssetReplayVersionV3:
		if len(raw)-offset < chainhash.HashSize {
			return OutgoingAssetReplay{}, fmt.Errorf("asset " +
				"replay taproot asset root is truncated")
		}
		var root chainhash.Hash
		copy(root[:], raw[offset:offset+chainhash.HashSize])
		if root == (chainhash.Hash{}) {
			return OutgoingAssetReplay{}, fmt.Errorf("asset " +
				"replay taproot asset root must be non-zero")
		}
		out.TaprootAssetRoot = &root
		offset += chainhash.HashSize

	case outgoingAssetReplayVersionV4, outgoingAssetReplayVersionV5:
		var err error
		offset, err = decodeOutgoingAssetReplayV4Tail(raw, offset, &out)
		if err != nil {
			return OutgoingAssetReplay{}, err
		}
		if version == outgoingAssetReplayVersionV5 {
			if len(raw)-offset < 8 {
				return OutgoingAssetReplay{}, fmt.Errorf(
					"asset replay recipient carrier sat " +
						"is truncated")
			}
			carrier := binary.BigEndian.Uint64(raw[offset:])
			if carrier == 0 ||
				carrier > uint64(btcutil.MaxSatoshi) {
				return OutgoingAssetReplay{}, fmt.Errorf(
					"invalid asset replay recipient "+
						"carrier sat %d", carrier)
			}
			out.RecipientCarrierSat = carrier
			offset += 8
		}
	}

	if offset != len(raw) {
		return OutgoingAssetReplay{}, fmt.Errorf("asset outgoing "+
			"replay proof has %d trailing bytes", len(raw)-offset)
	}

	return out, nil
}

// decodeOutgoingAssetReplayV4Tail decodes the v4 optional root and explicit
// custom-input identities trailing the shared asset replay header.
func decodeOutgoingAssetReplayV4Tail(raw []byte, offset int,
	out *OutgoingAssetReplay) (int, error) {

	if len(raw)-offset < 1 {
		return 0, fmt.Errorf("asset replay root flag is truncated")
	}
	hasRoot := raw[offset]
	offset++
	switch hasRoot {
	case 0:
	case 1:
		if len(raw)-offset < chainhash.HashSize {
			return 0, fmt.Errorf("asset replay taproot asset " +
				"root is truncated")
		}
		var root chainhash.Hash
		copy(root[:], raw[offset:offset+chainhash.HashSize])
		if root == (chainhash.Hash{}) {
			return 0, fmt.Errorf("asset replay taproot asset " +
				"root must be non-zero")
		}
		out.TaprootAssetRoot = &root
		offset += chainhash.HashSize

	default:
		return 0, fmt.Errorf("invalid asset replay root flag %d",
			hasRoot)
	}

	if len(raw)-offset < 4 {
		return 0, fmt.Errorf("asset replay custom input count is " +
			"truncated")
	}
	count := binary.BigEndian.Uint32(raw[offset:])
	offset += 4
	if count > maxOutgoingReplayCustomInputs {
		return 0, fmt.Errorf("asset replay custom input count %d "+
			"exceeds limit %d", count,
			maxOutgoingReplayCustomInputs)
	}
	need := int(count) * outgoingAssetReplayCustomInputSize
	if len(raw)-offset < need {
		return 0, fmt.Errorf("asset replay custom inputs are truncated")
	}
	if count > 0 {
		out.CustomInputs = make(
			[]OutgoingAssetReplayCustomInput, count,
		)
	}
	for i := range out.CustomInputs {
		var entry OutgoingAssetReplayCustomInput
		copy(
			entry.Outpoint.Hash[:],
			raw[offset:offset+chainhash.HashSize],
		)
		offset += chainhash.HashSize
		entry.Outpoint.Index = binary.BigEndian.Uint32(raw[offset:])
		offset += 4
		copy(
			entry.SpendPathHash[:],
			raw[offset:offset+chainhash.HashSize],
		)
		offset += chainhash.HashSize
		out.CustomInputs[i] = entry
	}

	return offset, nil
}
