package gogen

import (
	"bytes"
	"fmt"
	"strconv"
	"strings"

	"github.com/omniaura/agentflow/pkg/ast"
	"github.com/omniaura/agentflow/pkg/decl"
)

// AfpatternImport is the runtime package generated pattern code imports.
const AfpatternImport = "github.com/omniaura/agentflow/runtime/afpattern"

// genPatterns generates compiled tokenizer pattern rules, typed match structs,
// parse helpers, and a file-level prompt parser constructor for every .pattern
// section in f.
func genPatterns(buf *bytes.Buffer, f ast.File, siblings []ast.SiblingTool, imports map[string]bool) error {
	if len(f.Patterns) == 0 {
		return nil
	}
	imports[AfpatternImport] = true
	imports[AfagentImport] = true

	seenIDs := make(map[string]string, len(f.Patterns))
	for _, p := range f.Patterns {
		goID := camel(p.Name)
		if prev, dup := seenIDs[goID]; dup {
			return &DeclError{Offset: p.Start, Err: fmt.Errorf("pattern %s collides with pattern %s (both generate %s)", p.Name, prev, goID)}
		}
		seenIDs[goID] = p.Name
		tool, sub, err := ast.FindTool(f.Tools, f.Agents, siblings, p.Tool)
		if err != nil {
			return &DeclError{Offset: p.ToolOffset, Err: fmt.Errorf("pattern %s: %w", p.Name, err)}
		}
		if sub != nil {
			return &DeclError{Offset: p.ToolOffset, Err: fmt.Errorf("pattern %s: .call %s must name a .tool, not an .agent", p.Name, p.Tool)}
		}
		if tool.Builtin {
			return &DeclError{Offset: p.ToolOffset, Err: fmt.Errorf("pattern %s: .call %s cannot target builtin tool", p.Name, p.Tool)}
		}

		paramsByName := make(map[string]*decl.Param, len(tool.Params))
		for _, param := range tool.Params {
			paramsByName[param.Name] = param
		}
		bound := make(map[string]decl.PatternBind, len(p.Binds))
		for _, b := range p.Binds {
			param, ok := paramsByName[b.Param]
			if !ok {
				return &DeclError{Offset: b.Offset, Err: fmt.Errorf("pattern %s: .bind parameter %q is not a parameter of tool %s", p.Name, b.Param, tool.Name)}
			}
			if param.Type.Array || (param.Type.Kind != decl.String && param.Type.Kind != decl.Enum) {
				return &DeclError{Offset: b.Offset, Err: fmt.Errorf("pattern %s: .bind parameter %q must be a string or enum parameter", p.Name, b.Param)}
			}
			if !b.Const && b.Source != "$match" && !p.HasCapture(b.Source) {
				return &DeclError{Offset: b.Offset, Err: fmt.Errorf("pattern %s: .bind %s references unknown capture %q", p.Name, b.Param, b.Source)}
			}
			if !b.Const && b.Source != "$match" && !param.Optional && !p.AllMatchesCapture(b.Source) {
				return &DeclError{Offset: b.Offset, Err: fmt.Errorf("pattern %s: required parameter %q is bound to capture %q, which is missing from at least one .match line", p.Name, b.Param, b.Source)}
			}
			bound[b.Param] = b
		}
		for _, param := range tool.Params {
			if param.Optional {
				continue
			}
			if _, ok := bound[param.Name]; !ok {
				return &DeclError{Offset: p.ToolOffset, Err: fmt.Errorf("pattern %s: missing .bind for required parameter %q of tool %s", p.Name, param.Name, tool.Name)}
			}
		}

		name := camel(p.Name)
		toolCamel := camel(tool.Name)
		argsType := toolCamel + "Args"

		fmt.Fprintf(buf, "// %sPattern is the compiled tokenizer pattern rule for %s.\n", name, p.Name)
		if p.Description != "" {
			buf.WriteString("//\n")
			for _, l := range strings.Split(p.Description, "\n") {
				fmt.Fprintf(buf, "// %s\n", strings.TrimRight(l, " \t"))
			}
		}
		fmt.Fprintf(buf, "var %sPattern = afpattern.MustCompileRule(afpattern.RuleSpec{\n", name)
		fmt.Fprintf(buf, "Name: %s,\n", strconv.Quote(p.Name))
		fmt.Fprintf(buf, "Tool: %sTool.Name,\n", toolCamel)
		if p.Description != "" {
			fmt.Fprintf(buf, "Description: %s,\n", goString(p.Description))
		}
		buf.WriteString("Patterns: []string{\n")
		for _, m := range p.Matches {
			fmt.Fprintf(buf, "%s,\n", strconv.Quote(m.Expr))
		}
		buf.WriteString("},\n")
		if len(p.Binds) > 0 {
			buf.WriteString("Binds: []afpattern.Bind{\n")
			for _, b := range p.Binds {
				if b.Const {
					fmt.Fprintf(buf, "{Param: %s, Source: %s, Const: true},\n", strconv.Quote(b.Param), strconv.Quote(b.Source))
				} else {
					fmt.Fprintf(buf, "{Param: %s, Source: %s},\n", strconv.Quote(b.Param), strconv.Quote(b.Source))
				}
			}
			buf.WriteString("},\n")
		}
		buf.WriteString("})\n\n")

		fmt.Fprintf(buf, "// %sMatch is one typed match of %s with decoded %s tool arguments.\n", name, p.Name, tool.Name)
		fmt.Fprintf(buf, "type %sMatch struct {\n", name)
		buf.WriteString("Text string\n")
		buf.WriteString("Start int\n")
		buf.WriteString("End int\n")
		buf.WriteString("Captures map[string]string\n")
		fmt.Fprintf(buf, "Args %s\n", argsType)
		buf.WriteString("}\n\n")

		fmt.Fprintf(buf, "// ToolCall converts m into an afagent.ToolCall for %s.\n", tool.Name)
		fmt.Fprintf(buf, "func (m %sMatch) ToolCall(id string) (afagent.ToolCall, error) {\n", name)
		imports["encoding/json"] = true
		buf.WriteString("b, err := json.Marshal(m.Args)\nif err != nil {\nreturn afagent.ToolCall{}, err\n}\n")
		fmt.Fprintf(buf, "return afagent.ToolCall{ID: id, Name: %sTool.Name, Arguments: string(b)}, nil\n}\n\n", toolCamel)

		fmt.Fprintf(buf, "// Parse%s scans text with %sPattern and returns all typed matches.\n", name, name)
		fmt.Fprintf(buf, "func Parse%s(text string) []%sMatch {\n", name, name)
		fmt.Fprintf(buf, "raw := %sPattern.Parse(text)\n", name)
		buf.WriteString("if len(raw) == 0 {\nreturn nil\n}\n")
		fmt.Fprintf(buf, "out := make([]%sMatch, len(raw))\n", name)
		buf.WriteString("for i, m := range raw {\n")
		fmt.Fprintf(buf, "var args %s\n", argsType)
		for _, b := range p.Binds {
			fmt.Fprintf(buf, "args.%s = m.Args[%s]\n", camel(b.Param), strconv.Quote(b.Param))
		}
		fmt.Fprintf(buf, "out[i] = %sMatch{\nText: m.Text,\nStart: m.Start,\nEnd: m.End,\nCaptures: m.Captures,\nArgs: args,\n}\n", name)
		buf.WriteString("}\nreturn out\n}\n\n")
	}

	fileCamel := camel(f.Name)
	fmt.Fprintf(buf, "// %sPatterns holds every compiled prompt pattern declared in %s.af in priority order.\n", fileCamel, f.Name)
	fmt.Fprintf(buf, "var %sPatterns = []*afpattern.Rule{\n", fileCamel)
	for _, p := range f.Patterns {
		fmt.Fprintf(buf, "%sPattern,\n", camel(p.Name))
	}
	buf.WriteString("}\n\n")

	fmt.Fprintf(buf, "// New%sPromptParser returns an afpattern.Parser compiled for %sPatterns.\n", fileCamel, fileCamel)
	fmt.Fprintf(buf, "func New%sPromptParser() *afpattern.Parser {\n", fileCamel)
	fmt.Fprintf(buf, "return afpattern.NewParser(%sPatterns...)\n}\n\n", fileCamel)
	return nil
}
