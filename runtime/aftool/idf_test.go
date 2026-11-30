package aftool

import (
	"fmt"
	"math"
	"slices"
	"sync"
	"testing"
	"unicode/utf8"
)

func TestHashIDFDocsFraming(t *testing.T) {
	a := HashIDFDocs([]IDFDoc{{Name: "ab", Description: "c"}})
	b := HashIDFDocs([]IDFDoc{{Name: "a", Description: "bc"}})
	if a == b {
		t.Fatalf("HashIDFDocs collided across field boundary")
	}
}

func TestIDFIndexSearchAndCache(t *testing.T) {
	docs := []IDFDoc{
		{Name: "github__list_issues", Description: "List issues in a GitHub repository"},
		{Name: "github__create_pull_request", Description: "Open a new pull request"},
		{Name: "tripit__get_itinerary", Description: "Retrieve upcoming flight itinerary and boarding details"},
		{Name: "slack__post_message", Description: "Send a message to a Slack channel"},
	}

	cache := NewIDFIndexCache(2)
	idx1 := cache.GetOrBuild(docs)
	idx2 := cache.GetOrBuild(docs)
	if idx1 != idx2 {
		t.Fatalf("expected cache hit returning identical *IDFIndex pointer")
	}
	if idx1.Len() != len(docs) {
		t.Fatalf("Len = %d, want %d", idx1.Len(), len(docs))
	}

	// Exact name pins to top.
	exact := idx1.Search("slack__post_message", 3)
	if len(exact) == 0 || exact[0].Name != "slack__post_message" {
		t.Fatalf("exact Search = %+v, want slack__post_message first", exact)
	}

	// Stemming + IDF matches flight itinerary.
	flight := idx1.Search("checking my flights itinerary", 2)
	if len(flight) == 0 || flight[0].Name != "tripit__get_itinerary" {
		t.Fatalf("flight Search = %+v, want tripit__get_itinerary first", flight)
	}

	// Eviction keeps cache bounded.
	cache.GetOrBuild([]IDFDoc{{Name: "a", Description: "one"}})
	cache.GetOrBuild([]IDFDoc{{Name: "b", Description: "two"}})
	if cache.Len() != 2 {
		t.Fatalf("cache.Len() = %d, want 2", cache.Len())
	}

	// Concurrent reads + cache builds under -race.
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			idx := CachedIDFIndex(docs)
			_ = idx.Search("github pull requests", 3)
		}()
	}
	wg.Wait()
}

func TestPruneCatalogAndSafeHarbor(t *testing.T) {
	// Build a 70-tool catalog: 3 core tools, 25 github tools, 25 linear tools, 17 travel/slack tools.
	docs := []IDFDoc{
		{Name: "search_memories", Description: "Search user memories"},
		{Name: "save_memory", Description: "Save a new memory"},
		{Name: "search_web", Description: "Search the web"},
	}
	for i := range 25 {
		docs = append(docs, IDFDoc{
			Name:        fmt.Sprintf("github__tool_%02d", i),
			Description: fmt.Sprintf("GitHub operation %02d for repository management", i),
		})
	}
	for i := range 25 {
		docs = append(docs, IDFDoc{
			Name:        fmt.Sprintf("linear__tool_%02d", i),
			Description: fmt.Sprintf("Linear issue tracking operation %02d", i),
		})
	}
	docs = append(docs, IDFDoc{
		Name:        "tripit__flight_itinerary",
		Description: "TripIt: Look up upcoming flight itinerary and departure gate",
	})
	for i := range 16 {
		docs = append(docs, IDFDoc{
			Name:        fmt.Sprintf("SLACK_ACTION_%02d", i),
			Description: fmt.Sprintf("[Slack] Workspace messaging action %02d", i),
		})
	}

	// Small catalog (<= 48) passes through untouched.
	small := PruneCatalog(docs[:20], PruneConfig{Query: "check github"})
	if small.Pruned || small.AfterCount != 20 {
		t.Fatalf("small catalog pruned unexpectedly: %+v", small)
	}

	coreSet := map[string]bool{"search_memories": true, "save_memory": true, "search_web": true}
	res := PruneCatalog(docs, PruneConfig{
		Query: "check my GitHub pull requests and flight itinerary",
		Keep:  func(_ int, d IDFDoc) bool { return coreSet[d.Name] },
		UsedNames: map[string]bool{
			"linear__tool_00": true,
		},
	})
	if !res.Pruned {
		t.Fatalf("expected large catalog to prune")
	}
	if !slices.Contains(res.MentionedApps, "github") {
		t.Fatalf("MentionedApps = %v, want github", res.MentionedApps)
	}
	if !slices.Contains(res.SafeHarborTools, "tripit__flight_itinerary") {
		t.Fatalf("SafeHarborTools = %v, want tripit__flight_itinerary", res.SafeHarborTools)
	}

	keptNames := make(map[string]bool, len(res.KeepIndices))
	githubCount := 0
	for i, idx := range res.KeepIndices {
		if i > 0 && res.KeepIndices[i-1] >= idx {
			t.Fatalf("KeepIndices not strictly ascending: %v", res.KeepIndices)
		}
		name := docs[idx].Name
		keptNames[name] = true
		if len(name) >= 8 && name[:8] == "github__" {
			githubCount++
		}
	}
	for name := range coreSet {
		if !keptNames[name] {
			t.Fatalf("core tool %q dropped", name)
		}
	}
	if !keptNames["linear__tool_00"] {
		t.Fatalf("already-used tool linear__tool_00 dropped")
	}
	// Named family cap keeps 12 github tools; global safe harbor (top 3) may
	// recover additional excluded github matches alongside tripit__flight_itinerary.
	safeHarborGithub := 0
	for _, name := range res.SafeHarborTools {
		if len(name) >= 8 && name[:8] == "github__" {
			safeHarborGithub++
		}
	}
	if githubCount != DefaultNamedFamilyCap+safeHarborGithub {
		t.Fatalf("githubCount = %d, want %d (family cap %d + safe harbor %d)", githubCount, DefaultNamedFamilyCap+safeHarborGithub, DefaultNamedFamilyCap, safeHarborGithub)
	}
	if len(res.SafeHarborTools) != DefaultSafeHarborTopK {
		t.Fatalf("len(SafeHarborTools) = %d, want %d", len(res.SafeHarborTools), DefaultSafeHarborTopK)
	}
	if keptNames["linear__tool_05"] {
		t.Fatalf("unmentioned linear__tool_05 should have been pruned")
	}
}

func TestInferExternalApp(t *testing.T) {
	if app, ok := InferExternalApp("github__list_issues", "List issues"); !ok || app.Key != "github" {
		t.Fatalf("MCP prefix = (%+v, %v)", app, ok)
	}
	if app, ok := InferExternalApp("JIRA_SEARCH_ISSUES", "[Jira] Search"); !ok || app.Key != "jira" {
		t.Fatalf("uppercase prefix = (%+v, %v)", app, ok)
	}
	if app, ok := InferExternalApp("list_events", "Google Calendar: List events"); !ok || app.Key != "google_calendar" {
		t.Fatalf("colon frame = (%+v, %v)", app, ok)
	}
	if _, ok := InferExternalApp("search_memories", "Note: searches user notes"); ok {
		t.Fatalf("generic Note: prefix must not classify as external app")
	}
	// Both naming conventions must produce the same canonical family key.
	mcpApp, ok1 := InferExternalApp("gcal__list_events", "[Google Calendar] List events")
	upperApp, ok2 := InferExternalApp("GCAL_CREATE_EVENT", "[Google Calendar] Create event")
	if !ok1 || !ok2 || mcpApp.Key != upperApp.Key {
		t.Fatalf("family key mismatch across conventions: mcp=%+v upper=%+v", mcpApp, upperApp)
	}
}

func TestIDFEdgeCasesAndStemming(t *testing.T) {
	// Zero-value cache must be usable without panicking.
	var zeroCache IDFIndexCache
	if zeroCache.Len() != 0 {
		t.Fatalf("zeroCache.Len() = %d, want 0", zeroCache.Len())
	}
	docs := []IDFDoc{{Name: "creating_issue", Description: "creating an issue"}}
	idx := zeroCache.GetOrBuild(docs)
	if zeroCache.Len() != 1 {
		t.Fatalf("zeroCache.Len() after insert = %d, want 1", zeroCache.Len())
	}
	// k=math.MaxInt must not overflow capacity calculation.
	if res := idx.Search("creates issues", math.MaxInt); len(res) != 1 {
		t.Fatalf("Search(creates issues, MaxInt) = %+v, want 1 match (trailing-e stemming)", res)
	}

	// Non-ASCII stem must remain valid UTF-8 and match base token.
	uniDocs := []IDFDoc{{Name: "toolက", Description: "unicode toolက"}}
	uniIdx := BuildIDFIndex(uniDocs)
	stemmed := stemIDFToken("toolကing")
	if !utf8.ValidString(stemmed) {
		t.Fatalf("stemIDFToken produced invalid UTF-8: %q", stemmed)
	}
	if res := uniIdx.Search("toolကing", 2); len(res) != 1 {
		t.Fatalf("unicode stem Search = %+v, want 1 match", res)
	}

	// Blank MentionedSlugs with empty Query must not engage pruning.
	var extDocs []IDFDoc
	for i := range 60 {
		extDocs = append(extDocs, IDFDoc{Name: fmt.Sprintf("github__t%02d", i), Description: "GitHub tool"})
	}
	blankRes := PruneCatalog(extDocs, PruneConfig{MentionedSlugs: []string{"   "}})
	if blankRes.Pruned || blankRes.AfterCount != len(extDocs) {
		t.Fatalf("blank MentionedSlugs unexpectedly pruned catalog: %+v", blankRes)
	}

	// Custom InferApp returning only Key (empty Aliases) must match MentionedSlugs.
	customRes := PruneCatalog(extDocs, PruneConfig{
		MentionedSlugs: []string{"GitHub"},
		InferApp: func(_ int, _ IDFDoc) (ExternalApp, bool) {
			return ExternalApp{Key: "github", External: true}, true
		},
	})
	if !slices.Contains(customRes.MentionedApps, "github") || customRes.AfterCount == 0 {
		t.Fatalf("custom InferApp key alias failed to match MentionedSlugs: %+v", customRes)
	}

	// Single-char app aliases require explicit MentionedSlugs (not free-text query) to avoid false positives.
	xAliases := map[string]struct{}{"x": {}}
	if AppIsMentioned(" use x ", nil, xAliases) {
		t.Fatalf("single-char alias should not match free-text query")
	}
	if !AppIsMentioned(" ", map[string]struct{}{"x": {}}, xAliases) {
		t.Fatalf("single-char alias should match explicitSlugs")
	}
}
