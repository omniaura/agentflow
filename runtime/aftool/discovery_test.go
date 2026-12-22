package aftool

import (
	"fmt"
	"slices"
	"testing"
)

func ExampleUniqueActions() {
	type action struct{ Name, AccountAction string }
	candidates := []action{{"mail.search", "a/search"}, {"suite.search", "a/search"}, {"work.search", "b/search"}}
	for _, a := range UniqueActions(candidates, func(a action) string { return a.AccountAction }) {
		fmt.Println(a.Name)
	}
	// Output:
	// mail.search
	// work.search
}

func TestUniqueActions(t *testing.T) {
	in := []int{0, 1, 2, 3, 4, 5, 6}
	got := UniqueActions(in, func(i int) string { return []string{"", "a", "b", "a", "", "b", "c"}[i] })
	if !slices.Equal(got, []int{0, 1, 2, 4, 6}) || !slices.Equal(in, []int{0, 1, 2, 3, 4, 5, 6}) {
		t.Fatalf("got %v, input %v", got, in)
	}
	if UniqueActions([]int(nil), func(int) string { return "" }) != nil {
		t.Fatal("nil input changed")
	}
}
