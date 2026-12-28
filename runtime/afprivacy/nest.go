package afprivacy

import (
	"strconv"
	"strings"
	"unicode/utf8"
)

// layer follows a text as it comes, to know how embedded will read it: as JSON,
// whose strings may be JSON again, or as it is. A value put in a place where that
// reading changes it, as when \n in it becomes a new line, wouldn't be found and
// hidden again when the call is sent later.
type layer struct {
	// form is 0 while the text has only spaces, then 'j' while it may be JSON,
	// and 't' once it can't be.
	form  byte
	depth int
	// stack holds the open brackets, and want what may come next: a value 'v',
	// a value or the end 'V', a key 'k', a key or the end 'K', ':' or ','.
	stack []byte
	want  byte
	word  string // an unfinished number, true, false or null
	// child reads the string that the text is in.
	child *layer
	key   bool
	esc   string // an unfinished escape in it
}

func (l *layer) feed(text string) {
	for i := range len(text) {
		l.next(text[i])
	}
}

func (l *layer) next(c byte) {
	switch {
	case l.form == 't':
	case l.child != nil:
		if !l.inString(c) {
			l.form, l.child = 't', nil
		}
	case l.form == 0 && strings.IndexByte(" \t\r\n", c) >= 0:
	case l.form == 0 && (c != '{' && c != '[' || l.depth >= maxDepth):
		l.form = 't'
	default:
		if l.form == 0 {
			l.form, l.want = 'j', 'v'
		}
		if !l.outside(c) {
			l.form = 't'
		}
	}
}

// inString reads a byte of a string, and reports whether JSON allows it.
func (l *layer) inString(c byte) bool {
	switch {
	case l.esc != "":
		l.esc += string(rune(c))
		if len(l.esc) == 2 && c == 'u' {
			return true
		}
		if len(l.esc) == 2 {
			at := strings.IndexByte(`"\/bfnrt`, c)
			if at < 0 {
				return false
			}
			l.child.next("\"\\/\b\f\n\r\t"[at])
			l.esc = ""
			return true
		}
		if hexDigits(l.esc[2:]) != len(l.esc)-2 {
			return false
		}
		if len(l.esc) == 6 {
			r, _ := strconv.ParseUint(l.esc[2:], 16, 16)
			// Only ASCII matters to a layer.
			l.child.next(byte(min(r, utf8.RuneSelf)))
			l.esc = ""
		}
	case c == '\\':
		l.esc = `\`
	case c == '"':
		l.child, l.want = nil, ','
		if l.key {
			l.want = ':'
		}
	case c < ' ':
		return false
	default:
		l.child.next(c)
	}
	return true
}

// outside reads a byte outside strings, and reports whether JSON allows it.
func (l *layer) outside(c byte) bool {
	value := l.want == 'v' || l.want == 'V'
	top := byte(0)
	if len(l.stack) > 0 {
		top = l.stack[len(l.stack)-1]
	}
	if l.word != "" {
		if number := l.word == "0"; number && strings.IndexByte("0123456789+-.eE", c) >= 0 {
			return true
		} else if !number && c >= 'a' && c <= 'z' {
			l.word += string(rune(c))
			return strings.HasPrefix("true", l.word) || strings.HasPrefix("false", l.word) || strings.HasPrefix("null", l.word)
		} else if !number && l.word != "true" && l.word != "false" && l.word != "null" {
			return false
		}
		l.word, l.want, value = "", ',', false
	}
	switch {
	case strings.IndexByte(" \t\r\n", c) >= 0:
	case c == '"' && (value || l.want == 'k' || l.want == 'K'):
		l.child, l.key = &layer{depth: l.depth + 1}, !value
	case (c == '{' || c == '[') && value:
		l.stack, l.want = append(l.stack, c), 'V'
		if c == '{' {
			l.want = 'K'
		}
	case c == '}' && top == '{' && (l.want == 'K' || l.want == ','), c == ']' && top == '[' && (l.want == 'V' || l.want == ','):
		l.stack, l.want = l.stack[:len(l.stack)-1], ','
	case c == ',' && l.want == ',' && top != 0:
		l.want = 'v'
		if top == '{' {
			l.want = 'k'
		}
	case c == ':' && l.want == ':':
		l.want = 'v'
	case value && (c == '-' || digit(c)):
		l.word = "0"
	case value && (c == 't' || c == 'f' || c == 'n'):
		l.word = string(rune(c))
	default:
		return false
	}
	return true
}

// maxEscaped is how many levels of escapes a known value is found with.
const maxEscaped = 3

// place returns value as it has to be written next, so that it reads as value and
// is found again. In arguments it has at least one level of escapes. It
// returns false where there is no such way.
func (l *layer) place(value string, least int) (string, bool) {
	if !utf8.ValidString(value) {
		return "", false
	}
	at := l
	for at.child != nil && at.esc == "" {
		at = at.child
	}
	levels := max(least, at.depth)
	out := value
	for range levels - at.depth {
		out = escapeJSON(out)
	}
	if at.form != 't' && !(at.child == nil && at.word == "" && (at.want == 'v' || at.want == 'V') && digitsOf(value) == value && len(value) >= minNumber) {
		// Such as after a backslash or outside quotes: fine only if the text
		// isn't JSON then.
		try := *at
		try.stack = append([]byte(nil), at.stack...)
		if try.child != nil {
			try.child = &layer{depth: at.depth + 1}
		}
		try.feed(out)
		if try.form != 't' {
			return "", false
		}
	}
	for range at.depth {
		out = escapeJSON(out)
	}
	return out, levels <= maxEscaped || escapeJSON(value) == value
}
