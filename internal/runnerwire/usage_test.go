// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package runnerwire

import (
	"encoding/json"
	"fmt"
	"strings"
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
	bigCPU := counterPart("c")
	bigCPU.CPUSecondsTotal = fp(1.7e308)
	bigCores := runner.UsagePart{Instance: "r", CPUCores: fp(1e300), Window: time.Second, At: usageNow}
	cases := map[string]runner.SandboxUsage{
		"reserved zero parts":  {Complete: true, Reserved: true},
		"reserved two parts":   {Complete: true, Reserved: true, Parts: []runner.UsagePart{counterPart("a"), counterPart("b")}},
		"reserved rate part":   {Complete: true, Reserved: true, Parts: []runner.UsagePart{rate}},
		"reserved incomplete":  {Reserved: true, Parts: []runner.UsagePart{counterPart("a")}},
		"negative":             {Complete: true, Parts: []runner.UsagePart{neg}},
		"cpu total too large":  {Complete: true, Parts: []runner.UsagePart{bigCPU}},
		"cpu cores too large":  {Complete: true, Parts: []runner.UsagePart{bigCores}},
		"both CPU fields":      {Complete: true, Parts: []runner.UsagePart{both}},
		"neither CPU field":    {Complete: true, Parts: []runner.UsagePart{neither}},
		"time ahead":           {Complete: true, Parts: []runner.UsagePart{future}},
		"working set over 1 P": {Complete: true, Parts: []runner.UsagePart{huge}},
		"a repeated instance":  {Complete: true, Parts: []runner.UsagePart{counterPart("a"), counterPart("a")}},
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

// TestSandboxUsage_OversizedRefIsCutBeforeEncoding: a ref with more instances than the cap leaves the runner cut to
// the cap with the rest counted as omitted, and reads back incomplete with that count; the other refs of the reply
// are read as usual. An untrusted reply that still carries too many parts is cut the same way.
func TestSandboxUsage_OversizedRefIsCutBeforeEncoding(t *testing.T) {
	many := make([]runner.UsagePart, usageMaxParts+1)
	for i := range many {
		many[i] = counterPart(fmt.Sprintf("i%d", i))
	}
	reply := UsageToWire(map[string]runner.SandboxUsage{
		"runner:r1/big":    {Complete: true, Parts: many},
		"runner:r1/normal": {Complete: true, Parts: []runner.UsagePart{counterPart("fine")}},
	})
	if w := reply.Usage["runner:r1/big"]; len(w.Parts) != usageMaxParts || w.Omitted != 1 || w.Complete {
		t.Fatalf("on the wire: %d parts, omitted %d, complete %v; want %d, 1, false", len(w.Parts), w.Omitted, w.Complete, usageMaxParts)
	}
	got, err := reply.Check([]string{"runner:r1/big", "runner:r1/normal"}, usageNow)
	if err != nil {
		t.Fatalf("a reply with one oversized ref was refused: %v", err)
	}
	if big := got["runner:r1/big"]; len(big.Parts) != usageMaxParts || big.Complete || big.Omitted != 1 {
		t.Errorf("oversized ref: %d parts, complete %v, omitted %d; want %d parts, incomplete, 1", len(big.Parts), big.Complete, big.Omitted, usageMaxParts)
	}
	if n := got["runner:r1/normal"]; len(n.Parts) != 1 || !n.Complete || n.Omitted != 0 {
		t.Errorf("the ordinary ref changed: %+v", n)
	}
	// A reply that skipped UsageToWire, with a repeated instance.
	two := UsageToWire(map[string]runner.SandboxUsage{"x": {Complete: true, Parts: many[:2]}}).Usage["x"]
	two.Parts = append(two.Parts, two.Parts[0])
	if _, err := (SandboxUsageReply{Usage: map[string]UsageRefWire{"runner:r1/big": two}}).Check([]string{"runner:r1/big"}, usageNow); err == nil {
		t.Error("a reply that repeats an instance was accepted")
	}
	// Malformed reserved data is still refused whole.
	badVM := UsageToWire(map[string]runner.SandboxUsage{"runner:r1/vm": {Complete: true, Reserved: true, Parts: many[:2]}})
	if _, err := badVM.Check([]string{"runner:r1/vm"}, usageNow); err == nil {
		t.Error("a reserved reading with two parts was accepted")
	}
	for _, o := range []int{-1, usageMaxOmitted + 1} {
		bad := SandboxUsageReply{Usage: map[string]UsageRefWire{"runner:r1/a": {Omitted: o}}}
		if _, err := bad.Check([]string{"runner:r1/a"}, usageNow); err == nil {
			t.Errorf("an omitted count of %d was accepted", o)
		}
	}
}

// TestSandboxUsage_ReplyFitsAControlFrame: 256 refs of 64 parts with the longest keys, the most an older org may ask
// for, encode under the control frame, with the refs past the budget sent empty and counted as omitted.
func TestSandboxUsage_ReplyFitsAControlFrame(t *testing.T) {
	long := strings.Repeat("k", 120)
	in := map[string]runner.SandboxUsage{}
	asked := make([]string, 0, UsageMaxRefs)
	for r := 0; r < UsageMaxRefs; r++ {
		parts := make([]runner.UsagePart, usageMaxParts)
		for i := range parts {
			parts[i] = counterPart(fmt.Sprintf("%s%d", long[:100], i))
		}
		ref := fmt.Sprintf("runner:r1/%0100d", r)
		in[ref] = runner.SandboxUsage{Complete: true, Parts: parts}
		asked = append(asked, ref)
	}
	// A reserved macOS VM ref that sorts after the budget is spent: it must still be one valid reserved part.
	const reserved = "runner:r1/zzz-vm"
	in[reserved] = runner.SandboxUsage{Complete: true, Reserved: true, Parts: []runner.UsagePart{counterPart("vm")}}
	asked = append(asked, reserved)
	reply := UsageToWire(in)
	b, err := json.Marshal(reply)
	if err != nil {
		t.Fatal(err)
	}
	if len(b) >= 1<<20 {
		t.Fatalf("reply is %d bytes, want under the 1 MiB control frame", len(b))
	}
	got, err := reply.Check(asked, usageNow)
	if err != nil {
		t.Fatal(err)
	}
	if vm := got[reserved]; !vm.Reserved || !vm.Complete || len(vm.Parts) != 1 {
		t.Errorf("the reserved ref after the budget = %+v, want one complete reserved part", vm)
	}
	delete(got, reserved)
	omitted, whole := 0, 0
	for _, u := range got {
		if u.Omitted > 0 {
			omitted++
			if u.Complete {
				t.Error("a ref with omitted instances is complete")
			}
		} else if len(u.Parts) == usageMaxParts {
			whole++
		}
	}
	if whole == 0 || omitted == 0 || whole+omitted != UsageMaxRefs {
		t.Errorf("%d whole refs and %d with omitted instances, want both and %d together", whole, omitted, UsageMaxRefs)
	}
}
