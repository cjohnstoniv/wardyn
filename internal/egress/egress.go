// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Package egress defines the proxy decision model shared by
// cmd/wardyn-proxy and the control plane's policy/approval wiring.
//
// Invariants:
//   - Default deny. An empty policy allows nothing.
//   - DeniedDomains always beats AllowedDomains.
//   - Private/link-local/metadata IPs are unconditionally denied (DNS
//     rebinding guard), regardless of policy.
//   - Every decision (allow/deny/pending) emits a structured decision log.
//   - Credential injection happens here, proxy-side, and injection rules
//     never widen egress: a host must independently pass the allowlist.
package egress

import (
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
)

// Decision is the outcome of one egress policy evaluation.
type Decision string

const (
	Allow Decision = "allow"
	Deny  Decision = "deny"
	// Pending means the request was held and an egress_domain ApprovalRequest
	// was raised (first-use approval flow). Its wire value is the verb the
	// audit action carries (egress.hold), not the approval's state.
	Pending Decision = "hold"
	// CallEnded marks a call-end record: how a call the proxy sent went, never a decision. An older control plane
	// that does not know Call writes it as an egress.call.end row ("egress." + decision) and never as activity.
	CallEnded Decision = "call.end"
)

// Request is one normalized outbound attempt observed at the proxy.
type Request struct {
	// AuditReservation is proxy-local admission state, never a wire authority.
	AuditReservation uuid.UUID `json:"-"`
	RunID            uuid.UUID
	Host             string // lowercased hostname, no port
	Port             int
	Method           string // HTTP method, or "CONNECT" for tunneled TLS
	Path             string // empty for CONNECT (hostname-only visibility)
	Time             time.Time
	// Relayed: the request came in on a VM run's relay listener, so it is a guest flow that did not use the
	// run's proxy settings (the guest OS's own services, apps that ignore HTTPS_PROXY). Never idle activity.
	// It stays inside the proxy process and is never on the wire: a control plane that decodes runner records
	// strictly would refuse a new key from a runner upgraded first.
	Relayed bool `json:"-"`
	// Call is the call span of the sandbox request this row is about, proxy-local and never sent: rows written
	// after the request was first sent upstream carry its id (DecisionLog.SpanID). Nil when the run is not traced,
	// its sink takes no call records, or the row is not about one sandbox request.
	Call *CallSpan `json:"-"`
	// TLS is the key-exchange evidence of the connections this request crossed, proxy-local and never sent:
	// the sink lifts it into DecisionLog.AgentTLSGroup and OriginTLSGroup. Nil outside a terminated tunnel.
	TLS *TLSEvidence `json:"-"`
	// Reserved is where the control-plane record kept for this request before it was sent is noted, shared by every
	// row the request writes, proxy-local and never sent: the sink lifts its id into DecisionLog.Reservation when
	// it emits the row. Nil when the run reserves nothing.
	Reserved *Reservation `json:"-"`
}

// Reservation holds the id of the record the control plane kept for a request before the proxy sent it. A row is
// built before the send and emitted after it, so the id is read when the row is emitted.
type Reservation struct{ id atomic.Pointer[uuid.UUID] }

// Set records id as the latest reservation of the request.
func (r *Reservation) Set(id uuid.UUID) {
	if r != nil {
		r.id.Store(&id)
	}
}

// ID is the latest reservation recorded, uuid.Nil when there is none or r is nil.
func (r *Reservation) ID() uuid.UUID {
	if r == nil {
		return uuid.Nil
	}
	if id := r.id.Load(); id != nil {
		return *id
	}
	return uuid.Nil
}

// DecisionLog is the structured record streamed to the control plane for
// every decision. It feeds both audit and the first-use approval queue.
type DecisionLog struct {
	Request    Request    `json:"request"`
	Decision   Decision   `json:"decision"`
	RuleSource string     `json:"rule_source"` // "policy" | "approval:<id>" | "builtin:private-ip" | "builtin:resolve-failed" | ...
	ApprovalID *uuid.UUID `json:"approval_id,omitempty"`
	// Reservation is the id of the egress.reserve row the send was reserved under; absent on a send that was not
	// must-record, and on a run whose proxy does not reserve.
	Reservation *uuid.UUID `json:"reservation,omitempty"`
	// GivenBackUse marks an allow released by a once approval the proxy had given back (refundOnce): the request
	// it describes is the second use of that approval, and the failure rows it leaves name the approval. It stays
	// inside the proxy process and is never on the wire.
	GivenBackUse bool `json:"-"`
	// Cause is the masked, topology-redacted sentence naming WHY a builtin
	// dial-shaped refusal happened and at what STAGE (TCP dial, TLS
	// handshake, upstream-proxy CONNECT). It runs through the same masking
	// passes a sandbox-facing error body does before reaching this field.
	// Three other rows carry one, each a fixed sentence and not a stage plus
	// an error text: builtin:upstream-protocol-mismatch (that round trip
	// COMPLETED, so it names the protocol answered), builtin:tunnel-failed
	// (what ended a CONNECT tunnel after its 200) and a
	// builtin:resolve-failed written with an upstream proxy configured (the
	// name is bypassed and did not resolve at the proxy). A
	// policy:tool-allow/policy:tool-deny row carries the quoted tool name the
	// run's tool_rules answered. A brokered:llm deny whose credential could
	// not be refreshed carries that masked refusal. A brokered:recording deny
	// carries the organisation's refusal reason token (recording_off). A
	// private-address refusal that site_config.internal_hosts can lift
	// (builtin:private-ip, or a brokered git lane's vet) carries the lift
	// sentence naming the host and the range block, never the address. Empty
	// on every other decision.
	Cause string `json:"cause,omitempty"`
	// Via names the CLASS of hop that carried the request, or that a refusal
	// attempted ("upstream-proxy" or "direct"), never an address — Cause's
	// redaction pass exists to strip that, and Via must not reopen the hole.
	// It rides every row that has a Cause, and every allow that followed a
	// forward dial. An allow that dialled nothing (the CONNECT allow of a
	// tunnel the proxy terminates itself) has none.
	Via string `json:"via,omitempty"`
	// UpstreamFault names the AWS error class when Bedrock's data plane
	// refused a call the proxy ALLOWED and relayed, or "recovered" on the
	// first clean call after such a refusal. Read off the response status
	// and x-amzn-ErrorType header only, never a body.
	UpstreamFault string `json:"upstream_fault,omitempty"`
	// Scan, when non-nil, carries the OUTBOUND content-inspection summary for
	// an LLM route decision. A tunneled-opaque LLM CONNECT is recorded as
	// scanned=false ("bypass") so audit cannot imply coverage it lacks.
	Scan *ScanSummary `json:"scan,omitempty"`
	// Repeat, when non-zero, marks this row as the SUMMARY of a streak of
	// IDENTICAL refusals the proxy answered from a memo instead of
	// re-deciding, counting attempts refused without a row of their own. It
	// always arrives as a NEW row: the audit chain is append-only and a
	// recorded decision is never rewritten.
	Repeat int `json:"repeat,omitempty"`
	// Flow is wardyn-vmnet's id for the guest TCP flow a desktop VM's row is
	// about, so the proxy's decision and the relay's own log line join. Empty
	// on every container run's row.
	Flow string `json:"flow,omitempty"`
	// PortRule is "dry_run" on an allow the port rule would have refused had
	// it been on (WARDYN_EGRESS_PORT_RULE=dry_run): the dry run's list of the
	// non-web ports runs use. Empty on every other row.
	PortRule string `json:"port_rule,omitempty"`
	// Candidate, on an allow of a run whose unit has a candidate allowlist, says which revision of the list
	// the request was checked against and how it fared. A candidate labels the allow and never changes it.
	// Nil on every other row, and on every row of a run whose unit has none.
	Candidate *CandidateVerdict `json:"candidate,omitempty"`
	// Refusal, on a deny row, says whose refusal it was: Wardyn's, a peer outside it, or
	// unknown. Nil on every allow and on every deny the proxy does not classify.
	Refusal *Refusal `json:"refusal,omitempty"`
	// MatchedRule is the tool_rules key that answered a policy:tool-allow or
	// policy:tool-deny row: the tool or "*", prefixed "<harness>:" under
	// per-harness rules. Empty on every other row.
	MatchedRule string `json:"matched_rule,omitempty"`
	// GatewayCallID is the id the proxy sent in X-Wardyn-Call-Id on one attempt to a
	// model gateway route (or to an MCP server on a run that has such a route), so
	// the gateway's access log and this row join on it. Made by the proxy for every
	// attempt, never taken from the sandbox. Empty on every row of a run with no
	// gateway route, and on every row for a host that is neither.
	GatewayCallID string `json:"gateway_call_id,omitempty"`
	// GatewayRequestID is the id the gateway, or the provider behind it, assigned to that
	// attempt, read from the answer's request-id, x-request-id or x-amzn-requestid header
	// only (never the sandbox's request), so the provider's own log and this row join on
	// it. Set on the rows of an attempt that was answered, and only when the id is at most
	// 128 printable ASCII characters. Empty on every other row, including every opaque tunnel.
	GatewayRequestID string `json:"gateway_request_id,omitempty"`
	// SpanID is the call span the request was sent under, 16 lowercase hex. Set on rows written
	// after the first send of a traced run's request.
	SpanID string `json:"span_id,omitempty"`
	// Call, with Decision CallEnded, makes this record a call span (audit action egress.call.end), not a decision.
	Call *CallEnd `json:"call,omitempty"`
	// Usage, when non-nil, makes this row a model call's token counts (rule source
	// llm:usage), sent once the answer has been relayed. It is not an egress
	// decision: the call's own allow row was sent before the answer.
	Usage *ModelUsage `json:"usage,omitempty"`
	// PolicyVersion is the engine and Rego bundle version ("opa:wardyn-egress/1+<digest of the bundle>") of a proxy
	// that runs the embedded OPA engine (WARDYN_POLICY_EVALUATOR=opa), on each egress decision row it writes. It
	// names the bundle the proxy was started with, whichever layer decided the row. Empty on every row of a
	// proxy on the builtin evaluator.
	PolicyVersion string `json:"policy_version,omitempty"`
	// ModelTunnel marks the allow of a CONNECT the proxy tunnelled opaquely to a model host: a model call it
	// could not read, whether or not content inspection is on. Absent on every other row.
	ModelTunnel bool `json:"model_tunnel,omitempty"`
	// DNS, when non-nil, makes this row one DNS query from the run's sandbox,
	// written as run.dns.query and never as an egress decision.
	DNS *DNSQuery `json:"dns,omitempty"`
	// GitTransfer, when non-nil, makes this row the byte counts of one brokered git request the forge answered,
	// written as egress.git.transfer once the answer's relay ended. It is not a decision: the request's allow row
	// was written before the answer.
	GitTransfer *GitTransfer `json:"git_transfer,omitempty"`
	// AgentTLSGroup and OriginTLSGroup are the key-exchange groups negotiated on the two legs of this request's
	// connections, each as crypto/tls names it (X25519MLKEM768, X25519, ...), TLSGroupPlaintext for a leg without
	// TLS, or TLSGroupUnknown for a leg the proxy did not observe (a tunnel it did not terminate, an https response with
	// no TLS state). Absent on rows about no connection, and on a runner spool record below version 3: its digest is
	// fixed by what older runners replay.
	AgentTLSGroup  string `json:"agent_tls_group,omitempty"`
	OriginTLSGroup string `json:"origin_tls_group,omitempty"`
}

// The verdicts of a candidate allowlist on an allowed request.
const (
	// CandidateListed: the host check allowed the request and the candidate matches it.
	CandidateListed = "listed"
	// CandidateWouldDeny: the host check allowed it and the candidate does not match it.
	CandidateWouldDeny = "would_deny"
	// CandidateBrokered: a Wardyn broker allowed it on a route the host allowlist does not decide.
	CandidateBrokered = "brokered"
)

// CandidateVerdict is the revision of a unit's candidate allowlist (ListRevision) and the verdict on one allow.
type CandidateVerdict struct {
	Rev     string `json:"rev"`
	Verdict string `json:"verdict"`
}

// DNSQuery is one DNS query a run's sandbox asked and what it was told. Name is
// empty when its spelling was refused. Via says who answered: "vm_relay" (a VM
// guest's relay, from its own name table) or "proxy" (the run proxy's listener,
// which refuses every query except AAAA for its own name, and records the rest). Neither looks
// anything up.
type DNSQuery struct {
	Name    string `json:"name,omitempty"`
	Type    string `json:"type"`
	Outcome string `json:"outcome"` // answered | refused | prep_refused
	Cause   string `json:"cause,omitempty"`
	Answer  string `json:"answer,omitempty"` // the synthetic address of an answered A query
	Via     string `json:"via"`
	Repeat  int    `json:"repeat,omitempty"`
}

// DNSQueryAction is the audit action of a DNS query row.
const DNSQueryAction = "run.dns.query"

// AuditFields adds q's fields to a run.dns.query row's data.
func (q *DNSQuery) AuditFields(data map[string]any) {
	data["name"], data["type"], data["outcome"], data["via"] = q.Name, q.Type, q.Outcome, q.Via
	if q.Cause != "" {
		data["cause"] = q.Cause
	}
	if q.Answer != "" {
		data["answer"] = q.Answer
	}
	if q.Repeat > 0 {
		data["repeat"] = q.Repeat
	}
}

// AuditOutcome is the row's outcome: success for an answered query, denied for a refused one.
func (q *DNSQuery) AuditOutcome() string {
	if q.Outcome == "answered" {
		return "success"
	}
	return "denied"
}

// GitTransfer is the byte counts of one brokered git request the forge answered. BytesOut is the request-body
// bytes the proxy sent the forge, every attempt of the request included. BytesIn is the answer-body bytes the
// proxy read from the forge, which a later filter may shrink before the run sees them. Ending is
// GitTransferComplete when the answer was read to its end, else GitTransferCut.
type GitTransfer struct {
	BytesOut int64  `json:"bytes_out"`
	BytesIn  int64  `json:"bytes_in"`
	Ending   string `json:"ending"`
}

// The endings of a git transfer.
const (
	GitTransferComplete = "complete"
	GitTransferCut      = "cut"
)

// GitTransferAction is the audit action of a git transfer row.
const GitTransferAction = "egress.git.transfer"

// AuditFields adds t's fields to an egress.git.transfer row's data.
func (t *GitTransfer) AuditFields(data map[string]any) {
	data["bytes_out"], data["bytes_in"], data["ending"] = t.BytesOut, t.BytesIn, t.Ending
}

// AuditOutcome is the row's outcome: success for an answer read to its end, failure for a relay that stopped early.
func (t *GitTransfer) AuditOutcome() string {
	if t.Ending == GitTransferComplete {
		return "success"
	}
	return "failure"
}

// ModelUsage is one model call's token counts, read from the provider's own
// answer and never estimated. Numbers, a model name and a host only: no
// content, no headers. Counts are as the provider reports them: Anthropic and
// Bedrock Input excludes cache tokens, OpenAI Input includes cached tokens.
type ModelUsage struct {
	// CallID is minted by the proxy for each attempt; the store keeps one row per id.
	CallID     uuid.UUID `json:"call_id"`
	Vendor     string    `json:"vendor"` // the answer's dialect: anthropic | openai | bedrock | ollama
	Host       string    `json:"host"`
	Model      string    `json:"model,omitempty"`
	Input      int64     `json:"input_tokens"`
	Output     int64     `json:"output_tokens"`
	CacheRead  int64     `json:"cache_read_tokens"`
	CacheWrite int64     `json:"cache_write_tokens"`
	Reasoning  int64     `json:"reasoning_tokens"`
	State      string    `json:"state"`            // counted | partial | uncounted
	Reason     string    `json:"reason,omitempty"` // why a call is partial or uncounted
}

// CallEnd is one call span: a request the run proxy sent upstream on the sandbox's behalf, recorded once the proxy's
// handler for it returned. The record's Request names only the host, port and method of the request's first
// authorized decision row, and never a path. Every time is the proxy's clock.
type CallEnd struct {
	SpanID       string      `json:"span_id"`                 // the proxy's random id; DecisionLog.SpanID on the request's rows
	Context      string      `json:"context"`                 // a CallContext*
	StartedAt    time.Time   `json:"started_at"`              // the proxy took the sandbox's request
	SentAt       time.Time   `json:"sent_at"`                 // the first send upstream began
	AnsweredAt   *time.Time  `json:"answered_at,omitempty"`   // the relayed answer's headers arrived (the last answer)
	EndedAt      time.Time   `json:"ended_at"`                // the handler returned
	Status       int         `json:"status,omitempty"`        // the relayed answer's status; 0 when none came
	Ending       string      `json:"ending"`                  // a CallEnding*
	Stream       bool        `json:"stream,omitempty"`        // the answer was an event stream
	RequestModel string      `json:"request_model,omitempty"` // a metered call's model as the request named it, cut to 256 bytes
	Tool         string      `json:"tool,omitempty"`          // the one tool an MCP tools/call named
	Usage        *ModelUsage `json:"usage,omitempty"`         // a metered call's counts, as its llm:usage row carries them
}

const (
	CallContextRun       = "run"       // no traceparent: the proxy sent its own, a child of the run span
	CallContextMalformed = "malformed" // an unparseable traceparent, or several: replaced by the proxy's
	CallContextSigned    = "signed"    // an unparseable traceparent the sandbox's own signature covers: sent unchanged
	CallContextSandbox   = "sandbox"   // a valid traceparent in the run's trace: sent unchanged
	CallContextForeign   = "foreign"   // a valid traceparent in another trace: sent unchanged

	CallEndingComplete = "complete" // the answer was read to its end and relayed, or an upgraded connection closed
	CallEndingCut      = "cut"      // the answer's body was closed before its end
	CallEndingError    = "error"    // no answer: the send failed
	CallEndingRefused  = "refused"  // an answer came and the proxy withheld it (a deny row followed the send)
)

// ScanSummary is the CONTENT-FREE summary of one LLM content-inspection pass.
// It NEVER carries raw matched bytes; ScanFinding.Sample is always a masking
// placeholder. This is what lands in the append-only, SIEM-fanned audit log, so
// it must not become a durable copy of a secret.
type ScanSummary struct {
	Scanned    bool          `json:"scanned"`
	Coverage   string        `json:"coverage"`              // "inspectable" | "tunneled-opaque"
	Mode       string        `json:"mode,omitempty"`        // "alert" | "block"
	Action     string        `json:"action"`                // "alert" | "block" | "skip" | "bypass" | "fail"
	Channel    string        `json:"channel,omitempty"`     // e.g. "anthropic.messages"
	Skipped    bool          `json:"skipped,omitempty"`     // a span/the body was not fully scanned
	SkipReason string        `json:"skip_reason,omitempty"` // "span_oversize" | "parse_error" | "sidecar_error" | "sidecar_call_cap" | "body_oversize" | "uninspected_channel" | "findings_capped" | "rule_scan_incomplete" | "deferred_to_gateway"
	Findings   []ScanFinding `json:"findings,omitempty"`
	// FindingsCapped and FindingsPastCap put the per-request findings cap ON
	// THE WIRE, since Findings above carries at most the cap's worth of rows
	// and a truncated scan would otherwise be indistinguishable from one that
	// found exactly that many. FindingsPastCap is an upper bound on findings
	// pushed out past the cap. FindingsTotal is the number the detectors
	// PRODUCED before truncation (contentscan.Result.FindingsSeen) — not
	// FindingsPastCap plus the reported rows, since block mode's keep-backs
	// would double-count.
	FindingsCapped  bool `json:"findings_capped,omitempty"`
	FindingsPastCap int  `json:"findings_past_cap,omitempty"`
	FindingsTotal   int  `json:"findings_total,omitempty"`

	// ScanIncomplete and IncompleteRules say a detector rule could not finish judging a span (it
	// outran its candidate or line-work bound): the absence of a finding for those rules is "not fully
	// examined", never a detector's negative. SkipReason holds only the first reason, so the flag
	// is separate, as FindingsCapped is. Rule ids only, never matched content.
	ScanIncomplete  bool     `json:"scan_incomplete,omitempty"`
	IncompleteRules []string `json:"incomplete_rules,omitempty"`

	// DeferredTo is the model provider whose gateway checks this prompt itself: the proxy
	// looked only for the run's own secret values, or, with no such check on the policy,
	// for nothing. Empty on every other request.
	DeferredTo string `json:"deferred_to,omitempty"`
}

// ScanFinding is one content-free detection record (detector + location only).
type ScanFinding struct {
	Detector  string `json:"detector"`
	Category  string `json:"category"`
	FieldPath string `json:"field_path"`
	Offset    int    `json:"offset"`
	Length    int    `json:"length"`
	Severity  string `json:"severity"`
	Sample    string `json:"sample"` // masking placeholder only — never raw bytes
}

// InjectionRule rewrites matching outbound requests to carry a credential
// that never existed inside the sandbox.
type InjectionRule struct {
	Host   string `json:"host"`   // exact host this rule applies to
	Header string `json:"header"` // e.g. "Authorization"
	// SecretName resolves via the broker at injection time (late binding).
	SecretName string `json:"secret_name"`
	// Format wraps the secret, e.g. "Bearer %s".
	Format string `json:"format"`
	// RequireTLS declares that this rule's credential may ride ONLY a
	// transport the proxy runs TLS on: a plaintext connector on :80 is
	// indistinguishable from an https-only vendor the proxy has no table
	// for, so setting this refuses such a request outright (403) rather
	// than silently withholding the credential. Default false = today's
	// behaviour.
	RequireTLS bool `json:"require_tls,omitempty"`
	// PinPath and PinQuery narrow this rule's credential to ONE request
	// shape: a GET of PinPath whose query carries exactly these key=value
	// pairs. Any other request to the same host is forwarded WITHOUT the
	// header. Exists because an injected credential otherwise rides EVERY
	// request to that host — for captured-AWS-SSO that includes `POST
	// /logout` and a GetRoleCredentials for any other account/role the
	// session holds. Both empty = unpinned = every other rule.
	PinPath  string            `json:"pin_path,omitempty"`
	PinQuery map[string]string `json:"pin_query,omitempty"`
	// PinRoutes narrows this rule's credential to a SET of method-and-path
	// pairs: a request carries the credential only when its method and its
	// decoded path equal one entry exactly (no prefix match; the query string
	// is not looked at). Unlike PinPath it admits methods other than GET.
	// When PinPath is also set, a request must satisfy both.
	PinRoutes []PinRoute `json:"pin_routes,omitempty"`
	// PathPrefixes, when set, narrows this rule's credential to requests whose
	// path is one of these prefixes or under one, on whole segments (path_prefix.go).
	// Every other request to Host is forwarded without it. Empty = every path.
	// A model provider's grant sets it to its base_url path and its path_prefixes.
	PathPrefixes []string `json:"path_prefixes,omitempty"`
	// Port, set beside PathPrefixes or AliasHosts, is the one port the credential rides to: a provider's
	// base_url port. A rule with PathPrefixes also rides only a TLS leg, and only a request whose wire
	// path is in one normal form (proxy originAllows). 0 = every port the host is reached on.
	Port int `json:"port,omitempty"`
	// AliasHosts are more names of Host that carry this rule's credential under the same rule: the same header,
	// TLS bound, port and path prefixes. A rule with them always has RequireTLS and Port, so the credential rides
	// only TLS to that port on every name. The proxy files one entry under Host and each of them, so they share
	// one resolve and refresh. A model provider's grant sets it to its alias_hosts; every other rule leaves it empty.
	AliasHosts []string `json:"alias_hosts,omitempty"`
	// Placeholder, when set, makes this a placeholder rule: the sandbox holds
	// these bytes in place of the secret (an env or file secret's value) and
	// the proxy swaps them for the secret wherever they appear in a request
	// header to Host, instead of stripping and setting Header. Wardyn
	// authors it at dispatch; empty = every other rule.
	Placeholder string `json:"placeholder,omitempty"`
}

// PinRoute is one method-and-path pair an InjectionRule's PinRoutes admits.
type PinRoute struct {
	Method string `json:"method"`
	Path   string `json:"path"`
}

// Hosts is every name this rule's credential goes to: Host, then each of AliasHosts, in a new slice.
func (r InjectionRule) Hosts() []string {
	return append([]string{r.Host}, r.AliasHosts...)
}

// Pinned reports whether this rule narrows its credential to one request shape.
func (r InjectionRule) Pinned() bool { return r.PinPath != "" || len(r.PinRoutes) > 0 }

// AllowsInjection reports whether a request may carry this rule's credential.
// An UNPINNED rule allows every request, which is what every rule but the
// captured-AWS-SSO one does today.
//
// It takes the raw query, not url.Values: matching on a parsed
// url.Values.Get would accept a second, differently-spelled or
// ';'-separated account/role parameter riding alongside the pinned one,
// forwarded verbatim with the credential attached, since how an origin
// resolves a duplicate parameter is undocumented and unmeasurable offline.
// So the query must be unambiguous by construction: no ';' in the raw query
// at all, every pinned key present EXACTLY once equal to the pin, and no key
// whose literal spelling differs from its decoded one. Other keys are left
// alone — the pin narrows WHICH account and role the session may be spent
// on, not what else a caller may ask for.
func (r InjectionRule) AllowsInjection(method, path, rawQuery string) bool {
	if len(r.PathPrefixes) > 0 && !slices.ContainsFunc(r.PathPrefixes, func(pre string) bool { return UnderPathPrefix(path, pre) }) {
		return false
	}
	if !r.Pinned() {
		return true
	}
	if len(r.PinRoutes) > 0 {
		if !slices.Contains(r.PinRoutes, PinRoute{Method: method, Path: path}) {
			return false
		}
		if r.PinPath == "" {
			return true
		}
	}
	if method != http.MethodGet || path != r.PinPath {
		return false
	}
	if len(r.PinQuery) == 0 {
		return true
	}
	// ';' is refused on the RAW query, before any parse — defence in depth,
	// since the refusal should not depend on whichever parser is linked (Go
	// 1.17 changed ParseQuery to also reject it, previously a bypass).
	if strings.Contains(rawQuery, ";") {
		return false
	}
	vals, err := url.ParseQuery(rawQuery)
	if err != nil {
		return false
	}
	// One spelling per key: a key whose literal bytes differ from its decoded
	// form (account%5Fid, account+id, ...) is a second way to write a name
	// this rule pins. This is independent of ParseQuery's own decoding, so
	// the refusal covers any encoding trick, not only ones Go normalises.
	for _, pair := range strings.Split(rawQuery, "&") {
		if pair == "" {
			continue
		}
		literal, _, _ := strings.Cut(pair, "=")
		decoded, derr := url.QueryUnescape(literal)
		if derr != nil || decoded != literal {
			return false
		}
	}
	for k, want := range r.PinQuery {
		got := vals[k]
		if len(got) != 1 || got[0] != want {
			return false
		}
	}
	return true
}

// ValidHeaderName reports whether name is a legal HTTP field-name — an RFC
// 9110 token, capped at maxHeaderNameLen.
//
// An InjectionRule's Header is OPERATOR-AUTHORED and written verbatim onto a
// forwarded request, so it is a trust boundary: a name carrying CR/LF is a
// header-splitting shape, and one carrying ':' or a space is malformed. The
// token charset excludes all of those by construction, checked at every
// write boundary and the injection sink. Go's Transport also rejects an
// invalid field name at request-write time, but only at run time after a run
// has started; rejecting here turns the mistake into an immediate 400.
func ValidHeaderName(name string) bool {
	if name == "" || len(name) > maxHeaderNameLen {
		return false
	}
	for i := 0; i < len(name); i++ {
		if !headerNameByte[name[i]] {
			return false
		}
	}
	return true
}

// Non-policy DENY rule_sources: rows where policy ALLOWED the destination and
// the NETWORK then lost it. The host was never refused, so every consumer that
// asks "did policy refuse this?" must exclude them — the deny counter
// (isPolicyDeny), observed-egress promotion candidates
// (handleObservedEgress) and Record Mode's deny/anomaly accounting all read
// this one predicate rather than each keeping its own copy of the list.
//
// Deliberately ABSENT, because each is a refusal of something rather than a
// network fault, and each exclusion has to be re-derived if it is added here:
// builtin:resolve-failed (a name that did not resolve), the gateway-vet guard
// refusal, builtin:upstream-protocol-mismatch (a round trip that GOT an
// answer), credential:reauth-timeout and the dropped-decisions summary.
const (
	// RuleSourceDialFailed marks a request policy ALLOWED and the dial that
	// followed losing the connection.
	RuleSourceDialFailed = "builtin:dial-failed"
	// RuleSourceTunnelFailed marks a CONNECT tunnel acknowledged and then
	// broken before it carried an answer; the dial succeeded, so the allow row
	// stands and this deny follows it.
	RuleSourceTunnelFailed = "builtin:tunnel-failed"
)

// The three rule sources the host list itself decides. Every other rule_source on
// an egress row (brokered, scan, approval, tool, host-rule, builtin) is something
// else, and a caller that asks what a change to the host list would do counts only
// these.
const (
	// RuleSourcePolicyAllowed marks a request the allow list admitted.
	RuleSourcePolicyAllowed = "policy:allowed"
	// RuleSourceDefaultDeny marks a request refused because its host is not on the
	// allow list.
	RuleSourceDefaultDeny = "policy:default-deny"
	// RuleSourcePolicyDenied marks a request refused because its host is on the
	// deny list.
	RuleSourcePolicyDenied = "policy:denied"
)

// IsNetworkFault reports whether rule_source marks a network fault — a
// destination policy ALLOWED and the network lost the connection — rather than
// a refusal. Callers that count or report policy denials exclude these.
func IsNetworkFault(ruleSource string) bool {
	return ruleSource == RuleSourceDialFailed || ruleSource == RuleSourceTunnelFailed
}

// maxHeaderNameLen bounds an authored header name. No real field name comes
// close; the cap exists so a pathological value cannot ride into logs, audit
// details and proxy config.
const maxHeaderNameLen = 128

// headerNameByte is the RFC 9110 `tchar` set: ALPHA / DIGIT / "!#$%&'*+-.^_`|~".
// Note what it excludes — CR, LF, NUL, space, ':' and every other separator.
var headerNameByte = func() [256]bool {
	var ok [256]bool
	for _, c := range []byte("!#$%&'*+-.^_`|~") {
		ok[c] = true
	}
	for c := byte('0'); c <= '9'; c++ {
		ok[c] = true
	}
	for c := byte('a'); c <= 'z'; c++ {
		ok[c] = true
	}
	for c := byte('A'); c <= 'Z'; c++ {
		ok[c] = true
	}
	return ok
}()
