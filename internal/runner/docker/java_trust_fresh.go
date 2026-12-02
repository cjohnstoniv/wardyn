// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build docker

package docker

import (
	"context"
	"log/slog"
	"maps"
	"path"
	"strings"

	"github.com/cjohnstoniv/wardyn/internal/javatrust"
	"github.com/cjohnstoniv/wardyn/internal/runner"
)

// javaTrustFreshTmp keeps the Java trust state start-scoped. The agent's /tmp is a tmpfs, which Docker removes when
// the container stops, so every start, a revive included, finds /tmp/wardyn-java empty before any process of the start
// exists. Docker therefore needs no cleanup of that path across starts (only a VM guest, whose disk survives a boot,
// does), and a mount, a drive or an image VOLUME at or under it would sit over the tmpfs and outlive a stop, holding
// whatever an earlier start or another run left there.
//
// The no-state marker (JavaNoStateEnv) makes every Wardyn shell leave that path alone from its first mkdir and first
// read: no lock, read, write or removal. It is set, with no image read, whenever the run has no CA to build for (none
// in its env and no runner bundle) or has Java trust explicitly off, because then there is nothing to build and no
// state of this start to protect. The shells honour it even when the image's own ENV supplies a trust variable.
//
// With a CA, a mount or drive there, an image VOLUME there, or an image that cannot be read to tell, returns a copy of
// spec.Env with the Java trust switch off as well, so the sandbox gets no store. A VOLUME at /tmp itself does not
// count: the tmpfs covers it. Otherwise it returns spec.Env as it is and the sandbox builds a store.
func (d *Driver) javaTrustFreshTmp(ctx context.Context, spec runner.SandboxSpec) map[string]string {
	noState := func() map[string]string {
		env := maps.Clone(spec.Env)
		if env == nil {
			env = map[string]string{}
		}
		env[runner.JavaNoStateEnv] = "1"
		return env
	}
	if spec.Env[runner.JavaTrustOffEnv] == "off" {
		return noState()
	}
	if spec.Env["WARDYN_MITM_CA_PEM"] == "" && d.cfg.TrustedCAPEM == "" {
		return noState()
	}
	under := func(target string) bool {
		t := path.Clean(target)
		return t == javatrust.LinuxDir || strings.HasPrefix(t, javatrust.LinuxDir+"/")
	}
	hit := false
	for _, m := range spec.Mounts {
		hit = hit || under(m.Target)
	}
	for _, dr := range spec.Drives {
		hit = hit || under(dr.Target)
	}
	if !hit {
		insp, err := d.cli.ImageInspect(ctx, spec.Image)
		if err != nil {
			hit = true
		} else if insp.Config != nil {
			for v := range insp.Config.Volumes {
				hit = hit || under(v)
			}
		}
	}
	if !hit {
		return spec.Env
	}
	slog.Warn("docker: /tmp/wardyn-java is under a mount that outlives a container start; this sandbox gets no Java trust store")
	env := noState()
	env[runner.JavaTrustOffEnv] = "off"
	delete(env, runner.JavaTrustEnv)
	delete(env, runner.JavaTrustSumsEnv)
	return env
}
