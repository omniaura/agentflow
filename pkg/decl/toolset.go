package decl

import (
	"fmt"
	"slices"
	"strings"
)

// Toolset is a parsed .toolset section: tools a host's own model loop
// runs without an agent. Generated code gives it a tool list and a
// dispatcher.
//
//	.toolset fast_code
//	.tools run_code, code_task, read_file, list_files
//	The tools of a fast code turn.
//
// .tools may name tools, agents, which run as subagent tasks, the
// built-ins read_file and list_files, and the coding built-ins, which run
// on the computer the host puts in the context (afcomputer.WithComputer).
type Toolset struct {
	Name        string
	Tools       []string
	Description string
	Start, End  int
}

// ParseToolset parses the toolset section src[start:end], whose first line
// is its .toolset line.
func ParseToolset(src []byte, start, end int) (*Toolset, error) {
	ts := &Toolset{Start: start, End: end}
	header, i := line(src, start, end)
	ts.Name = strings.TrimSpace(strings.TrimPrefix(header, ".toolset"))
	if !toolNameRE.MatchString(ts.Name) {
		return nil, &Error{Offset: start, Msg: fmt.Sprintf("toolset name %q must be 1-64 letters, digits, '_' or '-'", ts.Name)}
	}
	var desc []string
	for i < end {
		off := i
		var l string
		l, i = line(src, i, end)
		if !hasDirective([]byte(l), ".tools") {
			desc = append(desc, l)
			continue
		}
		names, err := parseToolNames(strings.TrimPrefix(l, ".tools"), ts.Tools, off)
		if err != nil {
			return nil, err
		}
		ts.Tools = names
	}
	if len(ts.Tools) == 0 {
		return nil, &Error{Offset: start, Msg: fmt.Sprintf("toolset %s needs a .tools line naming its tools", ts.Name)}
	}
	ts.Description = strings.TrimRight(trimLeadingBlankLines(strings.Join(desc, "\n")), " \t\n")
	return ts, nil
}

// parseToolNames parses a .tools line's names onto have. The shorthand
// coding stands, in its place, for every coding built-in; a coding
// built-in listed besides it is not a repeat.
func parseToolNames(list string, have []string, off int) ([]string, error) {
	names := strings.FieldsFunc(list, func(r rune) bool { return r == ' ' || r == '\t' || r == ',' })
	if len(names) == 0 {
		return nil, &Error{Offset: off, Msg: ".tools needs tool names"}
	}
	coding := slices.Contains(names, CodingShorthand)
	seen := false
	for _, n := range names {
		if !toolNameRE.MatchString(n) {
			return nil, &Error{Offset: off, Msg: fmt.Sprintf(".tools: %q is not a tool name", n)}
		}
		if n == CodingShorthand {
			if seen {
				return nil, &Error{Offset: off, Msg: fmt.Sprintf(".tools lists %s twice", n)}
			}
			seen = true
			for _, c := range CodingBuiltins {
				if !slices.Contains(have, c) {
					have = append(have, c)
				}
			}
			continue
		}
		if slices.Contains(have, n) {
			if coding && slices.Contains(CodingBuiltins, n) {
				continue
			}
			return nil, &Error{Offset: off, Msg: fmt.Sprintf(".tools lists %s twice", n)}
		}
		have = append(have, n)
	}
	return have, nil
}
