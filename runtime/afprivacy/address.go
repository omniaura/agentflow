package afprivacy

import (
	"regexp"
	"strings"
	"unicode"
)

// addressScan follows the text of an answer to know where a value must not
// go: into an address, which would send the value to whoever wrote the address
// when a client loads it. It doesn't read links as a client does, as clients
// differ. It knows the plain form of a link, and leaves values out near
// anything else:
//
//   - in a web address, up to the next space, however its slashes are written
//   - in the address of a Markdown link, except right after mailto: or tel:
//   - after "](" with any other character than a plain address has, after "!["
//     and after "]:", up to the next empty line
//   - in [...] after a "]:", which could name an address
//   - after an HTML tag, unless it is one of plainTags without attributes
//   - in a JSON string that starts with an address
//
// A value left out reads "private".
//
// A value could also choose which of the answer's own addresses is loaded, as
// in ![Phone_482193_area] with an address for each area code. So after the
// first value nothing starts that names an address elsewhere or loads by
// itself: no Markdown image, no tag but plainTags and no link reference. A
// space breaks them: see breaks and startsTag.
//
// The strings of a JSON answer are followed one by one, and a word such as
// a.test/x is not an address here: see Destination for what that asks of the
// app.
type addressScan struct {
	last    uint64 // the last 8 bytes, in lower case
	entity  string // the character reference so far, from its "&"
	address bool   // in a web address
	rest    bool   // up to the paragraph's end, whatever comes
	link    bool   // in the address of a plain Markdown link
	scheme  string // the start of that address
	bracket bool   // after "[", where a label may name a reference
	slashed bool   // a backslash came in it, so a "]" may not end it
	refs    bool   // a link reference came
	text    bool   // the line has more than the marks of a list or quote
	defines bool   // a line of the paragraph starts with "[", as references do
	html    htmlScan
	blank   bool   // only space since the last line's end
	valued  bool   // a value came, or a block's result
	over    bool   // the text can't be followed any more: see unclear
	json    bool   // the text is decoded JSON, with stringEdge at its quotes
	whole   bool   // in a JSON string that starts with an address
	begun   string // the start of the JSON string, as browsers read an address
}

// loadable starts an address that a browser may load from another host. A
// browser takes a backslash for a slash.
var loadable = regexp.MustCompile(`^(?:https?:|wss?:|ftp:|file:|data:|blob:|javascript:|www\.|[/\\\\]{2})`)

// begin adds c to the start of a JSON string. Browsers skip controls and space
// before an address, and tabs and line ends anywhere in it.
func (s *addressScan) begin(c byte) {
	if s.whole || len(s.begun) >= len("javascript:") || c == '\t' || c == '\n' || c == '\r' || c <= ' ' && s.begun == "" {
		return
	}
	s.begun += string(rune(c))
	s.whole = loadable.MatchString(s.begun)
}

// stringEdge stands for a quote around a JSON string in its decoded text.
const stringEdge = '\x00'

// unclear is for text that can't be followed: no value comes after it, and
// nothing starts that loads by itself.
func (s *addressScan) unclear() { s.over, s.valued, s.html.state = true, true, htmlOver }

// plainAddress reports a character that no parser gives a meaning of its own
// in a link's address.
func plainAddress(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || strings.IndexByte("-._~:/?#@!$&'*+,;=%", c) >= 0
}

func (s *addressScan) feed(text string) {
	for i := range len(text) {
		c := text[i]
		if c >= 'A' && c <= 'Z' {
			c |= 0x20
		}
		s.next(c)
	}
}

// breaks reports whether a space must come before c, to keep an image or a
// link reference from starting there.
func (s *addressScan) breaks(c byte) bool {
	last := byte(s.last)
	return s.valued && (c == '[' && last == '!' || c == ':' && last == ']' && s.defines)
}

func space(c byte) bool { return c == ' ' || c == '\n' || c == '\r' || c == '\t' || c == '\f' }

// slash reports what a browser may take for a slash. A backslash can also stand
// before one in Markdown.
func slash(c byte) bool { return c == '/' || c == '\\' }

// textReferences are the common character references that no address needs.
var textReferences = func() map[string]bool {
	m := map[string]bool{}
	for _, t := range strings.Fields("amp lt gt quot apos nbsp ndash mdash hellip lsquo rsquo ldquo rdquo laquo raquo bull middot copy reg trade deg times euro pound yen cent sect para larr rarr uarr darr harr check") {
		m["&"+t] = true
	}
	return m
}()

// reference reports the end of a character reference by name, as in &sol;, that
// could be a part of an address.
func (s *addressScan) reference(c byte) bool {
	name := s.entity
	switch {
	case c == '&':
		s.entity = "&"
	case name != "" && (c >= 'a' && c <= 'z' || c >= '0' && c <= '9') && len(name) < 40:
		s.entity += string(rune(c))
	default:
		s.entity = ""
		return c == ';' && len(name) > 1 && !textReferences[name]
	}
	return false
}

func (s *addressScan) next(c byte) {
	s.last = s.last<<8 | uint64(c)
	two, four := s.last&0xffff, s.last&0xffffffff
	reference := s.reference(c)
	switch {
	case s.json && c == stringEdge:
		// Each string is shown by itself.
		if !s.over {
			*s = addressScan{last: s.last, json: true}
		}
		return
	case s.json:
		s.begin(c)
	}

	switch {
	case c == ' ', c == '\n', c == '\t', c == '\f', c == '<':
		// "\r" ends a line for some parsers only, so nothing ends there.
		s.address = false
	case reference, slash(c) && slash(byte(s.last>>8)), four == 'h'<<24|'t'<<16|'t'<<8|'p', four == 'w'<<24|'w'<<16|'w'<<8|'.', two == '&'<<8|'#':
		s.address = true
	}

	switch {
	case c == '\n' && s.blank:
		// No link, label or reference goes on after an empty line.
		s.rest, s.link, s.bracket, s.slashed, s.defines = false, false, false, false, false
	case two == ']'<<8|'(':
		// It may be in the address of another link.
		s.rest = s.rest || s.link
		s.link, s.scheme = true, ""
	case s.link && c == ')':
		s.link = false
	case s.link && plainAddress(c):
		if len(s.scheme) < 16 {
			s.scheme += string(rune(c))
		}
	case s.link:
		s.link, s.rest = false, true
	}
	if c == '\n' {
		s.blank = true
	} else if c != ' ' && c != '\t' {
		s.blank = false
	}

	switch {
	case c == '[':
		s.bracket, s.defines = true, s.defines || !s.text
	case c == '\\':
		s.slashed = s.bracket
	case c == ']' && !s.slashed:
		s.bracket = false
	}
	s.text = c != '\n' && c != '\r' && (s.text || !strings.ContainsRune(" \t>-*+.)0123456789", rune(c)))
	switch two {
	case '!'<<8 | '[':
		s.rest = true
	case ']'<<8 | ':':
		s.rest, s.refs = true, true
	}
	s.html.next(c)
}

func (s *addressScan) inside() bool {
	mail := s.link && (s.scheme == "mailto:" || s.scheme == "tel:")
	return s.over || s.address || s.whole || s.rest || s.link && !mail || s.bracket && s.refs || s.html.inside()
}

// htmlScan looks for HTML tags.
type htmlScan struct {
	state htmlState
	name  string
}

type htmlState byte

const (
	htmlText  htmlState = iota
	htmlOpen            // after "<"
	htmlName            // in a tag's name, or an address as in <a@b.c>
	htmlSpace           // after the name of a plain tag, as in <br />
	htmlOver            // a tag came that isn't plain
)

// plainTags only format text, and without attributes they load nothing.
var plainTags = func() map[string]bool {
	m := map[string]bool{}
	for _, t := range strings.Fields("b i u s p em strong br hr ul ol li dl dt dd table thead tbody tr td th code pre kbd h1 h2 h3 h4 h5 h6 blockquote del ins sub sup small mark div span details summary") {
		m[t] = true
	}
	return m
}()

func (h *htmlScan) next(c byte) {
	switch h.state {
	case htmlText:
		if c == '<' {
			h.state = htmlOpen
		}
	case htmlOpen:
		switch {
		case c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '/':
			h.state, h.name = htmlName, string(rune(c))
		case c == '!' || c == '?':
			h.state = htmlOver
		case c != '<':
			h.state = htmlText
		}
	case htmlName:
		switch {
		case c == '>':
			h.state = htmlOver
			if plainTags[strings.Trim(h.name, "/")] || autolink(h.name) {
				h.state = htmlText
			}
		case !space(c) && len(h.name) < 512:
			h.name += string(rune(c))
		case plainTags[h.name]:
			h.state = htmlSpace
		default:
			h.state = htmlOver
		}
	case htmlSpace:
		if c == '>' {
			h.state = htmlText
		} else if c != '/' && !space(c) {
			h.state = htmlOver
		}
	}
}

// addressed reports whether an address in <...> may come now, or in <mailto:...>.
func (h *htmlScan) addressed() (open, mail bool) {
	return h.state == htmlOpen, h.state == htmlName && h.name == "mailto:"
}

func (h *htmlScan) inside() bool {
	switch h.state {
	case htmlText, htmlOpen:
		return false
	case htmlName:
		// A mail address may come in <mailto:...>.
		return h.name != "mailto:"
	}
	return true
}

// tagAttribute finds what makes an address do something where a client reads it
// as an HTML tag: <https://a/style=...> has the attribute style.
var tagAttribute = regexp.MustCompile(`(?i)/(?:on[a-z]*|style)=`)

// autolink reports the inside of <...> that is an address and not a tag.
func autolink(s string) bool {
	if onlyLink(s) {
		return true
	}
	s = strings.TrimPrefix(s, "mailto:")
	return strings.Contains(s, "@") && !strings.ContainsAny(s, "/=<\"'`\\&") && !strings.ContainsFunc(s, unicode.IsSpace)
}

// activeTags do something without attributes. Other tags need one to load
// anything.
var activeTags = func() map[string]bool {
	m := map[string]bool{}
	for _, t := range strings.Fields("style script svg math iframe object xmp plaintext noembed noframes noscript template textarea title") {
		m[t] = true
	}
	return m
}()

// maxTag is how much text may come before it is clear whether a tag starts.
const maxTag = 32

// onlyLink reports the inside of <http...> that is only a link, for a client that
// reads Markdown and for one that reads HTML.
func onlyLink(s string) bool {
	s = strings.ToLower(s)
	return (strings.HasPrefix(s, "http://") || strings.HasPrefix(s, "https://")) &&
		!strings.ContainsAny(s, "<\"'`\\\x00") && !strings.ContainsFunc(s, unicode.IsSpace) && !tagAttribute.MatchString(s)
}

// startsTag reports whether text, which starts with "<", starts a tag that can
// load something. That isn't clear yet if text ends too early.
func startsTag(text string) (tag, clear bool) {
	if len(text) < 2 {
		return false, false
	}
	if !letter(text[1]) {
		// A client may show the next JSON string right after this one.
		return text[1] == stringEdge, true
	}
	end := strings.IndexAny(text, " \n\t\f\r/>\x00")
	if end < 0 || end > maxTag {
		return true, len(text) > maxTag
	}
	name := strings.ToLower(text[1:end])
	if text[end] == '>' {
		return activeTags[name], true
	}
	if name == "http:" || name == "https:" {
		if to := strings.IndexByte(text, '>'); to >= 0 {
			return !onlyLink(text[1:to]), true
		}
		// A long one gets a space too, and is still a link then.
		return true, len(text) >= 2*maxTag || !onlyLink(strings.TrimRight(text[1:], "/")+"//")
	}
	rest := strings.TrimLeft(text[end:], " \n\t\f\r\x00")
	switch {
	case !plainTags[name] || len(text)-len(rest) > maxTag:
		return true, true
	case rest == "" || rest == "/":
		return true, false
	}
	return rest[0] != '>' && !strings.HasPrefix(rest, "/>"), true
}
