// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Sandbox resource usage — CPU, memory, disk written, disk used, process
// count — for the Sandbox widget on the run-detail cockpit.
//
// WHY NOT a Runner.Resources interface method: that buys a moby ContainerStats
// path, a k8s metrics-API path (which needs metrics-server installed — often it
// is not), and two more fakes, all to read numbers the kernel already publishes
// INSIDE the sandbox. One ExecStream over cgroup v2 + procfs is substrate-
// agnostic and works wherever the SSH gateway's exec channels already work.
//
// ponytail: cgroup v2 + procfs via one exec, not a per-substrate Runner method.
// Upgrade path is a Runner.Resources seam if some substrate ever needs a
// non-exec read (a substrate with no exec at all, say). A macOS VM guest has
// neither, so its run gets a second script over the same exec.
package api

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// runResourcesExecTimeout bounds the whole read: launch + the script's own
// ~200ms CPU sampling window + parse. A stuck sandbox (a hung shell, a
// gVisor gvisor bug, whatever) must resolve to a clean error, not a
// handler that never returns — this is the console's poll endpoint.
const runResourcesExecTimeout = 5 * time.Second

// runResourcesMaxOutput caps how many bytes of the sandbox's stdout we will
// hold. The script's real output is a few hundred bytes of key=value lines, but
// the exec runs /bin/sh INSIDE the sandbox — whose filesystem the agent
// controls, as root in the shipped images. A replaced /bin/sh (or awk, grep,
// cat, ls, wc) could stream unbounded bytes into wardynd's heap, and the 5s
// deadline is not a memory bound: a pipe moves gigabytes in that time, on an
// endpoint the console polls every 4s per open run page. The sibling
// diff-stat endpoint bounds both line length and row count; this one bounded
// nothing.
const runResourcesMaxOutput = 64 << 10

// runResourcesScript runs INSIDE the sandbox via ExecStream and prints one
// `key=value` line per metric it could actually read. Every read is
// individually `2>/dev/null`-guarded and presence-checked before it is
// echoed: a file cgroup v2/procfs does not expose (gVisor/CC3 — see the
// honesty comment on runResourcesResponse) simply produces no line for that
// key, never a line claiming a zero it isn't in a position to attest to.
//
// Tooling kept to awk/grep/cat/ls/wc/sleep/df/du/timeout — present on both
// coreutils (node:*-trixie-slim, the shipped agent images) and busybox (the
// conformance-agent image, and any BYOI image). Deliberately NOT used:
// `nproc` (absent on some minimal images; /proc/cpuinfo's `processor` lines
// are the same count via a tool every image has) and `date +%s%N`
// (busybox's `date` has no sub-second resolution). The CPU sample's
// wall-clock delta instead comes from /proc/uptime's first field
// (centisecond resolution, and procfs is universal where cgroup files may
// not be).
const runResourcesScript = `
# NOT defaulted to 1. A fabricated denominator silently multiplies the
# percentage by the real core count, and sandbox.tsx clamps the result to 100 —
# indistinguishable from genuine saturation. An unreadable /proc/cpuinfo must
# leave cpu_percent ABSENT (parseRunResourcesKV's stated invariant), which only
# works if this key can actually go missing.
n=$(grep -c ^processor /proc/cpuinfo 2>/dev/null)
[ -n "$n" ] && [ "$n" -gt 0 ] && echo "nproc=$n"

# The sandbox's own CPU cap ("<quota> <period>", or "max <period>" when uncapped): a run pinned at its cap
# on a many-core host must read 100%, not cap/cores.
cm=$(awk '{print $1, $2}' /sys/fs/cgroup/cpu.max 2>/dev/null)
[ -n "$cm" ] && echo "cpu_max=$cm"

u1=$(awk '$1=="usage_usec"{print $2}' /sys/fs/cgroup/cpu.stat 2>/dev/null)
p1=$(awk '{print $1}' /proc/uptime 2>/dev/null)
[ -n "$u1" ] && echo "cpu_usage_usec_1=$u1"
[ -n "$p1" ] && echo "uptime_1=$p1"

sleep 0.2

u2=$(awk '$1=="usage_usec"{print $2}' /sys/fs/cgroup/cpu.stat 2>/dev/null)
p2=$(awk '{print $1}' /proc/uptime 2>/dev/null)
[ -n "$u2" ] && echo "cpu_usage_usec_2=$u2"
[ -n "$p2" ] && echo "uptime_2=$p2"

mc=$(cat /sys/fs/cgroup/memory.current 2>/dev/null)
[ -n "$mc" ] && echo "memory_current=$mc"

mm=$(cat /sys/fs/cgroup/memory.max 2>/dev/null)
[ -n "$mm" ] && echo "memory_max=$mm"

mt=$(awk '$1=="MemTotal:"{print $2}' /proc/meminfo 2>/dev/null)
[ -n "$mt" ] && echo "mem_total_kb=$mt"

# Counts matches and prints only if there were some, never "print s+0": the
# +0 idiom is awk's || 0, and it fired for an io.stat that exists but carries
# no wbytes field — an ordinary cgroup v2 state, not an absence of writes.
# With n as a real match counter, "no wbytes anywhere" prints nothing and the
# metric comes back ABSENT.
wb=$(awk '{for(i=1;i<=NF;i++) if($i ~ /^wbytes=/){split($i,a,"="); s+=a[2]; n++}} END{if(n)print s}' /sys/fs/cgroup/io.stat 2>/dev/null)
[ -n "$wb" ] && echo "disk_wbytes=$wb"

pc=$(ls -d /proc/[0-9]* 2>/dev/null | wc -l)
# Guarded like every other read, and >0 rather than -n: wc -l on a glob that
# matched nothing prints "0", and a sandbox reporting zero processes is not a
# reading — it cannot be true of a container running this very script.
[ -n "$pc" ] && [ "$pc" -gt 0 ] && echo "proc_count=$pc"

# Disk used (RL-13, long-holds design rev 4 §8) is a DIFFERENT question from
# disk_wbytes above: wbytes is every byte ever WRITTEN, where "disk used" is
# space occupied NOW. It is LAST because two of its three arms walk a tree, and
# each walk runs under its own "timeout 2" (skipped when the image has no
# timeout): a slow walk costs this one reading, never the lines above it or the
# handler's whole runResourcesExecTimeout.
#
# $1 names what this run's disk cap COUNTS (handleRunResources picks it from the
# driver's enforcement word) and each arm measures exactly that; diskReading
# decides what the lines mean.
case "$1" in
filesystem)
	# Docker's size storage-opt (overlay2 on xfs mounted pquota) caps the
	# WRITABLE LAYER with an XFS project quota, and statfs on the overlay root
	# answers for that layer's project: df's Size is the quota and its Used is
	# what the layer holds, image excluded. One statfs, no walk.
	df -kP / 2>/dev/null | awk 'NR==2 && $2 ~ /^[0-9]+$/ && $3 ~ /^[0-9]+$/ {print "disk_fs_size_kb=" $2; print "disk_fs_used_kb=" $3}'
	;;
eviction)
	# The kubelet counts the scratch emptyDirs named in $2.. (runner.Scratch*),
	# each its own mount, so "du -x /" would skip exactly them. Exit-checked: a
	# partial walk is an undercount, and an undercount holds the warning off.
	shift
	if command -v timeout >/dev/null 2>&1 && du_out=$(timeout 2 du -skx "$@" 2>/dev/null); then
		echo "$du_out" | awk -v want=$# '$1 ~ /^[0-9]+$/ {s+=$1; n++} END{if(n==want) print "disk_scratch_used_kb=" s}'
	fi
	;;
skip)
	# The handler holds a recent walk (or may not walk right now): no disk line.
	;;
*)
	# No cap binds this run: the sandbox's root filesystem, the image's own
	# files included. -x keeps the walk off /proc, /sys and every mounted
	# workspace or drive. A walk cut short by the agent user's unreadable
	# directories still prints its total; one cut short by the timeout prints
	# nothing.
	if command -v timeout >/dev/null 2>&1; then
		du_kb=$(timeout 2 du -skx / 2>/dev/null | awk '{print $1}')
		[ -n "$du_kb" ] && echo "disk_root_used_kb=$du_kb"
	fi
	;;
esac
`

// diskArmSkip is the script's $1 for "measure no disk this time": the handler
// already holds the root walk's result (see runDiskRootTTL), or an idle sample
// owns the sandbox's CPU right now (pauseClocks.beginWalk).
const diskArmSkip types.StorageEnforcement = "skip"

// diskArmMacOS selects runner.MacOSResourcesScript. It is chosen from the run's machine kind alone,
// never from anything the guest prints. That script's disk reading is one df: no walk to hold off or
// cache, and no driver's cap it could be measured against.
const diskArmMacOS types.StorageEnforcement = "macos"

// runResourcesResponse is the Sandbox widget's payload.
//
// HONESTY (the whole point of this file): every field is a POINTER, never a
// bare number. gVisor (CC3/Vault) presents a synthetic procfs/sysfs and may
// not expose some or all of these cgroup files at all — a key the sandbox
// did not report comes back ABSENT (nil, omitted from the JSON) so the UI
// renders "not available on this barrier" for it. A bare int would have to
// pick some zero value for "did not report", and 0 reads as "this governed
// workload is using no memory/CPU/disk" — a lie the operator would act on.
// A pointer to a genuine 0 (the sandbox DID report zero bytes written, say)
// still serializes as 0: encoding/json's omitempty on a pointer looks only
// at nilness, never at the pointed-to value.
type runResourcesResponse struct {
	CPUPercent       *float64 `json:"cpu_percent,omitempty"`
	MemoryUsedBytes  *int64   `json:"memory_used_bytes,omitempty"`
	MemoryLimitBytes *int64   `json:"memory_limit_bytes,omitempty"`
	DiskWrittenBytes *int64   `json:"disk_written_bytes,omitempty"`
	// DiskUsedBytes is space occupied now (RL-13), not DiskWrittenBytes' running
	// write total. With DiskCapBytes beside it, it is the bytes that cap counts;
	// without, the sandbox's root filesystem, image included. See diskReading.
	DiskUsedBytes *int64 `json:"disk_used_bytes,omitempty"`
	// DiskCapBytes is the run's resolved ephemeral disk cap (AgentRun.DiskMiB),
	// present ONLY when a driver enforces it AND DiskUsedBytes was measured the
	// way that enforcement counts — an unenforced cap is a number nothing binds,
	// and a cap beside a number that counts other bytes draws a bar that lies
	// in one direction or the other. The 80% warning (long-holds design rev 4
	// §8) is this field's only consumer: absent it, the UI shows DiskUsedBytes
	// with no bar.
	DiskCapBytes *int64 `json:"disk_cap_bytes,omitempty"`
	ProcessCount *int64 `json:"process_count,omitempty"`
}

// runResourcesUnsupportedMsg is the honest 501 reason, shared by BOTH the
// no-runner-configured guard and the ErrExecStreamUnsupported case: reading
// cgroup/procfs needs an exec channel into the sandbox, and a runner without
// one cannot be inspected at all. Deliberately NOT phrased as a confinement-
// tier limit — ErrExecStreamUnsupported is a property of the RUNNER, and
// blaming the barrier would send an operator to change a security setting that
// has nothing to do with it.
const runResourcesUnsupportedMsg = "Sandbox resource usage needs sandbox exec, which this runner does not support"

// handleRunResources serves GET /api/v1/runs/{id}/resources.
func (s *Server) handleRunResources(w http.ResponseWriter, r *http.Request) {
	id, ok := parseIDParam(w, r, "id", "run")
	if !ok {
		return
	}
	run, ok := s.getRunAuthorized(w, r, id)
	if !ok || windowsVMDoorRefusal(run, "resource usage").write(s, w, r) {
		return
	}
	// A runner must be wired to exec into anything (headless API mode cannot).
	if s.cfg.Runner == nil {
		// 501, matching handleRunFiles' identical guard — NOT 503. The two
		// widgets sit beside each other in the same rail reading the same
		// deployment, so a split verdict renders as "this runner can't be
		// inspected" next to "couldn't load right now": one a permanent
		// capability fact, the other a transient blip the operator will retry
		// forever. No runner configured is the former for both.
		writeErrorReason(w, http.StatusNotImplemented, reasonRunInspectNoRunner, runResourcesUnsupportedMsg)
		return
	}

	// A run that never dispatched has no sandbox to meter. Without this the ref
	// went straight to ExecStream, which errored into the audit branch below:
	// a 500 and a run.resources.fail FAILURE row every 4s per open tab, for a
	// PENDING/STARTING run that is simply not up yet. It also read as a
	// different fact from the Files widget beside it, which returns a crisp 409
	// for exactly this state — the same split verdict the no-runner case was
	// already fixed for.
	// Same terminal-first ordering as the Files widget beside it: a finished
	// run answers "gone", never a 500 (finalize clears the ref on clean
	// teardown; kill/idle-stop leave a stale one).
	if run.State.IsTerminal() {
		writeRunInspectGone(w, run)
		return
	}
	if run.SandboxRef == "" {
		writeErrorReason(w, http.StatusConflict, reasonRunInspectNoSandbox, "run has no sandbox to inspect (state="+string(run.State)+")")
		return
	}
	if run.PausedAt != nil {
		writeErrorReason(w, http.StatusConflict, reasonRunInspectPaused, runPausedReadMsg)
		return
	}
	if s.refuseKeptAgentStopped(w, r, run) {
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), runResourcesExecTimeout)
	defer cancel()

	// Every read is tallied, walking or not: the script's other readings spawn
	// processes too, and an idle sample must wait them out like a walk. A read
	// begun inside a sample may not walk, but it is still counted.
	mayWalk := s.pause.beginWalk(id)
	defer func() { s.pause.endWalk(id, ctx.Err() != nil) }()
	enforced := enforcedDiskWord(ctx, s.cfg.Runner, run.DiskMiB)
	arm, cachedKB := enforced, ""
	if run.MachineKind.IsMacOSVM() {
		enforced, arm = "", diskArmMacOS
	} else if enforced != types.StorageEnforcementFilesystem { // the other two arms walk a tree
		now := s.cfg.Now()
		if enforced == "" {
			if kb, fresh := s.pause.rootSample(id, now); fresh {
				arm, cachedKB = diskArmSkip, kb
			}
		}
		if arm != diskArmSkip && !mayWalk {
			arm = diskArmSkip
			if enforced == "" {
				cachedKB, _ = s.pause.rootSample(id, now)
			}
		}
	}
	kv, err := s.execRunResourcesScript(ctx, run, arm)
	if err != nil {
		if errors.Is(err, runner.ErrSandboxGone) {
			// The pod went between the run's last state write and this read
			// (a finishing run's teardown): the same answer the flipped state
			// gets a moment later, not a fault and not an audit row.
			writeRunInspectSandboxGone(w, run)
			return
		}
		// Audit on FAILURE only — the console polls this endpoint, so an audit
		// row per tick (the success path) would flood the trail. A failure is
		// the rare, interesting case an operator would want in the log.
		at, principal := actorFromRequest(r)
		s.recordStreamAudit(r.Context(), run.SandboxRef, s.auditEvent(&id, at, principal, "run.resources.fail", id.String(), "failure",
			mustJSON(map[string]any{"error": auditStep(r.Context(), auditStepReadRunResources, err, slog.String("run_id", id.String()))})))
		if errors.Is(err, runner.ErrExecStreamUnsupported) {
			// The human sentence AND the sentinel: the UI shows the first, an
			// operator reading a response body needs the second to tell this
			// apart from the no-runner-configured guard above, which produces
			// the same status and the same first half. err here is always
			// runner.ErrExecStreamUnsupported (just matched above) — a fixed
			// sentinel string ("runner: ExecStream not supported"), never
			// driver/substrate text, so #173 does not apply: see
			// server_error_driver_text_guard_test.go's allowlist entry for
			// this line, and TestRunResources_ExecStreamUnsupported_Returns501,
			// which pins the sentinel staying in the body.
			writeErrorReason(w, http.StatusNotImplemented, reasonRunInspectExecStreamUnsupported, runResourcesUnsupportedMsg+": "+err.Error())
			return
		}
		writeErrorReason(w, http.StatusInternalServerError, reasonRunResourcesReadFailed, "sandbox resource usage read failed")
		return
	}

	switch {
	case arm == diskArmMacOS: // nothing to remember: see diskArmMacOS
	case arm == diskArmSkip:
		if cachedKB != "" {
			kv["disk_root_used_kb"] = cachedKB
		}
	case enforced == "":
		// Kept even when the walk read nothing: a sandbox too big to walk in
		// time would otherwise be walked again by every poll.
		s.pause.setRootSample(id, kv["disk_root_used_kb"], s.cfg.Now())
	}
	resp := parseRunResourcesKV(kv)
	resp.DiskUsedBytes, resp.DiskCapBytes = diskReading(kv, enforced, run.DiskMiB)
	if arm == diskArmMacOS {
		if v, ok := kvInt64(kv, "cpu_percent"); ok {
			pct := float64(v)
			resp.CPUPercent = &pct
		}
		dropNegativeReadings(&resp)
	}
	writeJSON(w, http.StatusOK, resp)
}

// dropNegativeReadings leaves absent what a macOS guest reported below zero, which no real reading is.
// It works on the parsed response, not the raw lines, because a large disk_root_used_kb only turns
// negative when diskReading scales it to bytes.
func dropNegativeReadings(r *runResourcesResponse) {
	for _, f := range []**int64{&r.MemoryUsedBytes, &r.MemoryLimitBytes, &r.DiskWrittenBytes, &r.DiskUsedBytes, &r.ProcessCount} {
		if *f != nil && **f < 0 {
			*f = nil
		}
	}
	if r.CPUPercent != nil && *r.CPUPercent < 0 {
		r.CPUPercent = nil
	}
}

// runAgentStoppedReader is the OPTIONAL store capability that reads a kept run's persisted stop
// (agent_stopped_at), kept off store.Store for the reason runStatusDetailSetter states.
type runAgentStoppedReader interface {
	RunAgentStopped(ctx context.Context, id uuid.UUID) (bool, error)
}

// keptAgentStopped reports whether run is kept with its agent stopped, so an exec into it cannot
// work: lost to its own end or a reboot, or lost to an outage whose agent was stopped (persisted, so
// an extension since does not undo it) or whose lease has run out and so requires the stop. An outage
// run inside its lease keeps its agent running and is still inspectable. The lease's end is judged on the
// database's clock, which stamps ends_at. A store that cannot read the persisted stop, or a failed read of it or
// of the database's clock, leaves such a run inspectable as before.
func (s *Server) keptAgentStopped(ctx context.Context, run types.AgentRun) bool {
	if run.LostAt == nil {
		return false
	}
	switch run.LostReason {
	case types.LostEnded, types.LostReboot:
		return true
	case types.LostOutage:
		if run.EndsAt != nil {
			if now, err := s.dbNow(ctx); err == nil && !now.Before(*run.EndsAt) {
				return true
			}
		}
		if rd, ok := s.cfg.Store.(runAgentStoppedReader); ok {
			stopped, err := rd.RunAgentStopped(ctx, run.ID)
			return err == nil && stopped
		}
	}
	return false
}

// refuseKeptAgentStopped writes the 409 for a read of a kept run whose agent is stopped, an expected
// state and not a failure: callers write no failure audit. It reports whether it refused.
func (s *Server) refuseKeptAgentStopped(w http.ResponseWriter, r *http.Request, run types.AgentRun) bool {
	if !s.keptAgentStopped(r.Context(), run) {
		return false
	}
	writeErrorReason(w, http.StatusConflict, reasonRunInspectAgentStopped, "the run's agent is stopped and its files are kept; there is no running sandbox to read (state="+string(run.State)+")")
	return true
}

// writeRunInspectGone is the run page widgets' 409 for a run whose sandbox no
// longer exists, whether its state says so yet or not. A run still in a live
// state is finishing, not finished, and the sentence says which.
func writeRunInspectGone(w http.ResponseWriter, run types.AgentRun) {
	if !run.State.IsTerminal() {
		writeErrorReason(w, http.StatusConflict, reasonRunInspectTerminal, "the sandbox is gone; the run is finishing (state="+string(run.State)+")")
		return
	}
	writeErrorReason(w, http.StatusConflict, reasonRunInspectTerminal, "run has finished; its sandbox is gone (state="+string(run.State)+")")
}

// writeRunInspectSandboxGone is writeRunInspectGone for a sandbox the runner
// reported gone (ErrSandboxGone), logged so a misclassification that persists
// is not silent.
func writeRunInspectSandboxGone(w http.ResponseWriter, run types.AgentRun) {
	slog.Info("run inspect: sandbox gone", "run", run.ID, "state", run.State)
	writeRunInspectGone(w, run)
}

// enforcedDiskWord is the word that binds this run's disk cap, `filesystem` or
// `eviction`, or "" when nothing does: no cap resolved (DiskMiB 0, every
// legacy/unbounded run), a Capabilities() error (never guessed), or a driver
// word that binds nothing. It picks what runResourcesScript measures, because
// the two enforcements count different bytes.
//
// THE DEPLOYMENT'S WORD, NOT THIS RUN'S: the orchestrator reports the WEAKEST
// word across its substrates. Today a deployment wires exactly one substrate
// (cmd/wardynd buildRunnerFromFlags: orchestrator.New(sub)), so the two are the
// same. A deployment mixing substrates would need the word of the substrate
// this run is on: with a `none` substrate in the mix every run reads "" (no
// bar, the safe way round), but docker-`filesystem` beside k8s-`eviction` would
// measure docker runs by the k8s scratch walk. The read itself is cheap: the
// orchestrator serves Capabilities from its short-TTL cache, not a daemon
// round-trip per 4s poll.
func enforcedDiskWord(ctx context.Context, rn runner.Runner, diskMiB int) types.StorageEnforcement {
	if diskMiB <= 0 || rn == nil {
		return ""
	}
	caps, err := rn.Capabilities(ctx)
	if err != nil {
		return ""
	}
	switch caps.EphemeralDiskEnforcement {
	case types.StorageEnforcementFilesystem, types.StorageEnforcementEviction:
		return caps.EphemeralDiskEnforcement
	default:
		return ""
	}
}

// diskReading turns the script's disk lines into DiskUsedBytes and
// DiskCapBytes. The cap is returned ONLY beside a used number measured the way
// that cap counts bytes, so the console never draws a bar, or its 80% warning,
// from two numbers about different things:
//
//   - filesystem: df's Used, and only when df's Size IS the cap. XFS answers
//     statfs under a project quota with min(filesystem size, quota limit), and
//     disk_mib is whole MiB, so a quota-backed Size is exactly disk_mib*1024
//     KB. Any other Size means statfs answered for something else (btrfs and
//     zfs quotas, which statfs does not report this way; a filesystem smaller
//     than the cap), and the reading is dropped rather than drawn against it.
//   - eviction: the scratch emptyDirs' total. There is no Size to check it
//     against; the script's exit-checked walk is the guard.
//   - otherwise: the root filesystem walk, image included, with no cap.
//
// Any line missing leaves both absent, and the console falls back to
// DiskWrittenBytes.
func diskReading(kv map[string]string, enforced types.StorageEnforcement, diskMiB int) (used, capBytes *int64) {
	c := int64(diskMiB) << 20
	switch enforced {
	case types.StorageEnforcementFilesystem:
		size, okSize := kvInt64(kv, "disk_fs_size_kb")
		u, okUsed := kvInt64(kv, "disk_fs_used_kb")
		if !okSize || !okUsed || size<<10 != c {
			return nil, nil
		}
		u <<= 10
		return &u, &c
	case types.StorageEnforcementEviction:
		u, ok := kvInt64(kv, "disk_scratch_used_kb")
		if !ok {
			return nil, nil
		}
		u <<= 10
		return &u, &c
	default:
		u, ok := kvInt64(kv, "disk_root_used_kb")
		if !ok {
			return nil, nil
		}
		u <<= 10
		return &u, nil
	}
}

// execRunResourcesScript launches runResourcesScript in run's sandbox and
// returns its parsed `key=value` output. The returned error is either the
// ExecStream launch failure (possibly runner.ErrExecStreamUnsupported) or a
// Stdout read failure (e.g. ctx's deadline killing the exec mid-read) —
// never a script exit code, see the Wait comment below.
//
// enforced becomes the script's $1 (and, for `eviction`, the scratch mount
// points its $2..): see the script's disk section.
func (s *Server) execRunResourcesScript(ctx context.Context, run types.AgentRun, enforced types.StorageEnforcement) (map[string]string, error) {
	argv := []string{"/bin/sh", "-c", runResourcesScript, "wardyn-resources", string(enforced)}
	if enforced == diskArmMacOS {
		argv = []string{"/bin/sh", "-c", runner.MacOSResourcesScript, "wardyn-resources"}
	}
	if enforced == types.StorageEnforcementEviction {
		argv = append(argv, runner.ScratchTmpPath, runner.ScratchWorkPath, runner.ScratchCachePath)
	}
	sess, err := s.cfg.Runner.ExecStream(ctx, run.SandboxRef, runner.ExecSpec{Argv: argv, NoStdin: true})
	if err != nil {
		return nil, err
	}
	// The runner contract's worst LEGAL answer: no error AND no session. The
	// sibling widget (run_files.go) carries the same guard: this one
	// dereferences sess one line below, and the HTTP chain has no recover
	// middleware — so a driver answering (nil, nil) takes the daemon down
	// rather than answering 500.
	if sess == nil {
		return nil, errors.New("runner returned no exec session")
	}
	// STREAMING CONTRACT (runner.go ExecSession doc): Stdout and Stderr are
	// unbuffered io.Pipes fed by ONE demux goroutine — a single undrained
	// stderr byte blocks that goroutine, Stdout, AND Wait. The script's own
	// reads are all individually `2>/dev/null`-guarded, but a shell-launch
	// failure itself (a BYOI image with no /bin/sh) writes ITS error to
	// stderr — drain it concurrently with the Stdout read below regardless,
	// or exactly that image hangs this handler forever.
	if sess.Stderr != nil {
		go func() { _, _ = io.Copy(io.Discard, sess.Stderr) }()
	}
	out, capped, err := readExecStdout(sess.Stdout, runResourcesMaxOutput)
	if sess.Wait != nil && !capped {
		// Exit code unexamined: every read in the script is individually
		// presence-checked and guarded, so a partial sandbox (missing cgroup
		// files) still exits 0 with a partial key set — there's no failure
		// mode this script can signal via exit code that isn't already
		// visible as an absent key in its own output.
		//
		// SKIPPED when the cap cut the stream short: the in-sandbox writer is
		// then still blocked on an undrained unbuffered pipe, so Wait cannot
		// return and Close below is what frees it. Same shape, same fix as the
		// Files widget's own byte cap (run_exec_read.go). The key set is
		// already parsed from what we did read.
		_, _ = sess.Wait()
	}
	if sess.Close != nil {
		_ = sess.Close()
	}
	if err != nil {
		return nil, err
	}
	return parseKVLines(out), nil
}

// parseKVLines splits the script's stdout into a `key=value` map, ignoring
// blank and malformed lines rather than erroring on them — the script is the
// only writer, so this is defensive, not a real expected input shape.
func parseKVLines(out []byte) map[string]string {
	kv := make(map[string]string)
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		kv[k] = v
	}
	return kv
}

// kvInt64/kvFloat64 look up and parse key from kv, reporting ok=false for
// both a missing key AND an unparsable value — either way the caller must
// treat the field as absent, never substitute a zero.
func kvInt64(kv map[string]string, key string) (int64, bool) {
	s, ok := kv[key]
	if !ok {
		return 0, false
	}
	n, err := strconv.ParseInt(s, 10, 64)
	return n, err == nil
}

// cpuMaxCores reads cgroup v2 cpu.max ("<quota> <period>"): the cores the sandbox may use. False for
// "max" (uncapped), an unreadable value or a non-positive period.
func cpuMaxCores(raw string) (float64, bool) {
	f := strings.Fields(raw)
	if len(f) != 2 {
		return 0, false
	}
	quota, err1 := strconv.ParseFloat(f[0], 64)
	period, err2 := strconv.ParseFloat(f[1], 64)
	if err1 != nil || err2 != nil || quota <= 0 || period <= 0 {
		return 0, false
	}
	return quota / period, true
}

func kvFloat64(kv map[string]string, key string) (float64, bool) {
	s, ok := kv[key]
	if !ok {
		return 0, false
	}
	f, err := strconv.ParseFloat(s, 64)
	return f, err == nil
}

// parseRunResourcesKV turns the script's raw key/value output into the
// response, leaving every field absent (nil) whose inputs weren't ALL
// present — see runResourcesResponse's honesty comment.
func parseRunResourcesKV(kv map[string]string) runResourcesResponse {
	var resp runResourcesResponse

	// CPU: needs both usage_usec samples, both uptime samples, and nproc — a
	// single sample cannot yield a percentage, so any one missing input
	// leaves CPUPercent absent rather than reporting a bogus rate.
	u1, ok1 := kvInt64(kv, "cpu_usage_usec_1")
	u2, ok2 := kvInt64(kv, "cpu_usage_usec_2")
	p1, ok3 := kvFloat64(kv, "uptime_1")
	p2, ok4 := kvFloat64(kv, "uptime_2")
	n, ok5 := kvInt64(kv, "nproc")
	// The denominator is the cgroup's CPU cap in cores when it has one, else the host's cores.
	cores := float64(n)
	if capCores, ok := cpuMaxCores(kv["cpu_max"]); ok {
		cores, ok5 = capCores, true
	}
	if ok1 && ok2 && ok3 && ok4 && ok5 && cores > 0 {
		if wallSec := p2 - p1; wallSec > 0 {
			pct := float64(u2-u1) / (wallSec * 1e6) / cores * 100
			resp.CPUPercent = &pct
		}
	}

	if v, ok := kvInt64(kv, "memory_current"); ok {
		resp.MemoryUsedBytes = &v
	}
	if raw, ok := kv["memory_max"]; ok {
		if raw == "max" {
			// Unlimited cgroup: fall back to the sandbox host's own MemTotal —
			// only when that fallback is ITSELF available, never a fabricated
			// number.
			if mt, ok := kvInt64(kv, "mem_total_kb"); ok {
				v := mt * 1024
				resp.MemoryLimitBytes = &v
			}
		} else if v, err := strconv.ParseInt(raw, 10, 64); err == nil {
			resp.MemoryLimitBytes = &v
		}
	}

	if v, ok := kvInt64(kv, "disk_wbytes"); ok {
		resp.DiskWrittenBytes = &v
	}

	if v, ok := kvInt64(kv, "proc_count"); ok {
		resp.ProcessCount = &v
	}

	return resp
}
