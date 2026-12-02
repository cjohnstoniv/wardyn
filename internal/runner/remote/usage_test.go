// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package remote

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
)

// usageTransport answers sandbox_usage with reply (marshalled and decoded as on the wire), or err.
type usageTransport struct {
	err     error
	reply   runnerwire.SandboxUsageReply
	offline bool
	asked   []runnerwire.SandboxUsageArgs
}

func (t *usageTransport) Online() bool     { return !t.offline }
func (*usageTransport) SetHandler(Handler) {}
func (*usageTransport) TakeStream(uint32) (*runnerwire.Stream, error) {
	return nil, runnerwire.ErrNoStream
}
func (t *usageTransport) Call(_ context.Context, _ string, args, result any, _ ...runnerwire.CallOption) error {
	t.asked = append(t.asked, args.(runnerwire.SandboxUsageArgs))
	if t.err != nil {
		return t.err
	}
	b, _ := json.Marshal(t.reply)
	return json.Unmarshal(b, result)
}

func counter(id string, v float64, at time.Time) runner.UsagePart {
	return runner.UsagePart{Instance: id, CPUSecondsTotal: &v, At: at, WorkingSetBytes: 1}
}

func TestRemoteUsage_OldRunnerNoReading(t *testing.T) {
	tr := &usageTransport{err: &runnerwire.Error{Code: runnerwire.CodeRefused, Message: "unknown runner method"}}
	s := New("r1", tr, Options{})
	for i := 0; i < 2; i++ {
		got, err := s.SampleUsage(context.Background(), []string{"runner:r1/a"})
		if err != nil || len(got) != 0 {
			t.Fatalf("got %v err %v, want no reading and no error", got, err)
		}
	}
	tr.err = &runnerwire.Error{Code: runnerwire.CodeInternal, Message: "boom"}
	if _, err := s.SampleUsage(context.Background(), []string{"runner:r1/a"}); err == nil {
		t.Error("an internal error was swallowed")
	}
}

func TestRemoteUsage_RejectsBadValues(t *testing.T) {
	now := time.Now()
	neg := counter("c", -1, now)
	both := counter("c", 1, now)
	one := 1.0
	both.CPUCores = &one
	for name, p := range map[string]runner.UsagePart{
		"negative":   neg,
		"both":       both,
		"neither":    {Instance: "c", At: now},
		"future":     counter("c", 1, now.Add(time.Hour)),
		"big memory": {Instance: "c", CPUSecondsTotal: &one, At: now, WorkingSetBytes: 1<<50 + 1},
		"bad key":    counter("a b", 1, now),
	} {
		tr := &usageTransport{reply: runnerwire.UsageToWire(map[string]runner.SandboxUsage{"runner:r1/a": {Complete: true, Parts: []runner.UsagePart{p}}})}
		got, err := New("r1", tr, Options{}).SampleUsage(context.Background(), []string{"runner:r1/a"})
		if err == nil || len(got) != 0 {
			t.Errorf("%s: accepted (%v, %v)", name, got, err)
		}
	}
	tr := &usageTransport{reply: runnerwire.UsageToWire(map[string]runner.SandboxUsage{"runner:r1/other": {Complete: true}})}
	if got, err := New("r1", tr, Options{}).SampleUsage(context.Background(), []string{"runner:r1/a"}); err == nil || len(got) != 0 {
		t.Errorf("an unasked key was accepted: %v %v", got, err)
	}
}

// TestRemoteUsage_InnerRefMapping: only this runner's own refs are sent, offline sends nothing, and the reply keeps the
// refs as asked.
func TestRemoteUsage_InnerRefMapping(t *testing.T) {
	now := time.Now()
	tr := &usageTransport{reply: runnerwire.UsageToWire(map[string]runner.SandboxUsage{
		"runner:r1/a": {Complete: true, Parts: []runner.UsagePart{counter("c", 3, now)}}})}
	s := New("r1", tr, Options{})
	got, err := s.SampleUsage(context.Background(), []string{"runner:r1/a", "runner:r2/b", "plain"})
	if err != nil || len(got) != 1 || *got["runner:r1/a"].Parts[0].CPUSecondsTotal != 3 {
		t.Fatalf("got %v err %v", got, err)
	}
	if len(tr.asked) != 1 || len(tr.asked[0].Refs) != 1 || tr.asked[0].Refs[0] != "runner:r1/a" {
		t.Errorf("asked %v, want only the runner's own ref", tr.asked)
	}
	tr.offline = true
	if got, err := s.SampleUsage(context.Background(), []string{"runner:r1/a"}); err != nil || got != nil || len(tr.asked) != 1 {
		t.Errorf("offline: %v %v asked %d", got, err, len(tr.asked))
	}
}
