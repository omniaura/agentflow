package dev

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/omniaura/agentflow/internal/bench"
	"github.com/spf13/cobra"
)

type testCase struct {
	Name   string          `json:"name"`
	Prompt string          `json:"prompt"`
	Inputs json.RawMessage `json:"inputs"`
	Want   *string         `json:"want"`
}

func loadCases(root *os.Root, name string) ([]testCase, string, error) {
	data, err := readRegular(root, name, maxCases)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", err
	}
	var cases []testCase
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if !json.Valid(data) || dec.Decode(&cases) != nil || cases == nil {
		return nil, "", fmt.Errorf("%s: invalid case array", name)
	}
	seen := map[[2]string]bool{}
	for i, c := range cases {
		key := [2]string{c.Prompt, c.Name}
		if seen[key] || strings.TrimSpace(c.Name) == "" || c.Prompt == "" || c.Want == nil || !bytes.HasPrefix(c.Inputs, []byte("{")) {
			return nil, "", fmt.Errorf("%s: invalid or duplicate case %d", name, i+1)
		}
		seen[key] = true
	}
	return cases, revision(data), nil
}

func TestCMD() *cobra.Command {
	return &cobra.Command{Use: "test [directory|file.af|file.af.test.json]", Short: "Run saved prompt cases without calling a model", Args: cobra.MaximumNArgs(1), SilenceUsage: true, RunE: func(cmd *cobra.Command, args []string) error {
		target := "."
		if len(args) > 0 {
			target = filepath.Clean(args[0])
		}
		return runCases(cmd.OutOrStdout(), target)
	}}
}

func runCases(w io.Writer, target string) error {
	info, err := os.Lstat(target)
	if err != nil {
		return err
	}
	dir, only := target, ""
	if !info.IsDir() {
		if !info.Mode().IsRegular() || (!strings.HasSuffix(target, ".af") && !strings.HasSuffix(target, ".af.test.json")) {
			return errors.New("Choose a directory, .af file or .af.test.json file.")
		}
		dir, only = filepath.Dir(target), strings.TrimSuffix(filepath.Base(target), ".test.json")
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
	snapshot := sources(files)
	var suites []string
	if only != "" {
		suites = []string{only}
	} else {
		err = fs.WalkDir(root.FS(), ".", func(name string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if skip(name, d) {
				if d.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
			if strings.HasSuffix(name, ".af.test.json") {
				suites = append(suites, strings.TrimSuffix(name, ".test.json"))
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	total, failed := 0, 0
	for _, name := range suites {
		src, ok := snapshot[name]
		if !ok {
			return fmt.Errorf("%s: missing source file", name)
		}
		cases, _, err := loadCases(root, name+".test.json")
		if err != nil {
			return err
		}
		for _, c := range cases {
			total++
			var inputs bytes.Buffer
			if err := json.Compact(&inputs, c.Inputs); err != nil {
				return err
			}
			got := bench.EvaluatePrompt(bench.Request{Source: editorText(src), Values: inputs.String()}, name, snapshot, c.Prompt)
			label := fmt.Sprintf("%s / %q / %q", name, c.Prompt, c.Name)
			if got.Error != "" {
				failed++
				fmt.Fprintf(w, "FAIL %s — %s\n", label, got.Error)
			} else if got.Output != *c.Want {
				failed++
				fmt.Fprintf(w, "FAIL %s\n  want %q\n   got %q\n", label, *c.Want, got.Output)
			} else {
				fmt.Fprintln(w, "PASS", label)
			}
		}
	}
	if total == 0 {
		return errors.New("No saved cases found. Save a case in af dev first.")
	}
	fmt.Fprintf(w, "%d passed, %d failed\n", total-failed, failed)
	if failed > 0 {
		return errors.New("Prompt tests failed.")
	}
	return nil
}
