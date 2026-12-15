package bench

import (
	"bytes"
	"encoding/json"
	"strings"

	"github.com/omniaura/agentflow/internal/syntax"
	"github.com/omniaura/agentflow/pkg/ast"
	"github.com/omniaura/agentflow/pkg/token"
	"github.com/omniaura/agentflow/pkg/token/coarse"
)

// Use text fragments so byte offsets never have to cross into UTF-16.
func highlight(src []byte) [][2]string {
	tokens, err := token.Tokenize(src)
	if err != nil {
		return nil
	}
	var parts [][2]string
	last := 0
	syntax.Visit(src, tokens, func(start, end int, typ string) {
		if start > last {
			parts = append(parts, [2]string{"", string(src[last:start])})
		}
		parts = append(parts, [2]string{typ, string(src[start:end])})
		last = end
	})
	if last < len(src) {
		parts = append(parts, [2]string{"", string(src[last:])})
	}
	return parts
}

func inputTypes(src []byte, p ast.Prompt) map[string]string {
	types := map[string]string{}
	for _, n := range p.Nodes {
		if n.Kind == coarse.Var || n.Kind == coarse.OptionalBlock {
			n.GetVar(src, types)
		}
	}
	return types
}

func example(kind string) any {
	switch kind {
	case "int":
		return 1
	case "bool":
		return true
	case "float", "float32", "float64":
		return 1.5
	case "string", "":
		return "example"
	default:
		return map[string]any{}
	}
}

// sample uses the template spelling and one example element per loop.
func sample(file ast.File) string {
	root := map[string]any{}
	for _, p := range file.Prompts {
		types := inputTypes(file.Content, p)
		aliases := map[string]any{}
		var scopes []string
		for _, n := range p.Nodes {
			var path [][]byte
			var value any
			alias := ""
			switch n.Kind {
			case coarse.EndTag:
				if len(scopes) > 0 {
					last := len(scopes) - 1
					delete(aliases, scopes[last])
					scopes = scopes[:last]
				}
				continue
			case coarse.LoopBlock:
				parts := strings.Fields(string(n.Get(file.Content)))
				if len(parts) != 4 || parts[2] != "as" {
					return ""
				}
				path = bytes.Split([]byte(parts[0]), []byte("."))
				alias = parts[3]
				scopes = append(scopes, alias)
				value = []any{example(strings.TrimPrefix(parts[1], "[]"))}
			case coarse.Var, coarse.OptionalBlock:
				if n.Kind == coarse.OptionalBlock {
					scopes = append(scopes, "")
				}
				v := n.GetVar(file.Content, types)
				path = v.Path
				value = example(v.Type)
			default:
				continue
			}
			if len(path) == 0 || len(path) > 64 || len(scopes) > 64 {
				continue
			}
			obj := root
			if local, ok := aliases[string(path[0])]; ok {
				obj, _ = local.(map[string]any)
				path = path[1:]
				if obj == nil || len(path) == 0 {
					continue
				}
			}
			for _, part := range path[:len(path)-1] {
				k := string(part)
				child, ok := obj[k].(map[string]any)
				if !ok {
					child = map[string]any{}
					obj[k] = child
				}
				obj = child
			}
			key := string(path[len(path)-1])
			if _, exists := obj[key]; !exists {
				obj[key] = value
			}
			if alias != "" {
				if items, ok := obj[key].([]any); ok {
					aliases[alias] = items[0]
				}
			}
		}
	}
	data, err := json.Marshal(root)
	if err != nil || len(data) > MaxBytes {
		return ""
	}
	return string(data)
}
