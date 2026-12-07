// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package notify_test

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// TestWorker_ATokenRefusalEndsDeadWithItsClass: a teams channel with entra whose token endpoint refuses the
// client ends dead on the first attempt, with the class in last_error and in one approval.notify.failed row, and
// the trigger is never contacted.
func TestWorker_ATokenRefusalEndsDeadWithItsClass(t *testing.T) {
	const secret = "fake-secret-value-for-test"
	var triggerCalls atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/00000000-0000-4000-8000-000000000001/oauth2/v2.0/token", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"invalid_client","error_description":"details that stay out"}`))
	})
	mux.HandleFunc("/trigger", func(http.ResponseWriter, *http.Request) { triggerCalls.Add(1) })
	srv := httptest.NewTLSServer(mux)
	defer srv.Close()
	h := newHarness(t, `{"id":"hook","type":"teams","url":`+strconv.Quote(srv.URL+"/trigger")+`,"entra":{"tenant_id":"00000000-0000-4000-8000-000000000001",`+
		`"client_id":"00000000-0000-4000-8000-000000000002","client_secret":"`+secret+`","authority":`+strconv.Quote(srv.URL)+`}}`)
	a := h.raise(t, h.run(t), `{"host":"x.example"}`, "")
	h.makeDue(t, a.ID)
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	_, err := h.worker(srv.Client(), nil).Tick(context.Background())
	slog.SetDefault(old)
	if err != nil {
		t.Fatal(err)
	}
	if out := logs.String(); !strings.Contains(out, "delivery did not succeed") || !strings.Contains(out, "error=token_error:invalid_client") || strings.Contains(out, secret) {
		t.Fatalf("slog output = %q, want the failure line with the class and without the secret", out)
	}
	if r := h.row(t, a.ID); r.State != "dead" || r.LastError != "token_error:invalid_client" {
		t.Fatalf("row = %+v, want dead/token_error:invalid_client", r)
	}
	if n := triggerCalls.Load(); n != 0 {
		t.Fatalf("the trigger was contacted %d times, want 0", n)
	}
	evs := h.rec.byAction("approval.notify.failed")
	if len(evs) != 1 {
		t.Fatalf("%d approval.notify.failed rows, want 1", len(evs))
	}
	var data map[string]any
	if err := json.Unmarshal(evs[0].Data, &data); err != nil {
		t.Fatal(err)
	}
	if data["error"] != "token_error:invalid_client" || data["channel"] != "hook" {
		t.Fatalf("audit data = %v", data)
	}
	if evs[0].ActorType != types.ActorSystem || strings.Contains(string(evs[0].Data), secret) {
		t.Fatalf("audit row = %+v, want a system actor and no secret", evs[0])
	}
	if n := h.committedFailedRows(t, a.ID); n != 1 {
		t.Fatalf("%d committed rows, want 1", n)
	}
}
