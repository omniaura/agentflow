package aftool_test

import (
	"fmt"
	"github.com/omniaura/agentflow/runtime/aftool"
	"testing"
)

func ExampleGrants_AllowsAny() {
	granted := aftool.NewGrants([]string{"docs.read"})
	fmt.Println(granted.AllowsAny([]string{"docs.read", "docs.manage"}))
	fmt.Println(granted.AllowsAny([]string{"docs.write"}))
	// Output:
	// true
	// false
}

func TestGrantAlternatives(t *testing.T) {
	var unknown aftool.Grants
	if unknown.AllowsAny([]string{"read"}) {
		t.Fatal("unknown grant")
	}
	g := aftool.NewGrants([]string{"read", "", "  ", "bad token"})
	for _, req := range [][]string{nil, {""}, {" "}, {"bad token"}, {"Read"}, {"write"}, {"rea"}, {"read "}} {
		if g.AllowsAny(req) {
			t.Fatalf("unexpected grant for %q", req)
		}
	}
	if !g.AllowsAny([]string{"other", "read"}) {
		t.Fatal("matching alternative missed")
	}
}
