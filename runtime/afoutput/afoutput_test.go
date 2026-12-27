package afoutput_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/omniaura/agentflow/runtime/afoutput"
)

const seoSchema = `{
  "type": "object",
  "required": ["keywords", "difficulty"],
  "properties": {
    "keywords": {"type": "array", "items": {"type": "string"}},
    "difficulty": {"type": "string", "enum": ["low", "high"]},
    "volume": {"type": "integer"},
    "rank": {"type": "integer", "maximum": 9007199254740992}
  },
  "additionalProperties": false
}`

func Example() {
	contract, err := afoutput.Parse([]byte(seoSchema))
	if err != nil {
		panic(err)
	}
	// Send contract.Instructions() with the question, then read the reply.
	out, err := contract.Decode("Here you go:\n```json\n{\"keywords\": [\"ai memory\"], \"difficulty\": \"low\"}\n```")
	fmt.Println(string(out), err)
	// Output: {"difficulty":"low","keywords":["ai memory"]} <nil>
}

func TestDecode(t *testing.T) {
	contract, err := afoutput.Parse([]byte(seoSchema))
	if err != nil {
		t.Fatal(err)
	}
	const good = `{"difficulty":"low","keywords":["a"]}`
	for name, tc := range map[string]struct{ answer, want, wantErr string }{
		"bare":                 {answer: good, want: good},
		"fenced":               {answer: "```json\n" + good + "\n```", want: good},
		"prose around it":      {answer: "Sure [see](x) {placeholder}: " + good + " Hope that helps!", want: good},
		"last match wins":      {answer: good + ` or rather {"keywords":["b"],"difficulty":"high"}`, want: `{"difficulty":"high","keywords":["b"]}`},
		"later non-match":      {answer: good + ` note {"other":1}`, want: good},
		"brackets in a string": {answer: `{"keywords":["}{[\"","` + "```" + `"],"difficulty":"low"}`, want: `{"difficulty":"low","keywords":["}{[\"","` + "```" + `"]}`},
		"large integer":        {answer: `{"keywords":[],"difficulty":"low","volume":9007199254740993}`, want: `{"difficulty":"low","keywords":[],"volume":9007199254740993}`},
		"repeated field":       {answer: `{"keywords":["unchecked",1],"keywords":[],"difficulty":"low"}`, want: `{"difficulty":"low","keywords":[]}`},
		"markup kept":          {answer: `{"keywords":["<a&b>"],"difficulty":"low"}`, want: `{"difficulty":"low","keywords":["<a&b>"]}`},
		"almost an integer":    {answer: `{"keywords":[],"difficulty":"low","volume":1.0000000000000001}`, wantErr: "volume"},
		"past the maximum":     {answer: `{"keywords":[],"difficulty":"low","rank":9007199254740993}`, wantErr: "rank"},
		"huge exponent":        {answer: `{"keywords":[],"difficulty":"low","volume":1e999999}`, wantErr: "out of range"},
		"tiny exponent":        {answer: `{"keywords":[1E-0999999],"difficulty":"low"}`, wantErr: "out of range"},
		"wrong enum":           {answer: `{"keywords":[],"difficulty":"medium"}`, wantErr: "does not match output_schema"},
		"missing field":        {answer: `{"keywords":[]}`, wantErr: "difficulty"},
		"extra field":          {answer: `{"keywords":[],"difficulty":"low","x":1}`, wantErr: "does not match output_schema"},
		"nested only":          {answer: `{"result":` + good + `}`, wantErr: "does not match output_schema"},
		"inside a list":        {answer: "[" + good + "]", wantErr: "no JSON object"},
		"prose":                {answer: "I could not check that.", wantErr: "no JSON object"},
		"truncated":            {answer: `{"keywords":["a"],"diff`, wantErr: "no JSON object"},
		"empty":                {wantErr: "no JSON object"},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := contract.Decode(tc.answer)
			if tc.wantErr == "" {
				if err != nil || string(got) != tc.want {
					t.Fatalf("Decode = %s, %v; want %s", got, err, tc.want)
				}
				return
			}
			var mismatch *afoutput.MismatchError
			if !errors.As(err, &mismatch) || !strings.Contains(err.Error(), tc.wantErr) || got != nil {
				t.Fatalf("Decode = %s, %v; want a mismatch naming %q", got, err, tc.wantErr)
			}
		})
	}
}

// Text built to be rescanned from every bracket is given up on, quickly.
func TestDecodeBoundsRescans(t *testing.T) {
	contract, err := afoutput.Parse([]byte(seoSchema))
	if err != nil {
		t.Fatal(err)
	}
	const n = 1 << 18
	for name, answer := range map[string]string{
		"never closed":      strings.Repeat("{", n),
		"wrong closer":      strings.Repeat("{", n) + "]",
		"balanced not JSON": strings.Repeat("{a", n) + strings.Repeat("}", n),
	} {
		start := time.Now()
		if _, err := contract.Decode(answer); err == nil {
			t.Errorf("%s: matched", name)
		}
		// Unbounded, each of these reads tens of billions of bytes.
		if took := time.Since(start); took > 5*time.Second {
			t.Errorf("%s: took %s", name, took)
		}
	}
}

func TestParseRefuses(t *testing.T) {
	deep := strings.Repeat(`{"type":"object","properties":{"a":`, 40) + `{}` + strings.Repeat(`}}`, 40)
	for name, tc := range map[string]struct{ schema, want string }{
		"empty":               {"", "not valid JSON"},
		"null":                {"null", "must be a JSON Schema object"},
		"boolean":             {"true", "must be a JSON Schema object"},
		"string":              {`"title"`, "must be a JSON Schema object"},
		"array root":          {`{"type":"array","items":{"type":"string"}}`, `"type":"object" at its root`},
		"no fields":           {`{"type":"object"}`, "at least one field"},
		"reference":           {`{"type":"object","properties":{"a":{"$ref":"#/$defs/a"}},"$defs":{"a":{"type":"string"}}}`, "$ref"},
		"self reference":      {`{"type":"object","properties":{"a":{"type":"string"}},"allOf":[{"$ref":"#"}]}`, "$ref"},
		"hidden by a repeat":  {`{"type":"object","properties":{"bad":{"$ref":"#/$defs/v"}},"properties":{"ok":{}},"$defs":{"v":{"type":"string"}}}`, "$ref"},
		"hidden by its case":  {`{"type":"object","properties":{"a":{"$REF":"#/$defs/v"}},"$defs":{"v":{"type":"string"}}}`, "$ref"},
		"draft-07 dependency": {`{"$schema":"http://json-schema.org/draft-07/schema#","type":"object","properties":{"enum":{}},"dependencies":{"enum":{"type":"strnig"}}}`, "unknown type"},
		"bad keyword":         {`{"type":"object","properties":{"a":{"type":"string","minLength":"x"}}}`, "not a JSON Schema"},
		"bad type":            {`{"type":"object","properties":{"a":{"type":"strnig"}}}`, `unknown type "strnig"`},
		"bad pattern":         {`{"type":"object","properties":{"a":{"type":"string","pattern":"("}}}`, "not a usable JSON Schema"},
		"unknown version":     {`{"$schema":"http://json-schema.org/draft-03/schema#","type":"object","properties":{"a":{}}}`, "unsupported $schema"},
		"too deep":            {deep, "too deeply"},
		"too large":           {`{"type":"object","properties":{"a":{"description":"` + strings.Repeat("x", afoutput.MaxSchemaBytes) + `"}}}`, "too large"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := afoutput.Parse([]byte(tc.schema))
			var refused *afoutput.SchemaError
			if !errors.As(err, &refused) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Parse error = %v, want one naming %q", err, tc.want)
			}
		})
	}
}

// Names and data that look like keywords are neither.
func TestParseAcceptsKeywordLikeNames(t *testing.T) {
	contract, err := afoutput.Parse([]byte(`{"type":"object","required":["type"],"properties":{"type":{"type":["string","null"]},"$ref":{"const":{"$ref":"x"}}}}`))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := contract.Decode(`{"type":null,"$ref":{"$ref":"x"}}`); err != nil {
		t.Fatal(err)
	}
}

func TestInstructionsCarryTheSchema(t *testing.T) {
	contract, err := afoutput.Parse([]byte(seoSchema))
	if err != nil {
		t.Fatal(err)
	}
	if !json.Valid(contract.Schema()) || strings.Contains(string(contract.Schema()), "\n") {
		t.Fatalf("schema was not compacted: %s", contract.Schema())
	}
	if !strings.HasSuffix(contract.Instructions(), string(contract.Schema())) {
		t.Fatal("instructions do not end with the schema")
	}
}
