// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package groundtruth

import (
	"fmt"
	"testing"

	"github.com/google/uuid"
)

// enforceLine is one process_kprobe from a Wardyn enforcement policy, in Tetragon's JSON export shape.
func enforceLine(policy, action string) []byte {
	return fmt.Appendf(nil, `{"node_name":"node-a","process_kprobe":{"process":{"binary":"/bin/sh","pid":42,"exec_id":"e1",`+
		`"pod":{"namespace":"wardyn-runs","name":"wardyn-agent-%[1]s","container":{"id":"c1","name":"agent"}}},`+
		`"function_name":"security_bprm_check","args":[{"linux_binprm_arg":{"path":"/usr/lib/x86_64-linux-gnu/ld-linux-x86-64.so.2"}}],`+
		`"action":%[2]q,"policy_name":%[3]q,"message":"direct loader exec denied"}}`, knownRun, action, policy)
}

func enforceMapper() *Mapper {
	return NewMapper(&podFake{ns: "wardyn-runs", name: "wardyn-agent-" + knownRun.String(), container: "agent", run: knownRun})
}

// Recording: an applied Override from a Wardyn policy is kernel.enforce.blocked, on the run, with the denied path.
func TestEnforce_OverrideRecordsBlocked(t *testing.T) {
	ev, ok := enforceMapper().MapLine(enforceLine(EnforcePolicyPrefix+knownRun.String(), "KPROBE_ACTION_OVERRIDE"))
	if !ok {
		t.Fatal("an Override from a Wardyn policy did not map")
	}
	if ev.Action != ActionEnforceBlocked || ev.Outcome != "denied" {
		t.Fatalf("action, outcome = %q, %q; want %q, denied", ev.Action, ev.Outcome, ActionEnforceBlocked)
	}
	if ev.RunID == nil || *ev.RunID != knownRun {
		t.Fatalf("run = %v, want %v", ev.RunID, knownRun)
	}
	d := decodeData(t, ev)
	if d.Subtype != SubtypeEnforce || d.Path != "/usr/lib/x86_64-linux-gnu/ld-linux-x86-64.so.2" || d.Message != EnforceLoaderMessage ||
		d.Policy != EnforcePolicyPrefix+knownRun.String() || d.Stream != Stream {
		t.Errorf("data = %+v", d)
	}
}

// Recording: a kill-only action is kernel.enforce.killed_after, never blocked.
func TestEnforce_SigkillRecordsKilledAfterNeverBlocked(t *testing.T) {
	ev, ok := enforceMapper().MapLine(enforceLine(EnforcePolicyPrefix+knownRun.String(), "KPROBE_ACTION_SIGKILL"))
	if !ok {
		t.Fatal("a kill from a Wardyn policy did not map")
	}
	if ev.Action != ActionEnforceKilledAfter {
		t.Fatalf("action = %q, want %q", ev.Action, ActionEnforceKilledAfter)
	}
}

// Any other action from a Wardyn policy enforced nothing and is dropped; an Override from someone else's policy on
// the same hook, or from another run's policy on a run's pod, is not that run's enforcement and is not recorded.
func TestEnforce_OnlyWardynOverrideAndKillMap(t *testing.T) {
	m := enforceMapper()
	for _, tc := range []struct{ policy, action string }{
		{EnforcePolicyPrefix + knownRun.String(), "KPROBE_ACTION_POST"},
		{EnforcePolicyPrefix + knownRun.String(), ""},
		{"operator-policy", "KPROBE_ACTION_OVERRIDE"},
		{EnforcePolicyPrefix + uuid.New().String(), "KPROBE_ACTION_OVERRIDE"}, // another run's policy on this run's pod
	} {
		if ev, ok := m.MapLine(enforceLine(tc.policy, tc.action)); ok {
			t.Errorf("%s/%s mapped to %q, want dropped", tc.policy, tc.action, ev.Action)
		}
	}
}

// The catalog keeps Tetragon's limits: at most four Postfix values in one match, each under 127 characters.
func TestEnforce_LoaderSuffixesFitTetragonLimits(t *testing.T) {
	if n := len(EnforceLoaderSuffixes); n == 0 || n > 4 {
		t.Fatalf("%d loader suffixes, want 1 to 4", n)
	}
	for _, s := range append([]string{"/" + EnforceSentinelName}, EnforceLoaderSuffixes...) {
		if len(s) >= 127 || s[0] != '/' {
			t.Errorf("suffix %q: want a /-led name under 127 characters", s)
		}
		if !IsDynamicLinker(s[1:]) && s[1:] != EnforceSentinelName {
			t.Errorf("suffix %q is not a loader name the exec flag recognises", s)
		}
	}
}
