package afidentity

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"math/big"
	"strconv"
	"strings"

	"github.com/decred/dcrd/dcrec/secp256k1/v4/ecdsa"
	"golang.org/x/crypto/sha3"
)

// EVM is Ethereum and every chain with its addresses. A proof is an EIP-191
// personal_sign signature. Accounts that are contracts (EIP-1271) sign in a way
// that only their chain can check, so they stay Claimed.
func EVM() Network { return Network{Normalize: normalizeEVM, Verify: verifyEVM} }

// Solana takes wallet addresses. A proof is an ed25519 signature over the plain
// message, in base58 or hex.
func Solana() Network { return Network{Normalize: normalizeSolana, Verify: verifySolana} }

// Bitcoin takes mainnet addresses. Wallets don't agree on how to sign a message
// for the newer kinds, so there is no proof.
func Bitcoin() Network { return Network{Normalize: normalizeBitcoin} }

func keccak(parts ...[]byte) []byte {
	h := sha3.NewLegacyKeccak256()
	for _, p := range parts {
		_, _ = h.Write(p)
	}
	return h.Sum(nil)
}

func checksumEVM(addr []byte) string {
	lower := hex.EncodeToString(addr)
	sum := hex.EncodeToString(keccak([]byte(lower)))
	out := []byte(lower)
	for i, c := range out {
		if c >= 'a' && sum[i] >= '8' {
			out[i] = c - 'a' + 'A'
		}
	}
	return "0x" + string(out)
}

func normalizeEVM(s string) (string, error) {
	digits, ok := strings.CutPrefix(s, "0x")
	if !ok || len(digits) != 40 {
		return "", ErrAddress
	}
	raw, err := hex.DecodeString(digits)
	if err != nil || bytes.Equal(raw, make([]byte, 20)) {
		return "", ErrAddress
	}
	want := checksumEVM(raw)
	// Mixed case is an EIP-55 checksum. A wrong one is a typing mistake.
	if digits != strings.ToLower(digits) && digits != strings.ToUpper(digits) && s != want {
		return "", ErrAddress
	}
	return want, nil
}

func verifyEVM(address string, message []byte, proof Proof) error {
	sig, err := hex.DecodeString(strings.TrimPrefix(strings.TrimSpace(proof.Signature), "0x"))
	if err != nil || len(sig) != 65 {
		return ErrSignature
	}
	v := sig[64]
	if v >= 27 {
		v -= 27
	}
	if v > 1 {
		return ErrSignature
	}
	// The library wants the recovery code first.
	key, _, err := ecdsa.RecoverCompact(append([]byte{v + 27}, sig[:64]...),
		keccak([]byte("\x19Ethereum Signed Message:\n"+strconv.Itoa(len(message))), message))
	if err != nil {
		return ErrSignature
	}
	if checksumEVM(keccak(key.SerializeUncompressed()[1:])[12:]) != address {
		return ErrSignature
	}
	return nil
}

func normalizeSolana(s string) (string, error) {
	raw, ok := decodeBase58(s)
	// The system program's address is 32 zero bytes. Nobody holds it.
	if !ok || len(raw) != ed25519.PublicKeySize || bytes.Equal(raw, make([]byte, 32)) {
		return "", ErrAddress
	}
	return s, nil
}

func verifySolana(address string, message []byte, proof Proof) error {
	key, ok := decodeBase58(address)
	if !ok || len(key) != ed25519.PublicKeySize {
		return ErrSignature
	}
	text := strings.TrimSpace(proof.Signature)
	sig, err := hex.DecodeString(strings.TrimPrefix(text, "0x"))
	if err != nil || len(sig) != ed25519.SignatureSize {
		if sig, ok = decodeBase58(text); !ok || len(sig) != ed25519.SignatureSize {
			return ErrSignature
		}
	}
	if !ed25519.Verify(key, message, sig) {
		return ErrSignature
	}
	return nil
}

const base58Digits = "123456789ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz"

func decodeBase58(s string) ([]byte, bool) {
	if s == "" || len(s) > 128 {
		return nil, false
	}
	n, base := new(big.Int), big.NewInt(58)
	for i := range len(s) {
		d := strings.IndexByte(base58Digits, s[i])
		if d < 0 {
			return nil, false
		}
		n.Add(n.Mul(n, base), big.NewInt(int64(d)))
	}
	zeros := len(s) - len(strings.TrimLeft(s, "1"))
	return append(make([]byte, zeros), n.Bytes()...), true
}

func normalizeBitcoin(s string) (string, error) {
	if lower := strings.ToLower(s); strings.HasPrefix(lower, "bc1") {
		// BIP 173: all of one case. Lower case is the usual spelling.
		if (s != lower && s != strings.ToUpper(s)) || !validSegwit(lower) {
			return "", ErrAddress
		}
		return lower, nil
	}
	raw, ok := decodeBase58(s)
	if !ok || len(raw) != 25 || (raw[0] != 0x00 && raw[0] != 0x05) {
		return "", ErrAddress
	}
	first := sha256.Sum256(raw[:21])
	second := sha256.Sum256(first[:])
	if !bytes.Equal(second[:4], raw[21:]) {
		return "", ErrAddress
	}
	return s, nil
}

// validSegwit checks a lower-case mainnet address (BIP 173 and BIP 350).
func validSegwit(s string) bool {
	const digits = "qpzry9x8gf2tvdw0s3jn54khce6mua7l"
	if len(s) > 90 || len(s) < 14 {
		return false
	}
	// "bc" expanded, then the data.
	values := []byte{3, 3, 0, 2, 3}
	for i := 3; i < len(s); i++ {
		d := strings.IndexByte(digits, s[i])
		if d < 0 {
			return false
		}
		values = append(values, byte(d)) //nolint:gosec // below 32
	}
	check := uint32(1)
	for _, v := range values {
		top := check >> 25
		check = (check&0x1ffffff)<<5 ^ uint32(v)
		for i, g := range []uint32{0x3b6a57b2, 0x26508e6d, 0x1ea119fa, 0x3d4233dd, 0x2a1462b3} {
			if top>>i&1 == 1 {
				check ^= g
			}
		}
	}
	version, data := values[5], values[6:len(values)-6]
	if version > 16 || (version == 0) != (check == 1) || (version != 0 && check != 0x2bc830a3) {
		return false
	}
	bits := len(data) * 5
	size, spare := bits/8, bits%8
	if spare > 4 || (len(data) > 0 && data[len(data)-1]&(1<<spare-1) != 0) {
		return false
	}
	if version == 0 {
		return size == 20 || size == 32
	}
	// Only 32 bytes has a meaning today (taproot). Money sent to other sizes
	// or versions can be taken by anybody.
	return version == 1 && size == 32
}
