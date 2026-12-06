package decl

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/omniaura/agentflow/runtime/afpattern"
)

// PatternDirectives are the directives allowed inside a .pattern section.
var PatternDirectives = []string{".match", ".call", ".bind"}

// PatternMatch is one .match line inside a .pattern section.
type PatternMatch struct {
	Expr               string
	Captures           []string
	GuaranteedCaptures []string
	Offset             int
}

// PatternBind is one .bind line mapping a tool parameter to a match value.
type PatternBind struct {
	Param  string
	Source string
	Const  bool
	Offset int
}

// Pattern is a parsed .pattern section: a linear-time tokenizer pattern that
// scans prompt text and triggers a declared .tool on each match.
//
//	.pattern x_status_link
//	.match (i"https" | i"http") "://" [i"www." | i"mobile."] (i"x.com" | i"twitter.com") "/" <username:segment> (i"/status/" | i"/statuses/") <post_id:digits> [<url_tail>]
//	.call unfurl_x_post
//	.bind url $match
//	.bind username username
//	.bind post_id post_id
//	Matches X/Twitter status links and calls unfurl_x_post.
type Pattern struct {
	Name        string
	Matches     []PatternMatch
	Tool        string
	ToolOffset  int
	Binds       []PatternBind
	Description string
	Start, End  int
}

// ParsePattern parses the pattern section src[start:end], whose first line is
// its .pattern line.
func ParsePattern(src []byte, start, end int) (*Pattern, error) {
	p := &Pattern{Start: start, End: end}
	header, i := line(src, start, end)
	p.Name = strings.TrimSpace(strings.TrimPrefix(header, ".pattern"))
	if !toolNameRE.MatchString(p.Name) {
		return nil, &Error{Offset: start, Msg: fmt.Sprintf("pattern name %q must be 1-64 letters, digits, '_' or '-'", p.Name)}
	}
	var desc []string
	boundParams := map[string]bool{}
	for i < end {
		off := i
		var l string
		l, i = line(src, i, end)
		b := []byte(l)
		switch {
		case hasDirective(b, ".match"):
			raw := strings.TrimSpace(strings.TrimPrefix(l, ".match"))
			if raw == "" {
				return nil, &Error{Offset: off, Msg: ".match needs a tokenizer pattern expression"}
			}
			compiled, err := afpattern.Compile(raw)
			if err != nil {
				return nil, &Error{Offset: off, Msg: fmt.Sprintf(".match: %v", err)}
			}
			p.Matches = append(p.Matches, PatternMatch{
				Expr:               raw,
				Captures:           compiled.Captures(),
				GuaranteedCaptures: compiled.GuaranteedCaptures(),
				Offset:             off,
			})
		case hasDirective(b, ".call"):
			toolName := strings.TrimSpace(strings.TrimPrefix(l, ".call"))
			if !toolNameRE.MatchString(toolName) {
				return nil, &Error{Offset: off, Msg: fmt.Sprintf(".call needs a tool name, got %q", toolName)}
			}
			if p.Tool != "" {
				return nil, &Error{Offset: off, Msg: fmt.Sprintf("pattern %s already has .call %s", p.Name, p.Tool)}
			}
			p.Tool = toolName
			p.ToolOffset = off
		case hasDirective(b, ".bind"):
			bind, err := parsePatternBind(strings.TrimSpace(strings.TrimPrefix(l, ".bind")), off)
			if err != nil {
				return nil, err
			}
			if boundParams[bind.Param] {
				return nil, &Error{Offset: off, Msg: fmt.Sprintf(".bind sets parameter %q twice", bind.Param)}
			}
			boundParams[bind.Param] = true
			p.Binds = append(p.Binds, bind)
		default:
			desc = append(desc, l)
		}
	}
	if len(p.Matches) == 0 {
		return nil, &Error{Offset: start, Msg: fmt.Sprintf("pattern %s needs at least one .match line", p.Name)}
	}
	if p.Tool == "" {
		return nil, &Error{Offset: start, Msg: fmt.Sprintf("pattern %s needs a .call line naming the tool to invoke", p.Name)}
	}
	p.Description = strings.TrimRight(trimLeadingBlankLines(strings.Join(desc, "\n")), " \t\n")
	return p, nil
}

func parsePatternBind(rest string, off int) (PatternBind, error) {
	if rest == "" {
		return PatternBind{}, &Error{Offset: off, Msg: `.bind needs <param> <source>, such as .bind url $match`}
	}
	spaceIdx := strings.IndexAny(rest, " \t")
	if spaceIdx < 0 {
		return PatternBind{}, &Error{Offset: off, Msg: fmt.Sprintf(`.bind %q needs a source ($match, a capture name, or a quoted constant)`, rest)}
	}
	param := strings.TrimSpace(rest[:spaceIdx])
	source := strings.TrimSpace(rest[spaceIdx:])
	if !identRE.MatchString(param) {
		return PatternBind{}, &Error{Offset: off, Msg: fmt.Sprintf(".bind parameter %q must be a valid identifier", param)}
	}
	if source == "" {
		return PatternBind{}, &Error{Offset: off, Msg: fmt.Sprintf(".bind %s needs a source", param)}
	}
	if strings.HasPrefix(source, `"`) {
		val, err := strconv.Unquote(source)
		if err != nil {
			return PatternBind{}, &Error{Offset: off, Msg: fmt.Sprintf(".bind %s: invalid quoted string %s", param, source)}
		}
		return PatternBind{Param: param, Source: val, Const: true, Offset: off}, nil
	}
	if source != "$match" && !identRE.MatchString(source) {
		return PatternBind{}, &Error{Offset: off, Msg: fmt.Sprintf(".bind %s: source %q must be $match, a capture name, or a quoted string", param, source)}
	}
	return PatternBind{Param: param, Source: source, Offset: off}, nil
}

// HasCapture reports whether any .match alternative of p declares capture name.
func (p *Pattern) HasCapture(name string) bool {
	for _, m := range p.Matches {
		for _, c := range m.Captures {
			if c == name {
				return true
			}
		}
	}
	return false
}

// AllMatchesCapture reports whether every .match alternative of p guarantees
// capture name on every successful path.
func (p *Pattern) AllMatchesCapture(name string) bool {
	if len(p.Matches) == 0 {
		return false
	}
	for _, m := range p.Matches {
		found := false
		for _, c := range m.GuaranteedCaptures {
			if c == name {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}
