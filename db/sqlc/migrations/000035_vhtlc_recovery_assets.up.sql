-- Store asset units as an 8-byte big-endian BLOB to preserve the full uint64
-- range on SQLite and PostgreSQL, matching migration 000020 on vtxos.
ALTER TABLE vhtlc_recovery_jobs ADD COLUMN taproot_asset_root BLOB
    CHECK (taproot_asset_root IS NULL OR length(taproot_asset_root) = 32);
ALTER TABLE vhtlc_recovery_jobs ADD COLUMN taproot_asset_ref TEXT
    CHECK (taproot_asset_ref IS NULL OR length(taproot_asset_ref) BETWEEN 1 AND 512);
ALTER TABLE vhtlc_recovery_jobs ADD COLUMN taproot_asset_amount BLOB
    CHECK (
        (taproot_asset_root IS NULL AND taproot_asset_ref IS NULL
         AND taproot_asset_amount IS NULL)
        OR
        (taproot_asset_root IS NOT NULL AND taproot_asset_ref IS NOT NULL
         AND taproot_asset_amount IS NOT NULL
         AND length(taproot_asset_amount) = 8)
    );
