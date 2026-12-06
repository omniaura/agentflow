package lint

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/omniaura/agentflow/pkg/decl"
)

func TestLintPatternRegressions(t *testing.T) {
	t.Run("patterns directive anchors diagnostic at directive line", func(t *testing.T) {
		src := ".title A\nHi.\n\n.agent solo\n.patterns missing_pat\n"
		diags, err := Lint("patterns.af", []byte(src))
		if err != nil {
			t.Fatalf("Lint: %v", err)
		}
		if len(diags) != 1 {
			t.Fatalf("expected 1 diagnostic, got %+v", diags)
		}
		if diags[0].Line != 5 {
			t.Fatalf("expected AF011 on line 5 (.patterns), got line %d: %+v", diags[0].Line, diags[0])
		}
	})

	t.Run("directiveOffset matches indented directive lines", func(t *testing.T) {
		src := []byte(".agent solo\n  .patterns missing_pat\n")
		l := &linter{src: src}
		a := &decl.Agent{Start: 0, End: len(src)}
		want := strings.Index(string(src), ".patterns")
		if got := l.directiveOffset(a, ".patterns"); got != want {
			t.Fatalf("directiveOffset = %d, want %d", got, want)
		}
	})

	t.Run("rejects array parameter and optional-only capture for required param", func(t *testing.T) {
		src := `.tool fetch
.param tags []string
.param req The required param.

Fetches data.

.pattern p
.match "x" [<n:digits>]
.call fetch
.bind tags $match
.bind req n
`
		diags, err := Lint("arr.af", []byte(src))
		if err != nil {
			t.Fatalf("Lint: %v", err)
		}
		var msgs []string
		for _, d := range diags {
			msgs = append(msgs, d.Message)
		}
		joined := strings.Join(msgs, "\n")
		if !strings.Contains(joined, `must be a string or enum parameter`) {
			t.Fatalf("expected array param rejection, got:\n%s", joined)
		}
		if !strings.Contains(joined, `required parameter "req"`) {
			t.Fatalf("expected optional-only capture rejection, got:\n%s", joined)
		}
	})

	t.Run("rejects colliding pattern Go identifiers", func(t *testing.T) {
		src := `.tool fetch
.param url The URL.

Fetches data.

.pattern find-item
.match "a"
.call fetch
.bind url $match

.pattern find_item
.match "b"
.call fetch
.bind url $match
.pattern item2
.match "c"
.call fetch
.bind url $match

.pattern item_2
.match "d"
.call fetch
.bind url $match
`
		diags, err := Lint("collide.af", []byte(src))
		if err != nil {
			t.Fatalf("Lint: %v", err)
		}
		var msgs []string
		for _, d := range diags {
			msgs = append(msgs, d.Message)
		}
		joined := strings.Join(msgs, "\n")
		if !strings.Contains(joined, "find_item collides with pattern find-item") || !strings.Contains(joined, "item_2 collides with pattern item2") {
			t.Fatalf("expected Go identifier collision diagnostics for both pairs, got %+v", diags)
		}
	})

	t.Run("caches sibling reads across multiple patterns", func(t *testing.T) {
		dir := t.TempDir()
		sibPath := filepath.Join(dir, "tools.af")
		if err := os.WriteFile(sibPath, []byte(".tool fetch\n.param url The URL.\n\nFetches.\n"), 0o600); err != nil {
			t.Fatalf("write sibling: %v", err)
		}
		mainPath := filepath.Join(dir, "pats.af")
		mainSrc := `.pattern p1
.match "a"
.call fetch
.bind url $match

.pattern p2
.match "b"
.call fetch
.bind url $match

.pattern p3
.match "c"
.call fetch
.bind url $match
`
		if err := os.WriteFile(mainPath, []byte(mainSrc), 0o600); err != nil {
			t.Fatalf("write main: %v", err)
		}
		reads := 0
		diags, err := LintRead(mainPath, []byte(mainSrc), func(path string) ([]byte, error) {
			reads++
			return os.ReadFile(path)
		})
		if err != nil {
			t.Fatalf("LintRead: %v", err)
		}
		if len(diags) != 0 {
			t.Fatalf("unexpected diagnostics: %+v", diags)
		}
		if reads != 1 {
			t.Fatalf("expected sibling file to be read once across 3 patterns, got %d reads", reads)
		}
	})
}
