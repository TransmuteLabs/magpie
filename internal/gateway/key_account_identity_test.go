package gateway

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yetone/magpie/internal/access"
	"github.com/yetone/magpie/internal/provider"
)

func TestRestrictedAccountSelectionRequiresCurrentIdentity(t *testing.T) {
	fresh(t)
	path := filepath.Join(filepath.Dir(provider.Path()), "logins.json")
	healthy := []byte(`[{"agent":"codex","user":"reader@example.test","id":"reader-id"}]`)
	write := func(contents []byte) {
		t.Helper()
		if err := os.WriteFile(path, contents, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	write(healthy)
	p := provider.Provider{ID: "codex", Account: &provider.Account{Agent: "codex", User: "reader@example.test"}}
	selected := candidate{p: p, model: "sample"}
	who := access.Identity{Accounts: []string{"codex/reader-id"}}
	group := provider.Group{Name: "Sample", Accounts: who.Accounts}
	member := provider.Member{Account: who.Accounts[0]}
	req := httptest.NewRequest(http.MethodPost, CodexPath+"/responses/compact", nil)
	req = req.WithContext(access.WithIdentity(req.Context(), who))

	if got := p.AccountID(); got != "reader-id" {
		t.Fatalf("display account ID = %q", got)
	}
	release := provider.Hold()
	defer release()

	check := func(phase string, allowed bool) {
		t.Helper()
		current := provider.CurrentAccountIDs(t.Context())
		plan := planned{
			held:      []candidate{selected},
			capped:    []candidate{selected},
			unlisted:  []candidate{selected},
			unlistedW: []Weighed{{}},
		}
		retained, filtered, _ := allowedCandidates(t.Context(), who, []candidate{selected}, plan, map[string]bool{"codex/sample": true})
		_, compactHeld := compactSigninHeld(req, "sample", &p)
		for path, got := range map[string]bool{
			"candidate": accountAllowed(t.Context(), who, selected.p, current),
			"plan":      len(retained) == 1,
			"held":      len(filtered.held) == 1,
			"capped":    len(filtered.capped) == 1,
			"unlisted":  len(filtered.unlisted) == 1,
			"group":     groupHeld(t.Context(), selected, []provider.Group{group}, current) == "",
			"member":    memberHeld(t.Context(), selected, member, group, current) == "",
			"compact":   !compactHeld,
		} {
			if got != allowed {
				t.Errorf("%s: %s allowed = %v, want %v", phase, path, got, allowed)
			}
		}
	}
	check("current ID", true)
	write([]byte(`[`))
	check("unavailable current ID", false)
	withoutAccount := access.Identity{Accounts: []string{"codex/!reader-id"}}
	if accountAllowed(t.Context(), withoutAccount, p, provider.CurrentAccountIDs(t.Context())) {
		t.Error("an unknown identity passed an account exclusion")
	}
	unrelated := access.Identity{Accounts: []string{"custom/another-id"}}
	if !accountAllowed(t.Context(), unrelated, p, func(provider.Provider) (string, bool) {
		t.Error("resolved an account with no restrictions on its provider")
		return "", false
	}) {
		t.Error("an unrelated account restriction refused the provider")
	}
	write(healthy)
	check("readable again", true)
}

func TestRestrictedGatewayUsesCurrentAccountIdentity(t *testing.T) {
	heads := twoAccounts(t)
	server := New().Handler()
	keys, secrets := newCaller(t, "Held")
	if _, err := access.Update("accounts-key", access.Change{
		Key: keys[0].ID, Accounts: []string{"codex/spare@example.com"},
	}); err != nil {
		t.Fatal(err)
	}
	call := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/responses",
			strings.NewReader(`{"model":"codex/gpt-5.5","stream":true,"input":"ping"}`))
		req.Header.Set("Authorization", "Bearer "+secrets[0])
		res := httptest.NewRecorder()
		server.ServeHTTP(res, req)
		return res
	}
	expectSpare := func(phase string) {
		t.Helper()
		*heads = nil
		res := call()
		if res.Code != http.StatusOK || !strings.Contains(res.Body.String(), "from acct-2") ||
			len(*heads) != 1 || (*heads)[0].Get("Chatgpt-Account-Id") != "acct-2" {
			t.Fatalf("%s: status %d, upstream calls %d, body %s", phase, res.Code, len(*heads), res.Body.String())
		}
	}
	expectSpare("valid current records")
	path := filepath.Join(filepath.Dir(provider.Path()), "logins.json")
	loginFile, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	release := provider.Hold()
	defer release()
	if err := os.WriteFile(path, []byte(`[`), 0o600); err != nil {
		t.Fatal(err)
	}
	*heads = nil
	res := call()
	if res.Code != http.StatusForbidden || len(*heads) != 0 {
		t.Errorf("damaged current records: status %d, upstream calls %d, body %s", res.Code, len(*heads), res.Body.String())
	}
	if err := os.WriteFile(path, loginFile, 0o600); err != nil {
		t.Fatal(err)
	}
	expectSpare("current records repaired")
}

func TestGroupAndMediaPlanningUsesRequestContextIdentity(t *testing.T) {
	fresh(t)
	path := filepath.Join(filepath.Dir(provider.Path()), "logins.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`[{"agent":"codex","user":"reader@example.test","id":"reader-id"}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	s := New()
	p := provider.Provider{ID: "codex", Account: &provider.Account{Agent: "codex", User: "reader@example.test"}}
	other := provider.Provider{ID: "other", Key: "other-key", Chat: "https://other.example.test/v1"}
	group := provider.Group{ID: "sample", Name: "Sample", Routing: provider.Ordered, Accounts: []string{"codex/reader-id"}}
	member := provider.Member{ID: "codex/sample", Path: []string{"codex/sample"}, Provider: p, Model: "sample", Account: "codex/reader-id"}
	groupMember := provider.Member{ID: "codex/sample", Path: []string{"codex/sample"}, Via: []provider.Group{group}, Provider: p, Model: "sample"}
	fallbackMember := provider.Member{ID: "other/other-model", Path: []string{"other/other-model"}, Provider: other, Model: "other-model"}

	canceled, cancel := context.WithCancel(t.Context())
	cancel()

	if cs, pl := s.planGroupContext(t.Context(), group, []provider.Member{member}, provider.Chat, nil); len(cs) != 1 || len(pl.left) != 0 {
		t.Fatalf("healthy planGroupContext: candidates=%d left=%d", len(cs), len(pl.left))
	}
	if cs, pl := s.planGroupContext(canceled, group, []provider.Member{member}, provider.Chat, nil); len(cs) != 0 || len(pl.left) != 1 || !pl.left[0].Held {
		t.Fatalf("canceled planGroupContext: candidates=%d left=%+v", len(cs), pl.left)
	}
	if cs, pl := s.planGroupContext(t.Context(), group, []provider.Member{groupMember}, provider.Chat, nil); len(cs) != 1 || len(pl.left) != 0 {
		t.Fatalf("healthy group-held planGroupContext: candidates=%d left=%d", len(cs), len(pl.left))
	}
	if cs, pl := s.planGroupContext(canceled, group, []provider.Member{groupMember}, provider.Chat, nil); len(cs) != 0 || len(pl.left) != 1 || !pl.left[0].Held {
		t.Fatalf("canceled group-held planGroupContext: candidates=%d left=%+v", len(cs), pl.left)
	}

	var healthyFallback planned
	if cs := s.planFallbackGroup(t.Context(), group, []provider.Member{member}, provider.Chat, &healthyFallback, nil); len(cs) != 1 || len(healthyFallback.left) != 0 {
		t.Fatalf("healthy planFallbackGroup: candidates=%d left=%d", len(cs), len(healthyFallback.left))
	}
	var canceledFallback planned
	if cs := s.planFallbackGroup(canceled, group, []provider.Member{member}, provider.Chat, &canceledFallback, nil); len(cs) != 0 || len(canceledFallback.left) != 1 || !canceledFallback.left[0].Held {
		t.Fatalf("canceled planFallbackGroup: candidates=%d left=%+v", len(cs), canceledFallback.left)
	}

	drawGroup := provider.Group{ID: "draw", Name: "Draw", Routing: provider.Ordered}
	makes := func(provider.Provider, string) bool { return true }
	healthyTries := s.drawingTriesContext(t.Context(), drawGroup, []provider.Member{member, fallbackMember}, nil, makes)
	if len(healthyTries) != 2 || healthyTries[0].Provider.ID != "codex" {
		t.Fatalf("healthy drawingTriesContext = %+v", healthyTries)
	}
	canceledTries := s.drawingTriesContext(canceled, drawGroup, []provider.Member{member, fallbackMember}, nil, makes)
	if len(canceledTries) != 2 || canceledTries[0].Provider.ID != "other" {
		t.Fatalf("canceled drawingTriesContext = %+v", canceledTries)
	}
}

func TestExclusionProjectionFailsClosedWhenIdentityMissing(t *testing.T) {
	fresh(t)
	path := filepath.Join(filepath.Dir(provider.Path()), "logins.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`[{"agent":"codex","user":"other@example.test","id":"other-id"}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	p := provider.Provider{ID: "codex", Account: &provider.Account{Agent: "codex", User: "other@example.test"}}
	empty := provider.Provider{ID: "empty", Account: &provider.Account{Agent: "empty"}}
	local := provider.Provider{ID: "local"}
	exclude := access.Identity{KeyID: "k", Accounts: []string{"codex/!reader-id", "empty/!missing-id"}}

	if accountServesOn(t.Context(), exclude, p, "sample", nil) {
		t.Error("missing account refs passed an account exclusion on model projection")
	}
	if accountServesOn(t.Context(), exclude, p, "sample", []provider.AccountRef{{ID: "", User: "other@example.test"}}) {
		t.Error("empty account ID passed an account exclusion on model projection")
	}
	if !accountServesOn(t.Context(), exclude, local, "tiny", nil) {
		t.Error("unrelated keyless provider was refused by an exclusion on another provider")
	}
	if !accountServesOn(t.Context(), exclude, p, "sample", []provider.AccountRef{{ID: "other-id", User: "other@example.test"}}) {
		t.Error("non-excluded account was refused on model projection")
	}
	if accountAllowed(t.Context(), exclude, p, func(provider.Provider) (string, bool) { return "", true }) {
		t.Error("empty known account ID passed an account exclusion")
	}

	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	entries := []provider.Entry{
		{ID: "codex/sample", Provider: &p, Model: "sample"},
		{ID: "empty/sample", Provider: &empty, Model: "sample"},
		{ID: "local/tiny", Provider: &local, Model: "tiny"},
	}
	healthyReq := httptest.NewRequest(http.MethodGet, "/v1/models", nil).WithContext(access.WithIdentity(t.Context(), exclude))
	canceledReq := httptest.NewRequest(http.MethodGet, "/v1/models", nil).WithContext(access.WithIdentity(canceled, exclude))

	if !accountServesContext(t.Context(), exclude, p, "sample") {
		t.Error("healthy non-excluded account was refused by accountServesContext")
	}
	if accountServesContext(t.Context(), exclude, empty, "sample") {
		t.Error("missing account identity passed accountServesContext for an excluded provider")
	}
	if accountServesContext(canceled, exclude, p, "sample") {
		t.Error("canceled context passed accountServesContext for an excluded provider")
	}
	if got := keyAllowed(healthyReq, entries); len(got) != 2 || got[0].ID != "codex/sample" || got[1].ID != "local/tiny" {
		t.Fatalf("healthy keyAllowed = %+v, want codex/sample and local/tiny", got)
	}
	if got := keyAllowed(canceledReq, entries); len(got) != 0 {
		t.Fatalf("canceled keyAllowed = %d entries, want 0", len(got))
	}

	if err := provider.Save(provider.Provider{
		ID:     "relay",
		Name:   "Relay",
		Chat:   "http://127.0.0.1:1/v1",
		Key:    "kA",
		Keys:   []provider.KeyAccount{{Key: "kB", Name: "Bee"}, {Key: "kC", Name: "Sea"}},
		Models: []string{"m"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := provider.Save(provider.Provider{
		ID:     "local",
		Name:   "Local",
		Chat:   "http://127.0.0.1:1/v1",
		Models: []string{"tiny"},
	}); err != nil {
		t.Fatal(err)
	}
	quotaWho := access.Identity{KeyID: "k", Quotas: true, Accounts: []string{"relay/!" + provider.KeyID("kB")}}
	qs := newQuotaScope(quotaWho, []provider.Entry{
		{Provider: &provider.Provider{ID: "relay"}, Model: "m"},
		{Provider: &provider.Provider{ID: "local"}, Model: "tiny"},
	})
	if qs.card(t.Context(), "relay", "Bee") {
		t.Error("excluded key quota card was allowed")
	}
	if !qs.card(t.Context(), "relay", "Sea") {
		t.Error("non-excluded key quota card was refused")
	}
	if qs.card(t.Context(), "relay", "unknown") {
		t.Error("unknown account quota card passed an exclusion on its provider")
	}
	if !qs.card(t.Context(), "local", "anything") {
		t.Error("unrelated provider quota card was refused")
	}
	if qs.card(canceled, "relay", "Sea") {
		t.Error("canceled context passed quotaScope.card")
	}
	qs.refs["relay"] = nil
	if qs.card(t.Context(), "relay", "Sea") {
		t.Error("missing account refs passed quotaScope.card for an excluded provider")
	}
	qs.refs["relay"] = []provider.AccountRef{{ID: "", User: "Sea"}}
	if qs.card(t.Context(), "relay", "Sea") {
		t.Error("empty account ID passed quotaScope.card for an excluded provider")
	}
}

func TestFallbackAndSingleProviderPlanningUsesRequestContext(t *testing.T) {
	fresh(t)
	primary := provider.Provider{ID: "primary", Name: "Primary", Chat: "http://127.0.0.1:1/v1", Key: "k0", Models: []string{"p1"}}
	relay := provider.Provider{ID: "relay", Name: "Relay", Chat: "http://127.0.0.1:1/v1", Key: "kA", Models: []string{"m"}}
	decider := provider.Provider{ID: "decider", Name: "Decider", Decide: "http://127.0.0.1:1/v1", Key: "kD", Models: []string{"jev"}}
	if err := provider.Save(primary); err != nil {
		t.Fatal(err)
	}
	if err := provider.Save(relay); err != nil {
		t.Fatal(err)
	}
	relayAccount := "relay/" + provider.KeyID("kA")
	if err := provider.SaveGroup(provider.Group{
		ID:       "after",
		Name:     "After",
		Routing:  provider.Ordered,
		Members:  []string{"primary/p1", "relay/m"},
		Accounts: []string{relayAccount},
	}); err != nil {
		t.Fatal(err)
	}
	q, ok := groupsAfter(primary, "p1")
	if !ok {
		t.Fatal("groupsAfter did not attach fallback group")
	}

	s := New()
	canceled, cancel := context.WithCancel(t.Context())
	cancel()

	if cs, pl := s.planPausedContext(t.Context(), q, "p1", provider.Chat, nil, nil); len(cs) != 2 || cs[1].p.ID != "relay" || len(pl.left) != 0 {
		t.Fatalf("healthy groupsAfter planPausedContext: candidates=%d left=%+v", len(cs), pl.left)
	}
	if cs, pl := s.planPausedContext(canceled, q, "p1", provider.Chat, nil, nil); len(cs) != 1 || cs[0].p.ID != "primary" || len(pl.left) != 1 || !pl.left[0].Held {
		t.Fatalf("canceled groupsAfter planPausedContext: candidates=%d left=%+v", len(cs), pl.left)
	}
	if cs := s.candidatesContext(t.Context(), q, "p1", provider.Chat); len(cs) != 2 {
		t.Fatalf("healthy candidatesContext = %d, want 2", len(cs))
	}
	if cs := s.candidatesContext(canceled, q, "p1", provider.Chat); len(cs) != 1 {
		t.Fatalf("canceled candidatesContext = %d, want 1", len(cs))
	}
	if cs, _ := s.decideKeysContext(t.Context(), decider, "jev"); len(cs) != 1 || cs[0].p.ID != "decider" {
		t.Fatalf("healthy decideKeysContext = %d candidates, want 1", len(cs))
	}

	who := access.Identity{KeyID: "k", Accounts: []string{relayAccount}}
	healthyReq := httptest.NewRequest(http.MethodPost, "/v1/images/generations", nil).WithContext(access.WithIdentity(t.Context(), who))
	canceledReq := httptest.NewRequest(http.MethodPost, "/v1/images/generations", nil).WithContext(access.WithIdentity(canceled, who))

	if cs, code, _, _ := s.drawingAccounts(healthyReq, relay, "m", "relay/m"); code != 0 || len(cs) != 1 {
		t.Fatalf("healthy drawingAccounts: code=%d candidates=%d", code, len(cs))
	}
	if cs, code, _, _ := s.drawingAccounts(canceledReq, relay, "m", "relay/m"); code != http.StatusForbidden || len(cs) != 0 {
		t.Fatalf("canceled drawingAccounts: code=%d candidates=%d", code, len(cs))
	}
	if cs, code, _ := s.onKeys(healthyReq, relay, "m", "relay/m"); code != 0 || len(cs) != 1 {
		t.Fatalf("healthy onKeys: code=%d candidates=%d", code, len(cs))
	}
	if cs, code, _ := s.onKeys(canceledReq, relay, "m", "relay/m"); code != http.StatusForbidden || len(cs) != 0 {
		t.Fatalf("canceled onKeys: code=%d candidates=%d", code, len(cs))
	}
}
