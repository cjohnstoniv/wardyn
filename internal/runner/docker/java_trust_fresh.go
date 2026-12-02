// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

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
// exists. A mount, a drive or an image VOLUME at or under that path would sit over the tmpfs and outlive a stop, and a
// reader could then take an earlier start's state for this one's. When any of them is there, or the image cannot be
// read to tell, it returns a copy of spec.Env with the Java trust switch off and the no-state marker set, so the sandbox gets no store
// and no Wardyn shell reads, writes or cleans that path (a mounted directory may hold another run's state). A VOLUME at
// /tmp itself does not count: the tmpfs covers it. An env already off, and a run with no CA at all (none in its env and no runner bundle) and no mount or drive there, make no image read. A mount or drive there is left alone even with no CA, since the cleanup the shells do would otherwise remove a state another run published in it.
func (d *Driver) javaTrustFreshTmp(ctx context.Context, spec runner.SandboxSpec) map[string]string {
	if spec.Env[runner.JavaTrustOffEnv] == "off" {
		return spec.Env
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
	noCA := spec.Env["WARDYN_MITM_CA_PEM"] == "" && d.cfg.TrustedCAPEM == ""
	if !hit && noCA {
		return spec.Env // no store to give or hold back, and no mount or drive of a start-surviving directory to leave alone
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
	env := maps.Clone(spec.Env)
	if env == nil {
		env = map[string]string{}
	}
	env[runner.JavaTrustOffEnv] = "off"
	env[runner.JavaNoStateEnv] = "1"
	delete(env, runner.JavaTrustEnv)
	delete(env, runner.JavaTrustSumsEnv)
	return env
}
