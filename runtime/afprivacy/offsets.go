package afprivacy

import "unicode/utf8"

// offsets maps positions in one text to the same place in another where
// some parts were replaced. Positions count characters, as providers do.
type offsets []shift

// shift is one replacement: characters [from, fromEnd) became [to, toEnd).
type shift struct{ from, fromEnd, to, toEnd int }

// add records same, unchanged text, and then from having become to.
func (o *offsets) add(same, from, to string) {
	f, t := 0, 0
	if n := len(*o); n > 0 {
		f, t = (*o)[n-1].fromEnd, (*o)[n-1].toEnd
	}
	n := utf8.RuneCountInString(same)
	f, t = f+n, t+n
	*o = append(*o, shift{f, f + utf8.RuneCountInString(from), t, t + utf8.RuneCountInString(to)})
}

// at maps pos. Inside a replaced part it is that part's start, or its end
// when pos ends a range.
func (o offsets) at(pos int, end bool) int {
	delta := 0
	for _, s := range o {
		switch {
		case pos <= s.from:
			return pos + delta
		case pos >= s.fromEnd:
			delta = s.toEnd - s.fromEnd
		case end:
			return s.toEnd
		default:
			return s.to
		}
	}
	return pos + delta
}
