// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/cjohnstoniv/wardyn/internal/setup"
)

// `setup wall`/`setup vault` declared no Args validator, so cobra
// defaulted to ArbitraryArgs — a stray positional (a typo'd flag value that
// missed its `--`, e.g. `setup wall -y run`) was silently accepted and
// ignored rather than refused, the same stray-positional shape the grouping commands
// already hold (commands.go's subcommandGroup) but leaf commands need their
// own Args, not subcommandGroup (which also disables Runnable).
func TestSetupTierCmd_DeclaresNoArgs(t *testing.T) {
	noArgsPtr := reflect.ValueOf(cobra.NoArgs).Pointer()
	for _, use := range []string{"wall", "vault"} {
		c := setupTierCmd(use)
		if c.Args == nil || reflect.ValueOf(c.Args).Pointer() != noArgsPtr {
			t.Errorf("setup %s has no cobra.NoArgs — a stray positional is silently ignored instead of refused", use)
		}
	}
}

func TestParseOSFamily(t *testing.T) {
	cases := []struct{ id, idLike, want string }{
		{"ubuntu", "debian", "debian"},
		{"debian", "", "debian"},
		{"fedora", "", "fedora"},
		{"rocky", "rhel centos fedora", "fedora"},
		{"arch", "", "arch"},
		{"opensuse-leap", "suse opensuse", "suse"},
		{"alpine", "", "other"},
		{"", "", "other"},
	}
	for _, c := range cases {
		if got := parseOSFamily(c.id, c.idLike); got != c.want {
			t.Errorf("parseOSFamily(%q,%q)=%q want %q", c.id, c.idLike, got, c.want)
		}
	}
}

func TestRestartDocker(t *testing.T) {
	if s := restartDocker(dockerEnv{initSys: "systemd"}); !strings.Contains(s, "systemctl") {
		t.Errorf("systemd restart = %q", s)
	}
	if s := restartDocker(dockerEnv{initSys: "openrc"}); !strings.Contains(s, "rc-service") {
		t.Errorf("openrc restart = %q", s)
	}
	if s := restartDocker(dockerEnv{initSys: "sysv"}); !strings.Contains(s, "service docker restart") {
		t.Errorf("sysv restart = %q", s)
	}
}

// linuxNative is a fully-detected native rootful Linux host.
func linuxNative() dockerEnv {
	return dockerEnv{goos: "linux", hasDocker: true, infoOK: true, osType: "linux", initSys: "systemd", family: "debian"}
}

// TestSetupCmd_BareInvocationPrintsHelpNotStartsDaemon documents why
// fix removed `wardyn setup` from dialHint's recovery text: the bare command is
// a subcommand group with no RunE, so it exits 0 having started nothing — never
// a working "start wardynd" recovery step.
func TestSetupCmd_BareInvocationPrintsHelpNotStartsDaemon(t *testing.T) {
	if err := execCmd(t, "setup"); err != nil {
		t.Fatalf("bare `wardyn setup` returned an error: %v", err)
	}
}

func TestPlanWall(t *testing.T) {
	cases := []struct {
		name       string
		env        dockerEnv
		wantAction action
		wantIn     string // substring expected somewhere in title+why+script
	}{
		{"debian-systemd-auto", linuxNative(), actAuto, "apt"},
		{"fedora-print", func() dockerEnv { e := linuxNative(); e.family = "fedora"; return e }(), actPrint, "storage.googleapis.com"},
		{"arch-print", func() dockerEnv { e := linuxNative(); e.family = "arch"; return e }(), actPrint, "runsc install"},
		{"non-systemd-print", func() dockerEnv { e := linuxNative(); e.family = "other"; e.initSys = "openrc"; return e }(), actPrint, "runsc"},
		{"docker-desktop", func() dockerEnv { e := linuxNative(); e.desktop = true; return e }(), actUnsupported, "native Docker"},
		{"docker-desktop-wsl", func() dockerEnv { e := linuxNative(); e.desktop = true; e.wsl = true; return e }(), actUnsupported, "WSL2"},
		{"rootless", func() dockerEnv { e := linuxNative(); e.rootless = true; return e }(), actUnsupported, "rootless"},
		{"windows-containers", func() dockerEnv { e := linuxNative(); e.osType = "windows"; return e }(), actUnsupported, "Windows containers"},
		{"no-docker", dockerEnv{goos: "linux"}, actUnsupported, "Docker isn't installed"},
		// `docker info` failing (permission/daemon) must
		// refuse to guess, not silently fall through to the native-install plan
		// (family/initSys zero-valued here would otherwise reach planWallNativeLinux's
		// actPrint branch — offering a gVisor install on a host that, for all we
		// know, is actually Docker Desktop).
		{"docker-info-failed", dockerEnv{goos: "linux", hasDocker: true}, actUnsupported, "docker info"},
		{"windows-host", dockerEnv{goos: "windows"}, actUnsupported, "WSL2"},
		{"macos", dockerEnv{goos: "darwin"}, actPrint, "Colima"},
		{"macos-rancher", dockerEnv{goos: "darwin", rancherDsk: true}, actPrint, "Rancher"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := planWall(c.env)
			if p.action != c.wantAction {
				t.Fatalf("action=%d want %d (%+v)", p.action, c.wantAction, p)
			}
			hay := p.title + " " + p.why + " " + p.script
			if !strings.Contains(hay, c.wantIn) {
				t.Errorf("expected %q in plan, got title=%q why=%q", c.wantIn, p.title, p.why)
			}
		})
	}
}

func TestPlanVault(t *testing.T) {
	kvm := func() dockerEnv { e := linuxNative(); e.kvm = true; return e }
	cases := []struct {
		name       string
		env        dockerEnv
		wantAction action
	}{
		{"kvm-native-print", kvm(), actPrint},
		{"no-kvm-unsupported", linuxNative(), actUnsupported},
		// Vault side: the same info-failed guard ahead of the
		// desktop/rootless/kvm checks below it.
		{"docker-info-failed", dockerEnv{goos: "linux", hasDocker: true, kvm: true}, actUnsupported},
		{"desktop-unsupported", func() dockerEnv { e := kvm(); e.desktop = true; return e }(), actUnsupported},
		{"rootless-unsupported", func() dockerEnv { e := kvm(); e.rootless = true; return e }(), actUnsupported},
		{"macos-unsupported", dockerEnv{goos: "darwin"}, actUnsupported},
		{"windows-unsupported", dockerEnv{goos: "windows"}, actUnsupported},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if p := planVault(c.env); p.action != c.wantAction {
				t.Fatalf("action=%d want %d (%+v)", p.action, c.wantAction, p)
			}
		})
	}
}

// gVisor's release bucket is keyed by `uname -m` (x86_64/aarch64), not
// amd64/arm64. Remapping uname -m to amd64/arm64 404s on both Intel and
// Apple-Silicon Colima VMs and silently leaves the host without Wall, so
// assert that gvisorBinaryScript and colimaWallScript use the identical
// arch expression and that no remap is present.
func TestColimaWallScript_MatchesGvisorBinaryArchToken(t *testing.T) {
	colima := colimaWallScript()
	binary := gvisorBinaryScript(dockerEnv{})
	if strings.Contains(colima, "arm64") || strings.Contains(colima, "amd64") {
		t.Errorf("colimaWallScript must not remap uname -m to amd64/arm64 (gVisor's bucket uses x86_64/aarch64): %s", colima)
	}
	if !strings.Contains(colima, "A=$(uname -m)") {
		t.Errorf("colimaWallScript must use uname -m directly, like gvisorBinaryScript: %s", colima)
	}
	if !strings.Contains(binary, `ARCH="$(uname -m)"`) {
		t.Fatalf("sibling gvisorBinaryScript's arch expression changed — update this test to match: %s", binary)
	}
	// The Rancher Desktop variant pulls from the same gVisor bucket and must use
	// the same uname -m token (not the amd64/arm64 remap that 404s).
	rancher := rancherWallScript()
	if strings.Contains(rancher, "arm64") || strings.Contains(rancher, "amd64") {
		t.Errorf("rancherWallScript must not remap uname -m to amd64/arm64: %s", rancher)
	}
	if !strings.Contains(rancher, "A=$(uname -m)") {
		t.Errorf("rancherWallScript must use uname -m directly: %s", rancher)
	}
	if !strings.Contains(rancher, "rdctl shell") {
		t.Errorf("rancherWallScript must install via rdctl shell (Rancher VM), got: %s", rancher)
	}
}

// The macOS Wall scripts check runsc and its shim against the published sha512
// before moving them into /usr/local/bin, like gvisorBinaryScript, never
// download straight to the final path, and remove their download directory on
// exit, whether they finished or stopped early.
func TestMacWallScripts_VerifyBeforeInstall(t *testing.T) {
	for name, script := range map[string]string{"colima": colimaWallScript(), "rancher": rancherWallScript()} {
		check := strings.Index(script, "sha512sum -c runsc.sha512 containerd-shim-runsc-v1.sha512")
		move := strings.Index(script, "mv runsc containerd-shim-runsc-v1 /usr/local/bin")
		if check < 0 || move < check || strings.Contains(script, "wget -qO /usr/local/bin") {
			t.Errorf("%s: runsc is not checked against its sha512 before it is installed: %s", name, script)
		}
		if !strings.Contains(script, `T=$(mktemp -d); trap "rm -rf \"$T\"" EXIT; cd "$T"`) {
			t.Errorf("%s: the download directory is not removed when the script exits: %s", name, script)
		}
	}
}

// The Vault plan says how the Kata archive is checked, and when it is not.
func TestPlanVault_SaysHowTheArchiveIsChecked(t *testing.T) {
	e := linuxNative()
	e.kvm = true
	for _, want := range []string{"pinned sha256", "WARDYN_KATA_SHA256", "not checked against a digest"} {
		if p := planVault(e); !strings.Contains(p.why, want) {
			t.Errorf("the Vault plan does not say %q: %s", want, p.why)
		}
	}
}

// kataScript's download step, run with stand-ins for curl, sudo, zstd and uname: an archive that does not match the
// pinned or the given digest is never unpacked, one that matches is, and one with no known digest is unpacked after
// a note.
func TestKataScript_ChecksTheArchiveBeforeUnpacking(t *testing.T) {
	if _, err := exec.LookPath("sha256sum"); err != nil {
		t.Skip("sha256sum not on PATH")
	}
	_, step, ok := strings.Cut(kataScript(linuxNative()), "# Kata's release assets")
	step, _, ok2 := strings.Cut(step, `echo "-> checking host virtualization"`)
	if !ok || !ok2 {
		t.Fatal("could not extract the download step from kataScript")
	}
	const archive = "archive"
	sum := fmt.Sprintf("%x", sha256.Sum256([]byte(archive)))
	for _, tc := range []struct {
		name, ver, machine, sha string
		unpacked, note          bool
	}{
		{"pinned amd64, other content", kataVersion, "x86_64", "", false, false},
		{"pinned arm64, other content", kataVersion, "aarch64", "", false, false},
		{"another version, no digest", "4.4.0", "x86_64", "", true, true},
		{"another architecture, no digest", kataVersion, "s390x", "", true, true},
		{"another version, its digest", "4.4.0", "x86_64", sum, true, false},
		{"another version, a wrong digest", "4.4.0", "x86_64", strings.Repeat("0", 64), false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bin := t.TempDir()
			for name, body := range map[string]string{
				"curl": `while [ "$1" != -o ]; do shift; done; printf ` + archive + ` > "$2"`, "zstd": "exit 0",
				"uname": "echo " + tc.machine, "sudo": `echo "$*" > "` + bin + `/unpacked"`,
			} {
				if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+body+"\n"), 0o700); err != nil { //nolint:gosec // test fixture
					t.Fatal(err)
				}
			}
			cmd := exec.Command("bash", "-c", "set -euo pipefail\nVER="+tc.ver+"\n#"+step)
			cmd.Env = []string{"PATH=" + bin + ":" + os.Getenv("PATH"), "WARDYN_KATA_SHA256=" + tc.sha}
			out, err := cmd.CombinedOutput()
			_, serr := os.Stat(filepath.Join(bin, "unpacked"))
			if (serr == nil) != tc.unpacked || (err == nil) != tc.unpacked {
				t.Errorf("unpacked = %v, err = %v, want unpacked %v\n%s", serr == nil, err, tc.unpacked, out)
			}
			if got := strings.Contains(string(out), "NOTE: the Kata archive is not checked"); got != tc.note {
				t.Errorf("note = %v, want %v\n%s", got, tc.note, out)
			}
		})
	}
}

// kataScript must never blindly install "latest": the version floor
// (CVE-2026-44210/-47243) must be visible in both the plan text and the
// install script, and the plan for a genuinely installable host must offer to
// run it (actPrint, not actAuto — Kata is host-sensitive, never auto-installed).
func TestPlanVault_KataVersionFloor(t *testing.T) {
	env := func() dockerEnv { e := linuxNative(); e.kvm = true; return e }()
	p := planVault(env)
	if p.action != actPrint {
		t.Fatalf("action=%d, want actPrint", p.action)
	}
	if !strings.Contains(p.why, kataMinVersion) {
		t.Errorf("plan why-text must mention the floor %q: %q", kataMinVersion, p.why)
	}
	if !strings.Contains(p.script, kataMinVersion) {
		t.Errorf("kataScript must embed the floor %q: %s", kataMinVersion, p.script)
	}
	if !strings.Contains(p.script, "sort -V") {
		t.Errorf("kataScript must enforce the floor with a version compare, got: %s", p.script)
	}
}

// TestKataScript_ZstdBootstrapIsFamilyAware pins that kataScript's zstd
// bootstrap is not a bare apt-get line: planVault offers Kata on every
// native-Linux family, so a fedora/arch/suse operator must get an install,
// not "apt-get: command not found". Each known family gets its own package
// manager; an unknown family fails with a named message instead of guessing
// apt-get.
func TestKataScript_ZstdBootstrapIsFamilyAware(t *testing.T) {
	cases := []struct {
		family  string
		wantIn  string
		wantOut string // must NOT appear
	}{
		{"debian", "apt-get install -y zstd", "dnf"},
		{"fedora", "dnf install -y zstd", "apt-get"},
		{"arch", "pacman -Sy --noconfirm zstd", "apt-get"},
		{"suse", "zypper --non-interactive install zstd", "apt-get"},
		{"other", "no install command is known", "apt-get"},
	}
	for _, c := range cases {
		t.Run(c.family, func(t *testing.T) {
			e := linuxNative()
			e.family = c.family
			script := kataScript(e)
			if !strings.Contains(script, c.wantIn) {
				t.Errorf("family=%q: script missing %q:\n%s", c.family, c.wantIn, script)
			}
			if strings.Contains(script, c.wantOut) {
				t.Errorf("family=%q: script must not contain %q:\n%s", c.family, c.wantOut, script)
			}
		})
	}
}

// TestKataScript_FloorEnforcement extracts kataScript's version-floor snippet
// (the KATA_MIN_VERSION/ver_num compare, ahead of the network-touching
// download lines) and runs it under bash — with the candidate version supplied
// via the SAME WARDYN_KATA_VERSION env var an operator would set (no script
// text is built from test input) — for a version matrix proving the floor is
// inclusive (>=), rejects an older release, tolerates a "v"-prefixed tag, and
// accepts a newer one: the floor exists to keep out the releases
// CVE-2026-44210/-47243 affect.
func TestKataScript_FloorEnforcement(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not on PATH")
	}
	full := kataScript(linuxNative())
	snippet := strings.SplitN(full, "# Kata's release assets", 2)[0]
	if !strings.Contains(snippet, "KATA_MIN_VERSION") {
		t.Fatalf("could not extract the version-floor snippet from kataScript: %s", full)
	}

	tests := []struct {
		ver     string
		wantErr bool
	}{
		{"3.30.0", true},   // below floor: reject
		{"3.31.0", false},  // exactly the floor: accept (inclusive)
		{"v3.31.0", false}, // "v"-prefixed floor tag: accept
		{"3.31.1", false},  // above floor: accept
		{"4.0.0", false},   // above floor: accept
	}
	for _, tt := range tests {
		t.Run(tt.ver, func(t *testing.T) {
			cmd := exec.Command("bash", "-c", snippet)
			cmd.Env = append(os.Environ(), "WARDYN_KATA_VERSION="+tt.ver)
			err := cmd.Run()
			if tt.wantErr && err == nil {
				t.Errorf("version %q: want the floor check to fail (exit 1), got success", tt.ver)
			}
			if !tt.wantErr && err != nil {
				t.Errorf("version %q: want the floor check to pass, got error: %v", tt.ver, err)
			}
		})
	}
}

// runScript scrubs every WARDYN_* variable from the child, but the Kata install
// script documents WARDYN_KATA_VERSION and WARDYN_KATA_SHA256 as its overrides, so those must arrive.
func TestRunScript_PassesKataOverridesOnly(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not on PATH")
	}
	t.Setenv("WARDYN_KATA_VERSION", "3.32.1")
	t.Setenv("WARDYN_KATA_SHA256", "abc")
	t.Setenv("WARDYN_ADMIN_TOKEN", "secret")
	out := filepath.Join(t.TempDir(), "env")
	if err := runScript(`printf '%s|%s|%s' "${WARDYN_KATA_VERSION-unset}" "${WARDYN_KATA_SHA256-unset}" "${WARDYN_ADMIN_TOKEN-unset}" > ` + out); err != nil {
		t.Fatalf("runScript: %v", err)
	}
	got, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "3.32.1|abc|unset" {
		t.Errorf("child saw %q, want the Kata overrides and no other WARDYN_* variable", got)
	}
}

// The bug this whole change fixes: a Docker Desktop host must never produce a
// plan that EXECUTES a daemon restart. actUnsupported plans are never run, so
// even though their guidance text mentions systemctl (for the *native* engine),
// executePlan won't touch the Desktop daemon.
func TestDockerDesktopNeverExecutes(t *testing.T) {
	for _, e := range []dockerEnv{
		{goos: "linux", hasDocker: true, infoOK: true, osType: "linux", desktop: true, initSys: "systemd", family: "debian"},
		{goos: "linux", hasDocker: true, infoOK: true, osType: "linux", desktop: true, wsl: true, initSys: "systemd", family: "debian"},
	} {
		if p := planWall(e); p.action != actUnsupported {
			t.Errorf("docker desktop wall action=%d, must be actUnsupported so it never restarts the engine", p.action)
		}
	}
}

// pin: detectDocker must source its WSL/KVM facts from the shared
// internal/setup.DetectPlatform() leaf detector, not a private reimplementation.
// A consistency check is the honest counterfactual — if the CLI drifts back to
// its own os.Stat("/dev/kvm") / /proc/version scan, any divergence from the
// shared detector (which hardens the WSL check with a GOOS guard, etc.) fails
// here.
func TestDetectDockerUsesSharedPlatformDetector(t *testing.T) {
	e := detectDocker()
	p := setup.DetectPlatform()
	if e.wsl != p.WSL {
		t.Errorf("detectDocker().wsl=%v diverged from setup.DetectPlatform().WSL=%v — reuse the shared detector", e.wsl, p.WSL)
	}
	if e.kvm != p.KVM {
		t.Errorf("detectDocker().kvm=%v diverged from setup.DetectPlatform().KVM=%v — reuse the shared detector", e.kvm, p.KVM)
	}
}

// --------------------------------------------------------------------------
// executePlan exit-code honesty: a tier command must exit non-zero
// on every path where the tier ended up NOT enabled — unsupported host,
// plan-only (no --run), a declined/non-TTY confirm, and a script that ran
// but left the runtime unregistered — instead of the old blanket exit 0.
// --------------------------------------------------------------------------

// withFakeDocker puts a fake `docker` on PATH that ignores its args and
// prints out as `docker info --format {{json .}}` would, so dockerInfo()'s
// re-probe is deterministic without touching the real Docker daemon.
func withFakeDocker(t *testing.T, out string) {
	t.Helper()
	dir := t.TempDir()
	script := "#!/bin/sh\ncat <<'EOF'\n" + out + "\nEOF\n"
	fake := filepath.Join(dir, "docker")
	if err := os.WriteFile(fake, []byte(script), 0o755); err != nil { //nolint:gosec // test fixture, not a secret
		t.Fatalf("write fake docker: %v", err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func TestExecutePlan_UnsupportedIsNonZero(t *testing.T) {
	err := executePlan(io.Discard, "wall", plan{action: actUnsupported, title: "t", why: "w"}, false, false)
	if err == nil {
		t.Fatal("expected a non-nil error for an unsupported host")
	}
	if code := exitCodeFor(err); code != 1 {
		t.Errorf("exitCodeFor = %d, want 1", code)
	}
}

func TestExecutePlan_PlanOnlyWithoutRunIsNonZero(t *testing.T) {
	err := executePlan(io.Discard, "wall", plan{action: actPrint, title: "t", why: "w", script: "true"}, false, false)
	if err == nil {
		t.Fatal("expected a non-nil error when --run was not passed")
	}
	if code := exitCodeFor(err); code != 1 {
		t.Errorf("exitCodeFor = %d, want 1", code)
	}
}

func TestExecutePlan_DeclinedConfirmIsNonZero(t *testing.T) {
	// confirm() reads a line from os.Stdin; an empty read (EOF, as a
	// non-interactive CI stdin gives it) parses as "not yes" — exactly the
	// non-TTY case the finding names.
	origStdin := os.Stdin
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	_ = w.Close()
	os.Stdin = r
	defer func() { os.Stdin = origStdin }()

	err = executePlan(io.Discard, "wall", plan{action: actPrint, title: "t", why: "w", script: "true"}, true, false)
	if err == nil {
		t.Fatal("expected a non-nil error when the confirm prompt is declined/EOF")
	}
	if code := exitCodeFor(err); code != 1 {
		t.Errorf("exitCodeFor = %d, want 1", code)
	}
}

func TestExecutePlan_RunSucceedsButRuntimeMissingIsNonZero(t *testing.T) {
	// A fake docker whose Runtimes has neither "runsc" nor "kata" — the
	// Vault case (kataScript never edits daemon.json for the caller) as well
	// as a Wall install whose daemon reload didn't take.
	withFakeDocker(t, `{"OperatingSystem":"Ubuntu","OSType":"linux","Runtimes":{"runc":{}}}`)

	err := executePlan(io.Discard, "wall", plan{action: actPrint, title: "t", why: "w", script: "true"}, true, true)
	if err == nil {
		t.Fatal("expected a non-nil error when the runtime never shows up in `docker info`")
	}
	if code := exitCodeFor(err); code != 1 {
		t.Errorf("exitCodeFor = %d, want 1", code)
	}
}

func TestExecutePlan_RunSucceedsAndRuntimeRegisteredIsNil(t *testing.T) {
	withFakeDocker(t, `{"OperatingSystem":"Ubuntu","OSType":"linux","Runtimes":{"runc":{},"runsc":{}}}`)

	err := executePlan(io.Discard, "wall", plan{action: actPrint, title: "t", why: "w", script: "true"}, true, true)
	if err != nil {
		t.Errorf("expected nil once docker info reports the runsc runtime, got %v", err)
	}
}

func TestExecutePlan_ScriptFailureIsAnError(t *testing.T) {
	err := executePlan(io.Discard, "wall", plan{action: actPrint, title: "t", why: "w", script: "exit 7"}, true, true)
	if err == nil {
		t.Fatal("expected a non-nil error when the install script itself fails")
	}
}

func TestTierRuntimeName(t *testing.T) {
	if got := tierRuntimeName("wall"); got != "runsc" {
		t.Errorf("tierRuntimeName(wall) = %q, want runsc", got)
	}
	if got := tierRuntimeName("vault"); got != "kata" {
		t.Errorf("tierRuntimeName(vault) = %q, want kata", got)
	}
}

// TestGvisorScripts_NameWhatEachVerificationProves. The binary path
// fetches runsc AND runsc.sha512 from the same URL prefix, so `sha512sum -c`
// proves the download was not corrupted in transit — it cannot prove the bucket
// served what gVisor published, because whoever serves the binary serves the
// digest. The apt path IS authenticated: its key comes from gvisor.dev, a
// different origin from the storage.googleapis.com repo it verifies. Neither
// check is removed here; the scripts now say which one they are.
func TestGvisorScripts_NameWhatEachVerificationProves(t *testing.T) {
	e := dockerEnv{family: "debian", initSys: "systemd"}

	apt := gvisorAptScript(e)
	if !strings.Contains(apt, "https://gvisor.dev/archive.key") {
		t.Error("apt script no longer fetches the signing key from gvisor.dev — that different origin IS the authenticity")
	}
	if !strings.Contains(apt, "signed-by=") {
		t.Error("apt script no longer pins the repo to that key")
	}

	bin := gvisorBinaryScript(e)
	if !strings.Contains(bin, "sha512sum -c") {
		t.Error("binary script no longer verifies the checksum at all")
	}
	for _, want := range []string{"same origin", "apt"} {
		if !strings.Contains(bin, want) {
			t.Errorf("binary script never says %q — the sha512 is served by whoever serves the binary:\n%s", want, bin)
		}
	}
	if !strings.Contains(planWallNativeLinux(dockerEnv{hasDocker: true, family: "rhel"}).why, "same origin") {
		t.Error("the printed plan's `why` never names the ceiling of the check it advertises")
	}
}
