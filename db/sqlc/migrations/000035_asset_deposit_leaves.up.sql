-- Add leaves column to asset_deposits to carry every issuance leaf on a
-- multi-issuance Taproot Asset boarding output. Legacy single-leaf rows
-- leave this column NULL and continue decoding from script_key,
-- op_true_witness, and proof_file.
ALTER TABLE asset_deposits ADD COLUMN leaves BLOB;
