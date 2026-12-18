-- OOR artifact store queries.

-- name: UpsertOORPackage :execrows
INSERT INTO oor_packages (
    session_id, direction, ark_psbt, created_at, updated_at
) VALUES (
    $1, $2, $3, $4, $5
)
ON CONFLICT (session_id) DO UPDATE SET
    ark_psbt = EXCLUDED.ark_psbt,
    updated_at = EXCLUDED.updated_at
WHERE oor_packages.direction = EXCLUDED.direction;

-- name: GetOORPackage :one
SELECT * FROM oor_packages
WHERE session_id = $1;

-- name: ListOORPackagesByDirection :many
SELECT * FROM oor_packages
WHERE direction = $1
ORDER BY updated_at DESC;

-- name: ListOORPackages :many
SELECT * FROM oor_packages
ORDER BY updated_at DESC;

-- name: DeleteOORPackageCheckpoints :exec
DELETE FROM oor_package_checkpoints
WHERE session_id = $1;

-- name: InsertOORPackageCheckpoint :exec
INSERT INTO oor_package_checkpoints (
    session_id, checkpoint_index, checkpoint_psbt, created_at
) VALUES (
    $1, $2, $3, $4
)
ON CONFLICT (session_id, checkpoint_index) DO UPDATE SET
    checkpoint_psbt = EXCLUDED.checkpoint_psbt;

-- name: ListOORPackageCheckpoints :many
SELECT * FROM oor_package_checkpoints
WHERE session_id = $1
ORDER BY checkpoint_index ASC;

-- name: InsertOORPackageAssetTransfer :exec
INSERT INTO oor_package_assets (
    session_id, taproot_asset_transfer, created_at, updated_at
) VALUES (
    $1, $2, $3, $4
);

-- name: GetOORPackageAssetTransfer :one
SELECT taproot_asset_transfer FROM oor_package_assets
WHERE session_id = $1;

-- name: UpsertOORVTXOBinding :execrows
INSERT INTO oor_vtxo_bindings (
    outpoint_hash, outpoint_index, session_id, output_index, link_kind,
    created_at, updated_at
) VALUES (
    $1, $2, $3, $4, $5, $6, $7
)
ON CONFLICT (outpoint_hash, outpoint_index, link_kind) DO UPDATE SET
    updated_at = EXCLUDED.updated_at
WHERE oor_vtxo_bindings.session_id = EXCLUDED.session_id
    AND oor_vtxo_bindings.output_index = EXCLUDED.output_index;

-- name: GetOORVTXOBindingByOutpoint :one
SELECT * FROM oor_vtxo_bindings
WHERE outpoint_hash = $1 AND outpoint_index = $2
ORDER BY link_kind ASC, output_index ASC
LIMIT 1;

-- name: GetOORVTXOBindingByOutpointAndKind :one
SELECT * FROM oor_vtxo_bindings
WHERE outpoint_hash = $1
    AND outpoint_index = $2
    AND link_kind = $3;

-- name: ListOORVTXOBindingsBySession :many
SELECT
    b.outpoint_hash,
    b.outpoint_index,
    b.session_id,
    b.output_index,
    b.link_kind,
    v.pk_script AS recipient_pk_script,
    v.amount AS value_sat,
    b.created_at,
    b.updated_at
FROM oor_vtxo_bindings b
JOIN vtxos v ON v.outpoint_hash = b.outpoint_hash
    AND v.outpoint_index = b.outpoint_index
WHERE b.session_id = $1
ORDER BY b.link_kind, b.output_index ASC;

-- name: GetOORPackageByOutpoint :one
SELECT
    p.session_id,
    p.direction,
    p.ark_psbt,
    p.created_at AS package_created_at,
    p.updated_at AS package_updated_at,
    b.outpoint_hash,
    b.outpoint_index,
    b.output_index,
    b.link_kind,
    v.pk_script AS recipient_pk_script,
    v.amount AS value_sat,
    b.created_at AS binding_created_at,
    b.updated_at AS binding_updated_at
FROM oor_vtxo_bindings b
JOIN oor_packages p ON p.session_id = b.session_id
JOIN vtxos v ON v.outpoint_hash = b.outpoint_hash
    AND v.outpoint_index = b.outpoint_index
WHERE b.outpoint_hash = $1 AND b.outpoint_index = $2
ORDER BY b.link_kind ASC, b.output_index ASC
LIMIT 1;

-- name: GetOORPackageByOutpointAndKind :one
SELECT
    p.session_id,
    p.direction,
    p.ark_psbt,
    p.created_at AS package_created_at,
    p.updated_at AS package_updated_at,
    b.outpoint_hash,
    b.outpoint_index,
    b.output_index,
    b.link_kind,
    v.pk_script AS recipient_pk_script,
    v.amount AS value_sat,
    b.created_at AS binding_created_at,
    b.updated_at AS binding_updated_at
FROM oor_vtxo_bindings b
JOIN oor_packages p ON p.session_id = b.session_id
JOIN vtxos v ON v.outpoint_hash = b.outpoint_hash
    AND v.outpoint_index = b.outpoint_index
WHERE b.outpoint_hash = $1
    AND b.outpoint_index = $2
    AND b.link_kind = $3;

-- name: UpsertOORRecipientCursor :exec
INSERT INTO oor_recipient_cursors (
    recipient_pk_script, last_event_id, updated_at, last_session_id
) VALUES (
    $1, $2, $3, $4
)
ON CONFLICT (recipient_pk_script) DO UPDATE SET
    last_event_id = EXCLUDED.last_event_id,
    updated_at = EXCLUDED.updated_at,
    last_session_id = EXCLUDED.last_session_id;

-- name: GetOORRecipientCursor :one
SELECT * FROM oor_recipient_cursors
WHERE recipient_pk_script = $1;

-- name: ListOORRecipientCursors :many
SELECT * FROM oor_recipient_cursors
ORDER BY updated_at DESC;

-- name: UpsertOwnedReceiveScript :exec
INSERT INTO owned_receive_scripts (
    pk_script, client_key_id, operator_pubkey, exit_delay, source,
    created_at, last_used_at, idempotency_key, registration_label,
    registration_expires_at, registration_rpc_key,
    registration_completed_at, unregistered_at, single_use
) VALUES (
    $1, $2, $3, $4, $5, $6, $7, NULL, $8, $9, NULL, $10, NULL, $11
)
ON CONFLICT (pk_script) DO UPDATE SET
    client_key_id = EXCLUDED.client_key_id,
    operator_pubkey = EXCLUDED.operator_pubkey,
    exit_delay = EXCLUDED.exit_delay,
    source = EXCLUDED.source,
    last_used_at = EXCLUDED.last_used_at,
    registration_label = COALESCE(
        EXCLUDED.registration_label,
        owned_receive_scripts.registration_label
    ),
    registration_expires_at = COALESCE(
        EXCLUDED.registration_expires_at,
        owned_receive_scripts.registration_expires_at
    ),
    registration_completed_at = COALESCE(
        EXCLUDED.registration_completed_at,
        owned_receive_scripts.registration_completed_at
    ),
    single_use = CASE
        WHEN EXCLUDED.registration_completed_at IS NOT NULL
        THEN EXCLUDED.single_use
        ELSE owned_receive_scripts.single_use
    END,
    unregistered_at = CASE
        WHEN EXCLUDED.registration_completed_at IS NOT NULL THEN NULL
        ELSE owned_receive_scripts.unregistered_at
    END;

-- name: InsertIdempotentOwnedReceiveScript :execrows
INSERT INTO owned_receive_scripts (
    pk_script, client_key_id, operator_pubkey, exit_delay, source,
    created_at, last_used_at, idempotency_key, registration_label,
    registration_expires_at, registration_rpc_key,
    registration_completed_at, unregistered_at, single_use
) VALUES (
    $1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, NULL, NULL, $12
)
ON CONFLICT (idempotency_key) WHERE idempotency_key IS NOT NULL DO NOTHING;

-- name: RenewOwnedReceiveScriptRegistration :execrows
UPDATE owned_receive_scripts
SET registration_expires_at = sqlc.arg(next_expires_at),
    registration_rpc_key = sqlc.arg(next_rpc_key),
    registration_completed_at = NULL,
    unregistered_at = NULL
WHERE idempotency_key = sqlc.arg(idempotency_key)
  AND registration_rpc_key = sqlc.arg(expected_rpc_key)
  AND registration_expires_at = sqlc.arg(expected_expires_at)
  AND registration_expires_at <= sqlc.arg(now_unix);

-- name: MarkOwnedReceiveScriptRegistered :execrows
UPDATE owned_receive_scripts
SET registration_completed_at = $3
WHERE idempotency_key = $1
  AND registration_rpc_key = $2
  AND registration_completed_at IS NULL;

-- name: MarkOwnedReceiveScriptUnregistered :execrows
UPDATE owned_receive_scripts
SET unregistered_at = sqlc.arg(unregistered_at)
WHERE pk_script = sqlc.arg(pk_script)
  AND unregistered_at IS NULL
  AND registration_rpc_key IS NOT DISTINCT FROM sqlc.narg(expected_rpc_key)
  AND registration_expires_at IS NOT DISTINCT FROM sqlc.narg(expected_expires_at)
  AND registration_completed_at IS NOT DISTINCT FROM sqlc.narg(expected_completed_at);

-- name: GetOwnedReceiveScript :one
SELECT * FROM owned_receive_scripts
WHERE pk_script = $1;

-- name: GetOwnedReceiveScriptByIdempotencyKey :one
SELECT * FROM owned_receive_scripts
WHERE idempotency_key = $1;

-- name: ListOwnedReceiveScripts :many
SELECT * FROM owned_receive_scripts
ORDER BY created_at DESC;

-- name: ListMaterializedOwnedReceiveScriptsPendingUnregister :many
SELECT ors.*
FROM owned_receive_scripts ors
WHERE ors.unregistered_at IS NULL
  AND ors.single_use
  AND EXISTS (
      SELECT 1
      FROM vtxos v
      WHERE v.pk_script = ors.pk_script
         OR (ors.client_key_id IS NOT NULL
             AND v.client_key_id = ors.client_key_id)
  )
ORDER BY ors.created_at ASC;

-- name: IsOwnedReceiveScriptMaterialized :one
SELECT EXISTS (
    SELECT 1
    FROM vtxos v
    WHERE v.pk_script = sqlc.arg(pk_script)
);

-- name: ListLegacyReceiveScriptChangeCandidates :many
SELECT ors.pk_script, v.outpoint_index, d.request_data
FROM owned_receive_scripts ors
JOIN vtxos v ON (
    v.pk_script = ors.pk_script OR v.client_key_id = ors.client_key_id
)
JOIN oor_dispatch_attempts d ON d.session_id = v.outpoint_hash
WHERE ors.unregistered_at IS NULL
  AND NOT ors.single_use
  AND ors.registration_completed_at IS NULL
  AND ors.idempotency_key IS NULL
  AND ors.source = 0
ORDER BY ors.created_at ASC;
