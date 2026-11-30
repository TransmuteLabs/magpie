package sessions

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
	"weak"
)

func TestKeptCallsFollowHistoryAuthority(t *testing.T) {
	for _, mode := range []string{"delegated", "unreadable"} {
		t.Run(mode, func(t *testing.T) {
			manageSetup(t)
			Reset()
			before := spentBy("codex")
			if before.calls == 0 {
				t.Fatal("no codex calls to begin with")
			}
			if _, err := Delete("codex", mgCX); err != nil {
				t.Fatal(err)
			}
			if got := spentBy("codex"); got != before {
				t.Fatalf("after Delete: %+v, want %+v", got, before)
			}
			var held CallSource
			for _, s := range CallSources() {
				if s.Agent == "codex" && strings.HasPrefix(s.Key, "kept:") {
					held = s
					break
				}
			}
			if held.Path == "" {
				t.Fatal("kept codex source not listed before revocation")
			}
			if len(ReadCallSource(held)) == 0 {
				t.Fatal("kept codex source returned no calls before revocation")
			}

			if mode == "delegated" {
				delegateHistoryForTest(t, "codex")
			} else {
				writeHistoryAuthority(t, sourceBindingsPath(), []byte("{invalid"))
			}

			if slices.ContainsFunc(Calls(time.Time{}), func(c Call) bool { return c.Agent == "codex" }) {
				t.Error("Calls returned revoked codex kept calls")
			}
			if len(AgentCalls(time.Time{}, "codex")) != 0 {
				t.Error("AgentCalls returned revoked codex kept calls")
			}
			if len(keptCallsOf(time.Time{}, "codex")) != 0 {
				t.Error("keptCallsOf returned revoked codex kept calls")
			}
			for _, sources := range [][]CallSource{
				CallSources(),
				func() []CallSource {
					s, _ := CallSourcesAndCodexIdentities()
					return s
				}(),
			} {
				if slices.ContainsFunc(sources, func(s CallSource) bool { return s.Path == held.Path }) {
					t.Error("revoked kept source still listed")
				}
			}
			if len(ReadCallSource(held)) != 0 {
				t.Error("ReadCallSource returned calls for a revoked kept source")
			}
			mismatched := CallSource{Path: held.Path, Key: "kept:claude", Agent: "claude", Size: held.Size, Modified: held.Modified}
			if len(ReadCallSource(mismatched)) != 0 {
				t.Error("ReadCallSource read another agent's kept month file")
			}
		})
	}
}

func TestGoneAndRelistedCallsRespectHistoryFence(t *testing.T) {
	t.Run("stale history holds an expired pack", func(t *testing.T) {
		manageSetup(t)
		Reset()
		path := filepath.Join(t.TempDir(), "departed.jsonl")
		packCalls(&callFile{Path: path, Agent: "codex", Calls: []Call{
			{Agent: "codex", Time: time.Now(), Tokens: Tokens{Input: 3}},
		}})
		flushCallPack()
		packs, err := filepath.Glob(filepath.Join(callCacheDir(), "*.pack"))
		if err != nil || len(packs) != 1 {
			t.Fatalf("expected one cached pack: %v, %v", packs, err)
		}
		old := time.Now().Add(-2 * time.Minute)
		if err := os.Chtimes(packs[0], old, old); err != nil {
			t.Fatal(err)
		}
		stale := InspectCallHistory()
		delegateHistoryForTest(t, "claude")
		if stale.Current() || !stale.allows("codex") {
			t.Fatal("fixture must invalidate the snapshot while it still allows Codex")
		}
		root := callCacheDir()
		on := map[string]struct{}{}
		hold := keepGoneForHistory(stale, root, on, map[string]bool{})
		sweepCallPacks(root, on, hold)
		if _, err := os.Stat(packs[0]); err != nil {
			t.Fatalf("stale history did not retain the expired pack: %v", err)
		}
		if files := keptFilesOf(t, "codex"); len(files) != 0 {
			t.Fatalf("stale history wrote kept files: %v", files)
		}
	})

	t.Run("delegated agent holds an expired pack", func(t *testing.T) {
		manageSetup(t)
		Reset()
		path := filepath.Join(t.TempDir(), "departed.jsonl")
		packCalls(&callFile{Path: path, Agent: "codex", Calls: []Call{
			{Agent: "codex", Time: time.Now(), Tokens: Tokens{Input: 3}},
		}})
		flushCallPack()
		packs, err := filepath.Glob(filepath.Join(callCacheDir(), "*.pack"))
		if err != nil || len(packs) != 1 {
			t.Fatalf("expected one cached pack: %v, %v", packs, err)
		}
		old := time.Now().Add(-2 * time.Minute)
		if err := os.Chtimes(packs[0], old, old); err != nil {
			t.Fatal(err)
		}
		delegateHistoryForTest(t, "codex")
		pruneCallsForHistory(InspectCallHistory(), nil)
		if _, err := os.Stat(packs[0]); err != nil {
			t.Fatalf("delegated agent pack disappeared during sweep: %v", err)
		}
		if files := keptFilesOf(t, "codex"); len(files) != 0 {
			t.Fatalf("delegated agent wrote kept files: %v", files)
		}
	})

	t.Run("delegated agent holds shard and keeps nothing", func(t *testing.T) {
		_, codex := manageSetup(t)
		Reset()
		if spentBy("codex").calls == 0 {
			t.Fatal("no codex calls")
		}
		rollout := mgCXRollout(codex)
		shard := callCachePath(rollout)
		if _, err := os.Stat(shard); err != nil {
			t.Fatalf("expected shard %s before removal: %v", shard, err)
		}
		if err := os.Remove(rollout); err != nil {
			t.Fatal(err)
		}
		delegateHistoryForTest(t, "codex")
		Calls(time.Time{})
		CallSources()
		if files := keptFilesOf(t, "codex"); len(files) != 0 {
			t.Fatalf("delegated agent wrote kept files: %v", files)
		}
		if _, err := os.Stat(shard); err != nil {
			t.Fatalf("delegated agent shard was removed during sweep: %v", err)
		}
	})

	t.Run("stale history skips keepGone and keptDrop disk writes", func(t *testing.T) {
		_, codex := manageSetup(t)
		Reset()
		if spentBy("codex").calls == 0 {
			t.Fatal("no codex calls")
		}
		rollout := mgCXRollout(codex)
		shard := filepath.Base(callCachePath(rollout))
		staleKeep := InspectCallHistory()
		if err := os.Remove(rollout); err != nil {
			t.Fatal(err)
		}
		delegateHistoryForTest(t, "codex")
		hold := keepGoneForHistory(staleKeep, callCacheDir(), map[string]struct{}{}, map[string]bool{})
		if files := keptFilesOf(t, "codex"); len(files) != 0 {
			t.Fatalf("stale history wrote kept files: %v", files)
		}
		if !hold[shard] {
			t.Fatalf("stale history did not hold shard %s", shard)
		}

		// Verify stale history also suppresses keptDrop in withKeptForHistory and dropRelistedForHistory.
		manageSetup(t)
		Reset()
		live := AgentCalls(time.Time{}, "codex")
		if len(live) == 0 {
			t.Fatal("no live codex calls")
		}
		if _, err := keepCallNumbers(live, ""); err != nil {
			t.Fatal(err)
		}
		files := keptFilesOf(t, "codex")
		if len(files) != 1 {
			t.Fatalf("expected 1 kept file, got %v", files)
		}
		keptBefore := len(keptLoad(files[0]))
		if keptBefore == 0 {
			t.Fatal("expected kept calls on disk")
		}
		staleDrop := InspectCallHistory()
		fs := staleDrop.callFiles(nil, staleDrop.codexCallFiles())
		delegateHistoryForTest(t, "claude") // invalidates staleDrop.Current() while codex stays allowed in staleDrop
		withKeptForHistory(staleDrop, slices.Clone(live), time.Time{}, "codex")
		dropRelistedForHistory(staleDrop, fs)
		if keptAfter := len(keptLoad(files[0])); keptAfter != keptBefore {
			t.Fatalf("stale history dropped kept calls on disk: got %d, want %d", keptAfter, keptBefore)
		}
	})
}

func TestForgetParsesClearsKeptReadsAndGoneSeen(t *testing.T) {
	manageSetup(t)
	Reset()
	before := spentBy("codex")
	if before.calls == 0 {
		t.Fatal("no codex calls")
	}
	if _, err := Delete("codex", mgCX); err != nil {
		t.Fatal(err)
	}
	if got := spentBy("codex"); got != before {
		t.Fatalf("after Delete: %+v, want %+v", got, before)
	}
	files := keptFilesOf(t, "codex")
	if len(files) != 1 {
		t.Fatalf("expected 1 kept file, got %v", files)
	}

	keptMu.Lock()
	entry := keptReads[files[0]]
	keptMu.Unlock()
	if entry == nil {
		t.Fatal("expected keptReads entry before ForgetParses")
	}
	ref := weak.Make(entry)
	entry = nil

	goneMu.Lock()
	goneSeen["/synthetic/packed-gone.jsonl"] = true
	goneMu.Unlock()

	if !ForgetParses() {
		t.Fatal("ForgetParses returned false while keptReads and goneSeen were populated")
	}
	if hasKeptReads() || hasGoneSeen() {
		t.Fatalf("kept caches retained after ForgetParses: keptReads=%t goneSeen=%t", hasKeptReads(), hasGoneSeen())
	}
	runtime.GC()
	runtime.GC()
	if ref.Value() != nil {
		t.Fatal("keptRead entry remained reachable after ForgetParses")
	}
	if ForgetParses() {
		t.Fatal("ForgetParses returned true when all caches were empty")
	}

	// Populating only keptReads makes ForgetParses release it again.
	if n := len(keptCallsOf(time.Time{}, "codex")); n == 0 {
		t.Fatal("keptCallsOf did not reload kept calls from disk after ForgetParses")
	}
	if !hasKeptReads() {
		t.Fatal("expected keptReads to be repopulated")
	}
	if !ForgetParses() || hasKeptReads() {
		t.Fatal("ForgetParses did not release standalone keptReads")
	}

	// Populating only goneSeen makes ForgetParses release it again.
	goneMu.Lock()
	goneSeen["/synthetic/packed-gone-2.jsonl"] = true
	goneMu.Unlock()
	if !ForgetParses() || hasGoneSeen() {
		t.Fatal("ForgetParses did not release standalone goneSeen")
	}

	if got := spentBy("codex"); got != before {
		t.Fatalf("spentBy after ForgetParses reload: %+v, want %+v", got, before)
	}
	if got := sourcesSpent("codex"); got != before {
		t.Fatalf("sourcesSpent after ForgetParses reload: %+v, want %+v", got, before)
	}
}
