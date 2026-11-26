package plugin

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A renewal whose save failed lost what the vendor gave: plugin-auth.json
// still had the refresh token the vendor had spent, and the next renewal
// sent it again. A vendor that spends a refresh token once (MiniMax)
// answered invalid_grant, and the account was signed out (Tiemo404 on X).
// What the vendor gave is kept and saved at the next try, with nothing
// asked of the vendor again.
func TestRenewalWhoseSaveFailedIsSavedNotSpentAgain(t *testing.T) {
	sandbox(t)
	v := newRaceVendor(t)
	said := make(chan string, 16)
	OnSignIn(func(_, _, s string, _ *string) { said <- s })
	t.Cleanup(func() { OnSignIn(nil) })
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	key := raceAccount(t, ctx, "r1")

	// plugin-auth.json can't be replaced: the copy kept before each write
	// (plugin-auth.json.bak) is a folder, so every write fails
	unblock := blockRenewalSave(t)
	raceSend(ctx, key) // its renewal's save fails; the request may too
	Told()
	if exchanges, _ := v.seen(); len(exchanges) != 1 || exchanges[0] != "r1" {
		t.Fatalf("exchanges %v, want r1 once", exchanges)
	}
	if a := raceStored(key); a["refresh"] != "r1" {
		t.Fatalf("stored %v: the save was meant to fail", a)
	}
	select {
	case s := <-said:
		t.Fatalf("a renewal whose save failed said %q", s)
	default:
	}

	// the file can be written again: the next request saves what r1 gave
	unblock()
	if err := raceSend(ctx, key); err != nil {
		t.Fatal(err)
	}
	if s := waitSaid(t, said); s != "renewed" {
		exchanges, _ := v.seen()
		t.Fatalf("said %q after exchanges %v: the spent token was sent again", s, exchanges)
	}
	exchanges, auths := v.seen()
	if len(exchanges) != 1 {
		t.Fatalf("exchanges %v: the spent r1 was sent again", exchanges)
	}
	if a := raceStored(key); a["refresh"] != "r2" || a["access"] != "a-r2" {
		t.Fatalf("stored %v, want what r1 gave", a)
	}
	if len(auths) == 0 || auths[len(auths)-1] != "Bearer a-r2" {
		t.Fatalf("requests went with %v, want a-r2 last", auths)
	}
}

func TestUnsavedRenewalDoesNotCrossAuthEpochs(t *testing.T) {
	sandbox(t)
	vendor := newRaceVendor(t)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	key := raceAccount(t, ctx, "r1")
	original := savedEpoch(t, ctx, key)
	credentials := raceStored(key)
	delete(credentials, authEpochField)

	unblock := blockRenewalSave(t)
	reply, err := KeepSignedIn(ctx, "raceco", key)
	if err != nil || !reply.Due || reply.Renewed || !strings.HasPrefix(reply.Err, "saving the renewed sign-in: ") {
		t.Fatalf("renewal with blocked save = %+v, %v", reply, err)
	}
	unblock()

	if err := Restore(ctx, "raceco", key, credentials); err != nil {
		t.Fatal(err)
	}
	replacement := savedEpoch(t, ctx, key)
	if replacement == original {
		t.Fatal("the replacement sign-in did not get a new epoch")
	}
	vendor.mu.Lock()
	vendor.valid["r1"] = "r-new"
	vendor.mu.Unlock()

	if err := raceSend(ctx, key); err != nil {
		t.Fatal(err)
	}
	exchanges, auths := vendor.seen()
	if len(exchanges) != 2 || exchanges[0] != "r1" || exchanges[1] != "r1" {
		t.Fatalf("exchanges %v: the replacement sign-in reused the previous epoch's unsaved renewal", exchanges)
	}
	saved := raceStored(key)
	if saved[authEpochField] != replacement || saved["refresh"] != "r-new" || saved["access"] != "a-r-new" {
		t.Fatal("the replacement sign-in did not keep its own renewed credentials")
	}
	if len(auths) != 1 || auths[0] != "Bearer a-r-new" {
		t.Fatalf("requests went with %v, want only the replacement token", auths)
	}
}

func blockRenewalSave(t *testing.T) func() {
	t.Helper()
	backup := AuthPath() + ".bak"
	if err := os.RemoveAll(backup); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(backup, "held"), 0o700); err != nil {
		t.Fatal(err)
	}
	return func() {
		t.Helper()
		if err := os.RemoveAll(backup); err != nil {
			t.Fatal(err)
		}
	}
}
