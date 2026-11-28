package sessions

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/yetone/magpie/internal/extension"
	"github.com/yetone/magpie/internal/proc"
	sdk "github.com/yetone/magpie/pkg/extension"
)

func installDelegatedTranscriptFixture(t *testing.T, agent string, transcript bool, files map[string][]map[string]any) (*extension.Manager, string) {
	t.Helper()
	consentHome(t)
	if err := SetReads(nil, map[string]bool{agent: true}); err != nil {
		t.Fatal(err)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	distribution := t.TempDir()
	binary := "worker"
	if runtime.GOOS == "windows" {
		binary += ".exe"
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	command := proc.CommandContext(ctx, filepath.Join(runtime.GOROOT(), "bin", "go"), "build",
		"-mod=readonly", "-p=1", "-o", filepath.Join(distribution, binary), "./testdata/transcriptworker")
	command.Env = append(os.Environ(), "GOPROXY=off", "GOSUMDB=off", "GOTOOLCHAIN=local", "CGO_ENABLED=0")
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("build transcript fixture: %v\n%s", err, output)
	}
	manager := extension.Default()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := manager.Close(ctx); err != nil {
			t.Error(err)
		}
	})
	pluginID := "fixture.transcript-" + agent
	directory := ".fixture-transcript/" + agent
	manifest := sdk.Manifest{
		Schema:  1,
		ID:      pluginID,
		Version: "1.0.0",
		Runtime: "exec",
		Entry:   binary,
		Contract: sdk.Contract{
			Version:      sdk.APIVersion{Major: 1, Minor: 6},
			Capabilities: []sdk.Capability{sdk.SessionSource},
		},
		SessionSources: []sdk.SessionSourceDescriptor{{
			ID:         "history",
			Agent:      agent,
			Codec:      "fixture-jsonl",
			Container:  "jsonl",
			Transcript: transcript,
			Resume:     "none",
			Stores:     []sdk.SessionSourceStore{{Slot: "main", HomeRelativePath: directory}},
			Layout:     sdk.SessionSourceLayout{Kind: "flat", IDFrom: "filename-stem"},
		}},
	}
	body, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	writeHistoryAuthority(t, filepath.Join(distribution, sdk.ManifestFile), body)
	if _, err := manager.Install(t.Context(), distribution); err != nil {
		t.Fatal(err)
	}
	for name, rows := range files {
		path := filepath.Join(home, directory, name+".jsonl")
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		var data []byte
		for _, row := range rows {
			line, err := json.Marshal(row)
			if err != nil {
				t.Fatal(err)
			}
			data = append(data, line...)
			data = append(data, '\n')
		}
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return manager, pluginID
}

func TestDelegatedSourceTranscriptFullFindPagesAndCounted(t *testing.T) {
	const agent = "fixture-transcript"
	long := "LONG-START " + strings.Repeat("y", 12_000-len("LONG-START  TAIL-WORDS")) + " TAIL-WORDS"
	toolIn := strings.Repeat("z", 600) + " TOOL-END"
	manager, pluginID := installDelegatedTranscriptFixture(t, agent, true, map[string][]map[string]any{
		"whole": {
			{"title": "Delegated whole", "cwd": "/work/delegated", "at": "2026-11-12T12:00:00Z", "role": "user", "text": "turn 0"},
			{"role": "assistant", "kind": "text", "text": "turn 1"},
			{"role": "assistant", "kind": "tool_use", "name": "Bash", "text": toolIn},
			{"role": "assistant", "kind": "text", "text": "   "},
			{"role": "user", "text": long},
			{"role": "tool", "kind": "tool_result", "name": "Bash", "text": "early tool shared-needle"},
			{"role": "user", "text": "turn 2"},
			{"role": "assistant", "kind": "text", "text": "reply 2 with shared-needle"},
			{"role": "user", "text": "LAST-WORDS"},
		},
		"cut": {
			{"title": "Delegated cut", "cwd": "/work/delegated", "at": "2026-11-12T12:00:00Z", "role": "user", "text": "cut turn 0"},
			{"role": "assistant", "kind": "text", "text": "cut reply 0"},
			{"role": "user", "text": "cut turn 1"},
			{"role": "assistant", "kind": "text", "text": "cut reply 1"},
			{"role": "user", "text": "cut turn 2", "cut": true},
		},
	})

	s, found := Find(agent, "whole")
	if !found || s.source == nil {
		t.Fatalf("ordinary discovery did not admit delegated transcript fixture: %v", SessionSourceErrors())
	}
	cutSession, found := Find(agent, "cut")
	if !found || cutSession.source == nil {
		t.Fatalf("ordinary discovery did not admit cut delegated fixture: %v", SessionSourceErrors())
	}

	cut, err := ReadTranscript(s, ReadAsk{})
	if err != nil {
		t.Fatal(err)
	}
	whole, err := ReadTranscript(s, ReadAsk{Whole: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(cut.Parts) != 8 || len(whole.Parts) != 8 {
		t.Fatalf("%d parts cut, %d whole, want 8 each", len(cut.Parts), len(whole.Parts))
	}
	if p := cut.Parts[3]; len([]rune(p.Text)) != partMax || p.Cut != len([]rune(long))-partMax || strings.Contains(p.Text, "TAIL-WORDS") {
		t.Fatalf("default read did not cut long part at %d: %d runes, cut %d", partMax, len([]rune(p.Text)), p.Cut)
	}
	if w := whole.Parts[3]; w.Text != long || w.Cut != 0 {
		t.Fatalf("whole read truncated long part: %d runes, cut %d", len([]rune(w.Text)), w.Cut)
	}

	afterWhole, err := ReadTranscript(s, ReadAsk{From: 3, Whole: true})
	if err != nil || afterWhole.From != 3 || len(afterWhole.Parts) != 5 || afterWhole.Parts[0].Text != long || afterWhole.Parts[0].Cut != 0 || afterWhole.Next() != 0 {
		t.Fatalf("from 3 whole: err=%v from=%d parts=%d next=%d", err, afterWhole.From, len(afterWhole.Parts), afterWhole.Next())
	}

	atWhole, err := ReadTranscript(s, ReadAsk{Find: "tail-words", Whole: true})
	if err != nil || len(atWhole.Parts) != 8 || atWhole.Parts[3].Text != long {
		t.Fatalf("find whole past partMax: err=%v parts=%d", err, len(atWhole.Parts))
	}

	how := TextHow{
		From:  func(_ Session, n int) string { return fmt.Sprintf("from %d", n) },
		Whole: func(_ Session, n int) string { return fmt.Sprintf("whole from %d", n) },
	}
	text, err := SessionText(s, ReadAsk{}, how)
	if err != nil {
		t.Fatal(err)
	}
	wantCut := fmt.Sprintf("(cut: %d more characters of this message; whole from 3)", len(long)-partMax)
	if !strings.Contains(text, wantCut) || strings.Contains(text, "TAIL-WORDS") || strings.Contains(text, "TOOL-END") {
		t.Fatalf("default SessionText missing cut hint or leaked truncated text:\n%.600s", text)
	}
	text, err = SessionText(s, ReadAsk{Whole: true, MaxChars: TextReadMost}, how)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(text, "[3] user:\n"+long+"\n") || !strings.Contains(text, "TOOL-END") || strings.Contains(text, "(cut:") {
		t.Fatalf("whole SessionText missing full text or tool input")
	}
	foundText, err := SessionText(s, ReadAsk{Find: "shared-needle", MaxChars: TextReadMost}, how)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(foundText, "reply 2 with shared-needle") {
		t.Fatalf("find SessionText missing matched reply:\n%.600s", foundText)
	}

	var paged []Part
	for from, reads := 0, 0; ; reads++ {
		if reads > 16 {
			t.Fatal("delegated pagination did not terminate")
		}
		page, err := ReadTranscript(s, ReadAsk{From: from, MaxChars: 5000})
		if err != nil {
			t.Fatal(err)
		}
		if page.From != from || len(page.Parts) == 0 {
			t.Fatalf("page from %d: from=%d parts=%d", from, page.From, len(page.Parts))
		}
		paged = append(paged, page.Parts...)
		if from = page.Next(); from == 0 {
			break
		}
	}
	if len(paged) != 8 || paged[7].Text != "LAST-WORDS" {
		t.Fatalf("paged %d parts, last %.20q", len(paged), paged[len(paged)-1].Text)
	}
	if end, err := TranscriptAfter(s, 8); err != nil || len(end.Parts) != 0 || end.Cut {
		t.Fatalf("after end: err=%v parts=%d cut=%v", err, len(end.Parts), end.Cut)
	}

	if countedWhole, err := Counted(s, cut); err != nil || countedWhole.Turns != 0 || countedWhole.TurnsBefore != 0 {
		t.Fatalf("uncut session counted unexpectedly: err=%v turns=%d before=%d", err, countedWhole.Turns, countedWhole.TurnsBefore)
	}
	later, err := TranscriptAfter(s, 4)
	if err != nil {
		t.Fatal(err)
	}
	countedLater, err := Counted(s, later)
	if err != nil || countedLater.Turns != 4 || countedLater.TurnsBefore != 2 {
		t.Fatalf("counted from 4: err=%v turns=%d before=%d, want 4/2", err, countedLater.Turns, countedLater.TurnsBefore)
	}

	cutTr, err := TranscriptOf(cutSession)
	if err != nil || len(cutTr.Parts) != 5 || !cutTr.Cut {
		t.Fatalf("source-cut TranscriptOf: err=%v parts=%d cut=%v", err, len(cutTr.Parts), cutTr.Cut)
	}
	countedCut, err := Counted(cutSession, cutTr)
	if err != nil || countedCut.Turns != 3 || countedCut.TurnsBefore != 0 {
		t.Fatalf("source-cut Counted: err=%v turns=%d before=%d, want 3/0", err, countedCut.Turns, countedCut.TurnsBefore)
	}
	cutEnd, err := TranscriptAfter(cutSession, len(cutTr.Parts))
	if err != nil || len(cutEnd.Parts) != 0 || cutEnd.Cut || cutEnd.Next() != 0 {
		t.Fatalf("source-cut after end must terminate cleanly: err=%v parts=%d cut=%v next=%d", err, len(cutEnd.Parts), cutEnd.Cut, cutEnd.Next())
	}

	if err := manager.SetEnabled(t.Context(), pluginID, false); err != nil {
		t.Fatal(err)
	}
	if _, err := TranscriptOf(s); !errors.Is(err, extension.ErrActionChanged) {
		t.Fatalf("revoked TranscriptOf returned %v", err)
	}
	if _, err := TranscriptAt(s, "tail-words"); !errors.Is(err, extension.ErrActionChanged) {
		t.Fatalf("revoked TranscriptAt returned %v", err)
	}
	if _, err := TranscriptAfter(s, 3); !errors.Is(err, extension.ErrActionChanged) {
		t.Fatalf("revoked TranscriptAfter returned %v", err)
	}
	if _, err := Counted(cutSession, cutTr); !errors.Is(err, extension.ErrActionChanged) {
		t.Fatalf("revoked Counted returned %v", err)
	}
}

func TestDelegatedTranscriptPastTranscriptMaxPaginationFindAndCounted(t *testing.T) {
	const agent = "fixture-storage"
	manager, pluginID := installDelegatedTranscriptFixture(t, agent, true, map[string][]map[string]any{
		"long": {
			{"title": "Delegated long", "cwd": "/work/delegated", "at": "2026-11-12T12:00:00Z", "role": "user", "text": "seed"},
		},
	})
	s, found := Find(agent, "long")
	if !found || s.source == nil {
		t.Fatalf("ordinary discovery did not admit long delegated fixture: %v", SessionSourceErrors())
	}

	const turns = 120
	longTail := "LONG-TAIL " + strings.Repeat("y", 12_000-len("LONG-TAIL  TAIL-WORDS")) + " TAIL-WORDS"
	var parts []Part
	for i := range turns {
		switch i {
		case 0:
			parts = append(parts,
				Part{Role: "user", Kind: "text", Text: "ask 0"},
				Part{Role: "tool", Kind: "tool_result", Name: "Bash", Text: "early shared-marker " + strings.Repeat("out ", 1100)},
				Part{Role: "assistant", Kind: "text", Text: "answer 0"},
			)
		case turns - 2:
			parts = append(parts,
				Part{Role: "assistant", Kind: "text", Text: "   "},
				Part{Role: "user", Kind: "text", Text: "ask 118 with shared-marker"},
				Part{Role: "assistant", Kind: "text", Text: longTail},
				Part{Role: "assistant", Kind: "text", Text: "answer 118"},
			)
		case turns - 1:
			parts = append(parts,
				Part{Role: "user", Kind: "text", Text: "LAST-WORDS"},
				Part{Role: "tool", Kind: "tool_result", Name: "Bash", Text: "final tool"},
				Part{Role: "assistant", Kind: "text", Text: "final answer"},
			)
		default:
			parts = append(parts,
				Part{Role: "user", Kind: "text", Text: fmt.Sprintf("ask %d", i)},
				Part{Role: "tool", Kind: "tool_result", Name: "Bash", Text: strings.Repeat("out ", 1100)},
				Part{Role: "assistant", Kind: "text", Text: fmt.Sprintf("answer %d", i)},
			)
		}
	}
	const totalKept = turns * 3
	const lateSaidIndex = (turns - 2) * 3
	const longTailIndex = lateSaidIndex + 1
	const lastWordsIndex = (turns - 1) * 3

	sourceCut := false
	previous := readExtensionSourceParts
	readExtensionSourceParts = func(ctx context.Context, record *sessionSourceRecord) ([]Part, bool, error) {
		if err := checkSelectedSource(ctx, record); err != nil {
			return nil, false, err
		}
		return parts, sourceCut, nil
	}
	t.Cleanup(func() { readExtensionSourceParts = previous })

	first, err := TranscriptOf(s)
	if err != nil {
		t.Fatal(err)
	}
	if !first.Cut || first.From != 0 || len(first.Parts) == 0 || len(first.Parts) >= totalKept {
		t.Fatalf("first read: cut=%v from=%d parts=%d of %d", first.Cut, first.From, len(first.Parts), totalKept)
	}

	all := append([]Part{}, first.Parts...)
	for reads := 0; ; reads++ {
		if reads > totalKept {
			t.Fatal("delegated rest pagination never ended")
		}
		more, err := TranscriptAfter(s, len(all))
		if err != nil {
			t.Fatal(err)
		}
		if more.From != len(all) {
			t.Fatalf("from=%d, asked after %d", more.From, len(all))
		}
		all = append(all, more.Parts...)
		if !more.Cut {
			break
		}
		if len(more.Parts) == 0 {
			t.Fatal("cut with nothing read")
		}
	}
	if len(all) != totalKept || all[lastWordsIndex].Text != "LAST-WORDS" || all[totalKept-1].Text != "final answer" {
		t.Fatalf("read %d of %d parts, last-words=%q final=%q", len(all), totalKept, all[lastWordsIndex].Text, all[len(all)-1].Text)
	}
	if end, err := TranscriptAfter(s, totalKept); err != nil || len(end.Parts) != 0 || end.Cut {
		t.Fatalf("after end: err=%v parts=%d cut=%v", err, len(end.Parts), end.Cut)
	}

	at, err := TranscriptAt(s, "shared-marker")
	if err != nil {
		t.Fatal(err)
	}
	wantFrom := lateSaidIndex - transcriptLead
	if at.From != wantFrom || len(at.Parts) <= transcriptLead || at.Parts[transcriptLead].Text != "ask 118 with shared-marker" {
		t.Fatalf("TranscriptAt did not jump to late said hit: from=%d want=%d parts=%d", at.From, wantFrom, len(at.Parts))
	}

	atWhole, err := ReadTranscript(s, ReadAsk{Find: "tail-words", Whole: true})
	if err != nil {
		t.Fatal(err)
	}
	wantTailFrom := longTailIndex - transcriptLead
	if atWhole.From != wantTailFrom || len(atWhole.Parts) <= transcriptLead || atWhole.Parts[transcriptLead].Text != longTail || atWhole.Parts[transcriptLead].Cut != 0 {
		t.Fatalf("ReadTranscript Find+Whole past transcriptMax: from=%d want=%d", atWhole.From, wantTailFrom)
	}

	afterWhole, err := ReadTranscript(s, ReadAsk{From: longTailIndex, Whole: true})
	if err != nil || afterWhole.From != longTailIndex || len(afterWhole.Parts) == 0 || afterWhole.Parts[0].Text != longTail || afterWhole.Parts[0].Cut != 0 {
		t.Fatalf("ReadTranscript From+Whole past transcriptMax: err=%v from=%d parts=%d", err, afterWhole.From, len(afterWhole.Parts))
	}

	how := TextHow{From: func(_ Session, n int) string { return fmt.Sprintf("from %d", n) }}
	tailText, err := SessionText(s, ReadAsk{From: lastWordsIndex, MaxChars: TextReadMost}, how)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(tailText, "LAST-WORDS") || !strings.Contains(tailText, "final answer") || strings.Contains(tailText, "longer than is read at once") {
		t.Fatalf("SessionText at end past transcriptMax: %.400q", tailText)
	}

	countedFirst, err := Counted(s, first)
	if err != nil || countedFirst.Turns != turns || countedFirst.TurnsBefore != 0 {
		t.Fatalf("Counted(first): err=%v turns=%d before=%d, want %d/0", err, countedFirst.Turns, countedFirst.TurnsBefore, turns)
	}
	countedAt, err := Counted(s, at)
	wantBeforeAt := 0
	for _, p := range all[:at.From] {
		if turn(p) {
			wantBeforeAt++
		}
	}
	if err != nil || countedAt.Turns != turns || countedAt.TurnsBefore != wantBeforeAt || wantBeforeAt == 0 {
		t.Fatalf("Counted(at): err=%v turns=%d before=%d, want %d/%d", err, countedAt.Turns, countedAt.TurnsBefore, turns, wantBeforeAt)
	}
	n := len(first.Parts) + 3
	later, err := TranscriptAfter(s, n)
	if err != nil {
		t.Fatal(err)
	}
	countedLater, err := Counted(s, later)
	wantBeforeLater := 0
	for _, p := range all[:n] {
		if turn(p) {
			wantBeforeLater++
		}
	}
	if err != nil || countedLater.Turns != turns || countedLater.TurnsBefore != wantBeforeLater || wantBeforeLater == 0 {
		t.Fatalf("Counted(later): err=%v turns=%d before=%d, want %d/%d", err, countedLater.Turns, countedLater.TurnsBefore, turns, wantBeforeLater)
	}

	sourceCut = true
	lastPage, err := TranscriptAfter(s, lastWordsIndex)
	if err != nil || len(lastPage.Parts) != 3 || !lastPage.Cut {
		t.Fatalf("source-cut last non-empty page: err=%v parts=%d cut=%v", err, len(lastPage.Parts), lastPage.Cut)
	}
	pastEnd, err := TranscriptAfter(s, totalKept)
	if err != nil || len(pastEnd.Parts) != 0 || pastEnd.Cut {
		t.Fatalf("source-cut past end: err=%v parts=%d cut=%v", err, len(pastEnd.Parts), pastEnd.Cut)
	}

	if err := manager.SetEnabled(t.Context(), pluginID, false); err != nil {
		t.Fatal(err)
	}
	if _, err := TranscriptOf(s); !errors.Is(err, extension.ErrActionChanged) {
		t.Fatalf("revoked TranscriptOf returned %v", err)
	}
	if _, err := TranscriptAt(s, "shared-marker"); !errors.Is(err, extension.ErrActionChanged) {
		t.Fatalf("revoked TranscriptAt returned %v", err)
	}
	if _, err := TranscriptAfter(s, n); !errors.Is(err, extension.ErrActionChanged) {
		t.Fatalf("revoked TranscriptAfter returned %v", err)
	}
	if _, err := Counted(s, first); !errors.Is(err, extension.ErrActionChanged) {
		t.Fatalf("revoked Counted returned %v", err)
	}
}

func TestDelegatedSourceWithoutTranscriptReturnsErrNoTranscript(t *testing.T) {
	const agent = "fixture-no-transcript"
	installDelegatedTranscriptFixture(t, agent, false, map[string][]map[string]any{
		"only-summary": {
			{"title": "Summary only", "cwd": "/work/delegated", "at": "2026-11-12T12:00:00Z", "role": "user", "text": "hello"},
		},
	})
	s, found := Find(agent, "only-summary")
	if !found || s.source == nil {
		t.Fatalf("ordinary discovery did not admit summary-only fixture: %v", SessionSourceErrors())
	}
	if HasTranscript(agent) {
		t.Fatal("HasTranscript returned true for Transcript: false delegated source")
	}
	if _, err := TranscriptOf(s); !errors.Is(err, ErrNoTranscript) {
		t.Fatalf("TranscriptOf returned %v, want ErrNoTranscript", err)
	}
	if _, err := TranscriptAt(s, "hello"); !errors.Is(err, ErrNoTranscript) {
		t.Fatalf("TranscriptAt returned %v, want ErrNoTranscript", err)
	}
	if _, err := TranscriptAfter(s, 1); !errors.Is(err, ErrNoTranscript) {
		t.Fatalf("TranscriptAfter returned %v, want ErrNoTranscript", err)
	}
	if _, _, err := TurnsOf(s, 0); !errors.Is(err, ErrNoTranscript) {
		t.Fatalf("TurnsOf returned %v, want ErrNoTranscript", err)
	}
}
