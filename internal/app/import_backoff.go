package app

import "time"

// Import admission can see queued due imports that cannot be claimed yet:
// an overlapping import is running/waiting, or an exclusive operation needs
// active work to drain first. Repeating the SQL candidate scan and scope reads
// every queue poll cannot change that answer; back off exponentially until a
// real event (new import work, admission release, claim success) arrives.
var importBackoffDelays = [...]time.Duration{
	2 * time.Second,
	4 * time.Second,
	8 * time.Second,
	16 * time.Second,
	30 * time.Second,
}

func (a *App) noteImportAdmissionBlocked(now time.Time) {
	due := a.importDueCount(now)
	a.importBackoffMu.Lock()
	if a.importBlockedStep < len(importBackoffDelays) {
		a.importBlockedStep++
	}
	delay := importBackoffDelays[a.importBlockedStep-1]
	a.importBlockedUntil = now.Add(delay)
	a.importBlockedDue = due
	a.importBackoffMu.Unlock()
}

func (a *App) clearImportAdmissionBackoff() {
	a.importBackoffMu.Lock()
	a.importBlockedUntil = time.Time{}
	a.importBlockedStep = 0
	a.importBlockedDue = 0
	a.importBackoffMu.Unlock()
}

// importBackoffHolds reports whether the queue poller should leave the import
// lane asleep. Work that became due after the blocked pass (for example a
// deferred retry whose RunAt elapsed) changes the in-memory due count and
// wakes the lane even though the older blocked rows still hold the backoff.
func (a *App) importBackoffHolds(at time.Time) bool {
	a.importBackoffMu.Lock()
	until, due := a.importBlockedUntil, a.importBlockedDue
	a.importBackoffMu.Unlock()
	if !until.After(at) {
		return false
	}
	return a.importDueCount(at) == due
}

// importBackoffState exposes the bounded backoff state to tests.
func (a *App) importBackoffState() (time.Time, int, int) {
	a.importBackoffMu.Lock()
	defer a.importBackoffMu.Unlock()
	return a.importBlockedUntil, a.importBlockedStep, a.importBlockedDue
}

func (a *App) signalImportWake() {
	select {
	case a.importWake <- struct{}{}:
	default:
	}
}

// wakeImportQueuedWork is the real-work wake: it clears the blocked backoff
// and releases the import lane. The periodic queue poller uses
// signalImportWake so its own wake can never reset the backoff.
func (a *App) wakeImportQueuedWork() {
	a.clearImportAdmissionBackoff()
	a.signalImportWake()
}
