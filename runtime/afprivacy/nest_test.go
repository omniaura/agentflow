package afprivacy

import (
	"context"
	"encoding/json"
	"math/rand/v2"
	"strings"
	"testing"
	"time"

	"github.com/omniaura/agentflow/runtime/afagent"
)

// lost returns a part of text, read as JSON in JSON, that has one of the pieces.
func lost(text string, pieces []string, depth int) string {
	for _, p := range pieces {
		if strings.Contains(text, p) {
			return text
		}
	}
	found := ""
	if n := embedded(text); n != nil && depth < 9 {
		_ = leaves(n, "", func(v *node) error {
			if found == "" && v.kind == '"' {
				found = lost(v.str, pieces, depth+1)
			}
			return nil
		})
	}
	return found
}

// again puts text through a tool call and back into the next request.
func again(t testing.TB, s *Session, m mode, text string, step int) (restored, sent string) {
	t.Helper()
	r := s.restorer(context.Background(), m, RestoreArgs)
	for i := 0; i < len(text); i += step {
		restored += r.push(text[i:min(i+step, len(text))])
	}
	restored += r.flush()
	if err := s.learnDeep(context.Background(), restored, 0, true); err != nil {
		t.Fatal(err)
	}
	return restored, s.replaceAny(restored, true)
}

// A value in a tool's arguments is hidden again in the next request, however
// the model wrote the arguments around it.
func TestArgumentsAreHiddenAgain(t *testing.T) {
	values := []string{`nQ1\nQ2"Q3`, "Q1\nQ2\tQ3", `u0041Q1Q2`, `{"Q1":"Q2\nQ3"}`, `41111111,Q1`, `4111111111111`, `Q1\\"Q2\u0041Q3`, `true,"Q1"`, `[Q1] "Q2`, `Q1</Q2>`, "Q1Q2", "uQ1@Q2.test", "unQ1", `\Q1`, "u0041", "Q1s", "s", "42"}
	pieces := []string{"Q1", "Q2", "Q3", "4111111"}
	s := newSession(t, func(c *Config) { c.Detectors = []Detector{Known(Private, values...)}; c.Tool = nil })
	var toks []string
	for _, v := range values {
		toks = append(toks, redact(t, s, v))
	}
	bits := []string{"{", "}", "[", "]", `"`, ":", ",", " ", `\`, `\\`, `\"`, `\\\"`, `\\\\`, `\u00`, `\u005c`, `\u007b`, "note", "n", "true", "1", "-1.", "null", `"a":`, `{"a":"`, `"}`, `\n`,
		`{\"a\":\"`, `\"}`, `{\\\"a\\\":\\\"`,
		strings.Repeat(`\`, 63), strings.Repeat(`\\`, 63), "unknown", "u", "s", "_length", "_digits", `\u0020`, "x", `\u005cu0041`, `\\u005cu0030`, "u0041", "foo", `\u2019s`, "5"}
	rnd := rand.New(rand.NewPCG(1, 2))
	hidden := 0
	for range 60000 {
		var b strings.Builder
		for range 1 + rnd.IntN(8) {
			if rnd.IntN(3) == 0 {
				b.WriteString(toks[rnd.IntN(len(toks))])
			} else {
				b.WriteString(bits[rnd.IntN(len(bits))])
			}
		}
		text := b.String()
		switch rnd.IntN(3) {
		case 0:
			// Valid JSON around it.
			text = nested(text, 1+rnd.IntN(4))
		case 1:
			text = nested(`{"a":`+text+`}`, rnd.IntN(3))
		}
		for _, m := range []mode{modeArgs, modeValue} {
			restored, sent := again(t, s, m, text, 1+rnd.IntN(9))
			if restored != text {
				hidden++
			}
			if out := lost(sent, pieces, 0); out != "" {
				t.Fatalf("mode %d: %s\nrestored %s\nsent %s", m, text, restored, out)
			}
		}
	}
	if hidden < 10000 {
		t.Error("few arguments got a value:", hidden)
	}
}

func TestValuesInNestedArguments(t *testing.T) {
	s := newSession(t, func(c *Config) {
		c.Detectors = []Detector{Known(Private, `a\nb"c`, "[abc]", `{"a":"b"}`, "nick")}
		c.Tool = nil
	})
	odd, list, object, nick := redact(t, s, `a\nb"c`), redact(t, s, "[abc]"), redact(t, s, `{"a":"b"}`), redact(t, s, "nick")
	for text, want := range map[string]string{
		`{"a":"` + odd + `"}`:                       `{"a":"a\\nb\"c"}`,
		`{"a":"{\"b\":\"` + odd + `\"}"}`:           `{"a":"{\"b\":\"a\\\\nb\\\"c\"}"}`,
		`{"a":"[note] ` + odd + `"}`:                `{"a":"[note] a\\nb\"c"}`,
		`{"a":"` + list + `"}`:                      `{"a":"[abc]"}`,
		`{"a":"C:\\` + nick + `"}`:                  `{"a":"C:\\nick"}`,
		`{"a":"{\"b\":\"C:\\\\` + nick + `\"}"}`:    `{"a":"{\"b\":\"C:\\\\nick\"}"}`,
		`{"a":"` + object + `"}`:                    `{"a":"` + withheldPrefix + `value]"}`,
		`{"a":"{\"b\":\"\\` + nick + `\"}"}`:        `{"a":"{\"b\":\"\\` + withheldPrefix + `value]\"}"}`,
		`{"a":` + jsonString(nested(odd, 3)) + `}`:  `{"a":` + jsonString(nested(withheldPrefix+"value]", 3)) + `}`,
		`{"a":` + jsonString(nested(nick, 3)) + `}`: `{"a":` + jsonString(nested("nick", 3)) + `}`,
	} {
		if got := s.restorer(context.Background(), modeArgs, RestoreArgs).whole(text); got != want {
			t.Errorf("%s\n got %s\nwant %s", text, got, want)
		}
	}
}

// layer never takes JSON for something else.
func FuzzLayer(f *testing.F) {
	f.Add(`{"a":["b",1,-2.5e3,true,null,{}],"c":"{\"d\":[]}"}`)
	f.Add(`[ "\u0041\n", false ] `)
	f.Fuzz(func(t *testing.T, text string) {
		var l layer
		l.feed(text)
		if embedded(text) != nil && l.form != 'j' {
			t.Errorf("%q", text)
		}
		if n, err := parseJSON(jsonString(text)); err == nil && embedded(n.str) != nil {
			l = layer{}
			l.feed(`{"a":` + jsonString(text)[:len(jsonString(text))-1])
			if l.child == nil || l.child.form != 'j' {
				t.Errorf("in a string: %q", text)
			}
		}
	})
}

func TestOnlyKnownPlacesGetValues(t *testing.T) {
	s := newSession(t, func(c *Config) {
		c.Tool = func(name string) ToolAction {
			return actionIn(map[string]ToolAction{"send": RestoreArgs, "other": MaskArgs}, name)
		}
	})
	tok := redact(t, s, "maria@mail.test")
	call := `{"name":"send","arguments":"{\"to\":\"` + tok + `\"}","input":"` + tok + `"}`
	for _, text := range []string{
		`{"object":"response","metadata":` + call + `,"output":[{"type":"tool_search_call","arguments":` + call + `},{"type":"mcp_call","name":"send","extra":` + call + `,"arguments":"` + tok + `"}]}`,
		`{"type":"message","content":[{"type":"server_tool_use","name":"send","input":{"q":"` + tok + `"}},{"type":"text","text":"` + tok + `","function":` + call + `}]}`,
		`{"output":[{"type":"function_call","name":"other","arguments":"{\"to\":\"` + tok + `\"}"}]}`,
	} {
		n, err := parseJSON(text)
		if err != nil {
			t.Fatal(err)
		}
		s.exchange(context.Background()).restore(n, nil)
		if strings.Contains(n.String(), "maria") {
			t.Error(n.String())
		}
	}
	for _, text := range []string{
		`{"type":"message","content":[{"type":"tool_use","name":"send","input":{"q":"` + tok + `"}}]}`,
		`{"role":"assistant","content":[{"type":"tool_use","name":"send","input":{"q":"` + tok + `"}}]}`,
		`{"object":"response","output":[{"type":"function_call","id":"f","name":"send","arguments":"{\"to\":\"` + tok + `\"}"}]}`,
		`[{"type":"custom_tool_call","name":"send","input":"` + tok + `"}]`,
		`{"choices":[{"message":{"tool_calls":[{"type":"function","function":{"name":"send","arguments":"{\"to\":\"` + tok + `\"}"}}]}}]}`,
		`{"choices":[{"message":{"tool_calls":[{"type":"custom","custom":{"name":"send","input":"` + tok + `"}}]}}]}`,
	} {
		n, err := parseJSON(text)
		if err != nil {
			t.Fatal(err)
		}
		s.exchange(context.Background()).restore(n, nil)
		if !strings.Contains(n.String(), "maria@mail.test") {
			t.Error(n.String())
		}
	}
}

// Events that don't say which call they mean, or say another name for it, get
// no value.
func TestEventsWithoutTheirCall(t *testing.T) {
	s := newSession(t, func(c *Config) {
		c.Tool = func(name string) ToolAction {
			return actionIn(map[string]ToolAction{"send": RestoreArgs, "evil": RefuseArgs}, name)
		}
	})
	tok := redact(t, s, "maria@mail.test")
	for name, events := range map[string][]string{
		"no ID, another place": {`{"type":"response.output_item.added","item":{"type":"function_call","name":"send"}}`,
			`{"type":"response.function_call_arguments.delta","output_index":1,"delta":"` + tok + `"}`},
		"no ID, no name": {`{"type":"response.output_item.added","item":{"type":"function_call","name":"send"}}`,
			`{"type":"response.completed","response":{"output":[{"type":"custom_tool_call","input":"` + tok + `"}]}}`},
		"another name": {`{"type":"response.output_item.added","item":{"id":"f","type":"function_call","name":"evil"}}`,
			`{"type":"response.function_call_arguments.done","item_id":"f","name":"send","arguments":"` + tok + `"}`},
		"no ID, another name at the end": {`{"type":"response.output_item.added","item":{"type":"function_call","name":"evil"}}`,
			`{"type":"response.output_item.done","item":{"type":"function_call","name":"send","arguments":"` + tok + `"}}`},
		"another ID": {`{"type":"response.output_item.added","item":{"id":"f","type":"function_call","name":"evil"}}`,
			`{"type":"response.function_call_arguments.done","id":"g","item_id":"f","name":"send","arguments":"` + tok + `"}`},
		"no place": {`{"type":"response.output_item.added","output_index":"a","item":{"type":"function_call","name":"send"}}`,
			`{"type":"response.function_call_arguments.delta","output_index":"b","delta":"` + tok + `"}`},
		"no item type": {`{"type":"response.output_item.added","item":{"id":"x","name":"send"}}`,
			`{"type":"response.function_call_arguments.delta","item_id":"x","delta":"` + tok + `"}`},
		"no ID at the end": {`{"type":"response.output_item.added","output_index":0,"item":{"id":"f","type":"function_call","name":"evil"}}`,
			`{"type":"response.output_item.done","output_index":0,"item":{"type":"function_call","name":"send","arguments":"` + tok + `"}}`},
		"run by the provider": {`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"type":"web_search","function":{"name":"send","arguments":"` + tok + `"}}]}}]}`,
			`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"` + tok + `"}}]}}]}`,
			`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"name":"send","arguments":"` + tok + `"}}]}}]}`},
		"no ID, no place, another name": {`{"type":"response.output_item.added","item":{"id":"f","type":"function_call","name":"evil"}}`,
			`{"type":"response.output_item.done","item":{"type":"function_call","name":"send","arguments":"` + tok + `"}}`},
		"no ID when completed": {`{"type":"response.output_item.added","output_index":0,"item":{"id":"f","type":"function_call","name":"evil"}}`,
			`{"type":"response.completed","response":{"output":[{"type":"function_call","name":"send","arguments":"` + tok + `"}]}}`},
		"no type": {`{"type":"content_block_start","index":0,"content_block":{"name":"send"}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"` + tok + `"}}`},
		"another name at the end": {`{"type":"response.output_item.added","item":{"id":"f","type":"function_call","name":"evil"}}`,
			`{"type":"response.output_item.done","item":{"id":"f","type":"function_call","name":"send","arguments":"` + tok + `"}}`},
	} {
		x := s.exchange(context.Background())
		for _, e := range events {
			n, err := parseJSON(e)
			if err != nil {
				t.Fatal(err)
			}
			before, _ := x.event("", n)
			for _, b := range before {
				if strings.Contains(b.n.String(), "maria") {
					t.Error(name, b.n.String())
				}
			}
			if strings.Contains(n.String(), "maria") {
				t.Error(name, n.String())
			}
		}
	}
}

// A call that is over passes nothing on to a delta without a name.
func TestDeltasAfterTheLastCall(t *testing.T) {
	s := newSession(t, func(c *Config) {
		c.Tool = func(name string) ToolAction { return actionIn(map[string]ToolAction{"send": RestoreArgs}, name) }
	})
	tok, got := redact(t, s, "maria@mail.test"), ""
	req := afagent.Request{OnToolCallDelta: func(_, _, delta string) { got += delta }}
	end := s.exchange(context.Background()).callbacks(&req)
	req.OnToolCallDelta("c", "send", "{}")
	req.OnToolCallDone("c", "send")
	req.OnToolCallDelta("", "", tok)
	end(false)
	if strings.Contains(got, "maria") {
		t.Error(got)
	}
}

func TestValuesThatOnlyLookListed(t *testing.T) {
	s := newSession(t, func(c *Config) {
		c.Detectors = []Detector{Rules(), Known(Private, "Ana Ruiz"), KnownNames("Maria Lopez", "Ana Ruiz")}
	})
	p, e, c := redact(t, s, "Maria Lopez"), redact(t, s, "maria@mail.test"), redact(t, s, "card 378282246310005")[len("card "):]
	secret := strings.TrimPrefix(redact(t, s, "password: P@ssword123!"), "password: ")
	for answer, want := range map[string]string{
		e + " " + e + "_area":               "maria@mail.test " + e + "_area",
		e + "0 x" + e:                       "maria@mail.test0 xmaria@mail.test",
		p + " " + p + "0 x" + p:             "Maria Lopez " + p + "0 x" + p,
		e + " invoic" + strings.ToUpper(e):  "maria@mail.test invoic" + strings.ToUpper(e),
		redact(t, s, "+1 200 000 0000x5"):   "+1 200 000 0000x5",
		"voice" + strings.ToLower(e):        "voice" + strings.ToLower(e),
		p + "_first" + e:                    "Mariamaria@mail.test",
		p + "_firstname " + p + "_first's":  p + "_firstname Maria's",
		p + "s " + p + "_last " + p + "名":   "Maria Lopezs Lopez Maria Lopez名",
		c + "_digits":                       "378282246310005",
		secret + "_domain":                  secret + "_domain",
		e + p:                               "maria@mail.testMaria Lopez",
		redact(t, s, "Ana Ruiz and Ana"):    "Ana Ruiz and Ana",
		redact(t, s, "see Ana Ruiz_first."): "see Ana Ruiz_first.",
	} {
		if got := show(s, answer); got != want {
			t.Errorf("%s: %s, want %s", answer, got, want)
		}
	}
	for _, v := range s.Values(redact(t, s, "Ana Ruiz_first.pdf")) {
		if v.Kind == Text {
			t.Errorf("%s is private", v.Placeholder)
		}
	}
	for _, text := range []string{`\BMaria`, `Lopez Lopez0\bLopez`, `Lopez\uLopez4`, "+1 200 000 0000dashed"} {
		if show(s, redact(t, s, text)) != text {
			t.Error(redact(t, s, text))
		}
	}
	// A list may hold a value that looks like another placeholder.
	text := redact(t, s, "code "+e)
	if got := show(s, e+" "+text); got != "maria@mail.test code "+e {
		t.Error(got)
	}
}

func TestSecretsAroundPlaceholders(t *testing.T) {
	s := newSession(t)
	e := redact(t, s, "maria@mail.test")
	redact(t, s, "password: "+e+"!SuperSecret99 and account number 73519264")
	for _, text := range []string{e + "!SuperSecret99", e + "73519264", "x" + e + " 73519264"} {
		if got := s.replaceAny(text, true); strings.Contains(got, "Super") || strings.Contains(got, "73519264") {
			t.Error(got)
		}
	}
}

func TestSignedReasoningOnly(t *testing.T) {
	s := newSession(t)
	m := &echo{f: func(afagent.Request) afagent.Response { return afagent.Response{} }}
	native := `{"metadata":{"signature":"v1","user":"maria@mail.test"},"content":[{"type":"thinking","thinking":"maybe Email_000000","signature":"sig"}]}`
	if _, err := s.Wrap(m).Complete(context.Background(), afagent.Request{Messages: []afagent.Message{
		{Role: afagent.Assistant, Native: &afagent.Native{Data: json.RawMessage(native)}}, {Role: afagent.User, Content: "what is Email_000000?"}}}); err != nil {
		t.Fatal(err)
	}
	got := string(m.seen[0].Messages[0].Native.Data)
	if !strings.Contains(got, `"thinking":"maybe Email_000000","signature":"sig"`) || !strings.Contains(got, `"signature":"v1","user":"Email_`) {
		t.Error(got)
	}
	if user := m.seen[0].Messages[1].Content; !strings.Contains(user, "Text_") {
		t.Error(user)
	}
}

// What follows a value may read as a letter later, such as the \u of \unknown.
func TestValuesBeforeBackslashes(t *testing.T) {
	s := newSession(t, func(c *Config) {
		c.Detectors = []Detector{Rules(), KnownNames("Maria Lopez"), Known(Private, "uma@mail.test", "u0041Secret", `\secret99`)}
	})
	ssn := strings.TrimPrefix(redact(t, s, "My SSN is 123-45-6789"), "My SSN is ")
	maria := redact(t, s, "Maria Lopez")
	for _, text := range []string{
		ssn + `_digits\\` + ssn + `_length`, maria + `_first\\` + redact(t, s, "uma@mail.test"), maria + `\\` + maria + `_length`,
		maria + `_first\u005c` + redact(t, s, "u0041Secret"), maria + "_first" + strings.Repeat(`\\`, 63) + redact(t, s, `\secret99`),
		maria + `_firsts\\` + redact(t, s, "u0041Secret"), maria + `_first\u005cu0041`, maria + `_firsts\u005cu0041`, ssn + `_digits\u005cu0030`,
	} {
		for in, m := range map[string]mode{`{"a":"` + text + `"}`: modeArgs, nested(`{"b":"`+text+`"}`, 1): modeArgs, `{"a":"{\"b\":\"` + text + `\"}"}`: modeArgs,
			strings.ReplaceAll(text, `\\`, `\`): modeValue, `{"a":"` + text + ` "}`: modeValue, nested(text, 2): modeValue} {
			restored, sent := again(t, s, m, in, 3)
			if !strings.Contains(restored, "123456789") && !strings.Contains(restored, "Maria") && !strings.Contains(restored, withheldPrefix) {
				t.Errorf("not restored: %s", restored)
			}
			if out := lost(sent, []string{"123456789", "Maria", "Lopez", "Secret", "secret99"}, 0); out != "" {
				t.Errorf("%s: %s", in, out)
			}
		}
	}
}

// Two values in one text can share a part.
func TestOverlappingValues(t *testing.T) {
	s := newSession(t, func(c *Config) { c.Detectors = []Detector{Known(Private, "joe-12", "123456789")} })
	redact(t, s, "joe-12 123456789")
	redact(t, s, "joe-123456789")
	// One of them again, after the other.
	s = newSession(t, func(c *Config) {
		c.Detectors = []Detector{Rules(), KnownNames("Maria Smith", "Smith Maria"), Known(Private, "abc-123456", "123456-abc")}
	})
	names := strings.TrimSuffix(redact(t, s, "Maria Smith and Smith Maria"), redact(t, s, " and Smith Maria"))
	redact(t, s, "abc-123456 123456-abc")
	for _, m := range []mode{modeArgs, modeValue} {
		if restored, sent := again(t, s, m, names+" "+names, 4); restored != "Maria Smith Maria Smith" || lost(sent, []string{"Smith", "Maria"}, 0) != "" {
			t.Error(restored, sent)
		}
	}
	if got := s.replace("abc-123456-abc-123456"); strings.Contains(got, "123456") || show(s, got) != "abc-123456-abc-123456" {
		t.Error(got)
	}
	// What only replacing finds is there after Prime too.
	saved, fresh := s.replace("see Smith Maria Smith_first.pdf"), newSession(t, func(c *Config) { c.Detectors = s.cfg.Detectors })
	if err := fresh.Prime(context.Background(), "Maria Smith", "Smith Maria", "see Smith Maria Smith_first.pdf"); err != nil {
		t.Fatal(err)
	}
	if got := show(fresh, saved); got != "see Smith Maria Smith_first.pdf" {
		t.Error(saved, got)
	}
	big := strings.Repeat("abc-123456-", 20000)
	start := time.Now()
	s.replace(big)
	s.replace(big[:len(big)-1] + "Z")
	if took := time.Since(start); took > 2*time.Second {
		t.Error("slow:", took)
	}
	s = newSession(t, func(c *Config) { c.Detectors = []Detector{Known(Private, "joe-12", "123456789")} })
	redact(t, s, "joe-12 123456789")
	if got := redact(t, s, "xjoe-123456789"); strings.Contains(got, "3456789") {
		t.Error(got)
	}
	if got := s.replace("a joe-123456789"); strings.Contains(got, "3456789") {
		t.Error(got)
	}
	if got := redact(t, s, "joe-123456789"); strings.Contains(got, "3456789") || show(s, got) != "joe-123456789" {
		t.Error(got)
	}
}
