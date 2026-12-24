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
	"path/filepath"
	"runtime"
	"strings"

	"github.com/cjohnstoniv/wardyn/internal/macvm"
	"github.com/cjohnstoniv/wardyn/internal/macvm/admission"
	"github.com/cjohnstoniv/wardyn/internal/runner/docker"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
	"github.com/cjohnstoniv/wardyn/internal/version"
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

// enableMacOSVM turns macOS VM sandboxes on when the operator asked for them on an Apple silicon Mac,
// and returns the handle that builds the caps' macos_vm. Off by default. A Mac whose ledger is missing or
// damaged offers none and says why in its caps, in words; one with no helper beside wardyn-runnerd, or
// whose helper's probe does not pass, offers none and says why in its caps as a code, and in its log in words. Container runs are untouched
// either way. The runner does not know its per-run memory here (the organisation keeps the limits), so
// the offer sizes each guest at the base's minimum until it does.
func enableMacOSVM(ctx context.Context, sub *docker.Driver, runnerID, stateDir string, on bool, set macOSVMSettings) *macOSVMs {
	if !on {
		dropInspectionCA(set)
		endOnlyMacVMs(ctx, sub, runnerID)
		return nil
	}
	if runtime.GOOS != "darwin" || runtime.GOARCH != "arm64" {
		slog.WarnContext(ctx, "macOS VM sandboxes are off on this runner: they need an Apple silicon Mac")
		return nil
	}
	root, err := macvm.DefaultRoot()
	if err != nil {
		slog.WarnContext(ctx, "macOS VM sandboxes are off on this runner", "reason", err.Error())
		return nil
	}
	measured, err := measureHost(ctx)
	if err != nil {
		slog.WarnContext(ctx, "macOS VM sandboxes: Docker did not report its memory; the ledger subtracts none", "error", err.Error())
	}
	m := openMacOSVMs(macOSVMSetup{ledgerDir: admission.DefaultDir, root: root, runnerID: runnerID, version: version.String(), uid: os.Getuid(), limitsFile: macOSVMLimitsFile(stateDir), settings: set,
		dockerMemory: uint64(max(measured.MemoryMiB, 0)) << 20, host: admission.SystemHost(), owner: fileOwner, ownsInspectionCA: true})
	m.helper, err = macVMHelperPath()
	if err == nil {
		_, err = os.Stat(m.helper)
	}
	if m.ledger != nil && err != nil {
		slog.WarnContext(ctx, "macOS VM sandboxes are off on this runner: no helper beside wardyn-runnerd", "error", err.Error())
		m.ledger, m.why, m.reason = nil, macOSVMNoHelper, runnerwire.MacVMReasonNoHelper
	}
	m.gate(ctx)
	m.dockerUp = func(ctx context.Context) bool { _, err := sub.Classes(ctx); return err == nil }
	if m.ledger != nil {
		m.sweepStaging()
		cfg := &docker.MacVMConfig{Layout: m.layout, Helper: m.helper, Identity: macOSVMIdentity, SockRoot: m.sockRoot,
			ToolsDialFile: filepath.Join(root, runToolsDialFile), Ledger: m.ledger, Host: m.host, RunnerID: runnerID, HostOS: macHostOS(), Changed: m.changed, OnUnexpectedWindow: unexpectedWindow,
			KeptConfig: docker.KeptConfig{LimitBytes: m.kept.limit, Tools: newKeptToolsUpdater(m)}, InspectionCA: m.items.ca}
		if err := sub.EnableMacVM(cfg); err != nil {
			slog.WarnContext(ctx, "macOS VM sandboxes are off on this runner", "reason", err.Error())
			m.ledger, m.refusal, m.reason = nil, macOSVMLedgerDamaged, runnerwire.MacVMReasonLedgerDamaged
		} else {
			m.useDriver(sub)
			m.toolsUpdate = func(man macvm.Manifest, cltRetry bool) {
				m.goToolsUpdate(func() {
					if err := m.startToolsUpdateWith(context.WithoutCancel(ctx), man, false, cltRetry); err != nil {
						slog.WarnContext(ctx, "macOS VM base: the tools update did not start", "error", err.Error())
					}
				})
			}
			slog.InfoContext(ctx, "macOS VM sandboxes are on", "dir", root, "identity", string(cfg.Identity))
		}
	}
	if m.ledger == nil {
		endOnlyMacVMs(ctx, sub, runnerID)
	}
	m.reapOrphanHelpers(ctx)
	m.checkSession(ctx)
	m.recompute()
	return m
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
