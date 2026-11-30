package provider

import (
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func agyLogins(active string) []Login {
	ls := []Login{{User: "a@x.com"}, {User: "b@x.com"}, {User: "c@x.com"}}
	for i := range ls {
		ls[i].Active = ls[i].User == active
	}
	return ls
}

func agyActive(ls []Login) string {
	var on []string
	for _, l := range ls {
		if l.Active {
			on = append(on, l.User)
		}
	}
	return strings.Join(on, ",")
}

// The GUI's rows of agy-cli marked magpie's own pick, while agy was
// signed in to another account outside magpie (#1762). MarkAgyOn marks
// the keyring's account and names magpie's pick beside it; an unreadable
// keyring leaves the rows as they were and says why; with Only switch
// agy's sign-in off nothing is read.
func TestMarkAgyOnIsTheKeyrings(t *testing.T) {
	w := agyWorld(t, true)
	ls := agyLogins("a@x.com")
	if s := MarkAgyOn(ls); s != (AgySignIn{On: "a@x.com"}) || agyActive(ls) != "a@x.com" {
		t.Fatalf("agy on a, magpie's pick a: %+v, active %q", s, agyActive(ls))
	}

	ls = []Login{{User: "a@x.com (slot01)", Active: true}, {User: "b@x.com (slot02)"}}
	if s := MarkAgyOn(ls); s != (AgySignIn{On: "a@x.com"}) || agyActive(ls) != ls[0].User {
		t.Errorf("agy on a with a slot label: %+v, active %q", s, agyActive(ls))
	}

	w.kr.value = agyValue("C@x.com", "rc", "acc-c", time.Now().Add(time.Hour))
	forgetAgyOn()
	ls = agyLogins("a@x.com")
	if s := MarkAgyOn(ls); !strings.EqualFold(s.On, "c@x.com") || s.Picked != "a@x.com" || s.Unread != "" || agyActive(ls) != "c@x.com" {
		t.Fatalf("agy on c outside magpie: %+v, active %q", s, agyActive(ls))
	}

	w.kr.readErr = errors.New("access denied")
	forgetAgyOn()
	ls = agyLogins("a@x.com")
	if s := MarkAgyOn(ls); s.On != "" || !strings.Contains(s.Unread, "access denied") || !strings.Contains(s.Unread, "the test's keyring") || agyActive(ls) != "a@x.com" {
		t.Fatalf("unreadable keyring: %+v, active %q", s, agyActive(ls))
	}
	w.kr.readErr = nil

	if err := SetSwitchOnly(agyCLIID, false); err != nil {
		t.Fatal(err)
	}
	w.kr.readErr = errors.New("read while switch-only is off")
	ls = agyLogins("a@x.com")
	if s := MarkAgyOn(ls); s != (AgySignIn{}) || agyActive(ls) != "a@x.com" {
		t.Fatalf("switch-only off: %+v, active %q", s, agyActive(ls))
	}
}

func TestAgyOnHeldSharesConcurrentRead(t *testing.T) {
	w := agyWorld(t, true)
	old := agyKeyringHere
	t.Cleanup(func() { agyKeyringHere = old })
	synctest.Test(t, func(t *testing.T) {
		var reads atomic.Int32
		started, release := make(chan struct{}), make(chan struct{})
		agyKeyringHere = func() (agyKeyring, error) {
			if reads.Add(1) == 1 {
				close(started)
			}
			<-release
			return w.kr, nil
		}
		const polls = 5
		results := make(chan string, polls)
		read := func() {
			on, _, err := AgyOnHeld()
			if err != nil {
				t.Errorf("read agy status: %v", err)
			}
			results <- on
		}
		go read()
		<-started
		for range polls - 1 {
			go read()
		}
		synctest.Wait()
		close(release)
		for range polls {
			if on := <-results; on != "a@x.com" {
				t.Errorf("agy status = %q", on)
			}
		}
		if n := reads.Load(); n != 1 {
			t.Errorf("%d concurrent polls read the keyring %d times", polls, n)
		}
	})
}

// The provider list is polled, and on macOS each keyring read runs
// `security`: AgyOnHeld reads it once per agyOnFor, and again at once
// after a switch in magpie or a change of Only switch agy's sign-in, so
// what the rows show follows magpie's own switch without a wait.
func TestAgyOnHeldReadsOncePerWhile(t *testing.T) {
	w := agyWorld(t, true)
	reads := 0
	old := agyKeyringHere
	agyKeyringHere = func() (agyKeyring, error) { reads++; return w.kr, nil }
	t.Cleanup(func() { agyKeyringHere = old })

	for range 5 {
		if on, _, _ := AgyOnHeld(); on != "a@x.com" {
			t.Fatalf("AgyOnHeld = %q", on)
		}
	}
	if reads != 1 {
		t.Fatalf("five polls read the keyring %d times", reads)
	}
	w.kr.value = agyValue("c@x.com", "rc", "acc-c", time.Now().Add(time.Hour))
	if on, _, _ := AgyOnHeld(); on != "a@x.com" {
		t.Fatalf("read again inside agyOnFor: %q", on)
	}
	agyOnHeld.Lock()
	agyOnHeld.at = agyOnHeld.at.Add(-agyOnFor)
	agyOnHeld.Unlock()
	if on, _, _ := AgyOnHeld(); on != "c@x.com" || reads != 2 {
		t.Fatalf("after agyOnFor: %q, %d reads", on, reads)
	}

	// a switch in magpie shows at once (agy back on a, then to b)
	w.kr.value = agyValue("a@x.com", "ra", "acc-a", time.Now().Add(time.Hour))
	forgetAgyOn()
	if on, _, _ := AgyOnHeld(); on != "a@x.com" {
		t.Fatalf("AgyOnHeld = %q", on)
	}
	if err := SwitchLogin(agyCLIID, "b@x.com"); err != nil {
		t.Fatal(err)
	}
	if on, _, _ := AgyOnHeld(); on != "b@x.com" {
		t.Fatalf("after magpie switched agy to b: %q", on)
	}

	// Only switch agy's sign-in, off and on again, reads it again
	if err := SetSwitchOnly(agyCLIID, false); err != nil {
		t.Fatal(err)
	}
	w.kr.value = agyValue("c@x.com", "rc", "acc-c", time.Now().Add(time.Hour))
	if err := SetSwitchOnly(agyCLIID, true); err != nil {
		t.Fatal(err)
	}
	if on, _, _ := AgyOnHeld(); on != "c@x.com" {
		t.Fatalf("after Only switch was ticked again: %q", on)
	}

	// a poll's read begun before a switch isn't held over it
	forgetAgyOn()
	agyKeyringHere = func() (agyKeyring, error) {
		reads++
		if reads == 1 { // a switch lands while this read is out
			w.kr.value = agyValue("b@x.com", "rb", "acc-b", time.Now().Add(time.Hour))
			forgetAgyOn()
		}
		return w.kr, nil
	}
	reads = 0
	AgyOnHeld()
	if on, _, _ := AgyOnHeld(); on != "b@x.com" || reads != 2 {
		t.Fatalf("a read out during a switch was held: %q, %d reads", on, reads)
	}
}
