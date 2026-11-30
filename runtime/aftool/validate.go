package aftool

import (
	"encoding/json"
	"errors"
	"io"
	"strings"
	"unicode/utf8"
)

const (
	// ReasonMalformedJSON indicates syntactically invalid or truncated JSON arguments.
	ReasonMalformedJSON = "malformed_json"
	// ReasonNonFiniteNumber indicates bare NaN or +/-Infinity tokens outside JSON strings.
	ReasonNonFiniteNumber = "non_finite_number"
	// ReasonNotJSONObject indicates valid JSON whose top-level value is not an object.
	ReasonNotJSONObject = "not_json_object"
	// ReasonTrailingData indicates extra tokens after the top-level JSON object.
	ReasonTrailingData = "trailing_data"

	defaultIncompleteToolArgsMessage = "The tool arguments were cut off before they were complete JSON, so the tool was not run. Call it again with shorter or complete arguments."
	defaultMalformedToolArgsMessage  = "invalid tool arguments: malformed JSON, so the tool was not run. Call it again with a single valid JSON object matching the tool schema."
)

// InvalidArgumentsError reports a pre-dispatch tool-argument validation
// failure. Because validation runs before any upstream tool is invoked, it
// classifies as StateNotDelivered in Ledger and never increments Changes.
type InvalidArgumentsError struct {
	Reason  string
	Message string
}

func (e *InvalidArgumentsError) Error() string {
	if e == nil || e.Message == "" {
		return "invalid tool arguments"
	}
	return e.Message
}

// ValidateJSONObjectArgs verifies that arguments (after normalizing empty or
// RFC 8259 whitespace-only arguments to "{}") is valid UTF-8 and a single
// strict RFC 8259 JSON object without malformed syntax, trailing data, or bare
// NaN/Infinity tokens outside string literals. Any error returned is an
// *InvalidArgumentsError.
func ValidateJSONObjectArgs(arguments string) error {
	if !utf8.ValidString(arguments) {
		return &InvalidArgumentsError{
			Reason:  ReasonMalformedJSON,
			Message: defaultMalformedToolArgsMessage,
		}
	}
	raw := arguments
	if isJSONWhitespaceOnly(raw) {
		raw = "{}"
	}
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()

	var value any
	if err := dec.Decode(&value); err != nil {
		if ContainsBareNonFiniteToken(raw) {
			return &InvalidArgumentsError{
				Reason:  ReasonNonFiniteNumber,
				Message: "invalid tool arguments: non-standard JSON token (NaN or Infinity) is not allowed, so the tool was not run. Call it again with valid finite JSON numbers or null.",
			}
		}
		if isTruncatedJSONError(err) {
			return &InvalidArgumentsError{
				Reason:  ReasonMalformedJSON,
				Message: defaultIncompleteToolArgsMessage,
			}
		}
		return &InvalidArgumentsError{
			Reason:  ReasonMalformedJSON,
			Message: defaultMalformedToolArgsMessage,
		}
	}

	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return &InvalidArgumentsError{
			Reason:  ReasonTrailingData,
			Message: "invalid tool arguments: unexpected trailing data after JSON object, so the tool was not run. Call it again with a single valid JSON object.",
		}
	}

	if _, isObject := value.(map[string]any); !isObject {
		return &InvalidArgumentsError{
			Reason:  ReasonNotJSONObject,
			Message: "invalid tool arguments: expected a JSON object, got " + jsonValueKind(value) + ", so the tool was not run. Call it again with a JSON object matching the tool schema.",
		}
	}
	return nil
}

func isJSONWhitespaceOnly(s string) bool {
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case ' ', '\t', '\n', '\r':
		default:
			return false
		}
	}
	return true
}

func isTruncatedJSONError(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		strings.Contains(err.Error(), "unexpected end of JSON input")
}

func jsonValueKind(value any) string {
	switch value.(type) {
	case nil:
		return "null"
	case []any:
		return "array"
	case string:
		return "string"
	case bool:
		return "boolean"
	case json.Number, float64:
		return "number"
	default:
		return "non-object value"
	}
}

// ContainsBareNonFiniteToken reports whether raw contains an unquoted bare NaN
// or Infinity token (including +/- prefixes) outside JSON string literals.
func ContainsBareNonFiniteToken(raw string) bool {
	inString := false
	escaped := false
	for i := 0; i < len(raw); i++ {
		ch := raw[i]
		if inString {
			if escaped {
				escaped = false
				continue
			}
			if ch == '\\' {
				escaped = true
				continue
			}
			if ch == '"' {
				inString = false
			}
			continue
		}
		if ch == '"' {
			inString = true
			continue
		}
		if !isJSONTokenBoundaryBefore(raw, i) {
			continue
		}
		for _, tok := range []string{"-Infinity", "+Infinity", "Infinity", "-NaN", "+NaN", "NaN"} {
			if strings.HasPrefix(raw[i:], tok) && isJSONTokenBoundaryAfter(raw, i+len(tok)) {
				return true
			}
		}
	}
	return false
}

func isJSONTokenBoundaryBefore(s string, idx int) bool {
	if idx <= 0 {
		return true
	}
	return isJSONDelimiterByte(s[idx-1])
}

func isJSONTokenBoundaryAfter(s string, idx int) bool {
	if idx >= len(s) {
		return true
	}
	return isJSONDelimiterByte(s[idx])
}

func isJSONDelimiterByte(b byte) bool {
	switch b {
	case ' ', '\t', '\n', '\r', ':', ',', '[', ']', '{', '}', '"':
		return true
	default:
		return false
	}
}
