// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Command wardyn-proxy is the L2 per-workspace egress sidecar: an HTTP
// forward proxy that enforces Wardyn's default-deny domain allowlist, method
// rules, and first-use approval; streams decision logs to the control plane;
// and injects third-party credentials proxy-side so secrets never enter the
// sandbox. The same binary runs on the docker and k8s targets.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"runtime/debug"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/nodump"
	"github.com/cjohnstoniv/wardyn/internal/version"
)

// egressCanaryTimeout bounds the TCP dial the -egress-canary flag performs.
// Short: the target is always an in-cluster apiserver host:port (no DNS, no
// external egress), so a real connect either succeeds fast or the k8s
// NetworkPolicy canary wants to see the refusal/timeout promptly.
const egressCanaryTimeout = 5 * time.Second

func main() {
	// First, before any credential is resolved: no core dump, no same-uid ptrace.
	if err := nodump.Disable(); err != nil {
		slog.Error("wardyn-proxy: fatal", slog.Any("err", err))
		os.Exit(1)
	}
	configPath := flag.String("config", "", "path to wardyn-proxy JSON config (overrides "+configStdinEnv+" and WARDYN_PROXY_CONFIG_JSON)")
	// egressCanary is the k8s substrate's boot-time NetworkPolicy-enforcement
	// probe (see internal/runner/k8s), and also the Docker runner's relay
	// reachability probe (see internal/runner/docker): launched as a throwaway pod with this
	// flag instead of the normal proxy entrypoint, it TCP-dials host:port (the
	// apiserver, taken from the substrate's own rest.Config — never DNS, never
	// external egress) and exits 0 on connect, 1 on refuse/timeout. A Running
	// pod's exit code is what lets the substrate tell "NetworkPolicy enforced"
	// (deny-all blocks the dial) apart from "not enforced" (dial succeeds
	// anyway) — see substrate.ClassSupport.NetworkPolicy's doc. Not a normal
	// proxy invocation: no config is loaded, nothing else in main runs. The Docker
	// runner's probe passes a name its --add-host maps to the relay's address, so the
	// target may be resolved through /etc/hosts.
	egressCanary := flag.String("egress-canary", "", "internal: TCP-dial host:port, exit 0 on connect / 1 on refuse-or-timeout (k8s substrate and Docker runner relay probes only)")
	// diskFree is the Docker runner's disk probe: run in a throwaway container on a VM-backed engine
	// (Docker Desktop, Colima, Rancher Desktop), whose disk is not a path on the host, it prints the
	// MiB free to an unprivileged writer under the path and exits 0, or exits 1 when it cannot be read.
	diskFree := flag.String("disk-free", "", "internal: print the MiB free under this path and exit (Docker runner disk probe only)")
	// stageConfigSrc/stageConfigDst are the k8s substrate's init-container
	// mode (T-28, issue #688): this binary, run once as an init container
	// with the SAME image the sidecar itself uses, stages the proxy config
	// JSON from a Secret-projected volume (src) into a shared in-memory
	// emptyDir (dst) as an owner-only 0400 file, then exits. The main
	// container mounts only dst, read-only, and reads it back via -config —
	// no secret-backed environment variable ever reaches the sidecar's own
	// process environment. See StageProxyConfig.
	stageConfigSrc := flag.String("stage-config-src", "", "internal: read the proxy config JSON from this path and stage it (k8s init container only; requires -stage-config-dst)")
	stageConfigDst := flag.String("stage-config-dst", "", "internal: destination path for -stage-config-src (k8s init container only)")
	// narrow is wardynd's Kubernetes driver reaching the running proxy of this pod: it sends the live deny
	// request on stdin to the proxy's narrowing socket (narrow.go). No config is loaded.
	narrow := flag.Bool("narrow", false, "internal: send a live deny request from stdin to this pod's running proxy (wardynd's Kubernetes driver only)")
	flag.Parse()

	if *narrow {
		os.Exit(runNarrow(os.Stdin, os.Stdout))
	}
	// The move helper's modes, whose flags are in move_helper.go: wardynd's Kubernetes driver reads and writes a moved
	// run's files with them. It exits when one is named.
	exitIfMoveHelper()
	exitIfUserNSProbe()

	if *egressCanary != "" {
		conn, err := net.DialTimeout("tcp", *egressCanary, egressCanaryTimeout)
		if err != nil {
			os.Exit(1)
		}
		_ = conn.Close()
		os.Exit(0)
	}

	if *diskFree != "" {
		mib, err := freeDiskMiB(*diskFree)
		if err != nil {
			os.Exit(1)
		}
		fmt.Println(mib)
		os.Exit(0)
	}

	if *stageConfigSrc != "" || *stageConfigDst != "" {
		if *stageConfigSrc == "" || *stageConfigDst == "" {
			slog.Error("wardyn-proxy: -stage-config-src and -stage-config-dst must both be set")
			os.Exit(2)
		}
		if err := StageProxyConfig(*stageConfigSrc, *stageConfigDst); err != nil {
			slog.Error("wardyn-proxy: stage config failed", slog.Any("err", err))
			os.Exit(1)
		}
		os.Exit(0)
	}

	cfg, raw, err := loadConfig(*configPath, os.Stdin)
	if errors.Is(err, errNoConfigSource) {
		slog.Error("wardyn-proxy: -config, " + configStdinEnv + "=1 or WARDYN_PROXY_CONFIG_JSON is required")
		os.Exit(1)
	}
	if err != nil {
		slog.Error("wardyn-proxy: load config failed", slog.Any("err", err))
		os.Exit(1)
	}
	// A Kubernetes proxy keeps the hosts live egress edits denied in this directory and enforces them at every start.
	liveDenyDir, base := os.Getenv(proxy.LiveDenyDirEnv), raw
	if liveDenyDir != "" {
		if raw, base, err = applyLiveDenies(raw, liveDenyDir); err == nil {
			cfg, err = proxy.LoadConfigBytes(raw)
		}
		if err != nil {
			slog.Error("wardyn-proxy: apply the live deny list failed", slog.Any("err", err))
			os.Exit(1)
		}
	}

	if code := applyLLMScanSwitch(cfg, os.Getenv("WARDYN_LLM_SCAN")); code != 0 {
		os.Exit(code)
	}
	if code := applyModelUsageSwitch(cfg, os.Getenv("WARDYN_MODEL_USAGE")); code != 0 {
		os.Exit(code)
	}

	// Tell the Go runtime about the sidecar's cgroup ceiling BEFORE any request
	// is served — see applyCgroupMemoryLimit.
	applyCgroupMemoryLimit()

	// State the git-broker push posture ONCE at boot — see logBranchNSPosture.
	logBranchNSPosture(cfg.RunID)

	// Startup mint of injection credentials is bounded: fail closed if the
	// broker is unreachable or an approval is still pending.
	startupCtx, cancelStartup := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancelStartup()

	// This client serves the control-plane API calls (injection resolve, decision
	// log, approval checks) — NOT egress forwards, which use the proxy's own
	// transport. Decision posts are async-buffered, so the long ceiling never
	// blocks the egress path.
	client := &http.Client{Timeout: 130 * time.Second}
	srv, err := proxy.NewServer(startupCtx, cfg, client, os.Stdout)
	if err != nil {
		slog.Error("wardyn-proxy: server startup failed", slog.Any("err", err))
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// The agent's resolver on k8s and Docker runs, when the runner set it: a listener that answers REFUSED to
	// each one-question query and writes its row (the first per name and type each second, repeats counted on
	// its next row, at most 64 rows a second), except a standard AAAA query for its own name, which gets an empty answer and
	// no row; a message that does not parse, or asks other than one question, gets no reply and no row
	// (internal/egress/proxy/dns_audit.go). A runner that asked for it gets a failed start
	// rather than an agent whose lookups go unanswered and unrecorded.
	if addr := os.Getenv(proxy.DNSListenEnv); addr != "" {
		if err := srv.ListenDNS(ctx, addr); err != nil {
			slog.Error("wardyn-proxy: dns listener", slog.String("addr", addr), slog.Any("err", err))
			os.Exit(1)
		}
	}

	// The runner holds the agent back until the marker appears: it prints only once :3128 is bound, which for
	// a self-lapsing proxy is after its first renew, and for one with a decision sink after that sink's first
	// grant. The log line is printed with it, so it is true when read.
	srv.OnListening(func() {
		// The narrowing socket listens before the ready marker and the boot report go out.
		if liveDenyDir != "" {
			if err := srv.ServeNarrow(ctx, liveDenyDir, base, loadedReport); err != nil {
				slog.Error("wardyn-proxy: narrowing socket failed", slog.Any("err", err))
				os.Exit(1)
			}
		}
		slog.Info("wardyn-proxy: listening",
			slog.String("addr", srv.Addr()),
			slog.String("run_id", cfg.RunID.String()),
		)
		fmt.Fprintln(os.Stdout, proxy.ReadyMarker)
		// An edit the socket already took started a newer report, which the boot report must not cancel.
		srv.StartBootReport(ctx, loadedReport(raw))
	})

	errCh := make(chan error, 1)
	go func() { errCh <- srv.ListenAndServe() }()

	select {
	case err := <-errCh:
		if err != nil {
			slog.Error("wardyn-proxy: serve error", slog.Any("err", err))
			os.Exit(1)
		}
	case <-srv.Lapsed():
		// Terminal (k8s runners): the pod is never restarted, so a lapsed
		// proxy never serves again. Drain the sink for at most 5 s, then fail.
		slog.Error("wardyn-proxy: run egress lapsed; exiting")
		if err := srv.WriteLapseCause(terminationLog); err != nil {
			slog.Warn("wardyn-proxy: writing the lapse cause", slog.Any("err", err))
		}
		shutdownCtx, cancel := context.WithTimeout(context.Background(), lapseDrain)
		_ = srv.Shutdown(shutdownCtx)
		cancel()
		os.Exit(exitLapsed)
	case <-ctx.Done():
		slog.Info("wardyn-proxy: shutdown signal received")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			slog.Error("wardyn-proxy: shutdown error", slog.Any("err", err))
			os.Exit(1)
		}
		slog.Info("wardyn-proxy: stopped cleanly")
	}
}

// exitLapsed is a self-lapsed proxy's exit status; lapseDrain bounds its sink drain.
const (
	exitLapsed = 3
	lapseDrain = 5 * time.Second
)

// terminationLog is the pod's default terminationMessagePath: the k8s runner reads a lapsed
// proxy's cause back from it.
const terminationLog = "/dev/termination-log"

// applyLLMScanSwitch is the per-proxy kill-switch: WARDYN_LLM_SCAN=off forces
// THIS proxy process's outbound content inspection OFF regardless of policy.
// It can only DISABLE (fail-safe direction), never enable beyond what the
// policy authorizes.
// NOTE: this is a per-proxy env read — the docker/k8s runner drivers copy
// it from wardynd's OWN process env into every sidecar they create
// (runner.ProxySidecarEnvKnobs), and compose now forwards it from the
// operator's shell into wardynd's env too (deploy/compose/docker-
// compose.yaml), so setting it once per wardynd instance now reaches
// every sidecar that instance creates; Helm still requires env.WARDYN_LLM_SCAN
// set explicitly in values (R-09).
//
// It returns the process exit code main must use: 0 to carry on, 2 for a value
// that states no intent the switch can honor.
func applyLLMScanSwitch(cfg *proxy.Config, v string) int {
	switch v := strings.ToLower(strings.TrimSpace(v)); v {
	case "off", "0", "false", "no", "disable", "disabled", "none":
		if cfg.Policy.LLMInspection != nil {
			slog.Info("wardyn-proxy: WARDYN_LLM_SCAN kill-switch set — outbound content inspection disabled")
			cfg.Policy.LLMInspection = nil
		}
	case "", "on", "1", "true", "yes", "enable", "enabled":
		// Unset or an explicit "leave as policy" token: the switch only DISABLES,
		// so these are a no-op — inspection stays exactly as the policy authorizes.
	default:
		// A value that is neither a disable token nor an enable token states no
		// intent this kill-switch can honor. Fail loud rather than silently
		// ignore it (the operator may have typo'd "of" and think scanning is off).
		slog.Error("wardyn-proxy: WARDYN_LLM_SCAN has an unrecognized value; want off/0/false/no/disable to disable, or on/1/true/yes to leave as policy",
			slog.String("value", v))
		return 2
	}
	return 0
}

// logBranchNSPosture states the git-broker push branch-namespace posture ONCE
// at boot, and only when it is OFF — the sibling of the WARDYN_LLM_SCAN line
// in main, for the one control in that path that is ON by default. WARN, not
// Info: the kill-switch above disables something the policy had to opt INTO,
// this disables a confinement every brokered run otherwise gets. A garbage
// env value already logs (fail-closed, proxy.BranchNSEnforced); before this,
// the OFF state logged nothing at all, so the only way to tell a confined
// proxy from an opted-out one was `docker inspect` on the sidecar. Per-push
// proof lives in the decision log (rule_source "brokered:git:branch-ns-off").
//
// Extracted from main() as its own seam so the one-shot boot WARN is
// testable without driving the rest of main() (a real listener, os.Exit,
// signal handling).
func logBranchNSPosture(runID uuid.UUID) {
	if !proxy.BranchNSEnforced() {
		slog.Warn("wardyn-proxy: WARDYN_GIT_BROKER_ENFORCE_BRANCH_NS=false — push branch-namespace confinement is OFF for this proxy; a brokered git push may update ANY ref in a granted repo, including the default branch",
			slog.String("run_id", runID.String()))
	}
	// The git_pat lane's scope is the MIRROR of the one above: default OFF, so
	// the state worth a boot line is the state the operator turned ON. Info, not
	// Warn — nothing is weakened here — but stated for the same reason: a
	// confinement that is invisible until a push is refused reads, to whoever
	// gets the 403, like a bug in the forge.
	if proxy.PATBranchNSEnforced() {
		slog.Info("wardyn-proxy: WARDYN_GIT_BROKER_ENFORCE_BRANCH_NS (pat scope) is on — brokered git_pat pushes are confined to this run's branch namespace",
			slog.String("run_id", runID.String()))
	}
}

// cgroupMemoryHeadroom is the fraction of the cgroup ceiling the Go heap may
// target. The remainder covers the non-heap footprint the GC's soft limit does
// not account for at all (thread stacks, the runtime's own mappings) plus the
// slack a soft limit needs to be a BACKPRESSURE signal rather than a cliff.
const cgroupMemoryHeadroom = 0.8

// applyCgroupMemoryLimit points the Go GC's soft memory limit at the sidecar's
// own cgroup ceiling.
//
// The wardyn-proxy sidecar runs under a hard memory cap (256 MiB, with swap
// pinned equal), but nothing ever told the runtime that: with no GOMEMLIMIT the
// GC targets roughly 2x live heap and will happily grow INTO the cgroup limit
// and be OOM-killed rather than collect harder — and killing this sidecar takes
// the run's only network path with it. That matters because outbound content
// inspection buffers a request body and the extractor expands it several times
// over (F074; see scanOverhead in internal/egress/proxy). A soft limit
// makes the GC work harder first, which is the whole point.
//
// Best effort and silent about a miss: an operator-set GOMEMLIMIT wins (the
// runtime has already applied it), and outside a memory-capped cgroup — the
// host-mode and unit-test cases — there is simply nothing to read.
func applyCgroupMemoryLimit() {
	if os.Getenv("GOMEMLIMIT") != "" {
		return
	}
	limit, ok := cgroupMemoryLimitBytes(cgroupMemoryFiles...)
	if !ok {
		return
	}
	soft := int64(float64(limit) * cgroupMemoryHeadroom)
	if soft <= 0 {
		return
	}
	debug.SetMemoryLimit(soft)
	slog.Info("wardyn-proxy: GC soft memory limit set from the cgroup ceiling",
		slog.Int64("cgroup_bytes", limit), slog.Int64("gomemlimit_bytes", soft))
}

// cgroupMemoryFiles are where this process's memory ceiling lives: cgroup v2
// (memory.max), then v1 (memory.limit_in_bytes).
var cgroupMemoryFiles = []string{
	"/sys/fs/cgroup/memory.max",
	"/sys/fs/cgroup/memory/memory.limit_in_bytes",
}

// cgroupMemoryLimitBytes reads the first usable ceiling from paths. "max" —
// and v1's effectively-unlimited sentinel — report no limit.
func cgroupMemoryLimitBytes(paths ...string) (int64, bool) {
	for _, path := range paths {
		b, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		v, perr := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
		// A v1 cgroup with no limit reports a sentinel near maxint; treat
		// anything at or above 1 TiB as "no meaningful cap".
		if perr != nil || v <= 0 || v >= 1<<40 {
			continue
		}
		return v, true
	}
	return 0, false
}

// freeDiskMiB is the space free to an unprivileged writer under path, in MiB.
func freeDiskMiB(path string) (int64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, err
	}
	return int64(st.Bavail) * int64(st.Bsize) >> 20, nil
}

// loadedReport is what this proxy reports once it serves: the hash of the exact config bytes it
// loaded, its version, and the deployment switches set in its environment, applied after the load.
func loadedReport(raw []byte) proxy.LoadedReport {
	switches := map[string]string{}
	for _, k := range []string{"WARDYN_LLM_SCAN", "WARDYN_MODEL_USAGE"} {
		if v, ok := os.LookupEnv(k); ok {
			switches[k] = v
		}
	}
	return proxy.LoadedReport{ConfigSHA256: proxy.ConfigSHA256(raw), ProxyVersion: version.String(), Switches: switches}
}

// errNoConfigSource is loadConfig's answer when no config source is set.
var errNoConfigSource = errors.New("no config source")

// loadConfig loads the config from the file at path, else stdin (configStdinEnv=1), else
// WARDYN_PROXY_CONFIG_JSON, and answers the exact bytes it loaded, which the proxy reports the hash of.
func loadConfig(path string, stdin io.Reader) (*proxy.Config, []byte, error) {
	var (
		raw []byte
		err error
	)
	switch {
	case path != "":
		if raw, err = os.ReadFile(path); err != nil {
			return nil, nil, fmt.Errorf("read config: %w", err) // proxy.LoadConfig's wording
		}
	case os.Getenv(configStdinEnv) == "1":
		// Docker sidecar path: the driver writes the full config (incl. the
		// run's egress policy) to stdin once at start.
		if raw, err = readStdinConfig(stdin, stdinConfigTimeout); err != nil {
			return nil, nil, err
		}
	case os.Getenv("WARDYN_PROXY_CONFIG_JSON") != "":
		// A host-run or hand-started proxy: the whole config in one env var.
		raw = []byte(os.Getenv("WARDYN_PROXY_CONFIG_JSON"))
	default:
		return nil, nil, errNoConfigSource
	}
	cfg, err := proxy.LoadConfigBytes(raw)
	return cfg, raw, err
}
