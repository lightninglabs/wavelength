package db

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightninglabs/wavelength/arkchannel"
	"github.com/lightninglabs/wavelength/db/sqlc"
	"github.com/lightningnetwork/lnd/clock"
)

const initialArkChannelRevision = int64(1)

// ArkChannelStoreDB persists the narrow Ark-to-lnd coordination state.
type ArkChannelStoreDB struct {
	*TransactionExecutor[*sqlc.Queries]

	clock clock.Clock
	peer  *[33]byte
}

// ForPeer restricts operations on the shared database to one authenticated
// client. A scoped view borrows the database; it never owns its lifetime.
func (s *ArkChannelStoreDB) ForPeer(peer [33]byte) *ArkChannelStoreDB {
	return &ArkChannelStoreDB{
		TransactionExecutor: s.TransactionExecutor,
		clock:               s.clock,
		peer:                &peer,
	}
}

// RecoveryPeers lists owners with native, unroll or refresh-defense work.
func (s *ArkChannelStoreDB) RecoveryPeers(ctx context.Context) ([][33]byte,
	error) {

	var peers [][33]byte
	err := s.ExecTx(ctx, ReadTxOption(), func(q *sqlc.Queries) error {
		keys, err := q.ListArkRecoveryPeers(ctx)
		if err != nil {
			return err
		}
		peers = nil
		for _, key := range keys {
			var peer [33]byte
			if err := copyFixed(
				peer[:], key, "client node key",
			); err != nil {
				return err
			}
			if s.peer == nil || peer == *s.peer {
				peers = append(peers, peer)
			}
		}

		return nil
	})

	return peers, err
}

// readChannel conceals absent and foreign records behind the same result,
// regardless of which unique key was used to find the channel.
func (s *ArkChannelStoreDB) readChannel(ctx context.Context,
	lookup func(*sqlc.Queries) (sqlc.ArkChannel, error)) (arkchannel.Record,
	error) {

	var row sqlc.ArkChannel
	err := s.ExecTx(ctx, ReadTxOption(), func(q *sqlc.Queries) error {
		var err error
		row, err = lookup(q)

		return err
	})
	if errors.Is(err, sql.ErrNoRows) {
		return arkchannel.Record{}, arkchannel.ErrNotFound
	}
	if err != nil {
		return arkchannel.Record{}, err
	}
	if s.peer != nil && !slices.Equal(row.ClientNodeKey, s.peer[:]) {
		return arkchannel.Record{}, arkchannel.ErrNotFound
	}

	return arkChannelRecordFromRow(row)
}

// NewArkChannelStore creates a revisioned Ark channel store.
func NewArkChannelStore(store *Store, clk clock.Clock) *ArkChannelStoreDB {
	baseDB := store.BaseDB()
	txExec := NewTransactionExecutor(
		baseDB,
		func(tx *sql.Tx) *sqlc.Queries {
			return store.Queries().WithTx(tx)
		},
		store.log,
	)

	return &ArkChannelStoreDB{
		TransactionExecutor: txExec,
		clock:               clk,
	}
}

// Create inserts a channel at revision one without replacing existing terms.
func (s *ArkChannelStoreDB) Create(ctx context.Context,
	snapshot arkchannel.Snapshot) (arkchannel.Record, error) {

	if s.peer != nil && *s.peer != snapshot.Terms.ClientNodeKey {
		return arkchannel.Record{}, arkchannel.ErrNotFound
	}
	blob, err := arkchannel.EncodeSnapshot(snapshot)
	if err != nil {
		return arkchannel.Record{}, err
	}
	nowTime := time.Unix(s.clock.Now().Unix(), 0).UTC()
	now := nowTime.Unix()
	idx := indexedArkChannelFields(snapshot)
	terms := snapshot.Terms
	params := sqlc.InsertArkChannelParams{
		ChannelID:         slices.Clone(terms.ID[:]),
		PendingChannelID:  slices.Clone(terms.PendingChannelID[:]),
		ReservedScid:      encodeSCID(terms.ReservedSCID),
		ClientNodeKey:     slices.Clone(terms.ClientNodeKey[:]),
		Phase:             int32(snapshot.Phase),
		OorSessionID:      idx.oorSessionID,
		SourceIndex:       idx.sourceIndex,
		ChannelPointTxid:  idx.channelPointTxID,
		ChannelPointIndex: idx.channelPointIndex,
		HasCoopClose:      snapshot.CooperativeClose != nil,
		SnapshotVersion:   int32(arkchannel.SnapshotCodecVersion),
		SnapshotBlob:      blob,
		PrePonrStartedAt:  arkChannelPrePONRStartedAt(snapshot, now),
		Revision:          initialArkChannelRevision,
		CreatedAt:         now,
		UpdatedAt:         now,
	}

	var rows int64
	err = s.ExecTx(ctx, WriteTxOption(), func(q *sqlc.Queries) error {
		var err error
		rows, err = q.InsertArkChannel(ctx, params)

		return err
	})
	if err != nil {
		return arkchannel.Record{}, err
	}
	if rows != 1 {
		return arkchannel.Record{}, arkchannel.ErrConflict
	}

	record := arkchannel.Record{
		Snapshot:  snapshot.Clone(),
		Revision:  uint64(initialArkChannelRevision),
		CreatedAt: nowTime, UpdatedAt: nowTime,
	}
	if snapshot.OORPreparationStarted || snapshot.Source != nil {
		record.PrePONRStartedAt = nowTime
	}

	return record, nil
}

// Get loads one channel by stable ID.
func (s *ArkChannelStoreDB) Get(ctx context.Context, id arkchannel.ID) (
	arkchannel.Record, error) {

	return s.readChannel(
		ctx,
		func(q *sqlc.Queries) (sqlc.ArkChannel, error) {
			return q.GetArkChannel(ctx, id[:])
		},
	)
}

// GetByPendingChannelID loads one channel by lnd's funding correlation ID.
func (s *ArkChannelStoreDB) GetByPendingChannelID(ctx context.Context,
	pendingID [32]byte) (arkchannel.Record, error) {

	return s.readChannel(
		ctx,
		func(q *sqlc.Queries) (sqlc.ArkChannel, error) {
			return q.GetArkChannelByPendingID(ctx, pendingID[:])
		},
	)
}

// GetBySCID resolves an alias without loading unrelated signed transactions.
func (s *ArkChannelStoreDB) GetBySCID(ctx context.Context, scid uint64) (
	arkchannel.Record, error) {

	return s.readChannel(
		ctx,
		func(q *sqlc.Queries) (sqlc.ArkChannel, error) {
			return q.GetArkChannelBySCID(ctx, encodeSCID(scid))
		},
	)
}

// GetByChannelPoint loads one channel by lnd's durable funding outpoint.
func (s *ArkChannelStoreDB) GetByChannelPoint(ctx context.Context,
	channelPoint wire.OutPoint) (arkchannel.Record, error) {

	params := sqlc.GetArkChannelByChannelPointParams{
		ChannelPointTxid: channelPoint.Hash[:],
		ChannelPointIndex: sql.NullInt64{
			Int64: int64(channelPoint.Index), Valid: true,
		},
	}

	return s.readChannel(
		ctx,
		func(q *sqlc.Queries) (sqlc.ArkChannel, error) {
			return q.GetArkChannelByChannelPoint(ctx, params)
		},
	)
}

// ListNonTerminal loads channels that need recovery or observation. This
// includes cooperatively closed channels whose replacement VTXOs retain a
// source-ancestry defense obligation.
func (s *ArkChannelStoreDB) ListNonTerminal(ctx context.Context) (
	[]arkchannel.Record, error) {

	var rows []sqlc.ArkChannel
	err := s.ExecTx(ctx, ReadTxOption(), func(q *sqlc.Queries) error {
		var err error
		if s.peer == nil {
			rows, err = q.ListNonTerminalArkChannels(ctx)
		} else {
			rows, err = q.ListPeerArkChannels(ctx, s.peer[:])
		}

		return err
	})
	if err != nil {
		return nil, err
	}

	records := make([]arkchannel.Record, 0, len(rows))
	for _, row := range rows {
		record, err := arkChannelRecordFromRow(row)
		if err != nil {
			return nil, err
		}

		records = append(records, record)
	}

	return records, nil
}

// Mode reads who opens and closes the wallet's channels.
func (s *ArkChannelStoreDB) Mode(ctx context.Context) (arkchannel.Mode, error) {
	var mode int32
	err := s.ExecTx(ctx, ReadTxOption(), func(q *sqlc.Queries) error {
		var err error
		mode, err = q.GetArkChannelMode(ctx)
		if errors.Is(err, sql.ErrNoRows) {
			mode = int32(arkchannel.ModeManual)

			return nil
		}

		return err
	})

	return arkchannel.Mode(mode), err
}

// SetMode stores who opens and closes the wallet's channels.
func (s *ArkChannelStoreDB) SetMode(ctx context.Context,
	mode arkchannel.Mode) error {

	return s.ExecTx(ctx, WriteTxOption(), func(q *sqlc.Queries) error {
		return q.SetArkChannelMode(ctx, int32(mode))
	})
}

// FinishClosing returns a wallet whose last channel has closed to manual mode.
// It changes nothing if the user turned channels on again in the meantime.
func (s *ArkChannelStoreDB) FinishClosing(ctx context.Context) error {
	return s.ExecTx(ctx, WriteTxOption(), func(q *sqlc.Queries) error {
		_, err := q.FinishArkChannelClosing(ctx)

		return err
	})
}

// TransferTxIDs lists the out-of-round transfers that only moved the wallet's
// money into or out of a channel. Finished channels are included, because the
// wallet's history outlives them.
func (s *ArkChannelStoreDB) TransferTxIDs(ctx context.Context) (
	[]chainhash.Hash, error) {

	var txids []chainhash.Hash
	err := s.ExecTx(ctx, ReadTxOption(), func(q *sqlc.Queries) error {
		rows, err := q.ListArkChannelTransfers(ctx)
		if err != nil {
			return err
		}
		txids = nil
		for _, row := range rows {
			record, err := arkChannelRecordFromRow(row)
			if err != nil {
				return err
			}
			snapshot := record.Snapshot
			txids = append(
				txids,
				chainhash.Hash(snapshot.Source.OORSessionID),
			)
			if snapshot.CooperativeClose != nil {
				txids = append(
					txids, snapshot.CooperativeClose.TxID,
				)
			}
		}

		return nil
	})

	return txids, err
}

// BindFundingTxID claims the canonical backing at the same revision whose
// terms, source and phase authorized signing. It cannot replace a prior claim.
func (s *ArkChannelStoreDB) BindFundingTxID(ctx context.Context,
	terms arkchannel.Terms, revision uint64, txid chainhash.Hash) error {

	if s.peer != nil && *s.peer != terms.ClientNodeKey {
		return arkchannel.ErrNotFound
	}
	if revision == 0 || revision >= math.MaxInt64 {
		return fmt.Errorf("invalid funding authorization revision %d",
			revision)
	}

	return s.ExecTx(ctx, WriteTxOption(), func(q *sqlc.Queries) error {
		rows, err := q.AuthorizeArkFundingBacking(ctx,
			sqlc.AuthorizeArkFundingBackingParams{
				Txid: txid[:], UpdatedAt: s.clock.Now().Unix(),
				ChannelID: terms.ID[:],
				Revision:  int64(revision),
				OwnerKey:  terms.ClientNodeKey[:],
			},
		)
		if err != nil {
			return err
		}
		if rows != 1 {
			return arkchannel.ErrConflict
		}

		return nil
	})
}

// RecordFundingSignature commits the winning signature before its caller can
// release it. A concurrent cancellation invalidates the observed revision.
func (s *ArkChannelStoreDB) RecordFundingSignature(ctx context.Context,
	terms arkchannel.Terms, revision uint64, txid chainhash.Hash,
	sig []byte) error {

	if s.peer != nil && *s.peer != terms.ClientNodeKey {
		return arkchannel.ErrNotFound
	}
	if revision == 0 || revision >= math.MaxInt64 {
		return fmt.Errorf("invalid funding signature revision %d",
			revision)
	}

	return s.ExecTx(ctx, WriteTxOption(), func(q *sqlc.Queries) error {
		rows, err := q.RecordArkFundingSignature(ctx,
			sqlc.RecordArkFundingSignatureParams{
				Signature: sig,
				Txid:      txid[:],
				UpdatedAt: s.clock.Now().Unix(),
				ChannelID: terms.ID[:],
				Revision:  int64(revision),
				OwnerKey:  terms.ClientNodeKey[:],
			},
		)
		if err != nil {
			return err
		}
		if rows != 1 {
			return arkchannel.ErrConflict
		}

		return nil
	})
}

// CompareAndSwap advances mutable state from one expected revision.
func (s *ArkChannelStoreDB) CompareAndSwap(ctx context.Context,
	id arkchannel.ID, expected uint64, snapshot arkchannel.Snapshot) (
	arkchannel.Record, error) {

	if s.peer != nil && *s.peer != snapshot.Terms.ClientNodeKey {
		return arkchannel.Record{}, arkchannel.ErrNotFound
	}
	if snapshot.Terms.ID != id {
		return arkchannel.Record{}, fmt.Errorf("snapshot channel ID " +
			"mismatch")
	}
	if expected == 0 || expected >= math.MaxInt64 {
		return arkchannel.Record{}, fmt.Errorf("invalid expected "+
			"revision %d", expected)
	}
	blob, err := arkchannel.EncodeSnapshot(snapshot)
	if err != nil {
		return arkchannel.Record{}, err
	}

	now := s.clock.Now().Unix()
	idx := indexedArkChannelFields(snapshot)
	params := sqlc.CompareAndSwapArkChannelParams{
		ChannelID:         slices.Clone(snapshot.Terms.ID[:]),
		Revision:          int64(expected),
		OwnerKey:          snapshot.Terms.ClientNodeKey[:],
		Phase:             int32(snapshot.Phase),
		OorSessionID:      idx.oorSessionID,
		SourceIndex:       idx.sourceIndex,
		ChannelPointTxid:  idx.channelPointTxID,
		ChannelPointIndex: idx.channelPointIndex,
		HasCoopClose:      snapshot.CooperativeClose != nil,
		SnapshotVersion:   int32(arkchannel.SnapshotCodecVersion),
		SnapshotBlob:      blob,
		PrePonrStartedAt:  arkChannelPrePONRStartedAt(snapshot, now),
		UpdatedAt:         now,
	}

	var (
		rows int64
		row  sqlc.ArkChannel
	)
	err = s.ExecTx(ctx, WriteTxOption(), func(q *sqlc.Queries) error {
		var err error
		rows, err = q.CompareAndSwapArkChannel(ctx, params)
		if err != nil || rows != 1 {
			return err
		}
		row, err = q.GetArkChannel(ctx, id[:])

		return err
	})
	if err != nil {
		return arkchannel.Record{}, err
	}
	if rows != 1 {
		return arkchannel.Record{}, arkchannel.ErrConflict
	}

	return arkChannelRecordFromRow(row)
}

type arkChannelIndexFields struct {
	oorSessionID      []byte
	sourceIndex       sql.NullInt64
	channelPointTxID  []byte
	channelPointIndex sql.NullInt64
}

func indexedArkChannelFields(s arkchannel.Snapshot) arkChannelIndexFields {
	var f arkChannelIndexFields
	if s.Source != nil {
		f.oorSessionID = slices.Clone(s.Source.OORSessionID[:])
		f.sourceIndex = sql.NullInt64{
			Int64: int64(s.Source.OutPoint.Index), Valid: true,
		}
	}
	if s.Backing != nil {
		f.channelPointTxID = slices.Clone(
			s.Backing.ChannelPoint.Hash[:],
		)
		f.channelPointIndex = sql.NullInt64{
			Int64: int64(s.Backing.ChannelPoint.Index), Valid: true,
		}
	}

	return f
}

// arkChannelPrePONRStartedAt returns the first timestamp candidate only after
// preparation is durably armed. SQL preserves any earlier timestamp.
func arkChannelPrePONRStartedAt(snapshot arkchannel.Snapshot,
	now int64) sql.NullInt64 {

	started := snapshot.OORPreparationStarted || snapshot.Source != nil

	return sql.NullInt64{Int64: now, Valid: started}
}

// arkChannelRecordFromRow decodes the versioned snapshot blob and verifies it
// matches every indexed SQL column.
func arkChannelRecordFromRow(row sqlc.ArkChannel) (arkchannel.Record, error) {
	if row.Revision <= 0 {
		return arkchannel.Record{}, fmt.Errorf("invalid channel "+
			"revision %d", row.Revision)
	}
	if uint32(row.SnapshotVersion) != arkchannel.SnapshotCodecVersion {
		return arkchannel.Record{}, fmt.Errorf("unsupported channel "+
			"snapshot version %d", row.SnapshotVersion)
	}

	snapshot, err := arkchannel.DecodeSnapshot(row.SnapshotBlob)
	if err != nil {
		return arkchannel.Record{}, fmt.Errorf("restore Ark "+
			"channel: %w", err)
	}
	if err := verifyIndexedColumns(row, snapshot); err != nil {
		return arkchannel.Record{}, err
	}

	var authorization *chainhash.Hash
	if row.AuthorizedBackingTxid != nil {
		authorization, err = chainhash.NewHash(
			row.AuthorizedBackingTxid,
		)
		if err != nil {
			return arkchannel.Record{}, err
		}
	}

	return arkchannel.Record{
		AuthorizedBackingTxID: authorization,
		FundingSignature:      row.FundingSignature,
		Snapshot:              snapshot,
		Revision:              uint64(row.Revision),
		CreatedAt:             time.Unix(row.CreatedAt, 0).UTC(),
		UpdatedAt:             time.Unix(row.UpdatedAt, 0).UTC(),
		PrePONRStartedAt:      nullableUnixTime(row.PrePonrStartedAt),
	}, nil
}

// verifyIndexedColumns rejects any divergence between indexed SQL columns and
// the decoded snapshot blob.
func verifyIndexedColumns(row sqlc.ArkChannel, s arkchannel.Snapshot) error {
	if !bytes.Equal(row.ChannelID, s.Terms.ID[:]) ||
		!bytes.Equal(
			row.PendingChannelID, s.Terms.PendingChannelID[:],
		) ||
		!bytes.Equal(
			row.ReservedScid, encodeSCID(s.Terms.ReservedSCID),
		) ||
		!bytes.Equal(row.ClientNodeKey, s.Terms.ClientNodeKey[:]) ||
		row.Phase != int32(s.Phase) ||
		row.HasCoopClose != (s.CooperativeClose != nil) {
		return fmt.Errorf("Ark channel index columns disagree with " +
			"snapshot blob")
	}
	idx := indexedArkChannelFields(s)
	if !bytes.Equal(row.OorSessionID, idx.oorSessionID) ||
		row.SourceIndex != idx.sourceIndex ||
		!bytes.Equal(row.ChannelPointTxid, idx.channelPointTxID) ||
		row.ChannelPointIndex != idx.channelPointIndex {
		return fmt.Errorf("Ark channel source/backing index columns " +
			"disagree with snapshot blob")
	}

	return nil
}

func nullableUnixTime(value sql.NullInt64) time.Time {
	if !value.Valid {
		return time.Time{}
	}

	return time.Unix(value.Int64, 0).UTC()
}

func copyFixed(dst, src []byte, field string) error {
	if len(src) != len(dst) {
		return fmt.Errorf("%s has %d bytes, expected %d", field,
			len(src), len(dst))
	}

	copy(dst, src)

	return nil
}

func encodeSCID(scid uint64) []byte {
	var encoded [8]byte
	binary.BigEndian.PutUint64(encoded[:], scid)

	return encoded[:]
}

var _ arkchannel.Store = (*ArkChannelStoreDB)(nil)
