// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package recording_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/recording"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

const (
	partHeader = `{"version":2,"width":80,"height":24,"timestamp":1700000000}` + "\n"
	partEv1    = `[0.5,"o","one"]` + "\n"
	partEv2    = `[1.5,"o","two"]` + "\n"
	partEv3    = `[2.5,"o","three"]` + "\n"
)

// saveParts stores a tail-uploaded cast the way wardyn-rec delivers it: part 1
// under the bare run id, part n >= 2 under the part-n suffix, each carrying the
// cast's own header line again.
func saveParts(t *testing.T, s recording.Store, runID string, parts ...string) {
	t.Helper()
	ctx := context.Background()
	for i, p := range parts {
		var err error
		if i == 0 {
			err = s.SaveCast(ctx, runID, strings.NewReader(p))
		} else {
			err = s.SaveCastNamed(ctx, runID, recording.PartSuffix(i+1), strings.NewReader(p))
		}
		if err != nil {
			t.Fatal(err)
		}
	}
}

func getRecording(t *testing.T, s recording.Store, key string) string {
	t.Helper()
	srv := httptest.NewServer(newTestRouter(s))
	defer srv.Close()
	runID, _, _ := strings.Cut(key, "~")
	resp, err := http.Get(srv.URL + "/api/v1/runs/" + runID + "/recording/" + key)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s: status %d", key, resp.StatusCode)
	}
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// TestHandler_JoinsTailUploadedParts pins RL-12's server-side join: the replay
// of a bare run id is ONE asciicast document — part 1 as stored, then every
// later part with its re-prefixed header line dropped.
func TestHandler_JoinsTailUploadedParts(t *testing.T) {
	s, _ := recording.NewFSStore(t.TempDir())
	saveParts(t, s, "0a000000-0000-4000-8000-000000000007", partHeader+partEv1, partHeader+partEv2, partHeader+partEv3)

	if got, want := getRecording(t, s, "0a000000-0000-4000-8000-000000000007"), partHeader+partEv1+partEv2+partEv3; got != want {
		t.Fatalf("joined cast =\n%q\nwant\n%q", got, want)
	}
}

// TestHandler_JoinStopsAtAForeignHeader: a part whose header is not part 1's
// belongs to an earlier cast of the same run (a revive starts a new cast and
// replaces part 1), so the join ends there instead of splicing two recordings.
func TestHandler_JoinStopsAtAForeignHeader(t *testing.T) {
	s, _ := recording.NewFSStore(t.TempDir())
	older := strings.Replace(partHeader, "1700000000", "1600000000", 1)
	saveParts(t, s, "0a000000-0000-4000-8000-000000000008", partHeader+partEv1, older+partEv2, partHeader+partEv3)

	if got, want := getRecording(t, s, "0a000000-0000-4000-8000-000000000008"), partHeader+partEv1; got != want {
		t.Fatalf("joined cast = %q, want only part 1 %q", got, want)
	}
}

// TestHandler_SessionKeyIsNotJoined: an attach session's composite key is its
// own cast; the join applies to the bare run id only.
func TestHandler_SessionKeyIsNotJoined(t *testing.T) {
	s, _ := recording.NewFSStore(t.TempDir())
	saveParts(t, s, "0a000000-0000-4000-8000-000000000009", partHeader+partEv1, partHeader+partEv2)
	if err := s.SaveCastNamed(context.Background(), "0a000000-0000-4000-8000-000000000009", "sess", strings.NewReader(partHeader+partEv3)); err != nil {
		t.Fatal(err)
	}
	if got := getRecording(t, s, "0a000000-0000-4000-8000-000000000009~sess"); got != partHeader+partEv3 {
		t.Fatalf("session cast = %q", got)
	}
}

// TestStatJoined_SumsPartsAndTailsTheLast: the Recordings list's size counts
// every stored part, and its duration comes from the LAST part's tail — event
// times run on across parts because every part is cut from one cast file.
func TestStatJoined_SumsPartsAndTailsTheLast(t *testing.T) {
	s, _ := recording.NewFSStore(t.TempDir())
	p1, p2 := partHeader+partEv1, partHeader+partEv2+partEv3
	saveParts(t, s, "run-t", p1, p2)

	size, tail, err := recording.StatJoined(context.Background(), s, "run-t", 64)
	if err != nil {
		t.Fatal(err)
	}
	if size != int64(len(p1)+len(p2)) {
		t.Errorf("size = %d, want %d", size, len(p1)+len(p2))
	}
	if d, ok := recording.LastOutputElapsed(tail); !ok || d != 2.5 {
		t.Errorf("duration = %v (ok=%v), want 2.5 from the last part", d, ok)
	}
	if _, _, err := recording.StatJoined(context.Background(), s, "absent", 64); err != recording.ErrNotFound {
		t.Errorf("absent cast: err = %v, want ErrNotFound", err)
	}
}

// TestStatJoined_HeaderOnlyLastPartKeepsTheTail: a final part holding only the header line (wardyn-rec's marker
// when nothing was left to send) changes neither the duration, the tail nor the replay bytes.
func TestStatJoined_HeaderOnlyLastPartKeepsTheTail(t *testing.T) {
	ctx := context.Background()
	p1, p2 := partHeader+partEv1, partHeader+partEv2+partEv3
	plain, _ := recording.NewFSStore(t.TempDir())
	saveParts(t, plain, "run-h", p1, p2)
	marked, _ := recording.NewFSStore(t.TempDir())
	saveParts(t, marked, "run-h", p1, p2, partHeader)

	wantSize, wantTail, err := recording.StatJoined(ctx, plain, "run-h", 64)
	if err != nil {
		t.Fatal(err)
	}
	size, tail, err := recording.StatJoined(ctx, marked, "run-h", 64)
	if err != nil {
		t.Fatal(err)
	}
	if size != wantSize+int64(len(partHeader)) {
		t.Errorf("size = %d, want %d", size, wantSize+int64(len(partHeader)))
	}
	if string(tail) != string(wantTail) {
		t.Errorf("tail = %q, want %q", tail, wantTail)
	}
	if d, ok := recording.LastOutputElapsed(tail); !ok || d != 2.5 {
		t.Errorf("duration = %v (ok=%v), want 2.5", d, ok)
	}
	// The path for a store that cannot read header and tail together.
	size, tail, err = recording.StatJoined(ctx, noHeadStat{marked}, "run-h", 64)
	if err != nil {
		t.Fatal(err)
	}
	if string(tail) != string(wantTail) || size != wantSize+int64(len(partHeader)) {
		t.Errorf("every-part path: size %d tail %q, want %d %q", size, tail, wantSize+int64(len(partHeader)), wantTail)
	}
	read := func(s recording.Store) string {
		rc, err := recording.OpenJoined(ctx, s, "run-h")
		if err != nil {
			t.Fatal(err)
		}
		defer rc.Close()
		b, _ := io.ReadAll(rc)
		return string(b)
	}
	if got, want := read(marked), read(plain); got != want {
		t.Errorf("replay = %q, want %q", got, want)
	}
}

// noHeadStat hides a store's header-and-tail read, so StatJoined takes its every-part path.
type noHeadStat struct{ recording.Store }

// TestPGStore_JoinsParts: the join holds on the default store too, where every
// part is its own row, and two parts join to one valid asciicast v2 document.
func TestPGStore_JoinsParts(t *testing.T) {
	s := recording.NewPGStore(pgPool(t))
	runID := "run-pg-" + uuid.NewString()
	p1, p2 := partHeader+partEv1+partEv2, partHeader+partEv3
	saveParts(t, s, runID, p1, p2)

	rc, err := recording.OpenJoined(context.Background(), s, runID)
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	got, _ := io.ReadAll(rc)
	if string(got) != partHeader+partEv1+partEv2+partEv3 {
		t.Fatalf("joined cast = %q", got)
	}
	requireValidCast(t, got)
	if size, _, err := recording.StatJoined(context.Background(), s, runID, 64); err != nil || size != int64(len(p1)+len(p2)) {
		t.Fatalf("StatJoined = %d, %v", size, err)
	}
}

// requireValidCast fails unless b is one asciicast v2 document: a version-2
// header object, then only [time, code, data] event lines, time never going
// backwards.
func requireValidCast(t *testing.T, b []byte) {
	t.Helper()
	lines := strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
	var h struct {
		Version int `json:"version"`
	}
	if err := json.Unmarshal([]byte(lines[0]), &h); err != nil || h.Version != 2 {
		t.Fatalf("header %q: %v, version %d; want an asciicast v2 header", lines[0], err, h.Version)
	}
	last := 0.0
	for i, l := range lines[1:] {
		var ev []any
		if err := json.Unmarshal([]byte(l), &ev); err != nil || len(ev) != 3 {
			t.Fatalf("line %d %q is not an event: %v", i+2, l, err)
		}
		at, ok := ev[0].(float64)
		if !ok || at < last {
			t.Fatalf("line %d %q: time %v after %v", i+2, l, ev[0], last)
		}
		last = at
	}
}

// everyPartStore answers every key with the same one-line part, as if a run
// had stored parts without end, and counts the reads.
type everyPartStore struct{ opens, stats int }

func (e *everyPartStore) SaveCast(context.Context, string, io.Reader) error { return nil }
func (e *everyPartStore) SaveCastNamed(context.Context, string, string, io.Reader) error {
	return nil
}
func (e *everyPartStore) OpenCast(context.Context, string) (io.ReadCloser, error) {
	e.opens++
	return io.NopCloser(strings.NewReader(partHeader + partEv1)), nil
}
func (e *everyPartStore) StatAndTail(context.Context, string, int64) (int64, []byte, error) {
	e.stats++
	return int64(len(partHeader + partEv1)), []byte(partEv1), nil
}

// TestJoinReadsNoPartAboveTheLimit: replay and the Recordings list read at
// most types.RecordingMaxParts parts of a run, whatever the store holds.
func TestJoinReadsNoPartAboveTheLimit(t *testing.T) {
	s := &everyPartStore{}
	size, _, err := recording.StatJoined(context.Background(), s, "run-many", 64)
	if err != nil || s.stats != types.RecordingMaxParts || size != int64(types.RecordingMaxParts*len(partHeader+partEv1)) {
		t.Fatalf("StatJoined: %d reads, size %d, err %v; want exactly %d reads", s.stats, size, err, types.RecordingMaxParts)
	}
	rc, err := recording.OpenJoined(context.Background(), s, "run-many")
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	got, _ := io.ReadAll(rc)
	if s.opens != types.RecordingMaxParts || strings.Count(string(got), partEv1) != types.RecordingMaxParts {
		t.Fatalf("OpenJoined: %d opens, %d events; want %d of each", s.opens, strings.Count(string(got), partEv1), types.RecordingMaxParts)
	}
}

// TestStatJoinedStopsWhereReplayStops: after a revive leaves a short new part 1 beside the previous cast's
// part 2, the Recordings list's size and duration are part 1's alone: the bytes replay serves.
func TestStatJoinedStopsWhereReplayStops(t *testing.T) {
	s, _ := recording.NewFSStore(t.TempDir())
	const runID = "0a000000-0000-4000-8000-0000000000a2"
	older := strings.Replace(partHeader, "1700000000", "1600000000", 1)
	saveParts(t, s, runID, partHeader+partEv1, older+partEv2+partEv3)
	size, tail, err := recording.StatJoined(context.Background(), s, runID, 64)
	if err != nil {
		t.Fatal(err)
	}
	if replayed := getRecording(t, s, runID); size != int64(len(replayed)) {
		t.Errorf("size = %d, want %d: the bytes replay serves", size, len(replayed))
	}
	if d, ok := recording.LastOutputElapsed(tail); !ok || d != 0.5 {
		t.Errorf("duration = %v (ok=%v), want part 1's 0.5", d, ok)
	}
}

// TestStatJoinedComparesLongHeadersWhole: two casts whose header lines share their first 20,000 bytes are two
// casts; the list compares a header through its newline, as replay does, not by a prefix.
func TestStatJoinedComparesLongHeadersWhole(t *testing.T) {
	s, _ := recording.NewFSStore(t.TempDir())
	const runID = "0a000000-0000-4000-8000-0000000000a3"
	long := func(ts string) string {
		return `{"version":2,"width":80,"height":24,"title":"` + strings.Repeat("x", 20000) + `","timestamp":` + ts + "}\n"
	}
	saveParts(t, s, runID, long("1700000000")+partEv1, long("1600000000")+partEv2)
	size, tail, err := recording.StatJoined(context.Background(), s, runID, 64)
	if err != nil {
		t.Fatal(err)
	}
	if replayed := getRecording(t, s, runID); size != int64(len(replayed)) {
		t.Errorf("size = %d, want %d: the bytes replay serves", size, len(replayed))
	}
	if d, ok := recording.LastOutputElapsed(tail); !ok || d != 0.5 {
		t.Errorf("duration = %v (ok=%v), want part 1's 0.5", d, ok)
	}
}

// TestStatJoinedBoundsTheHeaderItReads: a part with no newline in its first 64 KiB has no header the list
// compares, so a recording that is one long line counts alone, and so do two casts whose identical header lines
// are longer than that (the list does not read them whole, as replay does).
func TestStatJoinedBoundsTheHeaderItReads(t *testing.T) {
	long := func(n int) string { return `{"version":2,"title":"` + strings.Repeat("x", n) + `"}` + "\n" }
	for name, parts := range map[string][2]string{
		"no newline in 128 KiB":    {strings.Repeat("x", 128<<10), strings.Repeat("x", 128<<10)},
		"identical 100 KiB header": {long(100<<10) + partEv1, long(100<<10) + partEv2},
	} {
		t.Run(name, func(t *testing.T) {
			s, _ := recording.NewFSStore(t.TempDir())
			const runID = "0a000000-0000-4000-8000-0000000000a4"
			saveParts(t, s, runID, parts[0], parts[1])
			size, _, err := recording.StatJoined(context.Background(), s, runID, 64)
			if err != nil || size != int64(len(parts[0])) {
				t.Fatalf("StatJoined = %d, %v; want part 1's %d alone", size, err, len(parts[0]))
			}
		})
	}
}

// TestStatJoinedJoinsMatchingHeaders: two parts with the same header are both counted, whether it is short or
// longer than the 4 KiB head the PostgreSQL store probes first.
func TestStatJoinedJoinsMatchingHeaders(t *testing.T) {
	for name, n := range map[string]int{"short": 0, "over 4 KiB": 8 << 10} {
		t.Run(name, func(t *testing.T) {
			s, _ := recording.NewFSStore(t.TempDir())
			const runID = "0a000000-0000-4000-8000-0000000000a5"
			h := `{"version":2,"title":"` + strings.Repeat("x", n) + `"}` + "\n"
			saveParts(t, s, runID, h+partEv1, h+partEv2)
			size, _, err := recording.StatJoined(context.Background(), s, runID, 64)
			if want := int64(len(h+partEv1) + len(h+partEv2)); err != nil || size != want {
				t.Fatalf("StatJoined = %d, %v; want %d", size, err, want)
			}
		})
	}
}

// A log uploaded while its agent ran is not called truncated once stored; a cut log's marker, and a line that is no
// marker, are stored as they are.
func TestStoredLogMarker(t *testing.T) {
	soFar := recording.LogCutMarker(100, 100)
	got := string(recording.StoredLogMarker([]byte(soFar)))
	if want := "\n[wardyn-rec: the log so far, 100 bytes, uploaded while the agent was running]\n"; got != want || len(got) > len(soFar) {
		t.Errorf("stored %q, want %q", got, want)
	}
	for _, m := range []string{recording.LogCutMarker(96, 100), recording.LogCutMarker(10, 100), "output\n", ""} {
		if got := string(recording.StoredLogMarker([]byte(m))); got != m {
			t.Errorf("stored %q for %q", got, m)
		}
	}
}
