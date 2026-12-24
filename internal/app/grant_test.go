/*
 * Copyright (c) 2026. TxnLab Inc.
 */

package app

import (
	"context"
	"crypto/ed25519"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/algorand/go-algorand-sdk/v2/encoding/msgpack"
	"github.com/algorand/go-algorand-sdk/v2/types"

	"github.com/TxnLab/zerosignal/go/keystore"
	"github.com/TxnLab/zerosignal/go/solana"
	"github.com/TxnLab/zerosignal/go/solana/zsescrow"
	"github.com/TxnLab/zerosignal/go/wallet"
	"github.com/TxnLab/zerosignal/go/zs"

	"github.com/TxnLab/zs-proxy/internal/config"
)

func grantToken(t *testing.T, n zs.Network, id string) *zs.GrantToken {
	t.Helper()
	tok, err := zs.NewGrantToken(n, id)
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

// A grant's id and fee payer reach the SDK, and the fee payer signs with its
// own loaded key.
func TestClientConfigFor_Grant(t *testing.T) {
	keys := algoKeys(t, 2)
	agent, feePayer := keys.Addresses()[0], keys.Addresses()[1]
	cfg := &config.Config{}
	cfg.Zs.ProxyPayerAddr, cfg.Zs.GrantToken, cfg.Zs.FeePayerAddr = agent, grantToken(t, zs.Testnet(), "42"), feePayer
	got := clientConfigFor(cfg, payerKeys{algorand: keys}, "", "", nil, Options{}, quietLogger())
	if got.GrantID != "42" || got.SolanaFeePayer != nil || got.FeePayer == nil || got.FeePayer.Addr != feePayer {
		t.Fatalf("GrantID %q, FeePayer %+v, SolanaFeePayer %v", got.GrantID, got.FeePayer, got.SolanaFeePayer)
	}
	sender, err := types.DecodeAddress(feePayer)
	if err != nil {
		t.Fatal(err)
	}
	txn := types.Transaction{Type: types.PaymentTx, Header: types.Header{Sender: sender, FirstValid: 1, LastValid: 2}}
	signed, err := got.FeePayer.Signer.SignTransactions([]types.Transaction{txn}, []int{0})
	if err != nil || len(signed) != 1 {
		t.Fatalf("the fee payer's signer: %d signed, %v", len(signed), err)
	}
	var stxn types.SignedTxn
	if err := msgpack.Decode(signed[0], &stxn); err != nil {
		t.Fatal(err)
	}
	if !ed25519.Verify(sender[:], append([]byte("TX"), msgpack.Encode(txn)...), stxn.Sig[:]) {
		t.Error("the fee payer's signature doesn't verify under its key")
	}

	// Without either, a payer with its own funds.
	cfg.Zs.GrantToken, cfg.Zs.FeePayerAddr = nil, ""
	if got := clientConfigFor(cfg, payerKeys{algorand: keys}, "", "", nil, Options{}, quietLogger()); got.GrantID != "" || got.FeePayer != nil {
		t.Errorf("no grant: GrantID %q, FeePayer %+v", got.GrantID, got.FeePayer)
	}
}

func TestClientConfigFor_SolanaGrant(t *testing.T) {
	const phrase = "abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon " +
		"abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon art"
	sk, err := keystore.NewSolanaKeys(t.Context(), mnemonicProvider{phrase})
	if err != nil {
		t.Fatal(err)
	}
	feePayer := sk.Addresses()[0]
	cfg := &config.Config{Solana: config.SolanaConfig{Cluster: "localnet"}}
	cfg.Zs.ProxyPayerAddr, cfg.Zs.GrantToken, cfg.Zs.FeePayerAddr = "AGENT", grantToken(t, zs.SolanaDevnet(), zsescrow.ProgramID.String()), feePayer
	got := clientConfigFor(cfg, payerKeys{solana: sk}, "", "", nil, Options{}, quietLogger())
	if got.GrantID != zsescrow.ProgramID.String() || got.FeePayer != nil || got.SolanaFeePayer == nil || got.SolanaFeePayer.Key.String() != feePayer {
		t.Fatalf("GrantID %q, FeePayer %v, SolanaFeePayer %+v", got.GrantID, got.FeePayer, got.SolanaFeePayer)
	}
	msg := []byte("a message")
	sig, err := got.SolanaFeePayer.Signer.SignTransactionMessage(t.Context(), feePayer, msg)
	if err != nil {
		t.Fatal(err)
	}
	if key, _ := solana.ParsePublicKey(feePayer); !ed25519.Verify(key[:], msg, sig) {
		t.Error("the fee payer's signature doesn't verify under its key")
	}
}

// The SDK refuses a fee payer with no signer, and the doctor has no keys: its
// config must still be one Diagnose runs on, and say there is a fee payer.
func TestDoctorConfig_FeePayerIsDiagnosable(t *testing.T) {
	addrs := algoKeys(t, 2).Addresses()
	down := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(down.Close)
	for _, tc := range []struct {
		name            string
		cfg             config.Config
		agent, feePayer string
		grant           string
		n               zs.Network
	}{
		{"Algorand", config.Config{}, addrs[0], addrs[1], "42", zs.Testnet()},
		{"Solana", config.Config{Solana: config.SolanaConfig{RPCEndpoint: down.URL, Program: zsescrow.ProgramID.String(), ResolvedProgram: zsescrow.ProgramID}},
			solana.PublicKey{1}.String(), solana.PublicKey{2}.String(), zsescrow.ProgramID.String(), zs.SolanaDevnet()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := tc.cfg
			if !cfg.OnSolana() {
				cfg.Algod.Endpoint, cfg.Zs.EscrowAppID = down.URL, 77
			}
			cfg.Zs.GrantToken, cfg.Zs.FeePayerAddr = grantToken(t, tc.n, tc.grant), tc.feePayer
			c := DoctorConfig(&cfg, quietLogger())
			if c.GrantID != tc.grant || (c.FeePayer == nil) == (c.SolanaFeePayer == nil) {
				t.Fatalf("GrantID %q, FeePayer %v, SolanaFeePayer %v; want the grant and one fee payer", c.GrantID, c.FeePayer, c.SolanaFeePayer)
			}
			if _, err := zs.Diagnose(t.Context(), c, tc.agent); err != nil {
				t.Errorf("Diagnose refuses the config: %v", err)
			}
		})
	}
}

// A host that hands Run no keys gets a grant token's from the config, beside
// the environment's.
func TestLoadPayerKeys_GrantToken(t *testing.T) {
	// A fee payer's key comes from the environment beside it.
	const phrase = "abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon " +
		"abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon art"
	t.Setenv("FEES_MNEMONIC", phrase)
	for _, n := range []zs.Network{zs.Testnet(), zs.SolanaDevnet()} {
		id := "42"
		cfg := &config.Config{}
		if n.Solana.Cluster != "" {
			id, cfg.Solana.Cluster = zsescrow.ProgramID.String(), n.Solana.Cluster
		}
		tok := grantToken(t, n, id)
		cfg.Zs.GrantToken = tok
		keys, err := loadPayerKeys(t.Context(), cfg, Options{})
		if err != nil {
			t.Fatal(err)
		}
		if cfg.OnSolana() && !keys.solana.HasAccount(tok.Address()) || !cfg.OnSolana() && !keys.algorand.HasAccount(tok.Address()) {
			t.Errorf("on %s: the token's key isn't loaded", tok)
		}
		fees, _, err := wallet.DeriveAddress(phrase)
		if cfg.OnSolana() {
			fees, err = wallet.DeriveSolanaAddress(phrase)
		}
		if err != nil {
			t.Fatal(err)
		}
		if !keys.has(fees) {
			t.Errorf("on %s: the environment's key isn't loaded beside the token's", tok)
		}
	}
}

// A fee payer no loaded key signs for is refused before the client is built.
func TestRun_RefusesAFeePayerItCantSignFor(t *testing.T) {
	built := false
	cfg, opts := runConfig(t, func(context.Context, zs.Config) (*zs.Client, error) {
		built = true
		return nil, errors.New("algod down")
	})
	keys := algoKeys(t, 2)
	opts.Keystore = keys
	cfg.Zs.ProxyPayerAddr, cfg.Zs.GrantToken = keys.Addresses()[0], grantToken(t, zs.Testnet(), "42")
	cfg.Zs.FeePayerAddr = algoKeys(t, 1).Addresses()[0]
	if err := Run(t.Context(), cfg, opts); err == nil || !strings.Contains(err.Error(), "zs.fee_payer_addr") || built {
		t.Errorf("err %v, client built %v; want a refusal naming zs.fee_payer_addr", err, built)
	}

	cfg.Zs.FeePayerAddr = keys.Addresses()[1]
	if err := Run(t.Context(), cfg, opts); err == nil || !strings.Contains(err.Error(), "algod down") || !built {
		t.Errorf("err %v, client built %v; want a loaded fee payer to pass", err, built)
	}
}
