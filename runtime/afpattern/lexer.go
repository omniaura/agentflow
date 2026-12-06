// Package afpattern provides linear-time, tokenizer-based pattern matching
// over prompt text with deterministic capture extraction and tool-call dispatch.
//
// Unlike backtracking regular expressions, afpattern lexes prompt text into a
// flat token stream in one O(n) pass and matches compiled token rules using a
// first-token dispatch index and memoized state transitions. There is no
// regexp engine and no exponential backtracking.
package afpattern

import (
	"unicode/utf8"
)

// Kind classifies a single lexical token produced by Tokenize.
type Kind uint8

const (
	// KindIdent is a contiguous run of ASCII letters and underscores.
	KindIdent Kind = iota + 1
	// KindDigits is a contiguous run of ASCII digits.
	KindDigits
	// KindPunct is a single ASCII punctuation or symbol byte.
	KindPunct
	// KindSpace is a contiguous run of whitespace (ASCII or U+3000).
	KindSpace
	// KindUnicode is a contiguous run of non-ASCII non-punctuation UTF-8 runes.
	KindUnicode
	// KindUnicodePunct is a single full-width/CJK punctuation rune.
	KindUnicodePunct
)

// Token is one lexical span in the tokenized source string.
// Start and End are byte offsets into the original input.
type Token struct {
	Kind  Kind
	Start int
	End   int
}

// Text returns the token's slice of src without allocating.
func (t Token) Text(src string) string {
	return src[t.Start:t.End]
}

// Tokenize lexes src into a flat slice of tokens in a single O(n) pass.
func Tokenize(src string) []Token {
	if len(src) == 0 {
		return nil
	}
	// Preallocate conservatively to minimize slice growth on typical prompts.
	tokens := make([]Token, 0, max(len(src)/4, 8))
	for i := 0; i < len(src); {
		b := src[i]
		if b < utf8.RuneSelf {
			switch {
			case isASCIISpace(b):
				start := i
				i++
				for i < len(src) {
					if src[i] < utf8.RuneSelf {
						if !isASCIISpace(src[i]) {
							break
						}
						i++
						continue
					}
					r, sz := utf8.DecodeRuneInString(src[i:])
					if r != '\u3000' {
						break
					}
					i += sz
				}
				tokens = append(tokens, Token{Kind: KindSpace, Start: start, End: i})
			case isASCIIIdent(b):
				start := i
				i++
				for i < len(src) && src[i] < utf8.RuneSelf && isASCIIIdent(src[i]) {
					i++
				}
				tokens = append(tokens, Token{Kind: KindIdent, Start: start, End: i})
			case isASCIIDigit(b):
				start := i
				i++
				for i < len(src) && src[i] < utf8.RuneSelf && isASCIIDigit(src[i]) {
					i++
				}
				tokens = append(tokens, Token{Kind: KindDigits, Start: start, End: i})
			default:
				tokens = append(tokens, Token{Kind: KindPunct, Start: i, End: i + 1})
				i++
			}
			continue
		}

		r, sz := utf8.DecodeRuneInString(src[i:])
		if r == '\u3000' {
			start := i
			i += sz
			for i < len(src) {
				if src[i] < utf8.RuneSelf {
					if !isASCIISpace(src[i]) {
						break
					}
					i++
					continue
				}
				nr, nsz := utf8.DecodeRuneInString(src[i:])
				if nr != '\u3000' {
					break
				}
				i += nsz
			}
			tokens = append(tokens, Token{Kind: KindSpace, Start: start, End: i})
			continue
		}
		if isUnicodePunct(r) {
			tokens = append(tokens, Token{Kind: KindUnicodePunct, Start: i, End: i + sz})
			i += sz
			continue
		}
		start := i
		i += sz
		for i < len(src) && src[i] >= utf8.RuneSelf {
			nr, nsz := utf8.DecodeRuneInString(src[i:])
			if nr == '\u3000' || isUnicodePunct(nr) {
				break
			}
			i += nsz
		}
		tokens = append(tokens, Token{Kind: KindUnicode, Start: start, End: i})
	}
	return tokens
}

// IsBoundary reports whether token index i is a valid start boundary for a
// prompt pattern match (start of input, or immediately following whitespace,
// CJK punctuation, or a natural wrapper/delimiter such as '(', '[', '<', etc.).
func IsBoundary(tokens []Token, src string, i int) bool {
	if i <= 0 {
		return true
	}
	prev := tokens[i-1]
	switch prev.Kind {
	case KindSpace, KindUnicodePunct:
		return true
	case KindUnicode:
		// Allow ASCII tokens (such as "https://...") directly adjacent to CJK/non-ASCII prose.
		return tokens[i].Kind != KindUnicode
	case KindPunct:
		switch src[prev.Start] {
		case '(', '[', '<', '{', '"', '\'', '`', '|', ',', ';', '*', '~', ':':
			return true
		}
	}
	return false
}

func isASCIISpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\r' || b == '\n' || b == '\v' || b == '\f'
}

func isASCIIIdent(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || b == '_'
}

func isASCIIDigit(b byte) bool {
	return b >= '0' && b <= '9'
}

func isUnicodePunct(r rune) bool {
	switch r {
	case '，', '。', '、', '；', '：', '？', '！',
		'（', '）', '【', '】', '《', '》',
		'「', '」', '『', '』', '“', '”', '‘', '’', '…':
		return true
	}
	return false
}

// asciiEqualFold compares two strings for ASCII case-insensitive equality
// without allocating.
func asciiEqualFold(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		ca, cb := a[i], b[i]
		if ca == cb {
			continue
		}
		if ca >= 'A' && ca <= 'Z' {
			ca += 'a' - 'A'
		}
		if cb >= 'A' && cb <= 'Z' {
			cb += 'a' - 'A'
		}
		if ca != cb {
			return false
		}
	}
	return true
}

func asciiLower(s string) string {
	var hasUpper bool
	for i := 0; i < len(s); i++ {
		if s[i] >= 'A' && s[i] <= 'Z' {
			hasUpper = true
			break
		}
	}
	if !hasUpper {
		return s
	}
	b := make([]byte, len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		b[i] = c
	}
	return string(b)
}
