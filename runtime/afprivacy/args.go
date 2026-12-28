package afprivacy

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

type mode int

const (
	// modeArgs is a tool call's arguments as JSON text: values are escaped.
	modeArgs mode = iota
	// modeValue is one string inside them, not escaped.
	modeValue
)

// withheldPrefix marks arguments CheckToolCall refuses.
const withheldPrefix = "[withheld private "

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

// restorer puts values in a tool call's arguments, which arrive in pieces. It
// holds back only a tail that may be the start of a placeholder.
type restorer struct {
	s      *Session
	mode   mode
	action ToolAction
	held   string
	half   string // a JSON escape that is not complete yet
	cut    bool
	ctx    context.Context
	// before is the end of the text so far.
	before string
	// broken means that the arguments so far end in a broken escape.
	broken bool
	// text is how what was written so far reads.
	text layer
}

func (s *Session) restorer(ctx context.Context, m mode, a ToolAction) *restorer {
	return &restorer{s: s, mode: m, action: a, ctx: ctx}
}

// whole restores a complete text.
func (r *restorer) whole(text string) string {
	out := r.push(text)
	return out + r.flush()
}

func (r *restorer) push(text string) string {
	if r.mode == modeArgs {
		text = r.half + text
		n := wholeEscapes(text)
		text, r.half = r.plainEscapes(text[:n]), text[n:]
	}
	r.held += text
	return r.run(false)
}

// flush ends the text and returns what was held back.
func (r *restorer) flush() string {
	r.held += r.half
	r.half = ""
	return r.run(true)
}

// plainEscapes writes letters, digits and "_" that are JSON escapes as
// themselves, so that a placeholder is found however it is written.
func (r *restorer) plainEscapes(text string) string {
	// Right after a broken escape, another one could complete it.
	broken := -1
	if r.broken {
		broken = 0
	}
	r.broken = r.broken && text == ""
	if !strings.Contains(text, `\u`) {
		return text
	}
	var b strings.Builder
	last := 0
	for i := 0; i < len(text); {
		n := escapeLen(text[i:])
		if n == 1 || text[i+1] != 'u' {
			i += n
			continue
		}
		if digits := hexDigits(text[i+2:]); digits < 4 {
			broken = i + 2 + digits
			r.broken = broken == len(text)
		} else if i != broken {
			if c, _ := strconv.ParseUint(text[i+2:i+6], 16, 16); c < utf8.RuneSelf && (alnum(byte(c)) || c == '_') {
				b.WriteString(text[last:i])
				b.WriteByte(byte(c))
				last = i + 6
			}
		}
		i += n
	}
	b.WriteString(text[last:])
	return b.String()
}

// hexDigits counts the hexadecimal digits that text starts with, up to 4.
func hexDigits(text string) int {
	n := 0
	for n < min(4, len(text)) && strings.IndexByte("0123456789abcdefABCDEF", text[n]) >= 0 {
		n++
	}
	return n
}

// escapeLen is the length of the JSON escape or the byte that text starts with.
func escapeLen(text string) int {
	switch {
	case text[0] != '\\' || len(text) < 2 || strings.IndexByte(`"\/bfnrtu`, text[1]) < 0:
		return 1
	case text[1] == 'u' && hexDigits(text[2:]) == 4:
		return 6
	}
	return 2
}

// wholeEscapes is the length of text without a JSON escape cut off at its end.
func wholeEscapes(text string) int {
	for i := max(0, len(text)-5); i < len(text); i++ {
		if text[i] != '\\' {
			continue
		}
		// An odd number of backslashes starts an escape.
		n := len(text[:i+1]) - len(strings.TrimRight(text[:i+1], "\\"))
		if n%2 == 1 && (i+1 == len(text) || text[i+1] == 'u' && i+2+hexDigits(text[i+2:]) == len(text) && i+6 > len(text)) {
			return i
		}
	}
	return len(text)
}

func (r *restorer) run(final bool) string {
	text := r.held
	var b strings.Builder
	last := 0
	emit := func(end int) {
		b.WriteString(text[last:end])
		r.remember(text[last:end])
	}
	hold := func(i int) string {
		emit(i)
		r.held = text[i:]
		return b.String()
	}
	for i := 0; i < len(text); i++ {
		if r.mode == modeArgs {
			if n := escapeLen(text[i:]); n > 1 {
				// No placeholder starts within an escape.
				i += n - 1
				continue
			}
		}
		kind, code, st := r.s.match(text, i)
		if st == matchNone || st == matchPartial && final {
			continue
		}
		if st == matchPartial {
			return hold(i)
		}
		end := code
		for end < len(text) && end-code < maxCode && digit(text[end]) {
			end++
		}
		if !final && end == len(text) && end-code <= codeLen {
			// The rest of the code may still come.
			return hold(i)
		}
		var value string
		known := false
		// A digit after a code would make another value of it.
		if end-code == codeLen {
			r.s.mu.Lock()
			e, ok := r.s.byToken[strings.ToLower(string(kind)+"_"+text[code:end])]
			r.s.mu.Unlock()
			if ok {
				known, value = true, e.value
				var wait bool
				if e.kind != literal {
					value, end, wait = r.form(e, text, end, final)
				}
				if !wait && (e.kind != literal || e.alias != "") && value != "" {
					known, wait = r.stands(text[last:i], text[end:], value, final)
				}
				if wait {
					return hold(i)
				}
			}
		}
		if !known && !final && end == len(text) && end-code < maxCode {
			return hold(i)
		}
		if !known && end-code < minCode && !(r.cut && end == len(text)) {
			// A constant such as EMAIL_2.
			i = end - 1
			continue
		}
		emit(i)
		if known && value == "" {
			value = "unknown"
		}
		if known && r.action == RestoreArgs {
			least := 0
			if r.mode == modeArgs {
				least = 1
			}
			value, known = r.text.place(value, least)
		}
		out := r.resolve(kind, value, known)
		b.WriteString(out)
		r.remember(out)
		last = end
		i = end - 1
	}
	if r.cut && strings.HasSuffix(text, "_") {
		// Don't pass on the start of a placeholder.
		for i := max(last, len(text)-20); i < len(text); i++ {
			if k, _, st := r.s.match(text, i); st == matchPartial {
				text = text[:i] + "[private " + noun(k) + "]"
				break
			}
		}
	}
	emit(len(text))
	r.held = ""
	return b.String()
}

func (r *restorer) remember(text string) {
	r.text.feed(text)
	r.before += text
	r.before = r.before[max(0, len(r.before)-16):]
}

// form is entry.form for text that may go on, with the forms that a tool can
// have. A tool may repeat its arguments to the model, which would then learn
// an area code.
func (r *restorer) form(e entry, text string, end int, final bool) (value string, _ int, wait bool) {
	value = e.value
	for last := ""; ; {
		p, n := partAt(text, end, !final)
		switch {
		case p == partUnknown:
			return "", end, true
		case p == "":
			return value, end, false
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

// lookahead is the most text after a value that says whether it stands alone.
const lookahead = maxEscape + 16

// stands reports whether a value between before and rest will stand on its own.
// One glued to other letters, as in xANAx, couldn't be found and hidden again
// when the call is sent later.
func (r *restorer) stands(before, rest, value string, final bool) (ok, wait bool) {
	r.s.mu.Lock()
	known := r.s.index.all[value]
	inWord := known != nil && known.inWord
	r.s.mu.Unlock()
	if inWord {
		return true, false
	}
	before = r.before + before
	before = before[max(0, len(before)-16):]
	if !final && len(rest) < lookahead && (rest == "" || rest[0] == 's' || rest[0] == '\\' || rest[0] >= utf8.RuneSelf) {
		// What follows is not clear yet.
		return false, true
	}
	if next, wait := r.nextValue(rest, final); wait {
		return false, true
	} else if next != "" {
		// More may follow it, which can't be told yet.
		rest = next + "x"
	}
	rest = rest[:min(len(rest), lookahead)]
	if !bounded(before+value+rest, len(before), len(before)+len(value)) {
		return false, false
	}
	after := strings.TrimPrefix(rest, "s")
	if after == "" || after[0] != '\\' {
		return true, false
	}
	// Each time JSON is read, a backslash less is left, and \u may make any
	// letter, also after another escape. Only one that is a character by itself
	// for sure is fine.
	c := strings.TrimLeft(after, `\`)
	if c == "" {
		return len(after) < lookahead, false
	}
	next, wait := r.nextValue(c, final)
	if wait {
		return false, true
	}
	if _, _, st := r.s.match(c, 0); st == matchFull {
		return next != "" && next[0] != 'u', false
	}
	if c[0] != 'u' {
		return true, false
	}
	v, err := strconv.ParseUint(c[1:min(len(c), 5)], 16, 16)
	return err == nil && len(c) >= 5 && len(after)-len(c) == 1 && v != '\\' && !wordy(escaped(v)), false
}

// nextValue is the value whose placeholder text starts with, or "": what
// follows a value is that value, and not the name of its placeholder.
func (r *restorer) nextValue(text string, final bool) (value string, wait bool) {
	if text == "" {
		return "", false
	}
	kind, code, st := r.s.match(text, 0)
	if st != matchFull {
		return "", st == matchPartial && !final
	}
	end := code
	for end < len(text) && end-code < codeLen && digit(text[end]) {
		end++
	}
	if end-code < codeLen {
		return "", end == len(text) && !final
	}
	r.s.mu.Lock()
	e, ok := r.s.byToken[strings.ToLower(string(kind)+"_"+text[code:end])]
	r.s.mu.Unlock()
	if !ok || e.kind == literal {
		return e.value, false
	}
	value, _, wait = r.form(e, text, end, final)
	return value, wait
}

// resolve is what a placeholder becomes. value is as it has to be written.
func (r *restorer) resolve(kind Kind, value string, known bool) string {
	s := r.s
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case !known:
		s.stats.Unknown++
		return withheldPrefix + noun(kind) + "]"
	case r.action == RestoreArgs:
	case r.action == RefuseArgs:
		s.stats.Withheld++
		return withheldPrefix + noun(kind) + "]"
	default:
		s.stats.Withheld++
		return "[private " + noun(kind) + "]"
	}
	s.stats.Restored++
	return value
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
