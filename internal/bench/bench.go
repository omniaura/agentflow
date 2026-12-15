// Package bench previews AgentFlow templates without building or running user code.
package bench

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/omniaura/agentflow/pkg/ast"
	"github.com/omniaura/agentflow/pkg/gen/gogen"
	"github.com/omniaura/agentflow/pkg/token/coarse"
	"github.com/peyton-spencer/caseconv"
)

const MaxBytes = 64 << 10

type Request struct{ Source, Values string }
type Result struct {
	Titles     []string
	Highlights [][2]string
	Sample     string
	Code       string
	Docs       []string
	Output     string
	Error      string
}

func Evaluate(in Request) Result { return EvaluateProject(in, "", nil) }

// EvaluateProject resolves same-directory bindings only from the read-only
// catalog. The client cannot cause disk reads by supplying a path.
func EvaluateProject(in Request, name string, catalog map[string]string) Result {
	return EvaluatePrompt(in, name, catalog, "")
}

// EvaluatePrompt renders one title in isolation, or the full file for an empty title.
func EvaluatePrompt(in Request, name string, catalog map[string]string, title string) (out Result) {
	defer func() {
		if recover() != nil {
			out = Result{Error: "Invalid template. Check the directives and nesting."}
		}
	}()
	if len(in.Source)+len(in.Values) > MaxBytes {
		return Result{Error: "Use at most 64 KiB of source and inputs."}
	}
	if strings.TrimSpace(in.Source) == "" {
		return Result{Error: "Enter a prompt or declaration."}
	}
	out.Highlights = highlight([]byte(in.Source))
	file, err := ast.NewFile("preview.af", []byte(in.Source))
	if err != nil {
		out.Error = err.Error()
		return
	}
	out.Sample = sample(file)
	for _, p := range file.Prompts {
		title := string(p.Title.Get(file.Content))
		if title == "" {
			title = "preview"
		}
		out.Titles = append(out.Titles, title)
		out.Docs = append(out.Docs, title)
		inputs, err := p.GetInputs(file.Content, caseconv.CaseCamel)
		if err != nil {
			out.Error = err.Error()
			return
		}
		for _, field := range inputs.TopLevel {
			out.Docs = append(out.Docs, "  "+string(field.Name)+" "+field.String())
		}
	}
	for _, v := range file.Tools {
		out.Docs = append(out.Docs, "tool "+v.Name+" "+v.Description)
	}
	for _, v := range file.Outputs {
		out.Docs = append(out.Docs, "output "+v.Name)
	}
	for _, v := range file.Agents {
		out.Docs = append(out.Docs, "agent "+v.Name)
	}
	for _, v := range file.Routes {
		out.Docs = append(out.Docs, v.Method+" "+v.Path)
	}
	for _, v := range file.Toolsets {
		out.Docs = append(out.Docs, "toolset "+v.Name)
	}
	for _, v := range file.Patterns {
		out.Docs = append(out.Docs, "pattern "+v.Name)
	}
	var code bytes.Buffer
	var opts gogen.Options
	if _, ok := catalog[name]; ok && (len(file.Agents)+len(file.Toolsets)+len(file.Patterns) > 0) {
		for _, path := range slices.Sorted(maps.Keys(catalog)) {
			source := catalog[path]
			if path == name || filepath.Dir(path) != filepath.Dir(name) {
				continue
			}
			sibling, err := ast.NewFile(path, []byte(source))
			if err != nil {
				continue
			}
			for _, t := range sibling.Tools {
				opts.SiblingTools = append(opts.SiblingTools, ast.SiblingTool{Path: path, Src: sibling.Content, Tool: t})
			}
			for _, a := range sibling.Agents {
				opts.SiblingTools = append(opts.SiblingTools, ast.SiblingTool{Path: path, Src: sibling.Content, Agent: a})
			}
			for _, p := range sibling.Patterns {
				opts.SiblingPatterns = append(opts.SiblingPatterns, ast.SiblingPattern{Path: path, Src: sibling.Content, Pattern: p})
			}
		}
	}
	if err := gogen.GenFileOptions(&code, file, "preview", opts); err != nil {
		out.Error = err.Error()
		return
	}
	out.Code = code.String()
	if title != "" {
		index := slices.Index(out.Titles, title)
		if index < 0 || slices.Contains(out.Titles[index+1:], title) {
			out.Error = fmt.Sprintf("No unique prompt named %q.", title)
			return
		}
		file.Prompts = file.Prompts[index : index+1]
		out.Sample = sample(file)
	}
	if len(file.Prompts) == 0 {
		out.Output = "See declarations and generated Go below."
		return
	}
	var inputs map[string]any
	decoder := json.NewDecoder(strings.NewReader(in.Values))
	decoder.UseNumber()
	if !json.Valid([]byte(in.Values)) || decoder.Decode(&inputs) != nil || inputs == nil {
		out.Error = "Inputs must be a JSON object."
		return
	}
	var rendered strings.Builder
	for i, p := range file.Prompts {
		if i > 0 {
			rendered.WriteString("\n\n")
		}
		if err := render(&rendered, file.Content, p, inputs); err != nil {
			out.Error = err.Error()
			return
		}
	}
	out.Output = rendered.String()
	return
}

func render(b *strings.Builder, src []byte, p ast.Prompt, inputs map[string]any) error {
	types := inputTypes(src, p)
	type frame struct {
		active, seenElse, loop bool
		alias, kind            string
		items                  []any
		start                  int
	}
	stack := []frame{{active: true}}
	for i, steps := 0, 0; i < len(p.Nodes); i, steps = i+1, steps+1 {
		if steps >= 100000 {
			return errors.New("Preview exceeds 100,000 steps. Use a smaller fixture.")
		}
		n := p.Nodes[i]
		last := len(stack) - 1
		// Keep the nesting balanced without evaluating skipped expressions.
		if !stack[last].active {
			switch n.Kind {
			case coarse.OptionalBlock, coarse.LoopBlock:
				stack = append(stack, frame{loop: n.Kind == coarse.LoopBlock})
				continue
			case coarse.ElseBlock, coarse.EndTag:
				// These adjust the current frame even when it is inactive.
			default:
				continue
			}
		}
		switch n.Kind {
		case coarse.LoopBlock:
			parts := strings.Fields(string(n.Get(src)))
			if len(parts) != 4 {
				return errors.New("Invalid loop.")
			}
			path := bytes.Split([]byte(parts[0]), []byte("."))
			raw := lookup(inputs, path)
			for j := last; j > 0; j-- {
				if stack[j].alias == string(path[0]) {
					raw = lookup(stack[j].items[0], path[1:])
					break
				}
			}
			items, ok := raw.([]any)
			if !ok {
				return fmt.Errorf("%s: expected an array", parts[0])
			}
			stack = append(stack, frame{loop: true, active: len(items) > 0, alias: parts[3], kind: strings.TrimPrefix(parts[1], "[]"), items: items, start: i})
		case coarse.ElseBlock:
			if last == 0 {
				return errors.New("Unexpected else.")
			}
			if stack[last].loop {
				return errors.New("Loops cannot have an else branch.")
			}
			if stack[last].seenElse {
				return errors.New("Duplicate else.")
			}
			stack[last].seenElse = true
			stack[last].active = stack[last-1].active && !stack[last].active
		case coarse.EndTag:
			if last == 0 {
				return errors.New("Unexpected end tag.")
			}
			if len(stack[last].items) > 1 {
				stack[last].items = stack[last].items[1:]
				i = stack[last].start
				continue
			}
			stack = stack[:last]
		case coarse.Var, coarse.OptionalBlock:
			v := n.GetVar(src, types)
			key := string(bytes.Join(v.Path, []byte(".")))
			raw := lookup(inputs, v.Path)
			for j := last; j > 0; j-- {
				if stack[j].alias != "" && stack[j].alias == string(v.Path[0]) {
					raw = lookup(stack[j].items[0], v.Path[1:])
					if len(v.Path) == 1 {
						v.Type = stack[j].kind
					}
					break
				}
			}
			if obj, ok := raw.(map[string]any); ok && n.Kind == coarse.OptionalBlock && v.Operator == "" {
				stack = append(stack, frame{active: nonzero(obj)})
				continue
			}
			if raw == nil && n.Kind == coarse.OptionalBlock && v.Operator == "" {
				stack = append(stack, frame{})
				continue
			}
			value, set, err := typedValue(raw, v.Type)
			if err != nil {
				return fmt.Errorf("%s: %w", key, err)
			}
			if n.Kind == coarse.OptionalBlock {
				if v.Operator != "" {
					set, err = compare(value, v)
					if err != nil {
						return fmt.Errorf("%s: %w", key, err)
					}
				}
				stack = append(stack, frame{active: set})
			} else {
				b.WriteString(value)
			}
		case coarse.Text:
			b.Write(n.Get(src))
		}
		if b.Len() > 4*MaxBytes {
			return errors.New("Rendered prompt exceeds 256 KiB.")
		}
	}
	if len(stack) != 1 {
		return errors.New("Close the conditional block.")
	}
	return nil
}

func typedValue(value any, kind string) (string, bool, error) {
	switch kind {
	case "", "string":
		if s, ok := value.(string); ok {
			return s, s != "", nil
		}
	case "bool":
		if v, ok := value.(bool); ok {
			return strconv.FormatBool(v), v, nil
		}
	case "int":
		if n, ok := value.(json.Number); ok {
			if v, e := n.Int64(); e == nil {
				return strconv.FormatInt(v, 10), v != 0, nil
			}
		}
	case "float", "float32", "float64":
		bits := 64
		if kind == "float32" {
			bits = 32
		}
		if n, ok := value.(json.Number); ok {
			if v, e := strconv.ParseFloat(n.String(), bits); e == nil {
				return strconv.FormatFloat(v, 'g', -1, bits), v != 0, nil
			}
		}
	default:
		return "", false, fmt.Errorf("%s requires generated Go", kind)
	}
	return "", false, fmt.Errorf("expected a value of type %s", kind)
}
