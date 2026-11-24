package swaps

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btclog/v2"
	"github.com/lightninglabs/wavelength/arkchannel"
	swapsqlc "github.com/lightninglabs/wavelength/sdk/swaps/sqlc"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/stretchr/testify/require"
)

// newTestSwapStore opens one isolated swap SQLite database in a temp
// directory and closes it automatically when the test ends.
func newTestSwapStore(t *testing.T) *Store {
	t.Helper()

	store, err := NewSqliteStore(&SqliteStoreConfig{
		DatabaseFileName: filepath.Join(
			t.TempDir(), DefaultSqliteDatabaseFileName,
		),
	}, btclog.Disabled)
	require.NoError(t, err)

	t.Cleanup(func() {
		require.NoError(t, store.Close())
	})

	return store
}

// sqliteTableExists reports whether one sqlite table exists in the test store.
func sqliteTableExists(t *testing.T, db *sql.DB, table string) bool {
	t.Helper()

	var count int
	err := db.QueryRow(
		"SELECT COUNT(*) FROM sqlite_master "+
			"WHERE type = 'table' AND name = ?",
		table,
	).Scan(&count)
	require.NoError(t, err)

	return count == 1
}

// TestSessionMutateAndPersistRollsBackMutateError verifies failed transition
// closures do not leave partially-applied in-memory state behind.
func TestSessionMutateAndPersistRollsBackMutateError(t *testing.T) {
	t.Parallel()

	failErr := errors.New("transition failed")

	receive := &ReceiveSession{
		state:       ReceiveStateCreated,
		vhtlcAmount: 1,
	}
	err := receive.mutateAndPersist(t.Context(), func() error {
		receive.state = ReceiveStateInvoiceCreated
		receive.vhtlcAmount = 2

		return failErr
	})
	require.ErrorIs(t, err, failErr)
	require.Equal(t, ReceiveStateCreated, receive.state)
	require.EqualValues(t, 1, receive.vhtlcAmount)

	pay := &paySession{
		state:       PayStateCreated,
		vhtlcAmount: 1,
	}
	err = pay.mutateAndPersist(t.Context(), func() error {
		pay.state = PayStateSwapCreated
		pay.vhtlcAmount = 2

		return failErr
	})
	require.ErrorIs(t, err, failErr)
	require.Equal(t, PayStateCreated, pay.state)
	require.EqualValues(t, 1, pay.vhtlcAmount)
}

// TestSwapSqliteStoreRunsMigrations verifies that the isolated swap store
// creates its own schema and migration bookkeeping table.
func TestSwapSqliteStoreRunsMigrations(t *testing.T) {
	t.Parallel()

	store := newTestSwapStore(t)

	require.True(t, sqliteTableExists(
		t, store.DB(), "receive_swaps",
	))
	require.True(t, sqliteTableExists(
		t, store.DB(), "pay_swaps",
	))
	require.True(
		t,
		sqliteTableExists(
			t, store.DB(), DefaultMigrationsTable,
		),
	)
	var (
		version int
		dirty   bool
	)
	err := store.DB().QueryRow(
		"SELECT version, dirty FROM "+DefaultMigrationsTable+
			" LIMIT 1",
	).Scan(&version, &dirty)
	require.NoError(t, err)
	require.EqualValues(t, LatestMigrationVersion, version)
	require.False(t, dirty)
}

// TestPaySessionPersistAllowsCreditOnlyWithoutVHTLC verifies credit-only pays
// can be durably recorded without Ark vHTLC artifacts.
func TestPaySessionPersistAllowsCreditOnlyWithoutVHTLC(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	store := newTestSwapStore(t)
	client := NewSwapClientWithStore(nil, nil, nil, nil, store)

	key, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	preimage, err := NewPreimage()
	require.NoError(t, err)

	now := time.Now()
	session := &paySession{
		client:    client,
		invoice:   "ln-credit-only",
		maxFeeSat: 100,
		state:     PayStateCompleted,
		cfg: &InSwapConfig{
			PaymentHash:    preimage.Hash(),
			SettlementType: SettlementTypeCredit,
			Preimage:       &preimage,
			Expiry:         now.Add(time.Hour),
		},
		preimage:       &preimage,
		clientPubKey:   key.PubKey(),
		operatorPubKey: key.PubKey(),
		serverPubKey:   key.PubKey(),
		createdAt:      now,
	}

	require.NoError(t, session.persist(ctx))

	paymentHash := preimage.Hash()
	row, err := store.queries.GetPaySwap(ctx, paymentHash[:])
	require.NoError(t, err)
	require.Equal(t, string(SettlementTypeCredit), row.SettlementType)
	require.Empty(t, row.VhtlcPkscript)
	require.Empty(t, row.VhtlcPolicyTemplate)
	require.Empty(t, row.VhtlcOutpoint)
	require.Zero(t, row.VhtlcAmount)

	resumed, err := client.ResumePayViaLightning(ctx, paymentHash)
	require.NoError(t, err)
	require.Equal(t, SettlementTypeCredit, resumed.cfg.SettlementType)
	require.Empty(t, resumed.vhtlcPkScript)
	require.Empty(t, resumed.vhtlcPolicyTemplate)
}

// TestReceiveChannelRailOwnershipPersists verifies restart recovery remembers
// whether this receive still owns the private hold invoice on its reserved
// channel.
func TestReceiveChannelRailOwnershipPersists(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	store := newTestSwapStore(t)
	client := NewSwapClientWithStore(nil, nil, nil, nil, store)

	key, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	preimage, err := NewPreimage()
	require.NoError(t, err)

	now := time.Now()
	session := &ReceiveSession{
		Invoice:            "ln-channel-receive",
		Preimage:           preimage,
		PaymentHash:        preimage.Hash(),
		client:             client,
		amountSat:          21_000,
		requestedAmountSat: 21_000,
		channelID: arkchannel.ID{
			1,
			2,
			3,
		},
		reservedSCID:          99,
		channelReceiveEnabled: true,
		state:                 ReceiveStateInvoiceCreated,
		deadline:              now.Add(time.Hour),
		clientPubKey:          key.PubKey(),
		operatorPubKey:        key.PubKey(),
		settlementType:        SettlementTypeLightning,
		createdAt:             now,
	}
	require.NoError(t, session.persist(ctx))

	resumed, err := client.ResumeReceiveViaLightning(
		ctx, session.PaymentHash,
	)
	require.NoError(t, err)
	require.True(t, resumed.channelReceiveEnabled)
	require.Equal(t, uint64(99), resumed.reservedSCID)
	require.Equal(t, session.channelID, resumed.channelID)

	channelID := arkchannel.ID{1, 2, 3}
	lostResponseErr := errors.New("settlement response lost")
	bridge := &testArkChannelPaymentBridge{
		waitChannelID: channelID,
		settleErr:     lostResponseErr,
	}
	client.SetArkChannelPaymentBridge(bridge, true)
	err = resumed.waitForHTLCEvent(ctx)
	require.ErrorIs(t, err, lostResponseErr)
	require.Equal(t, 1, bridge.settleCalls)
	require.Equal(t, ReceiveStateInvoiceCreated, resumed.State())
	require.True(t, resumed.channelReceiveEnabled)
	require.Equal(t, [32]byte(channelID), resumed.channelID)

	reconciled, err := client.ResumeReceiveViaLightning(
		ctx, session.PaymentHash,
	)
	require.NoError(t, err)
	bridge = &testArkChannelPaymentBridge{}
	client.SetArkChannelPaymentBridge(bridge, false)
	_, err = client.StartReceiveViaArkChannel(ctx, 1_000)
	require.ErrorContains(t, err, "not enabled")
	client.SetOutSwapEventReceiver(nil)
	require.NoError(t, reconciled.waitForHTLCEvent(ctx))
	require.Equal(t, ReceiveStateCompleted, reconciled.State())
	require.False(t, reconciled.channelReceiveEnabled)
	require.Equal(t, [32]byte(channelID), reconciled.channelID)
	require.Equal(t, 1, bridge.settleCalls)
}

// TestReceiveAuthKeyDerivesAcrossRestart verifies receive-auth keys come from
// the wallet-backed daemon derivation and are not stored in the swap DB.
func TestReceiveAuthKeyDerivesAcrossRestart(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), DefaultSqliteDatabaseFileName)
	authPrivKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	daemon := &testDaemonConn{
		receiveAuthKey: authPrivKey.Serialize(),
	}

	store, err := NewSqliteStore(&SqliteStoreConfig{
		DatabaseFileName: dbPath,
	}, btclog.Disabled)
	require.NoError(t, err)

	client := NewSwapClientWithStore(nil, daemon, nil, nil, store)
	key, err := client.receiveAuthKey(ctx, lntypes.Hash{1})
	require.NoError(t, err)
	firstPubKey := key.PubKey().SerializeCompressed()
	require.NoError(t, store.Close())

	store, err = NewSqliteStore(&SqliteStoreConfig{
		DatabaseFileName: dbPath,
	}, btclog.Disabled)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, store.Close())
	})

	client = NewSwapClientWithStore(nil, daemon, nil, nil, store)
	key, err = client.receiveAuthKey(ctx, lntypes.Hash{1})
	require.NoError(t, err)
	require.Equal(t, firstPubKey, key.PubKey().SerializeCompressed())
}

// TestListSwapSummariesIncludesFeesAndPendingFilter verifies the public list
// API returns both directions, exposes pay fees, and can filter to resumable
// sessions.
func TestListSwapSummariesIncludesFeesAndPendingFilter(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	store := newTestSwapStore(t)

	client := NewSwapClientWithStore(nil, nil, nil, nil, store)

	payHash := testHash(1)
	receiveHash := testHash(2)
	completedHash := testHash(3)
	receivePreimage := testHash(4)
	fundingState := PayStateFundingInitiated.String()
	receiveState := ReceiveStateInvoiceCreated.String()
	expiryUnix := time.Unix(1_700, 0).Unix()

	err := store.queries.UpsertPaySwap(ctx, swapsqlc.UpsertPaySwapParams{
		PaymentHash:    payHash[:],
		Invoice:        "ln-pay",
		MaxFeeSat:      999,
		State:          fundingState,
		AmountSat:      42_000,
		FeeSat:         123,
		ExpiryUnix:     expiryUnix,
		ClientPubkey:   testPubKeyBytes(2),
		OperatorPubkey: testPubKeyBytes(3),
		ServerPubkey:   testPubKeyBytes(4),
		SettlementType: string(
			SettlementTypeLightning,
		),
		RefundLocktime:                       144,
		UnilateralClaimDelay:                 12,
		UnilateralRefundDelay:                24,
		UnilateralRefundWithoutReceiverDelay: 36,
		VhtlcPkscript:                        []byte{0x51, 0x20},
		VhtlcPolicyTemplate:                  []byte{0x01},
		CreatedAtUnix:                        time.Unix(10, 0).Unix(),
		UpdatedAtUnix:                        time.Unix(20, 0).Unix(),
	})
	require.NoError(t, err)

	err = store.queries.UpsertReceiveSwap(
		ctx, swapsqlc.UpsertReceiveSwapParams{
			PaymentHash:         receiveHash[:],
			AmountSat:           21_000,
			PayerFeeMsat:        123_000,
			State:               receiveState,
			Invoice:             "ln-receive",
			Preimage:            receivePreimage[:],
			DeadlineUnix:        time.Unix(1_800, 0).Unix(),
			ClientPubkey:        testPubKeyBytes(5),
			PaymentAddr:         []byte{},
			OperatorPubkey:      testPubKeyBytes(6),
			SwapServerPubkey:    testPubKeyBytes(7),
			SettlementType:      string(SettlementTypeInArk),
			RefundLocktime:      155,
			VhtlcPkscript:       []byte{0x51, 0x21},
			VhtlcPolicyTemplate: []byte{0x02},
			CreatedAtUnix:       time.Unix(11, 0).Unix(),
			UpdatedAtUnix:       time.Unix(21, 0).Unix(),
		},
	)
	require.NoError(t, err)

	err = store.queries.UpsertPaySwap(ctx, swapsqlc.UpsertPaySwapParams{
		PaymentHash:         completedHash[:],
		Invoice:             "ln-complete",
		State:               PayStateCompleted.String(),
		AmountSat:           50_000,
		FeeSat:              321,
		ExpiryUnix:          time.Unix(1_900, 0).Unix(),
		ClientPubkey:        testPubKeyBytes(8),
		OperatorPubkey:      testPubKeyBytes(9),
		ServerPubkey:        testPubKeyBytes(10),
		VhtlcPkscript:       []byte{0x51, 0x22},
		VhtlcPolicyTemplate: []byte{0x02},
		CreatedAtUnix:       time.Unix(12, 0).Unix(),
		UpdatedAtUnix:       time.Unix(22, 0).Unix(),
	})
	require.NoError(t, err)

	all, err := client.ListSwapSummaries(ctx, false)
	require.NoError(t, err)
	require.Len(t, all, 3)
	require.Equal(t, SwapDirectionPay, all[0].Direction)
	require.Equal(t, "ln-pay", all[0].Invoice)
	require.EqualValues(t, 123, all[0].FeeSat)
	require.EqualValues(t, 999, all[0].MaxFeeSat)
	require.Equal(t, SettlementTypeLightning, all[0].SettlementType)
	require.True(t, all[0].Pending)
	require.Equal(t, SwapDirectionReceive, all[1].Direction)
	require.Equal(t, "ln-receive", all[1].Invoice)
	require.Equal(t, SettlementTypeInArk, all[1].SettlementType)
	require.Equal(
		t, testPubKeyBytes(7),
		all[1].SenderPubkey.SerializeCompressed(),
	)
	require.EqualValues(t, 0, all[1].FeeSat)
	require.EqualValues(t, 123_000, all[1].PayerFeeMsat)
	require.True(t, all[1].Pending)
	require.False(t, all[2].Pending)

	pending, err := client.ListSwapSummaries(ctx, true)
	require.NoError(t, err)
	require.Len(t, pending, 2)
	require.True(t, pending[0].Pending)
	require.True(t, pending[1].Pending)

	paySummary, err := client.GetSwapSummary(ctx, payHash)
	require.NoError(t, err)
	require.Equal(t, SwapDirectionPay, paySummary.Direction)
	require.Equal(t, fundingState, paySummary.State)
	require.Equal(t, SettlementTypeLightning, paySummary.SettlementType)

	receiveSummary, err := client.GetSwapSummary(ctx, receiveHash)
	require.NoError(t, err)
	require.Equal(t, SwapDirectionReceive, receiveSummary.Direction)
	require.Equal(t, receiveState, receiveSummary.State)
	require.Equal(t, SettlementTypeInArk, receiveSummary.SettlementType)
	require.Equal(
		t, testPubKeyBytes(7),
		receiveSummary.SenderPubkey.SerializeCompressed(),
	)
	require.EqualValues(t, 123_000, receiveSummary.PayerFeeMsat)
}

// testHash returns a deterministic 32-byte hash-like value.
func testHash(seed byte) [32]byte {
	var hash [32]byte
	for i := range hash {
		hash[i] = seed
	}

	return hash
}

// testPubKeyBytes returns deterministic compressed-pubkey-shaped bytes.
func testPubKeyBytes(seed byte) []byte {
	pubkey := make([]byte, 33)
	pubkey[0] = 2
	for i := 1; i < len(pubkey); i++ {
		pubkey[i] = seed
	}

	return pubkey
}

// TestStoreListExpiredUnfundedReceiveScripts verifies that the legacy expired
// receive-script query selects only terminal unfunded rows with a persisted
// claim script whose deadline is at or before the cutoff.
func TestStoreListExpiredUnfundedReceiveScripts(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	store := newTestSwapStore(t)

	clientPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	operatorPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	cutoff := time.Unix(1_700_010_000, 0).UTC()
	insertRow := func(hashByte byte, state ReceiveState, deadline time.Time,
		vhtlcOutpoint string, claimScript []byte) {

		var hash lntypes.Hash
		hash[0] = hashByte

		err := store.queries.UpsertReceiveSwap(
			ctx, swapsqlc.UpsertReceiveSwapParams{
				PaymentHash:  hash[:],
				AmountSat:    10_000,
				State:        state.String(),
				Invoice:      "lnbc1test",
				Preimage:     make([]byte, 32),
				DeadlineUnix: deadline.Unix(),
				ClientPubkey: clientPriv.
					PubKey().
					SerializeCompressed(),
				PaymentAddr: make([]byte, 32),
				OperatorPubkey: operatorPriv.
					PubKey().
					SerializeCompressed(),
				VhtlcOutpoint:        vhtlcOutpoint,
				ClaimReceivePkscript: claimScript,
				CreatedAtUnix:        cutoff.Unix() - 7200,
				UpdatedAtUnix: cutoff.Unix() - int64(
					hashByte,
				),
			},
		)
		require.NoError(t, err)
	}

	expiredLegacyScript := []byte{0x51, 0x20, 0x01}
	failedLegacyScript := []byte{0x51, 0x20, 0x02}
	recentExpiredScript := []byte{0x51, 0x20, 0x03}
	fundedExpiredScript := []byte{0x51, 0x20, 0x04}
	completedScript := []byte{0x51, 0x20, 0x05}
	openInvoiceScript := []byte{0x51, 0x20, 0x06}

	// Eligible: terminal unfunded rows past cutoff with a claim script.
	insertRow(
		1, ReceiveStateExpired, cutoff.Add(-time.Minute), "",
		expiredLegacyScript,
	)
	insertRow(2, ReceiveStateFailed, cutoff, "", failedLegacyScript)

	// Excluded: still within grace window.
	insertRow(
		3, ReceiveStateExpired, cutoff.Add(time.Minute), "",
		recentExpiredScript,
	)

	// Excluded: vHTLC was funded.
	insertRow(
		4, ReceiveStateExpired, cutoff.Add(-time.Hour),
		"txid:0", fundedExpiredScript,
	)

	// Excluded: completed or still open.
	insertRow(
		5, ReceiveStateCompleted, cutoff.Add(-time.Hour),
		"txid:1", completedScript,
	)
	insertRow(
		6, ReceiveStateInvoiceCreated, cutoff.Add(-time.Hour), "",
		openInvoiceScript,
	)

	// Excluded: post-fix expired row with no claim script allocated.
	insertRow(7, ReceiveStateExpired, cutoff.Add(-time.Hour), "", nil)

	scripts, err := store.ListExpiredUnfundedReceiveScripts(ctx, cutoff)
	require.NoError(t, err)
	require.ElementsMatch(
		t, [][]byte{expiredLegacyScript, failedLegacyScript}, scripts,
	)

	scripts, err = store.ListCompletedReceiveClaimScripts(ctx)
	require.NoError(t, err)
	require.Equal(t, [][]byte{completedScript}, scripts)
}

// TestStoreListCompletedPayRefundScripts covers cleanup after a server claim.
func TestStoreListCompletedPayRefundScripts(t *testing.T) {
	t.Parallel()

	store := newTestSwapStore(t)
	pub, err := btcec.ParsePubKey(testPubKeyBytes(1))
	require.NoError(t, err)
	client := &SwapClient{store: store}
	preimage := lntypes.Preimage{1}
	claimedScript := []byte{0x51, 0x20, 0x01}
	for i, state := range []PayState{
		PayStateCompleted, PayStateWaitingForClaim, PayStateRefunded,
		PayStateCompleted, PayStateCompleted,
	} {
		session := &paySession{
			client: client,
			state:  state,
			cfg: &InSwapConfig{
				PaymentHash: lntypes.Hash{
					byte(i + 1),
				},
			},
			clientPubKey:   pub,
			operatorPubKey: pub,
			serverPubKey:   pub,
			vhtlcOutpoint:  "funding:0",
			refundReceiveScript: []byte{
				0x51,
				0x20,
				byte(i + 1),
			},
			preimage: &preimage,
		}
		switch i {
		case 3:
			session.preimage = nil

		case 4:
			session.vhtlcOutpoint = ""
		}

		require.NoError(t, session.persist(t.Context()))
	}

	scripts, err := store.ListCompletedPayRefundScripts(t.Context())
	require.NoError(t, err)
	require.Equal(t, [][]byte{claimedScript}, scripts)
}
