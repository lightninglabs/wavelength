package tapassets

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	tapsdk "github.com/lightninglabs/tap-sdk"
	"github.com/lightninglabs/tap-sdk/customanchor"
	"github.com/lightninglabs/wavelength/lib/arkscript"
	"github.com/lightningnetwork/lnd/keychain"
)

const (
	directBoardingDigestDomain = "wavelength/assets/direct-boarding/v1"

	// onboardingDustFloorSat is the minimum Taproot carrier output value
	// accepted by Taproot Assets claims and onboarding anchors.
	onboardingDustFloorSat = uint64(330)
)

// OnboardingKeyDeriver returns the next wallet-owned standard VTXO key.
type OnboardingKeyDeriver func(context.Context) (*keychain.KeyDescriptor, error)

// directBoardingAddrClient is the slice of tap-sdk.Client that creates
// composed Taproot Assets V2 boarding addresses.
type directBoardingAddrClient interface {
	NewAddr(context.Context,
		*tapsdk.NewAddressRequest) (*tapsdk.Address, error)
}

// DirectBoardingAddressRequest describes the Ark boarding policy and asset
// identity to embed in a direct V2 boarding address.
type DirectBoardingAddressRequest struct {
	// AssetRef is the asset ID or group key of the asset to board.
	AssetRef string

	// OwnerKey is the user's boarding key for the collaborative and exit
	// tapscript leaves.
	OwnerKey keychain.KeyDescriptor

	// OperatorKey is the Ark operator's public key for the collaborative
	// tapscript leaf.
	OperatorKey *btcec.PublicKey

	// ExitDelay is the CSV relative timelock (in blocks) for the owner's
	// unilateral exit leaf.
	ExitDelay uint32

	// ProofCourierAddr optionally overrides the asset backend's default
	// proof courier address.
	ProofCourierAddr string
}

// DirectBoardingAddressResult is a created Taproot Assets V2 address whose
// anchor output directly commits to the Ark boarding policy beside the
// Taproot Asset tree.
type DirectBoardingAddressResult struct {
	Address          string
	AssetRef         string
	ProofCourierAddr string
	PolicyTemplate   []byte
	TapscriptSibling []byte
	OwnerKey         keychain.KeyDescriptor
	OperatorKey      *btcec.PublicKey
	ExitDelay        uint32
}

// BuildDirectBoardingTapscriptSibling encodes the standard 2-leaf Ark
// boarding policy (collaborative 2-of-2 + CSV unilateral exit) into both its
// canonical policy template and its serialized Taproot Assets
// TapscriptPreimage sibling bytes.
func BuildDirectBoardingTapscriptSibling(ownerKey, operatorKey *btcec.PublicKey,
	exitDelay uint32) ([]byte, []byte, error) {

	if ownerKey == nil {
		return nil, nil, fmt.Errorf("boarding owner key is required")
	}
	if operatorKey == nil {
		return nil, nil, fmt.Errorf("boarding operator key is required")
	}
	if exitDelay == 0 {
		return nil, nil, fmt.Errorf("boarding exit delay is required")
	}

	policyTemplate, err := arkscript.EncodeStandardVTXOTemplate(
		ownerKey, operatorKey, exitDelay,
	)
	if err != nil {
		return nil, nil, fmt.Errorf("encode boarding policy: %w", err)
	}
	template, err := arkscript.DecodePolicyTemplate(policyTemplate)
	if err != nil {
		return nil, nil, fmt.Errorf("decode boarding policy: %w", err)
	}
	policy, err := template.Compile()
	if err != nil {
		return nil, nil, fmt.Errorf("compile boarding policy: %w", err)
	}

	leaves := make([]txscript.TapLeaf, len(policy.Leaves))
	for idx := range policy.Leaves {
		leaves[idx] = policy.Leaves[idx].Leaf
	}

	plan, err := anchorPlan(&arkscript.ARKNUMSKey, leaves)
	if err != nil {
		return nil, nil, fmt.Errorf("build boarding anchor plan: %w",
			err)
	}
	sibling, err := customanchor.EncodeTapscriptSibling(plan.Tapscript)
	if err != nil {
		return nil, nil, fmt.Errorf("encode boarding tapscript "+
			"sibling: %w", err)
	}
	if len(sibling) == 0 {
		return nil, nil, fmt.Errorf("encoded boarding tapscript " +
			"sibling is empty")
	}

	return policyTemplate, sibling, nil
}

// NewDirectBoardingAddress creates a Taproot Assets V2 address whose anchor
// internal key is ARKNUMSKey and whose tapscript sibling is the 2-leaf Ark
// boarding policy. Any stock tapd or litd wallet paying this address creates a
// confirmed boarding output directly in one L1 transaction.
func NewDirectBoardingAddress(ctx context.Context,
	client directBoardingAddrClient,
	req *DirectBoardingAddressRequest) (*DirectBoardingAddressResult,
	error) {

	if client == nil {
		return nil, fmt.Errorf("asset backend client is required")
	}
	if req == nil {
		return nil, fmt.Errorf("direct boarding address request is " +
			"required")
	}
	ref, err := tapsdk.ParseAssetRef(req.AssetRef)
	if err != nil {
		return nil, fmt.Errorf("parse asset ref: %w", err)
	}
	if req.OwnerKey.PubKey == nil {
		return nil, fmt.Errorf("boarding owner key is required")
	}

	policyTemplate, sibling, err := BuildDirectBoardingTapscriptSibling(
		req.OwnerKey.PubKey, req.OperatorKey, req.ExitDelay,
	)
	if err != nil {
		return nil, err
	}

	numsPub, err := tapsdk.ParsePubKey(
		arkscript.ARKNUMSKey.SerializeCompressed(),
	)
	if err != nil {
		return nil, fmt.Errorf("parse Ark NUMS key: %w", err)
	}

	addrVersion := tapsdk.AddressVersionV2
	addr, err := client.NewAddr(ctx, &tapsdk.NewAddressRequest{
		AssetRef:         ref,
		Amount:           0,
		AddressVersion:   &addrVersion,
		ProofCourierAddr: req.ProofCourierAddr,
		InternalKey: &tapsdk.KeyDescriptor{
			RawKeyBytes: numsPub,
		},
		TapscriptSibling: sibling,
	})
	if err != nil {
		return nil, fmt.Errorf("create direct boarding V2 address: %w",
			err)
	}
	if addr == nil || addr.Encoded == "" {
		return nil, fmt.Errorf("asset backend returned an empty " +
			"boarding address")
	}

	return &DirectBoardingAddressResult{
		Address:          addr.Encoded,
		AssetRef:         addr.AssetRef.String(),
		ProofCourierAddr: addr.ProofCourierAddr,
		PolicyTemplate:   policyTemplate,
		TapscriptSibling: sibling,
		OwnerKey:         req.OwnerKey,
		OperatorKey:      req.OperatorKey,
		ExitDelay:        req.ExitDelay,
	}, nil
}

// DirectBoardingAddressDigest returns a deterministic non-zero 32-byte digest
// scoping a direct V2 boarding deposit outpoint.
func DirectBoardingAddressDigest(outpoint wire.OutPoint) [32]byte {
	h := sha256.New()
	h.Write([]byte(directBoardingDigestDomain))
	h.Write(outpoint.Hash[:])

	var idx [4]byte
	binary.BigEndian.PutUint32(idx[:], outpoint.Index)
	h.Write(idx[:])

	var digest [32]byte
	copy(digest[:], h.Sum(nil))

	return digest
}
