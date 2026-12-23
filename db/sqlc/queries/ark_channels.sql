-- Ark channel coordination queries.

-- name: InsertArkChannel :execrows
INSERT INTO ark_channels (
    channel_id, pending_channel_id, reserved_scid, client_node_key, phase,
    oor_session_id, source_index, channel_point_txid, channel_point_index,
    has_coop_close, snapshot_version, snapshot_blob, pre_ponr_started_at,
    revision, created_at, updated_at
) VALUES (
    $1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12,
    sqlc.arg(pre_ponr_started_at), $13, $14, $15
)
ON CONFLICT (channel_id) DO NOTHING;

-- name: GetArkChannel :one
SELECT * FROM ark_channels
WHERE channel_id = $1;

-- name: AuthorizeArkFundingBacking :execrows
UPDATE ark_channels SET authorized_backing_txid = sqlc.arg(txid),
    revision = revision + 1, updated_at = sqlc.arg(updated_at)
WHERE channel_id = sqlc.arg(channel_id) AND revision = sqlc.arg(revision)
    AND client_node_key = sqlc.arg(owner_key)
    AND authorized_backing_txid IS NULL AND phase = 2;

-- name: RecordArkFundingSignature :execrows
UPDATE ark_channels SET funding_signature = sqlc.arg(signature),
    revision = revision + 1, updated_at = sqlc.arg(updated_at)
WHERE channel_id = sqlc.arg(channel_id) AND revision = sqlc.arg(revision)
    AND client_node_key = sqlc.arg(owner_key) AND phase = 2
    AND authorized_backing_txid = sqlc.arg(txid) AND funding_signature IS NULL;

-- name: GetArkChannelByPendingID :one
SELECT * FROM ark_channels
WHERE pending_channel_id = $1;

-- name: GetArkChannelBySCID :one
SELECT * FROM ark_channels WHERE reserved_scid = $1;

-- name: GetArkChannelByChannelPoint :one
SELECT * FROM ark_channels
WHERE channel_point_txid = $1 AND channel_point_index = $2;

-- name: ListNonTerminalArkChannels :many
SELECT * FROM ark_channels
-- Phase 8 is closed and phase 10 is failed. A cooperatively closed channel
-- remains resumable because its signed replacement VTXOs still need source
-- ancestry defense. Cancelling also remains resumable.
WHERE phase NOT IN (8, 10)
    OR (phase = 8 AND has_coop_close)
ORDER BY created_at ASC, channel_id ASC;

-- name: ListPeerArkChannels :many
SELECT * FROM ark_channels
WHERE client_node_key = $1 AND
    (phase NOT IN (8, 10) OR (phase = 8 AND has_coop_close))
ORDER BY created_at ASC, channel_id ASC;

-- name: ListArkRecoveryPeers :many
SELECT DISTINCT client_node_key FROM ark_channels
WHERE phase NOT IN (8, 10) OR (phase = 8 AND has_coop_close)
ORDER BY client_node_key;

-- name: CompareAndSwapArkChannel :execrows
UPDATE ark_channels SET
    phase = $3,
    oor_session_id = $4,
    source_index = $5,
    channel_point_txid = $6,
    channel_point_index = $7,
    has_coop_close = $8,
    snapshot_version = $9,
    snapshot_blob = $10,
    pre_ponr_started_at = COALESCE(
        pre_ponr_started_at, sqlc.arg(pre_ponr_started_at)
    ),
    revision = revision + 1,
    updated_at = $11
WHERE channel_id = $1 AND revision = $2
    AND client_node_key = sqlc.arg(owner_key);

-- name: GetArkChannelMode :one
SELECT mode FROM ark_channel_mode
WHERE id = 1;

-- name: SetArkChannelMode :exec
INSERT INTO ark_channel_mode (id, mode) VALUES (1, $1)
ON CONFLICT (id) DO UPDATE SET mode = excluded.mode;

-- name: FinishArkChannelClosing :execrows
-- Closing (2) becomes manual (0) unless the user turned channels on again.
UPDATE ark_channel_mode SET mode = 0
WHERE id = 1 AND mode = 2;

-- name: ListArkChannelTransfers :many
SELECT * FROM ark_channels
WHERE oor_session_id IS NOT NULL
ORDER BY created_at ASC, channel_id ASC;
