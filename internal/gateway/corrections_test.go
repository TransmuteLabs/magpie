package gateway

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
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
