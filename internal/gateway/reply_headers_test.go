package gateway

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yetone/magpie/internal/provider"
	"github.com/yetone/magpie/internal/requestpolicy"
	"github.com/yetone/magpie/internal/settings"
)

// the vendor's reply headers, each kind of them: request ids passed on by
// default, one the user lists in another case, and ones never passed on
func setVendorHeaders(h http.Header, id string) {
	h.Set("X-Oneapi-Request-Id", "oneapi-"+id)
	h.Set("X-Request-Id", "xr-"+id)
	h.Set("X-Trace-Token", "trace-"+id)
	h.Set("X-Unlisted", "no")
	h.Set("Set-Cookie", "session=secret")
	h.Set("Access-Control-Allow-Origin", "*")
}

const (
	rhAnthropicJSON = `{"id":"msg_1","type":"message","role":"assistant","model":"sol","content":[{"type":"text","text":"hello"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`
	rhAnthropicSSE  = "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"sol\",\"content\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":0}}}\n\n" +
		"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n" +
		"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"hello\"}}\n\n" +
		"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n" +
		"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":1}}\n\n" +
		"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
	rhChatJSON = `{"id":"c1","object":"chat.completion","model":"sol","choices":[{"index":0,"message":{"role":"assistant","content":"hello"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`
	rhChatSSE  = "data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"model\":\"sol\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"hello\"}}]}\n\n" +
		"data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"model\":\"sol\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":1,\"completion_tokens\":1,\"total_tokens\":2}}\n\n" +
		"data: [DONE]\n\n"
)

// vendorReply answers as vendor does on its wire: a stream when asked for
// one, an error with status when it isn't 200.
func vendorReply(vendor provider.Protocol, status int, id string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body := rhBody(r)
		setVendorHeaders(w.Header(), id)
		if status != 200 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			w.Write([]byte(`{"type":"error","error":{"type":"invalid_request_error","message":"bad request, ` + id + `"}}`))
			return
		}
		stream := strings.Contains(body, `"stream":true`)
		switch {
		case stream:
			w.Header().Set("Content-Type", "text/event-stream")
			if vendor == provider.Chat {
				w.Write([]byte(rhChatSSE))
			} else {
				w.Write([]byte(rhAnthropicSSE))
			}
		case vendor == provider.Chat:
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(rhChatJSON))
		default:
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(rhAnthropicJSON))
		}
	}
}

func rhBody(r *http.Request) string {
	var b strings.Builder
	buf := make([]byte, 4096)
	for {
		n, err := r.Body.Read(buf)
		b.Write(buf[:n])
		if err != nil {
			return b.String()
		}
	}
}

func rhVendor(t *testing.T, p provider.Provider, vendor provider.Protocol, h http.Handler) {
	t.Helper()
	up := httptest.NewServer(h)
	t.Cleanup(up.Close)
	if vendor == provider.Chat {
		p.Chat = up.URL + "/v1"
	} else {
		p.Anthropic = up.URL
	}
	if err := provider.Save(p); err != nil {
		t.Fatal(err)
	}
}

// checkPassed fails unless h carries the vendor's request ids and the
// listed header of reply id, and nothing never passed on or unlisted.
func checkPassed(t *testing.T, h http.Header, id string) {
	t.Helper()
	for k, want := range map[string]string{
		"X-Oneapi-Request-Id": "oneapi-" + id,
		"X-Request-Id":        "xr-" + id,
		"X-Trace-Token":       "trace-" + id,
	} {
		if got := h.Get(k); got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}
	for _, k := range []string{"X-Unlisted", "Set-Cookie"} {
		if got := h.Get(k); got != "" {
			t.Errorf("%s = %q passed on", k, got)
		}
	}
}

// #4145: the vendor's request ids, and the headers the provider lists in
// any case, reach the agent, relayed or translated, streamed or whole, and
// on the vendor's error; never a cookie or one the user didn't list.
func TestReplyHeadersPassedOn(t *testing.T) {
	for _, vendor := range []provider.Protocol{provider.Anthropic, provider.Chat} {
		for _, stream := range []bool{false, true} {
			for _, status := range []int{200, 400} {
				name := string(vendor)
				if stream {
					name += "/stream"
				}
				if status != 200 {
					name += "/error"
				}
				t.Run(name, func(t *testing.T) {
					fresh(t)
					rhVendor(t, provider.Provider{ID: "fake", Name: "Fake", Key: "k", Models: []string{"sol"},
						ReplyHeaders: []string{"x-trace-token", "set-cookie"}}, vendor, vendorReply(vendor, status, "one"))
					body := `{"model":"fake/sol","max_tokens":100,"messages":[{"role":"user","content":"hi"}]` +
						map[bool]string{true: `,"stream":true}`, false: `}`}[stream]
					rec := httptest.NewRecorder()
					New().Handler().ServeHTTP(rec, httptest.NewRequest("POST", "/v1/messages", strings.NewReader(body)))
					if rec.Code != status {
						t.Fatalf("%d %s", rec.Code, rec.Body)
					}
					checkPassed(t, rec.Header(), "one")
					if got := rec.Header().Get("Access-Control-Allow-Origin"); got == "*" {
						t.Errorf("the vendor's CORS header passed on")
					}
				})
			}
		}
	}
}

// A request magpie took to a second provider after the first refused it
// carries the second's headers alone (#4145).
func TestReplyHeadersOfTheReplyGiven(t *testing.T) {
	fresh(t)
	noRests()
	t.Cleanup(noRests)
	rhVendor(t, provider.Provider{ID: "ag", Name: "AG", Key: "k", Models: []string{"sol"}, Fallback: []string{"spare/sol"},
		ReplyHeaders: []string{"X-Trace-Token"}}, provider.Anthropic, vendorReply(provider.Anthropic, 429, "first"))
	rhVendor(t, provider.Provider{ID: "spare", Name: "Spare", Key: "k", Models: []string{"sol"}},
		provider.Chat, vendorReply(provider.Chat, 200, "second"))
	rec := httptest.NewRecorder()
	body := `{"model":"ag/sol","max_tokens":100,"messages":[{"role":"user","content":"hi"}]}`
	New().Handler().ServeHTTP(rec, httptest.NewRequest("POST", "/v1/messages", strings.NewReader(body)))
	if rec.Code != 200 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	h := rec.Header()
	if h.Get("X-Request-Id") != "xr-second" || h.Get("X-Oneapi-Request-Id") != "oneapi-second" {
		t.Errorf("ids %q %q, want the second's", h.Get("X-Request-Id"), h.Get("X-Oneapi-Request-Id"))
	}
	// spare lists nothing: the first provider's listed header went with its try
	if got := h.Get("X-Trace-Token"); got != "" {
		t.Errorf("X-Trace-Token = %q, from a reply not given", got)
	}
}

func TestHeldKeepaliveOmitsUnselectedReplyHeaders(t *testing.T) {
	recorder := httptest.NewRecorder()
	held := newHoldWriter(recorder, true)
	held.alive = &keptAlive{proto: provider.Chat, streams: true}
	held.note(providerHeader, "fixture")
	held.heardUpstream(http.Header{"X-Request-Id": {"first"}, "X-Should-Retry": {"true"}})
	held.Header().Set("Content-Type", "text/event-stream")
	held.WriteHeader(http.StatusOK)
	held.keepAlive()
	response := recorder.Result()
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK || !strings.Contains(recorder.Body.String(), ": keepalive") ||
		response.Header.Get(providerHeader) != "fixture" {
		t.Fatalf("keepalive lost the gateway response: %d %v %q", response.StatusCode, response.Header, recorder.Body.String())
	}
	if response.Header.Get("X-Request-Id") != "" || response.Header.Get("X-Should-Retry") != "" {
		t.Fatalf("keepalive exposed unselected upstream headers: %v", response.Header)
	}
}

func TestGroupKeepaliveOmitsAbandonedRateLimitHeaders(t *testing.T) {
	groupKeepaliveLimit(t, keepaliveLimitReply{answered: true})
}

func TestGroupKeepaliveEndsWithOneRateLimit(t *testing.T) {
	t.Run("known wait", func(t *testing.T) {
		groupKeepaliveLimit(t, keepaliveLimitReply{retryHeader: "180", retryNotice: "retry after 180 seconds"})
	})
	t.Run("client wait cap", func(t *testing.T) {
		groupKeepaliveLimit(t, keepaliveLimitReply{retryHeader: "180", retryNotice: "retry after 25 seconds", retryCap: 25})
	})
	t.Run("streamed refusal", func(t *testing.T) {
		groupKeepaliveLimit(t, keepaliveLimitReply{streamed: true, retryHeader: "180s", retryNotice: "retry after 180 seconds"})
	})
	t.Run("no vendor time", func(t *testing.T) {
		groupKeepaliveLimit(t, keepaliveLimitReply{})
	})
	t.Run("earlier wait", func(t *testing.T) {
		groupKeepaliveLimit(t, keepaliveLimitReply{
			spent: true, firstReset: "180s", retryHeader: "900", retryNotice: "retry after 180 seconds",
		})
	})
	t.Run("no earlier wait", func(t *testing.T) {
		groupKeepaliveLimit(t, keepaliveLimitReply{spent: true, retryHeader: "900"})
	})
	t.Run("earlier overload", func(t *testing.T) {
		groupKeepaliveLimit(t, keepaliveLimitReply{spent: true, overloaded: true, firstReset: "180s", retryHeader: "900"})
	})
}

type keepaliveLimitReply struct {
	answered, streamed, spent, overloaded bool
	firstReset                            string
	retryHeader, retryNotice              string
	retryCap                              int
}

func groupKeepaliveLimit(t *testing.T, last keepaliveLimitReply) {
	t.Helper()
	fresh(t)
	noRetry, budget := 0, 8
	cfg := settings.Load()
	cfg.RequestPolicy = &requestpolicy.Config{Defaults: requestpolicy.Options{
		MaxRetries: &noRetry, MaxTotalRetries: &budget,
	}}
	cfg.RetryAfterCap = &last.retryCap
	if err := settings.Save(cfg); err != nil {
		t.Fatal(err)
	}
	quietFast(t)
	keepHeldAfter = 250 * time.Millisecond
	heard := make(chan struct{})
	var firstCalls atomic.Int32
	var fallbackCalls atomic.Int32
	var fallbackAfterFirst atomic.Bool
	first := provider.Provider{ID: "first", Name: "First", Key: "one", Models: []string{"sol"},
		ReplyHeaders: []string{"X-Should-Retry", "X-Ratelimit-Remaining", "X-Ratelimit-Reset"}}
	rhVendor(t, first, provider.Chat, http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.Method != http.MethodPost || request.URL.Path != "/v1/chat/completions" {
			http.NotFound(writer, request)
			return
		}
		firstCalls.Add(1)
		_, _ = io.Copy(io.Discard, request.Body)
		writer.Header().Set("Content-Type", "text/event-stream")
		writer.Header().Set("X-Request-Id", "unselected")
		writer.Header().Set("X-Should-Retry", "true")
		writer.Header().Set("X-Ratelimit-Remaining", "0")
		if last.firstReset != "" {
			writer.Header().Set("X-Ratelimit-Reset", last.firstReset)
		}
		_, _ = io.WriteString(writer, "data: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\"}}]}\n\n")
		writer.(http.Flusher).Flush()
		select {
		case <-heard:
			refusal := `{"error":{"type":"rate_limit_error","code":429,"message":"first key rate limited"}}`
			if last.overloaded {
				refusal = `{"error":{"type":"overloaded_error","code":503,"message":"first key overloaded"}}`
			}
			_, _ = io.WriteString(writer, "data: "+refusal+"\n\n")
		case <-request.Context().Done():
		}
	}))
	rhVendor(t, provider.Provider{ID: "second", Name: "Second", Key: "two", Models: []string{"sol"},
		ReplyHeaders: []string{"X-Ratelimit-Reset"}},
		provider.Chat, http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			if request.Method != http.MethodPost || request.URL.Path != "/v1/chat/completions" {
				http.NotFound(writer, request)
				return
			}
			fallbackCalls.Add(1)
			select {
			case <-heard:
				fallbackAfterFirst.Store(firstCalls.Load() == 1)
			default:
			}
			if last.answered {
				vendorReply(provider.Chat, http.StatusOK, "selected")(writer, request)
				return
			}
			_, _ = io.Copy(io.Discard, request.Body)
			refusal := `{"error":{"type":"rate_limit_error","code":429,"message":"last key rate limited","vendor_detail":"keep"}}`
			if last.spent {
				refusal = `{"error":{"type":"insufficient_quota","code":"insufficient_quota","message":"last key credits exhausted"}}`
			}
			if last.streamed {
				writer.Header().Set("Content-Type", "text/event-stream")
				writer.Header().Set("X-Ratelimit-Reset", last.retryHeader)
				_, _ = io.WriteString(writer, "data: "+refusal+"\n\n")
				return
			}
			if last.retryHeader != "" {
				writer.Header().Set("Retry-After", last.retryHeader)
			}
			writer.Header().Set("Content-Type", "application/json")
			writer.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(writer, refusal)
		}))
	if err := provider.SaveGroup(provider.Group{Name: "G", Members: []string{"first/sol", "second/sol"},
		Routing: provider.Ordered, Patience: provider.PatienceOff}); err != nil {
		t.Fatal(err)
	}
	server := New()
	t.Cleanup(server.idle.stop)
	front := httptest.NewServer(server.Front())
	t.Cleanup(front.Close)
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, front.URL+"/v1/chat/completions",
		strings.NewReader(`{"model":"G","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := front.Client().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body := readQuiet(response.Body, heard, "")
	if response.StatusCode != http.StatusOK || !strings.Contains(body, ": keepalive") ||
		firstCalls.Load() != 1 || fallbackCalls.Load() != 1 ||
		!fallbackAfterFirst.Load() {
		t.Fatalf("expected a clean fallback stream: %d %q (calls %d → %d)",
			response.StatusCode, body, firstCalls.Load(), fallbackCalls.Load())
	}
	if last.answered {
		if !strings.Contains(body, "hello") || strings.Count(body, "data: [DONE]") != 1 || strings.Contains(body, `"error":`) {
			t.Errorf("expected exactly one successful answer: %q", body)
		}
	} else {
		want, absent := "last key rate limited", "first key rate limited"
		if last.spent {
			want, absent = "first key rate limited", "last key credits exhausted"
			if last.overloaded {
				want = "first key overloaded"
			}
		}
		if strings.Count(body, `"error":`) != 1 || !strings.Contains(body, want) ||
			strings.Contains(body, absent) || strings.Contains(body, "hello") || strings.Contains(body, "data: [DONE]") {
			t.Errorf("expected one terminal error and no answer: %q", body)
		}
		if last.retryNotice == "" && strings.Contains(body, "retry after") ||
			last.retryNotice != "" && !strings.Contains(body, last.retryNotice) ||
			last.spent && strings.Contains(body, "retry after 900 seconds") {
			t.Errorf("expected retry notice %q in terminal SSE: %q", last.retryNotice, body)
		}
		if last.streamed && (!strings.Contains(body, `"code":429`) || !strings.Contains(body, `"vendor_detail":"keep"`)) {
			t.Errorf("terminal SSE lost the selected vendor's fields: %q", body)
		}
	}
	for _, header := range []string{"X-Request-Id", "X-Should-Retry", "X-Ratelimit-Remaining",
		"X-Ratelimit-Reset", "Retry-After", providerHeader, modelHeader} {
		if value := response.Header.Get(header); value != "" {
			t.Errorf("fallback exposed provisional %s: %q", header, value)
		}
	}
}

func TestHeldGroupKeepaliveOmitsUnselectedClaudeAllowance(t *testing.T) {
	for _, group := range []bool{false, true} {
		recorder := httptest.NewRecorder()
		held := newHoldWriter(recorder, true)
		held.alive = &keptAlive{proto: provider.Anthropic, streams: true}
		held.group = group
		const allowance = "Anthropic-Ratelimit-Unified-5h-Utilization"
		held.note(allowance, "0.98")
		held.note("X-Magpie-Cache-Marks-Dropped", "tools:1")
		held.keepAlive()
		response := recorder.Result()
		got := response.Header.Get(allowance)
		if group && got != "" || !group && got != "0.98" {
			t.Errorf("group=%t reported allowance %q", group, got)
		}
		if got := response.Header.Get("X-Magpie-Cache-Marks-Dropped"); got != "tools:1" {
			t.Errorf("group=%t lost cache mark report: %q", group, got)
		}
		response.Body.Close()
	}
}

// count_tokens passes the vendor's ids on too.
func TestReplyHeadersOnCountTokens(t *testing.T) {
	fresh(t)
	rhVendor(t, provider.Provider{ID: "fake", Name: "Fake", Key: "k", Models: []string{"sol"}, ReplyHeaders: []string{"X-Trace-Token"}},
		provider.Anthropic, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			setVendorHeaders(w.Header(), "count")
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"input_tokens":3}`))
		}))
	rec := httptest.NewRecorder()
	body := `{"model":"fake/sol","messages":[{"role":"user","content":"hi"}]}`
	New().Handler().ServeHTTP(rec, httptest.NewRequest("POST", "/v1/messages/count_tokens", strings.NewReader(body)))
	if rec.Code != 200 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	checkPassed(t, rec.Header(), "count")
}

// Embeddings pass the vendor's ids on, its answer's and its error's.
func TestReplyHeadersOnEmbeddings(t *testing.T) {
	for _, status := range []int{200, 400} {
		fresh(t)
		rhVendor(t, provider.Provider{ID: "lib", Name: "Lib", Key: "k", Models: []string{"embed-1"}, ReplyHeaders: []string{"X-Trace-Token"}},
			provider.Chat, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				setVendorHeaders(w.Header(), "embed")
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(status)
				if status != 200 {
					w.Write([]byte(`{"error":{"message":"not an embedding model"}}`))
					return
				}
				w.Write([]byte(`{"object":"list","data":[{"object":"embedding","index":0,"embedding":[0.1]}],"model":"embed-1","usage":{"prompt_tokens":1,"total_tokens":1}}`))
			}))
		rec := httptest.NewRecorder()
		New().Handler().ServeHTTP(rec, httptest.NewRequest("POST", "/v1/embeddings", strings.NewReader(`{"model":"lib/embed-1","input":"hi"}`)))
		if rec.Code != status {
			t.Fatalf("%d %s", rec.Code, rec.Body)
		}
		checkPassed(t, rec.Header(), "embed")
	}
}
