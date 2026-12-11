-- VTXO status and lifecycle queries.
-- These queries support the vtxo.VTXOStore interface for VTXO lifecycle
-- management, including status transitions and forfeit transaction tracking.

-- name: ListVTXOsByStatus :many
-- ListVTXOsByStatus returns all VTXOs with the specified status. It also
-- LEFT JOINs the round that forfeited each VTXO (via forfeit_round_id) so a
-- FORFEITING or FORFEITED VTXO can surface the settling commitment txid and
-- its confirmation height. A positive height on a FORFEITING row closes the
-- restart gap between round finalization and VTXO notification. The join
-- columns are NULL whenever the forfeit round is unknown, so consumers must
-- treat them as optional.
--
-- FinalizeRound records its wall-clock time in last_update_time. Only expose
-- it for a confirmed round so a checkpoint's write time cannot be reported
-- as a settlement.
--
-- settlement_fee_sat is the TOTAL operator fee the client's ledger booked for
-- the forfeit round (boarding_fee_paid + refresh_fee_paid, joined via the
-- round_uuid TEXT mirror of the ledger's BLOB round_id). Every VTXO forfeited
-- in the same round reports the same round-level figure — consumers must not
-- sum it across VTXOs. Zero when the forfeit round is unknown or its fee rows
-- are absent (e.g. rows written before the round_uuid backfill ran).
--
-- The fee lookup is a correlated scalar subquery rather than a grouped join:
-- the planner then resolves it as a per-row probe of the
-- idx_client_ledger_round_uuid index for the (few) forfeited rows that carry
-- a forfeit_round_id, instead of aggregating every fee row in the ledger on
-- every call.
SELECT sqlc.embed(vtxos),
    rounds.commitment_txid AS settlement_txid,
    rounds.confirmation_height AS settlement_height,
    CAST(CASE WHEN rounds.status = 'confirmed' AND rounds.confirmation_height > 0
        THEN rounds.last_update_time ELSE 0 END AS BIGINT) AS settlement_confirmed_at_unix,
    CAST(COALESCE((
        SELECT SUM(le.amount_sat)
        FROM ledger_entries AS le
        WHERE le.round_uuid = vtxos.forfeit_round_id
          AND le.event_type IN ('boarding_fee_paid', 'refresh_fee_paid')
    ), 0) AS BIGINT) AS settlement_fee_sat
FROM vtxos
LEFT JOIN rounds ON vtxos.forfeit_round_id = rounds.round_id
WHERE vtxos.status = $1
ORDER BY vtxos.creation_time DESC;

-- name: ListVTXOSelectionCandidatesByStatus :many
-- ListVTXOSelectionCandidatesByStatus returns the lightweight projection coin
-- selection runs on: outpoint, amount, and pkScript. Selection happens on
-- every payment and only needs these three fields, so this avoids decoding
-- full descriptors (pubkey parsing, taproot script reconstruction, policy
-- template decode) and the batched ancestry-path query on the hot path.
-- Asset carriers cannot fund Bitcoin payments and are excluded here.
SELECT outpoint_hash, outpoint_index, amount, pk_script
FROM vtxos
WHERE status = $1 AND taproot_asset_root IS NULL
ORDER BY creation_time DESC;

-- name: SumVTXOAmountsByStatus :many
-- SumVTXOAmountsByStatus returns the VTXO count and total amount per status.
-- It backs the scrape-time inventory gauges, which only need these two
-- figures, so it avoids decoding full descriptors for every row on every
-- scrape. Unlike SumUnspentVTXOAmountsByStatus it does not filter on the
-- spent flag: the gauges count every row in a status, matching
-- ListVTXOsByStatus.
SELECT status,
       CAST(COUNT(*) AS BIGINT) AS vtxo_count,
       CAST(COALESCE(SUM(amount), 0) AS BIGINT) AS amount_sat
FROM vtxos
GROUP BY status
ORDER BY status;

-- name: ListLiveVTXOs :many
-- ListLiveVTXOs returns all VTXOs that are not in a terminal state.
-- Terminal states are: Forfeited (3), Spent (4), UnilateralExit (5),
-- Failed (6).
-- Non-terminal states: Live (0), PendingForfeit (1), Forfeiting (2),
-- Spending (7).
-- This is used during startup to recover active VTXO actors.
-- Also filter on spent = FALSE to handle VTXOs marked spent via the earlier
-- flag before the status field was introduced.
SELECT * FROM vtxos
WHERE (status < 3 OR status = 7) AND spent = FALSE
ORDER BY creation_time DESC;

-- name: ListRecoverableVTXOs :many
-- ListRecoverableVTXOs returns every VTXO whose actor must be restored at
-- startup: the non-terminal set of ListLiveVTXOs plus Expired (8).
--
-- Expired is deliberately absent from ListLiveVTXOs, which feeds spendable
-- balance and refresh estimation, because an expired VTXO holds no spendable
-- value until it has been reissued. Its actor still has to exist though: the
-- value is recoverable by forfeiting the VTXO in an ordinary round, and the
-- actor is what holds the descriptor and signing material that forfeit needs.
SELECT * FROM vtxos
WHERE (status < 3 OR status = 7 OR status = 8) AND spent = FALSE
ORDER BY creation_time DESC;

-- name: UpdateVTXOStatus :exec
-- UpdateVTXOStatus atomically updates a VTXO's status. This is the primary
-- method for state transitions that don't require additional data.
UPDATE vtxos
SET status = $3,
    -- Keep spent flag in sync when status transitions to Spent (4).
    -- We intentionally do not clear spent once set.
    spent = CASE WHEN $3 = 4 THEN TRUE ELSE spent END,
    last_update_time = $4
WHERE outpoint_hash = $1 AND outpoint_index = $2;

-- name: RepairVTXOCreatedHeight :execrows
-- Repair only the creation height against the authenticated expiry and the
-- observed old height. Accept the replacement height too for idempotent retry.
UPDATE vtxos
SET created_height = $3,
    last_update_time = $6
WHERE outpoint_hash = $1 AND outpoint_index = $2
    AND batch_expiry = $4
    AND (created_height = $5 OR created_height = $3);

-- name: SetRecoveryOnlyVTXORelativeExpiry :execrows
-- Selects the exact final-spend delay for an application-owned recovery row.
-- Ordinary wallet VTXOs can never be modified through this query.
UPDATE vtxos
SET expiry = $3,
    last_update_time = $4
WHERE outpoint_hash = $1 AND outpoint_index = $2 AND status = 9;

-- name: MarkVTXOForfeiting :exec
-- MarkVTXOForfeiting transitions a VTXO to Forfeiting status and persists
-- the forfeit round ID and transaction for crash recovery. Called when
-- entering the forfeit flow.
UPDATE vtxos
SET status = 2, -- Forfeiting
    forfeit_round_id = $3,
    forfeit_tx = $4,
    last_update_time = $5
WHERE outpoint_hash = $1 AND outpoint_index = $2;

-- name: ListForfeitingVTXOsByRound :many
-- ListForfeitingVTXOsByRound returns the outpoint and amount of every VTXO
-- sitting in Forfeiting status whose forfeit reservation is bound to the
-- given round. Used during restart recovery to rebuild a reloaded round's
-- forfeit set, so the status-reconcile release path has real outpoints to
-- return to Live rather than the empty in-memory set the crash discarded.
SELECT outpoint_hash, outpoint_index, amount
FROM vtxos
WHERE status = 2 -- Forfeiting
  AND forfeit_round_id = $1;

-- name: GetVTXOForfeitTx :one
-- GetVTXOForfeitTx retrieves the persisted forfeit transaction for a VTXO.
-- Used during recovery to restore the ForfeitingState with its tx.
SELECT forfeit_tx, forfeit_round_id FROM vtxos
WHERE outpoint_hash = $1 AND outpoint_index = $2;

-- name: MarkVTXOForfeited :exec
-- MarkVTXOForfeited marks a VTXO as forfeited and records the forfeit
-- transaction ID and replacement VTXO outpoint. Called when the new round's
-- commitment transaction confirms.
UPDATE vtxos
SET status = 3, -- Forfeited
    forfeit_txid = $3,
    replaced_by_hash = $4,
    replaced_by_index = $5,
    last_update_time = $6
WHERE outpoint_hash = $1 AND outpoint_index = $2;

-- name: DeleteVTXO :exec
-- DeleteVTXO removes a VTXO from storage. Used for cleanup after terminal
-- states are reached and the VTXO is no longer needed.
DELETE FROM vtxos
WHERE outpoint_hash = $1 AND outpoint_index = $2;

-- name: GetVTXOReplacement :one
-- GetVTXOReplacement retrieves the replacement VTXO outpoint for a forfeited
-- VTXO. Returns NULL if not forfeited or no replacement recorded.
SELECT replaced_by_hash, replaced_by_index FROM vtxos
WHERE outpoint_hash = $1 AND outpoint_index = $2;

-- name: CountVTXOsByStatus :one
-- CountVTXOsByStatus returns the count of VTXOs with the specified status.
SELECT COUNT(*) FROM vtxos WHERE status = $1;

-- name: VTXOMaintenanceCeiling :one
-- VTXOMaintenanceCeiling captures a finite outpoint range without decoding
-- descriptors or ancestry. The primary key provides the ordering.
SELECT outpoint_hash, outpoint_index FROM vtxos
ORDER BY outpoint_hash DESC, outpoint_index DESC
LIMIT 1;

-- name: ListVTXOMaintenancePage :many
-- ListVTXOMaintenancePage scans primary-key identities only. Status filtering
-- happens at the live manager, avoiding an unindexed historical-status scan.
SELECT outpoint_hash, outpoint_index FROM vtxos
WHERE (outpoint_hash, outpoint_index) >
      (sqlc.arg(after_hash), CAST(sqlc.arg(after_index) AS INTEGER))
  AND (outpoint_hash, outpoint_index) <=
      (sqlc.arg(through_hash), CAST(sqlc.arg(through_index) AS INTEGER))
ORDER BY outpoint_hash, outpoint_index
LIMIT sqlc.arg(limit_count);

-- name: PutManualExitOptions :exec
INSERT INTO vtxo_manual_exit_options (
    outpoint_hash, outpoint_index, sweep_script, fee_rate_sat_per_vbyte
) VALUES ($1, $2, $3, $4)
ON CONFLICT (outpoint_hash, outpoint_index) DO UPDATE SET
    sweep_script = EXCLUDED.sweep_script,
    fee_rate_sat_per_vbyte = EXCLUDED.fee_rate_sat_per_vbyte;

-- name: GetManualExitOptions :one
SELECT sweep_script, fee_rate_sat_per_vbyte FROM vtxo_manual_exit_options
WHERE outpoint_hash = $1 AND outpoint_index = $2;

-- name: DeleteManualExitOptions :exec
DELETE FROM vtxo_manual_exit_options
WHERE outpoint_hash = $1 AND outpoint_index = $2;
