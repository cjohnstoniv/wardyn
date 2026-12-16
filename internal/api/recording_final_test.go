// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/recording"
	"github.com/cjohnstoniv/wardyn/internal/store"
)

// uploadPart PUTs body as part (1: the bare route) of runID's cast, with the final-part header set to each of finals.
func uploadPart(t *testing.T, h *harness, runID uuid.UUID, part int, body string, finals ...string) *httptest.ResponseRecorder {
	t.Helper()
	path := "/api/v1/internal/recordings/" + runID.String()
	if part > 1 {
		path += "/parts/" + strconv.Itoa(part)
	}
	r := httptest.NewRequest(http.MethodPut, path, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+h.mintRunToken(t, runID))
	for _, v := range finals {
		r.Header.Add(recording.FinalHeader, v)
	}
	r.Host, r.RemoteAddr = "127.0.0.1", "127.0.0.1:54321"
	w := httptest.NewRecorder()
	panicFails(t, h.srv.Handler()).ServeHTTP(deadlineRecorder{w}, r)
	return w
}

// A final-part header that does not name the upload's own part, in canonical decimal, is refused 400 before the body
// is stored, with a recording.upload failure row naming the reason; one that does is stored.
func TestUploadRecording_FinalHeaderMustNameThePart(t *testing.T) {
	for _, tc := range []struct {
		name   string
		part   int
		finals []string
		want   int
	}{
		{"bare route names 1", 1, []string{"1"}, http.StatusNoContent},
		{"part names itself", 3, []string{"3"}, http.StatusNoContent},
		{"no header", 2, nil, http.StatusNoContent},
		{"bare route names 2", 1, []string{"2"}, http.StatusBadRequest},
		{"leading zero", 1, []string{"01"}, http.StatusBadRequest},
		{"part names another", 2, []string{"1"}, http.StatusBadRequest},
		{"not a number", 2, []string{"x"}, http.StatusBadRequest},
		{"empty", 1, []string{""}, http.StatusBadRequest},
		{"two values", 2, []string{"2", "2"}, http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rs := &fakeRecordingStore{}
			h := newRecordingHarness(t, rs, nil)
			runID := uuid.New()
			w := uploadPart(t, h, runID, tc.part, partsHeader+`[0.5,"o","x"]`+"\n", tc.finals...)
			if w.Code != tc.want {
				t.Fatalf("status %d, want %d: %s", w.Code, tc.want, w.Body.String())
			}
			if tc.want == http.StatusNoContent {
				return
			}
			var body errorBody
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || body.Reason != reasonRecordingFinalInvalid {
				t.Fatalf("body %s, want reason %q", w.Body.String(), reasonRecordingFinalInvalid)
			}
			if rs.saved != nil {
				t.Errorf("a refused upload was stored: %q", rs.saved)
			}
			ev := lastAuditEvent(t, h.audit.snapshot(), "recording.upload")
			var data map[string]any
			_ = json.Unmarshal(ev.Data, &data)
			if ev.Outcome != "failure" || data["reason"] != reasonRecordingFinalInvalid || data["part"] != float64(tc.part) {
				t.Errorf("audit row %s %s, want failure with reason %q and part %d", ev.Outcome, ev.Data, reasonRecordingFinalInvalid, tc.part)
			}
		})
	}
}

// fakeSealer is a RecordingSealer in memory.
type fakeSealer struct {
	part   int
	sealed bool
	calls  []string
}

func (f *fakeSealer) SealRecording(_ context.Context, _ uuid.UUID, part int) (int, error) {
	f.calls = append(f.calls, "seal")
	if !f.sealed {
		f.part, f.sealed = part, true
	}
	return f.part, nil
}

func (f *fakeSealer) RecordingSealedPart(context.Context, uuid.UUID) (int, bool, error) {
	return f.part, f.sealed, nil
}

func (f *fakeSealer) UnsealRecording(context.Context, uuid.UUID) error {
	f.calls = append(f.calls, "unseal")
	f.part, f.sealed = 0, false
	return nil
}

var _ store.RecordingSealer = (*fakeSealer)(nil)

// A stored part 1 starts the cast again, so it removes the seal of the cast it replaces; a marked upload seals the
// cast at its part, and a repeat keeps the first seal.
func TestSealUpload_Part1StartsTheCastAgain(t *testing.T) {
	ctx, id := context.Background(), uuid.New()
	f := &fakeSealer{}
	if err := sealUpload(ctx, f, id, 2, false); err != nil || f.sealed || len(f.calls) != 0 {
		t.Fatalf("an unmarked part 2 touched the seal: %+v %v", f, err)
	}
	if err := sealUpload(ctx, f, id, 3, true); err != nil || !f.sealed || f.part != 3 {
		t.Fatalf("marked part 3: %+v %v", f, err)
	}
	if err := sealUpload(ctx, f, id, 3, true); err != nil || f.part != 3 {
		t.Fatalf("repeat of part 3: %+v %v", f, err)
	}
	if err := sealUpload(ctx, f, id, 1, false); err != nil || f.sealed {
		t.Fatalf("a new part 1 kept the old cast's seal: %+v %v", f, err)
	}
	if err := sealUpload(ctx, f, id, 1, true); err != nil || !f.sealed || f.part != 1 {
		t.Fatalf("marked part 1: %+v %v", f, err)
	}
	if err := sealUpload(ctx, nil, id, 1, true); err != nil {
		t.Fatalf("a store without seals: %v", err)
	}
}

// flushed follows the row's source: final stdout neither incomplete nor a gap, a pane snapshot that is not a gap,
// and recording output read from at least the sealed part.
func TestRunOutputFlushed(t *testing.T) {
	at := time.Now()
	n := func(v int) *int { return &v }
	for _, tc := range []struct {
		name string
		row  store.RunOutput
		want bool
	}{
		{"pending", store.RunOutput{Source: "stdout"}, false},
		{"stdout", store.RunOutput{Source: "stdout", CapturedAt: &at}, true},
		{"stdout truncated", store.RunOutput{Source: "stdout", CapturedAt: &at, Truncated: true}, true},
		{"stdout incomplete", store.RunOutput{Source: "stdout", CapturedAt: &at, Incomplete: true}, false},
		{"stdout gap", store.RunOutput{Source: "stdout", CapturedAt: &at, CaptureGap: true}, false},
		{"pane", store.RunOutput{Source: paneSnapshotSource, CapturedAt: &at}, true},
		{"pane gap", store.RunOutput{Source: paneSnapshotSource, CapturedAt: &at, CaptureGap: true}, false},
		{"recording unsealed", store.RunOutput{Source: recordingOutputSource, CapturedAt: &at, Incomplete: true, RecordingPartsRead: n(2)}, false},
		{"recording read before the parts count was kept", store.RunOutput{Source: recordingOutputSource, CapturedAt: &at, Incomplete: true, SealedPart: n(1)}, false},
		{"recording read from fewer parts", store.RunOutput{Source: recordingOutputSource, CapturedAt: &at, Incomplete: true, RecordingPartsRead: n(2), SealedPart: n(3)}, false},
		{"recording read from the sealed part", store.RunOutput{Source: recordingOutputSource, CapturedAt: &at, Incomplete: true, RecordingPartsRead: n(3), SealedPart: n(3)}, true},
		{"recording read past the sealed part", store.RunOutput{Source: recordingOutputSource, CapturedAt: &at, Incomplete: true, RecordingPartsRead: n(4), SealedPart: n(3)}, false},
		{"recording that filled stdout", store.RunOutput{Source: recordingOutputSource, CapturedAt: &at, Incomplete: true, RecordingPartsRead: n(3), SealedPart: n(3), FillsStdout: true}, false},
		{"recording gap", store.RunOutput{Source: recordingOutputSource, CapturedAt: &at, Incomplete: true, CaptureGap: true, RecordingPartsRead: n(3), SealedPart: n(3)}, false},
		{"unknown source", store.RunOutput{Source: "other", CapturedAt: &at}, false},
	} {
		if got := runOutputFlushed(tc.row); got != tc.want {
			t.Errorf("%s: flushed %v, want %v", tc.name, got, tc.want)
		}
	}
}

// The parts counter counts the parts OpenJoined joins: a header-only last part counts and adds no bytes, and a part
// of an earlier cast (another header) ends the count where the join ends.
func TestPartCounter_CountsThePartsJoined(t *testing.T) {
	ctx := context.Background()
	rs, err := recording.NewFSStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	id := uuid.New().String()
	other := strings.Replace(partsHeader, "1700000000", "1600000000", 1)
	save := func(part int, body string) {
		t.Helper()
		if part == 1 {
			err = rs.SaveCast(ctx, id, strings.NewReader(body))
		} else {
			err = rs.SaveCastNamed(ctx, id, recording.PartSuffix(part), strings.NewReader(body))
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	read := func() (string, int) {
		t.Helper()
		c := &partCounter{Store: rs}
		rc, err := recording.OpenJoined(ctx, c, id)
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(rc)
		_ = rc.Close()
		if err != nil {
			t.Fatal(err)
		}
		return string(b), c.joined()
	}
	save(1, partsHeader+`[0.5,"o","one"]`+"\n")
	save(2, partsHeader+`[1.5,"o","two"]`+"\n")
	before, n := read()
	if n != 2 {
		t.Fatalf("two parts joined, counted %d", n)
	}
	save(3, partsHeader)
	after, n := read()
	if n != 3 || after != before {
		t.Fatalf("header-only part 3: counted %d, bytes %q, want 3 and %q", n, after, before)
	}
	save(4, other+`[9,"o","earlier cast"]`+"\n")
	if got, n := read(); n != 3 || got != before {
		t.Fatalf("a part of an earlier cast: counted %d, bytes %q", n, got)
	}
	// A limit (the sealed part) leaves every part above it out of the join.
	limited := &partCounter{Store: rs, limit: 1}
	lrc, err := recording.OpenJoined(ctx, limited, id)
	if err != nil {
		t.Fatal(err)
	}
	lb, err := io.ReadAll(lrc)
	_ = lrc.Close()
	if err != nil || string(lb) != partsHeader+`[0.5,"o","one"]`+"\n" || limited.joined() != 1 {
		t.Fatalf("limit 1: counted %d, bytes %q, err %v", limited.joined(), lb, err)
	}

	short := uuid.New().String()
	if err := rs.SaveCast(ctx, short, strings.NewReader(`{"version":2}`)); err != nil {
		t.Fatal(err)
	}
	c := &partCounter{Store: rs}
	rc, err := recording.OpenJoined(ctx, c, short)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(rc)
	_ = rc.Close()
	if n := c.joined(); n != 1 {
		t.Fatalf("a cast with no complete header line: counted %d, want 1", n)
	}
}
