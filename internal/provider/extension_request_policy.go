package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"time"

	extensionhost "github.com/yetone/magpie/internal/extension"
	"github.com/yetone/magpie/internal/requestpolicy"
	"github.com/yetone/magpie/internal/settings"
	sdk "github.com/yetone/magpie/pkg/extension"
)

var extensionAvailability requestpolicy.Availability

func extensionPolicyContext(ctx context.Context) context.Context {
	if requestpolicy.FromContext(ctx) != nil {
		return ctx
	}
	current, err := settings.SharedChecked()
	if err != nil {
		zero := 0
		current.RequestPolicy = &requestpolicy.Config{Defaults: requestpolicy.Options{MaxTotalRetries: &zero, MaxRetries: &zero}}
	}
	return requestpolicy.WithConfig(ctx, current.RequestPolicy)
}

// ExtensionAvailability is scoped by the same account-generation and package/
// configuration identity as model discovery. An old refusal cannot exclude a
// replacement account, another installed revision, or a separate paid model.
func (selected Provider) ExtensionAvailability(model string, now time.Time) (requestpolicy.Refusal, bool) {
	if !selected.IsExtension() {
		return requestpolicy.Refusal{}, false
	}
	return extensionAvailability.Blocked(selected.Account.extension.cacheKey(), selected.OwnModelID(model), now)
}

func (binding *extensionAccount) permitsFreeInferenceHandoff(ctx context.Context, model string) bool {
	if binding.scope.Account == "" || !binding.manifest.Contract.Has(sdk.RequestInferenceHandoff) {
		return false
	}
	models, known, err := binding.selectedModels(ctx)
	if err != nil || (!known && binding.manifest.Contract.Has(sdk.ModelDiscovery)) {
		return false
	}
	for _, candidate := range models {
		if candidate.ID == model && candidate.Free {
			return true
		}
	}
	return false
}

func (binding *extensionAccount) inferenceHandoff(ctx context.Context, scope sdk.Scope, model string, options sdk.ExecuteOptions, err error) *requestpolicy.Refusal {
	var rpc *sdk.Error
	attempt := extensionAttemptOf(ctx)
	// A transport timeout and a reply cut before its first output are the two
	// unpublished-inference rules an adapter may report.
	if attempt == nil || ctx.Err() != nil || !errors.As(err, &rpc) ||
		!(rpc.Code == sdk.InferenceHandoffCode || rpc.Code == sdk.InferenceInterruptedHandoffCode) ||
		rpc.Outcome != "uncertain" || binding.checkSelected(ctx, true) != nil {
		return nil
	}
	if options.FreeInferenceHandoff && !binding.permitsFreeInferenceHandoff(ctx, model) {
		return nil
	}
	attempt.mu.Lock()
	defer attempt.mu.Unlock()
	if attempt.scope != scope || attempt.accepted || attempt.completed || attempt.err != nil {
		return nil
	}
	refusal := &requestpolicy.Refusal{
		Classification: requestpolicy.Classification{Class: requestpolicy.Outage, Scope: "request", Rule: rpc.Code},
		Step:           "inference", Module: scope.Plugin, Provider: scope.Provider, Account: scope.Account,
		Generation: scope.Generation, Operation: scope.Operation, Attempt: scope.Attempt, Model: model,
		Status: inferenceHandoffStatus(rpc.Code), InferenceHandoff: true, ObservedAt: time.Now(),
		SharedInferenceOperation: options.RequestID != "",
	}
	attempt.refusal = refusal
	return refusal
}

// inferenceHandoffStatus answers the client status of an unpublished-inference
// handoff. A transport that never answered is a gateway timeout; a reply that
// was cut before its first output is a bad gateway.
func inferenceHandoffStatus(rule string) int {
	if rule == sdk.InferenceHandoffCode {
		return http.StatusGatewayTimeout
	}
	return http.StatusBadGateway
}

// inferenceHandoffMessage names the unpublished-inference rule the adapter
// reported.
func inferenceHandoffMessage(rule string) string {
	if rule == sdk.InferenceInterruptedHandoffCode {
		return "Selected route's reply ended before any output was relayed"
	}
	return "Selected route timed out waiting for inference"
}

func (binding *extensionAccount) finalRequestRefusal(ctx context.Context, scope sdk.Scope, model string, result sdk.ExecuteResult, raw json.RawMessage, published bool, config sdk.ConfigSnapshot) (*requestpolicy.Refusal, error) {
	final, err := extensionhost.DecodeFinalExecutionRefusal(binding.manifest, result, raw, model, published || extensionAttemptOf(ctx).Outcome(true) != nil)
	if err != nil || final == nil {
		return nil, err
	}
	var classification requestpolicy.Classification
	handoff := final.Facts.Phase == "admission"
	if handoff {
		classification = requestpolicy.Classification{Class: requestpolicy.Rate, Scope: "request", Rule: "local-admission"}
	} else {
		selectedPolicy, err := requestpolicy.FromContext(ctx).PolicyFor(binding.identity().provider, model, "", requestpolicy.Defaults())
		if err != nil {
			return nil, err
		}
		classification, err = final.ClassifyResponse(selectedPolicy, result.Usage)
		if err != nil {
			return nil, err
		}
	}
	observed := time.Now()
	refusal := &requestpolicy.Refusal{Classification: classification, Step: final.Step, Module: scope.Plugin, Provider: scope.Provider, Account: scope.Account, Generation: scope.Generation, Operation: scope.Operation, Attempt: scope.Attempt, Status: result.Status, Model: model, SentModel: extensionSentModel(result.SentModel), ObservedAt: observed,
		Handoff:  handoff,
		Windows:  final.Windows,
		NoEffect: final.Evidence == "rejected-before-effect" && final.Facts.Complete && final.Facts.Validate() == nil && classification.Class != requestpolicy.Unknown && classification.Scope != "unknown"}
	refusal.WireModelLookup = refusal.RefusesModel() && result.WireModelLookup && refusal.SentModel != "" && binding.manifest.Contract.Has(sdk.ModelDiscovery)
	if !handoff && final.Facts.Complete && final.Facts.Validate() == nil {
		refusal.Observation = requestpolicy.ObserveResponse(final.Facts.Status, final.Facts.Code, final.Facts.Type)
	}
	if refusal.NoEffect && !handoff && binding.manifest.Contract.Has(sdk.FinalRetrySettingsCapability) {
		limits, err := sdk.ReadFinalRetrySettings(config.Values)
		if err != nil {
			return nil, err
		}
		refusal.FinalRetrySettings = &limits
	}
	refusal.SetTiming(final.Facts)
	if refusal.NoEffect {
		extensionAvailability.Remember(binding.cacheKey(), *refusal)
	}
	attempt := extensionAttemptOf(ctx)
	if attempt != nil {
		attempt.mu.Lock()
		refusal.SharedInferenceOperation = attempt.native.operation != ""
		attempt.refusal = refusal
		attempt.mu.Unlock()
	}
	return refusal, nil
}

// FinalRefusal returns only the current selected execution's terminal result.
// Classification callbacks never write this slot.
func (attempt *ExtensionAttempt) FinalRefusal() *requestpolicy.Refusal {
	if attempt == nil {
		return nil
	}
	attempt.mu.Lock()
	defer attempt.mu.Unlock()
	if attempt.refusal == nil {
		return nil
	}
	copy := *attempt.refusal
	return &copy
}
func (attempt *ExtensionAttempt) ClearFinalRefusal() {
	if attempt != nil {
		attempt.mu.Lock()
		attempt.refusal = nil
		attempt.retrying = false
		attempt.mu.Unlock()
	}
}

func (attempt *ExtensionAttempt) RetryFinalRefusal() {
	if attempt == nil {
		return
	}
	attempt.mu.Lock()
	defer attempt.mu.Unlock()
	refusal := attempt.refusal
	attempt.retrying = refusal != nil && refusal.NoEffect && !refusal.Handoff &&
		refusal.Operation == attempt.scope.Operation && refusal.Attempt == attempt.scope.Attempt &&
		attempt.native.operation != "" && attempt.err == nil && !attempt.accepted && !attempt.completed
	attempt.refusal = nil
}

func refusalStatus(refusal *requestpolicy.Refusal) int {
	if refusal.Status >= 400 {
		return refusal.Status
	}
	switch refusal.Class {
	case requestpolicy.Rate, requestpolicy.Quota:
		return http.StatusTooManyRequests
	case requestpolicy.Auth:
		return http.StatusUnauthorized
	case requestpolicy.Outage:
		return http.StatusServiceUnavailable
	default:
		return http.StatusBadRequest
	}
}
func refusalResponseBody(refusal *requestpolicy.Refusal) []byte {
	message := "Upstream refused the selected request (" + string(refusal.Class) + ")"
	if refusal.Handoff {
		message = "Selected route exhausted local admission capacity"
	}
	if refusal.InferenceHandoff {
		message = inferenceHandoffMessage(refusal.Rule)
	}
	body, _ := json.Marshal(map[string]any{"error": map[string]string{"type": string(refusal.Class), "code": refusal.Rule, "message": message}})
	return body
}

func cachedRefusalResponse(ctx context.Context, request *http.Request, scope sdk.Scope, refusal requestpolicy.Refusal) *http.Response {
	extensionBegin(ctx, scope)
	refusal.Observation = requestpolicy.Observation{}
	if attempt := extensionAttemptOf(ctx); attempt != nil {
		attempt.mu.Lock()
		attempt.refusal = &refusal
		attempt.mu.Unlock()
	}
	return &http.Response{StatusCode: refusalStatus(&refusal), Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(bytes.NewReader(refusalResponseBody(&refusal))), Request: request.WithContext(context.WithValue(request.Context(), extensionRefusalResponseKey{}, refusal.Observation))}
}

type extensionRefusalResponseKey struct{}

func ExtensionRefusalObservation(response *http.Response) (requestpolicy.Observation, bool) {
	if response == nil || response.Request == nil {
		return requestpolicy.Observation{}, false
	}
	observation, ok := response.Request.Context().Value(extensionRefusalResponseKey{}).(requestpolicy.Observation)
	return observation, ok
}

func FinalRequestRefusal(ctx context.Context) *requestpolicy.Refusal {
	return extensionAttemptOf(ctx).FinalRefusal()
}
func ClearFinalRequestRefusal(ctx context.Context) { extensionAttemptOf(ctx).ClearFinalRefusal() }

type refusedWireModelsKey struct{}
type refusedWireModels struct {
	refusals []requestpolicy.Refusal
	policy   requestpolicy.Policy
}

// WithRefusedWireModels leaves dispatch admission to the selected SDK transport.
func WithRefusedWireModels(ctx context.Context, refused []requestpolicy.Refusal, policy requestpolicy.Policy) context.Context {
	return context.WithValue(ctx, refusedWireModelsKey{}, refusedWireModels{refusals: refused, policy: policy})
}

// A lookup belongs to the prepared account and uses only the effort controls
// from its actual outgoing body. In particular, discovery receives no prompt.
func (binding *extensionAccount) lookupAllowedWireModel(ctx context.Context, refused []requestpolicy.Refusal, model, protocol string, body []byte) (string, *requestpolicy.Refusal) {
	latest := refused[len(refused)-1]
	if latest.Module != binding.scope.Plugin || latest.Provider != binding.scope.Provider {
		return "", nil
	}
	controls := wireModelControls(protocol, body)
	query := sdk.ModelsRequest{LookupWireModel: &sdk.WireModelLookup{Model: model, Protocol: protocol, Controls: controls}}
	var result struct {
		WireModel string `json:"wireModel"`
	}
	if len(controls) > 0 {
		lookup, err := extensionNetworkContext(ctx, binding.scope)
		if err == nil {
			raw, err := binding.host.Call(extensionhost.WithModelLookupSelection(lookup), binding.scope.Plugin, sdk.MethodProviderModels, binding.scope, query, nil)
			if err == nil && json.Unmarshal(raw, &result) == nil && extensionSentModel(result.WireModel) != "" {
				for _, prior := range refused {
					if prior.Module == latest.Module && prior.Provider == latest.Provider && prior.SentModel == result.WireModel {
						prior.WireModelSkipped = true
						return "", &prior
					}
				}
				return result.WireModel, nil
			}
		}
	}
	// An unresolved sibling cannot use the last permit ahead of a known alternative.
	latest.WireModelSkipped = true
	return "", &latest
}

func wireModelControls(protocol string, body []byte) json.RawMessage {
	// Decode each protocol separately so a field unrelated to its resolver
	// cannot change model selection or enter the discovery request.
	if protocol == "chat" {
		var controls struct {
			Effort string `json:"reasoning_effort,omitempty"`
		}
		if json.Unmarshal(body, &controls) != nil {
			return nil
		}
		raw, _ := json.Marshal(controls)
		return raw
	}
	if protocol != "anthropic" {
		return nil
	}
	type effort struct {
		Effort string `json:"effort,omitempty"`
	}
	type turn struct {
		Role         string  `json:"role"`
		OutputConfig *effort `json:"output_config,omitempty"`
	}
	var controls struct {
		Thinking *struct {
			Type   string  `json:"type"`
			Budget *uint64 `json:"budget_tokens,omitempty"`
		} `json:"thinking,omitempty"`
		OutputConfig *effort `json:"output_config,omitempty"`
		Messages     []turn  `json:"messages,omitempty"`
	}
	if json.Unmarshal(body, &controls) != nil {
		return nil
	}
	controls.Messages = slices.DeleteFunc(controls.Messages, func(t turn) bool { return t.OutputConfig == nil })
	for _, turn := range controls.Messages {
		if turn.Role != "system" {
			return nil
		}
	}
	raw, _ := json.Marshal(controls)
	return raw
}
