package gui

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/yetone/magpie/internal/sessions"
	"github.com/yetone/magpie/internal/usage"
)

// The pages a poll's reads left go back once no read is in flight: not
// while one is, once when the last ends, and a rest a new read cut short
// is waited out again.
func TestPageReadsReleasedAtRest(t *testing.T) {
	released := make(chan struct{}, 4)
	pageReads.Lock()
	pageReads.rest, pageReads.release = 20*time.Millisecond, func() { released <- struct{}{} }
	pageReads.Unlock()
	t.Cleanup(func() {
		pageReads.Lock()
		if pageReads.due != nil {
			pageReads.due.Stop()
			pageReads.due = nil
		}
		pageReads.rest, pageReads.release = 0, nil
		pageReads.Unlock()
	})

	a, b := readingPage(), readingPage()
	a()
	// one is still in flight
	releaseIfPagesRest()
	select {
	case <-released:
		t.Fatal("released while a read was in flight")
	default:
	}
	b()
	b() // done twice ends it once
	select {
	case <-released:
	case <-time.After(10 * time.Second):
		t.Fatal("not released once every read ended")
	}

	// a rest not long enough yet: the release waits out the rest of it
	stopDue := func() {
		if pageReads.due != nil {
			pageReads.due.Stop()
			pageReads.due = nil
		}
	}
	pageReads.Lock()
	pageReads.rest = time.Hour
	pageReads.Unlock()
	readingPage()()
	pageReads.Lock()
	stopDue()
	pageReads.Unlock()
	releaseIfPagesRest()
	pageReads.Lock()
	waiting := pageReads.due != nil
	stopDue()
	pageReads.last = time.Time{}
	pageReads.Unlock()
	if !waiting {
		t.Error("a rest cut short isn't waited out again")
	}
	select {
	case <-released:
		t.Fatal("released before the reads rested")
	default:
	}
	releaseIfPagesRest()
	select {
	case <-released:
	default:
		t.Fatal("not released once the reads rested")
	}
}

// held counts the Sessions and Usage pages' reads, and no other request.
func TestHeldCountsPageReads(t *testing.T) {
	in := -1
	h := held(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		pageReads.Lock()
		in = pageReads.n
		pageReads.Unlock()
	}))
	t.Cleanup(func() {
		pageReads.Lock()
		if pageReads.due != nil {
			pageReads.due.Stop()
			pageReads.due = nil
		}
		pageReads.Unlock()
	})
	for path, want := range map[string]int{"/api/sessions": 1, "/api/usage/requests": 1, "/api/state": 0} {
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, path, nil))
		if in != want {
			t.Errorf("%s: %d page reads in flight while it was answered, want %d", path, in, want)
		}
	}
}

// The app's page gone away (closed or hidden) has the Sessions page's
// stats let go pageAwayFor later, not the minutes the idle timers take;
// a page read since it went away keeps them.
func TestPageAwayLetsStatsGo(t *testing.T) {
	forgetStats()
	t.Cleanup(forgetStats)
	old := pageAwayFor
	pageAwayFor = 20 * time.Millisecond
	t.Cleanup(func() {
		pageAway.Lock()
		if pageAway.t != nil {
			pageAway.t.Stop()
			pageAway.t = nil
		}
		pageAway.Unlock()
		pageAwayFor = old
		pageReads.Lock()
		if pageReads.due != nil {
			pageReads.due.Stop()
			pageReads.due = nil
		}
		pageReads.Unlock()
	})
	kept := func() bool {
		statsMemo.Lock()
		defer statsMemo.Unlock()
		return statsMemo.m[0] != nil
	}

	// read again after it went away: kept
	statsFor(0)
	awayPage()
	readingPage()()
	time.Sleep(100 * time.Millisecond)
	if !kept() {
		t.Fatal("stats let go though a page read them after it went away")
	}

	awayPage()
	for deadline := time.Now().Add(10 * time.Second); kept(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("stats still kept after the page went away")
		}
	}
}

func TestPageAwayIgnoresSupersededTimer(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	oldDelay, oldScheduler := pageAwayFor, pageAwayAfterFunc
	pageAwayFor = time.Hour
	var callbacks []func()
	var timers []*time.Timer
	pageAwayAfterFunc = func(delay time.Duration, callback func()) *time.Timer {
		timer := time.NewTimer(delay)
		timers = append(timers, timer)
		callbacks = append(callbacks, callback)
		return timer
	}
	t.Cleanup(func() {
		pageAway.Lock()
		for _, timer := range timers {
			timer.Stop()
		}
		pageAway.t, pageAway.at = nil, time.Time{}
		pageAwayFor, pageAwayAfterFunc = oldDelay, oldScheduler
		pageAway.Unlock()
		forgetStats()
	})
	statsMemo.Lock()
	statsMemo.m = map[int]*statsKept{0: {}}
	statsMemo.Unlock()
	kept := func() bool {
		statsMemo.Lock()
		defer statsMemo.Unlock()
		return statsMemo.m[0] != nil
	}
	pending := func() *time.Timer {
		pageAway.Lock()
		defer pageAway.Unlock()
		return pageAway.t
	}
	handler := Handler(nil, nil)
	post := func() {
		t.Helper()
		reply := httptest.NewRecorder()
		handler.ServeHTTP(reply, httptest.NewRequest(http.MethodPost, "/api/page-away", nil))
		if reply.Code != http.StatusNoContent {
			t.Fatalf("page-away returned %d: %s", reply.Code, reply.Body)
		}
	}
	post()
	if len(callbacks) != 1 {
		t.Fatalf("first page-away scheduled %d callbacks, want one", len(callbacks))
	}
	stale := callbacks[0]
	post()
	newer := pending()
	// The first callback was already running when the second POST arrived.
	stale()
	if !kept() || newer == nil || pending() != newer {
		t.Fatal("superseded page-away callback cleared the cache or the newer timer")
	}
	if len(callbacks) != 2 {
		t.Fatalf("second page-away left %d callbacks, want two", len(callbacks))
	}
	callbacks[1]()
	if kept() || pending() != nil {
		t.Fatal("current page-away callback did not clear the cache and timer")
	}
}

// Through the published /api/sessions/one and /api/page-away endpoints,
// gatewayCache stays held when page-away is superseded or cancelled by a
// subsequent page read, releases its entry once page-away completes, and
// reopens with byte-identical JSON.
func TestPageAwayReleasesGatewayCacheAndReopensEqual(t *testing.T) {
	sandboxHome(t)
	sessions.Reset()
	t.Cleanup(sessions.Reset)
	oldDelay, oldScheduler := pageAwayFor, pageAwayAfterFunc
	pageAwayFor = time.Hour
	var callbacks []func()
	var timers []*time.Timer
	pageAwayAfterFunc = func(delay time.Duration, callback func()) *time.Timer {
		timer := time.NewTimer(delay)
		timers = append(timers, timer)
		callbacks = append(callbacks, callback)
		return timer
	}
	t.Cleanup(func() {
		pageAway.Lock()
		for _, timer := range timers {
			timer.Stop()
		}
		pageAway.t, pageAway.at = nil, time.Time{}
		pageAwayFor, pageAwayAfterFunc = oldDelay, oldScheduler
		pageAway.Unlock()
		pageReads.Lock()
		if pageReads.due != nil {
			pageReads.due.Stop()
			pageReads.due = nil
		}
		pageReads.last = time.Time{}
		pageReads.Unlock()
		forgetStats()
		usage.ForgetPages()
	})

	now := time.Now().Add(-2 * time.Hour).Truncate(time.Second)
	if err := os.MkdirAll(filepath.Dir(usage.Path()), 0o700); err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(usage.Path())
	if err != nil {
		t.Fatal(err)
	}
	enc := json.NewEncoder(f)
	for i := range 2*512 + 10 {
		at := now.Add(-time.Duration(i) * time.Minute)
		if err := enc.Encode(usage.Record{
			Time:     at,
			Agent:    "opencode",
			Provider: "fake",
			Model:    "m",
			Session:  fmt.Sprint("gw-", i),
			Input:    10,
			Output:   2,
			Status:   200,
		}); err != nil {
			f.Close()
			t.Fatal(err)
		}
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	usage.ForgetPages()
	handler := Handler(nil, nil)
	getOne := func() []byte {
		t.Helper()
		reply := httptest.NewRecorder()
		handler.ServeHTTP(reply, httptest.NewRequest(http.MethodGet, "/api/sessions/one?key=opencode:gw-0", nil))
		if reply.Code != http.StatusOK {
			t.Fatalf("GET /api/sessions/one returned %d: %s", reply.Code, reply.Body)
		}
		return bytes.Clone(reply.Body.Bytes())
	}
	postAway := func() {
		t.Helper()
		reply := httptest.NewRecorder()
		handler.ServeHTTP(reply, httptest.NewRequest(http.MethodPost, "/api/page-away", nil))
		if reply.Code != http.StatusNoContent {
			t.Fatalf("POST /api/page-away returned %d: %s", reply.Code, reply.Body)
		}
	}

	before := getOne()
	postAway()
	postAway()
	// Superseded timer must not drop gatewayCache.entry.
	callbacks[0]()
	// A read arriving after POST /api/page-away cancels the pending release.
	time.Sleep(2 * time.Millisecond)
	if during := getOne(); !bytes.Equal(during, before) {
		t.Fatal("GET /api/sessions/one during cancelled page-away changed response bytes")
	}
	callbacks[1]()
	if !usage.ForgetPages() {
		t.Fatal("gatewayCache.entry was not retained across superseded and read-cancelled page-away")
	}

	// Reopen repopulates gatewayCache.entry; an uncancelled /api/page-away releases it.
	if reopened := getOne(); !bytes.Equal(reopened, before) {
		t.Fatal("reopen after ForgetPages changed response bytes")
	}
	time.Sleep(2 * time.Millisecond)
	postAway()
	callbacks[2]()
	if usage.ForgetPages() {
		t.Fatal("POST /api/page-away did not release gatewayCache.entry")
	}
	if reopened := getOne(); !bytes.Equal(reopened, before) {
		t.Fatal("reopen after POST /api/page-away changed response bytes")
	}
	if !usage.ForgetPages() {
		t.Fatal("reopen after POST /api/page-away did not repopulate gatewayCache.entry")
	}
}
