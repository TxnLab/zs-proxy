/*
 * Copyright (c) 2026. TxnLab Inc.
 */

package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/TxnLab/zerosignal/go/algod"
	"github.com/TxnLab/zerosignal/go/solana"
	"github.com/TxnLab/zerosignal/go/solana/zsescrow"
	"github.com/TxnLab/zerosignal/go/ticket"
	"github.com/TxnLab/zerosignal/go/zs"
)

func TestFeePayer_YAMLAndEnv(t *testing.T) {
	clearProxyEnv(t)
	var addrs [2]string
	for i := range addrs {
		var err error
		if addrs[i], _, _, err = ticket.GenerateAlgorandKeypair(); err != nil {
			t.Fatal(err)
		}
	}
	yaml := "zs: {fee_payer_addr: " + addrs[0] + "}"
	t.Setenv(EnvGrantToken, grantToken(t, zs.Testnet(), "42").Encode())
	if cfg, err := loadYAML(t, yaml); err != nil || cfg.Zs.FeePayerAddr != addrs[0] {
		t.Errorf("from YAML: %v", err)
	}
	t.Setenv("PROXY_ZS_FEE_PAYER_ADDR", addrs[1])
	if cfg, err := loadYAML(t, yaml); err != nil || cfg.Zs.FeePayerAddr != addrs[1] {
		t.Errorf("from the environment: %v", err)
	}
	// Emptying both is how a wallet's own commands are run on a machine
	// configured for a grant.
	t.Setenv(EnvGrantToken, "")
	t.Setenv("PROXY_ZS_FEE_PAYER_ADDR", "")
	setValidEscrowEnv(t)
	if cfg, err := loadYAML(t, yaml); err != nil || cfg.Zs.FeePayerAddr != "" {
		t.Errorf("emptied by the environment: %v", err)
	}
}

// grantToken makes a token for grant id on n.
func grantToken(t *testing.T, n zs.Network, id string) *zs.GrantToken {
	t.Helper()
	tok, err := zs.NewGrantToken(n, id)
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func loadYAML(t *testing.T, yaml string) (*Config, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "cfg.yaml")
	if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	return Load(path)
}

// The token alone is the whole configuration of an agent, on either rail.
func TestGrantToken_IsAllAnAgentNeeds(t *testing.T) {
	clearProxyEnv(t)
	program := zsescrow.ProgramID.String()
	for _, tc := range []struct {
		name, network string
		n             zs.Network
		grant         string
		app           uint64
	}{
		{"mainnet", "mainnet", zs.Mainnet(), "42", 3628061142},
		{"testnet", "testnet", zs.Testnet(), "42", 765860477},
		{"localnet", "localnet", zs.Network{Algod: algod.Config{Network: "localnet"}, EscrowAppID: 1006}, "7", 1006},
		{"Solana", "solana-devnet", zs.SolanaDevnet(), program, 0},
	} {
		tok := grantToken(t, tc.n, tc.grant)
		t.Setenv(EnvGrantToken, " "+tok.Encode()+"\n")
		cfg, err := loadYAML(t, "")
		if err != nil {
			t.Errorf("%s: %v", tc.name, err)
			continue
		}
		if cfg.NetworkName() != tc.network || cfg.Zs.EscrowAppID != tc.app || cfg.Zs.GrantID() != tc.grant || cfg.Zs.ProxyPayerAddr != tok.Address() {
			t.Errorf("%s: on %s, app %d, grant %s, payer %s", tc.name, cfg.NetworkName(), cfg.Zs.EscrowAppID, cfg.Zs.GrantID(), cfg.Zs.ProxyPayerAddr)
		}
		if tc.app == 0 && cfg.Solana.ResolvedProgram.IsZero() {
			t.Errorf("%s: no program", tc.name)
		}
		// `config print-effective` prints the config, and a log line might.
		secret := tok.Encode()[len(tok.Encode())-43:]
		out, err := yaml.Marshal(cfg)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(out)+fmt.Sprintf("%v %+v %#v", cfg, cfg, cfg.Zs), secret) {
			t.Errorf("%s: the config prints the secret", tc.name)
		}
	}
}

func TestGrantToken_BesideOtherSettings(t *testing.T) {
	clearProxyEnv(t)
	tok := grantToken(t, zs.Testnet(), "42")
	sol := grantToken(t, zs.SolanaDevnet(), zsescrow.ProgramID.String())
	custom := grantToken(t, zs.Network{Algod: algod.Config{Endpoint: "http://127.0.0.1:4001"}, EscrowAppID: 1006}, "7")
	solCustom := grantToken(t, zs.Network{Rail: ticket.RailSolana, Solana: zs.SolanaNetwork{RPCEndpoint: "http://127.0.0.1:8899", Program: zsescrow.ProgramID}}, zsescrow.ProgramID.String())
	other, _, _, err := ticket.GenerateAlgorandKeypair()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		token string
		yaml  string
		want  string // "" for accepted
	}{
		{"the same settings again", tok.Encode(), "algod: {network: testnet}\nzs: {escrow_app_id: 765860477, proxy_payer_addr: " + tok.Address() + "}", ""},
		{"an endpoint of its own", tok.Encode(), "algod: {endpoint: 'http://127.0.0.1:4001'}", ""},
		{"a fee payer", tok.Encode(), "zs: {fee_payer_addr: " + other + "}", ""},
		{"the agent as its fee payer", tok.Encode(), "zs: {fee_payer_addr: " + tok.Address() + "}", "is the agent key itself"},
		{"another network", tok.Encode(), "algod: {network: mainnet}", "ZS_GRANT_TOKEN doesn't match the network this proxy is set to"},
		{"another rail", tok.Encode(), "solana: {cluster: devnet}", "ZS_GRANT_TOKEN doesn't match"},
		{"another escrow", tok.Encode(), "zs: {escrow_app_id: 7}", "ZS_GRANT_TOKEN doesn't match"},
		{"another payer", tok.Encode(), "zs: {proxy_payer_addr: " + other + "}", "zs.proxy_payer_addr is " + other + ", and ZS_GRANT_TOKEN names " + tok.Address()},
		{"another program", sol.Encode(), "solana: {program: " + solana.PublicKey{3}.String() + "}", "ZS_GRANT_TOKEN doesn't match"},
		{"a program that isn't one", sol.Encode(), "solana: {program: x}", "solana.program: "},
		{"a network with no name", custom.Encode(), "", "set algod.endpoint (solana.rpc_endpoint on Solana) to the endpoint the grant's owner uses"},
		{"its endpoint", custom.Encode(), "algod: {endpoint: 'http://127.0.0.1:4001'}", ""},
		{"its endpoint and another escrow", custom.Encode(), "algod: {endpoint: 'http://127.0.0.1:4001'}\nzs: {escrow_app_id: 7}", "ZS_GRANT_TOKEN doesn't match"},
		{"a Solana network with no name, its endpoint and another program", solCustom.Encode(), "solana: {rpc_endpoint: 'http://127.0.0.1:8899', program: " + solana.PublicKey{3}.String() + "}", "ZS_GRANT_TOKEN doesn't match"},
		{"a token cut short", tok.Encode()[:len(tok.Encode())-5], "", "ZS_GRANT_TOKEN: the grant token's secret is cut short"},
	} {
		t.Setenv(EnvGrantToken, tc.token)
		_, err := loadYAML(t, tc.yaml)
		if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("%s: %v, want %q", tc.name, err, tc.want)
		}
		if err != nil && strings.Contains(err.Error(), tc.token[len(tc.token)-30:]) {
			t.Errorf("%s: the refusal quotes the token", tc.name)
		}
	}

	// Put in a setting it isn't for, whether or not it is also where it belongs,
	// it is refused without being quoted.
	secret := tok.Encode()[len(tok.Encode())-43:]
	misplaced := func(where string, err error) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), where+" holds a whole grant token") || strings.Contains(err.Error(), secret) {
			t.Errorf("a token in %s: %v", where, err)
		}
	}
	const testnet = "algod: {network: testnet}\nzs: {escrow_app_id: 765860477}"
	for _, beside := range []string{"", tok.Encode()} {
		t.Setenv(EnvGrantToken, beside)
		for _, name := range []string{"PROXY_ZS_PROXY_PAYER_ADDR", "PROXY_ZS_FEE_PAYER_ADDR", "PROXY_ALGOD_NETWORK", "PROXY_SOLANA_CLUSTER"} {
			// Whole, of a kind this version can't read, or in the quotes an env
			// file left on it.
			for _, value := range []string{" " + tok.Encode(), "zsg2" + tok.Encode()[4:], `"` + tok.Encode() + `"`} {
				t.Setenv(name, value)
				_, err := loadYAML(t, testnet)
				misplaced(name, err)
			}
			// Unset, since an empty network counts as one. t.Setenv restores it.
			if err := os.Unsetenv(name); err != nil {
				t.Fatal(err)
			}
		}
		// A setting nothing reads too, which would otherwise leave the proxy off
		// the grant without a word.
		for _, setting := range []string{"proxy_payer_addr", "grant_token"} {
			_, err := loadYAML(t, "algod: {network: testnet}\nzs:\n  escrow_app_id: 765860477\n  "+setting+": "+tok.Encode())
			misplaced("line 4", err)
		}
		_, err := loadYAML(t, "algod: {network: testnet}\nzs:\n  escrow_app_id: "+tok.Encode())
		misplaced("line 3", err)
		_, err = loadYAML(t, "zs: {grant_token: '"+tok.Encode()+"', escrow_app_id: 765860477}\nalgod: {network: testnet}")
		misplaced("line 1", err)
	}
	t.Setenv(EnvGrantToken, "")
	if _, err := loadYAML(t, testnet+"\n# "+tok.Encode()); err != nil {
		t.Errorf("a token in a comment: %v", err)
	}

	// A command that never pays reads the config without it.
	t.Setenv(EnvGrantToken, "zsg1:")
	if _, err := LoadBase(""); err != nil {
		t.Errorf("LoadBase with a bad token: %v", err)
	}

	// Emptied, it is out of the way of the machine's own wallet.
	t.Setenv(EnvGrantToken, " ")
	if cfg, err := loadYAML(t, "algod: {network: testnet}\nzs: {escrow_app_id: 765860477}"); err != nil || cfg.Zs.GrantToken != nil || cfg.Zs.GrantID() != "" {
		t.Errorf("an empty token: %v", err)
	}
}

func TestValidate_FeePayer(t *testing.T) {
	algo, _, _, err := ticket.GenerateAlgorandKeypair()
	if err != nil {
		t.Fatal(err)
	}
	account := zsescrow.ProgramID.String()
	onAlgorand, onSolana := grantToken(t, zs.Testnet(), "42"), grantToken(t, zs.SolanaDevnet(), account)
	for _, tc := range []struct {
		name     string
		solana   bool
		grant    *zs.GrantToken
		feePayer string
		want     string // "" for valid
	}{
		{name: "none on Algorand", grant: onAlgorand},
		{name: "Algorand", grant: onAlgorand, feePayer: algo},
		{name: "a Solana address on Algorand", grant: onAlgorand, feePayer: account, want: "zs.fee_payer_addr"},
		{name: "no grant on Algorand", feePayer: algo, want: "set ZS_GRANT_TOKEN, or remove it"},
		{name: "none on Solana", solana: true, grant: onSolana},
		{name: "Solana", solana: true, grant: onSolana, feePayer: account},
		{name: "an Algorand address on Solana", solana: true, grant: onSolana, feePayer: algo, want: "zs.fee_payer_addr"},
		{name: "no grant on Solana", solana: true, feePayer: account, want: "set ZS_GRANT_TOKEN, or remove it"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := baseValidConfig(t)
			if tc.solana {
				cfg = solanaValidConfig(t)
			}
			cfg.Zs.GrantToken, cfg.Zs.FeePayerAddr = tc.grant, tc.feePayer
			err := validate(cfg)
			if tc.want == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err %v, want one naming %q", err, tc.want)
			}
		})
	}
	for _, cfg := range []*Config{baseValidConfig(t), solanaValidConfig(t)} {
		cfg.Zs.GrantToken, cfg.Zs.FeePayerAddr = onAlgorand, algo
		if cfg.OnSolana() {
			cfg.Zs.GrantToken, cfg.Zs.FeePayerAddr = onSolana, solana.PublicKey{3}.String()
		}
		cfg.Zs.ProxyPayerAddr = cfg.Zs.FeePayerAddr
		if err := validate(cfg); err == nil || !strings.Contains(err.Error(), "is the agent key itself") {
			t.Errorf("an agent paying its own fees: %v", err)
		}
	}
}
