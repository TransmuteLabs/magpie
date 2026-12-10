package provider

import (
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"testing"

	extensionhost "github.com/yetone/magpie/internal/extension"
	"github.com/yetone/magpie/internal/requestpolicy"
	sdk "github.com/yetone/magpie/pkg/extension"
)

// inferenceHandoff accepts the two unpublished-inference rules a granted
// adapter may report. The interrupted reply keeps every fence the transport
// timeout has, and only its rule, status and message differ.
func TestInferenceHandoffKeepsTimeoutFencesForInterruptedReply(t *testing.T) {
	host := fixtureExtensionProvider(t, true)
	binding := extensionAccounts()[0].Account.extension
	scope := binding.scope
	scope.Operation, scope.Attempt = "inference-operation", 1
	const (
		timeoutMessage     = "Selected route timed out waiting for inference"
		interruptedMessage = "Selected route's reply ended before any output was relayed"
	)
	granted := sdk.ExecuteOptions{InferenceHandoff: true}
	interrupted := &sdk.Error{Code: sdk.InferenceInterruptedHandoffCode, Message: "fixture reply cut", Outcome: "uncertain"}
	for _, test := range []struct {
		name, message string
		report        *sdk.Error
		options       sdk.ExecuteOptions
		bare, shared  bool
		canceled      bool
		wantStatus    int
		prepare       func(*testing.T, context.Context)
		dispatched    sdk.Scope
	}{
		{name: "transport timeout", report: &sdk.Error{Code: sdk.InferenceHandoffCode, Outcome: "uncertain"}, options: granted, dispatched: scope, message: timeoutMessage, wantStatus: http.StatusGatewayTimeout},
		{name: "interrupted reply", report: interrupted, options: granted, dispatched: scope, message: interruptedMessage, wantStatus: http.StatusBadGateway},
		{name: "interrupted reply for an operation the caller identified", report: interrupted, options: sdk.ExecuteOptions{InferenceHandoff: true, RequestID: "request-fixture"}, dispatched: scope, shared: true, message: interruptedMessage, wantStatus: http.StatusBadGateway},
		{name: "interrupted reply without the journal wrapper", report: interrupted, options: granted, bare: true, dispatched: scope, message: interruptedMessage, wantStatus: http.StatusBadGateway},
		{name: "another code", report: &sdk.Error{Code: "inference_unpublished_other", Outcome: "uncertain"}, options: granted, dispatched: scope},
		{name: "a reply that did not start", report: &sdk.Error{Code: sdk.InferenceInterruptedHandoffCode, Outcome: "not-started"}, options: granted, dispatched: scope},
		{name: "an accepted reply", report: &sdk.Error{Code: sdk.InferenceInterruptedHandoffCode, Outcome: "accepted"}, options: granted, dispatched: scope},
		{name: "a reply without an outcome", report: &sdk.Error{Code: sdk.InferenceInterruptedHandoffCode}, options: granted, dispatched: scope},
		{name: "legacy free grant without the paired capability", report: interrupted, options: sdk.ExecuteOptions{FreeInferenceHandoff: true}, dispatched: scope},
		{name: "canceled request", report: interrupted, options: granted, canceled: true, dispatched: scope},
		{name: "another operation's attempt", report: interrupted, options: granted, dispatched: sdk.Scope{Plugin: scope.Plugin, Provider: scope.Provider, Account: scope.Account, Generation: scope.Generation, Operation: "another-operation", Attempt: 1}},
		{name: "an accepted execution", report: interrupted, options: granted, dispatched: scope, prepare: func(_ *testing.T, ctx context.Context) { extensionAccepted(ctx) }},
		{name: "a completed execution", report: interrupted, options: granted, dispatched: scope, prepare: func(_ *testing.T, ctx context.Context) { extensionCompleted(ctx) }},
		{name: "a recorded outcome", report: interrupted, options: granted, dispatched: scope, prepare: func(_ *testing.T, ctx context.Context) {
			extensionOutcome(ctx, &extensionhost.OutcomeError{Outcome: "uncertain"})
		}},
		{name: "a revoked selection", report: interrupted, options: granted, dispatched: scope, prepare: func(t *testing.T, _ context.Context) {
			host.disabled = true
			t.Cleanup(func() { host.disabled = false })
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := t.Context()
			if test.canceled {
				var cancel context.CancelFunc
				request, cancel = context.WithCancel(request)
				cancel()
			}
			ctx, attempt := WithExtensionAttempt(request)
			extensionBegin(ctx, test.dispatched)
			if test.prepare != nil {
				test.prepare(t, ctx)
			}
			var report error = test.report
			if !test.bare {
				report = &extensionhost.OutcomeError{Outcome: "uncertain", Cause: test.report}
			}
			refusal := binding.inferenceHandoff(ctx, scope, "m1", test.options, report)
			if test.wantStatus == 0 {
				if refusal != nil || attempt.FinalRefusal() != nil {
					t.Fatalf("an ineligible reply was handed off: %+v", refusal)
				}
				return
			}
			want := requestpolicy.Refusal{
				Classification: requestpolicy.Classification{Class: requestpolicy.Outage, Scope: "request", Rule: test.report.Code},
				Step:           "inference", Module: scope.Plugin, Provider: scope.Provider, Account: scope.Account,
				Generation: scope.Generation, Operation: scope.Operation, Attempt: scope.Attempt, Model: "m1",
				Status: test.wantStatus, InferenceHandoff: true, SharedInferenceOperation: test.shared,
			}
			if refusal == nil {
				t.Fatal("a granted unpublished-inference reply was not handed off")
			}
			refusal.ObservedAt = want.ObservedAt
			if !reflect.DeepEqual(*refusal, want) {
				t.Fatalf("refusal=%+v", *refusal)
			}
			if kept := attempt.FinalRefusal(); kept == nil || !reflect.DeepEqual(*kept, want) {
				t.Fatalf("the attempt did not keep its final refusal: %+v", kept)
			}
			if refusalStatus(refusal) != test.wantStatus {
				t.Fatalf("status=%d want=%d", refusalStatus(refusal), test.wantStatus)
			}
			var body map[string]any
			if err := json.Unmarshal(refusalResponseBody(refusal), &body); err != nil {
				t.Fatal(err)
			}
			wanted := map[string]any{"error": map[string]any{"type": "transient-outage", "code": test.report.Code, "message": test.message}}
			if !reflect.DeepEqual(body, wanted) {
				t.Fatalf("refusal body=%s want=%v", refusalResponseBody(refusal), wanted)
			}
		})
	}
}
