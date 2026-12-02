// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build !windows

package javatrust

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// inlineRun sources the real agent-run-lib.sh in bash under set -euo pipefail, as an agent-run does, and runs
// install_mitm_ca once, the way a task that is its container's main process does (an exec-less runtime): no idle
// builder ran before it. It returns what the shell then holds in JAVA_TOOL_OPTIONS, its stderr and the state
// directory.
func inlineRun(t *testing.T, b *buildCase, extra map[string]string) (out, errOut, j string) {
	t.Helper()
	if os.Getuid() == 0 {
		t.Skip("install_mitm_ca would write the host's system store as root")
	}
	dir := filepath.Join(b.root, "ca")
	env := map[string]string{
		"WARDYN_MITM_CA_DIR": dir, "WARDYN_TRUSTED_CA_PATH": filepath.Join(b.root, "no-trusted-ca"),
		"WARDYN_MITM_CA_PEM": "-----BEGIN CERTIFICATE-----\nAAAA\n-----END CERTIFICATE-----",
	}
	for k, v := range b.env {
		env[k] = v
	}
	for k, v := range extra {
		if v == "" {
			delete(env, k)
		} else {
			env[k] = v
		}
	}
	script := "set -euo pipefail\nsource " + filepath.Join("..", "..", "deploy", "images", "common", "agent-run-lib.sh") + "\ninstall_mitm_ca\nprintf %s \"${JAVA_TOOL_OPTIONS:-}\""
	start := time.Now()
	out, errOut, code := run(t, "bash", script, env)
	if code != 0 {
		t.Errorf("agent-run ended with %d: %q", code, errOut)
	}
	if took := time.Since(start); took > 20*time.Second {
		t.Errorf("took %v, want no wait for an idle builder", took)
	}
	return out, errOut, dir + "-java"
}

// With WARDYN_JAVA_IDLE=inline the task's own install_mitm_ca prepares the state directory and builds, then exports,
// all before the task starts: a success exports the store, a decline says so once and exports nothing, a run with no
// CA says nothing and makes no directory, and a task without the marker neither builds nor waits.
func TestInstallMitmCA_InlineBuild(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		b := newBuild(t)
		out, errOut, j := inlineRun(t, b, map[string]string{"WARDYN_JAVA_IDLE": "inline"})
		want := "-Xmx1g " + Option(filepath.Join(j, StoreName))
		if out != want || strings.Contains(errOut, "wardyn:") {
			t.Errorf("out %q err %q, want %q and no notice", out, errOut, want)
		}
		if s, _ := os.ReadFile(filepath.Join(j, "state")); !strings.HasPrefix(string(s), "ok r1.c ") {
			t.Errorf("state %q", s)
		}
	})
	t.Run("declined-with-one-notice", func(t *testing.T) {
		b := newBuild(t)
		mustWrite(t, b.env["FAKE_DST_LIST"], listing(entry{"wardyn-ca-0", "", fpA}, entry{"wardyn-ca-1", "", fpB}, entry{"jdk-1", "", fpC}, entry{"jdk-2", "", fpD}, entry{"k", "PrivateKeyEntry", fpD}))
		out, errOut, j := inlineRun(t, b, map[string]string{"WARDYN_JAVA_IDLE": "inline"})
		if out != "-Xmx1g" || strings.Count(errOut, "could not build the Java trust store") != 1 || strings.Contains(errOut, "was not ready") || exists(filepath.Join(j, StoreName)) {
			t.Errorf("out %q err %q store %v, want one notice and nothing exported", out, errOut, exists(filepath.Join(j, StoreName)))
		}
		if s, _ := os.ReadFile(filepath.Join(j, "state")); !strings.HasPrefix(string(s), "failed r1.c ") {
			t.Errorf("state %q", s)
		}
	})
	t.Run("no-CA-is-silent", func(t *testing.T) {
		b := newBuild(t)
		out, errOut, j := inlineRun(t, b, map[string]string{"WARDYN_JAVA_IDLE": "inline", "WARDYN_MITM_CA_P12": "", "WARDYN_MITM_CA_SHA256": "", "WARDYN_MITM_CA_PEM": ""})
		if out != "-Xmx1g" || errOut != "" || exists(j) {
			t.Errorf("out %q err %q dir %v, want silence and no directory", out, errOut, exists(j))
		}
	})
	t.Run("no-marker-builds-nothing", func(t *testing.T) {
		b := newBuild(t)
		out, errOut, j := inlineRun(t, b, nil)
		if out != "-Xmx1g" || strings.Contains(errOut, "wardyn:") || exists(filepath.Join(j, "state")) {
			t.Errorf("out %q err %q state %v, want a task without the marker to neither build nor wait", out, errOut, exists(filepath.Join(j, "state")))
		}
	})
}
