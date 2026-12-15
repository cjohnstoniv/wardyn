// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/cjohnstoniv/wardyn/pkg/client"
)

// TestStepContainersNetworkRefusesUIAppOnProxiedPort: the console reaches only apps in the agent's sandbox, so a
// ui_apps port a proxied extra serves is refused; a port a shared extra serves, or no proxied extra, passes.
func TestStepContainersNetworkRefusesUIAppOnProxiedPort(t *testing.T) {
	proxied := []client.RunContainer{extra("kernel", kernelImage, 8888), extra("mcp", mcpImage, 5050)}
	proxied[0].Network = types.ExtraNetworkProxied
	for _, tc := range []struct {
		name    string
		extras  []client.RunContainer
		apps    []types.UIApp
		refused bool
	}{
		{"no extras", nil, []types.UIApp{{Name: "app", Port: 8888}}, false},
		{"the proxied extra's port", proxied, []types.UIApp{{Name: "app", Port: 8888}}, true},
		{"the second app is the proxied extra's", proxied, []types.UIApp{{Name: "ok", Port: 3000}, {Name: "app", Port: 8888}}, true},
		{"the shared extra's port", proxied, []types.UIApp{{Name: "app", Port: 5050}}, false},
		{"a port no extra serves", proxied, []types.UIApp{{Name: "app", Port: 3000}}, false},
		{"no apps", proxied, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := capsServer(&fakeRunner{})
			req := createRunRequest{Containers: tc.extras}
			w := httptest.NewRecorder()
			f := &runFold{w: w, r: httptest.NewRequest(http.MethodPost, "/api/v1/runs", nil), req: &req}
			f.spec.UIApps = tc.apps
			ok := s.stepContainersNetwork(f, nil)
			if ok == tc.refused {
				t.Fatalf("ok = %v, want %v (%d %s)", ok, !tc.refused, w.Code, w.Body.String())
			}
			if !tc.refused {
				return
			}
			var b errorBody
			if err := json.Unmarshal(w.Body.Bytes(), &b); err != nil || w.Code != http.StatusUnprocessableEntity ||
				b.Reason != reasonRequestFieldUnavailable || b.Field != "ui_apps" || !strings.Contains(b.Error, "port 8888 is a proxied extra container's") {
				t.Errorf("%d %s (%v), want 422 %s field ui_apps naming port 8888", w.Code, w.Body.String(), err, reasonRequestFieldUnavailable)
			}
		})
	}
}

// TestSharedExtrasRecordingMsgPerSource: each source that makes recording a minimum has its own sentence; the
// organisation's two sources keep the sentence the refusal always had, and the others point at the proxied mode.
func TestSharedExtrasRecordingMsgPerSource(t *testing.T) {
	const orgSentence = "Extra containers are not available where your organisation requires recording: what the agent and an extra container exchange inside the sandbox is not recorded."
	for src, want := range map[types.RecordingFloorSource]string{
		types.RecordingFloorRequired:  orgSentence,
		types.RecordingFloorOrgLocked: orgSentence,
	} {
		if got := sharedExtrasRecordingMsg(src); got != want {
			t.Errorf("%s: %q, want %q", src, got, want)
		}
	}
	profile, walls := sharedExtrasRecordingMsg(types.RecordingFloorCeiling), sharedExtrasRecordingMsg(types.RecordingFloorWalls)
	if !strings.Contains(profile, "where your governance profile sets a recording level") || !strings.Contains(walls, "where your walls set a recording level") {
		t.Errorf("profile %q, walls %q", profile, walls)
	}
	for _, msg := range []string{profile, walls} {
		if !strings.HasSuffix(msg, "Set `network` to `proxied`.") {
			t.Errorf("%q does not point at the proxied mode", msg)
		}
	}
	for why, want := range map[string]string{
		chosenLevelPolicy:           "where this run's policy sets a session recording level above off: what the agent and such a container exchange is not recorded. Set `network` to `proxied`, or set recording to off in the policy.",
		chosenLevelOrgDefaultMember: "where your organisation's default session recording level is above off and a member's own policy cannot go under it: what the agent and such a container exchange is not recorded. Set `network` to `proxied`, or use a governance profile that chooses a level.",
		chosenLevelOrgDefault:       "where your organisation's default session recording level is above off: what the agent and such a container exchange is not recorded. Set `network` to `proxied`, or set recording to off in the policy.",
	} {
		if got := sharedExtrasLevelMsg(why); got != "Extra containers that share the agent's sandbox are not available "+want {
			t.Errorf("%s: %q", why, got)
		}
	}
}

// requirementStore answers the recording requirement the dispatch re-check reads.
type requirementStore struct {
	*dispatchTestStore
	store.RunnerPoolStore
	org types.RunnerPoolDefaults
	err error
}

func (r requirementStore) GetRunnerPoolOrgDefaults(context.Context) (types.RunnerPoolDefaults, error) {
	return r.org, r.err
}

// TestSharedExtrasRecordingRefusedAtDispatch: a run with a shared extra that a layer made a minimum since create
// fails with the sentence and a run.create failure row; proxied extras pass; a requirement that cannot be read
// counts as one.
func TestSharedExtrasRecordingRefusedAtDispatch(t *testing.T) {
	shared := []runner.ExtraContainer{{Name: "kernel", Image: kernelImage}}
	proxied := []runner.ExtraContainer{{Name: "kernel", Image: kernelImage, Network: types.ExtraNetworkProxied}}
	required := types.RunnerPoolDefaults{Recording: types.RecordingRequired}
	for _, tc := range []struct {
		name       string
		extras     []runner.ExtraContainer
		org        types.RunnerPoolDefaults
		readErr    error
		choice     types.RecordingChoice
		noRecorder bool
		refused    bool
		want       []string // in the failure row
	}{
		{"required", shared, required, nil, types.RecordingChoice{}, false, true, []string{`"reason":"recording_floor"`, `"recording_floor":"required"`}},
		{"a requirement that cannot be read", shared, types.RunnerPoolDefaults{}, errors.New("db down"), types.RecordingChoice{}, false, true,
			[]string{`"reason":"recording_floor"`, `"recording_floor":"required"`}},
		{"a governance profile level", shared, types.RunnerPoolDefaults{}, nil, types.RecordingChoice{Ceiling: types.RecordingTerminal}, false, true,
			[]string{`"recording_floor":"ceiling"`}},
		{"a policy level of terminal", shared, types.RunnerPoolDefaults{}, nil, types.RecordingChoice{Policy: types.RecordingTerminal}, false, true,
			[]string{`"reason":"recording_level"`, `"recording_level":"terminal"`}},
		{"a policy level of terminal, no recordings kept", shared, types.RunnerPoolDefaults{}, nil, types.RecordingChoice{Policy: types.RecordingTerminal}, true, false, nil},
		{"all proxied, required", proxied, required, nil, types.RecordingChoice{Policy: types.RecordingTerminal}, false, false, nil},
		{"no extras", nil, required, nil, types.RecordingChoice{}, false, false, nil},
		{"shared, nothing chosen", shared, types.RunnerPoolDefaults{}, nil, types.RecordingChoice{}, false, false, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, st, audit, run := dispatchTeardownFixture(t, &fakeRunner{}, types.RunStarting)
			srv.cfg.Store = requirementStore{dispatchTestStore: st, org: tc.org, err: tc.readErr}
			if !tc.noRecorder {
				srv.cfg.RecordingStore = fsRecordingStore(t)
			}
			spec := runner.SandboxSpec{Containers: tc.extras}
			got := srv.sharedExtrasRecordingRefused(context.Background(), &run, &spec, tc.choice)
			if got != tc.refused {
				t.Fatalf("refused = %v, want %v (state %s, hint %q)", got, tc.refused, st.State(), st.FailureHint())
			}
			ev := findAudit(audit.snapshot(), run.ID, "run.create", "failure")
			if !tc.refused {
				if st.State() == types.RunFailed || ev != nil {
					t.Errorf("state %s, row %v; want the run untouched", st.State(), ev)
				}
				return
			}
			if st.State() != types.RunFailed || !strings.Contains(st.FailureHint(), "Extra containers") {
				t.Errorf("state %s, hint %q; want FAILED with the shared-extras sentence", st.State(), st.FailureHint())
			}
			if ev == nil {
				t.Fatal("no run.create failure row")
			}
			for _, w := range tc.want {
				if !strings.Contains(string(ev.Data), w) {
					t.Errorf("run.create failure row %s lacks %s", ev.Data, w)
				}
			}
		})
	}
}

// TestApplyDispatchRecordingRefusesSharedExtras: applyDispatchRecording itself refuses a run with a shared extra under a
// required recording, so dropping the call from the dispatch path fails here.
func TestApplyDispatchRecordingRefusesSharedExtras(t *testing.T) {
	srv, st, audit, run := dispatchTeardownFixture(t, &fakeRunner{}, types.RunStarting)
	srv.cfg.Store = requirementStore{dispatchTestStore: st, org: types.RunnerPoolDefaults{Recording: types.RecordingRequired}}
	srv.cfg.RecordingStore = fsRecordingStore(t)
	spec := runner.SandboxSpec{Containers: []runner.ExtraContainer{{Name: "kernel", Image: kernelImage}}}
	if srv.applyDispatchRecording(context.Background(), &run, &spec, types.RunPolicySpec{}, dispatchCeiling{}, types.SiteConfig{}, nil) {
		t.Fatal("the dispatch went on with a shared extra under a required recording")
	}
	if st.State() != types.RunFailed || !strings.Contains(st.FailureHint(), "Extra containers") {
		t.Errorf("state %s, hint %q; want FAILED with the shared-extras sentence", st.State(), st.FailureHint())
	}
	ev := findAudit(audit.snapshot(), run.ID, "run.create", "failure")
	if ev == nil || !strings.Contains(string(ev.Data), `"recording_floor":"required"`) {
		t.Errorf("run.create failure row %v lacks the required floor", ev)
	}
}
