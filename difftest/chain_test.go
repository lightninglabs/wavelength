//go:build walletdiff

package difftest

import (
	"context"
	"crypto/sha256"
	"flag"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	btcwalletrpc "github.com/btcsuite/btcwallet/rpc/walletrpc"
	"github.com/lightninglabs/wavelength/harness"
	"github.com/lightninglabs/wavelength/waverpc"
	"github.com/lightningnetwork/lnd/aezeed"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var outDir = flag.String(
	"walletdiff.out", "", "directory that keeps every run's wallets, "+
		"daemon logs and divergence report (default: a temp dir)",
)

// newChainEnv starts bitcoind and electrs, and serves a static fee estimate
// endpoint for the neutrino backend.
func newChainEnv(t *testing.T) *chainEnv {
	t.Helper()

	base := *outDir
	if base == "" {
		base = t.TempDir()
	}
	workDir := filepath.Join(base, sanitize(t.Name()))
	require.NoError(t, os.RemoveAll(workDir))
	require.NoError(t, os.MkdirAll(workDir, 0o700))

	opts := harness.DefaultOptions()
	opts.ArtifactsBaseDir = filepath.Join(workDir, "harness")
	opts.GroupName = "walletdiff"
	h := harness.NewHarness(t, &opts)
	h.Start()
	t.Cleanup(h.Stop)

	fees := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(feeEstimatesJSON))
		},
	))
	t.Cleanup(fees.Close)

	return &chainEnv{
		h:       h,
		feeURL:  fees.URL,
		workDir: workDir,
	}
}

// feeEstimatesJSON is a flat fee curve in sat/kvB, so both versions see the
// same estimate at every target.
const feeEstimatesJSON = `{"fee_by_block_target":{"1":2000,"2":2000,` +
	`"3":2000,"6":2000,"12":2000,"25":2000,"144":2000}}`

// sanitize turns a test name into a directory name.
func sanitize(name string) string {
	out := []byte(name)
	for i, c := range out {
		if c == '/' || c == ' ' {
			out[i] = '_'
		}
	}

	return string(out)
}

// testMnemonic derives a deterministic aezeed mnemonic from a label, so both
// sides of a pair, and every rerun, hold the same keys.
func testMnemonic(t *testing.T, label string,
	birthday time.Time) []string {

	t.Helper()

	sum := sha256.Sum256([]byte("walletdiff/" + label))
	var entropy [aezeed.EntropySize]byte
	copy(entropy[:], sum[:])

	seed, err := aezeed.New(aezeed.CipherSeedVersion, &entropy, birthday)
	require.NoError(t, err)
	mnemonic, err := seed.ToMnemonic(nil)
	require.NoError(t, err)

	return mnemonic[:]
}

// initWallet creates the daemon's wallet from a mnemonic and waits until the
// native wallet RPC answers.
func (d *daemon) initWallet(mnemonic []string) {
	t := d.t
	t.Helper()

	ctx, cancel := context.WithTimeout(
		context.Background(), walletServicesWait,
	)
	defer cancel()

	_, err := d.ctl.InitWallet(ctx, &waverpc.InitWalletRequest{
		Mnemonic:       mnemonic,
		WalletPassword: walletPassword,
	})
	requireWalletStarted(t, err, d, "InitWallet")

	d.waitWalletRPC()
	d.openStreams()
}

// unlock unlocks an existing wallet after a restart.
func (d *daemon) unlock() {
	d.t.Helper()

	require.NoError(d.t, d.tryUnlock())
}

// tryUnlock unlocks an existing wallet and waits for the wallet RPC.
func (d *daemon) tryUnlock() error {
	ctx, cancel := context.WithTimeout(
		context.Background(), walletServicesWait,
	)
	defer cancel()

	_, err := d.ctl.UnlockWallet(ctx, &waverpc.UnlockWalletRequest{
		WalletPassword: walletPassword,
	})
	if err != nil && status.Code(err) != codes.DeadlineExceeded {
		return fmt.Errorf("%s UnlockWallet: %w\n%s", d.side, err,
			d.logTail(40))
	}

	if err := d.tryWaitWalletRPC(); err != nil {
		return err
	}
	d.openStreams()

	return nil
}

// walletServicesWait bounds InitWallet and UnlockWallet. Both start the
// wallet and then wait for the Ark operator services, which never come up
// here because no operator runs. Past this wait the wallet is live.
const walletServicesWait = 15 * time.Second

// requireWalletStarted accepts a nil error or the deadline of the wait for
// the absent operator, and fails on anything else.
func requireWalletStarted(t *testing.T, err error, d *daemon, op string) {
	t.Helper()

	if err == nil || status.Code(err) == codes.DeadlineExceeded {
		return
	}

	t.Fatalf("%s %s: %v\n%s", d.side, op, err, d.logTail(40))
}

// waitWalletRPC waits until the native wallet service answers.
func (d *daemon) waitWalletRPC() {
	d.t.Helper()

	require.NoError(d.t, d.tryWaitWalletRPC())
}

// tryWaitWalletRPC waits until the native wallet service stops answering
// FailedPrecondition.
func (d *daemon) tryWaitWalletRPC() error {
	var lastErr error
	deadline := time.Now().Add(90 * time.Second)
	for time.Now().Before(deadline) {
		ctx, cancel := context.WithTimeout(
			context.Background(), 5*time.Second,
		)
		_, lastErr = d.wallet.Network(ctx, networkReq())
		cancel()
		if lastErr == nil {
			return nil
		}
		time.Sleep(250 * time.Millisecond)
	}

	return fmt.Errorf("%s wallet RPC never became ready: %w\n%s", d.side,
		lastErr, d.logTail(40))
}

// networkReq is the empty Network request.
func networkReq() *btcwalletrpc.NetworkRequest {
	return &btcwalletrpc.NetworkRequest{}
}
