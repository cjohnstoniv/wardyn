// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/recording"
	"github.com/cjohnstoniv/wardyn/internal/secretmask"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// A writer whose guard turns false forwards nothing from then on, not even
// bytes it would have masked: it never emits what it cannot vouch for.
func TestLiveMaskWriter_GuardDropsChunksOnceTheRunIsUncovered(t *testing.T) {
	reg := secretmask.NewRegistry()
	runID := uuid.New()
	reg.Add(runID, []byte("registered-secret"))
	var dst bytes.Buffer
	covered := true
	w := &liveMaskWriter{reg: reg, runID: runID, dst: &dst, guard: func() bool { return covered }}

	if _, err := w.Write([]byte("a registered-secret b ")); err != nil {
		t.Fatal(err)
	}
	if got := dst.String(); !strings.Contains(got, "<secret-hidden>") || strings.Contains(got, "registered-secret") {
		t.Fatalf("a covered writer forwarded %q, want the value masked", got)
	}

	covered = false
	before := dst.Len()
	n, err := w.Write([]byte("an unmasked value the registry may not hold\n"))
	if err != nil || n == 0 {
		t.Fatalf("a dropped chunk must read as accepted so the runner keeps draining: n=%d err=%v", n, err)
	}
	if dst.Len() != before {
		t.Errorf("an uncovered writer forwarded %q", dst.String()[before:])
	}
}

// The upload reader ends with errMaskUncovered the moment its guard turns
// false, and never reads another chunk from the source. The first chunk is
// longer than the ends the reader keeps back for a log cut marker and for its own.
func TestRecordingMaskReader_GuardEndsTheUpload(t *testing.T) {
	covered := true
	src := io.MultiReader(strings.NewReader("first chunk\n"+strings.Repeat("x", recording.LogCutMarkerMax+len(maskCutMarker(recording.MaxCastBytes)))), strings.NewReader("second chunk\n"))
	r := buildGuardedMaskingBody(src, secretmask.NewRegistry(), uuid.New(), func() bool { return covered })

	buf := make([]byte, 64)
	n, err := r.Read(buf)
	if err != nil || !strings.Contains(string(buf[:n]), "first chunk") {
		t.Fatalf("covered read = %q, %v", buf[:n], err)
	}
	covered = false
	if n, err = r.Read(buf); !errors.Is(err, errMaskUncovered) || n != 0 {
		t.Fatalf("uncovered read = %d, %v; want 0 and errMaskUncovered", n, err)
	}
}

// With no manifests configured nothing is gated: a nil Config.MaskManifests is
// the existing test and local behaviour.
func TestMaskCovered_NoManifestsGatesNothing(t *testing.T) {
	srv := New(Config{AdminToken: adminToken})
	if !srv.maskCovered(t.Context(), uuid.New()) {
		t.Error("a server keeping no manifests refused a run")
	}
	if srv.maskGuard(uuid.New()) != nil {
		t.Error("a server keeping no manifests built a guard")
	}
	if srv.openExecOutput(types.AgentRun{ID: uuid.New()}, false) == nil {
		t.Error("a server keeping no manifests refused the exec relay")
	}
}

// The freshness check keeps its own bound inside the caller's context: it never runs on what the coverage read left of
// maskCheckTimeout, which a slow coverage read would spend.
func TestCoveredAndFresh_FreshRunsUnderTheCallersContext(t *testing.T) {
	caller, cancel := context.WithTimeout(context.Background(), time.Hour)
	defer cancel()
	want, _ := caller.Deadline()
	var coveredBy, freshBy time.Time
	ok := coveredAndFresh(caller, func(c context.Context) bool {
		coveredBy, _ = c.Deadline()
		return true
	}, func(c context.Context, _ time.Time) bool {
		freshBy, _ = c.Deadline()
		return true
	})
	if !ok {
		t.Fatal("coveredAndFresh = false, want true when both checks pass")
	}
	if !freshBy.Equal(want) {
		t.Errorf("fresh ran under deadline %v, want the caller's %v", freshBy, want)
	}
	if coveredBy.IsZero() || time.Until(coveredBy) > maskCheckTimeout {
		t.Errorf("covered ran under deadline %v, want maskCheckTimeout from now", coveredBy)
	}
}
