// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"html"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"

	runnerunits "github.com/cjohnstoniv/wardyn/deploy/runner"
	"github.com/cjohnstoniv/wardyn/internal/doctor"
)

// defaultDockerSocket is where the Docker SDK connects when DOCKER_HOST is unset. Setup writes the engine it
// checked into the service every time, this included, so the service never has to look at the person's docker
// CLI context: a later `docker context use` cannot move it to another engine or stop it starting.
const defaultDockerSocket = "unix:///var/run/docker.sock"

const (
	serviceLabel = "com.wardyn.runnerd"
	// managedServiceLabel is the agent the macOS package installs; it must not run beside the setup agent.
	managedServiceLabel = serviceLabel + ".managed"
	serviceUnit         = "wardyn-runnerd.service"
)

// setupHost is everything setup reads from or does to the computer it runs on, so a test runs it in a
// temporary home with a recording command runner and a fake Docker.
type setupHost struct {
	goos, home string
	// xdgConfig and xdgData are the login shell's XDG_CONFIG_HOME and XDG_DATA_HOME, "" when unset.
	xdgConfig, xdgData string
	dockerHost         string
	uid                int
	exe                string
	run                func(ctx context.Context, name string, args ...string) ([]byte, error)
	// engine checks that the engine answers as this user and the proxy bridge exists (creating it when
	// missing); relay then checks that a probe container reaches the relay pair serve will use
	// (findRelay), narrowed by want, with the proxy image serve will run.
	engine func(ctx context.Context, network string, want relayPair) (dockerEngine, error)
	// inspect is engine's read-only half, for doctor: it never creates the network. image says where the
	// proxy image resolves from, "local" or "registry", without pulling it.
	inspect func(ctx context.Context, want relayPair) (dockerEngine, error)
	image   func(ctx context.Context, ref string) (string, error)
	// hasNetwork says whether the named Docker network exists, read-only, for doctor.
	hasNetwork func(ctx context.Context, name string) (bool, error)
	relay      func(ctx context.Context, image, network string, eng dockerEngine, want relayPair) (relayPair, error)
	// network is what a test replaces in the connection stages: the resolver, the proxy function, the trust store.
	network doctor.Network
}

func osSetupHost() (setupHost, error) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		return setupHost{}, fmt.Errorf("unsupported OS: %s (on Windows, run setup inside WSL2)", runtime.GOOS)
	}
	if err := checkUntransportedDockerEnv(os.Getenv); err != nil {
		return setupHost{}, err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return setupHost{}, err
	}
	exe, err := os.Executable()
	if err != nil {
		return setupHost{}, err
	}
	if exe, err = filepath.EvalSymlinks(exe); err != nil {
		return setupHost{}, err
	}
	return setupHost{goos: runtime.GOOS, home: home, xdgConfig: os.Getenv("XDG_CONFIG_HOME"), xdgData: os.Getenv("XDG_DATA_HOME"),
		dockerHost: cmp.Or(os.Getenv("DOCKER_HOST"), defaultDockerSocket), uid: os.Geteuid(), exe: exe, run: runCommand, engine: readySetupEngine, inspect: inspectSetupEngine, image: resolveProxyImage, hasNetwork: inspectSetupNetwork, relay: probeSetupRelay}, nil
}

func runCommand(ctx context.Context, name string, args ...string) ([]byte, error) {
	return exec.CommandContext(ctx, name, args...).CombinedOutput()
}

// setupPaths are where setup puts things.
type setupPaths struct {
	installed, stateDir, envFile, unitFile, plistFile, logFile string
	// cliProfile is the directory of the CLI profile the wardyn command reads: wherever os.UserConfigDir puts it
	// for this person.
	cliProfile string
}

func (p setupPaths) identity() string { return filepath.Join(p.stateDir, "runner.json") }

// crashLogFile is beside the log: the LaunchAgent's stdout and stderr, which take only what serve prints
// outside its own rotated log (a panic, or a failure before it opens the log).
func (p setupPaths) crashLogFile() string {
	return crashLogPath(p.logFile)
}

// configFile is runnerd.json, where every setting the service runs with lives; the service definition
// names only this path and the binary.
func (p setupPaths) configFile() string { return filepath.Join(p.cliProfile, runnerConfigName) }

// keptStateDir is the identity directory the service's own record names: runnerd.json, else the
// environment file or LaunchAgent a setup before it wrote.
func (p setupPaths) keptStateDir() string {
	f, _ := loadRunnerFile(p.configFile(), false)
	return cmp.Or(f.StateDir, p.setting("WARDYN_RUNNER_STATE_DIR"))
}

// paths: the binary under the data directory; on Linux the env file under $HOME/.config, where the unit's
// EnvironmentFile looks, and the unit where checkServiceManager finds the user manager looks. The identity
// is the one the service's own record (the env file an earlier setup wrote) names; without one, the one of
// $HOME/.config/wardyn/runner and $XDG_CONFIG_HOME/wardyn/runner that holds an identity ($HOME when
// neither does). Both holding one with no record is refused before anything is stopped or written: setup
// never guesses which identity the service runs.
func (h setupHost) paths() (setupPaths, error) {
	switch h.goos {
	case "linux":
		cfg := filepath.Join(h.home, ".config")
		p := setupPaths{installed: doctor.RunnerdPath(h.goos, h.home, h.xdgData), stateDir: filepath.Join(cfg, "wardyn", "runner"),
			envFile: filepath.Join(cfg, "wardyn", "runnerd.env"), unitFile: filepath.Join(cfg, "systemd", "user", serviceUnit),
			cliProfile: filepath.Join(cmp.Or(h.xdgConfig, cfg), "wardyn")}
		holds := func(dir string) bool { _, err := os.Stat(filepath.Join(dir, "runner.json")); return err == nil }
		if dir := p.keptStateDir(); filepath.IsAbs(dir) && holds(dir) {
			p.stateDir = dir
			return p, nil
		}
		if h.xdgConfig == "" {
			return p, nil
		}
		switch xdg := filepath.Join(h.xdgConfig, "wardyn", "runner"); {
		case holds(xdg) && holds(p.stateDir) && xdg != p.stateDir:
			return setupPaths{}, fmt.Errorf("two runner identities are on this computer, in %s and in %s, and no earlier setup recorded "+
				"which one the service runs: move the one this computer should not use out of the way and run setup again "+
				"(nothing was changed and no token was spent)", p.stateDir, xdg)
		case holds(xdg):
			p.stateDir = xdg
		}
		return p, nil
	case "darwin":
		data := filepath.Join(h.home, "Library", "Application Support", "wardyn")
		return setupPaths{installed: doctor.RunnerdPath(h.goos, h.home, h.xdgData), stateDir: filepath.Join(data, "runner"),
			plistFile: filepath.Join(h.home, "Library", "LaunchAgents", serviceLabel+".plist"), logFile: filepath.Join(h.home, "Library", "Logs", "wardyn", "runnerd.log"),
			cliProfile: data}, nil
	}
	return setupPaths{}, fmt.Errorf("unsupported OS: %s", h.goos)
}

// checkServiceManager sets the unit's place on Linux from the user manager's own search path, never from
// the shell's environment, which the manager need not share: of the user configuration directories
// $XDG_CONFIG_HOME/systemd/user and $HOME/.config/systemd/user, the first in UnitPath that already holds
// the unit (the one the manager loads, rewritten in place), else the first in UnitPath. A manager that
// searches neither is refused before the token is spent.
func (h setupHost) checkServiceManager(ctx context.Context, p *setupPaths) error {
	if h.goos != "linux" {
		return nil
	}
	out, err := h.run(ctx, "systemctl", "--user", "show", "-p", "UnitPath", "--value")
	if err != nil {
		if detail := strings.TrimSpace(string(out)); detail != "" {
			err = fmt.Errorf("%w: %s", err, detail)
		}
		return fmt.Errorf("the systemd user manager did not answer (%w), so setup cannot start the service: no token was spent", err)
	}
	candidates := []string{filepath.Join(h.home, ".config", "systemd", "user")}
	if xdg := filepath.Join(h.xdgConfig, "systemd", "user"); h.xdgConfig != "" && xdg != candidates[0] {
		candidates = append([]string{xdg}, candidates...)
	}
	dir := ""
	for _, d := range strings.Fields(string(out)) {
		if !slices.Contains(candidates, d) {
			continue
		}
		if _, err := os.Stat(filepath.Join(d, serviceUnit)); err == nil {
			dir = d
			break
		}
		dir = cmp.Or(dir, d)
	}
	if dir == "" {
		return fmt.Errorf("the systemd user manager does not search %s for units, so it could not find the service: run setup with "+
			"XDG_CONFIG_HOME set as the user manager has it (systemctl --user show-environment): no token was spent", strings.Join(candidates, " or "))
	}
	p.unitFile = filepath.Join(dir, serviceUnit)
	return nil
}

// installBinary replaces the installed binary with this one, atomically. It leaves a binary that is already
// the installed one alone, so setup also works run from there. A running service keeps the old file until
// startService restarts it, so a copy that fails (a full disk) leaves it running.
func (h setupHost) installBinary(dst string) error {
	if a, aerr := os.Stat(h.exe); aerr == nil {
		if b, berr := os.Stat(dst); berr == nil && os.SameFile(a, b) {
			return nil
		}
	}
	src, err := os.Open(h.exe)
	if err != nil {
		return err
	}
	defer src.Close()
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	// A rollback installs from the .previous it restores: keeping the binary it replaces would overwrite that
	// file with the failed one, and a write that then failed would leave no copy of the old runner.
	if !isSameFile(h.exe, dst+".previous") {
		if err := keepPrevious(dst, h.exe); err != nil {
			return fmt.Errorf("keep the previous %s: %w", dst, err)
		}
	}
	if err := writeAtomic(dst, 0o755, func(w io.Writer) error { _, err := io.Copy(w, src); return err }); err != nil {
		return fmt.Errorf("install %s: %w", dst, err)
	}
	return nil
}

// macVMHelpers are the macOS VM files the package installs beside wardyn-runnerd: serve runs the helper from
// beside its own binary (macVMHelperPath), and the helper runs the guest agent from beside itself.
var macVMHelpers = []string{"wardyn-macvm", "wardyn-guest-agent"}

// installHelpers puts each of macVMHelpers that is beside this binary (the package's directory) beside the
// installed one at dst too, atomically, so the runner setup installs runs with its helper; on a Mac only. One
// that is not beside this binary (a runner downloaded alone, which then offers no macOS VM: no_helper) is
// skipped, and one that already is the installed file (setup run from the install directory, or a rollback's
// copy there) is left alone. No .previous is kept: a rollback runs setup from that directory, which leaves
// these files as they are.
func (h setupHost) installHelpers(dst string) error {
	if h.goos != "darwin" {
		return nil
	}
	for _, name := range macVMHelpers {
		src, to := filepath.Join(filepath.Dir(h.exe), name), filepath.Join(filepath.Dir(dst), name)
		if isSameFile(src, to) {
			continue
		}
		f, err := os.Open(src)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		err = writeAtomic(to, 0o755, func(w io.Writer) error { _, err := io.Copy(w, f); return err })
		_ = f.Close()
		if err != nil {
			return fmt.Errorf("install %s: %w", to, err)
		}
	}
	return nil
}

// isSameFile reports whether a and b are both there and are one file.
func isSameFile(a, b string) bool {
	sa, errA := os.Stat(a)
	sb, errB := os.Stat(b)
	return errA == nil && errB == nil && os.SameFile(sa, sb)
}

// keepPrevious keeps the binary an upgrade is about to replace as dst+".previous", a hard link taken
// before the rename (else a copy), so a refused start has a way back. One copy is kept: a second upgrade
// replaces it, and a first install, or a binary identical to the installed one, leaves it alone.
func keepPrevious(dst, newExe string) error {
	old, err := os.ReadFile(dst)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if cur, err := os.ReadFile(newExe); err == nil && bytes.Equal(cur, old) {
		return nil
	}
	prev := dst + ".previous"
	tmp := prev + ".tmp"
	_ = os.Remove(tmp)
	if err := os.Link(dst, tmp); err != nil {
		return writeAtomic(prev, 0o755, func(w io.Writer) error { _, err := w.Write(old); return err })
	}
	return os.Rename(tmp, prev)
}

// writeAtomic writes a sibling temporary file, syncs it and renames it over path, so a reader never sees half
// of it, and a power loss after the rename does not leave an installed binary or unit truncated.
func writeAtomic(path string, mode os.FileMode, write func(io.Writer) error) (err error) {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = os.Remove(f.Name())
		}
	}()
	if err = errors.Join(write(f), f.Chmod(mode), f.Sync()); err != nil {
		return errors.Join(err, f.Close())
	}
	if err = f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

// plainShellWord is what needs no quoting in a shell or in systemd's EnvironmentFile; every setting a Linux
// unit carries passed safeSetting, which is a subset.
var plainShellWord = regexp.MustCompile(`^[A-Za-z0-9._:/@%+=,-]+$`)

// shellQuote is s as one shell word: unchanged when plain, else in single quotes. A macOS path holds a space
// ("Application Support"), which a bare KEY=value line or command argument would split.
func shellQuote(s string) string {
	if plainShellWord.MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// shellUnquote undoes shellQuote for a value read back from an environment file.
func shellUnquote(s string) string {
	if len(s) >= 2 && s[0] == '\'' && s[len(s)-1] == '\'' {
		return strings.ReplaceAll(s[1:len(s)-1], `'\''`, "'")
	}
	return s
}

// runnerFile is runnerd.json as setup settled it: what setup owns, over what the file already held (the
// mirror, the proxies and the recording store are edited by hand and kept; so are the drive roots a setup
// without --drive-root leaves). The image is written only when
// someone named it: an image that follows the organisation or this release is derived again at every start,
// so replacing the binary alone moves the proxy with it.
func (p setupPlan) runnerFile() runnerFile {
	f := p.existing
	f.OrgURL, f.StateDir, f.InternalNetwork, f.DockerHost = p.org, p.paths.stateDir, p.network, p.dockerHost
	f.ProxyImage = ""
	if p.flagged {
		f.ProxyImage = p.proxyImage
	}
	f.RelayListen, f.RelayHostTarget, f.TrustedCAFile, f.OrgCAFile = p.relayListen, p.relayHostTarget, p.trustedCAFile, p.orgCAFile
	f.RunnerProxy, f.RunnerNoProxy = carriedValue(p.proxy, "HTTPS_PROXY", "https_proxy"), carriedValue(p.proxy, "NO_PROXY", "no_proxy")
	if len(p.driveRoots) > 0 {
		f.DriveRoot = p.driveRoots
	}
	switch p.macOSVM {
	case "on":
		f.MacOSVM = "1"
	case "off":
		f.MacOSVM = ""
	}
	return f
}

// carriedValue is the value of the first of names the shell's proxy variables carried, "" when none.
func carriedValue(carried []carriedProxy, names ...string) string {
	for _, name := range names {
		for _, c := range carried {
			if c.name == name {
				return c.value
			}
		}
	}
	return ""
}

// dropLegacyEnv removes the environment file an earlier setup wrote for the service, or --no-service wrote:
// its settings are in runnerd.json now, and a stale copy would bring an old pin back at the next rerun.
func (p setupPaths) dropLegacyEnv() error {
	if err := os.Remove(p.noServiceEnvFile()); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// renderSystemdUnit fills the embedded unit: the binary and the config path, and nothing else.
func renderSystemdUnit(p setupPaths) string {
	return strings.NewReplacer("__WARDYN_RUNNERD__", systemdQuote(p.installed), "__WARDYN_CONFIG__", systemdQuote(p.configFile())).Replace(runnerunits.SystemdUnit)
}

// startService writes the service definition and (re)starts it. A running service is stopped only once
// everything it needs is in place.
func (h setupHost) startService(ctx context.Context, plan setupPlan, out io.Writer) error {
	if h.goos == "darwin" {
		return h.startLaunchAgent(ctx, plan, out)
	}
	p := plan.paths
	if err := writeRunnerFile(p.configFile(), plan.runnerFile()); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p.unitFile), 0o755); err != nil {
		return err
	}
	if err := writeAtomic(p.unitFile, 0o644, func(w io.Writer) error { _, err := io.WriteString(w, renderSystemdUnit(p)); return err }); err != nil {
		return err
	}
	if err := p.dropLegacyEnv(); err != nil {
		return err
	}
	for _, args := range [][]string{{"daemon-reload"}, {"stop", serviceUnit}, {"enable", "--now", serviceUnit}} {
		// A first install has nothing to stop, so only the other two must work.
		if b, err := h.run(ctx, "systemctl", append([]string{"--user"}, args...)...); err != nil && args[0] != "stop" {
			return fmt.Errorf("systemctl --user %s: %w: %s", args[0], err, strings.TrimSpace(string(b)))
		}
	}
	fmt.Fprintln(out, "Started the wardyn-runnerd user service. Logs: journalctl --user -u wardyn-runnerd")
	fmt.Fprintln(out, "To keep it running when you are logged out: loginctl enable-linger $USER")
	if h.xdgConfig != "" {
		fmt.Fprintf(out, "XDG_CONFIG_HOME is set here, so pass --state-dir %s to wardyn runner claim.\n", p.stateDir)
	}
	return nil
}

// installedService is the unit or LaunchAgent file already installed, or "".
func (p setupPaths) installedService() string {
	for _, f := range []string{p.unitFile, p.plistFile} {
		if f == "" {
			continue
		}
		if _, err := os.Stat(f); err == nil {
			return f
		}
	}
	return ""
}

// serviceOrgArg is the organisation the installed service definition really passes serve as --org, "" when
// it passes none, and how to name where it came from: an earlier install's LaunchAgent names it in
// ProgramArguments, an earlier Linux unit passes ${WARDYN_RUNNER_ORG_URL} from its environment file. A
// definition that passes only --config consumes neither, so a stale environment file beside it names nothing.
func (p setupPaths) serviceOrgArg() (org, source string) {
	if p.plistFile != "" {
		if plist, err := os.ReadFile(p.plistFile); err == nil {
			if m := plistOrgArg.FindSubmatch(plist); m != nil {
				return html.UnescapeString(strings.TrimSpace(string(m[1]))), "the LaunchAgent's --org argument"
			}
			return "", ""
		}
	}
	unit, err := os.ReadFile(p.unitFile)
	if err != nil {
		return "", ""
	}
	for _, line := range strings.Split(string(unit), "\n") {
		if strings.HasPrefix(line, "ExecStart=") && strings.Contains(line, "--org ${WARDYN_RUNNER_ORG_URL}") {
			return p.setting("WARDYN_RUNNER_ORG_URL"), "WARDYN_RUNNER_ORG_URL in the service's settings"
		}
	}
	return "", ""
}

var plistOrgArg = regexp.MustCompile(`<string>--org</string>\s*<string>([^<]*)</string>`)

// serviceProgram is the binary the installed LaunchAgent runs, the first of its ProgramArguments, as written
// there; "" when none is installed (Linux, --no-service, or the package's managed agent alone).
func (p setupPaths) serviceProgram() string {
	if p.plistFile == "" {
		return ""
	}
	plist, err := os.ReadFile(p.plistFile)
	if err != nil {
		return ""
	}
	if m := plistProgram.FindSubmatch(plist); m != nil {
		return html.UnescapeString(strings.TrimSpace(string(m[1])))
	}
	return ""
}

var plistProgram = regexp.MustCompile(`<key>ProgramArguments</key>\s*<array>\s*<string>([^<]*)</string>`)

// noServiceEnvFile is the environment file a Linux service read before runnerd.json, and on macOS, which
// had no such file, the one --no-service wrote beside the identity's directory.
func (p setupPaths) noServiceEnvFile() string {
	return cmp.Or(p.envFile, filepath.Join(filepath.Dir(p.stateDir), "runnerd.env"))
}

// writeRunConfig is --no-service: it writes runnerd.json and prints the command that runs the runner in
// the foreground, and installs no unit, plist or login item.
func (h setupHost) writeRunConfig(plan setupPlan, out io.Writer) error {
	path := plan.paths.configFile()
	if err := writeRunnerFile(path, plan.runnerFile()); err != nil {
		return err
	}
	if err := plan.paths.dropLegacyEnv(); err != nil {
		return err
	}
	fmt.Fprintf(out, "Wrote %s. No service was installed. Run the runner yourself, from a shell that keeps it running:\n  %s serve --config %s\n",
		path, shellQuote(plan.paths.installed), shellQuote(path))
	return nil
}

// systemdQuote renders s as one double-quoted systemd command-line word: a backslash or quote is
// escaped, and % (specifier) and $ (variable) are doubled, so a path with a space or % stays one argument.
func systemdQuote(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`, "%", "%%", "$", "$$").Replace(s) + `"`
}

// keptPins reads the proxy image and the CA files an earlier setup wrote, so setup run again without
// --proxy-image, --trusted-ca-file or --org-ca-file keeps them: from runnerd.json, else from the service
// definition a setup before it wrote. An unmarked release image of this project in that definition is what a
// setup before 0.9.3 derived, not a pin, and is dropped.
func (p setupPaths) keptPins(file runnerFile) (image, caFile, orgCAFile string) {
	if image = file.ProxyImage; image == "" {
		image = p.setting("WARDYN_PROXY_IMAGE")
		if tag, ok := strings.CutPrefix(image, releaseProxyRepo+":"); ok && releaseVersion.MatchString(tag) && p.setting("WARDYN_PROXY_IMAGE_PINNED") != "1" {
			image = ""
		}
	}
	return image, cmp.Or(file.TrustedCAFile, p.setting("WARDYN_TRUSTED_CA_FILE")), cmp.Or(file.OrgCAFile, p.setting("WARDYN_ORG_CA_FILE"))
}

// keptFrom names where a kept value came from, for a refusal: runnerd.json when it held the value, else the
// service definition a setup before it wrote.
func (p setupPaths) keptFrom(inFile string) string {
	if inFile != "" {
		return p.configFile()
	}
	return cmp.Or(p.envFile, p.plistFile)
}

// setting is the value a setup before runnerd.json wrote for key into the service definition, "" when there
// is none. The source is the one the service actually used: a Linux unit's environment file, or on macOS the
// LaunchAgent once one is installed. The environment file --no-service wrote there is read only while no
// LaunchAgent exists, so an older one never outranks a newer plist (or mixes with it).
func (p setupPaths) setting(key string) string {
	if p.plistFile != "" {
		if plist, err := os.ReadFile(p.plistFile); err == nil {
			if m := regexp.MustCompile(`<key>` + key + `</key>\s*<string>([^<]*)</string>`).FindSubmatch(plist); m != nil {
				return html.UnescapeString(strings.TrimSpace(string(m[1])))
			}
			return ""
		}
	}
	b, _ := os.ReadFile(p.noServiceEnvFile())
	for _, line := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(line, key+"="); ok {
			return shellUnquote(strings.TrimSpace(v))
		}
	}
	return ""
}

// plistComment is the template's documentation, which is not written into the user's LaunchAgents.
var plistComment = regexp.MustCompile(`(?s)<!--.*?-->\n`)

// renderLaunchAgent fills the embedded plist. It carries the binary, the config path and the log path;
// every setting is in runnerd.json, which only its owner can read, not in a plist every local account can.
func renderLaunchAgent(plan setupPlan) string {
	tpl := plistComment.ReplaceAllString(runnerunits.LaunchAgent, "")
	return strings.NewReplacer(
		"__WARDYN_RUNNERD__", html.EscapeString(plan.paths.installed),
		"__WARDYN_CONFIG__", html.EscapeString(plan.paths.configFile()),
		"__WARDYN_LOG__", html.EscapeString(plan.paths.logFile),
		"__WARDYN_CRASH_LOG__", html.EscapeString(plan.paths.crashLogFile()),
	).Replace(tpl)
}

// launchAgentUnloadWait and launchAgentUnloadPoll bound and pace the wait for launchd to finish unloading a
// booted-out agent. They are variables so a test can shrink them.
var (
	launchAgentUnloadWait = 10 * time.Second
	launchAgentUnloadPoll = 200 * time.Millisecond
)

// waitLaunchAgentsGone polls launchctl print until each label is gone. Any error from print counts as gone
// (launchd answers 113 for an unknown label), so a surprise never waits longer than it would have. After
// launchAgentUnloadWait in total it stops waiting and lets the bootstrap report.
func (h setupHost) waitLaunchAgentsGone(ctx context.Context, domain string, labels ...string) error {
	deadline := time.Now().Add(launchAgentUnloadWait)
	for _, label := range labels {
		for {
			if _, err := h.run(ctx, "launchctl", "print", domain+"/"+label); err != nil || !time.Now().Before(deadline) {
				break
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(launchAgentUnloadPoll):
			}
		}
	}
	return ctx.Err()
}

func (h setupHost) startLaunchAgent(ctx context.Context, plan setupPlan, out io.Writer) error {
	p := plan.paths
	for _, dir := range []string{filepath.Dir(p.plistFile), filepath.Dir(p.logFile)} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	if err := writeRunnerFile(p.configFile(), plan.runnerFile()); err != nil {
		return err
	}
	if err := writeAtomic(p.plistFile, 0o644, func(w io.Writer) error { _, err := io.WriteString(w, renderLaunchAgent(plan)); return err }); err != nil {
		return err
	}
	// An environment file an earlier --no-service wrote is stale once a LaunchAgent exists: delete the
	// plist later and a --no-service rerun would read its old pins back.
	if err := p.dropLegacyEnv(); err != nil {
		return err
	}
	domain := fmt.Sprintf("gui/%d", h.uid)
	_, _ = h.run(ctx, "launchctl", "bootout", domain+"/"+managedServiceLabel)
	_, _ = h.run(ctx, "launchctl", "bootout", domain+"/"+serviceLabel)
	// bootout returns before launchd has finished unloading the job, and a bootstrap of a label that is
	// still unloading fails with 5.
	if err := h.waitLaunchAgentsGone(ctx, domain, managedServiceLabel, serviceLabel); err != nil {
		return err
	}
	if b, err := h.run(ctx, "launchctl", "bootstrap", domain, p.plistFile); err != nil {
		return fmt.Errorf("launchctl bootstrap: %w: %s; the runner is not running: start it with launchctl bootstrap %s %s", err, strings.TrimSpace(string(b)), domain, p.plistFile)
	}
	fmt.Fprintf(out, "Started the wardyn-runnerd LaunchAgent. Log: %s\n", p.logFile)
	return nil
}
