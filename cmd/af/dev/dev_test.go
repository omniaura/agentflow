package dev

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestProject(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "nested", "testdata"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"greeting.af", "nested/testdata/fixture.af", ".private.af", "private.txt"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("Hello </option><script>bad()</script>"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("greeting.af", filepath.Join(dir, "link.af")); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	files, err := catalog(root)
	if err != nil || len(files) != 1 || files[0].Name != "greeting.af" {
		t.Fatal(files, err)
	}
	h := handler("127.0.0.1:7331", root, files)
	for _, tc := range []struct {
		url, method, origin string
		want                int
	}{
		{"http://127.0.0.1:7331/", "GET", "", 200},
		{"http://localhost:7331/", "GET", "", 403},
		{"http://127.0.0.1:7331/preview", "POST", "http://example.com", 403},
		{"http://127.0.0.1:7331/preview", "POST", "http://127.0.0.1:7331", 200},
	} {
		req := httptest.NewRequest(tc.method, tc.url, strings.NewReader(`{"Source":"Hello <!name>","Values":"{\"name\":\"Kim\"}"}`))
		req.Header.Set("Origin", tc.origin)
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		body := w.Body.String()
		if w.Code != tc.want || strings.Contains(body, "<script>bad()") || tc.method == "POST" && w.Code == 200 && !strings.Contains(body, "Hello Kim") {
			t.Errorf("%+v: %d %s", tc, w.Code, body)
		}
	}
}
