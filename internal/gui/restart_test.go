package gui

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yetone/magpie/internal/gateway"
	"github.com/yetone/magpie/internal/settings"
)

// quitSays is a window that says when it quits.
type quitSays struct {
	folderOnly
	quit chan struct{}
}

func (q quitSays) Quit() { q.quit <- struct{}{} }

// TestRestartStartsMagpieAgain (yansheng1003 on X: "请在刷新旁边增加一个重启
// 按钮"): Settings' Restart starts this magpie again with no update
// waiting, as it is, back on the tab the window was on, and the app quits
// for it. A relaunch that can't be arranged leaves it running and says so.
// magpie web runs again in its own place; a browser on the app's page
// restarts the app.
func TestRestartStartsMagpieAgain(t *testing.T) {
	sandboxHome(t)
	oldBundle, oldExe, oldRelaunch, oldHands := bundleOf, executable, relaunchBinary, handsOver
	oldUpdates := updates
	t.Cleanup(func() {
		bundleOf, executable, relaunchBinary, handsOver = oldBundle, oldExe, oldRelaunch, oldHands
		updates = oldUpdates
		webReexec.Store(false)
		restartArranged.Store(false)
	})
	updates = &updater{}
	bundleOf = func() string { return "" }
	executable = func() (string, error) { return "/opt/magpie/magpie", nil }
	handsOver = func() bool { return false } // Windows': opened once this one has exited
	if s := updates.json().State; s == "ready" {
		t.Fatalf("an update is staged in the test: %q", s)
	}
	type relaunch struct {
		exe, aside, view string
		window           bool
	}
	var got []relaunch
	var fail error
	relaunchBinary = func(exe, aside string, window bool, view string) error {
		got = append(got, relaunch{exe, aside, view, window})
		return fail
	}
	post := func(w Windows, body string) *httptest.ResponseRecorder {
		t.Helper()
		mux := http.NewServeMux()
		restartRoutes(mux, w)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest("POST", "/api/restart", strings.NewReader(body)))
		return rec
	}
	quits := func(q quitSays) bool {
		select {
		case <-q.quit:
			return true
		case <-time.After(2 * time.Second):
			return false
		}
	}

	app := quitSays{quit: make(chan struct{}, 1)}
	if rec := post(app, `{"view":"settings"}`); rec.Code != http.StatusNoContent {
		t.Fatalf("restart: %d %s", rec.Code, rec.Body)
	}
	if len(got) != 1 || got[0] != (relaunch{"/opt/magpie/magpie", "", "settings", true}) {
		t.Fatalf("relaunched %+v, want this binary again on Settings", got)
	}
	if !quits(app) {
		t.Fatal("the app didn't quit for the restart")
	}
	updates = &updater{}

	got, fail = nil, errors.New("no helper to open it again")
	if rec := post(app, `{}`); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "couldn't start again") {
		t.Fatalf("a relaunch that failed: %d %s", rec.Code, rec.Body)
	}
	if quits(app) {
		t.Fatal("the app quit with nothing to open it again")
	}
	fail = nil

	// a browser on the app's page: the app restarts and quits
	got = nil
	inner := quitSays{quit: make(chan struct{}, 1)}
	if rec := post(appWebHost{webHost{}, inner}, `{"view":"usage"}`); rec.Code != http.StatusNoContent {
		t.Fatalf("from a browser: %d %s", rec.Code, rec.Body)
	}
	if len(got) != 1 || got[0].view != "" {
		t.Fatalf("from a browser relaunched %+v: the app, not a tab of the browser's", got)
	}
	if !quits(inner) {
		t.Fatal("the app didn't quit for a browser's restart")
	}
	updates = &updater{}

	// magpie web: run again in its place, nothing relaunched
	got = nil
	quit := make(chan struct{}, 1)
	if rec := post(webHost{quit: func() { quit <- struct{}{} }}, `{}`); rec.Code != http.StatusNoContent {
		t.Fatalf("magpie web: %d %s", rec.Code, rec.Body)
	}
	if len(got) != 0 || !webReexec.Load() {
		t.Fatalf("magpie web relaunched %+v, re-exec %v", got, webReexec.Load())
	}
	select {
	case <-quit:
	case <-time.After(2 * time.Second):
		t.Fatal("magpie web didn't end for its re-exec")
	}
}

// TestUpdateSaysItsRun: a page that restarted magpie with no update
// reloads once another run answers; /api/update says which run it is.
func TestUpdateSaysItsRun(t *testing.T) {
	if j := updates.json(); j.Run == 0 || j.Run != runStarted {
		t.Fatalf("run %d, want %d", j.Run, runStarted)
	}
}

func TestRestartRejectsConcurrentRelaunch(t *testing.T) {
	sandboxHome(t)
	oldBundle, oldExe, oldRelaunch, oldHands := bundleOf, executable, relaunchBinary, handsOver
	oldUpdates := updates
	t.Cleanup(func() {
		bundleOf, executable, relaunchBinary, handsOver = oldBundle, oldExe, oldRelaunch, oldHands
		updates = oldUpdates
	})
	updates = &updater{}
	bundleOf = func() string { return "" }
	executable = func() (string, error) { return "/opt/magpie/magpie", nil }
	handsOver = func() bool { return false }

	entered := make(chan struct{})
	resume := make(chan struct{})
	var relaunches atomic.Int32
	relaunchBinary = func(string, string, bool, string) error {
		if relaunches.Add(1) == 1 {
			close(entered)
			<-resume
		}
		return nil
	}

	app := quitSays{quit: make(chan struct{}, 3)}
	mux := http.NewServeMux()
	restartRoutes(mux, app)
	post := func() int {
		recorder := httptest.NewRecorder()
		mux.ServeHTTP(recorder, httptest.NewRequest("POST", "/api/restart", strings.NewReader("{}")))
		return recorder.Code
	}
	first := make(chan int, 1)
	go func() { first <- post() }()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		close(resume)
		<-first
		t.Fatal("the first restart did not reach the relaunch")
	}
	second := post()
	close(resume)
	if status := <-first; status != http.StatusNoContent {
		t.Fatalf("first restart returned %d", status)
	}
	third := post()
	if second != http.StatusBadRequest || third != http.StatusBadRequest || relaunches.Load() != 1 {
		t.Fatalf("duplicate restarts returned %d and %d with %d relaunches", second, third, relaunches.Load())
	}
	select {
	case <-app.quit:
	case <-time.After(2 * time.Second):
		t.Fatal("the accepted restart did not request exit")
	}
}

func TestRestartHandoverFailureStaysAndAllowsRetry(t *testing.T) {
	sandboxHome(t)
	if err := os.MkdirAll(settings.Dir(), 0o700); err != nil {
		t.Fatal(err)
	}
	oldBundle, oldExe, oldRelaunch, oldHands := bundleOf, executable, relaunchBinary, handsOver
	oldStart, oldBusy, oldStartExe, oldUpdates := startBeside, gatewayBusy, startExe, updates
	t.Cleanup(func() {
		if ho := pending.Load(); ho != nil {
			select {
			case ho.quit <- func() {}:
			default:
			}
		}
		pending.Store(nil)
		restartArranged.Store(false)
		bundleOf, executable, relaunchBinary, handsOver = oldBundle, oldExe, oldRelaunch, oldHands
		startBeside, gatewayBusy, startExe, updates = oldStart, oldBusy, oldStartExe, oldUpdates
	})

	updates = &updater{}
	bundleOf = func() string { return "" }
	executable = func() (string, error) { return "/opt/magpie/magpie", nil }
	startExe = "/opt/magpie/magpie"
	handsOver = func() bool { return true }
	gatewayBusy = func() gateway.Busy { return gateway.Busy{} }
	startBeside = func(string, bool, string) error { return errors.New("start beside failed") }

	var relaunches atomic.Int32
	fallbackFailed := make(chan struct{})
	relaunchBinary = func(string, string, bool, string) error {
		if relaunches.Add(1) == 1 {
			close(fallbackFailed)
			return errors.New("fallback relaunch failed")
		}
		return nil
	}

	if !restartSelfNow(false, true, "settings") {
		t.Fatal("first restart did not start handover")
	}

	select {
	case <-fallbackFailed:
	case <-time.After(2 * time.Second):
		t.Fatal("handover fallback did not run")
	}
	deadline := time.Now().Add(2 * time.Second)
	for updates.json().Error == "" && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if updates.json().Error == "" {
		t.Fatal("failed handover did not record its error")
	}
	// Even when ho.fail completes before leave arrives, stay must hold pending
	// and restartClaimed until the initiating leave callback is consumed.
	time.Sleep(30 * time.Millisecond)
	if pending.Load() == nil || !updates.restartClaimed.Load() {
		t.Fatalf("handover cleared before leave: pending=%v claimed=%v", pending.Load() != nil, updates.restartClaimed.Load())
	}
	if restartSelfNow(false, true, "settings") {
		t.Fatal("concurrent restart succeeded while stay waited for leave")
	}

	firstQuit := make(chan struct{})
	leave(func() { close(firstQuit) })

	deadline = time.Now().Add(2 * time.Second)
	for pending.Load() != nil && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if pending.Load() != nil {
		t.Fatal("handover did not clear pending after consuming leave")
	}
	if updates.restartClaimed.Load() {
		t.Fatal("handover stay left restartClaimed set")
	}
	select {
	case <-firstQuit:
		t.Fatal("early stay before leave allowed the initiating leave to quit")
	default:
	}

	if !restartSelfNow(false, true, "settings") {
		t.Fatal("retry after failed handover was rejected")
	}
	secondQuit := make(chan struct{})
	leave(func() { close(secondQuit) })
	select {
	case <-secondQuit:
	case <-time.After(2 * time.Second):
		t.Fatal("retry restart did not quit after fallback relaunch succeeded")
	}
	if relaunches.Load() != 2 {
		t.Fatalf("relaunches=%d, want 2", relaunches.Load())
	}
}
