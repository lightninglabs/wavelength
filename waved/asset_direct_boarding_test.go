package waved

import (
	"context"
	"net/url"
	"testing"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	tapsdk "github.com/lightninglabs/tap-sdk"
	"github.com/lightninglabs/wavelength/lib/arkscript"
	"github.com/lightninglabs/wavelength/vtxo"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// TestNewAssetBoardingAddress checks that NewBoardingAddress validates
// admission and courier configuration, passes ARKNUMSKey and the boarding
// policy sibling to NewAddr, and reuses the stored address across calls.
func TestNewAssetBoardingAddress(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	f := newDepositFixture(t)

	// Invalid asset ref is rejected.
	_, err := f.service.NewBoardingAddress(ctx, "not-an-asset")
	require.Equal(t, codes.InvalidArgument, status.Code(err))

	// Unadmitted asset is rejected.
	otherRef := tapsdk.AssetRefFromAssetID(tapsdk.AssetID{0x99}).String()
	_, err = f.service.NewBoardingAddress(ctx, otherRef)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))

	// Missing courier is rejected.
	origCourier := f.service.courierAddr
	f.service.courierAddr = func() (*url.URL, error) { return nil, nil }
	_, err = f.service.NewBoardingAddress(ctx, f.assetRef)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	f.service.courierAddr = origCourier

	// Creating the boarding address passes ARKNUMSKey and the 2-leaf
	// boarding sibling to the backend and persists the record.
	addr1, err := f.service.NewBoardingAddress(ctx, f.assetRef)
	require.NoError(t, err)
	require.Equal(t, testBoardingAddr, addr1.Address)
	require.Equal(t, f.assetRef, addr1.AssetRef)
	require.Equal(t, testCourierAddr, addr1.ProofCourierAddr)
	require.EqualValues(t, 144, addr1.ExitDelay)
	require.Len(t, f.backend.newAddrReqs, 1)
	require.NotNil(t, f.backend.newAddrReqs[0].InternalKey)
	require.Equal(
		t, arkscript.ARKNUMSKey.SerializeCompressed(),
		f.backend.newAddrReqs[0].InternalKey.RawKeyBytes[:],
	)
	require.NotEmpty(t, f.backend.newAddrReqs[0].TapscriptSibling)

	// Calling again for the same asset & terms reuses the address without
	// calling NewAddr a second time.
	addr2, err := f.service.NewBoardingAddress(ctx, f.assetRef)
	require.NoError(t, err)
	require.Equal(t, addr1, addr2)
	require.Len(t, f.backend.newAddrReqs, 1)

	listed, err := f.service.ListBoardingAddresses(ctx)
	require.NoError(t, err)
	require.Len(t, listed, 1)
	require.Equal(t, addr1, listed[0])
}

// TestPrepareAssetVTXOUnrollDestination checks that Unroll requires a valid
// external Taproot Assets V2 destination address for asset VTXOs, rejects one
// for plain Bitcoin VTXOs, persists it in the asset journal, and rejects
// conflicting destinations on retry.
func TestPrepareAssetVTXOUnrollDestination(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	f := newDepositFixture(t)

	vtxoStore, _, _, _, _ := newSendOORTestStores(t)
	assetOp := wire.OutPoint{Hash: chainhash.Hash{0xaa}, Index: 0}
	btcOp := wire.OutPoint{Hash: chainhash.Hash{0xbb}, Index: 1}
	root := f.leafHash

	require.NoError(
		t,
		vtxoStore.SaveVTXO(
			ctx, &vtxo.Descriptor{
				Outpoint:                  assetOp,
				Amount:                    btcutil.Amount(330),
				PolicyTemplate:            f.template,
				PkScript:                  f.pkScript,
				ClientKey:                 f.ownerKey,
				OperatorKey:               f.operatorKey,
				RoundID:                   "round-1",
				CommitmentTxID:            chainhash.Hash{0x99},
				BatchExpiry:               10_000,
				RelativeExpiry:            144,
				CreatedHeight:             100,
				Status:                    vtxo.VTXOStatusLive,
				TaprootAssetRoot:          &root,
				TaprootAssetRef:           f.assetRef,
				TaprootAssetAmount:        600,
				TaprootAssetSealedPackage: []byte("sealed-pkg"),
			},
		),
	)
	require.NoError(
		t,
		vtxoStore.SaveVTXO(
			ctx, &vtxo.Descriptor{
				Outpoint:       btcOp,
				Amount:         btcutil.Amount(1_000),
				PolicyTemplate: f.template,
				PkScript:       f.pkScript,
				ClientKey:      f.ownerKey,
				OperatorKey:    f.operatorKey,
				RoundID:        "round-1",
				CommitmentTxID: chainhash.Hash{0x99},
				BatchExpiry:    10_000,
				RelativeExpiry: 144,
				CreatedHeight:  100,
				Status:         vtxo.VTXOStatusLive,
			},
		),
	)

	rpcServer := &RPCServer{
		server: &Server{
			vtxoStore: vtxoStore,
			assetClient: &fakeV2AddrDecoder{
				backend: f.backend,
			},
			assetJournal: f.journal,
		},
	}

	// Plain BTC VTXO without destination succeeds; with destination fails.
	require.NoError(t, rpcServer.prepareAssetVTXOUnrollDestination(
		ctx, btcOp.String(), "",
	))
	err := rpcServer.prepareAssetVTXOUnrollDestination(
		ctx, btcOp.String(), testExternalV2Dest,
	)
	require.Equal(t, codes.InvalidArgument, status.Code(err))

	// Asset VTXO without destination is refused.
	err = rpcServer.prepareAssetVTXOUnrollDestination(
		ctx, assetOp.String(), "",
	)
	require.Equal(t, codes.InvalidArgument, status.Code(err))

	// Asset VTXO with mismatched asset ref destination is refused.
	wrongDest := "taprt1qwrongasset"
	f.backend.decoded[wrongDest] = &tapsdk.Address{
		Encoded:        wrongDest,
		AssetRef:       tapsdk.AssetRefFromAssetID(tapsdk.AssetID{0x77}),
		AddressVersion: tapsdk.AddressVersionV2,
	}
	err = rpcServer.prepareAssetVTXOUnrollDestination(
		ctx, assetOp.String(), wrongDest,
	)
	require.Equal(t, codes.InvalidArgument, status.Code(err))

	// Valid V2 destination succeeds and persists in the asset journal.
	require.NoError(
		t,
		rpcServer.prepareAssetVTXOUnrollDestination(
			ctx, assetOp.String(), testExternalV2Dest,
		),
	)
	raw, err := f.journal.Load(ctx, vtxoClaimDestPrefix+assetOp.String())
	require.NoError(t, err)
	require.Equal(t, testExternalV2Dest, string(raw))

	// Retrying with the same destination is idempotent; a different
	// destination fails with AlreadyExists.
	require.NoError(
		t,
		rpcServer.prepareAssetVTXOUnrollDestination(
			ctx, assetOp.String(), testExternalV2Dest,
		),
	)
	otherValidDest := "taprt1qothervalidv2dest"
	f.backend.decoded[otherValidDest] = f.backend.decoded[testExternalV2Dest]
	err = rpcServer.prepareAssetVTXOUnrollDestination(
		ctx, assetOp.String(), otherValidDest,
	)
	require.Equal(t, codes.AlreadyExists, status.Code(err))
}

type fakeV2AddrDecoder struct {
	tapsdk.Client
	backend *fakeDepositBackend
}

func (d *fakeV2AddrDecoder) DecodeAddr(ctx context.Context, addr string) (
	*tapsdk.Address, error) {

	return d.backend.DecodeAddr(ctx, addr)
}
