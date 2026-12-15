package sessions

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// t3AgyProfile is where T3 Code's own Antigravity instance keeps agy's
// conversations under the T3 Code folder base (TestAgyCallsInT3Code).
func t3AgyProfile(base string) string {
	sum := sha256.Sum256([]byte("antigravity"))
	return filepath.Join(base, "userdata", "providers", "antigravity", hex.EncodeToString(sum[:]), "antigravity-acp")
}

func TestWSLT3AgyFollowsAccountingSelection(t *testing.T) {
	t.Setenv("T3CODE_HOME", "")
	home, _ := wslDistro(t)
	base := filepath.Join(home, ".t3")
	copyTree(t, "testdata/agy-t3", t3AgyProfile(base))
	var opens int
	WSLHomes = func() []WSLHome {
		return []WSLHome{{Distro: "Ubuntu", Home: home, Running: true, Open: func(path string) string {
			if path == base {
				opens++
			}
			return path
		}}}
	}
	refresh := func(read wslRead, wantOpens, wantRows int) {
		t.Helper()
		wslFilesAs(read.calls, read.agent)
		wslSettle()
		body, err := os.ReadFile(wslListPath())
		if err != nil {
			t.Fatal(err)
		}
		var listings map[string]*wslListing
		if err := json.Unmarshal(body, &listings); err != nil {
			t.Fatal(err)
		}
		rows := 0
		for _, entry := range listings["Ubuntu"].Files {
			if entry.Agent == "agy" && entry.Dir != "" {
				if entry.CallsOnly || !entry.ReadOnly {
					t.Fatalf("T3 conversation must be listed read only: %+v", entry)
				}
				rows++
			}
		}
		if opens != wantOpens || rows != wantRows {
			t.Fatalf("refresh %+v: T3 opens/rows = %d/%d, want %d/%d", read, opens, rows, wantOpens, wantRows)
		}
	}
	refresh(wslRead{"claude", false}, 0, 0)
	refresh(wslRead{"agy", false}, 0, 0)
	refresh(wslRead{"agy", true}, 1, 1)
	wslSess.Lock()
	delete(wslSess.listed, "claude")
	delete(wslSess.listed, "agy")
	wslSess.Unlock()
	refresh(wslRead{"claude", false}, 1, 1)
	refresh(wslRead{"agy", false}, 1, 1)
	refresh(wslRead{"agy", true}, 1, 1)
	if fs := wslFiles("agy"); len(fs) != 1 || !fs[0].readOnly {
		t.Fatalf("cached T3 history after a history-only refresh: %+v", fs)
	}
	if err := SetReads(new(bool), map[string]bool{"agy": false}); err != nil {
		t.Fatal(err)
	}
	if len(wslFiles("agy")) != 0 || len(wslCallFiles("agy")) != 0 {
		t.Fatal("cached T3 conversation still readable after revoking access")
	}
}

func agyCalls(t *testing.T) []Call {
	t.Helper()
	var out []Call
	for _, c := range Calls(time.Time{}) {
		if c.Agent == "agy" {
			out = append(out, c)
		}
	}
	return out
}

// tovelo on Discord: Antigravity in T3 Code, both run in WSL Ubuntu, wasn't
// on Usage, while a plain agy in the distro was. T3 Code there keeps agy's
// conversations in its profile under the distro's ~/.t3, which magpie on
// Windows didn't read. They count, with the distro, and are listed read
// only (as this computer's are, so Memory reads them: SSNQT on X), also
// from the listing kept on disk. Dirs names the distro's folder of T3
// Code's instances, not agy's own folder there.
func TestWSLAgyCallsInT3Code(t *testing.T) {
	t.Setenv("T3CODE_HOME", "")
	home, _ := wslDistro(t)
	copyTree(t, "testdata/agy-t3", t3AgyProfile(filepath.Join(home, ".t3")))

	check := func(when string) {
		t.Helper()
		got := agyCalls(t)
		if len(got) != 1 {
			t.Fatalf("%s: want the one model step of T3 Code's agy conversation in the distro, got %d: %+v", when, len(got), got)
		}
		at, _ := time.Parse(time.RFC3339, "2026-11-19T01:06:24Z")
		want := Tokens{Input: 1034, CacheRead: 200, Output: 56}
		if g := got[0]; !g.Time.Equal(at) || g.Session != "f8dd5efd-4ce8-499e-8359-ac13b3b2dd03" || g.Tokens != want {
			t.Errorf("%s: call %v %s %+v, want %v f8dd5efd-… %+v", when, g.Time, g.Session, g.Tokens, at, want)
		}
		var listed []Session
		for _, s := range List(0) {
			if s.Agent == "agy" {
				listed = append(listed, s)
			}
		}
		if len(listed) != 1 {
			t.Fatalf("%s: T3 Code's agy conversation listed as %d sessions, want one: %+v", when, len(listed), listed)
		}
		if s := listed[0]; s.ID != "f8dd5efd-4ce8-499e-8359-ac13b3b2dd03" || s.WSL != "Ubuntu" || !s.ReadOnly || s.Resume != "" {
			t.Errorf("%s: listed as %+v, want agy's id, the distro's, read only", when, s)
		}
	}
	check("first listing")
	wslSettle()
	dirs := Dirs()
	for _, d := range dirs {
		if strings.HasPrefix(d, home) && filepath.Base(d) == "antigravity-cli" {
			t.Errorf("Dirs() names %s, which T3 Code's agy profile isn't a sessions folder of", d)
		}
	}
	if want := filepath.Join(home, ".t3", "userdata", "providers", "antigravity"); !slices.Contains(dirs, want) {
		t.Errorf("Dirs() = %v, want %s", dirs, want)
	}

	// magpie starts again: the listing kept on disk is read first
	wslSettle()
	Saved()
	Reset()
	check("after a restart")
}

// A distro whose ~/.t3 is this computer's own (a link that distro.open
// opens on Windows' side) is read once, as this computer's: the distro's
// listing doesn't take its files in again (the calls, each with its
// message id, would come once anyway).
func TestWSLAgyInT3CodeLinkedOnce(t *testing.T) {
	t.Setenv("T3CODE_HOME", "")
	home, _ := wslDistro(t)
	own, _ := os.UserHomeDir()
	copyTree(t, "testdata/agy-t3", t3AgyProfile(filepath.Join(own, ".t3")))
	WSLHomes = func() []WSLHome {
		return []WSLHome{{Distro: "Ubuntu", Home: home, Running: true, Open: func(p string) string {
			if rel, err := filepath.Rel(filepath.Join(home, ".t3"), p); err == nil && filepath.IsLocal(rel) {
				return filepath.Join(own, ".t3", rel)
			}
			return p
		}}}
	}
	Reset()
	if n := len(agyCalls(t)); n != 1 {
		t.Fatalf("want the one call once, got %d", n)
	}
	wslSettle()
	if fs := wslCallFiles("agy"); len(fs) != 0 {
		t.Fatalf("this computer's T3 Code profile listed again as the distro's: %+v", fs)
	}
}
