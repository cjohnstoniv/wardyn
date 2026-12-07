// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package client_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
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
