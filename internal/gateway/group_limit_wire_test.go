package gateway

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yetone/magpie/internal/provider"
	"github.com/yetone/magpie/internal/requestpolicy"
	"github.com/yetone/magpie/internal/settings"
)

func TestGroupLimitDoesNotReachClientBeforeFallback(t *testing.T) {
	const limit = "fixture account rate limit reached"
	const answer = "fixture fallback answer"
	const partial = "fixture partial answer"
	const failure = `{"error":{"message":"` + limit + `","type":"rate_limit_error","code":429}}`
	order := []string{"primary/alpha", "peer/alpha", "alternate/alpha", "other/beta"}
	for _, scenario := range []struct {
		name      string
		stream    bool
		recipient string
		attempts  int
		partial   bool
	}{
		{name: "peer-key", recipient: "peer/alpha", attempts: 2},
		{name: "other-provider", stream: true, recipient: "alternate/alpha", attempts: 3},
		{name: "other-model", stream: true, recipient: "other/beta", attempts: 4},
		{name: "all-limited", attempts: 4},
		{name: "after-content", stream: true, attempts: 1, partial: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			fresh(t)
			noRetry, budget := 0, 8
			cfg := settings.Load()
			cfg.RequestPolicy = &requestpolicy.Config{Defaults: requestpolicy.Options{
				MaxRetries: &noRetry, MaxTotalRetries: &budget,
			}}
			if err := settings.Save(cfg); err != nil {
				t.Fatal(err)
			}
			var record struct {
				sync.Mutex
				order []string
			}
			vendor := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				payload, err := io.ReadAll(request.Body)
				if err != nil || request.URL.Path != "/v1/chat/completions" {
					http.Error(writer, "unexpected fixture request", http.StatusBadRequest)
					return
				}
				model := modelOf(payload)
				key := strings.TrimPrefix(request.Header.Get("Authorization"), "Bearer ")
				selected := key + "/" + model
				record.Lock()
				record.order = append(record.order, selected)
				record.Unlock()

				writer.Header().Set("Content-Type", "application/json")
				if scenario.partial && selected == order[0] {
					writer.Header().Set("Content-Type", "text/event-stream")
					io.WriteString(writer, sse(`data: {"id":"first","choices":[{"index":0,"delta":{"role":"assistant","content":"`+partial+`"}}]}`,
						"data: "+failure))
					return
				}
				if selected != scenario.recipient {
					writer.Header().Set("Retry-After", "60")
					writer.WriteHeader(http.StatusTooManyRequests)
					io.WriteString(writer, failure)
					return
				}
				if scenario.stream {
					writer.Header().Set("Content-Type", "text/event-stream")
					io.WriteString(writer, sse(`data: {"id":"winner","choices":[{"index":0,"delta":{"role":"assistant","content":"`+answer+`"}}]}`,
						`data: {"id":"winner","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`, "data: [DONE]"))
					return
				}
				io.WriteString(writer, `{"id":"winner","choices":[{"index":0,"message":{"role":"assistant","content":"`+answer+`"},"finish_reason":"stop"}]}`)
			}))
			t.Cleanup(vendor.Close)
			for _, entry := range []provider.Provider{
				{ID: "one", Name: "One", Key: "primary", Keys: []provider.KeyAccount{{Key: "peer"}}, Models: []string{"alpha"}, Routing: provider.Ordered},
				{ID: "two", Name: "Two", Key: "alternate", Models: []string{"alpha"}},
				{ID: "three", Name: "Three", Key: "other", Models: []string{"beta"}},
			} {
				entry.Chat = vendor.URL + "/v1"
				if err := provider.Save(entry); err != nil {
					t.Fatal(err)
				}
			}
			if err := provider.SaveGroup(provider.Group{ID: "fixture-limit-wire", Name: "Fixture limit wire",
				Members: []string{"one/alpha", "two/alpha", "three/beta"}, Routing: provider.Ordered, Patience: provider.PatienceOff}); err != nil {
				t.Fatal(err)
			}
			server := New()
			t.Cleanup(server.idle.stop)
			front := httptest.NewServer(server.Front())
			t.Cleanup(front.Close)
			client := front.Client()
			client.Timeout = 12 * time.Second
			body := fmt.Sprintf(`{"model":"group/fixture-limit-wire","stream":%t,"messages":[{"role":"user","content":"hello"}]}`, scenario.stream)
			response, err := client.Post(front.URL+"/v1/chat/completions", "application/json", strings.NewReader(body))
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			raw, err := io.ReadAll(response.Body)
			if err != nil {
				t.Fatal(err)
			}
			wire := string(raw)
			record.Lock()
			actual := slices.Clone(record.order)
			record.Unlock()
			if !slices.Equal(actual, order[:scenario.attempts]) {
				t.Fatalf("dispatch = %v, want %v; HTTP %d %s", actual, order[:scenario.attempts], response.StatusCode, wire)
			}
			switch {
			case scenario.partial:
				if response.StatusCode != http.StatusOK || !strings.Contains(wire, partial) || strings.Contains(wire, answer) {
					t.Fatalf("expected only original partial stream, got HTTP %d %s", response.StatusCode, wire)
				}
			case scenario.recipient == "":
				if response.StatusCode != http.StatusTooManyRequests || response.Header.Get("Retry-After") == "" ||
					strings.Count(wire, `"error":`) != 1 || strings.Contains(wire, answer) {
					t.Fatalf("expected one final limit and retry time, got HTTP %d %v %s", response.StatusCode, response.Header, wire)
				}
			default:
				if response.StatusCode != http.StatusOK || !strings.Contains(wire, answer) ||
					strings.Contains(wire, limit) || strings.Contains(wire, `"error":`) ||
					response.Header.Get("Retry-After") != "" || response.Header.Get("X-Should-Retry") != "" {
					t.Fatalf("intermediate limit reached the client: HTTP %d %v %s", response.StatusCode, response.Header, wire)
				}
				if scenario.stream && strings.Count(wire, "data: [DONE]") != 1 {
					t.Fatalf("expected one successful SSE terminal, got %s", wire)
				}
			}
		})
	}
}
