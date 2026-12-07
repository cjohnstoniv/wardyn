// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package remote

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	answer  func(refs []string) runnerwire.SandboxUsageReply // when set, the reply is built from the refs asked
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
	reply := t.reply
	if t.answer != nil {
		reply = t.answer(args.(runnerwire.SandboxUsageArgs).Refs)
	}
	b, _ := json.Marshal(reply)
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
		if !errors.Is(err, runner.ErrActivityUnavailable) || len(got) != 0 {
			t.Fatalf("got %v err %v, want no reading and ErrActivityUnavailable: an older runner cannot report", got, err)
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
	if got, err := s.SampleUsage(context.Background(), []string{"runner:r1/a"}); !errors.Is(err, runner.ErrActivityUnavailable) || got != nil || len(tr.asked) != 1 {
		t.Errorf("offline: %v %v asked %d, want nothing sent and ErrActivityUnavailable: an offline runner cannot report", got, err, len(tr.asked))
	}
	// Refs none of which is this runner's were never asked of it: that is not an empty answer.
	if got, err := s.SampleUsage(context.Background(), []string{"runner:r2/b", "plain"}); !errors.Is(err, runner.ErrActivityUnavailable) || got != nil || len(tr.asked) != 1 {
		t.Errorf("no ref of this runner: %v %v asked %d, want no reading, nothing sent and ErrActivityUnavailable", got, err, len(tr.asked))
	}
	if got, err := s.SampleUsage(context.Background(), nil); err != nil || got != nil {
		t.Errorf("no refs: %v %v, want no reading and no error", got, err)
	}
}

// TestRemoteUsage_RefsGoInBoundedCalls: more refs than one call may carry are asked in calls of at most
// UsageRefsPerCall, and every ref's reading comes back, an oversized one marked incomplete with its omitted count.
func TestRemoteUsage_RefsGoInBoundedCalls(t *testing.T) {
	now := time.Now()
	var refs []string
	for i := 0; i < 2*runnerwire.UsageRefsPerCall+5; i++ {
		refs = append(refs, fmt.Sprintf("runner:r1/%d", i))
	}
	big := make([]runner.UsagePart, 70)
	for i := range big {
		big[i] = counter(fmt.Sprintf("i%d", i), 1, now)
	}
	tr := &usageTransport{answer: func(asked []string) runnerwire.SandboxUsageReply {
		in := map[string]runner.SandboxUsage{}
		for _, r := range asked {
			in[r] = runner.SandboxUsage{Complete: true, Parts: []runner.UsagePart{counter("c", 1, now)}}
		}
		if _, ok := in["runner:r1/0"]; ok {
			in["runner:r1/0"] = runner.SandboxUsage{Complete: true, Parts: big}
		}
		return runnerwire.UsageToWire(in)
	}}
	got, err := New("r1", tr, Options{}).SampleUsage(context.Background(), refs)
	if err != nil || len(got) != len(refs) {
		t.Fatalf("got %d readings, err %v; want %d", len(got), err, len(refs))
	}
	if len(tr.asked) != 3 {
		t.Errorf("%d calls, want 3", len(tr.asked))
	}
	for _, a := range tr.asked {
		if len(a.Refs) > runnerwire.UsageRefsPerCall {
			t.Errorf("a call asked for %d refs, want at most %d", len(a.Refs), runnerwire.UsageRefsPerCall)
		}
	}
	if u := got["runner:r1/0"]; u.Complete || u.Omitted != 6 || len(u.Parts) != 64 {
		t.Errorf("oversized ref = complete %v, omitted %d, %d parts; want incomplete, 6, 64", u.Complete, u.Omitted, len(u.Parts))
	}
	if u := got["runner:r1/40"]; !u.Complete || len(u.Parts) != 1 {
		t.Errorf("an ordinary ref in a later call = %+v", u)
	}
}
