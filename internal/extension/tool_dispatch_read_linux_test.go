package extension

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	sdk "github.com/yetone/magpie/pkg/extension"
)

func TestToolCallDispatchAccountReadBudget(t *testing.T) {
	manager, _ := fixtureManager(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	scope := sdk.Scope{Plugin: "fixture", Provider: "provider", Account: "account", Generation: 1}
	account := storeTestAccount(t, manager.Store(), scope)
	scope.Generation = account.Generation
	authReq := sdk.ToolRequest{ID: "tool", Arguments: json.RawMessage(`{"action":"auth"}`)}
	pidReq := sdk.ToolRequest{ID: "tool", Arguments: json.RawMessage(`{"action":"pid"}`)}

	lease, err := manager.Acquire(ctx, "fixture")
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	client := lease.client
	selection, err := NewToolAccountSelection(manager.Namespace(), lease.worker.entry, lease.worker.config)
	if err != nil {
		t.Fatal(err)
	}
	directory := filepath.Join(manager.Namespace(), "private", scope.Plugin)

	// Warm one private call before measuring settled dispatch account opens.
	warmScope := scope
	warmScope.Operation, warmScope.Attempt = "tool-budget-warm", 1
	if out, err := manager.Call(ctx, "fixture", sdk.MethodToolCall, warmScope, authReq, nil); err != nil || !bytes.Equal(bytes.TrimSpace(out), account.Auth) {
		t.Fatalf("warm tool.call = %s, err = %v", out, err)
	}

	cases := []struct {
		name      string
		wantReads int
		call      func() (json.RawMessage, error)
		wantAuth  bool
	}{
		{
			name:      "manager-private",
			wantReads: 4,
			wantAuth:  true,
			call: func() (json.RawMessage, error) {
				callScope := scope
				callScope.Operation, callScope.Attempt = "tool-budget-manager", 1
				return manager.Call(ctx, "fixture", sdk.MethodToolCall, callScope, authReq, nil)
			},
		},
		{
			name:      "lease-private",
			wantReads: 3,
			wantAuth:  true,
			call: func() (json.RawMessage, error) {
				callScope := scope
				callScope.Operation, callScope.Attempt = "tool-budget-lease", 1
				return lease.Call(ctx, sdk.MethodToolCall, callScope, authReq, nil)
			},
		},
		{
			name:      "manager-private-handoff",
			wantReads: 5,
			wantAuth:  true,
			call: func() (json.RawMessage, error) {
				callScope := scope
				callScope.Operation, callScope.Attempt = "tool-budget-handoff", 1
				handoffCtx := WithToolAccountCheck(ctx, selection, func(context.Context) error { return nil })
				return manager.Call(handoffCtx, "fixture", sdk.MethodToolCall, callScope, authReq, nil)
			},
		},
		{
			name:      "manager-public",
			wantReads: 2,
			call: func() (json.RawMessage, error) {
				callScope := sdk.Scope{Plugin: "fixture", Operation: "tool-budget-public", Attempt: 1}
				return manager.Call(ctx, "fixture", sdk.MethodToolCall, callScope, pidReq, nil)
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			before := client.next.Load()
			var out json.RawMessage
			var callErr error
			reads := countUsageAccountReads(t, directory, func() {
				out, callErr = tc.call()
			})
			if callErr != nil {
				t.Fatalf("%s failed: %v", tc.name, callErr)
			}
			if tc.wantAuth && !bytes.Equal(bytes.TrimSpace(out), account.Auth) {
				t.Fatalf("%s auth = %s, want %s", tc.name, out, account.Auth)
			}
			if client.next.Load() != before+1 {
				t.Fatalf("%s worker calls = %d -> %d, want +1", tc.name, before, client.next.Load())
			}
			t.Logf("%s accounts_reads=%d want=%d", tc.name, reads, tc.wantReads)
			if reads != tc.wantReads {
				t.Errorf("%s read accounts.json %d times, want %d", tc.name, reads, tc.wantReads)
			}
		})
	}
}
