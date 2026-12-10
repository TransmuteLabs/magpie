package gateway

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/yetone/magpie/internal/provider"
	"github.com/yetone/magpie/internal/requestpolicy"
	"github.com/yetone/magpie/internal/settings"
)

// compactedText is the summary in a compaction Codex was answered with.
func compactedText(t *testing.T, body string) string {
	t.Helper()
	for _, e := range events(body) {
		if e["type"] != "response.output_item.done" {
			continue
		}
		item := e["item"].(map[string]any)
		enc, _ := item["encrypted_content"].(string)
		if item["type"] != "compaction" || !strings.HasPrefix(enc, magpieCompaction) {
			t.Fatalf("not magpie's compaction: %s", body)
		}
		b, _ := base64.StdEncoding.DecodeString(strings.TrimPrefix(enc, magpieCompaction))
		return string(b)
	}
	t.Fatalf("no compaction: %s", body)
	return ""
}

const compact404Request = `{"model":"fake/m1","stream":true,"store":false,"include":["reasoning.encrypted_content"],
  "input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"fix the login bug"}]},
  {"type":"reasoning","id":"rs_1","summary":[]},
  {"type":"function_call","id":"fc_1","call_id":"call_1","name":"shell","arguments":"{\"cmd\":\"ls\"}"},
  {"type":"function_call_output","call_id":"call_1","output":"main.go"},
  {"type":"message","role":"assistant","content":[{"type":"output_text","text":"I fixed main.go"}]},
  {"type":"message","role":"user","content":[{"type":"input_text","text":"now add a test"}]},
  {"type":"compaction_trigger"}]}`

const relay404 = `{"error":{"message":"Upstream request failed","type":"upstream_error"}}`

func TestCompactionPassesRoleRefusalWithoutReplanning(t *testing.T) {
	refusedStream := "event: error\ndata: " + `{"type":"error","error":{"type":"invalid_request_error","message":"System messages are not allowed"}}` + "\n\n"
	for _, tc := range []struct {
		name    string
		repeats int
		reply   reply
	}{
		{"exhausted", 0, reply{400, "application/json", sub2apiSystem400}},
		{"permit available", 1, reply{400, "application/json", sub2apiSystem400}},
		{"stream refusal", 1, reply{200, "text/event-stream", refusedStream}},
		{"retry after", 1, reply{429, "application/json", `{"error":{"message":"rate limited"}}`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fresh(t)
			a := &scripted{replies: []reply{tc.reply}, limited: http.Header{"Retry-After": {"37"}}}
			b := &scripted{replies: []reply{{200, "text/event-stream", summaryReply}}}
			responsesOn(t, "a", a)
			responsesOn(t, "b", b)
			passOn(t, "a")
			refusalGroup(t, "a/m", "b/m")
			current := settings.Load()
			current.RequestPolicy = &requestpolicy.Config{Providers: map[string]requestpolicy.Options{
				"a": {MaxRetries: &tc.repeats},
			}}
			if err := settings.Save(current); err != nil {
				t.Fatal(err)
			}
			got := httptest.NewRecorder()
			codexServe(got, strings.Replace(systemCompaction, "fake/m1", "group/g", 1))
			if a.n != 1 || b.n != 0 || got.Code != tc.reply.code || got.Body.String() != tc.reply.body {
				t.Fatalf("pass provider sent %d, sibling sent %d, HTTP %d: %s", a.n, b.n, got.Code, got.Body)
			}
			if !strings.HasPrefix(got.Header().Get("Content-Type"), tc.reply.ctype) {
				t.Errorf("unexpected Content-Type %q", got.Header().Get("Content-Type"))
			}
			if tc.reply.code == 429 && got.Header().Get("Retry-After") != "37" {
				t.Fatal("lost pass provider's Retry-After")
			}
		})
	}
}

func TestStandaloneCompactionPassStreamRefusalReturnsJSON(t *testing.T) {
	fresh(t)
	a := &scripted{replies: []reply{{200, "text/event-stream", sse(`data: {"type":"error","message":"System messages are not allowed"}`)}}}
	b := &scripted{replies: []reply{{200, "text/event-stream", summaryReply}}}
	responsesOn(t, "a", a)
	responsesOn(t, "b", b)
	passOn(t, "a")
	refusalGroup(t, "a/m", "b/m")
	code, body := post(t, "/v1/responses/compact", `{"model":"group/g","input":"remember this"}`)
	if code != http.StatusBadGateway || !strings.Contains(body, `"message":"System messages are not allowed"`) || a.n != 1 || b.n != 0 {
		t.Fatalf("pass provider sent %d, sibling sent %d, HTTP %d: %s", a.n, b.n, code, body)
	}
}

func TestCompactionToolOnlyPassRepairsOnAnsweringSelection(t *testing.T) {
	for _, repeats := range []int{0, 1} {
		t.Run(fmt.Sprint("retries=", repeats), func(t *testing.T) {
			fresh(t)
			a := &scripted{replies: []reply{{200, "text/event-stream", deepseekCalls(provider.Responses)}, {200, "text/event-stream", summaryReply}}}
			b := &scripted{replies: []reply{{200, "text/event-stream", summaryReply}}}
			responsesOn(t, "a", a)
			responsesOn(t, "b", b)
			passOn(t, "a")
			refusalGroup(t, "a/m", "b/m")
			current := settings.Load()
			current.RequestPolicy = &requestpolicy.Config{Providers: map[string]requestpolicy.Options{"a": {MaxRetries: &repeats}}}
			if err := settings.Save(current); err != nil {
				t.Fatal(err)
			}
			code, body := codexPost(t, strings.Replace(systemCompaction, "fake/m1", "group/g", 1))
			if code != 200 || a.n != 1+repeats || b.n != 0 {
				t.Fatalf("pass provider sent %d, sibling sent %d, HTTP %d: %s", a.n, b.n, code, body)
			}
			summary := compactedText(t, body)
			if repeats == 1 && summary != "SUMMARY" || repeats == 0 && !strings.Contains(summary, "fix the login bug") {
				t.Fatalf("unexpected checkpoint: %s", summary)
			}
		})
	}
}

func TestCompactionRoleRepairImageRefitUsesBudget(t *testing.T) {
	oldImage := `{"type":"input_image","image_url":"data:image/png;base64,` + strings.Repeat("AAAA", 4096) + `"}`
	history := strings.Replace(systemCompaction, `{"type":"input_text","text":"fix the login bug"}`,
		`{"type":"input_text","text":"fix the login bug"},`+oldImage, 1)
	history = strings.Replace(history, `{"type":"compaction_trigger"}`,
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"keep latest"},{"type":"input_image","image_url":"data:image/png;base64,AAAB"}]},{"type":"compaction_trigger"}`, 1)
	for _, cap := range []struct{ name, refusal, marker string }{
		{"bytes", `{"error":{"message":"Request body exceeds 8192 bytes"}}`, imageLeftOut},
		{"count", `{"error":{"message":"Coarena: A request may carry at most 1 images."}}`, imageOverCap},
	} {
		for _, tc := range []struct {
			name           string
			total, repeats int
			calls          int
			refuseRefit    bool
		}{
			{"root exhausted", 1, 2, 2, false},
			{"selection exhausted", 2, 1, 2, false},
			{"refit permitted", 2, 2, 3, false},
			{"refit spends last permit", 2, 3, 3, true},
		} {
			t.Run(cap.name+"/"+tc.name, func(t *testing.T) {
				up := &respUp{reply: func(w http.ResponseWriter, r *http.Request, n int) {
					switch n {
					case 1:
						refuseWith(400, sub2apiSystem400)(w)
					case 2:
						refuseWith(400, cap.refusal)(w)
					default:
						if n == 3 && tc.refuseRefit {
							refuseWith(404, relay404)(w)
							return
						}
						w.Header().Set("Content-Type", "text/event-stream")
						io.WriteString(w, summaryReply)
					}
				}}
				setup(t, provider.Responses, up)
				current := settings.Load()
				current.RequestPolicy = &requestpolicy.Config{Defaults: requestpolicy.Options{MaxTotalRetries: &tc.total, MaxRetries: &tc.repeats}}
				if err := settings.Save(current); err != nil {
					t.Fatal(err)
				}
				code, body := codexPost(t, history)
				if up.calls() != tc.calls || code != 200 {
					t.Fatalf("sent %d times, want %d, HTTP %d: %.500s", up.calls(), tc.calls, code, body)
				}
				summary := compactedText(t, body)
				if !strings.Contains(string(up.body(1)), `"role":"developer"`) {
					t.Fatal("second request did not repair the role")
				}
				if tc.calls == 3 && !strings.Contains(string(up.body(2)), cap.marker) {
					t.Fatal("third dispatch did not refit the history")
				}
				if tc.calls == 3 && !tc.refuseRefit {
					if summary != "SUMMARY" {
						t.Fatalf("missing vendor summary: %s", summary)
					}
				} else if !strings.Contains(summary, "fix the login bug") {
					t.Fatalf("local checkpoint lost the history: %s", summary)
				}
			})
		}
	}
}

func TestCompactForwardPermitPaysForNestedTransportOnce(t *testing.T) {
	limit := 2
	ctx := requestpolicy.WithConfig(t.Context(), &requestpolicy.Config{Defaults: requestpolicy.Options{MaxTotalRetries: &limit}})
	ctx = requestpolicy.WithSelection(ctx, "a/m", "m")
	policy, err := requestPolicy(ctx, "a")
	if err != nil {
		t.Fatal(err)
	}
	budget := requestpolicy.FromContext(ctx)
	if err := budget.Dispatch(ctx, policy); err != nil {
		t.Fatal(err)
	}
	ctx = requestpolicy.WithReplan(ctx)
	if err := budget.Dispatch(ctx, policy); err != nil {
		t.Fatal(err)
	}
	var denied atomic.Bool
	ctx = context.WithValue(withRoutePermit(ctx, policy), compactRefitKey{}, &denied)
	for _, wantUsed := range []int{1, 2} {
		wire, err := compactForwardPermit(ctx, "a")
		if err != nil || !requestpolicy.ConsumeRoutePermit(wire) || requestpolicy.ConsumeRoutePermit(wire) {
			t.Fatalf("nested transport did not receive one permit: %v", err)
		}
		if used, _ := budget.Counts("a"); used != wantUsed {
			t.Fatalf("charged %d repeats, want %d", used, wantUsed)
		}
	}
	if _, err := compactForwardPermit(ctx, "a"); !errors.Is(err, requestpolicy.ErrDenied) || !denied.Load() {
		t.Fatalf("refit after last permit: %v", err)
	}
	child := requestpolicy.WithChildOperation(ctx)
	if wire, err := compactForwardPermit(child, "a"); err != nil || requestpolicy.ConsumeRoutePermit(wire) {
		t.Fatalf("child inherited a repair permit: %v", err)
	}
}

func TestCompactionRepairsRespectSelectionLimit(t *testing.T) {
	for _, tc := range []struct {
		name     string
		routing  string
		retries  int
		wantKeys []string
	}{
		{"no repeats", "", 0, []string{"Bearer k1"}},
		{"one role repair", "", 1, []string{"Bearer k1", "Bearer k1"}},
		{"role and text repairs", "", 2, []string{"Bearer k1", "Bearer k1", "Bearer k1"}},
		{"rotating keys", provider.Rotate, 0, []string{"Bearer k1", "Bearer k2"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := &respUp{reply: func(w http.ResponseWriter, r *http.Request, n int) {
				if n <= 2 {
					refuseWith(http.StatusBadRequest, sub2apiSystem400)(w)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				io.WriteString(w, summaryReply)
			}}
			up := setup(t, provider.Responses, upstream)
			p := provider.Provider{ID: "fake", Name: "Fake", Responses: up.URL + "/v1", Models: []string{"m1"}, Key: "k1", Routing: tc.routing}
			if tc.routing != "" {
				p.Keys = []provider.KeyAccount{{Key: "k2"}}
			}
			if err := provider.Save(p); err != nil {
				t.Fatal(err)
			}
			current := settings.Load()
			current.RequestPolicy = &requestpolicy.Config{Providers: map[string]requestpolicy.Options{
				"fake": {Models: map[string]requestpolicy.Options{"m1": {MaxRetries: &tc.retries}}},
			}}
			if err := settings.Save(current); err != nil {
				t.Fatal(err)
			}
			code, reply := codexPost(t, systemCompaction)
			upstream.mu.Lock()
			defer upstream.mu.Unlock()
			var keys []string
			for _, h := range upstream.head {
				keys = append(keys, h.Get("Authorization"))
			}
			if tc.routing == provider.Rotate {
				slices.Sort(keys) // either key may lead the pool
			}
			if !slices.Equal(keys, tc.wantKeys) || code != http.StatusOK {
				t.Fatalf("signers %v, want %v; HTTP %d: %s", keys, tc.wantKeys, code, reply)
			}
			summary := compactedText(t, reply)
			if len(keys) == 3 && summary != "SUMMARY" || len(keys) < 3 && !strings.Contains(summary, "fix the login bug") {
				t.Fatalf("unexpected checkpoint: %s", summary)
			}
		})
	}
}

func TestResponsesCompactionSharesRetryBudget(t *testing.T) {
	for _, path := range []string{"/v1/responses/compact", "/responses/compact", "/v1/responses", CodexPath + "/responses"} {
		for _, tc := range []struct {
			name           string
			total, repeats int
			wantCalls      int
		}{
			{"root exhausted", 0, 1, 1},
			{"selection exhausted", 1, 0, 1},
			{"repair permitted", 1, 1, 2},
		} {
			t.Run(path[1:]+"/"+tc.name, func(t *testing.T) {
				upstream := &fake{t: t, reply: deepseekSummary(provider.Responses)}
				upstream.refuse = func(body []byte) (int, string) {
					if upstream.calls == 1 {
						return http.StatusNotFound, relay404
					}
					return 0, ""
				}
				setup(t, provider.Responses, upstream)
				current := settings.Load()
				current.RequestPolicy = &requestpolicy.Config{Defaults: requestpolicy.Options{MaxTotalRetries: &tc.total, MaxRetries: &tc.repeats}}
				if err := settings.Save(current); err != nil {
					t.Fatal(err)
				}
				input := `{"type":"message","role":"user","content":"remember the login test"}`
				if !strings.HasSuffix(path, "/compact") {
					input += `,{"type":"compaction_trigger"}`
				}
				body := `{"model":"fake/m1","stream":true,"input":[` + input + `]}`
				code, reply := post(t, path, body)
				if upstream.calls != tc.wantCalls {
					t.Fatalf("sent %d upstream requests, want %d (status %d): %s", upstream.calls, tc.wantCalls, code, reply)
				}
				if code != http.StatusOK {
					t.Fatalf("compaction did not return a checkpoint (status %d): %s", code, reply)
				}
				if tc.wantCalls == 2 {
					if !strings.Contains(string(upstream.got), "CONTEXT CHECKPOINT COMPACTION") {
						t.Fatalf("admitted retry did not compact as text: %s", upstream.got)
					}
				} else {
					_, checkpoint, _ := strings.Cut(reply, `"encrypted_content":"`+magpieCompaction)
					encoded, _, _ := strings.Cut(checkpoint, `"`)
					summary, err := base64.StdEncoding.DecodeString(encoded)
					if err != nil || !strings.Contains(string(summary), "remember the login test") {
						t.Fatalf("local checkpoint lost the conversation: %s", reply)
					}
				}
			})
		}
	}
}

func TestToolOnlyCompactionRespectsSelectionLimit(t *testing.T) {
	upstream := &fake{t: t, reply: deepseekCalls(provider.Responses)}
	setup(t, provider.Responses, upstream)
	current := settings.Load()
	zero := 0
	current.RequestPolicy = &requestpolicy.Config{Defaults: requestpolicy.Options{MaxRetries: &zero}}
	if err := settings.Save(current); err != nil {
		t.Fatal(err)
	}
	code, reply := post(t, "/v1/responses", strings.Replace(compactExecRequest, "MODEL", "fake/m1", 1))
	if code != http.StatusOK || upstream.calls != 1 {
		t.Fatalf("HTTP %d after %d dispatches: %s", code, upstream.calls, reply)
	}
	if summary := compactedText(t, reply); !strings.Contains(summary, "fix the failing test in pkg/calc") {
		t.Fatalf("local checkpoint lost the conversation: %s", summary)
	}
}

// #866: a relay that answers a magpie model's summary request 404
// ("flyapi: Upstream request failed") left Codex's compaction aborted and
// reconnecting. magpie asks again with the conversation as text, and when
// that fails too compacts without a model, so Codex goes on.
func TestCodexCompact404AsksAgainAsText(t *testing.T) {
	f := &fake{t: t, reply: sse(
		`data: {"type":"response.output_item.done","output_index":0,"item":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"SUMMARY"}]}}`,
		`data: {"type":"response.completed","response":{"id":"resp_p","status":"completed","output":[]}}`)}
	// the relay can't serve the items' ids and sealed reasoning
	f.refuse = func(body []byte) (int, string) {
		if strings.Contains(string(body), `"rs_1"`) || strings.Contains(string(body), `"fc_1"`) {
			return 404, relay404
		}
		return 0, ""
	}
	setup(t, provider.Responses, f)
	code, body := codexPost(t, compact404Request)
	if code != 200 {
		t.Fatalf("%d %s", code, body)
	}
	if got := compactedText(t, body); got != "SUMMARY" {
		t.Errorf("summary %q", got)
	}
	for _, want := range []string{"fix the login bug", "now add a test", "I fixed main.go", "shell", "main.go", "CONTEXT CHECKPOINT COMPACTION"} {
		if !strings.Contains(string(f.got), want) {
			t.Errorf("plain request lacks %q: %s", want, f.got)
		}
	}
}

func TestCodexCompact404CompactsLocally(t *testing.T) {
	f := &fake{t: t, refuse: func([]byte) (int, string) { return 404, relay404 }}
	setup(t, provider.Responses, f)
	code, body := codexPost(t, compact404Request)
	if code != 200 {
		t.Fatalf("%d %s", code, body)
	}
	got := compactedText(t, body)
	for _, want := range []string{"fix the login bug", "now add a test", "I fixed main.go", "Upstream request failed", "404"} {
		if !strings.Contains(got, want) {
			t.Errorf("local summary lacks %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "CONTEXT CHECKPOINT COMPACTION") {
		t.Errorf("local summary has the prompt:\n%s", got)
	}
}

// Other failures go back to Codex as they came.
func TestCodexCompactOtherFailuresStay(t *testing.T) {
	for _, status := range []int{401, 429} {
		f := &fake{t: t, refuse: func([]byte) (int, string) { return status, `{"error":{"message":"nope"}}` }}
		setup(t, provider.Responses, f)
		code, body := codexPost(t, compact404Request)
		if code == 200 || f.calls > 1 && strings.Contains(string(f.got), "This is the conversation so far") {
			t.Errorf("%d: %d %s (calls %d)", status, code, body, f.calls)
		}
	}
}

// #1511 (TooPub): a relay answered a magpie model's summary request
// 400 invalid_request_error "apex: Upstream request failed", and Codex's
// compaction stopped there, while Codex asking the same relay itself
// compacted. The reporter's body, as it came.
const relayApex400 = `{"error":{"code":null,"message":"apex: Upstream request failed","param":null,"type":"invalid_request_error"}}`

func TestCodexCompactUpstreamFailed400AsksAgainAsText(t *testing.T) {
	f := &fake{t: t, reply: sse(
		`data: {"type":"response.output_item.done","output_index":0,"item":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"SUMMARY"}]}}`,
		`data: {"type":"response.completed","response":{"id":"resp_p","status":"completed","output":[]}}`)}
	f.refuse = func(body []byte) (int, string) {
		if strings.Contains(string(body), `"rs_1"`) || strings.Contains(string(body), `"fc_1"`) {
			return 400, relayApex400
		}
		return 0, ""
	}
	setup(t, provider.Responses, f)
	code, body := codexPost(t, compact404Request)
	if code != 200 {
		t.Fatalf("%d %s", code, body)
	}
	if got := compactedText(t, body); got != "SUMMARY" {
		t.Errorf("summary %q", got)
	}
	if f.calls != 2 || !strings.Contains(string(f.got), "fix the login bug") {
		t.Errorf("asked again (calls %d) with: %s", f.calls, f.got)
	}
}

func TestCodexCompactUpstreamFailed400CompactsLocally(t *testing.T) {
	for _, proto := range []provider.Protocol{provider.Responses, provider.Chat} {
		f := &fake{t: t, refuse: func([]byte) (int, string) { return 400, relayApex400 }}
		setup(t, proto, f)
		code, body := codexPost(t, compact404Request)
		if code != 200 {
			t.Fatalf("%v: %d %s", proto, code, body)
		}
		got := compactedText(t, body)
		for _, want := range []string{"fix the login bug", "now add a test", "apex: Upstream request failed", "400"} {
			if !strings.Contains(got, want) {
				t.Errorf("%v: local summary lacks %q:\n%s", proto, want, got)
			}
		}
	}
}

// The relay's words on an account's refusal still go back to Codex.
func TestCodexCompactUpstreamFailedAccountStays(t *testing.T) {
	for _, status := range []int{401, 403, 429} {
		f := &fake{t: t, refuse: func([]byte) (int, string) { return status, relayApex400 }}
		setup(t, provider.Responses, f)
		code, body := codexPost(t, compact404Request)
		if code == 200 || strings.Contains(string(f.got), "This is the conversation so far") {
			t.Errorf("%d: %d %s (calls %d)", status, code, body, f.calls)
		}
	}
}
