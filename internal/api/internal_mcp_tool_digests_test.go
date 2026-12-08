// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

const toolDigestsDoor = "/api/v1/internal/mcp/tool-digests"

// digestRecorder is a store that keeps first-seen digests in memory, by run and server.
type digestRecorder struct {
	store.Store
	mu    sync.Mutex
	runs  []uuid.UUID
	asked [][]store.MCPToolDigest
	first map[string]string
	err   error
}

// GetRun answers a running run, which is what the door's liveness check reads.
func (d *digestRecorder) GetRun(_ context.Context, id uuid.UUID) (types.AgentRun, error) {
	return types.AgentRun{ID: id, State: types.RunRunning}, nil
}

func (d *digestRecorder) RecordRunMCPToolDigests(_ context.Context, runID uuid.UUID, server string, seen []store.MCPToolDigest) (map[string]string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.err != nil {
		return nil, d.err
	}
	d.runs = append(d.runs, runID)
	d.asked = append(d.asked, seen)
	out := map[string]string{}
	for _, t := range seen {
		k := runID.String() + "/" + server + "/" + t.NameSHA256
		if _, ok := d.first[k]; !ok {
			d.first[k] = t.Digest
		}
		out[t.NameSHA256] = d.first[k]
	}
	return out, nil
}

func toolDigestsBody(server string, tools ...[2]string) string {
	rows := make([]string, 0, len(tools))
	for _, t := range tools {
		rows = append(rows, `{"name_sha256":"`+t[0]+`","digest":"`+t[1]+`"}`)
	}
	return `{"server":"` + server + `","tools":[` + strings.Join(rows, ",") + `]}`
}

func hex64(c string) string { return strings.Repeat(c, 64) }

type toolDigestsAnswerBody struct {
	Tools []struct {
		NameSHA256 string `json:"name_sha256"`
		First      string `json:"first"`
	} `json:"tools"`
}

func TestInternalMCPToolDigestsRoute(t *testing.T) {
	h := newHarness(t)
	rec := &digestRecorder{Store: h.srv.cfg.Store, first: map[string]string{}}
	h.srv.cfg.Store = rec
	runID := uuid.New()
	tok := h.mintRunToken(t, runID)

	post := func(body string) (int, toolDigestsAnswerBody, string) {
		w := do(t, h.srv, http.MethodPost, toolDigestsDoor, tok, body)
		var a toolDigestsAnswerBody
		if w.Code == http.StatusOK {
			if err := json.Unmarshal(w.Body.Bytes(), &a); err != nil {
				t.Fatalf("decode %q: %v", w.Body.String(), err)
			}
		}
		return w.Code, a, w.Body.String()
	}

	// The answer is the stored first digest, and the run is the token's.
	code, a, body := post(toolDigestsBody("files", [2]string{hex64("a"), "sha256:" + hex64("1")}))
	if code != http.StatusOK || len(a.Tools) != 1 || a.Tools[0].First != "sha256:"+hex64("1") {
		t.Fatalf("first post = %d %s, want 200 with its own digest", code, body)
	}
	code, a, body = post(toolDigestsBody("files", [2]string{hex64("a"), "sha256:" + hex64("2")}))
	if code != http.StatusOK || len(a.Tools) != 1 || a.Tools[0].First != "sha256:"+hex64("1") {
		t.Fatalf("second post = %d %s, want the first digest", code, body)
	}
	for _, r := range rec.runs {
		if r != runID {
			t.Errorf("recorded for run %s, want the token's %s", r, runID)
		}
	}

	// A repeated name_sha256 is answered as its first occurrence, once, and is not a 400.
	rec.asked = nil
	code, a, body = post(toolDigestsBody("docs",
		[2]string{hex64("b"), "sha256:" + hex64("3")}, [2]string{hex64("b"), "sha256:" + hex64("4")}))
	if code != http.StatusOK || len(a.Tools) != 1 || a.Tools[0].First != "sha256:"+hex64("3") {
		t.Fatalf("repeated name = %d %s, want one answer, the first entry's", code, body)
	}
	if len(rec.asked) != 1 || len(rec.asked[0]) != 1 {
		t.Errorf("the store was asked %v, want one name once", rec.asked)
	}

	good := [2]string{hex64("c"), "sha256:" + hex64("5")}
	many := make([][2]string, 0, 513)
	for i := range 513 {
		many = append(many, [2]string{strings.Repeat("0", 64-len(hexN(i))) + hexN(i), good[1]})
	}
	for name, b := range map[string]string{
		"bad server key":       toolDigestsBody("Files", good),
		"empty server key":     toolDigestsBody("", good),
		"bad digest":           toolDigestsBody("files", [2]string{good[0], "sha256:xyz"}),
		"digest without form":  toolDigestsBody("files", [2]string{good[0], hex64("5")}),
		"upper-case name hash": toolDigestsBody("files", [2]string{strings.ToUpper(hex64("c")), good[1]}),
		"short name hash":      toolDigestsBody("files", [2]string{"abc", good[1]}),
		"zero tools":           `{"server":"files","tools":[]}`,
		"513 tools":            toolDigestsBody("files", many...),
		"unknown field":        `{"server":"files","run_id":"` + runID.String() + `","tools":[]}`,
		"not json":             `{"server":`,
	} {
		if code, _, body := post(b); code != http.StatusBadRequest || !strings.Contains(body, reasonInvalidRequestBody) {
			t.Errorf("%s = %d %s, want 400 %s", name, code, body, reasonInvalidRequestBody)
		}
	}

	// 512 tools is the most one post may name.
	if code, _, body := post(toolDigestsBody("files", many[:512]...)); code != http.StatusOK {
		t.Errorf("512 tools = %d %s, want 200", code, body)
	}
}

func hexN(n int) string {
	const digits = "0123456789abcdef"
	if n == 0 {
		return "0"
	}
	var b []byte
	for ; n > 0; n /= 16 {
		b = append([]byte{digits[n%16]}, b...)
	}
	return string(b)
}

func TestInternalMCPToolDigestsWithoutAStore(t *testing.T) {
	h := newHarness(t)
	tok := h.mintRunToken(t, uuid.New())
	w := do(t, h.srv, http.MethodPost, toolDigestsDoor, tok, toolDigestsBody("files", [2]string{hex64("a"), "sha256:" + hex64("1")}))
	if w.Code != http.StatusServiceUnavailable || reasonOf(t, w) != "internal_mcp_tool_digests_unavailable" {
		t.Fatalf("no digest store = %d %s, want 503 internal_mcp_tool_digests_unavailable", w.Code, w.Body.String())
	}
}

func TestInternalMCPToolDigestsStoreErrorIsAServerError(t *testing.T) {
	h := newHarness(t)
	h.srv.cfg.Store = &digestRecorder{Store: h.srv.cfg.Store, first: map[string]string{}, err: context.DeadlineExceeded}
	tok := h.mintRunToken(t, uuid.New())
	w := do(t, h.srv, http.MethodPost, toolDigestsDoor, tok, toolDigestsBody("files", [2]string{hex64("a"), "sha256:" + hex64("1")}))
	if w.Code < 500 {
		t.Fatalf("store error = %d %s, want a 5xx", w.Code, w.Body.String())
	}
}

func TestInternalMCPToolDigestsRunFullIsABadRequest(t *testing.T) {
	h := newHarness(t)
	h.srv.cfg.Store = &digestRecorder{Store: h.srv.cfg.Store, first: map[string]string{}, err: store.ErrRunMCPToolDigestsFull}
	tok := h.mintRunToken(t, uuid.New())
	w := do(t, h.srv, http.MethodPost, toolDigestsDoor, tok, toolDigestsBody("files", [2]string{hex64("a"), "sha256:" + hex64("1")}))
	if w.Code != http.StatusBadRequest || reasonOf(t, w) != "invalid_request_body" {
		t.Fatalf("a run holding the most digests = %d %s, want 400 invalid_request_body", w.Code, w.Body.String())
	}
}
