package usage

import (
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/yetone/magpie/internal/provider"
)

// The gateway's sessions of all time, counted on from the full blocks
// counted before, are the sessions counted afresh, to the last bit of
// every cost: as calls come in over a block's edge, when a zone moves
// every day, and when the log is written over.
func TestGatewaySessionsCountedOnAreCountedAfresh(t *testing.T) {
	pageHome(t)
	now := holdClock(t, time.Date(2026, 9, 30, 12, 0, 0, 0, time.Local))
	writeFoldLog(t, now, 3*logBlockRows+100)
	check := func(step string) {
		t.Helper()
		got := gatewayProjection().sessions
		want, _ := buildGatewaySessions(readLogSnapshot(), time.Time{}, nil, provider.UsageAlias())
		if len(got) == 0 {
			t.Fatalf("%s: no sessions", step)
		}
		if len(got) != len(want) {
			t.Fatalf("%s: counted on %d sessions, afresh %d", step, len(got), len(want))
		}
		for i := range want {
			if !reflect.DeepEqual(got[i], want[i]) {
				t.Fatalf("%s: session %d counted on\n%+v\nafresh\n%+v", step, i, got[i], want[i])
			}
		}
	}
	check("first")
	before := gatewayFolds
	for i := 0; i < logBlockRows+50; i++ {
		r := foldRecord(now, i)
		r.Time = now.Add(-time.Duration(i) * time.Second)
		Append(r)
		if i == 0 || i == 600 {
			check(fmt.Sprint("appended ", i+1))
		}
	}
	check("appended a block")
	if gatewayFolds-before < 2 {
		t.Fatalf("only %d projections counted on from what they had counted", gatewayFolds-before)
	}
	Append(Record{Time: now, Agent: "codex", Session: "new", Provider: "openai", Model: "m3", Input: 5, Status: 200})
	Append(Record{Time: now.Add(-40 * 24 * time.Hour), Agent: "codex", Session: "s0-0", Provider: "openai", Model: "m3", Input: 5, Status: 200})
	check("a new session, and an older call")
	zone := time.Local
	time.Local = time.FixedZone("far", 13*3600)
	t.Cleanup(func() { time.Local = zone })
	check("another zone")
	time.Local = zone
	writeFoldLog(t, now, 2*logBlockRows+7)
	check("written over")
}

// gatewayCache owns its own idle timestamp and scheduler state under
// gatewayCache.Lock(): busy Sessions reads do not pin Usage derived caches,
// busy Usage reads do not pin gatewayCache, an early timer revalidates
// lastUsed under gatewayCache.Lock() without dropping a fresh cache, ordinary
// ForgetPages drops only entry while preserving prefix and the armed timer for
// incremental reopen, and gatewayIdleCheck drops prefix at idle even when entry
// is already nil — all while leaving logIndex intact.
func TestGatewayCacheIndependentIdleAndForgetPages(t *testing.T) {
	pageHome(t)
	now := holdClock(t, time.Date(2026, 9, 30, 12, 0, 0, 0, time.Local))
	writeFoldLog(t, now, 2*logBlockRows+10)
	a := packedCodexFoldChunk(t, now, "resp-1", "resp-2")
	b := packedCodexFoldChunk(t, now, "resp-1", "resp-3")
	ForgetPages()
	derivedKept.off = false
	derivedKept.armed.Store(false)
	gatewayCache.Lock()
	gatewayCache.entry = nil
	gatewayCache.prefix = nil
	gatewayCache.idleOff = false
	gatewayCache.armed = false
	gatewayCache.Unlock()
	t.Cleanup(func() {
		derivedKept.off = true
		gatewayCache.Lock()
		gatewayCache.entry = nil
		gatewayCache.prefix = nil
		gatewayCache.idleOff = true
		gatewayCache.armed = false
		gatewayCache.Unlock()
		ForgetPages()
		derivedKept.armed.Store(false)
	})
	gatewayState := func() (entry, prefix, armed bool) {
		gatewayCache.Lock()
		defer gatewayCache.Unlock()
		return gatewayCache.entry != nil, gatewayCache.prefix != nil, gatewayCache.armed
	}
	foldsCount := func() int {
		gatewayCache.Lock()
		defer gatewayCache.Unlock()
		return gatewayFolds
	}
	indexState := func() (blocks int, reads int) {
		logIndex.Lock()
		defer logIndex.Unlock()
		if logIndex.snapshot != nil {
			blocks = len(logIndex.snapshot.blocks)
		}
		return blocks, logIndex.reads
	}

	first := GatewaySessions(time.Time{}, nil)
	if len(first) == 0 {
		t.Fatal("first GatewaySessions returned no sessions")
	}
	foldCodexRows([]*rowChunk{a, b})
	entry, prefix, armed := gatewayState()
	if !entry || !prefix || !armed {
		t.Fatalf("after first read: entry=%v prefix=%v armed=%v; want true, true, true", entry, prefix, armed)
	}
	if kept := foldIDsCount(); kept != 2 {
		t.Fatalf("after first fold: foldIDs=%d, want 2", kept)
	}
	if !derivedKept.armed.Load() {
		t.Fatal("expected derived idle check armed")
	}
	blocksBefore, readsBefore := indexState()
	buildsAfterFirst := gatewayBuilds.Load()

	// Early gatewayIdleCheck revalidates fresh lastUsed under gatewayCache.Lock() and keeps cache.
	gatewayIdleCheck()
	if entry, prefix, armed = gatewayState(); !entry || !prefix || !armed {
		t.Fatalf("early gatewayIdleCheck dropped fresh cache: entry=%v prefix=%v armed=%v", entry, prefix, armed)
	}

	// Busy Sessions (fresh gatewayCache.lastUsed) must not pin Usage derived caches.
	derivedKept.last.Store(time.Now().Add(-derivedIdle - time.Second).UnixNano())
	if again := GatewaySessions(time.Time{}, nil); !reflect.DeepEqual(again, first) || gatewayBuilds.Load() != buildsAfterFirst {
		t.Fatalf("warm GatewaySessions rebuilt=%d equal=%v", gatewayBuilds.Load()-buildsAfterFirst, reflect.DeepEqual(again, first))
	}
	derivedIdleCheck()
	if kept := foldIDsCount(); kept != 0 {
		t.Fatalf("busy Sessions pinned Usage foldIDs: kept=%d, want 0", kept)
	}
	if entry, prefix, _ = gatewayState(); !entry || !prefix {
		t.Fatalf("derivedIdleCheck cleared gatewayCache: entry=%v prefix=%v", entry, prefix)
	}

	// Busy Usage (fresh derivedKept.last) must not pin gatewayCache.
	foldCodexRows([]*rowChunk{a, b})
	if kept := foldIDsCount(); kept != 2 {
		t.Fatalf("after Usage repopulate: foldIDs=%d, want 2", kept)
	}
	gatewayCache.Lock()
	gatewayCache.lastUsed = time.Now().Add(-derivedIdle - time.Second)
	gatewayCache.Unlock()
	gatewayIdleCheck()
	if entry, prefix, armed = gatewayState(); entry || prefix || armed {
		t.Fatalf("busy Usage pinned gatewayCache: entry=%v prefix=%v armed=%v; want false, false, false", entry, prefix, armed)
	}
	if kept := foldIDsCount(); kept != 2 {
		t.Fatalf("gatewayIdleCheck cleared Usage foldIDs: kept=%d, want 2", kept)
	}
	if gotBlocks, gotReads := indexState(); gotBlocks != blocksBefore || gotReads != readsBefore {
		t.Fatalf("logIndex after gatewayIdleCheck = (%d blocks, %d reads), want (%d, %d)", gotBlocks, gotReads, blocksBefore, readsBefore)
	}

	// Reopen rebuilds equal projection without re-reading logIndex and keeps incremental prefix folds.
	reopened := GatewaySessions(time.Time{}, nil)
	if !reflect.DeepEqual(reopened, first) || gatewayBuilds.Load() != buildsAfterFirst+1 {
		t.Fatalf("reopen after gatewayIdleCheck: builds=%d equal=%v", gatewayBuilds.Load()-buildsAfterFirst, reflect.DeepEqual(reopened, first))
	}
	if gotBlocks, gotReads := indexState(); gotBlocks != blocksBefore || gotReads != readsBefore {
		t.Fatalf("reopen after gatewayIdleCheck re-read logIndex: (%d blocks, %d reads), want (%d, %d)", gotBlocks, gotReads, blocksBefore, readsBefore)
	}
	foldsBefore := foldsCount()
	Append(Record{Time: now, Agent: "codex", Session: "post-reopen", Provider: "openai", Model: "m", Input: 5, Status: 200})
	afterAppend := GatewaySessions(time.Time{}, nil)
	if gotFolds := foldsCount(); gotFolds <= foldsBefore {
		t.Fatalf("append after reopen did not fold onto rebuilt prefix: gatewayFolds=%d (was %d)", gotFolds, foldsBefore)
	}
	wantAppend, _ := buildGatewaySessions(readLogSnapshot(), time.Time{}, nil, provider.UsageAlias())
	if !reflect.DeepEqual(afterAppend, wantAppend) {
		t.Fatal("projection after reopen + append differs from fresh build")
	}
	blocksAfterAppend, readsAfterAppend := indexState()

	// Ordinary ForgetPages drops entry only, keeps prefix + armed timer, and clears Usage foldIDs.
	if !ForgetPages() {
		t.Fatal("ForgetPages reported nothing dropped with gatewayCache and foldIDs populated")
	}
	if entry, prefix, armed = gatewayState(); entry || !prefix || !armed {
		t.Fatalf("after ForgetPages: entry=%v prefix=%v armed=%v; want false, true, true", entry, prefix, armed)
	}
	if kept := foldIDsCount(); kept != 0 {
		t.Fatalf("after ForgetPages: foldIDs=%d, want 0", kept)
	}
	if ForgetPages() {
		t.Fatal("second ForgetPages reported entries dropped after entry and foldIDs cleared")
	}
	if gotBlocks, gotReads := indexState(); gotBlocks != blocksAfterAppend || gotReads != readsAfterAppend {
		t.Fatalf("logIndex after ForgetPages = (%d blocks, %d reads), want (%d, %d)", gotBlocks, gotReads, blocksAfterAppend, readsAfterAppend)
	}

	// Prompt reopen after ForgetPages folds incrementally from the kept prefix with no logIndex reread.
	foldsBeforeReopen := foldsCount()
	if afterForget := GatewaySessions(time.Time{}, nil); !reflect.DeepEqual(afterForget, afterAppend) {
		t.Fatal("reopen after ForgetPages differs from prior projection")
	}
	if gotFolds := foldsCount(); gotFolds <= foldsBeforeReopen {
		t.Fatalf("reopen after ForgetPages did not fold from kept prefix: gatewayFolds=%d (was %d)", gotFolds, foldsBeforeReopen)
	}
	if gotBlocks, gotReads := indexState(); gotBlocks != blocksAfterAppend || gotReads != readsAfterAppend {
		t.Fatalf("reopen after ForgetPages re-read logIndex: (%d blocks, %d reads), want (%d, %d)", gotBlocks, gotReads, blocksAfterAppend, readsAfterAppend)
	}

	// After page-away leaves entry=nil and prefix!=nil, idle expiry drops prefix too.
	if !ForgetPages() {
		t.Fatal("ForgetPages did not drop repopulated gatewayCache.entry")
	}
	if entry, prefix, armed = gatewayState(); entry || !prefix || !armed {
		t.Fatalf("before idle drop with entry=nil: entry=%v prefix=%v armed=%v; want false, true, true", entry, prefix, armed)
	}
	gatewayCache.Lock()
	gatewayCache.lastUsed = time.Now().Add(-derivedIdle - time.Second)
	gatewayCache.Unlock()
	gatewayIdleCheck()
	if entry, prefix, armed = gatewayState(); entry || prefix || armed {
		t.Fatalf("after idle drop with entry=nil: entry=%v prefix=%v armed=%v; want false, false, false", entry, prefix, armed)
	}
	foldsBeforeCold := foldsCount()
	if afterIdle := GatewaySessions(time.Time{}, nil); !reflect.DeepEqual(afterIdle, afterAppend) {
		t.Fatal("cold reopen after idle prefix drop differs from prior projection")
	}
	if gotFolds := foldsCount(); gotFolds != foldsBeforeCold {
		t.Fatalf("cold reopen after idle prefix drop folded unexpectedly: gatewayFolds=%d (was %d)", gotFolds, foldsBeforeCold)
	}
	if gotBlocks, gotReads := indexState(); gotBlocks != blocksAfterAppend || gotReads != readsAfterAppend {
		t.Fatalf("cold reopen after idle prefix drop re-read logIndex: (%d blocks, %d reads), want (%d, %d)", gotBlocks, gotReads, blocksAfterAppend, readsAfterAppend)
	}
}

// When ForgetPages runs while a non-GUI fold holds gatewayCache.Lock(),
// dropGatewayEntry waits for the lock to be released, clears entry while
// keeping prefix, and subsequent reopen folds from prefix with exact output.
func TestGatewayCacheNonGUIFoldPageAwayOverlap(t *testing.T) {
	pageHome(t)
	now := holdClock(t, time.Date(2026, 9, 30, 12, 0, 0, 0, time.Local))
	writeFoldLog(t, now, 2*logBlockRows+10)
	ForgetPages()
	t.Cleanup(func() { ForgetPages() })

	first := GatewaySessions(time.Time{}, nil)
	if len(first) == 0 {
		t.Fatal("first GatewaySessions returned no sessions")
	}

	// Hold gatewayCache.Lock() to deterministically overlap an in-flight non-GUI fold with ForgetPages.
	gatewayCache.Lock()
	droppedCh := make(chan bool, 1)
	go func() {
		droppedCh <- ForgetPages()
	}()

	select {
	case dropped := <-droppedCh:
		gatewayCache.Unlock()
		t.Fatalf("ForgetPages returned (%v) while gatewayCache.Lock() was held", dropped)
	case <-time.After(15 * time.Millisecond):
	}

	gatewayCache.Unlock()
	if dropped := <-droppedCh; !dropped {
		t.Fatal("ForgetPages did not report dropping gatewayCache.entry after lock release")
	}
	gatewayCache.Lock()
	entry, prefix := gatewayCache.entry != nil, gatewayCache.prefix != nil
	foldsBefore := gatewayFolds
	gatewayCache.Unlock()
	if entry || !prefix {
		t.Fatalf("after overlapping ForgetPages: entry=%v prefix=%v; want false, true", entry, prefix)
	}

	if reopened := GatewaySessions(time.Time{}, nil); !reflect.DeepEqual(reopened, first) {
		t.Fatal("reopen after overlapping ForgetPages differs from initial projection")
	}
	gatewayCache.Lock()
	foldsAfter := gatewayFolds
	gatewayCache.Unlock()
	if foldsAfter <= foldsBefore {
		t.Fatalf("reopen after overlapping ForgetPages did not fold from kept prefix: gatewayFolds=%d (was %d)", foldsAfter, foldsBefore)
	}
}
