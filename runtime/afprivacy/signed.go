package afprivacy

import (
	"slices"
	"strings"
)

// dropStale removes signed reasoning that would have to change to hide a
// value: the provider would refuse the whole request over its signature.
func (s *Session) dropStale(n *node) {
	list := &node{kind: '[', vals: []*node{n}}
	if !s.dropSigned(list) {
		return
	}
	if len(list.vals) == 0 {
		*n = node{raw: "null"}
	} else if list.vals[0] != n {
		*n = *list.vals[0]
	}
}

// dropSigned removes the signed blocks under n that hold a value, and reports
// whether there were any.
func (s *Session) dropSigned(n *node) bool {
	changed := false
	for i := 0; i < len(n.vals); i++ {
		v := n.vals[i]
		if signed(v) && s.stale(v) {
			changed = true
			switch {
			case n.kind == '{':
				n.keys = slices.Delete(n.keys, i, i+1)
				n.vals = slices.Delete(n.vals, i, i+1)
				i--
				continue
			case len(n.vals) > 1:
				n.vals = slices.Delete(n.vals, i, i+1)
				i--
				continue
			case strings.HasSuffix(v.text("type"), "thinking"):
				// A message can't be empty.
				text := &node{kind: '{'}
				text.put("type", stringNode("text"))
				text.put("text", stringNode("(reasoning left out)"))
				n.vals[i] = text
				continue
			}
			n.vals = nil
			break
		}
		// A tool's arguments are the user's data.
		if n.kind == '{' && n.keys[i].str == "input" && v.kind == '{' {
			continue
		}
		changed = s.dropSigned(v) || changed
	}
	return changed
}

// signed reports reasoning whose signature covers its text.
func signed(n *node) bool {
	typ := n.text("type")
	return n.text("signature") != "" && (strings.HasSuffix(typ, "thinking") || strings.HasPrefix(typ, "reasoning"))
}

// stale reports whether a text under a signed block holds a value.
func (s *Session) stale(n *node) bool {
	before := s.Stats().Replaced
	defer func() {
		// Nothing was sent.
		s.mu.Lock()
		s.stats.Replaced = before
		s.mu.Unlock()
	}()
	return s.holdsValue(n)
}

func (s *Session) holdsValue(n *node) bool {
	if n.kind == '"' && s.replaceAny(n.str, true) != n.str {
		return true
	}
	return slices.ContainsFunc(n.vals, s.holdsValue)
}
