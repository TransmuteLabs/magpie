//go:build cgo && (darwin || linux || freebsd || windows)

package extension

import (
	"path/filepath"
	"testing"
)

func TestNativeLibraryLoadedMarksAttempt(t *testing.T) {
	previous := nativeLibraryLoaded.Swap(false)
	t.Cleanup(func() { nativeLibraryLoaded.Store(previous) })

	if NativeLibraryLoaded() {
		t.Fatal("NativeLibraryLoaded reported true after reset")
	}
	missing := filepath.Join(t.TempDir(), "missing-native-extension.dylib")
	if _, err := loadNativeLibrary(missing); err == nil {
		t.Fatal("loadNativeLibrary unexpectedly succeeded for missing file")
	}
	if !NativeLibraryLoaded() {
		t.Fatal("loadNativeLibrary did not record a native load attempt")
	}
}
