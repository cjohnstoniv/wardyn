// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package guestagent

import (
	"bytes"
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
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/cjohnstoniv/wardyn/internal/javatrust"
)

// Server is the macOS guest agent's HTTP handler: the Linux server's requests (server_linux.go) on
// macOS. It differs where macOS does: folder shares are mounted before the marker (MacShares), no sign-in
// tmpfs (the guest keeps its keychain and browser profiles on the run's disk, so Init answers
// SignInsRunDisk and refuses a read-only store it cannot make), the proxy CA reaches the tools through
// their environment, and the desktop is the guest's Screen Sharing (Desktop). The zero value is not
// usable; set every field except Desktop.
type Server struct {
	Version string
	// Cred is who execs run as; nil runs them as the agent's own user (tests only: in a guest the
	// command sets the agent user).
	Cred *syscall.Credential
	// Home is the exec user's home, its HOME and its working directory when it exists.
	Home string
	// User is the exec user's account name, for USER and LOGNAME.
	User string
	// OutDir holds detached execs' output files. macOS clears /var/run at boot.
	OutDir string
	// MarkerDir holds the marker of this boot's Init and the order of its pauses (PauseFence)
	// (/var/run: both outlive an agent restart and a reboot clears them).
	MarkerDir string
	// Desktop is the guest's Screen Sharing; nil sets none up (tests only).
	Desktop *Desktop
	// ToolsDial is how the agent's tools-port dial ended (ServeTools), answered as GET /v1/dial/tools;
	// nil serves no such request. The tools requests themselves are never served here.
	ToolsDial *ToolsDialRecord
	// TrustRunCA trusts Init.RunCA in the System keychain (MacKeychain.TrustRunCA); nil tries
	// nothing (tests only).
	TrustRunCA func(ctx context.Context, runCA string) (status, reason string)
	// Mount mounts one folder share (MacShares.Mount); nil refuses an Init that names one.
	Mount func(context.Context, Mount) error
	// Disk attaches one disk drive (MacDisks.Attach); nil refuses an Init that names one.
	Disk func(context.Context, Disk) error
	// ScreenLockOff turns the agent account's screen lock off (ScreenLock.Off), once at Init; nil does
	// nothing (tests only). It never fails the Init.
	ScreenLockOff func(context.Context) bool
	// Scrub removes what a run wrote (MacScrub.Scrub), at POST /v1/scrub; nil answers that request
	// 501 (tests only).
	Scrub func(ctx context.Context, when string) ScrubReport
	// EndAgent ends every process of the agent account, its desktop session included (AgentProcesses.End),
	// and says how many were running; the stop scrub runs it before and after Scrub (stopScrub). nil ends
	// none, and the stop scrub then reports failed.
	EndAgent func(ctx context.Context) (int, error)
	// Guest is the guest agent's own context, which ends when the guest goes down. After a stop scrub the
	// agent account is kept ended until then (keepEnded); nil keeps nothing ended (tests only).
	Guest context.Context
	// RecordMCPTables records Init's Codex MCP table names for a later scrub
	// (MacScrub.RecordMCPTables); nil records none (tests only). It never fails the Init.
	RecordMCPTables func(env ...map[string]string) error
	// JavaRun runs one prepared command of the Java trust builder (javatrust); nil is cmd.Run. Tests record it.
	JavaRun func(cmd *exec.Cmd) error
	// JavaWorkDir makes the agent account's Java trust directory (macJavaWorkDir); nil is that function.
	JavaWorkDir func(root string, uid, gid uint32) error
	// JavaDirCheck checks it without creating it, for an Init that only cleans (macJavaCheck); nil is that function.
	JavaDirCheck func(root string, uid uint32) (bool, error)
	// Root is the directory the managed files and the CA bundle are written under (MacScrub.Root's counterpart);
	// "" is /. Tests only: a non-root test run cannot make /Users/agent.
	Root string
	// BootScrub is this boot's scrub, which ran before the agent served; Init answers it once.
	BootScrub *ScrubReport

	// signal signals a process group; nil is kill(2) (tests hold or fail it).
	signal func(pgid int, sig unix.Signal) error
	// startProc starts an exec's process; nil is cmd.Start (tests hold it).
	startProc func(*exec.Cmd) error

	mu      sync.Mutex
	fence   PauseFence // the order of pauses and resumes, as the marker directory keeps it
	inited  bool
	env     []string // Init's Env and SecretEnv, KEY=VALUE
	execs   map[string]*detached
	latest  string
	counter int

	// stopping is set by the stop scrub: the run's settings are gone, so no Init or exec starts.
	stopping bool
	// starts holds every exec's process start against the stop scrub, which closes it before it removes anything.
	starts startFence
	// stopCtx ends with the stop scrub, so the GUI settings step does not outlive the run's settings.
	stopOnce   sync.Once
	keepOnce   sync.Once
	stopCtx    context.Context
	stopCancel context.CancelFunc
}

type detached struct {
	id   string
	pid  int // its own session and process group (Setsid), which pause and resume signal
	path string
	mu   sync.Mutex
	done bool
	code int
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
	mux.HandleFunc("GET /v1/ready", func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, Ready{Version: s.Version, TrustDir: true}) })
	mux.HandleFunc("POST /v1/init", s.handleInit)
	mux.HandleFunc("POST /v1/scrub", s.handleScrub)
	mux.HandleFunc("POST /v1/exec", s.handleExec)
	mux.HandleFunc("GET /v1/exec/{id}", func(w http.ResponseWriter, r *http.Request) {
		if d := s.lookup(r.PathValue("id")); d != nil {
			writeJSON(w, d.state())
			return
		}
		http.Error(w, "no such exec", http.StatusNotFound)
	})
	mux.HandleFunc("GET /v1/exec/{id}/output", s.handleOutput)
	if s.ToolsDial != nil {
		mux.Handle("GET /v1/dial/tools", s.ToolsDial)
	}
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
	// A runner that predates the trust directory names the run's CA by its old path; nothing is written yet.
	files, err := canonicalCAFiles(in.Files)
	if err != nil {
		http.Error(w, "bad init: "+err.Error(), http.StatusUnprocessableEntity)
		return
	}
	in.Files = files
	// The agent account reads the trust directory's files through system directories Wardyn never changes: one
	// it cannot search refuses the Init here, before anything is written.
	for _, f := range in.Files {
		if filepath.Dir(f.Path) == MacTrustDir {
			if err := trustReachable(cmp.Or(s.Root, "/"), MacTrustDir, s.Cred); err != nil {
				http.Error(w, "bad init: "+err.Error(), http.StatusUnprocessableEntity)
				return
			}
			break
		}
	}
	// A run with a desktop starts only once the agent account is at the console. Auto-login runs once per
	// boot, so a guest still at the login window when the wait ends stays there: the run fails with that
	// reason instead of running with a desktop nobody can sign in to. Nothing is written before.
	if s.Desktop != nil && s.Cred != nil && in.DesktopPassword != "" && !in.SignInsOff {
		if err := s.Desktop.awaitAgentConsole(r.Context(), s.Cred.Uid, bootTime()); err != nil {
			http.Error(w, err.Error(), http.StatusServiceUnavailable)
			return
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopping {
		http.Error(w, errStopping.Error(), http.StatusConflict)
		return
	}
	if s.inited {
		http.Error(w, "the sandbox is already initialised", http.StatusConflict)
		return
	}
	// Mounted before the marker: a share that fails refuses the Init and writes no marker.
	for _, m := range in.Mounts {
		if s.Mount == nil {
			http.Error(w, "this agent cannot mount folder shares", http.StatusUnprocessableEntity)
			return
		}
		if err := s.Mount(r.Context(), m); err != nil {
			http.Error(w, fmt.Sprintf("the shared folder at %s: %v", m.Target, err), http.StatusUnprocessableEntity)
			return
		}
	}
	for _, d := range in.Disks {
		if s.Disk == nil {
			http.Error(w, "this agent cannot attach disk drives", http.StatusUnprocessableEntity)
			return
		}
		if err := s.Disk(r.Context(), d); err != nil {
			http.Error(w, fmt.Sprintf("the disk drive at %s: %v", d.Target, err), http.StatusUnprocessableEntity)
			return
		}
	}
	// 0.10.0 cannot make a macOS keychain read-only, so a run that wants no sign-ins kept gets no
	// desktop: no password is set, and the tunnel refuses. It still runs agent-only. This is
	// first, so an Init that fails while writing leaves the desktop off.
	if in.SignInsOff && s.Desktop != nil {
		s.Desktop.Disable()
	}
	marker, err := os.OpenFile(filepath.Join(s.MarkerDir, initMarkerFile), os.O_WRONLY|os.O_CREATE|os.O_EXCL|unix.O_NOFOLLOW, 0o600)
	if err != nil {
		http.Error(w, "the sandbox is already initialised", http.StatusConflict)
		return
	}
	_ = marker.Close()
	res := InitResult{SignIns: SignInsRunDisk, Scrub: s.BootScrub}
	if s.Desktop != nil {
		res.DesktopPasswordSet = new(bool)
	}
	// The agent config installer stages in ~/.wardyn and records its outcome there, as the agent. It does not
	// fail the Init: a run without it installs no drive's agent config, and says so.
	if s.Cred != nil {
		if err := agentWardynDir(cmp.Or(s.Root, "/"), MacAgentHome, s.Cred.Uid, s.Cred.Gid); err != nil {
			slog.Warn("guest agent: ~/.wardyn could not be given to the agent account; no drive's agent config installs", "err", err)
		}
	}
	for _, f := range in.Files {
		if err := s.writeFile(f); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	}
	ca := caEnvFor(in.Files)
	if ca != nil {
		if err := s.buildCA(in.Files); err != nil {
			http.Error(w, "the CA bundle: "+err.Error(), http.StatusInternalServerError)
			return
		}
	}
	envCA := ca
	if opt, ok := s.buildJavaTrust(r.Context(), in); ok {
		envCA = append(slices.Clone(ca), "JAVA_TOOL_OPTIONS="+opt)
	}
	s.env = initEnv(in.Env, in.SecretEnv, envCA)
	if s.RecordMCPTables != nil {
		if err := s.RecordMCPTables(in.Env, in.SecretEnv); err != nil {
			slog.Warn("guest agent: the run's MCP tables are not recorded for the scrub", "err", err)
		}
	}
	// Before Init answers, so before the host starts any agent process. A CA that is not trusted
	// does not fail the Init: the answer says so, and the run goes on its CA bundle.
	if in.RunCA != "" && s.TrustRunCA != nil {
		res.KeychainTrust, res.KeychainTrustReason = s.TrustRunCA(r.Context(), in.RunCA)
	}
	if s.Desktop != nil {
		*res.DesktopPasswordSet = s.initDesktop(r.Context(), in.Env, in.SecretEnv, ca, in.DesktopPassword, !in.SignInsOff)
	}
	if s.ScreenLockOff != nil {
		s.ScreenLockOff(r.Context())
	}
	s.inited = true
	writeJSON(w, res)
}

// buildJavaTrust runs the Java trust builder as the agent account on every Init: it removes what a previous start left
// in its directory and, when the run carries a CA and the switch is on, builds this run's store from the JDK
// java_home names. Root only makes or checks the agent's directory, through descriptors (macJavaWorkDir, macJavaCheck),
// and nothing in the agent's home. A path the descriptor walk refuses, or cannot make, gets no access at all: no
// builder runs. A clean-only Init checks the existing directory the same way, without creating anything, and skips the
// builder when there is none. It reports the JAVA_TOOL_OPTIONS value to export when the store was published for this
// Init, and never fails the Init.
func (s *Server) buildJavaTrust(ctx context.Context, in Init) (string, bool) {
	boot, err := javaTrustBoot()
	if err != nil {
		javaWarn()
		return "", false
	}
	var certs []*x509.Certificate
	if in.Env[javaTrustOffEnv] != "off" {
		for _, f := range in.Files {
			if f.Path == MacCABundlePath {
				certs = javaTrustCerts(string(f.Content))
			}
		}
	}
	uid, gid := uint32(os.Getuid()), uint32(os.Getgid())
	if s.Cred != nil {
		uid, gid = s.Cred.Uid, s.Cred.Gid
	}
	if len(certs) > 0 {
		mk := s.JavaWorkDir
		if mk == nil {
			mk = macJavaWorkDir
		}
		if err := mk(MacJavaRoot, uid, gid); err != nil {
			slog.Warn("guest agent: the Java trust directory could not be prepared; JVM clients trust only the JDK's roots")
			return "", false
		}
	} else {
		check := s.JavaDirCheck
		if check == nil {
			check = macJavaCheck
		}
		present, err := check(MacJavaRoot, uid)
		if err != nil {
			slog.Warn("guest agent: the Java trust directory is not safe to clean; it is left alone")
			return "", false
		}
		if !present {
			return "", false
		}
	}
	keytool := ""
	if len(certs) > 0 {
		// Never /usr/bin/keytool: on macOS it is a stub that prompts to install Java. A machine with no JDK is
		// normal: the probe's failure is not reported, and the builder then only cleans.
		env0, err := javaTrustEnv(s.Home, boot, in.Env, nil, "")
		if err != nil {
			javaWarn()
			return "", false
		}
		jctx, cancel := context.WithTimeout(ctx, javaHomeBound)
		cmd := javaTrustCmd(jctx, s.Home, s.Cred, env0, "/usr/libexec/java_home")
		var out bytes.Buffer
		cmd.Stdout = &out
		if runJavaQuiet(s.JavaRun, cmd) == nil {
			if h := strings.TrimSpace(out.String()); h != "" {
				keytool = h + "/bin/keytool"
			}
		}
		cancel()
		if keytool == "" {
			certs = nil
		}
	}
	env, err := javaTrustEnv(s.Home, boot, in.Env, certs, keytool)
	if err != nil {
		javaWarn()
		return "", false
	}
	bctx, cancel := context.WithTimeout(ctx, javaTrustBound)
	defer cancel()
	if !runJavaTrust(s.JavaRun, javaTrustCmd(bctx, s.Home, s.Cred, env, "/bin/sh", "-c", macJavaScript())) || len(certs) == 0 {
		return "", false
	}
	return javatrust.Merge(in.Env, in.SecretEnv, MacJavaTrustPath)
}

// errStopping refuses an Init or an exec after the stop scrub.
var errStopping = errors.New("the sandbox is stopping: its run's settings are removed")

// errRestarted is the refusal of an exec after the agent restarted: its Init marker is there, but its
// memory of the run's env is not, and an exec would run without the proxy, the CA and the secrets.
var errRestarted = errors.New("the guest agent restarted and lost the run's environment; end this run and start a new one")

// handleScrub runs the stop scrub. It first closes the agent to Init and execs, so nothing starts on
// a guest whose walls and CA are gone; it does not hold the lock while the scrub runs.
func (s *Server) handleScrub(w http.ResponseWriter, r *http.Request) {
	if s.Scrub == nil {
		http.Error(w, "this agent cannot scrub", http.StatusNotImplemented)
		return
	}
	s.mu.Lock()
	s.stopping = true
	s.mu.Unlock()
	// An exec admitted before stopping may not have started its process yet: wait for one already
	// starting, and refuse the rest, so none begins on the scrubbed guest and writes back what it removed.
	s.starts.close(errStopping)
	s.sessionCtx()
	s.stopCancel()
	// A program of the run already running, in an exec or on the desktop, could write back what the scrub
	// removes: the account is ended first, and the scrub is done only when none of it ran at its end.
	rep := stopScrub(r.Context(), s.EndAgent, s.Scrub)
	// What starts as the agent account after this answer would run until the power-off.
	if s.Guest != nil && s.EndAgent != nil {
		s.keepOnce.Do(func() { go keepEnded(s.Guest, s.EndAgent) })
	}
	writeJSON(w, rep)
}

// path is p under the server's Root.
func (s *Server) path(p string) string { return filepath.Join(cmp.Or(s.Root, "/"), p) }

// buildCA writes MacCAFullPath from the system roots and the CA Init has just written.
func (s *Server) buildCA(files []File) error {
	for _, f := range files {
		if f.Path == MacCABundlePath {
			b, err := caFullBundle(s.path(MacSystemRoots), f.Content)
			if err != nil {
				return err
			}
			return s.writeTrust(filepath.Base(MacCAFullPath), 0o644, func(fh *os.File) error {
				_, err := fh.Write(b)
				return err
			})
		}
	}
	return nil
}

// writeTrust writes name in MacTrustDir, root's, with mode perm, through descriptors (writeTrusted): under Root the
// walk starts at Root; otherwise at "/".
func (s *Server) writeTrust(name string, perm os.FileMode, fill func(*os.File) error) error {
	return writeTrusted(cmp.Or(s.Root, "/"), MacTrustDir, name, perm, s.Cred, fill)
}

// writePinned writes the guest path p, root's, with mode perm, through descriptors: no link on p's parents
// redirects it (writePinned, pinnedDir). Under Root the walk starts at Root; otherwise at "/", with a leading
// /etc, /var or /tmp spelled through /private.
func (s *Server) writePinned(p string, perm os.FileMode, fill func(*os.File) error) error {
	if s.Root != "" {
		return writePinned(s.Root, p, perm, fill)
	}
	return writePinned("/", resolveSystemLinks(p), perm, fill)
}

// initDesktop sets the run's VNC password (pw, from Init), adds the agent account to Screen Sharing's access list
// when the base has one, and gives the run's non-secret settings to the
// shells and the desktop session (StartSessionEnv), and says whether the password is set. Neither fails
// the Init: a run without them is agent-only or sees certificate errors in GUI apps, and
// InitResult.DesktopPasswordSet says which. The GUI session's part runs on after Init answers, until the
// agent account is at the console or the stop scrub cancels it. secret is passed only so StartSessionEnv
// can drop a colliding key: its values never reach a shell or the session. The log lines name the step
// and never the password.
func (s *Server) initDesktop(ctx context.Context, env, secret map[string]string, ca []string, pw string, desktop bool) bool {
	set := false
	if desktop {
		s.Desktop.AllowScreenSharing(ctx, s.User)
		if err := s.Desktop.SetRunPassword(ctx, pw); err != nil {
			slog.Warn("guest agent: no desktop password for this run", "err", err)
		} else {
			set = true
		}
	}
	uid := uint32(0)
	if s.Cred != nil {
		uid = s.Cred.Uid
	}
	s.Desktop.StartSessionEnv(s.sessionCtx(), SessionEnvPaths{}, uid, env, secret, ca)
	return set
}

// bootTime is when the guest booted (kern.boottime), or now when it cannot be read.
func bootTime() time.Time {
	tv, err := unix.SysctlTimeval("kern.boottime")
	if err != nil {
		return time.Now()
	}
	return time.Unix(tv.Unix())
}

// sessionCtx is the context of the GUI settings step, ended by the stop scrub.
func (s *Server) sessionCtx() context.Context {
	s.stopOnce.Do(func() { s.stopCtx, s.stopCancel = context.WithCancel(context.Background()) })
	return s.stopCtx
}

// signalAgent sends sig to the latest detached exec's process group: the harness and every process
// it started that stayed in its group. A process that left the group (setsid) is not reached. A request
// the fence drops (PauseFence) is answered 409 and signals nothing, as on Linux.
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
	if d == nil || !d.state().Running {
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
const fenceFile = pauseFenceFile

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
// unless AgentOwned, with exactly its mode. A file in the trust directory is root's and 0644 whatever the
// runner asked: the agent reads it and cannot change it.
func (s *Server) writeFile(f File) error {
	if !filepath.IsAbs(f.Path) || filepath.Clean(f.Path) != f.Path {
		return fmt.Errorf("managed file %q is not a clean absolute path", f.Path)
	}
	if strings.Contains(f.Path, "..") {
		return fmt.Errorf("managed file %q has \"..\" in its path", f.Path)
	}
	if filepath.Dir(f.Path) == MacTrustDir {
		return s.writeTrust(filepath.Base(f.Path), 0o644, func(fh *os.File) error {
			_, err := fh.Write(f.Content)
			return err
		})
	}
	fill := func(fh *os.File) error {
		if _, err := fh.Write(f.Content); err != nil {
			return err
		}
		if f.AgentOwned && s.Cred != nil {
			return fh.Chown(int(s.Cred.Uid), int(s.Cred.Gid))
		}
		return nil
	}
	return s.writePinned(f.Path, f.Mode.Perm(), fill)
}

func (s *Server) command(er ExecRequest) (*exec.Cmd, error) {
	if len(er.Argv) == 0 {
		return nil, errors.New("an exec needs argv")
	}
	s.mu.Lock()
	if s.stopping {
		s.mu.Unlock()
		return nil, errStopping
	}
	// launchd starts this agent again after it ends, with none of the run's settings Init gave it.
	if !s.inited {
		if _, err := os.Lstat(filepath.Join(s.MarkerDir, initMarkerFile)); err == nil {
			s.mu.Unlock()
			return nil, errRestarted
		}
	}
	env := append([]string{"HOME=" + s.Home, "USER=" + s.User, "LOGNAME=" + s.User, "PATH=/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin", "LANG=en_US.UTF-8"}, s.env...)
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
	if errors.Is(err, errStopping) || errors.Is(err, errRestarted) {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	rc := http.NewResponseController(w)
	_ = rc.EnableFullDuplex()
	w.WriteHeader(http.StatusOK)
	_ = rc.Flush()
	out := &frameWriter{w: w, rc: rc}
	if er.Detach {
		id, err := s.startDetached(cmd)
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

// start starts an attached exec's process through the stop fence (Server.starts): handleExec answers 200
// before the start, so an exec admitted before the stop scrub can reach here after it.
func (s *Server) start(cmd *exec.Cmd) error {
	if err := s.starts.enter(); err != nil {
		return err
	}
	defer s.starts.leave()
	return s.startProcess(cmd)
}

// startProcess starts cmd; the caller holds the stop fence.
func (s *Server) startProcess(cmd *exec.Cmd) error {
	if s.startProc != nil {
		return s.startProc(cmd)
	}
	return cmd.Start()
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
		err = s.start(cmd)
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
		if err := s.start(cmd); err != nil {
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

// startDetached starts cmd with its output (stdout and stderr together) in a file of OutDir. It holds the
// stop fence from before the file is made until the exec is recorded: the stop scrub removes every exec's
// output, so neither the file nor the process may begin after it.
func (s *Server) startDetached(cmd *exec.Cmd) (string, error) {
	if err := s.starts.enter(); err != nil {
		return "", err
	}
	defer s.starts.leave()
	s.mu.Lock()
	s.counter++
	id := strconv.Itoa(s.counter)
	s.mu.Unlock()
	path := filepath.Join(s.OutDir, "exec-"+id+".log")
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", err
	}
	pr, pw, err := os.Pipe()
	if err != nil {
		f.Close()
		return "", err
	}
	cmd.Stdout, cmd.Stderr = pw, pw
	if err := s.startProcess(cmd); err != nil {
		f.Close()
		pr.Close()
		pw.Close()
		return "", err
	}
	pw.Close()
	d := &detached{id: id, pid: cmd.Process.Pid, path: path, changed: make(chan struct{})}
	s.mu.Lock()
	if s.execs == nil {
		s.execs = map[string]*detached{}
	}
	s.execs[id] = d
	s.latest = id
	s.mu.Unlock()
	go func() {
		buf := make([]byte, 32<<10)
		for {
			n, rerr := pr.Read(buf)
			if n > 0 {
				if _, err := f.Write(buf[:n]); err != nil {
					slog.Error("guest agent: detached output write", "id", id, "err", err)
				}
				d.notify()
			}
			if rerr != nil {
				break
			}
		}
		pr.Close()
		f.Close()
		code, err := exitCode(cmd, cmd.Wait())
		if err != nil {
			code = -1
		}
		d.mu.Lock()
		d.done, d.code = true, code
		d.mu.Unlock()
		d.notify()
	}()
	return id, nil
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

// openPTY opens a pseudo-terminal pair the darwin way: /dev/ptmx, then grant, unlock and name the slave.
func openPTY(cols, rows uint16) (*os.File, *os.File, error) {
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, err
	}
	fd := master.Fd()
	var name [128]byte
	if err = ptyIoctl(fd, unix.TIOCPTYGRANT, 0); err != nil {
		err = fmt.Errorf("pty grant: %w", err)
	} else if err = ptyIoctl(fd, unix.TIOCPTYUNLK, 0); err != nil {
		err = fmt.Errorf("pty unlock: %w", err)
	} else if err = ptyIoctl(fd, unix.TIOCPTYGNAME, uintptr(unsafe.Pointer(&name[0]))); err != nil {
		err = fmt.Errorf("pty name: %w", err)
	}
	if err != nil {
		master.Close()
		return nil, nil, err
	}
	slave, err := os.OpenFile(unix.ByteSliceToString(name[:]), os.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		master.Close()
		return nil, nil, fmt.Errorf("pty open slave: %w", err)
	}
	// The size goes on the slave, once it is open: the master of a pair with no open slave has no terminal
	// behind it yet.
	if cols > 0 && rows > 0 {
		if err := setWinsize(slave, cols, rows); err != nil {
			slave.Close()
			master.Close()
			return nil, nil, fmt.Errorf("pty size: %w", err)
		}
	}
	return master, slave, nil
}

func ptyIoctl(fd, req, arg uintptr) error {
	if _, _, e := unix.Syscall(unix.SYS_IOCTL, fd, req, arg); e != 0 {
		return e
	}
	return nil
}

func setWinsize(f *os.File, cols, rows uint16) error {
	return unix.IoctlSetWinsize(int(f.Fd()), unix.TIOCSWINSZ, &unix.Winsize{Col: cols, Row: rows})
}
