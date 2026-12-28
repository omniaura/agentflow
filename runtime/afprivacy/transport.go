package afprivacy

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"mime"
	"net/http"
	"slices"
	"strconv"
	"strings"
)

// ErrUnsupported is a request in a format this package can't read. It is
// not sent.
var ErrUnsupported = errors.New("afprivacy: the request is not a chat completions, responses, messages or embeddings request")

// ErrOrder ends a stream that changes which tool a call is for after its
// arguments have begun, or that gives a call no place. No provider is known to
// send that.
var ErrOrder = errors.New("afprivacy: a streamed tool call can't be followed")

// Middleware does what Wrap does for code that calls a provider SDK: pass it
// to option.WithMiddleware of the OpenAI or Anthropic Go SDK. It reads the
// Chat Completions, Responses, Messages and Embeddings formats, streamed or
// not. List it last, so other middleware sees real values, or first, so it
// sees placeholders.
func (s *Session) Middleware(req *http.Request, next func(*http.Request) (*http.Response, error)) (*http.Response, error) {
	if req.Body == nil || req.Body == http.NoBody {
		return next(req)
	}
	body, err := io.ReadAll(req.Body)
	req.Body.Close()
	if err != nil {
		return nil, err
	}
	x := s.exchange(req.Context())
	out, err := x.body(req.Context(), req.URL.Path, body)
	if err != nil {
		return nil, err
	}
	sent := req.Clone(req.Context())
	sent.Body = io.NopCloser(bytes.NewReader(out))
	sent.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(out)), nil }
	sent.ContentLength = int64(len(out))
	sent.Header.Del("Content-Length")
	// The answer must be readable here.
	sent.Header.Del("Accept-Encoding")
	resp, err := next(sent)
	if err != nil || resp == nil || resp.Body == nil || resp.StatusCode >= 300 {
		// An error may repeat the request. It keeps its placeholders: it is
		// more likely to be logged than shown.
		return resp, err
	}
	if kind, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type")); kind == "text/event-stream" {
		resp.Body = &sseBody{x: x, src: resp.Body, r: bufio.NewReader(resp.Body)}
	} else {
		raw, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			return nil, err
		}
		if n, err := parseJSON(string(raw)); err == nil {
			x.restore(n, nil)
			raw = []byte(n.String())
		}
		resp.Body = io.NopCloser(bytes.NewReader(raw))
	}
	resp.ContentLength = -1
	resp.Header.Del("Content-Length")
	return resp, nil
}

// Transport is Middleware as an http.RoundTripper over base, or over
// http.DefaultTransport when base is nil.
func (s *Session) Transport(base http.RoundTripper) http.RoundTripper {
	if base == nil {
		base = http.DefaultTransport
	}
	return roundTripper(func(req *http.Request) (*http.Response, error) { return s.Middleware(req, base.RoundTrip) })
}

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// body redacts a request body.
func (x *exchange) body(ctx context.Context, path string, body []byte) ([]byte, error) {
	root, err := parseJSON(string(body))
	if err != nil || root.kind != '{' || !isRequest(root) {
		return nil, ErrUnsupported
	}
	w := &walker{s: x.s}
	w.walk(root, "", nil)
	if err := w.redact(ctx, root); err != nil {
		return nil, err
	}
	x.docs = w.docs
	if !x.s.cfg.NoNote && !strings.Contains(path, "/embeddings") {
		addNote(root, path)
	}
	return []byte(root.String()), nil
}

// isRequest reports a request of a known format. The text of a Responses
// request can be a stored prompt with its variables. A prompt that is a string
// belongs to an older format.
func isRequest(root *node) bool {
	prompt := root.get("prompt")
	return root.get("messages") != nil || root.get("input") != nil || prompt != nil && prompt.kind == '{'
}

// addNote puts Note at the end of the system prompt.
func addNote(root *node, path string) {
	part := func(typ string) *node {
		n := &node{kind: '{'}
		n.put("type", stringNode(typ))
		n.put("text", stringNode(Note))
		return n
	}
	add := func(holder *node, key string) {
		switch v := holder.get(key); {
		case v == nil || v.kind == 0 || v.kind == '"' && v.str == "":
			holder.put(key, stringNode(Note))
		case v.kind == '"':
			v.setStr(v.str + "\n\n" + Note)
		case v.kind == '[':
			v.vals = append(v.vals, part("text"))
		}
	}
	msgs := root.get("messages")
	switch {
	case msgs == nil:
		add(root, "instructions")
	case root.get("system") != nil || root.get("anthropic_version") != nil || strings.Contains(path, "/messages"):
		add(root, "system")
	case msgs.kind == '[':
		if len(msgs.vals) > 0 {
			if r := msgs.vals[0].text("role"); r == "system" || r == "developer" {
				add(msgs.vals[0], "content")
				return
			}
		}
		m := &node{kind: '{'}
		m.put("role", stringNode("system"))
		m.put("content", stringNode(Note))
		msgs.vals = append([]*node{m}, msgs.vals...)
	}
}

// channel is one call's arguments, which a stream sends in pieces.
type channel struct {
	*restorer
	id, scope, event string
	// tail makes the event that carries text held back at the end.
	tail func(text string) *node
}

// piece is a channel's text in one event.
type piece struct {
	n         *node
	id, scope string
	mode      mode
	tool      string
	tail      func(string) *node
}

// sseBody rewrites a stream of server-sent events as it is read.
type sseBody struct {
	x   *exchange
	src io.Closer
	r   *bufio.Reader
	out bytes.Buffer
	err error
}

func (b *sseBody) Close() error { return b.src.Close() }

func (b *sseBody) Read(p []byte) (int, error) {
	for b.out.Len() == 0 {
		if b.err != nil {
			return 0, b.err
		}
		b.next()
	}
	return b.out.Read(p)
}

// next reads one event.
func (b *sseBody) next() {
	var other, data []string
	event := ""
	for {
		line, err := b.r.ReadString('\n')
		text := strings.TrimRight(line, "\r\n")
		if d, ok := strings.CutPrefix(text, "data:"); ok {
			data = append(data, strings.TrimPrefix(d, " "))
		} else if text != "" {
			other = append(other, text)
			if e, ok := strings.CutPrefix(text, "event:"); ok {
				event = strings.TrimSpace(e)
			}
		}
		if err != nil {
			b.err = err
			break
		}
		if text == "" {
			break
		}
	}
	if len(data) > 0 {
		n, err := parseJSON(strings.Join(data, "\n"))
		if strings.TrimSpace(strings.Join(data, "")) == "" {
			// A sign of life.
			b.write(other, "")
		} else if err != nil || n.kind != '{' {
			b.end()
			b.write(other, strings.Join(data, "\n"))
		} else {
			before, err := b.x.event(event, n)
			if err != nil {
				b.x.open, b.err = nil, err
				return
			}
			for _, e := range before {
				b.write(eventLine(e.name), e.n.String())
			}
			b.write(other, n.String())
		}
	} else if len(other) > 0 {
		b.out.WriteString(strings.Join(other, "\n") + "\n\n")
	}
	if b.err != nil {
		b.end()
	}
}

func eventLine(name string) []string {
	if name == "" {
		return nil
	}
	return []string{"event: " + name}
}

func (b *sseBody) write(lines []string, data string) {
	for _, l := range lines {
		fmt.Fprintln(&b.out, l)
	}
	fmt.Fprintf(&b.out, "data: %s\n\n", data)
}

func (b *sseBody) end() {
	// Texts still open here were not ended by the provider.
	for _, c := range b.x.open {
		c.cut = true
	}
	for _, e := range b.x.closeOpen(func(*channel) bool { return true }) {
		b.write(eventLine(e.name), e.n.String())
	}
}

type namedEvent struct {
	name string
	n    *node
}

// closeOpen ends the channels that pick reports, and returns events for the
// text they held back.
func (x *exchange) closeOpen(pick func(*channel) bool) []namedEvent {
	var out []namedEvent
	kept := x.open[:0]
	for _, c := range x.open {
		if !pick(c) {
			kept = append(kept, c)
			continue
		}
		if rest := c.flush(); rest != "" {
			out = append(out, namedEvent{c.event, c.tail(rest)})
		}
	}
	x.open = kept
	return out
}

// event restores one event in place and returns the events to send before
// it: the held-back ends of arguments that are over.
func (x *exchange) event(name string, n *node) ([]namedEvent, error) {
	var before []namedEvent
	if n.text("type") == "content_block_start" {
		// A new block, even where one was before.
		at := index(n)
		before = x.closeOpen(func(c *channel) bool { return c.scope == at })
		delete(x.calls, at)
	}
	pieces, ends, err := x.pieces(n)
	if err != nil {
		return nil, err
	}
	now, skip := map[string]bool{}, map[*node]bool{}
	for _, p := range pieces {
		now[p.id], skip[p.n] = true, true
	}
	before = append(before, x.closeOpen(func(c *channel) bool { return !now[c.id] && ends(c.scope) })...)
	for _, p := range pieces {
		c := x.calls[p.id]
		if c == nil {
			c = &channel{restorer: x.s.restorer(x.ctx, p.mode, RefuseArgs), id: p.id, scope: p.scope}
			x.calls[p.id] = c
		}
		if !slices.Contains(x.open, c) {
			x.open = append(x.open, c)
		}
		c.action, c.tail, c.event = x.s.action(p.tool), p.tail, name
		p.n.setStr(c.push(p.n.str))
		if ends(p.scope) {
			p.n.setStr(p.n.str + c.flush())
			x.open = slices.DeleteFunc(x.open, func(o *channel) bool { return o == c })
		}
	}
	if name != "error" && n.text("type") != "error" {
		x.restore(n, skip)
	}
	return before, nil
}

func index(n *node) string {
	return digits(n.get("index"))
}

// digits is n as a whole number, or "0" if it isn't there. Anything else than a
// whole number is no place: no client can say which call it means.
func digits(n *node) string {
	if n == nil || n.kind == 0 && n.raw == "null" {
		return "0"
	}
	// "-0" and "2e0" are whole numbers too.
	f, err := strconv.ParseFloat(n.raw, 64)
	if n.kind != 0 || err != nil || f != math.Trunc(f) || math.Abs(f) > math.MaxInt32 {
		return noPlace
	}
	return strconv.Itoa(int(f))
}

// callScope is the place of a call's arguments in a Responses reply.
func callScope(n *node) string {
	if id := n.text("item_id"); id != "" {
		return id
	}
	return "#" + digits(n.get("output_index"))
}

// noScope and allScopes say which texts an event ends.
func noScope(string) bool   { return false }
func allScopes(string) bool { return true }
func scopeIs(id string) func(string) bool {
	return func(scope string) bool { return scope == id }
}

// noPlace is what digits returns for a number that is no place.
var noPlace = strconv.Itoa(math.MaxInt32)

// pieces finds the partial arguments in an event, and which scopes' arguments
// it ends. Calls can take turns, and other events can come between the pieces
// of one, so only an event that says so ends one.
func (x *exchange) pieces(n *node) (out []piece, ends func(scope string) bool, err error) {
	if choices := n.get("choices"); choices != nil {
		return x.chatPieces(n, choices)
	}
	typ := n.text("type")
	switch {
	case strings.HasPrefix(typ, "content_block_") && index(n) == noPlace, digits(n.get("output_index")) == noPlace:
		return nil, nil, ErrOrder
	case typ == "content_block_start":
		block := n.get("content_block")
		x.tools[index(n)] = ""
		if block.text("type") == "tool_use" {
			x.tools[index(n)] = block.text("name")
		}
	case typ == "content_block_stop":
		return nil, scopeIs(index(n)), nil
	case typ == "message_delta", typ == "message_stop", typ == "error",
		typ == "response.completed", typ == "response.incomplete", typ == "response.failed":
		return nil, allScopes, nil
	case typ == "content_block_delta":
		at, v := index(n), n.get("delta").get("partial_json")
		if v == nil || v.kind != '"' || v.str == "" || x.tools[at] == "" {
			return nil, noScope, nil
		}
		return []piece{{n: v, id: at, scope: at, mode: modeArgs, tool: x.tools[at], tail: func(rest string) *node {
			e, d := &node{kind: '{'}, &node{kind: '{'}
			d.put("type", stringNode("input_json_delta"))
			d.put("partial_json", stringNode(rest))
			e.put("type", stringNode("content_block_delta"))
			e.put("index", &node{raw: at})
			e.put("delta", d)
			return e
		}}}, noScope, nil
	case typ == "response.output_item.added":
		if item := n.get("item"); item.text("type") != "" && hostCall(item.text("type")) {
			// Without an ID, its events go by its place.
			id, name := item.text("id"), item.text("name")
			places := []string{id}
			if at := "#" + digits(n.get("output_index")); id == "" {
				places = []string{at}
			} else if n.get("output_index") != nil {
				places = append(places, at)
			}
			for _, at := range places {
				if was := x.tools[at]; was != "" && name != "" && was != name {
					return nil, nil, ErrOrder
				}
				if name != "" {
					x.tools[at] = name
				}
			}
		}
	case typ == "response.output_item.done":
		at := &node{kind: '{'}
		at.put("item_id", stringNode(n.get("item").text("id")))
		at.put("output_index", cmp.Or(n.get("output_index"), &node{raw: "0"}))
		if was, name := x.tools[callScope(at)], n.get("item").text("name"); was != "" && name != was {
			return nil, nil, ErrOrder
		}
		return nil, scopeIs(callScope(at)), nil
	case strings.HasSuffix(typ, ".done") && hostCall(typ):
		return nil, scopeIs(callScope(n)), nil
	case strings.HasSuffix(typ, ".delta") && hostCall(typ) && n.text("delta") != "":
		p := piece{n: n.get("delta"), id: callScope(n), scope: callScope(n), mode: modeArgs, tool: x.tools[callScope(n)]}
		if strings.Contains(typ, "tool_call_input") {
			// Any text, not JSON.
			p.mode = modeValue
		}
		base := n.clone()
		p.tail = func(rest string) *node {
			e := base.clone()
			e.put("delta", stringNode(rest))
			return e
		}
		return []piece{p}, noScope, nil
	}
	return nil, noScope, nil
}

func (x *exchange) chatPieces(n, choices *node) (out []piece, ends func(string) bool, err error) {
	ended := map[string]bool{}
	for _, ch := range choices.vals {
		scope := index(ch)
		if scope == noPlace {
			return nil, nil, ErrOrder
		}
		delta := ch.get("delta")
		if f := ch.get("finish_reason"); f != nil && f.kind == '"' && f.str != "" {
			ended[scope] = true
		}
		// tail builds a chunk with only the delta that set makes.
		tail := func(set func(delta *node, rest string)) func(string) *node {
			base := &node{kind: '{'}
			for _, k := range []string{"id", "object", "created", "model", "provider"} {
				if v := n.get(k); v != nil {
					base.put(k, v.clone())
				}
			}
			idx := &node{raw: scope}
			return func(rest string) *node {
				e, c, d := base.clone(), &node{kind: '{'}, &node{kind: '{'}
				set(d, rest)
				c.put("index", idx)
				c.put("delta", d)
				c.put("finish_reason", &node{raw: "null"})
				e.put("choices", &node{kind: '[', vals: []*node{c}})
				return e
			}
		}
		if calls := delta.get("tool_calls"); calls != nil {
			for _, c := range calls.vals {
				if index(c) == noPlace {
					return nil, nil, ErrOrder
				}
				id := scope + ".tool." + index(c)
				fn := c.get("function")
				if x.provider[id] = x.provider[id] || !hostCall(c.text("type")); x.provider[id] {
					continue
				}
				// A name may come in pieces, or again. It says what the tool may
				// get, so it can't change once the arguments have begun.
				if name, was := fn.text("name"), x.tools[id]; name != "" {
					switch {
					case name == was:
						// Some gateways repeat it. Clients may add it up, so they
						// get it once, and read the same name as here.
						fn.remove("name")
					case x.begun[id]:
						return nil, nil, ErrOrder
					default:
						x.tools[id] += name
					}
				}
				x.begun[id] = x.begun[id] || fn.text("arguments") != ""
				idx := &node{raw: index(c)}
				v := fn.get("arguments")
				if v == nil || v.kind != '"' || v.str == "" {
					continue
				}
				out = append(out, piece{n: v, id: id, scope: scope, mode: modeArgs, tool: x.tools[id], tail: tail(func(d *node, rest string) {
					f, item := &node{kind: '{'}, &node{kind: '{'}
					f.put("arguments", stringNode(rest))
					item.put("index", idx)
					item.put("function", f)
					d.put("tool_calls", &node{kind: '[', vals: []*node{item}})
				})})
			}
		}
	}
	return out, func(scope string) bool { return ended[scope] }, nil
}
