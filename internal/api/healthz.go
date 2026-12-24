// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// GET /healthz and everything that exists only to answer it.
//
// Carved out of server.go by seam (file-size gate), not by behaviour: every declaration below is byte-identical to its previous home. The seam
// is real: the three ebpfGroundtruth* helpers, groundtruthKinds and missingGroundtruthKinds have exactly one caller between them,
// handleHealthz, and server.go's remaining job is the Config/Server wiring they merely read.
//
// /healthz is reachable ANONYMOUSLY (routes.go, classAnonymous in authz_test.go's matrix), so every field added here is a disclosure to an
// unauthenticated caller unless the handler drops it for one, as it drops confinement_substrates and components (healthzSignedIn); and the
// honesty rules the eBPF verdict follows ("healthy" only while events actually arrive, never a claim the stream cannot back) are easier to
// hold in one place than scattered through the server's constructor.

package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/groundtruth"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/cjohnstoniv/wardyn/internal/version"
)

// ebpfHeartbeatTTL is how recent the most recent kernel.sensor.ping must
// be for /healthz to report ebpf_groundtruth=healthy. Past it, the stream is
// degraded; with no heartbeat on record, it is unavailable. This makes the overclaim
// structurally impossible: the stream is "healthy" only while events arrive.
const ebpfHeartbeatTTL = 2 * time.Minute

// runnersNetPolCheck is the worst NetworkPolicy verdict, with its own time, across the connected
// Kubernetes runners, as runnerNetPolCheck takes each; zero when none has one. A runner sends its caps
// again after each re-check that changes the verdict or its time, so this is as live as the runner's
// own. An offline runner is left out: it takes no new sandbox, and its verdict comes back with its caps
// when it reconnects.
func (s *Server) runnersNetPolCheck(ctx context.Context) runner.NetPolCheck {
	s.runnerStreams.subsMu.Lock()
	eps := slices.Collect(maps.Values(s.runnerStreams.subs))
	s.runnerStreams.subsMu.Unlock()
	now := s.cfg.Now()
	var out runner.NetPolCheck
	for _, ep := range eps {
		if _, err := ep.sub.Classes(ctx); err != nil { // offline, or no caps yet
			continue
		}
		if c, ok := ep.sub.Caps(); ok {
			if check, ok := runnerNetPolCheck(c, now); ok {
				out = runner.WorseNetPolCheck(out, check)
			}
		}
	}
	return out
}

// healthzSSOProvider is "microsoft" when OIDC is configured and its issuer is Entra
// ID (the one check the person-keying path already uses), "" otherwise.
func healthzSSOProvider(a *oidc.Authenticator) string {
	if a != nil && a.KeysPeopleByObjectID() {
		return "microsoft"
	}
	return ""
}

// handleHealthz reports liveness plus the identity provider name so the trust
// boundary (embedded vs spire) is always visible to operators and the UI.
func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	idp := ""
	if s.cfg.Identity != nil {
		idp = s.cfg.Identity.Name()
	}
	// The store reads end at the budget's deadline; the runner read has its own bound, and the time it and
	// the wait for the probe cache take comes off the budget.
	deadline := time.Now().Add(healthzReadBudget)
	probe := s.healthzProbeFor(r.Context(), deadline)
	rctx, cancelReads := context.WithDeadline(r.Context(), deadline)
	defer cancelReads()
	runnerName, caps, substrates, own, ownUnread := probe.runnerName, probe.caps, probe.substrates, probe.own, probe.ownUnread
	// The worst of this daemon's verdict and its connected Kubernetes runners', with that one's time.
	// When the daemon could not read its own, a runner's verdict shows only if it is at least as bad
	// as not_proven: a better one must not hide that the daemon's own cluster cannot be confirmed.
	runners := probe.runners
	if ownUnread && !runner.NetPolAtLeast(runners.Verdict, runner.NetPolNotProven) {
		runners = runner.NetPolCheck{}
	}
	// The winning check gives the verdict, its time and its source together. A runner's wins only when
	// it is strictly worse: on a tie the daemon's own check stands, so the band never hides that this
	// cluster is failing too.
	netpol, netpolFromRunner := own, false
	if runner.NetPolWorse(runners.Verdict, own.Verdict) {
		netpol, netpolFromRunner = runners, true
	}
	netpolVerdict, netpolCheckedAt := netpol.Verdict, netpol.At
	gtStatus := probe.gtStatus
	gtPublic := ebpfGroundtruthPublic(gtStatus)
	body := map[string]any{
		"status": "ok",
		// version is the daemon's own build. It is a DELIBERATE disclosure on the
		// anonymous /healthz: a support issue or a CLI/server skew after a rolling
		// upgrade has to be answerable without a credential, and the sign-in screen
		// reads /healthz before anyone is authenticated. The capability enumeration
		// below is NOT "admin-gated on /setup/status" — that endpoint is
		// classMember, and the class list is member-visible there too; what
		// redactSetupStatusForUser withholds is the operator DETAIL (driver name,
		// per-class substrates, the ephemeral-disk enforcement word). What keeps
		// THIS endpoint honest is that it composes its body field by field, so a
		// field added to the setup status never appears here by accident.
		"version": version.String(),
		// sso reports whether the OIDC login flow is mounted (/auth/login). The
		// sign-in screen reads it BEFORE anyone is authenticated to decide whether to
		// offer the SSO link — without it the console has no usable sign-in at all in
		// the OIDC-configured, admin-token-empty deployment wardynd itself suggests
		// (cmd/wardynd: "Set WARDYN_ADMIN_TOKEN, enable OIDC, or use -local-mode").
		// One bit, no configuration detail: it discloses nothing /auth/login's own
		// presence does not.
		"sso": s.cfg.OIDC != nil,
		// sso_provider names the IdP so the sign-in button can read "Sign in with
		// Microsoft"; it discloses nothing that /auth/login's redirect target does not.
		"sso_provider": healthzSSOProvider(s.cfg.OIDC),
		// token_login (#378/#379) is whether the sign-in screen should offer the
		// admin-token form at all: a token is actually configured, and neither
		// sso_only nor member mode is set. Member mode's admin token is a PROCESS
		// credential (deploy/desktop/wardyn.env.m-prime.example), not a human
		// sign-in path, and sso_only's whole point is that the token is not a
		// second way in — either one makes the form something that cannot work,
		// which is exactly the disclosure this bit exists to prevent (no store
		// read, like every other field here).
		"token_login": s.cfg.AdminToken != "" && !s.cfg.SSOOnly && !s.cfg.MemberMode,
		// sso_only mirrors WARDYN_SSO_ONLY, enforced at boot by
		// validateSSOOnlyPosture (cmd/wardynd/boot_posture.go) — true here only
		// when OIDC is configured and every other way in (admin token, local
		// mode, member mode, the no-operator-list override) was refused, so the
		// sign-in screen can safely drop SIGNIN.ROLE_SOURCE's "everyone is an
		// admin" caveat: that branch of role derivation is unreachable here.
		"sso_only": s.cfg.SSOOnly,
		// cli_sign_in says wardyn login can sign in through the browser here (WARDYN_CLI_SIGN_IN on, with
		// SSO); cli_paste_sign_in that it can do so without one (WARDYN_CLI_PASTE_SIGN_IN).
		"cli_sign_in":       s.cliStore() != nil,
		"cli_paste_sign_in": s.cliStore() != nil && s.cfg.CLISignIn.Paste,
		"identity_provider": idp,
		"trust_domain":      s.cfg.TrustDomain,
		"runner":            runnerName,
		// confinement_classes are the enforceable isolation LEVELS; the
		// confinement_substrates map names WHICH runtime backs each (e.g.
		// "CC3":"oci/kata-qemu") — honest visibility into the pluggable substrate,
		// for a signed-in caller only (dropped below).
		// confinement_names is the static CC-code -> friendly-tier-name dictionary
		// (types.ConfinementClassNames, mirroring the UI's cc-meta.ts) so a
		// scriptable consumer can learn "CC1" means "Fence" without hardcoding it.
		"confinement_classes":    caps,
		"confinement_substrates": substrates,
		"confinement_names":      types.ConfinementClassNames,
		// components reports the SELECTED pluggable-component impl per seam, plus
		// what this build's registries actually hold. Runtime facts only, for a
		// signed-in caller only (dropped below).
		"components": s.cfg.Components,
		// ebpf_groundtruth is the honest health of the SECOND audit stream. It
		// is driven by the most recent kernel.sensor.ping: healthy only when
		// beats are fresh AND their kernel event counts rose in the last 15
		// minutes, idle when they show no events or none new, degraded if the
		// beat is stale, unavailable if no beat is on record. The overclaim ("we have eBPF
		// ground truth") is structurally impossible — healthy reflects real events.
		"ebpf_groundtruth": gtPublic,
		// llm_egress_inspection advertises that the OPTIONAL outbound content-
		// inspection capability is built in. Whether a given run actually scans
		// (and in which mode) is per-run policy (RunPolicySpec.LLMInspection),
		// and per-decision coverage is reported on the egress decision/audit
		// stream (scanned / tunneled-opaque / llm.scan.bypass), not here.
		"llm_egress_inspection": "available",
		// ssh discloses the gateway's presence + the two facts the run-detail
		// "Connect via SSH" pane needs to render its command/config block before
		// a human is authenticated (anonymous, like every other /healthz field):
		// advertise_addr (WARDYN_SSH_ADVERTISE, purely advisory copy) and the
		// host key's SHA256 fingerprint ("verify on first connect" — Public by
		// design, it identifies the server, it authenticates no one; see
		// docs/SSH.md). nil (renders as JSON null) when the gateway is
		// disabled — the smallest honest wire change: no new endpoint, one
		// field a deployment without SSH simply omits populating.
		"ssh": s.sshGatewayHealthz(),
		// ui_sandbox discloses the UI-sandbox gateway's presence and the ONE
		// field the console needs to open a declared app: the enter-URL
		// template on the gateway's own origin (the console must never build
		// that origin itself — a different origin is the whole point). nil
		// (JSON null) when the gateway is off, the same "a deployment without
		// it simply omits the block" shape as ssh above.
		"ui_sandbox": s.uiSandboxHealthz(),
		// demo_video_base_url is WARDYN_DEMO_VIDEO_BASE_URL — already validated
		// at boot by ValidateDemoVideoBaseURL — beside the ui_sandbox advisory
		// block above: the console's episodeUrl (demo-videos.ts) reads it off
		// this same /healthz poll to build the Getting Started episode
		// download URL, instead of the hardcoded github.com it falls back to.
		// "" (the default, unset) is the honest "no mirror configured" answer,
		// not an omitted key — unlike ssh/ui_sandbox, there is no second field
		// this one would need to appear alongside, so there is nothing an
		// absent key would need to hide.
		"demo_video_base_url": s.cfg.DemoVideoBaseURL,
		// proxy_hop_tls: every run's proxy reaches this daemon over TLS pinned to
		// its internal CA (internal/hoptls). false only on a local install whose
		// control-plane URL is loopback http. One bit, no address or cert detail.
		"proxy_hop_tls": s.cfg.ControlPlaneCAPEM != "",
		// idempotent_run_create: POST /api/v1/runs honours Idempotency-Key, so a client may retry a create
		// whose answer it lost. One bit; false only on a store that keeps no keys.
		"idempotent_run_create": s.keepsRunCreateKeys(),
	}
	if s.cfg.OIDC != nil && s.cfg.OIDC.Pending() {
		// sso_pending: the provider has not been reached since this server started, so sign-in is closed. Present
		// only then, so the body of every other install is unchanged.
		body["sso_pending"] = true
	}
	// network_policy is k8sNetpolVerdict's "enforced"/"acknowledged"/"unenforced"/
	// "refused"/"not_proven" grade, present ONLY on a k8s substrate — omitted from the map entirely
	// (not even a JSON null) on Docker and every other driver, so a Docker
	// deployment's /healthz shape never sprouts a k8s-only field. A connected
	// Kubernetes runner's verdict counts too: the worst of all wins.
	if netpolVerdict != "" {
		body["network_policy"] = netpolVerdict
	}
	// network_policy_checked_at is when the canary check that produced that grade
	// ran (RFC 3339, UTC), never a later attempt that did not change it. Absent
	// when the substrate reports no check (an older daemon or runner).
	if netpolVerdict != "" && !netpolCheckedAt.IsZero() {
		body["network_policy_checked_at"] = netpolCheckedAt.UTC().Format(time.RFC3339)
	}
	// network_policy_source is "runner" when network_policy is a connected Kubernetes runner's verdict
	// rather than this daemon's own cluster's, so the console names the right place. Absent otherwise.
	// No runner id: this body is anonymous.
	if netpolFromRunner {
		body["network_policy_source"] = "runner"
	}
	// cli_artifact_base is WARDYN_CLI_ARTIFACT_BASE, the operator's internal
	// mirror of the release assets. Absent (not "") while unset, so a deployment
	// that names no mirror keeps its body byte-for-byte. This endpoint is
	// anonymous: the mirror's host name is visible to anyone who reaches it
	// (docs/ENV.md says so); the value holds no credential (boot refuses userinfo).
	if s.cfg.CLIArtifactBase != "" {
		body["cli_artifact_base"] = s.cfg.CLIArtifactBase
	}
	// cli_sign_in_origin is the origin device proofs are checked against (types.CLISignInHealthz), so a
	// CLI that dials this organisation another way can name the URL to sign in at instead of failing.
	if s.cliStore() != nil && s.cfg.CLISignIn.Origin != "" {
		body["cli_sign_in_origin"] = s.cfg.CLISignIn.Origin
	}
	// org_ca_fingerprints is WARDYN_ORG_CA_FINGERPRINTS: the operator's
	// published CA fingerprints, each "sha256:<64 lowercase hex>", for a person
	// to compare with what `wardyn ca add` prints. Absent while unset, so a
	// deployment that publishes none keeps its body byte-for-byte. Read over
	// the connection it describes, it is a consistency hint, never the proof.
	if len(s.cfg.OrgCAFingerprints) > 0 {
		body["org_ca_fingerprints"] = s.cfg.OrgCAFingerprints
	}
	// org_federation is present ONLY on a hybrid laptop (WARDYN_ORG_URL set),
	// so every other deployment's body is byte-for-byte what it was
	// (TestHealthzOrgFederation_GoldenWhenOff). Two facts and no more: this
	// endpoint is anonymous, so the device id and the org URL never appear.
	if s.cfg.OrgFederation != nil {
		st := s.cfg.OrgFederation()
		body["org_federation"] = map[string]any{"enrolled": !st.Revoked, "lag": st.Lag()}
	}
	// sign_in_help_text / sign_in_help_url are the admin's own "what to do
	// next" for the four sign-in refusals a person cannot clear alone. PUBLIC
	// by design — the reader has, by definition, not signed in — and written
	// as such (validateSignInHelp). Each value is re-checked here and dropped
	// if it no longer passes; an unreadable store, or one that does not answer
	// within healthzStoreReadTimeout, omits both, like a store with none set.
	sctx, cancel := context.WithTimeout(rctx, healthzStoreReadTimeout)
	sc, ok := s.siteConfigSnapshot(sctx)
	cancel()
	if ok {
		text, link := signInHelpPublic(sc)
		if text != "" {
			body["sign_in_help_text"] = text
		}
		if link != "" {
			body["sign_in_help_url"] = link
		}
	}
	// Which runtime backs each class and which component serves each seam are
	// for a signed-in caller; an anonymous one learns neither.
	// So are the per-node sensors: node names are the cluster's topology.
	if !s.healthzSignedIn(w, r) {
		delete(body, "confinement_substrates")
		delete(body, "components")
	} else if sensors, ok := gtStatus["sensors"]; ok {
		gtPublic["sensors"] = sensors
	}
	writeJSON(w, http.StatusOK, body)
}

// healthzSignedIn reports whether humanOrAdminAuth admits r. It is asked only
// when r presents a credential (local mode, a bearer token, or a session cookie
// whose signature verifies), so a probe that presents none writes no auth.fail
// row. The gate's own answer never reaches the caller: a refusal only means the
// anonymous body. The session cookies it sets (a cleared or renewed session)
// are kept.
func (s *Server) healthzSignedIn(w http.ResponseWriter, r *http.Request) bool {
	_, bearer := bearerToken(r)
	cookie := false
	if s.cfg.OIDC != nil {
		_, _, _, cookie = s.cfg.OIDC.SessionBounds(r)
	}
	if !s.cfg.LocalMode && !bearer && !cookie {
		return false
	}
	signedIn := false
	gate := healthzGateWriter{h: http.Header{}}
	s.humanOrAdminAuth(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { signedIn = true })).ServeHTTP(gate, r)
	for _, c := range gate.h.Values("Set-Cookie") {
		w.Header().Add("Set-Cookie", c)
	}
	return signedIn
}

// healthzGateWriter takes what a check writes when no one reads the answer
// (humanOrAdminAuth while healthzSignedIn asks it, an inbound stream's
// re-admission), and sends nothing.
type healthzGateWriter struct{ h http.Header }

func (g healthzGateWriter) Header() http.Header       { return g.h }
func (healthzGateWriter) Write(b []byte) (int, error) { return len(b), nil }
func (healthzGateWriter) WriteHeader(int)             {}

// sensorBeatReadTimeout bounds the read of the sensor's latest beat. The Helm
// startup probe calls /healthz with the Kubernetes default 1s timeout and the
// liveness probe with 3s, so the read gives way inside both: a read that ran
// to a probe's own timeout would fail that probe and restart the daemon. A var
// so the stalled-store test need not wait it out;
// TestSensorBeatReadTimeoutStaysInsideTheProbes pins the production value.
var sensorBeatReadTimeout = 500 * time.Millisecond

// healthzReadBudget bounds all of /healthz's store reads together, from the start of the request (the runner reads
// and the wait for the probe cache come off it too): the Helm startup probe
// allows the whole answer one second, so the reads share this budget and leave room to serialize the body. A read
// that has no time left is a failed one, the same as a read cut off at its own bound. A var so the stalled-store
// test can pin the production value.
var healthzReadBudget = 700 * time.Millisecond

// healthzStoreReadTimeout bounds each of /healthz's other store reads: the site settings (the sign-in help) and
// the node sensors. Like sensorBeatReadTimeout it gives way inside the liveness probe's 3s: a read that ran to a
// probe's own timeout would restart the daemon over a database that only stopped answering. A read cut off here
// reads as a failed one: the help is left out, and the sensor's verdict says it could not be read. A var so the
// stalled-store test need not wait it out; TestHealthzStoreReadTimeoutStaysInsideTheProbes pins the production value.
var healthzStoreReadTimeout = 500 * time.Millisecond

// healthzRunnerReadTimeout bounds /healthz's read of the runner's capabilities, which can be a live Kubernetes API
// read: an API server that stops answering must not hold the liveness probe past its 3s. A var so a test can shorten it.
var healthzRunnerReadTimeout = 2 * time.Second

// groundtruthBeatReadFailed is the reason /healthz gives when that read fails
// or runs out of time (it is made only when no node row holds the sensor's
// latest beat), anonymous view included: it names no error text. The state is
// still unavailable; with no reason, unavailable means no beat is on record here.
const groundtruthBeatReadFailed = "Sensor heartbeat could not be read"

// ebpfGroundtruthStatus reports the eBPF/Tetragon ground-truth stream's health from the latest kernel.sensor.ping the sensor itself sent:
//
//	unavailable: no heartbeat on record (no sensor configured), or, with reason groundtruthBeatReadFailed, no node row holds a beat and the read failed
//	degraded: last heartbeat older than ebpfHeartbeatTTL (sensor stalled/dead)
//	idle: heartbeat fresh but observed_total==0 (sidecar alive, ZERO kernel events mapped: sensor blind or run quiet), NOT proof
//	      of ground truth; also fresh beats with no count rise on record (groundtruthNotYetKnown) or none within
//	      store.GroundtruthEvidenceWindow (groundtruthNoRecentEvents)
//	healthy: heartbeat fresh AND its counts rose within the window (ground truth flowing)
//
// A live heartbeat alone only proves the sidecar PROCESS is alive; "healthy" additionally requires observed kernel events, so the
// "we have eBPF ground truth" overclaim is structurally impossible. last_heartbeat is the RFC3339 time of the most recent beat
// (omitted if none); the counts are sensor-reported (0 when absent), and dropped_unmapped separates a blind sensor from a broken correlation; with no Store wired it reports unavailable.
func (s *Server) ebpfGroundtruthStatus(ctx context.Context) map[string]any {
	out, _ := s.ebpfGroundtruthVerdict(ctx)
	return out
}

// ebpfGroundtruthVerdict is ebpfGroundtruthStatus with the live sensors'
// causes, which the capture note is picked from.
func (s *Server) ebpfGroundtruthVerdict(ctx context.Context) (map[string]any, sensorCauses) {
	out := map[string]any{"state": "unavailable", "dropped_total": uint64(0)}
	if s.cfg.Store == nil {
		return out, nil
	}
	// A sensor on each Kubernetes node: judge every node, so one live node
	// cannot mask a dead one. With one node (or the Compose sensor) the
	// latest beat below is that node's, and the output is unchanged.
	rows, live, nodeErr := s.groundtruthNodeSensors(ctx)
	if live >= 2 {
		return s.ebpfGroundtruthNodesStatus(rows)
	}
	var (
		at       time.Time
		hb       groundtruthBeat
		evidence *time.Time
	)
	if len(rows) > 0 {
		// The sensor's own node row, newest beat first: only
		// handleGroundtruthEvents writes it, never a laptop, it holds when the
		// counts last rose, and reading it scans no audit rows.
		g := rows[0]
		at, evidence = g.LastBeat, g.EvidenceAt
		hb = groundtruthBeat{DroppedTotal: g.DroppedTotal, ObservedTotal: g.ObservedTotal,
			DroppedUnmapped: g.DroppedUnmapped, ObservedByKind: g.ObservedByKind}
	} else {
		// No node row: the sensor's own audit beat only. handleGroundtruthEvents
		// stamps every row it takes as the system sensor, while a laptop can
		// forward a beat with any counts and time, which must not decide this
		// organisation's sensor health. Bounded and cached (latestSensorBeat):
		// forwarded beats are passed over row by row, and the probes that call
		// /healthz must be answered inside their own timeouts however many there are.
		ev, err := s.latestSensorBeat(ctx)
		switch {
		case errors.Is(err, store.ErrNotFound):
			// No beat on record: unavailable, with no reason.
			return out, sensorCauses{sensorNoBeat: 1}
		case err != nil:
			// A failed or timed-out read says so, so that no surface reads it
			// as no beat on record.
			out["reason"] = groundtruthBeatReadFailed
			return out, sensorCauses{sensorUnreadable: 1}
		}
		at = ev.Time
		// dropped_total and observed_total are published by the sensor on the
		// heartbeat data when available; tolerate their absence.
		if len(ev.Data) > 0 {
			_ = json.Unmarshal(ev.Data, &hb)
		}
	}
	out["last_heartbeat"] = at.UTC().Format(time.RFC3339)
	out["dropped_total"] = hb.DroppedTotal
	out["observed_total"] = hb.ObservedTotal
	out["dropped_unmapped"] = hb.DroppedUnmapped
	if len(hb.ObservedByKind) > 0 {
		out["observed_by_kind"] = hb.ObservedByKind
	}
	state, reason, cause, missing := s.groundtruthBeatVerdict(at, hb, evidence)
	out["state"] = state
	if reason != "" {
		out["reason"] = reason
	}
	if len(missing) > 0 {
		out["missing_kinds"] = missing
	}
	if nodeErr != nil {
		// The per-node read failed, so whether another node is dead is
		// unknown: the newest beat anywhere must not read healthy for all
		// of them. A sensor exists (it has beaten), so this is degraded.
		out["state"], cause = "degraded", sensorStale
		out["reason"] = groundtruthNodeReadFailed
		delete(out, "missing_kinds")
	}
	return out, sensorCauses{cause: 1}
}

// groundtruthBeat is the counts one sensor heartbeat carries on its data.
type groundtruthBeat struct {
	DroppedTotal    uint64            `json:"dropped_total"`
	ObservedTotal   uint64            `json:"observed_total"`
	DroppedUnmapped uint64            `json:"dropped_unmapped"`
	ObservedByKind  map[string]uint64 `json:"observed_by_kind"`
}

// groundtruthBeatVerdict is one sensor's state from its latest beat (taken at
// at), that beat's counts and when its node row last saw them rise (nil: no
// rise on record, or no row), with the reason, the cause and the missing kinds
// that go with it. ebpfGroundtruthStatus's doc comment defines the states.
func (s *Server) groundtruthBeatVerdict(at time.Time, hb groundtruthBeat, evidence *time.Time) (state, reason string, cause sensorCause, missing []string) {
	now := s.cfg.Now()
	switch {
	case now.Sub(at) > ebpfHeartbeatTTL:
		// Heartbeat stale: the sensor process itself has stalled/died.
		return "degraded", "", sensorStale, nil
	case hb.ObservedTotal == 0:
		// Process alive and beating, but it has mapped ZERO kernel events: the
		// sensor is blind (Tetragon dead / wrong export path / no TracingPolicy)
		// or the run is genuinely idle. Either way there is no ground truth yet,
		// so report "idle" with a reason rather than the "healthy" overclaim.
		//
		// The two idle causes are NOT the same failure and must not read the
		// same: dropped_unmapped>0 means the sensor saw kernel events and could
		// not bind ANY of them to a run — a broken correlation, which no amount
		// of waiting fixes. The reason is anonymous, so it names the failure and
		// not the count: that is wardyn_groundtruth_dropped_unmapped_total.
		if hb.DroppedUnmapped > 0 {
			return "idle", groundtruthNoneCorrelated, sensorNoEvents, nil
		}
		return "idle", groundtruthNoKernelEvents, sensorNoEvents, nil
	case evidence == nil:
		// The ingest keeps beating its lifetime counts after Tetragon or its
		// export stops, so counts alone prove nothing about now, and with no
		// rise on record whether events still arrive is not known yet.
		return "idle", groundtruthNotYetKnown, sensorNotYetKnown, nil
	case now.Sub(*evidence) > store.GroundtruthEvidenceWindow:
		// Fresh beats whose counts have stopped rising: the ingest process is
		// alive, but Tetragon or its export may have stopped.
		return "idle", groundtruthNoRecentEvents, sensorQuiet, nil
	default:
		// A single aggregate over every kernel event kind would let a sensor
		// seeing only process.exec (a mis-scoped TracingPolicy that never fires
		// for network.connect or file.write, say) report healthy identically to
		// one seeing all three. When the sensor publishes the per-kind breakdown, require
		// EVERY known kind to have arrived at least once; report "partial"
		// (not the "healthy" overclaim) and name what's missing otherwise. An
		// older sensor build that has not upgraded to publish
		// observed_by_kind at all (empty map) cannot be assessed this way —
		// fall back to the aggregate-only "healthy" rather than downgrading
		// on missing DATA rather than a missing EVENT KIND.
		if miss := missingGroundtruthKinds(hb.ObservedByKind); len(hb.ObservedByKind) > 0 && len(miss) > 0 {
			return "partial", "", sensorFine, miss
		}
		return "healthy", "", sensorFine, nil
	}
}

// groundtruthSensorGone is how long a node sensor may stay silent before it is
// listed as gone and left out of the state: a node drained or scaled away
// stops beating for good, and must not hold the verdict at degraded forever.
const groundtruthSensorGone = 24 * time.Hour

// groundtruthSensorListed is how long a gone node stays listed. Past it the
// node is not read at all.
const groundtruthSensorListed = 7 * 24 * time.Hour

// groundtruthNodeSensors returns the per-node sensor rows heard from in the
// last groundtruthSensorListed, and how many of them beat within
// groundtruthSensorGone. A store without per-node rows returns none, which
// leaves the latest-beat reading in charge. A failed read returns its error
// (logged here): callers must not read it as "one node". The read gives way at
// healthzStoreReadTimeout, and a read cut off there is a failed one.
//
// groundtruthNodeReadFailed is the reason /healthz gives for it, anonymous
// view included: it names no node and no error text.
const groundtruthNodeReadFailed = "Node sensor health could not be read"

func (s *Server) groundtruthNodeSensors(ctx context.Context) ([]store.GroundtruthSensor, int, error) {
	gs, ok := s.cfg.Store.(store.GroundtruthSensorStore)
	if !ok {
		return nil, 0, nil
	}
	now := s.cfg.Now()
	ctx, cancel := context.WithTimeout(ctx, healthzStoreReadTimeout)
	defer cancel()
	rows, err := gs.ListGroundtruthSensors(ctx, now.Add(-groundtruthSensorListed))
	if err != nil {
		slog.WarnContext(ctx, "api: read ground-truth node sensors", slog.Any("err", err))
		return nil, 0, err
	}
	live := 0
	for _, g := range rows {
		if now.Sub(g.LastBeat) <= groundtruthSensorGone {
			live++
		}
	}
	return rows, live, nil
}

// groundtruthNodeSensor is one node in ebpf_groundtruth.sensors.
type groundtruthNodeSensor struct {
	Node          string `json:"node"`
	State         string `json:"state"`
	LastHeartbeat string `json:"last_heartbeat"`
}

// groundtruthStateRank orders the node states for "worst over the nodes".
var groundtruthStateRank = map[string]int{"healthy": 0, "partial": 1, "idle": 2, "degraded": 3}

// ebpfGroundtruthNodesStatus is ebpfGroundtruthStatus with two or more live
// node sensors. state is the worst live node's; reason counts the nodes in
// that state; missing_kinds joins what the partial nodes miss; last_heartbeat
// is the newest live beat and the counters sum the live nodes. sensors lists
// every node, gone ones included; handleHealthz shows it to a signed-in
// caller only, since node names are cluster topology. The causes count the
// live nodes, so a capture note can name them.
func (s *Server) ebpfGroundtruthNodesStatus(rows []store.GroundtruthSensor) (map[string]any, sensorCauses) {
	now := s.cfg.Now()
	var (
		worst                       = "healthy"
		inState                     = map[string]int{}
		causes                      = sensorCauses{}
		missing                     = map[string]bool{}
		dropped, observed, unmapped uint64
		byKind                      = map[string]uint64{}
		newest                      time.Time
		live                        int
		sensors                     = make([]groundtruthNodeSensor, 0, len(rows))
	)
	for _, g := range rows {
		beat := g.LastBeat.UTC().Format(time.RFC3339)
		if now.Sub(g.LastBeat) > groundtruthSensorGone {
			sensors = append(sensors, groundtruthNodeSensor{Node: g.Node, State: "gone", LastHeartbeat: beat})
			continue
		}
		state, _, cause, miss := s.groundtruthBeatVerdict(g.LastBeat, groundtruthBeat{DroppedTotal: g.DroppedTotal,
			ObservedTotal: g.ObservedTotal, DroppedUnmapped: g.DroppedUnmapped, ObservedByKind: g.ObservedByKind}, g.EvidenceAt)
		sensors = append(sensors, groundtruthNodeSensor{Node: g.Node, State: state, LastHeartbeat: beat})
		live++
		inState[state]++
		causes[cause]++
		if groundtruthStateRank[state] > groundtruthStateRank[worst] {
			worst = state
		}
		for _, k := range miss {
			missing[k] = true
		}
		dropped += g.DroppedTotal
		observed += g.ObservedTotal
		unmapped += g.DroppedUnmapped
		for k, v := range g.ObservedByKind {
			byKind[k] += v
		}
		if g.LastBeat.After(newest) {
			newest = g.LastBeat
		}
	}
	slices.SortFunc(sensors, func(a, b groundtruthNodeSensor) int { return strings.Compare(a.Node, b.Node) })
	out := map[string]any{
		"state":            worst,
		"last_heartbeat":   newest.UTC().Format(time.RFC3339),
		"dropped_total":    dropped,
		"observed_total":   observed,
		"dropped_unmapped": unmapped,
		"sensors":          sensors,
	}
	if len(byKind) > 0 {
		out["observed_by_kind"] = byKind
	}
	if worst != "healthy" {
		out["reason"] = fmt.Sprintf("%d of %d node sensors %s", inState[worst], live, worst)
	}
	if worst == "partial" {
		var kinds []string
		for _, k := range groundtruthKinds {
			if missing[k] {
				kinds = append(kinds, k)
			}
		}
		out["missing_kinds"] = kinds
	}
	return out, causes
}

// ebpfGroundtruthPublicFields is what the ANONYMOUS /healthz may publish from
// the ground-truth block: the verdict, when it was last beaten, why it is not
// healthy, and which kernel event kinds are missing.
//
// The cumulative counters (observed_total, dropped_total, dropped_unmapped,
// observed_by_kind) are deliberately NOT here. /metrics is operator-gated with
// the reason "a member … would learn operational volumes", and this endpoint is
// reachable with no credential at all — publishing them here would hand the
// fleet's kernel event volume to anyone who could open the port. The counters stay on the
// gated scrape, and no reason sentence carries one: the idle reason names a
// broken correlation without its count.
var ebpfGroundtruthPublicFields = []string{"state", "last_heartbeat", "reason", "missing_kinds"}

// ebpfGroundtruthPublic projects the full status down to the anonymous view.
// It is a projection rather than a second computation on purpose: one function
// decides what "healthy" means (ebpfGroundtruthStatus), and the two surfaces
// can never disagree about the verdict — only about how much of it they show.
func ebpfGroundtruthPublic(status map[string]any) map[string]any {
	out := make(map[string]any, len(ebpfGroundtruthPublicFields))
	for _, k := range ebpfGroundtruthPublicFields {
		if v, ok := status[k]; ok {
			out[k] = v
		}
	}
	return out
}

// groundtruthNodeCounts is one node sensor's cumulative counts as the scrape
// reads them. live is whether the node beat within groundtruthSensorGone.
type groundtruthNodeCounts struct {
	node                        string
	live                        bool
	observed, dropped, unmapped uint64
	byKind                      map[string]uint64
}

// groundtruthCountFamilies are the three scalar families, each written as a
// per-node counter (wardyn_groundtruth_<name>_total{node}) and as a gauge over
// the live nodes (wardyn_groundtruth_<name>_live).
var groundtruthCountFamilies = []struct {
	name, help string
	of         func(groundtruthNodeCounts) uint64
}{
	{"observed", "Kernel events the eBPF sensor mapped to a run since it started.",
		func(n groundtruthNodeCounts) uint64 { return n.observed }},
	{"dropped", "Kernel events the eBPF sensor dropped.",
		func(n groundtruthNodeCounts) uint64 { return n.dropped }},
	{"dropped_unmapped", "Kernel events the sensor saw but could bind to no run — a broken correlation, not a blind sensor.",
		func(n groundtruthNodeCounts) uint64 { return n.unmapped }},
}

// groundtruthCountNodes is the per-node counts the scrape writes: every node
// heard from within groundtruthSensorListed, by node name. A deployment with
// no node rows reads the sensor's own latest beat as one node named "", which
// is also the Compose sensor's name. Nothing is returned while no sensor is on
// record or the node read fails: a scrape that cannot read the nodes shows a
// gap, never a smaller number.
func (s *Server) groundtruthCountNodes(ctx context.Context) []groundtruthNodeCounts {
	rows, _, err := s.groundtruthNodeSensors(ctx)
	if err != nil {
		return nil
	}
	now := s.cfg.Now()
	if len(rows) == 0 {
		status := s.ebpfGroundtruthStatus(ctx)
		if status["state"] == "unavailable" {
			return nil
		}
		num := func(k string) uint64 {
			v, _ := status[k].(uint64)
			return v
		}
		beat, _ := status["last_heartbeat"].(string)
		at, _ := time.Parse(time.RFC3339, beat)
		byKind, _ := status["observed_by_kind"].(map[string]uint64)
		return []groundtruthNodeCounts{{live: now.Sub(at) <= groundtruthSensorGone, observed: num("observed_total"),
			dropped: num("dropped_total"), unmapped: num("dropped_unmapped"), byKind: byKind}}
	}
	out := make([]groundtruthNodeCounts, 0, len(rows))
	for _, g := range rows {
		out = append(out, groundtruthNodeCounts{node: g.Node, live: now.Sub(g.LastBeat) <= groundtruthSensorGone,
			observed: g.ObservedTotal, dropped: g.DroppedTotal, unmapped: g.DroppedUnmapped, byKind: g.ObservedByKind})
	}
	slices.SortFunc(out, func(a, b groundtruthNodeCounts) int { return strings.Compare(a.node, b.node) })
	return out
}

// promLabelValue escapes a label value as the Prometheus text format reads it:
// a backslash, a double quote and a newline. Go's %q would write a tab as \t
// and a control byte as \xNN, which that format does not accept, and one such
// byte fails the whole scrape. A node name is sensor-supplied text (a Postgres
// text column, so valid UTF-8), unlike the closed sets the other labels take.
var promLabelValue = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`).Replace

// writeEbpfGroundtruthCounters emits the sensors' cumulative counts on the
// OPERATOR-GATED scrape rather than the anonymous /healthz: publishing them
// there would be the fleet-volume disclosure /metrics is gated to prevent;
// keeping them here loses nobody anything, it just requires the credential
// every other volume series already requires. The node label is cluster
// topology and sits behind the same gate.
//
// Each wardyn_groundtruth_*_total is one counter series per node, kept while
// the node is listed (heard from in the last groundtruthSensorListed), so a
// node's series only moves up and rate() holds when another node ages out of
// the live set. wardyn_groundtruth_*_live is the gauge over the live nodes
// (heard from in the last groundtruthSensorGone), which falls when one leaves.
//
// Read off the same node rows and heartbeat /healthz reads, so the two can
// never disagree. Omitted entirely when no beat is on record (state
// "unavailable"): a deployment with no eBPF sidecar carries no dead series.
func (s *Server) writeEbpfGroundtruthCounters(ctx context.Context, w io.Writer) {
	nodes := s.groundtruthCountNodes(ctx)
	if len(nodes) == 0 {
		return
	}
	for _, f := range groundtruthCountFamilies {
		fmt.Fprintf(w, "# HELP wardyn_groundtruth_%s_total %s One series per node still listed.\n# TYPE wardyn_groundtruth_%s_total counter\n", f.name, f.help, f.name)
		var live uint64
		for _, n := range nodes {
			fmt.Fprintf(w, "wardyn_groundtruth_%s_total{node=\"%s\"} %d\n", f.name, promLabelValue(n.node), f.of(n))
			if n.live {
				live += f.of(n)
			}
		}
		fmt.Fprintf(w, "# HELP wardyn_groundtruth_%s_live %s Summed over the nodes that beat in the last 24 hours.\n# TYPE wardyn_groundtruth_%s_live gauge\nwardyn_groundtruth_%s_live %d\n",
			f.name, f.help, f.name, f.name, live)
	}
	writeGroundtruthByKind(w, nodes)
}

// writeGroundtruthByKind is the by-kind pair of families. Closed set, filtered
// BEFORE the header so a family is emitted only when it has samples. This is a
// correctness guard, not tidiness: the map keys come straight out of the
// sensor's heartbeat audit row — a component that is not the control plane —
// and %q escapes a tab as \t, a control byte as \xNN and invalid UTF-8 as a
// \u escape, none of which the Prometheus text format accepts in a label value
// (only \\, \n and \"). ONE odd byte from the sensor would be a parse error
// that fails the WHOLE scrape, taking every wardyn_* series with it —
// including the store and auth gauges an operator is paging on. It bounds
// label cardinality too, and missingGroundtruthKinds already treats
// groundtruthKinds as closed.
func writeGroundtruthByKind(w io.Writer, nodes []groundtruthNodeCounts) {
	kinds := slices.Sorted(slices.Values(groundtruthKinds))
	var counters, live strings.Builder
	liveSum := map[string]uint64{}
	for _, n := range nodes {
		for _, kind := range kinds {
			v, ok := n.byKind[kind]
			if !ok {
				continue
			}
			fmt.Fprintf(&counters, "wardyn_groundtruth_observed_by_kind_total{node=\"%s\",kind=%q} %d\n", promLabelValue(n.node), kind, v)
			if n.live {
				liveSum[kind] += v
			}
		}
	}
	for _, kind := range kinds {
		if v, ok := liveSum[kind]; ok {
			fmt.Fprintf(&live, "wardyn_groundtruth_observed_by_kind_live{kind=%q} %d\n", kind, v)
		}
	}
	if counters.Len() > 0 {
		fmt.Fprint(w, "# HELP wardyn_groundtruth_observed_by_kind_total Kernel events mapped to a run, by event kind. One series per node still listed.\n"+
			"# TYPE wardyn_groundtruth_observed_by_kind_total counter\n"+counters.String())
	}
	if live.Len() > 0 {
		fmt.Fprint(w, "# HELP wardyn_groundtruth_observed_by_kind_live Kernel events mapped to a run, by event kind, summed over the nodes that beat in the last 24 hours.\n"+
			"# TYPE wardyn_groundtruth_observed_by_kind_live gauge\n"+live.String())
	}
}

// groundtruthKinds is the set of kernel event kinds required at least once
// before ebpfGroundtruthStatus reports "healthy" when the sensor publishes a
// per-kind breakdown at all — exec and connect only. kernel.file.write (the
// sensor's third mapped kind, cmd/wardyn-tetragon-ingest/main.go's
// processLine) is DELIBERATELY excluded: sensitive.go's own allowlist filter
// means it fires only on a write to a narrow set of credential-shaped paths
// (~/.ssh, ~/.aws, ...), so a normal capture that never happens to touch one
// is not a coverage gap — requiring it made "healthy" chronically unreachable
// and stamped a spurious "partial coverage" caveat on nearly every Record
// Mode capture. observed_by_kind still reports its count when
// the sensor does see one; it just never gates the health verdict.
var groundtruthKinds = []string{
	groundtruth.ActionProcessExec,
	groundtruth.ActionNetworkConnect,
}

// missingGroundtruthKinds returns the subset of groundtruthKinds absent or
// zero in observedByKind, in a stable order.
func missingGroundtruthKinds(observedByKind map[string]uint64) []string {
	var missing []string
	for _, k := range groundtruthKinds {
		if observedByKind[k] == 0 {
			missing = append(missing, k)
		}
	}
	return missing
}

// ComponentInfo describes one pluggable seam's selection for /healthz. Runtime
// facts only: Selected is ALWAYS the actual running implementation. The
// recommended-vs-shipped split is prose and lives in docs/PLUGGABILITY.md +
// ROADMAP.md. Source is "default" or "configured".
type ComponentInfo struct {
	Selected string `json:"selected"`
	// Available lists every implementation self-registered in this build's seam
	// registry (so /healthz truthfully shows what THIS binary can run — e.g. a
	// tagless build advertises sandbox.available=[]). Empty for seams without a
	// registry (policy_engine today).
	Available []string `json:"available,omitempty"`
	Source    string   `json:"source,omitempty"`
}
