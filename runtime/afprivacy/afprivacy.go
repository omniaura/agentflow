// Package afprivacy keeps private values out of model requests. Before a
// request leaves for a provider it replaces emails, phone numbers, cards,
// keys and other private values with placeholders such as
// Email_482193. An answer keeps its placeholders, and Values lists what they
// stand for, for the app that shows it. A tool that Config.Tool names gets the
// real value where a field of its arguments is exactly one placeholder.
//
//	key, err := afprivacy.DeriveKey(userKey, "chat", threadID)
//	session, err := afprivacy.New(afprivacy.Config{Key: key, Tool: toolPolicy})
//	agent.Model = session.Wrap(model)
//	agent.ValidateToolCall = session.CheckToolCall
//	...
//	list := session.Values(answer)
//
// Code that calls a provider SDK directly uses Session.Middleware or
// Session.Transport instead of Wrap. Use one of them, not both.
//
// A placeholder is a keyed hash of the value, so a value has the same
// placeholder in every request of a conversation without anything being
// stored: the map from placeholders to values is rebuilt in memory from each
// request. Save answers as they are, with their placeholders.
//
// # Showing values
//
// A model can be tricked by text it read into writing a link that sends a
// value away. So no value is ever put into the text of an answer. The app makes
// links, images and formatting of the answer first, while it has only
// placeholders, and then puts the values in as plain text. Nothing may read the
// text for links or markup after that. See Values.
//
// The list is personal data. Send it only to the signed-in person whose values
// it holds, and keep it out of logs and traces.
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
// The model decides where a placeholder stands, such as in one of two links or
// first in a list, and it knows which placeholders are the same. It doesn't
// know the values, so the place says nothing about them beyond what the model
// read. But a person who sees the answer, or a site whose link they open, may
// learn that the model connected the two.
package afprivacy

import (
	"context"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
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
	// Text is not a private value: it is text of the conversation that looks
	// like a placeholder. A host doesn't use it for its own values.
	Text Kind = "TEXT"

	literal = Text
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
	// RestoreArgs gives the tool a real value where a field is exactly one
	// placeholder, such as {"to": "Email_482193"}. A call that has one anywhere
	// else keeps it, and CheckToolCall rejects the call. What the tool does with a
	// value, such as posting it somewhere, is up to the host. For a tool whose
	// input is a text and not JSON, the whole input is the field.
	RestoreArgs
	// RefuseArgs makes CheckToolCall reject a call that uses a placeholder.
	RefuseArgs
)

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
	"To mention a value, copy its code exactly. To pass it to a tool, put the code alone in a field, with no other text in it. A person's code is their full name. " +
	"Never write a name or value of your own instead of a code, never make up a code, and don't talk about codes. " +
	"You can't read what a code hides, but you can write a form of it, and the user sees the result: add _first, _last or _initials to a person, " +
	"_area, _last4, _digits, _dashed, _dotted or _intl to a phone, _domain to an email, and _length or _spelled to any code, as in _last_spelled. " +
	"Use these whenever the answer depends on hidden letters or digits. " +
	"If it depends on something you can't write this way, such as the order of hidden names, say that you can't see it. Answer normally in every other way."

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
	// Replaced counts the placeholders written, also by Prime and in reasoning
	// that was then left out, and Restored those that a tool got a value for.
	Replaced, Restored int
	// Unknown counts placeholders in tool calls that the model altered or made up.
	Unknown int
	// Withheld counts values that a tool didn't get.
	Withheld int
	// Opaque counts images, files and audio that were sent unread.
	Opaque int
}

type entry struct {
	value string
	kind  Kind
	// alias, when set, is the value's own kind: this is another placeholder for
	// a value that has one.
	alias Kind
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
	// joined has the values hidden as one because they share a part.
	joined map[string]*indexed
	// scanned holds hashes of the texts already read, not the texts.
	scanned map[[16]byte]struct{}
	stats   Stats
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
		byToken: map[string]entry{}, aliases: map[string]string{}, joined: map[string]*indexed{},
		scanned: map[[16]byte]struct{}{},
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
		if err := s.learnDeep(ctx, t, 0, false); err != nil {
			return err
		}
	}
	for _, t := range texts {
		// Some placeholders are made only when a text is written.
		s.replaceAny(t, false)
	}
	return nil
}

// Redact returns text with its private values replaced. Every value the
// session has seen is replaced, not only the ones detected in text. For text that
// may be JSON, use RedactJSON.
func (s *Session) Redact(ctx context.Context, text string) (string, error) {
	if err := s.learn(ctx, text, false); err != nil {
		return "", err
	}
	return s.replace(text), nil
}

// RedactJSON is Redact for text that may be JSON, such as a tool's result. In an
// object, an array or a string it finds values however they are written, also in
// keys, numbers and JSON in a string, and what it returns is JSON too. A number
// that is replaced becomes a string. Strings that hold no value, and all around
// them, keep every byte.
//
// Detectors read the strings, not the JSON around them, as in requests: a value that
// is an object or a list itself isn't found.
//
// Any other text is redacted as it is. So is a number alone, such as a phone
// number: put it in a list if the result has to be JSON.
func (s *Session) RedactJSON(ctx context.Context, text string) (string, error) {
	return s.redactJSON(ctx, text, false)
}

// RedactAnswer is RedactJSON for text the model wrote, such as an answer that is sent
// on to be embedded or checked. The session's placeholders in it stay, where the other
// methods take them for text that only looks like one and replace them. Codes that the
// model made up stay too, unless there is a value in them or a detector takes them for
// one, as after "password:".
func (s *Session) RedactAnswer(ctx context.Context, text string) (string, error) {
	return s.redactJSON(ctx, text, true)
}

func (s *Session) redactJSON(ctx context.Context, text string, answer bool) (string, error) {
	if err := s.learnDeep(ctx, text, 0, answer); err != nil {
		return "", err
	}
	inner := strings.Trim(text, " \t\r\n")
	if embedded(inner) == nil && (inner == "" || inner[0] != '"' || !json.Valid([]byte(inner))) {
		return s.replaceAny(text, answer), nil
	}
	n, _ := parseJSON(inner)
	if n.kind == '"' && n.str == n.raw[1:len(n.raw)-1] {
		// Detectors have read it only with its quotes.
		if err := s.learnDeep(ctx, n.str, 1, answer); err != nil {
			return "", err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var found []match
	if known := s.known(inner); known != nil {
		// All of it is one value.
		found = []match{{end: len(inner), token: `"` + known.token + `"`}}
	} else if n.kind == '"' {
		found = s.inString(n, true, answer, 0)
	} else {
		found = s.find(inner, answer, 0)
	}
	out, _ := s.write(inner, found, false)
	at := strings.Index(text, inner)
	return text[:at] + out + text[at+len(inner):], nil
}

// learn records the private values in text. In the model's own earlier words,
// answer, a placeholder is one. Elsewhere it is text that looks like one.
func (s *Session) learn(ctx context.Context, text string, answer bool) error {
	if text == "" {
		return nil
	}
	sum := sha256.Sum256([]byte(text))
	id := [16]byte(sum[:16])
	if answer {
		id[0] ^= 1
	}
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
	if answer && len(spans) > 0 {
		// "password: Person_482193_first" has no password: what a detector finds in
		// nothing but a placeholder of the session, or in its name, isn't a value.
		own := s.ownSpans(text)
		spans = slices.DeleteFunc(spans, func(sp Span) bool {
			i, _ := slices.BinarySearchFunc(own, sp.End, func(o Span, end int) int { return o.End - end })
			return i < len(own) && own[i].Start <= sp.Start
		})
	}
	for i := 0; i < len(text) && !answer; i++ {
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
		if len(s.byToken) >= maxValues {
			return errors.New("afprivacy: too many private values for one session")
		}
		s.add(entry{value: text[sp.Start:sp.End], kind: sp.Kind}, sp.Of, !bounded(text, sp.Start, sp.End))
	}
	if len(s.scanned) >= maxScanned {
		clear(s.scanned)
	}
	s.scanned[id] = struct{}{}
	return nil
}

// ownSpans returns where text has a placeholder of this session, with its form, in order.
func (s *Session) ownSpans(text string) []Span {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Span
	for i := 0; i < len(text); i++ {
		if i > 0 && alnum(text[i-1]) {
			continue
		}
		if end := s.tokenAt(text, i); end > 0 {
			end += formAt(text, end)
			out = append(out, Span{Start: i, End: end})
			i = end - 1
		}
	}
	return out
}

// maxValues leaves most codes free, so that one is found fast and a code that
// the model makes up is rarely another value's.
const maxValues = 1 << 17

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
		token := s.index.all[of].token
		for _, part := range []string{"_first", "_last"} {
			// The full name may have been found as another kind, without these forms.
			if s.byToken[strings.ToLower(token)].part(part) == e.value {
				s.index.add(e.value, token+part, e.kind, inWord)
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
}

// token returns a placeholder for e that is not in use. The caller holds mu.
func (s *Session) token(e entry) string {
	name := string(e.kind[:1]) + strings.ToLower(string(e.kind[1:]))
	for n := uint32(0); ; n++ {
		m := hmac.New(sha256.New, s.key)
		m.Write(binary.BigEndian.AppendUint32(nil, n))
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
	out, _ := s.replaceIn(text, false, false)
	return out
}

// replaceIn is replace. With mapped, it records how positions changed. In the
// model's own earlier words, answer, a placeholder stays.
func (s *Session) replaceIn(text string, mapped, answer bool) (string, offsets) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.write(text, s.matches(text, answer), mapped)
}

// write puts the placeholders of found, which are in order, into text. The caller
// holds mu.
func (s *Session) write(text string, found []match, mapped bool) (string, offsets) {
	if len(found) == 0 {
		return text, nil
	}
	var b strings.Builder
	var off offsets
	last := 0
	for _, m := range found {
		b.WriteString(text[last:m.start])
		if mapped {
			off.add(text[last:m.start], m.token, text[m.start:m.end])
		}
		b.WriteString(m.token)
		s.stats.Replaced += 1 + m.more
		last = m.end
	}
	b.WriteString(text[last:])
	return b.String(), off
}

// match is a place in a text whose value is replaced by a placeholder, token. With
// no token, it holds more than one value or a part of one.
type match struct {
	start, end int
	token      string
	// more is how many placeholders token has besides the first.
	more int
}

// matches finds the values in text, in order. The caller holds mu.
func (s *Session) matches(text string, answer bool) []match {
	var out []match
	// What follows a placeholder is not part of its word.
	after := 0
	for i := 0; i < len(text); {
		n, token := s.index.at(text[after:], i-after)
		if answer {
			// A value may start with what looks like a placeholder.
			if end := s.placeholderAt(text, i); end > 0 {
				end += formAt(text, end)
				if n <= end-i {
					// So may one that goes on after it.
					if n, token = s.overlap(text, i, end-i, ""); n == end-i {
						i, after = end, end
						continue
					}
				}
			}
		}
		if n == 0 {
			i++
			continue
		}
		n, token = s.overlap(text, i, n, token)
		token = s.follow(text[i:i+n], token, text[i+n:])
		out = append(out, match{start: i, end: i + n, token: token})
		i += n
	}
	return out
}

// follow returns token, the placeholder of value, or another one if rest, which
// comes after it, would make it one of its forms. The caller holds mu.
func (s *Session) follow(value, token, rest string) string {
	// "Ana Ruiz_first.pdf" is not about Ana's first name.
	if p, _ := partAt(rest, 0); p != "" {
		return s.alias(value, token)
	}
	// Nor is a 4 after a last name about the last 4 digits.
	if form := token[strings.LastIndexByte(token, '_'):]; !digit(form[1]) {
		if p, _ := partAt(form+rest[:min(len(rest), len("dashed"))], 0); p != form {
			return s.alias(value, token)
		}
	}
	return token
}

// maxOverlap is the longest part that two values are expected to share.
const maxOverlap = 256

// overlap extends the value at text[i:i+n] by the values that start in it and go
// on after it, and so on, and returns the length and placeholder of all of them
// as one. The caller holds mu.
func (s *Session) overlap(text string, i, n int, token string) (int, string) {
	end := i + n
	for j := i + 1; j < end; j++ {
		j = max(j, end-maxOverlap)
		if m, _ := s.index.at(text, j); j+m > end {
			end = j + m
		}
	}
	if end == i+n {
		return n, token
	}
	return end - i, s.join(text[i:end])
}

// join returns a placeholder for text that holds more than one value. The caller
// holds mu.
func (s *Session) join(all string) string {
	if known := s.known(all); known != nil {
		known.inWord = true
		return known.token
	}
	// It is no phone number or name, whose other forms would count too. It isn't
	// in the index: its parts are always found first. A full session still has
	// room for it: learn stops the next request, and until then nothing may get
	// lost.
	e := entry{value: all, kind: Private}
	token := s.token(e)
	if len(s.byToken) < 2*maxValues {
		s.byToken[strings.ToLower(token)] = e
		s.joined[all] = &indexed{all, token, Private, true}
	}
	return token
}

// known returns what is known about a value that is hidden, or nil. The caller
// holds mu.
func (s *Session) known(value string) *indexed {
	if k := s.index.all[value]; k != nil {
		return k
	}
	return s.joined[value]
}

// tokenAt returns the end of a placeholder that this session made at text[i:], or 0. The
// caller holds mu.
func (s *Session) tokenAt(text string, i int) int {
	kind, code, st := s.match(text, i)
	end := code + codeLen
	if st != matchFull || end > len(text) || digitsOf(text[code:end]) != text[code:end] {
		return 0
	}
	if _, ok := s.byToken[strings.ToLower(string(kind)+"_"+text[code:end])]; !ok {
		return 0
	}
	return end
}

// placeholderAt is tokenAt, and also finds a code that the model made up or altered and
// somebody has repeated: it is its own text. The caller holds mu.
func (s *Session) placeholderAt(text string, i int) int {
	if end := s.tokenAt(text, i); end > 0 {
		return end
	}
	_, code, st := s.match(text, i)
	if st != matchFull {
		return 0
	}
	end := code
	for end < len(text) && digit(text[end]) {
		end++
	}
	// One more digit than a code has may be a slip of the model. Many more are a number.
	if known := s.index.all[text[i:end]]; known == nil || known.kind != literal || end-code > codeLen+1 {
		return 0
	}
	for j := i + 1; j < end; j++ {
		if n, _ := s.index.at(text, j); n > 0 {
			return 0 // "Account_123456" of somebody whose account that is.
		}
	}
	return end
}

// isPlaceholder reports whether text is nothing but a placeholder, with or without a
// form. The caller holds mu.
func (s *Session) isPlaceholder(text string) bool {
	end := s.placeholderAt(text, 0)
	return end > 0 && end+formAt(text, end) == len(text)
}

// alias returns another placeholder for value, for text that goes on as if it
// were one of the placeholder's forms.
// The caller holds mu.
func (s *Session) alias(value, token string) string {
	if a := s.aliases[token]; a != "" {
		return a
	}
	if s.byToken[strings.ToLower(token)].alias != "" {
		return token
	}
	e := entry{value: value, kind: literal, alias: Private}
	if known := s.known(value); known != nil {
		e.alias = known.kind
	}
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

// add adds a value, and how it looks with escapes: JSON that can't be read is
// searched as it is.
func (x *valueIndex) add(v, token string, kind Kind, inWord bool) {
	x.put(v, token, kind, inWord)
	// encoding/json writes <, > and & as escapes too, unless it is told not to.
	html, _ := json.Marshal(v)
	for _, first := range []string{escapeJSON(v), string(html[1 : len(html)-1])} {
		was, e := v, first
		for n := 0; n < maxEscaped && e != was && x.all[e] == nil; n++ {
			x.put(e, token, kind, true)
			was, e = e, escapeJSON(e)
		}
	}
}

func (x *valueIndex) put(v, token string, kind Kind, inWord bool) {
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

// maxEscaped is how many levels of escapes a value is found with.
const maxEscaped = 3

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

// CheckToolCall refuses a call whose arguments still hold a placeholder: the tool
// can't have its value, the placeholder is only a part of a field, or it was
// altered or made up. Use it as an agent's ValidateToolCall: the model is told and
// can try again.
func (s *Session) CheckToolCall(_ context.Context, call afagent.ToolCall) error {
	known, unknown := s.codesIn(call.Arguments, 0)
	if !known && !unknown {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if unknown {
		s.stats.Unknown++
		return errors.New("the call has a code that doesn't exist. Copy codes exactly as they appear in the conversation")
	}
	s.stats.Withheld++
	if s.action(call.Name) != RestoreArgs {
		return errors.New("this tool can't have private values, so the call was not made")
	}
	return errors.New("the call was not made. This tool gets a private value only where a field is exactly one code, " +
		"such as Email_ and its digits, with nothing before or after it. Leave codes out of all other fields")
}

// codesIn reports whether text, or the JSON in it, has placeholders of this
// session, and whether it has others, which the model made up or altered.
func (s *Session) codesIn(text string, depth int) (known, unknown bool) {
	s.mu.Lock()
	value := s.known(text)
	s.mu.Unlock()
	if value != nil && value.kind != literal {
		// A value, whatever it looks like.
		return false, false
	}
	if n := embedded(text); n != nil && depth < maxDepth {
		_ = leaves(n, "", func(v *node) error {
			if v.kind == '"' {
				k, u := s.codesIn(v.str, depth+1)
				known, unknown = known || k, unknown || u
			}
			return nil
		})
		return known, unknown
	}
	for i := 0; i < len(text); i++ {
		e, kind, end := s.code(text, i)
		if end == 0 {
			continue
		}
		for end < len(text) && digit(text[end]) {
			end++
		}
		s.mu.Lock()
		same := s.index.all[text[i:end]]
		s.mu.Unlock()
		// Many names look like one in other letters, such as voicemail_2026.
		written := strings.HasPrefix(text[i:], string(kind[:1])+strings.ToLower(string(kind[1:])))
		switch {
		case e.value != "":
			known = true
		case written && (same == nil || same.kind != literal):
			unknown = true
		default:
			// Another may start in it.
			continue
		}
		i = end - 1
	}
	return known, unknown
}
