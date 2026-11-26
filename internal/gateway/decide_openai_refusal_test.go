package gateway

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/yetone/magpie/internal/catalog"
	"github.com/yetone/magpie/internal/provider"
	"github.com/yetone/magpie/internal/usage"
)

func TestOpenAIDecisionsFullRefusalFallsBackWithoutCaching(t *testing.T) {
	const primary, fallback = "openai/gpt-6-luna", "fallback/judge"
	s, up, _ := openaiClassified(t, primary, provider.Rule{Use: "b/big", Intent: "debugging"})
	t.Cleanup(s.idle.stop)
	up.refuse = []string{"intent"}
	second := &clsUp{answer: "1"}
	backend := httptest.NewServer(second)
	t.Cleanup(backend.Close)
	if err := provider.Save(provider.Provider{ID: "fallback", Name: "Fallback", Key: "k-fallback", Models: []string{"judge"}, Chat: backend.URL + "/v1"}); err != nil {
		t.Fatal(err)
	}
	if err := catalog.SaveLive("fallback", backend.URL+"/v1", []catalog.Model{{ID: "judge", Context: 32000}}); err != nil {
		t.Fatal(err)
	}
	g, _, _ := provider.FindGroup("group/r")
	g.SetClassifiers([]string{primary, fallback})
	if err := provider.SaveGroup(g); err != nil {
		t.Fatal(err)
	}

	body := chat("why did the verdict fixture crash?", nil, 0, "")
	for i, session := range []string{"first-refusal", "repeated-refusal"} {
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/v1/chat/completions", strings.NewReader(body))
		req.RemoteAddr = "127.0.0.1:23456"
		req.Header.Set("X-Session-ID", session)
		rec := httptest.NewRecorder()
		s.Front().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "from kb") {
			t.Fatalf("turn %d did not route by the fallback: %d %s", i+1, rec.Code, rec.Body)
		}
		r := lastRoute(s)
		if r.Rule == nil || r.Rule.Classified == nil {
			t.Fatalf("turn %d missing classifier trace: %+v", i+1, r.Rule)
		}
		c := r.Rule.Classified
		if c.By != fallback || c.Intent != "debugging" || c.Error != "" || c.Cached != (i == 1) ||
			len(c.Tried) != 1 || c.Tried[0].By != primary || !strings.Contains(c.Tried[0].Error, "refused to answer") {
			t.Fatalf("turn %d classifier trace: %+v", i+1, c)
		}
	}

	hits, bodies := up.got()
	if len(hits) != 2 || second.n() != 1 {
		t.Fatalf("primary sends=%q, fallback sends=%d, want two decisions and one fallback", hits, second.n())
	}
	for i, hit := range hits {
		if hit != "api.openai.com/v1/decisions Bearer sk-openai" {
			t.Fatalf("unexpected decision request: %s", hit)
		}
		qs, _ := bodies[i]["questions"].([]any)
		if len(qs) != 1 || qs[0].(map[string]any)["name"] != "intent" {
			t.Fatalf("turn %d did not ask for intent alone: %v", i+1, qs)
		}
	}
	var primaryRows, fallbackRows int
	for _, row := range usage.Load(time.Time{}) {
		if row.Kind != "routing" {
			continue
		}
		switch row.Provider {
		case "openai":
			primaryRows++
			if row.Status != http.StatusOK || row.Input != 42 || !row.ByMagpie() {
				t.Fatalf("refusal lost the upstream decision usage: %+v", row)
			}
		case "fallback":
			fallbackRows++
		}
	}
	if primaryRows != 2 || fallbackRows != 1 {
		t.Fatalf("routing usage: %d primary rows, %d fallback rows; want 2 and 1", primaryRows, fallbackRows)
	}
}
