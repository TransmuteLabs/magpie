package davsync

import (
	"context"
	"errors"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/yetone/magpie/internal/access"
	"github.com/yetone/magpie/internal/appdir"
	"github.com/yetone/magpie/internal/backup"
	"github.com/yetone/magpie/internal/provider"
)

// A computer joining a folder keeps the gateway keys it holds that the
// folder's store has never seen (#1714, 8ugMak1r): the store rides the
// settings part, and a first sync brings a part changed only on the server
// in whole. A key the folder holds by id or by value is the folder's; the
// default key follows the folder's settings; a key removed on the folder
// after the join still goes from every computer.
func TestGatewayKeysJoinKeepsUnseenKeys(t *testing.T) {
	fake := &fakeDAV{files: map[string][]byte{}, etags: map[string]string{}, dirs: map[string]bool{"/dav": true}, cond: true, putETag: true}
	srv := httptest.NewServer(fake)
	defer srv.Close()
	cfg := Config{URL: srv.URL + "/dav/", User: "me", Password: "pw", Passphrase: "gateway join fixture passphrase", Keys: true}
	a, b := newComputer(t), newComputer(t)
	use := func(c computer) {
		t.Helper()
		c.use(t)
		appdir.UseExecutable("")
		provider.ForgetAccounts()
	}
	t.Cleanup(provider.ForgetAccounts)
	now := func() {
		t.Helper()
		if err := Now(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	remote := func() backup.Bundle {
		t.Helper()
		fake.mu.Lock()
		data := append([]byte(nil), fake.files["/dav/magpie/magpie.magpie-backup"]...)
		fake.mu.Unlock()
		got, err := backup.Open(data, cfg.Passphrase)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	storeIDs := func(b backup.Bundle) []string {
		t.Helper()
		if b.GatewayKeys == nil {
			return nil
		}
		var ids []string
		for _, k := range *b.GatewayKeys {
			ids = append(ids, k.ID)
		}
		return ids
	}

	// Computer B configures sync first, with sharing's default key and
	// an older profile key record.
	use(b)
	if err := access.ConfigureLAN(true, false); err != nil {
		t.Fatal(err)
	}
	keysB, err := access.Export()
	if err != nil {
		t.Fatal(err)
	}
	if len(keysB) != 1 {
		t.Fatalf("fixture: computer B holds %d keys, want the default alone", len(keysB))
	}
	defaultB := keysB[0]
	const retired = "fixture-retired-profile-key"
	if _, err := access.Update("add-key", access.Change{Name: "Old profile copy", Secret: retired}); err != nil {
		t.Fatal(err)
	}
	if err := Configure(cfg); err != nil {
		t.Fatal(err)
	}
	now()

	// Computer A holds several gateway keys of its own and joins after.
	use(a)
	if err := access.ConfigureLAN(true, false); err != nil {
		t.Fatal(err)
	}
	laptop, err := access.Update("add-key", access.Change{Name: "Laptop"})
	if err != nil {
		t.Fatal(err)
	}
	who, ok := access.Authenticate(laptop)
	if !ok {
		t.Fatal("fixture: the added gateway key does not authenticate")
	}
	group := access.AccountGroup{ID: "laptop", Name: "Laptop accounts", Accounts: []string{"fixture/selected"}}
	if err := access.RestoreGroups([]access.AccountGroup{group}); err != nil {
		t.Fatal(err)
	}
	if _, err := access.Update("accounts-key", access.Change{Key: who.KeyID, Accounts: []string{"@" + group.ID}}); err != nil {
		t.Fatal(err)
	}
	own, err := access.Update("add-key", access.Change{Name: "Own", Secret: "fixture-own-client-key"})
	if err != nil {
		t.Fatal(err)
	}
	owner := strings.Repeat("f", 64)
	if _, _, err := access.SetAgentKey(owner, "Desktop", true); err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{retired, ""} {
		if _, err := access.Update("rotate-key", access.Change{Key: "agent-" + owner, Secret: value}); err != nil {
			t.Fatal(err)
		}
	}
	staysRetired := func(where string) {
		t.Helper()
		_, err := access.Check(retired)
		var refused *access.Refused
		if !access.Named(retired) || !errors.As(err, &refused) {
			t.Errorf("%s lost the profile credential retirement", where)
		}
	}
	staysRetired("before joining")
	if err := Configure(cfg); err != nil {
		t.Fatal(err)
	}
	now()
	if _, ok := access.Authenticate(laptop); !ok {
		t.Error("joining the folder destroyed this computer's own gateway key")
	}
	if _, ok := access.Authenticate(own); !ok {
		t.Error("joining the folder destroyed this computer's own named key value")
	}
	staysRetired("joining computer")
	if _, ok := access.Authenticate(defaultB.Secret); !ok {
		t.Error("joining did not bring the folder's default key in")
	}
	got := remote()
	if got.AccountGroups == nil || !slices.ContainsFunc(*got.AccountGroups, func(g access.AccountGroup) bool {
		return g.ID == group.ID && slices.Equal(g.Accounts, group.Accounts)
	}) {
		t.Error("the store pushed after the join lost the laptop's account group")
	}
	if got.GatewayKeys != nil && slices.ContainsFunc(*got.GatewayKeys, func(k access.Key) bool { return k.Secret == retired }) {
		t.Error("the store pushed after the join retained a stale profile credential")
	}
	ids := storeIDs(got)
	for _, want := range []string{defaultB.ID, who.KeyID} {
		if !slices.Contains(ids, want) {
			t.Errorf("the store pushed after the join lacks key %s; it holds %v", want, ids)
		}
	}

	// Computer B takes the joined keys in.
	use(b)
	now()
	if _, ok := access.Authenticate(own); !ok {
		t.Error("computer B did not receive computer A's key")
	}
	staysRetired("existing computer")
	if who, ok := access.Authenticate(laptop); !ok || !slices.Equal(who.Accounts, group.Accounts) {
		t.Error("computer B did not receive the laptop's account scope")
	}

	// A key removed after the join still goes from every computer.
	use(a)
	if _, err := access.Update("remove-key", access.Change{Key: who.KeyID}); err != nil {
		t.Fatal(err)
	}
	now()
	use(b)
	now()
	if _, ok := access.Authenticate(laptop); ok {
		t.Error("a key removed after the join came back on computer B")
	}
	if _, ok := access.Authenticate(own); !ok {
		t.Error("an unrelated key was lost on computer B")
	}
}

// A folder with no gateway-key store at all leaves a joining computer's
// keys as they are: nothing there replaces them.
func TestGatewayKeysJoinWithoutStoreKeepsKeys(t *testing.T) {
	fake := &fakeDAV{files: map[string][]byte{}, etags: map[string]string{}, dirs: map[string]bool{"/dav": true}, cond: true, putETag: true}
	srv := httptest.NewServer(fake)
	defer srv.Close()
	cfg := Config{URL: srv.URL + "/dav/", User: "me", Password: "pw", Passphrase: "gateway join fixture passphrase", Keys: true}
	a, b := newComputer(t), newComputer(t)
	use := func(c computer) {
		t.Helper()
		c.use(t)
		appdir.UseExecutable("")
		provider.ForgetAccounts()
	}
	t.Cleanup(provider.ForgetAccounts)
	now := func() {
		t.Helper()
		if err := Now(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	remote := func() backup.Bundle {
		t.Helper()
		fake.mu.Lock()
		data := append([]byte(nil), fake.files["/dav/magpie/magpie.magpie-backup"]...)
		fake.mu.Unlock()
		got, err := backup.Open(data, cfg.Passphrase)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}

	use(b)
	if err := Configure(cfg); err != nil {
		t.Fatal(err)
	}
	now()
	if got := remote(); got.GatewayKeys != nil {
		t.Fatal("fixture: the folder holds a gateway-key store")
	}

	use(a)
	if err := access.ConfigureLAN(true, false); err != nil {
		t.Fatal(err)
	}
	laptop, err := access.Update("add-key", access.Change{Name: "Laptop"})
	if err != nil {
		t.Fatal(err)
	}
	if err := Configure(cfg); err != nil {
		t.Fatal(err)
	}
	now()
	if _, ok := access.Authenticate(laptop); !ok {
		t.Error("joining a folder with no key store destroyed this computer's key")
	}
}
