package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yetone/magpie/internal/provider"
	"github.com/yetone/magpie/internal/usage"
)

// openaiUp stands in for api.openai.com, reached as the OpenAI
// provider's proxy so its host is OpenAI's own and no other is reached.
// POST /v1/decisions answers each question as OpenAI's Decision does
// (openai-node's Decision: answers in question order, each typed and
// named as asked; usage as the API reference's example gives it): a
// predicate with yes, a choice with choice when it is one of the
// question's values, a score with score; refuse names questions answered
// {"type":"refusal"}. A key other than sk-openai is refused 401, and a
// request not in the API's shape 400, as OpenAI refuses them.
// /v1/chat/completions answers "chat".
type openaiUp struct {
	mu     sync.Mutex
	yes    float64
	choice string
	score  float64
	refuse []string
	hits   []string
	bodies []map[string]any
}

func (u *openaiUp) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	var q map[string]any
	json.Unmarshal(raw, &q)
	u.mu.Lock()
	defer u.mu.Unlock()
	u.hits = append(u.hits, r.Host+r.URL.Path+" "+r.Header.Get("Authorization"))
	u.bodies = append(u.bodies, q)
	w.Header().Set("Content-Type", "application/json")
	if r.Header.Get("Authorization") != "Bearer sk-openai" {
		w.WriteHeader(401)
		io.WriteString(w, `{"error":{"message":"Incorrect API key provided","type":"invalid_request_error","code":"invalid_api_key"}}`)
		return
	}
	switch r.URL.Path {
	case "/v1/chat/completions":
		io.WriteString(w, `{"id":"c","object":"chat.completion","model":"`+q["model"].(string)+`","choices":[{"index":0,"message":{"role":"assistant","content":"chat"},"finish_reason":"stop"}]}`)
		return
	case "/v1/decisions":
	default:
		w.WriteHeader(404)
		io.WriteString(w, `{"error":{"message":"Invalid URL","type":"invalid_request_error"}}`)
		return
	}
	bad := func(msg string) {
		w.WriteHeader(400)
		io.WriteString(w, `{"error":{"message":"`+msg+`","type":"invalid_request_error"}}`)
	}
	for k := range q {
		if k != "model" && k != "input" && k != "questions" {
			bad("Unknown parameter: '" + k + "'.")
			return
		}
	}
	qs, _ := q["questions"].([]any)
	if q["model"] != "gpt-6-luna" || q["input"] == nil || len(qs) == 0 {
		bad("model, input and questions are required")
		return
	}
	var answers []map[string]any
	for _, x := range qs {
		x, _ := x.(map[string]any)
		name, _ := x["name"].(string)
		if slices.Contains(u.refuse, name) {
			answers = append(answers, map[string]any{"type": "refusal", "name": name})
			continue
		}
		switch x["type"] {
		case "predicate":
			answers = append(answers, map[string]any{"type": "predicate", "name": name, "probability": u.yes})
		case "choice":
			cs, _ := x["choices"].([]any)
			if len(cs) < 2 {
				bad("choices must have at least 2 items")
				return
			}
			var ps []map[string]any
			pick := cs[0].(map[string]any)["value"]
			for _, c := range cs {
				if v := c.(map[string]any)["value"]; v == u.choice {
					pick = v
				}
			}
			for _, c := range cs {
				v := c.(map[string]any)["value"]
				p := 0.1 / float64(len(cs)-1)
				if v == pick {
					p = 0.9
				}
				ps = append(ps, map[string]any{"value": v, "probability": p})
			}
			answers = append(answers, map[string]any{"type": "choice", "name": name, "choice": pick, "confidence": 0.86, "probabilities": ps})
		case "score":
			ls, _ := x["levels"].([]any)
			if len(ls) < 2 || len(ls) > 10 {
				bad("levels must have 2 to 10 items")
				return
			}
			var ps []map[string]any
			for i, l := range ls {
				ps = append(ps, map[string]any{"label": l.(map[string]any)["label"], "value": i, "probability": 1 / float64(len(ls))})
			}
			answers = append(answers, map[string]any{"type": "score", "name": name, "score": u.score, "confidence": 0.7, "probabilities": ps})
		default:
			bad("unknown question type")
			return
		}
	}
	json.NewEncoder(w).Encode(map[string]any{"model": "gpt-6-luna", "answers": answers, "usage": map[string]any{
		"input_tokens": 42, "input_tokens_details": map[string]int{"cached_tokens": 0, "cache_write_tokens": 0},
		"output_tokens": 0, "output_tokens_details": map[string]int{"reasoning_tokens": 0}, "total_tokens": 42}})
}

func (u *openaiUp) got() ([]string, []map[string]any) {
	u.mu.Lock()
	defer u.mu.Unlock()
	return slices.Clone(u.hits), slices.Clone(u.bodies)
}

// openaiClassified is ruled's group with an OpenAI API key's model as
// its classifier, the rules given, the effort Auto: the key's provider is
// reached at api.openai.com through up, and a relay's lists gpt-6-luna as
// a chat model of its own.
func openaiClassified(t *testing.T, classifier string, rules ...provider.Rule) (*Server, *openaiUp, *openaiUp) {
	t.Helper()
	s, _, _ := ruled(t)
	decisionsOffForTest(t)
	for _, k := range []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "ALL_PROXY", "all_proxy", "NO_PROXY", "no_proxy"} {
		t.Setenv(k, "")
	}
	up := &openaiUp{yes: 0.1}
	ou := httptest.NewServer(up)
	t.Cleanup(ou.Close)
	if err := provider.Save(provider.Provider{ID: "openai", Name: "OpenAI", Key: "sk-openai", Chat: "http://api.openai.com/v1", Proxy: ou.URL, Models: []string{"gpt-6-luna", "gpt-6-sol"}}); err != nil {
		t.Fatal(err)
	}
	relay := &openaiUp{yes: 0.1}
	ru := httptest.NewServer(http.StripPrefix("/relay", relay))
	t.Cleanup(ru.Close)
	if err := provider.Save(provider.Provider{ID: "relay", Name: "Relay", Key: "sk-openai", Chat: ru.URL + "/relay/v1", Models: []string{"gpt-6-luna"}}); err != nil {
		t.Fatal(err)
	}
	g, _, _ := provider.FindGroup("group/r")
	g.Rules, g.Classifier, g.Effort = rules, classifier, provider.EffortAuto
	if err := provider.SaveGroup(g); err != nil {
		t.Fatal(err)
	}
	return s, up, relay
}

// zyh6036 on X: with an OpenAI API key in magpie, gpt-6-luna as a routing
// rule's classifier was asked through chat completions, never OpenAI's
// Decisions API. It is asked at api.openai.com/v1/decisions on the key,
// as openai-node's client.decisions.create sends a request: the turn an
// input_json part of a user message, magpie's questions typed and named
// in a list (two kinds: whether they are levels, and how much work each
// is; then the intent, the level and the effort). OpenAI's typed answers
// pick the rule and the effort, and the call is the routing classifier's
// own, as Jev's is.
func TestOpenAIDecisionsClassify(t *testing.T) {
	s, up, _ := openaiClassified(t, "openai/gpt-6-luna",
		provider.Rule{Use: "b/big", Intent: "debugging"}, provider.Rule{Use: "a/small", Intent: "renames"})
	up.choice, up.score = "debugging", 2.2
	out, r := postOK(t, s, "s1", chat("why does this crash?", nil, 0, `,"reasoning_effort":"low"`))
	if c := r.Rule.Classified; !strings.Contains(out, "from kb") || c.Intent != "debugging" || c.Error != "" || r.Rule.Pick != "high" {
		t.Fatalf("%s %+v %+v", out, r.Rule, c)
	}
	hits, bodies := up.got()
	if !slices.Equal(hits, []string{"api.openai.com/v1/decisions Bearer sk-openai", "api.openai.com/v1/decisions Bearer sk-openai"}) {
		t.Fatalf("OpenAI asked %q", hits)
	}
	kinds, turn := bodies[0], bodies[1]
	names := func(q map[string]any) (out []string) {
		for _, x := range q["questions"].([]any) {
			x := x.(map[string]any)
			out = append(out, x["type"].(string)+":"+x["name"].(string))
		}
		return out
	}
	if got := names(kinds); !slices.Equal(got, []string{"predicate:levels", "score:work0", "score:work1"}) {
		t.Fatalf("kinds asked %v", got)
	}
	if got := strings.Join(names(turn), ","); got != "score:effort,choice:intent,choice:level" {
		t.Fatalf("turn asked %v", got)
	}
	in, _ := json.Marshal(turn["input"])
	if want := `[{"content":[{"data":{"message":"why does this crash?"},"type":"input_json"}],"role":"user","type":"message"}]`; string(in) != want {
		t.Fatalf("input %s\nwant %s", in, want)
	}
	var intent map[string]any
	for _, x := range turn["questions"].([]any) {
		if x := x.(map[string]any); x["name"] == "intent" {
			intent = x
		}
	}
	cs, _ := json.Marshal(intent["choices"])
	if want := `[{"value":"debugging"},{"description":"The message is none of the other kinds","value":"none of these"},{"value":"renames"}]`; string(cs) != want {
		t.Fatalf("intent choices %s\nwant %s", cs, want)
	}
	if turn["model"] != "gpt-6-luna" || turn["state"] != nil {
		t.Fatalf("sent %v", turn)
	}
	n := 0
	for _, rec := range usage.Load(time.Time{}) {
		if rec.Provider == "openai" {
			if rec.Kind != "routing" || !rec.ByMagpie() || rec.Model != "gpt-6-luna" || rec.Input != 42 {
				t.Fatalf("classifier's record: %+v", rec)
			}
			n++
		}
	}
	if n != 2 {
		t.Fatalf("%d records of the classifier's, want 2", n)
	}
}

func TestOpenAIDecisionsClassifiesWithAListedAlias(t *testing.T) {
	server, upstream, _ := openaiClassified(t, "openai/gpt-6-luna",
		provider.Rule{Use: "b/big", Intent: "debugging"})
	upstream.choice = "debugging"
	if _, changed, err := provider.SetModelID("openai/gpt-6-luna", "luna-classifier"); err != nil || !changed {
		t.Fatalf("rename classifier: changed=%t, err=%v", changed, err)
	}
	out, route := postOK(t, server, "alias", chat("why did the renamed classifier crash?", nil, 0, ""))
	hits, bodies := upstream.got()
	if !slices.Equal(hits, []string{"api.openai.com/v1/decisions Bearer sk-openai"}) ||
		bodies[0]["model"] != "gpt-6-luna" || !strings.Contains(out, "from kb") || route.Rule.Classified.Intent != "debugging" {
		t.Fatalf("classifier alias: upstream=%q, sent=%v, reply=%s", hits, bodies, out)
	}
}

func TestOpenAIDecisionsDoesNotReplaceAChatClassifierGroup(t *testing.T) {
	server, upstream, _ := openaiClassified(t, "openai/gpt-6-luna",
		provider.Rule{Use: "b/big", Intent: "debugging"})
	upstream.choice = "debugging"
	classifiers := provider.Group{ID: "judges", Name: "Judges", Members: []string{"openai/gpt-6-luna"}, Routing: provider.Ordered}
	if err := provider.SaveGroup(classifiers); err != nil {
		t.Fatal(err)
	}
	group, _, _ := provider.FindGroup("group/r")
	group.Classifier = classifiers.Ref()
	if err := provider.SaveGroup(group); err != nil {
		t.Fatal(err)
	}
	postOK(t, server, "group", chat("why did the classifier group crash?", nil, 0, ""))
	hits, _ := upstream.got()
	if !slices.Equal(hits, []string{"api.openai.com/v1/chat/completions Bearer sk-openai"}) {
		t.Fatalf("chat classifier group asked %q", hits)
	}
}

func TestOpenAIDecisionsStopsWhenTheCallerCancels(t *testing.T) {
	server, _, _ := openaiClassified(t, "openai/gpt-6-luna",
		provider.Rule{Use: "b/big", Intent: "debugging"})
	started := make(chan string, 1)
	upstreamCanceled := make(chan struct{})
	release := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		select {
		case started <- r.URL.Path:
		default:
		}
		select {
		case <-r.Context().Done():
			close(upstreamCanceled)
		case <-release:
		}
	}))
	t.Cleanup(upstream.Close)
	judge, err := provider.Find("openai")
	if err != nil {
		t.Fatal(err)
	}
	judge.Proxy = upstream.URL
	if err := provider.Save(*judge); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	request := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/chat/completions",
		strings.NewReader(chat("cancel while the classifier is waiting", nil, 0, "")))
	response := httptest.NewRecorder()
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		server.Handler().ServeHTTP(response, request)
	}()
	t.Cleanup(func() {
		cancel()
		close(release)
		select {
		case <-finished:
		case <-time.After(5 * time.Second):
			t.Error("canceled request did not finish")
		}
	})
	select {
	case path := <-started:
		if path != "/v1/decisions" {
			t.Fatalf("classifier asked %s", path)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("classifier never reached OpenAI")
	}
	cancel()
	select {
	case <-upstreamCanceled:
	case <-time.After(5 * time.Second):
		t.Fatal("canceling the caller did not stop the OpenAI classifier")
	}
	select {
	case <-finished:
		if response.Body.Len() != 0 {
			t.Fatalf("canceled request replied: %d %s", response.Code, response.Body.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("canceled request did not finish")
	}
}

// A question OpenAI declined ({"type":"refusal"}) is no answer: the
// effort it refused is not the lowest, nor an intent "none of these",
// and the route says it declined.
func TestOpenAIDecisionsRefusal(t *testing.T) {
	s, up, _ := openaiClassified(t, "openai/gpt-6-luna", provider.Rule{Use: "b/big", Intent: "debugging"})
	up.choice, up.refuse = "debugging", []string{"effort"}
	_, r := postOK(t, s, "s1", chat("why does this crash?", nil, 0, `,"reasoning_effort":"medium"`))
	if c := r.Rule.Classified; c.Intent != "debugging" || c.Effort != "" || r.Rule.Pick == "low" || c.Error != "" ||
		c.EffortError != "gpt-6-luna declined to say how hard the turn is" {
		t.Fatalf("%+v %+v", r.Rule, c)
	}
	v, err := readJev([]byte(`{"answers":{"effort":{"type":"refusal"},"intent":{"type":"refusal"}}}`), []string{"a", "b"}, false, true, before{})
	if !errors.As(err, new(answerError)) || v.Effort != "" || v.Said != "" || v.Intent != "" ||
		err.Error() != "the decision model declined to say which kind the message is, or declined to say how hard the turn is" {
		t.Fatalf("refusals read as %+v %v", v, err)
	}
}

// zyh6036 on X: with gpt-6-luna on OpenAI's Decisions API as a group's
// classifier, some turns went to the group's first member with the route
// saying only that it said none, while the effort it rated came back.
// The intent it declined is said, the effort it rated holds, and a turn
// after one with an intent keeps that one, as for a classifier that
// couldn't say. Nothing is rested for it.
func TestOpenAIDecisionsIntentRefusalSaysWhy(t *testing.T) {
	s, up, _ := openaiClassified(t, "openai/gpt-6-luna",
		provider.Rule{Use: "b/big", Intent: "debugging"}, provider.Rule{Use: "a/small", Intent: "renames"})
	up.choice, up.score, up.refuse = "debugging", 2.2, []string{"intent"}
	_, r := postOK(t, s, "s1", chat("why does this crash?", nil, 0, `,"reasoning_effort":"low"`))
	c := r.Rule.Classified
	if c == nil || c.Intent != "" || c.Said != "" || c.Effort != "high" || r.Rule.Pick != "high" || r.Rule.N != 0 ||
		c.Error != "gpt-6-luna declined to say which kind the message is" {
		t.Fatalf("declined intent: %+v %+v", r.Rule, c)
	}
	// the next turn says, and the one after declines: it keeps the
	// intent the turn before had
	up.mu.Lock()
	up.refuse = nil
	up.mu.Unlock()
	_, r = postOK(t, s, "s2", chat("why does this crash?", []string{"and this one?"}, 0, `,"reasoning_effort":"low"`))
	if c := r.Rule.Classified; c.Intent != "debugging" || c.Error != "" {
		t.Fatalf("answered: %+v", c)
	}
	up.mu.Lock()
	up.refuse = []string{"intent"}
	up.mu.Unlock()
	_, r = postOK(t, s, "s2", chat("why does this crash?", []string{"and this one?", "now rename it"}, 0, `,"reasoning_effort":"low"`))
	if c := r.Rule.Classified; c.Intent != "debugging" || c.Fallback != "previous" || c.Effort != "high" || r.Rule.Use != "b/big" ||
		!strings.Contains(c.Error, "declined to say which kind") {
		t.Fatalf("declined after an intent: %+v %+v", r.Rule, c)
	}
	classified.Lock()
	rested := len(classified.failed)
	classified.Unlock()
	if rested != 0 {
		t.Fatalf("a declined question rested the classifier: %d", rested)
	}
	// whether the kinds are levels, asked first, declined: the turn says so
	s, up, _ = openaiClassified(t, "openai/gpt-6-luna",
		provider.Rule{Use: "b/big", Intent: "debugging"}, provider.Rule{Use: "a/small", Intent: "renames"})
	up.choice, up.refuse = "debugging", []string{"levels"}
	_, r = postOK(t, s, "s3", chat("why does this crash?", nil, 0, ""))
	if c := r.Rule.Classified; c.Intent != "" || !strings.Contains(c.Error, "gpt-6-luna declined to say whether the group's kinds are levels") {
		t.Fatalf("declined levels: %+v", c)
	}
}

// zyh6036 on X: a chat model as the classifier showed its call every turn
// in the tray's list and on the Routing page, gpt-6-luna on OpenAI's
// Decisions API never did. Each Decisions call is a route of its own,
// kind "routing", on the key it went to, in Recent calls, and its usage
// row names the route.
func TestOpenAIDecisionsCallsShown(t *testing.T) {
	s, up, _ := openaiClassified(t, "openai/gpt-6-luna",
		provider.Rule{Use: "b/big", Intent: "debugging"}, provider.Rule{Use: "a/small", Intent: "renames"})
	up.choice, up.score = "debugging", 2.2
	_, turn := postOK(t, s, "s1", chat("why does this crash?", nil, 0, `,"reasoning_effort":"low"`))
	s.trace.mu.Lock()
	var own []Route
	for _, r := range s.trace.routes {
		if r.ID != turn.ID {
			own = append(own, *r)
		}
	}
	s.trace.mu.Unlock()
	if len(own) != 2 {
		t.Fatalf("%d routes besides the turn's, want the 2 Decisions calls: %+v", len(own), own)
	}
	ids := map[int64]bool{}
	for _, r := range own {
		if r.Kind != "routing" || r.Agent != usage.AgentOf(RouterAgent) || r.Model != "openai/gpt-6-luna" || r.Provider != "openai" ||
			!r.Done || r.Status != 200 || r.Error != "" || r.Tokens != 42 || len(r.Order) != 1 || len(r.Tries) != 1 ||
			r.Order[0].Name != "OpenAI" || r.Tries[0].Status != 200 || r.Tries[0].ID != r.Order[0].ID {
			t.Fatalf("classifier route %+v order %+v tries %+v", r, r.Order, r.Tries)
		}
		ids[r.ID] = true
	}
	n := 0
	for _, c := range s.Recent() {
		if c.Kind == "routing" && ids[c.Route] && c.Model == "openai/gpt-6-luna" && c.Status == 200 && c.Usage.Input == 42 &&
			strings.Contains(c.RequestBody, `"questions"`) {
			n++
		}
	}
	if n != 2 {
		t.Fatalf("%d classifier calls in Recent calls, want 2: %+v", n, s.Recent())
	}
	n = 0
	for _, r := range usage.Load(time.Time{}) {
		if r.Kind == "routing" && ids[r.RouteID] {
			n++
		}
	}
	if n != 2 {
		t.Fatalf("%d classifier usage rows name their route, want 2", n)
	}
	// a call OpenAI turns away is shown too, with why
	s, _, _ = openaiClassified(t, "openai/gpt-6-luna", provider.Rule{Use: "b/big", Intent: "debugging"})
	p, err := provider.Find("openai")
	if err != nil {
		t.Fatal(err)
	}
	p.Key = "sk-wrong"
	if err := provider.Save(*p); err != nil {
		t.Fatal(err)
	}
	postAs(t, s, "s2", chat("why does this crash?", nil, 0, ""))
	var failed *Route
	s.trace.mu.Lock()
	for _, r := range s.trace.routes {
		if r.Kind == "routing" && r.Status == 401 {
			failed = r
		}
	}
	s.trace.mu.Unlock()
	if failed == nil || !strings.Contains(failed.Error, "Incorrect API key") || failed.Tries[0].Status != 401 {
		t.Fatalf("a refused Decisions call isn't shown: %+v", failed)
	}
}

// Only an OpenAI key's gpt-6-luna is asked at the Decisions API: the
// key's other models, and a relay's gpt-6-luna, are asked through chat as
// they were, and gpt-6-luna still holds a conversation.
func TestOpenAIDecisionsOnlyLuna(t *testing.T) {
	s, up, relay := openaiClassified(t, "openai/gpt-6-sol")
	if _, err := s.askClassifier("openai/gpt-6-sol", []string{"feature", "bug"}, before{}, false, "fix this"); err == nil {
		t.Fatal("a chat classifier answering \"chat\" read as an intent")
	}
	if _, err := s.askClassifier("relay/gpt-6-luna", []string{"feature", "bug"}, before{}, false, "fix this"); err == nil {
		t.Fatal("a chat classifier answering \"chat\" read as an intent")
	}
	hits, _ := up.got()
	rhits, _ := relay.got()
	if len(hits) == 0 || slices.ContainsFunc(append(hits, rhits...), func(h string) bool { return strings.Contains(h, "/decisions") }) ||
		len(rhits) == 0 || !strings.HasSuffix(strings.Fields(rhits[0])[0], "/v1/chat/completions") {
		t.Fatalf("OpenAI asked %q, the relay %q", hits, rhits)
	}
	if code, out := postAs(t, s, "c1", `{"model":"openai/gpt-6-luna","messages":[{"role":"user","content":"hi"}]}`); code != 200 || !strings.Contains(out, `"content":"chat"`) {
		t.Fatalf("chat to gpt-6-luna: %d %s", code, out)
	}
	if hits, _ := up.got(); !strings.HasPrefix(hits[len(hits)-1], "api.openai.com/v1/chat/completions ") {
		t.Fatalf("OpenAI asked %q", hits)
	}
}

func TestDecisionAnswersWithRefusals(t *testing.T) {
	intents := []string{"debugging", "refactoring"}
	for _, tc := range []struct {
		name, answers              string
		levels, effort, effortOnly bool
		refused                    bool
		partial                    string
		want                       verdict
	}{
		{name: "all refused", answers: `{"intent":{"type":"refusal"},"effort":{"type":"refusal"}}`, effort: true, refused: true},
		{name: "effort only refused", answers: `{"effort":{"type":"refusal"}}`, effort: true, effortOnly: true, refused: true},
		{name: "selected level refused", answers: `{"level":{"type":"refusal"},"intent":{"type":"choice","choice":"debugging"}}`, levels: true, refused: true},
		{name: "effort kept", partial: "intent", answers: `{"intent":{"type":"refusal"},"effort":{"type":"score","score":1}}`, effort: true, want: verdict{Effort: "medium", Score: 1}},
		{name: "intent kept", partial: "effort", answers: `{"intent":{"type":"choice","choice":"debugging"},"effort":{"type":"refusal"}}`, effort: true, want: verdict{Topic: true, Intent: "debugging", Said: "debugging"}},
		{name: "no match kept", partial: "effort", answers: `{"intent":{"type":"choice","choice":"none of these"},"effort":{"type":"refusal"}}`, effort: true, want: verdict{Topic: true, Said: noIntent}},
		{name: "missing intent", answers: `{}`, refused: true},
		{name: "unknown choice kept", answers: `{"intent":{"type":"choice","choice":"something else"}}`, want: verdict{Topic: true, Said: "something else"}},
		{name: "unused refusal ignored", answers: `{"effort":{"type":"refusal"}}`, effortOnly: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requested := intents
			if tc.effortOnly {
				requested = nil
			}
			got, err := readJev([]byte(`{"answers":`+tc.answers+`}`), requested, tc.levels, tc.effort, before{})
			if got != tc.want || tc.refused && !errors.As(err, new(answerError)) ||
				tc.partial == "intent" && !errors.As(err, new(intentFailed)) ||
				tc.partial == "effort" && !errors.As(err, new(effortFailed)) ||
				!tc.refused && tc.partial == "" && err != nil {
				t.Fatalf("verdict=%+v err=%v, want %+v refused=%t", got, err, tc.want, tc.refused)
			}
		})
	}
}
