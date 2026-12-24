// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build linux

// Package enforcegate is kernel.enforce's verifier inside a run's agent pod. It is Wardyn's own static binary
// (cmd/wardyn-enforce, shipped in the wardyn-proxy image), so no part of the check runs on the run's image or its
// shell, and every verdict is an exit code, never parsed text.
//
// The run's Tetragon policy denies the exec of a sentinel file with EPERM. An exec that fails with EPERM is the
// policy enforcing in this container; a sentinel that runs, or an exec that fails any other way, is not.
package enforcegate

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"syscall"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/nodump"
)

// Denied reports whether an exec of sentinel is refused with EPERM. The verdict is the exec's own: an exec that
// starts is not a denial, whatever the started process then does, so it is killed at once (it is this process's
// unreaped child, so its pid is not yet anyone else's) and reaped off this path, never waited on here.
func Denied(sentinel string) bool {
	pid, err := syscall.ForkExec(sentinel, []string{sentinel}, &syscall.ProcAttr{Env: []string{}})
	if err != nil {
		return errors.Is(err, syscall.EPERM)
	}
	_ = syscall.Kill(pid, syscall.SIGKILL)
	go func() {
		var ws syscall.WaitStatus
		for {
			if _, err := syscall.Wait4(pid, &ws, 0, nil); !errors.Is(err, syscall.EINTR) {
				return
			}
		}
	}()
	return false
}

// probe is Denied; the package's tests stand in for Tetragon here.
var probe = Denied

// awaitAttach tries the sentinel every second until it is denied or wait has passed. A new container joins the
// policy when Tetragon sees it, so the first tries of a container may run.
func awaitAttach(sentinel string, wait time.Duration) bool {
	deadline := time.Now().Add(wait)
	for {
		if probe(sentinel) {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(time.Second)
	}
}

// Main runs one mode and answers its exit code:
//
//	check -sentinel P [-install DIR] [-wait D]          the pod's first init container: the policy is enforcing
//	                                                    here; DIR gets a copy of this binary for gate
//	gate -sentinel P [-wait D] [-every D] -- argv...    PID 1 of the agent's container: the policy is enforcing
//	                                                    here, then argv runs as its child, watched every D
func Main(args []string, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, "usage: wardyn-enforce check|gate -sentinel PATH ...")
		return ExitUsage
	}
	fs := flag.NewFlagSet(args[0], flag.ContinueOnError)
	fs.SetOutput(stderr)
	sentinel := fs.String("sentinel", "", "the file the run's policy denies")
	install := fs.String("install", "", "check: the directory to copy this binary to")
	wait := fs.Duration("wait", 120*time.Second, "how long the policy may take to reach this container")
	every := fs.Duration("every", 2*time.Second, "gate: how often the policy is checked while the agent runs")
	if err := fs.Parse(args[1:]); err != nil || *sentinel == "" || *every <= 0 {
		return ExitUsage
	}
	if runtime.GOARCH != QualifiedArch {
		fmt.Fprintf(stderr, "wardyn: kernel.enforce: %s is not qualified (only %s); the run is refused\n", runtime.GOARCH, QualifiedArch)
		return ExitNotAttached
	}
	switch args[0] {
	case "check":
		if fs.NArg() != 0 {
			return ExitUsage
		}
		return check(*sentinel, *install, *wait, stderr)
	case "gate":
		if fs.NArg() == 0 {
			return ExitUsage
		}
		return Gate(*sentinel, *wait, *every, fs.Args(), stderr)
	}
	return ExitUsage
}

func notAttached(stderr io.Writer, wait time.Duration) int {
	fmt.Fprintf(stderr, "wardyn: kernel.enforce: the run's Tetragon policy did not take effect in this container within %s "+
		"(Tetragon absent, the policy not loaded, or a kernel without fmod_ret on security_ hooks); the run is refused\n", wait)
	return ExitNotAttached
}

func check(sentinel, install string, wait time.Duration, stderr io.Writer) int {
	if !awaitAttach(sentinel, wait) {
		return notAttached(stderr, wait)
	}
	if install != "" {
		if err := installSelf(filepath.Join(install, BinaryName)); err != nil {
			fmt.Fprintf(stderr, "wardyn: kernel.enforce: install the gate: %v\n", err)
			return ExitFailed
		}
	}
	fmt.Fprintln(stderr, "wardyn: kernel.enforce: the policy is enforcing in this pod")
	return ExitAttached
}

func installSelf(dst string) error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	b, err := os.ReadFile(self)
	if err != nil {
		return err
	}
	return os.WriteFile(dst, b, 0o555)
}

// requirePID1 refuses a gate that is not PID 1 of its PID namespace, where the agent could kill or stop it. Only
// this package's tests run the gate elsewhere.
var requirePID1 = true

// forwarded are the signals gate passes to the agent. As PID 1 it is sent nothing it has no handler for; a signal the
// Go runtime handles by crashing (SIGSEGV and its kind) ends the gate with exit 2, and the container with it, which
// fails closed.
var forwarded = []os.Signal{syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP, syscall.SIGQUIT, syscall.SIGUSR1, syscall.SIGUSR2, syscall.SIGWINCH}

// Gate checks the policy is enforcing in this container, then runs argv as its child with this process's stdin,
// stdout, stderr and environment, and default signal dispositions. It stays the parent: as PID 1 of the agent's
// container, KILL and STOP from there never reach it, and its exit ends every process left in the container. It is
// non-dumpable, so no process of its user without CAP_SYS_PTRACE can trace it, whatever the node's ptrace_scope. It reaps
// every orphan, passes forwarded signals on, and every interval checks the policy. The agent ending ends it with the
// agent's status (ExitLost reported as 1, a signal as 128 plus its number); a check that fails kills the agent and
// exits ExitLost. The runner, seeing ExitLost, deletes the pod.
func Gate(sentinel string, wait, every time.Duration, argv []string, stderr io.Writer) int {
	if requirePID1 && os.Getpid() != 1 {
		fmt.Fprintf(stderr, "wardyn: kernel.enforce: the gate is pid %d, not PID 1 of the agent's container, so the agent could stop it; the run is refused\n", os.Getpid())
		return ExitNotAttached
	}
	if err := nodump.DenyTrace(); err != nil {
		fmt.Fprintf(stderr, "wardyn: kernel.enforce: keep the agent from tracing the gate: %v; the run is refused\n", err)
		return ExitFailed
	}
	if !awaitAttach(sentinel, wait) {
		return notAttached(stderr, wait)
	}
	path, err := exec.LookPath(argv[0])
	if err != nil {
		fmt.Fprintf(stderr, "wardyn: kernel.enforce: %v\n", err)
		return 127
	}
	sigs := make(chan os.Signal, 32)
	signal.Notify(sigs, append([]os.Signal{syscall.SIGCHLD}, forwarded...)...)
	defer signal.Stop(sigs)
	proc, err := os.StartProcess(path, argv, &os.ProcAttr{Env: os.Environ(), Files: []*os.File{os.Stdin, os.Stdout, os.Stderr}})
	if err != nil {
		fmt.Fprintf(stderr, "wardyn: kernel.enforce: start the agent: %v\n", err)
		return 126
	}
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		select {
		case s := <-sigs:
			if s != syscall.SIGCHLD {
				_ = proc.Signal(s)
				continue
			}
		case <-tick.C:
			if code, done := reap(proc.Pid, stderr); done {
				return code
			}
			if !probe(sentinel) {
				fmt.Fprintln(stderr, "wardyn: kernel.enforce: the run's Tetragon policy stopped taking effect; the run is stopped")
				_ = proc.Kill()
				return ExitLost
			}
			continue
		}
		if code, done := reap(proc.Pid, stderr); done {
			return code
		}
	}
}

// reap collects every exited child without blocking, and answers the agent's status once it is among them. An
// agent ended by a signal is said on stderr, so its container's log tells that from the gate itself ending.
func reap(agent int, stderr io.Writer) (int, bool) {
	for {
		var ws syscall.WaitStatus
		pid, err := syscall.Wait4(-1, &ws, syscall.WNOHANG, nil)
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		if err != nil || pid <= 0 {
			return 0, false
		}
		if pid != agent {
			continue
		}
		switch {
		case ws.Signaled():
			fmt.Fprintf(stderr, "wardyn: kernel.enforce: the agent was ended by signal %d\n", int(ws.Signal()))
			return 128 + int(ws.Signal()), true
		case ws.ExitStatus() == ExitLost:
			return ExitFailed, true
		default:
			return ws.ExitStatus(), true
		}
	}
}
