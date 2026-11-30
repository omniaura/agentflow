package aftool

import (
	"errors"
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
	}
	for _, raw := range valid {
		if err := ValidateJSONObjectArgs(raw); err != nil {
			t.Fatalf("ValidateJSONObjectArgs(%q) unexpected error: %v", raw, err)
		}
	}
}

func TestValidateJSONObjectArgsInvalid(t *testing.T) {
	cases := []struct {
		name   string
		args   string
		reason string
	}{
		{"truncated", `{"query":"hello`, ReasonMalformedJSON},
		{"bare_nan", `{"score":NaN}`, ReasonNonFiniteNumber},
		{"bare_neg_nan", `{"score":-NaN}`, ReasonNonFiniteNumber},
		{"bare_pos_nan", `{"score":+NaN}`, ReasonNonFiniteNumber},
		{"bare_inf", `{"score":Infinity}`, ReasonNonFiniteNumber},
		{"bare_neg_inf", `{"score":-Infinity}`, ReasonNonFiniteNumber},
		{"bare_pos_inf", `{"score":+Infinity}`, ReasonNonFiniteNumber},
		{"trailing_data", `{"a":1} {"b":2}`, ReasonTrailingData},
		{"null", `null`, ReasonNotJSONObject},
		{"array", `[1,2,3]`, ReasonNotJSONObject},
		{"string", `"hello"`, ReasonNotJSONObject},
		{"number", `42`, ReasonNotJSONObject},
		{"bool", `true`, ReasonNotJSONObject},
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
			if state := ClassifyError(err); state != StateNotDelivered {
				t.Fatalf("ClassifyError(InvalidArgumentsError) = %q, want %q", state, StateNotDelivered)
			}
		})
	}
}
