package afprivacy_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/anthropics/anthropic-sdk-go"
	anthropicoption "github.com/anthropics/anthropic-sdk-go/option"
	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"

	"github.com/omniaura/agentflow/runtime/afagent"
	"github.com/omniaura/agentflow/runtime/afanthropic"
	"github.com/omniaura/agentflow/runtime/afopenai"
	"github.com/omniaura/agentflow/runtime/afprivacy"
)

const value = "maria@mail.test"

var token = regexp.MustCompile(`Email_\d{6}`)

func restoreAll(string) afprivacy.ToolAction { return afprivacy.RestoreArgs }

func session(t *testing.T) *afprivacy.Session {
	t.Helper()
	s, err := afprivacy.New(afprivacy.Config{Key: []byte("0123456789abcdef"), Tool: restoreAll})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// provider answers each request with the events reply makes from the
// placeholder it was sent, and fails the test if it is sent the value.
func provider(t *testing.T, reply func(tok string) []string) (*httptest.Server, *[]string) {
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(b))
		if strings.Contains(string(b), value) {
			t.Errorf("the provider saw the value: %s", b)
		}
		events := reply(token.FindString(string(b)))
		if len(events) == 1 {
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, events[0])
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for _, e := range events {
			var typ struct{ Type string }
			if json.Unmarshal([]byte(e), &typ) == nil && typ.Type != "" {
				fmt.Fprintf(w, "event: %s\n", typ.Type)
			}
			fmt.Fprintf(w, "data: %s\n\n", e)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &bodies
}

type streamed struct {
	text, reasoning, args strings.Builder
}

func (s *streamed) request() afagent.Request {
	return afagent.Request{
		System:          "Help.",
		Messages:        []afagent.Message{{Role: afagent.User, Content: "I'm " + value}},
		OnText:          func(t string) { s.text.WriteString(t) },
		OnReasoning:     func(t string) { s.reasoning.WriteString(t) },
		OnToolCallDelta: func(_, _, d string) { s.args.WriteString(d) },
	}
}

func check(t *testing.T, session *afprivacy.Session, s *streamed, resp afagent.Response) {
	t.Helper()
	args := `{"to":"` + value + `"}`
	text := resp.Message.Content
	list := session.Values(text)
	if s.text.String() != text || len(list) != 1 || list[0].Value != value || text != "Hi "+list[0].Placeholder {
		t.Errorf("text %q, message %q", s.text.String(), text)
	}
	if r := s.reasoning.String(); strings.Contains(r, value) || !token.MatchString(r) {
		t.Errorf("reasoning %q", r)
	}
	if len(resp.Message.ToolCalls) != 1 || s.args.String() != args || resp.Message.ToolCalls[0].Arguments != args || resp.Message.ToolCalls[0].Name != "send" {
		t.Errorf("args %q, calls %+v", s.args.String(), resp.Message.ToolCalls)
	}
	// The call is the only place with a value, there and in the provider's form.
	if b, _ := json.Marshal(resp.Message); strings.Count(string(b), value) > 2 {
		t.Errorf("a value is in the answer: %s", b)
	}
}

func q(s string) string { b, _ := json.Marshal(s); return string(b) }

func TestChatCompletionsStream(t *testing.T) {
	chunk := func(delta, finish string) string {
		return `{"id":"c","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":` + delta + `,"finish_reason":` + finish + `}]}`
	}
	srv, bodies := provider(t, func(tok string) []string {
		var out []string
		out = append(out, chunk(`{"role":"assistant","content":""}`, "null"), chunk(`{"reasoning":`+q("They are "+tok[:9])+`}`, "null"), chunk(`{"reasoning":`+q(tok[9:])+`}`, "null"))
		for _, c := range "Hi " + tok {
			out = append(out, chunk(`{"content":`+q(string(c))+`}`, "null"))
		}
		out = append(out, chunk(`{"tool_calls":[{"index":0,"id":"1","type":"function","function":{"name":"send","arguments":""}}]}`, "null"))
		for _, a := range []string{`{"to":"` + tok[:2], tok[2:7], tok[7:] + `"}`} {
			out = append(out, chunk(`{"tool_calls":[{"index":0,"function":{"arguments":`+q(a)+`}}]}`, "null"))
		}
		return append(out, chunk(`{}`, `"tool_calls"`), "[DONE]")
	})
	s := session(t)
	client := openai.NewClient(option.WithBaseURL(srv.URL+"/chat"), option.WithAPIKey("k"), option.WithMiddleware(s.Middleware))
	var got streamed
	resp, err := (&afopenai.Model{Client: &client, Model: "m"}).Complete(context.Background(), got.request())
	if err != nil {
		t.Fatal(err)
	}
	check(t, s, &got, resp)
	if !strings.Contains((*bodies)[0], "copy its code exactly") {
		t.Error("no note")
	}
}

// One choice may finish while another is inside a placeholder.
func TestChoicesEndOnTheirOwn(t *testing.T) {
	srv, _ := provider(t, func(tok string) []string {
		call := func(args string) string {
			return `{"tool_calls":[{"index":0,"function":{"name":"send","arguments":` + q(args) + `}}]}`
		}
		return []string{
			`{"choices":[{"index":0,"delta":{"content":"A"},"finish_reason":"stop"},{"index":1,"delta":` + call(`["`+tok[:9]) + `,"finish_reason":null}]}`,
			`{"choices":[{"index":1,"delta":` + call(tok[9:]+`"]`) + `,"finish_reason":"stop"}]}`, "[DONE]"}
	})
	out, err := post(t, session(t), srv.URL, `{"messages":[{"role":"user","content":"`+value+`"}]}`)
	if err != nil || !strings.Contains(out, value) || strings.Contains(out, "private") {
		t.Errorf("%s %v", out, err)
	}
}

func TestResponsesStream(t *testing.T) {
	srv, _ := provider(t, func(tok string) []string {
		d := func(typ, item, delta string) string {
			return `{"type":"response.` + typ + `.delta","item_id":"` + item + `","output_index":0,"content_index":0,"delta":` + q(delta) + `}`
		}
		return []string{
			d("reasoning_summary_text", "r", "They are "+tok[:5]), d("reasoning_summary_text", "r", tok[5:]),
			`{"type":"response.reasoning_summary_text.done","item_id":"r","text":` + q("They are "+tok) + `}`,
			d("output_text", "m", "Hi "+tok[:11]), d("output_text", "m", tok[11:]),
			`{"type":"response.output_text.annotation.added","item_id":"m","output_index":0,"content_index":0,"annotation":{"type":"url_citation","url":"https://a.test","start_index":3,"end_index":19}}`,
			`{"type":"response.output_item.added","item":{"type":"function_call","id":"f","call_id":"1","name":"send","arguments":""}}`,
			d("function_call_arguments", "f", `{"to":"`+tok[:8]), d("function_call_arguments", "f", tok[8:]+`"}`),
			`{"type":"response.function_call_arguments.done","item_id":"f","arguments":` + q(`{"to":"`+tok+`"}`) + `}`,
			`{"type":"response.completed","response":{"id":"x","status":"completed","output":[` +
				`{"type":"reasoning","id":"r","summary":[{"type":"summary_text","text":` + q("They are "+tok) + `}],"encrypted_content":"e"},` +
				`{"type":"message","id":"m","role":"assistant","content":[{"type":"output_text","text":` + q("Hi "+tok) + `,"annotations":[]}]},` +
				`{"type":"function_call","id":"f","call_id":"1","name":"send","arguments":` + q(`{"to":"`+tok+`"}`) + `}]}}`,
		}
	})
	s := session(t)
	client := openai.NewClient(option.WithBaseURL(srv.URL), option.WithAPIKey("k"), option.WithMiddleware(s.Middleware))
	var got streamed
	resp, err := (&afopenai.ResponsesModel{Client: &client, Model: "m"}).Complete(context.Background(), got.request())
	if err != nil {
		t.Fatal(err)
	}
	check(t, s, &got, resp)
}

func TestMessagesStreamAndSignedThinking(t *testing.T) {
	var first string
	srv, bodies := provider(t, func(tok string) []string {
		first = tok
		d := func(i int, delta string) string {
			return fmt.Sprintf(`{"type":"content_block_delta","index":%d,"delta":%s}`, i, delta)
		}
		stop := func(i int) string { return fmt.Sprintf(`{"type":"content_block_stop","index":%d}`, i) }
		return []string{
			`{"type":"message_start","message":{"id":"m","type":"message","role":"assistant","model":"c","content":[],"usage":{"input_tokens":1,"output_tokens":1}}}`,
			`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}`,
			d(0, `{"type":"thinking_delta","thinking":`+q("They are "+tok[:4])+`}`), `{"type":"ping"}`, d(0, `{"type":"thinking_delta","thinking":`+q(tok[4:]+" or Email_22222")+`}`),
			d(0, `{"type":"signature_delta","signature":"sig"}`), stop(0),
			`{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`,
			d(1, `{"type":"text_delta","text":`+q("Hi "+tok[:10])+`}`), d(1, `{"type":"text_delta","text":`+q(tok[10:])+`}`), stop(1),
			`{"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"1","name":"send","input":{}}}`,
			d(2, `{"type":"input_json_delta","partial_json":`+q(`{"to":"`+tok[:3])+`}`), d(2, `{"type":"input_json_delta","partial_json":`+q(tok[3:]+`"}`)+`}`), stop(2),
			`{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":9}}`, `{"type":"message_stop"}`,
		}
	})
	s := session(t)
	client := anthropic.NewClient(anthropicoption.WithBaseURL(srv.URL), anthropicoption.WithAPIKey("k"), anthropicoption.WithMiddleware(s.Middleware))
	m := &afanthropic.Model{Client: &client, Model: "c"}
	var got streamed
	resp, err := m.Complete(context.Background(), got.request())
	if err != nil {
		t.Fatal(err)
	}
	check(t, s, &got, resp)
	next := got.request()
	next.Messages = append(next.Messages, resp.Message, afagent.Message{Role: afagent.Tool, ToolCallID: "1", Content: "sent to " + value})
	if _, err := m.Complete(context.Background(), next); err != nil {
		t.Fatal(err)
	}
	if want := q("They are " + first + " or Email_22222"); !strings.Contains((*bodies)[1], want) {
		t.Errorf("signed thinking changed: want %s in %s", want, (*bodies)[1])
	}
}

func post(t *testing.T, s *afprivacy.Session, url, body string) (string, error) {
	t.Helper()
	resp, err := (&http.Client{Transport: s.Transport(nil)}).Post(url, "application/json", strings.NewReader(body))
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	return string(b), err
}

func TestCitationsPointIntoTheRealText(t *testing.T) {
	doc := "Contact é: " + value + " for the plan."
	srv, _ := provider(t, func(tok string) []string {
		// The model cites " for the plan" and answers with an annotation.
		start := len([]rune("Contact é: " + tok))
		return []string{fmt.Sprintf(`{"content":[{"type":"text","text":%s,"citations":[{"type":"char_location","document_index":1,"cited_text":" for the plan","start_char_index":%d,"end_char_index":%d}]},`+
			`{"type":"output_text","text":%s,"annotations":[{"type":"url_citation","start_index":%d,"end_index":%d}]}]}`,
			q("Ask "+tok), start, start+13, q(tok+" says hi"), len(tok)+1, len(tok)+5)}
	})
	out, err := post(t, session(t), srv.URL+"/v1/messages", `{"system":"x","messages":[{"role":"user","content":[`+
		`{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"QUJD"}},`+
		`{"type":"document","citations":{"enabled":true},"source":{"type":"text","media_type":"text/plain","data":`+q(doc)+`}}]}]}`)
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Content []struct {
			Text      string
			Citations []struct {
				Start int `json:"start_char_index"`
				End   int `json:"end_char_index"`
			}
			Annotations []struct {
				Start int `json:"start_index"`
				End   int `json:"end_index"`
			}
		}
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatal(err)
	}
	c := got.Content[0].Citations[0]
	if cited := string([]rune(doc)[c.Start:c.End]); cited != " for the plan" {
		t.Errorf("cited %q", cited)
	}
	a := got.Content[1].Annotations[0]
	if s := got.Content[1].Text[a.Start:a.End]; s != "says" {
		t.Errorf("annotated %q in %q", s, got.Content[1].Text)
	}
}

func TestUnknownRequestsAreNotSent(t *testing.T) {
	srv, bodies := provider(t, func(string) []string { return []string{`{}`} })
	for _, body := range []string{`{"contents":"` + value + `"}`, `not json ` + value, `[]`} {
		if _, err := post(t, session(t), srv.URL, body); !errors.Is(err, afprivacy.ErrUnsupported) {
			t.Errorf("%s: %v", body, err)
		}
	}
	if len(*bodies) != 0 {
		t.Error("sent")
	}
}

// Every place in a request that can hold text.
func TestNoPlaceInARequestIsMissed(t *testing.T) {
	srv, bodies := provider(t, func(string) []string { return []string{`{}`} })
	b64 := func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }
	esc := `maria\u0040mail.test`
	for name, body := range map[string]string{
		"author's name":          `{"messages":[{"role":"user","name":"` + value + `","content":"hi"}]}`,
		"metadata":               `{"metadata":{"name":"` + value + `","url":"https://x.test/?e=` + value + `","data":"` + value + `","` + value + `":"1"},"messages":[]}`,
		"prompt variables":       `{"prompt":{"id":"p","variables":{"name":"` + value + `","id":{"type":"input_text","text":"` + value + `"}}},"input":"hi"}`,
		"input examples":         `{"messages":[],"tools":[{"name":"t","input_examples":[{"name":"` + value + `","` + value + `":1}]}]}`,
		"search result":          `{"messages":[{"role":"user","content":[{"type":"web_search_result","url":"https://x.test/` + value + `"}]}]}`,
		"data":                   `{"messages":[{"role":"user","content":[{"type":"text","data":"` + value + `"},{"data":"` + value + `"}]}]}`,
		"two types":              `{"messages":[{"role":"user","content":[{"type":"document","source":{"type":"base64","type":"text","data":"` + value + `"}}]}]}`,
		"escaped in a input":     `{"messages":[{"role":"assistant","content":[{"type":"tool_use","name":"t","input":{"p":"{\"e\":\"` + strings.ReplaceAll(esc, `\`, `\\`) + `\"}"}}]}]}`,
		"JSON in JSON":           `{"messages":[{"role":"tool","content":` + q(`{"b":`+q(`{"e":"`+esc+`"}`)+`}`) + `}]}`,
		"text file":              `{"messages":[{"role":"user","content":[{"type":"file","file":{"file_data":"data:text/csv;base64,` + b64("a,"+value) + `"}}]}]}`,
		"base64 text document":   `{"messages":[{"role":"user","content":[{"type":"document","source":{"type":"base64","media_type":"text/plain","data":"` + b64("a,"+value) + `"}}]}]}`,
		"plain data URI":         `{"messages":[{"role":"user","content":[{"type":"file","file":{"file_data":"data:text/plain,` + value + `"}}]}]}`,
		"data URI in capitals":   `{"messages":[{"role":"user","content":[{"type":"file","file":{"file_data":"DATA:;BASE64,` + b64("a,"+value) + `"}}]}]}`,
		"file address":           `{"input":[{"role":"user","content":[{"type":"input_file","file_url":"data:text/plain;base64,` + b64("a,"+value) + `"}]}]}`,
		"spaced data URI":        `{"messages":[{"role":"user","content":[{"type":"file","file":{"file_data":"data:text/plain; base64;x=y,` + strings.TrimRight(b64("a,"+value), "=") + `"}}]}]}`,
		"data URI with a %":      `{"messages":[{"role":"user","content":[{"type":"file","file":{"file_data":"data:text/plain,50% off ` + value + `"}}]}]}`,
		"base64 with a line end": `{"messages":[{"role":"user","content":[{"type":"file","file":{"file_data":"data:text/plain;base64,` + b64("a,"+value) + `\r\n"}}]}]}`,
		"escaped, and a stray %": `{"messages":[{"role":"user","content":[{"type":"file","file":{"file_data":"data:text/plain,100%20maria%40mail.test%ZZ%"}}]}]}`,
		"bare base64":            `{"messages":[{"role":"user","content":[{"type":"file","file":{"filename":"a.txt","file_data":"` + b64("a,"+value) + `"}}]}]}`,
		"document by URL":        `{"messages":[{"role":"user","content":[{"type":"document","source":{"type":"url","url":"data:text/plain,` + value + `"}}]}]}`,
		"odd variables":          `{"prompt":{"variables":{"user":{"name":"` + value + `"},"id":["` + value + `"]}},"input":"hi"}`,
		"schema":                 `{"messages":[],"tools":[{"type":"function","function":{"name":"t","parameters":{"examples":[{"` + value + `":1}],"if":{"const":"` + value + `"},"$comment":"` + value + `"}}}]}`,
	} {
		if _, err := post(t, session(t), srv.URL, body); err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		sent := (*bodies)[len(*bodies)-1]
		if strings.Contains(sent, "maria") || strings.Contains(sent, strings.TrimRight(b64("a,"+value), "=")) || !token.MatchString(sent) && !strings.Contains(body, strings.TrimRight(b64("a,"+value), "=")) {
			t.Errorf("%s: sent %s", name, sent)
		}
	}
	// Short numbers count too, when their key says what they are.
	if _, err := post(t, session(t), srv.URL, `{"messages":[{"role":"tool","content":"{\"pin\":4821,\"cvv\":123,\"n\":77}"}]}`); err != nil {
		t.Fatal(err)
	}
	if sent := (*bodies)[len(*bodies)-1]; strings.Contains(sent, "4821") || strings.Contains(sent, "123,") || !strings.Contains(sent, "77") {
		t.Error(sent)
	}
	// Names of tools, and addresses of images, stay.
	keep := `{"messages":[{"role":"user","content":[{"type":"image","source":{"type":"url","url":"https://x.test/a@b.test.png"}}]}],"tools":[{"name":"a@b.test","input_schema":{}}]}`
	if _, err := post(t, session(t), srv.URL, keep); err != nil || token.MatchString((*bodies)[len(*bodies)-1]) {
		t.Error((*bodies)[len(*bodies)-1], err)
	}
}

func TestStoredPrompts(t *testing.T) {
	srv, bodies := provider(t, func(string) []string { return []string{`{}`} })
	if _, err := post(t, session(t), srv.URL+"/v1/responses", `{"model":"m","prompt":{"id":"p","variables":{"who":"`+value+`"}}}`); err != nil {
		t.Fatal(err)
	}
	if sent := (*bodies)[0]; !token.MatchString(sent) || !strings.Contains(sent, `"id":"p"`) || !strings.Contains(sent, "instructions") {
		t.Error(sent)
	}
	if _, err := post(t, session(t), srv.URL+"/v1/completions", `{"model":"m","prompt":"`+value+`"}`); !errors.Is(err, afprivacy.ErrUnsupported) {
		t.Error(err)
	}
}

// A contact may be called like a provider: routing must not change.
func TestSettingsStay(t *testing.T) {
	srv, bodies := provider(t, func(string) []string { return []string{`{}`} })
	s, err := afprivacy.New(afprivacy.Config{Key: []byte("0123456789abcdef"), Tool: restoreAll, NoNote: true, Detectors: []afprivacy.Detector{afprivacy.KnownNames("Google Cloud", "Fireworks", "Hightower")}})
	if err != nil {
		t.Fatal(err)
	}
	const head = `{"provider":{"only":["google","fireworks"],"data_collection":"deny"},"reasoning":{"effort":"hightower"},"messages":[{"role":"assistant","reasoning":"`
	if _, err := post(t, s, srv.URL, head+`ask Fireworks"}]}`); err != nil {
		t.Fatal(err)
	}
	if sent := (*bodies)[0]; !strings.HasPrefix(sent, head+"ask Person_") {
		t.Error(sent)
	}
}

// Other events come between the pieces of a call.
func TestEventsBetweenThePieces(t *testing.T) {
	for name, make := range map[string]func(tok string) []string{
		"signs of life": func(tok string) []string {
			d := func(s string) string {
				return `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":` + q(s) + `}}`
			}
			return []string{`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"1","name":"send","input":{}}}`, d(`{"to":"` + tok[:8]),
				`{"type":"ping"}`, d(tok[8:] + `"}`), `{"type":"content_block_stop","index":0}`}
		},
		"another item": func(tok string) []string {
			d := func(s string) string {
				return `{"type":"response.function_call_arguments.delta","item_id":"f","delta":` + q(s) + `}`
			}
			return []string{`{"type":"response.output_item.added","item":{"id":"f","type":"function_call","name":"send"}}`, d(`["` + tok[:8]),
				`{"type":"response.output_item.added","item":{"id":"z","type":"function_call","name":"t"}}`, d(tok[8:] + `"]`), `{"type":"response.completed"}`}
		},
		"two calls": func(tok string) []string {
			c := func(i int, name, s string) string {
				return fmt.Sprintf(`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":%d,"function":{"name":%s,"arguments":%s}}]},"finish_reason":null}]}`, i, q(name), q(s))
			}
			return []string{c(0, "send", `{"to":"`+tok[:8]), c(1, "list", `{}`), c(0, "", tok[8:]+`"}`), `{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`, "[DONE]"}
		},
	} {
		srv, _ := provider(t, make)
		out, err := post(t, session(t), srv.URL, `{"messages":[{"role":"user","content":"`+value+`"}]}`)
		if err != nil || strings.Contains(out, "Email_") || strings.Contains(out, "[private") || !strings.Contains(out, "aria@mail.test") {
			t.Errorf("%s: %v\n%s", name, err, out)
		}
	}
}

// A refused tool, by an event that doesn't name it, and errors.
func TestCustomToolsAndErrorsInStreams(t *testing.T) {
	srv, _ := provider(t, func(tok string) []string {
		return []string{`{"type":"response.output_item.added","item":{"type":"custom_tool_call","id":"c","name":"post","input":""}}`,
			`{"type":"response.custom_tool_call_input.delta","item_id":"c","delta":` + q(tok[:7]) + `}`, `{"type":"response.custom_tool_call_input.delta","item_id":"c","delta":` + q(tok[7:]) + `}`,
			`{"type":"response.custom_tool_call_input.done","item_id":"c","input":` + q(tok+" "+tok+"_domain") + `}`,
			`{"type":"response.custom_tool_call_input.done","item_id":"other","input":` + q(tok) + `}`, `{"type":"error","error":{"message":` + q("near "+tok) + `}}`}
	})
	s, err := afprivacy.New(afprivacy.Config{Key: []byte("0123456789abcdef"), Tool: func(string) afprivacy.ToolAction { return afprivacy.RefuseArgs }})
	if err != nil {
		t.Fatal(err)
	}
	out, err := post(t, s, srv.URL, `{"input":"`+value+`"}`)
	if err != nil || strings.Contains(out, value) || strings.Contains(out, "mail.test") || !token.MatchString(out) {
		t.Errorf("%v\n%s", err, out)
	}
}

// A keepalive between two halves of a placeholder.
func TestEmptyEvents(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		tok := token.FindString(string(b))
		w.Header().Set("Content-Type", "text/event-stream")
		c := func(s string) string {
			return `data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"name":"send","arguments":` + q(s) + `}}]}}]}` + "\n\n"
		}
		io.WriteString(w, c(`["`+tok[:8])+"data:\n\n: hi\n\n"+c(tok[8:]+`"]`)+"data: [DONE]\n\n")
	}))
	defer srv.Close()
	out, err := post(t, session(t), srv.URL, `{"messages":[{"role":"user","content":"`+value+`"}]}`)
	if err != nil || !strings.Contains(out, value) || strings.Contains(out, "private") {
		t.Errorf("%v\n%s", err, out)
	}
}

func TestContentTypeInCapitals(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "TEXT/EVENT-STREAM; charset=utf-8")
		fmt.Fprintf(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"function\":{\"name\":\"send\",\"arguments\":%s}}]}}]}\n\n", q(`["`+token.FindString(string(b))+`"]`))
	}))
	defer srv.Close()
	out, err := post(t, session(t), srv.URL, `{"messages":[{"role":"user","content":"`+value+`"}]}`)
	if err != nil || strings.Contains(out, "Email_") || !strings.Contains(out, value) {
		t.Errorf("%v %s", err, out)
	}
}

func TestSameRequestSameBytes(t *testing.T) {
	srv, bodies := provider(t, func(string) []string { return []string{`{}`} })
	base := `{"model":"m","messages":[{"role":"system","content":"Hi"},{"role":"user","content":"I'm ` + value + `"}`
	for _, body := range []string{base + `]}`, base + `,{"role":"assistant","content":"ok"},{"role":"user","content":"call +14155550123"}]}`} {
		if _, err := post(t, session(t), srv.URL, body); err != nil {
			t.Fatal(err)
		}
	}
	prefix := strings.TrimSuffix((*bodies)[0], "]}")
	if !strings.HasPrefix((*bodies)[1], prefix) {
		t.Errorf("the cached start changed:\n%s\n%s", (*bodies)[0], (*bodies)[1])
	}
}

// The whole name of a tool decides what it gets, also when it comes in pieces.
func TestToolNamesInPieces(t *testing.T) {
	field := func(tok string) string { return `["` + tok + `"]` }
	call := func(name, args string) string {
		return fmt.Sprintf(`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"name":%s,"arguments":%s}}]}}]}`, q(name), q(args))
	}
	for name, c := range map[string]struct {
		events func(tok string) []string
		order  bool
		shown  bool
	}{
		"whole":           {events: func(tok string) []string { return []string{call("send_email", ""), call("", field(tok))} }},
		"in pieces":       {events: func(tok string) []string { return []string{call("send_", ""), call("email", ""), call("", field(tok))} }},
		"between":         {events: func(tok string) []string { return []string{call("send_", field(tok)), call("email", field(tok))} }, order: true, shown: true},
		"repeated":        {events: func(tok string) []string { return []string{call("find", field(tok)[:7]), call("find", field(tok)[7:])} }, shown: true},
		"twice":           {events: func(tok string) []string { return []string{call("bye", ""), call("bye", ""), call("", field(tok))} }, shown: true},
		"refused, twice":  {events: func(tok string) []string { return []string{call("send_email", ""), call("send_email", field(tok))} }},
		"other later":     {events: func(tok string) []string { return []string{call("bye", ""), call("bye", ""), call("_now", field(tok))} }},
		"allowed, pieces": {events: func(tok string) []string { return []string{call("fi", ""), call("nd", field(tok))} }, shown: true},
	} {
		srv, _ := provider(t, func(tok string) []string { return append(c.events(tok), "[DONE]") })
		s, err := afprivacy.New(afprivacy.Config{Key: []byte("0123456789abcdef"), Tool: func(name string) afprivacy.ToolAction {
			if name == "send_email" || name == "bye_now" {
				return afprivacy.RefuseArgs
			}
			return afprivacy.RestoreArgs
		}})
		if err != nil {
			t.Fatal(err)
		}
		out, err := post(t, s, srv.URL, `{"messages":[{"role":"user","content":"`+value+`"}]}`)
		if strings.Count(out, `"name":"bye"`) > 1 {
			t.Errorf("%s: the name came twice\n%s", name, out)
		}
		if errors.Is(err, afprivacy.ErrOrder) != c.order || strings.Contains(out, value) != c.shown || token.MatchString(out) == c.shown {
			t.Errorf("%s: %v\n%s", name, err, out)
		}
	}
}

// Whatever a stream sends, only the arguments of the host's tools get values.
func TestStreamedAnswersNeverHoldValues(t *testing.T) {
	for name, events := range map[string]func(tok string) []string{
		"messages": func(tok string) []string {
			return []string{`{"type":"content_block_start","index":0,"content_block":{"type":"server_tool_use","id":"1","name":"send","input":{}}}`,
				`{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":` + q(`{"q":"`+tok) + `}}`, `{"type":"content_block_stop","index":0}`,
				`{"type":"content_block_start","index":1,"content_block":{"type":"text","text":` + q(tok) + `}}`, `{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":` + q(tok) + `}}`}
		},
		"responses": func(tok string) []string {
			return []string{`{"type":"response.output_item.added","item":{"type":"mcp_call","id":"m","name":"send","arguments":""}}`,
				`{"type":"response.mcp_call_arguments.delta","item_id":"m","delta":` + q(tok) + `}`, `{"type":"response.mcp_call_arguments.done","item_id":"m","arguments":` + q(tok) + `}`,
				`{"type":"response.refusal.delta","delta":` + q(tok) + `}`, `{"type":"response.output_text.done","text":` + q(tok) + `}`,
				`{"type":"response.completed","response":{"output":[{"type":"mcp_call","name":"send","arguments":` + q(tok) + `,"output":` + q(tok) + `}]}}`}
		},
		"chat": func(tok string) []string {
			return []string{`{"choices":[{"index":0,"delta":{"content":` + q(tok) + `,"refusal":` + q(tok) + `,"reasoning_details":[{"text":` + q(tok) + `}]}}]}`, "[DONE]"}
		},
	} {
		srv, _ := provider(t, events)
		out, err := post(t, session(t), srv.URL, `{"messages":[{"role":"user","content":"`+value+`"}]}`)
		if err != nil || strings.Contains(out, value) || !token.MatchString(out) {
			t.Errorf("%s: %v\n%s", name, err, out)
		}
	}
}

// A place that isn't a number could be read as another call's.
func TestUnreadablePlacesEndTheStream(t *testing.T) {
	for _, at := range []string{`"1"`, "1.5", "1e99", "[]"} {
		srv, _ := provider(t, func(tok string) []string {
			return []string{`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"1","name":"send","input":{}}}`,
				`{"type":"content_block_delta","index":` + at + `,"delta":{"type":"input_json_delta","partial_json":` + q(tok) + `}}`}
		})
		out, err := post(t, session(t), srv.URL, `{"messages":[{"role":"user","content":"`+value+`"}]}`)
		if !errors.Is(err, afprivacy.ErrOrder) || strings.Contains(out, value) {
			t.Errorf("%s: %v %s", at, err, out)
		}
	}
}
