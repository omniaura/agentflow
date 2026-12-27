package afprivacy

import "strings"

// addressScan follows the text of an answer to know where a value must not
// go: into an address that a client may load by itself, which would send the
// value to whoever wrote the address. It doesn't try to tell which markup
// loads something, as a browser would. It knows a few plain forms that don't,
// and says no to the rest:
//
//   - a web address, up to the next space
//   - a Markdown image, its text included, from ![ to the end of its paragraph
//     unless it has the plain form ![text](address), and the line of a link
//     reference
//   - everything after an HTML tag, unless it is one of plainTags without
//     attributes: what follows depends on how a client reads the tag
//
// A value left out reads "private".
//
// A value could also choose which of the answer's own addresses is loaded, as
// in ![Phone_482193_area] with an address for each area code. So after the
// first value no Markdown image starts and, if one came before, no link
// reference: see breaks.
type addressScan struct {
	last    uint64 // the last 8 bytes, in lower case
	address bool   // in a web address
	image   imageState
	ref     refState
	html    htmlScan
	blank   bool // only space since the last line's end
	cr      bool // the last byte was "\r"
	images  bool // a Markdown image came
	valued  bool // a value came, or a block's result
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
	refIn           // in the address, or after it on its line
)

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
	return s.valued && (c == '[' && last == '!' || c == ':' && last == ']' && s.images)
}

func space(c byte) bool { return c == ' ' || c == '\n' || c == '\t' || c == '\f' }

func (s *addressScan) next(c byte) {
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
			s.image, s.images = imageText, true
		}
	case imageText:
		switch {
		case c == ']':
			s.image = imageMid
		case strings.IndexByte("[`<\\&\n", c) >= 0:
			s.image = imageOdd
		}
	case imageMid:
		switch c {
		case '(':
			s.image = imageURL
		case '[':
			s.image = imageOdd
		default:
			s.image = noImage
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
	case s.ref == refURL && paragraph, s.ref == refIn && c == '\n':
		s.ref = noRef
	case s.ref == refURL && !space(c):
		s.ref = refIn
	}

	s.html.next(c, paragraph)
}

func (s *addressScan) inside() bool {
	return s.address || s.image != noImage || s.ref != noRef || s.html.inside()
}

// htmlScan looks for HTML tags.
type htmlScan struct {
	state htmlState
	name  string
	// tags means that a tag came, so a blank line may not end the next one.
	tags bool
}

type htmlState byte

const (
	htmlText  htmlState = iota
	htmlOpen            // after "<"
	htmlName            // in a tag's name, or an address as in <a@b.c>
	htmlSpace           // after the name of a plain tag, as in <br />
	htmlMaybe           // after one letter: "a <b and c" is no tag if no ">" comes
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

func (h *htmlScan) next(c byte, paragraph bool) {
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
			if plainTags[strings.Trim(h.name, "/")] {
				h.state, h.tags = htmlText, true
			} else if autolink(h.name) {
				h.state = htmlText
			}
		case !space(c) && len(h.name) < 512:
			h.name += string(rune(c))
		case plainTags[h.name] && len(h.name) > 1:
			h.state = htmlSpace
		case len(h.name) == 1 && h.name != "p" && h.name != "/":
			h.state = htmlMaybe
		default:
			h.state = htmlOver
		}
	case htmlSpace:
		if c == '>' {
			h.state, h.tags = htmlText, true
		} else if c != '/' && !space(c) {
			h.state = htmlOver
		}
	case htmlMaybe:
		if c == '>' || c == '<' || h.tags {
			h.state = htmlOver
		} else if paragraph {
			h.state = htmlText
		}
	}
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

// autolink reports the inside of <...> that is an address and not a tag.
func autolink(s string) bool {
	if strings.ContainsAny(s, "<\"'`\\&") {
		return false
	}
	s = strings.TrimPrefix(s, "mailto:")
	return strings.HasPrefix(s, "https://") || strings.HasPrefix(s, "http://") || strings.Contains(s, "@") && !strings.ContainsAny(s, "/=")
}
