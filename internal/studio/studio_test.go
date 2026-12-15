package studio

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

func TestInstallCommands(t *testing.T) {
	var page bytes.Buffer
	if err := Render(context.Background(), &page); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(page.String(), "cmd/af@main\naf dev ./prompts") {
		t.Fatal("install and dev must be separate commands")
	}
}

func TestEditorAssets(t *testing.T) {
	for _, public := range []bool{true, false} {
		var buf bytes.Buffer
		if err := page(nil, public).Render(context.Background(), &buf); err != nil {
			t.Fatal(err)
		}
		html := buf.String()
		for _, name := range []string{"prism.js", "highlight.js", "site.js", "project.js"} {
			if _, err := Assets.ReadFile("assets/" + name); err != nil {
				t.Fatal(err)
			}
			_, rest, ok := strings.Cut(html, `<script defer src="/assets/`+name+`"></script>`)
			if !ok {
				t.Fatalf("missing or out of order script %s (public=%v)", name, public)
			}
			html = rest
		}
		for _, id := range []string{"source", "values"} {
			if !strings.Contains(html, `<textarea id="`+id+`"`) {
				t.Fatalf("missing native editor %s", id)
			}
		}
	}
}
