/*
 * Copyright (c) 2026. TxnLab Inc.
 */

package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/TxnLab/zerosignal/go/solana"
	"github.com/TxnLab/zerosignal/go/solana/zsescrow"
	"github.com/TxnLab/zerosignal/go/ticket"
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
		{name: "a fee payer with no grant", feePayer: algo, want: "set zs.grant_id"},
		{name: "Solana", solana: true, grant: account},
		{name: "Solana with a fee payer", solana: true, grant: account, feePayer: account},
		{name: "an Algorand grant on Solana", solana: true, grant: "42", want: "zs.grant_id"},
		{name: "the zero address", solana: true, grant: solana.PublicKey{}.String(), want: "zs.grant_id"},
		{name: "an Algorand fee payer on Solana", solana: true, grant: account, feePayer: algo, want: "zs.fee_payer_addr"},
		{name: "a Solana fee payer with no grant", solana: true, feePayer: account, want: "set zs.grant_id"},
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
