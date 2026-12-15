/*
Copyright © 2024 Omni Aura peyton@omniaura.co

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

	http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/
// Package syntax classifies AgentFlow tokens for editors and the playground.
package syntax

import (
	"bytes"
	"github.com/omniaura/agentflow/pkg/decl"
	"github.com/omniaura/agentflow/pkg/token"
	"github.com/omniaura/agentflow/pkg/token/kind"
	"slices"
)

// Token types for AgentFlow
const (
	TokenTypeKeyword   = "keyword"
	TokenTypeVariable  = "variable"
	TokenTypeString    = "string"
	TokenTypeComment   = "comment"
	TokenTypeOperator  = "operator"
	TokenTypeType      = "type"
	TokenTypeParameter = "parameter"
	TokenTypeDecorator = "decorator"
	TokenTypeFunction  = "function"
	TokenTypeProperty  = "property"
	TokenTypeTagOpen   = "tagOpen"
	TokenTypeTagClose  = "tagClose"
)

// Visit emits non-overlapping byte spans in source order.
func Visit(src []byte, tokens token.Slice, emit func(start, end int, typ string)) {
	for _, tok := range tokens {
		var tokenType string
		switch tok.Kind {
		case kind.TitleDirective:
			tokenType = TokenTypeKeyword // Same color as 'else' and other directives
		case kind.TitleText:
			tokenType = TokenTypeFunction // Title text should be colored like function names
		case kind.OpenBracket:
			tokenType = TokenTypeTagOpen
		case kind.CloseBracket:
			tokenType = TokenTypeTagClose // Properly distinguish open from close brackets
		case kind.DirectiveVar, kind.DirectiveCond, kind.DirectiveEnd, kind.DirectiveElse, kind.DirectiveLoop:
			tokenType = TokenTypeKeyword
		case kind.VarName:
			tokenType = TokenTypeVariable
		case kind.TypeName:
			tokenType = TokenTypeType
		case kind.Operator:
			tokenType = TokenTypeOperator
		case kind.StringValue:
			tokenType = TokenTypeParameter // String values in conditionals should be colored like parameters
		case kind.IntValue, kind.BoolValue:
			tokenType = TokenTypeParameter
		case kind.Comment:
			tokenType = TokenTypeComment
		case kind.Text:
			tokenType = TokenTypeString // Regular text content
		case kind.Section:
			for _, st := range sectionTokens(src, tok) {
				emit(st.start, st.end, st.typ)
			}
			continue
		default:
			continue
		}
		emit(tok.Start, tok.End, tokenType)
	}
}

type sectionToken struct {
	start, end int
	typ        string
}

// sectionTokens splits a declaration section such as .tool into one-line
// semantic tokens: directives as keywords, the tool name as a function,
// parameter names as properties, their types as types, and descriptions as
// strings.
func sectionTokens(src []byte, tok token.T) []sectionToken {
	var out []sectionToken
	if tok.End > len(src) {
		return nil
	}
	for i := tok.Start; i < tok.End; {
		end := bytes.IndexByte(src[i:tok.End], '\n')
		if end < 0 {
			end = tok.End
		} else {
			end += i
		}
		line := src[i:end]
		fields := lineFields(line, i, 4)
		switch {
		case len(fields) > 0 && string(fields[0].text(src)) == ".route":
			for j, typ := range []string{TokenTypeKeyword, TokenTypeKeyword, TokenTypeString, TokenTypeFunction} {
				if j < len(fields) {
					out = append(out, sectionToken{fields[j].start, fields[j].end, typ})
				}
			}
		case len(fields) > 0 && (slices.Contains(decl.RouteDirectives, string(fields[0].text(src))) || slices.Contains(decl.AgentDirectives, string(fields[0].text(src))) || slices.Contains(decl.PatternDirectives, string(fields[0].text(src)))):
			out = append(out, sectionToken{fields[0].start, fields[0].end, TokenTypeKeyword})
			if len(fields) > 1 {
				out = append(out, sectionToken{fields[1].start, end, TokenTypeParameter})
			}
		case len(fields) > 0 && (string(fields[0].text(src)) == ".tool" || string(fields[0].text(src)) == ".output" || string(fields[0].text(src)) == ".agent" || string(fields[0].text(src)) == ".toolset" || string(fields[0].text(src)) == ".pattern"):
			out = append(out, sectionToken{fields[0].start, fields[0].end, TokenTypeKeyword})
			if len(fields) > 1 {
				out = append(out, sectionToken{fields[1].start, end, TokenTypeFunction})
			}
		case len(fields) > 0 && (string(fields[0].text(src)) == ".param" || string(fields[0].text(src)) == ".field"):
			out = append(out, sectionToken{fields[0].start, fields[0].end, TokenTypeKeyword})
			if len(fields) > 1 {
				out = append(out, sectionToken{fields[1].start, fields[1].end, TokenTypeProperty})
			}
			if len(fields) > 2 {
				descStart := fields[2].start
				typEnd := fields[2].end
				if close := bytes.IndexByte(src[fields[2].start:end], ')'); bytes.Contains(fields[2].text(src), []byte("(")) && close >= 0 {
					typEnd = fields[2].start + close + 1
					if typEnd < end && src[typEnd] == '?' {
						typEnd++
					}
				}
				// The type is optional; a first word that is not one starts
				// the description.
				if decl.IsType(string(src[fields[2].start:typEnd])) {
					out = append(out, sectionToken{fields[2].start, typEnd, TokenTypeType})
					descStart = typEnd
				}
				if desc := bytes.TrimLeft(src[descStart:end], " \t"); len(desc) > 0 {
					out = append(out, sectionToken{end - len(desc), end, TokenTypeString})
				}
			}
		case len(fields) > 0 && slices.Contains(decl.ToolDirectives, string(fields[0].text(src))):
			out = append(out, sectionToken{fields[0].start, fields[0].end, TokenTypeKeyword})
			if len(fields) > 1 {
				out = append(out, sectionToken{fields[1].start, end, TokenTypeParameter})
			}
		case len(bytes.TrimSpace(line)) > 0:
			out = append(out, sectionToken{i, end, TokenTypeString})
		}
		i = end + 1
	}
	return out
}

type field struct{ start, end int }

func (f field) text(src []byte) []byte { return src[f.start:f.end] }

// lineFields returns the first n space-separated fields of line, which starts
// at offset off in the source.
func lineFields(line []byte, off, n int) []field {
	var out []field
	for i := 0; i < len(line) && len(out) < n; {
		for i < len(line) && (line[i] == ' ' || line[i] == '\t' || line[i] == '\r') {
			i++
		}
		j := i
		for j < len(line) && line[j] != ' ' && line[j] != '\t' && line[j] != '\r' {
			j++
		}
		if j > i {
			out = append(out, field{off + i, off + j})
		}
		i = j
	}
	return out
}
