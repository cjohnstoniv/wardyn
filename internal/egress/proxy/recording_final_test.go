// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/recording"
)

// A recording upload carries the recorder's final-part mark only when it equals the part its path
// names, in canonical decimal, and no other route carries it.
func TestBrokeredRecordingCarriesTheFinalMarkOnlyForItsOwnPart(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	cp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		mu.Lock()
		seen = append(seen, r.Header.Get(recording.FinalHeader))
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	defer cp.Close()
	p, _ := newLocalRouteProxy(t, "http://wardynd.test:8080", "RUNTOK", upstreamAddr(cp), nil, nil)

	for _, tc := range []struct {
		name, route, suffix, header, want string
	}{
		{"bare route, 1", routeRecordings, "", "1", "1"},
		{"part 3, 3", routeRecordings, "/parts/3", "3", "3"},
		{"no header", routeRecordings, "/parts/3", "", ""},
		{"leading zero", routeRecordings, "", "01", ""},
		{"another part's number on the bare route", routeRecordings, "", "2", ""},
		{"another part's number on a part", routeRecordings, "/parts/3", "2", ""},
		{"not a number", routeRecordings, "", "x", ""},
		{"scan result", routeScanResults, "", "1", ""},
		{"sso token", routeSSOToken, "", "1", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mu.Lock()
			seen = nil
			mu.Unlock()
			r := mustLocalReq(t, http.MethodPut, tc.route+uuid.NewString()+tc.suffix, strings.NewReader("{}"))
			if tc.header != "" {
				r.Header.Set(recording.FinalHeader, tc.header)
			}
			w := httptest.NewRecorder()
			p.ServeHTTP(w, r)
			mu.Lock()
			defer mu.Unlock()
			if len(seen) != 1 {
				t.Fatalf("the control plane saw %d calls, want 1 (status %d, body %q)", len(seen), w.Code, w.Body.String())
			}
			if got := seen[0]; got != tc.want {
				t.Errorf("control plane saw %s = %q, want %q", recording.FinalHeader, got, tc.want)
			}
		})
	}
}
