package afcompact

// DefaultWindowTokens is assumed when a model's context window is unknown. It
// is deliberately small so an unknown model is compacted early rather than
// overfilled.
const DefaultWindowTokens = 128_000

const (
	millionWindowTokens = 1_000_000
	millionWindowTarget = 200_000
	largeWindowTarget   = 150_000
)

// WorkingBudget returns the target prompt token budget for a model whose
// context window is window tokens: 200K for a million-token window, otherwise
// half the window capped at 150K (400K -> 150K, 200K -> 100K, 128K -> 64K).
// A non-positive window is treated as DefaultWindowTokens.
func WorkingBudget(window int) int {
	if window <= 0 {
		window = DefaultWindowTokens
	}
	if window >= millionWindowTokens {
		return millionWindowTarget
	}
	return min(window/2, largeWindowTarget)
}
