// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package macvm

import (
	"archive/tar"
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	macosguest "github.com/cjohnstoniv/wardyn/deploy/macos-guest"
	"github.com/cjohnstoniv/wardyn/internal/macvm/basesettings"
	"github.com/cjohnstoniv/wardyn/internal/vm/guestagent"
)

// Harness ids, as the harness catalog and placement know them. "none" ("Your
// own tools") is served by every ready base.
const (
	HarnessNone       = "none"
	HarnessClaudeCode = "claude-code"
	HarnessCodexCLI   = "codex-cli"
)

// PhaseTools is stage 2 of prepare, "Installing developer tools".
const PhaseTools = "tools"

// SelftestFailurePrefix starts the reason a harness is withheld when the run launcher's self-test for
// it failed; the rest is the end of the self-test's output.
const SelftestFailurePrefix = "the run launcher's self-test failed: "

// selftestTail is how much of a failed self-test's output its reason keeps.
const selftestTail = 4 << 10

// BaseSelftestError is stage 2's failure when the launcher's self-test as a command run fails: the base
// cannot start any run, so it is not published. Its text is the base's error as status and the
// runner drawer show it; Output is the end of the self-test's output on one line.
type BaseSelftestError struct{ Output string }

func (e *BaseSelftestError) Error() string {
	return "The launcher's self-test failed in the base, so it was not published: " + e.Output + ". Run `wardyn-runnerd macos-vm prepare` to try again."
}

// CLTFailurePrefix starts the reason a harness is withheld when the Command Line Tools did not install;
// the cause follows it. The runner reads it from tools.json.
const CLTFailurePrefix = "the Command Line Tools did not install: "

// ToolsRecordFile sits in a base dir and says which tooling the base holds.
const ToolsRecordFile = "tools.json"

// ErrPinMismatch means a download did not match its pinned SHA-256. It is
// never fixed by trying a newer file: the pin ships with the release.
var ErrPinMismatch = errors.New("macvm: downloaded tool does not match its pinned SHA-256")

// maxToolBytes bounds a pinned download and an extracted member.
const maxToolBytes = 1 << 30

// Tooling is deploy/macos-guest/tooling.json: the harness CLIs a base carries,
// each pinned to an exact version and SHA-256.
type Tooling struct {
	Version   int       `json:"version"`
	Harnesses []ToolPin `json:"harnesses"`
}

// ToolPin is one harness CLI. The runner host downloads URL, checks it against
// SHA256 and pushes it to Dest in the guest; Extract names the one member to
// take from a .tar.gz. VersionArgv runs in the guest and must print Version.
type ToolPin struct {
	ID          string   `json:"id"`
	Version     string   `json:"version"`
	URL         string   `json:"url"`
	SHA256      string   `json:"sha256"`
	Size        int64    `json:"size"`
	Extract     string   `json:"extract,omitempty"`
	Dest        string   `json:"dest"`
	VersionArgv []string `json:"version_argv"`
}

var (
	exactVersion = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`)
	sha256Hex    = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// ParseTooling reads and checks a tooling file. Every pin is an exact
// version with a SHA-256; nothing is ever "latest".
func ParseTooling(b []byte) (Tooling, error) {
	var t Tooling
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&t); err != nil {
		return Tooling{}, fmt.Errorf("macvm: tooling: %w", err)
	}
	if t.Version != 1 {
		return Tooling{}, fmt.Errorf("macvm: tooling: unknown format %d", t.Version)
	}
	seen := map[string]bool{}
	for _, p := range t.Harnesses {
		switch {
		case p.ID != HarnessClaudeCode && p.ID != HarnessCodexCLI:
			return Tooling{}, fmt.Errorf("macvm: tooling: %q is not a harness a macOS base serves", p.ID)
		case seen[p.ID]:
			return Tooling{}, fmt.Errorf("macvm: tooling: %s is pinned twice", p.ID)
		case !exactVersion.MatchString(p.Version):
			return Tooling{}, fmt.Errorf("macvm: tooling: %s version %q is not an exact x.y.z", p.ID, p.Version)
		case !sha256Hex.MatchString(p.SHA256):
			return Tooling{}, fmt.Errorf("macvm: tooling: %s has no valid SHA-256 pin", p.ID)
		case !strings.HasPrefix(p.URL, "https://"):
			return Tooling{}, fmt.Errorf("macvm: tooling: %s URL is not https", p.ID)
		case p.Size <= 0 || p.Size > maxToolBytes:
			return Tooling{}, fmt.Errorf("macvm: tooling: %s size %d is out of bounds", p.ID, p.Size)
		case !strings.HasPrefix(p.Dest, "/") || strings.Contains(p.Dest, ".."):
			return Tooling{}, fmt.Errorf("macvm: tooling: %s destination %q is not an absolute guest path", p.ID, p.Dest)
		case len(p.VersionArgv) == 0:
			return Tooling{}, fmt.Errorf("macvm: tooling: %s has no version check", p.ID)
		case p.VersionArgv[0] != p.Dest:
			return Tooling{}, fmt.Errorf("macvm: tooling: %s version check runs %q, not the file it pushes (%s)", p.ID, p.VersionArgv[0], p.Dest)
		}
		seen[p.ID] = true
	}
	return t, nil
}

// ShippedTooling parses the tooling.json compiled into this binary.
func ShippedTooling() (Tooling, error) {
	return ParseTooling(macosguest.ToolingJSON)
}

// ToolsGuest is a booted base in stage 2, reached through the guest agent.
type ToolsGuest interface {
	// Push writes r (size bytes) to dest as root, creating parent dirs.
	Push(ctx context.Context, dest string, mode fs.FileMode, r io.Reader, size int64) error
	// Run runs argv as root and returns its combined output and exit code.
	// err is a transport failure, not a non-zero exit.
	Run(ctx context.Context, argv []string) (out string, exit int, err error)
	// DesktopPassword is tools mode's desktop_password step: it sets Screen
	// Sharing's password by the same file write as Init's and answers only
	// whether it was set. The password is never logged or kept.
	DesktopPassword(ctx context.Context, password []byte) (set bool, err error)
	// Pointer reads the pointer position in the console user's session
	// (the control check's pointer read).
	Pointer(ctx context.Context) (x, y int, err error)
	// ToolsDial is the guest agent's own classified result for its dial of
	// the tools port (a ToolsDial* class).
	ToolsDial(ctx context.Context) (string, error)
	// AgentExec runs argv as the agent user through the run's own exec path,
	// with env added, and returns its combined output and exit code. err is a
	// transport failure, not a non-zero exit.
	AgentExec(ctx context.Context, argv, env []string) (out string, exit int, err error)
}

// ToolsBoot boots the base with stage 2's network (the run-style NIC behind
// the prep-only proxy) and returns a guest to work on and a stop. It is
// supplied by the helper's wiring; nothing in this package dials out for it.
type ToolsBoot func(ctx context.Context, spec MachineSpec) (g ToolsGuest, stop func(ctx context.Context) error, err error)

// Stage2Input is what stage 2 works on: the base's machine, and its dir.
type Stage2Input struct {
	Spec MachineSpec
	Dir  string
	// ControlCheck runs the desktop control check first (prepare's stage 2;
	// a tools update keeps the manifest's desktop value).
	ControlCheck bool
	// Previous is the items the base held before this stage 2 (a tools update's), so a CA the list no
	// longer has is removed.
	Previous []ItemRecord
	// Kept is a derivation's (DeriveBase): the tools.json of the Standard it cloned, whose tools it keeps.
	Kept *ToolsRecord
	// AgentSignature is how the guest agent the base held before this stage 2 was signed (a tools
	// update's), and AgentSigningCertSHA256 the certificate it was signed with: Full Disk Access as the
	// running agent reads it says something of a newly pushed build only when both are signed on this Mac
	// with the same certificate, so their designated requirement is the same.
	AgentSignature         string
	AgentSigningCertSHA256 string
}

// ToolsResult is what stage 2 left in the guest.
type ToolsResult struct {
	// Harnesses is what the base can serve now: "none" first, then each pinned
	// CLI that is installed and passed its version check.
	Harnesses []string
	// Withheld says why each other pinned harness is not offered.
	Withheld     map[string]error
	CLT          bool
	AgentVersion string // set when the guest agent was replaced
	// AgentRun says the run launcher (guestagent.MacAgentRunPath, the agent's own binary) was pushed.
	AgentRun bool
	// Pins are the pins that installed and passed their version check; Tried
	// are all the pins this run attempted.
	Pins  map[string]PinRecord
	Tried map[string]PinRecord
	// Desktop is the control check's result (empty when it did not run).
	Desktop string
	// ToolsDial is the guest agent's classified tools-port dial.
	ToolsDial string
	// Items are the install list's items as installed, and ItemsDigest the list's digest.
	Items       []ItemRecord
	ItemsDigest string
	// Guest is the guest posture read at the end of stage 2.
	Guest *GuestPosture
	// AgentSignature is how the pushed agent is signed, and AgentSigningCertSHA256 the SHA-256 of the
	// certificate it is signed with.
	AgentSignature, AgentSigningCertSHA256 string
	// BaseSettingsSkipped are the base settings that did not apply, with why.
	BaseSettingsSkipped []basesettings.Skipped
	AgentSignRecord
}

// PinRecord is a pin as stage 2 applied it.
type PinRecord struct {
	Version string `json:"version"`
	SHA256  string `json:"sha256"`
}

// Stage2 runs stage 2 of prepare, and the tools update, on a base.
type Stage2 interface {
	Run(ctx context.Context, in Stage2Input) (ToolsResult, error)
}

// AgentPin is a guest agent build that stage 2 pushes over the installed one.
type AgentPin struct {
	Version string
	Path    string // the darwin/arm64 binary on the host
	Dest    string // where stage 1 installed it in the guest
}

// ToolsOptions configures ToolsStage.
type ToolsOptions struct {
	Tooling Tooling
	// Cache holds verified downloads between runs.
	Cache string
	HTTP  *http.Client
	Agent *AgentPin
	Log   *slog.Logger
	// Desktop is the control check's RFB client (nil: the check finds
	// observe).
	Desktop DesktopProbe
	// Items is the operator's install list (none: no items).
	Items BaseList
	// Signer signs the guest agent before it is pushed (nil: it is pushed as built).
	Signer AgentSigner
}

// ToolsStage is the Stage2 that boots the base through Boot and applies Tooling.
type ToolsStage struct {
	Boot ToolsBoot
	ToolsOptions
}

var _ Stage2 = (*ToolsStage)(nil)

// Run boots the base, installs the Command Line Tools and the pinned CLIs, and
// stops the VM. A failure of one tool withholds that harness; only a guest that
// cannot be reached, or a cancelled ctx, is an error.
func (s *ToolsStage) Run(ctx context.Context, in Stage2Input) (ToolsResult, error) {
	shipped, err := ShippedTooling()
	if err != nil {
		return ToolsResult{}, err
	}
	o := s.ToolsOptions
	if o.Tooling.Version == 0 {
		o.Tooling = shipped
	}
	g, stop, err := s.Boot(ctx, in.Spec)
	if err != nil {
		return ToolsResult{}, fmt.Errorf("macvm: stage 2 boot: %w", err)
	}
	res, err := onGuest(ctx, g, in, o)
	sctx, cancel := context.WithTimeout(context.Background(), DefaultStopTimeout)
	defer cancel()
	switch serr := stop(sctx); {
	case errors.Is(serr, ErrStage2Stopped):
		err = serr
	case err == nil && serr != nil:
		err = fmt.Errorf("macvm: the stage 2 VM did not shut down cleanly: %w", serr)
	}
	return res, err
}

// ToolsDialPending is how stage 2 reports a tools-port dial the guest agent
// has not classified yet: it accepted the connection and is waiting for the
// host's first request (the host's tools client dials lazily).
const ToolsDialPending = "pending"

// toolsDialAsks bounds readToolsDial, as the run boot's recordToolsDial is
// bounded: the guest agent's own dial of the tools port takes up to 5 s.
var toolsDialAsks, toolsDialEvery = 15, time.Second

// onGuest runs the control check when asked, then installs the tools, then
// reads the guest agent's tools-port dial: only once the host has used the
// tools session has the guest seen its first request and classified it.
func onGuest(ctx context.Context, g ToolsGuest, in Stage2Input, o ToolsOptions) (res ToolsResult, err error) {
	defer func() { res.ToolsDial = readToolsDial(ctx, g) }()
	desktop := ""
	if in.ControlCheck {
		probe := o.Desktop
		if dp, ok := g.(DesktopProbe); ok && probe == nil {
			probe = dp // the stage-2 boot's own RFB client
		}
		if desktop, err = controlCheck(ctx, g, probe); err != nil {
			return ToolsResult{}, err
		}
	}
	res, err = stage2Tools(ctx, g, in, o)
	if err == nil {
		err = installItems(ctx, g, o, in.Previous, &res)
	}
	if err == nil {
		res.Guest = readPosture(ctx, g, res.Items)
		// The agent answering is the one this boot started with, not the build just pushed: its answer
		// holds for the new build only when the same certificate signed both. Otherwise it is unknown
		// until edit-base reads it again.
		same := in.AgentSignature == AgentSignedThisMac && res.AgentSignature == AgentSignedThisMac &&
			in.AgentSigningCertSHA256 != "" && in.AgentSigningCertSHA256 == res.AgentSigningCertSHA256
		if res.AgentVersion != "" && !same {
			res.Guest.FullDiskAccess = ""
		}
	}
	if err == nil {
		applyBaseSettings(ctx, g, &res, o.Log)
		err = selftestBase(ctx, g, &res, o.Log)
	}
	res.Desktop = desktop
	return res, err
}

// readToolsDial is the guest agent's class for its tools-port dial, asked
// again while it has none yet: ToolsDialPending if it never does, and
// ToolsDialTransport only when the guest cannot be asked or names no class.
func readToolsDial(ctx context.Context, g ToolsGuest) string {
	for i := range toolsDialAsks {
		dial, err := g.ToolsDial(ctx)
		switch {
		case err != nil:
			return ToolsDialTransport
		case dial != "":
			if !ValidToolsDial(dial) {
				return ToolsDialTransport
			}
			return dial
		}
		if i == toolsDialAsks-1 {
			break
		}
		select {
		case <-ctx.Done():
			return ToolsDialPending
		case <-time.After(toolsDialEvery):
		}
	}
	return ToolsDialPending
}

// selftestBase is stage 2's final check, made as a run is started: the run launcher's --selftest as the
// agent user, once as a command run and once per offered harness. A harness that fails it is withheld.
// A base whose command run fails it cannot start any run, so stage 2 fails: prepare publishes no base,
// and a tools update keeps the old one.
func selftestBase(ctx context.Context, g ToolsGuest, res *ToolsResult, log *slog.Logger) error {
	argv := []string{guestagent.MacAgentRunPath, "--selftest"}
	out, exit, err := g.AgentExec(ctx, argv, []string{"WARDYN_TASK_MODE=exec"})
	if err != nil {
		return fmt.Errorf("macvm: the run launcher's self-test: %w", err)
	}
	if exit != 0 {
		line := strings.TrimRight(strings.Join(strings.Fields(outputTail(out)), " "), ".")
		return &BaseSelftestError{Output: cmp.Or(line, fmt.Sprintf("exit %d", exit))}
	}
	kept := []string{HarnessNone}
	for _, h := range res.Harnesses {
		if h == HarnessNone {
			continue
		}
		out, exit, err := g.AgentExec(ctx, argv, []string{"WARDYN_HARNESSES=" + h, "WARDYN_START_HARNESS=" + h})
		if err != nil {
			return fmt.Errorf("macvm: the run launcher's self-test of %s: %w", h, err)
		}
		if exit != 0 {
			if log != nil {
				log.Warn("macvm: harness withheld", "harness", h, "selftest_exit", exit)
			}
			res.Withheld[h] = errors.New(SelftestFailurePrefix + outputTail(out))
			delete(res.Pins, h)
			continue
		}
		kept = append(kept, h)
	}
	res.Harnesses = kept
	return nil
}

// outputTail is the last selftestTail bytes of out.
func outputTail(out string) string {
	out = strings.TrimSpace(out)
	if len(out) > selftestTail {
		out = out[len(out)-selftestTail:]
	}
	return out
}

func installTools(ctx context.Context, g ToolsGuest, o ToolsOptions) (ToolsResult, error) {
	if o.HTTP == nil {
		o.HTTP = http.DefaultClient
	}
	if o.Log == nil {
		o.Log = slog.New(slog.NewJSONHandler(io.Discard, nil))
	}
	res := ToolsResult{Harnesses: []string{HarnessNone}, Withheld: map[string]error{}, Pins: map[string]PinRecord{}, Tried: map[string]PinRecord{}}
	for _, p := range o.Tooling.Harnesses {
		res.Tried[p.ID] = PinRecord{Version: p.Version, SHA256: p.SHA256}
	}
	if o.Agent != nil {
		path, signed, signRec := agentToPush(ctx, o)
		if signed != nil {
			defer signed.Done()
		}
		if err := pushAgent(ctx, g, path, o.Agent.Dest); err != nil {
			return res, fmt.Errorf("macvm: replacing the guest agent: %w", err)
		}
		res.AgentVersion = o.Agent.Version
		// The same binary is the run launcher by its name, so a run's agent-run is always this build's.
		if err := pushAgent(ctx, g, path, guestagent.MacAgentRunPath); err != nil {
			return res, fmt.Errorf("macvm: installing the run launcher: %w", err)
		}
		res.AgentRun, res.AgentSignature, res.AgentSignRecord = true, AgentSignedAdHoc, signRec
		if signed != nil {
			sum := sha256.Sum256(signed.Cert)
			res.AgentSignature, res.AgentSigningCertSHA256 = AgentSignedThisMac, hex.EncodeToString(sum[:])
		}
	}
	var cltErr error
	for attempt := 0; attempt < 2; attempt++ {
		if cltErr = installCLT(ctx, g); cltErr == nil || ctx.Err() != nil {
			break
		}
		o.Log.Warn("macvm: Command Line Tools install failed", "attempt", attempt+1, "err", cltErr.Error())
	}
	if ctx.Err() != nil {
		return res, ctx.Err()
	}
	res.CLT = cltErr == nil
	for _, p := range o.Tooling.Harnesses {
		if cltErr != nil {
			res.Withheld[p.ID] = fmt.Errorf(CLTFailurePrefix+"%w", cltErr)
			continue
		}
		err := installPin(ctx, g, o, p)
		if ctx.Err() != nil {
			return res, ctx.Err()
		}
		if err != nil {
			o.Log.Warn("macvm: harness withheld", "harness", p.ID, "err", err.Error())
			res.Withheld[p.ID] = err
			continue
		}
		res.Harnesses = append(res.Harnesses, p.ID)
		res.Pins[p.ID] = res.Tried[p.ID]
	}
	return res, nil
}

// pushAgent pushes the guest agent's binary at path on the host to dest in the guest, root's and 0755.
func pushAgent(ctx context.Context, g ToolsGuest, path, dest string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	return g.Push(ctx, dest, 0o755, f, fi.Size())
}

// installCLT installs the Command Line Tools through softwareupdate, the
// non-interactive route Homebrew's installer takes, and checks git runs. A base
// whose Tools' git already answers as git does ("git version ...") needs no
// offer: nothing is installed, and its harnesses stay. Any other answer, an
// exit 0 included, is no proof the Tools are there. Every command it issues is one the guest agent's tools mode
// allows as root (guestagent.ToolsExecAllowed); the trigger file is the one
// softwareupdate looks for before it offers the Tools to a non-interactive
// caller, which Apple does not document (P2b).
func installCLT(ctx context.Context, g ToolsGuest) error {
	run := func(argv ...string) (string, error) {
		out, exit, err := g.Run(ctx, argv)
		if err == nil && exit != 0 {
			err = fmt.Errorf("%s exited %d", argv[0], exit)
		}
		return out, err
	}
	if out, err := run(guestagent.CLTGitArgv...); (err == nil && strings.HasPrefix(strings.TrimSpace(out), "git version")) || ctx.Err() != nil {
		return ctx.Err()
	}
	if _, err := run("/usr/bin/touch", guestagent.MacCLTTrigger); err != nil {
		return err
	}
	defer func() {
		_, _, _ = g.Run(context.WithoutCancel(ctx), []string{"/bin/rm", "-f", guestagent.MacCLTTrigger})
	}()
	list, err := run("/usr/sbin/softwareupdate", "-l")
	if err != nil {
		return err
	}
	label := pickCLTLabel(list)
	if label == "" {
		return errors.New("softwareupdate offered no Command Line Tools")
	}
	if _, err := run("/usr/sbin/softwareupdate", "-i", label); err != nil {
		return err
	}
	_, err = run(guestagent.CLTGitArgv...)
	return err
}

// pickCLTLabel is the newest Command Line Tools label in `softwareupdate -l`.
func pickCLTLabel(list string) string {
	var labels []string
	for _, line := range strings.Split(list, "\n") {
		l, ok := strings.CutPrefix(strings.TrimSpace(line), "* ")
		if !ok {
			continue
		}
		l = strings.TrimSpace(strings.TrimPrefix(l, "Label:"))
		if strings.Contains(l, "Command Line Tools") {
			labels = append(labels, l)
		}
	}
	if len(labels) == 0 {
		return ""
	}
	slices.SortStableFunc(labels, cmpVersionLabel)
	return labels[len(labels)-1]
}

var digits = regexp.MustCompile(`[0-9]+`)

// cmpVersionLabel orders labels by the numbers in them, so 16.10 > 16.4.
func cmpVersionLabel(a, b string) int {
	x, y := digits.FindAllString(a, -1), digits.FindAllString(b, -1)
	for i := 0; i < len(x) && i < len(y); i++ {
		m, _ := strconv.Atoi(x[i])
		n, _ := strconv.Atoi(y[i])
		if m != n {
			return m - n
		}
	}
	return len(x) - len(y)
}

// installPin downloads and checks one CLI, pushes it and runs its version check.
func installPin(ctx context.Context, g ToolsGuest, o ToolsOptions, p ToolPin) error {
	f, err := fetchPinned(ctx, o.HTTP, p, o.Cache)
	if err != nil {
		return err
	}
	r, size, err := pinnedBytes(f, p) // closes f on error
	if err == nil {
		err = g.Push(ctx, p.Dest, 0o755, r, size)
		_ = r.Close()
	}
	if err != nil {
		return fmt.Errorf("pushing %s: %w", p.ID, err)
	}
	out, exit, err := g.Run(ctx, p.VersionArgv)
	switch {
	case err != nil:
		return err
	case exit != 0:
		return fmt.Errorf("%s version check exited %d", p.ID, exit)
	case !strings.Contains(out, p.Version):
		return fmt.Errorf("%s version check printed %q, not %s", p.ID, strings.TrimSpace(out), p.Version)
	}
	return nil
}

// httpsOnly is a client that refuses a redirect to anything but https.
func httpsOnly(c *http.Client) *http.Client {
	cc := *c
	prev := c.CheckRedirect
	cc.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if req.URL.Scheme != "https" {
			return fmt.Errorf("refusing a redirect to %s", req.URL.Redacted())
		}
		if prev != nil {
			return prev(req, via)
		}
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		return nil
	}
	return &cc
}

// fetchPinned returns p's download in dir as an open file at offset 0, checked
// against its SHA-256 through that same handle, so what is pushed is what was
// checked. A file already in the cache is reused only if it still matches. A
// download that does not match is deleted and refused. The caller closes it.
//
// Updates of different bases and kept machines share dir, so the download runs
// under the pin's own lock: a second writer of the staging file would truncate
// the inode the first checked and pushes, and the first's clean-up would delete
// the second's staging file. Once renamed, the file is never written again.
func fetchPinned(ctx context.Context, c *http.Client, p ToolPin, dir string) (*os.File, error) {
	if err := mkdirPrivate(dir); err != nil {
		return nil, err
	}
	final := filepath.Join(dir, p.ID+"-"+p.Version+".download")
	unlock, err := lockFile(ctx, final+".lock", true)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if f, err := os.Open(final); err == nil {
		if ok, herr := hasSHA256(f, p.SHA256); herr == nil && ok {
			return f, nil
		}
		_ = f.Close()
		_ = os.Remove(final)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.URL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := httpsOnly(c).Do(req)
	if err != nil {
		return nil, fmt.Errorf("downloading %s: %w", p.ID, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("downloading %s: %s", p.ID, resp.Status)
	}
	part := final + ".part"
	f, err := os.OpenFile(part, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return nil, err
	}
	defer os.Remove(part)
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(resp.Body, p.Size+1))
	if err == nil && (n > p.Size || hex.EncodeToString(h.Sum(nil)) != p.SHA256) {
		err = fmt.Errorf("%w: %s %s", ErrPinMismatch, p.ID, p.Version)
	} else if err != nil {
		err = fmt.Errorf("downloading %s: %w", p.ID, err)
	}
	if err == nil {
		err = os.Rename(part, final) // f still names the checked inode
	}
	if err == nil {
		_, err = f.Seek(0, io.SeekStart)
	}
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

// hasSHA256 hashes f from the start and leaves it at offset 0.
func hasSHA256(f *os.File, want string) (bool, error) {
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return false, err
	}
	_, err := f.Seek(0, io.SeekStart)
	return hex.EncodeToString(h.Sum(nil)) == want, err
}

type pinnedReader struct {
	io.Reader
	closers []io.Closer
}

func (r pinnedReader) Close() error {
	var first error
	for _, c := range r.closers {
		if err := c.Close(); err != nil && first == nil {
			first = err
		}
	}
	return first
}

// pinnedBytes is the bytes to push from the checked file f: the file itself,
// or the one tar.gz member p names. Closing the result closes f.
func pinnedBytes(f *os.File, p ToolPin) (io.ReadCloser, int64, error) {
	if p.Extract == "" {
		fi, err := f.Stat()
		if err != nil {
			_ = f.Close()
			return nil, 0, err
		}
		return f, fi.Size(), nil
	}
	zr, err := gzip.NewReader(f)
	if err != nil {
		_ = f.Close()
		return nil, 0, fmt.Errorf("%s archive: %w", p.ID, err)
	}
	tr := tar.NewReader(zr)
	for {
		h, err := tr.Next()
		if err != nil {
			_ = f.Close()
			if errors.Is(err, io.EOF) {
				return nil, 0, fmt.Errorf("%s archive has no %s", p.ID, p.Extract)
			}
			return nil, 0, fmt.Errorf("%s archive: %w", p.ID, err)
		}
		if h.Typeflag == tar.TypeReg && h.Name == p.Extract {
			if h.Size <= 0 || h.Size > maxToolBytes {
				_ = f.Close()
				return nil, 0, fmt.Errorf("%s member %s has size %d", p.ID, p.Extract, h.Size)
			}
			return pinnedReader{tr, []io.Closer{zr, f}}, h.Size, nil
		}
	}
}

// ToolsRetryAfter is how long an automatic tools update waits before trying a
// harness again that stage 2 withheld. Any update that does run tries every
// pin again.
const ToolsRetryAfter = time.Hour

// WithheldRecord says which pin a harness was withheld at, and why.
type WithheldRecord struct {
	PinRecord
	Reason string `json:"reason"`
}

// ToolsRecord is tools.json: what a base's stage 2 applied. Pins are only
// those that installed and passed their version check; Withheld holds the rest
// with the reason, for the status the drawer reads.
type ToolsRecord struct {
	AgentVersion string                    `json:"agent_version,omitempty"`
	AgentRun     bool                      `json:"agent_run,omitempty"`
	Pins         map[string]PinRecord      `json:"pins"`
	Withheld     map[string]WithheldRecord `json:"withheld,omitempty"`
	Harnesses    []string                  `json:"harnesses"`
	TriedAt      time.Time                 `json:"tried_at"`
	// ItemsDigest is the install list's digest (BaseList.Digest) the base was built with, and Items its
	// items.
	ItemsDigest string       `json:"items_digest,omitempty"`
	Items       []ItemRecord `json:"items,omitempty"`
	// Guest is the guest posture read when the base was last prepared, updated or edited.
	Guest *GuestPosture `json:"guest,omitempty"`
	// AgentSignature is how the guest agent stage 2 pushed is signed (AgentSignedThisMac or
	// AgentSignedAdHoc). An older tools.json may carry an agent_signing_cert key, which nothing reads.
	AgentSignature string `json:"agent_signature,omitempty"`
	// AgentSigningCertSHA256 is the SHA-256 of the certificate the agent is signed with (this_mac only).
	AgentSigningCertSHA256 string `json:"agent_signing_cert_sha256,omitempty"`
	// BaseSettingsSkipped are the base settings the last prepare or tools update could not apply.
	BaseSettingsSkipped []basesettings.Skipped `json:"base_settings_skipped,omitempty"`
	AgentSignRecord
}

// ReadToolsRecord reads a base's tools.json.
func ReadToolsRecord(baseDir string) (ToolsRecord, error) {
	var rec ToolsRecord
	b, err := os.ReadFile(filepath.Join(baseDir, ToolsRecordFile))
	if err != nil {
		return rec, err
	}
	return rec, json.Unmarshal(b, &rec)
}

func writeToolsRecord(dir string, r ToolsResult, agentVersion string, at time.Time) error {
	return writeJSONAtomic(filepath.Join(dir, ToolsRecordFile), toolsRecordOf(r, agentVersion, at), 0o600)
}

// toolsRecordOf is the tools.json stage 2's result r makes.
func toolsRecordOf(r ToolsResult, agentVersion string, at time.Time) ToolsRecord {
	rec := ToolsRecord{AgentVersion: agentVersion, AgentRun: r.AgentRun, Pins: r.Pins, Harnesses: r.Harnesses, TriedAt: at.UTC(),
		ItemsDigest: r.ItemsDigest, Items: r.Items, Guest: r.Guest, AgentSignature: r.AgentSignature,
		AgentSigningCertSHA256: r.AgentSigningCertSHA256, AgentSignRecord: r.AgentSignRecord}
	rec.BaseSettingsSkipped = r.BaseSettingsSkipped
	for id, err := range r.Withheld {
		if rec.Withheld == nil {
			rec.Withheld = map[string]WithheldRecord{}
		}
		rec.Withheld[id] = WithheldRecord{PinRecord: r.Tried[id], Reason: err.Error()}
	}
	return rec
}

// sameToolsTry says the tools records a and b differ at most in when they were tried and in how the Command Line
// Tools failed: a harness the Tools withheld in both, at the same pin, counts as the same.
func sameToolsTry(a, b ToolsRecord) bool {
	norm := func(r ToolsRecord) ToolsRecord {
		r.TriedAt = time.Time{}
		w := make(map[string]WithheldRecord, len(r.Withheld))
		for id, x := range r.Withheld {
			if strings.HasPrefix(x.Reason, CLTFailurePrefix) {
				x.Reason = CLTFailurePrefix
			}
			w[id] = x
		}
		r.Withheld = w
		return r
	}
	return sameJSON(norm(a), norm(b))
}

// sameJSON says a and b encode to the same JSON, as a file holds them, once null, an empty list or object and an
// absent key count as one: a nil and an empty list mean the same in a manifest or a tools record.
func sameJSON(a, b any) bool {
	ca, okA := canonJSON(a)
	cb, okB := canonJSON(b)
	return okA && okB && reflect.DeepEqual(ca, cb)
}

// canonJSON is v's JSON read back as plain values, numbers as json.Number so they compare exactly, with every
// key whose value is null or empty dropped.
func canonJSON(v any) (any, bool) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, false
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var t any
	if dec.Decode(&t) != nil {
		return nil, false
	}
	return dropEmpty(t), true
}

// dropEmpty drops, in v and below, every object key whose value is null, [] or {} once its own are dropped.
func dropEmpty(v any) any {
	switch x := v.(type) {
	case map[string]any:
		for k, e := range x {
			if e = dropEmpty(e); emptyJSON(e) {
				delete(x, k)
			} else {
				x[k] = e
			}
		}
	case []any:
		for i := range x {
			x[i] = dropEmpty(x[i])
		}
	}
	return v
}

// emptyJSON says the plain JSON value v is null, [] or {}.
func emptyJSON(v any) bool {
	switch x := v.(type) {
	case nil:
		return true
	case map[string]any:
		return len(x) == 0
	case []any:
		return len(x) == 0
	}
	return false
}

// NeedsToolsUpdate says whether the base in baseDir lacks the pins in t or
// the guest agent build agentVersion, or its run launcher ("" skips both agent
// checks: a base without the launcher cannot start a run). A harness
// withheld at the current pin does not count for ToolsRetryAfter after the
// attempt; a new pin counts at once. baseDir may as well be a kept machine's
// folder, which holds its own tools.json: it is judged by that record alone,
// and a resume reads it, so even the Command Line Tools' hold is waited out.
func NeedsToolsUpdate(baseDir string, t Tooling, agentVersion string, now time.Time) bool {
	return needsToolsUpdate(baseDir, t, agentVersion, now, false)
}

// NeedsBaseToolsUpdate is NeedsToolsUpdate for a base, whose Command Line Tools retry the runner paces itself:
// a harness the Tools withheld (CLTFailurePrefix) counts at once.
func NeedsBaseToolsUpdate(baseDir string, t Tooling, agentVersion string, now time.Time) bool {
	return needsToolsUpdate(baseDir, t, agentVersion, now, true)
}

func needsToolsUpdate(baseDir string, t Tooling, agentVersion string, now time.Time, cltAtOnce bool) bool {
	rec, err := ReadToolsRecord(baseDir)
	if err != nil {
		return true
	}
	if agentVersion != "" && (rec.AgentVersion != agentVersion || !rec.AgentRun) {
		return true
	}
	for _, p := range t.Harnesses {
		want := PinRecord{Version: p.Version, SHA256: p.SHA256}
		if rec.Pins[p.ID] == want {
			continue
		}
		w, ok := rec.Withheld[p.ID]
		held := ok && w.PinRecord == want && now.Sub(rec.TriedAt) < ToolsRetryAfter
		if held && !(cltAtOnce && strings.HasPrefix(w.Reason, CLTFailurePrefix)) {
			continue
		}
		return true
	}
	return false
}

// baseLockPath is the lock on one base: shared while a run is cloned from it,
// exclusive only around an update's swap. updateLockPath serialises updates
// for their whole run. Both sit beside the base dir, which an update swaps out
// from under any lock inside it. Their suffixes differ in full, so the base
// lock of the staging dir <base>.update is never <base>'s update lock.
func baseLockPath(baseDir string) string   { return baseDir + ".base.lock" }
func updateLockPath(baseDir string) string { return baseDir + ".update.lock" }

// UpdateOptions configures UpdateTools.
type UpdateOptions struct {
	Engine Engine
	Layout Layout
	Slot   int
	Power  PowerSource
	// KeptDir, when set, makes this the update of one kept machine instead of the base in Slot: its
	// folder (Layout.KeptMachineDir), with its own disk and tools record. The update holds LockKept for
	// its whole run (ErrKeptLocked if a boot, a delete or another update holds it, so the caller must
	// not hold it) and never touches a base. A folder that is not a kept machine's of this Layout is
	// refused.
	KeptDir string
	// Admit takes the host ledger entry and returns its release; the update
	// is a VM like any other (nil: the caller already holds one).
	Admit func(ctx context.Context) (release func(), err error)
	Stage Stage2
	// Tooling, AgentVersion and ItemsDigest (the install list's) are what the base should end up with.
	Tooling      Tooling
	AgentVersion string
	ItemsDigest  string
	// Force runs the update even when the base looks current or a withheld
	// harness is inside its retry delay: an update someone asked for.
	Force bool
	// CLTRetry says the runner's Command Line Tools retry asked for this update (EnvCLTRetry): a try that again
	// found no Tools, and changed nothing else, leaves the base as it was (stage).
	CLTRetry bool
	// CPUs and MemoryMiB are the runner's per-run limits, never raised.
	CPUs          int
	MemoryMiB     uint64
	HelperVersion string
	PowerPoll     time.Duration
	Progress      func(PrepareEvent)
	Log           *slog.Logger
	// Now is the clock (nil: time.Now).
	Now func() time.Time
}

// UpdateTools brings a ready base up to the current pins and guest agent: it
// clones the base, runs stage 2 on the clone, and swaps the clone in as the
// base with one atomic exchange. The whole run holds the update lock, so two
// updates serialise; runs keep cloning the old base meanwhile. Only the
// exchange holds the base's lock exclusively, so a clone (which holds it
// shared) sees the old base or the new one, never a mix. A failed or
// interrupted update leaves the old base as it was. It reports whether
// anything changed.
//
// With KeptDir the same happens to one kept machine's folder, under LockKept:
// its disk and machine identifier are cloned, stage 2 runs on the clone, and
// the clone, with the machine's kept.json, is swapped in for the folder. The
// machine keeps its identity, and a failed update leaves it as it was.
func UpdateTools(ctx context.Context, o UpdateOptions) (Manifest, bool, error) {
	if o.Engine == nil || o.Power == nil || o.Stage == nil || o.Layout.Root == "" {
		return Manifest{}, false, errors.New("macvm: a tools update needs an engine, a power source, a stage 2 and a root")
	}
	o.setDefaults()
	site, unlock, err := o.openSite()
	if err != nil {
		return Manifest{}, false, err
	}
	// Dropped last: the old generation is deleted under a kept machine's lock.
	defer unlock()
	base := site.dir
	nb, done, err := beginUpdateOnce(ctx, base, o.Log)
	if err != nil {
		return Manifest{}, false, err
	}
	// The admission entry is released last, after done has deleted the old
	// generation that entry reserves disk for.
	release := func() {}
	defer func() { done(); release() }()
	m, err := ReadyBase(base)
	if err != nil {
		return m, false, err
	}
	// A kept machine's resume runs this update, so it waits out even the Tools' hold (NeedsToolsUpdate).
	if !o.Force && !needsToolsUpdate(base, o.Tooling, o.AgentVersion, o.Now(), o.KeptDir == "") && !ItemsChanged(base, o.ItemsDigest) {
		return m, false, nil
	}
	drifted := o.AgentVersion != "" && m.AgentVersion != o.AgentVersion
	// An agent build stage 2 cannot install would leave the base "drifted"
	// for ever, and every start would reboot it: refuse before booting.
	if ts, ok := o.Stage.(*ToolsStage); ok && drifted && (ts.Agent == nil || ts.Agent.Version != o.AgentVersion) {
		return m, false, fmt.Errorf("macvm: the guest agent build is %s but this update has no such build to install", o.AgentVersion)
	}
	if err := thermalGate(o.Engine); err != nil {
		return m, false, err
	}
	if o.Admit != nil {
		r, err := o.Admit(ctx)
		if err != nil {
			return m, false, err
		}
		release = r
	}
	// Like prepare's later steps: starts only on AC, never paused.
	d := &downloader{power: o.Power, poll: o.PowerPoll, paused: func(on bool) {
		ev := PrepareEvent{Phase: PhaseTools, Paused: on}
		if on {
			ev.Detail = "waiting for AC power"
		}
		o.Progress(ev)
	}}
	if err := d.waitAC(ctx); err != nil {
		return m, false, err
	}
	o.Progress(PrepareEvent{Phase: PhaseTools})
	id, err := site.clone(o.Engine, nb)
	if err != nil {
		return m, false, err
	}
	spec := MachineSpec{
		CPUs: o.CPUs, MemoryBytes: o.MemoryMiB * mib, MinCPUs: m.MinCPUs, MinMemoryBytes: m.MinMemoryMiB * mib,
		HardwareModel: m.HardwareModel, MachineIdentifier: id.MachineIdentifier,
		DiskPath: filepath.Join(nb, DiskFile), AuxPath: filepath.Join(nb, AuxFile),
	}
	prev, prevErr := ReadToolsRecord(base)
	res, err := o.Stage.Run(ctx, Stage2Input{Spec: spec, Dir: nb, Previous: prev.Items, AgentSignature: prev.AgentSignature,
		AgentSigningCertSHA256: prev.AgentSigningCertSHA256})
	if res.ToolsDial != "" {
		o.Progress(PrepareEvent{Phase: PhaseTools, ToolsDial: res.ToolsDial, ToolsDialAt: time.Now().UnixNano()})
	}
	if err != nil {
		return m, false, err
	}
	if drifted && res.AgentVersion != o.AgentVersion {
		return m, false, fmt.Errorf("macvm: stage 2 did not install guest agent build %s", o.AgentVersion)
	}
	agent := m.AgentVersion
	if res.AgentVersion != "" {
		agent = res.AgentVersion
	}
	old := m
	m.AgentVersion, m.Harnesses, m.HelperVersion = agent, res.Harnesses, o.HelperVersion
	if out, same, err := o.stage(nb, old, m, prev, prevErr, toolsRecordOf(res, agent, o.Now())); same || err != nil {
		return out, false, err
	}
	if err := site.swap(ctx, nb); err != nil {
		return m, false, err
	}
	o.Progress(PrepareEvent{Phase: PhaseReady, Fraction: 1})
	return m, true, nil
}

// stage writes the manifest m and the tools record rec into the staging dir nb, or says the try installed
// nothing new and writes nothing. Only the runner's Command Line Tools retry (CLTRetry) of a base, not forced, can
// be such a try: the base's record prev read (prevErr nil), it and rec withhold harnesses only because the Tools did
// not install, rec differs from prev at most as sameToolsTry allows, and m from the base's manifest old not at all.
// That try (the Tools still not offered) leaves the base and its tools.json as they were, so BaseStamp holds and no
// derived base is derived again; the runner keeps the retry's wait itself. Every other update swaps in what stage 2
// did, a repair of the guest agent or the base settings included, and records TriedAt.
func (o *UpdateOptions) stage(nb string, old, m Manifest, prev ToolsRecord, prevErr error, rec ToolsRecord) (Manifest, bool, error) {
	cltAgain := o.CLTRetry && !o.Force && o.KeptDir == "" && prevErr == nil && cltOnly(prev) && cltOnly(rec)
	if cltAgain && sameJSON(old, m) && sameToolsTry(prev, rec) {
		o.Progress(PrepareEvent{Phase: PhaseReady, Fraction: 1})
		return old, true, nil
	}
	if err := writeJSONAtomic(filepath.Join(nb, ToolsRecordFile), rec, 0o600); err != nil {
		return m, false, err
	}
	return m, false, writeJSONAtomic(filepath.Join(nb, ManifestFile), m, 0o600)
}

// cltOnly says the tools record r withholds harnesses, and every one because the Command Line Tools did not
// install.
func cltOnly(r ToolsRecord) bool {
	for _, w := range r.Withheld {
		if !strings.HasPrefix(w.Reason, CLTFailurePrefix) {
			return false
		}
	}
	return len(r.Withheld) > 0
}

// setDefaults fills UpdateTools' unset progress, power poll, clock and log.
func (o *UpdateOptions) setDefaults() {
	if o.Progress == nil {
		o.Progress = func(PrepareEvent) {}
	}
	if o.PowerPoll == 0 {
		o.PowerPoll = 2 * time.Second
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Log == nil {
		o.Log = slog.New(slog.NewJSONHandler(io.Discard, nil))
	}
}
