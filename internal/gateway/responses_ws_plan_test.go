package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/tidwall/gjson"

	"github.com/yetone/magpie/internal/claudeseal"
	"github.com/yetone/magpie/internal/netproxy"
	"github.com/yetone/magpie/internal/provider"
	"github.com/yetone/magpie/internal/settings"
	"github.com/yetone/magpie/internal/usage"
)

func TestResponsesSocketPlanKeptDeltaNoFullPOST(t *testing.T) {
	testResponsesSocketPlanKeptDeltaNoFullPOST(t, false, 0)
}

func TestResponsesSocketPlanKeptDeltaAfterWarmup(t *testing.T) {
	testResponsesSocketPlanKeptDeltaNoFullPOST(t, true, 0)
}

func TestResponsesSocketPlanTraceEnvelopeCapacity(t *testing.T) {
	testResponsesSocketPlanKeptDeltaNoFullPOST(t, false, 1<<20)
}

func TestCodexBackendSocketContinuationNormalizesTier(t *testing.T) {
	for _, tc := range []struct{ asked, sent string }{
		{"fast", "priority"},
		{"flex", ""},
	} {
		t.Run(tc.asked, func(t *testing.T) {
			fresh(t)
			socketOn(t)
			backend := &fakeSocketBackend{keep: true}
			backend.frames = keptReply(backend)
			up := httptest.NewServer(withoutAnonymousFixtureProbe(backend))
			t.Cleanup(up.Close)
			wasBase := provider.CodexBase
			provider.CodexBase = up.URL + "/backend-api/codex"
			t.Cleanup(func() { provider.CodexBase = wasBase })
			_, front := sockServer(t)
			client, _, err := dialSock(t, front, CodexPath+"/responses", http.Header{
				"Authorization":      {"Bearer chatgpt-token"},
				"Chatgpt-Account-Id": {"acct-tier"},
				"OpenAI-Beta":        {"responses_websockets=2026-02-06"},
			})
			if err != nil {
				t.Fatal(err)
			}
			first := withServiceTier([]byte(keptTurn("tier-conv", "gpt-5.5", userPing)), tc.asked)
			end := last(client.turn(string(codexCreate(first))))
			if end.Get("type").String() != "response.completed" || end.Get("response.id").String() != "resp-1" {
				t.Fatalf("first turn ended as %s", end.Raw)
			}
			next := withServiceTier([]byte(keptTurn("tier-conv", "gpt-5.5", userAgain)), tc.asked)
			next = withField(next, "previous_response_id", []byte(`"resp-1"`))
			if end := last(client.turn(string(codexCreate(next)))); end.Get("type").String() != "response.completed" {
				t.Fatalf("continuation ended as %s", end.Raw)
			}
			if posts, turns := backend.counts(); posts != 0 || turns != 2 {
				t.Fatalf("backend got %d HTTP POSTs and %d socket turns, want 0 and 2", posts, turns)
			}
			for i := range 2 {
				wire := gjson.GetBytes(backend.turn(i).msg, tierField)
				if wire.Exists() != (tc.sent != "") || wire.String() != tc.sent {
					t.Errorf("turn %d sent service_tier %s, want %q", i+1, wire.Raw, tc.sent)
				}
			}
			wire := gjson.ParseBytes(backend.turn(1).msg)
			if backend.opened() != 1 || wire.Get("previous_response_id").String() != "resp-1" || wire.Get("input.#").Int() != 1 {
				t.Fatalf("continuation did not reuse the socket with one fresh item: %s", wire.Raw)
			}
		})
	}
}

func TestResponsesSocketPlanModelProxyAndRoutingHint(t *testing.T) {
	fresh(t)
	socketOn(t)
	f := &fakeSocketBackend{keep: true}
	f.frames = keptReply(f)
	proxy := func(name string) *httptest.Server {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			r.Header.Set("X-Fixture-Proxy", name)
			f.ServeHTTP(w, r)
		}))
		t.Cleanup(ts.Close)
		return ts
	}
	a, b := proxy("a"), proxy("b")
	was := provider.CodexBase
	provider.CodexBase = "http://codex-route.invalid/backend-api/codex"
	t.Cleanup(func() { provider.CodexBase = was })

	server := New()
	transport := &http.Transport{Proxy: func(r *http.Request) (*url.URL, error) {
		switch netproxy.Choice(r.Context()) {
		case a.URL, b.URL:
			return netproxy.Func(r)
		}
		return nil, fmt.Errorf("missing fixture model proxy")
	}}
	t.Cleanup(transport.CloseIdleConnections)
	server.client = &http.Client{Transport: codexSocket{next: transport}}
	front := serveSock(t, server)
	client, _, err := dialSock(t, front, CodexPath+"/responses", http.Header{
		"Authorization":      {"Bearer chatgpt-token"},
		"Chatgpt-Account-Id": {"acct-proxy"},
		"OpenAI-Beta":        {codexSocketBeta},
	})
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var plans []*socketTurnPlan
	wasObserver := socketTurnPlanObserver
	socketTurnPlanObserver = func(plan *socketTurnPlan) {
		mu.Lock()
		defer mu.Unlock()
		plans = append(plans, plan)
	}
	t.Cleanup(func() { socketTurnPlanObserver = wasObserver })

	turn := func(item string) []byte {
		return withServiceTier([]byte(keptTurn("conv-proxy", "gpt-5.5", item)), "priority")
	}
	warm := withField(turn(userPing), "generate", []byte("false"))
	end := last(client.turn(string(codexCreate(warm))))
	for _, addr := range []string{a.URL, a.URL, b.URL} {
		if end.Get("type").String() != "response.completed" || end.Get("response.id").String() == "" {
			t.Fatalf("could not continue %s", end.Raw)
		}
		cfg := settings.Load()
		cfg.ModelProxies = map[string]string{"codex/gpt-5.5": addr}
		if err := settings.Save(cfg); err != nil {
			t.Fatal(err)
		}
		next := withField(turn(userAgain), "previous_response_id", []byte(end.Get("response.id").Raw))
		end = last(client.turn(string(codexCreate(next))))
	}
	if posts, turns := f.counts(); posts != 0 || turns != 3 || f.opened() != 2 || end.Get("type").String() != "response.completed" {
		t.Fatalf("POSTs %d, turns %d, handshakes %d, last event %s", posts, turns, f.opened(), end.Raw)
	}
	for i, want := range []string{"a", "a", "b"} {
		sent := f.turn(i)
		if sent.header.Get("X-Fixture-Proxy") != want || sent.header.Get(provider.CodexRoutingHintHeader) != "model=gpt-5.5;tier=priority" {
			t.Fatalf("turn %d proxy %q, hint %q", i, sent.header.Get("X-Fixture-Proxy"), sent.header.Get(provider.CodexRoutingHintHeader))
		}
		prev := gjson.GetBytes(sent.msg, "previous_response_id")
		if i == 1 && prev.String() != "resp-1" || i != 1 && prev.Exists() {
			t.Fatalf("turn %d used previous response %s", i, prev.Raw)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(plans) != 3 || plans[0].materializedCount() != 1 || plans[1].materializedCount() != 0 || plans[2].materializedCount() != 1 {
		t.Fatal("expected full history only on the two fresh dials")
	}
}

func testResponsesSocketPlanKeptDeltaNoFullPOST(t *testing.T, warmup bool, padding int) {
	t.Helper()
	fresh(t)
	socketOn(t)

	backend := &fakeSocketBackend{keep: true}
	backend.frames = keptReply(backend)
	up := httptest.NewServer(withoutAnonymousFixtureProbe(backend))
	t.Cleanup(up.Close)

	wasBase := provider.CodexBase
	provider.CodexBase = up.URL + "/backend-api/codex"
	t.Cleanup(func() { provider.CodexBase = wasBase })

	server, front := sockServer(t)
	var mu sync.Mutex
	var plans []*socketTurnPlan
	wasObs := socketTurnPlanObserver
	socketTurnPlanObserver = func(p *socketTurnPlan) {
		mu.Lock()
		plans = append(plans, p)
		mu.Unlock()
	}
	t.Cleanup(func() { socketTurnPlanObserver = wasObs })

	h := http.Header{
		"Authorization":      {"Bearer chatgpt-token"},
		"Chatgpt-Account-Id": {"acct-p04"},
		"OpenAI-Beta":        {"responses_websockets=2026-02-06"},
	}
	client, _, err := dialSock(t, front, CodexPath+"/responses", h)
	if err != nil {
		t.Fatal(err)
	}

	history := codexSocketHistory(64)
	turn1 := []byte(keptTurn("p04-plan-conv", "gpt-5.5", history...))
	if padding > 0 {
		turn1 = withField(turn1, "reasoning", []byte(`{"effort":"low"}`))
	}
	if warmup {
		warm := withField(turn1, "generate", []byte("false"))
		completed := last(client.turn(string(codexCreate(warm))))
		warmID := completed.Get("response.id").String()
		if completed.Get("type").String() != "response.completed" || warmID == "" {
			t.Fatalf("warmup did not complete: %s", completed.Raw)
		}
		if posts, turns := backend.counts(); posts != 0 || turns != 0 || backend.opened() != 0 {
			t.Fatalf("warmup reached upstream: posts=%d turns=%d handshakes=%d", posts, turns, backend.opened())
		}
		id, _ := json.Marshal(warmID)
		turn1 = withField([]byte(keptTurn("p04-plan-conv", "gpt-5.5", userAgain)), "previous_response_id", id)
	}
	events := client.turn(string(codexCreate(turn1)))
	if last(events).Get("type").String() != "response.completed" {
		t.Fatalf("turn 1 failed: %v", last(events).Raw)
	}

	for i := 1; i <= 2; i++ {
		item := userAgain
		if padding > 0 && i == 1 {
			item = strings.Replace(item, `"type":"message"`, `"type":`+strings.Repeat(" ", padding)+`"message"`, 1)
		}
		body := keptTurn("p04-plan-conv", "gpt-5.5", item)
		if padding > 0 {
			spaces := ""
			if i == 1 {
				spaces = strings.Repeat(" ", padding)
			}
			body = strings.Replace(body, `"instructions":"be brief"`, `"instructions":"be brief","reasoning":{`+spaces+`"effort":"low"}`, 1)
		}
		frame := string(codexCreate(withField([]byte(body), "previous_response_id", []byte(fmt.Sprintf(`"resp-%d"`, i)))))
		events = client.turn(frame)
		if last(events).Get("type").String() != "response.completed" {
			t.Fatalf("turn %d failed: %v", i+1, last(events).Raw)
		}
	}

	if posts, turns := backend.counts(); posts != 0 || turns != 3 || backend.opened() != 1 {
		t.Fatalf("upstream got posts=%d turns=%d handshakes=%d, want 0, 3, 1", posts, turns, backend.opened())
	}
	if warmup {
		first := gjson.ParseBytes(backend.turn(0).msg)
		want := append(history, userAgain)
		input := first.Get("input").Array()
		if first.Get("previous_response_id").Exists() || len(input) != len(want) {
			t.Fatal("the first upstream turn must send the full warmup history")
		}
		for i, item := range input {
			if item.Raw != want[i] {
				t.Fatalf("first upstream turn changed input item %d", i)
			}
		}
	}
	for idx := 1; idx <= 2; idx++ {
		got := gjson.ParseBytes(backend.turn(idx).msg)
		wantPrev := fmt.Sprintf("resp-%d", idx)
		if got.Get("previous_response_id").String() != wantPrev || len(got.Get("input").Array()) != 1 {
			t.Fatalf("upstream turn %d was not a single-item delta: prev=%q input_len=%d", idx+1, got.Get("previous_response_id").String(), len(got.Get("input").Array()))
		}
	}

	mu.Lock()
	gotPlans := append([]*socketTurnPlan(nil), plans...)
	mu.Unlock()
	if warmup {
		if len(gotPlans) != 3 {
			t.Fatalf("observed %d socketTurnPlans after warmup, want 3", len(gotPlans))
		}
		if c := gotPlans[0].materializedCount(); c != 1 {
			t.Fatalf("first upstream turn materialized full POST %d times, want 1", c)
		}
		gotPlans = gotPlans[1:]
	}
	if len(gotPlans) != 2 {
		t.Fatalf("observed %d socketTurnPlans, want 2", len(gotPlans))
	}
	if padding > 0 {
		envelope := gotPlans[0].envelope
		if cap(envelope) > 2*len(envelope) {
			t.Fatalf("prompt plan kept a %d-byte envelope in a %d-byte buffer", len(envelope), cap(envelope))
		}
	}
	for i, p := range gotPlans {
		if c := p.materializedCount(); c != 0 {
			t.Fatalf("continuation turn %d materialized full POST %d times, want 0", i+2, c)
		}
	}

	// Verify byte-for-byte wire equivalence against stock codexKept.delta
	// after asserting zero materialization during the live turns.
	turn1Full := backend.turn(0).msg
	shape1, ok := codexShape(bytes.Replace(turn1Full, []byte(`"type":"response.create",`), nil, 1), "k")
	if !ok {
		t.Fatal("codexShape failed on turn 1")
	}
	replyItemSum, ok := codexSocketItem([]byte(asstPong))
	if !ok {
		t.Fatal("codexSocketItem failed on reply item")
	}
	simKept := &codexKept{
		fields:  shape1.fields,
		input:   shape1.sums,
		output:  []itemSum{replyItemSum},
		replyID: "resp-1",
	}
	full2 := gotPlans[0].materialize()
	shape2, ok := codexShape(full2, "k")
	if !ok {
		t.Fatal("codexShape failed on materialized turn 2")
	}
	stockDelta, ok := simKept.delta(full2, shape2, false)
	if !ok {
		t.Fatal("stock codexKept.delta failed on materialized turn 2")
	}
	wantWire := codexCreate(stockDelta)
	if !bytes.Equal(backend.turn(1).msg, wantWire) {
		t.Fatalf("plan delta wire bytes differ from stock:\ngot:  %s\nwant: %s", backend.turn(1).msg, wantWire)
	}

	// Verify on-demand PromptText still resolves from keptTurnPlan.
	var routeID int64
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		server.trace.mu.Lock()
		if len(server.trace.routes) >= 2 && server.trace.routes[1].Prompt != nil {
			routeID = server.trace.routes[1].ID
		}
		server.trace.mu.Unlock()
		if routeID != 0 {
			break
		}
	}
	if routeID == 0 {
		t.Fatal("turn 2 route prompt was not populated")
	}
	pt, ok := server.PromptText(routeID, PartChat, true)
	if !ok {
		t.Fatalf("PromptText(%d, %s) failed", routeID, PartChat)
	}
	for _, entry := range pt.Items {
		for _, piece := range entry.Pieces {
			if piece.Role == "user" && piece.Text == "again" {
				return
			}
		}
	}
	t.Fatal("PromptText did not include the continuation text")
}

func TestResponsesSocketPlanFallbackWhenNoKeptSocket(t *testing.T) {
	fresh(t)
	socketOn(t)

	backend := &fakeSocketBackend{keep: true}
	backend.frames = keptReply(backend)
	up := httptest.NewServer(withoutAnonymousFixtureProbe(backend))
	t.Cleanup(up.Close)

	wasBase := provider.CodexBase
	provider.CodexBase = up.URL + "/backend-api/codex"
	t.Cleanup(func() { provider.CodexBase = wasBase })

	_, front := sockServer(t)
	var mu sync.Mutex
	var plans []*socketTurnPlan
	wasObs := socketTurnPlanObserver
	socketTurnPlanObserver = func(p *socketTurnPlan) {
		mu.Lock()
		plans = append(plans, p)
		mu.Unlock()
	}
	t.Cleanup(func() { socketTurnPlanObserver = wasObs })

	h := http.Header{
		"Authorization":      {"Bearer chatgpt-token"},
		"Chatgpt-Account-Id": {"acct-p04-fb"},
		"OpenAI-Beta":        {"responses_websockets=2026-02-06"},
	}
	client, _, err := dialSock(t, front, CodexPath+"/responses", h)
	if err != nil {
		t.Fatal(err)
	}

	history := codexSocketHistory(16)
	turn1 := string(codexCreate([]byte(keptTurn("p04-plan-fb", "gpt-5.5", history...))))
	if last(client.turn(turn1)).Get("type").String() != "response.completed" {
		t.Fatal("turn 1 failed")
	}

	// Drop the kept upstream socket so turn 2 must fall back to full POST on a new socket.
	codexKeepDrain()

	body2 := keptTurn("p04-plan-fb", "gpt-5.5", userAgain)
	turn2 := string(codexCreate(withField([]byte(body2), "previous_response_id", []byte(`"resp-1"`))))
	if last(client.turn(turn2)).Get("type").String() != "response.completed" {
		t.Fatal("turn 2 failed")
	}

	if posts, turns := backend.counts(); posts != 0 || turns != 2 || backend.opened() != 2 {
		t.Fatalf("upstream got posts=%d turns=%d handshakes=%d, want 0, 2, 2", posts, turns, backend.opened())
	}
	got2 := gjson.ParseBytes(backend.turn(1).msg)
	if got2.Get("previous_response_id").Exists() || len(got2.Get("input").Array()) != len(history)+2 {
		t.Fatalf("fallback turn 2 did not send full input: prev=%v input_len=%d want=%d",
			got2.Get("previous_response_id").Exists(), len(got2.Get("input").Array()), len(history)+2)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(plans) != 1 || plans[0].materializedCount() != 1 {
		t.Fatalf("expected 1 plan materialized once on fallback, got plans=%d count=%d", len(plans), func() int64 {
			if len(plans) == 0 {
				return -1
			}
			return plans[0].materializedCount()
		}())
	}
}

func TestResponsesSocketPlanFallbackOnTransformTrigger(t *testing.T) {
	fresh(t)
	socketOn(t)

	backend := &fakeSocketBackend{keep: true}
	backend.frames = keptReply(backend)
	up := httptest.NewServer(withoutAnonymousFixtureProbe(backend))
	t.Cleanup(up.Close)

	wasBase := provider.CodexBase
	provider.CodexBase = up.URL + "/backend-api/codex"
	t.Cleanup(func() { provider.CodexBase = wasBase })

	_, front := sockServer(t)
	var mu sync.Mutex
	var plans []*socketTurnPlan
	wasObs := socketTurnPlanObserver
	socketTurnPlanObserver = func(p *socketTurnPlan) {
		mu.Lock()
		plans = append(plans, p)
		mu.Unlock()
	}
	t.Cleanup(func() { socketTurnPlanObserver = wasObs })

	h := http.Header{
		"Authorization":      {"Bearer chatgpt-token"},
		"Chatgpt-Account-Id": {"acct-p04-seal"},
		"OpenAI-Beta":        {"responses_websockets=2026-02-06"},
	}
	client, _, err := dialSock(t, front, CodexPath+"/responses", h)
	if err != nil {
		t.Fatal(err)
	}

	history := codexSocketHistory(8)
	turn1 := string(codexCreate([]byte(keptTurn("p04-plan-seal", "gpt-5.5", history...))))
	if last(client.turn(turn1)).Get("type").String() != "response.completed" {
		t.Fatal("turn 1 failed")
	}

	sealedItem := fmt.Sprintf(`{"type":"message","role":"user","content":[{"type":"input_text","text":"before %s after"}]}`, claudeseal.Mark)
	body2 := keptTurn("p04-plan-seal", "gpt-5.5", sealedItem)
	turn2 := string(codexCreate(withField([]byte(body2), "previous_response_id", []byte(`"resp-1"`))))
	if last(client.turn(turn2)).Get("type").String() != "response.completed" {
		t.Fatal("turn 2 failed")
	}

	mu.Lock()
	defer mu.Unlock()
	if len(plans) != 1 {
		t.Fatalf("expected 1 plan, got %d", len(plans))
	}
	if plans[0].codexClean {
		t.Fatal("plan with claudeseal.Mark was marked codexClean")
	}
	if plans[0].materializedCount() != 1 {
		t.Fatalf("transform-trigger plan materializedCount = %d, want 1", plans[0].materializedCount())
	}
}

func TestCodexShapeWitnessParityAndRejection(t *testing.T) {
	history := codexSocketHistory(4)
	fresh := make([]json.RawMessage, len(history))
	for i, h := range history {
		fresh[i] = json.RawMessage(h)
	}
	q := map[string]json.RawMessage{
		"model":            json.RawMessage(`"gpt-5.5"`),
		"prompt_cache_key": json.RawMessage(`"p04-witness"`),
		"stream":           json.RawMessage(`true`),
	}
	built, err := buildTurnBody(q, heldTurn{}, fresh, true)
	if err != nil {
		t.Fatal(err)
	}
	freshSlice := built.body[built.freshRange.start:built.freshRange.end]
	reply := []json.RawMessage{json.RawMessage(asstPong)}
	want := extendHeldTurnPrefix(nil, freshSlice, built.freshCount, reply)

	// Same backing array fast path.
	wSame := newCodexShapeWitness(built, 0)
	shapeSame, ok := codexShape(built.body, "k-same")
	if !ok {
		t.Fatal("codexShape failed on built body")
	}
	recordCodexShapeWitness(withCodexShapeWitness(context.Background(), wSame), shapeSame)
	sums, rawSums, ok := wSame.take()
	if !ok || len(sums) != built.freshCount || len(rawSums) != built.freshCount {
		t.Fatalf("same-buffer witness failed: ok=%v sums=%d raw=%d", ok, len(sums), len(rawSums))
	}
	gotSame := extendHeldTurnPrefixWithSums(nil, freshSlice, built.freshCount, sums, rawSums, ok, reply)
	if !bytes.Equal(gotSame.sums[0][:], want.sums[0][:]) || len(gotSame.sums) != len(want.sums) ||
		len(gotSame.rawSums) != len(want.rawSums) || gotSame.sums[len(gotSame.sums)-1] != want.sums[len(want.sums)-1] {
		t.Fatal("same-buffer witness prefix sums diverged from extendHeldTurnPrefix")
	}
	if &gotSame.sums[0] == &shapeSame.sums[0] || &gotSame.rawSums[0] == &shapeSame.rawSums[0] {
		t.Fatal("prefix sums aliased codexTurnShape slices")
	}
	wSame.clear()
	if _, _, ok := wSame.take(); ok || wSame.freshSpan != nil {
		t.Fatal("clear did not release witness state")
	}

	// Copied body with identical input (e.g. withModel / withClientMetadata).
	copied := withModel(append([]byte(nil), built.body...), "gpt-5.6")
	wCopy := newCodexShapeWitness(built, 0)
	shapeCopy, ok := codexShape(copied, "k-copy")
	if !ok {
		t.Fatal("codexShape failed on copied body")
	}
	recordCodexShapeWitness(withCodexShapeWitness(context.Background(), wCopy), shapeCopy)
	if sums, rawSums, ok := wCopy.take(); !ok || len(sums) != built.freshCount || len(rawSums) != built.freshCount {
		t.Fatalf("copied-body witness failed: ok=%v sums=%d raw=%d", ok, len(sums), len(rawSums))
	}

	// Mutated input must be rejected.
	mutated := bytes.Replace(append([]byte(nil), built.body...), []byte("Read this file."), []byte("Edit this file."), 1)
	wMut := newCodexShapeWitness(built, 0)
	shapeMut, ok := codexShape(mutated, "k-mut")
	if !ok {
		t.Fatal("codexShape failed on mutated body")
	}
	recordCodexShapeWitness(withCodexShapeWitness(context.Background(), wMut), shapeMut)
	if _, _, ok := wMut.take(); ok {
		t.Fatal("mutated-input witness was unexpectedly accepted")
	}

	// Empty fields shape (oversized/repeated input) must be rejected.
	wEmpty := newCodexShapeWitness(built, 0)
	recordCodexShapeWitness(withCodexShapeWitness(context.Background(), wEmpty), &codexTurnShape{})
	if _, _, ok := wEmpty.take(); ok {
		t.Fatal("empty-fields shape witness was unexpectedly accepted")
	}
}

func TestScanWorkDirItemFastMatchesSlow(t *testing.T) {
	cases := []string{
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"plain message without markers"}]}`,
		`{"type":"message","role":"system","content":[{"type":"input_text","text":"Primary working directory: /sys/one"}]}`,
		`{"type":"message","role":"system","content":[{"type":"input_text","text":"<env>\nWorking dir"},{"type":"input_text","text":"ectory: /sys/split-env\n</env>"}]}`,
		`{"type":"message","role":"developer","content":[{"type":"input_text","text":"<cw"},{"type":"input_text","text":"d>/dev/split-cwd</cwd>"}]}`,
		`{"type":"message","role":"system","content":[{"type":"input_text","text":"CW"},{"type":"input_text","text":"D: /sys/split-bare"}]}`,
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"<environment_context><cwd>/user/cwd</cwd></environment_context>"}]}`,
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"<cw"},{"type":"input_text","text":"d>/user/split-ignored</cwd>"}]}`,
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"\u003ccwd\u003e/escaped/cwd\u003c/cwd\u003e"}]}`,
		`{"type":"message","role":"assistant","content":[{"type":"output_text","text":"<cwd>/ignored/assistant</cwd>"}]}`,
		`{"type":"message","role":"developer","content":[{"type":"input_text","text":"Primary working directory: /dev/after"}]}`,
		`{"type":"message","role":"developer","content":[{"type":"input_text","text":"Primary working dir"},{"type":"input_text","text":"ectory: /dev/split-after"}]}`,
		`{"type":"message","role":"system","content":[{"type":"input_text","text":"<cw"},{"type":"input_text","text":"d>/sys/split-after-cwd</cwd>"}]}`,
		`{"type":"agent_message","content":[{"type":"input_text","text":"<env>\nWorking directory: /agent/env\n</env>"}]}`,
		`{"type":"configuration_update","reasoning":{"effort":"high"}}`,
		`{"Type":"message","Role":"user","Content":[{"type":"input_text","text":"<cwd>/case/fold</cwd>"}]}`,
		`{"t\u0079pe":"message","role":"user","content":[{"type":"input_text","text":"<cwd>/escaped/key</cwd>"}]}`,
		`{"type":123,"role":"assistant"}`,
	}

	var fastReplied, slowReplied bool
	var fastSys, fastMsg, fastEffort string
	var slowSys, slowMsg, slowEffort string
	for i, tc := range cases {
		scanWorkDirItem([]byte(tc), &fastReplied, &fastSys, &fastMsg, &fastEffort)
		scanWorkDirItemSlow([]byte(tc), &slowReplied, &slowSys, &slowMsg, &slowEffort)
		if fastReplied != slowReplied || fastSys != slowSys || fastMsg != slowMsg || fastEffort != slowEffort {
			t.Fatalf("case %d mismatch:\nfast=(%v,%q,%q,%q)\nslow=(%v,%q,%q,%q)",
				i, fastReplied, fastSys, fastMsg, fastEffort, slowReplied, slowSys, slowMsg, slowEffort)
		}
	}
	if !fastReplied || fastSys != "/sys/split-bare" || fastMsg != "/escaped/key" || fastEffort != "high" {
		t.Fatalf("unexpected final state: replied=%v sys=%q msg=%q effort=%q", fastReplied, fastSys, fastMsg, fastEffort)
	}

	splitCases := []struct {
		name  string
		items []string
		want  string
	}{
		{
			name: "system_split_working_directory",
			items: []string{
				`{"type":"message","role":"system","content":[{"type":"input_text","text":"<env>\nWorking dir"},{"type":"input_text","text":"ectory: /sys/split-wd\n</env>"}]}`,
			},
			want: "/sys/split-wd",
		},
		{
			name: "developer_split_cwd_tag",
			items: []string{
				`{"type":"message","role":"developer","content":[{"type":"input_text","text":"<cw"},{"type":"input_text","text":"d>/dev/split-cwd</cwd>"}]}`,
			},
			want: "/dev/split-cwd",
		},
		{
			name: "system_split_bare_cwd",
			items: []string{
				`{"type":"message","role":"system","content":[{"type":"input_text","text":"CW"},{"type":"input_text","text":"D: /sys/split-bare"}]}`,
			},
			want: "/sys/split-bare",
		},
		{
			name: "developer_post_reply_split_working_directory",
			items: []string{
				`{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}`,
				`{"type":"message","role":"developer","content":[{"type":"input_text","text":"Primary working dir"},{"type":"input_text","text":"ectory: /dev/split-after"}]}`,
			},
			want: "/dev/split-after",
		},
		{
			name: "user_split_parts_not_joined",
			items: []string{
				`{"type":"message","role":"user","content":[{"type":"input_text","text":"<cw"},{"type":"input_text","text":"d>/user/split-ignored</cwd>"}]}`,
			},
			want: "",
		},
	}
	for _, tc := range splitCases {
		t.Run(tc.name, func(t *testing.T) {
			lastContent := gjson.Get(tc.items[len(tc.items)-1], "content").Raw
			if mayHaveWorkDirRaw([]byte(lastContent)) {
				t.Fatalf("split fixture unexpectedly passed raw prefilter: %s", lastContent)
			}
			var fRep, sRep bool
			var fSys, fMsg, fEff string
			var sSys, sMsg, sEff string
			for _, it := range tc.items {
				scanWorkDirItem([]byte(it), &fRep, &fSys, &fMsg, &fEff)
				scanWorkDirItemSlow([]byte(it), &sRep, &sSys, &sMsg, &sEff)
			}
			gotFast := fMsg
			if gotFast == "" {
				gotFast = fSys
			}
			gotSlow := sMsg
			if gotSlow == "" {
				gotSlow = sSys
			}
			body := []byte(`{"model":"gpt-5.5","input":[` + strings.Join(tc.items, ",") + `]}`)
			req, err := readResponsesFor(body, true, false)
			if err != nil {
				t.Fatalf("readResponsesFor: %v", err)
			}
			gotStock := workDir(req)
			if gotFast != tc.want || gotSlow != tc.want || gotStock != tc.want {
				t.Fatalf("split workdir mismatch: fast=%q slow=%q stock=%q want=%q", gotFast, gotSlow, gotStock, tc.want)
			}
		})
	}
}

func waitHeldTurn(t *testing.T, s *Server, path, id string) heldTurn {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		s.sockets.mu.Lock()
		var socks []*responsesSocket
		for rs := range s.sockets.m {
			if rs.path == path {
				socks = append(socks, rs)
			}
		}
		s.sockets.mu.Unlock()
		for _, rs := range socks {
			rs.mu.Lock()
			turning := rs.turning
			if !turning {
				if held, ok := rs.held(id); ok {
					rs.mu.Unlock()
					return held
				}
			}
			rs.mu.Unlock()
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("held turn %q on %s did not settle", id, path)
	return heldTurn{}
}

func TestResponsesSocketPublicRouteSkipsHeldPrefix(t *testing.T) {
	fresh(t)
	socketOn(t)

	const deltaUser = `{"type":"message","role":"user","content":[{"type":"input_text","text":"public route follow-up <ok> & check"}]}`
	fake := &fakeSocketBackend{keep: true}
	fake.frames = keptReply(fake)
	upstream := httptest.NewServer(withoutAnonymousFixtureProbe(fake))
	t.Cleanup(upstream.Close)
	if err := provider.Save(provider.Provider{
		ID: "fixture", Name: "Fixture", Key: "vendor-only", Models: []string{"gpt-5.5"},
		Responses: upstream.URL + "/backend-api/codex", Socket: provider.SocketOn,
	}); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var plans int
	wasObs := socketTurnPlanObserver
	socketTurnPlanObserver = func(*socketTurnPlan) {
		mu.Lock()
		plans++
		mu.Unlock()
	}
	t.Cleanup(func() { socketTurnPlanObserver = wasObs })

	server := New()
	front := server.Front()
	turnDone := make(chan struct{}, 2)
	public := httptest.NewServer(socketEntry(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		isTurn := req.Method == http.MethodPost && req.URL.Path == "/v1/responses"
		front.ServeHTTP(w, req)
		if isTurn {
			turnDone <- struct{}{}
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
		"User-Agent":    {"magpie-ws-p04-v41-public-fixture"},
	})
	if err != nil {
		t.Fatal(err)
	}

	history := codexSocketHistory(64)
	first := client.turn(string(codexCreate([]byte(keptTurn("p04-v41-public", "gpt-5.5", history...)))))
	if end := last(first); end.Get("type").String() != "response.completed" ||
		end.Get("response.id").String() != "resp-1" ||
		end.Get("response.usage.input_tokens").Int() != 7 ||
		end.Get("response.usage.output_tokens").Int() != 1 {
		t.Fatalf("first turn ended as %s", end.Raw)
	}
	select {
	case <-turnDone:
	case <-time.After(30 * time.Second):
		t.Fatal("first Front POST handler did not finish")
	}
	held1 := waitHeldTurn(t, server, "/v1/responses", "resp-1")
	if !held1.canonical() || held1.count() != len(history)+1 {
		t.Fatalf("turn 1 held state canonical=%v count=%d, want true/%d", held1.canonical(), held1.count(), len(history)+1)
	}
	if held1.prefix != nil {
		t.Fatalf("public /v1/responses turn 1 unexpectedly created heldTurnPrefix (sums=%d rawSums=%d)",
			len(held1.prefix.sums), len(held1.prefix.rawSums))
	}

	delta := withField([]byte(keptTurn("p04-v41-public", "gpt-5.5", deltaUser)), "previous_response_id", []byte(`"resp-1"`))
	second := client.turn(string(codexCreate(delta)))
	if end := last(second); end.Get("type").String() != "response.completed" ||
		end.Get("response.id").String() != "resp-2" ||
		end.Get("response.usage.input_tokens").Int() != 7 ||
		end.Get("response.usage.output_tokens").Int() != 1 {
		t.Fatalf("delta turn ended as %s", end.Raw)
	}
	select {
	case <-turnDone:
	case <-time.After(30 * time.Second):
		t.Fatal("second Front POST handler did not finish")
	}
	held2 := waitHeldTurn(t, server, "/v1/responses", "resp-2")
	if !held2.canonical() || held2.count() != len(history)+3 {
		t.Fatalf("turn 2 held state canonical=%v count=%d, want true/%d", held2.canonical(), held2.count(), len(history)+3)
	}
	if held2.prefix != nil {
		t.Fatalf("public /v1/responses turn 2 unexpectedly created heldTurnPrefix (sums=%d rawSums=%d)",
			len(held2.prefix.sums), len(held2.prefix.rawSums))
	}

	mu.Lock()
	gotPlans := plans
	mu.Unlock()
	if gotPlans != 0 {
		t.Fatalf("public /v1/responses unexpectedly built %d socketTurnPlans, want 0", gotPlans)
	}

	if httpPosts, turns := fake.counts(); httpPosts != 0 || turns != 2 || fake.opened() != 1 {
		t.Fatalf("upstream counts http=%d turns=%d sockets=%d, want 0/2/1", httpPosts, turns, fake.opened())
	}
	wire1 := gjson.ParseBytes(fake.turn(0).msg)
	if wire1.Get("type").String() != "response.create" || wire1.Get("previous_response_id").Exists() ||
		wire1.Get("model").String() != "gpt-5.5" || int(wire1.Get("input.#").Int()) != len(history) {
		t.Fatalf("unexpected upstream first frame: prev=%v model=%q input_len=%d",
			wire1.Get("previous_response_id").Exists(), wire1.Get("model").String(), wire1.Get("input.#").Int())
	}
	// The public route uses the legacy whole second frame for this provider.
	wire2 := gjson.ParseBytes(fake.turn(1).msg)
	items := wire2.Get("input").Array()
	if wire2.Get("type").String() != "response.create" || wire2.Get("previous_response_id").Exists() ||
		wire2.Get("model").String() != "gpt-5.5" || len(items) != len(history)+2 ||
		items[len(history)].Get("role").String() != "assistant" ||
		items[len(history)+1].Get("content.0.text").String() != gjson.Get(deltaUser, "content.0.text").String() {
		t.Fatalf("unexpected legacy upstream continuation: prev=%v model=%q input_len=%d",
			wire2.Get("previous_response_id").Exists(), wire2.Get("model").String(), len(items))
	}

	rows := slices.DeleteFunc(usage.Load(time.Time{}), func(row usage.Record) bool {
		return row.Endpoint != "/v1/responses"
	})
	if len(rows) != 2 {
		t.Fatalf("saved %d usage rows for two turns", len(rows))
	}
	for index, row := range rows {
		id := fmt.Sprintf("resp-%d", index+1)
		if row.Status != http.StatusOK || row.ResponseID != id || row.Provider != "fixture" ||
			row.Model != "gpt-5.5" || row.Input != 7 || row.Output != 1 ||
			!row.Socket || row.UpBytes != len(fake.turn(index).msg) || row.RouteID <= 0 {
			t.Fatalf("usage for %s: %+v", id, row)
		}
	}
}

func makeTestSocketPlan(t *testing.T, conv string, priorItems []string, extra map[string]json.RawMessage, fresh ...string) *socketTurnPlan {
	t.Helper()
	priorRaw := make([]json.RawMessage, len(priorItems))
	for i, it := range priorItems {
		priorRaw[i] = json.RawMessage(it)
	}
	priorRun, ok := appendTurnItems(nil, priorRaw, false)
	if !ok {
		t.Fatal("appendTurnItems failed")
	}
	itemBytes := len(priorRun)
	if len(priorRaw) > 1 {
		itemBytes -= len(priorRaw) - 1
	}
	prior := heldTurn{
		id:             "resp-1",
		items:          []json.RawMessage{priorRun},
		canonCount:     1,
		canonWireBytes: len(priorRun),
		itemCount:      len(priorRaw),
		itemBytes:      itemBytes,
		prefix:         extendHeldTurnPrefix(nil, priorRun, len(priorRaw), nil),
	}
	q := map[string]json.RawMessage{
		"model":            json.RawMessage(`"gpt-5.5"`),
		"stream":           json.RawMessage(`true`),
		"store":            json.RawMessage(`false`),
		"prompt_cache_key": json.RawMessage(`"` + conv + `"`),
		"instructions":     json.RawMessage(`"be brief"`),
	}
	for k, v := range extra {
		q[k] = v
	}
	freshRaw := make([]json.RawMessage, len(fresh))
	for i, it := range fresh {
		freshRaw[i] = json.RawMessage(it)
	}
	plan, ok := buildTurnPlan(q, prior, freshRaw, extra["client_metadata"] != nil)
	if !ok {
		t.Fatal("buildTurnPlan failed")
	}
	return plan
}

func dialTestKeptSocket(t *testing.T, srv *httptest.Server, key, replyID string, fields map[string]string, input, output []itemSum) *codexKept {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	wire := &codexWire{}
	c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/backend-api/codex/responses", &websocket.DialOptions{
		HTTPClient: &http.Client{Transport: codexWireTrip{http.DefaultTransport, wire}},
	})
	if err != nil {
		t.Fatalf("dial kept socket: %v", err)
	}
	k := &codexKept{
		c:       c,
		key:     key,
		host:    strings.TrimPrefix(srv.URL, "http://"),
		header:  http.Header{},
		opened:  time.Now(),
		used:    time.Now(),
		fields:  fields,
		input:   input,
		output:  output,
		replyID: replyID,
		wire:    wire,
	}
	socketCtx, cancelSocket := context.WithCancel(context.Background())
	k.cancel = cancelSocket
	k.start(socketCtx)
	t.Cleanup(k.close)
	return k
}

func newTestPlanSocketRequest(t *testing.T, url string, plan *socketTurnPlan, plain []byte) *http.Request {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, url, &socketPlanReader{plan: plan})
	if err != nil {
		t.Fatal(err)
	}
	req.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(&socketPlanReader{plan: plan}), nil
	}
	req.Header.Set("Authorization", "Bearer chatgpt-token")
	req.Header.Set("Chatgpt-Account-Id", "acct-p04")
	req.Header.Set("OpenAI-Beta", "responses_websockets=2026-02-06")
	wire := &codexWireAttempt{
		plain:  plain,
		plan:   plan,
		encode: func() []byte { return nil },
	}
	return req.WithContext(context.WithValue(req.Context(), codexWireKey{}, wire))
}

func TestCodexSocketPlanOverSocketParity(t *testing.T) {
	t.Run("again_fresh_dials_without_taking_peer", func(t *testing.T) {
		fresh(t)
		socketOn(t)

		backend := &fakeSocketBackend{keep: true}
		peerBackend := &fakeSocketBackend{keep: true}
		peerBackend.frames = keptReply(peerBackend)
		up := httptest.NewServer(withoutAnonymousFixtureProbe(backend))
		t.Cleanup(up.Close)
		peerUp := httptest.NewServer(withoutAnonymousFixtureProbe(peerBackend))
		t.Cleanup(peerUp.Close)

		wasBase := provider.CodexBase
		provider.CodexBase = up.URL + "/backend-api/codex"
		t.Cleanup(func() { provider.CodexBase = wasBase })

		plan := makeTestSocketPlan(t, "p04-v42-again", []string{userPing, asstPong}, nil, userAgain)
		req := newTestPlanSocketRequest(t, up.URL+"/backend-api/codex/responses", plan, nil)
		key := codexKeepKeyPlan(req, plan)
		shape, ok := plan.codexShapeFor(key)
		if !ok || shape.fields == nil {
			t.Fatal("plan.codexShapeFor failed")
		}

		peerKept := dialTestKeptSocket(t, peerUp, key, "resp-peer", shape.fields, shape.sums[:1], shape.sums[1:2])
		baseReply := keptReply(backend)
		backend.frames = func(turn socketTurn) []string {
			if turn.socket == 1 {
				// Simulate a concurrent peer populating the same pool key while k1 fails.
				codexKeepPut(peerKept)
				return []string{`{"type":"error","error":{"code":"previous_response_not_found","message":"gone"}}`}
			}
			return baseReply(turn)
		}
		k1 := dialTestKeptSocket(t, up, key, "resp-1", shape.fields, shape.sums[:1], shape.sums[1:2])
		codexKeepPut(k1)

		res, err := (codexSocket{next: http.DefaultTransport}).RoundTrip(req)
		if err != nil {
			t.Fatalf("RoundTrip failed: %v", err)
		}
		body, err := io.ReadAll(res.Body)
		res.Body.Close()
		if err != nil {
			t.Fatalf("read response: %v", err)
		}
		if res.StatusCode != http.StatusOK || !bytes.Contains(body, []byte("response.completed")) {
			t.Fatalf("unexpected response: status=%d body=%s", res.StatusCode, body)
		}
		if peerPosts, peerTurns := peerBackend.counts(); peerPosts != 0 || peerTurns != 0 {
			t.Fatalf("overSocket stole peer kept socket after errCodexSocketAgain: peer posts=%d turns=%d", peerPosts, peerTurns)
		}
		if posts, turns := backend.counts(); posts != 0 || turns != 2 || backend.opened() != 2 {
			t.Fatalf("backend counts posts=%d turns=%d opened=%d, want 0/2/2", posts, turns, backend.opened())
		}
		first := backend.turn(0)
		second := backend.turn(1)
		if first.socket != 1 || gjson.GetBytes(first.msg, "previous_response_id").String() != "resp-1" {
			t.Fatalf("turn 0 was not kept delta on socket 1: socket=%d msg=%s", first.socket, first.msg)
		}
		if second.socket != 2 || gjson.GetBytes(second.msg, "previous_response_id").Exists() || gjson.GetBytes(second.msg, "input.#").Int() != 3 {
			t.Fatalf("turn 1 was not full fresh dial on socket 2: socket=%d msg=%s", second.socket, second.msg)
		}
	})

	t.Run("oversized_delta_closes_kept_and_fresh_dials", func(t *testing.T) {
		fresh(t)
		socketOn(t)

		backend := &fakeSocketBackend{keep: true}
		backend.frames = keptReply(backend)
		up := httptest.NewServer(withoutAnonymousFixtureProbe(backend))
		t.Cleanup(up.Close)

		wasBase := provider.CodexBase
		provider.CodexBase = up.URL + "/backend-api/codex"
		t.Cleanup(func() { provider.CodexBase = wasBase })

		// One tiny prior item with no fresh items makes the delta frame (which adds
		// previous_response_id) larger than the full frame, exercising oversized
		// kept-delta closure followed by a stock fresh dial.
		plan := makeTestSocketPlan(t, "p04-v42-oversized", []string{`{}`}, nil)
		req := newTestPlanSocketRequest(t, up.URL+"/backend-api/codex/responses", plan, nil)
		key := codexKeepKeyPlan(req, plan)
		shape, ok := plan.codexShapeFor(key)
		if !ok || shape.fields == nil {
			t.Fatal("plan.codexShapeFor failed")
		}
		k1 := dialTestKeptSocket(t, up, key, "resp-1", shape.fields, shape.sums, nil)
		codexKeepPut(k1)

		fullMsg := codexCreate(plan.materialize())
		deltaMsg, ok := plan.deltaFrame(k1, req, shape)
		if !ok || len(deltaMsg) <= len(fullMsg) {
			t.Fatalf("expected oversized delta over full: ok=%v delta=%d full=%d", ok, len(deltaMsg), len(fullMsg))
		}
		refusedTooBig(req.URL.Host, len(fullMsg)+1)

		res, err := (codexSocket{next: http.DefaultTransport}).RoundTrip(req)
		if err != nil {
			t.Fatalf("RoundTrip failed: %v", err)
		}
		body, err := io.ReadAll(res.Body)
		res.Body.Close()
		if err != nil {
			t.Fatalf("read response: %v", err)
		}
		if res.StatusCode != http.StatusOK || !bytes.Contains(body, []byte("response.completed")) {
			t.Fatalf("unexpected response: status=%d body=%s", res.StatusCode, body)
		}
		if posts, turns := backend.counts(); posts != 0 || turns != 1 || backend.opened() != 2 {
			t.Fatalf("backend counts posts=%d turns=%d opened=%d, want 0/1/2", posts, turns, backend.opened())
		}
		turn := backend.turn(0)
		if turn.socket != 2 || gjson.GetBytes(turn.msg, "previous_response_id").Exists() || gjson.GetBytes(turn.msg, "input.#").Int() != 1 {
			t.Fatalf("fresh dial turn mismatch: socket=%d msg=%s", turn.socket, turn.msg)
		}
		if err := k1.c.Write(context.Background(), websocket.MessageText, []byte("{}")); err == nil {
			t.Fatal("oversized kept socket was not closed")
		}
	})

	t.Run("borrowed_socket_returned_before_unshaped_http_fallback", func(t *testing.T) {
		fresh(t)
		socketOn(t)

		backend := &fakeSocketBackend{keep: true}
		backend.frames = keptReply(backend)
		up := httptest.NewServer(withoutAnonymousFixtureProbe(backend))
		t.Cleanup(up.Close)

		wasBase := provider.CodexBase
		provider.CodexBase = up.URL + "/backend-api/codex"
		t.Cleanup(func() { provider.CodexBase = wasBase })

		plan := makeTestSocketPlan(t, "p04-v42-http-return", []string{userPing, asstPong},
			map[string]json.RawMessage{"client_metadata": json.RawMessage(`"not-an-object"`)}, userAgain)
		req := newTestPlanSocketRequest(t, up.URL+"/backend-api/codex/responses", plan, nil)
		req.Header.Set("X-Codex-Turn-State", "state-1")
		key := codexKeepKeyPlan(req, plan)
		shape, ok := plan.codexShapeFor(key)
		if !ok || shape.fields == nil {
			t.Fatal("plan.codexShapeFor failed")
		}
		k1 := dialTestKeptSocket(t, up, key, "resp-1", shape.fields, shape.sums[:1], shape.sums[1:2])
		codexKeepPut(k1)

		httpCalled := false
		returnedBeforeHTTP := false
		cs := codexSocket{next: countTransport(func(r *http.Request) (*http.Response, error) {
			httpCalled = true
			codexKeepMu.Lock()
			returnedBeforeHTTP = codexKeepPool[key] == k1
			codexKeepMu.Unlock()
			return &http.Response{
				Status:     "200 OK",
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader("data: ok\n\n")),
				Request:    r,
			}, nil
		})}

		res, err := cs.RoundTrip(req)
		if err != nil {
			t.Fatalf("RoundTrip failed: %v", err)
		}
		io.ReadAll(res.Body)
		res.Body.Close()
		if !httpCalled {
			t.Fatal("expected unshaped HTTP fallback")
		}
		if !returnedBeforeHTTP {
			t.Fatal("borrowed kept socket was still missing from codexKeepPool during unshaped HTTP fallback")
		}
		if posts, turns := backend.counts(); posts != 0 || turns != 0 {
			t.Fatalf("unexpected backend socket activity: posts=%d turns=%d", posts, turns)
		}
	})

	t.Run("nil_full_shape_does_not_panic_and_returns_borrowed_socket", func(t *testing.T) {
		fresh(t)
		socketOn(t)

		backend := &fakeSocketBackend{keep: true}
		backend.frames = keptReply(backend)
		up := httptest.NewServer(withoutAnonymousFixtureProbe(backend))
		t.Cleanup(up.Close)

		wasBase := provider.CodexBase
		provider.CodexBase = up.URL + "/backend-api/codex"
		t.Cleanup(func() { provider.CodexBase = wasBase })

		plan := makeTestSocketPlan(t, "p04-v42-nil-shape", []string{userPing, asstPong}, nil, userAgain)
		unshapedBody := []byte(`{"model":"gpt-5.5","stream":true,"store":false,"prompt_cache_key":"p04-v42-nil-shape","input":"scalar"}`)
		req := newTestPlanSocketRequest(t, up.URL+"/backend-api/codex/responses", plan, unshapedBody)
		key := codexKeepKeyPlan(req, plan)
		k1 := dialTestKeptSocket(t, up, key, "resp-1", map[string]string{"model": `"other"`}, nil, nil)
		codexKeepPut(k1)

		res, err := (codexSocket{next: http.DefaultTransport}).RoundTrip(req)
		if err != nil {
			t.Fatalf("RoundTrip failed: %v", err)
		}
		body, err := io.ReadAll(res.Body)
		res.Body.Close()
		if err != nil {
			t.Fatalf("read response: %v", err)
		}
		if res.StatusCode != http.StatusOK || !bytes.Contains(body, []byte("response.completed")) {
			t.Fatalf("unexpected response: status=%d body=%s", res.StatusCode, body)
		}
		codexKeepMu.Lock()
		stored := codexKeepPool[key]
		codexKeepMu.Unlock()
		if stored != k1 {
			t.Fatalf("borrowed socket was not returned when full shape was nil: got %v want %v", stored, k1)
		}
		if posts, turns := backend.counts(); posts != 0 || turns != 1 || backend.opened() != 2 {
			t.Fatalf("backend counts posts=%d turns=%d opened=%d, want 0/1/2", posts, turns, backend.opened())
		}
		if turn := backend.turn(0); turn.socket != 2 || gjson.GetBytes(turn.msg, "input").String() != "scalar" {
			t.Fatalf("unexpected fresh dial turn: socket=%d msg=%s", turn.socket, turn.msg)
		}
	})
}

func TestCodexUpstreamPlanFallbackPreservesOriginalAfterWithoutUnreadable(t *testing.T) {
	codexSignedIn(t)
	pause := retryPause
	retryPause = time.Millisecond
	t.Cleanup(func() { retryPause = pause })

	var fbMu sync.Mutex
	var fbBodies [][]byte
	fbSrv := httptest.NewServer(withoutAnonymousFixtureProbe(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		fbMu.Lock()
		fbBodies = append(fbBodies, raw)
		fbMu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, sse(
			`event: response.created`+"\n"+`data: {"type":"response.created","response":{"id":"fb-1"}}`,
			`event: response.output_item.added`+"\n"+`data: {"type":"response.output_item.added","output_index":0,"item":{"id":"msg_fb","type":"message","status":"in_progress","role":"assistant","content":[]}}`,
			`event: response.output_text.delta`+"\n"+`data: {"type":"response.output_text.delta","delta":"from fallback"}`,
			`event: response.output_item.done`+"\n"+`data: {"type":"response.output_item.done","output_index":0,"item":{"id":"msg_fb","type":"message","status":"completed","role":"assistant","content":[{"type":"output_text","text":"from fallback"}]}}`,
			`event: response.completed`+"\n"+`data: {"type":"response.completed","response":{"id":"fb-1","usage":{"input_tokens":9,"output_tokens":2}}}`,
		))
	})))
	t.Cleanup(fbSrv.Close)
	probeFixtureRoot(t, fbSrv)
	if err := provider.Save(provider.Provider{
		ID:        "fb",
		Name:      "FB",
		Key:       "k",
		Models:    []string{"m"},
		Responses: fbSrv.URL + "/v1",
	}); err != nil {
		t.Fatal(err)
	}
	if err := provider.Save(provider.Provider{
		ID:       "codex",
		Fallback: []string{"fb/m"},
	}); err != nil {
		t.Fatal(err)
	}

	var codexMu sync.Mutex
	var codexBodies [][]byte
	codexSrv := httptest.NewServer(withoutAnonymousFixtureProbe(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rd, err := decodedBody(r)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		raw, _ := io.ReadAll(rd)
		rd.Close()
		codexMu.Lock()
		codexBodies = append(codexBodies, raw)
		call := len(codexBodies)
		codexMu.Unlock()
		switch call {
		case 1:
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, sse(
				`event: response.created`+"\n"+`data: {"type":"response.created","response":{"id":"resp-1"}}`,
				`event: response.output_item.added`+"\n"+`data: {"type":"response.output_item.added","output_index":0,"item":{"id":"msg_a","type":"message","status":"in_progress","role":"assistant","content":[]}}`,
				`event: response.output_text.delta`+"\n"+`data: {"type":"response.output_text.delta","delta":"pong"}`,
				`event: response.output_item.done`+"\n"+`data: {"type":"response.output_item.done","output_index":0,"item":{"id":"msg_a","type":"message","status":"completed","role":"assistant","content":[{"type":"output_text","text":"pong"}]}}`,
				`event: response.completed`+"\n"+`data: {"type":"response.completed","response":{"id":"resp-1","usage":{"input_tokens":7,"output_tokens":1}}}`,
			))
		case 2:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			io.WriteString(w, `{"error":{"message":"Item with id 'msg_keep_for_fallback' not found.","type":"invalid_request_error"}}`)
		default:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			io.WriteString(w, `{"error":{"type":"usage_limit_reached","message":"The usage limit has been reached","resets_in_seconds":7200}}`)
		}
	})))
	t.Cleanup(codexSrv.Close)

	wasBase := provider.CodexBase
	provider.CodexBase = codexSrv.URL + "/backend-api/codex"
	t.Cleanup(func() { provider.CodexBase = wasBase })

	var planMu sync.Mutex
	var plans []*socketTurnPlan
	wasObs := socketTurnPlanObserver
	socketTurnPlanObserver = func(p *socketTurnPlan) {
		planMu.Lock()
		plans = append(plans, p)
		planMu.Unlock()
	}
	t.Cleanup(func() { socketTurnPlanObserver = wasObs })

	server := New()
	front := server.Front()
	turnDone := make(chan struct{}, 2)
	frontSrv := httptest.NewServer(socketEntry(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		isTurn := req.Method == http.MethodPost && req.URL.Path == CodexPath+"/responses"
		front.ServeHTTP(w, req)
		if isTurn {
			turnDone <- struct{}{}
		}
	})))
	t.Cleanup(frontSrv.Close)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		server.sockets.drain(ctx)
	})

	client, _, err := dialSock(t, frontSrv, CodexPath+"/responses", http.Header{
		"Authorization":      {"Bearer chatgpt-token"},
		"Chatgpt-Account-Id": {"acct-1"},
		"OpenAI-Beta":        {"responses_websockets=2026-02-06"},
	})
	if err != nil {
		t.Fatal(err)
	}

	const removableItem = `{"id":"msg_keep_for_fallback","type":"message","role":"user","content":[{"type":"input_text","text":"keep-this-for-fallback"}]}`
	turn1 := string(codexCreate([]byte(keptTurn("p04-v42-fb", "gpt-5.5", removableItem))))
	if end := last(client.turn(turn1)); end.Get("type").String() != "response.completed" || end.Get("response.id").String() != "resp-1" {
		t.Fatalf("turn 1 ended as %s", end.Raw)
	}
	select {
	case <-turnDone:
	case <-time.After(30 * time.Second):
		t.Fatal("turn 1 Front POST handler did not finish")
	}

	turn2 := string(codexCreate(withField([]byte(keptTurn("p04-v42-fb", "gpt-5.5", userAgain)), "previous_response_id", []byte(`"resp-1"`))))
	events := client.turn(turn2)
	if end := last(events); end.Get("type").String() != "response.completed" ||
		end.Get("response.id").String() != "fb-1" ||
		end.Get("response.usage.input_tokens").Int() != 9 ||
		end.Get("response.usage.output_tokens").Int() != 2 {
		t.Fatalf("turn 2 ended as %s", end.Raw)
	}
	select {
	case <-turnDone:
	case <-time.After(30 * time.Second):
		t.Fatal("turn 2 Front POST handler did not finish")
	}

	planMu.Lock()
	gotPlans := len(plans)
	planMu.Unlock()
	if gotPlans != 1 {
		t.Fatalf("expected 1 socketTurnPlan for turn 2, got %d", gotPlans)
	}

	codexMu.Lock()
	gotCodex := append([][]byte(nil), codexBodies...)
	codexMu.Unlock()
	if len(gotCodex) != 3 {
		t.Fatalf("ChatGPT backend saw %d calls, want 3", len(gotCodex))
	}
	if !bytes.Contains(gotCodex[1], []byte("keep-this-for-fallback")) {
		t.Fatalf("turn 2 initial attempt missing original item: %s", gotCodex[1])
	}
	if bytes.Contains(gotCodex[2], []byte("keep-this-for-fallback")) {
		t.Fatalf("turn 2 retry after withoutUnreadable still contained stripped item: %s", gotCodex[2])
	}

	fbMu.Lock()
	gotFB := append([][]byte(nil), fbBodies...)
	fbMu.Unlock()
	if len(gotFB) != 1 {
		t.Fatalf("fallback provider saw %d calls, want 1", len(gotFB))
	}
	if !bytes.Contains(gotFB[0], []byte("keep-this-for-fallback")) || !bytes.Contains(gotFB[0], []byte("again")) {
		t.Fatalf("fallback request lost original plan item after withoutUnreadable: %s", gotFB[0])
	}

	var fbRow *usage.Record
	for _, row := range usage.Load(time.Time{}) {
		if row.ResponseID == "fb-1" {
			r := row
			fbRow = &r
			break
		}
	}
	if fbRow == nil || fbRow.Status != http.StatusOK || fbRow.Provider != "fb" ||
		fbRow.Model != "m" || fbRow.Input != 9 || fbRow.Output != 2 || fbRow.RouteID <= 0 {
		t.Fatalf("unexpected fallback usage row: %+v", fbRow)
	}
}
