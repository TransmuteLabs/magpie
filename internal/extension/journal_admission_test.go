package extension

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/yetone/magpie/internal/filelock"
	sdk "github.com/yetone/magpie/pkg/extension"
)

func TestProviderCancellationDuringEventScopeRead(t *testing.T) {
	t.Run("caller", func(t *testing.T) { checkProviderEventScopeReadCancellation(t, nil) })
	t.Run("internal stop", func(t *testing.T) {
		checkProviderEventScopeReadCancellation(t, errors.New("fixture retired this attempt"))
	})
}

func checkProviderEventScopeReadCancellation(t *testing.T, cause error) {
	t.Helper()
	manager, scope := usageManager(t)
	scope.Operation, scope.Attempt = "cancel-during-event-scope-read", 1
	deadline, finish := context.WithTimeout(t.Context(), 15*time.Second)
	defer finish()
	ctx, cancel := context.WithCancelCause(deadline)
	defer cancel(nil)

	// Hold the Store after the accepted receipt. The worker's next event
	// must enter account validation before the request is interrupted.
	var events []string
	_, err := manager.Call(ctx, scope.Plugin, sdk.MethodProviderExecute, scope,
		sdk.ExecuteRequest{Protocol: "chat", Model: "model"}, func(event Event) error {
			events = append(events, event.Name)
			if event.Name == "accepted" {
				unlock := holdPrivateStoreTestLock(t, manager.Store())
				go func() {
					defer unlock()
					stacks := make([]byte, 1<<20)
					poll := time.NewTicker(5 * time.Millisecond)
					defer poll.Stop()
					for {
						for stack := range bytes.SplitSeq(stacks[:runtime.Stack(stacks, true)], []byte("\n\n")) {
							if bytes.Contains(stack, []byte("extension.storeWaitLock(")) &&
								bytes.Contains(stack, []byte("(*Manager).checkInvocationScope(")) {
								cancel(cause)
								return
							}
						}
						select {
						case <-ctx.Done():
							return
						case <-poll.C:
						}
					}
				}()
			}
			return nil
		})
	if len(events) != 1 || events[0] != "accepted" || ctx.Err() != context.Canceled {
		t.Fatalf("scope-read interruption was not reached: events %v, context %v, call %v", events, ctx.Err(), err)
	}
	var outcome *OutcomeError
	wantCaller := cause == nil
	if !errors.As(err, &outcome) || outcome.Outcome != "uncertain" || !errors.Is(err, context.Canceled) ||
		errors.Is(err, ErrProviderRequestCanceled) != wantCaller {
		t.Fatalf("event scope read returned %v (cause %v), want uncertain cancellation, caller = %t", err, errors.Unwrap(err), wantCaller)
	}
	if receipt, err := manager.Store().Operation(scope.Plugin, scope.Operation); err != nil || receipt.Scope != scope || receipt.State != "uncertain" {
		t.Fatalf("terminal receipt = %+v, %v", receipt, err)
	}
}

func TestAccountScopeReadPreservesConcurrentStoreRefusal(t *testing.T) {
	manager := NewManager(t.TempDir())
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	// The Store rejects an invalid account identifier before consulting ctx.
	err := manager.checkInvocationScope(ctx, sdk.Scope{Plugin: "fixture", Provider: "provider", Account: "invalid\x00account"})
	if err == nil || err.Error() != "extension account scope was revoked" {
		t.Fatalf("Store refusal replaced by cancellation: %v", err)
	}
}

func TestProviderEventWindowRefusalDuringCancellation(t *testing.T) {
	manager, scope := usageManager(t)
	scope.Operation, scope.Attempt = "event-window-refusal", 1
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	accepted, refused := false, false
	ctx = context.WithValue(ctx, windowAdmissionKey{}, func(context.Context) error {
		if accepted {
			refused = true
			cancel()
			return context.Canceled
		}
		return nil
	})
	_, err := manager.Call(ctx, scope.Plugin, sdk.MethodProviderExecute, scope,
		sdk.ExecuteRequest{Protocol: "chat", Model: "model"}, func(event Event) error {
			accepted = event.Name == "accepted"
			return nil
		})
	var outcome *OutcomeError
	if !refused || !errors.As(err, &outcome) || outcome.Outcome != "uncertain" ||
		!errors.Is(err, context.Canceled) || errors.Is(err, ErrProviderRequestCanceled) {
		t.Fatalf("event window refusal = %v, refused = %t", err, refused)
	}
}

func TestLeaseDispatchWaitRespectsDeadline(t *testing.T) {
	manager, scope := usageManager(t)
	lease, err := manager.Acquire(t.Context(), scope.Plugin)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()

	lock, err := os.OpenFile(filepath.Join(manager.Namespace(), "private", ".lock"), os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if held, err := filelock.TryShared(lock); err != nil || !held {
		t.Fatalf("fixture could not hold the shared Store lock: %v", err)
	}

	scope.Operation, scope.Attempt = "deadline-before-journal-dispatch", 1
	request := sdk.ExecuteRequest{Protocol: "chat", Model: "model", Body: json.RawMessage(`{}`)}
	ctx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := lease.Call(ctx, sdk.MethodProviderExecute, scope, request, nil)
		done <- err
	}()
	select {
	case err = <-done:
		filelock.Unlock(lock)
	case <-time.After(time.Second):
		t.Error("dispatch claim continued waiting on the Store after the deadline")
		filelock.Unlock(lock)
		err = <-done
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("dispatch claim error = %v, want deadline", err)
	}

	store := NewStore(manager.Namespace())
	entry, err := store.Operation(scope.Plugin, scope.Operation)
	var rpcErr *sdk.Error
	if !errors.As(err, &rpcErr) || rpcErr.Code != "not_found" {
		t.Errorf("canceled dispatch claim left a receipt: %+v, %v", entry, err)
	}

	retry, finish := context.WithTimeout(t.Context(), 5*time.Second)
	defer finish()
	accepted := false
	if _, err := lease.Call(retry, sdk.MethodProviderExecute, scope, request, func(event Event) error {
		if event.Name == "accepted" {
			entry, err := store.OperationContext(retry, scope.Plugin, scope.Operation)
			if err != nil || entry.Scope != scope || entry.State != "accepted" {
				return fmt.Errorf("receipt at acceptance = %+v, %v", entry, err)
			}
			accepted = true
		}
		return nil
	}); err != nil {
		t.Fatal("live dispatch of the same intent:", err)
	}
	if !accepted {
		t.Fatal("live dispatch did not deliver acceptance")
	}
	if entry, err := store.Operation(scope.Plugin, scope.Operation); err != nil || entry.Scope != scope || entry.State != "completed" {
		t.Fatalf("terminal receipt = %+v, %v", entry, err)
	}
}

func TestLeaseAcceptedDispatchRecordsCancellation(t *testing.T) {
	for _, scenario := range []struct {
		name         string
		internalStop error
		eventFailure error
		acquired     bool
	}{
		{name: "request"},
		{name: "acquired-request", acquired: true},
		{name: "internal-stop", internalStop: errors.New("fixture stopped the attempt")},
		{name: "independent-error", eventFailure: context.Canceled},
		{name: "internal-stop-before-client-pipe-close", internalStop: errors.New("fixture stopped the attempt"), eventFailure: ErrProviderRequestCanceled},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			checkLeaseAcceptedCancellation(t, scenario.internalStop, scenario.eventFailure, scenario.acquired)
		})
	}
}

func checkLeaseAcceptedCancellation(t *testing.T, internalStop, eventFailure error, acquired bool) {
	t.Helper()
	manager, scope := usageManager(t)
	scope.Operation, scope.Attempt = "canceled-after-acceptance", 1
	request := sdk.ExecuteRequest{Protocol: "chat", Model: "model", Body: json.RawMessage(`{}`)}
	requestCtx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ctx, stop := context.WithCancelCause(requestCtx)
	defer stop(nil)
	consume := func(event Event) error {
		if event.Name == "accepted" {
			if internalStop != nil {
				stop(internalStop)
			}
			cancel()
			return eventFailure
		}
		return nil
	}
	var err error
	if acquired {
		lease, acquireErr := manager.Acquire(ctx, scope.Plugin)
		if acquireErr != nil {
			t.Fatal(acquireErr)
		}
		defer lease.Close()
		_, err = lease.Call(t.Context(), sdk.MethodProviderExecute, scope, request, consume)
	} else {
		_, err = manager.Call(ctx, scope.Plugin, sdk.MethodProviderExecute, scope, request, consume)
	}
	var outcome *OutcomeError
	if !errors.Is(err, context.Canceled) || !errors.As(err, &outcome) || outcome.Outcome != "uncertain" {
		t.Fatalf("cancel after acceptance returned %v, want uncertain cancellation", err)
	}
	wantRequestCancel := internalStop == nil && eventFailure == nil
	if errors.Is(err, ErrProviderRequestCanceled) != wantRequestCancel {
		t.Fatalf("request cancellation marker = %t, want %t", !wantRequestCancel, wantRequestCancel)
	}
	store := NewStore(manager.Namespace())
	if entry, err := store.Operation(scope.Plugin, scope.Operation); err != nil || entry.Scope != scope || entry.State != "uncertain" {
		t.Fatalf("terminal receipt = %+v, %v", entry, err)
	}
	_, err = manager.Call(t.Context(), scope.Plugin, sdk.MethodProviderExecute, scope, request, nil)
	storeTestError(t, err, "operation_conflict")
}

func TestManagerCloseWaitsForProviderReceipt(t *testing.T) {
	manager, scope := usageManager(t)
	lease, err := manager.Acquire(t.Context(), scope.Plugin)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()

	scope.Operation, scope.Attempt = "close-after-acceptance", 1
	request := sdk.ExecuteRequest{Protocol: "chat", Model: "model", Body: json.RawMessage(`{}`)}
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	callCtx, cancelCall := context.WithCancel(ctx)
	accepted, finished := make(chan struct{}), make(chan struct{})
	var callErr error
	go func() {
		defer close(finished)
		_, callErr = lease.Call(callCtx, sdk.MethodProviderExecute, scope, request, func(event Event) error {
			if event.Name == "accepted" {
				close(accepted)
				<-callCtx.Done()
				return callCtx.Err()
			}
			return nil
		})
	}()
	defer func() {
		cancelCall()
		<-finished
	}()
	select {
	case <-accepted:
	case <-finished:
		t.Fatalf("provider call ended before acceptance: %v", callErr)
	case <-ctx.Done():
		t.Fatal("provider call did not reach acceptance")
	}

	closeDeadline := func() {
		t.Helper()
		wait, stop := context.WithTimeout(ctx, 250*time.Millisecond)
		defer stop()
		if err := manager.Close(wait); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("close with provider receipt still pending = %v, want deadline", err)
		}
	}
	closeDeadline()
	select {
	case <-lease.client.done:
	case <-ctx.Done():
		t.Fatal("close did not stop the worker while the provider receipt was pending")
	}
	closeDeadline()

	store := NewStore(manager.Namespace())
	if entry, err := store.OperationContext(ctx, scope.Plugin, scope.Operation); err != nil || entry.Scope != scope || entry.State != "accepted" {
		t.Fatalf("receipt before releasing the operation owner = %+v, %v", entry, err)
	}
	late := scope
	late.Operation = "preheld-lease-after-close"
	_, err = lease.Call(ctx, sdk.MethodProviderExecute, late, request, nil)
	var outcome *OutcomeError
	if !errors.As(err, &outcome) || outcome.Outcome != "not-started" {
		t.Errorf("pre-held lease called after close = %v, want not-started", err)
	}
	_, err = store.OperationContext(ctx, late.Plugin, late.Operation)
	storeTestError(t, err, "not_found")

	cancelCall()
	if err := manager.Close(ctx); err != nil {
		t.Fatalf("close after releasing the operation owner: %v", err)
	}
	if entry, err := store.OperationContext(ctx, scope.Plugin, scope.Operation); err != nil || entry.Scope != scope || entry.State != "uncertain" {
		t.Fatalf("receipt after close = %+v, %v", entry, err)
	}
	<-finished
	outcome = nil
	if !errors.Is(callErr, context.Canceled) || !errors.As(callErr, &outcome) || outcome.Outcome != "uncertain" {
		t.Errorf("accepted owner returned %v, want uncertain cancellation", callErr)
	}
}
