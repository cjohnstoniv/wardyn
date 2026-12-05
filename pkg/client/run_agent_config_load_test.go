// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package client_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/pkg/client"
)

func TestGetRunAgentConfigLoad_ReadsEachDrive(t *testing.T) {
	id := uuid.New()
	body := map[string]any{"id": id, "agent_config_load": []any{
		map[string]any{"path": "/home/agent/drive", "state": "loaded", "installed": 4, "kept": 1, "skipped": 0, "failed": 0},
		map[string]any{"path": "/home/agent/drives/old-notes", "state": "refused", "reason": "link", "installed": 0, "kept": 0, "skipped": 0, "failed": 0},
	}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method+" "+r.URL.Path != "GET /api/v1/runs/"+id.String() {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		writeJSON(w, http.StatusOK, body)
	}))
	t.Cleanup(srv.Close)
	got, err := newTestClient(srv).GetRunAgentConfigLoad(context.Background(), id)
	want := []client.RunAgentConfigLoad{
		{Path: "/home/agent/drive", State: "loaded", Installed: 4, Kept: 1},
		{Path: "/home/agent/drives/old-notes", State: "refused", Reason: "link"},
	}
	if err != nil || len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("agent config load = %+v, %v; want %+v", got, err, want)
	}
	delete(body, "agent_config_load")
	if got, err := newTestClient(srv).GetRunAgentConfigLoad(context.Background(), id); err != nil || got != nil {
		t.Fatalf("a run that asked for none = %+v, %v, want nil", got, err)
	}
}
