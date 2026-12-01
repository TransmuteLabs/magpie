package sessions

import (
	"bytes"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// The calls of a session file that went on its own: Claude Code's cleanup
// of sessions older than cleanupPeriodDays, a session removed in the agent
// or by hand. The call cache still holds what magpie read of it (its shard,
// or its section of a pack), and the sweep would take that with it, and
// what it spent out of Usage. Before it does, the calls' numbers are kept
// as Delete keeps them (kept_calls.go), untagged. Nothing is read again
// from the agent's files: only what magpie read before is kept.
//
// A file counts as gone only when it surely is (surelyGone): not there
// (ErrNotExist, not another error), in a folder that can be read, and not
// in a WSL distro, whose files can be out of reach for a while (a stopped
// distro, Settings' Detect agents in WSL turned off). A session that is a
// row in a file of many (OpenCode, Cursor's editor, ...) counts as gone only
// with its file. Any doubt keeps nothing.
//
// The same call listed again from a live file (a file moved, archived, put
// back) is dropped from the kept ones as soon as it is seen (dropRelisted,
// withKept), so it never counts twice.

// goneSeen are the packed sessions judged since the packs were read: each
// is looked at once (the sweep comes every minute). Guarded by goneMu.
var (
	goneMu         sync.Mutex
	goneSeen       = map[string]bool{}
	goneGeneration uint64
)

func hasGoneSeen() bool {
	goneMu.Lock()
	has := len(goneSeen) > 0
	goneMu.Unlock()
	return has
}

// forgetGoneSeen lets go of the sessions judged: another HOME's, or a
// Reset.
func forgetGoneSeen() {
	goneMu.Lock()
	goneSeen = map[string]bool{}
	goneGeneration++
	goneMu.Unlock()
}

// keepGone keeps the calls of the cached sessions not listed (on) whose
// files are surely gone: each orphan shard in root (shards are the listed
// ones') and each packed session. It gives the orphan shards whose calls
// couldn't be kept, for the sweep to leave until the next.
func keepGone(root string, on map[string]struct{}, shards map[string]bool) (hold map[string]bool) {
	return keepGoneForHistory(InspectCallHistory(), root, on, shards)
}

func keepGoneForHistory(history CallHistory, root string, on map[string]struct{}, shards map[string]bool) (hold map[string]bool) {
	if !history.known {
		return nil
	}
	type gone struct{ path, agent, shard string }
	var all []gone
	entries, _ := os.ReadDir(root)
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".gob") || shards[e.Name()] {
			continue
		}
		path, agent := shardHead(filepath.Join(root, e.Name()))
		if agent != "" && !history.allows(agent) {
			if hold == nil {
				hold = map[string]bool{}
			}
			hold[e.Name()] = true
			continue
		}
		if _, listed := on[path]; path == "" || listed {
			continue
		}
		if surelyGoneForHistory(history, path, agent) {
			all = append(all, gone{path, agent, e.Name()})
		}
	}
	callPacks.Lock()
	packsFor(root)
	packed := map[string]string{}
	goneMu.Lock()
	gen := goneGeneration
	for p, ref := range callPacks.byPath {
		if _, listed := on[p]; !listed && !goneSeen[p] {
			goneSeen[p] = true
			packed[p] = ref.file
		}
	}
	goneMu.Unlock()
	callPacks.Unlock()
	if len(packed) > 0 {
		cacheUsed()
	}
	var unsee []string
	for p, pack := range packed {
		b, ok := packedCalls(p)
		if !ok {
			unsee = append(unsee, p)
			hold = holdPack(hold, pack)
			continue
		}
		_, agent := frameHead(bytes.NewReader(b))
		if agent != "" && !history.allows(agent) {
			unsee = append(unsee, p)
			hold = holdPack(hold, pack)
			continue
		}
		if surelyGoneForHistory(history, p, agent) {
			all = append(all, gone{path: p, agent: agent})
		}
	}
	if len(unsee) > 0 {
		goneMu.Lock()
		if goneGeneration == gen {
			for _, p := range unsee {
				delete(goneSeen, p)
			}
		}
		goneMu.Unlock()
	}
	var calls []Call
	for _, g := range all {
		// written by an older parser of its agent too: a raise since it
		// was read can't read the file again (loadGoneCalls)
		if st := loadGoneCalls(file{path: g.path, agent: g.agent}); st != nil {
			calls = append(calls, st.Calls...)
		}
	}
	if !history.Current() {
		for _, g := range all {
			if g.shard != "" {
				if hold == nil {
					hold = map[string]bool{}
				}
				hold[g.shard] = true
			}
		}
		// Nothing was archived under this snapshot. Keep the inspected packs
		// even if the caller's next authority check sees the old state again.
		for _, pack := range packed {
			hold = holdPack(hold, pack)
		}
		goneMu.Lock()
		if goneGeneration == gen {
			for p := range packed {
				delete(goneSeen, p)
			}
		}
		goneMu.Unlock()
		return hold
	}
	if len(all) == 0 {
		return hold
	}
	if _, err := keepCallNumbers(calls, ""); err != nil {
		log.Printf("sessions: keeping the calls of %d session files gone: %v", len(all), err)
		if hold == nil {
			hold = map[string]bool{}
		}
		goneMu.Lock()
		for _, g := range all {
			if g.shard != "" {
				hold[g.shard] = true
			} else {
				hold = holdPack(hold, packed[g.path])
				if goneGeneration == gen {
					delete(goneSeen, g.path) // tried again on the next sweep
				}
			}
		}
		goneMu.Unlock()
	}
	return hold
}

func holdPack(hold map[string]bool, pack string) map[string]bool {
	if pack != "" {
		if hold == nil {
			hold = map[string]bool{}
		}
		hold[filepath.Base(pack)] = true
	}
	return hold
}

// surelyGone says whether the session file at path, of agent, is surely
// not there any more: see the top of this file.
func surelyGone(path, agent string) bool {
	return surelyGoneForHistory(InspectCallHistory(), path, agent)
}

func surelyGoneForHistory(history CallHistory, path, agent string) bool {
	if agent == "" || !history.allows(agent) || inWSL(path) {
		return false
	}
	if i := strings.LastIndex(path, "#"); i > 0 {
		if _, err := os.Lstat(path); err == nil {
			return false
		}
		path = path[:i] // a row of a file of many: gone with its file only
	}
	if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
		return false
	}
	// its folder, or the one that held it, can be read: not a drive that
	// isn't mounted, or a folder the user can't read now
	for dir, n := filepath.Dir(path), 0; n < 2; dir, n = filepath.Dir(dir), n+1 {
		d, err := os.Open(dir)
		if err == nil {
			_, err = d.Readdirnames(1)
			d.Close()
			return err == nil || err == io.EOF
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return false
		}
	}
	return false
}

// inWSL says whether path is in a WSL distro: on its share, or under the
// home of one listed.
func inWSL(path string) bool {
	if onWSLShare(path) {
		return true
	}
	wslSess.Lock()
	defer wslSess.Unlock()
	for _, l := range wslSess.lists {
		if l != nil && l.Home != "" && under(path, l.Home) {
			return true
		}
	}
	return false
}

// shardHead is the session file and agent a shard's first frame names.
func shardHead(name string) (path, agent string) {
	f, err := os.Open(name)
	if err != nil {
		return "", ""
	}
	defer f.Close()
	return frameHead(f)
}

// frameHead is the session file and agent the first frame in names.
func frameHead(in io.Reader) (path, agent string) {
	var header [8]byte
	if _, err := io.ReadFull(in, header[:]); err != nil {
		return "", ""
	}
	size := binary.LittleEndian.Uint32(header[:4])
	if size == 0 || size > 256<<20 {
		return "", ""
	}
	data := make([]byte, size)
	if _, err := io.ReadFull(in, data); err != nil || crc32.ChecksumIEEE(data) != binary.LittleEndian.Uint32(header[4:]) {
		return "", ""
	}
	k := frameBuffers.Get().(*frameBuffer)
	defer func() {
		k.frame()
		frameBuffers.Put(k)
	}()
	frame := k.frame()
	if decodeFrame(data, frame) != nil {
		return "", ""
	}
	return frame.State.Path, frame.State.Agent
}

// dropRelisted drops the kept calls a listed file (fs) has again: a file
// moved or put back, read under its new name. Only the files of a session
// some kept call is of are read, and those are read anyway.
func dropRelisted(fs []file) {
	dropRelistedForHistory(InspectCallHistory(), fs)
}

func dropRelistedForHistory(history CallHistory, fs []file) {
	if !history.known {
		return
	}
	idx := keptSessionsFor(history)
	if len(idx) == 0 {
		return
	}
	var live []Call
	for _, f := range fs {
		ss, sid := idx[f.agent], strings.TrimPrefix(f.key, f.agent+":")
		if ss == nil || f.cold || sid == "" || sid == f.key || !ss[sid] {
			continue
		}
		if !history.allows(f.agent) {
			continue
		}
		for _, c := range readCalls(f).Calls {
			if history.allows(c.Agent) {
				live = append(live, c)
			}
		}
	}
	if len(live) == 0 || !history.Current() {
		return
	}
	keptDrop(live)
}
