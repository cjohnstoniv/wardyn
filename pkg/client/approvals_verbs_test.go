// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package client_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/pkg/client"
)

func TestApprovalVerbs_PathsAndBodies(t *testing.T) {
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		got = r.Method + " " + r.URL.Path + " " + strings.TrimSpace(string(body))
		_, _ = w.Write([]byte(`{"kind":"human_takeover","surface":"desktop","app":"novnc"}`))
	}))
	t.Cleanup(srv.Close)
	c := &client.Client{BaseURL: srv.URL, Token: "tok"}
	ctx, id := context.Background(), uuid.New()
	base := "POST /api/v1/approvals/" + id.String()

	for _, tc := range []struct {
		name string
		call func() (client.ApprovalRequest, error)
		want string
	}{
		{"take over", func() (client.ApprovalRequest, error) {
			res, err := c.TakeOverApproval(ctx, id)
			if res.Surface != "desktop" || res.App != "novnc" {
				t.Errorf("take over: surface %q app %q", res.Surface, res.App)
			}
			return res.ApprovalRequest, err
		}, base + "/take-over "},
		{"hand back", func() (client.ApprovalRequest, error) {
			res, err := c.HandBackApproval(ctx, id)
			return res.ApprovalRequest, err
		}, base + "/hand-back "},
		{"decline", func() (client.ApprovalRequest, error) { return c.DeclineTakeover(ctx, id) }, base + "/decline "},
		{"close stale", func() (client.ApprovalRequest, error) { return c.CloseStaleApproval(ctx, id, "old") },
			base + `/close-stale {"reason":"old"}`},
	} {
		ap, err := tc.call()
		if err != nil || ap.Kind != client.ApprovalHumanTakeover {
			t.Errorf("%s: kind %q, err %v", tc.name, ap.Kind, err)
		}
		if got != tc.want {
			t.Errorf("%s: sent %q, want %q", tc.name, got, tc.want)
		}
	}
}
