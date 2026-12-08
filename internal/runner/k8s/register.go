// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k8s

import (
	"errors"
	"os"
	"strings"

	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/cjohnstoniv/wardyn/internal/cliutil"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runner/substrate"
)

// errWarmPoolsRunner refuses warm pools under wardyn-runnerd, which keeps no placeholders, rather than ignoring them.
var errWarmPoolsRunner = errors.New("k8s: refusing to boot: WARDYN_K8S_WARM_POOLS is for wardynd; wardyn-runnerd keeps no placeholders")

// errSPIFFERunner refuses the SPIRE mount under wardyn-runnerd: a remote runner's proxies keep the bearer token only.
var errSPIFFERunner = errors.New("k8s: refusing to boot: WARDYN_K8S_SPIFFE_CSI_DRIVER and WARDYN_K8S_SPIFFE_PROXY_SERVICE_ACCOUNT are for wardynd; a runner's proxies keep the bearer token only")

// buildConfig maps registration Deps to the k8s driver's Config. Extracted to
// a pure function so its Record wiring is testable without a live cluster
// (register_test.go's TestBuildConfig_RecordFollowsDeps pins it): Deps.Record
// — itself derived from the boot recording-store selection, see
// substrate.RecordEnabled and cmd/wardynd's buildRunnerFromFlags — must reach
// Config.Record verbatim. #1113 was exactly this wiring hardcoding
// `Record: true` here regardless of WARDYN_RECORDING_STORE, so an install
// with recording off still wrapped every exec in wardyn-rec and still logged
// a brokered:recording deny for a feature that was switched off.
func buildConfig(d substrate.Deps) Config {
	startTimeout, capacityWait := runner.SandboxStartDeadlines()
	return Config{
		StartTimeout:        startTimeout,
		CapacityWait:        capacityWait,
		Namespaces:          []string{resolveNamespace(os.Getenv("WARDYN_K8S_NAMESPACE"))},
		ProxyImage:          d.ProxyImage,
		ImagePullSecret:     os.Getenv("WARDYN_K8S_IMAGE_PULL_SECRET"),
		SandboxPlacement:    os.Getenv("WARDYN_K8S_SANDBOX_PLACEMENT"),
		ReadNodes:           cliutil.EnvBool("WARDYN_K8S_READ_NODES", false),
		AgentSandbox:        cliutil.EnvBool("WARDYN_K8S_AGENT_SANDBOX", false),
		Record:              d.Record,
		ConfinementRuntimes: d.ConfinementRuntimes,
		// cliutil.EnvBool, not a literal "1" compare (#202): the shared
		// 1/true/yes/on token set, and a garbage value exits 2 at boot
		// instead of silently staying off.
		AllowUnenforcedNetPol: cliutil.EnvBool("WARDYN_K8S_ALLOW_UNENFORCED_NETPOL", false),
		AckAmbientDefaultDeny: cliutil.EnvBool("WARDYN_K8S_ACK_AMBIENT_DEFAULT_DENY", false),

		// Experimental: the SandboxTemplate the agent pod takes its annotations from (agentsandbox_template.go).
		AgentSandboxTemplate: os.Getenv("WARDYN_K8S_AGENT_SANDBOX_TEMPLATE"),
		AgentSandboxKeep:     cliutil.EnvBool("WARDYN_K8S_AGENT_SANDBOX_KEEP", false),
		RunServiceOff:        !cliutil.EnvBool("WARDYN_K8S_RUN_SERVICE", true),
		UserNamespaces:       cliutil.EnvBool("WARDYN_K8S_USER_NAMESPACES", false),
		ReadOnlyRoot:         cliutil.EnvBool("WARDYN_K8S_READONLY_ROOT", false),
		ReadOnlyRootImages:   cliutil.SplitCSV(os.Getenv("WARDYN_K8S_READONLY_ROOT_IMAGES")),
		ReadNamespaceLabels:  cliutil.EnvBool("WARDYN_K8S_READ_NAMESPACE_LABELS", false),
		KernelEnforce:        cliutil.EnvBool("WARDYN_K8S_KERNEL_ENFORCE", false),

		AdoptionNamespaces:   splitAdoptionNamespaces(os.Getenv("WARDYN_K8S_ADOPTION_NAMESPACES")),
		AdoptionPolicyPrefix: os.Getenv("WARDYN_K8S_ADOPTION_POLICY_PREFIX"),
	}
}

// NewRunner builds the driver for wardyn-runnerd (runner mode, design K1 §3.3): the sandbox
// WARDYN_K8S_* knobs through buildConfig, then the runner's own fields from apply. The runs
// namespace is --runs-namespace, so WARDYN_K8S_NAMESPACE is refused rather than ignored.
func NewRunner(d substrate.Deps, apply func(*Config)) (*Driver, error) {
	if os.Getenv("WARDYN_K8S_NAMESPACE") != "" {
		return nil, errors.New("k8s: a runner takes its runs namespace from --runs-namespace; unset WARDYN_K8S_NAMESPACE")
	}
	cfg := buildConfig(d)
	if err := checkAgentSandboxTemplate(cfg); err != nil {
		return nil, err
	}
	if err := checkAgentSandboxKeep(cfg); err != nil {
		return nil, err
	}
	if cfg.AgentSandbox {
		return nil, errAgentSandboxRunner
	}
	if cfg.KernelEnforce {
		return nil, errKernelEnforceRunner
	}
	if os.Getenv("WARDYN_K8S_WARM_POOLS") != "" {
		return nil, errWarmPoolsRunner
	}
	if os.Getenv("WARDYN_K8S_ADOPTION_NAMESPACES") != "" {
		return nil, errAdoptionRunner
	}
	if spiffe, err := spiffeMountFromEnv(); err != nil || spiffe.enabled() {
		return nil, errSPIFFERunner
	}
	apply(&cfg)
	if cfg.RunnerID == "" {
		return nil, errors.New("k8s: runner driver has no runner id")
	}
	return New(cfg)
}

// Self-register the Kubernetes substrate so a blank import (cmd/wardynd under
// `-tags k8s`) makes "k8s" selectable via -runner/WARDYN_RUNNER. Compiled ONLY
// under the k8s tag, so a tagless or -tags docker wardynd fails `-runner k8s`
// closed at registry resolve ("not registered") and carries no k8s-specific
// code — mirrors docker/register.go exactly.
func init() {
	substrate.Register("k8s", func(d substrate.Deps) (substrate.Substrate, error) {
		cfg := buildConfig(d)
		if err := checkAgentSandboxTemplate(cfg); err != nil {
			return nil, err
		}
		if err := checkAgentSandboxKeep(cfg); err != nil {
			return nil, err
		}
		peer, err := controlPlanePeerFromEnv()
		if err != nil {
			return nil, err
		}
		cfg.ControlPlanePeer = peer
		pools, err := parseWarmPools(os.Getenv("WARDYN_K8S_WARM_POOLS"))
		if err != nil {
			return nil, err
		}
		if err := checkWarmPoolClasses(pools, cfg.ConfinementRuntimes); err != nil {
			return nil, err
		}
		cfg.WarmPools = pools
		cfg.WarmPriorityClass = os.Getenv("WARDYN_K8S_WARM_PRIORITY_CLASS")
		spiffe, err := spiffeMountFromEnv()
		if err != nil {
			return nil, err
		}
		cfg.SPIFFE = spiffe
		s, err := New(cfg)
		if err != nil {
			return nil, err
		}
		return served(s), nil // avoid the typed-nil interface trap
	})
}

// errControlPlanePeerEnv refuses a half-set or malformed control-plane peer at boot.
var errControlPlanePeerEnv = errors.New("k8s: WARDYN_K8S_CONTROL_PLANE_NAMESPACE and WARDYN_K8S_CONTROL_PLANE_POD_LABELS are set together or not at all, and each label is key=value")

// controlPlanePeerFromEnv reads wardynd's own pods, the one peer a No network run's proxy pod may reach
// (WARDYN_K8S_CONTROL_PLANE_NAMESPACE, and WARDYN_K8S_CONTROL_PLANE_POD_LABELS as k=v,k=v). Neither set
// is nil: a No network create is then refused. A runner does not read them (its peer is RunnerdPeer).
func controlPlanePeerFromEnv() (*ControlPlanePeer, error) {
	ns, raw := os.Getenv("WARDYN_K8S_CONTROL_PLANE_NAMESPACE"), os.Getenv("WARDYN_K8S_CONTROL_PLANE_POD_LABELS")
	if ns == "" && raw == "" {
		return nil, nil
	}
	if ns == "" || raw == "" {
		return nil, errControlPlanePeerEnv
	}
	labels := map[string]string{}
	for _, kv := range strings.Split(raw, ",") {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || len(validation.IsQualifiedName(k)) > 0 || len(validation.IsValidLabelValue(v)) > 0 {
			return nil, errControlPlanePeerEnv
		}
		labels[k] = v
	}
	return &ControlPlanePeer{Namespace: ns, PodLabels: labels}, nil
}

// errSPIFFEMountEnv refuses a half-set SPIRE mount at boot.
var errSPIFFEMountEnv = errors.New("k8s: WARDYN_K8S_SPIFFE_CSI_DRIVER and WARDYN_K8S_SPIFFE_PROXY_SERVICE_ACCOUNT are set together or not at all")

// spiffeMountFromEnv reads the proxy pods' SPIRE Workload API mount. Neither set is the zero mount; one alone
// refuses boot, since a proxy with the socket but on the default account, or on the account with no socket,
// matches no run entry.
func spiffeMountFromEnv() (SPIFFEMount, error) {
	m := SPIFFEMount{
		CSIDriver:           os.Getenv("WARDYN_K8S_SPIFFE_CSI_DRIVER"),
		ProxyServiceAccount: os.Getenv("WARDYN_K8S_SPIFFE_PROXY_SERVICE_ACCOUNT"),
	}
	if (m.CSIDriver == "") != (m.ProxyServiceAccount == "") {
		return SPIFFEMount{}, errSPIFFEMountEnv
	}
	return m, nil
}
