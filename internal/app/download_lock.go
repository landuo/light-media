package app

import "sync"

// lockDownloader serializes work for one downloader. A shared read lock keeps
// operations that touch every downloader or change settings mutually exclusive,
// while different downloaders can make network calls at the same time.
func (a *App) lockDownloader(id string) func() {
	a.downloadMu.RLock()
	unlock := a.lockDownloaderRead(id)
	return func() {
		unlock()
		a.downloadMu.RUnlock()
	}
}

// lockDownloaderRead is used by callers that already hold downloadMu.RLock.
func (a *App) lockDownloaderRead(id string) func() {
	value, _ := a.downloadLocks.LoadOrStore(id, &sync.Mutex{})
	lock := value.(*sync.Mutex)
	lock.Lock()
	return lock.Unlock
}
