package afprivacy

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"slices"
	"strconv"
	"strings"
)

// ErrUnsupported is a request in a format this package can't read. It is
// not sent.
var ErrUnsupported = errors.New("afprivacy: the request is not a chat completions, responses, messages or embeddings request")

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
			x.restore(n, "", nil, nil, &addressScan{})
			raw = []byte(n.String())
		} else {
			// Not JSON after all: at least no placeholder gets through.
			raw = []byte(s.Restore(string(raw)))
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
	x.jsonText = structured(root)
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

func structured(root *node) bool {
	if f := root.get("response_format"); f != nil {
		return strings.HasPrefix(f.text("type"), "json")
	}
	if f := root.get("text").get("format"); f != nil {
		return strings.HasPrefix(f.text("type"), "json")
	}
	return root.get("output_config").get("format") != nil || root.get("output_format") != nil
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

// channel is one text that a stream sends in pieces.
type channel struct {
	*restorer
	id, scope, event string
	// signature, when set, returns the signature of the text's block, which
	// comes after it. A text that was cut off has none.
	signature func() string
	raw, out  strings.Builder
	// tail makes the event that carries text held back at the end.
	tail func(text string) *node
}

func (c *channel) add(text string) string {
	c.raw.WriteString(text)
	out := c.push(text)
	c.out.WriteString(out)
	return out
}

func (c *channel) close() string {
	rest := c.flush()
	c.out.WriteString(rest)
	if c.signature != nil {
		c.s.remember(signedText{c.signature(), c.out.String()}, c.raw.String())
	}
	return rest
}

// piece is a channel's text in one event.
type piece struct {
	n         *node
	id, scope string
	mode      mode
	tool      string
	// signed is the block in exchange.signatures that the text is in.
	signed string
	// event is the name of the event that tail makes, if it isn't this one's.
	event string
	// reply means text of the reply, which may come in more than one block.
	reply bool
	tail  func(string) *node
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
			for _, e := range b.x.event(event, n) {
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
		rest := c.close()
		if rest != "" {
			out = append(out, namedEvent{c.event, c.tail(rest)})
		}
	}
	x.open = kept
	return out
}

// repeats finds the texts in an event that the stream may have sent already.
// A repeat must read the same, and only its place says which text it is. A
// text that is new goes on where the last one ended. An event with the whole
// reply isn't one of these: its texts come in order.
func (x *exchange) repeats(n *node) {
	x.repeated = map[*node]*channel{}
	const text = "response.output_text"
	add := func(part *node, id string) {
		t := part.get("text")
		if typ := part.text("type"); t == nil || t.kind != '"' || typ != "output_text" && typ != "response.output_text.done" {
			return
		}
		c := x.texts[id]
		if c == nil {
			c = &channel{restorer: x.restorer(x.textMode(), RestoreArgs), id: id, scope: strings.TrimPrefix(id, text+"/")}
			c.image = &x.reply
			c.add(t.str)
			c.close()
			x.texts[id] = c
		} else if c.raw.String() != t.str {
			// It isn't clear what this is, so it gets no values.
			c = &channel{restorer: x.restorer(x.textMode(), RestoreArgs)}
			c.image.html.state, c.image.valued, c.image.images = htmlOver, true, true
			c.add(t.str)
			c.close()
		}
		x.repeated[t] = c
	}
	switch n.text("type") {
	case text + ".done":
		add(n, responsesID(n, text))
	case "response.content_part.added", "response.content_part.done":
		add(n.get("part"), responsesID(n, text))
	case "response.output_item.added", "response.output_item.done":
		item := n.get("item")
		content := item.get("content")
		if content == nil {
			return
		}
		for i, part := range content.vals {
			add(part, responsesID(contentPlace(n, i), text))
		}
	}
}

// event restores one event in place and returns the events to send before
// it: the held-back ends of texts that are over.
func (x *exchange) event(name string, n *node) []namedEvent {
	pieces, ends := x.pieces(n)
	now, skip := map[string]bool{}, map[*node]bool{}
	for _, p := range pieces {
		now[p.id], skip[p.n] = true, true
	}
	before := x.closeOpen(func(c *channel) bool { return !now[c.id] && ends(c.scope) })
	for _, p := range pieces {
		c := x.texts[p.id]
		if c == nil {
			c = &channel{restorer: x.restorer(p.mode, x.s.action(p.tool)), id: p.id, scope: p.scope}
			if p.signed != "" {
				c.signature = func() string { return x.signatures[p.signed] }
			}
			if p.reply {
				c.image = &x.reply
			}
			x.texts[p.id] = c
		}
		if !slices.Contains(x.open, c) {
			x.open = append(x.open, c)
		}
		if p.tool != "" {
			c.action = x.s.action(p.tool)
		}
		c.tail, c.event = p.tail, cmp.Or(p.event, name)
		p.n.setStr(c.add(p.n.str))
		if ends(p.scope) {
			p.n.setStr(p.n.str + c.close())
			x.open = slices.DeleteFunc(x.open, func(o *channel) bool { return o == c })
		}
	}
	x.annotations(n)
	if name != "error" && n.text("type") != "error" {
		x.repeats(n)
		x.restore(n, "", nil, skip, &addressScan{})
	}
	return before
}

// annotations moves the ranges of annotations that follow streamed text.
func (x *exchange) annotations(n *node) {
	if n.text("type") == "response.output_text.annotation.added" {
		if c := x.texts[responsesID(n, "response.output_text")]; c != nil && n.get("annotation") != nil {
			mapAnnotation(n.get("annotation"), c.position)
		}
	}
	if choices := n.get("choices"); choices != nil {
		for _, ch := range choices.vals {
			if a := ch.get("delta").get("annotations"); a != nil {
				if c := x.texts[index(ch)+".content"]; c != nil {
					mapAnnotations(a, c.position)
				}
			}
		}
	}
}

func index(n *node) string {
	if v := n.get("index"); v != nil {
		return v.raw
	}
	return "0"
}

// responsesID is the place of a text: its item, and its index there. Not all
// providers send the item's own index with every event.
func responsesID(n *node, prefix string) string { return prefix + "/" + responsesScope(n) }

func responsesScope(n *node) string {
	id := n.text("item_id")
	if v := n.get("output_index"); id == "" && v != nil {
		id = v.raw
	}
	if v := n.get("summary_index"); v != nil {
		return id + "/summary/" + v.raw
	}
	if v := n.get("content_index"); v != nil {
		return id + "/" + v.raw
	}
	return id + "/0"
}

// noScope and allScopes say which texts an event ends.
func noScope(string) bool   { return false }
func allScopes(string) bool { return true }
func scopeIs(id string) func(string) bool {
	return func(scope string) bool { return scope == id }
}

// pieces finds the partial texts in an event, and which scopes' texts it
// ends. Texts can take turns, and other events can come between the pieces of
// one, so only an event that says so ends a text.
func (x *exchange) pieces(n *node) (out []piece, ends func(scope string) bool) {
	if choices := n.get("choices"); choices != nil {
		return x.chatPieces(n, choices)
	}
	typ := n.text("type")
	switch {
	case typ == "content_block_start":
		block := n.get("content_block")
		x.tools[index(n)] = block.text("name")
		return x.blockPieces(n, block), noScope
	case typ == "content_block_stop":
		return nil, scopeIs(index(n))
	case typ == "message_delta", typ == "message_stop", typ == "error",
		typ == "response.completed", typ == "response.incomplete", typ == "response.failed":
		return nil, allScopes
	case typ == "content_block_delta":
		return x.blockPieces(n, n.get("delta")), noScope
	case typ == "response.content_part.added":
		return x.partPieces(n, n.get("part"), n), noScope
	case typ == "response.output_item.added":
		if item := n.get("item"); item != nil {
			x.tools[item.text("id")] = item.text("name")
			if content := item.get("content"); content != nil && content.kind == '[' {
				for i, part := range content.vals {
					out = append(out, x.partPieces(n, part, contentPlace(n, i))...)
				}
			}
			return out, noScope
		}
	case typ == "response.output_item.done":
		at := &node{kind: '{'}
		at.put("item_id", stringNode(n.get("item").text("id")))
		if v := n.get("output_index"); v != nil {
			at.put("output_index", v)
		}
		item := strings.TrimSuffix(responsesScope(at), "0")
		return nil, func(scope string) bool { return strings.HasPrefix(scope, item) }
	case strings.HasSuffix(typ, ".done") && (n.text("item_id") != "" || n.get("output_index") != nil):
		return nil, scopeIs(responsesScope(n))
	case strings.HasSuffix(typ, ".delta") && n.get("delta") != nil && n.get("delta").kind == '"' && !strings.Contains(typ, "audio.delta"):
		prefix := strings.TrimSuffix(typ, ".delta")
		p := piece{n: n.get("delta"), id: responsesID(n, prefix), scope: responsesScope(n), mode: modeText}
		switch {
		case prefix == "response.output_text":
			p.mode, p.reply = x.textMode(), true
		case strings.Contains(prefix, "arguments"):
			p.mode, p.tool = modeArgs, x.tools[n.text("item_id")]
		case strings.Contains(prefix, "tool_call_input"):
			// Any text, not JSON.
			p.mode, p.tool = modeValue, x.tools[n.text("item_id")]
		}
		base := n.clone()
		p.tail = func(rest string) *node {
			e := base.clone()
			e.put("delta", stringNode(rest))
			return e
		}
		return []piece{p}, noScope
	}
	return nil, noScope
}

// blockPieces finds the partial texts in from: a delta of a content block in the
// Messages API, or the start of a block, which can hold text already.
func (x *exchange) blockPieces(n, from *node) (out []piece) {
	at := index(n)
	if v := from.text("signature"); v != "" {
		x.signatures[at] = v
	}
	for _, k := range []string{"text", "thinking", "partial_json"} {
		v := from.get(k)
		if v == nil || v.kind != '"' || v.str == "" {
			continue
		}
		p := piece{n: v, id: at + "." + k, scope: at, mode: modeText, event: "content_block_delta"}
		typ := k + "_delta"
		switch k {
		case "text":
			p.mode, p.reply = x.textMode(), true
		case "thinking":
			p.signed = at
		case "partial_json":
			p.mode, p.tool, typ = modeArgs, x.tools[at], "input_json_delta"
		}
		p.tail = func(rest string) *node {
			e, d := &node{kind: '{'}, &node{kind: '{'}
			d.put("type", stringNode(typ))
			d.put(k, stringNode(rest))
			e.put("type", stringNode("content_block_delta"))
			e.put("index", &node{raw: at})
			e.put("delta", d)
			return e
		}
		out = append(out, p)
	}
	return out
}

// partPieces finds the text that a part of an item in the Responses API starts
// with, which is at place.
func (x *exchange) partPieces(n, part, place *node) []piece {
	v := part.get("text")
	if part.text("type") != "output_text" || v == nil || v.kind != '"' || v.str == "" {
		return nil
	}
	const text = "response.output_text"
	if x.texts[responsesID(place, text)] != nil {
		// The item and then its part can both say what it starts with.
		return nil
	}
	p := piece{n: v, id: responsesID(place, text), scope: responsesScope(place), mode: x.textMode(), reply: true, event: text + ".delta"}
	p.tail = func(rest string) *node {
		e := &node{kind: '{'}
		e.put("type", stringNode(text+".delta"))
		for _, k := range []string{"item_id", "output_index", "content_index"} {
			if v := place.get(k); v != nil {
				e.put(k, v.clone())
			}
		}
		e.put("delta", stringNode(rest))
		return e
	}
	return []piece{p}
}

// contentPlace is the place of the i-th part of the item in event n.
func contentPlace(n *node, i int) *node {
	at := &node{kind: '{'}
	at.put("item_id", stringNode(n.get("item").text("id")))
	if v := n.get("output_index"); v != nil {
		at.put("output_index", v)
	}
	at.put("content_index", &node{raw: strconv.Itoa(i)})
	return at
}

func (x *exchange) chatPieces(n, choices *node) (out []piece, ends func(string) bool) {
	ended := map[string]bool{}
	for _, ch := range choices.vals {
		scope := index(ch)
		delta := ch.get("delta")
		if f := ch.get("finish_reason"); f != nil && f.kind == '"' {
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
		add := func(p piece) {
			if p.n == nil || p.n.kind != '"' || p.n.str == "" {
				return
			}
			p.scope, p.id = scope, scope+"."+p.id
			out = append(out, p)
		}
		for _, k := range []string{"content", "reasoning", "reasoning_content", "refusal"} {
			m := modeText
			if k == "content" {
				m = x.textMode()
			}
			add(piece{n: delta.get(k), id: k, mode: m, tail: tail(func(d *node, rest string) { d.put(k, stringNode(rest)) })})
		}
		if details := delta.get("reasoning_details"); details != nil {
			for i, r := range details.vals {
				at := index(r)
				if r.get("index") == nil {
					at = fmt.Sprint(i)
				}
				if v := r.text("signature"); v != "" {
					x.signatures[scope+".details."+at] = v
				}
				for _, k := range []string{"text", "summary"} {
					base := r.clone()
					add(piece{n: r.get(k), id: "details." + at + "." + k, mode: modeText, signed: scope + ".details." + at, tail: tail(func(d *node, rest string) {
						item := base.clone()
						item.put(k, stringNode(rest))
						d.put("reasoning_details", &node{kind: '[', vals: []*node{item}})
					})})
				}
			}
		}
		if calls := delta.get("tool_calls"); calls != nil {
			for _, c := range calls.vals {
				id := scope + ".tool." + index(c)
				fn := c.get("function")
				if name := fn.text("name"); name != "" {
					x.tools[id] = name
				}
				idx := &node{raw: index(c)}
				add(piece{n: fn.get("arguments"), id: "tool." + index(c), mode: modeArgs, tool: x.tools[id], tail: tail(func(d *node, rest string) {
					f, item := &node{kind: '{'}, &node{kind: '{'}
					f.put("arguments", stringNode(rest))
					item.put("index", idx)
					item.put("function", f)
					d.put("tool_calls", &node{kind: '[', vals: []*node{item}})
				})})
			}
		}
	}
	return out, func(scope string) bool { return ended[scope] }
}
