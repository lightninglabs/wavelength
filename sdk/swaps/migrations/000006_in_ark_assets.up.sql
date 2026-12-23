-- Persist in-Ark Taproot Asset swap metadata, post-funding HTLC publication
-- progress, rotated claim/refund attempt counters, and durable asset pay
-- authorizations so asset receive and pay sessions survive restarts.
ALTER TABLE receive_swaps
    ADD COLUMN asset_ref TEXT NOT NULL DEFAULT '';

ALTER TABLE receive_swaps
    ADD COLUMN asset_amount BIGINT NOT NULL DEFAULT 0;

ALTER TABLE receive_swaps
    ADD COLUMN taproot_asset_root BLOB;

ALTER TABLE receive_swaps
    ADD COLUMN claim_attempt INTEGER NOT NULL DEFAULT 0;

ALTER TABLE pay_swaps
    ADD COLUMN asset_ref TEXT NOT NULL DEFAULT '';

ALTER TABLE pay_swaps
    ADD COLUMN asset_amount BIGINT NOT NULL DEFAULT 0;

ALTER TABLE pay_swaps
    ADD COLUMN taproot_asset_root BLOB;

ALTER TABLE pay_swaps
    ADD COLUMN htlc_published BOOLEAN NOT NULL DEFAULT FALSE;

ALTER TABLE pay_swaps
    ADD COLUMN refund_attempt INTEGER NOT NULL DEFAULT 0;

ALTER TABLE pay_authorizations
    ADD COLUMN asset_ref TEXT NOT NULL DEFAULT '';

ALTER TABLE pay_authorizations
    ADD COLUMN asset_amount BIGINT NOT NULL DEFAULT 0;
