/*
 * Copyright (c) 2026. TxnLab Inc.
 */

package cli

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/algorand/go-algorand-sdk/v2/crypto"

	"github.com/TxnLab/zerosignal/go/keystore"
	"github.com/TxnLab/zerosignal/go/solana/zsescrow"
	sdkwallet "github.com/TxnLab/zerosignal/go/wallet"
	"github.com/TxnLab/zerosignal/go/zs"

	"github.com/TxnLab/zs-proxy/internal/app"
	"github.com/TxnLab/zs-proxy/internal/cli/service"
	"github.com/TxnLab/zs-proxy/internal/config"
	"github.com/TxnLab/zs-proxy/internal/daemon"
	"github.com/TxnLab/zs-proxy/internal/paths"
	"github.com/TxnLab/zs-proxy/internal/wallet"
)

// unreadableKeys names a source of keys with no such scheme, which fails without
// the retries a missing file gets.
const unreadableKeys = "fees=nowhere://x"

func canSign(cfg *config.Config, keys app.Options, addr string) bool {
	if cfg.OnSolana() {
		return keys.SolanaKeys.HasAccount(addr)
	}
	return keys.Keystore.HasAccount(addr)
}

// A wallet nothing would sign with stays locked: here it can't be opened, so
// reaching for it is an error.
func TestGrantToken_LeavesTheWalletLocked(t *testing.T) {
	isolateWalletState(t)
	generateWallet(t)
	meta, err := wallet.DefaultMetadata()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("ZEROSIGNAL_KEYSTORE_PASSPHRASE", "not-the-passphrase")
	t.Setenv("FEES_MNEMONIC", abandonArt)
	algoFees, _, err := wallet.DeriveAddress(abandonArt)
	if err != nil {
		t.Fatal(err)
	}
	solFees, err := wallet.DeriveSolanaAddress(abandonArt)
	if err != nil {
		t.Fatal(err)
	}
	solanaGrant := zsescrow.ProgramID.String()
	for _, tc := range []struct {
		name       string
		n          zs.Network
		grant      string
		fees       string
		wantLocked bool
	}{
		{"Algorand", zs.Testnet(), "42", "", true},
		{"Algorand, fees from the environment", zs.Testnet(), "42", algoFees, true},
		{"Algorand, fees from the wallet", zs.Testnet(), "42", meta.Address, false},
		{"Solana", zs.SolanaDevnet(), solanaGrant, "", true},
		{"Solana, fees from the environment", zs.SolanaDevnet(), solanaGrant, solFees, true},
		{"Solana, fees from the wallet", zs.SolanaDevnet(), solanaGrant, meta.SolanaAddress, false},
	} {
		agent := setGrantToken(t, tc.n, tc.grant)
		t.Setenv("PROXY_ZS_FEE_PAYER_ADDR", tc.fees)
		cfg, err := (&proxyFlags{configPath: filepath.Join(t.TempDir(), "none.yaml")}).resolveConfig()
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if needsWallet(t.Context(), cfg) == tc.wantLocked {
			t.Errorf("%s: needs the wallet: %t", tc.name, !tc.wantLocked)
		}
		keys, err := payerKeyOptions(t.Context(), cfg)
		if !tc.wantLocked {
			if err == nil {
				t.Errorf("%s: loaded without opening the wallet", tc.name)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", tc.name, err)
			continue
		}
		if cfg.Zs.ProxyPayerAddr != agent || !canSign(cfg, keys, agent) {
			t.Errorf("%s: pays as %q; want the token's %q, its key loaded", tc.name, cfg.Zs.ProxyPayerAddr, agent)
		}
		if err := app.CheckFeePayer(cfg, keys); err != nil {
			t.Errorf("%s: %v", tc.name, err)
		}
	}

	// A fee payer that is neither the environment's nor the wallet's is refused by
	// name, not by a passphrase the wallet asks for.
	for _, tc := range []struct {
		n    zs.Network
		id   string
		fees string
	}{
		{zs.Testnet(), "42", crypto.GenerateAccount().Address.String()},
		{zs.SolanaDevnet(), solanaGrant, solanaGrant},
	} {
		setGrantToken(t, tc.n, tc.id)
		t.Setenv("PROXY_ZS_FEE_PAYER_ADDR", tc.fees)
		cfg, err := (&proxyFlags{configPath: filepath.Join(t.TempDir(), "none.yaml")}).resolveConfig()
		if err != nil {
			t.Fatal(err)
		}
		if needsWallet(t.Context(), cfg) {
			t.Errorf("fee payer %s: needs a wallet that isn't its", tc.fees)
		}
		cmd, _ := bootstrapCmd()
		cmd.SetContext(t.Context())
		if err := checkKeys(cmd, cfg); err == nil || !strings.Contains(err.Error(), "zs.fee_payer_addr: "+tc.fees+" is not among the loaded keys") {
			t.Errorf("fee payer %s: %v", tc.fees, err)
		}
	}

	// Nor does the token's key wait on another source, which a fee payer's may
	// be in: one that can't be read is no reason to unlock the wallet either.
	agent := setGrantToken(t, zs.Testnet(), "42")
	t.Setenv(keystore.MnemonicURLsEnv, unreadableKeys)
	for _, fees := range []string{"", algoFees} {
		t.Setenv("PROXY_ZS_FEE_PAYER_ADDR", fees)
		cfg, err := (&proxyFlags{configPath: filepath.Join(t.TempDir(), "none.yaml")}).resolveConfig()
		if err != nil {
			t.Fatal(err)
		}
		if needsWallet(t.Context(), cfg) {
			t.Errorf("fee payer %q: an unreadable source reads as a need for the wallet", fees)
		}
		keys, err := payerKeyOptions(t.Context(), cfg)
		if fees != "" {
			if err == nil {
				t.Error("the source a fee payer's key may be in wasn't read")
			}
			continue
		}
		if err != nil || !slices.Equal(keys.Keystore.Addresses(), []string{agent}) {
			t.Errorf("with no fee payer, the token's key: %v", err)
		}
	}
}

// standInDaemon records a running process as the self-managed daemon, and
// returns whether it was stopped since.
func standInDaemon(t *testing.T, rec daemon.Record) (stopped func() bool) {
	t.Helper()
	child := exec.Command("sleep", "60")
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	// Reaped as it exits: a zombie still answers as alive.
	exited := make(chan struct{})
	go func() { _ = child.Wait(); close(exited) }()
	t.Cleanup(func() { _ = child.Process.Kill(); <-exited })
	rec.PID, rec.Listen = child.Process.Pid, "127.0.0.1:0"
	if err := daemon.Write(rec); err != nil {
		t.Fatal(err)
	}
	if _, running, _ := daemon.Running(); !running {
		t.Fatal("the stand-in daemon isn't seen as running")
	}
	return func() bool { return !daemon.Alive(rec.PID) }
}

// A restart that would come back paying from something else, or not come back,
// is refused while the daemon is still serving.
func TestRestart_KeepsADaemonOnItsGrant(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a unix child process as the stand-in daemon")
	}
	isolateWalletState(t)
	generateWallet(t)
	const testnetConfig = "algod:\n  network: testnet\nserver:\n  listen: 127.0.0.1:0\n"
	onTestnet := daemon.Record{Network: "testnet", GrantID: "42"}

	stopped := standInDaemon(t, onTestnet)
	_, err := runCLI(t, testnetConfig, "proxy", "restart")
	if err == nil || !strings.Contains(err.Error(), "pays from spending grant 42") || !strings.Contains(err.Error(), "still running") || stopped() {
		t.Errorf("a restart without the token: %v, stopped %t", err, stopped())
	}

	setGrantToken(t, zs.Mainnet(), "7")
	if _, err = runCLI(t, testnetConfig, "proxy", "restart"); err == nil || !strings.Contains(err.Error(), "ZS_GRANT_TOKEN doesn't match") || stopped() {
		t.Errorf("a restart onto a config that is refused: %v, stopped %t", err, stopped())
	}

	// The new one would exit on a fee payer it has no key for.
	setGrantToken(t, zs.Testnet(), "42")
	stranger := crypto.GenerateAccount().Address.String()
	t.Setenv("PROXY_ZS_FEE_PAYER_ADDR", stranger)
	if _, err = runCLI(t, testnetConfig, "proxy", "restart"); err == nil || !strings.Contains(err.Error(), stranger+" is not among the loaded keys") ||
		!strings.Contains(err.Error(), "still running") || stopped() {
		t.Errorf("a restart without the fee payer's key: %v, stopped %t", err, stopped())
	}
	t.Setenv("PROXY_ZS_FEE_PAYER_ADDR", "")
	cmd, _ := bootstrapCmd()
	cmd.SetContext(t.Context())

	// A new token names its own network, so the old daemon's isn't inherited.
	path := filepath.Join(t.TempDir(), "none.yaml")
	for _, tc := range []struct {
		name string
		n    zs.Network
		rec  daemon.Record
	}{
		{"the same network", zs.Testnet(), onTestnet},
		{"another network", zs.Mainnet(), onTestnet},
		{"another rail", zs.SolanaDevnet(), daemon.Record{Network: "testnet", NetworkFlag: "testnet", GrantID: "42"}},
		{"an escrow of its own", zs.Network{Algod: zs.Testnet().Algod, EscrowAppID: 999}, onTestnet},
		{"from a wallet's own funds", zs.Testnet(), daemon.Record{Network: "testnet"}},
	} {
		id := "42"
		if tc.n.Solana.Cluster != "" {
			id = zsescrow.ProgramID.String()
		}
		setGrantToken(t, tc.n, id)
		if err := (&proxyFlags{configPath: path}).checkRestart(cmd, tc.rec); err != nil {
			t.Errorf("%s: %v", tc.name, err)
		}
	}

	// A wallet's daemon keeps its network, and needs no token.
	t.Setenv(config.EnvGrantToken, "")
	f := &proxyFlags{configPath: path}
	if err := f.checkRestart(cmd, daemon.Record{Network: "testnet"}); err != nil || f.network != "testnet" {
		t.Errorf("a wallet's restart: %v, on %q", err, f.network)
	}
	// Unless the user names another.
	f = &proxyFlags{configPath: path, network: "mainnet"}
	if err := f.checkRestart(cmd, daemon.Record{Network: "testnet"}); err != nil || f.network != "mainnet" {
		t.Errorf("a restart onto mainnet: %v, on %q", err, f.network)
	}
}

// A daemon that crashed, or that a reboot ended, was still on its grant: starting
// one that pays from the wallet in its place takes a `proxy stop` first.
func TestStart_AfterAGrantsDaemonDied(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a unix child process as the dead daemon")
	}
	isolateWalletState(t)
	generateWallet(t)
	_, chain := newFakeEscrowApp(t)
	t.Setenv(envShutdownToken, "")
	real := spawnDaemon
	t.Cleanup(func() { spawnDaemon = real })
	spawned := errors.New("spawned")
	spawnDaemon = func(string, []string, string) (int, error) { return 0, spawned }
	pid := deadPID(t)
	died := func(id string) {
		t.Helper()
		if err := daemon.Write(daemon.Record{PID: pid, Listen: "127.0.0.1:0", GrantID: id}); err != nil {
			t.Fatal(err)
		}
	}

	died("42")
	// Asking about it first doesn't lose that.
	out, err := runCLI(t, chain, "proxy", "status")
	if err != nil {
		t.Fatal(err)
	}
	wantOutput(t, out, []string{"not running", "it paid from spending grant 42"}, []string{"cleared"})
	for _, command := range []string{"start", "restart"} {
		if _, err := runCLI(t, chain, "proxy", command); err == nil || errors.Is(err, spawned) || !strings.Contains(err.Error(), "the last proxy here paid from spending grant 42") {
			t.Errorf("%s without the token: %v", command, err)
		}
	}
	agent := setGrantToken(t, fakeEscrowNetwork, "42")
	for _, command := range []string{"start", "restart"} {
		if _, err := runCLI(t, chain, "proxy", command); !errors.Is(err, spawned) {
			t.Errorf("%s with the token of %s: %v", command, agent, err)
		}
	}

	// Stopped, it is the user's word that the grant is done with.
	t.Setenv(config.EnvGrantToken, "")
	stop := func() error {
		cmd := newRootCmd()
		cmd.SetOut(io.Discard)
		cmd.SetErr(io.Discard)
		cmd.SetArgs([]string{"proxy", "stop"})
		return cmd.ExecuteContext(t.Context())
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	if _, err := runCLI(t, chain, "proxy", "start"); !errors.Is(err, spawned) {
		t.Errorf("start after a stop: %v", err)
	}
	// One that paid from the wallet holds nothing up.
	died("")
	if _, err := runCLI(t, chain, "proxy", "restart"); !errors.Is(err, spawned) {
		t.Errorf("restart of a wallet's daemon: %v", err)
	}

	// With a service installed the stop is the service's, and is that word too.
	if !service.Supported() {
		return
	}
	t.Setenv("PATH", t.TempDir()) // no service manager can be run, so this machine's own is safe
	unit, err := service.UnitPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(os.MkdirAll(filepath.Dir(unit), 0o700), os.WriteFile(unit, nil, 0o600)); err != nil {
		t.Fatal(err)
	}
	died("42")
	if target := resolveTarget(); target.kind != targetService || target.leavesGrant() == nil {
		t.Fatalf("target %+v; want the service, refused for the grant", target)
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	if err := resolveTarget().leavesGrant(); err != nil {
		t.Errorf("after the stop: %v", err)
	}
}

// deadPID is the pid of a process that has ended.
func deadPID(t *testing.T) int {
	t.Helper()
	dead := exec.Command("true")
	if err := dead.Run(); err != nil {
		t.Fatal(err)
	}
	return dead.Process.Pid
}

// A file wallet that is the fee payer has to be unlocked where there is a
// terminal, since a daemon has none.
func TestStart_UnlocksAFeePayersWallet(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a unix child process as the stand-in daemon")
	}
	isolateWalletState(t)
	generateWallet(t)
	meta, err := wallet.DefaultMetadata()
	if err != nil {
		t.Fatal(err)
	}
	_, chain := newFakeEscrowApp(t)
	setGrantToken(t, fakeEscrowNetwork, "42")
	t.Setenv("PROXY_ZS_FEE_PAYER_ADDR", meta.Address)
	// Unset, since an empty one is tried as a passphrase. t.Setenv, which
	// isolateWalletState called, restores it.
	if err := os.Unsetenv("ZEROSIGNAL_KEYSTORE_PASSPHRASE"); err != nil {
		t.Fatal(err)
	}
	const locked = "the encrypted-file wallet needs a passphrase but stdin isn't a terminal"
	if _, err := runCLI(t, chain, "proxy", "start"); err == nil || !strings.Contains(err.Error(), locked) {
		t.Errorf("start: %v", err)
	}
	stopped := standInDaemon(t, daemon.Record{GrantID: "42"})
	if _, err := runCLI(t, chain, "proxy", "restart"); err == nil || !strings.Contains(err.Error(), locked) || !strings.Contains(err.Error(), "still running") || stopped() {
		t.Errorf("restart: %v, stopped %t", err, stopped())
	}
}

// No command takes a token, and cobra or the SDK would quote it.
func TestExecute_RefusesATokenOnTheCommandLine(t *testing.T) {
	isolateWalletState(t)
	tok, err := zs.NewGrantToken(zs.Testnet(), "42")
	if err != nil {
		t.Fatal(err)
	}
	token := tok.Encode()
	secret := token[len(token)-43:]
	for _, args := range [][]string{
		{token},
		{"doctor", "--network=" + token},
		{"grant", "show", token},
		{"grant", "key", "revoke", "42", token},
		{"grant", "key", "revoke", "42", token[:len(token)-1]},
		{"tickets", `"` + token + `"`},
	} {
		var out bytes.Buffer
		err := execute(args, &out)
		if err == nil || !strings.Contains(err.Error(), "that is a whole grant token") || strings.Contains(err.Error()+out.String(), secret[:20]) || !strings.Contains(out.String(), "Error: ") {
			t.Errorf("%s: refused without the reason, or with the secret in it", strings.Join(args[:len(args)-1], " "))
		}
		// An owner with only the token can still find the key to revoke.
		if whole := args[len(args)-1] == token; whole != strings.Contains(out.String(), "its agent key is "+tok.Address()+", on spending grant 42") {
			t.Errorf("%s: names the key: %t", strings.Join(args[:len(args)-1], " "), !whole)
		}
	}
}

// What the wallet's descriptor says decides whether the fee payer may be its.
func TestFeePayerInWallet(t *testing.T) {
	isolateWalletState(t)
	setGrantToken(t, zs.SolanaDevnet(), zsescrow.ProgramID.String())
	t.Setenv("PROXY_ZS_FEE_PAYER_ADDR", zsescrow.ProgramID.String()) // no key here is its
	cfg, err := (&proxyFlags{configPath: filepath.Join(t.TempDir(), "none.yaml")}).resolveConfig()
	if err != nil {
		t.Fatal(err)
	}
	if needsWallet(t.Context(), cfg) {
		t.Error("needs a wallet where there is none")
	}
	generateWallet(t)
	if needsWallet(t.Context(), cfg) {
		t.Error("needs a wallet that names another address")
	}
	dir, err := paths.StateDir()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "wallet.json")
	meta, err := wallet.DefaultMetadata()
	if err != nil {
		t.Fatal(err)
	}
	descriptor, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	unnamed := bytes.Replace(descriptor, []byte(meta.SolanaAddress), nil, 1)
	for name, content := range map[string][]byte{"doesn't name its Solana address": unnamed, "can't be read": []byte("{")} {
		if err := os.WriteFile(path, content, 0o600); err != nil {
			t.Fatal(err)
		}
		if m, err := wallet.DefaultMetadata(); err == nil && m.SolanaAddress != "" {
			t.Fatalf("a descriptor that %s still names %s", name, m.SolanaAddress)
		}
		if !needsWallet(t.Context(), cfg) {
			t.Errorf("a descriptor that %s: the wallet isn't opened to find out", name)
		}
	}
}

// The record is all that says a daemon is on a grant once its shell is gone.
func TestStart_RecordsTheGrant(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a unix child process as the stand-in daemon")
	}
	isolateWalletState(t)
	_, chain := newFakeEscrowApp(t)
	setGrantToken(t, fakeEscrowNetwork, "42")
	healthy := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer healthy.Close()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(chain), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PROXY_SERVER_LISTEN", healthy.Listener.Addr().String())
	t.Setenv(envShutdownToken, "")
	real := spawnDaemon
	t.Cleanup(func() { spawnDaemon = real })
	spawnDaemon = func(string, []string, string) (int, error) {
		standInDaemon(t, daemon.Record{})
		rec, _, err := daemon.Running()
		return rec.PID, err
	}
	cmd, _ := bootstrapCmd()
	cmd.SetContext(t.Context())
	if err := (&proxyFlags{configPath: path}).daemonize(cmd); err != nil {
		t.Fatal(err)
	}
	if rec, ok, err := daemon.Read(); err != nil || !ok || rec.ExePath == "" || rec.GrantID != "42" {
		t.Errorf("recorded %+v, %v; want the start's own record, on grant 42", rec, err)
	}
}

// An OS service has none of this shell's environment, so with a token set here
// it would pay from the wallet.
func TestServiceCommands_RefuseWithAGrantToken(t *testing.T) {
	if runtime.GOOS == "windows" || !service.Supported() {
		t.Skip("on Windows a regression here would reach the real SCM")
	}
	isolateWalletState(t)
	generateWallet(t)
	// No service manager can be run, so a regression can't touch this machine's.
	t.Setenv("PATH", t.TempDir())
	setGrantToken(t, zs.Testnet(), "42")
	refused := func(name string, err error) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), "an OS service doesn't get it") {
			t.Errorf("%s: %v", name, err)
		}
	}
	cmd, _ := bootstrapCmd()
	cmd.SetContext(t.Context())
	refused("proxy start", startInstalledService(cmd))
	refused("proxy restart", serviceRestart(cmd))
	refused("install-service", runInstallService(cmd, &proxyFlags{}, false, "", false))
	unit, err := service.UnitPath()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(unit); err == nil {
		t.Error("the refused install wrote the unit")
	}
	// Rendering one is how a user adds the token to it.
	if err := runInstallService(cmd, &proxyFlags{}, true, "", false); err != nil {
		t.Errorf("install-service --print: %v", err)
	}
}

// Installing the service stops a daemon first, so it mustn't take one off its
// grant either. A file wallet's service is left for the user to enable, and
// would take the port once the daemon ends.
func TestInstallService_KeepsADaemonOnItsGrant(t *testing.T) {
	if runtime.GOOS == "windows" || !service.Supported() {
		t.Skip("uses a unix child process as the stand-in daemon")
	}
	isolateWalletState(t)
	generateWallet(t)
	stopped := standInDaemon(t, daemon.Record{Network: "testnet", GrantID: "42"})
	crashed := deadPID(t)
	t.Setenv("PATH", t.TempDir()) // as in the test above
	refused := func(wallet, was string) {
		t.Helper()
		cmd, _ := bootstrapCmd()
		cmd.SetContext(t.Context())
		err := runInstallService(cmd, &proxyFlags{}, false, "", false)
		if err == nil || !strings.Contains(err.Error(), was+" from spending grant 42") || !strings.Contains(err.Error(), "don't install the service") || stopped() {
			t.Errorf("a %s wallet: %v, stopped %t; want the refusal with the daemon serving", wallet, err, stopped())
		}
	}
	refused("file", "the running proxy pays")

	// A wallet in the keychain, by its descriptor alone, which is all this reads.
	dir, err := paths.StateDir()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "wallet.json")
	meta, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	meta = bytes.Replace(meta, []byte(`"`+sdkwallet.BackendFile+`"`), []byte(`"`+sdkwallet.BackendOS+`"`), 1)
	if err := os.WriteFile(path, meta, 0o600); err != nil {
		t.Fatal(err)
	}
	if wallet.UsesFileBackend() {
		t.Fatal("the wallet still reads as a file wallet, so the test would prove nothing")
	}
	refused("keychain", "the running proxy pays")

	// Nor does it take the place of one that crashed.
	if err := daemon.Write(daemon.Record{PID: crashed, GrantID: "42"}); err != nil {
		t.Fatal(err)
	}
	refused("keychain", "the last proxy here paid")
}
