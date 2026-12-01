package decl

import (
	"errors"
	"reflect"
	"strings"
	"testing"
)

func TestParseTool(t *testing.T) {
	src := `.title System
Hello.

.tool manage_billing
.maxbytes 4096
.param view enum(overview, plans,topup) Which control to show.
.param note string?
.param filter object? Narrow the usage.
.param filter.since string ISO date.
.param items []object
.param items.qty int?	How many.

Show a billing control.
  Indented line.

.tool ping
`
	f, err := Parse([]byte(src))
	if err != nil {
		t.Fatal(err)
	}
	if len(f.Tools) != 2 {
		t.Fatalf("got %d tools, want 2", len(f.Tools))
	}
	tool := f.Tools[0]
	if tool.Name != "manage_billing" || tool.MaxBytes != 4096 {
		t.Fatalf("got name %q maxbytes %d", tool.Name, tool.MaxBytes)
	}
	if want := "Show a billing control.\n  Indented line."; tool.Description != want {
		t.Fatalf("description = %q, want %q", tool.Description, want)
	}
	if got := src[tool.Start:tool.End]; !strings.HasPrefix(got, ".tool manage_billing\n") || !strings.HasSuffix(got, "Indented line.\n\n") {
		t.Fatalf("section = %q", got)
	}
	type flat struct {
		Name, Desc string
		Type       Type
		Optional   bool
		Children   int
	}
	var got []flat
	for _, p := range tool.Params {
		got = append(got, flat{p.Name, p.Description, p.Type, p.Optional, len(p.Children)})
	}
	want := []flat{
		{"view", "Which control to show.", Type{Kind: Enum, Enum: []string{"overview", "plans", "topup"}}, false, 0},
		{"note", "", Type{Kind: String}, true, 0},
		{"filter", "Narrow the usage.", Type{Kind: Object}, true, 1},
		{"items", "", Type{Kind: Object, Array: true}, false, 1},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("params:\n got %+v\nwant %+v", got, want)
	}
	qty := tool.Params[3].Children[0]
	if qty.Name != "qty" || qty.Type.Kind != Int || !qty.Optional || qty.Description != "How many." {
		t.Fatalf("items.qty = %+v", qty)
	}
	if ping := f.Tools[1]; ping.Name != "ping" || ping.Description != "" || len(ping.Params) != 0 {
		t.Fatalf("ping = %+v", ping)
	}
}

func TestParseToolErrors(t *testing.T) {
	for _, tt := range []struct{ name, src, msg string }{
		{"missing name", ".tool\n", `tool name ""`},
		{"bad name", ".tool a b\n", `tool name "a b"`},
		{"missing param name", ".tool x\n.param\n", "expected .param <name>"},
		{"bad path", ".tool x\n.param a-b string\n", `parameter name "a-b"`},
		{"misplaced brackets", ".tool x\n.param a[]b.c\n", `[] goes right before a '.'`},
		{"trailing brackets", ".tool x\n.param a[] int\n", `write a []object instead of a[]`},
		{"scalar parent", ".tool x\n.param a int\n.param a.b\n", `inside "a", which is int, not an object`},
		{"scalar after children", ".tool x\n.param a.b\n.param a int\n", `must be object or []object, not int`},
		{"array mismatch", ".tool x\n.param a[].b\n.param a object\n", `declare it []object`},
		{"duplicate param", ".tool x\n.param a string\n.param a int\n", `parameter "a" is declared twice`},
		{"empty enum value", ".tool x\n.param a enum(b,,c)\n", "empty value"},
		{"repeated enum value", ".tool x\n.param a enum(b,b)\n", `repeats "b"`},
		{"unclosed enum", ".tool x\n.param a enum(b, c\n", "missing ')'"},
		{"bad maxbytes", ".tool x\n.maxbytes lots\n", ".maxbytes needs a positive integer"},
		{"duplicate tool", ".tool x\n.tool x\n", `tool "x" is declared twice`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Parse([]byte(tt.src))
			var de *Error
			if !errors.As(err, &de) || !strings.Contains(de.Msg, tt.msg) {
				t.Fatalf("got %v, want error containing %q", err, tt.msg)
			}
			if de.Offset < 0 || de.Offset > len(tt.src) {
				t.Fatalf("offset %d out of range", de.Offset)
			}
		})
	}
}

// Like prompt variables, tool parameters need no up-front declarations: the
// type defaults to string, and dotted paths imply their objects.
func TestParseToolInference(t *testing.T) {
	src := `.tool search
.param query What to search for.
.param limit? int At most this many.
.param filter.since ISO date.
.param filter.tags? []string
.param hits[].url
.param hits[].score? float
.param hits []object? Earlier hits to rerank.
.param opts.verbose? bool
.param strng is a typo
`
	f, err := Parse([]byte(src))
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	var walk func(prefix string, ps []*Param)
	walk = func(prefix string, ps []*Param) {
		for _, p := range ps {
			opt := ""
			if p.Optional {
				opt = "?"
			}
			got = append(got, prefix+p.Name+opt+" "+p.Type.String()+" "+p.Description)
			walk(prefix+p.Name+".", p.Children)
		}
	}
	walk("", f.Tools[0].Params)
	want := []string{
		"query string What to search for.",
		"limit? int At most this many.",
		"filter object ",
		"filter.since string ISO date.",
		"filter.tags? []string ",
		"hits? []object Earlier hits to rerank.",
		"hits.url string ",
		"hits.score? float ",
		"opts? object ",
		"opts.verbose? bool ",
		"strng string is a typo",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("params:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if w := f.Tools[0].Warnings; len(w) != 0 {
		t.Fatalf("unexpected warnings %v", w)
	}
	f, err = Parse([]byte(".tool x\n.param a strng The value.\n.param b Strings to match.\n.param c in UTC.\n"))
	if err != nil {
		t.Fatal(err)
	}
	if w := f.Tools[0].Warnings; len(w) != 1 || !strings.Contains(w[0].Msg, "did you mean type string") {
		t.Fatalf("warnings = %v", w)
	}
}

func TestSectionBounds(t *testing.T) {
	src := []byte("text\n.tool a\nbody\n.toolbox is text\n.title T\nx\n")
	if IsSectionStart(src, 0) || !IsSectionStart(src, 5) {
		t.Fatal("IsSectionStart")
	}
	// ".toolbox" is not a .tool line, so the section runs to .title.
	if end := SectionEnd(src, 5); string(src[end:]) != ".title T\nx\n" {
		t.Fatalf("SectionEnd = %d (%q)", end, src[end:])
	}
	f, err := Parse(src)
	if err != nil || len(f.Tools) != 1 || f.Tools[0].Description != "body\n.toolbox is text" {
		t.Fatalf("got %+v, %v", f.Tools, err)
	}
}

func TestParseSQLCTool(t *testing.T) {
	for _, tt := range []struct{ src, file, query string }{
		{".tool t\n.sqlc queries/notes.sql\n.auth owner_id\nDoes t.\n", "queries/notes.sql", ""},
		{".tool t\n.sqlc queries/notes.sql ListNotes\nDoes t.\n", "queries/notes.sql", "ListNotes"},
		{".tool t\n.sqlc ListNotes\nDoes t.\n", "", "ListNotes"},
		{".tool t\nDoes t.\n.sqlc db.ListNotes\n", "", "db.ListNotes"},
	} {
		f, err := Parse([]byte(tt.src))
		if err != nil {
			t.Errorf("%q: %v", tt.src, err)
			continue
		}
		tool := f.Tools[0]
		if tool.SQLCFile != tt.file || tool.SQLCQuery != tt.query || !tool.InSQL() || tool.SQL != "" || tool.Description != "Does t." {
			t.Errorf("%q: tool = %+v", tt.src, tool)
		}
		// Errors about the query point at the .sqlc line.
		if line := strings.Index(tt.src, ".sqlc"); tool.SQLOffset != line {
			t.Errorf("%q: offset %d, want %d", tt.src, tool.SQLOffset, line)
		}
	}
	for _, tt := range []struct{ src, msg string }{
		{".tool t\n.sqlc\n", ".sqlc links a query sqlc reads"},
		{".tool t\n.sqlc a.sql B C\n", ".sqlc links a query sqlc reads"},
		{".tool t\n.sqlc notes ListNotes\n", `"notes" is not a .sql file`},
		{".tool t\n.sqlc list-notes\n", `"list-notes" is neither a query name nor a .sql file`},
		{".tool t\n.sqlc a.sql db.ListNotes\n", `"db.ListNotes" is not a query name`},
		{".tool t\n.sqlc A\n.sqlc B\n", "only one .sqlc line"},
		{".tool t\n.sqlc A\n.sql :one\nSELECT 1\n", "not both"},
		{".tool t\n.sql :one\nSELECT 1\n.sqlc A\n", "not both"},
	} {
		if _, err := Parse([]byte(tt.src)); err == nil || !strings.Contains(err.Error(), tt.msg) {
			t.Errorf("%q: got %v, want %q", tt.src, err, tt.msg)
		}
	}
}

func TestParseSQLTool(t *testing.T) {
	src := ".tool pin_note\n.param note_id int Which note.\n.auth owner_id\nPins a note.\n.sql :execrows\nUPDATE notes SET pinned = true\nWHERE id = @note_id AND owner_id = @owner_id\n"
	f, err := Parse([]byte(src))
	if err != nil {
		t.Fatal(err)
	}
	tool := f.Tools[0]
	if tool.SQLKind != ":execrows" || tool.SQL != "UPDATE notes SET pinned = true\nWHERE id = @note_id AND owner_id = @owner_id" || tool.Description != "Pins a note." || len(tool.Auth) != 1 || tool.Auth[0] != "owner_id" {
		t.Fatalf("tool = %+v", tool)
	}
	for _, tt := range []struct{ src, msg string }{
		{".tool t\n.auth owner_id\nDoes t.\n", ".auth names arguments of the tool's query"},
		{".tool t\n.param owner_id\n.auth owner_id\nDoes t.\n.sql :one\nSELECT 1\n", "owner_id comes from the caller (.auth)"},
		{".tool t\nDoes t.\n.sql :batchone\nSELECT 1\n", ".sql needs the query's sqlc command"},
		{".tool t\nDoes t.\n.sql :one\n", "write the query on the lines after .sql"},
		{".tool t\nDoes t.\n.sql :one\nSELECT 1\n.auth owner_id\n", ".auth must come before .sql"},
		{".tool t\nDoes t.\n.sql :one\nSELECT @x\n.param x int\n", ".param must come before .sql"},
		{".route GET /a A\n.sql :one\nSELECT 1\n.public\n", ".public must come before .sql"},
		{".tool t\nDoes t.\n.sql :one\nSELECT 1\n.auth,owner_id\n", "malformed .auth directive"},
		{".tool t\nDoes t.\n.sql :one\nSELECT 1\n.sql:many\n", "malformed .sql directive"},
	} {
		if _, err := Parse([]byte(tt.src)); err == nil || !strings.Contains(err.Error(), tt.msg) {
			t.Errorf("%q: got %v, want %q", tt.src, err, tt.msg)
		}
	}
	// A qualified name split across lines is SQL, not a directive.
	f, err = Parse([]byte(".tool t\nDoes t.\n.sql :many\nSELECT t\n.authentic\nFROM things t\n"))
	if err != nil || !strings.Contains(f.Tools[0].SQL, ".authentic") {
		t.Errorf("continuation line: %v", err)
	}
	// An .output has no query.
	if f, err := Parse([]byte(".output o\n.field x\n.sql :one\n")); err == nil && f.Outputs[0].SQL != "" {
		t.Error(".output accepted .sql")
	}
}

func TestParseToolEmpty(t *testing.T) {
	f, err := Parse([]byte(".tool pin_note\nPins a note.\n.empty 404 is part of the message for a model\n.sql :execrows\nUPDATE notes SET pinned = true WHERE id = @id\n"))
	if err != nil {
		t.Fatal(err)
	}
	if e := f.Tools[0].Empty; e == nil || e.Msg != "404 is part of the message for a model" || e.Status != 0 || f.Tools[0].Description != "Pins a note." {
		t.Fatalf("got %+v, description %q", e, f.Tools[0].Description)
	}
	for src, msg := range map[string]string{
		".tool t\nT.\n.empty gone\n":                             ".empty says what the tool's query finding no row means",
		".tool t\nT.\n.empty\n.sql :one\nSELECT 1\n":             ".empty needs the message",
		".tool t\nT.\n.empty a\n.empty b\n.sql :one\nSELECT 1\n": "only one .empty line",
		".tool t\nT.\n.sql :one\nSELECT 1\n.empty gone\n":        ".empty must come before .sql",
	} {
		_, err := Parse([]byte(src))
		var de *Error
		if !errors.As(err, &de) || !strings.Contains(de.Msg, msg) {
			t.Errorf("%q: got %v, want %q", src, err, msg)
		}
	}
}

func TestParseToolSchema(t *testing.T) {
	src := ".tool run_code\n.param code The program.\n.param lang? The language.\n.schema {\"type\": \"object\",\n  \"properties\": {\"code\": {\"type\": \"string\"}, \"lang\": {\"type\": \"string\"}},\n  \"required\": [\"code\"]}\nRuns code.\n"
	f, err := Parse([]byte(src))
	if err != nil {
		t.Fatal(err)
	}
	tool := f.Tools[0]
	want := "{\"type\": \"object\",\n  \"properties\": {\"code\": {\"type\": \"string\"}, \"lang\": {\"type\": \"string\"}},\n  \"required\": [\"code\"]}"
	if tool.Schema != want || tool.Description != "Runs code." {
		t.Fatalf("tool = %+v", tool)
	}
	for _, tt := range []struct{ name, src, msg string }{
		{"not JSON", ".tool t\n.param a\n.schema {nope\n", ".schema needs a JSON object"},
		{"not an object", ".tool t\n.schema [1]\n", ".schema needs a JSON object"},
		{"missing a param", ".tool t\n.param a\n.param b\n.schema {\"type\":\"object\",\"properties\":{\"a\":{}},\"required\":[\"a\",\"b\"]}\n", "parameter b is not in its properties"},
		{"extra property", ".tool t\n.schema {\"type\":\"object\",\"properties\":{\"a\":{}}}\n", "property a has no .param line"},
		{"required differs", ".tool t\n.param a\n.schema {\"type\":\"object\",\"properties\":{\"a\":{}}}\n", "required is [], but the required .param lines are [a]"},
		{"not an object type", ".tool t\n.schema {\"type\":\"string\"}\n", `"type" must be "object"`},
		{"type differs", ".tool t\n.param count int\n.schema {\"type\":\"object\",\"properties\":{\"count\":{\"type\":\"string\"}},\"required\":[\"count\"]}\n", `count is int in .param, but its schema has type "string"`},
		{"array differs", ".tool t\n.param ids []int\n.schema {\"type\":\"object\",\"properties\":{\"ids\":{\"type\":\"array\",\"items\":{\"type\":\"string\"}}},\"required\":[\"ids\"]}\n", `ids[] is int in .param, but its schema has type "string"`},
		{"not an array", ".tool t\n.param ids []int\n.schema {\"type\":\"object\",\"properties\":{\"ids\":{\"type\":\"integer\"}},\"required\":[\"ids\"]}\n", `ids is []int in .param, but its schema has type "integer"`},
		{"null for a required param", ".tool t\n.param a\n.schema {\"type\":\"object\",\"properties\":{\"a\":{\"type\":[\"string\",\"null\"]}},\"required\":[\"a\"]}\n", `a is string in .param, but its schema has type "null"`},
		{"enum value", ".tool t\n.param mode enum(a, b)\n.schema {\"type\":\"object\",\"properties\":{\"mode\":{\"type\":\"string\",\"enum\":[\"a\",\"c\"]}},\"required\":[\"mode\"]}\n", `mode: enum value "c" is not in .param's enum`},
		{"enum without enum", ".tool t\n.param mode enum(a, b)\n.schema {\"type\":\"object\",\"properties\":{\"mode\":{\"type\":\"string\"}},\"required\":[\"mode\"]}\n", `mode is enum(a, b) in .param, but its schema has no "enum"`},
		{"array without items", ".tool t\n.param ids []int\n.schema {\"type\":\"object\",\"properties\":{\"ids\":{\"type\":\"array\"}},\"required\":[\"ids\"]}\n", `ids is an array, but its schema has no "items"`},
		{"nested property missing", ".tool t\n.param o object\n.param o.a int\n.schema {\"type\":\"object\",\"properties\":{\"o\":{\"type\":\"object\",\"properties\":{}}},\"required\":[\"o\"]}\n", "o.a is not in its properties"},
		{"nested extra property", ".tool t\n.param o object\n.param o.a int\n.schema {\"type\":\"object\",\"properties\":{\"o\":{\"type\":\"object\",\"properties\":{\"a\":{\"type\":\"integer\"},\"b\":{}},\"required\":[\"a\"]}},\"required\":[\"o\"]}\n", "property o.b has no .param line"},
		{"nested required differs", ".tool t\n.param o object\n.param o.a int\n.schema {\"type\":\"object\",\"properties\":{\"o\":{\"type\":\"object\",\"properties\":{\"a\":{\"type\":\"integer\"}}}},\"required\":[\"o\"]}\n", "o: required is [], but the required .param lines are [a]"},
		{"twice", ".tool t\n.schema {\"type\":\"object\"}\n.schema {\"type\":\"object\"}\n", "only one .schema"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Parse([]byte(tt.src))
			var de *Error
			if !errors.As(err, &de) || !strings.Contains(de.Msg, tt.msg) {
				t.Fatalf("got %v, want %q", err, tt.msg)
			}
		})
	}
	// Schemas the .param lines decode: a nullable optional, an integer for
	// a float, an untyped property, an object's typed properties, and a
	// narrower enum.
	ok := ".tool t\n.param n float\n.param note? string\n.param raw any\n.param opts object\n.param opts.limit int\n.param mode enum(a, b)\n" +
		".schema {\"type\":\"object\",\"properties\":{\"n\":{\"type\":\"integer\"},\"note\":{\"type\":[\"string\",\"null\"]},\"raw\":{\"type\":\"array\"}," +
		"\"opts\":{\"type\":\"object\",\"properties\":{\"limit\":{\"type\":\"integer\"}},\"required\":[\"limit\"]},\"mode\":{\"enum\":[\"a\"]}},\"required\":[\"n\",\"raw\",\"opts\",\"mode\"]}\n"
	if _, err := Parse([]byte(ok)); err != nil {
		t.Fatalf("compatible schema: %v", err)
	}
	bad := strings.Replace(ok, `"limit":{"type":"integer"}`, `"limit":{"type":"string"}`, 1)
	if _, err := Parse([]byte(bad)); err == nil || !strings.Contains(err.Error(), `opts.limit is int in .param, but its schema has type "string"`) {
		t.Fatalf("nested mismatch: %v", err)
	}
}

func TestParseToolset(t *testing.T) {
	src := ".tool run_code\nRuns code.\n\n.toolset fast_code\n.tools run_code, code_task\n.tools read_file\nA fast code turn's tools.\n"
	f, err := Parse([]byte(src))
	if err != nil {
		t.Fatal(err)
	}
	if len(f.Tools) != 1 || len(f.Toolsets) != 1 {
		t.Fatalf("file = %+v", f)
	}
	ts := f.Toolsets[0]
	if ts.Name != "fast_code" || strings.Join(ts.Tools, ",") != "run_code,code_task,read_file" || ts.Description != "A fast code turn's tools." {
		t.Fatalf("toolset = %+v", ts)
	}
	for _, tt := range []struct{ name, src, msg string }{
		{"no tools", ".toolset t\nNothing.\n", "toolset t needs a .tools line"},
		{"bad name", ".toolset no way\n.tools a\n", "toolset name \"no way\""},
		{"listed twice", ".toolset t\n.tools a, a\n", ".tools lists a twice"},
		{"declared twice", ".toolset t\n.tools a\n\n.toolset t\n.tools b\n", "toolset \"t\" is declared twice"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Parse([]byte(tt.src))
			var de *Error
			if !errors.As(err, &de) || !strings.Contains(de.Msg, tt.msg) {
				t.Fatalf("got %v, want %q", err, tt.msg)
			}
		})
	}
}
