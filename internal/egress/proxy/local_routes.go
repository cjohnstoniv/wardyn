// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// Brokered LOCAL routes served by the proxy listener itself (origin-form
// only; see ServeHTTP for the security gating). SECURITY: they let the
// sandbox obtain broker-minted credentials WITHOUT ever holding the run
// token; the sandbox-supplied Authorization header is always stripped before
// injection so the sandbox can't smuggle or replace brokered credentials.
const (
	localRoutePrefix = "/wardyn/"
	// localAPIPrefix is the proxy's own API. Every route under it is answered by the proxy, or relayed to the
	// control plane on localClient (forwardToControlPlaneWith), never sent upstream through the transports where a
	// call is marked sent. So a request to it can end in no call record. A route that must send upstream does not
	// belong under it.
	localAPIPrefix = "/wardyn/v1/"

	routeMint = "/wardyn/v1/credentials/mint"
	// routeApprovalsCreate (POST, exact path) raises a tool_call hold from the
	// sandbox; routeApprovals (GET, {id} suffix) polls one.
	routeApprovalsCreate = "/wardyn/v1/approvals"
	routeApprovals       = "/wardyn/v1/approvals/"
	// routeApprovalsExpireSuffix (POST, {id}+suffix) is wardyn-toolgate's own
	// give-up signal: closes the approval it raised at its wait deadline
	// instead of leaving the row PENDING for the periodic sweep.
	routeApprovalsExpireSuffix = "/expire"
	routeRecordings            = "/wardyn/v1/recordings/"
	routeScanResults           = "/wardyn/v1/scan-results/"
	// routeSSOToken carries the AWS SSO session captured by an `aws sso login`
	// container-login run. Same brokered shape as the scan result upload.
	routeSSOToken = "/wardyn/v1/sso-token/"
	// routeAssistant carries a governed assistant run's turns, events and tool calls.
	routeAssistant = "/wardyn/v1/assistant/"
	// routeRunInputs serves a run its own inputs: {runID} is the manifest, {runID}/{inputID} the bytes.
	routeRunInputs = "/wardyn/v1/run-inputs/"
	// routeChildRuns starts a child run (POST, exact path); {id} reads one and {id}/kill kills it.
	routeChildRuns = "/wardyn/v1/runs/children"

	// rule_source values emitted for the brokered routes (audit pipeline).
	ruleSourceMint        = "brokered:mint"
	ruleSourceApprovals   = egress.RuleSourceApprovals
	ruleSourceRecordings  = "brokered:recording"
	ruleSourceScanResults = "brokered:scan-result"
	// A tool call decided by the run's own tool_rules, with no human asked.
	ruleSourceToolAllow = "policy:tool-allow"
	ruleSourceToolDeny  = "policy:tool-deny"
	ruleSourceSSOToken  = "brokered:sso-token"
	// A tool call refused because its arguments fail a tool_arg_rules rule (tool_arg_rules.go).
	ruleSourceToolArgDeny = "policy:tool-arg-deny"
	// ruleSourceArtifactMITM marks a corp artifact-registry request TLS-MITM'd
	// only to inject the operator's registry token — not an inspection path.
	ruleSourceArtifactMITM = "artifact:mitm"

	// ruleSourceCredentialReauthTimeout: the proxy parked a sandbox's AWS SSO
	// credential exchange while its owner was asked to sign in again, and
	// nobody did before the budget ended. Its own rule_source since "nobody
	// signed in" and "the credential couldn't be refreshed" have different fixes.
	//
	// Appended, not slotted beside its siblings: docs/AUDIT-ACTIONS.md cites
	// each by LINE, so inserting above rots citations.
	ruleSourceCredentialReauthTimeout = "credential:reauth-timeout"
	// ruleSourceAssistant: a brokered call of a governed assistant run.
	ruleSourceAssistant = "brokered:assistant"
	// ruleSourceRunInput: a run's own input, fetched by the server's staging before the task starts.
	ruleSourceRunInput = "brokered:run-input"
	// ruleSourceChildRun: a run starting, reading or killing its own child runs.
	ruleSourceChildRun = "brokered:child-run"

	// maxBrokeredBody caps mint/approvals forward bodies. LLM bodies are
	// unbounded (streamed) — Anthropic is the size authority there.
	maxBrokeredBody = 10 << 20 // 10 MiB
	// maxRecordingBody caps recording uploads (100 MiB is generous for a session).
	maxRecordingBody = 100 << 20
	// maxScanResultBody caps scan-result uploads, a generous DoS ceiling.
	maxScanResultBody = 8 << 20
	// Bounds for a sandbox-raised tool_call approval: the body cap is a DoS
	// ceiling over the text and the input beside it, both JSON-escaped; the
	// field caps bound what is shown to a human, and maxToolScope is wardynd's
	// own cap on a stored scope.
	maxToolApprovalBody = 512 << 10
	maxToolCmd          = 32 << 10
	maxToolScope        = 64 << 10
	maxToolName         = 128
	maxToolEnvNames     = 32

	// recordingFormatHeader, recordingFormatLog and recordingFinalHeader are internal/recording's FormatHeader,
	// FormatLog and FinalHeader: the headers wardyn-rec sets, the first to "log" on a plain-log upload and the
	// last to the part number of a cast's final upload. Spelled here so the sidecar does not link the recording
	// store; relay_flush_test.go sends recording's own spelling.
	recordingFormatHeader = "X-Wardyn-Recording-Format"
	recordingFormatLog    = "log"
	recordingFinalHeader  = "X-Wardyn-Recording-Final"
)

// handleLocalRoute dispatches an origin-form /wardyn/... request to its
// brokered handler. Unknown /wardyn/... paths are 404.
func (p *Proxy) handleLocalRoute(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	if p.handleBrokerOpRoute(w, r) {
		return
	}
	switch {
	case strings.HasPrefix(path, llmAnthropicPrefix):
		p.handleLLMAnthropic(w, r)
	case strings.HasPrefix(path, llmOpenAIPrefix):
		p.handleLLMOpenAI(w, r)
	case strings.HasPrefix(path, routeGitBroker):
		p.handleGitBroker(w, r)
	case strings.HasPrefix(path, routePATBroker):
		p.handlePATBroker(w, r)
	case strings.HasPrefix(path, routeMCPBroker):
		p.handleMCPBroker(w, r)
	case r.Method == http.MethodPost && path == routeSSHAgentClose:
		p.handleSSHAgentClose(w, r)
	case strings.HasPrefix(path, routeSSHAgent):
		p.handleSSHAgent(w, r)
	default:
		http.Error(w, "unknown brokered route", http.StatusNotFound)
	}
}

// handleBrokerOpRoute serves a request for one of the broker's own operations (mint, approvals, uploads, OTLP,
// assistant, run inputs, child runs, guest sensor, VM net report). false: the path is none of those.
func (p *Proxy) handleBrokerOpRoute(w http.ResponseWriter, r *http.Request) bool {
	path := r.URL.Path
	switch {
	case r.Method == http.MethodPost && path == routeMint:
		p.handleBrokerMint(w, r)
	case r.Method == http.MethodPost && path == routeApprovalsCreate:
		p.handleBrokerCreateApproval(w, r)
	case r.Method == http.MethodGet && strings.HasPrefix(path, routeApprovals):
		p.handleBrokerApproval(w, r)
	case r.Method == http.MethodPost && strings.HasPrefix(path, routeApprovals) && strings.HasSuffix(path, routeApprovalsExpireSuffix):
		p.handleBrokerExpireApproval(w, r)
	case r.Method == http.MethodPut && strings.HasPrefix(path, routeRecordings):
		p.handleBrokerRecording(w, r)
	case r.Method == http.MethodPut && strings.HasPrefix(path, routeScanResults):
		p.handleBrokerScanResult(w, r)
	case r.Method == http.MethodPut && strings.HasPrefix(path, routeSSOToken):
		p.handleBrokerSSOToken(w, r)
	case p.servesOTLP(r):
		p.handleBrokerOTLP(w, r)
	case strings.HasPrefix(path, routeAssistant):
		p.handleBrokerAssistant(w, r)
	case r.Method == http.MethodGet && strings.HasPrefix(path, routeRunInputs):
		p.handleBrokerRunInput(w, r)
	case path == routeChildRuns || strings.HasPrefix(path, routeChildRuns+"/"):
		p.handleBrokerChildRun(w, r)
	case path == routeGuestSensor:
		p.handleGuestSensor(w, r)
	case strings.HasPrefix(path, routeVMNetPrefix):
		p.handleVMNetReport(w, r)
	default:
		return false
	}
	return true
}

// localRoutesRefused serves none of handleLocalRoute's routes: an MCP sandbox's
// proxy wraps its forward listener with it, so the server behind it cannot raise
// approvals or take-over requests, mint, or upload through it. Every other
// request, CONNECT and absolute-URI forwards included, goes to next.
func (p *Proxy) localRoutesRefused(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL != nil && r.URL.Host == "" && strings.HasPrefix(r.URL.Path, localRoutePrefix) {
			http.Error(w, "unknown brokered route", http.StatusNotFound)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// handleBrokerMint forwards POST /wardyn/v1/credentials/mint to the control
// plane's internal mint endpoint with the run token injected. The response
// (status + body) is passed through verbatim.
//
// TRUST BOUNDARY: a grant this proxy brokers on /wardyn/gh/ is REFUSED here
// (see isBrokeredGitGrant) — that route mints the GitHub App installation
// token server-side, so handing the same token to the sandbox would defeat
// the per-repo allowlist and burn the broker's one (single-use) mint.
//
// So is every git_pat grant id of the run while the PAT broker is on (see
// isBrokeredPATGrant): /wardyn/git/ mints that PAT proxy-side, so a raw mint of
// the same grant would put it in the sandbox. The set is every git_pat row, not
// PATGrants' per-host map, which a same-host shadow, a vetoed lane or a withheld
// forge leaves without that grant. The broker's own mint goes to the control
// plane directly and never passes through here.
//
// An ssh_key never passes here either: a resident one is refused, and a
// relayed answer carrying one is withheld (relayControlPlane); the proxy's ssh
// agent signs with it instead (ssh_agent.go).
func (p *Proxy) handleBrokerMint(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBrokeredBody))
	if err != nil {
		http.Error(w, "read request body", http.StatusBadRequest)
		return
	}
	if p.isBrokeredGitGrant(body) {
		p.emitLocalDecision(r, egress.Deny, ruleSourceMint, nil)
		http.Error(w, "wardyn: this grant is brokered on "+routeGitBroker+
			"; the GitHub App installation token is minted proxy-side and never enters the sandbox",
			http.StatusForbidden)
		return
	}
	if p.isBrokeredPATGrant(body) {
		p.emitLocalDecision(r, egress.Deny, ruleSourceMint, nil)
		http.Error(w, "wardyn: this grant is brokered on "+routePATBroker+
			"; the PAT is minted proxy-side and never enters the sandbox",
			http.StatusForbidden)
		return
	}
	// A runner_resident grant is answered here, after both brokered refusals
	// and never relayed: its value is the runner's, not the control plane's.
	if m, ok := p.residentMint(body); ok {
		p.answerResidentMint(w, r, m)
		return
	}
	// The 409 body carries the approval id; a 200 mint body is not parsed for one.
	p.relayControlPlane(w, r, http.MethodPost, "/api/v1/internal/credentials/mint",
		body, r.Header.Get("Content-Type"), ruleSourceMint, approvalIDOn409)
}

// handleBrokerApproval forwards GET /wardyn/v1/approvals/{id} to the control
// plane's internal approval endpoint with the run token injected.
func (p *Proxy) handleBrokerApproval(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, routeApprovals)
	// Only a bare UUID segment is valid: parsing makes the forward path
	// structurally traversal-proof regardless of URL re-parsing behavior.
	if _, err := uuid.Parse(id); err != nil {
		http.Error(w, "invalid approval id", http.StatusNotFound)
		return
	}
	p.relayControlPlane(w, r, http.MethodGet, "/api/v1/internal/approvals/"+id,
		nil, "", ruleSourceApprovals, nil)
}

// handleBrokerExpireApproval forwards POST /wardyn/v1/approvals/{id}/expire
// to the control plane's internal expire endpoint with the run token
// injected — wardyn-toolgate's own give-up signal.
func (p *Proxy) handleBrokerExpireApproval(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, routeApprovals), routeApprovalsExpireSuffix)
	if _, err := uuid.Parse(id); err != nil {
		http.Error(w, "invalid approval id", http.StatusNotFound)
		return
	}
	p.relayControlPlane(w, r, http.MethodPost, "/api/v1/internal/approvals/"+id+"/expire",
		nil, "", ruleSourceApprovals, nil)
}

// toolApprovalRequest is the SANDBOX-facing body for POST /wardyn/v1/approvals.
//
// SECURITY: Env is a list of variable NAMES by type — the wire can't carry a
// value, so no code path could persist one; {"env":{"AWS_SECRET":"…"}} gets a
// 400, not a stored secret.
type toolApprovalRequest struct {
	Kind    string `json:"kind"`
	Payload struct {
		Tool string   `json:"tool"`
		Cmd  string   `json:"cmd"`
		Env  []string `json:"env,omitempty"`
		// Reason is a human_takeover's only field: the agent's own words to the person.
		Reason string `json:"reason,omitempty"`
		// Input is the tool's whole input, which the gate sends beside the summary (never
		// more than 32 KiB of it). Only an approve_each call reads it: it holds the
		// arguments a person approves.
		Input json.RawMessage `json:"input,omitempty"`
	} `json:"payload"`
}

// toolCallScope is the requested_scope persisted for a tool_call approval,
// what the approvals screen reads. env is the joined name list, a display
// string, never values.
type toolCallScope struct {
	Tool string `json:"tool"`
	Cmd  string `json:"cmd"`
	Env  string `json:"env,omitempty"`
	// Harness is the agent that asked, named by its toolgate credential (harnessOf),
	// never by the body: set only on a run whose agents each hold one (several agents
	// in one background run), so the approver is told which agent it is deciding for.
	Harness string `json:"harness,omitempty"`
}

// handleBrokerCreateApproval forwards POST /wardyn/v1/approvals to the
// control plane's internal approval endpoint with the run token injected —
// the sandbox-facing alias the tool-approval gate uses to park a tool call
// for a human decision.
//
// TRUST BOUNDARY: the run identity is never sandbox input — it rides the run
// token this proxy holds, which the control plane binds from its verified
// claims.
//
// Only kind "tool_call" is accepted: egress holds are raised by the PROXY
// itself (approvals.go raise()), never the sandbox, since a sandbox-minted
// egress_domain approval could open a hold for a host it was never allowed to
// reach.
func (p *Proxy) handleBrokerCreateApproval(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxToolApprovalBody))
	var body toolApprovalRequest
	if err != nil || json.Unmarshal(raw, &body) != nil {
		http.Error(w, "invalid tool approval request", http.StatusBadRequest)
		return
	}
	// `lane` names a control-plane-raised escalation. The typed re-marshal
	// below would drop it anyway, but a sandbox that tries to say it is
	// refused out loud rather than silently cleaned.
	if sandboxNamesLane(raw) {
		p.emitLocalDecision(r, egress.Deny, ruleSourceApprovals, nil)
		http.Error(w, "wardyn: a tool approval may not name a lane", http.StatusBadRequest)
		return
	}
	if body.Kind == string(types.ApprovalHumanTakeover) {
		p.raiseTakeover(w, r, body.Payload.Reason)
		return
	}
	if body.Kind != string(types.ApprovalToolCall) {
		p.emitLocalDecision(r, egress.Deny, ruleSourceApprovals, nil)
		http.Error(w, `wardyn: this route raises kind "tool_call" or "human_takeover" only; egress holds are raised proxy-side`,
			http.StatusBadRequest)
		return
	}
	scope := toolCallScope{
		Tool:    clampToolField(body.Payload.Tool, maxToolName),
		Cmd:     clampToolField(body.Payload.Cmd, maxToolCmd),
		Env:     envNames(body.Payload.Env),
		Harness: p.harnessOf(r),
	}
	// Neither tool nor command asks a human to decide about nothing.
	if scope.Tool == "" && scope.Cmd == "" {
		http.Error(w, "tool approval needs a tool or a cmd", http.StatusBadRequest)
		return
	}
	if handled := p.decideByToolRules(w, r, scope.Tool, body.Payload.Input); handled {
		return
	}
	scopeJSON, _ := json.Marshal(scope) // strings only: it cannot fail
	// An approval releases the whole call, so a call a person cannot be shown whole is refused, not asked about.
	if len(visibleText(strings.TrimSpace(body.Payload.Cmd))) > maxToolCmd || len(scopeJSON) > maxToolScope {
		p.emitLocalDecision(r, egress.Deny, ruleSourceApprovals, nil)
		http.Error(w, "wardyn: this tool call is too long to show a person whole (32 KiB at most), so it can't be approved: split it into smaller calls",
			http.StatusRequestEntityTooLarge)
		return
	}
	fwd, err := json.Marshal(struct {
		Kind           string        `json:"kind"`
		RequestedScope toolCallScope `json:"requested_scope"`
	}{Kind: string(types.ApprovalToolCall), RequestedScope: scope})
	if err != nil {
		p.httpError(w, "encode tool approval", err, http.StatusInternalServerError)
		return
	}
	// The created row's id rides the decision log so audit can join it to the approval.
	p.relayControlPlane(w, r, http.MethodPost, "/api/v1/internal/approvals",
		fwd, "application/json", ruleSourceApprovals, approvalIDAlways)
}

// raiseTakeover forwards a "Needs you" request (`wardyn needs-you <reason>`): the agent asks a person
// to take over its desktop or terminal. The scope is the clamped reason and nothing else, so the
// sandbox cannot shape anything but the sentence the person reads. It is never decided by tool
// rules: only a person can take over.
func (p *Proxy) raiseTakeover(w http.ResponseWriter, r *http.Request, reason string) {
	scope := types.TakeoverScope{Reason: clampToolField(reason, types.MaxTakeoverReason)}
	if scope.Reason == "" {
		http.Error(w, "a takeover request needs a reason", http.StatusBadRequest)
		return
	}
	fwd, err := json.Marshal(struct {
		Kind           string              `json:"kind"`
		RequestedScope types.TakeoverScope `json:"requested_scope"`
	}{Kind: string(types.ApprovalHumanTakeover), RequestedScope: scope})
	if err != nil {
		p.httpError(w, "encode takeover request", err, http.StatusInternalServerError)
		return
	}
	p.relayControlPlane(w, r, http.MethodPost, "/api/v1/internal/approvals",
		fwd, "application/json", ruleSourceApprovals, approvalIDAlways)
}

// sandboxNamesLane reports whether the body, or its payload, carries a `lane`
// key in any letter case (encoding/json matches keys case-insensitively).
func sandboxNamesLane(raw []byte) bool {
	var top map[string]json.RawMessage
	if json.Unmarshal(raw, &top) != nil {
		return false
	}
	for k, v := range top {
		if strings.EqualFold(k, "lane") {
			return true
		}
		if strings.EqualFold(k, "payload") {
			var inner map[string]json.RawMessage
			if json.Unmarshal(v, &inner) == nil {
				for ik := range inner {
					if strings.EqualFold(ik, "lane") {
						return true
					}
				}
			}
		}
	}
	return false
}

// clampToolField bounds a sandbox-supplied string for storage and marks any
// truncation honestly, since a human decides on what this renders. Control and
// format runes are spelled out first (visibleText). ToValidUTF8 drops the
// partial rune a byte-slice cut can leave behind.
func clampToolField(s string, max int) string {
	s = visibleText(strings.TrimSpace(s))
	if len(s) <= max {
		return s
	}
	return strings.ToValidUTF8(s[:max], "") + "… (truncated)"
}

// visibleText spells each control or format rune (Unicode Cc and Cf: bidi
// controls, zero-width marks, escapes) except tab and newline as \u{XXXX}, so
// the text a human reads runs in the order of its bytes.
func visibleText(s string) string {
	if !strings.ContainsFunc(s, hiddenRune) {
		return s
	}
	var b strings.Builder
	for _, r := range s {
		if hiddenRune(r) {
			fmt.Fprintf(&b, `\u{%04X}`, r)
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func hiddenRune(r rune) bool {
	return r != '\n' && r != '\t' && (unicode.Is(unicode.Cc, r) || unicode.Is(unicode.Cf, r))
}

// envNames renders the sandbox-supplied env variable NAMES for display, bounded
// in count and length. Values never reach here (see toolApprovalRequest.Env).
func envNames(names []string) string {
	if len(names) > maxToolEnvNames {
		names = names[:maxToolEnvNames]
	}
	out := make([]string, 0, len(names))
	for _, n := range names {
		if n = clampToolField(n, maxToolName); n != "" {
			out = append(out, n)
		}
	}
	return strings.Join(out, ", ")
}

// handleBrokerRecording forwards PUT /wardyn/v1/recordings/{runID} to the
// control plane's internal recording-upload endpoint with the run token
// injected. The control plane rejects cross-run uploads (403: token run id
// must match the path run id), so the sandbox can deliver ONLY its own cast —
// the multi-node-safe delivery path that replaces the shared volume (which
// leaked recordings across same-uid agent containers).
//
// A long run's cast arrives in parts (wardyn-rec's tail upload): part 1 on the
// bare route, part n >= 2 on /{runID}/parts/{n}. A part number that is not
// canonical decimal >= 2, or is above types.RecordingMaxParts, never reaches
// the control plane.
func (p *Proxy) handleBrokerRecording(w http.ResponseWriter, r *http.Request) {
	const cpPrefix = "/api/v1/internal/recordings/"
	id, part, isPart := strings.Cut(strings.TrimPrefix(r.URL.Path, routeRecordings), "/parts/")
	cpPath := cpPrefix + id
	if isPart {
		n, err := strconv.Atoi(part)
		if err != nil || n < 2 || strconv.Itoa(n) != part {
			http.Error(w, "invalid recording part", http.StatusNotFound)
			return
		}
		if n > types.RecordingMaxParts {
			p.emitLocalDecision(r, egress.Deny, ruleSourceRecordings, nil)
			http.Error(w, "recording exceeds its part limit", http.StatusRequestEntityTooLarge)
			return
		}
		cpPath += "/parts/" + part
	}
	p.forwardBrokeredUpload(w, r, id, cpPath, ruleSourceRecordings, "read recording body", maxRecordingBody)
}

// forwardBrokeredUpload is the shared PUT-upload path for the brokered
// recording/scan-result routes: validate the {runID} the caller
// took from the path, read the capped body, forward it to cpPath with the run
// token injected, emit the decision, and pass the response through verbatim.
// The sandbox query string is deliberately NOT forwarded — the run→workspace
// linkage comes from trusted control-plane state, never sandbox input.
func (p *Proxy) forwardBrokeredUpload(w http.ResponseWriter, r *http.Request, id, cpPath, ruleSource, readErrMsg string, maxBody int64) {
	if _, err := uuid.Parse(id); err != nil {
		http.Error(w, "invalid run id", http.StatusNotFound)
		return
	}
	// Read past the cap to distinguish a complete body from a truncated prefix.
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
	if err != nil {
		http.Error(w, readErrMsg, http.StatusBadRequest)
		return
	}
	if int64(len(body)) > maxBody {
		p.emitLocalDecision(r, egress.Deny, ruleSource, nil)
		http.Error(w, "upload exceeds size limit", http.StatusRequestEntityTooLarge)
		return
	}
	p.relayControlPlane(w, r, http.MethodPut, cpPath, body,
		r.Header.Get("Content-Type"), ruleSource, nil)
}

// handleBrokerScanResult forwards PUT /wardyn/v1/scan-results/{runID} to the
// control plane's internal scan-result-upload endpoint, the exact sibling of
// handleBrokerRecording. TRUST BOUNDARY: a governed scan run can deliver ONLY
// its own facts, cross-run uploads being control-plane rejected.
func (p *Proxy) handleBrokerScanResult(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, routeScanResults)
	p.forwardBrokeredUpload(w, r, id, "/api/v1/internal/scan-results/"+id,
		ruleSourceScanResults, "read scan result body", maxScanResultBody)
}

// handleBrokerRunInput forwards GET /wardyn/v1/run-inputs/{runID} (the manifest) and
// /wardyn/v1/run-inputs/{runID}/{inputID} (the bytes) to the control plane's internal route with the run token
// injected. Both parts must parse as UUIDs, so the forwarded path cannot be traversed; the control plane refuses a
// run id that is not the token's. A proxy of a run created without inputs (Config.RunInputs) answers 404 and never
// reaches the control plane.
func (p *Proxy) handleBrokerRunInput(w http.ResponseWriter, r *http.Request) {
	if !p.runInputs {
		http.Error(w, "unknown brokered route", http.StatusNotFound)
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, routeRunInputs)
	parts := strings.Split(rest, "/")
	if len(parts) > 2 {
		http.Error(w, "invalid run input path", http.StatusNotFound)
		return
	}
	for _, part := range parts {
		if _, err := uuid.Parse(part); err != nil {
			http.Error(w, "invalid run input path", http.StatusNotFound)
			return
		}
	}
	p.relayControlPlane(w, r, http.MethodGet, "/api/v1/internal/run-inputs/"+rest, nil, "", ruleSourceRunInput, nil)
}

// handleBrokerSSOToken forwards PUT /wardyn/v1/sso-token/{runID} to the
// control plane's internal sso-token endpoint, the exact sibling of
// handleBrokerScanResult. Carries the AWS SSO session wardyn-aws-sso captured
// in the sandbox back to the control plane.
func (p *Proxy) handleBrokerSSOToken(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, routeSSOToken)
	p.forwardBrokeredUpload(w, r, id, "/api/v1/internal/sso-token/"+id,
		ruleSourceSSOToken, "read sso token body", maxScanResultBody)
}

// forwardToControlPlane builds and sends a request to the control plane,
// injecting the run token as Authorization. The control-plane host is
// resolved and IP-vetted once, pinned on the request context so the shared
// transport dials it directly. SECURITY: the inbound sandbox Authorization is
// never carried here — constructed fresh with only the run token set.
func (p *Proxy) forwardToControlPlane(ctx context.Context, method, path string, body []byte, contentType string) (*http.Response, error) {
	hdr := http.Header{}
	if contentType != "" {
		hdr.Set("Content-Type", contentType)
	}
	return p.forwardToControlPlaneWith(ctx, method, path, body, hdr)
}

// forwardToControlPlaneWith is forwardToControlPlane with the request's headers given whole. The
// run token is set last, so no header in hdr can stand in for it.
func (p *Proxy) forwardToControlPlaneWith(ctx context.Context, method, path string, body []byte, hdr http.Header) (*http.Response, error) {
	if p.controlPlaneURL == "" {
		return nil, fmt.Errorf("control plane url not configured")
	}
	// TRUST BOUNDARY: the control-plane URL is TRUSTED operator configuration,
	// not an agent-chosen target, and legitimately resolves to a
	// private-network address — the agent-SSRF private-IP guard must NOT
	// apply here. Still resolve+pin the IP so the dial can't be re-pointed
	// mid-request.
	target, err := p.resolveTrustedURL(p.controlPlaneURL)
	if err != nil {
		return nil, err
	}
	var rdr io.Reader
	if body != nil {
		rdr = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(
		context.WithValue(ctx, vettedIPKey{}, target),
		method, p.controlPlaneURL+path, rdr)
	if err != nil {
		return nil, err
	}
	for k, vs := range hdr {
		req.Header[k] = vs
	}
	// Inject the run token ONLY toward the control plane.
	req.Header.Set("Authorization", "Bearer "+p.runToken.Get())
	client := p.localClient
	if hdr.Get(headerGuestSensorProxy) != "" {
		// The proxy key goes to the control plane and nowhere else: a redirect is an answer, never followed.
		c := *client
		c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		client = &c
	}
	return client.Do(req)
}

// reqOf builds the egress.Request every handler-side emitter records.
// Paired with decisionLog (policy.go), which wraps it into a DecisionLog.
func (p *Proxy) reqOf(r *http.Request, host string, port int) egress.Request {
	return egress.Request{AuditReservation: spoolTicket(r.Context()),
		Reserved: reservationOf(r.Context()),
		Call:     callOf(r.Context()),
		RunID:    p.runID,
		Host:     host,
		Port:     port,
		Method:   strings.ToUpper(r.Method),
		Path:     r.URL.Path,
		Time:     p.now(),
		Relayed:  p.relayLane(r.Context()),
		TLS:      tlsEvidenceOf(r.Context()),
	}
}

// resolveTrustedURL resolves the host of a TRUSTED rawURL (the
// operator-configured control-plane endpoint) to a pinned "ip:port" dial
// target WITHOUT applying the private/reserved-IP denial, unlike vetURL.
// Still pins a single IP (TOCTOU/DNS-rebinding guard). Fails closed on any
// unparseable URL or unresolvable host.
func (p *Proxy) resolveTrustedURL(rawURL string) (string, error) {
	host, port, err := hostPortFromURL(rawURL)
	if err != nil {
		return "", err
	}
	h := strings.TrimSuffix(strings.ToLower(host), ".")
	if h == "" {
		return "", fmt.Errorf("trusted url %q has empty host", rawURL)
	}
	// Literal IP: pin directly (no denial — trusted destination).
	if ip := net.ParseIP(h); ip != nil {
		return net.JoinHostPort(ip.String(), strconv.Itoa(port)), nil
	}
	res := p.res
	if res == nil {
		res = netResolver{}
	}
	ips, err := res.LookupIP(h)
	if err != nil {
		return "", fmt.Errorf("resolve trusted host %q: %w", h, err)
	}
	if len(ips) == 0 {
		return "", fmt.Errorf("trusted host %q resolved to no addresses", h)
	}
	return net.JoinHostPort(ips[0].String(), strconv.Itoa(port)), nil
}

// hostPortFromURL extracts the lowercased host and port from a base URL,
// defaulting the port from the scheme (http=80, https=443).
func hostPortFromURL(rawURL string) (host string, port int, err error) {
	u := rawURL
	scheme := ""
	if i := strings.Index(u, "://"); i >= 0 {
		scheme = strings.ToLower(u[:i])
		u = u[i+3:]
	}
	// Strip any path/query — only the authority matters.
	if i := strings.IndexAny(u, "/?#"); i >= 0 {
		u = u[:i]
	}
	if u == "" {
		return "", 0, fmt.Errorf("url %q has no host", rawURL)
	}
	defaultPort := 80
	if scheme == "https" {
		defaultPort = 443
	}
	host, port = splitHostPort(u, defaultPort)
	if host == "" {
		return "", 0, fmt.Errorf("url %q has empty host", rawURL)
	}
	return host, port, nil
}

// recordingPartOf is the part number a recordings control-plane path names: n for .../parts/n, else 1.
// handleBrokerRecording has already validated the part, so an unparsable one cannot reach here.
func recordingPartOf(cpPath string) int {
	_, part, isPart := strings.Cut(cpPath, "/parts/")
	if !isPart {
		return 1
	}
	n, err := strconv.Atoi(part)
	if err != nil {
		return 0
	}
	return n
}

// relayControlPlane is the shared tail of every brokered sandbox->control-plane
// route: forward with the run token injected, capture the capped response
// body, emit the brokered decision, and pass the response through verbatim.
// A forward error is a Deny row plus a 502. idOf, when non-nil, derives the
// approval id the decision row carries.
func (p *Proxy) relayControlPlane(w http.ResponseWriter, r *http.Request, method, path string,
	body []byte, contentType, ruleSource string, idOf func(status int, body []byte) *uuid.UUID) {
	hdr := http.Header{}
	if contentType != "" {
		hdr.Set("Content-Type", contentType)
	}
	if ruleSource == ruleSourceRecordings && r.Header.Get(recordingFormatHeader) == recordingFormatLog {
		// The recorder says its body is a plain log, and the server believes it over a guess
		// from the first bytes (internal/api's recording upload). Only that value is carried.
		hdr.Set(recordingFormatHeader, recordingFormatLog)
	}
	if ruleSource == ruleSourceRecordings {
		// The recorder's final-upload mark, carried only when it names the part this path names (1 on
		// the bare route): the server seals the recording there, so a mark for any other part, or one
		// not in canonical decimal, is dropped and the upload goes on without it.
		if v := r.Header.Get(recordingFinalHeader); v != "" && v == strconv.Itoa(recordingPartOf(path)) {
			hdr.Set(recordingFinalHeader, v)
		}
	}
	resp, err := p.forwardToControlPlaneWith(r.Context(), method, path, body, hdr)
	if err != nil {
		p.emitLocalDecision(r, egress.Deny, ruleSource, nil)
		p.httpError(w, "control plane error", err, http.StatusBadGateway)
		return
	}
	defer func() { _ = resp.Body.Close() }()
	respBody, readErr := readWholeAnswer(resp.Body)
	if readErr != nil {
		p.emitLocalDecision(r, egress.Deny, ruleSource, nil)
		p.httpError(w, "control plane error", readErr, http.StatusBadGateway)
		return
	}
	var approvalID *uuid.UUID
	if idOf != nil {
		approvalID = idOf(resp.StatusCode, respBody)
	}
	decision, cause := decisionForStatus(resp.StatusCode), ""
	if ruleSource == ruleSourceRecordings && decision == egress.Deny {
		// The organisation's own refusal reason (recording_off, relay_route_refused, ...), so the
		// row says why a cast was not kept rather than only that the upload failed.
		cause = orgRefusalReason(respBody)
	}
	// An ssh_key's private key stays in this proxy: its ssh agent signs with
	// it, and a raw mint answer carrying one, or one this proxy cannot read
	// as another kind, is withheld from the sandbox.
	if ruleSource == ruleSourceMint && resp.StatusCode == http.StatusOK && mintAnswerWithheld(respBody) {
		p.emitLocalDecision(r, egress.Deny, ruleSource, nil)
		http.Error(w, sshKeyMintRefused, http.StatusForbidden)
		return
	}
	p.emitLocalDecisionCause(r, decision, ruleSource, approvalID, cause)
	passThrough(w, resp, respBody)
}

// orgRefusalReason is the reason token of a control-plane error body, "" when it carries none. Only a
// snake_case token is kept: the body is the organisation's, and the row is no place for its prose.
func orgRefusalReason(body []byte) string {
	var m struct {
		Reason string `json:"reason"`
	}
	if json.Unmarshal(body, &m) != nil || len(m.Reason) > 64 || !reasonToken.MatchString(m.Reason) {
		return ""
	}
	return m.Reason
}

var reasonToken = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)

// readWholeAnswer reads a control-plane answer whole, or returns no bytes at all. An answer cut short or
// over the cap is never relayed in part: a mint's private key can come before the fields that would have
// identified it as one, so nothing downstream ever sees a partial body.
func readWholeAnswer(body io.Reader) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(body, maxBrokeredBody+1))
	if err != nil {
		return nil, err
	}
	if len(b) > maxBrokeredBody {
		return nil, fmt.Errorf("control-plane answer over %d bytes", maxBrokeredBody)
	}
	return b, nil
}

// approvalIDOn409 reads the approval id only out of a 409 (mint pending/denied).
func approvalIDOn409(status int, body []byte) *uuid.UUID {
	if status != http.StatusConflict {
		return nil
	}
	return extractApprovalID(body)
}

// approvalIDAlways reads the approval id out of any response body.
func approvalIDAlways(_ int, body []byte) *uuid.UUID { return extractApprovalID(body) }

// relay streams an upstream response back to the client verbatim, scrubbed
// when Config.ScrubResponses is set, flushing each chunk as it arrives
// (flushRelay): a model's event stream reaches the agent as it is written,
// not when a buffer fills. The streaming sibling of passThrough, which writes
// an already-captured body.
func (p *Proxy) relay(w http.ResponseWriter, resp *http.Response) {
	w, done := p.scrubbed(w, resp)
	defer done()
	flushRelay(w, resp)
}

// passThrough writes a forwarded control-plane response verbatim: status code
// and body, with hop-by-hop headers stripped.
func passThrough(w http.ResponseWriter, resp *http.Response, body []byte) {
	dst := w.Header()
	copyHeader(dst, resp.Header)
	removeHopByHop(dst)
	// The captured body length is authoritative; drop any upstream
	// Content-Length that may not match after capping.
	dst.Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(body)
}

// decisionForStatus maps a forwarded control-plane status to an egress
// decision: 2xx is allow, anything else deny (a 409 pending is deny here;
// the approval_id is carried separately so audit can correlate).
func decisionForStatus(status int) egress.Decision {
	if status >= 200 && status < 300 {
		return egress.Allow
	}
	return egress.Deny
}

// extractApprovalID pulls the approval id out of a control-plane body: the
// "approval_id" a 409 pending carries, or the "id" of a row the approvals POST
// just created. Best-effort: a malformed body yields nil.
func extractApprovalID(body []byte) *uuid.UUID {
	var m struct {
		ApprovalID string `json:"approval_id"`
		ID         string `json:"id"`
	}
	if err := json.Unmarshal(body, &m); err != nil {
		return nil
	}
	if m.ApprovalID == "" {
		m.ApprovalID = m.ID
	}
	if m.ApprovalID == "" {
		return nil
	}
	id, err := uuid.Parse(m.ApprovalID)
	if err != nil {
		return nil
	}
	return &id
}

// emitLocalDecision records a DecisionLog for a brokered local route that
// FORWARDS TO THE CONTROL PLANE, whose host/port are the recorded upstream.
//
// The two broker routes that re-originate to a forge must NOT use it: they
// have their own emitters recording the forge they actually dialled
// (emitGitDecision, emitPATDecision); logging those through here would make a
// clone of one forge indistinguishable from a mint or another forge's clone.
func (p *Proxy) emitLocalDecision(r *http.Request, decision egress.Decision, ruleSource string, approvalID *uuid.UUID) {
	p.emitLocalDecisionCause(r, decision, ruleSource, approvalID, "")
}

// emitLocalDecisionCause is emitLocalDecision with the row's Cause.
func (p *Proxy) emitLocalDecisionCause(r *http.Request, decision egress.Decision, ruleSource string, approvalID *uuid.UUID, cause string) {
	if p.sink == nil {
		return
	}
	host, port, _ := hostPortFromURL(p.controlPlaneURL)
	log := decisionLog(p.reqOf(r, host, port), decision, ruleSource)
	log.ApprovalID, log.Cause = approvalID, cause
	p.sink.emit(log)
}
