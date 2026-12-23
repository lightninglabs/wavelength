-- Admission never replaces a session already owned by another caller.
-- name: InsertReceiveSwap :execrows
INSERT INTO receive_swaps (
    payment_hash, amount_sat, payer_fee_msat, state, invoice, preimage,
    deadline_unix, client_pubkey, payment_addr, operator_pubkey,
    swap_server_pubkey, settlement_type, refund_locktime,
    unilateral_claim_delay, unilateral_refund_delay,
    unilateral_refund_without_receiver_delay, vhtlc_pkscript,
    vhtlc_policy_template, vhtlc_outpoint, vhtlc_amount,
    pending_htlc_ack_cursor, claim_receive_pubkey, claim_receive_pkscript,
    claim_session_id, claim_recovery_id, intervention_reason,
    requested_amount_sat, available_credit_sat, attached_credit_sat,
    dust_limit_sat, reserved_scid, channel_receive_enabled, channel_id,
    created_at_unix, updated_at_unix, request_id, memo, asset_ref,
    asset_amount, taproot_asset_root, claim_attempt
) VALUES (
    $1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15,
    $16, $17, $18, $19, $20, $21, $22, $23, $24, $25, $26, $27, $28,
    $29, $30, $31, $32, $33, $34, $35, $36, $37, $38, $39, $40, $41
)
ON CONFLICT (payment_hash) DO NOTHING;

-- name: UpsertReceiveSwap :exec
INSERT INTO receive_swaps (
    payment_hash,
    amount_sat,
    payer_fee_msat,
    state,
    invoice,
    preimage,
    deadline_unix,
    client_pubkey,
    payment_addr,
    operator_pubkey,
    swap_server_pubkey,
    settlement_type,
    refund_locktime,
    unilateral_claim_delay,
    unilateral_refund_delay,
    unilateral_refund_without_receiver_delay,
    vhtlc_pkscript,
    vhtlc_policy_template,
    vhtlc_outpoint,
    vhtlc_amount,
    pending_htlc_ack_cursor,
    claim_receive_pubkey,
    claim_receive_pkscript,
	claim_session_id,
	claim_recovery_id,
	intervention_reason,
	requested_amount_sat,
	available_credit_sat,
	attached_credit_sat,
	dust_limit_sat,
	reserved_scid,
	channel_receive_enabled,
	channel_id,
	created_at_unix,
	updated_at_unix,
	request_id,
	memo,
	asset_ref,
	asset_amount,
	taproot_asset_root,
	claim_attempt
) VALUES (
	$1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15,
	$16, $17, $18, $19, $20, $21, $22, $23, $24, $25, $26, $27, $28,
	$29, $30, $31, $32, $33, $34, $35, $36, $37, $38, $39, $40, $41
)
ON CONFLICT (payment_hash) DO UPDATE SET
    amount_sat = EXCLUDED.amount_sat,
    payer_fee_msat = EXCLUDED.payer_fee_msat,
    state = EXCLUDED.state,
    invoice = EXCLUDED.invoice,
    preimage = EXCLUDED.preimage,
    deadline_unix = EXCLUDED.deadline_unix,
    client_pubkey = EXCLUDED.client_pubkey,
    payment_addr = EXCLUDED.payment_addr,
    operator_pubkey = EXCLUDED.operator_pubkey,
    swap_server_pubkey = EXCLUDED.swap_server_pubkey,
    settlement_type = EXCLUDED.settlement_type,
    refund_locktime = EXCLUDED.refund_locktime,
    unilateral_claim_delay = EXCLUDED.unilateral_claim_delay,
    unilateral_refund_delay = EXCLUDED.unilateral_refund_delay,
    unilateral_refund_without_receiver_delay =
        EXCLUDED.unilateral_refund_without_receiver_delay,
    vhtlc_pkscript = EXCLUDED.vhtlc_pkscript,
    vhtlc_policy_template = EXCLUDED.vhtlc_policy_template,
    vhtlc_outpoint = EXCLUDED.vhtlc_outpoint,
    vhtlc_amount = EXCLUDED.vhtlc_amount,
    pending_htlc_ack_cursor = EXCLUDED.pending_htlc_ack_cursor,
    claim_receive_pubkey = EXCLUDED.claim_receive_pubkey,
    claim_receive_pkscript = EXCLUDED.claim_receive_pkscript,
	claim_session_id = EXCLUDED.claim_session_id,
	claim_recovery_id = EXCLUDED.claim_recovery_id,
	intervention_reason = EXCLUDED.intervention_reason,
	requested_amount_sat = EXCLUDED.requested_amount_sat,
	available_credit_sat = EXCLUDED.available_credit_sat,
	attached_credit_sat = EXCLUDED.attached_credit_sat,
	dust_limit_sat = EXCLUDED.dust_limit_sat,
	reserved_scid = EXCLUDED.reserved_scid,
	channel_receive_enabled = EXCLUDED.channel_receive_enabled,
	channel_id = EXCLUDED.channel_id,
	asset_ref = EXCLUDED.asset_ref,
	asset_amount = EXCLUDED.asset_amount,
	taproot_asset_root = EXCLUDED.taproot_asset_root,
	claim_attempt = EXCLUDED.claim_attempt,
	updated_at_unix = EXCLUDED.updated_at_unix;

-- name: GetReceiveSwap :one
SELECT * FROM receive_swaps
WHERE payment_hash = $1
LIMIT 1;

-- request_id and memo are fixed at admission, so the upsert above never
-- rewrites them.
-- name: GetReceiveSwapByRequestID :one
SELECT * FROM receive_swaps
WHERE request_id = $1
LIMIT 1;

-- name: ListReceiveSwaps :many
SELECT * FROM receive_swaps
ORDER BY created_at_unix ASC;

-- name: ListPendingReceiveSwaps :many
SELECT * FROM receive_swaps
WHERE state NOT IN ('Completed', 'Expired', 'NeedsIntervention', 'Failed')
ORDER BY created_at_unix ASC;

-- name: ListExpiredUnfundedReceiveClaimScripts :many
SELECT claim_receive_pkscript
FROM receive_swaps
WHERE state IN ('Expired', 'Failed')
  AND vhtlc_outpoint = ''
  AND claim_receive_pkscript IS NOT NULL
  AND length(claim_receive_pkscript) > 0
  AND deadline_unix > 0
  AND deadline_unix <= $1
ORDER BY updated_at_unix ASC;

-- name: ListCompletedReceiveClaimScripts :many
SELECT claim_receive_pkscript
FROM receive_swaps
WHERE state = 'Completed'
  AND vhtlc_outpoint <> ''
  AND length(claim_receive_pkscript) > 0;

-- name: ListCompletedPayRefundScripts :many
SELECT refund_receive_pkscript
FROM pay_swaps
WHERE state = 'Completed'
  AND vhtlc_outpoint <> ''
  AND length(preimage) = 32
  AND length(refund_receive_pkscript) > 0;

-- Admission never replaces a session already owned by another caller.
-- name: InsertPaySwap :execrows
INSERT INTO pay_swaps (
    payment_hash, invoice, max_fee_sat, state, amount_sat, fee_sat,
    expiry_unix, client_pubkey, operator_pubkey, server_pubkey,
    settlement_type, refund_locktime, unilateral_claim_delay,
    unilateral_refund_delay, unilateral_refund_without_receiver_delay,
    vhtlc_pkscript, vhtlc_policy_template, vhtlc_outpoint, vhtlc_amount,
    funding_session_id, refund_receive_pubkey, refund_receive_pkscript,
    refund_session_id, refund_recovery_id, preimage, intervention_reason,
    created_at_unix, updated_at_unix, credit_quote, asset_ref, asset_amount,
    taproot_asset_root, htlc_published, refund_attempt
) VALUES (
    $1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15,
    $16, $17, $18, $19, $20, $21, $22, $23, $24, $25, $26, $27, $28, $29,
    $30, $31, $32, $33, $34
)
ON CONFLICT (payment_hash) DO NOTHING;

-- name: UpsertPaySwap :exec
INSERT INTO pay_swaps (
    payment_hash,
    invoice,
    max_fee_sat,
    state,
    amount_sat,
    fee_sat,
    expiry_unix,
    client_pubkey,
    operator_pubkey,
    server_pubkey,
    settlement_type,
    refund_locktime,
    unilateral_claim_delay,
    unilateral_refund_delay,
    unilateral_refund_without_receiver_delay,
    vhtlc_pkscript,
    vhtlc_policy_template,
    vhtlc_outpoint,
    vhtlc_amount,
    funding_session_id,
    refund_receive_pubkey,
    refund_receive_pkscript,
    refund_session_id,
    refund_recovery_id,
    preimage,
    intervention_reason,
    created_at_unix,
    updated_at_unix,
    credit_quote,
    asset_ref,
    asset_amount,
    taproot_asset_root,
    htlc_published,
    refund_attempt
) VALUES (
    $1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16,
    $17, $18, $19, $20, $21, $22, $23, $24, $25, $26, $27, $28, $29, $30,
    $31, $32, $33, $34
)
ON CONFLICT (payment_hash) DO UPDATE SET
    invoice = EXCLUDED.invoice,
    max_fee_sat = EXCLUDED.max_fee_sat,
    state = EXCLUDED.state,
    amount_sat = EXCLUDED.amount_sat,
    fee_sat = EXCLUDED.fee_sat,
    expiry_unix = EXCLUDED.expiry_unix,
    client_pubkey = EXCLUDED.client_pubkey,
    operator_pubkey = EXCLUDED.operator_pubkey,
    server_pubkey = EXCLUDED.server_pubkey,
    settlement_type = EXCLUDED.settlement_type,
    refund_locktime = EXCLUDED.refund_locktime,
    unilateral_claim_delay = EXCLUDED.unilateral_claim_delay,
    unilateral_refund_delay = EXCLUDED.unilateral_refund_delay,
    unilateral_refund_without_receiver_delay =
        EXCLUDED.unilateral_refund_without_receiver_delay,
    vhtlc_pkscript = EXCLUDED.vhtlc_pkscript,
    vhtlc_policy_template = EXCLUDED.vhtlc_policy_template,
    vhtlc_outpoint = EXCLUDED.vhtlc_outpoint,
    vhtlc_amount = EXCLUDED.vhtlc_amount,
    funding_session_id = EXCLUDED.funding_session_id,
    refund_receive_pubkey = EXCLUDED.refund_receive_pubkey,
    refund_receive_pkscript = EXCLUDED.refund_receive_pkscript,
    refund_session_id = EXCLUDED.refund_session_id,
    refund_recovery_id = EXCLUDED.refund_recovery_id,
    preimage = EXCLUDED.preimage,
    intervention_reason = EXCLUDED.intervention_reason,
    credit_quote = EXCLUDED.credit_quote,
    asset_ref = EXCLUDED.asset_ref,
    asset_amount = EXCLUDED.asset_amount,
    taproot_asset_root = EXCLUDED.taproot_asset_root,
    htlc_published = EXCLUDED.htlc_published,
    refund_attempt = EXCLUDED.refund_attempt,
    updated_at_unix = EXCLUDED.updated_at_unix;

-- name: GetPaySwap :one
SELECT * FROM pay_swaps
WHERE payment_hash = $1
LIMIT 1;

-- name: ListPaySwaps :many
SELECT * FROM pay_swaps
ORDER BY created_at_unix ASC;

-- name: ListPendingPaySwaps :many
SELECT * FROM pay_swaps
WHERE state NOT IN (
    'Completed', 'Expired', 'Refunded', 'NeedsIntervention', 'Failed'
)
ORDER BY created_at_unix ASC;

-- name: AdmitPayAuthorization :exec
INSERT INTO pay_authorizations (
    payment_hash, invoice, account_pubkey, max_fee_sat, max_credit_sat,
    amount_sat, asset_ref, asset_amount
) VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
ON CONFLICT (payment_hash) DO NOTHING;

-- name: GetPayAuthorization :one
SELECT * FROM pay_authorizations WHERE payment_hash = $1;
