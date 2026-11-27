package usage

import (
	"fmt"
	"maps"
	"path/filepath"
	"testing"
	"time"

	"github.com/yetone/magpie/internal/sessions"
)

// A chunk's Codex ids are read once while its serial stands: a poll that
// folds the same session files again reads none of them, and folds them
// the same. A chunk made again (a live session's) is read again.
func TestFoldReadsAChunksIDsOnce(t *testing.T) {
	now := time.Date(2026, 10, 27, 12, 0, 0, 0, time.UTC)
	chunk := func(ids ...string) *rowChunk {
		c := &rowChunk{}
		for i, id := range ids {
			c.add(Row{Record: Record{Time: now.Add(-time.Duration(i) * time.Minute), Agent: "codex", Model: "native-model", Input: 80, Output: 8,
				Session: "native-session", ResponseID: id}, Source: "log"}, "", int64(i), false)
		}
		for i := range 200 { // enough for the archive to be smaller than the rows
			c.add(Row{Record: Record{Time: now.Add(-time.Hour), Agent: "claude", Model: "m", Session: "s", ResponseID: fmt.Sprint("other-", i)}}, "", int64(len(ids)+i), false)
		}
		packed := c.pack()
		if len(packed.Archive) == 0 {
			t.Fatal("the chunk wasn't packed")
		}
		packed.serial = nextChunkSerial()
		return packed
	}
	a, b := chunk("resp-1", "resp-2"), chunk("resp-1", "resp-3")
	var read []*rowChunk
	foldHashing = func(c *rowChunk) { read = append(read, c) }
	t.Cleanup(func() { foldHashing = nil })

	first := refMap(foldCodexRows([]*rowChunk{a, b}))
	if len(read) != 2 || len(first) != 1 || !first[rowRef{b, 0}] {
		t.Fatalf("first fold read %d chunks, skipped %v; want both read and b's resp-1 skipped", len(read), first)
	}
	read = nil
	again := refMap(foldCodexRows([]*rowChunk{a, b}))
	if len(read) != 0 {
		t.Fatalf("a fold of the same chunks read %d of them again", len(read))
	}
	if !maps.Equal(first, again) {
		t.Fatalf("the same chunks folded %v, then %v", first, again)
	}

	read = nil
	live := chunk("resp-1", "resp-4")
	folded := refMap(foldCodexRows([]*rowChunk{a, live}))
	if len(read) != 1 || read[0] != live {
		t.Fatalf("a chunk made again wasn't the one read: %d read", len(read))
	}
	if len(folded) != 1 || !folded[rowRef{live, 0}] {
		t.Fatalf("the live chunk's copy of a's call = %v", folded)
	}
}

func packedCodexFoldChunk(t *testing.T, now time.Time, ids ...string) *rowChunk {
	t.Helper()
	c := &rowChunk{}
	for i, id := range ids {
		c.add(Row{Record: Record{Time: now.Add(-time.Duration(i) * time.Minute), Agent: "codex", Model: "native-model", Input: 80, Output: 8,
			Session: "native-session", ResponseID: id}, Source: "log"}, "", int64(i), false)
	}
	for i := range 200 { // enough for the archive to be smaller than the rows
		c.add(Row{Record: Record{Time: now.Add(-time.Hour), Agent: "claude", Model: "m", Session: "s", ResponseID: fmt.Sprint("other-", i)}}, "", int64(len(ids)+i), false)
	}
	packed := c.pack()
	if len(packed.Archive) == 0 {
		t.Fatal("the chunk wasn't packed")
	}
	packed.serial = nextChunkSerial()
	return packed
}

func foldIDsCount() int {
	foldIDs.Lock()
	defer foldIDs.Unlock()
	return len(foldIDs.by)
}

// Codex fold ids share derivedIdle with the other per-chunk caches: kept while
// read within derivedIdle, dropped when idle or on ForgetPages, and read again
// with the same fold result on reopen.
func TestFoldIDsLetGoWhenIdleAndOnForgetPages(t *testing.T) {
	now := time.Date(2026, 10, 27, 12, 0, 0, 0, time.UTC)
	a := packedCodexFoldChunk(t, now, "resp-1", "resp-2")
	b := packedCodexFoldChunk(t, now, "resp-1", "resp-3")
	var read []*rowChunk
	foldHashing = func(c *rowChunk) { read = append(read, c) }
	t.Cleanup(func() { foldHashing = nil })
	ForgetPages()
	derivedKept.off = false
	derivedKept.armed.Store(false)
	t.Cleanup(func() {
		derivedKept.off = true
		ForgetPages()
		derivedKept.armed.Store(false)
	})

	first := refMap(foldCodexRows([]*rowChunk{a, b}))
	if len(read) != 2 || len(first) != 1 || !first[rowRef{b, 0}] {
		t.Fatalf("first fold read %d chunks, skipped %v; want both read and b's resp-1 skipped", len(read), first)
	}
	if kept := foldIDsCount(); kept != 2 {
		t.Fatalf("after first fold: %d foldIDs kept, want 2", kept)
	}
	if !derivedKept.armed.Load() {
		t.Fatal("first fold did not arm derived idle check")
	}

	derivedIdleCheck() // read just now: kept
	read = nil
	if again := refMap(foldCodexRows([]*rowChunk{a, b})); len(read) != 0 || !maps.Equal(again, first) {
		t.Fatalf("read within derivedIdle hashed %d chunks, folded %v; want 0, %v", len(read), again, first)
	}
	if kept := foldIDsCount(); kept != 2 {
		t.Fatalf("after warm read within derivedIdle: %d foldIDs kept, want 2", kept)
	}

	derivedKept.last.Store(time.Now().Add(-2 * derivedIdle).UnixNano())
	derivedIdleCheck()
	if kept := foldIDsCount(); kept != 0 {
		t.Fatalf("after idle check: %d foldIDs kept, want 0", kept)
	}
	if derivedKept.armed.Load() {
		t.Fatal("still armed after idle let-go with no read since")
	}

	read = nil
	afterIdle := refMap(foldCodexRows([]*rowChunk{a, b}))
	if len(read) != 2 || !maps.Equal(afterIdle, first) {
		t.Fatalf("reopen after idle hashed %d chunks, folded %v; want 2, %v", len(read), afterIdle, first)
	}
	if kept := foldIDsCount(); kept != 2 {
		t.Fatalf("after idle reopen: %d foldIDs kept, want 2", kept)
	}
	if !derivedKept.armed.Load() {
		t.Fatal("reopen after idle did not arm derived idle check again")
	}

	if !ForgetPages() {
		t.Fatal("ForgetPages reported nothing dropped with foldIDs kept")
	}
	if kept := foldIDsCount(); kept != 0 {
		t.Fatalf("after ForgetPages: %d foldIDs kept, want 0", kept)
	}
	if ForgetPages() {
		t.Fatal("second ForgetPages reported entries dropped after foldIDs cleared")
	}

	read = nil
	afterForget := refMap(foldCodexRows([]*rowChunk{a, b}))
	if len(read) != 2 || !maps.Equal(afterForget, first) {
		t.Fatalf("reopen after ForgetPages hashed %d chunks, folded %v; want 2, %v", len(read), afterForget, first)
	}
	if kept := foldIDsCount(); kept != 2 {
		t.Fatalf("after ForgetPages reopen: %d foldIDs kept, want 2", kept)
	}
	read = nil
	if cached := refMap(foldCodexRows([]*rowChunk{a, b})); len(read) != 0 || !maps.Equal(cached, first) {
		t.Fatalf("repeat fold after reopen hashed %d chunks, folded %v; want 0, %v", len(read), cached, first)
	}
}

// Opening the Requests page caches Codex fold ids for its rollout chunks;
// ForgetPages drops them at once. Reopening can reuse the finished page
// and returns the same counts without retaining the fold ids again.
func TestFoldIDsForgetPagesAndReopen(t *testing.T) {
	pageHome(t)
	now := holdClock(t, time.Date(2026, 9, 30, 12, 0, 0, 0, time.UTC))
	ForgetPages()
	t.Cleanup(func() { ForgetPages() })

	dir := filepath.Join(sessions.CodexDir(), "sessions", "2026", "09", "30")
	at := now.Add(-time.Hour)
	writeCodexCall(t, filepath.Join(dir, "rollout-2026-09-30T10-00-00-main-a.jsonl"), "main-a", "main-a", `"vscode"`, "resp-1", "m", "low", at, 20, 3)
	writeCodexCall(t, filepath.Join(dir, "rollout-2026-09-30T10-01-00-main-b.jsonl"), "main-a", "main-a", `"vscode"`, "resp-1", "m", "low", at, 20, 3)
	writeCodexCall(t, filepath.Join(dir, "rollout-2026-09-30T10-02-00-main-c.jsonl"), "main-c", "main-c", `"vscode"`, "resp-2", "m", "low", now.Add(-30*time.Minute), 40, 6)

	first := QueryPage(All, Filter{}, 0, 100)
	if first.Total != 2 || first.Sum.Input != 60 || first.Sum.Output != 9 {
		t.Fatalf("first QueryPage = total %d input %d output %d; want 2, 60, 9", first.Total, first.Sum.Input, first.Sum.Output)
	}
	if kept := foldIDsCount(); kept != 3 {
		t.Fatalf("after first QueryPage: %d foldIDs kept, want 3", kept)
	}

	if !ForgetPages() {
		t.Fatal("ForgetPages reported nothing dropped after QueryPage")
	}
	if kept := foldIDsCount(); kept != 0 {
		t.Fatalf("after ForgetPages: %d foldIDs kept, want 0", kept)
	}

	reopen := QueryPage(All, Filter{}, 0, 100)
	if reopen.Total != 2 || reopen.Sum.Input != 60 || reopen.Sum.Output != 9 {
		t.Fatalf("reopened QueryPage = total %d input %d output %d; want 2, 60, 9", reopen.Total, reopen.Sum.Input, reopen.Sum.Output)
	}
	if kept := foldIDsCount(); kept != 0 {
		t.Fatalf("after reopening the cached QueryPage: %d foldIDs kept, want 0", kept)
	}
}

// If ForgetPages or derivedIdleCheck clears foldIDs while chunkIDs has dropped
// foldIDs.Lock to unpack chunks, the in-flight fold still returns the right
// folded set and does not republish pre-clear entries into foldIDs.by.
func TestFoldIDsClearDuringReadDoesNotRepublish(t *testing.T) {
	now := time.Date(2026, 10, 27, 12, 0, 0, 0, time.UTC)

	t.Run("forget pages during warm miss", func(t *testing.T) {
		a := packedCodexFoldChunk(t, now, "resp-1", "resp-2")
		b := packedCodexFoldChunk(t, now, "resp-1", "resp-3")
		ForgetPages()
		derivedKept.off = false
		derivedKept.armed.Store(false)
		t.Cleanup(func() {
			foldHashing = nil
			derivedKept.off = true
			ForgetPages()
			derivedKept.armed.Store(false)
		})

		foldCodexRows([]*rowChunk{a})
		if kept := foldIDsCount(); kept != 1 {
			t.Fatalf("after warming a: %d foldIDs kept, want 1", kept)
		}

		cleared := false
		dropped := false
		foldHashing = func(c *rowChunk) {
			if c == b && !cleared {
				cleared = true
				dropped = ForgetPages()
			}
		}
		got := refMap(foldCodexRows([]*rowChunk{a, b}))
		if !cleared || !dropped {
			t.Fatalf("expected ForgetPages during read of b: cleared=%v dropped=%v", cleared, dropped)
		}
		if len(got) != 1 || !got[rowRef{b, 0}] {
			t.Fatalf("in-flight fold = %v; want b's resp-1 skipped", got)
		}
		if kept := foldIDsCount(); kept != 0 {
			t.Fatalf("after ForgetPages during read: %d foldIDs republished, want 0", kept)
		}

		var read []*rowChunk
		foldHashing = func(c *rowChunk) { read = append(read, c) }
		reopen := refMap(foldCodexRows([]*rowChunk{a, b}))
		if len(read) != 2 || !maps.Equal(reopen, got) {
			t.Fatalf("reopen after raced ForgetPages hashed %d chunks, folded %v; want 2, %v", len(read), reopen, got)
		}
		if kept := foldIDsCount(); kept != 2 {
			t.Fatalf("after reopen: %d foldIDs kept, want 2", kept)
		}
	})

	t.Run("forget pages during cold read", func(t *testing.T) {
		a := packedCodexFoldChunk(t, now, "resp-1", "resp-2")
		b := packedCodexFoldChunk(t, now, "resp-1", "resp-3")
		ForgetPages()
		derivedKept.off = false
		derivedKept.armed.Store(false)
		t.Cleanup(func() {
			foldHashing = nil
			derivedKept.off = true
			ForgetPages()
			derivedKept.armed.Store(false)
		})

		cleared := false
		foldHashing = func(c *rowChunk) {
			if c == a && !cleared {
				cleared = true
				ForgetPages()
			}
		}
		got := refMap(foldCodexRows([]*rowChunk{a, b}))
		if !cleared {
			t.Fatal("expected ForgetPages during cold read of a")
		}
		if len(got) != 1 || !got[rowRef{b, 0}] {
			t.Fatalf("in-flight cold fold = %v; want b's resp-1 skipped", got)
		}
		if kept := foldIDsCount(); kept != 0 {
			t.Fatalf("after ForgetPages during cold read: %d foldIDs republished, want 0", kept)
		}
	})

	t.Run("idle drop during read", func(t *testing.T) {
		a := packedCodexFoldChunk(t, now, "resp-1", "resp-2")
		b := packedCodexFoldChunk(t, now, "resp-1", "resp-3")
		ForgetPages()
		derivedKept.off = false
		derivedKept.armed.Store(false)
		t.Cleanup(func() {
			foldHashing = nil
			derivedKept.off = true
			ForgetPages()
			derivedKept.armed.Store(false)
		})

		foldCodexRows([]*rowChunk{a})
		if kept := foldIDsCount(); kept != 1 || !derivedKept.armed.Load() {
			t.Fatalf("after warming a: kept=%d armed=%v; want 1, true", kept, derivedKept.armed.Load())
		}

		cleared := false
		foldHashing = func(c *rowChunk) {
			if c == b && !cleared {
				cleared = true
				derivedKept.last.Store(time.Now().Add(-2 * derivedIdle).UnixNano())
				derivedIdleCheck()
			}
		}
		got := refMap(foldCodexRows([]*rowChunk{a, b}))
		if !cleared {
			t.Fatal("expected derivedIdleCheck during read of b")
		}
		if len(got) != 1 || !got[rowRef{b, 0}] {
			t.Fatalf("in-flight fold during idle drop = %v; want b's resp-1 skipped", got)
		}
		if kept := foldIDsCount(); kept != 0 {
			t.Fatalf("after idle drop during read: %d foldIDs republished, want 0", kept)
		}
		if derivedKept.armed.Load() {
			t.Fatal("idle timer still armed after idle drop during read with no subsequent publish")
		}

		var read []*rowChunk
		foldHashing = func(c *rowChunk) { read = append(read, c) }
		reopen := refMap(foldCodexRows([]*rowChunk{a, b}))
		if len(read) != 2 || !maps.Equal(reopen, got) {
			t.Fatalf("reopen after raced idle drop hashed %d chunks, folded %v; want 2, %v", len(read), reopen, got)
		}
		if kept := foldIDsCount(); kept != 2 || !derivedKept.armed.Load() {
			t.Fatalf("after reopen: kept=%d armed=%v; want 2, true", kept, derivedKept.armed.Load())
		}
	})
}
