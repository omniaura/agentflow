// Command afscrub scrubs PII, strips identity metadata, filters sensitive turns,
// and audits JSONL training datasets using AgentFlow's afprivacy/corpus engine.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/omniaura/agentflow/runtime/afprivacy/corpus"
)

func main() {
	var (
		inPath       = flag.String("in", "-", "input JSONL file path (or - for stdin)")
		outPath      = flag.String("out", "-", "output scrubbed JSONL file path (or - for stdout)")
		reportPath   = flag.String("report", "", "optional path to write JSON redaction/audit report (stdout if --audit-only)")
		modeStr      = flag.String("mode", "synthetic", "replacement mode: placeholder or synthetic")
		namesCSV     = flag.String("names", "", "comma-separated known person names to anonymize")
		allowHandles = flag.String("allow-handles", "", "comma-separated @handles to preserve verbatim")
		skipKeysCSV  = flag.String("skip-keys", "", "comma-separated JSON keys to leave untouched")
		strictDrop   = flag.Bool("strict-drop", false, "enable StrictDropPolicy (also drops private DM exports)")
		noDrop       = flag.Bool("no-drop", false, "scrub in place without dropping sensitive turns")
		auditOnly    = flag.Bool("audit-only", false, "scan input for residual PII without writing output; exits 2 if flagged")
		maxFindings  = flag.Int("max-findings", 50, "maximum per-line findings to include in audit report")
	)
	flag.Parse()

	mode, err := corpus.ParseMode(*modeStr)
	if err != nil {
		fatal(err)
	}

	drop := corpus.DefaultDropPolicy()
	if *strictDrop {
		drop = corpus.StrictDropPolicy()
	}
	if *noDrop {
		drop = corpus.DropPolicy{}
	}

	sc, err := corpus.New(corpus.Config{
		Mode:         mode,
		Drop:         &drop,
		KnownNames:   splitCSV(*namesCSV),
		AllowHandles: splitCSV(*allowHandles),
		SkipKeys:     splitCSV(*skipKeysCSV),
	})
	if err != nil {
		fatal(err)
	}

	var r io.Reader = os.Stdin
	if *inPath != "" && *inPath != "-" {
		f, err := os.Open(*inPath)
		if err != nil {
			fatal(err)
		}
		defer f.Close()
		r = f
	}

	ctx := context.Background()
	if *auditOnly {
		rep, err := sc.AuditJSONL(ctx, r, *maxFindings)
		if err != nil {
			fatal(err)
		}
		if err := writeJSON(*reportPath, rep); err != nil {
			fatal(err)
		}
		if rep.RecordsFlagged > 0 {
			os.Exit(2)
		}
		return
	}

	var w io.Writer = os.Stdout
	if *outPath != "" && *outPath != "-" {
		f, err := os.Create(*outPath)
		if err != nil {
			fatal(err)
		}
		defer f.Close()
		w = f
	}

	rep, err := sc.ScrubJSONL(ctx, r, w)
	if err != nil {
		fatal(err)
	}
	if *reportPath != "" {
		if err := writeJSON(*reportPath, rep); err != nil {
			fatal(err)
		}
	} else if *outPath != "" && *outPath != "-" {
		enc := json.NewEncoder(os.Stderr)
		enc.SetIndent("", "  ")
		_ = enc.Encode(rep)
	}
}

func splitCSV(s string) []string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	var out []string
	for _, part := range strings.Split(s, ",") {
		if p := strings.TrimSpace(part); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func writeJSON(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	if path == "" || path == "-" {
		_, err = os.Stdout.Write(b)
		return err
	}
	return os.WriteFile(path, b, 0o600)
}

func fatal(err error) {
	fmt.Fprintf(os.Stderr, "afscrub: %v\n", err)
	os.Exit(1)
}
