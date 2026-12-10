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
// coding stays a name here: ExpandCoding expands it once the package's
// declarations are known, since a declared tool or agent named coding wins.
func parseToolNames(list string, have []string, off int) ([]string, error) {
	names := strings.FieldsFunc(list, func(r rune) bool { return r == ' ' || r == '\t' || r == ',' })
	if len(names) == 0 {
		return nil, &Error{Offset: off, Msg: ".tools needs tool names"}
	}
	for _, n := range names {
		if !toolNameRE.MatchString(n) {
			return nil, &Error{Offset: off, Msg: fmt.Sprintf(".tools: %q is not a tool name", n)}
		}
		if slices.Contains(have, n) {
			return nil, &Error{Offset: off, Msg: fmt.Sprintf(".tools lists %s twice", n)}
		}
		have = append(have, n)
	}
	return have, nil
}

// ExpandCoding returns names with the shorthand coding replaced, in its
// place, by the coding built-ins that names doesn't list itself. When the
// package declares a tool or agent named coding (declared), the name is
// that declaration's and is left as it is.
func ExpandCoding(names []string, declared bool) []string {
	i := slices.Index(names, CodingShorthand)
	if i < 0 || declared {
		return names
	}
	out := slices.Clone(names[:i])
	for _, c := range CodingBuiltins {
		if !slices.Contains(names, c) {
			out = append(out, c)
		}
	}
	return append(out, names[i+1:]...)
}
