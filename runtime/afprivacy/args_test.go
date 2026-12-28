package afprivacy

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"regexp"
	"slices"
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
// the model wrote the arguments around it, and no piece of a call is lost.
func TestArgumentsAreHiddenAgain(t *testing.T) {
	values := []string{`nQ1\nQ2"Q3`, "Q1\nQ2\tQ3", `u0041Q1Q2`, `{"Q1":"Q2\nQ3"}`, `41111111,Q1`, `4111111111111`, `Q1\\"Q2\u0041Q3`, `true,"Q1"`, `[Q1] "Q2`, `Q1</Q2>`, "Q1Q2", "uQ1@Q2.test", "unQ1", `\Q1`, "u0041", "Q1s", "s", "42"}
	pieces := []string{"Q1", "Q2", "Q3", "4111111"}
	s := newSession(t, func(c *Config) { c.Detectors = []Detector{Known(Private, values...)}; c.Tool = nil })
	var toks []string
	for _, v := range values {
		toks = append(toks, redact(t, s, v))
	}
	bits := []string{"{", "}", "[", "]", `"`, ":", ",", " ", `\`, `\\`, `\"`, `\\\"`, `\\\\`, `\u00`, `\u005c`, `\u007b`, "note", "n", "true", "1", "-1.", "null", `"a":`, `{"a":"`, `"}`, `\n`,
		`{\"a\":\"`, `\"}`, `{\\\"a\\\":\\\"`, strings.Repeat(`\`, 63), "unknown", "s", "_first", `\u0020`, `\u005cu0041`, "5"}
	rnd := rand.New(rand.NewPCG(1, 2))
	restoredCount := 0
	for range 15000 {
		var b strings.Builder
		for range 1 + rnd.IntN(8) {
			switch rnd.IntN(6) {
			case 0:
				b.WriteString(toks[rnd.IntN(len(toks))])
			case 1, 2:
				b.WriteString(`"` + toks[rnd.IntN(len(toks))] + `"`)
			default:
				b.WriteString(bits[rnd.IntN(len(bits))])
			}
		}
		text := b.String()
		switch rnd.IntN(4) {
		case 0:
			// Valid JSON around it.
			text = nested(text, 1+rnd.IntN(4))
		case 1:
			text = nested(`{"a":`+text+`}`, rnd.IntN(3))
		case 2:
			text = `{"a":"` + toks[rnd.IntN(len(toks))] + `","b":` + jsonString(text) + `}`
		}
		for _, m := range []mode{modeArgs, modeValue} {
			restored, sent := again(t, s, m, text, 1+rnd.IntN(9))
			if whole := s.restorer(context.Background(), m, RestoreArgs).whole(text); whole != restored {
				t.Fatalf("%s\nin pieces %s\nwhole %s", text, restored, whole)
			}
			if restored != text {
				restoredCount++
			}
			// The host may quote the call in a message.
			for _, out := range []string{sent, redact(t, s, "It called "+restored+".")} {
				if out := lost(out, pieces, 0); out != "" {
					t.Fatalf("mode %d: %s\nrestored %s\nsent %s", m, text, restored, out)
				}
			}
			if json.Valid([]byte(text)) && !json.Valid([]byte(restored)) && m == modeArgs {
				t.Fatalf("%s is no JSON", restored)
			}
		}
	}
	if restoredCount < 3000 {
		t.Error("few arguments got a value:", restoredCount)
	}
}

func TestOnlyWholeFieldsGetValues(t *testing.T) {
	s := newSession(t, func(c *Config) {
		c.Detectors = []Detector{Rules(), Known(Private, `a\nb"c`, `{"a":"b"}`), KnownNames("Maria Lopez", "May Chen")}
	})
	e, odd, object, maria, may := redact(t, s, "maria@mail.test"), redact(t, s, `a\nb"c`), redact(t, s, `{"a":"b"}`), redact(t, s, "Maria Lopez"), redact(t, s, "May Chen")
	phone := redact(t, s, "(415) 555-0123")
	for text, want := range map[string]string{
		`{"to":"` + e + `"}`:                            `{"to":"maria@mail.test"}`,
		`{"to": ["` + e + `" , "` + maria + `_first"]}`: `{"to": ["maria@mail.test" , "Maria"]}`,
		`{"to":"` + strings.ToLower(e) + `"}`:           `{"to":"maria@mail.test"}`,
		`{"a":"` + odd + `","b":"` + object + `"}`:      `{"a":"a\\nb\"c","b":"{\"a\":\"b\"}"}`,
		`{"n":"` + may + `_first"}`:                     `{"n":"May Chen"}`,
		`{"n":"` + phone + `_digits"}`:                  `{"n":"4155550123"}`,
		`{"path":"C:\users\new","to":"` + e + `"}`:      `{"path":"C:\users\new","to":"maria@mail.test"}`,
	} {
		out := both(t, s, modeArgs, text)
		if out != want {
			t.Errorf("%s\n got %s\nwant %s", text, out, want)
		}
		if err := s.CheckToolCall(context.Background(), afagent.ToolCall{Name: "send", Arguments: out}); err != nil {
			t.Errorf("%s: %v", out, err)
		}
	}
	for _, text := range []string{
		`{"to":" ` + e + `"}`, `{"to":"` + e + `."}`, `{"to":"` + e + e + `"}`, `{"to":"<` + e + `>"}`, `{"to":` + e + `}`, `{"` + e + `":1}`, `{"` + e + `" :1}`, `"` + e + `"`, `{"to":"` + e,
		`{"to":"` + e + `"`, `{"a":"{\"to\":\"` + e + `\"}"}`, `{"to":"` + e + `0"}`, `{"to":"Email_000000"}`, `{"to":"` + phone + `_area"}`, `{"to":"` + e + `_length"}`, `{"to":"` + maria + `_first_last"}`,
		`{"to":"\u0045` + e[1:] + `"}`, `{"to":"` + e + `\"}`, `{"to":"` + strings.Repeat("a", 200) + e + `"}`, `{"q":"https://x.test/?q=` + e + `"}`,
	} {
		out := both(t, s, modeArgs, text)
		if out != text {
			t.Errorf("%s became %s", text, out)
		}
		if err := s.CheckToolCall(context.Background(), afagent.ToolCall{Name: "send", Arguments: out}); err == nil || strings.Contains(err.Error(), "maria") {
			t.Errorf("%s: %v", out, err)
		}
	}
	// A text that is one field, such as a custom tool's.
	for text, want := range map[string]string{e: "maria@mail.test", strings.Replace(e, "_", `\_`, 1): "maria@mail.test", e + " ": e + " ", "a " + e: "a " + e, "": ""} {
		if out := both(t, s, modeValue, text); out != want {
			t.Errorf("%s became %s", text, out)
		}
	}
	// One that was made up is said, wherever it stands, and what the user wrote
	// themselves is none.
	redact(t, s, "order PHONE_12345678")
	for args, want := range map[string]string{`{"a":"` + e + `.","b":"Email_000000"}`: "doesn't exist", `{"a":"Email_000000 ` + e + `"}`: "doesn't exist", `{"a":"` + e + `."}`: "exactly one code", `{"a":"order PHONE_12345678!"}`: ""} {
		if err := s.CheckToolCall(context.Background(), afagent.ToolCall{Name: "send", Arguments: args}); (err == nil) != (want == "") || err != nil && !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", args, err)
		}
	}
	// Constants and names of files are no placeholders, and a value may look like one.
	redact(t, s, `{"a":"Card_2026"}`)
	for _, args := range []string{`{"a":"EMAIL_2 IPADDR_ TEXT EMAIL_2024"}`, `{"file":"voicemail_2026.mp3","id":"card_202612"}`, `{"a":"{\"a\":\"b\"}"}`} {
		if err := s.CheckToolCall(context.Background(), afagent.ToolCall{Name: "send", Arguments: args}); err != nil {
			t.Errorf("%s: %v", args, err)
		}
	}
	custom := newSession(t, func(c *Config) { c.Kinds = []Kind{"WORKEMAIL"}; c.Tool = func(string) ToolAction { return RefuseArgs } })
	if custom.CheckToolCall(context.Background(), afagent.ToolCall{Arguments: `{"a":"work` + redact(t, custom, "maria@mail.test") + `"}`}) == nil {
		t.Error("a placeholder in a word was allowed")
	}
	before := s.Stats().Restored
	both(t, s, modeArgs, `{"`+e+`":1,"to":"`+e+`"`+strings.Repeat(" ", 200)+`}`)
	both(t, s, modeArgs, `{"to":"`+e+`"          }`)
	if got := s.Stats().Restored - before; got != 2 {
		t.Error("restored", got)
	}
}

// A tool that gets no values gets a description of each, wherever it stands.
func TestDescriptions(t *testing.T) {
	s := newSession(t, func(c *Config) { c.Tool, c.Detectors = nil, []Detector{Rules(), KnownNames("Maria Lopez")} })
	e, p := redact(t, s, "maria@mail.test"), redact(t, s, "(415) 555-0123")
	name := redact(t, s, "Maria Lopez")
	both(t, s, modeArgs, strings.Repeat("a", 90)+name+strings.Repeat("_first", 13), MaskArgs)
	for text, want := range map[string]string{
		`{"q":"news about ` + e + ` and ` + p + `_area","` + e + `":1}`: `{"q":"news about [private email] and [private phone number]","[private email]":1}`,
		strings.Repeat("a_", 300) + e + strings.Repeat("b", 300):        strings.Repeat("a_", 300) + "[private email]" + strings.Repeat("b", 300),
	} {
		if out := both(t, s, modeArgs, text, MaskArgs); out != want {
			t.Errorf("%s became %s", text, out)
		}
	}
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
	native := `{"metadata":{"signature":"v1","user":"maria@mail.test"},"content":[{"type":"thinking","thinking":"maybe Email_000000","signature":"sig"}]}`
	for asked, stays := range map[string]bool{
		"what is that?": true,
		// The code that the model made up is somebody's text now, and is replaced. That would
		// break the signature, so the reasoning goes.
		"what is Email_000000?": false,
	} {
		s := newSession(t)
		m := &echo{f: func(afagent.Request) afagent.Response { return afagent.Response{} }}
		if _, err := s.Wrap(m).Complete(context.Background(), afagent.Request{Messages: []afagent.Message{
			{Role: afagent.Assistant, Native: &afagent.Native{Data: json.RawMessage(native)}}, {Role: afagent.User, Content: asked}}}); err != nil {
			t.Fatal(err)
		}
		got := string(m.seen[0].Messages[0].Native.Data)
		if strings.Contains(got, `"thinking":"maybe Email_000000","signature":"sig"`) != stays || !strings.Contains(got, `"signature":"v1","user":"Email_`) {
			t.Errorf("%q: %s", asked, got)
		}
		if user := m.seen[0].Messages[1].Content; strings.Contains(user, "Text_") == stays {
			t.Errorf("%q: %s", asked, user)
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
	redact(t, s, "Maria Smith and Smith Maria")
	redact(t, s, "abc-123456 123456-abc")
	if got := s.replace("Maria Smith Maria Smith"); strings.Contains(got, "Smith") || strings.Contains(got, "Maria") {
		t.Error(got)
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
	// And what only its JSON labels give away.
	result := `{"accountNumber":"73519264","password":"My&Secret1!"}`
	first, later := newSession(t), newSession(t)
	if err := first.learnDeep(context.Background(), result, 0, false); err != nil {
		t.Fatal(err)
	}
	if err := later.Prime(context.Background(), result); err != nil {
		t.Fatal(err)
	}
	if out := first.replaceAny(result, false); strings.Contains(out, "73519264") || show(later, out) != result {
		t.Error(out)
	}
	if out := first.replace(`It got {"p":"My\u0026Secret1!"}`); strings.Contains(out, "Secret1") {
		t.Error(out)
	}
	redact(t, first, "account number: 123412341234")
	redact(t, first, "account number: 12341234é")
	if out := redact(t, first, "x123412341234y"); strings.Contains(out, "1234123") || show(first, out) != "x123412341234y" {
		t.Error(out, show(first, out))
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

// Text that is JSON is read as JSON, however its strings are written.
func TestRedactJSON(t *testing.T) {
	s := newSession(t, func(c *Config) { c.Detectors = []Detector{Rules(), KnownNames("Maria Lopez")} })
	redactJSON := func(text string) string {
		t.Helper()
		out, err := s.RedactJSON(context.Background(), text)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	for _, text := range []string{
		`{"to": "\u006daria@mail.test"}`, `{"a":"m\u0061ria\u0040mail.test","a":"x"}`, `{"{\"to\":\"m\\u0061ria\\u0040mail.test\"}":"x"}`,
		`{"a":"{\"b\":\"\\u006daria@mail.test\"}"}`, `[1.50, {"M\u0061ria Lopez" : null}]`, `{"phone": 4155550123}`, `{"password":"MySecret!9\"99"}`, `{"password":"\"MySecret!999\""}`, `{"a":"\"m\\u0061ria\\u0040mail.test\""}`, `{"\"m\\u0061ria\\u0040mail.test\"":1}`, `"\"m\\u0061ria\\u0040mail.test\""`, ` "m\u0061ria\u0040mail.test" `,
	} {
		out := redactJSON(text)
		if !json.Valid([]byte(out)) || lost("["+out+"]", []string{"aria", "4155550123", "MySecret"}, 0) != "" {
			t.Errorf("%s became %s", text, out)
		}
	}
	for _, text := range []string{`{ "a" : [1.50, "x"] }`, `["password", "a\"b"]`, `[not JSON]`, `{"a":1`, `"a" and "b"`, ` "a" `, `"`, ``, `7`} {
		if out := redactJSON(text); out != text {
			t.Errorf("%s became %s", text, out)
		}
	}
	if out := redactJSON(`print("maria@mail.test")`); strings.Contains(out, "maria") {
		t.Error(out)
	}
	if out := redactJSON("4155550123"); out != "4155550123" && strings.Contains(out, `"`) {
		t.Error("a number alone became JSON:", out)
	}
	// A value may be JSON itself, and may look like what is put around a string.
	odd := []string{`["key"]`, `{"key":"b"}`, `"quoted"`}
	s = newSession(t, func(c *Config) { c.Detectors = []Detector{Known(Private, odd...)} })
	for _, v := range odd {
		redact(t, s, v)
	}
	for _, text := range append(odd, `"key"`, ` ["key"] `, `{"a":["key"]}`, `{"a":"[\"key\"]"}`) {
		out := redactJSON(text)
		if !json.Valid([]byte(out)) || out != text && !strings.Contains(out, "Private_") {
			t.Errorf("%s became %s", text, out)
		}
	}
	for _, v := range odd {
		for _, text := range []string{v, " " + v + "\n"} {
			if out := redactJSON(text); strings.Contains(out, "key") || strings.Contains(out, "quoted") || !json.Valid([]byte(out)) {
				t.Errorf("%q became %q", text, out)
			}
		}
	}
}

// Text in quotes may be a JSON string or not: a value is found either way, in a
// request too.
func TestQuotedText(t *testing.T) {
	s := newSession(t, func(c *Config) {
		c.Detectors = []Detector{Rules(), Known(Private, `C:\temp\notes`, `"secret"`)}
	})
	for text, gone := range map[string]string{
		`{"password": "\"MyPass\\n99\""}`: "MyPass", `"password: MyPass\n99"`: "MyPass", `"My password is MyPass\n99"`: "MyPass", `{"pin": "\"[1234]\""}`: "1234", `{"password":"\"[123456]\""}`: "123456",
		`"C:\temp\notes"`: "temp", ` "secret" `: "secret", `{"password": "\"secret\""}`: "secret", `"to m\u0061ria@mail.test"`: "mail.test", `{"a":"\"x\\u0040y.test\""}`: "y.test",
		nested(`{"pin":"\"1234\""}`, 4): "1234",
	} {
		s := newSession(t, func(c *Config) { c.Detectors = s.cfg.Detectors })
		if err := s.learnDeep(context.Background(), text, 0, false); err != nil {
			t.Fatal(err)
		}
		if out := s.replaceAny(text, false); strings.Contains(out, gone) {
			t.Errorf("%s became %s", text, out)
		}
		if out, err := s.RedactJSON(context.Background(), text); err != nil || json.Valid([]byte(text)) && !json.Valid([]byte(out)) {
			t.Errorf("%s became %s: %v", text, out, err)
		}
	}
	// More than one value in one string, some only as it is written.
	for text, gone := range map[string][]string{
		`"password: MyPass\n99 m\u0061ria@mail.test"`: {"MyPass", "ria@", "aria"}, `"alice@mail.test \t@mail.test"`: {"alice", "mail.test"}, `{"msg": "\"\\t@mail.test maria\\u0040mail.test\""}`: {"mail.test"},
		`"C:\temp\notes m\u0061ria@mail.test"`: {"temp", "ria@"}, `"\ud83d\ude00maria@mail.test\ud83d\ude00"`: {"maria"}, `"maria@mail.test\n"`: {"maria"},
	} {
		s := newSession(t, func(c *Config) { c.Detectors = s.cfg.Detectors })
		out, err := s.RedactJSON(context.Background(), text)
		if err != nil || !json.Valid([]byte(out)) {
			t.Errorf("%s became %s: %v", text, out, err)
		}
		for _, part := range gone {
			if strings.Contains(out, part) {
				t.Errorf("%s became %s", text, out)
			}
		}
	}
	// JSON in the string has values too, which must not hide the others from view.
	for text, gone := range map[string][]string{
		`"{\"a\":\"alice@mail.test\",\"password\":\"MyPass\n99\"}"`:                                  {"alice", "MyPass"},
		`{"payload":"\"{\\\"a\\\":\\\"alice@mail.test\\\",\\\"password\\\":\\\"MyPass\\n99\\\"}\""}`: {"alice", "MyPass"},
		`"{\"a\":\"alice@mail.test\",\"b\":\"\t@mail.test\"}"`:                                       {"alice", "@mail"},
		`"\"password: MyPass\u002099! alice@mail.test\n\""`:                                          {"alice", "MyPass"},
		`"{\"a\":\"alice@mail.test\",\"p\":\"C:\temp\notes\"}"`:                                      {"alice", "temp"},
	} {
		for _, find := range []func(*Session) string{
			func(s *Session) string { out, _ := s.RedactJSON(context.Background(), text); return out },
			func(s *Session) string {
				_ = s.learnDeep(context.Background(), text, 0, false)
				return s.replaceAny(text, false)
			},
		} {
			out := find(newSession(t, func(c *Config) { c.Detectors = s.cfg.Detectors }))
			if !json.Valid([]byte(out)) || slices.ContainsFunc(gone, func(part string) bool { return strings.Contains(out, part) }) {
				t.Errorf("%s became %s", text, out)
			}
		}
	}
	// JSON in a string stays JSON, and all but the value stays as it was written.
	for text, want := range map[string]string{
		`"{\"password\":\"MySecret!999\",\"x\":\"\\u0061\/\"}"`: `"{\"password\":\"*\",\"x\":\"\\u0061\/\"}"`,
		`{"a\u0062":"\u0061 \/ m\u0061ria@mail.test \u0062"}`:   `{"a\u0062":"\u0061 \/ * \u0062"}`,
		`{"a":"{\"phone\":4155550123,\"b\":\"\\u0061\"}"}`:      `{"a":"{\"phone\":\"*\",\"b\":\"\\u0061\"}"}`,
		`"{\"a\":\"{\\\"password\\\":\\\"MySecret!999\\\"}\"}"`: `"{\"a\":\"{\\\"password\\\":\\\"*\\\"}\"}"`,
	} {
		s := newSession(t)
		out, err := s.RedactJSON(context.Background(), text)
		if got := regexp.MustCompile(`[A-Z][a-z]+_[0-9]{6}(_[a-z]+)?`).ReplaceAllString(out, "*"); err != nil || got != want {
			t.Errorf("%s became %s: %v", text, out, err)
		}
	}
	// What follows a value isn't a form of its placeholder.
	form := newSession(t)
	if out, _ := form.RedactJSON(context.Background(), `"alice@mail.test \t@mail.test_spelled"`); !strings.HasSuffix(show(form, out), "\t@mail.test_spelled\"") {
		t.Error(out, show(form, out))
	}
	for text, want := range map[string]string{
		`"\t@mail.test\u005fspelled"`: "\t@mail.test_spelled", `"\t@mail.test\u005flength"`: "\t@mail.test_length", `"Lopez4\n"`: "Lopez4\n",
		// The value of what was joined is the text, not how it was written.
		`"alice@mail.test\t@mail.test"`: "alice@mail.test\t@mail.test",
	} {
		s := newSession(t, func(c *Config) {
			c.Detectors = []Detector{Rules(), KnownNames("Maria Lopez"), Known(Private, `"Lopez`)}
		})
		redact(t, s, "Maria Lopez")
		redact(t, s, `"Lopez`)
		out, _ := s.RedactJSON(context.Background(), text)
		var got string
		if err := json.Unmarshal([]byte(out), &got); err != nil || show(s, got) != want {
			t.Errorf("%s became %s, which is %q", text, out, show(s, got))
		}
	}
	// Detectors read what a string stands for, also when it has no escapes.
	strict := newSession(t, func(c *Config) {
		c.Detectors = []Detector{DetectorFunc(func(_ context.Context, text string) ([]Span, error) {
			if text == "Kingfisher" {
				return []Span{{Start: 0, End: len(text), Kind: Private}}, nil
			}
			return nil, nil
		})}
	})
	if out, _ := strict.RedactJSON(context.Background(), ` "Kingfisher" `); strings.Contains(out, "Kingfisher") {
		t.Error(out)
	}
	// Each placeholder counts.
	for text, want := range map[string]int{`"[REDACTED]"`: 1, `[1234.5678]`: 2, `{"a":"[1234.5678, 7]"}`: 2, `"5678 a\n1234"`: 2} {
		s := newSession(t, func(c *Config) { c.Detectors = []Detector{Known(Private, `"[REDACTED]"`, "1234", "5678")} })
		if out, _ := s.RedactJSON(context.Background(), text); s.Stats().Replaced != want {
			t.Errorf("%s became %s: %d", text, out, s.Stats().Replaced)
		}
	}
	// Bytes that are no UTF-8 stay, and so does what is around the value.
	for _, before := range []string{"\xff ", "\xff\xfe\xc3 ", "\xf0\x9f ", "\xed\xa0\x80 ", strings.Repeat("\xff", 40) + " ", "\xff\\n ", `\ud83d` + "\xff "} {
		s := newSession(t)
		tok := redact(t, s, "maria@mail.test")
		if out, err := s.RedactJSON(context.Background(), `"`+before+"maria@mail.test \xff end\""); err != nil || out != `"`+before+tok+" \xff end\"" {
			t.Errorf("%q: %q %v", before, out, err)
		}
	}
	// A placeholder that was just written isn't replaced again.
	fresh := newSession(t)
	tok := redact(t, fresh, "alice@mail.test")
	redact(t, fresh, "what is "+tok+"?")
	if out, _ := fresh.RedactJSON(context.Background(), `"alice@mail.test\n"`); out != `"`+tok+`\n"` {
		t.Error(out)
	}
	whole := newSession(t, func(c *Config) { c.Detectors = []Detector{Rules(), Known(Private, `"secret alice@mail.test"`)} })
	redact(t, whole, `"secret alice@mail.test"`)
	redact(t, whole, "alice@mail.test")
	for _, text := range []string{`"secret alice@mail.test"`, ` "secret alice@mail.test" `} {
		if out, _ := whole.RedactJSON(context.Background(), text); strings.Contains(out, "secret") || !json.Valid([]byte(out)) {
			t.Error(out)
		}
	}
	for _, text := range []string{`"a\u0062\/c\n"`, `{"a":"\"\\u0061\""}`, `"\uD800"`} {
		if out := s.replaceAny(text, false); out != text {
			t.Errorf("%s became %s", text, out)
		}
	}
}

// Random strings of JSON, with values written in any way: none is left, and what
// comes out is JSON.
func TestRandomQuotedText(t *testing.T) {
	values := []string{"Q1x@mail.test", `C:\temp\Q2x`, "tQ3x", `nQ4x"Q5x`, "Q6x\nQ7x"}
	s := newSession(t, func(c *Config) { c.Detectors = []Detector{Known(Private, values...)} })
	rnd := rand.New(rand.NewPCG(3, 4))
	// write writes text as a part of a JSON string, some of it as escapes.
	write := func(text string) string {
		out := ""
		for _, r := range text {
			if rnd.IntN(4) == 0 {
				out += fmt.Sprintf(`\u%04x`, r)
			} else {
				out += strings.Trim(jsonString(string(r)), `"`)
				if r == '"' {
					out += `"`
				}
			}
		}
		return out
	}
	bits := []string{" ", `\`, `\n`, `\t`, `\"`, "é", `\ud83d\ude00`, `\ud83d`, "x", "@", `\/`, "-"}
	for range 40000 {
		text := `"`
		for range 1 + rnd.IntN(6) {
			switch rnd.IntN(4) {
			case 0:
				text += " " + write(values[rnd.IntN(len(values))]) + " "
			case 1:
				text += " " + values[rnd.IntN(len(values))] + " "
			default:
				text += bits[rnd.IntN(len(bits))]
			}
		}
		text += `"`
		if !json.Valid([]byte(text)) {
			continue
		}
		out, err := s.RedactJSON(context.Background(), text)
		if err != nil || !json.Valid([]byte(out)) {
			t.Fatalf("%s became %s: %v", text, out, err)
		}
		if left := lost("["+out+"]", []string{"Q1x", "Q2x", "Q3x", "Q4x", "Q5x", "Q6x", "Q7x"}, 0); left != "" {
			t.Fatalf("%s became %s", text, out)
		}
	}
}
