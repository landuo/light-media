package app

import (
	"context"
	"strings"
	"sync"

	"light-media/internal/download"
)

type directoryDownloaderList struct {
	done  chan struct{}
	tasks []download.Task
	err   error
}

type directoryDownloaderFiles struct {
	done  chan struct{}
	files []download.File
	err   error
}

type directoryDownloaderTaskState struct {
	done    chan struct{}
	states  map[string]directoryTaskState
	natives map[string]NativeDownload
	err     error
}

type directoryDownloaderCycle struct {
	mu      sync.Mutex
	entries map[string]*directoryDownloaderList
	files   map[string]*directoryDownloaderFiles
	states  map[string]*directoryDownloaderTaskState
}

type directoryDownloaderCycleKey struct{}

// withDirectoryDownloaderCycle lets one periodic poll reuse each downloader's
// task list across every monitored directory rule. Callers that do not use a
// cycle keep the previous one-call behavior.
func withDirectoryDownloaderCycle(ctx context.Context) context.Context {
	if _, ok := ctx.Value(directoryDownloaderCycleKey{}).(*directoryDownloaderCycle); ok {
		return ctx
	}
	return context.WithValue(ctx, directoryDownloaderCycleKey{}, &directoryDownloaderCycle{
		entries: map[string]*directoryDownloaderList{},
		files:   map[string]*directoryDownloaderFiles{},
		states:  map[string]*directoryDownloaderTaskState{},
	})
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

func (a *App) directoryDownloaderFileList(ctx context.Context, client *download.Client, id, hash string) ([]download.File, error) {
	cycle, _ := ctx.Value(directoryDownloaderCycleKey{}).(*directoryDownloaderCycle)
	if cycle == nil {
		return client.Files(ctx, hash)
	}
	key := id + "\x00" + strings.ToLower(hash)
	cycle.mu.Lock()
	if entry, ok := cycle.files[key]; ok {
		cycle.mu.Unlock()
		select {
		case <-entry.done:
			return entry.files, entry.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	entry := &directoryDownloaderFiles{done: make(chan struct{})}
	cycle.files[key] = entry
	cycle.mu.Unlock()
	files, err := client.Files(ctx, hash)
	entry.files, entry.err = files, err
	close(entry.done)
	return files, err
}

func (a *App) directoryDownloadTaskStateCached(ctx context.Context, downloaderID string) (map[string]directoryTaskState, map[string]NativeDownload, error) {
	cycle, _ := ctx.Value(directoryDownloaderCycleKey{}).(*directoryDownloaderCycle)
	if cycle == nil {
		return a.directoryDownloadTaskState(ctx, downloaderID)
	}
	cycle.mu.Lock()
	if entry, ok := cycle.states[downloaderID]; ok {
		cycle.mu.Unlock()
		select {
		case <-entry.done:
			return entry.states, entry.natives, entry.err
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		}
	}
	entry := &directoryDownloaderTaskState{done: make(chan struct{})}
	cycle.states[downloaderID] = entry
	cycle.mu.Unlock()
	states, natives, err := a.directoryDownloadTaskState(ctx, downloaderID)
	entry.states, entry.natives, entry.err = states, natives, err
	close(entry.done)
	return states, natives, err
}
