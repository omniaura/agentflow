// Package afprivacy keeps private values out of model requests. Before a
// request leaves for a provider it replaces emails, phone numbers, cards,
// keys and other private values with placeholders such as
// Email_482193, and it puts the real values back in the answer, in
// streamed text and in tool calls.
//
//	key, err := afprivacy.DeriveKey(userKey, "chat", threadID)
//	session, err := afprivacy.New(afprivacy.Config{
//		Key:         key,
//		Destination: afprivacy.Destination{Name: "web", FieldsApart: true, NoPreviews: true},
//		Tool:        toolPolicy,
//	})
//	agent.Model = session.Wrap(model)
//	agent.ValidateToolCall = session.CheckToolCall
//
// Code that calls a provider SDK directly uses Session.Middleware or
// Session.Transport instead of Wrap. Use one of them, not both.
//
// A placeholder is a keyed hash of the value, so a value has the same
// placeholder in every request of a conversation without anything being
// stored: the map from placeholders to values is rebuilt in memory from each
// request. Text the host saves always holds real values.
//
// # Forms
//
// The model can't read a hidden value, but it can write a form of its
// placeholder, such as Phone_110394_area, or put lines in a sort block. The
// result is worked out as the answer is restored: the user sees it and the
// model never does. Note tells the model how.
//
// # Limits
//
// This lowers what a provider sees. It is not anonymity. Detectors miss
// values: the built-in rules find formats, not names, so a name is hidden
// only when the host supplies it with Known or a Detector of its own.
// Indirect descriptions, images, PDFs and audio pass through. A value that a
// tool sends to another service arrives there in full if Config.Tool restores
// that tool's arguments.
//
// A value in an answer goes where the answer goes. The package keeps values out
// of the addresses in it, but an app that joins texts or loads previews can
// undo that, so answers get values only for a Destination that does neither.
package afprivacy

import (
	"context"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/omniaura/agentflow/runtime/afagent"
)

// Kind is what sort of value a placeholder stands for. It is the visible
// part of a placeholder: 2 to 12 upper-case letters.
type Kind string

const (
	Email   Kind = "EMAIL"
	Phone   Kind = "PHONE"
	Card    Kind = "CARD"
	SSN     Kind = "SSN"
	IBAN    Kind = "IBAN"
	IP      Kind = "IPADDR"
	Address Kind = "ADDRESS"
	Secret  Kind = "SECRET"
	// Account is an account, passport, licence, policy or record number.
	Account Kind = "ACCOUNT"
	Person  Kind = "PERSON"
	// Private is any other value a host wants hidden.
	Private Kind = "PRIVATE"
	// literal is user text that looks like a placeholder or a block.
	literal Kind = "TEXT"
)

var builtinKinds = []Kind{Email, Phone, Card, SSN, IBAN, IP, Address, Secret, Account, Person, Private, literal}

var nouns = map[Kind]string{
	Email: "email", Phone: "phone number", Card: "card number", SSN: "social security number",
	IBAN: "bank account", IP: "IP address", Address: "address", Secret: "secret", Account: "account number", Person: "name",
}

func noun(k Kind) string {
	if n := nouns[k]; n != "" {
		return n
	}
	return "value"
}

// ToolAction is what happens to placeholders in a tool call's arguments.
type ToolAction int

const (
	// MaskArgs gives the tool a description, such as "[private email]". It is
	// the default.
	MaskArgs ToolAction = iota
	// RestoreArgs gives the tool the real values. What the tool does with them,
	// such as posting them somewhere, is up to the host.
	RestoreArgs
	// RefuseArgs makes CheckToolCall reject a call that uses a placeholder.
	RefuseArgs
)

// Destination is where a session's answers are shown, such as one app or one
// chat channel. Answers get real values only for a destination that the host
// names and vouches for: this package can't see what an app does with a text.
// For any other, the zero Destination too, answers keep their placeholders.
//
// The fields are promises about the app. Set one only where a test of that app
// holds it.
type Destination struct {
	// Name says which destination was tested.
	Name string
	// FieldsApart: each string of a structured answer is shown by itself, never
	// joined to the next without a line between them, nor as the JSON it came
	// in. Joined, one could end in an address and the next start with a value.
	FieldsApart bool
	// NoPreviews: the app loads nothing that an answer names before the person
	// asks for it: no images, no link previews, and nothing for words that it
	// makes links of, such as a.test/x.
	NoPreviews bool
}

func (d Destination) restores() bool { return d.Name != "" && d.FieldsApart && d.NoPreviews }

// Config configures a Session.
type Config struct {
	// Key makes the conversation's placeholders. It is required, at least
	// 16 bytes, and secret: whoever has it can test guesses against
	// placeholders. See DeriveKey.
	Key []byte
	// Detectors find the private values; nil means Rules().
	Detectors []Detector
	// Allow reports values to send as they are, such as the host's own
	// support address, or a kind the task needs to read.
	Allow func(kind Kind, value string) bool
	// Destination is where the answers are shown. Without one that keeps both
	// promises, they keep their placeholders.
	Destination Destination
	// Tool picks what a tool's arguments get; nil masks all of them.
	Tool func(tool string) ToolAction
	// Kinds are the Detectors' kinds besides the built-in ones.
	Kinds []Kind
	// NoNote leaves out the note that tells the model about placeholders.
	NoNote bool
}

// Format keeps the key out of logs, whatever the verb.
func (Config) Format(f fmt.State, _ rune) { io.WriteString(f, "afprivacy.Config") }

// MarshalJSON keeps the key out of JSON.
func (Config) MarshalJSON() ([]byte, error) { return []byte(`"afprivacy.Config"`), nil }

// Note is added to the system prompt, so the model copies placeholders and
// doesn't guess at what they hide.
const Note = "Private values in this conversation, such as names and emails, are written as codes: a type and 6 digits, like Person_ or Email_ and then the digits. " +
	"Each code stands for one real value, and the user sees the real value in its place. " +
	"To mention a value, or pass it to a tool, copy its code exactly. A person's code is their full name. " +
	"Never write a name or value of your own instead of a code, never make up a code, and don't talk about codes. " +
	"You can't read what a code hides, but you can write a form of it, and the user sees the result: add _first, _last or _initials to a person, " +
	"_area, _last4, _digits, _dashed, _dotted or _intl to a phone, _domain to an email, and _length or _spelled to any code, as in _last_spelled. " +
	"To put lines in order, write [[sort last]] on a line, then the lines, then [[end]]: they are sorted by the first code in each line. " +
	"Use [[sort first]] for first names and [[sort text]] for other values. For only the top line, or the top 3, write [[sort last 1]] or [[sort last 3]]. " +
	"Write [[same CODE CODE]] to say whether two values are the same, and [[count gmail.com: CODE CODE]] for how many have that domain, name or area code. " +
	"These blocks work only in your reply, not in tool calls. " +
	"Use these whenever the answer depends on hidden letters or digits, and answer normally in every other way."

// DeriveKey derives a conversation's Config.Key from a secret the host
// already keeps for the user. scope names the conversation. Nothing needs
// to be stored: deleting or rotating the secret does the same to every key
// derived from it.
func DeriveKey(secret []byte, scope ...string) ([]byte, error) {
	if len(secret) < 16 {
		return nil, errors.New("afprivacy: the secret is shorter than 16 bytes")
	}
	info := []byte("agentflow/afprivacy/v1")
	for _, s := range scope {
		info = binary.BigEndian.AppendUint32(info, uint32(len(s)))
		info = append(info, s...)
	}
	return hkdf.Key(sha256.New, secret, nil, string(info), 32)
}

// Stats counts what a session did. It holds no values.
type Stats struct {
	// Values is the distinct private values found, by kind.
	Values map[Kind]int
	// Replaced and Restored count placeholders written and read back.
	Replaced, Restored int
	// Unknown counts placeholders the model altered or made up.
	Unknown int
	// Withheld counts values kept out of image addresses, masked, or refused.
	Withheld int
	// Opaque counts images, files and audio that were sent unread.
	Opaque int
}

type entry struct {
	value string
	kind  Kind
	// alias is another placeholder for a value that has one.
	alias bool
	// partial means that value is a form that tools can't have.
	partial bool
}

// Session holds one conversation's map in memory. It is safe for concurrent
// use. Keep it for one agent run and never store it: it grows with what it reads.
type Session struct {
	cfg   Config
	key   []byte
	kinds []Kind

	mu      sync.Mutex
	byToken map[string]entry
	aliases map[string]string
	index   valueIndex
	// parts finds the forms of values.
	parts valueIndex
	// scanned holds hashes of the texts already read, not the texts.
	scanned map[[16]byte]struct{}
	// replay maps a signed text, as restored, to what the model wrote, so that
	// sending it back is byte for byte the same.
	replay map[signedText]string
	stats  Stats
}

// New starts a session.
func New(cfg Config) (*Session, error) {
	if len(cfg.Key) < 16 {
		return nil, errors.New("afprivacy: Config.Key is shorter than 16 bytes")
	}
	if cfg.Detectors == nil {
		cfg.Detectors = []Detector{Rules()}
	}
	cfg.Detectors = slices.Clone(cfg.Detectors)
	kinds := slices.Clone(builtinKinds)
	for _, k := range cfg.Kinds {
		if len(k) < 2 || len(k) > 12 || strings.Trim(string(k), "ABCDEFGHIJKLMNOPQRSTUVWXYZ") != "" {
			return nil, fmt.Errorf("afprivacy: kind %q is not 2 to 12 upper-case letters", string(k))
		}
		if !slices.Contains(kinds, k) {
			kinds = append(kinds, k)
		}
	}
	s := &Session{
		cfg: cfg, key: slices.Clone(cfg.Key), kinds: kinds,
		byToken: map[string]entry{}, aliases: map[string]string{},
		scanned: map[[16]byte]struct{}{}, replay: map[signedText]string{},
	}
	s.cfg.Key = nil
	s.stats.Values = map[Kind]int{}
	return s, nil
}

// Format keeps the map and key out of logs, whatever the verb.
func (s *Session) Format(f fmt.State, _ rune) { io.WriteString(f, "afprivacy.Session") }

// MarshalJSON keeps the map and key out of JSON.
func (s *Session) MarshalJSON() ([]byte, error) { return []byte(`"afprivacy.Session"`), nil }

// Stats returns the counts so far.
func (s *Session) Stats() Stats {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.stats
	st.Values = make(map[Kind]int, len(s.stats.Values))
	for k, n := range s.stats.Values {
		st.Values[k] = n
	}
	return st
}

// Prime finds the private values in texts without sending them. Give it
// text that was trimmed from the conversation when provider state, such as
// encrypted reasoning, can still mention it.
func (s *Session) Prime(ctx context.Context, texts ...string) error {
	for _, t := range texts {
		if err := s.learn(ctx, t); err != nil {
			return err
		}
	}
	return nil
}

// Redact returns text with its private values replaced. Every value the
// session has seen is replaced, not only the ones detected in text.
func (s *Session) Redact(ctx context.Context, text string) (string, error) {
	if err := s.learn(ctx, text); err != nil {
		return "", err
	}
	return s.replace(text), nil
}

// Restore returns model text with its placeholders replaced by the real
// values. One that is altered or made up becomes "[private email]".
func (s *Session) Restore(text string) string {
	r := s.restorer(modeText, RestoreArgs)
	return r.push(text) + r.flush()
}

// learn records the private values in text.
func (s *Session) learn(ctx context.Context, text string) error {
	if text == "" {
		return nil
	}
	sum := sha256.Sum256([]byte(text))
	id := [16]byte(sum[:16])
	s.mu.Lock()
	_, done := s.scanned[id]
	s.mu.Unlock()
	if done {
		return nil
	}
	var spans []Span
	for _, d := range s.cfg.Detectors {
		found, err := d.Detect(ctx, text)
		if err != nil {
			// Not wrapped with any text: a detector's error may hold it.
			return fmt.Errorf("afprivacy: a detector failed (%T)", err)
		}
		for _, sp := range found {
			if sp.Start < 0 || sp.End > len(text) || sp.Start >= sp.End {
				return errors.New("afprivacy: a detector returned a span outside the text")
			}
			if !slices.Contains(s.kinds, sp.Kind) {
				sp.Kind = Private
			}
			if s.cfg.Allow == nil || !s.cfg.Allow(sp.Kind, text[sp.Start:sp.End]) {
				spans = append(spans, sp)
			}
		}
	}
	for i := 0; i < len(text); i++ {
		if text[i] == '[' {
			for _, b := range blockStarts {
				if strings.HasPrefix(text[i:], b) {
					spans = append(spans, Span{Start: i, End: i + len(b), Kind: literal})
				}
			}
			continue
		}
		if _, code, st := s.match(text, i); st == matchFull {
			end := code
			for end < len(text) && digit(text[end]) {
				end++
			}
			if end-code < minCode {
				continue
			}
			spans = append(spans, Span{Start: i, End: end, Kind: literal})
			i = end - 1
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(spans) > 0 {
		// What a detector finds may start or end inside a known value, as
		// when digits stand before a phone number: hide both as one.
		for i := 0; i < len(text); i++ {
			if n, _ := s.index.at(text, i); n > 0 {
				spans = append(spans, Span{Start: i, End: i + n, Kind: s.index.all[text[i:i+n]].kind})
				i += n - 1
			}
		}
	}
	for _, sp := range merge(spans) {
		s.add(entry{value: text[sp.Start:sp.End], kind: sp.Kind}, sp.Of, !bounded(text, sp.Start, sp.End))
	}
	if len(s.scanned) >= maxScanned {
		clear(s.scanned)
	}
	s.scanned[id] = struct{}{}
	return nil
}

// maxScanned bounds the memory of texts already read: a text that is
// forgotten is only read again.
const maxScanned = 1 << 16

// merge joins overlapping spans, keeping the kind of the longer one.
func merge(spans []Span) []Span {
	slices.SortFunc(spans, func(a, b Span) int {
		if a.Start != b.Start {
			return a.Start - b.Start
		}
		return b.End - a.End
	})
	var out []Span
	for _, sp := range spans {
		if n := len(out); n > 0 && sp.Start < out[n-1].End {
			if last := &out[n-1]; sp.End > last.End {
				if sp.End-sp.Start > last.End-last.Start {
					last.Kind = sp.Kind
				}
				last.End, last.Of = sp.End, ""
			}
			continue
		}
		out = append(out, sp)
	}
	return out
}

const (
	// 6 digits are two tokens for most models and a million codes: enough
	// that a changed or made-up code is not another value's.
	codeLen = 6
	// minCode is the fewest digits that are taken for a malformed code, so
	// that a constant such as EMAIL_2 is left alone, and maxCode the most.
	minCode = 4
	maxCode = 12
)

// add gives e a placeholder. of is the full name e is a part of, or empty,
// and inWord means e was found as part of a longer word, so it is replaced
// there too. The caller holds mu.
func (s *Session) add(e entry, of string, inWord bool) {
	// One value has one placeholder, whatever kind it is found as later.
	if known := s.index.all[e.value]; known != nil {
		known.inWord = known.inWord || inWord
		return
	}
	if of != "" {
		full := entry{value: of, kind: e.kind}
		s.add(full, "", false)
		for _, part := range []string{"_first", "_last"} {
			if full.part(part) == e.value {
				s.index.add(e.value, s.index.all[of].token+part, e.kind, inWord)
				return
			}
		}
	}
	if d := usPhone(e); d != "" {
		if plain := phoneStyles[""](d); e.value != plain {
			s.add(entry{value: plain, kind: e.kind}, "", false)
			if known := s.index.all[e.value]; known != nil {
				known.inWord = known.inWord || inWord
				return
			}
		}
	}
	token := s.token(e)
	s.byToken[strings.ToLower(token)] = e
	s.index.add(e.value, token, e.kind, inWord)
	s.stats.Values[e.kind]++
	// Other ways to write the whole value give it away too.
	for _, part := range []string{"_spelled", "_digits", "_dashed", "_dotted", "_intl", "_plus", "_plusdashed", "_one"} {
		if v := e.part(part); v != "" && s.index.all[v] == nil {
			s.index.add(v, token+part, e.kind, false)
		}
	}
	for _, name := range []string{"_first", "_last"} {
		if v := (entry{value: e.part(name), kind: Private}).part("_spelled"); v != "" && s.index.all[v] == nil {
			s.index.add(v, token+name+"_spelled", e.kind, false)
		}
	}
	for _, part := range partNames {
		if v := e.part(part); part != "_length" && v != "" && s.parts.all[v] == nil {
			s.parts.add(v, token+part, e.kind, false)
		}
	}
}

// token returns a placeholder for e that is not in use. The caller holds mu.
func (s *Session) token(e entry) string {
	name := string(e.kind[:1]) + strings.ToLower(string(e.kind[1:]))
	for n := byte(0); ; n++ {
		m := hmac.New(sha256.New, s.key)
		m.Write([]byte{n})
		io.WriteString(m, string(e.kind))
		m.Write([]byte{0})
		io.WriteString(m, e.value)
		token := fmt.Sprintf("%s_%06d", name, binary.BigEndian.Uint64(m.Sum(nil))%1e6)
		if _, taken := s.byToken[strings.ToLower(token)]; !taken {
			return token
		}
	}
}

// replace swaps every known value in text for its placeholder.
func (s *Session) replace(text string) string {
	out, _ := s.replaceMapped(text, false)
	return out
}

func (s *Session) replaceMapped(text string, mapped bool) (string, offsets) {
	return s.replaceIn(text, mapped, false)
}

// replaceIn is replace. In the model's own earlier words, answer, it also
// finds the forms of values, such as an area code: they were codes there.
func (s *Session) replaceIn(text string, mapped, answer bool) (string, offsets) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var b strings.Builder
	var off offsets
	last := 0
	for i := 0; i < len(text); {
		n, token := s.index.at(text, i)
		if n == 0 && answer {
			n, token = s.parts.at(text, i)
		}
		if n == 0 {
			i++
			continue
		}
		if p, _ := partAt(text, i+n, false); p != "" {
			// "Ana Ruiz_first.pdf" is not about Ana's first name.
			token = s.alias(text[i:i+n], token)
		}
		b.WriteString(text[last:i])
		if mapped {
			off.add(text[last:i], token, text[i:i+n])
		}
		b.WriteString(token)
		s.stats.Replaced++
		i += n
		last = i
	}
	if last == 0 {
		return text, nil
	}
	b.WriteString(text[last:])
	return b.String(), off
}

// alias returns another placeholder for value, for text that goes on as if it
// were one of the placeholder's forms.
// The caller holds mu.
func (s *Session) alias(value, token string) string {
	if a := s.aliases[token]; a != "" {
		return a
	}
	e := entry{value: value, kind: literal, alias: true, partial: s.index.all[value] == nil}
	a := s.token(e)
	s.byToken[strings.ToLower(a)], s.aliases[token] = e, a
	return a
}

// valueIndex finds known values in text without a pass per value.
type valueIndex struct {
	first [256]bool
	// lengths has the lengths of the values shorter than prefixLen that start
	// with a byte, longest first. long has the others, sorted, by their first
	// prefixLen bytes.
	lengths [256][]int
	long    map[string][]string
	all     map[string]*indexed
}

const prefixLen = 12

type indexed struct {
	value, token string
	kind         Kind
	inWord       bool
}

func (x *valueIndex) add(v, token string, kind Kind, inWord bool) {
	if x.all == nil {
		x.all, x.long = map[string]*indexed{}, map[string][]string{}
	}
	// Only a plain word or number can be an accidental part of another.
	x.all[v] = &indexed{v, token, kind, inWord || strings.IndexFunc(v, func(r rune) bool { return !wordy(r) && r != ' ' }) >= 0}
	x.first[v[0]] = true
	if len(v) >= prefixLen {
		k := v[:prefixLen]
		if at, found := slices.BinarySearch(x.long[k], v); !found {
			x.long[k] = slices.Insert(x.long[k], at, v)
		}
		return
	}
	at, found := slices.BinarySearchFunc(x.lengths[v[0]], len(v), func(a, b int) int { return b - a })
	if !found {
		x.lengths[v[0]] = slices.Insert(x.lengths[v[0]], at, len(v))
	}
}

// at returns the length and placeholder of the longest known value at
// text[i:].
func (x *valueIndex) at(text string, i int) (int, string) {
	if !x.first[text[i]] {
		return 0, ""
	}
	fits := func(v string) *indexed {
		if c := x.all[v]; c != nil && (c.inWord || bounded(text, i, i+len(v))) {
			return c
		}
		return nil
	}
	if i+prefixLen <= len(text) {
		if values := x.long[text[i:i+prefixLen]]; values != nil {
			// The values that start rest all come before it in order, and
			// each is a start of the last one that does.
			for rest := text[i:]; len(rest) >= prefixLen; {
				at, found := slices.BinarySearch(values, rest)
				if !found {
					at--
				}
				if at < 0 {
					break
				}
				n := common(values[at], rest)
				if n == len(values[at]) {
					if c := fits(values[at]); c != nil {
						return n, c.token
					}
					n--
				}
				rest = rest[:n]
			}
		}
	}
	for _, n := range x.lengths[text[i]] {
		if i+n <= len(text) {
			if c := fits(text[i : i+n]); c != nil {
				return n, c.token
			}
		}
	}
	return 0, ""
}

// common returns how many bytes a and b start with alike.
func common(a, b string) int {
	n := min(len(a), len(b))
	for i := range n {
		if a[i] != b[i] {
			return i
		}
	}
	return n
}

// bounded reports whether text[start:end] isn't part of a longer word. A
// plural or possessive s doesn't make it one. Escapes, as in JSON or code,
// count as the character they stand for: the text may be decoded later.
func bounded(text string, start, end int) bool {
	first, _ := utf8.DecodeRuneInString(text[start:end])
	last, _ := utf8.DecodeLastRuneInString(text[start:end])
	if before, ok := runeBefore(text[:start]); ok && glued(before, first) {
		return false
	}
	after, n := runeAfter(text[end:])
	if n == 0 || !glued(last, after) {
		return true
	}
	next, _ := runeAfter(text[end+n:])
	return after == 's' && !wordy(next)
}

func glued(a, b rune) bool { return wordy(a) && wordy(b) && !joiner(a) && !joiner(b) }

// runeBefore returns the last character of text.
func runeBefore(text string) (rune, bool) {
	r, n := utf8.DecodeLastRuneInString(text)
	if n == 0 {
		return 0, false
	}
	if len(text) >= 2 && text[len(text)-2] == '\\' && strings.ContainsRune("nrtbf", r) {
		return ' ', true
	}
	if len(text) >= 6 && text[len(text)-6:len(text)-4] == `\u` {
		if v, err := strconv.ParseUint(text[len(text)-4:], 16, 16); err == nil {
			return escaped(v), true
		}
	}
	return r, true
}

// escaped is the character of a \u escape. Half of a pair counts as a letter:
// which one it is takes both.
func escaped(v uint64) rune {
	if utf16.IsSurrogate(rune(v)) {
		return 'x'
	}
	return rune(v)
}

// maxEscape is more backslashes than text in maxDepth levels of JSON has.
const maxEscape = 2 << maxDepth

// runeAfter returns the first character of text and its length. An escape
// that is cut off counts as a letter.
func runeAfter(text string) (rune, int) {
	n := 0
	for n < len(text) && text[n] == '\\' {
		if n++; n == maxEscape {
			// JSON in JSON doubles them each time. Take it for a letter.
			return 'x', n
		}
	}
	if n == 0 || n == len(text) || text[n] != 'u' {
		return utf8.DecodeRuneInString(text)
	}
	if len(text) >= n+5 {
		if v, err := strconv.ParseUint(text[n+1:n+5], 16, 16); err == nil {
			return escaped(v), n + 5
		}
	}
	return 'x', n + 1
}

// CheckToolCall refuses a call whose arguments hold a placeholder that was
// altered or made up, or that Config.Tool refuses. Use it as an agent's
// ValidateToolCall: the model is told and can try again.
func (s *Session) CheckToolCall(_ context.Context, call afagent.ToolCall) error {
	if strings.Contains(call.Arguments, withheldPrefix) {
		return errors.New("the call used a private value this tool can't have, a placeholder that doesn't exist, or a [[ ]] block. Copy placeholders exactly as they appear in the conversation, with nothing attached to them, and use blocks only in your reply")
	}
	return nil
}
