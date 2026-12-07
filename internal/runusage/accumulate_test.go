// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package runusage

import (
	"encoding/json"
	"fmt"
	"math"
	"math/rand"
	"strings"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

var (
	t0       = time.Unix(1_700_000_000, 0).UTC()
	interval = 30 * time.Second
)

func f(v float64) *float64 { return &v }

func ctr(id string, total float64, at time.Time, ws int64) runner.UsagePart {
	return runner.UsagePart{Instance: id, CPUSecondsTotal: f(total), At: at, WorkingSetBytes: ws}
}

func rate(id string, cores float64, win time.Duration, at time.Time, ws int64) runner.UsagePart {
	return runner.UsagePart{Instance: id, CPUCores: f(cores), Window: win, At: at, WorkingSetBytes: ws}
}

func rd(parts ...runner.UsagePart) runner.SandboxUsage {
	return runner.SandboxUsage{Parts: parts, Complete: true, Origin: "docker"}
}

func apply(st types.RunUsageState, r runner.SandboxUsage) types.RunUsageState {
	return Apply(st, r, t0, t0.Add(24*time.Hour), interval)
}

func near(t *testing.T, name string, got, want float64) {
	t.Helper()
	if math.Abs(got-want) > 1e-9 {
		t.Errorf("%s = %v, want %v", name, got, want)
	}
}

func TestUsage_CounterDeltas(t *testing.T) {
	st := apply(types.RunUsageState{}, rd(ctr("a", 10, t0.Add(time.Minute), 100)))
	near(t, "first sight adds its whole total", st.CPUSeconds, 10)
	st = apply(st, rd(ctr("a", 25, t0.Add(2*time.Minute), 300)))
	near(t, "rising total adds the difference", st.CPUSeconds, 25)
	if st.Peak != 300 || st.Source != types.RunUsageSourceCgroup {
		t.Errorf("peak %d source %q", st.Peak, st.Source)
	}
}

func TestUsage_InstanceRestart(t *testing.T) {
	st := apply(types.RunUsageState{}, rd(ctr("a", 100, t0.Add(time.Minute), 1), ctr("b", 50, t0.Add(time.Minute), 1)))
	st = apply(st, rd(ctr("a", 4, t0.Add(2*time.Minute), 1), ctr("b", 60, t0.Add(2*time.Minute), 1)))
	near(t, "a restarted adds only its new total, b adds its delta", st.CPUSeconds, 150+4+10)
}

func TestUsage_ProxyReplacedAgentContinues(t *testing.T) {
	st := apply(types.RunUsageState{}, rd(ctr("agent", 10, t0.Add(time.Minute), 1), ctr("proxy1", 2, t0.Add(time.Minute), 1)))
	st = apply(st, rd(ctr("agent", 20, t0.Add(2*time.Minute), 1), ctr("proxy2", 1, t0.Add(2*time.Minute), 1)))
	near(t, "agent never double-charged; the new proxy adds its whole total", st.CPUSeconds, 20+2+1)
	st = apply(st, rd(ctr("agent", 30, t0.Add(3*time.Minute), 1), ctr("proxy2", 3, t0.Add(3*time.Minute), 1)))
	near(t, "the old proxy adds nothing more", st.CPUSeconds, 30+2+3)
}

func TestUsage_PodMetricsDedupAndFirstSample(t *testing.T) {
	w := 15 * time.Second
	at := t0.Add(10 * time.Second)
	st := apply(types.RunUsageState{}, rd(rate("p/c", 2, w, at, 1)))
	near(t, "first sample is capped at the time since the run's start", st.CPUSeconds, 2*10)
	st = apply(st, rd(rate("p/c", 2, w, at, 1)))
	near(t, "the same timestamp adds once", st.CPUSeconds, 20)
	st = apply(st, rd(rate("p/c", 1, w, at.Add(10*time.Hour), 1)))
	near(t, "a long gap adds at most twice the larger of window and interval", st.CPUSeconds, 20+1*60)
	if st.Source != types.RunUsageSourceMetricsAPI {
		t.Errorf("source %q", st.Source)
	}
	st = apply(types.RunUsageState{}, rd(rate("p/c", 1, w, t0.Add(10*time.Minute), 1)))
	near(t, "a start long ago adds cores x window", st.CPUSeconds, 15)
}

func TestUsage_IncompleteNeverRaisesPeak(t *testing.T) {
	st := apply(types.RunUsageState{}, rd(ctr("a", 1, t0.Add(time.Minute), 100)))
	in := rd(ctr("a", 5, t0.Add(2*time.Minute), 900))
	in.Complete = false
	st = apply(st, in)
	near(t, "an incomplete reading still adds CPU", st.CPUSeconds, 5)
	if st.Peak != 100 {
		t.Errorf("peak = %d, want 100", st.Peak)
	}
	st = apply(st, rd(ctr("a", 6, t0.Add(3*time.Minute), 50), ctr("b", 1, t0.Add(3*time.Minute), 70)))
	if st.Peak != 120 {
		t.Errorf("peak = %d, want the complete sum 120", st.Peak)
	}
}

func TestUsage_StaleSampleNoop(t *testing.T) {
	st := apply(types.RunUsageState{}, rd(ctr("a", 10, t0.Add(2*time.Minute), 500)))
	got := apply(st, rd(ctr("a", 3, t0.Add(time.Minute), 900)))
	if got.CPUSeconds != st.CPUSeconds || got.Peak != st.Peak || !got.SampledAt.Equal(st.SampledAt) {
		t.Errorf("stale sample changed state: %+v -> %+v", st, got)
	}
}

func TestUsage_PreStartRateSampleThenValid(t *testing.T) {
	for _, origin := range []string{"docker", "runner:r1"} {
		for _, at := range []time.Time{t0.Add(-time.Minute), t0} {
			r := rd(rate("p/c", 3, 15*time.Second, at, 1))
			r.Origin = origin
			st := apply(types.RunUsageState{}, r)
			if st.CPUSeconds != 0 || len(st.Counters) != 0 {
				t.Errorf("%s at %v: pre-start part counted: %+v", origin, at.Sub(t0), st)
			}
		}
		r := rd(rate("p/c", 3, 15*time.Second, t0.Add(5*time.Second), 1))
		r.Origin = origin
		st := apply(types.RunUsageState{}, r)
		near(t, origin+" next valid sample is the first", st.CPUSeconds, 15)
	}
}

func TestUsage_DeltaNeverNegative(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	st := types.RunUsageState{}
	for i := 0; i < 2000; i++ {
		id := fmt.Sprintf("i%d", rng.Intn(5))
		at := t0.Add(time.Duration(rng.Intn(100000)-1000) * time.Second)
		var p runner.UsagePart
		if rng.Intn(2) == 0 {
			p = ctr(id, rng.Float64()*100, at, rng.Int63n(1000))
		} else {
			p = rate(id, rng.Float64()*4, time.Duration(rng.Intn(60))*time.Second, at, rng.Int63n(1000))
		}
		next := apply(st, rd(p))
		if next.CPUSeconds < st.CPUSeconds || next.Peak < st.Peak || next.SampledAt.Before(st.SampledAt) {
			t.Fatalf("step %d lowered state: %+v -> %+v", i, st, next)
		}
		st = next
	}
}

func TestUsage_InstanceCap(t *testing.T) {
	st := types.RunUsageState{}
	for tick := 0; tick < 10; tick++ {
		parts := make([]runner.UsagePart, 64)
		for i := range parts {
			parts[i] = ctr(fmt.Sprintf("t%d-i%d", tick, i), 1, t0.Add(time.Duration(tick+1)*time.Minute), 1)
		}
		st = apply(st, rd(parts...))
	}
	if len(st.Counters) != MaxInstances || st.Overflow != 576 {
		t.Errorf("keys %d overflow %d, want 64 and 576", len(st.Counters), st.Overflow)
	}
	near(t, "only the first 64 instances count", st.CPUSeconds, 64)
	st = apply(st, rd(ctr("t0-i0", 3, t0.Add(time.Hour), 1)))
	near(t, "an earlier instance adds only its delta", st.CPUSeconds, 66)
	for _, bad := range []string{strings.Repeat("a", 129), "a b", "a\x00b", "", "é"} {
		if got := apply(types.RunUsageState{}, rd(ctr(bad, 1, t0.Add(time.Minute), 1))); got.CPUSeconds != 0 || len(got.Counters) != 0 {
			t.Errorf("key %q accepted", bad)
		}
	}
	if !ValidInstance(strings.Repeat("a", 128)) || !ValidInstance("ns/pod-1/c.x:y_z") {
		t.Error("valid key refused")
	}
}

func TestUsage_SubMillisecondDeltasKept(t *testing.T) {
	st := types.RunUsageState{}
	for i := 1; i <= 1000; i++ {
		st = apply(st, rd(ctr("a", 0.0004*float64(i), t0.Add(time.Duration(i)*time.Second), 1)))
	}
	near(t, "cpu", st.CPUSeconds, 0.4)
	b, _ := json.Marshal(types.RunUsage{CPUSeconds: math.Round(st.CPUSeconds*1000) / 1000, Source: types.RunUsageSourceCgroup})
	if !strings.Contains(string(b), `"cpu_seconds":0.4,`) {
		t.Errorf("json %s", b)
	}
}

func TestUsage_RemoteRateOnNonLeaderFinal(t *testing.T) {
	w := 15 * time.Second
	mk := func(at time.Duration) runner.SandboxUsage {
		r := rd(rate("ns/p/c", 2, w, t0.Add(at), 1))
		r.Origin = "runner:r1"
		return r
	}
	leader := apply(types.RunUsageState{}, mk(20*time.Second))
	// The state travels through its stored form; a different replica applies the final reading from it alone.
	b, err := json.Marshal(leader.Counters)
	if err != nil {
		t.Fatal(err)
	}
	var stored map[string]types.RunUsageCounter
	if err := json.Unmarshal(b, &stored); err != nil {
		t.Fatal(err)
	}
	other := leader
	other.Counters = stored
	want := apply(leader, mk(40*time.Second))
	got := apply(other, mk(40*time.Second))
	near(t, "same CPU", got.CPUSeconds, want.CPUSeconds)
	near(t, "value", got.CPUSeconds, 2*15+2*20)
	if got.Source != types.RunUsageSourceRunner {
		t.Errorf("source %q", got.Source)
	}
}

func TestUsage_BothOrNeitherRefused(t *testing.T) {
	both := runner.UsagePart{Instance: "a", CPUSecondsTotal: f(1), CPUCores: f(1), At: t0.Add(time.Minute)}
	neither := runner.UsagePart{Instance: "b", At: t0.Add(time.Minute)}
	for _, bad := range []runner.UsagePart{both, neither, ctr("c", -1, t0.Add(time.Minute), 1), ctr("d", math.NaN(), t0.Add(time.Minute), 1)} {
		st := apply(types.RunUsageState{}, rd(bad, ctr("ok", 2, t0.Add(time.Minute), 10)))
		near(t, "only the good part counts", st.CPUSeconds, 2)
		if st.Peak != 0 {
			t.Errorf("a refused part still let the peak rise: %d", st.Peak)
		}
	}
}

func TestUsage_SourceDerivedNotReported(t *testing.T) {
	cases := []struct {
		origin   string
		reserved bool
		part     runner.UsagePart
		want     string
	}{
		{"docker", false, ctr("a", 1, t0.Add(time.Minute), 1), types.RunUsageSourceCgroup},
		{"k8s", false, rate("n/p/c", 1, time.Second, t0.Add(time.Minute), 1), types.RunUsageSourceMetricsAPI},
		{"runner:r1", false, ctr("a", 1, t0.Add(time.Minute), 1), types.RunUsageSourceRunner},
		{"docker", true, ctr("a", 1, t0.Add(time.Minute), 1), types.RunUsageSourceReserved},
		{"runner:r1", true, ctr("a", 1, t0.Add(time.Minute), 1), types.RunUsageSourceReserved},
	}
	for _, c := range cases {
		r := rd(c.part)
		r.Origin, r.Reserved = c.origin, c.reserved
		if got := apply(types.RunUsageState{}, r).Source; got != c.want {
			t.Errorf("origin %q reserved %v: source %q, want %q", c.origin, c.reserved, got, c.want)
		}
	}
}

func TestUsage_ReservedMixedRefused(t *testing.T) {
	res := rd(ctr("vm", 10, t0.Add(time.Minute), 4096))
	res.Reserved = true
	st := apply(types.RunUsageState{}, res)
	got := apply(st, rd(ctr("a", 99, t0.Add(2*time.Minute), 1)))
	if got.CPUSeconds != 10 || got.Source != types.RunUsageSourceReserved {
		t.Errorf("a measured reading changed a reserved run: %+v", got)
	}
	st = apply(types.RunUsageState{}, rd(ctr("a", 5, t0.Add(time.Minute), 1)))
	if got := apply(st, res); got.CPUSeconds != 5 {
		t.Errorf("a reserved reading changed a measured run: %+v", got)
	}
}

func TestUsage_ReservedShape(t *testing.T) {
	bad := []runner.SandboxUsage{
		{Complete: true, Reserved: true},
		rd(ctr("a", 1, t0.Add(time.Minute), 1), ctr("b", 1, t0.Add(time.Minute), 1)),
		rd(rate("a", 1, time.Second, t0.Add(time.Minute), 1)),
		rd(ctr("a", 1, t0.Add(time.Minute), 1)),
	}
	bad[1].Reserved, bad[2].Reserved, bad[3].Reserved = true, true, true
	bad[3].Complete = false
	for i, r := range bad {
		if got := apply(types.RunUsageState{}, r); got.Source != "" || got.CPUSeconds != 0 {
			t.Errorf("case %d: malformed reserved reading applied: %+v", i, got)
		}
	}
}

// Readings that are each finite but whose product or sum is not representable change nothing: the stored state, its
// counters included, stays as it was, and an ordinary reading after them is applied.
func TestApply_UnrepresentableCombinationChangesNothing(t *testing.T) {
	st := apply(types.RunUsageState{}, rd(ctr("a", 10, t0.Add(time.Minute), 100)))
	if st.CPUSeconds != 10 {
		t.Fatalf("setup cpu = %g, want 10", st.CPUSeconds)
	}
	for name, r := range map[string]runner.SandboxUsage{
		"one part over the range": rd(ctr("a", 1e300, t0.Add(2*time.Minute), 100)),
		"rate over the range":     rd(rate("a", 1e300, time.Hour, t0.Add(2*time.Minute), 100)),
		"infinite total":          rd(ctr("a", math.Inf(1), t0.Add(2*time.Minute), 100)),
	} {
		if got := apply(st, r); got.CPUSeconds != 10 || len(got.Counters) != 1 || !got.SampledAt.Equal(st.SampledAt) {
			t.Errorf("%s: state = %+v, want it unchanged", name, got)
		}
	}
	// A run already near the run's range: a part's delta takes it past, so the whole reading is refused
	// and its counters are not advanced.
	total := 0.0
	near := types.RunUsageState{CPUSeconds: MaxRunCPUSeconds - 1, Source: types.RunUsageSourceCgroup, SampledAt: t0.Add(time.Minute),
		Counters: map[string]types.RunUsageCounter{"a": {Total: &total, At: t0.Add(time.Minute)}}}
	got := apply(near, rd(ctr("a", MaxPartCPUSeconds, t0.Add(2*time.Minute), 100)))
	if got.CPUSeconds != near.CPUSeconds || *got.Counters["a"].Total != total || !got.SampledAt.Equal(near.SampledAt) {
		t.Errorf("past the run range: state = %+v, want it unchanged", got)
	}
	if got := apply(st, rd(ctr("a", 25, t0.Add(2*time.Minute), 100))); got.CPUSeconds != 25 {
		t.Errorf("ordinary reading after: cpu = %g, want 25", got.CPUSeconds)
	}
}

// A peak is the sum of one complete moment: a repeated instance, or a part that is not newer than its stored one,
// leaves the reading incomplete and the peak where it was, while the fresh parts' CPU still counts.
func TestApply_PeakNeedsOneFreshCompleteMoment(t *testing.T) {
	st := apply(types.RunUsageState{}, rd(ctr("a", 10, t0.Add(time.Minute), 100), ctr("b", 10, t0.Add(time.Minute), 100)))
	if st.Peak != 200 {
		t.Fatalf("setup peak = %d, want 200", st.Peak)
	}
	later := t0.Add(2 * time.Minute)
	dup := apply(st, rd(ctr("a", 20, later, 5000), ctr("a", 20, later, 5000), ctr("b", 20, later, 100)))
	if dup.Peak != 200 {
		t.Errorf("duplicate part: peak = %d, want 200", dup.Peak)
	}
	// a is fresh, b is the old reading again.
	mixed := apply(st, rd(ctr("a", 20, later, 5000), ctr("b", 10, t0.Add(time.Minute), 9000)))
	if mixed.Peak != 200 || mixed.CPUSeconds != 30 {
		t.Errorf("stale and fresh parts: peak %d cpu %g, want peak 200 and cpu 30", mixed.Peak, mixed.CPUSeconds)
	}
	if ok := apply(st, rd(ctr("a", 20, later, 5000), ctr("b", 20, later, 100))); ok.Peak != 5100 {
		t.Errorf("both fresh: peak = %d, want 5100", ok.Peak)
	}
}

// A teardown is a read of the run only when it added accepted data or repeated a stored time exactly: a rate part from
// before the run began, an older timestamp, a reading the run's range rolled back, and nothing at all are not.
func TestApplyRead_OnlyARealReadIsEligibleForFinal(t *testing.T) {
	st := apply(types.RunUsageState{}, rd(ctr("a", 10, t0.Add(time.Minute), 100)))
	total := 0.0
	near := types.RunUsageState{CPUSeconds: MaxRunCPUSeconds - 1, Source: types.RunUsageSourceCgroup, SampledAt: t0.Add(time.Minute),
		Counters: map[string]types.RunUsageCounter{"a": {Total: &total, At: t0.Add(time.Minute)}}}
	rateState := apply(types.RunUsageState{}, rd(rate("r", 1, 30*time.Second, t0.Add(time.Minute), 100)))
	for name, c := range map[string]struct {
		st   types.RunUsageState
		r    runner.SandboxUsage
		want bool
	}{
		"no parts":                  {st, rd(), false},
		"a refused part":            {st, rd(ctr("a b", 1, t0.Add(2*time.Minute), 1)), false},
		"an older timestamp":        {st, rd(ctr("a", 5, t0.Add(30*time.Second), 100)), false},
		"a rate part before start":  {rateState, rd(rate("n", 1, time.Second, t0.Add(-time.Minute), 100)), false},
		"rolled back by run range":  {near, rd(ctr("a", MaxPartCPUSeconds, t0.Add(2*time.Minute), 100)), false},
		"the stored time again":     {st, rd(ctr("a", 10, t0.Add(time.Minute), 100)), true},
		"a newer part":              {st, rd(ctr("a", 12, t0.Add(2*time.Minute), 100)), true},
		"a new instance, new time":  {st, rd(ctr("b", 1, t0.Add(2*time.Minute), 100)), true},
		"older plus a newer other":  {st, rd(ctr("a", 5, t0.Add(30*time.Second), 1), ctr("b", 1, t0.Add(2*time.Minute), 1)), true},
		"a mismatched reserved one": {st, runner.SandboxUsage{Reserved: true, Complete: true, Parts: []runner.UsagePart{ctr("vm", 1, t0.Add(2*time.Minute), 1)}}, false},
	} {
		if _, got := ApplyRead(c.st, c.r, t0, t0.Add(24*time.Hour), interval); got != c.want {
			t.Errorf("%s: read = %v, want %v", name, got, c.want)
		}
	}
}

// A reading that left instances out is incomplete and counts them as overflow, so the run's usage reads partial.
func TestApply_OmittedInstancesAreOverflow(t *testing.T) {
	r := rd(ctr("a", 10, t0.Add(time.Minute), 100))
	r.Omitted = 3
	got := apply(types.RunUsageState{}, r)
	if got.Overflow != 3 || got.Peak != 0 || got.CPUSeconds != 10 {
		t.Errorf("state = %+v, want overflow 3, cpu 10 and no peak from an incomplete reading", got)
	}
}
