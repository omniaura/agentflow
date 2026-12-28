package afprivacy

import (
	"context"
	"encoding/json"
	"strings"
	"unicode"
	"unicode/utf8"
)

type mode int

const (
	// modeArgs is a tool call's arguments as JSON text.
	modeArgs mode = iota
	// modeValue is one string of them, or the text that a custom tool gets.
	modeValue
)

type matchState int

const (
	matchNone matchState = iota
	// matchPartial is text that more text could make a placeholder.
	matchPartial
	matchFull
)

// match looks for a placeholder's start at s[i:]: a kind, an underscore,
// and then its digits, which start at the returned offset. Letter case and a
// Markdown escape before the underscore don't matter.
func (s *Session) match(text string, i int) (Kind, int, matchState) {
	c := text[i] | 0x20
	if c < 'a' || c > 'z' {
		return "", 0, matchNone
	}
	partial, kind := matchNone, Kind("")
	for _, k := range s.kinds {
		if string(k)[0]|0x20 != c {
			continue
		}
		rest := text[i:]
		if len(rest) < len(k) {
			if strings.EqualFold(rest, string(k)[:len(rest)]) {
				partial, kind = matchPartial, k
			}
			continue
		}
		if !strings.EqualFold(rest[:len(k)], string(k)) {
			continue
		}
		j := i + len(k)
		for n := 0; n < 2 && j < len(text) && text[j] == '\\'; n++ {
			j++
		}
		tail := text[j:]
		if tail == "" || tail == "_" {
			partial, kind = matchPartial, k
			continue
		}
		if tail[0] == '_' && digit(tail[1]) {
			return k, j + 1, matchFull
		}
	}
	return kind, 0, partial
}

func wordy(r rune) bool  { return unicode.IsLetter(r) || unicode.IsDigit(r) }
func joiner(r rune) bool { return r > unicode.MaxLatin1 && !unicode.IsUpper(r) && !unicode.IsLower(r) }

// restorer writes a tool call's arguments, which arrive in pieces. A field that is
// exactly one placeholder gets its value, if the tool may have it. Everything else
// stays as the model wrote it, and CheckToolCall refuses a call that still has a
// placeholder. So a value always is a whole field, and the next request, which
// has the call again, finds it by comparing the field.
type restorer struct {
	s      *Session
	mode   mode
	action ToolAction
	ctx    context.Context
	// held is the end of the text so far, which may still be a placeholder.
	held string
	cut  bool // the text ended too early
	// place is where the text is: outside strings, in one that is no
	// placeholder, or in one that may be.
	place place
	// escaped means that a backslash was the last byte of such a string.
	escaped bool
}

type place int

const (
	outside place = iota
	inText
	inField
)

func (s *Session) restorer(ctx context.Context, m mode, a ToolAction) *restorer {
	r := &restorer{s: s, mode: m, action: a, ctx: ctx}
	if m == modeValue {
		r.place = inField
	}
	return r
}

// whole restores a complete text.
func (r *restorer) whole(text string) string {
	out := r.push(text)
	return out + r.flush()
}

func (r *restorer) push(text string) string {
	r.held += text
	return r.run(false)
}

// flush ends the text and returns what was held back.
func (r *restorer) flush() string { return r.run(true) }

func (r *restorer) run(final bool) string {
	switch {
	case r.action == MaskArgs:
		return r.describe(final)
	case r.action != RestoreArgs || r.cut:
		return r.take(len(r.held))
	case r.mode == modeValue:
		return r.value(final)
	}
	var b strings.Builder
	for r.held != "" {
		switch r.place {
		case outside:
			at := strings.IndexByte(r.held, '"')
			if at < 0 {
				at = len(r.held)
			} else {
				r.place = inField
			}
			b.WriteString(r.take(at))
		case inText:
			end := 0
			for end < len(r.held) && r.place == inText {
				switch {
				case r.escaped:
					r.escaped = false
				case r.held[end] == '\\':
					r.escaped = true
				case r.held[end] == '"':
					r.place = outside
				}
				end++
			}
			b.WriteString(r.take(end))
		case inField:
			end := 1 + codeBytes(r.held[1:])
			if end == len(r.held) && end <= maxField && !final {
				return b.String()
			}
			if end == len(r.held) || r.held[end] != '"' || r.held[end-1] == '\\' {
				r.place = inText
				b.WriteString(r.take(1))
				continue
			}
			value, ok := r.field(r.held[1:end])
			if ok {
				// A key is no field. What follows says which it is.
				after := r.held[end+1 : min(len(r.held), end+1+maxField)]
				next := strings.TrimLeft(after, " \t\r\n")
				if next == "" && !final && len(after) < maxField {
					return b.String()
				}
				ok = next != "" && strings.IndexByte(",}]", next[0]) >= 0
			}
			r.place = outside
			if text := r.take(end + 1); ok {
				r.restored()
				b.WriteString(`"` + escapeJSON(value) + `"`)
			} else {
				b.WriteString(text)
			}
		}
	}
	return b.String()
}

// take returns the first n bytes held back.
func (r *restorer) take(n int) string {
	out := r.held[:n]
	r.held = r.held[n:]
	return out
}

// value is run for a text that is one field.
func (r *restorer) value(final bool) string {
	if r.place == inField && codeBytes(r.held) == len(r.held) && len(r.held) <= maxField {
		if !final {
			return ""
		}
		if value, ok := r.field(r.held); ok {
			r.restored()
			r.held = ""
			return value
		}
	}
	r.place = inText
	return r.take(len(r.held))
}

// maxField is more bytes than a placeholder with its forms has.
const maxField = 80

// codeBytes counts the bytes that text starts with and a placeholder can have.
func codeBytes(text string) int {
	n := 0
	for n < len(text) && (alnum(text[n]) || text[n] == '_' || text[n] == '\\') {
		n++
	}
	return n
}

// field returns the value of a field that is exactly one placeholder.
func (r *restorer) field(text string) (string, bool) {
	if text == "" {
		return "", false
	}
	e, _, end := r.s.code(text, 0)
	if end == 0 || e.value == "" {
		return "", false
	}
	value := e.value
	if e.kind != literal {
		value, end = r.form(e, text, end)
	}
	if end != len(text) || value == "" || !utf8.ValidString(value) {
		return "", false
	}
	return value, true
}

func (r *restorer) restored() {
	r.s.mu.Lock()
	r.s.stats.Restored++
	r.s.mu.Unlock()
}

// code reads the placeholder at text[i:], up to its forms, and returns its end or
// 0. One that this session doesn't have, altered or made up, has no value.
func (s *Session) code(text string, i int) (e entry, kind Kind, end int) {
	kind, at, st := s.match(text, i)
	if st != matchFull {
		return entry{}, "", 0
	}
	end = at
	for end < len(text) && end-at < maxCode && digit(text[end]) {
		end++
	}
	if end-at < minCode {
		// A constant such as EMAIL_2.
		return entry{}, "", 0
	}
	if end-at == codeLen {
		s.mu.Lock()
		e = s.byToken[strings.ToLower(string(kind)+"_"+text[at:end])]
		s.mu.Unlock()
	}
	return e, kind, end
}

// form is entry.form with the forms that a tool can have. A tool may repeat its
// arguments to the model, which would then learn an area code.
func (r *restorer) form(e entry, text string, end int) (value string, _ int) {
	value = e.value
	for last := ""; ; {
		p, n := partAt(text, end)
		if p == "" {
			return value, end
		}
		end += n
		switch {
		case !argForms[p] || last != "":
			value = ""
		case (p == "_first" || p == "_last") && !r.hidden(e.part(p)):
			// Such as "May": on its own it wouldn't be hidden again.
			value = e.value
		default:
			value = e.part(p)
		}
		last = p
	}
}

// hidden reports whether value is replaced wherever it stands.
func (r *restorer) hidden(value string) bool {
	// The detectors say whether it is private on its own.
	if r.s.learn(r.ctx, value, false) != nil {
		return false
	}
	r.s.mu.Lock()
	defer r.s.mu.Unlock()
	return value == "" || r.s.index.all[value] != nil
}

// argForms are the forms that tool arguments can hold.
var argForms = map[string]bool{"_first": true, "_last": true, "_digits": true, "_dashed": true, "_dotted": true, "_intl": true, "_plus": true, "_plusdashed": true, "_one": true}

// describe puts a description in place of each placeholder, wherever it stands.
func (r *restorer) describe(final bool) string {
	end := len(r.held)
	if !final {
		// The end may be the start of a placeholder.
		for end > 0 && codeBytes(r.held[end-1:end]) == 1 {
			end--
		}
		if len(r.held)-end > 2*maxField {
			end = len(r.held) - maxField
		}
	}
	var b strings.Builder
	last := 0
	for i := 0; i < end; i++ {
		e, kind, at := r.s.code(r.held, i)
		if at == 0 || e.value == "" {
			continue
		}
		for range 2 {
			// Such as _last_spelled.
			if _, n := partAt(r.held, at); e.kind != literal {
				at += n
			}
		}
		b.WriteString(r.held[last:i] + "[private " + noun(kind) + "]")
		last, i, end = at, at-1, max(end, at)
		r.s.mu.Lock()
		r.s.stats.Withheld++
		r.s.mu.Unlock()
	}
	b.WriteString(r.held[last:end])
	r.held = r.held[end:]
	return b.String()
}

func escapeJSON(s string) string {
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if enc.Encode(s) != nil {
		return ""
	}
	out := strings.TrimSuffix(b.String(), "\n")
	return out[1 : len(out)-1]
}
