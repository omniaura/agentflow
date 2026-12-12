package affleet

import (
	"slices"
	"testing"
	"time"
)

func TestSelection(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	candidates := []Candidate{
		{"busy", now, 80, 10, 2048}, {"depleted", now, 0, 100, 2048}, {"fresh", now, 80, 100, 2048}, {"small", now, 100, 100, 511},
		{"future", now.Add(time.Second), 100, 100, 2048}, {"expired", now.Add(-time.Minute), 100, 100, 2048},
		{"duplicate", now, 100, 100, 2048}, {"duplicate", now, 0, 100, 2048}, {"bad", now, 101, 100, 2048}, {"free", now, 80, 100, 512},
	}
	for _, tc := range []struct {
		name  string
		count int
		all   bool
		want  []string
	}{
		{"missing", 0, false, nil}, {"invalid", -1, false, nil}, {"ambiguous", 1, true, nil},
		{"single", 1, false, []string{"fresh"}}, {"many", 2, false, []string{"fresh", "free"}},
		{"all", 0, true, []string{"fresh", "free", "busy"}}, {"short", 9, false, []string{"fresh", "free", "busy"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := Policy{MaxAge: time.Minute, MinMemoryMiB: 512, Count: tc.count, All: tc.all}
			if got := p.Select("job", now, candidates); !slices.Equal(got, tc.want) {
				t.Fatalf("got %v want %v", got, tc.want)
			}
		})
	}
}
func TestBalance(t *testing.T) {
	now := time.Now()
	c := []Candidate{{"a", now, 50, 50, 1024}, {"b", now, 50, 50, 1024}}
	p := Policy{MaxAge: time.Minute, MinMemoryMiB: 512, Count: 1}
	seen := map[string]bool{}
	for _, r := range "abcdefghijklmnop" {
		first := p.Select(string(r), now, c)
		slices.Reverse(c)
		if len(first) != 1 || !slices.Equal(first, p.Select(string(r), now, c)) {
			t.Fatal("unstable selection")
		}
		seen[first[0]] = true
	}
	if len(seen) != 2 {
		t.Fatal("all tasks picked the same worker")
	}
}
