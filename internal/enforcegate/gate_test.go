// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package enforcegate

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// gateTestToggle names a file whose presence stands in for the policy enforcing, in a re-run of this test binary.
const gateTestToggle = "WARDYN_ENFORCE_TEST_TOGGLE"

// gateTestPID1 keeps the gate's PID 1 requirement on in a re-run, which gateCmd sets for a run in a PID namespace.
const gateTestPID1 = "WARDYN_ENFORCE_TEST_PID1"

func TestMain(m *testing.M) {
	if toggle := os.Getenv(gateTestToggle); toggle != "" {
		probe = func(string) bool { _, err := os.Stat(toggle); return err == nil }
		requirePID1 = os.Getenv(gateTestPID1) == "1"
		os.Exit(Main(os.Args[1:], os.Stderr))
	}
	os.Exit(m.Run())
}

// gateCmd is this test binary run as wardyn-enforce, enforcing while toggle exists; under pidns it is PID 1 of a new
// PID namespace, as in the agent's container.
func gateCmd(t *testing.T, toggle string, pidns bool, args ...string) *exec.Cmd {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	argv := append([]string{self}, args...)
	if pidns {
		if err := exec.Command("unshare", "-rpf", "--mount-proc", "true").Run(); err != nil {
			t.Skipf("no unprivileged PID namespace here: %v", err)
		}
		argv = append([]string{"unshare", "-rpf", "--mount-proc"}, argv...)
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = append(os.Environ(), gateTestToggle+"="+toggle)
	if pidns {
		cmd.Env = append(cmd.Env, gateTestPID1+"=1")
	}
	return cmd
}

func enforcing(t *testing.T) string {
	t.Helper()
	toggle := filepath.Join(t.TempDir(), "enforcing")
	if err := os.WriteFile(toggle, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	return toggle
}

func exitCode(err error) int {
	if ee, ok := err.(*exec.ExitError); ok {
		return ee.ExitCode()
	}
	if err != nil {
		return -1
	}
	return 0
}

// The real probe: a sentinel that runs, one that is missing, and one that is not executable are none of them denied.
func TestDenied_OnlyEPERM(t *testing.T) {
	dir := t.TempDir()
	runs, noexec := filepath.Join(dir, "runs"), filepath.Join(dir, "noexec")
	if err := os.WriteFile(runs, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(noexec, []byte("#!/bin/sh\nexit 0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{runs, noexec, filepath.Join(dir, "missing")} {
		if Denied(p) {
			t.Errorf("%s reported denied", filepath.Base(p))
		}
	}
}

// A sentinel the exec starts is not a denial at once, even one that never exits, and it is killed: its verdict never
// waits on what the workload image's interpreter does.
func TestDenied_AnExecThatStartsIsAVerdictAtOnce(t *testing.T) {
	dir := t.TempDir()
	marker, hang := filepath.Join(dir, "ran-on"), filepath.Join(dir, "hang")
	if err := os.WriteFile(hang, []byte("#!/bin/sh\nsleep 1\ntouch "+marker+"\nexec sleep 600\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if Denied(hang) {
		t.Fatal("a sentinel that runs reported denied")
	}
	if d := time.Since(start); d > 500*time.Millisecond {
		t.Errorf("the verdict took %s, want it at once", d)
	}
	time.Sleep(2 * time.Second)
	if _, err := os.Stat(marker); err == nil {
		t.Error("the started sentinel was not killed")
	}
}

func TestMain_UsageCheckAndInstall(t *testing.T) {
	for _, args := range [][]string{nil, {"nope", "-sentinel", "s"}, {"check"}, {"gate", "-sentinel", "s"}, {"check", "-sentinel", "s", "extra"}} {
		if code := Main(args, &bytes.Buffer{}); code != ExitUsage {
			t.Errorf("%q: exit %d, want %d", args, code, ExitUsage)
		}
	}
	dir := t.TempDir()
	if err := exitCode(gateCmd(t, enforcing(t), false, "check", "-sentinel", "s", "-install", dir).Run()); err != ExitAttached {
		t.Fatalf("check while enforcing: exit %d", err)
	}
	if fi, err := os.Stat(filepath.Join(dir, BinaryName)); err != nil || fi.Mode().Perm() != 0o555 {
		t.Fatalf("installed gate: %v, %v", fi, err)
	}
	if code := exitCode(gateCmd(t, filepath.Join(dir, "absent"), false, "check", "-sentinel", "s", "-wait", "1s").Run()); code != ExitNotAttached {
		t.Errorf("check never enforcing: exit %d, want %d", code, ExitNotAttached)
	}
	if code := exitCode(gateCmd(t, filepath.Join(dir, "absent"), false, "gate", "-sentinel", "s", "-wait", "1s", "--", "touch", filepath.Join(dir, "ran")).Run()); code != ExitNotAttached {
		t.Errorf("gate never enforcing: exit %d, want %d", code, ExitNotAttached)
	}
	if _, err := os.Stat(filepath.Join(dir, "ran")); err == nil {
		t.Error("the agent ran although the policy never took effect")
	}
}

// The agent's status, stdin and signal dispositions pass through the gate; its own 99 is reported as 1.
func TestGate_AgentPassThrough(t *testing.T) {
	toggle := enforcing(t)
	gate := func(line string) *exec.Cmd {
		return gateCmd(t, toggle, false, "gate", "-sentinel", "s", "--", "sh", "-c", line)
	}
	for line, want := range map[string]int{"exit 0": 0, "exit 7": 7, "exit 99": ExitFailed, "kill -TERM $$": 128 + 15} {
		if code := exitCode(gate(line).Run()); code != want {
			t.Errorf("%q: exit %d, want %d", line, code, want)
		}
	}
	cmd := gate("cat")
	cmd.Stdin = strings.NewReader("agent-input")
	if out, err := cmd.Output(); err != nil || string(out) != "agent-input" {
		t.Errorf("stdin: %q, %v", out, err)
	}
	out, err := gate("grep SigIgn /proc/self/status").Output()
	if err != nil {
		t.Fatal(err)
	}
	mask, err := strconv.ParseUint(strings.TrimSpace(strings.TrimPrefix(string(out), "SigIgn:")), 16, 64)
	if err != nil || mask&0b110 != 0 {
		t.Errorf("the agent starts with INT or QUIT ignored: %q", out)
	}
	// The agent outlives INT (a no-op trap), so TERM always finds the gate still running: had sh died of INT, the
	// gate could be exiting, its handlers stopped, when TERM came, and TERM would end the gate itself.
	cmd = gate("trap : INT; trap 'exit 42' TERM; echo up; while :; do sleep 0.1; done")
	stdout, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 3)
	_, _ = stdout.Read(buf)
	_ = cmd.Process.Signal(os.Interrupt) // a forwarded signal other than TERM leaves the trap alone
	time.Sleep(200 * time.Millisecond)
	_ = cmd.Process.Signal(syscall.SIGTERM)
	if code := exitCode(cmd.Wait()); code != 42 {
		t.Errorf("forwarded signals: exit %d, want the agent's own 42", code)
	}
}

// The agent cannot trace the gate: the kernel refuses a process of the gate's user its memory and environment, by the
// check a ptrace attach makes. The agent itself stays readable to its own user.
func TestGate_TheAgentCannotTraceIt(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root holds CAP_SYS_PTRACE")
	}
	line := "cat /proc/self/environ >/dev/null || exit 3; cat /proc/$PPID/environ >/dev/null 2>&1 && exit 4; exit 0"
	if code := exitCode(gateCmd(t, enforcing(t), false, "gate", "-sentinel", "s", "--", "sh", "-c", line).Run()); code != 0 {
		t.Errorf("exit %d, want 0 (3: the agent is not readable to itself, 4: the gate is readable to the agent)", code)
	}
}

// Loss: the policy stopping kills the agent and exits ExitLost within an interval or two.
func TestGate_LossStopsTheAgent(t *testing.T) {
	toggle := enforcing(t)
	cmd := gateCmd(t, toggle, false, "gate", "-sentinel", "s", "-every", "500ms", "--", "sh", "-c", "echo up; exec sleep 60")
	stdout, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 3)
	_, _ = stdout.Read(buf)
	start := time.Now()
	_ = os.Remove(toggle)
	if code := exitCode(cmd.Wait()); code != ExitLost || time.Since(start) > 5*time.Second {
		t.Errorf("loss: exit %d after %s, want %d within 5s", code, time.Since(start), ExitLost)
	}
}

// As PID 1 of a PID namespace, as in the agent's container: an agent that tries to kill or stop the gate, and kills
// every other process it can see, still ends at a loss; and the agent's descendants end with the gate.
func TestGate_PID1(t *testing.T) {
	toggle := enforcing(t)
	attack := `kill -KILL 1; kill -STOP 1; for p in /proc/[0-9]*; do q=${p#/proc/}; [ "$q" = $$ ] || [ "$q" = 1 ] || kill -KILL "$q" 2>/dev/null; done; echo up; exec sleep 60`
	cmd := gateCmd(t, toggle, true, "gate", "-sentinel", "s", "-every", "500ms", "--", "sh", "-c", attack)
	stdout, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 3)
	if _, err := stdout.Read(buf); err != nil || string(buf) != "up\n" {
		t.Fatalf("the agent did not start: %q %v", buf, err)
	}
	time.Sleep(time.Second) // the gate survived the attack and still checks
	_ = os.Remove(toggle)
	if code := exitCode(cmd.Wait()); code != ExitLost {
		t.Errorf("after the attack and a loss: exit %d, want %d", code, ExitLost)
	}

	// A descendant holding stdout open would keep Wait blocked if it outlived the gate.
	cmd = gateCmd(t, enforcing(t), true, "gate", "-sentinel", "s", "--", "sh", "-c", "sleep 60 & sh -c 'sleep 60' & exit 0")
	var out bytes.Buffer
	cmd.Stdout = &out
	start := time.Now()
	if code := exitCode(cmd.Run()); code != 0 || time.Since(start) > 10*time.Second {
		t.Errorf("descendants: exit %d after %s, want 0 at once", code, time.Since(start))
	}
}

// A gate that is not PID 1 of its namespace, where the agent could kill it, refuses before the agent starts.
func TestGate_RefusedUnlessPID1(t *testing.T) {
	dir := t.TempDir()
	cmd := gateCmd(t, enforcing(t), false, "gate", "-sentinel", "s", "--", "touch", filepath.Join(dir, "ran"))
	cmd.Env = append(cmd.Env, gateTestPID1+"=1")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if code := exitCode(cmd.Run()); code != ExitNotAttached || !strings.Contains(stderr.String(), "not PID 1") {
		t.Errorf("exit %d (%q), want %d", code, stderr.String(), ExitNotAttached)
	}
	if _, err := os.Stat(filepath.Join(dir, "ran")); err == nil {
		t.Error("the agent ran under a gate that is not PID 1")
	}
}
