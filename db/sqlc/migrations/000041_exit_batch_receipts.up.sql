-- NULL claims the ID for one submit before it reserves any inputs.
-- A closed request (empty receipt) can never enqueue a cooperative exit.
-- An admitted request stores the exact result with the accepted round state.
CREATE TABLE IF NOT EXISTS exit_batch_receipts (
    request_id TEXT PRIMARY KEY NOT NULL,
    receipt BLOB
);

-- Some wallets already used version 32 for exit receipts. They skipped
-- the asset address migration. Replay its idempotent definitions here so
-- both histories converge without rewriting existing receipts or assets.
CREATE TABLE IF NOT EXISTS asset_engine_addresses (
    address_id INTEGER PRIMARY KEY AUTOINCREMENT,
    script_key BLOB NOT NULL UNIQUE CHECK (length(script_key) = 33),
    encoded TEXT NOT NULL CHECK (length(encoded) > 0),
    internal_key BLOB NOT NULL CHECK (length(internal_key) = 33),

    creation_height BIGINT NOT NULL CHECK (creation_height >= 0),

    created_at BIGINT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_asset_engine_addresses_created_at
    ON asset_engine_addresses(created_at, address_id);

CREATE TABLE IF NOT EXISTS asset_engine_receives (
    receive_id INTEGER PRIMARY KEY AUTOINCREMENT,
    outpoint_hash BLOB NOT NULL CHECK (length(outpoint_hash) = 32),
    outpoint_index BIGINT NOT NULL CHECK (outpoint_index >= 0),

    address_script_key BLOB NOT NULL
        CHECK (length(address_script_key) = 33),

    announcement BLOB NOT NULL CHECK (length(announcement) = 32),
    state INTEGER NOT NULL CHECK (state >= 0),

    block_hash BLOB CHECK (block_hash IS NULL OR length(block_hash) = 32),
    block_height BIGINT NOT NULL DEFAULT 0 CHECK (block_height >= 0),

    created_at BIGINT NOT NULL,
    payload BLOB NOT NULL,

    UNIQUE (outpoint_hash, outpoint_index, address_script_key, announcement)
);

CREATE INDEX IF NOT EXISTS idx_asset_engine_receives_created_at
    ON asset_engine_receives(created_at, receive_id);
