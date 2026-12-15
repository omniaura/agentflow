package dev

import (
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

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
		files, err := catalog(dir)
		if err != nil {
			return err
		}
		ln, err := net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", port))
		if err != nil {
			return err
		}
		defer ln.Close()
		host := ln.Addr().String()
		fmt.Fprintf(cmd.OutOrStdout(), "AgentFlow • http://%s • %d files (restart to refresh)\n", host, len(files))
		server := http.Server{Handler: handler(host, files), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 15 * time.Second, IdleTimeout: 30 * time.Second}
		return server.Serve(ln)
	}}
	cmd.Flags().Uint16Var(&port, "port", 7331, "Loopback port (0 for automatic)")
	return cmd
}

func catalog(dir string) ([]studio.File, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	var files []studio.File
	total := 0
	err = fs.WalkDir(root.FS(), ".", func(name string, d fs.DirEntry, e error) error {
		if e != nil {
			return e
		}
		if name != "." && (strings.HasPrefix(d.Name(), ".") || d.Name() == "testdata" || d.Name() == "vendor" || d.Name() == "node_modules") {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() || filepath.Ext(name) != ".af" {
			return nil
		}
		f, err := root.Open(name)
		if err != nil {
			return err
		}
		defer f.Close()
		data, err := io.ReadAll(io.LimitReader(f, bench.MaxBytes+1))
		if err != nil {
			return err
		}
		total += len(data)
		if len(data) > bench.MaxBytes || total > 4<<20 || len(files) >= 500 {
			return fmt.Errorf("%s: use a smaller prompt directory (64 KiB per file, 4 MiB total, 500 files)", name)
		}
		files = append(files, studio.File{Name: name, Source: string(data)})
		return nil
	})
	return files, err
}

func handler(host string, files []studio.File) http.Handler {
	snapshot := make(map[string]string, len(files))
	for _, f := range files {
		snapshot[f.Name] = f.Source
	}
	mux := http.NewServeMux()
	mux.Handle("GET /{$}", studio.Page(files, false))
	mux.HandleFunc("GET /favicon.ico", func(w http.ResponseWriter, r *http.Request) {
		http.ServeFileFS(w, r, studio.Assets, "assets/favicon.ico")
	})
	mux.Handle("GET /assets/", http.FileServerFS(studio.Assets))
	mux.HandleFunc("POST /preview", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Origin") != "http://"+host || r.Header.Get("Content-Type") != "application/json" {
			http.Error(w, "Use the local bench.", 403)
			return
		}
		var in struct {
			bench.Request
			Name string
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
		json.NewEncoder(w).Encode(bench.EvaluateProject(in.Request, in.Name, snapshot))
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
		w.Header().Set("Cache-Control", "no-store")
		if r.Host != host || r.Header.Get("Sec-Fetch-Site") == "cross-site" {
			http.Error(w, "Open the printed loopback address.", 403)
			return
		}
		mux.ServeHTTP(w, r)
	})
}
