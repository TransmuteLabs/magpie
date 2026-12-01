package sessions

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yetone/magpie/internal/settings"
)

// How long and how much recorded gateway conversations are kept is the
// user's to choose (wangdepan on X): settings.GatewayKeepDays and
// GatewayKeepMB, 7 days and 256 MiB while unset.

func gatewayKeep(t *testing.T, days, mb int) {
	t.Helper()
	s := settings.Load()
	s.GatewayKeepDays, s.GatewayKeepMB = days, mb
	if err := settings.Save(s); err != nil {
		t.Fatal(err)
	}
}

func gatewaySay(t *testing.T, session string, at time.Time, text string) {
	t.Helper()
	turn := GatewayTurn{Agent: "pi", Session: session, Time: at,
		Input: []Part{{Role: "user", Kind: "text", Text: text}}}
	if err := SaveGatewayTurn(turn); err != nil {
		t.Fatal(err)
	}
}

// a sparse file of n bytes in a session's folder of day at, last written at
func gatewayFile(t *testing.T, at time.Time, name string, n int64) string {
	t.Helper()
	dir := filepath.Join(gatewayDir(), at.UTC().Format(time.DateOnly), name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "turns.jsonl")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	err = f.Truncate(n)
	f.Close()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, at, at); err != nil {
		t.Fatal(err)
	}
	return path
}

func gone(path string) bool {
	_, err := os.Stat(path)
	return os.IsNotExist(err)
}

// Kept for ever with no limit, nothing is pruned: not a year's old turns,
// not more than the 256 MiB the store held before, not a deleted
// session's text in the trash. Its title and transcript read back.
func TestGatewayKeptForEverNeverPruned(t *testing.T) {
	gatewayHome(t)
	if err := SetGatewayRecording(true, false); err != nil {
		t.Fatal(err)
	}
	gatewayKeep(t, -1, -1)
	now := time.Now()
	old := now.Add(-400 * 24 * time.Hour)
	gatewaySay(t, "old", old, "Plan the migration")
	gatewaySay(t, "old", now, "And now?")
	gatewaySay(t, "trashed", old, "Throw this away")
	if _, err := DeleteGateway("pi", "trashed", "Throw this away", now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	big := []string{
		gatewayFile(t, now.Add(-2*time.Hour), "big1", gatewaySessionMax/2+1),
		gatewayFile(t, now.Add(-time.Hour), "big2", gatewaySessionMax/2+1),
	}
	if err := PruneGatewayConversations(now); err != nil {
		t.Fatal(err)
	}
	for _, path := range big {
		if gone(path) {
			t.Errorf("no limit, %s was pruned for its size", path)
		}
	}
	tr, err := GatewayTranscript("pi", "old")
	if err != nil || tr.Captured != 2 {
		t.Fatalf("kept for ever, a 400-day-old turn isn't read: %d captured, %v", tr.Captured, err)
	}
	if got := GatewayTitle("pi", "old"); got != "Plan the migration" {
		t.Errorf("kept for ever, the title read is %q", got)
	}
	if paths, _ := gatewayTrashFiles(); len(paths) == 0 {
		t.Error("kept for ever, a deleted session's text expired in the trash")
	}
}

// Raised from 7 days to 30, a turn 20 days old is saved, read, titled and
// kept by the pruning, as it wasn't at 7.
func TestGatewayKeepRaisedKeepsOlder(t *testing.T) {
	gatewayHome(t)
	if err := SetGatewayRecording(true, false); err != nil {
		t.Fatal(err)
	}
	gatewayKeep(t, 30, 0)
	now := time.Now()
	gatewaySay(t, "s", now.Add(-20*24*time.Hour), "Twenty days ago")
	if err := PruneGatewayConversations(now); err != nil {
		t.Fatal(err)
	}
	if tr, err := GatewayTranscript("pi", "s"); err != nil || tr.Captured != 1 {
		t.Fatalf("kept 30 days, a 20-day-old turn: %d captured, %v", tr.Captured, err)
	}
	if got := GatewayTitle("pi", "s"); got != "Twenty days ago" {
		t.Errorf("kept 30 days, the title read is %q", got)
	}
	// and 40 days on, it is gone
	if err := PruneGatewayConversations(now.Add(20 * 24 * time.Hour)); err != nil {
		t.Fatal(err)
	}
	if paths, _ := filepath.Glob(filepath.Join(gatewayDir(), "*", gatewayIdentity("pi", "s"))); len(paths) != 0 {
		t.Errorf("past its 30 days, kept: %v", paths)
	}
}

// Lowered, the next pruning removes what is past the new limits: the days
// before the new cutoff, and the oldest files until the rest fit, never a
// newer one. What is still in the limits reads back.
func TestGatewayKeepLoweredPrunes(t *testing.T) {
	gatewayHome(t)
	if err := SetGatewayRecording(true, false); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	gatewaySay(t, "s", now.Add(-3*24*time.Hour), "Three days ago")
	gatewaySay(t, "s", now, "Today")
	files := []string{
		gatewayFile(t, now.Add(-3*time.Hour), "a", 600<<10),
		gatewayFile(t, now.Add(-2*time.Hour), "b", 300<<10),
		gatewayFile(t, now.Add(-time.Hour), "c", 300<<10),
	}
	// under the defaults all of it stays
	if err := PruneGatewayConversations(now); err != nil {
		t.Fatal(err)
	}
	if tr, _ := GatewayTranscript("pi", "s"); tr.Captured != 2 {
		t.Fatalf("under 7 days, %d turns read", tr.Captured)
	}
	gatewayKeep(t, 1, 1)
	// read by the new cutoff at once, before any pruning
	if tr, _ := GatewayTranscript("pi", "s"); tr.Captured != 1 {
		t.Fatalf("lowered to a day, %d turns read before pruning", tr.Captured)
	}
	if err := PruneGatewayConversations(now); err != nil {
		t.Fatal(err)
	}
	if paths, _ := filepath.Glob(filepath.Join(gatewayDir(), now.Add(-3*24*time.Hour).UTC().Format(time.DateOnly), "*")); len(paths) != 0 {
		t.Errorf("lowered to a day, a 3-day-old day kept: %v", paths)
	}
	if !gone(files[0]) {
		t.Error("lowered to 1 MiB, the oldest file kept")
	}
	if gone(files[1]) || gone(files[2]) {
		t.Error("lowered to 1 MiB, a newer file that fits was removed")
	}
	if tr, err := GatewayTranscript("pi", "s"); err != nil || tr.Captured != 1 {
		t.Fatalf("after pruning, today's turn: %d captured, %v", tr.Captured, err)
	}
}

// With a limit under 256 MiB, one session's day can't be written past
// it either: the hourly pruning would remove the whole of it.
func TestGatewayKeepLimitsOneSession(t *testing.T) {
	gatewayHome(t)
	if err := SetGatewayRecording(true, false); err != nil {
		t.Fatal(err)
	}
	gatewayKeep(t, 0, 1)
	now := time.Now()
	dir := filepath.Join(gatewayDir(), now.UTC().Format(time.DateOnly), gatewayIdentity("pi", "s"))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	line := fmt.Sprintf(`{"agent":"pi","session":"s","time":%q,"input":[{"role":"user","kind":"text","text":%q}]}`,
		now.UTC().Format(time.RFC3339Nano), strings.Repeat("x", (1<<20)-200))
	if err := os.WriteFile(filepath.Join(dir, "turns.jsonl"), []byte(line+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	turn := GatewayTurn{Agent: "pi", Session: "s", Time: now, Input: []Part{{Role: "user", Kind: "text", Text: "one more"}}}
	if err := SaveGatewayTurn(turn); err == nil {
		t.Error("a session's day written past a 1 MiB limit")
	}
	gatewayKeep(t, 0, -1)
	if err := SaveGatewayTurn(turn); err != nil {
		t.Errorf("no limit, the turn after 1 MiB refused: %v", err)
	}
}

func TestGatewayPruneStopsAfterRetentionRestoredDuringWalk(t *testing.T) {
	for _, tc := range []struct {
		name string
		days int
		mb   int
	}{
		{name: "age", days: 1, mb: -1},
		{name: "size", days: -1, mb: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gatewayHome(t)
			now := time.Now()
			old := gatewayFile(t, now.Add(-3*24*time.Hour), "old", 600<<10)
			newer := gatewayFile(t, now, "new", 600<<10)
			gatewayKeep(t, tc.days, tc.mb)
			policy := settings.Load()
			walk := func(root string, visit fs.WalkDirFunc) error {
				if err := filepath.WalkDir(root, visit); err != nil {
					return err
				}
				gatewayKeep(t, -1, -1)
				return nil
			}
			if err := pruneGatewayConversations(now, policy, walk); err != nil {
				t.Fatal(err)
			}
			for _, path := range []string{old, newer} {
				if _, err := os.Stat(path); err != nil {
					t.Errorf("restored retention must preserve %s: %v", path, err)
				}
			}
		})
	}
}

func TestGatewayPruneStopsAtQuotaWithinSecondBatch(t *testing.T) {
	gatewayHome(t)
	gatewayKeep(t, -1, 1)
	now := time.Now()
	// Four 256 KiB files fit. One deletion in the second batch reaches
	// the quota, leaving other candidates in that same batch.
	const keep = 4
	const remove = gatewayPruneBatch + 1
	var files []string
	for i := range remove + keep {
		at := now.Add(time.Duration(i-remove-keep) * time.Minute)
		files = append(files, gatewayFile(t, at, fmt.Sprintf("batch-%d", i), 256<<10))
	}
	if err := PruneGatewayConversations(now); err != nil {
		t.Fatal(err)
	}
	for i, path := range files {
		_, err := os.Stat(path)
		if i < remove {
			if !os.IsNotExist(err) {
				t.Errorf("candidate %d should be pruned: %v", i, err)
			}
		} else if err != nil {
			t.Errorf("candidate %d fits and should be kept: %v", i, err)
		}
	}
}

func TestGatewayPrunePreservesTrashAfterRetentionRestored(t *testing.T) {
	gatewayHome(t)
	if err := SetGatewayRecording(true, false); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	gatewayKeep(t, -1, -1)
	old := now.Add(-3 * 24 * time.Hour)
	gatewaySay(t, "trashed", old, "Keep this conversation")
	if _, err := DeleteGateway("pi", "trashed", "Keep this conversation", old); err != nil {
		t.Fatal(err)
	}
	paths, _ := gatewayTrashFiles()
	if len(paths) != 1 {
		t.Fatalf("expected one trashed day, got %v", paths)
	}
	gatewayKeep(t, 1, -1)
	policy := settings.Load()
	gatewayKeep(t, -1, -1)
	if err := pruneGatewayConversations(now, policy, filepath.WalkDir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(paths[0]); err != nil {
		t.Fatalf("restored retention must preserve trash: %v", err)
	}
}

func TestGatewayTitlerFiltersExactRetentionBoundaryAfterCacheWarm(t *testing.T) {
	gatewayHome(t)
	if err := SetGatewayRecording(true, false); err != nil {
		t.Fatal(err)
	}
	gatewayKeep(t, -1, -1)
	now := time.Now().UTC().Truncate(24 * time.Hour).Add(12 * time.Hour)
	cutoff := now.Add(-24 * time.Hour)
	for i := range gatewayTitleLines + 1 {
		gatewaySay(t, "mixed", cutoff.Add(-time.Duration(gatewayTitleLines+1-i)*time.Minute), "Expired title")
	}
	gatewaySay(t, "mixed", cutoff, "Title at the cutoff")
	gatewaySay(t, "expired", cutoff.Add(-time.Minute), "Expired only")
	if got := gatewayTitlerAt(now)("pi", "mixed"); got != "Expired title" {
		t.Fatalf("unlimited title = %q", got)
	}
	gatewayKeep(t, 1, -1)
	title := gatewayTitlerAt(now)
	if got := title("pi", "mixed"); got != "Title at the cutoff" {
		t.Errorf("boundary title = %q, want retained prompt", got)
	}
	if got := title("pi", "expired"); got != "" {
		t.Errorf("expired title = %q, want empty", got)
	}
	gatewayKeep(t, -1, -1)
	if got := gatewayTitlerAt(now)("pi", "mixed"); got != "Expired title" {
		t.Errorf("restored unlimited title = %q", got)
	}
}
