package library

import (
	"encoding/binary"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yetone/magpie/internal/memory"
	"golang.org/x/sys/unix"
)

func TestSyncInstructionsReadsMemoryDigestOnce(t *testing.T) {
	home := sandbox(t)
	shared := "Be brief."
	ok(t)(SaveInstructions(InstructionsChange{Shared: &shared, Agents: []string{"codex"}}))
	memSave(t, "Keep the published preference.", memory.Preference, memory.Global)
	ok(t)(PublishMemory(false))
	files, err := filepath.Glob(filepath.Join(memory.Dir(), "*.md"))
	if err != nil || len(files) != 1 {
		t.Fatalf("memory fixture: %v, %v", files, err)
	}
	fd, err := unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(fd)
	if _, err := unix.InotifyAddWatch(fd, files[0], unix.IN_OPEN|unix.IN_CLOSE_NOWRITE); err != nil {
		t.Fatal(err)
	}

	ok(t)(changeInstructions(func(*Library) error { return nil }))
	if text := read(t, filepath.Join(home, ".codex", "AGENTS.md")); !strings.Contains(text, "Keep the published preference.") {
		t.Fatalf("synchronized instructions lost the published digest: %q", text)
	}
	reads := 0
	var events [4096]byte
	for {
		size, err := unix.Read(fd, events[:])
		if err == unix.EAGAIN {
			break
		}
		if err == unix.EINTR {
			continue
		}
		if err != nil || size == 0 || size%unix.SizeofInotifyEvent != 0 {
			t.Fatalf("inotify event bytes: %d, %v", size, err)
		}
		for offset := 0; offset < size; offset += unix.SizeofInotifyEvent {
			if binary.NativeEndian.Uint32(events[offset+4:]) == unix.IN_CLOSE_NOWRITE {
				reads++
			}
		}
	}
	if reads != 1 {
		t.Errorf("instructions sync read the memory %d times, want 1", reads)
	}
}
