// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package runnerwire

import (
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/runner"
)

// The code list is closed and pinned: adding one is a design change.
func TestErrorCodeToSentinelMap(t *testing.T) {
	want := map[Code]error{
		"runner_offline":         runner.ErrRunnerOffline,
		"pending_on_runner":      runner.ErrPendingOnRunner,
		"sandbox_gone":           runner.ErrSandboxGone,
		"exec_unsupported":       runner.ErrExecStreamUnsupported,
		"end_unsupported":        runner.ErrEndUnsupported,
		"revive_unsupported":     runner.ErrReviveUnsupported,
		"never_started":          runner.ErrExecNeverStarted,
		"image_arch":             runner.ErrImageArch,
		"relay_ip_fenced":        runner.ErrRelayIPFenced,
		"folder_pass_busy":       runner.ErrFolderPassBusy,
		"proxy_fenced":           runner.ErrProxyFenced,
		"proxy_generation_newer": runner.ErrProxyGenerationNewer,
		"proxy_replace_failed":   runner.ErrProxyReplaceFailed,
		"observe_unsupported":    runner.ErrObserveUnsupported,
		"narrow_unsupported":     runner.ErrNarrowUnsupported,
		"narrow_refused":         runner.ErrNarrowRefused,
		"narrow_not_listening":   runner.ErrNarrowNotListening,
		"narrow_not_sent":        runner.ErrNarrowNotSent,
		"narrow_uncertain":       runner.ErrNarrowUncertain,
		"agent_dir_not_mounted":  runner.ErrAgentDirNotMounted,
		"agent_dir_unshared":     runner.ErrAgentDirUnshared,
		"gate_not_released":      runner.ErrGateNotReleased,
		"gate_gone":              runner.ErrGateGone,
		"teardown_confirming":    runner.ErrTeardownConfirming,
		"agent_not_started":      runner.ErrAgentNotStarted,
	}
	if len(codeSentinels) != len(want) {
		t.Fatalf("%d sentinel-mapped codes, design lists %d", len(codeSentinels), len(want))
	}
	for code, sentinel := range want {
		wire := ErrorFor(fmt.Errorf("wrapped: %w", sentinel))
		if wire.Code != code {
			t.Errorf("%v maps to code %q, want %q", sentinel, wire.Code, code)
		}
		// Through the wire and back: errors.Is works on the org side.
		b, err := json.Marshal(Reply{Error: wire})
		if err != nil {
			t.Fatal(err)
		}
		var rep Reply
		if err := json.Unmarshal(b, &rep); err != nil {
			t.Fatal(err)
		}
		if got := rep.Error.Err(); !errors.Is(got, sentinel) {
			t.Errorf("code %q came back as %v, errors.Is(%v) is false", code, got, sentinel)
		}
		for other, os := range want {
			if other != code && errors.Is(rep.Error.Err(), os) {
				t.Errorf("code %q also matches %v", code, os)
			}
		}
	}
}

func TestRefusedAndInternalHaveNoSentinel(t *testing.T) {
	for _, e := range []*Error{Refuse("owner mismatch"), ErrorFor(errors.New("boom"))} {
		for _, cs := range codeSentinels {
			if errors.Is(e.Err(), cs.err) {
				t.Errorf("%q matches %v", e.Code, cs.err)
			}
		}
	}
	if c := ErrorFor(errors.New("boom")).Code; c != CodeInternal {
		t.Errorf("an unclassified failure is %q, want internal", c)
	}
	if got := ErrorFor(Refuse("roots")); got.Code != CodeRefused || got.Message != "roots" {
		t.Errorf("a refusal lost its code or reason: %+v", got)
	}
	if ErrorFor(nil) != nil || (*Error)(nil).Err() != nil {
		t.Error("nil must stay nil")
	}
}

func TestUnknownCodeIsNotTrusted(t *testing.T) {
	e := &Error{Code: "made_up", Message: "x"}
	if e.Code.Valid() {
		t.Fatal("an unknown code is valid")
	}
	var we *Error
	if !errors.As(e.Err(), &we) || we.Code != CodeInternal {
		t.Fatalf("unknown code = %v, want internal", e.Err())
	}
}

// teardown_confirming is the last code, so a chain that also holds another sentinel keeps that one's code.
func TestTeardownConfirmingIsTheLastCode(t *testing.T) {
	if last := codeSentinels[len(codeSentinels)-1]; last.code != CodeTeardownConfirming {
		t.Fatalf("last code = %q, want %q", last.code, CodeTeardownConfirming)
	}
	if c := ErrorFor(errors.Join(runner.ErrTeardownConfirming, runner.ErrSandboxGone)).Code; c != CodeSandboxGone {
		t.Fatalf("a chain with both = %q, want %q", c, CodeSandboxGone)
	}
}

// A replace that removed the old proxy keeps its code over any other sentinel in the chain, and crosses the wire as
// a chain the organisation's live-run decision (errors.Is ErrProxyReplaceFailed) still recognises.
func TestProxyReplaceFailedIsTheFirstCode(t *testing.T) {
	if first := codeSentinels[0]; first.code != CodeProxyReplaceFailed {
		t.Fatalf("first code = %q, want %q", first.code, CodeProxyReplaceFailed)
	}
	sent := errors.Join(fmt.Errorf("%w: %w", runner.ErrProxyReplaceFailed, errors.New("docker: start proxy: boom")), runner.ErrSandboxGone)
	wire := ErrorFor(sent)
	if wire.Code != CodeProxyReplaceFailed {
		t.Fatalf("a chain with both = %q, want %q", wire.Code, CodeProxyReplaceFailed)
	}
	b, err := json.Marshal(Reply{Error: wire})
	if err != nil {
		t.Fatal(err)
	}
	var rep Reply
	if err := json.Unmarshal(b, &rep); err != nil {
		t.Fatal(err)
	}
	if got := rep.Error.Err(); !errors.Is(got, runner.ErrProxyReplaceFailed) || errors.Is(got, runner.ErrReviveUnsupported) {
		t.Fatalf("round trip = %v, want ErrProxyReplaceFailed and nothing it was not", got)
	}
}
