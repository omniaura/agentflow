package afcompact

import (
	"strings"
	"unicode/utf8"
)

// HeadTail keeps the head and tail of content within roughly limit bytes,
// with note(omitted) between them. One part in tailShare of the kept bytes
// goes to the tail. note's length may depend on omitted only through its
// digits; it is sized with len(content), an upper bound. Content that already
// fits is returned unchanged.
func HeadTail(content string, limit, tailShare int, note func(omitted int) string) string {
	if limit < 0 {
		limit = 0
	}
	if len(content) <= limit {
		return content
	}
	if note == nil {
		note = func(int) string { return "" }
	}
	tailShare = max(tailShare, 1)
	// Never keep more than there is, or the head and tail would overlap.
	keep := min(max(limit-len(note(len(content))), 0), len(content))
	tailN := keep / tailShare
	headN := keep - tailN
	head := content[:UTF8Prefix(content, headN)]
	tail := content[UTF8Suffix(content, tailN):]
	var b strings.Builder
	b.Grow(len(head) + len(tail) + 256)
	b.WriteString(head)
	b.WriteString(note(len(content) - len(head) - len(tail)))
	b.WriteString(tail)
	return b.String()
}

// UTF8Prefix is the largest index <= n that starts a rune, so s[:i] is valid.
func UTF8Prefix(s string, n int) int {
	if n <= 0 {
		return 0
	}
	if n >= len(s) {
		return len(s)
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return n
}

// UTF8Suffix is the smallest index >= len(s)-n that starts a rune, so s[i:]
// is valid and at most n bytes long.
func UTF8Suffix(s string, n int) int {
	if n <= 0 {
		return len(s)
	}
	if n >= len(s) {
		return 0
	}
	i := len(s) - n
	for i < len(s) && !utf8.RuneStart(s[i]) {
		i++
	}
	return i
}
