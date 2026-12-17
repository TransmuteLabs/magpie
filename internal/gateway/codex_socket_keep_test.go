package gateway

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
	"weak"

	"github.com/coder/websocket"
	"github.com/tidwall/gjson"

	"github.com/yetone/magpie/internal/provider"
	"github.com/yetone/magpie/internal/requestpolicy"
	"github.com/yetone/magpie/internal/usage"
)

// keptReply answers a turn as the backend does: one assistant message,
// then response.completed with an id of the turn's count.
func keptReply(f *fakeSocketBackend) func(socketTurn) []string {
	return func(turn socketTurn) []string {
		f.mu.Lock()
		n := len(f.sockets)
		f.mu.Unlock()
		// The real backend names the turn's previous_response_id back in
		// response.created; a relay that ignores it names none.
		created := fmt.Sprintf(`{"type":"response.created","response":{"id":"resp-%d"}}`, n)
		if prev := gjson.GetBytes(turn.msg, "previous_response_id").String(); prev != "" {
			created = fmt.Sprintf(`{"type":"response.created","response":{"id":"resp-%d","previous_response_id":%q}}`, n, prev)
		}
		return []string{
			created,
			`{"type":"response.output_item.added","output_index":0,"item":{"id":"msg_a","type":"message","status":"in_progress","role":"assistant","content":[]}}`,
			`{"type":"response.output_text.delta","delta":"pong"}`,
			`{"type":"response.output_item.done","output_index":0,"item":{"id":"msg_a","type":"message","status":"completed","role":"assistant","content":[{"type":"output_text","annotations":[],"logprobs":[],"text":"pong"}]}}`,
			fmt.Sprintf(`{"type":"response.completed","response":{"id":"resp-%d","usage":{"input_tokens":7,"output_tokens":1}}}`, n),
		}
	}
}

const (
	userPing  = `{"type":"message","role":"user","content":[{"type":"input_text","text":"ping"}]}`
	asstPong  = `{"type":"message","role":"assistant","content":[{"type":"output_text","text":"pong"}]}`
	userAgain = `{"type":"message","role":"user","content":[{"type":"input_text","text":"again"}]}`
)

func keptTurn(conv, model string, items ...string) string {
	return `{"model":"` + model + `","stream":true,"store":false,"prompt_cache_key":"` + conv +
		`","instructions":"be brief","input":[` + strings.Join(items, ",") + `]}`
}

func keptPost(t *testing.T, acct, body string) {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", CodexPath+"/responses", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer chatgpt-token-"+acct)
	req.Header.Set("chatgpt-account-id", acct)
	New().Handler().ServeHTTP(rec, req)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "pong") ||
		!strings.Contains(rec.Body.String(), "event: response.completed\n") {
		t.Errorf("%d, a reply without its end: %s", rec.Code, rec.Body.String())
	}
}

func (f *fakeSocketBackend) opened() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.handshakes
}

func (f *fakeSocketBackend) turn(i int) socketTurn {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.sockets[i]
}

func TestCodexKeptShapeBoundsNonInputFields(t *testing.T) {
	body := []byte(strings.Replace(keptTurn("conv", "gpt-5.5", userPing),
		"be brief", strings.Repeat("x", 1<<20), 1))
	shapes := make([]*codexKept, 16)
	if _, ok := codexShape(body, ""); !ok {
		t.Fatal("cannot warm the turn shape")
	}
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for index := range shapes {
		shape, ok := codexShape(body, "")
		if !ok {
			t.Fatal("cannot prepare the kept turn shape")
		}
		shapes[index] = &codexKept{fields: shape.fields, input: shape.sums, rawInput: shape.rawSums}
	}
	runtime.GC()
	runtime.ReadMemStats(&after)
	runtime.KeepAlive(body)
	runtime.KeepAlive(shapes)

	retained := int64(after.HeapAlloc) - int64(before.HeapAlloc)
	t.Logf("%d kept turn shapes retain %d additional bytes after GC", len(shapes), retained)
	if retained > 4<<20 {
		t.Fatalf("kept turn shapes retain %d bytes for 16 identical 1 MiB instructions", retained)
	}
}

func BenchmarkCodexKeptShapeNonInputFields(bench *testing.B) {
	for _, size := range []int{256, 1 << 20} {
		bench.Run(fmt.Sprintf("instructions-%d", size), func(bench *testing.B) {
			body := []byte(strings.Replace(keptTurn("conv", "gpt-5.5", userPing),
				"be brief", strings.Repeat("x", size), 1))
			bench.ReportAllocs()
			bench.SetBytes(int64(len(body)))
			for bench.Loop() {
				if _, ok := codexShape(body, ""); !ok {
					bench.Fatal("cannot prepare the turn shape")
				}
			}
		})
	}
}

func TestCodexKeptSocketLeavesRoomForLongTurn(t *testing.T) {
	socketOn(t)
	backend := &fakeSocketBackend{keep: true}
	backend.frames = keptReply(backend)
	chatgpt(t, backend.ServeHTTP)
	keptPost(t, "acct-1", keptTurn("conv", "gpt-5.5", userPing))
	codexKeepMu.Lock()
	count := len(codexKeepPool)
	for _, kept := range codexKeepPool {
		kept.opened = time.Now().Add(-54*time.Minute - 50*time.Second)
	}
	codexKeepMu.Unlock()
	if count != 1 {
		t.Fatalf("expected one pooled socket, got %d", count)
	}
	keptPost(t, "acct-1", keptTurn("conv", "gpt-5.5", userPing, asstPong, userAgain))
	if posts, turns := backend.counts(); posts != 0 || turns != 2 || backend.opened() != 2 {
		t.Fatalf("got %d HTTP posts and %d turns on %d sockets", posts, turns, backend.opened())
	}
	if gjson.GetBytes(backend.turn(1).msg, "input.#").Int() != 3 {
		t.Fatal("the new connection did not receive the full history")
	}
}

func TestCodexKeptSocketComparesPreparedFields(t *testing.T) {
	socketOn(t)
	backend := &fakeSocketBackend{keep: true}
	backend.frames = keptReply(backend)
	chatgpt(t, backend.ServeHTTP)

	turn := func(fields string, history ...string) string {
		return strings.TrimSuffix(keptTurn("conv", "gpt-5.5", history...), "}") + `,"metadata":` + fields + "}"
	}
	first := turn(`{"kind":"stable","amount":1}`, userPing)
	second := turn(`{ "kind" : "stable", "amount" : 1 }`, userPing, asstPong, userAgain)
	third := turn(`{"kind":"stable","amount":2}`, userPing, asstPong, userAgain, asstPong, userAgain)
	for _, body := range []string{first, second, third} {
		keptPost(t, "acct-1", body)
	}
	if posts, turns := backend.counts(); posts != 0 || turns != 3 || backend.opened() != 1 {
		t.Fatalf("got %d HTTP posts and %d turns on %d sockets", posts, turns, backend.opened())
	}
	unchanged := gjson.ParseBytes(backend.turn(1).msg)
	if unchanged.Get("previous_response_id").String() != "resp-1" || unchanged.Get("input.#").Int() != 1 ||
		unchanged.Get("metadata.amount").Int() != 1 {
		t.Fatal("a whitespace-only field edit lost the delta or changed the field")
	}
	changed := gjson.ParseBytes(backend.turn(2).msg)
	if changed.Get("previous_response_id").Exists() || changed.Get("input.#").Int() != 5 ||
		changed.Get("metadata.amount").Int() != 2 {
		t.Fatal("a field value edit reused the delta or lost current data")
	}
}

func TestCodexKeptSocketOverBudgetFieldsGoWhole(t *testing.T) {
	for _, test := range []struct {
		name string
		add  func(string) string
	}{
		{
			name: "large value",
			add: func(body string) string {
				return strings.Replace(body, "be brief", strings.Repeat("x", 1<<20), 1)
			},
		},
		{
			name: "many names",
			add: func(body string) string {
				var fields strings.Builder
				for index := range codexKeepFieldCount {
					fmt.Fprintf(&fields, `,"extra_%d":true`, index)
				}
				return strings.TrimSuffix(body, "}") + fields.String() + "}"
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			socketOn(t)
			backend := &fakeSocketBackend{keep: true}
			backend.frames = keptReply(backend)
			chatgpt(t, backend.ServeHTTP)

			history := []string{userPing}
			for turn := range 4 {
				body := keptTurn("conv", "gpt-5.5", history...)
				if turn < 2 {
					body = test.add(body)
				}
				keptPost(t, "acct-1", body)
				if posts, turns := backend.counts(); posts != 0 || turns != turn+1 || backend.opened() != 1 {
					t.Fatalf("turn %d got %d HTTP posts and %d turns on %d sockets", turn, posts, turns, backend.opened())
				}
				request := backend.turn(turn).msg
				if turn < 3 {
					if string(request) != `{"type":"response.create",`+body[1:] {
						t.Fatalf("whole turn %d did not preserve the request (%d bytes sent)", turn, len(request))
					}
				} else if result := gjson.ParseBytes(request); result.Get("previous_response_id").String() != "resp-3" ||
					result.Get("input.#").Int() != 1 {
					t.Fatal("returning within the budget did not restore deltas")
				}
				history = append(history, asstPong, userAgain)
			}
		})
	}
}

func TestCodexKeptShapeRejectsLargeTurnWithNonObjectItem(t *testing.T) {
	body := []byte(strings.Replace(keptTurn("conv", "gpt-5.5", "null"),
		"be brief", strings.Repeat("x", 1<<20), 1))
	if _, ok := codexShape(body, ""); ok {
		t.Fatal("a non-object input item made the turn eligible for the kept socket")
	}
}

// rem_thank on X: Codex sends a turn on its kept socket as only its new
// input after previous_response_id, while magpie sent the whole
// conversation on a new socket every turn, and a long one was closed 1009
// as too big. A conversation's next turn now goes on its kept socket as a
// delta, and one that doesn't carry on from the last goes whole.
func TestCodexKeptSocketSendsTheDelta(t *testing.T) {
	socketOn(t)
	f := &fakeSocketBackend{keep: true}
	f.frames = keptReply(f)
	chatgpt(t, f.ServeHTTP)

	keptPost(t, "acct-1", keptTurn("conv-1", "gpt-5.5", userPing))
	samePing := `{"id":"msg_u","status":"completed","type":"message","role":"user","name":null,"content":[` +
		`{"type":"input_text","text":"ping","annotations":[],"logprobs":[]}]}`
	keptPost(t, "acct-1", keptTurn("conv-1", "gpt-5.5", samePing, asstPong, userAgain))

	if posts, sockets := f.counts(); posts != 0 || sockets != 2 || f.opened() != 1 {
		t.Fatalf("%d posts, %d turns on %d sockets; want both turns on one socket", posts, sockets, f.opened())
	}
	first, second := gjson.ParseBytes(f.turn(0).msg), gjson.ParseBytes(f.turn(1).msg)
	if first.Get("previous_response_id").Exists() || len(first.Get("input").Array()) != 1 {
		t.Errorf("first turn: %s", f.turn(0).msg)
	}
	if got := second.Get("previous_response_id").String(); got != "resp-1" {
		t.Errorf("previous_response_id %q, want resp-1: %s", got, f.turn(1).msg)
	}
	in := second.Get("input").Array()
	if len(in) != 1 || in[0].Get("content.0.text").String() != "again" {
		t.Errorf("delta input %s, want only the new user message", second.Get("input").Raw)
	}
	if !strings.HasPrefix(string(f.turn(1).msg), `{"type":"response.create",`) ||
		second.Get("model").String() != "gpt-5.5" || second.Get("instructions").String() != "be brief" {
		t.Errorf("delta lost the turn's fields: %s", f.turn(1).msg)
	}

	// an edited history goes whole, on the same socket
	edited := strings.Replace(samePing, "ping", "PING", 1)
	history := []string{edited, asstPong, userAgain, asstPong, userAgain}
	keptPost(t, "acct-1", keptTurn("conv-1", "gpt-5.5", history...))
	third := gjson.ParseBytes(f.turn(2).msg)
	if third.Get("previous_response_id").Exists() || third.Get("input.#").Int() != 5 ||
		third.Get("input.0.content.0.text").String() != "PING" {
		t.Errorf("edited history went as a delta: %s", f.turn(2).msg)
	}
	history = append(history, asstPong, userAgain)
	keptPost(t, "acct-1", keptTurn("conv-1", "gpt-5.5", history...))
	fourth := gjson.ParseBytes(f.turn(3).msg)
	if fourth.Get("previous_response_id").String() != "resp-3" || fourth.Get("input.#").Int() != 1 ||
		fourth.Get("input.0.content.0.text").String() != "again" {
		t.Errorf("the edited history was not carried forward: %s", f.turn(3).msg)
	}

	// another model goes whole too
	history = append(history, asstPong, userAgain)
	keptPost(t, "acct-1", keptTurn("conv-1", "gpt-5.4", history...))
	fifth := gjson.ParseBytes(f.turn(4).msg)
	if fifth.Get("previous_response_id").Exists() || fifth.Get("input.#").Int() != int64(len(history)) {
		t.Errorf("another model went as a delta: %s", f.turn(4).msg)
	}
	if f.turn(4).socket != 1 {
		t.Errorf("turn on socket %d, want the kept one", f.turn(4).socket)
	}
}

func TestCodexKeptSocketClaimsOnlyTurnLocalLimits(t *testing.T) {
	f := &fakeSocketBackend{keep: true}
	reply := keptReply(f)
	f.frames = func(turn socketTurn) []string {
		frames := reply(turn)
		if _, n := f.counts(); n == 3 {
			return append([]string{`{"type":"codex.rate_limits","rate_limits":{"primary":{"used_percent":84,"window_minutes":300}}}`}, frames...)
		}
		return frames
	}
	chatgpt(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
			w.Header().Set("X-Codex-Primary-Used-Percent", "76")
			w.Header().Set("X-Codex-Primary-Window-Minutes", "300")
		}
		f.ServeHTTP(w, r)
	})
	codexSignedIn(t)
	socketOn(t)
	capUsage(t, nil)
	srv := New()
	post := func(items ...string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(keptTurn("quota-claim", "codex/gpt-5.5", items...)))
		req.Header.Set("Authorization", "Bearer magpie")
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != 200 || !strings.Contains(rec.Body.String(), "response.completed") {
			t.Fatalf("routed turn: %d %s", rec.Code, rec.Body.String())
		}
	}
	who := sealedBy("me@example.com").who()
	post(userPing)
	post(userPing, asstPong, userAgain)
	if posts, turns := f.counts(); posts != 0 || turns != 2 || f.opened() != 1 {
		t.Fatalf("want two turns on one upstream socket, got %d HTTP posts, %d socket turns, %d sockets", posts, turns, f.opened())
	}
	if _, _, back := srv.lanes.out(who); back != 2 {
		t.Fatalf("want two completed routed turns, got %d", back)
	}
	if got := srv.lanes.inReading(who); got != 0 {
		t.Errorf("reused handshake limits covered %d turns, want 0", got)
	}
	post(userPing, asstPong, userAgain, asstPong, userPing)
	if posts, turns := f.counts(); posts != 0 || turns != 3 || f.opened() != 1 {
		t.Fatalf("want three turns on one upstream socket, got %d HTTP posts, %d socket turns, %d sockets", posts, turns, f.opened())
	}
	if got := srv.lanes.inReading(who); got != 2 {
		t.Fatalf("current turn's rate-limit frame covered %d turns, want 2", got)
	}
}

func TestCodexKeptSocketSendsAmbiguousInputWhole(t *testing.T) {
	history := strings.Join([]string{userPing, asstPong, userAgain}, ",")
	for _, test := range []struct {
		name  string
		first string
		last  string
	}{
		{name: "duplicate", first: userPing, last: `"input"`},
		{name: "same value", first: history, last: `"input"`},
		{name: "escaped duplicate", first: userPing, last: `"\u0069nput"`},
	} {
		t.Run(test.name, func(t *testing.T) {
			socketOn(t)
			backend := &fakeSocketBackend{keep: true}
			backend.frames = keptReply(backend)
			chatgpt(t, backend.ServeHTTP)

			keptPost(t, "acct-1", keptTurn("conv-1", "gpt-5.5", userPing))
			continueTurn := keptTurn("conv-1", "gpt-5.5", userPing, asstPong, userAgain)
			ambiguous := strings.Replace(continueTurn, `"input":`, `"input":[`+test.first+`],`+test.last+`:`, 1)
			keptPost(t, "acct-1", ambiguous)
			if posts, turns := backend.counts(); posts != 0 || turns != 2 || backend.opened() != 1 {
				t.Fatalf("%d posts, %d turns on %d sockets, want two turns on the kept socket", posts, turns, backend.opened())
			}
			if got, want := string(backend.turn(1).msg), `{"type":"response.create",`+ambiguous[1:]; got != want {
				t.Errorf("ambiguous turn was changed: %s", got)
			}

			keptPost(t, "acct-1", keptTurn("conv-1", "gpt-5.5", userPing, asstPong, userAgain, asstPong, userAgain))
			keptPost(t, "acct-1", keptTurn("conv-1", "gpt-5.5", userPing, asstPong, userAgain, asstPong, userAgain, asstPong, userAgain))
			if posts, turns := backend.counts(); posts != 0 || turns != 4 || backend.opened() != 1 {
				t.Fatalf("%d posts, %d turns on %d sockets, want four turns on the kept socket", posts, turns, backend.opened())
			}
			third, fourth := gjson.ParseBytes(backend.turn(2).msg), gjson.ParseBytes(backend.turn(3).msg)
			if third.Get("previous_response_id").Exists() || third.Get("input.#").Int() != 5 {
				t.Errorf("turn after ambiguous input did not go whole: %s", third.Raw)
			}
			if fourth.Get("previous_response_id").String() != "resp-3" || fourth.Get("input.#").Int() != 1 {
				t.Errorf("the whole turn did not restore incremental requests: %s", fourth.Raw)
			}
		})
	}
}

func TestCodexKeptInputSkipsRepeatedNormalization(t *testing.T) {
	socketOn(t)
	backend := &fakeSocketBackend{keep: true}
	backend.frames = keptReply(backend)
	chatgpt(t, backend.ServeHTTP)

	history := codexSocketHistory(128)
	body := keptTurn("allocations", "gpt-5.5", history...)
	keptPost(t, "acct-1", body)
	codexKeepMu.Lock()
	var key string
	if len(codexKeepPool) == 1 {
		for key = range codexKeepPool {
		}
	}
	codexKeepMu.Unlock()
	if key == "" {
		t.Fatal("first turn did not keep a socket")
	}
	measure := func(input []byte, items int) float64 {
		var shape *codexTurnShape
		allocs := testing.AllocsPerRun(5, func() {
			shape, _ = codexShape(input, key)
		})
		if shape == nil || len(shape.sums) != items {
			t.Fatalf("could not read %d items from the kept history", items)
		}
		return allocs
	}
	const short = 16
	smallAllocs := measure([]byte(keptTurn("allocations", "gpt-5.5", history[:short]...)), short)
	largeAllocs := measure([]byte(body), len(history))
	t.Logf("shaping %d and %d unchanged items allocated %.0f and %.0f times", short, len(history), smallAllocs, largeAllocs)
	if largeAllocs-smallAllocs > float64((len(history)-short)/2) {
		t.Fatalf("allocation growth follows item count: %.0f for %d items, %.0f for %d", smallAllocs, short, largeAllocs, len(history))
	}
}

func TestCodexShapeKeepsWireValues(t *testing.T) {
	first := []byte(`{"\u0069nput":[ { "text": "ping" } ],"model":"wrong","\u006dodel":"m","tools": [ { "a": 1e0, "a": 1.0 } ]}`)
	prior, ok := codexShape(first, "")
	if !ok || len(prior.input) != 1 || string(prior.input[0]) != `{ "text": "ping" }` {
		t.Fatal("shape did not take the escaped input with its original bytes")
	}
	kept := &codexKept{fields: prior.fields, input: prior.sums, replyID: "reply"}
	clear(first)

	second := []byte(`{"input" : [ {"text":"ping"}, { "text" : "\u0061 /\u0026" } ],"model":"m","tools":[{"a":1e0,"a":1.0}],"client_metadata":{"turn":"second"},"stream_options":{"include_usage":true}}`)
	next, ok := codexShape(second, "")
	if !ok {
		t.Fatal("next turn was not shaped")
	}
	delta, why := kept.delta(second, next, false, false)
	const want = `{"previous_response_id":"reply","input" : [{ "text" : "\u0061 /\u0026" }],"model":"m","tools":[{"a":1e0,"a":1.0}],"client_metadata":{"turn":"second"},"stream_options":{"include_usage":true}}`
	if why != "" || string(delta) != want {
		t.Fatalf("delta = %s, want %s", delta, want)
	}
}

func TestCodexShapeInputEligibility(t *testing.T) {
	for _, tc := range []struct {
		body string
		ok   bool
	}{
		{`{"input":null}`, true},
		{`{"input":[]}`, true},
		{`{"input":{}}`, false},
		{`{"input":[null]}`, false},
		{`{"input":[],"\u0070revious_response_id":null}`, false},
		{`{"other":[]}`, false},
		{`{"input":[],"ignored":[}`, false},
		{`{"input":[]} {}`, false},
	} {
		if _, ok := codexShape([]byte(tc.body), ""); ok != tc.ok {
			t.Errorf("shape(%s) accepted = %t, want %t", tc.body, ok, tc.ok)
		}
	}
}

func TestCodexKeptInputSumsAreBounded(t *testing.T) {
	history := strings.Repeat(`{},`, codexKeepRawInputMax) + `{}`
	shape, ok := codexShape([]byte(`{"input":[`+history+`]}`), "")
	if !ok || len(shape.sums) != codexKeepRawInputMax+1 || len(shape.rawSums) != codexKeepRawInputMax {
		t.Fatal("the memo limit affected the full history's sums")
	}
}

func codexSocketHistory(count int) []string {
	history := make([]string, count)
	text := strings.Repeat("Read this file. ", 128)
	for i := range history {
		history[i] = strings.Replace(userPing, "ping", fmt.Sprintf("%d %s", i, text), 1)
	}
	return history
}

func BenchmarkCodexKeptSocketHistory(b *testing.B) {
	wasOff := codexSocketOff.Swap(false)
	b.Cleanup(func() {
		codexKeepDrain()
		codexSocketOff.Store(wasOff)
	})
	backend := &fakeSocketBackend{keep: true}
	backend.frames = keptReply(backend)
	up := httptest.NewServer(withoutAnonymousFixtureProbe(backend))
	b.Cleanup(up.Close)
	base := provider.CodexBase
	provider.CodexBase = up.URL + "/backend-api/codex"
	b.Cleanup(func() { provider.CodexBase = base })
	server := New()
	front := httptest.NewServer(server.Front())
	b.Cleanup(front.Close)
	b.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		server.sockets.drain(ctx)
	})
	const (
		historyItems  = 128
		continuations = 24
	)
	history := codexSocketHistory(historyItems)
	full := func() []byte {
		return codexCreate([]byte(keptTurn("history", "gpt-5.5", history...)))
	}
	turns := [][]byte{full()}
	for i := range continuations {
		body := keptTurn("history", "gpt-5.5", userAgain)
		turns = append(turns, codexCreate(withField([]byte(body), "previous_response_id", []byte(fmt.Sprintf(`"resp-%d"`, i+1)))))
		history = append(history, asstPong, userAgain)
	}
	history[0] = strings.Replace(history[0], "Read", "read", 1)
	turns = append(turns, full())
	u := "ws" + strings.TrimPrefix(front.URL, "http") + CodexPath + "/responses"
	h := http.Header{"Authorization": {"Bearer chatgpt-token"}, "Chatgpt-Account-Id": {"acct-1"}}
	b.ReportAllocs()
	for b.Loop() {
		ctx, cancel := context.WithTimeout(b.Context(), 15*time.Second)
		c, _, err := websocket.Dial(ctx, u, &websocket.DialOptions{HTTPHeader: h})
		if err != nil {
			cancel()
			b.Fatal(err)
		}
		for _, frame := range turns {
			if err := c.Write(ctx, websocket.MessageText, frame); err != nil {
				_ = c.CloseNow()
				cancel()
				b.Fatal(err)
			}
			for {
				_, event, err := c.Read(ctx)
				if err != nil {
					_ = c.CloseNow()
					cancel()
					b.Fatal(err)
				}
				kind := gjson.GetBytes(event, "type").String()
				if kind == "response.completed" {
					break
				}
				if kind == "error" || kind == "response.failed" || kind == "response.incomplete" {
					_ = c.CloseNow()
					cancel()
					b.Fatalf("turn ended as %s", event)
				}
			}
		}
		_ = c.CloseNow()
		cancel()
		b.StopTimer()
		if posts, calls := backend.counts(); posts != 0 || calls != len(turns) {
			b.Fatalf("HTTP %d, WS turns %d, want %d WS turns", posts, calls, len(turns))
		}
		for i := range len(turns) {
			turn := backend.turn(i)
			message := gjson.ParseBytes(turn.msg)
			wantInput, wantPrev := 1, fmt.Sprintf("resp-%d", i)
			switch i {
			case 0:
				wantInput, wantPrev = historyItems, ""
			case len(turns) - 1:
				wantInput, wantPrev = len(history), ""
				if got := message.Get("input.0.content.0.text").String(); !strings.Contains(got, "read") {
					b.Fatal("whole retry lost the edit")
				}
			}
			if got := message.Get("input.#").Int(); got != int64(wantInput) ||
				message.Get("previous_response_id").String() != wantPrev || turn.socket != backend.opened() {
				b.Fatalf("turn %d: input %d, previous response %q, socket %d", i, got, message.Get("previous_response_id").String(), turn.socket)
			}
		}
		codexKeepDrain()
		backend.mu.Lock()
		backend.sockets = nil
		backend.mu.Unlock()
		b.StartTimer()
	}
}

func TestCodexKeptSocketInferenceDispatchBudget(t *testing.T) {
	for _, tc := range []struct {
		name   string
		budget int
		drop   bool
		status int
		writes int
	}{
		{"lost_reply_zero_budget", 0, true, http.StatusConflict, 1},
		{"lost_reply_with_budget", 2, true, http.StatusConflict, 1},
		{"rejected_delta_zero_budget", 0, false, http.StatusTooManyRequests, 1},
		{"rejected_delta_one_retry", 1, false, http.StatusOK, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			socketOn(t)
			f := &fakeSocketBackend{keep: true}
			reply := keptReply(f)
			f.frames = func(turn socketTurn) []string {
				if gjson.GetBytes(turn.msg, "previous_response_id").Exists() {
					return []string{`{"type":"error","status":400,"error":{"code":"previous_response_not_found"}}`}
				}
				return reply(turn)
			}
			if tc.drop {
				f.dropTurn = 2
			}
			chatgpt(t, f.ServeHTTP)
			first := keptTurn("conv", "gpt-5.5", userPing)
			if code, body := codexPost(t, first); code != http.StatusOK || !strings.Contains(body, "response.completed") {
				t.Fatalf("warmup: %d %s", code, body)
			}

			next := keptTurn("conv", "gpt-5.5", userPing, asstPong, userAgain)
			if tc.drop {
				next = strings.Replace(next, "be brief", "be precise", 1)
			}
			ctx := requestpolicy.WithConfig(t.Context(), &requestpolicy.Config{
				Defaults: requestpolicy.Options{MaxTotalRetries: &tc.budget},
			})
			req := httptest.NewRequestWithContext(ctx, http.MethodPost, CodexPath+"/responses", strings.NewReader(next))
			req.Header.Set("Authorization", "Bearer chatgpt-token")
			req.Header.Set("chatgpt-account-id", "acct-1")
			rec := httptest.NewRecorder()
			New().Handler().ServeHTTP(rec, req)
			if posts, turns := f.counts(); rec.Code != tc.status || posts != 0 || turns-1 != tc.writes {
				t.Fatalf("status %d, POSTs %d, inference writes after warmup %d: %s", rec.Code, posts, turns-1, rec.Body)
			}
			turn := f.turn(1)
			frame := gjson.ParseBytes(turn.msg)
			if turn.socket != 1 || frame.Get("type").String() != "response.create" ||
				frame.Get("previous_response_id").Exists() == tc.drop {
				t.Fatalf("unexpected frame on socket %d: %s", turn.socket, turn.msg)
			}
			if total, _ := requestpolicy.FromContext(ctx).Counts("codex"); total != tc.writes-1 {
				t.Fatalf("charged %d retries for %d inference writes", total, tc.writes)
			}
		})
	}
}

// A client of another API does not send the Responses reasoning item back
// with the final answer. The kept socket still carries on from that answer
// as its new input alone, because the backend keeps the reasoning itself.
func TestCodexKeptSocketDeltaAfterTranslatedFinalReasoning(t *testing.T) {
	socketOn(t)
	f := &fakeSocketBackend{keep: true}
	reply := keptReply(f)
	const reasoning = `{"type":"reasoning","id":"rs_hidden","summary":[],"encrypted_content":"sealed"}`
	f.frames = func(turn socketTurn) []string {
		frames := reply(turn)
		withReasoning := []string{
			frames[0],
			`{"type":"response.output_item.done","output_index":0,"item":` + reasoning + `}`,
		}
		return append(withReasoning, frames[1:]...)
	}
	relaySocket(t, f, provider.SocketAuto)
	s := New()
	post := func(body string) {
		t.Helper()
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(body))
		s.Handler().ServeHTTP(rec, req)
		if rec.Code != 200 || !strings.Contains(rec.Body.String(), "pong") {
			t.Fatalf("%d, a reply without its answer: %s", rec.Code, rec.Body.String())
		}
	}

	post(`{"model":"relay/m1","stream":true,"prompt_cache_key":"conv-1","messages":[{"role":"user","content":"ping"}]}`)
	post(`{"model":"relay/m1","stream":true,"prompt_cache_key":"conv-1","messages":[{"role":"user","content":"ping"},{"role":"assistant","content":"pong"},{"role":"user","content":"again"}]}`)

	if posts, sockets := f.counts(); posts != 0 || sockets != 2 || f.opened() != 1 {
		t.Fatalf("%d posts, %d turns on %d sockets; want both turns on one socket", posts, sockets, f.opened())
	}
	next := gjson.ParseBytes(f.turn(1).msg)
	if id := next.Get("previous_response_id").String(); id != "resp-1" {
		t.Errorf("next turn carries on from %q: %s", id, f.turn(1).msg)
	}
	if in := next.Get("input").Array(); len(in) != 1 || in[0].Get("content.0.text").String() != "again" {
		t.Errorf("the next turn is not its new input alone: %s", f.turn(1).msg)
	}
}

// A Responses client that sends different reasoning has edited the history,
// so that turn goes whole rather than leaving the reasoning out of a delta.
func TestCodexKeptSocketOtherReasoningGoesWhole(t *testing.T) {
	socketOn(t)
	f := &fakeSocketBackend{keep: true}
	reply := keptReply(f)
	const reasoning = `{"type":"reasoning","id":"rs_hidden","summary":[],"encrypted_content":"sealed"}`
	f.frames = func(turn socketTurn) []string {
		frames := reply(turn)
		withReasoning := []string{
			frames[0],
			`{"type":"response.output_item.done","output_index":0,"item":` + reasoning + `}`,
		}
		return append(withReasoning, frames[1:]...)
	}
	chatgpt(t, f.ServeHTTP)

	keptPost(t, "acct-1", keptTurn("conv-1", "gpt-5.5", userPing))
	other := strings.Replace(reasoning, "sealed", "different", 1)
	keptPost(t, "acct-1", keptTurn("conv-1", "gpt-5.5", userPing, other, asstPong, userAgain))
	if _, sockets := f.counts(); sockets != 2 || f.opened() != 1 {
		t.Fatalf("%d turns on %d sockets; want both on the kept one", sockets, f.opened())
	}
	second := gjson.ParseBytes(f.turn(1).msg)
	if second.Get("previous_response_id").Exists() || len(second.Get("input").Array()) != 4 {
		t.Errorf("a turn with other reasoning went as a delta: %s", f.turn(1).msg)
	}
}

func TestCodexKeptDeltaDoesNotIgnoreDifferentReasoning(t *testing.T) {
	first, ok := codexShape([]byte(`{"model":"gpt-5.5","input":[`+userPing+`]}`), "")
	if !ok {
		t.Fatal("first turn is not a shape")
	}
	const reasoning = `{"type":"reasoning","id":"rs_hidden","summary":[],"encrypted_content":"sealed"}`
	other := strings.Replace(reasoning, "sealed", "different", 1)
	second, ok := codexShape([]byte(`{"model":"gpt-5.5","input":[`+userPing+`,`+other+`,`+asstPong+`,`+userAgain+`]}`), "")
	if !ok {
		t.Fatal("second turn is not a shape")
	}
	reasoningSum, _ := codexSocketItem([]byte(reasoning))
	messageSum, _ := codexSocketItem([]byte(asstPong))
	k := &codexKept{
		replyID: "resp-1",
		fields:  first.fields,
		input:   first.sums,
		output:  []itemSum{reasoningSum, messageSum},
		sealed:  []bool{true, false},
	}
	if delta, why := k.delta([]byte(`{"model":"gpt-5.5","input":[`+userPing+`,`+other+`,`+asstPong+`,`+userAgain+`]}`), second, true, false); why == "" {
		t.Errorf("different reasoning went as a delta: %s", delta)
	}
	without := []byte(`{"model":"gpt-5.5","input":[` + userPing + `,` + asstPong + `,` + userAgain + `]}`)
	shape, ok := codexShape(without, "")
	if !ok {
		t.Fatal("native input is not a shape")
	}
	if delta, why := k.delta(without, shape, false, false); why == "" {
		t.Fatalf("native request that removed reasoning went as a delta: %s", delta)
	}
}

// A backend that lost the response (previous_response_not_found) is
// asked again whole, on a new socket, and the turn ends as it should.
func TestCodexKeptSocketLostResponseGoesWhole(t *testing.T) {
	socketOn(t)
	f := &fakeSocketBackend{keep: true}
	reply := keptReply(f)
	f.frames = func(turn socketTurn) []string {
		if gjson.GetBytes(turn.msg, "previous_response_id").Exists() {
			return []string{`{"type":"error","status":400,"error":{"type":"invalid_request_error","code":"previous_response_not_found","message":"Previous response with id 'resp-1' not found."}}`}
		}
		return reply(turn)
	}
	chatgpt(t, f.ServeHTTP)

	keptPost(t, "acct-1", keptTurn("conv-1", "gpt-5.5", userPing))
	keptPost(t, "acct-1", keptTurn("conv-1", "gpt-5.5", userPing, asstPong, userAgain))
	if posts, sockets := f.counts(); posts != 0 || sockets != 3 || f.opened() != 2 {
		t.Fatalf("%d posts, %d turns on %d sockets; want the refused delta again whole on a second socket", posts, sockets, f.opened())
	}
	last := f.turn(2)
	if last.socket != 2 || gjson.GetBytes(last.msg, "previous_response_id").Exists() ||
		len(gjson.GetBytes(last.msg, "input").Array()) != 3 {
		t.Errorf("retry on socket %d: %s", last.socket, last.msg)
	}
}

// A kept socket the backend closed meanwhile is found closed on the next
// turn, which goes whole on a new socket.
func TestCodexKeptSocketClosedMeanwhileGoesWhole(t *testing.T) {
	socketOn(t)
	f := &fakeSocketBackend{} // closes after each turn
	f.frames = keptReply(f)
	chatgpt(t, f.ServeHTTP)

	keptPost(t, "acct-1", keptTurn("conv-1", "gpt-5.5", userPing))
	for deadline := time.Now().Add(5 * time.Second); codexKeptCount() != 0; {
		if time.Now().After(deadline) {
			t.Fatal("closed socket stayed in the pool")
		}
		time.Sleep(time.Millisecond)
	}
	keptPost(t, "acct-1", keptTurn("conv-1", "gpt-5.5", userPing, asstPong, userAgain))
	if posts, sockets := f.counts(); posts != 0 || sockets != 2 || f.opened() != 2 {
		t.Fatalf("%d posts, %d turns on %d sockets", posts, sockets, f.opened())
	}
	if m := f.turn(1).msg; gjson.GetBytes(m, "previous_response_id").Exists() {
		t.Errorf("a new socket was sent the delta: %s", m)
	}
}

// Another account's turn of the same conversation never goes on the
// first account's socket, nor names its response.
func TestCodexKeptSocketIsTheAccounts(t *testing.T) {
	socketOn(t)
	f := &fakeSocketBackend{keep: true}
	f.frames = keptReply(f)
	chatgpt(t, f.ServeHTTP)

	keptPost(t, "acct-1", keptTurn("conv-1", "gpt-5.5", userPing))
	keptPost(t, "acct-2", keptTurn("conv-1", "gpt-5.5", userPing, asstPong, userAgain))
	if _, sockets := f.counts(); sockets != 2 || f.opened() != 2 {
		t.Fatalf("%d turns on %d sockets; want each account its own", sockets, f.opened())
	}
	second := f.turn(1)
	if second.header.Get("chatgpt-account-id") != "acct-2" || second.socket != 2 ||
		gjson.GetBytes(second.msg, "previous_response_id").Exists() {
		t.Errorf("acct-2's turn on socket %d as %s: %s", second.socket, second.header.Get("chatgpt-account-id"), second.msg)
	}
}

// A turn that names no conversation leaves no socket kept, and a kept
// one is let go once it has waited codexKeepIdle.
func TestCodexKeptSocketLetGo(t *testing.T) {
	socketOn(t)
	was := codexKeepIdle
	codexKeepIdle = 20 * time.Millisecond
	t.Cleanup(func() { codexKeepIdle = was })
	f := &fakeSocketBackend{keep: true}
	f.frames = keptReply(f)
	chatgpt(t, f.ServeHTTP)

	keptPost(t, "acct-1", `{"model":"gpt-5.5","stream":true,"input":[`+userPing+`]}`)
	if n := codexKeptCount(); n != 0 {
		t.Fatalf("%d sockets kept for a turn with no conversation", n)
	}
	keptPost(t, "acct-1", keptTurn("conv-1", "gpt-5.5", userPing))
	for deadline := time.Now().Add(10 * time.Second); codexKeptCount() != 0; {
		if time.Now().After(deadline) {
			t.Fatal("the kept socket was never let go")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// Two turns of one conversation at once each have a socket of their own:
// the kept one is taken by one turn only.
func TestCodexKeptSocketTakenOnce(t *testing.T) {
	socketOn(t)
	f := &fakeSocketBackend{keep: true}
	reply := keptReply(f)
	both := make(chan struct{})
	var once sync.Once
	f.frames = func(turn socketTurn) []string {
		f.mu.Lock()
		n := len(f.sockets)
		f.mu.Unlock()
		if n == 3 {
			once.Do(func() { close(both) })
		}
		if n > 1 {
			// neither turn ends before both have begun
			select {
			case <-both:
			case <-time.After(10 * time.Second):
			}
		}
		return reply(turn)
	}
	chatgpt(t, f.ServeHTTP)

	keptPost(t, "acct-1", keptTurn("conv-1", "gpt-5.5", userPing))
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			keptPost(t, "acct-1", keptTurn("conv-1", "gpt-5.5", userPing, asstPong, userAgain))
		}()
	}
	wg.Wait()
	if _, sockets := f.counts(); sockets != 3 || f.opened() != 2 {
		t.Fatalf("%d turns on %d sockets; want the second turn at once on a socket of its own", sockets, f.opened())
	}
	deltas := 0
	for i := 1; i < 3; i++ {
		if gjson.GetBytes(f.turn(i).msg, "previous_response_id").Exists() {
			deltas++
			if f.turn(i).socket != 1 {
				t.Errorf("a delta went on socket %d", f.turn(i).socket)
			}
		}
	}
	if deltas != 1 {
		t.Errorf("%d deltas, want the one turn on the kept socket", deltas)
	}
	if n := codexKeptCount(); n != 1 {
		t.Errorf("%d sockets kept, want the last to end", n)
	}
}

// A turn whose input has other than the last reply's output after the
// last input goes whole: the backend would put its own output there.
func TestCodexKeptSocketOtherReplyGoesWhole(t *testing.T) {
	socketOn(t)
	f := &fakeSocketBackend{keep: true}
	f.frames = keptReply(f)
	chatgpt(t, f.ServeHTTP)

	keptPost(t, "acct-1", keptTurn("conv-1", "gpt-5.5", userPing))
	other := strings.Replace(asstPong, "pong", "something else", 1)
	keptPost(t, "acct-1", keptTurn("conv-1", "gpt-5.5", userPing, other, userAgain))
	if _, sockets := f.counts(); sockets != 2 || f.opened() != 1 {
		t.Fatalf("%d turns on %d sockets; want both on the kept one", sockets, f.opened())
	}
	second := gjson.ParseBytes(f.turn(1).msg)
	if second.Get("previous_response_id").Exists() || len(second.Get("input").Array()) != 3 {
		t.Errorf("a turn after another reply went as a delta: %s", f.turn(1).msg)
	}
}

// matrix0487 on Discord: a request's row said 13 MB went up while its
// kept socket was sent the new input alone. A turn that went over the
// socket counts what the socket was sent, the delta on a kept one, and
// says it went over the socket; one over HTTP says neither.
func TestCodexSocketRowCountsWhatTheSocketSent(t *testing.T) {
	socketOn(t)
	f := &fakeSocketBackend{keep: true}
	f.frames = keptReply(f)
	chatgpt(t, f.ServeHTTP)

	start := time.Now()
	long := strings.Repeat("x", 50_000)
	big := strings.Replace(userPing, "ping", long, 1)
	keptPost(t, "acct-1", keptTurn("conv-1", "gpt-5.5-ws", big))
	keptPost(t, "acct-1", keptTurn("conv-1", "gpt-5.5-ws", big, asstPong, userAgain))
	if posts, sockets := f.counts(); posts != 0 || sockets != 2 || f.opened() != 1 {
		t.Fatalf("%d posts, %d turns on %d sockets; want both turns on one socket", posts, sockets, f.opened())
	}
	var rows []usage.Record
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		rows = rows[:0]
		for _, r := range usage.Load(start) {
			if r.Time.After(start) && r.Model == "gpt-5.5-ws" {
				rows = append(rows, r)
			}
		}
		if len(rows) >= 2 || time.Now().After(deadline) {
			break
		}
	}
	if len(rows) != 2 {
		t.Fatalf("%d rows, want 2", len(rows))
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].Time.Before(rows[j].Time) })
	for i, r := range rows {
		if want := len(f.turn(i).msg); !r.Socket || r.UpBytes != want {
			t.Errorf("turn %d: socket %v, %d bytes up; want the socket's %d", i, r.Socket, r.UpBytes, want)
		}
	}
	if rows[1].UpBytes > 1000 {
		t.Errorf("the delta turn counted %d bytes up, the whole conversation", rows[1].UpBytes)
	}
}

type dialContextSentinelKey struct{}

type dialContextSentinel struct {
	payload []byte
}

func keptPostWithSentinel(test *testing.T, acct, body string) weak.Pointer[dialContextSentinel] {
	test.Helper()
	sentinel := &dialContextSentinel{payload: make([]byte, 1<<20)}
	sentinel.payload[0] = 1
	ref := weak.Make(sentinel)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, CodexPath+"/responses", strings.NewReader(body)).
		WithContext(context.WithValue(test.Context(), dialContextSentinelKey{}, sentinel))
	req.Header.Set("Authorization", "Bearer chatgpt-token-"+acct)
	req.Header.Set("chatgpt-account-id", acct)
	New().Handler().ServeHTTP(rec, req)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "pong") ||
		!strings.Contains(rec.Body.String(), "event: response.completed\n") {
		test.Fatalf("%d, a reply without its end: %s", rec.Code, rec.Body.String())
	}
	return ref
}

func awaitWeakCleared[T any](ref weak.Pointer[T]) bool {
	for range 30 {
		runtime.GC()
		runtime.Gosched()
		if ref.Value() == nil {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return ref.Value() == nil
}

func TestCodexKeptSocketReleasesTurnContextWhilePooled(test *testing.T) {
	socketOn(test)
	backend := &fakeSocketBackend{keep: true}
	backend.frames = keptReply(backend)
	chatgpt(test, backend.ServeHTTP)

	firstRef := keptPostWithSentinel(test, "acct-1", keptTurn("conv-1", "gpt-5.5", userPing))
	if kept := codexKeptCount(); kept != 1 {
		test.Fatalf("kept sockets after first turn = %d, want 1", kept)
	}
	if !awaitWeakCleared(firstRef) {
		test.Fatalf("kept upstream socket retained the first turn context while pooled (kept=%d)", codexKeptCount())
	}
	if kept := codexKeptCount(); kept != 1 {
		test.Fatalf("kept sockets after GC = %d, want 1", kept)
	}

	secondRef := keptPostWithSentinel(test, "acct-1", keptTurn("conv-1", "gpt-5.5", userPing, asstPong, userAgain))
	if posts, turns := backend.counts(); posts != 0 || turns != 2 || backend.opened() != 1 {
		test.Fatalf("%d posts, %d turns on %d sockets; want both turns on the kept socket", posts, turns, backend.opened())
	}
	second := gjson.ParseBytes(backend.turn(1).msg)
	if second.Get("previous_response_id").String() != "resp-1" || len(second.Get("input").Array()) != 1 {
		test.Errorf("reused socket did not send delta turn: %s", backend.turn(1).msg)
	}
	if kept := codexKeptCount(); kept != 1 {
		test.Fatalf("kept sockets after second turn = %d, want 1", kept)
	}
	if !awaitWeakCleared(secondRef) {
		test.Fatalf("kept upstream socket retained the reused turn context while pooled (kept=%d)", codexKeptCount())
	}
}

func TestResponsesSocketReleasedWhileUpstreamSocketKept(test *testing.T) {
	fresh(test)
	socketOn(test)

	backend := &fakeSocketBackend{keep: true}
	backend.frames = keptReply(backend)
	upstream := httptest.NewServer(withoutAnonymousFixtureProbe(http.HandlerFunc(backend.ServeHTTP)))
	test.Cleanup(upstream.Close)
	if err := provider.Save(provider.Provider{
		ID: "p22-fixture", Name: "P22 Fixture", Key: "p22-key", Models: []string{"gpt-5.5"},
		Responses: upstream.URL + "/backend-api/codex", Socket: provider.SocketOn,
	}); err != nil {
		test.Fatal(err)
	}

	server, front := sockServer(test)
	client, _, err := dialSock(test, front, "/v1/responses", http.Header{
		"OpenAI-Beta": {"responses_websockets=2026-02-06"},
	})
	if err != nil {
		test.Fatal(err)
	}
	frame := func(previous, input string) string {
		return strings.Replace(create(previous, input, `"prompt_cache_key":"p22-pool-release"`), `"fake/m1"`, `"gpt-5.5"`, 1)
	}
	largeInput := strings.Replace(userMore, "and more", strings.Repeat("x", 1<<20), 1)

	client.send(frame("", userHi))
	events, err := client.until("response.completed", "error")
	if err != nil || last(events).Get("type").String() != "response.completed" {
		test.Fatalf("turn 1 failed: err=%v last=%v", err, last(events).Raw)
	}
	client.send(frame("resp-1", largeInput))
	events, err = client.until("response.completed", "error")
	if err != nil || last(events).Get("type").String() != "response.completed" {
		test.Fatalf("turn 2 failed: err=%v last=%v", err, last(events).Raw)
	}
	if posts, turns := backend.counts(); posts != 0 || turns != 2 || backend.opened() != 1 {
		test.Fatalf("got %d posts, %d turns, %d handshakes; want 0, 2, 1", posts, turns, backend.opened())
	}
	if kept := codexKeptCount(); kept != 1 {
		test.Fatalf("kept upstream sockets = %d, want 1", kept)
	}

	var socketRef weak.Pointer[responsesSocket]
	var historyRef weak.Pointer[byte]
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		server.sockets.mu.Lock()
		for sock := range server.sockets.m {
			sock.mu.Lock()
			if !sock.turning && len(sock.turns) == 2 && len(sock.turns[1].items) >= 3 && len(sock.turns[1].items[2]) > 0 {
				socketRef = weak.Make(sock)
				historyRef = weak.Make(&sock.turns[1].items[2][0])
			}
			sock.mu.Unlock()
		}
		server.sockets.mu.Unlock()
		if socketRef.Value() != nil && historyRef.Value() != nil {
			break
		}
	}
	if socketRef.Value() == nil || historyRef.Value() == nil {
		test.Fatal("failed to capture public responsesSocket and large history item before close")
	}

	if err := client.c.CloseNow(); err != nil {
		test.Fatal(err)
	}
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		server.sockets.mu.Lock()
		remaining := len(server.sockets.m)
		server.sockets.mu.Unlock()
		if remaining == 0 {
			break
		}
	}
	server.sockets.mu.Lock()
	remaining := len(server.sockets.m)
	server.sockets.mu.Unlock()
	if remaining != 0 {
		test.Fatalf("public sockets remaining after close = %d, want 0", remaining)
	}

	if !awaitWeakCleared(socketRef) {
		test.Fatalf("closed public responsesSocket stayed alive while upstream socket remained pooled (kept=%d)", codexKeptCount())
	}
	if !awaitWeakCleared(historyRef) {
		test.Fatalf("closed public responsesSocket large history stayed alive while upstream socket remained pooled (kept=%d)", codexKeptCount())
	}
	if kept := codexKeptCount(); kept != 1 {
		test.Fatalf("kept upstream sockets after public close and GC = %d, want 1", kept)
	}
}
