package dev

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/omniaura/agentflow/internal/bench"
	"github.com/omniaura/agentflow/internal/studio"
	"github.com/spf13/cobra"
)

func CMD() *cobra.Command {
	var port uint16
	cmd := &cobra.Command{Use: "dev [directory]", Short: "Serve local .af documentation and an interactive prompt bench", Args: cobra.MaximumNArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		dir := "."
		if len(args) > 0 {
			dir = args[0]
		}
		root, err := os.OpenRoot(dir)
		if err != nil {
			return err
		}
		defer root.Close()
		files, err := catalog(root)
		if err != nil {
			return err
		}
		ln, err := net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", port))
		if err != nil {
			return err
		}
		defer ln.Close()
		host := ln.Addr().String()
		fmt.Fprintf(cmd.OutOrStdout(), "AgentFlow • http://%s • %d files (live)\n", host, len(files))
		server := http.Server{Handler: handler(host, root, files), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 15 * time.Second, IdleTimeout: 30 * time.Second}
		return server.Serve(ln)
	}}
	cmd.Flags().Uint16Var(&port, "port", 7331, "Loopback port (0 for automatic)")
	return cmd
}

func revision(b []byte) string { return fmt.Sprintf("%x", sha256.Sum256(b)) }

func skip(name string, d fs.DirEntry) bool {
	return name != "." && (strings.HasPrefix(d.Name(), ".") || d.Name() == "testdata" || d.Name() == "vendor" || d.Name() == "node_modules")
}

func catalog(root *os.Root) ([]studio.File, error) {
	files := []studio.File{}
	total := 0
	err := fs.WalkDir(root.FS(), ".", func(name string, d fs.DirEntry, e error) error {
		if e != nil {
			return e
		}
		if skip(name, d) {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() || filepath.Ext(name) != ".af" {
			return nil
		}
		data, err := readRegular(root, name, bench.MaxBytes)
		if err != nil {
			return err
		}
		total += len(data)
		if len(data) > bench.MaxBytes || total > 4<<20 || len(files) >= 500 {
			return fmt.Errorf("%s: use a smaller prompt directory (64 KiB per file, 4 MiB total, 500 files)", name)
		}
		if !utf8.Valid(data) || strings.IndexByte(string(data), 0) >= 0 {
			return fmt.Errorf("%s: expected UTF-8 text", name)
		}
		files = append(files, studio.File{Name: name, Source: string(data), Revision: revision(data)})
		return nil
	})
	return files, err
}

func sources(files []studio.File) map[string]string {
	snapshot := make(map[string]string, len(files))
	for _, f := range files {
		snapshot[f.Name] = f.Source
	}
	return snapshot
}

type project struct {
	mu    sync.Mutex
	root  *os.Root
	files []studio.File
}

func handler(host string, root *os.Root, files []studio.File) http.Handler {
	p := &project{root: root, files: files}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		current := p.files
		p.mu.Unlock()
		studio.Page(current, false).ServeHTTP(w, r)
	})
	mux.HandleFunc("POST /disk", p.disk)
	mux.HandleFunc("GET /favicon.ico", func(w http.ResponseWriter, r *http.Request) {
		http.ServeFileFS(w, r, studio.Assets, "assets/favicon.ico")
	})
	mux.Handle("GET /assets/", http.FileServerFS(studio.Assets))
	mux.HandleFunc("POST /preview", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			bench.Request
			Name, Title string
		}
		data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 6*bench.MaxBytes+128))
		if err != nil {
			http.Error(w, "Request too large or unreadable. Use at most 64 KiB of source and inputs.", http.StatusRequestEntityTooLarge)
			return
		}
		if json.Unmarshal(data, &in) != nil {
			http.Error(w, "Invalid preview request.", 400)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		p.mu.Lock()
		current := p.files
		p.mu.Unlock()
		json.NewEncoder(w).Encode(bench.EvaluatePrompt(in.Request, in.Name, sources(current), in.Title))
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
		w.Header().Set("Cache-Control", "no-store")
		if r.Host != host || r.Header.Get("Sec-Fetch-Site") == "cross-site" {
			http.Error(w, "Open the printed loopback address.", 403)
			return
		}
		if r.Method == http.MethodPost && (r.Header.Get("Origin") != "http://"+host || r.Header.Get("Content-Type") != "application/json") {
			http.Error(w, "Use the local bench.", 403)
			return
		}
		mux.ServeHTTP(w, r)
	})
}
