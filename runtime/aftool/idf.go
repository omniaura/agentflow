package aftool

import (
	"container/list"
	"crypto/sha256"
	"encoding/binary"
	"math"
	"sort"
	"strings"
	"sync"
	"unicode"
)

const (
	// DefaultIDFIndexCacheSize is the bounded LRU capacity of the shared
	// compiled IDF index cache. Steady-state agent turns reuse the same tool
	// catalogs across requests, so hashing (name, description) avoids
	// rebuilding the inverted index on every turn.
	DefaultIDFIndexCacheSize = 128
	// DefaultPruneThreshold is the tool-count threshold above which app-aware
	// catalog pruning engages. Smaller toolsets pass through untouched for
	// prompt-cache prefix stability.
	DefaultPruneThreshold = 48
	// DefaultNamedFamilyCap caps how many tools any single explicitly mentioned
	// external app family can contribute (ranked by IDF cosine).
	DefaultNamedFamilyCap = 12
	// DefaultSafeHarborTopK is the number of highest-IDF tools recovered from
	// the entire excluded catalog so indirect asks without an explicit app name
	// still expose the matching tool.
	DefaultSafeHarborTopK = 3
)

// IDFDoc is one indexable tool document (name + description).
type IDFDoc struct {
	Name        string
	Description string
}

// IDFScore is one ranked match returned by IDFIndex.Search.
type IDFScore struct {
	Name  string
	Index int
	Score float64
}

// IDFIndex is an immutable, zero-LLM IDF-weighted inverted index over tool
// names and descriptions.
//
// Each distinct stemmed token t receives weight:
//
//	weight(t) = (log(1 + N / (1 + df[t])))^2
//
// and queries are scored by cosine similarity against unit-normalized document
// vectors. Safe for concurrent reads without locking.
type IDFIndex struct {
	postings      map[string][]int
	weights       map[string]float64
	docs          []IDFDoc
	docNamesLower []string
	docNorms      []float64
	hash          [32]byte
}

// HashIDFDocs computes a canonical SHA-256 digest of docs' (Name, Description)
// pairs using length-prefixed framing so adjacent fields can never collide.
func HashIDFDocs(docs []IDFDoc) [32]byte {
	h := sha256.New()
	var lenBuf [8]byte
	binary.LittleEndian.PutUint64(lenBuf[:], uint64(len(docs)))
	_, _ = h.Write(lenBuf[:])
	for _, doc := range docs {
		binary.LittleEndian.PutUint64(lenBuf[:], uint64(len(doc.Name)))
		_, _ = h.Write(lenBuf[:])
		_, _ = h.Write([]byte(doc.Name))
		binary.LittleEndian.PutUint64(lenBuf[:], uint64(len(doc.Description)))
		_, _ = h.Write(lenBuf[:])
		_, _ = h.Write([]byte(doc.Description))
	}
	var sum [32]byte
	h.Sum(sum[:0])
	return sum
}

// BuildIDFIndex compiles an IDF-weighted inverted index for docs.
func BuildIDFIndex(docs []IDFDoc) *IDFIndex {
	return buildIDFIndexWithHash(docs, HashIDFDocs(docs))
}

func buildIDFIndexWithHash(docs []IDFDoc, hash [32]byte) *IDFIndex {
	n := len(docs)
	idx := &IDFIndex{
		docs:          append([]IDFDoc(nil), docs...),
		docNamesLower: make([]string, n),
		docNorms:      make([]float64, n),
		postings:      make(map[string][]int, n*4),
		weights:       make(map[string]float64, n*4),
		hash:          hash,
	}
	if n == 0 {
		return idx
	}

	docTokens := make([][]string, n)
	for i, doc := range docs {
		idx.docNamesLower[i] = strings.ToLower(strings.TrimSpace(doc.Name))
		toks := uniqueIDFTokens(doc.Name + " " + doc.Description)
		docTokens[i] = toks
		for _, tok := range toks {
			idx.postings[tok] = append(idx.postings[tok], i)
		}
	}

	nf := float64(n)
	for tok, postings := range idx.postings {
		idf := math.Log(1.0 + nf/(1.0+float64(len(postings))))
		idx.weights[tok] = idf * idf
	}

	for i, toks := range docTokens {
		var normSq float64
		for _, tok := range toks {
			w := idx.weights[tok]
			normSq += w * w
		}
		if normSq > 0 {
			idx.docNorms[i] = math.Sqrt(normSq)
		}
	}
	return idx
}

// Len reports the number of indexed documents.
func (idx *IDFIndex) Len() int {
	if idx == nil {
		return 0
	}
	return len(idx.docs)
}

// Hash returns the canonical SHA-256 digest of the indexed documents.
func (idx *IDFIndex) Hash() [32]byte {
	if idx == nil {
		return [32]byte{}
	}
	return idx.hash
}

// ScoreAll computes cosine-normalized IDF similarity in [0, 1] between query
// and every document in the index.
func (idx *IDFIndex) ScoreAll(query string) []float64 {
	if idx == nil || len(idx.docs) == 0 {
		return nil
	}
	scores := make([]float64, len(idx.docs))
	qTokens := uniqueIDFTokens(query)
	if len(qTokens) == 0 {
		return scores
	}

	var qNormSq float64
	matched := false
	for _, tok := range qTokens {
		w, ok := idx.weights[tok]
		if !ok || w <= 0 {
			continue
		}
		w2 := w * w
		qNormSq += w2
		for _, docIdx := range idx.postings[tok] {
			scores[docIdx] += w2
			matched = true
		}
	}
	if !matched || qNormSq == 0 {
		return scores
	}

	qNorm := math.Sqrt(qNormSq)
	for i, dot := range scores {
		if dot == 0 {
			continue
		}
		if norm := idx.docNorms[i]; norm > 0 {
			scores[i] = dot / (qNorm * norm)
		} else {
			scores[i] = 0
		}
	}
	return scores
}

// Search returns up to k documents ranked by IDF cosine similarity with exact
// case-insensitive name matches pinned at top and deterministic tie-breaking.
func (idx *IDFIndex) Search(query string, k int) []IDFScore {
	if idx == nil || len(idx.docs) == 0 {
		return nil
	}
	if k <= 0 {
		k = 12
	}
	cleanQuery := strings.ToLower(strings.Trim(strings.TrimSpace(query), "`\"'"))
	if cleanQuery == "" {
		return nil
	}

	scores := idx.ScoreAll(query)
	type candidate struct {
		name  string
		score float64
		index int
		exact bool
	}
	candidates := make([]candidate, 0, min(k, len(idx.docs)))
	for i, doc := range idx.docs {
		exact := idx.docNamesLower[i] == cleanQuery
		if !exact && scores[i] <= 0 {
			continue
		}
		candidates = append(candidates, candidate{
			name:  doc.Name,
			score: scores[i],
			index: i,
			exact: exact,
		})
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		if candidates[i].exact != candidates[j].exact {
			return candidates[i].exact
		}
		if candidates[i].score != candidates[j].score {
			return candidates[i].score > candidates[j].score
		}
		if candidates[i].name != candidates[j].name {
			return candidates[i].name < candidates[j].name
		}
		return candidates[i].index < candidates[j].index
	})

	limit := min(k, len(candidates))
	out := make([]IDFScore, limit)
	for i := range limit {
		out[i] = IDFScore{
			Name:  candidates[i].name,
			Index: candidates[i].index,
			Score: candidates[i].score,
		}
	}
	return out
}

// IDFIndexCache is a bounded thread-safe LRU cache of compiled IDFIndexes
// keyed by the SHA-256 digest of (name, description) entries.
type IDFIndexCache struct {
	ll      *list.List
	entries map[[32]byte]*list.Element
	maxSize int
	mu      sync.Mutex
}

type idfCacheEntry struct {
	idx  *IDFIndex
	hash [32]byte
}

// NewIDFIndexCache creates a bounded LRU cache holding up to maxEntries
// compiled indexes. Non-positive values fall back to DefaultIDFIndexCacheSize.
func NewIDFIndexCache(maxEntries int) *IDFIndexCache {
	if maxEntries <= 0 {
		maxEntries = DefaultIDFIndexCacheSize
	}
	return &IDFIndexCache{
		ll:      list.New(),
		entries: make(map[[32]byte]*list.Element, maxEntries),
		maxSize: maxEntries,
	}
}

// Len returns the number of cached indexes.
func (c *IDFIndexCache) Len() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ll == nil {
		return 0
	}
	return c.ll.Len()
}

func (c *IDFIndexCache) initLocked() {
	if c.maxSize <= 0 {
		c.maxSize = DefaultIDFIndexCacheSize
	}
	if c.ll == nil {
		c.ll = list.New()
	}
	if c.entries == nil {
		c.entries = make(map[[32]byte]*list.Element, c.maxSize)
	}
}

// GetOrBuild returns the cached IDFIndex for docs if present, or compiles,
// caches, and returns a new one. Zero-value caches initialize lazily with
// DefaultIDFIndexCacheSize.
func (c *IDFIndexCache) GetOrBuild(docs []IDFDoc) *IDFIndex {
	hash := HashIDFDocs(docs)
	if c == nil {
		return buildIDFIndexWithHash(docs, hash)
	}

	c.mu.Lock()
	if c.ll != nil {
		if elem, ok := c.entries[hash]; ok {
			c.ll.MoveToFront(elem)
			idx := elem.Value.(*idfCacheEntry).idx
			c.mu.Unlock()
			return idx
		}
	}
	c.mu.Unlock()

	built := buildIDFIndexWithHash(docs, hash)

	c.mu.Lock()
	defer c.mu.Unlock()
	c.initLocked()
	if elem, ok := c.entries[hash]; ok {
		c.ll.MoveToFront(elem)
		return elem.Value.(*idfCacheEntry).idx
	}
	elem := c.ll.PushFront(&idfCacheEntry{idx: built, hash: hash})
	c.entries[hash] = elem
	for c.ll.Len() > c.maxSize {
		oldest := c.ll.Back()
		if oldest == nil {
			break
		}
		c.ll.Remove(oldest)
		delete(c.entries, oldest.Value.(*idfCacheEntry).hash)
	}
	return built
}

var defaultIDFIndexCache = NewIDFIndexCache(DefaultIDFIndexCacheSize)

// CachedIDFIndex returns a compiled IDFIndex for docs from the process-wide
// bounded SHA-256 LRU cache.
func CachedIDFIndex(docs []IDFDoc) *IDFIndex {
	return defaultIDFIndexCache.GetOrBuild(docs)
}

// ExternalApp identifies an external app/toolkit inferred from a tool's name
// or description framing.
type ExternalApp struct {
	Key      string
	Aliases  []string
	External bool
}

// PruneConfig configures zero-LLM app-aware tool catalog pruning with a global
// TF-IDF safe harbor.
type PruneConfig struct {
	Query          string
	MentionedSlugs []string
	UsedNames      map[string]bool
	// Threshold is the minimum catalog size before pruning activates (default
	// DefaultPruneThreshold = 48).
	Threshold int
	// NamedFamilyCap caps tools kept per mentioned external app family
	// (default DefaultNamedFamilyCap = 12).
	NamedFamilyCap int
	// SafeHarborTopK keeps the top K highest-IDF excluded tools across the
	// whole catalog (default DefaultSafeHarborTopK = 3). Set negative to
	// disable safe harbor.
	SafeHarborTopK int
	// Keep marks core/built-in tools that are always retained and exempt from
	// external-app inference.
	Keep func(index int, doc IDFDoc) bool
	// InferApp optionally overrides default external-app inference. Returning
	// (app, true) classifies the tool as belonging to app; returning (_, false)
	// retains the tool unconditionally (fail-open).
	InferApp func(index int, doc IDFDoc) (ExternalApp, bool)
}

// PruneResult describes the kept tool indices (in original slice order) and
// pruning diagnostics returned by PruneCatalog.
type PruneResult struct {
	KeepIndices     []int
	MentionedApps   []string
	SafeHarborTools []string
	BeforeCount     int
	AfterCount      int
	Pruned          bool
}

// PruneCatalog trims a large tool catalog (>Threshold) without an LLM call:
//   - Always retains tools where cfg.Keep returns true, tools already used in
//     cfg.UsedNames, and any tool with no external-app signal (fail-open).
//   - Hides external apps not mentioned in cfg.Query or cfg.MentionedSlugs.
//   - Caps each mentioned external app family at NamedFamilyCap by IDF cosine
//     similarity (counting already-used tools toward the family cap).
//   - Unions in SafeHarborTopK highest-IDF tools from the entire excluded set
//     so indirect asks without an explicit app name still surface the matching
//     tool.
//   - Preserves original slice order for prompt-cache prefix stability.
func PruneCatalog(docs []IDFDoc, cfg PruneConfig) PruneResult {
	before := len(docs)
	allIndices := func() []int {
		out := make([]int, before)
		for i := range before {
			out[i] = i
		}
		return out
	}
	threshold := cfg.Threshold
	if threshold <= 0 {
		threshold = DefaultPruneThreshold
	}
	if before <= threshold {
		return PruneResult{
			KeepIndices: allIndices(),
			BeforeCount: before,
			AfterCount:  before,
		}
	}
	query := strings.TrimSpace(cfg.Query)
	explicitSlugs := make(map[string]struct{}, len(cfg.MentionedSlugs)*2)
	for _, slug := range cfg.MentionedSlugs {
		if norm := NormalizeMentionText(slug); norm != "" {
			explicitSlugs[norm] = struct{}{}
			explicitSlugs[strings.ReplaceAll(norm, " ", "")] = struct{}{}
		}
	}
	if query == "" && len(explicitSlugs) == 0 {
		return PruneResult{
			KeepIndices: allIndices(),
			BeforeCount: before,
			AfterCount:  before,
		}
	}

	familyCap := cfg.NamedFamilyCap
	if familyCap <= 0 {
		familyCap = DefaultNamedFamilyCap
	}
	safeHarborK := cfg.SafeHarborTopK
	if safeHarborK == 0 {
		safeHarborK = DefaultSafeHarborTopK
	} else if safeHarborK < 0 {
		safeHarborK = 0
	}

	infer := cfg.InferApp
	if infer == nil {
		infer = func(_ int, doc IDFDoc) (ExternalApp, bool) {
			return InferExternalApp(doc.Name, doc.Description)
		}
	}

	inferred := make([]ExternalApp, before)
	appAliases := make(map[string]map[string]struct{})
	for i, doc := range docs {
		if cfg.Keep != nil && cfg.Keep(i, doc) {
			continue
		}
		if app, ok := infer(i, doc); ok && app.External && app.Key != "" {
			inferred[i] = app
			if appAliases[app.Key] == nil {
				appAliases[app.Key] = make(map[string]struct{}, len(app.Aliases)+2)
			}
			for _, alias := range BuildAppAliases(app.Key) {
				appAliases[app.Key][alias] = struct{}{}
			}
			for _, alias := range app.Aliases {
				if alias != "" {
					appAliases[app.Key][alias] = struct{}{}
				}
			}
		}
	}
	if len(appAliases) == 0 {
		return PruneResult{
			KeepIndices: allIndices(),
			BeforeCount: before,
			AfterCount:  before,
		}
	}

	idx := CachedIDFIndex(docs)
	idfScores := idx.ScoreAll(query)

	normQuery := " " + NormalizeMentionText(query) + " "

	mentionedAppSet := make(map[string]bool)
	var mentionedApps []string
	for appKey, aliases := range appAliases {
		if AppIsMentioned(normQuery, explicitSlugs, aliases) {
			mentionedAppSet[appKey] = true
			mentionedApps = append(mentionedApps, appKey)
		}
	}
	sort.Strings(mentionedApps)

	keep := make([]bool, before)
	mentionedUsedCount := make(map[string]int, len(mentionedAppSet))
	mentionedCandidates := make(map[string][]int, len(mentionedAppSet))

	for i, doc := range docs {
		app := inferred[i]
		if !app.External || (cfg.Keep != nil && cfg.Keep(i, doc)) {
			keep[i] = true
			continue
		}
		if cfg.UsedNames[doc.Name] {
			keep[i] = true
			if mentionedAppSet[app.Key] {
				mentionedUsedCount[app.Key]++
			}
			continue
		}
		if mentionedAppSet[app.Key] {
			mentionedCandidates[app.Key] = append(mentionedCandidates[app.Key], i)
		}
	}

	for _, appKey := range mentionedApps {
		cands := mentionedCandidates[appKey]
		if len(cands) == 0 {
			continue
		}
		remaining := familyCap - mentionedUsedCount[appKey]
		if remaining <= 0 {
			continue
		}
		sort.SliceStable(cands, func(a, b int) bool {
			ia, ib := cands[a], cands[b]
			if idfScores[ia] != idfScores[ib] {
				return idfScores[ia] > idfScores[ib]
			}
			if docs[ia].Name != docs[ib].Name {
				return docs[ia].Name < docs[ib].Name
			}
			return ia < ib
		})
		limit := min(remaining, len(cands))
		for _, toolIdx := range cands[:limit] {
			keep[toolIdx] = true
		}
	}

	var safeHarborTools []string
	if safeHarborK > 0 {
		var excluded []int
		for i := range docs {
			if !keep[i] && idfScores[i] > 0 {
				excluded = append(excluded, i)
			}
		}
		sort.SliceStable(excluded, func(a, b int) bool {
			ia, ib := excluded[a], excluded[b]
			if idfScores[ia] != idfScores[ib] {
				return idfScores[ia] > idfScores[ib]
			}
			if docs[ia].Name != docs[ib].Name {
				return docs[ia].Name < docs[ib].Name
			}
			return ia < ib
		})
		safeLimit := min(safeHarborK, len(excluded))
		safeHarborTools = make([]string, 0, safeLimit)
		for _, toolIdx := range excluded[:safeLimit] {
			keep[toolIdx] = true
			safeHarborTools = append(safeHarborTools, docs[toolIdx].Name)
		}
	}

	keepIndices := make([]int, 0, before)
	for i := range docs {
		if keep[i] {
			keepIndices = append(keepIndices, i)
		}
	}
	return PruneResult{
		KeepIndices:     keepIndices,
		MentionedApps:   mentionedApps,
		SafeHarborTools: safeHarborTools,
		BeforeCount:     before,
		AfterCount:      len(keepIndices),
		Pruned:          len(keepIndices) < before,
	}
}

// InferExternalApp derives an external app/toolkit family key and match aliases
// from common MCP/connector naming conventions ("server__tool",
// "GITHUB_CREATE_ISSUE") and description framing ("[Linear] ...",
// "Google Calendar: ..."). Tools with no external signal return ok=false so
// core/built-in tools fail open.
func InferExternalApp(name, desc string) (ExternalApp, bool) {
	if name == "" {
		return ExternalApp{}, false
	}

	if idx := strings.Index(name, "__"); idx > 0 {
		prefix := name[:idx]
		key := normalizeAppSlug(prefix)
		aliases := BuildAppAliases(prefix)
		if tag := extractBracketTag(desc); tag != "" {
			aliases = appendUniqueAliases(aliases, BuildAppAliases(tag)...)
		} else if frame := extractColonAppFrame(desc); frame != "" {
			aliases = appendUniqueAliases(aliases, BuildAppAliases(frame)...)
		}
		return ExternalApp{Key: key, Aliases: aliases, External: true}, true
	}

	if prefix, ok := uppercaseToolkitPrefix(name); ok {
		key := normalizeAppSlug(prefix)
		aliases := BuildAppAliases(prefix)
		if tag := extractBracketTag(desc); tag != "" {
			aliases = appendUniqueAliases(aliases, BuildAppAliases(tag)...)
		} else if frame := extractColonAppFrame(desc); frame != "" {
			aliases = appendUniqueAliases(aliases, BuildAppAliases(frame)...)
		}
		return ExternalApp{Key: key, Aliases: aliases, External: true}, true
	}

	if tag := extractBracketTag(desc); tag != "" {
		return ExternalApp{
			Key:      normalizeAppSlug(tag),
			Aliases:  BuildAppAliases(tag),
			External: true,
		}, true
	}
	if frame := extractColonAppFrame(desc); frame != "" {
		return ExternalApp{
			Key:      normalizeAppSlug(frame),
			Aliases:  BuildAppAliases(frame),
			External: true,
		}, true
	}
	return ExternalApp{}, false
}

// NormalizeMentionText lowercases s and collapses non-alphanumeric runs to
// single spaces for word-boundary app-name matching.
func NormalizeMentionText(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	lastSpace := true
	for _, r := range strings.ToLower(s) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
			lastSpace = false
		} else if !lastSpace {
			b.WriteByte(' ')
			lastSpace = true
		}
	}
	return strings.TrimSpace(b.String())
}

// BuildAppAliases returns normalized phrase and compact (no-space) aliases for
// raw.
func BuildAppAliases(raw string) []string {
	norm := NormalizeMentionText(raw)
	if norm == "" {
		return nil
	}
	aliases := []string{norm}
	compact := strings.ReplaceAll(norm, " ", "")
	if compact != norm && len(compact) >= 2 {
		aliases = append(aliases, compact)
	}
	return aliases
}

// AppIsMentioned reports whether any alias matches explicitSlugs or appears on
// word boundaries inside normQuery (which must have leading and trailing
// spaces). Free-text query matching requires normalized aliases of at least 2
// characters to avoid false positives on single-letter English words (for
// example "a" or "i"); single-character app slugs (for example "x") still
// match when supplied explicitly in explicitSlugs.
func AppIsMentioned(normQuery string, explicitSlugs map[string]struct{}, aliases map[string]struct{}) bool {
	for alias := range aliases {
		norm := NormalizeMentionText(alias)
		if norm == "" {
			continue
		}
		if _, ok := explicitSlugs[norm]; ok {
			return true
		}
		compact := strings.ReplaceAll(norm, " ", "")
		if _, ok := explicitSlugs[compact]; ok {
			return true
		}
		if len(norm) >= 2 && strings.Contains(normQuery, " "+norm+" ") {
			return true
		}
	}
	return false
}

func uppercaseToolkitPrefix(name string) (string, bool) {
	idx := strings.IndexByte(name, '_')
	if idx < 2 || idx >= len(name)-1 {
		return "", false
	}
	prefix := name[:idx]
	hasUpper := false
	for _, r := range prefix {
		switch {
		case r >= 'A' && r <= 'Z':
			hasUpper = true
		case r >= '0' && r <= '9':
		default:
			return "", false
		}
	}
	if !hasUpper {
		return "", false
	}
	return prefix, true
}

func extractBracketTag(desc string) string {
	trimmed := strings.TrimSpace(desc)
	if !strings.HasPrefix(trimmed, "[") {
		return ""
	}
	end := strings.Index(trimmed, "] ")
	if end <= 1 || end > 40 {
		return ""
	}
	tag := strings.TrimSpace(trimmed[1:end])
	if tag == "" || len(strings.Fields(tag)) > 4 {
		return ""
	}
	return tag
}

func isGenericColonLeadWord(word string) bool {
	switch word {
	case "note", "warning", "important", "tip", "example", "examples",
		"usage", "default", "returns", "deprecated", "caution", "hint",
		"summary", "action":
		return true
	}
	return false
}

func extractColonAppFrame(desc string) string {
	trimmed := strings.TrimSpace(desc)
	colon := strings.Index(trimmed, ": ")
	if colon < 2 || colon > 32 {
		return ""
	}
	candidate := strings.TrimSpace(trimmed[:colon])
	if candidate == "" || strings.ContainsAny(candidate, "\n\r()[]\"'") {
		return ""
	}
	words := strings.Fields(candidate)
	if len(words) == 0 || len(words) > 3 {
		return ""
	}
	if len(words) == 1 && isGenericColonLeadWord(strings.ToLower(words[0])) {
		return ""
	}
	for _, w := range words {
		runes := []rune(w)
		if len(runes) == 0 || (!unicode.IsUpper(runes[0]) && !unicode.IsDigit(runes[0])) {
			return ""
		}
	}
	return candidate
}

func normalizeAppSlug(raw string) string {
	return strings.ReplaceAll(NormalizeMentionText(raw), " ", "_")
}

func appendUniqueAliases(base []string, extra ...string) []string {
	seen := make(map[string]struct{}, len(base)+len(extra))
	out := make([]string, 0, len(base)+len(extra))
	for _, a := range base {
		if a == "" {
			continue
		}
		if _, dup := seen[a]; !dup {
			seen[a] = struct{}{}
			out = append(out, a)
		}
	}
	for _, a := range extra {
		if a == "" {
			continue
		}
		if _, dup := seen[a]; !dup {
			seen[a] = struct{}{}
			out = append(out, a)
		}
	}
	return out
}

func uniqueIDFTokens(text string) []string {
	raw := splitIDFTokens(text)
	if len(raw) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, tok := range raw {
		if _, stop := idfStopwords[tok]; stop {
			continue
		}
		stemmed := stemIDFToken(tok)
		if stemmed == "" {
			continue
		}
		if _, stop := idfStopwords[stemmed]; stop {
			continue
		}
		if _, dup := seen[stemmed]; dup {
			continue
		}
		seen[stemmed] = struct{}{}
		out = append(out, stemmed)
	}
	return out
}

func splitIDFTokens(text string) []string {
	var tokens []string
	runes := []rune(text)
	n := len(runes)
	start := -1

	flush := func(end int) {
		if start >= 0 && end > start {
			tokens = append(tokens, strings.ToLower(string(runes[start:end])))
		}
		start = -1
	}

	for i := range n {
		r := runes[i]
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			flush(i)
			continue
		}
		if start == -1 {
			start = i
			continue
		}
		prev := runes[i-1]
		if unicode.IsUpper(r) && (unicode.IsLower(prev) || unicode.IsDigit(prev)) {
			flush(i)
			start = i
			continue
		}
		if unicode.IsUpper(r) && unicode.IsUpper(prev) && i+1 < n && unicode.IsLower(runes[i+1]) {
			flush(i)
			start = i
			continue
		}
	}
	flush(n)
	return tokens
}

func stemIDFToken(tok string) string {
	n := len(tok)
	if n <= 3 {
		return tok
	}
	var stem string
	switch {
	case n > 5 && strings.HasSuffix(tok, "ing"):
		stem = trimDoubledConsonant(tok[:n-3])
	case n > 4 && strings.HasSuffix(tok, "ied"):
		stem = tok[:n-3] + "y"
	case n > 4 && strings.HasSuffix(tok, "ed"):
		stem = trimDoubledConsonant(tok[:n-2])
	case n > 4 && strings.HasSuffix(tok, "ies"):
		stem = tok[:n-3] + "y"
	case n > 4 && (strings.HasSuffix(tok, "shes") ||
		strings.HasSuffix(tok, "ches") ||
		strings.HasSuffix(tok, "sses") ||
		strings.HasSuffix(tok, "xes") ||
		strings.HasSuffix(tok, "zes")):
		stem = tok[:n-2]
	case strings.HasSuffix(tok, "s") &&
		!strings.HasSuffix(tok, "ss") &&
		!strings.HasSuffix(tok, "us") &&
		!strings.HasSuffix(tok, "is"):
		stem = tok[:n-1]
	default:
		stem = tok
	}
	// Strip one trailing "e" so -ing and plural/-s forms share a stem
	// (e.g. "creating"/"creates" -> "creat", "issuing"/"issues" -> "issu").
	if len(stem) > 3 && strings.HasSuffix(stem, "e") {
		return stem[:len(stem)-1]
	}
	return stem
}

func trimDoubledConsonant(s string) string {
	n := len(s)
	if n < 3 {
		return s
	}
	last := s[n-1]
	if last < 'a' || last > 'z' || last != s[n-2] {
		return s
	}
	switch last {
	case 'a', 'e', 'i', 'o', 'u', 'l', 's', 'z':
		return s
	}
	return s[:n-1]
}

var idfStopwords = map[string]struct{}{
	"a": {}, "about": {}, "above": {}, "after": {}, "again": {}, "all": {},
	"also": {}, "am": {}, "an": {}, "and": {}, "any": {}, "are": {}, "as": {},
	"at": {}, "be": {}, "been": {}, "before": {}, "being": {}, "below": {},
	"both": {}, "but": {}, "by": {}, "can": {}, "could": {}, "did": {},
	"do": {}, "does": {}, "down": {}, "during": {}, "each": {}, "else": {},
	"few": {}, "for": {}, "from": {}, "further": {}, "had": {}, "has": {},
	"have": {}, "he": {}, "her": {}, "here": {}, "him": {}, "his": {},
	"how": {}, "i": {}, "if": {}, "in": {}, "into": {}, "is": {}, "it": {},
	"its": {}, "just": {}, "may": {}, "me": {}, "might": {}, "more": {},
	"most": {}, "my": {}, "no": {}, "not": {}, "of": {}, "off": {}, "on": {},
	"once": {}, "only": {}, "or": {}, "other": {}, "our": {}, "out": {},
	"over": {}, "own": {}, "s": {}, "same": {}, "she": {}, "should": {},
	"so": {}, "some": {}, "such": {}, "t": {}, "than": {}, "that": {},
	"the": {}, "their": {}, "them": {}, "then": {}, "there": {}, "these": {},
	"they": {}, "this": {}, "those": {}, "through": {}, "to": {}, "too": {},
	"under": {}, "up": {}, "very": {}, "was": {}, "we": {}, "were": {},
	"what": {}, "when": {}, "where": {}, "which": {}, "who": {}, "will": {},
	"with": {}, "would": {}, "you": {}, "your": {},
}
