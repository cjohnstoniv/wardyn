// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/types"
	sdk "github.com/cjohnstoniv/wardyn/pkg/client"
)

const (
	importPath = "POST /api/v1/templates/import"
	runsPath   = "POST /api/v1/runs"
)

const runDocYAML = `api_version: wardyn/v1
kind: Run
intent:
  shape: environment
  experience: interactive
  tools:
    - {id: claude-code, kind: harness}
  placement: remote
`

const runDocPolicyYAML = runDocYAML + `  inline_policy:
    allowed_domains: [api.example.test]
`

// runFileRig answers the import door the way the server does for a document that
// decodes (the normalised document is the one it read) and records the create.
func runFileRig(t *testing.T) *routeRig {
	t.Helper()
	return runFileRigAnswering(t, sdk.CreateRunResult{AgentRun: types.AgentRun{ID: uuid.New(), State: types.RunPending}})
}

// runFileRigAnswering is runFileRig whose create answers created.
func runFileRigAnswering(t *testing.T, created sdk.CreateRunResult) *routeRig {
	t.Helper()
	return newRouteRig(t, map[string]func(http.ResponseWriter, []byte){
		importPath: func(w http.ResponseWriter, body []byte) {
			var req sdk.TemplateImportRequest
			_ = json.Unmarshal(body, &req)
			var doc sdk.TemplateDocument
			if err := json.Unmarshal(yamlToJSONForTest(t, req.Source), &doc); err != nil {
				t.Errorf("stub door: %v", err)
			}
			replyJSON(http.StatusOK, sdk.TemplateImportResult{Document: &doc, Diagnostics: []sdk.TemplateDiagnostic{}})(w, nil)
		},
		runsPath: replyJSON(http.StatusCreated, created),
	})
}

func yamlToJSONForTest(t *testing.T, src string) []byte {
	t.Helper()
	out, err := policyToJSON([]byte(src))
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// TestRunFileSendsTheDocumentAsTheRequest: the intent is the request, and the
// title and description come from the flags.
func TestRunFileSendsTheDocumentAsTheRequest(t *testing.T) {
	rig := runFileRig(t)
	file := writeTemplateFile(t, "run.yaml", runDocYAML)
	if _, err := rig.run(t, "run", "--file", file, "--title", "Dev box", "--description", "for Gina"); err != nil {
		t.Fatal(err)
	}
	if got := rig.sent(importPath); len(got) != 1 || !strings.Contains(got[0], `"kind":"Run"`) || !strings.Contains(got[0], `"format":"yaml"`) {
		t.Errorf("the door was not asked for a Run document: %q", got)
	}
	sent := rig.sent(runsPath)
	if len(sent) != 1 {
		t.Fatalf("create requests = %d", len(sent))
	}
	var body map[string]json.RawMessage
	if err := json.Unmarshal([]byte(sent[0]), &body); err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]string{
		"title": `"Dev box"`, "description": `"for Gina"`, "shape": `"environment"`,
		"experience": `"interactive"`, "placement": `"remote"`, "mode_contract": `"0.9"`,
	} {
		if string(body[key]) != want {
			t.Errorf("%s = %s, want %s", key, body[key], want)
		}
	}
	if !strings.Contains(string(body["tools"]), `"claude-code"`) {
		t.Errorf("tools = %s", body["tools"])
	}
}

// TestRunFileSendsInlinePolicyAsOverlay: a document's inline_policy is an overlay onto
// the caller's default policy, so it goes as policy_overlay. Sent as inline_policy it
// would replace that policy.
func TestRunFileSendsInlinePolicyAsOverlay(t *testing.T) {
	rig := runFileRig(t)
	if _, err := rig.run(t, "run", "--file", writeTemplateFile(t, "run.yaml", runDocPolicyYAML)); err != nil {
		t.Fatal(err)
	}
	var body map[string]json.RawMessage
	if err := json.Unmarshal([]byte(rig.sent(runsPath)[0]), &body); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body["policy_overlay"]), "api.example.test") {
		t.Errorf("policy_overlay = %s", body["policy_overlay"])
	}
	if _, ok := body["inline_policy"]; ok {
		t.Errorf("inline_policy was sent: %s", body["inline_policy"])
	}
}

// TestRunFileSendsEachAgentsTask: a document that gives each agent its own task is sent
// with those tasks (#3417); the server's door keeps them for kind Run.
func TestRunFileSendsEachAgentsTask(t *testing.T) {
	rig := runFileRig(t)
	src := `api_version: wardyn/v1
kind: Run
intent:
  experience: background
  workload: {kind: agent_task, agent: claude-code, task: fix the build}
  tools:
    - {id: claude-code, kind: harness}
    - {id: codex-cli, kind: harness, task: review the diff}
  no_repositories_or_drives: true
`
	if _, err := rig.run(t, "run", "--file", writeTemplateFile(t, "run.yaml", src)); err != nil {
		t.Fatal(err)
	}
	var body struct {
		Tools []sdk.IncludedTool `json:"tools"`
	}
	if err := json.Unmarshal([]byte(rig.sent(runsPath)[0]), &body); err != nil || len(body.Tools) != 2 {
		t.Fatalf("tools = %+v (%v)", body.Tools, err)
	}
	if body.Tools[1].Task != "review the diff" {
		t.Errorf("codex-cli task = %q", body.Tools[1].Task)
	}
}

// TestRunFileCarriesWhatTheFlagsMayNot: the placement a document names is not
// overwritten by the placement flags' empty defaults, and a document with no
// inline_policy sends no overlay.
func TestRunFileCarriesWhatTheFlagsMayNot(t *testing.T) {
	rig := runFileRig(t)
	doc := "api_version: wardyn/v1\nkind: Run\nintent:\n  experience: background\n  workload: {kind: command, command: make test}\n  no_repositories_or_drives: true\n  runner_id: r1\n  placement: local\n"
	if _, err := rig.run(t, "run", "--file", writeTemplateFile(t, "run.yaml", doc)); err != nil {
		t.Fatal(err)
	}
	var req sdk.CreateRunRequest
	if err := json.Unmarshal([]byte(rig.sent(runsPath)[0]), &req); err != nil {
		t.Fatal(err)
	}
	if req.Placement != sdk.PlacementLocal || req.RunnerID != "r1" || req.Workload == nil || req.Workload.Command != "make test" {
		t.Errorf("request = %+v", req)
	}
}

// TestRunFileStandsAloneBesideItsAllowedFlags: no per-field flag rides beside
// --file (A16), and nothing is sent when one does.
func TestRunFileStandsAloneBesideItsAllowedFlags(t *testing.T) {
	rig := runFileRig(t)
	file := writeTemplateFile(t, "run.yaml", runDocYAML)
	for _, flags := range [][]string{
		{"--agent", "claude-code"}, {"--task", "x"}, {"--policy-file", "p.yaml"}, {"--experience", "interactive"},
		{"--placement", "remote"}, {"--ends-in", "1h"}, {"--workspace", uuid.NewString()},
	} {
		_, err := rig.run(t, append([]string{"run", "--file", file}, flags...)...)
		if err == nil || !strings.Contains(err.Error(), "--file carries the whole run: remove "+flags[0]) {
			t.Errorf("--file with %v = %v", flags, err)
		}
	}
	if n := len(rig.sent(importPath)) + len(rig.sent(runsPath)); n != 0 {
		t.Errorf("a refused combination still sent %d request(s)", n)
	}
	if _, err := rig.run(t, "run", "--file", file, "--title", "t", "--json"); err != nil {
		t.Errorf("--file with --title and --json = %v", err)
	}
}

// TestRunFileTakesTheMachineKindFromFlags: a document cannot carry machine_kind or macos_base (the door
// refuses them), so they stand beside --file as flags and reach the create request.
func TestRunFileTakesTheMachineKindFromFlags(t *testing.T) {
	rig := runFileRig(t)
	file := writeTemplateFile(t, "run.yaml", runDocYAML)
	if _, err := rig.run(t, "run", "--file", file, "--machine-kind", "macos_vm", "--macos-base", "Xcode"); err != nil {
		t.Fatal(err)
	}
	var req sdk.CreateRunRequest
	if err := json.Unmarshal([]byte(rig.sent(runsPath)[0]), &req); err != nil {
		t.Fatal(err)
	}
	if req.MachineKind != "macos_vm" || req.MacOSBase != "Xcode" {
		t.Errorf("request = %+v", req)
	}
}

// TestRunFileReportsTheDoorsDiagnosticsAndLaunchesNothing.
func TestRunFileReportsTheDoorsDiagnosticsAndLaunchesNothing(t *testing.T) {
	rig := newRouteRig(t, map[string]func(http.ResponseWriter, []byte){
		importPath: replyJSON(http.StatusOK, sdk.TemplateImportResult{Diagnostics: []sdk.TemplateDiagnostic{
			{Path: "intent.title", Reason: "template_field_excluded", Message: "A run is named when it is launched."},
		}}),
	})
	_, err := rig.run(t, "run", "--file", writeTemplateFile(t, "run.json", `{"api_version":"wardyn/v1","kind":"Run","intent":{"title":"t"}}`))
	if err == nil || !strings.Contains(err.Error(), "1 problem") {
		t.Fatalf("error = %v", err)
	}
	if n := len(rig.sent(runsPath)); n != 0 {
		t.Errorf("a refused document still created a run (%d)", n)
	}
}

// TestRunFileReadsStdin: '-' reads the document from stdin without --format.
func TestRunFileReadsStdin(t *testing.T) {
	rig := runFileRig(t)
	if err := execCmdStdin(t, runDocYAML, "run", "--file", "-", "--url", rig.URL, "--token", "tok"); err != nil {
		t.Fatal(err)
	}
	if n := len(rig.sent(runsPath)); n != 1 {
		t.Errorf("creates = %d", n)
	}
}

// TestRunFileTakesMaxWait: --max-wait stands beside --file and sets the request's max_wait_sec.
func TestRunFileTakesMaxWait(t *testing.T) {
	rig := runFileRig(t)
	if _, err := rig.run(t, "run", "--file", writeTemplateFile(t, "run.yaml", runDocYAML), "--max-wait", "5m"); err != nil {
		t.Fatal(err)
	}
	var req sdk.CreateRunRequest
	if err := json.Unmarshal([]byte(rig.sent(runsPath)[0]), &req); err != nil {
		t.Fatal(err)
	}
	if req.MaxWaitSec == nil || *req.MaxWaitSec != 300 {
		t.Errorf("max_wait_sec = %v, want 300", req.MaxWaitSec)
	}
}

// TestRunFileLegacyInteractiveGetsTheWaitRefusalAndTheAttachHint: a document carrying
// interactive: true is handled as --interactive is.
func TestRunFileLegacyInteractiveGetsTheWaitRefusalAndTheAttachHint(t *testing.T) {
	doc := "api_version: wardyn/v1\nkind: Run\nintent:\n  interactive: true\n"
	file := writeTemplateFile(t, "run.yaml", doc)
	rig := runFileRig(t)
	_, err := rig.run(t, "run", "--file", file, "--wait")
	if err == nil || !strings.Contains(err.Error(), "mutually exclusive") {
		t.Fatalf("--file with interactive: true and --wait = %v, want the refusal", err)
	}
	if n := len(rig.sent(runsPath)); n != 0 {
		t.Errorf("a refused combination created %d run(s)", n)
	}
	out, err := rig.run(t, "run", "--file", file)
	if err != nil || !strings.Contains(out, "wardyn attach") {
		t.Errorf("out = %q, %v; want the attach hint", out, err)
	}
}

// TestRunFileAdoptedShowsItsTicketOnce: a document whose workload is adopted is created and its one-time ticket and
// adoption view are printed, and under --json the object carries adoption_ticket and adoption: the create's answer is
// the only one with the ticket. --idempotency-key, which an adopted create cannot take, is refused before anything is
// sent.
func TestRunFileAdoptedShowsItsTicketOnce(t *testing.T) {
	const doc = "api_version: wardyn/v1\nkind: Run\nintent:\n  experience: background\n" +
		"  workload: {kind: adopted, namespace: team-a, containers: [{name: app, image: registry.example/app@sha256:aaaa, cpu_millis: 500, memory_mib: 512}]}\n"
	answer := sdk.CreateRunResult{AgentRun: types.AgentRun{ID: uuid.New(), State: types.RunPending}, AdoptionTicket: "tkt-once",
		Adoption: &sdk.RunAdoption{Namespace: "team-a", State: "waiting", PodRequirements: &sdk.AdoptionPodRequirements{
			SchedulingGate: "wardyn.dev/adopt", TicketAnnotation: "wardyn.dev/run-ticket", Labels: map[string]string{"wardyn.managed": "true"},
			EnvConfigMap: "wardyn-run-x-env", CAConfigMap: "wardyn-run-x-ca"}}}
	file := writeTemplateFile(t, "run.yaml", doc)

	text := runFileRigAnswering(t, answer)
	out, err := text.run(t, "run", "--file", file)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"adoption ticket (shown once; it cannot be read again): tkt-once", "adoption: namespace team-a, state waiting",
		"the ticket in annotation wardyn.dev/run-ticket", "labels wardyn.managed=true"} {
		if !strings.Contains(out, want) {
			t.Errorf("text output lacks %q:\n%s", want, out)
		}
	}
	if n := strings.Count(out, "tkt-once"); n != 1 {
		t.Errorf("the ticket is printed %d times, want once:\n%s", n, out)
	}

	js := runFileRigAnswering(t, answer)
	out, err = js.run(t, "run", "--file", file, "--json")
	if err != nil {
		t.Fatal(err)
	}
	var got sdk.CreateRunResult
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("--json output is not one object: %v\n%s", err, out)
	}
	if got.AdoptionTicket != "tkt-once" || got.Adoption == nil || got.Adoption.State != "waiting" || got.ID != answer.ID {
		t.Errorf("--json object: ticket %q, adoption %+v, id %s; want the ticket and the adoption view", got.AdoptionTicket, got.Adoption, got.ID)
	}

	keyed := runFileRigAnswering(t, answer)
	if _, err := keyed.run(t, "run", "--file", file, "--idempotency-key", "build-7"); !errors.Is(err, errAdoptedIdempotencyKey) {
		t.Errorf("--idempotency-key with an adopted workload: err = %v, want it refused", err)
	}
	if n := len(keyed.sent(runsPath)); n != 0 {
		t.Errorf("create requests = %d, want none after the refusal", n)
	}
}
