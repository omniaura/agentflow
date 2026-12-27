package afprivacy

import (
	"encoding/json"
	"slices"

	"github.com/omniaura/agentflow/runtime/afagent"
)

// Portable returns messages without the signed reasoning that only this
// session can send back. A provider's signature covers the text the model
// wrote, with its placeholders, so once the values are restored the block is
// valid only where its original is known. Save the result of Portable: the
// thread then works in another session, and without this package.
//
// Call it when a run is over, on what you save. Within the run, the messages
// as they are keep the model's reasoning.
func (s *Session) Portable(messages []afagent.Message) []afagent.Message {
	out := slices.Clone(messages)
	for i := range out {
		if out[i].Native == nil {
			continue
		}
		native := *out[i].Native
		data, err := s.PortableJSON(native.Data)
		if err != nil {
			continue
		}
		native.Data = data
		out[i].Native = &native
	}
	return out
}

// PortableJSON is Portable for a provider's own messages, as JSON.
func (s *Session) PortableJSON(data []byte) ([]byte, error) {
	n, err := parseJSON(string(data))
	if err != nil {
		return nil, err
	}
	changed := dropRoot(n, func(text string) bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		_, restored := s.replay[text]
		return restored
	})
	if !changed {
		return data, nil
	}
	return json.RawMessage(n.String()), nil
}

// unclear is in the place of what the model wrote if that isn't known.
const unclear = "\x00"

// dropStale removes signed reasoning that would have to change to hide a
// value: the provider would refuse the whole request over its signature.
func (s *Session) dropStale(n *node) {
	dropRoot(n, func(text string) bool {
		s.mu.Lock()
		if raw, ok := s.replay[text]; ok {
			if raw == unclear {
				s.mu.Unlock()
				return true
			}
			// What the model wrote can hold a value it was never sent.
			text = raw
		}
		s.mu.Unlock()
		return s.replaceAny(text, true) != text
	})
}

// dropRoot is dropSigned for a value that may be a signed block itself.
func dropRoot(n *node, drop func(text string) bool) bool {
	list := &node{kind: '[', vals: []*node{n}}
	if !dropSigned(list, drop) {
		return false
	}
	if len(list.vals) == 0 {
		*n = node{raw: "null"}
	} else if list.vals[0] != n {
		*n = *list.vals[0]
	}
	return true
}

// dropSigned removes the signed blocks whose text drop reports, and reports
// whether there were any.
func dropSigned(n *node, drop func(text string) bool) bool {
	changed := false
	for i := 0; i < len(n.vals); i++ {
		v := n.vals[i]
		if v.kind == '{' && v.text("signature") != "" && slices.ContainsFunc([]string{"thinking", "text", "summary"}, func(k string) bool {
			t := v.get(k)
			return t != nil && t.kind == '"' && drop(t.str)
		}) {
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
			case v.text("type") == "thinking":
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
		changed = dropSigned(v, drop) || changed
	}
	return changed
}
