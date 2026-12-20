//go:build linux

package removelink

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Stale move cookies are the only reason an idle observer needs a deadline.
func TestLinuxObserverExpireTimeout(t *testing.T) {
	now := time.Now()
	w := &inotifyObserver{pending: map[uint32]pendingMove{}}
	if got := w.expireTimeout(); got != -1 {
		t.Fatalf("empty pending timeout = %d, want -1 (block)", got)
	}
	w.pending[1] = pendingMove{path: "/old", at: now.Add(-2 * time.Second)}
	if got := w.expireTimeout(); got != 0 {
		t.Fatalf("overdue pending timeout = %d, want 0", got)
	}
	w.pending = map[uint32]pendingMove{
		1: {path: "/later", at: now},
		2: {path: "/sooner", at: now.Add(-400 * time.Millisecond)},
	}
	if got := w.expireTimeout(); got < 50 || got > 150 {
		t.Fatalf("pending timeout = %d, want about 100ms for the oldest cookie", got)
	}
}

func TestLinuxSourceObserverIdleStopsWithoutWait(t *testing.T) {
	watcher, err := sourceObserver(Watch{Path: t.TempDir(), Mode: "hardlink"})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		watcher.Close()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("idle observer Close blocked without a periodic tick")
	}
}

// A moved-out entry has no matching MOVED_TO, so the poll deadline must wake
// the observer and emit the same delayed deletion as the source watchdog.
func TestLinuxSourceObserverMovedOutExpires(t *testing.T) {
	outer := t.TempDir()
	root := filepath.Join(outer, "watch")
	outside := filepath.Join(outer, "outside")
	for _, dir := range []string{root, outside} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	path := filepath.Join(root, "moved-out.mkv")
	if err := os.WriteFile(path, []byte("owned"), 0600); err != nil {
		t.Fatal(err)
	}
	watcher, err := sourceObserver(Watch{Path: root, Mode: "hardlink"})
	if err != nil {
		t.Fatal(err)
	}
	defer watcher.Close()
	if err := os.Rename(path, filepath.Join(outside, "moved-out.mkv")); err != nil {
		t.Fatal(err)
	}
	deadline := time.NewTimer(3 * time.Second)
	defer deadline.Stop()
	for {
		select {
		case event, ok := <-watcher.Events():
			if !ok {
				t.Fatal("observer ended before the stale move cookie expired")
			}
			if event.Err != nil {
				t.Fatal(event.Err)
			}
			if event.Kind == "deleted" && event.Path == path && !event.Directory {
				return
			}
		case <-deadline.C:
			t.Fatal("moved-out file never expired through the poll deadline")
		}
	}
}
