package aftool

// UniqueActions returns the highest ranked representative of each equivalent
// action, in input order. The host supplies equivalence keys only after applying
// authorization and account policy. Empty keys always survive (for example,
// unknown identities or explicit tool references). Dispatch remains independent
// of this presentation filter. It never modifies the input slice.
func UniqueActions[T any](ranked []T, key func(T) string) []T {
	var result []T
	var seen map[string]bool
	for i, item := range ranked {
		if k := key(item); k != "" {
			if seen[k] {
				if result == nil {
					result = make([]T, i, len(ranked)-1)
					copy(result, ranked[:i])
				}
				continue
			}
			if seen == nil {
				seen = make(map[string]bool)
			}
			seen[k] = true
		}
		if result != nil {
			result = append(result, item)
		}
	}
	if result == nil {
		return ranked
	}
	return result
}
