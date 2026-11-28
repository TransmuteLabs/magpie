package extension

import "sync/atomic"

var nativeLibraryLoaded atomic.Bool

// NativeLibraryLoaded reports whether this process has called into the native
// library loader. On Darwin, dlopen of a Go c-shared extension replaces the
// process-wide SIGURG handler and cannot be undone, so callers avoid
// syscall.Exec (Go #41702 runtime_BeforeExec spin).
func NativeLibraryLoaded() bool {
	return nativeLibraryLoaded.Load()
}
