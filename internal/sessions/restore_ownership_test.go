package sessions

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/yetone/magpie/internal/extension"
	"github.com/yetone/magpie/internal/settings"
)

func readKeptSnapshots(t *testing.T, agent string) map[string][]byte {
	t.Helper()
	files := keptFilesOf(t, agent)
	if len(files) == 0 {
		t.Fatalf("no kept-calls files for %s", agent)
	}
	out := make(map[string][]byte, len(files))
	for _, p := range files {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		out[p] = b
	}
	return out
}

func assertKeptSnapshotsUnchanged(t *testing.T, agent string, before map[string][]byte) {
	t.Helper()
	for p, want := range before {
		got, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("kept file %s for %s missing: %v", p, agent, err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("kept file %s for %s changed during refusal\ngot:  %s\nwant: %s", p, agent, got, want)
		}
	}
}

func appendDesktopTurnToClaudeFixture(t *testing.T, claude string) string {
	t.Helper()
	path := filepath.Join(claude, "projects", "-work-app", mgCC+".jsonl")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) > 0 && raw[len(raw)-1] != '\n' {
		raw = append(raw, '\n')
	}
	desktopLine := `{"parentUuid":"a3","isSidechain":false,"message":{"model":"claude-haiku-5-5","id":"msg_desktop_1","type":"message","role":"assistant","content":[{"type":"text","text":"desktop turn"}],"usage":{"input_tokens":12,"cache_creation_input_tokens":0,"cache_read_input_tokens":34,"output_tokens":5}},"requestId":"req_desktop_1","type":"assistant","uuid":"a4","timestamp":"2026-09-20T10:06:00.000Z","cwd":"/work/app","sessionId":"` + mgCC + `","entrypoint":"claude-desktop"}` + "\n"
	if err := os.WriteFile(path, append(raw, desktopLine...), 0o644); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-24 * time.Hour)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	Reset()
	return path
}

func TestRestoreRespectsReadAuthorityAndKeepsTrashIntact(t *testing.T) {
	t.Run("read_disabled", func(t *testing.T) {
		claude, _ := manageSetup(t)
		t.Cleanup(func() { forgetSettled(); Reset() })
		path := filepath.Join(claude, "projects", "-work-app", mgCC+".jsonl")
		before, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		tr, err := Delete("claude", mgCC)
		if err != nil {
			t.Fatal(err)
		}
		keptBefore := readKeptSnapshots(t, "claude")

		if err := SetReads(new(bool), map[string]bool{"claude": false, "codex": true}); err != nil {
			t.Fatal(err)
		}
		if restored, err := Restore(tr.Key); !errors.Is(err, ErrNotRead) || restored.Key != "" {
			t.Fatalf("restore with claude reads disabled: %+v, %v (want ErrNotRead)", restored, err)
		}
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("restore moved native transcript back while reads disabled: %v", err)
		}
		if trash := Trash(); len(trash) != 1 || trash[0].Key != tr.Key {
			t.Fatalf("restore lost trash entry on read refusal: %+v", trash)
		}
		assertKeptSnapshotsUnchanged(t, "claude", keptBefore)

		if err := SetReads(new(bool), map[string]bool{"claude": true, "codex": true}); err != nil {
			t.Fatal(err)
		}
		if _, err := Restore(tr.Key); err != nil {
			t.Fatalf("restore after re-enabling reads: %v", err)
		}
		after, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(after, before) {
			t.Fatalf("restored transcript differs: %v", err)
		}
		if len(Trash()) != 0 {
			t.Fatalf("trash still holds restored entry: %+v", Trash())
		}
		if n := len(keptCallsOf(time.Time{}, "claude")); n != 0 {
			t.Fatalf("restored session left %d kept calls", n)
		}
	})

	t.Run("unreadable_settings", func(t *testing.T) {
		claude, _ := manageSetup(t)
		t.Cleanup(func() { forgetSettled(); Reset() })
		path := filepath.Join(claude, "projects", "-work-app", mgCC+".jsonl")
		before, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		tr, err := Delete("claude", mgCC)
		if err != nil {
			t.Fatal(err)
		}
		keptBefore := readKeptSnapshots(t, "claude")

		if err := os.MkdirAll(filepath.Dir(settings.Path()), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(settings.Path(), []byte("{invalid"), 0o600); err != nil {
			t.Fatal(err)
		}
		if restored, err := Restore(tr.Key); !errors.Is(err, extension.ErrActionChanged) || restored.Key != "" {
			t.Fatalf("restore with corrupt settings: %+v, %v (want ErrActionChanged)", restored, err)
		}
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("restore moved native transcript back with corrupt settings: %v", err)
		}
		if trash := Trash(); len(trash) != 1 || trash[0].Key != tr.Key {
			t.Fatalf("restore lost trash entry on corrupt settings: %+v", trash)
		}
		assertKeptSnapshotsUnchanged(t, "claude", keptBefore)

		if err := os.Remove(settings.Path()); err != nil {
			t.Fatal(err)
		}
		forgetSettled()
		if _, err := Restore(tr.Key); err != nil {
			t.Fatalf("restore after clearing corrupt settings: %v", err)
		}
		after, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(after, before) {
			t.Fatalf("restored transcript differs: %v", err)
		}
	})

	t.Run("no_native_probe_when_read_disabled", func(t *testing.T) {
		claude, _ := manageSetup(t)
		t.Cleanup(func() { forgetSettled(); Reset() })
		path := filepath.Join(claude, "projects", "-work-app", mgCC+".jsonl")
		tr, err := Delete("claude", mgCC)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("existing"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := SetReads(new(bool), map[string]bool{"claude": false}); err != nil {
			t.Fatal(err)
		}
		if restored, err := Restore(tr.Key); !errors.Is(err, ErrNotRead) || restored.Key != "" {
			t.Fatalf("restore probed existing native path before read check: %+v, %v (want ErrNotRead)", restored, err)
		}
	})
}

func TestRestorePerAgentKeptCallsRespectsHistoryFence(t *testing.T) {
	setupMixed := func(t *testing.T) (path string, tr Trashed, claudeBefore, desktopBefore spentOf, desktopKept map[string][]byte) {
		t.Helper()
		claude, _ := manageSetup(t)
		t.Cleanup(func() { forgetSettled(); Reset() })
		path = appendDesktopTurnToClaudeFixture(t, claude)
		claudeBefore = spentBy("claude")
		desktopBefore = spentBy("claude-desktop")
		if claudeBefore.calls == 0 || desktopBefore.calls == 0 {
			t.Fatalf("expected both claude and claude-desktop calls, got claude=%+v desktop=%+v", claudeBefore, desktopBefore)
		}
		var err error
		tr, err = Delete("claude", mgCC)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(tr.KeptCalls, "claude/2026-09") || !slices.Contains(tr.KeptCalls, "claude-desktop/2026-09") {
			t.Fatalf("expected kept months for both claude and claude-desktop, got %+v", tr.KeptCalls)
		}
		desktopKept = readKeptSnapshots(t, "claude-desktop")
		return path, tr, claudeBefore, desktopBefore, desktopKept
	}

	t.Run("delegated_desktop_archive_untouched", func(t *testing.T) {
		path, tr, claudeBefore, _, desktopKept := setupMixed(t)
		mutationHistoryBinding(t, "claude-desktop")

		if _, err := Restore(tr.Key); err != nil {
			t.Fatalf("legitimate claude restore failed when only claude-desktop is delegated: %v", err)
		}
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("claude transcript not restored: %v", err)
		}
		if len(Trash()) != 0 {
			t.Fatalf("trash entry remained after claude restore: %+v", Trash())
		}
		if n := len(keptCallsOf(time.Time{}, "claude")); n != 0 {
			t.Fatalf("claude kept calls still present after restore: %d", n)
		}
		if got := spentBy("claude"); got != claudeBefore {
			t.Fatalf("claude spend after restore: %+v, want %+v", got, claudeBefore)
		}
		assertKeptSnapshotsUnchanged(t, "claude-desktop", desktopKept)
	})

	t.Run("read_disabled_desktop_archive_untouched", func(t *testing.T) {
		path, tr, claudeBefore, _, desktopKept := setupMixed(t)
		if err := SetReads(new(bool), map[string]bool{"claude": true, "claude-desktop": false}); err != nil {
			t.Fatal(err)
		}

		if _, err := Restore(tr.Key); err != nil {
			t.Fatalf("legitimate claude restore failed when only claude-desktop reads are disabled: %v", err)
		}
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("claude transcript not restored: %v", err)
		}
		if n := len(keptCallsOf(time.Time{}, "claude")); n != 0 {
			t.Fatalf("claude kept calls still present after restore: %d", n)
		}
		if got := spentBy("claude"); got != claudeBefore {
			t.Fatalf("claude spend after restore: %+v, want %+v", got, claudeBefore)
		}
		assertKeptSnapshotsUnchanged(t, "claude-desktop", desktopKept)
	})

	t.Run("both_allowed_unkeeps_both_archives", func(t *testing.T) {
		path, tr, claudeBefore, desktopBefore, _ := setupMixed(t)
		if err := SetReads(new(bool), map[string]bool{"claude": true, "claude-desktop": true}); err != nil {
			t.Fatal(err)
		}

		if _, err := Restore(tr.Key); err != nil {
			t.Fatalf("restore with both claude and claude-desktop allowed: %v", err)
		}
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("claude transcript not restored: %v", err)
		}
		if n := len(keptCallsOf(time.Time{}, "claude")); n != 0 {
			t.Fatalf("claude kept calls still present after restore: %d", n)
		}
		if n := len(keptCallsOf(time.Time{}, "claude-desktop")); n != 0 {
			t.Fatalf("claude-desktop kept calls still present after restore: %d", n)
		}
		if got := spentBy("claude"); got != claudeBefore {
			t.Fatalf("claude spend after restore: %+v, want %+v", got, claudeBefore)
		}
		if got := spentBy("claude-desktop"); got != desktopBefore {
			t.Fatalf("claude-desktop spend after restore: %+v, want %+v", got, desktopBefore)
		}
	})
}
