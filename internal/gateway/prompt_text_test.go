package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"hash/maphash"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yetone/magpie/internal/gwmw"
	"github.com/yetone/magpie/internal/masking"
	"github.com/yetone/magpie/internal/provider"
	"github.com/yetone/magpie/internal/settings"
)

// masaka on Discord: clicking a part of the context window card shows the
// text the request sent there — the system prompt, each tool's definition,
// each turn — masked as the vendor got it, even where the request went to
// a model the user let have it unmasked. The route, which goes in the
// routing history on disk, still holds no text.
func TestPromptTextIsWhatWasSent(t *testing.T) {
	const key = "sk-proj-abcdEFGH1234ijklMNOP5678qrst"
	for _, unmasked := range []bool{false, true} {
		f := &fake{ctype: "application/json", reply: `{"id":"msg_1","type":"message","role":"assistant","model":"m1","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":300,"output_tokens":1}}`}
		setup(t, provider.Anthropic, f)
		if unmasked {
			p, err := provider.Find("fake")
			if err != nil {
				t.Fatal(err)
			}
			p.Unredacted = true
			if err := provider.Save(*p); err != nil {
				t.Fatal(err)
			}
		}
		if err := settings.Save(settings.Settings{Redact: true}); err != nil {
			t.Fatal(err)
		}
		body := `{"model":"fake/m1","max_tokens":10,
			"system":"You are the release agent. Ship carefully; the deploy key is ` + key + `.",
			"tools":[{"name":"Deploy","description":"Deploys the build to production.","input_schema":{"type":"object","properties":{"env":{"type":"string"}}}}],
			"messages":[
				{"role":"user","content":"ship the build"},
				{"role":"assistant","content":[{"type":"text","text":"Deploying."},{"type":"tool_use","id":"c1","name":"Deploy","input":{"env":"prod"}}]},
				{"role":"user","content":[{"type":"tool_result","tool_use_id":"c1","content":"deployed to prod in 42s"}]}]}`
		s := New()
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, httptest.NewRequest("POST", "/v1/messages", strings.NewReader(body)))
		if rec.Code != 200 {
			t.Fatalf("%d %s", rec.Code, rec.Body)
		}
		if strings.Contains(string(f.got), key) != unmasked {
			t.Fatalf("unmasked %v sent %s", unmasked, f.got)
		}
		rs := s.Trace(context.Background(), 0, 0).Routes
		if len(rs) != 1 || rs[0].Prompt == nil {
			t.Fatalf("%+v", rs)
		}
		id := rs[0].ID
		text := func(kind string) string {
			pt, ok := s.PromptText(id, kind, true)
			if !ok {
				t.Fatalf("%s: not kept", kind)
			}
			b, _ := json.Marshal(pt)
			return string(b)
		}
		sys := text(PartSystem)
		if !strings.Contains(sys, "Ship carefully; the deploy key is") || strings.Contains(sys, key) {
			t.Fatalf("unmasked %v system %s", unmasked, sys)
		}
		if tools := text(PartTools); !strings.Contains(tools, `Deploys the build to production.`) || !strings.Contains(tools, `\"env\"`) {
			t.Fatalf("tools %s", tools)
		}
		if res := text(PartResults); !strings.Contains(res, "deployed to prod in 42s") {
			t.Fatalf("results %s", res)
		}
		chat, _ := s.PromptText(id, PartChat, true)
		var roles []string
		for _, e := range chat.Items {
			for _, pc := range e.Pieces {
				roles = append(roles, e.Name+":"+pc.Role+":"+pc.Name)
			}
		}
		if got := strings.Join(roles, " "); got != "1:user: 1:assistant: 1:call:Deploy" {
			t.Fatalf("chat %s", got)
		}
		// listed without text when no item is asked for
		if l, _ := s.PromptText(id, PartSystem, false); len(l.Items) != 1 || l.Items[0].Pieces != nil {
			t.Fatalf("list %+v", l)
		}
		// the route, as the history keeps it, holds names only
		b, _ := json.Marshal(rs[0])
		if strings.Contains(string(b), "Ship carefully") || strings.Contains(string(b), "Deploys the build") {
			t.Fatalf("route carries text: %s", b)
		}
	}
}

// Only the last promptBodies requests' bodies are kept, a body over
// promptBodyMax never, and together no more than promptBodiesMax.
func TestPromptTextKeepsOnlyTheLastBodies(t *testing.T) {
	var tr trace
	body := []byte(`{"system":"s","messages":[{"role":"user","content":"hi"}]}`)
	for id := int64(1); id <= promptBodies+2; id++ {
		tr.keepBody(id, provider.Anthropic, body, false)
	}
	for id := int64(1); id <= promptBodies+2; id++ {
		_, done, ok := tr.keptBodyOf(id)
		done()
		if ok != (id > 2) {
			t.Fatalf("body %d kept %v", id, ok)
		}
	}
	tr.keepBody(100, provider.Anthropic, make([]byte, promptBodyMax+1), false)
	if _, done, ok := tr.keptBodyOf(100); ok {
		done()
		t.Fatal("kept a body over promptBodyMax")
	}
	big := make([]byte, promptBodiesMax/3)
	for id := int64(200); id < 204; id++ {
		tr.keepBody(id, provider.Anthropic, big, false)
	}
	total := 0
	for _, b := range tr.bodies {
		total += b.n
	}
	_, done, ok := tr.keptBodyOf(203)
	done()
	if !ok || total > promptBodiesMax {
		t.Fatalf("kept %d bytes", total)
	}
	if _, done, ok := tr.keptBodyOf(200); ok {
		done()
		t.Fatal("kept the oldest past promptBodiesMax")
	}
}

func TestPromptTextBoundsMaskedBodies(t *testing.T) {
	const small = `{"system":"before","messages":[{"role":"user","content":"hello"}]}`
	medium := make([]byte, promptBodyMax/2)
	var tr trace
	tr.keepBody(1, provider.Anthropic, medium, false)
	tr.keepBody(2, provider.Anthropic, medium, false)
	tr.keepBody(3, provider.Anthropic, medium, false)
	tr.keepBody(4, provider.Anthropic, []byte(small), true)

	masked := make([]byte, promptBodyMax)
	tr.maskedBody(4, masked, nil)
	if _, done, ok := tr.keptBodyOf(1); ok {
		done()
		t.Fatal("masking kept the oldest prompt past the shared byte limit")
	}
	kept, done, ok := tr.keptBodyOf(4)
	defer done()
	if !ok || kept.plain || !bytes.Equal(kept.body, masked) {
		t.Fatal("masking lost the latest prompt")
	}

	tr.keepBody(5, provider.Anthropic, []byte(small), true)
	tr.maskedBody(5, make([]byte, promptBodyMax+1), nil)
	if _, done, ok := tr.keptBodyOf(5); ok {
		done()
		t.Fatal("kept a masked prompt over the per-body limit")
	}

	backing := make([]byte, len(small), 64<<10)
	copy(backing, small)
	tr.keepBody(6, provider.Anthropic, backing, false)
	kept, done, ok = tr.keptBodyOf(6)
	defer done()
	if !ok || cap(kept.body) > 2*len(small) || !bytes.Equal(kept.body, backing) {
		t.Fatal("the kept prompt still pins its spare capacity")
	}
}

type expandedPromptMasker struct {
	masking.Masker
	body []byte
}

func (masker expandedPromptMasker) JSONHitsContext(context.Context, []byte) ([]byte, []gwmw.Hit) {
	return masker.body, nil
}

func TestArchivedPromptDoesNotKeepOversizedMask(t *testing.T) {
	fresh(t)
	if err := settings.Save(settings.Settings{Redact: true}); err != nil {
		t.Fatal(err)
	}
	archive := []byte(`{"system":"archived","messages":[{"role":"user","content":"hello"}]}`)
	masked := []byte(`{"system":"` + strings.Repeat("x", promptBodyMax) + `"}`)
	remove := gwmw.Mask(expandedPromptMasker{body: masked})
	t.Cleanup(remove)
	const archiveID = 11117
	t.Cleanup(func() {
		lastArchived.Lock()
		if lastArchived.id == archiveID {
			lastArchived.dropLocked()
		}
		lastArchived.Unlock()
	})

	got, done, ok := archivedMasked(settings.ReadRequestTextPolicy(), archiveID, archive)
	defer done()
	if !ok || !bytes.Equal(got, masked) {
		t.Fatal("the current archive read lost its masked result")
	}
	lastArchived.Lock()
	retained := lastArchived.id == archiveID && lastArchived.body != nil
	lastArchived.Unlock()
	if retained {
		t.Fatal("the archive cache kept a masked prompt over the per-body limit")
	}
}

type blockingArchiveMasker struct {
	masking.Masker
	entered chan<- struct{}
	release <-chan struct{}
}

func (m blockingArchiveMasker) JSONHitsContext(_ context.Context, body []byte) ([]byte, []gwmw.Hit) {
	if bytes.Contains(body, []byte("pending archive preview")) {
		close(m.entered)
		<-m.release
	}
	return body, nil
}

func TestArchivePreviewPrivacyInvalidatesCacheAndInFlightMask(t *testing.T) {
	fresh(t)
	if err := settings.SaveForm(settings.Settings{Redact: true}, true); err != nil {
		t.Fatal(err)
	}
	policy := settings.ReadRequestTextPolicy()
	entered, release := make(chan struct{}), make(chan struct{})
	remove := gwmw.Mask(blockingArchiveMasker{entered: entered, release: release})
	t.Cleanup(remove)

	var workers sync.WaitGroup
	var released sync.Once
	unblock := func() { released.Do(func() { close(release) }) }
	defer func() {
		unblock()
		workers.Wait()
		lastArchived.Lock()
		lastArchived.dropLocked()
		lastArchived.Unlock()
	}()

	cached := dsBigPNG(64<<10, "archive-privacy-cached")
	pending := dsBigPNG(64<<10, "archive-privacy-pending")
	imageKept := func(image string) bool {
		keptImages.Lock()
		defer keptImages.Unlock()
		_, ok := keptImages.bySum[maphash.Bytes(keptSeed, []byte(image))]
		return ok
	}
	archiveKept := func() bool {
		lastArchived.Lock()
		defer lastArchived.Unlock()
		return lastArchived.body != nil || len(lastArchived.images) != 0 || lastArchived.sweep.timer != nil
	}

	if _, ok := ArchivedPromptTextWithPolicy(policy, provider.Chat, imageBody(cached), 12001, PartChat, true, 0); !ok {
		t.Fatal("initial archive preview was not readable")
	}
	if !archiveKept() || !imageKept(cached) {
		t.Fatal("initial preview and its image were not cached")
	}

	body := bytes.Replace(imageBody(pending), []byte(`"look"`), []byte(`"pending archive preview"`), 1)
	read := make(chan bool, 1)
	workers.Add(1)
	go func() {
		defer workers.Done()
		_, ok := ArchivedPromptTextWithPolicy(policy, provider.Chat, body, 12002, PartChat, true, 0)
		read <- ok
	}()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("archive preview did not reach the masker")
	}
	if !imageKept(pending) {
		t.Fatal("the blocked preview never acquired its image")
	}

	saved := make(chan error, 1)
	workers.Add(1)
	go func() {
		defer workers.Done()
		saved <- settings.SaveForm(settings.Settings{Redact: true, HideRequestText: true}, true)
	}()
	select {
	case err := <-saved:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("privacy save waited for archive masking")
	}
	if archiveKept() || imageKept(cached) {
		t.Error("disabling previews retained the cached archive body or its image")
	}
	if err := settings.SaveForm(settings.Settings{Redact: true}, true); err != nil {
		t.Fatal(err)
	}
	unblock()
	select {
	case ok := <-read:
		if ok {
			t.Error("the old preview became readable after off and on")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("archive preview did not finish after masking was released")
	}
	if archiveKept() || imageKept(pending) {
		t.Fatal("the invalidated preview repopulated the cache or retained its image")
	}
}

// A chat completions assistant turn is its reasoning, what it said and
// each call, a piece each; a call's arguments, a JSON string, read laid out.
func TestPromptTextChatPieces(t *testing.T) {
	body := []byte(`{"model":"m","messages":[
		{"role":"system","content":"be brief"},
		{"role":"user","content":"read it"},
		{"role":"assistant","reasoning_content":"I should read it.","content":"Reading.","tool_calls":[{"id":"c1","type":"function","function":{"name":"read","arguments":"{\"path\":\"a.go\"}"}}]},
		{"role":"tool","tool_call_id":"c1","content":"package a"}]}`)
	b, ok := promptPieces(provider.Chat, body)
	if !ok {
		t.Fatal("not read")
	}
	var got []string
	for _, pc := range b.pieces[PartChat+"\x00"+itemKey("turn", "1")] {
		pc = pc.read()
		got = append(got, pc.Role+"="+pc.Text)
	}
	want := "user=read it|thinking=I should read it.|assistant=Reading.|call={\n  \"path\": \"a.go\"\n}"
	if strings.Join(got, "|") != want {
		t.Fatalf("got %q", strings.Join(got, "|"))
	}
	// the sizes are what they were before the text was kept
	if p := promptOf(provider.Chat, body); partOf(p, PartChat).Tokens != func() int {
		n := 0
		for _, it := range b.parts[PartChat] {
			n += it.Tokens
		}
		return n
	}() {
		t.Fatalf("sizes differ")
	}
}

// OpenAI-compatible clients replay thinking in reasoning_content, reasoning,
// reasoning_text, or reasoning_details; prompt stats must count all of them
// once (first non-empty, falling back past empty reasoning_content) so large
// replayed thoughts are not misattributed to PartUpstream (#10301).
func TestPromptChatReasoningAliases(t *testing.T) {
	cases := []struct {
		name string
		msg  string
		want string
	}{
		{
			name: "reasoning",
			msg:  `{"role":"assistant","content":null,"reasoning":"Thinking via reasoning field.","tool_calls":[{"id":"c1","type":"function","function":{"name":"read","arguments":"{}"}}]}`,
			want: "Thinking via reasoning field.",
		},
		{
			name: "reasoning_text",
			msg:  `{"role":"assistant","content":"Done.","reasoning_text":"Thinking via reasoning_text field."}`,
			want: "Thinking via reasoning_text field.",
		},
		{
			name: "empty_reasoning_content_falls_back_to_reasoning",
			msg:  `{"role":"assistant","content":"Done.","reasoning_content":"","reasoning":"Fallback thought."}`,
			want: "Fallback thought.",
		},
		{
			name: "both_present_counted_once",
			msg:  `{"role":"assistant","content":"Done.","reasoning_content":"Same thought.","reasoning":"Same thought."}`,
			want: "Same thought.",
		},
		{
			name: "reasoning_details",
			msg:  `{"role":"assistant","content":"Done.","reasoning_details":[{"type":"reasoning.text","text":"First. "},{"type":"reasoning.summary","summary":"Second."}]}`,
			want: "First. Second.",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte(`{"model":"m","messages":[{"role":"user","content":"hi"},` + tc.msg + `,{"role":"user","content":"next"}]}`)
			b, ok := promptPieces(provider.Chat, body)
			if !ok {
				t.Fatal("promptPieces returned false")
			}
			var thoughts []string
			for _, pc := range b.pieces[PartChat+"\x00"+itemKey("turn", "1")] {
				pc = pc.read()
				if pc.Role == "thinking" {
					thoughts = append(thoughts, pc.Text)
				}
			}
			if len(thoughts) != 1 || thoughts[0] != tc.want {
				t.Fatalf("thinking pieces = %q, want [%q]", thoughts, tc.want)
			}
			// fast (!keep) and keep token totals must agree
			p := promptOf(provider.Chat, body)
			kept := 0
			for _, it := range b.parts[PartChat] {
				kept += it.Tokens
			}
			if got := partOf(p, PartChat).Tokens; got != kept {
				t.Fatalf("fast PartChat tokens %d != kept %d", got, kept)
			}
		})
	}

	// Replayed reasoning via "reasoning" must prevent false PartUpstream trigger
	// when upstream counted prompt tokens include the replayed thinking (#10301).
	longThought := strings.Repeat("reasoning step detail ", 400) // ~2200 tokens
	body := []byte(`{"model":"ollama-cloud/deepseek-v4.1-flash:1214","messages":[` +
		`{"role":"user","content":"hi"},` +
		`{"role":"assistant","content":null,"reasoning":"` + longThought + `","tool_calls":[{"id":"c1","type":"function","function":{"name":"read","arguments":"{}"}}]},` +
		`{"role":"tool","tool_call_id":"c1","content":"ok"},` +
		`{"role":"user","content":"continue"}]}`)
	p := promptOf(provider.Chat, body)
	if p == nil {
		t.Fatal("promptOf returned nil")
	}
	// Upstream counts the full prompt including replayed thinking (~2200 tokens);
	// without parsing "reasoning", estimate is ~20 tokens and triggers addedUpstream.
	counted := tokensOf(longThought) + 50
	p.calibrate(counted, 128000)
	if up := p.Upstream(); up != 0 {
		t.Fatalf("unexpected PartUpstream = %d tokens; parts = %+v", up, p.Parts)
	}
}

// An image the request sent inline is shown as its picture in the text of
// the context window's Files (the owner: "这里要是能够显示图片就更牛逼了"),
// in each protocol's shape, a tool's result's image too. A linked image,
// an SVG or a source that isn't base64 stays a name: the GUI draws only
// what the request itself carried.
func TestPromptTextImagesArePictures(t *testing.T) {
	const png = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg=="
	const url = "data:image/png;base64," + png
	cases := []struct {
		from provider.Protocol
		body string
		want []string
	}{
		{provider.Anthropic, `{"messages":[{"role":"user","content":[
			{"type":"text","text":"look"},
			{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + png + `"}},
			{"type":"image","source":{"type":"url","url":"https://example.com/a.png"}},
			{"type":"image","source":{"type":"base64","media_type":"image/svg+xml","data":"PHN2Zz4="}}]},
			{"role":"assistant","content":[{"type":"tool_use","id":"c1","name":"Shot","input":{}}]},
			{"role":"user","content":[{"type":"tool_result","tool_use_id":"c1","content":[
				{"type":"image","source":{"type":"base64","media_type":"image/jpeg","data":"` + png + `"}}]}]}]}`,
			[]string{url, "", "", "data:image/jpeg;base64," + png}},
		{provider.Responses, `{"input":[{"role":"user","content":[
			{"type":"input_text","text":"look"},
			{"type":"input_image","image_url":"` + url + `"},
			{"type":"input_image","image_url":"https://example.com/a.png"}]}]}`,
			[]string{url, ""}},
		{provider.Chat, `{"messages":[{"role":"user","content":[
			{"type":"text","text":"look"},
			{"type":"image_url","image_url":{"url":"` + url + `"}},
			{"type":"image_url","image_url":{"url":"data:image/png;base64,<script>"}}]}]}`,
			[]string{url, ""}},
		{provider.Gemini, `{"contents":[{"role":"user","parts":[
			{"text":"look"},
			{"inlineData":{"mimeType":"image/webp","data":"` + png + `"}},
			{"fileData":{"mimeType":"image/png","fileUri":"https://example.com/a.png"}}]}]}`,
			[]string{"data:image/webp;base64," + png, ""}},
	}
	for _, c := range cases {
		b, ok := promptPieces(c.from, []byte(c.body))
		if !ok {
			t.Fatalf("%s: not read", c.from)
		}
		var got []string
		for key, pcs := range b.pieces {
			if !strings.HasPrefix(key, PartFiles+"\x00") {
				continue
			}
			for _, pc := range pcs {
				if pc = pc.read(); pc.Role == "image" {
					got = append(got, pc.Src)
				}
			}
		}
		if strings.Join(got, " | ") != strings.Join(c.want, " | ") {
			t.Fatalf("%s: srcs %q, want %q", c.from, got, c.want)
		}
	}
}
