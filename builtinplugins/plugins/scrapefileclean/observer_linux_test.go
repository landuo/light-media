//go:build linux

package scrapefileclean

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// testNativeOpen mirrors the open callback plugin.go hands to NativeWatch: it
// stays inside the authorized root and pins the root inode.
func testNativeOpen(t *testing.T, root string) func(string) (*os.File, error) {
	t.Helper()
	info, err := os.Stat(root)
	if err != nil {
		t.Fatalf("stat root: %v", err)
	}
	id, err := fileIdentity(info)
	if err != nil {
		t.Fatalf("root identity: %v", err)
	}
	pin := authorizedRoot{path: root, id: id}
	return func(path string) (*os.File, error) {
		if !inside(root, path) || internalPath(path) {
			return nil, fs.ErrPermission
		}
		return openNativeDirectory(path, &pin)
	}
}

type nativeWatchHarness struct {
	events  <-chan Event
	reports <-chan error
}

func startNativeWatch(t *testing.T, root string, open func(string) (*os.File, error)) nativeWatchHarness {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	reports := make(chan error, 16)
	watcher, err := NativeWatch(ctx, root, open, func(err error) { reports <- err })
	if err != nil {
		cancel()
		t.Fatalf("NativeWatch: %v", err)
	}
	t.Cleanup(func() {
		cancel()
		if err := watcher.Close(); err != nil {
			t.Errorf("close watcher: %v", err)
		}
	})
	return nativeWatchHarness{events: watcher.Events(), reports: reports}
}

// await reads until match accepts an event, failing if the watcher reports a
// loss or stops first. Events that do not match are discarded.
func (h nativeWatchHarness) await(t *testing.T, what string, match func(Event) bool) Event {
	t.Helper()
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	for {
		select {
		case err := <-h.reports:
			t.Fatalf("watcher stopped while waiting for %s: %v", what, err)
		case event, ok := <-h.events:
			if !ok {
				t.Fatalf("watcher event stream closed while waiting for %s", what)
			}
			if match(event) {
				return event
			}
		case <-timer.C:
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

// quiet asserts that no more matching events arrive and that the watcher did
// not fail while the tree is idle.
func (h nativeWatchHarness) quiet(t *testing.T, wait time.Duration, match func(Event) bool) {
	t.Helper()
	timer := time.NewTimer(wait)
	defer timer.Stop()
	for {
		select {
		case err := <-h.reports:
			t.Fatalf("watcher stopped while idle: %v", err)
		case event, ok := <-h.events:
			if !ok {
				t.Fatal("watcher event stream closed while idle")
			}
			if match(event) {
				t.Fatalf("duplicate event while idle: %#v", event)
			}
		case <-timer.C:
			return
		}
	}
}

// removeSource deletes a real source file after a child-directory race and
// asserts that its deletion is delivered exactly once.
func (h nativeWatchHarness) removeSource(t *testing.T, source string) {
	t.Helper()
	if err := os.Remove(source); err != nil {
		t.Fatalf("remove source: %v", err)
	}
	h.await(t, "source deletion "+source, func(event Event) bool {
		return event.Kind == "deleted" && event.Path == source && !event.Directory
	})
	h.quiet(t, 250*time.Millisecond, func(event Event) bool {
		return event.Kind == "deleted" && event.Path == source
	})
}

// A watcher that fails on a child directory vanishing while the initial tree
// walk opens it would never deliver any later source deletion.
func TestNativeWatchChildVanishDuringInitialScan(t *testing.T) {
	root := t.TempDir()
	transient := filepath.Join(root, "qBittorrent-temp__DHPfDF")
	if err := os.MkdirAll(filepath.Join(transient, "nested"), 0o755); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(root, "source.mkv")
	if err := os.WriteFile(source, []byte("owned"), 0o600); err != nil {
		t.Fatal(err)
	}
	base := testNativeOpen(t, root)
	var hookRan atomic.Bool
	open := func(path string) (*os.File, error) {
		if path == transient {
			hookRan.Store(true)
			if err := os.RemoveAll(transient); err != nil {
				return nil, err
			}
		}
		return base(path)
	}
	h := startNativeWatch(t, root, open)
	if !hookRan.Load() {
		t.Fatal("initial tree walk never opened the transient directory")
	}
	// The parent watch still reports the vanishing directory itself.
	h.await(t, "vanished directory deletion", func(event Event) bool {
		return event.Kind == "deleted" && event.Path == transient && event.Directory
	})
	h.removeSource(t, source)
}

// A directory can also disappear after addTree opened it and installed its
// watch, leaving Readdir with ENOENT; that race must be tolerated as well.
func TestNativeWatchChildVanishAfterOpen(t *testing.T) {
	root := t.TempDir()
	transient := filepath.Join(root, "qBittorrent-temp__opened")
	if err := os.MkdirAll(filepath.Join(transient, "nested"), 0o755); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(root, "source.mkv")
	if err := os.WriteFile(source, []byte("owned"), 0o600); err != nil {
		t.Fatal(err)
	}
	base := testNativeOpen(t, root)
	var hookRan atomic.Bool
	open := func(path string) (*os.File, error) {
		f, err := base(path)
		if err != nil {
			return nil, err
		}
		if path == transient {
			hookRan.Store(true)
			if err := os.RemoveAll(transient); err != nil {
				_ = f.Close()
				return nil, err
			}
		}
		return f, nil
	}
	h := startNativeWatch(t, root, open)
	if !hookRan.Load() {
		t.Fatal("initial tree walk never opened the transient directory")
	}
	h.await(t, "vanished opened directory deletion", func(event Event) bool {
		return event.Kind == "deleted" && event.Path == transient && event.Directory
	})
	h.removeSource(t, source)
}

// IN_CREATE of a temporary directory whose open races with its removal must
// not stop the observer.
func TestNativeWatchChildVanishAfterCreate(t *testing.T) {
	root := t.TempDir()
	source := filepath.Join(root, "source.mkv")
	if err := os.WriteFile(source, []byte("owned"), 0o600); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(root, "qBittorrent-temp__LbEEGi")
	base := testNativeOpen(t, root)
	var hookRan atomic.Bool
	open := func(path string) (*os.File, error) {
		if path == target {
			hookRan.Store(true)
			if err := os.RemoveAll(target); err != nil {
				return nil, err
			}
		}
		return base(path)
	}
	h := startNativeWatch(t, root, open)
	if err := os.Mkdir(target, 0o755); err != nil {
		t.Fatal(err)
	}
	h.await(t, "created transient directory", func(event Event) bool {
		return event.Kind == "created" && event.Path == target && event.Directory
	})
	h.await(t, "deleted transient directory", func(event Event) bool {
		return event.Kind == "deleted" && event.Path == target && event.Directory
	})
	if !hookRan.Load() {
		t.Fatal("IN_CREATE handler never walked the transient directory")
	}
	h.removeSource(t, source)
}

// IN_MOVED_TO of a temporary directory entering the watched tree whose walk
// races with its removal must not stop the observer.
func TestNativeWatchChildVanishAfterMoveIn(t *testing.T) {
	parent := t.TempDir()
	root := filepath.Join(parent, "root")
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(root, "source.mkv")
	if err := os.WriteFile(source, []byte("owned"), 0o600); err != nil {
		t.Fatal(err)
	}
	incoming := filepath.Join(parent, "incoming")
	if err := os.Mkdir(incoming, 0o755); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(root, "qBittorrent-temp__moved")
	base := testNativeOpen(t, root)
	var hookRan atomic.Bool
	open := func(path string) (*os.File, error) {
		if path == target {
			hookRan.Store(true)
			if err := os.RemoveAll(target); err != nil {
				return nil, err
			}
		}
		return base(path)
	}
	h := startNativeWatch(t, root, open)
	if err := os.Rename(incoming, target); err != nil {
		t.Fatal(err)
	}
	h.await(t, "moved-in transient directory", func(event Event) bool {
		return event.Kind == "created" && event.Path == target && event.Directory
	})
	h.await(t, "deleted moved-in transient directory", func(event Event) bool {
		return event.Kind == "deleted" && event.Path == target && event.Directory
	})
	if !hookRan.Load() {
		t.Fatal("IN_MOVED_TO handler never walked the transient directory")
	}
	h.removeSource(t, source)
}

// A directory rename within the watched tree walks the destination; a nested
// directory vanishing during that walk must not stop the observer or suppress
// the moved event for the sibling file.
func TestNativeWatchChildVanishDuringDirectoryMoveWalk(t *testing.T) {
	root := t.TempDir()
	srcDir := filepath.Join(root, "a")
	if err := os.MkdirAll(filepath.Join(srcDir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	movedFile := filepath.Join(srcDir, "keep.mkv")
	if err := os.WriteFile(movedFile, []byte("owned"), 0o600); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(root, "source.mkv")
	if err := os.WriteFile(source, []byte("owned"), 0o600); err != nil {
		t.Fatal(err)
	}
	dstDir := filepath.Join(root, "b")
	lost := filepath.Join(dstDir, "sub")
	base := testNativeOpen(t, root)
	var hookRan atomic.Bool
	open := func(path string) (*os.File, error) {
		if path == lost {
			hookRan.Store(true)
			if err := os.RemoveAll(lost); err != nil {
				return nil, err
			}
		}
		return base(path)
	}
	h := startNativeWatch(t, root, open)
	if err := os.Rename(srcDir, dstDir); err != nil {
		t.Fatal(err)
	}
	h.await(t, "moved sibling file", func(event Event) bool {
		return event.Kind == "moved" && event.Path == movedFile && event.Dest == filepath.Join(dstDir, "keep.mkv")
	})
	h.await(t, "deleted nested directory", func(event Event) bool {
		return event.Kind == "deleted" && event.Path == lost && event.Directory
	})
	if !hookRan.Load() {
		t.Fatal("directoryMove walk never opened the vanished nested directory")
	}
	h.removeSource(t, source)
}

// A child watch descriptor disappearing is routine; only the root watch going
// away is root loss.
func TestNativeWatchIgnoredWatches(t *testing.T) {
	root := t.TempDir()
	child := filepath.Join(root, "child")
	for _, sample := range []struct {
		name     string
		dir      string
		rootLoss bool
	}{
		{"child", child, false},
		{"root", root, true},
	} {
		t.Run(sample.name, func(t *testing.T) {
			reports := make(chan error, 1)
			events := make(chan Event, 1)
			canceled := false
			w := &nativeWatcher{
				root:   root,
				dirs:   map[int]string{7: sample.dir},
				events: events,
				report: func(err error) { reports <- err },
				cancel: func() { canceled = true },
			}
			w.event(7, syscall.IN_IGNORED, 0, "")
			if _, ok := w.dirs[7]; ok {
				t.Fatal("IN_IGNORED did not remove the watch descriptor")
			}
			if canceled != sample.rootLoss {
				t.Fatalf("canceled = %v, want %v", canceled, sample.rootLoss)
			}
			select {
			case err := <-reports:
				if !sample.rootLoss || err == nil || !strings.Contains(err.Error(), "authorized watch root moved or disappeared") {
					t.Fatalf("IN_IGNORED reported %v", err)
				}
			default:
				if sample.rootLoss {
					t.Fatal("root IN_IGNORED did not report root loss")
				}
			}
			select {
			case event := <-events:
				t.Fatalf("IN_IGNORED sent event %#v", event)
			default:
			}
		})
	}
}

// A root that is already gone at startup is a start failure, not a transient
// child race.
func TestNativeWatchMissingRootFailsStartup(t *testing.T) {
	root := filepath.Join(t.TempDir(), "missing")
	reported := false
	watcher, err := NativeWatch(context.Background(), root, func(string) (*os.File, error) {
		return nil, fs.ErrNotExist
	}, func(error) { reported = true })
	if watcher != nil {
		_ = watcher.Close()
		t.Fatal("NativeWatch returned a watcher for a missing root")
	}
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("NativeWatch error = %v, want fs.ErrNotExist", err)
	}
	if reported {
		t.Fatal("startup failure was reported as a runtime loss")
	}
}

// Losing the authorized root itself is not a child race: the observer must
// report the loss and stop rather than silently watching nothing.
func TestNativeWatchRootLoss(t *testing.T) {
	for _, sample := range []struct {
		name string
		lose func(root, displaced string) error
	}{
		{"removed", func(root, _ string) error { return os.Remove(root) }},
		{"moved", func(root, displaced string) error { return os.Rename(root, displaced) }},
	} {
		t.Run(sample.name, func(t *testing.T) {
			parent := t.TempDir()
			root := filepath.Join(parent, "root")
			if err := os.Mkdir(root, 0o755); err != nil {
				t.Fatal(err)
			}
			displaced := filepath.Join(parent, "displaced")
			h := startNativeWatch(t, root, testNativeOpen(t, root))
			if err := sample.lose(root, displaced); err != nil {
				t.Fatal(err)
			}
			timer := time.NewTimer(5 * time.Second)
			defer timer.Stop()
			select {
			case err := <-h.reports:
				if err == nil || !strings.Contains(err.Error(), "authorized watch root moved or disappeared") {
					t.Fatalf("root loss reported as %v", err)
				}
			case event, ok := <-h.events:
				if ok {
					t.Fatalf("root loss delivered an event instead of failing: %#v", event)
				}
				t.Fatal("watcher stopped before reporting root loss")
			case <-timer.C:
				t.Fatal("root loss did not stop the observer")
			}
			// The event stream must close and no further event may be served.
			select {
			case event, ok := <-h.events:
				if ok {
					t.Fatalf("event after root loss: %#v", event)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("event stream stayed open after root loss")
			}
		})
	}
}
