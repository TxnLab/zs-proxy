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

func TestGrant_YAMLAndEnv(t *testing.T) {
	clearProxyEnv(t)
	setValidEscrowEnv(t)
	feePayer, _, _, err := ticket.GenerateAlgorandKeypair()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "cfg.yaml")
	if err := os.WriteFile(path, []byte("zs:\n  grant_id: 42\n  fee_payer_addr: "+feePayer+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Zs.GrantID != "42" || cfg.Zs.FeePayerAddr != feePayer {
		t.Errorf("from YAML: grant %q, fee payer %q", cfg.Zs.GrantID, cfg.Zs.FeePayerAddr)
	}

	// An empty variable takes the file's grant away, which is how a wallet's
	// own commands are run on a machine configured for a grant.
	t.Setenv("PROXY_ZS_GRANT_ID", "")
	t.Setenv("PROXY_ZS_FEE_PAYER_ADDR", "")
	if cfg, err = Load(path); err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Zs.GrantID != "" || cfg.Zs.FeePayerAddr != "" {
		t.Errorf("emptied by the environment: grant %q, fee payer %q", cfg.Zs.GrantID, cfg.Zs.FeePayerAddr)
	}

	t.Setenv("PROXY_ZS_GRANT_ID", "7")
	if cfg, err = Load(path); err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Zs.GrantID != "7" {
		t.Errorf("from the environment: grant %q, want 7", cfg.Zs.GrantID)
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
		if cfg.NetworkName() != tc.network || cfg.Zs.EscrowAppID != tc.app || cfg.Zs.GrantID != tc.grant || cfg.Zs.ProxyPayerAddr != tok.Address() {
			t.Errorf("%s: on %s, app %d, grant %s, payer %s", tc.name, cfg.NetworkName(), cfg.Zs.EscrowAppID, cfg.Zs.GrantID, cfg.Zs.ProxyPayerAddr)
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
		{"the same settings again", tok.Encode(), "algod: {network: testnet}\nzs: {escrow_app_id: 765860477, grant_id: 42, proxy_payer_addr: " + tok.Address() + "}", ""},
		{"an endpoint of its own", tok.Encode(), "algod: {endpoint: 'http://127.0.0.1:4001'}", ""},
		{"a fee payer", tok.Encode(), "zs: {fee_payer_addr: " + other + "}", ""},
		{"the agent as its fee payer", tok.Encode(), "zs: {fee_payer_addr: " + tok.Address() + "}", "is the agent key itself"},
		{"another network", tok.Encode(), "algod: {network: mainnet}", "ZS_GRANT_TOKEN doesn't match the network this proxy is set to"},
		{"another rail", tok.Encode(), "solana: {cluster: devnet}", "ZS_GRANT_TOKEN doesn't match"},
		{"another escrow", tok.Encode(), "zs: {escrow_app_id: 7}", "ZS_GRANT_TOKEN doesn't match"},
		{"another grant", tok.Encode(), "zs: {grant_id: 7}", "zs.grant_id is 7, and ZS_GRANT_TOKEN names 42"},
		{"another payer", tok.Encode(), "zs: {proxy_payer_addr: " + other + "}", "zs.proxy_payer_addr is " + other + ", and ZS_GRANT_TOKEN names " + tok.Address()},
		{"another program", sol.Encode(), "solana: {program: " + solana.PublicKey{3}.String() + "}", "ZS_GRANT_TOKEN doesn't match"},
		{"a program that isn't one", sol.Encode(), "solana: {program: x}", "solana.program: "},
		{"a network with no name", custom.Encode(), "", "set algod.endpoint (solana.rpc_endpoint on Solana) to the endpoint the grant's owner uses"},
		{"its endpoint", custom.Encode(), "algod: {endpoint: 'http://127.0.0.1:4001'}", ""},
		{"its endpoint and another escrow", custom.Encode(), "algod: {endpoint: 'http://127.0.0.1:4001'}\nzs: {escrow_app_id: 7}", "ZS_GRANT_TOKEN doesn't match"},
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
	for _, beside := range []string{"", tok.Encode()} {
		for _, name := range []string{"PROXY_ZS_GRANT_ID", "PROXY_ZS_PROXY_PAYER_ADDR", "PROXY_ZS_FEE_PAYER_ADDR"} {
			for _, extra := range []string{"algod: {network: testnet}\nzs: {escrow_app_id: 765860477}", "solana: {cluster: devnet}"} {
				t.Setenv(EnvGrantToken, beside)
				t.Setenv(name, " "+tok.Encode())
				_, err := loadYAML(t, extra)
				if err == nil || !strings.Contains(err.Error(), "holds a whole grant token") || strings.Contains(err.Error(), tok.Encode()[60:]) {
					t.Errorf("a token in %s: %v", name, err)
				}
				t.Setenv(name, "")
			}
		}
	}

	// A command that never pays reads the config without it.
	t.Setenv(EnvGrantToken, "zsg1:")
	if _, err := LoadBase(""); err != nil {
		t.Errorf("LoadBase with a bad token: %v", err)
	}

	// Emptied, it is out of the way of the machine's own wallet.
	t.Setenv(EnvGrantToken, " ")
	if cfg, err := loadYAML(t, "algod: {network: testnet}\nzs: {escrow_app_id: 765860477}"); err != nil || cfg.Zs.GrantToken != nil || cfg.Zs.GrantID != "" {
		t.Errorf("an empty token: %v", err)
	}
}

func TestValidate_Grant(t *testing.T) {
	algo, _, _, err := ticket.GenerateAlgorandKeypair()
	if err != nil {
		t.Fatal(err)
	}
	account := zsescrow.ProgramID.String()
	for _, tc := range []struct {
		name            string
		solana          bool
		grant, feePayer string
		want            string // "" for valid
	}{
		{name: "Algorand", grant: "42"},
		{name: "Algorand with a fee payer", grant: "42", feePayer: algo},
		{name: "Algorand grant 0", grant: "0", want: "zs.grant_id"},
		{name: "a Solana grant on Algorand", grant: account, want: "zs.grant_id"},
		{name: "a Solana fee payer on Algorand", grant: "42", feePayer: account, want: "zs.fee_payer_addr"},
		{name: "a fee payer with no grant", feePayer: algo, want: "set ZS_GRANT_TOKEN or zs.grant_id"},
		{name: "Solana", solana: true, grant: account},
		{name: "Solana with a fee payer", solana: true, grant: account, feePayer: account},
		{name: "an Algorand grant on Solana", solana: true, grant: "42", want: "zs.grant_id"},
		{name: "the zero address", solana: true, grant: solana.PublicKey{}.String(), want: "zs.grant_id"},
		{name: "an Algorand fee payer on Solana", solana: true, grant: account, feePayer: algo, want: "zs.fee_payer_addr"},
		{name: "a Solana fee payer with no grant", solana: true, feePayer: account, want: "set ZS_GRANT_TOKEN or zs.grant_id"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := baseValidConfig(t)
			if tc.solana {
				cfg = solanaValidConfig(t)
			}
			cfg.Zs.GrantID, cfg.Zs.FeePayerAddr = tc.grant, tc.feePayer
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
		cfg.Zs.GrantID, cfg.Zs.FeePayerAddr = "42", algo
		if cfg.OnSolana() {
			cfg.Zs.GrantID, cfg.Zs.FeePayerAddr = account, solana.PublicKey{3}.String()
		}
		cfg.Zs.ProxyPayerAddr = cfg.Zs.FeePayerAddr
		if err := validate(cfg); err == nil || !strings.Contains(err.Error(), "is the agent key itself") {
			t.Errorf("an agent paying its own fees: %v", err)
		}
	}
}
