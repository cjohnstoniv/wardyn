// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Command wardyn-rec is Wardyn's per-workspace PTY session recorder. It runs
// INSIDE the agent container as a thin wrapper around the agent process.
//
// License hygiene: asciinema is GPL. wardyn-rec only ever *execs* it as a
// subprocess (never linked), so Wardyn stays Apache-2.0. When asciinema is not
// present on PATH, wardyn-rec falls back to piping combined output to a plain
// .log file so a recording always exists.
//
// Delivery modes (after the recording is captured):
//
//  1. -out-dir <path>    Copy the finished cast file into path/<run-id>.cast
//     (or .log for the fallback). This is the shared-volume
//     path used in compose/kind deployments.
//  2. -upload-url <url>  HTTP PUT the cast to <url> with a Bearer token from
//     -run-token (or WARDYN_RUN_TOKEN env). Used when the
//     control plane is reachable from the agent container.
//     An asciinema cast goes up in parts while it records
//     (tail.go); a .log goes up in one request at exit.
//
// -upload-url takes precedence: given both, wardyn-rec ignores -out-dir and
// says so. The control plane's launcher (RecorderArgv,
// internal/runner/sandbox.go) never passes both: when an upload URL is offered
// it suppresses -out-dir, so no unmasked cast reaches a path the API serves;
// -out-dir is only the fallback when no upload URL exists. If neither is set
// the recording is left in -cast-dir (the original behavior).
//
// Usage:
//
//	wardyn-rec -cast-dir /var/log/wardyn -run <uuid> [options] -- <agent argv...>
package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/recording"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// uploadDialTimeout/uploadClientTimeout bound how long a finished task can be
// held hostage by a recording upload that will never complete (e.g. the
// control plane is unreachable from the run's proxy pod on Kubernetes). Vars,
// not consts, purely so a test can shrink them instead of taking the full 20s
// to exercise the bound. Previously a bare http.Client{Timeout: 60s} riding
// http.DefaultTransport's default (DefaultTransport's 30s dial-connect) dialer — a hang the
// dialer itself never caught could hold a completed task's exit for a full
// minute, longer than the site-config probe's own wait budget
// (siteConfigProbeWaitTimeout, internal/api/site_config_probe.go). A cast is
// small and the proxy hop is local, so 5s to dial / 20s total is generous,
// not tight. A long run's tail part is not small (up to 32 MiB), so each PUT
// also gets its body's time at uploadMinBytesPerSec (uploadTimeout): a small
// cast still has 20s, and a full part about two and a half minutes.
var (
	uploadDialTimeout   = 5 * time.Second
	uploadClientTimeout = 20 * time.Second
)

// uploadMinBytesPerSec is the slowest proxy-to-control-plane path an upload
// is given time for (2 Mbit/s). Below it a full part times out on every
// attempt and the tail stalls on it.
const uploadMinBytesPerSec = 256 << 10

// uploadTimeout is one PUT's deadline for an n-byte body.
func uploadTimeout(n int) time.Duration {
	return uploadClientTimeout + time.Duration(n)*time.Second/uploadMinBytesPerSec
}

// errReported is a failure run has already written to stderr, so main exits without printing it again.
var errReported = errors.New("reported")

func main() { exit(run(os.Args[1:])) }

// exit ends the process on run's error with status 1, saying the error on stderr best effort unless run already has:
// a stderr nobody reads cannot keep the status from its caller. It returns on nil, and the process ends with 0.
func exit(err error) {
	if err == nil {
		return
	}
	if !errors.Is(err, errReported) {
		warnBestEffort("wardyn-rec: " + err.Error())
	}
	os.Exit(1)
}

func run(args []string) error {
	fs := flag.NewFlagSet("wardyn-rec", flag.ContinueOnError)
	// The parser's diagnostic and usage text are collected, then said on stderr best effort, as every other
	// diagnostic is: a stderr nobody reads cannot hold a recorder that was given a bad argument or -help.
	var usage bytes.Buffer
	fs.SetOutput(&usage)
	castDir := fs.String("cast-dir", "/var/log/wardyn", "directory for in-progress recordings")
	runID := fs.String("run", "", "run id (required)")
	// asciinemaBin lets tests point at a stub; defaults to PATH lookup.
	asciinemaBin := fs.String("asciinema", "asciinema", "asciinema binary name (PATH lookup)")
	// Delivery flags.
	outDir := fs.String("out-dir", "", "copy finished recording into this shared-volume directory")
	uploadURL := fs.String("upload-url", "", "PUT finished cast to this URL (control-plane endpoint)")
	// EMPTY default + write-through, never a default seeded from the env
	// (F157, the same rule cliutil.FlagEnv states at length): flag captures the
	// default it is handed as Flag.DefValue and PrintDefaults renders it as
	// `(default "…")` on -help AND on every parse error, so seeding it here put
	// the live run token on stderr. This FlagSet is private (ContinueOnError,
	// not flag.CommandLine), which is why it cannot simply call FlagEnv.
	runToken := fs.String("run-token", "", "bearer token for -upload-url auth (env: WARDYN_RUN_TOKEN)")
	if v := os.Getenv("WARDYN_RUN_TOKEN"); v != "" {
		*runToken = v
	}
	contract := fs.Bool("contract", false, "print the image contract line and exit (a pre-wrapped image's registration check)")
	// A wardyn-rec older than this flag refuses it and runs nothing, so a recording-only run never starts on a recorder
	// that would pass its output through.
	recordingOnly := fs.Bool("recording-only", false, "keep the agent's terminal output in the recording alone: none of it reaches stdout or stderr, whatever "+types.RecorderStdoutEnv+" asks")

	if err := fs.Parse(args); err != nil {
		if usage.Len() > 0 {
			warnBestEffort(strings.TrimSuffix(usage.String(), "\n"))
		}
		return err
	}
	if *contract {
		_, err := fmt.Println(types.ImageContractLine)
		return err
	}

	agentArgv := fs.Args()
	if len(agentArgv) == 0 {
		return fmt.Errorf("no agent argv after flags (use: wardyn-rec [flags] -- <argv>)")
	}
	if *runID == "" {
		return fmt.Errorf("-run is required")
	}
	if *uploadURL != "" && *outDir != "" {
		// -upload-url takes precedence (package doc): the out-dir copy is unmasked, so it is never made beside the
		// masked upload, whoever built this argv.
		warnBestEffort("wardyn-rec: -out-dir is ignored when -upload-url is set; the recording goes up masked and is not copied unmasked")
		*outDir = ""
	}
	if err := os.MkdirAll(*castDir, 0o750); err != nil {
		return fmt.Errorf("create cast dir: %w", err)
	}

	// Read once and removed from the environment, so the agent and a wardyn-rec it starts do not inherit the request.
	copyOut := takeStdoutAsk() && !*recordingOnly
	// The frame of the terminal copy: on the plain-log path only, where this process copies the agent's output to its
	// own stdout and stderr itself and that copy can drop output (types.RecorderTerminalEnv).
	frame := takeTerminalAsk() && !copyOut && !*recordingOnly
	// A stdout whose reader has gone makes a write fail with EPIPE instead of killing wardyn-rec with SIGPIPE, so a
	// lost log consumer ends only its copy, never the task, its recording or the delivery: in every mode, as the recorder
	// writes stdout and stderr itself in all of them.
	catchSIGPIPE()

	// Determine recording mode and output path.
	if path, err := exec.LookPath(*asciinemaBin); err == nil {
		// asciinema path: asciinema runs as a child, never exec'd in this
		// process's place, so the cast can be delivered afterwards and the
		// agent's own exit code (the sidecar runAsciinema reads) is the one
		// this process exits with — asciinema's own is 0 whatever the agent
		// returned, even when there is nothing to deliver.
		cast := castFile(*castDir, *runID)
		if err := removeStaleRecording(cast); err != nil {
			return err
		}
		// In copy mode asciinema's own stdout is the null device, so nothing it writes can double the copy. The copy
		// writes its marker line before the uploader starts (startStdoutCopy waits for it, within a bound), so no other
		// line of this process can land ahead of it.
		recStdout, finishCopy := io.Writer(os.Stdout), func() {}
		if *recordingOnly {
			recStdout = nil // the null device: asciinema writes the output it records to a terminal stdout
		}
		if copyOut {
			recStdout, finishCopy = nil, startStdoutCopy(cast, os.Stdout)
		}
		var upload func() error
		if *uploadURL != "" {
			upload = startTailUploader(cast, *uploadURL, *runToken).finish
		}
		exitCode, err := runAsciinema(path, cast, agentArgv, recStdout)
		if err != nil {
			// Reported before finishCopy, so it is written ahead of any closing line, best effort: one stderr has not
			// taken within diagWait may still land after that line, and a reader then takes the output as incomplete.
			warnBestEffort("wardyn-rec: " + err.Error())
			finishCopy()
			return errReported
		}
		// Delivery first, so its diagnostics are written ahead of the closing line (best effort, as above); the copy has
		// been streaming the output all along and only its last lines wait for delivery. finishCopy's join is bounded.
		return deliverThenExit(cast, *outDir, upload, exitCode, finishCopy)
	}

	// Fallback: plain log capture. A .log has no header to re-prefix, so it
	// uploads in one PUT at exit rather than in parts (uploadLog).
	return recordPlainLog(logFile(*castDir, *runID), plainLogOpts{
		agentArgv: agentArgv, outDir: *outDir, uploadURL: *uploadURL, runToken: *runToken,
		copyOut: copyOut, frame: frame, recordingOnly: *recordingOnly,
	})
}

// plainLogOpts is what run settled before it chose the plain-log path: the agent's argv, where the recording goes
// and whether its output is copied to the terminal, framed, or kept in the recording alone.
type plainLogOpts struct {
	agentArgv                     []string
	outDir, uploadURL, runToken   string
	copyOut, frame, recordingOnly bool
}

// recordPlainLog records the agent to the plain log at log, with the copy and the closing line the options ask for,
// then delivers it and returns the agent's exit as deliverThenExit does.
func recordPlainLog(log string, o plainLogOpts) error {
	agentOut, agentErr, finishCopy := io.Writer(os.Stdout), io.Writer(os.Stderr), func() {}
	var cut atomic.Bool // set when the log lacks output the agent's left-running processes wrote late
	if o.recordingOnly {
		agentOut, agentErr = nil, nil // the log alone
	}
	if o.copyOut {
		// In copy mode the agent writes only to the log and the copy's own goroutine moves the log to stdout
		// (startLogCopy), so a stdout nobody reads holds back neither the recording nor its delivery. A previous call's
		// log is removed first, so the copy cannot start reading it before recordToLog empties it.
		if err := os.Remove(log); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove stale recording file: %w", err)
		}
		agentOut, agentErr, finishCopy = nil, nil, startLogCopy(log, os.Stdout, &cut)
	}
	if o.frame {
		// Written before the agent starts, so it is the first thing on the terminal; one the terminal did not take in
		// time is not followed by the closing line.
		o.frame = writeMarkerLine(types.RecorderStdoutLine)
	}
	res, err := recordToLog(log, o.agentArgv, agentOut, agentErr)
	if o.frame && err == nil && !res.cut && !res.mirrorLost {
		// The terminal was given every byte the log holds, and the log holds all of the agent's output: the closing line
		// says so, written after delivery and its diagnostics (deliverThenExit). A diagnostic stderr was slow to take can
		// still land after it, and the output then reads as incomplete.
		finishCopy = func() { _ = writeMarkerLine(types.RecorderStdoutEndLine) }
	}
	exitCode := res.code
	if res.cut {
		cut.Store(true)
	}
	var lost *logCopyError
	switch {
	case errors.As(err, &lost):
		// The log lacks output: reported here, ahead of the closing line (not written now), with the agent's own status
		// kept when it failed, as a copy error was when the agent ran to its end, which is a failed recording.
		warnBestEffort("wardyn-rec: " + err.Error())
		if exitCode == 0 {
			finishCopy()
			return errReported
		}
		err = nil
	case res.cut && err == nil:
		warnBestEffort("wardyn-rec: a process the agent left running kept its output open after the agent exited; " +
			"output it wrote later is not in the recording or the copy, which is incomplete")
	}
	if err != nil {
		// Reported before finishCopy, best effort, as on the asciinema path.
		warnBestEffort("wardyn-rec: " + err.Error())
		finishCopy()
		return errReported
	}
	var upload func() error
	if o.uploadURL != "" {
		upload = func() error { return retryFinal(func() error { return uploadLog(log, o.uploadURL, o.runToken) }) }
	}
	// Delivery first, so its diagnostics are written ahead of the closing line (best effort); finishCopy's join is
	// bounded.
	return deliverThenExit(log, o.outDir, upload, exitCode, finishCopy)
}

// deliverAndExit is deliverThenExit with no stdout copy to close.
func deliverAndExit(srcPath, outDir string, upload func() error, exitCode int) error {
	return deliverThenExit(srcPath, outDir, upload, exitCode, func() {})
}

// deliverThenExit runs best-effort delivery of the finished recording, then
// propagates the AGENT's exit code. Delivery MUST run before we propagate the
// exit code: a failed copy/upload (e.g. the proxy denies the brokered:recording
// route in host-mode) is a recording problem, not a task failure — log it and
// still exit with the agent's real outcome. Never fail an otherwise successful
// agent run because the recording could not be copied/uploaded. deliver() is a
// no-op when neither -out-dir nor -upload-url is set, so this is safe to call
// unconditionally (os.Exit only for a non-zero agent exit).
//
// closeCopy runs after delivery and before the exit, so the diagnostics of
// delivery are written ahead of the closing line of the stdout copy. They are best effort: one stderr has not taken
// within diagWait may still land after that line, and a reader then takes the output as incomplete.
func deliverThenExit(srcPath, outDir string, upload func() error, exitCode int, closeCopy func()) error {
	if derr := deliver(srcPath, outDir, upload); derr != nil {
		warnBestEffort("wardyn-rec: recording delivery failed (non-fatal): " + derr.Error())
	}
	closeCopy()
	if exitCode != 0 {
		os.Exit(exitCode)
	}
	return nil
}

func castFile(dir, runID string) string { return filepath.Join(dir, runID+".cast") }
func logFile(dir, runID string) string  { return filepath.Join(dir, runID+".log") }

// removeStaleRecording deletes the cast and exit sidecar a previous wardyn-rec
// call under the same run id left behind. A wrapped image runs two recorded
// Execs in one sandbox (the selftest, then the task): asciinema refuses to
// record over the selftest's non-empty cast and exits without running the
// task, and the selftest's exit file would then be read back as the task's
// code. An absent file is fine; any other failure refuses, and it runs before
// the tail uploader so nothing is uploaded from a cast this call did not make.
func removeStaleRecording(cast string) error {
	for _, p := range []string{cast, agentExitFile(cast)} {
		if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove stale recording file: %w", err)
		}
	}
	return nil
}

// runAsciinema runs asciinema as a child process (not exec) so we can deliver
// the cast file after it exits. The returned int is the AGENT's exit code (0
// on success); the caller must run delivery before propagating it via
// os.Exit, so a non-zero agent exit is reported here rather than exited
// directly. A non-nil error means asciinema itself could not be run. stdout is
// asciinema's own stdout: os.Stdout, or nil (the null device) while wardyn-rec
// copies the recording there itself.
//
// EXIT-CODE FIDELITY: `asciinema rec -c "<cmd>"` exits 0 on a SUCCESSFUL
// RECORDING regardless of <cmd>'s own exit status — so asciinema's exit code
// masks the agent's. That silently turns a failed agent (including a failed
// `agent-run --selftest` the BYOI gate relies on, and any failed recorded task)
// into a reported success. buildAsciinemaArgv therefore appends a shell trailer
// that writes the agent's real $? to a sidecar exit file; we read it back here
// and prefer it over asciinema's (masked) code.
func runAsciinema(asciinemaPath, cast string, agentArgv []string, stdout io.Writer) (int, error) {
	argv := buildAsciinemaArgv(asciinemaPath, cast, agentArgv)
	cmd := exec.Command(argv[0], argv[1:]...) //nolint:gosec
	cmd.Stdin = os.Stdin
	cmd.Stdout = stdout
	var finishStderr func()
	cmd.Stderr, finishStderr = childStderr(os.Stderr)
	defer finishStderr()
	// A termination aimed at wardyn-rec reaches asciinema too, so the recorder ends and the cast is
	// delivered below; without this wardyn-rec dies first and nothing is flushed.
	forward := make(chan os.Signal, 1)
	signal.Notify(forward, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(forward)
	if err := cmd.Start(); err != nil {
		return 0, fmt.Errorf("asciinema: %w", err)
	}
	waited := make(chan struct{})
	var forwarded atomic.Int32 // the last termination passed on, 0 for none
	go func() {
		for {
			select {
			case sig := <-forward:
				if s, ok := sig.(syscall.Signal); ok {
					forwarded.Store(int32(s))
				}
				_ = cmd.Process.Signal(sig)
			case <-waited:
				return
			}
		}
	}()
	runErr := cmd.Wait()
	close(waited)
	// Prefer the sidecar exit code (the agent's true $?) when the trailer wrote
	// it — this is the load-bearing value, not asciinema's own. run removes any
	// earlier call's sidecar first, so a file found here is this call's.
	if code, ok := readAgentExitFile(cast); ok {
		return code, nil
	}
	// No fresh sidecar (e.g. the shell died before the trailer ran, or asciinema
	// refused to start): return asciinema's own exit code, which at least
	// catches a hard recorder failure, or a forwarded termination's.
	if runErr != nil {
		var exitErr *exec.ExitError
		if errors.As(runErr, &exitErr) {
			return exitCodeOf(exitErr), nil
		}
		return 0, fmt.Errorf("asciinema: %w", runErr)
	}
	// asciinema ended cleanly on a termination passed on to it before the agent's shell wrote its code: the agent
	// was ended, not finished, so report the shell's 128+signal rather than asciinema's 0.
	if sig := forwarded.Load(); sig != 0 {
		return 128 + int(sig), nil
	}
	return 0, nil
}

// exitCodeOf is the code a finished child exits with. ExitCode() is -1 for a signal-killed child, which
// os.Exit turns into 255; report the shell's 128+signal instead (143 for a SIGTERM).
func exitCodeOf(e *exec.ExitError) int {
	if ws, ok := e.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return 128 + int(ws.Signal())
	}
	return e.ExitCode()
}

// agentExitFile is the sidecar path the -c trailer writes the agent's $? to,
// derived from the cast path so it is per-run and co-located with the cast.
func agentExitFile(cast string) string {
	return strings.TrimSuffix(cast, filepath.Ext(cast)) + ".exit"
}

// readAgentExitFile reads the agent's real exit code from the sidecar, if the
// -c trailer wrote it. ok=false when absent/unparseable (the trailer never ran).
func readAgentExitFile(cast string) (int, bool) {
	b, err := os.ReadFile(agentExitFile(cast))
	if err != nil {
		return 0, false
	}
	code, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		return 0, false
	}
	return code, true
}

func buildAsciinemaArgv(asciinemaPath, cast string, agentArgv []string) []string {
	// Trailer: capture the agent command's real exit status to the sidecar file
	// (asciinema's own exit code masks it — see runAsciinema). `exit $ec` keeps the
	// intent explicit even though asciinema ignores the -c command's exit.
	inner := strings.Join(quoteArgs(agentArgv), " ")
	rec := inner + "; __wrec_ec=$?; printf %s \"$__wrec_ec\" > " + shellQuote(agentExitFile(cast)) +
		" 2>/dev/null; exit $__wrec_ec"
	// No --stdin: a cast holds terminal output only. Every client attached to the
	// agent's terminal types into this pane, so input capture would store what a
	// person types, passwords at hidden prompts included; nothing reads "i" events.
	return []string{
		asciinemaPath, "rec",
		"-q",
		"-c", rec,
		cast,
	}
}

// agentPipeWait is how long recordToLog waits, once the agent has exited, for a process it left running to close the
// agent's output: past it the log is as far as the pipe got, and the copy is incomplete. A var so tests can shorten it.
var agentPipeWait = 10 * time.Second

// mirrorDrainCap is the most recordToLog waits, from the agent's exit, for the stdout and stderr the output is mirrored
// to: a mirror that is still taking output then, however steadily, is given up. A var so tests can shorten it.
var mirrorDrainCap = time.Minute

// diagWait bounds how long a best-effort diagnostic on stderr may hold the recorder: stderr may be a pipe nobody reads.
var diagWait = time.Second

// logCopyError is a failure to write the agent's output into the log (a full disk, say): the log lacks bytes the agent
// wrote, whatever the agent's own exit status was.
type logCopyError struct{ err error }

func (e *logCopyError) Error() string {
	return "writing the agent's output to the recording log failed, so the recording is incomplete: " + e.err.Error()
}
func (e *logCopyError) Unwrap() error { return e.err }

// logRun is how recordToLog's run of the agent ended: its exit code, and what the recording and the mirror lack.
type logRun struct {
	code int
	// cut is whether the log lacks output the agent's processes wrote: a process the agent left running held the pipe
	// open past agentPipeWait, or the log could not be written. The recording is incomplete.
	cut bool
	// mirrorLost is whether the stdout or stderr it was mirrored to was handed less than the log holds: a reader that
	// stalled, went away, or was still taking output at mirrorDrainCap. Only that terminal copy lacks it; run then does
	// not close the terminal's frame (types.RecorderTerminalEnv), so the runner reads the copy as incomplete.
	mirrorLost bool
}

// recordToLog runs the agent argv directly, tee-ing combined output to a log
// file and to stdout/stderr; a nil stdout or stderr is not tee'd, and the agent
// writes that stream to the log alone. Used when asciinema is unavailable.
// The code is the agent's exit code (0 on success); see runAsciinema
// for why a non-zero exit is returned rather than exited directly here.
// The agent gets a pipe per stream, read until every holder of its write end has
// closed it, so output from a process the agent left running is captured. One that
// holds the pipe open longer than agentPipeWait after the agent exits is not waited
// for: cut reports that the log may lack output, and it then lacks whatever that
// process writes later. Each chunk is written to the log first; the mirror has a
// goroutine and a queue of its own (logPipe). While the agent runs, a mirror whose
// queue is full holds the agent's pipe for up to mirrorStallWait per chunk; once the
// agent has exited, the log takes the rest of the pipe at disk speed and the mirror's
// backlog waits in memory. The mirror is then waited for as long as it completes a
// write within mirrorStallWait of the last one, and never past mirrorDrainCap from the
// agent's exit; mirrorLost says output was dropped. A failure to write the log is a
// *logCopyError, returned with the agent's exit code and cut set.
func recordToLog(logPath string, agentArgv []string, stdout, stderr io.Writer) (logRun, error) {
	catchSIGPIPE() // the mirror's writes to a closed stdout or stderr fail, never end the recorder
	f, err := os.Create(logPath)
	if err != nil {
		return logRun{}, fmt.Errorf("create log: %w", err)
	}
	defer f.Close()

	exited := make(chan struct{})
	outPipe, err := startLogPipe(f, stdout, exited)
	if err != nil {
		return logRun{}, fmt.Errorf("run agent: %w", err)
	}
	errPipe := outPipe
	if stdout != nil || stderr != nil { // with neither mirrored, the streams share one pipe and keep their order
		if errPipe, err = startLogPipe(f, stderr, exited); err != nil {
			outPipe.closeBoth()
			return logRun{}, fmt.Errorf("run agent: %w", err)
		}
	}
	cmd := exec.Command(agentArgv[0], agentArgv[1:]...) //nolint:gosec
	cmd.Stdin = os.Stdin
	cmd.Stdout, cmd.Stderr = outPipe.w, errPipe.w
	// A termination aimed at wardyn-rec reaches the agent too, as on the asciinema path, so the agent ends and the log
	// is delivered; without this wardyn-rec dies first and nothing of the run is uploaded.
	forward := make(chan os.Signal, 1)
	signal.Notify(forward, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(forward)
	runErr := cmd.Start()
	// The agent holds its own copies of the write ends; ours must go for the pipes to reach their end.
	_ = outPipe.w.Close()
	if errPipe != outPipe {
		_ = errPipe.w.Close()
	}
	if runErr == nil {
		waited := make(chan struct{})
		go func() {
			for {
				select {
				case sig := <-forward:
					_ = cmd.Process.Signal(sig)
				case <-waited:
					return
				}
			}
		}()
		runErr = cmd.Wait()
		close(waited)
	}
	close(exited) // no hand-over to a mirror waits from here on: the log takes the rest of the pipe at disk speed
	pipeBound, cancelPipe := context.WithTimeout(context.Background(), agentPipeWait)
	defer cancelPipe()
	drainCap, cancelDrain := context.WithTimeout(context.Background(), mirrorDrainCap)
	defer cancelDrain()
	res := logRun{}
	// Both logs end before either mirror is waited for, so a slow mirror never runs the pipe's bound down.
	res.cut = outPipe.endCopy(pipeBound)
	copyErr := outPipe.logErr
	if errPipe != outPipe {
		res.cut = errPipe.endCopy(pipeBound) || res.cut
		if copyErr == nil {
			copyErr = errPipe.logErr
		}
	}
	res.mirrorLost = outPipe.drainMirror(drainCap)
	if errPipe != outPipe {
		res.mirrorLost = errPipe.drainMirror(drainCap) || res.mirrorLost
	}
	var logErr error
	if copyErr != nil {
		res.cut, logErr = true, &logCopyError{copyErr}
	}
	if res.mirrorLost && !res.cut {
		warnBestEffort("wardyn-rec: the agent's output could not all be copied to stdout or stderr (a reader that stalled or went away); " +
			"the recording holds all of it")
	}
	if runErr != nil {
		var exitErr *exec.ExitError
		if errors.As(runErr, &exitErr) {
			res.code = exitCodeOf(exitErr)
			return res, logErr
		}
		return res, fmt.Errorf("run agent: %w", runErr)
	}
	return res, logErr
}

// mirrorQueue is how many chunks of the agent's output wait for a stdout or stderr that is slow to take them while the
// agent runs; mirrorExitQueue is how many more may wait once it has exited, when nothing waits for the mirror (32 KiB
// each at most, so 4 MiB a stream).
const (
	mirrorQueue     = 16
	mirrorExitQueue = 128
)

// mirrorStallWait is how long a mirror may go without completing a write before it is stalled, not slow: while the agent
// runs, the copy waits this long for room in a full queue before it drops the chunk; once the agent has exited, the
// mirror is given up when this long passes with no write completed. A variable so tests can shorten it.
var mirrorStallWait = 5 * time.Second

// logPipe is a pipe given to the agent for one of its streams. Its copy goroutine writes what the agent writes into
// the log first and unconditionally, then hands it to the mirror, the stdout or stderr that gets it too, which has a
// goroutine of its own. While the agent runs a slow mirror is waited for, so it loses nothing; one whose queue frees no
// room for mirrorStallWait is stalled: the chunk is dropped, mirrorLost is set, and further chunks are dropped without
// waiting until it completes a write again. Once the agent has exited the copy never waits for the mirror: what the
// queue has no room for goes to the exit queue behind it, or is dropped when that is full too, and drainMirror decides
// how long the mirror is waited for.
type logPipe struct {
	r, w       *os.File
	exited     <-chan struct{} // closed when the agent has exited
	queue      chan []byte     // the mirror's queue while the agent runs; nil without a mirror
	exitQueue  chan []byte     // the mirror's queue once the agent has exited, read after queue
	exitQueued bool            // queue is closed and chunks go to exitQueue; the copy goroutine's alone
	copied     chan struct{}   // closed when the copy goroutine has ended
	mirrored   chan struct{}   // closed when the mirror has been given everything it was handed, or there is none
	progress   chan struct{}   // takes a signal each time the mirror completes a write
	abandon    chan struct{}   // closed by drainMirror when it gives the mirror up: the mirror writes nothing more
	abandonOne sync.Once
	stalled    atomic.Bool // the mirror freed no room for mirrorStallWait; cleared when it completes a write
	mirrorLost atomic.Bool // the mirror was not handed, or did not take, some of what the log holds
	logErr     error       // the first failure to write the log; read after copied is closed
}

func startLogPipe(log io.Writer, mirror io.Writer, exited <-chan struct{}) (*logPipe, error) {
	r, w, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	p := &logPipe{r: r, w: w, exited: exited, copied: make(chan struct{}), mirrored: make(chan struct{}),
		progress: make(chan struct{}, 1), abandon: make(chan struct{})}
	if mirror != nil {
		p.queue, p.exitQueue = make(chan []byte, mirrorQueue), make(chan []byte, mirrorExitQueue)
		go func() {
			defer close(p.mirrored)
			failed := false
			give := func(chunk []byte) {
				select {
				case <-p.abandon:
					failed = true
				default:
				}
				// A mirror that fails, or was given up, ends only its own copy; the log is not its to lose.
				if failed {
					p.mirrorLost.Store(true)
					return
				}
				if _, err := mirror.Write(chunk); err != nil {
					failed = true
					p.mirrorLost.Store(true)
					return
				}
				p.stalled.Store(false)
				select {
				case p.progress <- struct{}{}:
				default:
				}
			}
			for chunk := range p.queue {
				give(chunk)
			}
			for chunk := range p.exitQueue {
				give(chunk)
			}
		}()
	}
	go func() {
		defer close(p.copied)
		if p.queue != nil {
			defer func() { // the mirror's goroutine ends, and closes mirrored, when it has taken everything queued
				if !p.exitQueued {
					close(p.queue)
				}
				close(p.exitQueue)
			}()
		} else {
			defer close(p.mirrored) // no mirror: the copy is all there is to wait for
		}
		// Whatever ends this goroutine closes the read end: an agent that goes on writing meets a closed pipe, not a full one.
		defer r.Close()
		buf := make([]byte, 32<<10)
		for {
			n, rerr := r.Read(buf)
			if n > 0 {
				if _, werr := log.Write(buf[:n]); werr != nil {
					p.logErr = werr
					return
				}
				if p.queue != nil {
					p.hand(append([]byte(nil), buf[:n]...))
				}
			}
			if rerr != nil {
				return
			}
		}
	}()
	return p, nil
}

// hand gives chunk to the mirror. While the agent runs it goes into the queue: at once when there is room, else after
// waiting for room for at most mirrorStallWait, and not at all while the mirror is stalled; a chunk not queued is
// dropped and the mirror is lost. Once the agent has exited nothing waits: the queue is closed, and this and every later
// chunk goes to the exit queue behind it, or is dropped when that is full.
func (p *logPipe) hand(chunk []byte) {
	if !p.exitQueued {
		select {
		case p.queue <- chunk:
			return
		case <-p.exited:
		default:
			if p.stalled.Load() {
				p.mirrorLost.Store(true)
				return
			}
			t := time.NewTimer(mirrorStallWait)
			defer t.Stop()
			select {
			case p.queue <- chunk:
				return
			case <-t.C:
				p.stalled.Store(true)
				p.mirrorLost.Store(true)
				return
			case <-p.exited:
			}
		}
		close(p.queue)
		p.exitQueued = true
	}
	select {
	case p.exitQueue <- chunk:
	default:
		p.mirrorLost.Store(true)
	}
}

func (p *logPipe) closeBoth() {
	_ = p.w.Close()
	_ = p.r.Close()
}

// endCopy waits for the copy to reach the pipe's end, or for ctx (the bound on a process the agent left running) to
// end: the pipe is then closed from the reading side, which ends the copy goroutine (it reads a pipe that is closed and
// writes a file), and cut is true: the recording may lack output. A copy that has completed is never called cut,
// whichever of the two a select would have chosen. It is called once the agent has exited, when the copy never waits
// for the mirror, so a slow mirror cannot make it cut.
func (p *logPipe) endCopy(ctx context.Context) (cut bool) {
	select {
	case <-p.copied:
		return false
	case <-ctx.Done():
		select {
		case <-p.copied: // both were ready: the copy wins
			return false
		default:
		}
	}
	_ = p.r.Close()
	<-p.copied
	return true
}

// drainMirror waits, after endCopy, for the mirror to take what it was handed. It waits as long as the mirror completes
// a write within mirrorStallWait of the last one (or of the wait's start), and never past hardCap: a mirror that has not
// taken everything by then is given up (abandon), and what it still holds is dropped. A mirror that has taken
// everything is never given up, whichever a select would have chosen. lost is true for a mirror given up, or one that
// dropped or failed any output.
func (p *logPipe) drainMirror(hardCap context.Context) (lost bool) {
	idle := time.NewTimer(mirrorStallWait)
	defer idle.Stop()
	for waiting := true; waiting; {
		select {
		case <-p.mirrored:
			return p.mirrorLost.Load()
		case <-p.progress:
			idle.Reset(mirrorStallWait)
		case <-idle.C:
			waiting = false
		case <-hardCap.Done():
			waiting = false
		}
	}
	select {
	case <-p.mirrored: // both were ready: the mirror wins
		return p.mirrorLost.Load()
	default:
	}
	p.abandonOne.Do(func() { close(p.abandon) })
	p.mirrorLost.Store(true)
	return true
}

// catchSIGPIPE makes a write by this process to a closed stdout or stderr fail with EPIPE instead of ending it with
// SIGPIPE: the recorder's own writes (the mirror, its diagnostics, the copy) must never take the task's recording or its
// delivery down with a reader that went away. Notify, not Ignore: a caught signal is reset to its default when the agent
// starts, so the agent's own SIGPIPE behaviour is unchanged (an ignored one would be inherited).
func catchSIGPIPE() { signal.Notify(make(chan os.Signal, 1), syscall.SIGPIPE) }

// warnBestEffort writes a diagnostic to stderr without letting stderr hold the recorder: from a goroutine, waited for
// at most diagWait, with SIGPIPE caught so a closed stderr fails the write instead of ending the process.
func warnBestEffort(msg string) {
	catchSIGPIPE()
	done := make(chan struct{})
	go func() {
		defer close(done)
		fmt.Fprintln(os.Stderr, msg)
	}()
	select {
	case <-done:
	case <-time.After(diagWait):
	}
}

// deliver copies/uploads the finished recording file. run never sets both
// (-upload-url takes precedence); upload is nil when there is no -upload-url.
func deliver(srcPath, outDir string, upload func() error) error {
	var errs []string

	if outDir != "" {
		if err := copyToDir(srcPath, outDir); err != nil {
			errs = append(errs, fmt.Sprintf("out-dir: %v", err))
		}
	}
	if upload != nil {
		if err := upload(); err != nil {
			errs = append(errs, fmt.Sprintf("upload: %v", err))
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("deliver: %s", strings.Join(errs, "; "))
	}
	return nil
}

func copyToDir(srcPath, dstDir string) error {
	store, err := recording.NewFSStore(dstDir)
	if err != nil {
		return err
	}
	src, err := os.Open(srcPath)
	if err != nil {
		return fmt.Errorf("open src: %w", err)
	}
	defer src.Close()
	return store.SaveRecordingFile(context.Background(), filepath.Base(srcPath), src)
}

// uploadCast PUTs the recording file to uploadURL with Bearer auth (putBody).
// The server is expected to return 2xx on success. It makes one attempt; the
// delivery at exit retries it (retryFinal).
func uploadCast(srcPath, uploadURL, runToken string) error {
	data, err := os.ReadFile(srcPath)
	if err != nil {
		return fmt.Errorf("read cast: %w", err)
	}
	return putCast(data, uploadURL, runToken, 1)
}

// maxLogUploadBytes is the control plane's single-PUT body cap
// (maxRecordingUploadBytes, internal/api/recording.go): a log up to it uploads
// complete, a longer one cannot be accepted at all.
const maxLogUploadBytes = 64 << 20

// logMarkerReserve is the room kept under the cap for the truncation marker.
const logMarkerReserve = 512

// uploadLog PUTs a plain .log in one request, streaming it from the file so a
// large log is never held in memory. A log within the server's cap goes up
// complete. A longer one, which the server would refuse whole, goes up as a
// bounded prefix followed by a marker saying it is cut; the file itself is
// untouched, so the local and out-dir copies stay complete.
func uploadLog(srcPath, uploadURL, runToken string) error {
	f, err := os.Open(srcPath)
	if err != nil {
		return fmt.Errorf("open log: %w", err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return fmt.Errorf("stat log: %w", err)
	}
	size := info.Size()
	if size <= maxLogUploadBytes {
		return putBody(io.NewSectionReader(f, 0, size), size, uploadURL, runToken, true, 1)
	}
	keep := cutAtLine(f, int64(maxLogUploadBytes-logMarkerReserve))
	marker := recording.LogCutMarker(keep, size)
	return putBody(io.MultiReader(io.NewSectionReader(f, 0, keep), strings.NewReader(marker)),
		keep+int64(len(marker)), uploadURL, runToken, true, 1)
}

// logCutWindow is how far back cutAtLine looks for a line end.
const logCutWindow = 4 << 10

// cutAtLine moves a cut at keep back to just after the last newline in the window before it. The
// server masks whole secrets only, so a cut through a secret would store its prefix unmasked; a
// line end inside the window keeps that to a secret that spans lines. No newline there (or an
// unreadable window) leaves the cut where it was.
func cutAtLine(f *os.File, keep int64) int64 {
	start := max(0, keep-logCutWindow)
	buf := make([]byte, keep-start)
	if _, err := f.ReadAt(buf, start); err != nil {
		return keep
	}
	if i := bytes.LastIndexByte(buf, '\n'); i >= 0 {
		return start + int64(i) + 1
	}
	return keep
}

// uploadTransport is a clone of http.DefaultTransport with a bounded DialContext (uploadDialTimeout's doc) and
// Proxy: nil. The upload URL is the run proxy's own local route, e.g.
// http://wardyn-proxy:3128/wardyn/v1/recordings/<runID>, which the proxy serves only for a request sent to it
// directly; through HTTP_PROXY the same PUT would arrive in absolute form, take the forward path and be denied, so
// the upload must never depend on NO_PROXY naming the proxy host (internal/sidecar's upload client says the same).
func uploadTransport() *http.Transport {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.DialContext = (&net.Dialer{Timeout: uploadDialTimeout}).DialContext
	return transport
}

// putCast is uploadCast's request, shared with the tail uploader's parts. finalPart, when above 0, marks
// this upload as the cast's last and names its part number (recording.FinalHeader).
func putCast(data []byte, uploadURL, runToken string, finalPart int) error {
	return putBody(bytes.NewReader(data), int64(len(data)), uploadURL, runToken, false, finalPart)
}

// putBody PUTs n bytes from body. The length is declared, so the request is
// never chunked, and the client deadline scales with it (uploadTimeout). plainLog says the body is
// a plain log rather than a cast, so the server does not have to guess from its first bytes. finalPart,
// when above 0, is this upload's part number and marks it as the last (recording.FinalHeader).
func putBody(body io.Reader, n int64, uploadURL, runToken string, plainLog bool, finalPart int) error {
	client := &http.Client{Timeout: uploadTimeout(int(n)), Transport: uploadTransport()}
	req, err := http.NewRequest(http.MethodPut, uploadURL, body)
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}
	req.ContentLength = n
	req.Header.Set("Content-Type", "application/x-asciicast")
	if plainLog {
		req.Header.Set(recording.FormatHeader, recording.FormatLog)
	}
	if finalPart > 0 {
		req.Header.Set(recording.FinalHeader, strconv.Itoa(finalPart))
	}
	if runToken != "" {
		req.Header.Set("Authorization", "Bearer "+runToken)
	}

	resp, err := client.Do(req)
	if err != nil {
		return retryableError{fmt.Errorf("http PUT: %w", err)}
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		err := fmt.Errorf("server returned %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
		switch resp.StatusCode {
		case http.StatusInternalServerError, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
			return retryableError{err}
		}
		return err
	}
	return nil
}

// finalRetryBudget bounds when the delivery at exit may start another attempt
// at a PUT that may yet pass (retryFinal); finalRetryWait is the first wait,
// doubled after each attempt. It schedules retries only: each attempt keeps its
// own deadline (uploadTimeout) and a flush may send several parts, so the
// delivery can end later than the budget. A run that ends before its first part (firstPartInterval) has only
// this delivery, so one refusal at exit, from a run's proxy that cannot record
// the request yet or a relay to the organisation that is down, lost its whole
// recording (#3705). The run's exit is seen once this process exits, so a run
// that cannot deliver at all is seen to end about this much later, plus its
// last attempt's deadline.
var (
	finalRetryBudget = 30 * time.Second
	finalRetryWait   = time.Second
)

// retryableError is a PUT that may pass on another attempt: one that got no
// answer, a server error (the recording store's own failure is answered as one),
// or a gateway's or an unavailable server's. Any other refusal (recording off, a
// terminal run, a body over the cap) answers the same again.
type retryableError struct{ error }

func (e retryableError) Unwrap() error { return e.error }

// retryFinal runs put, and again after each retryable failure while the next
// attempt would start inside finalRetryBudget. Re-sending a part is safe: the
// control plane replaces a part it already holds.
func retryFinal(put func() error) error {
	deadline := time.Now().Add(finalRetryBudget)
	for wait := finalRetryWait; ; wait *= 2 {
		err := put()
		var r retryableError
		if err == nil || !errors.As(err, &r) || time.Now().Add(wait).After(deadline) {
			return err
		}
		time.Sleep(wait)
	}
}
