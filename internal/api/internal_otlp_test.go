// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/identity"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

const otlpTestTrace = "0af7651916cd43dd8448eb211c80319c"

// otlpRunStore serves one run (or the error reading it).
type otlpRunStore struct {
	unsupportedRunStore
	run types.AgentRun
	err error
}

func (s otlpRunStore) GetRun(context.Context, uuid.UUID) (types.AgentRun, error) {
	return s.run, s.err
}

// fakeOTLPRelay records what it was asked and answers as it is told.
type fakeOTLPRelay struct {
	calls  int
	run    uuid.UUID
	trace  string
	body   []byte
	answer []byte
	note   string
	err    error
}

func (f *fakeOTLPRelay) RelayTraces(_ context.Context, runID uuid.UUID, traceID string, body []byte) ([]byte, string, error) {
	f.calls++
	f.run, f.trace, f.body = runID, traceID, body
	return f.answer, f.note, f.err
}

func otlpClaims(run uuid.UUID) *identity.Claims {
	return &identity.Claims{RunID: run, SPIFFEID: "spiffe://wardyn.local/agent-run/" + run.String()}
}

// callOTLP runs the handler as internalAuth would leave the request: the claims on the context.
func callOTLP(srv *Server, claims *identity.Claims, ctype string, hdr map[string]string, body []byte) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/api/v1/internal/otlp/v1/traces", bytes.NewReader(body))
	if ctype != "" {
		req.Header.Set("Content-Type", ctype)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	if claims != nil {
		req = req.WithContext(context.WithValue(req.Context(), claimsCtxKey{}, claims))
	}
	w := httptest.NewRecorder()
	srv.handleInternalOTLPTraces(w, req)
	return w
}

// otlpServer is a harness server whose run is `run`, whose data_out rule is rule (readErr: unreadable), and whose relay is f.
func otlpServer(t *testing.T, run types.AgentRun, rule types.TransferRule, readErr error, f *fakeOTLPRelay) (*Server, *recRecorder) {
	t.Helper()
	h := newHarness(t)
	h.srv.cfg.Store = &envelopeStore{Store: otlpRunStore{run: run}, spec: types.RunPolicySpec{DataOut: rule}, readErr: readErr}
	if f != nil {
		h.srv.cfg.OTLPTraceRelay = f
	}
	return h.srv, h.audit
}

func otlpTracedRun() types.AgentRun {
	return types.AgentRun{ID: uuid.New(), State: types.RunRunning, TraceID: otlpTestTrace}
}

func TestInternalOTLP_Order(t *testing.T) {
	run := otlpTracedRun()
	claims := otlpClaims(run.ID)
	body := []byte("export")
	const pb = "application/x-protobuf"

	t.Run("no claims", func(t *testing.T) {
		srv, _ := otlpServer(t, run, types.TransferAllowed, nil, &fakeOTLPRelay{})
		w := callOTLP(srv, nil, pb, nil, body)
		if r := dataOutRefusal(t, w); w.Code != http.StatusUnauthorized || r.Reason != reasonMissingRunClaims {
			t.Fatalf("%d %+v, want 401 %s", w.Code, r, reasonMissingRunClaims)
		}
	})
	t.Run("relay off", func(t *testing.T) {
		srv, _ := otlpServer(t, run, types.TransferAllowed, nil, nil)
		w := callOTLP(srv, claims, pb, nil, body)
		if r := dataOutRefusal(t, w); w.Code != http.StatusNotFound || r.Reason != reasonOTLPRelayOff {
			t.Fatalf("%d %+v, want 404 %s", w.Code, r, reasonOTLPRelayOff)
		}
	})
	t.Run("run missing", func(t *testing.T) {
		f := &fakeOTLPRelay{}
		srv, _ := otlpServer(t, run, types.TransferAllowed, nil, f)
		srv.cfg.Store = otlpRunStore{err: store.ErrNotFound}
		w := callOTLP(srv, claims, pb, nil, body)
		if r := dataOutRefusal(t, w); w.Code != http.StatusNotFound || r.Reason != reasonRunNotFound || f.calls != 0 {
			t.Fatalf("%d %+v relay calls %d, want 404 %s and none", w.Code, r, f.calls, reasonRunNotFound)
		}
	})
	t.Run("untraced", func(t *testing.T) {
		f := &fakeOTLPRelay{}
		untraced := run
		untraced.TraceID = ""
		srv, _ := otlpServer(t, untraced, types.TransferAllowed, nil, f)
		w := callOTLP(srv, claims, pb, nil, body)
		if r := dataOutRefusal(t, w); w.Code != http.StatusConflict || r.Reason != reasonOTLPRunUntraced || f.calls != 0 {
			t.Fatalf("%d %+v relay calls %d, want 409 %s and none", w.Code, r, f.calls, reasonOTLPRunUntraced)
		}
	})
	for _, rule := range []types.TransferRule{types.TransferReview, types.TransferBlocked} {
		t.Run("data_out "+string(rule), func(t *testing.T) {
			f := &fakeOTLPRelay{}
			srv, rec := otlpServer(t, run, rule, nil, f)
			w := callOTLP(srv, claims, pb, nil, body)
			r := dataOutRefusal(t, w)
			if w.Code != http.StatusForbidden || r.Reason != reasonDataOutBlocked || r.Error != otlpDataOutMsg || f.calls != 0 {
				t.Fatalf("%d %+v relay calls %d, want 403 %s and no relay call", w.Code, r, f.calls, reasonDataOutBlocked)
			}
			ev := findAudit(rec.snapshot(), run.ID, "run.data_out.deny", "denied")
			if ev == nil || ev.ActorType != types.ActorAgent || ev.Actor != claims.SPIFFEID ||
				!strings.Contains(string(ev.Data), `"path":"otlp_traces"`) || !strings.Contains(string(ev.Data), `"rule":"`+string(rule)+`"`) {
				t.Fatalf("audit row = %+v, want one agent run.data_out.deny with path otlp_traces and rule %s", ev, rule)
			}
		})
	}
	t.Run("data_out unreadable", func(t *testing.T) {
		f := &fakeOTLPRelay{}
		srv, _ := otlpServer(t, run, types.TransferAllowed, errors.New("audit store unavailable"), f)
		w := callOTLP(srv, claims, pb, nil, body)
		if r := dataOutRefusal(t, w); w.Code != http.StatusServiceUnavailable || r.Reason != reasonDataOutUnreadable || f.calls != 0 {
			t.Fatalf("%d %+v relay calls %d, want 503 %s and none", w.Code, r, f.calls, reasonDataOutUnreadable)
		}
	})
	for _, tc := range []struct {
		name, ctype, reason string
		hdr                 map[string]string
		body                []byte
		code                int
	}{
		{"json", "application/json", reasonOTLPExportType, nil, body, http.StatusUnsupportedMediaType},
		{"no type", "", reasonOTLPExportType, nil, body, http.StatusUnsupportedMediaType},
		{"gzip", pb, reasonOTLPExportEncoded, map[string]string{"Content-Encoding": "gzip"}, body, http.StatusUnsupportedMediaType},
		{"over 4 MiB", pb, reasonOTLPExportTooLarge, nil, make([]byte, 4<<20+1), http.StatusRequestEntityTooLarge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeOTLPRelay{}
			srv, _ := otlpServer(t, run, types.TransferAllowed, nil, f)
			w := callOTLP(srv, claims, tc.ctype, tc.hdr, tc.body)
			if r := dataOutRefusal(t, w); w.Code != tc.code || r.Reason != tc.reason || f.calls != 0 {
				t.Fatalf("%d %+v relay calls %d, want %d %s and none", w.Code, r, f.calls, tc.code, tc.reason)
			}
		})
	}
	t.Run("allowed reaches the relay with the token's run", func(t *testing.T) {
		f := &fakeOTLPRelay{}
		srv, _ := otlpServer(t, run, types.TransferAllowed, nil, f)
		w := callOTLP(srv, claims, "application/x-protobuf; charset=binary", map[string]string{"Content-Encoding": "identity"}, body)
		if w.Code != http.StatusOK || f.calls != 1 || f.run != run.ID || f.trace != otlpTestTrace || !bytes.Equal(f.body, body) {
			t.Fatalf("%d, relay calls %d run %s trace %q, want 200 and one call for the run's own trace", w.Code, f.calls, f.run, f.trace)
		}
	})
}

func TestInternalOTLP_ErrorMapping(t *testing.T) {
	run := otlpTracedRun()
	claims := otlpClaims(run.ID)
	for _, tc := range []struct {
		name       string
		err        error
		code       int
		reason     string
		retryAfter string
	}{
		{"invalid", fmt.Errorf("%w: too_many_links", ErrOTLPInvalid), 422, reasonOTLPExportInvalid, ""},
		{"other trace", ErrOTLPOtherTrace, 422, reasonOTLPExportOtherTrace, ""},
		{"holds secret", ErrOTLPHoldsSecret, 422, reasonOTLPExportHoldsSecret, ""},
		{"unchecked", ErrOTLPUnchecked, 503, reasonOTLPExportUnchecked, "5"},
		{"collector unavailable", ErrOTLPCollectorUnavailable, 503, reasonOTLPCollectorUnavailable, "5"},
		{"collector refused", ErrOTLPCollectorRefused, 422, reasonOTLPCollectorRefused, ""},
		{"anything else", errors.New("boom"), 503, reasonOTLPCollectorUnavailable, "5"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, _ := otlpServer(t, run, types.TransferAllowed, nil, &fakeOTLPRelay{err: tc.err})
			w := callOTLP(srv, claims, "application/x-protobuf", nil, []byte("x"))
			r := dataOutRefusal(t, w)
			if w.Code != tc.code || r.Reason != tc.reason || w.Header().Get("Retry-After") != tc.retryAfter {
				t.Fatalf("%d %q Retry-After %q, want %d %s %q", w.Code, r.Reason, w.Header().Get("Retry-After"), tc.code, tc.reason, tc.retryAfter)
			}
			if strings.Contains(w.Body.String(), "boom") {
				t.Errorf("an unmapped error's text reached the run: %s", w.Body.String())
			}
		})
	}
	t.Run("success", func(t *testing.T) {
		for _, tc := range []struct {
			note   string
			answer []byte
		}{{"", nil}, {"partial", []byte{0x0a, 0x04, 0x08, 0x03}}, {"warning", []byte{1, 2, 3}}, {"unread", []byte{4}}} {
			srv, _ := otlpServer(t, run, types.TransferAllowed, nil, &fakeOTLPRelay{answer: tc.answer, note: tc.note})
			w := callOTLP(srv, claims, "application/x-protobuf", nil, []byte("x"))
			if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "application/x-protobuf" ||
				w.Header().Get("X-Wardyn-OTLP-Answer") != tc.note || !bytes.Equal(w.Body.Bytes(), tc.answer) {
				t.Fatalf("note %q: %d %q note %q body %x", tc.note, w.Code, w.Header().Get("Content-Type"), w.Header().Get("X-Wardyn-OTLP-Answer"), w.Body.Bytes())
			}
		}
	})
}

func TestInternalOTLP_InvalidLabelOnly(t *testing.T) {
	run := otlpTracedRun()
	err := fmt.Errorf("%w: too_many_links", ErrOTLPInvalid)
	srv, _ := otlpServer(t, run, types.TransferAllowed, nil, &fakeOTLPRelay{err: err})
	w := callOTLP(srv, otlpClaims(run.ID), "application/x-protobuf", nil, []byte("x"))
	if r := dataOutRefusal(t, w); r.Error != "The export is not an OTLP trace export the relay accepts: too_many_links." {
		t.Fatalf("message = %q", r.Error)
	}
	// Text that is no fixed label never reaches the run.
	leak := fmt.Errorf("%w: span name SECRETNAME was %s", ErrOTLPInvalid, strings.Repeat("x", 40))
	srv, _ = otlpServer(t, run, types.TransferAllowed, nil, &fakeOTLPRelay{err: leak})
	w = callOTLP(srv, otlpClaims(run.ID), "application/x-protobuf", nil, []byte("x"))
	if r := dataOutRefusal(t, w); strings.Contains(r.Error, "SECRETNAME") || w.Code != http.StatusUnprocessableEntity || r.Reason != reasonOTLPExportInvalid {
		t.Fatalf("%d %+v: a non-label text reached the run", w.Code, r)
	}
}

// TestInternalOTLP_DataOutRaisedAfterDispatch_PG: a run dispatched with data_out allowed relays its spans, and the
// next export after its rule is raised to blocked is refused.
func TestInternalOTLP_DataOutRaisedAfterDispatch_PG(t *testing.T) {
	st := store.NewPG(throwawayPGPool(t))
	ctx := t.Context()
	run := newFinalizeRun()
	run.TraceID = otlpTestTrace
	run, err := st.CreateRun(ctx, run)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.RaiseRunDataOut(ctx, run.ID, types.TransferAllowed); err != nil {
		t.Fatal(err)
	}
	f := &fakeOTLPRelay{}
	cfg := baseTestConfig(newHarness(t), st)
	cfg.OTLPTraceRelay = f
	srv := New(cfg)
	claims := otlpClaims(run.ID)
	if w := callOTLP(srv, claims, "application/x-protobuf", nil, []byte("x")); w.Code != http.StatusOK || f.calls != 1 {
		t.Fatalf("before the raise: %d %s, relay calls %d", w.Code, w.Body.String(), f.calls)
	}
	if err := st.RaiseRunDataOut(ctx, run.ID, types.TransferBlocked); err != nil {
		t.Fatal(err)
	}
	w := callOTLP(srv, claims, "application/x-protobuf", nil, []byte("x"))
	if r := dataOutRefusal(t, w); w.Code != http.StatusForbidden || r.Reason != reasonDataOutBlocked || f.calls != 1 {
		t.Fatalf("after the raise: %d %+v, relay calls %d, want 403 and no second call", w.Code, r, f.calls)
	}
}
