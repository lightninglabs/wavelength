-- Keep the asset a requested round output carries across the signature
-- checkpoint. Without it a restored round reads an asset output as a Bitcoin
-- one and refuses the asset tree it confirms. The amount is a big-endian
-- uint64 in eight bytes, so the full range survives on SQLite and PostgreSQL.
ALTER TABLE round_vtxo_requests ADD COLUMN asset_ref TEXT;
ALTER TABLE round_vtxo_requests ADD COLUMN asset_amount BLOB
    CHECK (
        (asset_ref IS NULL AND asset_amount IS NULL)
        OR
        (asset_ref IS NOT NULL AND asset_amount IS NOT NULL
         AND length(asset_amount) = 8)
    );
