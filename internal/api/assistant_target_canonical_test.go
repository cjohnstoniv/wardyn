// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// A session stores the target's key and the draft-mark lookup compares the canonical form, so every uuid form the
// parser accepts resolves to the canonical key.
func TestAssistantResolveTargetStoresTheCanonicalID(t *testing.T) {
	site, _ := assistantTwoProviders()
	f := newAssistantFake(site)
	srv, _ := assistantSessionServer(t, f)
	person := "sub-canonical"
	id := f.seedRun(t, person)
	canon := id.String()
	for _, c := range []struct{ name, in string }{
		{"canonical stays unchanged", canon},
		{"upper case", strings.ToUpper(canon)},
		{"braced", "{" + canon + "}"},
		{"urn", "urn:uuid:" + canon},
		{"undashed", strings.ReplaceAll(canon, "-", "")},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := httptest.NewRequest("POST", "/", nil)
			out, ref := srv.assistantResolveTarget(r, types.AssistantTarget{Kind: types.AssistantTargetRun, ID: c.in}, assistantSnapshot{Principal: person})
			if ref != nil {
				t.Fatalf("resolve %q refused: %+v", c.in, ref)
			}
			if got := out.key(); got != canon {
				t.Errorf("key() = %q, want %q", got, canon)
			}
		})
	}
}

// The start stores the canonical key and the audit row names the same key, whatever uuid form the person's request
// carried. The start takes the warm-reuse path: the person has a live session on a live run.
func TestAssistantSessionStartStoresTheCanonicalTargetKey(t *testing.T) {
	for _, c := range []struct {
		name string
		form func(string) string
	}{
		{"upper case", strings.ToUpper},
		{"braced", func(id string) string { return "{" + id + "}" }},
	} {
		t.Run(c.name, func(t *testing.T) {
			site, bind := assistantTwoProviders()
			f := newAssistantFake(site)
			tmpl := uuid.New()
			f.templates = []types.RunTemplate{{ID: tmpl, Name: "deploy", Description: "ships the app"}}
			srv, h := assistantSessionServer(t, f)
			person := "sub-canonical-start-" + uuid.NewString()
			cookie := ssoSession(t, person, person+"@corp.example", oidc.RoleUser)
			body := `{"purpose":"compose","target":{"kind":"template","id":"` + c.form(tmpl.String()) + `"}`
			w := doSSO(t, srv, http.MethodPost, "/api/v1/assistant/preview", cookie, body+`}`)
			var preview types.AssistantPreview
			if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &preview) != nil {
				t.Fatalf("preview = %d %s", w.Code, w.Body)
			}
			run := f.seedRun(t, person)
			f.seed(assistantLiveSession(person, &run, bind))

			w = doSSO(t, srv, http.MethodPost, "/api/v1/assistant/sessions", cookie, body+`,"preview_digest":"`+preview.Digest+`"}`)
			var created assistantSessionView
			if w.Code != http.StatusCreated || json.Unmarshal(w.Body.Bytes(), &created) != nil {
				t.Fatalf("create = %d %s, want 201", w.Code, w.Body)
			}
			if got := f.session(created.ID).TargetKey; got != tmpl.String() {
				t.Errorf("stored target key = %q, want %q", got, tmpl)
			}
			var audited []string
			for _, ev := range h.audit.snapshot() {
				if ev.Action != assistantSessionStartAction {
					continue
				}
				var d struct {
					TargetKey string `json:"target_key"`
				}
				if err := json.Unmarshal(ev.Data, &d); err != nil {
					t.Fatalf("audit data %s: %v", ev.Data, err)
				}
				audited = append(audited, d.TargetKey)
			}
			if len(audited) != 1 || audited[0] != tmpl.String() {
				t.Errorf("start audit target keys = %q, want [%q]", audited, tmpl)
			}
		})
	}
}
