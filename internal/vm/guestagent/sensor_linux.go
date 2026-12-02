// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package guestagent

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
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
	sensorTmpfsOptions  = "mode=0700,uid=0,gid=0,size=32m"
)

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
	sp, err := startSensorProcesses(dir, run, endpoint)
	if err != nil {
		slog.Error("wardyn-guest-agent: the guest sensor did not start", "err", err)
		return GuestSensorFailed, sensorStartFailed
	}
	if reason := sp.probe(run, groundtruth.GuestProbe(in.GuestSensor.Token)); reason != "" {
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

// sensorProcs are the two processes of the sensor: Tetragon and the ingest that tails its export.
type sensorProcs struct {
	cmds     [2]*exec.Cmd
	exited   chan struct{} // closed when either exits
	stopping atomic.Bool   // a deliberate stop is not logged as the sensor stopping
}

// startSensorProcesses starts Tetragon, then the ingest, both as root with the guest journal for their output, sets
// each one's OOM score to -1000 (otherwise the agent could make the OOM killer stop the sensor without any
// privilege) and supervises them.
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
			sp.stop()
			return nil, fmt.Errorf("start %s: %w", filepath.Base(c.Path), err)
		}
		if err := os.WriteFile("/proc/"+strconv.Itoa(c.Process.Pid)+"/oom_score_adj", []byte("-1000"), 0o644); err != nil {
			sp.stop()
			return nil, fmt.Errorf("protect %s from the OOM killer: %w", filepath.Base(c.Path), err)
		}
		go sp.watch(i)
	}
	return sp, nil
}

// watch waits on process i. When it exits it kills the other and logs it, so a stopped sensor is never quiet in the
// guest journal. A deliberate stop is not logged.
func (sp *sensorProcs) watch(i int) {
	err := sp.cmds[i].Wait()
	if !sp.stopping.Load() {
		slog.Error("wardyn-guest-agent: the guest sensor stopped", "process", filepath.Base(sp.cmds[i].Path), "exit", fmt.Sprint(err))
	}
	sp.stop()
	select {
	case <-sp.exited:
	default:
		close(sp.exited)
	}
}

// stop kills both processes. It is safe to call from either watcher and more than once.
func (sp *sensorProcs) stop() {
	sp.stopping.Store(true)
	for _, c := range sp.cmds {
		if c != nil && c.Process != nil {
			_ = c.Process.Kill()
		}
	}
}

// probe execs the token-bound probe as root, then waits for the ingest to say Wardyn committed it (the delivered
// file), up to sensorProbeDeadline. It answers "" for delivered, else probe_not_seen when the export lacks the
// probe and not_delivered when the export has it.
func (sp *sensorProcs) probe(run, probe string) string {
	_ = exec.Command("/bin/sh", "-c", ": "+probe).Run()
	deadline := time.Now().Add(sensorProbeDeadline)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(filepath.Join(run, "delivered")); err == nil {
			return ""
		}
		select {
		case <-sp.exited:
			return probeReason(run, probe)
		case <-time.After(sensorProbePoll):
		}
	}
	return probeReason(run, probe)
}

func probeReason(run, probe string) string {
	if b, err := os.ReadFile(filepath.Join(run, "export.log")); err == nil && bytes.Contains(b, []byte(probe)) {
		return sensorNotDelivered
	}
	return sensorProbeNotSeen
}
