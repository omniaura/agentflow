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
package lsp

import (
	"log/slog"
	"time"

	"github.com/omniaura/agentflow/internal/syntax"
	"github.com/tliron/glsp/protocol_3_16"
)

// generateGranularSemanticTokens creates semantic tokens using the new granular token system
func generateGranularSemanticTokens(doc *Document) []protocol.UInteger {
	start := time.Now()

	slog.Debug("Generating semantic tokens with granular tokens",
		"uri", doc.URI,
		"tokenCount", len(doc.Tokens))

	// Token type indices (must match the order in server.go capabilities)
	tokenTypeMap := map[string]protocol.UInteger{
		TokenTypeKeyword:   0,  // .title, !, ?, /, else
		TokenTypeVariable:  1,  // variable names
		TokenTypeString:    2,  // string values, title text
		TokenTypeComment:   3,  // comments (unused)
		TokenTypeOperator:  4,  // eq, gte, lte operators
		TokenTypeType:      5,  // type annotations
		TokenTypeParameter: 6,  // int/bool values
		TokenTypeDecorator: 7,  // .title directive
		TokenTypeFunction:  8,  // conditional blocks (unused)
		TokenTypeProperty:  9,  // variable path segments (unused)
		TokenTypeTagOpen:   10, // < and >
		TokenTypeTagClose:  11, // (same as TagOpen)
	}

	var semanticTokens []protocol.UInteger
	var lastLine protocol.UInteger = 0
	var lastChar protocol.UInteger = 0

	// Helper function to add a semantic token
	addToken := func(line, char, length protocol.UInteger, tokenType string) {
		// Calculate deltas
		deltaLine := line - lastLine
		var deltaChar protocol.UInteger
		if deltaLine == 0 {
			deltaChar = char - lastChar
		} else {
			deltaChar = char
		}

		// Get token type index
		tokenTypeIndex, exists := tokenTypeMap[tokenType]
		if !exists {
			tokenTypeIndex = tokenTypeMap[TokenTypeString] // fallback
		}

		semanticTokens = append(semanticTokens,
			deltaLine,      // deltaLine
			deltaChar,      // deltaStart
			length,         // length
			tokenTypeIndex, // tokenType
			0,              // tokenModifiers (no modifiers needed)
		)

		lastLine = line
		lastChar = char

		slog.Debug("Added semantic token",
			"uri", doc.URI,
			"line", line,
			"char", char,
			"length", length,
			"tokenType", tokenType,
			"tokenTypeIndex", tokenTypeIndex)
	}

	syntax.Visit(doc.AST.Content, doc.Tokens, func(start, end int, typ string) {
		pos := doc.byteOffsetToPosition(start)
		addToken(protocol.UInteger(pos.Line), protocol.UInteger(pos.Character), protocol.UInteger(end-start), typ)
	})

	duration := time.Since(start)
	slog.Debug("Generated semantic tokens",
		"uri", doc.URI,
		"tokenCount", len(semanticTokens)/5,
		"rawDataLength", len(semanticTokens),
		"duration", duration)

	return semanticTokens
}
