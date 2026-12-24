// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package client_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/cjohnstoniv/wardyn/pkg/client"
)

func TestAssistantTools_WireShape(t *testing.T) {
	var gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		checkAuth(t, r)
		if r.Method != http.MethodGet || r.URL.Path != "/api/v1/assistant/tools" {
			t.Errorf("request = %s %s", r.Method, r.URL.Path)
		}
		gotQuery = r.URL.RawQuery
		writeJSON(w, http.StatusOK, []map[string]string{{"name": "read"}})
	}))
	defer srv.Close()
	c, ctx := newTestClient(srv), context.Background()

	out, err := c.AssistantTools(ctx, "review")
	if err != nil || string(out) != `[{"name":"read"}]` {
		t.Fatalf("AssistantTools = %s, %v", out, err)
	}
	if gotQuery != "purpose=review" {
		t.Errorf("query = %q, want purpose=review", gotQuery)
	}
	if _, err := c.AssistantTools(ctx, ""); err != nil || gotQuery != "" {
		t.Errorf("no purpose: err %v, query %q, want none", err, gotQuery)
	}
}

func TestAssistantCall_WireShape(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		checkAuth(t, r)
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/assistant/tools/narrowing_check" {
			t.Errorf("request = %s %s", r.Method, r.URL.Path)
		}
		var body struct {
			Purpose string                     `json:"purpose"`
			Target  map[string]string          `json:"target"`
			Args    map[string]json.RawMessage `json:"args"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("body not JSON: %v", err)
		}
		if body.Purpose != "compose" || body.Target["kind"] != "run" || body.Target["id"] != "new" || body.Args["target_kind"] == nil {
			t.Errorf("body = %+v", body)
		}
		writeJSON(w, http.StatusOK, map[string]bool{"valid": true})
	}))
	defer srv.Close()
	c := newTestClient(srv)

	out, err := c.AssistantCall(context.Background(), "narrowing_check", "compose",
		client.AssistantTarget{Kind: "run", ID: "new"}, json.RawMessage(`{"target_kind":"run"}`))
	if err != nil || string(out) != `{"valid":true}` {
		t.Fatalf("AssistantCall = %s, %v", out, err)
	}
}

// PutSiteConfigResult sends no assistant block, and reports one that is not the stored one, whatever its order.
func TestPutSiteConfigResultLeavesTheAssistantBlockOut(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if raw, err := io.ReadAll(r.Body); err != nil || strings.Contains(string(raw), "assistant") {
			t.Errorf("body = %s, %v; want no assistant block", raw, err)
		}
		_, _ = w.Write([]byte(`{"assistant":{"compose":true,"never_sent_kinds":["a","b"],"providers":[]}}`))
	}))
	defer srv.Close()
	for _, tc := range []struct {
		block *types.AssistantSettings
		want  bool
	}{
		{nil, false},
		{&types.AssistantSettings{Compose: true, NeverSentKinds: []string{"b", "a"}}, false},
		{&types.AssistantSettings{Compose: true}, true},
	} {
		res, err := newTestClient(srv).PutSiteConfigResult(context.Background(), types.SiteConfig{Assistant: tc.block})
		if err != nil || res.AssistantIgnored != tc.want {
			t.Errorf("block %+v: ignored = %v, %v; want %v", tc.block, res.AssistantIgnored, err, tc.want)
		}
	}
}
