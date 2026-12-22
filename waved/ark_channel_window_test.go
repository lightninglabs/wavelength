package waved

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/lightninglabs/wavelength/db"
	"github.com/lightninglabs/wavelength/lib/types"
	"github.com/lightningnetwork/lnd/clock"
	fn "github.com/lightningnetwork/lnd/fn/v2"
	"github.com/stretchr/testify/require"
)

// TestAutoChannelRegistersPayout verifies that no channel opens before the
// operator knows where its payout goes.
func TestAutoChannelRegistersPayout(t *testing.T) {
	t.Parallel()

	h := newAutoHarness(t)
	h.fund(t, 100_000)
	h.set(t, true)
	h.registerErr = errors.New("no answer")
	require.ErrorIs(t, h.manager.pass(t.Context()), h.registerErr)
	require.Empty(t, h.channel.opened)

	h.registerErr = nil
	h.clock.SetTime(h.clock.Now().Add(time.Hour))
	require.NoError(t, h.manager.pass(t.Context()))
	require.Equal(t, []btcutil.Amount{99_000}, h.channel.opened)
}

// scriptLookup is a store that knows at most one receive script.
type scriptLookup struct {
	record *db.OwnedReceiveScriptRecord
}

// LookupOwnedReceiveScript returns the configured script.
func (s scriptLookup) LookupOwnedReceiveScript(context.Context, []byte) (
	*db.OwnedReceiveScriptRecord, error) {

	if s.record == nil {
		return nil, sql.ErrNoRows
	}

	return s.record, nil
}

// TestRefreshDeliveryRegistered verifies which registrations a close and an
// open can use again.
func TestRefreshDeliveryRegistered(t *testing.T) {
	t.Parallel()

	now := time.Unix(1_800_000_000, 0)
	key, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	server := &Server{clk: clock.NewTestClock(now)}
	terms := &types.OperatorTerms{PubKey: key.PubKey(), VTXOExitDelay: 144}
	done := fn.Some(now.Add(-time.Hour))
	soon := now.Add(arkChannelRefreshMinLife)
	later := soon.Add(time.Second)
	for name, test := range map[string]struct {
		record *db.OwnedReceiveScriptRecord
		opens  bool
		want   bool
	}{
		"unknown": {},
		"too short for a new channel": {
			opens: true,
			record: &db.OwnedReceiveScriptRecord{
				RegistrationCompletedAt: done,
				RegistrationExpiresAt: now.Add(
					arkChannelOpenMinLife,
				),
			},
		},
		"registered today": {
			opens: true, want: true,
			record: &db.OwnedReceiveScriptRecord{
				RegistrationCompletedAt: done,
				RegistrationExpiresAt: now.Add(
					defaultOORRegistrationTTL - time.Hour,
				),
			},
		},
		"valid": {
			want: true,
			record: &db.OwnedReceiveScriptRecord{
				RegistrationCompletedAt: done,
				RegistrationExpiresAt:   later,
			},
		},
		"ends soon": {
			record: &db.OwnedReceiveScriptRecord{
				RegistrationCompletedAt: done,
				RegistrationExpiresAt:   soon,
			},
		},
		"never confirmed": {
			record: &db.OwnedReceiveScriptRecord{
				RegistrationExpiresAt: later,
			},
		},
		"removed": {
			record: &db.OwnedReceiveScriptRecord{
				RegistrationCompletedAt: done,
				RegistrationExpiresAt:   later,
				UnregisteredAt:          done,
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			minLife := arkChannelRefreshMinLife
			if test.opens {
				minLife = arkChannelOpenMinLife
			}
			registered, err := server.refreshDeliveryRegistered(
				t.Context(), scriptLookup{
					record: test.record,
				},
				key.PubKey(),
				terms,
				minLife,
			)
			require.NoError(t, err)
			require.Equal(t, test.want, registered)
		})
	}
}
