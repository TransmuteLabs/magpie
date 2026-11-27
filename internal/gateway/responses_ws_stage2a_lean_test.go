package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unsafe"

	"github.com/tidwall/gjson"
	"github.com/yetone/magpie/internal/provider"
	"github.com/yetone/magpie/internal/usage"
)

func marshalFreshRun(t *testing.T, items []json.RawMessage) []byte {
	t.Helper()
	if len(items) == 0 {
		return nil
	}
	raw, err := json.Marshal(items)
	if err != nil {
		t.Fatal(err)
	}
	return raw[1 : len(raw)-1]
}

func TestBuildTurnBodyExactCanonicalParity(t *testing.T) {
	cloneFields := func(src map[string]json.RawMessage) map[string]json.RawMessage {
		out := make(map[string]json.RawMessage, len(src))
		for k, v := range src {
			out[k] = v
		}
		return out
	}

	cases := []struct {
		name    string
		fields  map[string]json.RawMessage
		prior   []json.RawMessage
		fresh   []json.RawMessage
		wantErr bool
	}{
		{
			name:   "nil_input",
			fields: map[string]json.RawMessage{"model": json.RawMessage(`"gpt-5.5"`), "stream": json.RawMessage(`true`)},
			fresh:  nil,
		},
		{
			name:   "empty_input",
			fields: map[string]json.RawMessage{"a": json.RawMessage(`1`), "z": json.RawMessage(`"ok"`)},
			fresh:  []json.RawMessage{},
		},
		{
			name:   "only_input_field",
			fields: map[string]json.RawMessage{},
			fresh:  []json.RawMessage{json.RawMessage(`{ "type" : "message" }`)},
		},
		{
			name: "single_fresh_with_html_and_padding",
			fields: map[string]json.RawMessage{
				"instructions": json.RawMessage(`"keep <tags> & lines ` + "\u2028\u2029" + `"`),
				"model":        json.RawMessage(`"gpt-5.5"`),
				"stream":       json.RawMessage(`true`),
			},
			prior: []json.RawMessage{
				json.RawMessage(`{ "type": "message", ` + strings.Repeat(" ", 1024) + `"text": "prior <1> & ` + "\u2028\u2029" + `" }`),
			},
			fresh: []json.RawMessage{
				json.RawMessage(`{ "type": "message", ` + strings.Repeat(" ", 512) + `"text": "single <item> & ` + "\u2028\u2029" + `" }`),
			},
		},
		{
			name: "multi_fresh_with_nil_html_separators",
			fields: map[string]json.RawMessage{
				"model":  json.RawMessage(`"gpt-5.5"`),
				"stream": json.RawMessage(`true`),
			},
			prior: []json.RawMessage{
				json.RawMessage(`{"type":"message","text":"before"}`),
			},
			fresh: []json.RawMessage{
				json.RawMessage(`{"type":"message","text":"next <item> & ` + "\u2028\u2029" + `"}`),
				nil,
			},
		},
		{
			name: "escaped_key",
			fields: map[string]json.RawMessage{
				"a<b&c>d": json.RawMessage(`"x < y & z > 0"`),
				"model":   json.RawMessage(`"gpt-5.5"`),
				"stream":  json.RawMessage(`true`),
			},
			fresh: []json.RawMessage{
				json.RawMessage(`{ "type": "message", "text": "fallback <ok>" }`),
			},
		},
		{
			name:    "invalid_json_fresh",
			fields:  map[string]json.RawMessage{"model": json.RawMessage(`"gpt-5.5"`)},
			fresh:   []json.RawMessage{json.RawMessage(`{"broken"`)},
			wantErr: true,
		},
		{
			name:    "depth_exceeding_fast_path_fallback",
			fields:  map[string]json.RawMessage{"model": json.RawMessage(`"gpt-5.5"`)},
			fresh:   []json.RawMessage{json.RawMessage(strings.Repeat("[", jsonMaxDepth-1) + "0" + strings.Repeat("]", jsonMaxDepth-1))},
			wantErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			combined := tc.fresh
			if len(tc.prior) > 0 {
				combined = append(append([]json.RawMessage(nil), tc.prior...), tc.fresh...)
			}
			want, wantErr := oldTurnBody(cloneFields(tc.fields), combined)

			rawPrior := heldTurn{id: "resp-prior", items: tc.prior}
			for _, capture := range []bool{false, true} {
				built, err := buildTurnBody(cloneFields(tc.fields), rawPrior, tc.fresh, capture)
				if tc.wantErr {
					if err == nil || wantErr == nil {
						t.Fatalf("capture=%v err=%v, wantErr=%v (both must fail)", capture, err, wantErr)
					}
					continue
				}
				if err != nil || wantErr != nil {
					t.Fatalf("capture=%v err=%v, wantErr=%v", capture, err, wantErr)
				}
				if !bytes.Equal(built.body, want) {
					t.Fatalf("capture=%v body differs:\n got %s\nwant %s", capture, built.body, want)
				}
				if built.freshBytes != compactTurnItemBytes(tc.fresh) {
					t.Fatalf("capture=%v freshBytes=%d, want %d", capture, built.freshBytes, compactTurnItemBytes(tc.fresh))
				}
				if !built.canonical {
					t.Fatalf("capture=%v valid fixture did not use canonical encoding", capture)
				}
				if capture {
					wantFallback := len(tc.prior) > 0 && len(tc.fresh) > 1
					if (built.fallback != nil) != wantFallback {
						t.Fatalf("fallback present=%v, want %v", built.fallback != nil, wantFallback)
					}
					if len(tc.fresh) > 0 {
						wantRun := marshalFreshRun(t, tc.fresh)
						if got := built.capturedFreshRun(); !bytes.Equal(got, wantRun) {
							t.Fatalf("capturedFreshRun=%s, want %s", got, wantRun)
						}
					} else if built.freshRange != (byteRange{}) {
						t.Fatalf("empty fresh should leave freshRange zero, got %+v", built.freshRange)
					}
				}
			}
		})
	}
}

func TestKeepBuiltReusesCanonicalBytesWithoutRetainingPOST(t *testing.T) {
	rs := &responsesSocket{}
	initialFresh := []json.RawMessage{
		bytes.Clone([]byte(`{ "type": "message", ` + strings.Repeat(" ", 4096) + `"role": "user", "text": "a < b & c > d ` + "\u2028\u2029" + `" }`)),
		bytes.Clone([]byte(`{ "type": "message", "role": "user", "text": "second <item>" }`)),
	}
	reply1 := []json.RawMessage{
		bytes.Clone([]byte(`{ "type": "message", "role": "assistant", "text": "ok <1> & done" }`)),
	}
	rawInitial := []json.RawMessage{bytes.Clone(initialFresh[0]), bytes.Clone(initialFresh[1])}
	rawReply1 := []json.RawMessage{bytes.Clone(reply1[0])}

	fields1 := map[string]json.RawMessage{"model": json.RawMessage(`"gpt-5.5"`), "stream": json.RawMessage(`true`)}
	built1, err := buildTurnBody(fields1, heldTurn{}, initialFresh, true)
	if err != nil {
		t.Fatal(err)
	}
	if !built1.canonical {
		t.Fatal("first turn should take canonical path")
	}
	if cap(built1.body) <= len(built1.body) {
		t.Fatalf("expected old spare-capacity geometry for padded input, len=%d cap=%d", len(built1.body), cap(built1.body))
	}
	rs.keepBuilt("resp-1", heldTurn{}, built1, reply1)

	for i := range built1.body {
		built1.body[i] = 'x'
	}
	for _, raw := range initialFresh {
		for i := range raw {
			raw[i] = 'y'
		}
	}
	for _, raw := range reply1 {
		for i := range raw {
			raw[i] = 'r'
		}
	}

	held1, ok := rs.held("resp-1")
	if !ok || !held1.canonical() || len(held1.items) != 2 || held1.count() != 3 {
		t.Fatalf("held1 ok=%v canonical=%v entries=%d count=%d, want true/true/2/3", ok, held1.canonical(), len(held1.items), held1.count())
	}
	for i, item := range held1.items {
		if cap(item) != len(item) {
			t.Fatalf("held1 entry %d cap=%d != len=%d", i, cap(item), len(item))
		}
	}
	wantItemBytes := compactTurnItemBytes(rawInitial) + compactTurnItemBytes(rawReply1)
	if held1.itemBytes != wantItemBytes {
		t.Fatalf("held1.itemBytes = %d, want %d", held1.itemBytes, wantItemBytes)
	}

	deltaFresh := []json.RawMessage{
		bytes.Clone([]byte(`{ "type": "message", "role": "user", "text": "follow-up <2> & more" }`)),
	}
	reply2 := []json.RawMessage{
		bytes.Clone([]byte(`{ "type": "message", "role": "assistant", "text": "reply <2>" }`)),
	}
	rawDelta := []json.RawMessage{bytes.Clone(deltaFresh[0])}
	rawReply2 := []json.RawMessage{bytes.Clone(reply2[0])}

	fields2 := map[string]json.RawMessage{"model": json.RawMessage(`"gpt-5.5"`), "stream": json.RawMessage(`true`)}
	built2, err := buildTurnBody(fields2, held1, deltaFresh, true)
	if err != nil {
		t.Fatal(err)
	}
	if !built2.canonical || built2.freshRange.end <= built2.freshRange.start || built2.fallback != nil {
		t.Fatalf("delta turn canonical=%v freshRange=%+v fallback=%v, want true/non-empty/nil", built2.canonical, built2.freshRange, built2.fallback)
	}
	gotDelta := bytes.Clone(built2.body)
	rs.keepBuilt("resp-2", held1, built2, reply2)
	for i := range built2.body {
		built2.body[i] = 'z'
	}

	allTurn2 := append(append([]json.RawMessage(nil), rawInitial...), rawReply1...)
	allTurn2 = append(allTurn2, rawDelta...)
	wantTurn2, err := oldTurnBody(map[string]json.RawMessage{"model": json.RawMessage(`"gpt-5.5"`), "stream": json.RawMessage(`true`)}, allTurn2)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(gotDelta, wantTurn2) {
		t.Fatalf("canonical held delta differs from oldTurnBody:\n got %s\nwant %s", gotDelta, wantTurn2)
	}

	held2, ok := rs.held("resp-2")
	if !ok || !held2.canonical() || held2.count() != 5 {
		t.Fatalf("held2 ok=%v canonical=%v count=%d, want true/true/5", ok, held2.canonical(), held2.count())
	}
	turn3Fresh := []json.RawMessage{json.RawMessage(`{"type":"message","role":"user","text":"turn <3>"}`)}
	gotTurn3, _, err := turnBodyAfter(map[string]json.RawMessage{"model": json.RawMessage(`"gpt-5.5"`), "stream": json.RawMessage(`true`)}, held2, turn3Fresh)
	if err != nil {
		t.Fatal(err)
	}
	allTurn3 := append(append([]json.RawMessage(nil), allTurn2...), rawReply2...)
	allTurn3 = append(allTurn3, turn3Fresh...)
	wantTurn3, err := oldTurnBody(map[string]json.RawMessage{"model": json.RawMessage(`"gpt-5.5"`), "stream": json.RawMessage(`true`)}, allTurn3)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(gotTurn3, wantTurn3) {
		t.Fatalf("turn 3 differs from oldTurnBody:\n got %s\nwant %s", gotTurn3, wantTurn3)
	}

	// Canonical multi-item prior remains compatible with warmup sizing, keepOwned,
	// and fallback error reporting when a later turn contains invalid JSON.
	warmFresh := []json.RawMessage{json.RawMessage(`{ "type": "message", ` + strings.Repeat(" ", 32) + `"text": "warm <4>" }`)}
	warmBytes, warmCompact, fits := warmupInputSize(held2, warmFresh, 1<<20)
	if !fits || !warmCompact || warmBytes != compactTurnItemBytes(warmFresh) {
		t.Fatalf("warmupInputSize on canonical prior = (%d, %v, %v)", warmBytes, warmCompact, fits)
	}
	var mixedSocket responsesSocket
	mixedSocket.keepOwned("resp-warm", held2, compactSocketItems(warmFresh, warmBytes), nil, warmBytes)
	heldWarm, ok := mixedSocket.held("resp-warm")
	if !ok || heldWarm.canonical() || heldWarm.canonCount != len(held2.items) || heldWarm.count() != 6 {
		t.Fatalf("heldWarm ok=%v canonical=%v canonCount=%d count=%d", ok, heldWarm.canonical(), heldWarm.canonCount, heldWarm.count())
	}
	gotAfterWarm, _, err := turnBodyAfter(map[string]json.RawMessage{"model": json.RawMessage(`"gpt-5.5"`), "stream": json.RawMessage(`true`)}, heldWarm, turn3Fresh)
	if err != nil {
		t.Fatal(err)
	}
	allAfterWarm := append(append(append([]json.RawMessage(nil), allTurn2...), rawReply2...), warmFresh...)
	allAfterWarm = append(allAfterWarm, turn3Fresh...)
	wantAfterWarm, err := oldTurnBody(map[string]json.RawMessage{"model": json.RawMessage(`"gpt-5.5"`), "stream": json.RawMessage(`true`)}, allAfterWarm)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(gotAfterWarm, wantAfterWarm) {
		t.Fatalf("turn after warmup on canonical prior differs:\n got %s\nwant %s", gotAfterWarm, wantAfterWarm)
	}
	if _, err := buildTurnBody(map[string]json.RawMessage{"model": json.RawMessage(`"gpt-5.5"`)}, held2, []json.RawMessage{json.RawMessage(`{"broken"`)}, true); err == nil {
		t.Fatal("invalid fresh after canonical prior should return encoding/json error")
	}

	// Malformed reply item falls back cleanly without marking heldTurn canonical.
	var badSocket responsesSocket
	badBuilt, err := buildTurnBody(map[string]json.RawMessage{"model": json.RawMessage(`"gpt-5.5"`)}, heldTurn{}, turn3Fresh, true)
	if err != nil {
		t.Fatal(err)
	}
	badSocket.keepBuilt("resp-bad-reply", heldTurn{}, badBuilt, []json.RawMessage{json.RawMessage(`{"broken"`)})
	heldBad, ok := badSocket.held("resp-bad-reply")
	if !ok || heldBad.canonical() || len(heldBad.items) != 2 || heldBad.canonCount != 1 {
		t.Fatalf("heldBad ok=%v canonical=%v items=%d canonCount=%d, want true/false/2/1", ok, heldBad.canonical(), len(heldBad.items), heldBad.canonCount)
	}
}

func TestResponsesSocketStage2ALeanFrontAndUsage(t *testing.T) {
	fresh(t)
	socketOn(t)

	const deltaUser = `{"type":"message","role":"user","content":[{"type":"input_text","text":"stage2a lean follow-up <ok> & check"}]}`
	start := time.Now()
	var mu sync.Mutex
	var postLens []int
	var postCaps []int
	fake := &fakeSocketBackend{keep: true}
	reply := keptReply(fake)
	fake.frames = func(turn socketTurn) []string {
		events := reply(turn)
		for i, event := range events {
			events[i] = strings.Replace(event, `"status":"completed","role":"assistant"`,
				`"status":"completed","role":"assistant","phase":"final_answer"`, 1)
		}
		return events
	}
	upstream := httptest.NewServer(withoutAnonymousFixtureProbe(fake))
	t.Cleanup(upstream.Close)
	if err := provider.Save(provider.Provider{
		ID: "fixture", Name: "Fixture", Key: "vendor-only", Models: []string{"gpt-5.5"},
		Responses: upstream.URL + "/backend-api/codex", Socket: provider.SocketOn,
	}); err != nil {
		t.Fatal(err)
	}
	server := New()
	front := server.Front()
	secondDone := make(chan struct{})
	public := httptest.NewServer(socketEntry(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		second := false
		if body, ok := req.Body.(*socketRequestBody); ok {
			mu.Lock()
			postLens = append(postLens, len(body.data))
			postCaps = append(postCaps, cap(body.data))
			second = len(postLens) == 2
			mu.Unlock()
		}
		front.ServeHTTP(w, req)
		if second {
			close(secondDone)
		}
	})))
	t.Cleanup(public.Close)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		server.sockets.drain(ctx)
	})

	client, _, err := dialSock(t, public, "/v1/responses", http.Header{
		"Authorization": {"Bearer magpie"},
		"OpenAI-Beta":   {"responses_websockets=2026-02-06"},
		"User-Agent":    {"magpie-ws-stage2a-lean-fixture"},
	})
	if err != nil {
		t.Fatal(err)
	}

	history := codexSocketHistory(128)
	history[0] = strings.Replace(history[0], `"type":"message"`, `"type":`+strings.Repeat(" ", 16<<10)+`"message"`, 1)
	history[0] = strings.Replace(history[0], "Read this file. ", "Read <this> & file \u2028\u2029. ", 1)
	first := client.turn(string(codexCreate([]byte(keptTurn("stage2a-lean-session", "gpt-5.5", history...)))))
	if end := last(first); end.Get("type").String() != "response.completed" || end.Get("response.id").String() != "resp-1" {
		t.Fatalf("first turn ended as %s", end.Raw)
	}

	delta := withField([]byte(keptTurn("stage2a-lean-session", "gpt-5.5", deltaUser)), "previous_response_id", []byte(`"resp-1"`))
	second := client.turn(string(codexCreate(delta)))
	if end := last(second); end.Get("type").String() != "response.completed" || end.Get("response.id").String() != "resp-2" {
		t.Fatalf("delta turn ended as %s", end.Raw)
	}

	mu.Lock()
	gotLens := append([]int(nil), postLens...)
	gotCaps := append([]int(nil), postCaps...)
	mu.Unlock()
	if len(gotLens) != 2 || gotCaps[0] <= gotLens[0] {
		t.Fatalf("normal-path synthetic POST len/cap = %v / %v, want 2 bodies with padded old geometry on turn 1", gotLens, gotCaps)
	}
	if httpPosts, turns := fake.counts(); httpPosts != 0 || turns != 2 || fake.opened() != 1 {
		t.Fatalf("upstream counts http=%d turns=%d sockets=%d, want 0/2/1", httpPosts, turns, fake.opened())
	}
	expectedItem, err := json.Marshal(json.RawMessage(deltaUser))
	if err != nil {
		t.Fatal(err)
	}
	wire := gjson.ParseBytes(fake.turn(1).msg)
	if wire.Get("previous_response_id").String() != "resp-1" || wire.Get("input.#").Int() != 1 || wire.Get("input.0").Raw != string(expectedItem) {
		t.Fatalf("unexpected upstream delta frame: %.300s", fmt.Sprintf("%s", fake.turn(1).msg))
	}

	deadline := time.NewTimer(30 * time.Second)
	defer deadline.Stop()
	select {
	case <-secondDone:
	case <-deadline.C:
		t.Fatal("second POST handler did not finish")
	}
	rows := slices.DeleteFunc(usage.Load(start), func(row usage.Record) bool {
		return row.Endpoint != "/v1/responses"
	})
	if len(rows) != 2 {
		t.Fatalf("saved %d usage rows for two turns", len(rows))
	}
	for index, row := range rows {
		id := fmt.Sprintf("resp-%d", index+1)
		if row.Status != http.StatusOK || row.ResponseID != id || row.Provider != "fixture" ||
			row.Model != "gpt-5.5" || row.Input != 7 || row.Output != 1 ||
			!row.Socket || row.UpBytes != len(fake.turn(index).msg) {
			t.Fatalf("usage for %s: %+v", id, row)
		}
	}
}

func estimateInitialTurnBodyCap(fields map[string]json.RawMessage, prior heldTurn, fresh []json.RawMessage) int {
	n := 2 + prior.itemBytes + prior.count()
	hasInput := false
	for k, raw := range fields {
		if k == "input" {
			hasInput = true
			n += len(k) + escapedSize(nil) + 4
			continue
		}
		n += len(k) + escapedSize(raw) + 4
	}
	if !hasInput {
		n += len("input") + escapedSize(nil) + 4
	}
	for _, raw := range fresh {
		n += escapedSize(raw) + 1
	}
	return n
}

func assertCapturedRunInsideFinalBody(t *testing.T, built builtTurn, fresh []json.RawMessage) {
	t.Helper()
	if !built.canonical {
		t.Fatal("expected canonical builtTurn")
	}
	if built.fallback != nil {
		t.Fatalf("expected nil fallback on canonical path, got %d items", len(built.fallback))
	}
	if built.freshCount != len(fresh) {
		t.Fatalf("freshCount=%d, want %d", built.freshCount, len(fresh))
	}
	r := built.freshRange
	if r.start < 0 || r.start >= r.end || r.end > len(built.body) {
		t.Fatalf("freshRange=%+v out of bounds for len(body)=%d", r, len(built.body))
	}
	bodyBase := uintptr(unsafe.Pointer(unsafe.SliceData(built.body)))
	bodyEnd := bodyBase + uintptr(len(built.body))
	view := built.capturedFreshRun()
	if len(view) != r.end-r.start || cap(view) != len(view) {
		t.Fatalf("view len/cap=%d/%d, want %d/%d", len(view), cap(view), r.end-r.start, r.end-r.start)
	}
	viewBase := uintptr(unsafe.Pointer(unsafe.SliceData(view)))
	wantBase := bodyBase + uintptr(r.start)
	if viewBase != wantBase || viewBase < bodyBase || viewBase+uintptr(len(view)) > bodyEnd {
		t.Fatalf("view ptr=%#x outside final body [%#x, %#x) (want %#x)", viewBase, bodyBase, bodyEnd, wantBase)
	}
	wantRun := marshalFreshRun(t, fresh)
	if !bytes.Equal(view, wantRun) {
		t.Fatalf("view mismatch: len=%d, want len=%d", len(view), len(wantRun))
	}
}

func TestBuildTurnBodyRangesStayInsideFinalBodyAfterCapGrow(t *testing.T) {
	t.Run("small_first_large_u2028_second_item_grows_dst", func(t *testing.T) {
		fresh := []json.RawMessage{
			json.RawMessage(`{"type":"message","role":"user","text":"small first <1>"}`),
			json.RawMessage(`{"type":"message","role":"user","text":"` + strings.Repeat("\u2028", 8192) + `"}`),
		}
		fields := map[string]json.RawMessage{
			"model":  json.RawMessage(`"gpt-5.5"`),
			"stream": json.RawMessage(`true`),
			"z_tail": json.RawMessage(`"` + strings.Repeat("\u2029", 2048) + `"`),
		}
		initialCap := estimateInitialTurnBodyCap(fields, heldTurn{}, fresh)
		built, err := buildTurnBody(fields, heldTurn{}, fresh, true)
		if err != nil {
			t.Fatal(err)
		}
		if len(built.body) <= initialCap || cap(built.body) <= initialCap {
			t.Fatalf("expected dst cap growth past initial estimate %d, got len=%d cap=%d", initialCap, len(built.body), cap(built.body))
		}
		assertCapturedRunInsideFinalBody(t, built, fresh)

		var rs responsesSocket
		reply := []json.RawMessage{json.RawMessage(`{"type":"message","role":"assistant","text":"done"}`)}
		rs.keepBuilt("resp-grow-multi", heldTurn{}, built, reply)
		for i := range built.body {
			built.body[i] = 'x'
		}
		held, ok := rs.held("resp-grow-multi")
		if !ok || !held.canonical() || len(held.items) != 2 || held.count() != 3 {
			t.Fatalf("held ok=%v canonical=%v entries=%d count=%d, want true/true/2/3", ok, held.canonical(), len(held.items), held.count())
		}
		for i, entry := range held.items {
			if cap(entry) != len(entry) {
				t.Fatalf("held.items[%d] spare cap=%d len=%d", i, cap(entry), len(entry))
			}
		}
		nextFresh := []json.RawMessage{json.RawMessage(`{"type":"message","role":"user","text":"after"}`)}
		gotNext, _, err := turnBodyAfter(map[string]json.RawMessage{"model": json.RawMessage(`"gpt-5.5"`)}, held, nextFresh)
		if err != nil {
			t.Fatal(err)
		}
		wantNext, err := oldTurnBody(map[string]json.RawMessage{"model": json.RawMessage(`"gpt-5.5"`)}, append(append(append([]json.RawMessage(nil), fresh...), reply...), nextFresh...))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(gotNext, wantNext) {
			t.Fatalf("next turn after cap grow mismatch")
		}
	})

	t.Run("single_fresh_subsequent_key_grows_dst", func(t *testing.T) {
		fresh := []json.RawMessage{
			json.RawMessage(`{"type":"message","role":"user","text":"small single"}`),
		}
		fields := map[string]json.RawMessage{
			"model":  json.RawMessage(`"gpt-5.5"`),
			"stream": json.RawMessage(`true`),
			"z_tail": json.RawMessage(`"` + strings.Repeat("\u2028", 8192) + `"`),
		}
		initialCap := estimateInitialTurnBodyCap(fields, heldTurn{}, fresh)
		built, err := buildTurnBody(fields, heldTurn{}, fresh, true)
		if err != nil {
			t.Fatal(err)
		}
		if len(built.body) <= initialCap || cap(built.body) <= initialCap {
			t.Fatalf("expected dst cap growth past initial estimate %d, got len=%d cap=%d", initialCap, len(built.body), cap(built.body))
		}
		assertCapturedRunInsideFinalBody(t, built, fresh)

		var rs responsesSocket
		reply := []json.RawMessage{json.RawMessage(`{"type":"message","role":"assistant","text":"ok"}`)}
		rs.keepBuilt("resp-grow-single", heldTurn{}, built, reply)
		for i := range built.body {
			built.body[i] = 'y'
		}
		held, ok := rs.held("resp-grow-single")
		if !ok || !held.canonical() || len(held.items) != 2 || held.count() != 2 {
			t.Fatalf("held ok=%v canonical=%v items=%d count=%d, want true/true/2/2", ok, held.canonical(), len(held.items), held.count())
		}
		wantFresh, err := json.Marshal(fresh[0])
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(held.items[0], wantFresh) || cap(held.items[0]) != len(held.items[0]) {
			t.Fatalf("held.items[0]=%s cap=%d len=%d, want %s", held.items[0], cap(held.items[0]), len(held.items[0]), wantFresh)
		}
	})

	t.Run("rebind_after_client_metadata_strip_drops_pre_strip_body", func(t *testing.T) {
		fresh := []json.RawMessage{
			json.RawMessage(`{"type":"message","role":"user","text":"first <strip>"}`),
			json.RawMessage(`{"type":"message","role":"user","text":"second & strip"}`),
		}
		fields := map[string]json.RawMessage{
			"client_metadata": json.RawMessage(`{"turn_id":"turn-strip","x-codex-turn-state":"secret-state-value"}`),
			"model":           json.RawMessage(`"gpt-5.5"`),
			"stream":          json.RawMessage(`true`),
		}
		built, err := buildTurnBody(fields, heldTurn{}, fresh, true)
		if err != nil {
			t.Fatal(err)
		}
		preStrip := built.body
		origin := httptest.NewRequest("GET", "/v1/responses", nil)
		rs := &responsesSocket{o: &socketOrigin{req: origin}}
		req, turnID := rs.request(t.Context(), built.body, true)
		if turnID != "turn-strip" {
			t.Fatalf("turnID=%q, want turn-strip", turnID)
		}
		buffered, ok := req.Body.(*socketRequestBody)
		if !ok || len(buffered.data) == len(preStrip) {
			t.Fatalf("expected stripped socketRequestBody shorter than %d, got ok=%v len=%d", len(preStrip), ok, len(buffered.data))
		}
		built.rebindBody(buffered.data)
		if &built.body[0] != &buffered.data[0] {
			t.Fatal("rebindBody did not switch built.body to post-strip body")
		}
		for i := range preStrip {
			preStrip[i] = 'p'
		}
		assertCapturedRunInsideFinalBody(t, built, fresh)

		reply := []json.RawMessage{json.RawMessage(`{"type":"message","role":"assistant","text":"ok"}`)}
		rs.keepBuilt("resp-strip", heldTurn{}, built, reply)
		held, ok := rs.held("resp-strip")
		if !ok || !held.canonical() || held.count() != 3 {
			t.Fatalf("held ok=%v canonical=%v count=%d, want true/true/3", ok, held.canonical(), held.count())
		}
		nextFresh := []json.RawMessage{json.RawMessage(`{"type":"message","role":"user","text":"next"}`)}
		gotNext, _, err := turnBodyAfter(map[string]json.RawMessage{"model": json.RawMessage(`"gpt-5.5"`)}, held, nextFresh)
		if err != nil {
			t.Fatal(err)
		}
		wantNext, err := oldTurnBody(map[string]json.RawMessage{"model": json.RawMessage(`"gpt-5.5"`)}, append(append(append([]json.RawMessage(nil), fresh...), reply...), nextFresh...))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(gotNext, wantNext) {
			t.Fatalf("next turn after metadata strip rebind mismatch")
		}
	})

	t.Run("fallback_keeps_original_fresh_separately", func(t *testing.T) {
		fresh := []json.RawMessage{
			bytes.Clone([]byte(`{ "type": "message", "text": "fallback <1>" }`)),
			bytes.Clone([]byte(`{ "type": "message", "text": "fallback <2>" }`)),
		}
		wantCopies := []json.RawMessage{bytes.Clone(fresh[0]), bytes.Clone(fresh[1])}
		// Escaped keys use the canonical path. Construct the fallback handoff
		// directly to verify that keepBuilt copies its original input.
		body, err := oldTurnBody(map[string]json.RawMessage{"model": json.RawMessage(`"gpt-5.5"`)}, fresh)
		if err != nil {
			t.Fatal(err)
		}
		built := builtTurn{body: body, freshCount: len(fresh), fallback: fresh, freshBytes: compactTurnItemBytes(fresh)}
		var rs responsesSocket
		reply := []json.RawMessage{json.RawMessage(`{"type":"message","role":"assistant","text":"ok"}`)}
		rs.keepBuilt("resp-fallback", heldTurn{}, built, reply)
		for i := range built.body {
			built.body[i] = 'z'
		}
		for _, raw := range fresh {
			for i := range raw {
				raw[i] = 'q'
			}
		}
		held, ok := rs.held("resp-fallback")
		if !ok || held.canonical() || len(held.items) != 3 {
			t.Fatalf("held ok=%v canonical=%v items=%d, want true/false/3", ok, held.canonical(), len(held.items))
		}
		for i, want := range wantCopies {
			if !bytes.Equal(held.items[i], want) {
				t.Fatalf("held.items[%d]=%s, want %s", i, held.items[i], want)
			}
		}
	})
}
