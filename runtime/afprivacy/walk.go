package afprivacy

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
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
	// signed means that it is in a block whose signature covers its text.
	signed bool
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
		if signed(n) {
			w.from(start, func(sl *slot) { sl.signed = true })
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
			if err := s.learnDeep(ctx, sl.text, 0, false); err != nil {
				return err
			}
			continue
		}
		if err := s.learnNode(ctx, sl.n, sl.answer); err != nil {
			return err
		}
	}
	for _, n := range roots {
		s.dropStale(n)
	}
	for _, sl := range w.slots {
		switch {
		case sl.signed:
			// It holds no value, or dropStale has removed it. Another request
			// of this session may have found one since: then this one goes out
			// as the model wrote it, which the provider has seen.
		case sl.n.kind == 0:
			if out := s.replace(sl.n.raw); out != sl.n.raw {
				*sl.n = *stringNode(out)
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
	return nil
}

// learnNode learns a string, or a number such as {"phone": 4155550123}, for
// which node.str is the key.
func (s *Session) learnNode(ctx context.Context, n *node, answer bool) error {
	if n.kind == 0 {
		return s.learn(ctx, spaced(n.str)+": "+n.raw, answer)
	}
	return s.learnLabelled(ctx, n.label, n.str, 0, answer)
}

// learnLabelled learns the string at a key, which may be the label of its
// value: {"password": "..."}.
func (s *Session) learnLabelled(ctx context.Context, label, text string, depth int, answer bool) error {
	if label != "" && len(text) <= 128 && embedded(text) == nil {
		if err := s.learn(ctx, spaced(label)+": "+text, answer); err != nil {
			return err
		}
		if n := quoted(text); n != nil && depth < maxDepth {
			return s.learnLabelled(ctx, label, n.str, depth+1, answer)
		}
		return nil
	}
	return s.learnDeep(ctx, text, depth, answer)
}

// quoted parses text that is a JSON string with escapes. It may as well be
// something else in quotes, such as "C:\temp", so it is searched both ways: as it
// is written, and as what it stands for.
func quoted(text string) *node {
	t := strings.Trim(text, " \t\r\n")
	if len(t) < 2 || t[0] != '"' || strings.IndexByte(t, '\\') < 0 {
		return nil
	}
	n, err := parseJSON(text)
	if err != nil {
		return nil
	}
	return n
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

func (s *Session) learnDeep(ctx context.Context, text string, depth int, answer bool) error {
	n := embedded(text)
	if n == nil || depth >= maxDepth {
		if err := s.learn(ctx, text, answer); err != nil {
			return err
		}
		if q := quoted(text); q != nil && depth < maxDepth {
			return s.learnDeep(ctx, q.str, depth+1, answer)
		}
		return nil
	}
	return leaves(n, "", func(v *node) error {
		if v.kind == 0 {
			return s.learn(ctx, spaced(v.str)+": "+v.raw, answer)
		}
		return s.learnLabelled(ctx, v.label, v.str, depth+1, answer)
	})
}

// replaceAny is replace, for text that may be JSON. The text around the
// replaced values stays byte for byte the same.
func (s *Session) replaceAny(text string, answer bool) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out, _ := s.write(text, s.find(text, answer, 0), false)
	return out
}

// find is matches, for text that may be JSON. What it finds in a string of JSON is
// given as places in text itself, so all of it is written once, at the end. The
// caller holds mu.
func (s *Session) find(text string, answer bool, depth int) []match {
	// A field that is a value as a whole, whatever it looks like: a tool may have
	// got it.
	if known := s.known(text); known != nil && !(answer && s.placeholderAt(text, 0) == len(text)) {
		return []match{{end: len(text), token: known.token}}
	}
	if depth >= maxDepth {
		return s.matches(text, answer)
	}
	n := embedded(text)
	if n == nil {
		if q := quoted(text); q != nil {
			return s.inString(q, true, answer, depth)
		}
		return s.matches(text, answer)
	}
	var out []match
	_ = leaves(n, "", func(v *node) error {
		if v.kind != 0 {
			out = append(out, s.inString(v, false, answer, depth)...)
		} else if found := s.matches(v.raw, answer); len(found) > 0 {
			// A number becomes a string.
			r, _ := s.write(v.raw, found, false)
			s.stats.Replaced -= len(found)
			out = append(out, match{v.at, v.at + len(v.raw), `"` + r + `"`, len(found) - 1})
		}
		return nil
	})
	return out
}

// inString finds the values in n, a JSON string, by what it stands for. With
// written, it may as well be something else in quotes, such as "C:\temp", so values
// are also found in it as it is written. The places are in the text that n is
// from, and never a part of an escape, so that n stays a JSON string. The caller
// holds mu.
func (s *Session) inString(n *node, written, answer bool, depth int) []match {
	found := s.find(n.str, answer, depth+1)
	inner := n.raw[1 : len(n.raw)-1]
	u := units{text: inner, escaped: n.str != inner}
	u.next()
	for i, m := range found {
		for u.strEnd <= m.start {
			u.next()
		}
		start := u.at
		for u.strEnd < m.end {
			u.next()
		}
		found[i] = match{start, u.end, escapeJSON(m.token), m.more}
	}
	if written {
		u = units{text: inner}
		u.next()
		for _, m := range s.matches(n.raw, answer) {
			// Without the quotes around it.
			first, end := m.start-1, m.end-1
			if end <= 0 || first >= len(inner) {
				continue
			}
			for u.end <= first {
				u.next()
			}
			start := u.at
			for u.end < min(end, len(inner)) {
				u.next()
			}
			whole := match{start: start, end: u.end, token: m.token}
			if u.end > end && strings.HasSuffix(inner[:u.end], `\"`) {
				// The value ended in the escape of the quote after it, which is still
				// needed there, as are the backslashes before that.
				whole.end = u.at
				for whole.end-2 > start && inner[whole.end-2:whole.end] == `\\` {
					whole.end -= 2
				}
			}
			if whole.start != first || whole.end != end {
				whole.token = ""
			} else {
				whole.token = s.follow(inner[start:u.end], m.token, unescape(inner[u.end:], maxPart))
			}
			if whole.end > whole.start {
				found = append(found, whole)
			}
		}
	}
	found = s.merge(inner, found)
	for i := range found {
		found[i].start += n.at + 1
		found[i].end += n.at + 1
	}
	return found
}

// merge sorts found, places in the inside of a JSON string, and makes one of those that overlap. The
// caller holds mu.
func (s *Session) merge(text string, found []match) []match {
	// The longest first, and of two equal ones the one that came first.
	slices.SortStableFunc(found, func(a, b match) int { return cmp.Or(a.start-b.start, b.end-a.end) })
	out := found[:0]
	for _, m := range found {
		if len(out) == 0 || m.start >= out[len(out)-1].end {
			out = append(out, m)
		} else if last := &out[len(out)-1]; m.end > last.end {
			last.end, last.token, last.more = m.end, "", 0
		}
	}
	for i, m := range out {
		if m.token != "" {
			continue
		}
		// Its value is what the text stands for, as those of others are.
		value := unescape(text[m.start:m.end], m.end-m.start)
		out[i].token = s.follow(value, s.join(value), unescape(text[m.end:], maxPart))
	}
	return out
}

// units goes through the inside of a JSON string by characters and escapes.
type units struct {
	text string
	// at and end are where the unit is in text, and strEnd is where it ends in what
	// the string stands for.
	at, end, strEnd int
	// escaped is set if there is an escape in text. Only then bytes that are no
	// UTF-8 were replaced.
	escaped bool
}

func (u *units) next() {
	u.at = u.end
	if u.at >= len(u.text) {
		return
	}
	r, size := utf8.DecodeRuneInString(u.text[u.at:])
	length := size
	if u.escaped && r == utf8.RuneError {
		length = len("\uFFFD")
	}
	if r == '\\' {
		size, length = 2, 1
		if r, ok := hexEscape(u.text[u.at:]); ok {
			size = 6
			if utf16.IsSurrogate(r) {
				// Two escapes may be one character.
				low, _ := hexEscape(u.text[u.at+6:])
				if r = utf16.DecodeRune(r, low); r != utf8.RuneError {
					size = 12
				}
			}
			length = utf8.RuneLen(r)
		}
	}
	u.end += size
	u.strEnd += length
}

// maxPart is more than the characters of any form's name.
const maxPart = 24

// unescape returns what the first characters of text, which is from the inside of a
// JSON string, stand for: at most limit.
func unescape(text string, limit int) string {
	u := units{text: text}
	for range limit {
		if u.next(); u.end == len(text) {
			break
		}
	}
	out := text[:u.end]
	if strings.IndexByte(out, '\\') >= 0 {
		_ = json.Unmarshal([]byte(`"`+out+`"`), &out)
	}
	return out
}

// hexEscape returns the code of an escape such as \u0061 at the start of text.
func hexEscape(text string) (rune, bool) {
	if len(text) < 6 || text[:2] != `\u` {
		return 0, false
	}
	r, err := strconv.ParseUint(text[2:6], 16, 16)
	return rune(r), err == nil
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
	s    *Session
	docs []*offsets
	// tools are the tool names by the ID their events refer to.
	tools map[string]string
	// begun has the calls of a chat stream whose arguments have begun.
	begun map[string]bool
	// provider has the calls of a chat stream that the provider runs itself.
	provider map[string]bool
	// open are the arguments that a stream is sending, and calls all of them.
	open  []*channel
	calls map[string]*channel
	ctx   context.Context
}

func (s *Session) exchange(ctx context.Context) *exchange {
	return &exchange{s: s, tools: map[string]string{}, begun: map[string]bool{}, provider: map[string]bool{}, calls: map[string]*channel{}, ctx: ctx}
}

// toolName is the tool that n, an item or an event about one, calls. It is ""
// when n says another name than its call had before.
func (x *exchange) toolName(n *node) string {
	name, was := n.text("name"), ""
	if strings.HasPrefix(n.text("type"), "response.") {
		if was = x.tools[callScope(n)]; was == "" {
			return ""
		}
	} else if id := n.text("id"); id != "" {
		was = x.tools[id]
	} else if n.text("type") != "" {
		// Without an ID, it could be any call of the stream.
		for _, tool := range x.tools {
			if tool != name {
				return ""
			}
		}
	}
	if name != "" && was != "" && name != was {
		return ""
	}
	return cmp.Or(name, was)
}

// action is what a tool's arguments get. A tool whose name isn't known yet
// gets nothing the host might refuse.
func (s *Session) action(tool string) ToolAction {
	if s.cfg.Tool == nil {
		return MaskArgs
	}
	if tool == "" {
		return RefuseArgs
	}
	return s.cfg.Tool(tool)
}

// hostCall reports a call that the host runs, by the type of the block or the
// event about it. One that the provider runs, such as a web search, has
// already run with the placeholders, and is a part of the answer.
func hostCall(typ string) bool {
	switch typ {
	case "", "function", "tool_use", "function_call", "custom", "custom_tool_call":
		return true
	}
	return strings.HasPrefix(typ, "response.function_call_arguments.") || strings.HasPrefix(typ, "response.custom_tool_call_input.")
}

// inside are the keys that lead from an answer, or an event of one, to its calls.
// The pieces of a stream, in "delta", are not among them: see pieces.
var inside = map[string]bool{"choices": true, "message": true, "content": true, "content_block": true,
	"response": true, "output": true, "item": true, "tool_calls": true, "function_call": true, "function": true, "custom": true}

// restore puts values in the arguments of an answer's tool calls, and nowhere
// else. skip holds strings that a stream's channels restore.
func (x *exchange) restore(n *node, skip map[*node]bool) {
	x.mapCitations(n)
	x.restoreCalls(n, "", skip)
}

// restoreCalls is restore for n, which is at key.
func (x *exchange) restoreCalls(n *node, key string, skip map[*node]bool) {
	if n.kind == '[' {
		for _, v := range n.vals {
			x.restoreCalls(v, key, skip)
		}
		return
	}
	if n.kind != '{' {
		return
	}
	typ := n.text("type")
	call := typ != "" && hostCall(typ)
	switch key {
	case "function", "custom", "function_call":
		// In Chat Completions, which has the type around it.
		call = typ == ""
	case "tool_calls":
		if !hostCall(typ) {
			return
		}
		call = false
	}
	if !call {
		if typ != "" && key != "tool_calls" && typ != "message" && !strings.HasPrefix(typ, "message_") &&
			!strings.HasPrefix(typ, "content_block_") && !strings.HasPrefix(typ, "response.") {
			// Anything else, such as a search that the provider ran.
			return
		}
		for i, k := range n.keys {
			if inside[k.str] {
				x.restoreCalls(n.vals[i], k.str, skip)
			}
		}
		return
	}
	for i, k := range n.keys {
		v := n.vals[i]
		switch {
		case skip[v]:
		case k.str == "input" && v.kind == '{':
			x.restoreArgs(v, x.s.action(x.toolName(n)))
		case v.kind == '"' && (k.str == "arguments" || k.str == "input"):
			m := modeArgs
			if k.str == "input" {
				// Any text, not JSON.
				m = modeValue
			}
			v.setStr(x.s.restorer(x.ctx, m, x.s.action(x.toolName(n))).whole(v.str))
		}
	}
}

// mapCitations maps the citations under n, outside of tool arguments.
func (x *exchange) mapCitations(n *node) {
	x.mapCitation(n)
	for i, v := range n.vals {
		if n.kind == '{' && (n.keys[i].str == "input" || n.keys[i].str == "arguments") {
			continue
		}
		x.mapCitations(v)
	}
}

// restoreArgs restores tool arguments that are a JSON object.
func (x *exchange) restoreArgs(n *node, a ToolAction) {
	set := func(n *node) {
		if n.kind == '"' {
			n.setStr(x.s.restorer(x.ctx, modeValue, a).whole(n.str))
		}
	}
	for _, k := range n.keys {
		// A key gets no value, only a description.
		if a == MaskArgs {
			set(k)
		}
	}
	for _, v := range n.vals {
		x.restoreArgs(v, a)
	}
	set(n)
}

func number0(n *node, key string) (int, bool) {
	v := n.get(key)
	if v == nil || v.kind != 0 {
		return 0, false
	}
	i, err := strconv.Atoi(v.raw)
	return i, err == nil
}

// mapCitation moves a citation's range from the document the model read to
// the host's document.
func (x *exchange) mapCitation(n *node) {
	if n.text("type") != "char_location" {
		return
	}
	d, ok := number0(n, "document_index")
	if !ok || d < 0 || d >= len(x.docs) || x.docs[d] == nil {
		return
	}
	for key, end := range map[string]bool{"start_char_index": false, "end_char_index": true} {
		if at, ok := number0(n, key); ok {
			n.put(key, &node{raw: strconv.Itoa(x.docs[d].at(at, end))})
		}
	}
}
