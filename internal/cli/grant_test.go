/*
 * Copyright (c) 2026. TxnLab Inc.
 */

package cli

import (
	"bytes"
	"io"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/algorand/go-algorand-sdk/v2/crypto"
	"github.com/algorand/go-algorand-sdk/v2/mnemonic"

	"github.com/TxnLab/zerosignal/go/escrow"
	"github.com/TxnLab/zerosignal/go/grant"
	"github.com/TxnLab/zerosignal/go/solana"
	"github.com/TxnLab/zerosignal/go/solana/zsescrow"
	"github.com/TxnLab/zerosignal/go/zs"

	"github.com/TxnLab/zs-proxy/internal/config"
	"github.com/TxnLab/zs-proxy/internal/wallet"
)

func grantConfig(t *testing.T, rail string) *config.Config {
	t.Helper()
	n, id := zs.Testnet(), "42"
	if rail == "solana" {
		n, id = zs.SolanaDevnet(), zsescrow.ProgramID.String()
	}
	tok, err := zs.NewGrantToken(n, id)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{}
	cfg.Zs.GrantToken = tok
	if err := cfg.UseGrantToken(); err != nil {
		t.Fatal(err)
	}
	return cfg
}

// setEnvKey puts a fresh Algorand account in the environment under name.
func setEnvKey(t *testing.T, name string) string {
	t.Helper()
	acct := crypto.GenerateAccount()
	m, err := mnemonic.FromPrivateKey(acct.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(name, m)
	return acct.Address.String()
}

// On a grant the payer is the token's key, whatever else is loaded, so only
// there does a machine with no wallet have one to report on.
func TestPayerAddr(t *testing.T) {
	isolateWalletState(t)
	setEnvKey(t, "OTHER_MNEMONIC")
	onAGrant := func() {
		t.Helper()
		for _, rail := range []string{"algorand", "solana"} {
			cfg := grantConfig(t, rail)
			if got, err := payerAddr(cfg); err != nil || got != cfg.Zs.GrantToken.Address() {
				t.Errorf("on a grant on %s = %q, %v; want the token's", rail, got, err)
			}
		}
	}
	onAGrant()
	if _, err := payerAddr(&config.Config{}); err == nil || !strings.Contains(err.Error(), "no wallet yet") {
		t.Errorf("env key with no grant: %v, want the wallet to be required", err)
	}

	generateWallet(t)
	meta, err := wallet.DefaultMetadata()
	if err != nil {
		t.Fatal(err)
	}
	onAGrant()
	if got, err := payerAddr(&config.Config{}); err != nil || got != meta.Address {
		t.Errorf("no grant = %q, %v; want the wallet's %q", got, err, meta.Address)
	}
}

// Every command that moves the wallet's own funds refuses on a grant before it
// reads a key or the chain; an empty variable is the way back.
func TestOwnFundsCommandsRefuseOnAGrant(t *testing.T) {
	isolateWalletState(t)
	for _, args := range [][]string{
		{"fund"}, {"slots"}, {"slots", "5"}, {"withdraw", "1"}, {"close-deposit"}, {"wallet", "opt-in"},
		{"grant", "create", "--usdc", "1"}, {"grant", "list"}, {"grant", "show", "1"}, {"grant", "fund", "1", "--usdc", "1"},
		{"grant", "update", "1", "--expires", "1d"}, {"grant", "withdraw", "1", "--usdc", "1"}, {"grant", "revoke", "1"},
		{"grant", "close", "1"}, {"grant", "tickets", "1"}, {"grant", "recover", "1", "--all"}, {"grant", "key", "add", "1"}, {"grant", "key", "list", "1"},
		{"grant", "key", "update", "1", "A", "--expires", "1d"}, {"grant", "key", "revoke", "1", "A"}, {"grant", "key", "delete", "1", "A"},
	} {
		for _, rail := range []struct {
			network  string
			n        zs.Network
			id       string
			feePayer string
		}{
			{"testnet", zs.Testnet(), "42", crypto.GenerateAccount().Address.String()},
			{"solana-devnet", zs.SolanaDevnet(), zsescrow.ProgramID.String(), zsescrow.ProgramID.String()},
		} {
			run := func() error {
				root := newRootCmd()
				root.SetOut(io.Discard)
				root.SetErr(io.Discard)
				root.SetArgs(append(args, "--network", rail.network))
				return root.ExecuteContext(t.Context())
			}
			setGrantToken(t, rail.n, rail.id)
			if err := run(); err == nil || !strings.Contains(err.Error(), "ZS_GRANT_TOKEN is set, so spending grant "+rail.id+" pays") || strings.Contains(err.Error(), "FEE_PAYER") {
				t.Errorf("%v on %s: %v, want a refusal naming the token", args, rail.network, err)
			}
			// A fee payer has to go with the grant, or the config is refused.
			t.Setenv("PROXY_ZS_FEE_PAYER_ADDR", rail.feePayer)
			if err := run(); err == nil || !strings.Contains(err.Error(), "set ZS_GRANT_TOKEN and PROXY_ZS_FEE_PAYER_ADDR to an empty value") {
				t.Errorf("%v on %s with a fee payer: %v, want both variables named", args, rail.network, err)
			}
			t.Setenv("PROXY_ZS_FEE_PAYER_ADDR", "")
			t.Setenv(config.EnvGrantToken, "")
			if err := run(); err != nil && strings.Contains(err.Error(), "ZS_GRANT_TOKEN is set") {
				t.Errorf("%v on %s with no grant: %v", args, rail.network, err)
			}
		}
	}
}

func testGrantView(now time.Time) grantView {
	return grantView{
		id: "42", agent: "AGENT", decimals: 6,
		grant: &grant.Grant{Active: true, ExpiresAt: uint64(now.Unix()) + 86_400, DailyLimit: 1_000_000, Balance: 12_500_000, FreeSlots: 7,
			WindowStart: uint64(now.Unix()) - 3_600, WindowSpent: 300_000},
		key: &grant.Key{Active: true, ExpiresAt: 1_900_000_000, MaxPerTicket: 100_000, DailyLimit: 500_000,
			WindowStart: uint64(now.Unix()) - 3_600, WindowSpent: 200_000,
			TotalLimit: 20_000_000, TotalSpent: 4_000_000, MaxOpenTickets: 10, OpenTickets: 3},
	}
}

func TestPrintGrant(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	render := func(edit func(*grantView)) string {
		v := testGrantView(now)
		edit(&v)
		var out bytes.Buffer
		printGrant(&out, v, "testnet", now)
		return out.String()
	}
	want := strings.Join([]string{
		"address:  AGENT (agent key)",
		"network:  testnet",
		"grant:    42 — holds 12.500000 USDC and backs 7 more ticket(s)",
		"today:    0.300000 USDC of 1.000000 USDC spent by all its keys",
		"key:      4.000000 USDC of 20.000000 USDC spent, 3 of 10 ticket(s) open",
		"limits:   0.100000 USDC a ticket, 0.500000 USDC a day (0.200000 USDC used), until 2030-03-17 17:46 UTC",
		"ready:    yes",
		"",
	}, "\n")
	if got := render(func(*grantView) {}); got != want {
		t.Errorf("rendered:\n%s\nwant:\n%s", got, want)
	}
	if got := render(func(v *grantView) { v.grant.Active = false }); !strings.Contains(got, "ready:    no — its owner revoked it (grant_revoked)") {
		t.Errorf("revoked:\n%s", got)
	}
	got := render(func(v *grantView) { v.key = nil })
	if !strings.Contains(got, "holds 12.500000 USDC") || !strings.Contains(got, "(grant_key_not_found)") || strings.Contains(got, "limits:") {
		t.Errorf("a key not listed:\n%s", got)
	}
	got = render(func(v *grantView) { v.grant, v.key = nil, nil })
	if !strings.Contains(got, "grant:    42\n") || !strings.Contains(got, "(grant_not_found)") {
		t.Errorf("no such grant:\n%s", got)
	}
	if got := render(func(v *grantView) { v.key.ExpiresAt = 1 << 63 }); !strings.Contains(got, "until forever") {
		t.Errorf("an expiry past any date:\n%s", got)
	}
	// The largest number is how an owner sets no limit.
	got = render(func(v *grantView) {
		v.key.MaxPerTicket, v.key.DailyLimit, v.key.TotalLimit, v.key.MaxOpenTickets = math.MaxUint64, math.MaxUint64, math.MaxUint64, math.MaxUint64
		v.grant.DailyLimit = math.MaxUint64
	})
	if !strings.Contains(got, "key:      4.000000 USDC spent, 3 ticket(s) open\nlimits:   any amount a ticket, any amount a day, until 2030") || strings.Contains(got, "today:") {
		t.Errorf("no limits:\n%s", got)
	}
	// A window that ended counts for nothing.
	got = render(func(v *grantView) { v.grant.WindowStart, v.key.WindowStart = 1, 1 })
	if !strings.Contains(got, "today:    0.000000 USDC of") || !strings.Contains(got, "(0.000000 USDC used)") {
		t.Errorf("yesterday's spending:\n%s", got)
	}
}

func TestPrintGrantRefusal(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	var out bytes.Buffer
	v := testGrantView(now)
	printGrantRefusal(&out, v, now)
	if out.Len() != 0 {
		t.Errorf("a grant that pays warned: %q", out.String())
	}
	v.key = nil
	printGrantRefusal(&out, v, now)
	for _, want := range []string{"grant 42", "AGENT", "grant_key_not_found", "hasn't added this agent key"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("warning %q lacks %q", out.String(), want)
		}
	}
}

// The grant comes from the ticket: the contract reverts an ending that names
// another payer than the ticket's.
func TestRecoverArgsNameTheTicketsGrant(t *testing.T) {
	feePayer := &escrow.FeePayer{Addr: "FEES"}
	for _, id := range []uint64{0, 42} {
		v := ticketView{idRaw: []byte("0123456789abcdef"), rec: &escrow.TicketRecord{OperatorID: 3, NodeID: 4, OperatorOwnerAddr: "OWNER", GrantID: id}}
		r, l := refundArgs(v, "PAYER", feePayer), lapseArgs(v, "PAYER", feePayer)
		if r.GrantID != id || l.GrantID != id || r.FeePayer != feePayer || l.FeePayer != feePayer {
			t.Errorf("grant %d: refund %+v, lapse %+v", id, r, l)
		}
		if r.OperatorID != 3 || r.NodeID != 4 || r.PayerAddr != "PAYER" || l.OperatorID != 3 || l.NodeID != 4 || l.PayerAddr != "PAYER" || l.OperatorOwnerAddr != "OWNER" {
			t.Errorf("grant %d: refund %+v, lapse %+v", id, r, l)
		}
	}
}

func TestTicketDetailNamesTheGrant(t *testing.T) {
	past := time.Now().Add(-time.Hour)
	var out bytes.Buffer
	rec := &escrow.TicketRecord{Status: escrow.StatusOpen, ExpiresAt: uint64(past.Unix())}
	printTicketDetail(&out, ticketView{rec: rec, verdict: escrow.VerdictRefund}, "")
	sv := solanaView(zsescrow.TicketOpen, past, 0)
	printSolanaTicketDetail(&out, sv)
	if strings.Contains(out.String(), "spending grant") {
		t.Errorf("a wallet's tickets name a grant:\n%s", out.String())
	}

	out.Reset()
	rec.GrantID = 42
	printTicketDetail(&out, ticketView{rec: rec, verdict: escrow.VerdictRefund}, "")
	if !strings.Contains(out.String(), "spending grant 42") {
		t.Errorf("Algorand detail:\n%s", out.String())
	}
	out.Reset()
	sv.grant = solana.PublicKey{9}
	printSolanaTicketDetail(&out, sv)
	if !strings.Contains(out.String(), "spending grant "+sv.grant.String()) {
		t.Errorf("Solana detail:\n%s", out.String())
	}
}

func TestSolanaRecoverLine_AgentUnfunded(t *testing.T) {
	v := solanaView(zsescrow.TicketOpen, time.Now().Add(-time.Hour), 0)
	line, ok := solanaRecoverLine(v, escrow.VerdictRefund, "", zs.ErrAgentUnfunded)
	if ok || !strings.Contains(line, "zs.fee_payer_addr") || !strings.Contains(line, "SOL") {
		t.Errorf("= %q, %v; want a failure naming zs.fee_payer_addr", line, ok)
	}
}
