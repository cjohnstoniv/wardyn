// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/cliutil"
	"github.com/cjohnstoniv/wardyn/internal/setup"
	"github.com/spf13/cobra"

	sdk "github.com/cjohnstoniv/wardyn/pkg/client"
)

// setup.go turns "enable a stronger confinement tier" into the ONE right thing
// for THIS host. gVisor (Wall) and Kata (Vault) are enabled by registering a
// runtime with the Docker daemon that actually runs the agent's containers — so
// the correct action depends entirely on what kind of Docker this host has:
//
//   - native rootful dockerd  -> install runsc/kata + register + reload the daemon
//   - Docker Desktop (any OS)  -> DEAD END: the engine is in a managed VM whose
//                                 runtime list resets on restart; point wardynd
//                                 at a native dockerd instead. NEVER restart it.
//   - macOS                    -> engine is always in a VM; use Colima (a VM you
//                                 control), not Docker Desktop's.
//   - rootless dockerd         -> runsc only runs with --TESTONLY-unsafe-nonroot,
//                                 which defeats the isolation; refuse.
//   - no /dev/kvm              -> Vault (hardware-virtualized) is impossible.
//
// Kata installs are FLOORED at kataMinVersion: CVE-2026-44210/-47243 let a
// compromised Kata guest reach host-root via virtiofsd on older virtio-fs
// configs, so kataScript refuses (fail closed) to install anything below the
// floor — an operator-set WARDYN_KATA_VERSION override included.
//
// Everything runs under the OPERATOR's shell/sudo; wardynd is only ever *pointed
// at* the result via DOCKER_HOST (it builds its docker client from the standard
// docker env), so the security daemon stays unprivileged and never installs
// anything.

// kataMinVersion is the Kata Containers security floor: versions below this
// predate the virtio-fs hardening for CVE-2026-44210/-47243 (guest-root ->
// host-root via virtiofsd on a permissive virtio_fs_extra_args/kernel_params
// config). kataScript refuses to install below it — see setup.go's package doc.
const kataMinVersion = "3.31.0"

// kataVersion is the release kataScript installs by default, and kataSHA256* are the digests GitHub publishes for
// its amd64 and arm64 archives. Move all three together.
const (
	kataVersion     = "4.5.0"
	kataSHA256AMD64 = "959bbddf993cfb1d6ea2be6f1247f580d0ce6a27e6e1f63a9622b0cb751e10ad"
	kataSHA256ARM64 = "d973644884a1fcb3bcb754479695b0606c565a71ecfb1c2e8e7470b06df0528f"
)

func setupCmd(client clientFn) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "setup",
		Short: "Set up Wardyn: model access, credentials, and the stronger confinement tiers (Wall / Vault)",
		Long: "Set up Wardyn. `setup status` shows this host's readiness (the same checks the\n" +
			"Getting-started UI renders) with the exact next command beside each unmet item. The\n" +
			"tier commands (wall/vault) detect your OS and Docker setup and either install the\n" +
			"runtime or print the exact one-time command.\n\n" +
			"They run with YOUR privileges (sudo as needed) — the Wardyn daemon never installs\n" +
			"anything. After running one, re-check: wardynd re-probes `docker info` and the tier\n" +
			"flips to available.",
	}
	cmd.AddCommand(
		setupStatusCmd(client),
		setupDetectProxyCmd(),
		setupProxyRelayCmd(),
		setupTierCmd("wall"),
		setupTierCmd("vault"),
	)
	return subcommandGroup(cmd)
}

// setupCheckLite / setupStatusLite mirror the subset of GET /api/v1/setup/status
// this CLI renders. The full struct (internal/api.SetupStatus) is not exported
// through internal/types, so the SDK returns raw JSON and we decode the frozen
// snake_case wire contract (SetupCheck{id,label,status,detail,fix}) here.
type setupCheckLite struct {
	ID     string `json:"id"`
	Label  string `json:"label"`
	Status string `json:"status"`
	Detail string `json:"detail"`
	Fix    string `json:"fix"`
}
type setupStatusLite struct {
	Ready  bool             `json:"ready"`
	Tier   string           `json:"tier"`
	Checks []setupCheckLite `json:"checks"`
}

// tierLabels are the PLAN §10.3 tier ids' words, the same ones the console's account menu shows.
var tierLabels = map[string]string{
	"local-only": "local only — not governed by an organisation",
	"runner":     "enrolled with an organisation (legacy)",
	"org":        "organisation",
}

func fetchSetupStatus(ctx context.Context, c *sdk.Client) (setupStatusLite, error) {
	raw, err := c.SetupStatus(ctx)
	if err != nil {
		return setupStatusLite{}, err
	}
	var st setupStatusLite
	if err := json.Unmarshal(raw, &st); err != nil {
		return setupStatusLite{}, fmt.Errorf("parse setup status: %w", err)
	}
	return st, nil
}

// nextStepOf is the line printed beside an unmet check. `wardyn setup` has no model-access or
// sign-in subcommand: a person connects their own model credential in the console, so an unmet
// model-access row names the console path rather than promising a command. The server's text for
// the row (the action the console's own button carries) rides after it.
func nextStepOf(ck setupCheckLite, consoleURL string) string {
	if ck.Status != "warn" || (ck.ID != "llm_provider" && !strings.HasPrefix(ck.ID, "llm_provider:")) {
		return ck.Fix
	}
	step := "use the console: Settings → Your model connections (" + strings.TrimRight(consoleURL, "/") + "/account)"
	if strings.HasPrefix(ck.ID, "llm_provider:") && ck.Fix != "" {
		step += " — " + ck.Fix
	}
	return step
}

// setupStatusCmd prints the terminal-parity readiness checklist — the same
// GET /api/v1/setup/status data the UI Getting-started renders — with the exact
// next command beside each unmet check, so the CLI route needs no separate model
// picker.
func setupStatusCmd(client clientFn) *cobra.Command {
	var asJSON, preUpgrade bool
	var roleMap, defaultRole string
	cmd := &cobra.Command{
		Use:   "status",
		Short: "Show this host's setup readiness (model access, secrets, tiers) with next-step commands",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if preUpgrade {
				return preUpgradeMemberCheck(cmd.OutOrStdout(), roleMap, defaultRole)
			}
			c := client()
			if asJSON {
				raw, err := c.SetupStatus(cmd.Context())
				if err != nil {
					return err
				}
				fmt.Fprintln(cmd.OutOrStdout(), string(raw))
				return nil
			}
			st, err := fetchSetupStatus(cmd.Context(), c)
			if err != nil {
				return err
			}
			ready := "not ready"
			if st.Ready {
				ready = "ready"
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Wardyn setup: %s\n", ready)
			if label := tierLabels[st.Tier]; label != "" {
				fmt.Fprintf(cmd.OutOrStdout(), "Tier: %s\n", label)
			}
			for _, ck := range st.Checks {
				fmt.Fprintf(cmd.OutOrStdout(), "  [%-4s] %s: %s\n", ck.Status, ck.Label, ck.Detail)
				if fix := nextStepOf(ck, c.BaseURL); fix != "" {
					fmt.Fprintf(cmd.OutOrStdout(), "          → %s\n", fix)
				}
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "emit the server's raw setup-status JSON (not with --pre-upgrade)")
	cmd.Flags().BoolVar(&preUpgrade, "pre-upgrade", false, "check the OIDC role settings for the 0.9 upgrade instead of asking the server: lists every leftover \"member\" role and removed WARDYN_MEMBER_* variable, exits non-zero if any (reads no server)")
	cmd.Flags().StringVar(&roleMap, "role-map", cliutil.EnvOr("WARDYN_OIDC_ROLE_MAP", ""), "with --pre-upgrade: the WARDYN_OIDC_ROLE_MAP value to check (default: the variable in this environment)")
	cmd.Flags().StringVar(&defaultRole, "default-role", cliutil.EnvOr("WARDYN_OIDC_DEFAULT_ROLE", ""), "with --pre-upgrade: the WARDYN_OIDC_DEFAULT_ROLE value to check (default: the variable in this environment)")
	cmd.MarkFlagsMutuallyExclusive("json", "pre-upgrade")
	return cmd
}

// leftoverMemberRoles lists each WARDYN_OIDC_ROLE_MAP pair whose role is the removed "member", as
// written, and WARDYN_OIDC_DEFAULT_ROLE when it is. Tolerant of other malformed input: boot reports
// those. The CLI stays off internal/auth/oidc, so the word is spelled here.
func leftoverMemberRoles(roleMap, defaultRole string) []string {
	var out []string
	for _, pair := range strings.Split(roleMap, ",") {
		pair = strings.TrimSpace(pair)
		if _, role, cut := strings.Cut(pair, "="); cut && strings.TrimSpace(role) == "member" {
			out = append(out, "WARDYN_OIDC_ROLE_MAP entry "+strconv.Quote(pair))
		}
	}
	if strings.TrimSpace(defaultRole) == "member" {
		out = append(out, "WARDYN_OIDC_DEFAULT_ROLE=member")
	}
	return out
}

// preUpgradeMemberCheck is the 0.9 upgrade's pre-flight: 0.9 refuses to boot on a role setting that
// still says "member" and on a removed WARDYN_MEMBER_* variable, so it lists them while the old server
// is still running. A server that holds one cannot report it after the upgrade, which is why this reads
// the settings and this shell's environment, not the server or the deployment's own env file.
func preUpgradeMemberCheck(w io.Writer, roleMap, defaultRole string) error {
	left := append(leftoverMemberRoles(roleMap, defaultRole), cliutil.RemovedEnvLeftovers(os.Environ())...)
	if len(left) == 0 {
		fmt.Fprintln(w, "Wardyn 0.9 pre-upgrade check: no leftover \"member\" role or removed WARDYN_MEMBER_* variable in this shell's environment or the settings given.")
		fmt.Fprintln(w, "  A chart or compose deployment keeps its settings elsewhere: load its env file first (set -a; . FILE; set +a), or check its values.")
		return nil
	}
	fmt.Fprintf(w, "Wardyn 0.9 pre-upgrade check: %d leftover setting(s) — 0.9 refuses to boot on them:\n", len(left))
	for _, e := range left {
		fmt.Fprintf(w, "  - %s\n", e)
	}
	fmt.Fprintln(w, "  → remap a \"member\" role to \"user\" (the built-in Standard user type) or a user type id, and rename a variable as shown, in your chart/env and in Getting started -> People, then upgrade")
	return fmt.Errorf("%d leftover setting(s): fix them before upgrading to 0.9", len(left))
}

// setupDetectProxyCmd runs the host-proxy detector IN THIS PROCESS and prints the
// result as JSON. Purely local — no client, no running control plane: the point
// is to run it natively on the host, where the tiers a containerized wardynd
// cannot reach (macOS scutil/PAC, the Windows registry via WSL, shell profiles,
// git and per-tool configs) are all live. scripts/up.sh runs this on the host and
// seeds the output into the compose env; see internal/setup's hostProxySeedEnv.
//
// Output is already credential-masked by the detector (userinfo -> user:***@host);
// the raw credential is never in the struct, so this is safe to pipe and store.
func setupDetectProxyCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "detect-proxy",
		Short: "Print this host's detected proxy configuration as JSON (credentials masked)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			enc := json.NewEncoder(cmd.OutOrStdout())
			return enc.Encode(setup.DetectHostProxy())
		},
	}
}

func setupTierCmd(use string) *cobra.Command {
	var run, yes bool
	label := "Wall (gVisor)"
	if use == "vault" {
		label = "Vault (Kata Containers)"
	}
	cmd := &cobra.Command{
		Use:   use,
		Short: fmt.Sprintf("Set up the %s tier", label),
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			e := detectDocker()
			p := planWall(e)
			if use == "vault" {
				p = planVault(e)
			}
			return executePlan(cmd.OutOrStdout(), use, p, run, yes)
		},
	}
	cmd.Flags().BoolVar(&run, "run", false, "actually execute the install (default: print the plan)")
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "skip the confirmation prompt")
	return cmd
}

// Detection

type dockerEnv struct {
	goos       string // runtime.GOOS
	hasDocker  bool   // docker on PATH
	desktop    bool   // `docker info` OperatingSystem contains "Docker Desktop"
	osType     string // "linux" | "windows" (docker engine, not host)
	rootless   bool   // SecurityOptions has "rootless" || DOCKER_HOST under /run/user
	wsl        bool   // /proc/version mentions microsoft
	initSys    string // "systemd" | "openrc" | "sysv"
	family     string // "debian" | "fedora" | "arch" | "suse" | "other"
	selinux    bool   // SELinux enforcing
	kvm        bool   // /dev/kvm present
	colima     bool   // colima on PATH (macOS)
	rancherDsk bool   // rdctl on PATH (Rancher Desktop — a VM you control, like Colima)
	dockerHost string // DOCKER_HOST
	infoOK     bool   // `docker info` succeeded (desktop/osType/rootless below are only trustworthy when true)
}

func detectDocker() dockerEnv {
	e := dockerEnv{goos: runtime.GOOS, dockerHost: os.Getenv("DOCKER_HOST")}
	if _, err := exec.LookPath("docker"); err == nil {
		e.hasDocker = true
	}
	// WSL + KVM come from internal/setup.DetectPlatform() — the single leaf
	// detection library (stdlib-only) — so hardening either check benefits this
	// CLI path and the API's setup surface at once, instead of drifting apart.
	p := setup.DetectPlatform()
	e.wsl = p.WSL
	e.kvm = p.KVM
	e.initSys = detectInit()
	e.family = parseOSFamily(osReleaseField("ID"), osReleaseField("ID_LIKE"))
	e.selinux = readFileTrim("/sys/fs/selinux/enforce") == "1"
	if _, err := exec.LookPath("colima"); err == nil {
		e.colima = true
	}
	// Rancher Desktop ships `rdctl`; its VM (like Colima's) is one you control, so
	// gVisor can be installed and PERSISTED inside it — no second VM engine needed.
	if _, err := exec.LookPath("rdctl"); err == nil {
		e.rancherDsk = true
	}
	if strings.HasPrefix(e.dockerHost, "unix:///run/user/") {
		e.rootless = true
	}
	if e.hasDocker {
		if info, ok := dockerInfo(); ok {
			e.infoOK = true
			e.osType = info.OSType
			e.desktop = strings.Contains(info.OperatingSystem, "Docker Desktop")
			for _, s := range info.SecurityOptions {
				if strings.Contains(s, "rootless") {
					e.rootless = true
				}
			}
		}
	}
	return e
}

type dockerInfoJSON struct {
	OperatingSystem string                     `json:"OperatingSystem"`
	OSType          string                     `json:"OSType"`
	SecurityOptions []string                   `json:"SecurityOptions"`
	Runtimes        map[string]json.RawMessage `json:"Runtimes"` // keyed by runtime name, e.g. "runsc"/"kata"
}

// tierRuntimeName is the Docker runtime name each tier registers — "runsc"
// for Wall, "kata" for Vault (the exact name kataScript's printed daemon.json
// block uses).
func tierRuntimeName(use string) string {
	if use == "vault" {
		return "kata"
	}
	return "runsc"
}

func dockerInfo() (dockerInfoJSON, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	c := exec.CommandContext(ctx, "docker", "info", "--format", "{{json .}}")
	c.Env = cliutil.ScrubChildEnv(os.Environ())
	out, err := c.Output()
	if err != nil {
		return dockerInfoJSON{}, false
	}
	var info dockerInfoJSON
	if err := json.Unmarshal(out, &info); err != nil {
		return dockerInfoJSON{}, false
	}
	return info, true
}

// dockerInfoFailedHint explains a failed `docker info` (permission or daemon
// reachability, most commonly) rather than letting the caller silently fall
// through to a plan built on the zero-valued desktop/osType/rootless fields —
// which, on a Docker-Desktop or rootless host, is exactly the "clean install"
// plan this command's own invariant says never to offer there.
func dockerInfoFailedHint(tier string) string {
	return "`docker info` didn't return valid output, so the desktop/rootless/engine-type detection below " +
		"can't be trusted. This is usually either the current user not being in the docker group " +
		"(`sudo usermod -aG docker $USER`, then re-login) or the daemon not running/reachable at " +
		"$DOCKER_HOST. Fix that, then re-run `wardyn setup " + tier + "`."
}

func detectInit() string {
	switch readFileTrim("/proc/1/comm") {
	case "systemd":
		return "systemd"
	case "openrc-init", "openrc":
		return "openrc"
	}
	if _, err := os.Stat("/run/openrc"); err == nil {
		return "openrc"
	}
	if _, err := os.Stat("/run/systemd/system"); err == nil {
		return "systemd"
	}
	return "sysv"
}

// parseOSFamily maps /etc/os-release ID + ID_LIKE onto a package-manager family.
func parseOSFamily(id, idLike string) string {
	hay := strings.ToLower(id + " " + idLike)
	switch {
	case matchAny(hay, "debian", "ubuntu"):
		return "debian"
	case matchAny(hay, "fedora", "rhel", "centos", "rocky", "almalinux"):
		return "fedora"
	case matchAny(hay, "arch"):
		return "arch"
	case matchAny(hay, "suse"):
		return "suse"
	}
	return "other"
}

// Planning

type action int

const (
	actAuto        action = iota // clean, supported install (offer --run)
	actPrint                     // host-specific but scriptable (offer --run)
	actUnsupported               // not reachable here — explain + alternative; never run
)

type plan struct {
	title    string
	why      string // honest one-paragraph explanation
	script   string // install steps (auto/print) or informational guidance (unsupported)
	hostHint string // DOCKER_HOST wiring line, when an alternate dockerd is involved
	action   action
}

func planWall(e dockerEnv) plan {
	switch {
	case e.goos == "windows":
		return plan{action: actUnsupported, title: "Wall on Windows",
			why: "The Windows wardyn.exe can't reach a Linux sandbox runtime. Run wardynd and the wardyn " +
				"CLI inside a WSL2 distro with a native Docker Engine, then enable Wall there:",
			script:   wslNativeDockerSteps(),
			hostHint: dockerHostHint("unix:///var/run/wardyn-docker.sock")}
	case e.goos == "darwin":
		return planWallMac(e)
	case !e.hasDocker:
		return plan{action: actUnsupported, title: "Docker not found",
			why: "Docker isn't installed or isn't on PATH. Install Docker first, then re-run."}
	case e.osType == "windows":
		return plan{action: actUnsupported, title: "Windows containers",
			why: "Docker is in Windows-containers mode. Wall (gVisor) and Vault (Kata) are Linux-kernel " +
				"sandboxes — switch Docker to Linux containers to use them."}
	case !e.infoOK:
		return plan{action: actUnsupported, title: "docker info failed", why: dockerInfoFailedHint("wall")}
	case e.desktop:
		return planWallDesktop(e)
	case e.rootless:
		return plan{action: actUnsupported, title: "Wall under rootless Docker",
			why: "runsc registers under rootless Docker, but current gVisor only starts a sandbox there with " +
				"the --TESTONLY-unsafe-nonroot flag, which disables the host isolation Wall exists to provide. " +
				"Use a rootful dockerd for a real Wall tier."}
	default:
		return planWallNativeLinux(e)
	}
}

func planWallNativeLinux(e dockerEnv) plan {
	if e.family == "debian" && e.initSys == "systemd" {
		return plan{action: actAuto, title: "Enable the Wall tier (gVisor)",
			why: "Installs gVisor (runsc) from the official apt repo and registers it with Docker. Runs with " +
				"your sudo; wardynd never installs anything.",
			script: gvisorAptScript(e)}
	}
	why := "Installs the checksum-verified gVisor binaries to /usr/local/bin and registers runsc with Docker." +
		" The published sha512 is served from the same origin as the binary, so it proves the download is intact," +
		" not that the bucket is honest; the apt path (Debian/Ubuntu) is the GPG-signed one."
	if e.selinux {
		why += " SELinux is enforcing — gVisor has no SELinux integration, so runsc containers need " +
			"--security-opt label=disable (wardyn's docker driver applies this)."
	}
	return plan{action: actPrint, title: "Enable the Wall tier (gVisor)", why: why, script: gvisorBinaryScript(e)}
}

func planWallDesktop(e dockerEnv) plan {
	steps := dockerDesktopLinuxSteps()
	if e.wsl {
		steps = wslNativeDockerSteps()
	}
	return plan{action: actUnsupported, title: "Wall needs a native Docker engine",
		why: "This host runs Docker Desktop — its engine lives in a Docker-managed VM whose runtime list " +
			"resets on restart, so a runsc runtime can't persist there (that's why `systemctl restart docker` " +
			"can't help). Run a native Docker Engine and point wardynd at it:",
		script:   steps,
		hostHint: dockerHostHint("unix:///var/run/wardyn-docker.sock")}
}

func planWallMac(e dockerEnv) plan {
	// Rancher Desktop is also a VM-you-control running the moby/dockerd engine, so
	// installing a second VM engine (Colima) just for gVisor is wasteful. Install
	// runsc INSIDE the Rancher VM via `rdctl shell`, the same steps modulo the
	// shell entrypoint.
	if e.rancherDsk {
		why := "macOS runs Docker inside a Linux VM. Rancher Desktop's VM is one you control (rdctl), so " +
			"install runsc inside it and register the runsc runtime — no second VM engine (Colima) needed." +
			" The runsc download is checked against its published sha512, which is served from the same origin," +
			" so it proves the download is intact, not that the bucket is honest."
		return plan{action: actPrint, title: "Enable the Wall tier (gVisor) on macOS (Rancher Desktop)",
			why: why, script: rancherWallScript()}
	}
	why := "macOS runs Docker inside a Linux VM. Docker Desktop's VM can't persist a custom runtime, so use " +
		"Colima (a VM you control): install runsc inside it and register the runsc runtime." +
		" The runsc download is checked against its published sha512, which is served from the same origin," +
		" so it proves the download is intact, not that the bucket is honest."
	if !e.colima {
		why += " Colima isn't installed yet — `brew install colima` first."
	}
	return plan{action: actPrint, title: "Enable the Wall tier (gVisor) on macOS",
		why: why, script: colimaWallScript(), hostHint: dockerHostHint("unix://$HOME/.colima/default/docker.sock")}
}

func planVault(e dockerEnv) plan {
	switch {
	case e.goos == "windows":
		return plan{action: actUnsupported, title: "Vault on Windows",
			why: "Vault (Kata) needs /dev/kvm, which Windows/WSL2 doesn't expose to the Docker engine. Use a " +
				"bare-metal Linux host or a nested-virt-enabled cloud VM for Vault."}
	case e.goos == "darwin":
		return plan{action: actUnsupported, title: "Vault on macOS",
			why: "macOS exposes no nested KVM to the Linux VM, so Kata can't run. The strongest tier on macOS " +
				"is Wall (gVisor) — run `wardyn setup wall`."}
	case !e.hasDocker:
		return plan{action: actUnsupported, title: "Docker not found",
			why: "Docker isn't installed or isn't on PATH. Install Docker first, then re-run."}
	case !e.infoOK:
		return plan{action: actUnsupported, title: "docker info failed", why: dockerInfoFailedHint("vault")}
	case e.desktop:
		return plan{action: actUnsupported, title: "Vault needs a native Docker engine + KVM",
			why: "Docker Desktop's managed VM can't persist a kata runtime, and Vault also needs /dev/kvm. Use " +
				"a native dockerd on a KVM-capable Linux host and point wardynd at it.",
			hostHint: dockerHostHint("unix:///var/run/wardyn-docker.sock")}
	case e.rootless:
		return plan{action: actUnsupported, title: "Vault under rootless Docker",
			why: "Kata device passthrough isn't supported under rootless Docker. Use a rootful dockerd on a " +
				"KVM-capable host for Vault."}
	case !e.kvm:
		return plan{action: actUnsupported, title: "Vault needs KVM hardware",
			why: "This host has no /dev/kvm, so Vault (hardware-virtualized) isn't possible. The strongest " +
				"available tier here is Wall (gVisor) — run `wardyn setup wall`."}
	default:
		why := "Installs Kata Containers " + kataVersion + " and checks host virtualization. Kata is host/kernel-sensitive, so this " +
			"verifies with `kata-runtime check` and prints the daemon.json runtime for you to add (it won't " +
			"edit your daemon.json). Refuses to install below v" + kataMinVersion + " (CVE-2026-44210/-47243: " +
			"virtio-fs guest-root -> host-root via virtiofsd). The release archive is checked against a pinned sha256 " +
			"before it is unpacked over / as root. For another WARDYN_KATA_VERSION, set WARDYN_KATA_SHA256: without " +
			"it that archive is not checked against a digest and is trusted on TLS to github.com alone."
		if e.wsl {
			why += " NOTE: under WSL2, Kata is nested QEMU inside Hyper-V — experimental, not an officially " +
				"supported target."
		}
		return plan{action: actPrint, title: "Enable the Vault tier (Kata Containers)", why: why, script: kataScript(e)}
	}
}

// Execution

// executePlan prints p and, when run allows it, executes its script. use
// ("wall" | "vault") names which tier this is FOR, so a non-enabling outcome
// (unsupported host, plan-only, declined, or an install that ran but left
// Docker without the runtime registered) can say so on stderr and exit
// non-zero, letting a script/CI caller branch on whether the tier actually
// ended up available.
func executePlan(w io.Writer, use string, p plan, run, yes bool) error {
	fmt.Fprintf(w, "%s\n\n%s\n", p.title, p.why)

	if p.action == actUnsupported {
		if p.script != "" {
			fmt.Fprint(w, "\n"+indentBlock(p.script)+"\n")
		}
		if p.hostHint != "" {
			fmt.Fprintln(w, p.hostHint)
		}
		return &exitError{code: 1, err: fmt.Errorf("%s tier not enabled: unsupported on this host", use)}
	}

	fmt.Fprintln(w, "\nIt will run (with sudo as needed):")
	fmt.Fprint(w, indentBlock(p.script))
	if p.hostHint != "" {
		fmt.Fprintln(w, "\n"+p.hostHint)
	}
	if !run {
		fmt.Fprintln(w, "\nRe-run with --run to execute (or copy the commands above), then Re-check in the UI.")
		return &exitError{code: 1, err: fmt.Errorf("%s tier not enabled: printed the plan only (pass --run to execute)", use)}
	}
	if !yes && !confirm(w, "\nProceed now?") {
		fmt.Fprintln(w, "Aborted.")
		return &exitError{code: 1, err: fmt.Errorf("%s tier not enabled: aborted (declined, or stdin is non-interactive)", use)}
	}
	if err := runScript(p.script); err != nil {
		return fmt.Errorf("install script failed: %w", err)
	}

	// The script exiting 0 is not proof the tier is live: Vault's plan
	// deliberately never edits daemon.json (kataScript only PRINTS the
	// runtime block — see its own doc comment), and Wall's automatic
	// registration still depends on the daemon reload it issues actually
	// taking. Re-probe `docker info` for the runtime Docker would use so a
	// script that "succeeded" but left a manual step undone doesn't read as
	// a silent, indistinguishable success.
	rtName := tierRuntimeName(use)
	if info, ok := dockerInfo(); ok {
		if _, present := info.Runtimes[rtName]; present {
			fmt.Fprintf(w, "\nDocker reports the %q runtime registered — the %s tier is enabled.\n", rtName, use)
			return nil
		}
	}
	fmt.Fprintf(w, "\nThe install script ran, but Docker does not report a %q runtime yet.\n"+
		"Finish any manual step above (e.g. the daemon.json edit + restart), then re-run `wardyn setup status` to confirm.\n",
		rtName)
	return &exitError{code: 1, err: fmt.Errorf("%s tier not enabled: runtime %q not visible in `docker info` after install", use, rtName)}
}

// Scripts (trusted constants — no user input is interpolated; the only variable
// parts are fixed branch selections like the restart line.)

// restartDocker returns the init-appropriate reload/restart. reload picks up new
// runtimes without killing running containers; restart is the fallback.
func restartDocker(e dockerEnv) string {
	switch e.initSys {
	case "systemd":
		return "sudo systemctl reload docker || sudo systemctl restart docker"
	case "openrc":
		return "sudo rc-service docker restart"
	default:
		return "sudo service docker restart"
	}
}

const gvisorDone = `echo "OK gVisor installed. Re-check Wardyn's Getting started — the Wall tier should now be available."`

func gvisorAptScript(e dockerEnv) string {
	return `set -euo pipefail
sudo apt-get update && sudo apt-get install -y apt-transport-https ca-certificates curl gnupg
curl -fsSL https://gvisor.dev/archive.key | sudo gpg --dearmor -o /usr/share/keyrings/gvisor-archive-keyring.gpg
echo "deb [arch=$(dpkg --print-architecture) signed-by=/usr/share/keyrings/gvisor-archive-keyring.gpg] https://storage.googleapis.com/gvisor/releases release main" | sudo tee /etc/apt/sources.list.d/gvisor.list > /dev/null
sudo apt-get update && sudo apt-get install -y runsc
sudo runsc install
` + restartDocker(e) + "\n" + gvisorDone + "\n"
}

// gvisorBinaryScript is gVisor's own published release-binary recipe, run
// unmodified. Its `sha512sum -c` proves the download was not corrupted in
// transit and NOTHING MORE: runsc.sha512 comes from the same URL prefix as
// runsc, so whoever serves the binary serves the digest. Authenticity rests on
// TLS to storage.googleapis.com alone. gvisorAptScript is the authenticated
// path — its key comes from gvisor.dev, a different origin from the repo it
// verifies — and is preferred wherever apt applies (planWallNativeLinux).
// Upstream publishes no detached signature for the raw binaries, so the honest
// move is to say which check this is rather than to invent a stronger-looking
// one.
func gvisorBinaryScript(e dockerEnv) string {
	return `set -euo pipefail
ARCH="$(uname -m)"
URL="https://storage.googleapis.com/gvisor/releases/release/latest/${ARCH}"
TMP="$(mktemp -d)"; cd "$TMP"
echo "NOTE: runsc.sha512 is served from the same origin as runsc, so this check"
echo "      catches a corrupted download, not a compromised bucket. On Debian/Ubuntu"
echo "      prefer the apt path, whose key comes from gvisor.dev (a different origin)."
echo "-> downloading runsc + shim for ${ARCH}"
wget --quiet "${URL}/runsc" "${URL}/runsc.sha512" "${URL}/containerd-shim-runsc-v1" "${URL}/containerd-shim-runsc-v1.sha512"
sha512sum -c runsc.sha512 -c containerd-shim-runsc-v1.sha512
chmod a+rx runsc containerd-shim-runsc-v1
sudo mv runsc containerd-shim-runsc-v1 /usr/local/bin
sudo /usr/local/bin/runsc install
` + restartDocker(e) + "\n" + gvisorDone + "\n"
}

// wslNativeDockerSteps is printed (never auto-run) when the host is WSL2 +
// Docker Desktop: stand up a native dockerd on its own socket so it coexists
// with Docker Desktop, then enable Wall against it.
func wslNativeDockerSteps() string {
	return `# Run these INSIDE your WSL2 Linux distro (e.g. Ubuntu), not the docker-desktop distro.
# 1. Enable systemd in WSL once, then restart WSL from Windows:
#      printf '[boot]\nsystemd=true\n' | sudo tee -a /etc/wsl.conf
#      # in PowerShell:  wsl --shutdown   (then reopen the distro)
# 2. Install native Docker Engine:
curl -fsSL https://get.docker.com | sudo sh
# 3. Run it on its own socket so it coexists with Docker Desktop:
sudo mkdir -p /etc/systemd/system/docker.service.d
sudo tee /etc/systemd/system/docker.service.d/wardyn.conf > /dev/null <<'EOF'
[Service]
ExecStart=
ExecStart=/usr/bin/dockerd -H unix:///var/run/wardyn-docker.sock --data-root /var/lib/wardyn-docker
EOF
sudo systemctl mask docker.socket
sudo systemctl daemon-reload && sudo systemctl enable --now docker
# 4. Enable Wall against THIS engine:
DOCKER_HOST=unix:///var/run/wardyn-docker.sock wardyn setup wall --run
#
# Simpler alternative (REPLACE): disable Docker Desktop's WSL integration for this distro in
# Docker Desktop settings, then this dockerd owns the default socket — skip step 3.`
}

func dockerDesktopLinuxSteps() string {
	return `# Install a native Docker Engine alongside Docker Desktop and point wardynd at it.
# 1. Install docker-ce:
curl -fsSL https://get.docker.com | sudo sh
# 2. Run it on its own socket (coexists with Docker Desktop):
sudo mkdir -p /etc/systemd/system/docker.service.d
sudo tee /etc/systemd/system/docker.service.d/wardyn.conf > /dev/null <<'EOF'
[Service]
ExecStart=
ExecStart=/usr/bin/dockerd -H unix:///var/run/wardyn-docker.sock --data-root /var/lib/wardyn-docker
EOF
sudo systemctl mask docker.socket
sudo systemctl daemon-reload && sudo systemctl enable --now docker
# 3. Enable Wall against THIS engine:
DOCKER_HOST=unix:///var/run/wardyn-docker.sock wardyn setup wall --run`
}

func colimaWallScript() string {
	return `set -euo pipefail
# Requires Colima:  brew install colima
# 1. Start a Docker VM you control:
colima start --runtime docker
# 2. Install gVisor inside the VM and register the runsc runtime (persists on the VM disk):
colima ssh -- sudo sh -euc '
  A=$(uname -m)
  U=https://storage.googleapis.com/gvisor/releases/release/latest/$A
  T=$(mktemp -d); trap "rm -rf \"$T\"" EXIT; cd "$T"
  for f in runsc runsc.sha512 containerd-shim-runsc-v1 containerd-shim-runsc-v1.sha512; do wget -q $U/$f; done
  sha512sum -c runsc.sha512 containerd-shim-runsc-v1.sha512
  chmod 0755 runsc containerd-shim-runsc-v1
  mv runsc containerd-shim-runsc-v1 /usr/local/bin
  runsc install
  systemctl restart docker || service docker restart'
# To survive colima stop/start, bake step 2 into ` + "`colima start --edit`" + ` as a provision: block.`
}

// rancherWallScript installs gVisor INSIDE the Rancher Desktop VM (moby/dockerd
// engine) via `rdctl shell` — the Colima steps modulo the shell entrypoint. Both
// check the binaries against the published sha512, as gvisorBinaryScript does
// (same origin, so it proves an intact download only), and move them into place
// only once they pass; the important difference is PERSISTENCE: Rancher regenerates the VM's daemon.json on app
// restart and would silently drop runsc, so the durable path is provisioning.
func rancherWallScript() string {
	return `set -euo pipefail
# Requires Rancher Desktop with the dockerd (moby) engine and rdctl on PATH.
# 1. Install gVisor inside the Rancher VM and register the runsc runtime:
rdctl shell sudo sh -euc '
  A=$(uname -m)
  U=https://storage.googleapis.com/gvisor/releases/release/latest/$A
  T=$(mktemp -d); trap "rm -rf \"$T\"" EXIT; cd "$T"
  for f in runsc runsc.sha512 containerd-shim-runsc-v1 containerd-shim-runsc-v1.sha512; do wget -q $U/$f; done
  sha512sum -c runsc.sha512 containerd-shim-runsc-v1.sha512
  chmod 0755 runsc containerd-shim-runsc-v1
  mv runsc containerd-shim-runsc-v1 /usr/local/bin
  runsc install
  rc-service docker restart || service docker restart || systemctl restart docker'
# 2. PERSIST across app restarts: Rancher Desktop regenerates the VM's
#    /etc/docker/daemon.json on restart and would DROP the runsc runtime. Make it
#    durable via Rancher provisioning — drop a script under ~/.rd/provisioning/
#    (or bake it into override.yaml) that re-runs the runsc install on boot.
# 3. Verify the runtime survived a restart:  wardyn setup status`
}

// zstdBootstrapLine returns the family-appropriate command to install zstd
// (needed to unpack the .tar.zst Kata release), instead of assuming apt-get:
// planVault's `default` case — where kataScript is the whole plan — offers
// Kata on EVERY native-Linux family, not just Debian (unlike gVisor's native
// path, which only auto-installs via apt on debian+systemd and otherwise
// downloads a binary with no package manager at all). An unknown family fails
// with a named message instead of a bare "apt-get: command not found".
func zstdBootstrapLine(family string) string {
	switch family {
	case "debian":
		return "sudo apt-get update && sudo apt-get install -y zstd"
	case "fedora":
		return "sudo dnf install -y zstd"
	case "arch":
		return "sudo pacman -Sy --noconfirm zstd"
	case "suse":
		return "sudo zypper --non-interactive install zstd"
	default:
		return `{ echo "zstd is required to unpack the Kata release and no install command is known for this distro; install zstd manually, then re-run" >&2; exit 1; }`
	}
}

// kataScript installs Kata + verifies KVM, then PRINTS the daemon.json runtime
// to add — it never edits daemon.json (avoids clobbering an existing one).
//
// The version — kataVersion, or an operator-set WARDYN_KATA_VERSION override —
// is FLOORED at kataMinVersion (via `sort -V`, no extra dependency) and the
// install refuses (exit 1) below it: an explicit downgrade override must never
// silently reintroduce CVE-2026-44210/-47243 (virtio-fs guest-root ->
// host-root via virtiofsd).
//
// The archive is checked before it is unpacked: against WARDYN_KATA_SHA256
// when set, else against kataVersion's own digest. A release or architecture
// with neither is installed with a printed note.
func kataScript(e dockerEnv) string {
	return `set -euo pipefail
test -e /dev/kvm || { echo "no /dev/kvm — Vault needs KVM-capable hardware"; exit 1; }
echo "-> installing Kata Containers (static build) to /opt/kata"
KATA_MIN_VERSION="` + kataMinVersion + `"
VER="${WARDYN_KATA_VERSION:-` + kataVersion + `}"
ver_num="${VER#v}"
if [ "$(printf '%s\n%s\n' "$KATA_MIN_VERSION" "$ver_num" | sort -V | head -n1)" != "$KATA_MIN_VERSION" ]; then
  echo "ERROR: Kata version ${VER} is below the required security floor v${KATA_MIN_VERSION}" >&2
  echo "       (CVE-2026-44210/-47243: virtio-fs guest-root -> host-root via virtiofsd)." >&2
  echo "       Refusing to install. Set WARDYN_KATA_VERSION to a floor-compliant tag to override." >&2
  exit 1
fi
# Kata's release assets use the Go arch token (amd64/arm64), NOT uname -m
# (x86_64/aarch64), and are zstd-compressed (.tar.zst) as of the 3.x line.
case "$(uname -m)" in
  x86_64)  ARCH=amd64 ;;
  aarch64) ARCH=arm64 ;;
  *)       ARCH="$(uname -m)" ;;
esac
if ! command -v zstd >/dev/null 2>&1; then ` + zstdBootstrapLine(e.family) + `; fi
# Stage the archive in a fresh owner-only directory, removed on exit, and
# unpack it only once the download has completed.
KATA_TMP="$(mktemp -d /tmp/wardyn-kata.XXXXXXXXXX)"
trap 'rm -rf "$KATA_TMP"' EXIT
KATA_SHA256="${WARDYN_KATA_SHA256:-}"
if [ -z "$KATA_SHA256" ]; then
  case "${VER}/${ARCH}" in
    ` + kataVersion + `/amd64) KATA_SHA256=` + kataSHA256AMD64 + ` ;;
    ` + kataVersion + `/arm64) KATA_SHA256=` + kataSHA256ARM64 + ` ;;
    *)
      echo "NOTE: the Kata archive is not checked against a digest or signature; it is"
      echo "      trusted on TLS to github.com alone and unpacked over / as root."
      echo "      Set WARDYN_KATA_SHA256 to the archive's sha256 to have it checked." ;;
  esac
fi
curl -fsSL -o "$KATA_TMP/kata-static.tar.zst" "https://github.com/kata-containers/kata-containers/releases/download/${VER}/kata-static-${VER}-${ARCH}.tar.zst"
if [ -n "$KATA_SHA256" ] && ! echo "${KATA_SHA256}  $KATA_TMP/kata-static.tar.zst" | sha256sum -c -; then
  echo "ERROR: the Kata archive does not match its expected sha256 ${KATA_SHA256}; nothing was unpacked" >&2
  exit 1
fi
sudo tar -C / --zstd -xf "$KATA_TMP/kata-static.tar.zst"
echo "-> checking host virtualization"
# Non-fatal: the check can be conservative (e.g. under a nested hypervisor) even
# when Kata runs fine as docker-root; do not abort the install/registration on it.
sudo /opt/kata/bin/kata-runtime check || echo "(kata-runtime check reported warnings — Kata often still runs under docker-as-root; proceed and test)"
# Kata is a CONTAINERD SHIM (io.containerd.kata.v2), NOT an OCI-runtime binary.
# containerd resolves the shim by name on PATH, so symlink it where containerd looks.
# (Registering the shim as a docker runtime "path" is WRONG — Docker then drives it
# as an OCI runtime and it exits 2 on the containerd -info handshake.)
echo "-> putting the kata shim on PATH for containerd"
sudo ln -sf /opt/kata/bin/containerd-shim-kata-v2 /usr/local/bin/containerd-shim-kata-v2
cat <<'NOTE'

Add this runtime to /etc/docker/daemon.json (merge with any existing "runtimes"),
then restart Docker and Re-check in the UI. wardynd detects Vault from a runtime named "kata".
Use runtimeType (the containerd-shim form), NOT path:
See https://github.com/kata-containers/kata-containers/blob/main/docs/how-to/how-to-run-docker-with-kata.md

  "runtimes": { "kata": { "runtimeType": "io.containerd.kata.v2" } }
NOTE`
}

// dockerHostHint is the load-bearing wiring: whenever a plan stands up an
// alternate dockerd, wardynd only finds it via DOCKER_HOST (client.FromEnv).
func dockerHostHint(sock string) string {
	return "\nwardynd finds Docker only via DOCKER_HOST. After the engine is up, add this to wardynd's\n" +
		"service environment (systemd unit `Environment=` or your launcher) — not just your shell:\n" +
		"    DOCKER_HOST=" + sock + "\n" +
		"Setting it only in the current shell isn't enough; wardynd would fall back to the old socket\n" +
		"and the tier would stay off."
}

// Small helpers

// runScript executes an install script via bash -c. Callers pass only the
// compile-time-constant scripts above (the only variable parts are fixed branch
// selections like the restart line), so there is no command-injection surface.
func runScript(script string) error {
	c := exec.Command("bash", "-c", script) // #nosec G204 -- trusted constant script, no user input
	// A sudo'd installer needs the operator's PATH/HOME/proxy vars (all kept by
	// the denylist) and none of Wardyn's own configuration or credentials.
	c.Env = cliutil.ScrubChildEnv(os.Environ())
	// The WARDYN_* variables the scripts are documented to read (docs/ENV.md): kataScript's version and digest overrides.
	for _, k := range []string{"WARDYN_KATA_VERSION", "WARDYN_KATA_SHA256"} {
		if v, ok := os.LookupEnv(k); ok {
			c.Env = append(c.Env, k+"="+v)
		}
	}
	c.Stdout, c.Stderr, c.Stdin = os.Stdout, os.Stderr, os.Stdin
	return c.Run()
}

func confirm(w io.Writer, prompt string) bool {
	fmt.Fprintf(w, "%s [y/N] ", prompt)
	line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
	line = strings.TrimSpace(strings.ToLower(line))
	return line == "y" || line == "yes"
}

func indentBlock(s string) string {
	var b strings.Builder
	for _, ln := range strings.Split(strings.TrimRight(s, "\n"), "\n") {
		b.WriteString("    " + ln + "\n")
	}
	return b.String()
}

func readFileTrim(p string) string {
	b, err := os.ReadFile(p) // #nosec G304 -- fixed system paths (/proc, /sys, /etc/os-release)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// osReleaseField pulls a single KEY= value out of /etc/os-release.
func osReleaseField(key string) string {
	for _, ln := range strings.Split(readFileTrim("/etc/os-release"), "\n") {
		if strings.HasPrefix(ln, key+"=") {
			return strings.Trim(strings.TrimSpace(strings.TrimPrefix(ln, key+"=")), `"'`)
		}
	}
	return ""
}

func matchAny(hay string, subs ...string) bool {
	for _, s := range subs {
		if strings.Contains(hay, s) {
			return true
		}
	}
	return false
}
