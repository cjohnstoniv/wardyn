// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package guestagent

import (
	"cmp"
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/cjohnstoniv/wardyn/internal/javatrust"
)

const (
	// DefaultOutputCap is the most one detached exec's output file keeps.
	DefaultOutputCap = 64 << 20
	// drainWait is how long a detached exec's output may keep draining after its process has exited
	// and its process group is gone: a process that left the group (setsid) can still hold the pipe.
	drainWait = 2 * time.Second
	// CADir is where an Init carrying the run's CA writes it; the CA variables name these files.
	CADir = "/tmp/wardyn"
	// SystemRoots is the guest image's trust store, which the combined bundle starts from.
	SystemRoots = "/etc/ssl/certs/ca-certificates.crt"
	// runCAEnv is the Init env variable that carries the run's CA, as a PEM.
	runCAEnv = "WARDYN_MITM_CA_PEM"
)

// Server is the guest agent's HTTP handler. The zero value is not usable; set every field.
type Server struct {
	Version string
	// Cred is who execs run as; nil runs them as the agent's own user (tests only: in a guest the
	// command sets the agent user).
	Cred *syscall.Credential
	// Home is the exec user's home, its HOME and its working directory when it exists.
	Home string
	// OutDir holds detached execs' output files. In a guest it is on the root disk, so a chatty
	// harness cannot fill the tmpfs that holds the marker and the pause order.
	OutDir string
	// OutputCap is the most each detached exec's output file keeps; past it the file ends with a
	// line that says so and the rest is dropped. Zero is DefaultOutputCap.
	OutputCap int64
	// CADir and SystemRoots are where an Init that carries the run's CA writes mitm-ca.pem and
	// ca-bundle.pem (the system roots, then the CA). Empty CADir writes none (tests only).
	CADir, SystemRoots string
	// Root is the directory managed files and CADir are written under, as the guest's "/"; empty is "/" (tests
	// set a temp directory). A write walks down from it without following a link (writePinned).
	Root string
	// JavaRun runs one prepared command of the Java trust builder (javatrust); nil is cmd.Run. Tests record it.
	JavaRun func(cmd *exec.Cmd) error
	// Mount mounts one virtiofs share; nil refuses an Init that names one.
	Mount func(Mount) error
	// MarkerDir holds the marker of this boot's Init and the order of its pauses (PauseFence). In a
	// guest it is /run, a tmpfs: both outlive an agent restart and a reboot clears them.
	MarkerDir string
	// Swaps is the kernel's swap list (/proc/swaps in a guest): Init refuses a guest with any swap
	// on, so the sign-in store (a tmpfs) stays in the guest's memory. The host may still page that
	// memory to its own disk (docs/operations/linux-vm-sandboxes.md, "Host memory"). Empty skips
	// the check (tests only).
	Swaps string
	// SignInStore mounts the sign-in store (MountSignInStore); off makes it read-only. Nil reports
	// no store (tests only).
	SignInStore func(off bool) error

	// RunDir is the guest's /run, a tmpfs, under which the in-guest sensor gets a tmpfs of its own; empty is /run.
	// SensorDir is where the sensor's binaries are, empty is SensorDir the constant. MountSensorTmpfs mounts that
	// tmpfs (MountSensorTmpfs the function; nil answers failed, start_failed) and Statfs reads its type
	// (unix.Statfs; nil refuses it). Tests set fakes.
	RunDir, SensorDir string
	MountSensorTmpfs  func(dir string) error
	Statfs            func(path string, st *unix.Statfs_t) error

	// signal signals a process group; nil is kill(2) (tests hold or fail it).
	signal func(pgid int, sig unix.Signal) error

	mu      sync.Mutex
	fence   PauseFence // the order of pauses and resumes, as the marker directory keeps it
	inited  bool
	env     []string // Init's Env and SecretEnv, KEY=VALUE
	execs   map[string]*detached
	latest  string
	counter int
}

type detached struct {
	id   string
	pid  int // its own session and process group (Setsid), which pause and resume signal
	path string
	mu   sync.Mutex
	done bool
	code int
	// exited is set once the process is gone and its group has been signalled for the last time: its
	// group id may name someone else's from then on, so pause and resume leave it alone.
	exited bool
	// changed is closed and replaced whenever output is written or the process exits.
	changed chan struct{}
}

func (d *detached) state() ExecState {
	d.mu.Lock()
	defer d.mu.Unlock()
	s := ExecState{ID: d.id, Running: !d.done}
	if d.done {
		code := d.code
		s.ExitCode = &code
	}
	return s
}

func (d *detached) hasExited() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.exited
}

func (d *detached) notify() {
	d.mu.Lock()
	close(d.changed)
	d.changed = make(chan struct{})
	d.mu.Unlock()
}

// Handler serves the requests the package doc lists. It refuses a Server with no MarkerDir, whose
// marker would land in the working directory, where a reboot does not clear it.
func (s *Server) Handler() (http.Handler, error) {
	if s.MarkerDir == "" {
		return nil, errors.New("the guest agent has no marker directory")
	}
	fence, err := readFence(s.MarkerDir)
	if err != nil {
		return nil, fmt.Errorf("the guest agent's pause order: %w", err)
	}
	s.mu.Lock()
	s.fence = fence
	s.mu.Unlock()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/ready", func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, Ready{Version: s.Version}) })
	mux.HandleFunc("POST /v1/init", s.handleInit)
	mux.HandleFunc("POST /v1/exec", s.handleExec)
	mux.HandleFunc("GET /v1/exec/{id}", func(w http.ResponseWriter, r *http.Request) {
		if d := s.lookup(r.PathValue("id")); d != nil {
			writeJSON(w, d.state())
			return
		}
		http.Error(w, "no such exec", http.StatusNotFound)
	})
	mux.HandleFunc("GET /v1/exec/{id}/output", s.handleOutput)
	mux.HandleFunc("POST /v1/agent/pause", func(w http.ResponseWriter, r *http.Request) { s.signalAgent(w, r, unix.SIGSTOP) })
	mux.HandleFunc("POST /v1/agent/resume", func(w http.ResponseWriter, r *http.Request) { s.signalAgent(w, r, unix.SIGCONT) })
	mux.HandleFunc("GET /v1/agent", func(w http.ResponseWriter, _ *http.Request) {
		s.mu.Lock()
		d := s.execs[s.latest]
		s.mu.Unlock()
		if d == nil {
			http.Error(w, "no exec started this boot", http.StatusNotFound)
			return
		}
		writeJSON(w, d.state())
	})
	return mux, nil
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func (s *Server) lookup(id string) *detached {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.execs[id]
}

func (s *Server) handleInit(w http.ResponseWriter, r *http.Request) {
	var in Init
	if err := json.NewDecoder(io.LimitReader(r.Body, 32<<20)).Decode(&in); err != nil {
		http.Error(w, "bad init: "+err.Error(), http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.inited {
		http.Error(w, "the sandbox is already initialised", http.StatusConflict)
		return
	}
	if s.Swaps != "" {
		if err := CheckNoSwap(s.Swaps); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	}
	marker, err := os.OpenFile(filepath.Join(s.MarkerDir, "wardyn-guest-init"), os.O_WRONLY|os.O_CREATE|os.O_EXCL|unix.O_NOFOLLOW, 0o600)
	if err != nil {
		http.Error(w, "the sandbox is already initialised", http.StatusConflict)
		return
	}
	_ = marker.Close()
	var res InitResult
	if s.SignInStore != nil {
		if err := s.SignInStore(in.SignInsOff); err != nil {
			http.Error(w, "the sign-in store: "+err.Error(), http.StatusInternalServerError)
			return
		}
		res.SignIns = SignInsMemory
		if in.SignInsOff {
			res.SignIns = SignInsNone
		}
	}
	if err := s.scrubLastInit(in); err != nil {
		http.Error(w, "the last sandbox's files: "+err.Error(), http.StatusInternalServerError)
		return
	}
	for _, f := range in.Files {
		if err := s.writeFile(f); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	}
	if err := s.writeRunCA(in.Env[runCAEnv]); err != nil {
		http.Error(w, "the run's CA: "+err.Error(), http.StatusInternalServerError)
		return
	}
	javaTrustOpt, javaTrustOK := s.buildJavaTrust(r.Context(), in)
	for _, m := range in.Mounts {
		if s.Mount == nil {
			http.Error(w, "this agent cannot mount shares", http.StatusInternalServerError)
			return
		}
		if err := s.Mount(m); err != nil {
			http.Error(w, fmt.Sprintf("mount %s at %s: %v", m.Tag, m.Target, err), http.StatusInternalServerError)
			return
		}
	}
	if in.GuestSensor != nil {
		res.GuestSensor, res.GuestSensorReason = s.startGuestSensor(in)
	}
	s.env = s.env[:0]
	for _, m := range []map[string]string{in.Env, in.SecretEnv} {
		for k, v := range m {
			s.env = append(s.env, k+"="+v)
		}
	}
	if javaTrustOK {
		s.env = slices.DeleteFunc(s.env, func(e string) bool { return strings.HasPrefix(e, "JAVA_TOOL_OPTIONS=") })
		s.env = append(s.env, "JAVA_TOOL_OPTIONS="+javaTrustOpt)
	}
	s.inited = true
	writeJSON(w, res)
}

// buildJavaTrust runs the Java trust builder as the exec user on every Init: it removes what a previous start left in
// the Java state directory (beside CADir, not in it) and, when the run carries a CA and the switch is on, builds this
// run's store. It reports the JAVA_TOOL_OPTIONS value to export when the store was published for this Init, and
// never fails the Init. The state is the guest's /tmp, which the exec user owns and root makes no path call in.
func (s *Server) buildJavaTrust(ctx context.Context, in Init) (string, bool) {
	if s.CADir == "" {
		return "", false
	}
	boot, err := javaTrustBoot()
	if err != nil {
		javaWarn()
		return "", false
	}
	var certs []*x509.Certificate
	if in.Env[javaTrustOffEnv] != "off" {
		certs = javaTrustCerts(in.Env[runCAEnv])
	}
	env, err := javaTrustEnv(s.Home, boot, in.Env, certs, "")
	if err != nil {
		javaWarn()
		return "", false
	}
	ctx, cancel := context.WithTimeout(ctx, javaTrustBound)
	defer cancel()
	script := "j=" + s.CADir + "-java\n" + javatrust.ShPrepare + javatrust.ShBuild + javaScriptTail
	if !runJavaTrust(s.JavaRun, javaTrustCmd(ctx, s.Home, s.Cred, env, "/bin/sh", "-c", script)) || len(certs) == 0 {
		return "", false
	}
	return javatrust.Merge(in.Env, in.SecretEnv, s.CADir+"-java/"+javatrust.StoreName)
}

// writeRunCA writes the run's CA (a PEM) as CADir/mitm-ca.pem and, after the system roots, as
// CADir/ca-bundle.pem: the files the CA variables in the run's env name. Both are root's and 0644 in a
// sticky world-writable directory, so every exec reads them and none replaces them. No CA, no files.
func (s *Server) writeRunCA(pem string) error {
	if pem == "" || s.CADir == "" {
		return nil
	}
	// Both files go through one descriptor of the directory, which openCADir verified before it changed its mode.
	fd, err := openCADir(s.anchor(), s.CADir)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(fd) }()
	ca := []byte(strings.TrimRight(pem, "\n") + "\n")
	if err := replaceInDir(fd, s.CADir, "mitm-ca.pem", 0o644, func(f *os.File) error {
		_, err := f.Write(ca)
		return err
	}); err != nil {
		return err
	}
	roots := s.SystemRoots
	if roots == "" {
		roots = SystemRoots
	}
	return writeCAFull(roots, ca, fd, s.CADir, "ca-bundle.pem")
}

// signalAgent sends sig to the latest detached exec's process group: the harness and every process
// it started that stayed in its group. A process that left the group (setsid) is not reached. A request
// the fence drops (PauseFence) is answered 409 and signals nothing.
func (s *Server) signalAgent(w http.ResponseWriter, r *http.Request, sig unix.Signal) {
	var in AgentSignal
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<10)).Decode(&in); err != nil && !errors.Is(err, io.EOF) {
		http.Error(w, "bad request: "+err.Error(), http.StatusBadRequest)
		return
	}
	if code, msg := s.signalLatest(in.Generation, sig); code != http.StatusOK {
		http.Error(w, msg, code)
		return
	}
	writeJSON(w, AgentSignalResult{FencedPause: in.Generation > 0})
}

// signalLatest holds one lock from the choice of the exec through the fence's check, its write and the
// signal, so no other pause or resume, and no new exec, comes between them. The fence is written before
// the signal: once a generation is let through, an older request stays dropped even when its signal
// fails, and the same request sent again acts.
func (s *Server) signalLatest(gen int64, sig unix.Signal) (int, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d := s.execs[s.latest]
	if d == nil || !d.state().Running || d.hasExited() {
		return http.StatusNotFound, "no agent is running"
	}
	next := s.fence
	if !next.Admit(gen, sig == unix.SIGCONT) {
		if gen == 0 {
			return http.StatusConflict, ReasonStaleUnfencedResume + ": a resume with no generation came after one with a generation; the agent stays paused"
		}
		return http.StatusConflict, "a newer pause or resume has reached the agent"
	}
	if gen == 0 && next.Generation > 0 {
		slog.Warn("guest agent: obeyed a pause with no generation after one with a generation", "generation", next.Generation)
	}
	if next != s.fence {
		if err := writeFence(s.MarkerDir, next); err != nil {
			return http.StatusInternalServerError, "keep the order of pauses: " + err.Error()
		}
		s.fence = next
	}
	signal := s.signal
	if signal == nil {
		signal = func(pgid int, sig unix.Signal) error { return unix.Kill(-pgid, sig) }
	}
	if err := signal(d.pid, sig); err != nil {
		return http.StatusInternalServerError, "signal the agent: " + err.Error()
	}
	return http.StatusOK, ""
}

// fenceFile, in the marker directory, keeps the PauseFence across a restart of the agent's service.
const fenceFile = "wardyn-pause-fence"

// readFence reads the fence the marker directory keeps; none is the zero fence of a fresh boot.
func readFence(dir string) (PauseFence, error) {
	var f PauseFence
	fh, err := os.OpenFile(filepath.Join(dir, fenceFile), os.O_RDONLY|unix.O_NOFOLLOW, 0)
	if errors.Is(err, os.ErrNotExist) {
		return f, nil
	}
	if err != nil {
		return f, err
	}
	defer fh.Close()
	return f, json.NewDecoder(io.LimitReader(fh, 1<<10)).Decode(&f)
}

// writeFence replaces the kept fence with f, whole or not at all.
func writeFence(dir string, f PauseFence) error {
	b, err := json.Marshal(f)
	if err != nil {
		return err
	}
	path := filepath.Join(dir, fenceFile)
	tmp := path + ".tmp"
	_ = os.Remove(tmp)
	fh, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL|unix.O_NOFOLLOW, 0o600)
	if err != nil {
		return err
	}
	_, err = fh.Write(b)
	if cerr := fh.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		_ = os.Remove(tmp)
	}
	return err
}

// writeFile writes a managed file: created fresh (an existing one is replaced, never followed), root's
// unless AgentOwned, with exactly its mode, through the directory's descriptors: a link, or anything but a
// directory, among its parents refuses the write (writePinned). The image's /etc, /var and /tmp are
// directories, so no system alias is resolved.
func (s *Server) writeFile(f File) error {
	if !filepath.IsAbs(f.Path) || filepath.Clean(f.Path) != f.Path {
		return fmt.Errorf("managed file %q is not a clean absolute path", f.Path)
	}
	if strings.Contains(f.Path, "..") {
		return fmt.Errorf("managed file %q has \"..\" in its path", f.Path)
	}
	if err := ceilingParents(s.Root, filepath.Dir(f.Path)); err != nil {
		return err
	}
	return writePinned(s.anchor(), f.Path, f.Mode.Perm(), func(fh *os.File) error {
		if _, err := fh.Write(f.Content); err != nil {
			return err
		}
		if f.AgentOwned && s.Cred != nil {
			return fh.Chown(int(s.Cred.Uid), int(s.Cred.Gid))
		}
		return nil
	})
}

// anchor is the directory a write's walk starts at: Root, or "/".
func (s *Server) anchor() string { return cmp.Or(s.Root, "/") }

// errRestarted is the refusal of an exec after the agent restarted: its Init marker is there, but its
// memory of the run's env is not, and an exec would run without the proxy, the CA and the secrets.
var errRestarted = errors.New("the guest agent restarted and lost the run's environment; end this run and start a new one")

func (s *Server) command(er ExecRequest) (*exec.Cmd, error) {
	if len(er.Argv) == 0 {
		return nil, errors.New("an exec needs argv")
	}
	s.mu.Lock()
	if !s.inited {
		if _, err := os.Lstat(filepath.Join(s.MarkerDir, "wardyn-guest-init")); err == nil {
			s.mu.Unlock()
			return nil, errRestarted
		}
	}
	env := append([]string{"HOME=" + s.Home, "PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin", "LANG=C.UTF-8"}, s.env...)
	s.mu.Unlock()
	if er.TTY {
		env = append(env, "TERM=xterm-256color")
	}
	cmd := exec.Command(er.Argv[0], er.Argv[1:]...)
	cmd.Env = append(env, er.Env...)
	if st, err := os.Stat(filepath.Join(s.Home, "work")); err == nil && st.IsDir() {
		cmd.Dir = filepath.Join(s.Home, "work")
	} else if s.Home != "" {
		cmd.Dir = s.Home
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Credential: s.Cred}
	return cmd, nil
}

func (s *Server) handleExec(w http.ResponseWriter, r *http.Request) {
	typ, payload, err := ReadFrame(r.Body)
	if err != nil || typ != FrameSpec {
		http.Error(w, "the first frame must be the exec spec", http.StatusBadRequest)
		return
	}
	var er ExecRequest
	if err := json.Unmarshal(payload, &er); err != nil {
		http.Error(w, "bad exec spec: "+err.Error(), http.StatusBadRequest)
		return
	}
	cmd, err := s.command(er)
	if err != nil {
		code := http.StatusBadRequest
		if errors.Is(err, errRestarted) {
			code = http.StatusConflict
		}
		http.Error(w, err.Error(), code)
		return
	}
	rc := http.NewResponseController(w)
	_ = rc.EnableFullDuplex()
	w.WriteHeader(http.StatusOK)
	_ = rc.Flush()
	out := &frameWriter{w: w, rc: rc}
	if er.Detach {
		id, err := s.startDetached(cmd, er)
		if err != nil {
			_ = out.frame(FrameError, []byte(err.Error()))
			return
		}
		_ = out.frame(FrameStarted, []byte(id))
		return
	}
	code, err := s.runAttached(r, cmd, er, out)
	if err != nil {
		_ = out.frame(FrameError, []byte(err.Error()))
		return
	}
	_ = out.frame(FrameExit, int32Payload(code))
}

type frameWriter struct {
	mu sync.Mutex
	w  io.Writer
	rc *http.ResponseController
}

func (f *frameWriter) frame(typ byte, p []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := WriteFrame(f.w, typ, p); err != nil {
		return err
	}
	return f.rc.Flush()
}

// stream copies r to the session as frames of typ.
func (f *frameWriter) stream(typ byte, r io.Reader) {
	buf := make([]byte, 32<<10)
	for {
		n, err := r.Read(buf)
		if n > 0 && f.frame(typ, buf[:n]) != nil {
			return
		}
		if err != nil {
			return
		}
	}
}

// runAttached runs cmd with the session's stdin and streams its output; a cancelled session (the
// runner closed it, or the connection went) kills the process group.
func (s *Server) runAttached(r *http.Request, cmd *exec.Cmd, er ExecRequest, out *frameWriter) (int, error) {
	var ptmx *os.File
	var stdin io.WriteCloser
	var copies sync.WaitGroup
	if er.TTY {
		master, slave, err := openPTY(er.Cols, er.Rows)
		if err != nil {
			return 0, err
		}
		ptmx = master
		defer master.Close()
		cmd.Stdin, cmd.Stdout, cmd.Stderr = slave, slave, slave
		cmd.SysProcAttr.Setctty = true
		err = cmd.Start()
		slave.Close()
		if err != nil {
			return 0, err
		}
		stdin = master
		copies.Add(1)
		go func() { defer copies.Done(); out.stream(FrameStdout, master) }()
	} else {
		in, err := cmd.StdinPipe()
		if err != nil {
			return 0, err
		}
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			return 0, err
		}
		stderr, err := cmd.StderrPipe()
		if err != nil {
			return 0, err
		}
		if err := cmd.Start(); err != nil {
			return 0, err
		}
		stdin = in
		copies.Add(2)
		go func() { defer copies.Done(); out.stream(FrameStdout, stdout) }()
		go func() { defer copies.Done(); out.stream(FrameStderr, stderr) }()
	}
	pgid := cmd.Process.Pid
	exited := make(chan struct{})
	go func() {
		select {
		case <-r.Context().Done():
			// Only while the process is ours: after Wait its group id could name someone else's.
			_ = unix.Kill(-pgid, unix.SIGKILL)
		case <-exited:
		}
	}()
	go func() {
		for {
			typ, p, err := ReadFrame(r.Body)
			if err != nil {
				if ptmx == nil {
					_ = stdin.Close()
				}
				return
			}
			switch typ {
			case FrameStdin:
				_, _ = stdin.Write(p)
			case FrameStdinClose:
				if ptmx != nil {
					_, _ = ptmx.Write([]byte{4}) // ^D: a terminal has no half-close
				} else {
					_ = stdin.Close()
				}
			case FrameResize:
				if cols, rows, err := readUint16Pair(p); err == nil && ptmx != nil {
					_ = setWinsize(ptmx, cols, rows)
				}
			}
		}
	}()
	if ptmx == nil {
		// Pipe readers must reach EOF before Wait closes them.
		copies.Wait()
	}
	err := cmd.Wait()
	close(exited)
	if ptmx != nil {
		// The master reads EIO once the last slave holder is gone; finish draining first.
		copies.Wait()
	}
	return exitCode(cmd, err)
}

func exitCode(cmd *exec.Cmd, err error) (int, error) {
	var ee *exec.ExitError
	if err != nil && !errors.As(err, &ee) {
		return 0, err
	}
	ws, ok := cmd.ProcessState.Sys().(syscall.WaitStatus)
	if ok && ws.Signaled() {
		return 128 + int(ws.Signal()), nil
	}
	return cmd.ProcessState.ExitCode(), nil
}

// startDetached starts cmd with its output (stdout and stderr together) in a file of OutDir, on a
// terminal when er asks for one. It is done when the process exits, not when everything that inherited
// its output has let go: the process group is then killed, and the output drains for drainWait more.
func (s *Server) startDetached(cmd *exec.Cmd, er ExecRequest) (string, error) {
	s.mu.Lock()
	s.counter++
	id := strconv.Itoa(s.counter)
	s.mu.Unlock()
	// The counter starts again with the agent, and OutDir may hold an earlier boot's or a forked run's files.
	f, err := os.CreateTemp(s.OutDir, "exec-"+id+"-*.log")
	if err != nil {
		return "", err
	}
	var src, child *os.File // the end the drain reads, and the end the process gets
	if er.TTY {
		src, child, err = openPTY(er.Cols, er.Rows)
		if err == nil {
			cmd.Stdin, cmd.Stdout, cmd.Stderr = child, child, child
			cmd.SysProcAttr.Setctty = true
		}
	} else {
		src, child, err = os.Pipe()
		if err == nil {
			cmd.Stdout, cmd.Stderr = child, child
		}
	}
	if err != nil {
		f.Close()
		return "", err
	}
	if err := cmd.Start(); err != nil {
		f.Close()
		src.Close()
		child.Close()
		return "", err
	}
	child.Close()
	d := &detached{id: id, pid: cmd.Process.Pid, path: f.Name(), changed: make(chan struct{})}
	s.mu.Lock()
	if s.execs == nil {
		s.execs = map[string]*detached{}
	}
	s.execs[id] = d
	s.latest = id
	s.mu.Unlock()
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		s.drain(src, f, d)
	}()
	go func() {
		code, err := reapAndKillGroup(cmd, d)
		if err != nil {
			code = -1
		}
		select {
		case <-drained:
		case <-time.After(drainWait):
			src.Close() // a holder outside the group; keep what was read
			select {
			case <-drained:
			case <-time.After(time.Second):
			}
		}
		src.Close()
		d.mu.Lock()
		d.done, d.code = true, code
		d.mu.Unlock()
		d.notify()
	}()
	return id, nil
}

// reapAndKillGroup waits for cmd's process to exit, kills what is left of its process group while the
// exited process still holds the group id (it is reaped only after), and returns its exit code.
func reapAndKillGroup(cmd *exec.Cmd, d *detached) (int, error) {
	pid := cmd.Process.Pid
	var info unix.Siginfo
	for {
		err := unix.Waitid(unix.P_PID, pid, &info, unix.WEXITED|unix.WNOWAIT, nil)
		if err != unix.EINTR {
			break
		}
	}
	_ = unix.Kill(-pid, unix.SIGKILL)
	d.mu.Lock()
	d.exited = true
	d.mu.Unlock()
	return exitCode(cmd, cmd.Wait())
}

// drain copies src to the exec's output file until src ends, keeping at most the output cap and ending
// the file with a line that says so when it drops the rest. It reads on past the cap so the process
// never blocks on a full pipe.
func (s *Server) drain(src io.Reader, f *os.File, d *detached) {
	defer f.Close()
	limit := s.OutputCap
	if limit <= 0 {
		limit = DefaultOutputCap
	}
	var written int64
	var truncated bool
	buf := make([]byte, 32<<10)
	for {
		n, rerr := src.Read(buf)
		if n > 0 && !truncated {
			chunk := buf[:n]
			if written+int64(n) > limit {
				chunk = chunk[:limit-written]
				truncated = true
			}
			if _, err := f.Write(chunk); err != nil {
				slog.Error("guest agent: detached output write", "id", d.id, "err", err)
			}
			written += int64(len(chunk))
			if truncated {
				unit := fmt.Sprintf("%d bytes", limit)
				if limit%(1<<20) == 0 {
					unit = fmt.Sprintf("%d MiB", limit>>20)
				}
				_, _ = fmt.Fprintf(f, "\n[output truncated at %s]\n", unit)
			}
			d.notify()
		}
		if rerr != nil {
			return
		}
	}
}

// handleOutput streams a detached exec's output from offset until it has exited and all of it is sent.
func (s *Server) handleOutput(w http.ResponseWriter, r *http.Request) {
	d := s.lookup(r.PathValue("id"))
	if d == nil {
		http.Error(w, "no such exec", http.StatusNotFound)
		return
	}
	offset, err := strconv.ParseInt(r.URL.Query().Get("offset"), 10, 64)
	if err != nil || offset < 0 {
		http.Error(w, "offset must be a byte count", http.StatusBadRequest)
		return
	}
	f, err := os.Open(d.path)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	defer f.Close()
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	rc := http.NewResponseController(w)
	w.WriteHeader(http.StatusOK)
	_ = rc.Flush()
	buf := make([]byte, 32<<10)
	for {
		d.mu.Lock()
		changed, done := d.changed, d.done
		d.mu.Unlock()
		for {
			n, err := f.Read(buf)
			if n > 0 {
				if _, werr := w.Write(buf[:n]); werr != nil {
					return
				}
				_ = rc.Flush()
			}
			if err != nil {
				break
			}
		}
		if done {
			return
		}
		select {
		case <-changed:
		case <-r.Context().Done():
			return
		}
	}
}

func openPTY(cols, rows uint16) (*os.File, *os.File, error) {
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, err
	}
	n, err := unix.IoctlGetUint32(int(master.Fd()), unix.TIOCGPTN)
	if err == nil {
		err = unix.IoctlSetPointerInt(int(master.Fd()), unix.TIOCSPTLCK, 0)
	}
	if err == nil && cols > 0 && rows > 0 {
		err = setWinsize(master, cols, rows)
	}
	if err != nil {
		master.Close()
		return nil, nil, err
	}
	slave, err := os.OpenFile("/dev/pts/"+strconv.FormatUint(uint64(n), 10), os.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		master.Close()
		return nil, nil, err
	}
	return master, slave, nil
}

func setWinsize(f *os.File, cols, rows uint16) error {
	return unix.IoctlSetWinsize(int(f.Fd()), unix.TIOCSWINSZ, &unix.Winsize{Col: cols, Row: rows})
}

// MountVirtiofs is Server.Mount in a guest: the share's tag at its target, nosuid and nodev, read-only
// when asked. A missing target is made; one that is a link, or under one, is refused (pinnedDir).
func MountVirtiofs(m Mount) error {
	if !strings.HasPrefix(m.Tag, "wardyn") || !filepath.IsAbs(m.Target) {
		return fmt.Errorf("refusing share %q at %q", m.Tag, m.Target)
	}
	fd, err := pinnedDir("/", filepath.Clean(m.Target))
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(fd) }()
	flags := uintptr(unix.MS_NOSUID | unix.MS_NODEV)
	if m.ReadOnly {
		flags |= unix.MS_RDONLY
	}
	return unix.Mount(m.Tag, fdPath(fd), "virtiofs", flags, "")
}

// fdPath names the open directory fd for mount(2), which then mounts over that directory whatever the path it
// was opened by leads to by now.
func fdPath(fd int) string { return "/proc/self/fd/" + strconv.Itoa(fd) }
