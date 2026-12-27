package afprivacy

import (
	"context"
	"net/netip"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Span is one private value in a text: text[Start:End].
type Span struct {
	Start, End int
	Kind       Kind
	// Of is the full name that the span is the first or last word of, if it
	// is known to be that person's.
	Of string
}

// Detector finds private values. Detect runs before every request on text it
// hasn't seen, so it should be fast, and it must be safe for concurrent use.
// Its error stops the request: nothing is sent unread.
type Detector interface {
	Detect(ctx context.Context, text string) ([]Span, error)
}

// DetectorFunc adapts a function to a Detector.
type DetectorFunc func(ctx context.Context, text string) ([]Span, error)

func (f DetectorFunc) Detect(ctx context.Context, text string) ([]Span, error) { return f(ctx, text) }

// Rules finds values by their format: emails, phone numbers, payment cards,
// US social security numbers, IBANs, public IP addresses, street addresses,
// API keys, and what follows a label such as "password:" or "account number".
// With kinds, it finds only those. It doesn't find names or dates of birth.
func Rules(kinds ...Kind) Detector {
	return DetectorFunc(func(_ context.Context, text string) ([]Span, error) {
		spans := scan(text)
		if len(kinds) > 0 {
			spans = slices.DeleteFunc(spans, func(s Span) bool { return !slices.Contains(kinds, s.Kind) })
		}
		return spans, nil
	})
}

// Known finds exact values the host already has, such as an account number.
// Letter case is ignored for values of 5 bytes or more. Values shorter than 3
// bytes are left out: they would match far too much.
func Known(kind Kind, values ...string) Detector {
	// Short values must match exactly: "ABC" may be private and "abc" not.
	var exact, folded valueIndex
	for _, v := range values {
		switch v = strings.TrimSpace(v); {
		case len(v) >= 5:
			f, _ := foldText(v)
			folded.add(f, v, kind, false)
		case len(v) >= 3:
			exact.add(v, v, kind, false)
		}
	}
	return DetectorFunc(func(_ context.Context, text string) ([]Span, error) {
		var spans []Span
		find := func(x *valueIndex, text string, at []int) {
			for i := 0; i < len(text) && x.all != nil; i++ {
				if n, _ := x.at(text, i); n > 0 {
					start, end := i, i+n
					if at != nil {
						start, end = at[start], at[end]
					}
					spans = append(spans, Span{Start: start, End: end, Kind: kind})
					i += n - 1
				}
			}
		}
		find(&exact, text, nil)
		f, at := foldText(text)
		find(&folded, f, at)
		return spans, nil
	})
}

// KnownNames finds people the host knows, such as the user and their
// contacts, by full name and by each part of it. "Ana Ruiz" and "Ana" read as
// the same person, as Person_482193 and Person_482193_first, unless two
// people share the part. A part that is also a common word, such as "May", is
// found only within the full name. To hide such a word everywhere, use Known.
//
// Names may come from strangers, such as a contact's own profile, and a
// restored value can end up in code a tool runs. So words with anything but
// letters, digits, apostrophes, hyphens and periods are ignored.
func KnownNames(names ...string) Detector {
	var full, parts []string
	owners := map[string][]string{}
	for _, name := range names {
		words := slices.DeleteFunc(strings.Fields(name), func(w string) bool { return strings.ContainsFunc(w, notInName) })
		name = strings.Join(words, " ")
		if len(words) > 1 && !slices.Contains(full, name) {
			full = append(full, name)
			for _, w := range slices.Compact([]string{words[0], words[len(words)-1]}) {
				owners[w] = append(owners[w], name)
			}
		}
		for _, w := range words {
			if w = strings.Trim(w, ".-'’"); !plain(w) {
				parts = append(parts, w)
			}
		}
	}
	whole, part := Known(Person, full...), Known(Person, parts...)
	return DetectorFunc(func(ctx context.Context, text string) ([]Span, error) {
		spans, _ := part.Detect(ctx, text)
		for i, sp := range spans {
			if of := owners[text[sp.Start:sp.End]]; len(of) == 1 {
				spans[i].Of = of[0]
			}
		}
		found, _ := whole.Detect(ctx, text)
		return append(spans, found...), nil
	})
}

func notInName(r rune) bool {
	return !unicode.IsLetter(r) && !unicode.IsDigit(r) && !unicode.IsMark(r) && !strings.ContainsRune("'’-.", r)
}

// plain reports a part of a name that can't be hidden on its own.
func plain(word string) bool {
	return len(word) < 3 || commonWords[strings.ToLower(word)]
}

var commonWords = func() map[string]bool {
	m := map[string]bool{}
	for _, w := range strings.Fields(`will may mark grace hope rose art bill april june august summer autumn
		grant chase drew faith joy sky hunter dawn jack pat rich rob sue ray gene dean guy frank earnest
		miles page lane brook brooks field fields hill wood woods stone rivers banks bush green brown black
		white gray grey young king knight bishop cook baker butler carter mason miller potter smith taylor
		turner walker long short best moon day week early price sharp swift love heart star angel van von der
		den the and for del los las san mac ivy olive violet ruby pearl amber crystal jade iris lily
		daisy penny tiffany paris london austin dallas jordan israel chad kitty bob sunny max ace major
		earl duke prince basil sage reed cliff glen forest heath dale rusty dusty sandy misty stormy rain`) {
		m[w] = true
	}
	return m
}()

// fold lower-cases ASCII only, so offsets stay the same.
func fold(s string) string {
	for i := 0; i < len(s); i++ {
		if s[i] >= 'A' && s[i] <= 'Z' {
			b := []byte(s)
			for ; i < len(b); i++ {
				if b[i] >= 'A' && b[i] <= 'Z' {
					b[i] |= 0x20
				}
			}
			return string(b)
		}
	}
	return s
}

// foldRune returns one lower-case letter for all that differ only in case, as
// the three forms of the Greek sigma do.
func foldRune(r rune) rune {
	l := unicode.ToLower(r)
	if r < utf8.RuneSelf {
		return l
	}
	least := l
	for f := unicode.SimpleFold(l); f != l; f = unicode.SimpleFold(f) {
		if f < least && unicode.ToLower(f) == f {
			least = f
		}
	}
	return least
}

// foldText lower-cases s. at maps its offsets to those in s, or is nil if they are
// the same: a few letters, such as "\u0130", change their length.
func foldText(s string) (folded string, at []int) {
	i := 0
	for i < len(s) && s[i] < utf8.RuneSelf && (s[i] < 'A' || s[i] > 'Z') {
		i++
	}
	if i == len(s) {
		return s, nil
	}
	b := append(make([]byte, 0, len(s)+utf8.UTFMax), s[:i]...)
	for i < len(s) {
		r, n := rune(s[i]), 1
		if r >= utf8.RuneSelf {
			r, n = utf8.DecodeRuneInString(s[i:])
		}
		from := len(b)
		if l := foldRune(r); l != r {
			b = utf8.AppendRune(b, l)
		} else {
			b = append(b, s[i:i+n]...)
		}
		if at == nil && len(b)-from != n {
			at = make([]int, from, len(s)+1)
			for k := range at {
				at[k] = k
			}
		}
		if at != nil {
			for range len(b) - from {
				at = append(at, i)
			}
		}
		i += n
	}
	if at != nil {
		at = append(at, len(s))
	}
	return string(b), at
}

func digit(c byte) bool  { return c >= '0' && c <= '9' }
func letter(c byte) bool { return c|0x20 >= 'a' && c|0x20 <= 'z' }
func alnum(c byte) bool  { return digit(c) || letter(c) }

// scan is one pass over text that tries a rule only where one can start.
func scan(text string) []Span {
	var spans []Span
	// passwords and keys are where a word for one last ended.
	passwords, keys := -1<<20, -1<<20
	found := func(start, end int, k Kind) int {
		spans = append(spans, Span{Start: start, End: end, Kind: k})
		return end - 1
	}
	for i := 0; i < len(text); i++ {
		c := text[i]
		start := i == 0 || !alnum(text[i-1])
		if i-min(max(passwords, keys), i) <= cueReach && wordStart(text, i) {
			if e, ok := cuedSecret(text, i, i-passwords <= cueReach, i-keys <= cueReach); ok {
				i = found(i, e, Secret)
				continue
			}
		}
		switch {
		case c == '@':
			if s, e, ok := email(text, i); ok {
				i = found(s, e, Email)
			}
		case !start:
		case c == '-' && strings.HasPrefix(text[i:], "-----BEGIN "):
			if e, ok := pem(text, i); ok {
				i = found(i, e, Secret)
			}
		case c == ':' && strings.HasPrefix(text[i:], "::"):
			if e, ok := ipv6(text, i); ok {
				i = found(i, e, IP)
			}
		case digit(c) || c == '+' || c == '(':
			if e, k, ok := number(text, i); ok {
				i = found(i, e, k)
			} else if e > i {
				i = e - 1
			}
		case letter(c):
			if e, ok := secret(text, i); ok {
				i = found(i, e, Secret)
			} else if e, ok := iban(text, i); ok {
				i = found(i, e, IBAN)
			} else if e, ok := ipv6(text, i); ok {
				i = found(i, e, IP)
			} else if e > i {
				i = e - 1
			} else if s, e, k := labelled(text, i); k != "" {
				i = found(s, e, k)
			} else if e, ok := randomString(text, i); ok {
				i = found(i, e, Secret)
			} else if n := cueWord(text, i, passwordWords); n > 0 {
				passwords = i + n
				i += n - 1
			} else if n := cueWord(text, i, keyWords); n > 0 {
				keys = i + n
				i += n - 1
			}
		}
	}
	return spans
}

func emailLocal(c byte) bool { return alnum(c) || strings.IndexByte("._%+-'", c) >= 0 || c >= 0x80 }
func host(c byte) bool       { return alnum(c) || c == '-' || c == '.' || c >= 0x80 }

var fileSuffixes = []string{"png", "jpg", "jpeg", "gif", "svg", "webp", "css", "js", "ts", "tsx", "json", "html"}

func email(text string, at int) (int, int, bool) {
	s := at
	for s > 0 && at-s < 64 && emailLocal(text[s-1]) {
		s--
	}
	for s < at && strings.IndexByte(".'-%+", text[s]) >= 0 {
		s++
	}
	e := at + 1
	for e < len(text) && e-at < 255 && host(text[e]) {
		e++
	}
	for e > at+1 && (text[e-1] == '.' || text[e-1] == '-') {
		e--
	}
	domain := fold(text[at+1 : e])
	dot := strings.LastIndexByte(domain, '.')
	if s == at || dot < 1 || len(domain)-dot < 3 || digit(domain[dot+1]) {
		return 0, 0, false
	}
	// git@host:path is an address of a repository, not of a person.
	if text[s:at] == "git" || slices.Contains(fileSuffixes, domain[dot+1:]) {
		return 0, 0, false
	}
	// Reserved for documentation (RFC 2606): tool descriptions use them.
	for _, d := range []string{"example.com", "example.org", "example.net"} {
		if domain == d || strings.HasSuffix(domain, "."+d) {
			return 0, 0, false
		}
	}
	return s, e, true
}

func pem(text string, i int) (int, bool) {
	line := text[i:min(len(text), i+80)]
	if !strings.Contains(line, "PRIVATE KEY") {
		return 0, false
	}
	const end = "-----END "
	j := strings.Index(text[i:], end)
	if j < 0 {
		return len(text), true
	}
	j += i + len(end)
	if k := strings.Index(text[j:], "-----"); k >= 0 && k < 60 {
		return j + k + 5, true
	}
	return j, true
}

// secretPrefixes start well-known keys, with the fewest characters after.
var secretPrefixes = []struct {
	prefix string
	rest   int
}{
	{"sk-", 20}, {"sk_live_", 16}, {"sk_test_", 16}, {"rk_live_", 16}, {"rk_test_", 16}, {"whsec_", 16},
	{"ghp_", 30}, {"gho_", 30}, {"ghu_", 30}, {"ghs_", 30}, {"ghr_", 30}, {"github_pat_", 30}, {"glpat-", 18},
	{"xoxb-", 20}, {"xoxp-", 20}, {"xoxa-", 20}, {"xoxr-", 20}, {"xapp-", 20},
	{"AKIA", 16}, {"ASIA", 16}, {"AIza", 30}, {"ya29.", 20}, {"hf_", 30}, {"npm_", 30}, {"pypi-", 30}, {"SG.", 40},
}

// maxKey bounds the scan for a key's end.
const maxKey = 512

func keyChar(c byte) bool { return alnum(c) || c == '_' || c == '-' }

func secret(text string, i int) (int, bool) {
	switch text[i] {
	case 's', 'S', 'r', 'w', 'g', 'x', 'A', 'y', 'h', 'n', 'p':
		for _, p := range secretPrefixes {
			if !strings.HasPrefix(text[i:], p.prefix) {
				continue
			}
			e, digits := i+len(p.prefix), 0
			for e < len(text) && e-i < maxKey && (keyChar(text[e]) || p.prefix == "SG." && text[e] == '.') {
				if digit(text[e]) {
					digits++
				}
				e++
			}
			if e-i-len(p.prefix) >= p.rest && digits > 0 {
				return e, true
			}
		}
	case 'e':
		// A JWT: three base64url parts, the first a JSON object.
		if !strings.HasPrefix(text[i:], "eyJ") {
			return 0, false
		}
		e, dots := i, 0
		for e < len(text) && (dots > 0 || e-i < maxKey) && e-i < 16*maxKey && (keyChar(text[e]) || text[e] == '.' && dots < 2) {
			if text[e] == '.' {
				dots++
			}
			e++
		}
		return e, dots == 2 && e-i > 40
	}
	return 0, false
}

func iban(text string, i int) (int, bool) {
	if i+15 > len(text) || !letter(text[i+1]) || !digit(text[i+2]) || !digit(text[i+3]) || text[i] >= 'a' || text[i+1] >= 'a' {
		return 0, false
	}
	var compact []byte
	e := i
	for j := i; j < len(text) && len(compact) < 34; j++ {
		c := text[j]
		if c == ' ' && len(compact)%4 == 0 && j+1 < len(text) && alnum(text[j+1]) {
			continue
		}
		if !digit(c) && (c < 'A' || c > 'Z') {
			break
		}
		compact = append(compact, c)
		// The longest prefix that checks out is the IBAN: what follows
		// after a space may be the next word.
		if len(compact) >= 15 && (j+1 == len(text) || !alnum(text[j+1])) && mod97(compact) {
			e = j + 1
		}
	}
	return e, e > i
}

func mod97(iban []byte) bool {
	rem := 0
	for i := range iban {
		c := iban[(i+4)%len(iban)]
		if digit(c) {
			rem = (rem*10 + int(c-'0')) % 97
		} else {
			rem = (rem*100 + int(c-'A') + 10) % 97
		}
	}
	return rem == 1
}

func ipv6(text string, i int) (int, bool) {
	e, colons := i, 0
	for e < len(text) && e-i < 46 && (digit(text[e]) || text[e] == ':' || text[e] == '.' || text[e]|0x20 >= 'a' && text[e]|0x20 <= 'f') {
		if text[e] == ':' {
			colons++
		}
		e++
	}
	if colons < 2 || colons > 7 || e < len(text) && alnum(text[e]) {
		return 0, false
	}
	for e > i && (text[e-1] == '.' || text[e-1] == ':' && !strings.HasSuffix(text[i:e], "::")) {
		e--
	}
	a, err := netip.ParseAddr(text[i:e])
	if err != nil {
		return 0, false
	}
	// The end of an address that isn't public is still useful: skip it.
	return e, publicIP(a)
}

var docNets = []netip.Prefix{netip.MustParsePrefix("2001:db8::/32")}

func publicIP(a netip.Addr) bool {
	return a.IsGlobalUnicast() && !a.IsPrivate() && !docNets[0].Contains(a)
}

// number tries what starts with a digit, "+" or "(": an IP address, a card,
// a social security number, a phone number or a street address.
func number(text string, i int) (int, Kind, bool) {
	if i > 0 {
		// Part of a decimal, a path, an ID, a variable or a date.
		if p := text[i-1]; p == '_' || p == '#' || p == '$' || digit(text[i]) && (p == '-' || p == '.' || p == '/') && i > 1 && alnum(text[i-2]) {
			return 0, "", false
		}
	}
	// The run of digits and separators, and its digit groups.
	var digits []byte
	var groups []int
	var ends []int
	e, n := i, 0
	for e < len(text) && e-i < 2 && (text[e] == '+' || text[e] == '(') {
		e++
	}
	plus := strings.IndexByte(text[i:e], '+') >= 0
	dots, dot := 0, false
	for j := e; j < len(text) && len(digits) < 20; j++ {
		c := text[j]
		if digit(c) {
			if dot {
				dots, dot = dots+1, false
			}
			digits = append(digits, c)
			n++
			e = j + 1
			continue
		}
		if n > 0 {
			groups, ends, n = append(groups, n), append(ends, e), 0
		}
		if strings.IndexByte(" -.()", c) < 0 || j-e >= 2 {
			break
		}
		dot = dot || c == '.'
	}
	if n > 0 {
		groups, ends = append(groups, n), append(ends, e)
	}
	if len(groups) == 0 {
		return 0, "", false
	}
	whole := e == len(text) || !alnum(text[e]) && text[e] != '_'
	if digit(text[i]) {
		if end, ok := ipv4(text, i); ok {
			return end, IP, true
		}
		if end, ok := ipv6(text, i); ok || end > i {
			return end, IP, ok
		}
		if whole && dots == 0 && card(digits, groups, cue(text, i, "card", "visa", "amex", "credit", "debit")) {
			return e, Card, true
		}
		if end, ok := ssn(text, i, digits, groups, ends); ok {
			return end, SSN, true
		}
		if end, ok := street(text, i, groups[0]); ok {
			return end, Address, true
		}
	}
	if end, ok := phone(text, i, plus, digits, groups, ends); ok {
		return end, Phone, true
	}
	return 0, "", false
}

func ipv4(text string, i int) (int, bool) {
	e := i
	for e < len(text) && e-i < 16 && (digit(text[e]) || text[e] == '.') {
		e++
	}
	for e > i && text[e-1] == '.' {
		e--
	}
	if strings.Count(text[i:e], ".") != 3 || e < len(text) && (alnum(text[e]) || text[e] == '_') {
		return 0, false
	}
	a, err := netip.ParseAddr(text[i:e])
	return e, err == nil && publicIP(a) && !cue(text, i, "version", "release")
}

// card reports a payment card number. One in the usual groups, or named as a
// card, counts even if its check digit is wrong: people mistype.
func card(d []byte, groups []int, cued bool) bool {
	p := func(n int) int {
		v := 0
		for _, c := range d[:n] {
			v = v*10 + int(c-'0')
		}
		return v
	}
	if len(d) < 13 || len(d) > 19 || len(groups) > 5 {
		return false
	}
	ok := false
	switch n := len(d); {
	case d[0] == '4':
		ok = n == 13 || n == 16 || n == 19
	case p(2) >= 51 && p(2) <= 55, p(4) >= 2221 && p(4) <= 2720, p(2) == 35, p(4) == 6011, p(2) == 65, p(3) >= 644 && p(3) <= 649:
		ok = n == 16
	case p(2) == 34, p(2) == 37:
		ok = n == 15
	case p(2) == 62:
		ok = n >= 16
	case p(2) == 30, p(2) == 36, p(2) == 38:
		ok = n == 14
	}
	if !ok {
		return false
	}
	if cued || slices.Equal(groups, []int{4, 4, 4, 4}) || slices.Equal(groups, []int{4, 6, 5}) {
		return true
	}
	sum := 0
	for i := range d {
		v := int(d[len(d)-1-i] - '0')
		if i%2 == 1 {
			if v *= 2; v > 9 {
				v -= 9
			}
		}
		sum += v
	}
	return sum%10 == 0
}

// cue reports whether one of words comes shortly before text[i:].
func cue(text string, i int, words ...string) bool {
	before := fold(text[max(0, i-28):i])
	for _, w := range words {
		if strings.Contains(before, w) {
			return true
		}
	}
	return false
}

func ends(text string, e int) bool {
	return e == len(text) || !alnum(text[e]) && text[e] != '_' && !(text[e] == '-' && e+1 < len(text) && alnum(text[e+1]))
}

func ssn(text string, i int, d []byte, groups, at []int) (int, bool) {
	valid := func() bool {
		area := string(d[:3])
		return area != "000" && area != "666" && d[0] != '9' && string(d[3:5]) != "00" && string(d[5:9]) != "0000"
	}
	cued := cue(text, i, "ssn", "social security", "social sec")
	if len(groups) >= 3 && groups[0] == 3 && groups[1] == 2 && groups[2] == 4 && ends(text, at[2]) && valid() {
		dashed := text[i+3] == '-' && text[i+6] == '-'
		return at[2], at[2]-i == 11 && (dashed || cued)
	}
	if groups[0] == 9 && cued && ends(text, at[0]) && valid() {
		return at[0], true
	}
	return 0, false
}

func phone(text string, i int, plus bool, d []byte, groups, at []int) (int, bool) {
	// Take as many groups as fit a phone number, longest first.
	for g := len(groups); g > 0; g-- {
		n := 0
		for _, k := range groups[:g] {
			n += k
		}
		e := at[g-1]
		if n > 15 || n < 7 || !ends(text, e) {
			continue
		}
		if plus {
			// Not +20230215, a date in a machine format.
			if n >= 9 && d[0] != '0' || n == 8 && len(groups[:g]) > 1 && d[0] != '0' {
				return e, true
			}
			continue
		}
		gs := groups[:g]
		if len(gs) > 1 && gs[0] == 1 && d[0] == '1' && n == 11 {
			if nanp(d[1:], gs[1:]) {
				return e, true
			}
			continue
		}
		if n == 10 && nanp(d, gs) && (len(gs) == 3 || cue(text, i, phoneCues...)) {
			return e, true
		}
		if text[i] == '(' && n >= 9 && len(gs) >= 2 {
			return e, true
		}
		// National formats that start with 0, such as 07700 900123.
		if d[0] == '0' && (n == 10 || n == 11) && len(gs) >= 2 && gs[0] >= 2 && !strings.Contains(text[i:e], ".") {
			return e, true
		}
		if n >= 7 && n <= 13 && cue(text, i, phoneCues...) && !cue(text, i, "order", "invoice", "ticket", "case") {
			return e, true
		}
	}
	return 0, false
}

var phoneCues = []string{"phone", "tel:", "tel ", "call ", "cell", "mobile", "whatsapp", "text me", "sms", "fax"}

func nanp(d []byte, groups []int) bool {
	// Three groups are written as a phone number, whatever the digits.
	if len(d) == 10 && slices.Equal(groups, []int{3, 3, 4}) {
		return d[0] != '0'
	}
	if len(d) != 10 || d[0] < '2' || d[3] < '2' {
		return false
	}
	switch len(groups) {
	case 1:
		return true
	case 2:
		return groups[0] == 3 && groups[1] == 7 || groups[0] == 6
	}
	return false
}

// streetTail is what follows the number of a street address. Only words that
// start with a capital count, so "10 minute drive" isn't one.
var streetTail = regexp.MustCompile(`^[A-Za-z]? (?:(?:[NSEW]|NE|NW|SE|SW|North|South|East|West)\.? )?(?:(?:[A-Z][\pL'’-]*\.?|\d{1,3}(?:st|nd|rd|th)|\d{1,3}) ){1,4}?` +
	`(?:Street|St|Avenue|Ave|Av|Road|Rd|Boulevard|Blvd|Drive|Dr|Lane|Ln|Court|Ct|Place|Pl|Way|Terrace|Ter|Circle|Cir|Parkway|Pkwy|Highway|Hwy|Square|Sq|Crescent|Cres|Close|Trail|Trl)\b\.?` +
	`(?: (?:N|S|E|W|NE|NW|SE|SW|(?:North|South)(?:east|west)?|East|West)\b)?` +
	`(?:,? (?:Apt|Apartment|Unit|Suite|Ste|Floor|Fl|#)\.? ?#?[A-Za-z0-9-]{1,6}\b| [A-Z]?\d{1,4}\b)?` +
	`(?:, [A-Z][\pL'’.-]*(?: [A-Z][\pL'’.-]*){0,3}(?:,? [A-Z]{2})?(?:,? \d{5}(?:-\d{4})?)?\b)?`)

// placeTail follows a number that the text itself calls an address.
var placeTail = regexp.MustCompile(`^ [A-Z][\pL'’-]+(?: (?:[A-Z][\pL'’-]+|\d{1,4}\b)){0,3}`)

func street(text string, i, n int) (int, bool) {
	if n > 6 || i+n >= len(text) {
		return 0, false
	}
	rest := text[i+n : min(len(text), i+n+160)]
	if len(rest) < 6 || rest[0] != ' ' && !(letter(rest[0]) && rest[1] == ' ') {
		return 0, false
	}
	// Every street here has a capital near its start: skip runs of numbers.
	if !strings.ContainsFunc(rest[:min(len(rest), 32)], unicode.IsUpper) {
		return 0, false
	}
	m := streetTail.FindStringIndex(rest)
	if m == nil && cue(text, i, "address", "reside", "residing", "live at", "lives at", "living at", "located at", "ship to") {
		m = placeTail.FindStringIndex(rest)
	}
	if m == nil {
		return 0, false
	}
	return i + n + m[1], true
}

type label struct {
	words string
	kind  Kind
}

// labels name a value that has no format of its own. Longer ones come first.
var labels = map[byte][]label{}

func init() {
	for _, l := range []label{
		{"password", Secret}, {"passcode", Secret}, {"passphrase", Secret}, {"pwd", Secret}, {"pin", Secret}, {"cvv", Secret}, {"cvc", Secret},
		{"security code", Secret}, {"api key", Secret}, {"apikey", Secret}, {"secret key", Secret}, {"access token", Secret}, {"auth token", Secret},
		{"client secret", Secret}, {"access key", Secret},
		{"account number", Account}, {"account no", Account}, {"account #", Account}, {"acct", Account}, {"routing number", Account}, {"sort code", Account},
		{"passport", Account}, {"driver's license", Account}, {"drivers license", Account}, {"driver license", Account}, {"driving licence", Account},
		{"license number", Account}, {"licence number", Account}, {"medical record", Account}, {"mrn", Account}, {"policy number", Account},
		{"member id", Account}, {"member number", Account}, {"beneficiary number", Account}, {"insurance number", Account}, {"tax id", Account},
		{"taxpayer id", Account}, {"ein", Account}, {"national id", Account}, {"license plate", Account}, {"vin", Account},
	} {
		labels[l.words[0]] = append(labels[l.words[0]], l)
	}
}

var (
	// link is what may stand between a label and its value.
	link = regexp.MustCompile("^(?i:s\\b)?(?i:(?: |_)?(?:numbers?|no|num|id|code|identification)\\b\\.?)?(?: ?\\([A-Za-z]{2,5}\\))?[\"'*_`\\])>]{0,3}" +
		"(\\s{0,2}(?:[:=#]|(?i:is|was|of|are)\\b:?)|,)?[\"'*_`\\[(]{0,3}\\s{0,3}[\"'*_`\\[(]{0,3}")
	secretValue  = regexp.MustCompile(`^[^\s"'<>\x60]{4,128}`)
	pinValue     = regexp.MustCompile(`^\d{3,8}\b`)
	accountValue = regexp.MustCompile(`^[A-Z0-9](?:[A-Z0-9]|[ -][0-9A-Z]*\d){4,24}\b`)
)

// labelled finds the value after a label at text[i:].
func labelled(text string, i int) (int, int, Kind) {
	for _, l := range labels[text[i]|0x20] {
		e := i + len(l.words)
		if e > len(text) || !sameLabel(text[i:e], l.words) || e < len(text) && letter(text[e]) && !(text[e]|0x20 == 's' && (e+1 == len(text) || !letter(text[e+1]))) {
			continue
		}
		rest := text[e:min(len(text), e+240)]
		m := link.FindStringSubmatchIndex(rest)
		at := m[1]
		explicit := m[2] >= 0 && rest[m[2]:m[3]] != ","
		var v []int
		switch {
		case l.words == "pin" || l.words == "cvv" || l.words == "cvc" || l.words == "security code":
			v = pinValue.FindStringIndex(rest[at:])
		case l.kind == Secret:
			if v = secretValue.FindStringIndex(rest[at:]); v != nil {
				for v[1] > 0 && strings.IndexByte(".,;:)]}*_", rest[at+v[1]-1]) >= 0 {
					v[1]--
				}
				// "The password is required" has no password.
				if val := rest[at : at+v[1]]; len(val) < 4 || !explicit && !random(val) || codeLike(val) || !strings.ContainsFunc(val, func(r rune) bool { return !unicode.IsLetter(r) && r != '-' && r != '.' }) {
					v = nil
				}
			}
		default:
			v = accountValue.FindStringIndex(rest[at:])
			if v != nil && strings.IndexFunc(rest[at:at+v[1]], unicode.IsDigit) < 0 {
				v = nil
			}
		}
		if v == nil {
			return 0, 0, ""
		}
		return e + at, e + at + v[1], l.kind
	}
	return 0, 0, ""
}

// cueReach is how far after a word such as "password" a value may be.
const cueReach = 60

var (
	passwordWords = []string{"password", "passwd", "passcode", "passphrase", "credentials"}
	keyWords      = []string{"api key", "apikey", "secret", "token", "bearer", "authorization", "credentials", "private key", "access key"}
)

func cueWord(text string, i int, words []string) int {
	for _, w := range words {
		if e := i + len(w); text[i]|0x20 == w[0] && e <= len(text) && sameLabel(text[i:e], w) {
			return len(w)
		}
	}
	return 0
}

func wordStart(text string, i int) bool {
	return strings.IndexByte(" \t\n\"'`<>|,;*", text[i]) < 0 && (i == 0 || strings.IndexByte(" \t\n\"'`>|(*=:", text[i-1]) >= 0)
}

// cuedSecret finds a word that looks like a password or key, at text[i:],
// shortly after the text spoke of one.
func cuedSecret(text string, i int, password, key bool) (int, bool) {
	e := i
	for e < len(text) && e-i <= maxKey && strings.IndexByte(" \t\r\n\"'`<>|,;", text[e]) < 0 {
		e++
	}
	for e > i && strings.IndexByte(".,;:)]}*_?", text[e-1]) >= 0 {
		e--
	}
	w := text[i:e]
	if len(w) < 6 || strings.Contains(w, "://") || codeLike(w) {
		return 0, false
	}
	var upper, lower, digits, symbols int
	for j := range len(w) {
		switch c := w[j]; {
		case digit(c):
			digits++
		case c >= 'A' && c <= 'Z':
			upper++
		case c >= 'a' && c <= 'z':
			lower++
		case strings.IndexByte("@#$!%^&*", c) >= 0:
			symbols++
		}
	}
	if password && len(w) <= 64 {
		if _, _, mail := email(text, i+max(0, strings.IndexByte(w, '@'))); mail {
			return 0, false
		}
		mixed := upper > 0 && lower > 0
		if symbols > 0 && upper+lower >= 3 && (digits > 0 || mixed) || digits > 0 && mixed && len(w) >= 8 && !strings.ContainsAny(w, "-/._") {
			return e, true
		}
		// "The password for the portal is welcome123."
		before := strings.TrimRight(text[max(0, i-6):i], " ")
		if digits > 0 && digits+upper+lower == len(w) && upper+lower >= 3 && (strings.HasSuffix(before, " is") || strings.HasSuffix(before, ":")) {
			return e, true
		}
	}
	return e, key && len(w) >= 16 && digits >= 3 && upper+lower >= 2 && !strings.ContainsAny(w, "/\\+@") && strings.Trim(w, keyChars) == ""
}

const keyChars = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789_-."

// codeLike reports a word of source code: a call, an index, a variable.
func codeLike(w string) bool {
	return codeWord.MatchString(w) || strings.HasPrefix(w, "${") || strings.HasPrefix(w, "$(") || strings.HasPrefix(w, "{{") || strings.HasPrefix(w, "--")
}

var codeWord = regexp.MustCompile(`^[&*!]?\$?[A-Za-z_][A-Za-z0-9_.]*(?:[(\[{]|::|->|:=|==|!=|$[A-Z])|^\$?[A-Za-z_][A-Za-z_]*(?:[._][A-Za-z_]+)*$`)

// nameWords are parts of names in code. Random text of this length has one
// less than once in 10,000 times.
var nameWords = strings.Fields("float uint int32 int64 convert test masked string bytes server client http json error config vector simd shift extend " +
	"packed amd64 arm64 wasm sha256 sha512 aes128 aes256 ecdsa utf8 utf16 base64 load store round mul128 add64 field point curve width value index block")

// randomString finds a long key with no word for it: letters of both cases
// and digits that change kind nearly every second character. Random text does
// so 6 times in 10, and even generated names in code only 1 time in 3.
func randomString(text string, i int) (int, bool) {
	e, digits, changes := i, 0, 0
	class := func(c byte) int {
		switch {
		case digit(c):
			return 1
		case c >= 'A' && c <= 'Z':
			return 2
		}
		return 3
	}
	seen := [4]bool{}
	for ; e < len(text) && e-i <= maxKey && (alnum(text[e]) || text[e] == '_' || text[e] == '-'); e++ {
		if !alnum(text[e]) {
			continue
		}
		k := class(text[e])
		seen[k] = true
		if k == 1 {
			digits++
		}
		if e > i && alnum(text[e-1]) && class(text[e-1]) != k {
			changes++
		}
	}
	n := e - i
	if n < 24 || digits < 4 || !seen[2] || !seen[3] || changes*20 < n*9 {
		return 0, false
	}
	for _, w := range nameWords {
		if strings.Contains(fold(text[i:e]), w) {
			return 0, false
		}
	}
	// Part of an address or a path is an ID, and needed as it is.
	from := i
	for from > 0 && i-from < 256 && strings.IndexByte(" \t\n\"'<>()", text[from-1]) < 0 {
		from--
	}
	if i > 0 && text[i-1] == '.' || e < len(text) && text[e] == '(' {
		return 0, false
	}
	return e, !strings.ContainsAny(text[from:i], "/+=") && (e == len(text) || strings.IndexByte("/+=", text[e]) < 0)
}

// random reports a word that looks like a secret with no "is" or ":" before
// it: 8 or more characters with a digit, and mixed case or a symbol.
func random(s string) bool {
	return len(s) >= 8 && strings.ContainsAny(s, "0123456789") && strings.ContainsFunc(s, unicode.IsLower) &&
		(strings.ContainsFunc(s, unicode.IsUpper) || strings.ContainsAny(s, "@#$!%&*"))
}

// sameLabel compares ignoring case, with "_" and "-" for spaces.
func sameLabel(text, words string) bool {
	for i := range len(words) {
		c := text[i]
		if c >= 'A' && c <= 'Z' {
			c |= 0x20
		}
		if c != words[i] && !(words[i] == ' ' && (c == '_' || c == '-')) {
			return false
		}
	}
	return true
}
