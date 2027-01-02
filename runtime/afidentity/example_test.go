package afidentity_test

import (
	"fmt"
	"time"

	"github.com/omniaura/agentflow/runtime/afidentity"
)

func Example() {
	networks := afidentity.Networks{"ethereum": afidentity.EVM(), "bitcoin": afidentity.Bitcoin()}

	address, err := networks.Normalize("ethereum", "0x7e5f4552091a69125d5dfcb7b8c2659029395bdf")
	fmt.Println(address, err)

	// Store this message, show it, and verify the signature against what you stored.
	message, _ := afidentity.Statement{
		Domain: "example.org", Account: "42", Label: "@alice", Address: address,
		Nonce: "use-NewNonce-here", ExpiresAt: time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC),
	}.Message()
	fmt.Println(string(message))

	err = networks.Verify("ethereum", address, message, afidentity.Proof{Signature: "0x00"})
	fmt.Println(err)
	fmt.Println(networks.Provable("bitcoin"))
	// Output:
	// 0x7E5F4552091A69125d5DfCb7b8C2659029395Bdf <nil>
	// I control 0x7E5F4552091A69125d5DfCb7b8C2659029395Bdf and want it on the profile of @alice (account 42) on example.org | purpose: profile-address | nonce: use-NewNonce-here | expires: 2030-01-01T00:00:00Z | no transaction, no fee
	// afidentity: the signature does not match the address
	// false
}
