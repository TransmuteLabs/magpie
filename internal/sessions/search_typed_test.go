package sessions

import (
	"context"
	"testing"
	"time"
)

// Only what the user typed, in a session's own files: their messages'
// text, not the model's, a tool's or what the agent put in round them.
func TestSearchSessionTypedFindsOnlyTheUsersWords(t *testing.T) {
	s := claudeFile(t, claudeAsked, claudeTool, claudeSaid,
		`{"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"toolword"}]},"uuid":"u2"}`,
		`{"type":"user","message":{"role":"user","content":"<local-command-stdout>stdoutword</local-command-stdout>"},"uuid":"u3"}`,
		`{"type":"user","message":{"role":"user","content":"This session is being continued from a previous conversation. summaryword"},"uuid":"u4"}`,
		`{"type":"user","message":{"role":"user","content":"<command-name>/review</command-name>\n<command-args>zebra branch</command-args>"},"uuid":"u5"}`)
	ctx := context.Background()
	for _, w := range []string{"login bug", "zebra branch", "/review"} {
		if _, ok, err := SearchSessionTyped(ctx, s, NeedleOf(w)); !ok || err != nil {
			t.Errorf("%q, typed, not found: %v", w, err)
		}
	}
	for _, w := range []string{"rainbow", "toolword", "stdoutword", "summaryword", "command-name"} {
		if _, ok, err := SearchSessionTyped(ctx, s, NeedleOf(w)); ok || err != nil {
			t.Errorf("%q, not typed, found: %v", w, err)
		}
		if w == "command-name" || w == "stdoutword" { // a command's output isn't shown
			continue
		}
		if _, ok, _ := SearchSession(ctx, s, NeedleOf(w)); !ok {
			t.Errorf("%q isn't in the session at all", w)
		}
	}
}

// A recorded turn's typed words are its own request's, not its history's,
// and a WorkBuddy block's query is told from its context.
func TestGatewayTypedIsTheTurnsOwnAsk(t *testing.T) {
	turn := GatewayTurn{Input: []Part{
		{Role: "system", Kind: "context", Name: "System prompt", Text: "sysword"},
		{Role: "user", Kind: "text", Text: "earlier ask"},
		{Role: "assistant", Kind: "text", Text: "replyword"},
		{Role: "user", Kind: "text", Text: "<user_info>contextword</user_info>\n<user_query>wombat now</user_query>"},
	}}
	got := gatewayTyped(turn)
	if len(got) != 1 || got[0].Text != "wombat now" {
		t.Fatalf("typed: %+v", got)
	}
	turn.Kind = "thread_title"
	if got := gatewayTyped(turn); got != nil {
		t.Fatalf("a call the agent made for itself is typed: %+v", got)
	}
}

func TestGatewayTypedKeepsOnlyOuterQuery(t *testing.T) {
	const context = "<user_info><user_query>quoted</user_query></user_info>"
	const literal = "Explain <user_info>literal</user_info>"
	for _, tc := range []struct{ text, want string }{
		{context, ""},
		{context + "\n<user_query>" + literal + "</user_query>", literal},
		{"Explain <user_query>example</user_query>", "Explain <user_query>example</user_query>"},
		{"<system-reminder data-role=\"user-context\">\n<identity_context>\n<user_query>quoted</user_query>\n</identity_context>\n</system-reminder>\n<user_query>actual</user_query>", "actual"},
	} {
		got := gatewayTyped(GatewayTurn{Input: []Part{{Role: "user", Kind: "text", Text: tc.text}}})
		if tc.want == "" && len(got) == 0 {
			continue
		}
		if len(got) != 1 || got[0].Text != tc.want {
			t.Errorf("%q: got %+v, want %q", tc.text, got, tc.want)
		}
	}
}

func TestSearchGatewayTypedSkipsQuotedContext(t *testing.T) {
	gatewayHome(t)
	if err := SetGatewayRecording(true, false); err != nil {
		t.Fatal(err)
	}
	turn := GatewayTurn{Agent: "cursor", Session: "typed", Time: time.Now(), Input: []Part{
		{Role: "user", Kind: "text", Text: "<user_info><user_query>quotedword</user_query></user_info>\n<user_query>typedword</user_query>"},
	}}
	if err := SaveGatewayTurn(turn); err != nil {
		t.Fatal(err)
	}
	for word, want := range map[string]bool{"typedword": true, "quotedword": false} {
		if _, ok, err := SearchGatewayTyped(t.Context(), turn.Agent, turn.Session, NeedleOf(word)); err != nil || ok != want {
			t.Fatalf("search %q: found %v, want %v, error %v", word, ok, want, err)
		}
	}
}

func TestSearchSaidTypedChecksIndexedSpeaker(t *testing.T) {
	setup(t)
	session := saidFile(t, t.TempDir(), "codex", "typed", time.Now(),
		cxSaid("user", "typedword"), cxSaid("assistant", "replyword"))
	before := saidIdx
	saidIdx = saidTestIndex(t, func() []saidSession { return []saidSession{session} })
	t.Cleanup(func() { saidIdx = before })
	if found, err := SearchSaid(t.Context(), "replyword", "codex", 10); err != nil || len(found.Hits) != 1 {
		t.Fatalf("ordinary search: %+v, %v", found, err)
	}
	for word, want := range map[string]int{"typedword": 1, "replyword": 0} {
		if found, err := SearchSaidTyped(t.Context(), word, "codex", "", 10); err != nil || len(found.Hits) != want {
			t.Fatalf("typed search %q: %+v, want %d hits, error %v", word, found, want, err)
		}
	}
}
