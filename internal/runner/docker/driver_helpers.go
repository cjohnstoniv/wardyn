// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build docker

package docker

import (
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/moby/moby/api/types/container"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// statusFromInspect maps Docker container state to a Wardyn RunState.
func statusFromInspect(insp container.InspectResponse) runner.Status {
	st := runner.Status{State: types.RunRunning}
	if insp.State == nil {
		st.State = types.RunStopped
		return st
	}
	s := insp.State
	switch {
	case s.Running:
		st.State = types.RunRunning
	case isWinVM(insp.Config) && s.Status != "created":
		st.State, st.Message = types.RunStopped, "the Windows VM has exited"
	case s.OOMKilled:
		st.State = types.RunFailed
		st.Message = "OOM killed"
	case s.Status == "created":
		st.State = types.RunStarting
	case s.Status == "exited", s.Status == "dead":
		ec := s.ExitCode
		st.ExitCode = &ec
		if ec == 0 {
			st.State = types.RunStopped
		} else {
			st.State = types.RunFailed
			st.Message = fmt.Sprintf("exit code %d", ec)
		}
	default:
		st.State = types.RunStopped
	}
	if s.Error != "" {
		st.Message = strings.TrimSpace(st.Message + " " + s.Error)
	}
	return st
}

// envSlice converts a non-secret env map to Docker's KEY=VALUE slice form.
// Secrets never pass here (invariant 1) — the spec contract forbids it.
func envSlice(env map[string]string) []string {
	if len(env) == 0 {
		return nil
	}
	out := make([]string, 0, len(env))
	for k, v := range env {
		out = append(out, k+"="+v)
	}
	return out
}

// proxyEnv renders the wardyn-proxy sidecar's config (runner.BuildProxyConfig,
// shared with the k8s substrate) and builds its environment. The config
// itself is NOT in the environment — it carries the run token, the per-run
// MITM CA key, and the upstream-proxy credential, and startProxy delivers it
// on stdin instead. The environment holds only non-secret values: the stdin
// marker, the run id, the control-plane URL, and forwarded operator knobs.
func proxyEnv(runID uuid.UUID, pc runner.ProxyConfig, port int) ([]string, []byte, error) {
	cfgJSON, err := runner.BuildProxyConfig(runID, pc, port)
	if err != nil {
		return nil, nil, fmt.Errorf("docker: render proxy config: %w", err)
	}
	return proxyEnvFromJSON(runID, pc.ControlPlaneURL), cfgJSON, nil
}

// controlPlaneURLEnv names the run's control-plane URL in its proxy's environment; RelayedURLs reads it back.
const controlPlaneURLEnv = "WARDYN_CONTROL_PLANE_URL"

// proxyEnvFromJSON is proxyEnv's environment for a config already rendered
// (ReplaceProxy).
func proxyEnvFromJSON(runID uuid.UUID, controlPlaneURL string) []string {
	env := []string{
		proxyConfigStdinEnv + "=1",
		"WARDYN_RUN_ID=" + runID.String(),
		controlPlaneURLEnv + "=" + controlPlaneURL,
	}
	// Operator knobs the sidecar reads from its own environment, forwarded
	// from wardynd's when set. Shared list (runner.ProxySidecarEnvKnobs) with
	// the k8s driver, since a knob one substrate forwards and the other
	// doesn't is a control that silently doesn't exist there.
	for _, kv := range runner.ProxySidecarEnvKnobs() {
		env = append(env, kv[0]+"="+kv[1])
	}
	return env
}

// parseRunID parses a run-id label back to a UUID.
func parseRunID(s string) (uuid.UUID, error) { return uuid.Parse(s) }

// isNotRunning detects the daemon's "container not running" error so Kill can
// proceed to force-remove an already-stopped container.
func isNotRunning(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(strings.ToLower(err.Error()), "is not running")
}

// isAlreadyPaused / isNotPaused detect the daemon's redundant-pause-state
// errors so FreezeSandbox/ThawSandbox stay idempotent on a retried call
// (duplicate pause, or a thaw after a lost response) instead of surfacing
// the daemon's conflict as an error.
func isAlreadyPaused(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(strings.ToLower(err.Error()), "already paused")
}

func isNotPaused(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "is not paused") || strings.Contains(msg, "already unpaused")
}
