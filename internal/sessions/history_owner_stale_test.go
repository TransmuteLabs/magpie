package sessions

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yetone/magpie/internal/extension"
	"github.com/yetone/magpie/internal/filelock"
)

func TestPurgeRefusesDelegatedNativeHistoryWithoutPreparedView(t *testing.T) {
	t.Run("bound_without_prepared_view", func(t *testing.T) {
		manageSetup(t)
		trashed, err := Delete("claude", mgCC)
		if err != nil {
			t.Fatal(err)
		}
		sourceView.Store(nil)
		mutationHistoryBinding(t, "claude")
		if Deletable("claude") {
			t.Fatal("Deletable returned true for bound native agent without a prepared view")
		}
		if err := Purge(trashed.Key); !errors.Is(err, extension.ErrActionChanged) {
			t.Fatalf("Purge on delegated native trash without prepared view: %v", err)
		}
		if trash := Trash(); len(trash) != 1 || trash[0].Key != trashed.Key {
			t.Fatalf("Purge removed delegated trash entry: %+v", trash)
		}
		if _, err := os.Stat(filepath.Join(TrashDir(), filepath.FromSlash(trashed.Key), manifest)); err != nil {
			t.Fatalf("Purge damaged delegated trash manifest: %v", err)
		}
		if err := os.Remove(sourceBindingsPath()); err != nil {
			t.Fatal(err)
		}
		if err := Purge(trashed.Key); err != nil {
			t.Fatalf("Purge after unbinding native history: %v", err)
		}
		if trash := Trash(); len(trash) != 0 {
			t.Fatalf("trash remained after Purge: %+v", trash)
		}
	})

	t.Run("authority_lock_held", func(t *testing.T) {
		for _, authority := range []struct {
			name string
			path func() string
		}{
			{"source_binding", sourceBindingsPath},
			{"storage_consent", storageConsentsPath},
		} {
			t.Run(authority.name, func(t *testing.T) {
				manageSetup(t)
				trashed, err := Delete("claude", mgCC)
				if err != nil {
					t.Fatal(err)
				}
				unlock, held := filelock.Lock(authority.path()+".lock", 0)
				if !held {
					t.Fatal("could not hold history authority lock")
				}
				err = Purge(trashed.Key)
				unlock()
				if !errors.Is(err, extension.ErrActionChanged) {
					t.Fatalf("Purge succeeded while authority lock was held: %v", err)
				}
				if trash := Trash(); len(trash) != 1 || trash[0].Key != trashed.Key {
					t.Fatalf("Purge dropped trash entry during authority update: %+v", trash)
				}
				if err := Purge(trashed.Key); err != nil {
					t.Fatalf("Purge after releasing authority lock: %v", err)
				}
			})
		}
	})
}

func TestNativeMutationsRecoverAfterUnbindWithStaleSourceView(t *testing.T) {
	identity := strings.Repeat("a", 64)

	t.Run("restore", func(t *testing.T) {
		claude, _ := manageSetup(t)
		path := filepath.Join(claude, "projects", "-work-app", mgCC+".jsonl")
		before, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		trashed, err := Delete("claude", mgCC)
		if err != nil {
			t.Fatal(err)
		}
		mutationHistoryBinding(t, "claude")
		if err := PrepareSessionSources(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := UnbindSessionSourceNative(t.Context(), "claude", identity); err != nil {
			t.Fatal(err)
		}
		if _, err := Restore(trashed.Key); err != nil {
			t.Fatalf("Restore blocked by stale source view after unbind: %v", err)
		}
		after, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(after, before) {
			t.Fatalf("restored transcript mismatch: %v", err)
		}
	})

	t.Run("purge", func(t *testing.T) {
		manageSetup(t)
		trashed, err := Delete("claude", mgCC)
		if err != nil {
			t.Fatal(err)
		}
		mutationHistoryBinding(t, "claude")
		if err := PrepareSessionSources(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := UnbindSessionSourceNative(t.Context(), "claude", identity); err != nil {
			t.Fatal(err)
		}
		if err := Purge(trashed.Key); err != nil {
			t.Fatalf("Purge blocked by stale source view after unbind: %v", err)
		}
		if trash := Trash(); len(trash) != 0 {
			t.Fatalf("trash remained after Purge: %+v", trash)
		}
	})

	t.Run("move_codex_and_relocate_claude", func(t *testing.T) {
		_, codex := manageSetup(t)
		db := codexStateDB(t, codex, mgCX, "openai")
		mutationHistoryBinding(t, "codex")
		if err := PrepareSessionSources(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := UnbindSessionSourceNative(t.Context(), "codex", identity); err != nil {
			t.Fatal(err)
		}
		if _, err := MoveCodexProvider(mgCX, "magpie"); err != nil {
			t.Fatalf("MoveCodexProvider blocked by stale source view after unbind: %v", err)
		}
		if provider, _, _ := threadProvider(t, db, mgCX); provider != "magpie" {
			t.Fatalf("Codex provider after move = %q, want magpie", provider)
		}

		root, _, request := relocationFixture(t)
		t.Setenv("CLAUDE_CONFIG_DIR", root)
		mutationHistoryBinding(t, "claude")
		if err := PrepareSessionSources(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := UnbindSessionSourceNative(t.Context(), "claude", identity); err != nil {
			t.Fatal(err)
		}
		preview, err := RelocateClaudeProject(request)
		if err != nil || preview.Token == "" {
			t.Fatalf("RelocateClaudeProject preview blocked by stale source view after unbind: %+v, %v", preview, err)
		}
		request.Token = preview.Token
		if _, err := RelocateClaudeProject(request); err != nil {
			t.Fatalf("RelocateClaudeProject commit blocked by stale source view after unbind: %v", err)
		}
	})

	t.Run("storage_consent_unbind", func(t *testing.T) {
		claude, _ := manageSetup(t)
		path := filepath.Join(claude, "projects", "-work-app", mgCC+".jsonl")
		trashed, err := Delete("claude", mgCC)
		if err != nil {
			t.Fatal(err)
		}
		rootRef := strings.Repeat("b", 64)
		body, err := json.Marshal([]StorageSourceConsent{{
			Plugin:   "fixture",
			Source:   "storage",
			Agent:    "claude",
			RootSlot: "claude.projects",
			RootRef:  rootRef,
			Identity: identity,
		}})
		if err != nil {
			t.Fatal(err)
		}
		writeHistoryAuthority(t, storageConsentsPath(), body)
		if err := PrepareSessionSources(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := UnbindStorageSource(t.Context(), "claude", identity); err != nil {
			t.Fatal(err)
		}
		if _, err := Restore(trashed.Key); err != nil {
			t.Fatalf("Restore blocked by stale source view after storage unbind: %v", err)
		}
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("restored transcript missing: %v", err)
		}
	})
}
