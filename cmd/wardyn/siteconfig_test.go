// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// applyServer answers PUT /site-config with whatever body it received, and
// records it so a test can assert what actually went on the wire.
func applyServer(t *testing.T, got *types.SiteConfig) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut && r.URL.Path == "/api/v1/site-config" {
			_ = json.NewDecoder(r.Body).Decode(got)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(got)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// runSiteConfigSet writes doc to a temp file, runs `site-config set` on it,
// and returns stdout, stderr and the command error.
func runSiteConfigSet(t *testing.T, url, doc string) (string, string, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "corp-baseline.json")
	if err := os.WriteFile(path, []byte(doc), 0o600); err != nil {
		t.Fatalf("write doc: %v", err)
	}
	root := rootCmd()
	root.SetArgs([]string{"site-config", "set", path, "--url", url, "--token", "tok"})
	stdout, stderr := &strings.Builder{}, &strings.Builder{}
	root.SetOut(stdout)
	root.SetErr(stderr)
	err := root.Execute()
	return stdout.String(), stderr.String(), err
}

// TestSiteConfigSet_RejectsUnknownField: `set` REPLACES the whole document,
// so a typo'd key dropped by a non-strict decode is not a no-op — the field the
// operator meant to set is absent from the re-marshaled body and the real
// setting is DELETED server-side. The server's own decodeStrict can never catch
// it, because the CLI already dropped the field before re-encoding.
func TestSiteConfigSet_RejectsUnknownField(t *testing.T) {
	var got types.SiteConfig
	srv := applyServer(t, &got)

	// "upstream_proxy_ur1" — one transposed character away from the real key.
	_, _, err := runSiteConfigSet(t, srv.URL, `{"upstream_proxy_ur1":"http://proxy.corp:3128"}`)
	if err == nil {
		t.Fatalf("apply accepted an unknown field and PUT %+v — a typo'd key must fail here, not silently wipe the setting", got)
	}
	if !strings.Contains(err.Error(), "upstream_proxy_ur1") {
		t.Errorf("error = %v, want it to name the unknown field", err)
	}
}

// TestSiteConfigSet_RefusesArtifactOverrides: artifact_overrides is no longer a
// SiteConfig field, so the strict decode refuses a document that still carries
// it, naming the key, before any request reaches the server.
func TestSiteConfigSet_RefusesArtifactOverrides(t *testing.T) {
	var got types.SiteConfig
	srv := applyServer(t, &got)

	_, _, err := runSiteConfigSet(t, srv.URL,
		`{"artifact_overrides":{"npm":{"base_url":"https://nexus.corp/npm"}}}`)
	if err == nil {
		t.Fatalf("apply accepted a legacy artifact_overrides document and PUT %+v", got)
	}
	if !strings.Contains(err.Error(), "artifact_overrides") {
		t.Errorf("error = %v, want it to name artifact_overrides", err)
	}
	if !reflect.DeepEqual(got, types.SiteConfig{}) {
		t.Errorf("server received %+v, want nothing", got)
	}
}

// TestSiteConfigSet_WarnsIntegrationsNotRestored: PutSiteConfig strips
// Integrations before the request (the server 400s on a non-empty one and
// carries the STORED rows forward instead), so a captured document's
// integrations are neither sent nor restored. Silence there reads as a
// successful restore of something that was never restored.
func TestSiteConfigSet_WarnsIntegrationsNotRestored(t *testing.T) {
	var got types.SiteConfig
	srv := applyServer(t, &got)

	_, stderr, err := runSiteConfigSet(t, srv.URL,
		`{"integrations":[{"id":"11111111-1111-1111-1111-111111111111","kind":"anthropic","name":"prod"}]}`)
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if len(got.Integrations) != 0 {
		t.Errorf("integrations reached the server (%+v); PutSiteConfig must strip them", got.Integrations)
	}
	if !strings.Contains(stderr, "integration") {
		t.Errorf("stderr = %q, want a warning that the file's integrations were not applied", stderr)
	}
}

// TestSiteConfigSet_ForwardsTheOnboardingMark is the CLI half of the
// round-trip contract internal/api's TestPutSiteConfig_GetBodyRoundTripsVerbatim
// pins on the server: `wardyn site-config get > corp-baseline.json` emits
// onboarding_completed_at on any install whose operator finished the Getting
// Started funnel, and `set` forwards that document VERBATIM — no client-side
// strip stands between the operator's file and the handler. That is why the
// server must not 400 it: the tolerance belongs in the one place
// every consumer routes through, and a strip added here instead would silently
// re-break the hand-rolled curl and the MDM-delivered
// /etc/wardyn/site-config.json, which no client of ours touches.
//
// Unlike the server-side pin this one is green at the RC too — deliberately:
// its job is to fail if someone later "fixes" the same footgun client-side, the
// way Integrations is stripped ten lines above in PutSiteConfig.
func TestSiteConfigSet_ForwardsTheOnboardingMark(t *testing.T) {
	var got types.SiteConfig
	srv := applyServer(t, &got)

	captured := `{"scm_hosts":["gitlab.corp"],"onboarding_completed_at":"2026-08-30T12:00:00Z"}`
	if _, _, err := runSiteConfigSet(t, srv.URL, captured); err != nil {
		t.Fatalf("apply of a captured document: %v", err)
	}
	if got.OnboardingCompletedAt == nil {
		t.Fatalf("server received %+v, want onboarding_completed_at forwarded verbatim", got)
	}
	if want := time.Date(2026, 8, 30, 12, 0, 0, 0, time.UTC); !got.OnboardingCompletedAt.Equal(want) {
		t.Errorf("server received onboarding_completed_at = %v, want %v", got.OnboardingCompletedAt, want)
	}
}

// TestSiteConfigSet_WarnsTheOnboardingMarkWasNotApplied is the CLI half of the
// signal that REPLACED the 400 (R3 fix-up): onboarding_completed_at is
// server-owned, so a captured document's copy is dropped on the write. The
// server says so with onboarding_completed_at_ignored, and `set` must print
// that the way it prints the integrations warning ten lines above — this file is
// exactly the one an operator applies after a reset, or an MDM re-applies on
// every boot, when the mark it carries is another install's. Silence here reads
// as a restore that happened; a 400 here broke the recovery flow outright.
func TestSiteConfigSet_WarnsTheOnboardingMarkWasNotApplied(t *testing.T) {
	captured := `{"scm_hosts":["gitlab.corp"],"onboarding_completed_at":"2026-08-30T12:00:00Z"}`

	// The shape the server answers when the body named a mark it did not keep:
	// the write succeeded, the install's OWN mark came back, and the drop is
	// reported beside it.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut || r.URL.Path != "/api/v1/site-config" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"scm_hosts":["gitlab.corp"],` +
			`"onboarding_completed_at":"2026-09-01T09:00:00Z","onboarding_completed_at_ignored":true}`))
	}))
	t.Cleanup(srv.Close)

	_, stderr, err := runSiteConfigSet(t, srv.URL, captured)
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if !strings.Contains(stderr, "onboarding_completed_at") {
		t.Errorf("stderr = %q, want a warning that the file's onboarding_completed_at was not applied", stderr)
	}

	// And the ordinary case stays quiet: a server that reports no drop (an exact
	// echo, or a build that predates the signal) must print no warning at all.
	var got types.SiteConfig
	_, quiet, err := runSiteConfigSet(t, applyServer(t, &got).URL, captured)
	if err != nil {
		t.Fatalf("apply against an echoing server: %v", err)
	}
	if strings.Contains(quiet, "onboarding_completed_at") {
		t.Errorf("stderr = %q, want silence when the server reports no dropped mark", quiet)
	}
}

// TestSiteConfigSet_NotesFieldsAnOlderClientCannotName: the server
// carries forward a stored value for any key the request body did not MENTION
// (carryForwardUnnamedSiteConfigFields, internal/api/site_config.go), which
// closes the silent erase for every client — but an operator applying a
// document captured before those keys existed has no way to learn that from
// this CLI alone. `set` says so, once, only for the keys the FILE actually
// omits, and only after PutSiteConfig has succeeded.
func TestSiteConfigSet_NotesFieldsAnOlderClientCannotName(t *testing.T) {
	var got types.SiteConfig
	srv := applyServer(t, &got)

	_, stderr, err := runSiteConfigSet(t, srv.URL, `{"scm_hosts":["gitlab.corp"]}`)
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	for _, want := range []string{"upstream_proxy_no_proxy", "internal_hosts", "workspace_providers", "agent_providers"} {
		if !strings.Contains(stderr, want) {
			t.Errorf("stderr = %q, want it to name %q as a field left as-is when this file omits it", stderr, want)
		}
	}
}

// TestSiteConfigSet_NotesOnlyFieldsTheFileOmits: a block the file mentions as
// {} IS sent (the server clears it), so the omitted note must not name it. An
// empty LIST is a different case, covered by the --clear tests below.
func TestSiteConfigSet_NotesOnlyFieldsTheFileOmits(t *testing.T) {
	var got types.SiteConfig
	srv := applyServer(t, &got)

	_, stderr, err := runSiteConfigSet(t, srv.URL, `{"scm_hosts":["gitlab.corp"],"workspace_providers":{}}`)
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if strings.Contains(stderr, "workspace_providers") {
		t.Errorf("stderr = %q, want it to NOT name a field this file explicitly mentioned", stderr)
	}
	for _, want := range []string{"upstream_proxy_no_proxy", "agent_providers"} {
		if !strings.Contains(stderr, want) {
			t.Errorf("stderr = %q, want it to still name %q, which this file omits", stderr, want)
		}
	}
}

// rawBodyServer records the PUT body exactly as it crossed the wire.
func rawBodyServer(t *testing.T, body *[]byte) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut && r.URL.Path == "/api/v1/site-config" {
			*body, _ = io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func runSiteConfigSetArgs(t *testing.T, url, doc string, extra ...string) (string, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "doc.json")
	if err := os.WriteFile(path, []byte(doc), 0o600); err != nil {
		t.Fatalf("write doc: %v", err)
	}
	root := rootCmd()
	root.SetArgs(append([]string{"site-config", "set", path, "--url", url, "--token", "tok"}, extra...))
	stderr := &strings.Builder{}
	root.SetOut(&strings.Builder{})
	root.SetErr(stderr)
	err := root.Execute()
	return stderr.String(), err
}

// TestSiteConfigSet_ClearNamesTheKeyOnTheWire: an empty list in the file never
// reaches the wire (omitempty), so the server keeps the stored one; --clear is
// the explicit form that names the key with its empty value.
func TestSiteConfigSet_ClearNamesTheKeyOnTheWire(t *testing.T) {
	var body []byte
	srv := rawBodyServer(t, &body)

	stderr, err := runSiteConfigSetArgs(t, srv.URL, `{"internal_hosts":[],"sign_in_help_text":"","scm_hosts":["gitlab.corp"]}`,
		"--clear", "internal_hosts,sign_in_help_text,upstream_proxy_no_proxy")
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	var wire map[string]json.RawMessage
	if err := json.Unmarshal(body, &wire); err != nil {
		t.Fatalf("wire body %q: %v", body, err)
	}
	for k, want := range map[string]string{"internal_hosts": "[]", "sign_in_help_text": `""`, "upstream_proxy_no_proxy": "[]"} {
		if string(wire[k]) != want {
			t.Errorf("wire[%s] = %q, want %s (body %s)", k, wire[k], want, body)
		}
	}
	if _, ok := wire["sign_in_help_url"]; ok {
		t.Errorf("sign_in_help_url was not cleared but is on the wire: %s", body)
	}
	if strings.Contains(stderr, "internal_hosts") {
		t.Errorf("stderr = %q, want no note for a field --clear handled", stderr)
	}
}

// TestSiteConfigSet_EmptyListWithoutClearStaysUnsentAndSaysSo pins the old
// form unchanged (the key is still absent from the wire) and the new note.
func TestSiteConfigSet_EmptyListWithoutClearStaysUnsentAndSaysSo(t *testing.T) {
	var body []byte
	srv := rawBodyServer(t, &body)

	stderr, err := runSiteConfigSetArgs(t, srv.URL, `{"internal_hosts":[],"scm_hosts":["gitlab.corp"]}`)
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if strings.Contains(string(body), "internal_hosts") {
		t.Errorf("wire body = %s, want internal_hosts absent without --clear", body)
	}
	if !strings.Contains(stderr, "internal_hosts empty") || !strings.Contains(stderr, "--clear") {
		t.Errorf("stderr = %q, want a note that the empty list was not sent and --clear clears it", stderr)
	}
}

// TestSiteConfigSet_EmptyListSpellings pins that `[ ]` and a multi-line empty
// list are the empty list, not a value: same note without --clear, no conflict
// with --clear.
func TestSiteConfigSet_EmptyListSpellings(t *testing.T) {
	for _, field := range []string{"internal_hosts", "upstream_proxy_no_proxy"} {
		for name, empty := range map[string]string{"compact": "[]", "spaced": "[ ]", "multiline": "[\n\n  ]"} {
			t.Run(field+"/"+name, func(t *testing.T) {
				var body []byte
				srv := rawBodyServer(t, &body)
				doc := `{"` + field + `":` + empty + `}`

				stderr, err := runSiteConfigSetArgs(t, srv.URL, doc)
				if err != nil {
					t.Fatalf("apply without --clear: %v", err)
				}
				if strings.Contains(string(body), field) {
					t.Errorf("wire body = %s, want %s absent without --clear", body, field)
				}
				if !strings.Contains(stderr, field+" empty") {
					t.Errorf("stderr = %q, want the empty-not-sent note naming %s", stderr, field)
				}

				body = nil
				stderr, err = runSiteConfigSetArgs(t, srv.URL, doc, "--clear", field)
				if err != nil {
					t.Fatalf("apply with --clear: %v", err)
				}
				var wire map[string]json.RawMessage
				if err := json.Unmarshal(body, &wire); err != nil {
					t.Fatalf("wire body %q: %v", body, err)
				}
				if string(wire[field]) != "[]" {
					t.Errorf("wire[%s] = %q, want [] (body %s)", field, wire[field], body)
				}
				if strings.Contains(stderr, field) {
					t.Errorf("stderr = %q, want no note for a field --clear handled", stderr)
				}
			})
		}
	}
}

func TestSiteConfigSet_ClearRefusesUnknownFieldAndConflictingValue(t *testing.T) {
	var body []byte
	srv := rawBodyServer(t, &body)

	if _, err := runSiteConfigSetArgs(t, srv.URL, `{}`, "--clear", "scm_hosts"); err == nil || !strings.Contains(err.Error(), "not a clearable field") {
		t.Errorf("unknown --clear field err = %v, want not a clearable field", err)
	}
	if _, err := runSiteConfigSetArgs(t, srv.URL, `{"internal_hosts":[{"host_suffix":"corp.example"}]}`, "--clear", "internal_hosts"); err == nil || !strings.Contains(err.Error(), "conflicts") {
		t.Errorf("conflicting --clear err = %v, want conflicts", err)
	}
	if body != nil {
		t.Errorf("a refused invocation sent a request: %s", body)
	}
}

// TestSiteConfigSet_NotesANullBlockAsCarriedForward is V1 lens A's LOW: a
// `null` block is not a clear, it is a CARRY-FORWARD. These fields are pointers
// with `omitempty`, so `set` strict-decodes `null` into nil and re-marshals the
// document WITHOUT the key — the server sees an absent key and keeps the stored
// block. Reporting `null` as "mentioned" printed nothing and let an operator
// believe they had deleted a provider policy they had in fact preserved.
// (`{}` is the clear form; the test above pins that it earns no note.)
func TestSiteConfigSet_NotesANullBlockAsCarriedForward(t *testing.T) {
	var got types.SiteConfig
	srv := applyServer(t, &got)

	_, stderr, err := runSiteConfigSet(t, srv.URL,
		`{"scm_hosts":["gitlab.corp"],"workspace_providers":null,"agent_providers":null,"internal_hosts":[]}`)
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	for _, want := range []string{"workspace_providers", "agent_providers"} {
		if !strings.Contains(stderr, want) {
			t.Errorf("stderr = %q, want it to name %q — a null block is carried forward, not cleared", stderr, want)
		}
	}
	// …and the sibling written as [] is not an omission: the omitted-fields
	// note must not list it. (It earns the separate "empty, not sent" note.)
	for _, line := range strings.Split(stderr, "\n") {
		if strings.Contains(line, "omits") && strings.Contains(line, "internal_hosts") {
			t.Errorf("omitted-fields note %q names internal_hosts, which the file mentions", line)
		}
	}
	if got.WorkspaceProviders != nil {
		t.Errorf("wire carried workspace_providers = %#v, want it absent (omitempty on a nil pointer)", got.WorkspaceProviders)
	}
}

// TestSiteConfigSet_NoOmittedFieldsNoteIsSilent: a file that mentions every
// post-0.6.6 field gets no note at all — the same "silence is silence" rule
// the onboarding-mark warning above follows.
func TestSiteConfigSet_NoOmittedFieldsNoteIsSilent(t *testing.T) {
	var got types.SiteConfig
	srv := applyServer(t, &got)

	_, stderr, err := runSiteConfigSet(t, srv.URL,
		`{"scm_hosts":["gitlab.corp"],"upstream_proxy_no_proxy":[],"internal_hosts":[],"workspace_providers":{},"agent_providers":{},`+
			`"model_providers":{},"sign_in_help_text":"","sign_in_help_url":"","branding":{},"policy_help":{},"components":{},"recording":{},"governance_max_depth":16,"macos_vm":{},"images":{},"sessions":{},"features":{},"desktop_watermark":{},"outage_allowance_minutes":60}`)
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if strings.Contains(stderr, "left as the server already has it") {
		t.Errorf("stderr = %q, want no omitted-fields note when the file omits nothing", stderr)
	}
}

// TestSiteConfigSet_GovernanceMaxDepthZeroStaysOnTheWire: governance_max_depth 0 is the explicit
// reset to the default, so the re-marshalled document must keep the key (an int with omitempty
// dropped it, and the server then carried the stored depth forward instead).
func TestSiteConfigSet_GovernanceMaxDepthZeroStaysOnTheWire(t *testing.T) {
	var body []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("{}"))
	}))
	t.Cleanup(srv.Close)
	if _, _, err := runSiteConfigSet(t, srv.URL, `{"governance_max_depth":0}`); err != nil {
		t.Fatalf("apply: %v", err)
	}
	var wire map[string]any
	if err := json.Unmarshal(body, &wire); err != nil {
		t.Fatalf("wire body %q: %v", body, err)
	}
	if v, ok := wire["governance_max_depth"]; !ok || v != float64(0) {
		t.Errorf("wire = %s, want governance_max_depth present as 0", body)
	}
}

// TestSiteConfigSet_OutageAllowanceZeroStaysOnTheWire: outage_allowance_minutes 0 is the explicit reset
// to the default (#4082), so the re-marshalled document must keep the key, as governance_max_depth's 0 does.
func TestSiteConfigSet_OutageAllowanceZeroStaysOnTheWire(t *testing.T) {
	var body []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("{}"))
	}))
	t.Cleanup(srv.Close)
	if _, _, err := runSiteConfigSet(t, srv.URL, `{"outage_allowance_minutes":0}`); err != nil {
		t.Fatalf("apply: %v", err)
	}
	var wire map[string]any
	if err := json.Unmarshal(body, &wire); err != nil {
		t.Fatalf("wire body %q: %v", body, err)
	}
	if v, ok := wire["outage_allowance_minutes"]; !ok || v != float64(0) {
		t.Errorf("wire = %s, want outage_allowance_minutes present as 0", body)
	}
}

// TestSiteConfigSet_NoOmittedFieldsNoteOnRejectedApply: the note is about a
// SUCCESSFUL apply's carry-forward, not the file's shape — a server that
// rejects the write (500 here) must not print it, or an operator debugging
// the rejection sees a note about a write that never happened.
func TestSiteConfigSet_NoOmittedFieldsNoteOnRejectedApply(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":"boom"}`))
	}))
	t.Cleanup(srv.Close)

	_, stderr, err := runSiteConfigSet(t, srv.URL, `{"scm_hosts":["gitlab.corp"]}`)
	if err == nil {
		t.Fatalf("apply against a 500 server: want an error, got none")
	}
	if strings.Contains(stderr, "left as the server already has it") {
		t.Errorf("stderr = %q, want no omitted-fields note when PutSiteConfig failed", stderr)
	}
}

// #1215: a valid branding.logo_path with no branding record yet succeeds but
// attaches nothing; the server says so with branding_logo_pending and `set`
// prints a warning, or the operator reads a green apply as a logo that landed.
func TestSiteConfigSet_WarnsTheBrandingLogoIsPending(t *testing.T) {
	doc := `{"scm_hosts":["gitlab.corp"],"branding":{"logo_path":"/etc/wardyn/branding/logo.svg"}}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"scm_hosts":["gitlab.corp"],"branding":{"logo_path":"/etc/wardyn/branding/logo.svg"},"branding_logo_pending":true}`))
	}))
	t.Cleanup(srv.Close)
	_, stderr, err := runSiteConfigSet(t, srv.URL, doc)
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if !strings.Contains(stderr, "warning: branding.logo_path was not attached") {
		t.Errorf("stderr = %q, want a warning that the logo was not attached", stderr)
	}

	// An echoing server (no pending signal) stays quiet.
	var got types.SiteConfig
	_, quiet, err := runSiteConfigSet(t, applyServer(t, &got).URL, doc)
	if err != nil {
		t.Fatalf("apply against an echoing server: %v", err)
	}
	if strings.Contains(quiet, "branding.logo_path was not attached") {
		t.Errorf("stderr = %q, want no warning without branding_logo_pending", quiet)
	}
}

// site-config set already refuses a second document (omittedPostV066Fields
// re-reads the whole file); pinned so the three set commands that now share
// decodeOneJSONStrict stay consistent with it.
func TestSiteConfigSet_RefusesATrailingDocument(t *testing.T) {
	srv, seen := countingServer(t)
	_, _, err := runSiteConfigSet(t, srv.URL, "{}\n{\"upstream_proxy_url\":\"http://proxy.corp:3128\"}")
	if err == nil {
		t.Fatal("a second document was accepted")
	}
	if got := seen(); len(got) != 0 {
		t.Errorf("requests were made: %q", got)
	}
}

// A top-level null is not a document: it decodes to the zero SiteConfig and
// the PUT would replace the stored baseline with nothing (`wardyn site-config
// get | jq .missing | wardyn site-config set -`). Refused with no request.
func TestSiteConfigSet_RefusesNull(t *testing.T) {
	for name, doc := range map[string]string{"null": "null", "null with whitespace": " null\n"} {
		t.Run(name, func(t *testing.T) {
			srv, seen := countingServer(t)
			_, _, err := runSiteConfigSet(t, srv.URL, doc)
			if err == nil || !strings.Contains(err.Error(), "exactly one document") {
				t.Fatalf("err = %v, want the exactly-one-document refusal", err)
			}
			if got := seen(); len(got) != 0 {
				t.Errorf("requests were made: %q", got)
			}
		})
	}
}

// TestSiteConfigSet_RunnersAreNeverSentAndWarnOnce: runners.enabled has its own audited super-admin
// route and the server refuses a document naming a different value, so a captured baseline (or a
// managed file) that names it is stripped by the SDK, not sent, and the operator is told once.
func TestSiteConfigSet_RunnersAreNeverSentAndWarnOnce(t *testing.T) {
	var got types.SiteConfig
	srv := applyServer(t, &got)

	_, stderr, err := runSiteConfigSet(t, srv.URL, `{"runners":{"enabled":true},"upstream_proxy_url":"http://proxy.corp:3128"}`)
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if got.Runners != nil {
		t.Errorf("runners reached the server (%+v); PutSiteConfig must strip them", got.Runners)
	}
	if got.UpstreamProxyURL == "" {
		t.Error("the rest of the document was not applied")
	}
	if n := strings.Count(stderr, "runners.enabled"); n != 1 || !strings.Contains(stderr, "/runners/settings") {
		t.Errorf("stderr = %q, want exactly one warning naming PUT /runners/settings", stderr)
	}
	if _, stderr, err = runSiteConfigSet(t, srv.URL, `{"upstream_proxy_url":"http://proxy.corp:3128"}`); err != nil || strings.Contains(stderr, "runners.enabled") {
		t.Errorf("a file that does not name runners must not warn: %v %q", err, stderr)
	}
}

// TestSiteConfigSet_WarnsTheEgressBaselineWasNotApplied: the SDK sends the document without the
// egress baseline (PUT /site-config refuses a body that changes it), so a captured baseline the
// server does not already hold does not land. `set` says so, and stays quiet when the server's own
// baseline is the file's.
func TestSiteConfigSet_WarnsTheEgressBaselineWasNotApplied(t *testing.T) {
	const captured = `{"egress":{"baseline_hosts":["llm.corp.example"]},` +
		`"internal_hosts":[{"host_suffix":"corp.example","baseline":true}]}`

	var got types.SiteConfig
	_, stderr, err := runSiteConfigSet(t, applyServer(t, &got).URL, captured)
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if got.Egress != nil || got.InternalHosts[0].Baseline {
		t.Errorf("wire body = %+v, want it without the egress baseline", got)
	}
	if !strings.Contains(stderr, "egress baseline in this file was not applied") {
		t.Errorf("stderr = %q, want a warning that the file's egress baseline was not applied", stderr)
	}

	// A file silent about the baseline (a pre-0.9 MDM file) asserts nothing, so it is never reported.
	var plain types.SiteConfig
	_, quietPlain, err := runSiteConfigSet(t, applyServer(t, &plain).URL, `{"scm_hosts":["gitlab.corp"],"internal_hosts":[{"host_suffix":"corp.example"}]}`)
	if err != nil {
		t.Fatalf("apply of a file with no baseline: %v", err)
	}
	if strings.Contains(quietPlain, "egress baseline") {
		t.Errorf("stderr = %q, want silence for a file that names no egress baseline", quietPlain)
	}

	holds := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(captured))
	}))
	t.Cleanup(holds.Close)
	_, quiet, err := runSiteConfigSet(t, holds.URL, captured)
	if err != nil {
		t.Fatalf("apply against a server that holds the baseline: %v", err)
	}
	if strings.Contains(quiet, "egress baseline") {
		t.Errorf("stderr = %q, want silence when the stored baseline is the file's", quiet)
	}
}

// TestSiteConfigSet_WarnsTheRecordingLevelWasNotApplied: the SDK sends the document without the
// recording block (PUT /site-config refuses a body that changes it), so a captured level the server
// does not already hold does not land. `set` says so, and stays quiet when the server's own level is
// the file's.
func TestSiteConfigSet_WarnsTheRecordingLevelWasNotApplied(t *testing.T) {
	const captured = `{"recording":{"level":"screen_actions"}}`

	var got types.SiteConfig
	_, stderr, err := runSiteConfigSet(t, applyServer(t, &got).URL, captured)
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if got.Recording != nil {
		t.Errorf("wire body = %+v, want it without the recording block", got)
	}
	if !strings.Contains(stderr, "recording level in this file was not applied") {
		t.Errorf("stderr = %q, want a warning that the file's recording level was not applied", stderr)
	}

	// A file silent about the level asserts nothing, so it is never reported.
	var plain types.SiteConfig
	_, quietPlain, err := runSiteConfigSet(t, applyServer(t, &plain).URL, `{"scm_hosts":["gitlab.corp"]}`)
	if err != nil {
		t.Fatalf("apply of a file with no recording block: %v", err)
	}
	if strings.Contains(quietPlain, "recording level") {
		t.Errorf("stderr = %q, want silence for a file that names no recording block", quietPlain)
	}

	holds := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(captured))
	}))
	t.Cleanup(holds.Close)
	_, quiet, err := runSiteConfigSet(t, holds.URL, captured)
	if err != nil {
		t.Fatalf("apply against a server that holds the level: %v", err)
	}
	if strings.Contains(quiet, "recording level") {
		t.Errorf("stderr = %q, want silence when the stored level is the file's", quiet)
	}
}

// The SDK sends the document without the assistant block, and `set` says so only when the file's block is not the
// stored one.
func TestSiteConfigSet_WarnsTheAssistantSettingsWereNotApplied(t *testing.T) {
	var got types.SiteConfig
	_, stderr, err := runSiteConfigSet(t, applyServer(t, &got).URL, `{"assistant":{"compose":true}}`)
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if got.Assistant != nil || !strings.Contains(stderr, "assistant settings in this file were not applied") {
		t.Errorf("wire body = %+v, stderr = %q; want no assistant block and a warning", got, stderr)
	}
	if _, quiet, err := runSiteConfigSet(t, applyServer(t, &got).URL, `{"assistant":{"compose":false}}`); err != nil || strings.Contains(quiet, "assistant settings") {
		t.Errorf("apply of the all-off block onto none stored: %v, stderr = %q; want silence", err, quiet)
	}
}

// TestSiteConfigFieldsAfter066MatchesServer pins #2325: the CLI's copy of the
// carry-forward list had drifted to 4 keys against the server's 10, so `set`
// printed no "left as the server already has it" note for the other six. The
// server's list is an unexported var in internal/api, so it is read from source.
func TestSiteConfigFieldsAfter066MatchesServer(t *testing.T) {
	src := filepath.Join("..", "..", "internal", "api", "site_config.go")
	file, err := parser.ParseFile(token.NewFileSet(), src, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var server []string
	ast.Inspect(file, func(n ast.Node) bool {
		vs, ok := n.(*ast.ValueSpec)
		if !ok || len(vs.Names) != 1 || vs.Names[0].Name != "siteConfigFieldsAfter066" || len(vs.Values) != 1 {
			return true
		}
		cl, ok := vs.Values[0].(*ast.CompositeLit)
		if !ok {
			return true
		}
		for _, el := range cl.Elts {
			if lit, ok := el.(*ast.BasicLit); ok {
				v, _ := strconv.Unquote(lit.Value)
				server = append(server, v)
			}
		}
		return false
	})
	if len(server) == 0 {
		t.Fatalf("found no siteConfigFieldsAfter066 list in %s; the parity check would pass vacuously", src)
	}
	got := slices.Sorted(slices.Values(siteConfigFieldsAfter066))
	want := slices.Sorted(slices.Values(server))
	if !slices.Equal(got, want) {
		t.Errorf("cmd/wardyn siteConfigFieldsAfter066 = %v, want the server's %v", got, want)
	}
}
