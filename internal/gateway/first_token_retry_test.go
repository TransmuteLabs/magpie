package gateway

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yetone/magpie/internal/gwmw"
	"github.com/yetone/magpie/internal/provider"
	"github.com/yetone/magpie/internal/requestpolicy"
)

// stallVendor is a vendor over TLS whose replies begin with the
// assistant's role at once and say their text after stall(n), n being the
// request's number from 0: a stream stalled before its first token, as a
// busy connection's often is (uk.jent on Discord). It writes down the
// connection each request came on and each connection it was dialled.
type stallVendor struct {
	srv    *httptest.Server
	stall  func(n int) time.Duration
	refuse func(n int) int // a status the request is answered with at once, 0 for none
	dials  atomic.Int32
	mu     sync.Mutex
	conns  []string
	protos []int
	closed map[string]bool
}

func newStallVendor(t *testing.T, h2 bool, stall func(n int) time.Duration) *stallVendor {
	v := &stallVendor{stall: stall, closed: map[string]bool{}}
	v.srv = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		v.mu.Lock()
		n := len(v.conns)
		v.conns = append(v.conns, r.RemoteAddr)
		v.protos = append(v.protos, r.ProtoMajor)
		v.mu.Unlock()
		if v.refuse != nil {
			if code := v.refuse(n); code != 0 {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(code)
				fmt.Fprintf(w, `{"error":{"message":"refused try%d","type":"invalid_request_error"}}`, n)
				return
			}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		fmt.Fprintf(w, "data: {\"id\":\"try%d\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\"}}]}\n\n", n)
		w.(http.Flusher).Flush()
		if d := v.stall(n); d > 0 {
			select {
			case <-r.Context().Done():
				return
			case <-time.After(d):
			}
		}
		fmt.Fprintf(w, "data: {\"id\":\"try%d\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"answer %d\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n", n, n)
	}))
	v.srv.Config.ConnState = func(c net.Conn, st http.ConnState) {
		switch st {
		case http.StateNew:
			v.dials.Add(1)
		case http.StateClosed, http.StateHijacked:
			v.mu.Lock()
			v.closed[c.RemoteAddr().String()] = true
			v.mu.Unlock()
		}
	}
	v.srv.EnableHTTP2 = h2
	v.srv.StartTLS()
	t.Cleanup(v.srv.Close)
	trustVendor(t, v.srv)
	return v
}

func (v *stallVendor) asked() (conns []string, protos []int) {
	v.mu.Lock()
	defer v.mu.Unlock()
	return append([]string(nil), v.conns...), append([]int(nil), v.protos...)
}

func (v *stallVendor) isClosed(addr string) bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.closed[addr]
}

// stalledOn saves provider id, one key, its chat API on v.
func stalledOn(t *testing.T, id string, firstToken int, v *stallVendor) {
	t.Helper()
	p := provider.Provider{ID: id, Name: strings.ToUpper(id), Key: "k-" + id, Models: []string{"m"}, Chat: v.srv.URL + "/v1", FirstToken: firstToken}
	if err := provider.Save(p); err != nil {
		t.Fatal(err)
	}
}

// stallFirst stalls the first request for long, longer than any test
// waits for it, and answers the others at once. The old gateway waited
// the first out, and answered with it.
func stallFirst(n int) time.Duration {
	if n == 0 {
		return 20 * time.Second
	}
	return 0
}

// uk.jent on Discord: with FirstToken set, the last one left (one model,
// one key) slow to begin is let go once at FirstToken and asked again,
// on a connection dialled for the new request: over HTTP/2 the stalled
// stream's connection stays open after its cancel, and the request after
// would go out on it. Nothing of the try let go reaches the agent, and
// the new connection is closed once its reply is read.
func TestLastOneSlowIsAskedAgainOnANewConnection(t *testing.T) {
	for _, h2 := range []bool{true, false} {
		t.Run(fmt.Sprintf("h2=%v", h2), func(t *testing.T) {
			fresh(t)
			v := newStallVendor(t, h2, stallFirst)
			stalledOn(t, "a", 1, v)
			s := New()
			began := time.Now()
			code, body := postAs(t, s, "", `{"model":"a/m",`+streamHi)
			took := time.Since(began)
			conns, protos := v.asked()
			if code != 200 || !strings.Contains(body, "answer 1") || strings.Contains(body, "try0") {
				t.Fatalf("%d %s (asked on %v)", code, body, conns)
			}
			if took < time.Second || took > 15*time.Second {
				t.Fatalf("took %s; the first try is let go at 1s", took)
			}
			if len(conns) != 2 || conns[0] == conns[1] {
				t.Fatalf("asked on %v; want the second on a new connection", conns)
			}
			if want := map[bool]int{true: 2, false: 1}[h2]; protos[0] != want || protos[1] != want {
				t.Fatalf("spoken HTTP/%v", protos)
			}
			if d := v.dials.Load(); d != 2 {
				t.Fatalf("dialled %d times", d)
			}
			r := lastRoute(s)
			if len(r.Tries) != 2 || r.Tries[0].Fail != failSlow || !strings.HasSuffix(r.Tries[0].Error, "no first token in 1s") || r.Tries[0].Rest != nil || r.Tries[1].Status != 200 {
				t.Fatalf("tries %+v", r.Tries)
			}
			// the connection dialled for the try asked again is the
			// request's alone: closed once its reply is read
			deadline := time.Now().Add(10 * time.Second)
			for !v.isClosed(conns[1]) {
				if time.Now().After(deadline) {
					t.Fatalf("the new connection %s is still open", conns[1])
				}
				time.Sleep(10 * time.Millisecond)
			}
		})
	}
}

// The try let go and asked again doesn't rest the only key: request after
// request, the key is asked first and let go once. The try asked again is
// refused, as an answer would clear the count of slow starts that rests a
// model (servedCandidate), and the cuts are counted for nothing.
func TestLastOneSlowDoesNotRest(t *testing.T) {
	fresh(t)
	v := newStallVendor(t, true, func(n int) time.Duration {
		if n%2 == 0 {
			return 20 * time.Second
		}
		return 0
	})
	v.refuse = func(n int) int { return map[bool]int{true: http.StatusBadRequest}[n%2 == 1] }
	stalledOn(t, "a", 1, v)
	s := New()
	for i := range slowRests + 1 {
		code, body := postAs(t, s, "", `{"model":"a/m",`+streamHi)
		if want := fmt.Sprintf("refused try%d", 2*i+1); code != http.StatusBadRequest || !strings.Contains(body, want) {
			t.Fatalf("request %d: %d %s; want %q", i, code, body, want)
		}
		r := lastRoute(s)
		if len(r.Tries) != 2 || r.Tries[0].Fail != failSlow || r.Tries[0].Rest != nil {
			t.Fatalf("request %d: tries %+v", i, r.Tries)
		}
	}
	for _, id := range []string{"a/m", "a#" + provider.KeyID("k-a") + "/m"} {
		if r, ok := restOf(id); ok {
			t.Fatalf("%s rests: %+v", id, r)
		}
	}
}

// Asked again, the last one is waited for: a second slow start is let go
// no more, and answers when it does. A third request would answer at
// once, so a gateway that let the second go too ends with it, not hangs.
func TestLastOneSlowIsAskedAgainOnce(t *testing.T) {
	fresh(t)
	v := newStallVendor(t, true, func(n int) time.Duration {
		switch n {
		case 0:
			return 20 * time.Second
		case 1:
			return 2500 * time.Millisecond
		}
		return 0
	})
	stalledOn(t, "a", 1, v)
	s := New()
	code, body := postAs(t, s, "", `{"model":"a/m",`+streamHi)
	conns, _ := v.asked()
	if code != 200 || !strings.Contains(body, "answer 1") || len(conns) != 2 {
		t.Fatalf("%d %s (asked %d times)", code, body, len(conns))
	}
	if r := lastRoute(s); len(r.Tries) != 2 || r.Tries[1].Status != 200 {
		t.Fatalf("tries %+v", r.Tries)
	}
}

// With no FirstToken, the last one is waited for as before: asked once.
func TestLastOneSlowWithoutFirstTokenWaits(t *testing.T) {
	fresh(t)
	v := newStallVendor(t, true, func(int) time.Duration { return 1500 * time.Millisecond })
	stalledOn(t, "a", 0, v)
	s := New()
	code, body := postAs(t, s, "", `{"model":"a/m",`+streamHi)
	conns, _ := v.asked()
	if code != 200 || !strings.Contains(body, "answer 0") || len(conns) != 1 {
		t.Fatalf("%d %s (asked %d times)", code, body, len(conns))
	}
}

// In a group with a FirstToken, a member slow to begin goes on to the
// next as before; the last member, slow too, is asked again once, on a
// new connection.
func TestGroupsLastMemberSlowIsAskedAgain(t *testing.T) {
	fresh(t)
	a := newStallVendor(t, true, func(int) time.Duration { return 20 * time.Second })
	b := newStallVendor(t, true, stallFirst)
	stalledOn(t, "a", 0, a)
	stalledOn(t, "b", 0, b)
	if err := provider.SaveGroup(provider.Group{Name: "G", Members: []string{"a/m", "b/m"}, Routing: provider.Ordered, FirstToken: 1}); err != nil {
		t.Fatal(err)
	}
	s := New()
	code, body := postAs(t, s, "", `{"model":"group/g",`+streamHi)
	ac, _ := a.asked()
	bc, _ := b.asked()
	if code != 200 || !strings.Contains(body, "answer 1") || len(ac) != 1 || len(bc) != 2 || bc[0] == bc[1] {
		t.Fatalf("%d %s (a asked on %v, b on %v)", code, body, ac, bc)
	}
	r := lastRoute(s)
	if len(r.Tries) != 3 || r.Tries[0].Fail != failSlow || r.Tries[1].Fail != failSlow || r.Tries[1].Rest != nil || r.Tries[2].Status != 200 {
		t.Fatalf("tries %+v", r.Tries)
	}
}

func TestLastOneSlowHonorsRetryPermits(t *testing.T) {
	zero, one := 0, 1
	for _, tc := range []struct {
		name           string
		root, selected *int
		want           int
	}{
		{"root denied", &zero, &one, 0},
		{"selection denied", &one, &zero, 0},
		{"one resend", &one, &one, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fresh(t)
			v := newStallVendor(t, true, func(n int) time.Duration {
				if n == 0 {
					return 1500 * time.Millisecond
				}
				return 0
			})
			stalledOn(t, "a", 1, v)
			s := New()
			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"a/m",`+streamHi))
			ctx := requestpolicy.WithConfig(req.Context(), &requestpolicy.Config{
				Defaults: requestpolicy.Options{MaxTotalRetries: tc.root},
				Providers: map[string]requestpolicy.Options{
					"a": {Models: map[string]requestpolicy.Options{"m": {MaxRetries: tc.selected}}},
				},
			})
			rec := httptest.NewRecorder()
			s.Handler().ServeHTTP(rec, req.WithContext(ctx))
			conns, _ := v.asked()
			total, selected := requestpolicy.FromContext(ctx).Counts("a")
			if rec.Code != 200 || !strings.Contains(rec.Body.String(), fmt.Sprintf("answer %d", tc.want)) ||
				len(conns) != 1+tc.want || total != tc.want || selected != tc.want {
				t.Fatalf("status %d, body %s, dispatches %d, permits %d/%d", rec.Code, rec.Body, len(conns), total, selected)
			}
			tries := lastRoute(s).Tries
			if len(tries) != 1+tc.want || (tries[0].Fail == failSlow) != (tc.want == 1) || tries[len(tries)-1].Status != 200 {
				t.Fatalf("attempt receipts: %+v", tries)
			}
		})
	}
}

func TestLastOneSlowReservesBriefCandidate(t *testing.T) {
	for _, tc := range []struct {
		name                string
		root, slow, brief   int
		wantSlow, wantBrief int
	}{
		{"brief comes first", 1, 1, 1, 1, 1},
		{"only brief authorized", 1, 0, 1, 1, 1},
		{"only fresh resend authorized", 1, 1, 0, 2, 0},
		{"no root permit", 0, 1, 1, 1, 0},
		{"neither destination authorized", 1, 0, 0, 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fresh(t)
			slow := newStallVendor(t, true, func(n int) time.Duration {
				if n == 0 {
					return 2 * time.Second
				}
				return 0
			})
			brief := newStallVendor(t, true, func(int) time.Duration { return 0 })
			stalledOn(t, "a", 1, slow)
			stalledOn(t, "b", 0, brief)
			if err := provider.SaveGroup(provider.Group{Name: "G", Members: []string{"a/m", "b/m"}, Routing: provider.Ordered}); err != nil {
				t.Fatal(err)
			}
			s := New()
			restFor(t, s, "g", map[string]time.Time{"a": time.Now().Add(time.Minute)})
			restAs(t, failRate, "b")

			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"group/g",`+streamHi))
			ctx := requestpolicy.WithConfig(req.Context(), &requestpolicy.Config{
				Defaults: requestpolicy.Options{MaxTotalRetries: &tc.root},
				Providers: map[string]requestpolicy.Options{
					"a": {Models: map[string]requestpolicy.Options{"m": {MaxRetries: &tc.slow}}},
					"b": {Models: map[string]requestpolicy.Options{"m": {MaxRetries: &tc.brief}}},
				},
			})
			rec := httptest.NewRecorder()
			s.Handler().ServeHTTP(rec, req.WithContext(ctx))

			slowConns, _ := slow.asked()
			briefConns, _ := brief.asked()
			budget := requestpolicy.FromContext(ctx)
			total, spentSlow := budget.Counts("a")
			_, spentBrief := budget.Counts("b")
			wantResend := tc.wantSlow - 1
			if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), fmt.Sprintf("answer %d", wantResend)) ||
				len(slowConns) != tc.wantSlow || len(briefConns) != tc.wantBrief ||
				total != wantResend+tc.wantBrief || spentSlow != wantResend || spentBrief != tc.wantBrief {
				t.Fatalf("status %d, body %s, dispatches %d/%d, permits %d (%d/%d)", rec.Code, rec.Body, len(slowConns), len(briefConns), total, spentSlow, spentBrief)
			}
			if wantResend != 0 && slowConns[0] == slowConns[1] {
				t.Fatal("fresh resend reused the stalled connection")
			}
			tries := lastRoute(s).Tries
			if len(tries) != 1+total || (tries[0].Fail == failSlow) != (total == 1) || tries[len(tries)-1].Status != http.StatusOK {
				t.Fatalf("attempt receipts: %+v", tries)
			}
		})
	}
}

func TestLastOneSlowKeepsStreamWhenBriefCandidateAtSessionCap(t *testing.T) {
	for _, rootDenied := range []bool{false, true} {
		t.Run(fmt.Sprintf("rootDenied=%t", rootDenied), func(t *testing.T) {
			fresh(t)
			slow := newStallVendor(t, true, func(int) time.Duration { return 2 * time.Second })
			brief := newStallVendor(t, true, func(int) time.Duration { return 0 })
			stalledOn(t, "a", 1, slow)
			if err := provider.Save(provider.Provider{
				ID: "b", Name: "B", Key: "k-b", Models: []string{"m"}, Chat: brief.srv.URL + "/v1", MaxSessions: 1,
			}); err != nil {
				t.Fatal(err)
			}
			if err := provider.SaveGroup(provider.Group{Name: "G", Members: []string{"a/m", "b/m"}, Routing: provider.Ordered}); err != nil {
				t.Fatal(err)
			}
			s := New()
			owner := "b#" + provider.KeyID("k-b")
			wantActive := 0
			if !rootDenied {
				leave, full, _ := s.acctSessions.enter([]sessionCap{{owner, 1}}, "another conversation")
				if full != nil {
					t.Fatal("could not seat the fixture conversation")
				}
				defer leave(false)
				wantActive = 1
			}
			restFor(t, s, "g", map[string]time.Time{"a": time.Now().Add(time.Minute)})
			restAs(t, failRate, "b")

			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"group/g",`+streamHi))
			zero, root := 0, 1
			if rootDenied {
				root = 0
			}
			ctx := requestpolicy.WithConfig(req.Context(), &requestpolicy.Config{
				Defaults:  requestpolicy.Options{MaxTotalRetries: &root},
				Providers: map[string]requestpolicy.Options{"a": {MaxRetries: &zero}},
			})
			rec := httptest.NewRecorder()
			s.Handler().ServeHTTP(rec, req.WithContext(ctx))
			slowConns, _ := slow.asked()
			briefConns, _ := brief.asked()
			total, _ := requestpolicy.FromContext(ctx).Counts("b")
			if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "answer 0") ||
				len(slowConns) != 1 || len(briefConns) != 0 || total != 0 {
				t.Fatalf("status %d, body %s, dispatches %d/%d, permits %d", rec.Code, rec.Body, len(slowConns), len(briefConns), total)
			}
			if got := s.acctSessions.count(owner); got != wantActive {
				t.Fatalf("alternate session count %d, want %d", got, wantActive)
			}
		})
	}
}

func TestLastOneSlowCarriesBriefSessionClaimAcrossDispatch(t *testing.T) {
	for _, abandon := range []bool{false, true} {
		t.Run(fmt.Sprintf("cancel=%t", abandon), func(t *testing.T) {
			fresh(t)
			slow := newStallVendor(t, true, func(int) time.Duration { return 0 })
			brief := newStallVendor(t, true, func(int) time.Duration { return 0 })
			stalledOn(t, "a", 1, slow)
			if err := provider.Save(provider.Provider{
				ID: "b", Name: "B", Key: "k-b", Models: []string{"old", "new"}, Chat: brief.srv.URL + "/v1", MaxSessions: 1,
			}); err != nil {
				t.Fatal(err)
			}
			if _, changed, err := provider.SetModelID("b/old", "m"); err != nil || !changed {
				t.Fatalf("set initial alias: changed %v, error %v", changed, err)
			}
			if err := provider.SaveGroup(provider.Group{Name: "G", Members: []string{"a/m", "b/m"}, Routing: provider.Ordered}); err != nil {
				t.Fatal(err)
			}
			s := New()
			group, members, ok := provider.FindGroup("group/g")
			if !ok {
				t.Fatal("fixture group is unavailable")
			}
			planned, _ := s.planGroup(group.Live(), members, provider.Chat)
			if !slices.ContainsFunc(planned, func(c candidate) bool {
				return c.p.ID == "b" && c.model == "m" && c.p.OwnModelID(c.model) == "old"
			}) {
				t.Fatal("fixture did not plan the alternate with the initial alias")
			}
			restFor(t, s, "g", map[string]time.Time{"a": time.Now().Add(time.Minute)})
			restAs(t, failRate, "b")
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()
			zero, one := 0, 1
			ctx = requestpolicy.WithConfig(ctx, &requestpolicy.Config{
				Defaults: requestpolicy.Options{MaxTotalRetries: &one},
				Providers: map[string]requestpolicy.Options{
					"a": {MaxRetries: &zero},
					"b": {Models: map[string]requestpolicy.Options{"old": {MaxRetries: &one}, "new": {MaxRetries: &zero}}},
				},
			})
			owner := "b#" + provider.KeyID("k-b")
			caps := []sessionCap{{owner, 1}}
			var atBarrier, rivalRefused, sentOld atomic.Bool
			transport := s.client.Transport
			s.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Host == brief.srv.Listener.Addr().String() {
					raw, err := io.ReadAll(r.Body)
					r.Body.Close()
					if err != nil {
						return nil, err
					}
					r.Body = io.NopCloser(strings.NewReader(string(raw)))
					sentOld.Store(requestpolicy.SelectedModel(r.Context()) == "old" && strings.Contains(string(raw), `"model":"old"`))
					return transport.RoundTrip(r)
				}
				if r.URL.Host != slow.srv.Listener.Addr().String() {
					return transport.RoundTrip(r)
				}
				// The cutoff has happened, but the original transport has
				// yet to return, so the alternate cannot have dispatched.
				<-r.Context().Done()
				if ctx.Err() != nil {
					return nil, r.Context().Err()
				}
				atBarrier.Store(true)
				leave, full, _ := s.acctSessions.enter(caps, "rival conversation")
				rivalRefused.Store(full != nil)
				if leave != nil {
					defer leave(false)
				}
				if abandon {
					cancel()
				} else {
					if _, changed, err := provider.SetModelID("b/new", "m"); err != nil || !changed {
						t.Errorf("replace alias at cutoff: changed %v, error %v", changed, err)
					}
				}
				return nil, r.Context().Err()
			})

			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"group/g",`+streamHi))
			rec := httptest.NewRecorder()
			s.Handler().ServeHTTP(rec, req.WithContext(ctx))
			conns, _ := brief.asked()
			total, selected := requestpolicy.FromContext(ctx).Counts("b")
			if !atBarrier.Load() || !rivalRefused.Load() || total != 1 || selected != 1 {
				t.Fatalf("cutoff barrier %v, rival refused %v, permits %d/%d", atBarrier.Load(), rivalRefused.Load(), total, selected)
			}
			if abandon {
				if len(conns) != 0 || s.acctSessions.count(owner) != 0 {
					t.Fatalf("abandoned handover kept the slot or dispatched: %d active, %d requests", s.acctSessions.count(owner), len(conns))
				}
			} else if rec.Code != http.StatusOK || len(conns) != 1 || !sentOld.Load() || s.acctSessions.count(owner) != 1 {
				t.Fatalf("handover status %d, active %d, requests %d, sent reserved model %v: %s", rec.Code, s.acctSessions.count(owner), len(conns), sentOld.Load(), rec.Body)
			}
		})
	}
}

func TestLastOneSlowRechecksBriefRestAtCutoff(t *testing.T) {
	for _, hold := range []string{"retry-after", "remote", "openrouter-free"} {
		t.Run(hold, func(t *testing.T) {
			fresh(t)
			slow := newStallVendor(t, true, func(int) time.Duration { return 2 * time.Second })
			brief := newStallVendor(t, true, func(int) time.Duration { return 0 })
			stalledOn(t, "a", 1, slow)
			if hold == "openrouter-free" {
				if err := provider.Save(provider.Provider{
					ID: "b", Name: "B", Preset: "openrouter", Key: "k-b",
					Models: []string{"x/a:free"}, Chat: brief.srv.URL + "/v1",
				}); err != nil {
					t.Fatal(err)
				}
				if _, changed, err := provider.SetModelID("b/x/a:free", "m"); err != nil || !changed {
					t.Fatalf("set model alias: changed %v, error %v", changed, err)
				}
			} else {
				stalledOn(t, "b", 0, brief)
			}
			if err := provider.SaveGroup(provider.Group{Name: "G", Members: []string{"a/m", "b/m"}, Routing: provider.Ordered}); err != nil {
				t.Fatal(err)
			}
			s := New()
			restFor(t, s, "g", map[string]time.Time{"a": time.Now().Add(time.Minute)})
			restAs(t, failRate, "b")
			transport := s.client.Transport
			s.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Host == slow.srv.Listener.Addr().String() {
					// The route has set up the watchdog. Another request
					// now puts b on hold before the first-token cutoff.
					if hold == "openrouter-free" {
						restAs(t, failRate, "b/\x00openrouter-free")
					} else {
						restingUntil.Lock()
						rest := restingUntil.note["b"]
						rest.there = hold == "remote"
						if hold == "retry-after" {
							rest.By = hold
						}
						restingUntil.note["b"] = rest
						restingUntil.Unlock()
					}
				}
				return transport.RoundTrip(r)
			})
			zero, one := 0, 1
			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"group/g",`+streamHi))
			ctx := requestpolicy.WithConfig(req.Context(), &requestpolicy.Config{
				Defaults:  requestpolicy.Options{MaxTotalRetries: &one},
				Providers: map[string]requestpolicy.Options{"a": {MaxRetries: &zero}},
			})
			rec := httptest.NewRecorder()
			s.Handler().ServeHTTP(rec, req.WithContext(ctx))
			conns, _ := brief.asked()
			total, _ := requestpolicy.FromContext(ctx).Counts("b")
			if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "answer 0") || len(conns) != 0 || total != 0 {
				t.Fatalf("status %d, body %s, alternate requests %d, permits %d", rec.Code, rec.Body, len(conns), total)
			}
		})
	}
}

func TestLastOneSlowBriefRequiresStableAccountAdmission(t *testing.T) {
	fresh(t)
	req := withWires(httptest.NewRequest(http.MethodPost, "/", nil))
	account := provider.Provider{ID: "account", Account: &provider.Account{Agent: "codex"}}
	if _, ok := briefHandoverProvider(req.Context(), account); ok {
		t.Fatal("account whose cap comes from stored picks was eligible for cutoff")
	}
	account.MaxSessions = 1
	if got, ok := briefHandoverProvider(req.Context(), account); !ok || got.SessionLimit() != 1 {
		t.Fatalf("account with explicit cap: eligible %v, cap %d", ok, got.SessionLimit())
	}
	withHooks := context.WithValue(req.Context(), triedKey{}, mwRuns{accounts: []gwmw.Accounts{nil}})
	if _, ok := briefHandoverProvider(withHooks, account); ok {
		t.Fatal("account subject to a middleware veto was eligible for cutoff")
	}
	key := provider.Provider{ID: "key"}
	if _, ok := briefHandoverProvider(withHooks, key); !ok {
		t.Fatal("account hooks prevented cutoff for an API key")
	}
}

// slowOnce stalls the first request it takes until it is let go, and
// answers each after it as then does.
type slowOnce struct {
	n    atomic.Int32
	then rateUp
}

func (h *slowOnce) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if h.n.Add(1) == 1 {
		// read whole, so the server sees the try let go and ends it
		io.Copy(io.Discard, r.Body)
		select {
		case <-time.After(20 * time.Second):
		case <-r.Context().Done():
		}
		return
	}
	h.then.ServeHTTP(w, r)
}

// A group's slow last try is the last one left when no member left out
// can be asked after it (#9166): the other member rests for good (its
// quota), or rests for a moment but another request was handed it
// within handOnEvery. The slow one is asked again on a new connection,
// as a lone provider's is, and the member left out isn't asked.
func TestGroupSlowLastWithNobodyBriefIsAskedAgain(t *testing.T) {
	for name, tc := range map[string]struct {
		rest         Rest
		handedLately bool
	}{
		"other out for its quota":           {rest: Rest{Why: failQuota, Status: http.StatusTooManyRequests, By: "quota"}},
		"other handed another a moment ago": {rest: momentsRate, handedLately: true},
	} {
		t.Run(name, func(t *testing.T) {
			a, b := &slowOnce{}, &rateUp{}
			s := rateLeftGroupOf(t, tc.rest, provider.PatienceOff, a, b)
			g, ms, _ := provider.FindGroup("group/g")
			g.FirstToken = 1
			if err := provider.SaveGroup(g); err != nil {
				t.Fatal(err)
			}
			if tc.handedLately {
				cs, _ := s.planGroup(g.Live(), ms, provider.Chat)
				for _, c := range cs {
					if c.p.ID == "b" {
						noteAskedResting(c)
					}
				}
			}
			code, body := postAs(t, s, "", `{"model":"group/g","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
			if code != 200 || !strings.Contains(body, "answered") || a.n.Load() != 2 || b.asked() != 0 {
				t.Fatalf("%d %s (a %d, b %d)", code, body, a.n.Load(), b.asked())
			}
			r := lastRoute(s)
			if len(r.Tries) != 2 || r.Tries[0].Fail != failSlow || r.Tries[0].Rest != nil || r.Tries[1].Status != 200 {
				t.Fatalf("tries %+v", r.Tries)
			}
		})
	}
}
