//go:build linux

package scrapefileclean

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Rename cookies are the only reason an idle watcher needs a poll deadline.
func TestNativeWatchExpireTimeout(t *testing.T) {
	now := time.Now()
	w := &nativeWatcher{pending: map[uint32]renamePending{}}
	if got := w.expireTimeout(); got != -1 {
		t.Fatalf("empty pending timeout = %d, want -1 (block)", got)
	}
	w.pending[1] = renamePending{path: "/old", at: now.Add(-2 * time.Second)}
	if got := w.expireTimeout(); got != 0 {
		t.Fatalf("overdue pending timeout = %d, want 0", got)
	}
	w.pending = map[uint32]renamePending{
		1: {path: "/later", at: now},
		2: {path: "/sooner", at: now.Add(-400 * time.Millisecond)},
	}
	if got := w.expireTimeout(); got < 50 || got > 150 {
		t.Fatalf("pending timeout = %d, want about 100ms for the oldest cookie", got)
	}
}

func TestNativeWatchIdleCloseIsPrompt(t *testing.T) {
	root := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	watcher, err := NativeWatch(ctx, root, testNativeOpen(t, root), func(error) {})
	if err != nil {
		t.Fatalf("NativeWatch: %v", err)
	}
	done := make(chan struct{})
	go func() {
		if err := watcher.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("idle watcher Close blocked without a periodic tick")
	}
}

// A file moved out of the root has no matching MOVED_TO; the poll deadline
// must still expire the rename cookie and emit the deletion after 500ms.
func TestNativeWatchMovedOutRenameExpires(t *testing.T) {
	outer := t.TempDir()
	root := filepath.Join(outer, "root")
	outside := filepath.Join(outer, "outside")
	for _, dir := range []string{root, outside} {
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	path := filepath.Join(root, "moved-out.mkv")
	if err := os.WriteFile(path, []byte("owned"), 0o600); err != nil {
		t.Fatal(err)
	}
	h := startNativeWatch(t, root, testNativeOpen(t, root))
	started := time.Now()
	if err := os.Rename(path, filepath.Join(outside, "moved-out.mkv")); err != nil {
		t.Fatal(err)
	}
	h.await(t, "moved-out deletion "+path, func(event Event) bool {
		return event.Kind == "deleted" && event.Path == path && !event.Directory
	})
	if elapsed := time.Since(started); elapsed < 400*time.Millisecond {
		t.Fatalf("moved-out cookie expired after %v, want the source 500ms window", elapsed)
	}
}
