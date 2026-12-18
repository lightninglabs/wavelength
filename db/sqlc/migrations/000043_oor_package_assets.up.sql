-- oor_package_assets stores the optional versioned Taproot Asset transfer
-- container for an asset-bearing finalized OOR package alongside oor_packages.
-- Callers load it on demand via GetPackageAssetTransfer rather than on every
-- package read.
CREATE TABLE IF NOT EXISTS oor_package_assets (
    session_id BLOB PRIMARY KEY NOT NULL CHECK (length(session_id) = 32),
    taproot_asset_transfer BLOB NOT NULL
        CHECK (length(taproot_asset_transfer) > 0),
    created_at BIGINT NOT NULL,
    updated_at BIGINT NOT NULL,
    FOREIGN KEY (session_id) REFERENCES oor_packages(session_id)
        ON DELETE CASCADE
);
