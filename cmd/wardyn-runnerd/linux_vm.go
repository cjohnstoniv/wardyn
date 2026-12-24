// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build docker

package main

import (
	"cmp"
	"context"
	"log/slog"
	"path/filepath"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/runner/docker"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
)

// defaultVMCPUModel is the named CPU every VM gets unless the operator names another: the x86-64-v3
// class (Intel Haswell and later). QEMU starts it with enforce, so a host that lacks a feature
// refuses instead of giving the guest a different CPU.
const defaultVMCPUModel = "Haswell-v4"

// enableLinuxVM turns Linux VM sandboxes on when the operator asked for them and the host passes
// the probe, and returns what the runner's caps offer. Off by default; a failed probe logs its fix
// and offers none, and container runs are untouched either way.
func enableLinuxVM(ctx context.Context, sub *docker.Driver, stateDir string, getenv func(string) string) *runnerwire.VMCaps {
	// What earlier runner processes left is read first, before EnableVM below lets this process cut or commit a
	// snapshot, so the sweep acts on this list only. The sweep starts on every return: as endVMsOnFullSpool keeps
	// ending them, a VM made before (its guest frozen for a cut, maybe) outlives a failed probe or the switch
	// turned off, and its pending thaw is recovered either way. With VM sandboxes off, only the thaws. While the
	// pending thaws cannot be listed, the driver refuses cuts as busy until the sweep has listed them.
	if sub != nil {
		left := sub.CaptureSnapshotLeftovers(vmStateDir(stateDir))
		defer func() { go sub.SweepSnapshotTargets(context.WithoutCancel(ctx), left) }()
		// What a crash left of a probe or an image conversion goes before this process makes its own.
		sctx, cancel := context.WithTimeout(ctx, time.Minute)
		if err := sub.SweepVMStartLeftovers(sctx, vmStateDir(stateDir)); err != nil {
			slog.WarnContext(ctx, "could not remove all an earlier runner process left of its VM probes and image conversions", "error", err.Error())
		}
		cancel()
	}
	if getenv("WARDYN_RUNNER_LINUX_VM") != "1" {
		return nil
	}
	c := docker.VMConfig{
		StateDir:  vmStateDir(stateDir),
		QEMUImage: getenv("WARDYN_RUNNER_VM_QEMU_IMAGE"),
		CPUModel:  cmp.Or(getenv("WARDYN_RUNNER_VM_CPU_MODEL"), defaultVMCPUModel),
	}
	pctx, cancel := context.WithTimeout(ctx, 5*time.Minute) // a first pull of the QEMU image included
	defer cancel()
	c, err := sub.ProbeVM(pctx, c)
	if err == nil {
		err = sub.EnableVM(&c)
	}
	if err != nil {
		slog.WarnContext(ctx, "Linux VM sandboxes are off on this runner", "reason", err.Error())
		return nil
	}
	slog.InfoContext(ctx, "Linux VM sandboxes are on", "machine_type", c.MachineType, "cpu_model", c.CPUModel, "qemu", c.QEMUVersion, "folder_shares", c.Virtiofs)
	return vmCaps(c)
}

// vmCaps is what the runner's caps offer for the VMs the probe found it can start. Desktop: the driver
// opens every VM's display (docker.Driver.DialDesktop). SignIns: it hands every VM its sign-in store
// and pauses its agent (docker.Driver.PauseAgent). Drives: a drive bound to the runner is shared as a
// folder is, so it needs what a folder needs. GuestSensor: it checks the proxy image's label, hands each
// VM its guest-sensor token and reports what the guest made of it (docker.Driver.createVM).
func vmCaps(c docker.VMConfig) *runnerwire.VMCaps {
	return &runnerwire.VMCaps{MachineType: c.MachineType, CPUModel: c.CPUModel, QEMUVersion: c.QEMUVersion, Virtiofs: c.Virtiofs, Desktop: true, SignIns: true, Drives: c.Virtiofs, GuestSensor: true}
}

// vmStateDir is where the runner keeps its Linux VMs' images and run directories.
func vmStateDir(stateDir string) string { return filepath.Join(stateDir, "vm") }

// endVMsOnFullSpool puts the full-spool rule behind the Linux VM switch: a runner that offers VM
// sandboxes (caps non-nil) ends a VM whose run's audit spool is full, and so does one whose VM
// sandboxes went off, or failed their start-up check, while VMs it made may still exist (their run
// directories are still under stateDir). Container runs are untouched.
func endVMsOnFullSpool(sink *spoolSink, caps *runnerwire.VMCaps, stateDir string, end func(context.Context, uuid.UUID) (bool, error)) {
	if caps != nil || (docker.VMConfig{StateDir: vmStateDir(stateDir)}).MayHoldRuns() {
		sink.EndVMsOnFullSpool(end)
	}
}
