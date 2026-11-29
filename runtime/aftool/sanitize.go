package aftool

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"math/big"
	"slices"
	"strings"
)

// MaxSafeNumericBound is the largest numeric bound a tool schema keeps:
// 2^53-1, the largest integer every JSON parser holds exactly. Providers
// validate tool parameters and reject requests containing int64 ±2^63 bounds.
const MaxSafeNumericBound = 1<<53 - 1

var (
	schemaBoundKeys   = []string{"minimum", "maximum", "exclusiveMinimum", "exclusiveMaximum"}
	subschemaKeys     = []string{"items", "additionalItems", "additionalProperties", "contains", "not", "if", "then", "else", "propertyNames", "unevaluatedItems", "unevaluatedProperties"}
	subschemaListKeys = []string{"items", "prefixItems", "allOf", "anyOf", "oneOf"}
	subschemaMapKeys  = []string{"properties", "patternProperties", "$defs", "definitions", "dependentSchemas", "dependencies"}
)

// SanitizeNumericBounds returns a copy of schema with every numeric bound
// outside ±MaxSafeNumericBound removed from JSON Schema positions, and reports
// whether anything was removed. Non-schema data keywords (const, enum, default,
// examples, vendor keys) are never walked or modified, and unchanged nodes are
// shared without copying.
func SanitizeNumericBounds(schema map[string]any) (map[string]any, bool) {
	if schema == nil {
		return nil, false
	}
	var out map[string]any
	edit := func() map[string]any {
		if out == nil {
			out = maps.Clone(schema)
		}
		return out
	}
	for _, key := range schemaBoundKeys {
		if v, ok := schema[key]; ok && boundOutOfRange(v) {
			delete(edit(), key)
		}
	}
	for _, key := range subschemaKeys {
		if sub, ok := schema[key].(map[string]any); ok {
			if next, changed := SanitizeNumericBounds(sub); changed {
				edit()[key] = next
			}
		}
	}
	for _, key := range subschemaListKeys {
		switch list := schema[key].(type) {
		case []any:
			if next, changed := sanitizeSchemaListBounds(list); changed {
				edit()[key] = next
			}
		case []map[string]any:
			if next, changed := sanitizeSchemaMapListBounds(list); changed {
				edit()[key] = next
			}
		}
	}
	for _, key := range subschemaMapKeys {
		named, ok := schema[key].(map[string]any)
		if !ok {
			continue
		}
		var next map[string]any
		for name, sub := range named {
			m, ok := sub.(map[string]any)
			if !ok {
				continue
			}
			if cleaned, changed := SanitizeNumericBounds(m); changed {
				if next == nil {
					next = maps.Clone(named)
				}
				next[name] = cleaned
			}
		}
		if next != nil {
			edit()[key] = next
		}
	}
	if out == nil {
		return schema, false
	}
	return out, true
}

func sanitizeSchemaListBounds(list []any) ([]any, bool) {
	var out []any
	for i, item := range list {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if next, changed := SanitizeNumericBounds(m); changed {
			if out == nil {
				out = slices.Clone(list)
			}
			out[i] = next
		}
	}
	if out == nil {
		return list, false
	}
	return out, true
}

func sanitizeSchemaMapListBounds(list []map[string]any) ([]map[string]any, bool) {
	var out []map[string]any
	for i, m := range list {
		if next, changed := SanitizeNumericBounds(m); changed {
			if out == nil {
				out = slices.Clone(list)
			}
			out[i] = next
		}
	}
	if out == nil {
		return list, false
	}
	return out, true
}

func boundOutOfRange(v any) bool {
	switch n := v.(type) {
	case float64:
		return math.IsNaN(n) || math.IsInf(n, 0) || math.Abs(n) > MaxSafeNumericBound
	case float32:
		f := float64(n)
		return math.IsNaN(f) || math.IsInf(f, 0) || math.Abs(f) > MaxSafeNumericBound
	case int:
		return int64(n) > MaxSafeNumericBound || int64(n) < -MaxSafeNumericBound
	case int64:
		return n > MaxSafeNumericBound || n < -MaxSafeNumericBound
	case uint:
		return uint64(n) > MaxSafeNumericBound
	case uint64:
		return n > MaxSafeNumericBound
	case json.Number:
		r, ok := new(big.Rat).SetString(string(n))
		if !ok {
			return true
		}
		return new(big.Rat).Abs(r).Cmp(new(big.Rat).SetInt64(MaxSafeNumericBound)) > 0
	}
	return false
}

// SanitizeSchemaJSONBounds removes out-of-range numeric bounds from a raw JSON
// Schema object. If raw is not a valid JSON object or needs no changes, raw is
// returned unchanged with false.
func SanitizeSchemaJSONBounds(raw json.RawMessage) (json.RawMessage, bool) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return raw, false
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var schema map[string]any
	if err := dec.Decode(&schema); err != nil || schema == nil {
		return raw, false
	}
	cleaned, changed := SanitizeNumericBounds(schema)
	if !changed {
		return raw, false
	}
	out, err := json.Marshal(cleaned)
	if err != nil {
		return raw, false
	}
	return out, true
}

// SchemaRepair records one rewrite applied to a tool's parameter schema for
// provider compatibility.
type SchemaRepair struct {
	ToolName string
	Path     string
	Action   string
}

// GoogleModelNeedsSchemaCompat reports whether model routes to Google/Gemini,
// which validates function-declaration schemas more strictly than OpenAI.
func GoogleModelNeedsSchemaCompat(model string) bool {
	model = strings.TrimSpace(model)
	return strings.HasPrefix(model, "google/") ||
		strings.HasPrefix(model, "google-ai/") ||
		strings.HasPrefix(model, "models/gemini-") ||
		strings.HasPrefix(model, "gemini-")
}

// SanitizeGoogleSchema rewrites schema so Google/Gemini accepts it (dropping
// `required` nested directly under an array's `items`), returning a deep copy
// when any repair was applied and the repairs recorded. It never mutates the
// caller's schema.
func SanitizeGoogleSchema(toolName string, schema map[string]any) (map[string]any, []SchemaRepair) {
	if len(schema) == 0 {
		return schema, nil
	}
	copied, ok := copyJSONMap(schema)
	if !ok {
		return schema, nil
	}
	repairs := dropArrayItemRequired(copied, "$", toolName, false)
	if len(repairs) == 0 {
		return schema, nil
	}
	return copied, repairs
}

// GoogleRepairActions returns the distinct repair action names in order of
// first appearance.
func GoogleRepairActions(repairs []SchemaRepair) []string {
	seen := make(map[string]struct{}, len(repairs))
	actions := make([]string, 0, len(repairs))
	for _, repair := range repairs {
		if _, ok := seen[repair.Action]; ok {
			continue
		}
		seen[repair.Action] = struct{}{}
		actions = append(actions, repair.Action)
	}
	return actions
}

func dropArrayItemRequired(schema map[string]any, path, toolName string, inArrayItems bool) []SchemaRepair {
	var repairs []SchemaRepair
	if inArrayItems {
		if _, ok := schema["required"]; ok {
			delete(schema, "required")
			repairs = append(repairs, SchemaRepair{
				ToolName: toolName,
				Path:     path + ".required",
				Action:   "drop_array_item_required_for_google_compat",
			})
		}
	}
	for _, key := range subschemaKeys {
		if sub, ok := schema[key].(map[string]any); ok {
			repairs = append(repairs, dropArrayItemRequired(sub, path+"."+key, toolName, key == "items")...)
		}
	}
	for _, key := range subschemaListKeys {
		isItems := key == "items" || key == "prefixItems"
		switch list := schema[key].(type) {
		case []any:
			for idx, elem := range list {
				if sub, ok := elem.(map[string]any); ok {
					repairs = append(repairs, dropArrayItemRequired(sub, fmt.Sprintf("%s.%s[%d]", path, key, idx), toolName, isItems)...)
				}
			}
		case []map[string]any:
			for idx, sub := range list {
				repairs = append(repairs, dropArrayItemRequired(sub, fmt.Sprintf("%s.%s[%d]", path, key, idx), toolName, isItems)...)
			}
		}
	}
	for _, key := range subschemaMapKeys {
		named, ok := schema[key].(map[string]any)
		if !ok {
			continue
		}
		for _, name := range slices.Sorted(maps.Keys(named)) {
			if sub, ok := named[name].(map[string]any); ok {
				repairs = append(repairs, dropArrayItemRequired(sub, path+"."+key+"."+name, toolName, false)...)
			}
		}
	}
	return repairs
}

func copyJSONMap(in map[string]any) (map[string]any, bool) {
	out := make(map[string]any, len(in))
	for key, value := range in {
		copied, ok := copyJSONValue(value)
		if !ok {
			return nil, false
		}
		out[key] = copied
	}
	return out, true
}

func copyJSONValue(value any) (any, bool) {
	switch typed := value.(type) {
	case nil, string, bool, float64, float32, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, json.Number:
		return typed, true
	case []string:
		out := make([]string, len(typed))
		copy(out, typed)
		return out, true
	case map[string]string:
		return maps.Clone(typed), true
	case []any:
		out := make([]any, len(typed))
		for i, value := range typed {
			copied, ok := copyJSONValue(value)
			if !ok {
				return nil, false
			}
			out[i] = copied
		}
		return out, true
	case []map[string]any:
		out := make([]map[string]any, len(typed))
		for i, value := range typed {
			copied, ok := copyJSONMap(value)
			if !ok {
				return nil, false
			}
			out[i] = copied
		}
		return out, true
	case map[string]any:
		return copyJSONMap(typed)
	default:
		return nil, false
	}
}
