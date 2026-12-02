package gui

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/yetone/magpie/internal/library"
	"github.com/yetone/magpie/internal/memory"
)

func expectedMemoryTabView(t *testing.T) memoryView {
	t.Helper()
	owner := memory.Owner()
	ms, ps, err := owner.All()
	if err != nil {
		t.Fatalf("All: %v", err)
	}
	omitWhy, err := memory.DigestOmitWhy()
	if err != nil {
		t.Fatalf("DigestOmitWhy: %v", err)
	}
	on, agents, err := library.MemoryInInstructions()
	if err != nil {
		t.Fatalf("MemoryInInstructions: %v", err)
	}
	if ms == nil {
		ms = []*memory.Memory{}
	}
	if ps == nil {
		ps = map[string]*memory.Project{}
	}
	sg, err := owner.Suggest()
	if err != nil {
		t.Fatalf("Suggest: %v", err)
	}
	if sg == nil {
		sg = []memory.Suggestion{}
	}
	return memoryView{
		Memories:      ms,
		Projects:      ps,
		Digest:        on,
		DigestOmitWhy: omitWhy,
		Agents:        agents,
		Suggestions:   sg,
		GlobalKinds:   memory.GlobalKinds,
	}
}

func assertMemoryViewJSONParity(t *testing.T, raw []byte, want memoryView) {
	t.Helper()
	wantRaw, err := json.Marshal(want)
	if err != nil {
		t.Fatalf("marshal expected: %v", err)
	}
	var gotObj, wantObj any
	if err := json.Unmarshal(raw, &gotObj); err != nil {
		t.Fatalf("unmarshal got: %v\n%s", err, raw)
	}
	if err := json.Unmarshal(wantRaw, &wantObj); err != nil {
		t.Fatalf("unmarshal want: %v", err)
	}
	if !reflect.DeepEqual(gotObj, wantObj) {
		t.Fatalf("memory view JSON mismatch\ngot:  %s\nwant: %s", raw, wantRaw)
	}
}

func TestMemoryViewP18ParityAndSuggestOrder(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	mux := http.NewServeMux()
	memoryRoutes(mux)

	projAlpha := &memory.Project{Key: "alpha", Name: "Alpha", Roots: []string{"/tmp/alpha"}}
	projBeta := &memory.Project{Key: "beta", Name: "Beta", Roots: []string{"/tmp/beta"}}
	scopeAlpha := memory.ScopeOf(projAlpha)
	scopeBeta := memory.ScopeOf(projBeta)

	sharedText := "Always run gofmt before committing changes."
	prefKind := memory.Preference
	if _, _, err := memory.Save(memory.Input{Scope: &scopeAlpha, Kind: &prefKind, Text: &sharedText}, memory.FromUser, nil, projAlpha); err != nil {
		t.Fatal(err)
	}
	if _, _, err := memory.Save(memory.Input{Scope: &scopeBeta, Kind: &prefKind, Text: &sharedText}, memory.FromUser, nil, projBeta); err != nil {
		t.Fatal(err)
	}

	declinedText := "Keep temporary build folders outside the repository."
	declinedA, _, err := memory.Save(memory.Input{Scope: &scopeAlpha, Kind: &prefKind, Text: &declinedText}, memory.FromUser, nil, projAlpha)
	if err != nil {
		t.Fatal(err)
	}
	declinedB, _, err := memory.Save(memory.Input{Scope: &scopeBeta, Kind: &prefKind, Text: &declinedText}, memory.FromUser, nil, projBeta)
	if err != nil {
		t.Fatal(err)
	}
	declinedKey := memory.ToGlobal + ":" + declinedA.ID + "," + declinedB.ID
	if declinedB.ID < declinedA.ID {
		declinedKey = memory.ToGlobal + ":" + declinedB.ID + "," + declinedA.ID
	}
	if err := memory.Decline(declinedKey); err != nil {
		t.Fatal(err)
	}

	// Two active procedures with equal Uses >= 5 where Created order (m_proc_a
	// before m_proc_b) is opposite to Updated-descending order (m_proc_b before
	// m_proc_a). Suggest must be computed before All's in-place Updated sort.
	procAFile := "---\nkind: procedure\nscope: global\nstatus: active\norigin: user\ncreated: 2026-01-01T00:00:01Z\nupdated: 2026-01-01T00:00:01Z\n---\n\nRun unit tests before opening a pull request.\n"
	procBFile := "---\nkind: procedure\nscope: global\nstatus: active\norigin: user\ncreated: 2026-01-02T00:00:01Z\nupdated: 2026-01-03T00:00:01Z\n---\n\nVerify changelog entries before tagging a release.\n"
	procAPath := filepath.Join(memory.Dir(), "m_proc_a.md")
	procBPath := filepath.Join(memory.Dir(), "m_proc_b.md")
	if err := os.WriteFile(procAPath, []byte(procAFile), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(procBPath, []byte(procBFile), 0o600); err != nil {
		t.Fatal(err)
	}
	timeA := time.Date(2026, 1, 1, 0, 0, 1, 0, time.UTC)
	timeB := time.Date(2026, 1, 3, 0, 0, 1, 0, time.UTC)
	if err := os.Chtimes(procAPath, timeA, timeA); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(procBPath, timeB, timeB); err != nil {
		t.Fatal(err)
	}

	metaPath := filepath.Join(memory.Dir(), "meta.json")
	metaRaw, err := os.ReadFile(metaPath)
	if err != nil {
		t.Fatal(err)
	}
	var metaDoc map[string]any
	if err := json.Unmarshal(metaRaw, &metaDoc); err != nil {
		t.Fatal(err)
	}
	sumA := sha256.Sum256([]byte(procAFile))
	sumB := sha256.Sum256([]byte(procBFile))
	written, _ := metaDoc["written"].(map[string]any)
	if written == nil {
		written = map[string]any{}
	}
	written["m_proc_a"] = hex.EncodeToString(sumA[:])
	written["m_proc_b"] = hex.EncodeToString(sumB[:])
	metaDoc["written"] = written
	metaDoc["used"] = map[string]any{
		"m_proc_a": map[string]any{"at": "2026-01-03T00:00:01Z", "uses": 6},
		"m_proc_b": map[string]any{"at": "2026-01-03T00:00:01Z", "uses": 6},
	}
	metaOut, err := json.Marshal(metaDoc)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(metaPath, metaOut, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := memory.SetDigestOmitWhy(true); err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/api/memory", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/memory: %d %s", rec.Code, rec.Body)
	}
	want := expectedMemoryTabView(t)
	assertMemoryViewJSONParity(t, rec.Body.Bytes(), want)

	var got memoryView
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	var skillKeys []string
	for _, sg := range got.Suggestions {
		if sg.To == memory.ToSkill {
			skillKeys = append(skillKeys, sg.Key)
		}
	}
	wantSkillOrder := []string{memory.ToSkill + ":m_proc_a", memory.ToSkill + ":m_proc_b"}
	if !reflect.DeepEqual(skillKeys, wantSkillOrder) {
		t.Fatalf("skill suggestion order = %v, want %v", skillKeys, wantSkillOrder)
	}
	idxA, idxB := -1, -1
	for idx, item := range got.Memories {
		if item.ID == "m_proc_a" {
			idxA = idx
		}
		if item.ID == "m_proc_b" {
			idxB = idx
		}
	}
	if idxB < 0 || idxA < 0 || idxB >= idxA {
		t.Fatalf("expected m_proc_b before m_proc_a in Updated-sorted memories, got idxB=%d idxA=%d", idxB, idxA)
	}

	// Hand-edit control: direct file edit flips origin to user and stays in parity.
	handEdited := strings.Replace(procAFile, "Run unit tests", "Run targeted unit tests", 1)
	if err := os.WriteFile(procAPath, []byte(handEdited), 0o600); err != nil {
		t.Fatal(err)
	}
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/api/memory", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/memory after hand edit: %d %s", rec.Code, rec.Body)
	}
	assertMemoryViewJSONParity(t, rec.Body.Bytes(), expectedMemoryTabView(t))

	// Mutation response parity via POST /api/memory/digest.
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("POST", "/api/memory/digest", strings.NewReader(`{"omitWhy":false}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/memory/digest: %d %s", rec.Code, rec.Body)
	}
	assertMemoryViewJSONParity(t, rec.Body.Bytes(), expectedMemoryTabView(t))
}

func TestMemoryViewP18EmptyJSONAndLibraryError(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	mux := http.NewServeMux()
	memoryRoutes(mux)

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/api/memory", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("empty GET /api/memory: %d %s", rec.Code, rec.Body)
	}
	var rawMap map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &rawMap); err != nil {
		t.Fatalf("decode raw JSON: %v", err)
	}
	if string(rawMap["memories"]) != "[]" {
		t.Fatalf("memories = %s, want []", rawMap["memories"])
	}
	if string(rawMap["projects"]) != "{}" {
		t.Fatalf("projects = %s, want {}", rawMap["projects"])
	}
	if string(rawMap["suggestions"]) != "[]" {
		t.Fatalf("suggestions = %s, want []", rawMap["suggestions"])
	}
	if string(rawMap["digestOmitWhy"]) != "false" {
		t.Fatalf("digestOmitWhy = %s, want false", rawMap["digestOmitWhy"])
	}

	// Library error propagation: corrupt library.json must fail GET /api/memory.
	libPath := filepath.Join(filepath.Dir(memory.Dir()), "library.json")
	if err := os.MkdirAll(filepath.Dir(libPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(libPath, []byte("{not-json"), 0o600); err != nil {
		t.Fatal(err)
	}
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/api/memory", nil))
	if rec.Code == http.StatusOK {
		t.Fatalf("expected error from corrupt library.json, got 200: %s", rec.Body)
	}
}
