package afprivacy

import (
	"context"
	"encoding/json"
	"regexp"
	"slices"
	"strconv"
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
	half   string // a JSON escape that is not complete yet
	blocks blocks
	cut    bool
	// image may be shared by the texts of one reply.
	image *addressScan
	ctx   context.Context
	// probe means a copy that only looks ahead, and counts nothing.
	probe bool
	// before is the end of the text so far.
	before string
	escape jsonEscapes
	// nested is the end of the decoded JSON strings so far.
	nested string
	// broken means that the arguments so far end in a broken escape.
	broken bool
	// off maps positions in the text with its blocks worked out to those in
	// the restored one, and pre those in the model's text to the former.
	off, pre offsets
}

// position maps a position in the model's text to the restored one.
func (r *restorer) position(pos int, end bool) int {
	if r.held != "" {
		r = r.ahead()
	}
	return r.off.at(r.pre.at(pos, end), end)
}

func (s *Session) restorer(m mode, a ToolAction) *restorer {
	r := &restorer{s: s, mode: m, action: a, image: &addressScan{}, escape: jsonEscapes{strings: true}, ctx: context.Background()}
	r.blocks = blocks{s: s, args: m.args(), refuse: r.inAddress, refs: func() bool { return r.ahead().image.refs }, apart: r.apart}
	return r
}

// asWritten reports that the answer keeps its placeholders.
func (r *restorer) asWritten() bool { return !r.mode.args() && !r.s.cfg.Destination.restores() }

func (r *restorer) push(text string) string {
	if r.asWritten() {
		return text
	}
	if r.mode == modeJSON || r.mode == modeArgs {
		text = r.half + text
		n := wholeEscapes(text)
		text, r.half = r.plainEscapes(text[:n]), text[n:]
	}
	if r.mode != modeJSON {
		return r.pushBlocks(text, false)
	}
	r.held += text
	return r.run(false)
}

// pushBlocks puts back values piece by piece, so that a block knows what the
// values before it did to the text.
func (r *restorer) pushBlocks(text string, final bool) string {
	var b strings.Builder
	r.blocks.push(text, final, func(raw, s string, result bool) {
		if raw == s {
			r.pre.skip(s)
		} else {
			r.pre.replace(raw, s)
		}
		// What comes next depends on values.
		r.image.valued = r.image.valued || result
		r.held += s
		b.WriteString(r.run(false))
	})
	return b.String()
}

// inAddress reports whether a block that comes now would be in an address.
func (r *restorer) inAddress() bool { return r.ahead().image.inside() }

// apart reports whether what comes now starts a word.
func (r *restorer) apart() bool {
	before := r.ahead().before
	return before == "" || space(before[len(before)-1])
}

// ahead is a copy of r that has shown the text it held back.
func (r *restorer) ahead() *restorer {
	c, image := *r, *r.image
	c.probe, c.image, c.off = true, &image, slices.Clip(r.off)
	c.run(true)
	return &c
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
		r.pre.skip(text)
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
		digits := hexDigits(text[i+2:])
		if digits < 4 && r.mode == modeJSON {
			// No escape, and wholeEscapes holds back one that is cut off. The
			// next text of the reply must not go on with it.
			b.WriteString(text[last:i])
			r.pre.skip(text[last:i])
			r.pre.replace(`\`, "")
			last, n = i+1, 1
		} else if digits < 4 {
			broken = i + 2 + digits
			r.broken = broken == len(text)
		} else if i != broken {
			if c, _ := strconv.ParseUint(text[i+2:i+6], 16, 16); c < utf8.RuneSelf && (alnum(byte(c)) || c == '_') {
				b.WriteString(text[last:i])
				r.pre.skip(text[last:i])
				b.WriteByte(byte(c))
				r.pre.replace(text[i:i+6], string(rune(c)))
				last = i + 6
			}
		}
		i += n
	}
	b.WriteString(text[last:])
	r.pre.skip(text[last:])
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

// flush ends the text and returns what was held back.
func (r *restorer) flush() string {
	if r.mode != modeJSON {
		out := r.pushBlocks(r.half, true)
		r.half = ""
		return out + r.run(true)
	}
	out := r.run(true)
	if r.half != "" || cutEscape.MatchString(r.nested) {
		// The next text of the reply may go on with the escape, which could
		// start a tag. The JSON is broken here in any case.
		r.half = ""
		r.image.unclear()
	}
	return out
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
	emit := func(end int) { r.show(&b, text[last:end], text[end:], true) }
	for i := 0; i < len(text); i++ {
		if !final && !r.mode.args() && r.char(text[i:]) == '<' {
			if _, clear := startsTag(r.plain(text[i:])); !clear {
				emit(i)
				r.held = text[i:]
				return b.String()
			}
		}
		if r.mode == modeJSON || r.mode == modeArgs {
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
			emit(i)
			r.held = text[i:]
			return b.String()
		}
		end := code
		for end < len(text) && end-code < maxCode && digit(text[end]) {
			end++
		}
		if !final && end == len(text) && (end-code < codeLen || end-code == codeLen && r.mode.args()) {
			// The rest of the code may still come.
			emit(i)
			r.held = text[i:]
			return b.String()
		}
		var value string
		known := false
		// A digit after a code may be text that follows a value. In a tool's
		// arguments it would make another value, so it isn't taken for one.
		if end-code == codeLen || end-code > codeLen && !r.mode.args() {
			r.s.mu.Lock()
			e, ok := r.s.byToken[strings.ToLower(string(kind)+"_"+text[code:code+codeLen])]
			r.s.mu.Unlock()
			if ok {
				known, value, end = true, e.value, code+codeLen
				var wait bool
				if e.kind != literal {
					value, end, wait = r.form(e, text, end, final)
				}
				if e.partial && r.mode.args() {
					value = ""
				}
				if !wait && (e.kind != literal || e.alias) && value != "" {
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
		after := ""
		if open, mail := r.image.html.addressed(); (open || mail) && known && !r.mode.args() {
			if end == len(text) && !final {
				r.held = text[i:]
				return b.String()
			}
			// Only as the whole of <...> is it an address. Anything after it
			// would make it a tag with attributes.
			if strings.HasPrefix(text[end:], ">") {
				after = ">"
			}
			if mail && (after == "" || !autolink("mailto:"+value)) {
				r.image.html.state = htmlOver
			}
		}
		out := r.resolve(kind, value, known)
		r.image.valued = r.image.valued || !r.image.inside()
		from := b.Len()
		r.show(&b, out, after, false)
		r.off.replace(text[i:end], b.String()[from:])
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
			value = entry{value: e.part(name), kind: Private}.part(p)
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
	if r.s.learn(r.ctx, value) != nil {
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
	before := r.before + text[max(0, start-16):start]
	before = before[max(0, len(before)-16):]
	rest := text[end:]
	if !final && len(rest) < lookahead && (rest == "" || rest[0] == 's' || rest[0] == '\\' || rest[0] >= utf8.RuneSelf) {
		// What follows is not clear yet.
		return false, true
	}
	if next, wait := r.nextValue(rest, final); wait {
		return false, true
	} else if next != "" {
		rest = next
	}
	return bounded(before+value+rest[:min(len(rest), lookahead)], len(before), len(before)+len(value)), false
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

// resolve is what a placeholder becomes.
func (r *restorer) resolve(kind Kind, value string, known bool) string {
	s := r.s
	s.mu.Lock()
	defer s.mu.Unlock()
	if r.probe {
		defer func(st Stats) { s.stats = st }(s.stats)
	}
	masked := "[private " + noun(kind) + "]"
	switch {
	case !r.mode.args() && r.image.inside():
		// A client loads images without asking, so a value in an image's
		// address would be sent to whoever wrote that address. No web
		// address gets one: what counts as an image differs by client. First,
		// as whether a code fits here can depend on its value.
		s.stats.Withheld++
		return "private"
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

// escapedMarkup is an escape, in text that is JSON already decoded, of a
// character that markup is made of.
var escapedMarkup = regexp.MustCompile(`\\(?:/|u00[0-7][0-9a-fA-F])`)

// cutEscape is the start of such an escape at the end of a text.
var cutEscape = regexp.MustCompile(`\\(?:u0{0,2}|u00[0-7])?$`)

func (r *restorer) remember(text string) {
	r.before += text
	r.before = r.before[max(0, len(r.before)-16):]
	switch r.mode {
	case modeText:
		r.image.feed(text)
	case modeJSON:
		// The client decodes the JSON before it shows the text.
		text = r.escape.decode(text)
		r.image.json = true
		r.image.feed(text)
		r.image.json = false
		// A string can hold JSON of its own. The client may decode that too,
		// and these escapes would hide an address or a tag from the scan.
		r.nested += text
		if escapedMarkup.MatchString(r.nested) {
			r.image.unclear()
		}
		r.nested = r.nested[max(0, len(r.nested)-5):]
	}
}

// show writes s, which text comes after. All that a user sees goes through it,
// so that after a value nothing starts that a client loads by itself. With
// track, it records where s stays the same.
func (r *restorer) show(b *strings.Builder, s, after string, track bool) {
	last := 0
	pass := func(end int) {
		b.WriteString(s[last:end])
		if track {
			r.off.skip(s[last:end])
		}
		r.remember(s[last:end])
		last = end
	}
	if !r.mode.args() && r.image.valued {
		if s != "" && byte(r.image.last) == '<' && (letter(r.char(s)) || r.mode == modeJSON && s[0] == '"') && (track || after == "" || !autolink(s)) {
			// The "<" came from another block or a value, or a value follows it.
			b.WriteByte(' ')
			if track {
				r.off.replace("", " ")
			}
			r.remember(" ")
		}
		for i := 0; i < len(s); {
			c, n := r.char(s[i:]), 1
			if r.mode == modeJSON {
				n = escapeLen(s[i:])
			}
			switch c {
			case '[', ':':
				pass(i)
				if r.image.breaks(c) {
					b.WriteByte(' ')
					if track {
						r.off.replace("", " ")
					}
					r.remember(" ")
				}
			case '<':
				if tag, _ := startsTag(r.plain(s[i:min(len(s), i+12*maxTag)] + after[:min(len(after), 12*maxTag)])); tag {
					pass(i + n)
					b.WriteByte(' ')
					if track {
						r.off.replace("", " ")
					}
					r.remember(" ")
				}
			}
			i += n
		}
	}
	pass(len(s))
}

// char is the character text starts with, if it is one that can start markup.
func (r *restorer) char(text string) byte {
	if text[0] != '\\' || r.mode != modeJSON || escapeLen(text) != 6 {
		return text[0]
	}
	if c, err := strconv.ParseUint(text[2:6], 16, 16); err == nil && c < utf8.RuneSelf {
		return byte(c)
	}
	return 0
}

// plain is the start of text as a client reads it.
func (r *restorer) plain(text string) string {
	if r.mode != modeJSON {
		return text[:min(len(text), 2*maxTag)]
	}
	j := jsonEscapes{strings: true}
	return j.decode(text[:min(len(text), 12*maxTag)])
}

// jsonEscapes decodes JSON string escapes in text that arrives in pieces.
type jsonEscapes struct {
	held string
	// strings puts stringEdge in place of the quotes around strings.
	strings bool
}

func (j *jsonEscapes) decode(text string) string {
	// Not a quote's stringEdge, but a control as before.
	text = j.held + strings.ReplaceAll(text, "\x00", "\x01")
	j.held = ""
	if strings.IndexByte(text, '\\') < 0 && (!j.strings || strings.IndexByte(text, '"') < 0) {
		return text
	}
	var b strings.Builder
	for i := 0; i < len(text); i++ {
		if text[i] != '\\' {
			if text[i] == '"' && j.strings {
				b.WriteByte(stringEdge)
			} else {
				b.WriteByte(text[i])
			}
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
			b.WriteString(strings.ReplaceAll(s, "\x00", "\x01"))
		}
		i += n - 1
	}
	return b.String()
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
		inserted := s.from == s.fromEnd && s.to != s.toEnd
		if pos < s.from || pos == s.from && (s.from != s.fromEnd || inserted && end) {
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
