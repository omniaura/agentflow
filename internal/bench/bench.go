// Package bench previews AgentFlow templates without building or running user code.
package bench

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/omniaura/agentflow/pkg/ast"
	"github.com/omniaura/agentflow/pkg/gen/gogen"
	"github.com/omniaura/agentflow/pkg/token/coarse"
	"github.com/peyton-spencer/caseconv"
	"github.com/peyton-spencer/caseconv/bytcase"
)

const MaxBytes = 64 << 10

type Request struct{ Source, Values string }
type Result struct {
	Code   string
	Docs   []string
	Output string
	Error  string
}

func Evaluate(in Request) (out Result) {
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
	file, err := ast.NewFile("preview.af", []byte(in.Source))
	if err != nil {
		return Result{Error: err.Error()}
	}
	for _, p := range file.Prompts {
		title := string(p.Title.Get(file.Content))
		if title == "" {
			title = "preview"
		}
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
	if err := gogen.GenFile(&code, file, "preview"); err != nil {
		out.Error = err.Error()
		return
	}
	out.Code = code.String()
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
	types := map[string]string{}
	// A later typed reference can establish the type of an earlier field.
	for _, node := range p.Nodes {
		if node.Kind == coarse.Var || node.Kind == coarse.OptionalBlock {
			node.GetVar(src, types)
		}
	}
	type frame struct{ active, seenElse bool }
	stack := []frame{{active: true}}
	for _, n := range p.Nodes {
		last := len(stack) - 1
		// Keep the nesting balanced without evaluating skipped expressions.
		if !stack[last].active {
			switch n.Kind {
			case coarse.OptionalBlock, coarse.LoopBlock:
				stack = append(stack, frame{})
				continue
			case coarse.ElseBlock, coarse.EndTag:
				// These adjust the current frame even when it is inactive.
			default:
				continue
			}
		}
		switch n.Kind {
		case coarse.LoopBlock:
			return errors.New("Loops are available in generated Go only.")
		case coarse.ElseBlock:
			if last == 0 {
				return errors.New("Unexpected else.")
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
			stack = stack[:last]
		case coarse.Var, coarse.OptionalBlock:
			v := n.GetVar(src, types)
			if v.Operator != "" {
				return errors.New("Comparisons are available in generated Go only.")
			}
			var raw any = inputs
			key := string(bytes.Join(v.Path, []byte(".")))
			for _, part := range v.Path {
				obj, _ := raw.(map[string]any)
				// Accept the template spelling first, then the JSON and Go names.
				var exists bool
				if raw, exists = obj[string(part)]; !exists {
					if raw, exists = obj[string(bytcase.ToLowerCamel(part))]; !exists {
						raw = obj[string(caseconv.CaseCamel.BytCase(part))]
					}
				}
			}
			if raw == nil && n.Kind == coarse.OptionalBlock {
				stack = append(stack, frame{})
				continue
			}
			value, set, err := typedValue(raw, v.Type)
			if err != nil {
				return fmt.Errorf("%s: %w", key, err)
			}
			if n.Kind == coarse.OptionalBlock {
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
	case "float32", "float64":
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
