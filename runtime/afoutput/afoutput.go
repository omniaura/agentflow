// Package afoutput holds one agent's answer to a JSON Schema another agent, a
// script or a person chose at run time.
//
// An .output section (aftool.Output) covers a shape known when the prompt is
// written. This package covers the other case: agent A asks agent B a question
// and names the fields it wants back, so the schema is data that arrives with
// the message. Parse checks the schema before anything is sent, Instructions
// tells the answering agent what to write, and Decode turns its final answer
// into JSON that satisfies the schema, or an error saying why it does not.
//
// Decode is deterministic: it calls no model, so reading the same answer twice
// gives the same result. The schema is untrusted input. Hosts should show
// Instructions with the authority of the message it came with, never as a
// system prompt.
package afoutput

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"regexp"
	"slices"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"
)

// MaxSchemaBytes is the largest schema Parse accepts, compacted.
const MaxSchemaBytes = 16 * 1024

// maxSchemaDepth bounds how deeply a schema may nest.
const maxSchemaDepth = 32

// SchemaError is a schema Parse refused. Its text is safe to show the caller
// and says what to change.
type SchemaError struct{ Msg string }

func (e *SchemaError) Error() string { return "output_schema " + e.Msg }

// MismatchError is an answer that does not satisfy the contract. Its text may
// quote the answer, so show it only to whoever may read the answer.
type MismatchError struct{ Msg string }

func (e *MismatchError) Error() string { return e.Msg }

// Contract is a checked output schema. It is safe for concurrent use.
type Contract struct {
	resolved *jsonschema.Resolved
	schema   json.RawMessage
}

// Parse checks a caller's schema. The root must be an object with at least one
// property, so the answer has named fields. References are refused: a few
// nested ones expand to an unbounded amount of validation work, and a schema
// written out in full is what a model reads best. Parse does not prove that some
// answer could satisfy the schema. Numeric bounds are float64, so a bound past
// 2^53 is rounded.
func Parse(schema []byte) (*Contract, error) {
	var compact bytes.Buffer
	if err := json.Compact(&compact, schema); err != nil {
		return nil, &SchemaError{"is not valid JSON"}
	}
	if compact.Len() > MaxSchemaBytes {
		return nil, &SchemaError{fmt.Sprintf("is too large; keep it under %d KB", MaxSchemaBytes/1024)}
	}
	if compact.Bytes()[0] != '{' {
		return nil, &SchemaError{`must be a JSON Schema object, e.g. {"type":"object","required":["title"],"properties":{"title":{"type":"string"}}}`}
	}
	var parsed jsonschema.Schema
	if err := json.Unmarshal(compact.Bytes(), &parsed); err != nil {
		return nil, &SchemaError{"is not a JSON Schema: " + err.Error()}
	}
	if parsed.Type != "object" {
		return nil, &SchemaError{`must have "type":"object" at its root; put a list or a single value in a named property`}
	}
	if len(parsed.Properties) == 0 {
		return nil, &SchemaError{`must name at least one field under "properties"`}
	}
	if err := checkSchema(&parsed, 1); err != nil {
		return nil, err
	}
	resolved, err := parsed.Resolve(nil)
	if err != nil {
		return nil, &SchemaError{"is not a usable JSON Schema: " + err.Error()}
	}
	// The validator reports an unsupported $schema version only when it runs,
	// which would blame the answer for the schema.
	if version, err := (&jsonschema.Schema{Schema: parsed.Schema}).Resolve(nil); err != nil || version.Validate(map[string]any{}) != nil {
		return nil, &SchemaError{"names an unsupported $schema version; use draft 2020-12 or draft-07, or leave $schema out"}
	}
	return &Contract{resolved: resolved, schema: compact.Bytes()}, nil
}

var schemaTypes = []string{"string", "number", "integer", "boolean", "object", "array", "null"}

// checkSchema refuses, anywhere in the schema, references, excessive nesting
// and a misspelled type, which would otherwise fail only after an agent had
// answered. It walks the schema as the validator parsed it, not the JSON, so
// a repeated or oddly cased keyword cannot hide anything from it.
func checkSchema(schema *jsonschema.Schema, depth int) error {
	if depth > maxSchemaDepth {
		return &SchemaError{fmt.Sprintf("nests too deeply; keep it within %d levels", maxSchemaDepth)}
	}
	if schema.Ref != "" || schema.DynamicRef != "" {
		return &SchemaError{"may not use $ref or $dynamicRef; write the definition inline"}
	}
	types := schema.Types
	if schema.Type != "" {
		types = append(slices.Clone(types), schema.Type)
	}
	for _, name := range types {
		if !slices.Contains(schemaTypes, name) {
			return &SchemaError{fmt.Sprintf("has an unknown type %q; use string, number, integer, boolean, object, array or null", name)}
		}
	}
	// Every field that holds subschemas, by type, so a keyword the library
	// adds later is covered too.
	for _, field := range reflect.ValueOf(schema).Elem().Fields() {
		var subs []*jsonschema.Schema
		switch v := field.Interface().(type) {
		case *jsonschema.Schema:
			subs = []*jsonschema.Schema{v}
		case []*jsonschema.Schema:
			subs = v
		case map[string]*jsonschema.Schema:
			subs = slices.Collect(maps.Values(v))
		}
		for _, sub := range subs {
			if sub == nil {
				continue
			}
			if err := checkSchema(sub, depth+1); err != nil {
				return err
			}
		}
	}
	return nil
}

// Schema returns the compacted schema the contract was parsed from.
func (c *Contract) Schema() json.RawMessage { return slices.Clone(c.schema) }

// Instructions tells the answering agent what its final message must be. The
// schema in it was written by the caller.
func (c *Contract) Instructions() string {
	return "The sender reads your answer as data. Do the work first, using your tools as needed. " +
		"Then end with a final message that is one ```json code block holding a single JSON object that matches this JSON Schema, and nothing else. " +
		"Put everything the sender needs inside its fields, use the exact field names, and do not answer with a card. " +
		"Never invent a value to fill a field: if you cannot answer truthfully in this format, say why in plain text instead.\n\nJSON Schema:\n" +
		string(c.schema)
}

// Decode returns the JSON object in answer that satisfies the contract,
// compacted, with its numbers as written. It accepts the object on its own, in a code fence, or with prose
// around it. When several objects match, the last one wins: a model that
// restates its answer puts the final form last. Any other answer is a
// *MismatchError.
func (c *Contract) Decode(answer string) (json.RawMessage, error) {
	var mismatch error
	for _, candidate := range candidates(answer) {
		out, err := c.match(candidate)
		if err == nil {
			return out, nil
		}
		if mismatch == nil {
			mismatch = err
		}
	}
	if mismatch == nil {
		return nil, &MismatchError{"the answer holds no JSON object"}
	}
	return nil, mismatch
}

func (c *Contract) match(text string) (json.RawMessage, error) {
	// Numbers stay as written, so what is checked is exactly what is returned.
	dec := json.NewDecoder(strings.NewReader(text))
	dec.UseNumber()
	var instance map[string]any
	if dec.Decode(&instance) != nil || instance == nil {
		return nil, &MismatchError{"the answer holds no JSON object"}
	}
	if hasHugeExponent(instance) {
		return nil, &MismatchError{"the answer does not match output_schema: a number is out of range"}
	}
	if err := c.resolved.Validate(instance); err != nil {
		return nil, &MismatchError{"the answer does not match output_schema: " + err.Error()}
	}
	// The checked value is encoded, not the source text: a repeated field in
	// the text would carry a value nothing checked.
	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(instance); err != nil {
		return nil, &MismatchError{"the answer holds no JSON object"}
	}
	return bytes.TrimSpace(out.Bytes()), nil
}

// hugeExponent matches a number no float64 can hold, or that is zero in one.
var hugeExponent = regexp.MustCompile(`[eE][+-]?0*[1-9][0-9]{3}`)

// hasHugeExponent finds a number that is a few bytes to write and megabytes
// to compare exactly, such as 1e999999.
func hasHugeExponent(value any) bool {
	switch v := value.(type) {
	case json.Number:
		return hugeExponent.MatchString(v.String())
	case map[string]any:
		for _, item := range v {
			if hasHugeExponent(item) {
				return true
			}
		}
	case []any:
		return slices.ContainsFunc(v, hasHugeExponent)
	}
	return false
}

// scanFactor bounds the bytes candidates may read, as a multiple of the
// answer's length. Brackets that never pair up are rescanned from each opening
// one, which is quadratic without a limit.
const scanFactor = 64

// candidates lists the JSON objects written at the top level of text, last
// first. Brackets inside a JSON string do not count, and an object nested in
// another is part of it, not a candidate of its own.
func candidates(text string) []string {
	var found []string
	budget := scanFactor * len(text)
	for i := 0; i < len(text) && budget > 0; {
		if text[i] != '{' && text[i] != '[' {
			i++
			continue
		}
		end, closed := balancedEnd(text, i)
		budget -= end - i + 1
		// A balanced span that is not JSON (a markdown link, a {placeholder})
		// is stepped into, since JSON may follow inside it.
		if closed && json.Valid([]byte(text[i:end+1])) {
			if text[i] == '{' {
				found = append(found, text[i:end+1])
			}
			i = end + 1
			continue
		}
		i++
	}
	slices.Reverse(found)
	return found
}

// balancedEnd returns the index of the bracket closing the one at start.
// closed is false when it never closes (end is then len(text)) or meets the
// wrong bracket (end is that bracket).
func balancedEnd(text string, start int) (end int, closed bool) {
	var want []byte
	inString := false
	for i := start; i < len(text); i++ {
		c := text[i]
		if inString {
			switch c {
			case '\\':
				i++
			case '"':
				inString = false
			}
			continue
		}
		switch c {
		case '"':
			inString = true
		case '{':
			want = append(want, '}')
		case '[':
			want = append(want, ']')
		case '}', ']':
			if want[len(want)-1] != c {
				return i, false
			}
			if want = want[:len(want)-1]; len(want) == 0 {
				return i, true
			}
		}
	}
	return len(text), false
}
