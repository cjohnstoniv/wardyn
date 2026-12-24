// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package runnerwire

import (
	"errors"
	"fmt"

	"github.com/cjohnstoniv/wardyn/internal/runner"
)

// Code is the closed set of REPLY error codes. Each code that has a sentinel
// maps to it, so errors.Is works on the org side of the wire.
type Code string

const (
	CodeRunnerOffline        Code = "runner_offline"
	CodePendingOnRunner      Code = "pending_on_runner"
	CodeSandboxGone          Code = "sandbox_gone"
	CodeExecUnsupported      Code = "exec_unsupported"
	CodeEndUnsupported       Code = "end_unsupported"
	CodeReviveUnsupported    Code = "revive_unsupported"
	CodeNeverStarted         Code = "never_started"
	CodeImageArch            Code = "image_arch"
	CodeRelayIPFenced        Code = "relay_ip_fenced"
	CodeObserveUnsupported   Code = "observe_unsupported"
	CodeFolderPassBusy       Code = "folder_pass_busy"
	CodeProxyFenced          Code = "proxy_fenced"
	CodeProxyGenerationNewer Code = "proxy_generation_newer"
	CodeProxyReplaceFailed   Code = "proxy_replace_failed"
	CodeNarrowUnsupported    Code = "narrow_unsupported"
	CodeNarrowRefused        Code = "narrow_refused"
	CodeNarrowNotListening   Code = "narrow_not_listening"
	CodeNarrowNotSent        Code = "narrow_not_sent"
	CodeNarrowUncertain      Code = "narrow_uncertain"
	CodeAgentDirNotMounted   Code = "agent_dir_not_mounted"
	CodeAgentDirUnshared     Code = "agent_dir_unshared"
	CodeTeardownConfirming   Code = "teardown_confirming"
	CodeAgentNotStarted      Code = "agent_not_started"
	CodeRefused              Code = "refused"
	CodeInternal             Code = "internal"
)

// The held-start codes. Each is sent only when the runner's substrate itself certified the outcome, never for
// a refusal the runner or the call layer makes without inspecting the held pod (that is CodeRefused).
const (
	// CodeGateNotReleased: the substrate certified that a release did not apply (runner.ErrGateNotReleased).
	CodeGateNotReleased Code = "gate_not_released"
	// CodeGateGone: the substrate answered that no released pod is held under the reference (runner.ErrGateGone).
	CodeGateGone Code = "gate_gone"
)

var codeSentinels = []struct {
	code Code
	err  error
}{
	// First, so a chain that also holds another sentinel keeps this code: the organisation reads it as "the old proxy is,
	// or may be, gone" (runner.ErrProxyReplaceFailed), and a chain it was lost from must never read as an untouched proxy.
	// An organisation older than this code reads it as internal (Err), the answer it had before.
	{CodeProxyReplaceFailed, runner.ErrProxyReplaceFailed},
	{CodeRunnerOffline, runner.ErrRunnerOffline},
	{CodePendingOnRunner, runner.ErrPendingOnRunner},
	{CodeSandboxGone, runner.ErrSandboxGone},
	{CodeExecUnsupported, runner.ErrExecStreamUnsupported},
	{CodeEndUnsupported, runner.ErrEndUnsupported},
	{CodeReviveUnsupported, runner.ErrReviveUnsupported},
	{CodeNeverStarted, runner.ErrExecNeverStarted},
	{CodeImageArch, runner.ErrImageArch},
	{CodeRelayIPFenced, runner.ErrRelayIPFenced},
	{CodeObserveUnsupported, runner.ErrObserveUnsupported},
	{CodeFolderPassBusy, runner.ErrFolderPassBusy},
	{CodeProxyFenced, runner.ErrProxyFenced},
	{CodeProxyGenerationNewer, runner.ErrProxyGenerationNewer},
	{CodeNarrowUnsupported, runner.ErrNarrowUnsupported},
	{CodeNarrowRefused, runner.ErrNarrowRefused},
	{CodeNarrowNotListening, runner.ErrNarrowNotListening},
	{CodeNarrowNotSent, runner.ErrNarrowNotSent},
	{CodeNarrowUncertain, runner.ErrNarrowUncertain},
	{CodeAgentDirNotMounted, runner.ErrAgentDirNotMounted},
	{CodeAgentDirUnshared, runner.ErrAgentDirUnshared},
	{CodeGateNotReleased, runner.ErrGateNotReleased},
	{CodeGateGone, runner.ErrGateGone},
	// After every other failure, so a chain that also holds one of them keeps that code: only an unmixed refusal says
	// the agent did not run. An organisation older than this code reads it as internal (Err), an unclear start.
	{CodeAgentNotStarted, runner.ErrAgentNotStarted},
	// Last, so a chain that also holds an earlier sentinel keeps that code. An organisation older than this
	// code reads it as internal (Err), the answer it had before.
	{CodeTeardownConfirming, runner.ErrTeardownConfirming},
}

// Valid reports whether c is in the closed list.
func (c Code) Valid() bool {
	if c == CodeRefused || c == CodeInternal {
		return true
	}
	for _, cs := range codeSentinels {
		if cs.code == c {
			return true
		}
	}
	return false
}

// Error is a REPLY's typed error. For a code with a sentinel, errors.Is(err,
// sentinel) is true; refused and internal have none.
type Error struct {
	Code    Code   `json:"code"`
	Message string `json:"message"`
}

func (e *Error) Error() string {
	if e.Message == "" {
		return "runner: " + string(e.Code)
	}
	return fmt.Sprintf("runner: %s: %s", e.Code, e.Message)
}

// Is makes errors.Is(err, runner.ErrX) true for the code's sentinel.
func (e *Error) Is(target error) bool {
	for _, cs := range codeSentinels {
		if cs.code == e.Code {
			return target == cs.err
		}
	}
	return false
}

// ErrorFor is the runner side: it turns err into the wire error. A sentinel
// anywhere in the chain picks its code; a *Error keeps its own; anything else
// is internal. nil stays nil.
func ErrorFor(err error) *Error {
	if err == nil {
		return nil
	}
	var we *Error
	if errors.As(err, &we) && we.Code.Valid() {
		return &Error{Code: we.Code, Message: we.Message}
	}
	for _, cs := range codeSentinels {
		if errors.Is(err, cs.err) {
			return &Error{Code: cs.code, Message: err.Error()}
		}
	}
	return &Error{Code: CodeInternal, Message: err.Error()}
}

// Refuse is the runner-side refusal (owner, roots, capacity), carried with its reason.
func Refuse(format string, a ...any) *Error {
	return &Error{Code: CodeRefused, Message: fmt.Sprintf(format, a...)}
}

// Err is the org side: the error a received REPLY stands for. A code outside
// the closed list is not trusted as one: it becomes internal.
func (e *Error) Err() error {
	if e == nil {
		return nil
	}
	if !e.Code.Valid() {
		return &Error{Code: CodeInternal, Message: fmt.Sprintf("unknown error code %q: %s", e.Code, e.Message)}
	}
	return e
}

// EventRefusal is the organisation's verdict that an EVENT can never be accepted: the same bytes would get the same
// answer, and the refusal is already recorded durably. The org peer acknowledges the frame and keeps the session;
// any other error from a checked handler still ends the link, so a transient failure is replayed (DR-0436, #3648).
// A rate refusal (RefusalRateLimited) is the exception: the frame is dropped, not wrong, and the sender's next full
// report carries what it held.
type EventRefusal struct {
	Code string // one of the Refusal* codes
	Err  error  // the ingest's own sentinel, for logs
}

func (e *EventRefusal) Error() string {
	return fmt.Sprintf("runnerwire: event refused (%s): %v", e.Code, e.Err)
}
func (e *EventRefusal) Unwrap() error { return e.Err }

// Refusal codes: the closed set an audit row's `code` carries.
const (
	RefusalShape           = "shape"            // undecodable, unknown field, trailing data, size, RunID presence
	RefusalUnsupportedKind = "unsupported_kind" // a kind this organisation has no ingestion for
	RefusalStoreRefused    = "store_refused"    // ownership, generation, hash, run state, grant, or a changed repeat
	RefusalUnknownRun      = "unknown_run"      // the run (or its execution) no longer exists
	RefusalRateLimited     = "rate_limited"     // past the organisation's rate for this runner; the runner's next full report carries it again
)
