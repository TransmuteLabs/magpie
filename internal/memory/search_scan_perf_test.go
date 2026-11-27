package memory

import (
	"fmt"
	"os"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestMemorySearchFieldBoundaryParity(t *testing.T) {
	cjkBoundary := &Memory{
		ID:      "cjk-boundary",
		Text:    "前世",
		Why:     "界后世",
		Tags:    []string{"界", "世", "界"},
		Kind:    Fact,
		Scope:   Global,
		Updated: time.Unix(10, 0),
	}
	asciiBoundary := &Memory{
		ID:      "ascii-boundary",
		Text:    "alpha",
		Why:     "beta",
		Tags:    []string{"gamma", "delta"},
		Kind:    Rule,
		Scope:   Global,
		Updated: time.Unix(11, 0),
	}
	longWordA := strings.Repeat("a", 80)
	longWordB := strings.Repeat("b", 96)
	longWord := &Memory{
		ID:      "long-word",
		Text:    longWordA + " " + longWordB,
		Tags:    []string{"longword"},
		Kind:    Fact,
		Scope:   Global,
		Updated: time.Unix(12, 0),
	}
	afterLong := &Memory{
		ID:      "after-long",
		Text:    "afterlong",
		Tags:    []string{"shorttag"},
		Kind:    Rule,
		Scope:   Global,
		Updated: time.Unix(13, 0),
	}
	pool := []*Memory{cjkBoundary, asciiBoundary, longWord, afterLong}

	for _, query := range []string{"alphabeta", "betagamma", "gammadelta", "deltarule"} {
		if hits := wordHits(pool, query); len(hits) != 0 {
			t.Fatalf("cross-field query %q matched %+v, want 0 hits", query, hits)
		}
	}
	// Words("世界") expands to ["世", "世界", "界"], so cross-field CJK only matches
	// the two singletons (1.33) and must not gain the adjacent bigram score (3.41).
	cjkPair := &Memory{
		ID:      "cjk-pair",
		Text:    "前",
		Why:     "世界后",
		Kind:    Fact,
		Scope:   Global,
		Updated: time.Unix(9, 0),
	}
	cjkHits := wordHits([]*Memory{cjkBoundary, cjkPair}, "世界")
	if len(cjkHits) != 2 || cjkHits[0].ID != "cjk-pair" || cjkHits[0].Score != 3.41 || cjkHits[1].ID != "cjk-boundary" || cjkHits[1].Score != 1.33 {
		t.Fatalf("CJK cross-field query got %+v, want cjk-pair=3.41 then cjk-boundary=1.33", cjkHits)
	}
	for _, tc := range []struct {
		query string
		want  string
	}{
		{"世", "cjk-boundary"},
		{"前世", "cjk-boundary"},
		{"界后", "cjk-boundary"},
		{"alpha", "ascii-boundary"},
		{"beta", "ascii-boundary"},
		{"gamma", "ascii-boundary"},
		{"delta", "ascii-boundary"},
		{longWordB, "long-word"},
		{"longword", "long-word"},
		{"afterlong", "after-long"},
		{"shorttag", "after-long"},
	} {
		hits := wordHits(pool, tc.query)
		if len(hits) != 1 || hits[0].ID != tc.want {
			t.Fatalf("query %q got %+v, want single hit %q", tc.query, hits, tc.want)
		}
	}

	// Repeated term across Text, Why, and Tags (including empty tag) counts once per record.
	dup := &Memory{
		ID:      "dup",
		Text:    "echo",
		Why:     "echo",
		Tags:    []string{"", "echo", "echo"},
		Kind:    Fact,
		Scope:   Global,
		Updated: time.Unix(20, 0),
	}
	single := &Memory{
		ID:      "single",
		Text:    "echo",
		Kind:    Fact,
		Scope:   Global,
		Updated: time.Unix(19, 0),
	}
	dupHits := wordHits([]*Memory{dup, single}, "echo")
	if len(dupHits) != 2 || dupHits[0].ID != "dup" || dupHits[1].ID != "single" || dupHits[0].Score != dupHits[1].Score {
		t.Fatalf("deduplicated field score mismatch: %+v", dupHits)
	}

	// Ordinary store Rank and Search preserve field parity and use accounting.
	fresh(t)
	first := save(t, "Deploy uses bluequartz", Rule, Global, "ops", "gateway")
	second := save(t, "Unrelated note", Fact, Global, "ops")
	ranked, err := Rank(Query{Text: "bluequartz gateway"})
	if err != nil || len(ranked) != 1 || ranked[0].ID != first.ID {
		t.Fatalf("Rank got %+v, %v", ranked, err)
	}
	if got := get(t, first.ID); got.Uses != 0 {
		t.Fatalf("Rank incremented Uses to %d, want 0", got.Uses)
	}
	searched, err := Search(Query{Text: "bluequartz gateway"})
	if err != nil || !slices.EqualFunc(ranked, searched, func(a, b Hit) bool {
		return a.ID == b.ID && a.Score == b.Score && a.Text == b.Text
	}) {
		t.Fatalf("Search %+v differed from Rank %+v (err=%v)", searched, ranked, err)
	}
	if got := get(t, first.ID); got.Uses != 1 {
		t.Fatalf("Search recorded %d uses, want 1", got.Uses)
	}
	if got := get(t, second.ID); got.Uses != 0 {
		t.Fatalf("Search touched unmatched record: %d uses", got.Uses)
	}
}

func TestMemoryRankAvoidsPerRecordScanCopies(t *testing.T) {
	const (
		recordCount = 256
		hitEvery    = 32
		hitCount    = recordCount / hitEvery
		wordRuns    = 8
		rankRuns    = 8
	)
	unmatchedCount := recordCount - hitCount
	longBody := strings.Repeat("release validation and local routing ", 48)
	longWhy := strings.Repeat("routing audit context ", 40)

	buildPool := func(long bool) []*Memory {
		pool := make([]*Memory, recordCount)
		for i := range recordCount {
			text := fmt.Sprintf("short routing note %03d", i)
			why := "ops"
			if i%hitEvery == 0 {
				text = fmt.Sprintf("bluequartz hit %03d", i)
			} else if long {
				text = fmt.Sprintf("note %03d %s", i, longBody)
				why = longWhy
			}
			pool[i] = &Memory{
				ID:      fmt.Sprintf("mem-%03d", i),
				Text:    text,
				Why:     why,
				Tags:    []string{"ops", "gateway"},
				Kind:    Rule,
				Scope:   Global,
				Status:  Active,
				Updated: time.Unix(int64(1000+i), 0),
			}
		}
		return pool
	}

	measureWordHits := func(pool []*Memory) (bytesPerRun, allocsPerRun uint64) {
		if warm := wordHits(pool, "bluequartz"); len(warm) != hitCount {
			t.Fatalf("wordHits warm got %d hits, want %d", len(warm), hitCount)
		}
		runtime.GC()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		for range wordRuns {
			if hits := wordHits(pool, "bluequartz"); len(hits) != hitCount {
				t.Fatalf("wordHits got %d hits, want %d", len(hits), hitCount)
			}
		}
		runtime.ReadMemStats(&after)
		return (after.TotalAlloc - before.TotalAlloc) / wordRuns, (after.Mallocs - before.Mallocs) / wordRuns
	}

	shortBytes, shortAllocs := measureWordHits(buildPool(false))
	longBytes, longAllocs := measureWordHits(buildPool(true))
	t.Logf("memory wordHits: short_bytes=%d long_bytes=%d short_allocs=%d long_allocs=%d records=%d",
		shortBytes, longBytes, shortAllocs, longAllocs, recordCount)

	if longBytes > shortBytes+64*1024 {
		t.Errorf("wordHits copies record text per search: %d extra B/run for %d long records (short=%d long=%d)",
			longBytes-shortBytes, unmatchedCount, shortBytes, longBytes)
	}
	if shortAllocs > uint64(recordCount) || longAllocs > uint64(recordCount) {
		t.Errorf("wordHits allocates per record: short=%d long=%d allocs/run for %d records (limit %d)",
			shortAllocs, longAllocs, recordCount, recordCount)
	}

	measureStoreRank := func(long bool) (bytesPerRun, allocsPerRun uint64) {
		fresh(t)
		if err := os.MkdirAll(Dir(), 0o700); err != nil {
			t.Fatal(err)
		}
		for i := range recordCount {
			id := fmt.Sprintf("fixture-%03d", i)
			text := fmt.Sprintf("short routing note %03d", i)
			why := "ops"
			if i%hitEvery == 0 {
				text = fmt.Sprintf("bluequartz hit %03d", i)
			} else if long {
				text = fmt.Sprintf("note %03d %s", i, longBody)
				why = longWhy
			}
			content := fmt.Sprintf(`---
kind: rule
scope: global
status: active
tags: [ops, gateway]
why: %q
created: "2026-11-01T10:00:00Z"
updated: "2026-11-01T10:00:00Z"
---

%s
`, why, text)
			if err := os.WriteFile(mdOf(id), []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		// Verify every fixture file decoded cleanly and populate parsedMemories.
		all, err := Rank(Query{Limit: recordCount + 1})
		if err != nil || len(all) != recordCount {
			t.Fatalf("Rank warm-all got %d records, want %d (err=%v)", len(all), recordCount, err)
		}
		query := Query{Text: "bluequartz", Limit: hitCount + 1}
		warm, err := Rank(query)
		if err != nil || len(warm) != hitCount {
			t.Fatalf("Rank warm query got %d hits, want %d (err=%v)", len(warm), hitCount, err)
		}
		runtime.GC()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		for range rankRuns {
			hits, err := Rank(query)
			if err != nil || len(hits) != hitCount {
				t.Fatalf("Rank got %d hits, want %d (err=%v)", len(hits), hitCount, err)
			}
		}
		runtime.ReadMemStats(&after)
		if long {
			searched, err := Search(query)
			if err != nil || len(searched) != hitCount {
				t.Fatalf("Search on long store got %d hits, want %d (err=%v)", len(searched), hitCount, err)
			}
			if got := get(t, searched[0].ID); got.Uses != 1 {
				t.Fatalf("Search on long store recorded %d uses, want 1", got.Uses)
			}
		}
		return (after.TotalAlloc - before.TotalAlloc) / rankRuns, (after.Mallocs - before.Mallocs) / rankRuns
	}

	shortRankBytes, shortRankAllocs := measureStoreRank(false)
	longRankBytes, longRankAllocs := measureStoreRank(true)
	t.Logf("memory Rank: short_bytes=%d long_bytes=%d short_allocs=%d long_allocs=%d records=%d",
		shortRankBytes, longRankBytes, shortRankAllocs, longRankAllocs, recordCount)

	if longRankBytes > shortRankBytes+128*1024 {
		t.Errorf("Rank copies record text per search: %d extra B/run for %d long files (short=%d long=%d)",
			longRankBytes-shortRankBytes, unmatchedCount, shortRankBytes, longRankBytes)
	}
}
