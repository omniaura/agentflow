// Package afmcp supplies adapter-independent MCP result helpers for tool runtimes.
package afmcp

import (
	"encoding/json"
	"errors"
	"unicode/utf8"
)

// TextResource is text embedded in a successful tool result. URI is metadata,
// never a request to resolve a resource link. Empty files retain their text key.
type TextResource struct {
	URI  string `json:"uri"`
	Text string `json:"text"`
}

// EncodeTextResult preserves the conventional result field alongside embedded
// text. Callers select trusted tools, normalize only inline text blocks, and
// redact the returned JSON before exposing it. The byte ceiling covers the
// complete encoded envelope, including JSON escaping. Never return partial data.
func EncodeTextResult(result any, resources []TextResource, maxBytes int) ([]byte, error) {
	remaining := maxBytes
	for _, r := range resources {
		if r.URI == "" || !utf8.ValidString(r.URI) || !utf8.ValidString(r.Text) {
			return nil, errors.New("invalid embedded text resource")
		}
		if len(r.URI) > remaining || len(r.Text) > remaining-len(r.URI) {
			return nil, errSize
		}
		remaining -= len(r.URI) + len(r.Text)
	}
	data, err := json.Marshal(struct {
		Result    any            `json:"result"`
		Resources []TextResource `json:"resources,omitempty"`
	}{result, resources})
	if err != nil {
		return nil, err
	}
	if len(data) > maxBytes {
		return nil, errSize
	}
	return data, nil
}

var errSize = errors.New("tool result exceeds byte limit")
