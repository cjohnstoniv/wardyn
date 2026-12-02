// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package runnerwire

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/runner"
)

var usageNow = time.Unix(1_700_000_000, 0).UTC()

func fp(v float64) *float64 { return &v }

func counterPart(id string) runner.UsagePart {
	return runner.UsagePart{Instance: id, CPUSecondsTotal: fp(12.5), At: usageNow, WorkingSetBytes: 1 << 20}
}

// TestSandboxUsage_PayloadRoundTrip: a reading survives the wire, a rate part keeps its window, and reserved is carried
// per ref.
func TestSandboxUsage_PayloadRoundTrip(t *testing.T) {
	in := map[string]runner.SandboxUsage{
		"runner:r1/a": {Complete: true, Parts: []runner.UsagePart{counterPart("c1")}},
		"runner:r1/b": {Complete: true, Parts: []runner.UsagePart{{Instance: "ns/p/c", CPUCores: fp(0.5), Window: 15 * time.Second, At: usageNow, WorkingSetBytes: 9}}},
		"runner:r1/c": {Complete: true, Reserved: true, Parts: []runner.UsagePart{counterPart("vm")}},
	}
	b, err := json.Marshal(UsageToWire(in))
	if err != nil {
		t.Fatal(err)
	}
	var back SandboxUsageReply
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	got, err := back.Check([]string{"runner:r1/a", "runner:r1/b", "runner:r1/c"}, usageNow)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got["runner:r1/b"].Parts[0].Window != 15*time.Second || *got["runner:r1/b"].Parts[0].CPUCores != 0.5 {
		t.Errorf("rate part lost: %+v", got["runner:r1/b"])
	}
	if !got["runner:r1/c"].Reserved || got["runner:r1/a"].Reserved {
		t.Errorf("reserved not carried per ref: %+v", got)
	}
	if !got["runner:r1/a"].Parts[0].At.Equal(usageNow) || *got["runner:r1/a"].Parts[0].CPUSecondsTotal != 12.5 {
		t.Errorf("counter part changed: %+v", got["runner:r1/a"])
	}
}

// TestSandboxUsage_RefCap: a request names 1 to 256 refs, and a reply names only refs that were asked.
func TestSandboxUsage_RefCap(t *testing.T) {
	refs := func(n int) []string {
		r := make([]string, n)
		for i := range r {
			r[i] = fmt.Sprintf("runner:r1/%d", i)
		}
		return r
	}
	for n, wantErr := range map[int]bool{0: true, 1: false, 256: false, 257: true} {
		if err := (SandboxUsageArgs{Refs: refs(n)}).Validate(); (err != nil) != wantErr {
			t.Errorf("%d refs: err = %v", n, err)
		}
	}
	if err := (SandboxUsageArgs{Refs: []string{""}}).Validate(); err == nil {
		t.Error("an empty ref was accepted")
	}
	reply := SandboxUsageReply{Usage: map[string]UsageRefWire{"runner:r1/other": {Complete: true}}}
	if _, err := reply.Check([]string{"runner:r1/a"}, usageNow); err == nil {
		t.Error("a reply naming an unasked ref was accepted")
	}
}

// TestSandboxUsage_ReservedShape: a reserved ref with zero parts, two parts, a rate part or complete false refuses the
// whole reply, and each other refusal of the spec does too.
func TestSandboxUsage_ReservedShape(t *testing.T) {
	rate := runner.UsagePart{Instance: "x", CPUCores: fp(1), Window: time.Second, At: usageNow}
	neg := counterPart("n")
	neg.CPUSecondsTotal = fp(-1)
	both := counterPart("b")
	both.CPUCores = fp(1)
	neither := runner.UsagePart{Instance: "z", At: usageNow}
	future := counterPart("f")
	future.At = usageNow.Add(10 * time.Minute)
	huge := counterPart("h")
	huge.WorkingSetBytes = 1<<50 + 1
	many := make([]runner.UsagePart, 65)
	for i := range many {
		many[i] = counterPart(fmt.Sprintf("i%d", i))
	}
	cases := map[string]runner.SandboxUsage{
		"reserved zero parts":  {Complete: true, Reserved: true},
		"reserved two parts":   {Complete: true, Reserved: true, Parts: []runner.UsagePart{counterPart("a"), counterPart("b")}},
		"reserved rate part":   {Complete: true, Reserved: true, Parts: []runner.UsagePart{rate}},
		"reserved incomplete":  {Reserved: true, Parts: []runner.UsagePart{counterPart("a")}},
		"negative":             {Complete: true, Parts: []runner.UsagePart{neg}},
		"both CPU fields":      {Complete: true, Parts: []runner.UsagePart{both}},
		"neither CPU field":    {Complete: true, Parts: []runner.UsagePart{neither}},
		"time ahead":           {Complete: true, Parts: []runner.UsagePart{future}},
		"working set over 1 P": {Complete: true, Parts: []runner.UsagePart{huge}},
		"65 parts":             {Complete: true, Parts: many},
		"bad instance key":     {Complete: true, Parts: []runner.UsagePart{counterPart("a b")}},
	}
	for name, u := range cases {
		reply := UsageToWire(map[string]runner.SandboxUsage{"runner:r1/a": u, "runner:r1/ok": {Complete: true, Parts: []runner.UsagePart{counterPart("fine")}}})
		if got, err := reply.Check([]string{"runner:r1/a", "runner:r1/ok"}, usageNow); err == nil || got != nil {
			t.Errorf("%s: reply accepted (%v)", name, err)
		}
	}
	ok := UsageToWire(map[string]runner.SandboxUsage{"runner:r1/a": {Complete: true, Reserved: true, Parts: []runner.UsagePart{counterPart("vm")}}})
	if _, err := ok.Check([]string{"runner:r1/a"}, usageNow); err != nil {
		t.Errorf("a well-formed reserved reading refused: %v", err)
	}
}
