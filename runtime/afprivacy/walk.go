package afprivacy

import (
	"context"
	"encoding/base64"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

// fixed are the keys, outside tool arguments, whose strings a provider reads
// as identifiers, enums or signed data rather than as text. A name and an
// address are fixed only in some places: see fixedAt.
var fixed = func() map[string]bool {
	m := map[string]bool{}
	for _, k := range strings.Fields(`type role id tool_use_id tool_call_id call_id item_id model signature
		encrypted_content media_type mime_type format file_id prompt_cache_key previous_response_id
		status object detail service_tier effort ttl finish_reason stop_reason system_fingerprint provider`) {
		m[k] = true
	}
	return m
}()

// fixedAt reports whether the string at key in parent is not text.
func fixedAt(key string, parent *node) bool {
	switch key {
	case "name":
		// The name of a tool or a schema, but not of a message's author.
		if parent.get("role") != nil {
			return false
		}
		for _, k := range []string{"type", "arguments", "parameters", "input_schema", "schema", "input", "description", "strict"} {
			if parent.get(k) != nil {
				return true
			}
		}
		return parent != nil && len(parent.keys) == 1
	case "url":
		// Where the provider fetches an image or a file.
		switch parent.text("type") {
		case "url", "image", "image_url", "input_image", "document", "file", "input_file":
			return true
		}
		return false
	}
	return fixed[key]
}

// settings are the parts of a request that configure it and hold no text.
var settings = map[string]bool{"provider": true, "models": true, "reasoning": true, "thinking": true, "modalities": true, "stream_options": true,
	"tool_choice": true, "include": true, "usage": true, "cache_control": true, "audio": true}

var media = map[string]bool{"image_url": true, "file_url": true, "file_uri": true, "file_id": true, "file_data": true, "input_audio": true}

// slot is a string of a request to redact.
type slot struct {
	n *node
	// doc, when set, records how the string's positions changed.
	doc *offsets
	// answer means the model wrote it.
	answer bool
	// signature is that of the block of reasoning it is in, if any.
	signature string
	// encode, when set, encodes the text of a file that n holds.
	encode func(text string) string
	text   string
}

// walker lists the strings of a request to redact.
type walker struct {
	s     *Session
	slots []slot
	docs  []*offsets
}

func (w *walker) add(sl slot) { w.slots = append(w.slots, sl) }

// from marks the slots added since the walker had n.
func (w *walker) from(n int, mark func(*slot)) {
	for i := range w.slots[n:] {
		mark(&w.slots[n+i])
	}
}

// minNumber is the fewest digits of a JSON number that may be private, such
// as a card's security code.
const minNumber = 3

// free lists everything under n: it is the user's data, such as a tool's
// arguments. key labels it.
func (w *walker) free(n *node, key string) {
	switch n.kind {
	case '{':
		for i, k := range n.keys {
			w.add(slot{n: k})
			w.free(n.vals[i], k.str)
		}
	case '[':
		for _, v := range n.vals {
			w.free(v, key)
		}
	case '"':
		n.label = key
		w.add(slot{n: n})
	default:
		if len(n.raw) >= minNumber {
			n.str = key
			w.add(slot{n: n})
		}
	}
}

// walk lists the text under n, which is at key in parent.
func (w *walker) walk(n *node, key string, parent *node) {
	switch n.kind {
	case '{':
		start := len(w.slots)
		if n.text("type") == "document" {
			w.docs = append(w.docs, nil)
		}
		request := parent == nil && (isRequest(n))
		for i, k := range n.keys {
			if !request || !settings[k.str] {
				w.member(n, k.str, n.vals[i])
			}
		}
		if typ := n.text("type"); typ == "reasoning" || typ == "mcp_approval_request" || strings.HasSuffix(typ, "_call") {
			// Items of the Responses API, which have no role.
			w.from(start, func(sl *slot) { sl.answer = true })
		}
		if n.text("role") == "assistant" {
			w.from(start, func(sl *slot) { sl.answer = true })
		}
		if signature := n.text("signature"); signature != "" {
			w.from(start, func(sl *slot) { sl.signature = signature })
		}
	case '[':
		for _, v := range n.vals {
			w.walk(v, key, parent)
		}
	case '"':
		if !fixedAt(key, parent) {
			w.add(slot{n: n})
		}
	}
}

func (w *walker) member(n *node, key string, v *node) {
	switch {
	case v.kind == '{' && (key == "input_schema" || key == "parameters" || key == "schema"):
		relaxSchema(v)
		w.schema(v)
	case v.kind == '{' && (key == "input" || key == "metadata"), key == "input_examples":
		w.free(v, "")
	case v.kind == '{' && key == "variables":
		// A stored prompt's variables: names chosen by the host.
		for i, k := range v.keys {
			item := v.vals[i]
			if item.kind == '[' && len(item.vals) > 0 {
				item = item.vals[0]
			}
			if strings.HasPrefix(item.text("type"), "input_") {
				w.walk(v.vals[i], "", v)
			} else {
				w.free(v.vals[i], k.str)
			}
		}
	case (media[key] || key == "url") && v.kind == '"' && w.file(v):
	case media[key], key == "url" && strings.HasPrefix(n.text("type"), "input_"):
		w.s.opaque()
	case key == "data" && v.kind == '"':
		switch n.text("type") {
		case "base64":
			b, err := decode64(v.str)
			if err != nil || !textual(n.text("media_type")) {
				w.s.opaque()
				return
			}
			w.add(slot{n: v, text: string(b), encode: encode64})
		case "redacted_thinking", "reasoning.encrypted":
			w.s.opaque()
		case "text":
			off := &offsets{}
			if len(w.docs) > 0 {
				w.docs[len(w.docs)-1] = off
			}
			w.add(slot{n: v, doc: off})
		default:
			w.add(slot{n: v})
		}
	default:
		w.walk(v, key, n)
	}
}

func (s *Session) opaque() {
	s.mu.Lock()
	s.stats.Opaque++
	s.mu.Unlock()
}

func encode64(text string) string { return base64.StdEncoding.EncodeToString([]byte(text)) }

// file lists a text file given as a data URI, and reports whether v is one.
func (w *walker) file(v *node) bool {
	text, encode, ok := textURI(v.str)
	if !ok && !strings.Contains(v.str, ":") {
		// A file as bare base64.
		if b, err := decode64(v.str); err == nil && len(b) > 0 && textFile("", b) {
			text, encode, ok = string(b), encode64, true
		}
	}
	if ok {
		w.add(slot{n: v, text: text, encode: encode})
	}
	return ok
}

var noSpace = strings.NewReplacer(" ", "", "\t", "", "\r", "", "\n", "")

// decode64 decodes base64 with its padding or without, on one line or more.
func decode64(data string) ([]byte, error) {
	return base64.RawStdEncoding.DecodeString(strings.TrimRight(noSpace.Replace(data), "="))
}

// strayPercent matches percent signs, with their digits if they have two.
var strayPercent = regexp.MustCompile(`%(?:[0-9A-Fa-f]{2})?`)

// textURI decodes a data URI of a text file, and returns how to encode it
// again. Without a type, it is text.
func textURI(uri string) (text string, encode func(string) string, ok bool) {
	head, data, found := strings.Cut(uri, ",")
	params, isData := strings.CutPrefix(strings.ToLower(head), "data:")
	kind, rest, _ := strings.Cut(params, ";")
	if !found || !isData || strings.TrimSpace(kind) != "" && !textual(kind) {
		return "", nil, false
	}
	for param := range strings.SplitSeq(rest, ";") {
		if strings.TrimSpace(param) == "base64" {
			b, err := decode64(data)
			return string(b), func(s string) string { return head + "," + encode64(s) }, err == nil
		}
	}
	text = strayPercent.ReplaceAllStringFunc(data, func(s string) string {
		if len(s) == 3 {
			return s
		}
		return "%25" + s[1:]
	})
	if text, err := url.PathUnescape(text); err == nil {
		return text, func(s string) string { return head + "," + url.PathEscape(s) }, true
	}
	return data, func(s string) string { return head + "," + url.PathEscape(s) }, true
}

// redact learns every string first, so a value found in one place is
// replaced in all of them. roots are the JSON values that hold the slots.
func (w *walker) redact(ctx context.Context, roots ...*node) error {
	s := w.s
	for _, sl := range w.slots {
		if sl.encode != nil {
			if err := s.learnAny(ctx, sl.text); err != nil {
				return err
			}
			continue
		}
		if err := s.learnNode(ctx, sl.n); err != nil {
			return err
		}
	}
	for _, n := range roots {
		s.dropStale(n)
	}
	w.replace(roots)
	return nil
}

// replace puts placeholders in all texts.
func (w *walker) replace(roots []*node) {
	s := w.s
	changed := map[signedText]bool{}
	for _, sl := range w.slots {
		switch {
		case sl.n.kind == 0:
			if out := s.replace(sl.n.raw); out != sl.n.raw {
				*sl.n = *stringNode(out)
			}
		case sl.signature != "":
			out, ok := s.replayed(signedText{sl.signature, sl.n.str})
			sl.n.setStr(out)
			if !ok {
				changed[signedText{sl.signature, out}] = true
			}
		case sl.encode != nil:
			if out := s.replaceAny(sl.text, false); out != sl.text {
				sl.n.setStr(sl.encode(out))
			}
		case sl.doc != nil:
			out, off := s.replaceIn(sl.n.str, true, false)
			sl.n.setStr(out)
			*sl.doc = off
		default:
			sl.n.setStr(s.replaceAny(sl.n.str, sl.answer))
		}
	}
	if len(changed) > 0 {
		// Another request of this session has found a value since dropStale.
		for _, n := range roots {
			dropRoot(n, func(t signedText) bool { return changed[t] })
		}
	}
}

// replayed returns what the model wrote for a restored text it signed, and
// whether that can be sent as it was signed.
func (s *Session) replayed(t signedText) (string, bool) {
	s.mu.Lock()
	raw, ok := s.replay[t]
	s.mu.Unlock()
	if ok {
		t.text = raw
	}
	out := s.replaceAny(t.text, true)
	return out, out == t.text
}

// learnNode learns a string, or a number such as {"phone": 4155550123}, for
// which node.str is the key.
func (s *Session) learnNode(ctx context.Context, n *node) error {
	if n.kind == 0 {
		return s.learn(ctx, spaced(n.str)+": "+n.raw)
	}
	return s.learnLabelled(ctx, n.label, n.str, 0)
}

// learnLabelled learns the string at a key, which may be the label of its
// value: {"password": "..."}.
func (s *Session) learnLabelled(ctx context.Context, label, text string, depth int) error {
	if label != "" && len(text) <= 128 && embedded(text) == nil {
		return s.learn(ctx, spaced(label)+": "+text)
	}
	return s.learnDeep(ctx, text, depth)
}

// embedded parses text that is JSON itself, such as most tool results and
// all tool arguments: its values may be escaped.
func embedded(text string) *node {
	t := strings.TrimLeft(text, " \t\r\n")
	if t == "" || t[0] != '{' && t[0] != '[' {
		return nil
	}
	n, err := parseJSON(text)
	if err != nil {
		return nil
	}
	return n
}

// maxDepth bounds JSON in strings of JSON in strings.
const maxDepth = 5

// leaves calls f for each string, key and number under n, in the order of
// the source. A string's label, and a number's str, are its key.
func leaves(n *node, key string, f func(*node) error) error {
	switch n.kind {
	case '{':
		for i, k := range n.keys {
			if err := f(k); err != nil {
				return err
			}
			if err := leaves(n.vals[i], k.str, f); err != nil {
				return err
			}
		}
	case '[':
		for _, v := range n.vals {
			// The items of {"phones": [...]} go by the array's key.
			if err := leaves(v, key, f); err != nil {
				return err
			}
		}
	case '"':
		n.label = key
		return f(n)
	default:
		if len(n.raw) >= minNumber {
			n.str = key
			return f(n)
		}
	}
	return nil
}

// spaced writes a key such as accountNumber as words.
func spaced(key string) string {
	var b strings.Builder
	for i := range len(key) {
		if i > 0 && key[i] >= 'A' && key[i] <= 'Z' && key[i-1] >= 'a' && key[i-1] <= 'z' {
			b.WriteByte(' ')
		}
		b.WriteByte(key[i])
	}
	return b.String()
}

func (s *Session) learnAny(ctx context.Context, text string) error { return s.learnDeep(ctx, text, 0) }

func (s *Session) learnDeep(ctx context.Context, text string, depth int) error {
	n := embedded(text)
	if n == nil || depth >= maxDepth {
		return s.learn(ctx, text)
	}
	return leaves(n, "", func(v *node) error {
		if v.kind == 0 {
			return s.learn(ctx, spaced(v.str)+": "+v.raw)
		}
		return s.learnLabelled(ctx, v.label, v.str, depth+1)
	})
}

// replaceAny is replace, for text that may be JSON. The text around the
// replaced values stays byte for byte the same.
func (s *Session) replaceAny(text string, answer bool) string { return s.replaceDeep(text, answer, 0) }

func (s *Session) replaceDeep(text string, answer bool, depth int) string {
	n := embedded(text)
	if n == nil || depth >= maxDepth {
		out, _ := s.replaceIn(text, false, answer)
		return out
	}
	var b strings.Builder
	last := 0
	_ = leaves(n, "", func(v *node) error {
		out := v.raw
		if v.kind == 0 {
			if r, _ := s.replaceIn(v.raw, false, answer); r != v.raw {
				out = `"` + r + `"`
			}
		} else if r := s.replaceDeep(v.str, answer, depth+1); r != v.str {
			out = `"` + escapeJSON(r) + `"`
		}
		if out != v.raw {
			b.WriteString(text[last:v.at])
			b.WriteString(out)
			last = v.at + len(v.raw)
		}
		return nil
	})
	b.WriteString(text[last:])
	return b.String()
}

// schema lists a JSON Schema's texts: not its property names.
func (w *walker) schema(n *node) {
	for i, k := range n.keys {
		v := n.vals[i]
		switch k.str {
		case "description", "title", "$comment", "pattern", "default", "const", "enum", "examples":
			w.free(v, "")
		default:
			for _, sub := range subschemas(k.str, v) {
				w.schema(sub)
			}
		}
	}
}

func subschemas(key string, v *node) []*node {
	switch key {
	case "properties", "patternProperties", "$defs", "definitions", "dependentSchemas", "anyOf", "oneOf", "allOf", "prefixItems":
		return v.vals
	case "items", "additionalProperties", "additionalItems", "unevaluatedItems", "unevaluatedProperties", "not", "if", "then", "else", "contains", "propertyNames":
		if v.kind == '[' {
			return v.vals
		}
		return []*node{v}
	}
	return nil
}

// relaxSchema drops the limits a placeholder can't meet, such as the format
// "email". A provider that enforces the schema would make the model write an
// invented address instead. The host checks the restored value.
func relaxSchema(n *node) {
	if n.kind != '{' {
		return
	}
	switch n.text("format") {
	case "email", "idn-email", "ipv4", "ipv6", "phone":
		n.remove("format")
	}
	if p := n.text("pattern"); p != "" && rejectsPlaceholder(p) {
		n.remove("pattern")
	}
	if v := n.get("maxLength"); v != nil && v.kind == 0 {
		if m, err := strconv.Atoi(v.raw); err != nil || m < 32 {
			n.remove("maxLength")
		}
	}
	for i, k := range n.keys {
		for _, sub := range subschemas(k.str, n.vals[i]) {
			relaxSchema(sub)
		}
	}
}

func rejectsPlaceholder(pattern string) bool {
	re, err := regexp.Compile(pattern)
	if err != nil {
		return strings.Contains(pattern, "@")
	}
	if re.MatchString("Email_482193") {
		return false
	}
	for _, sample := range []string{"ana.ruiz@mail.test", "+14155550123", "415-555-0123", "(415) 555-0123", "4155550123",
		"123-45-6789", "123456789", "4111111111111111", "9.9.9.9", "Ana", "Ana Ruiz"} {
		if re.MatchString(sample) {
			return true
		}
	}
	return false
}

// exchange is one request and its answer.
type exchange struct {
	s *Session
	// jsonText means the answer's text is JSON, by a structured output.
	jsonText bool
	docs     []*offsets
	// tools are the tool names by the ID their events refer to.
	tools map[string]string
	// begun has the calls of a chat stream whose arguments have begun.
	begun map[string]bool
	// joined has their names with every piece that came.
	joined map[string]string
	open   []*channel
	// texts are all channels, to map positions in finished text.
	texts map[string]*channel
	// replies are the streamed replies: one, or one for each choice.
	replies map[string]*replyText
	// items are the places of a Responses reply's items by their IDs, and
	// lastItem is the highest one.
	items    map[string]int
	lastItem int
	// owners are the IDs that text events, and events about whole items, give
	// for the item at each place.
	owners map[owner]string
	// restarts counts, for reasoning without an index, the texts at its place.
	restarts map[string]int
	// signatures has the signature of each block of a stream.
	signatures map[string]string
	// repeated has the texts of an event that the stream has sent already.
	repeated map[*node]*channel
	ctx      context.Context
}

func (s *Session) exchange(ctx context.Context) *exchange {
	return &exchange{s: s, tools: map[string]string{}, begun: map[string]bool{}, joined: map[string]string{}, texts: map[string]*channel{}, signatures: map[string]string{}, replies: map[string]*replyText{}, items: map[string]int{}, lastItem: -1, owners: map[owner]string{}, restarts: map[string]int{}, ctx: ctx}
}

func (x *exchange) restorer(m mode, a ToolAction) *restorer {
	r := x.s.restorer(m, a)
	r.ctx = x.ctx
	return r
}

func (x *exchange) textMode() mode {
	if x.jsonText {
		return modeJSON
	}
	return modeText
}

// toolName is the tool that n, an item or an event about one, calls.
func (x *exchange) toolName(n *node) string {
	if name := n.text("name"); name != "" {
		return name
	}
	return x.tools[n.text("item_id")]
}

// action is what a tool's arguments get. A tool whose name isn't known yet
// gets nothing the host might refuse.
func (s *Session) action(tool string) ToolAction {
	if s.cfg.Tool == nil {
		return RestoreArgs
	}
	if tool == "" {
		return RefuseArgs
	}
	return s.cfg.Tool(tool)
}

// whole restores a complete string.
func (s *Session) whole(text string, m mode, a ToolAction) (string, position) {
	return s.restorer(m, a).whole(text)
}

// whole is Session.whole for a text of this answer. Texts of one reply share
// a scan: a client may join them.
func (x *exchange) whole(text string, m mode, a ToolAction, scan *addressScan) (string, position) {
	r := x.restorer(m, a)
	if scan != nil {
		r.image = scan
	}
	return r.whole(text)
}

// position maps a position in a text, which ends a range or not, to where it is
// in the text a user sees.
type position func(pos int, end bool) int

func (r *restorer) whole(text string) (string, position) {
	out := r.push(text)
	out += r.flush()
	if out != text {
		return out, r.position
	}
	return out, nil
}

// remember keeps what the model wrote for a text it signs.
func (s *Session) remember(restored signedText, raw string) {
	if restored.text == raw || restored.signature == "" {
		return
	}
	s.mu.Lock()
	s.replay[restored] = raw
	s.mu.Unlock()
}

// restore puts values back in an answer's complete strings. skip holds
// strings that a stream's channels restore, and scan is where the reply's text
// stands.
func (x *exchange) restore(n *node, key string, parent *node, skip map[*node]bool, scan *addressScan) {
	switch n.kind {
	case '{':
		if typ := n.text("type"); (key == "content" && isItem(parent) || key == "part" && !reasoning(typ)) && !knownPart(typ) {
			// A client may show it with the reply's texts.
			scan = &addressScan{}
			scan.unclear()
		} else if key == "choices" || strings.Contains(typ, "reasoning") || reasoning(typ) {
			// Another reply, or no part of it.
			scan = &addressScan{}
		}
		x.mapCitation(n)
		signed := n.text("signature") != ""
		refused := false
		for i, k := range n.keys {
			v := n.vals[i]
			if refused && k.str == "content" && (v.kind != 0 && (v.kind != '"' || v.str != "")) {
				// A client shows the content first.
				scan.unclear()
			}
			refused = refused || k.str == "refusal" && v.kind != 0 && (v.kind != '"' || v.str != "")
		}
		var off position
		var annotated *node
		for i, k := range n.keys {
			v := n.vals[i]
			switch c := x.repeated[v]; {
			case skip[v]:
			case c != nil:
				off = c.position
				v.setStr(c.out.String())
			case v.kind == '{' && k.str == "input" && n.get("name") != nil:
				x.restoreArgs(v, x.s.action(n.text("name")))
			case k.str == "error":
				// More likely to be logged than shown: placeholders stay.
			case v.kind == '"' && k.str == "input" && (x.toolName(n) != "" || strings.Contains(n.text("type"), "tool_call")):
				out, _ := x.whole(v.str, modeValue, x.s.action(x.toolName(n)), nil)
				v.setStr(out)
			case v.kind == '"' && k.str == "arguments":
				out, _ := x.whole(v.str, modeArgs, x.s.action(x.toolName(n)), nil)
				v.setStr(out)
			case signed && v.kind == '"' && (k.str == "text" || k.str == "thinking" || k.str == "summary"):
				m, in := modeText, (*addressScan)(nil)
				if typ := n.text("type"); k.str == "text" && typ != "thinking" {
					in = scan
					if typ == "text" || typ == "output_text" {
						m = x.textMode()
					}
				}
				out, _ := x.whole(v.str, m, RestoreArgs, in)
				x.s.remember(signedText{n.text("signature"), out}, v.str)
				v.setStr(out)
			case v.kind == '"' && (k.str == "text" || k.str == "content" || k.str == "refusal"):
				var out string
				if typ := n.text("type"); k.str == "refusal" || strings.Contains(typ, "reasoning") || strings.Contains(typ, "summary") {
					out, _ = x.whole(v.str, modeText, RestoreArgs, scan)
				} else {
					out, off = x.whole(v.str, x.textMode(), RestoreArgs, scan)
				}
				v.setStr(out)
			case k.str == "annotations" && v.kind == '[':
				annotated = v
				x.restore(v, k.str, n, skip, scan)
			default:
				x.restore(v, k.str, n, skip, scan)
			}
		}
		if annotated != nil {
			mapAnnotations(annotated, off)
		}
	case '[':
		for _, v := range n.vals {
			x.restore(v, key, parent, skip, scan)
		}
	case '"':
		if !fixedAt(key, parent) && !media[key] && key != "data" {
			if !scan.over {
				scan = nil
			}
			out, _ := x.whole(n.str, modeText, RestoreArgs, scan)
			n.setStr(out)
		}
	}
}

// isItem reports a message item of the Responses API. A reply of the Messages
// API has the same type, and parts of many kinds.
func isItem(n *node) bool {
	return n.text("type") == "message" && n.get("model") == nil && n.get("stop_reason") == nil && n.get("usage") == nil
}

func reasoning(typ string) bool {
	return typ == "reasoning_text" || typ == "summary_text"
}

// knownPart reports a type of the parts of a reply that exchange.repeats
// handles.
func knownPart(typ string) bool { return typ == "output_text" || typ == "text" || typ == "refusal" }

// restoreArgs restores tool arguments that are a JSON object.
func (x *exchange) restoreArgs(n *node, a ToolAction) {
	for i, k := range n.keys {
		out, _ := x.whole(k.str, modeValue, a, nil)
		k.setStr(out)
		x.restoreArgs(n.vals[i], a)
	}
	if n.kind == '[' {
		for _, v := range n.vals {
			x.restoreArgs(v, a)
		}
	}
	if n.kind == '"' {
		out, _ := x.whole(n.str, modeValue, a, nil)
		n.setStr(out)
	}
}

func number0(n *node, key string) (int, bool) {
	v := n.get(key)
	if v == nil || v.kind != 0 {
		return 0, false
	}
	i, err := strconv.Atoi(v.raw)
	return i, err == nil
}

func mapRange(n *node, start, end string, off position) {
	if s, ok := number0(n, start); ok {
		n.put(start, &node{raw: strconv.Itoa(off(s, false))})
	}
	if e, ok := number0(n, end); ok {
		n.put(end, &node{raw: strconv.Itoa(off(e, true))})
	}
}

// mapCitation moves a citation's range from the document the model read to
// the host's document.
func (x *exchange) mapCitation(n *node) {
	if n.text("type") != "char_location" {
		return
	}
	if d, ok := number0(n, "document_index"); ok && d >= 0 && d < len(x.docs) && x.docs[d] != nil {
		mapRange(n, "start_char_index", "end_char_index", x.docs[d].at)
	}
}

// mapAnnotations moves annotations' ranges from the model's text to the
// restored text.
func mapAnnotations(list *node, off position) {
	if off == nil {
		return
	}
	for _, a := range list.vals {
		mapAnnotation(a, off)
	}
}

func mapAnnotation(a *node, off position) {
	mapRange(a, "start_index", "end_index", off)
	if c := a.get("url_citation"); c != nil {
		mapRange(c, "start_index", "end_index", off)
	}
}
