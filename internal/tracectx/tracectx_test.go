// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package tracectx

import (
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
)

const (
	tpTrace  = "0af7651916cd43dd8448eb211c80319c"
	tpParent = "b7ad6b7169203331"
)

func TestValidIDs(t *testing.T) {
	zero32, zero16 := strings.Repeat("0", 32), strings.Repeat("0", 16)
	for _, c := range []struct {
		name string
		got  bool
		want bool
	}{
		{"trace id", ValidTraceID(tpTrace), true},
		{"trace id upper", ValidTraceID(strings.ToUpper(tpTrace)), false},
		{"trace id short", ValidTraceID(tpTrace[:31]), false},
		{"trace id long", ValidTraceID(tpTrace + "0"), false},
		{"trace id non-hex", ValidTraceID(tpTrace[:31] + "g"), false},
		{"trace id zero", ValidTraceID(zero32), false},
		{"trace id empty", ValidTraceID(""), false},
		{"span id", ValidSpanID(tpParent), true},
		{"span id upper", ValidSpanID(strings.ToUpper(tpParent)), false},
		{"span id short", ValidSpanID(tpParent[:15]), false},
		{"span id long", ValidSpanID(tpParent + "0"), false},
		{"span id non-hex", ValidSpanID(tpParent[:15] + "z"), false},
		{"span id zero", ValidSpanID(zero16), false},
		{"span id given a trace id", ValidSpanID(tpTrace), false},
	} {
		if c.got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, c.got, c.want)
		}
	}
}

func TestNewIDsAreValidAndDistinct(t *testing.T) {
	traces, spans := map[string]bool{}, map[string]bool{}
	for i := 0; i < 1000; i++ {
		tr, sp := NewTraceID(), NewSpanID()
		if !ValidTraceID(tr) || !ValidSpanID(sp) {
			t.Fatalf("invalid ids %q %q", tr, sp)
		}
		if traces[tr] || spans[sp] {
			t.Fatalf("repeated id %q %q", tr, sp)
		}
		traces[tr], spans[sp] = true, true
	}
}

func TestRunSpanIDStable(t *testing.T) {
	run := uuid.MustParse("11111111-2222-4333-8444-555555555555")
	got := RunSpanID(tpTrace, run)
	if !ValidSpanID(got) {
		t.Fatalf("run span id %q is not valid", got)
	}
	if got != RunSpanID(tpTrace, run) {
		t.Fatal("the same inputs gave two ids")
	}
	if got == RunSpanID(tpTrace, uuid.MustParse("11111111-2222-4333-8444-555555555556")) {
		t.Fatal("another run id gave the same span id")
	}
	if got == RunSpanID("1af7651916cd43dd8448eb211c80319c", run) {
		t.Fatal("another trace id gave the same span id")
	}
	if RunSpanID("ABC", run) != "" || RunSpanID(strings.Repeat("0", 32), run) != "" {
		t.Fatal("an invalid trace id gave a span id")
	}
	// SHA-256 of "wardyn.run_span", 0x00, the 16 trace id bytes and the 16 run id bytes, first 8 bytes.
	if want := "9547cfa96af39bd4"; got != want {
		t.Fatalf("run span id = %s, want the pinned vector %s", got, want)
	}
}

func TestTraceparent(t *testing.T) {
	tp := Traceparent(tpTrace, tpParent)
	if tp != "00-"+tpTrace+"-"+tpParent+"-01" {
		t.Fatalf("traceparent = %q", tp)
	}
	in := FromHeader(http.Header{"Traceparent": {tp}})
	if !in.Present || !in.Valid || in.TraceID != tpTrace {
		t.Fatalf("read back %+v", in)
	}
}

// The correlation ids of the sink's own traceparent tests, copied as data: Strict must give them the verdicts
// the sink's rule gives them.
func TestStrictMatchesSinkRule(t *testing.T) {
	zeros := strings.Repeat("0", 32)
	valid := "00-" + tpTrace + "-" + tpParent + "-01"
	if tr, p, ok := Strict(valid); !ok || tr != tpTrace || p != tpParent {
		t.Fatalf("Strict(valid) = %q %q %v", tr, p, ok)
	}
	for name, corr := range map[string]string{
		"uppercase hex":      "00-0AF7651916CD43DD8448EB211C80319C-b7ad6b7169203331-01",
		"version ff":         "ff-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01",
		"version 01":         "01-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01",
		"zero trace id":      "00-" + zeros + "-b7ad6b7169203331-01",
		"zero parent id":     "00-0af7651916cd43dd8448eb211c80319c-0000000000000000-01",
		"no flags":           "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331",
		"flags one digit":    "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-1",
		"flags not hex":      "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-zz",
		"short trace id":     "00-0af7651916cd43dd8448eb211c8031-b7ad6b7169203331-01",
		"extra field":        "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01-x",
		"trailing separator": valid + "-",
		"non-hex char":       "00-0af7651916cd43dd8448eb211c80319g-b7ad6b7169203331-01",
		"plain build id":     "build-42",
	} {
		if tr, p, ok := Strict(corr); ok || tr != "" || p != "" {
			t.Errorf("%s: Strict(%q) = %q %q %v, want a refusal", name, corr, tr, p, ok)
		}
	}
}

func TestFromHeaderTable(t *testing.T) {
	valid := "00-" + tpTrace + "-" + tpParent + "-01"
	hdr := func(vals ...string) http.Header {
		h := http.Header{}
		for _, v := range vals {
			h.Add("traceparent", v)
		}
		return h
	}
	withState := hdr(valid)
	withState.Set("Tracestate", "vendor=opaque")
	for _, c := range []struct {
		name    string
		h       http.Header
		present bool
		valid   bool
	}{
		{"absent", http.Header{}, false, false},
		{"one valid", hdr(valid), true, true},
		{"upper-case hex", hdr("00-" + strings.ToUpper(tpTrace) + "-" + tpParent + "-01"), true, false},
		{"all-zero trace id", hdr("00-" + strings.Repeat("0", 32) + "-" + tpParent + "-01"), true, false},
		{"all-zero span id", hdr("00-" + tpTrace + "-" + strings.Repeat("0", 16) + "-01"), true, false},
		{"version ff", hdr("ff-" + tpTrace + "-" + tpParent + "-01"), true, false},
		{"version 01 with an extra field", hdr("01-" + tpTrace + "-" + tpParent + "-01-extra"), true, true},
		{"two headers", hdr(valid, valid), true, false},
		{"a comma-joined pair", hdr(valid + "," + valid), true, false},
		{"valid beside a tracestate", withState, true, true},
		{"garbage", hdr("not-a-traceparent"), true, false},
	} {
		in := FromHeader(c.h)
		if in.Present != c.present || in.Valid != c.valid {
			t.Errorf("%s: got %+v, want present=%v valid=%v", c.name, in, c.present, c.valid)
		}
		if in.Valid && in.TraceID != tpTrace {
			t.Errorf("%s: trace id = %q", c.name, in.TraceID)
		}
		if !in.Valid && in.TraceID != "" {
			t.Errorf("%s: an invalid header set the trace id %q", c.name, in.TraceID)
		}
	}
}
