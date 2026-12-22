package aftool

// Grants is a snapshot of provider-confirmed OAuth scopes for one account.
// Its zero value denies access. Never construct it from requested permissions.
type Grants struct{ tokens map[string]struct{} }

// NewGrants copies individual RFC 6749 scope tokens, ignoring malformed ones.
func NewGrants(scopes []string) Grants {
	tokens := make(map[string]struct{}, len(scopes))
next:
	for _, s := range scopes {
		if s == "" {
			continue
		}
		for i := 0; i < len(s); i++ {
			c := s[i]
			if c < 0x21 || c > 0x7e || c == '"' || c == 0x5c {
				continue next
			}
		}
		tokens[s] = struct{}{}
	}
	return Grants{tokens: tokens}
}

// AllowsAny checks an explicit list of interchangeable scope alternatives.
// An empty list cannot authorize a protected action. For actions requiring
// multiple independent permissions, check each group separately.
func (g Grants) AllowsAny(alternatives []string) bool {
	for _, s := range alternatives {
		if _, ok := g.tokens[s]; ok {
			return true
		}
	}
	return false
}
