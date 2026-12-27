package afprivacy

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/omniaura/agentflow/runtime/afagent"
)

// Wrap returns m with private values kept out of its requests. The caller
// gives and gets real values. Put wrappers that log or store requests inside,
// as in session.Wrap(afmodel.Meter(m, record)), and they see placeholders.
func (s *Session) Wrap(m afagent.Model) afagent.Model {
	return afagent.ModelFunc(func(ctx context.Context, req afagent.Request) (afagent.Response, error) {
		x := s.exchange()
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
	var slots []slot
	var natives []*node
	var done []func() error
	answer := false
	str := func(p *string) {
		if *p != "" {
			n := &node{kind: '"', str: *p}
			slots = append(slots, slot{n: n, answer: answer})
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
	schema := func(n *node) { relaxSchema(n); collectSchema(n, &slots) }

	str(&req.System)
	req.Messages = slices.Clone(req.Messages)
	for i := range req.Messages {
		m := &req.Messages[i]
		answer = m.Role == afagent.Assistant
		str(&m.Content)
		answer = false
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
			case p.Kind == afagent.PartFile && len(p.Data) > 0 && textual(p.MIMEType):
				text := string(p.Data)
				n := &node{kind: '"', str: text}
				slots = append(slots, slot{n: n})
				done = append(done, func() error { p.Data = []byte(n.str); return nil })
			case p.Kind != afagent.PartText:
				x.s.opaque()
			}
		}
		if m.Native != nil {
			native := *m.Native
			m.Native = &native
			if err := raw(&native.Data, "Message.Native", func(n *node) {
				natives = append(natives, n)
				from := len(slots)
				x.s.collect(n, "", false, &slots, &x.docs)
				for i := range slots[from:] {
					slots[from+i].answer = slots[from+i].answer || m.Role == afagent.Assistant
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
	if err := x.s.redactSlots(ctx, slots, natives...); err != nil {
		return req, err
	}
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

func textual(mime string) bool {
	mime, _, _ = strings.Cut(strings.ToLower(strings.TrimSpace(mime)), ";")
	return strings.HasPrefix(mime, "text/") || mime == "application/json" || mime == "application/xml" || strings.HasSuffix(mime, "+json") || strings.HasSuffix(mime, "+xml")
}

// callbacks restores streamed output, and returns what to call when the
// model is done.
func (x *exchange) callbacks(req *afagent.Request) func(cut bool) {
	text, reasoning := x.s.restorer(x.textMode(), RestoreArgs), x.s.restorer(modeText, RestoreArgs)
	type args struct {
		*restorer
		id, name string
	}
	var call *args
	onText, onReasoning, onDone := req.OnText, req.OnReasoning, req.OnReasoningDone
	onDelta, onCall := req.OnToolCallDelta, req.OnToolCallDone
	send := func(to func(string), s string) {
		if to != nil && s != "" {
			to(s)
		}
	}
	endReasoning := func() { send(onReasoning, reasoning.flush()) }
	endText := func() { send(onText, text.flush()) }
	endCall := func() {
		if call != nil {
			if rest := call.flush(); rest != "" && onDelta != nil {
				onDelta(call.id, call.name, rest)
			}
			call = nil
		}
	}
	if onText != nil {
		req.OnText = func(s string) {
			if s != "" {
				endReasoning()
				endCall()
				s = text.push(s)
			}
			// An empty text is a sign of life for a watchdog.
			onText(s)
		}
	}
	if onReasoning != nil {
		req.OnReasoning = func(s string) {
			endText()
			endCall()
			onReasoning(reasoning.push(s))
		}
	}
	if onDone != nil {
		req.OnReasoningDone = func() { endReasoning(); onDone() }
	}
	if onDelta != nil {
		req.OnToolCallDelta = func(id, name, delta string) {
			endReasoning()
			endText()
			if call == nil || id != "" && id != call.id {
				endCall()
				call = &args{x.s.restorer(modeArgs, x.s.action(name)), id, name}
			}
			onDelta(id, name, call.push(delta))
		}
	}
	if onCall != nil {
		req.OnToolCallDone = func(id, name string) {
			if call != nil && call.id == id {
				endCall()
			}
			onCall(id, name)
		}
	}
	return func(cut bool) {
		text.cut, reasoning.cut = cut, cut
		endReasoning()
		endText()
		endCall()
	}
}

func (x *exchange) response(resp afagent.Response) afagent.Response {
	m := &resp.Message
	m.Content, _ = x.s.whole(m.Content, x.textMode(), RestoreArgs)
	m.ToolCalls = slices.Clone(m.ToolCalls)
	for i := range m.ToolCalls {
		c := &m.ToolCalls[i]
		c.Arguments, _ = x.s.whole(c.Arguments, modeArgs, x.s.action(c.Name))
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
		x.restore(n, "", nil, nil)
		native.Data = json.RawMessage(n.String())
		m.Native.Data = native.Data
	}
	return resp
}
