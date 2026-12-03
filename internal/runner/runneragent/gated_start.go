// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package runneragent

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
)

// refuseGatedCreate keeps the held start and the plain create apart: create_gated is the only method that
// carries GateAgent, it needs a spec that sets it, a container kind and a substrate that can hold the
// agent, and the other create methods refuse a spec that sets it. It runs before anything is recorded.
func (d *Dispatcher) refuseGatedCreate(ctx context.Context, method string, spec runner.SandboxSpec) error {
	if method != runnerwire.MethodCreateGated {
		if spec.GateAgent {
			return runnerwire.Refuse("%s cannot hold the agent; a held start needs create_gated", method)
		}
		return nil
	}
	switch {
	case !spec.GateAgent:
		return runnerwire.Refuse("create_gated needs a spec that holds the agent")
	case spec.MachineKind.Normalize() != "":
		return runnerwire.Refuse("create_gated starts containers only")
	}
	cs, err := d.cfg.Substrate.Classes(ctx)
	if err != nil {
		return err
	}
	if !cs.GatedStart {
		return runnerwire.Refuse("this runner cannot hold a sandbox's agent until its policy is confirmed")
	}
	return nil
}

// gate serves release_gate and await_gated_start. The ref must be this runner's and one it holds, Config's
// CheckRelease must admit it, and the substrate must be a runner.GateReleaser. Neither verb is a journaled
// mutation: the record of a release is the held pod's own annotation. A substrate's ErrGateNotReleased
// (release) and ErrGateGone (await) are answered under their own codes, which the organisation reads back
// as those errors and only then. Every other answer, a ref or journal refusal, a missing GateReleaser and
// any substrate error included, is a refusal or a plain error, which the organisation reads as an unknown
// outcome.
func (d *Dispatcher) gate(ctx context.Context, peer *runnerwire.Peer, id uint32, method string, args json.RawMessage) (any, error) {
	var rel runner.GateRelease
	if err := runnerwire.Unmarshal(args, &rel); err != nil {
		return nil, err
	}
	ref, err := d.local(rel.Ref)
	if err != nil {
		return nil, err
	}
	if err := d.owned(ctx, ref); err != nil {
		return nil, err
	}
	// A run the runner would give no execution (offline, revoked, contained, quarantined, failing, lease
	// past) starts no held agent either, and is not awaited as started. recheckRelease asks again after a
	// successful substrate call.
	if d.cfg.CheckRelease != nil {
		if err := d.cfg.CheckRelease(ctx, ref); err != nil {
			return nil, err
		}
	}
	releaser, ok := d.cfg.Substrate.(runner.GateReleaser)
	if !ok {
		return nil, runnerwire.Refuse("this runner cannot release a held sandbox")
	}
	rel.Ref = ref
	if method == runnerwire.MethodReleaseGate {
		if err := releaser.ReleaseGate(ctx, rel); errors.Is(err, runner.ErrGateNotReleased) {
			return nil, &runnerwire.Error{Code: runnerwire.CodeGateNotReleased, Message: err.Error()}
		} else if err != nil {
			return nil, uncertified(err)
		}
		return nil, d.recheckRelease(ctx, method, ref)
	}
	where, err := releaser.AwaitGatedStart(ctx, rel, func(detail string) {
		data, _ := runnerwire.Marshal(runnerwire.Waiting{Detail: detail})
		_ = peer.Event(ctx, runnerwire.Event{Kind: runnerwire.EventWaiting, Call: id, Data: data})
	})
	if errors.Is(err, runner.ErrGateGone) {
		return nil, &runnerwire.Error{Code: runnerwire.CodeGateGone, Message: err.Error()}
	}
	if err != nil {
		return nil, uncertified(err)
	}
	if err := d.recheckRelease(ctx, method, ref); err != nil {
		return nil, err
	}
	return runnerwire.AwaitGatedStartResult{Where: where}, nil
}

// recheckRelease asks CheckRelease again once the substrate has answered a gate verb with success: a run
// contained, quarantined, revoked, failing or lapsed while the call ran is answered with a refusal, never
// the success. The release may already have applied, so the refusal says so.
func (d *Dispatcher) recheckRelease(ctx context.Context, method, ref string) error {
	if d.cfg.CheckRelease == nil {
		return nil
	}
	err := d.cfg.CheckRelease(ctx, ref)
	if err == nil {
		return nil
	}
	why := err.Error()
	var we *runnerwire.Error
	if errors.As(err, &we) && we.Message != "" {
		why = we.Message
	}
	return runnerwire.Refuse("the run became refused while %s ran, and its held agent may already be released: %s", method, why)
}

// uncertified is err for the wire when it is not the verb's certified outcome. A gate sentinel it still
// carries (the other verb's, say) must not pick a gate code, so it leaves as an internal error.
func uncertified(err error) error {
	if errors.Is(err, runner.ErrGateNotReleased) || errors.Is(err, runner.ErrGateGone) {
		return &runnerwire.Error{Code: runnerwire.CodeInternal, Message: err.Error()}
	}
	return err
}
