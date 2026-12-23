// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/agentpolicy"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/cjohnstoniv/wardyn/pkg/client"
)

// TestDispatchModeEnvCarriesTheAutonomyLevel pins the announcement half: the
// sandbox is told the level the launch gate froze on the RUN ROW, never a value
// a dispatch lane passed alongside it, so the env, the file and the audit trail
// cannot name three levels for one run. Absent — not blank — for every run no
// rubric bound, which is the absent-row rule the whole governance surface
// follows.
func TestDispatchModeEnvCarriesTheAutonomyLevel(t *testing.T) {
	for _, c := range []struct {
		name  string
		level types.AutonomyLevel
		want  string // "" means the key must be ABSENT
	}{
		{"gated", types.AutonomyL1, "L1"},
		{"unattended", types.AutonomyL2, "L2"},
		{"unrestricted still says which rung", types.AutonomyL3, "L3"},
		{"nothing bound this run", "", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			env := map[string]string{}
			applyDispatchModeEnv(env, types.AgentRun{ID: uuid.New(), AutonomyLevel: c.level}, dispatchParams{})
			got, present := env["WARDYN_AUTONOMY_LEVEL"]
			if c.want == "" {
				if present {
					t.Errorf("Env[WARDYN_AUTONOMY_LEVEL] = %q, want the key absent for an unbound run", got)
				}
				return
			}
			if got != c.want {
				t.Errorf("Env[WARDYN_AUTONOMY_LEVEL] = %q (present=%v), want %q", got, present, c.want)
			}
		})
	}
}

// agentPolicyDatum is the run.agent_policy.write payload.
type agentPolicyDatum struct {
	Agent     string `json:"agent"`
	Level     string `json:"level"`
	Path      string `json:"path"`
	Bytes     int    `json:"bytes"`
	Delivered bool   `json:"delivered"`
	Reason    string `json:"reason"`
	Variant   string `json:"variant"`
	// ToolApprovals is "hold" on a hold-lane run.
	ToolApprovals string `json:"tool_approvals"`
	// ToolRules counts an interactive run's tool rules the document carries.
	ToolRules int `json:"tool_rules"`
}

// agentPolicyDispatch dispatches one run at the given agent + level through
// fr and returns the spec the runner received and the run.agent_policy.write row
// dispatch recorded (nil when there is none).
//
// Driven through the REAL dispatchRun rather than by calling the helpers
// directly: "an L1 claude-code dispatch carries the file and the row, an L3
// one carries neither" is a claim about dispatch, and a direct call would
// still pass with the call site deleted.
func agentPolicyDispatch(t *testing.T, fr *fakeRunner, agent string, level types.AutonomyLevel) (runner.SandboxSpec, *agentPolicyDatum, *dispatchTestStore) {
	t.Helper()
	// No task: no agent exec / completion watcher, this is about composition.
	return agentPolicyDispatchTask(t, fr, agent, level, "")
}

// agentPolicyDispatchTask is agentPolicyDispatch with a task, for the paths
// where the agent's Exec is what creates its container.
func agentPolicyDispatchTask(t *testing.T, fr *fakeRunner, agent string, level types.AutonomyLevel, task string) (runner.SandboxSpec, *agentPolicyDatum, *dispatchTestStore) {
	t.Helper()
	return agentPolicyDispatchParams(t, fr, agent, level, task, dispatchParams{})
}

// agentPolicyDispatchParams is agentPolicyDispatchTask with the posture fields
// of dispatchParams (Interactive, ToolApprovals) taken from p.
func agentPolicyDispatchParams(t *testing.T, fr *fakeRunner, agent string, level types.AutonomyLevel, task string, p dispatchParams) (runner.SandboxSpec, *agentPolicyDatum, *dispatchTestStore) {
	t.Helper()
	return agentPolicyDispatchCeiling(t, fr, agent, level, task, p, governanceCeiling{})
}

// agentPolicyDispatchCeiling is agentPolicyDispatchParams under the given resolved ceiling.
func agentPolicyDispatchCeiling(t *testing.T, fr *fakeRunner, agent string, level types.AutonomyLevel, task string, p dispatchParams, c governanceCeiling) (runner.SandboxSpec, *agentPolicyDatum, *dispatchTestStore) {
	t.Helper()
	srv, st, audit, run := dispatchTeardownFixture(t, fr, types.RunPending)
	run.Agent, run.AutonomyLevel = agent, level
	run.Task = task
	srv.dispatchRun(context.Background(), run, ceilingForDispatch(c, adoEntraUngraded(), bedrockCredUngraded()), dispatchParams{
		RunToken: "run-token", Image: "wardyn/claude-code:latest",
		Interactive: p.Interactive, ToolApprovals: p.ToolApprovals, TaskMode: p.TaskMode, HoldImposed: p.HoldImposed,
	})
	ev := findAudit(audit.snapshot(), run.ID, "run.agent_policy.write", "success")
	if ev == nil {
		return fr.lastSpec, nil, st
	}
	var data agentPolicyDatum
	if err := json.Unmarshal(ev.Data, &data); err != nil {
		t.Fatalf("decode run.agent_policy.write data %s: %v", ev.Data, err)
	}
	return fr.lastSpec, &data, st
}

// TestAgentPolicyDispatchDeliversTheGatedRunsFile is the acceptance criterion:
// an L1 claude-code run's spec carries the L1 document, byte for byte, at the
// path Claude Code reads, and the row says it was delivered.
func TestAgentPolicyDispatchDeliversTheGatedRunsFile(t *testing.T) {
	spec, data, _ := agentPolicyDispatch(t, &fakeRunner{}, "claude-code", types.AutonomyL1)
	golden, err := os.ReadFile("../agentpolicy/testdata/L1-managed-settings.json")
	if err != nil {
		t.Fatal(err)
	}
	if len(spec.ManagedFiles) != 1 {
		t.Fatalf("spec.ManagedFiles = %d entries, want the one L1 document", len(spec.ManagedFiles))
	}
	mf := spec.ManagedFiles[0]
	if mf.Path != agentpolicy.ClaudeCodeManagedSettingsPath {
		t.Errorf("managed file path = %q, want %q", mf.Path, agentpolicy.ClaudeCodeManagedSettingsPath)
	}
	if !bytes.Equal(mf.Content, golden) {
		t.Errorf("managed file content = %s, want the L1 golden %s", mf.Content, golden)
	}
	if err := runner.ValidateManagedFiles(spec.ManagedFiles); err != nil {
		t.Errorf("the spec's managed files fail the runner contract: %v", err)
	}
	if data == nil {
		t.Fatal("an L1 claude-code dispatch recorded no run.agent_policy.write row")
	}
	if data.Agent != "claude-code" || data.Level != "L1" || data.Path != agentpolicy.ClaudeCodeManagedSettingsPath {
		t.Errorf("row = %+v, want claude-code/L1 at %s", *data, agentpolicy.ClaudeCodeManagedSettingsPath)
	}
	if data.Bytes != len(golden) {
		t.Errorf("row bytes = %d, want %d", data.Bytes, len(golden))
	}
	if !data.Delivered || data.Reason != "" {
		t.Errorf("row delivered=%v reason=%q, want delivered=true with no reason", data.Delivered, data.Reason)
	}
	if spec.Env["WARDYN_AUTONOMY_LEVEL"] != "L1" {
		t.Errorf("sandbox Env[WARDYN_AUTONOMY_LEVEL] = %q, want L1 alongside the file", spec.Env["WARDYN_AUTONOMY_LEVEL"])
	}
}

// TestAgentPolicyDispatchWithoutTheCapabilityRunsUndelivered: a runner that
// cannot place the file root-owned gets no file — one it could not protect
// would be a ceiling the agent can rewrite — and the run still launches, with
// the row saying so and why.
func TestAgentPolicyDispatchWithoutTheCapabilityRunsUndelivered(t *testing.T) {
	fr := &fakeRunner{noManagedFiles: true}
	spec, data, _ := agentPolicyDispatch(t, fr, "claude-code", types.AutonomyL1)
	if fr.createCalls != 1 {
		t.Fatalf("CreateSandbox calls = %d, want 1: a runner without the capability still runs the run", fr.createCalls)
	}
	if len(spec.ManagedFiles) != 0 {
		t.Errorf("spec carried %d managed files to a runner that does not deliver them", len(spec.ManagedFiles))
	}
	if data == nil {
		t.Fatal("no run.agent_policy.write row for a gated run whose file was withheld")
	}
	if data.Delivered {
		t.Error("row says delivered=true, but the runner cannot deliver managed files")
	}
	if !strings.Contains(data.Reason, "does not deliver managed files") {
		t.Errorf("row reason = %q, want it to name the missing runner capability", data.Reason)
	}
}

// TestAgentPolicyDispatchImageRefusalFailsTheRunWithAHint: the Docker
// driver refuses a managed-file run whose image could undo the file (USER
// root, or /etc writable). That refusal must land on the run as its failure
// hint, and no row may claim delivery for a sandbox that never existed.
func TestAgentPolicyDispatchImageRefusalFailsTheRunWithAHint(t *testing.T) {
	refusal := `docker: managed files need an image whose USER is a non-root user; this image (USER "") runs its workload as root, which owns /etc and may rename /etc/claude-code aside and replace the file`
	fr := &fakeRunner{createErr: errors.New(refusal)}
	spec, data, st := agentPolicyDispatch(t, fr, "claude-code", types.AutonomyL1)
	if len(spec.ManagedFiles) != 1 {
		t.Fatal("the file never reached the spec — this test would then pass for the wrong reason")
	}
	if st.state != types.RunFailed {
		t.Errorf("run state = %s, want FAILED", st.state)
	}
	if !strings.Contains(st.failureHint, refusal) {
		t.Errorf("failure hint = %q, want it to carry the driver's refusal %q", st.failureHint, refusal)
	}
	if data != nil {
		t.Errorf("run.agent_policy.write %+v recorded for a sandbox that was never created", *data)
	}
}

// TestAgentPolicyDispatchCarriesNothingWhereThereIsNoLayer: an unrestricted
// run, a run no rubric bound, and an agent with no managed-settings mechanism
// get neither a file nor a row. A row saying "no file, and there was never
// going to be one" would be noise on every run.
func TestAgentPolicyDispatchCarriesNothingWhereThereIsNoLayer(t *testing.T) {
	for _, c := range []struct {
		name  string
		agent string
		level types.AutonomyLevel
	}{
		{"unrestricted level", "claude-code", types.AutonomyL3},
		{"nothing bound this run", "claude-code", ""},
		{"agent with no managed-settings file", "codex-cli", types.AutonomyL1},
	} {
		t.Run(c.name, func(t *testing.T) {
			spec, data, _ := agentPolicyDispatch(t, &fakeRunner{}, c.agent, c.level)
			if len(spec.ManagedFiles) != 0 {
				t.Errorf("spec carried %d managed files for a run with no agent-side layer", len(spec.ManagedFiles))
			}
			if data != nil {
				t.Errorf("dispatch recorded run.agent_policy.write %+v for a run with no agent-side layer", *data)
			}
		})
	}
}

// TestAgentPolicyDispatchFailsTheRunWhenCapabilitiesAreUnknown: a gated run
// whose runner cannot say whether it delivers managed files is not launched.
// Withholding the file there would be the one silent route to a gated run with
// no managed layer, since both shipped runners have the capability.
func TestAgentPolicyDispatchFailsTheRunWhenCapabilitiesAreUnknown(t *testing.T) {
	fr := &fakeRunner{capsErr: errors.New("docker info: connection refused")}
	_, data, st := agentPolicyDispatch(t, fr, "claude-code", types.AutonomyL1)
	if fr.createCalls != 0 {
		t.Errorf("CreateSandbox calls = %d, want 0: the run must not launch on an unknown capability", fr.createCalls)
	}
	if st.state != types.RunFailed {
		t.Errorf("run state = %s, want FAILED", st.state)
	}
	for _, want := range []string{"capabilities could not be confirmed", "autonomy level L1"} {
		if !strings.Contains(st.failureHint, want) {
			t.Errorf("failure hint = %q, want it to say %q", st.failureHint, want)
		}
	}
	// SF-12: the driver's own error text (here, a Docker daemon message) is
	// audited, never handed to the member as their FailureHint.
	if strings.Contains(st.failureHint, "connection refused") {
		t.Errorf("failure hint = %q, must not carry the driver's own error text", st.failureHint)
	}
	if data != nil {
		t.Errorf("run.agent_policy.write %+v recorded for a run that never launched", *data)
	}

	// A run with no agent-side layer never asks, so the same error does not
	// stop it here.
	fr = &fakeRunner{capsErr: errors.New("docker info: connection refused")}
	_, _, st = agentPolicyDispatch(t, fr, "claude-code", types.AutonomyL3)
	// The outcome, not the failure sentence: a hint that has since been reworded cannot hide a failure.
	if fr.createCalls != 1 || st.state == types.RunFailed {
		t.Errorf("L3 run: CreateSandbox calls = %d, state = %s (hint %q), want 1 and not FAILED: it never needed the capability read",
			fr.createCalls, st.state, st.failureHint)
	}
}

// TestAgentPolicyDispatchExecLessRowWaitsForTheAgent: on an exec-less runner
// (krun) CreateSandbox returns before any agent container exists, and the
// driver delivers the file — or refuses the image — at Exec. The row is
// written only once Exec has succeeded, and never for a refused one. Even
// then it records delivered:false: libkrun may run the guest as root, which
// the file's immutability depends on it not being, and that is unverified.
// A refused Exec fails the run with the fixed agent-start hint; the driver's
// text goes to the server log, not to the run's owner.
func TestAgentPolicyDispatchExecLessRowWaitsForTheAgent(t *testing.T) {
	krun := map[types.ConfinementClass]string{types.CC1: "oci/krun"}

	t.Run("recorded once the agent starts, as unverified", func(t *testing.T) {
		fr := &fakeRunner{capsResolved: krun}
		spec, data, _ := agentPolicyDispatchTask(t, fr, "claude-code", types.AutonomyL1, "do the thing")
		if len(spec.ManagedFiles) != 1 {
			t.Fatalf("spec.ManagedFiles = %d entries, want the L1 document still placed", len(spec.ManagedFiles))
		}
		if fr.execCount() != 1 {
			t.Fatalf("Exec calls = %d, want 1", fr.execCount())
		}
		if data == nil {
			t.Fatal("no run.agent_policy.write row once the agent's Exec succeeded")
		}
		if data.Delivered || data.Reason != "unverified on this runtime: libkrun may run the guest as root" {
			t.Errorf("row delivered=%v reason=%q, want delivered=false with the krun ruling's reason", data.Delivered, data.Reason)
		}
	})

	t.Run("refused at Exec: no row", func(t *testing.T) {
		refusal := `docker: managed files need an image whose USER is a non-root user; this image (USER "0") runs its workload as root, which owns /etc and may rename /etc/claude-code aside and replace the file`
		fr := &fakeRunner{capsResolved: krun, execErr: errors.New(refusal)}
		_, data, st := agentPolicyDispatchTask(t, fr, "claude-code", types.AutonomyL1, "do the thing")
		if data != nil {
			t.Errorf("run.agent_policy.write %+v recorded, but the driver refused the file at Exec and no agent ever ran", *data)
		}
		if st.state != types.RunFailed || st.failureHint != agentStartUnknownHint {
			t.Errorf("run state %s hint %q, want FAILED with the fixed start hint %q and none of the driver's text", st.state, st.failureHint, agentStartUnknownHint)
		}
	})
}

// TestAgentPolicyDispatchHoldRunGetsTheGatedFile is #358 through the real
// dispatch: a tool_approvals=hold run with no rubric-bound level (or an L2/L3
// one) used to get no managed file, so a repository `permissions.allow` rule
// ran tools before wardyn-toolgate was asked. Every hold run now carries the
// L1 document, whose allowManagedPermissionRulesOnly makes the CLI ignore
// repository and user rules, next to the env that selects the hold lane.
func TestAgentPolicyDispatchHoldRunGetsTheGatedFile(t *testing.T) {
	golden, err := os.ReadFile("../agentpolicy/testdata/L1-managed-settings.json")
	if err != nil {
		t.Fatal(err)
	}
	for _, level := range []types.AutonomyLevel{"", types.AutonomyL2, types.AutonomyL3} {
		t.Run("level "+string(level), func(t *testing.T) {
			spec, data, _ := agentPolicyDispatchParams(t, &fakeRunner{}, "claude-code", level, "", dispatchParams{ToolApprovals: "hold"})
			if spec.Env["WARDYN_TOOL_APPROVALS"] != "hold" {
				t.Fatalf("Env[WARDYN_TOOL_APPROVALS] = %q, want hold: this test is about the hold lane", spec.Env["WARDYN_TOOL_APPROVALS"])
			}
			if len(spec.ManagedFiles) != 1 || !bytes.Equal(spec.ManagedFiles[0].Content, golden) {
				t.Fatalf("spec.ManagedFiles = %+v, want the one L1 document: a hold run with no managed layer lets a repository allow rule answer before the gate", spec.ManagedFiles)
			}
			if spec.ManagedFiles[0].Path != agentpolicy.ClaudeCodeManagedSettingsPath {
				t.Errorf("managed file path = %q, want %q", spec.ManagedFiles[0].Path, agentpolicy.ClaudeCodeManagedSettingsPath)
			}
			if data == nil || !data.Delivered || data.ToolApprovals != "hold" || data.Level != string(level) {
				t.Errorf("row = %+v, want delivered, tool_approvals=hold, level %q", data, level)
			}
		})
	}
	// Not the hold lane: an interactive run never carries the hold env, so a
	// ToolApprovals value on it changes nothing, an auto run no rubric bound
	// stays byte for byte as before, and an exec run (BYOA/CI plain-command
	// lane) has no agent process to hold — maybe_exec_task_mode execs the
	// command and never reaches the harness launch that would read the hold
	// env, so the file would sit unread while, on a custom image whose USER is
	// root, the Docker driver refuses the launch outright for it (#358 review).
	for name, p := range map[string]dispatchParams{
		"interactive":  {Interactive: true, ToolApprovals: "hold"},
		"auto unbound": {ToolApprovals: "auto"},
		"exec":         {ToolApprovals: "hold", TaskMode: "exec"},
	} {
		t.Run(name, func(t *testing.T) {
			spec, data, _ := agentPolicyDispatchParams(t, &fakeRunner{}, "claude-code", "", "", p)
			if len(spec.ManagedFiles) != 0 || data != nil {
				t.Errorf("spec.ManagedFiles = %d, row = %+v, want neither off the hold lane", len(spec.ManagedFiles), data)
			}
			if spec.Env["WARDYN_TOOL_APPROVALS"] != "" {
				t.Errorf("Env[WARDYN_TOOL_APPROVALS] = %q, want unset off the hold lane", spec.Env["WARDYN_TOOL_APPROVALS"])
			}
		})
	}
	// Same exec exclusion at an L2/L3 level, which (unlike the "" case above)
	// brings its own document off the hold lane — an exec run must not get the
	// HOLD LANE's L1 substitution merely because ToolApprovals says hold.
	for _, level := range []types.AutonomyLevel{types.AutonomyL2, types.AutonomyL3} {
		t.Run("exec level "+string(level), func(t *testing.T) {
			spec, data, _ := agentPolicyDispatchParams(t, &fakeRunner{}, "claude-code", level, "", dispatchParams{ToolApprovals: "hold", TaskMode: "exec"})
			if data != nil && data.ToolApprovals == "hold" {
				t.Errorf("row = %+v, want no tool_approvals=hold row for an exec run", data)
			}
			if len(spec.ManagedFiles) == 1 && bytes.Equal(spec.ManagedFiles[0].Content, golden) {
				t.Errorf("spec.ManagedFiles = %+v, want no HOLD-LANE (L1) substitution on an exec run", spec.ManagedFiles)
			}
		})
	}
}

// TestAgentPolicyDispatchImposedHoldNeedsADeliveredFile: a hold governance or the run's policy imposed needs Claude
// Code's managed settings, so a runner that does not deliver them, or cannot vouch for them (krun), refuses the run
// before any sandbox exists, naming the cause and what to change. The same hold on a capable runner gets the gated
// file, and a hold the person chose still launches without it (A-Q3).
func TestAgentPolicyDispatchImposedHoldNeedsADeliveredFile(t *testing.T) {
	const noFile = `runner "fake" does not deliver managed files`
	krun := map[types.ConfinementClass]string{types.CC1: "oci/krun"}
	for _, cause := range []string{holdByProfile, holdByAutonomy, holdByInnerWalls, holdByPolicyRules} {
		for name, c := range map[string]struct {
			fr  *fakeRunner
			gap string
		}{
			"no managed files": {&fakeRunner{noManagedFiles: true}, noFile},
			"krun":             {&fakeRunner{capsResolved: krun}, krunManagedFilesUnverified},
		} {
			t.Run(cause+", "+name, func(t *testing.T) {
				_, data, st := agentPolicyDispatchParams(t, c.fr, "claude-code", "", "", dispatchParams{ToolApprovals: "hold", HoldImposed: cause})
				if c.fr.createCalls != 0 || st.state != types.RunFailed {
					t.Fatalf("CreateSandbox calls = %d, state = %s, want 0 and FAILED", c.fr.createCalls, st.state)
				}
				if want := string(imposedHoldRefusal(cause, c.gap)); st.failureHint != want {
					t.Errorf("failure hint = %q, want %q", st.failureHint, want)
				}
				if data != nil {
					t.Errorf("run.agent_policy.write %+v recorded for a run that was not launched", *data)
				}
			})
		}
	}

	t.Run("a capable runner gets the gated file", func(t *testing.T) {
		golden, err := os.ReadFile("../agentpolicy/testdata/L1-managed-settings.json")
		if err != nil {
			t.Fatal(err)
		}
		spec, data, _ := agentPolicyDispatchParams(t, &fakeRunner{}, "claude-code", types.AutonomyL1, "", dispatchParams{ToolApprovals: "hold", HoldImposed: holdByAutonomy})
		if len(spec.ManagedFiles) != 1 || !bytes.Equal(spec.ManagedFiles[0].Content, golden) {
			t.Fatalf("spec.ManagedFiles = %+v, want the one L1 document", spec.ManagedFiles)
		}
		if data == nil || !data.Delivered || data.ToolApprovals != "hold" {
			t.Errorf("row = %+v, want delivered with tool_approvals=hold", data)
		}
	})

	t.Run("a hold the person chose launches without the file", func(t *testing.T) {
		fr := &fakeRunner{noManagedFiles: true}
		spec, data, _ := agentPolicyDispatchParams(t, fr, "claude-code", "", "", dispatchParams{ToolApprovals: "hold"})
		if fr.createCalls != 1 || len(spec.ManagedFiles) != 0 {
			t.Fatalf("CreateSandbox calls = %d, managed files = %d, want 1 and none", fr.createCalls, len(spec.ManagedFiles))
		}
		if data == nil || data.Delivered || data.Reason != noFile {
			t.Errorf("row = %+v, want delivered:false with reason %q", data, noFile)
		}
	})
}

// TestHoldImposedByNamesWhatImposedTheHold: each site that puts a background run on the hold lane whatever the caller
// sent is a cause, also when the caller sent tool_approvals=hold too. A policy's tool rules or inner walls count only
// where an admin wrote them (the ceiling, a stored or default policy, or an agent rule that binds the run) and the run
// carries them; a hold the person chose, in their request or their own inline_policy, names none. An agent rule's hold
// names that agent's rules, also where the ceiling holds the same way.
func TestHoldImposedByNamesWhatImposedTheHold(t *testing.T) {
	held := createRunRequest{Agent: "claude-code", Task: "t", ToolApprovals: "hold"}
	personal := held
	personal.Tools = []client.IncludedTool{{ID: "claude-code", Kind: "harness", DefaultEffect: types.ToolHold}}
	interactive := held
	interactive.Interactive = true
	exec := held
	exec.TaskMode = "exec"
	none := types.RunPolicySpec{}
	rules := types.RunPolicySpec{ToolRules: []types.ToolRule{{Tool: "Bash", Effect: types.ToolHold}}}
	argRules := types.RunPolicySpec{ToolArgRules: []types.ToolArgRule{{Tool: "mcp__fs__write"}}}
	walls := types.RunPolicySpec{HarnessInnerWalls: &types.HarnessInnerWalls{Approvals: types.InnerApprovalsWardyn}}
	profile := governanceCeiling{Unit: &ResolvedUnit{ID: uuid.New(), Name: "held"}, Spec: rules}
	from := func(kind string, spec types.RunPolicySpec) policySourceRecord {
		return policySourceRecord{Kind: kind, Spec: spec}
	}
	// An agent rule's part as agentRulesRunStep keeps it, on a run whose policy is the person's own.
	rule := func(r types.AgentRules) policySourceRecord {
		r.Harness = claudeCodeHarness
		return policySourceRecord{Kind: policyKindInline, agentRulesHold: []types.AgentRules{r}}
	}
	byRule := holdByAgentRules(claudeCodeHarness)
	for name, c := range map[string]struct {
		req     createRunRequest
		spec    types.RunPolicySpec
		ceiling governanceCeiling
		source  policySourceRecord
		level   types.AutonomyLevel
		want    string
	}{
		"the profile's tool rules":                   {held, rules, profile, from(policyKindUnit, rules), "", holdByProfile},
		"the autonomy level":                         {held, none, governanceCeiling{}, from(policyKindDefault, none), types.AutonomyL1, holdByAutonomy},
		"a default policy's inner walls":             {held, walls, governanceCeiling{}, from(policyKindDefault, walls), "", holdByInnerWalls},
		"the ceiling's inner walls":                  {held, walls, governanceCeiling{Spec: walls}, from(policyKindInline, none), "", holdByInnerWalls},
		"a stored policy's tool rules":               {held, rules, governanceCeiling{}, from(policyKindStored, rules), "", holdByPolicyRules},
		"a stored policy's argument rules":           {held, argRules, governanceCeiling{}, from(policyKindStored, argRules), "", holdByPolicyRules},
		"the deployment default's rules, clamped in": {held, rules, governanceCeiling{Spec: rules}, from(policyKindInline, none), "", holdByPolicyRules},
		"an agent rule's tool rules":                 {held, rules, governanceCeiling{}, rule(types.AgentRules{Spec: types.PersonalWallsSpec{ToolRules: &rules.ToolRules}}), "", byRule},
		"an agent rule's inner walls":                {held, walls, governanceCeiling{}, rule(types.AgentRules{InnerWalls: walls.HarnessInnerWalls}), "", byRule},
		"the ceiling's rules and an agent rule's":    {held, rules, governanceCeiling{Spec: rules}, rule(types.AgentRules{Spec: types.PersonalWallsSpec{ToolRules: &rules.ToolRules}}), "", byRule},
		"the person's own inline tool rules":         {held, rules, governanceCeiling{}, from(policyKindInline, rules), "", ""},
		"the person's own inline inner walls":        {held, walls, governanceCeiling{}, from(policyKindInline, walls), "", ""},
		"an admin's rules the run does not carry":    {personal, none, governanceCeiling{Spec: rules}, from(policyKindStored, none), "", ""},
		"a hold the person sent":                     {held, none, governanceCeiling{}, from(policyKindDefault, none), types.AutonomyL2, ""},
		"the person's own tool rules":                {personal, none, governanceCeiling{}, from(policyKindDefault, none), "", ""},
		"an interactive run":                         {interactive, rules, profile, from(policyKindUnit, rules), types.AutonomyL1, ""},
		"an exec run under a stored policy's rules":  {exec, rules, governanceCeiling{}, from(policyKindStored, rules), "", ""},
	} {
		if got := holdImposedBy(c.req, c.spec, c.ceiling, c.source, c.level); got != c.want {
			t.Errorf("%s: holdImposedBy = %q, want %q", name, got, c.want)
		}
	}
}

// TestAgentPolicyDispatchHoldRunUnknownCapabilitiesFailsClosed: a hold run is
// now one that needs its file, so an unreadable capability fails it with a
// hint that names the hold, not a blank level.
func TestAgentPolicyDispatchHoldRunUnknownCapabilitiesFailsClosed(t *testing.T) {
	fr := &fakeRunner{capsErr: errors.New("docker info: connection refused")}
	_, _, st := agentPolicyDispatchParams(t, fr, "claude-code", "", "", dispatchParams{ToolApprovals: "hold"})
	if fr.createCalls != 0 || st.state != types.RunFailed {
		t.Fatalf("CreateSandbox calls = %d, state = %s, want 0 and FAILED", fr.createCalls, st.state)
	}
	if !strings.Contains(st.failureHint, "(tool approvals on hold)") {
		t.Errorf("failure hint = %q, want it to name the hold as the file's basis", st.failureHint)
	}
}

// TestAgentPolicyDispatchLockedL2 is agent_guardrail_locks through the real dispatch: an L2 run under a
// profile whose rubric carries the term gets the locked document and a row saying which variant; the same
// run without the term, or a hold-lane one, is unchanged except that the hold lane keeps the locked file
// rather than swapping to L1's.
func TestAgentPolicyDispatchLockedL2(t *testing.T) {
	lockedGolden, err := os.ReadFile("../agentpolicy/testdata/L2-locked-managed-settings.json")
	if err != nil {
		t.Fatal(err)
	}
	plainGolden, err := os.ReadFile("../agentpolicy/testdata/L2-managed-settings.json")
	if err != nil {
		t.Fatal(err)
	}
	profile := func(locks bool) governanceCeiling {
		return governanceCeiling{
			Unit:   &ResolvedUnit{Name: "locked"},
			Limits: types.GovernanceLimits{AutonomyRubric: &types.AutonomyRubric{EgressOpen: types.AutonomyL2, AgentGuardrailLocks: locks}},
		}
	}
	for name, c := range map[string]struct {
		ceiling governanceCeiling
		p       dispatchParams
		want    []byte
		variant string
	}{
		"locked":           {profile(true), dispatchParams{}, lockedGolden, "l2_locked"},
		"locked on hold":   {profile(true), dispatchParams{ToolApprovals: "hold"}, lockedGolden, "l2_locked"},
		"term off":         {profile(false), dispatchParams{}, plainGolden, ""},
		"no profile":       {governanceCeiling{}, dispatchParams{}, plainGolden, ""},
		"term, no profile": {governanceCeiling{Limits: profile(true).Limits}, dispatchParams{}, plainGolden, ""},
	} {
		t.Run(name, func(t *testing.T) {
			spec, data, _ := agentPolicyDispatchCeiling(t, &fakeRunner{}, "claude-code", types.AutonomyL2, "", c.p, c.ceiling)
			if len(spec.ManagedFiles) != 1 || !bytes.Equal(spec.ManagedFiles[0].Content, c.want) {
				t.Fatalf("spec.ManagedFiles = %+v, want the one document %s", spec.ManagedFiles, c.want)
			}
			if data == nil || data.Variant != c.variant {
				t.Errorf("row = %+v, want variant %q", data, c.variant)
			}
		})
	}
}

// A command-mode run (task mode exec) is created with the same proxy environment as an agent run: the
// sandbox spec carries it, and the exec the runner starts inherits it.
func TestDispatchExecTaskModeCarriesTheProxyEnvironment(t *testing.T) {
	spec, _, _ := agentPolicyDispatchParams(t, &fakeRunner{}, "claude-code", "", "ls", dispatchParams{TaskMode: "exec"})
	if spec.Env["WARDYN_TASK_MODE"] != "exec" {
		t.Fatalf("Env[WARDYN_TASK_MODE] = %q, want exec (the run is not in command mode)", spec.Env["WARDYN_TASK_MODE"])
	}
	for _, k := range []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy"} {
		if spec.Env[k] == "" || spec.Env[k] != spec.Env["WARDYN_PROXY_URL"] {
			t.Errorf("Env[%s] = %q, want the proxy URL %q", k, spec.Env[k], spec.Env["WARDYN_PROXY_URL"])
		}
	}
	for _, k := range []string{"NO_PROXY", "no_proxy"} {
		if !strings.Contains(spec.Env[k], "localhost") {
			t.Errorf("Env[%s] = %q, want a bypass list", k, spec.Env[k])
		}
	}
}
