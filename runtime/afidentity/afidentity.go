// Package afidentity tells apart what somebody says about an account and what
// they proved about it.
//
// A person who controls a profile can write any address or user name on it.
// That is a [Claimed] entry. It becomes [Proven] only when the holder of the
// account's key signed a [Statement] made for that profile, or when a sign-in
// provider named the account. Show the two differently: paying a claimed address
// trusts the profile, not the key.
//
// The package checks address formats and signatures. It makes no requests,
// stores nothing and holds no keys. The host keeps the exact message it issued,
// accepts it once and before it expires, and decides who may ask.
package afidentity

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"
)

// Standing is how much is known about an entry.
type Standing string

const (
	// Claimed: the owner of the profile wrote it there. Nothing else is known.
	Claimed Standing = "claimed"
	// Proven: the holder of the account confirmed it for this profile.
	Proven Standing = "proven"
)

var (
	// ErrAddress means that the text is not an address of the network.
	ErrAddress = errors.New("afidentity: not an address of this network")
	// ErrNetwork means that the host has no such network.
	ErrNetwork = errors.New("afidentity: unknown network")
	// ErrNotProvable means that addresses of the network can be claimed only.
	ErrNotProvable = errors.New("afidentity: this network has no signature check")
	// ErrSignature means that the signature is malformed or not from the address.
	ErrSignature = errors.New("afidentity: the signature does not match the address")
)

// Proof is what a wallet returned for a message.
type Proof struct {
	// Signature is the text the wallet gave.
	Signature string
	// Scheme names the key type where a network has more than one.
	Scheme string
}

// Network is one kind of address.
type Network struct {
	// Normalize returns the one spelling to store and compare, or ErrAddress.
	Normalize func(address string) (string, error)
	// Verify reports whether the holder of a normalized address signed message.
	// Nil means that the network's addresses can't be proven.
	Verify func(address string, message []byte, proof Proof) error
}

// Networks are the networks a host accepts, by the name it stores. Add your own
// next to [EVM], [Solana] and [Bitcoin].
type Networks map[string]Network

// Normalize checks address and returns its stored spelling.
func (n Networks) Normalize(network, address string) (string, error) {
	net, ok := n[network]
	if !ok || net.Normalize == nil {
		return "", ErrNetwork
	}
	return net.Normalize(strings.TrimSpace(address))
}

// Provable reports whether addresses of network can become Proven.
func (n Networks) Provable(network string) bool { return n[network].Verify != nil }

// Verify checks a proof for exactly the message the host stored. Never pass a
// message that came with the proof.
func (n Networks) Verify(network, address string, message []byte, proof Proof) error {
	net, ok := n[network]
	if !ok {
		return ErrNetwork
	}
	if net.Verify == nil {
		return ErrNotProvable
	}
	if len(message) == 0 {
		return ErrSignature
	}
	return net.Verify(address, message, proof)
}

// Statement is what the holder of an address signs. It names the profile, so a
// signature can't be moved to another one, and the site, so that one made
// elsewhere isn't accepted.
type Statement struct {
	ExpiresAt time.Time
	// Domain is the site that shows the profile, such as example.org.
	Domain string
	// Account is the host's permanent ID of the profile's owner.
	Account string
	// Label is a name a person recognizes, such as "@alice". Optional.
	Label string
	// Address is the normalized address.
	Address string
	// Nonce comes from NewNonce.
	Nonce string
}

// NewNonce returns 128 random bits as text.
func NewNonce() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("afidentity: nonce: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(b[:]), nil
}

// Message returns the one line to sign. It fits a wallet's window and a command
// line argument.
func (s Statement) Message() ([]byte, error) {
	if s.ExpiresAt.IsZero() || len(s.Nonce) < 16 {
		return nil, errors.New("afidentity: a statement needs an expiry and a nonce")
	}
	for name, v := range map[string]string{"domain": s.Domain, "account": s.Account, "address": s.Address} {
		if v == "" {
			return nil, fmt.Errorf("afidentity: a statement needs the %s", name)
		}
	}
	for _, v := range []string{s.Domain, s.Account, s.Label, s.Address, s.Nonce} {
		if !oneLine(v) {
			return nil, errors.New("afidentity: a field has a character that a one-line statement can't carry")
		}
	}
	profile := "account " + s.Account
	if s.Label != "" {
		profile = s.Label + " (" + profile + ")"
	}
	return []byte(strings.Join([]string{
		"I control " + s.Address + " and want it on the profile of " + profile + " on " + s.Domain,
		"purpose: profile-address",
		"nonce: " + s.Nonce,
		"expires: " + s.ExpiresAt.UTC().Format(time.RFC3339),
		"no transaction, no fee",
	}, " | ")), nil
}

// oneLine refuses what could forge another field or hide text.
func oneLine(s string) bool {
	return !strings.ContainsFunc(s, func(r rune) bool {
		return r == '|' || unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || (unicode.IsSpace(r) && r != ' ')
	})
}
