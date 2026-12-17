package gateway

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tidwall/gjson"
	"github.com/yetone/magpie/internal/codexsummary"
	"github.com/yetone/magpie/internal/provider"
	"github.com/yetone/magpie/internal/usage"
)

// hiwise_aigc on X: Codex's allowance used up, an existing thread switched
// to a magpie model failed every turn with ChatGPT's usage limit, "还会走
// gpt模型", restarts or not; a new thread worked. Before a turn on a model
// with a smaller window Codex compacts the thread on the model it was on
// (reason model_downshift). Under magpie's provider, the one Codex has
// while its sign-in is used up, that went to the used-up account, and
// Codex asks the turn's own model instead only under its provider named
// "OpenAI": the refusal was the turn's. Compacted locally, the thread goes
// on on the model it was switched to. A compaction for the thread's own
// model running out of room (context_limit) still says the refusal. On
// CodexPath the old model's compaction is compacted locally too: Codex's
// "OpenAI" provider asks the turn's model again only on some paths
// (canlee886 on X).
func TestCodexLeavingModelCompactsLocally(t *testing.T) {
	codexSignedIn(t)
	old := codexHeldKnown
	codexHeldKnown = func() bool { return true }
	t.Cleanup(func() { codexHeldKnown = old })
	var tried, models []string
	usedUp(t, &tried, &models)
	if err := provider.Save(provider.Provider{ID: "codex", Models: []string{"gpt-5.5"}}); err != nil {
		t.Fatal(err)
	}
	meta := func(reason string) string {
		return `{"session_id":"th1","thread_id":"th1","turn_id":"tu1","request_kind":"compaction","compaction":{"trigger":"auto","reason":"` +
			reason + `","implementation":"responses_compaction_v2","phase":"pre_turn","strategy":"memento"}}`
	}
	body := func(meta string) string {
		cm, _ := json.Marshal(map[string]string{"x-codex-turn-metadata": meta})
		return `{"model":"gpt-5.5","stream":true,"prompt_cache_key":"th1","client_metadata":` + string(cm) + `,"input":[` +
			`{"type":"message","role":"user","content":[{"type":"input_text","text":"build the parser"}]},` +
			`{"type":"message","role":"assistant","content":[{"type":"output_text","text":"the parser is built"}]},` +
			`{"type":"compaction_trigger"}]}`
	}
	post := func(path, reason string, header bool) (int, string) {
		t.Helper()
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("POST", path, strings.NewReader(body(meta(reason))))
		if path == CodexPath+"/responses" {
			req.Header.Set("Authorization", "Bearer chatgpt-token")
			req.Header.Set("chatgpt-account-id", "acct-1")
		}
		if header {
			req.Header.Set(turnMetadataHeader, meta(reason))
		}
		New().Handler().ServeHTTP(rec, req)
		return rec.Code, rec.Body.String()
	}
	summary := func(sse string) string {
		for _, l := range strings.Split(sse, "\n") {
			d, ok := strings.CutPrefix(l, "data: ")
			if !ok || gjson.Get(d, "type").Str != "response.output_item.done" {
				continue
			}
			msg, ours := codexsummary.Message(gjson.Get(d, "item.encrypted_content").Str)
			if !ours {
				return ""
			}
			b, _ := json.Marshal(msg)
			return string(b)
		}
		return ""
	}

	for _, c := range []struct {
		reason string
		header bool
	}{{"model_downshift", true}, {"comp_hash_changed", true}, {"model_downshift", false}} {
		tried = nil
		code, out := post("/v1/responses", c.reason, c.header)
		if code != 200 {
			t.Fatalf("%s (header %v): %d %s", c.reason, c.header, code, out)
		}
		// asked once; refused with the time it is back, it is held till
		// then, and the next compactions are answered from that refusal
		// without asking it again (timedHeld, hsjzg58958 on X)
		want := "acct-1"
		if c.reason != "model_downshift" || !c.header {
			want = ""
		}
		if strings.Join(tried, ",") != want {
			t.Fatalf("%s: the old model was asked of %v, want %q", c.reason, tried, want)
		}
		if s := summary(out); !strings.Contains(s, "build the parser") || !strings.Contains(s, "the parser is built") {
			t.Fatalf("%s: no local summary of the thread: %q\n%s", c.reason, s, out)
		}
	}

	// the thread's own model out of room: the refusal is said, as before
	if code, out := post("/v1/responses", "context_limit", true); code != 429 || !strings.Contains(out, "usage limit") {
		t.Fatalf("context_limit: %d %s", code, out)
	}
	// on CodexPath too: Codex's own provider asking the turn's model
	// again is no sure thing (canlee886 on X)
	if code, out := post(CodexPath+"/responses", "model_downshift", true); code != 200 || !strings.Contains(summary(out), "build the parser") {
		t.Fatalf("CodexPath model_downshift: %d %s", code, out)
	}
	if code, out := post(CodexPath+"/responses", "context_limit", true); code != 429 || !strings.Contains(out, "usage limit") {
		t.Fatalf("CodexPath context_limit: %d %s", code, out)
	}
}

func TestCodexLeavingDisabledGroupSkipsRemoteSummary(t *testing.T) {
	fresh(t)
	if err := provider.SaveGroup(provider.Group{ID: "retired", Name: "Retired",
		Members: []string{"old/m1"}, Routing: provider.Ordered}); err != nil {
		t.Fatal(err)
	}
	if err := provider.SwitchGroup("retired", false); err != nil {
		t.Fatal(err)
	}
	for _, reason := range []string{"model_downshift", "comp_hash_changed"} {
		body := codexCompactOf("group/retired", "leaving-disabled")
		req := httptest.NewRequest("POST", "/v1/responses", strings.NewReader(body))
		req.Header.Set(turnMetadataHeader, `{"request_kind":"compaction","compaction":{"reason":"`+reason+`"}}`)
		reply := httptest.NewRecorder()
		New().Handler().ServeHTTP(reply, req)
		summary := compactedText(t, reply.Body.String())
		if reply.Code != http.StatusOK || !strings.Contains(summary, "previous routing group is disabled") ||
			!strings.Contains(summary, "fix the login bug") || !strings.Contains(summary, "now add a test") {
			t.Fatalf("%s: %d %q", reason, reply.Code, summary)
		}
	}
}

func TestCodexLeavingSDKModelCompactsOnlyAfterProvedQuotaRefusal(t *testing.T) {
	var sends atomic.Int32
	id := installPolicyRouteFixture(t, func(w http.ResponseWriter, r *http.Request) {
		sends.Add(1)
		var input struct{ Model string }
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
			t.Error(err)
			return
		}
		refusal := policyFixtureRefusal("quota", "model", []any{map[string]any{
			"id": "quota", "models": []string{input.Model}, "resetAt": time.Now().Add(time.Hour).UTC().Format(time.RFC3339Nano),
		}}, http.StatusTooManyRequests)
		if input.Model == "paid" {
			refusal["accepted"] = true
		}
		json.NewEncoder(w).Encode(refusal)
	})
	server := New()
	t.Cleanup(server.idle.stop)
	handler := server.Front()
	// The first request exhausts both accounts for free. The next two
	// requests exercise the resulting cached refusals, then paid can dispatch.
	for _, test := range []struct {
		name, model, reason string
		status              int
		sends               int32
	}{
		{"fresh refusal", "free", "model_downshift", http.StatusOK, 2},
		{"cached refusal", "free", "comp_hash_changed", http.StatusOK, 0},
		{"current model", "free", "context_limit", http.StatusTooManyRequests, 0},
		{"accepted", "paid", "model_downshift", http.StatusConflict, 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			before := sends.Load()
			body := strings.ReplaceAll(compactExecRequest, "MODEL", id+"/"+test.model)
			req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
			req.RemoteAddr = "127.0.0.1:12345"
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set(turnMetadataHeader, `{"request_kind":"compaction","compaction":{"reason":"`+test.reason+`"}}`)
			reply := httptest.NewRecorder()
			handler.ServeHTTP(reply, req)
			if reply.Code != test.status || sends.Load()-before != test.sends {
				t.Fatalf("status=%d sends=%d, want %d/%d: %s", reply.Code, sends.Load()-before, test.status, test.sends, reply.Body)
			}
			if test.status != http.StatusOK {
				if reply.Header().Get("X-Should-Retry") != "false" ||
					strings.Contains(reply.Body.String(), `"type":"response.completed"`) {
					t.Fatalf("compaction bypassed the refusal: headers=%v body=%s", reply.Header(), reply.Body)
				}
				if test.status == http.StatusConflict && reply.Header().Get("X-Magpie-Operation") == "" {
					t.Fatalf("missing operation fence: headers=%v body=%s", reply.Header(), reply.Body)
				}
				return
			}
			if reply.Header().Get("X-Should-Retry") != "" {
				t.Fatalf("local checkpoint carried a retry refusal: %v", reply.Header())
			}
			for line := range strings.SplitSeq(reply.Body.String(), "\n") {
				data, ok := strings.CutPrefix(line, "data: ")
				if !ok || gjson.Get(data, "type").Str != "response.completed" {
					continue
				}
				summary, ours, valid := codexsummary.Summary(gjson.Get(data, "response.output.0.encrypted_content").Str)
				if !ours || !valid || !strings.Contains(summary, "fix the failing test in pkg/calc") || gjson.Get(data, "response.usage").Exists() {
					t.Fatalf("expected a local checkpoint without upstream usage: %s", data)
				}
				return
			}
			t.Fatalf("missing local checkpoint: %s", reply.Body)
		})
	}
	for _, row := range usage.Load(time.Time{}) {
		if row.Provider == id && row.Status < 400 {
			t.Errorf("local recovery was recorded as SDK success: %+v", row)
		}
	}
}
