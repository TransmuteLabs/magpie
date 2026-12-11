// Package edit provides format-preserving editors for the config files that
// coding agents keep: JSON/JSONC, TOML and YAML. Only the requested key
// changes; comments, ordering and indentation are left as they are.
package edit

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"

	"github.com/tidwall/jsonc"
	"github.com/yetone/magpie/internal/appdir"
	"github.com/yetone/magpie/internal/filememo"
	"github.com/yetone/magpie/internal/steady"
)

type FileError struct {
	Path string
	Err  error
}

func (e *FileError) Error() string { return e.Path + ": " + e.Err.Error() }
func (e *FileError) Unwrap() error { return e.Err }

func AtFile(path string, err error) error {
	if err == nil {
		return nil
	}
	if existing, ok := err.(*FileError); ok && existing.Path == path {
		return err
	}
	return &FileError{Path: path, Err: err}
}

// Read returns the file contents, or (nil, nil) when the file does not exist.
// A file unchanged since it was last read is not read again (the Agents
// page looks at each agent's files many times over), and what is returned
// is the caller's own to change. It is looked at even while a request
// holds what was read (filememo.Hold), as what is read here is what a
// write is made from: bytes held from a second ago would write back over
// what another app wrote since. A look that only reads goes through
// readHeld.
//
// A UTF-8 byte order mark at the start is not part of what is returned:
// Windows tools (PowerShell's UTF8 encoding, Notepad, Claude Code channel
// switchers) put one in front of an agent's settings.json or config.toml,
// which the agent reads through while a JSON or TOML parser refuses it
// (#1534). WriteAtomic puts it back.
func Read(path string) ([]byte, error) {
	return readThrough(path, filememo.ReadNow[[]byte])
}

// readHeld is Read for a look that writes nothing (GetJSON, GetTOMLTop):
// while a request holds what was read, a file found unchanged within the
// second is not looked at again (#1665: one catalog sync looked at an
// agent's settings.json hundreds of times).
func readHeld(path string) ([]byte, error) {
	return readThrough(path, filememo.Read[[]byte])
}

func readThrough(path string, through func(string, string, func([]byte) ([]byte, error)) ([]byte, error)) ([]byte, error) {
	b, err := through("bytes", path, func(b []byte) ([]byte, error) { return b, nil })
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return bytes.Clone(TrimBOM(b)), nil
}

// jsonHeld is readHeld of a JSON or JSONC file made plain JSON (comments
// and trailing commas blanked out), made once each time the file is read
// and shared by every look, so read only. GetJSON copied the file and
// converted it again on each look: 80 MB of what twenty window polls
// allocated.
func jsonHeld(path string) ([]byte, error) {
	b, err := filememo.Read("plain json", path, func(b []byte) ([]byte, error) {
		return jsonc.ToJSON(TrimBOM(b)), nil
	})
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	return b, err
}

// bom is the UTF-8 byte order mark.
var bom = []byte("\xef\xbb\xbf")

// TrimBOM is b without a UTF-8 byte order mark at its start, for a config
// read some other way than Read.
func TrimBOM(b []byte) []byte { return bytes.TrimPrefix(b, bom) }

// filters, while Filtered runs, are each given each file WriteAtomic is
// about to write and return what is written in its place.
var (
	filters   atomic.Pointer[[]*func(path string, data []byte) []byte]
	filtering sync.Mutex // held only to change filters
)

// Filtered runs fn with every file written through this package passed
// through f first: f gets the path (a link's target) and the bytes about to
// be written, and returns the bytes to write. Writes from elsewhere while
// fn runs pass through f too, so f changes only what it is sure of, and
// waits on nothing: it runs under whatever lock the writer holds
// (settings.Save's, which settings.Load waits on). Several may run at
// once, and a write passes through each that is on: one whose fn never
// returns (an agent's sync stuck on a file another program holds) holds
// up no other.
func Filtered(f func(path string, data []byte) []byte, fn func() error) error {
	p := &f
	filtering.Lock()
	var on []*func(path string, data []byte) []byte
	if cur := filters.Load(); cur != nil {
		on = append(on, *cur...)
	}
	on = append(on, p)
	filters.Store(&on)
	filtering.Unlock()
	defer func() {
		filtering.Lock()
		var left []*func(path string, data []byte) []byte
		for _, q := range *filters.Load() {
			if q != p {
				left = append(left, q)
			}
		}
		filters.Store(&left)
		filtering.Unlock()
	}()
	return fn()
}

// WriteAtomic writes data to path via a temp file + rename so a crash can
// never leave a half-written config behind. File mode and group are
// preserved. When path is a symlink (a config kept in a dotfiles repo) the
// file it points at is written and the link stays; a file with other hard
// links or a file bind mount is written in place, see writeInPlace. Once
// written, temp files earlier writes of path left behind go, see
// steady.RemoveStaleTemps.
func WriteAtomic(path string, data []byte) error {
	return WriteAtomicChecked(path, data, nil, nil)
}

// Batch writes many files as WriteAtomic does and reaps the temp files
// earlier writes left beside them once, in Reap, rather than after each
// file: reaping lists the file's folder, so files written one by one into
// a folder of thousands read it thousands of times (an import of 18,000
// memories spent three quarters of its minutes listing their folder).
type Batch struct{ written []string }

// WriteAtomic writes path as WriteAtomic does, leaving the reaping to Reap.
func (b *Batch) WriteAtomic(path string, data []byte) error {
	return writeAtomicChecked(path, data, nil, nil, false, nil, func(target string) {
		b.written = append(b.written, target)
	})
}

// Reap removes the stale temp files beside every file b wrote, listing
// each folder once.
func (b *Batch) Reap() {
	steady.RemoveStaleTemps(b.written...)
	b.written = nil
}

// rename is replaceable to exercise file bind mounts in tests.
var rename = steady.Rename

func reapWritten(path string) { steady.RemoveStaleTemps(path) }

type AtomicPublication struct {
	Info         fs.FileInfo
	Body         []byte
	RetainedTail bool
}

func WriteAtomicChecked(path string, data []byte, check func() error, published *AtomicPublication) error {
	return writeAtomicChecked(path, data, check, published, false, nil, reapWritten)
}

func WritePrivateAtomicChecked(path string, data []byte, check func() error, published *AtomicPublication) error {
	return writeAtomicChecked(path, data, check, published, true, nil, reapWritten)
}

func RestoreAtomicChecked(path string, data []byte, check func() error, original fs.FileInfo) error {
	return writeAtomicChecked(path, data, check, nil, false, original, reapWritten)
}

func writeAtomicChecked(path string, data []byte, check func() error, published *AtomicPublication, private bool, original fs.FileInfo, onWrite func(string)) error {
	path, err := Target(path)
	if err != nil {
		return err
	}
	if original == nil {
		if on := filters.Load(); on != nil {
			for _, f := range *on {
				data = (*f)(path, data)
			}
		}
	}
	cur, readErr := os.ReadFile(path)
	// Preserve the existing encoding using the same bytes we compare below.
	if original == nil && len(data) != 0 && bytes.HasPrefix(cur, bom) && !bytes.HasPrefix(data, bom) {
		data = append(append(make([]byte, 0, len(bom)+len(data)), bom...), data...)
	}
	// A file that already holds these bytes is left alone: a new mtime
	// wakes every watcher of it, and a rename swaps the file under an
	// agent reading it, for nothing (#3870).
	if readErr == nil && bytes.Equal(cur, data) {
		if check != nil {
			return check()
		}
		return nil
	}
	// read again, where a request holds it; a file left alone above keeps
	// what was held of every file (a catalog sync writes each agent's
	// files each round, almost always as they are)
	defer filememo.Forget()
	publishInPlace := func(f *os.File) error {
		var info fs.FileInfo
		if published != nil {
			info, err = f.Stat()
			if err != nil {
				f.Close()
				return err
			}
		}
		written, truncated, err := writeInPlace(f, data, check)
		if published != nil && (written > 0 || truncated) {
			*published = AtomicPublication{Info: info, Body: data[:written], RetainedTail: !truncated}
		}
		if err != nil {
			return err
		}
		onWrite(path)
		return nil
	}
	if hardLinked(path) {
		f, err := os.OpenFile(path, os.O_WRONLY, 0)
		if err == nil {
			return publishInPlace(f)
		}
		// A file that can't be opened for writing (mode 0444, or read-only
		// on Windows) is renamed over as before hard links were written in
		// place, which splits this name from the others; opened first, so
		// nothing is made beside it on the way.
		if !errors.Is(err, fs.ErrPermission) {
			return err
		}
	}
	mode, dirMode := fs.FileMode(0o644), fs.FileMode(0o755)
	if private {
		mode, dirMode = 0o600, 0o700
	}
	st, statErr := os.Stat(path)
	if original != nil {
		st, statErr = original, nil
	}
	if statErr == nil {
		mode = st.Mode().Perm()
	}
	dir := filepath.Dir(path)
	// a folder an agent's variable names is never made again once gone
	// (appdir.Gone): the agent no longer reads it
	if _, err := os.Stat(dir); errors.Is(err, fs.ErrNotExist) {
		if err := appdir.Gone(dir); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(dir, dirMode); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := func() { _ = os.Remove(tmpName) }
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Chmod(mode); err != nil {
		tmp.Close()
		cleanup()
		return err
	}
	if statErr == nil {
		keepGroup(tmp, st)
	}
	// on the disk before it is renamed in: a machine that goes down
	// between the two can leave the file at its length, all zero (#1505)
	if err := steady.Sync(tmp); err != nil {
		tmp.Close()
		cleanup()
		return err
	}
	var publishedInfo fs.FileInfo
	if published != nil {
		publishedInfo, err = tmp.Stat()
		if err != nil {
			tmp.Close()
			cleanup()
			return err
		}
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return err
	}
	if check == nil {
		err = rename(tmpName, path)
	} else {
		err = steady.RenameChecked(tmpName, path, check)
	}
	if err != nil {
		cleanup()
		// A file bind mount cannot be replaced by rename (#8820). Keep the
		// mount, with the same recovery copy as a hard-linked config.
		if errors.Is(err, syscall.EBUSY) && statErr == nil && st.Mode().IsRegular() {
			f, err := os.OpenFile(path, os.O_WRONLY, 0)
			if err != nil {
				return err
			}
			return publishInPlace(f)
		}
		return err
	}
	if published != nil {
		*published = AtomicPublication{Info: publishedInfo, Body: data}
	}
	onWrite(path)
	return nil
}

// writeInPlace writes data into f, opened for writing, and closes it: for
// a file bind mount or a file that has other names too (a hard link, as Orca
// keeps omp's models.yml in its overlay), where a new file renamed over one name would
// split it from the others, each left with its own text. Every name sees
// the write, so does a copy a backup tool made as a hard link (rsnapshot,
// cp -al, rsync --link-dest): that copy changes with it. It is the trade
// vim makes with backupcopy=auto, which also writes a file with other
// links in place: the link the user made is kept over such a backup.
//
// Writing in place is not atomic, so the text first goes to a temp file
// beside it, synced to disk, and only then into the file: a crash part way
// leaves the whole new text in that temp file, and a write that fails part
// way keeps it there and names it in the error. The file keeps its mode,
// its owner and all its names.
func writeInPlace(f *os.File, data []byte, check func() error) (int, bool, error) {
	path := f.Name()
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*.tmp")
	if err != nil {
		f.Close()
		return 0, false, err
	}
	_, err = tmp.Write(data)
	if err == nil {
		err = tmp.Sync()
	}
	if e := tmp.Close(); err == nil {
		err = e
	}
	if err != nil {
		f.Close()
		_ = os.Remove(tmp.Name())
		return 0, false, err
	}
	if check != nil {
		if err := check(); err != nil {
			f.Close()
			_ = os.Remove(tmp.Name())
			return 0, false, err
		}
	}
	// Written over and then cut to length, so while it is under way a
	// reader can see the new text's head over the old text, or, when the
	// new text is shorter, the whole new text with the old one's tail after
	// it. Emptying the file first would not close that window, only change
	// what shows through it: an empty or half-written file, which a tool
	// may load as a config with nothing set and act on, where a mangled one
	// fails to parse. Written over, a text no longer than the old also
	// needs no more room on the disk.
	written, err := f.Write(data)
	var truncated bool
	if err == nil {
		err = f.Truncate(int64(len(data)))
		truncated = err == nil
	}
	if err == nil {
		err = f.Sync()
	}
	if e := f.Close(); err == nil {
		err = e
	}
	if err != nil {
		return written, truncated, fmt.Errorf("%w; the new text is kept in %s", err, tmp.Name())
	}
	_ = os.Remove(tmp.Name())
	return written, truncated, nil
}

// Target is the file a write to path should replace: path itself, or,
// when path is a symlink, the file at the end of its links — the path it
// names even when nothing is there yet. Renaming over the link instead
// would turn it into a file of its own and leave its target as it was.
func Target(path string) (string, error) {
	if p, err := filepath.EvalSymlinks(path); err == nil {
		return p, nil
	}
	p := path
	for range 255 {
		fi, err := os.Lstat(p)
		if err != nil || fi.Mode()&fs.ModeSymlink == 0 {
			return p, nil
		}
		dest, err := os.Readlink(p)
		if err != nil {
			return "", err
		}
		if !filepath.IsAbs(dest) {
			// not Join: its cleaning would take a ".." past a linked folder
			dest = filepath.Dir(p) + string(filepath.Separator) + dest
		}
		p = dest
	}
	return "", fmt.Errorf("%s: too many links", path)
}

// IsLink reports whether path is a symlink.
func IsLink(path string) bool {
	fi, err := os.Lstat(path)
	return err == nil && fi.Mode()&fs.ModeSymlink != 0
}

// IsHardLink reports whether path shares its file with another name.
// A caller updating only one owner's files can leave such files alone.
func IsHardLink(path string) bool { return hardLinked(path) }

// Remove takes away a file magpie has emptied. A symlink stays and the
// file it points at is emptied instead, when there is one: deleting the
// link would leave the old text in its target. A file with other hard
// links is emptied and kept for the same reason, so every name comes out
// empty: with AGENTS.md and CLAUDE.md one file under two names, clearing
// AGENTS.md empties CLAUDE.md too, where deleting the one name would leave
// the text magpie is taking back under the other.
func Remove(path string) error {
	_, err := RemoveChecked(path, nil, nil)
	return err
}

// RemoveUnlinks reports whether Remove takes away the name of an existing file.
func RemoveUnlinks(path string) bool { return !IsLink(path) && !hardLinked(path) }

func RemoveChecked(path string, check func() error, published *AtomicPublication) (bool, error) {
	if RemoveUnlinks(path) {
		if check != nil {
			if err := check(); err != nil {
				return false, err
			}
		}
		if err := os.Remove(path); err != nil {
			return false, err
		}
		filememo.Forget()
		return true, nil
	}
	if _, err := os.Stat(path); err != nil {
		if check != nil {
			return false, errors.Join(err, check())
		}
		return false, nil // points at nothing: nothing to empty
	}
	return false, WriteAtomicChecked(path, nil, check, published)
}

type preserveRollbackError struct {
	path string
	err  error
}

func (err *preserveRollbackError) Error() string { return err.err.Error() }
func (err *preserveRollbackError) Unwrap() error { return err.err }

func PreserveOnRollback(path string, err error) error {
	return &preserveRollbackError{path: filepath.Clean(path), err: err}
}

func preserveOnRollback(err error, cleanPath string) bool {
	switch err := err.(type) {
	case nil:
		return false
	case *preserveRollbackError:
		return err.path == cleanPath || preserveOnRollback(err.err, cleanPath)
	case interface{ Unwrap() []error }:
		for _, cause := range err.Unwrap() {
			if preserveOnRollback(cause, cleanPath) {
				return true
			}
		}
		return false
	default:
		return preserveOnRollback(errors.Unwrap(err), cleanPath)
	}
}

// Atomically runs fn, which may write the files at paths in several steps,
// and puts each of them back as it was — its bytes and mode, or its absence
// — when fn fails. A checked edit can report a concurrently changed path
// through PreserveOnRollback. That path's newer content is left in place.
// A file that can't be read beforehand is left to fn as it is.
func Atomically(fn func() error, paths ...string) error {
	type saved struct {
		path   string
		name   string
		data   []byte
		mode   fs.FileMode
		exists bool
	}
	var before []saved
	for _, name := range paths {
		p := name
		st, err := os.Stat(p)
		if errors.Is(err, fs.ErrNotExist) {
			if t, err := Target(p); err == nil {
				p = t // a link to nothing yet stays, only what fn made goes
			}
			before = append(before, saved{path: p, name: filepath.Clean(name)})
			continue
		}
		if err != nil || !st.Mode().IsRegular() {
			continue
		}
		b, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		before = append(before, saved{path: p, name: filepath.Clean(name), data: b, mode: st.Mode().Perm(), exists: true})
	}
	err := fn()
	if err == nil {
		return nil
	}
	for _, s := range before {
		if preserveOnRollback(err, s.name) {
			continue
		}
		now, rerr := os.ReadFile(s.path)
		switch {
		case !s.exists:
			if !errors.Is(rerr, fs.ErrNotExist) {
				if e := os.Remove(s.path); e != nil && !errors.Is(e, fs.ErrNotExist) {
					err = errors.Join(err, fmt.Errorf("put %s back: %w", s.path, e))
				}
			}
		case rerr != nil || !bytes.Equal(now, s.data):
			if rerr != nil && !errors.Is(rerr, fs.ErrNotExist) {
				err = errors.Join(err, fmt.Errorf("read %s before rollback: %w", s.path, rerr))
				continue
			}
			info, statErr := os.Stat(s.path)
			check := func() error {
				current, readErr := os.ReadFile(s.path)
				currentInfo, currentStatErr := os.Stat(s.path)
				if errors.Is(rerr, fs.ErrNotExist) && errors.Is(statErr, fs.ErrNotExist) &&
					errors.Is(readErr, fs.ErrNotExist) && errors.Is(currentStatErr, fs.ErrNotExist) {
					return nil
				}
				if rerr == nil && statErr == nil && readErr == nil && currentStatErr == nil &&
					os.SameFile(info, currentInfo) && info.Mode() == currentInfo.Mode() && bytes.Equal(now, current) {
					return nil
				}
				return PreserveOnRollback(s.name, fmt.Errorf("%s changed during rollback", s.path))
			}
			if e := WriteAtomicChecked(s.path, s.data, check, nil); e != nil {
				err = errors.Join(err, fmt.Errorf("put %s back: %w", s.path, e))
			} else if e := os.Chmod(s.path, s.mode); e != nil {
				err = errors.Join(err, fmt.Errorf("put %s back: %w", s.path, e))
			}
		}
	}
	return err
}
