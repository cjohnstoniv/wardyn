// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package recording_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/recording"
)

// store tests

// TestNew_DefaultIsPG pins the S3 default flip: an empty selector must
// resolve to "pg", not "fs", and "fs" must remain explicitly selectable so
// WARDYN_RECORDING_STORE=fs still recovers the legacy per-pod store. The pg
// constructor needs a live pool to fully construct (see the WARDYN_TEST_PG
// -gated pgstore_pg_test.go for that), but DEFAULT RESOLUTION itself needs no
// database: New("", ...) with no pool hits pg's constructor and observes ITS
// nil-pool guard — proving "" resolved to pg, not fs (which would have
// happily returned a nil Store for an empty Dir instead of erroring).
// 0.7.1: "off" is the one spelling of "no recording" an environment can carry
// now that an empty env value keeps the compiled default (FlagEnv).
func TestNew_OffIsDisabled(t *testing.T) {
	s, err := recording.New("off", recording.Deps{})
	if err != nil || s != nil {
		t.Fatalf(`New("off", no deps) = %v, %v; want a nil Store and no error`, s, err)
	}
}

func TestNew_DefaultIsPG(t *testing.T) {
	if _, err := recording.New("", recording.Deps{}); err == nil {
		t.Fatal(`New("", no pool) succeeded; want the pg constructor's nil-pool error (proves "" resolves to pg)`)
	}
	s, err := recording.New("fs", recording.Deps{Dir: t.TempDir()})
	if err != nil || s == nil {
		t.Fatalf(`New("fs", ...) = %v, %v; "fs" must remain explicitly selectable`, s, err)
	}
}

// Traversal/invalid-key rejection lives in the SHARED conformance suite
// (recordingtest.RunConformance's rejects_invalid_keys), which fs_conformance_test.go
// runs against FSStore and pgstore_pg_test.go runs against PGStore — the two
// stores must reject the same keys, which an fs-only test could not pin.

func TestFSStore_SweepRemovesOnlyAgedFiles(t *testing.T) {
	root := t.TempDir()
	store, err := recording.NewFSStore(root)
	if err != nil {
		t.Fatalf("NewFSStore: %v", err)
	}
	ctx := context.Background()
	for _, id := range []string{"old-run", "fresh-run"} {
		if err := store.SaveCast(ctx, id, strings.NewReader("{}\n")); err != nil {
			t.Fatalf("SaveCast(%s): %v", id, err)
		}
	}
	// An orphaned atomic-write temp file (crash between CreateTemp and Rename).
	orphan := filepath.Join(root, ".tmp-cast-orphan")
	if err := os.WriteFile(orphan, []byte("partial"), 0o600); err != nil {
		t.Fatalf("write orphan: %v", err)
	}
	// wardyn-rec's .log fallback, which DeleteRun erases and retention must too.
	fallback := filepath.Join(root, "old-fallback.log")
	if err := os.WriteFile(fallback, []byte("unmasked output"), 0o600); err != nil {
		t.Fatalf("write fallback: %v", err)
	}
	aged := time.Now().Add(-48 * time.Hour)
	for _, p := range []string{filepath.Join(root, "old-run.cast"), orphan, fallback} {
		if err := os.Chtimes(p, aged, aged); err != nil {
			t.Fatalf("Chtimes(%s): %v", p, err)
		}
	}

	n, err := store.Sweep(24 * time.Hour)
	if err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if n != 3 {
		t.Fatalf("Sweep removed %d, want 3 (aged cast + orphaned temp + aged .log fallback)", n)
	}
	if _, err := store.OpenCast(ctx, "fresh-run"); err != nil {
		t.Fatalf("fresh cast must survive: %v", err)
	}
	if _, err := store.OpenCast(ctx, "old-run"); !errors.Is(err, recording.ErrNotFound) {
		t.Fatalf("aged cast should be gone, got err %v", err)
	}
}

// handler tests

// allowAllAuthorizer is the test stub for recording.Authorizer: the mechanics
// under test here are the Handler's own route/store plumbing and its
// outer-id/inner-prefix enforcement, not any particular authorization
// DECISION — internal/api's own recordingAuthorizer (and its ownership rules)
// is exercised at that layer instead.
func allowAllAuthorizer(http.ResponseWriter, *http.Request, string) (bool, func() error) {
	return true, nil
}

// newTestRouter mounts Handler with the given authorizer (allowAllAuthorizer
// by default via the wrapper below) so tests can also exercise a denying one.
func newTestRouterWithAuth(store recording.Store, authorize recording.Authorizer) http.Handler {
	r := chi.NewRouter()
	// Mirror the mount point the assignment prescribes.
	r.Mount("/api/v1/runs/{id}/recording", recording.Handler(store, authorize))
	return r
}

func newTestRouter(store recording.Store) http.Handler {
	return newTestRouterWithAuth(store, allowAllAuthorizer)
}

func TestHandler_PlainLogServedAsText(t *testing.T) {
	store, _ := recording.NewFSStore(t.TempDir())
	ctx := context.Background()
	const logRun = "0a000000-0000-4000-8000-000000000002"
	const castRun = "0a000000-0000-4000-8000-000000000003"
	const logBody = "hello\nworld\n"
	const castBody = `{"version":2}` + "\n" + `[1.0,"o","hi\r\n"]` + "\n"
	if err := store.SaveCast(ctx, logRun, strings.NewReader(logBody)); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveCast(ctx, castRun, strings.NewReader(castBody)); err != nil {
		t.Fatal(err)
	}
	const jsonRun, jsonBody = "00000000-0000-0000-0000-0000000000c3", `{"version":"1.2"}` + "\nbuilding\n"
	if err := store.SaveCast(ctx, jsonRun, strings.NewReader(jsonBody)); err != nil {
		t.Fatal(err)
	}
	const shortRun, shortBody = "00000000-0000-0000-0000-0000000000c4", `{"version":"1.2"}`
	if err := store.SaveCast(ctx, shortRun, strings.NewReader(shortBody)); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(newTestRouter(store))
	defer srv.Close()

	for _, tc := range []struct{ name, run, body, contentType string }{
		{"plain log", logRun, logBody, "text/plain; charset=utf-8"},
		{"asciicast", castRun, castBody, "application/x-asciicast"},
		{"plain log that opens with a JSON version", jsonRun, jsonBody, "text/plain; charset=utf-8"},
		{"plain log of one JSON line that never ended", shortRun, shortBody, "text/plain; charset=utf-8"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp, err := http.Get(srv.URL + "/api/v1/runs/" + tc.run + "/recording/" + tc.run)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			body, _ := io.ReadAll(resp.Body)
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status = %d, want 200", resp.StatusCode)
			}
			if got := resp.Header.Get("Content-Type"); got != tc.contentType {
				t.Fatalf("Content-Type = %q, want %q", got, tc.contentType)
			}
			if string(body) != tc.body {
				t.Fatalf("body = %q, want %q", body, tc.body)
			}
		})
	}
}

// firstReadFailStore opens every cast as a body whose first read fails.
type firstReadFailStore struct{ recording.Store }

func (firstReadFailStore) OpenCast(context.Context, string) (io.ReadCloser, error) {
	return io.NopCloser(iotest.ErrReader(errors.New("store read failed"))), nil
}

func TestHandler_FirstReadFailureRecordsNoReceipt(t *testing.T) {
	fs, err := recording.NewFSStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	served := 0
	authorize := func(http.ResponseWriter, *http.Request, string) (bool, func() error) {
		return true, func() error { served++; return nil }
	}
	srv := httptest.NewServer(newTestRouterWithAuth(firstReadFailStore{fs}, authorize))
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/api/v1/runs/0a000000-0000-4000-8000-000000000004/recording/0a000000-0000-4000-8000-000000000004~attach")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", resp.StatusCode)
	}
	if string(body) != "recording store error\n" {
		t.Fatalf("body = %q, want the store error line", body)
	}
	if served != 0 {
		t.Fatalf("receipt recorded %d times for a recording that could not be read, want 0", served)
	}
	if got := resp.Header.Get("Content-Type"); got == "application/x-asciicast" {
		t.Fatalf("Content-Type = %q for an unreadable recording", got)
	}
}

func TestHandler_Serve(t *testing.T) {
	store, _ := recording.NewFSStore(t.TempDir())
	ctx := context.Background()
	const cast = `{"version":2}` + "\n" + `[1.0,"o","hi\r\n"]` + "\n"
	const runID = "0a000000-0000-4000-8000-000000000001"
	_ = store.SaveCast(ctx, runID, strings.NewReader(cast))

	srv := httptest.NewServer(newTestRouter(store))
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/api/v1/runs/" + runID + "/recording/" + runID)
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}
	ct := resp.Header.Get("Content-Type")
	if ct != "application/x-asciicast" {
		t.Errorf("Content-Type = %q, want application/x-asciicast", ct)
	}
	got, _ := io.ReadAll(resp.Body)
	if string(got) != cast {
		t.Errorf("body mismatch:\ngot  %q\nwant %q", got, cast)
	}
}

func TestHandler_NotFound(t *testing.T) {
	store, _ := recording.NewFSStore(t.TempDir())
	srv := httptest.NewServer(newTestRouter(store))
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/api/v1/runs/0a000000-0000-4000-8000-000000000002/recording/0a000000-0000-4000-8000-000000000002")
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", resp.StatusCode)
	}
}

// TestHandler_OuterInnerMismatch pins item 4: the recording exists (an
// allow-all authorizer would happily serve it), but the OUTER mount {id}
// (naming which run this request claims to be about) does not match the
// INNER {runID}'s run-id PREFIX (the cast key actually being opened) — e.g. a
// caller authorized for run A's recordings requesting
// .../runs/A/recording/B. Handler must refuse this BEFORE ever calling
// authorize or the store, with the same 404 a missing cast gets.
func TestHandler_OuterInnerMismatch(t *testing.T) {
	store, _ := recording.NewFSStore(t.TempDir())
	ctx := context.Background()
	const cast = `{"version":2}` + "\n"
	const runB = "0a000000-0000-4000-8000-000000000003"
	_ = store.SaveCast(ctx, runB, strings.NewReader(cast))

	var authorizeCalled bool
	authorize := func(http.ResponseWriter, *http.Request, string) (bool, func() error) {
		authorizeCalled = true
		return true, nil
	}
	srv := httptest.NewServer(newTestRouterWithAuth(store, authorize))
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/api/v1/runs/0a000000-0000-4000-8000-000000000004/recording/" + runB)
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("outer/inner mismatch: status = %d, want 404 (run-b's cast exists and an allow-all authorizer is wired)", resp.StatusCode)
	}
	if authorizeCalled {
		t.Error("authorize was called despite the outer/inner id mismatch — the cheap string check must short-circuit first")
	}
}

// TestHandler_AuthorizerDenies pins that a denying Authorizer produces the
// SAME 404 an absent recording gets — no distinguishable status/body between
// "not yours" and "never recorded" (no existence oracle).
func TestHandler_AuthorizerDenies(t *testing.T) {
	store, _ := recording.NewFSStore(t.TempDir())
	ctx := context.Background()
	const runID = "0a000000-0000-4000-8000-000000000005"
	_ = store.SaveCast(ctx, runID, strings.NewReader(`{"version":2}`+"\n"))

	deny := func(http.ResponseWriter, *http.Request, string) (bool, func() error) { return false, nil }
	srv := httptest.NewServer(newTestRouterWithAuth(store, deny))
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/api/v1/runs/" + runID + "/recording/" + runID)
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("denied authorizer: status = %d, want 404", resp.StatusCode)
	}
}

// failingOpenStore is a Store whose casts cannot be opened.
type failingOpenStore struct{ recording.Store }

func (failingOpenStore) OpenCast(context.Context, string) (io.ReadCloser, error) {
	return nil, errors.New("disk gone")
}

// A store failure on replay is a 500 with a log line; the line is the only place the cause survives.
func TestHandler_ReplayStoreFailureIsLogged(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	id := uuid.New().String()
	rr := httptest.NewRecorder()
	newTestRouter(failingOpenStore{}).ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/v1/runs/"+id+"/recording/"+id+"~web", nil))
	if rr.Code != http.StatusInternalServerError || !strings.Contains(logs.String(), "disk gone") {
		t.Errorf("status %d, log %q; want a 500 and the cause logged", rr.Code, logs.String())
	}
}

type midStreamFailStore struct{ recording.Store }

func (midStreamFailStore) OpenCast(context.Context, string) (io.ReadCloser, error) {
	return io.NopCloser(io.MultiReader(strings.NewReader(`{"version":2,"width":80,"height":24}`+"\n"),
		readerFunc(func([]byte) (int, error) { return 0, errors.New("disk gone") }))), nil
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

// A store failure after the 200 is sent aborts the transfer: a short cast is well-formed, so a
// clean end would replay and download as if the session had stopped there.
func TestHandler_ReplayFailurePartWayAbortsTransfer(t *testing.T) {
	srv := httptest.NewServer(newTestRouter(midStreamFailStore{}))
	defer srv.Close()
	id := uuid.New().String()
	resp, err := http.Get(srv.URL + "/api/v1/runs/" + id + "/recording/" + id + "~web")
	if err != nil {
		return // aborted before the buffered status line was flushed: failed, as wanted
	}
	defer resp.Body.Close()
	if _, err := io.ReadAll(resp.Body); err == nil {
		t.Errorf("status %d and a body that ended cleanly; want the transfer to fail part-way", resp.StatusCode)
	}
}
