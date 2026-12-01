package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
)

// Restoring on quit (tudjam17795 on X: after magpie quits, the harness
// it was connected to can't go on). Settings › General › Put agents back
// when quitting is off by default: a connected agent keeps magpie as it
// quits, which is what the Quit question names. With it on, RestoreOnQuit
// does what each agent's Disconnect does, the files put back as they were
// before magpie, and RewireOnStart connects them again at the next start.
//
// Only the agents magpie had connected are touched, and only those are
// connected again: one the user disconnected stays so (its disconnectedKey
// mark), and one the user disconnected, or connected, while magpie was
// closed (the CLI) is left as they set it. Unlike a Disconnect, a quit
// leaves no mark, which would stop the start from connecting it again.

// quitRestoredKey is the stash's record of the agents a quit put back, a
// JSON list of ids.
const quitRestoredKey = "quit.restored"

func stashQuitRestoredAdd(id string) error {
	stashMu.Lock()
	defer stashMu.Unlock()
	m := stashLoad()
	var ids []string
	if raw := m[quitRestoredKey]; raw != "" {
		if err := json.Unmarshal([]byte(raw), &ids); err != nil {
			return fmt.Errorf("read scheduled agent reconnects: %w", err)
		}
	}
	if slices.Contains(ids, id) {
		return nil
	}
	ids = append(ids, id)
	b, _ := json.Marshal(ids)
	m[quitRestoredKey] = string(b)
	return stashWrite(m)
}

func replaceQuitRestored(expected, replacement string) error {
	if replacement == expected {
		return nil
	}
	stashMu.Lock()
	defer stashMu.Unlock()
	m := stashLoad()
	if m[quitRestoredKey] != expected {
		return nil
	}
	if replacement == "" {
		delete(m, quitRestoredKey)
	} else {
		m[quitRestoredKey] = replacement
	}
	return stashWrite(m)
}

// RestoreOnQuit disconnects each of as that has magpie in its config and
// that the user hasn't disconnected, and records which for RewireOnStart.
// An agent that can't be disconnected is left as it is and named in the
// error; the others go on.
func RestoreOnQuit(as []*Agent) (restored []string, err error) {
	var errs []string
	for _, a := range as {
		if a.Disconnected() || !a.Wired() {
			continue
		}
		var ok bool
		var e error
		if a.extensionMetadata != nil {
			ok, e = a.extensionMetadata.restoreOnQuit()
		} else {
			e = a.Disconnect()
			var follows *FollowsError
			if errors.As(e, &follows) {
				continue // The engines this agent follows go off on their own turns.
			}
			ok = e == nil
		}
		if e != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", a.Name, e))
			if !ok {
				continue
			}
		}
		a.forgetDisconnected()
		restored = append(restored, a.ID)
		if stashErr := stashQuitRestoredAdd(a.ID); stashErr != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", a.Name, stashErr))
		}
	}
	if len(errs) > 0 {
		err = fmt.Errorf("%s", strings.Join(errs, "; "))
	}
	return restored, err
}

// RewireOnStart connects again the agents RestoreOnQuit put back, among
// all (a list of All()). One connected again by hand meanwhile, or
// disconnected by the user since, is left as it is. Built-in agents are
// attempted once; an SDK agent whose plugin is disabled, whose binding
// cannot be read, or whose start reconnect fails while its quit-restored
// binding revision is still active stays pending until it reconnects or is
// explicitly disconnected.
func RewireOnStart(all []*Agent) (rewired []string, err error) {
	raw := peek(quitRestoredKey)[quitRestoredKey]
	if raw == "" {
		return nil, nil
	}
	var ids []string
	if err := json.Unmarshal([]byte(raw), &ids); err != nil {
		return nil, fmt.Errorf("read scheduled agent reconnects: %w", err)
	}
	var missingSDK extensionQuitPendingLookup
	var pending []string
	keep := func(id string) {
		if !slices.Contains(pending, id) {
			pending = append(pending, id)
		}
	}
	var errs []string
	for _, id := range ids {
		var a *Agent
		for _, c := range all {
			if c.ID == id {
				a = c
				break
			}
		}
		if a == nil {
			keepID, checkErr := missingSDK.check(id)
			if checkErr != nil {
				errs = append(errs, fmt.Sprintf("%s: %v", id, checkErr))
			}
			if keepID {
				keep(id)
			}
			continue
		}
		if a.Wired() {
			continue
		}
		if a.extensionMetadata != nil {
			if a.extensionMetadata.quitPending != nil && !a.extensionMetadata.quitPending() {
				continue
			}
			if e := a.extensionMetadata.rewireOnStart(); e != nil {
				errs = append(errs, fmt.Sprintf("%s: %v", a.Name, e))
				if a.extensionMetadata.quitPending == nil || a.extensionMetadata.quitPending() {
					keep(id)
				}
				continue
			}
			rewired = append(rewired, id)
			continue
		}
		if a.Disconnected() {
			continue
		}
		if _, e := a.ConnectHow(); e != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", a.Name, e))
			continue
		}
		rewired = append(rewired, id)
	}
	replacement := ""
	if len(pending) > 0 {
		b, _ := json.Marshal(pending)
		replacement = string(b)
	}
	if stashErr := replaceQuitRestored(raw, replacement); stashErr != nil {
		errs = append(errs, stashErr.Error())
	}
	if len(errs) > 0 {
		err = fmt.Errorf("%s", strings.Join(errs, "; "))
		log.Println("rewire after quit:", err)
	}
	return rewired, err
}

// forgetDisconnected takes out the mark Disconnect left.
func (a *Agent) forgetDisconnected() { forget(a.ID + disconnectedKey) }
