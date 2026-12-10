// Package decl parses the declaration sections of .af files.
//
// A prompt section starts at a .title line and holds a template. A
// declaration section starts at a line naming a section directive, such as
// .tool, and declares something other than a prompt: its body is a series of
// directive lines and free text. Sections run until the next .title or
// section line.
//
// A tool section declares an LLM tool:
//
//	.tool manage_billing
//	.maxbytes 4096
//	.param view enum(overview,plans,topup) Which billing control to show.
//	.param note string? A note to show next to the control.
//	Show an inline billing control for the user's workspace.
//
// The text that is not a directive is the tool's description.
package decl

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// SectionDirectives are the directives that start a declaration section.
// .toolset comes before .tool, which it starts with.
var SectionDirectives = []string{".toolset", ".tool", ".route", ".output", ".agent", ".pattern"}

// ToolsetDirectives are the directives allowed inside a toolset section.
var ToolsetDirectives = []string{".tools"}

// ToolDirectives are the directives allowed inside a tool section.
var ToolDirectives = []string{".param", ".maxbytes", ".auth", ".sql", ".sqlc", ".empty", ".schema"}

// OutputDirectives are the directives allowed inside an output section.
var OutputDirectives = []string{".field", ".maxbytes"}

// Kind is the type of a tool parameter.
type Kind uint8

const (
	String Kind = iota + 1
	Int
	Float
	Bool
	Enum
	Object
	Any
)

// Type is the declared type of a parameter.
type Type struct {
	Kind  Kind
	Array bool
	// Enum holds the allowed values of an Enum.
	Enum []string
}

// Param is one declared tool parameter.
type Param struct {
	Name        string
	Type        Type
	Optional    bool
	Description string
	// Children are the declared properties of an Object.
	Children []*Param
	// Offset is the byte offset of the .param line.
	Offset int
	// declared is false for an object implied by its properties' paths.
	declared bool
}

// Builtins are the tools an agent's .tools may name without declaring
// them, unless the package declares a tool or agent of the same name:
// send_message and list_agents, for messaging the owner's other agents,
// read_file and list_files, for reading the run's workspace, and the
// coding tools (CodingBuiltins), which run on the agent's .computer.
var Builtins = map[string]*Tool{
	"send_message": {Name: "send_message", Builtin: true, Description: "Send a message to another agent."},
	"list_agents":  {Name: "list_agents", Builtin: true, Description: "List the agents you can message."},
	"read_file":    {Name: "read_file", Builtin: true, Description: "Read part of a file in the run's workspace, such as a task's result.md."},
	"list_files":   {Name: "list_files", Builtin: true, Description: "List the files in the run's workspace."},
	"read":         {Name: "read", Builtin: true, Description: "Read a text file on the agent's computer, with line numbers (path, offset?, limit?)."},
	"write":        {Name: "write", Builtin: true, Description: "Create or replace a file on the agent's computer (path, content)."},
	"edit":         {Name: "edit", Builtin: true, Description: "Replace exact text in a file on the agent's computer (path, old_string, new_string, replace_all?)."},
	"bash":         {Name: "bash", Builtin: true, Description: "Run a bash command on the agent's computer (command, timeout_seconds?); offered only when the Computer is a Shell."},
	"ls":           {Name: "ls", Builtin: true, Description: "List a folder on the agent's computer (path?)."},
	"grep":         {Name: "grep", Builtin: true, Description: "Search file contents on the agent's computer with an RE2 pattern (pattern, path?, glob?, ignore_case?)."},
	"glob":         {Name: "glob", Builtin: true, Description: "Find files on the agent's computer by pattern, ** included (pattern, path?)."},
}

// WorkspaceBuiltins are the built-in tools that read the run's workspace.
var WorkspaceBuiltins = []string{"read_file", "list_files"}

// MessagingBuiltins are the built-in tools that need an agent's Messenger.
var MessagingBuiltins = []string{"send_message", "list_agents"}

// CodingBuiltins are the built-in tools that run on an agent's computer
// (.computer). The .tools shorthand CodingShorthand names them all.
var CodingBuiltins = []string{"read", "write", "edit", "bash", "ls", "grep", "glob"}

// CodingShorthand, in .tools, names every coding built-in.
const CodingShorthand = "coding"

// Tool is a parsed .tool section.
type Tool struct {
	Name        string
	Description string
	MaxBytes    int
	Params      []*Param
	// Start and End delimit the section in the source.
	Start, End int
	// Output marks an .output section.
	Output bool
	// Builtin marks a tool agentflow provides, such as send_message: it
	// has no section, and generated agents run it themselves.
	Builtin bool
	// SQL is the query that implements the tool, written after a .sql
	// line, and SQLKind its sqlc command; both are empty for a tool you
	// implement in Go.
	SQL, SQLKind string
	// SQLCFile and SQLCQuery link a query sqlc already reads instead, from
	// a .sqlc line: a .sql file, relative to the .af file, and the name of
	// the query, either of which may be empty. af gen resolves a file to
	// the query, qualified with its package: db.ListNotes.
	SQLCFile, SQLCQuery string
	// SQLOffset is the byte offset of the .sql or .sqlc line.
	SQLOffset int
	// Auth names the query arguments that come from the caller, not from
	// the model.
	Auth []string
	// Empty, from .empty, is what the model is told when the query finds
	// no row or changes none, instead of "not found".
	Empty *Empty
	// Warnings flag likely mistakes that still parse, such as a misspelled
	// type read as the start of a description.
	Warnings []*Error
	// Schema, from .schema, is the JSON Schema the model is shown, exactly
	// as written, in place of the one generated from the .param lines,
	// which still define and check the arguments. SchemaOffset is the
	// offset of the .schema line.
	Schema       string
	SchemaOffset int
}

// File holds the declaration sections of one .af file.
type File struct {
	Tools  []*Tool
	Routes []*Route
	// Outputs are .output sections: structured outputs, parsed like tools
	// with .field for .param.
	Outputs []*Tool
	Agents  []*Agent
	// Toolsets are .toolset sections.
	Toolsets []*Toolset
	// Patterns are .pattern sections: tokenizer prompt-matching rules that
	// invoke a tool on match.
	Patterns []*Pattern
}

// Error is a declaration error at a byte offset in the source.
type Error struct {
	Offset int
	Msg    string
}

func (e *Error) Error() string { return e.Msg }

// IsSectionStart reports whether the line starting at src[i:] opens a
// declaration section. i must be at the start of a line.
func IsSectionStart(src []byte, i int) bool {
	for _, d := range SectionDirectives {
		if hasDirective(src[i:], d) {
			return true
		}
	}
	return false
}

// SectionEnd returns the end of the declaration section that starts at
// src[start:]: the start of the next .title or section line, or len(src).
func SectionEnd(src []byte, start int) int {
	i := lineEnd(src, start)
	for i < len(src) {
		if hasDirective(src[i:], ".title") || IsSectionStart(src, i) {
			return i
		}
		i = lineEnd(src, i)
	}
	return len(src)
}

// lineEnd returns the start of the line after the one at src[i:].
func lineEnd(src []byte, i int) int {
	if j := bytes.IndexByte(src[i:], '\n'); j >= 0 {
		return i + j + 1
	}
	return len(src)
}

func hasDirective(line []byte, d string) bool {
	if !bytes.HasPrefix(line, []byte(d)) {
		return false
	}
	return len(line) == len(d) || line[len(d)] == ' ' || line[len(d)] == '\t' || line[len(d)] == '\n' || line[len(d)] == '\r'
}

// Parse parses every declaration section in src.
func Parse(src []byte) (File, error) {
	var f File
	for i := 0; i < len(src); {
		if !IsSectionStart(src, i) {
			i = lineEnd(src, i)
			continue
		}
		end := SectionEnd(src, i)
		if hasDirective(src[i:], ".pattern") {
			p, err := ParsePattern(src, i, end)
			if err != nil {
				return f, err
			}
			for _, prev := range f.Patterns {
				if prev.Name == p.Name {
					return f, &Error{Offset: i, Msg: fmt.Sprintf("pattern %q is declared twice", p.Name)}
				}
			}
			f.Patterns = append(f.Patterns, p)
			i = end
			continue
		}
		if hasDirective(src[i:], ".toolset") {
			ts, err := ParseToolset(src, i, end)
			if err != nil {
				return f, err
			}
			for _, prev := range f.Toolsets {
				if prev.Name == ts.Name {
					return f, &Error{Offset: i, Msg: fmt.Sprintf("toolset %q is declared twice", ts.Name)}
				}
			}
			f.Toolsets = append(f.Toolsets, ts)
			i = end
			continue
		}
		if hasDirective(src[i:], ".agent") {
			a, err := ParseAgent(src, i, end)
			if err != nil {
				return f, err
			}
			for _, prev := range f.Agents {
				if prev.Name == a.Name {
					return f, &Error{Offset: i, Msg: fmt.Sprintf("agent %q is declared twice", a.Name)}
				}
			}
			f.Agents = append(f.Agents, a)
			i = end
			continue
		}
		if hasDirective(src[i:], ".route") {
			r, err := ParseRoute(src, i, end)
			if err != nil {
				return f, err
			}
			for _, prev := range f.Routes {
				if prev.Method == r.Method && prev.Path == r.Path {
					return f, &Error{Offset: i, Msg: fmt.Sprintf("route %s %s is declared twice", r.Method, r.Path)}
				}
				if r.SQL != "" && prev.SQL != "" && prev.Query == r.Query {
					return f, &Error{Offset: r.SQLOffset, Msg: fmt.Sprintf("query %s is written twice; write it once and name it from both routes", r.Query)}
				}
			}
			f.Routes = append(f.Routes, r)
			i = end
			continue
		}
		t, err := ParseTool(src, i, end)
		if err != nil {
			return f, err
		}
		list, what := &f.Tools, "tool"
		if t.Output {
			list, what = &f.Outputs, "output"
		}
		for _, prev := range *list {
			if prev.Name == t.Name {
				return f, &Error{Offset: i, Msg: fmt.Sprintf("%s %q is declared twice", what, t.Name)}
			}
		}
		*list = append(*list, t)
		i = end
	}
	return f, nil
}

// ParseSection parses the declaration section src[start:end] and returns a
// *Tool, *Toolset, *Route, *Agent, or *Pattern.
func ParseSection(src []byte, start, end int) (any, error) {
	if hasDirective(src[start:], ".pattern") {
		return ParsePattern(src, start, end)
	}
	if hasDirective(src[start:], ".toolset") {
		return ParseToolset(src, start, end)
	}
	if hasDirective(src[start:], ".agent") {
		return ParseAgent(src, start, end)
	}
	if hasDirective(src[start:], ".route") {
		return ParseRoute(src, start, end)
	}
	return ParseTool(src, start, end)
}

var (
	toolNameRE = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)
	identRE    = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)
)

// ParseTool parses the tool or output section src[start:end], whose first
// line is its .tool or .output line.
func ParseTool(src []byte, start, end int) (*Tool, error) {
	t := &Tool{Start: start, End: end, Output: hasDirective(src[start:], ".output")}
	header, i := line(src, start, end)
	what, directive, param := "tool", ".tool", ".param"
	if t.Output {
		what, directive, param = "output", ".output", ".field"
	}
	name := strings.TrimSpace(strings.TrimPrefix(header, directive))
	if !toolNameRE.MatchString(name) {
		return nil, &Error{Offset: start, Msg: fmt.Sprintf("%s name %q must be 1-64 letters, digits, '_' or '-'", what, name)}
	}
	t.Name = name
	params := map[string]*Param{}
	var desc []string
	for i < end {
		off := i
		var l string
		l, i = line(src, i, end)
		switch {
		case hasDirective([]byte(l), param):
			p, err := parseParam(strings.TrimSpace(strings.TrimPrefix(l, param)), off)
			if err != nil {
				return nil, err
			}
			if err := t.addParam(params, p); err != nil {
				return nil, err
			}
			if w, _, _ := strings.Cut(p.Description, " "); p.Type.Kind == String {
				if typ, ok := misspelledType(w); ok {
					t.Warnings = append(t.Warnings, &Error{Offset: off, Msg: fmt.Sprintf("parameter %q: %q starts the description; did you mean type %s?", p.Name, w, typ)})
				}
			}
		case hasDirective([]byte(l), ".maxbytes"):
			v := strings.TrimSpace(strings.TrimPrefix(l, ".maxbytes"))
			n, err := strconv.Atoi(v)
			if err != nil || n <= 0 {
				return nil, &Error{Offset: off, Msg: fmt.Sprintf(".maxbytes needs a positive integer, got %q", v)}
			}
			t.MaxBytes = n
		case !t.Output && hasDirective([]byte(l), ".sqlc"):
			if t.SQLOffset != 0 {
				return nil, &Error{Offset: off, Msg: "a tool runs one query: only one .sqlc line"}
			}
			if err := t.parseSQLC(strings.TrimSpace(strings.TrimPrefix(l, ".sqlc")), off); err != nil {
				return nil, err
			}
		case !t.Output && hasDirective([]byte(l), ".sql"):
			if t.SQLOffset != 0 {
				return nil, &Error{Offset: off, Msg: "use .sql to write the query or .sqlc to link one, not both"}
			}
			// The rest of the section is the query.
			kind := strings.TrimSpace(strings.TrimPrefix(l, ".sql"))
			if !slices.Contains(SQLKinds, kind) {
				return nil, &Error{Offset: off, Msg: fmt.Sprintf(".sql needs the query's sqlc command, one of %s; got %q", strings.Join(SQLKinds, ", "), kind)}
			}
			t.SQLKind, t.SQLOffset = kind, off
			sql, err := sqlBody(src, i, end, ToolDirectives)
			if err != nil {
				return nil, err
			}
			t.SQL = sql
			i = end
		case !t.Output && hasDirective([]byte(l), ".empty"):
			if t.Empty != nil {
				return nil, &Error{Offset: off, Msg: "only one .empty line"}
			}
			msg := strings.TrimSpace(strings.TrimPrefix(l, ".empty"))
			if msg == "" {
				return nil, &Error{Offset: off, Msg: ".empty needs the message the model gets when the query finds no row"}
			}
			t.Empty = &Empty{Msg: msg, Offset: off}
		case !t.Output && hasDirective([]byte(l), ".schema"):
			if t.Schema != "" {
				return nil, &Error{Offset: off, Msg: "only one .schema"}
			}
			// The JSON may go on over the lines that follow, until it is
			// whole.
			body := strings.TrimSpace(strings.TrimPrefix(l, ".schema"))
			for !json.Valid([]byte(body)) && i < end {
				var next string
				next, i = line(src, i, end)
				body += "\n" + next
			}
			body = strings.TrimSpace(body)
			if !json.Valid([]byte(body)) || !strings.HasPrefix(body, "{") {
				return nil, &Error{Offset: off, Msg: ".schema needs a JSON object, the tool's JSON Schema exactly as the model should see it"}
			}
			t.Schema, t.SchemaOffset = body, off
		case !t.Output && hasDirective([]byte(l), ".auth"):
			for _, name := range strings.FieldsFunc(strings.TrimPrefix(l, ".auth"), func(r rune) bool { return r == ' ' || r == '\t' || r == ',' }) {
				if !identRE.MatchString(name) {
					return nil, &Error{Offset: off, Msg: fmt.Sprintf(".auth name %q must be an identifier", name)}
				}
				if !slices.Contains(t.Auth, name) {
					t.Auth = append(t.Auth, name)
				}
			}
		default:
			desc = append(desc, l)
		}
	}
	if t.Empty != nil && !t.InSQL() {
		return nil, &Error{Offset: t.Empty.Offset, Msg: ".empty says what the tool's query finding no row means: add the query after a .sql line, or link one with .sqlc"}
	}
	if len(t.Auth) > 0 && !t.InSQL() {
		return nil, &Error{Offset: start, Msg: ".auth names arguments of the tool's query: add the query after a .sql line, or link one with .sqlc"}
	}
	for _, name := range t.Auth {
		for _, p := range t.Params {
			if p.Name == name {
				return nil, &Error{Offset: p.Offset, Msg: fmt.Sprintf("%s comes from the caller (.auth), so the model cannot set it", name)}
			}
		}
	}
	t.Description = strings.TrimRight(trimLeadingBlankLines(strings.Join(desc, "\n")), " \t\n")
	for _, p := range t.Params {
		inferOptional(p)
	}
	if t.Schema != "" {
		if err := t.checkSchema(); err != nil {
			return nil, err
		}
	}
	if t.Output {
		if err := checkStrict(t.Params, ""); err != nil {
			return nil, err
		}
	}
	return t, nil
}

// InSQL reports whether a query implements the tool: written after .sql
// or linked with .sqlc.
func (t *Tool) InSQL() bool { return t.SQL != "" || t.SQLCFile != "" || t.SQLCQuery != "" }

// queryRefRE matches a sqlc query name, optionally qualified with its
// package: ListNotes or db.ListNotes.
var queryRefRE = regexp.MustCompile(`^(?:[A-Za-z_][A-Za-z0-9_]*\.)?[A-Za-z_][A-Za-z0-9_]*$`)

// parseSQLC parses the arguments of a .sqlc line: a query name, a .sql
// file, or a file and the name of one of its queries.
func (t *Tool) parseSQLC(args string, off int) error {
	usage := ".sqlc links a query sqlc reads: .sqlc queries/notes.sql, .sqlc ListNotes or .sqlc queries/notes.sql ListNotes"
	f := strings.Fields(args)
	switch {
	case len(f) == 0 || len(f) > 2:
		return &Error{Offset: off, Msg: usage}
	case strings.HasSuffix(f[0], ".sql"):
		t.SQLCFile = f[0]
		if len(f) == 2 {
			if !queryRefRE.MatchString(f[1]) || strings.Contains(f[1], ".") {
				return &Error{Offset: off, Msg: fmt.Sprintf(".sqlc: %q is not a query name; name a query in %s", f[1], f[0])}
			}
			t.SQLCQuery = f[1]
		}
	case len(f) == 2:
		return &Error{Offset: off, Msg: fmt.Sprintf(".sqlc: %q is not a .sql file; %s", f[0], usage)}
	case !queryRefRE.MatchString(f[0]):
		return &Error{Offset: off, Msg: fmt.Sprintf(".sqlc: %q is neither a query name nor a .sql file; %s", f[0], usage)}
	default:
		t.SQLCQuery = f[0]
	}
	t.SQLOffset = off
	return nil
}

// addParam inserts p, whose Name is still its full path, into the tool.
// Like variables in prompts, objects need no declaration of their own: a
// path such as filter.since makes filter an object, and items[].sku makes
// items an array of objects. Declaring the object too, before or after its
// properties, only adds its description or makes it optional.
func (t *Tool) addParam(params map[string]*Param, p *Param) error {
	segs := strings.Split(p.Name, ".")
	siblings := &t.Params
	path := ""
	for i, seg := range segs {
		array := strings.HasSuffix(seg, "[]")
		seg = strings.TrimSuffix(seg, "[]")
		path = join(path, seg)
		last := i == len(segs)-1
		node, exists := params[path]
		if last && exists && node.declared {
			return &Error{Offset: p.Offset, Msg: fmt.Sprintf("parameter %q is declared twice", path)}
		}
		if last && array {
			return &Error{Offset: p.Offset, Msg: fmt.Sprintf("parameter %q: write %s []object instead of %s[]", path, path, path)}
		}
		if !exists {
			node = &Param{Name: seg, Type: Type{Kind: Object, Array: array}, Offset: p.Offset}
			params[path] = node
			*siblings = append(*siblings, node)
		}
		if !last {
			if node.Type.Kind != Object {
				return &Error{Offset: p.Offset, Msg: fmt.Sprintf("parameter %q is inside %q, which is %s, not an object", p.Name, path, node.Type)}
			}
			if array {
				node.Type.Array = true
			}
			siblings = &node.Children
			continue
		}
		if exists {
			// The object was implied by its properties; keep them.
			if p.Type.Kind != Object {
				return &Error{Offset: p.Offset, Msg: fmt.Sprintf("parameter %q has properties, so it must be object or []object, not %s", path, p.Type)}
			}
			if node.Type.Array && !p.Type.Array {
				return &Error{Offset: p.Offset, Msg: fmt.Sprintf("parameter %q is used as %s[], so declare it []object", path, path)}
			}
			node.Type, node.Optional, node.Description, node.Offset = p.Type, p.Optional, p.Description, p.Offset
			node.declared = true
			return nil
		}
		node.Type, node.Optional, node.Description = p.Type, p.Optional, p.Description
		node.declared = true
	}
	return nil
}

// checkStrict rejects what strict structured outputs cannot express: values
// of any type and objects without declared fields.
func checkStrict(params []*Param, prefix string) error {
	for _, p := range params {
		path := join(prefix, p.Name)
		switch {
		case p.Type.Kind == Any:
			return &Error{Offset: p.Offset, Msg: fmt.Sprintf("field %q: an .output field needs a type; strict structured outputs cannot hold any", path)}
		case p.Type.Kind == Object && len(p.Children) == 0:
			return &Error{Offset: p.Offset, Msg: fmt.Sprintf("field %q: declare the object's fields (%s.name ...); strict structured outputs reject free-form objects", path, path)}
		}
		if err := checkStrict(p.Children, path); err != nil {
			return err
		}
	}
	return nil
}

// inferOptional makes an undeclared object optional when none of its
// properties is required.
func inferOptional(p *Param) {
	if p.Type.Kind != Object || len(p.Children) == 0 {
		return
	}
	required := false
	for _, c := range p.Children {
		inferOptional(c)
		required = required || !c.Optional
	}
	if !p.declared {
		p.Optional = !required
	}
}

func join(path, name string) string {
	if path == "" {
		return name
	}
	return path + "." + name
}

func (t Type) String() string {
	s := ""
	switch t.Kind {
	case String:
		s = "string"
	case Int:
		s = "int"
	case Float:
		s = "float"
	case Bool:
		s = "bool"
	case Enum:
		s = "enum(" + strings.Join(t.Enum, ", ") + ")"
	case Object:
		s = "object"
	case Any:
		s = "any"
	}
	if t.Array {
		return "[]" + s
	}
	return s
}

func trimLeadingBlankLines(s string) string {
	for {
		l, rest, ok := strings.Cut(s, "\n")
		if !ok || strings.TrimSpace(l) != "" {
			return s
		}
		s = rest
	}
}

// line returns the line at src[i:] without its newline, and the start of the
// next line.
func line(src []byte, i, end int) (string, int) {
	j := bytes.IndexByte(src[i:end], '\n')
	if j < 0 {
		return strings.TrimRight(string(src[i:end]), "\r"), end
	}
	return strings.TrimRight(string(src[i:i+j]), "\r"), i + j + 1
}

// parseParam parses the text after .param: a name, an optional type, and a
// description. The type defaults to string, as it does for <!var>, and a
// trailing ? on the name or the type makes the parameter optional.
func parseParam(s string, off int) (*Param, error) {
	name, rest := s, ""
	if i := strings.IndexAny(s, " \t"); i >= 0 {
		name, rest = s[:i], strings.TrimSpace(s[i:])
	}
	if name == "" {
		return nil, &Error{Offset: off, Msg: "expected .param <name> [type] [description]"}
	}
	p := &Param{Offset: off, Type: Type{Kind: String}}
	if strings.HasSuffix(name, "?") {
		p.Optional = true
		name = strings.TrimSuffix(name, "?")
	}
	p.Name = name
	for _, part := range strings.Split(strings.ReplaceAll(name, "[]", ""), ".") {
		if !identRE.MatchString(part) {
			return nil, &Error{Offset: off, Msg: fmt.Sprintf("parameter name %q must be identifiers separated by '.'", name)}
		}
	}
	if strings.Contains(strings.ReplaceAll(name, "[].", "."), "[]") && !strings.HasSuffix(name, "[]") {
		return nil, &Error{Offset: off, Msg: fmt.Sprintf("parameter name %q: [] goes right before a '.'", name)}
	}
	// The type runs to the first space, or to the closing parenthesis of an
	// enum, so enum(a, b) may contain spaces. A first word that is not a type
	// starts the description.
	typEnd := strings.IndexAny(rest, " \t")
	if typEnd < 0 {
		typEnd = len(rest)
	}
	if open := strings.IndexByte(rest, '('); open >= 0 && open < typEnd && isEnumPrefix(rest[:open]) {
		closing := strings.IndexByte(rest, ')')
		if closing < 0 {
			return nil, &Error{Offset: off, Msg: fmt.Sprintf("parameter %q: enum is missing ')'", name)}
		}
		typEnd = closing + 1
		if typEnd < len(rest) && rest[typEnd] == '?' {
			typEnd++
		}
	}
	typ := rest[:typEnd]
	optional := strings.HasSuffix(typ, "?")
	t, err := parseType(strings.TrimSuffix(typ, "?"))
	switch {
	case err == nil:
		p.Type = t
		p.Optional = p.Optional || optional
		rest = rest[typEnd:]
	case isEnumPrefix(strings.TrimSuffix(typ, "?")) || strings.HasPrefix(typ, "enum("):
		return nil, &Error{Offset: off, Msg: fmt.Sprintf("parameter %q: %v", name, err)}
	}
	p.Description = strings.TrimSpace(rest)
	return p, nil
}

var typeNames = []string{"string", "integer", "float", "float64", "number", "bool", "boolean", "object"}

// misspelledType reports whether w is one or two edits away from a type name.
// Short names such as int and any are left out: too many words are near them.
func misspelledType(w string) (string, bool) {
	w = strings.TrimPrefix(strings.TrimSuffix(w, "?"), "[]")
	// Descriptions start with a capital; types never do.
	if len(w) < 4 || strings.ToLower(w) != w {
		return "", false
	}
	for _, typ := range typeNames {
		if d := editDistance(w, typ); d > 0 && d <= 2 && len(typ) > 4 || d == 1 {
			return typ, true
		}
	}
	return "", false
}

func editDistance(a, b string) int {
	prev := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur := make([]int, len(b)+1)
		cur[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev = cur
	}
	return prev[len(b)]
}

// IsType reports whether s, such as "[]int?" or "enum(a, b)", is a
// parameter type.
func IsType(s string) bool {
	_, err := parseType(strings.TrimSuffix(s, "?"))
	return err == nil
}

func isEnumPrefix(s string) bool {
	return s == "enum" || s == "[]enum"
}

func parseType(s string) (Type, error) {
	var t Type
	if strings.HasPrefix(s, "[]") {
		t.Array = true
		s = s[2:]
	}
	if inner, ok := strings.CutPrefix(s, "enum("); ok && strings.HasSuffix(inner, ")") {
		t.Kind = Enum
		for _, v := range strings.Split(strings.TrimSuffix(inner, ")"), ",") {
			v = strings.TrimSpace(v)
			if v == "" {
				return t, fmt.Errorf("enum %q has an empty value", s)
			}
			for _, prev := range t.Enum {
				if prev == v {
					return t, fmt.Errorf("enum %q repeats %q", s, v)
				}
			}
			t.Enum = append(t.Enum, v)
		}
		return t, nil
	}
	switch s {
	case "string":
		t.Kind = String
	case "int", "integer":
		t.Kind = Int
	case "float", "float64", "number":
		t.Kind = Float
	case "bool", "boolean":
		t.Kind = Bool
	case "object":
		t.Kind = Object
	case "any":
		t.Kind = Any
	default:
		return t, fmt.Errorf("unknown parameter type %q; want string, int, float, bool, enum(a,b), object, any, or [] of one", s)
	}
	return t, nil
}

// sqlBody returns the query that follows a .sql line: the rest of the
// section, src[start:end]. A section directive in it was meant to come
// before .sql, so it is an error rather than SQL.
func sqlBody(src []byte, start, end int, directives []string) (string, error) {
	for i := start; i < end; {
		off := i
		var l string
		l, i = line(src, i, end)
		for _, d := range directives {
			switch {
			case !strings.HasPrefix(l, d), len(l) > len(d) && isIdentByte(l[len(d)]):
				// Not this directive: SQL such as the .authentic of a
				// qualified name split across lines.
			case !hasDirective([]byte(l), d):
				// Such as .auth, or .sql:many: no SQL starts like this.
				return "", &Error{Offset: off, Msg: fmt.Sprintf("malformed %s directive in the query", d)}
			case d == ".sql":
				return "", &Error{Offset: off, Msg: "a section has one query: only one .sql line"}
			case d == ".sqlc":
				return "", &Error{Offset: off, Msg: "use .sql to write the query or .sqlc to link one, not both"}
			default:
				return "", &Error{Offset: off, Msg: fmt.Sprintf("%s must come before .sql: the lines after .sql are the query", d)}
			}
		}
	}
	sql := strings.TrimSpace(string(src[start:end]))
	if sql == "" {
		return "", &Error{Offset: start, Msg: "write the query on the lines after .sql"}
	}
	return sql, nil
}

func isIdentByte(c byte) bool {
	return c == '_' || '0' <= c && c <= '9' || 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z'
}

// schemaTypeMismatch describes how the .schema property prop, at path,
// lets the model send a value the .param p doesn't decode, or returns "".
// array is whether prop stands for p's array rather than one element, and
// nullable whether null decodes (an optional property). A property with
// neither "type" nor "enum", such as one written with anyOf, isn't checked;
// any other must constrain what it allows as the .param does: an enum's
// values, an array's items, and an object's properties and required ones.
func schemaTypeMismatch(p *Param, prop json.RawMessage, path string, array, nullable bool) string {
	var s struct {
		Type       json.RawMessage            `json:"type"`
		Items      json.RawMessage            `json:"items"`
		Properties map[string]json.RawMessage `json:"properties"`
		Required   []string                   `json:"required"`
		Enum       []json.RawMessage          `json:"enum"`
	}
	if json.Unmarshal(prop, &s) != nil {
		return path + ": a property's schema must be a JSON object"
	}
	if len(s.Type) == 0 && s.Enum == nil {
		return ""
	}
	var types []string
	if len(s.Type) > 0 {
		var one string
		if json.Unmarshal(s.Type, &one) == nil {
			types = []string{one}
		} else if json.Unmarshal(s.Type, &types) != nil {
			return path + `: "type" must be a string or a list of strings`
		}
	}
	want := map[Kind][]string{
		String: {"string"}, Enum: {"string"}, Int: {"integer"}, Float: {"number", "integer"},
		Bool: {"boolean"}, Object: {"object"},
	}[p.Type.Kind]
	if array {
		want = []string{"array"}
	}
	for _, t := range types {
		switch {
		case p.Type.Kind == Any && !array:
		case t == "null" && nullable:
		case !slices.Contains(want, t):
			declared := map[Kind]string{String: "string", Enum: "enum", Int: "int", Float: "float", Bool: "bool", Object: "object", Any: "any"}[p.Type.Kind]
			if array {
				declared = "[]" + declared
			}
			return fmt.Sprintf("%s is %s in .param, but its schema has type %q", path, declared, t)
		}
	}
	if array {
		if len(s.Items) == 0 {
			return fmt.Sprintf(`%s is an array, but its schema has no "items"`, path)
		}
		return schemaTypeMismatch(p, s.Items, path+"[]", false, false)
	}
	if p.Type.Kind == Enum {
		if len(s.Enum) == 0 {
			return fmt.Sprintf(`%s is enum(%s) in .param, but its schema has no "enum"`, path, strings.Join(p.Type.Enum, ", "))
		}
		for _, v := range s.Enum {
			var str string
			if json.Unmarshal(v, &str) != nil || !slices.Contains(p.Type.Enum, str) {
				return fmt.Sprintf("%s: enum value %s is not in .param's enum", path, v)
			}
		}
	}
	if p.Type.Kind != Object || len(p.Children) == 0 {
		return ""
	}
	// An object with declared properties decodes those only.
	var required []string
	for _, c := range p.Children {
		cp, ok := s.Properties[c.Name]
		if !ok {
			return fmt.Sprintf("%s.%s is not in its properties", path, c.Name)
		}
		if msg := schemaTypeMismatch(c, cp, path+"."+c.Name, c.Type.Array, c.Optional); msg != "" {
			return msg
		}
		if !c.Optional {
			required = append(required, c.Name)
		}
	}
	for name := range s.Properties {
		if !slices.ContainsFunc(p.Children, func(c *Param) bool { return c.Name == name }) {
			return fmt.Sprintf("property %s.%s has no .param line", path, name)
		}
	}
	got := slices.Clone(s.Required)
	slices.Sort(got)
	slices.Sort(required)
	if !slices.Equal(got, required) {
		return fmt.Sprintf("%s: required is %v, but the required .param lines are %v", path, got, required)
	}
	return ""
}

// checkSchema reports a .schema whose properties or required list don't
// match the .param lines, which decode and check the arguments, or whose
// property types let the model send what they don't decode.
func (t *Tool) checkSchema() error {
	var schema struct {
		Type       string                     `json:"type"`
		Properties map[string]json.RawMessage `json:"properties"`
		Required   []string                   `json:"required"`
	}
	fail := func(msg string) error {
		return &Error{Offset: t.SchemaOffset, Msg: ".schema: " + msg}
	}
	if err := json.Unmarshal([]byte(t.Schema), &schema); err != nil {
		return fail(err.Error())
	}
	if schema.Type != "object" {
		return fail(`the arguments are an object: "type" must be "object"`)
	}
	var params, required []string
	for _, p := range t.Params {
		params = append(params, p.Name)
		if !p.Optional {
			required = append(required, p.Name)
		}
		prop, ok := schema.Properties[p.Name]
		if !ok {
			return fail(fmt.Sprintf("parameter %s is not in its properties", p.Name))
		}
		if msg := schemaTypeMismatch(p, prop, p.Name, p.Type.Array, p.Optional); msg != "" {
			return fail(msg)
		}
	}
	for name := range schema.Properties {
		if !slices.Contains(params, name) {
			return fail(fmt.Sprintf("property %s has no .param line", name))
		}
	}
	got := slices.Clone(schema.Required)
	slices.Sort(got)
	slices.Sort(required)
	if !slices.Equal(got, required) {
		return fail(fmt.Sprintf("required is %v, but the required .param lines are %v", got, required))
	}
	return nil
}
