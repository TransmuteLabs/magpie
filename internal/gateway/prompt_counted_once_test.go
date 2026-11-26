package gateway

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/yetone/magpie/internal/provider"
)

// openAIStreamUsage is the usage chunk OpenAI's Chat API ends a stream
// with when asked for it (stream_options.include_usage): prompt_tokens
// takes in the 1920 read from the cache.
const openAIStreamUsage = `{"prompt_tokens":2006,"completion_tokens":300,"total_tokens":2306,"prompt_tokens_details":{"cached_tokens":1920,"audio_tokens":0},"completion_tokens_details":{"reasoning_tokens":0,"audio_tokens":0,"accepted_prediction_tokens":0,"rejected_prediction_tokens":0}}`

// promptStreams are Chat streams of one reply to a 2006-token prompt, 1920
// of it read from the cache: OpenAI's, and streams that count the prompt
// on more than one chunk, the cache named on some of them only.
var promptStreams = []struct {
	name   string
	chunks []string
}{
	{"openai", []string{
		`{"id":"c1","object":"chat.completion.chunk","model":"m1","choices":[{"index":0,"delta":{"role":"assistant","content":"hi"}}],"usage":null}`,
		`{"id":"c1","object":"chat.completion.chunk","model":"m1","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":null}`,
		`{"id":"c1","object":"chat.completion.chunk","model":"m1","choices":[],"usage":` + openAIStreamUsage + `}`,
	}},
	{"cache on the first count only", []string{
		`{"id":"c1","object":"chat.completion.chunk","model":"m1","choices":[{"index":0,"delta":{"role":"assistant","content":"hi"}}],"usage":{"prompt_tokens":2006,"completion_tokens":0,"total_tokens":2006,"prompt_tokens_details":{"cached_tokens":1920}}}`,
		`{"id":"c1","object":"chat.completion.chunk","model":"m1","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":2006,"completion_tokens":300,"total_tokens":2306}}`,
	}},
	{"prompt first, cache last", []string{
		`{"id":"c1","object":"chat.completion.chunk","model":"m1","choices":[{"index":0,"delta":{"role":"assistant","content":"hi"}}],"usage":{"prompt_tokens":2006,"completion_tokens":0,"total_tokens":2006}}`,
		`{"id":"c1","object":"chat.completion.chunk","model":"m1","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":0,"completion_tokens":300,"total_tokens":300,"prompt_tokens_details":{"cached_tokens":1920}}}`,
	}},
}

// chatStreamer answers every request with chunks, as a stream.
func chatStreamer(t *testing.T, chunks []string) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		for _, c := range chunks {
			io.WriteString(w, "data: "+c+"\n\n")
		}
		io.WriteString(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(srv.Close)
	return srv
}

// A Responses client asking a Chat provider is told input_tokens as the
// whole prompt, the cache among it, never the prompt and the cache again
// (cyberestro on X: Codex's input_tokens was the prompt and its cache
// together, its cache hit rate under half, and it compacted early). The
// ledger records the prompt the same way: 86 in, 1920 read from cache.
func TestResponsesInputTokensCountTheCacheOnce(t *testing.T) {
	for _, s := range promptStreams {
		for _, stream := range []string{"true", "false"} {
			t.Run(s.name+" stream="+stream, func(t *testing.T) {
				fresh(t)
				up := chatStreamer(t, s.chunks)
				if err := provider.Save(provider.Provider{ID: "fake", Name: "Fake", Key: "k", Models: []string{"m1"}, Chat: up.URL + "/v1"}); err != nil {
					t.Fatal(err)
				}
				code, reply := post(t, "/v1/responses", `{"model":"fake/m1","input":"hi","stream":`+stream+`}`)
				if code != 200 {
					t.Fatalf("%d %s", code, reply)
				}
				var u struct {
					Input   int `json:"input_tokens"`
					Total   int `json:"total_tokens"`
					Details struct {
						Cached int `json:"cached_tokens"`
					} `json:"input_tokens_details"`
				}
				found := false
				if stream == "true" {
					for _, ev := range events(reply) {
						if ev["type"] == "response.completed" {
							b, _ := json.Marshal(ev["response"].(map[string]any)["usage"])
							found = json.Unmarshal(b, &u) == nil
						}
					}
				} else {
					var whole struct {
						Usage json.RawMessage `json:"usage"`
					}
					found = json.Unmarshal([]byte(reply), &whole) == nil && json.Unmarshal(whole.Usage, &u) == nil
				}
				if !found {
					t.Fatalf("no usage in %s", reply)
				}
				if u.Input != 2006 || u.Details.Cached != 1920 || u.Total != 2306 {
					t.Errorf("input_tokens %d, cached_tokens %d, total_tokens %d; want 2006, 1920, 2306", u.Input, u.Details.Cached, u.Total)
				}
				if r := lastUsage(t); r.Input != 86 || r.CacheRead != 1920 || r.Output != 300 {
					t.Errorf("recorded in %d, cache read %d, out %d; want 86, 1920, 300", r.Input, r.CacheRead, r.Output)
				}
			})
		}
	}
}

// The siblings: a Messages client of the same streams is told 86 input
// beside the 1920 read from cache, and a Chat client's stream passed
// through as it came is recorded the same.
func TestChatStreamPromptCountedOnceEverywhere(t *testing.T) {
	for _, s := range promptStreams {
		t.Run(s.name, func(t *testing.T) {
			fresh(t)
			up := chatStreamer(t, s.chunks)
			if err := provider.Save(provider.Provider{ID: "fake", Name: "Fake", Key: "k", Models: []string{"m1"}, Chat: up.URL + "/v1"}); err != nil {
				t.Fatal(err)
			}
			code, reply := post(t, "/v1/messages", `{"model":"fake/m1","max_tokens":100,"stream":true,"messages":[{"role":"user","content":"hi"}]}`)
			if code != 200 {
				t.Fatalf("%d %s", code, reply)
			}
			if u := messagesUsage(t, reply); u["input_tokens"] != 86 || u["cache_read_input_tokens"] != 1920 {
				t.Errorf("messages usage %v; want 86 input, 1920 read from cache", u)
			}
			code, reply = post(t, "/v1/chat/completions", `{"model":"fake/m1","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
			if code != 200 {
				t.Fatalf("%d %s", code, reply)
			}
			if r := lastUsage(t); r.Input != 86 || r.CacheRead != 1920 {
				t.Errorf("chat passthrough recorded in %d, cache read %d; want 86, 1920", r.Input, r.CacheRead)
			}
		})
	}
}

// Gemini's usageMetadata comes on every chunk; one naming the cache before
// one that doesn't still tells the prompt once.
func TestGeminiStreamPromptCountedOnce(t *testing.T) {
	out := toAnthropic(t, (&codeAssistDecoder{}).decode,
		`{"candidates":[{"content":{"role":"model","parts":[{"text":"Read"}]}}],"usageMetadata":{"promptTokenCount":100,"candidatesTokenCount":1,"cachedContentTokenCount":40}}`,
		`{"candidates":[{"content":{"role":"model","parts":[{"text":"ing."}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":100,"candidatesTokenCount":10}}`,
	)
	if u := usageOfType(t, out, "message_delta"); u["input_tokens"] != float64(60) || u["cache_read_input_tokens"] != float64(40) {
		t.Errorf("message_delta usage %v; want 60 input, 40 read from cache", u)
	}
	s := newSniffer(provider.Gemini, "text/event-stream")
	s.write([]byte("data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"Read\"}]}}],\"usageMetadata\":{\"promptTokenCount\":100,\"candidatesTokenCount\":1,\"cachedContentTokenCount\":40}}\n\n" +
		"data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"ing.\"}]},\"finishReason\":\"STOP\"}],\"usageMetadata\":{\"promptTokenCount\":100,\"candidatesTokenCount\":10}}\n\n"))
	if u := s.usage(); u.Input != 60 || u.CacheRead != 40 || u.Output != 10 {
		t.Errorf("sniffed in %d, cache read %d, out %d; want 60, 40, 10", u.Input, u.CacheRead, u.Output)
	}
}

func TestChatStreamLateCacheCounts(t *testing.T) {
	for _, tc := range []struct {
		name, late, tail string
	}{
		{
			name: "fully cached",
			tail: `{"prompt_tokens":100,"completion_tokens":5,"prompt_tokens_details":{"cached_tokens":100}}`,
		},
		{
			name: "standalone cache",
			late: `{"choices":[],"usage":{"prompt_tokens_details":{"cached_tokens":100}}}`,
			tail: `{"completion_tokens":5}`,
		},
		{
			name: "standalone alternate cache",
			late: `{"choices":[],"usage":{"prompt_cache_hit_tokens":100}}`,
			tail: `{"completion_tokens":5}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			chunks := []string{`{"id":"c1","model":"m1","choices":[{"index":0,"delta":{"content":"hi"}}],"usage":{"prompt_tokens":100}}`}
			if tc.late != "" {
				chunks = append(chunks, tc.late)
			}
			chunks = append(chunks, `{"id":"c1","model":"m1","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":`+tc.tail+`}`)
			fresh(t)
			up := chatStreamer(t, chunks)
			if err := provider.Save(provider.Provider{ID: "fake", Name: "Fake", Key: "k", Models: []string{"m1"}, Chat: up.URL + "/v1"}); err != nil {
				t.Fatal(err)
			}
			code, reply := post(t, "/v1/responses", `{"model":"fake/m1","input":"hi","stream":true}`)
			if code != 200 {
				t.Fatalf("translated status %d: %s", code, reply)
			}
			var terminal map[string]any
			for _, ev := range events(reply) {
				if ev["type"] == "response.completed" {
					resp, _ := ev["response"].(map[string]any)
					terminal, _ = resp["usage"].(map[string]any)
				}
			}
			details, _ := terminal["input_tokens_details"].(map[string]any)
			if terminal["input_tokens"] != float64(100) || details["cached_tokens"] != float64(100) ||
				terminal["output_tokens"] != float64(5) || terminal["total_tokens"] != float64(105) {
				t.Errorf("translated terminal usage %v; want prompt 100, cache read 100, output 5, total 105", terminal)
			}
			checkLedger := func(path string) {
				t.Helper()
				if r := lastUsage(t); r.Input != 0 || r.CacheRead != 100 || r.Output != 5 {
					t.Errorf("%s recorded in %d, cache read %d, out %d; want 0, 100, 5", path, r.Input, r.CacheRead, r.Output)
				}
			}
			checkLedger("translated")

			code, reply = post(t, "/v1/chat/completions", `{"model":"fake/m1","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
			if code != 200 {
				t.Fatalf("passthrough status %d: %s", code, reply)
			}
			if !strings.Contains(reply, "data: [DONE]") {
				t.Errorf("passthrough did not finish: %s", reply)
			}
			if tc.name == "standalone cache" && !strings.Contains(reply, "data: "+tc.late+"\n") {
				t.Errorf("passthrough changed the OpenAI cache-only chunk: %s", reply)
			}
			checkLedger("passthrough")
		})
	}
}

func TestGeminiStreamLateFullCacheCount(t *testing.T) {
	const first = `{"candidates":[{"content":{"role":"model","parts":[{"text":"Hi"}]}}],"usageMetadata":{"promptTokenCount":100}}`
	const last = `{"candidates":[{"finishReason":"STOP"}],"usageMetadata":{"cachedContentTokenCount":100,"candidatesTokenCount":5}}`
	for _, tc := range []struct {
		name, prefix, suffix string
	}{
		{name: "Gemini"},
		{name: "Code Assist", prefix: `{"response":`, suffix: "}"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := toAnthropic(t, (&codeAssistDecoder{}).decode, tc.prefix+first+tc.suffix, tc.prefix+last+tc.suffix)
			u := usageOfType(t, out, "message_delta")
			if u["input_tokens"] != float64(0) || u["cache_read_input_tokens"] != float64(100) || u["output_tokens"] != float64(5) {
				t.Errorf("translated usage %v; want 0 input, 100 cache read, 5 output", u)
			}
		})
	}
	s := newSniffer(provider.Gemini, "text/event-stream")
	s.write([]byte("data: " + first + "\n\ndata: " + last + "\n\n"))
	if u := s.usage(); u.Input != 0 || u.CacheRead != 100 || u.Output != 5 {
		t.Errorf("sniffed in %d, cache read %d, out %d; want 0, 100, 5", u.Input, u.CacheRead, u.Output)
	}
}
