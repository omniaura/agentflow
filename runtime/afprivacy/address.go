package afprivacy

import "strings"

// addressScan follows the text of an answer to know where a value must not
// go: into an address that a client may load by itself, which would send the
// value to whoever wrote the address. It doesn't try to tell which marked-up
// text loads something. It knows the few plain forms that don't, and says no
// to the rest:
//
//   - a web address, up to the next space
//   - an HTML tag, except a plain mailto:, tel: or sms: link, and all of a
//     style or script element
//   - a Markdown image, from ![ to the end of its paragraph unless it has the
//     plain form ![text](address), and the address of a link reference
//
// A value left out reads "private".
type addressScan struct {
	last    uint64 // the last 8 bytes, in lower case
	address bool   // in a web address
	image   imageState
	ref     refState
	html    htmlScan
	blank   bool // only space since the last line's end
}

type imageState byte

const (
	noImage   imageState = iota
	imageText            // in the text of a plain image
	imageMid             // after its "]"
	imageURL             // in its address
	imageOdd             // in one of another form: until the paragraph ends
)

type refState byte

const (
	noRef  refState = iota
	refURL          // after "]:", where an address may come
	refIn           // in what looks like an address
)

func (s *addressScan) feed(text string) {
	for i := range len(text) {
		c := text[i]
		if c >= 'A' && c <= 'Z' {
			c |= 0x20
		}
		if c != '\r' {
			s.next(c)
		}
	}
}

func space(c byte) bool { return c == ' ' || c == '\n' || c == '\t' || c == '\f' }

func (s *addressScan) next(c byte) {
	before := byte(s.last)
	s.last = s.last<<8 | uint64(c)
	two, four := s.last&0xffff, s.last&0xffffffff

	switch {
	case space(c) || c == '<' || c == '>':
		s.address = false
	case four == 'h'<<24|'t'<<16|'t'<<8|'p', two == '/'<<8|'/', two == '&'<<8|'#':
		s.address = true
	}

	paragraph := false // the paragraph ends here
	if c == '\n' {
		paragraph, s.blank = s.blank, true
	} else if !space(c) {
		s.blank = false
	}
	if paragraph {
		s.image = noImage
	}
	switch s.image {
	case noImage:
		if two == '!'<<8|'[' {
			s.image = imageText
		}
	case imageText:
		switch {
		case c == ']':
			s.image = imageMid
		case strings.IndexByte("[`<\\&\n", c) >= 0:
			s.image = imageOdd
		}
	case imageMid:
		s.image = noImage
		if c == '(' {
			s.image = imageURL
		}
	case imageURL:
		switch {
		case c == ')':
			s.image = noImage
		case space(c) || strings.IndexByte("(<>\\\"'&", c) >= 0:
			s.image = imageOdd
		}
	}

	switch {
	case two == ']'<<8|':':
		s.ref = refURL
	case s.ref == refURL && (c == '/' || c == '&' || c == '\\' || c == '<' || four == 'h'<<24|'t'<<16|'t'<<8|'p'):
		s.ref = refIn
	case s.ref == refIn && c == '\n', s.ref == refURL && c == '\n' && before == '\n',
		s.ref == refURL && space(c) && !space(before) && before != ':':
		// The address, or another word in its place, is over.
		s.ref = noRef
	}

	s.html.next(c, paragraph)
}

func (s *addressScan) inside() bool {
	return s.address || s.image == imageURL || s.image == imageOdd || s.ref == refIn || s.html.inside()
}

// htmlScan follows the HTML tokenizer's states for tags and attributes.
type htmlScan struct {
	state htmlState
	// tag and attr are the names being read, and value the start of the
	// attribute's value. raw is the element whose text is not markup.
	tag, attr, value string
	raw              string
}

type htmlState byte

const (
	htmlText   htmlState = iota
	htmlOpen             // after "<"
	htmlTag              // in a tag's name
	htmlSpace            // before an attribute
	htmlAttr             // in an attribute's name
	htmlAfter            // after its name
	htmlEquals           // after its "="
	htmlDouble           // in a value in "
	htmlSingle           // in a value in '
	htmlBare             // in a value without quotes
)

// keep bounds the names and values kept: longer ones are of no interest.
func keep(s string, c byte) string {
	if len(s) < 256 {
		return s + string(rune(c))
	}
	return s
}

func (h *htmlScan) next(c byte, paragraph bool) {
	if paragraph && h.raw == "" && h.state != htmlDouble && h.state != htmlSingle {
		// "a < b", or a tag that never closed.
		h.state = htmlText
	}
	switch h.state {
	case htmlText:
		if c == '<' {
			h.state = htmlOpen
		}
	case htmlOpen:
		switch {
		case c >= 'a' && c <= 'z':
			h.state, h.tag = htmlTag, string(rune(c))
		case c == '/':
			h.state, h.tag = htmlTag, "/"
		case c != '<':
			h.state = htmlText
		}
	case htmlTag:
		switch {
		case c == '>':
			h.close()
		case space(c), c == '/' && h.tag != "/":
			h.state = htmlSpace
		default:
			h.tag = keep(h.tag, c)
		}
	case htmlSpace, htmlAfter:
		switch {
		case c == '>':
			h.close()
		case space(c):
		case c == '/':
			h.state = htmlSpace
		case c == '=' && h.state == htmlAfter:
			h.state, h.value = htmlEquals, ""
		default:
			h.state, h.attr = htmlAttr, string(rune(c))
		}
	case htmlAttr:
		switch {
		case c == '>':
			h.close()
		case space(c):
			h.state = htmlAfter
		case c == '/':
			h.state = htmlSpace
		case c == '=':
			h.state, h.value = htmlEquals, ""
		default:
			h.attr = keep(h.attr, c)
		}
	case htmlEquals:
		switch {
		case c == '>':
			h.close()
		case space(c):
		case c == '"':
			h.state = htmlDouble
		case c == '\'':
			h.state = htmlSingle
		default:
			h.state, h.value = htmlBare, string(rune(c))
		}
	case htmlDouble, htmlSingle:
		if c == '"' && h.state == htmlDouble || c == '\'' && h.state == htmlSingle {
			h.state = htmlSpace
		} else {
			h.value = keep(h.value, c)
		}
	case htmlBare:
		switch {
		case c == '>':
			h.close()
		case space(c):
			h.state = htmlSpace
		default:
			h.value = keep(h.value, c)
		}
	}
}

func (h *htmlScan) close() {
	h.state = htmlText
	switch {
	case h.raw != "":
		if h.tag == "/"+h.raw {
			h.raw = ""
		}
	case h.tag == "style" || h.tag == "script":
		h.raw = h.tag
	}
}

func (h *htmlScan) inside() bool {
	if h.raw != "" {
		return true
	}
	switch h.state {
	case htmlText, htmlOpen:
		return false
	case htmlTag:
		// <mailto:...> is a link too.
		return !contact(h.tag)
	case htmlDouble, htmlSingle, htmlBare:
		return h.tag != "a" || h.attr != "href" || !contact(h.value)
	}
	return true
}

// contact reports the start of a link that opens a mail, a call or a text.
// Only that: more markup in it would mean that a client reads it otherwise.
func contact(link string) bool {
	for _, scheme := range []string{"mailto:", "tel:", "sms:"} {
		if rest, ok := strings.CutPrefix(link, scheme); ok {
			return !strings.ContainsAny(rest, "<>\"'`/\\&") && !strings.ContainsFunc(rest, func(r rune) bool { return r <= ' ' })
		}
	}
	return false
}
