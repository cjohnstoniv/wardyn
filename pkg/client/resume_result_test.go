// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package client_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/pkg/client"
)

// ResumeRunResult reports the paused flag only when the answer established it for the run asked about: true and false
// as sent, nil for anything else, and a 2xx with an unusable body is a success, sent once.
func TestResumeRunResult_OnlyAnEstablishedFlagIsReported(t *testing.T) {
	id := uuid.New()
	tr, fa := true, false
	for _, tc := range []struct {
		name string
		body string
		want *bool
	}{
		{"paused true", `{"id":"` + id.String() + `","paused":true}`, &tr},
		{"paused false", `{"id":"` + id.String() + `","paused":false}`, &fa},
		{"paused absent", `{"id":"` + id.String() + `"}`, nil},
		{"paused null", `{"id":"` + id.String() + `","paused":null}`, nil},
		{"empty object", `{}`, nil},
		{"null body", `null`, nil},
		{"empty body", ``, nil},
		{"malformed body", `{"id":`, nil},
		{"not an object", `[1]`, nil},
		{"another run's id", `{"id":"` + uuid.New().String() + `","paused":false}`, nil},
		{"no id", `{"paused":false}`, nil},
		{"null id", `{"id":null,"paused":false}`, nil},
		{"trailing junk", `{"id":"` + id.String() + `","paused":false} x`, nil},
		{"two concatenated objects", `{"id":"` + id.String() + `","paused":false}{"id":"` + id.String() + `","paused":true}`, nil},
		{"object then an empty one", `{"id":"` + id.String() + `","paused":true} {}`, nil},
		{"trailing whitespace stays definitive", `{"id":"` + id.String() + `","paused":true}` + " \n\t\r\n", &tr},
	} {
		var posts atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			posts.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(tc.body))
		}))
		got, err := newTestClient(srv).ResumeRunResult(context.Background(), id)
		srv.Close()
		if err != nil {
			t.Errorf("%s: error %v, want a success", tc.name, err)
			continue
		}
		if got.ID != id {
			t.Errorf("%s: ID = %s, want the requested %s", tc.name, got.ID, id)
		}
		if (got.Paused == nil) != (tc.want == nil) || (tc.want != nil && *got.Paused != *tc.want) {
			t.Errorf("%s: Paused = %v, want %v", tc.name, got.Paused, tc.want)
		}
		if posts.Load() != 1 {
			t.Errorf("%s: the resume was sent %d times, want once", tc.name, posts.Load())
		}
	}
}

// A refusal is the same *APIError ResumeRun gives.
func TestResumeRunResult_RefusalIsAnError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "run is not running"})
	}))
	defer srv.Close()
	id := uuid.New()
	got, err := newTestClient(srv).ResumeRunResult(context.Background(), id)
	if err == nil {
		t.Fatal("a 409 answered without an error")
	}
	if got.ID != id || got.Paused != nil {
		t.Errorf("a refusal answered %+v, want only the requested id", got)
	}
}

// resumeAnswerCap is ResumeRunResult's 1 MiB answer cap.
const resumeAnswerCap = 1 << 20

// A body is read to the cap and one byte past it: a definitive answer padded to exactly the cap still counts, and one
// with anything past the cap is unknown, as is an answer that leaves out the id when the id asked about is zero.
func TestResumeRunResult_BoundedAndIDRequired(t *testing.T) {
	id := uuid.New()
	obj := `{"id":"` + id.String() + `","paused":true}`
	atCap := obj + strings.Repeat(" ", resumeAnswerCap-len(obj))
	for _, tc := range []struct {
		name   string
		id     uuid.UUID
		body   string
		paused bool
	}{
		{"exactly at the cap", id, atCap, true},
		{"a byte past the cap", id, atCap + "x", false},
		{"a second value past the cap", id, atCap + `{}`, false},
		{"a zero id with no id in the answer", uuid.Nil, `{"paused":false}`, false},
		{"a zero id with a null id", uuid.Nil, `{"id":null,"paused":false}`, false},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(tc.body))
		}))
		got, err := newTestClient(srv).ResumeRunResult(context.Background(), tc.id)
		srv.Close()
		if err != nil {
			t.Errorf("%s: error %v, want a success", tc.name, err)
			continue
		}
		if got.ID != tc.id || (got.Paused != nil) != tc.paused {
			t.Errorf("%s: answered %+v, want id %s with a known flag %v", tc.name, got, tc.id, tc.paused)
		}
	}
}

// A refusal longer than the 2 KiB diagnostic cap still gives its reason; only Body is capped.
func TestResumeRunResult_LongRefusalKeepsItsReason(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusConflict, map[string]string{"error": strings.Repeat("m", 4096), "reason": "run_not_paused"})
	}))
	defer srv.Close()
	_, err := newTestClient(srv).ResumeRunResult(context.Background(), uuid.New())
	var apiErr *client.APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("error %v, want an *APIError", err)
	}
	if apiErr.Reason != "run_not_paused" {
		t.Errorf("Reason = %q, want run_not_paused", apiErr.Reason)
	}
	if len(apiErr.Body) > 2048 {
		t.Errorf("Body is %d bytes, want at most 2048", len(apiErr.Body))
	}
}

// ResumeRun reads the status alone: a 2xx with a body that is not JSON is still a success.
func TestResumeRun_IgnoresTheBody(t *testing.T) {
	for _, body := range []string{``, `{"id":`, `not json`, `[1]`} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(body))
		}))
		err := newTestClient(srv).ResumeRun(context.Background(), uuid.New())
		srv.Close()
		if err != nil {
			t.Errorf("body %q: ResumeRun = %v, want nil", body, err)
		}
	}
}
