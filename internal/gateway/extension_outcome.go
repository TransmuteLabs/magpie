package gateway

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"

	extensionhost "github.com/yetone/magpie/internal/extension"
	"github.com/yetone/magpie/internal/provider"
	"github.com/yetone/magpie/internal/usage"
	sdk "github.com/yetone/magpie/pkg/extension"
)

type decisionOperationError struct {
	cause     error
	module    string
	operation string
}

func (failure *decisionOperationError) Error() string {
	return failure.cause.Error() + "; automatic replay stopped; inspect the operation before retrying"
}

func (failure *decisionOperationError) Unwrap() error { return failure.cause }

func terminalExtensionError(err error) bool {
	var outcome *extensionhost.OutcomeError
	var rpc *sdk.Error
	return errors.As(err, &outcome) && terminalExtensionOutcome(outcome.Outcome) ||
		errors.As(err, &rpc) && terminalExtensionOutcome(rpc.Outcome)
}

func terminalExtensionOutcome(outcome string) bool {
	return outcome == "accepted" || outcome == "uncertain" || outcome == "completed"
}

func extensionAllowsWireRetry(ctx context.Context) bool {
	return provider.ExtensionOutcome(ctx, true) == nil && provider.FinalRequestRefusal(ctx) == nil
}

// Read through the refusal and join its receipt before interpreting the
// body as permission to try a different request shape.
func readRetryRefusal(ctx context.Context, res *http.Response) ([]byte, bool) {
	body, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	res.Body.Close()
	res.Body = io.NopCloser(bytes.NewReader(body))
	return body, extensionAllowsWireRetry(ctx)
}

// Retry paths that only peek at ordinary HTTP errors still need to join
// an SDK error's receipt before learning from it.
func peekRetryRefusal(ctx context.Context, p provider.Provider, res *http.Response) ([]byte, bool) {
	if p.IsExtension() {
		return readRetryRefusal(ctx, res)
	}
	return peekError(res), true
}

var errGatewayAttemptStopped = errors.New("gateway stopped its upstream attempt")

func clientCanceledExtensionOutcome(ctx context.Context, outcome error) bool {
	return context.Cause(ctx) == context.Canceled && errors.Is(outcome, extensionhost.ErrProviderRequestCanceled)
}

func clientCanceledExtensionTry(ctx context.Context, outcome error, call *Call, hw *holdWriter) bool {
	return clientCanceledExtensionOutcome(ctx, outcome) && (call.Status >= 400 || call.Error == "") &&
		!hw.ended && hw.stuck == "" && hw.failure == 0 && !hw.refused && hw.looped == "" && !hw.relooped && !hw.slow && !hw.handedOver &&
		hw.upstreamFailure.snapshot() == (usage.UpstreamFailure{})
}

func bindProjectRefusal(writer *holdWriter, attempt *provider.ExtensionAttempt, selected provider.Provider) {
	if scope, ok := selected.ExtensionScope(); ok && scope.Plugin == "opencode" {
		writer.takeProjectRefusal = func() *sdk.Error { return attempt.TakeProjectRefusal(scope) }
	}
}

func writeProjectRefusal(w http.ResponseWriter, kept *keptAlive, proto provider.Protocol, message, code string) {
	if !kept.sent {
		w.Header().Set("X-Should-Retry", "false")
		writeErrorSaid(w, proto, http.StatusBadRequest, message, code, nil)
		return
	}
	stream := newSSEWriter(w)
	stream.begun = true
	makeEncoder(proto, stream, &Request{Model: kept.model}).event(Event{
		Kind: KError, Status: http.StatusBadRequest, Text: message, Code: code,
		Said: []byte(`{"error":{"type":"invalid_request_error"}}`),
	})
}

func decisionFailure(err error, attempt *provider.ExtensionAttempt) error {
	if err == nil {
		return nil
	}
	var failure *decisionOperationError
	if errors.As(err, &failure) {
		return err
	}
	outcome := attempt.Outcome(true)
	if !terminalExtensionError(err) && !terminalExtensionError(outcome) {
		return err
	}
	failure = &decisionOperationError{cause: errors.Join(err, outcome)}
	if attempt != nil {
		failure.module, failure.operation = attempt.Operation()
	}
	return failure
}

func decisionFailureHeaders(header http.Header, err error) {
	header.Set("X-Should-Retry", "false")
	var failure *decisionOperationError
	if errors.As(err, &failure) && failure.operation != "" {
		header.Set("X-Magpie-Operation", failure.operation)
		header.Set("X-Magpie-Extension", failure.module)
	}
}

func sharedClassifierError(err error) error {
	var failure *decisionOperationError
	if errors.As(err, &failure) {
		return &decisionOperationError{cause: failure.cause}
	}
	return err
}

func extensionSideOutcome(ctx context.Context, writer http.ResponseWriter, attempt *provider.ExtensionAttempt, failed bool) (int, error) {
	outcome := attempt.Outcome(failed)
	if outcome == nil {
		return 0, nil
	}
	if clientCanceledExtensionOutcome(ctx, outcome) {
		return usage.StatusCanceled, errors.New(usage.AgentCanceled)
	}
	module, operation := attempt.Operation()
	writer.Header().Set("X-Should-Retry", "false")
	if operation != "" {
		writer.Header().Set("X-Magpie-Operation", operation)
		writer.Header().Set("X-Magpie-Extension", module)
	}
	return http.StatusConflict, fmt.Errorf("%w; automatic replay stopped; inspect the operation before retrying", outcome)
}

func extensionOperationFailure(writer http.ResponseWriter, alive *keptAlive, protocol provider.Protocol, model string, streaming bool, outcome error, attempt *provider.ExtensionAttempt) (int, string) {
	message := outcome.Error() + "; automatic replay stopped; inspect the operation before retrying"
	module, operation := attempt.Operation()
	if operation != "" {
		writer.Header().Set("X-Magpie-Operation", operation)
		writer.Header().Set("X-Magpie-Extension", module)
		message += " (" + operation + ")"
	}
	writer.Header().Set("X-Should-Retry", "false")
	if streaming {
		streamError(writer, protocol, model, http.StatusConflict, message)
	} else {
		failTo(writer, alive, protocol, http.StatusConflict, message)
	}
	return http.StatusConflict, message
}
