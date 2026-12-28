package afprivacy

import (
	"encoding/json"
	"errors"
	"strings"
)

var errJSON = errors.New("afprivacy: invalid JSON")

// node is a JSON value that keeps the order and exact bytes of what isn't
// changed, so equal requests stay equal for a provider's prompt cache.
type node struct {
	kind byte // '{', '[', '"' or 0 for numbers, true, false and null
	raw  string
	at   int // where raw starts in the source
	str  string
	// label is the key of a string, when its walker sets it.
	label string
	set   bool // str was changed: write it instead of raw
	keys  []*node
	vals  []*node
}

func parseJSON(src string) (*node, error) {
	// Valid also bounds the nesting depth.
	if !json.Valid([]byte(src)) {
		return nil, errJSON
	}
	p := parser{src: src}
	return p.value(), nil
}

type parser struct {
	src string
	at  int
}

func (p *parser) space() {
	for p.at < len(p.src) && strings.IndexByte(" \t\r\n", p.src[p.at]) >= 0 {
		p.at++
	}
}

// value reads one value of JSON known to be valid.
func (p *parser) value() *node {
	p.space()
	switch p.src[p.at] {
	case '{':
		n := &node{kind: '{'}
		p.at++
		for {
			p.space()
			switch p.src[p.at] {
			case '}':
				p.at++
				return n
			case ',':
				p.at++
				p.space()
			}
			n.keys = append(n.keys, p.value())
			p.space()
			p.at++ // the colon
			n.vals = append(n.vals, p.value())
		}
	case '[':
		n := &node{kind: '['}
		p.at++
		for {
			p.space()
			switch p.src[p.at] {
			case ']':
				p.at++
				return n
			case ',':
				p.at++
			}
			n.vals = append(n.vals, p.value())
		}
	case '"':
		start, escaped := p.at, false
		for p.at++; p.src[p.at] != '"'; p.at++ {
			if p.src[p.at] == '\\' {
				escaped = true
				p.at++
			}
		}
		p.at++
		n := &node{kind: '"', raw: p.src[start:p.at], at: start}
		n.str = n.raw[1 : len(n.raw)-1]
		if escaped {
			_ = json.Unmarshal([]byte(n.raw), &n.str)
		}
		return n
	}
	start := p.at
	for p.at < len(p.src) && strings.IndexByte(",]} \t\r\n", p.src[p.at]) < 0 {
		p.at++
	}
	return &node{raw: p.src[start:p.at], at: start}
}

func (n *node) write(b *strings.Builder) {
	switch n.kind {
	case '{':
		b.WriteByte('{')
		for i, k := range n.keys {
			if i > 0 {
				b.WriteByte(',')
			}
			k.write(b)
			b.WriteByte(':')
			n.vals[i].write(b)
		}
		b.WriteByte('}')
	case '[':
		b.WriteByte('[')
		for i, v := range n.vals {
			if i > 0 {
				b.WriteByte(',')
			}
			v.write(b)
		}
		b.WriteByte(']')
	case '"':
		if n.set {
			b.WriteByte('"')
			b.WriteString(escapeJSON(n.str))
			b.WriteByte('"')
			return
		}
		b.WriteString(n.raw)
	default:
		b.WriteString(n.raw)
	}
}

func (n *node) String() string {
	var b strings.Builder
	n.write(&b)
	return b.String()
}

func (n *node) setStr(s string) {
	if s != n.str {
		n.str, n.set = s, true
	}
}

func (n *node) get(key string) *node {
	if n == nil || n.kind != '{' {
		return nil
	}
	// Of two equal keys, JSON parsers take the last.
	for i := len(n.keys) - 1; i >= 0; i-- {
		if n.keys[i].str == key {
			return n.vals[i]
		}
	}
	return nil
}

// text is the string at key, or "".
func (n *node) text(key string) string {
	if v := n.get(key); v != nil && v.kind == '"' {
		return v.str
	}
	return ""
}

func (n *node) remove(key string) {
	for i := len(n.keys) - 1; i >= 0; i-- {
		if n.keys[i].str == key {
			n.keys = append(n.keys[:i:i], n.keys[i+1:]...)
			n.vals = append(n.vals[:i:i], n.vals[i+1:]...)
		}
	}
}

func (n *node) put(key string, v *node) {
	for i := len(n.keys) - 1; i >= 0; i-- {
		if n.keys[i].str == key {
			n.vals[i] = v
			return
		}
	}
	n.keys = append(n.keys, stringNode(key))
	n.vals = append(n.vals, v)
}

func stringNode(s string) *node { return &node{kind: '"', str: s, set: true} }

func (n *node) clone() *node {
	if n == nil {
		return nil
	}
	c := *n
	c.keys = make([]*node, len(n.keys))
	for i, k := range n.keys {
		c.keys[i] = k.clone()
	}
	c.vals = make([]*node, len(n.vals))
	for i, v := range n.vals {
		c.vals[i] = v.clone()
	}
	return &c
}
