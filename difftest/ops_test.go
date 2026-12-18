//go:build walletdiff

package difftest

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	btcwalletrpc "github.com/btcsuite/btcwallet/rpc/walletrpc"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

// rpcTimeout bounds every single RPC.
const rpcTimeout = 30 * time.Second

// settleTimeout bounds how long a state comparison retries while the two
// wallets catch up with the chain.
const settleTimeout = 45 * time.Second

// continueOnDivergence keeps a run going past an unexplained divergence.
var continueOnDivergence = os.Getenv("WALLETDIFF_CONTINUE") == "1"

// pair is two daemons, old and new, holding the same wallet on the same
// chain. Every operation runs on both, and the answers are compared.
type pair struct {
	t        *testing.T
	env      *chainEnv
	scenario string
	cfg      daemonConfig
	old      *daemon
	new      *daemon
	rep      *report
	step     string

	norms   []normalizer
	waivers []waiver

	// unexplained counts divergences no normalizer or waiver covered.
	unexplained int
}

// newPair prepares both daemons for one scenario and configuration.
func newPair(t *testing.T, env *chainEnv, rep *report, scenario string,
	cfg daemonConfig) *pair {

	t.Helper()

	name := scenario + "-" + cfg.String()
	p := &pair{
		t:        t,
		env:      env,
		scenario: scenario,
		cfg:      cfg,
		old:      newDaemon(t, env, sideOld, cfg, name),
		new:      newDaemon(t, env, sideNew, cfg, name),
		rep:      rep,
		norms:    defaultNormalizers(),
		waivers:  defaultWaivers(),
	}

	return p
}

// sides returns both daemons, old first.
func (p *pair) sides() []*daemon {
	return []*daemon{p.old, p.new}
}

// setStep names the current step in logs and the report.
func (p *pair) setStep(format string, args ...any) {
	p.step = fmt.Sprintf(format, args...)
	p.t.Logf("[%s/%s] %s", p.scenario, p.cfg, p.step)
}

// record judges one comparison and reports it. It returns false on an
// unexplained divergence.
func (p *pair) record(op string, oldR, newR result, final bool) bool {
	kind, reasons := judge(op, oldR, newR, p.norms, p.waivers)
	if kind == "" {
		return true
	}
	if kind == kindUnexplained && !final {
		return false
	}

	p.rep.add(divergence{
		Scenario: p.scenario,
		Config:   p.cfg.String(),
		Step:     p.step,
		Op:       op,
		Kind:     kind,
		Reasons:  reasons,
		Old:      oldR,
		New:      newR,
	})
	if kind != kindUnexplained {
		return true
	}

	p.unexplained++
	oldJ, _ := json.MarshalIndent(oldR, "", "  ")
	newJ, _ := json.MarshalIndent(newR, "", "  ")
	msg := fmt.Sprintf("unexplained divergence in %s at step %q:\n"+
		"old: %s\nnew: %s", op, p.step, oldJ, newJ)
	if continueOnDivergence {
		p.t.Error(msg)
	} else {
		p.t.Fatal(msg)
	}

	return false
}

// call runs fn on both daemons, compares the answers once, and returns the
// raw responses.
func call[T proto.Message](p *pair, op string,
	fn func(ctx context.Context, d *daemon) (T, error)) (T, T) {

	p.t.Helper()

	oldResp, oldErr := runOn(p.old, fn)
	newResp, newErr := runOn(p.new, fn)
	p.record(
		op, canon(p.t, oldResp, oldErr), canon(p.t, newResp, newErr),
		true,
	)

	return oldResp, newResp
}

// settle runs fn on both daemons until the answers agree, or reports the
// last difference after settleTimeout. State queries use it, since the two
// wallets observe the chain on their own schedules.
func settle[T proto.Message](p *pair, op string,
	fn func(ctx context.Context, d *daemon) (T, error)) (T, T) {

	p.t.Helper()

	deadline := time.Now().Add(settleTimeout)
	for {
		oldResp, oldErr := runOn(p.old, fn)
		newResp, newErr := runOn(p.new, fn)
		oldR := canon(p.t, oldResp, oldErr)
		newR := canon(p.t, newResp, newErr)

		final := time.Now().After(deadline)
		if p.record(op, oldR, newR, final) || final {
			return oldResp, newResp
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// runOn calls fn with a bounded context.
func runOn[T proto.Message](d *daemon,
	fn func(ctx context.Context, d *daemon) (T, error)) (T, error) {

	ctx, cancel := context.WithTimeout(context.Background(), rpcTimeout)
	defer cancel()

	return fn(ctx, d)
}

// tipHeight returns bitcoind's best height.
func (p *pair) tipHeight() int32 {
	return int32(p.env.h.BlockCount())
}

// waitSynced waits until both wallets report bitcoind's tip.
func (p *pair) waitSynced() {
	t := p.t
	t.Helper()

	want := p.tipHeight()
	wantHash := p.env.h.BestBlockHeader().Hash
	for _, d := range p.sides() {
		var last *btcwalletrpc.AccountsResponse
		deadline := time.Now().Add(2 * time.Minute)
		for time.Now().Before(deadline) {
			resp, err := runOn(d, accounts)
			if err == nil {
				last = resp
				hash, herr := chainhash.NewHash(
					resp.CurrentBlockHash,
				)
				if resp.CurrentBlockHeight == want &&
					herr == nil &&
					hash.String() == wantHash {

					break
				}
			}
			time.Sleep(250 * time.Millisecond)
		}
		require.NotNil(t, last, "%s never answered Accounts", d.side)
		if last.CurrentBlockHeight != want {
			dump := d.diagnoseStall(fmt.Sprintf("tip%d", want))
			t.Fatalf("%s stuck at %d, did not reach tip %d; "+
				"saved %s\n%s", d.side,
				last.CurrentBlockHeight, want, dump,
				d.logTail(30))
		}
	}
}

// checkState compares everything a caller can read about the wallets:
// accounts, per-account balances at zero and one confirmation, and the full
// transaction history. It waits for both to reach the chain tip first.
func (p *pair) checkState() {
	p.t.Helper()

	p.waitSynced()

	oldAccts, _ := settle(p, "Accounts", accounts)
	settle(p, "GetTransactions", allTransactions)

	if oldAccts == nil {
		return
	}
	for _, a := range oldAccts.Accounts {
		for _, confs := range []int32{0, 1} {
			op := fmt.Sprintf("Balance(%d,%d)", a.AccountNumber,
				confs)
			settle(p, op, balance(a.AccountNumber, confs))
		}
	}

	p.checkStreams()
}

// mine mines blocks and waits for both wallets to see them.
func (p *pair) mine(n int) {
	p.env.h.Generate(n)
	p.waitSynced()
}

// accounts lists the wallet's accounts.
func accounts(ctx context.Context,
	d *daemon) (*btcwalletrpc.AccountsResponse, error) {

	return d.wallet.Accounts(ctx, &btcwalletrpc.AccountsRequest{})
}

// allTransactions returns the full history, mined and unmined.
func allTransactions(ctx context.Context,
	d *daemon) (*btcwalletrpc.GetTransactionsResponse, error) {

	return d.wallet.GetTransactions(
		ctx, &btcwalletrpc.GetTransactionsRequest{
			StartingBlockHeight: 0,
			EndingBlockHeight:   -1,
		},
	)
}

// balance returns a closure that reads one account's balance.
func balance(account uint32, confs int32) func(context.Context,
	*daemon) (*btcwalletrpc.BalanceResponse, error) {

	return func(ctx context.Context,
		d *daemon) (*btcwalletrpc.BalanceResponse, error) {

		return d.wallet.Balance(ctx, &btcwalletrpc.BalanceRequest{
			AccountNumber:         account,
			RequiredConfirmations: confs,
		})
	}
}

// nextAddress returns a closure that derives the next address.
func nextAddress(account uint32,
	kind btcwalletrpc.NextAddressRequest_Kind) func(context.Context,
	*daemon) (*btcwalletrpc.NextAddressResponse, error) {

	return func(ctx context.Context,
		d *daemon) (*btcwalletrpc.NextAddressResponse, error) {

		return d.wallet.NextAddress(
			ctx, &btcwalletrpc.NextAddressRequest{
				Account: account,
				Kind:    kind,
			},
		)
	}
}

// fund returns a closure that selects coins for a target amount.
func fund(account uint32, amount int64, confs int32,
	change bool) func(context.Context,
	*daemon) (*btcwalletrpc.FundTransactionResponse, error) {

	return func(ctx context.Context,
		d *daemon) (*btcwalletrpc.FundTransactionResponse, error) {

		return d.wallet.FundTransaction(
			ctx, &btcwalletrpc.FundTransactionRequest{
				Account:               account,
				TargetAmount:          amount,
				RequiredConfirmations: confs,
				IncludeChangeScript:   change,
			},
		)
	}
}

// sign returns a closure that signs a serialized transaction.
func sign(tx []byte, pass []byte) func(context.Context,
	*daemon) (*btcwalletrpc.SignTransactionResponse, error) {

	return func(ctx context.Context,
		d *daemon) (*btcwalletrpc.SignTransactionResponse, error) {

		return d.wallet.SignTransaction(
			ctx, &btcwalletrpc.SignTransactionRequest{
				Passphrase:            pass,
				SerializedTransaction: tx,
			},
		)
	}
}

// publish returns a closure that broadcasts a signed transaction.
func publish(tx []byte) func(context.Context,
	*daemon) (*btcwalletrpc.PublishTransactionResponse, error) {

	return func(ctx context.Context,
		d *daemon) (*btcwalletrpc.PublishTransactionResponse, error) {

		return d.wallet.PublishTransaction(
			ctx, &btcwalletrpc.PublishTransactionRequest{
				SignedTransaction: tx,
			},
		)
	}
}

// buildSpend turns a FundTransaction answer into an unsigned transaction
// that pays amount to dest and the rest, less fee, to the change script.
func buildSpend(t *testing.T, f *btcwalletrpc.FundTransactionResponse,
	dest []byte, amount, fee int64) []byte {

	t.Helper()

	tx := wire.NewMsgTx(2)
	for _, in := range f.SelectedOutputs {
		hash, err := chainhash.NewHash(in.TransactionHash)
		require.NoError(t, err)
		tx.AddTxIn(wire.NewTxIn(
			wire.NewOutPoint(hash, in.OutputIndex), nil, nil,
		))
	}
	tx.AddTxOut(wire.NewTxOut(amount, dest))
	if change := f.TotalAmount - amount - fee; change > 0 &&
		len(f.ChangePkScript) > 0 {

		tx.AddTxOut(wire.NewTxOut(change, f.ChangePkScript))
	}

	var buf bytes.Buffer
	require.NoError(t, tx.Serialize(&buf))

	return buf.Bytes()
}

// spend funds, signs and publishes a payment from one account on both
// daemons, building the transaction from old's coin selection. It returns
// the signed transaction, or nil when the account cannot pay.
func (p *pair) spend(account uint32, amount, fee int64,
	dest []byte) *wire.MsgTx {

	p.t.Helper()

	f, _ := call(p, "FundTransaction", fund(account, amount, 1, true))
	if f == nil || f.TotalAmount < amount+fee {
		return nil
	}
	unsigned := buildSpend(p.t, f, dest, amount, fee)
	signed, _ := call(p, "SignTransaction", sign(unsigned, walletPassword))
	if signed == nil || len(signed.UnsignedInputIndexes) > 0 {
		return nil
	}
	call(p, "PublishTransaction", publish(signed.Transaction))

	return decodeTx(p.t, signed.Transaction)
}
