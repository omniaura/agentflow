package aftool

import (
	"encoding/json"
	"math"
	"strings"
	"testing"
)

func TestSanitizeNumericBounds(t *testing.T) {
	orig := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"id": map[string]any{
				"type":             "integer",
				"minimum":          int64(math.MinInt64),
				"maximum":          int64(math.MaxInt64),
				"exclusiveMaximum": json.Number("9223372036854775807"),
			},
			"safe": map[string]any{
				"type":    "integer",
				"minimum": int64(-MaxSafeNumericBound),
				"maximum": int64(MaxSafeNumericBound),
			},
			"data": map[string]any{
				"type":    "object",
				"default": map[string]any{"maximum": int64(math.MaxInt64)},
			},
		},
		"anyOf": []any{
			map[string]any{"type": "number", "maximum": float64(1e20)},
		},
	}

	cleaned, changed := SanitizeNumericBounds(orig)
	if !changed {
		t.Fatal("expected change")
	}
	// Original untouched.
	origID := orig["properties"].(map[string]any)["id"].(map[string]any)
	if _, ok := origID["maximum"]; !ok {
		t.Fatal("original schema mutated")
	}
	cleanedProps := cleaned["properties"].(map[string]any)
	idProp := cleanedProps["id"].(map[string]any)
	for _, k := range []string{"minimum", "maximum", "exclusiveMaximum"} {
		if _, ok := idProp[k]; ok {
			t.Errorf("id still has %s", k)
		}
	}
	safeProp := cleanedProps["safe"].(map[string]any)
	if safeProp["minimum"] != int64(-MaxSafeNumericBound) || safeProp["maximum"] != int64(MaxSafeNumericBound) {
		t.Errorf("safe bounds changed: %+v", safeProp)
	}
	// Non-schema default value preserved untouched.
	defaultVal := cleanedProps["data"].(map[string]any)["default"].(map[string]any)
	if defaultVal["maximum"] != int64(math.MaxInt64) {
		t.Errorf("non-schema default mutated: %+v", defaultVal)
	}
	if _, ok := cleaned["anyOf"].([]any)[0].(map[string]any)["maximum"]; ok {
		t.Error("anyOf maximum should have been removed")
	}

	// Typed []map[string]any subschema lists are sanitized too.
	typedList := map[string]any{
		"anyOf": []map[string]any{
			{"type": "number", "maximum": float64(1e20)},
		},
	}
	cleanedTyped, changedTyped := SanitizeNumericBounds(typedList)
	if !changedTyped {
		t.Fatal("expected typed []map[string]any anyOf to be sanitized")
	}
	if _, ok := cleanedTyped["anyOf"].([]map[string]any)[0]["maximum"]; ok {
		t.Error("typed anyOf maximum still present")
	}

	// Clean schema returns changed=false.
	if _, changed := SanitizeNumericBounds(map[string]any{"type": "integer", "maximum": 100}); changed {
		t.Fatal("clean schema reported changed")
	}
}

func TestSanitizeSchemaJSONBounds(t *testing.T) {
	raw := json.RawMessage(`{"type":"object","properties":{"id":{"type":"integer","maximum":9223372036854775807}}}`)
	out, changed := SanitizeSchemaJSONBounds(raw)
	if !changed || strings.Contains(string(out), "9223372036854775807") {
		t.Fatalf("changed=%v out=%s", changed, out)
	}
	clean := json.RawMessage(`{"type":"object","properties":{"id":{"type":"integer","maximum":10}}}`)
	out2, changed2 := SanitizeSchemaJSONBounds(clean)
	if changed2 || string(out2) != string(clean) {
		t.Fatalf("clean schema changed=%v out=%s", changed2, out2)
	}
}

func TestSanitizeGoogleSchema(t *testing.T) {
	if !GoogleModelNeedsSchemaCompat("google/gemini-2.5-flash") ||
		!GoogleModelNeedsSchemaCompat("gemini-2.5-pro") ||
		GoogleModelNeedsSchemaCompat("openai/gpt-5") {
		t.Fatal("GoogleModelNeedsSchemaCompat mismatch")
	}
	orig := map[string]any{
		"type":     "object",
		"required": []string{"files"},
		"properties": map[string]any{
			"files": map[string]any{
				"type": "array",
				"items": map[string]any{
					"type":     "object",
					"required": []any{"path"},
					"properties": map[string]any{
						"path": map[string]any{"type": "string"},
					},
				},
			},
		},
	}
	repaired, repairs := SanitizeGoogleSchema("push_files", orig)
	if len(repairs) != 1 || repairs[0].ToolName != "push_files" || repairs[0].Path != "$.properties.files.items.required" {
		t.Fatalf("repairs = %+v", repairs)
	}
	if actions := GoogleRepairActions(repairs); len(actions) != 1 || actions[0] != "drop_array_item_required_for_google_compat" {
		t.Fatalf("actions = %v", actions)
	}
	// Original untouched.
	if _, ok := orig["properties"].(map[string]any)["files"].(map[string]any)["items"].(map[string]any)["required"]; !ok {
		t.Fatal("original schema mutated")
	}
	// Top-level required preserved; items.required dropped.
	if _, ok := repaired["required"]; !ok {
		t.Fatal("top-level required dropped")
	}
	if _, ok := repaired["properties"].(map[string]any)["files"].(map[string]any)["items"].(map[string]any)["required"]; ok {
		t.Fatal("items.required still present")
	}

	// A property literally named "items" is NOT an array's items schema: its required stays intact.
	propItems := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"items": map[string]any{
				"type":     "object",
				"required": []any{"sku"},
				"properties": map[string]any{
					"sku": map[string]any{"type": "string"},
				},
			},
		},
	}
	kept, rep2 := SanitizeGoogleSchema("order", propItems)
	if len(rep2) != 0 {
		t.Fatalf("property named items was falsely repaired: %+v", rep2)
	}
	if _, ok := kept["properties"].(map[string]any)["items"].(map[string]any)["required"]; !ok {
		t.Fatal("property named items lost required")
	}

	// Tuple prefixItems required is dropped too.
	tuple := map[string]any{
		"type": "array",
		"prefixItems": []any{
			map[string]any{"type": "object", "required": []any{"k"}},
		},
	}
	repairedTuple, repTuple := SanitizeGoogleSchema("tuple", tuple)
	if len(repTuple) != 1 || repairedTuple["prefixItems"].([]any)[0].(map[string]any)["required"] != nil {
		t.Fatalf("prefixItems required was not dropped: %+v", repTuple)
	}

	// Unsupported mutable types are not aliased: SanitizeGoogleSchema returns input unchanged.
	custom := map[string]any{
		"type": "array",
		"items": map[string]any{
			"type":     "object",
			"required": []any{"x"},
			"x-custom": []int{1, 2, 3},
		},
	}
	unchanged, rep3 := SanitizeGoogleSchema("custom", custom)
	if len(rep3) != 0 || unchanged["items"].(map[string]any)["required"] == nil {
		t.Fatalf("expected unsupported mutable type to skip repair safely: rep3=%+v", rep3)
	}
}
