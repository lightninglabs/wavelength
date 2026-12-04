CREATE TABLE account_types (
    account_type TEXT PRIMARY KEY
);

CREATE TABLE accounts (
    account_id TEXT PRIMARY KEY,
    account_name TEXT NOT NULL,
    account_type TEXT NOT NULL
        REFERENCES account_types(account_type)
);

CREATE TABLE activity_entries (
    -- canonical_id is the stable cross-restart identity for the operation.
    canonical_id TEXT PRIMARY KEY,

    kind   BIGINT NOT NULL REFERENCES activity_kinds(id),
    status BIGINT NOT NULL REFERENCES activity_statuses(id),

    -- amount_sat is signed in the wallet convention (positive inbound,
    -- negative outbound), matching WalletEntry.amount_sat on the wire. BIGINT
    -- (not INTEGER) because a bare INTEGER is 32-bit on the Postgres backend
    -- and overflows above ~21.47 BTC.
    amount_sat BIGINT NOT NULL DEFAULT 0,
    fee_sat    BIGINT NOT NULL DEFAULT 0,

    counterparty TEXT NOT NULL DEFAULT '',
    note         TEXT NOT NULL DEFAULT '',

    -- Lifecycle projection fields the daemon already computes for the wire
    -- WalletEntryProgress. phase / failure_code store the proto enum integers.
    phase          BIGINT NOT NULL DEFAULT 0,
    phase_label    TEXT   NOT NULL DEFAULT '',
    failure_code   BIGINT NOT NULL DEFAULT 0,
    failure_reason TEXT   NOT NULL DEFAULT '',

    -- Settlement handles, populated as the operation confirms. Stored as the
    -- raw bytes the source subsystems use (BLOB), nullable until known.
    payment_hash        BLOB,
    txid                BLOB,
    confirmation_height BIGINT,
    vtxo_outpoint       TEXT NOT NULL DEFAULT '',

    -- Correlation handles back to the source subsystems so the projector can
    -- locate the row to update without re-deriving it. Nullable.
    swap_session_id BLOB,
    ledger_txid     BLOB,
    boarding_addr   BLOB,

    -- request_json is the protojson of the WalletEntryRequest oneof, kept so
    -- the schema stays stable as request shapes evolve.
    request_json TEXT NOT NULL DEFAULT '',

    created_at_unix BIGINT NOT NULL,
    updated_at_unix BIGINT NOT NULL
, preimage BLOB, batch_wait_json TEXT NOT NULL DEFAULT '');

CREATE TABLE activity_events (
    event_seq INTEGER PRIMARY KEY AUTOINCREMENT,

    canonical_id TEXT   NOT NULL REFERENCES activity_entries(canonical_id),
    status       BIGINT NOT NULL REFERENCES activity_statuses(id),
    phase        BIGINT NOT NULL DEFAULT 0,

    -- entry_json is the protojson snapshot of the WalletEntry as emitted at
    -- this transition, so a replaying subscriber needs no second query.
    entry_json TEXT NOT NULL,

    created_at_unix BIGINT NOT NULL
);

CREATE TABLE activity_kinds (
    id   BIGINT PRIMARY KEY,
    name TEXT UNIQUE NOT NULL
);

CREATE TABLE activity_statuses (
    id   BIGINT PRIMARY KEY,
    name TEXT UNIQUE NOT NULL
);

CREATE TABLE ark_channels (
    channel_id BLOB PRIMARY KEY NOT NULL,
    pending_channel_id BLOB NOT NULL UNIQUE,
    reserved_scid BLOB NOT NULL,
    capacity BIGINT NOT NULL CHECK (capacity > 0),
    client_node_key BLOB NOT NULL,
    hub_node_key BLOB NOT NULL,
    client_ark_key BLOB NOT NULL,
    hub_ark_key BLOB NOT NULL,
    ark_operator_key BLOB NOT NULL,
    client_channel_key BLOB NOT NULL,
    hub_channel_key BLOB NOT NULL,
    funder_key BLOB NOT NULL,
    channel_delay BIGINT NOT NULL,
    funder_delay BIGINT NOT NULL,
    min_exit_delay BIGINT NOT NULL,

	phase INTEGER NOT NULL CHECK (phase BETWEEN 1 AND 13),
	oor_session_id BLOB,
	source_index BIGINT,
	source_amount BIGINT,
	source_ark_tx BLOB,
	backing_tx BLOB,
    channel_point_txid BLOB,
    channel_point_index BIGINT,
    -- The unsigned backing has exactly one output, at index zero.
    authorized_backing_txid BLOB CHECK (
        authorized_backing_txid IS NULL OR
        (length(authorized_backing_txid) = 32 AND oor_session_id IS NOT NULL AND
         (channel_point_txid IS NULL OR
          channel_point_txid = authorized_backing_txid))
    ),
    funding_signature BLOB CHECK (funding_signature IS NULL OR
        (authorized_backing_txid IS NOT NULL AND length(funding_signature) = 64)),
    client_finalized BOOLEAN NOT NULL DEFAULT FALSE,
    hub_finalized BOOLEAN NOT NULL DEFAULT FALSE,
	oor_finalized BOOLEAN NOT NULL DEFAULT FALSE,
	oor_aborted BOOLEAN NOT NULL DEFAULT FALSE,
    backing_published BOOLEAN NOT NULL DEFAULT FALSE,
	close_initiator INTEGER CHECK (close_initiator IN (1, 2)),
	close_client_script BLOB,
	close_hub_script BLOB,
	close_fee_rate_sat_per_kw BIGINT,
	cooperative_close_tx BLOB,
	cooperative_close_txid BLOB,
	close_commitment_height BIGINT,
	close_client_balance BIGINT,
	close_hub_balance BIGINT,
	client_recovery_ready BOOLEAN NOT NULL DEFAULT FALSE,
	hub_recovery_ready BOOLEAN NOT NULL DEFAULT FALSE,
	source_spent_outpoint_txid BLOB,
	source_spent_outpoint_index BIGINT,
	source_spending_txid BLOB,
	pre_ponr_started_at BIGINT,
    failure TEXT,

    revision BIGINT NOT NULL CHECK (revision > 0),
    created_at BIGINT NOT NULL,
    updated_at BIGINT NOT NULL,

    CHECK (
		(oor_session_id IS NULL AND source_index IS NULL AND
		 source_amount IS NULL AND source_ark_tx IS NULL) OR
		(oor_session_id IS NOT NULL AND source_index IS NOT NULL AND
		 source_amount IS NOT NULL AND source_ark_tx IS NOT NULL)
    ),
    CHECK (
        (backing_tx IS NULL AND channel_point_txid IS NULL AND
         channel_point_index IS NULL) OR
        (backing_tx IS NOT NULL AND channel_point_txid IS NOT NULL AND
         channel_point_index IS NOT NULL)
    ),
	CHECK (
		(close_initiator IS NULL AND close_client_script IS NULL AND
		 close_hub_script IS NULL AND close_fee_rate_sat_per_kw IS NULL) OR
		(close_initiator IS NOT NULL AND close_client_script IS NOT NULL AND
		 close_hub_script IS NOT NULL AND close_fee_rate_sat_per_kw IS NOT NULL)
	),
	CHECK (
		(cooperative_close_tx IS NULL AND cooperative_close_txid IS NULL AND
		 close_commitment_height IS NULL AND close_client_balance IS NULL AND
		 close_hub_balance IS NULL) OR
		(cooperative_close_tx IS NOT NULL AND cooperative_close_txid IS NOT NULL AND
		 close_commitment_height IS NOT NULL AND close_client_balance IS NOT NULL AND
		 close_hub_balance IS NOT NULL)
	),
    CHECK (channel_delay >= 0 AND channel_delay <= 4294967295),
    CHECK (funder_delay >= 0 AND funder_delay <= 4294967295),
    CHECK (min_exit_delay >= 0 AND min_exit_delay <= 4294967295)
);

CREATE TABLE ask_results (
    -- promise_id links to the original Ask message.
    promise_id TEXT PRIMARY KEY,

    -- result_blob contains the TLV-encoded successful result.
    -- NULL if the request failed with an error.
    result_blob BLOB,

    -- error_text contains the error message if the request failed.
    -- NULL if the request succeeded.
    error_text TEXT,

    -- created_at is the unix timestamp when the result was persisted.
    created_at BIGINT NOT NULL,

    -- expires_at is the unix timestamp after which this result can be garbage
    -- collected. Callers should retrieve results before expiry.
    expires_at BIGINT NOT NULL
);

CREATE TABLE asset_deposit_claims (
    request_id TEXT PRIMARY KEY REFERENCES asset_deposits(request_id),

    claim_txid BLOB NOT NULL CHECK (length(claim_txid) = 32),

    -- status is claiming until tapd records the claim as confirmed.
    status TEXT NOT NULL CHECK (status IN ('claiming', 'claimed')),

    created_at BIGINT NOT NULL,
    updated_at BIGINT NOT NULL
);

CREATE TABLE asset_deposits (
    -- request_id is the caller's idempotency key and the onboarding journal
    -- key.
    request_id TEXT PRIMARY KEY
        CHECK (length(request_id) BETWEEN 1 AND 128),

    -- status is funding until tapd published the output, published until
    -- its proof confirmed, then confirmed. A failed funding attempt stays
    -- funding with last_error set, and a retry replays it.
    status TEXT NOT NULL
        CHECK (status IN ('funding', 'published', 'confirmed')),

    -- The request below is replayed verbatim on retry and restart, because
    -- the onboarding journal is bound to its digest.
    asset_ref TEXT NOT NULL CHECK (length(asset_ref) BETWEEN 1 AND 512),

    -- asset_amount is a big-endian uint64, so the full range survives on
    -- SQLite and PostgreSQL.
    asset_amount BLOB NOT NULL CHECK (length(asset_amount) = 8),
    carrier_value_sat BIGINT NOT NULL CHECK (carrier_value_sat > 0),
    fee_rate_sat_per_vbyte BIGINT NOT NULL CHECK (fee_rate_sat_per_vbyte >= 0),
    target_conf INTEGER NOT NULL CHECK (target_conf >= 0),
    max_fee_sat BIGINT NOT NULL CHECK (max_fee_sat >= 0),
    operator_key BLOB NOT NULL CHECK (length(operator_key) = 33),
    exit_delay INTEGER NOT NULL CHECK (exit_delay > 0),

    -- funding_proofs is the witness-vector encoding of the confirmed proof
    -- files that fund the output.
    funding_proofs BLOB NOT NULL,

    -- The published output and the claim that boards it. All set once
    -- status leaves funding.
    outpoint_hash BLOB CHECK (outpoint_hash IS NULL OR length(outpoint_hash) = 32),
    outpoint_index INTEGER,
    value_sat BIGINT,
    fee_sat BIGINT,
    pk_script BLOB,
    policy_template BLOB,
    owner_key_family INTEGER,
    owner_key_index INTEGER,
    owner_pubkey BLOB CHECK (owner_pubkey IS NULL OR length(owner_pubkey) = 33),
    digest BLOB CHECK (digest IS NULL OR length(digest) = 32),
    script_key BLOB CHECK (script_key IS NULL OR length(script_key) = 33),
    taproot_asset_root BLOB
        CHECK (taproot_asset_root IS NULL OR length(taproot_asset_root) = 32),
    op_true_witness BLOB,

    -- proof_file is the output's confirmed proof, set with confirmed.
    proof_file BLOB,
    confirmed_height INTEGER,

    -- last_error is the most recent failure, empty when none.
    last_error TEXT NOT NULL DEFAULT '',

    created_at BIGINT NOT NULL,
    updated_at BIGINT NOT NULL,

    CHECK (
        status = 'funding' OR (
            outpoint_hash IS NOT NULL AND outpoint_index IS NOT NULL
            AND value_sat IS NOT NULL AND fee_sat IS NOT NULL
            AND pk_script IS NOT NULL AND policy_template IS NOT NULL
            AND owner_key_family IS NOT NULL
            AND owner_key_index IS NOT NULL
            AND owner_pubkey IS NOT NULL AND digest IS NOT NULL
            AND script_key IS NOT NULL AND taproot_asset_root IS NOT NULL
            AND op_true_witness IS NOT NULL
        )
    ),
    CHECK (status != 'confirmed' OR (
        proof_file IS NOT NULL AND confirmed_height IS NOT NULL
    ))
);

CREATE TABLE asset_engine_addresses (
    -- address_id orders addresses created at the same time.
    address_id INTEGER PRIMARY KEY AUTOINCREMENT,
    script_key BLOB NOT NULL UNIQUE CHECK (length(script_key) = 33),
    encoded TEXT NOT NULL CHECK (length(encoded) > 0),
    internal_key BLOB NOT NULL CHECK (length(internal_key) = 33),

    -- creation_height is the chain height at creation. No transfer to the
    -- address confirms below it.
    creation_height BIGINT NOT NULL CHECK (creation_height >= 0),

    -- created_at is in Unix nanoseconds.
    created_at BIGINT NOT NULL
);

CREATE TABLE asset_engine_keys (
    pubkey BLOB PRIMARY KEY CHECK (length(pubkey) = 33),
    key_family BIGINT NOT NULL CHECK (key_family >= 0),
    key_index BIGINT NOT NULL CHECK (key_index >= 0)
);

CREATE TABLE asset_engine_proofs (
    asset_id BLOB NOT NULL CHECK (length(asset_id) = 32),
    script_key BLOB NOT NULL CHECK (length(script_key) = 33),
    outpoint_hash BLOB NOT NULL CHECK (length(outpoint_hash) = 32),
    outpoint_index BIGINT NOT NULL CHECK (outpoint_index >= 0),
    proof_file BLOB NOT NULL,
    owned BOOLEAN NOT NULL,
    spent BOOLEAN NOT NULL DEFAULT FALSE,

    PRIMARY KEY (asset_id, script_key, outpoint_hash, outpoint_index)
);

CREATE TABLE asset_engine_receives (
    -- receive_id orders receives recorded at the same time.
    receive_id INTEGER PRIMARY KEY AUTOINCREMENT,
    outpoint_hash BLOB NOT NULL CHECK (length(outpoint_hash) = 32),
    outpoint_index BIGINT NOT NULL CHECK (outpoint_index >= 0),

    -- address_script_key is the script_key of the paid address.
    address_script_key BLOB NOT NULL
        CHECK (length(address_script_key) = 33),

    -- announcement is the engine's hash of what the sender announced.
    announcement BLOB NOT NULL CHECK (length(announcement) = 32),
    state INTEGER NOT NULL CHECK (state >= 0),

    -- block_hash is NULL until the receive is confirmed.
    block_hash BLOB CHECK (block_hash IS NULL OR length(block_hash) = 32),
    block_height BIGINT NOT NULL DEFAULT 0 CHECK (block_height >= 0),

    -- created_at is in Unix nanoseconds.
    created_at BIGINT NOT NULL,
    payload BLOB NOT NULL,

    UNIQUE (outpoint_hash, outpoint_index, address_script_key, announcement)
);

CREATE TABLE asset_engine_script_keys (
    tweaked_key BLOB PRIMARY KEY CHECK (length(tweaked_key) = 33),
    raw_key BLOB NOT NULL CHECK (length(raw_key) = 33),
    key_family BIGINT NOT NULL CHECK (key_family >= 0),
    key_index BIGINT NOT NULL CHECK (key_index >= 0),

    -- tweak is NULL for a BIP-86 key.
    tweak BLOB,
    key_type INTEGER NOT NULL CHECK (key_type >= 0)
);

CREATE TABLE asset_engine_transfers (
    anchor_txid BLOB PRIMARY KEY CHECK (length(anchor_txid) = 32),
    state INTEGER NOT NULL CHECK (state BETWEEN 0 AND 2),
    height_hint BIGINT NOT NULL CHECK (height_hint >= 0),

    -- block_hash is NULL while the transfer is unconfirmed.
    block_hash BLOB CHECK (block_hash IS NULL OR length(block_hash) = 32),
    block_height BIGINT NOT NULL DEFAULT 0 CHECK (block_height >= 0),

    -- created_at is in Unix nanoseconds and orders the transfers.
    created_at BIGINT NOT NULL,
    payload BLOB NOT NULL
);

CREATE TABLE asset_journal (
    journal_key TEXT PRIMARY KEY CHECK (length(journal_key) BETWEEN 1 AND 256),
    value BLOB NOT NULL
);

CREATE TABLE boarding_addresses (
    -- pk_script is the raw output script (P2TR script) and serves as the
    -- primary key since it uniquely identifies an address.
    pk_script BLOB PRIMARY KEY NOT NULL,

    -- address_string is the bech32m-encoded address for user display.
    address_string TEXT NOT NULL,

    -- client_key_id references the internal_keys registry row for the client
    -- wallet key used in the tapscript. The registry row carries the
    -- compressed pubkey plus the lnd KeyLocator needed to reconstruct the
    -- signing descriptor. Declared nullable only for uniformity with the
    -- genuinely-optional internal_keys FKs (vtxos, round_vtxo_requests); in
    -- practice every boarding address has a client key, so the write path
    -- always registers it first and the read path treats a NULL as an error.
    client_key_id BIGINT REFERENCES internal_keys(id),

    -- operator_pubkey is the serialized public key (33 bytes compressed) of
    -- the operator used in the collaborative spend path.
    operator_pubkey BLOB NOT NULL,

    -- exit_delay is the CSV delay in blocks for the client's unilateral
    -- timeout path.
    exit_delay INTEGER NOT NULL,

    -- last_confirmed_height is the most recent block height at which we
    -- detected a confirmation for a UTXO at this address. Used for restart
    -- recovery to know from which height to resume monitoring.
    last_confirmed_height INTEGER NOT NULL DEFAULT 0,

    -- creation_time is the unix epoch timestamp when this address was created.
    creation_time BIGINT NOT NULL
);

CREATE TABLE boarding_intents (
    -- outpoint_hash and outpoint_index form the composite primary key,
    -- uniquely identifying the boarding UTXO.
    outpoint_hash BLOB NOT NULL,
    outpoint_index INTEGER NOT NULL,

    -- pk_script references the boarding_addresses table, linking this intent
    -- to its address.
    pk_script BLOB NOT NULL,

    -- amount is the value of the boarding UTXO in satoshis.
    amount BIGINT NOT NULL,

    -- conf_height is the block height at which this UTXO was confirmed.
    conf_height INTEGER NOT NULL,

    -- conf_hash is the block hash at which this UTXO was confirmed.
    conf_hash BLOB NOT NULL,

    -- conf_tx is the serialized confirmation transaction.
    conf_tx BLOB,

    -- status tracks the lifecycle of this intent.
    -- References the boarding_statuses table.
    status TEXT NOT NULL,

    -- creation_time is the unix epoch timestamp when this intent was created.
    creation_time BIGINT NOT NULL,

    -- last_update_time is the unix epoch timestamp of the last update.
    last_update_time BIGINT NOT NULL,

    -- tx_proof is the SPV TxProof built when the boarding UTXO first
    -- confirms, persisted so it survives a daemon restart and can be
    -- replayed to the round actor (and onward to the server) without
    -- rebuilding it from chain. The wire format matches
    -- round_boarding_intents.tx_proof: a TLV encoding produced by
    -- lib/types.SerializeTxProof. NULL when no proof has been built
    -- yet (None on read).
    tx_proof BLOB,

    PRIMARY KEY (outpoint_hash, outpoint_index),
    FOREIGN KEY (pk_script) REFERENCES boarding_addresses(pk_script),
    FOREIGN KEY (status) REFERENCES boarding_statuses(status_name)
);

CREATE TABLE boarding_statuses (
    id BIGINT PRIMARY KEY,
    status_name TEXT UNIQUE NOT NULL
);

CREATE TABLE boarding_sweep_inputs (
    txid BLOB NOT NULL,
    outpoint_hash BLOB NOT NULL,
    outpoint_index INTEGER NOT NULL,
    amount BIGINT NOT NULL,
    previous_status TEXT NOT NULL,
    status TEXT NOT NULL CHECK (
        status IN (
            'pending',
            'published',
            'spent',
            'external_spent',
            'failed'
        )
    ),
    spent_by_txid BLOB,
    spent_height INTEGER,
    last_update_time BIGINT NOT NULL,

    PRIMARY KEY (txid, outpoint_hash, outpoint_index),
    FOREIGN KEY (txid) REFERENCES boarding_sweeps(txid),
    FOREIGN KEY (previous_status) REFERENCES boarding_statuses(status_name),
    FOREIGN KEY (outpoint_hash, outpoint_index)
        REFERENCES boarding_intents(outpoint_hash, outpoint_index)
);

CREATE TABLE boarding_sweeps (
    txid BLOB PRIMARY KEY NOT NULL,
    raw_tx BLOB NOT NULL,
    destination_address TEXT NOT NULL,
    total_amount BIGINT NOT NULL,
    fee_amount BIGINT NOT NULL,
    fee_rate_sat_per_vbyte BIGINT NOT NULL,
    vbytes BIGINT NOT NULL,
    status TEXT NOT NULL CHECK (
        status IN (
            'pending',
            'published',
            'confirmed',
            'external_resolved',
            'failed'
        )
    ),
    created_height INTEGER NOT NULL,
    created_time BIGINT NOT NULL,
    published_time BIGINT,
    confirmed_height INTEGER,
    last_error TEXT
);

CREATE TABLE chain_info (
    id BIGINT PRIMARY KEY,
    chain_name TEXT NOT NULL UNIQUE,
    genesis_hash BLOB NOT NULL
);

CREATE TABLE client_tree_txids (
    -- txid is the 32-byte transaction hash (node.Input.Hash or computed from node).
    txid BLOB NOT NULL,

    -- round_id links to the round.
    round_id TEXT NOT NULL,

    -- client_key identifies which client's tree contains this txid.
    client_key BLOB NOT NULL,

    -- tree_level indicates depth in the tree (0 = root, increasing toward leaves).
    tree_level INTEGER NOT NULL,

    -- output_index is which parent output this transaction spends.
    -- Useful for identifying the branch path.
    output_index INTEGER NOT NULL,

    PRIMARY KEY (txid, round_id, client_key),
    FOREIGN KEY (round_id, client_key)
        REFERENCES round_client_trees(round_id, client_key)
        ON DELETE CASCADE
);

CREATE TABLE credit_operations (
    -- op_id is the stable, unique per-admission credit operation identifier.
    -- The durable actor mailbox id is derived from it, so it must be stable
    -- across restarts. A keyed retry after a terminal failure admits a fresh
    -- op_id under the same op_key.
    op_id TEXT NOT NULL,

    -- op_key is the client idempotency key for this operation:
    --   pay:<payment_hash_hex>      sub-dust / shortfall pay (+ optional top-up)
    --   recv:<random_hex>           credit receive
    --   redeem:<random_hex>         credits -> vTXO redemption
    -- A pay key is STABLE: it is the payee invoice payment hash, so a re-issued
    -- pay reuses the same key, and the SAME key is passed to the server
    -- CreateCredit AND to the delegated OOR top-up transfer, so at most one OOR
    -- transfer ever exists per pay regardless of crash timing. This is the
    -- invariant that closes the double-top-up window.
    --
    -- A receive key is freshly RANDOM, not derived from the payment hash: the
    -- hash is not known until the server mints the invoice, and an inbound
    -- credit lands on the account by identity key regardless of which invoice
    -- the payer settles, so a receive carries no cross-call double-spend risk
    -- that a stable key would need to dedup. A redeem key is likewise random:
    -- each sweep is a distinct one-shot materialization.
    op_key TEXT NOT NULL,

    -- kind records the credit operation family:
    --   1 = pay      (optional Ark top-up, then credit/mixed pay)
    --   2 = receive  (server-owned Lightning receive that credits the account)
    --   3 = redeem   (materialize available credits back into an Ark vTXO)
    kind INTEGER NOT NULL,

    -- state is the latest FSM state string, kept as a queryable column for
    -- diagnostics and restore filtering.
    state TEXT NOT NULL,

    -- status is the coordinator-facing operation status:
    --   0 = pending (in flight)
    --   1 = completed
    --   2 = failed
    status INTEGER NOT NULL,

    -- server_op_id is the swap-server credit operation id returned by
    -- CreateCredit / RedeemCredit. Persisted before advancing so a resume
    -- reconciles against the same server operation.
    server_op_id TEXT,

    -- payment_hash is the BOLT-11 payment hash for pay and receive operations.
    payment_hash BLOB,

    -- destination_pubkey is the server-owned Ark destination for an ARK_TOPUP
    -- (pay), or the wallet-owned receive destination for a redemption.
    destination_pubkey BLOB,

    -- oor_session_id is the delegated OOR transfer session id (top-up funding
    -- or redemption payout) once the OOR registry has admitted it.
    oor_session_id TEXT,

    -- invoice is the BOLT-11 invoice: the target invoice for a pay, or the
    -- server-owned receive invoice for a receive.
    invoice TEXT,

    -- amount_sat is the principal amount for the operation (pay invoice amount,
    -- receive amount, or redeemed amount).
    amount_sat BIGINT NOT NULL DEFAULT 0,

    -- topup_sat is the Ark top-up amount required to cover a pay shortfall.
    topup_sat BIGINT NOT NULL DEFAULT 0,

    -- max_credit_sat is the credit cap passed to StartPay for a pay operation.
    max_credit_sat BIGINT NOT NULL DEFAULT 0,

    -- max_fee_sat is the caller's max routing fee for a pay operation.
    max_fee_sat BIGINT NOT NULL DEFAULT 0,

    -- last_error stores the latest terminal failure reason.
    last_error TEXT,

    -- snapshot_data is the TLV-encoded per-operation resume snapshot.
    snapshot_data BLOB,

    -- snapshot_version is the encoding version of snapshot_data.
    snapshot_version INTEGER NOT NULL DEFAULT 0,

    -- created_at is the unix timestamp when the row was first written.
    created_at BIGINT NOT NULL,

    -- updated_at is the unix timestamp of the latest row update.
    updated_at BIGINT NOT NULL,

    PRIMARY KEY (op_id)
);

CREATE TABLE dead_letters (
    -- id is the original message ID.
    id TEXT PRIMARY KEY,

    -- source indicates where the message originated: 'mailbox' or 'outbox'.
    source TEXT NOT NULL,

    -- actor_id identifies the target actor (for mailbox) or source (for outbox).
    actor_id TEXT NOT NULL,

    -- message_type is the type name for the failed message.
    message_type TEXT NOT NULL,

    -- payload contains the original TLV-encoded message data.
    payload BLOB NOT NULL,

    -- failure_reason describes why the message was dead-lettered.
    failure_reason TEXT NOT NULL,

    -- attempts is the number of delivery attempts before dead-lettering.
    attempts INTEGER NOT NULL,

    -- created_at is the unix timestamp when the message was dead-lettered.
    created_at BIGINT NOT NULL
);

CREATE TABLE exit_funding_addresses (
    -- target_outpoint_hash identifies the target VTXO transaction.
    target_outpoint_hash BLOB NOT NULL,

    -- target_outpoint_index identifies the target VTXO output index.
    target_outpoint_index INTEGER NOT NULL CHECK (
        target_outpoint_index >= 0
    ),

    -- funding_address is the backing-wallet receive address a user funds to
    -- clear the exit shortfall for this outpoint.
    funding_address TEXT NOT NULL,

    -- created_at is the unix timestamp when the address was first derived.
    created_at BIGINT NOT NULL,

    PRIMARY KEY (target_outpoint_hash, target_outpoint_index)
);

CREATE TABLE fsm_checkpoints (
    -- actor_id identifies the actor whose FSM state is checkpointed.
    actor_id TEXT PRIMARY KEY,

    -- state_type is the name of the current FSM state for quick lookup.
    state_type TEXT NOT NULL,

    -- state_data contains the TLV-encoded state snapshot.
    state_data BLOB NOT NULL,

    -- version is a monotonic counter incremented on each checkpoint.
    -- Used for conflict detection and debugging.
    version INTEGER NOT NULL DEFAULT 0,

    -- updated_at is the unix timestamp of the last checkpoint.
    updated_at BIGINT NOT NULL
);

CREATE INDEX idx_activity_entries_created
    ON activity_entries (created_at_unix DESC, canonical_id);

CREATE INDEX idx_activity_entries_updated
    ON activity_entries (updated_at_unix DESC, canonical_id);

CREATE INDEX idx_activity_events_canonical
    ON activity_events (canonical_id);

CREATE UNIQUE INDEX idx_ark_channels_channel_point
    ON ark_channels(channel_point_txid, channel_point_index)
    WHERE channel_point_txid IS NOT NULL;

CREATE INDEX idx_ark_channels_client_created
    ON ark_channels(client_node_key, created_at, channel_id);

CREATE INDEX idx_ark_channels_phase_created
    ON ark_channels(phase, created_at ASC);

CREATE UNIQUE INDEX idx_ark_channels_reserved_scid
    ON ark_channels(reserved_scid);

CREATE UNIQUE INDEX idx_ark_channels_source
    ON ark_channels(oor_session_id, source_index)
    WHERE oor_session_id IS NOT NULL AND source_index IS NOT NULL;

CREATE INDEX idx_ask_results_expires
    ON ask_results(expires_at);

CREATE INDEX idx_asset_deposit_claims_status
    ON asset_deposit_claims(status);

CREATE UNIQUE INDEX idx_asset_deposits_outpoint
    ON asset_deposits(outpoint_hash, outpoint_index)
    WHERE outpoint_hash IS NOT NULL;

CREATE INDEX idx_asset_deposits_status
    ON asset_deposits(status);

CREATE INDEX idx_asset_engine_addresses_created_at
    ON asset_engine_addresses(created_at, address_id);

CREATE INDEX idx_asset_engine_proofs_owned
    ON asset_engine_proofs(owned, spent);

CREATE INDEX idx_asset_engine_receives_created_at
    ON asset_engine_receives(created_at, receive_id);

CREATE INDEX idx_asset_engine_transfers_created_at
    ON asset_engine_transfers(created_at);

CREATE INDEX idx_boarding_addresses_creation_time
    ON boarding_addresses(creation_time DESC);

CREATE INDEX idx_boarding_addresses_last_confirmed
    ON boarding_addresses(last_confirmed_height DESC);

CREATE INDEX idx_boarding_intents_conf_height
    ON boarding_intents(conf_height DESC);

CREATE INDEX idx_boarding_intents_creation_time
    ON boarding_intents(creation_time DESC);

CREATE INDEX idx_boarding_intents_pk_script
    ON boarding_intents(pk_script);

CREATE INDEX idx_boarding_intents_status
    ON boarding_intents(status);

CREATE UNIQUE INDEX idx_boarding_sweep_inputs_active_outpoint
    ON boarding_sweep_inputs(outpoint_hash, outpoint_index)
    WHERE status IN ('pending', 'published');

CREATE INDEX idx_boarding_sweep_inputs_outpoint
    ON boarding_sweep_inputs(outpoint_hash, outpoint_index);

CREATE INDEX idx_boarding_sweep_inputs_status
    ON boarding_sweep_inputs(status);

CREATE INDEX idx_boarding_sweeps_status
    ON boarding_sweeps(status);

CREATE INDEX idx_client_ledger_chain_txid
    ON ledger_entries(chain_txid)
    WHERE chain_txid IS NOT NULL;

CREATE INDEX idx_client_ledger_created
    ON ledger_entries(created_at DESC);

CREATE INDEX idx_client_ledger_credit
    ON ledger_entries(credit_account);

CREATE INDEX idx_client_ledger_debit
    ON ledger_entries(debit_account);

CREATE INDEX idx_client_ledger_event_type
    ON ledger_entries(event_type);

CREATE UNIQUE INDEX idx_client_ledger_idempotent_key
    ON ledger_entries(
        idempotency_key, event_type, debit_account, credit_account
    )
    WHERE idempotency_key IS NOT NULL;

CREATE UNIQUE INDEX idx_client_ledger_idempotent_round
    ON ledger_entries(round_id, event_type, debit_account, credit_account)
    WHERE round_id IS NOT NULL
      AND idempotency_key IS NULL;

CREATE UNIQUE INDEX idx_client_ledger_idempotent_session
    ON ledger_entries(session_id, event_type, debit_account, credit_account)
    WHERE session_id IS NOT NULL;

CREATE INDEX idx_client_ledger_round
    ON ledger_entries(round_id);

CREATE INDEX idx_client_ledger_round_uuid
    ON ledger_entries(round_uuid, event_type)
    WHERE round_uuid IS NOT NULL;

CREATE INDEX idx_client_tree_txids_tree
    ON client_tree_txids(round_id, client_key, tree_level);

CREATE INDEX idx_client_tree_txids_txid
    ON client_tree_txids(txid);

CREATE UNIQUE INDEX idx_credit_operations_op_key
    ON credit_operations(op_key)
    WHERE status != 2;

CREATE INDEX idx_credit_operations_status_created
    ON credit_operations(status, created_at ASC);

CREATE INDEX idx_dead_letters_actor
    ON dead_letters(actor_id, created_at DESC);

CREATE INDEX idx_dead_letters_source
    ON dead_letters(source, created_at DESC);

CREATE INDEX idx_mailbox_messages_available
    ON mailbox_messages(mailbox_id, priority DESC, available_at ASC, created_at ASC);

CREATE INDEX idx_mailbox_messages_correlation
    ON mailbox_messages(mailbox_id, correlation_key, id)
    WHERE correlation_key IS NOT NULL;

CREATE INDEX idx_mailbox_messages_lease
    ON mailbox_messages(lease_until)
    WHERE lease_until IS NOT NULL;

CREATE INDEX idx_mailbox_messages_promise
    ON mailbox_messages(promise_id)
    WHERE promise_id IS NOT NULL;

CREATE INDEX idx_oor_package_checkpoints_session
    ON oor_package_checkpoints(session_id, checkpoint_index ASC);

CREATE INDEX idx_oor_packages_direction_updated
    ON oor_packages(direction, updated_at DESC);

CREATE INDEX idx_oor_packages_status_cursor
    ON oor_packages (created_at DESC, session_id DESC);

CREATE UNIQUE INDEX idx_oor_session_registry_idempotency_key
    ON oor_session_registry(idempotency_key)
    WHERE idempotency_key IS NOT NULL AND status != 2;

CREATE INDEX idx_oor_session_registry_status_created
    ON oor_session_registry(status, created_at ASC);

CREATE INDEX idx_oor_session_registry_status_cursor
    ON oor_session_registry (created_at DESC, session_id DESC);

CREATE INDEX idx_oor_vtxo_bindings_session
    ON oor_vtxo_bindings(session_id);

CREATE INDEX idx_outbox_messages_domain_key
    ON outbox_messages(domain_key)
    WHERE domain_key IS NOT NULL;

CREATE INDEX idx_outbox_messages_pending
    ON outbox_messages(status, created_at)
    WHERE status = 'pending';

CREATE UNIQUE INDEX idx_owned_receive_scripts_idempotency_key
    ON owned_receive_scripts(idempotency_key)
    WHERE idempotency_key IS NOT NULL;

CREATE INDEX idx_pending_intent_anchors_intent_id
ON pending_intent_anchors (intent_id);

CREATE INDEX idx_pending_intents_kind
ON pending_intents (kind);

CREATE INDEX idx_pending_intents_kind_status
    ON pending_intents (kind, status);

CREATE INDEX idx_processed_messages_expires
    ON processed_messages(expires_at);

CREATE INDEX idx_round_asset_deposits_request_id
    ON round_asset_deposits(request_id);

CREATE INDEX idx_round_boarding_intents_round_id
    ON round_boarding_intents(round_id);

CREATE INDEX idx_rounds_commitment_txid
    ON rounds(commitment_txid);

CREATE INDEX idx_rounds_creation_time
    ON rounds(creation_time DESC);

CREATE INDEX idx_rounds_status
    ON rounds(status);

CREATE INDEX idx_unilateral_exit_jobs_status_updated
    ON unilateral_exit_jobs(status, updated_at DESC);

CREATE INDEX idx_utxo_log_block
    ON wallet_utxo_log(block_height);

CREATE INDEX idx_utxo_log_classification
    ON wallet_utxo_log(classified_as);

CREATE INDEX idx_utxo_log_outpoint
    ON wallet_utxo_log(outpoint_hash, outpoint_index);

CREATE UNIQUE INDEX idx_utxo_log_outpoint_event
    ON wallet_utxo_log(outpoint_hash, outpoint_index, event);

CREATE INDEX idx_vhtlc_recovery_jobs_state_updated
    ON vhtlc_recovery_jobs(state, updated_at DESC);

CREATE INDEX idx_vhtlc_recovery_jobs_swap_action
    ON vhtlc_recovery_jobs(swap_id, action);

CREATE INDEX idx_vhtlc_recovery_jobs_unroll_target
    ON vhtlc_recovery_jobs(
        unroll_target_outpoint_hash,
        unroll_target_outpoint_index
    )
    WHERE unroll_target_outpoint_hash IS NOT NULL;

CREATE INDEX idx_vtxo_ancestry_paths_vtxo
    ON vtxo_ancestry_paths(vtxo_outpoint_hash, vtxo_outpoint_index);

CREATE INDEX idx_vtxos_creation_time
    ON vtxos(creation_time DESC);

CREATE INDEX idx_vtxos_round_id
    ON vtxos(round_id);

CREATE INDEX idx_vtxos_spent
    ON vtxos(spent);

CREATE INDEX idx_vtxos_status
    ON vtxos(status);

CREATE TABLE ingress_quarantine (
    id TEXT PRIMARY KEY,
    lane TEXT NOT NULL,
    envelope BLOB NOT NULL,
    reason TEXT NOT NULL,
    attempts BIGINT NOT NULL DEFAULT 0,
    created_at BIGINT NOT NULL
);

CREATE INDEX ingress_quarantine_lane ON ingress_quarantine(lane, created_at, id);

CREATE TABLE ingress_receipts (
    id TEXT PRIMARY KEY,
    payload_hash BLOB NOT NULL,
    mailbox_id TEXT NOT NULL,
    consumed_at BIGINT NOT NULL,
    expires_at BIGINT NOT NULL
);

CREATE INDEX ingress_receipts_expiry ON ingress_receipts(expires_at, id);

CREATE TABLE internal_keys (
    -- id is the monotonically increasing surrogate key referenced by
    -- consumer tables' *_key_id foreign keys.
    id INTEGER PRIMARY KEY AUTOINCREMENT,

    -- pubkey is the 33-byte compressed public key.
    pubkey BLOB NOT NULL,

    -- key_family and key_index are the lnd KeyLocator that lets the wallet
    -- reconstruct the signing descriptor for this key.
    key_family BIGINT NOT NULL,
    key_index BIGINT NOT NULL,

    -- created_at is the Unix timestamp when the key was first registered.
    created_at BIGINT NOT NULL,

    -- A given (pubkey, key_family, key_index) triple maps to exactly one
    -- canonical row. Registering the same triple again is idempotent and
    -- returns the existing id; this guard turns an inconsistent
    -- re-registration into a hard error rather than a silently divergent
    -- second row.
    UNIQUE (pubkey, key_family, key_index),

    -- Compressed secp256k1 public keys are exactly 33 bytes. length()
    -- returns the byte count for BLOB (SQLite) and BYTEA (Postgres).
    CHECK (length(pubkey) = 33)
);

CREATE TABLE ledger_deposit_funding_inputs (
    -- input_hash and input_index identify the previous outpoint the funding
    -- transaction spent.
    input_hash BLOB NOT NULL,
    input_index INTEGER NOT NULL,

    -- deposit_hash and deposit_index identify the boarding deposit that
    -- funding transaction created. One input can fund only one deposit in
    -- practice, but the deposit is part of the key so a transaction paying
    -- two boarding addresses records both without either overwriting the
    -- other.
    deposit_hash BLOB NOT NULL,
    deposit_index INTEGER NOT NULL,

    -- created_at is the Unix timestamp the row was recorded.
    created_at BIGINT NOT NULL,

    PRIMARY KEY (input_hash, input_index, deposit_hash, deposit_index)
);

CREATE TABLE ledger_entries (
    entry_id INTEGER PRIMARY KEY AUTOINCREMENT,

    debit_account TEXT NOT NULL
        REFERENCES accounts(account_id),

    credit_account TEXT NOT NULL
        REFERENCES accounts(account_id),

    -- amount_sat is the entry amount in satoshis.
    amount_sat BIGINT NOT NULL CHECK (amount_sat > 0),

    -- round_id optionally links this entry to a round
    -- (16-byte UUID).
    round_id BLOB,

    -- session_id optionally links this entry to an OOR session
    -- (32-byte identifier). Kept as a distinct column from
    -- round_id so 16-byte rounds and 32-byte sessions do not
    -- share a type-overloaded column.
    session_id BLOB,

    -- idempotency_key is an optional outpoint-derived dedup
    -- key used by events that carry neither a round_id nor an
    -- OOR session_id (e.g. unilateral exit legs keyed by the
    -- exited VTXO's outpoint). Together with the partial unique
    -- index idx_client_ledger_idempotent_key below, it makes
    -- replay-after-crash a silent no-op for multi-leg events
    -- that would otherwise double-book on at-least-once
    -- delivery.
    idempotency_key BLOB,

    -- event_type classifies the entry.
    event_type TEXT NOT NULL
        REFERENCES ledger_event_types(event_type),

    -- description is a human-readable note.
    description TEXT NOT NULL,

    -- created_at is the Unix timestamp.
    created_at BIGINT NOT NULL,

    -- chain_txid, chain_vout, and confirmation_height are first-class
    -- chain metadata so history reads do not need to decode wallet
    -- UTXO idempotency keys on every query.
    chain_txid BLOB,
    chain_vout INTEGER,
    confirmation_height INTEGER, round_uuid TEXT,

    -- Debit and credit must target different accounts.
    CHECK (debit_account != credit_account)
);

CREATE TABLE ledger_event_types (
    event_type TEXT PRIMARY KEY
);

CREATE TABLE macaroons (
    id BLOB PRIMARY KEY,
    root_key BLOB NOT NULL
);

CREATE TABLE mailbox_messages (
    -- id is a UUIDv7 providing time-ordering and uniqueness.
    id TEXT PRIMARY KEY,

    -- mailbox_id identifies the target actor's mailbox.
    mailbox_id TEXT NOT NULL,

    -- message_type is the type name for deserialization dispatch.
    message_type TEXT NOT NULL,

    -- payload contains the TLV-encoded message data.
    payload BLOB NOT NULL,

    -- promise_id is set for Ask messages to track the response.
    -- NULL for Tell (fire-and-forget) messages.
    promise_id TEXT,

    -- callback_actor_id is set for DurableAsk messages to route the response.
    -- The response will be delivered to this actor's mailbox via outbox.
    -- NULL for regular Ask/Tell messages.
    callback_actor_id TEXT,

    -- correlation_id links DurableAsk requests to their responses.
    -- The response message will include this ID for matching.
    -- NULL for regular Ask/Tell messages.
    correlation_id TEXT,

    -- priority determines processing order (higher = more important).
    -- Used for restart messages which need front-of-queue processing.
    priority INTEGER NOT NULL DEFAULT 0,

    -- Lease management fields.
    -- lease_token is an opaque token that must match for Ack/Nack to succeed.
    -- This prevents stale acks from a previous lease holder after crash.
    lease_token TEXT,

    -- lease_until is the unix timestamp when the lease expires.
    -- After expiry, the message becomes available for redelivery.
    lease_until BIGINT,

    -- Delivery tracking fields.
    -- available_at is the unix timestamp when the message becomes available.
    -- Used for scheduling initial delivery and retry delays after Nack.
    available_at BIGINT NOT NULL,

    -- attempts tracks how many times delivery has been attempted.
    attempts INTEGER NOT NULL DEFAULT 0,

    -- max_attempts is the maximum delivery attempts before dead-lettering.
    max_attempts INTEGER NOT NULL DEFAULT 10,

    -- created_at is the unix timestamp when the message was enqueued.
    created_at BIGINT NOT NULL,

    -- correlation_key is an optional per-key FIFO lane. The claim
    -- query refuses to return a keyed row while an earlier same-key
    -- row is still in the mailbox (even one in backoff), so keyed
    -- messages process in order under transient Tell failures.
    -- Unkeyed (NULL) messages keep the global available_at ordering.
    correlation_key TEXT
);

CREATE TABLE oor_dispatch_attempts (
    idempotency_key TEXT PRIMARY KEY,
    session_id BLOB NOT NULL UNIQUE,
    request_data BLOB,
    created_at BIGINT NOT NULL
);

CREATE TABLE oor_package_checkpoints (
    -- session_id references the owning OOR package row.
    session_id BLOB NOT NULL,

    -- checkpoint_index is the zero-based order inside the package.
    checkpoint_index INTEGER NOT NULL CHECK (checkpoint_index >= 0),

    -- checkpoint_psbt stores one serialized finalized checkpoint PSBT.
    checkpoint_psbt BLOB NOT NULL,

    -- created_at is the unix timestamp when this index row was inserted.
    created_at BIGINT NOT NULL,

    -- Primary key keeps one checkpoint row per package index.
    PRIMARY KEY (session_id, checkpoint_index),

    -- Session foreign key keeps checkpoint rows tied to package lifecycle.
    FOREIGN KEY (session_id) REFERENCES oor_packages(session_id)
        ON DELETE CASCADE
);

CREATE TABLE oor_package_directions (
    -- direction is the persisted package direction code.
    direction INTEGER PRIMARY KEY NOT NULL,

    -- name is the stable string representation of the direction code.
    name TEXT NOT NULL UNIQUE
);

CREATE VIEW oor_package_status AS
SELECT p.session_id,
    CASE p.direction WHEN 1 THEN 1 ELSE 2 END AS direction,
    1 AS status, 'completed' AS phase, '' AS last_error,
    p.created_at, p.updated_at, 1 AS has_package
FROM oor_packages p
WHERE NOT EXISTS (
    SELECT 1 FROM oor_session_registry r WHERE r.session_id = p.session_id
);

CREATE TABLE oor_packages (
    -- session_id is the stable OOR session identifier (Ark txid bytes).
    session_id BLOB PRIMARY KEY NOT NULL,

    -- direction encodes local package direction:
    --   0 = incoming (received by this client)
    --   1 = outgoing (sent by this client)
    direction INTEGER NOT NULL,

    -- ark_psbt is the canonical Ark transaction package.
    ark_psbt BLOB NOT NULL,

    -- created_at is the unix timestamp when the row was first written.
    created_at BIGINT NOT NULL,

    -- updated_at is the unix timestamp of the last row update.
    updated_at BIGINT NOT NULL,

    -- Direction enum foreign key.
    FOREIGN KEY (direction) REFERENCES oor_package_directions(direction)
);

CREATE TABLE oor_recipient_cursors (
    -- recipient_pk_script is the tracked recipient script key.
    recipient_pk_script BLOB PRIMARY KEY NOT NULL,

    -- last_event_id is the last successfully processed event ID.
    last_event_id BIGINT NOT NULL,

    -- updated_at is the unix timestamp of the last cursor update.
    updated_at BIGINT NOT NULL,

    -- last_session_id is the last processed session for debugging.
    last_session_id BLOB
);

CREATE VIEW oor_registry_status AS
SELECT r.session_id,
    CASE WHEN p.session_id IS NULL THEN r.direction
        WHEN p.direction = 1 THEN 1 ELSE 2 END AS direction,
    CASE WHEN p.session_id IS NULL THEN r.status ELSE 1 END AS status,
    CASE WHEN p.session_id IS NULL THEN r.phase ELSE 'completed' END AS phase,
    CASE WHEN p.session_id IS NULL THEN COALESCE(r.last_error, '')
        ELSE '' END AS last_error,
    r.created_at,
    COALESCE(p.updated_at, r.updated_at) AS updated_at,
    CASE WHEN p.session_id IS NULL THEN 0 ELSE 1 END AS has_package
FROM oor_session_registry r
LEFT JOIN oor_packages p ON p.session_id = r.session_id;

CREATE TABLE oor_session_registry (
    -- session_id is the 32-byte OOR session identifier (Ark txid hash in v0).
    session_id BLOB NOT NULL,

    -- actor_id is the durable actor mailbox id for this session's per-session
    -- actor. Deterministically derived from session_id.
    actor_id TEXT NOT NULL,

    -- direction records whether this session is locally sent or received:
    --   1 = outgoing
    --   2 = incoming
    direction INTEGER NOT NULL,

    -- phase is the latest control-plane phase string (the OutgoingPhase /
    -- IncomingPhase value), kept as a queryable column for diagnostics and
    -- restore filtering.
    phase TEXT NOT NULL,

    -- idempotency_key is the outgoing-session idempotency key used to dedup a
    -- repeated StartTransferRequest. NULL for incoming sessions and for
    -- outgoing sessions started without an explicit key.
    idempotency_key TEXT,

    -- status is the coordinator-facing session status:
    --   0 = pending (in flight)
    --   1 = completed
    --   2 = failed
    status INTEGER NOT NULL,

    -- last_error stores the latest terminal failure reason.
    last_error TEXT,

    -- snapshot_data is the TLV-encoded per-session resume snapshot (the
    -- OutgoingSnapshot / IncomingSnapshot). It carries the signing material the
    -- session must replay with byte-for-byte after a restart (notably the
    -- operator co-signed checkpoint PSBTs past the point of no return). NULL
    -- only in the brief admission window before the session's first staged
    -- write.
    snapshot_data BLOB,

    -- snapshot_version is the encoding version of snapshot_data.
    snapshot_version INTEGER NOT NULL DEFAULT 0,

    -- flow_version is the permanent OOR flow version this session was
    -- conducted under (the protocol choreography, distinct from
    -- snapshot_version which only versions the resume blob's encoding). It is
    -- stamped write-once at creation and validated on load. The versions are
    -- zero-indexed, so the DEFAULT 0 is V1 (the Go zero value); V2 == 1, and
    -- so on.
    flow_version INTEGER NOT NULL DEFAULT 0,

    -- created_at is the unix timestamp when the row was first written.
    created_at BIGINT NOT NULL,

    -- updated_at is the unix timestamp of the latest row update.
    updated_at BIGINT NOT NULL,

    PRIMARY KEY (session_id)
);

CREATE VIEW oor_status AS
SELECT * FROM oor_package_status
UNION ALL
SELECT * FROM oor_registry_status;

CREATE TABLE oor_vtxo_binding_link_kinds (
    -- link_kind is the persisted relation code.
    link_kind INTEGER PRIMARY KEY NOT NULL,

    -- name is the stable string representation of the relation code.
    name TEXT NOT NULL UNIQUE
);

CREATE TABLE oor_vtxo_bindings (
    -- outpoint identifies the local VTXO outpoint linked to this package.
    outpoint_hash BLOB NOT NULL,

    -- outpoint_index is the output index of the local outpoint.
    outpoint_index INTEGER NOT NULL CHECK (outpoint_index >= 0),

    -- session_id references the OOR package linked to this outpoint.
    session_id BLOB NOT NULL,

    -- output_index identifies the package output index (incoming) or
    -- enumerated input index (outgoing consumed input).
    output_index INTEGER NOT NULL CHECK (output_index >= 0),

    -- link_kind encodes outpoint relation to package:
    --   0 = created_output (outpoint created by Ark package)
    --   1 = consumed_input (outpoint consumed by outgoing package)
    link_kind INTEGER NOT NULL,

    -- recipient script and amount are intentionally not duplicated here.
    -- They are derived from the referenced vtxos row via outpoint joins.

    -- created_at is the unix timestamp when the binding was created.
    created_at BIGINT NOT NULL,

    -- updated_at is the unix timestamp of the last binding update.
    updated_at BIGINT NOT NULL,

    -- Primary key allows both created-output and consumed-input bindings
    -- to coexist for the same local outpoint.
    PRIMARY KEY (outpoint_hash, outpoint_index, link_kind),

    -- Unique key prevents duplicate relation rows for one session member.
    UNIQUE (session_id, output_index, link_kind),

    -- Session foreign key keeps bindings tied to package lifecycle.
    FOREIGN KEY (session_id) REFERENCES oor_packages(session_id)
        ON DELETE CASCADE,

    -- Link-kind enum foreign key.
    FOREIGN KEY (link_kind) REFERENCES oor_vtxo_binding_link_kinds(link_kind),

    -- Outpoint foreign key enforces that bindings only reference local
    -- VTXOs known to the round/vtxo persistence tables.
    FOREIGN KEY (outpoint_hash, outpoint_index) REFERENCES vtxos(
        outpoint_hash, outpoint_index
    )
);

CREATE TABLE outbox_messages (
    -- id is a UUIDv7 providing time-ordering and uniqueness.
    id TEXT PRIMARY KEY,

    -- source_actor_id identifies the actor that created this message.
    source_actor_id TEXT NOT NULL,

    -- target_actor_id identifies the destination actor's mailbox.
    target_actor_id TEXT NOT NULL,

    -- message_type is the type name for deserialization dispatch.
    message_type TEXT NOT NULL,

    -- payload contains the TLV-encoded message data.
    payload BLOB NOT NULL,

    -- domain_key is an optional natural idempotency key.
    -- For example: "round:abc123:phase:nonces" ensures the same round/phase
    -- combination is only processed once by the receiver.
    domain_key TEXT,

    -- version is a monotonic counter for ordering within a domain.
    -- Higher versions supersede lower versions for the same domain_key.
    version INTEGER NOT NULL DEFAULT 0,

    -- status tracks the delivery lifecycle.
    -- Values: 'pending', 'completed', 'dead_letter'
    status TEXT NOT NULL DEFAULT 'pending',

    -- delivery_attempts tracks how many times delivery was attempted.
    delivery_attempts INTEGER NOT NULL DEFAULT 0,

    -- Claim management fields for concurrent publisher safety.
    -- claim_token is an opaque token set by ClaimOutboxBatch. CompleteOutbox
    -- and FailOutbox must present a matching token to mutate the message,
    -- preventing a slow publisher from completing a message that was already
    -- reclaimed by another publisher after lease expiry.
    claim_token TEXT,

    -- claimed_until is the unix timestamp when the current claim expires.
    -- After expiry, the message becomes available for reclaim.
    claimed_until BIGINT,

    -- created_at is the unix timestamp when the message was enqueued.
    created_at BIGINT NOT NULL,

    -- completed_at is the unix timestamp when delivery completed (or failed).
    completed_at BIGINT
);

CREATE TABLE owned_receive_script_sources (
    -- source is the persisted source code.
    source INTEGER PRIMARY KEY NOT NULL,

    -- name is the stable string representation of the source code.
    name TEXT NOT NULL UNIQUE
);

CREATE TABLE owned_receive_scripts (
    -- pk_script is the owned receive script primary key.
    pk_script BLOB PRIMARY KEY NOT NULL,

    -- client_key_id references the internal_keys registry row for the client
    -- wallet key used in the checkpoint taptree. The registry row carries the
    -- compressed pubkey plus the lnd KeyLocator. Declared nullable only for
    -- uniformity with the genuinely-optional internal_keys FKs (vtxos,
    -- round_vtxo_requests); in practice every owned receive script has a
    -- client key, so the write path always registers it first and the read
    -- path treats a NULL as an error.
    client_key_id BIGINT REFERENCES internal_keys(id),

    -- operator_pubkey is the operator key used in the checkpoint taptree.
    operator_pubkey BLOB NOT NULL,

    -- exit_delay is the CSV delay used in the timeout branch.
    exit_delay BIGINT NOT NULL,

    -- source labels how this script was discovered/registered:
    --   0 = wallet
    --   1 = rpc
    --   2 = sync
    source INTEGER NOT NULL CHECK (source IN (0, 1, 2)),

    -- created_at is the unix timestamp when this script was registered.
    created_at BIGINT NOT NULL,

    -- last_used_at is an optional unix timestamp of latest usage.
    last_used_at BIGINT, idempotency_key TEXT, registration_label TEXT, registration_expires_at BIGINT, registration_rpc_key TEXT, registration_completed_at BIGINT,

    -- Source enum foreign key.
    FOREIGN KEY (source) REFERENCES owned_receive_script_sources(source)
);

CREATE TABLE owned_wallet_scripts (
    -- pk_script is the raw output script, and its own identity.
    pk_script BLOB PRIMARY KEY,

    -- source names the mint site, so an operator reading the table can tell
    -- a receive address from a sweep or change destination.
    --
    -- The neighbouring owned_receive_scripts constrains its own source column
    -- with a foreign key into a lookup table. This column deliberately does
    -- not. That column is a discovery classification the OOR protocol reasons
    -- over, where an unrecognised value would change behaviour; this one is
    -- operator-facing provenance that nothing reads back, and every writer is
    -- a Go constant in this repository. A lookup table would buy a constraint
    -- on a value no code branches on, at the cost of a second table and a
    -- migration every time a new mint site appears.
    source TEXT NOT NULL,

    -- created_at is the Unix timestamp the script was recorded.
    created_at BIGINT NOT NULL
);

CREATE TABLE pending_board_intents (
    intent_id BLOB PRIMARY KEY
        REFERENCES pending_intents(intent_id),

    -- target_vtxo_count mirrors BoardRequest.TargetVTXOCount: zero collapses
    -- the confirmed boarding balance into one VTXO, non-zero fans it out.
    target_vtxo_count INTEGER NOT NULL DEFAULT 0
        CHECK (target_vtxo_count >= 0)
);

CREATE TABLE pending_intent_anchors (
    -- The anchored outpoint. For kind='board' this is a confirmed boarding
    -- outpoint; for kind='send_onchain' a reserved forfeit VTXO outpoint.
    outpoint_hash BLOB NOT NULL CHECK (length(outpoint_hash) = 32),
    outpoint_index INTEGER NOT NULL CHECK (outpoint_index >= 0),

    -- The owning intent header. Deleting an intent requires deleting its
    -- anchors and detail row in the same transaction (the store does this
    -- explicitly rather than relying on cascade semantics differing across
    -- backends).
    intent_id BLOB NOT NULL REFERENCES pending_intents(intent_id),

    -- One anchor row per outpoint across ALL intents: a newer intent that
    -- claims an already-anchored outpoint rebinds it (upsert), preserving
    -- the pending_board_requests semantics where a fresh Board call took
    -- over the rows of a prior one.
    PRIMARY KEY (outpoint_hash, outpoint_index)
);

CREATE TABLE pending_intent_kinds (
    kind TEXT PRIMARY KEY
);

CREATE TABLE pending_intents (
    -- intent_id is a 32-byte identifier derived in Go by hashing the intent
    -- kind, the sorted anchor outpoints, and the payload's canonical field
    -- encoding. Re-persisting the same logical intent upserts; a tampered
    -- detail row no longer hashes to its id and is dropped on replay.
    intent_id BLOB PRIMARY KEY CHECK (length(intent_id) = 32),

    -- kind discriminates which detail table holds this intent's parameters.
    kind TEXT NOT NULL REFERENCES pending_intent_kinds(kind),

    -- requested_at_unix is when the user issued the intent. Replay
    -- diagnostics surface it; newer intents win when reconciling.
    requested_at_unix BIGINT NOT NULL CHECK (requested_at_unix > 0)
, status TEXT NOT NULL DEFAULT 'pending', failure_reason TEXT, failure_code INTEGER NOT NULL DEFAULT 0);

CREATE TABLE pending_send_intents (
    intent_id BLOB PRIMARY KEY
        REFERENCES pending_intents(intent_id),

    -- dest_pkscript is the on-chain destination script of the leave output.
    dest_pkscript BLOB NOT NULL CHECK (length(dest_pkscript) > 0),

    -- target_amount_sat is the exact amount to land at the destination in
    -- bounded mode; zero in sweep-all mode.
    target_amount_sat BIGINT NOT NULL CHECK (target_amount_sat >= 0),

    -- sweep_all marks the sweep-all mode where the single leave output
    -- absorbs the seal-time residual instead of a fixed amount plus change.
    sweep_all INTEGER NOT NULL CHECK (sweep_all IN (0, 1)),

    -- operator_key is the operator pubkey for the change-VTXO policy
    -- template. NULL in sweep-all mode (no change VTXO is built).
    operator_key BLOB
        CHECK (operator_key IS NULL OR length(operator_key) = 33),

    -- vtxo_exit_delay is the CSV delay of the change VTXO's exit path.
    -- Unused (zero) in sweep-all mode.
    vtxo_exit_delay INTEGER NOT NULL DEFAULT 0
        CHECK (vtxo_exit_delay >= 0),

    -- dust_limit_sat is the change-VTXO dust floor used for the defensive
    -- re-validation on replay. Unused (zero) in sweep-all mode.
    dust_limit_sat BIGINT NOT NULL DEFAULT 0
        CHECK (dust_limit_sat >= 0)
);

CREATE TABLE processed_messages (
    -- id is the message ID that was processed.
    id TEXT PRIMARY KEY,

    -- actor_id identifies which actor processed this message.
    actor_id TEXT NOT NULL,

    -- processed_at is the unix timestamp when processing completed.
    processed_at BIGINT NOT NULL,

    -- expires_at is the unix timestamp after which this entry can be deleted.
    -- Should exceed the maximum possible redelivery window.
    expires_at BIGINT NOT NULL
);

CREATE TABLE round_admission_deadlines (
    round_id TEXT PRIMARY KEY,
    expires_at BIGINT NOT NULL,
    closed BOOLEAN NOT NULL DEFAULT FALSE
);

CREATE TABLE round_asset_deposits (
    round_id TEXT NOT NULL REFERENCES rounds(round_id) ON DELETE CASCADE,
    request_id TEXT NOT NULL REFERENCES asset_deposits(request_id),

    -- input_index and input_signature are the client's signature of the
    -- deposit input, which a restarted client needs to resume the round.
    input_index INTEGER NOT NULL CHECK (input_index >= 0),
    input_signature BLOB NOT NULL,

    PRIMARY KEY (round_id, request_id)
);

CREATE TABLE round_boarding_intents (
    -- round_id links to the parent round.
    round_id TEXT NOT NULL,

    -- outpoint_hash and outpoint_index reference the boarding_intents table.
    -- This is also the BoardingRequest.Outpoint field.
    outpoint_hash BLOB NOT NULL,
    outpoint_index INTEGER NOT NULL,

    -- BoardingRequest.ClientKey - 33-byte compressed public key.
    client_key BLOB NOT NULL,

    -- BoardingRequest.OperatorKey - 33-byte compressed public key.
    operator_key BLOB NOT NULL,

    -- BoardingRequest.ExitDelay - CSV delay for unilateral timeout.
    exit_delay INTEGER NOT NULL,

    -- policy_template is the semantic arkscript policy for this boarding
    -- request. This is the authoritative representation; the decomposed key
    -- and delay columns remain as denormalized standard-policy helpers.
    policy_template BLOB,

    -- BoardingRequest.TxProof - TLV-encoded proof.TxProof.
    -- NULL if the Option is None (server verifies via chain source).
    tx_proof BLOB,

    -- input_index is the position of this boarding input in the commitment tx.
    -- NULL until commitment tx is built.
    input_index INTEGER,

    -- input_signature is the client's schnorr signature for this boarding input.
    -- NULL until signatures are generated.
    input_signature BLOB,

    PRIMARY KEY (round_id, outpoint_hash, outpoint_index),
    FOREIGN KEY (round_id) REFERENCES rounds(round_id) ON DELETE CASCADE,
    FOREIGN KEY (outpoint_hash, outpoint_index)
        REFERENCES boarding_intents(outpoint_hash, outpoint_index)
);

CREATE TABLE round_client_trees (
    -- round_id links to the parent round.
    round_id TEXT NOT NULL,

    -- client_key is the 33-byte compressed public key identifying the client.
    client_key BLOB NOT NULL,

    -- tree_data is the TLV-encoded tree.Tree.
    tree_data BLOB NOT NULL,

    PRIMARY KEY (round_id, client_key),
    FOREIGN KEY (round_id) REFERENCES rounds(round_id) ON DELETE CASCADE
);

CREATE TABLE round_statuses (
    id BIGINT PRIMARY KEY,
    status_name TEXT UNIQUE NOT NULL
);

CREATE TABLE round_vtxo_requests (
    -- round_id links to the parent round.
    round_id TEXT NOT NULL,

    -- request_index preserves request order.
    request_index INTEGER NOT NULL,

    -- VTXORequest.Amount - value in satoshis.
    amount BIGINT NOT NULL,

    -- VTXORequest.PkScript - output script for the VTXO.
    pk_script BLOB NOT NULL,

    -- VTXORequest.Expiry - CSV delay for unilateral exit.
    expiry INTEGER NOT NULL,

    -- policy_template is the semantic arkscript policy for this requested
    -- output. This is the authoritative representation; the decomposed key
    -- and delay columns remain as denormalized standard-policy helpers.
    policy_template BLOB,

    -- VTXORequest.ClientKey - 33-byte compressed public key.
    client_pubkey BLOB NOT NULL,

    -- VTXORequest.OperatorKey - 33-byte compressed public key.
    operator_pubkey BLOB NOT NULL,

    -- owner_key_id references the internal_keys registry row for the local
    -- owner descriptor (the client_pubkey paired with its lnd KeyLocator).
    -- NULL means the request is foreign-owned: it has no local owner
    -- descriptor and must not be persisted as local balance when the round
    -- confirms. This replaces the old -1/-1 sentinel locator.
    owner_key_id BIGINT REFERENCES internal_keys(id),

    -- signing_key_id references the internal_keys registry row for the
    -- signing descriptor (signing_pubkey paired with its lnd KeyLocator).
    signing_key_id BIGINT REFERENCES internal_keys(id), origin INTEGER NOT NULL DEFAULT 0
    CHECK (origin BETWEEN 0 AND 4), refresh_source_hash BLOB
    CHECK (refresh_source_hash IS NULL OR length(refresh_source_hash) = 32), refresh_source_index BIGINT
    CHECK (
        (refresh_source_hash IS NULL AND refresh_source_index IS NULL)
        OR
        (refresh_source_hash IS NOT NULL AND refresh_source_index IS NOT NULL
         AND refresh_source_index BETWEEN 0 AND 4294967295)
    ),

    PRIMARY KEY (round_id, request_index),
    FOREIGN KEY (round_id) REFERENCES rounds(round_id) ON DELETE CASCADE
);

CREATE TABLE rounds (
    -- round_id is the unique identifier assigned by the server.
    round_id TEXT PRIMARY KEY NOT NULL,

    -- start_height is the block height when the round was created. Used as
    -- a HeightHint for confirmation registration when restoring from disk.
    start_height INTEGER NOT NULL DEFAULT 0,

    -- confirmation_height is the block height at which the commitment tx
    -- was confirmed. NULL until confirmed on-chain.
    confirmation_height INTEGER,

    -- confirmation_block_hash is the 32-byte hash of the block containing
    -- the commitment transaction. NULL until confirmed on-chain.
    confirmation_block_hash BLOB,

    -- commitment_tx is the serialized wire.MsgTx (binary).
    -- NULL until the server constructs the commitment transaction.
    commitment_tx BLOB,

    -- commitment_txid is the 32-byte hash of the commitment transaction.
    -- Indexed for efficient lookup by txid.
    commitment_txid BLOB,

    -- vtxt_tree is the TLV-encoded tree.Tree (Virtual Transaction Tree).
    -- NULL until the server provides the tree structure.
    vtxt_tree BLOB,

    -- status tracks round lifecycle combined with FSM state.
    -- At persistence time, this is always 'input_sig_sent' (point of no return).
    -- Transitions to 'confirmed', 'failed', or 'archived' as round progresses.
    status TEXT NOT NULL DEFAULT 'input_sig_sent',

    -- creation_time is the unix epoch timestamp when this round was created.
    creation_time BIGINT NOT NULL,

    -- last_update_time is the unix epoch timestamp of the last update.
    last_update_time BIGINT NOT NULL,

    -- flow_version records the per-round flow version: the choreography
    -- rules under which this round was created. The operator stamps it and
    -- the client records the same value from the batch info. It never
    -- changes. The versions are zero-indexed, so the only understood value
    -- today is 0 (V1); a future, genuinely different round flow is added
    -- additively (V2 == 1, and so on). NOT NULL DEFAULT 0 keeps every row a
    -- valid V1 round.
    flow_version INTEGER NOT NULL DEFAULT 0, sweep_delay INTEGER NOT NULL DEFAULT 0,

    FOREIGN KEY (status) REFERENCES round_statuses(status_name)
);

CREATE TABLE spending_reservations (
    -- outpoint_hash identifies the reserved VTXO outpoint. The 32-byte
    -- length check rejects truncated or malformed hashes at the DB layer.
    outpoint_hash BLOB NOT NULL CHECK (length(outpoint_hash) = 32),

    -- outpoint_index is the output index of the reserved outpoint.
    outpoint_index INTEGER NOT NULL CHECK (outpoint_index >= 0),

    -- owner_kind encodes the reservation owner type:
    --   0 = oor outgoing session
    owner_kind INTEGER NOT NULL,

    -- owner_id is the owner's stable identifier (e.g. the OOR session id, a
    -- 32-byte hash). The length check mirrors outpoint_hash.
    owner_id BLOB NOT NULL CHECK (length(owner_id) = 32),

    -- created_at is the unix timestamp when the reservation was created.
    created_at BIGINT NOT NULL,

    -- Primary key keeps one reservation row per reserved outpoint.
    PRIMARY KEY (outpoint_hash, outpoint_index)
);

CREATE TABLE unilateral_exit_jobs (
    -- target_outpoint_hash identifies the target transaction.
    target_outpoint_hash BLOB NOT NULL,

    -- target_outpoint_index identifies the target output index.
    target_outpoint_index INTEGER NOT NULL CHECK (
        target_outpoint_index >= 0
    ),

    -- actor_id is the durable actor mailbox id for this target job.
    actor_id TEXT NOT NULL,

    -- status is the control-plane job status:
    --   0 = pending
    --   1 = materializing
    --   2 = csv_pending
    --   3 = sweeping (sweep broadcast, awaiting confirmation)
    --   4 = completed
    --   5 = failed
    --   6 = sweep_broadcasting (sweep built, not yet submitted)
    status INTEGER NOT NULL,

    -- trigger identifies what started the job:
    --   0 = manual
    --   1 = critical_expiry
    --   2 = restart
    --   3 = fraud_spend
    trigger INTEGER NOT NULL,

    -- last_error stores the latest terminal or diagnostic error string.
    last_error TEXT,

    -- sweep_txid is the 32-byte txid of the final sweep transaction.
    -- NULL until the sweep is broadcast.
    sweep_txid BLOB,

    -- created_at is the unix timestamp when the row was first written.
    created_at BIGINT NOT NULL,

    -- updated_at is the unix timestamp of the latest row update.
    updated_at BIGINT NOT NULL,

    -- exit_policy_kind is the durable policy identity for this job so
    -- policy-specific unroll jobs (e.g. vHTLC recovery) restart with
    -- the same final spend policy.
    exit_policy_kind TEXT NOT NULL DEFAULT 'standard_vtxo_timeout',

    -- exit_policy_ref is the optional policy-specific reference
    -- (e.g. the vHTLC recovery job id) used to route job events back
    -- to the registering policy owner.
    exit_policy_ref TEXT,

    PRIMARY KEY (target_outpoint_hash, target_outpoint_index)
);

CREATE TABLE utxo_classifications (
    classification TEXT PRIMARY KEY
);

CREATE TABLE utxo_events (
    event TEXT PRIMARY KEY
);

CREATE TABLE vhtlc_recovery_jobs (
    -- id is the daemon-owned recovery identifier returned to callers and used
    -- in logs. It is distinct from request_id so retries can be idempotent
    -- without forcing the caller to pick the durable row id.
    id TEXT PRIMARY KEY,

    -- request_id is the caller-owned idempotency key. Repeating a request with
    -- the same request_id returns the existing row only when the durable
    -- parameters match.
    request_id TEXT NOT NULL UNIQUE,

    -- swap_id links the recovery action back to the swap's durable state. The
    -- swap table remains the source of truth for swap lifecycle and preimage
    -- material.
    swap_id BLOB NOT NULL,

    -- direction records which side of the swap owns this recovery action. It
    -- is intentionally denormalized for logs and SQL/Grafana queries.
    direction TEXT NOT NULL CHECK (
        direction IN ('pay', 'receive', 'server_in', 'server_out')
    ),

    -- action selects the unilateral vHTLC leaf this job is allowed to spend.
    -- Cooperative refund with the receiver is not a recovery action; it stays
    -- on the cooperative OOR path.
    action TEXT NOT NULL CHECK (
        action IN ('claim', 'refund_without_receiver')
    ),

    -- state is the recovery FSM state. Terminal states are completed,
    -- cancelled, and failed. waiting_for_target and building_exit_spend are
    -- written by the execution-layer PR; this schema accepts them now so the
    -- later worker can restart from every pipeline boundary. cancelled means
    -- cooperative resolution won before recovery spent on-chain; failed means
    -- recovery needs operator attention.
    state TEXT NOT NULL CHECK (state IN (
        'armed',
        'unroll_started',
        'waiting_for_target',
        'waiting_for_csv',
        'building_exit_spend',
        'exit_spend_built',
        'submitting_exit_spend',
        'exit_spend_pending_confirmation',
        'completed',
        'cancelled',
        'failed'
    )),

    -- vtxo_* identifies the vHTLC VTXO that the unroll subsystem must
    -- materialize on-chain before this recovery can build its final exit
    -- spend.
    vtxo_txid BLOB NOT NULL,
    vtxo_vout INTEGER NOT NULL CHECK (vtxo_vout >= 0),
    vtxo_amount_sat BIGINT NOT NULL CHECK (vtxo_amount_sat > 0),

    -- *_pubkey columns are the vHTLC policy participants needed to reconstruct
    -- and validate the output script. They are public keys, not private
    -- signing material.
    sender_pubkey BLOB NOT NULL,
    receiver_pubkey BLOB NOT NULL,
    server_pubkey BLOB NOT NULL,

    -- Timelock and CSV parameters reconstruct the exact vHTLC policy leaves.
    -- refund_locktime is stored as SQLite INTEGER/sqlc int32 even though
    -- Bitcoin locktimes are unsigned; policy construction validates it before
    -- converting to wire-format locktime values. The CSV parameters are copied
    -- into the recovery row so the job can restart without depending on
    -- in-memory swap FSM state.
    refund_locktime INTEGER NOT NULL CHECK (refund_locktime > 0),
    unilateral_claim_delay INTEGER NOT NULL CHECK (
        unilateral_claim_delay > 0
    ),
    unilateral_refund_delay INTEGER NOT NULL CHECK (
        unilateral_refund_delay > 0
    ),
    unilateral_refund_without_receiver_delay INTEGER NOT NULL CHECK (
        unilateral_refund_without_receiver_delay > 0
    ),

    -- preimage_hash is safe to persist and log. It is the stable lookup key
    -- for claim-preimage material.
    preimage_hash BLOB NOT NULL,

    -- claim_preimage is nullable secret witness material. It is populated only
    -- for cross-process claim recovery where the daemon cannot call an
    -- in-process swap preimage resolver. The value must never be logged.
    claim_preimage BLOB,

    -- signer_key_* identifies the wallet key that signs the exit spend. It is
    -- a key locator, not a private key.
    signer_key_family INTEGER NOT NULL,
    signer_key_index INTEGER NOT NULL,

    -- destination_script is the wallet-controlled output script that receives
    -- recovered funds once the vHTLC exit spend confirms.
    destination_script BLOB NOT NULL,

    -- max_fee_rate_sat_per_kw caps the fee rate, in sat/kw, that the recovery
    -- worker may pay for the final exit spend. If the estimator exceeds this
    -- cap, recovery pauses/fails according to the worker policy rather than
    -- silently overpaying.
    max_fee_rate_sat_per_kw INTEGER NOT NULL CHECK (
        max_fee_rate_sat_per_kw > 0
    ),

    -- unroll_target_outpoint_* records the materialized on-chain output once
    -- unroll has produced it. Until then these columns remain NULL and the
    -- recovery job watches the unroll job for progress.
    unroll_target_outpoint_hash BLOB,
    unroll_target_outpoint_index INTEGER CHECK (
        unroll_target_outpoint_index IS NULL OR
        unroll_target_outpoint_index >= 0
    ),

    -- exit_policy_kind is the unroll policy kind registered by this recovery
    -- action. The CHECK is local to vHTLC recovery because this table owns only
    -- the vHTLC policy variants; generic unroll policy extensibility lives on
    -- the unilateral-exit job's exit-policy identity.
    exit_policy_kind TEXT NOT NULL CHECK (exit_policy_kind IN (
        'vhtlc_claim',
        'vhtlc_refund_without_receiver'
    )),

    -- exit_tx is the exact signed exit transaction persisted before broadcast.
    -- exit_txid is denormalized for log/search convenience. cooperative_txid
    -- records the transaction that made recovery unnecessary when the job is
    -- cancelled by a cooperative resolution.
    exit_tx BLOB,
    exit_txid BLOB,
    cooperative_txid BLOB,

    -- last_error is the latest retry or terminal failure detail. cancel_reason
    -- records why recovery was cancelled, usually because cooperative
    -- settlement won the race.
    last_error TEXT,
    cancel_reason TEXT,

    -- *_at columns are unix timestamps used for restart ordering, operator
    -- runbooks, and SQL/Grafana observability without requiring a separate
    -- metrics surface in v1.
    created_at BIGINT NOT NULL,
    updated_at BIGINT NOT NULL,
    armed_at BIGINT,
    escalated_at BIGINT,
    target_detected_at BIGINT,
    exit_tx_built_at BIGINT,
    exit_tx_broadcast_at BIGINT,
    terminal_at BIGINT,

    -- At most one claim and one refund-without-receiver recovery can
    -- exist per swap per target VTXO outpoint. A refreshed vHTLC
    -- re-arms recovery under a new generation (a new outpoint), so
    -- the outpoint is part of the key; retries by swap/action/target
    -- stay safe when the caller lost the original request_id.
    UNIQUE(swap_id, action, vtxo_txid, vtxo_vout)
);

CREATE TABLE "vtxo_ancestry_paths" (
    -- vtxo_outpoint_hash and vtxo_outpoint_index identify the parent VTXO
    -- in the vtxos table.
    vtxo_outpoint_hash BLOB NOT NULL,
    vtxo_outpoint_index INTEGER NOT NULL,

    -- path_order is the deterministic ordinal of this fragment within
    -- the parent VTXO's ancestry, starting at 0. Persists the order
    -- chosen by the indexer (typically grouped by commitment_txid) so
    -- the unroller's broadcast plan is reproducible across restarts.
    path_order INTEGER NOT NULL,

    -- commitment_txid is the 32-byte commitment tx hash anchoring this
    -- fragment. Rows for one VTXO may share a commitment_txid: an OOR
    -- spend whose inputs sat at different leaves of one commitment tree
    -- persists one row per leaf. Fragment identity is the
    -- (commitment_txid, tree_path) pair, enforced in Go
    -- (upsertAncestryPaths).
    commitment_txid BLOB NOT NULL,

    -- tree_path is the TLV-encoded extracted tree.Tree fragment from the
    -- batch root to the input VTXO leaf served by this fragment.
    tree_path BLOB NOT NULL,

    -- tree_depth is the depth of the served leaf within this fragment's
    -- tree. Worst-case unilateral-exit timing for the parent VTXO is
    -- max(tree_depth) across all fragments.
    tree_depth INTEGER NOT NULL,

    -- input_indices is a length-prefixed BE-uint32 list of Ark tx input
    -- indices (within the OOR Ark tx that produced the parent VTXO)
    -- that this fragment serves. Empty for round-direct VTXOs.
    --
    -- No SQL-level DEFAULT here: INSERT statements always pass an
    -- explicit value (empty length-prefixed slice for round-direct
    -- rows). A `DEFAULT X''` literal works on SQLite but is parsed by
    -- Postgres as a bit-string and rejected against the BYTEA column.
    input_indices BLOB NOT NULL,

    -- commitment_height is the on-chain confirmation height of the
    -- commitment tx anchoring this ancestry fragment. It is the tightest
    -- sound floor for the unroller's proof-node confirmation-watch
    -- height hint (nothing in a VTXO's proof graph confirms before its
    -- commitment tx). DEFAULT 0 means unknown: rows persisted before the
    -- column existed, and rows whose producer did not populate it, read
    -- back as 0 and make the unroller fall back to a bounded lookback
    -- floor.
    commitment_height INTEGER NOT NULL DEFAULT 0,

    PRIMARY KEY (vtxo_outpoint_hash, vtxo_outpoint_index, path_order),
    FOREIGN KEY (vtxo_outpoint_hash, vtxo_outpoint_index)
        REFERENCES vtxos(outpoint_hash, outpoint_index)
        ON DELETE CASCADE,

    -- path_order must be a small non-negative ordinal. The active
    -- fragment-count cap (MaxAncestryFragments) is well under 64;
    -- this CHECK guards against a caller persisting a row at a
    -- nonsense ordinal (e.g. negative, or a uint32 round-trip from
    -- malformed wire data) without coupling the schema to the exact
    -- runtime cap.
    CHECK (path_order >= 0 AND path_order < 64)
);

CREATE TABLE vtxo_manual_exit_options (
    outpoint_hash BLOB NOT NULL,
    outpoint_index INTEGER NOT NULL,
    sweep_script BLOB NOT NULL,
    fee_rate_sat_per_vbyte BIGINT NOT NULL CHECK (fee_rate_sat_per_vbyte >= 0),
    PRIMARY KEY (outpoint_hash, outpoint_index),
    FOREIGN KEY (outpoint_hash, outpoint_index)
        REFERENCES vtxos (outpoint_hash, outpoint_index) ON DELETE CASCADE
);

CREATE TABLE vtxos (
    -- outpoint_hash and outpoint_index form the VTXO outpoint (primary key).
    outpoint_hash BLOB NOT NULL,
    outpoint_index INTEGER NOT NULL,

    -- round_id links to the round that created this VTXO.
    round_id TEXT NOT NULL,

    -- amount is the value in satoshis.
    amount BIGINT NOT NULL,

    -- pk_script is the output script for this VTXO.
    pk_script BLOB NOT NULL,

    -- expiry is the CSV delay in blocks.
    expiry INTEGER NOT NULL,

    -- policy_template is the semantic arkscript policy for this VTXO.
    -- This is the authoritative representation; the decomposed key and delay
    -- columns remain as denormalized standard-policy helpers.
    policy_template BLOB,

    -- client_key_id references the internal_keys registry row for the local
    -- ownership (client) wallet key. The registry row carries the compressed
    -- pubkey plus the lnd KeyLocator needed to reconstruct the signing
    -- descriptor. Nullable because the round store can create a minimal VTXO
    -- row before the VTXO manager heals it with the full descriptor.
    client_key_id BIGINT REFERENCES internal_keys(id),

    -- operator_pubkey is the 33-byte compressed operator public key.
    operator_pubkey BLOB NOT NULL,

    -- batch_expiry is the absolute block height at which the batch expires
    -- (when the operator can sweep via the batch-level timelock). Zero value
    -- is used for VTXOs created via the round store before the VTXO manager
    -- fills in the full metadata via ON CONFLICT DO UPDATE.
    batch_expiry INTEGER NOT NULL,

    -- created_height is the block height when this VTXO was created.
    -- Zero for same reason.
    created_height INTEGER NOT NULL,

    -- commitment_txid is the 32-byte txid of the commitment transaction that
    -- anchors this VTXO's tree on-chain. Empty blob until the VTXO manager
    -- fills in the full metadata via ON CONFLICT DO UPDATE.
    commitment_txid BLOB NOT NULL,

    -- spent indicates if this VTXO has been used.
    spent BOOLEAN NOT NULL DEFAULT FALSE,

    -- status tracks VTXO lifecycle (vtxo.VTXOStatus enum):
    --   0 = Live (default)
    --   1 = PendingForfeit
    --   2 = Forfeiting
    --   3 = Forfeited
    --   4 = Spent
    --   5 = UnilateralExit
    --   6 = Failed
    --   7 = Spending
	--   8 = Expired
	--   9 = RecoveryOnly
    status INTEGER NOT NULL DEFAULT 0,

    -- forfeit_round_id is the round in which this VTXO is being forfeited.
    -- NULL unless VTXO is in Forfeiting or Forfeited status.
    forfeit_round_id TEXT,

    -- forfeit_tx is the serialized wire.MsgTx (binary) of the forfeit tx.
    -- Persisted when entering Forfeiting state for crash recovery.
    forfeit_tx BLOB,

    -- forfeit_txid is the 32-byte hash of the forfeit transaction.
    -- Set when the forfeit is confirmed (transition to Forfeited state).
    forfeit_txid BLOB,

    -- replaced_by_hash is the outpoint hash of the replacement VTXO.
    replaced_by_hash BLOB,

    -- replaced_by_index is the outpoint index of the replacement VTXO.
    replaced_by_index INTEGER,

    -- creation_time is the unix epoch timestamp when this VTXO was created.
    creation_time BIGINT NOT NULL,

    -- last_update_time is the unix epoch timestamp when this VTXO was last
    -- modified, such as when it was marked as spent.
    last_update_time BIGINT NOT NULL,

    -- chain_depth tracks the number of OOR checkpoint hops between
    -- this VTXO and the most recent on-chain commitment. Round-created
    -- VTXOs have chain_depth 0.
    chain_depth INTEGER NOT NULL DEFAULT 0,

    -- construction_version records the per-VTXO construction version: the
    -- rules under which this VTXO was built and must be spent or exited. It
    -- is stamped at creation and never changes. The versions are
    -- zero-indexed, so the only understood value today is 0 (V1); a future,
    -- genuinely different construction is added additively (V2 == 1, and so
    -- on). NOT NULL DEFAULT 0 keeps every row a valid V1 object.
    construction_version INTEGER NOT NULL DEFAULT 0, taproot_asset_root BLOB
    CHECK (taproot_asset_root IS NULL OR length(taproot_asset_root) = 32), taproot_asset_ref TEXT
    CHECK (taproot_asset_ref IS NULL OR length(taproot_asset_ref) BETWEEN 1 AND 512), taproot_asset_amount BLOB
    CHECK (taproot_asset_amount IS NULL OR length(taproot_asset_amount) = 8), taproot_asset_sealed_package BLOB
    CHECK (
        (taproot_asset_root IS NULL AND taproot_asset_ref IS NULL
         AND taproot_asset_amount IS NULL
         AND taproot_asset_sealed_package IS NULL)
        OR
        (taproot_asset_root IS NOT NULL AND taproot_asset_ref IS NOT NULL
         AND taproot_asset_amount IS NOT NULL)
    ),

    PRIMARY KEY (outpoint_hash, outpoint_index),
    FOREIGN KEY (round_id) REFERENCES rounds(round_id)
);

CREATE TABLE wallet_fee_split (
    singleton INTEGER PRIMARY KEY CHECK (singleton = 1),
    candidate BLOB NOT NULL
);

CREATE TABLE wallet_utxo_log (
    entry_id INTEGER PRIMARY KEY AUTOINCREMENT,

    -- outpoint_hash is the transaction hash (32 bytes).
    outpoint_hash BLOB NOT NULL,

    -- outpoint_index is the output index.
    outpoint_index INTEGER NOT NULL,

    -- amount_sat is the UTXO value.
    amount_sat BIGINT NOT NULL,

    -- event is 'created' or 'spent'.
    event TEXT NOT NULL
        REFERENCES utxo_events(event),

    -- block_height is the block where this change occurred.
    block_height INTEGER NOT NULL,

    -- classified_as categorizes the UTXO event.
    classified_as TEXT NOT NULL
        REFERENCES utxo_classifications(classification),

    -- created_at is the Unix timestamp when this entry was
    -- recorded.
    created_at BIGINT NOT NULL
);

