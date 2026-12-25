// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/spf13/cobra"

	"github.com/cjohnstoniv/wardyn/internal/types"
	sdk "github.com/cjohnstoniv/wardyn/pkg/client"
)

// These tests drive the real cobra command tree built by rootCmd() end to end:
// they set argv, point --url at an httptest server, and assert the request the
// command actually produced (method/path/body) plus flag/env precedence,
// default values, and how API errors surface as a non-nil Execute() error
// (which main() turns into exit code 1). Everything is hermetic — the only
// "network" is a localhost httptest server.

// recordedReq is what the command-test server captures about a request.
type recordedReq struct {
	method string
	path   string
	query  string
	auth   string
	ctype  string
	body   []byte
	// breakGlass is the X-Wardyn-Break-Glass-Reason header.
	breakGlass string
}

// cmdServer is an httptest server that records every request it receives and
// replies with a canned status + JSON body.
type cmdServer struct {
	*httptest.Server
	mu        sync.Mutex
	reqs      []recordedReq
	runLookup bool
}

func (s *cmdServer) last() recordedReq {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.reqs) == 0 {
		return recordedReq{}
	}
	return s.reqs[len(s.reqs)-1]
}

// withRunLookup makes the stub answer GET /api/v1/runs/{uuid} with a minimal
// RUNNING run, leaving every other path on respBody.
//
// The `audit` and `logs` commands look the run up FIRST, and they have to:
// GET /api/v1/audit is scoped per member by FILTERING ROWS, so an unknown or
// unowned run id answers 200 with an empty array — byte-identical to a real run
// that has no events yet — and only the run lookup can tell the two apart. A
// stub that answers EVERY path with an audit-event array makes that lookup fail
// for a reason the real server never would, so these tests opt into the run arm.
// Nothing about what they assert changes.
func withRunLookup(cs *cmdServer) { cs.runLookup = true }

// newCmdServer starts a server that replies with respStatus and respBody for
// every request. respBody is JSON-encoded when non-nil.
func newCmdServer(t *testing.T, respStatus int, respBody any, opts ...func(*cmdServer)) *cmdServer {
	t.Helper()
	cs := &cmdServer{}
	for _, o := range opts {
		o(cs)
	}
	cs.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		cs.mu.Lock()
		cs.reqs = append(cs.reqs, recordedReq{
			method: r.Method, path: r.URL.Path, query: r.URL.RawQuery,
			auth: r.Header.Get("Authorization"), ctype: r.Header.Get("Content-Type"), body: body,
			breakGlass: r.Header.Get("X-Wardyn-Break-Glass-Reason"),
		})
		cs.mu.Unlock()
		if cs.runLookup && r.Method == http.MethodGet && isRunLookupPath(r.URL.Path) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(types.AgentRun{ID: uuid.New(), State: types.RunRunning})
			return
		}
		if respBody != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(respStatus)
			_ = json.NewEncoder(w).Encode(respBody)
			return
		}
		w.WriteHeader(respStatus)
	}))
	t.Cleanup(cs.Close)
	return cs
}

// isRunLookupPath reports whether path is GET /api/v1/runs/{uuid} exactly — the
// run lookup, not one of its sub-resources (/files, /audit, /logs).
func isRunLookupPath(path string) bool {
	rest, ok := strings.CutPrefix(path, "/api/v1/runs/")
	if !ok {
		return false
	}
	_, err := uuid.Parse(rest)
	return err == nil
}

// execCmd runs the wardyn root command with the given args, discarding output.
// It returns the error Execute() would return (which main() maps to exit 1).
func execCmd(t *testing.T, args ...string) error {
	t.Helper()
	return execCmdStdin(t, "", args...)
}

// execCmdStdin is execCmd with `in` as the command's stdin — what
// cmd.InOrStdin() reads, so a stdin-only command (secret set) is drivable
// without swapping the process's os.Stdin.
func execCmdStdin(t *testing.T, in string, args ...string) error {
	t.Helper()
	root := rootCmd()
	root.SetArgs(args)
	root.SetIn(strings.NewReader(in))
	root.SetOut(&strings.Builder{})
	root.SetErr(&strings.Builder{})
	return root.Execute()
}

// --------------------------------------------------------------------------
// #200: one CLI output contract
// --------------------------------------------------------------------------

// TestCLIOutput_WritesThroughCommandWriter pins #200: emitJSON and newTab
// write through the writer their caller passes them (cmd.OutOrStdout()),
// never straight to the process's own os.Stdout. That is what lets a caller
// capture a *cobra.Command's output by setting its writer — as every other
// test in this file does — instead of redirecting the real file descriptor.
// The real os.Stdout is redirected here as the independent check: if either
// helper ever regresses back to a bare os.Stdout write, this test catches the
// leak even though the assertion above would also pass by accident.
func TestCLIOutput_WritesThroughCommandWriter(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		body any
	}{
		{"json (emitJSON)", []string{"policy", "list", "--json"}, []types.RunPolicy{{ID: uuid.New(), Name: "p"}}},
		{"table (newTab)", []string{"policy", "list"}, []types.RunPolicy{{ID: uuid.New(), Name: "p"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newCmdServer(t, http.StatusOK, tc.body)

			origStdout := os.Stdout
			r, w, err := os.Pipe()
			if err != nil {
				t.Fatalf("pipe: %v", err)
			}
			os.Stdout = w
			leakCh := make(chan []byte, 1)
			go func() { b, _ := io.ReadAll(r); leakCh <- b }()

			out := &strings.Builder{}
			root := rootCmd()
			root.SetArgs(append(append([]string{}, tc.args...), "--url", srv.URL, "--token", "tok"))
			root.SetOut(out)
			root.SetErr(&strings.Builder{})
			execErr := root.Execute()

			_ = w.Close()
			os.Stdout = origStdout
			leaked := <-leakCh

			if execErr != nil {
				t.Fatalf("%s: %v", tc.name, execErr)
			}
			if out.Len() == 0 {
				t.Fatalf("%s: cmd.OutOrStdout() (cobra's SetOut sink) got nothing", tc.name)
			}
			if len(leaked) != 0 {
				t.Errorf("%s: output leaked to the real os.Stdout instead of cmd.OutOrStdout(): %q", tc.name, leaked)
			}
		})
	}
}

func TestRunCmd_BuildsCreateRequest(t *testing.T) {
	srv := newCmdServer(t, http.StatusCreated, types.AgentRun{
		ID: uuid.New(), State: types.RunPending, ConfinementClass: types.CC2,
	})

	// A real UUID: policy_id is a *uuid.UUID on the server, so anything else
	// could only ever have produced an opaque "invalid JSON body" 400.
	policyID := uuid.New()
	err := execCmd(t, "run",
		"--url", srv.URL, "--token", "tok",
		"--repo", "org/name", "--agent", "claude-code",
		"--task", "do the thing", "--policy", policyID.String(),
		"--confinement", "CC2", "--interactive")
	if err != nil {
		t.Fatalf("run command returned error: %v", err)
	}
	got := srv.last()
	if got.method != http.MethodPost || got.path != "/api/v1/runs" {
		t.Errorf("got %s %s, want POST /api/v1/runs", got.method, got.path)
	}
	if got.auth != "Bearer tok" {
		t.Errorf("auth = %q, want Bearer tok", got.auth)
	}
	if got.ctype != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", got.ctype)
	}
	var body map[string]any
	if err := json.Unmarshal(got.body, &body); err != nil {
		t.Fatalf("body not JSON: %v", err)
	}
	if body["repo"] != "org/name" || body["agent"] != "claude-code" || body["task"] != "do the thing" {
		t.Errorf("run body repo/agent/task wrong: %v", body)
	}
	if body["policy_id"] != policyID.String() || body["confinement_class"] != "CC2" || body["interactive"] != true {
		t.Errorf("run body policy/confinement/interactive wrong: %v", body)
	}
}

// TestRunCmd_SendsTheBreakGlassReason: --break-glass-reason rides as the header the server reads, on
// the launch and on its --dry-run preflight; without the flag no header is sent.
func TestRunCmd_SendsTheBreakGlassReason(t *testing.T) {
	for _, args := range [][]string{{}, {"--dry-run"}} {
		srv := newCmdServer(t, http.StatusCreated, types.AgentRun{ID: uuid.New(), State: types.RunPending})
		base := append([]string{"run", "--url", srv.URL, "--token", "tok", "--agent", "claude-code", "--task", "t"}, args...)
		if err := execCmd(t, append(base, "--break-glass-reason", "prod outage")...); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		if got := srv.last(); got.breakGlass != "prod outage" {
			t.Errorf("%v: %s %s header = %q, want the reason", args, got.method, got.path, got.breakGlass)
		}
		if err := execCmd(t, base...); err != nil {
			t.Fatalf("%v without the flag: %v", args, err)
		}
		if got := srv.last(); got.breakGlass != "" {
			t.Errorf("%v without the flag: header = %q, want none", args, got.breakGlass)
		}
	}
}

// --confinement also accepts the friendly UI names (fence/wall/vault, case-
// insensitive) as aliases for CC1/CC2/CC3, so a CLI/CI caller can script what
// the console shows instead of memorizing wire codes (IFC1).
func TestRunCmd_ConfinementAlias(t *testing.T) {
	srv := newCmdServer(t, http.StatusCreated, types.AgentRun{
		ID: uuid.New(), State: types.RunPending, ConfinementClass: types.CC1,
	})

	err := execCmd(t, "run", "--url", srv.URL, "--token", "tok",
		"--agent", "claude-code", "--confinement", "Fence")
	if err != nil {
		t.Fatalf("run command returned error: %v", err)
	}
	var body map[string]any
	if err := json.Unmarshal(srv.last().body, &body); err != nil {
		t.Fatalf("body not JSON: %v", err)
	}
	if body["confinement_class"] != "CC1" {
		t.Errorf("confinement_class = %v, want CC1 (normalized from the fence alias)", body["confinement_class"])
	}
}

// --dry-run posts the SAME body to the preflight endpoint and launches nothing.
// The devcontainer flags ride along here because they are part of that body: a
// dry run that checked a different body than launch would post is worthless.
func TestRunCmd_DryRunPreflightsInsteadOfLaunching(t *testing.T) {
	srv := newCmdServer(t, http.StatusOK, map[string]any{
		"enforced_confinement_class": "CC3",
		"setup_items":                []map[string]string{{"kind": "secret", "status": "missing", "required_by": "claude-code"}},
	})

	err := execCmd(t, "run", "--url", srv.URL, "--token", "tok",
		"--agent", "claude-code", "--dry-run",
		"--devcontainer-repo", "org/env", "--devcontainer-ref", "v2")
	if err != nil {
		t.Fatalf("run --dry-run returned error: %v", err)
	}
	got := srv.last()
	if got.method != http.MethodPost || got.path != "/api/v1/runs/preflight" {
		t.Errorf("got %s %s, want POST /api/v1/runs/preflight", got.method, got.path)
	}
	var body map[string]any
	_ = json.Unmarshal(got.body, &body)
	if body["devcontainer_repo"] != "org/env" || body["devcontainer_ref"] != "v2" {
		t.Errorf("devcontainer fields missing from the preflight body: %v", body)
	}
	srv.mu.Lock()
	n := len(srv.reqs)
	srv.mu.Unlock()
	if n != 1 {
		t.Errorf("server saw %d requests, want exactly 1 (a dry run must never POST /runs)", n)
	}
}

// printPreflight's table must include LABEL: it's the only field the server
// populates with the actual identifying text for a setup item (e.g. "Workspace
// secret: <name>"); KIND is just a shared coarse category like "workspace_secret".
// Without LABEL, a dry-run listing two missing "secret" rows is indistinguishable.
func TestRunCmd_DryRunPrintsSetupItemLabel(t *testing.T) {
	srv := newCmdServer(t, http.StatusOK, map[string]any{
		"enforced_confinement_class": "CC3",
		"setup_items": []map[string]string{
			{"kind": "secret", "status": "missing", "required_by": "claude-code", "label": "Workspace secret: GITHUB_TOKEN"},
		},
	})

	out := &strings.Builder{}
	root := rootCmd()
	root.SetArgs([]string{"run", "--url", srv.URL, "--token", "tok", "--agent", "claude-code", "--dry-run"})
	root.SetOut(out)
	root.SetErr(&strings.Builder{})
	if err := root.Execute(); err != nil {
		t.Fatalf("run --dry-run returned error: %v", err)
	}
	if !strings.Contains(out.String(), "Workspace secret: GITHUB_TOKEN") {
		t.Errorf("printPreflight output missing setup item label, got:\n%s", out.String())
	}
}

// A dry run that is told the boundary names it in the text and keeps it in --json; one that is not
// told keeps the line it always had.
func TestRunCmd_DryRunNamesTheBoundary(t *testing.T) {
	dry := func(t *testing.T, reply map[string]any, extra ...string) string {
		t.Helper()
		srv := newCmdServer(t, http.StatusOK, reply)
		out := &strings.Builder{}
		root := rootCmd()
		root.SetArgs(append([]string{"run", "--url", srv.URL, "--token", "tok", "--agent", "claude-code", "--dry-run"}, extra...))
		root.SetOut(out)
		root.SetErr(&strings.Builder{})
		if err := root.Execute(); err != nil {
			t.Fatalf("run --dry-run: %v", err)
		}
		return out.String()
	}
	vm := map[string]any{"enforced_confinement_class": "CC3", "confinement_boundary": "vm", "setup_items": []map[string]string{}}

	if got := dry(t, vm); !strings.Contains(got, "dry run: not launched (enforced confinement CC3, vm boundary)") {
		t.Errorf("text dry run lacks the boundary:\n%s", got)
	}
	var pf map[string]any
	if err := json.Unmarshal([]byte(dry(t, vm, "--json")), &pf); err != nil || pf["confinement_boundary"] != "vm" {
		t.Errorf("--dry-run --json confinement_boundary = %v (%v), want vm", pf["confinement_boundary"], err)
	}
	plain := map[string]any{"enforced_confinement_class": "CC3", "setup_items": []map[string]string{}}
	if got := dry(t, plain); !strings.Contains(got, "dry run: not launched (enforced confinement CC3)\n") || strings.Contains(got, "boundary") {
		t.Errorf("a dry run with no boundary changed its line:\n%s", got)
	}
}

// run grants reaches the SDK's ListGrants route (the eligibility records the
// console shows).
func TestRunCmd_Grants(t *testing.T) {
	id := uuid.New()
	srv := newCmdServer(t, http.StatusOK, []types.CredentialGrant{
		{ID: uuid.New(), RunID: id, Spec: types.GrantSpec{Kind: types.GrantGitHubToken, RequiresApproval: true}},
	})

	if err := execCmd(t, "run", "grants", id.String(), "--url", srv.URL, "--token", "tok"); err != nil {
		t.Fatalf("run grants returned error: %v", err)
	}
	got := srv.last()
	if got.method != http.MethodGet || got.path != "/api/v1/runs/"+id.String()+"/grants" {
		t.Errorf("got %s %s, want GET /api/v1/runs/{id}/grants", got.method, got.path)
	}
}

// A --policy that isn't a UUID fails with a clear error BEFORE any request,
// rather than posting a body the server can only reject as "invalid JSON body".
func TestRunCmd_RejectsMalformedPolicyID(t *testing.T) {
	srv := newCmdServer(t, http.StatusCreated, types.AgentRun{})

	err := execCmd(t, "run", "--url", srv.URL, "--token", "tok",
		"--agent", "claude-code", "--policy", "pol-9")
	if err == nil {
		t.Fatal("expected error for a non-UUID --policy, got nil")
	}
	if !strings.Contains(err.Error(), "parse --policy") {
		t.Errorf("error = %q, want it to name --policy", err)
	}
	srv.mu.Lock()
	n := len(srv.reqs)
	srv.mu.Unlock()
	if n != 0 {
		t.Errorf("server saw %d requests, want 0 (validation must short-circuit)", n)
	}
}

// D1 INVERTED THIS. --agent is no longer a cobra required flag, because an
// exec run with an --image needs no agent and cobra would refuse it before the
// request was ever built — the server's own rule could never be reached. The
// SERVER is now the authority: it 400s and names what is missing, and it is
// also the only party that knows whether an attached workspace supplies an
// image. So a missing --agent must now REACH the server rather than
// short-circuit at the CLI.
func TestRunCmd_AgentIsServerValidated(t *testing.T) {
	srv := newCmdServer(t, http.StatusCreated, types.AgentRun{})

	// Missing --agent → the request FIRES, carrying no agent. (This server
	// fixture answers 201; a real one applies the D1 rule.)
	if err := execCmd(t, "run", "--url", srv.URL, "--token", "tok", "--task-mode", "exec",
		"--image", "ubuntu:24.04", "--task", "echo hi"); err != nil {
		t.Fatalf("an exec run with an image and no --agent must reach the server, got: %v", err)
	}
	srv.mu.Lock()
	n := len(srv.reqs)
	srv.mu.Unlock()
	if n != 1 {
		t.Fatalf("server saw %d requests, want 1 — the CLI must no longer short-circuit a missing --agent", n)
	}
	var sent map[string]any
	_ = json.Unmarshal(srv.last().body, &sent)
	if a, ok := sent["agent"]; ok && a != "" {
		t.Errorf("agent = %v, want absent/empty — the CLI must not invent one", a)
	}

	// Missing --repo but --agent present → the request fires (ephemeral run).
	if err := execCmd(t, "run", "--url", srv.URL, "--token", "tok", "--agent", "claude-code"); err != nil {
		t.Fatalf("run with no --repo should succeed (ephemeral), got: %v", err)
	}
	got := srv.last()
	if got.method != http.MethodPost || got.path != "/api/v1/runs" {
		t.Errorf("got %s %s, want POST /api/v1/runs", got.method, got.path)
	}
	var body map[string]any
	_ = json.Unmarshal(got.body, &body)
	if body["repo"] != "" {
		t.Errorf("repo = %v, want empty for an ephemeral run", body["repo"])
	}
}

// --policy-file reads a JSON RunPolicySpec and sends it as inline_policy on the body.
func TestRunCmd_PolicyFileInlinePolicy(t *testing.T) {
	srv := newCmdServer(t, http.StatusCreated, types.AgentRun{
		ID: uuid.New(), State: types.RunPending, ConfinementClass: types.CC1,
	})

	dir := t.TempDir()
	file := dir + "/spec.json"
	writeFile(t, file, `{"allowed_domains":["example.com"],"first_use_approval":"always_deny","min_confinement_class":"CC1"}`)

	if err := execCmd(t, "run", "--url", srv.URL, "--token", "tok",
		"--agent", "claude-code", "--policy-file", file); err != nil {
		t.Fatalf("run --policy-file returned error: %v", err)
	}
	got := srv.last()
	if got.method != http.MethodPost || got.path != "/api/v1/runs" {
		t.Errorf("got %s %s, want POST /api/v1/runs", got.method, got.path)
	}
	var body map[string]any
	if err := json.Unmarshal(got.body, &body); err != nil {
		t.Fatalf("body not JSON: %v", err)
	}
	inline, ok := body["inline_policy"].(map[string]any)
	if !ok {
		t.Fatalf("inline_policy missing/not an object: %v", body["inline_policy"])
	}
	if inline["min_confinement_class"] != "CC1" {
		t.Errorf("inline_policy.min_confinement_class = %v, want CC1", inline["min_confinement_class"])
	}
	domains, _ := inline["allowed_domains"].([]any)
	if len(domains) != 1 || domains[0] != "example.com" {
		t.Errorf("inline_policy.allowed_domains = %v, want [example.com]", inline["allowed_domains"])
	}
}

// A --policy-file that doesn't parse fails with a clear error BEFORE any request.
func TestRunCmd_PolicyFileParseError(t *testing.T) {
	srv := newCmdServer(t, http.StatusCreated, types.AgentRun{})

	dir := t.TempDir()
	file := dir + "/bad.json"
	writeFile(t, file, `{not valid json`)

	err := execCmd(t, "run", "--url", srv.URL, "--token", "tok", "--agent", "claude-code", "--policy-file", file)
	if err == nil {
		t.Fatal("expected error for an unparseable --policy-file, got nil")
	}
	if !strings.Contains(err.Error(), "parse --policy-file") {
		t.Errorf("error = %q, want a parse error", err)
	}
	srv.mu.Lock()
	n := len(srv.reqs)
	srv.mu.Unlock()
	if n != 0 {
		t.Errorf("server saw %d requests, want 0 (parse must short-circuit)", n)
	}
}

// TestRunCmd_PolicyFileRejectsUnknownField pins that a misspelled/unknown
// spec field in --policy-file fails locally, before any request, exactly like
// `policy render`. json.Unmarshal ignores what it doesn't recognize, so a
// lenient decode would launch the run under a policy the operator believed
// enforced a setting it never carried.
func TestRunCmd_PolicyFileRejectsUnknownField(t *testing.T) {
	srv := newCmdServer(t, http.StatusCreated, types.AgentRun{})

	dir := t.TempDir()
	file := dir + "/typo.json"
	writeFile(t, file, `{"allowed_domains":["example.com"],"min_confinement_klass":"CC1"}`)

	err := execCmd(t, "run", "--url", srv.URL, "--token", "tok",
		"--agent", "claude-code", "--policy-file", file)
	if err == nil {
		t.Fatal("expected an error for an unknown spec field, got nil")
	}
	if !strings.Contains(err.Error(), "parse --policy-file") {
		t.Errorf("error = %q, want a parse error", err)
	}
	srv.mu.Lock()
	n := len(srv.reqs)
	srv.mu.Unlock()
	if n != 0 {
		t.Errorf("server saw %d requests, want 0 (an unknown field must short-circuit before launch)", n)
	}
}

func TestRunCmd_ImageAndTaskModeInBody(t *testing.T) {
	srv := newCmdServer(t, http.StatusCreated, types.AgentRun{ID: uuid.New(), State: types.RunPending})

	err := execCmd(t, "run", "--url", srv.URL, "--token", "tok",
		"--agent", "byoa", "--image", "ubuntu:24.04", "--task", "make test", "--task-mode", "exec")
	if err != nil {
		t.Fatalf("run command returned error: %v", err)
	}
	var body map[string]any
	if err := json.Unmarshal(srv.last().body, &body); err != nil {
		t.Fatalf("body not JSON: %v", err)
	}
	if body["image"] != "ubuntu:24.04" || body["task_mode"] != "exec" {
		t.Errorf("run body image/task_mode wrong: %v", body)
	}
}

func TestRunCmd_ModelProviderInBody(t *testing.T) {
	srv := newCmdServer(t, http.StatusCreated, types.AgentRun{ID: uuid.New(), State: types.RunPending})
	if err := execCmd(t, "run", "--url", srv.URL, "--token", "tok",
		"--agent", "claude-code", "--task", "t", "--model-provider", "corp-gateway"); err != nil {
		t.Fatalf("run command returned error: %v", err)
	}
	var body map[string]any
	if err := json.Unmarshal(srv.last().body, &body); err != nil {
		t.Fatalf("body not JSON: %v", err)
	}
	if body["model_provider"] != "corp-gateway" {
		t.Errorf("run body model_provider = %v, want corp-gateway", body["model_provider"])
	}
}

func TestRunCmd_WaitInteractiveConflict(t *testing.T) {
	srv := newCmdServer(t, http.StatusCreated, types.AgentRun{})

	err := execCmd(t, "run", "--url", srv.URL, "--token", "tok",
		"--agent", "claude-code", "--interactive", "--wait")
	if err == nil || !strings.Contains(err.Error(), "mutually exclusive") {
		t.Fatalf("err = %v, want a --wait/--interactive conflict error", err)
	}
	srv.mu.Lock()
	n := len(srv.reqs)
	srv.mu.Unlock()
	if n != 0 {
		t.Errorf("server saw %d requests, want 0 (conflict must short-circuit)", n)
	}
}

// B12a-help-text: --interactive's own usage string said "auto_stop_after_sec
// < 0" for the never-reap escape hatch, but the reaper's actual predicate
// (the reaper's `run.PolicyAutoStopAfterSec <= 0` predicate in internal/lifecycle)
// and docs/TRY-IT.md both use `<= 0` — `0` is ALSO never-reaped, not just a
// negative value.
func TestRunCmd_InteractiveHelpMatchesTheReaperPredicate(t *testing.T) {
	f := runCmd(nil).Flags().Lookup("interactive")
	if f == nil {
		t.Fatal("run has no --interactive flag")
	}
	if !strings.Contains(f.Usage, "auto_stop_after_sec <= 0") {
		t.Errorf("--interactive usage = %q, want it to say auto_stop_after_sec <= 0 (matching the reaper's `run.PolicyAutoStopAfterSec <= 0` predicate in internal/lifecycle)", f.Usage)
	}
}

// waitServer routes create/get/audit like the real API so --wait's poll loop
// can be driven through a scripted sequence of run states.
func waitServer(t *testing.T, runID uuid.UUID, states []types.RunState, audit []types.AuditEvent) *httptest.Server {
	t.Helper()
	var mu sync.Mutex
	polls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/runs":
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(types.AgentRun{ID: runID, State: types.RunPending})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/runs/"+runID.String():
			mu.Lock()
			i := polls
			if i >= len(states) {
				i = len(states) - 1 // pin on the last scripted state
			}
			polls++
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(types.AgentRun{ID: runID, State: states[i]})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/audit":
			_ = json.NewEncoder(w).Encode(audit)
		case r.Method == http.MethodGet && (strings.HasSuffix(r.URL.Path, "/events") || r.URL.Path == "/healthz"):
			w.WriteHeader(http.StatusNotFound) // no event feed: run --wait keeps its poll; no version: the run.complete poll
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func setWaitPollInterval(t *testing.T, d time.Duration) {
	t.Helper()
	old, oldWait := waitPollInterval, completionWait
	waitPollInterval, completionWait = d, 20*d
	t.Cleanup(func() { waitPollInterval, completionWait = old, oldWait })
}

func TestRunCmd_WaitRunningThenCompleted(t *testing.T) {
	setWaitPollInterval(t, time.Millisecond)
	runID := uuid.New()
	srv := waitServer(t, runID, []types.RunState{types.RunRunning, types.RunCompleted}, nil)

	err := execCmd(t, "run", "--url", srv.URL, "--token", "tok", "--agent", "claude-code", "--wait")
	if err != nil {
		t.Fatalf("run --wait on a COMPLETED run returned error: %v", err)
	}
}

func TestRunCmd_WaitFailedPropagatesAgentExitCode(t *testing.T) {
	setWaitPollInterval(t, time.Millisecond)
	runID := uuid.New()
	srv := waitServer(t, runID, []types.RunState{types.RunRunning, types.RunFailed}, []types.AuditEvent{
		{Action: "run.exec", Data: json.RawMessage(`{}`)},
		{Action: "run.complete", Data: json.RawMessage(`{"exit_code":3,"state":"FAILED"}`)},
	})

	err := execCmd(t, "run", "--url", srv.URL, "--token", "tok", "--agent", "claude-code", "--wait")
	var ee *exitError
	if !errors.As(err, &ee) {
		t.Fatalf("err = %v, want *exitError", err)
	}
	if ee.code != 3 {
		t.Errorf("exit code = %d, want the agent's real exit code 3", ee.code)
	}
}

func TestRunFailureReason(t *testing.T) {
	runID := uuid.New()

	// A run with no failure_hint (an older server) falls back to the audit rows: a
	// dispatch failure (e.g. an unpullable image from an unknown --agent) records
	// outcome "failure" with a human error in Data — the reason otherwise buried in
	// `audit --json` and invisible on run get/--wait.
	srv := waitServer(t, runID, []types.RunState{types.RunFailed}, []types.AuditEvent{
		{Action: "run.exec", Outcome: "success", Data: json.RawMessage(`{}`)},
		{Action: "run.dispatch", Outcome: "failure", Data: json.RawMessage(`{"error":"pull ghcr.io/x/agent-oracle:latest: not found"}`)},
	})
	got := runFailureReason(t.Context(), sdk.New(srv.URL, "tok"), types.AgentRun{ID: runID, State: types.RunFailed})
	if want := "run.dispatch: pull ghcr.io/x/agent-oracle:latest: not found"; got != want {
		t.Errorf("runFailureReason = %q, want %q", got, want)
	}

	// A plain nonzero agent exit emits a run.complete FAILURE event, but its Data
	// carries only exit_code/state — no error/reason/detail — so the helper stays
	// silent (the exit code is the whole story; don't manufacture noise). A portal's
	// refused read of the output is not a cause either.
	srv2 := waitServer(t, runID, []types.RunState{types.RunFailed}, []types.AuditEvent{
		{Action: "run.complete", Outcome: "failure", Data: json.RawMessage(`{"exit_code":3,"state":"FAILED"}`)},
		{Action: "run.output.refuse", Outcome: "failure", Data: json.RawMessage(`{"reason":"run_output_not_captured","status":409}`)},
	})
	if got := runFailureReason(t.Context(), sdk.New(srv2.URL, "tok"), types.AgentRun{ID: runID, State: types.RunFailed}); got != "" {
		t.Errorf("runFailureReason on a plain exit = %q, want empty", got)
	}
}

// The audit row of a sandbox-create failure names only the step ("Create sandbox");
// the cause is the run's failure_hint. The reason printed is the hint, whether the
// polled run already carried it or only a re-read does (the FAILED state commits
// just before the hint is stamped).
func TestRunFailureReason_TakesTheCauseFromTheRunHint(t *testing.T) {
	runID := uuid.New()
	const hint = "the sandbox could not be created: pull ghcr.io/x/agent-oracle:latest: not found"
	for name, polled := range map[string]string{"hint on the polled run": hint, "hint stamped after the poll": ""} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/api/v1/runs/" + runID.String():
					_ = json.NewEncoder(w).Encode(types.AgentRun{ID: runID, State: types.RunFailed, FailureHint: hint})
				case "/api/v1/audit":
					_ = json.NewEncoder(w).Encode([]types.AuditEvent{
						{Action: "run.create", Outcome: "failure", Data: json.RawMessage(`{"error":"Create sandbox"}`)},
					})
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
				}
			}))
			t.Cleanup(srv.Close)
			got := runFailureReason(t.Context(), sdk.New(srv.URL, "tok"), types.AgentRun{ID: runID, State: types.RunFailed, FailureHint: polled})
			if got != hint {
				t.Errorf("runFailureReason = %q, want the run's hint %q, not the audit row's step", got, hint)
			}
		})
	}
}

// TestRunGetCmd_FailedShowsFailureReason pins #200: `run get` on a FAILED run
// prints its failure reason on the default (non-JSON) surface, through
// cmd.OutOrStdout() — not just at exit code time, and not only through --wait.
func TestRunGetCmd_FailedShowsFailureReason(t *testing.T) {
	runID := uuid.New()
	srv := waitServer(t, runID, []types.RunState{types.RunFailed}, []types.AuditEvent{
		{Action: "run.dispatch", Outcome: "failure", Data: json.RawMessage(`{"error":"pull ghcr.io/x/agent-oracle:latest: not found"}`)},
	})

	out := &strings.Builder{}
	root := rootCmd()
	root.SetArgs([]string{"run", "get", runID.String(), "--url", srv.URL, "--token", "tok"})
	root.SetOut(out)
	root.SetErr(&strings.Builder{})
	if err := root.Execute(); err != nil {
		t.Fatalf("run get returned error: %v", err)
	}
	if !strings.Contains(out.String(), "failed:") {
		t.Errorf("run get output missing the \"failed:\" pin, got:\n%s", out.String())
	}
}

func TestRunCmd_WaitFailedNoAuditFallsBackTo1(t *testing.T) {
	setWaitPollInterval(t, time.Millisecond)
	runID := uuid.New()
	srv := waitServer(t, runID, []types.RunState{types.RunFailed}, nil)

	err := execCmd(t, "run", "--url", srv.URL, "--token", "tok", "--agent", "claude-code", "--wait")
	var ee *exitError
	if !errors.As(err, &ee) {
		t.Fatalf("err = %v, want *exitError", err)
	}
	if ee.code != 1 {
		t.Errorf("exit code = %d, want fallback 1", ee.code)
	}
}

func TestRunCmd_WaitKilledExits2(t *testing.T) {
	setWaitPollInterval(t, time.Millisecond)
	runID := uuid.New()
	srv := waitServer(t, runID, []types.RunState{types.RunKilled}, nil)

	err := execCmd(t, "run", "--url", srv.URL, "--token", "tok", "--agent", "claude-code", "--wait")
	var ee *exitError
	if !errors.As(err, &ee) {
		t.Fatalf("err = %v, want *exitError", err)
	}
	if ee.code != 2 {
		t.Errorf("exit code = %d, want 2 for lifecycle termination", ee.code)
	}
}

func TestRunCmd_WaitPersistentPollErrorAborts(t *testing.T) {
	setWaitPollInterval(t, time.Millisecond)
	runID := uuid.New()
	var mu sync.Mutex
	created := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if !created && r.Method == http.MethodPost {
			created = true
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(types.AgentRun{ID: runID, State: types.RunPending})
			return
		}
		w.WriteHeader(http.StatusInternalServerError) // every poll fails
	}))
	t.Cleanup(srv.Close)

	err := execCmd(t, "run", "--url", srv.URL, "--token", "tok", "--agent", "claude-code", "--wait")
	if err == nil || !strings.Contains(err.Error(), "failed 5 times in a row") {
		t.Fatalf("err = %v, want a persistent-poll-failure abort", err)
	}
	var ee *exitError
	if errors.As(err, &ee) {
		t.Errorf("persistent poll failure should be a plain error (exit 1), got *exitError code %d", ee.code)
	}
}

func TestRunCmd_WaitTimeoutExits124(t *testing.T) {
	setWaitPollInterval(t, time.Millisecond)
	runID := uuid.New()
	srv := waitServer(t, runID, []types.RunState{types.RunRunning}, nil)

	err := execCmd(t, "run", "--url", srv.URL, "--token", "tok", "--agent", "claude-code",
		"--wait", "--timeout", "1ms")
	var ee *exitError
	if !errors.As(err, &ee) {
		t.Fatalf("err = %v, want *exitError", err)
	}
	if ee.code != 124 {
		t.Errorf("exit code = %d, want 124 on timeout", ee.code)
	}
}

// --------------------------------------------------------------------------
// runs list / get commands
// --------------------------------------------------------------------------

func TestRunsGetCmd(t *testing.T) {
	id := uuid.New()
	srv := newCmdServer(t, http.StatusOK, types.AgentRun{
		ID: id, Agent: "claude-code", State: types.RunCompleted, Image: "wardyn-byoi/x:latest",
	})

	if err := execCmd(t, "runs", "get", id.String(), "--url", srv.URL, "--token", "tok", "--json"); err != nil {
		t.Fatalf("runs get returned error: %v", err)
	}
	got := srv.last()
	if got.method != http.MethodGet || got.path != "/api/v1/runs/"+id.String() {
		t.Errorf("got %s %s, want GET /api/v1/runs/%s", got.method, got.path, id)
	}
}

func TestRunsListCmd(t *testing.T) {
	srv := newCmdServer(t, http.StatusOK, []types.AgentRun{
		{ID: uuid.New(), Agent: "claude-code", Repo: "o/r", State: types.RunRunning},
	})

	if err := execCmd(t, "runs", "list", "--url", srv.URL, "--token", "tok"); err != nil {
		t.Fatalf("runs list returned error: %v", err)
	}
	got := srv.last()
	if got.method != http.MethodGet || got.path != "/api/v1/runs" {
		t.Errorf("got %s %s, want GET /api/v1/runs", got.method, got.path)
	}
}

// --------------------------------------------------------------------------
// approve / deny commands
// --------------------------------------------------------------------------

func TestApproveCmd_PostsApproveWithReason(t *testing.T) {
	srv := newCmdServer(t, http.StatusOK, types.ApprovalRequest{
		ID: uuid.New(), State: types.ApprovalApproved,
	})

	apID := uuid.New()
	err := execCmd(t, "approval", "approve", apID.String(), "--url", srv.URL, "--token", "tok", "--reason", "ok by me")
	if err != nil {
		t.Fatalf("approve returned error: %v", err)
	}
	got := srv.last()
	want := "/api/v1/approvals/" + apID.String() + "/approve"
	if got.method != http.MethodPost || got.path != want {
		t.Errorf("got %s %s, want POST %s", got.method, got.path, want)
	}
	var body map[string]any
	_ = json.Unmarshal(got.body, &body)
	if body["reason"] != "ok by me" {
		t.Errorf("reason body = %v, want %q", body["reason"], "ok by me")
	}
}

func TestDenyCmd_PostsDeny(t *testing.T) {
	srv := newCmdServer(t, http.StatusOK, types.ApprovalRequest{
		ID: uuid.New(), State: types.ApprovalDenied,
	})

	apID := uuid.New()
	if err := execCmd(t, "approval", "deny", apID.String(), "--url", srv.URL, "--token", "tok"); err != nil {
		t.Fatalf("deny returned error: %v", err)
	}
	got := srv.last()
	want := "/api/v1/approvals/" + apID.String() + "/deny"
	if got.method != http.MethodPost || got.path != want {
		t.Errorf("got %s %s, want POST %s", got.method, got.path, want)
	}
}

// TestApprovalsListCmd_RunFlagReachesServer pins that `approval list --run`
// actually uses the server's ?run_id= filter
// instead of silently discarding it.
func TestApprovalsListCmd_RunFlagReachesServer(t *testing.T) {
	srv := newCmdServer(t, http.StatusOK, []types.ApprovalRequest{})
	runID := uuid.New()
	if err := execCmd(t, "approval", "list", "--run", runID.String(), "--url", srv.URL, "--token", "tok"); err != nil {
		t.Fatalf("approval list returned error: %v", err)
	}
	q, err := url.ParseQuery(srv.last().query)
	if err != nil {
		t.Fatalf("parse query %q: %v", srv.last().query, err)
	}
	if got := q.Get("run_id"); got != runID.String() {
		t.Errorf("run_id query = %q, want %s", got, runID)
	}
}

// TestApprovalsListCmd_PrintsHostAndHoldHint pins the HOST and HOLD columns:
// the HOLD cell is the server's held/held_until projection, whatever the hold's
// length or kind, so a 300s first-use hold is live at 45s and a tool_call hold
// (no held_until) reads "held", while a row the server does not call held is
// blank, however old it is.
func TestApprovalsListCmd_PrintsHostAndHoldHint(t *testing.T) {
	until := time.Now().Add(255 * time.Second)
	srv := newCmdServer(t, http.StatusOK, []types.ApprovalRequest{
		{
			ID: uuid.New(), RunID: uuid.New(), Kind: types.ApprovalEgressDomain,
			State: types.ApprovalPending, RequestedAt: time.Now().Add(-45 * time.Second),
			RequestedScope: json.RawMessage(`{"host":"pkg.example.com","mode":"wait_for_review"}`),
			Held:           true, HeldUntil: &until,
		},
		{
			ID: uuid.New(), RunID: uuid.New(), Kind: types.ApprovalToolCall,
			State: types.ApprovalPending, RequestedAt: time.Now(), Held: true,
		},
		{
			ID: uuid.New(), RunID: uuid.New(), Kind: types.ApprovalEgressDomain,
			State: types.ApprovalPending, RequestedAt: time.Now().Add(-time.Hour),
			RequestedScope: json.RawMessage(`{"host":"cold.example.com"}`),
		},
	})
	gotBuf := &strings.Builder{}
	root := rootCmd()
	root.SetArgs([]string{"approval", "list", "--url", srv.URL, "--token", "tok"})
	root.SetOut(gotBuf)
	root.SetErr(&strings.Builder{})
	if err := root.Execute(); err != nil {
		t.Fatalf("approval list returned error: %v", err)
	}
	got := gotBuf.String()
	if !strings.Contains(got, "pkg.example.com") {
		t.Errorf("output = %q, want it to contain the requested host", got)
	}
	if !strings.Contains(got, "live hold, ~25") {
		t.Errorf("output = %q, want the 300s hold's server-side time left (~25x s)", got)
	}
	if strings.Contains(got, "timed out") {
		t.Errorf("output = %q, must not guess a timeout the server did not report", got)
	}
	lines := strings.Split(strings.TrimSpace(got), "\n")
	if len(lines) != 4 || !strings.HasSuffix(strings.TrimSpace(lines[2]), "held") || strings.Contains(lines[3], "held") {
		t.Errorf("output = %q, want tool_call row to end \"held\" and the unheld row to have an empty HOLD", got)
	}
}

// TestApprovalHostEscaped: the host a run raised prints with its control bytes escaped, so it cannot move the
// cursor or rewrite the row an approver reads.
func TestApprovalHostEscaped(t *testing.T) {
	a := types.ApprovalRequest{RequestedScope: json.RawMessage(`{"host":"evil.example\u001b[2K\rgood.example"}`)}
	if got, want := approvalHost(a), `evil.example\x1b[2K\rgood.example`; got != want {
		t.Errorf("approvalHost = %q, want %q", got, want)
	}
}

// TestApprovalsGetCmd_RequiresRunFlag: `approvals get` has no server-side
// get-by-id endpoint to fall back on, so --run is mandatory, not optional.
func TestApprovalsGetCmd_RequiresRunFlag(t *testing.T) {
	if err := execCmd(t, "approval", "get", uuid.New().String(), "--token", "tok"); err == nil {
		t.Error("expected error when --run is missing, got nil")
	}
}

// TestApprovalsGetCmd_FindsByIDWithinRun exercises the actual lookup: the
// server has no GET /approvals/{id}, so `get` must list --run's approvals
// and find the matching ID itself.
func TestApprovalsGetCmd_FindsByIDWithinRun(t *testing.T) {
	runID := uuid.New()
	wantID := uuid.New()
	srv := newCmdServer(t, http.StatusOK, []types.ApprovalRequest{
		{ID: uuid.New(), RunID: runID, State: types.ApprovalPending},
		{ID: wantID, RunID: runID, Kind: types.ApprovalEgressDomain, State: types.ApprovalPending,
			RequestedScope: json.RawMessage(`{"host":"api.example.com"}`)},
	})
	out := &strings.Builder{}
	root := rootCmd()
	root.SetArgs([]string{"approval", "get", wantID.String(), "--run", runID.String(), "--url", srv.URL, "--token", "tok"})
	root.SetOut(out)
	root.SetErr(&strings.Builder{})
	if err := root.Execute(); err != nil {
		t.Fatalf("approvals get returned error: %v", err)
	}
	got := out.String()
	if !strings.Contains(got, wantID.String()) || !strings.Contains(got, "api.example.com") {
		t.Errorf("output = %q, want it to name %s and its host", got, wantID)
	}

	q, err := url.ParseQuery(srv.last().query)
	if err != nil {
		t.Fatalf("parse query %q: %v", srv.last().query, err)
	}
	if got := q.Get("run_id"); got != runID.String() {
		t.Errorf("run_id query = %q, want %s", got, runID)
	}
}

// TestApprovalGetShowsMCPCall: `approval get` prints the tool, the server and the call's arguments for an MCP
// call row, and every digit of every number survives: adjacent integers past 2^53 and a decimal a float64
// cannot keep. A server that sends call_text is read as sent; an older one gets the same text made from the
// raw scope, never through a float.
func TestApprovalGetShowsMCPCall(t *testing.T) {
	args := json.RawMessage(`{"ids":[9007199254740993,9007199254740995],"price":1.0000000000000001}`)
	scope := types.MCPCallScope{Tool: "mcp__jira__delete_issue", MCPServer: "jira", MCPHost: "jira.example.com", Arguments: args}
	key, err := scope.ComputeKey()
	if err != nil {
		t.Fatal(err)
	}
	scope.CallSHA256 = key
	raw, _ := json.Marshal(scope)
	runID, id := uuid.New(), uuid.New()
	for name, text := range map[string]*types.MCPCallText{"server text": types.MCPCallTextOf(raw), "older server": nil} {
		t.Run(name, func(t *testing.T) {
			srv := newCmdServer(t, http.StatusOK, []types.ApprovalRequest{
				{ID: id, RunID: runID, Kind: types.ApprovalToolCall, State: types.ApprovalPending, RequestedScope: raw, CallText: text},
			})
			out := &strings.Builder{}
			root := rootCmd()
			root.SetArgs([]string{"approval", "get", id.String(), "--run", runID.String(), "--url", srv.URL, "--token", "tok"})
			root.SetOut(out)
			root.SetErr(&strings.Builder{})
			if err := root.Execute(); err != nil {
				t.Fatalf("approval get: %v", err)
			}
			got := out.String()
			for _, want := range []string{"TOOL:", "mcp__jira__delete_issue", "SERVER:", "jira.example.com", "ARGUMENTS:", "9007199254740993", "9007199254740995", "1.0000000000000001"} {
				if !strings.Contains(got, want) {
					t.Errorf("output lacks %q:\n%s", want, got)
				}
			}
		})
	}
}

// TestApprovalGetNamesTheRawMCPTool: Claude Code shows every rune outside [A-Za-z0-9_-] as "_", so the
// tools delete.issue and delete_issue of one server share the display name mcp__jira__delete_issue, and the
// call key binds the raw name. `approval get` prints the raw name on its own line, so two such calls read
// differently.
func TestApprovalGetNamesTheRawMCPTool(t *testing.T) {
	runID := uuid.New()
	get := func(rawTool, mcpTool string) string {
		scope := types.MCPCallScope{Tool: "mcp__jira__delete_issue", MCPServer: "jira", MCPTool: mcpTool, Arguments: json.RawMessage(`{"id":1}`)}
		key, err := types.MCPCallKey("jira", rawTool, scope.Arguments, nil)
		if err != nil {
			t.Fatal(err)
		}
		scope.CallSHA256 = key
		raw, _ := json.Marshal(scope)
		id := uuid.New()
		srv := newCmdServer(t, http.StatusOK, []types.ApprovalRequest{
			{ID: id, RunID: runID, Kind: types.ApprovalToolCall, State: types.ApprovalPending, RequestedScope: raw},
		})
		out := &strings.Builder{}
		root := rootCmd()
		root.SetArgs([]string{"approval", "get", id.String(), "--run", runID.String(), "--url", srv.URL, "--token", "tok"})
		root.SetOut(out)
		root.SetErr(&strings.Builder{})
		if err := root.Execute(); err != nil {
			t.Fatalf("approval get: %v", err)
		}
		return out.String()
	}
	dotted, underscored := get("delete.issue", "delete.issue"), get("delete_issue", "")
	if !strings.Contains(dotted, "\nSERVER TOOL: \"delete.issue\"\n") {
		t.Errorf("dotted call output lacks its raw tool line:\n%s", dotted)
	}
	if !strings.Contains(underscored, "\nSERVER TOOL: \"delete_issue\"\n") {
		t.Errorf("underscored call output lacks its raw tool line (the display name less its prefix):\n%s", underscored)
	}
	// The key lines differ only through the raw tool and the key itself; the raw lines must differ.
	line := func(out string) string {
		for _, l := range strings.Split(out, "\n") {
			if strings.HasPrefix(l, "SERVER TOOL:") {
				return l
			}
		}
		return ""
	}
	if line(dotted) == "" || line(dotted) == line(underscored) {
		t.Errorf("two different tools read the same: %q and %q", line(dotted), line(underscored))
	}
}

// TestApprovalGetEscapesMCPTerminalControls: the raw tool name comes from the remote server and the arguments
// from the agent, so `approval get` must not let either clear the screen, start a line of its own or reorder
// text. The names print quoted with every control and non-ASCII rune escaped; a bidi control inside an
// argument string prints as its \u escape, which means the same string.
func TestApprovalGetEscapesMCPTerminalControls(t *testing.T) {
	runID, id := uuid.New(), uuid.New()
	hostile := "x\x1b[2J\r\nTOOL:      forged\u202eevil"
	args := json.RawMessage(`{"note":"a\u202eb\u001b[2Jc"}`)
	scope := types.MCPCallScope{Tool: "mcp__jira__x", MCPServer: "jira", MCPTool: hostile, Arguments: args}
	key, err := scope.ComputeKey()
	if err != nil {
		t.Fatal(err)
	}
	scope.CallSHA256 = key
	raw, _ := json.Marshal(scope)
	srv := newCmdServer(t, http.StatusOK, []types.ApprovalRequest{
		{ID: id, RunID: runID, Kind: types.ApprovalToolCall, State: types.ApprovalPending, RequestedScope: raw},
	})
	out := &strings.Builder{}
	root := rootCmd()
	root.SetArgs([]string{"approval", "get", id.String(), "--run", runID.String(), "--url", srv.URL, "--token", "tok"})
	root.SetOut(out)
	root.SetErr(&strings.Builder{})
	if err := root.Execute(); err != nil {
		t.Fatalf("approval get: %v", err)
	}
	got := out.String()
	for _, bad := range []string{"\x1b", "\r", "\u202e"} {
		if strings.Contains(got, bad) {
			t.Errorf("output holds the raw control %q:\n%q", bad, got)
		}
	}
	for _, line := range strings.Split(got, "\n") {
		if strings.HasPrefix(line, "TOOL:      forged") {
			t.Errorf("the tool name started a line of its own: %q", line)
		}
	}
	for _, want := range []string{`\x1b[2J\r\nTOOL:      forged\u202eevil"`, `a\u202eb`} {
		if !strings.Contains(got, want) {
			t.Errorf("output lacks the escaped form %s:\n%s", want, got)
		}
	}
}

// TestApprovalsGetCmd_NotFound: the ID isn't in --run's approvals.
func TestApprovalsGetCmd_NotFound(t *testing.T) {
	srv := newCmdServer(t, http.StatusOK, []types.ApprovalRequest{
		{ID: uuid.New(), RunID: uuid.New(), State: types.ApprovalPending},
	})
	err := execCmd(t, "approval", "get", uuid.New().String(), "--run", uuid.New().String(),
		"--url", srv.URL, "--token", "tok")
	if err == nil {
		t.Error("expected error for an approval id not found in --run, got nil")
	}
}

// approve/deny take exactly one positional arg.
func TestApproveCmd_RequiresExactlyOneArg(t *testing.T) {
	if err := execCmd(t, "approval", "approve", "--token", "tok"); err == nil {
		t.Error("expected error when approval id is missing, got nil")
	}
}

// --scope/--until must reach the wire as decision_scope/decision_expires_at —
// the same two-line assignment exists in both approvalDecisionCmd's RunE and
// the SDK's Approve/Deny, so this is the one check that would catch either
// dropping it.
func TestApproveCmd_WithScopeAndUntil(t *testing.T) {
	srv := newCmdServer(t, http.StatusOK, types.ApprovalRequest{
		ID: uuid.New(), State: types.ApprovalApproved,
	})

	apID := uuid.New()
	before := time.Now()
	err := execCmd(t, "approval", "approve", apID.String(), "--url", srv.URL, "--token", "tok",
		"--scope", "until", "--until", "2h")
	if err != nil {
		t.Fatalf("approve returned error: %v", err)
	}
	var body map[string]any
	_ = json.Unmarshal(srv.last().body, &body)
	if body["decision_scope"] != "until" {
		t.Errorf("decision_scope = %v, want %q", body["decision_scope"], "until")
	}
	got, _ := body["decision_expires_at"].(string)
	expiresAt, err := time.Parse(time.RFC3339, got)
	if err != nil {
		t.Fatalf("decision_expires_at %q did not parse as RFC3339: %v", got, err)
	}
	if d := expiresAt.Sub(before); d < 90*time.Minute || d > 150*time.Minute {
		t.Errorf("decision_expires_at = %s, want ~2h after %s", expiresAt, before)
	}
}

// A bare --scope (no --until) must not touch decision_expires_at — the server
// rejects an until-less until, but ScopeOnce/ScopeRun/ScopeAlways have none.
func TestApproveCmd_WithScopeOnly(t *testing.T) {
	srv := newCmdServer(t, http.StatusOK, types.ApprovalRequest{
		ID: uuid.New(), State: types.ApprovalApproved,
	})

	if err := execCmd(t, "approval", "approve", uuid.New().String(), "--url", srv.URL, "--token", "tok",
		"--scope", "once"); err != nil {
		t.Fatalf("approve returned error: %v", err)
	}
	var body map[string]any
	_ = json.Unmarshal(srv.last().body, &body)
	if body["decision_scope"] != "once" {
		t.Errorf("decision_scope = %v, want %q", body["decision_scope"], "once")
	}
	if _, present := body["decision_expires_at"]; present {
		t.Errorf("decision_expires_at present with no --until: %v", body["decision_expires_at"])
	}
}

func TestParseDecisionUntil(t *testing.T) {
	t.Run("duration", func(t *testing.T) {
		before := time.Now()
		got, err := parseDecisionUntil("2h")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if d := got.Sub(before); d < 90*time.Minute || d > 150*time.Minute {
			t.Errorf("got %s, want ~2h after %s", got, before)
		}
	})
	t.Run("RFC3339", func(t *testing.T) {
		want := time.Now().Add(48 * time.Hour).Truncate(time.Second).UTC()
		got, err := parseDecisionUntil(want.Format(time.RFC3339))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !got.Equal(want) {
			t.Errorf("got %s, want %s", got, want)
		}
	})
	t.Run("garbage", func(t *testing.T) {
		if _, err := parseDecisionUntil("not-a-time"); err == nil {
			t.Error("expected error for unparseable --until, got nil")
		}
	})
}

// --------------------------------------------------------------------------
// audit command
// --------------------------------------------------------------------------

func TestAuditCmd_BuildsQuery(t *testing.T) {
	srv := newCmdServer(t, http.StatusOK, []types.AuditEvent{{Action: "run.create", Outcome: "success"}}, withRunLookup)

	runID := uuid.New()
	// Positional run id, like the sibling commands (run get, approve, attach).
	if err := execCmd(t, "audit", runID.String(), "--url", srv.URL, "--token", "tok"); err != nil {
		t.Fatalf("audit returned error: %v", err)
	}
	got := srv.last()
	if got.method != http.MethodGet || got.path != "/api/v1/audit" {
		t.Errorf("got %s %s, want GET /api/v1/audit", got.method, got.path)
	}
	if got.query != "run_id="+runID.String() {
		t.Errorf("query = %q, want run_id=%s", got.query, runID)
	}
}

// The --run flag is gone: the run id is positional only.
func TestAuditCmd_RunFlagRemoved(t *testing.T) {
	srv := newCmdServer(t, http.StatusOK, []types.AuditEvent{}, withRunLookup)

	err := execCmd(t, "audit", "--run", uuid.New().String(), "--url", srv.URL, "--token", "tok")
	if err == nil {
		t.Fatal("expected an error for the removed --run flag, got nil")
	}
	if !strings.Contains(err.Error(), "unknown flag: --run") {
		t.Errorf("error = %q, want unknown flag: --run", err)
	}
	srv.mu.Lock()
	n := len(srv.reqs)
	srv.mu.Unlock()
	if n != 0 {
		t.Errorf("server saw %d requests, want 0", n)
	}
}

// audit needs a run id; without one it fails before any request.
func TestAuditCmd_RequiresRun(t *testing.T) {
	srv := newCmdServer(t, http.StatusOK, []types.AuditEvent{})

	err := execCmd(t, "audit", "--url", srv.URL, "--token", "tok")
	if err == nil {
		t.Fatal("expected error when run id missing, got nil")
	}
	if !strings.Contains(err.Error(), "run id is required") {
		t.Errorf("error = %q, want run id is required", err)
	}
	srv.mu.Lock()
	n := len(srv.reqs)
	srv.mu.Unlock()
	if n != 0 {
		t.Errorf("server saw %d requests, want 0", n)
	}
}

// TestAuditCmd_LimitOffsetFlagsPage pins core fix: before this,
// `wardyn audit` had no way to page past the per-run 1000-event cap, so a run
// with more events than that silently dropped its newest ones (including
// run.complete) with no flag to ask for the rest.
func TestAuditCmd_LimitOffsetFlagsPage(t *testing.T) {
	srv := newCmdServer(t, http.StatusOK, []types.AuditEvent{{Action: "run.create", Outcome: "success"}}, withRunLookup)
	runID := uuid.New()
	if err := execCmd(t, "audit", runID.String(), "--limit", "5", "--offset", "10", "--url", srv.URL, "--token", "tok"); err != nil {
		t.Fatalf("audit returned error: %v", err)
	}
	got := srv.last().query
	if !strings.Contains(got, "limit=5") || !strings.Contains(got, "offset=10") {
		t.Errorf("query = %q, want limit=5 and offset=10", got)
	}
}

// TestAuditCmd_FilterFlagsReachServer pins the "documented filter flags" half
// of fix: docs/sdk.md already claimed the CLI mirrors the server's
// since/until/action_prefix/actor_type/outcome predicates, but auditCmd had no
// such flags at all — the doc overclaimed. This locks the flags to the wire.
func TestAuditCmd_FilterFlagsReachServer(t *testing.T) {
	srv := newCmdServer(t, http.StatusOK, []types.AuditEvent{}, withRunLookup)
	runID := uuid.New()
	err := execCmd(t, "audit", runID.String(),
		"--since", "2026-01-01T00:00:00Z", "--until", "2026-02-01T00:00:00Z",
		"--action-prefix", "egress.", "--actor-type", "agent", "--outcome", "denied",
		"--url", srv.URL, "--token", "tok")
	if err != nil {
		t.Fatalf("audit returned error: %v", err)
	}
	q, perr := url.ParseQuery(srv.last().query)
	if perr != nil {
		t.Fatalf("parse query %q: %v", srv.last().query, perr)
	}
	for k, want := range map[string]string{
		"since": "2026-01-01T00:00:00Z", "until": "2026-02-01T00:00:00Z",
		"action_prefix": "egress.", "actor_type": "agent", "outcome": "denied",
	} {
		if got := q.Get(k); got != want {
			t.Errorf("query %s = %q, want %q (full query: %s)", k, got, want, srv.last().query)
		}
	}
}

// TestAuditCmd_TruncatedPageWarnsOnStderr pins that a truncated page (server
// sets X-Wardyn-Truncated) is surfaced, not silently indistinguishable from a
// complete trail. The warning goes to
// cmd.ErrOrStderr(), never mixed into the events themselves: emitJSON encodes
// straight from the server-decoded slice, so there is no string path by which
// this text could land inside the --json array.
func TestAuditCmd_TruncatedPageWarnsOnStderr(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// The run lookup auditCmd makes first (see withRunLookup): it must not
		// carry the truncation header, or this test would pass on the wrong
		// response.
		if r.Method == http.MethodGet && isRunLookupPath(r.URL.Path) {
			_ = json.NewEncoder(w).Encode(types.AgentRun{ID: uuid.New(), State: types.RunRunning})
			return
		}
		w.Header().Set("X-Wardyn-Truncated", "true")
		_ = json.NewEncoder(w).Encode([]types.AuditEvent{{Action: "run.create", Outcome: "success"}})
	}))
	t.Cleanup(srv.Close)

	root := rootCmd()
	errBuf := &strings.Builder{}
	root.SetArgs([]string{"audit", uuid.New().String(), "--limit", "1", "--json", "--url", srv.URL, "--token", "tok"})
	root.SetOut(&strings.Builder{})
	root.SetErr(errBuf)
	if err := root.Execute(); err != nil {
		t.Fatalf("audit returned error: %v", err)
	}
	if !strings.Contains(errBuf.String(), "truncated") || !strings.Contains(errBuf.String(), "--offset=1") {
		t.Errorf("stderr = %q, want a truncation warning naming --offset=1", errBuf.String())
	}
}

// --------------------------------------------------------------------------
// logTail (`wardyn run logs`)
// --------------------------------------------------------------------------

// trailFetch serves a run's audit trail newest first in pages of size, as the server does for ?order=desc, and
// says whether more remain. trail is oldest first; a test changes it between polls.
func trailFetch(trail *[]types.AuditEvent, size int, calls *int) logFetch {
	return func(offset int) ([]types.AuditEvent, bool, error) {
		if calls != nil {
			*calls++
		}
		desc := slices.Clone(*trail)
		slices.Reverse(desc)
		if offset > len(desc) {
			offset = len(desc)
		}
		page := desc[offset:]
		if len(page) > size {
			return page[:size], true, nil
		}
		return page, false, nil
	}
}

func logIDs(events []types.AuditEvent) []string {
	var out []string
	for _, e := range events {
		out = append(out, e.Action)
	}
	return out
}

// TestLogTail_Poll_PrintsEachEventOnceOldestFirst: a poll returns what no earlier poll returned, oldest first,
// and stops reading at the first event it has seen, so a quiet poll costs one read however long the trail is.
func TestLogTail_Poll_PrintsEachEventOnceOldestFirst(t *testing.T) {
	t0 := time.Date(2026, 8, 20, 12, 0, 0, 0, time.UTC)
	ev := func(action string) types.AuditEvent {
		return types.AuditEvent{ID: uuid.New(), Time: t0, Action: action}
	}
	trail := []types.AuditEvent{ev("a"), ev("b"), ev("c")}
	calls := 0
	var tail logTail

	got, err := tail.poll(trailFetch(&trail, 1000, &calls))
	if err != nil || !slices.Equal(logIDs(got), []string{"a", "b", "c"}) {
		t.Fatalf("first poll = %v, %v, want a b c", logIDs(got), err)
	}
	calls = 0
	if got, _ = tail.poll(trailFetch(&trail, 2, &calls)); len(got) != 0 || calls != 1 {
		t.Errorf("quiet poll = %v after %d reads, want nothing after one read", logIDs(got), calls)
	}
	trail = append(trail, ev("d"), ev("e"), ev("f"))
	if got, _ = tail.poll(trailFetch(&trail, 2, nil)); !slices.Equal(logIDs(got), []string{"d", "e", "f"}) {
		t.Errorf("poll across pages = %v, want d e f once, oldest first", logIDs(got))
	}
}

// TestLogTail_Poll_FindsAnEventStoredLateWhateverItsTime: the server pages by chain seq, and a spooled event is
// stored after newer ones with the time it was stamped with long before. Its place in the trail, not its time,
// is what the poll reads.
func TestLogTail_Poll_FindsAnEventStoredLateWhateverItsTime(t *testing.T) {
	t0 := time.Now().UTC().Truncate(time.Second)
	newest := types.AuditEvent{ID: uuid.New(), Time: t0.Add(30 * time.Second), Action: "newest"}
	trail := []types.AuditEvent{{ID: uuid.New(), Time: t0, Action: "first"}, newest}
	var tail logTail
	if _, err := tail.poll(trailFetch(&trail, 1000, nil)); err != nil {
		t.Fatal(err)
	}
	trail = append(trail, types.AuditEvent{ID: uuid.New(), Time: t0.Add(-time.Minute), Action: "replayed"})
	if got, _ := tail.poll(trailFetch(&trail, 1000, nil)); !slices.Equal(logIDs(got), []string{"replayed"}) {
		t.Errorf("poll = %v, want just the replayed event", logIDs(got))
	}
}

// TestLogTail_Poll_SurvivesRetentionDroppingTheOldestRows: retention can remove the oldest rows between polls,
// which shortens the trail from the front. A position counted from the start would then run ahead of the trail
// and skip the next event for good; nothing here is counted from the start.
func TestLogTail_Poll_SurvivesRetentionDroppingTheOldestRows(t *testing.T) {
	ev := func(action string) types.AuditEvent {
		return types.AuditEvent{ID: uuid.New(), Time: time.Now().UTC(), Action: action}
	}
	old, recent := ev("old"), ev("recent")
	trail := []types.AuditEvent{old, recent}
	var tail logTail
	if got, _ := tail.poll(trailFetch(&trail, 1000, nil)); len(got) != 2 {
		t.Fatalf("first poll = %v, want both events", logIDs(got))
	}
	trail = append(slices.Clone(trail[1:]), ev("appended")) // old is dropped, one event is appended
	if got, _ := tail.poll(trailFetch(&trail, 1000, nil)); !slices.Equal(logIDs(got), []string{"appended"}) {
		t.Errorf("poll after the prune = %v, want just the appended event", logIDs(got))
	}
	trail = []types.AuditEvent{ev("only")} // the newest event seen is gone too
	if got, _ := tail.poll(trailFetch(&trail, 1000, nil)); !slices.Equal(logIDs(got), []string{"only"}) {
		t.Errorf("poll after every seen event was dropped = %v, want the one event there is", logIDs(got))
	}
}

// TestLogTail_Poll_ReturnsAnEventOnceWhenRowsShiftBetweenPages: rows appended between two page reads move the
// older events down, so one event can be on both pages.
func TestLogTail_Poll_ReturnsAnEventOnceWhenRowsShiftBetweenPages(t *testing.T) {
	ev := func(action string) types.AuditEvent {
		return types.AuditEvent{ID: uuid.New(), Time: time.Now().UTC(), Action: action}
	}
	trail := []types.AuditEvent{ev("a"), ev("b"), ev("c")}
	inner := trailFetch(&trail, 2, nil)
	reads := 0
	var tail logTail
	got, err := tail.poll(func(offset int) ([]types.AuditEvent, bool, error) {
		reads++
		if reads == 2 {
			trail = append(trail, ev("late")) // lands between the first page and the second
		}
		return inner(offset)
	})
	if err != nil || !slices.Equal(logIDs(got), []string{"a", "b", "c"}) {
		t.Errorf("poll = %v, %v, want a b c once each", logIDs(got), err)
	}
}

// TestLogTail_Poll_SurvivesRetentionDroppingRowsBetweenPages: the oldest rows can go between two page reads of one
// poll as well. Pages are counted from the newest end, which retention never touches, so nothing is skipped.
func TestLogTail_Poll_SurvivesRetentionDroppingRowsBetweenPages(t *testing.T) {
	ev := func(action string) types.AuditEvent {
		return types.AuditEvent{ID: uuid.New(), Time: time.Now().UTC(), Action: action}
	}
	trail := []types.AuditEvent{ev("a"), ev("b"), ev("c"), ev("d"), ev("e")}
	inner := trailFetch(&trail, 2, nil)
	reads := 0
	var tail logTail
	got, err := tail.poll(func(offset int) ([]types.AuditEvent, bool, error) {
		reads++
		if reads == 2 {
			trail = trail[2:] // a and b are dropped between the first page and the second
		}
		return inner(offset)
	})
	if err != nil || !slices.Equal(logIDs(got), []string{"c", "d", "e"}) {
		t.Errorf("poll = %v, %v, want c d e: the rows still there, each once", logIDs(got), err)
	}
}

func TestLogTail_Poll_ReturnsTheFetchError(t *testing.T) {
	var tail logTail
	boom := errors.New("boom")
	if got, err := tail.poll(func(int) ([]types.AuditEvent, bool, error) { return nil, false, boom }); !errors.Is(err, boom) || got != nil {
		t.Errorf("poll = %v, %v, want the fetch error", got, err)
	}
}

// logsTrailServer serves one run's audit trail and state as the daemon does: newest first for ?order=desc, paged
// by offset, and applying since. change runs under the lock on each audit read, with its 1-based number, before
// the answer is built; the run reads as completed once completedAfter audit reads have been served.
func logsTrailServer(t *testing.T, runID uuid.UUID, trail *[]types.AuditEvent, completedAfter int, change func(poll int)) *httptest.Server {
	t.Helper()
	var mu sync.Mutex
	polls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		mu.Lock()
		defer mu.Unlock()
		if !strings.HasPrefix(r.URL.Path, "/api/v1/audit") {
			state := types.RunRunning
			if polls >= completedAfter {
				state = types.RunCompleted
			}
			_ = json.NewEncoder(w).Encode(types.AgentRun{ID: runID, State: state})
			return
		}
		polls++
		change(polls)
		var since time.Time
		if v := r.URL.Query().Get("since"); v != "" {
			since, _ = time.Parse(time.RFC3339, v)
		}
		offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
		var match []types.AuditEvent
		for _, e := range *trail {
			if !e.Time.Before(since) {
				match = append(match, e)
			}
		}
		if r.URL.Query().Get("order") == "desc" {
			slices.Reverse(match)
		}
		_ = json.NewEncoder(w).Encode(match[min(offset, len(match)):])
	}))
	t.Cleanup(srv.Close)
	return srv
}

func wantEachPrintedOnce(t *testing.T, out string, actions ...string) {
	t.Helper()
	for _, want := range actions {
		if n := strings.Count(out, want); n != 1 {
			t.Errorf("%s printed %d times, want once:\n%s", want, n, out)
		}
	}
}

// TestLogsCmd_FollowFindsAReplayedEventOlderThanTheNewestOne: an audit event the daemon spooled and stored
// after newer ones keeps its original time. Twenty seconds separate it from the newest event already printed,
// so a time window behind that event would have passed it for good; following by what was printed finds it.
func TestLogsCmd_FollowFindsAReplayedEventOlderThanTheNewestOne(t *testing.T) {
	runID := uuid.New()
	t0 := time.Now().UTC().Truncate(time.Second)
	ev := func(action string, after time.Duration) types.AuditEvent {
		return types.AuditEvent{ID: uuid.New(), Time: t0.Add(after), Action: action, Outcome: "success"}
	}
	trail := []types.AuditEvent{ev("run.dispatch", 0), ev("egress.decision", 20*time.Second)}
	shortCompletionWait(t) // this trail never gets a run.complete
	srv := logsTrailServer(t, runID, &trail, 3, func(poll int) {
		if poll == 2 { // the spool drains: stored last, stamped long ago
			trail = append(trail, ev("credential.mint", time.Second))
		}
	})
	out, err := runCmdWithTimeout(t, func(root *cobra.Command) {
		root.SetArgs([]string{"run", "logs", runID.String(), "--interval", "1ms", "--url", srv.URL, "--token", "tok"})
	})
	if err != nil {
		t.Fatalf("run logs returned error: %v", err)
	}
	wantEachPrintedOnce(t, out, "run.dispatch", "egress.decision", "credential.mint")
}

// TestLogsCmd_FollowKeepsPrintingAfterRetentionDropsTheOldestRows: retention removes the oldest event between two
// polls and one event is appended. The trail is two events long again, which is where a position counted from
// the start would sit, so it would skip the appended event for good; following by what was printed does not.
// A live run keeps its partitions, so the case that matters is a finished run: the follower is draining the
// completion and teardown events after the state flipped when an old partition goes.
func TestLogsCmd_FollowKeepsPrintingAfterRetentionDropsTheOldestRows(t *testing.T) {
	for _, tc := range []struct {
		name           string
		completedAfter int
	}{
		{"a run that finished before the follower's second read", 0},
		{"a run that finishes while it follows", 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runID := uuid.New()
			t0 := time.Now().UTC().Truncate(time.Second)
			ev := func(action string, ago time.Duration) types.AuditEvent {
				return types.AuditEvent{ID: uuid.New(), Time: t0.Add(-ago), Action: action, Outcome: "success"}
			}
			trail := []types.AuditEvent{ev("run.dispatch", 3*time.Minute), ev("run.complete", 2*time.Minute)}
			srv := logsTrailServer(t, runID, &trail, tc.completedAfter, func(poll int) {
				if poll == 2 { // the oldest row is dropped and the teardown event is appended
					trail = append(slices.Clone(trail[1:]), ev("run.teardown", 0))
				}
			})
			out, err := runCmdWithTimeout(t, func(root *cobra.Command) {
				root.SetArgs([]string{"run", "logs", runID.String(), "--interval", "1ms", "--url", srv.URL, "--token", "tok"})
			})
			if err != nil {
				t.Fatalf("run logs returned error: %v", err)
			}
			wantEachPrintedOnce(t, out, "run.dispatch", "run.complete", "run.teardown")
		})
	}
}

// TestLogsCmd_FollowStopsAtTerminalState drives the real cobra command: two
// audit-event polls plus a run whose state flips to COMPLETED must print
// both events, exactly once each, and return without hanging.
func TestLogsCmd_FollowStopsAtTerminalState(t *testing.T) {
	shortCompletionWait(t) // this trail never gets a run.complete
	runID := uuid.New()
	t0 := time.Now().UTC().Truncate(time.Second)
	var pollN int
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasPrefix(r.URL.Path, "/api/v1/audit"):
			mu.Lock()
			n := pollN
			pollN++
			mu.Unlock()
			if n == 0 {
				_ = json.NewEncoder(w).Encode([]types.AuditEvent{{ID: uuid.New(), Time: t0, Action: "run.dispatch", Outcome: "success"}})
				return
			}
			_ = json.NewEncoder(w).Encode([]types.AuditEvent{})
		case strings.Contains(r.URL.Path, "/api/v1/runs/"):
			_ = json.NewEncoder(w).Encode(types.AgentRun{ID: runID, State: types.RunCompleted})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	out, err := runCmdWithTimeout(t, func(root *cobra.Command) {
		root.SetArgs([]string{"run", "logs", runID.String(), "--interval", "1ms", "--url", srv.URL, "--token", "tok"})
	})
	if err != nil {
		t.Fatalf("run logs returned error: %v", err)
	}
	if !strings.Contains(out, "run.dispatch") {
		t.Errorf("run logs output = %q, want it to contain the dispatched event", out)
	}
	if got := strings.Count(out, "run.dispatch"); got != 1 {
		t.Errorf("run.dispatch printed %d times, want exactly 1 (no duplicate re-poll)", got)
	}
}

// TestLogsCmd_UnknownRunErrorsInsteadOfHanging: the audit endpoint answers
// 200 [] for a run id it has never seen, so an unknown/typo'd id — or an
// unauthorized caller, or a persistently 5xx-ing server — only ever surfaces
// through GetRun. Swallowing that error left the follow loop polling an empty
// trail forever with nothing printed and no exit.
func TestLogsCmd_UnknownRunErrorsInsteadOfHanging(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasPrefix(r.URL.Path, "/api/v1/audit") {
			_ = json.NewEncoder(w).Encode([]types.AuditEvent{})
			return
		}
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "run not found"})
	}))
	t.Cleanup(srv.Close)

	if _, err := runCmdWithTimeout(t, func(root *cobra.Command) {
		root.SetArgs([]string{"run", "logs", uuid.New().String(), "--interval", "1ms", "--url", srv.URL, "--token", "tok"})
	}); err == nil {
		t.Fatal("run logs returned nil for an unknown run id, want the GetRun 404 propagated")
	}
}

// runCmdWithTimeout builds rootCmd(), lets configure set its args/flags, and
// executes it with output captured (runLogsCmd writes via cmd.OutOrStdout()).
// It doubles as the timeout backstop for a follow loop that fails to exit.
func runCmdWithTimeout(t *testing.T, configure func(root *cobra.Command)) (string, error) {
	t.Helper()
	root := rootCmd()
	configure(root)
	out := &strings.Builder{}
	root.SetOut(out)
	root.SetErr(&strings.Builder{})
	done := make(chan error, 1)
	go func() { done <- root.Execute() }()
	select {
	case err := <-done:
		return out.String(), err
	// Long enough that a loaded runner is not read as a hang (#1453).
	case <-time.After(30 * time.Second):
		t.Fatal("command did not return within 30s — follow loop likely never exited")
		return "", nil
	}
}

// --------------------------------------------------------------------------
// run kill subcommand (kill is now a child of the consolidated `run` noun)
// --------------------------------------------------------------------------

func TestKillCmd(t *testing.T) {
	// KillRun replies with a JSON body (id + final state), which the SDK decodes;
	// an empty 202 body would leave the decode a no-op, so return a real one.
	runID := uuid.New()
	srv := newCmdServer(t, http.StatusAccepted, map[string]any{"id": runID, "state": types.RunKilled})

	if err := execCmd(t, "run", "kill", runID.String(), "--url", srv.URL, "--token", "tok"); err != nil {
		t.Fatalf("run kill returned error: %v", err)
	}
	got := srv.last()
	want := "/api/v1/runs/" + runID.String() + "/kill"
	if got.method != http.MethodPost || got.path != want {
		t.Errorf("got %s %s, want POST %s", got.method, got.path, want)
	}
}

// A kill is answered only after the server's teardown, so `run kill` outwaits the deadline and the header
// wait other calls get. One that still gets no answer is an error that never reads as a finished kill.
func TestKillCmd_WaitsForASlowTeardown(t *testing.T) {
	runID := uuid.New()
	var headersFirst atomic.Bool // the status goes out at once and only the body waits for the teardown
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if headersFirst.Load() {
			w.WriteHeader(http.StatusAccepted)
			w.(http.Flusher).Flush()
		}
		time.Sleep(300 * time.Millisecond)
		if !headersFirst.Load() {
			w.WriteHeader(http.StatusAccepted)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"id": runID, "state": types.RunKilled})
	}))
	t.Cleanup(srv.Close)
	kill := func() (string, error) {
		cmd := runKillCmd(func() *sdk.Client {
			hc := orgClient(srv.URL, 50*time.Millisecond)
			hc.Transport = withHeaderWait(headerBoundTransport, 50*time.Millisecond)
			return &sdk.Client{BaseURL: srv.URL, Token: "tok", HTTPClient: hc}
		})
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs([]string{runID.String()})
		err := cmd.Execute()
		return out.String(), err
	}

	if out, err := kill(); err != nil || !strings.Contains(out, "kill requested for run "+runID.String()) {
		t.Fatalf("slow kill: out %q, err %v; want success", out, err)
	}

	old := killWait
	killWait = 50 * time.Millisecond
	t.Cleanup(func() { killWait = old })
	for _, first := range []bool{false, true} {
		headersFirst.Store(first)
		out, err := kill()
		if err == nil || !strings.Contains(err.Error(), "wardyn run get "+runID.String()) || exitCodeFor(err) != 5 {
			t.Fatalf("unanswered kill (headers first: %v): err %v; want a transport error naming run get", first, err)
		}
		if strings.Contains(out, "kill requested") {
			t.Errorf("unanswered kill (headers first: %v) printed %q", first, out)
		}
	}
}

// An answer cut off inside its body, or one that says nothing about the run, leaves the kill's outcome unknown: exit 5
// and the run-get hint, never a finished kill. A refusal by the server keeps its own exit code.
func TestKillCmd_UnreadableAnswer(t *testing.T) {
	runID := uuid.New()
	for name, tc := range map[string]struct {
		answer func(w http.ResponseWriter)
		code   int
	}{
		"cut off": {func(w http.ResponseWriter) {
			w.Header().Set("Content-Length", "200")
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte(`{"id":"`))
		}, 5},
		"empty":        {func(w http.ResponseWriter) { w.WriteHeader(http.StatusAccepted) }, 5},
		"not JSON":     {func(w http.ResponseWriter) { w.WriteHeader(http.StatusAccepted); _, _ = w.Write([]byte("<html>")) }, 5},
		"server error": {func(w http.ResponseWriter) { w.WriteHeader(http.StatusInternalServerError) }, 4},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { tc.answer(w) }))
			t.Cleanup(srv.Close)
			out, err := runCmdWithTimeout(t, func(root *cobra.Command) {
				root.SetArgs([]string{"run", "kill", runID.String(), "--url", srv.URL, "--token", "tok"})
			})
			if err == nil || exitCodeFor(err) != tc.code {
				t.Fatalf("err %v, exit %d; want exit %d", err, exitCodeFor(err), tc.code)
			}
			if hint := strings.Contains(err.Error(), "wardyn run get "+runID.String()); hint != (tc.code == 5) {
				t.Errorf("err %v: run get hint %v", err, hint)
			}
			if strings.Contains(out, "kill requested") {
				t.Errorf("printed %q", out)
			}
		})
	}
}

// A non-UUID run id is rejected client-side before any request (the SDK's typed
// path takes a uuid.UUID; the CLI parses the positional arg up front).
func TestKillCmd_RejectsNonUUID(t *testing.T) {
	srv := newCmdServer(t, http.StatusAccepted, nil)

	err := execCmd(t, "run", "kill", "run-77", "--url", srv.URL, "--token", "tok")
	if err == nil || !strings.Contains(err.Error(), "invalid run id") {
		t.Fatalf("err = %v, want a client-side invalid-run-id error", err)
	}
	srv.mu.Lock()
	n := len(srv.reqs)
	srv.mu.Unlock()
	if n != 0 {
		t.Errorf("server saw %d requests, want 0 (parse must short-circuit)", n)
	}
}

// --------------------------------------------------------------------------
// run recording command
// --------------------------------------------------------------------------

func TestRunRecordingCmd_DefaultsToBareRunID(t *testing.T) {
	runID := uuid.New()
	srv := newCmdServer(t, http.StatusOK, "cast-bytes")
	outPath := t.TempDir() + "/out.cast"

	err := execCmd(t, "run", "recording", runID.String(), "-o", outPath, "--url", srv.URL, "--token", "tok")
	if err != nil {
		t.Fatalf("run recording returned error: %v", err)
	}
	got := srv.last()
	want := "/api/v1/runs/" + runID.String() + "/recording/" + runID.String()
	if got.method != http.MethodGet || got.path != want {
		t.Errorf("got %s %s, want GET %s", got.method, got.path, want)
	}
}

// --session fetches an interactive run's other recordings — an
// attach session's cast is stored server-side under the composite key
// "<run-id>~<session>" (recording.CastKey), which the server has always
// served, but nothing on the CLI/SDK side could ever request one before this.
func TestRunRecordingCmd_SessionFlagUsesCompositeKey(t *testing.T) {
	runID := uuid.New()
	srv := newCmdServer(t, http.StatusOK, "cast-bytes")
	outPath := t.TempDir() + "/out.cast"

	err := execCmd(t, "run", "recording", runID.String(), "--session", "attach-1", "-o", outPath, "--url", srv.URL, "--token", "tok")
	if err != nil {
		t.Fatalf("run recording --session returned error: %v", err)
	}
	got := srv.last()
	want := "/api/v1/runs/" + runID.String() + "/recording/" + runID.String() + "~attach-1"
	if got.method != http.MethodGet || got.path != want {
		t.Errorf("got %s %s, want GET %s", got.method, got.path, want)
	}
}

// --------------------------------------------------------------------------
// secret commands (set from stdin, ls, rm)
// --------------------------------------------------------------------------

// The value comes from stdin and ONLY stdin — there is no --value flag, because
// argv is world-readable in `ps` and this is the write path for every platform
// secret.
func TestSecretSetCmd_ReadsStdin(t *testing.T) {
	srv := newCmdServer(t, http.StatusNoContent, nil)

	err := execCmdStdin(t, "s3cr3t", "secret", "set", "gh-token", "--url", srv.URL, "--token", "tok")
	if err != nil {
		t.Fatalf("secret set returned error: %v", err)
	}
	got := srv.last()
	if got.method != http.MethodPut || got.path != "/api/v1/secrets/gh-token" {
		t.Errorf("got %s %s, want PUT /api/v1/secrets/gh-token", got.method, got.path)
	}
	var body map[string]any
	_ = json.Unmarshal(got.body, &body)
	if body["value"] != "s3cr3t" {
		t.Errorf("value body = %v, want s3cr3t", body["value"])
	}
}

// An empty stdin is rejected client-side; the empty-value guard is covered at
// the helper level in secret_test.go.

func TestSecretLsCmd(t *testing.T) {
	srv := newCmdServer(t, http.StatusOK, map[string][]string{"names": {"alpha", "beta"}})

	if err := execCmd(t, "secret", "ls", "--url", srv.URL, "--token", "tok"); err != nil {
		t.Fatalf("secret ls returned error: %v", err)
	}
	got := srv.last()
	if got.method != http.MethodGet || got.path != "/api/v1/secrets" {
		t.Errorf("got %s %s, want GET /api/v1/secrets", got.method, got.path)
	}
}

func TestSecretRmCmd(t *testing.T) {
	srv := newCmdServer(t, http.StatusNoContent, nil)

	if err := execCmd(t, "secret", "rm", "gh-token", "--url", srv.URL, "--token", "tok"); err != nil {
		t.Fatalf("secret rm returned error: %v", err)
	}
	got := srv.last()
	if got.method != http.MethodDelete || got.path != "/api/v1/secrets/gh-token" {
		t.Errorf("got %s %s, want DELETE /api/v1/secrets/gh-token", got.method, got.path)
	}
}

// --------------------------------------------------------------------------
// ssh-key delete (#206 slice a: the gap ssh-key had no delete)
// --------------------------------------------------------------------------

func TestSSHKeyDeleteCmd(t *testing.T) {
	srv := newCmdServer(t, http.StatusNoContent, nil)

	var buf strings.Builder
	root := rootCmd()
	root.SetArgs([]string{"ssh-key", "delete", "SHA256:abcdef1234567890", "--url", srv.URL, "--token", "tok"})
	root.SetIn(strings.NewReader(""))
	root.SetOut(&buf)
	root.SetErr(&strings.Builder{})
	if err := root.Execute(); err != nil {
		t.Fatalf("ssh-key delete returned error: %v", err)
	}
	got := srv.last()
	want := "/api/v1/me/ssh-keys/SHA256:abcdef1234567890"
	if got.method != http.MethodDelete || got.path != want {
		t.Errorf("got %s %s, want DELETE %s", got.method, got.path, want)
	}
	if want := "ssh key \"SHA256:abcdef1234567890\" deleted\n"; buf.String() != want {
		t.Errorf("stdout = %q, want %q", buf.String(), want)
	}
}

func TestSSHKeyRmCmd_Alias(t *testing.T) {
	srv := newCmdServer(t, http.StatusNoContent, nil)

	if err := execCmd(t, "ssh-key", "rm", "SHA256:abcdef1234567890", "--url", srv.URL, "--token", "tok"); err != nil {
		t.Fatalf("ssh-key rm returned error: %v", err)
	}
	got := srv.last()
	want := "/api/v1/me/ssh-keys/SHA256:abcdef1234567890"
	if got.method != http.MethodDelete || got.path != want {
		t.Errorf("got %s %s, want DELETE %s", got.method, got.path, want)
	}
}

// --------------------------------------------------------------------------
// policy commands (list/get/delete; create/update via -f file)
// --------------------------------------------------------------------------

func TestPolicyListCmd(t *testing.T) {
	srv := newCmdServer(t, http.StatusOK, []types.RunPolicy{
		{ID: uuid.New(), Name: "default", Spec: types.RunPolicySpec{MinConfinementClass: types.CC2}},
	})

	if err := execCmd(t, "policy", "list", "--url", srv.URL, "--token", "tok"); err != nil {
		t.Fatalf("policy list returned error: %v", err)
	}
	got := srv.last()
	if got.method != http.MethodGet || got.path != "/api/v1/policies" {
		t.Errorf("got %s %s, want GET /api/v1/policies", got.method, got.path)
	}
}

func TestPolicyGetCmd(t *testing.T) {
	srv := newCmdServer(t, http.StatusOK, types.RunPolicy{ID: uuid.New(), Name: "p"})

	polID := uuid.New()
	if err := execCmd(t, "policy", "get", polID.String(), "--url", srv.URL, "--token", "tok"); err != nil {
		t.Fatalf("policy get returned error: %v", err)
	}
	got := srv.last()
	want := "/api/v1/policies/" + polID.String()
	if got.method != http.MethodGet || got.path != want {
		t.Errorf("got %s %s, want GET %s", got.method, got.path, want)
	}
}

func TestPolicyDeleteCmd(t *testing.T) {
	srv := newCmdServer(t, http.StatusNoContent, nil)

	polID := uuid.New()
	if err := execCmd(t, "policy", "delete", polID.String(), "--url", srv.URL, "--token", "tok"); err != nil {
		t.Fatalf("policy delete returned error: %v", err)
	}
	got := srv.last()
	want := "/api/v1/policies/" + polID.String()
	if got.method != http.MethodDelete || got.path != want {
		t.Errorf("got %s %s, want DELETE %s", got.method, got.path, want)
	}
}

// policy set with no positional id creates a new policy (POST).
func TestPolicySetCmd_NoIDCreates(t *testing.T) {
	srv := newCmdServer(t, http.StatusOK, types.RunPolicy{ID: uuid.New(), Name: "from-file"})

	// A full-body JSON file ({"name":..., "spec":{...}}).
	dir := t.TempDir()
	file := dir + "/policy.json"
	writeFile(t, file, `{"name":"from-file","spec":{"min_confinement_class":"CC2","first_use_approval":true}}`)

	root := rootCmd()
	out := &strings.Builder{}
	root.SetArgs([]string{"policy", "set", "-f", file, "--url", srv.URL, "--token", "tok"})
	root.SetOut(out)
	root.SetErr(&strings.Builder{})
	if err := root.Execute(); err != nil {
		t.Fatalf("policy set returned error: %v", err)
	}
	got := srv.last()
	if got.method != http.MethodPost || got.path != "/api/v1/policies" {
		t.Errorf("got %s %s, want POST /api/v1/policies", got.method, got.path)
	}
	var body map[string]any
	if err := json.Unmarshal(got.body, &body); err != nil {
		t.Fatalf("create body not JSON: %v", err)
	}
	if body["name"] != "from-file" {
		t.Errorf("name = %v, want from-file", body["name"])
	}
	spec, _ := body["spec"].(map[string]any)
	if spec["min_confinement_class"] != "CC2" {
		t.Errorf("spec min_confinement_class = %v, want CC2", spec["min_confinement_class"])
	}
	// Pins the verb word itself (not just the HTTP method): a no-id set must
	// say "created", never "updated".
	if !strings.Contains(out.String(), "created policy") {
		t.Errorf("output = %q, want it to say \"created policy\"", out.String())
	}
}

// policy set with a positional id replaces that policy (PUT) — the same
// upsert verb, dispatched by whether an id was given.
func TestPolicySetCmd_WithIDUpdates(t *testing.T) {
	srv := newCmdServer(t, http.StatusOK, types.RunPolicy{ID: uuid.New(), Name: "renamed"})

	dir := t.TempDir()
	file := dir + "/policy.json"
	// No top-level "name": --name must supply it. updated_at is the version the file was read at.
	writeFile(t, file, `{"updated_at":"2026-11-13T03:00:00.123456Z","spec":{"min_confinement_class":"CC1"}}`)

	polID := uuid.New()
	root := rootCmd()
	out := &strings.Builder{}
	root.SetArgs([]string{"policy", "set", polID.String(), "-f", file, "--name", "renamed", "--url", srv.URL, "--token", "tok"})
	root.SetOut(out)
	root.SetErr(&strings.Builder{})
	if err := root.Execute(); err != nil {
		t.Fatalf("policy set returned error: %v", err)
	}
	got := srv.last()
	want := "/api/v1/policies/" + polID.String()
	if got.method != http.MethodPut || got.path != want {
		t.Errorf("got %s %s, want PUT %s", got.method, got.path, want)
	}
	var body map[string]any
	_ = json.Unmarshal(got.body, &body)
	if body["name"] != "renamed" {
		t.Errorf("name = %v, want renamed (the --name override)", body["name"])
	}
	if body["expected_updated_at"] != "2026-11-13T03:00:00.123456Z" {
		t.Errorf("expected_updated_at = %v, want the file's updated_at", body["expected_updated_at"])
	}
	// N1: pins the verb word itself — an id given must say "updated", never
	// "created", independent of what the HTTP method/path assertions above
	// already catch (those alone left `verb = "created"` on the id-given path
	// undetected).
	if !strings.Contains(out.String(), "updated policy") {
		t.Errorf("output = %q, want it to say \"updated policy\"", out.String())
	}
	if strings.Contains(out.String(), "created policy") {
		t.Errorf("output = %q, must not say \"created policy\" when a policy-id was given", out.String())
	}
}

// A replace from a file with no updated_at is refused before any request, so it cannot undo a save it
// never saw; --overwrite reads the stored policy's updated_at and sends that instead.
func TestPolicySetCmd_WithIDNeedsUpdatedAtOrOverwrite(t *testing.T) {
	file := t.TempDir() + "/policy.json"
	writeFile(t, file, `{"name":"x","spec":{"min_confinement_class":"CC1"}}`)
	id := uuid.New()
	srv := newCmdServer(t, http.StatusOK, types.RunPolicy{ID: id, Name: "x", UpdatedAt: time.Date(2026, 11, 13, 3, 0, 0, 123456000, time.UTC)})
	err := execCmd(t, "policy", "set", id.String(), "-f", file, "--url", srv.URL, "--token", "tok")
	if err == nil || !strings.Contains(err.Error(), "--overwrite") || srv.last().method != "" {
		t.Fatalf("err = %v, last request %q: want a local refusal naming --overwrite and no request", err, srv.last().method)
	}
	if err := execCmd(t, "policy", "set", id.String(), "-f", file, "--overwrite", "--url", srv.URL, "--token", "tok"); err != nil {
		t.Fatalf("--overwrite: %v", err)
	}
	got := srv.last()
	var body map[string]any
	_ = json.Unmarshal(got.body, &body)
	if got.method != http.MethodPut || body["expected_updated_at"] != "2026-11-13T03:00:00.123456Z" {
		t.Errorf("--overwrite sent %s with expected_updated_at %v, want a PUT naming the stored updated_at", got.method, body["expected_updated_at"])
	}
}

// set requires -f; cobra MarkFlagRequired must reject its absence.
func TestPolicySetCmd_RequiresFile(t *testing.T) {
	if err := execCmd(t, "policy", "set", "--token", "tok"); err == nil {
		t.Error("expected error when -f is missing, got nil")
	}
}

// A bare-spec file with no name and no --name override must error.
func TestPolicySetCmd_NameRequired(t *testing.T) {
	dir := t.TempDir()
	file := dir + "/policy.json"
	writeFile(t, file, `{"min_confinement_class":"CC1"}`)

	err := execCmd(t, "policy", "set", "-f", file, "--token", "tok")
	if err == nil {
		t.Fatal("expected error when no name is provided, got nil")
	}
	if !strings.Contains(err.Error(), "policy name is required") {
		t.Errorf("error = %q, want policy name is required", err)
	}
}

// A --policy-id-shaped positional arg that isn't a UUID fails locally before
// any request — set's own id parse, mirroring parseID's other call sites.
func TestPolicySetCmd_RejectsMalformedID(t *testing.T) {
	dir := t.TempDir()
	file := dir + "/policy.json"
	writeFile(t, file, `{"name":"x","min_confinement_class":"CC1"}`)

	err := execCmd(t, "policy", "set", "not-a-uuid", "-f", file, "--token", "tok")
	if err == nil || !strings.Contains(err.Error(), "invalid policy id") {
		t.Fatalf("err = %v, want an invalid policy id error", err)
	}
}

// --------------------------------------------------------------------------
// flag / env precedence + defaults
// --------------------------------------------------------------------------

// When WARDYN_URL is set and no --url flag is given, the command targets the env
// URL. When --url is also given, the flag wins.
func TestURL_FlagOverridesEnv(t *testing.T) {
	envSrv := newCmdServer(t, http.StatusOK, []types.AgentRun{})
	flagSrv := newCmdServer(t, http.StatusOK, []types.AgentRun{})

	t.Setenv("WARDYN_URL", envSrv.URL)
	t.Setenv("WARDYN_ADMIN_TOKEN", "env-tok")

	// No --url: env URL is used.
	if err := execCmd(t, "runs", "list"); err != nil {
		t.Fatalf("runs list (env url) error: %v", err)
	}
	if got := envSrv.last(); got.path != "/api/v1/runs" || got.auth != "Bearer env-tok" {
		t.Errorf("env-url request wrong: path=%s auth=%s", got.path, got.auth)
	}

	// --url given: flag URL wins over env, and so does --token.
	if err := execCmd(t, "runs", "list", "--url", flagSrv.URL, "--token", "flag-tok"); err != nil {
		t.Fatalf("runs list (flag url) error: %v", err)
	}
	if got := flagSrv.last(); got.path != "/api/v1/runs" || got.auth != "Bearer flag-tok" {
		t.Errorf("flag-url request wrong: path=%s auth=%s", got.path, got.auth)
	}
}

// With no WARDYN_ADMIN_TOKEN and no --token, do() proceeds WITHOUT an
// Authorization header rather than erroring client-side — a loopback wardynd in
// Local host mode accepts unauthenticated requests; an auth-gated server returns
// a clear 401 instead.
func TestToken_MissingProceedsUnauthenticated(t *testing.T) {
	srv := newCmdServer(t, http.StatusOK, []types.AgentRun{})
	t.Setenv("WARDYN_ADMIN_TOKEN", "")
	t.Setenv("WARDYN_TOKEN", "") // main.go falls back to it

	if err := execCmd(t, "runs", "list", "--url", srv.URL); err != nil {
		t.Fatalf("expected no-token request to proceed (local mode), got error: %v", err)
	}
	if got := srv.last(); got.auth != "" {
		t.Errorf("expected NO Authorization header without a token, got %q", got.auth)
	}
	srv.mu.Lock()
	n := len(srv.reqs)
	srv.mu.Unlock()
	if n != 1 {
		t.Errorf("server saw %d requests, want 1", n)
	}
}

// The --url default is the localhost fallback when WARDYN_URL is unset.
func TestURL_DefaultWhenUnset(t *testing.T) {
	t.Setenv("WARDYN_URL", "")
	root := rootCmd()
	f := root.PersistentFlags().Lookup("url")
	if f == nil {
		t.Fatal("url flag not registered")
	}
	if f.DefValue != "http://localhost:8080" {
		t.Errorf("url default = %q, want http://localhost:8080", f.DefValue)
	}
}

// --------------------------------------------------------------------------
// error surfacing: a non-2xx API response makes Execute() return non-nil
// (which main maps to exit code 1).
// --------------------------------------------------------------------------

func TestCmd_APIErrorSurfacesNonNil(t *testing.T) {
	srv := newCmdServer(t, http.StatusInternalServerError, map[string]string{"error": "boom"})

	err := execCmd(t, "runs", "list", "--url", srv.URL, "--token", "tok")
	if err == nil {
		t.Fatal("expected Execute() to return an error on a 500, got nil")
	}
	if !strings.Contains(err.Error(), "500") {
		t.Errorf("error = %q, want it to carry the 500 status", err)
	}
}

func TestCmd_UnknownCommandErrors(t *testing.T) {
	if err := execCmd(t, "definitely-not-a-command"); err == nil {
		t.Error("expected error for unknown subcommand, got nil")
	}
}

// --------------------------------------------------------------------------
// --json flag: accepted on the list/create/read commands; the request still
// fires unchanged (the JSON shaping is downstream of the wire call).
// --------------------------------------------------------------------------

func TestRunListCmd_JSON(t *testing.T) {
	srv := newCmdServer(t, http.StatusOK, []types.AgentRun{{ID: uuid.New(), Agent: "claude-code"}})

	if err := execCmd(t, "run", "list", "--json", "--url", srv.URL, "--token", "tok"); err != nil {
		t.Fatalf("run list --json returned error: %v", err)
	}
	got := srv.last()
	if got.method != http.MethodGet || got.path != "/api/v1/runs" {
		t.Errorf("got %s %s, want GET /api/v1/runs", got.method, got.path)
	}
}

func TestPolicyListCmd_JSON(t *testing.T) {
	srv := newCmdServer(t, http.StatusOK, []types.RunPolicy{{ID: uuid.New(), Name: "p"}})

	if err := execCmd(t, "policy", "list", "--json", "--url", srv.URL, "--token", "tok"); err != nil {
		t.Fatalf("policy list --json returned error: %v", err)
	}
	got := srv.last()
	if got.method != http.MethodGet || got.path != "/api/v1/policies" {
		t.Errorf("got %s %s, want GET /api/v1/policies", got.method, got.path)
	}
}

func TestPolicySetCmd_JSON(t *testing.T) {
	srv := newCmdServer(t, http.StatusOK, types.RunPolicy{ID: uuid.New(), Name: "from-file"})

	dir := t.TempDir()
	file := dir + "/policy.json"
	writeFile(t, file, `{"name":"from-file","spec":{"min_confinement_class":"CC2"}}`)

	if err := execCmd(t, "policy", "set", "-f", file, "--json", "--url", srv.URL, "--token", "tok"); err != nil {
		t.Fatalf("policy set --json returned error: %v", err)
	}
	got := srv.last()
	if got.method != http.MethodPost || got.path != "/api/v1/policies" {
		t.Errorf("got %s %s, want POST /api/v1/policies", got.method, got.path)
	}
}

func TestSecretListCmd_JSON(t *testing.T) {
	srv := newCmdServer(t, http.StatusOK, map[string][]string{"names": {"alpha"}})

	if err := execCmd(t, "secret", "list", "--json", "--url", srv.URL, "--token", "tok"); err != nil {
		t.Fatalf("secret list --json returned error: %v", err)
	}
	got := srv.last()
	if got.method != http.MethodGet || got.path != "/api/v1/secrets" {
		t.Errorf("got %s %s, want GET /api/v1/secrets", got.method, got.path)
	}
}

func TestRecordSynthesizeCmd_JSON(t *testing.T) {
	srv := newCmdServer(t, http.StatusOK, sdk.ProfileResult{OverallRisk: "low"})

	runID := uuid.New()
	if err := execCmd(t, "record", "synthesize", runID.String(), "--json", "--url", srv.URL, "--token", "tok"); err != nil {
		t.Fatalf("record synthesize --json returned error: %v", err)
	}
	got := srv.last()
	// /profile/synthesize is the 0.8 name (issue #658); pkg/client.SynthesizeProfile
	// calls it directly, /profile stays mounted server-side only as a chi alias.
	want := "/api/v1/runs/" + runID.String() + "/profile/synthesize"
	if got.method != http.MethodPost || got.path != want {
		t.Errorf("got %s %s, want POST %s", got.method, got.path, want)
	}
}

// --------------------------------------------------------------------------
// approval list (surfaces the client's listApprovals; approve/deny decide one)
// --------------------------------------------------------------------------

func TestApprovalsListCmd(t *testing.T) {
	srv := newCmdServer(t, http.StatusOK, []types.ApprovalRequest{
		{ID: uuid.New(), RunID: uuid.New(), State: types.ApprovalPending},
	})

	if err := execCmd(t, "approval", "list", "--state", "PENDING", "--url", srv.URL, "--token", "tok"); err != nil {
		t.Fatalf("approval list returned error: %v", err)
	}
	got := srv.last()
	if got.method != http.MethodGet || got.path != "/api/v1/approvals" {
		t.Errorf("got %s %s, want GET /api/v1/approvals", got.method, got.path)
	}
	if got.query != "state=PENDING" {
		t.Errorf("query = %q, want state=PENDING", got.query)
	}
}

func TestApprovalsListCmd_JSON(t *testing.T) {
	srv := newCmdServer(t, http.StatusOK, []types.ApprovalRequest{
		{ID: uuid.New(), RunID: uuid.New(), State: types.ApprovalPending},
	})

	if err := execCmd(t, "approval", "list", "--json", "--url", srv.URL, "--token", "tok"); err != nil {
		t.Fatalf("approval list --json returned error: %v", err)
	}
	got := srv.last()
	if got.method != http.MethodGet || got.path != "/api/v1/approvals" {
		t.Errorf("got %s %s, want GET /api/v1/approvals", got.method, got.path)
	}
}

// --------------------------------------------------------------------------
// secret list / delete (the renamed ls/rm; ls/rm live on as aliases above)
// --------------------------------------------------------------------------

func TestSecretListCmd(t *testing.T) {
	srv := newCmdServer(t, http.StatusOK, map[string][]string{"names": {"alpha", "beta"}})

	if err := execCmd(t, "secret", "list", "--url", srv.URL, "--token", "tok"); err != nil {
		t.Fatalf("secret list returned error: %v", err)
	}
	got := srv.last()
	if got.method != http.MethodGet || got.path != "/api/v1/secrets" {
		t.Errorf("got %s %s, want GET /api/v1/secrets", got.method, got.path)
	}
}

// TestSecretListCmd_MineShown pins #1107: a member with one own secret must
// see it. The fake server's response shape here is the real one
// (handleListSecrets: {"names":[...],"mine":[...]}) — before the fix,
// ListSecretsPage decoded only `names`, so bobs-personal-key never reached
// the CLI at all.
func TestSecretListCmd_MineShown(t *testing.T) {
	srv := newCmdServer(t, http.StatusOK, map[string][]string{
		"names": {"anthropic-api-key"},
		"mine":  {"bobs-personal-key"},
	})

	var buf strings.Builder
	root := rootCmd()
	root.SetArgs([]string{"secret", "list", "--url", srv.URL, "--token", "tok"})
	root.SetIn(strings.NewReader(""))
	root.SetOut(&buf)
	root.SetErr(&strings.Builder{})
	if err := root.Execute(); err != nil {
		t.Fatalf("secret list returned error: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "bobs-personal-key") {
		t.Fatalf("output %q does not show the caller's own secret", out)
	}
	if !strings.Contains(out, "bobs-personal-key\t(mine)") {
		t.Errorf("output %q does not mark bobs-personal-key as (mine)", out)
	}
	if !strings.Contains(out, "anthropic-api-key\t(operator)") {
		t.Errorf("output %q does not mark anthropic-api-key as (operator)", out)
	}
}

func TestSecretListCmd_JSON_ServerShape(t *testing.T) {
	srv := newCmdServer(t, http.StatusOK, map[string][]string{
		"names": {"anthropic-api-key"},
		"mine":  {"bobs-personal-key"},
	})

	var buf strings.Builder
	root := rootCmd()
	root.SetArgs([]string{"secret", "list", "--json", "--url", srv.URL, "--token", "tok"})
	root.SetIn(strings.NewReader(""))
	root.SetOut(&buf)
	root.SetErr(&strings.Builder{})
	if err := root.Execute(); err != nil {
		t.Fatalf("secret list --json returned error: %v", err)
	}
	var got struct {
		Names []string `json:"names"`
		Mine  []string `json:"mine"`
	}
	if err := json.Unmarshal([]byte(buf.String()), &got); err != nil {
		t.Fatalf("decode --json output: %v (%q)", err, buf.String())
	}
	if !slices.Equal(got.Names, []string{"anthropic-api-key"}) {
		t.Errorf("names = %v, want [anthropic-api-key]", got.Names)
	}
	if !slices.Equal(got.Mine, []string{"bobs-personal-key"}) {
		t.Errorf("mine = %v, want [bobs-personal-key] — the caller's own secret must survive --json too", got.Mine)
	}
}

func TestSecretDeleteCmd(t *testing.T) {
	srv := newCmdServer(t, http.StatusNoContent, nil)

	if err := execCmd(t, "secret", "delete", "gh-token", "--url", srv.URL, "--token", "tok"); err != nil {
		t.Fatalf("secret delete returned error: %v", err)
	}
	got := srv.last()
	if got.method != http.MethodDelete || got.path != "/api/v1/secrets/gh-token" {
		t.Errorf("got %s %s, want DELETE /api/v1/secrets/gh-token", got.method, got.path)
	}
}

// --------------------------------------------------------------------------
// record save --name is now a cobra required flag
// --------------------------------------------------------------------------

func TestRecordSaveCmd_RequiresName(t *testing.T) {
	srv := newCmdServer(t, http.StatusOK, sdk.ProfileResult{})

	err := execCmd(t, "record", "save", uuid.New().String(), "--url", srv.URL, "--token", "tok")
	if err == nil {
		t.Fatal("expected error when --name is missing, got nil")
	}
	if !strings.Contains(err.Error(), `required flag(s) "name" not set`) {
		t.Errorf("error = %q, want the required-flag message", err)
	}
	srv.mu.Lock()
	n := len(srv.reqs)
	srv.mu.Unlock()
	if n != 0 {
		t.Errorf("server saw %d requests, want 0 (required-flag check must short-circuit)", n)
	}
}

// An ACTIONABLE id must print in full. `run kill` / `approve` / `deny` / `--policy`
// all parse a full UUID and reject a truncated one ("invalid UUID length: 8"), so
// truncating the ID column here would break the obvious list → copy → act flow.
// A truncated id in `run list` would make `run kill <id>` fail on the very value the
// list printed. Context-only columns (an approval's RUN, an audit target) may stay
// short.
func TestListCmds_PrintFullActionableIDs(t *testing.T) {
	runID := uuid.New()
	apprID, apprRun := uuid.New(), uuid.New()
	polID := uuid.New()

	for _, tc := range []struct {
		name string
		body any
		args []string
		want uuid.UUID
		// notWant, when set, must NOT appear in full (a context-only column).
		notWant *uuid.UUID
	}{
		{"run list", []types.AgentRun{{ID: runID, Agent: "claude-code"}},
			[]string{"run", "list"}, runID, nil},
		{"approvals list", []types.ApprovalRequest{{ID: apprID, RunID: apprRun, State: types.ApprovalPending}},
			[]string{"approval", "list"}, apprID, &apprRun},
		{"policy list", []types.RunPolicy{{ID: polID, Name: "p"}},
			[]string{"policy", "list"}, polID, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newCmdServer(t, http.StatusOK, tc.body)
			outBuf := &strings.Builder{}
			root := rootCmd()
			root.SetArgs(append(tc.args, "--url", srv.URL, "--token", "tok"))
			root.SetOut(outBuf)
			root.SetErr(&strings.Builder{})
			if err := root.Execute(); err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}
			out := outBuf.String()
			if !strings.Contains(out, tc.want.String()) {
				t.Errorf("%s must print the FULL actionable id %s (a truncated id is rejected by the action subcommands); got:\n%s",
					tc.name, tc.want, out)
			}
			if tc.notWant != nil && strings.Contains(out, tc.notWant.String()) {
				t.Errorf("%s: context-only column should stay truncated, but printed %s in full:\n%s",
					tc.name, tc.notWant, out)
			}
		})
	}
}

// --------------------------------------------------------------------------
// workspace commands
// --------------------------------------------------------------------------

// `workspace create` is what clears the run-create onboarding gate, so its body
// must carry the fields the server gates on. The name defaults to the source.
func TestWorkspaceCreateCmd(t *testing.T) {
	srv := newCmdServer(t, http.StatusCreated, types.Workspace{
		ID: uuid.New(), Kind: types.WorkspaceKindLocalDir, Source: "/home/you/svc",
	})

	err := execCmd(t, "workspace", "create", "--url", srv.URL, "--token", "tok",
		"--kind", "local_dir", "--source", "/home/you/svc", "--writable")
	if err != nil {
		t.Fatalf("workspace create returned error: %v", err)
	}
	got := srv.last()
	if got.method != http.MethodPost || got.path != "/api/v1/workspaces" {
		t.Errorf("got %s %s, want POST /api/v1/workspaces", got.method, got.path)
	}
	var body map[string]any
	_ = json.Unmarshal(got.body, &body)
	if body["kind"] != "local_dir" || body["source"] != "/home/you/svc" || body["writable"] != true {
		t.Errorf("workspace body kind/source/writable wrong: %v", body)
	}
	if body["name"] != "/home/you/svc" {
		t.Errorf("name = %v, want it defaulted to --source", body["name"])
	}
}

// TestWorkspaceGetCmd_JSONDefaultsFalse pins #200's clean break: `workspace
// get` used to default --json to true (the CLI's one command that disagreed
// with the other 23), which this command now matches — plain --json=false
// output unless the flag is passed.
func TestWorkspaceGetCmd_JSONDefaultsFalse(t *testing.T) {
	id := uuid.New()
	srv := newCmdServer(t, http.StatusOK, types.Workspace{
		ID: id, Kind: types.WorkspaceKindLocalDir, Source: "/home/you/svc", Status: types.WorkspaceScanned,
	})

	out := &strings.Builder{}
	root := rootCmd()
	root.SetArgs([]string{"workspace", "get", id.String(), "--url", srv.URL, "--token", "tok"})
	root.SetOut(out)
	root.SetErr(&strings.Builder{})
	if err := root.Execute(); err != nil {
		t.Fatalf("workspace get returned error: %v", err)
	}
	if strings.HasPrefix(strings.TrimSpace(out.String()), "{") {
		t.Errorf("workspace get with no --json printed JSON, want the one-line composition table: %q", out.String())
	}
	if !strings.Contains(out.String(), id.String()) {
		t.Errorf("workspace get table output missing id: %q", out.String())
	}

	jsonOut := &strings.Builder{}
	root = rootCmd()
	root.SetArgs([]string{"workspace", "get", id.String(), "--json", "--url", srv.URL, "--token", "tok"})
	root.SetOut(jsonOut)
	root.SetErr(&strings.Builder{})
	if err := root.Execute(); err != nil {
		t.Fatalf("workspace get --json returned error: %v", err)
	}
	var ws types.Workspace
	if err := json.Unmarshal([]byte(jsonOut.String()), &ws); err != nil {
		t.Fatalf("workspace get --json output not valid JSON: %v (%q)", err, jsonOut.String())
	}
	if ws.ID != id {
		t.Errorf("workspace get --json id = %s, want %s", ws.ID, id)
	}
}

// TestApprovalsGetCmd_PagesPastTheFirstPage: `approvals get` has no
// server-side get-by-id, so it scans --run's approvals — and an unparameterised
// list is ONE server-default page (200). An approval past that read as "not
// found on run", which a long-running run with a busy egress lane reaches
// easily. The scan pages until it finds the row or the page comes back short.
func TestApprovalsGetCmd_PagesPastTheFirstPage(t *testing.T) {
	runID := uuid.New()
	wantID := uuid.New()
	// 201 approvals: a full first page, then the one we are looking for.
	all := make([]types.ApprovalRequest, 0, 201)
	for range 200 {
		all = append(all, types.ApprovalRequest{ID: uuid.New(), RunID: runID, State: types.ApprovalPending})
	}
	all = append(all, types.ApprovalRequest{
		ID: wantID, RunID: runID, Kind: types.ApprovalEgressDomain, State: types.ApprovalPending,
		RequestedScope: json.RawMessage(`{"host":"api.example.com"}`),
	})

	var offsets []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		offsets = append(offsets, q.Get("offset"))
		off, _ := strconv.Atoi(q.Get("offset"))
		limit, _ := strconv.Atoi(q.Get("limit"))
		if limit == 0 {
			limit = 200
		}
		page := []types.ApprovalRequest{}
		if off < len(all) {
			page = all[off:min(off+limit, len(all))]
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(page)
	}))
	t.Cleanup(srv.Close)

	out := &strings.Builder{}
	root := rootCmd()
	root.SetArgs([]string{"approval", "get", wantID.String(), "--run", runID.String(), "--url", srv.URL, "--token", "tok"})
	root.SetOut(out)
	root.SetErr(&strings.Builder{})
	if err := root.Execute(); err != nil {
		t.Fatalf("approvals get returned error: %v (offsets requested: %v)", err, offsets)
	}
	if !strings.Contains(out.String(), wantID.String()) {
		t.Errorf("output = %q, want it to name %s", out.String(), wantID)
	}
	if len(offsets) < 2 {
		t.Errorf("requested offsets = %v, want a second page to have been fetched", offsets)
	}
}

// TestLogsCmd_NonFollowUnknownRunErrors: `run logs --follow=false` checks the run
// with GetRun first, like follow mode, because the audit endpoint answers 200
// [] for an id that does not exist — skipping the check would print nothing
// and exit 0 for a typo'd run id. An unknown or unauthorized id is an error in
// both modes.
func TestLogsCmd_NonFollowUnknownRunErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasPrefix(r.URL.Path, "/api/v1/audit") {
			_ = json.NewEncoder(w).Encode([]types.AuditEvent{})
			return
		}
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "run not found"})
	}))
	t.Cleanup(srv.Close)

	if _, err := runCmdWithTimeout(t, func(root *cobra.Command) {
		root.SetArgs([]string{"run", "logs", uuid.New().String(), "--follow=false", "--url", srv.URL, "--token", "tok"})
	}); err == nil {
		t.Fatal("run logs --follow=false returned nil for an unknown run id, want the GetRun 404 propagated")
	}
}

// TestLogsCmd_NonFollowFollowsTruncatedPages: the per-run audit page caps at
// 1000 events server-side. --follow recovers from that for free on its next
// poll (the offset has advanced); one-shot mode returned after the first page and
// printed a silently cut-off log.
func TestLogsCmd_NonFollowFollowsTruncatedPages(t *testing.T) {
	runID := uuid.New()
	t0 := time.Now().UTC().Truncate(time.Second)
	var pollN int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasPrefix(r.URL.Path, "/api/v1/audit"):
			n := pollN
			pollN++
			if n == 0 {
				w.Header().Set("X-Wardyn-Truncated", "true")
				_ = json.NewEncoder(w).Encode([]types.AuditEvent{
					{ID: uuid.New(), Time: t0, Action: "run.dispatch", Outcome: "success"},
				})
				return
			}
			_ = json.NewEncoder(w).Encode([]types.AuditEvent{
				{ID: uuid.New(), Time: t0.Add(time.Second), Action: "run.complete", Outcome: "success"},
			})
		default:
			_ = json.NewEncoder(w).Encode(types.AgentRun{ID: runID, State: types.RunCompleted})
		}
	}))
	t.Cleanup(srv.Close)

	out, err := runCmdWithTimeout(t, func(root *cobra.Command) {
		root.SetArgs([]string{"run", "logs", runID.String(), "--follow=false", "--url", srv.URL, "--token", "tok"})
	})
	if err != nil {
		t.Fatalf("run logs returned error: %v", err)
	}
	if !strings.Contains(out, "run.dispatch") || !strings.Contains(out, "run.complete") {
		t.Errorf("run logs output = %q, want both the truncated page and the one after it", out)
	}
}

// TestLogsCmd_PagesADenseTrailByOffset: 2500 events stamped in one second, more than a page, against a server that applies since and offset as the real one does.
// Each poll pages on by offset under one filter, so every event prints once; restarting from since
// alone re-read the first page and stopped there.
func TestLogsCmd_PagesADenseTrailByOffset(t *testing.T) {
	runID := uuid.New()
	t0 := time.Now().UTC().Truncate(time.Second)
	all := make([]types.AuditEvent, 0, 2501)
	for range 2500 {
		all = append(all, types.AuditEvent{ID: uuid.New(), Time: t0, Action: "egress.decision", Outcome: "success"})
	}
	all = append(all, types.AuditEvent{ID: uuid.New(), Time: t0, Action: "run.complete", Outcome: "success"})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if !strings.HasPrefix(r.URL.Path, "/api/v1/audit") {
			_ = json.NewEncoder(w).Encode(types.AgentRun{ID: runID, State: types.RunCompleted})
			return
		}
		var since time.Time
		if v := r.URL.Query().Get("since"); v != "" {
			since, _ = time.Parse(time.RFC3339, v)
		}
		offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
		var match []types.AuditEvent
		for _, e := range all {
			if !e.Time.Before(since) {
				match = append(match, e)
			}
		}
		if r.URL.Query().Get("order") == "desc" {
			slices.Reverse(match)
		}
		page := match[min(offset, len(match)):]
		if len(page) > 1000 {
			page = page[:1000]
			w.Header().Set("X-Wardyn-Truncated", "true")
		}
		_ = json.NewEncoder(w).Encode(page)
	}))
	t.Cleanup(srv.Close)
	for _, follow := range []string{"--follow=false", "--follow=true"} {
		out, err := runCmdWithTimeout(t, func(root *cobra.Command) {
			root.SetArgs([]string{"run", "logs", runID.String(), follow, "--interval", "1ms", "--url", srv.URL, "--token", "tok"})
		})
		if err != nil {
			t.Fatalf("%s: %v", follow, err)
		}
		if n, c := strings.Count(out, "egress.decision"), strings.Count(out, "run.complete"); n != 2500 || c != 1 {
			t.Errorf("%s: printed %d of the 2500 events and run.complete %d times, want each once", follow, n, c)
		}
	}
}

// TestLogsCmd_FollowDrainsAuditsAfterTerminal: the completion watcher flips the
// run terminal BEFORE run.complete is written, and the revoke/teardown audits
// land after that again. Returning on the first terminal read dropped exactly
// the completion line the command's help promises.
func TestLogsCmd_FollowDrainsAuditsAfterTerminal(t *testing.T) {
	runID := uuid.New()
	t0 := time.Now().UTC().Truncate(time.Second)
	var mu sync.Mutex
	var pollN int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasPrefix(r.URL.Path, "/api/v1/audit"):
			mu.Lock()
			n := pollN
			pollN++
			mu.Unlock()
			if n == 1 { // lands only AFTER the state has already flipped
				_ = json.NewEncoder(w).Encode([]types.AuditEvent{
					{ID: uuid.New(), Time: t0.Add(time.Second), Action: "run.complete", Outcome: "success"},
				})
				return
			}
			_ = json.NewEncoder(w).Encode([]types.AuditEvent{})
		default:
			_ = json.NewEncoder(w).Encode(types.AgentRun{ID: runID, State: types.RunCompleted})
		}
	}))
	t.Cleanup(srv.Close)

	out, err := runCmdWithTimeout(t, func(root *cobra.Command) {
		root.SetArgs([]string{"run", "logs", runID.String(), "--interval", "1ms", "--url", srv.URL, "--token", "tok"})
	})
	if err != nil {
		t.Fatalf("run logs returned error: %v", err)
	}
	if !strings.Contains(out, "run.complete") {
		t.Errorf("run logs output = %q, want the completion line written after the state flip", out)
	}
}

// cappedAuditServer models what the REAL /api/v1/audit does and waitServer does
// not: a per-run read is capped (internal/api/audit.go's auditPerRunDefaultLimit,
// 1000) and X-Wardyn-Truncated says so, while ?action_prefix= / ?outcome= are
// applied server-side BEFORE that cap. `total` events are generated, the
// interesting one is appended LAST (per-run order is seq ASC, so the terminal
// run.complete is the newest), and an unfiltered first page therefore cannot
// reach it.
func cappedAuditServer(t *testing.T, runID uuid.UUID, states []types.RunState, total int, last types.AuditEvent) *httptest.Server {
	t.Helper()
	const cap = 1000
	all := make([]types.AuditEvent, 0, total+1)
	for i := 0; i < total; i++ {
		all = append(all, types.AuditEvent{Action: "egress.decision", Outcome: "success", Data: json.RawMessage(`{}`)})
	}
	all = append(all, last)

	var mu sync.Mutex
	polls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/runs":
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(types.AgentRun{ID: runID, State: types.RunPending})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/runs/"+runID.String():
			mu.Lock()
			i := polls
			if i >= len(states) {
				i = len(states) - 1
			}
			polls++
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(types.AgentRun{ID: runID, State: states[i]})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/audit":
			q := r.URL.Query()
			kept := make([]types.AuditEvent, 0, len(all))
			for _, e := range all {
				if p := q.Get("action_prefix"); p != "" && !strings.HasPrefix(e.Action, p) {
					continue
				}
				if o := q.Get("outcome"); o != "" && e.Outcome != o {
					continue
				}
				kept = append(kept, e)
			}
			limit := cap
			if v := q.Get("limit"); v != "" {
				if n, err := strconv.Atoi(v); err == nil && n > 0 {
					limit = n
				}
			}
			off := 0
			if v := q.Get("offset"); v != "" {
				if n, err := strconv.Atoi(v); err == nil && n > 0 {
					off = n
				}
			}
			if off > len(kept) {
				off = len(kept)
			}
			end := off + limit
			if end > len(kept) {
				end = len(kept)
			}
			if end < len(kept) {
				w.Header().Set("X-Wardyn-Truncated", "true")
			}
			_ = json.NewEncoder(w).Encode(kept[off:end])
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/events"):
			w.WriteHeader(http.StatusNotFound) // no event feed: run --wait keeps its poll
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestRunCmd_WaitExitCodeSurvivesACappedAuditTrail pins docs/CI.md's exit
// taxonomy against a LONG trail: `run --wait` must report the agent's own exit
// code, not the "missing/unreadable" fallback of 1, when run.complete sits past
// the server's per-run page cap. agentExitCode read the trail unfiltered, so on
// a chatty run (an egress-heavy agent clears 1000 events easily) it never saw
// the completion event and every FAILED run reported exit 1.
func TestRunCmd_WaitExitCodeSurvivesACappedAuditTrail(t *testing.T) {
	setWaitPollInterval(t, time.Millisecond)
	runID := uuid.New()
	srv := cappedAuditServer(t, runID, []types.RunState{types.RunRunning, types.RunFailed}, 1200,
		types.AuditEvent{Action: "run.complete", Outcome: "failure", Data: json.RawMessage(`{"exit_code":42,"state":"FAILED"}`)})

	err := execCmd(t, "run", "--url", srv.URL, "--token", "tok", "--agent", "claude-code", "--wait")
	var ee *exitError
	if !errors.As(err, &ee) {
		t.Fatalf("err = %v, want *exitError", err)
	}
	if ee.code != 42 {
		t.Errorf("exit code = %d, want the agent's real exit code 42 — run.complete sat past the audit page cap", ee.code)
	}
}

// The same cap hides the FAILURE REASON: runFailureReason read the trail
// unfiltered too, so the dispatch error that explains an opaque "FAILED" was
// unreachable on any run with more than a page of events.
func TestRunFailureReason_SurvivesACappedAuditTrail(t *testing.T) {
	runID := uuid.New()
	srv := cappedAuditServer(t, runID, []types.RunState{types.RunFailed}, 1200,
		types.AuditEvent{Action: "run.dispatch", Outcome: "failure", Data: json.RawMessage(`{"error":"pull ghcr.io/x/agent-oracle:latest: not found"}`)})

	got := runFailureReason(t.Context(), sdk.New(srv.URL, "tok"), types.AgentRun{ID: runID, State: types.RunFailed})
	if want := "run.dispatch: pull ghcr.io/x/agent-oracle:latest: not found"; got != want {
		t.Errorf("runFailureReason = %q, want %q — the failure event sat past the audit page cap", got, want)
	}
}

// A full first page of refused output reads must not end the search: the cause
// sits on page two, and runFailureReason has to follow the truncation flag.
func TestRunFailureReason_PagesPastAFullPageOfRefusedReads(t *testing.T) {
	runID := uuid.New()
	const pageSize = 1000
	all := make([]types.AuditEvent, 0, pageSize+1)
	for i := 0; i < pageSize; i++ {
		all = append(all, types.AuditEvent{Action: "run.output.refuse", Outcome: "failure", Data: json.RawMessage(`{"reason":"output read refused"}`)})
	}
	all = append(all, types.AuditEvent{Action: "run.dispatch", Outcome: "failure", Data: json.RawMessage(`{"error":"pull ghcr.io/x/agent-oracle:latest: not found"}`)})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/runs/"+runID.String():
			_ = json.NewEncoder(w).Encode(types.AgentRun{ID: runID, State: types.RunFailed})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/audit":
			off := 0
			if n, err := strconv.Atoi(r.URL.Query().Get("offset")); err == nil && n > 0 {
				off = n
			}
			end := off + pageSize
			if end > len(all) {
				end = len(all)
			}
			if end < len(all) {
				w.Header().Set("X-Wardyn-Truncated", "true")
			}
			_ = json.NewEncoder(w).Encode(all[off:end])
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	got := runFailureReason(t.Context(), sdk.New(srv.URL, "tok"), types.AgentRun{ID: runID, State: types.RunFailed})
	if want := "run.dispatch: pull ghcr.io/x/agent-oracle:latest: not found"; got != want {
		t.Errorf("runFailureReason = %q, want %q — the cause sat on page two behind a full page of refused reads", got, want)
	}
}

// TestUnknownSubcommandUnderEveryGroupIsAnError: `wardyn secret ste`
// printed help on STDOUT and exited 0, so a mistyped subcommand reported
// SUCCESS to a script, a CI step, or a pasted instruction. Wardyn sells the exit
// code as the contract (README, docs/CI.md's exit-code taxonomy,
// scripts/ci-run.sh), and it was not held on the typo path.
//
// The mechanism, and why `Args: cobra.NoArgs` ALONE does not fix it: cobra's
// Command.execute() returns flag.ErrHelp from its `if !c.Runnable()` check
// BEFORE it ever reaches ValidateArgs, and ExecuteC turns ErrHelp into "print
// help, return nil". A grouping parent with no RunE is not Runnable, so its Args
// validator is dead code. Both halves are required, which is what
// subcommandGroup applies.
//
// It WALKS the real tree instead of listing group names, so a group added later
// inherits the contract or fails here.
func TestUnknownSubcommandUnderEveryGroupIsAnError(t *testing.T) {
	const typo = "definitely-not-a-subcommand"

	var groups [][]string
	var walk func(c *cobra.Command, path []string)
	walk = func(c *cobra.Command, path []string) {
		if c.HasSubCommands() {
			groups = append(groups, path)
		}
		for _, sub := range c.Commands() {
			if sub.Name() == "help" || sub.Name() == "completion" {
				continue // cobra's own, not Wardyn's contract to hold
			}
			walk(sub, append(append([]string{}, path...), sub.Name()))
		}
	}
	walk(rootCmd(), nil)

	// The ten groups the finding named, plus `approval` (the same shape, missed
	// by the finding) and `run` (which already held the contract) and the root.
	if len(groups) < 13 {
		t.Fatalf("walked %d grouping commands (%v) — the CLI has at least 13, so this guard is grading almost nothing", len(groups), groups)
	}

	for _, path := range groups {
		name := strings.Join(append([]string{"wardyn"}, path...), " ")
		t.Run(name, func(t *testing.T) {
			root := rootCmd()
			var out, errOut strings.Builder
			root.SetArgs(append(append([]string{}, path...), typo))
			root.SetIn(strings.NewReader(""))
			root.SetOut(&out)
			root.SetErr(&errOut)

			err := root.Execute()
			if err == nil {
				t.Fatalf("%s %s exited 0 — a mistyped subcommand reports SUCCESS to the caller", name, typo)
			}
			if !strings.Contains(err.Error(), typo) {
				t.Errorf("error %q does not name the word that was wrong (%q)", err, typo)
			}
			if code := exitCodeFor(err); code == 0 {
				t.Errorf("exitCodeFor = %d, want non-zero", code)
			}
			// STDOUT is deliberately not asserted here: cobra's usage-on-error
			// goes to OutOrStderr(), which is os.Stderr in the real binary
			// (nothing calls SetOut) and this test's own buffer here. The
			// contract that broke is the EXIT CODE, and main() prints the error
			// above to os.Stderr itself (the root sets SilenceErrors).
			_ = out
		})
	}
}

// A bare group is UNCHANGED by the fix above: `wardyn setup` still prints its
// help on stdout and exits 0. That is the half of the contract subcommandGroup
// must not break — the compat note covers the typo path only.
func TestBareGroupStillPrintsHelpAndSucceeds(t *testing.T) {
	for _, group := range []string{"setup", "policy", "secret", "workspace", "record", "session", "device", "source", "ssh-key", "site-config", "drive", "preset", "approval"} {
		t.Run(group, func(t *testing.T) {
			root := rootCmd()
			var out, errOut strings.Builder
			root.SetArgs([]string{group})
			root.SetIn(strings.NewReader(""))
			root.SetOut(&out)
			root.SetErr(&errOut)

			if err := root.Execute(); err != nil {
				t.Fatalf("`wardyn %s` = %v, want nil (a bare group prints help and exits 0)", group, err)
			}
			if !strings.Contains(out.String(), "Available Commands:") {
				t.Errorf("`wardyn %s` printed no help block on stdout: %q", group, out.String())
			}
		})
	}
}

// TestNoArgsLeavesRejectAnExtraArg extends the tree walk to leaf commands
// (Runnable, no subcommands of their own) that declare `Args: cobra.NoArgs`
// — e.g. `setup wall`/`setup vault`, where an undeclared validator would
// silently accept and ignore a stray positional. Unlike
// TestUnknownSubcommandUnderEveryGroupIsAnError's grouping commands, a leaf's
// Args validator is NOT dead code (it IS Runnable, so cobra's execute()
// reaches ValidateArgs before RunE) — this proves the declared contract
// actually holds, tree-wide, so a future leaf that declares cobra.NoArgs
// inherits the check for free.
func TestNoArgsLeavesRejectAnExtraArg(t *testing.T) {
	noArgsPtr := reflect.ValueOf(cobra.NoArgs).Pointer()

	var leaves [][]string
	var walk func(c *cobra.Command, path []string)
	walk = func(c *cobra.Command, path []string) {
		if !c.HasSubCommands() && c.Runnable() && c.Args != nil &&
			reflect.ValueOf(c.Args).Pointer() == noArgsPtr {
			leaves = append(leaves, path)
		}
		for _, sub := range c.Commands() {
			if sub.Name() == "help" || sub.Name() == "completion" {
				continue // cobra's own, not Wardyn's contract to hold
			}
			walk(sub, append(append([]string{}, path...), sub.Name()))
		}
	}
	walk(rootCmd(), nil)

	if len(leaves) < 10 {
		t.Fatalf("walked %d cobra.NoArgs leaf commands (%v) — this guard is grading almost nothing", len(leaves), leaves)
	}

	for _, path := range leaves {
		name := strings.Join(append([]string{"wardyn"}, path...), " ")
		t.Run(name, func(t *testing.T) {
			root := rootCmd()
			root.SetArgs(append(append([]string{}, path...), "unexpected-arg"))
			root.SetIn(strings.NewReader(""))
			root.SetOut(&strings.Builder{})
			root.SetErr(&strings.Builder{})

			err := root.Execute()
			if err == nil {
				t.Fatalf("%s unexpected-arg exited 0 — cobra.NoArgs is declared but not enforced", name)
			}
		})
	}
}

// --------------------------------------------------------------------------
// #206 and DESIGN-ATTACH 11.3: `ssh` lives under `run`; `attach` is top-level
// --------------------------------------------------------------------------

// TestTopLevelSSHIsGone pins the clean break the owner ruled for on issue #206
// ("no alias commands"): the old bare `wardyn ssh` spelling must fail as an
// unknown command, not silently keep working, or a script written against the
// old tree would pass this suite for the wrong reason. `exec`, `forward` and
// `editor` were never top-level; the test pins that they are not
// (TestRunSSHIsReachable pins them under `run`). (`run attach`, the other
// removed spelling, is in TestRemovedSpellingsAreUnknownCommands.)
func TestTopLevelSSHIsGone(t *testing.T) {
	for _, verb := range []string{"ssh", "exec", "forward", "editor"} {
		t.Run(verb, func(t *testing.T) {
			err := execCmd(t, verb, uuid.New().String())
			if err == nil {
				t.Fatalf("wardyn %s exited 0 — the old top-level command must be gone, not merely undocumented", verb)
			}
			if !strings.Contains(err.Error(), "unknown command") {
				t.Errorf("error = %q, want an unknown-command refusal", err)
			}
		})
	}
}

// TestRunSSHIsReachable pins the other half: the leaf answers under `run`,
// driven far enough past cobra's own routing to prove the LEAF ran (its own
// client-side validation fired), not just that a group with that name exists.
func TestRunSSHIsReachable(t *testing.T) {
	if err := execCmd(t, "run", "ssh", "not-a-uuid"); err == nil || !strings.Contains(err.Error(), "invalid run id") {
		t.Errorf("run ssh = %v, want sshCmd's own invalid-run-id refusal", err)
	}
	// exec, forward and editor live under `run` only, with no top-level alias.
	for _, args := range [][]string{
		{"run", "exec", "not-a-uuid", "--", "true"},
		{"run", "forward", "not-a-uuid", "3000"},
		{"run", "editor", "not-a-uuid"},
	} {
		if err := execCmd(t, args...); err == nil || !strings.Contains(err.Error(), "invalid run id") {
			t.Errorf("wardyn %s = %v, want the leaf's own invalid-run-id refusal", strings.Join(args, " "), err)
		}
	}
}

// TestTopLevelAttachReachesTheMint: `wardyn attach <id>` is the everyday verb
// at the top (DESIGN-ATTACH 11.3), and its first call is the ticket mint, whose
// refusal it shows as the server gave it.
func TestTopLevelAttachReachesTheMint(t *testing.T) {
	id := uuid.New().String()
	var minted atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/api/v1/runs/"+id+"/attach/ticket" {
			minted.Store(true)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":"run not found","reason":"run_not_found"}`))
	}))
	defer srv.Close()
	err := execCmd(t, "--url", srv.URL, "attach", id)
	var ae *sdk.APIError
	if !errors.As(err, &ae) || ae.Status != http.StatusNotFound || ae.Reason != "run_not_found" {
		t.Fatalf("wardyn attach = %v, want the mint's 404 run_not_found", err)
	}
	if !minted.Load() {
		t.Error("wardyn attach never reached POST /runs/{id}/attach/ticket")
	}
}

// --------------------------------------------------------------------------
// #206: `wardyn session list`
// --------------------------------------------------------------------------

func TestSessionsListCmd(t *testing.T) {
	revoked := time.Now().Add(-time.Hour)
	aliceID, bobID := uuid.New(), uuid.New()
	srv := newCmdServer(t, http.StatusOK, []types.APIToken{
		{ID: aliceID, Principal: "alice", Role: "member", Name: "laptop", CreatedAt: time.Now()},
		{ID: bobID, Principal: "bob", Role: "admin", Name: "ci", CreatedAt: time.Now(), RevokedAt: &revoked},
	})

	root := rootCmd()
	out := &strings.Builder{}
	root.SetArgs([]string{"session", "list", "--url", srv.URL, "--token", "tok"})
	root.SetOut(out)
	root.SetErr(&strings.Builder{})
	if err := root.Execute(); err != nil {
		t.Fatalf("session list returned error: %v", err)
	}
	got := srv.last()
	if got.method != http.MethodGet || got.path != "/api/v1/tokens" {
		t.Errorf("got %s %s, want GET /api/v1/tokens", got.method, got.path)
	}
	if got.auth != "Bearer tok" {
		t.Errorf("auth = %q, want Bearer tok", got.auth)
	}
	if !strings.Contains(out.String(), "alice") || !strings.Contains(out.String(), "active") {
		t.Errorf("output = %q, want it to list alice as active", out.String())
	}
	if !strings.Contains(out.String(), "bob") || !strings.Contains(out.String(), "revoked") {
		t.Errorf("output = %q, want it to list bob as revoked", out.String())
	}
	// The id must print in full (not short()'d): it is what DELETE
	// /api/v1/tokens/{id} takes, so a truncated id would break list -> copy -> revoke.
	if !strings.Contains(out.String(), aliceID.String()) || !strings.Contains(out.String(), bobID.String()) {
		t.Errorf("output = %q, want both full token ids present", out.String())
	}
}

// An unrevoked token past its expiry lists as expired, not active; a revoked one stays revoked whatever its expiry.
func TestSessionsListCmd_ExpiredToken(t *testing.T) {
	past, future := time.Now().Add(-time.Hour), time.Now().Add(time.Hour)
	srv := newCmdServer(t, http.StatusOK, []types.APIToken{
		{ID: uuid.New(), Principal: "alice", Role: "member", Name: "lapsed", CreatedAt: time.Now(), ExpiresAt: &past},
		{ID: uuid.New(), Principal: "bob", Role: "member", Name: "current", CreatedAt: time.Now(), ExpiresAt: &future},
		{ID: uuid.New(), Principal: "carol", Role: "member", Name: "both", CreatedAt: time.Now(), ExpiresAt: &past, RevokedAt: &past},
	})
	root := rootCmd()
	out := &strings.Builder{}
	root.SetArgs([]string{"session", "list", "--url", srv.URL, "--token", "tok"})
	root.SetOut(out)
	root.SetErr(&strings.Builder{})
	if err := root.Execute(); err != nil {
		t.Fatalf("session list returned error: %v", err)
	}
	want := map[string]string{"alice": "expired", "bob": "active", "carol": "revoked"}
	for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n")[1:] {
		f := strings.Fields(line)
		if len(f) < 8 {
			t.Fatalf("short row %q", line)
		}
		if got := f[len(f)-2]; got != want[f[1]] {
			t.Errorf("%s state = %q, want %q (row %q)", f[1], got, want[f[1]], line)
		}
	}
}

func TestSessionsListCmd_JSON(t *testing.T) {
	srv := newCmdServer(t, http.StatusOK, []types.APIToken{
		{Principal: "alice", Role: "member", Name: "laptop", CreatedAt: time.Now()},
	})

	root := rootCmd()
	out := &strings.Builder{}
	root.SetArgs([]string{"session", "list", "--json", "--url", srv.URL, "--token", "tok"})
	root.SetOut(out)
	root.SetErr(&strings.Builder{})
	if err := root.Execute(); err != nil {
		t.Fatalf("session list --json returned error: %v", err)
	}
	var toks []types.APIToken
	if err := json.Unmarshal([]byte(out.String()), &toks); err != nil {
		t.Fatalf("output not JSON: %v (%s)", err, out.String())
	}
	if len(toks) != 1 || toks[0].Principal != "alice" {
		t.Errorf("decoded %+v, want one token for alice", toks)
	}
}

// session list reads every page of GET /api/v1/tokens: a truncated page, however short, is followed by the
// page one whole limit further on.
func TestSessionsListCmd_ReadsEveryPage(t *testing.T) {
	var offsets []string
	first := types.APIToken{ID: uuid.New(), Principal: "alice", Role: "member", Name: "first", CreatedAt: time.Now()}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		offsets = append(offsets, r.URL.Query().Get("offset"))
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Query().Get("offset") {
		case "0":
			w.Header().Set("X-Wardyn-Truncated", "true")
			_ = json.NewEncoder(w).Encode([]types.APIToken{first})
		case "1000":
			w.Header().Set("X-Wardyn-Truncated", "true")
			_ = json.NewEncoder(w).Encode([]types.APIToken{})
		default:
			// The first token moved onto this page between reads.
			_ = json.NewEncoder(w).Encode([]types.APIToken{first, {ID: uuid.New(), Principal: "bob", Role: "member", Name: "last", CreatedAt: time.Now()}})
		}
	}))
	t.Cleanup(srv.Close)

	root := rootCmd()
	out := &strings.Builder{}
	root.SetArgs([]string{"session", "list", "--url", srv.URL, "--token", "tok"})
	root.SetOut(out)
	root.SetErr(&strings.Builder{})
	if err := root.Execute(); err != nil {
		t.Fatalf("session list returned error: %v", err)
	}
	if !strings.Contains(out.String(), "alice") || !strings.Contains(out.String(), "bob") {
		t.Errorf("output = %q, want the tokens of both pages", out.String())
	}
	if n := strings.Count(out.String(), "alice"); n != 1 {
		t.Errorf("output lists alice %d times, want once: %q", n, out.String())
	}
	if want := []string{"0", "1000", "2000"}; !slices.Equal(offsets, want) {
		t.Errorf("offsets asked for = %v, want %v", offsets, want)
	}
}

// A non-2xx from GET /api/v1/tokens must surface as the same *sdk.APIError
// every other CLI call maps to a process exit code, not a generic decode
// error — pinning listAllAPITokens's decisive-error path.
func TestSessionsListCmd_APIError(t *testing.T) {
	srv := newCmdServer(t, http.StatusForbidden, map[string]string{"error": "forbidden"})

	err := execCmd(t, "session", "list", "--url", srv.URL, "--token", "tok")
	var ae *sdk.APIError
	if !errors.As(err, &ae) {
		t.Fatalf("err = %v, want *sdk.APIError", err)
	}
	if ae.Status != http.StatusForbidden {
		t.Errorf("Status = %d, want 403", ae.Status)
	}
}

// --------------------------------------------------------------------------
// #1492: --timeout bounds the requests, not just the gaps between them
// --------------------------------------------------------------------------

// timedRunServer answers GET /runs/{id} after getDelay with the given state,
// and the audit reads after auditDelay. Every request is counted.
func timedRunServer(t *testing.T, runID uuid.UUID, state types.RunState, getDelay, auditDelay time.Duration, audit []types.AuditEvent) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasPrefix(r.URL.Path, "/api/v1/audit"):
			time.Sleep(auditDelay)
			_ = json.NewEncoder(w).Encode(audit)
		case strings.HasSuffix(r.URL.Path, "/files"):
			_, _ = w.Write([]byte(`{"vcs":"none","path":"/workspace"}`))
		default:
			time.Sleep(getDelay)
			_ = json.NewEncoder(w).Encode(types.AgentRun{ID: runID, State: state})
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &n
}

// TestOperatorWaitTimeoutDoesNotBoundRequests is #1492's reproduction,
// flipped: a read that outlasts --timeout used to be waited for in full, and
// a run that was done when it returned was reported as success after the
// budget. Both wait paths now exit 124 at the budget.
func TestOperatorWaitTimeoutDoesNotBoundRequests(t *testing.T) {
	const timeout = 100 * time.Millisecond
	for _, ready := range []bool{false, true} {
		t.Run(fmt.Sprint("ready=", ready), func(t *testing.T) {
			id := uuid.New()
			state := types.RunCompleted
			if ready {
				state = types.RunRunning
			}
			srv, _ := timedRunServer(t, id, state, 500*time.Millisecond, 0, nil)
			c := &sdk.Client{BaseURL: srv.URL, HTTPClient: &http.Client{Timeout: 5 * time.Second}}
			start := time.Now()
			var err error
			if ready {
				_, err = waitForRunReady(context.Background(), io.Discard, c, id, timeout, false)
			} else {
				err = waitForRun(context.Background(), io.Discard, c, id, timeout)
			}
			elapsed := time.Since(start)
			if code := exitCodeOf(err); code != 124 {
				t.Fatalf("exit = %d (err=%v), want 124: a response after the deadline must not be accepted", code, err)
			}
			if elapsed > timeout+50*time.Millisecond {
				t.Errorf("elapsed = %v, want under %v: the request must be cut at the deadline", elapsed, timeout+50*time.Millisecond)
			}
		})
	}
}

// A run that is FAILED inside the budget but whose audit read is cut off by
// the deadline must still fail: never exit 0, and the code is the documented
// fallback 1.
func TestWaitForRun_FailedWithCutAuditReadIsNeverZero(t *testing.T) {
	setWaitPollInterval(t, time.Millisecond)
	id := uuid.New()
	srv, _ := timedRunServer(t, id, types.RunFailed, 0, 2*time.Second, nil)
	c := &sdk.Client{BaseURL: srv.URL, HTTPClient: &http.Client{Timeout: 5 * time.Second}}
	err := waitForRun(context.Background(), io.Discard, c, id, 150*time.Millisecond)
	if code := exitCodeOf(err); code != 1 {
		t.Fatalf("exit = %d (err=%v), want 1: FAILED with an unreadable exit code is never 0", code, err)
	}
}

// An in-budget FAILED reports run.complete's own exit code.
func TestWaitForRun_InBudgetFailedReportsTheTaskCode(t *testing.T) {
	setWaitPollInterval(t, time.Millisecond)
	id := uuid.New()
	srv, _ := timedRunServer(t, id, types.RunFailed, 0, 0, []types.AuditEvent{
		{Action: "run.complete", Data: json.RawMessage(`{"exit_code":7}`)},
	})
	c := &sdk.Client{BaseURL: srv.URL, HTTPClient: &http.Client{Timeout: 5 * time.Second}}
	err := waitForRun(context.Background(), io.Discard, c, id, 5*time.Second)
	if code := exitCodeOf(err); code != 7 {
		t.Fatalf("exit = %d (err=%v), want 7", code, err)
	}
}

// --timeout <= 0 exits 124 with no request, on every wait path (a clean
// break: it used to mean "poll once, then time out").
func TestWait_NonPositiveTimeoutExits124WithNoRequest(t *testing.T) {
	for _, timeout := range []string{"0", "-1s"} {
		for _, args := range [][]string{
			{"run", "--agent", "claude-code", "--wait", "--timeout", timeout},
			{"run", "wait-ready", uuid.New().String(), "--timeout", timeout},
		} {
			t.Run(strings.Join(args, " "), func(t *testing.T) {
				srv, n := timedRunServer(t, uuid.New(), types.RunCompleted, 0, 0, nil)
				_, err := operatorCommand(t, srv.URL, "", args...)
				if code := exitCodeOf(err); code != 124 {
					t.Fatalf("exit = %d (err=%v), want 124", code, err)
				}
				if got := n.Load(); got != 0 {
					t.Errorf("%d request(s) made for a non-positive timeout", got)
				}
			})
		}
	}
}

// An external cancel is a cancel, not a timeout.
func TestWaitForRun_ParentCancelIsNotATimeout(t *testing.T) {
	id := uuid.New()
	srv, _ := timedRunServer(t, id, types.RunRunning, 0, 0, nil)
	c := &sdk.Client{BaseURL: srv.URL, HTTPClient: &http.Client{Timeout: 5 * time.Second}}
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(50*time.Millisecond, cancel)
	err := waitForRun(ctx, io.Discard, c, id, 10*time.Second)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if code := exitCodeOf(err); code == 124 {
		t.Fatalf("an external cancel reported as a timeout (124)")
	}
}

// Negative: transient poll errors inside the budget are still tolerated.
func TestWaitForRun_TransientErrorsStillTolerated(t *testing.T) {
	setWaitPollInterval(t, time.Millisecond)
	id := uuid.New()
	var polls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if polls.Add(1) <= 3 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(types.AgentRun{ID: id, State: types.RunCompleted})
	}))
	t.Cleanup(srv.Close)
	c := &sdk.Client{BaseURL: srv.URL, HTTPClient: &http.Client{Timeout: 5 * time.Second}}
	if err := waitForRun(context.Background(), io.Discard, c, id, 5*time.Second); err != nil {
		t.Fatalf("err = %v, want success after transient 502s", err)
	}
}

// A --reason over the server's 512-character bound is refused before any request (FUG-L725).
func TestCheckReasonLength(t *testing.T) {
	if err := checkReasonLength(strings.Repeat("é", maxReasonLen)); err != nil {
		t.Fatalf("512 characters must pass: %v", err)
	}
	if err := checkReasonLength(strings.Repeat("é", maxReasonLen+1)); err == nil {
		t.Fatal("513 characters must be refused")
	}
}
