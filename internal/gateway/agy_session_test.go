package gateway

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yetone/magpie/internal/plugin"
	"github.com/yetone/magpie/internal/provider"
	"github.com/yetone/magpie/internal/requestpolicy"
	"github.com/yetone/magpie/internal/settings"
)

func TestAgySessionAccountDoesNotSwitchWhileLimited(t *testing.T) {
	for _, mode := range []string{provider.AffinityStrict, provider.AffinityOff} {
		t.Run(mode, func(t *testing.T) {
			var recorder struct {
				sync.Mutex
				seen    []string
				blocked string
			}
			movedFake(t, "agy-cli", http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				_, _ = io.Copy(io.Discard, request.Body)
				account := strings.TrimPrefix(request.Header.Get("Authorization"), "Bearer ")
				if (account != "k1" && account != "k2") || request.URL.Path != "/v1/chat/completions" {
					http.Error(writer, "unexpected fixture request", http.StatusBadRequest)
					return
				}
				recorder.Lock()
				recorder.seen = append(recorder.seen, account)
				limited := recorder.blocked == account
				recorder.Unlock()
				writer.Header().Set("Content-Type", "application/json")
				if limited {
					writer.Header().Set("Retry-After", "60")
					writer.WriteHeader(http.StatusTooManyRequests)
					fmt.Fprintf(writer, `{"error":{"type":"rate_limit_error","message":%q}}`, agyQuotaNotice)
					return
				}
				writer.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprintf(writer, `data: {"id":"fixture","object":"chat.completion.chunk","model":"fake-1","choices":[{"index":0,"delta":{"role":"assistant","content":%q},"finish_reason":null}]}`+"\n\n", "served by "+account)
				fmt.Fprint(writer, `data: {"id":"fixture","object":"chat.completion.chunk","model":"fake-1","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":7,"completion_tokens":1,"total_tokens":8}}`+"\n\ndata: [DONE]\n\n")
			}))
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			if _, err := plugin.APIKey(ctx, "agy-cli", 0, nil, "k2", plugin.NewAccount); err != nil {
				t.Fatal(err)
			}
			plan, err := provider.Find("agy-cli")
			if err != nil || !plan.IsPlugin() || plan.PluginProvider() != "agy-cli" {
				t.Fatalf("no ordinary agy-cli plugin provider: %v", err)
			}
			accounts := plan.AccountIDs()
			if len(accounts) != 2 || accounts[0].ID == "" || accounts[1].ID == "" || accounts[0].ID == accounts[1].ID {
				t.Fatalf("need two separately saved routes: %+v", accounts)
			}
			maxRetries, totalRetries := 0, 4
			config := settings.Load()
			config.RequestPolicy = &requestpolicy.Config{Defaults: requestpolicy.Options{MaxRetries: &maxRetries, MaxTotalRetries: &totalRetries}}
			if err := settings.Save(config); err != nil {
				t.Fatal(err)
			}
			if err := provider.SaveGroup(provider.Group{ID: "agy-session", Name: "Agy session", Routing: provider.Ordered, Affinity: mode, Patience: provider.PatienceOff,
				Members: []string{provider.WithMemberAccount("agy-cli/fake-1", accounts[0].ID), provider.WithMemberAccount("agy-cli/fake-1", accounts[1].ID)}}); err != nil {
				t.Fatal(err)
			}
			server := New()
			t.Cleanup(server.idle.stop)
			front := httptest.NewServer(server.Front())
			t.Cleanup(front.Close)
			client := front.Client()
			client.Timeout = 12 * time.Second
			ask := func(session, messages string) (int, string, []string) {
				t.Helper()
				payload := `{"model":"group/agy-session","messages":` + messages + `}`
				request, err := http.NewRequestWithContext(ctx, http.MethodPost, front.URL+"/v1/chat/completions", strings.NewReader(payload))
				if err != nil {
					t.Fatal(err)
				}
				request.Header.Set("Content-Type", "application/json")
				request.Header.Set("X-Claude-Code-Session-Id", session)
				response, err := client.Do(request)
				if err != nil {
					t.Fatal(err)
				}
				defer response.Body.Close()
				body, err := io.ReadAll(response.Body)
				if err != nil {
					t.Fatal(err)
				}
				recorder.Lock()
				seen := slices.Clone(recorder.seen)
				recorder.seen = nil
				recorder.Unlock()
				return response.StatusCode, string(body), seen
			}
			const firstTurn = `[{"role":"user","content":"first turn"}]`
			status, body, seen := ask("fixed-session", firstTurn)
			if status != http.StatusOK || len(seen) != 1 || !strings.Contains(body, "served by "+seen[0]) {
				t.Fatalf("first: HTTP %d, dispatch %v, %s", status, seen, body)
			}
			account := seen[0]
			recorder.Lock()
			recorder.blocked = account
			recorder.Unlock()
			status, body, seen = ask("fixed-session", `[{"role":"user","content":"first turn"},{"role":"assistant","content":"served by `+account+`"},{"role":"user","content":"continue"}]`)
			if status != http.StatusTooManyRequests || !slices.Equal(seen, []string{account}) || strings.Contains(body, "served by") {
				t.Errorf("continued session switched off the selected account %s: HTTP %d, dispatch %v, %s", account, status, seen, body)
			}
			status, body, seen = ask("new-session", firstTurn)
			if status != http.StatusOK || len(seen) != 1 || seen[0] == account || !strings.Contains(body, "served by "+seen[0]) {
				t.Fatalf("new session: HTTP %d, dispatch %v, %s", status, seen, body)
			}
			if err := provider.SaveGroup(provider.Group{ID: "agy-session", Name: "Agy session", Routing: provider.Ordered, Affinity: mode, Patience: provider.PatienceOff,
				Members: []string{provider.WithMemberAccount("agy-cli/fake-1", accounts[1].ID)}}); err != nil {
				t.Fatal(err)
			}
			status, body, seen = ask("fixed-session", firstTurn)
			if status != http.StatusConflict || len(seen) != 0 || !strings.Contains(body, "bound to a different Antigravity account") {
				t.Errorf("only the other account remains: HTTP %d, dispatch %v, %s", status, seen, body)
			}
		})
	}
}
