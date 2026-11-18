package channelruntime

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightninglabs/wavelength/arkchannel"
	"github.com/lightninglabs/wavelength/chainsource"
	"github.com/lightninglabs/wavelength/vtxo"
	"github.com/stretchr/testify/require"
)

// backingConfirmationBackend exposes only the local confirmation boundary.
type backingConfirmationBackend struct {
	chainsource.ChainBackend
	registered chan struct{}
	confirmed  chan *chainsource.TxConfirmation
	hint       uint32
}

// RegisterConf retains a buffered confirmation watch until its caller stops.
func (b *backingConfirmationBackend) RegisterConf(_ context.Context,
	_ *chainhash.Hash, _ []byte, _ uint32, hint uint32, _ bool) (
	*chainsource.ConfRegistration, error) {

	b.hint = hint
	close(b.registered)

	return &chainsource.ConfRegistration{
		Confirmed: b.confirmed, Cancel: func() {},
	}, nil
}

// TestChannelBackingRequiresExactConfirmation rejects absent or unrelated
// confirmation evidence and cannot mistake mempool publication for a winner.
func TestChannelBackingRequiresExactConfirmation(t *testing.T) {
	t.Parallel()

	for _, valid := range []bool{true, false} {
		name := "unrelated transaction"
		if valid {
			name = "exact backing"
		}
		t.Run(name, func(t *testing.T) {
			tx := wire.NewMsgTx(2)
			tx.AddTxIn(&wire.TxIn{})
			tx.AddTxOut(
				&wire.TxOut{
					Value:    1_000,
					PkScript: []byte{0x51},
				},
			)
			var raw bytes.Buffer
			require.NoError(t, tx.Serialize(&raw))
			backing := arkchannel.Backing{
				ChannelPoint: wire.OutPoint{
					Hash: tx.TxHash(),
				},
				Transaction: raw.Bytes(),
			}
			backend := &backingConfirmationBackend{
				registered: make(chan struct{}),
				confirmed: make(
					chan *chainsource.TxConfirmation, 1,
				),
			}
			watcher := newArkChannelSourceWatcher(backend, nil, nil)
			defer watcher.Stop()
			archive := &arkChannelRecoveryArchive{watcher: watcher}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			result := make(chan error, 1)
			go func() {
				result <- archive.WaitForChannelBacking(
					ctx, arkchannel.ID{1}, backing,
				)
			}()
			<-backend.registered
			require.EqualValues(t, 1, backend.hint)
			select {
			case err := <-result:
				t.Fatalf("premature backing return: %v", err)

			default:
			}
			if !valid {
				tx = tx.Copy()
				tx.TxOut[0].Value++
			}
			backend.confirmed <- &chainsource.TxConfirmation{
				Tx: tx, BlockHeight: 500,
			}
			select {
			case err := <-result:
				if valid {
					require.NoError(t, err)
				} else {
					require.Error(t, err)
				}

			case <-time.After(5 * time.Second):
				t.Fatal("local confirmation was not consumed")
			}
		})
	}
}

// TestChannelSourceScanFloor never substitutes a peer's OOR creation
// height for the earlier chain evidence in a multi-commitment proof.
func TestChannelSourceScanFloor(t *testing.T) {
	t.Parallel()

	desc := &vtxo.Descriptor{
		CreatedHeight: 200,
		Ancestry: []vtxo.Ancestry{
			{
				CommitmentHeight: 150,
			},
			{
				CommitmentHeight: 110,
			},
		},
	}
	require.EqualValues(t, 110, sourceScanFloor(desc))
	desc.Ancestry[1].CommitmentHeight = 0
	require.EqualValues(t, 1, sourceScanFloor(desc))
}

// TestExpiryPayoutWatchHeight exercises the direct confirmation path with
// no height metadata. A zero hint would be rejected by lnd.
func TestExpiryPayoutWatchHeight(t *testing.T) {
	t.Parallel()

	terms := testPrePONRTerms(t)
	source := testPrePONRBinding(t, terms)
	request := closeRequest(terms)
	template, err := arkchannel.NewCooperativeCloseTemplate(
		terms, source, *request, terms.Capacity, 0, 10,
	)
	require.NoError(t, err)
	backend := &backingConfirmationBackend{
		registered: make(chan struct{}),
	}
	ep := testArkChannelResumeController(t)
	ep.cfg.ChainBackend = backend
	ep.StartLifecycleWorker(func(ctx context.Context) {
		ep.observeExpiringPayout(ctx, nil, arkchannel.Snapshot{
			Terms: terms, Source: &source,
			CooperativeCloseRequest: request,
			CooperativeClose: &arkchannel.CooperativeClose{
				Proposal: template.Proposal(),
				TxID:     template.ArkTransaction().TxHash(),
			},
		})
	})
	select {
	case <-backend.registered:
		require.EqualValues(t, 1, backend.hint)

	case <-time.After(3 * time.Second):
		t.Fatal("payout confirmation was not registered")
	}
	ep.Quiesce()
}
