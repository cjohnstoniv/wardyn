// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package contentscan

import (
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// A detector's redirect is never followed: the configured URL is the only recipient of a span's
// text, so the redirect answers as a sidecar error and its target receives no request.
func TestSidecarRedirectIsNotFollowed(t *testing.T) {
	for _, tc := range []struct {
		name, format, cleanReply string
	}{
		{"wardyn format", "", `{"findings":[]}`},
		{"presidio format", "presidio", `[]`},
	} {
		for _, code := range []int{http.StatusMovedPermanently, http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
			t.Run(tc.name+"/"+http.StatusText(code), func(t *testing.T) {
				var targetCalls atomic.Int32
				target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					targetCalls.Add(1)
					_, _ = io.WriteString(w, tc.cleanReply)
				}))
				t.Cleanup(target.Close)
				detector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					http.Redirect(w, r, target.URL, code)
				}))
				t.Cleanup(detector.Close)
				spec := types.LLMInspectionSpec{Mode: "block", OnScannerError: "block", DetectorSidecarURL: detector.URL}
				if tc.format != "" {
					spec = presidioSpec(t, detector.URL, "block", "", "block")
				}
				eng, err := NewEngine(spec, nil)
				if err != nil || eng == nil {
					t.Fatalf("NewEngine: %v", err)
				}
				res, _, err := eng.ScanRequest(ChannelGeneric, []byte(`{"q":"some prompt text"}`))
				if err != nil {
					t.Fatalf("scan: %v", err)
				}
				if n := targetCalls.Load(); n != 0 {
					t.Fatalf("redirect target received %d requests; want 0", n)
				}
				if res.SkipReason != "sidecar_error" || !eng.ShouldBlock(res) {
					t.Fatalf("redirect: skip %q, block %v; want sidecar_error, block", res.SkipReason, eng.ShouldBlock(res))
				}
			})
		}
	}
}
