// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build docker

package docker

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"path/filepath"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/client"

	"github.com/cjohnstoniv/wardyn/internal/runner"
)

// labelBindSources stamps the agent container with the real path each of its host folders resolved to at create, as
// a JSON object from mount target to path. The engine keeps a bind's source as written and resolves it again at
// every start, so a start compares the two (checkBindSources).
const labelBindSources = "wardyn.bind-sources"

// recordBindSources sets labelBindSources in labels from mounts, after any caller-supplied entry. A source this
// process cannot resolve is left out: the engine's files may be on another machine (runner.ValidateMountSource).
func recordBindSources(labels map[string]string, mounts []mount.Mount) {
	resolved := map[string]string{}
	for _, m := range mounts {
		if m.Type != mount.TypeBind {
			continue
		}
		if real, err := filepath.EvalSymlinks(m.Source); err == nil {
			resolved[m.Target] = real
		}
	}
	b, _ := json.Marshal(resolved) // a map of strings always marshals
	labels[labelBindSources] = string(b)
}

// checkBindSources refuses to start an agent container one of whose host folders no longer resolves to the path
// recorded at create. The refusal names the target only, since it reaches the run's owner; the paths go to the log.
// A container from before the record starts, with a warning when it has a host folder.
//
// ponytail: the engine resolves the source itself after this check, so a swap in between is not seen; binding by
// file descriptor would close that.
func checkBindSources(labels map[string]string, mounts []mount.Mount) error {
	raw, recorded := labels[labelBindSources]
	resolved := map[string]string{}
	if recorded {
		if err := json.Unmarshal([]byte(raw), &resolved); err != nil {
			return fmt.Errorf("docker: read the host folders recorded for the agent: %w", err)
		}
	}
	for _, m := range mounts {
		if m.Type != mount.TypeBind || m.Target == runner.TrustedCAMountPath {
			continue
		}
		if !recorded {
			slog.Warn("wardyn: this kept sandbox was created before its host folders' real paths were recorded, so they are not checked before it starts",
				slog.String("source", m.Source), slog.String("target", m.Target))
			continue
		}
		want, ok := resolved[m.Target]
		if !ok {
			continue
		}
		if real, err := filepath.EvalSymlinks(m.Source); err != nil || real != want {
			slog.Warn("wardyn: agent start refused: a host folder no longer resolves to the path it had at create",
				slog.String("source", m.Source), slog.String("target", m.Target), slog.String("at_create", want), slog.String("now", real), slog.Any("err", err))
			return fmt.Errorf("docker: the host folder mounted at %s is not where it was when this sandbox was created; put it back, or start a new run", m.Target)
		}
	}
	return nil
}

// checkKeptBindSources is checkBindSources for the kept agent container ref.
func (d *Driver) checkKeptBindSources(ctx context.Context, ref string) error {
	insp, err := d.cli.ContainerInspect(ctx, ref, client.ContainerInspectOptions{})
	if err != nil {
		insp, err = d.cli.ContainerInspect(ctx, ref, client.ContainerInspectOptions{})
	}
	if err != nil {
		return fmt.Errorf("docker: inspect the kept agent to check its host folders: %w", err)
	}
	return checkAgentBindSources(insp.Container)
}

// checkStoppedAgentBinds is checkKeptBindSources for an agent container that is not running, whose next start would
// be refused; a running one has its folders mounted already.
func (d *Driver) checkStoppedAgentBinds(ctx context.Context, ref string) error {
	insp, err := d.cli.ContainerInspect(ctx, ref, client.ContainerInspectOptions{})
	if err != nil {
		return fmt.Errorf("docker: inspect the agent before replacing its proxy: %w", err)
	}
	if st := insp.Container.State; st != nil && st.Running {
		return nil
	}
	if err := checkAgentBindSources(insp.Container); err != nil {
		return fmt.Errorf("%w: %w", runner.ErrAgentNotStarted, err)
	}
	return nil
}

func checkAgentBindSources(c container.InspectResponse) error {
	if c.Config == nil || c.HostConfig == nil {
		return nil
	}
	return checkBindSources(c.Config.Labels, c.HostConfig.Mounts)
}
