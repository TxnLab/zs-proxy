/*
 * Copyright (c) 2026. TxnLab Inc.
 */

package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/algorand/go-algorand-sdk/v2/transaction"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/TxnLab/zerosignal/go/algo"
	"github.com/TxnLab/zerosignal/go/escrow"
	"github.com/TxnLab/zerosignal/go/grant"
	"github.com/TxnLab/zerosignal/go/solana/rpc"
	"github.com/TxnLab/zerosignal/go/zs"

	"github.com/TxnLab/zs-proxy/internal/account"
	"github.com/TxnLab/zs-proxy/internal/app"
	"github.com/TxnLab/zs-proxy/internal/config"
)

// `zs-proxy grant`, the owner's side of a spending grant: this wallet makes and
// funds grants and adds the agent keys that spend from them. zs.GrantOwner
// checks and sends each call on either rail. These commands read what the owner
// typed, say what will move before it does, and name the step that comes next.

func newGrantCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "grant",
		Short: "Make spending grants, which let agents pay from this wallet's USDC",
		Long: "A spending grant is USDC this wallet sets aside for other keys to spend: a CI\n" +
			"job's, a server's, any agent's. Each key you add to it has its own limits, and\n" +
			"needs no money of its own. You can revoke one key at any time, or the whole\n" +
			"grant, which returns what wasn't spent to this wallet.\n\n" +
			"  zs-proxy grant create --usdc 20 --expires 30d   make a grant\n" +
			"  zs-proxy grant key add 42 --daily-limit 2       make an agent's key on it\n" +
			"  zs-proxy grant key list 42                      see what each key has spent\n\n" +
			"The second prints a grant token, one string that is all the agent needs: it\n" +
			"runs zs-proxy with the token in ZS_GRANT_TOKEN.",
	}
	key := &cobra.Command{
		Use:   "key",
		Short: "Add, list, change and remove a grant's agent keys",
	}
	key.AddCommand(newGrantKeyAddCmd(), newGrantKeyListCmd(), newGrantKeyUpdateCmd(), newGrantKeyRevokeCmd(), newGrantKeyDeleteCmd())
	cmd.AddCommand(newGrantCreateCmd(), newGrantListCmd(), newGrantShowCmd(), newGrantFundCmd(), newGrantUpdateCmd(),
		newGrantWithdrawCmd(), newGrantRevokeCmd(), newGrantCloseCmd(), newGrantTicketsCmd(), newGrantRecoverCmd(), key)
	return cmd
}

// grantOwnerEnv is what the grant commands share on either rail.
type grantOwnerEnv struct {
	*zs.GrantOwner
	cfg      *config.Config
	decimals uint8
	coin     func(uint64) string // renders µALGO or lamports
	// spendable is what the wallet can send: USDC, and ALGO or SOL.
	spendable func(context.Context) (usdc, coin uint64, err error)
	// takesUSDC refuses when the wallet can't be sent USDC, which reverts the
	// call that returns a grant's. Always nil on Solana, where that call makes
	// the wallet's token account if it has none.
	takesUSDC func(context.Context) error
}

// openGrants is the wallet as a grant owner. sign unlocks its key; without it
// the owner only reads.
func (f *proxyFlags) openGrants(ctx context.Context, sign bool) (*grantOwnerEnv, error) {
	if err := f.refuseOnGrant(); err != nil {
		return nil, err
	}
	e, err := f.solanaRuntime(ctx)
	if err != nil {
		return nil, err
	}
	if e != nil {
		return openSolanaGrants(ctx, e, sign)
	}
	rt, err := f.openRuntime(ctx)
	if err != nil {
		return nil, err
	}
	ec, err := newReadOnlyEscrow(ctx, rt.cfg)
	if err != nil {
		return nil, err
	}
	// The app's address pays the simulate's fee, so an empty wallet can still
	// look at its grants.
	if err := ec.RefreshConfig(ctx, ec.AppAddr.String()); err != nil {
		return nil, fmt.Errorf("load escrow config: %w", err)
	}
	var signer transaction.TransactionSigner
	if sign {
		ks, err := buildKeystore(ctx, rt.cfg)
		if err != nil {
			return nil, err
		}
		if !ks.HasAccount(rt.payer) {
			return nil, fmt.Errorf("no key for the wallet's address %s is loaded", rt.payer)
		}
		signer = algo.SignWithAccountForATC(ks, rt.payer)
	}
	owner, err := zs.NewGrantOwner(ec, rt.payer, signer)
	if err != nil {
		return nil, err
	}
	return &grantOwnerEnv{
		GrantOwner: owner, cfg: rt.cfg, decimals: 6, coin: microAlgos,
		spendable: func(ctx context.Context) (uint64, uint64, error) {
			info, err := account.Read(ctx, rt.algc, rt.payer, rt.usdc)
			return info.USDC, info.Spendable(), err
		},
		takesUSDC: func(ctx context.Context) error {
			info, err := account.Read(ctx, rt.algc, rt.payer, rt.usdc)
			switch {
			case err != nil:
				return fmt.Errorf("read the wallet's balance: %w", err)
			case !info.OptedInUSDC:
				return errors.New("the wallet isn't opted in to USDC, so the grant can't return any\n  → `zs-proxy wallet opt-in`, then run this again")
			}
			return nil
		},
	}, nil
}

func openSolanaGrants(ctx context.Context, e *solanaEnv, sign bool) (*grantOwnerEnv, error) {
	conf := zs.SolanaGrantOwnerConfig{RPC: e.rpc, Deployment: e.d, Owner: e.payer}
	if sign {
		sk, err := buildSolanaKeystore(ctx, e.cfg)
		if err != nil {
			return nil, err
		}
		if !sk.HasAccount(e.payer.String()) {
			return nil, fmt.Errorf("no key for the wallet's Solana address %s is loaded", e.payer)
		}
		conf.Signer = sk.Signer(e.payer.String())
	}
	owner, err := zs.NewSolanaGrantOwner(conf)
	if err != nil {
		return nil, err
	}
	return &grantOwnerEnv{
		GrantOwner: owner, cfg: e.cfg, decimals: e.conf.USDCDecimals, coin: lamportsSOL,
		spendable: func(ctx context.Context) (uint64, uint64, error) {
			info, err := e.read(ctx)
			if err != nil {
				return 0, 0, err
			}
			// A transaction may not leave its payer with less than an empty
			// account's rent, short of nothing at all.
			keep, err := e.rpc.GetMinimumBalanceForRentExemption(ctx, 0, rpc.Confirmed)
			return info.usdc, info.lamports - min(info.lamports, keep), err
		},
		takesUSDC: func(context.Context) error { return nil },
	}, nil
}

func (e *grantOwnerEnv) usdc(v uint64) string { return tokenUnits(v, e.decimals, "USDC") }

// money is what moves, leaving out a coin there is none of.
func (e *grantOwnerEnv) money(usdc, coin uint64) string {
	switch {
	case coin == 0:
		return e.usdc(usdc)
	case usdc == 0:
		return e.coin(coin)
	}
	return e.usdc(usdc) + " and " + e.coin(coin)
}

// covers refuses to send what the wallet doesn't hold, which either chain would
// refuse in its own words. The fee comes on top, so coin has to leave some.
func (e *grantOwnerEnv) covers(ctx context.Context, usdc, coin uint64) error {
	haveUSDC, haveCoin, err := e.spendable(ctx)
	switch {
	case err != nil:
		return fmt.Errorf("read the wallet's balance: %w", err)
	case usdc > haveUSDC:
		return fmt.Errorf("the wallet holds %s, and this needs %s", e.usdc(haveUSDC), e.usdc(usdc))
	case coin >= haveCoin:
		return fmt.Errorf("the wallet has %s to spare, and this needs %s and a network fee", e.coin(haveCoin), e.coin(coin))
	}
	return nil
}

// sentError adds next, what to do about a call that went out, or may have, and
// then failed or was never seen to confirm. txid is empty for one that didn't.
func sentError(txid string, err error, next string) error {
	if err == nil || txid == "" {
		return err
	}
	return fmt.Errorf("%w\n  → %s", err, next)
}

// settled is how long a call still on its way can take to land, so that a look
// which finds nothing is final. Both rails' transactions expire well within it.
const settled = "wait two minutes, then "

// lookFirst is sentError's next for a call that may already have done its work
// on id.
func lookFirst(id string) string {
	return fmt.Sprintf(settled+"see what `zs-proxy grant show %s` says before you run this again", id)
}

// movedMoney is sentError's next for a call that moves money each time it is
// run. The grant's balance can't tell whether it did, since its agents move that
// too.
func movedMoney(again string) string {
	return settled + "look that transaction up in a block explorer. Run this again, which would " + again + " as much again, only if it isn't there or it failed"
}

// ---- what the owner types --------------------------------------------------

func (e *grantOwnerEnv) parseUSDC(s string) (uint64, error) {
	return exactUnits(s, "USDC", e.decimals, "its smallest unit")
}

const noLimit = "none"

// parseLimit reads a limit in USDC. "none" is the largest number, which is how
// the contracts spell it: they refuse 0, which could mean either extreme.
func (e *grantOwnerEnv) parseLimit(flag, s string) (uint64, error) {
	if s == noLimit {
		return math.MaxUint64, nil
	}
	v, err := e.parseUSDC(s)
	if err == nil && v == 0 {
		err = errors.New(`0 would allow nothing; "none" is no limit`)
	}
	if err != nil {
		return 0, fmt.Errorf("--%s: %w", flag, err)
	}
	return v, nil
}

func parseOpenLimit(flag, s string) (uint64, error) {
	if s == noLimit {
		return math.MaxUint64, nil
	}
	n, err := strconv.ParseUint(s, 10, 64)
	if err != nil || n == 0 {
		return 0, fmt.Errorf(`--%s: %q is not a number of tickets above 0, or "none" for no limit`, flag, s)
	}
	return n, nil
}

// parseExpiry reads how long from now, a date, or "never".
func parseExpiry(s string, now time.Time) (uint64, error) {
	if s == "never" {
		return math.MaxUint64, nil
	}
	var at time.Time
	if days, ok := strings.CutSuffix(s, "d"); ok {
		// Atoi's range would let a count wrap the calendar.
		n, err := strconv.ParseUint(days, 10, 16)
		if err != nil {
			return 0, fmt.Errorf("--expires: %q is not a number of days", s)
		}
		at = now.AddDate(0, 0, int(n))
	} else if d, err := time.ParseDuration(s); err == nil {
		at = now.Add(d)
	} else if at, err = time.Parse(time.DateOnly, s); err != nil {
		if at, err = time.Parse(time.RFC3339, s); err != nil {
			return 0, fmt.Errorf(`--expires: %q is not a time from now (30d, 12h), a date (2027-01-31, or 2027-01-31T12:00:00Z), or "never"`, s)
		}
	}
	if !at.After(now) {
		return 0, fmt.Errorf("--expires: %s has passed", at.UTC().Format(time.RFC3339))
	}
	return uint64(at.Unix()), nil
}

const anyOperator = "any"

func parseOperators(s string) (ids [grant.MaxOperators]uint64, err error) {
	if s == anyOperator {
		return ids, nil
	}
	parts := strings.Split(s, ",")
	if len(parts) > len(ids) {
		return ids, fmt.Errorf("--operators: a grant approves at most %d, not %d", len(ids), len(parts))
	}
	for i, p := range parts {
		// 0 is an empty slot, and all empty approves everyone.
		if ids[i], err = strconv.ParseUint(strings.TrimSpace(p), 10, 64); err != nil || ids[i] == 0 {
			return ids, fmt.Errorf(`--operators: %q is not an operator id; give ids such as 3,7, or "any"`, strings.TrimSpace(p))
		}
	}
	return ids, nil
}

// grantTermFlags are what an owner sets on a grant.
type grantTermFlags struct{ expires, daily, operators string }

func (t *grantTermFlags) bind(cmd *cobra.Command, expires, daily, operators string) {
	fl := cmd.Flags()
	fl.StringVar(&t.expires, "expires", expires, `when the grant stops paying: 30d, 12h, a date, or "never"`)
	fl.StringVar(&t.daily, "daily-limit", daily, `the most USDC all its keys can spend in 24 hours, or "none"`)
	fl.StringVar(&t.operators, "operators", operators, `the operator ids it may pay, such as 3,7, or "any"`)
}

// apply sets on t what the owner gave; an empty flag keeps what t has.
func (f *grantTermFlags) apply(e *grantOwnerEnv, t *grant.Terms) (err error) {
	if f.expires != "" {
		if t.ExpiresAt, err = parseExpiry(f.expires, time.Now()); err != nil {
			return err
		}
	}
	if f.daily != "" {
		if t.DailyLimit, err = e.parseLimit("daily-limit", f.daily); err != nil {
			return err
		}
	}
	if f.operators != "" {
		t.Operators, err = parseOperators(f.operators)
	}
	return err
}

// grantLimitFlags are what an owner sets on an agent key.
type grantLimitFlags struct{ expires, ticket, daily, total, open string }

func (l *grantLimitFlags) bind(cmd *cobra.Command, expires, limit, open string) {
	fl := cmd.Flags()
	fl.StringVar(&l.expires, "expires", "", `when the key stops working: 30d, 12h, a date, or "never"`+expires)
	fl.StringVar(&l.ticket, "ticket-limit", limit, `the most USDC one request can lock, or "none"`)
	fl.StringVar(&l.daily, "daily-limit", limit, `the most USDC it can spend in 24 hours, or "none"`)
	fl.StringVar(&l.total, "total-limit", limit, `the most USDC it can ever spend, or "none"`)
	fl.StringVar(&l.open, "max-open", open, `how many requests it can have open at once, or "none"`)
}

func (f *grantLimitFlags) apply(e *grantOwnerEnv, l *grant.Limits) (err error) {
	if f.expires != "" {
		if l.ExpiresAt, err = parseExpiry(f.expires, time.Now()); err != nil {
			return err
		}
	}
	for _, x := range []struct {
		flag, value string
		into        *uint64
	}{{"ticket-limit", f.ticket, &l.MaxPerTicket}, {"daily-limit", f.daily, &l.DailyLimit}, {"total-limit", f.total, &l.TotalLimit}} {
		if x.value == "" {
			continue
		}
		if *x.into, err = e.parseLimit(x.flag, x.value); err != nil {
			return err
		}
	}
	if f.open != "" {
		l.MaxOpenTickets, err = parseOpenLimit("max-open", f.open)
	}
	return err
}

// parseGrantSlots is parseSlots where none is an answer.
func parseGrantSlots(n uint64) error {
	if n > maxConcurrentSlots {
		return fmt.Errorf("--slots %d is above the maximum of %d", n, maxConcurrentSlots)
	}
	return nil
}

// ---- what a grant holds ----------------------------------------------------

func recordState(active bool, expiresAt uint64, now time.Time) string {
	switch {
	case !active:
		return "revoked"
	case expiresAt <= uint64(now.Unix()):
		return "expired"
	}
	return "active"
}

func operatorsText(ids [grant.MaxOperators]uint64) string {
	var out []string
	for _, id := range ids {
		if id != 0 {
			out = append(out, strconv.FormatUint(id, 10))
		}
	}
	if len(out) == 0 {
		return anyOperator
	}
	return strings.Join(out, ", ")
}

func (e *grantOwnerEnv) limit(v uint64) string { return limitText(v, e.usdc(v), noLimit) }

// expiresText is unixDate where it stands alone, in the word --expires takes.
func expiresText(sec uint64) string {
	if s := unixDate(sec); s != forever {
		return s
	}
	return "never"
}

// fact is one labelled line under what a command shows or did.
type fact struct{ label, value string }

func printFacts(out io.Writer, facts ...fact) {
	for _, f := range facts {
		fmt.Fprintf(out, "  %-14s%s\n", f.label+":", f.value)
	}
}

// done says what a call that landed did. Its transaction id has a line and a
// label of its own: on Algorand one reads like an address.
func done(out io.Writer, txid, what string, facts ...fact) {
	fmt.Fprintf(out, "✔ %s\n", what)
	printFacts(out, facts...)
	printFacts(out, fact{"transaction", txid})
}

// termsText is what a grant pays, to follow "a grant paying".
func (e *grantOwnerEnv) termsText(t grant.Terms) string {
	at := "at operators " + operatorsText(t.Operators)
	if t.Operators == [grant.MaxOperators]uint64{} {
		at = "at any operator"
	}
	return fmt.Sprintf("%s a day, %s, until %s", limitText(t.DailyLimit, "at most "+e.usdc(t.DailyLimit), "any amount"), at, unixDate(t.ExpiresAt))
}

// spentOf is an amount against its limit.
func (e *grantOwnerEnv) spentOf(spent, limit uint64) string {
	return e.usdc(spent) + limitText(limit, " of "+e.usdc(limit), ", no limit")
}

func (e *grantOwnerEnv) printList(out io.Writer, gs []zs.OwnedGrant, now time.Time) error {
	if len(gs) == 0 {
		fmt.Fprintln(out, "this wallet has no spending grants — `zs-proxy grant create` makes one.")
		return nil
	}
	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "GRANT\tSTATE\tBALANCE\tKEYS\tOPEN TICKETS\tEXPIRES")
	for i := range gs {
		g := &gs[i]
		fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%d\t%s\n", g.ID, recordState(g.Active, g.ExpiresAt, now),
			e.usdc(g.Balance), len(g.Keys), g.OpenTickets, expiresText(g.ExpiresAt))
	}
	return tw.Flush()
}

func (e *grantOwnerEnv) printGrant(out io.Writer, g *zs.OwnedGrant, now time.Time) {
	fmt.Fprintf(out, "spending grant %s (%s)\n", g.ID, recordState(g.Active, g.ExpiresAt, now))
	printFacts(out,
		fact{"balance", e.usdc(g.Balance)},
		fact{"spent today", e.spentOf(g.SpentToday(uint64(now.Unix())), g.DailyLimit)},
		fact{"open tickets", fmt.Sprintf("%d, and storage for %d more (%s)", g.OpenTickets, g.FreeSlots, e.coin(g.FreeDeposit))},
		fact{"operators", operatorsText(g.Operators)},
		fact{"expires", expiresText(g.ExpiresAt)},
	)
	fmt.Fprintln(out)
	e.printKeys(out, g, now)
}

// printKeys is a block for each key, not a row: an address alone is most of a
// terminal's width, and has to be there whole to be copied into the commands
// that take one.
func (e *grantOwnerEnv) printKeys(out io.Writer, g *zs.OwnedGrant, now time.Time) {
	if len(g.Keys) == 0 {
		fmt.Fprintf(out, "no agent keys on spending grant %s — `zs-proxy grant key add %s` makes one\n", g.ID, g.ID)
		return
	}
	fmt.Fprintf(out, "%d agent key%s on spending grant %s\n", len(g.Keys), pluralS(len(g.Keys)), g.ID)
	for i := range g.Keys {
		k := &g.Keys[i]
		fmt.Fprintf(out, "\n%s (%s)\n", k.Agent, recordState(k.Active, k.ExpiresAt, now))
		printFacts(out,
			fact{"spent today", e.spentOf(k.SpentToday(uint64(now.Unix())), k.DailyLimit)},
			fact{"spent in all", e.spentOf(k.TotalSpent, k.TotalLimit)},
			fact{"ticket limit", e.limit(k.MaxPerTicket)},
			fact{"open tickets", fmt.Sprintf("%d%s", k.OpenTickets, limitText(k.MaxOpenTickets, fmt.Sprintf(" of %d", k.MaxOpenTickets), ", no limit"))},
			fact{"expires", expiresText(k.ExpiresAt)},
		)
	}
}

func pluralS(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

// limitFacts are a key's limits, each under its flag's name.
func (e *grantOwnerEnv) limitFacts(l grant.Limits) []fact {
	return []fact{
		{"ticket limit", e.limit(l.MaxPerTicket)},
		{"daily limit", e.limit(l.DailyLimit)},
		{"total limit", e.limit(l.TotalLimit)},
		{"max open", limitText(l.MaxOpenTickets, fmt.Sprintf("%d at once", l.MaxOpenTickets), noLimit)},
		{"expires", expiresText(l.ExpiresAt)},
	}
}

// ---- commands on a grant ---------------------------------------------------

// grantCmd is a command on a grant; without sign it only reads.
func grantCmd(use, short string, args cobra.PositionalArgs, sign bool, run func(cmd *cobra.Command, e *grantOwnerEnv, args []string) error) *cobra.Command {
	var f proxyFlags
	cmd := &cobra.Command{
		Use: use, Short: short, Args: noEmptyFlags(args), SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			e, err := f.openGrants(cmd.Context(), sign)
			if err != nil {
				return err
			}
			return run(cmd, e, args)
		},
	}
	f.bindCommon(cmd)
	return cmd
}

// noEmptyFlags is args, and that no flag was given an empty value. Empty means
// the flag wasn't given, so `--operators "$IDS"` with IDS unset would approve
// every operator.
func noEmptyFlags(args cobra.PositionalArgs) cobra.PositionalArgs {
	return func(cmd *cobra.Command, a []string) (err error) {
		cmd.Flags().Visit(func(fl *pflag.Flag) {
			if fl.Value.String() == "" && fl.Name != "config" && fl.Name != "network" {
				err = fmt.Errorf("--%s is empty: give it a value, or leave it out", fl.Name)
			}
		})
		if err != nil {
			return err
		}
		return args(cmd, a)
	}
}

// needing is args, and that ok holds of what was typed. cobra checks it before
// the command runs, so a missing flag doesn't unlock the wallet first.
func needing(args cobra.PositionalArgs, ok func(args []string) bool, otherwise string) cobra.PositionalArgs {
	return func(cmd *cobra.Command, a []string) error {
		if err := args(cmd, a); err != nil {
			return err
		}
		if !ok(a) {
			return errors.New(otherwise)
		}
		return nil
	}
}

func bindYes(cmd *cobra.Command, yes *bool) {
	cmd.Flags().BoolVarP(yes, "yes", "y", false, "skip the confirmation prompt")
}

var errAborted = errors.New("aborted")

func newGrantCreateCmd() *cobra.Command {
	var (
		t     grantTermFlags
		usdc  string
		slots uint64
		yes   bool
	)
	cmd := grantCmd("create", "Make a grant from this wallet's USDC", cobra.NoArgs, true, func(cmd *cobra.Command, e *grantOwnerEnv, _ []string) error {
		ctx, out := cmd.Context(), cmd.OutOrStdout()
		amount, err := e.parseUSDC(usdc)
		if err != nil {
			return err
		}
		var terms grant.Terms
		if err := errors.Join(parseGrantSlots(slots), t.apply(e, &terms)); err != nil {
			return err
		}
		costs, err := e.Costs(ctx)
		if err != nil {
			return err
		}
		deposit := slots * costs.Ticket
		fmt.Fprintf(out, "a grant of %s, paying %s\n", e.usdc(amount), e.termsText(terms))
		fmt.Fprintf(out, "storage: %s for the grant and %s for %d ticket(s) open at once, all returned when it closes\n",
			e.coin(costs.Grant), e.coin(deposit), slots)
		if err := e.covers(ctx, amount, costs.Grant+deposit); err != nil {
			return err
		}
		if !confirmYesNo(cmd, "Continue?", false, yes) {
			return errAborted
		}
		id, txid, err := e.Create(ctx, terms, amount, deposit)
		if err != nil {
			return sentError(txid, err, settled+"look for the grant in `zs-proxy grant list` before you run this again, which would make another")
		}
		done(out, txid, "created spending grant "+id)
		fmt.Fprintf(out, "\nnext: `zs-proxy grant key add %s` makes a key for an agent\n", id)
		return nil
	})
	t.bind(cmd, "30d", noLimit, anyOperator)
	cmd.Flags().StringVar(&usdc, "usdc", "", "the USDC to put in it")
	cmd.Flags().Uint64Var(&slots, "slots", zs.DefaultDepositSlots, "how many tickets to pay storage for at once")
	_ = cmd.MarkFlagRequired("usdc")
	bindYes(cmd, &yes)
	return cmd
}

func newGrantListCmd() *cobra.Command {
	return grantCmd("list", "List this wallet's grants", cobra.NoArgs, false, func(cmd *cobra.Command, e *grantOwnerEnv, _ []string) error {
		gs, err := e.Grants(cmd.Context())
		if err != nil {
			return err
		}
		return e.printList(cmd.OutOrStdout(), gs, time.Now())
	})
}

func newGrantShowCmd() *cobra.Command {
	return grantCmd("show <grant>", "Show a grant, its keys and what they have spent", cobra.ExactArgs(1), false, func(cmd *cobra.Command, e *grantOwnerEnv, args []string) error {
		g, err := e.Grant(cmd.Context(), args[0])
		if err != nil {
			return err
		}
		e.printGrant(cmd.OutOrStdout(), g, time.Now())
		return nil
	})
}

func newGrantFundCmd() *cobra.Command {
	var (
		usdc  string
		slots uint64
		yes   bool
	)
	args := needing(cobra.ExactArgs(1), func([]string) bool { return usdc != "" || slots != 0 }, "say what to add: --usdc, --slots or both")
	cmd := grantCmd("fund <grant>", "Add USDC, or storage for more open tickets", args, true, func(cmd *cobra.Command, e *grantOwnerEnv, args []string) error {
		ctx, out := cmd.Context(), cmd.OutOrStdout()
		amount, err := e.parseUSDC(cmp.Or(usdc, "0"))
		if err := errors.Join(err, parseGrantSlots(slots)); err != nil {
			return err
		}
		costs, err := e.Costs(ctx)
		if err != nil {
			return err
		}
		deposit := slots * costs.Ticket
		storage := ""
		if slots > 0 {
			storage = fmt.Sprintf(", the %s to store %d more open ticket%s", e.coin(deposit), slots, pluralS(int(slots)))
		}
		fmt.Fprintf(out, "adds %s to spending grant %s%s\n", e.money(amount, deposit), args[0], storage)
		if err := e.covers(ctx, amount, deposit); err != nil {
			return err
		}
		if !confirmYesNo(cmd, "Continue?", false, yes) {
			return errAborted
		}
		txid, err := e.Fund(ctx, args[0], amount, deposit)
		if err != nil {
			return sentError(txid, err, movedMoney("add"))
		}
		done(out, txid, "funded spending grant "+args[0])
		return nil
	})
	cmd.Flags().StringVar(&usdc, "usdc", "", "the USDC to add")
	cmd.Flags().Uint64Var(&slots, "slots", 0, "how many more tickets to pay storage for at once")
	bindYes(cmd, &yes)
	return cmd
}

func newGrantUpdateCmd() *cobra.Command {
	var t grantTermFlags
	args := needing(cobra.ExactArgs(1), func([]string) bool { return t != (grantTermFlags{}) }, "say what to change: --expires, --daily-limit or --operators")
	cmd := grantCmd("update <grant>", "Change a grant's expiry, daily limit or operators", args, true, func(cmd *cobra.Command, e *grantOwnerEnv, args []string) error {
		g, err := e.Grant(cmd.Context(), args[0])
		if err != nil {
			return err
		}
		terms := grant.Terms{ExpiresAt: g.ExpiresAt, DailyLimit: g.DailyLimit, Operators: g.Operators}
		if err := t.apply(e, &terms); err != nil {
			return err
		}
		txid, err := e.Update(cmd.Context(), args[0], terms)
		if err != nil {
			return sentError(txid, err, lookFirst(args[0]))
		}
		out := cmd.OutOrStdout()
		done(out, txid, fmt.Sprintf("spending grant %s now pays %s", args[0], e.termsText(terms)))
		// A key's expiry is its own, set from the grant's when it was added.
		// Solana stores "never" as the largest int64.
		until := min(terms.ExpiresAt, math.MaxInt64)
		var sooner int
		for _, k := range g.Keys {
			if k.Active && k.ExpiresAt < until {
				sooner++
			}
		}
		if until > g.ExpiresAt && sooner > 0 {
			fmt.Fprintf(out, "%d key(s) on it stop sooner: `zs-proxy grant key update %s <agent-address> --expires …` changes one\n", sooner, args[0])
		}
		return nil
	})
	t.bind(cmd, "", "", "")
	return cmd
}

const allOfIt = "all"

func newGrantWithdrawCmd() *cobra.Command {
	var usdc, slots string
	args := needing(cobra.ExactArgs(1), func([]string) bool { return usdc != "" || slots != "" }, "say what to take out: --usdc, --slots or both")
	cmd := grantCmd("withdraw <grant>", "Take USDC or unused storage back out of a grant", args, true, func(cmd *cobra.Command, e *grantOwnerEnv, args []string) error {
		ctx := cmd.Context()
		g, err := e.Grant(ctx, args[0])
		if err != nil {
			return err
		}
		var amount, deposit uint64
		switch usdc {
		case "":
		case allOfIt:
			amount = g.Balance
		default:
			if amount, err = e.parseUSDC(usdc); err != nil {
				return err
			}
		}
		switch slots {
		case "":
		case allOfIt:
			deposit = g.FreeDeposit
		default:
			n, err := strconv.ParseUint(slots, 10, 64)
			if err != nil {
				return fmt.Errorf(`--slots: %q is not a number of tickets, or "all"`, slots)
			}
			if err := parseGrantSlots(n); err != nil {
				return err
			}
			costs, err := e.Costs(ctx)
			if err != nil {
				return err
			}
			deposit = n * costs.Ticket
		}
		if amount == 0 && deposit == 0 {
			return fmt.Errorf("spending grant %s has none of that to take out", args[0])
		}
		if amount > 0 {
			if err := e.takesUSDC(ctx); err != nil {
				return err
			}
		}
		txid, err := e.Withdraw(ctx, args[0], amount, deposit)
		if err != nil {
			return sentError(txid, err, movedMoney("take out"))
		}
		done(cmd.OutOrStdout(), txid, fmt.Sprintf("withdrew %s from spending grant %s", e.money(amount, deposit), args[0]))
		return nil
	})
	cmd.Flags().StringVar(&usdc, "usdc", "", `the USDC to take out, or "all"`)
	cmd.Flags().StringVar(&slots, "slots", "", `how many unused tickets' storage to take out, or "all"`)
	return cmd
}

func newGrantRevokeCmd() *cobra.Command {
	var yes bool
	cmd := grantCmd("revoke <grant>", "Stop a grant for good and take its money back", cobra.ExactArgs(1), true, func(cmd *cobra.Command, e *grantOwnerEnv, args []string) error {
		ctx, out, id := cmd.Context(), cmd.OutOrStdout(), args[0]
		g, err := e.Grant(ctx, id)
		if err != nil {
			return err
		}
		if g.Active {
			fmt.Fprintf(out, "stops every key on spending grant %s for good, and returns %s and %s to this wallet\n", id, e.usdc(g.Balance), e.coin(g.FreeDeposit))
			if !confirmYesNo(cmd, "Continue?", false, yes) {
				return errAborted
			}
			txid, err := e.Revoke(ctx, id)
			if err != nil {
				return sentError(txid, err, fmt.Sprintf("run `zs-proxy grant revoke %s` again: it finishes the job whether or not this went through", id))
			}
			done(out, txid, "revoked spending grant "+id)
			// A ticket opened while the prompt waited changed what is left.
			if g, err = e.Grant(ctx, id); err != nil {
				return revokedNotEmptied(id, err)
			}
		}
		if g.Balance > 0 || g.FreeDeposit > 0 {
			if g.Balance > 0 {
				if err := e.takesUSDC(ctx); err != nil {
					return revokedNotEmptied(id, err)
				}
			}
			txid, err := e.Withdraw(ctx, id, g.Balance, g.FreeDeposit)
			if err != nil {
				return revokedNotEmptied(id, err)
			}
			done(out, txid, "withdrew "+e.money(g.Balance, g.FreeDeposit))
		} else {
			fmt.Fprintf(out, "spending grant %s is revoked and holds nothing more to withdraw\n", id)
		}
		if g.OpenTickets > 0 {
			fmt.Fprintf(out, "%d ticket(s) still open: `zs-proxy grant tickets %s` shows when each can end\n", g.OpenTickets, id)
			return nil
		}
		fmt.Fprintf(out, "next: `zs-proxy grant close %s` returns the storage of the grant and its keys\n", id)
		return nil
	})
	bindYes(cmd, &yes)
	return cmd
}

// revokedNotEmptied keeps a failed withdrawal from reading as a failed revoke.
// Running revoke again is safe even if the withdrawal landed, since it takes out
// what it then finds.
func revokedNotEmptied(id string, err error) error {
	return fmt.Errorf("spending grant %s is revoked, but its money wasn't seen to come back: %w\n  → `zs-proxy grant revoke %s` again returns what is still in it", id, err, id)
}

func newGrantCloseCmd() *cobra.Command {
	var yes bool
	cmd := grantCmd("close <grant>", "Delete a grant and its keys, and take everything back", cobra.ExactArgs(1), true, func(cmd *cobra.Command, e *grantOwnerEnv, args []string) error {
		ctx, out, id := cmd.Context(), cmd.OutOrStdout(), args[0]
		g, err := e.Grant(ctx, id)
		if err != nil {
			return err
		}
		// Refused here and not left to Close, which reads the grant again: a
		// ticket that ended in between would let it go ahead unasked.
		if g.OpenTickets > 0 {
			return openTicketsHint(id, fmt.Errorf("%w: %d on spending grant %s", zs.ErrGrantHasTickets, g.OpenTickets, id))
		}
		// The chain would refuse to pay it out, without saying how to fix that.
		if g.Balance > 0 {
			if err := e.takesUSDC(ctx); err != nil {
				return err
			}
		}
		fmt.Fprintf(out, "deletes spending grant %s and its %d key(s), and returns %s and all its storage to this wallet\n", id, len(g.Keys), e.usdc(g.Balance))
		if !confirmYesNo(cmd, "Continue?", false, yes) {
			return errAborted
		}
		txid, err := e.Close(ctx, id)
		if err != nil {
			return e.closeStopped(ctx, out, g, txid, err)
		}
		done(out, txid, "closed spending grant "+id)
		return nil
	})
	bindYes(cmd, &yes)
	return cmd
}

// closeReadTimeout is how long a close that failed waits to see what it left,
// rather than the transport's minutes of retries on a node that is down. A test
// shortens it.
var closeReadTimeout = 10 * time.Second

// closeStopped says where a close that failed left the grant. One that wasn't
// seen to confirm may have worked. With more keys than one group deletes, Close
// is several calls, and the first revokes the grant for good, so its error alone
// can read as if nothing had happened. before is the grant as last read, and
// txid the call that went out, or may have, and wasn't seen to work, empty when
// none did.
func (e *grantOwnerEnv) closeStopped(ctx context.Context, out io.Writer, before *zs.OwnedGrant, txid string, err error) error {
	id, several := before.ID, len(before.Keys) > zs.GrantCloseKeys
	if !several && (txid == "" || errors.Is(err, zs.ErrGrantHasTickets)) {
		// The chain refused the one group, so nothing changed.
		return openTicketsHint(id, err)
	}
	ctx, cancel := context.WithTimeout(ctx, closeReadTimeout)
	defer cancel()
	g, rerr := e.Grant(ctx, id)
	switch {
	case errors.Is(rerr, zs.ErrGrantNotFound):
		fmt.Fprintf(out, "✔ closed spending grant %s, though the call wasn't seen to confirm\n", id)
		return nil
	case rerr != nil && several:
		err = fmt.Errorf("spending grant %s may be revoked by now, and some of its keys deleted, but it can't be read to see: %w", id, err)
	case rerr != nil:
		err = fmt.Errorf("the close may have worked, but spending grant %s can't be read to see: %w", id, err)
	case !g.Active:
		err = fmt.Errorf("spending grant %s is revoked but not closed, with %d key(s), %s and %s of free storage still in it: %w",
			id, len(g.Keys), e.usdc(g.Balance), e.coin(g.FreeDeposit), err)
	case txid == "":
		return openTicketsHint(id, err)
	}
	if errors.Is(err, zs.ErrGrantHasTickets) {
		return openTicketsHint(id, err)
	}
	again := fmt.Sprintf("run `zs-proxy grant close %s` again", id)
	if txid != "" {
		again = settled + again + ". If it then finds no such grant, this one closed it and everything is back in the wallet"
	}
	return fmt.Errorf("%w\n  → %s", err, again)
}

func openTicketsHint(id string, err error) error {
	if !errors.Is(err, zs.ErrGrantHasTickets) {
		return err
	}
	return fmt.Errorf("%w\n  → `zs-proxy grant tickets %s` shows when each can end, and `zs-proxy grant recover %s --all` ends the ones that can", err, id, id)
}

// ---- its tickets -----------------------------------------------------------

// grantTicketText is resolution for a grant's ticket.
func grantTicketText(v escrow.Verdict) string {
	switch v {
	case escrow.VerdictWait:
		return "settle window still open — the node settles it, or it can be recovered at the deadline"
	case escrow.VerdictRefund:
		return "refundInactive — returns all of it to the grant"
	case escrow.VerdictLapse:
		return "settleLapsed — pays the operator's claim, returns the rest to the grant"
	case escrow.VerdictArbitrate:
		return "disputed — waits for the protocol admin to split it between the operator and the grant"
	}
	return "unrecognized state — this build may be older than the deployed contract; upgrade zs-proxy"
}

func newGrantTicketsCmd() *cobra.Command {
	return grantCmd("tickets <grant>", "List a grant's open tickets and what can end them", cobra.ExactArgs(1), false, func(cmd *cobra.Command, e *grantOwnerEnv, args []string) error {
		ctx, out := cmd.Context(), cmd.OutOrStdout()
		g, err := e.Grant(ctx, args[0])
		if err != nil {
			return err
		}
		ts, err := e.Tickets(ctx, args[0])
		if err != nil {
			return err
		}
		return e.printTickets(out, g, ts, time.Now())
	})
}

func (e *grantOwnerEnv) printTickets(out io.Writer, g *zs.OwnedGrant, ts []zs.GrantTicket, now time.Time) error {
	if len(ts) > 0 {
		tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "TICKET\tAGENT KEY\tOP/NODE\tLOCKED\tDEADLINE\tENDS BY")
		var locked uint64
		verdicts := make([]escrow.Verdict, len(ts))
		for i, t := range ts {
			locked, verdicts[i] = locked+t.MaxPrice, t.Verdict
			fmt.Fprintf(tw, "%s\t%s\t%d/%d\t%s\t%s\t%s\n", t.ID, t.Agent, t.OperatorID, t.NodeID, e.usdc(t.MaxPrice),
				relTime(t.Deadline.Sub(now)), grantTicketText(t.Verdict))
		}
		if err := tw.Flush(); err != nil {
			return err
		}
		fmt.Fprintf(out, "\n%d open — %s locked.\n", len(ts), e.usdc(locked))
		if n := tallyOf(verdicts).recoverable; n > 0 {
			fmt.Fprintf(out, "%d recoverable now — `zs-proxy grant recover %s --all --dry-run` to preview.\n", n, g.ID)
		}
	} else if g.OpenTickets == 0 {
		fmt.Fprintf(out, "no open tickets on spending grant %s.\n", g.ID)
	}
	// A ticket this build can't read isn't listed, and it still holds the grant
	// open, so silence would read as nothing left to end.
	if n := uint64(len(ts)); g.OpenTickets != n {
		fmt.Fprintf(out, "note: the grant counts %d open ticket(s) and %d are listed — expected if one opened or ended just now.\n"+
			"      If it lasts, this build can't read the others, and upgrading zs-proxy is the fix.\n", g.OpenTickets, n)
	}
	return nil
}

func newGrantRecoverCmd() *cobra.Command {
	var f proxyFlags
	var all, dryRun bool
	cmd := &cobra.Command{
		Use:   "recover <grant> [ticket-id]",
		Short: "End a grant's stuck tickets and return their money to it",
		Long: "Ends tickets the grant's agents left open past their deadline, which returns the\n" +
			"money to the grant. An agent key usually can't do this itself, since it holds\n" +
			"nothing to pay the network fee.\n\n" +
			"  refundInactive  no operator claimed it; all of it goes back.\n" +
			"  settleLapsed    the operator claimed it and nobody answered. PAYS that claim and\n" +
			"                  returns the rest. Normally the operator's node does this.\n\n" +
			"Frozen (disputed) tickets are skipped: only the protocol admin can resolve them.",
		Args:         cobra.RangeArgs(1, 2),
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if all == (len(args) == 2) {
				return errors.New("pass a ticket id, or --all for every ticket that can end")
			}
			var only string
			if len(args) == 2 {
				_, id, err := parseTicketID(args[1])
				if err != nil {
					return fmt.Errorf("ticket id %q: %w", args[1], err)
				}
				only = id
			}
			e, err := f.openGrants(cmd.Context(), !dryRun)
			if err != nil {
				return err
			}
			return e.recover(cmd.Context(), cmd.OutOrStdout(), args[0], only, dryRun)
		},
	}
	f.bindCommon(cmd)
	cmd.Flags().BoolVar(&all, "all", false, "end every ticket of the grant's that can end")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "print what would be sent, send nothing")
	return cmd
}

// recover ends the grant's ticket only names, or every one that can end when it
// is empty.
func (e *grantOwnerEnv) recover(ctx context.Context, out io.Writer, id, only string, dryRun bool) error {
	ts, err := e.Tickets(ctx, id)
	if err != nil {
		return err
	}
	if only != "" {
		ts = slices.DeleteFunc(ts, func(t zs.GrantTicket) bool { return t.ID != only })
		if len(ts) == 0 {
			return fmt.Errorf("spending grant %s has no open ticket %s that this build can read: it has ended, or isn't the grant's", id, only)
		}
	}
	var ending, failed int
	for _, t := range ts {
		if !recoverable(t.Verdict) {
			fmt.Fprintf(out, "%s  skip (%s)\n", t.ID, grantTicketText(t.Verdict))
			continue
		}
		ending++
		if dryRun {
			fmt.Fprintf(out, "%s  %s\n", t.ID, grantTicketText(t.Verdict))
			continue
		}
		txid, err := e.EndTicket(ctx, t)
		if err != nil {
			failed++
			fmt.Fprintf(out, "✘ %s  %s failed: %v\n", t.ID, t.Verdict, err)
			continue
		}
		done(out, txid, fmt.Sprintf("%s  %s", t.ID, t.Verdict))
	}
	switch {
	case ending == 0:
		fmt.Fprintln(out, "nothing recoverable.")
	case dryRun:
		fmt.Fprintf(out, "\n%d can end. Re-run without --dry-run to send.\n", ending)
	case failed > 0:
		return fmt.Errorf("%d of %d failed — `zs-proxy grant tickets %s` shows where each stands", failed, ending, id)
	}
	return nil
}

// ---- its keys --------------------------------------------------------------

func newGrantKeyAddCmd() *cobra.Command {
	var l grantLimitFlags
	cmd := grantCmd("add <grant>", "Make an agent key on a grant, with its own limits, and print its grant token once", cobra.ExactArgs(1), true, func(cmd *cobra.Command, e *grantOwnerEnv, args []string) error {
		ctx, out, id := cmd.Context(), cmd.OutOrStdout(), args[0]
		g, err := e.Grant(ctx, id)
		if err != nil {
			return err
		}
		limits := grant.Limits{ExpiresAt: g.ExpiresAt}
		if err := l.apply(e, &limits); err != nil {
			return err
		}
		costs, err := e.Costs(ctx)
		if err != nil {
			return err
		}
		if err := e.covers(ctx, 0, costs.Key); err != nil {
			return err
		}
		tok, err := zs.NewGrantToken(app.NetworkFor(e.cfg), id)
		if err != nil {
			return fmt.Errorf("make a grant token: %w", err)
		}
		agent := tok.Address()
		// Before the key is added: that can land and this process never learn
		// it, and nothing else holds the key.
		fmt.Fprintf(out, "The agent's grant token. Copy it now, since it isn't kept and can't be shown again:\n\n")
		fmt.Fprintf(out, "%s\n\n", tok.Encode())
		if tok.NeedsEndpoint() {
			fmt.Fprintf(out, "Set it as %s where the agent runs, in a config that names the same endpoint as this one,\nsince the network has no name.\n", config.EnvGrantToken)
		} else {
			fmt.Fprintf(out, "Set it as %s where the agent runs. zs-proxy needs nothing else there.\n", config.EnvGrantToken)
		}
		fmt.Fprintf(out, "Keep it secret: whoever has it can spend from the grant.\n\n")
		fmt.Fprintf(out, "→ adding the key to spending grant %s…\n", id)
		txid, err := e.AddKey(ctx, id, agent, limits)
		switch {
		case err == nil:
		case txid == "":
			return fmt.Errorf("%w\n  → the token above is no use, since its key isn't on the grant: throw it away", err)
		default:
			return sentError(txid, err, lookFirst(id))
		}
		done(out, txid, "added an agent key to spending grant "+id, slices.Concat(
			[]fact{{"agent key", agent}}, e.limitFacts(limits),
			[]fact{{"storage", e.coin(costs.Key) + ", returned when you delete the key"}})...)
		fmt.Fprintf(out, "\n`zs-proxy grant key list %s` shows the grant's keys and what each has spent\n", id)
		return nil
	})
	l.bind(cmd, " (default: the grant's expiry as it is now)", noLimit, strconv.Itoa(zs.DefaultDepositSlots))
	return cmd
}

func newGrantKeyListCmd() *cobra.Command {
	return grantCmd("list <grant>", "List a grant's agent keys, their limits and what each has spent", cobra.ExactArgs(1), false, func(cmd *cobra.Command, e *grantOwnerEnv, args []string) error {
		g, err := e.Grant(cmd.Context(), args[0])
		if err != nil {
			return err
		}
		e.printKeys(cmd.OutOrStdout(), g, time.Now())
		return nil
	})
}

func newGrantKeyUpdateCmd() *cobra.Command {
	var l grantLimitFlags
	args := needing(cobra.ExactArgs(2), func([]string) bool { return l != (grantLimitFlags{}) },
		"say what to change: --expires, --ticket-limit, --daily-limit, --total-limit or --max-open")
	cmd := grantCmd("update <grant> <agent-address>", "Change an agent key's limits or expiry", args, true, func(cmd *cobra.Command, e *grantOwnerEnv, args []string) error {
		g, err := e.Grant(cmd.Context(), args[0])
		if err != nil {
			return err
		}
		k := g.Key(args[1])
		if k == nil {
			return fmt.Errorf("spending grant %s has no agent key %s\n  → `zs-proxy grant key list %s` shows the ones it has", args[0], args[1], args[0])
		}
		limits := grant.Limits{ExpiresAt: k.ExpiresAt, MaxPerTicket: k.MaxPerTicket, DailyLimit: k.DailyLimit, TotalLimit: k.TotalLimit, MaxOpenTickets: k.MaxOpenTickets}
		if err := l.apply(e, &limits); err != nil {
			return err
		}
		txid, err := e.UpdateKey(cmd.Context(), args[0], args[1], limits)
		if err != nil {
			return sentError(txid, err, lookFirst(args[0]))
		}
		done(cmd.OutOrStdout(), txid, "updated agent key "+args[1], e.limitFacts(limits)...)
		return nil
	})
	l.bind(cmd, "", "", "")
	return cmd
}

func newGrantKeyRevokeCmd() *cobra.Command {
	return grantCmd("revoke <grant> <agent-address>", "Stop an agent key at once", cobra.ExactArgs(2), true, func(cmd *cobra.Command, e *grantOwnerEnv, args []string) error {
		txid, err := e.RevokeKey(cmd.Context(), args[0], args[1])
		if err != nil {
			return sentError(txid, err, "run this again: it says so if the key is already revoked")
		}
		if txid == "" {
			fmt.Fprintf(cmd.OutOrStdout(), "agent key %s was already revoked\n", args[1])
			return nil
		}
		done(cmd.OutOrStdout(), txid, "revoked agent key "+args[1])
		return nil
	})
}

func newGrantKeyDeleteCmd() *cobra.Command {
	return grantCmd("delete <grant> <agent-address>", "Remove an agent key and take its storage back", cobra.ExactArgs(2), true, func(cmd *cobra.Command, e *grantOwnerEnv, args []string) error {
		txid, err := e.DeleteKey(cmd.Context(), args[0], args[1])
		if err != nil {
			return openTicketsHint(args[0], sentError(txid, err, lookFirst(args[0])))
		}
		done(cmd.OutOrStdout(), txid, "deleted agent key "+args[1])
		return nil
	})
}
