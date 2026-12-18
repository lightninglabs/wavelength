-- Round queries.

-- name: InsertRound :exec
INSERT INTO rounds (
    round_id, confirmation_height, confirmation_block_hash, commitment_tx,
    commitment_txid, vtxt_tree, status, creation_time, last_update_time,
    start_height, flow_version, sweep_delay
) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
ON CONFLICT (round_id) DO UPDATE SET
    confirmation_height = COALESCE(excluded.confirmation_height, rounds.confirmation_height),
    confirmation_block_hash = COALESCE(excluded.confirmation_block_hash, rounds.confirmation_block_hash),
    commitment_tx = COALESCE(excluded.commitment_tx, rounds.commitment_tx),
    commitment_txid = COALESCE(excluded.commitment_txid, rounds.commitment_txid),
    vtxt_tree = COALESCE(excluded.vtxt_tree, rounds.vtxt_tree),
    status = excluded.status,
    last_update_time = excluded.last_update_time,
    -- The sweep delay is fixed for the life of a round, so a later
    -- checkpoint must never clear a value an earlier one recorded. Only
    -- adopt the incoming value when it is actually set.
    sweep_delay = CASE
        WHEN excluded.sweep_delay > 0 THEN excluded.sweep_delay
        ELSE rounds.sweep_delay
    END;

-- name: GetRound :one
SELECT * FROM rounds WHERE round_id = $1;

-- name: GetRoundByCommitmentTxid :one
SELECT * FROM rounds WHERE commitment_txid = $1;

-- name: ListActiveRounds :many
SELECT * FROM rounds WHERE status = 'input_sig_sent' ORDER BY creation_time ASC;

-- name: ListRoundsByStatus :many
SELECT * FROM rounds WHERE status = $1 ORDER BY creation_time DESC;

-- name: ListRoundsPaginated :many
-- ListRoundsPaginated returns rounds ordered by round_id with cursor-
-- based pagination. When cursor is empty, returns from the beginning.
SELECT * FROM rounds
WHERE (sqlc.arg(cursor) = '' OR round_id > sqlc.arg(cursor))
  AND (sqlc.arg(status_filter) = '' OR status = sqlc.arg(status_filter))
  AND (sqlc.arg(created_after) = 0 OR creation_time >= sqlc.arg(created_after))
  AND (sqlc.arg(created_before) = 0 OR creation_time <= sqlc.arg(created_before))
ORDER BY round_id ASC
LIMIT sqlc.arg(limit_count);

-- name: UpdateRoundStatus :exec
UPDATE rounds
SET status = $2, last_update_time = $3
WHERE round_id = $1;

-- name: FinalizeRound :exec
UPDATE rounds
SET status = 'confirmed',
    commitment_txid = $2,
    confirmation_height = $3,
    confirmation_block_hash = $4,
    last_update_time = $5
WHERE round_id = $1;

-- name: FailRound :execrows
-- Retires a checkpointed round whose fate is known to be dead. Moving the row
-- out of 'input_sig_sent' is what stops ListActiveRounds re-hydrating it on
-- every start.
--
-- The status guard is load-bearing, not defensive: it is what makes the
-- retirement unable to touch a round whose commitment confirmed. Only a round
-- still sitting at the checkpoint can be retired, so a stale or misrouted call
-- against a confirmed round reports zero rows and the caller leaves its
-- deposits alone.
UPDATE rounds
SET status = 'failed',
    last_update_time = $2
WHERE round_id = $1 AND status = 'input_sig_sent';

-- name: RevertRoundAdoptedBoardingIntents :exec
-- Returns every boarding intent adopted by one dead round to 'confirmed'. The
-- commitment never broadcast, so the UTXO is exactly as it was before the
-- round: re-boardable, and sweepable again.
--
-- Two guards. The 'adopted' predicate means a sweep that has already moved an
-- intent on is never clobbered. The EXISTS binds the revert to intents this
-- round actually adopted, so a round can never release a deposit another round
-- has since taken.
UPDATE boarding_intents
SET status = 'confirmed', last_update_time = $2
WHERE status = 'adopted'
  AND EXISTS (
    SELECT 1 FROM round_boarding_intents rbi
    WHERE rbi.round_id = $1
      AND rbi.outpoint_hash = boarding_intents.outpoint_hash
      AND rbi.outpoint_index = boarding_intents.outpoint_index
  );

-- Round boarding intents queries.

-- name: InsertRoundBoardingIntent :exec
INSERT INTO round_boarding_intents (
    round_id, outpoint_hash, outpoint_index, client_key, operator_key,
    exit_delay, policy_template, tx_proof, input_index, input_signature
) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
ON CONFLICT (round_id, outpoint_hash, outpoint_index) DO UPDATE SET
    input_index = COALESCE(excluded.input_index, round_boarding_intents.input_index),
    input_signature = COALESCE(excluded.input_signature, round_boarding_intents.input_signature);

-- name: GetRoundBoardingIntents :many
SELECT * FROM round_boarding_intents WHERE round_id = $1;

-- name: UpdateRoundBoardingIntentSignature :exec
UPDATE round_boarding_intents
SET input_signature = $4, input_index = $5
WHERE round_id = $1 AND outpoint_hash = $2 AND outpoint_index = $3;

-- Round VTXO request queries.

-- name: InsertRoundVtxoRequest :exec
INSERT INTO round_vtxo_requests (
    round_id, request_index, amount, pk_script, expiry, policy_template,
    client_pubkey, operator_pubkey, owner_key_id, signing_key_id,
    origin, refresh_source_hash, refresh_source_index, asset_ref,
    asset_amount
) VALUES (
    $1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15
)
    ON CONFLICT (round_id, request_index) DO NOTHING;

-- name: GetRoundVtxoRequests :many
SELECT * FROM round_vtxo_requests
WHERE round_id = $1
ORDER BY request_index ASC;

-- Client trees queries.

-- name: InsertRoundClientTree :exec
INSERT INTO round_client_trees (round_id, client_key, tree_data)
VALUES ($1, $2, $3)
ON CONFLICT (round_id, client_key) DO UPDATE
SET tree_data = excluded.tree_data;

-- name: GetRoundClientTrees :many
SELECT * FROM round_client_trees WHERE round_id = $1;

-- name: GetRoundClientTree :one
SELECT * FROM round_client_trees
WHERE round_id = $1 AND client_key = $2;

-- Client tree txids queries.

-- name: InsertClientTreeTxid :exec
INSERT INTO client_tree_txids (txid, round_id, client_key, tree_level, output_index)
VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (txid, round_id, client_key) DO NOTHING;

-- name: GetClientTreeByTxid :one
SELECT t.* FROM round_client_trees t
JOIN client_tree_txids idx ON t.round_id = idx.round_id AND t.client_key = idx.client_key
WHERE idx.txid = $1;

-- name: GetClientTreeTxidInfo :one
SELECT * FROM client_tree_txids WHERE txid = $1;

-- name: GetClientTreeTxids :many
SELECT txid, tree_level, output_index FROM client_tree_txids
WHERE round_id = $1 AND client_key = $2
ORDER BY tree_level ASC;

-- name: DeleteClientTreeTxids :exec
DELETE FROM client_tree_txids WHERE round_id = $1 AND client_key = $2;

-- VTXO queries.

-- name: InsertVTXO :exec
-- InsertVTXO creates or updates a VTXO. On conflict, richer semantic and
-- metadata fields from the later insert win when present. This allows the
-- round store to create the initial row and the VTXO manager to heal it with
-- the finalized descriptor (policy template, key material, batch metadata).
INSERT INTO vtxos (
    outpoint_hash, outpoint_index, round_id, amount, pk_script, expiry,
    policy_template, client_key_id,
    operator_pubkey, batch_expiry, chain_depth,
    created_height, commitment_txid, spent, creation_time, last_update_time,
    construction_version, taproot_asset_root, taproot_asset_ref,
    taproot_asset_amount, taproot_asset_sealed_package
) VALUES (
    $1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16,
    $17, $18, $19, $20, $21
)
ON CONFLICT (outpoint_hash, outpoint_index) DO UPDATE SET
    pk_script = CASE WHEN excluded.pk_script IS NOT NULL AND length(excluded.pk_script) > 0 THEN excluded.pk_script ELSE vtxos.pk_script END,
    expiry = CASE WHEN excluded.expiry != 0 THEN excluded.expiry ELSE vtxos.expiry END,
    policy_template = CASE WHEN excluded.policy_template IS NOT NULL AND length(excluded.policy_template) > 0 THEN excluded.policy_template ELSE vtxos.policy_template END,
    client_key_id = CASE WHEN excluded.client_key_id IS NOT NULL THEN excluded.client_key_id ELSE vtxos.client_key_id END,
    operator_pubkey = CASE WHEN excluded.operator_pubkey IS NOT NULL AND length(excluded.operator_pubkey) > 0 THEN excluded.operator_pubkey ELSE vtxos.operator_pubkey END,
    batch_expiry = CASE WHEN excluded.batch_expiry != 0 THEN excluded.batch_expiry ELSE vtxos.batch_expiry END,
    chain_depth = CASE WHEN excluded.chain_depth != 0 THEN excluded.chain_depth ELSE vtxos.chain_depth END,
    created_height = CASE WHEN excluded.created_height != 0 THEN excluded.created_height ELSE vtxos.created_height END,
    commitment_txid = CASE WHEN excluded.commitment_txid IS NOT NULL AND length(excluded.commitment_txid) > 0 THEN excluded.commitment_txid ELSE vtxos.commitment_txid END,
    taproot_asset_root = COALESCE(vtxos.taproot_asset_root, excluded.taproot_asset_root),
    taproot_asset_ref = COALESCE(vtxos.taproot_asset_ref, excluded.taproot_asset_ref),
    taproot_asset_amount = COALESCE(vtxos.taproot_asset_amount, excluded.taproot_asset_amount),
    taproot_asset_sealed_package = COALESCE(vtxos.taproot_asset_sealed_package, excluded.taproot_asset_sealed_package),
    last_update_time = excluded.last_update_time;

-- name: InsertVTXOAncestryPath :exec
-- InsertVTXOAncestryPath inserts one ancestry tree fragment for a VTXO.
-- Callers replace the full set on update by deleting via
-- DeleteVTXOAncestryPaths first.
INSERT INTO vtxo_ancestry_paths (
    vtxo_outpoint_hash, vtxo_outpoint_index, path_order,
    commitment_txid, tree_path, tree_depth, input_indices,
    commitment_height
) VALUES (
    $1, $2, $3, $4, $5, $6, $7, $8
);

-- name: UpdateVTXOAncestryCommitmentHeight :execrows
-- UpdateVTXOAncestryCommitmentHeight fills one legacy zero commitment height
-- without rewriting the local commitment transaction, tree path, or other
-- proof fields. The zero-height predicate prevents overwriting known data.
UPDATE vtxo_ancestry_paths
SET commitment_height = $4
WHERE vtxo_outpoint_hash = $1
  AND vtxo_outpoint_index = $2
  AND path_order = $3
  AND commitment_height = 0;

-- name: DeleteVTXOAncestryPaths :exec
-- DeleteVTXOAncestryPaths removes every ancestry row for the given VTXO.
-- Used as the first half of an upsert when the VTXO manager fills in
-- finalized lineage on top of a partially-written round-create row.
DELETE FROM vtxo_ancestry_paths
WHERE vtxo_outpoint_hash = $1 AND vtxo_outpoint_index = $2;

-- name: ListVTXOAncestryPaths :many
-- ListVTXOAncestryPaths returns the ancestry rows for one VTXO ordered by
-- path_order so the unroller sees the fragments in the same sequence the
-- indexer chose at materialization time.
SELECT * FROM vtxo_ancestry_paths
WHERE vtxo_outpoint_hash = $1 AND vtxo_outpoint_index = $2
ORDER BY path_order ASC;

-- name: ListLiveVTXOAncestryPaths :many
-- ListLiveVTXOAncestryPaths returns every ancestry row whose parent VTXO
-- is non-terminal, mirroring the filter on ListLiveVTXOs. Used as a
-- single batched companion query so descriptor materialization across
-- the live set runs in two queries total instead of N+1.
SELECT vap.* FROM vtxo_ancestry_paths vap
JOIN vtxos v
  ON v.outpoint_hash = vap.vtxo_outpoint_hash
  AND v.outpoint_index = vap.vtxo_outpoint_index
WHERE (v.status < 3 OR v.status = 7) AND v.spent = FALSE
ORDER BY vap.vtxo_outpoint_hash ASC,
         vap.vtxo_outpoint_index ASC,
         vap.path_order ASC;

-- name: ListVTXOAncestryPathsByStatus :many
-- ListVTXOAncestryPathsByStatus returns every ancestry row whose parent
-- VTXO matches the given status code. Companion to ListVTXOsByStatus.
SELECT vap.* FROM vtxo_ancestry_paths vap
JOIN vtxos v
  ON v.outpoint_hash = vap.vtxo_outpoint_hash
  AND v.outpoint_index = vap.vtxo_outpoint_index
WHERE v.status = $1
ORDER BY vap.vtxo_outpoint_hash ASC,
         vap.vtxo_outpoint_index ASC,
         vap.path_order ASC;

-- name: ListUnspentVTXOAncestryPaths :many
-- ListUnspentVTXOAncestryPaths returns every ancestry row whose parent
-- VTXO is unspent (status != 4 AND spent = FALSE), mirroring the filter
-- on ListUnspentVTXOs. Companion to the round-side ListVTXOs path.
SELECT vap.* FROM vtxo_ancestry_paths vap
JOIN vtxos v
  ON v.outpoint_hash = vap.vtxo_outpoint_hash
  AND v.outpoint_index = vap.vtxo_outpoint_index
WHERE v.spent = FALSE AND v.status != 4
ORDER BY vap.vtxo_outpoint_hash ASC,
         vap.vtxo_outpoint_index ASC,
         vap.path_order ASC;

-- name: GetVTXO :one
SELECT * FROM vtxos
WHERE outpoint_hash = $1 AND outpoint_index = $2;

-- name: ListAllVTXOs :many
SELECT * FROM vtxos ORDER BY creation_time DESC;

-- name: ListUnspentVTXOs :many
-- Unspent requires both spent=false and status!=Spent(4).
SELECT * FROM vtxos
WHERE spent = FALSE
    AND status != 4
ORDER BY creation_time DESC;

-- name: ListVTXOsByRound :many
SELECT * FROM vtxos WHERE round_id = $1 ORDER BY creation_time DESC;

-- name: MarkVTXOSpent :exec
-- Also sets status = 4 (Spent) to keep status in sync with spent flag.
UPDATE vtxos SET spent = TRUE, status = 4, last_update_time = $3
WHERE outpoint_hash = $1 AND outpoint_index = $2;

-- name: CountUnspentVTXOs :one
SELECT COUNT(*) FROM vtxos
WHERE spent = FALSE
    AND status != 4;

-- name: SumUnspentVTXOAmounts :one
SELECT COALESCE(SUM(amount), 0) as total FROM vtxos
WHERE spent = FALSE
    AND status != 4;
