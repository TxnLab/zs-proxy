/*
 * Copyright (c) 2026. TxnLab Inc.
 */

package cli

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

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
		if got, err := choosePayer(cfg, keys); err != nil || got != agent {
			t.Errorf("%s: pays as %q, %v; want the token's %q", tc.name, got, err, agent)
		}
		if err := app.CheckFeePayer(cfg, keys); err != nil {
			t.Errorf("%s: %v", tc.name, err)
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
		if err := (&proxyFlags{configPath: path}).checkRestart(tc.rec); err != nil {
			t.Errorf("%s: %v", tc.name, err)
		}
	}

	// A wallet's daemon keeps its network, and needs no token.
	t.Setenv(config.EnvGrantToken, "")
	f := &proxyFlags{configPath: path}
	if err := f.checkRestart(daemon.Record{Network: "testnet"}); err != nil || f.network != "testnet" {
		t.Errorf("a wallet's restart: %v, on %q", err, f.network)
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
// grant either.
func TestInstallService_KeepsADaemonOnItsGrant(t *testing.T) {
	if runtime.GOOS == "windows" || !service.Supported() {
		t.Skip("uses a unix child process as the stand-in daemon")
	}
	isolateWalletState(t)
	generateWallet(t)
	// A wallet in the keychain, by its descriptor alone, which is all this reads:
	// a file wallet's install leaves the daemon alone.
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
	stopped := standInDaemon(t, daemon.Record{Network: "testnet", GrantID: "42"})
	t.Setenv("PATH", t.TempDir()) // as in the test above
	cmd, _ := bootstrapCmd()
	cmd.SetContext(t.Context())
	if err := runInstallService(cmd, &proxyFlags{}, false, "", false); err == nil || !strings.Contains(err.Error(), "pays from spending grant 42") || stopped() {
		t.Errorf("%v, stopped %t; want the refusal with the daemon serving", err, stopped())
	}
}
