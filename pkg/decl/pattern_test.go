package decl

import (
	"strings"
	"testing"
)

func TestParsePattern(t *testing.T) {
	src := []byte(`.tool unfurl_x_post
.param url The X post URL.
.param username The X username.
.param post_id The numeric status ID.

Fetches an X post.

.pattern x_status_link
.match (i"https" | i"http") "://" [i"www." | i"mobile."] (i"x.com" | i"twitter.com") "/" <username:segment> (i"/status/" | i"/statuses/") <post_id:digits> [<url_tail>]
.call unfurl_x_post
.bind url $match
.bind username username
.bind post_id post_id

Matches X/Twitter status URLs.

.agent helper
.system none
.tools unfurl_x_post
.patterns x_status_link
Helps with pasted links.
`)
	f, err := Parse(src)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if len(f.Patterns) != 1 {
		t.Fatalf("len(Patterns) = %d, want 1", len(f.Patterns))
	}
	p := f.Patterns[0]
	if p.Name != "x_status_link" || p.Tool != "unfurl_x_post" {
		t.Fatalf("pattern = %+v", p)
	}
	if len(p.Matches) != 1 || len(p.Binds) != 3 {
		t.Fatalf("matches=%d binds=%d, want 1 and 3", len(p.Matches), len(p.Binds))
	}
	if len(f.Agents) != 1 || len(f.Agents[0].Patterns) != 1 || f.Agents[0].Patterns[0] != "x_status_link" {
		t.Fatalf("agent patterns = %+v", f.Agents)
	}
}

func TestParsePatternErrors(t *testing.T) {
	cases := []struct {
		name string
		src  string
		want string
	}{
		{
			name: "missing match",
			src:  ".pattern p\n.call foo\n",
			want: "needs at least one .match line",
		},
		{
			name: "missing call",
			src:  ".pattern p\n.match \"hello\"\n",
			want: "needs a .call line",
		},
		{
			name: "invalid pattern expr",
			src:  ".pattern p\n.match <x:badclass>\n.call foo\n",
			want: "unknown token class",
		},
		{
			name: "duplicate bind",
			src:  ".pattern p\n.match \"a\"\n.call foo\n.bind url $match\n.bind url \"x\"\n",
			want: `sets parameter "url" twice`,
		},
		{
			name: "duplicate pattern",
			src:  ".pattern p\n.match \"a\"\n.call foo\n\n.pattern p\n.match \"b\"\n.call foo\n",
			want: `pattern "p" is declared twice`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse([]byte(tc.src))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Parse err = %v, want substring %q", err, tc.want)
			}
		})
	}
}
