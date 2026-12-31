// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/groundtruth"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

const guestTestEndpoint = "http://10.0.0.2:3128" + guestEndpointPath

func guestTestSink(t *testing.T, endpoint string) *eventSink {
	t.Helper()
	s := newEventSinkWithSource(endpoint, func() (string, error) { return "guest-token", nil }, 16, 8, 10*time.Millisecond, guestClient())
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		s.close(ctx)
	})
	return s
}

func guestExecLine(binary, args string) string {
	return `{"process_exec":{"process":{"binary":"` + binary + `","arguments":"` + args + `"}}}`
}

// guestExecLineAs is guestExecLine for a process Tetragon reports as uid.
func guestExecLineAs(binary, uid string) string {
	return `{"process_exec":{"process":{"uid":` + uid + `,"binary":"` + binary + `"}}}`
}

func TestGuestMode_EndpointShape(t *testing.T) {
	t.Setenv("WARDYN_GROUNDTRUTH_TOKEN_FILE", "/run/x/token")
	if err := checkGuestFlags(guestTestEndpoint, "", "", ""); err != nil {
		t.Fatalf("the proxy route is refused: %v", err)
	}
	for name, ep := range map[string]string{
		"empty":     "",
		"https":     "https://10.0.0.2:3128" + guestEndpointPath,
		"user info": "http://u:p@10.0.0.2:3128" + guestEndpointPath,
		"query":     guestTestEndpoint + "?a=1",
		"fragment":  guestTestEndpoint + "#f",
		"no port":   "http://10.0.0.2" + guestEndpointPath,
		"other":     "http://10.0.0.2:3128/api/v1/internal/groundtruth",
		"slash":     guestTestEndpoint + "/",
	} {
		if err := checkGuestFlags(ep, "", "", ""); err == nil {
			t.Errorf("%s: %q was accepted", name, ep)
		}
	}
}

func TestGuestMode_RefusesHostFlags(t *testing.T) {
	t.Setenv("WARDYN_GROUNDTRUTH_TOKEN_FILE", "/run/x/token")
	for name, args := range map[string][3]string{
		"token":      {"t", "", ""},
		"blind runs": {"", "00000000-0000-0000-0000-000000000001", ""},
		"namespaces": {"", "", "wardyn"},
	} {
		if err := checkGuestFlags(guestTestEndpoint, args[0], args[1], args[2]); err == nil {
			t.Errorf("%s was accepted in guest mode", name)
		}
	}
	t.Setenv("WARDYN_GROUNDTRUTH_TOKEN_FILE", "")
	if err := checkGuestFlags(guestTestEndpoint, "", "", ""); err == nil {
		t.Error("guest mode started with no token file")
	}
}

func TestGuestMode_ForwardsUnmappedDropsOwnBinaries(t *testing.T) {
	var mu sync.Mutex
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(b))
		mu.Unlock()
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()
	sink := guestTestSink(t, srv.URL+guestEndpointPath)
	mapper := guestMapper{inner: &gatedMapper{inner: groundtruth.NewMapper(nil), allowUnmapped: true}}
	processLine([]byte(guestExecLine("/usr/bin/curl", "")), mapper, sink)
	processLine([]byte(guestExecLineAs(guestOwnBinaries+"tetragon", "0")), mapper, sink)
	processLine([]byte(guestExecLineAs(guestOwnBinaries+"wardyn-tetragon-ingest", "0")), mapper, sink)
	// The agent's own process under that path (a mount namespace of its own) is the run's, not the sensor's.
	processLine([]byte(guestExecLineAs(guestOwnBinaries+"busybox", "1000")), mapper, sink)
	processLine([]byte(guestExecLine(guestOwnBinaries+"no-uid", "")), mapper, sink)
	deadline := time.Now().Add(3 * time.Second)
	for sink.postedCount() < 3 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	all := strings.Join(bodies, "")
	if !strings.Contains(all, "/usr/bin/curl") || !strings.Contains(all, "busybox") || !strings.Contains(all, "no-uid") ||
		strings.Contains(all, "wardyn-sensor/tetragon") || strings.Contains(all, "wardyn-sensor/wardyn-tetragon-ingest") {
		t.Fatalf("posted %q: the run's execs must be forwarded and the sensor's own root binaries dropped", all)
	}
	if sink.observedCount() != 3 || sink.droppedCount() != 0 {
		t.Fatalf("observed %d dropped %d: an own-binary event is dropped without being counted", sink.observedCount(), sink.droppedCount())
	}
}

func TestGuestMode_ReadsExportFromStart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "export.log")
	if err := os.WriteFile(path, []byte(guestExecLine("/usr/bin/first-line-marker", "")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var seen atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if strings.Contains(string(b), "first-line-marker") {
			seen.Store(true)
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()
	sink := guestTestSink(t, srv.URL+guestEndpointPath)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go tailExportFrom(ctx, path, guestMapper{inner: &gatedMapper{inner: groundtruth.NewMapper(nil), allowUnmapped: true}}, sink, true)
	deadline := time.Now().Add(3 * time.Second)
	for !seen.Load() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !seen.Load() {
		t.Fatal("a line written before the tail opened was never read")
	}
}

func TestGuestMode_ReadyFileOnlyAfterProbeAccepted(t *testing.T) {
	probe := groundtruth.GuestProbe("guest-token")
	mapper := guestMapper{inner: &gatedMapper{inner: groundtruth.NewMapper(nil), allowUnmapped: true}}
	mapped := func(line string) []types.AuditEvent {
		ev, ok := mapper.MapLine([]byte(line))
		if !ok {
			t.Fatalf("%s did not map", line)
		}
		return []types.AuditEvent{ev}
	}
	var status atomic.Int32
	status.Store(http.StatusAccepted)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(int(status.Load())) }))
	defer srv.Close()
	ready := filepath.Join(t.TempDir(), "delivered")
	sink := guestTestSink(t, srv.URL+guestEndpointPath)
	sink.onAccepted = (&guestReady{path: ready, probe: probe}).accepted
	exists := func() bool { _, err := os.Stat(ready); return err == nil }

	sink.post(mapped(guestExecLine("/usr/bin/curl", "")))
	sink.post(mapped(guestExecLine("/usr/bin/"+probe, ""))) // the probe outside arguments does not count
	if exists() {
		t.Fatal("the ready file was written for a batch without the probe in arguments")
	}
	status.Store(http.StatusBadGateway)
	sink.post(mapped(guestExecLine("/bin/sh", "-c ': "+probe+"'")))
	if exists() {
		t.Fatal("the ready file was written for a probe batch the control plane refused")
	}
	for _, other := range []int{http.StatusOK, http.StatusNoContent, http.StatusCreated} {
		status.Store(int32(other)) // a 2xx that is not a committed batch is not a delivery
		sink.post(mapped(guestExecLine("/bin/sh", "-c ': "+probe+"'")))
		if exists() {
			t.Fatalf("the ready file was written for a %d answer", other)
		}
	}
	status.Store(http.StatusAccepted)
	sink.post(mapped(guestExecLine("/bin/sh", "-c ': "+probe+"'")))
	if !exists() {
		t.Fatal("no ready file after a 202 for the probe batch")
	}
	if fi, err := os.Stat(ready); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("ready file mode %v err %v, want 0600", fi.Mode(), err)
	}
}

// A failed ready-file write is tried again without another batch.
func TestGuestMode_ReadyFileWriteIsRetried(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "run")
	ready := filepath.Join(dir, "delivered")
	const probe = "wardyn-sensor-probe-retry"
	r := &guestReady{path: ready, probe: probe}
	ev, ok := guestMapper{inner: &gatedMapper{inner: groundtruth.NewMapper(nil), allowUnmapped: true}}.
		MapLine([]byte(guestExecLine("/bin/sh", "-c ': "+probe+"'")))
	if !ok {
		t.Fatal("the probe line did not map")
	}
	r.accepted([]types.AuditEvent{ev}) // the directory is missing, so this write fails
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(5 * guestReadyRetry); ; time.Sleep(50 * time.Millisecond) {
		if _, err := os.Stat(ready); err == nil {
			return
		}
		if time.Now().After(end) {
			t.Fatal("no ready file after the write could succeed")
		}
	}
}

func TestGuestMode_NoRedirects(t *testing.T) {
	var second atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { second.Add(1) }))
	defer other.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	defer srv.Close()
	sink := guestTestSink(t, srv.URL+guestEndpointPath)
	sink.post([]types.AuditEvent{{Action: groundtruth.ActionProcessExec}})
	if second.Load() != 0 {
		t.Fatal("a redirect was followed: the bearer went to another address")
	}
	if sink.postedCount() != 0 || sink.droppedCount() != 1 {
		t.Fatalf("posted %d dropped %d: a 307 is a failed post", sink.postedCount(), sink.droppedCount())
	}
}

func TestHostMode_EndpointUnchanged(t *testing.T) {
	got := make(chan string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got <- r.URL.Path
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()
	s := newEventSink(srv.URL+"/", "tok", 8, 1, 10*time.Millisecond, srv.Client())
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		s.close(ctx)
	})
	s.emit(types.AuditEvent{})
	select {
	case p := <-got:
		if p != "/api/v1/internal/groundtruth" {
			t.Fatalf("the host sink posts to %q", p)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the host sink never posted")
	}
}
