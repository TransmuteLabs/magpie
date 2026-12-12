package gateway

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/yetone/magpie/internal/provider"
)

// geminiThought is a Gemini stream's chunk with nothing but reasoning,
// which a group holds for a refusal after it (holdThinking).
const geminiThought = `data: {"candidates":[{"content":{"role":"model","parts":[{"text":"hm","thought":true}]}}]}` + "\n\n"

// heldGemini is a held Gemini stream, watched every 5ms, with what is
// written to it: its 200 and the chunks given.
func heldGemini(t *testing.T, chunks ...string) (*holdWriter, *httptest.ResponseRecorder) {
	t.Helper()
	w := watchEvery
	watchEvery = 5 * time.Millisecond
	t.Cleanup(func() { watchEvery = w })
	rec := httptest.NewRecorder()
	h := newHoldWriter(rec, true)
	h.streams = true
	h.Header().Set("Content-Type", "text/event-stream")
	h.WriteHeader(http.StatusOK)
	for _, c := range chunks {
		h.Write([]byte(c))
	}
	return h, rec
}

// watched runs watch, the hold begun ago, until the stream is let
// through or 5s pass (a thousand ticks), and says whether it was.
func watched(h *holdWriter, ago time.Duration) bool {
	h.mu.Lock()
	h.since = time.Now().Add(-ago)
	h.mu.Unlock()
	end := h.watch()
	defer end()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
		time.Sleep(5 * time.Millisecond)
		h.mu.Lock()
		let := h.passing
		h.mu.Unlock()
		if let {
			return true
		}
	}
	return false
}

// ticked runs one of watch's ticks' clock reads, the hold begun ago, and
// says whether the stream was let through.
func ticked(h *holdWriter, ago time.Duration) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.since = time.Now().Add(-ago)
	h.onClock()
	return h.passing
}

// A Gemini stream held for its reasoning (holdThinking) is let through
// once the hold runs out, though the vendor writes nothing after its
// thought: the limit was read only on the next write, and a model that
// thought and then went quiet was held until the agent hung up, as a
// Gemini stream gets no keepalive comment meanwhile (#8358: MiniMax Code
// on a group of gemini-4-carbon, 499 after 4m59s with nothing sent).
// From hahhforest's held-thinking-on-the-clock.
func TestHeldThinkingLetGoOnTheClock(t *testing.T) {
	h, rec := heldGemini(t, geminiThought)
	h.mu.Lock()
	if h.passing || !h.thinking {
		h.mu.Unlock()
		t.Fatalf("a fresh thought: passing %v thinking %v", h.passing, h.thinking)
	}
	h.mu.Unlock()
	if !watched(h, holdThinking+time.Second) || !strings.Contains(rec.Body.String(), `"hm"`) || rec.Code != http.StatusOK {
		t.Fatalf("held past holdThinking with the vendor quiet: %d %q", rec.Code, rec.Body.String())
	}

	// within the hold it stays held: a refusal after it still goes to
	// the next member
	h, rec = heldGemini(t, geminiThought)
	if ticked(h, holdThinking-time.Minute) || rec.Body.Len() > 0 {
		t.Fatalf("let go inside holdThinking: %q", rec.Body.String())
	}
}

// The clock lets through only what is held already, as the vendor's next
// write would have: a stream with nothing held yet waits for its first
// event, whose error would still go to the next candidate, and one that
// ended or failed is left for the gateway to settle.
func TestHeldOnTheClockOnlyWhatIsHeld(t *testing.T) {
	for _, c := range []struct {
		name   string
		chunks []string
		set    func(*holdWriter)
	}{
		{"nothing held", nil, nil},
		{"ended", []string{geminiThought}, func(h *holdWriter) { h.ended = true }},
		{"stuck", []string{geminiThought}, func(h *holdWriter) { h.stuck = "quiet" }},
		{"handed over", []string{geminiThought}, func(h *holdWriter) { h.handedOver = true }},
		{"want whole", []string{geminiThought}, func(h *holdWriter) { h.wantWhole = true }},
	} {
		t.Run(c.name, func(t *testing.T) {
			h, rec := heldGemini(t, c.chunks...)
			if c.set != nil {
				h.mu.Lock()
				c.set(h)
				h.mu.Unlock()
			}
			if ticked(h, holdThinking+time.Second) || rec.Body.Len() > 0 {
				t.Fatalf("let through on the clock: %q", rec.Body.String())
			}
		})
	}
}

// onClock enforces hold limits without committing 200 OK ahead of watch's
// began+keepHeldAfter gate when h.since predates watch's start.
func TestHeldOnClockDoesNotKeepAliveBeforeWatchGate(t *testing.T) {
	k, w := keepHeldAfter, watchEvery
	keepHeldAfter, watchEvery = 2*time.Second, 5*time.Millisecond
	t.Cleanup(func() { keepHeldAfter, watchEvery = k, w })

	const lead = `event: response.created` + "\n" + `data: {"type":"response.created"}` + "\n\n"
	rec := httptest.NewRecorder()
	h := newHoldWriter(rec, true)
	h.streams = true
	h.alive = &keptAlive{proto: provider.Responses, streams: true, told: time.Now()}
	h.Header().Set("Content-Type", "text/event-stream")
	h.WriteHeader(http.StatusOK)
	h.Write([]byte(lead))

	h.mu.Lock()
	h.since = time.Now().Add(-(keepHeldAfter + time.Second))
	h.onClock()
	directSent := h.alive.sent
	h.mu.Unlock()
	if directSent || rec.Flushed || rec.Body.Len() > 0 {
		t.Fatalf("onClock committed keepalive early: sent=%v flushed=%v body=%q", directSent, rec.Flushed, rec.Body.String())
	}

	end := h.watch()
	time.Sleep(30 * time.Millisecond)
	end()

	h.mu.Lock()
	sent, passing := h.alive.sent, h.passing
	h.mu.Unlock()
	if sent || passing || rec.Flushed || rec.Body.Len() > 0 {
		t.Fatalf("watch committed keepalive before began+keepHeldAfter: sent=%v passing=%v flushed=%v body=%q", sent, passing, rec.Flushed, rec.Body.String())
	}
}

func TestHeldNeverStillStopsSilentProvider(t *testing.T) {
	previous := watchEvery
	watchEvery = 5 * time.Millisecond
	t.Cleanup(func() { watchEvery = previous })

	rec := httptest.NewRecorder()
	h := newHoldWriter(rec, true)
	h.streams = true
	h.keepAfter = heldNever
	h.alive = &keptAlive{proto: provider.Responses, streams: true}
	h.heard = time.Now().Add(-translatedQuietLongest - time.Second)
	stopped := make(chan struct{})
	h.stop = func() { close(stopped) }
	end := h.watch()
	select {
	case <-stopped:
	case <-time.After(time.Second):
		end()
		t.Fatal("disabling early keepalives disabled the provider silence timeout")
	}
	end()
	if h.stuck == "" || h.alive.sent || rec.Flushed || rec.Body.Len() > 0 {
		t.Fatalf("unexpected timeout: stuck=%q sent=%v body=%q", h.stuck, h.alive.sent, rec.Body.String())
	}
	h.failStuck()
	if rec.Code != http.StatusGatewayTimeout {
		t.Fatalf("silent provider returned %d", rec.Code)
	}
}

// When a held stream's limit expires on the same tick that keepQuiet is due,
// onClock releases the held stream with its vendor headers before keepQuiet
// can commit a notes-only 200 and prepend a keepalive comment.
func TestHeldOnClockReleasesBeforeKeepQuiet(t *testing.T) {
	const lead = `event: response.created` + "\n" + `data: {"type":"response.created"}` + "\n\n"
	rec := httptest.NewRecorder()
	h := newHoldWriter(rec, true)
	h.streams = true
	h.alive = &keptAlive{proto: provider.Responses, streams: true, told: time.Now()}
	h.Header().Set("Content-Type", "text/event-stream")
	h.heardUpstream(http.Header{"X-Request-Id": {"selected"}, "X-Should-Retry": {"true"}})
	h.WriteHeader(http.StatusOK)
	h.Write([]byte(lead))

	k, w := keepHeldAfter, watchEvery
	keepHeldAfter, watchEvery = 0, 10*time.Millisecond // keepQuiet is due on the first watch tick
	t.Cleanup(func() { keepHeldAfter, watchEvery = k, w })
	if !watched(h, holdLead+time.Second) {
		t.Fatal("held stream did not release past holdLead")
	}
	reply := rec.Result()
	defer reply.Body.Close()
	if reply.Header.Get("X-Request-Id") != "selected" || reply.Header.Get("X-Should-Retry") != "true" {
		t.Fatalf("selected reply lost its vendor headers: %v", reply.Header)
	}
	if strings.Contains(rec.Body.String(), ": keepalive") {
		t.Fatalf("spurious keepalive before release: %q", rec.Body.String())
	}
	if !strings.HasPrefix(rec.Body.String(), lead) {
		t.Fatalf("released body did not start with held event: %q", rec.Body.String())
	}
}
