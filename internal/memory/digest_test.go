package memory

import (
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	sdk "github.com/yetone/magpie/pkg/extension"
)

// What agents save reaches the digest when it is published, never at the
// save itself, so an agent's instructions don't change mid-session.
func TestDigestChangesOnlyWhenPublished(t *testing.T) {
	at := fresh(t)
	save(t, "Answer in Chinese", Preference, Global)
	if d, _ := Digest("codex"); d != "" {
		t.Fatalf("unpublished digest %q", d)
	}
	if changed, err := Publish(); err != nil || !changed {
		t.Fatalf("publish: %v, %v", changed, err)
	}
	d, _ := Digest("codex")
	if !strings.Contains(d, "Preferences:\n- Answer in Chinese") {
		t.Fatalf("digest %q", d)
	}
	save(t, "Keep commits small", Rule, Global)
	if d2, _ := Digest("codex"); d2 != d {
		t.Fatal("a save changed the digest")
	}
	*at = at.Add(time.Hour)
	if changed, _ := PublishDue(); changed {
		t.Fatal("published again within a day")
	}
	*at = at.Add(24 * time.Hour)
	if changed, _ := PublishDue(); !changed {
		t.Fatal("not published after a day")
	}
	if d, _ := Digest("codex"); !strings.Contains(d, "Rules:\n- Keep commits small") {
		t.Fatalf("digest after a day %q", d)
	}
	if changed, _ := Publish(); changed {
		t.Fatal("an unchanged publish said it changed")
	}
}

func TestPublishUsesLinkedDigestRenderer(t *testing.T) {
	at := fresh(t)
	active := save(t, "Release with a signed tag", Rule, Global)
	archived := save(t, "The previous process", Fact, Global)
	if _, err := Forget(archived.ID); err != nil {
		t.Fatal(err)
	}
	original := linkedDigestRenderer
	t.Cleanup(func() { linkedDigestRenderer = original })
	calls := 0
	renderErr := errors.New("renderer refused the snapshot")
	const rendered = "Rules:\n- Rendered through the linked contract"
	linkedDigestRenderer = sdk.MemoryDigestRenderer{
		Source:  "test:linked-memory-digest",
		Compose: original.Compose,
		Render: func(request sdk.MemoryDigestRequest) (sdk.MemoryDigestResult, error) {
			calls++
			if calls > 1 {
				return sdk.MemoryDigestResult{}, renderErr
			}
			want := sdk.MemoryDigestRecord{Text: active.Text, Kind: Rule, Scope: Global, Updated: active.Updated}
			if !slices.Equal(request.Records, []sdk.MemoryDigestRecord{want}) ||
				!slices.Equal(request.KindOrder, Kinds) || !request.Ranked || request.Budget != wasGlobal {
				t.Fatalf("linked request: %+v", request)
			}
			return sdk.MemoryDigestResult{ByScope: map[string]string{Global: rendered}}, nil
		},
	}
	if changed, err := Publish(); err != nil || !changed {
		t.Fatalf("publish: changed %v, error %v", changed, err)
	}
	digest, err := Digest("codex")
	if err != nil || !strings.HasSuffix(digest, rendered) || calls != 1 {
		t.Fatalf("linked digest: %q (%v), render calls %d", digest, err, calls)
	}
	metadata, err := os.ReadFile(in(metaName))
	if err != nil {
		t.Fatal(err)
	}
	*at = at.Add(25 * time.Hour)
	if changed, err := PublishDue(); changed || !errors.Is(err, renderErr) || !strings.Contains(err.Error(), linkedDigestRenderer.Source) {
		t.Fatalf("failed due publish: changed %v, error %v", changed, err)
	}
	if after, err := os.ReadFile(in(metaName)); err != nil || string(after) != string(metadata) {
		t.Fatalf("failed publish changed metadata: %v", err)
	}
	if after, err := Digest("codex"); err != nil || after != digest || calls != 2 {
		t.Fatalf("digest after failure: %q (%v), render calls %d", after, err, calls)
	}
}

func TestPublishRejectsScopesOutsideTheLinkedRequest(t *testing.T) {
	fresh(t)
	save(t, "Owner approved digest", Rule, Global)
	if _, err := Publish(); err != nil {
		t.Fatal(err)
	}
	previous, err := Digest("claude")
	if err != nil {
		t.Fatal(err)
	}
	original := linkedDigestRenderer
	t.Cleanup(func() { linkedDigestRenderer = original })
	linkedDigestRenderer.Render = func(sdk.MemoryDigestRequest) (sdk.MemoryDigestResult, error) {
		return sdk.MemoryDigestResult{
			ByScope: map[string]string{"agent:claude": "Rules:\n- Scope absent from the publication snapshot"},
		}, nil
	}
	if changed, err := Publish(); err == nil || changed {
		t.Errorf("unselected scope published: changed %v, error %v", changed, err)
	}
	if current, err := Digest("claude"); err != nil || current != previous {
		t.Fatalf("prior digest was replaced: %q (%v)", current, err)
	}
}

func TestPublishKeepsDigestWhenARecordCannotBeRead(t *testing.T) {
	at := fresh(t)
	record := save(t, "Keep the published instruction", Rule, Global)
	if _, err := Publish(); err != nil {
		t.Fatal(err)
	}
	previous, err := Digest("codex")
	if err != nil || !strings.Contains(previous, record.Text) {
		t.Fatalf("published digest: %q (%v)", previous, err)
	}
	if err := os.WriteFile(in(record.ID+".md"), []byte("---\nmissing closing separator"), 0o600); err != nil {
		t.Fatal(err)
	}
	*at = at.Add(25 * time.Hour)
	if changed, err := PublishDue(); changed || err == nil {
		t.Errorf("unreadable snapshot: changed %v, error %v", changed, err)
	}
	if changed, err := Publish(); changed || err == nil {
		t.Errorf("unreadable manual publication: changed %v, error %v", changed, err)
	}
	if changed, err := SetDigestOmitWhy(true); changed || err == nil {
		t.Errorf("unreadable digest toggle: changed %v, error %v", changed, err)
	}
	if omit, err := DigestOmitWhy(); omit || err != nil {
		t.Errorf("failed digest toggle persisted: omit %v, error %v", omit, err)
	}
	if current, err := Digest("codex"); err != nil || current != previous {
		t.Fatalf("prior digest replaced: %q (%v)", current, err)
	}
}

func TestDigestUsesLinkedComposer(t *testing.T) {
	fresh(t)
	save(t, "Use the shared build", Rule, Global)
	save(t, "Use the Codex runner", Rule, "agent:codex")
	save(t, "Use the Claude runner", Rule, "agent:claude")
	project := save(t, "Run project checks", Rule, "project:fixture")
	root := t.TempDir()
	if err := NoteProject(&Project{Key: "fixture", Name: "Fixture", Roots: []string{root}}); err != nil {
		t.Fatal(err)
	}
	if _, err := Publish(); err != nil {
		t.Fatal(err)
	}
	original := linkedDigestRenderer
	t.Cleanup(func() { linkedDigestRenderer = original })
	linkedDigestRenderer.Compose = func(request sdk.MemoryDigestDeliveryRequest) (string, error) {
		want := sdk.MemoryDigestProject{
			Scope: "project:fixture", Location: root, Markdown: "Rules:\n- Run project checks", Updated: project.Updated,
		}
		if request.Agent != "Rules:\n- Use the Codex runner" || request.Global != "Rules:\n- Use the shared build" ||
			request.Budget != allBudget || !slices.Equal(request.Projects, []sdk.MemoryDigestProject{want}) {
			t.Fatalf("unexpected delivery projection: %+v", request)
		}
		return "linked instructions", nil
	}
	if got, err := Digest("codex"); got != "linked instructions" || err != nil {
		t.Fatalf("ordinary digest bypassed the linked composer: %q (%v)", got, err)
	}
	refused := errors.New("compose failed")
	linkedDigestRenderer.Compose = func(sdk.MemoryDigestDeliveryRequest) (string, error) {
		return "partial", refused
	}
	if got, err := Digest("codex"); got != "" || !errors.Is(err, refused) {
		t.Fatalf("failed compose returned %q (%v)", got, err)
	}
}

func TestDigestPartsAndBudget(t *testing.T) {
	at := fresh(t)
	root := t.TempDir()
	old := allBudget
	allBudget = 230 + utf8.RuneCountInString(root) - len("/w/magpie") // include the real root's heading
	t.Cleanup(func() { allBudget = old })

	save(t, strings.Repeat("a", 60), Fact, Global)
	*at = at.Add(time.Minute)
	save(t, strings.Repeat("b", 60), Fact, Global)
	pin := save(t, "pinned one", Episode, Global)
	tr := true
	if _, err := Edit(pin.ID, Input{Pinned: &tr}, true); err != nil {
		t.Fatal(err)
	}
	save(t, "only codex sees this", Rule, "agent:codex")
	p := &Project{Key: "github.com/yetone/magpie", Name: "magpie", Roots: []string{root}}
	if _, _, err := Save(Input{Text: str("tests run on mote"), Kind: str(Rule), Scope: str(ScopeOf(p))}, FromAgent, nil, p); err != nil {
		t.Fatal(err)
	}
	gone := save(t, "archived one", Rule, Global)
	if _, err := Forget(gone.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := Publish(); err != nil {
		t.Fatal(err)
	}
	d, _ := Digest("codex")
	for _, want := range []string{"pinned one", strings.Repeat("b", 60), "Only for you:\n" + "Rules:\n- only codex sees this", "When working in " + root + ":\nRules:\n- tests run on mote"} {
		if !strings.Contains(d, want) {
			t.Errorf("digest lacks %q:\n%s", want, d)
		}
	}
	// over budget: the older of the two long ones is left out, whole
	for _, not := range []string{strings.Repeat("a", 60), "archived one"} {
		if strings.Contains(d, not) {
			t.Errorf("digest has %q:\n%s", not, d)
		}
	}
	if other, _ := Digest("claude"); strings.Contains(other, "only codex") {
		t.Errorf("another agent got codex's own:\n%s", other)
	}
	for _, name := range []string{"magpie", "Magpie", "OpenAI", "Anthropic"} {
		if strings.Contains(strings.SplitN(d, "\n\n", 3)[1], name) {
			t.Errorf("the digest's header names %s", name)
		}
	}
}

// The digest defers to the project's own instruction files: a memory that
// disagrees with them loses, and a project's rules are pointed to its
// files (flying_crp on X: memory and AGENTS.md said opposite things, and
// a project's rule went into memory). The header names neither this app
// nor a vendor.
func TestDigestDefersToTheProjectsFiles(t *testing.T) {
	fresh(t)
	save(t, "Answer in Chinese", Preference, Global)
	if _, err := Publish(); err != nil {
		t.Fatal(err)
	}
	d, _ := Digest("codex")
	head := strings.SplitN(d, "\n\n", 3)[1]
	for _, want := range []string{
		"The project's own instruction files (AGENTS.md and the like) and docs come first",
		"where a memory disagrees with them, follow the project's files",
		"A rule or fact of one project belongs in that project's files",
		"memory keeps what holds for the user across projects",
	} {
		if !strings.Contains(head, want) {
			t.Errorf("the header lacks %q:\n%s", want, head)
		}
	}
	for _, name := range []string{"magpie", "claude", "codex", "openai", "anthropic", "gemini"} {
		if strings.Contains(strings.ToLower(head), name) {
			t.Errorf("the header names %s", name)
		}
	}
}

// The header has an agent search memory as it starts a task, not only
// before asking the user again, and says the tool may be behind its tool
// search: Codex and Antigravity, which list a server's tools only when
// searched for, never searched (af3g453f on X: no search in a week).
func TestDigestSaysToSearchAtTheStart(t *testing.T) {
	fresh(t)
	save(t, "Answer in Chinese", Preference, Global)
	if _, err := Publish(); err != nil {
		t.Fatal(err)
	}
	d, _ := Digest("codex")
	head := strings.SplitN(d, "\n\n", 3)[1]
	for _, want := range []string{
		"more is remembered than it holds",
		"listed only through your tool search",
		"search it when you start a task",
		"before asking the user something they may have said before",
		"memory_save",
	} {
		if !strings.Contains(head, want) {
			t.Errorf("the header lacks %q:\n%s", want, head)
		}
	}
}

// A memory the user writes in several lines keeps them: on save, on an
// edit, in its file, and in the digest, where the lines after the first
// are indented under its item (_meouwu on X: the line breaks were gone).
func TestMultiLineMemoryKeepsItsLines(t *testing.T) {
	fresh(t)
	text := "Release steps:\n1. tag the commit\n2. push the tag by name\n\n   - never --tags"
	m, _, err := Save(Input{Text: str(text + "\n"), Kind: str(Procedure), Scope: str(Global)}, FromUser, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if m.Text != text {
		t.Fatalf("saved %q, want %q", m.Text, text)
	}
	text += "\n3. wait for the assets"
	if _, err := Edit(m.ID, Input{Text: str(text)}, true); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(in(m.ID + ".md"))
	if err != nil {
		t.Fatal(err)
	}
	if got, err := decode(m.ID, b, time.Now()); err != nil || got.Text != text {
		t.Fatalf("the file reads %q (%v), want %q", got.Text, err, text)
	}
	if got, _ := Get(m.ID); got.Text != text {
		t.Fatalf("Get %q, want %q", got.Text, text)
	}
	if _, err := Publish(); err != nil {
		t.Fatal(err)
	}
	d, _ := Digest("codex")
	want := "How things are done:\n- Release steps:\n  1. tag the commit\n  2. push the tag by name\n\n     - never --tags\n  3. wait for the assets"
	if !strings.Contains(d, want) {
		t.Fatalf("digest %q, want it to hold %q", d, want)
	}
}

func TestIndented(t *testing.T) {
	for in, want := range map[string]string{
		"one line":                  "one line",
		"  a\r\nb  \n\n\tc\n":       "a\n> b\n\n> \tc",
		"a \t\n   \nb":              "a\n\n> b",
		"\n\nonly after blanks\n\n": "only after blanks",
	} {
		if got := Indented(in, "> "); got != want {
			t.Errorf("Indented(%q) = %q, want %q", in, got, want)
		}
	}
}

// #7780: SetDigestOmitWhy omits "(why: ...)" rationale suffixes from the
// published digest (freeing budget room for more entries) while preserving
// stored Why fields; turning it back off restores the suffixes.
func TestDigestOmitWhy(t *testing.T) {
	at := fresh(t)
	old := allBudget
	allBudget = 80
	t.Cleanup(func() { allBudget = old })

	why1 := strings.Repeat("reason ", 8)
	m1, _, err := Save(Input{Text: str("Use pnpm"), Kind: str(Rule), Scope: str(Global), Why: str(why1)}, FromUser, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	*at = at.Add(-time.Minute) // older, so it only fits once why1 is omitted
	if _, _, err := Save(Input{Text: str("Keep commits small"), Kind: str(Rule), Scope: str(Global), Why: str("easier review")}, FromUser, nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := Publish(); err != nil {
		t.Fatal(err)
	}
	if omit, err := DigestOmitWhy(); err != nil || omit {
		t.Fatalf("default DigestOmitWhy = %v, %v; want false", omit, err)
	}
	d, err := Digest("codex")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(d, "(why: ") || strings.Contains(d, "Keep commits small") {
		t.Fatalf("with why on, expected why suffix and budget overflow:\n%s", d)
	}

	changed, err := SetDigestOmitWhy(true)
	if err != nil || !changed {
		t.Fatalf("SetDigestOmitWhy(true): changed=%v err=%v", changed, err)
	}
	if omit, err := DigestOmitWhy(); err != nil || !omit {
		t.Fatalf("DigestOmitWhy after true = %v, %v", omit, err)
	}
	d, err = Digest("codex")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(d, "(why:") {
		t.Fatalf("digest still contains (why:):\n%s", d)
	}
	if !strings.Contains(d, "- Use pnpm") || !strings.Contains(d, "- Keep commits small") {
		t.Fatalf("omitting why should fit both entries within budget:\n%s", d)
	}
	// stored Why remains intact on disk and in All()/Get()
	if got, err := Get(m1.ID); err != nil || got.Why != strings.TrimSpace(why1) {
		t.Fatalf("stored Why lost: got %q (%v)", got.Why, err)
	}
	// subsequent Publish keeps the setting
	if changed, err := Publish(); err != nil || changed {
		t.Fatalf("re-publish after omitWhy: changed=%v err=%v", changed, err)
	}
	// toggling back off restores "(why: ...)"
	changed, err = SetDigestOmitWhy(false)
	if err != nil || !changed {
		t.Fatalf("SetDigestOmitWhy(false): changed=%v err=%v", changed, err)
	}
	if d, err = Digest("codex"); err != nil || !strings.Contains(d, "(why: ") {
		t.Fatalf("turning omitWhy off did not restore why suffix:\n%s (%v)", d, err)
	}
}
