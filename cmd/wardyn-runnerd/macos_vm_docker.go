// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build docker && unix

package main

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"strings"

	"github.com/cjohnstoniv/wardyn/internal/macvm"
	"github.com/cjohnstoniv/wardyn/internal/macvm/admission"
	"github.com/cjohnstoniv/wardyn/internal/runner/docker"
)

// The Docker driver is the macOS VM handle's kept machines driver, and the updater the driver calls before a
// kept machine resumes.
var (
	_ keptDriver              = (*docker.Driver)(nil)
	_ docker.KeptToolsUpdater = (*keptToolsUpdater)(nil)
)

// macHostOS is this Mac's build in the form a VM machine records, e.g. "macOS 27.0.1 (26A434)".
func macHostOS() string {
	v, err := exec.Command("/usr/bin/sw_vers", "-productVersion").Output()
	if err != nil {
		return ""
	}
	b, _ := exec.Command("/usr/bin/sw_vers", "-buildVersion").Output()
	out := "macOS " + strings.TrimSpace(string(v))
	if s := strings.TrimSpace(string(b)); s != "" {
		out += " (" + s + ")"
	}
	return out
}

// endOnlyMacVMs lets a runner that offers no macOS VM (turned off, or a start-up check failed) still report and
// end the ones an earlier wardyn-runnerd started, since a VM outlives its runner. With no run directory left
// there is none to end, and nothing is set.
func endOnlyMacVMs(ctx context.Context, sub *docker.Driver, runnerID string) {
	root, err := macvm.DefaultRoot()
	if err != nil {
		return
	}
	layout := macvm.Layout{Root: root}
	if des, err := os.ReadDir(layout.RunsDir()); errors.Is(err, os.ErrNotExist) || err == nil && len(des) == 0 {
		return
	}
	host := admission.SystemHost()
	l, err := admission.Open(admission.Config{Dir: admission.DefaultDir, UID: os.Getuid(), RunnerID: runnerID, Host: host, Volume: root})
	if err != nil {
		slog.WarnContext(ctx, "macOS VMs this runner started before can't be confirmed stopped: the ledger is missing or damaged; reinstall the Wardyn runner package", "error", err.Error())
	}
	if err := sub.EnableMacVM(&docker.MacVMConfig{Layout: layout, Ledger: l, Host: host, RunnerID: runnerID, EndOnly: true}); err != nil {
		slog.WarnContext(ctx, "macOS VMs this runner started before can't be ended by it", "error", err.Error())
	}
}
