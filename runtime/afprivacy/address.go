package afprivacy

import (
	"regexp"
	"strings"
	"unicode"
)

// addressScan follows the text of an answer to know where a value must not
// go: into an address that a client may load by itself, which would send the
// value to whoever wrote the address. It doesn't try to tell which markup
// loads something, as a browser would. It knows a few plain forms that don't,
// and says no to the rest:
//
//   - a web address, up to the next space, however its slashes are written, and in JSON a whole string that
//     starts with one, as a client may load a field that holds an address
//   - a Markdown image, from ![ to the end of its paragraph: what comes later
//     in the paragraph can still decide whether it is one, as the end of a code
//     span or of a title does
//   - a link reference, to the end of its paragraph if an image came before,
//     else of its line, and a label in [...] after one, which could choose it
//   - the address of a Markdown link in <...>
//   - everything after an HTML tag, unless it is one of plainTags without
//     attributes: what follows depends on how a client reads the tag
//
// A value left out reads "private".
//
// A value could also choose which of the answer's own addresses is loaded, as
// in ![Phone_482193_area] with an address for each area code, or a style sheet
// could. So after the first value nothing starts that a client may load by
// itself: no Markdown image, no tag but plainTags and no link reference, as a
// client may load a preview of a link. A space breaks them: see breaks and
// startsTag.
type addressScan struct {
	last    uint64 // the last 8 bytes, in lower case
	entity  string // the character reference so far, from its "&"
	address bool   // in a web address
	image   bool   // in the paragraph of a Markdown image
	ref     refState
	refs    bool // a link reference came
	text    bool // the line has more than the marks of a list or quote
	defines bool // a line of the paragraph starts with "[", as references do
	bracket bool // after "[", where a label may name a reference
	link    linkState
	escaped bool // after a backslash in link
	depth   int  // of the parentheses in link
	str     bool // in a JSON string
	bang    int  // a JSON string ended in "!": how many come that may go on, a name and a text
	label   int  // the same for "]"
	html    htmlScan
	blank   bool   // only space since the last line's end
	cr      bool   // the last byte was "\r"
	images  bool   // a Markdown image came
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
func (s *addressScan) unclear() {
	s.over, s.html.state, s.valued, s.images = true, htmlOver, true, true
}

type refState byte

const (
	noRef  refState = iota
	refURL          // after "]:", where an address may come
	refIn           // in the address, or after it
)

type linkState byte

const (
	noLink   linkState = iota
	linkOpen           // after "](", where an address may come
	inLink             // in the address, up to a space or the last ")"
	inAngle            // in an address in <...>, which can have spaces
)

// destination follows the address of a Markdown link.
func (s *addressScan) destination(c byte, edge bool) {
	switch {
	case edge:
		s.link, s.bracket = noLink, false
	case s.link == inAngle:
		if c == '>' && !s.escaped || c == '\n' {
			s.link = noLink
		}
	case s.link == noLink && s.last&0xffff == ']'<<8|'(':
		s.link, s.depth = linkOpen, 1
	case s.link == linkOpen && c == '<':
		s.link = inAngle
	case s.link == linkOpen && c == '\v':
		// CommonMark takes it for space.
	case s.link == inLink && space(c):
		s.link = noLink
	case s.link != noLink && !space(c):
		s.link = inLink
		switch {
		case s.escaped:
		case c == '(':
			s.depth++
		case c == ')':
			if s.depth--; s.depth == 0 {
				s.link = noLink
			}
		}
	}
	escaped := s.escaped
	s.escaped = c == '\\' && !escaped
	if c == '[' {
		s.bracket, s.defines = true, s.defines || !s.text
	} else if c == ']' && !escaped {
		s.bracket = false
	}
}

func (s *addressScan) feed(text string) {
	for i := range len(text) {
		c := text[i]
		if c >= 'A' && c <= 'Z' {
			c |= 0x20
		}
		// "\r\n" and "\r" end a line as "\n" does.
		if c != '\n' || !s.cr {
			if s.cr = c == '\r'; s.cr {
				c = '\n'
			}
			s.next(c)
		} else {
			s.cr = false
		}
	}
}

// breaks reports whether a space must come before c, to keep an image or a
// link reference from starting there.
func (s *addressScan) breaks(c byte) bool {
	last := byte(s.last)
	return s.valued && (c == '[' && (last == '!' || s.bang > 0 && s.str && last == stringEdge) || c == ':' && (last == ']' && (s.images || s.defines) || s.label > 0 && s.str && last == stringEdge))
}

func space(c byte) bool { return c == ' ' || c == '\n' || c == '\t' || c == '\f' }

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

	edge := s.json && c == stringEdge
	if edge {
		s.whole, s.begun = false, ""
		// A client may show the next string right after this one.
		s.str = !s.str
		if last := byte(s.last >> 8); !s.str {
			s.bang, s.label = max(s.bang-1, 0), max(s.label-1, 0)
			switch last {
			case '!':
				s.bang = 2
			case ']':
				s.label = 2
			}
		}
		if s.html.state == htmlOpen {
			s.html.state = htmlOver
		}
	} else if s.json {
		s.begin(c)
	}
	reference := s.reference(c)
	switch {
	case edge || space(c), c == '<' && s.link != inLink:
		// Only in a Markdown link does an address go on after "<".
		s.address = false
	case reference, slash(c) && slash(byte(s.last>>8)), four == 'h'<<24|'t'<<16|'t'<<8|'p', four == 'w'<<24|'w'<<16|'w'<<8|'.', two == '&'<<8|'#':
		s.address = true
	}

	s.destination(c, edge)

	paragraph := false // the paragraph ends here
	if c == '\n' {
		paragraph, s.blank = s.blank, true
	} else if c != ' ' && c != '\t' && !edge {
		s.blank = false
	}
	if two == '!'<<8|'[' || s.bang > 0 && s.str && two == stringEdge<<8|'[' {
		s.image, s.images = true, true
		if s.ref != noRef {
			s.ref = refIn
		}
	} else if paragraph {
		s.image = false
	}
	if paragraph || edge {
		s.defines, s.bracket = false, false
	}
	s.text = c != '\n' && !edge && (s.text || !strings.ContainsRune(" \t>-*+.)0123456789", rune(c)))

	switch {
	case two == ']'<<8|':', s.label > 0 && s.str && two == stringEdge<<8|':':
		s.ref, s.refs = refURL, true
	case s.ref == refURL && paragraph, s.ref == refIn && (paragraph || c == '\n' && !s.images):
		s.ref = noRef
	case s.ref == refURL && !space(c) && !edge:
		s.ref = refIn
	}

	if edge {
		// No tag has a name that ends here.
		c = ' '
	}
	s.html.next(c)
}

func (s *addressScan) inside() bool {
	return s.address || s.whole || s.image || s.ref != noRef || s.link == inAngle || s.bracket && s.refs || s.html.inside()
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
		case plainTags[h.name] && len(h.name) > 1:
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
