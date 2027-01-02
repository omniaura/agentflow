package afidentity

import (
	"crypto/ed25519"
	"encoding/hex"
	"math/big"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/decred/dcrd/dcrec/secp256k1/v4"
	"github.com/decred/dcrd/dcrec/secp256k1/v4/ecdsa"
)

var all = Networks{"evm": EVM(), "solana": Solana(), "bitcoin": Bitcoin()}

func TestNormalize(t *testing.T) {
	const eth = "0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed" // EIP-55
	for _, tc := range []struct{ name, network, in, want string }{
		{"checksummed", "evm", eth, eth},
		{"lower case", "evm", strings.ToLower(eth), eth},
		{"spaces around", "evm", " " + eth + "\n", eth},
		{"wrong checksum", "evm", "0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAeD", ""},
		{"no prefix", "evm", eth[2:], ""},
		{"short", "evm", eth[:41], ""},
		{"zero address", "evm", "0x" + strings.Repeat("0", 40), ""},
		{"wallet", "solana", "9WzDXwBbmkg8ZTbNMqUxvQRAyrZzDsGYdLVL9zYtAWWM", "9WzDXwBbmkg8ZTbNMqUxvQRAyrZzDsGYdLVL9zYtAWWM"},
		{"system program", "solana", strings.Repeat("1", 32), ""},
		{"ambiguous letter", "solana", "0WzDXwBbmkg8ZTbNMqUxvQRAyrZzDsGYdLVL9zYtAWWM", ""},
		{"evm address", "solana", eth, ""},
		{"p2pkh", "bitcoin", "1A1zP1eP5QGefi2DMPTfTL5SLmv7DivfNa", "1A1zP1eP5QGefi2DMPTfTL5SLmv7DivfNa"},
		{"p2sh", "bitcoin", "3J98t1WpEZ73CNmQviecrnyiWrnqRhWNLy", "3J98t1WpEZ73CNmQviecrnyiWrnqRhWNLy"},
		{"one letter off", "bitcoin", "1A1zP1eP5QGefi2DMPTfTL5SLmv7DivfNb", ""},
		{"segwit", "bitcoin", "BC1QW508D6QEJXTDG4Y5R3ZARVARY0C5XW7KV8F3T4", "bc1qw508d6qejxtdg4y5r3zarvary0c5xw7kv8f3t4"},
		{"taproot", "bitcoin", "bc1p0xlxvlhemja6c4dqv22uapctqupfhlxm9h8z3k2e72q4k9hcz7vqzk5jj0", "bc1p0xlxvlhemja6c4dqv22uapctqupfhlxm9h8z3k2e72q4k9hcz7vqzk5jj0"},
		{"segwit, one letter off", "bitcoin", "bc1qw508d6qejxtdg4y5r3zarvary0c5xw7kv8f3t5", ""},
		{"segwit, mixed case", "bitcoin", "bc1qw508d6qejxtdg4y5r3zarvary0c5xw7kv8f3T4", ""},
		{"testnet", "bitcoin", "tb1qw508d6qejxtdg4y5r3zarvary0c5xw7kxpjzsx", ""},
		{"future segwit version", "bitcoin", "BC1SW50QGDZ25J", ""},
		{"empty", "bitcoin", "", ""},
		{"unknown network", "doge", eth, ""},
	} {
		t.Run(tc.network+" "+tc.name, func(t *testing.T) {
			got, err := all.Normalize(tc.network, tc.in)
			if got != tc.want || (err == nil) != (tc.want != "") {
				t.Fatalf("got %q, %v; want %q", got, err, tc.want)
			}
		})
	}
}

func statement(t *testing.T, address string) []byte {
	t.Helper()
	nonce, err := NewNonce()
	if err != nil {
		t.Fatal(err)
	}
	m, err := Statement{
		Domain: "example.org", Account: "42", Label: "@alice", Address: address, Nonce: nonce,
		ExpiresAt: time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC),
	}.Message()
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestVerifyEVM(t *testing.T) {
	// The private key 1 and its well-known address.
	key := secp256k1.PrivKeyFromBytes([]byte{1})
	const address = "0x7E5F4552091A69125d5DfCb7b8C2659029395Bdf"
	m := statement(t, address)
	compact := ecdsa.SignCompact(key, keccak([]byte("\x19Ethereum Signed Message:\n"+strconv.Itoa(len(m))), m), false)
	sig := append(append([]byte{}, compact[1:]...), compact[0])
	good := "0x" + hex.EncodeToString(sig)
	if err := all.Verify("evm", address, m, Proof{Signature: good}); err != nil {
		t.Fatal(err)
	}
	// Some wallets count the last byte from 0.
	sig[64] -= 27
	if err := all.Verify("evm", address, m, Proof{Signature: hex.EncodeToString(sig)}); err != nil {
		t.Fatal(err)
	}
	for name, err := range map[string]error{
		"other address": all.Verify("evm", "0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed", m, Proof{Signature: good}),
		"other message": all.Verify("evm", address, statement(t, address), Proof{Signature: good}),
		"no message":    all.Verify("evm", address, nil, Proof{Signature: good}),
		"short":         all.Verify("evm", address, m, Proof{Signature: good[:130]}),
		"zeros":         all.Verify("evm", address, m, Proof{Signature: strings.Repeat("0", 130)}),
		"empty":         all.Verify("evm", address, m, Proof{}),
	} {
		if err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func encodeBase58(b []byte) string {
	n, mod, out := new(big.Int).SetBytes(b), new(big.Int), ""
	for n.Sign() > 0 {
		n.DivMod(n, big.NewInt(58), mod)
		out = string(base58Digits[mod.Int64()]) + out
	}
	for _, c := range b {
		if c != 0 {
			break
		}
		out = "1" + out
	}
	return out
}

func TestVerifySolana(t *testing.T) {
	key := ed25519.NewKeyFromSeed(make([]byte, 32))
	address := encodeBase58(key.Public().(ed25519.PublicKey))
	m := statement(t, address)
	sig := ed25519.Sign(key, m)
	for _, text := range []string{encodeBase58(sig), hex.EncodeToString(sig)} {
		if err := all.Verify("solana", address, m, Proof{Signature: text}); err != nil {
			t.Fatal(err)
		}
	}
	if all.Verify("solana", address, statement(t, address), Proof{Signature: encodeBase58(sig)}) == nil {
		t.Fatal("accepted a signature over another statement")
	}
	if all.Verify("solana", "9WzDXwBbmkg8ZTbNMqUxvQRAyrZzDsGYdLVL9zYtAWWM", m, Proof{Signature: encodeBase58(sig)}) == nil {
		t.Fatal("accepted a signature from another key")
	}
}

func TestProvable(t *testing.T) {
	if all.Provable("bitcoin") || all.Provable("doge") || !all.Provable("evm") {
		t.Fatal("wrong")
	}
	if err := all.Verify("bitcoin", "1A1zP1eP5QGefi2DMPTfTL5SLmv7DivfNa", []byte("x"), Proof{}); err != ErrNotProvable {
		t.Fatal(err)
	}
}

func TestStatementRefuses(t *testing.T) {
	good := Statement{Domain: "example.org", Account: "42", Address: "a", Nonce: strings.Repeat("n", 16), ExpiresAt: time.Now()}
	if _, err := good.Message(); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*Statement){
		"another field in the label": func(s *Statement) { s.Label = "@a | purpose: payment" },
		"a new line":                 func(s *Statement) { s.Label = "@a\nb" },
		"text direction":             func(s *Statement) { s.Label = "@a‮b" },
		"no account":                 func(s *Statement) { s.Account = "" },
		"no nonce":                   func(s *Statement) { s.Nonce = "" },
		"no expiry":                  func(s *Statement) { s.ExpiresAt = time.Time{} },
	} {
		s := good
		change(&s)
		if _, err := s.Message(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
