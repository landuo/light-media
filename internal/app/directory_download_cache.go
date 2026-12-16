package app

import (
	"context"
	"sync"

	"light-media/internal/download"
)

type directoryDownloaderList struct {
	done  chan struct{}
	tasks []download.Task
	err   error
}

type directoryDownloaderCycle struct {
	mu      sync.Mutex
	entries map[string]*directoryDownloaderList
}

type directoryDownloaderCycleKey struct{}

// withDirectoryDownloaderCycle lets one periodic poll reuse each downloader's
// task list across every monitored directory rule. Callers that do not use a
// cycle keep the previous one-call behavior.
func withDirectoryDownloaderCycle(ctx context.Context) context.Context {
	if _, ok := ctx.Value(directoryDownloaderCycleKey{}).(*directoryDownloaderCycle); ok {
		return ctx
	}
	return context.WithValue(ctx, directoryDownloaderCycleKey{}, &directoryDownloaderCycle{entries: map[string]*directoryDownloaderList{}})
}

func (a *App) directoryDownloaderTasks(ctx context.Context, client *download.Client, id string) ([]download.Task, error) {
	cycle, _ := ctx.Value(directoryDownloaderCycleKey{}).(*directoryDownloaderCycle)
	if cycle == nil {
		return client.List(ctx)
	}
	cycle.mu.Lock()
	if entry, ok := cycle.entries[id]; ok {
		cycle.mu.Unlock()
		select {
		case <-entry.done:
			return entry.tasks, entry.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	entry := &directoryDownloaderList{done: make(chan struct{})}
	cycle.entries[id] = entry
	cycle.mu.Unlock()
	tasks, err := client.List(ctx)
	entry.tasks, entry.err = tasks, err
	close(entry.done)
	return tasks, err
}
