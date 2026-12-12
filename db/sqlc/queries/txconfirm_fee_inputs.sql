-- name: SaveTxConfirmFeeInput :exec
INSERT INTO txconfirm_fee_inputs (
    parent_txid, outpoint_hash, outpoint_index, amount_sat, pk_script
) VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (parent_txid, outpoint_hash, outpoint_index) DO NOTHING;

-- name: ListTxConfirmFeeInputs :many
SELECT outpoint_hash, outpoint_index, amount_sat, pk_script
FROM txconfirm_fee_inputs
WHERE parent_txid = $1
ORDER BY outpoint_hash, outpoint_index;

-- name: DeleteTxConfirmFeeInput :exec
DELETE FROM txconfirm_fee_inputs
WHERE parent_txid = $1 AND outpoint_hash = $2 AND outpoint_index = $3;

-- name: DeleteTxConfirmFeeInputs :exec
DELETE FROM txconfirm_fee_inputs WHERE parent_txid = $1;
