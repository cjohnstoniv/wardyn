// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package macvm_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/macvm"
	"github.com/cjohnstoniv/wardyn/internal/vm/guestagent"
)

func shaHex(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }

// guest is a fake booted base: Push stores files, Run answers a macOS guest
// that has everything installed unless a hook says otherwise.
type guest struct {
	mu    sync.Mutex
	files map[string][]byte
	runs  [][]string
	// agentRuns are the AgentExec calls, argv then env; selftest, if set, answers one with its output
	// and exit code (nil: every self-test passes).
	agentRuns [][]string
	selftest  func(env []string) (string, int)
	// dials answers ToolsDial in turn, the last one for ever (nil: connected);
	// dialAsks is how many tools-mode runs had been made at each ask.
	dials    []string
	dialAsks []int
	// sw overrides `softwareupdate` (nil: offers 16.4 and 16.10, installs fine).
	sw func(argv []string) (string, int)
	// clt says the Command Line Tools are installed: their git runs. A `softwareupdate -i` that exits 0
	// installs them.
	clt bool
	// cltGit, if set, is what the Tools' git prints, exit 0, whether or not clt.
	cltGit string
	// version overrides a version check's output.
	version map[string]string
	// passwords are the desktop passwords set, in order; passwordSet, if set,
	// answers whether the nth (1-based) was set.
	passwords   []string
	passwordSet func(n int) bool
	// pointerX/Y is where the guest's pointer is.
	pointerX, pointerY int
}

func newGuest() *guest { return &guest{files: map[string][]byte{}, version: map[string]string{}} }

func (g *guest) Push(_ context.Context, dest string, mode fs.FileMode, r io.Reader, size int64) error {
	b, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	if int64(len(b)) != size || mode != 0o755 {
		return fmt.Errorf("push %s: %d bytes of %d, mode %v", dest, len(b), size, mode)
	}
	g.mu.Lock()
	g.files[dest] = b
	g.mu.Unlock()
	return nil
}

func (g *guest) Run(_ context.Context, argv []string) (string, int, error) {
	g.mu.Lock()
	g.runs = append(g.runs, argv)
	g.mu.Unlock()
	switch {
	case strings.HasSuffix(argv[0], "softwareupdate"):
		out, exit := "", 0
		switch {
		case g.sw != nil:
			out, exit = g.sw(argv)
		case argv[1] == "-l":
			out = "Software Update found the following new or updated software:\n" +
				"* Label: Command Line Tools for Xcode-16.4\n\tTitle: x\n* Label: Command Line Tools for Xcode-16.10\n\tTitle: y\n* Label: macOS 27.1\n"
		}
		if argv[1] == "-i" && exit == 0 {
			g.mu.Lock()
			g.clt = true
			g.mu.Unlock()
		}
		return out, exit, nil
	case slices.Equal(argv, guestagent.CLTGitArgv):
		g.mu.Lock()
		defer g.mu.Unlock()
		if g.cltGit != "" {
			return g.cltGit, 0, nil
		}
		if !g.clt {
			return "", 1, nil
		}
		return "git version 2.39.5 (Apple Git-154)", 0, nil
	case strings.HasSuffix(argv[len(argv)-1], "--version"):
		if v, ok := g.version[argv[0]]; ok {
			return v, 0, nil
		}
		return filepath.Base(argv[0]) + " " + map[string]string{"/usr/local/bin/claude": "2.1.310", "/usr/local/bin/codex": "0.164.0"}[argv[0]], 0, nil
	}
	return "", 0, nil
}

func (g *guest) DesktopPassword(_ context.Context, pw []byte) (bool, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.passwords = append(g.passwords, string(pw))
	if g.passwordSet != nil {
		return g.passwordSet(len(g.passwords)), nil
	}
	return true, nil
}

func (g *guest) Pointer(context.Context) (int, int, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.pointerX, g.pointerY, nil
}

func (g *guest) ToolsDial(context.Context) (string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.dialAsks = append(g.dialAsks, len(g.runs))
	if len(g.dials) > 0 {
		d := g.dials[0]
		if len(g.dials) > 1 {
			g.dials = g.dials[1:]
		}
		return d, nil
	}
	return macvm.ToolsDialConnected, nil
}

func (g *guest) AgentExec(_ context.Context, argv, env []string) (string, int, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.agentRuns = append(g.agentRuns, slices.Concat(argv, env))
	if g.selftest != nil {
		out, exit := g.selftest(env)
		return out, exit, nil
	}
	return "", 0, nil
}

func (g *guest) ran(prefix ...string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.ContainsFunc(g.runs, func(a []string) bool {
		return len(a) >= len(prefix) && slices.Equal(a[:len(prefix)], prefix)
	})
}

func (g *guest) ranCount(name string) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	n := 0
	for _, a := range g.runs {
		if strings.HasSuffix(a[0], name) {
			n++
		}
	}
	return n
}

func tarGz(t *testing.T, name string, body []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(zw)
	for _, m := range []struct {
		n string
		b []byte
	}{{"README", []byte("not it")}, {name, body}} {
		if err := tw.WriteHeader(&tar.Header{Name: m.n, Mode: 0o755, Size: int64(len(m.b)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		_, _ = tw.Write(m.b)
	}
	_ = tw.Close()
	_ = zw.Close()
	return buf.Bytes()
}

// toolsFixture serves two pinned artifacts from an httptest server.
type toolsFixture struct {
	srv     *httptest.Server
	claude  []byte
	codex   []byte // the member
	archive []byte
	hits    atomic.Int64
	tooling macvm.Tooling
	opts    macvm.ToolsOptions
}

func newTools(t *testing.T) *toolsFixture {
	t.Helper()
	f := &toolsFixture{claude: []byte("claude-binary-2.1.310"), codex: []byte("codex-binary-0.164.0")}
	f.archive = tarGz(t, "codex-aarch64-apple-darwin", f.codex)
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.hits.Add(1)
		switch r.URL.Path {
		case "/claude":
			_, _ = w.Write(f.claude)
		case "/codex.tar.gz":
			_, _ = w.Write(f.archive)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(f.srv.Close)
	f.tooling = macvm.Tooling{Version: 1, Harnesses: []macvm.ToolPin{
		{ID: macvm.HarnessClaudeCode, Version: "2.1.310", URL: f.srv.URL + "/claude", SHA256: shaHex(f.claude), Size: int64(len(f.claude)),
			Dest: "/usr/local/bin/claude", VersionArgv: []string{"/usr/local/bin/claude", "--version"}},
		{ID: macvm.HarnessCodexCLI, Version: "0.164.0", URL: f.srv.URL + "/codex.tar.gz", SHA256: shaHex(f.archive), Size: int64(len(f.archive)),
			Extract: "codex-aarch64-apple-darwin", Dest: "/usr/local/bin/codex", VersionArgv: []string{"/usr/local/bin/codex", "--version"}},
	}}
	f.opts = macvm.ToolsOptions{Tooling: f.tooling, Cache: t.TempDir(), HTTP: f.srv.Client()}
	return f
}

// stage is a ToolsStage whose boot hands out g and counts boots and stops.
func (f *toolsFixture) stage(g *guest, boots, stops *atomic.Int64) *macvm.ToolsStage {
	return &macvm.ToolsStage{
		ToolsOptions: f.opts,
		Boot: func(context.Context, macvm.MachineSpec) (macvm.ToolsGuest, func(context.Context) error, error) {
			boots.Add(1)
			return g, func(context.Context) error { stops.Add(1); return nil }, nil
		},
	}
}

func runStage(t *testing.T, s macvm.Stage2) macvm.ToolsResult {
	t.Helper()
	res, err := s.Run(context.Background(), macvm.Stage2Input{})
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func TestStage2InstallsPinnedHarnesses(t *testing.T) {
	f, g := newTools(t), newGuest()
	var boots, stops atomic.Int64
	res := runStage(t, f.stage(g, &boots, &stops))
	if want := []string{"none", "claude-code", "codex-cli"}; !slices.Equal(res.Harnesses, want) || len(res.Withheld) != 0 || !res.CLT {
		t.Fatalf("result = %+v", res)
	}
	if !bytes.Equal(g.files["/usr/local/bin/claude"], f.claude) || !bytes.Equal(g.files["/usr/local/bin/codex"], f.codex) {
		t.Fatalf("pushed files = %v", len(g.files))
	}
	if !g.ran("/usr/sbin/softwareupdate", "-i", "Command Line Tools for Xcode-16.10") {
		t.Fatalf("did not install the newest CLT: %v", g.runs)
	}
	if !g.ran("/bin/rm", "-f") || boots.Load() != 1 || stops.Load() != 1 {
		t.Fatalf("trigger left or VM not stopped: boots %d stops %d", boots.Load(), stops.Load())
	}
}

// A download that is not the pinned bytes is refused: nothing is pushed, the
// harness is withheld, the bad file is not kept, and the other harness is
// unaffected.
func TestStage2PinMismatchRefuses(t *testing.T) {
	f, g := newTools(t), newGuest()
	f.claude = []byte("claude-binary-2.1.399") // same length, other bytes: only the hash can tell
	var boots, stops atomic.Int64
	res := runStage(t, f.stage(g, &boots, &stops))
	if want := []string{"none", "codex-cli"}; !slices.Equal(res.Harnesses, want) {
		t.Fatalf("harnesses = %v", res.Harnesses)
	}
	if err := res.Withheld[macvm.HarnessClaudeCode]; !errors.Is(err, macvm.ErrPinMismatch) {
		t.Fatalf("withheld = %v", res.Withheld)
	}
	if _, ok := g.files["/usr/local/bin/claude"]; ok {
		t.Fatal("a mismatched download was pushed")
	}
	if des, _ := os.ReadDir(f.opts.Cache); slices.ContainsFunc(des, func(d os.DirEntry) bool {
		return strings.HasPrefix(d.Name(), "claude-code") && !strings.HasSuffix(d.Name(), ".lock")
	}) {
		t.Fatalf("mismatched download kept: %v", des)
	}
}

// An oversized body is a mismatch too, and a cached file that no longer
// matches is thrown away and fetched again.
func TestStage2CachedFileIsRechecked(t *testing.T) {
	f, g := newTools(t), newGuest()
	var boots, stops atomic.Int64
	runStage(t, f.stage(g, &boots, &stops))
	hits := f.hits.Load()
	runStage(t, f.stage(newGuest(), &boots, &stops))
	if f.hits.Load() != hits {
		t.Fatal("a verified cached download was fetched again")
	}
	if err := os.WriteFile(filepath.Join(f.opts.Cache, "claude-code-2.1.310.download"), []byte("tampered"), 0o600); err != nil {
		t.Fatal(err)
	}
	g2 := newGuest()
	runStage(t, f.stage(g2, &boots, &stops))
	if f.hits.Load() != hits+1 || !bytes.Equal(g2.files["/usr/local/bin/claude"], f.claude) {
		t.Fatalf("tampered cache reused: %d hits", f.hits.Load()-hits)
	}
}

func TestStage2VersionCheckWithholds(t *testing.T) {
	f, g := newTools(t), newGuest()
	g.version["/usr/local/bin/codex"] = "codex-cli 0.163.0"
	var boots, stops atomic.Int64
	res := runStage(t, f.stage(g, &boots, &stops))
	if want := []string{"none", "claude-code"}; !slices.Equal(res.Harnesses, want) || res.Withheld[macvm.HarnessCodexCLI] == nil {
		t.Fatalf("result = %+v", res)
	}
}

// No Command Line Tools, no harness: the base still serves "none", and
// nothing is downloaded. The install is tried twice.
func TestStage2CLTFailureLeavesNoneOnly(t *testing.T) {
	f, g := newTools(t), newGuest()
	g.sw = func(argv []string) (string, int) {
		if argv[1] == "-i" {
			return "", 1
		}
		return "* Label: Command Line Tools for Xcode-16.4\n", 0
	}
	var boots, stops atomic.Int64
	res := runStage(t, f.stage(g, &boots, &stops))
	if !slices.Equal(res.Harnesses, []string{"none"}) || res.CLT || len(res.Withheld) != 2 {
		t.Fatalf("result = %+v", res)
	}
	if f.hits.Load() != 0 || len(g.files) != 0 || g.ranCount("softwareupdate") != 4 {
		t.Fatalf("hits %d files %d softwareupdate runs %d", f.hits.Load(), len(g.files), g.ranCount("softwareupdate"))
	}
}

func TestStage2CLTRetriesOnce(t *testing.T) {
	f, g := newTools(t), newGuest()
	installs := 0
	g.sw = func(argv []string) (string, int) {
		if argv[1] == "-i" {
			installs++
			if installs == 1 {
				return "", 1
			}
			return "", 0
		}
		return "* Label: Command Line Tools for Xcode-16.4\n", 0
	}
	var boots, stops atomic.Int64
	if res := runStage(t, f.stage(g, &boots, &stops)); !res.CLT || len(res.Harnesses) != 3 {
		t.Fatalf("result = %+v", res)
	}
}

// A base whose Command Line Tools' git already runs needs no offer: softwareupdate is never asked, and the
// harnesses install (rc.13 field finding 1).
func TestStage2CLTAlreadyWorkingNeedsNoOffer(t *testing.T) {
	f, g := newTools(t), newGuest()
	g.clt = true
	g.sw = func([]string) (string, int) { return "No new software available.\n", 0 }
	var boots, stops atomic.Int64
	res := runStage(t, f.stage(g, &boots, &stops))
	if !res.CLT || len(res.Harnesses) != 3 || len(res.Withheld) != 0 {
		t.Fatalf("result = %+v", res)
	}
	if n := g.ranCount("softwareupdate"); n != 0 {
		t.Fatalf("softwareupdate ran %d times for Tools already installed", n)
	}
}

// A guest whose every command exits 0 is no proof the Tools are there: git must answer as git does. Otherwise the
// offer is asked for, and with none, every harness is withheld with the CLT reason.
func TestStage2CLTGitExitZeroIsNotGit(t *testing.T) {
	f, g := newTools(t), newGuest()
	g.cltGit = "No new software available."
	g.sw = func([]string) (string, int) { return "No new software available.\n", 0 }
	var boots, stops atomic.Int64
	res := runStage(t, f.stage(g, &boots, &stops))
	if res.CLT || !slices.Equal(res.Harnesses, []string{"none"}) || len(res.Withheld) != 2 {
		t.Fatalf("result = %+v", res)
	}
	if n := g.ranCount("softwareupdate"); n == 0 {
		t.Fatal("softwareupdate never ran: an exit 0 from git was taken as the Tools")
	}
}

// With no Tools and no offer, every harness is withheld with the CLT reason.
func TestStage2CLTNoOfferWithholds(t *testing.T) {
	f, g := newTools(t), newGuest()
	g.sw = func([]string) (string, int) { return "No new software available.\n", 0 }
	var boots, stops atomic.Int64
	res := runStage(t, f.stage(g, &boots, &stops))
	if res.CLT || !slices.Equal(res.Harnesses, []string{"none"}) || len(res.Withheld) != 2 {
		t.Fatalf("result = %+v", res)
	}
	for id, err := range res.Withheld {
		if !strings.HasPrefix(err.Error(), macvm.CLTFailurePrefix) || !strings.Contains(err.Error(), "offered no Command Line Tools") {
			t.Errorf("%s withheld for %v", id, err)
		}
	}
	if n := g.ranCount("softwareupdate"); n != 2 {
		t.Fatalf("softwareupdate -l ran %d times, want 2 (one per try)", n)
	}
}

// The predicates' value list for a withheld harness: a base does not wait out the Command Line Tools' hold
// (NeedsBaseToolsUpdate), a kept machine's resume does (NeedsToolsUpdate).
func TestNeedsToolsUpdateValueList(t *testing.T) {
	pin := macvm.ToolPin{ID: "claude-code", Version: "2.1.310", SHA256: "aa"}
	tooling := macvm.Tooling{Version: 1, Harnesses: []macvm.ToolPin{pin}}
	tried := time.Date(2026, 12, 6, 1, 0, 0, 0, time.UTC)
	want := macvm.PinRecord{Version: pin.Version, SHA256: pin.SHA256}
	write := func(rec macvm.ToolsRecord) string {
		dir := t.TempDir()
		b, err := json.Marshal(rec)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, macvm.ToolsRecordFile), b, 0o600); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	withheld := func(reason string) string {
		return write(macvm.ToolsRecord{Pins: map[string]macvm.PinRecord{}, TriedAt: tried,
			Withheld: map[string]macvm.WithheldRecord{pin.ID: {PinRecord: want, Reason: reason}}})
	}
	clt := withheld(macvm.CLTFailurePrefix + "softwareupdate offered no Command Line Tools")
	other := withheld("its version check printed nothing")
	current := write(macvm.ToolsRecord{Pins: map[string]macvm.PinRecord{pin.ID: want}, TriedAt: tried})
	bumped := macvm.Tooling{Version: 2, Harnesses: []macvm.ToolPin{{ID: pin.ID, Version: "2.1.311", SHA256: "bb"}}}
	for _, tc := range []struct {
		name       string
		dir        string
		t          macvm.Tooling
		at         time.Time
		base, kept bool
	}{
		{"withheld by the Tools, at once", clt, tooling, tried.Add(time.Second), true, false},
		{"withheld by the Tools, after the hour", clt, tooling, tried.Add(macvm.ToolsRetryAfter + time.Second), true, true},
		{"withheld otherwise, inside the hour", other, tooling, tried.Add(59 * time.Minute), false, false},
		{"withheld otherwise, after the hour", other, tooling, tried.Add(macvm.ToolsRetryAfter + time.Second), true, true},
		{"pin current", current, tooling, tried.Add(time.Second), false, false},
		{"new pin", current, bumped, tried.Add(time.Second), true, true},
	} {
		if got := macvm.NeedsBaseToolsUpdate(tc.dir, tc.t, "", tc.at); got != tc.base {
			t.Errorf("%s: NeedsBaseToolsUpdate = %v, want %v", tc.name, got, tc.base)
		}
		if got := macvm.NeedsToolsUpdate(tc.dir, tc.t, "", tc.at); got != tc.kept {
			t.Errorf("%s: NeedsToolsUpdate (a kept machine's) = %v, want %v", tc.name, got, tc.kept)
		}
	}
}

// A base prepared while softwareupdate offered no Tools gets them from a later automatic update (no
// Force) a minute on, with the same pins: no person runs a command.
func TestAutomaticUpdateInstallsCLTAfterNoOffer(t *testing.T) {
	f, tf, g := stage2Prep(t)
	g.sw = func([]string) (string, int) { return "No new software available.\n", 0 }
	m, err := macvm.Prepare(context.Background(), f.opts)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(m.Harnesses, []string{"none"}) {
		t.Fatalf("harnesses after no offer = %v", m.Harnesses)
	}
	base := f.opts.Layout.BaseDir(0)
	rec, err := macvm.ReadToolsRecord(base)
	if err != nil {
		t.Fatal(err)
	}
	o := updateOpts(f, tf, newGuest(), "0.10.0") // the offer is back
	o.Now = func() time.Time { return rec.TriedAt.Add(time.Minute) }
	m, changed, err := macvm.UpdateTools(context.Background(), o)
	if err != nil || !changed || !slices.Equal(m.Harnesses, []string{"none", "claude-code", "codex-cli"}) {
		t.Fatalf("automatic update: %+v changed %v err %v", m, changed, err)
	}
	if rec, _ := macvm.ReadToolsRecord(base); len(rec.Withheld) != 0 || rec.Pins["claude-code"].Version != "2.1.310" {
		t.Fatalf("record after the automatic update = %+v", rec)
	}
}

// `macos-vm update-tools` (Force) right after a try that found no offer installs the Tools at once.
func TestManualUpdateInstallsCLTAtOnce(t *testing.T) {
	f, tf, g := stage2Prep(t)
	g.sw = func([]string) (string, int) { return "No new software available.\n", 0 }
	if _, err := macvm.Prepare(context.Background(), f.opts); err != nil {
		t.Fatal(err)
	}
	rec, err := macvm.ReadToolsRecord(f.opts.Layout.BaseDir(0))
	if err != nil {
		t.Fatal(err)
	}
	o := updateOpts(f, tf, newGuest(), "0.10.0")
	o.Now = func() time.Time { return rec.TriedAt.Add(time.Second) }
	o.Force = true
	m, changed, err := macvm.UpdateTools(context.Background(), o)
	if err != nil || !changed || !slices.Equal(m.Harnesses, []string{"none", "claude-code", "codex-cli"}) {
		t.Fatalf("manual update: %+v changed %v err %v", m, changed, err)
	}
}

// A forced update of a fully provisioned base whose record comes out the same still swaps in what stage 2 did (it
// restores the guest agent, which may have been damaged at the same version) and records the try; marked as the
// Tools retry or not, a forced update is never left out.
func TestForcedSameRecordUpdateStillSwaps(t *testing.T) {
	for _, cltRetry := range []bool{false, true} {
		f, tf, _ := stage2Prep(t)
		before, err := macvm.Prepare(context.Background(), f.opts)
		if err != nil {
			t.Fatal(err)
		}
		base := f.opts.Layout.BaseDir(0)
		rec, err := macvm.ReadToolsRecord(base)
		if err != nil || len(rec.Withheld) != 0 {
			t.Fatalf("prepared record %+v %v, want every harness installed", rec, err)
		}
		gen, err := os.Stat(base)
		if err != nil {
			t.Fatal(err)
		}
		g := newGuest()
		o := updateOpts(f, tf, g, "0.10.0")
		o.HelperVersion, o.Force, o.CLTRetry = before.HelperVersion, true, cltRetry
		at := rec.TriedAt.Add(time.Minute)
		o.Now = func() time.Time { return at }
		if _, changed, err := macvm.UpdateTools(context.Background(), o); err != nil || !changed {
			t.Fatalf("CLTRetry %v: forced update changed %v err %v, want a swap", cltRetry, changed, err)
		}
		if _, ok := g.files["/usr/local/libexec/wardyn-guest-agent"]; !ok {
			t.Fatalf("CLTRetry %v: stage 2 did not restore the guest agent: %v", cltRetry, g.runs)
		}
		if now, err := os.Stat(base); err != nil || os.SameFile(gen, now) {
			t.Fatalf("CLTRetry %v: the base is the old generation (%v); the repaired one was not swapped in", cltRetry, err)
		}
		if after, _ := macvm.ReadToolsRecord(base); !after.TriedAt.Equal(at) {
			t.Fatalf("CLTRetry %v: tried %v, want %v", cltRetry, after.TriedAt, at)
		}
	}
}

// A harness withheld for a reason other than the Command Line Tools, again at the next try after its hold, is
// recorded again: TriedAt moves on, so the hold runs from this try. The Tools retry's mark does not change that.
func TestRepeatedNonCLTFailureRefreshesTriedAt(t *testing.T) {
	for _, cltRetry := range []bool{false, true} {
		f, tf, g := stage2Prep(t)
		g.version["/usr/local/bin/codex"] = "codex-cli 0.163.0"
		before, err := macvm.Prepare(context.Background(), f.opts)
		if err != nil {
			t.Fatal(err)
		}
		base := f.opts.Layout.BaseDir(0)
		rec, err := macvm.ReadToolsRecord(base)
		if w, ok := rec.Withheld[macvm.HarnessCodexCLI]; err != nil || !ok || strings.HasPrefix(w.Reason, macvm.CLTFailurePrefix) {
			t.Fatalf("prepared record %+v %v, want codex withheld for its version", rec, err)
		}
		ng := newGuest()
		ng.version["/usr/local/bin/codex"] = "codex-cli 0.163.0"
		o := updateOpts(f, tf, ng, "0.10.0")
		o.HelperVersion, o.CLTRetry = before.HelperVersion, cltRetry
		at := rec.TriedAt.Add(macvm.ToolsRetryAfter + time.Minute)
		o.Now = func() time.Time { return at }
		if _, changed, err := macvm.UpdateTools(context.Background(), o); err != nil || !changed {
			t.Fatalf("CLTRetry %v: changed %v err %v, want the try recorded", cltRetry, changed, err)
		}
		after, err := macvm.ReadToolsRecord(base)
		if err != nil || !after.TriedAt.Equal(at) || after.Withheld[macvm.HarnessCodexCLI].Reason == "" {
			t.Fatalf("CLTRetry %v: record %+v %v, want codex withheld again, tried %v", cltRetry, after, err, at)
		}
	}
}

// The value list of the left-out try: only the Command Line Tools retry (CLTRetry), not forced, of a base whose
// tools.json reads, where both records withhold harnesses only for the Tools and nothing else changed, leaves the
// base as it was. Every other row swaps and records the try's TriedAt.
func TestToolsUpdateLeftOutTryValueList(t *testing.T) {
	t0 := time.Date(2026, 12, 6, 1, 0, 0, 0, time.UTC)
	pin := macvm.PinRecord{Version: "2.1.310", SHA256: "aa"}
	record := func(at time.Time, reason string) macvm.ToolsRecord {
		return macvm.ToolsRecord{AgentVersion: "0.10.0", AgentRun: true, Pins: map[string]macvm.PinRecord{}, Harnesses: []string{"none"},
			TriedAt: at, ItemsDigest: "d1", Withheld: map[string]macvm.WithheldRecord{
				macvm.HarnessClaudeCode: {PinRecord: pin, Reason: macvm.CLTFailurePrefix + reason}}}
	}
	type try struct {
		o         macvm.UpdateOptions
		old, m    macvm.Manifest
		prev, rec macvm.ToolsRecord
		prevErr   error
	}
	withheld := func(x *try, prev, rec string) {
		x.prev.Withheld[macvm.HarnessCodexCLI] = macvm.WithheldRecord{PinRecord: pin, Reason: prev}
		x.rec.Withheld[macvm.HarnessCodexCLI] = macvm.WithheldRecord{PinRecord: pin, Reason: rec}
	}
	for _, tc := range []struct {
		name   string
		change func(*try)
		skip   bool
	}{
		{"the Tools retry finds no Tools again", func(*try) {}, true},
		{"a Tools reason in other words", func(x *try) { x.rec = record(x.rec.TriedAt, "softwareupdate timed out") }, true},
		{"nil and empty harnesses in the manifest", func(x *try) { x.old.Harnesses, x.m.Harnesses = []string{}, nil }, true},
		{"a kept machine", func(x *try) { x.o.KeptDir = "/kept" }, false},
		{"an unreadable tools.json", func(x *try) { x.prevErr = errors.New("unreadable") }, false},
		{"the helper version changed", func(x *try) { x.m.HelperVersion = "h2" }, false},
		{"the agent version changed", func(x *try) { x.m.AgentVersion = "0.10.1" }, false},
		{"a pin changed", func(x *try) { x.rec.Pins = map[string]macvm.PinRecord{macvm.HarnessCodexCLI: pin} }, false},
		{"the install list changed", func(x *try) { x.rec.ItemsDigest = "d2" }, false},
		{"another reason, different", func(x *try) { withheld(x, "version check: 0.163.0", "version check: 0.164.0") }, false},
		{"another reason, the same", func(x *try) { withheld(x, "version check: 0.163.0", "version check: 0.163.0") }, false},
		{"forced", func(x *try) { x.o.Force = true }, false},
		{"not the Tools retry", func(x *try) { x.o.CLTRetry = false }, false},
		{"the Tools installed", func(x *try) {
			x.rec.Withheld, x.rec.Pins = nil, map[string]macvm.PinRecord{macvm.HarnessClaudeCode: pin}
			x.rec.Harnesses = []string{"none", macvm.HarnessClaudeCode}
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			man := macvm.Manifest{AgentVersion: "0.10.0", HelperVersion: "h1", Harnesses: []string{"none"}}
			x := try{o: macvm.UpdateOptions{CLTRetry: true}, old: man, m: man, prev: record(t0, "no offer"), rec: record(t0.Add(time.Minute), "no offer")}
			tc.change(&x)
			nb := t.TempDir()
			skip, err := x.o.StageTry(nb, x.old, x.m, x.prev, x.prevErr, x.rec)
			if err != nil || skip != tc.skip {
				t.Fatalf("left out %v (%v), want %v", skip, err, tc.skip)
			}
			rec, err := macvm.ReadToolsRecord(nb)
			switch {
			case tc.skip && !errors.Is(err, os.ErrNotExist):
				t.Fatalf("a left-out try wrote tools.json: %v", err)
			case !tc.skip && (err != nil || !rec.TriedAt.Equal(x.rec.TriedAt)):
				t.Fatalf("tools.json %+v %v, want the try recorded at %v", rec, err, x.rec.TriedAt)
			}
		})
	}
}

// With no pins at all, and a guest agent to refresh, stage 2 pushes the agent.
func TestStage2ReplacesGuestAgent(t *testing.T) {
	f, g := newTools(t), newGuest()
	bin := filepath.Join(t.TempDir(), "agent")
	if err := os.WriteFile(bin, []byte("new agent"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.opts.Agent = &macvm.AgentPin{Version: "0.10.1", Path: bin, Dest: "/usr/local/libexec/wardyn-guest-agent"}
	var boots, stops atomic.Int64
	res := runStage(t, f.stage(g, &boots, &stops))
	if res.AgentVersion != "0.10.1" || string(g.files["/usr/local/libexec/wardyn-guest-agent"]) != "new agent" {
		t.Fatalf("agent not replaced: %+v", res)
	}
	// The same build is the run launcher: every run's workload starts through it.
	if !res.AgentRun || string(g.files[guestagent.MacAgentRunPath]) != "new agent" {
		t.Fatalf("no run launcher at %s: %+v", guestagent.MacAgentRunPath, res)
	}
}

// A base whose record has no run launcher (an rc.8 base) wants a tools update even at the runner's own
// agent build, so its runs can start.
func TestNeedsToolsUpdateWithoutTheRunLauncher(t *testing.T) {
	f, tf, _ := stage2Prep(t)
	if _, err := macvm.Prepare(context.Background(), f.opts); err != nil {
		t.Fatal(err)
	}
	base := f.opts.Layout.BaseDir(0)
	if macvm.NeedsToolsUpdate(base, tf.tooling, "0.10.0", time.Now()) {
		t.Fatal("a base with its launcher wants an update")
	}
	rec, err := macvm.ReadToolsRecord(base)
	if err != nil || !rec.AgentRun {
		t.Fatalf("record %+v %v", rec, err)
	}
	rec.AgentRun = false
	b, _ := json.Marshal(rec)
	if err := os.WriteFile(filepath.Join(base, macvm.ToolsRecordFile), b, 0o600); err != nil {
		t.Fatal(err)
	}
	if !macvm.NeedsToolsUpdate(base, tf.tooling, "0.10.0", time.Now()) {
		t.Fatal("a base without the run launcher does not want an update")
	}
}

func TestParseToolingRefusesLoosePins(t *testing.T) {
	good := func(mut func(p *macvm.ToolPin)) error {
		p := macvm.ToolPin{ID: "claude-code", Version: "2.1.310", URL: "https://example.test/c", SHA256: strings.Repeat("a", 64), Size: 10,
			Dest: "/usr/local/bin/claude", VersionArgv: []string{"/usr/local/bin/claude", "--version"}}
		mut(&p)
		_, err := macvm.ParseTooling([]byte(fmt.Sprintf(`{"version":1,"harnesses":[%s]}`, mustJSON(t, p))))
		return err
	}
	if err := good(func(*macvm.ToolPin) {}); err != nil {
		t.Fatalf("a good pin: %v", err)
	}
	for name, mut := range map[string]func(*macvm.ToolPin){
		"latest":        func(p *macvm.ToolPin) { p.Version = "latest" },
		"range":         func(p *macvm.ToolPin) { p.Version = "2.1" },
		"no sha":        func(p *macvm.ToolPin) { p.SHA256 = "" },
		"upper sha":     func(p *macvm.ToolPin) { p.SHA256 = strings.Repeat("A", 64) },
		"http":          func(p *macvm.ToolPin) { p.URL = "http://example.test/c" },
		"unknown id":    func(p *macvm.ToolPin) { p.ID = "latest" },
		"no size":       func(p *macvm.ToolPin) { p.Size = 0 },
		"relative":      func(p *macvm.ToolPin) { p.Dest = "bin/claude" },
		"no check":      func(p *macvm.ToolPin) { p.VersionArgv = nil },
		"traversal":     func(p *macvm.ToolPin) { p.Dest = "/usr/local/../etc/x" },
		"none is not":   func(p *macvm.ToolPin) { p.ID = "none" },
		"argv not dest": func(p *macvm.ToolPin) { p.VersionArgv = []string{"/usr/bin/true", "--version"} },
	} {
		if err := good(mut); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := macvm.ParseTooling([]byte(`{"version":1,"harnesses":[],"extra":1}`)); err == nil {
		t.Error("unknown field accepted")
	}
}

func mustJSON(t *testing.T, p macvm.ToolPin) string {
	t.Helper()
	var b bytes.Buffer
	b.WriteString(fmt.Sprintf(`{"id":%q,"version":%q,"url":%q,"sha256":%q,"size":%d,"dest":%q,"version_argv":[`, p.ID, p.Version, p.URL, p.SHA256, p.Size, p.Dest))
	for i, a := range p.VersionArgv {
		if i > 0 {
			b.WriteString(",")
		}
		b.WriteString(fmt.Sprintf("%q", a))
	}
	b.WriteString("]}")
	return b.String()
}

// The shipped pins parse, and their ids are the harness catalog's.
func TestShippedToolingMatchesCatalog(t *testing.T) {
	b, err := os.ReadFile("../../deploy/macos-guest/tooling.json")
	if err != nil {
		t.Fatal(err)
	}
	tl, err := macvm.ParseTooling(b)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, p := range tl.Harnesses {
		ids = append(ids, p.ID)
	}
	if !slices.Equal(ids, []string{macvm.HarnessClaudeCode, macvm.HarnessCodexCLI}) {
		t.Fatalf("ids = %v", ids)
	}
	cat, err := os.ReadFile("../api/harness.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range ids {
		if !strings.Contains(string(cat), fmt.Sprintf("ID: %q,", id)) {
			t.Errorf("%s is not a harness in internal/api/harness.go", id)
		}
	}
}

// stage2Prep wires f's Prepare to run the given stage 2.
func stage2Prep(t *testing.T) (*prepFixture, *toolsFixture, *guest) {
	t.Helper()
	f, tf, g := newPrep(t), newTools(t), newGuest()
	// Prepare pushes this helper's guest agent build, the one stage 1 installed.
	bin := filepath.Join(t.TempDir(), "agent")
	if err := os.WriteFile(bin, []byte("agent 0.10.0"), 0o600); err != nil {
		t.Fatal(err)
	}
	tf.opts.Agent = &macvm.AgentPin{Version: "0.10.0", Path: bin, Dest: "/usr/local/libexec/wardyn-guest-agent"}
	var boots, stops atomic.Int64
	f.opts.Stage2 = tf.stage(g, &boots, &stops)
	return f, tf, g
}

func TestPrepareRunsStage2(t *testing.T) {
	f, tf, _ := stage2Prep(t)
	m, err := macvm.Prepare(context.Background(), f.opts)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"none", "claude-code", "codex-cli"}; !slices.Equal(m.Harnesses, want) {
		t.Fatalf("manifest harnesses = %v", m.Harnesses)
	}
	base := f.opts.Layout.BaseDir(0)
	if macvm.NeedsToolsUpdate(base, tf.tooling, "0.10.0", time.Now()) {
		t.Fatal("a base stage 2 just finished wants an update")
	}
	tf.tooling.Harnesses[0].Version = "2.1.311"
	if !macvm.NeedsToolsUpdate(base, tf.tooling, "0.10.0", time.Now()) || !macvm.NeedsToolsUpdate(base, tf.tooling, "0.10.1", time.Now()) {
		t.Fatal("a changed pin or agent build was not noticed")
	}
	if !f.ev.has(macvm.PhaseTools) {
		t.Fatal("no tools phase reported")
	}
}

// failingStage2 stops the first time as a cut-short stage 2 does (the Mac lost
// power), then runs the real one.
type failingStage2 struct {
	next  macvm.Stage2
	calls atomic.Int64
}

func (s *failingStage2) Run(ctx context.Context, in macvm.Stage2Input) (macvm.ToolsResult, error) {
	if s.calls.Add(1) == 1 {
		return macvm.ToolsResult{}, errors.New("power lost")
	}
	return s.next.Run(ctx, in)
}

// An interrupted stage 2 leaves no ready base: the next Prepare discards the
// partial base and restarts from create with the cached restore image.
func TestPrepareInterruptedStage2RestartsFromCreate(t *testing.T) {
	f, _, _ := stage2Prep(t)
	st := &failingStage2{next: f.opts.Stage2}
	f.opts.Stage2 = st
	if _, err := macvm.Prepare(context.Background(), f.opts); err == nil {
		t.Fatal("the cut-short prepare succeeded")
	}
	if _, err := macvm.ReadyBase(f.opts.Layout.BaseDir(0)); err == nil {
		t.Fatal("a base with an unfinished stage 2 is ready")
	}
	reqs := f.srv.reqs.Load()
	m, err := macvm.Prepare(context.Background(), f.opts)
	if err != nil {
		t.Fatal(err)
	}
	if f.eng.Installs() != 2 || f.fb.Boots() != 2 || st.calls.Load() != 2 {
		t.Fatalf("installs %d first boots %d stage 2 runs %d: want a full restart from create", f.eng.Installs(), f.fb.Boots(), st.calls.Load())
	}
	if f.srv.reqs.Load() != reqs {
		t.Fatal("the restore image was downloaded again")
	}
	if len(m.Harnesses) != 3 {
		t.Fatalf("harnesses = %v", m.Harnesses)
	}
}

// Stage 2 starts only on AC.
func TestPrepareStage2WaitsForAC(t *testing.T) {
	f, _, _ := stage2Prep(t)
	f.ev.on = func(ev macvm.PrepareEvent) {
		if ev.Phase == macvm.PhaseBootstrap && !ev.Paused {
			f.power.set(false) // on battery as stage 1 starts: stage 1 is not paused
		}
		if ev.Phase == macvm.PhaseTools && ev.Paused {
			go f.power.set(true)
		}
	}
	if _, err := macvm.Prepare(context.Background(), f.opts); err != nil {
		t.Fatal(err)
	}
	if !f.ev.paused(macvm.PhaseTools) || f.ev.paused(macvm.PhaseBootstrap) {
		t.Fatalf("tools paused %v, bootstrap paused %v", f.ev.paused(macvm.PhaseTools), f.ev.paused(macvm.PhaseBootstrap))
	}
}

func updateOpts(f *prepFixture, tf *toolsFixture, g *guest, agent string) macvm.UpdateOptions {
	var boots, stops atomic.Int64
	return macvm.UpdateOptions{
		Engine: f.eng, Layout: f.opts.Layout, Power: f.power, PowerPoll: f.opts.PowerPoll,
		Stage: tf.stage(g, &boots, &stops), Tooling: tf.tooling, AgentVersion: agent,
		CPUs: 4, MemoryMiB: 8192, HelperVersion: "test2",
	}
}

func TestUpdateToolsClonesAndSwaps(t *testing.T) {
	f, tf, _ := stage2Prep(t)
	before, err := macvm.Prepare(context.Background(), f.opts)
	if err != nil {
		t.Fatal(err)
	}
	base := f.opts.Layout.BaseDir(0)
	// Up to date: nothing runs.
	g := newGuest()
	if _, changed, err := macvm.UpdateTools(context.Background(), updateOpts(f, tf, g, "0.10.0")); err != nil || changed || len(g.runs) != 0 {
		t.Fatalf("no-op update: changed %v err %v runs %d", changed, err, len(g.runs))
	}
	// New pin and a new guest agent.
	tf.claude = []byte("claude-binary-2.1.311")
	tf.tooling.Harnesses[0].Version, tf.tooling.Harnesses[0].SHA256, tf.tooling.Harnesses[0].Size = "2.1.311", shaHex(tf.claude), int64(len(tf.claude))
	tf.opts.Tooling = tf.tooling
	bin := filepath.Join(t.TempDir(), "agent")
	_ = os.WriteFile(bin, []byte("agent 0.10.1"), 0o600)
	tf.opts.Agent = &macvm.AgentPin{Version: "0.10.1", Path: bin, Dest: "/usr/local/libexec/wardyn-guest-agent"}
	g = newGuest()
	g.version["/usr/local/bin/claude"] = "claude 2.1.311"
	m, changed, err := macvm.UpdateTools(context.Background(), updateOpts(f, tf, g, "0.10.1"))
	if err != nil || !changed {
		t.Fatalf("update: changed %v err %v", changed, err)
	}
	if m.AgentVersion != "0.10.1" || m.HelperVersion != "test2" || m.IPSWSHA256 != before.IPSWSHA256 || !slices.Equal(m.Harnesses, before.Harnesses) {
		t.Fatalf("manifest = %+v", m)
	}
	if got, err := macvm.ReadyBase(base); err != nil || got.AgentVersion != "0.10.1" {
		t.Fatalf("base after swap: %+v %v", got, err)
	}
	if macvm.NeedsToolsUpdate(base, tf.tooling, "0.10.1", time.Now()) {
		t.Fatal("an updated base still wants an update")
	}
	for _, leftover := range []string{base + ".update"} {
		if _, err := os.Stat(leftover); !os.IsNotExist(err) {
			t.Fatalf("%s left behind", leftover)
		}
	}
	a, _ := os.ReadFile(filepath.Join(base, macvm.MachineIDFile))
	if len(a) == 0 {
		t.Fatal("the swapped base lost its machine identifier")
	}
}

// A failed update leaves the old base as it was.
func TestUpdateToolsFailureKeepsOldBase(t *testing.T) {
	f, tf, _ := stage2Prep(t)
	if _, err := macvm.Prepare(context.Background(), f.opts); err != nil {
		t.Fatal(err)
	}
	base := f.opts.Layout.BaseDir(0)
	o := updateOpts(f, tf, newGuest(), "0.10.1")
	o.Stage = &failingStage2{next: o.Stage}
	if _, changed, err := macvm.UpdateTools(context.Background(), o); err == nil || changed {
		t.Fatalf("update: changed %v err %v", changed, err)
	}
	if m, err := macvm.ReadyBase(base); err != nil || m.AgentVersion != "0.10.0" {
		t.Fatalf("old base damaged: %+v %v", m, err)
	}
	if _, err := os.Stat(base + ".update"); !os.IsNotExist(err) {
		t.Fatal("the failed clone was left behind")
	}
}

func (e *events) has(phase string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.ContainsFunc(e.evs, func(ev macvm.PrepareEvent) bool { return ev.Phase == phase })
}

// hookStage is a Stage2 that runs fn.
type hookStage func(ctx context.Context, in macvm.Stage2Input) (macvm.ToolsResult, error)

func (h hookStage) Run(ctx context.Context, in macvm.Stage2Input) (macvm.ToolsResult, error) {
	return h(ctx, in)
}

var noneOnly = macvm.ToolsResult{Harnesses: []string{macvm.HarnessNone}}

// A harness stage 2 withheld is recorded with its reason and not as installed,
// so it is tried again: by an automatic update after the delay, at once when
// its pin changes, and by any update that is asked for.
func TestWithheldHarnessIsRetried(t *testing.T) {
	f, tf, _ := stage2Prep(t)
	good := tf.claude
	tf.claude = []byte("claude-binary-2.1.399") // not what the pin says
	m, err := macvm.Prepare(context.Background(), f.opts)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"none", "codex-cli"}; !slices.Equal(m.Harnesses, want) {
		t.Fatalf("harnesses = %v", m.Harnesses)
	}
	base := f.opts.Layout.BaseDir(0)
	rec, err := macvm.ReadToolsRecord(base)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := rec.Pins["claude-code"]; ok || rec.Withheld["claude-code"].Reason == "" || rec.Withheld["claude-code"].Version != "2.1.310" || rec.Pins["codex-cli"].Version == "" {
		t.Fatalf("record = %+v", rec)
	}
	tried := rec.TriedAt
	if macvm.NeedsToolsUpdate(base, tf.tooling, "0.10.0", tried.Add(10*time.Minute)) {
		t.Fatal("a withheld harness was retried inside the delay")
	}
	if !macvm.NeedsToolsUpdate(base, tf.tooling, "0.10.0", tried.Add(macvm.ToolsRetryAfter+time.Minute)) {
		t.Fatal("a withheld harness is never retried")
	}
	bumped := tf.tooling
	bumped.Harnesses = slices.Clone(tf.tooling.Harnesses)
	bumped.Harnesses[0].Version = "2.1.311"
	if !macvm.NeedsToolsUpdate(base, bumped, "0.10.0", tried.Add(time.Minute)) {
		t.Fatal("a new pin for a withheld harness waited out the delay")
	}
	// The artifact is fixed. Inside the delay an automatic update does nothing...
	tf.claude = good
	o := updateOpts(f, tf, newGuest(), "0.10.0")
	o.Now = func() time.Time { return tried.Add(10 * time.Minute) }
	if _, changed, err := macvm.UpdateTools(context.Background(), o); err != nil || changed {
		t.Fatalf("update inside the delay: changed %v err %v", changed, err)
	}
	// ...and one that is asked for retries it.
	o.Force = true
	m, changed, err := macvm.UpdateTools(context.Background(), o)
	if err != nil || !changed || !slices.Equal(m.Harnesses, []string{"none", "claude-code", "codex-cli"}) {
		t.Fatalf("forced update: %+v changed %v err %v", m, changed, err)
	}
	if rec, _ := macvm.ReadToolsRecord(base); len(rec.Withheld) != 0 || rec.Pins["claude-code"].Version != "2.1.310" {
		t.Fatalf("record after retry = %+v", rec)
	}
}

// A clone that starts while an update is in stage 2 does not wait for it: it
// takes the old base at once.
func TestCloneDuringUpdateTakesOldBase(t *testing.T) {
	f, tf, _ := stage2Prep(t)
	if _, err := macvm.Prepare(context.Background(), f.opts); err != nil {
		t.Fatal(err)
	}
	base := f.opts.Layout.BaseDir(0)
	for n, c := range map[string]string{macvm.DiskFile: "gen1-disk", macvm.AuxFile: "gen1-aux"} {
		if err := os.WriteFile(filepath.Join(base, n), []byte(c), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	runDir := filepath.Join(t.TempDir(), "run")
	o := updateOpts(f, tf, newGuest(), "")
	o.Force = true
	o.Stage = hookStage(func(_ context.Context, in macvm.Stage2Input) (macvm.ToolsResult, error) {
		_ = os.WriteFile(in.Spec.DiskPath, []byte("gen2-disk"), 0o600)
		_ = os.WriteFile(in.Spec.AuxPath, []byte("gen2-aux"), 0o600)
		cloned := make(chan error, 1)
		go func() {
			_, err := macvm.CloneRun(f.eng, base, runDir, macvm.IdentityFresh)
			cloned <- err
		}()
		select {
		case err := <-cloned:
			if err != nil {
				t.Errorf("clone during stage 2: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Error("a clone waited for the update's stage 2")
		}
		return noneOnly, nil
	})
	if _, changed, err := macvm.UpdateTools(context.Background(), o); err != nil || !changed {
		t.Fatalf("update: changed %v err %v", changed, err)
	}
	d, _ := os.ReadFile(filepath.Join(runDir, macvm.DiskFile))
	a, _ := os.ReadFile(filepath.Join(runDir, macvm.AuxFile))
	if string(d) != "gen1-disk" || string(a) != "gen1-aux" {
		t.Fatalf("clone saw disk %q aux %q, want the old base", d, a)
	}
	if d, _ := os.ReadFile(filepath.Join(base, macvm.DiskFile)); string(d) != "gen2-disk" {
		t.Fatalf("base after the update holds %q", d)
	}
	// A clone after the swap gets the new generation.
	after := filepath.Join(t.TempDir(), "run2")
	if _, err := macvm.CloneRun(f.eng, base, after, macvm.IdentityFresh); err != nil {
		t.Fatal(err)
	}
	if d, _ := os.ReadFile(filepath.Join(after, macvm.DiskFile)); string(d) != "gen2-disk" {
		t.Fatalf("clone after the swap saw %q", d)
	}
	if _, err := os.Stat(base + ".update"); !os.IsNotExist(err) {
		t.Fatal("the old generation was left behind")
	}
}

// Two updates of one base never overlap: one that starts while another runs is refused at once, and one
// that starts after it ends runs.
func TestConcurrentUpdatesSerialise(t *testing.T) {
	f, tf, _ := stage2Prep(t)
	if _, err := macvm.Prepare(context.Background(), f.opts); err != nil {
		t.Fatal(err)
	}
	var cur, peak, runs atomic.Int64
	entered, release := make(chan struct{}), make(chan struct{})
	stage := hookStage(func(context.Context, macvm.Stage2Input) (macvm.ToolsResult, error) {
		n := cur.Add(1)
		for p := peak.Load(); n > p && !peak.CompareAndSwap(p, n); p = peak.Load() {
		}
		if runs.Add(1) == 1 {
			close(entered)
			<-release
		}
		cur.Add(-1)
		return noneOnly, nil
	})
	update := func() error {
		o := updateOpts(f, tf, newGuest(), "")
		o.Force, o.Stage = true, stage
		_, _, err := macvm.UpdateTools(context.Background(), o)
		return err
	}
	first := make(chan error, 1)
	go func() { first <- update() }()
	<-entered
	if err := update(); !errors.Is(err, macvm.ErrToolsUpdateBusy) {
		t.Fatalf("an update while another runs: %v", err)
	}
	close(release)
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	if err := update(); err != nil {
		t.Fatalf("an update after the first ended: %v", err)
	}
	if peak.Load() != 1 || runs.Load() != 2 {
		t.Fatalf("peak concurrency %d over %d runs", peak.Load(), runs.Load())
	}
}

func TestUpdateToolsRefusesWhatItCannotDo(t *testing.T) {
	f, tf, _ := stage2Prep(t)
	if _, err := macvm.Prepare(context.Background(), f.opts); err != nil {
		t.Fatal(err)
	}
	base := f.opts.Layout.BaseDir(0)
	before, _ := os.ReadFile(filepath.Join(base, macvm.ToolsRecordFile))
	// No power source: refused, not a panic.
	o := updateOpts(f, tf, newGuest(), "")
	o.Power, o.Force = nil, true
	if _, _, err := macvm.UpdateTools(context.Background(), o); err == nil {
		t.Fatal("a nil power source was accepted")
	}
	// A guest agent build the stage has no binary for.
	var boots, stops atomic.Int64
	o = updateOpts(f, tf, newGuest(), "0.10.1")
	o.Stage = tf.stage(newGuest(), &boots, &stops)
	if _, _, err := macvm.UpdateTools(context.Background(), o); err == nil || boots.Load() != 0 {
		t.Fatalf("an agent build with nothing to install: err %v", err)
	}
	// A stage that does not report the build it was asked for.
	o.Stage = hookStage(func(context.Context, macvm.Stage2Input) (macvm.ToolsResult, error) { return noneOnly, nil })
	if _, changed, err := macvm.UpdateTools(context.Background(), o); err == nil || changed {
		t.Fatalf("a stage that skipped the agent: changed %v err %v", changed, err)
	}
	if after, _ := os.ReadFile(filepath.Join(base, macvm.ToolsRecordFile)); !bytes.Equal(before, after) {
		t.Fatal("a refused update changed the base")
	}
}

func TestUpdateToolsReportsWaitingForAC(t *testing.T) {
	f, tf, _ := stage2Prep(t)
	if _, err := macvm.Prepare(context.Background(), f.opts); err != nil {
		t.Fatal(err)
	}
	f.power.set(false)
	ev := &events{}
	ev.on = func(e macvm.PrepareEvent) {
		if e.Phase == macvm.PhaseTools && e.Paused {
			go f.power.set(true)
		}
	}
	o := updateOpts(f, tf, newGuest(), "")
	o.Force, o.Progress = true, ev.add
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, changed, err := macvm.UpdateTools(ctx, o)
	ev.mu.Lock()
	defer ev.mu.Unlock()
	if !slices.ContainsFunc(ev.evs, func(e macvm.PrepareEvent) bool {
		return e.Phase == macvm.PhaseTools && e.Paused && e.Detail == "waiting for AC power"
	}) {
		t.Fatalf("changed %v err %v events = %+v", changed, err, ev.evs)
	}
}

// The tools update stamps the dial it reports, so `macos-vm status` can order it against a run boot's
// record by the dial's own clock instead of by when the update's log was last appended to.
func TestUpdateToolsStampsTheDialItReports(t *testing.T) {
	f, tf, _ := stage2Prep(t)
	if _, err := macvm.Prepare(context.Background(), f.opts); err != nil {
		t.Fatal(err)
	}
	ev := &events{}
	o := updateOpts(f, tf, newGuest(), "")
	o.Force, o.Progress = true, ev.add
	before := time.Now().UnixNano()
	if _, _, err := macvm.UpdateTools(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	ev.mu.Lock()
	defer ev.mu.Unlock()
	n := 0
	for _, e := range ev.evs {
		if e.ToolsDial == "" {
			continue
		}
		n++
		if e.ToolsDialAt < before || e.ToolsDialAt > time.Now().UnixNano() {
			t.Errorf("dial %q stamped %d, want a time from this update (>= %d)", e.ToolsDial, e.ToolsDialAt, before)
		}
	}
	if n != 1 {
		t.Fatalf("dial events = %d, want 1: %+v", n, ev.evs)
	}
}

// A download never follows a redirect off https.
func TestDownloadRefusesRedirectToHTTP(t *testing.T) {
	var plainHits atomic.Int64
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		plainHits.Add(1)
		_, _ = w.Write([]byte("claude-binary-2.1.310"))
	}))
	t.Cleanup(plain.Close)
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, plain.URL+"/claude", http.StatusFound)
	}))
	t.Cleanup(tlsSrv.Close)
	body := []byte("claude-binary-2.1.310")
	pin := macvm.ToolPin{ID: macvm.HarnessClaudeCode, Version: "2.1.310", URL: tlsSrv.URL + "/claude", SHA256: shaHex(body), Size: int64(len(body)),
		Dest: "/usr/local/bin/claude", VersionArgv: []string{"/usr/local/bin/claude", "--version"}}
	st := &macvm.ToolsStage{ToolsOptions: macvm.ToolsOptions{Tooling: macvm.Tooling{Version: 1, Harnesses: []macvm.ToolPin{pin}}, Cache: t.TempDir(), HTTP: tlsSrv.Client()},
		Boot: func(context.Context, macvm.MachineSpec) (macvm.ToolsGuest, func(context.Context) error, error) {
			return newGuest(), func(context.Context) error { return nil }, nil
		}}
	res := runStage(t, st)
	if err := res.Withheld[macvm.HarnessClaudeCode]; err == nil || !strings.Contains(err.Error(), "redirect") || plainHits.Load() != 0 {
		t.Fatalf("withheld = %v, plain hits %d", res.Withheld, plainHits.Load())
	}
}

// What a crashed update left behind is swept by the next call under the update
// lock, even when that call finds nothing to update.
func TestUpdateToolsSweepsLeftoversEvenWhenCurrent(t *testing.T) {
	f, tf, _ := stage2Prep(t)
	if _, err := macvm.Prepare(context.Background(), f.opts); err != nil {
		t.Fatal(err)
	}
	base := f.opts.Layout.BaseDir(0)
	if err := os.MkdirAll(base+".update", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base+".update", macvm.DiskFile), []byte("old generation"), 0o600); err != nil {
		t.Fatal(err)
	}
	g := newGuest()
	if _, changed, err := macvm.UpdateTools(context.Background(), updateOpts(f, tf, g, "0.10.0")); err != nil || changed || len(g.runs) != 0 {
		t.Fatalf("update of a current base: changed %v err %v runs %d", changed, err, len(g.runs))
	}
	if _, err := os.Stat(base + ".update"); !os.IsNotExist(err) {
		t.Fatalf("leftover generation kept: %v", err)
	}
}

// A stage 2 whose boot runnerd stopped through its ctl.sock fails with that,
// however far the install got: no base is published from a stopped boot.
func TestStage2StoppedThroughCtlSockFails(t *testing.T) {
	f, g := newTools(t), newGuest()
	s := f.stage(g, new(atomic.Int64), new(atomic.Int64))
	s.Boot = func(context.Context, macvm.MachineSpec) (macvm.ToolsGuest, func(context.Context) error, error) {
		return g, func(context.Context) error { return macvm.ErrStage2Stopped }, nil
	}
	if _, err := s.Run(context.Background(), macvm.Stage2Input{}); !errors.Is(err, macvm.ErrStage2Stopped) || strings.Contains(err.Error(), "shut down cleanly") {
		t.Fatalf("run: %v, want ErrStage2Stopped as itself", err)
	}
}

// Every command the Command Line Tools install issues must be one the guest
// agent's tools mode runs as root; a drift is otherwise found only as a refusal
// on a real guest.
func TestStage2CLTCommandsPassTheGuestAgentAllowlist(t *testing.T) {
	f, g := newTools(t), newGuest()
	var boots, stops atomic.Int64
	runStage(t, f.stage(g, &boots, &stops))
	g.mu.Lock()
	defer g.mu.Unlock()
	checked := 0
	for _, argv := range g.runs {
		if filepath.Dir(argv[0]) == guestagent.MacToolsBinDir {
			continue // a pushed CLI's version check: the allowlist wants the file on disk
		}
		if err := guestagent.ToolsExecAllowed(argv, guestagent.MacToolsBinDir); err != nil {
			t.Errorf("installCLT issued %q, which the guest agent refuses: %v", argv, err)
		}
		checked++
	}
	// git --version, touch, softwareupdate -l, softwareupdate -i, git --version, rm -f; then the guest posture's six reads
	if checked != 12 {
		t.Fatalf("checked %d guest commands, want the 6 of the CLT install and the 6 posture reads: %q", checked, g.runs)
	}
}

// Stage 2 ends with the run launcher's self-test as the agent user, as a command run and per harness:
// a harness that fails it is withheld with the end of its output.
func TestStage2SelftestWithholdsAFailingHarness(t *testing.T) {
	f, g := newTools(t), newGuest()
	g.selftest = func(env []string) (string, int) {
		if slices.Contains(env, "WARDYN_START_HARNESS=codex-cli") {
			return "  FAIL    /usr/local/bin/codex --version: exit status 1", 1
		}
		return "", 0
	}
	var boots, stops atomic.Int64
	res := runStage(t, f.stage(g, &boots, &stops))
	if want := []string{"none", "claude-code"}; !slices.Equal(res.Harnesses, want) {
		t.Fatalf("harnesses %v", res.Harnesses)
	}
	if w := res.Withheld["codex-cli"]; w == nil || w.Error() != macvm.SelftestFailurePrefix+"FAIL    /usr/local/bin/codex --version: exit status 1" {
		t.Fatalf("withheld %v", res.Withheld)
	}
	if _, ok := res.Pins["codex-cli"]; ok {
		t.Fatal("a harness that failed its self-test kept its pin")
	}
	for _, want := range [][]string{
		{guestagent.MacAgentRunPath, "--selftest", "WARDYN_TASK_MODE=exec"},
		{guestagent.MacAgentRunPath, "--selftest", "WARDYN_HARNESSES=claude-code", "WARDYN_START_HARNESS=claude-code"},
		{guestagent.MacAgentRunPath, "--selftest", "WARDYN_HARNESSES=codex-cli", "WARDYN_START_HARNESS=codex-cli"},
	} {
		if !slices.ContainsFunc(g.agentRuns, func(a []string) bool { return slices.Equal(a, want) }) {
			t.Errorf("no self-test %q in %q", want, g.agentRuns)
		}
	}
	if g.ran(guestagent.MacAgentRunPath) {
		t.Error("the self-test ran as root, not as the agent user")
	}
}

// A base whose command run fails the self-test cannot start a run: stage 2 fails and prepare publishes
// no base.
func TestPrepareFailingSelftestPublishesNoBase(t *testing.T) {
	f, _, g := stage2Prep(t)
	g.selftest = func(env []string) (string, int) {
		if slices.Contains(env, "WARDYN_TASK_MODE=exec") {
			return "  FAIL    /bin/sh: not executable", 1
		}
		return "", 0
	}
	_, err := macvm.Prepare(context.Background(), f.opts)
	// The copy canon's base error (MAC-A11), byte for byte, with the output on one line.
	if want := "The launcher's self-test failed in the base, so it was not published: FAIL /bin/sh: not executable. Run `wardyn-runnerd macos-vm prepare` to try again."; err == nil || err.Error() != want {
		t.Fatalf("prepare: %v", err)
	}
	if _, err := macvm.ReadyBase(f.opts.Layout.BaseDir(0)); err == nil {
		t.Fatal("a base that cannot start a run was published")
	}
}

// The guest agent classifies its tools-port dial only on the host's first tools request, so stage 2
// reads it after the tools are installed, asks again while it is unclassified, and reports one that
// never is as pending, never as a transport failure.
func TestStage2ReadsTheToolsDialAfterTheFirstToolsRequest(t *testing.T) {
	defer macvm.SetToolsDialAsks(3, time.Millisecond)()
	f, g := newTools(t), newGuest()
	g.dials = []string{"", "", macvm.ToolsDialConnected}
	var boots, stops atomic.Int64
	if res := runStage(t, f.stage(g, &boots, &stops)); res.ToolsDial != macvm.ToolsDialConnected {
		t.Fatalf("tools dial %q", res.ToolsDial)
	}
	if len(g.dialAsks) == 0 || g.dialAsks[0] == 0 {
		t.Fatalf("the dial was read before any tools request: %v", g.dialAsks)
	}
	g = newGuest()
	g.dials = []string{""}
	if res := runStage(t, f.stage(g, &boots, &stops)); res.ToolsDial != macvm.ToolsDialPending {
		t.Fatalf("an unclassified dial reads %q", res.ToolsDial)
	}
}
