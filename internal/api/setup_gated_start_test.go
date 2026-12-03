// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"strings"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/runner"
)

func TestGatedStartCheck(t *testing.T) {
	if _, ok := gatedStartCheck(false, "this service account may not patch pods in \"a\""); ok {
		t.Error("a row with the readback hold off")
	}
	if _, ok := gatedStartCheck(true, ""); ok {
		t.Error("a row with nothing refused")
	}
	chk, ok := gatedStartCheck(true, "this service account may not patch pods in \"runs\"")
	if !ok || chk.ID != "k8s_gated_start" || chk.Status != "warn" || chk.Blocking {
		t.Fatalf("row = %+v, %v; want a warn row that is not Blocking", chk, ok)
	}
	if !strings.Contains(chk.Detail, `may not patch pods in "runs"`) {
		t.Errorf("Detail %q does not hold the refusal", chk.Detail)
	}
	if !strings.Contains(chk.Fix, "no restart is needed") || !strings.Contains(chk.Fix, "remote runner") {
		t.Errorf("Fix %q must say no restart is needed and name a remote runner", chk.Fix)
	}
}

type refusingCapsRunner struct {
	runner.Runner
	reason string
}

func (refusingCapsRunner) Name() string { return "k8s" }
func (r refusingCapsRunner) Capabilities(context.Context) (runner.Capabilities, error) {
	return runner.Capabilities{Driver: "k8s", GatedStartRefusal: r.reason}, nil
}

func TestSetupRunnerInfo_CopiesGatedStartRefusal(t *testing.T) {
	got, _ := setupRunnerInfo(context.Background(), refusingCapsRunner{reason: "k8s: no pods: patch"})
	if got.gatedStartRefusal != "k8s: no pods: patch" {
		t.Errorf("gatedStartRefusal = %q, want the capabilities' reason", got.gatedStartRefusal)
	}
}

// k8sCapsRunner reports the Kubernetes driver and, when held, a placement that can hold its agent pod.
type k8sCapsRunner struct {
	*fakeRunner
	driver string
}

func (r k8sCapsRunner) Capabilities(ctx context.Context) (runner.Capabilities, error) {
	c, err := r.fakeRunner.Capabilities(ctx)
	c.Driver, c.ExtraContainers = r.driver, true
	return c, err
}

// The no-restart sentence shows on Kubernetes only: Docker's answer cannot change with a grant.
func TestContainersPlacementRefusal_SaysNoRestart(t *testing.T) {
	for _, tc := range []struct {
		driver  string
		recheck bool
	}{{"k8s", true}, {"docker", false}} {
		t.Run(tc.driver, func(t *testing.T) {
			s := capsServer(k8sCapsRunner{&fakeRunner{}, tc.driver})
			s.cfg.StartAfterReadback = true
			ref := s.containersPlacementRefusal(capsCtx, createRunRequest{Containers: twoExtras()}, runPlacement{})
			if ref == nil {
				t.Fatal("not refused")
			}
			want := strings.ReplaceAll(extraContainersBeforeReadbackMsg, "%s", tc.driver)
			if tc.recheck {
				want += " " + extraContainersRecheckMsg
			}
			if ref.body.Error != want {
				t.Errorf("body %q, want %q", ref.body.Error, want)
			}
			if !tc.recheck && (strings.Contains(ref.body.Error, "restart") || strings.Contains(ref.body.Error, "k8s_gated_start")) {
				t.Errorf("the %s sentence names a restart or the Kubernetes row: %q", tc.driver, ref.body.Error)
			}
		})
	}
}

func TestStartAfterReadbackExtrasHint_SaysNoRestart(t *testing.T) {
	if got := startAfterReadbackExtrasHintFor("k8s"); !strings.Contains(got, "no restart is needed") || !strings.HasPrefix(got, startAfterReadbackExtrasHint) {
		t.Errorf("k8s hint %q, want the base hint and the Kubernetes clause", got)
	}
	if got := startAfterReadbackExtrasHintFor("docker"); got != startAfterReadbackExtrasHint || strings.Contains(got, "restart") {
		t.Errorf("docker hint %q, want the base hint alone", got)
	}
	if got := startAfterReadbackExtrasHintFor(""); got != startAfterReadbackExtrasHint {
		t.Errorf("unread hint %q, want the base hint alone", got)
	}
}
