package gui

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yetone/magpie/internal/settings"
	"github.com/yetone/magpie/internal/update"
)

// holdUpdateClock holds fetchOpen's clock at now for the test; the func
// it gives moves it on.
func holdUpdateClock(t *testing.T) func(time.Duration) {
	t.Helper()
	var mu sync.Mutex
	at := time.Now()
	old := updateNow
	updateNow = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return at
	}
	t.Cleanup(func() { updateNow = old })
	return func(d time.Duration) {
		mu.Lock()
		at = at.Add(d)
		mu.Unlock()
	}
}

// xianhongtao on Discord: "是不是可以考虑不要发这么频繁…一直更新我的流量都
// 受不了". magpie releases many times a day, and with downloads automatic
// every check that found a newer one downloaded the whole app again. Now
// one is downloaded by itself at most once a day, the newest out then; a
// check in between says it is out (found) and downloads nothing. Settings'
// Check, a click, downloads at once, and so does an urgent release. A
// restart doesn't start the day over: the last download is kept on disk.
func TestUpdateDownloadsOnceADay(t *testing.T) {
	sandboxHome(t)
	later := holdUpdateClock(t)
	body := []byte("new magpie")
	sum := sha256.Sum256(body)
	var latest, notes atomic.Value
	latest.Store("0.1.11")
	notes.Store("- faster")
	var downloads atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/notes" {
			w.Write([]byte(`{"releases":[]}`))
			return
		}
		if r.URL.Path == "/asset" {
			downloads.Add(1)
			w.Write(body)
			return
		}
		json.NewEncoder(w).Encode(update.Release{Version: latest.Load().(string), Notes: notes.Load().(string), Assets: map[string]update.Asset{
			update.BinaryAsset(): {URL: "http://" + r.Host + "/asset", Size: int64(len(body)), SHA256: hex.EncodeToString(sum[:])},
		}})
	}))
	t.Cleanup(srv.Close)
	t.Setenv("MAGPIE_UPDATE_FEED", srv.URL)
	t.Setenv("MAGPIE_NOTES_FEED", srv.URL+"/notes")
	old := Version
	Version = "0.1.10"
	defer func() { Version = old }()
	exe, err := update.Executable()
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(exe + ".new")
	fresh := func() *updater {
		u := &updater{exe: exe}
		u.self, _ = os.Stat(exe)
		t.Cleanup(u.notes.Wait)
		return u
	}
	u := fresh()
	expect := func(what, state, v string, n int32) {
		t.Helper()
		if j := u.json(); j.State != state || j.Latest != v || downloads.Load() != n {
			t.Fatalf("%s: %+v, %d downloads; want %s %s, %d", what, j, downloads.Load(), state, v, n)
		}
	}

	// the first: downloaded as found
	u.checkByClock()
	expect("first check", "ready", "0.1.11", 1)
	// a newer one an hour later: said out, the one waiting stays
	latest.Store("0.1.12")
	later(time.Hour)
	u.checkByClock()
	expect("an hour later", "ready", "0.1.11", 1)
	// the minute loop doesn't ask again for it meanwhile
	if fetchDue(settings.Settings{}, "found", false, fetchOpen(false, update.FetchedAt(), updateNow()), time.Time{}, updateNow()) {
		t.Fatal("the minute loop would fetch within the day")
	}

	// a restart into 0.1.11 (a new updater, the same disk): nothing is
	// waiting, and 0.1.12 is only said to be out until the day is over
	Version = "0.1.11"
	u = fresh()
	later(5 * time.Hour)
	u.checkByClock()
	expect("after a restart, within the day", "found", "0.1.12", 1)
	// a check nobody clicked for that isn't the clock's (the Update
	// channel or the proxy changed, the Version row over a stale answer):
	// the same
	if u.begin() {
		u.run()
	}
	expect("a check nobody clicked for", "found", "0.1.12", 1)

	// the day out: the clock's check downloads the newest out then
	latest.Store("0.1.13")
	later(update.FetchEvery)
	if !fetchDue(settings.Settings{}, "found", false, fetchOpen(false, update.FetchedAt(), updateNow()), time.Time{}, updateNow()) {
		t.Fatal("the minute loop doesn't fetch once the day is out")
	}
	u.checkByClock()
	expect("the day out", "ready", "0.1.13", 2)

	// within the next day, Settings' Check downloads at once
	latest.Store("0.1.14")
	later(time.Hour)
	u.checkByClock()
	expect("the clock, within the day", "ready", "0.1.13", 2)
	u.check()
	expect("Settings' Check", "ready", "0.1.14", 3)

	// and an urgent release is downloaded by the clock at once
	latest.Store("0.1.15")
	notes.Store("**Urgent release:** a fix for lost data")
	later(time.Hour)
	u.checkByClock()
	expect("an urgent release", "ready", "0.1.15", 4)
}

func TestDailyThrottleChecksUrgencyBeyondStagedPayload(t *testing.T) {
	for _, mode := range []string{"download", "hold while reading notes", "stale follow-up feed"} {
		t.Run(mode, func(t *testing.T) {
			sandboxHome(t)
			holdUpdateClock(t)
			old := Version
			Version = "0.1.10"
			t.Cleanup(func() { Version = old })
			update.NoteFetched(updateNow())
			payload := filepath.Join(t.TempDir(), "staged")
			if err := os.WriteFile(payload, []byte("safe staged payload"), 0600); err != nil {
				t.Fatal(err)
			}
			body := []byte("new staged payload")
			sum := sha256.Sum256(body)
			var feeds, notes, downloads atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/notes":
					notes.Add(1)
					if q := r.URL.Query(); q.Get("after") != "0.1.11" || q.Get("upto") != "0.1.13" {
						t.Errorf("notes range: %v", q)
					}
					if kept, err := os.ReadFile(payload); err != nil || string(kept) != "safe staged payload" {
						t.Errorf("payload while reading notes: %q, %v", kept, err)
					}
					if mode == "hold while reading notes" {
						s := settings.Load()
						s.NoAutoDownload = true
						if err := settings.Save(s); err != nil {
							t.Error(err)
						}
					}
					json.NewEncoder(w).Encode(map[string]any{"releases": []update.Note{
						{Version: "0.1.13", Notes: "- faster"},
						{Version: "0.1.12", Notes: "**Urgent release:** a fix for lost data"},
					}})
				case "/asset":
					downloads.Add(1)
					w.Write(body)
				default:
					version := "0.1.13"
					if feeds.Add(1) > 1 && mode == "stale follow-up feed" {
						version = "0.1.11"
					}
					json.NewEncoder(w).Encode(update.Release{Version: version, Notes: "- faster", Assets: map[string]update.Asset{
						update.BinaryAsset(): {URL: "http://" + r.Host + "/asset", Size: int64(len(body)), SHA256: hex.EncodeToString(sum[:])},
					}})
				}
			}))
			t.Cleanup(srv.Close)
			t.Setenv("MAGPIE_UPDATE_FEED", srv.URL)
			t.Setenv("MAGPIE_NOTES_FEED", srv.URL+"/notes")
			exe, err := update.Executable()
			if err != nil {
				t.Fatal(err)
			}
			u := &updater{exe: exe, staged: payload, state: "ready", latest: &update.Release{Version: "0.1.11"}}
			u.self, err = os.Stat(exe)
			if err != nil {
				t.Fatal(err)
			}
			u.checkByClock()
			u.notes.Wait()
			wantVersion, wantUrgent, wantPayload := "0.1.11", "0.1.12", "safe staged payload"
			var wantFeeds, wantDownloads int32 = 2, 0
			switch mode {
			case "download":
				wantVersion, wantPayload, wantDownloads = "0.1.13", string(body), 1
				if u.staged != payload {
					t.Cleanup(func() { os.Remove(u.staged) })
				}
			case "hold while reading notes":
				wantUrgent, wantFeeds = "", 1
			}
			if u.state != "ready" || u.latest.Version != wantVersion || u.behind.Urgent != wantUrgent ||
				notes.Load() != 1 || feeds.Load() != wantFeeds || downloads.Load() != wantDownloads {
				t.Fatalf("state %q, version %q, urgent %q, notes %d, feeds %d, downloads %d",
					u.state, u.latest.Version, u.behind.Urgent, notes.Load(), feeds.Load(), downloads.Load())
			}
			if staged, err := os.ReadFile(u.staged); err != nil || string(staged) != wantPayload {
				t.Fatalf("staged payload: %q, %v", staged, err)
			}
		})
	}
}
