package gateway

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	extensionhost "github.com/yetone/magpie/internal/extension"
	"github.com/yetone/magpie/internal/provider"
	"github.com/yetone/magpie/internal/requestpolicy"
	sdk "github.com/yetone/magpie/pkg/extension"
	"github.com/yetone/magpie/pkg/protocolext"
)

func TestFinalModelRefusalThroughGroup(t *testing.T) {
	var one int64 = 1
	for _, tc := range []struct {
		name, class, scope, alternative, event string
		pin, missingProof, native              bool
		client, flags, agentAccount, affinity  string
		usage                                  *sdk.Usage
		journal, override                      string
		permits, status                        int
		sdkCalls                               string
		builtinCalls                           int
	}{
		{name: "sibling model", class: "request-refusal", scope: "model", alternative: "paid", permits: 1, status: 200, sdkCalls: "alice/free alice/paid"},
		{name: "native receipt shared across models", class: "request-refusal", scope: "model", alternative: "paid", native: true, permits: 1, status: 200, sdkCalls: "alice/free bob/paid"},
		{name: "same upstream alias", class: "request-refusal", scope: "model", alternative: "alias then builtin", permits: 1, status: 200, sdkCalls: "alice/free", builtinCalls: 1},
		{name: "messages", class: "request-refusal", scope: "model", client: "messages", alternative: "paid", permits: 1, status: 200, sdkCalls: "alice/free alice/paid"},
		{name: "responses", class: "request-refusal", scope: "model", client: "responses", alternative: "paid", permits: 1, status: 200, sdkCalls: "alice/free alice/paid"},
		{name: "background response", class: "request-refusal", scope: "model", client: "responses", flags: `,"background":true`, alternative: "paid", permits: 1, status: 400, sdkCalls: "alice/free"},
		{name: "provider conversation", class: "request-refusal", scope: "model", client: "responses", flags: `,"conversation":"conv_remote"`, alternative: "paid", permits: 1, status: 400, sdkCalls: "alice/free"},
		{name: "unresolved previous response", class: "request-refusal", scope: "model", client: "responses", flags: `,"previous_response_id":"resp_missing"`, alternative: "paid", permits: 1, status: 400, sdkCalls: "alice/free"},
		{name: "final output", native: true, class: "request-refusal", scope: "model", usage: &sdk.Usage{OutputTokens: 1}, alternative: "paid", journal: "uncertain", permits: 1, status: 409, sdkCalls: "alice/free"},
		{name: "final cost", class: "request-refusal", scope: "model", usage: &sdk.Usage{Facts: &sdk.ExecutionUsageFacts{Cost: &sdk.ExecutionCost{Amount: 1, Currency: "USD"}}}, alternative: "paid", journal: "uncertain", permits: 1, status: 409, sdkCalls: "alice/free"},
		{name: "transferred model override contradicts output", class: "transient-rate", scope: "account", override: "request-refusal", usage: &sdk.Usage{OutputTokens: 1}, journal: "uncertain", status: 409, sdkCalls: "alice/free"},
		{name: "transferred rate override keeps window", class: "request-refusal", scope: "model", override: "transient-rate", usage: &sdk.Usage{OutputTokens: 1}, journal: "not-started", status: 400, sdkCalls: "alice/free"},
		{name: "inspected prompt", class: "request-refusal", scope: "model", usage: &sdk.Usage{InputTokens: 9, CachedTokens: 2}, alternative: "paid", journal: "not-started", permits: 1, status: 200, sdkCalls: "alice/free alice/paid"},
		{name: "deferred prior output", class: "request-refusal", scope: "model", usage: &sdk.Usage{Facts: &sdk.ExecutionUsageFacts{Deferred: &sdk.ExecutionCounts{OutputTokens: &one}}}, alternative: "paid", journal: "not-started", permits: 1, status: 200, sdkCalls: "alice/free alice/paid"},
		{name: "built-in provider", class: "request-refusal", scope: "model", alternative: "builtin", permits: 1, status: 200, sdkCalls: "alice/free", builtinCalls: 1},
		{name: "only sibling accounts", class: "request-refusal", scope: "model", permits: 1, status: 400, sdkCalls: "alice/free"},
		{name: "budget exhausted", class: "request-refusal", scope: "model", alternative: "builtin", status: 400, sdkCalls: "alice/free"},
		{name: "agent provider account", class: "request-refusal", scope: "model", agentAccount: "bob", alternative: "builtin", permits: 1, status: 200, sdkCalls: "bob/free", builtinCalls: 1},
		{name: "strict session same account", class: "request-refusal", scope: "model", affinity: provider.AffinityStrict, alternative: "paid", permits: 1, status: 200, sdkCalls: "alice/free alice/paid"},
		{name: "strict session other provider", class: "request-refusal", scope: "model", affinity: provider.AffinityStrict, alternative: "builtin", permits: 1, status: 400, sdkCalls: "alice/free"},
		{name: "session preference", class: "request-refusal", scope: "model", affinity: provider.AffinitySession, alternative: "builtin", permits: 1, status: 200, sdkCalls: "alice/free", builtinCalls: 1},
		{name: "pinned", class: "request-refusal", scope: "model", alternative: "paid", pin: true, permits: 1, status: 400, sdkCalls: "alice/free"},
		{name: "request scope", class: "request-refusal", scope: "request", alternative: "paid", permits: 1, status: 400, sdkCalls: "alice/free"},
		{name: "account scope", class: "request-refusal", scope: "account", alternative: "paid", permits: 1, status: 400, sdkCalls: "alice/free"},
		{name: "content refusal", class: "content-refusal", scope: "model", alternative: "builtin", permits: 1, status: 400, sdkCalls: "alice/free"},
		{name: "no proof", class: "request-refusal", scope: "model", alternative: "paid", missingProof: true, permits: 1, status: 400, sdkCalls: "alice/free"},
		{name: "accepted", class: "request-refusal", scope: "model", alternative: "paid", event: "accepted", permits: 1, status: 409, sdkCalls: "alice/free"},
		{name: "published", class: "request-refusal", scope: "model", alternative: "paid", event: "headers", permits: 1, status: 409, sdkCalls: "alice/free"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var calls []string
			var firstOperation string
			primeSession := tc.affinity != ""
			id := installPolicyRouteFixture(t, func(w http.ResponseWriter, r *http.Request) {
				var in struct{ Account, Model, Protocol, Operation string }
				if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
					t.Error(err)
					return
				}
				mu.Lock()
				if len(calls) == 0 {
					firstOperation = in.Operation
				}
				calls = append(calls, in.Account+"/"+in.Model)
				priming := primeSession
				primeSession = false
				mu.Unlock()
				if priming || in.Model != "free" {
					io.WriteString(w, `{}`)
					return
				}
				if tc.client == "messages" && in.Protocol != "anthropic" {
					t.Errorf("refused model used %s instead of its Messages wire", in.Protocol)
				}
				reply := policyFixtureRefusal(tc.class, tc.scope, nil, 400)
				refusal := reply["refusal"].(map[string]any)
				if tc.override != "" {
					refusal["windows"] = []any{map[string]any{"id": "pace", "models": []string{"free"}, "retryAfterMs": 120000}}
				}
				if tc.usage != nil {
					reply["usage"] = tc.usage
				}
				if tc.missingProof {
					delete(refusal, "evidence")
				}
				if tc.event == "accepted" {
					reply["accepted"] = true
				} else if tc.event != "" {
					reply["handoffEvent"] = tc.event
				}
				// Even a timed refusal of this request must allow a fresh request to probe.
				refusal["facts"].(map[string]any)["retryAfterMs"] = 120000
				json.NewEncoder(w).Encode(reply)
			}, func(manifest *sdk.Manifest) {
				if tc.client == "messages" {
					protocols := []protocolext.Protocol{"messages", "chat"}
					manifest.Providers[0].Protocols = protocols
					manifest.Providers[0].Models[0].Protocols = protocols
				}
				if tc.flags != "" {
					manifest.Providers[0].Protocols = []protocolext.Protocol{"responses"}
					for i := range manifest.Providers[0].Models {
						manifest.Providers[0].Models[i].Protocols = []protocolext.Protocol{"responses"}
					}
				}
			})
			if tc.override != "" {
				id = "transferred-vendor"
				scope := sdk.Scope{Plugin: "fixture.policy", Provider: "vendor", Account: "alice", Generation: 1}
				saveTaskSubscriptionOwner(t, extensionhost.Default(), scope, id, "alice", "saved-alice")
				if err := provider.RegisterExtensionLogin(t.Context(), scope); err != nil {
					t.Fatal(err)
				}
				provider.Changed()
			}
			members := []string{id + "/free"}
			builtin := &scripted{replies: []reply{{200, "", chatOK}}}
			switch tc.alternative {
			case "alias then builtin":
				if err := provider.SetUpstreamName(id+"/paid", "free"); err != nil {
					t.Fatal(err)
				}
				members = append(members, id+"/paid")
				fallthrough
			case "builtin":
				scriptedOn(t, "alternate", provider.Chat, builtin)
				members = append(members, "alternate/m")
			case "paid":
				members = append(members, id+"/paid")
			}
			if tc.agentAccount != "" {
				if err := provider.SetAgentAccount(id, "claude", tc.agentAccount); err != nil {
					t.Fatal(err)
				}
			}
			if err := provider.SaveGroup(provider.Group{Affinity: tc.affinity, ID: "model-refusal", Name: "Model refusal", Members: members, Routing: provider.Ordered}); err != nil {
				t.Fatal(err)
			}
			server := New()
			t.Cleanup(server.idle.stop)
			check := func(model string, status, retries int, wantCalls string, wantBuiltin int) {
				t.Helper()
				config := &requestpolicy.Config{Defaults: requestpolicy.Options{MaxTotalRetries: &tc.permits}}
				if tc.override != "" {
					scope := "account"
					if tc.override == "request-refusal" {
						scope = "model"
					}
					config.Providers = map[string]requestpolicy.Options{id: {Models: map[string]requestpolicy.Options{"free": {
						Rules: []requestpolicy.Rule{{ID: "operator", Code: "denied", Class: requestpolicy.Class(tc.override), Scope: scope}},
					}}}}
				}
				ctx := requestpolicy.WithConfig(t.Context(), config)
				if tc.native {
					ctx = extensionhost.WithRequestMetadata(ctx, extensionhost.RequestMetadata{Plugin: "fixture.policy", RequestID: "model-refusal-fixture", CallerID: "caller"})
				}
				path := "/v1/chat/completions"
				body := `{"model":"` + model + `","messages":[{"role":"user","content":"hello"}]}`
				switch tc.client {
				case "messages":
					path = "/v1/messages"
					body = `{"model":"` + model + `","max_tokens":16,"messages":[{"role":"user","content":"hello"}]}`
				case "responses":
					path = "/v1/responses"
					body = `{"model":"` + model + `","input":"hello"` + tc.flags + "}"
				}
				req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body)).WithContext(ctx)
				req.RemoteAddr = "127.0.0.1:12345"
				if tc.affinity != "" {
					req.Header.Set(SessionHeader, t.Name())
				}
				if tc.agentAccount != "" {
					req.Header.Set("Authorization", "Bearer magpie-claude")
				}
				if tc.pin {
					req.Header.Set(AccountHeader, "alice")
				}
				response := httptest.NewRecorder()
				server.Front().ServeHTTP(response, req)
				mu.Lock()
				got, operation := strings.Join(calls, " "), firstOperation
				calls = nil
				mu.Unlock()
				total, _ := requestpolicy.FromContext(ctx).Counts(id)
				if tc.journal != "" {
					receipt, err := extensionhost.Default().Store().Operation("fixture.policy", operation)
					if err != nil || receipt.State != tc.journal {
						t.Errorf("operation %s journal=%q, want %q, err=%v", operation, receipt.State, tc.journal, err)
					}
				}
				if response.Code != status || total != retries || got != wantCalls || builtin.n != wantBuiltin {
					t.Fatalf("status=%d, root retries=%d, SDK calls=%q, built-in calls=%d, body=%s", response.Code, total, got, builtin.n, response.Body)
				}
				wantClass := tc.class
				if tc.override != "" {
					wantClass = tc.override
				}
				if status == 400 && !strings.Contains(response.Body.String(), wantClass) {
					t.Fatalf("lost original refusal: %s", response.Body)
				}
			}
			retries := 0
			if tc.status == 200 {
				retries = 1
			}
			if tc.affinity != "" {
				check("group/model-refusal", 200, 0, "alice/free", 0)
			}
			check("group/model-refusal", tc.status, retries, tc.sdkCalls, tc.builtinCalls)
			if tc.native && tc.journal == "uncertain" {
				check("group/model-refusal", 409, 0, "", 0)
			}
			if tc.override == string(requestpolicy.Rate) {
				accounts, err := provider.ExtensionProviders()
				if err != nil {
					t.Fatal(err)
				}
				if !slices.ContainsFunc(accounts, func(p provider.Provider) bool {
					cached, blocked := p.ExtensionAvailability("free", time.Now())
					return p.ID == id && blocked && cached.Account == "alice" && cached.Rule == "operator" &&
						slices.ContainsFunc(cached.Windows, func(w requestpolicy.Window) bool { return w.ID == "pace" })
				}) {
					t.Fatal("transferred account lost its rate window")
				}
			}
			if tc.name == "only sibling accounts" {
				check(id+"/free", 400, 0, tc.sdkCalls, 0)
			}
		})
	}
}

func TestFinalModelRefusalSurvivesDeferredFallback(t *testing.T) {
	// The alias has a shorter advertised context, so only the last-resort
	// planner could send it after the built-in route fails.
	var mu sync.Mutex
	var sends []string
	id := installPolicyRouteFixture(t, func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Account, Model string }
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			t.Error(err)
			return
		}
		mu.Lock()
		sends = append(sends, in.Account+"/"+in.Model)
		mu.Unlock()
		json.NewEncoder(w).Encode(policyFixtureRefusal("request-refusal", "model", nil, 400))
	}, func(manifest *sdk.Manifest) {
		manifest.Contract.Capabilities = append(manifest.Contract.Capabilities, sdk.ModelDiscovery)
		manifest.Providers[0].Models[0].ContextWindow = 40000
		manifest.Providers[0].Models[1].ContextWindow = 8000
	})
	if err := provider.SetUpstreamName(id+"/paid", "free"); err != nil {
		t.Fatal(err)
	}
	wide := &scripted{replies: []reply{{503, "", `{"error":{"type":"server_error","message":"fixture unavailable"}}`}}}
	roomyMember(t, "wide", 40000, wide)
	if err := provider.SaveGroup(provider.Group{Name: "G", Members: []string{id + "/free", "wide/m", id + "/paid"}, Routing: provider.Ordered}); err != nil {
		t.Fatal(err)
	}
	server := New()
	t.Cleanup(server.idle.stop)
	body := `{"model":"group/g","messages":[{"role":"user","content":"` + strings.Repeat("word ", 7000) + `"}]}`
	response := mediaFixtureCall(server.Front(), http.MethodPost, "/v1/chat/completions", body)
	route := lastRoute(server)
	mu.Lock()
	defer mu.Unlock()
	if response.Code != 503 || wide.n == 0 || !slices.Equal(sends, []string{"alice/free"}) {
		t.Fatalf("status=%d, SDK sends=%v, wide sends=%d", response.Code, sends, wide.n)
	}
	if !slices.ContainsFunc(route.Left, func(w Weighed) bool { return w.Model == "paid" && w.Window == 8000 }) {
		t.Fatalf("expected short-context alias in deferred candidates: %+v", route.Left)
	}
}

func TestFinalModelRefusalSkipsReportedWire(t *testing.T) {
	for _, tc := range []struct {
		name, path, input, end string
		native                 bool
	}{
		{"translated SSE", "/v1/messages", `"max_tokens":16,"messages":[{"role":"user","content":"hello"}]`, "event: message_stop", false},
		{"native chat SSE", "/v1/chat/completions", `"messages":[{"role":"user","content":"hello"}]`, "data: [DONE]", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var calls []string
			id := installPolicyRouteFixture(t, func(w http.ResponseWriter, r *http.Request) {
				var in struct{ Account, Model, Protocol string }
				if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
					t.Error(err)
					return
				}
				mu.Lock()
				calls = append(calls, in.Account+"/"+in.Model)
				mu.Unlock()
				if in.Protocol != "chat" {
					t.Errorf("SDK protocol=%q, want chat", in.Protocol)
				}
				if in.Model != "independent" {
					reply := policyFixtureRefusal("request-refusal", "model", nil, 400)
					reply["sentModel"] = "swe-2-high"
					reply["headers"] = http.Header{provider.SentModelHeader: {"independent"}}
					json.NewEncoder(w).Encode(reply)
					return
				}
				json.NewEncoder(w).Encode(map[string]string{"chatStream": "data: {\"id\":\"ok\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"independent answer\"},\"finish_reason\":null}]}\n\ndata: {\"id\":\"ok\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"})
			}, func(manifest *sdk.Manifest) {
				manifest.Providers[0].Models = nil
				for _, model := range []string{"swe-2", "swe-2-high", "independent", "unresolved"} {
					manifest.Providers[0].Models = append(manifest.Providers[0].Models, sdk.Model{ID: model, Protocols: []protocolext.Protocol{"chat"}})
				}
			})
			// Bob can execute the second selection even when Alice owns a native receipt.
			members := []string{provider.WithMemberAccount(id+"/swe-2", "alice"), provider.WithMemberAccount(id+"/swe-2-high", "bob"), provider.WithMemberAccount(id+"/independent", "bob")}
			if err := provider.SaveGroup(provider.Group{Name: "G", Routing: provider.Ordered, Members: members}); err != nil {
				t.Fatal(err)
			}
			one := 1
			ctx := requestpolicy.WithConfig(t.Context(), &requestpolicy.Config{Defaults: requestpolicy.Options{MaxTotalRetries: &one}})
			if tc.native {
				ctx = extensionhost.WithRequestMetadata(ctx, extensionhost.RequestMetadata{Plugin: "fixture.policy", RequestID: "native-wire-refusal", CallerID: "fixture-caller", Value: json.RawMessage(`{"handle":"fixture"}`)})
			}
			server := New()
			t.Cleanup(server.idle.stop)
			req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(`{"model":"group/g","stream":true,`+tc.input+"}")).WithContext(ctx)
			req.RemoteAddr = "127.0.0.1:12345"
			response := httptest.NewRecorder()
			server.Front().ServeHTTP(response, req)
			total, _ := requestpolicy.FromContext(ctx).Counts(id)
			mu.Lock()
			defer mu.Unlock()
			wire := response.Body.String()
			if response.Code != 200 || total != 1 || !slices.Equal(calls, []string{"alice/swe-2", "bob/independent"}) ||
				!strings.Contains(response.Header().Get("Content-Type"), "text/event-stream") || !strings.Contains(wire, "independent answer") ||
				!strings.Contains(wire, tc.end) || strings.Contains(wire, "request-refusal") {
				t.Fatalf("status=%d root retries=%d calls=%v body=%s", response.Code, total, calls, wire)
			}
		})
	}
}

func TestFinalModelRefusalReverseWire(t *testing.T) {
	for _, tc := range []struct {
		name, path, effort, alias, last, limit, wantSDK string
	}{
		{"translated high", "/v1/messages", "high", "swe-2", "independent", "8192", "bob/independent"},
		{"native high", "/v1/chat/completions", "high", "swe-2", "independent", "8192", "bob/independent"},
		{"compaction repair with one remaining permit", "/v1/responses", "high", "swe-2", "independent", "8192", "bob/independent"},
		{"translated low without thinking room", "/v1/messages", "low", "swe-2", "independent", "32", "bob/independent"},
		{"translated distinct low", "/v1/messages", "low", "swe-2", "independent", "8192", "bob/swe-2"},
		{"native distinct low", "/v1/chat/completions", "low", "swe-2", "independent", "8192", "bob/swe-2"},
		{"paused account before another provider", "/v1/chat/completions", "high", "paused-probe", "builtin", "8192", ""},
		{"last alias", "/v1/chat/completions", "high", "swe-2", "", "8192", ""},
		{"unresolved alias before another provider", "/v1/chat/completions", "high", "unresolved", "builtin", "8192", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var sends []string
			var id string
			id = installPolicyRouteFixture(t, func(w http.ResponseWriter, r *http.Request) {
				if account := r.URL.Query().Get("lookup"); account != "" {
					t.Errorf("paused account %s made an authenticated model lookup", account)
					w.WriteHeader(204)
					return
				}
				var in struct {
					Account, Model string
					Options        struct{ ResolvedWireModel string }
					Body           []byte
				}
				if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
					t.Error(err)
					return
				}
				mu.Lock()
				sends = append(sends, in.Account+"/"+in.Model)
				mu.Unlock()
				if in.Account == "alice" || in.Model == "swe-2" && topGet(in.Body, "reasoning_effort").String() != "low" {
					if in.Account == "alice" && tc.alias == "paused-probe" {
						if err := provider.SetLoginOffFor(id, "bob", time.Now().Add(time.Hour)); err != nil {
							t.Error(err)
						}
					}
					reply := policyFixtureRefusal("request-refusal", "model", nil, 400)
					reply["sentModel"] = "swe-2-high"
					reply["wireModelLookup"] = true
					json.NewEncoder(w).Encode(reply)
					return
				}
				want := in.Model
				if want == "swe-2" {
					want = "swe-2-low"
				}
				if in.Options.ResolvedWireModel != want {
					t.Errorf("wire pin=%q, want %q", in.Options.ResolvedWireModel, want)
				}
				json.NewEncoder(w).Encode(map[string]string{"chatStream": "data: {\"id\":\"ok\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"available wire\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"})
			}, func(manifest *sdk.Manifest) {
				manifest.Contract.Capabilities = append(manifest.Contract.Capabilities, sdk.ModelDiscovery)
				manifest.Providers[0].Models = nil
				for _, model := range []string{"swe-2", "swe-2-high", "independent", "unresolved", "paused-probe"} {
					manifest.Providers[0].Models = append(manifest.Providers[0].Models, sdk.Model{ID: model, Protocols: []protocolext.Protocol{"chat"}, Reasoning: true, Efforts: []string{"low", "high"}})
				}
			})
			members := []string{provider.WithMemberAccount(id+"/swe-2-high", "alice"), provider.WithMemberAccount(provider.WithMemberEffort(id+"/"+tc.alias, tc.effort), "bob")}
			builtin := &scripted{replies: []reply{{200, "text/event-stream", chatStreamOK}}}
			switch tc.last {
			case "builtin":
				scriptedOn(t, "alternate", provider.Chat, builtin)
				members = append(members, "alternate/m")
			case "independent":
				members = append(members, provider.WithMemberAccount(id+"/independent", "bob"))
			}
			if err := provider.SaveGroup(provider.Group{Name: "G", Routing: provider.Ordered, Members: members}); err != nil {
				t.Fatal(err)
			}
			repair := tc.path == "/v1/responses"
			permits := 1
			if repair {
				permits++ // one repeat for the repair's first candidate, one for its fallback
			}
			ctx := requestpolicy.WithConfig(t.Context(), &requestpolicy.Config{Defaults: requestpolicy.Options{MaxTotalRetries: &permits}})
			if tc.path == "/v1/chat/completions" {
				ctx = extensionhost.WithRequestMetadata(ctx, extensionhost.RequestMetadata{Plugin: "fixture.policy", RequestID: "native-reverse", CallerID: "fixture-caller", Value: json.RawMessage(`{"handle":"fixture"}`)})
			}
			server := New()
			t.Cleanup(server.idle.stop)
			req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(`{"model":"group/g","stream":true,"max_tokens":`+tc.limit+`,"messages":[{"role":"user","content":"hello"}]}`)).WithContext(ctx)
			req.RemoteAddr = "127.0.0.1:12345"
			response := httptest.NewRecorder()
			if repair {
				// compactConversation reuses the initial summary's operation when
				// it calls serve again with the conversation as plain text.
				policy, err := requestPolicy(ctx, id)
				if err != nil {
					t.Fatal(err)
				}
				if err := requestpolicy.FromContext(ctx).Dispatch(ctx, policy); err != nil {
					t.Fatal(err)
				}
				rec := &recorder{header: http.Header{}, status: 200, compactRepair: true}
				req = askWhole(askCompaction(req.WithContext(requestpolicy.WithReplan(ctx))))
				body := plainCompact(withModel([]byte(systemCompaction), "group/g"))
				if err := server.serve(rec, req, provider.Responses, body); err != nil || rec.repairDenied {
					t.Fatalf("repair denied=%t error=%v body=%s", rec.repairDenied, err, &rec.body)
				}
				response.WriteHeader(rec.status)
				response.Body = &rec.body
			} else {
				server.Front().ServeHTTP(response, req)
			}
			total, vendor := requestpolicy.FromContext(ctx).Counts(id)
			if tc.last == "builtin" && vendor != 0 {
				t.Errorf("skipped SDK candidate spent %d vendor permits", vendor)
			}
			mu.Lock()
			defer mu.Unlock()
			want := []string{"alice/swe-2-high"}
			status := 200
			if tc.last == "" {
				status, permits = 400, 0
			}
			if tc.wantSDK != "" {
				want = append(want, tc.wantSDK)
			}
			if tc.last == "builtin" && builtin.n != 1 {
				t.Fatalf("built-in sends=%d", builtin.n)
			}
			if response.Code != status || total != permits || !slices.Equal(sends, want) || tc.wantSDK != "" && !strings.Contains(response.Body.String(), "available wire") {
				t.Fatalf("status=%d permits=%d sends=%v body=%s", response.Code, total, sends, response.Body.String())
			}
		})
	}
}
