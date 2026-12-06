package afpattern

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// TokenClass names a built-in linear-time token scanner usable inside
// `<class>` or `<name:class>` pattern expressions.
type TokenClass string

const (
	// ClassWord matches a single ASCII identifier token ([A-Za-z_]+).
	ClassWord TokenClass = "word"
	// ClassDigits matches a single ASCII digits token ([0-9]+).
	ClassDigits TokenClass = "digits"
	// ClassAlnum matches one or more contiguous identifier/digit tokens.
	ClassAlnum TokenClass = "alnum"
	// ClassHost matches a DNS hostname (dot-separated labels of letters,
	// digits, or hyphens, with at least one dot).
	ClassHost TokenClass = "host"
	// ClassSegment matches a single URL path segment (stops before '/', '?',
	// '#', whitespace, delimiters, or trailing sentence punctuation).
	ClassSegment TokenClass = "segment"
	// ClassURLPath matches a '/' followed by zero or more URL path tokens,
	// allowing balanced parentheses (e.g. Wikipedia links) and stopping before
	// '?', '#', whitespace, delimiters, or trailing sentence punctuation.
	ClassURLPath TokenClass = "url_path"
	// ClassURLQuery matches a '?' followed by one or more URL query tokens.
	ClassURLQuery TokenClass = "url_query"
	// ClassURLFragment matches a '#' followed by one or more fragment tokens.
	ClassURLFragment TokenClass = "url_fragment"
	// ClassURLTail matches an optional '?query' and/or '#fragment' suffix
	// (at least one of '?' or '#' must be present; wrap in [...] when optional).
	ClassURLTail TokenClass = "url_tail"
	// ClassNonSpace matches one or more contiguous non-whitespace,
	// non-wrapper tokens (trimming trailing sentence punctuation).
	ClassNonSpace TokenClass = "nonspace"
)

// ValidClass reports whether name is a supported built-in token class.
func ValidClass(name string) bool {
	switch TokenClass(name) {
	case ClassWord, ClassDigits, ClassAlnum, ClassHost, ClassSegment,
		ClassURLPath, ClassURLQuery, ClassURLFragment, ClassURLTail, ClassNonSpace:
		return true
	}
	return false
}

// Expr is a compiled tokenizer pattern expression.
type Expr struct {
	source     string
	seq        []node
	prog       []inst
	hasBranch  bool
	captures   []string
	guaranteed []string
	// firstExact and firstFold index the exact or case-folded leading token
	// text that every match of Expr must begin with. When wildcard is true,
	// Expr can start with a non-literal class token.
	firstExact []string
	firstFold  []string
	wildcard   bool
}

// Captures returns the distinct capture names declared in e, in order of
// first appearance.
func (e *Expr) Captures() []string {
	out := make([]string, len(e.captures))
	copy(out, e.captures)
	return out
}

// GuaranteedCaptures returns the capture names guaranteed to be populated on
// every successful match path of e (excluding optional-only captures and
// intersecting alternation branches).
func (e *Expr) GuaranteedCaptures() []string {
	out := make([]string, len(e.guaranteed))
	copy(out, e.guaranteed)
	return out
}

// Source returns the original pattern expression text.
func (e *Expr) Source() string { return e.source }

type nodeKind uint8

const (
	nodeLiteral nodeKind = iota + 1
	nodeClass
	nodeGroup
	nodeOptional
)

type litToken struct {
	kind Kind
	text string
	fold bool
}

type node struct {
	kind     nodeKind
	lit      []litToken
	class    TokenClass
	capture  string
	branches [][]node
}

// Compile parses and validates a tokenizer pattern expression.
//
// Grammar:
//
//	expr     := seq
//	seq      := term+
//	term     := literal | capture | '(' alt ')' | '[' alt ']'
//	alt      := seq ('|' seq)*
//	literal  := '"' ... '"' | 'i"' ... '"'
//	capture  := '<' class '>' | '<' name ':' class '>'
func Compile(expr string) (*Expr, error) {
	p := &exprParser{src: expr}
	seq, err := p.parseSeq(0)
	if err != nil {
		return nil, err
	}
	p.skipSpace()
	if p.pos < len(p.src) {
		return nil, fmt.Errorf("unexpected %q at offset %d", p.src[p.pos], p.pos)
	}
	if len(seq) == 0 {
		return nil, errors.New("pattern expression is empty")
	}
	e := &Expr{source: expr, seq: seq}
	seen := map[string]bool{}
	collectCaptures(seq, &e.captures, seen)
	e.guaranteed = guaranteedCapturesSeq(seq, e.captures)
	e.compileProg()
	e.computeFirstSet()
	return e, nil
}

// MustCompile is Compile that panics on error. Generated code uses it for
// expressions already validated by af gen.
func MustCompile(expr string) *Expr {
	e, err := Compile(expr)
	if err != nil {
		panic("afpattern: " + err.Error())
	}
	return e
}

func collectCaptures(seq []node, out *[]string, seen map[string]bool) {
	for _, n := range seq {
		if n.capture != "" && !seen[n.capture] {
			seen[n.capture] = true
			*out = append(*out, n.capture)
		}
		for _, br := range n.branches {
			collectCaptures(br, out, seen)
		}
	}
}

func guaranteedCapturesMap(seq []node) map[string]bool {
	out := map[string]bool{}
	for _, n := range seq {
		switch n.kind {
		case nodeClass:
			if n.capture != "" {
				out[n.capture] = true
			}
		case nodeGroup:
			if len(n.branches) == 0 {
				continue
			}
			inter := guaranteedCapturesMap(n.branches[0])
			for _, br := range n.branches[1:] {
				bm := guaranteedCapturesMap(br)
				for k := range inter {
					if !bm[k] {
						delete(inter, k)
					}
				}
			}
			for k := range inter {
				out[k] = true
			}
		case nodeOptional:
			// Optional groups may be skipped, so they guarantee no captures.
		}
	}
	return out
}

func guaranteedCapturesSeq(seq []node, order []string) []string {
	m := guaranteedCapturesMap(seq)
	if len(m) == 0 {
		return nil
	}
	out := make([]string, 0, len(m))
	for _, name := range order {
		if m[name] {
			out = append(out, name)
		}
	}
	return out
}

func (e *Expr) computeFirstSet() {
	exact, fold, wild := firstSetSeq(e.seq)
	e.firstExact = exact
	e.firstFold = fold
	e.wildcard = wild
}

func firstSetSeq(seq []node) (exact, fold []string, wildcard bool) {
	for _, n := range seq {
		switch n.kind {
		case nodeLiteral:
			if len(n.lit) == 0 {
				continue
			}
			t := n.lit[0]
			if t.fold {
				fold = appendUnique(fold, asciiLower(t.text))
			} else {
				exact = appendUnique(exact, t.text)
			}
			return exact, fold, wildcard
		case nodeClass:
			return nil, nil, true
		case nodeGroup:
			for _, br := range n.branches {
				be, bf, bw := firstSetSeq(br)
				if bw {
					return nil, nil, true
				}
				for _, s := range be {
					exact = appendUnique(exact, s)
				}
				for _, s := range bf {
					fold = appendUnique(fold, s)
				}
			}
			return exact, fold, wildcard
		case nodeOptional:
			for _, br := range n.branches {
				be, bf, bw := firstSetSeq(br)
				if bw {
					wildcard = true
				}
				for _, s := range be {
					exact = appendUnique(exact, s)
				}
				for _, s := range bf {
					fold = appendUnique(fold, s)
				}
			}
			// Optional may be skipped, so continue into the next node in seq.
		}
	}
	return exact, fold, true
}

func appendUnique(list []string, v string) []string {
	for _, s := range list {
		if s == v {
			return list
		}
	}
	return append(list, v)
}

type exprParser struct {
	src string
	pos int
}

func (p *exprParser) skipSpace() {
	for p.pos < len(p.src) && isASCIISpace(p.src[p.pos]) {
		p.pos++
	}
}

func (p *exprParser) parseAlt(stop byte) ([][]node, error) {
	var branches [][]node
	for {
		seq, err := p.parseSeq(stop)
		if err != nil {
			return nil, err
		}
		if len(seq) == 0 {
			return nil, fmt.Errorf("empty branch at offset %d", p.pos)
		}
		branches = append(branches, seq)
		p.skipSpace()
		if p.pos < len(p.src) && p.src[p.pos] == '|' {
			p.pos++
			continue
		}
		break
	}
	return branches, nil
}

func (p *exprParser) parseSeq(stop byte) ([]node, error) {
	var seq []node
	for {
		p.skipSpace()
		if p.pos >= len(p.src) {
			break
		}
		c := p.src[p.pos]
		if c == stop || c == '|' {
			break
		}
		if c == ')' || c == ']' {
			return nil, fmt.Errorf("unexpected %q at offset %d", c, p.pos)
		}
		n, err := p.parseTerm()
		if err != nil {
			return nil, err
		}
		seq = append(seq, n)
	}
	return seq, nil
}

func (p *exprParser) parseTerm() (node, error) {
	c := p.src[p.pos]
	switch {
	case c == '"':
		return p.parseLiteral(false)
	case c == 'i' && p.pos+1 < len(p.src) && p.src[p.pos+1] == '"':
		p.pos++
		return p.parseLiteral(true)
	case c == '<':
		return p.parseCapture()
	case c == '(':
		start := p.pos
		p.pos++
		branches, err := p.parseAlt(')')
		if err != nil {
			return node{}, err
		}
		p.skipSpace()
		if p.pos >= len(p.src) || p.src[p.pos] != ')' {
			return node{}, fmt.Errorf("unclosed '(' opened at offset %d", start)
		}
		p.pos++
		return node{kind: nodeGroup, branches: branches}, nil
	case c == '[':
		start := p.pos
		p.pos++
		branches, err := p.parseAlt(']')
		if err != nil {
			return node{}, err
		}
		p.skipSpace()
		if p.pos >= len(p.src) || p.src[p.pos] != ']' {
			return node{}, fmt.Errorf("unclosed '[' opened at offset %d", start)
		}
		p.pos++
		return node{kind: nodeOptional, branches: branches}, nil
	default:
		return node{}, fmt.Errorf("unexpected token starting with %q at offset %d (literals must be quoted, classes written as <class> or <name:class>)", c, p.pos)
	}
}

func (p *exprParser) parseLiteral(fold bool) (node, error) {
	start := p.pos
	p.pos++ // skip opening '"'
	var sb strings.Builder
	closed := false
	for p.pos < len(p.src) {
		c := p.src[p.pos]
		if c == '\\' && p.pos+1 < len(p.src) {
			next := p.src[p.pos+1]
			switch next {
			case '"', '\\':
				sb.WriteByte(next)
				p.pos += 2
				continue
			case 't':
				sb.WriteByte('\t')
				p.pos += 2
				continue
			case 'n':
				sb.WriteByte('\n')
				p.pos += 2
				continue
			default:
				return node{}, fmt.Errorf("invalid escape \\%c at offset %d", next, p.pos)
			}
		}
		if c == '"' {
			p.pos++
			closed = true
			break
		}
		sb.WriteByte(c)
		p.pos++
	}
	if !closed {
		return node{}, fmt.Errorf("unterminated string literal opened at offset %d", start)
	}
	raw := sb.String()
	if raw == "" {
		return node{}, fmt.Errorf("empty string literal at offset %d", start)
	}
	lexed := Tokenize(raw)
	lits := make([]litToken, len(lexed))
	for i, tk := range lexed {
		lits[i] = litToken{kind: tk.Kind, text: tk.Text(raw), fold: fold}
	}
	return node{kind: nodeLiteral, lit: lits}, nil
}

func (p *exprParser) parseCapture() (node, error) {
	start := p.pos
	p.pos++ // skip '<'
	end := strings.IndexByte(p.src[p.pos:], '>')
	if end < 0 {
		return node{}, fmt.Errorf("unclosed '<' opened at offset %d", start)
	}
	inner := strings.TrimSpace(p.src[p.pos : p.pos+end])
	p.pos += end + 1
	if inner == "" {
		return node{}, fmt.Errorf("empty capture <> at offset %d", start)
	}
	var name, className string
	if before, after, ok := strings.Cut(inner, ":"); ok {
		name = strings.TrimSpace(before)
		className = strings.TrimSpace(after)
		if !isValidIdent(name) {
			return node{}, fmt.Errorf("invalid capture name %q at offset %d", name, start)
		}
	} else {
		className = inner
	}
	if !ValidClass(className) {
		return node{}, fmt.Errorf("unknown token class %q at offset %d", className, start)
	}
	return node{kind: nodeClass, capture: name, class: TokenClass(className)}, nil
}

func isValidIdent(s string) bool {
	if len(s) == 0 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if i == 0 && !isASCIIIdent(c) {
			return false
		}
		if !isASCIIIdent(c) && !isASCIIDigit(c) {
			return false
		}
	}
	return true
}

// MatchAt attempts to match e starting at token index pos in tokens.
// It returns the next token index after the match, any captured values, and
type instKind uint8

const (
	instLiteral instKind = iota + 1
	instClass
	instBranch
	instJump
	instMatch
)

type inst struct {
	kind    instKind
	lit     []litToken
	class   TokenClass
	capture string
	atEnd   bool
	targets []int
	target  int
}

func (e *Expr) compileProg() {
	var prog []inst
	var emit func(seq []node, tailAtEnd bool)
	emit = func(seq []node, tailAtEnd bool) {
		for idx, n := range seq {
			atEnd := tailAtEnd && idx == len(seq)-1
			switch n.kind {
			case nodeLiteral:
				prog = append(prog, inst{kind: instLiteral, lit: n.lit})
			case nodeClass:
				prog = append(prog, inst{kind: instClass, class: n.class, capture: n.capture, atEnd: atEnd})
			case nodeGroup, nodeOptional:
				e.hasBranch = true
				branchPC := len(prog)
				prog = append(prog, inst{kind: instBranch})
				targets := make([]int, 0, len(n.branches)+1)
				jumpPCs := make([]int, 0, len(n.branches))
				for _, br := range n.branches {
					targets = append(targets, len(prog))
					emit(br, atEnd)
					jumpPCs = append(jumpPCs, len(prog))
					prog = append(prog, inst{kind: instJump})
				}
				afterPC := len(prog)
				if n.kind == nodeOptional {
					targets = append(targets, afterPC)
				}
				prog[branchPC].targets = targets
				for _, jpc := range jumpPCs {
					prog[jpc].target = afterPC
				}
			}
		}
	}
	emit(e.seq, true)
	prog = append(prog, inst{kind: instMatch})
	e.prog = prog
}

// MatchAt attempts to match e starting at tokens[pos]. On success it returns
// the exclusive end token index, captured strings (nil if none), and true.
// A successful match always consumes at least one token; when branching or
// optional groups are present, failed (pc, pos) states are memoized so
// worst-case time remains linear in the input length.
func (e *Expr) MatchAt(tokens []Token, src string, pos int) (int, map[string]string, bool) {
	var failed map[uint64]bool
	if e.hasBranch {
		failed = make(map[uint64]bool)
	}
	endPos, caps, ok := execProg(e.prog, 0, tokens, src, pos, pos, failed)
	if !ok {
		return pos, nil, false
	}
	return endPos, caps, true
}

func execProg(prog []inst, pc int, tokens []Token, src string, pos, startPos int, failed map[uint64]bool) (int, map[string]string, bool) {
	if failed != nil {
		key := (uint64(pc) << 32) | uint64(uint32(pos))
		if failed[key] {
			return pos, nil, false
		}
	}
	in := prog[pc]
	switch in.kind {
	case instMatch:
		if pos <= startPos {
			return pos, nil, false
		}
		return pos, nil, true

	case instJump:
		return execProg(prog, in.target, tokens, src, pos, startPos, failed)

	case instLiteral:
		if pos+len(in.lit) > len(tokens) {
			return pos, nil, false
		}
		for i, want := range in.lit {
			got := tokens[pos+i]
			if got.Kind != want.kind {
				return pos, nil, false
			}
			gt := got.Text(src)
			if want.fold {
				if !asciiEqualFold(gt, want.text) {
					return pos, nil, false
				}
			} else if gt != want.text {
				return pos, nil, false
			}
		}
		endPos, caps, ok := execProg(prog, pc+1, tokens, src, pos+len(in.lit), startPos, failed)
		if !ok && failed != nil {
			failed[(uint64(pc)<<32)|uint64(uint32(pos))] = true
		}
		return endPos, caps, ok

	case instClass:
		nextPos, ok := scanClass(in.class, tokens, src, pos, in.atEnd)
		if !ok {
			if failed != nil {
				failed[(uint64(pc)<<32)|uint64(uint32(pos))] = true
			}
			return pos, nil, false
		}
		endPos, caps, ok := execProg(prog, pc+1, tokens, src, nextPos, startPos, failed)
		if !ok {
			if failed != nil {
				failed[(uint64(pc)<<32)|uint64(uint32(pos))] = true
			}
			return pos, nil, false
		}
		if in.capture != "" {
			if caps == nil {
				caps = make(map[string]string, 2)
			}
			caps[in.capture] = src[tokens[pos].Start:tokens[nextPos-1].End]
		}
		return endPos, caps, true

	case instBranch:
		for _, target := range in.targets {
			if endPos, caps, ok := execProg(prog, target, tokens, src, pos, startPos, failed); ok {
				return endPos, caps, true
			}
		}
		if failed != nil {
			failed[(uint64(pc)<<32)|uint64(uint32(pos))] = true
		}
		return pos, nil, false
	}
	return pos, nil, false
}

// scanClass scans a single built-in token class starting at tokens[pos] in
// one linear pass. atEnd indicates that no further nodes follow in the pattern,
// so trailing sentence punctuation should not be consumed.
func scanClass(class TokenClass, tokens []Token, src string, pos int, atEnd bool) (int, bool) {
	if pos >= len(tokens) {
		return pos, false
	}
	switch class {
	case ClassWord:
		if tokens[pos].Kind == KindIdent {
			return pos + 1, true
		}
		return pos, false

	case ClassDigits:
		if tokens[pos].Kind == KindDigits {
			return pos + 1, true
		}
		return pos, false

	case ClassAlnum:
		i := pos
		for i < len(tokens) && (tokens[i].Kind == KindIdent || tokens[i].Kind == KindDigits) {
			i++
		}
		return i, i > pos

	case ClassHost:
		return scanHost(tokens, src, pos)

	case ClassSegment:
		return scanSegment(tokens, src, pos, atEnd)

	case ClassURLPath:
		return scanURLPath(tokens, src, pos)

	case ClassURLQuery:
		return scanURLPrefixed(tokens, src, pos, '?', true)

	case ClassURLFragment:
		return scanURLPrefixed(tokens, src, pos, '#', false)

	case ClassURLTail:
		return scanURLTail(tokens, src, pos)

	case ClassNonSpace:
		return scanNonSpace(tokens, src, pos)
	}
	return pos, false
}

func scanHost(tokens []Token, src string, pos int) (int, bool) {
	i := pos
	dots := 0
	labelLen := 0
	lastWasDot := false
	for i < len(tokens) {
		tk := tokens[i]
		switch tk.Kind {
		case KindIdent, KindDigits:
			labelLen += tk.End - tk.Start
			lastWasDot = false
			i++
		case KindPunct:
			c := src[tk.Start]
			if c == '-' && labelLen > 0 {
				labelLen++
				lastWasDot = false
				i++
				continue
			}
			if c == '.' && labelLen > 0 {
				// Peek ahead: a trailing sentence period followed by space/EOF
				// is not part of the host.
				if i+1 >= len(tokens) || (tokens[i+1].Kind != KindIdent && tokens[i+1].Kind != KindDigits) {
					goto done
				}
				dots++
				labelLen = 0
				lastWasDot = true
				i++
				continue
			}
			goto done
		default:
			goto done
		}
	}
done:
	if dots == 0 || labelLen == 0 || lastWasDot || i == pos {
		return pos, false
	}
	return i, true
}

func scanSegment(tokens []Token, src string, pos int, atEnd bool) (int, bool) {
	i := pos
	for i < len(tokens) {
		tk := tokens[i]
		if tk.Kind == KindSpace || tk.Kind == KindUnicodePunct {
			break
		}
		if tk.Kind == KindPunct {
			c := src[tk.Start]
			if c == '/' || c == '?' || c == '#' || isURLStopPunct(c) {
				break
			}
		}
		i++
	}
	if atEnd {
		i = trimTrailingSentencePunct(tokens, src, pos, i)
	}
	return i, i > pos
}

func scanURLPath(tokens []Token, src string, pos int) (int, bool) {
	if tokens[pos].Kind != KindPunct || src[tokens[pos].Start] != '/' {
		return pos, false
	}
	i := pos + 1
	parenDepth := 0
	for i < len(tokens) {
		tk := tokens[i]
		if tk.Kind == KindSpace || tk.Kind == KindUnicodePunct {
			break
		}
		if tk.Kind == KindPunct {
			c := src[tk.Start]
			if c == '?' || c == '#' {
				break
			}
			if c == '(' {
				parenDepth++
				i++
				continue
			}
			if c == ')' {
				if parenDepth == 0 {
					break
				}
				parenDepth--
				i++
				continue
			}
			if isURLHardStopPunct(c) {
				break
			}
		}
		i++
	}
	i = trimTrailingSentencePunct(tokens, src, pos, i)
	return i, i > pos
}

func scanURLPrefixedRaw(tokens []Token, src string, pos int, prefix byte, stopAtHash bool) (int, bool) {
	if tokens[pos].Kind != KindPunct || src[tokens[pos].Start] != prefix {
		return pos, false
	}
	i := pos + 1
	parenDepth := 0
	for i < len(tokens) {
		tk := tokens[i]
		if tk.Kind == KindSpace || tk.Kind == KindUnicodePunct {
			break
		}
		if tk.Kind == KindPunct {
			c := src[tk.Start]
			if stopAtHash && c == '#' {
				break
			}
			if c == '(' {
				parenDepth++
				i++
				continue
			}
			if c == ')' {
				if parenDepth == 0 {
					break
				}
				parenDepth--
				i++
				continue
			}
			if isURLHardStopPunct(c) {
				break
			}
		}
		i++
	}
	return i, i > pos+1
}

func scanURLPrefixed(tokens []Token, src string, pos int, prefix byte, stopAtHash bool) (int, bool) {
	i, ok := scanURLPrefixedRaw(tokens, src, pos, prefix, stopAtHash)
	if !ok {
		return pos, false
	}
	i = trimTrailingSentencePunct(tokens, src, pos, i)
	return i, i > pos+1
}

func scanURLTail(tokens []Token, src string, pos int) (int, bool) {
	i := pos
	if next, ok := scanURLPrefixedRaw(tokens, src, i, '?', true); ok {
		i = next
	}
	if i < len(tokens) {
		if next, ok := scanURLPrefixedRaw(tokens, src, i, '#', false); ok {
			i = next
		}
	}
	if i == pos {
		return pos, false
	}
	i = trimTrailingSentencePunct(tokens, src, pos, i)
	return i, i > pos+1
}

func scanNonSpace(tokens []Token, src string, pos int) (int, bool) {
	i := pos
	for i < len(tokens) {
		tk := tokens[i]
		if tk.Kind == KindSpace || tk.Kind == KindUnicodePunct {
			break
		}
		if tk.Kind == KindPunct && isURLStopPunct(src[tk.Start]) {
			break
		}
		i++
	}
	i = trimTrailingSentencePunct(tokens, src, pos, i)
	return i, i > pos
}

func isURLHardStopPunct(c byte) bool {
	switch c {
	case '<', '>', '"', '\'', '`', '|', '[', ']', '{', '}':
		return true
	}
	return false
}

func isURLStopPunct(c byte) bool {
	return isURLHardStopPunct(c) || c == '(' || c == ')'
}

func trimTrailingSentencePunct(tokens []Token, src string, start, end int) int {
	for end > start {
		last := tokens[end-1]
		if last.Kind != KindPunct {
			break
		}
		switch src[last.Start] {
		case '.', ',', ';', ':', '!', '?':
			end--
			continue
		}
		break
	}
	return end
}

// Bind maps one tool parameter to a match value: either "$match" for the full
// matched text, a capture name from the pattern's Exprs, or a literal constant
// when Const is true.
type Bind struct {
	Param  string
	Source string
	Const  bool
}

// RuleSpec defines a compiled pattern rule linking one or more tokenizer
// expressions to a target tool and its argument bindings.
type RuleSpec struct {
	Name        string
	Tool        string
	Description string
	Patterns    []string
	Binds       []Bind
}

// Rule is a compiled prompt-parsing rule.
type Rule struct {
	Name        string
	Tool        string
	Description string
	Exprs       []*Expr
	Binds       []Bind
}

// CompileRule compiles spec into a ready-to-run Rule.
func CompileRule(spec RuleSpec) (*Rule, error) {
	if spec.Name == "" {
		return nil, errors.New("rule name is empty")
	}
	if spec.Tool == "" {
		return nil, fmt.Errorf("rule %q: tool name is empty", spec.Name)
	}
	if len(spec.Patterns) == 0 {
		return nil, fmt.Errorf("rule %q: at least one pattern is required", spec.Name)
	}
	exprs := make([]*Expr, len(spec.Patterns))
	declared := make(map[string]bool)
	for i, raw := range spec.Patterns {
		e, err := Compile(raw)
		if err != nil {
			return nil, fmt.Errorf("rule %q pattern %d: %w", spec.Name, i+1, err)
		}
		exprs[i] = e
		for _, capture := range e.Captures() {
			declared[capture] = true
		}
	}
	for _, bind := range spec.Binds {
		if !bind.Const && bind.Source != "$match" && !declared[bind.Source] {
			return nil, fmt.Errorf("rule %q: bind for parameter %q references unknown capture %q", spec.Name, bind.Param, bind.Source)
		}
	}
	binds := make([]Bind, len(spec.Binds))
	copy(binds, spec.Binds)
	return &Rule{
		Name:        spec.Name,
		Tool:        spec.Tool,
		Description: spec.Description,
		Exprs:       exprs,
		Binds:       binds,
	}, nil
}

// MustCompileRule is CompileRule that panics on error.
func MustCompileRule(spec RuleSpec) *Rule {
	r, err := CompileRule(spec)
	if err != nil {
		panic("afpattern: " + err.Error())
	}
	return r
}

// Match is one pattern hit found in prompt text, with exact byte offsets and
// bound tool arguments ready to dispatch.
type Match struct {
	Rule     string            `json:"rule"`
	Tool     string            `json:"tool"`
	Text     string            `json:"text"`
	Start    int               `json:"start"`
	End      int               `json:"end"`
	Captures map[string]string `json:"captures,omitempty"`
	Args     map[string]string `json:"args,omitempty"`
}

// ArgsJSON encodes the bound tool arguments as a JSON object string suitable
// for passing to a tool decoder or afagent.ToolCall.
func (m Match) ArgsJSON() (string, error) {
	if len(m.Args) == 0 {
		return "{}", nil
	}
	b, err := json.Marshal(m.Args)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// Parse scans text for all non-overlapping matches of r in order of appearance.
func (r *Rule) Parse(text string) []Match {
	return NewParser(r).Parse(text)
}

// Parser scans prompt text across an ordered set of compiled rules in a single
// tokenization pass using a first-token dispatch index.
type Parser struct {
	rules       []*Rule
	exactIndex  map[string][]int
	foldIndex   map[string][]int
	wildcardIdx []int
}

// NewParser builds a Parser for rules, checked in priority order at each
// token boundary.
func NewParser(rules ...*Rule) *Parser {
	p := &Parser{
		rules:      make([]*Rule, 0, len(rules)),
		exactIndex: make(map[string][]int),
		foldIndex:  make(map[string][]int),
	}
	for _, r := range rules {
		if r == nil {
			continue
		}
		cp := *r
		cp.Exprs = make([]*Expr, len(r.Exprs))
		copy(cp.Exprs, r.Exprs)
		cp.Binds = make([]Bind, len(r.Binds))
		copy(cp.Binds, r.Binds)
		idx := len(p.rules)
		p.rules = append(p.rules, &cp)
		isWild := false
		for _, e := range cp.Exprs {
			if e.wildcard {
				isWild = true
				continue
			}
			for _, tok := range e.firstExact {
				p.exactIndex[tok] = appendIntUnique(p.exactIndex[tok], idx)
			}
			for _, tok := range e.firstFold {
				p.foldIndex[tok] = appendIntUnique(p.foldIndex[tok], idx)
			}
		}
		if isWild {
			p.wildcardIdx = append(p.wildcardIdx, idx)
		}
	}
	return p
}

func appendIntUnique(list []int, v int) []int {
	for _, x := range list {
		if x == v {
			return list
		}
	}
	return append(list, v)
}

// Rules returns copies of the parser's registered rules in priority order.
// Mutating the returned rules does not affect the parser.
func (p *Parser) Rules() []*Rule {
	out := make([]*Rule, len(p.rules))
	for i, r := range p.rules {
		cp := *r
		cp.Exprs = make([]*Expr, len(r.Exprs))
		copy(cp.Exprs, r.Exprs)
		cp.Binds = make([]Bind, len(r.Binds))
		copy(cp.Binds, r.Binds)
		out[i] = &cp
	}
	return out
}

// Parse lexes text once and returns all non-overlapping rule matches in order
// of appearance. When multiple rules could match at the same boundary, the
// first matching rule in priority order wins.
func (p *Parser) Parse(text string) []Match {
	if p == nil || len(p.rules) == 0 || text == "" {
		return nil
	}
	tokens := Tokenize(text)
	if len(tokens) == 0 {
		return nil
	}

	var matches []Match
	cand := make([]bool, len(p.rules))
	for i := 0; i < len(tokens); {
		if !IsBoundary(tokens, text, i) {
			i++
			continue
		}
		tokText := tokens[i].Text(text)
		lowerText := asciiLower(tokText)
		exactList := p.exactIndex[tokText]
		foldList := p.foldIndex[lowerText]
		if len(exactList) == 0 && len(foldList) == 0 && len(p.wildcardIdx) == 0 {
			i++
			continue
		}

		// Mark candidate rules and test them in declared priority order.
		clear(cand)
		for _, idx := range exactList {
			cand[idx] = true
		}
		for _, idx := range foldList {
			cand[idx] = true
		}
		for _, idx := range p.wildcardIdx {
			cand[idx] = true
		}

		matched := false
		for rIdx, ok := range cand {
			if !ok {
				continue
			}
			rule := p.rules[rIdx]
			for _, expr := range rule.Exprs {
				endIdx, caps, hit := expr.MatchAt(tokens, text, i)
				if !hit || endIdx <= i {
					continue
				}
				startByte := tokens[i].Start
				endByte := tokens[endIdx-1].End
				spanText := text[startByte:endByte]
				args := bindArgs(rule.Binds, spanText, caps)
				matches = append(matches, Match{
					Rule:     rule.Name,
					Tool:     rule.Tool,
					Text:     spanText,
					Start:    startByte,
					End:      endByte,
					Captures: caps,
					Args:     args,
				})
				i = endIdx
				matched = true
				break
			}
			if matched {
				break
			}
		}
		if !matched {
			i++
		}
	}
	return matches
}

func bindArgs(binds []Bind, matchText string, caps map[string]string) map[string]string {
	if len(binds) == 0 {
		return nil
	}
	args := make(map[string]string, len(binds))
	for _, b := range binds {
		switch {
		case b.Const:
			args[b.Param] = b.Source
		case b.Source == "$match":
			args[b.Param] = matchText
		default:
			if v, ok := caps[b.Source]; ok && v != "" {
				args[b.Param] = v
			}
		}
	}
	return args
}

// Dispatcher executes a matched tool call given its tool name and JSON-encoded
// arguments.
type Dispatcher func(ctx context.Context, toolName string, argsJSON string) (string, error)

// CallResult records the outcome of running the tool triggered by one Match.
type CallResult struct {
	CallID   string
	Match    Match
	ArgsJSON string
	Output   string
	Err      error
}

// MaxPatternCalls is the upper bound on tool dispatches per Parser.Run call.
// Parser.Parse itself remains unbounded.
const MaxPatternCalls = 100

// Run parses text and dispatches the tool call for up to MaxPatternCalls
// matches in order. Failures are recorded on each CallResult.Err rather than
// dropped silently.
func (p *Parser) Run(ctx context.Context, text string, dispatch Dispatcher) []CallResult {
	matches := p.Parse(text)
	if len(matches) > MaxPatternCalls {
		matches = matches[:MaxPatternCalls]
	}
	if len(matches) == 0 {
		return nil
	}
	results := make([]CallResult, len(matches))
	for i, m := range matches {
		callID := "pattern_" + strconv.Itoa(i+1)
		argsJSON, err := m.ArgsJSON()
		res := CallResult{
			CallID:   callID,
			Match:    m,
			ArgsJSON: argsJSON,
		}
		if err != nil {
			res.Err = err
			results[i] = res
			continue
		}
		if dispatch == nil {
			res.Err = fmt.Errorf("no dispatcher configured for pattern tool %q", m.Tool)
			results[i] = res
			continue
		}
		out, callErr := dispatch(ctx, m.Tool, argsJSON)
		res.Output = out
		res.Err = callErr
		results[i] = res
	}
	return results
}
