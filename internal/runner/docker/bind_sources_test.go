// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build docker

package docker

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// swapForLink replaces the empty directory dir with a symlink to a new directory, as a sandbox with a writable
// mount of dir's parent can.
func swapForLink(t *testing.T, dir string) (elsewhere string) {
	t.Helper()
	elsewhere = t.TempDir()
	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(elsewhere, dir); err != nil {
		t.Fatal(err)
	}
	return elsewhere
}

// nestedMounts is a writable folder and a folder inside it, each mounted.
func nestedMounts(t *testing.T) (inner string, mounts []runner.Mount) {
	t.Helper()
	outer := t.TempDir()
	inner = filepath.Join(outer, "inner")
	if err := os.Mkdir(inner, 0o755); err != nil {
		t.Fatal(err)
	}
	return inner, []runner.Mount{{Source: outer, Target: "/work/outer"}, {Source: inner, Target: "/work/inner"}}
}

// A kept sandbox starts again only while each of its host folders resolves to the path it had at create. One made
// before the paths were recorded starts as it did.
func TestStartSandbox_ChecksWhereItsHostFoldersResolve(t *testing.T) {
	for name, tc := range map[string]struct{ swap, unrecorded, refused bool }{
		"unchanged":                    {},
		"replaced by a link":           {swap: true, refused: true},
		"from before the record, link": {swap: true, unrecorded: true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeDocker()
			f.images["busybox:latest"] = true
			d := newTestDriver(f)
			ctx := context.Background()
			inner, mounts := nestedMounts(t)
			spec := testSpec()
			spec.Mounts = mounts
			sb, err := d.CreateSandbox(ctx, spec)
			if err != nil {
				t.Fatalf("CreateSandbox: %v", err)
			}
			if err := d.EndSandbox(ctx, sb.Ref); err != nil {
				t.Fatalf("EndSandbox: %v", err)
			}
			if err := d.ReplaceProxy(ctx, sb.Ref, renderedTestConfig(t, "fresh")); err != nil {
				t.Fatalf("ReplaceProxy: %v", err)
			}
			elsewhere := "\x00"
			if tc.swap {
				elsewhere = swapForLink(t, inner)
			}
			if tc.unrecorded {
				delete(f.containers[sb.Ref].cfg.Labels, labelBindSources)
			}
			err = d.StartSandbox(ctx, sb.Ref)
			running := f.containers[sb.Ref].state.Running
			if (err != nil) != tc.refused || running == tc.refused {
				t.Fatalf("StartSandbox = %v, agent running %v; want refused %v", err, running, tc.refused)
			}
			if err != nil && (!strings.Contains(err.Error(), "/work/inner") || strings.Contains(err.Error(), inner) || strings.Contains(err.Error(), elsewhere)) {
				t.Errorf("refusal = %q, want the mount target and no host path", err)
			}
		})
	}
}

// A stopped agent whose host folder resolves elsewhere is refused before its proxy is replaced, and a start refuses it
// as one that never ran. With the folder back both go through, and a running agent's proxy is never held to it. A start
// the engine itself failed says nothing of the sort.
func TestCanReplaceProxy_StoppedAgentHostFolderMovedAndPutBack(t *testing.T) {
	f := newFakeDocker()
	f.images["busybox:latest"] = true
	d := newTestDriver(f)
	ctx := context.Background()
	inner, mounts := nestedMounts(t)
	spec := testSpec()
	spec.Mounts = mounts
	sb, err := d.CreateSandbox(ctx, spec)
	if err != nil {
		t.Fatalf("CreateSandbox: %v", err)
	}
	putBack := func() {
		if err := errors.Join(os.Remove(inner), os.Mkdir(inner, 0o755)); err != nil {
			t.Fatal(err)
		}
	}
	swapForLink(t, inner)
	if err := d.CanReplaceProxy(ctx, sb.Ref); err != nil {
		t.Errorf("CanReplaceProxy of a running agent = %v, want nil", err)
	}
	putBack()
	if err := d.EndSandbox(ctx, sb.Ref); err != nil {
		t.Fatalf("EndSandbox: %v", err)
	}
	swapForLink(t, inner)
	if err := d.CanReplaceProxy(ctx, sb.Ref); !errors.Is(err, runner.ErrAgentNotStarted) {
		t.Errorf("CanReplaceProxy with the folder moved = %v, want runner.ErrAgentNotStarted", err)
	}
	if err := d.ReplaceProxy(ctx, sb.Ref, renderedTestConfig(t, "fresh")); err != nil {
		t.Fatalf("ReplaceProxy: %v", err)
	}
	if err := d.StartSandbox(ctx, sb.Ref); !errors.Is(err, runner.ErrAgentNotStarted) || f.containers[sb.Ref].state.Running {
		t.Errorf("StartSandbox with the folder moved = %v, want runner.ErrAgentNotStarted and the agent stopped", err)
	}
	putBack()
	if err := d.CanReplaceProxy(ctx, sb.Ref); err != nil {
		t.Errorf("CanReplaceProxy with the folder back = %v, want nil", err)
	}
	f.failStartContainer = f.containers[sb.Ref].name
	if err := d.StartSandbox(ctx, sb.Ref); err == nil || errors.Is(err, runner.ErrAgentNotStarted) {
		t.Errorf("StartSandbox the engine failed = %v, want an error that is not runner.ErrAgentNotStarted", err)
	}
	f.failStartContainer = ""
	if err := d.StartSandbox(ctx, sb.Ref); err != nil || !f.containers[sb.Ref].state.Running {
		t.Errorf("StartSandbox with the folder back = %v, want the agent running", err)
	}
}

// The fenced start of a stopped task agent holds its host folders to the same check.
func TestStartFenced_RefusesAMovedHostFolder(t *testing.T) {
	f := newFakeDocker()
	f.images["busybox:latest"] = true
	d := newTestDriver(f)
	inner, mounts := nestedMounts(t)
	spec := testSpec()
	spec.Mounts = mounts
	sb, err := d.CreateSandbox(context.Background(), spec)
	if err != nil {
		t.Fatalf("CreateSandbox: %v", err)
	}
	r := fencedRun{d: d, f: f, ref: sb.Ref, proxy: proxyContainerName(spec.RunID)}
	r.stopAgent(t)
	swapForLink(t, inner)
	if err := r.d.StartFenced(context.Background(), r.ref); err == nil || r.running(t) {
		t.Errorf("StartFenced = %v, running %v; want a refusal and the agent left stopped", err, r.running(t))
	}
}

// A runtime with no exec creates its agent at the first Exec, which checks the folders again.
func TestExec_ExecLessAgentRefusesAMovedHostFolder(t *testing.T) {
	f := newFakeDocker()
	f.images["busybox:latest"] = true
	f.info = infoWithRuntimes("krun")
	d := newTestDriver(f)
	inner, mounts := nestedMounts(t)
	spec := testSpec()
	spec.ConfinementClass = types.CC3
	spec.Mounts = mounts
	sb, err := d.CreateSandbox(context.Background(), spec)
	if err != nil {
		t.Fatalf("CreateSandbox: %v", err)
	}
	swapForLink(t, inner)
	if _, err := d.Exec(context.Background(), sb.Ref, []string{"true"}); err == nil || f.containers[sb.Ref] != nil {
		t.Errorf("Exec = %v, agent container %+v; want a refusal before the container exists", err, f.containers[sb.Ref])
	}
}
