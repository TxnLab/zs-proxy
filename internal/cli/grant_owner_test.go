/*
 * Copyright (c) 2026. TxnLab Inc.
 */

package cli

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/algorand/go-algorand-sdk/v2/crypto"
	"github.com/algorand/go-algorand-sdk/v2/types"

	"github.com/TxnLab/zerosignal/go/escrow"
	"github.com/TxnLab/zerosignal/go/grant"
	"github.com/TxnLab/zerosignal/go/solana"
	"github.com/TxnLab/zerosignal/go/solana/zsescrow"
	"github.com/TxnLab/zerosignal/go/zs"

	"github.com/TxnLab/zs-proxy/internal/wallet"
)

// The grant commands, from the command line to what they send.

// ownerSelectors are the escrow's methods a grant's owner calls.
var ownerSelectors = map[string]string{
	"361dec87": "createGrant", "23fe8062": "fundGrant", "bcd7cfac": "updateGrant", "16a5035e": "withdrawGrant",
	"b7821288": "revokeGrant", "16f02c4e": "closeGrant", "ecf5ac4d": "addGrantKey", "decebac4": "updateGrantKey",
	"14fecc69": "revokeGrantKey", "8a44c310": "deleteGrantKey",
}

// ownerCalls renders each transaction owner sent: a payment, a USDC transfer, or
// a call and its arguments.
func ownerCalls(t *testing.T, owner string, sent []types.Transaction) (out []string) {
	t.Helper()
	for _, tx := range sent {
		if tx.Sender.String() != owner {
			t.Errorf("%s from %s, not the wallet", tx.Type, tx.Sender)
		}
		switch tx.Type {
		case types.PaymentTx:
			out = append(out, fmt.Sprintf("pay %d", tx.Amount))
		case types.AssetTransferTx:
			out = append(out, fmt.Sprintf("usdc %d", tx.AssetAmount))
		case types.ApplicationCallTx:
			sel := hex.EncodeToString(tx.ApplicationArgs[0])
			call := ownerSelectors[sel]
			if call == "" {
				call = sel
			}
			for _, a := range tx.ApplicationArgs[1:] {
				switch {
				case len(a) == 32:
					call += " " + types.Address(a).String()
				case len(a)%8 != 0: // an account's index, or an ending's ticket id
					call += fmt.Sprintf(" %x", a)
				default:
					var words []string
					for w := range slices.Chunk(a, 8) {
						words = append(words, fmt.Sprint(binary.BigEndian.Uint64(w)))
					}
					call += " " + strings.Join(words, ",")
				}
			}
			out = append(out, call)
		}
	}
	return out
}

func wantCalls(t *testing.T, got []string, want ...string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Errorf("sent:\n  %s\nwant:\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}

const (
	noMax  = "18446744073709551615"
	allOps = "0,0,0,0,0,0,0,0"
)

func TestGrantOwnerCommands_Algorand(t *testing.T) {
	isolateWalletState(t)
	generateWallet(t)
	meta, err := wallet.DefaultMetadata()
	if err != nil {
		t.Fatal(err)
	}
	owner, err := types.DecodeAddress(meta.Address)
	if err != nil {
		t.Fatal(err)
	}
	a, config := newFakeEscrowApp(t)
	a.balances[meta.Address], a.usdc = 5_000_000, map[string]uint64{meta.Address: 50_000_000}
	a.nextGrant = 42
	agentAcct := crypto.GenerateAccount()
	agent := agentAcct.Address.String()
	// putGrant's grant, made this wallet's.
	put := func(open uint64) (expires string) {
		a.putGrant(agentAcct.Address, open)
		box := a.boxes[string(escrow.GrantBoxKey(42))]
		copy(box, owner[:])
		return fmt.Sprint(binary.BigEndian.Uint64(box[33+4*8:]))
	}
	run := func(args ...string) (string, []string) {
		t.Helper()
		out, err := runCLI(t, config, append([]string{"grant"}, args...)...)
		if err != nil {
			t.Fatalf("grant %v: %v\n%s", args, err, out)
		}
		return out, ownerCalls(t, meta.Address, a.takeSent())
	}
	refused := func(want string, args ...string) {
		t.Helper()
		out, err := runCLI(t, config, append([]string{"grant"}, args...)...)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("grant %v: %v; want a refusal with %q\n%s", args, err, want, out)
		}
		if sent := a.takeSent(); len(sent) != 0 {
			t.Errorf("grant %v was refused and still sent %d transactions", args, len(sent))
		}
	}

	out, sent := run("list")
	wantOutput(t, out, []string{"no spending grants", "zs-proxy grant create"}, nil)
	wantCalls(t, sent)

	until := time.Date(2099, 1, 31, 0, 0, 0, 0, time.UTC).Unix()
	out, sent = run("create", "--usdc", "20.5", "--slots", "3", "--daily-limit", "5", "--operators", "3, 7", "--expires", "2099-01-31", "--yes")
	wantOutput(t, out, []string{"a grant of 20.500000 USDC, paying at most 5.000000 USDC a day, at operators 3, 7, until 2099-01-31 00:00 UTC\n",
		"0.083700 ALGO for the grant and 0.345900 ALGO for 3 ticket(s)", "✔ created spending grant 42\n  transaction:  ", "zs-proxy grant key add 42"}, nil)
	wantCalls(t, sent, "pay 429600", "usdc 20500000", fmt.Sprintf("createGrant %d 5000000 3,7,0,0,0,0,0,0", until))

	// What isn't said: 30 days, ten tickets, no daily limit, any operator.
	_, sent = run("create", "--usdc", "1", "--yes")
	var expires int64
	var rest string
	if _, err := fmt.Sscanf(sent[2], "createGrant %d %s "+allOps, &expires, &rest); err != nil || rest != noMax {
		t.Errorf("default terms %q: %v", sent[2], err)
	}
	if in := time.Until(time.Unix(expires, 0)); in < 29*24*time.Hour || in > 31*24*time.Hour {
		t.Errorf("the default expiry is in %v", in)
	}
	wantCalls(t, sent[:2], "pay 1236700", "usdc 1000000")

	// 4.8 ALGO of the wallet's 5 can leave it, and a fee has to as well.
	refused("holds 50.000000 USDC, and this needs 50.000001 USDC", "create", "--usdc", "50.000001")
	refused("4.800000 ALGO to spare, and this needs 4.926300 ALGO", "create", "--usdc", "1", "--slots", "42")
	refused("above the maximum of 100000", "create", "--usdc", "1", "--slots", "100001")
	_, sent = run("create", "--usdc", "50", "--slots", "0", "--yes")
	wantCalls(t, sent[:2], "pay 83700", "usdc 50000000")
	refused("has passed", "create", "--usdc", "1", "--expires", "2020-01-01")
	refused("no such spending grant", "show", "42")
	// `--operators "$IDS"` with IDS unset is not every operator.
	refused("--operators is empty", "create", "--usdc", "1", "--operators", "")
	refused("--daily-limit is empty", "create", "--usdc", "1", "--daily-limit", "")

	until42 := put(0)
	sec, err := strconv.ParseInt(until42, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	until42Text := time.Unix(sec, 0).UTC().Format("2006-01-02 15:04 UTC")
	out, _ = run("list")
	wantOutput(t, out, []string{"42 ", "active", "0.900000 USDC"}, nil)
	// Both have paid for a ticket within the day.
	now := uint64(time.Now().Unix())
	copy(a.boxes[string(escrow.GrantBoxKey(42))][33+6*8:], be(now, 30_000))
	keyBox := a.boxes[string(escrow.GrantKeyBoxKey(42, agentAcct.Address))]
	copy(keyBox[1+3*8:], be(now, 3_000))
	out, _ = run("show", "42")
	keys := "1 agent key on spending grant 42\n\n" + agent + " (active)\n" +
		"  spent today:  0.003000 USDC of 1.000000 USDC\n" +
		"  spent in all: 0.004000 USDC of 2.000000 USDC\n" +
		"  ticket limit: 0.100000 USDC\n" +
		"  open tickets: 0 of 5\n" +
		"  expires:      " + until42Text + "\n"
	if want := "spending grant 42 (active)\n" +
		"  balance:      0.900000 USDC\n" +
		"  spent today:  0.030000 USDC of 5.000000 USDC\n" +
		"  open tickets: 0, and storage for 1 more (0.115300 ALGO)\n" +
		"  operators:    any\n" +
		"  expires:      " + until42Text + "\n\n" + keys; out != want {
		t.Errorf("show:\n%s\nwant:\n%s", out, want)
	}
	if out, _ = run("key", "list", "42"); out != keys {
		t.Errorf("key list:\n%s\nwant:\n%s", out, keys)
	}
	limited := bytes.Clone(keyBox)
	for _, at := range []int{1 + 1*8, 1 + 2*8, 1 + 5*8, 1 + 7*8} { // the four limits
		copy(keyBox[at:], be(math.MaxUint64))
	}
	if out, _ = run("key", "list", "42"); out != "1 agent key on spending grant 42\n\n"+agent+" (active)\n"+
		"  spent today:  0.003000 USDC, no limit\n"+
		"  spent in all: 0.004000 USDC, no limit\n"+
		"  ticket limit: none\n"+
		"  open tickets: 0, no limit\n"+
		"  expires:      "+until42Text+"\n" {
		t.Errorf("key list without limits:\n%s", out)
	}
	delete(a.boxes, string(escrow.GrantKeyBoxKey(42, agentAcct.Address)))
	if out, _ = run("key", "list", "42"); out != "no agent keys on spending grant 42 — `zs-proxy grant key add 42` makes one\n" {
		t.Errorf("key list without keys:\n%s", out)
	}
	a.boxes[string(escrow.GrantKeyBoxKey(42, agentAcct.Address))] = limited

	out, sent = run("fund", "42", "--usdc", "1.5", "--slots", "2", "--yes")
	wantCalls(t, sent, "pay 230600", "usdc 1500000", "fundGrant 42")
	wantOutput(t, out, []string{"adds 1.500000 USDC and 0.230600 ALGO to spending grant 42, the 0.230600 ALGO to store 2 more open tickets\n", "✔ funded spending grant 42\n  transaction:  "}, nil)
	out, _ = run("fund", "42", "--usdc", "1.5", "--yes")
	wantOutput(t, out, []string{"adds 1.500000 USDC to spending grant 42\n"}, []string{"ALGO"})
	refused("say what to add", "fund", "42")
	refused("holds 50.000000 USDC", "fund", "42", "--usdc", "51")
	refused("4.800000 ALGO to spare, and this needs 4.842600 ALGO", "fund", "42", "--slots", "42")
	refused("above the maximum of 100000", "fund", "42", "--slots", "100001")

	// A change keeps what it doesn't name.
	copy(a.boxes[string(escrow.GrantBoxKey(42))][grantOperatorsAt:], be(3, 7))
	out, sent = run("update", "42", "--daily-limit", "none")
	wantCalls(t, sent, "updateGrant 42 "+until42+" "+noMax+" 3,7,0,0,0,0,0,0")
	wantOutput(t, out, []string{"now pays any amount a day, at operators 3, 7, until "}, []string{"stop sooner"})
	out, _ = run("update", "42", "--expires", "2099-01-31")
	wantOutput(t, out, []string{"1 key(s) on it stop sooner", "zs-proxy grant key update 42"}, nil)
	refused("--expires is empty", "update", "42", "--daily-limit", "5", "--expires", "")
	_, sent = run("update", "42", "--operators", "9")
	wantCalls(t, sent, "updateGrant 42 "+until42+" 5000000 9,0,0,0,0,0,0,0")
	refused("say what to change", "update", "42")

	_, sent = run("withdraw", "42", "--usdc", "0.25")
	wantCalls(t, sent, "withdrawGrant 42 250000 0")
	_, sent = run("withdraw", "42", "--usdc", "all", "--slots", "all")
	wantCalls(t, sent, "withdrawGrant 42 900000 115300")
	out, sent = run("withdraw", "42", "--slots", "1")
	wantCalls(t, sent, "withdrawGrant 42 0 115300")
	wantOutput(t, out, []string{"✔ withdrew 0.115300 ALGO from spending grant 42\n"}, []string{"USDC"})
	deposit := a.boxes[string(escrow.GrantBoxKey(42))][41:]
	copy(deposit, be(3*115_300))
	_, sent = run("withdraw", "42", "--slots", "2")
	wantCalls(t, sent, "withdrawGrant 42 0 230600")
	copy(deposit, be(115_300))
	refused("say what to take out", "withdraw", "42")
	refused("above the maximum of 100000", "withdraw", "42", "--slots", "100001")

	other := crypto.GenerateAccount().Address.String()
	out, sent = run("key", "add", "42", "--ticket-limit", "0.1", "--daily-limit", "2")
	made := printedToken(t, out).Address()
	wantCalls(t, sent, "pay 61300", "addGrantKey 42 "+made+" "+until42+" 100000 2000000 "+noMax+" 10")
	wantOutput(t, out, []string{"Set it as ZS_GRANT_TOKEN", "✔ added an agent key to spending grant 42\n" +
		"  agent key:    " + made + "\n" +
		"  ticket limit: 0.100000 USDC\n" +
		"  daily limit:  2.000000 USDC\n" +
		"  total limit:  none\n" +
		"  max open:     10 at once\n" +
		"  expires:      " + until42Text + "\n" +
		"  storage:      0.061300 ALGO, returned when you delete the key\n" +
		"  transaction:  ", "`zs-proxy grant key list 42`"}, []string{"MNEMONIC"})
	out, sent = run("key", "add", "42", "--expires", "2099-01-31", "--max-open", "none")
	made = printedToken(t, out).Address()
	wantOutput(t, out, []string{"  daily limit:  none\n", "  max open:     none\n"}, nil)
	wantCalls(t, sent, "pay 61300", fmt.Sprintf("addGrantKey 42 %s %d %s %s %s %s", made, until, noMax, noMax, noMax, noMax))
	refused("accepts 1 arg(s), received 2", "key", "add", "42", other)
	refused(`"none" is no limit`, "key", "add", "42", "--total-limit", "0")

	out, sent = run("key", "add", "42")
	made = printedToken(t, out).Address()
	wantCalls(t, sent, "pay 61300", "addGrantKey 42 "+made+" "+until42+" "+noMax+" "+noMax+" "+noMax+" 10")
	if m, _ := wallet.DefaultMetadata(); m.Address != meta.Address {
		t.Error("the agent's key replaced the wallet")
	}

	_, sent = run("key", "update", "42", agent, "--max-open", "2")
	wantCalls(t, sent, "updateGrantKey 42 "+agent+" "+until42+" 100000 1000000 2000000 2")
	_, sent = run("key", "update", "42", agent, "--expires", "2099-01-31")
	wantCalls(t, sent, fmt.Sprintf("updateGrantKey 42 %s %d 100000 1000000 2000000 5", agent, until))
	refused("has no agent key "+other+"\n  → `zs-proxy grant key list 42`", "key", "update", "42", other, "--max-open", "2")
	refused("say what to change", "key", "update", "42", agent)
	_, sent = run("key", "revoke", "42", agent)
	wantCalls(t, sent, "revokeGrantKey 42 "+agent)
	_, sent = run("key", "delete", "42", agent)
	wantCalls(t, sent, "deleteGrantKey 42 "+agent)

	out, sent = run("revoke", "42", "--yes")
	wantCalls(t, sent, "revokeGrant 42", "withdrawGrant 42 900000 115300")
	wantOutput(t, out, []string{"✔ revoked", "✔ withdrew 0.900000 USDC and 0.115300 ALGO", "zs-proxy grant close 42"}, nil)
	groups := 0
	a.onSend = func() { groups++ }
	_, sent = run("close", "42", "--yes")
	wantCalls(t, sent, "deleteGrantKey 42 "+agent, "closeGrant 42")
	if groups != 1 {
		t.Errorf("close sent %d groups, want 1", groups)
	}

	// A ticket opened before the revoke landed took its price from the balance.
	box := a.boxes[string(escrow.GrantBoxKey(42))]
	a.onSend = func() { copy(box[33:], be(600_000)) }
	_, sent = run("revoke", "42", "--yes")
	wantCalls(t, sent, "revokeGrant 42", "withdrawGrant 42 600000 115300")
	a.onSend = nil

	// The key's storage takes all the wallet can send, and leaves no fee.
	a.balances[meta.Address] = 200_000 + 61_300
	refused("0.061300 ALGO to spare, and this needs 0.061300 ALGO and a network fee", "key", "add", "42")
	// A wallet with no ALGO can still look, and has none to spare rather than
	// what is left below its minimum.
	a.balances[meta.Address] = 0
	out, _ = run("list")
	wantOutput(t, out, []string{"42 "}, nil)
	refused("the wallet has 0.000000 ALGO to spare", "create", "--usdc", "1")
	a.balances[meta.Address] = 5_000_000

	// A wallet that closed out of USDC can't be sent any: nothing is deleted for
	// a close that would then fail, and keys still stop.
	put(0)
	delete(a.usdc, meta.Address)
	refused("zs-proxy wallet opt-in", "withdraw", "42", "--usdc", "all")
	refused("zs-proxy wallet opt-in", "close", "42", "--yes")
	_, sent = run("withdraw", "42", "--slots", "all")
	wantCalls(t, sent, "withdrawGrant 42 0 115300")
	if _, err = runCLI(t, config, "grant", "revoke", "42", "--yes"); err == nil || !strings.Contains(err.Error(), "zs-proxy wallet opt-in") || !strings.Contains(err.Error(), "42 is revoked") {
		t.Errorf("revoke while opted out: %v", err)
	}
	wantCalls(t, ownerCalls(t, meta.Address, a.takeSent()), "revokeGrant 42")
	a.usdc[meta.Address] = 50_000_000

	// Two tickets are open: one ends each way.
	put(2)
	refund := a.putTicket(1, agentAcct.Address, 42, escrow.StatusOpen, escrow.PendingNone)
	lapse := a.putTicket(2, agentAcct.Address, 42, escrow.StatusPendingSettle, escrow.PendingByOperator)
	a.putTicket(3, agentAcct.Address, 43, escrow.StatusOpen, escrow.PendingNone)
	refused("zs-proxy grant recover 42 --all", "close", "42", "--yes")
	refused("zs-proxy grant recover 42 --all", "key", "delete", "42", agent)
	out, sent = run("revoke", "42", "--yes")
	wantCalls(t, sent, "revokeGrant 42", "withdrawGrant 42 900000 115300")
	wantOutput(t, out, []string{"2 ticket(s) still open", "zs-proxy grant tickets 42"}, []string{"grant close"})

	out, _ = run("tickets", "42")
	wantOutput(t, out, []string{refund, lapse, "2 open — 0.010000 USDC locked", "2 recoverable now"}, []string{"the grant counts"})
	out, sent = run("recover", "42", "--all", "--dry-run")
	wantOutput(t, out, []string{refund, lapse, "2 can end"}, nil)
	wantCalls(t, sent)
	refused("pass a ticket id", "recover", "42")
	refused("pass a ticket id", "recover", "42", refund, "--all")
	refused("has no open ticket", "recover", "42", "AAAAAAAAAAAAAAAAAAAAAA==")
	methods := func(args ...string) (out []string) {
		_, sent := run(args...)
		for _, s := range sent {
			sel, _, _ := strings.Cut(s, " ")
			for _, name := range []string{"refundInactive", "settleLapsed"} {
				if m, err := escrow.MethodByName(name); err == nil && hex.EncodeToString(m.GetSelector()) == sel {
					out = append(out, name)
				}
			}
		}
		return out
	}
	wantCalls(t, methods("recover", "42", "--all"), "refundInactive", "settleLapsed")
	wantCalls(t, methods("recover", "42", lapse), "settleLapsed")

	// The grant counts a ticket whose box this build can't read.
	delete(a.boxes, string(escrow.TicketBoxKey([]byte(strings.Repeat("\x01", 16)))))
	out, _ = run("tickets", "42")
	wantOutput(t, out, []string{"the grant counts 2 open ticket(s) and 1 are listed"}, nil)
}

// ownedGrant is the wallet as the owner of grant 42, which lists agent.
type ownedGrant struct {
	*fakeEscrowApp
	config, owner, agent string
	// grant and key are their boxes, which a test may write. A grant's status is
	// at grantStatusAt, and a key's first.
	grant, key []byte
}

const (
	grantStatusAt    = 32
	grantOperatorsAt = 33 + 8*8
	statusRevoked    = 2
)

func newOwnedGrant(t *testing.T) *ownedGrant {
	t.Helper()
	isolateWalletState(t)
	generateWallet(t)
	meta, err := wallet.DefaultMetadata()
	if err != nil {
		t.Fatal(err)
	}
	owner, err := types.DecodeAddress(meta.Address)
	if err != nil {
		t.Fatal(err)
	}
	a, config := newFakeEscrowApp(t)
	a.balances[meta.Address], a.usdc = 5_000_000, map[string]uint64{meta.Address: 50_000_000}
	agent := crypto.GenerateAccount().Address
	a.putGrant(agent, 0)
	g := &ownedGrant{a, config, meta.Address, agent.String(), a.boxes[string(escrow.GrantBoxKey(42))], a.boxes[string(escrow.GrantKeyBoxKey(42, agent))]}
	copy(g.grant, owner[:])
	return g
}

// run is one grant command, and what it sent.
func (g *ownedGrant) run(t *testing.T, args string) (string, []string, error) {
	t.Helper()
	out, err := runCLI(t, g.config, append([]string{"grant"}, strings.Fields(args)...)...)
	return out, ownerCalls(t, g.owner, g.takeSent()), err
}

// A call that went out and was never seen to confirm says so, and a key it may
// have listed is still shown, since nothing else holds its phrase.
func TestGrantOwnerCommands_Unconfirmed(t *testing.T) {
	a := newOwnedGrant(t)
	config, agent := a.config, a.agent

	const look = "wait two minutes, then see what `zs-proxy grant show 42` says before you run this again"
	const explorer = "wait two minutes, then look that transaction up in a block explorer. Run this again, which would "
	a.unconfirmed = true
	for _, tc := range []struct{ args, next string }{
		{"create --usdc 1 --yes", "wait two minutes, then look for the grant in `zs-proxy grant list` before you run this again, which would make another"},
		{"fund 42 --usdc 1 --yes", explorer + "add as much again, only if it isn't there or it failed"},
		{"withdraw 42 --usdc 0.1", explorer + "take out as much again, only if it isn't there or it failed"},
		{"update 42 --daily-limit 1", look},
		{"key add 42", look},
		{"key update 42 " + agent + " --max-open 1", look},
		{"key revoke 42 " + agent, "run this again"},
		{"key delete 42 " + agent, look},
		{"revoke 42 --yes", "run `zs-proxy grant revoke 42` again"},
		{"close 42 --yes", "wait two minutes, then run `zs-proxy grant close 42` again. If it then finds no such grant, this one closed it"},
	} {
		out, err := runCLI(t, config, append([]string{"grant"}, strings.Fields(tc.args)...)...)
		sent := a.takeSent()
		if err == nil || !strings.Contains(err.Error(), "\n  → "+tc.next) || strings.Contains(out, "✔") {
			t.Errorf("%s: %v\n%s", tc.args, err, out)
			continue
		}
		if tx := crypto.GetTxID(sent[len(sent)-1]); !strings.Contains(err.Error(), tx) {
			t.Errorf("%s: %v; want transaction %s named", tc.args, err, tx)
		}
	}

	// The revoke lands, and the withdrawal after it is never seen to.
	a.unconfirmed = false
	var groups int
	a.onSend = func() { groups++; a.unconfirmed = groups == 2 }
	out, err := runCLI(t, config, "grant", "revoke", "42", "--yes")
	if err == nil || !strings.Contains(err.Error(), "grant 42 is revoked, but its money wasn't seen to come back") || !strings.Contains(err.Error(), "`zs-proxy grant revoke 42` again") {
		t.Errorf("revoke: %v", err)
	}
	wantOutput(t, out, []string{"✔ revoked"}, []string{"✔ withdrew"})
	wantCalls(t, ownerCalls(t, a.owner, a.takeSent()), "revokeGrant 42", "withdrawGrant 42 900000 115300")

	// The revoke lands, and what it left can't be read.
	a.unconfirmed, a.onSend = false, func() { a.boxStatus = http.StatusForbidden }
	_, sent, err := a.run(t, "revoke 42 --yes")
	if err == nil || !strings.Contains(err.Error(), "grant 42 is revoked, but its money wasn't seen to come back") {
		t.Errorf("revoke, then no reads: %v", err)
	}
	wantCalls(t, sent, "revokeGrant 42")
}

// A call algod refused did nothing, so there is nothing to look for first.
func TestGrantOwnerCommands_Refused(t *testing.T) {
	g := newOwnedGrant(t)
	g.refuse = func() string { return "overspend" }
	for _, args := range []string{"create --usdc 1 --yes", "fund 42 --usdc 1 --yes", "withdraw 42 --usdc 0.1", "update 42 --daily-limit 1", "key revoke 42 " + g.agent, "close 42 --yes"} {
		if _, _, err := g.run(t, args); err == nil || !strings.Contains(err.Error(), "overspend") || strings.Contains(err.Error(), "→") {
			t.Errorf("%s: %v; want algod's answer alone", args, err)
		}
	}
}

// A close that fails says what is left of the grant. With more keys than one
// group deletes it is several calls, and the first stops the grant for good.
func TestGrantClose_SaysWhereItStopped(t *testing.T) {
	const (
		many      = "grant 42 is revoked but not closed, with 16 key(s), 0.900000 USDC and 0.115300 ALGO of free storage still in it: "
		blind     = "the close may have worked, but spending grant 42 can't be read to see: "
		blindMany = "grant 42 may be revoked by now, and some of its keys deleted, but it can't be read to see: "

		again = "run `zs-proxy grant close 42` again"
		late  = "→ wait two minutes, then " + again + ". If it then finds no such grant, this one closed it"
	)
	down := func(status int) func(*ownedGrant, int) {
		return func(g *ownedGrant, _ int) { g.unconfirmed, g.boxStatus = true, status }
	}
	refuse := func(g *ownedGrant, _ int) { g.refuse = func() string { return "overspend" } }
	for name, tc := range map[string]struct {
		// before runs with the grant as it is made, and landed as the nth group
		// lands.
		before func(g *ownedGrant)
		landed func(g *ownedGrant, n int)
		keys   int // 0 for the grant's own one
		sent   []string
		want   []string // in the error, none for a close that worked
		not    string   // in neither the error nor the output
	}{
		"refused": {
			before: func(g *ownedGrant) { refuse(g, 0) },
			want:   []string{"overspend"},
			not:    "→",
		},
		"refused, on a grant revoked before": {
			before: func(g *ownedGrant) { g.grant[grantStatusAt] = statusRevoked; refuse(g, 0) },
			want:   []string{"overspend"},
			not:    "→",
		},
		"not seen to confirm, on a grant revoked before": {
			before: func(g *ownedGrant) { g.grant[grantStatusAt] = statusRevoked },
			landed: func(g *ownedGrant, _ int) { g.unconfirmed = true },
			sent:   []string{"deleteGrantKey", "closeGrant"},
			want:   []string{strings.Replace(many, "16 key", "1 key", 1), late},
		},
		"not seen to confirm": {
			landed: func(g *ownedGrant, _ int) { g.unconfirmed = true },
			sent:   []string{"deleteGrantKey", "closeGrant"},
			want:   []string{late},
			not:    "revoked",
		},
		// Only algod can say that there is no grant.
		"a gateway answers 404 for everything": {
			landed: down(http.StatusNotFound),
			sent:   []string{"deleteGrantKey", "closeGrant"},
			want:   []string{blind, late},
		},
		"the node goes down": {
			landed: down(http.StatusServiceUnavailable),
			sent:   []string{"deleteGrantKey", "closeGrant"},
			want:   []string{blind, late},
		},
		"the grant went, unseen": {
			landed: func(g *ownedGrant, _ int) {
				g.unconfirmed = true
				delete(g.boxes, string(escrow.GrantBoxKey(42)))
			},
			sent: []string{"deleteGrantKey", "closeGrant"},
		},

		"as many keys as one group deletes, refused on a grant revoked before": {
			before: func(g *ownedGrant) { g.grant[grantStatusAt] = statusRevoked; refuse(g, 0) },
			keys:   15,
			want:   []string{"overspend"},
			not:    "→",
		},
		"many keys, and a ticket opened since the question": {
			before: func(g *ownedGrant) { g.onRead = func() { copy(g.grant[33+2*8:], be(1)) } },
			keys:   16,
			want:   []string{"tickets are still open", "zs-proxy grant recover 42 --all"},
			not:    "revoked",
		},
		"many keys, and a ticket opened before the revoke landed": {
			landed: func(g *ownedGrant, _ int) { copy(g.grant[33+2*8:], be(1)) },
			keys:   16,
			sent:   []string{"revokeGrant"},
			// The ticket holds the deposit.
			want: []string{strings.Replace(many, "0.115300 ALGO", "0.000000 ALGO", 1), "zs-proxy grant recover 42 --all"},
		},
		"many keys, and no reads after the revoke": {
			landed: func(g *ownedGrant, _ int) { g.boxStatus = http.StatusForbidden },
			keys:   16,
			sent:   []string{"revokeGrant"},
			want:   []string{blindMany, "→ " + again},
			not:    "wait two minutes",
		},
		"many keys, and the node goes down": {
			landed: down(http.StatusServiceUnavailable),
			keys:   16,
			sent:   []string{"revokeGrant"},
			want:   []string{blindMany, late},
		},
		"many keys, and the revoke is refused": {
			before: func(g *ownedGrant) { refuse(g, 0) },
			keys:   16,
			want:   []string{"overspend"},
			not:    "→",
		},
		"many keys, and a deletion is refused": {
			landed: refuse,
			keys:   16,
			sent:   []string{"revokeGrant"},
			want:   []string{many, "overspend", "→ " + again},
		},
		"many keys, and a deletion isn't seen to confirm": {
			landed: func(g *ownedGrant, n int) { g.unconfirmed = n == 2 },
			keys:   16,
			sent:   []string{"revokeGrant", "deleteGrantKey"},
			want:   []string{many, late},
		},
	} {
		t.Run(name, func(t *testing.T) {
			g := newOwnedGrant(t)
			for i := 1; i < tc.keys; i++ {
				g.boxes[string(escrow.GrantKeyBoxKey(42, types.Address{byte(i)}))] = slices.Clone(g.key)
			}
			if tc.before != nil {
				tc.before(g)
			}
			// Long for a loopback read, and short of the transport's retries.
			prev := closeReadTimeout
			closeReadTimeout = time.Second
			t.Cleanup(func() { closeReadTimeout = prev })
			began := time.Now()
			var n int
			g.onSend = func() {
				n++
				if tc.keys > 0 {
					g.grant[grantStatusAt] = statusRevoked
				}
				tc.landed(g, n)
			}
			out, sent, err := g.run(t, "close 42 --yes")
			if took := time.Since(began); took > 10*time.Second {
				t.Errorf("took %v", took)
			}
			for i, call := range sent {
				sent[i], _, _ = strings.Cut(call, " ")
			}
			wantCalls(t, sent, tc.sent...)
			if tc.want == nil {
				if err != nil {
					t.Errorf("%v; want a close that worked", err)
				}
				wantOutput(t, out, []string{"✔ closed spending grant 42, though the call wasn't seen to confirm"}, nil)
				return
			}
			if tc.not != "" && strings.Contains(fmt.Sprint(out, err), tc.not) {
				t.Errorf("%v\n%s\nhas %q", err, out, tc.not)
			}
			for _, s := range tc.want {
				if err == nil || !strings.Contains(err.Error(), s) {
					t.Errorf("%v; want %q", err, s)
				}
			}
			wantOutput(t, out, nil, []string{"✔"})
		})
	}
}

// A close goes ahead only once the owner agrees, even when the ticket that would
// have stopped it ends between the command's own read and the SDK's.
func TestGrantClose_NeverGoesAheadUnasked(t *testing.T) {
	g := newOwnedGrant(t)
	real, asked := promptInput, 0
	t.Cleanup(func() { promptInput = real })
	promptInput = func() (io.Reader, bool) { asked++; return strings.NewReader("y\n"), true }
	copy(g.grant[33+2*8:], be(1))
	g.onRead = func() { copy(g.grant[33+2*8:], be(0)) }
	if _, sent, err := g.run(t, "close 42"); err == nil || !strings.Contains(err.Error(), "zs-proxy grant recover 42 --all") || asked != 0 || len(sent) != 0 {
		t.Errorf("with a ticket open: %v, asked %d times, sent %q", err, asked, sent)
	}
	if _, sent, err := g.run(t, "close 42"); err != nil || asked != 1 || len(sent) != 2 {
		t.Errorf("with none open: %v, asked %d times, sent %q", err, asked, sent)
	}
}

// Revoke is run again to finish a withdrawal, so one with nothing left says so.
func TestGrantRevoke_NothingLeft(t *testing.T) {
	g := newOwnedGrant(t)
	g.grant[grantStatusAt] = statusRevoked
	copy(g.grant[33:], be(0, 0))
	out, sent, err := g.run(t, "revoke 42")
	if err != nil {
		t.Fatal(err)
	}
	wantCalls(t, sent)
	wantOutput(t, out, []string{"grant 42 is revoked and holds nothing more to withdraw", "zs-proxy grant close 42"}, []string{"✔"})
}

// Either half left behind on a revoked grant is still the owner's.
func TestGrantRevoke_TakesOutWhateverIsLeft(t *testing.T) {
	g := newOwnedGrant(t)
	g.grant[grantStatusAt] = statusRevoked
	for _, left := range [][2]uint64{{0, 115_300}, {900_000, 0}} {
		copy(g.grant[33:], be(left[:]...))
		if _, sent, err := g.run(t, "revoke 42"); err != nil {
			t.Error(err)
		} else {
			wantCalls(t, sent, fmt.Sprintf("withdrawGrant 42 %d %d", left[0], left[1]))
		}
	}
}

// A grant with no USDC in it ends even into a wallet that can't take any.
func TestGrantEndings_NeedNoOptInForNothing(t *testing.T) {
	for _, end := range []string{"revoke", "close"} {
		g := newOwnedGrant(t)
		copy(g.grant[33:], be(0))
		delete(g.usdc, g.owner)
		_, sent, err := g.run(t, end+" 42 --yes")
		if err != nil {
			t.Fatalf("%s: %v", end, err)
		}
		want := []string{"revokeGrant 42", "withdrawGrant 42 0 115300"}
		if end == "close" {
			want = []string{"deleteGrantKey 42 " + g.agent, "closeGrant 42"}
		}
		wantCalls(t, sent, want...)
	}
}

// Revoking twice is how an owner checks that the first one landed.
func TestGrantKeyRevoke_AlreadyRevoked(t *testing.T) {
	g := newOwnedGrant(t)
	g.key[0] = statusRevoked
	out, sent, err := g.run(t, "key revoke 42 "+g.agent)
	if err != nil {
		t.Fatal(err)
	}
	wantCalls(t, sent)
	wantOutput(t, out, []string{"agent key " + g.agent + " was already revoked"}, []string{"✔"})
}

// Recover ends the tickets that can end, passes over the rest, and fails when
// one it tried didn't.
func TestGrantRecover_OnlyWhatCanEnd(t *testing.T) {
	g := newOwnedGrant(t)
	agent, err := types.DecodeAddress(g.agent)
	if err != nil {
		t.Fatal(err)
	}
	copy(g.grant[33+2*8:], be(3))
	frozen := g.putTicket(1, agent, 42, escrow.StatusFrozen, escrow.PendingNone)
	open := g.putTicket(2, agent, 42, escrow.StatusOpen, escrow.PendingNone)
	copy(g.boxes[string(escrow.TicketBoxKey(bytes.Repeat([]byte{2}, 16)))][32+2*8+64+2*8:], be(uint64(time.Now().Add(time.Hour).Unix())))
	ready := g.putTicket(3, agent, 42, escrow.StatusOpen, escrow.PendingNone)
	skipped := []string{frozen + "  skip (disputed", open + "  skip (settle window still open"}

	out, sent, err := g.run(t, "recover 42 --all --dry-run")
	if err != nil || len(sent) != 0 {
		t.Errorf("dry run: %v, sent %q", err, sent)
	}
	wantOutput(t, out, append(skipped, "\n1 can end."), nil)

	out, sent, err = g.run(t, "recover 42 --all")
	if err != nil || len(sent) != 1 {
		t.Errorf("%v, sent %q; want the one that can end", err, sent)
	}
	wantOutput(t, out, append(skipped, "✔ "+ready), []string{"✔ " + frozen, "✔ " + open})

	out, sent, err = g.run(t, "recover 42 "+frozen)
	if err != nil || len(sent) != 0 {
		t.Errorf("a disputed one: %v, sent %q", err, sent)
	}
	wantOutput(t, out, []string{"nothing recoverable."}, nil)

	g.refuse = func() string { return "overspend" }
	out, _, err = g.run(t, "recover 42 --all")
	if err == nil || !strings.Contains(err.Error(), "1 of 1 failed") {
		t.Errorf("refused: %v; want a failure", err)
	}
	wantOutput(t, out, []string{"✘ " + ready, "overspend"}, []string{"✔"})
}

func TestRecordState(t *testing.T) {
	now := time.Unix(1_000, 0)
	for _, tc := range []struct {
		active  bool
		expires uint64
		want    string
	}{
		{true, 1_001, "active"},
		{true, 1_000, "expired"},
		{true, math.MaxUint64, "active"},
		{false, 1_001, "revoked"},
		{false, 1_000, "revoked"},
	} {
		if got := recordState(tc.active, tc.expires, now); got != tc.want {
			t.Errorf("active %v, expiring at %d: %q, want %q", tc.active, tc.expires, got, tc.want)
		}
	}
}

// An extended grant leaves its keys' own expiries as they were.
func TestGrantUpdate_CountsTheKeysThatStopSooner(t *testing.T) {
	g := newOwnedGrant(t)
	copy(g.key[1:], be(uint64(time.Now().Add(time.Hour).Unix())))
	const sooner = "stop sooner"
	for _, tc := range []struct {
		name, args   string
		status       byte
		want, absent []string
	}{
		{"the expiry stays", "update 42 --daily-limit none", 1, nil, []string{sooner}},
		{"extended", "update 42 --expires 2099-01-31", 1, []string{"1 key(s) on it " + sooner}, nil},
		{"a revoked key", "update 42 --expires 2099-01-31", statusRevoked, nil, []string{sooner}},
	} {
		g.key[0] = tc.status
		out, _, err := g.run(t, tc.args)
		if err != nil {
			t.Errorf("%s: %v", tc.name, err)
		}
		wantOutput(t, out, tc.want, tc.absent)
	}
}

// printedToken is the grant token out shows, alone on its line so it can be
// copied whole.
func printedToken(t *testing.T, out string) *zs.GrantToken {
	t.Helper()
	found := regexp.MustCompile(`(?m)^zsg1:\S+$`).FindAllString(out, -1)
	if len(found) != 1 {
		t.Fatalf("%d grant tokens printed, want 1:\n%s", len(found), out)
	}
	tok, err := zs.ParseGrantToken(found[0])
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

// The owner's network is the agent's: the token names it, and only one with no
// name leaves the agent something to configure.
func TestGrantKeyAdd_TokenNamesTheNetwork(t *testing.T) {
	g := newOwnedGrant(t)
	endpoint, _, _ := strings.Cut(g.config, "zs:")
	for _, tc := range []struct{ name, config, network string }{
		{"by endpoint alone", g.config, "custom"},
		{"by name", endpoint + "  network: localnet\nzs:\n  escrow_app_id: " + fmt.Sprint(testEscrowApp) + "\n", "localnet"},
	} {
		g.config = tc.config
		out, _, err := g.run(t, "key add 42")
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if got, want := printedToken(t, out).String(), fmt.Sprintf("zsg1:%s:%d:42:…", tc.network, testEscrowApp); got != want {
			t.Errorf("%s: %s, want %s", tc.name, got, want)
		}
		if says := strings.Contains(out, "names the same endpoint as this one"); says != (tc.network == "custom") || says == strings.Contains(out, "needs nothing else") {
			t.Errorf("%s: says to configure an endpoint: %t", tc.name, says)
		}
	}
}

// A new key is shown before the call that adds it is sent, since that can land
// without this process hearing of it, and nothing else holds the key.
func TestGrantKeyAdd_ShowsTheKeyFirst(t *testing.T) {
	a := newOwnedGrant(t)
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(a.config), 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	var atSend string
	// The command is waiting for the answer here, so it isn't writing.
	a.onSend = func() { atSend = out.String() }
	root := newRootCmd()
	root.SetOut(&out)
	root.SetErr(io.Discard)
	root.SetArgs([]string{"grant", "key", "add", "42", "--config", path})
	if err := root.ExecuteContext(t.Context()); err != nil {
		t.Fatal(err)
	}
	made := printedToken(t, atSend).Address()
	wantOutput(t, atSend, nil, []string{"✔"})
	wantOutput(t, out.String(), []string{"  agent key:    " + made}, nil)
	a.takeSent()

	// One that was never added is no use to anyone.
	a.grant[grantStatusAt] = statusRevoked
	if _, sent, err := a.run(t, "key add 42"); err == nil || !strings.Contains(err.Error(), "its key isn't on the grant: throw it away") || len(sent) != 0 {
		t.Errorf("a key for a revoked grant: %v", err)
	}
}

// Nothing is sent for an owner who doesn't agree.
func TestGrantOwnerCommands_Declined(t *testing.T) {
	g := newOwnedGrant(t)
	real := promptInput
	t.Cleanup(func() { promptInput = real })
	for answer, agrees := range map[string]bool{"\n": false, "n\n": false, "": false, "y\n": true} {
		promptInput = func() (io.Reader, bool) { return strings.NewReader(answer), true }
		for _, args := range []string{"create --usdc 1", "fund 42 --usdc 1", "revoke 42", "close 42"} {
			if _, sent, err := g.run(t, args); agrees != (err == nil) || agrees != (len(sent) > 0) || !agrees && !errors.Is(err, errAborted) {
				t.Errorf("%s, answered %q: %v after %d transactions", args, answer, err, len(sent))
			}
		}
	}
}

// With no terminal to ask on, as in a script or with an answer piped in, a
// command that asks before it moves money sends nothing and leaves the config
// file alone: a slot count written there is one the next top-up pays for. --yes
// is how a script goes ahead.
func TestConfirm_NoTerminal(t *testing.T) {
	real := promptInput
	t.Cleanup(func() { promptInput = real })
	// "y" is waiting there, and still isn't an answer from anyone.
	promptInput = func() (io.Reader, bool) { return strings.NewReader("y\n"), false }

	check := func(config, args string, sent func() int) {
		t.Helper()
		path := filepath.Join(t.TempDir(), "config.yaml")
		if err := os.WriteFile(path, []byte(config), 0o600); err != nil {
			t.Fatal(err)
		}
		run := func(args ...string) (string, error) {
			var out bytes.Buffer
			root := newRootCmd()
			root.SetOut(&out)
			root.SetErr(io.Discard)
			root.SetArgs(append(args, "--config", path))
			err := root.ExecuteContext(t.Context())
			return out.String(), err
		}
		out, err := run(strings.Fields(args)...)
		if n := sent(); !errors.Is(err, errNoTerminal) || n != 0 {
			t.Errorf("%s: %v after %d transactions; want a refusal that names --yes", args, err, n)
		}
		wantOutput(t, out, nil, []string{"Continue?", "✔"})
		if left, err := os.ReadFile(path); err != nil || string(left) != config {
			t.Errorf("%s was refused and left the config as %q, %v", args, left, err)
		}
		if out, err = run(append(strings.Fields(args), "--yes")...); err != nil {
			t.Errorf("%s --yes: %v\n%s", args, err, out)
		}
		if sent() == 0 {
			t.Errorf("%s --yes sent nothing", args)
		}
	}

	g := newOwnedGrant(t)
	for _, args := range []string{"grant create --usdc 1", "grant fund 42 --usdc 1", "slots 25", "slots 1", "grant revoke 42", "grant close 42"} {
		check(g.config, args, func() int { return len(g.takeSent()) })
	}
	// Nothing to ask about: a revoked grant's leftovers only come back.
	g.grant[grantStatusAt] = statusRevoked
	if _, sent, err := g.run(t, "revoke 42"); err != nil || len(sent) != 1 {
		t.Errorf("a grant revoked before: %v, sent %q", err, sent)
	}

	c, config := newFakeSolanaRPC(t)
	meta, err := wallet.DefaultMetadata()
	if err != nil {
		t.Fatal(err)
	}
	payer, err := solana.ParsePublicKey(meta.SolanaAddress)
	if err != nil {
		t.Fatal(err)
	}
	c.accounts[payer] = solanaAccount{lamports: 1_000_000_000}
	check(config, "slots 25", func() int { return len(c.takeSent()) })
}

func TestGrantOwnerCommands_Solana(t *testing.T) {
	isolateWalletState(t)
	generateWallet(t)
	meta, err := wallet.DefaultMetadata()
	if err != nil {
		t.Fatal(err)
	}
	owner, err := solana.ParsePublicKey(meta.SolanaAddress)
	if err != nil {
		t.Fatal(err)
	}
	c, config := newFakeSolanaRPC(t)
	holds := func(k solana.PublicKey, usdc uint64) {
		b := make([]byte, zsescrow.TokenAccountSize)
		copy(b, slices.Concat(c.d.Mint[:], k[:], binary.LittleEndian.AppendUint64(nil, usdc)))
		b[108] = byte(zsescrow.TokenInitialized)
		c.accounts[c.d.TokenAccount(k)] = solanaAccount{solana.TokenProgramID, solanaRent(len(b)), b}
	}
	c.accounts[owner] = solanaAccount{lamports: 1_000_000_000}
	holds(owner, 50_000_000)
	agent := solana.PublicKey{6}
	id := c.d.Grant(owner, 1)
	put(t, c, id, solanaRent(zsescrow.TicketSize), &zsescrow.Grant{Version: zsescrow.AccountVersion, Status: zsescrow.GrantActive, Owner: owner, ID: 1,
		KeyCount: 1, ExpiresAt: math.MaxInt64, DailyLimit: 5_000_000}, zsescrow.DecodeGrant)
	put(t, c, c.d.GrantKey(id, agent), 0, &zsescrow.GrantKey{Version: zsescrow.AccountVersion, Status: zsescrow.GrantActive, Grant: id, Agent: agent,
		ExpiresAt: math.MaxInt64, MaxPerTicket: 100_000, DailyLimit: math.MaxUint64, TotalLimit: math.MaxUint64, MaxOpenTickets: 5}, zsescrow.DecodeGrantKey)
	holds(id, 900_000)

	names := map[string]string{}
	for _, n := range []string{"create_grant", "update_grant", "withdraw_grant", "revoke_grant", "close_grant", "add_grant_key", "update_grant_key", "revoke_grant_key", "delete_grant_key"} {
		disc := sha256.Sum256([]byte("global:" + n))
		names[string(disc[:8])] = n
	}
	run := func(args ...string) (string, []string) {
		t.Helper()
		out, err := runCLI(t, config, append([]string{"grant"}, args...)...)
		if err != nil {
			t.Fatalf("grant %v: %v\n%s", args, err, out)
		}
		var calls []string
		for _, tx := range c.takeSent() {
			if tx.Message.AccountKeys[0] != owner {
				t.Errorf("grant %v: %s pays, not the wallet", args, tx.Message.AccountKeys[0])
			}
			for _, ix := range tx.Message.Instructions {
				u64 := func(at int) uint64 { return binary.LittleEndian.Uint64(ix.Data[at:]) }
				switch tx.Message.AccountKeys[ix.ProgramIDIndex] {
				case solana.SystemProgramID:
					calls = append(calls, fmt.Sprintf("lamports %d", u64(4)))
				case solana.TokenProgramID:
					calls = append(calls, fmt.Sprintf("usdc %d", u64(1)))
				case c.d.Program:
					call := names[string(ix.Data[:8])]
					if call == "withdraw_grant" {
						call += fmt.Sprintf(" %d %d", u64(8), u64(16))
					}
					calls = append(calls, call)
				}
			}
		}
		return out, calls
	}

	out, sent := run("list")
	wantOutput(t, out, []string{id.String(), "0.900000 USDC", "never"}, nil)
	wantCalls(t, sent)
	out, _ = run("show", id.String())
	wantOutput(t, out, []string{"storage for 1 more", agent.String(), "0 of 5"}, nil)

	slot := solanaRent(zsescrow.TicketSize)
	out, sent = run("create", "--usdc", "20", "--slots", "1", "--expires", "never", "--yes")
	wantCalls(t, sent, "create_grant", "usdc 20000000", fmt.Sprintf("lamports %d", slot))
	wantOutput(t, out, []string{"a grant of 20.000000 USDC", "until forever\n", " SOL for the grant", "✔ created spending grant "}, []string{"ALGO"})
	if _, err := runCLI(t, config, "grant", "create", "--usdc", "50.000001"); err == nil || !strings.Contains(err.Error(), "holds 50.000000 USDC, and this needs 50.000001 USDC") || len(c.takeSent()) != 0 {
		t.Errorf("create for more USDC than the wallet holds: %v", err)
	}

	out, sent = run("key", "add", id.String(), "--total-limit", "5")
	wantCalls(t, sent, "add_grant_key")
	if tok := printedToken(t, out); tok.GrantID() != id.String() || !strings.Contains(out, "agent key:    "+tok.Address()+"\n") {
		t.Errorf("the token is %s's, on grant %s:\n%s", tok.Address(), tok.GrantID(), out)
	}
	_, sent = run("key", "update", id.String(), agent.String(), "--expires", "12h")
	wantCalls(t, sent, "update_grant_key")
	_, sent = run("key", "revoke", id.String(), agent.String())
	wantCalls(t, sent, "revoke_grant_key")
	_, sent = run("fund", id.String(), "--usdc", "1", "--slots", "2", "--yes")
	wantCalls(t, sent, "usdc 1000000", fmt.Sprintf("lamports %d", 2*slot))
	_, sent = run("revoke", id.String(), "--yes")
	wantCalls(t, sent, "revoke_grant", fmt.Sprintf("withdraw_grant 900000 %d", slot))
	_, sent = run("close", id.String(), "--yes")
	wantCalls(t, sent, "delete_grant_key", "close_grant")

	// A ticket opened while the question waited refuses the close, before it is
	// sent or once it landed. Nothing changed, so it isn't one to look up, and
	// that needs no read to tell.
	open := fmt.Sprintf(`{"InstructionError":[0,{"Custom":%d}]}`, zsescrow.ErrKeyHasOpenTickets)
	for name, set := range map[string]func(){
		"preflight":                func() { c.refuse = `{"err":` + open + `}` },
		"landed":                   func() { c.txErr = json.RawMessage(open) },
		"landed, and no reads now": func() { c.txErr, c.blind = json.RawMessage(open), true },
	} {
		set()
		_, err := runCLI(t, config, "grant", "close", id.String(), "--yes")
		if err == nil || !strings.Contains(err.Error(), "tickets are still open") || !strings.Contains(err.Error(), "zs-proxy grant recover "+id.String()+" --all") ||
			strings.Contains(err.Error(), "wait two minutes") || strings.Contains(err.Error(), "revoked") || strings.Contains(err.Error(), "may have worked") {
			t.Errorf("close with a ticket opened since, %s: %v", name, err)
		}
		c.refuse, c.txErr, c.blind = "", nil, false
		c.takeSent()
	}

	// The wallet's account has rent of its own to keep, so holding the key's and
	// a fee isn't enough.
	keyRent := solanaRent(zsescrow.GrantKeySize)
	for _, holds := range []uint64{0, keyRent + solanaRent(0)} {
		c.accounts[owner] = solanaAccount{lamports: holds}
		if _, err := runCLI(t, config, "grant", "key", "add", id.String()); err == nil || !strings.Contains(err.Error(), "SOL to spare") || len(c.takeSent()) != 0 {
			t.Errorf("key add with %d lamports, none over the rents: %v", holds, err)
		}
	}
	c.accounts[owner] = solanaAccount{lamports: keyRent + solanaRent(0) + 5_000}
	_, sent = run("key", "add", id.String())
	wantCalls(t, sent, "add_grant_key")

	// Solana stores "never" as the largest int64, so a key that never expires
	// doesn't stop before a grant that never does.
	extend := func(keyExpires int64) string {
		t.Helper()
		hour := time.Now().Add(time.Hour).Unix()
		put(t, c, id, 0, &zsescrow.Grant{Version: zsescrow.AccountVersion, Status: zsescrow.GrantActive, Owner: owner, ID: 1,
			KeyCount: 1, ExpiresAt: hour, DailyLimit: 5_000_000}, zsescrow.DecodeGrant)
		put(t, c, c.d.GrantKey(id, agent), 0, &zsescrow.GrantKey{Version: zsescrow.AccountVersion, Status: zsescrow.GrantActive, Grant: id, Agent: agent,
			ExpiresAt: cmp.Or(keyExpires, hour), MaxPerTicket: 100_000, DailyLimit: math.MaxUint64, TotalLimit: math.MaxUint64, MaxOpenTickets: 5}, zsescrow.DecodeGrantKey)
		out, sent := run("update", id.String(), "--expires", "never")
		wantCalls(t, sent, "update_grant")
		return out
	}
	wantOutput(t, extend(math.MaxInt64), []string{"until forever"}, []string{"stop sooner"})
	wantOutput(t, extend(0), []string{"1 key(s) on it stop sooner"}, nil)

	// What a failed transaction leaves to do: nothing when the RPC refused it.
	fund := func() error {
		out, err := runCLI(t, config, "grant", "fund", id.String(), "--usdc", "1", "--yes")
		if err == nil || strings.Contains(out, "✔") {
			t.Errorf("fund: %v\n%s", err, out)
			return errors.New("")
		}
		return err
	}
	c.accounts[owner] = solanaAccount{lamports: 1_000_000_000}
	c.refuse = `{"err":"InsufficientFundsForFee"}`
	if err := fund(); strings.Contains(err.Error(), "→") || len(c.takeSent()) != 0 {
		t.Errorf("refused: %v; want the RPC's answer alone", err)
	}
	c.refuse = ""
	for name, set := range map[string]func(){
		"failed":          func() { c.txErr = json.RawMessage(`{"InstructionError":[0,{"Custom":1}]}`) },
		"never confirmed": func() { c.unseen = true },
	} {
		c.txErr, c.unseen = nil, false
		set()
		err := fund()
		sig := c.takeSent()[0].Signatures[0].String()
		if !strings.Contains(err.Error(), sig) || !strings.Contains(err.Error(), "→ wait two minutes, then look that transaction up") {
			t.Errorf("%s: %v; want transaction %s and what to do", name, err, sig)
		}
	}
}

func TestParseExpiry(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		in      string
		want    time.Time
		wantErr string
	}{
		{in: "30d", want: now.AddDate(0, 0, 30)},
		{in: "12h", want: now.Add(12 * time.Hour)},
		{in: "1h30m", want: now.Add(90 * time.Minute)},
		{in: "2027-01-31", want: time.Date(2027, 1, 31, 0, 0, 0, 0, time.UTC)},
		{in: "2027-01-31T06:00:00-05:00", want: time.Date(2027, 1, 31, 11, 0, 0, 0, time.UTC)},
		{in: "0d", wantErr: "has passed"},
		{in: "-1h", wantErr: "has passed"},
		{in: "2026-12-23", wantErr: "has passed"},
		{in: "-3d", wantErr: "not a number of days"},
		{in: "99999999d", wantErr: "not a number of days"},
		{in: "30", wantErr: "not a time from now"},
		{in: "soon", wantErr: "not a time from now"},
	} {
		got, err := parseExpiry(tc.in, now)
		if tc.wantErr != "" {
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("%q = %d, %v; want an error containing %q", tc.in, got, err, tc.wantErr)
			}
			continue
		}
		if err != nil || got != uint64(tc.want.Unix()) {
			t.Errorf("%q = %d, %v; want %d", tc.in, got, err, tc.want.Unix())
		}
	}
	if got, err := parseExpiry("never", now); err != nil || got != math.MaxUint64 {
		t.Errorf("never = %d, %v", got, err)
	}
}

func TestParseOperators(t *testing.T) {
	for in, want := range map[string][grant.MaxOperators]uint64{
		"any": {}, "3": {3}, "3,7": {3, 7}, " 3 , 7 ": {3, 7}, "1,2,3,4,5,6,7,8": {1, 2, 3, 4, 5, 6, 7, 8},
	} {
		if got, err := parseOperators(in); err != nil || got != want {
			t.Errorf("%q = %v, %v; want %v", in, got, err, want)
		}
	}
	// 0 is an empty slot, and a grant with only those pays anyone.
	for _, in := range []string{"0", "3,0", "3,", "-1", "three", "1,2,3,4,5,6,7,8,9"} {
		if got, err := parseOperators(in); err == nil {
			t.Errorf("%q = %v, want an error", in, got)
		}
	}
}
