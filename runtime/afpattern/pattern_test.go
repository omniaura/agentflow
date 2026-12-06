package afpattern_test

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/omniaura/agentflow/runtime/afpattern"
)

func xStatusRule() *afpattern.Rule {
	return afpattern.MustCompileRule(afpattern.RuleSpec{
		Name: "x_status_link",
		Tool: "unfurl_x_post",
		Patterns: []string{
			`(i"https" | i"http") "://" [i"www." | i"mobile."] (i"x.com" | i"twitter.com") "/" <username:segment> (i"/status/" | i"/statuses/") <post_id:digits> [<url_tail>]`,
		},
		Binds: []afpattern.Bind{
			{Param: "url", Source: "$match"},
			{Param: "username", Source: "username"},
			{Param: "post_id", Source: "post_id"},
		},
	})
}

func youtubeRule() *afpattern.Rule {
	return afpattern.MustCompileRule(afpattern.RuleSpec{
		Name: "youtube_link",
		Tool: "unfurl_youtube",
		Patterns: []string{
			`(i"https" | i"http") "://" [i"www." | i"m."] i"youtube.com/watch" <query:url_query> [<url_fragment>]`,
			`(i"https" | i"http") "://" [i"www." | i"m."] i"youtube.com/shorts/" <video_id:segment> [<url_tail>]`,
			`(i"https" | i"http") "://" [i"www." | i"m."] i"youtube.com/live/" <video_id:segment> [<url_tail>]`,
			`(i"https" | i"http") "://" i"youtu.be/" <video_id:segment> [<url_tail>]`,
		},
		Binds: []afpattern.Bind{
			{Param: "url", Source: "$match"},
			{Param: "video_id", Source: "video_id"},
		},
	})
}

func webLinkRule() *afpattern.Rule {
	return afpattern.MustCompileRule(afpattern.RuleSpec{
		Name: "web_link",
		Tool: "unfurl_article",
		Patterns: []string{
			`(i"https" | i"http") "://" <host:host> [<url_path>] [<url_tail>]`,
		},
		Binds: []afpattern.Bind{
			{Param: "url", Source: "$match"},
			{Param: "host", Source: "host"},
		},
	})
}

func TestXStatusLinkMatching(t *testing.T) {
	rule := xStatusRule()
	cases := []struct {
		name     string
		prompt   string
		wantURL  string
		wantUser string
		wantID   string
	}{
		{
			name:     "x.com status",
			prompt:   "Look at https://x.com/sama/status/1890123456789012345 please",
			wantURL:  "https://x.com/sama/status/1890123456789012345",
			wantUser: "sama",
			wantID:   "1890123456789012345",
		},
		{
			name:     "twitter.com mobile with query and trailing punctuation",
			prompt:   "Check (https://mobile.twitter.com/jack/status/20?s=20&t=abc)!",
			wantURL:  "https://mobile.twitter.com/jack/status/20?s=20&t=abc",
			wantUser: "jack",
			wantID:   "20",
		},
		{
			name:     "uppercase scheme and host",
			prompt:   "HTTPS://WWW.X.COM/OpenAI/statuses/123456789.",
			wantURL:  "HTTPS://WWW.X.COM/OpenAI/statuses/123456789",
			wantUser: "OpenAI",
			wantID:   "123456789",
		},
		{
			name:     "adjacent CJK punctuation",
			prompt:   "看看这个https://x.com/karpathy/status/999888777。",
			wantURL:  "https://x.com/karpathy/status/999888777",
			wantUser: "karpathy",
			wantID:   "999888777",
		},
		{
			name:   "non-status x.com profile does not match x_status_link",
			prompt: "Profile https://x.com/karpathy is not a status link",
		},
		{
			name:   "non-numeric status id does not match",
			prompt: "Broken https://x.com/karpathy/status/notanumber link",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			matches := rule.Parse(tc.prompt)
			if tc.wantURL == "" {
				if len(matches) != 0 {
					t.Fatalf("expected 0 matches, got %+v", matches)
				}
				return
			}
			if len(matches) != 1 {
				t.Fatalf("expected 1 match, got %d (%+v)", len(matches), matches)
			}
			m := matches[0]
			if m.Text != tc.wantURL {
				t.Errorf("Text = %q, want %q", m.Text, tc.wantURL)
			}
			if tc.prompt[m.Start:m.End] != tc.wantURL {
				t.Errorf("slice [%d:%d] = %q, want %q", m.Start, m.End, tc.prompt[m.Start:m.End], tc.wantURL)
			}
			if m.Args["username"] != tc.wantUser {
				t.Errorf("username = %q, want %q", m.Args["username"], tc.wantUser)
			}
			if m.Args["post_id"] != tc.wantID {
				t.Errorf("post_id = %q, want %q", m.Args["post_id"], tc.wantID)
			}
			if m.Args["url"] != tc.wantURL {
				t.Errorf("url = %q, want %q", m.Args["url"], tc.wantURL)
			}
		})
	}
}

func TestPriorityParserMultiLinkTypes(t *testing.T) {
	parser := afpattern.NewParser(xStatusRule(), youtubeRule(), webLinkRule())
	prompt := "Compare https://x.com/alice/status/42, https://youtu.be/dQw4w9WgXcQ?t=10, https://www.youtube.com/watch?v=abc123XYZ00, and https://en.wikipedia.org/wiki/Go_(programming_language)."
	matches := parser.Parse(prompt)
	if len(matches) != 4 {
		t.Fatalf("expected 4 matches, got %d: %+v", len(matches), matches)
	}
	want := []struct {
		rule string
		tool string
		text string
	}{
		{"x_status_link", "unfurl_x_post", "https://x.com/alice/status/42"},
		{"youtube_link", "unfurl_youtube", "https://youtu.be/dQw4w9WgXcQ?t=10"},
		{"youtube_link", "unfurl_youtube", "https://www.youtube.com/watch?v=abc123XYZ00"},
		{"web_link", "unfurl_article", "https://en.wikipedia.org/wiki/Go_(programming_language)"},
	}
	for i, w := range want {
		if matches[i].Rule != w.rule || matches[i].Tool != w.tool || matches[i].Text != w.text {
			t.Errorf("match[%d] = (%s, %s, %q), want (%s, %s, %q)",
				i, matches[i].Rule, matches[i].Tool, matches[i].Text, w.rule, w.tool, w.text)
		}
	}
}

func TestParserRunDispatchesToolsAndPreservesErrors(t *testing.T) {
	parser := afpattern.NewParser(xStatusRule(), youtubeRule())
	prompt := "Read https://x.com/bob/status/100 and watch https://youtu.be/dQw4w9WgXcQ"

	var called []string
	results := parser.Run(context.Background(), prompt, func(_ context.Context, toolName, argsJSON string) (string, error) {
		called = append(called, toolName)
		var args map[string]string
		if err := json.Unmarshal([]byte(argsJSON), &args); err != nil {
			t.Fatalf("invalid json args: %v", err)
		}
		if toolName == "unfurl_x_post" {
			return "Post body for " + args["post_id"], nil
		}
		return "", errors.New("transcript unavailable")
	})

	if len(results) != 2 {
		t.Fatalf("expected 2 results, got %d", len(results))
	}
	if len(called) != 2 || called[0] != "unfurl_x_post" || called[1] != "unfurl_youtube" {
		t.Fatalf("called = %v, want [unfurl_x_post unfurl_youtube]", called)
	}
	if results[0].Err != nil || results[0].Output != "Post body for 100" {
		t.Errorf("results[0] = %+v", results[0])
	}
	if results[1].Err == nil || results[1].Err.Error() != "transcript unavailable" {
		t.Errorf("results[1] error = %v, want transcript unavailable", results[1].Err)
	}
}

func TestLinearTimeNoBacktrackingOnAdversarialInput(t *testing.T) {
	parser := afpattern.NewParser(xStatusRule(), youtubeRule(), webLinkRule())
	// Classic adversarial input that triggers catastrophic backtracking in naive regexes:
	// repeated near-matching prefixes with no valid terminator.
	var sb strings.Builder
	for range 5000 {
		sb.WriteString("https://x.com/user/status/not_digits ")
	}
	sb.WriteString("https://x.com/real/status/9876543210")
	input := sb.String()

	start := time.Now()
	matches := parser.Parse(input)
	elapsed := time.Since(start)

	if elapsed > 2*time.Second {
		t.Fatalf("parsing adversarial input took %v; expected linear time", elapsed)
	}
	if len(matches) != 5001 {
		t.Fatalf("expected 5001 matches (5000 web_link + 1 x_status_link), got %d", len(matches))
	}
	last := matches[len(matches)-1]
	if last.Rule != "x_status_link" || last.Args["post_id"] != "9876543210" {
		t.Fatalf("last match = %+v", last)
	}
}

func TestCompileErrors(t *testing.T) {
	invalid := []string{
		"",
		`"unterminated`,
		`<>`,
		`<bad-name:word>`,
		`<user:unknown_class>`,
		`("a" | )`,
		`("a"`,
		`["a"`,
		`bareword`,
	}
	for _, expr := range invalid {
		if _, err := afpattern.Compile(expr); err == nil {
			t.Errorf("Compile(%q) succeeded, expected error", expr)
		}
	}
}

func TestVerticalTabAndFormFeedWhitespaceBoundary(t *testing.T) {
	rule := afpattern.MustCompileRule(afpattern.RuleSpec{
		Name:     "cmd",
		Tool:     "run",
		Patterns: []string{`"check" " " <target:word>`},
		Binds:    []afpattern.Bind{{Param: "target", Source: "target"}},
	})
	for _, input := range []string{"\fcheck order", "\vcheck order"} {
		matches := rule.Parse(input)
		if len(matches) != 1 || matches[0].Args["target"] != "order" {
			t.Errorf("Parse(%q) = %+v, want 1 match with target=order", input, matches)
		}
	}
}

func TestCompileRuleRejectsUnknownCaptureBind(t *testing.T) {
	_, err := afpattern.CompileRule(afpattern.RuleSpec{
		Name:     "bad_bind",
		Tool:     "fetch",
		Patterns: []string{`"id:" <id:digits>`},
		Binds: []afpattern.Bind{
			{Param: "id", Source: "missing_cap"},
		},
	})
	if err == nil {
		t.Fatal("expected CompileRule to reject unknown capture bind")
	}

	// Valid: declared capture, $match, and constant.
	if _, err := afpattern.CompileRule(afpattern.RuleSpec{
		Name:     "good_bind",
		Tool:     "fetch",
		Patterns: []string{`"id:" <id:digits>`},
		Binds: []afpattern.Bind{
			{Param: "raw", Source: "$match"},
			{Param: "id", Source: "id"},
			{Param: "kind", Source: "ticket", Const: true},
		},
	}); err != nil {
		t.Fatalf("unexpected error for valid binds: %v", err)
	}
}

func TestParserRunBoundsDispatches(t *testing.T) {
	rule := afpattern.MustCompileRule(afpattern.RuleSpec{
		Name:     "hit",
		Tool:     "echo",
		Patterns: []string{`"hit" <n:digits>`},
		Binds:    []afpattern.Bind{{Param: "n", Source: "n"}},
	})
	var sb strings.Builder
	for i := range 150 {
		if i > 0 {
			sb.WriteByte(' ')
		}
		sb.WriteString("hit")
		sb.WriteString(strconv.Itoa(i))
	}
	p := afpattern.NewParser(rule)
	all := p.Parse(sb.String())
	if len(all) != 150 {
		t.Fatalf("Parse should stay unbounded, got %d matches", len(all))
	}
	calls := 0
	results := p.Run(context.Background(), sb.String(), func(_ context.Context, _, _ string) (string, error) {
		calls++
		return "ok", nil
	})
	if calls != afpattern.MaxPatternCalls || len(results) != afpattern.MaxPatternCalls {
		t.Fatalf("Run dispatched %d calls (%d results), want cap %d", calls, len(results), afpattern.MaxPatternCalls)
	}
}

func TestOptionalPrefixWildcardAndNonEmptyAlternatives(t *testing.T) {
	// Optional wildcard prefix before required group must preserve wildcard first-set.
	r1 := afpattern.MustCompileRule(afpattern.RuleSpec{
		Name:     "bang",
		Tool:     "t",
		Patterns: []string{`[<w:word>] ("!" | "?")`},
	})
	m1 := r1.Parse("hello!")
	if len(m1) != 1 || m1[0].Text != "hello!" {
		t.Fatalf("expected full match hello!, got %+v", m1)
	}

	// Empty-matching first alternative must not shadow consuming second alternative.
	r2 := afpattern.MustCompileRule(afpattern.RuleSpec{
		Name:     "alt",
		Tool:     "t",
		Patterns: []string{`(["!"] | "hello")`},
	})
	m2 := r2.Parse("say hello now")
	if len(m2) != 1 || m2[0].Text != "hello" {
		t.Fatalf("expected hello match, got %+v", m2)
	}

	// Repeated optional groups must not backtrack exponentially.
	expr := strings.Repeat(`["a" " "] `, 30) + `"z"`
	r3 := afpattern.MustCompileRule(afpattern.RuleSpec{
		Name:     "opt",
		Tool:     "t",
		Patterns: []string{expr},
	})
	prompt := strings.Repeat("a ", 30) + "b"
	if got := r3.Parse(prompt); len(got) != 0 {
		t.Fatalf("expected 0 matches, got %+v", got)
	}
}

func TestURLTailKeepsQueryPunctBeforeFragment(t *testing.T) {
	r := afpattern.MustCompileRule(afpattern.RuleSpec{
		Name:     "url",
		Tool:     "fetch",
		Patterns: []string{`"https://" <host:host> <path:url_path> [<url_tail>]`},
		Binds:    []afpattern.Bind{{Param: "url", Source: "$match"}},
	})
	m := r.Parse("See https://example.com/search?q=hi!#frag.")
	if len(m) != 1 || m[0].Text != "https://example.com/search?q=hi!#frag" {
		t.Fatalf("got %+v", m)
	}
	m2 := r.Parse("See https://example.com/search?q=hi!")
	if len(m2) != 1 || m2[0].Text != "https://example.com/search?q=hi" {
		t.Fatalf("got %+v", m2)
	}
}
