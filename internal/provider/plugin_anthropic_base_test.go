package provider

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/yetone/magpie/internal/plugin"
	"github.com/yetone/magpie/internal/testenv"
)

// A Claude model through the Copilot plugin goes to Copilot's
// /v1/messages: the loader's base is the bare https://api.githubcopilot.com
// for every model, and the model's own URL (models.dev's) says /v1. Sent to
// the bare base it went to /messages and Copilot answered 404 (cyoking1 on
// X). What already ends in /v1, what isn't Anthropic's, and a model whose
// own URL says no /v1 go as they did.
func TestPluginAnthropicBaseKeepsV1(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	type request struct {
		path, key string
	}
	calls := make(chan request, 16)
	vendor := testenv.FakeVendor(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls <- request{r.URL.Path, r.Header.Get("X-Api-Key")}
		w.WriteHeader(http.StatusNoContent)
	}))
	p := destinationProvider(t, ctx, vendor.URL+"/fallback", destinationSignIn("fixture-key", vendor.URL))
	for _, c := range []struct {
		name, model, base, path, want, key string
	}{
		{"anthropic bare loader", "claude", vendor.URL, "/v1/messages", "/v1/messages", "fixture-key"},
		{"loader trailing slash", "claude", vendor.URL + "/", "/v1/messages", "/v1/messages", "fixture-key"},
		{"loader authority with path", "claude", vendor.URL + "/enterprise", "/v1/messages", "/enterprise/v1/messages", "fixture-key"},
		{"chat keeps its path", "chat", vendor.URL, "/v1/chat/completions", "/chat/completions", ""},
		{"loader already ends in v1", "claude", vendor.URL + "/v1/", "/v1/messages", "/v1/messages", "fixture-key"},
		{"model URL when loader says none", "claude", "", "/v1/messages", "/model/v1/messages", "fixture-key"},
		{"model URL without v1", "roots", vendor.URL + "/native", "/v1/messages", "/native/messages", "fixture-key"},
		{"nested loader retains its v1", "claude", vendor.URL + "/api/v1/llm/v1", "/v1/messages", "/api/v1/llm/v1/messages", "fixture-key"},
	} {
		t.Run(c.name, func(t *testing.T) {
			if err := plugin.Restore(ctx, destinationPlugin, destinationPlugin, destinationSignIn("fixture-key", c.base)); err != nil {
				t.Fatal(err)
			}
			body, err := json.Marshal(map[string]any{"model": c.model, "messages": []map[string]string{{"role": "user", "content": "fixture"}}})
			if err != nil {
				t.Fatal(err)
			}
			status, err := doDestinationRequest(ctx, p, pluginBase+destinationPlugin+c.path, "", string(body))
			if err != nil || status != http.StatusNoContent {
				t.Fatalf("Provider.Do = %d, %v, want 204", status, err)
			}
			select {
			case got := <-calls:
				if got.path != c.want || got.key != c.key {
					t.Errorf("vendor received %+v, want %s with key %q", got, c.want, c.key)
				}
			default:
				t.Error("response arrived without a vendor request")
			}
		})
	}
}

// A model the plugin doesn't list (a test model the user typed in), asked
// on Anthropic's Messages API, goes where the plugin's own Claude models
// go, not under the provider's chat base (Anotiaww on X: WorkBuddy's
// /v2/messages is "404 Route Not Found"). WorkBuddy's plugin as it
// declares itself: the provider on chat at <endpoint>/v2, its Claude
// models on Messages at <endpoint>/v1, and no base of the loader's.
// Asked on chat, such a model stays on the provider's chat base; and a
// plugin with no model on Messages (WorkBuddy AI's) leaves it as it was.
// A model on the list whose own route is chat (blind-model-f here, as the
// reporter's) goes the same way when asked on Messages: e00986a85 sent it
// to /v2/messages still.
func TestPluginUnlistedModelTakesItsAPIsRoute(t *testing.T) {
	wb := plugin.Provider{ID: "workbuddy", NPM: "@ai-sdk/openai-compatible", API: "https://copilot.tencent.com/v2", Models: []plugin.Model{
		{ID: "glm-5.3", NPM: "@ai-sdk/openai-compatible", URL: "https://copilot.tencent.com/v2"},
		{ID: "blind-model-f", NPM: "@ai-sdk/openai-compatible", URL: "https://copilot.tencent.com/v2"},
		{ID: "claude-opus-5.5", NPM: "@ai-sdk/anthropic", URL: "https://copilot.tencent.com/v1"},
	}}
	wbAI := plugin.Provider{ID: "workbuddy-ai", NPM: "@ai-sdk/openai-compatible", API: "https://www.workbuddy.ai/v2", Models: []plugin.Model{
		{ID: "glm-5.3", NPM: "@ai-sdk/openai-compatible", URL: "https://www.workbuddy.ai/v2"},
	}}
	copilot := plugin.Provider{ID: "github-copilot", NPM: "@ai-sdk/github-copilot", API: "https://api.githubcopilot.com", Models: []plugin.Model{
		{ID: "gpt-5.5", NPM: "@ai-sdk/github-copilot", URL: "https://api.githubcopilot.com"},
		{ID: "claude-sonnet-5", NPM: "@ai-sdk/anthropic", URL: "https://api.githubcopilot.com/v1"},
	}}
	for _, c := range []struct {
		name, model, rest, loader string
		pp                        plugin.Provider
		want                      string
	}{
		{"workbuddy, messages", "test-model-x", "/v1/messages", "", wb, "https://copilot.tencent.com/v1/messages"},
		{"workbuddy, claude-named", "claude-test-5", "/v1/messages", "", wb, "https://copilot.tencent.com/v1/messages"},
		{"workbuddy, count_tokens", "test-model-x", "/v1/messages/count_tokens", "", wb, "https://copilot.tencent.com/v1/messages/count_tokens"},
		{"workbuddy, chat", "test-model-x", "/v1/chat/completions", "", wb, "https://copilot.tencent.com/v2/chat/completions"},
		{"workbuddy ai, no messages route", "test-model-x", "/v1/messages", "", wbAI, "https://www.workbuddy.ai/v2/messages"},
		// a model on the list whose own route is chat, asked on Messages
		// (its API set to Anthropic): the Claude models' route too
		{"workbuddy, listed chat model on messages", "blind-model-f", "/v1/messages", "", wb, "https://copilot.tencent.com/v1/messages"},
		{"workbuddy, listed chat model on count_tokens", "blind-model-f", "/v1/messages/count_tokens", "", wb, "https://copilot.tencent.com/v1/messages/count_tokens"},
		{"workbuddy, listed chat model on chat", "blind-model-f", "/v1/chat/completions", "", wb, "https://copilot.tencent.com/v2/chat/completions"},
		{"workbuddy, listed claude on messages", "claude-opus-5.5", "/v1/messages", "", wb, "https://copilot.tencent.com/v1/messages"},
		{"workbuddy, listed claude on chat", "claude-opus-5.5", "/v1/chat/completions", "", wb, "https://copilot.tencent.com/v2/chat/completions"},
		{"workbuddy ai, listed on messages", "glm-5.3", "/v1/messages", "", wbAI, "https://www.workbuddy.ai/v2/messages"},
		{"workbuddy ai, listed on chat", "glm-5.3", "/v1/chat/completions", "", wbAI, "https://www.workbuddy.ai/v2/chat/completions"},
		{"copilot, messages", "claude-test-6", "/v1/messages", "https://api.githubcopilot.com", copilot, "https://api.githubcopilot.com/v1/messages"},
		{"copilot, chat", "claude-test-6", "/v1/chat/completions", "https://api.githubcopilot.com", copilot, "https://api.githubcopilot.com/chat/completions"},
	} {
		m, ok := pluginModel(c.pp, c.model)
		if !ok {
			m = plugin.Model{ID: c.model, NPM: c.pp.NPM}
		}
		m = routedModel(c.pp, m, c.rest)
		if m.ID != c.model {
			t.Errorf("%s: model %q, want %q", c.name, m.ID, c.model)
		}
		if got := pluginRequestBase(c.pp, m, c.loader) + strings.TrimPrefix(c.rest, "/v1"); got != c.want {
			t.Errorf("%s: sent to %q, want %q", c.name, got, c.want)
		}
	}
}
