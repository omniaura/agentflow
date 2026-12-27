package afprivacy

import (
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// partNames follow a placeholder to mean a form of its value, worked out here
// and seen only by the user or a tool: the model can ask for an area code
// without learning it. Longer ones come before their own starts.
var partNames = []string{"_first", "_last4", "_last", "_initials", "_area", "_domain", "_digits", "_length", "_spelled", "_dashed", "_dotted", "_intl", "_plusdashed", "_plus", "_one"}

const partUnknown = "?"

// partAt returns which of partNames is at text[i:], and its length there.
// With more, text may go on, and it is partUnknown while that matters.
func partAt(text string, i int, more bool) (string, int) {
	rest, skipped := text[i:], 0
	for skipped < 2 && strings.HasPrefix(rest, `\`) {
		rest, skipped = rest[1:], skipped+1
	}
	if more {
		for _, part := range partNames {
			if len(rest) < len(part) && strings.EqualFold(rest, part[:len(rest)]) {
				return partUnknown, 0
			}
		}
	}
	for _, part := range partNames {
		if len(rest) >= len(part) && strings.EqualFold(rest[:len(part)], part) {
			return part, skipped + len(part)
		}
	}
	return "", 0
}

// part returns a form of e's value, or "" if it has none.
func (e entry) part(name string) string {
	words := strings.Fields(e.value)
	if len(words) == 0 {
		return ""
	}
	switch name {
	case "_first":
		if e.kind == Person {
			return words[0]
		}
	case "_last":
		if e.kind == Person && len(words) > 1 {
			return words[len(words)-1]
		}
	case "_initials":
		if e.kind == Person {
			var b strings.Builder
			for _, w := range words {
				r, _ := utf8.DecodeRuneInString(w)
				b.WriteRune(unicode.ToUpper(r))
				b.WriteByte('.')
			}
			return b.String()
		}
	case "_domain":
		if i := strings.LastIndexByte(e.value, '@'); i >= 0 {
			return e.value[i+1:]
		}
	case "_digits":
		if e.kind == Phone || e.kind == Card || e.kind == SSN {
			if d := digitsOf(e.value); d != e.value {
				return d
			}
		}
	case "_dashed", "_dotted", "_intl", "_plusdashed", "_plus", "_one":
		if d := usPhone(e); d != "" {
			return phoneStyles[name](d)
		}
	case "_last4":
		if d := digitsOf(e.value); len(d) > 4 && e.kind != Email && e.kind != Person {
			return d[len(d)-4:]
		}
	case "_area":
		return e.area()
	case "_length":
		return strconv.Itoa(utf8.RuneCountInString(e.value))
	case "_spelled":
		if n := utf8.RuneCountInString(e.value); n > 1 && n <= 64 {
			return strings.ReplaceAll(strings.Join(strings.Split(e.value, ""), "-"), "- -", "  ")
		}
	}
	return ""
}

func digitsOf(s string) string {
	return strings.Map(func(r rune) rune {
		if r < '0' || r > '9' {
			return -1
		}
		return r
	}, s)
}

// usPhone returns the 10 digits of a North American phone number, or "".
func usPhone(e entry) string {
	if e.kind != Phone {
		return ""
	}
	d := digitsOf(e.value)
	if len(d) == 11 && d[0] == '1' {
		d = d[1:]
	}
	if len(d) != 10 || d[0] < '2' || strings.HasPrefix(e.value, "+") && digitsOf(e.value)[0] != '1' {
		return ""
	}
	return d
}

// phoneStyles are the ways one number is written. They share a placeholder,
// so the model can tell that they are the same number.
var phoneStyles = map[string]func(d string) string{
	"":            func(d string) string { return "(" + d[:3] + ") " + d[3:6] + "-" + d[6:] },
	"_dashed":     func(d string) string { return d[:3] + "-" + d[3:6] + "-" + d[6:] },
	"_dotted":     func(d string) string { return d[:3] + "." + d[3:6] + "." + d[6:] },
	"_digits":     func(d string) string { return d },
	"_intl":       func(d string) string { return "+1" + d },
	"_plus":       func(d string) string { return "+1 " + d[:3] + " " + d[3:6] + " " + d[6:] },
	"_plusdashed": func(d string) string { return "+1-" + d[:3] + "-" + d[3:6] + "-" + d[6:] },
	"_one":        func(d string) string { return "1-" + d[:3] + "-" + d[3:6] + "-" + d[6:] },
}

func (e entry) area() string {
	if e.kind != Phone {
		return ""
	}
	d := digitsOf(e.value)
	switch {
	case len(d) == 10 && d[0] != '0':
		return d[:3]
	case len(d) == 11 && d[0] == '1':
		return d[1:4]
	}
	// Elsewhere, the group after the country code.
	groups := strings.FieldsFunc(e.value, func(r rune) bool { return r < '0' || r > '9' })
	if strings.HasPrefix(e.value, "+") && len(groups) > 2 {
		return groups[1]
	}
	if !strings.HasPrefix(e.value, "+") && len(groups) > 1 {
		return groups[0]
	}
	return ""
}
