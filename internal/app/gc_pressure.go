package app

import (
	"context"
	"fmt"
	"runtime"
	"runtime/metrics"
	"time"
)

// A Go heap limit (GOMEMLIMIT) at or below the live set pins every GC goal to
// the live heap: the cycle ends exactly where the next one begins, so the
// collector runs continuously and burns a core on marking alone. The runtime
// has no built-in warning for that, and the symptom (one busy CPU, no error)
// is easy to read as a business loop. 0.58.95 on the NAS did exactly this:
// 56 MiB limit against a 50 MB live heap produced 1.17M collections in 29
// hours and 70%-90% of one core.
const (
	gcPressureInterval       = 10 * time.Second
	gcPressureRepeatInterval = 5 * time.Minute
	gcPressureSustainSamples = 3
	// Below this the clamped goal is harmless: marking a few MiB is cheap, and
	// a young process would otherwise warn during its first allocator warm-up.
	gcPressureMinLive = 8 << 20
)

// gcPressureSampleNames are the runtime metrics the monitor reads. They live in
// one place so a rename cannot silently turn the readings into zeroes.
var gcPressureSampleNames = []string{
	"/gc/heap/live:bytes",
	"/gc/heap/goal:bytes",
	"/gc/gomemlimit:bytes",
}

// gcGoalClamped reports whether the heap goal sits on the live set instead of
// the GOGC target. When the limit binds, the runtime still allows a small
// margin, so compare with a few percent of slack instead of equality.
func gcGoalClamped(live, goal uint64) bool {
	if live == 0 || goal == 0 {
		return false
	}
	return goal <= live+live/20
}

// gcPressureTracker turns a stream of heap samples into at most one warning per
// repeat interval and one recovery entry, so a long clamped window cannot flood
// the log and a momentary dip cannot hide it.
type gcPressureTracker struct {
	clamped  int
	warned   bool
	lastWarn time.Time
}

// observe folds one sample into the tracker. It reports a warning when clamping
// has been sustained for gcPressureSustainSamples, and a recovery when a
// previously warned goal clears.
func (t *gcPressureTracker) observe(live, goal uint64, now time.Time) (warn, recovered bool) {
	if live < gcPressureMinLive || !gcGoalClamped(live, goal) {
		t.clamped = 0
		if t.warned {
			t.warned = false
			return false, true
		}
		return false, false
	}
	t.clamped++
	if t.clamped < gcPressureSustainSamples {
		return false, false
	}
	if t.warned && now.Sub(t.lastWarn) < gcPressureRepeatInterval {
		return false, false
	}
	t.warned = true
	t.lastWarn = now
	return true, false
}

// gcPressureMessage names the numbers an operator needs to act: the live set,
// the goal the runtime can actually reach, the configured limit and the
// observed collection rate.
func gcPressureMessage(live, goal, limit uint64, perSecond float64) string {
	return fmt.Sprintf("垃圾回收目标被内存上限钳制：活堆 %dMiB，目标 %dMiB，上限 %dMiB，最近 %.1f 次/秒；GOMEMLIMIT 低于活堆会让回收连续运行并占满 CPU，请提高 GOMEMLIMIT",
		live>>20, goal>>20, limit>>20, perSecond)
}

// runGCPressureMonitor samples the GC goal while the app runs.
func (a *App) runGCPressureMonitor(ctx context.Context) {
	ticker := time.NewTicker(gcPressureInterval)
	defer ticker.Stop()
	samples := make([]metrics.Sample, len(gcPressureSampleNames))
	for i, name := range gcPressureSampleNames {
		samples[i].Name = name
	}
	var previous runtime.MemStats
	runtime.ReadMemStats(&previous)
	var tracker gcPressureTracker
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		metrics.Read(samples)
		live := samples[0].Value.Uint64()
		goal := samples[1].Value.Uint64()
		limit := samples[2].Value.Uint64()
		var current runtime.MemStats
		runtime.ReadMemStats(&current)
		collections := float64(current.NumGC-previous.NumGC) / gcPressureInterval.Seconds()
		previous = current
		warn, recovered := tracker.observe(live, goal, time.Now())
		if warn {
			a.log("WARN", "runtime", "memory_limit_gc_clamped", gcPressureMessage(live, goal, limit, collections), "", "")
		}
		if recovered {
			a.log("INFO", "runtime", "memory_limit_gc_recovered",
				fmt.Sprintf("垃圾回收目标恢复：活堆 %dMiB，目标 %dMiB", live>>20, goal>>20), "", "")
		}
	}
}
