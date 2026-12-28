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
//	[[count gmail.com: CODE CODE]]    how many have that domain, name or area code
//
// The result is never sent to the model in the same turn. So that an answer
// can't be used to work out a value in later ones, blocks don't read secrets
// or numbers of cards and accounts, count only whole parts of a value, and
// work only maxBlocks times in an answer. They don't work in tool arguments,
// which a tool may repeat, or in an address.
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
	// maxBlocks bounds the blocks of an answer.
	maxBlocks = 8
)

var blockStarts = []string{"[[sort", "[[same", "[[count", blockEnd}

// blocks runs ahead of a restorer. push writes the text that is ready, with
// the blocks in it worked out but their placeholders still in place: raw is
// what the model wrote, and result means that s depends on values.
type blocks struct {
	s    *Session
	held string
	// args means a tool's arguments, where blocks are refused.
	args bool
	// refuse reports whether a block can't work after the text written so far.
	refuse func() bool
	// refs reports whether a label in [...] can name an address by now.
	refs func() bool
	// apart reports whether a space or nothing comes before the block.
	apart func() bool
	// done counts the blocks worked out.
	done int
	// noEnd is how much of held is known to hold no block's end.
	noEnd int
	// waiting means that held is a sort block without its end.
	waiting bool
}

func (b *blocks) push(text string, final bool, write func(raw, s string, result bool)) {
	if b.waiting && !final && len(b.held)+len(text) < maxBlock && !strings.Contains(b.held[max(0, len(b.held)-len(blockEnd)):]+text, blockEnd) {
		// Still waiting for the end of a sort block.
		b.held += text
		b.noEnd = len(b.held)
		return
	}
	b.waiting = false
	b.held += text
	for {
		i := strings.IndexByte(b.held, '[')
		if i < 0 {
			write(b.held, b.held, false)
			b.held, b.noEnd = "", 0
			return
		}
		write(b.held[:i], b.held[:i], false)
		b.held, b.noEnd = b.held[i:], max(0, b.noEnd-i)
		n, result, wait := b.block(b.held, final)
		if wait {
			return
		}
		write(b.held[:n], result, n > 1 && result != "")
		b.held, b.noEnd = b.held[n:], max(0, b.noEnd-n)
	}
}

// block works out the block at the start of text, which starts with "[". It
// returns how much of text it read and what to put there, or that it needs
// more text.
func (b *blocks) block(text string, final bool) (int, string, bool) {
	start := ""
	for _, w := range blockStarts {
		if strings.HasPrefix(text, w) {
			start = w
		} else if !final && strings.HasPrefix(w, text) {
			return 0, "", true
		}
	}
	switch {
	case start == "":
		return 1, "[", false
	case b.args:
		return len(start), withheldPrefix + "block]", false
	case start == blockEnd:
		// An end without a start.
		return len(blockEnd), "", false
	}
	m := blockHead.FindStringSubmatch(text[:min(len(text), maxHead)])
	if m == nil {
		if rest := text[len(start):]; !final && len(text) < maxHead && (!strings.ContainsAny(rest, "[]\n") || strings.IndexByte(rest, ']') == len(rest)-1) {
			return 0, "", true
		}
		return 1, "[", false
	}
	refused := b.done >= maxBlocks || b.refuse()
	switch {
	case m[1] != "sort" && refused:
		return len(m[0]), "unknown", false
	case m[1] == "same":
		b.done++
		return len(m[0]), b.s.same(m[2]), false
	case m[1] == "count":
		b.done++
		return len(m[0]), b.s.count(m[2]), false
	}
	// A model may write the head twice: the last one counts.
	for next := blockHead.FindStringSubmatch(text[len(m[0]):min(len(text), len(m[0])+maxHead)]); next != nil && next[1] == "sort" && len(m[0]) < maxHead; {
		m[0], m[2] = text[:len(m[0])+len(next[0])], next[2]
		next = blockHead.FindStringSubmatch(text[len(m[0]):min(len(text), len(m[0])+maxHead)])
	}
	limit := min(len(text), maxBlock)
	body := text[len(m[0]):limit]
	end := -1
	if from := max(len(m[0]), b.noEnd-len(blockEnd)); from < limit {
		if end = strings.Index(text[from:limit], blockEnd); end >= 0 {
			end += from - len(m[0])
		}
	}
	read := len(m[0]) + end + len(blockEnd)
	if end < 0 {
		b.noEnd = max(b.noEnd, limit)
		if !final && len(text) < maxBlock {
			b.waiting = true
			return 0, "", true
		}
		// No end came: the lines go on to the first empty one.
		lead := len(body) - len(strings.TrimLeft(body, "\n"))
		end = len(body)
		if i := strings.Index(body[lead:], "\n\n"); i >= 0 {
			end = lead + i
		}
		read = len(m[0]) + end
	}
	// What stands around the lines must not become a part of one of them.
	if !final && read == len(text) {
		return 0, "", true
	}
	gap := ""
	if read < len(text) && !space(text[read]) {
		gap = "\n"
	}
	if refused || !b.apart() || b.refs() || partOfLink.MatchString(checkbox.ReplaceAllString(body[:end], "$1")) {
		// Which address comes first could tell something about the values.
		// The lines as the model wrote them, in its order.
		return read, strings.Trim(body[:end], "\n") + gap, false
	}
	b.done++
	return read, b.s.sorted(m[2], body[:end]) + gap, false
}

// partOfLink finds what a client may make a link of, or a part of one, and
// checkbox a list's boxes, which are none.
var (
	partOfLink = regexp.MustCompile(`(?i)[\[\]<>]|https?:|[a-z]:[/\\\\]|www\.|[/\\\\]{2}|&[a-z#]`)
	checkbox   = regexp.MustCompile(`(?m)^(\s*(?:[-*+]|\d+[.)]) )\[[ xX]\] `)
)

// comparable reports the kinds that blocks may read.
func (e entry) comparable() bool {
	return e.kind != Secret && e.kind != SSN && e.kind != Card && e.kind != Account && e.kind != IBAN && e.kind != literal
}

// codes returns the known values of the placeholders in text.
func (s *Session) codes(text string) []entry {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []entry
	for _, m := range placed.FindAllStringSubmatch(text, -1) {
		if e, ok := s.byToken[strings.ToLower(m[1]+"_"+m[2])]; ok && e.comparable() {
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
		if e.kind == Phone {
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
	want = strings.ToLower(strings.Trim(want, " @\"'`"))
	if !ok || want == "" {
		return "unknown"
	}
	// A placeholder as the text means its value.
	if es := s.codes(want); len(es) == 1 {
		want = strings.ToLower(es[0].value)
	}
	n := 0
	for _, e := range s.codes(list) {
		for _, v := range []string{e.value, e.part("_first"), e.part("_last"), e.part("_domain"), e.part("_area")} {
			if strings.ToLower(v) == want {
				n++
				break
			}
		}
	}
	return strconv.Itoa(n)
}

// sorted orders lines by their first placeholder. Lines without one, such as
// a table's head, stay in front.
func (s *Session) sorted(args, body string) string {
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
	body = strings.Trim(body, "\n")
	all := strings.Split(body, "\n")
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
	return strings.Join(out, "\n")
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
