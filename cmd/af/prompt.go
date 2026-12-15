package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"unicode/utf8"

	"github.com/omniaura/agentflow/internal/bench"
	"github.com/spf13/cobra"
	"github.com/tiktoken-go/tokenizer"
)

func readText(cmd *cobra.Command, path string, limit int) (string, error) {
	r := cmd.InOrStdin()
	if path != "-" {
		file, err := os.Open(path)
		if err != nil {
			return "", err
		}
		defer file.Close()
		r = file
	}
	data, err := io.ReadAll(io.LimitReader(r, int64(limit)+1))
	if err != nil {
		return "", err
	}
	if len(data) > limit || !utf8.Valid(data) {
		return "", fmt.Errorf("%s: expected UTF-8 text up to %d bytes", path, limit)
	}
	return string(data), nil
}

func addPromptCommands(root *cobra.Command) {
	var inputs string
	render := &cobra.Command{Use: "render <file.af|->", Short: "Render a prompt locally without calling a model", Args: cobra.ExactArgs(1)}
	render.Flags().StringVar(&inputs, "inputs", "", "JSON file or - for stdin")
	sample := &cobra.Command{Use: "inputs <file.af|->", Short: "Print a starter JSON object for a prompt", Args: cobra.ExactArgs(1)}
	render.RunE = func(cmd *cobra.Command, args []string) error {
		src, err := readText(cmd, args[0], bench.MaxBytes)
		if err != nil {
			return err
		}
		values := "{}"
		if cmd == render && inputs != "" {
			if inputs == "-" && args[0] == "-" {
				return fmt.Errorf("choose stdin for either the template or the inputs")
			}
			values, err = readText(cmd, inputs, bench.MaxBytes)
			if err != nil {
				return err
			}
		}
		result := bench.Evaluate(bench.Request{Source: src, Values: values})
		if cmd == sample && result.Sample != "" && result.Code != "" {
			_, err = fmt.Fprintln(cmd.OutOrStdout(), result.Sample)
			return err
		}
		if result.Error != "" {
			return fmt.Errorf("%s", result.Error)
		}
		if cmd == sample {
			return fmt.Errorf("cannot generate a sample for this template")
		}
		if len(result.Titles) == 0 {
			return fmt.Errorf("no prompt to render")
		}
		_, err = io.WriteString(cmd.OutOrStdout(), result.Output)
		return err
	}
	sample.RunE = render.RunE
	var encoding string
	var limit int
	var machine bool
	count := &cobra.Command{Use: "tokens [file|-]", Short: "Count text tokens offline (stdin by default, excludes chat framing)", Args: cobra.MaximumNArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		path := "-"
		if len(args) > 0 {
			path = args[0]
		}
		if limit < 0 {
			return fmt.Errorf("--max must be nonnegative")
		}
		text, err := readText(cmd, path, 4<<20)
		if err != nil {
			return err
		}
		codec, err := tokenizer.Get(tokenizer.Encoding(encoding))
		if err != nil {
			return err
		}
		n, err := codec.Count(text)
		if err != nil {
			return err
		}
		if machine {
			err = json.NewEncoder(cmd.OutOrStdout()).Encode(map[string]any{"encoding": encoding, "tokens": n, "bytes": len(text)})
		} else {
			_, err = fmt.Fprintln(cmd.OutOrStdout(), n)
		}
		if err != nil {
			return err
		}
		if limit > 0 && n > limit {
			return fmt.Errorf("%d tokens exceeds budget of %d", n, limit)
		}
		return nil
	}}
	count.Flags().StringVar(&encoding, "encoding", "o200k_base", "Tokenizer encoding, e.g. cl100k_base")
	count.Flags().IntVar(&limit, "max", 0, "Fail above this many tokens (0 disables)")
	count.Flags().BoolVar(&machine, "json", false, "Print machine-readable counts")
	root.AddCommand(sample, render, count)
}
