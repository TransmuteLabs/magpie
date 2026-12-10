package extension

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
)

type policyTestHost struct {
	decisions []RequestRecoveryResult
	requests  []RequestRecoveryRequest
}

func (host *policyTestHost) HostCall(_ context.Context, method string, params any, out any) error {
	if method != MethodRequestRecover {
		return errors.New("unexpected host method")
	}
	host.requests = append(host.requests, params.(RequestRecoveryRequest))
	if len(host.decisions) == 0 {
		return errors.New("no fixture decision")
	}
	*out.(*RequestRecoveryResult) = host.decisions[0]
	host.decisions = host.decisions[1:]
	return nil
}

type policyRoundTrip func(*http.Request) (*http.Response, error)

func TestInferenceTransportHandoffRequiresSelectedUnpublishedTimeout(t *testing.T) {
	ctx := t.Context()
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	grant := ExecuteOptions{InferenceHandoff: true}
	timeout := context.DeadlineExceeded
	marked := MarkInferenceTransportTimeout(ctx, nil, timeout)
	if !errors.Is(marked, timeout) {
		t.Fatal("lost the transport cause")
	}
	for _, test := range []struct {
		name    string
		ctx     context.Context
		options ExecuteOptions
		err     error
		want    bool
	}{
		{"selected transport timeout", ctx, grant, marked, true},
		{"no host grant", ctx, ExecuteOptions{}, marked, false},
		{"host callback timeout", ctx, grant, timeout, false},
		{"response headers received", ctx, grant, MarkInferenceTransportTimeout(ctx, &http.Response{StatusCode: 200}, timeout), false},
		{"request canceled before handoff", canceled, grant, marked, false},
		{"non-timeout failure", ctx, grant, MarkInferenceTransportTimeout(ctx, nil, io.EOF), false},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := InferenceTransportHandoff(test.ctx, test.options, test.err)
			if (err != nil) != test.want || err != nil && (err.Code != InferenceHandoffCode || err.Outcome != "uncertain") {
				t.Fatalf("handoff=%v, want=%v", err, test.want)
			}
		})
	}
}

func (transport policyRoundTrip) RoundTrip(request *http.Request) (*http.Response, error) {
	return transport(request)
}

func TestInferenceInterruptedHandoffRequiresSelectedUnpublishedReply(t *testing.T) {
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	for _, test := range []struct {
		name    string
		ctx     context.Context
		options ExecuteOptions
		relayed int
		want    bool
	}{
		{"reply ended before its first output", t.Context(), ExecuteOptions{InferenceHandoff: true}, 0, true},
		{"no host grant", t.Context(), ExecuteOptions{}, 0, false},
		{"an execution event was relayed", t.Context(), ExecuteOptions{InferenceHandoff: true}, 1, false},
		{"a negative count proves nothing", t.Context(), ExecuteOptions{InferenceHandoff: true}, -1, false},
		{"request canceled before handoff", canceled, ExecuteOptions{InferenceHandoff: true}, 0, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := InferenceInterruptedHandoff(test.ctx, test.options, test.relayed)
			if (err != nil) != test.want || err != nil && (err.Code != InferenceInterruptedHandoffCode || err.Outcome != "uncertain") {
				t.Fatalf("handoff=%v, want=%v", err, test.want)
			}
		})
	}
}

func TestRequestPolicyDriverPreservesRequestAndUsesOnlyPermits(t *testing.T) {
	host := &policyTestHost{decisions: []RequestRecoveryResult{{Step: "generate", Action: "wait", Retry: true}, {Retry: false, Class: "quota", Scope: "account", Rule: "quota"}}}
	request, _ := http.NewRequest(http.MethodPost, "https://fixture.invalid/generate", strings.NewReader("same business bytes"))
	requests := 0
	transport := policyRoundTrip(func(sent *http.Request) (*http.Response, error) {
		requests++
		body, _ := io.ReadAll(sent.Body)
		if string(body) != "same business bytes" || sent.URL.String() != request.URL.String() || sent.Method != request.Method {
			t.Fatal("request changed")
		}
		return &http.Response{StatusCode: 429, Body: io.NopCloser(strings.NewReader("refused"))}, nil
	})
	response, decision, err := RequestWithPolicy(context.Background(), host, "generate", request, transport, func(response *http.Response) (RequestRecoveryRequest, error) {
		return RequestRecoveryRequest{Facts: RequestFailureFacts{Operation: MethodProviderExecute, Phase: "response", Complete: true}, Evidence: "rejected-before-effect"}, nil
	})
	if err != nil || requests != 2 || len(host.requests) != 2 || decision == nil || decision.Class != "quota" {
		t.Fatalf("calls=%d decision=%+v err=%v", requests, decision, err)
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(response.Body)
	if string(body) != "refused" {
		t.Fatal("refusal body lost")
	}
}

func TestRequestPolicyDriverClassifiesWithoutEvidenceAndDoesNotRetryTransportFailure(t *testing.T) {
	host := &policyTestHost{decisions: []RequestRecoveryResult{{Class: "request-refusal", Scope: "request", Rule: "request"}}}
	request, _ := http.NewRequest(http.MethodGet, "https://fixture.invalid/search", nil)
	classify := func(*http.Response) (RequestRecoveryRequest, error) {
		return RequestRecoveryRequest{Facts: RequestFailureFacts{Operation: MethodModuleCall, Phase: "response", Complete: true}}, nil
	}
	response, decision, err := RequestWithPolicy(context.Background(), host, "search", request, policyRoundTrip(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 401, Body: io.NopCloser(strings.NewReader("bad request"))}, nil
	}), classify)
	if err != nil || decision == nil || decision.Class != "request-refusal" || len(host.requests) != 1 || host.requests[0].Evidence != "" {
		t.Fatalf("%+v %v", decision, err)
	}
	response.Body.Close()
	disconnected := errors.New("connection lost")
	_, _, err = RequestWithPolicy(context.Background(), host, "search", request, policyRoundTrip(func(*http.Request) (*http.Response, error) { return nil, disconnected }), classify)
	if !errors.Is(err, disconnected) || len(host.requests) != 1 {
		t.Fatal("transport error attempted recovery", err)
	}
}
