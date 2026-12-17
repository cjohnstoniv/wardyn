// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// A plain-lane request to a host whose credential refresh is refused is answered with a deny row and never
// reaches the upstream; the rule is asked once. A host with no rule still forwards.
func TestPlainLane_RefusedCredentialRefreshSendsNothingUpstream(t *testing.T) {
	inj, calls := lastGoodControlPlane(t, func() int { return http.StatusFailedDependency })
	var hits atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_, _ = io.WriteString(w, "ok")
	}))
	t.Cleanup(origin.Close)
	p, buf := newTestProxy(t, types.RunPolicySpec{AllowedDomains: []string{"api.test", "plain.test"}}, upstreamAddr(origin), nil, inj)

	req := httptest.NewRequest(http.MethodGet, "http://api.test/v1/x", nil)
	req.Header.Set("X-Api-Key", "sandbox-own-key")
	rec := httptest.NewRecorder()
	p.handlePlain(rec, req)
	if rec.Code != http.StatusBadGateway {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusBadGateway)
	}
	if n := hits.Load(); n != 0 {
		t.Errorf("upstream saw %d requests, want 0", n)
	}
	if n := atomic.LoadInt32(calls); n != 2 {
		t.Errorf("control-plane calls = %d, want 2 (boot + one resolution attempt)", n)
	}
	if dl := findDecision(t, buf, ruleSourceArtifactMITM); dl.Decision != egress.Deny {
		t.Errorf("decision = %q, want deny", dl.Decision)
	}

	rec = httptest.NewRecorder()
	p.handlePlain(rec, httptest.NewRequest(http.MethodGet, "http://plain.test/v1/x", nil))
	if rec.Code != http.StatusOK || hits.Load() != 1 {
		t.Errorf("host without a rule: status %d, upstream hits %d, want 200 and 1", rec.Code, hits.Load())
	}
}

// The last-good warning names the destination, the failure class, the status and the grace deadline, and
// carries none of the control plane's response body.
func TestInjector_LastGoodWarningOmitsTheResponseBody(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	const marker = "BODY-MARKER-7f3a"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, marker, http.StatusServiceUnavailable)
	}))
	t.Cleanup(srv.Close)
	e := &injEntry{grantID: uuid.New(), header: injectedHeader{name: "x-api-key", value: "v"},
		expiresAt: time.Now().Add(time.Minute).UnixMilli()}
	inj := &injector{base: srv.URL, token: newTokenSource("tok"), client: srv.Client(), byHost: map[string]*injEntry{"api.test": e}}
	if h, ok, err := inj.resolve("api.test"); err != nil || !ok || h.value != "v" {
		t.Fatalf("resolve = %q ok=%v err=%v, want the last-good value", h.value, ok, err)
	}
	out := logs.String()
	if strings.Contains(out, marker) {
		t.Errorf("warning carries the response body: %s", out)
	}
	for _, want := range []string{"api.test", "class=unavailable", "status=503", "until="} {
		if !strings.Contains(out, want) {
			t.Errorf("warning lacks %q: %s", want, out)
		}
	}
}

type resolveCountedBody struct {
	io.ReadCloser
	n *atomic.Int64
}

func (c resolveCountedBody) Read(b []byte) (int, error) {
	n, err := c.ReadCloser.Read(b)
	c.n.Add(int64(n))
	return n, err
}

type resolveCountedTransport struct {
	rt http.RoundTripper
	n  *atomic.Int64
}

func (c resolveCountedTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := c.rt.RoundTrip(r)
	if resp != nil {
		resp.Body = resolveCountedBody{resp.Body, c.n}
	}
	return resp, err
}

// resolveAgainst resolves one credential from a control plane answering status and body, and returns the result
// and the bytes the proxy read from the response.
func resolveAgainst(t *testing.T, status int, body func(io.Writer)) (types.ResolvedInjection, int64, error) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		body(w)
	}))
	t.Cleanup(srv.Close)
	var read atomic.Int64
	client := &http.Client{Transport: resolveCountedTransport{srv.Client().Transport, &read}}
	ri, err := resolveInjectionQuery(context.Background(), srv.URL, "tok", uuid.New(), nil, client)
	return ri, read.Load(), err
}

// The largest supported answer resolves; an oversized success or error answer is refused after a bounded read.
func TestResolveInjection_ResponseIsBounded(t *testing.T) {
	envelope := func(value string) func(io.Writer) {
		return func(w io.Writer) {
			_ = json.NewEncoder(w).Encode(types.ResolvedInjection{Host: "api.test", Header: "x-api-key", Value: value, JTI: "j"})
		}
	}
	ri, _, err := resolveAgainst(t, http.StatusOK, envelope(strings.Repeat("a", maxInjectionResponse-200)))
	if err != nil || len(ri.Value) != maxInjectionResponse-200 {
		t.Fatalf("largest supported answer: value %d bytes, err %v", len(ri.Value), err)
	}

	const huge = 8 << 20
	ri, read, err := resolveAgainst(t, http.StatusOK, envelope(strings.Repeat("a", huge)))
	if err == nil || ri.Value != "" {
		t.Errorf("oversized success: value %d bytes, err %v, want a refusal with no value", len(ri.Value), err)
	}
	if read > maxInjectionResponse+1 {
		t.Errorf("oversized success: read %d bytes, want at most %d", read, maxInjectionResponse+1)
	}

	_, read, err = resolveAgainst(t, http.StatusBadGateway, func(w io.Writer) { _, _ = io.WriteString(w, strings.Repeat("e", huge)) })
	if err == nil {
		t.Error("oversized error answer resolved")
	}
	if read > maxInjectionResponse+1 {
		t.Errorf("oversized error: read %d bytes, want at most %d", read, maxInjectionResponse+1)
	}
}
