-- Persist in-Ark Taproot Asset swap metadata and post-funding HTLC publication
-- progress so asset receive and pay sessions survive restarts.
ALTER TABLE receive_swaps
    ADD COLUMN asset_ref TEXT NOT NULL DEFAULT '';

ALTER TABLE receive_swaps
    ADD COLUMN asset_amount BIGINT NOT NULL DEFAULT 0;

ALTER TABLE receive_swaps
    ADD COLUMN taproot_asset_root BLOB;

ALTER TABLE pay_swaps
    ADD COLUMN asset_ref TEXT NOT NULL DEFAULT '';

ALTER TABLE pay_swaps
    ADD COLUMN asset_amount BIGINT NOT NULL DEFAULT 0;

ALTER TABLE pay_swaps
    ADD COLUMN taproot_asset_root BLOB;

ALTER TABLE pay_swaps
    ADD COLUMN htlc_published BOOLEAN NOT NULL DEFAULT FALSE;
