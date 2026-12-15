package dev

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"strings"

	"github.com/omniaura/agentflow/internal/bench"
	"github.com/omniaura/agentflow/internal/studio"
)

const maxCases = 2 << 20

var conflict = errors.New("File changed on disk. Reload before saving.")

func readRegular(root *os.Root, name string, limit int) ([]byte, error) {
	info, err := root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s: expected a regular file", name)
	}
	f, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	current, err := f.Stat()
	if err != nil || !os.SameFile(info, current) {
		return nil, conflict
	}
	data, err := io.ReadAll(io.LimitReader(f, int64(limit)+1))
	if len(data) > limit {
		return nil, fmt.Errorf("%s is too large", name)
	}
	return data, err
}

// Stage beside the destination. Never rename over a path another editor can
// create. Keep the displaced file until we have checked its actual contents.
func replace(root *os.Root, name, base string, data []byte, limit int) error {
	dir, err := root.OpenRoot(path.Dir(name))
	if err != nil {
		return err
	}
	defer dir.Close()
	target := path.Base(name)
	mode := fs.FileMode(0600)
	if base != "" {
		info, err := dir.Lstat(target)
		if err != nil || !info.Mode().IsRegular() {
			return conflict
		}
		mode = info.Mode().Perm()
		if mode&0222 == 0 {
			return fs.ErrPermission
		}
	}
	tmp := ".af-" + rand.Text()
	f, err := dir.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	defer dir.Remove(tmp)
	_, err = f.Write(data)
	if err == nil {
		err = f.Chmod(mode)
	}
	if err == nil {
		err = f.Sync()
	}
	if e := f.Close(); err == nil {
		err = e
	}
	if err != nil {
		return err
	}
	if base == "" {
		return dir.Link(tmp, target)
	}
	old, err := readRegular(dir, target, limit)
	if err != nil || revision(old) != base {
		return conflict
	}
	// Make sure this filesystem supports create-only hard links before
	// moving the original. The private directory doubles as a recovery
	// location if an editor takes the destination during the commit.
	recovery := tmp + ".recovery"
	if err := dir.Mkdir(recovery, 0700); err != nil {
		return err
	}
	defer dir.Remove(recovery) // Only succeeds if empty.
	probe := path.Join(recovery, "probe")
	if err := dir.Link(tmp, probe); err != nil {
		return err
	}
	if err := dir.Remove(probe); err != nil {
		return err
	}
	backup := path.Join(recovery, target)
	if err := dir.Rename(target, backup); err != nil {
		return err
	}
	return installChecked(dir, target, tmp, backup, base, limit)
}

// An external rename before the move is detected by reading the captured
// file. A rename after the move wins because Link never replaces a file.
func installChecked(dir *os.Root, target, tmp, backup, base string, limit int) error {
	captured, err := readRegular(dir, backup, limit)
	if err != nil || revision(captured) != base {
		if err := dir.Link(backup, target); err != nil {
			return fmt.Errorf("%w Previous version retained at %s", conflict, backup)
		}
		if err := dir.Remove(backup); err != nil {
			return err
		}
		return conflict
	}
	if err := dir.Link(tmp, target); err != nil {
		if !errors.Is(err, fs.ErrExist) && dir.Link(backup, target) == nil {
			_ = dir.Remove(backup)
			return err
		}
		return fmt.Errorf("%w Previous version retained at %s", conflict, backup)
	}
	return dir.Remove(backup)
}

type diskRequest struct {
	Action, Name, Revision, Source, Title, Label, Values, Since string
}
type diskReply struct {
	Version   string
	Files     *[]studio.File `json:",omitempty"`
	Cases     []browserCase
	CaseError string
}
type browserCase struct{ Title, Label, Values, Want string }

func (p *project) disk(w http.ResponseWriter, r *http.Request) {
	var in diskRequest
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 12*bench.MaxBytes+8192))
	if err != nil || json.Unmarshal(body, &in) != nil {
		http.Error(w, "Invalid request", 400)
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	reply, err := p.apply(in)
	if err != nil {
		status := 400
		if errors.Is(err, conflict) {
			status = 409
		}
		http.Error(w, err.Error(), status)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(reply)
}

func (p *project) apply(in diskRequest) (reply diskReply, err error) {
	files, err := catalog(p.root)
	if err != nil {
		return reply, err
	}
	p.files = files
	src, found := sources(files)[in.Name]
	if in.Action != "sync" && (!found || revision([]byte(src)) != in.Revision) {
		return reply, conflict
	}
	switch in.Action {
	case "sync":
	case "save":
		text := editorText(in.Source)
		if strings.Contains(src, "\r") && !strings.Contains(src, "\n") {
			text = strings.ReplaceAll(text, "\n", "\r")
		} else if strings.Contains(src, "\r\n") && !strings.Contains(strings.ReplaceAll(src, "\r\n", ""), "\n") {
			text = strings.ReplaceAll(text, "\n", "\r\n")
		}
		if len(text) > bench.MaxBytes || strings.IndexByte(text, 0) >= 0 {
			return reply, errors.New("Use at most 64 KiB of UTF-8 text.")
		}
		total := len(text) - len(src)
		for _, file := range files {
			total += len(file.Source)
		}
		if total > 4<<20 {
			return reply, errors.New("Project exceeds 4 MiB.")
		}
		if err := replace(p.root, in.Name, in.Revision, []byte(text), bench.MaxBytes); err != nil {
			return reply, err
		}
		files, err = catalog(p.root)
		if err != nil {
			return reply, err
		}
		p.files = files
	case "case":
	default:
		return reply, errors.New("Unknown action.")
	}
	var version bytes.Buffer
	for _, file := range files {
		fmt.Fprintf(&version, "%s\x00%s", file.Name, file.Revision)
	}
	reply.Version = revision(version.Bytes())
	if in.Since != reply.Version || in.Action != "sync" {
		reply.Files = &files
	}
	if !found {
		return reply, nil
	}
	name := in.Name + ".test.json"
	cases, base, err := loadCases(p.root, name)
	if err != nil {
		if in.Action == "case" {
			return reply, err
		}
		reply.CaseError = err.Error()
		return reply, nil
	}
	if in.Action == "case" {
		label := strings.TrimSpace(in.Label)
		if len(label) == 0 || len(label) > 400 || in.Title == "" {
			return reply, errors.New("Choose a prompt and enter a case name.")
		}
		for _, c := range cases {
			if c.Prompt == in.Title && c.Name == label {
				return reply, errors.New("That case name is already in use for this prompt.")
			}
		}
		result := bench.EvaluatePrompt(bench.Request{Source: editorText(src), Values: in.Values}, in.Name, sources(files), in.Title)
		if result.Error != "" {
			return reply, errors.New(result.Error)
		}
		cases = append(cases, testCase{label, in.Title, json.RawMessage(in.Values), &result.Output})
		data, err := json.MarshalIndent(cases, "", "  ")
		if err != nil {
			return reply, err
		}
		if len(data) >= maxCases {
			return reply, errors.New("Case file exceeds 2 MiB.")
		}
		if err := replace(p.root, name, base, append(data, '\n'), maxCases); err != nil {
			return reply, err
		}
	}
	for _, c := range cases {
		var compact bytes.Buffer
		if err := json.Compact(&compact, c.Inputs); err != nil {
			return reply, err
		}
		reply.Cases = append(reply.Cases, browserCase{c.Prompt, c.Name, compact.String(), *c.Want})
	}
	return reply, nil
}

// Browser textareas normalize line endings. Case snapshots use the same text.
func editorText(src string) string {
	return strings.ReplaceAll(strings.ReplaceAll(src, "\r\n", "\n"), "\r", "\n")
}
