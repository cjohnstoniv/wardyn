// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package guestagent

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/cjohnstoniv/wardyn/internal/groundtruth"
)

// Reasons an Init answers for the in-guest sensor, besides InitResult's fixed states.
const (
	sensorNoImage       = "no_sensor_in_image"
	sensorNoProxyURL    = "no_proxy_url"
	sensorBadProxyURL   = "bad_proxy_url"
	sensorDirUnsafe     = "sensor_dir_unsafe"
	sensorStartFailed   = "start_failed"
	sensorProbeNotSeen  = "probe_not_seen"
	sensorNotDelivered  = "not_delivered"
	sensorRunDirName    = "wardyn-sensor"
	sensorProbeDeadline = 20 * time.Second
	sensorProbePoll     = 200 * time.Millisecond
	sensorProbeEvery    = time.Second
	sensorTmpfsOptions  = "mode=0700,uid=0,gid=0,size=32m"
)

// sensorProbeDeadline above is the budget, from the sensor's start, for the probe to reach Tetragon's export: Tetragon's
// attach and the exec. A slow guest spends it there. Delivery has its own window once the export holds the probe.
//
// sensorDeliverAfterSeen is that window: the ingest's sink flushes on a 2 s ticker (the default flushIval in
// cmd/wardyn-tetragon-ingest/sink.go, passed at guest.go), then posts within the ingest client's 10 s timeout
// (guestClient in guest.go, doPost in sink.go), so 2 s + 10 s. A delivery not committed by then is not_delivered,
// whatever was left of the probe-seen budget.
const sensorDeliverAfterSeen = 12 * time.Second

// MountSensorTmpfs mounts the sensor's own tmpfs at dir: nosuid, nodev, noexec, root's and 0700, 32 MiB. The token
// and the raw export never touch a disk.
func MountSensorTmpfs(dir string) error {
	if err := unix.Mount("tmpfs", dir, "tmpfs", unix.MS_NOSUID|unix.MS_NODEV|unix.MS_NOEXEC, sensorTmpfsOptions); err != nil {
		return fmt.Errorf("mount a tmpfs at %s: %w", dir, err)
	}
	return nil
}

// startGuestSensor starts the in-guest kernel sensor for an Init that asked for it and answers its state and reason.
// The guest agent never fails Init over the sensor: the sensor is detection, and its state is recorded. There is no
// restart: the proxy's silence row is the record, and a quiet restart would hide a kill.
func (s *Server) startGuestSensor(in Init) (state, reason string) {
	dir := cmp.Or(s.SensorDir, SensorDir)
	if _, err := os.Stat(filepath.Join(dir, "tetragon")); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return GuestSensorAbsent, sensorNoImage
		}
		return GuestSensorFailed, sensorStartFailed
	}
	endpoint, reason := guestSensorEndpoint(in.Env["WARDYN_PROXY_URL"])
	if reason != "" {
		return GuestSensorFailed, reason
	}
	run, reason := s.prepareSensorRunDir()
	if reason != "" {
		return GuestSensorFailed, reason
	}
	if err := writeSensorToken(run, in.GuestSensor.Token); err != nil {
		return GuestSensorFailed, sensorDirUnsafe
	}
	started := time.Now()
	sp, err := startSensorProcesses(dir, run, endpoint)
	if err != nil {
		slog.Error("wardyn-guest-agent: the guest sensor did not start", "err", err)
		return GuestSensorFailed, sensorStartFailed
	}
	if reason := sp.probe(run, groundtruth.GuestProbe(in.GuestSensor.Token), started.Add(sensorProbeDeadline), sensorDeliverAfterSeen); reason != "" {
		sp.stop()
		return GuestSensorFailed, reason
	}
	return GuestSensorReady, ""
}

// guestSensorEndpoint is the post URL for the run's proxy, built from the proxy URL's host and nothing else, or
// the reason it is refused. The proxy URL must be a plain http://host:port.
func guestSensorEndpoint(raw string) (endpoint, reason string) {
	if raw == "" {
		return "", sensorNoProxyURL
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" || u.User != nil || u.Hostname() == "" || u.Port() == "" ||
		(u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.Opaque != "" {
		return "", sensorBadProxyURL
	}
	return "http://" + u.Host + "/wardyn/v1/guest-sensor", ""
}

// prepareSensorRunDir makes the sensor's directory a tmpfs of its own under the guest's /run and returns its path, or
// the reason it could not. Every check comes before the mount, and nothing is written when one fails.
func (s *Server) prepareSensorRunDir() (dir, reason string) {
	runDir := cmp.Or(s.RunDir, "/run")
	if !ownDirNotLink(runDir, true) {
		return "", sensorDirUnsafe
	}
	dir = filepath.Join(runDir, sensorRunDirName)
	if _, err := os.Lstat(dir); err == nil {
		// An old one could come from a disk-backed /run carried into a fork or a reboot: refused, and left as evidence.
		if entries, err := os.ReadDir(dir); err != nil || len(entries) > 0 || !ownDirNotLink(dir, false) {
			return "", sensorDirUnsafe
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", sensorDirUnsafe
	} else if err := os.Mkdir(dir, 0o700); err != nil {
		return "", sensorDirUnsafe
	}
	if s.MountSensorTmpfs == nil {
		return "", sensorStartFailed
	}
	if err := s.MountSensorTmpfs(dir); err != nil {
		return "", sensorDirUnsafe
	}
	var st unix.Statfs_t
	if s.Statfs == nil || s.Statfs(dir, &st) != nil || int64(st.Type) != unix.TMPFS_MAGIC {
		return "", sensorDirUnsafe
	}
	return dir, ""
}

// ownDirNotLink reports whether path is a directory, not a symbolic link, owned by the guest agent's own uid (0 in a
// guest), and, when noGroupWrite, not writable by group or others.
func ownDirNotLink(path string, noGroupWrite bool) bool {
	fi, err := os.Lstat(path)
	if err != nil || !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
		return false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == os.Geteuid() && (!noGroupWrite || fi.Mode().Perm()&0o022 == 0)
}

// writeSensorToken writes the token as dir/token, 0400 and created exclusively: a file already there is refused.
func writeSensorToken(dir, token string) error {
	f, err := os.OpenFile(filepath.Join(dir, "token"), os.O_WRONLY|os.O_CREATE|os.O_EXCL|unix.O_NOFOLLOW, 0o400)
	if err != nil {
		return err
	}
	if _, err := f.WriteString(token); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// setOOMScoreAdj protects pid from the OOM killer. A variable so a test can run without the privilege.
var setOOMScoreAdj = func(pid int) error {
	return os.WriteFile("/proc/"+strconv.Itoa(pid)+"/oom_score_adj", []byte("-1000"), 0o644)
}

// sensorProcs are the two processes of the sensor: Tetragon and the ingest that tails its export. Both are started
// before either is watched, so a watcher never reads a sibling that is still starting, and each child is waited on
// exactly once: by its watcher, or by abortStart when the start fails.
type sensorProcs struct {
	cmds       [2]*exec.Cmd
	exited     chan struct{} // closed once, when either exits
	exitedOnce sync.Once
	watchers   sync.WaitGroup // the watchers still running; a test waits on it
	stopping   atomic.Bool    // a deliberate stop is not logged as the sensor stopping
}

// startSensorProcesses starts Tetragon, then the ingest, both as root with the guest journal for their output, sets
// each one's OOM score to -1000 (otherwise the agent could make the OOM killer stop the sensor without any
// privilege) and supervises them. A failure kills and reaps whatever started, before any watcher exists.
func startSensorProcesses(dir, run, endpoint string) (*sensorProcs, error) {
	tetragon := exec.Command(filepath.Join(dir, "tetragon"), "--bpf-lib", filepath.Join(dir, "bpf")+"/",
		"--tracing-policy-dir", filepath.Join(dir, "policies"),
		"--export-filename", filepath.Join(run, "export.log"), "--export-file-max-size-mb", "10", "--export-file-max-backups", "1",
		"--server-address", "", "--health-server-address", "")
	// The token never goes on an argv, because /proc/<pid>/cmdline is world-readable.
	ingest := exec.Command(filepath.Join(dir, "wardyn-tetragon-ingest"), "-source", "guest", "-export", filepath.Join(run, "export.log"),
		"-guest-endpoint", endpoint, "-guest-ready-file", filepath.Join(run, "delivered"))
	ingest.Env = []string{"WARDYN_GROUNDTRUTH_TOKEN_FILE=" + filepath.Join(run, "token")}
	sp := &sensorProcs{cmds: [2]*exec.Cmd{tetragon, ingest}, exited: make(chan struct{})}
	for i, c := range sp.cmds {
		c.Stdout, c.Stderr = os.Stdout, os.Stderr
		c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := c.Start(); err != nil {
			sp.abortStart(i)
			return nil, fmt.Errorf("start %s: %w", filepath.Base(c.Path), err)
		}
		if err := setOOMScoreAdj(c.Process.Pid); err != nil {
			sp.abortStart(i + 1)
			return nil, fmt.Errorf("protect %s from the OOM killer: %w", filepath.Base(c.Path), err)
		}
	}
	sp.watchers.Add(len(sp.cmds))
	for i := range sp.cmds {
		go sp.watch(i)
	}
	return sp, nil
}

// abortStart kills and reaps the first n commands, which started but have no watcher.
func (sp *sensorProcs) abortStart(n int) {
	for _, c := range sp.cmds[:n] {
		_ = c.Process.Kill()
		_ = c.Wait()
	}
}

// watch waits on process i. When it exits it kills the other and logs it, so a stopped sensor is never quiet in the
// guest journal. A deliberate stop is not logged.
func (sp *sensorProcs) watch(i int) {
	defer sp.watchers.Done()
	err := sp.cmds[i].Wait()
	if !sp.stopping.Load() {
		slog.Error("wardyn-guest-agent: the guest sensor stopped", "process", filepath.Base(sp.cmds[i].Path), "exit", fmt.Sprint(err))
	}
	sp.stop()
	sp.exitedOnce.Do(func() { close(sp.exited) })
}

// stop kills both processes. It only signals: each watcher reaps its own. It is safe from either watcher, from the
// probe, and more than once.
func (sp *sensorProcs) stop() {
	sp.stopping.Store(true)
	for _, c := range sp.cmds {
		_ = c.Process.Kill()
	}
}

// probe drives the token-bound probe until the ingest says Wardyn committed it (the delivered file). The probe has
// until seenBy to reach Tetragon's export, and once it has, delivery has deliver from that moment, or until seenBy if
// that is later. It answers "" for delivered, else probe_not_seen when the export lacks the probe and not_delivered
// when the export has it.
func (sp *sensorProcs) probe(run, probe string, seenBy time.Time, deliver time.Duration) string {
	return probeUntil(context.Background(), run, probe, seenBy, deliver, sp.exited, func(ctx context.Context) {
		_ = exec.CommandContext(ctx, "/bin/sh", "-c", ": "+probe).Run()
	})
}

// probeUntil execs the probe as root through runProbe, at most once a second and only until Tetragon's export holds
// it: Tetragon may not have attached when the first exec ran, so a missed exec is repeated, and a seen one never is,
// so the control audit gets no duplicate. The wait has two budgets in one loop. Until the export holds the probe it
// ends at seenBy, and a probe still running then is cancelled (exec.CommandContext kills and reaps it). The loop that
// finds the probe in the export moves the end to the later of seenBy and now+deliver, so a probe seen late still
// gets its delivery window, but never past seenBy+deliver: a stall that delays the look cannot start a fresh wait
// beyond that bound. ctx and the sensor's exit (exited) end the wait at once. Once the export has held the
// probe, the answer is never probe_not_seen, even if the export has since rotated. It returns as probe does.
func probeUntil(ctx context.Context, run, probe string, seenBy time.Time, deliver time.Duration, exited <-chan struct{}, runProbe func(context.Context)) string {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		select {
		case <-exited:
			cancel()
		case <-ctx.Done():
		}
	}()
	probeCtx, probeCancel := context.WithDeadline(ctx, seenBy)
	defer probeCancel()
	deadline, latest := seenBy, seenBy.Add(deliver)
	var lastExec time.Time
	seen := false
	for ctx.Err() == nil {
		if _, err := os.Stat(filepath.Join(run, "delivered")); err == nil {
			return ""
		}
		if !seen && exportHolds(run, probe) {
			seen = true
			// Never past latest, so a stall that delays this look cannot start a fresh window beyond it.
			if deadline = time.Now().Add(deliver); deadline.Before(seenBy) {
				deadline = seenBy
			}
			if deadline.After(latest) {
				deadline = latest
			}
		}
		left := time.Until(deadline)
		if left <= 0 {
			break
		}
		if !seen && time.Since(lastExec) >= sensorProbeEvery {
			runProbe(probeCtx)
			lastExec = time.Now()
			continue // look again at once: the exec may have been seen and the sensor may have exited
		}
		select {
		case <-ctx.Done():
		case <-time.After(min(sensorProbePoll, left)):
		}
	}
	if _, err := os.Stat(filepath.Join(run, "delivered")); err == nil {
		return ""
	}
	if seen || exportHolds(run, probe) {
		return sensorNotDelivered
	}
	return sensorProbeNotSeen
}

// exportHolds reports whether Tetragon's export holds the probe.
func exportHolds(run, probe string) bool {
	b, err := os.ReadFile(filepath.Join(run, "export.log"))
	return err == nil && bytes.Contains(b, []byte(probe))
}
