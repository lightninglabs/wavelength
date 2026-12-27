//go:build walletdiff

package difftest

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	btcwalletrpc "github.com/btcsuite/btcwallet/rpc/walletrpc"
	"github.com/lightninglabs/wavelength/harness"
	"github.com/lightninglabs/wavelength/waverpc"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

// side names one of the two daemons under comparison.
type side string

const (
	sideOld side = "old"
	sideNew side = "new"
)

// walletPassword unlocks every wallet the harness creates.
var walletPassword = []byte("walletdiff-password")

// daemonConfig selects the wallet backend a daemon runs.
type daemonConfig struct {
	// walletType is lwwallet or btcwallet.
	walletType string

	// dbBackend is bolt or sqlite.
	dbBackend string
}

// String names the configuration in test and directory names.
func (c daemonConfig) String() string {
	return c.walletType + "-" + c.dbBackend
}

// daemon is one running waved process and its RPC clients.
type daemon struct {
	t    *testing.T
	side side
	bin  string
	dir  string
	cfg  daemonConfig
	env  *chainEnv

	rpcAddr   string
	pprofAddr string
	cmd       *exec.Cmd
	exited    chan error
	logFile   *os.File

	conn   *grpc.ClientConn
	wallet btcwalletrpc.WalletServiceClient
	ctl    waverpc.DaemonServiceClient

	// streams collects the notification streams opened once the wallet
	// is ready; cancelStreams ends them.
	streams       *streamLog
	cancelStreams func()
}

// chainEnv is the shared regtest chain both daemons follow.
type chainEnv struct {
	h       *harness.Harness
	feeURL  string
	workDir string
}

// binaryFor returns the waved binary for a side, from WAVED_OLD or WAVED_NEW.
func binaryFor(t *testing.T, s side) string {
	t.Helper()

	key := "WAVED_" + strings.ToUpper(string(s))
	bin := os.Getenv(key)
	if bin == "" {
		t.Skipf("%s is not set; see difftest/README.md", key)
	}
	_, err := os.Stat(bin)
	require.NoError(t, err, "%s=%s", key, bin)

	return bin
}

// freePort returns a localhost TCP port that was free a moment ago.
func freePort(t *testing.T) int {
	t.Helper()

	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer l.Close()

	return l.Addr().(*net.TCPAddr).Port
}

// newDaemon prepares, but does not start, a daemon in its own directory.
func newDaemon(t *testing.T, env *chainEnv, s side, cfg daemonConfig,
	name string) *daemon {

	t.Helper()

	dir := filepath.Join(env.workDir, name+"-"+string(s))
	require.NoError(t, os.MkdirAll(dir, 0o700))

	return &daemon{
		t:    t,
		side: s,
		bin:  binaryFor(t, s),
		dir:  dir,
		cfg:  cfg,
		env:  env,
	}
}

// writeConfig writes the daemon's waved.conf. The Ark server address points
// at a closed port: the wallet RPCs under comparison must not need an
// operator. Some options (the neutrino peers) exist only in the file.
func (d *daemon) writeConfig() string {
	lines := []string{
		"datadir=" + d.dir,
		"network=regtest",
		"rpc.listenaddr=" + d.rpcAddr,
		"rpc.notls=true",
		"rpc.no-macaroons=true",
		"rpc.gateway.enabled=false",
		"server.host=127.0.0.1:1",
		"server.insecure=true",
		"wallet.type=" + d.cfg.walletType,
		"wallet.dbbackend=" + d.cfg.dbBackend,
		"wallet.pollinterval=1s",
		"pprof.listen=" + d.pprofAddr,
	}

	// WALLETDIFF_DEBUGLEVEL passes a debuglevel through to both daemons,
	// for example "LWWL=debug,info" when diagnosing a stall.
	if level := os.Getenv("WALLETDIFF_DEBUGLEVEL"); level != "" {
		lines = append(lines, "debuglevel="+level)
	}

	switch d.cfg.walletType {
	case "lwwallet":
		lines = append(lines, "wallet.esploraurl="+d.env.h.EsploraURL)

	case "btcwallet":
		lines = append(lines,
			"wallet.btcwallet_peers="+d.env.h.BitcoindP2P,
			"wallet.feeurl="+d.env.feeURL,
		)
	}

	path := filepath.Join(d.dir, "waved.conf")
	err := os.WriteFile(
		path, []byte(strings.Join(lines, "\n")+"\n"), 0o600,
	)
	require.NoError(d.t, err)

	return path
}

// start launches the process and dials its RPC port, failing the test if
// it does not come up.
func (d *daemon) start() {
	d.t.Helper()

	require.NoError(d.t, d.tryStart())
}

// tryStart launches the process and dials its RPC port.
func (d *daemon) tryStart() error {
	t := d.t
	t.Helper()

	d.rpcAddr = fmt.Sprintf("127.0.0.1:%d", freePort(t))
	d.pprofAddr = fmt.Sprintf("127.0.0.1:%d", freePort(t))

	logPath := filepath.Join(d.dir, "stdout.log")
	f, err := os.OpenFile(
		logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600,
	)
	require.NoError(t, err)
	d.logFile = f

	cmd := exec.Command(d.bin, "--configfile="+d.writeConfig())
	cmd.Stdout = f
	cmd.Stderr = f
	require.NoError(t, cmd.Start())
	d.cmd = cmd
	d.exited = make(chan error, 1)
	go func() {
		d.exited <- cmd.Wait()
	}()

	conn, err := grpc.NewClient(
		d.rpcAddr,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	require.NoError(t, err)
	d.conn = conn
	d.wallet = btcwalletrpc.NewWalletServiceClient(conn)
	d.ctl = waverpc.NewDaemonServiceClient(conn)

	t.Cleanup(d.stop)

	return d.waitRPC()
}

// waitRPC waits until the daemon answers GetInfo. It returns an error with
// the tail of the log if the daemon exits first or never answers.
func (d *daemon) waitRPC() error {
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case err := <-d.exited:
			d.exited <- err

			return fmt.Errorf("%s waved exited: %v\n%s", d.side,
				err, d.logTail(40))

		default:
		}

		ctx, cancel := context.WithTimeout(
			context.Background(), 2*time.Second,
		)
		_, err := d.ctl.GetInfo(ctx, &waverpc.GetInfoRequest{})
		cancel()
		if err == nil {
			return nil
		}

		time.Sleep(200 * time.Millisecond)
	}

	return fmt.Errorf("%s waved RPC never came up\n%s", d.side,
		d.logTail(40))
}

// stop interrupts the daemon and waits for it to exit.
func (d *daemon) stop() {
	if d.cmd == nil {
		return
	}
	d.closeStreams()
	if d.conn != nil {
		_ = d.conn.Close()
		d.conn = nil
	}

	_ = d.cmd.Process.Signal(os.Interrupt)
	select {
	case <-d.exited:
	case <-time.After(30 * time.Second):
		_ = d.cmd.Process.Kill()
		<-d.exited
	}
	d.cmd = nil
	if d.logFile != nil {
		_ = d.logFile.Close()
		d.logFile = nil
	}
}

// restart stops and starts the daemon on the same directory.
func (d *daemon) restart() {
	d.stop()
	d.start()
}

// logTail returns the last n lines of the daemon's stdout log.
func (d *daemon) logTail(n int) string {
	f, err := os.Open(filepath.Join(d.dir, "stdout.log"))
	if err != nil {
		return err.Error()
	}
	defer f.Close()

	var lines []string
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		// Skip the flag usage waved prints when it exits on an
		// error, so the error itself stays in view.
		line := sc.Text()
		if strings.HasPrefix(strings.TrimSpace(line), "-") {
			continue
		}
		lines = append(lines, line)
		if len(lines) > n {
			lines = lines[1:]
		}
	}

	return strings.Join(lines, "\n")
}

// diagnoseStall saves what a stalled daemon is doing next to its log: two
// goroutine dumps five seconds apart and a ten-second CPU profile between
// them, which tell a deadlock from a spin from slow progress. It returns a
// line naming the files.
func (d *daemon) diagnoseStall(tag string) string {
	first := d.savePprof("goroutine?debug=2", "goroutines-"+tag+"-a.txt")
	cpu := d.savePprof("profile?seconds=10", "cpu-"+tag+".pprof")
	second := d.savePprof("goroutine?debug=2", "goroutines-"+tag+"-b.txt")

	return strings.Join([]string{first, cpu, second}, ", ")
}

// savePprof fetches one pprof endpoint into a file in the daemon's
// directory and returns the file's path or the error.
func (d *daemon) savePprof(endpoint, name string) string {
	url := "http://" + d.pprofAddr + "/debug/pprof/" + endpoint
	client := http.Client{Timeout: 30 * time.Second}
	resp, err := client.Get(url)
	if err != nil {
		return name + ": " + err.Error()
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return name + ": " + err.Error()
	}
	path := filepath.Join(d.dir, name)
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		return name + ": " + err.Error()
	}

	return path
}
