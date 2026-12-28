// Package corpus provides one-way PII scrubbing, anonymization, and sensitive-turn
// filtering for AI training datasets on top of github.com/omniaura/agentflow/runtime/afprivacy.
//
// While afprivacy replaces private values with reversible per-conversation placeholders
// for live model requests, corpus is strictly one-way:
//
//   - Each record is scrubbed with a fresh 32-byte ephemeral random key that is
//     discarded immediately after the record finishes. No mapping table is kept and
//     values cannot be correlated across records or users.
//   - Identity metadata fields (uid, email, display_name, handle, ip, etc.) are
//     stripped from JSON objects before output.
//   - Ephemeral afprivacy placeholders are rewritten either to clean typed brackets
//     ([EMAIL_1], [PERSON_1]) or natural per-record synthetic surrogates
//     (Alex Rivera, alex.rivera@example.com) while secrets and financial IDs stay
//     explicitly redacted.
//   - Records containing credentials, payment/government IDs, or medical/HIPAA
//     signals can be dropped outright via DropPolicy.
//   - Audit reports count redactions and drops by kind/reason and never include
//     raw private values.
package corpus

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"

	"github.com/omniaura/agentflow/runtime/afprivacy"
)

// Extra afprivacy.Kind values detected by CorpusRules.
const (
	SignedURL afprivacy.Kind = "SIGNEDURL"
	Crypto    afprivacy.Kind = "CRYPTO"
	Handle    afprivacy.Kind = "HANDLE"
	UserID    afprivacy.Kind = "USERID"
)

// Mode controls how detected private values appear in scrubbed output.
type Mode int

const (
	// ModePlaceholder writes canonical typed placeholders such as [EMAIL_1] and [PERSON_1].
	ModePlaceholder Mode = iota
	// ModeSynthetic writes natural per-record synthetic values for human-facing fields
	// (names, emails, phones, addresses, handles) and explicit redaction markers for
	// secrets, cards, SSNs, IBANs, signed URLs, and crypto addresses.
	ModeSynthetic
)

// ParseMode parses "placeholder" or "synthetic".
func ParseMode(s string) (Mode, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "placeholder", "brackets":
		return ModePlaceholder, nil
	case "synthetic", "natural":
		return ModeSynthetic, nil
	default:
		return ModePlaceholder, fmt.Errorf("corpus: unknown mode %q (want placeholder or synthetic)", s)
	}
}

// DropPolicy controls which records are dropped instead of emitted after scrubbing.
type DropPolicy struct {
	// DropSecrets drops records containing detected API keys, passwords, tokens,
	// private keys, or credential/2FA/password-reset flows.
	DropSecrets bool
	// DropFinancial drops records containing payment cards, SSNs, IBANs,
	// crypto seed phrases, or bank/routing details.
	DropFinancial bool
	// DropMedical drops records containing clinical/HIPAA medical-record signals.
	DropMedical bool
	// DropPrivateDM drops records containing third-party private DM/SMS export cues.
	DropPrivateDM bool
	// MaxPIIPerRecord drops any record with more than this many distinct PII values
	// (0 disables the cap). Useful for filtering contact dumps or address books.
	MaxPIIPerRecord int
}

// DefaultDropPolicy returns the recommended policy for shared model training.
func DefaultDropPolicy() DropPolicy {
	return DropPolicy{
		DropSecrets:     true,
		DropFinancial:   true,
		DropMedical:     true,
		DropPrivateDM:   false,
		MaxPIIPerRecord: 20,
	}
}

// StrictDropPolicy drops private DMs as well and lowers the PII-density cap.
func StrictDropPolicy() DropPolicy {
	return DropPolicy{
		DropSecrets:     true,
		DropFinancial:   true,
		DropMedical:     true,
		DropPrivateDM:   true,
		MaxPIIPerRecord: 12,
	}
}

// Config configures a Scrubber.
type Config struct {
	Mode Mode
	// Drop controls row-level filtering. If nil, DefaultDropPolicy() is used.
	Drop *DropPolicy
	// Detectors replaces the default detector set (afprivacy.Rules() + CorpusRules()).
	// ExtraDetectors appends to the default set instead.
	Detectors      []afprivacy.Detector
	ExtraDetectors []afprivacy.Detector
	// KnownNames are personal names to detect and anonymize via afprivacy.KnownNames.
	KnownNames []string
	// KnownValues maps kinds to exact private strings (handles, orgs, account IDs, etc.).
	KnownValues map[afprivacy.Kind][]string
	// Allow reports values to keep unchanged (for example public product handles or domains).
	Allow func(kind afprivacy.Kind, value string) bool
	// AllowHandles lists @handles (with or without leading @) to preserve verbatim.
	AllowHandles []string
	// IdentityKeys overrides the default set of JSON object keys stripped from records.
	// If nil, DefaultIdentityKeys() is used.
	IdentityKeys []string
	// SkipKeys lists JSON object keys whose string values are left untouched (e.g. "id", "kind").
	SkipKeys []string
	// KeepIdentityKeys disables automatic stripping of IdentityKeys when true.
	KeepIdentityKeys bool
}

// DefaultIdentityKeys returns JSON metadata keys removed from records before training.
func DefaultIdentityKeys() []string {
	return []string{
		"uid", "user_id", "userid", "owner_uid", "owner_id",
		"email", "user_email", "author_email",
		"phone", "phone_number",
		"handle", "username", "user_name",
		"display_name", "displayname", "full_name", "fullname",
		"author", "account_id", "customer_id",
		"ip", "ip_address", "remote_addr",
	}
}

// Scrubber performs one-way PII scrubbing and filtering over text and JSONL datasets.
// It is safe for concurrent use.
type Scrubber struct {
	cfg          Config
	drop         DropPolicy
	detectors    []afprivacy.Detector
	identityKeys map[string]bool
	skipKeys     map[string]bool
	allowFn      func(afprivacy.Kind, string) bool
}

// New constructs a Scrubber.
func New(cfg Config) (*Scrubber, error) {
	drop := DefaultDropPolicy()
	if cfg.Drop != nil {
		drop = *cfg.Drop
	}

	allowHandles := map[string]bool{}
	for _, h := range defaultAllowedHandles {
		allowHandles[strings.ToLower(h)] = true
	}
	for _, h := range cfg.AllowHandles {
		h = strings.TrimPrefix(strings.ToLower(strings.TrimSpace(h)), "@")
		if h != "" {
			allowHandles[h] = true
		}
	}

	var detectors []afprivacy.Detector
	if len(cfg.Detectors) > 0 {
		detectors = slices.Clone(cfg.Detectors)
	} else {
		detectors = []afprivacy.Detector{
			afprivacy.Rules(),
			CorpusRules(allowHandles),
		}
	}
	if len(cfg.KnownNames) > 0 {
		detectors = append(detectors, afprivacy.KnownNames(cfg.KnownNames...))
	}
	if len(cfg.KnownValues) > 0 {
		kinds := slices.Sorted(maps.Keys(cfg.KnownValues))
		for _, k := range kinds {
			if vals := cfg.KnownValues[k]; len(vals) > 0 {
				detectors = append(detectors, afprivacy.Known(k, vals...))
			}
		}
	}
	detectors = append(detectors, cfg.ExtraDetectors...)

	idKeys := map[string]bool{}
	if !cfg.KeepIdentityKeys {
		src := cfg.IdentityKeys
		if src == nil {
			src = DefaultIdentityKeys()
		}
		for _, k := range src {
			idKeys[strings.ToLower(strings.TrimSpace(k))] = true
		}
	}

	skipKeys := map[string]bool{}
	for _, k := range cfg.SkipKeys {
		skipKeys[strings.ToLower(strings.TrimSpace(k))] = true
	}

	return &Scrubber{
		cfg:          cfg,
		drop:         drop,
		detectors:    detectors,
		identityKeys: idKeys,
		skipKeys:     skipKeys,
		allowFn:      cfg.Allow,
	}, nil
}

// TextResult is the outcome of scrubbing a single text string.
type TextResult struct {
	Text       string
	Dropped    bool
	DropReason string
	Counts     map[afprivacy.Kind]int
}

// RecordResult is the outcome of scrubbing one JSON object record.
type RecordResult struct {
	JSON                 []byte
	Dropped              bool
	DropReason           string
	IdentityKeysStripped int
	Counts               map[afprivacy.Kind]int
}

// Report aggregates privacy scrubbing counts across a JSONL stream.
// It never contains raw private values.
type Report struct {
	RecordsRead          int                    `json:"records_read"`
	RecordsKept          int                    `json:"records_kept"`
	RecordsDropped       int                    `json:"records_dropped"`
	IdentityKeysStripped int                    `json:"identity_keys_stripped"`
	RedactionsByKind     map[afprivacy.Kind]int `json:"redactions_by_kind"`
	DropsByReason        map[string]int         `json:"drops_by_reason"`
}

// AuditFinding notes one record that still contains unredacted PII or sensitive signals.
// It intentionally excludes raw text or matched values.
type AuditFinding struct {
	Line       int                    `json:"line"`
	DropReason string                 `json:"drop_reason,omitempty"`
	Counts     map[afprivacy.Kind]int `json:"counts,omitempty"`
}

// AuditReport summarizes residual PII/sensitivity findings across a JSONL stream.
type AuditReport struct {
	RecordsRead     int                    `json:"records_read"`
	RecordsFlagged  int                    `json:"records_flagged"`
	DetectionsTotal int                    `json:"detections_total"`
	ByKind          map[afprivacy.Kind]int `json:"by_kind"`
	ByReason        map[string]int         `json:"by_reason"`
	Findings        []AuditFinding         `json:"findings,omitempty"`
}

func (s *Scrubber) newEphemeralSession() (*afprivacy.Session, error) {
	key := make([]byte, 32)
	if _, err := io.ReadFull(rand.Reader, key); err != nil {
		return nil, fmt.Errorf("corpus: generate ephemeral key: %w", err)
	}
	sess, err := afprivacy.New(afprivacy.Config{
		Key:       key,
		Detectors: s.detectors,
		Allow:     s.allowFn,
		Kinds:     []afprivacy.Kind{SignedURL, Crypto, Handle, UserID},
		NoNote:    true,
	})
	clear(key)
	return sess, err
}

// ScrubText scrubs a single text block with an ephemeral one-way session.
func (s *Scrubber) ScrubText(ctx context.Context, text string) (TextResult, error) {
	sess, err := s.newEphemeralSession()
	if err != nil {
		return TextResult{}, err
	}
	rewriter := newRewriter(s.cfg.Mode)
	sensitive := &sensitivityTracker{}

	sensitive.observe(text)
	redacted, err := s.redactString(ctx, sess, text)
	if err != nil {
		return TextResult{}, err
	}
	finalText := rewriter.rewrite(sess, redacted)
	counts := nonZeroCounts(sess.Stats().Values)
	dropReason := s.evaluateDrop(counts, sensitive)

	return TextResult{
		Text:       finalText,
		Dropped:    dropReason != "",
		DropReason: dropReason,
		Counts:     counts,
	}, nil
}

// ScrubRecord scrubs a single JSON object record, stripping identity metadata keys,
// anonymizing all string fields consistently across the record, and evaluating DropPolicy.
func (s *Scrubber) ScrubRecord(ctx context.Context, rawJSON []byte) (RecordResult, error) {
	dec := json.NewDecoder(bytes.NewReader(rawJSON))
	dec.UseNumber()
	var val any
	if err := dec.Decode(&val); err != nil {
		return RecordResult{}, fmt.Errorf("corpus: decode record json: %w", err)
	}

	sess, err := s.newEphemeralSession()
	if err != nil {
		return RecordResult{}, err
	}

	sensitive := &sensitivityTracker{}
	var stripped int

	// Pass 1: strip identity keys and prime the ephemeral afprivacy session across
	// every string in the record so multi-turn co-references resolve identically.
	cleaned, err := s.stripAndPrime(ctx, sess, val, sensitive, &stripped)
	if err != nil {
		return RecordResult{}, err
	}

	// Pass 2: redact every string and rewrite ephemeral afprivacy codes into final form.
	rewriter := newRewriter(s.cfg.Mode)
	scrubbed, err := s.applyRedaction(ctx, sess, cleaned, rewriter)
	if err != nil {
		return RecordResult{}, err
	}

	counts := nonZeroCounts(sess.Stats().Values)
	dropReason := s.evaluateDrop(counts, sensitive)
	if dropReason != "" {
		return RecordResult{
			Dropped:              true,
			DropReason:           dropReason,
			IdentityKeysStripped: stripped,
			Counts:               counts,
		}, nil
	}

	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(scrubbed); err != nil {
		return RecordResult{}, fmt.Errorf("corpus: encode scrubbed record: %w", err)
	}
	out := bytes.TrimRight(buf.Bytes(), "\n")

	return RecordResult{
		JSON:                 out,
		Dropped:              false,
		IdentityKeysStripped: stripped,
		Counts:               counts,
	}, nil
}

// ScrubJSONL streams newline-delimited JSON records from r, writes kept scrubbed
// records to w, and returns an aggregate Report with zero raw PII values.
func (s *Scrubber) ScrubJSONL(ctx context.Context, r io.Reader, w io.Writer) (Report, error) {
	rep := Report{
		RedactionsByKind: map[afprivacy.Kind]int{},
		DropsByReason:    map[string]int{},
	}
	br := bufio.NewReaderSize(r, 256*1024)
	var bw *bufio.Writer
	if w != nil {
		bw = bufio.NewWriterSize(w, 256*1024)
	}

	lineNum := 0
	for {
		if err := ctx.Err(); err != nil {
			return rep, err
		}
		line, err := br.ReadBytes('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return rep, fmt.Errorf("corpus: read jsonl line %d: %w", lineNum+1, err)
		}
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) > 0 {
			lineNum++
			rep.RecordsRead++
			res, rerr := s.ScrubRecord(ctx, trimmed)
			if rerr != nil {
				return rep, fmt.Errorf("corpus: line %d: %w", lineNum, rerr)
			}
			rep.IdentityKeysStripped += res.IdentityKeysStripped
			for k, n := range res.Counts {
				rep.RedactionsByKind[k] += n
			}
			if res.Dropped {
				rep.RecordsDropped++
				rep.DropsByReason[res.DropReason]++
			} else {
				rep.RecordsKept++
				if bw != nil {
					if _, werr := bw.Write(res.JSON); werr != nil {
						return rep, werr
					}
					if werr := bw.WriteByte('\n'); werr != nil {
						return rep, werr
					}
				}
			}
		}
		if errors.Is(err, io.EOF) {
			break
		}
	}
	if bw != nil {
		if err := bw.Flush(); err != nil {
			return rep, err
		}
	}
	return rep, nil
}

// AuditJSONL scans an existing JSONL stream and flags any record that still triggers
// PII detectors or DropPolicy rules. Up to maxFindings per-line entries are recorded.
func (s *Scrubber) AuditJSONL(ctx context.Context, r io.Reader, maxFindings int) (AuditReport, error) {
	rep := AuditReport{
		ByKind:   map[afprivacy.Kind]int{},
		ByReason: map[string]int{},
	}
	br := bufio.NewReaderSize(r, 256*1024)
	lineNum := 0
	for {
		if err := ctx.Err(); err != nil {
			return rep, err
		}
		line, err := br.ReadBytes('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return rep, fmt.Errorf("corpus: audit read line %d: %w", lineNum+1, err)
		}
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) > 0 {
			lineNum++
			rep.RecordsRead++
			res, rerr := s.ScrubRecord(ctx, trimmed)
			if rerr != nil {
				return rep, fmt.Errorf("corpus: audit line %d: %w", lineNum, rerr)
			}
			total := 0
			for k, n := range res.Counts {
				rep.ByKind[k] += n
				total += n
			}
			rep.DetectionsTotal += total
			if res.Dropped {
				rep.ByReason[res.DropReason]++
			}
			if total > 0 || res.Dropped || res.IdentityKeysStripped > 0 {
				rep.RecordsFlagged++
				if maxFindings <= 0 || len(rep.Findings) < maxFindings {
					rep.Findings = append(rep.Findings, AuditFinding{
						Line:       lineNum,
						DropReason: res.DropReason,
						Counts:     res.Counts,
					})
				}
			}
		}
		if errors.Is(err, io.EOF) {
			break
		}
	}
	return rep, nil
}

func (s *Scrubber) redactString(ctx context.Context, sess *afprivacy.Session, text string) (string, error) {
	trimmed := strings.TrimSpace(text)
	if len(trimmed) > 1 && (trimmed[0] == '{' || trimmed[0] == '[') && json.Valid([]byte(trimmed)) {
		return sess.RedactJSON(ctx, text)
	}
	return sess.Redact(ctx, text)
}

func (s *Scrubber) stripAndPrime(ctx context.Context, sess *afprivacy.Session, v any, sens *sensitivityTracker, stripped *int) (any, error) {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for _, k := range slices.Sorted(maps.Keys(x)) {
			kl := strings.ToLower(k)
			if s.identityKeys[kl] {
				*stripped++
				continue
			}
			if s.skipKeys[kl] {
				out[k] = x[k]
				continue
			}
			nv, err := s.stripAndPrime(ctx, sess, x[k], sens, stripped)
			if err != nil {
				return nil, err
			}
			out[k] = nv
		}
		return out, nil
	case []any:
		out := make([]any, len(x))
		for i, item := range x {
			nv, err := s.stripAndPrime(ctx, sess, item, sens, stripped)
			if err != nil {
				return nil, err
			}
			out[i] = nv
		}
		return out, nil
	case string:
		if x != "" {
			sens.observe(x)
			if err := sess.Prime(ctx, x); err != nil {
				return nil, err
			}
		}
		return x, nil
	default:
		return v, nil
	}
}

func (s *Scrubber) applyRedaction(ctx context.Context, sess *afprivacy.Session, v any, rw *rewriter) (any, error) {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for _, k := range slices.Sorted(maps.Keys(x)) {
			if s.skipKeys[strings.ToLower(k)] {
				out[k] = x[k]
				continue
			}
			nv, err := s.applyRedaction(ctx, sess, x[k], rw)
			if err != nil {
				return nil, err
			}
			out[k] = nv
		}
		return out, nil
	case []any:
		out := make([]any, len(x))
		for i, item := range x {
			nv, err := s.applyRedaction(ctx, sess, item, rw)
			if err != nil {
				return nil, err
			}
			out[i] = nv
		}
		return out, nil
	case string:
		if x == "" {
			return x, nil
		}
		redacted, err := s.redactString(ctx, sess, x)
		if err != nil {
			return nil, err
		}
		return rw.rewrite(sess, redacted), nil
	default:
		return v, nil
	}
}

func (s *Scrubber) evaluateDrop(counts map[afprivacy.Kind]int, sens *sensitivityTracker) string {
	if s.drop.DropSecrets && (counts[afprivacy.Secret] > 0 || sens.hasAuthSecret) {
		return "secret_or_credential"
	}
	if s.drop.DropFinancial && (counts[afprivacy.Card] > 0 || counts[afprivacy.SSN] > 0 || counts[afprivacy.IBAN] > 0 || sens.hasCryptoSeed || sens.hasFinancial) {
		return "financial_identifier"
	}
	if s.drop.DropMedical && sens.hasMedical {
		return "medical_sensitive"
	}
	if s.drop.DropPrivateDM && sens.hasPrivateDM {
		return "private_dm"
	}
	if s.drop.MaxPIIPerRecord > 0 {
		total := 0
		for _, n := range counts {
			total += n
		}
		if total > s.drop.MaxPIIPerRecord {
			return "excessive_pii_density"
		}
	}
	return ""
}

func nonZeroCounts(in map[afprivacy.Kind]int) map[afprivacy.Kind]int {
	out := make(map[afprivacy.Kind]int)
	for k, n := range in {
		if k == afprivacy.Text || n <= 0 {
			continue
		}
		out[k] = n
	}
	return out
}
