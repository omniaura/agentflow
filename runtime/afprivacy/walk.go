package afprivacy

import (
	"context"
	"regexp"
	"strconv"
	"strings"
)

// fixed are the keys, outside tool arguments, whose strings a provider reads
// as identifiers, enums, addresses or signed data rather than as text.
var fixed = func() map[string]bool {
	m := map[string]bool{}
	for _, k := range strings.Fields(`type role id tool_use_id tool_call_id call_id item_id model name signature
		encrypted_content media_type mime_type format url image_url file_url file_uri file_id file_data
		prompt_cache_key previous_response_id status object detail service_tier effort ttl
		finish_reason stop_reason system_fingerprint provider`) {
		m[k] = true
	}
	return m
}()

var media = map[string]bool{"image_url": true, "file_url": true, "file_uri": true, "file_id": true, "file_data": true, "input_audio": true}

// slot is a string of a request to redact.
type slot struct {
	n *node
	// doc, when set, records how the string's positions changed.
	doc *offsets
	// answer means the model wrote it.
	answer bool
}

// collect lists the strings under n to redact. free is inside a tool's
// arguments, where every string and key is the user's data.
func (s *Session) collect(n *node, key string, free bool, slots *[]slot, docs *[]*offsets) {
	if n.kind == '{' && !free && n.text("role") == "assistant" {
		from := len(*slots)
		defer func() {
			for i := range (*slots)[from:] {
				(*slots)[from+i].answer = true
			}
		}()
	}
	switch n.kind {
	case '{':
		if !free && n.text("type") == "document" {
			*docs = append(*docs, nil)
			if src := n.get("source"); src != nil && src.text("type") == "text" {
				if d := src.get("data"); d != nil && d.kind == '"' {
					off := &offsets{}
					(*docs)[len(*docs)-1] = off
					*slots = append(*slots, slot{n: d, doc: off})
				}
			}
		}
		for i, k := range n.keys {
			v := n.vals[i]
			if free {
				*slots = append(*slots, slot{n: k})
			}
			switch {
			case !free && v.kind == '{' && (k.str == "input_schema" || k.str == "parameters" || k.str == "schema"):
				relaxSchema(v)
				collectSchema(v, slots)
			case !free && v.kind == '{' && k.str == "input":
				s.collect(v, "", true, slots, docs)
			case !free && media[k.str]:
				s.opaque()
			case !free && k.str == "data" && v.kind == '"':
				// Base64 media, or the plain text of a document.
				if n.text("type") != "text" {
					s.opaque()
				}
			case free && v.kind == 0 && len(v.raw) >= 7:
				*slots = append(*slots, slot{n: v})
				v.str = k.str
			default:
				if free {
					v.label = k.str
				}
				s.collect(v, k.str, free, slots, docs)
			}
		}
	case '[':
		for _, v := range n.vals {
			if free && v.kind == 0 && len(v.raw) >= 7 {
				v.str = key
				*slots = append(*slots, slot{n: v})
				continue
			}
			if free {
				v.label = key
			}
			s.collect(v, key, free, slots, docs)
		}
	case '"':
		if free || !fixed[key] {
			*slots = append(*slots, slot{n: n})
		}
	}
}

func (s *Session) opaque() {
	s.mu.Lock()
	s.stats.Opaque++
	s.mu.Unlock()
}

// redactSlots learns every string first, so a value found in one place is
// replaced in all of them. roots are the JSON values that hold the slots.
func (s *Session) redactSlots(ctx context.Context, slots []slot, roots ...*node) error {
	for _, sl := range slots {
		if err := s.learnNode(ctx, sl.n); err != nil {
			return err
		}
	}
	for _, n := range roots {
		s.dropStale(n)
	}
	for _, sl := range slots {
		switch {
		case sl.n.kind == 0:
			s.redactNumber(sl.n)
		case sl.doc != nil:
			out, off := s.replaceMapped(sl.n.str, true)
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
func (s *Session) learnNode(ctx context.Context, n *node) error {
	if n.kind == 0 {
		return s.learn(ctx, n.str+": "+n.raw)
	}
	if n.label != "" && len(n.str) <= 128 {
		return s.learn(ctx, spaced(n.label)+": "+n.str)
	}
	return s.learnAny(ctx, n.str)
}

func (s *Session) redactNumber(n *node) {
	if out := s.replace(n.raw); out != n.raw {
		*n = *stringNode(out)
	}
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

// leaves calls f for each string, key and long number under n.
func leaves(n *node, f func(*node) error) error {
	for i, k := range n.keys {
		if err := f(k); err != nil {
			return err
		}
		if v := n.vals[i]; v.kind == 0 {
			v.str = k.str
		} else {
			v.label = k.str
		}
	}
	for _, v := range n.vals {
		if n.kind == '[' {
			// The items of {"phones": [...]} go by the array's key.
			if v.kind == 0 {
				v.str = n.label
			} else {
				v.label = n.label
			}
		}
		switch {
		case v.kind == '"' || v.kind == 0 && len(v.raw) >= 7:
			if err := f(v); err != nil {
				return err
			}
		case v.kind != 0:
			if err := leaves(v, f); err != nil {
				return err
			}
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

func (s *Session) learnAny(ctx context.Context, text string) error {
	if n := embedded(text); n != nil {
		return leaves(n, func(v *node) error {
			if v.kind == 0 {
				return s.learn(ctx, v.str+": "+v.raw)
			}
			// A key may be the label of a value: {"password": "..."}.
			if v.label != "" && len(v.str) <= 128 {
				return s.learn(ctx, spaced(v.label)+": "+v.str)
			}
			return s.learn(ctx, v.str)
		})
	}
	return s.learn(ctx, text)
}

// replaceAny is replace, for text that may be JSON. The text around the
// replaced values stays byte for byte the same.
func (s *Session) replaceAny(text string, answer bool) string {
	s.mu.Lock()
	raw, ok := s.replay[text]
	s.mu.Unlock()
	if ok {
		return raw
	}
	n := embedded(text)
	if n == nil {
		out, _ := s.replaceIn(text, false, answer)
		return out
	}
	var b strings.Builder
	last := 0
	_ = leaves(n, func(v *node) error {
		old := v.raw
		out := old
		if v.kind == 0 {
			if r := s.replace(old); r != old {
				out = `"` + r + `"`
			}
		} else if r := s.replace(v.str); r != v.str {
			out = `"` + escapeJSON(r) + `"`
		}
		if out != old {
			b.WriteString(text[last:v.at])
			b.WriteString(out)
			last = v.at + len(old)
		}
		return nil
	})
	b.WriteString(text[last:])
	return b.String()
}

// collectSchema lists a JSON Schema's texts: not its property names.
func collectSchema(n *node, slots *[]slot) {
	for i, k := range n.keys {
		v := n.vals[i]
		switch k.str {
		case "description", "title", "default", "const", "enum", "examples":
			var all func(*node)
			all = func(v *node) {
				if v.kind == '"' {
					*slots = append(*slots, slot{n: v})
				}
				for _, c := range v.vals {
					all(c)
				}
			}
			all(v)
		default:
			for _, sub := range subschemas(k.str, v) {
				collectSchema(sub, slots)
			}
		}
	}
}

func subschemas(key string, v *node) []*node {
	switch key {
	case "properties", "patternProperties", "$defs", "definitions", "anyOf", "oneOf", "allOf", "prefixItems":
		return v.vals
	case "items", "additionalProperties", "not":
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
	open  []*channel
	// texts are all channels, to map positions in finished text.
	texts map[string]*channel
}

func (s *Session) exchange() *exchange {
	return &exchange{s: s, tools: map[string]string{}, texts: map[string]*channel{}}
}

func (x *exchange) textMode() mode {
	if x.jsonText {
		return modeJSON
	}
	return modeText
}

func (s *Session) action(tool string) ToolAction {
	if s.cfg.Tool == nil {
		return RestoreArgs
	}
	return s.cfg.Tool(tool)
}

// whole restores a complete string and remembers what the model wrote.
func (s *Session) whole(text string, m mode, a ToolAction) (string, offsets) {
	r := s.restorer(m, a)
	out := r.push(text)
	out += r.flush()
	if out != text {
		s.remember(out, text)
		return out, r.off
	}
	return out, nil
}

func (s *Session) remember(restored, raw string) {
	s.mu.Lock()
	s.replay[restored] = raw
	s.mu.Unlock()
}

// restore puts values back in an answer's complete strings. skip holds
// strings that a stream's channels restore.
func (x *exchange) restore(n *node, key string, parent *node, skip map[*node]bool) {
	switch n.kind {
	case '{':
		x.mapCitation(n)
		var off offsets
		var annotated *node
		for i, k := range n.keys {
			v := n.vals[i]
			switch {
			case skip[v]:
			case v.kind == '{' && k.str == "input" && n.get("name") != nil:
				x.restoreArgs(v, x.s.action(n.text("name")))
			case v.kind == '"' && k.str == "input" && n.get("name") != nil:
				out, _ := x.s.whole(v.str, modeValue, x.s.action(n.text("name")))
				v.setStr(out)
			case v.kind == '"' && k.str == "arguments":
				name := n.text("name")
				if name == "" {
					name = x.tools[n.text("item_id")]
				}
				out, _ := x.s.whole(v.str, modeArgs, x.s.action(name))
				v.setStr(out)
			case v.kind == '"' && (k.str == "text" || k.str == "content"):
				var out string
				out, off = x.s.whole(v.str, x.textMode(), RestoreArgs)
				v.setStr(out)
			case k.str == "annotations" && v.kind == '[':
				annotated = v
				x.restore(v, k.str, n, skip)
			default:
				x.restore(v, k.str, n, skip)
			}
		}
		if annotated != nil {
			mapAnnotations(annotated, off)
		}
	case '[':
		for _, v := range n.vals {
			x.restore(v, key, parent, skip)
		}
	case '"':
		if !fixed[key] && key != "data" {
			out, _ := x.s.whole(n.str, modeText, RestoreArgs)
			n.setStr(out)
		}
	}
}

// restoreArgs restores tool arguments that are a JSON object.
func (x *exchange) restoreArgs(n *node, a ToolAction) {
	for i, k := range n.keys {
		out, _ := x.s.whole(k.str, modeValue, a)
		k.setStr(out)
		x.restoreArgs(n.vals[i], a)
	}
	if n.kind == '[' {
		for _, v := range n.vals {
			x.restoreArgs(v, a)
		}
	}
	if n.kind == '"' {
		out, _ := x.s.whole(n.str, modeValue, a)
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

func mapRange(n *node, start, end string, off offsets) {
	if s, ok := number0(n, start); ok {
		n.put(start, &node{raw: strconv.Itoa(off.at(s, false))})
	}
	if e, ok := number0(n, end); ok {
		n.put(end, &node{raw: strconv.Itoa(off.at(e, true))})
	}
}

// mapCitation moves a citation's range from the document the model read to
// the host's document.
func (x *exchange) mapCitation(n *node) {
	if n.text("type") != "char_location" {
		return
	}
	if d, ok := number0(n, "document_index"); ok && d >= 0 && d < len(x.docs) && x.docs[d] != nil {
		mapRange(n, "start_char_index", "end_char_index", *x.docs[d])
	}
}

// mapAnnotations moves annotations' ranges from the model's text to the
// restored text.
func mapAnnotations(list *node, off offsets) {
	if off == nil {
		return
	}
	for _, a := range list.vals {
		mapAnnotation(a, off)
	}
}

func mapAnnotation(a *node, off offsets) {
	mapRange(a, "start_index", "end_index", off)
	if c := a.get("url_citation"); c != nil {
		mapRange(c, "start_index", "end_index", off)
	}
}
