package afprivacy

import (
	"fmt"
	"io"
	"strings"
	"unicode/utf8"
)

// Value is what a placeholder in an answer stands for.
type Value struct {
	// Placeholder is as the answer shows it, such as Person_300121_first, but
	// without the backslashes that Markdown allows in it.
	Placeholder string `json:"placeholder"`
	Kind        Kind   `json:"kind"`
	Value       string `json:"value"`
}

// Format keeps the value out of logs, whatever the verb. JSON has it.
func (v Value) Format(f fmt.State, _ rune) { io.WriteString(f, v.Placeholder) }

// Values lists what the placeholders in an answer stand for, each once, for the
// app that shows the answer to the person whose values they are.
//
// The app first makes links, images and formatting of the answer as it is. Then
// it goes through each piece of plain text once, from start to end. Where a
// listed placeholder starts, it takes the longest one that fits, such as
// Person_300121_first and not Person_300121, writes its value and goes on after
// it. It never looks at what it wrote: a value may itself look like a
// placeholder. Letter case counts, a placeholder needs no space around it, and
// each _ of it may have up to two backslashes before it.
//
// A value is any text. It may hold <, & or a line break, so it goes in as text and
// not as HTML, never in an address, an attribute, a command or a query, and never
// before something that reads the text again, such as a search for links.
//
// A placeholder that isn't listed was altered or made up by the model. It stays.
// So does one that is listed as itself, with the kind Text: it only starts like a
// real one, as Email_482193_area does.
func (s *Session) Values(answer string) []Value {
	var out []Value
	seen := map[string]bool{}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, f := range s.placeholdersIn(answer) {
		if name := f.val.Placeholder; !seen[name] {
			seen[name] = true
			out = append(out, f.val)
		}
	}
	return out
}

// found is a placeholder in a text, at text[start:end]. One that only starts like a real
// one is there too, as its own text.
type found struct {
	start, end int
	val        Value
	real       bool
}

// placeholdersIn finds the placeholders of this session in text, in order. The caller
// holds mu.
func (s *Session) placeholdersIn(answer string) []found {
	var out []found
	last := 0 // where the placeholder before ends
	for i := 0; i < len(answer); i++ {
		kind, code, st := s.match(answer, i)
		if st != matchFull {
			continue
		}
		end := code
		for end < len(answer) && digit(answer[end]) {
			end++
		}
		if end-code < codeLen {
			i = end - 1
			continue
		}
		e, ok := s.byToken[strings.ToLower(string(kind)+"_"+answer[code:code+codeLen])]
		if !ok {
			i = end - 1
			continue
		}
		start, value, real := i, e.value, e.kind
		if e.alias != "" {
			real = e.alias
		}
		if end-code > codeLen {
			// A digit after a value, or another code.
			if end = code + codeLen; !s.inWord(value) {
				value, end = "", wordEnd(answer, end)
			}
		} else if e.kind != literal {
			bare := end
			if value, end = e.form(answer, end); end > bare {
				// More letters make it another word, such as _firstname.
				if n := wordEnd(answer, end); n > end && !s.inWord(value) && !s.starts(answer, end) {
					value, end = "", n
				}
			}
		}
		written := answer[i] < 'a' && answer[i+1] >= 'a' && s.inWord(value)
		if r, ok := runeBefore(answer[last:i]); ok && glued(r, 'x') && !written {
			// The end of another word, such as voicemail_482193.
			value = ""
			for start > last {
				r, n := utf8.DecodeLastRuneInString(answer[last:start])
				if !glued(r, 'x') {
					break
				}
				start -= n
			}
		}
		name := strings.ReplaceAll(answer[start:end], `\`, "")
		isReal := value != ""
		if !isReal {
			value, real = name, Text
		}
		out = append(out, found{start, end, Value{name, real, value}, isReal})
		last, i = end, end-1
	}
	return out
}

// starts reports whether a placeholder starts at text[i:]. The caller holds mu.
func (s *Session) starts(text string, i int) bool {
	kind, code, st := s.match(text, i)
	end := code + codeLen
	if st != matchFull || end > len(text) || digitsOf(text[code:end]) != text[code:end] {
		return false
	}
	_, ok := s.byToken[strings.ToLower(string(kind)+"_"+text[code:end])]
	return ok
}

// inWord reports whether value is hidden within a word too, so that its
// placeholder can stand in one. The caller holds mu.
func (s *Session) inWord(value string) bool {
	known := s.known(value)
	return known != nil && known.inWord
}

// wordEnd returns the end of the word that goes on at text[i:]. A plural or
// possessive s is none.
func wordEnd(text string, i int) int {
	end := i
	for end < len(text) {
		r, n := utf8.DecodeRuneInString(text[end:])
		if !glued(r, 'x') {
			break
		}
		end += n
	}
	if text[i:end] == "s" {
		return i
	}
	return end
}

// form reads the forms after e's placeholder, which ends at text[end:]. It
// returns the value they make, or "" if there is no such form, and their end.
func (e entry) form(text string, end int) (string, int) {
	value, last := e.value, ""
	for {
		p, n := partAt(text, end)
		if p == "" {
			return value, end
		}
		end += n
		switch {
		case last == "":
			value = e.part(p)
		case p == "_spelled" && (last == "_first" || last == "_last"):
			value = entry{value: value, kind: Private}.part(p)
		default:
			value = ""
		}
		last = p
	}
}
