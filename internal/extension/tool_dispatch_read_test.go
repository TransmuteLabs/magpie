package extension

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	sdk "github.com/yetone/magpie/pkg/extension"
)

func TestToolCallDispatchJournalDeliversAuthAndPreservesGuards(t *testing.T) {
	manager, _ := fixtureManager(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	baseScope := sdk.Scope{Plugin: "fixture", Provider: "provider", Account: "account", Generation: 1}
	account := storeTestAccount(t, manager.Store(), baseScope)
	baseScope.Generation = account.Generation
	authReq := sdk.ToolRequest{ID: "tool", Arguments: json.RawMessage(`{"action":"auth"}`)}

	lease, err := manager.Acquire(ctx, "fixture")
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	client := lease.client

	t.Run("manager and direct lease deliver selected auth", func(t *testing.T) {
		for _, mode := range []string{"manager", "lease"} {
			scope := baseScope
			scope.Operation, scope.Attempt = "tool-auth-"+mode, 1
			before := client.next.Load()
			var out json.RawMessage
			var callErr error
			if mode == "manager" {
				out, callErr = manager.Call(ctx, "fixture", sdk.MethodToolCall, scope, authReq, nil)
			} else {
				out, callErr = lease.Call(ctx, sdk.MethodToolCall, scope, authReq, nil)
			}
			if callErr != nil {
				t.Fatalf("%s tool.call failed: %v", mode, callErr)
			}
			if !bytes.Equal(bytes.TrimSpace(out), account.Auth) {
				t.Fatalf("%s tool.call auth = %s, want %s", mode, out, account.Auth)
			}
			if client.next.Load() != before+1 {
				t.Fatalf("%s worker calls = %d -> %d, want +1", mode, before, client.next.Load())
			}
			receipt, err := manager.Store().Operation(scope.Plugin, scope.Operation)
			if err != nil || receipt.State != "completed" || receipt.Scope != scope {
				t.Fatalf("%s receipt = %+v, err = %v", mode, receipt, err)
			}
		}
	})

	t.Run("public call completes without account", func(t *testing.T) {
		scope := sdk.Scope{Plugin: "fixture", Operation: "tool-public", Attempt: 1}
		before := client.next.Load()
		out, err := manager.Call(ctx, "fixture", sdk.MethodToolCall, scope,
			sdk.ToolRequest{ID: "tool", Arguments: json.RawMessage(`{"action":"pid"}`)}, nil)
		if err != nil || !bytes.Contains(out, []byte(`"pid"`)) {
			t.Fatalf("public tool.call = %s, err = %v", out, err)
		}
		if client.next.Load() != before+1 {
			t.Fatalf("public worker calls = %d -> %d, want +1", before, client.next.Load())
		}
		receipt, err := manager.Store().Operation(scope.Plugin, scope.Operation)
		if err != nil || receipt.State != "completed" {
			t.Fatalf("public receipt = %+v, err = %v", receipt, err)
		}
	})

	t.Run("window admission stays outside Store lock and blocks journal", func(t *testing.T) {
		selection, err := NewToolAccountSelection(manager.Namespace(), lease.worker.entry, lease.worker.config)
		if err != nil {
			t.Fatal(err)
		}
		scope := baseScope
		scope.Operation, scope.Attempt = "tool-admit-refused", 1
		refused := errors.New("window admission refused tool")
		var sawUnlockedStore bool
		admitCtx := WithToolAccountCheck(ctx, selection, func(current context.Context) error {
			if _, err := manager.Store().GetAccountContext(current, scope.Plugin, scope.Provider, scope.Account); err != nil {
				return err
			}
			sawUnlockedStore = true
			return refused
		})
		before := client.next.Load()
		if _, err := lease.Call(admitCtx, sdk.MethodToolCall, scope, authReq, nil); !errors.Is(err, refused) {
			t.Fatalf("refused admission error = %v, want %v", err, refused)
		}
		if !sawUnlockedStore {
			t.Fatal("window admission did not run outside the Store write lock")
		}
		if client.next.Load() != before {
			t.Fatalf("refused call reached worker: %d -> %d", before, client.next.Load())
		}
		_, err = manager.Store().Operation(scope.Plugin, scope.Operation)
		storeTestError(t, err, "not_found")
	})

	t.Run("handoff catches same-generation auth replacement after dispatch journal", func(t *testing.T) {
		selection, err := NewToolAccountSelection(manager.Namespace(), lease.worker.entry, lease.worker.config)
		if err != nil {
			t.Fatal(err)
		}
		accountsPath := filepath.Join(manager.Namespace(), "private", "fixture", "accounts.json")
		originalBytes, err := os.ReadFile(accountsPath)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if writeErr := os.WriteFile(accountsPath, originalBytes, 0o600); writeErr != nil {
				t.Errorf("restore accounts.json: %v", writeErr)
			}
		}()
		scope := baseScope
		scope.Operation, scope.Attempt = "tool-handoff-same-gen", 1
		var checks atomic.Int32
		admitCtx := WithToolAccountCheck(ctx, selection, func(current context.Context) error {
			if checks.Add(1) != 2 {
				return nil
			}
			receipt, err := manager.Store().OperationContext(current, scope.Plugin, scope.Operation)
			if err != nil || receipt.State != "dispatched" {
				return errors.New("dispatched receipt was not persisted before handoff check")
			}
			replaced := bytes.Replace(originalBytes, []byte("synthetic-private-secret"), []byte("synthetic-replaced-value"), 1)
			if bytes.Equal(replaced, originalBytes) {
				return errors.New("fixture secret missing from accounts.json")
			}
			return os.WriteFile(accountsPath, replaced, 0o600)
		})
		out, err := lease.Call(admitCtx, sdk.MethodToolCall, scope, authReq, nil)
		var outcome *OutcomeError
		if len(out) != 0 || !errors.As(err, &outcome) || outcome.Outcome != "not-started" {
			t.Fatalf("same-generation handoff replacement = %s, err = %v; want not-started", out, err)
		}
		if checks.Load() != 2 {
			t.Fatalf("handoff admission checks = %d, want 2", checks.Load())
		}
		receipt, err := manager.Store().Operation(scope.Plugin, scope.Operation)
		if err != nil || receipt.State != "not-started" {
			t.Fatalf("handoff refusal receipt = %+v, err = %v", receipt, err)
		}
	})

	t.Run("operation conflict and canceled context stay typed without dispatch", func(t *testing.T) {
		conflictScope := baseScope
		conflictScope.Operation, conflictScope.Attempt = "tool-auth-lease", 1
		before := client.next.Load()
		_, err := lease.Call(ctx, sdk.MethodToolCall, conflictScope, authReq, nil)
		storeTestError(t, err, "operation_conflict")
		if client.next.Load() != before {
			t.Fatalf("conflict call reached worker: %d -> %d", before, client.next.Load())
		}

		canceled, stop := context.WithCancel(ctx)
		stop()
		canceledScope := baseScope
		canceledScope.Operation, canceledScope.Attempt = "tool-canceled", 1
		_, err = lease.Call(canceled, sdk.MethodToolCall, canceledScope, authReq, nil)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled lease.Call error = %v, want context.Canceled", err)
		}
		if client.next.Load() != before {
			t.Fatalf("canceled call reached worker: %d -> %d", before, client.next.Load())
		}
		_, err = manager.Store().Operation(canceledScope.Plugin, canceledScope.Operation)
		storeTestError(t, err, "not_found")
	})

	t.Run("stale generation and deleted account keep exact error codes without journal", func(t *testing.T) {
		staleScope := baseScope
		staleScope.Generation = account.Generation + 1
		for _, mode := range []string{"manager", "lease"} {
			scope := staleScope
			scope.Operation, scope.Attempt = "tool-stale-"+mode, 1
			before := client.next.Load()
			var callErr error
			if mode == "manager" {
				_, callErr = manager.Call(ctx, "fixture", sdk.MethodToolCall, scope, authReq, nil)
			} else {
				_, callErr = lease.Call(ctx, sdk.MethodToolCall, scope, authReq, nil)
			}
			storeTestError(t, callErr, "stale_generation")
			if client.next.Load() != before {
				t.Fatalf("%s stale call reached worker: %d -> %d", mode, before, client.next.Load())
			}
			_, opErr := manager.Store().Operation(scope.Plugin, scope.Operation)
			storeTestError(t, opErr, "not_found")
		}

		if err := manager.Store().DeleteAccount(baseScope.Plugin, baseScope.Provider, baseScope.Account, account.Generation); err != nil {
			t.Fatal(err)
		}
		for _, mode := range []string{"manager", "lease"} {
			scope := baseScope
			scope.Operation, scope.Attempt = "tool-deleted-"+mode, 1
			before := client.next.Load()
			var callErr error
			if mode == "manager" {
				_, callErr = manager.Call(ctx, "fixture", sdk.MethodToolCall, scope, authReq, nil)
			} else {
				_, callErr = lease.Call(ctx, sdk.MethodToolCall, scope, authReq, nil)
			}
			storeTestError(t, callErr, "not_found")
			if client.next.Load() != before {
				t.Fatalf("%s deleted call reached worker: %d -> %d", mode, before, client.next.Load())
			}
			_, opErr := manager.Store().Operation(scope.Plugin, scope.Operation)
			storeTestError(t, opErr, "not_found")
		}
	})
}
