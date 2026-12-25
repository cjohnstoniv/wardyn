// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package conformance

import "time"

// The limits of the agent-sandbox backend's keep and warm pool cases. The cases (the k8s-tagged files of this
// package's external test package) use these constants and TestAgentSandboxCaseBudgetsFitTheJobTimeout adds them
// up against ci.yml, so a raised limit or a new case reds the guard instead of drifting from the job's timeout.
const (
	ASKillBound        = time.Minute // startRun's cleanup: KillSandbox of the run
	ASWarmCleanupBound = time.Minute // warmPoolRunner's cleanup of the placeholders and the deny policy

	ASKeepServiceLimit   = 6 * time.Minute  // TestAgentSandboxKeepProxyThroughService, the case's context
	ASKeepSliceLimit     = 8 * time.Minute  // TestAgentSandboxKeepEndpointSliceElsewhereIsDropped
	ASKeepSliceDecoyWait = 2 * time.Minute  // its keepWaitFor for the decoy pod running
	ASKeepSliceGoneWait  = 10 * time.Second // for the agent's connect failing once the endpoint is elsewhere
	ASKeepSliceBackWait  = 30 * time.Second // for it succeeding once the endpoint is restored
	ASKeepReplaceLimit   = 8 * time.Minute  // TestAgentSandboxKeepLiveReplaceProxy
	ASKeepReplaceWait    = 30 * time.Second
	ASKeepHopfakeStart   = 3 * time.Minute  // keepProxyConfig's startHopFakeK8s: the hopfake build and its own 2-minute bound
	ASKeepSequenceLimit  = 15 * time.Minute // TestAgentSandboxKeepAPISequence, both of its runs
	ASKeepSequenceSettle = 5 * time.Second  // its sleep inside the remake window
	ASKeepSequenceStop   = 2 * time.Minute  // its keepWaitFor for no pod of the run remaining
	ASKeepSequenceHeld   = time.Minute      // for the held pod appearing behind the gate
	ASKeepAdmissionLimit = 2 * time.Minute  // TestAgentSandboxKeepAdmissionBoundsServices

	ASRuntimeLimit = 4 * time.Minute // TestAgentSandboxRuntimeIsReal, the case's context

	ASWarmReadyWait    = 180 * time.Second // the warm pool cases wait this long for a Ready placeholder
	ASWarmRefillWait   = 120 * time.Second // TestWarmPoolPlaceholderClaimedAndRefilled, for the refill
	ASWarmTimingWindow = 5 * time.Minute   // TestWarmPoolStartTiming starts no run after it
	ASWarmTimingLimit  = 8 * time.Minute   // its context: the window and the driver's 3 minutes for a last start
	// ASWarmTimingStep is that case's go test -timeout in ci.yml, a step of its own: its limit, a last run's kill and its
	// retry, and the pool's cleanup, with the 1.25 margin, up to a whole minute.
	ASWarmTimingStep = ((ASWarmTimingLimit+2*ASKillBound+ASWarmCleanupBound)*5/4 + time.Minute - 1) / time.Minute * time.Minute

	// The move step: the three move cases of internal/runner/k8s/move_state_kind_test.go, each with its own go test
	// -timeout in ci.yml. A wait of moveKindTimeout (3 minutes; it is also the driver's start deadline for the source
	// run each case makes first) is counted at ASMoveWait. The cases wait: ExportImport for the source's start, an
	// export, the import, the held pod (a 2-minute waitFor) and a second export; WritesOnlyBeneathRoots for the
	// source's start, an export, the import and a second export; ProxyPolicyDenyAllUntilRevive for the source's
	// start, an export, the import and the revive.
	ASMoveWait    = 3 * time.Minute
	ASMoveHeldPod = 2 * time.Minute
	// ASMoveStep is the three cases' worst cases, 12 waits and the held pod's, with the 1.25 margin, up to a whole
	// minute: the step's go test -timeout.
	ASMoveStep = ((12*ASMoveWait+ASMoveHeldPod)*5/4 + time.Minute - 1) / time.Minute * time.Minute

	// ASMeasuredSuite is the go test step of the seven cases that ran hosted before the keep and warm pool cases:
	// 715 s and 658 s on two runs, the slower kept.
	ASMeasuredSuite = 715 * time.Second

	// ASJobSetup is everything in the agent-sandbox job but its go test step: 379 s and 328 s on the same two runs,
	// the slower kept.
	ASJobSetup = 379 * time.Second
)
