package afprivacy

import (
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
	partial := matchNone
	for _, k := range s.kinds {
		if string(k)[0]|0x20 != c {
			continue
		}
		rest := text[i:]
		if len(rest) < len(k) {
			if strings.EqualFold(rest, string(k)[:len(rest)]) {
				partial = matchPartial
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
			partial = matchPartial
			continue
		}
		if tail[0] == '_' && digit(tail[1]) {
			return k, j + 1, matchFull
		}
	}
	return "", 0, partial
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
	off    offsets
}

func (s *Session) restorer(m mode, a ToolAction) *restorer {
	newline := "\n"
	if m == modeArgs {
		newline = `\n`
	}
	return &restorer{s: s, mode: m, action: a, blocks: blocks{s: s, newline: newline}}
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
				// Forms can follow each other, as in _last_spelled.
				for whole := e; whole.kind != literal; {
					p, n := partAt(text, end, !final)
					if p == partUnknown {
						emit(i)
						r.held = text[i:]
						return b.String()
					}
					if p == "" {
						break
					}
					end += n
					if p == "_first" || p == "_last" {
						e = whole
					}
					if value = e.part(p); value == "" {
						value = "unknown"
						break
					}
					e = entry{value, Private}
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
		// address would be sent to whoever wrote that address.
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
	if !r.mode.args() {
		r.image.feed(text)
	}
}

// imageScan follows text to know when it is inside the address of something
// a client may load by itself: a Markdown or HTML image, a frame, or CSS.
type imageScan struct {
	last uint64 // the last 8 bytes, in lower case
	// markdown is 1 in an image's description and 2 in its address.
	markdown int
	// ref is 1 at a line's start, 2 after "[", 3 after "]:" and 4 in the
	// address of a reference such as "[r]: https://...".
	ref      int
	tag, css bool
	started  bool
}

func suffix(s string) (value, mask uint64) {
	for i := range len(s) {
		value, mask = value<<8|uint64(s[i]), mask<<8|0xff
	}
	return value, mask
}

var loadingTags = func() (out [][2]uint64) {
	for _, t := range []string{"<img", "<image", "<source", "<video", "<audio", "<iframe", "<link", "<script", "<embed", "<object", "<input", "<track", "<body", "<use"} {
		v, m := suffix(t)
		out = append(out, [2]uint64{v, m})
	}
	return out
}()

func (s *imageScan) feed(text string) {
	if !s.started {
		s.started, s.ref = true, 1
	}
	for i := range len(text) {
		c := text[i]
		if c >= 'A' && c <= 'Z' {
			c |= 0x20
		}
		s.last = s.last<<8 | uint64(c)
		two := s.last & 0xffff
		switch {
		case c == '\n':
			if s.markdown == 2 {
				s.markdown = 0
			}
			s.ref = 1
			continue
		case two == '!'<<8|'[':
			s.markdown = 1
		case two == ']'<<8|'(' && s.markdown == 1:
			s.markdown = 2
		case c == ')':
			s.css = false
			if s.markdown == 2 {
				s.markdown = 0
			}
		case c == '>':
			s.tag = false
		case s.last&0xffffffff == 'u'<<24|'r'<<16|'l'<<8|'(':
			s.css = true
		}
		switch {
		case s.ref == 1 && c == '[':
			s.ref = 2
		case s.ref == 1 && c != ' ' && c != '>':
			s.ref = 0
		case s.ref == 2 && two == ']'<<8|':':
			s.ref = 3
		case s.ref == 3 && c == '/':
			s.ref = 4
		}
		if c >= 'a' && c <= 'z' && !s.tag {
			for _, t := range loadingTags {
				if s.last&t[1] == t[0] {
					s.tag = true
				}
			}
		}
	}
}

func (s *imageScan) inside() bool { return s.markdown == 2 || s.ref == 4 || s.tag || s.css }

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
