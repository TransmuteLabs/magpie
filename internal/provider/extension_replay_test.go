package provider

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	extensionhost "github.com/yetone/magpie/internal/extension"
	"github.com/yetone/magpie/internal/requestpolicy"
	sdk "github.com/yetone/magpie/pkg/extension"
)

func TestNativeRetryReceiptRequiresTheSameProvedSelection(t *testing.T) {
	base := sdk.Scope{Plugin: "fixture", Provider: "vendor", Account: "first", Generation: 1,
		Session: "session", Operation: "request-original", Attempt: 1}
	native := extensionNativeDispatch{operation: base.Operation, binding: "binding", model: "free-model"}
	for _, test := range []struct {
		name   string
		change func(*ExtensionAttempt, *sdk.Scope, *extensionNativeDispatch)
		retry  bool
	}{
		{name: "same selection", retry: true},
		{name: "another request", change: func(_ *ExtensionAttempt, scope *sdk.Scope, native *extensionNativeDispatch) {
			scope.Operation = "request-other"
			native.operation = scope.Operation
		}},
		{name: "another model", change: func(_ *ExtensionAttempt, _ *sdk.Scope, native *extensionNativeDispatch) {
			native.model = "other-model"
		}},
		{name: "another binding", change: func(_ *ExtensionAttempt, _ *sdk.Scope, native *extensionNativeDispatch) {
			native.binding = "other-binding"
		}},
		{name: "changed account generation", change: func(_ *ExtensionAttempt, scope *sdk.Scope, _ *extensionNativeDispatch) {
			scope.Generation++
		}},
		{name: "accepted", change: func(attempt *ExtensionAttempt, _ *sdk.Scope, _ *extensionNativeDispatch) {
			attempt.accepted = true
		}},
		{name: "missing proof", change: func(attempt *ExtensionAttempt, _ *sdk.Scope, _ *extensionNativeDispatch) {
			attempt.refusal.NoEffect = false
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, attempt := WithExtensionAttempt(t.Context())
			first := extensionBeginDispatch(ctx, base, native)
			attempt.refusal = &requestpolicy.Refusal{Operation: first.Operation, Attempt: first.Attempt, NoEffect: true}
			selected, dispatch := base, native
			if test.change != nil {
				test.change(attempt, &selected, &dispatch)
			}
			attempt.RetryFinalRefusal()
			otherContext, _ := WithExtensionAttempt(t.Context())
			if other := extensionBeginDispatch(otherContext, selected, dispatch); other != selected {
				t.Fatalf("retry receipt escaped into another request: %+v", other)
			}
			second := extensionBeginDispatch(ctx, selected, dispatch)
			if (second.Operation != selected.Operation) != test.retry {
				t.Fatalf("unexpected retry receipt: initial=%+v next=%+v", selected, second)
			}
			if third := extensionBeginDispatch(ctx, selected, dispatch); third != selected {
				t.Fatalf("one refusal authorized more than one retry: %+v", third)
			}
		})
	}
}

func TestExtensionProviderNativeReplayAfterReauthKeepsOriginalOperation(t *testing.T) {
	host := fixtureExtensionProvider(t, true)
	provider := extensionAccounts()[0]
	var scopes []sdk.Scope
	executions := 0
	host.call = func(_ context.Context, method string, scope sdk.Scope, _ any, _ func(extensionhost.Event) error) (json.RawMessage, error) {
		if method != sdk.MethodProviderExecute {
			t.Errorf("unexpected method: %s", method)
			return nil, errors.New("unexpected extension method")
		}
		scopes = append(scopes, scope)
		if _, err := host.store.Journal(scope, "dispatched"); err != nil {
			return nil, err
		}
		executions++
		if _, err := host.store.Journal(scope, "completed"); err != nil {
			return nil, err
		}
		return json.RawMessage(`{"status":204,"outcome":"completed"}`), nil
	}
	native := extensionhost.WithRequestMetadata(context.Background(), extensionhost.RequestMetadata{
		Plugin: host.manifest.ID, CallerID: "host-caller", RequestID: "1",
	})
	send := func() (*ExtensionAttempt, error) {
		ctx, attempt := WithExtensionAttempt(native)
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, provider.Chat+"/chat/completions",
			strings.NewReader(`{"model":"m1"}`))
		if err != nil {
			return attempt, err
		}
		request.Header.Set(ConversationHeader, "native-session")
		response, err := provider.Do(http.DefaultClient, request)
		if err == nil {
			_, err = io.Copy(io.Discard, response.Body)
			closeErr := response.Body.Close()
			if err == nil {
				err = closeErr
			}
		}
		return attempt, err
	}
	if _, err := send(); err != nil || executions != 1 {
		t.Fatalf("first native operation: executions=%d error=%v", executions, err)
	}
	scope, _ := provider.ExtensionScope()
	if _, err := host.store.SaveAccount(extensionhost.Account{Plugin: scope.Plugin, Provider: scope.Provider,
		ID: scope.Account, Auth: json.RawMessage(`{"access":"reauthenticated"}`)}, scope.Generation); err != nil {
		t.Fatal(err)
	}
	provider = extensionAccounts()[0]
	attempt, err := send()
	var conflict *sdk.Error
	if !errors.As(err, &conflict) || conflict.Code != "operation_conflict" || conflict.Outcome != "completed" ||
		executions != 1 || len(scopes) != 2 {
		t.Fatalf("reauthenticated native retry executed again: executions=%d scopes=%+v error=%v", executions, scopes, err)
	}
	if scopes[0].Operation != scopes[1].Operation || scopes[0].Generation == scopes[1].Generation {
		t.Fatalf("native identity or account generation was not preserved: %+v", scopes)
	}
	if attempt.Outcome(false) == nil {
		t.Fatal("completed conflict after reauthentication became eligible for fallback")
	}
	entry, err := host.store.Operation(scope.Plugin, scopes[0].Operation)
	if err != nil || entry.Scope != scopes[0] || entry.State != "completed" {
		t.Fatalf("retry replaced the original fenced journal scope: %+v %v", entry, err)
	}
}
