// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/runneridentity"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
)

type runnerRuntime struct {
	hooks runnerwire.RunnerHooks
	run   func(context.Context) error
	close func() error
	// onLatch, when set, takes the connection's RequireFresh once the client exists: the offline manager calls it
	// when wardyn-runnerd contain latches a run while connected (offline.Manager.SetOnLatch).
	onLatch func(func())
}

type runnerHooksBuilder func(context.Context, runneridentity.Identity, string, serveOptions) (runnerRuntime, error)

type serveOptions struct {
	proxyImage, relayListen, relayHostTarget, network, recording string
	// trustedCAFile is --trusted-ca-file; trustedCA is the bundle validated at startup, and
	// trustedCAPath the file it was written to for sandboxes to mount (trustedCAAtStartup).
	trustedCAFile, trustedCA, trustedCAPath string
	// orgCAFile is --org-ca-file: extra roots for runnerd's own connection to the organisation only. It is
	// read by serve and register, and never reaches a sandbox or a run's proxy.
	orgCAFile string
	// proxyImagePinned is whether proxyImage was named on purpose (proxyImagePinned), so the
	// organisation's answer at connect does not replace it.
	proxyImagePinned bool
	// proxyImageMirror is the repository an unpinned proxy image is pulled from, at the tag the organisation names.
	proxyImageMirror string
	// upstreamProxy is --upstream-proxy: this runner's own corporate upstream proxy URL, validated at
	// startup and handed to every run's proxy. It is never sent to the organisation.
	upstreamProxy string
	// substrate is --substrate: docker (default) or k8s. The rest are k8s only (design K1 §3.3).
	substrate, relayService, arch string
	maxPodLifetime                time.Duration
	// runsNamespaces is --runs-namespace, repeatable: the namespaces runs are placed in, the first being
	// the default (design T5 §2.7).
	runsNamespaces []string
	// folderRoots is --folder-root: the folders a --substrate folders runner shares (default: home).
	folderRoots []string
	// localAttach is --local-attach, the runner's own ceiling on local attach; orgURL is --org, which
	// the local attach pointer file names.
	localAttach, orgURL string
	// offline is what the next connect reports about why this runner could not connect or start.
	offline *offlineLog
	// driveRoots is drive_root (--drive-root, the DriveRoot managed preference, WARDYN_DRIVE_ROOT or
	// runnerd.json): the folders a drive bound to this runner may mount from (none by default, so no drive
	// mounts here until its owner allows one).
	driveRoots []string
	// localModelPorts is --local-model-port (parseLocalModelPorts): the laptop local model ports the person allows.
	localModelPorts string
	// macOSVM is the macos_vm setting: macOS VM sandboxes on a Mac (off by default).
	macOSVM bool
	// macOSVMSettings are the macOS VM settings as resolved from the file serve was given (--config), the
	// profile and the rest.
	macOSVMSettings macOSVMSettings
}

func (o serveOptions) recordingEnabled() (bool, error) {
	switch o.recording {
	case "pg", "fs":
		return true, nil
	case "off":
		return false, nil
	default:
		return false, errors.New("runner recording mode must be pg, fs or off")
	}
}

// localAttachEnabled is --local-attach: on lets the organisation turn local attach on, off withdraws
// the capability and the socket whatever the organisation says. Unset is the flag's default, on.
func (o serveOptions) localAttachEnabled() (bool, error) {
	switch o.localAttach {
	case "on", "":
		return true, nil
	case "off":
		return false, nil
	default:
		return false, errors.New("runner local attach must be on or off")
	}
}

func newServeCommand(build runnerHooksBuilder) *cobra.Command {
	var org, stateDir, configPath, logFile string
	var opts serveOptions
	cmd := &cobra.Command{Use: "serve", Short: "Connect this registered runner to its organisation", Args: cobra.NoArgs}
	cmd.RunE = func(cmd *cobra.Command, _ []string) (retErr error) {
		restoreLog, err := logToFile(logFile)
		if err != nil {
			return err
		}
		defer restoreLog()
		cfg, err := serveConfig(cmd, configPath)
		if err != nil {
			return err
		}
		cfg.applyTo(&org, &stateDir, &opts)
		if err := cfg.checkDriveRoots(opts.substrate); err != nil {
			return err
		}
		if org == "" {
			return errors.New(`required flag(s) "org" not set`)
		}
		// The Docker client reads DOCKER_HOST itself. A setting from the profile, the environment or the file
		// is handed to it here; with none, the engine is the one the docker CLI's context names.
		if h := cfg.get("docker_host"); h != "" {
			if err := os.Setenv("DOCKER_HOST", h); err != nil {
				return err
			}
		} else if err := followDockerContext(); err != nil {
			return err
		}
		if err := cfg.exportFileProxy(); err != nil {
			return err
		}
		if stateDir == "" {
			stateDir, err = runneridentity.DefaultDir()
			if err != nil {
				return err
			}
		}
		// A Docker runner reports its engine's arch, so --arch's environment twin counts as set too.
		changed := func(f string) bool { return cmd.Flags().Changed(f) || f == "arch" && opts.arch != "" }
		if err := checkSubstrateFlags(opts.substrate, changed); err != nil {
			return err
		}
		stateDir, err = filepath.Abs(stateDir)
		if err != nil {
			return err
		}
		// Validate the persisted key, mode and organisation binding before a
		// builder can contact Docker or any network endpoint.
		identity, err := runneridentity.Load(stateDir, org)
		if err != nil {
			return err
		}
		// Two serves on one identity would fight over its connection; a second one stops here.
		unlock, err := lockSingleInstance(stateDir)
		if err != nil {
			return err
		}
		defer unlock()
		opts.offline = newOfflineLog(stateDir, urlSecrets(opts.upstreamProxy))
		// The status file from here, so a refusal at start is on record in it before serve exits.
		status := newStatusWriter(stateDir)
		defer status.stopped()
		opts.offline.reportTo(status)
		// From here a refusal is this serve's to record: the lock is held, so status.json is no other serve's.
		refuse := func(err error) error { opts.offline.startFailed(err); return err }
		opts.settleProxyImage(identity.ProxyImage, cfg)
		if err := trustedCAAtStartup(cmd.Context(), &opts, stateDir); err != nil {
			return refuse(err)
		}
		// The org-only roots stay in this function: opts goes to the runtime that builds the sandboxes' trust.
		orgCA, orgCAs, err := loadOrgCA(opts.orgCAFile)
		if err != nil {
			return refuse(err)
		}
		if orgCA != "" {
			slog.InfoContext(cmd.Context(), "organisation-only CA trust configured", "file", opts.orgCAFile, "cert_count", orgCAs)
		}
		if err := proxy.ValidUpstreamProxyURL(opts.upstreamProxy); err != nil {
			return refuse(fmt.Errorf("--upstream-proxy / WARDYN_UPSTREAM_PROXY / runnerd.json upstream_proxy (%s): %w (the URL is not repeated here: it may hold a credential)", cfg.field("upstream_proxy").Source, err))
		}
		opts.orgURL = org
		if build == nil {
			return refuse(errors.New("runner execution and durable offline handlers are unavailable"))
		}
		runtime, err := build(cmd.Context(), identity, stateDir, opts)
		if err != nil {
			return refuse(err)
		}
		runtime.hooks.ConnectFailed = opts.offline.connectFailed
		if runtime.close != nil {
			defer func() { retErr = errors.Join(retErr, runtime.close()) }()
		}
		if runtime.run == nil || runtime.close == nil {
			return refuse(errors.New("runner containment runtime is unavailable"))
		}
		httpClient, err := orgHTTPClient(opts.trustedCA + orgCA)
		if err != nil {
			return refuse(err)
		}
		client, err := runnerwire.NewClient(runnerwire.ClientConfig{OrgURL: org, RunnerID: identity.RunnerID.String(), PrivateKey: identity.PrivateKey, Hooks: runtime.hooks, HTTPClient: httpClient, LinkChanged: status.linkChanged})
		if err != nil {
			return refuse(err)
		}
		if runtime.onLatch != nil {
			runtime.onLatch(client.RequireFresh)
		}
		slog.InfoContext(cmd.Context(), "runner's connection to the organisation", "route", runnerwire.OrgRoute(org, identity.RunnerID.String()))
		return runRunnerServices(cmd.Context(), client.Run, runtime.run)
	}
	cmd.Flags().StringVar(&org, "org", "", "organisation public HTTPS URL used at registration (default: the OrgURL managed preference, else org_url in runnerd.json)")
	cmd.Flags().StringVar(&configPath, "config", "", "the runner's settings file (default: <user configuration directory>/wardyn/runnerd.json, which may be absent); the file never holds a credential")
	cmd.Flags().StringVar(&logFile, "log-file", "", "write the log to this file, not stderr, rotated at 10 MiB with 3 older files kept (the LaunchAgent sets it: launchd cannot rotate its own)")
	cmd.Flags().StringVar(&stateDir, "state-dir", "", "private runner state directory (defaults to the user configuration directory)")
	cmd.Flags().StringVar(&opts.proxyImage, "proxy-image", "", "Wardyn proxy image matching this daemon version (defaults to the image the organisation named at registration, else the release image on a release build)")
	cmd.Flags().StringVar(&opts.relayListen, "relay-listen", "", "address the run relay listens on: loopback, the native Docker bridge's gateway or Rancher Desktop's veth-rd-wsl address (found by a probe container when left out)")
	cmd.Flags().StringVar(&opts.relayHostTarget, "relay-host-target", "", "what a run's proxy reaches the relay at: host-gateway or an IP address (found by a probe container when left out)")
	cmd.Flags().StringVar(&opts.network, "internal-network", "", "Docker bridge for proxy sidecars (created when missing; default wardyn-internal)")
	cmd.Flags().StringVar(&opts.trustedCAFile, "trusted-ca-file", "", "PEM bundle of extra roots (e.g. a TLS-inspecting corporate proxy's CA) that runnerd's own org session and every run's proxy and sandbox trust "+
		"beside the system roots; 64 KiB at most. SSL_CERT_FILE and SSL_CERT_DIR are not read. Read at startup only")
	cmd.Flags().StringVar(&opts.orgCAFile, "org-ca-file", "", "PEM file of extra roots that runnerd's own connection to the organisation trusts beside the system roots, and nothing else: no run's proxy or sandbox gets them. "+
		"It must not be writable by group or others and must be owned by you or root. Read at startup only (environment WARDYN_ORG_CA_FILE, or runnerd.json org_ca_file)")
	cmd.Flags().StringVar(&opts.upstreamProxy, "upstream-proxy", "", "this runner's own corporate upstream proxy, http://[user:pass@]host[:port], that every run's proxy chains its egress through; "+
		"never sent to the organisation. Prefer the WARDYN_UPSTREAM_PROXY environment variable when it holds a credential (it is read after the flags are parsed, so --help never shows it). Read at startup only")
	cmd.Flags().StringVar(&opts.recording, "recording-store", "", "organisation recording mode: pg, fs or off (off disables local capture; default pg)")
	cmd.Flags().StringVar(&opts.localAttach, "local-attach", "on", "on lets a person's CLI on this computer attach to its runs over a per-user socket when the organisation allows it; off never opens the socket")
	cmd.Flags().StringVar(&opts.substrate, "substrate", "docker", "where runs execute: docker (this host's engine) or k8s (a runs namespace of the cluster runnerd runs in); "+
		"folders runs nothing and only shares folders on this computer with runs elsewhere (default: substrate in runnerd.json, else docker)")
	cmd.Flags().StringArrayVar(&opts.folderRoots, "folder-root", nil, "folders: a folder this runner may share, with everything under it (repeatable; default: your home folder)")
	cmd.Flags().StringVar(&opts.localModelPorts, "local-model-port", "", "docker: the port, or comma-separated ports, of a model server on this computer that runs here may use when the organisation allows it, "+
		"such as 11434; default: none, so no run here uses this computer's model server")
	cmd.Flags().StringArrayVar(&opts.driveRoots, "drive-root", nil, "docker: a folder a drive or a workspace folder bound to this runner may mount from, with everything under it "+
		"(repeatable; default: the DriveRoot managed preference, else WARDYN_DRIVE_ROOT, a list separated by the path-list separator, else drive_root in runnerd.json, else none, so neither mounts here)")
	cmd.Flags().StringArrayVar(&opts.runsNamespaces, "runs-namespace", nil, "k8s: a dedicated namespace runs are created in, never runnerd's own (repeatable; the first is where a run that names none goes)")
	cmd.Flags().StringVar(&opts.relayService, "relay-service", "", "k8s: the relay Service's DNS name (<name>.<namespace>.svc.<cluster domain>), which must resolve to exactly one ClusterIP")
	cmd.Flags().StringVar(&opts.arch, "arch", os.Getenv(archEnv), "k8s, required: the sandbox node architecture, amd64 or arm64, pinned as every run pod's kubernetes.io/arch node selector")
	cmd.Flags().DurationVar(&opts.maxPodLifetime, "max-pod-lifetime", 0, "k8s: the most any run pod may live (activeDeadlineSeconds), e.g. 24h")
	return cmd
}

// settleProxyImage decides serve's proxy image. A pinned image (the flag, whose default is the
// environment) outranks everything. Otherwise the organisation's answer at each connect wins; until the
// first connect, the image it named at registration (identityImage), else this binary's release image,
// else an unmarked image an earlier setup left.
func (o *serveOptions) settleProxyImage(identityImage string, cfg runnerConfig) {
	o.proxyImagePinned = proxyImagePinned(o.proxyImage, identityImage, proxyImageGiven(cfg), os.Getenv)
	if !o.proxyImagePinned {
		o.proxyImage = mirrorProxyImage(o.proxyImageMirror, cmp.Or(identityImage, releaseProxyImage(), o.proxyImage))
	} else {
		warnPinnedProxyImageSkew(o.proxyImage, buildVersion())
	}
	warnUnprovenProxyImage(o.proxyImage)
}

// serveConfig resolves every setting for serve: the flags the command line gave, the managed preferences,
// the environment, then runnerd.json. Read here, not when the command is built, so only serve pays for it.
func serveConfig(cmd *cobra.Command, configPath string) (runnerConfig, error) {
	return effectiveRunnerConfigWith(configPath, changedFlags(cmd), changedFlagLists(cmd))
}

// changedFlagLists is changedFlags for a repeatable flag; a flag cmd lacks, or left alone, is not given.
func changedFlagLists(cmd *cobra.Command) func(string) ([]string, bool) {
	return func(name string) ([]string, bool) {
		// The slice itself: GetStringArray reads a lone empty value back as no value at all.
		f := cmd.Flags().Lookup(name)
		if f == nil || !f.Changed {
			return nil, false
		}
		sv, ok := f.Value.(pflag.SliceValue)
		if !ok {
			return nil, false
		}
		return sv.GetSlice(), true
	}
}

// changedFlags reads a string flag the person gave on cmd's command line; a flag cmd lacks, or left alone, is not given.
func changedFlags(cmd *cobra.Command) func(string) (string, bool) {
	return func(name string) (string, bool) {
		v, err := cmd.Flags().GetString(name)
		return v, err == nil && cmd.Flags().Changed(name)
	}
}

// exportFileProxy hands the proxy settings runnerd.json holds to the process environment.
// http.ProxyFromEnvironment reads the variable once, at the first connection.
func (c runnerConfig) exportFileProxy() error {
	for _, v := range [][2]string{{"runner_proxy", "HTTPS_PROXY"}, {"runner_no_proxy", "NO_PROXY"}} {
		if f := c.field(v[0]); strings.HasPrefix(f.Source, sourceFile) {
			if err := os.Setenv(v[1], f.Value); err != nil {
				return err
			}
		}
	}
	return nil
}

// applyTo copies the effective settings into serve's own variables.
func (c runnerConfig) applyTo(org, stateDir *string, o *serveOptions) {
	*org, *stateDir = c.get("org_url"), c.get("state_dir")
	o.proxyImage, o.proxyImageMirror = c.get("proxy_image"), c.get("proxy_image_mirror")
	o.relayListen, o.relayHostTarget, o.network = c.get("relay_listen"), c.get("relay_host_target"), c.get("internal_network")
	o.trustedCAFile, o.upstreamProxy, o.recording = c.get("trusted_ca_file"), c.get("upstream_proxy"), c.get("recording_store")
	o.orgCAFile, o.localModelPorts = c.get("org_ca_file"), c.get("local_model_port")
	o.macOSVM = macOSVMOn(c.get("macos_vm"))
	o.macOSVMSettings = c.macOSVMSettings()
	o.driveRoots = c.field("drive_root").List
	o.substrate = c.get("substrate")
}
