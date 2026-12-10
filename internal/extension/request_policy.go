package extension

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"sync"
	"time"

	"github.com/yetone/magpie/internal/netproxy"
	"github.com/yetone/magpie/internal/requestpolicy"
	"github.com/yetone/magpie/internal/settings"
	sdk "github.com/yetone/magpie/pkg/extension"
)

type requestPolicyKey struct{}
type requestPolicyInvocation struct {
	mu     sync.Mutex
	lease  *Lease
	scope  sdk.Scope
	method string
	model  string
	output bool
	steps  map[string]int
}

var errRequestPolicyOutput = errors.New("request output already published")

func beginRequestPolicy(ctx context.Context, lease *Lease, scope sdk.Scope, method string, params any) context.Context {
	if !lease.worker.entry.Manifest.Contract.Has(sdk.RequestPolicy) {
		return ctx
	}
	var selected struct {
		Model string `json:"model"`
	}
	if method == sdk.MethodProviderExecute {
		raw, err := json.Marshal(params)
		if err != nil || json.Unmarshal(raw, &selected) != nil {
			return ctx
		}
	}
	if requestpolicy.FromContext(ctx) == nil {
		current, err := settings.SharedChecked()
		if err != nil {
			zero := 0
			current.RequestPolicy = &requestpolicy.Config{Defaults: requestpolicy.Options{MaxRetries: &zero, MaxTotalRetries: &zero}}
		}
		ctx = requestpolicy.WithConfig(ctx, current.RequestPolicy)
	}
	return context.WithValue(ctx, requestPolicyKey{}, &requestPolicyInvocation{lease: lease, scope: scope, method: method, model: selected.Model, steps: make(map[string]int)})
}

func observeRequestOutput(ctx context.Context, event Event) {
	if event.Name == "accepted" {
		return
	}
	if invocation, ok := ctx.Value(requestPolicyKey{}).(*requestPolicyInvocation); ok {
		invocation.mu.Lock()
		invocation.output = true
		invocation.mu.Unlock()
	}
}

type ExecutionRefusal struct {
	Step     string                 `json:"step"`
	Facts    requestpolicy.Facts    `json:"facts"`
	Rules    []requestpolicy.Rule   `json:"rules"`
	Evidence string                 `json:"evidence"`
	Windows  []requestpolicy.Window `json:"windows"`
}

func (m *Manager) checkFinalExecutionRefusal(ctx context.Context, manifest sdk.Manifest, raw json.RawMessage) error {
	var result sdk.ExecuteResult
	if err := json.Unmarshal(raw, &result); err != nil {
		return errors.New("invalid final execution result")
	}
	var model string
	var published bool
	invocation, _ := ctx.Value(requestPolicyKey{}).(*requestPolicyInvocation)
	if invocation != nil {
		invocation.mu.Lock()
		model, published = invocation.model, invocation.output
		invocation.mu.Unlock()
	}
	final, err := DecodeFinalExecutionRefusal(manifest, result, raw, model, published)
	if err != nil || final == nil || final.Evidence != "rejected-before-effect" || !modelRefusalHasEffect(result.Usage) {
		return err
	}
	// Resolve the same public provider and wire-model override used at dispatch.
	// A transferred subscription is pinned to its owner revision for this call.
	if invocation == nil {
		return errors.New("metered final refusal requires its selected execution")
	}
	var owners []SubscriptionOwner
	if revision, _ := SubscriptionOwnerRevision(ctx); revision != "" {
		owners, err = m.store.SubscriptionOwners(ctx)
		if err != nil {
			return err
		}
		if err := checkSubscriptionOwner(ctx, invocation.scope, owners); err != nil {
			return err
		}
	}
	provider := ResolveSubscriptionLogin(owners, invocation.scope).Provider
	policy, err := requestpolicy.FromContext(ctx).PolicyFor(provider, model, "", requestpolicy.Defaults())
	if err != nil {
		return err
	}
	_, err = final.ClassifyResponse(policy, result.Usage)
	return err
}

// ClassifyResponse applies the selected response policy before the journal or
// provider bridge can publish a model refusal as a no-effect execution.
func (final *ExecutionRefusal) ClassifyResponse(policy requestpolicy.Policy, usage *sdk.Usage) (requestpolicy.Classification, error) {
	class := policy.ClassifyVendor(final.Facts, final.Rules)
	if class.Class == requestpolicy.Request && class.Scope == "model" && final.Evidence == "rejected-before-effect" && modelRefusalHasEffect(usage) {
		return class, errors.New("model refusal contradicted current execution usage")
	}
	return class, nil
}

// modelRefusalHasEffect checks current execution work that contradicts a
// model handoff. Prompt inspection and deferred counts from an earlier step
// can accompany a rejection before execution.
func modelRefusalHasEffect(totals *sdk.Usage) bool {
	if totals == nil {
		return false
	}
	if totals.OutputTokens > 0 || totals.CacheWriteTokens > 0 || totals.Cost > 0 {
		return true
	}
	facts := totals.Facts
	if facts == nil {
		return false
	}
	for _, count := range []*int64{facts.OutputTokens, facts.ReasoningTokens, facts.CacheWriteTokens, facts.CacheWrite1hTokens} {
		if count != nil && *count > 0 {
			return true
		}
	}
	return facts.Credits != nil && *facts.Credits > 0 || facts.Cost != nil && facts.Cost.Amount > 0
}

// DecodeFinalExecutionRefusal checks the same boundary for journal completion
// and route disposition.
func DecodeFinalExecutionRefusal(manifest sdk.Manifest, result sdk.ExecuteResult, raw json.RawMessage, model string, published bool) (*ExecutionRefusal, error) {
	if result.Refusal == nil {
		return nil, nil
	}
	if manifest.Contract.Version.Minor < 12 || !manifest.Contract.Has(sdk.RequestPolicy) || result.Outcome != "not-started" || published {
		return nil, errors.New("final refusal contradicted the execution boundary")
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || len(fields["refusal"]) > 128*1024 {
		return nil, errors.New("invalid final refusal")
	}
	var final ExecutionRefusal
	decoder := json.NewDecoder(bytes.NewReader(fields["refusal"]))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&final) != nil || !sdk.ValidID(final.Step) || final.Facts.Status != result.Status ||
		final.Facts.Operation != sdk.MethodProviderExecute || len(final.Windows) > 64 || len(final.Rules) > 64 {
		return nil, errors.New("invalid final refusal facts")
	}
	if final.Evidence != "" && final.Evidence != "rejected-before-effect" {
		return nil, errors.New("final execution refusal requires whole-operation rejection evidence")
	}
	switch final.Facts.Phase {
	case "admission":
		if !manifest.Contract.Has(sdk.RequestHandoff) || final.Facts.Status != http.StatusTooManyRequests ||
			final.Evidence != "rejected-before-effect" || !final.Facts.Complete || final.Facts.Validate() != nil ||
			len(final.Windows) != 0 || len(final.Rules) != 0 || result.Usage != nil {
			return nil, errors.New("invalid local admission handoff")
		}
	case "response":
	default:
		return nil, errors.New("invalid final refusal phase")
	}
	seen := map[string]bool{}
	for _, window := range final.Windows {
		if window.Validate() != nil || seen[window.ID] || !window.Applies(model) {
			return nil, errors.New("invalid final refusal window applicability")
		}
		seen[window.ID] = true
	}
	return &final, nil
}

func (m *Manager) checkRequestPolicy(ctx context.Context, invocation *requestPolicyInvocation) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := netproxy.Held(ctx); err != nil {
		return "", err
	}
	if err := checkWindowAdmission(ctx); err != nil {
		return "", err
	}
	lease := invocation.lease
	if lease.closed.Load() || lease.ctx.Err() != nil {
		return "", errors.New("request policy lease was revoked")
	}
	// The recovery belongs to a call that already reached its worker, so a
	// completed credential refresh does not revoke it.
	if err := m.checkInvocationScope(ctx, invocation.scope); err != nil {
		return "", err
	}
	if err := m.checkActiveConfig(ctx, lease.worker.entry, lease.worker.config); err != nil {
		return "", err
	}
	owners, err := m.store.SubscriptionOwners(ctx)
	if err != nil {
		return "", err
	}
	if err := checkSubscriptionOwner(ctx, invocation.scope, owners); err != nil {
		return "", err
	}
	invocation.mu.Lock()
	defer invocation.mu.Unlock()
	if invocation.output {
		return "", errRequestPolicyOutput
	}
	return ResolveSubscriptionLogin(owners, invocation.scope).Provider, nil
}

func requestPolicyFailureReason(ctx context.Context, err error) string {
	if ctx.Err() != nil {
		return "canceled"
	}
	if errors.Is(err, errRequestPolicyOutput) {
		return "unsafe"
	}
	return "revoked"
}

func (manager *Manager) requestSafety(ctx context.Context, invocation *requestPolicyInvocation, evidence string, complete bool) requestpolicy.Safety {
	safety := requestpolicy.Safety{NoEffect: complete && evidence != ""}
	invocation.mu.Lock()
	safety.OutputStarted = invocation.output
	invocation.mu.Unlock()
	if evidence != "rejected-before-effect" {
		return safety
	}
	operation, err := manager.store.OperationContext(ctx, invocation.scope.Plugin, invocation.scope.Operation)
	if err != nil || operation.Scope != invocation.scope {
		safety.Uncertain = true
		return safety
	}
	switch operation.State {
	case "dispatched":
	case "accepted":
		safety.Accepted = true
	default:
		safety.Uncertain = true
	}
	return safety
}

func (m *Manager) recoverRequest(ctx context.Context, scope sdk.Scope, raw json.RawMessage, authority hostAuthority) (any, error) {
	invocation, ok := ctx.Value(requestPolicyKey{}).(*requestPolicyInvocation)
	if !ok || invocation.scope != scope || invocation.method != authority.method ||
		authority.manifest.Contract.Version.Minor < 12 || !authority.manifest.Contract.Has(sdk.RequestPolicy) ||
		(scope.Provider == "" || authority.method != sdk.MethodProviderExecute && authority.method != sdk.MethodToolCall && authority.method != sdk.MethodModuleCall) {
		return nil, errors.New("request recovery requires its negotiated selected invocation")
	}
	var request struct {
		Step     string               `json:"step"`
		Facts    requestpolicy.Facts  `json:"facts"`
		Rules    []requestpolicy.Rule `json:"rules"`
		Evidence string               `json:"evidence"`
	}
	if !decodeHostParams(raw, &request) || !sdk.ValidID(request.Step) || len(request.Step) > 128 || request.Facts.Validate() != nil ||
		request.Facts.Operation != authority.method || request.Facts.Phase != "response" || len(request.Rules) > 64 ||
		request.Evidence != "" && request.Evidence != "read-only" && request.Evidence != "rejected-before-effect" {
		return nil, errors.New("invalid bounded request recovery evidence")
	}
	budget := requestpolicy.FromContext(ctx)
	providerID := ResolveSubscriptionLogin(nil, scope).Provider
	result := sdk.RequestRecoveryResult{Step: request.Step, Action: requestpolicy.ActionTerminal, Reason: "revoked", Class: string(requestpolicy.Unknown), Scope: "unknown"}
	finishResult := func() sdk.RequestRecoveryResult {
		if budget != nil {
			result.TotalRetries, result.ProviderRetries = budget.Counts(providerID)
		}
		return result
	}
	defer func() { m.recordRequestPolicy(scope, finishResult()) }()
	publicID, err := m.checkRequestPolicy(ctx, invocation)
	if err != nil {
		result.Reason = requestPolicyFailureReason(ctx, err)
		return nil, err
	}
	providerID = publicID
	if budget == nil {
		result.Reason = "budget-unavailable"
		return nil, errors.New("request policy budget is unavailable")
	}
	policy, err := budget.PolicyFor(providerID, invocation.model, "", requestpolicy.Defaults())
	if err != nil {
		result.Reason = "policy-unavailable"
		return nil, err
	}
	classification := policy.ClassifyVendor(request.Facts, request.Rules)
	invocation.mu.Lock()
	attempt, exists := invocation.steps[request.Step]
	if !exists && len(invocation.steps) >= 64 {
		invocation.mu.Unlock()
		result.Reason = "step-limit"
		return nil, errors.New("too many request policy steps")
	}
	invocation.steps[request.Step] = attempt + 1
	invocation.mu.Unlock()
	// Classification is not evidence. Unknown/incomplete envelopes cannot
	// authorize a repeat, regardless of an operator's configured retry count.
	safety := m.requestSafety(ctx, invocation, request.Evidence, request.Facts.Complete)
	if ctx.Err() != nil {
		result.Reason = "canceled"
		return nil, ctx.Err()
	}
	decision := budget.Disposition(policy, request.Facts, classification, safety, attempt)
	if classification.Class == requestpolicy.Auth {
		decision.Reason = "auth-recovery-unavailable"
	}
	result = sdk.RequestRecoveryResult{Step: request.Step, Action: decision.Action, Retry: false, Reason: decision.Reason, Class: string(decision.Class), Scope: decision.Scope, Rule: decision.Rule, Attempt: attempt}
	if !decision.NextAllowed.IsZero() {
		result.NextAllowedAt = decision.NextAllowed.UTC().Format(time.RFC3339Nano)
	}
	if !decision.Retry {
		if result.Action == requestpolicy.ActionNext {
			result.Action = requestpolicy.ActionTerminal
		}
		return finishResult(), nil
	}
	if err := budget.Wait(ctx, policy, decision, nil); err != nil {
		if ctx.Err() != nil {
			result.Action = requestpolicy.ActionTerminal
			result.Reason = "canceled"
			return nil, ctx.Err()
		}
		result.Reason = "budget-exhausted"
		result.Action = requestpolicy.ActionTerminal
		return finishResult(), nil
	}
	if _, err := m.checkRequestPolicy(ctx, invocation); err != nil {
		result.Action = requestpolicy.ActionTerminal
		result.Reason = requestPolicyFailureReason(ctx, err)
		return nil, err
	}
	safety = m.requestSafety(ctx, invocation, request.Evidence, request.Facts.Complete)
	if ctx.Err() != nil {
		result.Action = requestpolicy.ActionTerminal
		result.Reason = "canceled"
		return nil, ctx.Err()
	}
	if safety.Accepted || safety.Uncertain || safety.OutputStarted {
		result.Action = requestpolicy.ActionTerminal
		result.Reason = "unsafe"
		return finishResult(), nil
	}
	result.Retry = true
	result.Action = requestpolicy.ActionWait
	return finishResult(), nil
}

func (m *Manager) recordRequestPolicy(scope sdk.Scope, result sdk.RequestRecoveryResult) {
	m.mu.Lock()
	sink := m.diagnosticLog
	m.mu.Unlock()
	if sink != nil {
		sink(moduleDiagnostic{Plugin: scope.Plugin, Provider: scope.Provider, Account: scope.Account, Operation: scope.Operation, Attempt: scope.Attempt, RequestPolicy: &result})
		return
	}
	log.Printf("extension request policy: module=%q provider=%q account=%q generation=%d operation=%q step=%q action=%q class=%q scope=%q rule=%q nextAllowedAt=%q reason=%q attempt=%d totalRetries=%d providerRetries=%d retry=%t",
		scope.Plugin, scope.Provider, scope.Account, scope.Generation, scope.Operation, result.Step, result.Action, result.Class, result.Scope, result.Rule, result.NextAllowedAt, result.Reason, result.Attempt, result.TotalRetries, result.ProviderRetries, result.Retry)
}
