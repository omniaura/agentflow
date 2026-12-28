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

// ErrOrder ends a stream whose texts of one reply don't come one after another.
// No provider is known to send that. Put together, such texts could make an
// address that no single one shows.
var ErrOrder = errors.New("afprivacy: the texts of the streamed reply are out of order")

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
	// rest is what the end of the text held back.
	rest string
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
	c.rest = c.flush()
	c.out.WriteString(c.rest)
	if c.signature != nil {
		c.s.remember(signedText{c.signature(), c.out.String()}, c.raw.String())
	}
	return c.rest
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
	// reply, when set, is the reply in exchange.replies that the text belongs
	// to. It may come in more than one text, of which place gives the order.
	reply string
	place []int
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
		rest := c.close()
		if rest != "" {
			out = append(out, namedEvent{c.event, c.tail(rest)})
		}
	}
	x.open = kept
	return out
}

// replyText is a streamed reply: where its text stands, and which of its texts
// came last.
type replyText struct {
	scan  addressScan
	id    string
	place []int
}

// follow moves the reply called name on to the text id, and returns the
// channel of the text before it, if that is still open. The texts of a reply
// must come in order, one after another, as a client may show them as one.
func (x *exchange) follow(name, id string, place []int) (*replyText, *channel, error) {
	if slices.Contains(place, math.MaxInt32) {
		// No place: see digits.
		return nil, nil, ErrOrder
	}
	t := x.replies[name]
	if t == nil {
		t = &replyText{id: id, place: place}
		x.replies[name] = t
	}
	if t.id == id {
		return t, nil, nil
	}
	if x.texts[id] != nil || slices.Compare(place, t.place) <= 0 {
		return nil, nil, ErrOrder
	}
	last := t.id
	t.id, t.place = id, place
	if i := slices.IndexFunc(x.open, func(c *channel) bool { return c.id == last }); i >= 0 {
		return t, x.open[i], nil
	}
	return t, nil, nil
}

// replyName is the name of the only reply of a Messages or Responses stream.
const replyName = "reply"

// partText returns the text of a part of a Responses reply, and the prefix of
// the events about it.
func partText(part *node) (text *node, prefix string) {
	field, prefix := textField(part)
	if text = part.get(field); text == nil || text.kind != '"' || text.str == "" {
		return nil, ""
	}
	return text, prefix
}

// textField is where a part of a reply, or the event that ends it, has its text.
func textField(part *node) (field, prefix string) {
	switch part.text("type") {
	case "output_text", "text", "response.output_text.done":
		return "text", "response.output_text"
	case "refusal", "response.refusal.done":
		return "refusal", "response.refusal"
	}
	return "", ""
}

// repeats finds the texts in an event that the stream may have sent already,
// other than those in skip. Only its place says which text it is, and it reads
// as it did in the stream. A text that is new goes on where the last one ended. An event with the whole
// reply isn't one of these: its texts come in order.
func (x *exchange) repeats(n *node, skip map[*node]bool) (before []namedEvent, err error) {
	x.repeated = map[*node]*channel{}
	added := strings.HasSuffix(n.text("type"), ".added")
	add := func(part, place *node) error {
		t, prefix := partText(part)
		if t == nil || skip[t] {
			return nil
		}
		m := modeText
		if prefix == "response.output_text" {
			m = x.textMode()
		}
		id, scope, at, err := x.replyText(place, prefix)
		if err != nil {
			return err
		}
		c := x.texts[id]
		switch {
		case c == nil:
			reply, last, err := x.follow(replyName, id, at)
			if err == nil && place == n {
				// A new text, so the item of this ID has it.
				_, err = x.item(n.text("item_id"), n.get("output_index"), owner{message: true})
			}
			if err != nil {
				return err
			}
			if last != nil {
				before = append(before, x.closeOpen(func(c *channel) bool { return c == last })...)
			}
			c = &channel{restorer: x.restorer(m, RestoreArgs), id: id, scope: scope}
			c.image = &reply.scan
			c.add(t.str)
			c.close()
			x.texts[id] = c
		case added && c.raw.String() != t.str:
			// It would stand before what came already.
			return ErrOrder
		case !added && slices.Contains(x.open, c):
			before = append(before, x.closeOpen(func(o *channel) bool { return o == c })...)
		}
		// Whatever it says, the client keeps what it was shown.
		x.repeated[t] = c
		return nil
	}
	switch n.text("type") {
	case "response.output_text.done", "response.refusal.done":
		err = add(n, n)
	case "response.content_part.added", "response.content_part.done":
		err = add(n.get("part"), n)
	case "response.output_item.added", "response.output_item.done":
		content := n.get("item").get("content")
		if content == nil {
			break
		}
		for i, part := range content.vals {
			if err = add(part, contentPlace(n, i)); err != nil {
				break
			}
		}
	}
	return before, err
}

// event restores one event in place and returns the events to send before
// it: the held-back ends of texts that are over.
func (x *exchange) event(name string, n *node) ([]namedEvent, error) {
	var before []namedEvent
	if n.text("type") == "response.output_item.added" {
		// Later events may leave the place out.
		if _, err := x.item(n.get("item").text("id"), n.get("output_index"), owner{whole: true, message: n.get("item").text("type") == "message"}); err != nil {
			return nil, err
		}
	}
	if n.text("type") == "content_block_start" {
		// A new block, even where one was before.
		at := index(n)
		before = x.closeOpen(func(c *channel) bool { return c.scope == at })
		delete(x.signatures, at)
		for _, k := range blockTexts {
			delete(x.texts, at+"."+k)
		}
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
	shown := map[*channel]*node{} // the last piece of each text in this event
	for _, p := range pieces {
		var reply *replyText
		if p.reply != "" {
			var last *channel
			if reply, last, err = x.follow(p.reply, p.id, p.place); err != nil {
				return nil, err
			}
			if last != nil {
				// The text before this one is over.
				rest := x.closeOpen(func(c *channel) bool { return c == last })
				if at := shown[last]; at == nil {
					before = append(before, rest...)
				} else if len(rest) > 0 {
					at.setStr(at.str + last.rest)
				}
			}
		}
		c := x.texts[p.id]
		if c == nil {
			c = &channel{restorer: x.restorer(p.mode, x.s.action(p.tool)), id: p.id, scope: p.scope}
			if p.signed != "" {
				c.signature = func() string { return x.signatures[p.signed] }
			}
			if reply != nil {
				c.image = &reply.scan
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
		shown[c] = p.n
		if ends(p.scope) {
			p.n.setStr(p.n.str + c.close())
			x.open = slices.DeleteFunc(x.open, func(o *channel) bool { return o == c })
		}
	}
	x.annotations(n)
	if name != "error" && n.text("type") != "error" {
		ended, err := x.repeats(n, skip)
		if err != nil {
			return nil, err
		}
		before = append(before, ended...)
		x.restore(n, "", nil, skip, &addressScan{})
	}
	return before, nil
}

// annotations moves the ranges of annotations that follow streamed text.
func (x *exchange) annotations(n *node) {
	if n.text("type") == "response.output_text.annotation.added" {
		id, _, _, _ := x.replyText(n, "response.output_text")
		if c := x.texts[id]; c != nil && n.get("annotation") != nil {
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
	return digits(n.get("index"))
}

// digits is n as a whole number, or "0" if it isn't a number. One that isn't
// whole, or is too large, is a place after all others: no client can say
// where it is, and what comes after it ends the stream.
func digits(n *node) string {
	if n == nil {
		return "0"
	}
	// "-0" and "2e0" are whole numbers too.
	f, err := strconv.ParseFloat(n.raw, 64)
	if n.kind != 0 || err != nil && !errors.Is(err, strconv.ErrRange) {
		return "0"
	}
	if f != math.Trunc(f) || math.Abs(f) > math.MaxInt32 {
		return strconv.Itoa(math.MaxInt32)
	}
	return strconv.Itoa(int(f))
}

// places are numbers that give the order of a reply's texts.
func places(numbers ...string) []int {
	out := make([]int, len(numbers))
	for i, n := range numbers {
		out[i], _ = strconv.Atoi(n)
	}
	return out
}

// owner is a place in a reply, and whether an event about the whole item gives
// its ID. Only messages count: some providers give all items one place.
type owner struct {
	place          int
	whole, message bool
}

// item is the place of the item that a Responses event is about. Not all
// providers give it with every event: then the item's ID says it, or it is the
// next one.
func (x *exchange) item(id string, index *node, by owner) (int, error) {
	at, known := x.items[id]
	if index != nil {
		given := places(digits(index))[0]
		if known && id != "" && given != at {
			return 0, ErrOrder
		}
		at = given
	} else if id == "" {
		// It is the only one. After another, a client can't tell either.
		if x.lastItem > 0 {
			return 0, ErrOrder
		}
	} else if !known {
		at = x.lastItem + 1
	}
	if id != "" {
		x.items[id] = at
		// Some providers give an item another ID in its texts' events. But two
		// items at one place are ones that a client may keep apart.
		by.place = at
		if other := x.owners[by]; by.message && other != "" && other != id {
			return 0, ErrOrder
		}
		if a, b := x.owners[owner{at, true, true}], x.owners[owner{at, false, true}]; a != "" && b != "" && id != a && id != b {
			return 0, ErrOrder
		}
		x.owners[by] = id
	}
	x.lastItem = max(at, x.lastItem)
	return at, nil
}

// replyText returns what a text of a Responses reply is known by. That is its
// place, as its ID can be left out.
func (x *exchange) replyText(n *node, prefix string) (id, scope string, place []int, err error) {
	// Repeats and annotations can have the ID of either kind.
	either := n.text("type") == "response.content_part.done" || n.text("type") == "response.output_text.annotation.added"
	item, err := x.item(n.text("item_id"), n.get("output_index"), owner{whole: n.get("whole") != nil, message: !either})
	if err != nil {
		return "", "", nil, err
	}
	part := digits(n.get("content_index"))
	scope = fmt.Sprintf("#%d/%s", item, part)
	return prefix + scope, scope, places(strconv.Itoa(item), part), nil
}

// sign adds to a signature, which can come in pieces. Some providers repeat
// the whole one.
func (x *exchange) sign(at, signature string) {
	if x.signatures[at] != signature {
		x.signatures[at] += signature
	}
}

// responsesID is the place of a text: its item, and its index there. Not all
// providers send the item's own index with every event.
func responsesID(n *node, prefix string) string { return prefix + "/" + responsesScope(n) }

func responsesScope(n *node) string {
	id := n.text("item_id")
	if v := n.get("output_index"); id == "" && v != nil {
		id = digits(v)
	}
	if v := n.get("summary_index"); v != nil {
		return id + "/summary/" + digits(v)
	}
	return id + "/" + digits(n.get("content_index"))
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
func (x *exchange) pieces(n *node) (out []piece, ends func(scope string) bool, err error) {
	if choices := n.get("choices"); choices != nil {
		return x.chatPieces(n, choices)
	}
	typ := n.text("type")
	switch {
	case strings.HasPrefix(typ, "content_block_") && index(n) == strconv.Itoa(math.MaxInt32):
		// No place: see digits.
		return nil, nil, ErrOrder
	case typ == "content_block_start":
		block := n.get("content_block")
		x.tools[index(n)] = block.text("name")
		return x.blockPieces(n, block), noScope, nil
	case typ == "content_block_stop":
		return nil, scopeIs(index(n)), nil
	case typ == "message_delta", typ == "message_stop", typ == "error",
		typ == "response.completed", typ == "response.incomplete", typ == "response.failed":
		return nil, allScopes, nil
	case typ == "content_block_delta":
		return x.blockPieces(n, n.get("delta")), noScope, nil
	case typ == "response.content_part.added":
		out, err = x.partPieces(n, n.get("part"), n)
		return out, noScope, err
	case typ == "response.output_item.added":
		if item := n.get("item"); item != nil {
			id, name := item.text("id"), item.text("name")
			if was, ok := x.tools[id]; ok && id != "" && was != name {
				return nil, nil, ErrOrder
			}
			x.tools[id] = name
			if content := item.get("content"); content != nil && content.kind == '[' {
				for i, part := range content.vals {
					more, err := x.partPieces(n, part, contentPlace(n, i))
					if err == nil && len(more) > 0 {
						// The text's own events must go on with this item.
						_, err = x.item(item.text("id"), n.get("output_index"), owner{message: true})
					}
					if err != nil {
						return nil, nil, err
					}
					out = append(out, more...)
				}
			}
			return out, noScope, nil
		}
	case typ == "response.output_item.done":
		at := contentPlace(n, 0)
		item := strings.TrimSuffix(responsesScope(at), "0")
		if n.get("item").text("type") != "message" {
			return nil, func(scope string) bool { return strings.HasPrefix(scope, item) }, nil
		}
		_, reply, _, err := x.replyText(at, "")
		reply = strings.TrimSuffix(reply, "0")
		return nil, func(scope string) bool { return strings.HasPrefix(scope, item) || strings.HasPrefix(scope, reply) }, err
	case strings.HasSuffix(typ, ".done") && (n.text("item_id") != "" || n.get("output_index") != nil):
		other := responsesScope(n)
		part := n
		if typ == "response.content_part.done" {
			part = n.get("part")
		}
		if _, prefix := textField(part); prefix == "" {
			return nil, scopeIs(other), nil
		}
		_, reply, _, err := x.replyText(n, "")
		return nil, func(scope string) bool { return scope == reply || scope == other }, err
	case strings.HasSuffix(typ, ".delta") && n.get("delta") != nil && n.get("delta").kind == '"' && n.text("delta") != "" && !strings.Contains(typ, "audio.delta"):
		prefix := strings.TrimSuffix(typ, ".delta")
		p := piece{n: n.get("delta"), id: responsesID(n, prefix), scope: responsesScope(n), mode: modeText}
		switch {
		case prefix == "response.output_text", prefix == "response.refusal":
			if prefix == "response.output_text" {
				p.mode = x.textMode()
			}
			p.reply = replyName
			if p.id, p.scope, p.place, err = x.replyText(n, prefix); err != nil {
				return nil, nil, err
			}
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
		return []piece{p}, noScope, nil
	}
	return nil, noScope, nil
}

// blockTexts are the texts that a content block can have.
var blockTexts = []string{"text", "thinking", "partial_json"}

// blockPieces finds the partial texts in from: a delta of a content block in the
// Messages API, or the start of a block, which can hold text already.
func (x *exchange) blockPieces(n, from *node) (out []piece) {
	at := index(n)
	x.signatures[at] += from.text("signature")
	for _, k := range blockTexts {
		v := from.get(k)
		if v == nil || v.kind != '"' || v.str == "" {
			continue
		}
		p := piece{n: v, id: at + "." + k, scope: at, mode: modeText, event: "content_block_delta"}
		typ := k + "_delta"
		switch k {
		case "text":
			p.mode, p.reply, p.place = x.textMode(), replyName, places(at)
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
func (x *exchange) partPieces(n, part, place *node) ([]piece, error) {
	v, text := partText(part)
	if v == nil {
		return nil, nil
	}
	id, scope, at, err := x.replyText(place, text)
	if err != nil || x.texts[id] != nil {
		// The item and then its part can both say what it starts with.
		return nil, err
	}
	p := piece{n: v, id: id, scope: scope, reply: replyName, place: at, event: text + ".delta"}
	if text == "response.output_text" {
		p.mode = x.textMode()
	}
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
	return []piece{p}, nil
}

// contentPlace is the place of the i-th part of the item in event n.
func contentPlace(n *node, i int) *node {
	at := &node{kind: '{'}
	at.put("whole", &node{raw: "true"})
	at.put("item_id", stringNode(n.get("item").text("id")))
	if v := n.get("output_index"); v != nil {
		at.put("output_index", v)
	}
	at.put("content_index", &node{raw: strconv.Itoa(i)})
	return at
}

func (x *exchange) chatPieces(n, choices *node) (out []piece, ends func(string) bool, err error) {
	ended := map[string]bool{}
	for _, ch := range choices.vals {
		scope := index(ch)
		if scope == strconv.Itoa(math.MaxInt32) {
			// No place: see digits.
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
		add := func(p piece) {
			if p.n == nil || p.n.kind != '"' || p.n.str == "" {
				return
			}
			p.scope, p.id = scope, scope+"."+p.id
			out = append(out, p)
		}
		for _, k := range []string{"content", "reasoning", "reasoning_content", "refusal"} {
			p := piece{n: delta.get(k), id: k, mode: modeText}
			switch k {
			case "content":
				p.mode, p.reply, p.place = x.textMode(), scope, []int{0}
			case "refusal":
				p.reply, p.place = scope, []int{1}
			}
			p.tail = tail(func(d *node, rest string) { d.put(k, stringNode(rest)) })
			add(p)
		}
		if details := delta.get("reasoning_details"); details != nil {
			for i, r := range details.vals {
				at := index(r)
				if r.get("index") == nil {
					place := fmt.Sprintf("%s.%d", scope, i)
					at = fmt.Sprintf("%d#%d", i, x.restarts[place])
					if x.signatures[scope+".details."+at] != "" && r.text("text")+r.text("summary") != "" {
						// The signature ended the text that was here.
						x.restarts[place]++
						at = fmt.Sprintf("%d#%d", i, x.restarts[place])
					}
				}
				if v := r.text("signature"); v != "" {
					x.sign(scope+".details."+at, v)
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
				if index(c) == strconv.Itoa(math.MaxInt32) {
					return nil, nil, ErrOrder
				}
				id := scope + ".tool." + index(c)
				fn := c.get("function")
				// A name may come in pieces, or again. It says what the tool may
				// get, so it can't change once the arguments have begun.
				if name, was := fn.text("name"), x.tools[id]; name != "" {
					// The same again is a repeat, or the next piece as clients
					// read it. Both names must allow the same. None is this long.
					if len(x.joined[id]) < 1024 {
						x.joined[id] += name
					}
					again := name == was
					if !again {
						x.tools[id] += name
					}
					if x.begun[id] && !again || x.s.action(x.tools[id]) != x.s.action(x.joined[id]) {
						return nil, nil, ErrOrder
					}
				}
				x.begun[id] = x.begun[id] || fn.text("arguments") != ""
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
	return out, func(scope string) bool { return ended[scope] }, nil
}
