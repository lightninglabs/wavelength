package db

import (
	"database/sql"
	"encoding/binary"
	"math"
	"os"
	"testing"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightninglabs/wavelength/db/sqlc"
	"github.com/lightninglabs/wavelength/lib/tree"
	"github.com/lightninglabs/wavelength/lib/types"
	"github.com/lightninglabs/wavelength/round"
	"github.com/stretchr/testify/require"
)

// TestRoundStoreOutputProvenance verifies the signature checkpoint preserves
// the accounting origin and refresh source of every requested output. The
// confirmation path uses the restored origin to emit the correct ledger legs.
func TestRoundStoreOutputProvenance(t *testing.T) {
	t.Parallel()

	for _, origin := range []types.VTXOOrigin{
		types.VTXOOriginUnknown,
		types.VTXOOriginRoundBoarding,
		types.VTXOOriginRoundRefresh,
		types.VTXOOriginRoundTransfer,
		types.VTXOOriginAutoRefresh,
	} {
		t.Run(origin.String(), func(t *testing.T) {
			t.Parallel()

			store, _ := newRoundStoreForTest(t)
			r := createTestRound(t, testRoundIDDB(origin.String()))
			owned := createTestClientVTXO(t, r.RoundID, 1)
			for i := range 3 {
				request := types.VTXORequest{
					Amount:         owned.Amount,
					PolicyTemplate: owned.PolicyTemplate,
					OwnerKey:       owned.OwnerKey,
					Origin:         origin,
				}
				if origin == types.VTXOOriginRoundRefresh ||
					origin == types.VTXOOriginAutoRefresh {

					source := &wire.OutPoint{
						Hash: chainhash.Hash{
							byte(i + 1),
						},
						Index: uint32(i),
					}
					if i == 2 {
						source.Index = math.MaxUint32
					}
					request.RefreshSourceOutpoint = source
				}
				r.Intents.VTXOs = append(
					r.Intents.VTXOs, request,
				)
			}

			state := &round.InputSigSentState{
				RoundID: r.RoundID,
				Intents: r.Intents,
				ClientTrees: make(
					map[round.SignerKey]*tree.Tree,
				),
			}
			require.NoError(
				t,
				store.CommitState(
					t.Context(), r, state,
				),
			)

			_, restored, err := store.FetchState(
				t.Context(), r.RoundID,
			)
			require.NoError(t, err)
			checkpoint, ok := restored.(*round.InputSigSentState)
			require.True(t, ok)
			require.Len(t, checkpoint.Intents.VTXOs, 3)
			for i, request := range checkpoint.Intents.VTXOs {
				require.Equal(t, origin, request.Origin)
				want := r.Intents.VTXOs[i].RefreshSourceOutpoint
				require.Equal(
					t, want, request.RefreshSourceOutpoint,
				)
			}
		})
	}
}

// TestRoundStoreAssetRequests verifies the signature checkpoint keeps the asset
// each requested output carries, across the full uint64 amount range, for
// boarding and refresh rounds alike, next to a Bitcoin change output of the
// same round. A round restored between checkpoint and confirmation matches the
// confirmed tree's asset leaves against these fields, and refuses an asset leaf
// whose request reads as Bitcoin.
func TestRoundStoreAssetRequests(t *testing.T) {
	t.Parallel()

	const assetRef = "asset-ref"
	for _, origin := range []types.VTXOOrigin{
		types.VTXOOriginRoundBoarding,
		types.VTXOOriginRoundRefresh,
	} {
		t.Run(origin.String(), func(t *testing.T) {
			t.Parallel()

			store, _ := newRoundStoreForTest(t)
			r := createTestRound(t, testRoundIDDB(origin.String()))
			owned := createTestClientVTXO(t, r.RoundID, 1)
			r.Intents.VTXOs = []types.VTXORequest{{
				Amount:         330,
				FixedAmount:    true,
				AssetRef:       assetRef,
				AssetAmount:    math.MaxUint64,
				PolicyTemplate: owned.PolicyTemplate,
				OwnerKey:       owned.OwnerKey,
				Origin:         origin,
			}, {
				Amount:         owned.Amount,
				IsChange:       true,
				PolicyTemplate: owned.PolicyTemplate,
				OwnerKey:       owned.OwnerKey,
				Origin:         origin,
			}}

			state := &round.InputSigSentState{
				RoundID: r.RoundID,
				Intents: r.Intents,
				ClientTrees: make(
					map[round.SignerKey]*tree.Tree,
				),
			}
			require.NoError(
				t,
				store.CommitState(
					t.Context(), r, state,
				),
			)

			_, restored, err := store.FetchState(
				t.Context(), r.RoundID,
			)
			require.NoError(t, err)
			checkpoint, ok := restored.(*round.InputSigSentState)
			require.True(t, ok)
			require.Len(t, checkpoint.Intents.VTXOs, 2)

			asset := checkpoint.Intents.VTXOs[0]
			require.Equal(t, assetRef, asset.AssetRef)
			require.Equal(
				t, uint64(math.MaxUint64), asset.AssetAmount,
			)
			change := checkpoint.Intents.VTXOs[1]
			require.Empty(t, change.AssetRef)
			require.Zero(t, change.AssetAmount)
		})
	}
}

// TestRoundOutputProvenanceMigration preserves legacy requests without
// inventing their origin or refresh pairing, including a down/up cycle.
func TestRoundOutputProvenanceMigration(t *testing.T) {
	t.Parallel()

	database := NewTestDBWithVersion(t, 23)
	fixture, err := os.ReadFile(
		"testdata/round_output_provenance_legacy.sql",
	)
	require.NoError(t, err)
	_, err = database.ExecContext(
		t.Context(),
		transformByteLiterals(
			t, database.BaseDB, string(fixture),
		),
	)
	require.NoError(t, err)

	for range 2 {
		require.NoError(t, database.ExecuteMigrations(TargetLatest))
		rows, err := database.GetRoundVtxoRequests(
			t.Context(),
			"00000000-0000-0000-0000-000000000024",
		)
		require.NoError(t, err)
		require.Len(t, rows, 1)
		require.EqualValues(t, 12_000, rows[0].Amount)
		require.Equal(t, []byte{0x51, 0x20, 0x01}, rows[0].PkScript)
		require.EqualValues(t, types.VTXOOriginUnknown, rows[0].Origin)
		require.Empty(t, rows[0].RefreshSourceHash)
		require.False(t, rows[0].RefreshSourceIndex.Valid)
		require.NoError(
			t,
			database.ExecuteMigrations(
				TargetVersion(23),
			),
		)
	}
}

// TestRoundVTXORequestAssetMigration checks that requests stored before the
// asset columns read as Bitcoin requests, that the columns hold the full
// uint64 range, and that a down/up cycle keeps the legacy rows.
func TestRoundVTXORequestAssetMigration(t *testing.T) {
	t.Parallel()

	const roundID = "00000000-0000-0000-0000-000000000024"
	database := NewTestDBWithVersion(t, 42)
	fixture, err := os.ReadFile(
		"testdata/round_output_provenance_legacy.sql",
	)
	require.NoError(t, err)
	_, err = database.ExecContext(
		t.Context(),
		transformByteLiterals(
			t, database.BaseDB, string(fixture),
		),
	)
	require.NoError(t, err)

	amount := make([]byte, 8)
	binary.BigEndian.PutUint64(amount, math.MaxUint64)
	for range 2 {
		require.NoError(t, database.ExecuteMigrations(TargetLatest))
		rows, err := database.GetRoundVtxoRequests(
			t.Context(), roundID,
		)
		require.NoError(t, err)
		require.Len(t, rows, 1)
		require.False(t, rows[0].AssetRef.Valid)
		require.Nil(t, rows[0].AssetAmount)

		// An asset request stores its full amount, and the columns
		// are set together or not at all.
		params := sqlc.InsertRoundVtxoRequestParams{
			RoundID:      roundID,
			RequestIndex: 1,
			Amount:       330,
			PkScript: []byte{
				0x51,
				0x20,
				0x02,
			},
			Expiry: 144,
			ClientPubkey: []byte{
				0x02,
				0x01,
				0x01,
			},
			OperatorPubkey: []byte{
				0x02,
				0x01,
				0x02,
			},
			AssetRef: sql.NullString{
				String: "asset-ref",
				Valid:  true,
			},
		}
		require.Error(
			t,
			database.InsertRoundVtxoRequest(
				t.Context(), params,
			),
		)
		params.AssetAmount = amount[:4]
		require.Error(
			t,
			database.InsertRoundVtxoRequest(
				t.Context(), params,
			),
		)
		params.AssetAmount = amount
		require.NoError(
			t,
			database.InsertRoundVtxoRequest(
				t.Context(), params,
			),
		)
		rows, err = database.GetRoundVtxoRequests(t.Context(), roundID)
		require.NoError(t, err)
		require.Len(t, rows, 2)
		require.Equal(t, "asset-ref", rows[1].AssetRef.String)
		require.Equal(t, amount, rows[1].AssetAmount)

		require.NoError(
			t,
			database.ExecuteMigrations(
				TargetVersion(42),
			),
		)
		_, err = database.ExecContext(
			t.Context(), transformByteLiterals(
				t, database.BaseDB, "DELETE FROM "+
					"round_vtxo_requests WHERE "+
					"request_index = 1",
			),
		)
		require.NoError(t, err)
	}
}
