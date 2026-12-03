package gateway

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yetone/magpie/internal/provider"
	"github.com/yetone/magpie/internal/requestpolicy"
)

// heldModel answers only once let go (or its request is given up on),
// counting each ask and telling of it on arrived.
type heldModel struct {
	asks    atomic.Int32
	arrived chan struct{}
	let     chan struct{}
}

func newHeldModel() *heldModel {
	return &heldModel{arrived: make(chan struct{}, 8), let: make(chan struct{})}
}

func (h *heldModel) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	io.ReadAll(r.Body)
	h.asks.Add(1)
	h.arrived <- struct{}{}
	select {
	case <-h.let:
	case <-r.Context().Done():
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	io.WriteString(w, chatStreamOK)
}

// countedOK answers at once and counts its asks.
type countedOK struct{ asks atomic.Int32 }

func (c *countedOK) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	io.ReadAll(r.Body)
	c.asks.Add(1)
	w.Header().Set("Content-Type", "text/event-stream")
	io.WriteString(w, chatStreamOK)
}

// slowRested puts a/m where restSlow leaves a model slow to start again
// and again: resting for it, its rest ending at until.
func slowRested(until time.Time) {
	slowRestedModel("a/m", "m", until)
}

func slowRestedModel(id, model string, until time.Time) {
	restingUntil.Lock()
	restingUntil.m[id] = until
	restingUntil.note[id] = Rest{Why: failSlow, Status: http.StatusGatewayTimeout, By: "cooldown", Failures: slowRests, Key: id, Model: model, Until: until}
	restingUntil.Unlock()
}

// twoGroupsShareA is a slow-to-start a/m and a ready b/m, both members of
// groups G and H, in that order, each timing a first token at 60s.
func twoGroupsShareA(t *testing.T) (*heldModel, *countedOK) {
	t.Helper()
	a, b := newHeldModel(), &countedOK{}
	serveOn(t, "a", "ka", []string{"m"}, a)
	serveOn(t, "b", "kb", []string{"m"}, b)
	for _, name := range []string{"G", "H"} {
		if err := provider.SaveGroup(provider.Group{Name: name, Members: []string{"a/m", "b/m"}, Routing: provider.Ordered, FirstToken: 60}); err != nil {
			t.Fatal(err)
		}
	}
	return a, b
}

const streamTo = `{"model":"%s","stream":true,"messages":[{"role":"user","content":"hi"}]}`

func streamReq(model string) string { return strings.Replace(streamTo, "%s", model, 1) }

// askIn sends model a request in the background; its status comes on
// the channel. cancel gives the request up.
func askIn(t *testing.T, s *Server, model string) (<-chan int, context.CancelFunc) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan int, 1)
	go func() {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(streamReq(model))).WithContext(ctx)
		s.Handler().ServeHTTP(rec, req)
		done <- rec.Code
	}()
	return done, cancel
}

func arrives(t *testing.T, a *heldModel, what string) {
	t.Helper()
	select {
	case <-a.arrived:
	case <-time.After(10 * time.Second):
		t.Fatalf("%s: a/m was not asked", what)
	}
}

// A model that rested for slow starts and is shared by two groups is asked
// by one request at a time once its rest is over (lumokato on Discord, 63
// slow starts in a rest of one model shared by several groups): while the
// first request finds out whether it is back, another group's request goes
// on to its next member at once, rather than wait out its own 60s for a
// first token on the same model. Once it answers, it is everyone's again.
func TestSlowModelAskedOnceAcrossGroups(t *testing.T) {
	fresh(t)
	a, b := twoGroupsShareA(t)
	slowRested(time.Now().Add(-time.Second))
	s := New()
	probe, cancel := askIn(t, s, "group/g")
	defer cancel()
	arrives(t, a, "the first request after its rest")

	other, cancelOther := askIn(t, s, "group/h")
	defer cancelOther()
	select {
	case code := <-other:
		if code != 200 || b.asks.Load() != 1 {
			t.Fatalf("the other group's request: %d, b asked %d times", code, b.asks.Load())
		}
	case <-a.arrived:
		t.Fatal("a/m was asked again while the first request asked it whether it is back")
	case <-time.After(10 * time.Second):
		t.Fatal("the other group's request didn't end")
	}
	if n := a.asks.Load(); n != 1 {
		t.Fatalf("a/m asked %d times", n)
	}

	close(a.let)
	if code := <-probe; code != 200 {
		t.Fatalf("the request asking a/m: %d", code)
	}
	if _, ok := restOf("a/m"); ok {
		t.Fatal("a/m answered and still rests")
	}
	if code, _ := postAs(t, s, "", streamReq("group/h")); code != 200 || a.asks.Load() != 2 || b.asks.Load() != 1 {
		t.Fatalf("after it answered: %d, a asked %d times, b %d", code, a.asks.Load(), b.asks.Load())
	}
}

// A model with no other candidate behind it is asked while another
// request asks it whether it is back, and while it rests for slow starts:
// a user with one provider waits for a slow answer rather than be told
// 503.
func TestLoneSlowModelStillAsked(t *testing.T) {
	fresh(t)
	a, b := twoGroupsShareA(t)
	slowRested(time.Now().Add(-time.Second))
	s := New()
	probe, cancel := askIn(t, s, "group/g")
	defer cancel()
	arrives(t, a, "the first request after its rest")
	lone, cancelLone := askIn(t, s, "a/m")
	defer cancelLone()
	arrives(t, a, "asked by name while another request asks it")
	slowRested(time.Now().Add(time.Minute))
	resting, cancelResting := askIn(t, s, "a/m")
	defer cancelResting()
	arrives(t, a, "asked by name while it rests")
	close(a.let)
	for _, ch := range []<-chan int{probe, lone, resting} {
		if code := <-ch; code != 200 {
			t.Fatalf("%d", code)
		}
	}
	if n := b.asks.Load(); n != 0 {
		t.Fatalf("b/m asked %d times", n)
	}
}

// The one ask is given back when its request is given up on, so the next
// request asks the model whether it is back.
func TestSlowModelAskGivenBackOnCancel(t *testing.T) {
	fresh(t)
	a, b := twoGroupsShareA(t)
	slowRested(time.Now().Add(-time.Second))
	s := New()
	probe, cancel := askIn(t, s, "group/g")
	arrives(t, a, "the first request after its rest")
	cancel()
	<-probe
	next, cancelNext := askIn(t, s, "group/h")
	defer cancelNext()
	arrives(t, a, "the request after the first was given up on")
	close(a.let)
	if code := <-next; code != 200 || b.asks.Load() != 0 {
		t.Fatalf("%d, b asked %d times", code, b.asks.Load())
	}
}

// Record a model-scoped window through both SDK accounts' actual refusals.
func slowProbeWindow(t *testing.T) (*Server, string, *atomic.Int32) {
	t.Helper()
	var sends atomic.Int32
	id := installPolicyRouteFixture(t, func(w http.ResponseWriter, r *http.Request) {
		sends.Add(1)
		var request struct{ Model string }
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if request.Model == "paid" {
			json.NewEncoder(w).Encode(map[string]string{"chatStream": chatStreamOK})
			return
		}
		window := map[string]any{"id": "free", "models": []string{"free"}, "resetAt": time.Now().Add(time.Minute).UTC().Format(time.RFC3339Nano)}
		json.NewEncoder(w).Encode(policyFixtureRefusal("quota", "model", []any{window}, http.StatusTooManyRequests))
	})
	s := New()
	t.Cleanup(s.idle.stop)
	model := id + "/free"
	response := mediaFixtureCall(s.Front(), "POST", "/v1/chat/completions", `{"model":"`+model+`","messages":[{"role":"user","content":"prime"}]}`)
	if response.Code != 429 || response.Header().Get("Retry-After") == "" || sends.Load() != 2 {
		t.Fatalf("prime: %d, %d sends: %s", response.Code, sends.Load(), response.Body)
	}
	return s, model, &sends
}

func slowProbeStream(t *testing.T, ctx context.Context, s *Server, body string) (*httptest.ResponseRecorder, <-chan struct{}) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = "127.0.0.1:54321"
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.Front().ServeHTTP(rec, req)
	}()
	t.Cleanup(func() { cancel(); <-done })
	return rec, done
}

func TestSlowProbeStillAsksLastEligibleBeforeSDKWindow(t *testing.T) {
	for _, scenario := range []struct {
		name       string
		probeTaken bool
		tokenFloor bool
	}{
		{name: "takes_probe"},
		{name: "probe_already_held", probeTaken: true},
		{name: "retries_with_same_probe", tokenFloor: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			testSlowProbeLastEligible(t, scenario.probeTaken, scenario.tokenFloor)
		})
	}
}

func testSlowProbeLastEligible(t *testing.T, probeTaken, tokenFloor bool) {
	t.Helper()
	s, blocked, sends := slowProbeWindow(t)
	a := newHeldModel()
	var refused atomic.Int32
	var relay http.Handler = a
	body := streamReq("group/fallback")
	if tokenFloor {
		body = `{"model":"group/fallback","stream":true,"max_tokens":1,"messages":[{"role":"user","content":"hi"}]}`
		relay = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var input struct {
				MaxTokens int `json:"max_tokens"`
			}
			if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
				t.Error(err)
				http.Error(w, "invalid request", http.StatusBadRequest)
				return
			}
			switch input.MaxTokens {
			case 1:
				refused.Add(1)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				io.WriteString(w, `{"error":{"message":"Invalid 'max_tokens': must be greater than or equal to 16, got 1","type":"invalid_request_error"}}`)
			case 16:
				a.ServeHTTP(w, r)
			default:
				t.Errorf("unexpected max_tokens: %d", input.MaxTokens)
				http.Error(w, "invalid max_tokens", http.StatusBadRequest)
			}
		})
	}
	serveOn(t, "a", "ka", []string{"m"}, relay)
	if err := provider.SaveGroup(provider.Group{Name: "Fallback", Members: []string{"a/m", blocked}, Routing: provider.Ordered, FirstToken: 1}); err != nil {
		t.Fatal(err)
	}
	slowRested(time.Now().Add(-time.Second))
	expectedAsks := int32(1)
	var first <-chan struct{}
	if probeTaken {
		_, first = slowProbeStream(t, t.Context(), s, streamReq("a/m"))
		arrives(t, a, "the first probe")
		expectedAsks++
	}
	rec, group := slowProbeStream(t, t.Context(), s, body)
	select {
	case <-a.arrived:
	case <-group:
		t.Fatalf("skipped the last eligible model: %d %s", rec.Code, rec.Body)
	case <-time.After(10 * time.Second):
		t.Fatal("the group request did not reach a/m")
	}
	// A is also the last eligible model for first-token timing.
	select {
	case <-group:
		t.Fatalf("cut off a/m before it answered: %d %s", rec.Code, rec.Body)
	case <-time.After(1250 * time.Millisecond):
	}
	close(a.let)
	if first != nil {
		<-first
	}
	<-group
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "from b") || a.asks.Load() != expectedAsks || sends.Load() != 2 {
		t.Fatalf("status=%d a=%d SDK=%d body=%s", rec.Code, a.asks.Load(), sends.Load(), rec.Body)
	}
	if tokenFloor && refused.Load() != 1 {
		t.Fatalf("got %d token-floor refusals, want one", refused.Load())
	}
}

func TestSlowProbeReleasedBeforeSDKWindowWait(t *testing.T) {
	s, blocked, sends := slowProbeWindow(t)
	id := strings.TrimSuffix(blocked, "/free")
	available := id + "/paid"
	spare := &countedOK{}
	serveOn(t, "spare", "ks", []string{"m"}, spare)
	for name, next := range map[string]string{"waiter": blocked, "observer": "spare/m"} {
		if err := provider.SaveGroup(provider.Group{Name: name, Members: []string{available, next}, Routing: provider.Ordered}); err != nil {
			t.Fatal(err)
		}
	}
	onMiddleware(t, `
export function onRequest(body, ctx) { ctx.state.waiter = body.model === "group/waiter"; return body; }
export function onAccount(account, ctx) {
  if (ctx.state.waiter && account.model === "paid") return {skip:true};
}
`)
	accounts, err := provider.ExtensionProviders()
	if err != nil {
		t.Fatal(err)
	}
	var probes []candidate
	for _, p := range accounts {
		if p.ID == id && p.Account != nil {
			probe := candidate{p: p, model: "paid"}
			probes = append(probes, probe)
			slowRestedModel(probe.restID(), probe.model, time.Now().Add(-time.Second))
		}
	}
	if len(probes) != 2 {
		t.Fatalf("expected two signed-in accounts, found %d", len(probes))
	}
	limit := 90_000
	ctx := requestpolicy.WithConfig(t.Context(), &requestpolicy.Config{Defaults: requestpolicy.Options{ShortWaitMS: &limit, MaxDelayMS: &limit}})
	rec, waiter := slowProbeStream(t, ctx, s, streamReq("group/waiter"))
	// A's middleware skip costs no permit. B reserves one before its wait.
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	timeout := time.After(10 * time.Second)
	for {
		if total, _ := requestpolicy.FromContext(ctx).Counts(""); total > 0 {
			break
		}
		select {
		case <-waiter:
			t.Fatalf("ended before B's wait: %d %s", rec.Code, rec.Body)
		case <-ticker.C:
		case <-timeout:
			t.Fatal("B did not reserve its wait")
		}
	}
	for _, probe := range probes {
		held, ok := takeSlowAsk(probe)
		if !ok || held != probe.restID() {
			t.Fatalf("the probe for %s was not returned before B's wait", probe.restID())
		}
		letSlowAsk(held)
	}
	observer, done := slowProbeStream(t, t.Context(), s, streamReq("group/observer"))
	<-done
	if observer.Code != 200 || spare.asks.Load() != 0 || sends.Load() != 3 {
		t.Fatalf("status=%d spare=%d SDK=%d", observer.Code, spare.asks.Load(), sends.Load())
	}
	select {
	case <-waiter:
		t.Fatal("B's wait ended before the observer finished")
	default:
	}
}
