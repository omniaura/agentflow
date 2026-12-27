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
	modeText mode = iota
	// modeJSON is text that is itself JSON: values are escaped.
	modeJSON
	// modeArgs is modeJSON for a tool call's arguments.
	modeArgs
	// modeValue is one string inside a tool call's arguments, not escaped.
	modeValue
)

func (m mode) args() bool { return m == modeArgs || m == modeValue }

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

// restorer puts values back in text that arrives in pieces. It holds back
// only a tail that may be the start of a placeholder.
type restorer struct {
	s      *Session
	mode   mode
	action ToolAction
	held   string
	blocks blocks
	cut    bool
	image  imageScan
	// before is the end of the text so far.
	before string
	escape jsonEscapes
	off    offsets
}

func (s *Session) restorer(m mode, a ToolAction) *restorer {
	return &restorer{s: s, mode: m, action: a, blocks: blocks{s: s, args: m.args()}}
}

func (r *restorer) push(text string) string {
	if r.mode != modeJSON {
		text = r.blocks.push(text, false)
	}
	r.held += text
	return r.run(false)
}

// flush ends the text and returns what was held back.
func (r *restorer) flush() string {
	if r.mode != modeJSON {
		r.held += r.blocks.push("", true)
	}
	return r.run(true)
}

// stop is flush for a text that was cut off, maybe inside a placeholder.
func (r *restorer) stop() string {
	r.cut = true
	return r.flush()
}

func (r *restorer) run(final bool) string {
	text := r.held
	var b strings.Builder
	last := 0
	emit := func(end int) {
		b.WriteString(text[last:end])
		r.off.skip(text[last:end])
		r.remember(text[last:end])
	}
	for i := 0; i < len(text); i++ {
		kind, code, st := r.s.match(text, i)
		if st == matchNone || st == matchPartial && final {
			continue
		}
		if st == matchPartial {
			emit(i)
			r.held = text[i:]
			return b.String()
		}
		end := code
		for end < len(text) && end-code < maxCode && digit(text[end]) {
			end++
		}
		if !final && end == len(text) && end-code < codeLen {
			// The rest of the code may still come.
			emit(i)
			r.held = text[i:]
			return b.String()
		}
		var value string
		known := false
		if end-code >= codeLen {
			r.s.mu.Lock()
			e, ok := r.s.byToken[strings.ToLower(string(kind)+"_"+text[code:code+codeLen])]
			r.s.mu.Unlock()
			if ok {
				known, value, end = true, e.value, code+codeLen
				var wait bool
				if e.kind != literal {
					value, end, wait = r.form(e, text, end, final)
				}
				if !wait && e.kind != literal && value != "" {
					var ok bool
					if ok, wait = r.stands(text, i, end, value, final); !ok {
						known = false
					}
				}
				if wait {
					emit(i)
					r.held = text[i:]
					return b.String()
				}
			}
		}
		if !known && !final && end == len(text) && end-code < maxCode {
			emit(i)
			r.held = text[i:]
			return b.String()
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
		out := r.resolve(kind, value, known)
		b.WriteString(out)
		r.remember(out)
		r.off.replace(text[i:end], out)
		last = end
		i = end - 1
	}
	if r.cut && strings.HasSuffix(text, "_") {
		// Don't show the start of a placeholder.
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

// form reads the forms after e's placeholder, which ends at text[end:], and
// returns the value they make, or "" if there is no such form, and their end.
func (r *restorer) form(e entry, text string, end int, final bool) (value string, _ int, wait bool) {
	value = e.value
	for name := ""; ; {
		p, n := partAt(text, end, !final)
		switch {
		case p == partUnknown:
			return "", end, true
		case p == "":
			return value, end, false
		}
		end += n
		switch {
		case r.mode.args() && !argForms[p]:
			// A tool may repeat its arguments to the model, which would then
			// learn an area code.
			value = ""
		case r.mode.args() && (p == "_first" || p == "_last") && !r.hidden(e.part(p)):
			// Such as "May": on its own it wouldn't be hidden again.
			value = e.value
		case name == "" || p == "_first" || p == "_last":
			value = e.part(p)
		case p == "_spelled" && (name == "_first" || name == "_last"):
			value = entry{e.part(name), Private}.part(p)
		default:
			// Other pairs could spell a value in a way that isn't hidden
			// again when the answer is sent later.
			value = ""
		}
		name = p
	}
}

// hidden reports whether value is replaced wherever it stands.
func (r *restorer) hidden(value string) bool {
	// The detectors say whether it is private on its own.
	if r.s.learn(context.Background(), value) != nil {
		return false
	}
	r.s.mu.Lock()
	defer r.s.mu.Unlock()
	return value == "" || r.s.index.all[value] != nil
}

// argForms are the forms that tool arguments can hold.
var argForms = map[string]bool{"_first": true, "_last": true, "_digits": true, "_dashed": true, "_dotted": true, "_intl": true, "_plus": true, "_plusdashed": true, "_one": true}

// stands reports whether a value at text[start:end] will stand on its own.
// One glued to other letters, as in xANAx, couldn't be found and hidden again
// when the answer is sent later.
func (r *restorer) stands(text string, start, end int, value string, final bool) (ok, wait bool) {
	r.s.mu.Lock()
	known := r.s.index.all[value]
	inWord := known != nil && known.inWord
	r.s.mu.Unlock()
	if inWord {
		return true, false
	}
	before := r.before + text[:start]
	before = before[max(0, len(before)-8):]
	rest := text[end:]
	if !final && len(rest) < 24 && (rest == "" || rest[0] == 's' || rest[0] == '\\' || rest[0] >= utf8.RuneSelf) {
		// What follows is not clear yet.
		return false, true
	}
	return bounded(before+value+rest[:min(len(rest), 24)], len(before), len(before)+len(value)), false
}

// resolve is what a placeholder becomes.
func (r *restorer) resolve(kind Kind, value string, known bool) string {
	s := r.s
	s.mu.Lock()
	defer s.mu.Unlock()
	masked := "[private " + noun(kind) + "]"
	switch {
	case !known:
		s.stats.Unknown++
		if r.mode.args() {
			return withheldPrefix + noun(kind) + "]"
		}
		return masked
	case r.mode.args() && r.action == MaskArgs:
		s.stats.Withheld++
		return masked
	case r.mode.args() && r.action == RefuseArgs:
		s.stats.Withheld++
		return withheldPrefix + noun(kind) + "]"
	case !r.mode.args() && r.image.inside():
		// A client loads images without asking, so a value in an image's
		// address would be sent to whoever wrote that address. No web
		// address gets one: what counts as an image differs by client.
		s.stats.Withheld++
		return "private"
	}
	s.stats.Restored++
	if r.mode == modeText || r.mode == modeValue {
		return value
	}
	return escapeJSON(value)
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

func (r *restorer) remember(text string) {
	r.before += text
	r.before = r.before[max(0, len(r.before)-8):]
	switch r.mode {
	case modeText:
		r.image.feed(text)
	case modeJSON:
		// The client decodes the JSON before it shows the text.
		r.image.feed(r.escape.decode(text))
	}
}

// jsonEscapes decodes JSON string escapes in text that arrives in pieces.
type jsonEscapes struct{ held string }

func (j *jsonEscapes) decode(text string) string {
	text = j.held + text
	j.held = ""
	if strings.IndexByte(text, '\\') < 0 {
		return text
	}
	var b strings.Builder
	for i := 0; i < len(text); i++ {
		if text[i] != '\\' {
			b.WriteByte(text[i])
			continue
		}
		n := 2
		if i+1 < len(text) && text[i+1] == 'u' {
			n = 6
		}
		if i+n > len(text) {
			j.held = text[i:]
			break
		}
		var s string
		if json.Unmarshal([]byte(`"`+text[i:i+n]+`"`), &s) == nil {
			b.WriteString(s)
		}
		i += n - 1
	}
	return b.String()
}

// imageScan follows text to know when it is inside the address of something
// a client may load by itself: a Markdown or HTML image, a frame, or CSS. In
// doubt it says yes: a value is then left out of a place it is rarely wanted.
type imageScan struct {
	last uint64 // the last 8 bytes, in lower case
	// markdown is 1 in an image's description, 2 right after it, and 3 in
	// its address. depth counts brackets, or parentheses in the address.
	markdown, depth int
	angle, fresh    bool // in <...>, and before the address's first character
	// ref is 1 at a line's start, 2 after "[", 3 after "]:" and 4 in the
	// address of a reference such as "[r]: https://...".
	ref     int
	css     int // open parentheses of a CSS url( or image-set(
	tag     bool
	style   bool // in an @import
	quote   byte // the open quote in a tag or in CSS
	escaped bool
	started bool
	equals  bool // the last character in a tag, but for space, was "="
	alt     int  // brackets still open around an address in a description
	// address is on from "http", "//" or an escape to the next space: the
	// second guard, which doesn't depend on how the text is marked up.
	address bool
}

func suffix(s string) (value, mask uint64) {
	for i := range len(s) {
		value, mask = value<<8|uint64(s[i]), mask<<8|0xff
	}
	return value, mask
}

func suffixes(words ...string) (out [][2]uint64) {
	for _, w := range words {
		v, m := suffix(w)
		out = append(out, [2]uint64{v, m})
	}
	return out
}

var (
	loadingTags = suffixes("<img", "<image", "<feimage", "<source", "<video", "<audio", "<iframe", "<frame", "<link", "<script", "<embed", "<object",
		"<input", "<track", "<body", "<table", "<td", "<use", "<meta", "<base", "<form", "<portal")
	cssStarts = suffixes("url(", "-set(")
	cssImport = suffixes("@import")
)

func (s *imageScan) ends(words [][2]uint64) bool {
	for _, w := range words {
		if s.last&w[1] == w[0] {
			return true
		}
	}
	return false
}

func (s *imageScan) feed(text string) {
	if !s.started {
		s.started, s.ref = true, 1
	}
	for i := range len(text) {
		s.next(text[i])
	}
}

func (s *imageScan) next(c byte) {
	if c >= 'A' && c <= 'Z' {
		c |= 0x20
	}
	if c == '\r' {
		return
	}
	s.last = s.last<<8 | uint64(c)
	escaped := s.escaped
	s.escaped = c == '\\' && !escaped
	blank := s.last&0xffff == '\n'<<8|'\n'
	switch {
	case c == ' ', c == '\n', c == '\t', c == '<', c == '>', c == '|':
		s.address = false
	case s.last&0xffffffff == 'h'<<24|'t'<<16|'t'<<8|'p', s.last&0xffff == '/'<<8|'/', s.last&0xffff == '&'<<8|'#':
		s.address = true
	}
	s.inMarkdown(c, escaped, blank)
	s.inRef(c)
	// Tags and CSS may span lines, and a quote hides what would end them.
	if s.tag || s.css > 0 || s.style {
		switch {
		case s.quote != 0:
			if c == s.quote && !(escaped && !s.tag) {
				s.quote = 0
			}
			// CSS in an attribute, as in style="background:url(...)".
			if s.css > 0 && s.tag && s.quote == 0 {
				s.css = 0
			}
			return
		case (c == '"' || c == '\'') && (!s.tag || s.css > 0 || s.equals):
			// In a tag, only a quote after "=" opens a value.
			s.quote, s.equals = c, false
			return
		case s.tag && c == '>':
			s.tag = false
		case s.css > 0 && c == '(':
			s.css++
		case s.css > 0 && c == ')':
			s.css--
		case s.style && c == '(':
			s.css++
		case s.style && c == ';':
			s.style = false
		}
		if c != ' ' && c != '\n' && c != '\t' {
			s.equals = c == '='
		}
		return
	}
	switch {
	case c == '(' && s.ends(cssStarts):
		s.css, s.quote = 1, 0
	case c == 't' && s.ends(cssImport):
		s.style, s.quote = true, 0
	case c >= 'a' && c <= 'z' && s.ends(loadingTags):
		s.tag, s.quote, s.equals = true, 0, false
	}
}

func (s *imageScan) inMarkdown(c byte, escaped, blank bool) {
	if blank && s.markdown != 0 {
		s.markdown = 0
	}
	switch s.markdown {
	case 0:
		if c == '[' && !escaped && s.last>>8&0xff == '!' {
			s.markdown, s.depth = 1, 1
		}
	case 1:
		switch {
		case escaped:
		case c == '[':
			s.depth++
		case c == ']':
			// Brackets may not pair up, as in ![`[`](address).
			s.depth--
			s.markdown = 2
		}
	case 2:
		switch {
		case c == '(':
			s.markdown, s.alt, s.depth, s.fresh, s.angle = 3, s.depth, 1, true, false
		case s.depth <= 0:
			s.markdown = 0
		case c == ']':
			s.depth--
		default:
			s.markdown = 1
			if c == '[' {
				s.depth++
			}
		}
	case 3:
		switch {
		case escaped:
		case s.angle:
			s.angle = c != '>'
		case c == '<' && s.fresh:
			s.angle = true
		case c == '(':
			s.depth++
		case c == ')':
			if s.depth--; s.depth == 0 {
				s.markdown, s.depth = 0, 0
				if s.alt > 0 {
					s.markdown, s.depth = 1, s.alt
				}
			}
		}
		if c != ' ' && c != '\n' && c != '\t' {
			s.fresh = false
		}
	}
}

func (s *imageScan) inRef(c byte) {
	switch {
	case c == '\n':
		// A label may span lines, and the address be on the line after it.
		if s.last>>8&0xff == '\n' || s.ref != 2 && s.ref != 3 {
			s.ref = 1
		}
	case s.ref == 1 && c == '[':
		s.ref = 2
	case s.ref == 1 && strings.IndexByte(" \t>-*+.)0123456789", c) < 0:
		s.ref = 0
	case s.ref == 2 && s.last&0xffff == ']'<<8|':':
		s.ref = 3
	case s.ref == 3 && (c == '/' || c == '&' || c == '\\'):
		s.ref = 4
	}
}

func (s *imageScan) inside() bool {
	return s.address || s.markdown == 3 || s.ref == 4 || s.tag || s.css > 0 || s.style
}

// offsets maps positions in one text to the same place in another where
// some parts were replaced. Positions count characters, as providers do.
type offsets []shift

// shift is one replacement: characters [from, fromEnd) became [to, toEnd).
type shift struct{ from, fromEnd, to, toEnd int }

func (o *offsets) end() (from, to int) {
	if n := len(*o); n > 0 {
		return (*o)[n-1].fromEnd, (*o)[n-1].toEnd
	}
	return 0, 0
}

// add records same, unchanged text, and then from having become to.
func (o *offsets) add(same, from, to string) {
	o.skip(same)
	o.replace(from, to)
}

func (o *offsets) skip(same string) {
	if same == "" {
		return
	}
	n := utf8.RuneCountInString(same)
	f, t := o.end()
	*o = append(*o, shift{f + n, f + n, t + n, t + n})
}

func (o *offsets) replace(from, to string) {
	f, t := o.end()
	*o = append(*o, shift{f, f + utf8.RuneCountInString(from), t, t + utf8.RuneCountInString(to)})
}

// at maps pos. Inside a replaced part it is that part's start, or its end
// when pos ends a range.
func (o offsets) at(pos int, end bool) int {
	delta := 0
	for _, s := range o {
		if pos < s.from || pos == s.from && !(s.from == s.fromEnd) {
			break
		}
		if pos >= s.fromEnd {
			delta = s.toEnd - s.fromEnd
			continue
		}
		if end {
			return s.toEnd
		}
		return s.to
	}
	return pos + delta
}
