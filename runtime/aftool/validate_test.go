package aftool

import (
	"errors"
	"strings"
	"testing"
)

func TestValidateJSONObjectArgsValid(t *testing.T) {
	valid := []string{
		"",
		"   ",
		"{}",
		`{"query":"hello","limit":10}`,
		`{"text":"NaN and Infinity inside a string are fine","neg":"-Infinity"}`,
		`{"escaped":"quote \" Infinity \" inside string"}`,
		`{"nested":{"arr":[1,2,3],"flag":true,"nil":null}}`,
		"{\"replacement\":\"\ufffd\"}",
	}
	for _, raw := range valid {
		if err := ValidateJSONObjectArgs(raw); err != nil {
			t.Fatalf("ValidateJSONObjectArgs(%q) unexpected error: %v", raw, err)
		}
	}
}

func TestValidateJSONObjectArgsInvalid(t *testing.T) {
	cases := []struct {
		name           string
		args           string
		reason         string
		wantMsgContain string
		notMsgContain  string
	}{
		{"truncated", `{"query":"hello`, ReasonMalformedJSON, "cut off", ""},
		{"malformed_token", `{"a": tru}`, ReasonMalformedJSON, "malformed JSON", "cut off"},
		{"trailing_comma", `{"n":1,}`, ReasonMalformedJSON, "malformed JSON", "cut off"},
		{"leading_non_json_whitespace", "\v{}", ReasonMalformedJSON, "malformed JSON", "cut off"},
		{"trailing_non_json_whitespace", "{}\v", ReasonTrailingData, "trailing data", ""},
		{"invalid_utf8", "{\"a\":\"\xff\"}", ReasonMalformedJSON, "malformed JSON", "cut off"},
		{"bare_nan", `{"score":NaN}`, ReasonNonFiniteNumber, "NaN or Infinity", ""},
		{"bare_nan_after_string", `{"a":"x"NaN}`, ReasonNonFiniteNumber, "NaN or Infinity", ""},
		{"bare_neg_nan", `{"score":-NaN}`, ReasonNonFiniteNumber, "NaN or Infinity", ""},
		{"bare_pos_nan", `{"score":+NaN}`, ReasonNonFiniteNumber, "NaN or Infinity", ""},
		{"bare_inf", `{"score":Infinity}`, ReasonNonFiniteNumber, "NaN or Infinity", ""},
		{"bare_neg_inf", `{"score":-Infinity}`, ReasonNonFiniteNumber, "NaN or Infinity", ""},
		{"bare_pos_inf", `{"score":+Infinity}`, ReasonNonFiniteNumber, "NaN or Infinity", ""},
		{"trailing_data", `{"a":1} {"b":2}`, ReasonTrailingData, "trailing data", ""},
		{"null", `null`, ReasonNotJSONObject, "expected a JSON object", ""},
		{"array", `[1,2,3]`, ReasonNotJSONObject, "expected a JSON object", ""},
		{"string", `"hello"`, ReasonNotJSONObject, "expected a JSON object", ""},
		{"number", `42`, ReasonNotJSONObject, "expected a JSON object", ""},
		{"bool", `true`, ReasonNotJSONObject, "expected a JSON object", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateJSONObjectArgs(tc.args)
			if err == nil {
				t.Fatalf("ValidateJSONObjectArgs(%q) = nil, want error", tc.args)
			}
			var inv *InvalidArgumentsError
			if !errors.As(err, &inv) {
				t.Fatalf("error type = %T, want *InvalidArgumentsError", err)
			}
			if inv.Reason != tc.reason {
				t.Fatalf("Reason = %q, want %q (msg=%q)", inv.Reason, tc.reason, inv.Message)
			}
			if tc.wantMsgContain != "" && !strings.Contains(inv.Message, tc.wantMsgContain) {
				t.Fatalf("Message = %q, want substring %q", inv.Message, tc.wantMsgContain)
			}
			if tc.notMsgContain != "" && strings.Contains(inv.Message, tc.notMsgContain) {
				t.Fatalf("Message = %q, must not contain %q", inv.Message, tc.notMsgContain)
			}
			if state := ClassifyError(err); state != StateNotDelivered {
				t.Fatalf("ClassifyError(InvalidArgumentsError) = %q, want %q", state, StateNotDelivered)
			}
		})
	}
}
