package lsp

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestSiblingPatternDoesNotPanicOnToolsCompletion(t *testing.T) {
	dir := t.TempDir()
	siblingPath := filepath.Join(dir, "patterns.af")
	siblingSrc := `.tool unfurl_x_post
.param url The URL.

Fetches an X post.

.pattern x_status_link
.match "https://x.com/" <user:segment> "/status/" <id:digits>
.call unfurl_x_post
.bind url $match

Matches X links.

.agent helper

Helps out.
`
	if err := os.WriteFile(siblingPath, []byte(siblingSrc), 0o600); err != nil {
		t.Fatalf("write sibling: %v", err)
	}

	mainPath := filepath.Join(dir, "main.af")
	mainSrc := ".title Main\nHi.\n\n.agent boss\n.tools \n"
	if err := os.WriteFile(mainPath, []byte(mainSrc), 0o600); err != nil {
		t.Fatalf("write main: %v", err)
	}

	doc := openAt(t, mainPath, mainSrc)
	items := doc.directiveCompletions(Position{Line: 4, Character: len(".tools ")}, []byte(".tools "))
	var labels []string
	for _, it := range items {
		labels = append(labels, it.Label)
	}
	if !slices.Contains(labels, "unfurl_x_post") {
		t.Fatalf("expected sibling tool unfurl_x_post in completions, got %v", labels)
	}
	if !slices.Contains(labels, "helper") {
		t.Fatalf("expected sibling agent helper in completions, got %v", labels)
	}
	if slices.Contains(labels, "x_status_link") {
		t.Fatalf("pattern x_status_link must not appear in .tools completions: %v", labels)
	}
}
