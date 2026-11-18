-- Ark channel coordination stores only indexed keys, atomic signing guards,
-- and a versioned TLV snapshot blob. Lightning commitments, HTLCs, invoices,
-- and payment attempts remain exclusively in lnd.
CREATE TABLE IF NOT EXISTS ark_channels (
    channel_id BLOB PRIMARY KEY NOT NULL,
    pending_channel_id BLOB NOT NULL UNIQUE,
    reserved_scid BLOB NOT NULL,
    client_node_key BLOB NOT NULL,
    phase INTEGER NOT NULL CHECK (phase BETWEEN 1 AND 13),
    oor_session_id BLOB,
    source_index BIGINT,
    channel_point_txid BLOB,
    channel_point_index BIGINT,
    has_coop_close BOOLEAN NOT NULL DEFAULT FALSE,
    -- The unsigned backing has exactly one output, at index zero.
    authorized_backing_txid BLOB CHECK (
        authorized_backing_txid IS NULL OR
        (length(authorized_backing_txid) = 32 AND oor_session_id IS NOT NULL AND
         (channel_point_txid IS NULL OR
          channel_point_txid = authorized_backing_txid))
    ),
    funding_signature BLOB CHECK (funding_signature IS NULL OR
        (authorized_backing_txid IS NOT NULL AND length(funding_signature) = 64)),
    snapshot_version INTEGER NOT NULL CHECK (snapshot_version > 0),
    snapshot_blob BLOB NOT NULL,
    pre_ponr_started_at BIGINT,

    revision BIGINT NOT NULL CHECK (revision > 0),
    created_at BIGINT NOT NULL,
    updated_at BIGINT NOT NULL,

    CHECK (
        (oor_session_id IS NULL AND source_index IS NULL) OR
        (oor_session_id IS NOT NULL AND source_index IS NOT NULL)
    ),
    CHECK (
        (channel_point_txid IS NULL AND channel_point_index IS NULL) OR
        (channel_point_txid IS NOT NULL AND channel_point_index IS NOT NULL)
    )
);

CREATE INDEX IF NOT EXISTS idx_ark_channels_phase_created
    ON ark_channels(phase, created_at ASC);

CREATE UNIQUE INDEX IF NOT EXISTS idx_ark_channels_reserved_scid
    ON ark_channels(reserved_scid);

CREATE UNIQUE INDEX IF NOT EXISTS idx_ark_channels_source
    ON ark_channels(oor_session_id, source_index)
    WHERE oor_session_id IS NOT NULL AND source_index IS NOT NULL;

CREATE UNIQUE INDEX IF NOT EXISTS idx_ark_channels_channel_point
    ON ark_channels(channel_point_txid, channel_point_index)
    WHERE channel_point_txid IS NOT NULL;

CREATE INDEX idx_ark_channels_client_created
    ON ark_channels(client_node_key, created_at, channel_id);
