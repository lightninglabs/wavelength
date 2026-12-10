-- A CPFP child in the mempool hides its fee input from wallet listings.
-- Record the inputs reserved for each parent so a replacement child can
-- spend the same input again after a restart.
CREATE TABLE txconfirm_fee_inputs (
    parent_txid BLOB NOT NULL,
    outpoint_hash BLOB NOT NULL,
    outpoint_index INTEGER NOT NULL,
    amount_sat BIGINT NOT NULL,
    pk_script BLOB NOT NULL,
    PRIMARY KEY (parent_txid, outpoint_hash, outpoint_index)
);
