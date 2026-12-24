/*
 * Copyright (c) 2026. TxnLab Inc.
 */

package cli

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/algorand/go-algorand-sdk/v2/client/v2/common/models"
	"github.com/algorand/go-algorand-sdk/v2/crypto"
	"github.com/algorand/go-algorand-sdk/v2/encoding/msgpack"
	"github.com/algorand/go-algorand-sdk/v2/types"
	"github.com/spf13/cobra"

	protoalgod "github.com/TxnLab/zerosignal/go/algod"
	"github.com/TxnLab/zerosignal/go/escrow"
	"github.com/TxnLab/zerosignal/go/solana"
	"github.com/TxnLab/zerosignal/go/solana/zsescrow"
	"github.com/TxnLab/zerosignal/go/zs"

	"github.com/TxnLab/zs-proxy/internal/app"
	"github.com/TxnLab/zs-proxy/internal/config"
	"github.com/TxnLab/zs-proxy/internal/wallet"
)

// The commands an agent key on a spending grant runs, from the command line to
// what they send, against a chain that charges for a simulate and a transaction
// as the real ones do.

// runCLI runs args as the command line would, on config, for its stdout.
func runCLI(t *testing.T, config string, args ...string) (string, error) {
	t.Helper()
	out, _, err := execCLI(t, config, args...)
	return out, err
}

func execCLI(t *testing.T, config string, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	root := newRootCmd()
	root.SetOut(&out)
	root.SetErr(&errOut)
	root.SetArgs(append(args, "--config", path))
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	err = root.ExecuteContext(ctx)
	return out.String(), errOut.String(), err
}

func wantOutput(t *testing.T, got string, want, absent []string) {
	t.Helper()
	for _, s := range want {
		if !strings.Contains(got, s) {
			t.Errorf("output lacks %q:\n%s", s, got)
		}
	}
	for _, s := range absent {
		if strings.Contains(got, s) {
			t.Errorf("output has %q:\n%s", s, got)
		}
	}
}

const testEscrowApp = 77

// fakeEscrowApp is an algod holding one escrow app.
type fakeEscrowApp struct {
	mu       sync.Mutex
	balances map[string]uint64 // µALGO; an address not listed holds none
	usdc     map[string]uint64 // an address not listed isn't opted in
	boxes    map[string][]byte
	program  []byte
	// nextGrant is the app's grant counter, 0 before its first grant.
	nextGrant uint64
	// unconfirmed leaves each transaction in the pool, while rounds pass.
	unconfirmed bool
	round       uint64
	// poolTickets is payerDeposit's open-ticket counter, for any payer.
	poolTickets uint64
	sent        []types.Transaction
	// onSend runs as each group lands, before its answer.
	onSend func()
	// refuse is what evaluating a group fails with, "" to land it.
	refuse func() string
	// boxStatus is what a gateway in front answers each box read with, 0 to let
	// it through.
	boxStatus int
	// onRead runs after each box read.
	onRead func()
}

func newFakeEscrowApp(t *testing.T) (*fakeEscrowApp, string) {
	t.Helper()
	m, err := escrow.MethodByName("mbrForTicket")
	if err != nil {
		t.Fatal(err)
	}
	a := &fakeEscrowApp{
		balances: map[string]uint64{crypto.GetApplicationAddress(testEscrowApp).String(): 1_000_000},
		boxes:    map[string][]byte{},
		program:  grantProgram(t),
	}
	dep, err := escrow.MethodByName("payerDeposit")
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(a.handler(m.GetSelector(), dep.GetSelector()))
	t.Cleanup(srv.Close)
	return a, fmt.Sprintf("algod:\n  endpoint: %s\nzs:\n  escrow_app_id: %d\n", srv.URL, testEscrowApp)
}

func (a *fakeEscrowApp) handler(mbrForTicket, payerDeposit []byte) http.HandlerFunc {
	b64 := base64.StdEncoding.EncodeToString
	reply := func(w http.ResponseWriter, v any) { _ = json.NewEncoder(w).Encode(v) }
	return func(w http.ResponseWriter, r *http.Request) {
		a.mu.Lock()
		defer a.mu.Unlock()
		switch p := r.URL.Path; {
		case strings.HasSuffix(p, "/v2/transactions/params"):
			reply(w, models.TransactionParametersResponse{MinFee: 1000, LastRound: 100, GenesisId: "dev-v1", GenesisHash: make([]byte, 32)})
		case strings.HasSuffix(p, "/v2/transactions/simulate"):
			body, _ := io.ReadAll(r.Body)
			var req models.SimulateRequest
			if err := msgpack.Decode(body, &req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			txn := req.TxnGroups[0].Txns[0].Txn
			group := models.SimulateTransactionGroupResult{TxnResults: []models.SimulateTransactionResult{{}}}
			ret := []byte{0x15, 0x1f, 0x7c, 0x75}
			switch sel := txn.ApplicationArgs[0]; {
			case a.balances[txn.Sender.String()] < uint64(txn.Fee):
				group.FailureMessage = "overspend (account " + txn.Sender.String() + ")"
			case bytes.Equal(sel, mbrForTicket):
				group.TxnResults[0].TxnResult.Logs = [][]byte{binary.BigEndian.AppendUint64(ret, 115_300)}
			case bytes.Equal(sel, payerDeposit):
				ret = binary.BigEndian.AppendUint64(ret, 1_200_000)
				group.TxnResults[0].TxnResult.Logs = [][]byte{binary.BigEndian.AppendUint64(ret, a.poolTickets)}
			default:
				group.FailureMessage = "logic eval error: err opcode executed"
			}
			reply(w, models.SimulateResponse{Version: 2, LastRound: 100, TxnGroups: []models.SimulateTransactionGroupResult{group}})
		case r.Method == http.MethodPost && strings.HasSuffix(p, "/v2/transactions"):
			body, _ := io.ReadAll(r.Body)
			dec := msgpack.NewDecoder(bytes.NewReader(body))
			var group []types.Transaction
			for {
				var stx types.SignedTxn
				if dec.Decode(&stx) != nil {
					break
				}
				group = append(group, stx.Txn)
			}
			if a.refuse != nil {
				if why := a.refuse(); why != "" {
					w.WriteHeader(http.StatusBadRequest)
					reply(w, map[string]string{"message": fmt.Sprintf("TransactionPool.Remember: transaction %s: %s", crypto.GetTxID(group[0]), why)})
					return
				}
			}
			a.sent = append(a.sent, group...)
			if a.onSend != nil {
				a.onSend()
			}
			reply(w, map[string]string{"txId": "TX"})
		case strings.Contains(p, "/v2/transactions/pending/"):
			var info models.PendingTransactionInfoResponse
			if !a.unconfirmed {
				info.ConfirmedRound = 101
			}
			_, _ = w.Write(msgpack.Encode(info))
		case strings.Contains(p, "/v2/status"):
			a.round++
			reply(w, map[string]uint64{"last-round": 101 + a.round})
		case strings.Contains(p, "/v2/accounts/"):
			addr := p[strings.LastIndex(p, "/")+1:]
			acct := models.Account{Address: addr, Amount: a.balances[addr], MinBalance: 200_000}
			if held, ok := a.usdc[addr]; ok {
				acct.Assets = []models.AssetHolding{{AssetId: 31566704, Amount: held}}
			}
			reply(w, acct)
		case strings.HasSuffix(p, "/box"):
			name, _ := base64.StdEncoding.DecodeString(strings.TrimPrefix(r.URL.Query().Get("name"), "b64:"))
			v, ok := a.boxes[string(name)]
			switch {
			case a.boxStatus != 0:
				http.Error(w, http.StatusText(a.boxStatus), a.boxStatus)
			case !ok:
				w.WriteHeader(http.StatusNotFound)
				reply(w, map[string]string{"message": "box not found"})
			default:
				reply(w, map[string]string{"name": b64(name), "value": b64(v)})
			}
			if a.onRead != nil {
				a.onRead()
			}
		case strings.HasSuffix(p, "/boxes"):
			prefix, _ := base64.StdEncoding.DecodeString(strings.TrimPrefix(r.URL.Query().Get("prefix"), "b64:"))
			out := []map[string]string{}
			for name, v := range a.boxes {
				if strings.HasPrefix(name, string(prefix)) {
					out = append(out, map[string]string{"name": b64([]byte(name)), "value": b64(v)})
				}
			}
			reply(w, map[string]any{"boxes": out})
		case strings.Contains(p, "/v2/applications/"):
			state := []models.TealKeyValue{
				{Key: b64([]byte("usdc")), Value: models.TealValue{Type: 2, Uint: 31566704}},
				{Key: b64([]byte("trea")), Value: models.TealValue{Type: 1, Bytes: b64(make([]byte, 32))}},
			}
			if a.nextGrant != 0 {
				state = append(state, models.TealKeyValue{Key: b64([]byte("ngid")), Value: models.TealValue{Type: 2, Uint: a.nextGrant}})
			}
			reply(w, models.Application{Id: testEscrowApp, Params: models.ApplicationParams{ApprovalProgram: a.program, GlobalState: state}})
		default:
			http.NotFound(w, r)
		}
	}
}

func (a *fakeEscrowApp) takeSent() []types.Transaction {
	a.mu.Lock()
	defer a.mu.Unlock()
	s := a.sent
	a.sent = nil
	return s
}

// grantProgram is an approval program that routes the grant methods, as far as
// the SDK looks.
func grantProgram(t *testing.T) []byte {
	t.Helper()
	p := []byte{0xef, 0xf8, 0x7a, 0xf1} // openFromGrant's selector
	if !escrow.ProgramHasMethod(p, escrow.OpenFromGrantSignature) {
		t.Fatal("openFromGrant's selector changed")
	}
	return p
}

func be(vs ...uint64) (b []byte) {
	for _, v := range vs {
		b = binary.BigEndian.AppendUint64(b, v)
	}
	return b
}

// putGrant lists agent on grant 42, with a free slot, open tickets and
// 0.9 USDC.
func (a *fakeEscrowApp) putGrant(agent types.Address, open uint64) {
	expires := uint64(time.Now().Add(24 * time.Hour).Unix())
	a.boxes[string(escrow.GrantBoxKey(42))] = slices.Concat(make([]byte, 32), []byte{1},
		be(900_000, (open+1)*115_300, open, 1, expires, 5_000_000, 0, 0), make([]byte, 64+32))
	a.boxes[string(escrow.GrantKeyBoxKey(42, agent))] = slices.Concat([]byte{1},
		be(expires, 100_000, 1_000_000, 0, 0, 2_000_000, 4_000, 5, open), make([]byte, 32))
}

// putTicket is payer's ticket past its deadline, paid for by grantID.
func (a *fakeEscrowApp) putTicket(id byte, payer types.Address, grantID uint64, status, pendingBy uint64) string {
	b := make([]byte, 264)
	copy(b, slices.Concat(payer[:], be(7, 3), make([]byte, 64), be(5_000, 1_000, 2_000, 100), []byte{byte(status)}, be(1_000), []byte{byte(pendingBy)}))
	binary.BigEndian.PutUint64(b[241:], grantID)
	raw := bytes.Repeat([]byte{id}, 16)
	a.boxes[string(escrow.TicketBoxKey(raw))] = b
	return base64.StdEncoding.EncodeToString(raw)
}

func TestGrantCommands_Algorand(t *testing.T) {
	isolateWalletState(t)
	a, config := newFakeEscrowApp(t)
	agent, fees := setEnvKey(t, "AGENT_MNEMONIC"), ""
	agentAddr, err := types.DecodeAddress(agent)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("PROXY_ZS_GRANT_ID", "42")
	a.putGrant(agentAddr, 2)
	refund := a.putTicket(1, agentAddr, 42, escrow.StatusOpen, escrow.PendingNone)
	lapse := a.putTicket(2, agentAddr, 42, escrow.StatusPendingSettle, escrow.PendingByOperator)

	// The agent's account holds nothing, not even the fee of a simulate.
	out, err := runCLI(t, config, "status")
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	wantOutput(t, out, []string{agent + " (agent key)", "holds 0.900000 USDC and backs 1 more", "2 of 5 ticket(s) open", "ready:    yes", "2 past its deadline", "\nspend: ", "\nper-req: "}, nil)

	out, err = runCLI(t, config, "tickets")
	if err != nil {
		t.Fatalf("tickets: %v", err)
	}
	wantOutput(t, out, []string{refund, lapse, "2 recoverable now"}, []string{"the contract counts", "close-deposit"})

	if out, err = runCLI(t, config, "wallet", "address"); err != nil || strings.TrimSpace(out) != agent {
		t.Errorf("wallet address = %q, %v; want the agent's", out, err)
	}

	_, err = runCLI(t, config, "tickets", "recover", "--all")
	if err == nil || !strings.Contains(err.Error(), "zs.fee_payer_addr") || len(a.takeSent()) != 0 {
		t.Errorf("recover with nobody to pay the fee: %v; want a refusal naming zs.fee_payer_addr, sending nothing", err)
	}

	// A fee payer no key is loaded for is refused before anything is sent.
	fees = setEnvKey(t, "FEES_MNEMONIC")
	t.Setenv("PROXY_ZS_PROXY_PAYER_ADDR", agent)
	stranger := setEnvKey(t, "GONE_MNEMONIC")
	t.Setenv("GONE_MNEMONIC", "")
	t.Setenv("PROXY_ZS_FEE_PAYER_ADDR", stranger)
	if _, err = runCLI(t, config, "tickets", "recover", "--all"); err == nil || !strings.Contains(err.Error(), "zs.fee_payer_addr: "+stranger+" is not among") || len(a.takeSent()) != 0 {
		t.Errorf("recover with a fee payer that isn't loaded: %v", err)
	}

	t.Setenv("PROXY_ZS_FEE_PAYER_ADDR", fees)
	out, err = runCLI(t, config, "tickets", "recover", "--all")
	if err != nil {
		t.Fatalf("recover: %v\n%s", err, out)
	}
	sent := a.takeSent()
	if len(sent) != 4 {
		t.Fatalf("sent %d transactions, want two calls and a fee payment beside each", len(sent))
	}
	for i, method := range []string{"refundInactive", "settleLapsed"} {
		m, merr := escrow.MethodByName(method)
		if merr != nil {
			t.Fatal(merr)
		}
		call, pay := sent[2*i], sent[2*i+1]
		if call.Type != types.ApplicationCallTx || !bytes.Equal(call.ApplicationArgs[0], m.GetSelector()) || call.Sender != agentAddr || call.Fee != 0 {
			t.Errorf("transaction %d: %s from %s, fee %d; want %s from the agent for no fee", 2*i, call.Type, call.Sender, call.Fee, method)
		}
		if pay.Sender.String() != fees || pay.Fee == 0 || pay.Amount != 0 {
			t.Errorf("transaction %d: from %s, fee %d; want the fee payer's", 2*i+1, pay.Sender, pay.Fee)
		}
		var boxes []string
		for _, b := range call.BoxReferences {
			boxes = append(boxes, string(b.Name))
		}
		for _, want := range [][]byte{escrow.GrantBoxKey(42), escrow.GrantKeyBoxKey(42, agentAddr)} {
			if !slices.Contains(boxes, string(want)) {
				t.Errorf("%s doesn't name box %q", method, want)
			}
		}
	}

	// An app with no grants is named, rather than reported as a missing grant.
	a.program = nil
	if _, err = runCLI(t, config, "status"); err == nil || !strings.Contains(err.Error(), "has no spending grants") {
		t.Errorf("status on an app with no grants: %v", err)
	}
}

// setGrantToken gives this process a new token for the grant a fake chain
// serves, as an agent's environment holds it, and returns the agent's address.
func setGrantToken(t *testing.T, n zs.Network, id string) string {
	t.Helper()
	tok, err := zs.NewGrantToken(n, id)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("ZS_GRANT_TOKEN", tok.Encode())
	return tok.Address()
}

// An agent with the token runs every command it has, on a machine whose wallet
// can't be unlocked: nothing it does is the wallet's.
func TestGrantToken_RunsTheAgent(t *testing.T) {
	isolateWalletState(t)
	generateWallet(t)
	t.Setenv("ZEROSIGNAL_KEYSTORE_PASSPHRASE", "")
	a, config := newFakeEscrowApp(t)
	agent := setGrantToken(t, zs.Network{Algod: protoalgod.Config{Endpoint: "http://127.0.0.1:1"}, EscrowAppID: testEscrowApp}, "42")
	agentAddr, err := types.DecodeAddress(agent)
	if err != nil {
		t.Fatal(err)
	}
	a.putGrant(agentAddr, 1)
	a.putTicket(1, agentAddr, 42, escrow.StatusOpen, escrow.PendingNone)

	out, err := runCLI(t, config, "status")
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	wantOutput(t, out, []string{agent + " (agent key)", "ready:    yes"}, nil)
	if out, err = runCLI(t, config, "wallet", "address"); err != nil || strings.TrimSpace(out) != agent {
		t.Errorf("wallet address = %q, %v; want the agent's", out, err)
	}
	if _, err = runCLI(t, config, "tickets", "recover", "--all"); err == nil || !strings.Contains(err.Error(), "zs.fee_payer_addr") {
		t.Errorf("recover: %v; want its key loaded and the fee refused", err)
	}

	var diagnosed string
	stubDiagnose(t, func(_ context.Context, _ zs.Config, addr string) (zs.DoctorReport, error) {
		diagnosed = addr
		return zs.DoctorReport{}, nil
	})
	if out, err = runCLI(t, config, "doctor"); err != nil || diagnosed != agent {
		t.Errorf("doctor on %q: %v", diagnosed, err)
	}
	wantOutput(t, out, []string{"✔ agent key loads"}, []string{"wallet", "✘ agent"})

	// The background start asks for no passphrase, which its stdin here couldn't
	// give, and leaves the child the token.
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := &cobra.Command{}
	cmd.SetContext(t.Context())
	cmd.SetErr(io.Discard)
	stop := errors.New("stopped before the child")
	real := spawnDaemon
	t.Cleanup(func() { spawnDaemon = real })
	var argv []string
	spawnDaemon = func(_ string, args []string, _ string) (int, error) {
		argv = args
		return 0, stop
	}
	t.Setenv(envShutdownToken, "")
	if err := (&proxyFlags{configPath: path}).daemonize(cmd); !errors.Is(err, stop) {
		t.Errorf("start: %v; want to get as far as the child", err)
	}
	// The child inherits this environment, and its command line is public.
	if os.Getenv("ZS_GRANT_TOKEN") == "" || strings.Contains(strings.Join(argv, " "), "zsg1") {
		t.Errorf("the child has no token, or shows it: %v", argv)
	}

	// Its owner's commands are for the wallet, and say how to reach it.
	if _, err = runCLI(t, config, "fund"); err == nil || !strings.Contains(err.Error(), "ZS_GRANT_TOKEN is set") || !strings.Contains(err.Error(), "set ZS_GRANT_TOKEN to an empty value") {
		t.Errorf("fund: %v", err)
	}
}

// A fee payer beside the token is another loaded key, from the environment or
// the wallet, and the token's still pays from the grant.
func TestGrantToken_WithAFeePayer(t *testing.T) {
	isolateWalletState(t)
	generateWallet(t)
	meta, err := wallet.DefaultMetadata()
	if err != nil {
		t.Fatal(err)
	}
	solanaGrant := zsescrow.ProgramID.String()
	for _, tc := range []struct {
		name  string
		n     zs.Network
		grant string
		fees  string
	}{
		{"the wallet's", zs.Testnet(), "42", meta.Address},
		{"the environment's", zs.Testnet(), "42", setEnvKey(t, "FEES_MNEMONIC")},
		{"the wallet's on Solana", zs.SolanaDevnet(), solanaGrant, meta.SolanaAddress},
	} {
		agent := setGrantToken(t, tc.n, tc.grant)
		t.Setenv("PROXY_ZS_FEE_PAYER_ADDR", tc.fees)
		cfg, err := (&proxyFlags{configPath: filepath.Join(t.TempDir(), "none.yaml")}).resolveConfig()
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		keys, err := payerKeyOptions(t.Context(), cfg)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if got, err := choosePayer(cfg, keys); err != nil || got != agent {
			t.Errorf("%s: pays as %q, %v; want the token's %q", tc.name, got, err, agent)
		}
		if err := app.CheckFeePayer(cfg, keys); err != nil {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
}

// The token's network is used when nothing else names one, and never
// overridden by one that does.
func TestResolveConfig_GrantToken(t *testing.T) {
	isolateWalletState(t)
	resolve := func(network string) (*config.Config, error) {
		return (&proxyFlags{configPath: filepath.Join(t.TempDir(), "none.yaml"), network: network}).resolveConfig()
	}
	setGrantToken(t, zs.Testnet(), "42")
	for _, flag := range []string{"", "testnet"} {
		if cfg, err := resolve(flag); err != nil || cfg.Algod.Network != "testnet" || cfg.Zs.EscrowAppID != 765860477 || cfg.Zs.GrantID != "42" {
			t.Errorf("--network %q: %v", flag, err)
		}
	}
	for _, flag := range []string{"mainnet", "solana-devnet"} {
		if _, err := resolve(flag); err == nil || !strings.Contains(err.Error(), "ZS_GRANT_TOKEN doesn't match") {
			t.Errorf("--network %s with a testnet token: %v", flag, err)
		}
	}
	// A localnet has no escrow of its own to stamp, so the token's is used.
	setGrantToken(t, zs.Network{Algod: protoalgod.Config{Network: "localnet"}, EscrowAppID: 1006}, "7")
	if cfg, err := resolve("localnet"); err != nil || cfg.Zs.EscrowAppID != 1006 {
		t.Errorf("--network localnet: %v", err)
	}
	setGrantToken(t, zs.SolanaDevnet(), zsescrow.ProgramID.String())
	if cfg, err := resolve(""); err != nil || cfg.NetworkName() != "solana-devnet" || cfg.Zs.EscrowAppID != 0 {
		t.Errorf("a Solana token: %v", err)
	}
}

// Startup says what the grant lacks, and comes up anyway. The fee payer no key is
// loaded for is what ends this run, after the warning and before a server.
func TestStart_WarnsOfAGrantThatWontPay(t *testing.T) {
	isolateWalletState(t)
	a, config := newFakeEscrowApp(t)
	agent := setEnvKey(t, "AGENT_MNEMONIC")
	agentAddr, err := types.DecodeAddress(agent)
	if err != nil {
		t.Fatal(err)
	}
	stranger := setEnvKey(t, "GONE_MNEMONIC")
	t.Setenv("GONE_MNEMONIC", "")
	t.Setenv("PROXY_ZS_GRANT_ID", "42")
	t.Setenv("PROXY_ZS_FEE_PAYER_ADDR", stranger)
	start := func() string {
		_, stderr, err := execCLI(t, config, "proxy", "start", "--foreground")
		if err == nil || !strings.Contains(err.Error(), "zs.fee_payer_addr: "+stranger) {
			t.Fatalf("start: %v, want the fee payer's refusal", err)
		}
		return stderr
	}
	wantOutput(t, start(), []string{"⚠ spending grant 42 won't pay for agent key " + agent, "grant_not_found"}, nil)
	a.putGrant(agentAddr, 0)
	wantOutput(t, start(), nil, []string{"⚠"})

	// A wallet on the same machine isn't what pays, so it can stay empty.
	generateWallet(t)
	t.Setenv("PROXY_ZS_PROXY_PAYER_ADDR", agent)
	wantOutput(t, start(), nil, []string{"⚠", "not funded"})
}

// The background start says it on the terminal, which its child doesn't have.
func TestDaemonize_WarnsOfAGrantThatWontPay(t *testing.T) {
	isolateWalletState(t)
	_, config := newFakeEscrowApp(t)
	agent := setEnvKey(t, "AGENT_MNEMONIC")
	t.Setenv("PROXY_ZS_GRANT_ID", "42")
	t.Setenv(envShutdownToken, "")
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetContext(t.Context())
	cmd.SetErr(&stderr)
	stop := errors.New("stopped before the child")
	real := spawnDaemon
	t.Cleanup(func() { spawnDaemon = real })
	spawnDaemon = func(string, []string, string) (int, error) { return 0, stop }
	if err := (&proxyFlags{configPath: path}).daemonize(cmd); !errors.Is(err, stop) {
		t.Fatalf("%v; want to get as far as the child", err)
	}
	wantOutput(t, stderr.String(), []string{"⚠ spending grant 42 won't pay for agent key " + agent}, nil)
}

// An algod that never answers holds startup for the timeout, not for the
// transport's minutes of retries.
func TestWarnIfGrantRefuses_GivesUp(t *testing.T) {
	isolateWalletState(t)
	setEnvKey(t, "AGENT_MNEMONIC")
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	t.Cleanup(srv.Close)
	prev := grantWarnTimeout
	grantWarnTimeout = 50 * time.Millisecond
	t.Cleanup(func() { grantWarnTimeout = prev })

	cfg := grantConfig("algorand")
	cfg.Algod.ResolvedEndpoint, cfg.Zs.EscrowAppID = srv.URL, testEscrowApp
	keys, err := payerKeyOptions(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	began := time.Now()
	warnIfGrantRefuses(t.Context(), &out, cfg, keys)
	if took := time.Since(began); took > 5*time.Second || out.Len() != 0 {
		t.Errorf("took %v and printed %q; want to give up quietly", took, out.String())
	}
}

// The doctor refuses the keys `proxy start` would, and still has the chain
// judge the address the config names.
func TestDoctor_ChecksTheKeysOfAGrant(t *testing.T) {
	isolateWalletState(t)
	var diagnosed string
	stubDiagnose(t, func(_ context.Context, _ zs.Config, addr string) (zs.DoctorReport, error) {
		diagnosed = addr
		return zs.DoctorReport{}, nil
	})
	const config = "algod:\n  network: testnet\nserver:\n  listen: 127.0.0.1:0\n"
	t.Setenv("PROXY_ZS_GRANT_ID", "42")
	agent := setEnvKey(t, "AGENT_MNEMONIC")
	stranger := setEnvKey(t, "GONE_MNEMONIC")
	t.Setenv("GONE_MNEMONIC", "")
	for _, tc := range []struct {
		name, payer, feePayer string
		want, absent          []string
		diagnosed             string
	}{
		{"the lone key", "", "", []string{"✔ agent key loads"}, []string{"fee payer key"}, agent},
		{"a payer that isn't loaded", stranger, "", []string{"✘ agent key loads — "}, nil, stranger},
		{"a fee payer that isn't loaded", "", stranger, []string{"✔ agent key loads", "✘ fee payer key loads — zs.fee_payer_addr: " + stranger}, nil, agent},
	} {
		diagnosed = ""
		t.Setenv("PROXY_ZS_PROXY_PAYER_ADDR", tc.payer)
		t.Setenv("PROXY_ZS_FEE_PAYER_ADDR", tc.feePayer)
		out, err := runCLI(t, config, "doctor")
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		wantOutput(t, out, tc.want, append(tc.absent, "wallet present"))
		if diagnosed != tc.diagnosed {
			t.Errorf("%s: diagnosed %q, want %q", tc.name, diagnosed, tc.diagnosed)
		}
	}

	fees := setEnvKey(t, "FEES_MNEMONIC")
	t.Setenv("PROXY_ZS_PROXY_PAYER_ADDR", agent)
	t.Setenv("PROXY_ZS_FEE_PAYER_ADDR", fees)
	out, err := runCLI(t, config, "doctor")
	if err != nil {
		t.Fatal(err)
	}
	wantOutput(t, out, []string{"✔ agent key loads", "✔ fee payer key loads"}, nil)

	// A key that can't be read leaves the grant to judge for the address.
	diagnosed = ""
	phrase := os.Getenv("AGENT_MNEMONIC")
	t.Setenv("AGENT_MNEMONIC", "not a phrase")
	if out, err = runCLI(t, config, "doctor"); err != nil {
		t.Fatal(err)
	}
	wantOutput(t, out, []string{"✘ agent key loads — "}, nil)
	if diagnosed != agent {
		t.Errorf("diagnosed %q with a key that doesn't load, want %q", diagnosed, agent)
	}
	t.Setenv("AGENT_MNEMONIC", phrase)

	// Two keys and no choice between them leaves nothing to diagnose.
	diagnosed = ""
	t.Setenv("PROXY_ZS_PROXY_PAYER_ADDR", "")
	if out, err = runCLI(t, config, "doctor"); err != nil {
		t.Fatal(err)
	}
	wantOutput(t, out, []string{"✘ agent key loads — "}, nil)
	if diagnosed != "" {
		t.Errorf("diagnosed %q with no agent key chosen", diagnosed)
	}

	// Without a grant an environment key is no wallet.
	t.Setenv("PROXY_ZS_GRANT_ID", "")
	t.Setenv("PROXY_ZS_FEE_PAYER_ADDR", "")
	if out, err = runCLI(t, config, "doctor"); err != nil {
		t.Fatal(err)
	}
	wantOutput(t, out, []string{"✘ wallet present"}, []string{"agent key"})
}

// A wallet that is or was an agent key too: only its own tickets hold its pool
// open, and each frozen one is said to be split with whoever paid for it.
func TestWalletCommands_TicketsAGrantPaidFor(t *testing.T) {
	isolateWalletState(t)
	generateWallet(t)
	meta, err := wallet.DefaultMetadata()
	if err != nil {
		t.Fatal(err)
	}
	addr, err := types.DecodeAddress(meta.Address)
	if err != nil {
		t.Fatal(err)
	}
	a, config := newFakeEscrowApp(t)
	a.balances[meta.Address] = 5_000_000
	granted := a.putTicket(1, addr, 42, escrow.StatusFrozen, escrow.PendingNone)

	out, err := runCLI(t, config, "tickets")
	if err != nil {
		t.Fatalf("tickets: %v", err)
	}
	wantOutput(t, out, []string{granted, "1 frozen", "the operator and the spending grant"}, []string{"the contract counts", "close-deposit"})
	if out, err = runCLI(t, config, "close-deposit"); err != nil || len(a.takeSent()) != 1 {
		t.Errorf("close-deposit past a grant's frozen ticket: %v\n%s", err, out)
	}

	own := a.putTicket(2, addr, 0, escrow.StatusFrozen, escrow.PendingNone)
	a.poolTickets = 1
	if out, err = runCLI(t, config, "tickets"); err != nil {
		t.Fatalf("tickets: %v", err)
	}
	wantOutput(t, out, []string{granted, own, "the operator and the spending grant", "the operator and this wallet", "close-deposit"}, []string{"the contract counts", "2 frozen"})
	if _, err = runCLI(t, config, "close-deposit"); err == nil || !strings.Contains(err.Error(), "1 ticket(s) still open") || !strings.Contains(err.Error(), own) ||
		strings.Contains(err.Error(), granted) || len(a.takeSent()) != 0 {
		t.Errorf("close-deposit with its own ticket frozen: %v; want a refusal naming it alone", err)
	}

	// The counter check holds for the wallet's own tickets, on a grant as off it.
	a.poolTickets = 3
	for _, id := range []string{"", "42"} {
		t.Setenv("PROXY_ZS_GRANT_ID", id)
		if out, err = runCLI(t, config, "tickets"); err != nil {
			t.Fatalf("tickets: %v", err)
		}
		wantOutput(t, out, []string{"counts 3 open ticket(s) for this wallet, 1 of its own listed"}, nil)
	}
}

// fakeSolanaRPC is a cluster holding the program's accounts.
type fakeSolanaRPC struct {
	mu       sync.Mutex
	d        zsescrow.Deployment
	accounts map[solana.PublicKey]solanaAccount
	sent     []*solana.Transaction
	// refuse is the data of a failed preflight, "" to land what is sent.
	refuse string
	// txErr is what each transaction then fails with, nil for one that works.
	txErr json.RawMessage
	// unseen reports no status for one, past the height it could land at.
	unseen bool
}

type solanaAccount struct {
	owner    solana.PublicKey
	lamports uint64
	data     []byte
}

func solanaRent(size int) uint64 { return uint64(128+size) * 6_960 }

// put encodes record as the program's account of its type. binary writes the
// fields in the struct's order, which decode then has to read back.
func put[T any](t *testing.T, c *fakeSolanaRPC, key solana.PublicKey, extra uint64, record *T, decode func([]byte) (*T, error)) {
	t.Helper()
	disc := sha256.Sum256([]byte("account:" + reflect.TypeFor[T]().Name()))
	data, err := binary.Append(disc[:8:8], binary.LittleEndian, record)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := decode(data); err != nil || !reflect.DeepEqual(got, record) {
		t.Fatalf("%T doesn't read back: %v", record, err)
	}
	c.accounts[key] = solanaAccount{c.d.Program, solanaRent(len(data)) + extra, data}
}

func newFakeSolanaRPC(t *testing.T) (*fakeSolanaRPC, string) {
	t.Helper()
	c := &fakeSolanaRPC{d: zsescrow.Deployment{Program: zsescrow.ProgramID, Mint: solana.PublicKey{9}}, accounts: map[solana.PublicKey]solanaAccount{}}
	put(t, c, c.d.Config(), 0, &zsescrow.Config{Version: zsescrow.AccountVersion, USDCDecimals: 6, USDCMint: c.d.Mint, Treasury: solana.PublicKey{8}}, zsescrow.DecodeConfig)
	node := make([]byte, zsescrow.NodeSize)
	disc := sha256.Sum256([]byte("account:Node"))
	copy(node, disc[:8])
	node[8] = zsescrow.AccountVersion
	const operatorID = 8 + 8 + 3*32 + zsescrow.BaseURLMax
	binary.LittleEndian.PutUint64(node[operatorID:], 7)
	binary.LittleEndian.PutUint64(node[operatorID+8:], 3)
	if n, err := zsescrow.DecodeNode(node); err != nil || n.OperatorID != 7 || n.NodeID != 3 {
		t.Fatalf("the node reads as %+v, %v", n, err)
	}
	c.accounts[c.d.Node(7, 3)] = solanaAccount{c.d.Program, solanaRent(len(node)), node}
	srv := httptest.NewServer(c)
	t.Cleanup(srv.Close)
	return c, fmt.Sprintf("solana:\n  rpc_endpoint: %s\n  program: %s\n", srv.URL, c.d.Program)
}

func (c *fakeSolanaRPC) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var req struct {
		Method string
		Params []json.RawMessage
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	param := func(i int, into any) { _ = json.Unmarshal(req.Params[i], into) }
	account := func(a solanaAccount) map[string]any {
		return map[string]any{"lamports": a.lamports, "owner": a.owner.String(), "executable": false, "rentEpoch": 0,
			"data": []string{base64.StdEncoding.EncodeToString(a.data), "base64"}}
	}
	value := func(v any) map[string]any { return map[string]any{"context": map[string]int{"slot": 5}, "value": v} }
	var result any
	var addr string
	switch req.Method {
	case "getAccountInfo":
		param(0, &addr)
		k, _ := solana.ParsePublicKey(addr)
		if a, ok := c.accounts[k]; ok {
			result = value(account(a))
		} else {
			result = value(nil)
		}
	case "getProgramAccounts":
		var cfg struct {
			Filters []struct {
				Memcmp struct {
					Offset int
					Bytes  string
				}
			}
		}
		param(1, &cfg)
		found := []any{}
		for k, a := range c.accounts {
			match := a.owner == c.d.Program
			for _, f := range cfg.Filters {
				want, _ := base64.StdEncoding.DecodeString(f.Memcmp.Bytes)
				match = match && len(a.data) >= f.Memcmp.Offset+len(want) && bytes.Equal(a.data[f.Memcmp.Offset:f.Memcmp.Offset+len(want)], want)
			}
			if match {
				found = append(found, map[string]any{"pubkey": k.String(), "account": account(a)})
			}
		}
		result = found
	case "getBalance":
		param(0, &addr)
		k, _ := solana.ParsePublicKey(addr)
		result = value(c.accounts[k].lamports)
	case "getMinimumBalanceForRentExemption":
		var size int
		param(0, &size)
		result = solanaRent(size)
	case "getLatestBlockhash":
		result = value(map[string]any{"blockhash": solana.Hash{4}.String(), "lastValidBlockHeight": 500})
	case "getBlockHeight":
		result = 1
		if c.unseen {
			result = 501
		}
	case "sendTransaction":
		if c.refuse != "" {
			_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"error":{"code":-32002,"message":"Transaction simulation failed","data":%s}}`, c.refuse)
			return
		}
		var raw string
		param(0, &raw)
		b, _ := base64.StdEncoding.DecodeString(raw)
		tx, err := solana.ParseTransaction(b)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		c.sent = append(c.sent, tx)
		result = tx.Signatures[0].String()
	case "getSignatureStatuses":
		result = value([]any{map[string]any{"slot": 5, "confirmations": nil, "err": c.txErr, "confirmationStatus": "confirmed"}})
		if c.unseen {
			result = value([]any{nil})
		}
	default:
		http.Error(w, "unexpected "+req.Method, http.StatusBadRequest)
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": 1, "result": result})
}

func (c *fakeSolanaRPC) takeSent() []*solana.Transaction {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.sent
	c.sent = nil
	return s
}

// putTicket is payer's ticket past its deadline, its rent from rentPayer.
func (c *fakeSolanaRPC) putTicket(t *testing.T, id byte, payer, rentPayer solana.PublicKey, status zsescrow.TicketStatus) string {
	t.Helper()
	tk := &zsescrow.Ticket{Version: zsescrow.AccountVersion, Status: status, MaxPrice: 5_000, Grace: 100, OpenedAt: 1_000, ExpiresAt: 2_000,
		Payer: payer, Node: c.d.Node(7, 3), NodeSigning: solana.PublicKey{7}, RentPayer: rentPayer, TicketID: [16]byte{id}}
	put(t, c, c.d.Ticket(tk.Node, tk.TicketID), 0, tk, zsescrow.DecodeTicket)
	return base64.StdEncoding.EncodeToString(tk.TicketID[:])
}

// setEnvSolanaKey puts a fresh Solana key in the environment under name, in the
// base58 form a wallet exports.
func setEnvSolanaKey(t *testing.T, name string) solana.PublicKey {
	t.Helper()
	pub, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(name, solana.Signature(key).String()) // as long as a signature
	return solana.PublicKey(pub)
}

func TestGrantCommands_Solana(t *testing.T) {
	isolateWalletState(t)
	c, config := newFakeSolanaRPC(t)
	t.Setenv("AGENT_MNEMONIC", abandonArt)
	addr, err := wallet.DeriveSolanaAddress(abandonArt)
	if err != nil {
		t.Fatal(err)
	}
	agent, err := solana.ParsePublicKey(addr)
	if err != nil {
		t.Fatal(err)
	}
	id := c.d.Grant(solana.PublicKey{5}, 1)
	t.Setenv("PROXY_ZS_GRANT_ID", id.String())
	expires := time.Now().Add(24 * time.Hour).Unix()
	put(t, c, id, 2*solanaRent(zsescrow.TicketSize), &zsescrow.Grant{Version: zsescrow.AccountVersion, Status: zsescrow.GrantActive, Owner: solana.PublicKey{5}, ID: 1,
		OpenTickets: 1, KeyCount: 1, ExpiresAt: expires, DailyLimit: 5_000_000}, zsescrow.DecodeGrant)
	put(t, c, c.d.GrantKey(id, agent), 0, &zsescrow.GrantKey{Version: zsescrow.AccountVersion, Status: zsescrow.GrantActive, Grant: id, Agent: agent,
		ExpiresAt: math.MaxInt64, MaxPerTicket: 100_000, DailyLimit: math.MaxUint64, TotalLimit: math.MaxUint64, TotalSpent: 4_000, MaxOpenTickets: 5, OpenTickets: 1}, zsescrow.DecodeGrantKey)
	usdc := make([]byte, zsescrow.TokenAccountSize)
	copy(usdc, slices.Concat(c.d.Mint[:], id[:], binary.LittleEndian.AppendUint64(nil, 900_000)))
	usdc[108] = byte(zsescrow.TokenInitialized)
	c.accounts[c.d.TokenAccount(id)] = solanaAccount{solana.TokenProgramID, solanaRent(len(usdc)), usdc}
	ticket := c.putTicket(t, 1, agent, id, zsescrow.TicketOpen)

	out, err := runCLI(t, config, "status")
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	wantOutput(t, out, []string{addr + " (agent key)", "holds 0.900000 USDC and backs 2 more", "0.004000 USDC spent, 1 of 5 ticket(s) open",
		"0.100000 USDC a ticket, any amount a day, until forever", "ready:    yes", "1 past its deadline"}, nil)
	if out, err = runCLI(t, config, "tickets"); err != nil {
		t.Fatalf("tickets: %v", err)
	}
	wantOutput(t, out, []string{ticket, "1 recoverable now"}, []string{"the program counts", "close-deposit"})

	_, err = runCLI(t, config, "tickets", "recover", "--all")
	if err == nil || len(c.takeSent()) != 0 {
		t.Errorf("recover with nobody to pay the fee: %v; want a failure, sending nothing", err)
	}

	feeKey := setEnvSolanaKey(t, "FEES_MNEMONIC")
	t.Setenv("PROXY_ZS_PROXY_PAYER_ADDR", addr)
	t.Setenv("PROXY_ZS_FEE_PAYER_ADDR", solana.PublicKey{6}.String())
	if _, err = runCLI(t, config, "tickets", "recover", "--all"); err == nil || !strings.Contains(err.Error(), "zs.fee_payer_addr: "+solana.PublicKey{6}.String()+" is not among") || len(c.takeSent()) != 0 {
		t.Errorf("recover with a fee payer that isn't loaded: %v", err)
	}
	t.Setenv("PROXY_ZS_FEE_PAYER_ADDR", feeKey.String())
	if out, err = runCLI(t, config, "tickets", "recover", "--all"); err != nil {
		t.Fatalf("recover: %v\n%s", err, out)
	}
	sent := c.takeSent()
	if len(sent) != 1 {
		t.Fatalf("sent %d transactions, want 1", len(sent))
	}
	keys := sent[0].Message.AccountKeys
	if keys[0] != feeKey || !slices.Contains(keys, id) || !slices.Contains(keys, c.d.GrantKey(id, agent)) {
		t.Errorf("the refund names %v; want the fee payer first, the grant and the agent's key", keys)
	}

	// With both keys loaded, the doctor judges the one the config names.
	var diagnosed string
	stubDiagnose(t, func(_ context.Context, _ zs.Config, addr string) (zs.DoctorReport, error) {
		diagnosed = addr
		return zs.DoctorReport{}, nil
	})
	if out, err = runCLI(t, config, "doctor"); err != nil {
		t.Fatal(err)
	}
	wantOutput(t, out, []string{"✔ agent key loads", "✔ fee payer key loads"}, nil)
	if diagnosed != addr {
		t.Errorf("diagnosed %q, want the agent %s", diagnosed, addr)
	}
}

func TestWalletCommands_TicketsAGrantPaidFor_Solana(t *testing.T) {
	isolateWalletState(t)
	generateWallet(t)
	meta, err := wallet.DefaultMetadata()
	if err != nil {
		t.Fatal(err)
	}
	payer, err := solana.ParsePublicKey(meta.SolanaAddress)
	if err != nil {
		t.Fatal(err)
	}
	c, config := newFakeSolanaRPC(t)
	pool := func(open uint64) {
		put(t, c, c.d.RentPool(payer), 0, &zsescrow.RentPool{Version: zsescrow.AccountVersion, OpenTickets: open, Payer: payer}, zsescrow.DecodeRentPool)
	}
	pool(1)
	granted := c.putTicket(t, 1, payer, solana.PublicKey{5}, zsescrow.TicketFrozen)
	own := c.putTicket(t, 2, payer, c.d.RentPool(payer), zsescrow.TicketFrozen)

	out, err := runCLI(t, config, "tickets")
	if err != nil {
		t.Fatalf("tickets: %v", err)
	}
	wantOutput(t, out, []string{granted, own, "the operator and the spending grant", "the operator and this wallet", "close-deposit"}, []string{"the program counts", "2 frozen"})
	if _, err = runCLI(t, config, "close-deposit"); err == nil || !strings.Contains(err.Error(), "1 ticket(s) still open") || !strings.Contains(err.Error(), own) ||
		strings.Contains(err.Error(), granted) || len(c.takeSent()) != 0 {
		t.Errorf("close-deposit with its own ticket frozen: %v; want a refusal naming it alone", err)
	}
	// The counter check holds for the wallet's own tickets, on a grant as off it.
	pool(3)
	for _, id := range []string{"", solana.PublicKey{5}.String()} {
		t.Setenv("PROXY_ZS_GRANT_ID", id)
		if out, err = runCLI(t, config, "tickets"); err != nil {
			t.Fatalf("tickets: %v", err)
		}
		wantOutput(t, out, []string{"counts 3 open ticket(s) for this wallet, 1 of its own listed"}, nil)
	}
}
