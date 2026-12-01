package sessions

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A listing's titler asks once whether magpie recorded anything: with
// nothing recorded, each of its many sessions costs nothing, not a Stat and
// a folder name (#2278). Once something is recorded, a titler made after
// finds the title as GatewayTitle does.
func TestGatewayTitlerAsksOnce(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if _, err := os.Stat(gatewayDir()); err == nil {
		t.Fatal("a fresh config folder has recordings")
	}
	title := GatewayTitler()
	if n := testing.AllocsPerRun(100, func() { _ = title("pi", "ses_1") }); n != 0 {
		t.Fatalf("a session's title with nothing recorded made %v allocations", n)
	}
	if err := SetGatewayRecording(true, false); err != nil {
		t.Fatal(err)
	}
	turn := GatewayTurn{Agent: "pi", Session: "ses_1", Time: time.Now().UTC(),
		Input: []Part{{Role: "user", Kind: "text", Text: "Deploy the staging server"}}}
	if err := SaveGatewayTurn(turn); err != nil {
		t.Fatal(err)
	}
	title = GatewayTitler()
	if got := title("pi", "ses_1"); got != "Deploy the staging server" || got != GatewayTitle("pi", "ses_1") {
		t.Fatalf("titler's title %q, GatewayTitle's %q", got, GatewayTitle("pi", "ses_1"))
	}
	if got := title("pi", "ses_2"); got != "" {
		t.Fatalf("another session's title %q", got)
	}
}

func TestGatewayTitlerReusesBoundaryScanUntilCutoffOrFileChanges(t *testing.T) {
	gatewayHome(t)
	if err := SetGatewayRecording(true, false); err != nil {
		t.Fatal(err)
	}
	gatewayKeep(t, -1, -1)
	now := time.Now().UTC().Truncate(24 * time.Hour).Add(12 * time.Hour)
	cutoff := now.Add(-24 * time.Hour)
	const id = "boundary-cache"
	for range gatewayTitleLines + 1 {
		gatewaySay(t, id, cutoff.Add(-time.Minute), "Expired prompt")
	}
	// Leave the first file without a retained title so append must
	// invalidate a cached empty result.
	gatewayKeep(t, 1, -1)
	path := filepath.Join(gatewayDir(), cutoff.Format(time.DateOnly), gatewayIdentity("pi", id), "turns.jsonl")
	titleAt := func(at time.Time) string { return gatewayTitlerAt(at)("pi", id) }
	if got := titleAt(now); got != "" {
		t.Fatalf("expired-only title = %q", got)
	}
	first := gatewayTitles[path]
	if first.expiredBytes == 0 || !first.cutoff.Equal(cutoff) {
		t.Fatal("long expired prefix was not memoized")
	}
	if got := titleAt(now.Add(time.Second)); got != "" {
		t.Fatalf("cached empty title = %q", got)
	}
	if !gatewayTitles[path].cutoff.Equal(cutoff) {
		t.Fatal("advancing cutoff rescanned the same expired prefix")
	}

	gatewayKeep(t, -1, -1)
	gatewaySay(t, id, cutoff.Add(time.Minute), "First retained")
	gatewaySay(t, id, cutoff.Add(2*time.Minute), "Other retained")
	gatewayKeep(t, 1, -1)
	if got := titleAt(now); got != "First retained" {
		t.Fatalf("title after append = %q", got)
	}
	if got := titleAt(now.Add(time.Minute)); got != "First retained" {
		t.Fatalf("title exactly at cutoff = %q", got)
	}
	if got := titleAt(now.Add(time.Minute + time.Second)); got != "Other retained" {
		t.Fatalf("title after cutoff advanced = %q", got)
	}

	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	replacement := filepath.Join(t.TempDir(), "replacement")
	changed := strings.ReplaceAll(string(body), "Other retained", "Fresh retained")
	if changed == string(body) || len(changed) != len(body) {
		t.Fatal("replacement must change the title without changing size")
	}
	if err := os.WriteFile(replacement, []byte(changed), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(replacement, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(replacement, path); err != nil {
		t.Fatal(err)
	}
	if got := titleAt(now.Add(time.Minute + time.Second)); got != "Fresh retained" {
		t.Fatalf("title after same-size, same-mtime replacement = %q", got)
	}
	if got := titleAt(now); got != "First retained" {
		t.Fatalf("title after cutoff moved backwards = %q", got)
	}
}
