// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package conformance

// agentsandbox_budget_test.go is an INTERNAL test like ephemeral_budget_test.go: it needs no cluster and no tag.

import (
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/runner"
)

// warmClaimGoneWait mirrors the 15 s wait for a claimed placeholder to be gone in internal/runner/k8s/warm_claim.go,
// a k8s-tagged file this test cannot import: the test reads that line and fails when the two differ.
const warmClaimGoneWait = 15 * time.Second

// agentSandboxMeasuredCases is how many cases in ci.yml's "cases ran and passed" list ran hosted before the keep and
// warm pool cases; their go test time is ASMeasuredSuite. Every other case in the list needs a budget below.
const agentSandboxMeasuredCases = 7

// agentSandboxWorstCase is each new case's worst case: its context limit, the longest of its waits (only one wait can
// run past the limit: the call after it fails the case), plus the cleanups its helpers run after it.
var agentSandboxWorstCase = map[string]time.Duration{
	"TestAgentSandboxKeepProxyThroughService":             ASKeepServiceLimit + ASKillBound,
	"TestAgentSandboxKeepEndpointSliceElsewhereIsDropped": ASKeepSliceLimit + max(ASKeepSliceDecoyWait, ASKeepSliceGoneWait, ASKeepSliceBackWait) + ASKillBound,
	"TestAgentSandboxKeepLiveReplaceProxy":                ASKeepReplaceLimit + ASKeepReplaceWait + ASKeepHopfakeStart + ASKillBound,
	"TestAgentSandboxKeepAPISequence":                     ASKeepSequenceLimit + max(ASKeepSequenceStop, ASKeepSequenceHeld) + ASKeepSequenceSettle + ASKeepHopfakeStart + 2*ASKillBound,
	"TestAgentSandboxKeepAdmissionBoundsServices":         ASKeepAdmissionLimit,
	"TestAgentSandboxRuntimeIsReal":                       ASRuntimeLimit + ASKillBound,
	"TestWarmPoolPlaceholderHoldsNothing":                 ASWarmReadyWait + ASWarmCleanupBound,
	"TestWarmPoolPlaceholderClaimedAndRefilled": ASWarmReadyWait + runner.DefaultSandboxStartTimeout + warmClaimGoneWait +
		ASWarmRefillWait + ASKillBound + ASWarmCleanupBound,
}

// workflowJob is the text of the workflow job name in wf, from its key line to the next job's key, "" when there is none.
func workflowJob(wf, name string) string {
	i := strings.Index(wf, "\n  "+name+":\n")
	if i < 0 {
		return ""
	}
	job := wf[i+1:]
	if j := regexp.MustCompile(`\n  [a-z][\w-]*:\n`).FindStringIndex(job); j != nil {
		job = job[:j[0]]
	}
	return job
}

// TestAgentSandboxCaseBudgetsFitTheJobTimeout reads ci.yml's agent-sandbox job: the cases its "ran and passed" step
// requires, the CONFORMANCE_K8S_TIMEOUT its suite step passes, and its timeout-minutes. The measured suite time plus
// the new cases' worst cases, with the 1.25 margin, must fit that go test timeout, and with the job's setup added, the
// job's timeout-minutes with the other test steps' bounds added: the own -timeout of the move step (which must equal
// ASMoveStep) and of the warm start timing step (ASWarmTimingStep), and the adoption step's timeout-minutes. A go test
// timeout expiry is a panic that discards every verdict already produced, so a raised limit or a new case reds here
// instead.
func TestAgentSandboxCaseBudgetsFitTheJobTimeout(t *testing.T) {
	b, err := os.ReadFile("../../.github/workflows/ci.yml")
	if err != nil {
		t.Fatalf("read ci.yml: %v", err)
	}
	src, err := os.ReadFile("../../internal/runner/k8s/warm_claim.go")
	if err != nil {
		t.Fatalf("read warm_claim.go: %v", err)
	}
	if want := fmt.Sprintf("d.waitPodGone(ctx, ns, pod, %d*time.Second)", warmClaimGoneWait/time.Second); !strings.Contains(string(src), want) {
		t.Errorf("internal/runner/k8s/warm_claim.go has no %q: warmClaimGoneWait must equal the driver's wait for a claimed placeholder to go", want)
	}
	job := workflowJob(string(b), "conformance-k8s-agent-sandbox")
	if job == "" {
		t.Fatal("ci.yml has no conformance-k8s-agent-sandbox job")
	}
	find := func(re string) []string {
		m := regexp.MustCompile(re).FindStringSubmatch(job)
		if m == nil {
			t.Fatalf("the agent-sandbox job has nothing matching %s", re)
		}
		return m
	}
	timeout, err := time.ParseDuration(find(`make test-conformance-k8s CONFORMANCE_K8S_TIMEOUT=(\S+)`)[1])
	if err != nil {
		t.Fatalf("parse CONFORMANCE_K8S_TIMEOUT: %v", err)
	}
	var minutes int
	if _, err := fmt.Sscan(find(`\n    timeout-minutes: (\d+)`)[1], &minutes); err != nil {
		t.Fatalf("parse timeout-minutes: %v", err)
	}
	total, measured, listed := ASMeasuredSuite, 0, map[string]bool{}
	for _, name := range regexp.MustCompile(`Test\w+`).FindAllString(find(`(?s)The agent-sandbox cases ran and passed.*?for t in (.*?); do`)[1], -1) {
		listed[name] = true
		if w, ok := agentSandboxWorstCase[name]; ok {
			total += w
		} else {
			measured++
		}
	}
	for name := range agentSandboxWorstCase {
		if !listed[name] {
			t.Errorf("%s has a budget here but is not in ci.yml's list of cases that must pass", name)
		}
	}
	if measured != agentSandboxMeasuredCases {
		t.Errorf("ci.yml lists %d cases without a budget here, want the %d that ran hosted: give each new case a worst case in agentSandboxWorstCase", measured, agentSandboxMeasuredCases)
	}
	moveStep, err := time.ParseDuration(find(`go test -tags k8s -json -timeout (\S+) -run '\^\(TestMoveState_K8sExportImport`)[1])
	if err != nil {
		t.Fatalf("parse the move step's -timeout: %v", err)
	}
	if moveStep != ASMoveStep {
		t.Errorf("the move step's -timeout is %s, want ASMoveStep %s", moveStep, ASMoveStep)
	}
	warmStep, err := time.ParseDuration(find(`go test -tags k8s -json -timeout (\S+) -run '\^TestWarmPoolStartTiming\$'`)[1])
	if err != nil {
		t.Fatalf("parse the warm start timing step's -timeout: %v", err)
	}
	if warmStep != ASWarmTimingStep {
		t.Errorf("the warm start timing step's -timeout is %s, want ASWarmTimingStep %s", warmStep, ASWarmTimingStep)
	}
	if total*5/4 > timeout {
		t.Errorf("the measured suite %s plus the new cases' worst cases come to %s, %s with the 1.25 margin, above the CONFORMANCE_K8S_TIMEOUT %s the agent-sandbox suite step passes", ASMeasuredSuite, total, total*5/4, timeout)
	}
	var adoption int
	if _, err := fmt.Sscan(find(`name: Adoption cases [^\n]*\n +timeout-minutes: (\d+)`)[1], &adoption); err != nil {
		t.Fatalf("parse the adoption step's timeout-minutes: %v", err)
	}
	steps := ASMoveStep + ASWarmTimingStep + time.Duration(adoption)*time.Minute
	if need := (ASJobSetup+total)*5/4 + steps; need > time.Duration(minutes)*time.Minute {
		t.Errorf("the job's setup %s plus the suite's %s come to %s with the 1.25 margin, plus the move, warm start timing and adoption steps' %s, above the agent-sandbox job's timeout-minutes %d", ASJobSetup, total, need-steps, steps, minutes)
	}
	if time.Duration(minutes)*time.Minute <= timeout {
		t.Errorf("the agent-sandbox job's timeout-minutes %d does not exceed CONFORMANCE_K8S_TIMEOUT %s", minutes, timeout)
	}
}
