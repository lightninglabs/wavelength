package db

import (
	"os"
	"testing"

	"github.com/lightninglabs/wavelength/db/sqlc"
	"github.com/stretchr/testify/require"
)

// TestExitReceiptMigration checks both histories at version 32. The earlier
// wallet SDK stored receipts there, while main created asset address tables.
func TestExitReceiptMigration(t *testing.T) {
	legacyDDL := []string{
		"sqlc/migrations/000032_asset_engine_addresses.down.sql",
		"testdata/exit_batch_receipts_legacy.sql",
	}
	for _, legacy := range []bool{false, true} {
		name := "asset addresses"
		if legacy {
			name = "existing receipts"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			store := NewTestSqliteDBWithVersion(t, 32)
			q := store.Queries
			request := sqlc.ResolveExitBatchRequestParams{
				RequestID: "existing-request",
				Receipt:   []byte("admitted"),
			}

			if legacy {
				// Recreate the alternate schema without
				// changing the migration version recorded by
				// the driver.
				for _, path := range legacyDDL {
					ddl, err := os.ReadFile(path)
					require.NoError(t, err)
					_, err = store.ExecContext(
						ctx, string(ddl),
					)
					require.NoError(t, err)
				}
				_, err := q.ResolveExitBatchRequest(
					ctx, request,
				)
				require.NoError(t, err)
			}

			err := store.ExecuteMigrations(TargetLatest)
			require.NoError(t, err)
			_, err = q.ListAssetEngineAddresses(ctx)
			require.NoError(t, err)
			_, err = q.ListAssetEngineReceives(ctx)
			require.NoError(t, err)

			// A resolve after upgrade must preserve any decision
			// the old wallet already committed.
			request.Receipt = []byte("closed")
			got, err := q.ResolveExitBatchRequest(ctx, request)
			require.NoError(t, err)
			if legacy {
				require.Equal(t, "admitted", string(got))
			} else {
				require.Equal(t, "closed", string(got))
			}
		})
	}
}
