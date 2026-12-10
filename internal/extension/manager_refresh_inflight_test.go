package extension

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yetone/magpie/internal/requestpolicy"
	sdk "github.com/yetone/magpie/pkg/extension"
)

// A call that reached its worker before a completed refresh keeps the request
// policy it left with: its next recovery is decided, not revoked.
func TestRequestPolicyWorkerRecoversAfterCompletedRefresh(t *testing.T) {
	manager, scope := requestPolicyManager(t)
	var exchanges atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		exchanges.Add(1)
		var auth map[string]any
		if err := json.NewDecoder(request.Body).Decode(&auth); err != nil {
			t.Error(err)
			writer.WriteHeader(http.StatusBadRequest)
			return
		}
		auth["token"] = "rotated"
		_ = json.NewEncoder(writer).Encode(sdk.AuthResult{
			ID: scope.Account, ExpiresAt: 1800000000000, Credentials: mustJSON(t, auth),
		})
	}))
	t.Cleanup(server.Close)
	account, err := manager.Store().SaveAccount(Account{
		Plugin: scope.Plugin, Provider: scope.Provider, ID: scope.Account,
		Auth: mustJSON(t, map[string]string{"url": server.URL, "mode": "callbacks"}),
	}, scope.Generation)
	if err != nil {
		t.Fatal(err)
	}
	scope.Generation = account.Generation
	ctx := requestpolicy.WithConfig(t.Context(), nil)
	result, err := callRequestPolicy(ctx, manager, scope, []sdk.RequestRecoveryRequest{rateRecovery()}, false, func(event Event) error {
		if event.Name != "accepted" {
			return nil
		}
		_, err := manager.Call(ctx, scope.Plugin, sdk.MethodAuthRefresh, scope, sdk.AuthRefreshRequest{}, nil)
		return err
	})
	if err != nil {
		t.Fatalf("a completed refresh ended the call's recovery: %v", err)
	}
	if len(result) != 1 || !result[0].Retry || exchanges.Load() != 1 {
		t.Fatalf("recovery after the completed refresh: %+v, %d exchanges", result, exchanges.Load())
	}
	if refreshed, err := manager.Store().GetAccount(scope.Plugin, scope.Provider, scope.Account); err != nil ||
		refreshed.Generation != scope.Generation+1 {
		t.Fatalf("the refresh published %+v: %v", refreshed, err)
	}
	journal, err := manager.Store().Operation(scope.Plugin, scope.Operation)
	if err != nil || journal.State != "completed" {
		t.Fatalf("the call journalled %+v: %v", journal, err)
	}
}

// A credential refresh that completes while an execution is streaming moves
// the account to its next generation. The execution left with the previous
// credentials and still finishes, with the state it writes after its output
// staying in the partition it left with. Only work that has not left yet
// needs the new generation.
func TestWorkerProviderStreamSurvivesCompletedRefresh(t *testing.T) {
	manager, scope, calls := refreshFixture(t, func(writer http.ResponseWriter, _ *http.Request) {
		refreshResponse(writer)
	})
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	execution := scope
	execution.Operation, execution.Attempt = "refreshed-stream", 1
	request := sdk.ExecuteRequest{Protocol: "chat", Model: "persist-state"}
	var events []string
	refreshed := false
	result, err := manager.Call(ctx, scope.Plugin, sdk.MethodProviderExecute, execution,
		request, func(event Event) error {
			events = append(events, event.Name)
			if event.Name == "accepted" && !refreshed {
				refreshed = true
				_, err := manager.Call(ctx, scope.Plugin, sdk.MethodAuthRefresh, scope, sdk.AuthRefreshRequest{}, nil)
				return err
			}
			return nil
		})
	if err != nil {
		t.Fatalf("a completed refresh revoked the streaming execution: %v", err)
	}
	var completed sdk.ExecuteResult
	if json.Unmarshal(result, &completed) != nil || completed.Outcome != "completed" ||
		!slices.Equal(events, []string{"accepted", "headers", "data"}) {
		t.Fatalf("reply = %s with events %v", result, events)
	}
	accounts, err := manager.Store().Accounts(scope.Plugin, scope.Provider)
	if err != nil || len(accounts) != 1 || accounts[0].Generation != 2 || calls.Load() != 1 {
		t.Fatalf("refresh did not publish one generation: %d exchanges, accounts %+v, %v", calls.Load(), accounts, err)
	}
	journal, err := manager.Store().Operation(scope.Plugin, execution.Operation)
	if err != nil || journal.State != "completed" || journal.Scope != execution {
		t.Fatalf("refreshed execution journalled %+v: %v", journal, err)
	}
	stayed, err := manager.store.stateGetForInvocation(ctx, scope, "origins")
	if err != nil || stayed.Version != 1 || string(stayed.Value) != `"recorded"` {
		t.Fatalf("state written after the refresh: %+v, %v", stayed, err)
	}
	moved := scope
	moved.Generation++
	if fresh, err := manager.store.stateGetForInvocation(ctx, moved, "origins"); err != nil || fresh.Version != 0 {
		t.Fatalf("the next generation inherited the execution's state: %+v, %v", fresh, err)
	}
	superseded := scope
	superseded.Operation, superseded.Attempt = "after-refresh", 1
	_, err = manager.Call(ctx, scope.Plugin, sdk.MethodProviderExecute, superseded,
		sdk.ExecuteRequest{Protocol: "chat", Model: "model"}, nil)
	storeTestError(t, err, "stale_generation")
	var outcome *OutcomeError
	if !errors.As(err, &outcome) || outcome.Outcome != "not-started" {
		t.Fatalf("the superseded generation started new work: %v", err)
	}
}

// The strict state API and every other account change keep refusing the
// superseded generation. A call keeps its partition across exactly the one
// completed refresh: the receipt of that refresh is the whole proof.
func TestStoreInvocationStateFollowsOnlyTheCompletedRefresh(t *testing.T) {
	const key = "origins"
	for _, change := range []string{"second refresh dispatched", "replacement", "sign out"} {
		t.Run(change, func(t *testing.T) {
			entered, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			var exchanges atomic.Int32
			unblock := func() { once.Do(func() { close(release) }) }
			manager, scope, _ := refreshFixture(t, func(writer http.ResponseWriter, request *http.Request) {
				held := change == "second refresh dispatched" && exchanges.Add(1) == 2
				if held {
					close(entered)
					<-release
				}
				// Every refreshed credential still names this endpoint.
				var auth map[string]any
				if err := json.NewDecoder(request.Body).Decode(&auth); err != nil {
					t.Error(err)
					writer.WriteHeader(http.StatusBadRequest)
					return
				}
				auth["token"] = "rotated"
				_ = json.NewEncoder(writer).Encode(sdk.AuthResult{
					ID: refreshScope().Account, ExpiresAt: 1800000000000, Credentials: mustJSON(t, auth),
				})
			})
			t.Cleanup(unblock)
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			if _, err := manager.Call(ctx, scope.Plugin, sdk.MethodAuthRefresh, scope, sdk.AuthRefreshRequest{}, nil); err != nil {
				t.Fatal(err)
			}
			store := manager.Store()
			left, current := scope, scope
			current.Generation++
			value := json.RawMessage(`"recorded"`)
			_, err := store.StateCASContext(ctx, left, key, 0, value)
			storeTestError(t, err, "stale_generation")
			_, err = store.StateGetContext(ctx, left, key)
			storeTestError(t, err, "stale_generation")
			swapped, err := store.stateCASForInvocation(ctx, left, key, 0, value)
			if err != nil || swapped.Version != 1 || string(swapped.Value) != `"recorded"` {
				t.Fatalf("state after the completed refresh: %+v, %v", swapped, err)
			}
			if fresh, err := store.stateGetForInvocation(ctx, current, key); err != nil || fresh.Version != 0 {
				t.Fatalf("the next generation inherited the call's state: %+v, %v", fresh, err)
			}
			switch change {
			case "second refresh dispatched":
				done := make(chan error, 1)
				go func() {
					_, err := manager.Call(ctx, scope.Plugin, sdk.MethodAuthRefresh, current, sdk.AuthRefreshRequest{}, nil)
					done <- err
				}()
				select {
				case <-entered:
				case err := <-done:
					t.Fatalf("the second refresh returned before it left: %v", err)
				case <-ctx.Done():
					t.Fatal("the second refresh never left")
				}
				// The second exchange replaced the receipt the call relied on.
				_, err = store.stateCASForInvocation(ctx, left, key, 1, value)
				storeTestError(t, err, "stale_generation")
				unblock()
				if err := <-done; err != nil {
					t.Fatalf("the second refresh did not complete: %v", err)
				}
				if account, err := store.GetAccount(scope.Plugin, scope.Provider, scope.Account); err != nil ||
					account.Generation != current.Generation+1 {
					t.Fatalf("the second refresh published %+v: %v", account, err)
				}
			case "replacement":
				account, err := store.GetAccount(scope.Plugin, scope.Provider, scope.Account)
				if err != nil {
					t.Fatal(err)
				}
				account.Auth = json.RawMessage(`{"token":"replacement"}`)
				if _, err := store.SaveAccount(account, account.Generation); err != nil {
					t.Fatal(err)
				}
			case "sign out":
				if err := manager.DeleteSubscriptionAccount(ctx, current, ""); err != nil {
					t.Fatal(err)
				}
			}
			_, err = store.stateCASForInvocation(ctx, left, key, 1, value)
			storeTestError(t, err, "stale_generation")
			_, err = store.stateGetForInvocation(ctx, left, key)
			storeTestError(t, err, "stale_generation")
		})
	}
}

func mustJSON(t *testing.T, value any) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}
