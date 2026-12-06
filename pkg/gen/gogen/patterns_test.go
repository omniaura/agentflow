package gogen_test

import (
	"bytes"
	"strings"
	"testing"

	"github.com/omniaura/agentflow/pkg/ast"
	"github.com/omniaura/agentflow/pkg/format"
	"github.com/omniaura/agentflow/pkg/gen/gogen"
	"github.com/omniaura/agentflow/pkg/lint"
)

func TestGenPatternsAndAgentWiring(t *testing.T) {
	src := []byte(`.title Link Helper

You answer questions about shared links.

.tool unfurl_x_post
.param url The X or Twitter status URL.
.param username The author username.
.param post_id The numeric status ID.

Fetches an X/Twitter post.

.pattern x_status_link
.match (i"https" | i"http") "://" [i"www." | i"mobile."] (i"x.com" | i"twitter.com") "/" <username:segment> (i"/status/" | i"/statuses/") <post_id:digits> [<url_tail>]
.call unfurl_x_post
.bind url $match
.bind username username
.bind post_id post_id

Matches X and Twitter status URLs and triggers unfurl_x_post.

.agent link_helper
.system Link Helper
.tools unfurl_x_post
.patterns x_status_link
.maxturns 4

Helps users with pasted X links.
`)

	diags, err := lint.Lint("links.af", src)
	if err != nil {
		t.Fatalf("lint: %v", err)
	}
	if len(diags) > 0 {
		t.Fatalf("unexpected lint diagnostics: %+v", diags)
	}

	formatted, err := format.Format("links.af", src)
	if err != nil {
		t.Fatalf("format: %v", err)
	}
	formatted2, err := format.Format("links.af", formatted)
	if err != nil {
		t.Fatalf("format2: %v", err)
	}
	if !bytes.Equal(formatted, formatted2) {
		t.Fatalf("format not idempotent:\n%s\n---\n%s", formatted, formatted2)
	}

	f, err := ast.NewFile("links.af", formatted)
	if err != nil {
		t.Fatalf("ast.NewFile: %v", err)
	}
	var out bytes.Buffer
	if err := gogen.GenFile(&out, f, "links"); err != nil {
		t.Fatalf("GenFile: %v", err)
	}
	code := out.String()
	for _, want := range []string{
		"var XStatusLinkPattern = afpattern.MustCompileRule",
		"type XStatusLinkMatch struct",
		"func ParseXStatusLink(text string) []XStatusLinkMatch",
		"var LinksPatterns = []*afpattern.Rule",
		"func NewLinksPromptParser() *afpattern.Parser",
		"PromptParser *afpattern.Parser",
		"OnPromptMatches func(",
		"promptParser.Run(",
	} {
		if !strings.Contains(code, want) {
			t.Errorf("generated code missing %q\n%s", want, code)
		}
	}
}

func TestLintPatternValidationErrors(t *testing.T) {
	src := []byte(`.tool unfurl_x_post
.param url The URL.
.param post_id The ID.

Fetches X post.

.pattern bad_pat
.match "https://x.com/" <user:segment>
.call unfurl_x_post
.bind url $match
.bind unknown_param user
`)
	diags, err := lint.Lint("bad.af", src)
	if err != nil {
		t.Fatalf("lint: %v", err)
	}
	var msgs []string
	for _, d := range diags {
		msgs = append(msgs, d.Message)
	}
	joined := strings.Join(msgs, "\n")
	if !strings.Contains(joined, `not a parameter of tool unfurl_x_post`) {
		t.Errorf("expected unknown param diagnostic, got:\n%s", joined)
	}
	if !strings.Contains(joined, `missing .bind for required parameter "post_id"`) {
		t.Errorf("expected missing required param diagnostic, got:\n%s", joined)
	}
}
