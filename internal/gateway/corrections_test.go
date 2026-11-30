package gateway

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yetone/magpie/internal/access"
	"github.com/yetone/magpie/internal/provider"
)

// A message says the reply before went wrong in each language magpie
// speaks, or asks the same again; a new ask that only mentions an old
// failure, a "go on" said twice, a "no problem" and a "different file"
// don't.
func TestCorrects(t *testing.T) {
	before := "make the parser tests pass please"
	for _, s := range []string{
		"still failing", "That didn’t work", "it doesn't work", "no, use the other config", "Nope.", "wrong file",
		"same error as before", "you missed the second case", "Try again",
		"还是不行", "不对，应该用 v2", "又报错了", "还是一样的问题", "不是这样的",
		"還是不行", "錯了", "沒解決",
		"まだ動かない", "違います、そっちじゃない", "同じエラーが出ます",
		"Funktioniert immer noch nicht", "das ist falsch", "Nein, die andere Datei",
		before, "  Make the parser   tests pass please ",
	} {
		if !corrects(s, before) {
			t.Errorf("%q: not a correction", s)
		}
	}
	long := "Now add a cache to the lexer as well, keyed by file. " + strings.Repeat("Keep it small. ", 12) + "The old one didn't work because of the key."
	for _, s := range []string{
		"", "go on", "thanks, now add docs", "no problem, now the lexer", "notes for the release", "nowhere near done, keep going",
		"继续", "好的，下一步", "看一下别的文件", "違うファイルも見てください", "danke, weiter", long,
	} {
		if corrects(s, before) {
			t.Errorf("%q: a correction", s)
		}
	}
	if corrects("go on", "go on") {
		t.Error(`"go on" twice is asked again`)
	}
}

// Each member's turns of the week and how many were corrected, the most
// answered first; another group's, and those before the week, left out;
// read again from the file after a restart.
func TestGroupCorrections(t *testing.T) {
	fresh(t)
	corrections.forget()
	now := time.Date(2026, 11, 30, 10, 0, 0, 0, time.Local)
	noteTurn("g", "a/small", true, now.Add(-storeWeek-time.Minute)) // before the week
	for i, c := range []struct {
		m    string
		corr bool
	}{{"b/big", false}, {"a/small", true}, {"a/small", false}, {"a/small", true}, {"b/big", true}} {
		noteTurn("g", c.m, c.corr, now.Add(time.Duration(i-5)*time.Minute))
	}
	noteTurn("other", "b/big", true, now)
	noteTurn("g", "", true, now) // no member known: nothing
	want := []Corrected{{Member: "a/small", Turns: 3, Corrected: 2}, {Member: "b/big", Turns: 2, Corrected: 1}}
	if got := GroupCorrections("g", now); !slices.Equal(got, want) {
		t.Fatalf("%+v, want %+v", got, want)
	}
	if got := GroupCorrections("none", now); got != nil {
		t.Fatalf("a group with no turns: %+v", got)
	}
	corrections.forget()
	if got := GroupCorrections("g", now); !slices.Equal(got, want) {
		t.Fatalf("after a restart: %+v", got)
	}
	if b, err := os.ReadFile(filepath.Join(HistoryDir(), correctionsFile)); err != nil || !strings.Contains(string(b), `"m":"a/small","c":true`) {
		t.Fatalf("%s %v", b, err)
	}
}

// Through the gateway: as each turn begins, the member that answered the
// one before is counted, corrected when the new message says so; a retry
// of a turn's first request is the same turn, counted once, and a turn
// with nothing before it counts nobody.
func TestRuleNotesCorrections(t *testing.T) {
	s, c, now, _ := smartRuled(t, "")
	corrections.forget()
	said := []string{"rename the helper in parser.go"}
	turn := func(answer, from string) {
		t.Helper()
		c.set(answer, 0)
		out, _ := postOK(t, s, "cc", chat(said[0], said[1:], 0, ""))
		if !strings.Contains(out, "from "+from) {
			t.Fatalf("%q: %s, want from %s", said[len(said)-1], out, from)
		}
	}
	turn("2", "ka") // easy: a/small
	if got := GroupCorrections("r", now()); got != nil {
		t.Fatalf("the first turn: %+v", got)
	}
	said = append(said, "还是不行，测试还在报错")
	turn("1", "kb") // the correction is hard: b/big
	turn("1", "kb") // the agent sent it again
	said = append(said, "thanks, now add a doc comment")
	turn("2", "kb") // stays where the cache is
	want := []Corrected{{Member: "a/small", Turns: 1, Corrected: 1}, {Member: "b/big", Turns: 1}}
	if got := GroupCorrections("r", now()); !slices.Equal(got, want) {
		t.Fatalf("%+v, want %+v", got, want)
	}
	if n := len(corrections.week("r", now())); n != 2 {
		t.Fatalf("%d turns", n)
	}
}

func TestConcurrentTurnRetriesCountOneCorrection(t *testing.T) {
	_, _, now, _ := smartRuled(t, "")
	corrections.forget()
	group, members, _ := provider.FindGroup("group/r")
	user := func(text string) Message {
		return Message{Role: "user", Parts: []Part{{Kind: Text, Text: text}}}
	}
	const key = "concurrent-correction-test"
	first := user("rename the helper in parser.go")
	ruleFor(key, group, members, &Request{Messages: []Message{first}}, "claude", nil, "")
	ruleAnswered(key, Usage{Input: 32}, 0, candidate{model: "small", rest: "a"})

	entered, proceed := make(chan struct{}, 2), make(chan struct{})
	returned := make(chan struct{}, 2)
	ask := func(access.Identity, string, []string, before, bool, string) (verdict, error) {
		entered <- struct{}{}
		<-proceed
		return verdict{Intent: provider.IntentHard}, nil
	}
	var workers sync.WaitGroup
	for range 2 {
		workers.Go(func() {
			req := &Request{Messages: []Message{first, {Role: "assistant"}, user("still failing")}}
			ruleFor(key, group, members, req, "claude", ask, "")
			returned <- struct{}{}
		})
	}
	for range 2 {
		select {
		case <-entered:
		case <-returned:
			close(proceed)
			workers.Wait()
			t.Fatal("a retry did not reach the classifier")
		}
	}
	close(proceed)
	workers.Wait()

	want := []Corrected{{Member: "a/small", Turns: 1, Corrected: 1}}
	if got := GroupCorrections("r", now()); !slices.Equal(got, want) {
		t.Fatalf("concurrent retry corrections = %+v, want %+v", got, want)
	}
}

func TestTurnRulesExpiryAllowsLowerTurnReuseAndDropsStaleAnswer(t *testing.T) {
	_, _, now, wait := smartRuled(t, "")
	corrections.forget()
	group, members, _ := provider.FindGroup("group/r")
	user := func(text string) Message {
		return Message{Role: "user", Parts: []Part{{Kind: Text, Text: text}}}
	}
	askIntent := func(intent string) classifier {
		return func(access.Identity, string, []string, before, bool, string) (verdict, error) {
			return verdict{Intent: intent}, nil
		}
	}
	const key = "expiry-lower-turn-reuse"
	t.Cleanup(func() {
		turnRules.Lock()
		delete(turnRules.m, key)
		turnRules.Unlock()
	})
	var five []Message
	for _, w := range []string{"t1", "t2", "t3", "t4", "t5"} {
		if len(five) > 0 {
			five = append(five, Message{Role: "assistant"})
		}
		five = append(five, user(w))
	}
	ruleFor(key, group, members, &Request{Messages: five}, "claude", askIntent(provider.IntentHard), "")
	ruleAnswered(key, Usage{Input: 120_000}, 0, candidate{model: "big", rest: "b"})

	// Past stickKeep, the expired entry must not block a fresh turn 1 or carry stale input/by.
	wait(stickKeep + time.Minute)
	freshTurn1 := []Message{user("t1")}
	h1 := ruleFor(key, group, members, &Request{Messages: freshTurn1}, "claude", askIntent(provider.IntentEasy), "")
	if h1.Use != "a/small" || h1.Tokens >= 1000 {
		t.Fatalf("post-expiry turn 1 = %+v, want a/small without stale input floor", h1)
	}
	within1 := &Request{Messages: []Message{
		user("t1"),
		{Role: "assistant", Parts: []Part{{Kind: ToolCall, ID: "c1", Name: "bash"}}},
		{Role: "user", Parts: []Part{{Kind: ToolResult, CallID: "c1", Text: "ok"}}},
	}}
	hw := ruleFor(key, group, members, within1, "claude", nil, "")
	if !hw.Held || hw.Waits || hw.Use != "a/small" {
		t.Fatalf("post-expiry within turn 1 = %+v, want Held on a/small", hw)
	}
	ruleAnswered(key, Usage{Input: 64}, 0, candidate{model: "small", rest: "a"})
	freshTurn2 := &Request{Messages: []Message{user("t1"), {Role: "assistant"}, user("still failing")}}
	ruleFor(key, group, members, freshTurn2, "claude", askIntent(provider.IntentHard), "")
	want := []Corrected{{Member: "a/small", Turns: 1, Corrected: 1}}
	if got := GroupCorrections("r", now()); !slices.Equal(got, want) {
		t.Fatalf("post-expiry corrections = %+v, want %+v", got, want)
	}
}

func TestTurnRulesExpiryOnHigherTurnDropsStaleState(t *testing.T) {
	_, _, now, wait := smartRuled(t, "")
	corrections.forget()
	group, members, _ := provider.FindGroup("group/r")
	user := func(text string) Message {
		return Message{Role: "user", Parts: []Part{{Kind: Text, Text: text}}}
	}
	askEasy := func(access.Identity, string, []string, before, bool, string) (verdict, error) {
		return verdict{Intent: provider.IntentEasy}, nil
	}
	const key = "expiry-higher-turn-clean"
	t.Cleanup(func() {
		turnRules.Lock()
		delete(turnRules.m, key)
		turnRules.Unlock()
	})
	ruleFor(key, group, members, &Request{Messages: []Message{user("t1")}}, "claude", askEasy, "")
	ruleAnswered(key, Usage{Input: 120_000}, 0, candidate{model: "small", rest: "a"})

	wait(stickKeep + time.Minute)
	ruleFor(key, group, members, &Request{Messages: []Message{user("t1"), {Role: "assistant"}, user("still failing")}}, "claude", askEasy, "")
	turnRules.Lock()
	cur := turnRules.m[key]
	turnRules.Unlock()
	if cur.input != 0 || cur.by.model != "" {
		t.Fatalf("expired higher-turn state leaked: input=%d by=%+v", cur.input, cur.by)
	}
	if got := GroupCorrections("r", now()); got != nil {
		t.Fatalf("expired transition recorded correction: %+v", got)
	}
}

func TestTurnRulesExpiryDoesNotReviveStateWhenToolRoundOutgrows(t *testing.T) {
	_, _, _, wait := smartRuled(t, "")
	group, members, _ := provider.FindGroup("group/r")
	group.Rules = []provider.Rule{{Use: "b/big", Tokens: 50_000}}
	const key = "expiry-outgrown-tool-round"
	t.Cleanup(func() {
		turnRules.Lock()
		delete(turnRules.m, key)
		turnRules.Unlock()
	})
	first := Message{Role: "user", Parts: []Part{{Kind: Text, Text: "read the file"}}}
	ruleFor(key, group, members, &Request{Messages: []Message{first}}, "claude", nil, "")
	ruleAnswered(key, Usage{Input: 120_000}, 0, candidate{model: "small", rest: "a"})

	wait(stickKeep + time.Minute)
	toolRound := &Request{Messages: []Message{
		first,
		{Role: "assistant", Parts: []Part{{Kind: ToolCall, ID: "read", Name: "read"}}},
		{Role: "user", Parts: []Part{{Kind: ToolResult, CallID: "read", Text: long(68_000)}}},
	}}
	hit := ruleFor(key, group, members, toolRound, "claude", nil, "")
	if !hit.Grown || hit.Use != "b/big" {
		t.Fatalf("large tool round after expiry = %+v, want larger member", hit)
	}
	turnRules.Lock()
	cur := turnRules.m[key]
	turnRules.Unlock()
	if cur.input != 0 || cur.by.model != "" || !cur.answered.IsZero() {
		t.Fatalf("outgrown tool round revived expired answer: %+v", cur)
	}
}

func TestOutgrownToolRoundDoesNotRegressNewerTurn(t *testing.T) {
	_, _, now, _ := smartRuled(t, "")
	corrections.forget()
	group, members, _ := provider.FindGroup("group/r")
	group.Rules = []provider.Rule{
		{Use: "b/big", Tokens: 50_000},
		{Use: "b/big", Intent: provider.IntentHard},
		{Use: "a/small", Intent: provider.IntentEasy},
	}
	const key = "outgrown-does-not-regress-newer-turn"
	t.Cleanup(func() {
		turnRules.Lock()
		delete(turnRules.m, key)
		turnRules.Unlock()
	})
	user := func(text string) Message {
		return Message{Role: "user", Parts: []Part{{Kind: Text, Text: text}}}
	}
	askIntent := func(intent string) classifier {
		return func(access.Identity, string, []string, before, bool, string) (verdict, error) {
			return verdict{Intent: intent}, nil
		}
	}
	first := user("inspect parser.go")
	ruleFor(key, group, members, &Request{Messages: []Message{first}}, "claude", askIntent(provider.IntentEasy), "")
	ruleAnswered(key, Usage{Input: 100}, 0, candidate{model: "small", rest: "a"})

	turn2 := &Request{Messages: []Message{first, {Role: "assistant"}, user("still failing")}}
	h2 := ruleFor(key, group, members, turn2, "claude", askIntent(provider.IntentHard), "")
	if h2.Use != "b/big" || h2.N != 2 {
		t.Fatalf("turn 2 = %+v, want b/big on rule 2", h2)
	}
	ruleAnswered(key, Usage{Input: 40_000}, 0, candidate{model: "big", rest: "b"})

	staleTurn1 := &Request{Messages: []Message{
		first,
		{Role: "assistant", Parts: []Part{{Kind: ToolCall, ID: "r1", Name: "read"}}},
		{Role: "user", Parts: []Part{{Kind: ToolResult, CallID: "r1", Text: long(68_000)}}},
	}}
	hg := ruleFor(key, group, members, staleTurn1, "claude", nil, "")
	if !hg.Grown || hg.Use != "b/big" {
		t.Fatalf("stale outgrown turn 1 = %+v, want Grown on b/big", hg)
	}

	turnRules.Lock()
	cur := turnRules.m[key]
	turnRules.Unlock()
	if cur.turn != 2 || cur.use != "b/big" || cur.n != 2 || cur.input != 40_000 || cur.by.model != "big" {
		t.Fatalf("stale outgrown turn 1 clobbered turn 2: %+v", cur)
	}

	within2 := &Request{Messages: []Message{
		first,
		{Role: "assistant"},
		user("still failing"),
		{Role: "assistant", Parts: []Part{{Kind: ToolCall, ID: "r2", Name: "read"}}},
		{Role: "user", Parts: []Part{{Kind: ToolResult, CallID: "r2", Text: "ok"}}},
	}}
	hw2 := ruleFor(key, group, members, within2, "claude", nil, "")
	if !hw2.Held || hw2.Waits || hw2.Use != "b/big" || hw2.N != 2 {
		t.Fatalf("within turn 2 after stale turn 1 = %+v, want Held on b/big rule 2", hw2)
	}

	ruleFor(key, group, members, turn2, "claude", askIntent(provider.IntentHard), "")
	want := []Corrected{{Member: "a/small", Turns: 1, Corrected: 1}}
	if got := GroupCorrections("r", now()); !slices.Equal(got, want) {
		t.Fatalf("turn 2 retry corrections after stale outgrown = %+v, want %+v", got, want)
	}
}

func pauseNextWithinRule(t *testing.T) (<-chan struct{}, func()) {
	t.Helper()
	enter := make(chan struct{}, 1)
	proceed := make(chan struct{})
	var armed atomic.Bool
	var once sync.Once
	old := ruleMemberContexts
	ruleMemberContexts = func(ms []provider.Member) map[string]int {
		if armed.CompareAndSwap(false, true) {
			enter <- struct{}{}
			<-proceed
		}
		return old(ms)
	}
	release := func() { once.Do(func() { close(proceed) }) }
	t.Cleanup(func() {
		release()
		ruleMemberContexts = old
	})
	return enter, release
}

func TestSameTurnTransitionsDoNotClobberNewerTurn(t *testing.T) {
	fail := "error[E0308]: mismatched types at /tmp/a/src/lib.rs:12"
	user := func(text string) Message {
		return Message{Role: "user", Parts: []Part{{Kind: Text, Text: text}}}
	}
	askIntent := func(intent string) classifier {
		return func(access.Identity, string, []string, before, bool, string) (verdict, error) {
			return verdict{Intent: intent}, nil
		}
	}
	for _, mode := range []string{"outgrown", "stepUp", "stepDown"} {
		t.Run(mode, func(t *testing.T) {
			_, _, now, _ := smartRuled(t, "")
			corrections.forget()
			group, members, _ := provider.FindGroup("group/r")
			key := "same-turn-newer-" + mode
			t.Cleanup(func() {
				turnRules.Lock()
				delete(turnRules.m, key)
				turnRules.Unlock()
			})
			var first Message
			var withinReq *Request
			var wantTurn2N int
			var wantTurn2Input int
			var wantCorrected string
			switch mode {
			case "outgrown":
				group.Rules = []provider.Rule{
					{Use: "b/big", Tokens: 50_000},
					{Use: "b/big", Intent: provider.IntentHard},
					{Use: "a/small", Intent: provider.IntentEasy},
				}
				first = user("inspect parser.go")
				ruleFor(key, group, members, &Request{Messages: []Message{first}}, "claude", askIntent(provider.IntentEasy), "")
				ruleAnswered(key, Usage{Input: 100}, 0, candidate{model: "small", rest: "a"})
				withinReq = &Request{Messages: []Message{
					first,
					{Role: "assistant", Parts: []Part{{Kind: ToolCall, ID: "r1", Name: "read"}}},
					{Role: "user", Parts: []Part{{Kind: ToolResult, CallID: "r1", Text: long(68_000)}}},
				}}
				wantTurn2N, wantTurn2Input, wantCorrected = 2, 40_000, "a/small"
			case "stepUp":
				first = user("fix the build")
				ruleFor(key, group, members, &Request{Messages: []Message{first}}, "claude", askIntent(provider.IntentEasy), "")
				ruleAnswered(key, Usage{Input: 100}, 0, candidate{model: "small", rest: "a"})
				withinReq = stepReq(bashCall("cargo build", fail), bashCall("cargo build", fail))
				wantTurn2N, wantTurn2Input, wantCorrected = 1, 40_000, "a/small"
			case "stepDown":
				priceSmall(t)
				first = user("fix the build")
				ruleFor(key, group, members, &Request{Messages: []Message{first}}, "claude", askIntent(provider.IntentHard), "")
				ruleAnswered(key, Usage{Input: 40_000}, 0, candidate{model: "big", rest: "b"})
				withinReq = stepReq(
					bashCall("cat parser.go", "package parser"),
					bashCall("sed -i 's/Parse/parse/' parser.go", ""),
					bashCall("go build ./...", ""),
				)
				wantTurn2N, wantTurn2Input, wantCorrected = 1, 50_000, "b/big"
			}

			entered, release := pauseNextWithinRule(t)
			done := make(chan *RuleHit, 1)
			var wg sync.WaitGroup
			defer func() {
				release()
				wg.Wait()
			}()
			wg.Go(func() {
				done <- ruleFor(key, group, members, withinReq, "claude", nil, "")
			})
			select {
			case <-entered:
			case h := <-done:
				t.Fatalf("%s did not pause before lock: %+v", mode, h)
			}

			turn2 := &Request{Messages: []Message{first, {Role: "assistant"}, user("still failing")}}
			ruleFor(key, group, members, turn2, "claude", askIntent(provider.IntentHard), "")
			ruleAnswered(key, Usage{Input: wantTurn2Input}, 0, candidate{model: "big", rest: "b"})

			release()
			hit := <-done
			wg.Wait()
			switch mode {
			case "outgrown":
				if !hit.Grown || hit.Use != "b/big" {
					t.Fatalf("outgrown hit = %+v, want Grown on b/big", hit)
				}
			case "stepUp":
				if hit.Step == nil || hit.Use != "b/big" {
					t.Fatalf("stepUp hit = %+v, want Step on b/big", hit)
				}
			case "stepDown":
				if hit.Down == nil || hit.Use != "a/small" {
					t.Fatalf("stepDown hit = %+v, want Down on a/small", hit)
				}
			}

			turnRules.Lock()
			cur := turnRules.m[key]
			turnRules.Unlock()
			if cur.turn != 2 || cur.use != "b/big" || cur.n != wantTurn2N || cur.input != wantTurn2Input || cur.by.model != "big" || cur.step != nil || cur.down != nil || cur.ruleIntent != "" {
				t.Fatalf("%s clobbered concurrent turn 2: %+v", mode, cur)
			}

			ruleFor(key, group, members, turn2, "claude", askIntent(provider.IntentHard), "")
			want := []Corrected{{Member: wantCorrected, Turns: 1, Corrected: 1}}
			if got := GroupCorrections("r", now()); !slices.Equal(got, want) {
				t.Fatalf("%s retry corrections = %+v, want %+v", mode, got, want)
			}
		})
	}
}

func TestSameTurnTransitionsPreserveConcurrentRuleAnswered(t *testing.T) {
	fail := "error[E0308]: mismatched types at /tmp/a/src/lib.rs:12"
	user := func(text string) Message {
		return Message{Role: "user", Parts: []Part{{Kind: Text, Text: text}}}
	}
	askIntent := func(intent string) classifier {
		return func(access.Identity, string, []string, before, bool, string) (verdict, error) {
			return verdict{Intent: intent}, nil
		}
	}
	for _, mode := range []string{"outgrown", "stepUp", "stepDown"} {
		t.Run(mode, func(t *testing.T) {
			_, _, now, wait := smartRuled(t, "")
			group, members, _ := provider.FindGroup("group/r")
			key := "same-turn-answered-" + mode
			t.Cleanup(func() {
				turnRules.Lock()
				delete(turnRules.m, key)
				turnRules.Unlock()
			})
			var withinReq *Request
			var freshCand candidate
			var wantUse string
			var wantN int
			var wantRuleIntent string
			switch mode {
			case "outgrown":
				group.Rules = []provider.Rule{
					{Use: "b/big", Tokens: 50_000},
					{Use: "b/big", Intent: provider.IntentHard},
					{Use: "a/small", Intent: provider.IntentEasy},
				}
				first := user("inspect parser.go")
				ruleFor(key, group, members, &Request{Messages: []Message{first}}, "claude", askIntent(provider.IntentEasy), "")
				ruleAnswered(key, Usage{Input: 100}, 0, candidate{model: "small", rest: "a"})
				withinReq = &Request{Messages: []Message{
					first,
					{Role: "assistant", Parts: []Part{{Kind: ToolCall, ID: "r1", Name: "read"}}},
					{Role: "user", Parts: []Part{{Kind: ToolResult, CallID: "r1", Text: long(68_000)}}},
				}}
				freshCand = candidate{model: "small", effort: "high", rest: "a"}
				wantUse, wantN, wantRuleIntent = "b/big", 1, ""
			case "stepUp":
				first := user("fix the build")
				ruleFor(key, group, members, &Request{Messages: []Message{first}}, "claude", askIntent(provider.IntentEasy), "")
				ruleAnswered(key, Usage{Input: 100}, 0, candidate{model: "small", rest: "a"})
				withinReq = stepReq(bashCall("cargo build", fail), bashCall("cargo build", fail))
				freshCand = candidate{model: "small", effort: "high", rest: "a"}
				wantUse, wantN, wantRuleIntent = "b/big", 1, provider.IntentHard
			case "stepDown":
				priceSmall(t)
				first := user("fix the build")
				ruleFor(key, group, members, &Request{Messages: []Message{first}}, "claude", askIntent(provider.IntentHard), "")
				ruleAnswered(key, Usage{Input: 40_000}, 0, candidate{model: "big", rest: "b"})
				withinReq = stepReq(
					bashCall("cat parser.go", "package parser"),
					bashCall("sed -i 's/Parse/parse/' parser.go", ""),
					bashCall("go build ./...", ""),
				)
				freshCand = candidate{model: "big", effort: "high", rest: "b"}
				wantUse, wantN, wantRuleIntent = "a/small", 2, provider.IntentEasy
			}

			entered, release := pauseNextWithinRule(t)
			done := make(chan *RuleHit, 1)
			var wg sync.WaitGroup
			defer func() {
				release()
				wg.Wait()
			}()
			wg.Go(func() {
				done <- ruleFor(key, group, members, withinReq, "claude", nil, "")
			})
			select {
			case <-entered:
			case h := <-done:
				t.Fatalf("%s did not pause before lock: %+v", mode, h)
			}

			wait(30 * time.Second)
			answeredAt := now()
			ruleAnswered(key, Usage{Input: 5_000, CacheRead: 42_000, CacheWrite: 8_000, CacheWrite1h: 8_000}, 15*time.Minute, freshCand)

			release()
			hit := <-done
			wg.Wait()
			if hit.Use != wantUse || hit.N != wantN {
				t.Fatalf("%s hit = %+v, want %s rule %d", mode, hit, wantUse, wantN)
			}

			turnRules.Lock()
			cur := turnRules.m[key]
			turnRules.Unlock()
			if cur.turn != 1 || cur.use != wantUse || cur.n != wantN || cur.ruleIntent != wantRuleIntent {
				t.Fatalf("%s transition state = %+v, want turn 1 %s rule %d intent %q", mode, cur, wantUse, wantN, wantRuleIntent)
			}
			if mode == "stepUp" && cur.step == nil {
				t.Fatalf("stepUp did not record step: %+v", cur)
			}
			if mode == "stepDown" && cur.down == nil {
				t.Fatalf("stepDown did not record down: %+v", cur)
			}
			if cur.input != 55_000 || !cur.answered.Equal(answeredAt) || cur.at.Before(answeredAt) || cur.hour.tokens != 50_000 || !cur.hour.at.Equal(answeredAt) || cur.cold != 15*time.Minute || cur.by.model != freshCand.model || cur.by.effort != freshCand.effort || cur.by.rest != freshCand.rest || cur.by.before == nil {
				t.Fatalf("%s clobbered concurrent ruleAnswered or rewound at: %+v", mode, cur)
			}
		})
	}
}

func TestSameTurnStepDownDoesNotOverwriteConcurrentStepUp(t *testing.T) {
	smartRuled(t, "")
	priceSmall(t)
	group, members, _ := provider.FindGroup("group/r")
	const key = "same-turn-stepdown-vs-stepup"
	t.Cleanup(func() {
		turnRules.Lock()
		delete(turnRules.m, key)
		turnRules.Unlock()
	})
	askHard := func(access.Identity, string, []string, before, bool, string) (verdict, error) {
		return verdict{Intent: provider.IntentHard}, nil
	}
	first := Message{Role: "user", Parts: []Part{{Kind: Text, Text: "fix the build"}}}
	ruleFor(key, group, members, &Request{Messages: []Message{first}}, "claude", askHard, "")
	ruleAnswered(key, Usage{Input: 40_000}, 0, candidate{model: "big", rest: "b"})

	settledReq := stepReq(
		bashCall("cat parser.go", "package parser"),
		bashCall("sed -i 's/Parse/parse/' parser.go", ""),
		bashCall("go build ./...", ""),
	)
	fail := "error[E0308]: mismatched types at /tmp/a/src/lib.rs:12"
	stuckReq := stepReq(bashCall("cargo build", fail), bashCall("cargo build", fail))

	entered, release := pauseNextWithinRule(t)
	done := make(chan *RuleHit, 1)
	var wg sync.WaitGroup
	defer func() {
		release()
		wg.Wait()
	}()
	wg.Go(func() {
		done <- ruleFor(key, group, members, settledReq, "claude", nil, "")
	})
	select {
	case <-entered:
	case h := <-done:
		t.Fatalf("stepDown did not pause before lock: %+v", h)
	}

	hDown := ruleFor(key, group, members, settledReq, "claude", nil, "")
	if hDown.Down == nil || hDown.Use != "a/small" {
		t.Fatalf("concurrent stepDown = %+v, want Down on a/small", hDown)
	}
	hUp := ruleFor(key, group, members, stuckReq, "claude", nil, "")
	if hUp.Step == nil || hUp.Down == nil || hUp.Use != "b/big" {
		t.Fatalf("concurrent stepUp = %+v, want Step and Down on b/big", hUp)
	}

	release()
	hit := <-done
	wg.Wait()
	if hit.Down == nil || hit.Use != "a/small" {
		t.Fatalf("stale stepDown hit = %+v, want Down on a/small", hit)
	}

	turnRules.Lock()
	cur := turnRules.m[key]
	turnRules.Unlock()
	if cur.turn != 1 || cur.use != "b/big" || cur.n != 1 || cur.ruleIntent != provider.IntentHard || cur.step == nil || cur.down == nil {
		t.Fatalf("stale stepDown overwrote concurrent stepUp: %+v", cur)
	}
}

func TestOutgrownToolRoundPersistsAfterRuleEdit(t *testing.T) {
	user := func(text string) Message {
		return Message{Role: "user", Parts: []Part{{Kind: Text, Text: text}}}
	}
	askIntent := func(intent string) classifier {
		return func(access.Identity, string, []string, before, bool, string) (verdict, error) {
			return verdict{Intent: intent}, nil
		}
	}
	for _, tc := range []struct {
		name       string
		startRule  provider.Rule
		startInt   string
		afterMems  []string
		afterRules []provider.Rule
		roundToks  int
		wantUse    string
	}{
		{
			name:       "removed_member_unknown_context",
			startRule:  provider.Rule{Use: "c/cls", Intent: provider.IntentEasy},
			startInt:   provider.IntentEasy,
			afterMems:  []string{"a/small", "b/big"},
			afterRules: []provider.Rule{{Use: "b/big", Tokens: 50_000}},
			roundToks:  68_000,
			wantUse:    "b/big",
		},
		{
			name:       "replaced_by_smaller_window_rule",
			startRule:  provider.Rule{Use: "b/big", Intent: provider.IntentHard},
			startInt:   provider.IntentHard,
			afterMems:  []string{"c/cls", "a/small", "b/big"},
			afterRules: []provider.Rule{{Use: "a/small", Tokens: 30_000}},
			roundToks:  32_000,
			wantUse:    "a/small",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			smartRuled(t, "")
			g, _, _ := provider.FindGroup("group/r")
			g.Members = []string{"c/cls", "a/small", "b/big"}
			if err := provider.SaveGroup(g); err != nil {
				t.Fatal(err)
			}
			group, members, _ := provider.FindGroup("group/r")
			group.Rules = []provider.Rule{tc.startRule}
			key := "outgrown-rule-edit-" + tc.name
			t.Cleanup(func() {
				turnRules.Lock()
				delete(turnRules.m, key)
				turnRules.Unlock()
			})
			first := user("inspect parser.go")
			h1 := ruleFor(key, group, members, &Request{Messages: []Message{first}}, "claude", askIntent(tc.startInt), "")
			if h1.Use != tc.startRule.Use || h1.N != 1 {
				t.Fatalf("turn 1 = %+v, want %s rule 1", h1, tc.startRule.Use)
			}

			g.Members = tc.afterMems
			if err := provider.SaveGroup(g); err != nil {
				t.Fatal(err)
			}
			group, members, _ = provider.FindGroup("group/r")
			group.Rules = tc.afterRules

			round1 := &Request{Messages: []Message{
				first,
				{Role: "assistant", Parts: []Part{{Kind: ToolCall, ID: "r1", Name: "read"}}},
				{Role: "user", Parts: []Part{{Kind: ToolResult, CallID: "r1", Text: long(tc.roundToks)}}},
			}}
			hg := ruleFor(key, group, members, round1, "claude", nil, "")
			if !hg.Grown || hg.Use != tc.wantUse || hg.N != 1 {
				t.Fatalf("outgrown after rule edit = %+v, want Grown on %s rule 1", hg, tc.wantUse)
			}

			turnRules.Lock()
			cur := turnRules.m[key]
			turnRules.Unlock()
			if cur.turn != 1 || cur.use != tc.wantUse || cur.n != 1 {
				t.Fatalf("outgrown after rule edit did not persist: %+v", cur)
			}

			round2 := &Request{Messages: append(slices.Clone(round1.Messages),
				Message{Role: "assistant", Parts: []Part{{Kind: ToolCall, ID: "r2", Name: "read"}}},
				Message{Role: "user", Parts: []Part{{Kind: ToolResult, CallID: "r2", Text: "ok"}}},
			)}
			h2 := ruleFor(key, group, members, round2, "claude", nil, "")
			if !h2.Held || h2.Grown || h2.Waits || h2.Use != tc.wantUse || h2.N != 1 {
				t.Fatalf("round 2 after rule edit outgrown = %+v, want Held on %s rule 1", h2, tc.wantUse)
			}
		})
	}
}

func TestOutgrownToolRoundDoesNotClobberFittingConcurrentStepUp(t *testing.T) {
	smartRuled(t, "")
	g, _, _ := provider.FindGroup("group/r")
	g.Members = []string{"c/cls", "a/small", "b/big"}
	if err := provider.SaveGroup(g); err != nil {
		t.Fatal(err)
	}
	group, members, _ := provider.FindGroup("group/r")
	group.Rules = []provider.Rule{
		{Use: "b/big", Tokens: 30_000},
		{Use: "a/small", Intent: provider.IntentHard},
		{Use: "c/cls", Intent: provider.IntentEasy},
	}
	const key = "outgrown-vs-fitting-stepup"
	t.Cleanup(func() {
		turnRules.Lock()
		delete(turnRules.m, key)
		turnRules.Unlock()
	})
	askEasy := func(access.Identity, string, []string, before, bool, string) (verdict, error) {
		return verdict{Intent: provider.IntentEasy}, nil
	}
	first := Message{Role: "user", Parts: []Part{{Kind: Text, Text: "fix the build"}}}
	h1 := ruleFor(key, group, members, &Request{Messages: []Message{first}}, "claude", askEasy, "")
	if h1.Use != "c/cls" || h1.N != 3 {
		t.Fatalf("turn 1 = %+v, want c/cls rule 3", h1)
	}
	ruleAnswered(key, Usage{Input: 100}, 0, candidate{model: "cls", rest: "c"})

	// 32k outgrows c/cls (32k*95%=30.4k) toward b/big (1M) while fitting a/small (64k*95%=60.8k).
	staleOutgrown := &Request{Messages: []Message{
		first,
		{Role: "assistant", Parts: []Part{{Kind: ToolCall, ID: "r1", Name: "read"}}},
		{Role: "user", Parts: []Part{{Kind: ToolResult, CallID: "r1", Text: long(32_000)}}},
	}}
	fail := "error[E0308]: mismatched types at /tmp/a/src/lib.rs:12"
	stuckReq := stepReq(bashCall("cargo build", fail), bashCall("cargo build", fail))

	entered, release := pauseNextWithinRule(t)
	done := make(chan *RuleHit, 1)
	var wg sync.WaitGroup
	defer func() {
		release()
		wg.Wait()
	}()
	wg.Go(func() {
		done <- ruleFor(key, group, members, staleOutgrown, "claude", nil, "")
	})
	select {
	case <-entered:
	case h := <-done:
		t.Fatalf("outgrown did not pause before lock: %+v", h)
	}

	hUp := ruleFor(key, group, members, stuckReq, "claude", nil, "")
	if hUp.Step == nil || hUp.Use != "a/small" || hUp.N != 2 {
		t.Fatalf("concurrent stepUp = %+v, want Step on a/small rule 2", hUp)
	}

	release()
	hit := <-done
	wg.Wait()
	if !hit.Grown || hit.Use != "b/big" || hit.N != 1 {
		t.Fatalf("stale outgrown hit = %+v, want Grown on b/big rule 1", hit)
	}

	turnRules.Lock()
	cur := turnRules.m[key]
	turnRules.Unlock()
	if cur.turn != 1 || cur.use != "a/small" || cur.n != 2 || cur.ruleIntent != provider.IntentHard || cur.step == nil {
		t.Fatalf("stale fitting outgrown clobbered concurrent stepUp: %+v", cur)
	}
}

func TestSameTurnTransitionsPastExpiryDoNotCorruptFreshTurn(t *testing.T) {
	fail := "error[E0308]: mismatched types at /tmp/a/src/lib.rs:12"
	user := func(text string) Message {
		return Message{Role: "user", Parts: []Part{{Kind: Text, Text: text}}}
	}
	askIntent := func(intent string) classifier {
		return func(access.Identity, string, []string, before, bool, string) (verdict, error) {
			return verdict{Intent: intent}, nil
		}
	}
	for _, mode := range []string{"outgrown", "stepUp", "stepDown"} {
		t.Run(mode, func(t *testing.T) {
			_, _, now, wait := smartRuled(t, "")
			group, members, _ := provider.FindGroup("group/r")
			key := "same-turn-expiry-fresh-" + mode
			t.Cleanup(func() {
				turnRules.Lock()
				delete(turnRules.m, key)
				turnRules.Unlock()
			})
			var first Message
			var withinReq *Request
			var freshIntent, wantFreshUse string
			var wantFreshN int
			var freshCand candidate
			switch mode {
			case "outgrown":
				group.Rules = []provider.Rule{
					{Use: "b/big", Tokens: 50_000},
					{Use: "b/big", Intent: provider.IntentHard},
					{Use: "a/small", Intent: provider.IntentEasy},
				}
				first = user("inspect parser.go")
				freshIntent, wantFreshUse, wantFreshN = provider.IntentEasy, "a/small", 3
				freshCand = candidate{model: "small", rest: "a"}
				ruleFor(key, group, members, &Request{Messages: []Message{first}}, "claude", askIntent(freshIntent), "")
				ruleAnswered(key, Usage{Input: 100}, 0, freshCand)
				withinReq = &Request{Messages: []Message{
					first,
					{Role: "assistant", Parts: []Part{{Kind: ToolCall, ID: "r1", Name: "read"}}},
					{Role: "user", Parts: []Part{{Kind: ToolResult, CallID: "r1", Text: long(68_000)}}},
				}}
			case "stepUp":
				first = user("fix the build")
				freshIntent, wantFreshUse, wantFreshN = provider.IntentEasy, "a/small", 2
				freshCand = candidate{model: "small", rest: "a"}
				ruleFor(key, group, members, &Request{Messages: []Message{first}}, "claude", askIntent(freshIntent), "")
				ruleAnswered(key, Usage{Input: 100}, 0, freshCand)
				withinReq = stepReq(bashCall("cargo build", fail), bashCall("cargo build", fail))
			case "stepDown":
				priceSmall(t)
				first = user("fix the build")
				freshIntent, wantFreshUse, wantFreshN = provider.IntentHard, "b/big", 1
				freshCand = candidate{model: "big", rest: "b"}
				ruleFor(key, group, members, &Request{Messages: []Message{first}}, "claude", askIntent(freshIntent), "")
				ruleAnswered(key, Usage{Input: 40_000}, 0, freshCand)
				withinReq = stepReq(
					bashCall("cat parser.go", "package parser"),
					bashCall("sed -i 's/Parse/parse/' parser.go", ""),
					bashCall("go build ./...", ""),
				)
			}

			entered, release := pauseNextWithinRule(t)
			done := make(chan *RuleHit, 1)
			var wg sync.WaitGroup
			defer func() {
				release()
				wg.Wait()
			}()
			wg.Go(func() {
				done <- ruleFor(key, group, members, withinReq, "claude", nil, "")
			})
			select {
			case <-entered:
			case h := <-done:
				t.Fatalf("%s did not pause before lock: %+v", mode, h)
			}

			wait(stickKeep + time.Minute)
			freshAt := now()
			hFresh := ruleFor(key, group, members, &Request{Messages: []Message{first}}, "claude", askIntent(freshIntent), "")
			if hFresh.Use != wantFreshUse || hFresh.N != wantFreshN {
				t.Fatalf("%s fresh turn 1 = %+v, want %s rule %d", mode, hFresh, wantFreshUse, wantFreshN)
			}
			ruleAnswered(key, Usage{Input: 250}, 0, freshCand)

			release()
			<-done
			wg.Wait()

			turnRules.Lock()
			cur := turnRules.m[key]
			turnRules.Unlock()
			if cur.turn != 1 || cur.use != wantFreshUse || cur.n != wantFreshN || cur.input != 250 || cur.step != nil || cur.down != nil || cur.ruleIntent != "" || cur.at.Before(freshAt) {
				t.Fatalf("%s stale post-expiry write corrupted fresh turn 1: %+v (freshAt=%v)", mode, cur, freshAt)
			}

			freshWithin := &Request{Messages: []Message{
				first,
				{Role: "assistant", Parts: []Part{{Kind: ToolCall, ID: "f1", Name: "read"}}},
				{Role: "user", Parts: []Part{{Kind: ToolResult, CallID: "f1", Text: "ok"}}},
			}}
			hw := ruleFor(key, group, members, freshWithin, "claude", nil, "")
			if !hw.Held || hw.Waits || hw.Use != wantFreshUse || hw.N != wantFreshN {
				t.Fatalf("%s fresh within turn 1 after stale write = %+v, want Held on %s rule %d", mode, hw, wantFreshUse, wantFreshN)
			}
		})
	}
}

func TestSameTurnExpiryDuringClassifierDropsStaleState(t *testing.T) {
	_, _, now, wait := smartRuled(t, "")
	corrections.forget()
	group, members, _ := provider.FindGroup("group/r")
	const key = "expiry-during-classifier"
	t.Cleanup(func() {
		turnRules.Lock()
		delete(turnRules.m, key)
		turnRules.Unlock()
	})
	user := func(text string) Message {
		return Message{Role: "user", Parts: []Part{{Kind: Text, Text: text}}}
	}
	askEasy := func(access.Identity, string, []string, before, bool, string) (verdict, error) {
		return verdict{Intent: provider.IntentEasy}, nil
	}
	ruleFor(key, group, members, &Request{Messages: []Message{user("t1")}}, "claude", askEasy, "")
	ruleAnswered(key, Usage{Input: 120_000}, 0, candidate{model: "small", rest: "a"})

	wait(stickKeep - 5*time.Second)
	slowAsk := func(access.Identity, string, []string, before, bool, string) (verdict, error) {
		wait(10 * time.Second)
		return verdict{Intent: provider.IntentEasy}, nil
	}
	turn2 := &Request{Messages: []Message{user("t1"), {Role: "assistant"}, user("still failing")}}
	ruleFor(key, group, members, turn2, "claude", slowAsk, "")
	afterAsk := now()

	turnRules.Lock()
	cur := turnRules.m[key]
	turnRules.Unlock()
	if cur.turn != 2 || cur.input != 0 || cur.by.model != "" || !cur.answered.IsZero() || cur.at.Before(afterAsk) {
		t.Fatalf("expiry during classifier carried stale state or rewound at: %+v (afterAsk=%v)", cur, afterAsk)
	}
	if got := GroupCorrections("r", now()); got != nil {
		t.Fatalf("expiry during classifier recorded correction: %+v", got)
	}
}

func TestOutgrownToolRoundMismatchDoesNotLeakOtherTurnIntent(t *testing.T) {
	user := func(text string) Message {
		return Message{Role: "user", Parts: []Part{{Kind: Text, Text: text}}}
	}
	askIntent := func(intent string) classifier {
		return func(access.Identity, string, []string, before, bool, string) (verdict, error) {
			return verdict{Intent: intent}, nil
		}
	}
	setup := func(t *testing.T, key string) (provider.Group, []provider.Member) {
		t.Helper()
		smartRuled(t, "")
		g, _, _ := provider.FindGroup("group/r")
		g.Members = []string{"c/cls", "a/small", "b/big"}
		if err := provider.SaveGroup(g); err != nil {
			t.Fatal(err)
		}
		group, members, _ := provider.FindGroup("group/r")
		group.Rules = []provider.Rule{
			{Use: "a/small", Intent: provider.IntentHard, Tokens: 30_000},
			{Use: "b/big", Tokens: 30_000},
			{Use: "a/small", Intent: provider.IntentHard},
			{Use: "c/cls", Intent: provider.IntentEasy},
		}
		t.Cleanup(func() {
			turnRules.Lock()
			delete(turnRules.m, key)
			turnRules.Unlock()
		})
		return group, members
	}

	t.Run("missed_turn_start", func(t *testing.T) {
		const key = "outgrown-mismatch-missed-start"
		group, members := setup(t, key)
		first := user("design cache")
		h1 := ruleFor(key, group, members, &Request{Messages: []Message{first}}, "claude", askIntent(provider.IntentHard), "")
		if h1.Use != "a/small" || h1.N != 3 {
			t.Fatalf("turn 1 = %+v, want a/small rule 3", h1)
		}

		// Turn 2 start was not seen; 35k exceeds min window 32k*95%=30.4k and must not inherit turn 1 Hard intent.
		turn2Within := &Request{Messages: []Message{
			first,
			{Role: "assistant"},
			user("run checks"),
			{Role: "assistant", Parts: []Part{{Kind: ToolCall, ID: "r2", Name: "read"}}},
			{Role: "user", Parts: []Part{{Kind: ToolResult, CallID: "r2", Text: long(35_000)}}},
		}}
		hg := ruleFor(key, group, members, turn2Within, "claude", nil, "")
		if !hg.Grown || hg.Use != "b/big" || hg.N != 2 {
			t.Fatalf("missed-start turn 2 outgrown = %+v, want Grown on b/big rule 2 without turn 1 intent", hg)
		}

		turnRules.Lock()
		cur := turnRules.m[key]
		turnRules.Unlock()
		if cur.turn != 2 || cur.use != "b/big" || cur.n != 2 || cur.intent != "" {
			t.Fatalf("missed-start turn 2 persisted turn 1 intent: %+v", cur)
		}
	})

	t.Run("stale_lower_turn", func(t *testing.T) {
		const key = "outgrown-mismatch-stale-lower"
		group, members := setup(t, key)
		first := user("inspect parser.go")
		ruleFor(key, group, members, &Request{Messages: []Message{first}}, "claude", askIntent(provider.IntentEasy), "")
		turn2 := &Request{Messages: []Message{first, {Role: "assistant"}, user("still failing")}}
		h2 := ruleFor(key, group, members, turn2, "claude", askIntent(provider.IntentHard), "")
		if h2.Use != "a/small" || h2.N != 3 {
			t.Fatalf("turn 2 = %+v, want a/small rule 3", h2)
		}

		staleTurn1 := &Request{Messages: []Message{
			first,
			{Role: "assistant", Parts: []Part{{Kind: ToolCall, ID: "r1", Name: "read"}}},
			{Role: "user", Parts: []Part{{Kind: ToolResult, CallID: "r1", Text: long(35_000)}}},
		}}
		hg := ruleFor(key, group, members, staleTurn1, "claude", nil, "")
		if !hg.Grown || hg.Use != "b/big" || hg.N != 2 {
			t.Fatalf("stale turn 1 outgrown = %+v, want Grown on b/big rule 2 without turn 2 intent", hg)
		}

		turnRules.Lock()
		cur := turnRules.m[key]
		turnRules.Unlock()
		if cur.turn != 2 || cur.use != "a/small" || cur.n != 3 || cur.intent != provider.IntentHard {
			t.Fatalf("stale turn 1 disturbed turn 2: %+v", cur)
		}
	})
}
