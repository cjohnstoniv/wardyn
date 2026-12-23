// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build docker

package docker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"

	"github.com/google/uuid"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/volume"

	"github.com/cjohnstoniv/wardyn/internal/macvm"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// Agent-container mount assembly, including the member root gate that refuses
// any MemberAuthored mount outside its canonicalized roots.

// agentMounts assembles every mount on the agent container: the recording-cast
// delivery mount (a recorded run with no run id only), then the operator/policy workspace mounts. Any denied
// source/target FAILS CLOSED, aborting CreateSandbox and its rollback.
//
// SECURITY MODEL:
//   - Workspace mounts come ONLY from RunPolicySpec.WorkspaceMounts — the
//     create-run request has no mounts field, so a prompt-injected agent or
//     malicious requester can never choose a host mount.
//   - Deny-list defense-in-depth: re-runs the authoring surface's checks
//     (ValidateMountSource, ValidateAuthoredTarget) even on already-validated
//     policy values, fail-closed. Catches rows predating the drive's
//     reserved-target rule.
//   - DEFAULT READ-ONLY unless the policy explicitly set ReadOnly=false.
//   - MEMBER MOUNTS (memberRoots non-nil): additionally runs
//     ValidateUserMountSource against operator/MDM-set roots (and, for a
//     read-write bind, the writable ceiling), but only for binds the MEMBER
//     authored — checked right before the bind is appended, since a symlink
//     benign at onboarding can be repointed before the run.
//   - ON A RUNNER (Config.RunnerID set): only a member's folder bound to this
//     runner binds (boundMountAllowed), always through the member gate, also
//     held to the owner's --drive-root, and writable only under a ceiling
//     (memberBindLimits). A folder bound to a runner never binds on wardynd's host.
//   - DRIVES (spec.Drives): appended LAST by driveMount, each arriving as a
//     types.DriveMount rather than a specMounts entry.
//
// rroSupported is passed in (not re-derived) so it can't disagree with the
// `docker info` call CreateSandbox already resolved.
func (d *Driver) agentMounts(ctx context.Context, spec runner.SandboxSpec, rroSupported bool) ([]mount.Mount, error) {
	specMounts, memberRoots := spec.Mounts, spec.UserMountRoots
	var mounts []mount.Mount
	if d.cfg.RecordingMount != "" {
		// Cast delivery: wardyn-rec writes the finished recording here, where
		// the control plane's FSStore reads it.
		mtype := mount.TypeVolume
		if strings.HasPrefix(d.cfg.RecordingMount, "/") {
			mtype = mount.TypeBind
			// Host-path RecordingMount is a real host bind: subject its source to
			// the workspace deny-list, fail closed. Target is a fixed Wardyn-owned
			// path, never attacker-chosen.
			if err := runner.ValidateMountSource(d.cfg.RecordingMount); err != nil {
				return nil, fmt.Errorf("docker: denied recording mount %q -> %q: %w", d.cfg.RecordingMount, RecordingMountTarget, err)
			}
		}
		// Only where recordCmd delivers to it: a recorded run with no run id, so no masked upload. A run with an id
		// uploads its cast and an unrecorded run writes none, so neither gets write access to a store every run's
		// recordings are served from. The source is still checked above, so a denied one fails every create.
		if spec.RunID == uuid.Nil && spec.RecordWithin(d.cfg.Record) {
			mounts = append(mounts, mount.Mount{
				Type:   mtype,
				Source: d.cfg.RecordingMount,
				Target: RecordingMountTarget,
			})
		}
	}

	// Operator/policy-controlled host bind mounts (e.g. a host repo at ~/work).
	for _, m := range specMounts {
		// ValidateMountSource + ValidateAuthoredTarget, deliberately NOT
		// ValidateMount: every mount here was AUTHORED by a human, and the
		// reserved-target rule is a property of the target namespace — a policy
		// row predating that rule could otherwise land inside the member's
		// drive. The drive's own mount never enters this loop (rides
		// SandboxSpec.Drives via driveMount instead), so this stays strict.
		if err := runner.ValidateMountSource(m.Source); err != nil {
			return nil, fmt.Errorf("docker: denied workspace mount %q -> %q: %w", m.Source, m.Target, err)
		}
		if err := runner.ValidateAuthoredTarget(m.Target); err != nil {
			return nil, fmt.Errorf("docker: denied workspace mount %q -> %q: %w", m.Source, m.Target, err)
		}
		if err := d.boundMountAllowed(m); err != nil {
			return nil, fmt.Errorf("docker: denied workspace mount %q -> %q: %w", m.Source, m.Target, err)
		}
		if onRunner := d.cfg.RunnerID != ""; onRunner || (memberRoots != nil && m.MemberAuthored) {
			writable, ownRoots := d.memberBindLimits(spec, m)
			if err := runner.ValidateUserMountSource(m.Source, memberRoots, writable, ownRoots); err != nil {
				return nil, fmt.Errorf("docker: denied member workspace mount %q -> %q: %w", m.Source, m.Target, err)
			}
		}
		// After the member gate, so a member's folder is refused for what the member rules say before
		// anything is said of this runner's own directories, and with a sentence that names no path.
		if err := d.checkBindOutsideMacVM(m.Source); err != nil {
			return nil, fmt.Errorf("docker: denied workspace mount %q -> %q: %w", m.Source, m.Target, err)
		}
		mounts = append(mounts, mount.Mount{
			Type:     mount.TypeBind,
			Source:   m.Source,
			Target:   m.Target,
			ReadOnly: m.ReadOnly, // Go zero value false == RW only when policy opted in
			BindOptions: readOnlyBindOptions(m.ReadOnly, rroSupported, func() {
				slog.Warn("wardyn: workspace mount: this runtime does not support recursively read-only binds, so a submount under the folder could be writable inside the sandbox",
					slog.String("source", m.Source), slog.String("target", m.Target),
					slog.String("mount_option", ociMountOptionRRO))
			}),
		})
	}

	// Drives LAST, so their host-path resolved-real-path checks run right
	// before ContainerCreate. Every drive mounts or the sandbox is refused: two
	// drives at one target would hide one of them, so a repeated target is
	// refused here as well as at the control plane.
	seen := map[string]bool{}
	var judged []judgedVolume
	for i := range spec.Drives {
		drive := &spec.Drives[i]
		if seen[drive.Target] {
			return nil, fmt.Errorf("docker: denied user drive (%s) -> %q: %w (another drive mounts there)",
				runner.DriveSubject(drive), drive.Target, errDriveTargetInvalid)
		}
		seen[drive.Target] = true
		driveMounts, vol, err := d.driveMount(ctx, drive, rroSupported)
		if err != nil {
			return nil, err
		}
		if vol != nil {
			judged = append(judged, judgedVolume{drive: drive, vol: *vol})
		}
		mounts = append(mounts, driveMounts...)
	}
	// Held from here to the run's teardown, the caller's rollback removing the hold of a create that fails.
	if err := d.pinDriveVolumes(ctx, spec.RunID, judged); err != nil {
		return nil, err
	}
	// SECURITY: seeded only once held, so a seed's mount finds the volume the hold checked: a volume another
	// person's run made under the name after the check is refused by the hold before any seed writes into it.
	for _, v := range judged {
		if err := d.seedDriveVolume(ctx, spec.RunID, spec.Image, v.drive); err != nil {
			return nil, err
		}
	}
	return mounts, nil
}

// boundMountAllowed is the runner identity half of a member folder's bind. A folder bound to a runner is
// a path on that machine, so it binds only on the driver serving that runner: never on wardynd's host,
// whatever the control plane sent. On a runner every mount in the loop must be a member folder bound to
// it: an operator mount, or a member folder with no binding, is refused, since the operator deny-list
// alone does not cover a person's credential folders. Drives and the recording mount never come here.
func (d *Driver) boundMountAllowed(m runner.Mount) error {
	switch {
	case m.BoundRunner != "" && m.BoundRunner != d.cfg.RunnerID:
		return fmt.Errorf("the folder is on runner %s, not this one", m.BoundRunner)
	case d.cfg.RunnerID != "" && (!m.MemberAuthored || m.BoundRunner == ""):
		return errors.New("a runner binds only a member's folder bound to it")
	}
	return nil
}

// macVMBindDirs are the directories a container bind may not be, sit under or contain: this runner's
// macOS VM root, the configured one while macOS VM sandboxes are on, else the default under the login's
// home, and the admission ledger and socket directories the VM shares keep out too (macSideDirs). Any may
// not exist, and then no bind is refused for it.
func (d *Driver) macVMBindDirs() []string {
	c := d.macVMConfig()
	root := ""
	if c != nil {
		root = c.Layout.Root
	}
	if root == "" {
		root, _ = macvm.DefaultRoot()
	}
	return append([]string{root}, macSideDirs(c)...)
}

// checkBindOutsideMacVM refuses a container bind of src that touches any of macVMBindDirs. The refusal
// is pathless, since it reaches the member as the run's failure hint; both paths go to the operator's log.
func (d *Driver) checkBindOutsideMacVM(src string) error {
	err := runner.CheckBindOutsideMacVMDirs(src, d.macVMBindDirs()...)
	var dirErr *runner.MacVMDirError
	if errors.As(err, &dirErr) {
		slog.Warn("wardyn: container bind refused: it touches the macOS VM runner's own directories",
			slog.String("source", dirErr.Src), slog.String("protected", dirErr.Dir), slog.Bool("inside", dirErr.Inside))
	}
	return err
}

// memberBindLimits is the writable ceiling and own roots a member folder is held to at bind. On a runner
// a writable folder with no ceiling gets an empty one, which refuses it, and the folder must also lie in
// the roots the runner's owner shares (--drive-root, UserDriveHostRoots in runner mode; none refuses). On
// wardynd's host both are as before: the run's ceiling, and no own roots.
func (d *Driver) memberBindLimits(spec runner.SandboxSpec, m runner.Mount) (*runner.UserWritableCeiling, []string) {
	var writable *runner.UserWritableCeiling
	if !m.ReadOnly {
		writable = spec.UserWritable
	}
	if d.cfg.RunnerID == "" {
		return writable, nil
	}
	if !m.ReadOnly && writable == nil {
		writable = &runner.UserWritableCeiling{}
	}
	return writable, append([]string{}, d.cfg.UserDriveHostRoots...)
}

// driveMount converts one SandboxSpec.Drives entry into the ZERO OR ONE
// container mount that backs it, per backend. A nil drive returns nothing and
// touches no daemon state.
//
// The two backends are different MECHANISMS, not two configurations of one:
//   - docker_volume (MANAGED): a per-person named volume, created on first use
//     and mounted as mount.TypeVolume. No host path, so the bind deny-list has
//     nothing to deny.
//   - host_path (SHARE): a bind of this person's subdirectory of an
//     operator-mounted host tree. Runs UserDriveHostRootCheck (host bind
//     deny-list plus WARDYN_USER_DRIVE_HOST_ROOTS ceiling on the
//     symlink-resolved real path, fail-closed), plus two checks the
//     deployment ceiling alone can't make: the resolved path must be inside
//     THIS drive's own host_root, and still named after this principal's home.
//
// Both checks run unconditionally for every host_path drive — no provenance
// flag gates them, since a gate whose only false state is "somebody stopped
// setting the stamp" fails open once that stamp bitrots.
//
// A Kubernetes backend is an error, never a skip: types.ValidateUserDrive
// refuses it on a Docker deployment at the write boundary, so reaching here
// means the deployment's runner target changed under a stored row.
//
// A docker_volume drive also returns the volume it judged, for the run's hold
// (pinDriveVolumes); every other backend returns nil. Its seed is agentMounts'
// to make, once the volume is held (seedDriveVolume).
func (d *Driver) driveMount(ctx context.Context, drive *types.DriveMount, rroSupported bool) ([]mount.Mount, *volume.Volume, error) {
	if drive == nil {
		return nil, nil, nil
	}
	// A drive binds at a derived drive path or not at all (runner.
	// ValidateDriveTarget): a DriveMount addressed to /home/agent/.claude,
	// /home/agent, or /work would mount the member's volume on top of
	// credential staging, home, or workspace. Nothing in the control plane can
	// reach this today, but an in-process caller building SandboxSpec directly
	// has no other validating boundary. Named by DriveSubject, never
	// drive.ObjectName: this refusal becomes the run's failure_hint verbatim,
	// and on a SHARE the object name is the operator's absolute share path.
	if err := runner.ValidateDriveTarget(drive); err != nil {
		return nil, nil, fmt.Errorf("docker: denied user drive (%s) -> %q: %w (%v)",
			runner.DriveSubject(drive), drive.Target, errDriveTargetInvalid, err)
	}
	// Still checked as a path via ValidateTarget (never ValidateAuthoredTarget,
	// which refuses this path by design — the reservation exists to stop a
	// human naming it, and this mount is what it's FOR). Guards the CONSTANT:
	// if DriveTarget were ever edited somewhere no mount may land, this
	// refuses rather than binding a member's storage there.
	if err := runner.ValidateTarget(drive.Target); err != nil {
		return nil, nil, fmt.Errorf("docker: denied user drive (%s) -> %q: %w", runner.DriveSubject(drive), drive.Target, err)
	}
	switch drive.Backend {
	case types.DriveBackendDockerVolume:
		// Target only, checked above: a named volume is Docker-managed, not a
		// host path, so there's no source to deny.
		vol, err := ensureDriveVolume(ctx, d.cli, drive)
		if err != nil {
			return nil, nil, err
		}
		// A team volume's final mount carries NoCopy, like its seed's
		// (teamDriveVolumeOptions), so no allocation, read-only or writable,
		// copies the run's image into what the group shares. Its labels are
		// this drive's, for a volume it makes once the hold is gone.
		opts := &mount.VolumeOptions{Labels: driveVolumeLabels(drive)}
		if team := teamDriveVolumeOptions(drive); team != nil {
			opts.NoCopy = team.NoCopy
		}
		return []mount.Mount{{
			Type:          mount.TypeVolume,
			Source:        drive.ObjectName,
			Target:        drive.Target,
			ReadOnly:      drive.ReadOnly,
			VolumeOptions: opts,
		}}, &vol, nil

	case types.DriveBackendHostPath:
		// The SHARE bind, converted here only. Every check on its source is hostPathDriveReal's, which a
		// macOS VM's shared folder runs too.
		real, err := d.hostPathDriveReal(drive)
		if err != nil {
			return nil, nil, err
		}
		if err := d.checkBindOutsideMacVM(real); err != nil {
			return nil, nil, fmt.Errorf("docker: denied user drive mount -> %q: %w", drive.Target,
				runner.RefuseUserDriveBind(drive, drive.ObjectName, real, runner.DriveSourceRefused, err))
		}
		return []mount.Mount{{
			Type:        mount.TypeBind,
			Source:      drive.ObjectName, // resolver's already-derived <host_root>/<home>
			Target:      drive.Target,
			ReadOnly:    drive.ReadOnly,
			BindOptions: driveBindOptions(drive, drive.ReadOnly, rroSupported),
		}}, nil, nil

	default:
		// The SUBJECT again, not the object name: a member reading their own
		// failure hint has no use for it.
		return nil, nil, fmt.Errorf("docker: user drive (%s) has backend %q, which this runner cannot mount "+
			"(the docker runner mounts %q and %q; a Kubernetes-backed drive belongs to a Kubernetes deployment)",
			runner.DriveSubject(drive), drive.Backend, types.DriveBackendDockerVolume, types.DriveBackendHostPath)
	}
}

// hostPathDriveReal is the host_path (SHARE) arm's source checks, run for the container's bind and for a
// macOS VM's shared folder alike, and the symlink-resolved real path they passed. The ceiling below runs
// on every host_path drive unconditionally; no provenance label gates it.
func (d *Driver) hostPathDriveReal(drive *types.DriveMount) (string, error) {
	source := drive.ObjectName // resolver's already-derived <host_root>/<home>
	// ONE call: UserDriveMountSourceCheck already runs the host bind and
	// dotfile deny-lists before resolving symlinks against the deployment's
	// roots (calling ValidateMount too would run the source half twice).
	// Uses the MOUNT check, not the authoring one: a bind's source must be
	// a STRICT SUBDIRECTORY of a root, while an authored host_root
	// legitimately IS one. Unset roots refuse every host_path drive inside
	// the check itself, not a local `len(roots) > 0` test, so this and the
	// API write boundary can't drift on what "no roots" means.
	real, err := runner.UserDriveMountSourceCheck(d.cfg.UserDriveHostRoots)(source)
	if err != nil {
		return "", fmt.Errorf("docker: denied user drive mount -> %q: %w", drive.Target,
			runner.RefuseUserDriveBind(drive, source, "", runner.DriveSourceRefused, err))
	}
	// AND inside THIS drive's own root, not merely some configured one:
	// the deployment ceiling can't distinguish one share's tree from
	// another's, so a home symlinked to a same-named home under a
	// different root would otherwise bind the wrong drive. The env/MDM
	// ceiling and the drive's own host_root are both load-bearing —
	// dropping either opens a real hole. An absent host_root is a
	// refusal, not a skip. Both bounds assert the symlink-resolved path
	// AT CHECK TIME; ContainerCreate resolves again itself, so a
	// host-side attacker repointing the home in between is a known TOCTOU
	// (residual #25/#35) this check narrows but does not close.
	if err := runner.UserDriveHomeWithinItsRoot(drive, real); err != nil {
		return "", fmt.Errorf("docker: denied user drive mount -> %q: %w", drive.Target, err)
	}
	// Resolved path must also still be THIS person's home (base name, not
	// full path — a share may nest homes in subdirectories): catches a
	// link that stays inside the drive's tree but lands on somebody
	// ELSE's home (`alice -> ../bob`), which the root check alone passes.
	if filepath.Base(real) != drive.HomeName {
		return "", fmt.Errorf("docker: denied user drive mount -> %q: %w", drive.Target,
			runner.RefuseUserDriveBind(drive, source, real, runner.DriveHomeNameRefused, nil))
	}
	return real, nil
}

// driveBindOptions decides whether the share bind asks for a recursively
// read-only mount, or carries no BindOptions at all.
//
// A bind's `ro` only reaches submounts from Linux 5.12 (mount_setattr's
// AT_RECURSIVE) — below that the kernel silently leaves submounts writable,
// exactly where a per-person home (autofs, a nested export) turns up.
// ReadOnlyForceRecursive makes the daemon ERROR instead of handing back that
// half-honoured mount.
//
// Asked only when the runtime declares the OCI `rro` option — the daemon
// REFUSES THE CREATE otherwise, and gVisor (the Wall tier's confinement
// floor) doesn't declare it, so asking unconditionally would fail every
// read-only share there. A writable bind never gets BindOptions.
//
// The loss is logged: an operator needing the recursive guarantee must run
// that drive's workloads on a runtime that declares `rro` (runc does).
func driveBindOptions(drive *types.DriveMount, readOnly, rroSupported bool) *mount.BindOptions {
	return readOnlyBindOptions(readOnly, rroSupported, func() {
		slog.Warn("wardyn: user drive: this runtime does not support recursively read-only binds, so a submount under the share's home could be writable inside the sandbox",
			slog.String("drive", drive.DriveName), slog.String("home", drive.HomeName),
			slog.String("mount_option", ociMountOptionRRO))
	})
}

// readOnlyBindOptions is driveBindOptions' rule for any read-only bind: BindOptions only for a
// read-only bind on a runtime that declares `rro`, and warn is called when a read-only bind has to
// go without. A read-only workspace folder takes it too, since a host submount under the folder is
// just as writable there.
func readOnlyBindOptions(readOnly, rroSupported bool, warn func()) *mount.BindOptions {
	if !readOnly {
		return nil
	}
	if !rroSupported {
		warn()
		return nil
	}
	return &mount.BindOptions{ReadOnlyForceRecursive: true}
}
