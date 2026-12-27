package afprivacy

import (
	"cmp"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// A model can't order or compare values it can't read. It writes a block, and
// the user sees the result:
//
//	[[sort last 3]]        the lines up to [[end]], ordered by the first
//	- Person_482193        placeholder in each, and at most 3 of them
//	- Person_110394
//	[[end]]
//	[[same CODE CODE]]                "the same" or "different"
//	[[count gmail.com: CODE CODE]]    how many contain the text
//
// The result is never sent to the model.
var (
	blockHead = regexp.MustCompile(`^\[\[(sort|same|count)(?: ([^\[\]\n]*))?\]\]`)
	placed    = regexp.MustCompile(`(?i)([a-z]{2,12})\\{0,2}_(\d{6})`)
	codeRun   = regexp.MustCompile(`(?i)[a-z]{2,12}\\{0,2}_\d{6}(?:_[a-z]+\d?)*`)
	numbered  = regexp.MustCompile(`^(\s*)\d+([.)] )`)
)

const (
	blockEnd = "[[end]]"
	// maxBlock and maxHead bound how much text waits for its end.
	maxBlock = 64 << 10
	maxHead  = 4 << 10
)

var blockStarts = []string{"[[sort", "[[same", "[[count", blockEnd}

// blocks runs ahead of a restorer. push returns the text that is ready, with
// the blocks in it worked out but their placeholders still in place.
type blocks struct {
	s    *Session
	held string
	// newline is how the text writes a line's end: escaped, in JSON.
	newline string
}

func (b *blocks) push(text string, final bool) string {
	b.held += text
	var out strings.Builder
	for {
		i := strings.IndexByte(b.held, '[')
		if i < 0 {
			out.WriteString(b.held)
			b.held = ""
			return out.String()
		}
		out.WriteString(b.held[:i])
		b.held = b.held[i:]
		n, result, wait := b.s.block(b.held, b.newline, final)
		if wait {
			return out.String()
		}
		out.WriteString(result)
		b.held = b.held[n:]
	}
}

// block works out the block at the start of text, which starts with "[". It
// returns how much of text it read and what to put there, or that it needs
// more text.
func (s *Session) block(text, newline string, final bool) (int, string, bool) {
	start := ""
	for _, b := range blockStarts {
		if strings.HasPrefix(text, b) {
			start = b
		} else if !final && strings.HasPrefix(b, text) {
			return 0, "", true
		}
	}
	switch start {
	case "":
		return 1, "[", false
	case blockEnd:
		// An end without a start.
		return len(blockEnd), "", false
	}
	m := blockHead.FindStringSubmatch(text)
	if m == nil {
		if rest := text[len(start):]; !final && len(text) < maxHead && (!strings.ContainsAny(rest, "[]\n") || strings.IndexByte(rest, ']') == len(rest)-1) {
			return 0, "", true
		}
		return 1, "[", false
	}
	switch m[1] {
	case "same":
		return len(m[0]), s.same(m[2]), false
	case "count":
		return len(m[0]), s.count(m[2]), false
	}
	// A model may write the head twice: the last one counts.
	for next := blockHead.FindStringSubmatch(text[len(m[0]):]); next != nil && next[1] == "sort"; next = blockHead.FindStringSubmatch(text[len(m[0]):]) {
		m[0], m[2] = text[:len(m[0])+len(next[0])], next[2]
	}
	end := strings.Index(text, blockEnd)
	if end < 0 {
		if !final && len(text) < maxBlock {
			return 0, "", true
		}
		// No end came: the lines go on to the first empty one.
		rest := strings.TrimPrefix(text[len(m[0]):], newline)
		body, after, more := strings.Cut(rest, newline+newline)
		if more {
			after = newline + newline + after
		}
		return len(text) - len(after), s.sorted(m[2], body, newline), false
	}
	return end + len(blockEnd), s.sorted(m[2], text[len(m[0]):end], newline), false
}

// codes returns the known values of the placeholders in text.
func (s *Session) codes(text string) []entry {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []entry
	for _, m := range placed.FindAllStringSubmatch(text, -1) {
		if e, ok := s.byToken[strings.ToLower(m[1]+"_"+m[2])]; ok {
			out = append(out, e)
		}
	}
	return out
}

func (s *Session) same(args string) string {
	es := s.codes(args)
	if len(es) < 2 {
		return "unknown"
	}
	norm := func(e entry) string {
		if d := usPhone(e); d != "" {
			return d
		}
		if e.kind == Phone || e.kind == Card || e.kind == SSN {
			return digitsOf(e.value)
		}
		return strings.ToLower(strings.Join(strings.Fields(e.value), " "))
	}
	for _, e := range es[1:] {
		if norm(e) != norm(es[0]) {
			return "different"
		}
	}
	return "the same"
}

func (s *Session) count(args string) string {
	want, list, ok := strings.Cut(args, ":")
	want = strings.ToLower(strings.Trim(want, " \"'`"))
	if !ok || want == "" {
		return "unknown"
	}
	// A placeholder as the text means its value.
	if es := s.codes(want); len(es) == 1 {
		want = strings.ToLower(es[0].value)
	}
	n := 0
	for _, e := range s.codes(list) {
		if strings.Contains(strings.ToLower(e.value), want) {
			n++
		}
	}
	return strconv.Itoa(n)
}

// sorted orders lines by their first placeholder. Lines without one, such as
// a table's head, stay in front.
func (s *Session) sorted(args, body, newline string) string {
	by, limit, desc := "text", 0, false
	for _, a := range strings.Fields(strings.ToLower(args)) {
		if n, err := strconv.Atoi(a); err == nil && n > 0 {
			limit = n
		} else if a == "desc" || a == "reverse" {
			desc = true
		} else {
			by = a
		}
	}
	type line struct{ text, key string }
	var out []string
	var lines []line
	renumber := true
	for strings.HasPrefix(body, newline) {
		body = body[len(newline):]
	}
	for strings.HasSuffix(body, newline) {
		body = body[:len(body)-len(newline)]
	}
	all := strings.Split(body, newline)
	if codes := codeRun.FindAllString(body, -1); len(all) == 1 && len(codes) > 1 {
		// Codes in a row instead of on lines of their own.
		all = codes
	}
	for _, l := range all {
		es := s.codes(l)
		if len(es) == 0 {
			if strings.TrimSpace(l) != "" {
				out = append(out, l)
			}
			continue
		}
		renumber = renumber && numbered.MatchString(l)
		lines = append(lines, line{l, sortKey(es[0], by)})
	}
	slices.SortStableFunc(lines, func(a, b line) int {
		if desc {
			a, b = b, a
		}
		return cmp.Compare(a.key, b.key)
	})
	if limit > 0 && limit < len(lines) {
		lines = lines[:limit]
	}
	for i, l := range lines {
		if renumber {
			l.text = numbered.ReplaceAllString(l.text, "${1}"+strconv.Itoa(i+1)+"${2}")
		}
		out = append(out, l.text)
	}
	return strings.Join(out, newline)
}

func sortKey(e entry, by string) string {
	v := e.value
	switch by {
	case "last", "first", "domain":
		if p := e.part("_" + by); p != "" {
			v = p + " " + e.value
		}
	case "digits", "number":
		v = digitsOf(e.value)
	}
	return strings.ToLower(v)
}
