ALTER TABLE pay_authorizations DROP COLUMN asset_amount;
ALTER TABLE pay_authorizations DROP COLUMN asset_ref;

ALTER TABLE pay_swaps DROP COLUMN refund_attempt;
ALTER TABLE pay_swaps DROP COLUMN htlc_published;
ALTER TABLE pay_swaps DROP COLUMN taproot_asset_root;
ALTER TABLE pay_swaps DROP COLUMN asset_amount;
ALTER TABLE pay_swaps DROP COLUMN asset_ref;

ALTER TABLE receive_swaps DROP COLUMN claim_attempt;
ALTER TABLE receive_swaps DROP COLUMN taproot_asset_root;
ALTER TABLE receive_swaps DROP COLUMN asset_amount;
ALTER TABLE receive_swaps DROP COLUMN asset_ref;
