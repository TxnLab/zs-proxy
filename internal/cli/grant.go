/*
 * Copyright (c) 2026. TxnLab Inc.
 */

package cli

import (
	"context"
	"fmt"
	"io"
	"math"
	"slices"
	"time"

	"github.com/TxnLab/zerosignal/go/escrow"
	"github.com/TxnLab/zerosignal/go/grant"
	"github.com/TxnLab/zerosignal/go/solana"
	"github.com/TxnLab/zerosignal/go/solana/rpc"
	sdkwallet "github.com/TxnLab/zerosignal/go/wallet"

	"github.com/TxnLab/zs-proxy/internal/app"
	"github.com/TxnLab/zs-proxy/internal/config"
)

// Paying from a spending grant: ZS_GRANT_TOKEN, or zs.grant_id beside a key of
// the agent's own. The payer is then an agent key, which usually comes from the
// environment of a machine with no wallet, and it holds nothing: the grant's
// owner funds the grant and lists the key on it.

func onGrant(cfg *config.Config) bool { return cfg.Zs.GrantID != "" }

// payerAddr is the address that pays on cfg's rail: the wallet's, or on a
// grant the agent key's, chosen as the daemon chooses it. A lone wallet
// answers without being unlocked.
func payerAddr(ctx context.Context, cfg *config.Config) (string, error) {
	if onGrant(cfg) {
		if cfg.Zs.ProxyPayerAddr != "" {
			return cfg.Zs.ProxyPayerAddr, nil
		}
		if hasEnvKey() {
			keys, err := payerKeyOptions(ctx, cfg)
			if err != nil {
				return "", err
			}
			return choosePayer(cfg, keys)
		}
	}
	meta, err := defaultMetadata()
	if err != nil {
		return "", err
	}
	return payerAddress(cfg, meta)
}

// choosePayer is app.Run's choice of the paying address among keys.
func choosePayer(cfg *config.Config, keys app.Options) (string, error) {
	want := cfg.Zs.ProxyPayerAddr
	if cfg.OnSolana() {
		return sdkwallet.ChooseSolanaPayer(want, keys.SolanaKeys)
	}
	return sdkwallet.ChoosePayer(want, keys.Keystore)
}

// refuseOnGrant stops a command that moves the payer's own funds, which on a
// grant would sign for an agent key that has none.
func (f *proxyFlags) refuseOnGrant() error {
	cfg, err := f.resolveConfig()
	if err != nil {
		return err
	}
	if !onGrant(cfg) {
		return nil
	}
	set, empty := "zs.grant_id", "PROXY_ZS_GRANT_ID"
	if cfg.Zs.GrantToken != nil {
		set, empty = config.EnvGrantToken, config.EnvGrantToken
	}
	if cfg.Zs.FeePayerAddr != "" {
		// Validation refuses a fee payer with no grant to serve.
		empty += " and PROXY_ZS_FEE_PAYER_ADDR"
	}
	return fmt.Errorf("%s is set, so spending grant %s pays and its owner funds it; this command is for a wallet's own funds. "+
		"To run it for the wallet on this machine, set %s to an empty value", set, cfg.Zs.GrantID, empty)
}

// checkGrantKeys is the doctor's look at the keys an agent on a grant signs
// with, by the rules `proxy start` refuses them by. The address is the agent's,
// which the chain checks can still judge when its key isn't loaded.
func checkGrantKeys(ctx context.Context, out io.Writer, cfg *config.Config) (agent string, ok bool) {
	agent = cfg.Zs.ProxyPayerAddr
	keys, err := payerKeyOptions(ctx, cfg)
	if err != nil {
		check(out, false, "agent key loads", errMsg(err))
		return agent, agent != ""
	}
	chosen, err := choosePayer(cfg, keys)
	check(out, err == nil, "agent key loads", errMsg(err))
	if err == nil {
		agent = chosen
	}
	if cfg.Zs.FeePayerAddr != "" {
		err := app.CheckFeePayer(cfg, keys)
		check(out, err == nil, "fee payer key loads", errMsg(err))
	}
	return agent, agent != ""
}

// grantView is a grant and one agent's key on it, as read now. A nil record is
// one that isn't on chain.
type grantView struct {
	id, agent string
	grant     *grant.Grant
	key       *grant.Key
	decimals  uint8
	solana    *solanaEnv // what read it, nil on Algorand
}

func readGrant(ctx context.Context, cfg *config.Config, agent string) (grantView, error) {
	v := grantView{id: cfg.Zs.GrantID, agent: agent}
	if cfg.OnSolana() {
		e, err := newSolanaRuntime(ctx, cfg, agent)
		if err != nil {
			return v, err
		}
		account, err := solana.ParsePublicKey(v.id)
		if err != nil {
			return v, err
		}
		v.decimals, v.solana = e.conf.USDCDecimals, e
		v.grant, v.key, err = rpc.ReadGrant(ctx, e.rpc, e.d, account, e.payer, rpc.Confirmed)
		return v, err
	}
	id, err := escrow.ParseGrantID(v.id)
	if err != nil {
		return v, err
	}
	ec, err := newReadOnlyEscrow(ctx, cfg)
	if err != nil {
		return v, err
	}
	// The app's own address is the simulate's sender: one from the agent's
	// account, which holds nothing, fails for its fee.
	if err := ec.RefreshConfig(ctx, ec.AppAddr.String()); err != nil {
		return v, err
	}
	if !ec.HasGrants {
		return v, fmt.Errorf("escrow app %d has no spending grants", ec.AppID)
	}
	v.decimals = 6
	v.grant, v.key, err = ec.ReadGrant(ctx, id, agent)
	return v, err
}

// refusal is why the grant pays for no ticket at all at now, Allowed when it
// would for one.
func (v grantView) refusal(now time.Time) grant.Reason {
	return grant.CheckAnyTicket(v.grant, v.key, uint64(now.Unix()))
}

// runGrantStatus is status for an agent key on a grant, on either rail.
func runGrantStatus(ctx context.Context, out io.Writer, cfg *config.Config) error {
	agent, err := payerAddr(ctx, cfg)
	if err != nil {
		return err
	}
	v, err := readGrant(ctx, cfg, agent)
	if err != nil {
		return fmt.Errorf("read spending grant %s: %w", v.id, err)
	}
	printGrant(out, v, cfg.NetworkName(), time.Now())
	if v.key != nil && v.key.OpenTickets > 0 {
		if v.solana != nil {
			printSolanaStuckTicketNote(ctx, out, v.solana)
		} else {
			printStuckTicketNote(ctx, out, cfg, agent)
		}
	}
	printSpendPosture(out, cfg)
	return nil
}

// printGrant is status's account of who pays, in place of the balances and the
// ticket pool of a wallet that pays for itself.
func printGrant(out io.Writer, v grantView, network string, now time.Time) {
	usdc := func(amount uint64) string { return tokenUnits(amount, v.decimals, "USDC") }
	fmt.Fprintf(out, "address:  %s (agent key)\n", v.agent)
	fmt.Fprintf(out, "network:  %s\n", network)
	if v.grant == nil {
		fmt.Fprintf(out, "grant:    %s\n", v.id)
	} else {
		g := v.grant
		fmt.Fprintf(out, "grant:    %s — holds %s and backs %d more ticket(s)\n", v.id, usdc(g.Balance), g.FreeSlots)
		if g.DailyLimit != math.MaxUint64 {
			fmt.Fprintf(out, "today:    %s of %s spent by all its keys\n", usdc(g.SpentToday(uint64(now.Unix()))), usdc(g.DailyLimit))
		}
	}
	if k := v.key; k != nil {
		fmt.Fprintf(out, "key:      %s%s spent, %d%s ticket(s) open\n",
			usdc(k.TotalSpent), limitText(k.TotalLimit, " of "+usdc(k.TotalLimit), ""),
			k.OpenTickets, limitText(k.MaxOpenTickets, fmt.Sprintf(" of %d", k.MaxOpenTickets), ""))
		fmt.Fprintf(out, "limits:   %s, %s, until %s\n",
			limitText(k.MaxPerTicket, usdc(k.MaxPerTicket)+" a ticket", "any amount a ticket"),
			limitText(k.DailyLimit, fmt.Sprintf("%s a day (%s used)", usdc(k.DailyLimit), usdc(k.SpentToday(uint64(now.Unix())))), "any amount a day"),
			unixDate(k.ExpiresAt))
	}
	if r := v.refusal(now); r != grant.Allowed {
		fmt.Fprintf(out, "ready:    no — %s (%s)\n", r.Text(), r)
		return
	}
	fmt.Fprintln(out, "ready:    yes")
}

// limitText is limited, or unlimited for a limit the owner lifted. The contract
// refuses a limit of 0, so an owner who wants none sets the largest number.
func limitText(n uint64, limited, unlimited string) string {
	if n == math.MaxUint64 {
		return unlimited
	}
	return limited
}

const forever = "forever"

// unixDate is an expiry on chain, which an owner may set past any calendar, to
// follow "until".
func unixDate(sec uint64) string {
	const lastDate = 253_402_300_799 // 9999-12-31T23:59:59Z
	if sec > lastDate {
		return forever
	}
	return time.Unix(int64(sec), 0).UTC().Format("2006-01-02 15:04 UTC")
}

// grantWarnTimeout is how long startup waits to say what the grant lacks. A test
// shortens it.
var grantWarnTimeout = 10 * time.Second

// warnIfGrantRefuses says at startup what warnIfUnfunded says of a wallet: the
// proxy comes up, and what its requests lack. A read that fails stays quiet,
// since each request reads the grant again.
func warnIfGrantRefuses(ctx context.Context, out io.Writer, cfg *config.Config, keys app.Options) {
	agent, err := choosePayer(cfg, keys)
	if err != nil {
		return // app.Run refuses it
	}
	// The transport retries an endpoint that is down for minutes, and the proxy
	// waits for this.
	ctx, cancel := context.WithTimeout(ctx, grantWarnTimeout)
	defer cancel()
	v, err := readGrant(ctx, cfg, agent)
	if err != nil {
		return
	}
	printGrantRefusal(out, v, time.Now())
}

func printGrantRefusal(out io.Writer, v grantView, now time.Time) {
	r := v.refusal(now)
	if r == grant.Allowed {
		return
	}
	fmt.Fprintf(out, "⚠ spending grant %s won't pay for agent key %s — coming up anyway; inference returns %s until it will:\n", v.id, v.agent, r)
	fmt.Fprintf(out, "  • %s\n", r.Text())
}

// walletTickets are the views a wallet paid for itself. An address can also
// have tickets a grant paid for, as an agent key now or once: those are in no
// pool of its own, so they don't hold it open and its counter leaves them out.
func walletTickets(views []ticketView) []ticketView {
	return slices.DeleteFunc(slices.Clone(views), func(v ticketView) bool { return v.rec.GrantID != 0 })
}

// solanaWalletTickets is walletTickets on Solana.
func solanaWalletTickets(views []solanaTicketView) []solanaTicketView {
	return slices.DeleteFunc(slices.Clone(views), func(v solanaTicketView) bool { return !v.grant.IsZero() })
}

// grantFrozenNote is what `tickets` says of an agent key's disputed tickets.
func grantFrozenNote(n int) string {
	return fmt.Sprintf("%d frozen (disputed) — waiting for the protocol admin's resolution, which splits the escrow\n"+
		"between the operator and the spending grant. Until then each keeps its USDC and its place on the grant.\n", n)
}

// agentFeeHint follows a refund or lapse an agent couldn't pay the fee of.
func agentFeeHint(coin string) string {
	return fmt.Sprintf("set zs.fee_payer_addr to another loaded key that holds %s, or leave the ticket: "+
		"the node or the grant's owner can end it, and its money goes back to the grant", coin)
}
