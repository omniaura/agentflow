package lsp

import (
	"bytes"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/omniaura/agentflow/pkg/ast"
	"github.com/omniaura/agentflow/pkg/decl"
	"github.com/omniaura/agentflow/pkg/format"
	"github.com/omniaura/agentflow/pkg/gen/gogen"
	"github.com/omniaura/agentflow/pkg/lint"
	"github.com/omniaura/agentflow/pkg/sqlcgo"
	"github.com/omniaura/agentflow/pkg/token"
	"github.com/omniaura/agentflow/pkg/token/kind"
	"github.com/peyton-spencer/caseconv/bytcase"
	protocol "github.com/tliron/glsp/protocol_3_16"
)

func (r Range) protocol() protocol.Range {
	return protocol.Range{
		Start: protocol.Position{Line: protocol.UInteger(r.Start.Line), Character: protocol.UInteger(r.Start.Character)},
		End:   protocol.Position{Line: protocol.UInteger(r.End.Line), Character: protocol.UInteger(r.End.Character)},
	}
}

func (d *Document) rangeOf(start, end int) Range {
	return Range{Start: d.byteOffsetToPosition(start), End: d.byteOffsetToPosition(end)}
}

// Diagnostics returns the parse errors and af lint diagnostics of the
// document, with their codes.
func (d *Document) Diagnostics() []protocol.Diagnostic {
	out := []protocol.Diagnostic{}
	for _, e := range d.Errors {
		if e.Code == "AF011" {
			continue // af lint reports declaration errors too.
		}
		out = append(out, diagnostic(e.Range, protocol.DiagnosticSeverityError, e.Code, e.Message))
	}
	// The full path, so lint finds the tools of the other .af files of
	// the document's directory.
	name := d.path()
	if name == "" {
		name = extractFilename(d.URI)
	}
	ds, err := lint.LintRead(name, d.Content, d.readSibling)
	if err != nil {
		return out
	}
	starts := lineStartOffsets(d.Content)
	for _, ld := range ds {
		if ld.Line < 1 || ld.Line > len(starts) {
			continue
		}
		start := min(len(d.Content), starts[ld.Line-1]+ld.Column-1)
		// Underline the word at the diagnostic, or the rest of its line.
		end := start
		for end < len(d.Content) && d.Content[end] != '\n' && d.Content[end] != ' ' {
			end++
		}
		if end == start {
			end = lineEnd(d.Content, start, len(d.Content))
		}
		severity := protocol.DiagnosticSeverityError
		if ld.Severity == lint.SeverityWarning {
			severity = protocol.DiagnosticSeverityWarning
		}
		out = append(out, diagnostic(d.rangeOf(start, end), severity, ld.Code, ld.Message))
	}
	return out
}

func diagnostic(r Range, severity protocol.DiagnosticSeverity, code, msg string) protocol.Diagnostic {
	src := "agentflow"
	dg := protocol.Diagnostic{Range: r.protocol(), Severity: &severity, Source: &src, Message: msg}
	if code != "" {
		dg.Code = &protocol.IntegerOrString{Value: code}
	}
	return dg
}

// lineEnd returns the offset of the first newline in src[start:end], or end.
func lineEnd(src []byte, start, end int) int {
	if i := bytes.IndexByte(src[start:end], '\n'); i >= 0 {
		return start + i
	}
	return end
}

func lineStartOffsets(src []byte) []int {
	starts := []int{0}
	for i, c := range src {
		if c == '\n' {
			starts = append(starts, i+1)
		}
	}
	return starts
}

// FormatEdits returns the edits that make the document af fmt formatted:
// none when it already is.
func (d *Document) FormatEdits() ([]protocol.TextEdit, error) {
	formatted, err := format.Format(extractFilename(d.URI), d.Content)
	if err != nil {
		return nil, err
	}
	if bytes.Equal(formatted, d.Content) {
		return []protocol.TextEdit{}, nil
	}
	return []protocol.TextEdit{{Range: d.rangeOf(0, len(d.Content)).protocol(), NewText: string(formatted)}}, nil
}

// loop is a <*path []T as alias> ... </path> block.
type loop struct {
	alias                string
	aliasStart, aliasEnd int
	// The alias is in scope from the loop's tag to its closing tag.
	start, end int
}

var aliasRE = regexp.MustCompile(`\s+as\s+([A-Za-z_][A-Za-z0-9_]*)\s*$`)

func (d *Document) loops() []loop {
	var out []loop
	toks := d.Tokens
	for i := 0; i+2 < len(toks); i++ {
		if toks[i].Kind != kind.DirectiveLoop || toks[i+1].Kind != kind.VarName {
			continue
		}
		src := string(toks[i+1].Get(d.Content))
		closeIdx := -1
		for j := i + 1; j < len(toks); j++ {
			if toks[j].Kind == kind.CloseBracket {
				closeIdx = j
				break
			}
		}
		if closeIdx < 0 {
			continue
		}
		tagText := d.Content[toks[i+1].End:toks[closeIdx].Start]
		m := aliasRE.FindSubmatchIndex(tagText)
		if m == nil {
			continue
		}
		l := loop{
			alias:      string(tagText[m[2]:m[3]]),
			aliasStart: toks[i+1].End + m[2],
			aliasEnd:   toks[i+1].End + m[3],
			start:      toks[i].Start,
			end:        len(d.Content),
		}
		for j := closeIdx; j+1 < len(toks); j++ {
			if toks[j].Kind == kind.DirectiveEnd && toks[j+1].Kind == kind.VarName && string(toks[j+1].Get(d.Content)) == src {
				l.end = toks[j+1].End
				break
			}
		}
		out = append(out, l)
	}
	return out
}

// aliasAt returns the innermost loop whose alias name is in scope at off.
func aliasAt(loops []loop, name string, off int) *loop {
	var best *loop
	for i := range loops {
		l := &loops[i]
		if l.alias == name && off >= l.start && off <= l.end && (best == nil || l.start > best.start) {
			best = l
		}
	}
	return best
}

// segmentAt returns the index and byte range of the dotted path segment of
// tok that contains off.
func segmentAt(src []byte, tok token.T, off int) (int, int, int) {
	start := tok.Start
	for i, seg := range strings.Split(string(tok.Get(src)), ".") {
		end := start + len(seg)
		if off <= end {
			return i, start, end
		}
		start = end + 1
	}
	return -1, 0, 0
}

func (d *Document) tokenAt(off int, kinds ...kind.Kind) (token.T, bool) {
	for _, t := range d.Tokens {
		if off >= t.Start && off <= t.End && slices.Contains(kinds, t.Kind) {
			return t, true
		}
	}
	return token.T{}, false
}

func (d *Document) path() string {
	u, err := url.Parse(d.URI)
	if err != nil || u.Scheme != "file" {
		return ""
	}
	return u.Path
}

func fileURI(path string) string {
	return (&url.URL{Scheme: "file", Path: path}).String()
}

// Definition returns where the symbol at pos is defined:
//   - a variable: its first typed use, or its first use; a loop alias: the
//     loop that binds it
//   - a .title or .tool name: the Go type or variable generated for it
//   - a .route query: the sqlc method that runs it
//   - a .sqlc line: the query it links, in its .sql file
func (d *Document) Definition(pos Position) []protocol.Location {
	off := d.positionToOffset(pos)
	if tok, ok := d.tokenAt(off, kind.VarName); ok {
		return d.variableDefinition(tok, off)
	}
	if tok, ok := d.tokenAt(off, kind.TitleText); ok {
		return d.goDefinition(`type ` + string(bytcase.ToCamel(tok.Get(d.Content))) + ` struct`)
	}
	if tok, ok := d.tokenAt(off, kind.Section); ok {
		sec, err := decl.ParseSection(d.Content, tok.Start, tok.End)
		if err != nil {
			return nil
		}
		if t, ok := sec.(*decl.Tool); ok && (t.SQLCFile != "" || t.SQLCQuery != "") && off >= t.SQLOffset && off <= lineEnd(d.Content, t.SQLOffset, tok.End) {
			return d.sqlcDefinition(t)
		}
		if a, ok := sec.(*decl.Agent); ok {
			if loc := d.agentToolDefinition(a, tok, off); loc != nil {
				return loc
			}
		}
		if off > lineEnd(d.Content, tok.Start, tok.End) {
			return nil
		}
		switch s := sec.(type) {
		case *decl.Tool:
			name := string(bytcase.ToCamel([]byte(strings.ReplaceAll(s.Name, "-", "_"))))
			if s.Output {
				return d.goDefinition(`var ` + name + `Schema = `)
			}
			return d.goDefinition(`var ` + name + `Tool = `)
		case *decl.Route:
			if off < s.QueryOffset {
				return nil
			}
			return d.queryDefinition(s.Query)
		case *decl.Agent:
			return d.goDefinition(`type ` + string(bytcase.ToCamel([]byte(strings.ReplaceAll(s.Name, "-", "_")))) + `Agent struct`)
		}
	}
	return nil
}

// agentToolDefinition returns where the tool named under off, on an
// agent's .tools line, is declared: in this file or another .af file of
// its directory, or both when it is declared twice. It returns nil when
// off isn't on such a name.
func (d *Document) agentToolDefinition(a *decl.Agent, sec token.T, off int) []protocol.Location {
	start := strings.LastIndexByte(string(d.Content[:off]), '\n') + 1
	end := lineEnd(d.Content, start, sec.End)
	line := string(d.Content[start:end])
	if !strings.HasPrefix(line, ".tools ") && !strings.HasPrefix(line, ".tools\t") {
		return nil
	}
	isName := func(c byte) bool {
		return c == '_' || c == '-' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
	}
	i, j := off-start, off-start
	for i > len(".tools") && isName(line[i-1]) {
		i--
	}
	for j < len(line) && isName(line[j]) {
		j++
	}
	name := line[i:j]
	if name == "" || i <= len(".tools") {
		return nil
	}
	f, err := decl.Parse(d.Content)
	if err != nil {
		return nil
	}
	// Every declaration: a name declared twice in the package is an error
	// lint reports, and the editor lets the user pick the one to fix.
	var locs []protocol.Location
	for _, t := range f.Tools {
		if t.Name == name {
			pos := offsetToPosition(d.Content, t.Start)
			locs = append(locs, protocol.Location{URI: d.URI, Range: Range{Start: pos, End: pos}.protocol()})
		}
	}
	// .tools may name another agent, run as a subagent.
	for _, sub := range f.Agents {
		if sub.Name == name {
			pos := offsetToPosition(d.Content, sub.Start)
			locs = append(locs, protocol.Location{URI: d.URI, Range: Range{Start: pos, End: pos}.protocol()})
		}
	}
	if p := d.path(); p != "" {
		for _, sib := range ast.SiblingToolsRead(p, d.readSibling) {
			if sib.Name() != name {
				continue
			}
			pos := offsetToPosition(sib.Src, sib.Start())
			locs = append(locs, protocol.Location{URI: fileURI(sib.Path), Range: Range{Start: pos, End: pos}.protocol()})
		}
	}
	return locs
}

func (d *Document) variableDefinition(tok token.T, off int) []protocol.Location {
	seg, segStart, segEnd := segmentAt(d.Content, tok, off)
	if seg < 0 {
		return nil
	}
	segs := strings.Split(string(tok.Get(d.Content)), ".")
	if seg == 0 {
		if l := aliasAt(d.loops(), segs[0], tok.Start); l != nil {
			return []protocol.Location{{URI: d.URI, Range: d.rangeOf(l.aliasStart, l.aliasEnd).protocol()}}
		}
	}
	prefix := strings.Join(segs[:seg+1], ".")
	var first *token.T
	for i, t := range d.Tokens {
		if t.Kind != kind.VarName {
			continue
		}
		p := string(t.Get(d.Content))
		if p != prefix && !strings.HasPrefix(p, prefix+".") {
			continue
		}
		if first == nil {
			first = &d.Tokens[i]
		}
		if p == prefix && i+2 < len(d.Tokens) && d.Tokens[i+1].Kind == kind.Whitespace && d.Tokens[i+2].Kind == kind.TypeName {
			first = &d.Tokens[i]
			break
		}
	}
	if first == nil {
		first = &tok
	}
	start := first.Start + (segStart - tok.Start)
	return []protocol.Location{{URI: d.URI, Range: d.rangeOf(start, start+(segEnd-segStart)).protocol()}}
}

// goDefinition finds the line starting with prefix in the generated
// _af.go next to the document.
func (d *Document) goDefinition(prefix string) []protocol.Location {
	p := d.path()
	if p == "" {
		return nil
	}
	gen := strings.TrimSuffix(p, ".af") + "_af.go"
	b, err := os.ReadFile(gen)
	if err != nil {
		return nil
	}
	for i, line := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(line, prefix) {
			name := strings.Fields(prefix)[1]
			col := strings.Index(line, name)
			return []protocol.Location{{URI: fileURI(gen), Range: Range{Start: Position{Line: i, Character: col}, End: Position{Line: i, Character: col + len(name)}}.protocol()}}
		}
	}
	return nil
}

func (d *Document) queryDefinition(query string) []protocol.Location {
	p := d.path()
	if p == "" {
		return nil
	}
	repo, err := sqlcgo.Find(filepath.Dir(p))
	if err != nil {
		return nil
	}
	_, q, err := repo.Lookup(query)
	if err != nil || q.File == "" {
		return nil
	}
	line := max(0, q.Line-1)
	return []protocol.Location{{URI: fileURI(q.File), Range: Range{Start: Position{Line: line}, End: Position{Line: line}}.protocol()}}
}

// sqlcDefinition finds the query a tool's .sqlc line links: the query it
// names, or the one af gen picks from its file. When none matches, it opens
// the file at the top, to show the queries there; the diagnostic on the
// line reports the problem.
func (d *Document) sqlcDefinition(t *decl.Tool) []protocol.Location {
	if t.SQLCFile == "" {
		return d.queryDefinition(t.SQLCQuery)
	}
	p := d.path()
	if p == "" {
		return nil
	}
	file := t.SQLCFile
	if !filepath.IsAbs(file) {
		file = filepath.Join(filepath.Dir(p), file)
	}
	src, err := os.ReadFile(file)
	if err != nil {
		return nil
	}
	decls := sqlcgo.QueryDecls(src)
	at := 0
	for i, q := range decls {
		if q.Name == t.SQLCQuery || t.SQLCQuery == "" && (len(decls) == 1 || q.Name == string(bytcase.ToCamel([]byte(strings.ReplaceAll(t.Name, "-", "_"))))) {
			at = decls[i].Offset
			break
		}
	}
	line := bytes.Count(src[:at], []byte("\n"))
	return []protocol.Location{{URI: fileURI(file), Range: Range{Start: Position{Line: line}, End: Position{Line: line}}.protocol()}}
}

var identRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// ErrNoSymbol means there is nothing to rename at a position.
var ErrNoSymbol = errors.New("no variable or loop alias here")

// Rename renames the path segment of the variable at pos, everywhere it
// appears with the same prefix, or the loop alias at pos within its loop.
func (d *Document) Rename(pos Position, newName string) (*protocol.WorkspaceEdit, error) {
	if !identRE.MatchString(newName) {
		return nil, fmt.Errorf("%q is not an identifier", newName)
	}
	off := d.positionToOffset(pos)
	loops := d.loops()
	var target *loop
	var prefix []string
	seg := 0
	if tok, ok := d.tokenAt(off, kind.VarName); ok {
		var segStart int
		seg, segStart, _ = segmentAt(d.Content, tok, off)
		segs := strings.Split(string(tok.Get(d.Content)), ".")
		if seg < 0 {
			return nil, ErrNoSymbol
		}
		_ = segStart
		if seg == 0 {
			target = aliasAt(loops, segs[0], tok.Start)
		}
		prefix = segs[:seg+1]
	} else {
		for i := range loops {
			if off >= loops[i].aliasStart && off <= loops[i].aliasEnd {
				target = &loops[i]
			}
		}
		if target == nil {
			return nil, ErrNoSymbol
		}
	}

	var edits []protocol.TextEdit
	replace := func(start, end int) {
		edits = append(edits, protocol.TextEdit{Range: d.rangeOf(start, end).protocol(), NewText: newName})
	}
	if target != nil {
		replace(target.aliasStart, target.aliasEnd)
	}
	for _, t := range d.Tokens {
		if t.Kind != kind.VarName {
			continue
		}
		segs := strings.Split(string(t.Get(d.Content)), ".")
		bound := aliasAt(loops, segs[0], t.Start)
		if target != nil {
			if bound != target {
				continue
			}
			replace(t.Start, t.Start+len(segs[0]))
			continue
		}
		// A path whose head is a loop alias names the alias, not the
		// variable being renamed.
		if bound != nil || len(segs) <= seg || !slices.Equal(segs[:seg+1], prefix) {
			continue
		}
		start := t.Start + len(strings.Join(segs[:seg], "."))
		if seg > 0 {
			start++
		}
		replace(start, start+len(segs[seg]))
	}
	return &protocol.WorkspaceEdit{Changes: map[protocol.DocumentUri][]protocol.TextEdit{d.URI: edits}}, nil
}

// SectionSymbols returns a symbol per .tool and .route section.
func (d *Document) SectionSymbols() []protocol.DocumentSymbol {
	var out []protocol.DocumentSymbol
	for _, t := range d.Tokens {
		if t.Kind != kind.Section {
			continue
		}
		sec, err := decl.ParseSection(d.Content, t.Start, t.End)
		if err != nil {
			continue
		}
		header := lineEnd(d.Content, t.Start, t.End)
		sym := protocol.DocumentSymbol{
			Range:          d.rangeOf(t.Start, len(bytes.TrimRight(d.Content[:t.End], " \t\r\n"))).protocol(),
			SelectionRange: d.rangeOf(t.Start, header).protocol(),
		}
		switch s := sec.(type) {
		case *decl.Tool:
			sym.Name, sym.Kind = s.Name, protocol.SymbolKindFunction
			detail := "tool"
			if s.Output {
				sym.Kind, detail = protocol.SymbolKindStruct, "output"
			}
			sym.Detail = &detail
			for _, p := range s.Params {
				sym.Children = append(sym.Children, paramSymbol(d, p))
			}
		case *decl.Route:
			sym.Name, sym.Kind = s.Method+" "+s.Path, protocol.SymbolKindMethod
			detail := "route → " + s.Query
			sym.Detail = &detail
		case *decl.Agent:
			sym.Name, sym.Kind = s.Name, protocol.SymbolKindClass
			detail := "agent"
			if s.Tools != nil {
				detail += " → " + strings.Join(s.Tools, ", ")
			}
			if s.Returns != "" {
				detail += " ⇒ " + s.Returns
			}
			if s.ServePath != "" {
				detail += " @ " + s.ServeMethod + " " + s.ServePath
			}
			sym.Detail = &detail
		}
		out = append(out, sym)
	}
	return out
}

func paramSymbol(d *Document, p *decl.Param) protocol.DocumentSymbol {
	lineEnd := lineEnd(d.Content, p.Offset, len(d.Content))
	detail := p.Type.String()
	if p.Optional {
		detail += "?"
	}
	sym := protocol.DocumentSymbol{
		Name: p.Name, Detail: &detail, Kind: protocol.SymbolKindField,
		Range: d.rangeOf(p.Offset, lineEnd).protocol(), SelectionRange: d.rangeOf(p.Offset, lineEnd).protocol(),
	}
	for _, c := range p.Children {
		sym.Children = append(sym.Children, paramSymbol(d, c))
	}
	return sym
}

// sectionDirectiveAt returns the directive that opened the declaration
// section containing off, such as ".tool", or "" outside sections. It reads
// the header, so it works while the section does not parse yet.
func (d *Document) sectionDirectiveAt(off int) string {
	for _, t := range d.Tokens {
		if t.Kind == kind.Section && off >= t.Start && off <= t.End {
			for _, dir := range decl.SectionDirectives {
				if bytes.HasPrefix(d.Content[t.Start:], []byte(dir)) {
					return dir
				}
			}
		}
	}
	return ""
}

// queryAt describes the section containing off: whether off is past its
// .sql line, inside the query, and the kind of query it runs, from .sql
// or sqlc's output, or "" when that isn't known.
func (d *Document) queryAt(off int) (qk sqlcgo.Kind, inSQL bool) {
	for _, t := range d.Tokens {
		if t.Kind != kind.Section || off < t.Start || off > t.End {
			continue
		}
		for i := t.Start; i < t.End; {
			end := lineEnd(d.Content, i, t.End)
			fields := strings.Fields(string(d.Content[i:end]))
			if len(fields) > 0 && fields[0] == ".sql" {
				inSQL = inSQL || off > end
				// A kind .sql takes; a typo leaves it unknown.
				if len(fields) > 1 && slices.Contains(decl.SQLKinds, fields[1]) {
					qk = sqlcgo.Kind(fields[1])
				}
			}
			i = end + 1
		}
		if qk != "" {
			return qk, inSQL
		}
		// A route names its query in its header.
		header := strings.Fields(string(d.Content[t.Start:lineEnd(d.Content, t.Start, t.End)]))
		p := d.path()
		if len(header) < 4 || header[0] != ".route" || p == "" {
			return "", inSQL
		}
		if repo, err := sqlcgo.Find(filepath.Dir(p)); err == nil {
			if _, q, err := repo.Lookup(header[3]); err == nil {
				qk = q.Kind
			}
		}
		return qk, inSQL
	}
	return "", false
}

var paramTypeRE = regexp.MustCompile(`^\.(?:param|field)\s+[A-Za-z_][A-Za-z0-9_.\[\]]*\??\s+\S*$`)

// directiveCompletions suggests directives at the start of a line, and
// types after a .param name.
// toolsListRE matches a .tools line up to a name being typed.
var toolsListRE = regexp.MustCompile(`^\.tools[ \t]+([\w-]+[ \t]*,[ \t]*)*[\w-]*$`)

// toolNameCompletions offers the tools an agent's .tools may name: the
// file's own and those of the other .af files of its directory, less the
// ones already listed.
func (d *Document) toolNameCompletions(off int, beforeCursor []byte) []CompletionItem {
	listed := map[string]bool{}
	for _, n := range strings.Split(strings.TrimPrefix(string(beforeCursor), ".tools"), ",") {
		listed[strings.TrimSpace(n)] = true
	}
	var items []CompletionItem
	add := func(name, description, detail string) {
		if listed[name] {
			return
		}
		listed[name] = true
		items = append(items, CompletionItem{Label: name, Kind: protocol.CompletionItemKindFunction, Detail: detail, Documentation: strings.TrimSpace(description)})
	}
	// A declaration named coding, even the agent being edited, takes the
	// name from the shorthand.
	declaredCoding := false
	if f, err := decl.Parse(d.Content); err == nil {
		for _, t := range f.Tools {
			add(t.Name, t.Description, "tool in this file")
			declaredCoding = declaredCoding || t.Name == decl.CodingShorthand
		}
		// Other agents run as subagents; an agent can't call itself.
		for _, a := range f.Agents {
			declaredCoding = declaredCoding || a.Name == decl.CodingShorthand
			if off < a.Start || off > a.End {
				add(a.Name, a.Description, "agent in this file")
			}
		}
	}
	if p := d.path(); p != "" {
		for _, sib := range ast.SiblingToolsRead(p, d.readSibling) {
			kind := "tool"
			description := ""
			if sib.Agent != nil {
				kind, description = "agent", sib.Agent.Description
			} else if sib.Tool != nil {
				description = sib.Tool.Description
			} else {
				continue
			}
			add(sib.Name(), description, kind+" in "+filepath.Base(sib.Path))
			declaredCoding = declaredCoding || sib.Name() == decl.CodingShorthand
		}
	}
	// The built-ins, unless the package names something so. A toolset has
	// no agent Messenger, so it may list only the workspace and coding ones.
	builtins := slices.Concat(decl.MessagingBuiltins, decl.WorkspaceBuiltins, decl.CodingBuiltins)
	needs := "needs .computer"
	if d.sectionDirectiveAt(off) == ".toolset" {
		builtins = slices.Concat(decl.WorkspaceBuiltins, decl.CodingBuiltins)
		needs = "runs on the context's computer"
	}
	for _, name := range builtins {
		detail := "built-in tool"
		if slices.Contains(decl.CodingBuiltins, name) {
			detail = "built-in coding tool (" + needs + ")"
		}
		add(name, decl.Builtins[name].Description, detail)
	}
	if !declaredCoding {
		add(decl.CodingShorthand, codingHover, "every coding built-in ("+needs+")")
	}
	return items
}

func (d *Document) directiveCompletions(pos Position, beforeCursor []byte) []CompletionItem {
	var items []CompletionItem
	if sec := d.sectionDirectiveAt(d.positionToOffset(pos)); paramTypeRE.Match(beforeCursor) && (sec == ".tool" || sec == ".output") {
		types := []string{"string", "int", "float", "bool", "enum()", "object", "any", "[]string", "[]int", "[]object"}
		if sec == ".output" {
			// Strict outputs have no free-form values.
			types = slices.DeleteFunc(types, func(t string) bool { return t == "any" || t == "object" || t == "[]object" })
		}
		for _, typ := range types {
			items = append(items, CompletionItem{Label: typ, Kind: protocol.CompletionItemKindTypeParameter, Detail: "parameter type"})
		}
		return items
	}
	if sec := d.sectionDirectiveAt(d.positionToOffset(pos)); (sec == ".agent" || sec == ".toolset") && toolsListRE.Match(beforeCursor) {
		return d.toolNameCompletions(d.positionToOffset(pos), beforeCursor)
	}
	trimmed := bytes.TrimSpace(beforeCursor)
	if len(beforeCursor) != len(trimmed) || (len(trimmed) > 0 && trimmed[0] != '.') || bytes.ContainsAny(trimmed, " \t") {
		return nil
	}
	add := func(label, detail string) {
		items = append(items, CompletionItem{Label: label, Kind: protocol.CompletionItemKindKeyword, Detail: detail, InsertText: label + " "})
	}
	// The line start is inside the section the line would continue.
	lineStart := d.positionToOffset(Position{Line: pos.Line})
	switch d.sectionDirectiveAt(max(0, lineStart-1)) {
	case ".tool":
		add(".param", "tool parameter: .param name [type] [description]")
		add(".maxbytes", "cap the tool's arguments")
		add(".auth", "query arguments read from the caller, not the model")
		add(".sql", "implement the tool with a sqlc query: .sql :one|:many|:exec|:execrows")
		add(".sqlc", "run a query sqlc reads: .sqlc queries/notes.sql [ListNotes], or .sqlc ListNotes")
		add(".empty", "what the model is told when the query finds no row: .empty message")
		add(".schema", "show the model this JSON Schema exactly as written, over the following lines until it is whole; .param lines still check the arguments")
	case ".agent":
		add(".system", "the system prompt's title, or none for a runtime System string (default: the file's only prompt)")
		add(".tools", "the tools it may call, from any .af file of the directory (default: every tool in this file)")
		add(".maxturns", "bound the model calls of a run")
		add(".maxcalls", "bound the tool calls of a run; then the model answers without tools")
		add(".loopbreak", "break repeated identical single-tool call loops after N turns")
		add(".omittools", "clear Request.Tools on no-tool synthesis turns")
		add(".watchdog", "cancel stalled streams: .watchdog <first_chunk> <stall> (e.g. 90s 120s)")
		add(".compact", "enable mid-turn tool-history compaction: .compact [keep_rounds]")
		add(".budget", "enable pre-turn context budgeting: .budget <compact_ratio> <synthesis_ratio>")
		add(".proactive", "enable background snapshot folding: .proactive <start> <blocking> [min_yield]")
		add(".recover", "enable one-shot emergency compaction and provider context-overflow recovery")
		add(".workspace", "share a bounded workspace with its subagent tasks, each in /tasks/<n>/: .workspace [max_bytes [max_files]] (e.g. 4MiB 256)")
		add(".maxtasks", "run up to N subagent tasks of a turn at once")
		add(".computer", "give it a Computer its coding tools (read, write, edit, bash, ls, grep, glob) run on: .computer (the host sets it) or .computer virtual [size [files]]")
		add(".returns", "the .output its final answer must be (default: text)")
		add(".serve", "serve it over HTTP: .serve POST /path")
	case ".toolset":
		add(".tools", "its tools: tools, agents run as tasks, read_file and list_files, and the coding tools")
	case ".output":
		add(".field", "output field: .field name [type] [description]")
		add(".maxbytes", "cap the output's size")
	case ".route":
		qk, inSQL := d.queryAt(d.positionToOffset(pos))
		if inSQL {
			// The rest of the section is SQL.
			break
		}
		add(".auth", "arguments read from the caller")
		add(".bind", "read an argument from a request field of another name: .bind id = memory_id")
		add(".public", "serve without authentication")
		add(".status", "success status code")
		add(".maxbytes", "cap the request body")
		add(".prepare", "normalize, default or check the arguments before the query, with a func of this package: .prepare tidyNote")
		// Offer what applies to the query's kind, when it's known.
		if qk == "" || qk == sqlcgo.One || qk == sqlcgo.ExecRows {
			add(".empty", "when the query finds no row: an error, .empty [4xx] message (default 404), or a success, .empty 200 {...} | .empty 200 fn | .empty 204")
		}
		if qk == "" || qk == sqlcgo.One || qk == sqlcgo.Many {
			add(".wrap", "respond with the result in an object: .wrap todos for {\"todos\": [...]}")
			add(".map", "turn each row into the response with a func of this package: .map todoCard")
			add(".cache", "Cache-Control: .cache 5m, or a value such as .cache no-cache (default no-store when authenticated)")
		}
		add(".sql", "write the query here: .sql :one|:many|:exec|:execrows, then the SQL")
	}
	add(".title", "start a prompt")
	add(".tool", "declare an LLM tool: .tool name")
	add(".route", "serve a sqlc query: .route METHOD /path Query")
	add(".output", "declare a structured output: .output name")
	add(".agent", "declare a tool-calling agent: .agent name")
	add(".toolset", "declare tools a host's own loop runs without an agent, with a generated dispatcher: .toolset name")
	return items
}

// mapCall describes how route s, of the .af file at path, calls its .map
// func, as its signature in the package says.
func mapCall(path string, s *decl.Route, q *sqlcgo.Query) string {
	f := gogen.MapFunc{Params: []string{"row"}}
	funcs, err := routeFuncs(path, &decl.Route{Map: s.Map, MapOffset: s.MapOffset})
	switch {
	case err != nil:
		return s.Map + " (" + err.Error() + ")"
	case funcs.Unread:
		return s.Map + " (its signature can't be read now)"
	}
	if fn, ok := funcs.Map[s.Map]; ok {
		f = fn.For(q.Result.Expr)
	}
	var args []string
	for _, p := range f.Params {
		args = append(args, map[string]string{"row": "row", "rows": "rows", "caller": "caller", "ctx": "ctx", "request": "r"}[p])
	}
	call := s.Map + "(" + strings.Join(args, ", ") + ")"
	if q.Kind == sqlcgo.Many && slices.Contains(f.Params, "row") {
		return "[" + call + " for each row]"
	}
	return call
}

// routeFuncs reads the Go funcs route r of the .af file at path calls. A
// hover passes a route holding only the directive it describes, so another
// directive's mistake doesn't show in its place.
func routeFuncs(path string, r *decl.Route) (gogen.RouteFuncs, error) {
	return gogen.ReadRouteFuncs(path, strings.TrimSuffix(path, ".af")+"_af.go", ast.File{Routes: []*decl.Route{r}})
}

// prepareCall describes how route s, of the .af file at path, calls its
// .prepare func.
func prepareCall(path string, s *decl.Route) string {
	f := gogen.PrepareFunc{Params: []string{"args"}}
	funcs, err := routeFuncs(path, &decl.Route{Prepare: s.Prepare, PrepareOffset: s.PrepareOffset})
	switch {
	case err != nil:
		return s.Prepare + " (" + err.Error() + ")"
	case funcs.Unread:
		return s.Prepare + " (its signature can't be read now)"
	}
	if fn, ok := funcs.Prepare[s.Prepare]; ok {
		f = fn
	}
	var args []string
	for _, p := range f.Params {
		args = append(args, map[string]string{"args": "&arg", "caller": "caller", "ctx": "ctx", "request": "r"}[p])
	}
	return s.Prepare + "(" + strings.Join(args, ", ") + ")"
}

// SectionHover describes the .tool or .route header at pos in Markdown:
// a tool's parameters, or how a route binds its query's arguments.
func (d *Document) SectionHover(pos Position) string {
	off := d.positionToOffset(pos)
	tok, ok := d.tokenAt(off, kind.Section)
	if !ok {
		return ""
	}
	header := lineEnd(d.Content, tok.Start, tok.End)
	if off > header {
		return ""
	}
	sec, err := decl.ParseSection(d.Content, tok.Start, tok.End)
	if err != nil {
		return ""
	}
	var b strings.Builder
	switch s := sec.(type) {
	case *decl.Agent:
		d.agentHover(&b, s)
	case *decl.Toolset:
		fmt.Fprintf(&b, "**toolset %s**\n\n", s.Name)
		if l := strings.TrimSpace(s.Description); l != "" {
			first, _, _ := strings.Cut(l, "\n")
			b.WriteString(first + "\n\n")
		}
		fmt.Fprintf(&b, "- tools: `%s`\n- generates `%sToolsetSpecs` and `%sDispatcher`\n", strings.Join(s.Tools, "`, `"), camelName(s.Name), camelName(s.Name))
	case *decl.Tool:
		what := "tool"
		if s.Output {
			what = "output"
		}
		fmt.Fprintf(&b, "**%s %s**\n\n", what, s.Name)
		var walk func(indent string, ps []*decl.Param)
		walk = func(indent string, ps []*decl.Param) {
			for _, p := range ps {
				opt := ""
				if p.Optional {
					opt = "?"
				}
				fmt.Fprintf(&b, "%s- `%s%s` %s", indent, p.Name, opt, p.Type)
				if p.Description != "" {
					b.WriteString(": " + p.Description)
				}
				b.WriteString("\n")
				walk(indent+"  ", p.Children)
			}
		}
		walk("", s.Params)
		if len(s.Params) == 0 {
			b.WriteString("Nothing declared.\n")
		}
	case *decl.Route:
		fmt.Fprintf(&b, "**%s %s** → `%s`\n\n", s.Method, s.Path, s.Query)
		p := d.path()
		if p == "" {
			break
		}
		repo, err := sqlcgo.Find(filepath.Dir(p))
		if err != nil {
			fmt.Fprintf(&b, "%v\n", err)
			break
		}
		pkg, q, err := repo.Lookup(s.Query)
		if err != nil {
			fmt.Fprintf(&b, "%v\n", err)
			break
		}
		bindings, err := gogen.Bind(s, pkg, q)
		if err != nil {
			fmt.Fprintf(&b, "%v\n", err)
			break
		}
		fmt.Fprintf(&b, "`%s.%s` is `%s`.\n\n", pkg.Name, q.Name, q.Kind)
		for _, bd := range bindings {
			from := map[string]string{"path": "path", "auth": "caller", "query": "query string", "body": "JSON body"}[bd.Source]
			if bd.Name != bd.Arg.JSON && bd.Source != "auth" {
				from += " `" + bd.Name + "`"
			}
			fmt.Fprintf(&b, "- `%s` %s ← %s\n", bd.Arg.JSON, bd.Arg.Type.Expr, from)
		}
		if !s.Public {
			b.WriteString("\nRequires authentication.\n")
		}
		if s.Prepare != "" {
			fmt.Fprintf(&b, "\nPrepares the arguments with `%s` before the query.\n", prepareCall(p, s))
		}
		if q.Kind == sqlcgo.One || q.Kind == sqlcgo.Many {
			v := "row"
			if q.Kind == sqlcgo.Many {
				v = "rows"
			}
			if s.Map != "" {
				v = mapCall(p, s, q)
			}
			if s.Wrap != "" {
				v = fmt.Sprintf("{%q: %s}", s.Wrap, v)
			}
			if s.Map != "" || s.Wrap != "" {
				fmt.Fprintf(&b, "\nResponds `%s`.\n", v)
			}
		}
		if cc := s.CacheControl(); cc != "" && (q.Kind == sqlcgo.One || q.Kind == sqlcgo.Many) {
			fmt.Fprintf(&b, "\n`Cache-Control: %s`.\n", cc)
			if v := s.Vary(); v != "" {
				fmt.Fprintf(&b, "`Vary: %s`.\n", v)
			}
		}
		if e := s.Empty; e != nil && (q.Kind == sqlcgo.One || q.Kind == sqlcgo.ExecRows) {
			switch {
			case e.Func != "":
				fmt.Fprintf(&b, "\nNo row: %d `%s`.\n", e.Status, e.Func+"(...)")
			case e.Body != "":
				fmt.Fprintf(&b, "\nNo row: %d `%s`.\n", e.Status, e.Body)
			case e.OK():
				fmt.Fprintf(&b, "\nNo row: %d.\n", e.Status)
			default:
				fmt.Fprintf(&b, "\nNo row: %d %q.\n", e.Status, e.Msg)
			}
		}
	}
	return b.String()
}

// agentHover describes an agent: its tools, which of them run as subagent
// tasks, and its workspace.
func (d *Document) agentHover(b *strings.Builder, a *decl.Agent) {
	fmt.Fprintf(b, "**agent %s**\n\n", a.Name)
	if l := strings.TrimSpace(a.Description); l != "" {
		first, _, _ := strings.Cut(l, "\n")
		b.WriteString(first + "\n\n")
	}
	if a.Tools == nil {
		b.WriteString("- tools: every tool in this file\n")
	} else if f, err := decl.Parse(d.Content); err == nil {
		var siblings []ast.SiblingTool
		if p := d.path(); p != "" {
			siblings = ast.SiblingToolsRead(p, d.readSibling)
		}
		var tools, tasks []string
		for _, name := range ast.ToolNames(f.Tools, f.Agents, siblings, a.Tools) {
			t, sub, err := ast.FindTool(f.Tools, f.Agents, siblings, name)
			switch {
			case err != nil:
				tools = append(tools, "`"+name+"` (unknown)")
			case sub != nil:
				tasks = append(tasks, "`"+name+"`")
			case t.Builtin:
				tools = append(tools, "`"+name+"` (built-in)")
			default:
				tools = append(tools, "`"+name+"`")
			}
		}
		if len(tools) > 0 {
			fmt.Fprintf(b, "- tools: %s\n", strings.Join(tools, ", "))
		}
		if len(tasks) > 0 {
			fmt.Fprintf(b, "- subagents, run as tasks: %s\n", strings.Join(tasks, ", "))
		}
	}
	if a.Workspace {
		limits := "default limits"
		if a.WorkspaceBytes > 0 || a.WorkspaceFiles > 0 {
			var parts []string
			if a.WorkspaceBytes > 0 {
				parts = append(parts, fmt.Sprintf("%d bytes", a.WorkspaceBytes))
			}
			if a.WorkspaceFiles > 0 {
				parts = append(parts, fmt.Sprintf("%d files", a.WorkspaceFiles))
			}
			limits = strings.Join(parts, ", ")
		}
		fmt.Fprintf(b, "- workspace: in memory unless the host sets `Workspace` (%s); each task gets `/tasks/<n>/`\n", limits)
	}
	if a.MaxTasks > 0 {
		fmt.Fprintf(b, "- at most %d tasks at once\n", a.MaxTasks)
	}
	if a.Computer {
		b.WriteString("- " + computerSummary(a) + "\n")
	}
}

// codingHover describes the coding shorthand of .tools.
const codingHover = "Every coding built-in: `read`, `write`, `edit`, `bash`, `ls`, `grep` and `glob`. They run on an agent's `Computer` (`.computer`), or in a toolset on the context's computer; `bash` is offered only when it is an `afcomputer.Shell`. A tool the package declares with one of these names wins."

// computerSummary describes an agent's .computer.
func computerSummary(a *decl.Agent) string {
	if !a.ComputerVirtual {
		return "computer: the host sets `Computer` (or the calling agent's is used); without one, `Run` fails"
	}
	limits := "default limits"
	var parts []string
	if a.ComputerBytes > 0 {
		parts = append(parts, fmt.Sprintf("%d bytes", a.ComputerBytes))
	}
	if a.ComputerFiles > 0 {
		parts = append(parts, fmt.Sprintf("%d files", a.ComputerFiles))
	}
	if len(parts) > 0 {
		limits = strings.Join(parts, ", ")
	}
	return fmt.Sprintf("computer: the host's `Computer`, or a virtual caller's, or else in memory (`afcomputer.Virtual`, %s, no shell); never a caller's real computer", limits)
}

// DirectiveHover describes what is at pos on an agent's or toolset's
// directive line: a built-in tool or the coding shorthand named in .tools,
// or the .computer directive.
func (d *Document) DirectiveHover(pos Position) string {
	off := d.positionToOffset(pos)
	sec := d.sectionDirectiveAt(off)
	if sec != ".agent" && sec != ".toolset" {
		return ""
	}
	start := off
	for start > 0 && d.Content[start-1] != '\n' {
		start--
	}
	end := lineEnd(d.Content, start, len(d.Content))
	line := string(d.Content[start:end])
	word := func() string {
		i, j := off-start, off-start
		isName := func(c byte) bool {
			return c == '_' || c == '-' || c == '.' || '0' <= c && c <= '9' || 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z'
		}
		for i > 0 && isName(line[i-1]) {
			i--
		}
		for j < len(line) && isName(line[j]) {
			j++
		}
		return line[i:j]
	}()
	switch {
	case word == ".computer" && sec == ".agent" && strings.HasPrefix(line, ".computer"):
		return "**.computer**\n\nGives the agent a `Computer afcomputer.Computer` field, the machine its coding tools (`read`, `write`, `edit`, `bash`, `ls`, `grep`, `glob`) run on.\n\n- `.computer`: the host sets `Computer`, such as `afcomputer.Local(dir, opts)` or its own sandbox; a subagent uses its caller's when the host leaves it nil, and `Run` fails without one.\n- `.computer virtual [size [files]]`: the host's `Computer`, or a caller's when that is virtual too, or else an in-memory computer with no shell (`afcomputer.Virtual`); never a caller's real computer.\n\n`bash` is offered only when the computer is an `afcomputer.Shell`."
	case !hasToolsDirective(line) || strings.HasPrefix(word, "."):
		return ""
	}
	f, err := decl.Parse(d.Content)
	if err != nil {
		return ""
	}
	var siblings []ast.SiblingTool
	if p := d.path(); p != "" {
		siblings = ast.SiblingToolsRead(p, d.readSibling)
	}
	// Where a toolset's coding tools run.
	where := "Runs on the agent's `Computer`; the agent needs `.computer`."
	if sec == ".toolset" {
		where = "In a toolset it runs on the computer the host puts in the context (`afcomputer.WithComputer`)."
	}
	if word == decl.CodingShorthand && len(ast.ToolNames(f.Tools, f.Agents, siblings, []string{word})) > 1 {
		// Not a declaration named coding: the shorthand.
		return "**coding** (built-in shorthand)\n\nEvery coding built-in: `read`, `write`, `edit`, `bash`, `ls`, `grep` and `glob`. A tool the package declares with one of these names wins.\n\n" + where
	}
	t, sub, err := ast.FindTool(f.Tools, f.Agents, siblings, word)
	if err != nil || sub != nil || !t.Builtin {
		return ""
	}
	md := fmt.Sprintf("**%s** (built-in tool)\n\n%s", t.Name, t.Description)
	if slices.Contains(decl.CodingBuiltins, t.Name) {
		md += "\n\n" + where
	}
	return md
}

// hasToolsDirective reports whether line is a .tools directive, not, say,
// a .toolset header.
func hasToolsDirective(line string) bool {
	rest, ok := strings.CutPrefix(strings.TrimSpace(line), ".tools")
	return ok && (rest == "" || rest[0] == ' ' || rest[0] == '\t')
}

// camelName is the Go name generated code gives a section's name.
func camelName(s string) string {
	return string(bytcase.ToCamel([]byte(strings.ReplaceAll(s, "-", "_"))))
}
