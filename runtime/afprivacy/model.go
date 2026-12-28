package afprivacy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/omniaura/agentflow/runtime/afagent"
)

// Wrap returns m with private values kept out of its requests. The caller
// gives and gets real values. Put wrappers that log or store requests inside,
// as in session.Wrap(afmodel.Meter(m, record)), and they see placeholders.
func (s *Session) Wrap(m afagent.Model) afagent.Model {
	return afagent.ModelFunc(func(ctx context.Context, req afagent.Request) (afagent.Response, error) {
		x := s.exchange(ctx)
		req, err := x.request(ctx, req)
		if err != nil {
			return afagent.Response{}, err
		}
		flush := x.callbacks(&req)
		resp, err := m.Complete(ctx, req)
		flush(err != nil)
		return x.response(resp), err
	})
}

func (x *exchange) request(ctx context.Context, req afagent.Request) (afagent.Request, error) {
	w := &walker{s: x.s}
	var natives []*node
	var done []func() error
	answer := false
	str := func(p *string) {
		if *p != "" {
			n := &node{kind: '"', str: *p}
			w.add(slot{n: n, answer: answer})
			done = append(done, func() error { *p = n.str; return nil })
		}
	}
	raw := func(p *json.RawMessage, what string, collect func(*node)) error {
		if len(*p) == 0 {
			return nil
		}
		n, err := parseJSON(string(*p))
		if err != nil {
			return fmt.Errorf("%w in %s", err, what)
		}
		collect(n)
		done = append(done, func() error { *p = json.RawMessage(n.String()); return nil })
		return nil
	}
	schema := func(n *node) { relaxSchema(n); w.schema(n) }

	str(&req.System)
	req.Messages = slices.Clone(req.Messages)
	for i := range req.Messages {
		m := &req.Messages[i]
		answer = m.Role == afagent.Assistant
		str(&m.Content)
		m.ToolCalls = slices.Clone(m.ToolCalls)
		for j := range m.ToolCalls {
			str(&m.ToolCalls[j].Arguments)
		}
		m.Parts = slices.Clone(m.Parts)
		for j := range m.Parts {
			p := &m.Parts[j]
			str(&p.Text)
			str(&p.Filename)
			switch {
			case p.Kind == afagent.PartFile && len(p.Data) > 0 && textFile(p.MIMEType, p.Data):
				n := &node{kind: '"', str: string(p.Data)}
				w.add(slot{n: n})
				done = append(done, func() error { p.Data = []byte(n.str); return nil })
			case p.Kind == afagent.PartFile && isTextURI(p.URL):
				n := &node{kind: '"', str: p.URL}
				w.file(n)
				done = append(done, func() error { p.URL = n.str; return nil })
			case p.Kind != afagent.PartText:
				x.s.opaque()
			}
		}
		answer = false
		if m.Native != nil {
			native := *m.Native
			m.Native = &native
			if err := raw(&native.Data, "Message.Native", func(n *node) {
				natives = append(natives, n)
				from := len(w.slots)
				w.walk(n, "", nil)
				if m.Role == afagent.Assistant {
					w.from(from, func(sl *slot) { sl.answer = true })
				}
			}); err != nil {
				return req, err
			}
			done = append(done, func() error { m.Native.Data = native.Data; return nil })
		}
	}
	req.Tools = slices.Clone(req.Tools)
	for i := range req.Tools {
		str(&req.Tools[i].Description)
		if err := raw(&req.Tools[i].Schema, "tool "+req.Tools[i].Name, schema); err != nil {
			return req, err
		}
	}
	if req.Output != nil {
		x.jsonText = true
		out := *req.Output
		req.Output = &out
		str(&out.Description)
		if err := raw(&out.Schema, "Output.Schema", schema); err != nil {
			return req, err
		}
	}
	if err := w.redact(ctx, natives...); err != nil {
		return req, err
	}
	x.docs = w.docs
	for _, f := range done {
		if err := f(); err != nil {
			return req, err
		}
	}
	if !x.s.cfg.NoNote {
		req.System = strings.TrimPrefix(req.System+"\n\n"+Note, "\n\n")
	}
	return req, nil
}

// textFile reports a file that adapters send as text: one with a text type,
// or with none that isn't a PDF.
func textFile(mime string, data []byte) bool {
	if strings.TrimSpace(mime) == "" {
		return utf8.Valid(data) && !bytes.HasPrefix(data, []byte("%PDF-"))
	}
	return textual(mime)
}

func isTextURI(uri string) bool {
	_, _, ok := textURI(uri)
	return ok
}

func textual(mime string) bool {
	mime, _, _ = strings.Cut(strings.ToLower(strings.TrimSpace(mime)), ";")
	return strings.HasPrefix(mime, "text/") || mime == "application/json" || mime == "application/xml" || strings.HasSuffix(mime, "+json") || strings.HasSuffix(mime, "+xml")
}

// callbacks restores streamed output, and returns what to call when the
// model is done.
func (x *exchange) callbacks(req *afagent.Request) func(cut bool) {
	text, reasoning := x.restorer(x.textMode(), RestoreArgs), x.restorer(modeText, RestoreArgs)
	type args struct {
		*restorer
		id, name string
		begun    bool
	}
	// Texts can take turns, so each one ends only when it is over.
	var calls []*args
	onText, onReasoning, onDone := req.OnText, req.OnReasoning, req.OnReasoningDone
	onDelta, onCall := req.OnToolCallDelta, req.OnToolCallDone
	send := func(to func(string), s string) {
		if to != nil && s != "" {
			to(s)
		}
	}
	endCall := func(c *args) {
		if rest := c.flush(); rest != "" && onDelta != nil {
			onDelta(c.id, c.name, rest)
		}
	}
	if onText != nil {
		// An empty text is a sign of life for a watchdog.
		req.OnText = func(s string) { onText(text.push(s)) }
	}
	if onReasoning != nil {
		req.OnReasoning = func(s string) { onReasoning(reasoning.push(s)) }
	}
	if onDone != nil {
		req.OnReasoningDone = func() { send(onReasoning, reasoning.flush()); onDone() }
	}
	if onDelta != nil {
		req.OnToolCallDelta = func(id, name, delta string) {
			// A delta without an ID goes on with the latest call.
			i := len(calls) - 1
			if id != "" {
				i = slices.IndexFunc(calls, func(c *args) bool { return c.id == id })
			}
			if i < 0 {
				calls = append(calls, &args{restorer: x.restorer(modeArgs, x.s.action(name)), id: id, name: name})
				i = len(calls) - 1
			}
			if c := calls[i]; name != "" && name != c.name {
				// What the tool may get depends on its whole name. This is the
				// next piece of it, or all of it so far.
				joined := c.name + name
				if strings.HasPrefix(name, c.name) {
					c.name = name
				} else {
					c.name = joined
				}
				if c.action = x.s.action(c.name); c.begun {
					c.action = RefuseArgs
				}
			}
			calls[i].begun = calls[i].begun || delta != ""
			onDelta(id, name, calls[i].push(delta))
		}
	}
	if onCall != nil {
		req.OnToolCallDone = func(id, name string) {
			// A later call may have the same ID, or none.
			calls = slices.DeleteFunc(calls, func(c *args) bool {
				if c.id == id {
					endCall(c)
				}
				return c.id == id
			})
			onCall(id, name)
		}
	}
	return func(cut bool) {
		text.cut, reasoning.cut = cut, cut
		send(onReasoning, reasoning.flush())
		send(onText, text.flush())
		for _, c := range calls {
			c.cut = cut
			endCall(c)
		}
	}
}

func (x *exchange) response(resp afagent.Response) afagent.Response {
	m := &resp.Message
	// A caller may show the content and then the parts.
	reply := &addressScan{}
	m.Content, _ = x.whole(m.Content, x.textMode(), RestoreArgs, reply)
	m.Parts = slices.Clone(m.Parts)
	for i := range m.Parts {
		m.Parts[i].Text, _ = x.whole(m.Parts[i].Text, x.textMode(), RestoreArgs, reply)
	}
	m.ToolCalls = slices.Clone(m.ToolCalls)
	for i := range m.ToolCalls {
		c := &m.ToolCalls[i]
		c.Arguments, _ = x.whole(c.Arguments, modeArgs, x.s.action(c.Name), nil)
	}
	if m.Native != nil {
		native := *m.Native
		m.Native = &native
		n, err := parseJSON(string(native.Data))
		if err != nil {
			// Unreadable, so it can't be restored: the message still has
			// everything the caller reads.
			m.Native = nil
			return resp
		}
		x.restore(n, "", nil, nil, &addressScan{})
		native.Data = json.RawMessage(n.String())
		m.Native.Data = native.Data
	}
	return resp
}
