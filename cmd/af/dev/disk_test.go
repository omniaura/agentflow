package dev

import (
	"bytes"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func fixture(t *testing.T) (string, *project) {
	t.Helper()
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { root.Close() })
	return dir, &project{root: root}
}

func TestSaveAndConflict(t *testing.T) {
	_, p := fixture(t)
	orig := []byte(".title Greeting\r\nHello")
	if err := p.root.WriteFile("hello.af", orig, 0640); err != nil {
		t.Fatal(err)
	}
	in := diskRequest{Action: "save", Name: "hello.af", Revision: revision(orig), Source: ".title Greeting\nHi"}
	if _, err := p.apply(in); err != nil {
		t.Fatal(err)
	}
	got, _ := p.root.ReadFile(in.Name)
	info, _ := p.root.Stat(in.Name)
	if string(got) != ".title Greeting\r\nHi" || info.Mode().Perm() != 0640 {
		t.Fatal(string(got), info.Mode())
	}
	if _, err := p.apply(in); !errors.Is(err, conflict) {
		t.Fatal("stale save", err)
	}
	in.Revision = revision(got)
	if err := p.root.WriteFile(in.Name, []byte("editor"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := p.apply(in); !errors.Is(err, conflict) {
		t.Fatal(err)
	}
	if data, _ := p.root.ReadFile(in.Name); string(data) != "editor" {
		t.Fatal("lost external edit")
	}
	for _, name := range []string{"../hello.af", "new.af", "hello.af.test.json"} {
		in.Name = name
		if _, err := p.apply(in); err == nil {
			t.Fatalf("allowed %q", name)
		}
	}
}

func TestTestCases(t *testing.T) {
	dir, p := fixture(t)
	src := ".title Hello\nHello <!name>\n\n.title Other\n<!count int>"
	if err := p.root.WriteFile("one.af", []byte(src), 0644); err != nil {
		t.Fatal(err)
	}
	req := diskRequest{Action: "case", Name: "one.af", Revision: revision([]byte(src)), Title: "Hello", Label: "Ada", Values: `{"name":"Ada","extra":9007199254740993}`}
	got, err := p.apply(req)
	if err != nil || len(got.Cases) != 1 || !strings.Contains(got.Cases[0].Values, "9007199254740993") {
		t.Fatal(got, err)
	}
	if _, err := p.apply(req); err == nil {
		t.Fatal("duplicate accepted")
	}
	req.Title, req.Values = "Other", `{"count":2}`
	if _, err := p.apply(req); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	for _, target := range []string{dir, filepath.Join(dir, "one.af"), filepath.Join(dir, "one.af.test.json")} {
		buf.Reset()
		if err := runCases(&buf, target); err != nil || !strings.Contains(buf.String(), "2 passed") {
			t.Fatal(err, buf.String())
		}
	}
	if err := p.root.WriteFile("one.af", []byte(strings.Replace(src, "Hello <!", "Hey <!", 1)), 0644); err != nil {
		t.Fatal(err)
	}
	buf.Reset()
	if err := runCases(&buf, dir); err == nil || !strings.Contains(buf.String(), "1 passed, 1 failed") {
		t.Fatal(err, buf.String())
	}
}

func TestDiskGuards(t *testing.T) {
	dir, p := fixture(t)
	if err := p.root.WriteFile("one.af", []byte("hello"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("one.af", filepath.Join(dir, "link.af")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("one.af", filepath.Join(dir, "one.af.test.json")); err != nil {
		t.Fatal(err)
	}
	req := diskRequest{Action: "save", Name: "link.af", Revision: revision([]byte("hello")), Source: "bad"}
	if _, err := p.apply(req); err == nil {
		t.Fatal("saved symlink")
	}
	req.Action, req.Name, req.Title, req.Label, req.Values = "case", "one.af", "preview", "case", "{}"
	if _, err := p.apply(req); err == nil {
		t.Fatal("saved symlink suite")
	}
	h := handler("127.0.0.1:7331", p.root, nil)
	for _, origin := range []string{"", "https://example.org"} {
		r := httptest.NewRequest("POST", "http://127.0.0.1:7331/disk", strings.NewReader("{}"))
		r.Header.Set("Origin", origin)
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 403 {
			t.Fatal(w.Code)
		}
	}
}

func TestLineEndings(t *testing.T) {
	_, p := fixture(t)
	for _, newline := range []string{"\r", "\n", "\r\n"} {
		data := []byte("one" + newline + "two")
		if err := p.root.WriteFile("source.af", data, 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := p.apply(diskRequest{Action: "save", Name: "source.af", Revision: revision(data), Source: "one\nthree"}); err != nil {
			t.Fatal(err)
		}
		if saved, err := p.root.ReadFile("source.af"); err != nil || string(saved) != "one"+newline+"three" {
			t.Fatalf("newline %q: %q %v", newline, saved, err)
		}
	}
}

func TestInstallCheckedPreservesRacingEditor(t *testing.T) {
	for _, afterMove := range []bool{false, true} {
		_, p := fixture(t)
		write := func(name, text string) {
			t.Helper()
			if err := p.root.WriteFile(name, []byte(text), 0600); err != nil {
				t.Fatal(err)
			}
		}
		write("pending", "browser draft")
		if afterMove {
			write("captured", "original")
			write("prompt.af", "editor")
		} else {
			write("captured", "editor")
		}
		err := installChecked(p.root, "prompt.af", "pending", "captured", revision([]byte("original")), 1024)
		if !errors.Is(err, conflict) {
			t.Fatal(err)
		}
		if data, err := p.root.ReadFile("prompt.af"); err != nil || string(data) != "editor" {
			t.Fatal("lost editor save", string(data), err)
		}
	}
}
