package gateway

import (
	"context"
	"testing"
	"time"
)

func TestWorkGitLookupLeavesStalledMetadataUnknown(t *testing.T) {
	started := make(chan struct{})
	unblock := make(chan struct{})
	finished := make(chan struct{})
	lookup := workGitLookup{slots: make(chan struct{}, 1), read: func(string) string {
		close(started)
		<-unblock
		close(finished)
		return "yes"
	}}
	dir := t.TempDir()
	first := make(chan string, 1)
	go func() { first <- lookup.get(t.Context(), dir) }()
	t.Cleanup(func() {
		close(unblock)
		select {
		case <-finished:
		case <-time.After(5 * time.Second):
			t.Error("metadata fixture did not finish")
		}
	})
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("metadata fixture did not start")
	}
	select {
	case got := <-first:
		if got != "" {
			t.Fatalf("stalled metadata reported %q, want unknown", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("stalled metadata held the request open")
	}

	if got := lookup.get(context.Background(), "another project"); got != "" {
		t.Fatalf("saturated metadata lookup reported %q, want unknown", got)
	}
}
