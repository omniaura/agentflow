// Package afartifact describes portable, inert JSON documents produced by
// applications and agent tools. Hosts own authentication, consent and storage.
package afartifact

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"unicode/utf8"
)

const formatPattern = "^[a-z][a-z0-9_-]*(\\.[a-z][a-z0-9_-]*)+$"

var formatName = regexp.MustCompile(formatPattern)

// Namespace generates a stable, single path component from the authenticated
// client ID. The host must additionally scope every operation by owner.
func Namespace(client string) (string, error) {
	if strings.TrimSpace(client) == "" || len(client) > 128 || !utf8.ValidString(client) {
		return "", errors.New("invalid artifact client")
	}
	return "app-" + hex.EncodeToString([]byte(client)), nil
}

// Document contains no caller-controlled ownership or visibility fields.
type Document struct {
	Title  string          `json:"title"`
	Format string          `json:"format"`
	Data   json.RawMessage `json:"data"`
}

// Schema generates the input schema for a private save tool. Check serialized
// size with Validate as JSON Schema does not express byte budgets.
func Schema() map[string]any {
	return map[string]any{
		"type": "object", "additionalProperties": false, "required": []string{"title", "format", "data"},
		"properties": map[string]any{
			"title":  map[string]any{"type": "string", "minLength": 1, "maxLength": 80, "pattern": "^[^\\r\\n\\u0000]+$"},
			"format": map[string]any{"type": "string", "pattern": formatPattern, "maxLength": 96},
			"data":   map[string]any{"type": "object"},
		},
	}
}

// Validate checks the envelope. Consumers must also validate their own data
// schema before using it, including when opening a published snapshot.
func (d Document) Validate(maxBytes int) error {
	if !utf8.ValidString(d.Title) || strings.TrimSpace(d.Title) == "" || strings.ContainsAny(d.Title, "\x00\r\n") || utf8.RuneCountInString(d.Title) > 80 {
		return errors.New("invalid artifact title")
	}
	if len(d.Format) > 96 || !formatName.MatchString(d.Format) {
		return errors.New("invalid artifact format")
	}
	if len(d.Data) > maxBytes || !utf8.Valid(d.Data) || !json.Valid(d.Data) || strings.TrimSpace(string(d.Data))[0] != '{' {
		return errors.New("expected a bounded JSON object")
	}
	return nil
}
