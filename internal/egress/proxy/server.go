// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

// The sidecar PROCESS: wiring a Proxy from a validated Config, serving it, and
// shutting it down cleanly. A real seam from proxy.go, not a size dodge:
// everything here is lifecycle — construction, listen, shutdown — while
// proxy.go is the request path itself.

import (
	"cmp"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/contentscan"
	"github.com/cjohnstoniv/wardyn/internal/hoptls"
	"github.com/cjohnstoniv/wardyn/internal/identity/svidsource"
)

// Server bundles a Proxy with its http.Server and async decision sink for
// lifecycle management.
type Server struct {
	proxy *Proxy
	http  *http.Server
	sink  *decisionSink
	// runCert is the SPIRE source behind the control-plane client certificate (control_mtls.go), nil
	// unless the config names a peer ID. Shutdown closes it.
	runCert io.Closer
	// renewStop stops the run-token renewer started by NewServer; renewStopped
	// closes once it has exited. Both set ONCE in NewServer (never from
	// ListenAndServe): production runs ListenAndServe in one goroutine and
	// calls Shutdown from another, so writing at serve time would race the
	// read in Shutdown. Nil when no renewer was started.
	renewStop    context.CancelFunc
	renewStopped chan struct{}
	// guestStop ends the in-guest sensor's silence watch (guest_sensor.go); nil without one.
	guestStop func()
	// maskKey is a ViaOrgEngine's own procRegistry key, evicted at Shutdown; uuid.Nil for a sidecar.
	maskKey uuid.UUID
	// allowedPeers is Config.AllowedPeers.
	allowedPeers []netip.Prefix
	// signinListen is Config.SigninListen: the person's sign-in lane, "" = none.
	signinListen string
	// vm is Config.VM: open the relay's listener (vmnetListen).
	vm bool
	// mcpRelay is an MCP sandbox proxy's relay listener (mcp_relay_inbound.go); nil for any other proxy.
	mcpRelay *http.Server
	// onListening, when set, runs once the main listener is bound (see OnListening).
	onListening func()
	// bound is the main listener's address, set just before onListening runs (see BoundAddr).
	bound net.Addr
	// stopped closes when the HTTP server is shut down, whenever ListenAndServe gets to look.
	stopped chan struct{}
	// live holds what a live egress edit needs: the client connections to drop and the report loop to replace.
	live liveState
}

// NewServer wires a Proxy from a validated Config and dependencies. It mints
// injection credentials once (fail-closed on error) before returning.
func NewServer(ctx context.Context, cfg *Config, client *http.Client, stdout io.Writer) (*Server, error) {
	return newServer(ctx, cfg, client, stdout, serverHooks{})
}

// serverHooks are what a ViaOrgEngine changes about a Server: no token renewer
// (engine), and for tests a dialer and resolver in place of the network.
type serverHooks struct {
	dial func(ctx context.Context, network, addr string) (net.Conn, error)
	// dialBudget is dial's overall budget for one host's addresses (Proxy.dialBudget); 0 is unknown.
	dialBudget time.Duration
	res        resolver
	engine     bool
	maskKey    uuid.UUID // where this server's secrets are filed (procMaskFor)
	// lapseClock and lapseTune replace the self-lapse clock and renew cadence
	// in tests; zero values are CLOCK_BOOTTIME and the design's cadence.
	lapseClock bootClock
	lapseTune  *lapseRenewTuning
}

// clock is the boot clock the gates read: the hook's in tests, CLOCK_BOOTTIME otherwise.
func (h serverHooks) clock() bootClock {
	if h.lapseClock != nil {
		return h.lapseClock
	}
	return sysBootClock{}
}

// start finishes a Server: a sidecar starts its token renewer; a ViaOrgEngine
// starts none, and its brokered mints and approval polls ride the caller's
// client too: it is the organisation, and never dials itself.
func (h serverHooks) start(out *Server, p *Proxy, ts *tokenSource, cfg *Config, client *http.Client) {
	if h.dial != nil {
		p.dial = h.dial // every transport dials through p.dial at call time
		p.dialBudget = h.dialBudget
	}
	if h.res != nil {
		p.res = h.res
	}
	p.maskKey, out.maskKey = h.maskKey, h.maskKey
	if h.engine {
		p.engine = true
		p.exactSlots = make(chan struct{}, 4) // an engine's exact cap is set here: start runs inside newServer, before anything is served
		p.localClient = client
		return
	}
	tune := defaultLapseRenewTuning()
	if h.lapseTune != nil {
		tune = *h.lapseTune
	}
	startRunTokenRenewer(out, p, ts, cfg, client, tune, h.clock())
}

// egressTLSConfig is the egress trust set: the system roots plus pemBundle, nil (the default roots) when
// pemBundle is empty.
func egressTLSConfig(pemBundle string) (*tls.Config, error) {
	if pemBundle == "" {
		return nil, nil
	}
	pool, err := hoptls.SystemPoolWith([]byte(pemBundle))
	if err != nil {
		return nil, fmt.Errorf("trusted ca: no valid PEM certificates in trusted_ca_pem")
	}
	return &tls.Config{RootCAs: pool, MinVersion: hoptls.MinClientTLSVersion}, nil
}

// controlPlaneClient returns the client every control-plane caller rides.
//
// SECURITY: the four control-plane clients below (sink, injector, approval
// client, token renewer) all ride THIS client. A caller-supplied client
// with no Transport rides http.DefaultTransport, which would ride
// ProxyFromEnvironment instead of nil-ing Proxy out. With HTTP(S)_PROXY
// visible to the sidecar, the run token, approvals, decisions and MINTED
// CREDENTIAL VALUES would transit the corporate proxy and skip
// resolveTrustedURL's pin.
//
// So the transport is owned UNCONDITIONALLY and Proxy is cleared
// explicitly: Transport.Clone() PRESERVES the proxy function, so this
// can't skip the clearing. A nil client is built here, never left to a
// callee's fallback.
func controlPlaneClient(client *http.Client, cpTLS *tls.Config) *http.Client {
	if client == nil {
		client = &http.Client{Timeout: controlPlaneCallTimeout}
	}
	if client.Transport == nil {
		tr := http.DefaultTransport.(*http.Transport).Clone()
		tr.Proxy = nil
		// A COPY, not the shared pointer: this transport has HTTP/2 enabled,
		// and enabling it prepends "h2" to the config's own NextProtos on
		// first use — a shared config made the egress transport offer h2 (#359).
		tr.TLSClientConfig = cpTLS.Clone()
		c := *client
		c.Transport = tr
		client = &c
	}
	return client
}

// controlPlaneTLS is the control-plane hop's TLS config, pinned to wardynd's internal CA, then the SPIRE
// source of its client certificate when the config names a peer ID (withRunCertificate), in that order.
func controlPlaneTLS(ctx context.Context, cfg *Config) (*tls.Config, io.Closer, error) {
	cpTLS, err := hoptls.ClientConfig(cfg.ControlPlaneCAPEM)
	if err != nil {
		return nil, nil, err
	}
	runCert, err := withRunCertificate(ctx, cpTLS, cfg.ControlPlanePeerID, svidsource.Open)
	if err != nil {
		return nil, nil, err
	}
	return cpTLS, runCert, nil
}

// ErrUpstreamProxyHostRefused marks a server build refused because its upstream proxy's host is written in a
// spelling the proxy refuses in every request. It is permanent: no retry builds the server until the URL is
// rewritten. The error's own text is the host's refusal, which names the host and never the URL's user info.
var ErrUpstreamProxyHostRefused = errors.New("the upstream proxy's host is written in a spelling the proxy refuses")

// upstreamHostRefusal keeps the host's refusal text and is ErrUpstreamProxyHostRefused to errors.Is.
type upstreamHostRefusal struct{ error }

func (upstreamHostRefusal) Is(target error) bool { return target == ErrUpstreamProxyHostRefused }

// upstreamProxyFor parses and validates the upstream/parent corp proxy
// (optional) and registers any embedded credential in the mask registry so it
// can never leak into a decision log or stdout. The credential is held
// proxy-memory-only.
func upstreamProxyFor(ctx context.Context, cfg *Config, maskKey uuid.UUID) (*upstreamProxy, error) {
	up, err := parseUpstreamProxy(cfg.UpstreamProxyURL)
	if err != nil {
		return nil, err
	}
	if up != nil {
		// Config load holds this host to the spelling rule; this is the backstop for a Config whose URL was
		// set after its load, as the via_org engine's is: the hop is dialed with no step 0 of its own.
		if err := ValidConfigHost(up.host); err != nil {
			return nil, upstreamHostRefusal{err}
		}
		for _, v := range up.maskValues() {
			procMaskFor(maskKey, v)
		}
		// A run with no network dials nothing (literalIPGuard, noNetworkDial), so it has no upstream hop: no
		// relaxation for newProxy to record and no route to keep. The URL can still arrive, from a Docker runner
		// that adds its own upstream proxy to every run or from an older server; its credential is masked above,
		// so this return stays below the mask loop.
		if cfg.NoNetwork {
			slog.InfoContext(ctx, "wardyn-proxy: upstream proxy not used: this run has no network")
			return nil, nil
		}
		slog.InfoContext(ctx, "wardyn-proxy: chaining egress through upstream proxy (private-IP guard relaxed for this hop; control-plane bypasses it)",
			slog.String("upstream_addr", up.addr))
		// Say LOUDLY and EXHAUSTIVELY what is NOT chained: the deployment's
		// log must name the bypass entries themselves, not just a count. Also
		// state what it does NOT do, because "bypass" reads like "exempt" and
		// isn't: a bypassed dial still runs the private-IP guard and needs
		// its policy allow.
		if noProxy := compileNoProxy(cfg.UpstreamProxyNoProxy); len(noProxy) > 0 {
			slog.InfoContext(ctx, "wardyn-proxy: upstream proxy BYPASSED for declared destinations — dialed directly "+
				"(still SSRF-guarded: a private address needs a site-config internal_hosts declaration; still policy-gated)",
				slog.Any("bypass", noProxyStrings(noProxy)))
		}
	}
	return up, nil
}

//nolint:funlen // one linear boot: compile the config and wire each of its fields into Options; splitting it would scatter the wiring
func newServer(ctx context.Context, cfg *Config, client *http.Client, stdout io.Writer, hooks serverHooks) (*Server, error) {
	pol := CompilePolicy(cfg.Policy)
	pol.live.set(cfg.LiveDenies)
	evaluator, err := evaluatorFor(os.Getenv(PolicyEvaluatorEnv), pol, cfg.Policy)
	if err != nil {
		return nil, fmt.Errorf("policy evaluator: %w", err)
	}
	// Beside the compile, not inside it: CompilePolicy is a pure function with
	// several callers, and this is a once-per-boot report about the policy
	// this sidecar was actually dispatched.
	warnDeadDomainEntries(ctx, cfg.Policy)

	// Captured ONCE here (never per-request): the internal-host lift's
	// own-subnet/control-plane exclusion needs both before any request is
	// served. net.InterfaceAddrs() already sees the control-plane network at
	// this point, since NetworkConnect precedes ContainerStart on the docker
	// driver. An MCP sandbox's proxy relies on the same order for its relay
	// link: the docker runner connects that network to the created, unstarted
	// container, so the relay subnet is in this snapshot too.
	//
	// A lookup failure for either is non-fatal but NOT free: the exclusion is
	// a CLAMP on the lift, so an empty clamp would widen it instead of
	// narrowing it. The failure is carried into the Proxy as
	// ExclusionUnknown, which makes the clamp refuse every lift/trust instead.
	localSubnets, subnetsOK := localInterfaceSubnets()
	cpIPs, cpOK := resolveControlPlaneIPs(cfg.ControlPlaneURL)
	exclusionUnknown := !subnetsOK || !cpOK
	if exclusionUnknown {
		slog.WarnContext(ctx, "wardyn-proxy: own-subnet/control-plane exclusion unavailable; the internal-host lift and the exact-literal-IP redirect trust are refused for every address",
			slog.Bool("interface_subnets_ok", subnetsOK),
			slog.Bool("control_plane_resolved", cpOK))
	}

	// ONE live token for the whole sidecar: the config's run token is the
	// seed, and the renewer (started by ListenAndServe) rotates it in place
	// before its short TTL lapses. Every control-plane caller below shares
	// this source, so a renew reaches all of them at once.
	ts := newTokenSource(cfg.RunToken)

	// SECURITY: two TLS trust sets, never merged and never shared. The
	// corporate CA pool (system roots plus WARDYN_TRUSTED_CA_FILE) is for
	// EGRESS only: a TLS-inspecting middlebox sits between this sidecar and
	// the internet, not between it and wardynd. Control-plane calls trust
	// wardynd's internal CA and nothing else — an empty pin fails every
	// handshake rather than falling back to the system roots.
	tlsCfg, err := egressTLSConfig(cfg.TrustedCAPEM)
	if err != nil {
		return nil, err
	}
	cpTLS, runCert, err := controlPlaneTLS(ctx, cfg)
	if err != nil {
		return nil, err
	}
	started := false
	defer closeUnlessStarted(runCert, &started)
	client = controlPlaneClient(client, cpTLS)

	sink, err := configuredDecisionSink(cfg, ts, client, stdout)
	if err != nil {
		return nil, err
	}

	inj, err := buildInjectorFor(ctx, hooks.maskKey, hooks.engine, cfg.ControlPlaneURL, ts, pol, cfg.Injection, client)
	if err != nil {
		_ = sink.close(context.Background())
		return nil, fmt.Errorf("build injector: %w", err)
	}
	inj.setLLMHeaders(cfg.LLMHeaders)
	if err := inj.buildSecretHeaders(ctx, pol, cfg.LLMSecretHeaders); err != nil {
		_ = sink.close(context.Background())
		return nil, fmt.Errorf("build injector: %w", err)
	}

	scanner, deferred, err := buildScanners(ctx, cfg, hooks.maskKey)
	if err != nil {
		_ = sink.close(context.Background())
		return nil, err
	}
	// TLS-MITM CA: build whenever the per-run PEMs are provided. MITM serves
	// TWO purposes — content inspection (scanner) AND subscription credential
	// injection (which must terminate TLS to swap the Authorization header
	// for the live host token). Dispatch only delivers the PEMs when one of
	// those is wanted, so their presence is the authoritative signal. With a
	// nil scanner the terminated tunnel is forward+inject only.
	var ca *certAuthority
	if cfg.MITMCACertPEM != "" && cfg.MITMCAKeyPEM != "" {
		ca, err = newCertAuthority([]byte(cfg.MITMCACertPEM), []byte(cfg.MITMCAKeyPEM))
		if err != nil {
			_ = sink.close(context.Background())
			return nil, fmt.Errorf("build mitm CA: %w", err)
		}
		slog.InfoContext(ctx, "wardyn-proxy: TLS-MITM enabled (content inspection and/or subscription credential injection)")
	}

	up, err := upstreamProxyFor(ctx, cfg, hooks.maskKey)
	if err != nil {
		_ = sink.close(context.Background())
		return nil, fmt.Errorf("upstream proxy: %w", err)
	}

	ap := newApprovalClient(cfg.ControlPlaneURL, ts, cfg.RunID, client)
	// 0/absent for either knob keeps configureHold's built-in defaults (30s / 16).
	ap.configureHold(cfg.Policy.FirstUseApproval.Normalize(), time.Duration(cfg.Policy.FirstUseHoldSeconds)*time.Second, cfg.Policy.MaxHolds)

	// Corporate CA trust (WARDYN_TRUSTED_CA_FILE): additive to the system
	// roots for THIS sidecar's egress TLS. Each transport that may EDIT it
	// (anything with HTTP/2 enabled) takes its own copy first. Nil (unset)
	// leaves it nil (system roots, ServerName from URL).
	// applyDefaultsAndValidate already fail-fast-checked this PEM at
	// config-load time; this is the live proxy's own parse.
	p := newProxy(Options{
		RunID:                cfg.RunID,
		Policy:               pol,
		Evaluator:            evaluator,
		Approval:             ap,
		Injector:             inj,
		Sink:                 sink,
		Scanner:              scanner,
		CA:                   ca,
		MITMHosts:            cfg.MITMHosts,
		MITMLLM:              cfg.MITMLLM,
		GitGrants:            cfg.GitGrants,
		GitReadRefs:          cfg.GitReadRefs,
		GitPushWithheld:      cfg.GitPushWithheld,
		PATGrants:            cfg.PATGrants,
		BrokeredPATGrantIDs:  cfg.BrokeredPATGrantIDs,
		ADOGrants:            newADOGrantsByHost(cfg.ADOGrant),
		AzureGates:           cfg.AzureGates,
		GitHubAPI:            cfg.GitHubAPI,
		AzureARM:             cfg.AzureARM,
		AzureLoginTenant:     cfg.ADOGrant.CLITenant(),
		AWSSigV4:             cfg.AWSSigV4,
		KubeAPI:              cfg.KubeAPI,
		ControlPlaneURL:      cfg.ControlPlaneURL,
		RunToken:             ts,
		Upstream:             up,
		UpstreamNoProxy:      cfg.UpstreamProxyNoProxy,
		TLSClientConfig:      tlsCfg,
		ControlTLS:           cpTLS,
		InternalHosts:        cfg.InternalHosts,
		LLMUpstreams:         cfg.LLMUpstreams,
		LLMChannelHosts:      cfg.LLMChannelHosts,
		AliasOrigins:         compileAliasOrigins(cfg.Injection, cfg.AliasOrigins),
		LLMUnavailableDetail: cfg.LLMUnavailableDetail,
		LocalModels:          cfg.LocalModels,
		GatewayIdentity:      cfg.GatewayIdentity,
		RunnerLocalModels:    cfg.RunnerLocalModels,
		Unattended:           cfg.Unattended,
		ScrubResponses:       cfg.ScrubResponses,
		NoNetwork:            cfg.NoNetwork,
		PostQuantumRequire:   cfg.TLSPostQuantum == PostQuantumRequire,
		CanonicalPushRepos:   cfg.CanonicalPushRepos,
		PushHoldRemovals:     cfg.PushHoldRemovals,
		RunInputs:            cfg.RunInputs,
		Attribution:          cfg.Attribution,
		LocalSubnets:         localSubnets,
		ControlPlaneIPs:      cpIPs,
		ExclusionUnknown:     exclusionUnknown,
		ViaOrgRoutes:         cfg.ViaOrgRoutes, ExportSpans: cfg.Trace != nil && cfg.Trace.ExportSpans,
	})
	p.residentMints, p.allowedModels = residentMintsByGrant(cfg.ResidentMints), compileAllowedModels(cfg.AllowedModels, cfg.BedrockRoutes)
	p.providerModels, p.inferencePaths, p.providerDeployments, p.providerNames = compileProviderModels(cfg.ProviderModels), compileInferencePaths(cfg.InferencePaths), compileProviderDeployments(cfg.ProviderDeployments), compileProviderNames(cfg.ProviderNames)
	p.deferredScan, p.guest = deferred, newGuestSensor(p, cfg, hooks.maskKey)
	p.vm, p.portRule, p.meterOff = cfg.VM, effectivePortRule(cfg.VM, cfg.PortRule), cfg.DisableModelUsage
	p.budget = newModelBudget(cfg.ModelBudget, time.Now)
	p.setCandidate(cfg.EgressCandidate)
	p.pushSets, p.pushBase, p.harnessRules, p.harnessCreds, p.mcp = cfg.PushRuleSets, compilePushRules(cfg.PushRuleBase), cfg.HarnessToolRules, cfg.HarnessCredentials, newMCPBroker(cfg.MCPServers, cfg.MCPBindings)
	p.extras = compileExtraRoutes(cfg.ExtraRoutes)
	p.mcp.setApproveEach(cfg.MCPApproveEach)
	p.forgeHosts = forgeHostSet(cfg.ForgeHosts)
	p.setTrace(cfg.Trace)
	if p.hardDeny, err = compileHardDeny(cfg.HardDeny); err != nil {
		_ = sink.close(context.Background())
		return nil, fmt.Errorf("hard deny: %w", err)
	}
	// k8s runners: the proxy is closed until its first renew, pauses at the last renew's send time + the
	// run's outage allowance (lapses there for good under strict terms), and the process ends on a lapse
	// (#4082). A pause sends the runner no frame.
	if cfg.SelfLapse {
		span, strict := outageSpan(cfg)
		p.lapse = newLapseGate(hooks.clock(), span, gateOpts{pausable: !strict, exitOnLapse: true})
		p.lapse.onPause = logGatePause
		if sink.remote != nil {
			p.lapse.onLapse = sink.remote.lapse
		}
	}
	if ca != nil && len(cfg.MITMHosts) > 0 {
		slog.InfoContext(ctx, "wardyn-proxy: TLS-MITM also enabled for operator-configured corp artifact host(s) (token injection)",
			slog.Int("host_count", len(cfg.MITMHosts)))
	}

	srv := &http.Server{
		Addr:    cfg.Listen,
		Handler: p.forwardHandler(cfg),
		// SECURITY: the agent-facing listener is the untrusted side of the
		// boundary. With ReadTimeout 0 there is NO header deadline unless this
		// is set, so a partial-header connection would pin a goroutine
		// forever in a 256 MiB sidecar. Independent of ReadTimeout, and
		// cleared by the CONNECT hijack — tunnels and streaming bodies are
		// unaffected. Matches the inner MITM server.
		ReadHeaderTimeout: 30 * time.Second,
		ReadTimeout:       0, // streaming/tunnels: no whole-request deadline
		WriteTimeout:      0,
		IdleTimeout:       90 * time.Second,
		// Marks the sign-in and relay listeners' connections (desktop_signin_lane.go, vmnet_flows.go).
		ConnContext: laneConnContext,
	}
	out := &Server{proxy: p, http: srv, sink: sink, runCert: runCert, allowedPeers: cfg.AllowedPeers, signinListen: cfg.SigninListen, vm: cfg.VM}
	out.watchShutdown()
	out.mcpRelay = newMCPRelayInbound(p, cfg, srv)

	// Start the run-token renewer, which keeps this sidecar's short-TTL token
	// fresh for the life of the run and, alongside it, the activity reporter
	// for the pause presence clock.
	hooks.start(out, p, ts, cfg, client)
	p.warnUpstreamInHardDeny(ctx)
	out.guestStop = p.guest.startWatch(hooks.engine)
	started = true
	return out, nil
}

// outageSpan is the gate's span and strictness from the run's outage terms (cfg.Outage): absent, one
// hour (the token's lifetime), not strict.
func outageSpan(cfg *Config) (time.Duration, bool) {
	if cfg.Outage == nil {
		return selfLapseTTL, false
	}
	return time.Duration(cfg.Outage.AllowanceS) * time.Second, cfg.Outage.Strict
}

// logGatePause is a gate's onPause: one line, under the gate's lock.
func logGatePause() {
	slog.Warn("wardyn-proxy: run egress paused: the control plane has not confirmed the run within its outage allowance")
}

// gatesFirstRenew is the one rule for which sidecars stay closed until their first token renewal: a
// proxy with a control plane that the runner started as a replacement (FirstRenewGateEnv).
func gatesFirstRenew(cfg *Config) bool {
	return cfg.ControlPlaneURL != "" && os.Getenv(FirstRenewGateEnv) == "1"
}

// startRunTokenRenewer starts the run-token renewer, which keeps this
// sidecar's short-TTL token fresh for the life of the run. Without it every
// control-plane call starts 401ing once the startup token's 1h TTL lapses,
// with no recovery. Starts here so it's running before the first request and
// torn down by Shutdown; NewServer's ctx is a STARTUP context, so the
// renewer gets its own lifetime instead. Alongside it, the activity reporter
// streams the pause's presence clock for as long as the renewer runs.
func startRunTokenRenewer(out *Server, p *Proxy, ts *tokenSource, cfg *Config, client *http.Client, tune lapseRenewTuning, clock bootClock) {
	if cfg.ControlPlaneURL == "" {
		return
	}
	// Every proxy with a control plane is gated at its outage allowance (#4082). A replacement proxy serves
	// nothing until a renewal under its own token has landed: one started late by a superseded revive, whose
	// token was retired or revoked, never binds. A self-lapsing proxy (k8s runner) already has its gate; any
	// other serves from its start.
	selfLapse := cfg.SelfLapse
	if !selfLapse {
		span, strict := outageSpan(cfg)
		p.lapse = newLapseGate(clock, span, gateOpts{pausable: !strict, startOpen: !gatesFirstRenew(cfg)})
		p.lapse.onPause = logGatePause
	}
	gate := p.lapse
	ts.budget = p.budget
	rctx, cancel := context.WithCancel(context.Background())
	out.renewStop = cancel
	out.renewStopped = make(chan struct{})
	go func() {
		defer close(out.renewStopped)
		if selfLapse {
			go gate.watch(rctx, tune.watchEvery)
			runSelfLapseRenewer(rctx, ts, cfg.ControlPlaneURL, client, gate, tune)
			return
		}
		go gate.watch(rctx, time.Second)
		runTokenRenewerGated(rctx, ts, cfg.ControlPlaneURL, client, defaultRenewerTuning(), gate)
	}()
	if !cfg.mcpSandbox() { // an MCP sandbox's token cannot post activity, and its egress is not the agent's
		go runActivityReporter(rctx, &p.streamMoved, ts, cfg.ControlPlaneURL, client, activityReportEvery)
	}
}

// ListenAndServe starts serving and blocks until the server stops. Every listener is bound first, the
// sign-in lane's, a VM relay's and an MCP relay's before the agent's, so a port the proxy cannot have fails
// the start with nothing left bound; serving and the readiness hook follow once they all are.
func (s *Server) ListenAndServe() error {
	if !s.awaitOpen() {
		return nil
	}
	var bound []net.Listener
	var serves []func()
	bind := func(addr string) (net.Listener, error) {
		ln, err := s.listen(addr)
		if err != nil {
			for _, l := range bound {
				_ = l.Close()
			}
			return nil, err
		}
		bound = append(bound, ln)
		return ln, nil
	}
	serveAside := func(what string, serve func() error) {
		serves = append(serves, func() {
			if err := serve(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				slog.Error("wardyn-proxy: the "+what+" listener stopped", slog.Any("err", err))
			}
		})
	}
	if s.signinListen != "" {
		ln, err := bind(s.signinListen)
		if err != nil {
			return err
		}
		serveAside("sign-in", func() error { return s.http.Serve(signinListener{ln}) })
	}
	// A VM run's relay has its own listener (vmnet_flows.go).
	if s.vm {
		ln, err := bind(vmnetListen)
		if err != nil {
			return err
		}
		serveAside("relay", func() error { return s.http.Serve(vmnetListener{ln}) })
	}
	// An MCP sandbox proxy's relay listener has its own server and handler, never the forward one.
	if s.mcpRelay != nil {
		ln, err := bind(s.mcpRelay.Addr)
		if err != nil {
			return err
		}
		serveAside("MCP relay", func() error { return s.mcpRelay.Serve(ln) })
	}
	ln, err := bind(cmp.Or(s.http.Addr, ":http"))
	if err != nil {
		return err
	}
	for _, serve := range serves {
		go serve()
	}
	s.bound = ln.Addr()
	if s.onListening != nil {
		s.onListening()
	}
	if err := s.http.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// ReadyMarker is the line a sidecar prints on stdout once its listener is bound. A runner reads it off
// the container's attach stream, which works on any engine, to know the agent may start. It means
// "listening", nothing more. A proxy with a first-renewal gate (a self-lapsing one, Config self_lapse, or a
// replacement the runner started with FirstRenewGateEnv) binds only after its first token renewal, and one
// with a runner sink only after that sink's first grant (awaitOpen), so its marker already follows them and
// the agent never starts behind a proxy that will refuse it.
const ReadyMarker = "wardyn-proxy: ready"

// OnListening sets fn to run once the main listener is bound, before the first connection is
// accepted. Call it before ListenAndServe.
func (s *Server) OnListening(fn func()) { s.onListening = fn }

// BoundAddr returns the main listener's address: for a listen address with port 0, the port the kernel chose
// at the bind. It is set before the OnListening hook runs, so read it in the hook or after it fired; nil
// before that.
func (s *Server) BoundAddr() net.Addr { return s.bound }

// listen opens addr, serving only AllowedPeers when they are set.
func (s *Server) listen(addr string) (net.Listener, error) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return ln, err
	}
	if len(s.allowedPeers) > 0 {
		ln = &peerListener{Listener: ln, allowed: s.allowedPeers}
	}
	return &trackedListener{Listener: ln, set: &s.live}, nil
}

// awaitOpen holds a proxy off its listeners until it serves: one with a first-renewal gate (a self-lapsing
// one on the k8s runner, or a replacement the runner started with FirstRenewGateEnv) until its first renew,
// and one whose decisions go to a runner sink until that sink's first grant, as it refuses every request
// before either. So a connect to it (the runner's readiness probe) is proof that it serves, for this proxy
// and an older one alike, and a proxy that never had a sink session served nothing, which is why settling
// it owes no loss (runnerspool's Spool.SettleLoss). On a runner sink it then writes the upstream proxy
// hop's row (auditUpstreamHop). False when Shutdown comes first, which a lapse before that renew ends in
// too. A proxy with neither goes on at once.
func (s *Server) awaitOpen() bool {
	var renewed <-chan struct{}
	if g := s.proxy.lapse; g != nil {
		renewed = g.open
	}
	granted := s.proxy.sinkGranted()
	for _, open := range []<-chan struct{}{renewed, granted} {
		if open == nil {
			continue
		}
		select {
		case <-open:
		case <-s.stopped:
			return false
		}
	}
	if granted != nil {
		s.proxy.auditUpstreamHop() // held back by newProxy until a session can carry it
	}
	return true
}

// watchShutdown arms s.stopped. net/http runs only the hooks registered before Shutdown, so this is
// done where the Server is built, not in awaitOpen, which a Shutdown may complete before.
func (s *Server) watchShutdown() {
	s.stopped = make(chan struct{})
	s.http.RegisterOnShutdown(sync.OnceFunc(func() { close(s.stopped) }))
}

// shutdownDrainReserve is the most of Shutdown's deadline held back for the sink drain.
const shutdownDrainReserve = 2 * time.Second

// Shutdown gracefully stops the HTTP server, stops the token renewer, and drains
// the decision sink.
func (s *Server) Shutdown(ctx context.Context) error {
	if s.guestStop != nil {
		s.guestStop()
	}
	if s.renewStop != nil {
		s.renewStop()
		<-s.renewStopped
	}
	// Before http.Shutdown, which waits on open sandbox connections: the
	// runtime's stop timeout may kill the process before anything after it.
	s.proxy.revokeGitHubAPITokens(ctx)
	// http.Shutdown waits on open sandbox connections for as long as it is allowed, so it gets only
	// part of a deadline: the rest is the drain reserve, which the final rows (the memo flush
	// below among them) need to reach the control plane. The drain context also outlives a
	// cancelled ctx, so a signal that cancels the caller does not discard the audit tail.
	reserve := shutdownDrainReserve
	httpCtx := ctx
	if dl, ok := ctx.Deadline(); ok {
		reserve = min(max(time.Until(dl), 0)/4, shutdownDrainReserve)
		var cancel context.CancelFunc
		httpCtx, cancel = context.WithDeadline(ctx, dl.Add(-reserve))
		defer cancel()
	}
	httpErr := s.http.Shutdown(httpCtx)
	// http.Shutdown leaves hijacked tunnels open, and requests still running at its deadline: end them, so
	// their last records are written while the sink can still carry them (a runner sink waits for them).
	s.live.closeAll()
	// The handlers of those tunnels write their last rows as they return: close their legs and wait for them,
	// for at most the drain reserve and never past the time before it, so none lands after the sink's final summary.
	tunnelWait := reserve
	if dl, ok := httpCtx.Deadline(); ok {
		tunnelWait = min(reserve, max(time.Until(dl), 0))
	}
	s.proxy.waitTunnels(tunnelWait)
	// End any open credential re-auth hold: its poll loop is detached from the
	// request that opened it (so a hung-up SDK can't end a hold its owner is
	// still signing in for), which also means nothing else would stop it
	// talking to the control plane about a run that has ended.
	s.proxy.stopReauthHolds()
	// Run end closes every open private-ip streak BEFORE the sink drains, so
	// a repeat count that never hit the eviction path is still recorded.
	s.proxy.flushPrivateIPMemo()
	// The drain keeps whatever the caller's deadline still allows (at least the reserve): a backlog that
	// outlasts the reserve on an idle proxy must still reach the control plane.
	drain := reserve
	if dl, ok := ctx.Deadline(); ok {
		drain = max(time.Until(dl), reserve)
	}
	drainCtx, cancelDrain := context.WithTimeout(context.WithoutCancel(ctx), drain)
	defer cancelDrain()
	sinkErr := s.sink.close(drainCtx)
	// An engine's own secrets leave with it, after its last row is masked: a
	// close that gave up waiting leaves the sink's worker posting its queue, so
	// the key is evicted only once that worker has finished. A sidecar's
	// (uuid.Nil) are the process's and are never evicted.
	if key := s.maskKey; key != uuid.Nil {
		go func() {
			s.sink.wait()
			procRegistry.Evict(key)
		}()
	}
	var certErr error
	if s.runCert != nil {
		certErr = s.runCert.Close()
	}
	return errors.Join(httpErr, sinkErr, certErr)
}

// Lapsed closes when the proxy's process must end: a k8s runner's proxy on any
// lapse, and any other gated proxy only on a lapse before its first renew. It
// must then shut down and exit non-zero, never serve again. A gated proxy that
// lapses after serving refuses everything and stays up until its owner stops
// it. Nil (never fires) for a gate-less proxy.
func (s *Server) Lapsed() <-chan struct{} { return s.proxy.lapse.exited() }

// Addr returns the configured listen address.
func (s *Server) Addr() string { return s.http.Addr }

// localInterfaceSubnets returns this process's own interface subnets and
// whether the lookup SUCCEEDED. The second return is the point: a nil slice
// from a failed net.InterfaceAddrs() is indistinguishable from a host with no
// addresses, and an empty exclusion set widens the internal-host lift rather
// than narrowing it. Used only by the lift's own-subnet exclusion.
func localInterfaceSubnets() ([]*net.IPNet, bool) {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil, false
	}
	out := make([]*net.IPNet, 0, len(addrs))
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok {
			out = append(out, n)
		}
	}
	return out, true
}

// resolveControlPlaneIPs resolves rawURL's host to EVERY address it names,
// mirroring resolveTrustedURL's own resolve step — but runs before any Proxy
// exists, so it can't go through a *Proxy method. The bool reports whether
// the resolve succeeded, since a nil result must fail the exclusion CLOSED
// rather than silently widen the lift.
//
// Every answer, not ips[0]: a wardynd behind two A records had exactly one
// of them excluded — the other was liftable by a declared internal host.
func resolveControlPlaneIPs(rawURL string) ([]net.IP, bool) {
	host, _, err := hostPortFromURL(rawURL)
	if err != nil || host == "" {
		return nil, false
	}
	if ip := net.ParseIP(host); ip != nil {
		return []net.IP{ip}, true
	}
	ips, err := (netResolver{}).LookupIP(host)
	if err != nil || len(ips) == 0 {
		return nil, false
	}
	return ips, true
}

// buildScanners builds the OPTIONAL outbound content-inspection engine, off unless
// the policy carries an llm_inspection block, and the cut engine a gateway route
// that inspects prompts itself still runs (gateway_identity.go). It registers
// operator-declared workspace secret values in the proxy-global mask registry
// FIRST so they (a) form the scan corpus and (b) are masked from decision-log
// output defense-in-depth — then snapshots (buildInjector already registered any
// injected credentials). A global kill-switch (WARDYN_LLM_SCAN=off) is applied
// upstream by clearing cfg.Policy.LLMInspection.
func buildScanners(ctx context.Context, cfg *Config, maskKey uuid.UUID) (*contentscan.Engine, *deferredScan, error) {
	spec := cfg.Policy.LLMInspection
	if spec == nil {
		return nil, nil, nil
	}
	for _, v := range spec.WorkspaceSecretValues {
		procMaskFor(maskKey, []byte(v))
	}
	corpus := procRegistry.Snapshot(maskKey)
	eng, err := contentscan.NewEngine(*spec, corpus)
	if err != nil {
		return nil, nil, fmt.Errorf("build content scanner: %w", err)
	}
	deferred, err := deferredScanFor(eng, *spec, corpus, cfg.GatewayIdentity)
	if err != nil {
		return nil, nil, fmt.Errorf("build the secret-value scanner for gateway routes: %w", err)
	}
	if eng == nil && spec.Mode != "" && spec.Mode != "off" {
		// Configured to inspect but the effective secret corpus is empty —
		// scanning is a no-op. Surface it so the operator is not misled.
		slog.WarnContext(ctx, "wardyn-proxy: llm_inspection configured but no effective secret corpus — scanning disabled", slog.String("mode", spec.Mode))
	}
	return eng, deferred, nil
}
