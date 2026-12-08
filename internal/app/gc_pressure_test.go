package app

import (
	"runtime/metrics"
	"strings"
	"testing"
	"time"
)

func TestGCGoalClamped(t *testing.T) {
	for _, tc := range []struct {
		name string
		live uint64
		goal uint64
		want bool
	}{
		{"goal equal to live", 50 << 20, 50 << 20, true},
		{"goal inside the margin", 50 << 20, 51 << 20, true},
		{"goal above the margin", 50 << 20, 54 << 20, false},
		{"ordinary GOGC goal", 50 << 20, 150 << 20, false},
		{"small live set is still classified", 4 << 20, 4 << 20, true},
		{"no live set", 0, 10 << 20, false},
		{"no goal", 10 << 20, 0, false},
	} {
		if got := gcGoalClamped(tc.live, tc.goal); got != tc.want {
			t.Fatalf("%s: gcGoalClamped(%d, %d) = %v, want %v", tc.name, tc.live, tc.goal, got, tc.want)
		}
	}
}

func TestGCPressureMessageNamesTheLimit(t *testing.T) {
	message := gcPressureMessage(50<<20, 50<<20, 56<<20, 11.5)
	for _, want := range []string{"活堆 50MiB", "目标 50MiB", "上限 56MiB", "11.5 次/秒", "GOMEMLIMIT"} {
		if !strings.Contains(message, want) {
			t.Fatalf("message %q does not name %q", message, want)
		}
	}
}

func TestGCPressureTrackerSustainsAndRecovers(t *testing.T) {
	const live = 50 << 20
	now := time.Unix(1_700_000_000, 0)
	var tracker gcPressureTracker
	warn := func(at time.Time) bool {
		w, _ := tracker.observe(live, live, at)
		return w
	}
	if warn(now) || warn(now.Add(10*time.Second)) {
		t.Fatal("warning fired before clamping was sustained")
	}
	if !warn(now.Add(20 * time.Second)) {
		t.Fatal("warning did not fire for sustained clamping")
	}
	if warn(now.Add(30 * time.Second)) {
		t.Fatal("warning repeated inside the repeat interval")
	}
	if !warn(now.Add(gcPressureRepeatInterval + 20*time.Second)) {
		t.Fatal("warning did not repeat after the interval")
	}
	// A healthy sample reports recovery exactly once.
	_, recovered := tracker.observe(live, 3*live, now.Add(time.Hour))
	if !recovered {
		t.Fatal("no recovery after the goal cleared")
	}
	if _, again := tracker.observe(live, 3*live, now.Add(time.Hour+10*time.Second)); again {
		t.Fatal("recovery repeated")
	}
	// Recovery resets the sustain counter: one clamped sample is not enough.
	if warn(now.Add(time.Hour + 20*time.Second)) {
		t.Fatal("warning fired without a fresh sustain window")
	}
}

func TestGCPressureTrackerIgnoresSmallLiveSet(t *testing.T) {
	var tracker gcPressureTracker
	now := time.Unix(1_700_000_000, 0)
	for i := 0; i < 6; i++ {
		if warn, _ := tracker.observe(4<<20, 4<<20, now.Add(time.Duration(i)*10*time.Second)); warn {
			t.Fatal("warning fired below the live-set floor")
		}
	}
}

func TestGCPressureMetricsAreReadable(t *testing.T) {
	samples := make([]metrics.Sample, len(gcPressureSampleNames))
	for i, name := range gcPressureSampleNames {
		samples[i].Name = name
	}
	metrics.Read(samples)
	for i, sample := range samples {
		if sample.Value.Kind() != metrics.KindUint64 {
			t.Fatalf("metric %q is %v, want KindUint64", gcPressureSampleNames[i], sample.Value.Kind())
		}
	}
}
