package gateway

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yetone/magpie/internal/provider"
)

func TestCompactRelayReconcilesCompletedTurns(t *testing.T) {
	const writer = "spare@example.com"
	var turns atomic.Int32
	five, week := time.Now().Add(2*time.Hour).Unix(), time.Now().Add(4*24*time.Hour).Unix()
	chatgpt(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/backend-api/wham/usage":
			used := "76"
			if r.Header.Get("chatgpt-account-id") != "acct-2" {
				used = "10"
			} else if turns.Load() >= 2 {
				used = "80"
			}
			io.WriteString(w, `{"plan_type":"plus","rate_limit":{"allowed":true,"primary_window":{"used_percent":`+used+
				`,"limit_window_seconds":18000,"reset_at":`+jsonInt(five)+`},"secondary_window":{"used_percent":10,"limit_window_seconds":604800,"reset_at":`+jsonInt(week)+`}}}`)
		case "/backend-api/codex/responses", "/backend-api/codex/responses/compact":
			if r.Header.Get("chatgpt-account-id") != "acct-2" {
				http.Error(w, "expected the writer's account", http.StatusBadRequest)
				return
			}
			if strings.HasSuffix(r.URL.Path, "/compact") {
				w.Header().Set("Content-Type", "application/json")
				io.WriteString(w, `{"output":[{"type":"compaction","encrypted_content":"gAAAAB-fresh-compact"}]}`)
				return
			}
			// Only the second turn reports usage. It includes the first turn's
			// four points and leaves two completed turns outside that reading.
			if turns.Add(1) == 2 {
				w.Header().Set("X-Codex-Primary-Used-Percent", "80")
				w.Header().Set("X-Codex-Primary-Window-Minutes", "300")
				w.Header().Set("X-Codex-Primary-Reset-At", jsonInt(five))
			}
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, sse(`data: {"type":"response.created","response":{"id":"r1","model":"gpt-5.5"}}`,
				`data: {"type":"response.output_text.delta","delta":"pong"}`,
				`data: {"type":"response.completed","response":{"id":"r1","usage":{"input_tokens":7,"output_tokens":1}}}`))
		default:
			http.NotFound(w, r)
		}
	})
	codexSignedIn(t, writer)
	nativeOn(t, "codex")
	if err := provider.SetAccountCap("codex", writer, 90); err != nil {
		t.Fatal(err)
	}
	old := allowances
	allowances = provider.Allowances
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		provider.LoginReadsDone(ctx)
		allowances = old
	})
	readNearCapUsage(t, "me@example.com", writer)
	srv := New()
	for i := range 3 {
		if code, out := pinnedPost(t, srv, CodexPath+"/responses", "gpt-5.5", writer); code != 200 || !strings.Contains(out, "pong") {
			t.Fatalf("turn %d: %d %s", i+1, code, out)
		}
	}
	who := sealedBy(writer).who()
	if _, _, back := srv.lanes.out(who); back != 3 || srv.lanes.inReading(who) != 1 || srv.turnSpend.own(who) != 4 {
		t.Fatalf("lane before compact: %d completed, %d read, %g points per turn", back, srv.lanes.inReading(who), srv.turnSpend.own(who))
	}
	readNearCapUsage(t, writer)
	if used, _ := provider.Allowances("codex")[writer].For("gpt-5.5", time.Now()); used != 80 {
		t.Fatalf("writer's refreshed usage is %g%%, want 80%%", used)
	}
	wroteCheckpoint("gAAAAB-compact-writer", sealedBy(writer))
	req := httptest.NewRequest(http.MethodPost, CodexPath+"/responses/compact", strings.NewReader(
		`{"model":"gpt-5.5","input":[{"type":"compaction","encrypted_content":"gAAAAB-compact-writer"}]}`))
	req.Header.Set("Authorization", "Bearer chatgpt-token")
	req.Header.Set("chatgpt-account-id", "acct-1")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "gAAAAB-fresh-compact") {
		t.Fatalf("compact after an 80%% reading with a 90%% cap: %d %s", rec.Code, rec.Body.String())
	}
	if got := srv.lanes.inReading(who); got != 3 {
		t.Fatalf("the compact's refresh covered %d completed turns, want 3", got)
	}
}

// A legacy /responses/compact that magpie relays signed as another of
// Codex's accounts — the one that sealed the conversation (#2727), or the
// one on while the sign-in is paused (compactOn, #263) — goes past serve,
// so nothing held it at that account's usage cap: a conversation's
// compactions went on spending an account capped at 90% to 100%
// (yalifesign on X). It is held there as a turn is, nothing asked of the
// backend, and the paused sign-in's compact goes to an account under its
// cap before one held at it.
func TestCompactRelayHeldAtCap(t *testing.T) {
	compactUp := func(t *testing.T) func() string {
		t.Helper()
		var mu sync.Mutex
		var seen []string
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			io.ReadAll(r.Body)
			mu.Lock()
			seen = append(seen, r.Header.Get("chatgpt-account-id"))
			mu.Unlock()
			io.WriteString(w, `{"output":[{"type":"compaction","encrypted_content":"gAAAAAx"}]}`)
		}))
		t.Cleanup(up.Close)
		was := provider.CodexBase
		provider.CodexBase = up.URL + "/backend-api/codex"
		t.Cleanup(func() { provider.CodexBase = was })
		return func() string {
			mu.Lock()
			defer mu.Unlock()
			out := strings.Join(seen, ",")
			seen = nil
			return out
		}
	}
	compact := func(t *testing.T, body string) (int, string) {
		t.Helper()
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("POST", CodexPath+"/responses/compact", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer chatgpt-token")
		New().Handler().ServeHTTP(rec, req)
		return rec.Code, rec.Body.String()
	}

	t.Run("sealed by an account at its cap", func(t *testing.T) {
		codexSignedIn(t, "biz@example.com") // the sign-in is me@example.com (acct-1); biz@example.com is acct-2
		nativeOn(t, "codex")
		seen := compactUp(t)
		if err := provider.SetAccountCap("codex", "biz@example.com", 90); err != nil {
			t.Fatal(err)
		}
		wroteCheckpoint("gAAAAB-sealed-by-biz", sealedBy("biz@example.com"))
		body := `{"model":"gpt-5.5","input":[{"type":"compaction","encrypted_content":"gAAAAB-sealed-by-biz"},{"type":"message","role":"user","content":[{"type":"input_text","text":"go on"}]}]}`

		capUsage(t, map[string]float64{"me@example.com": 10, "biz@example.com": 40})
		if code, out := compact(t, body); code != 200 || seen() != "acct-2" {
			t.Fatalf("under its cap: %d %s", code, out)
		}
		capUsage(t, map[string]float64{"me@example.com": 10, "biz@example.com": 92})
		code, out := compact(t, body)
		if code != 429 || !strings.Contains(out, "90% cap") || !strings.Contains(out, "compacted natively by "+provider.RestShown("codex@biz@example.com")) || !strings.Contains(out, "biz@example.com") {
			t.Fatalf("past its cap: %d %s", code, out)
		}
		if got := seen(); got != "" {
			t.Fatalf("past its cap, the backend was asked as %q", got)
		}
	})

	t.Run("the paused sign-in's compact goes to an account under its cap", func(t *testing.T) {
		codexSignedIn(t, "two@example.com", "three@example.com") // acct-2, acct-3
		seen := compactUp(t)
		if err := provider.SetLoginOn("codex", "me@example.com", false); err != nil {
			t.Fatal(err)
		}
		if err := provider.SetAccountCap("codex", "two@example.com", 90); err != nil {
			t.Fatal(err)
		}
		body := `{"model":"gpt-5.5","input":[{"type":"message","role":"user","content":"ping"}]}`
		capUsage(t, map[string]float64{"two@example.com": 95, "three@example.com": 20})
		if code, out := compact(t, body); code != 200 || seen() != "acct-3" {
			t.Fatalf("one past its cap, one under: %d %s", code, out)
		}
		if err := provider.SetAccountCap("codex", "three@example.com", 90); err != nil {
			t.Fatal(err)
		}
		capUsage(t, map[string]float64{"two@example.com": 95, "three@example.com": 91})
		code, out := compact(t, body)
		if code != 429 || !strings.Contains(out, "90% cap") {
			t.Fatalf("both past their caps: %d %s", code, out)
		}
		if got := seen(); got != "" {
			t.Fatalf("both past their caps, the backend was asked as %q", got)
		}
	})
}
