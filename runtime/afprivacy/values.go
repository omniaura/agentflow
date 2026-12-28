package afprivacy

import (
	"fmt"
	"io"
	"strings"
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
// app that shows the answer to the person whose values they are. The app first
// makes links, images and formatting of the answer as it is, and then puts each
// value in as plain text: never in an address or an attribute, and never before
// something that reads the text again, such as a search for links. It takes the
// longest placeholder that fits: Person_300121_first, not Person_300121.
//
// A placeholder that isn't listed was altered or made up by the model. It stays.
func (s *Session) Values(answer string) []Value {
	var out []Value
	seen := map[string]bool{}
	for i := 0; i < len(answer); i++ {
		kind, code, st := s.match(answer, i)
		if st != matchFull {
			continue
		}
		end := code
		for end < len(answer) && end-code < codeLen && digit(answer[end]) {
			end++
		}
		if end-code == codeLen {
			s.mu.Lock()
			e, ok := s.byToken[strings.ToLower(string(kind)+"_"+answer[code:end])]
			s.mu.Unlock()
			if ok {
				value := e.value
				if e.kind != literal {
					value, end = e.form(answer, end)
				}
				name := strings.ReplaceAll(answer[i:end], `\`, "")
				if value != "" && !seen[name] {
					seen[name] = true
					out = append(out, Value{name, e.kind, value})
				}
			}
		}
		i = end - 1
	}
	return out
}

// form reads the forms after e's placeholder, which ends at text[end:]. It
// returns the value they make, or "" if there is no such form, and their end.
func (e entry) form(text string, end int) (string, int) {
	value, last := e.value, ""
	for {
		p, n := partAt(text, end, false)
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
