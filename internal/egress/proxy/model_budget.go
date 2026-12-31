// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"bytes"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/modelusage"
)

// ModelBudgetConfig is the run's model budget: the tokens it may spend and the model calls it may make per
// minute, each 0 for none. SpentTokens is what the run had spent when this proxy started.
type ModelBudgetConfig struct {
	MaxTokens         int64 `json:"max_tokens,omitempty"`
	RequestsPerMinute int   `json:"requests_per_minute,omitempty"`
	SpentTokens       int64 `json:"spent_tokens,omitempty"`
}

// validateModelBudget refuses a budget that bounds nothing, and a negative number.
func (c *Config) validateModelBudget() error {
	b := c.ModelBudget
	switch {
	case b == nil:
		return nil
	case b.MaxTokens < 0 || b.RequestsPerMinute < 0 || b.SpentTokens < 0:
		return errors.New("config: model_budget: no field may be negative")
	case b.MaxTokens == 0 && b.RequestsPerMinute == 0:
		return errors.New("config: model_budget: set max_tokens or requests_per_minute")
	}
	return nil
}

// ruleSourceModelBudget marks a refusal by the run's model budget.
const ruleSourceModelBudget = "brokered:model-budget"

// The sentences a refusal by the model budget carries.
const (
	budgetExhaustedCause        = "this run has used its model token budget"
	budgetUncountedEarlierCause = "this run has a model token budget, and an earlier answer could not be counted"
	budgetRateCause             = "this run is over its model calls per minute"
	budgetLaneCause             = "this run has a model token budget, and a model call on this lane can't be counted"
	budgetMeterOffCause         = "this run has a model token budget, and this proxy is not counting model tokens"
	budgetUncountedCause        = "this run has a model token budget, and this call's answer can't be counted"
	budgetStreamCause           = "this run has a model token budget, and a streamed chat completion must ask for its usage (stream_options.include_usage)"
	opaqueBudgetTunnelCause     = "this run has a model budget, and this connection to a model host can't be counted"
)

// modelBudget is a run's model budget as the proxy enforces it. Calls already admitted always finish, so
// spent can pass max by what the calls in flight then use.
type modelBudget struct {
	mu    sync.Mutex
	max   int64 // 0: no token budget
	spent int64
	rpm   int         // 0: no rate limit
	cause string      // set once an answer that could not be counted has ended the token budget
	hold  *BudgetHold // a hold pushed by the control plane (budget_hold.go)

	tokens float64 // the rate bucket: model calls it can take now
	last   time.Time
	now    func() time.Time
}

// newModelBudget is c as a budget, or nil for a nil c. It starts with c's SpentTokens spent, and the rate
// bucket full.
func newModelBudget(c *ModelBudgetConfig, now func() time.Time) *modelBudget {
	if c == nil {
		return nil
	}
	return &modelBudget{max: c.MaxTokens, spent: c.SpentTokens, rpm: c.RequestsPerMinute, tokens: float64(c.RequestsPerMinute), last: now(), now: now}
}

// take spends one model call from the rate bucket. When the bucket is empty it returns how long to wait
// for one, in whole seconds and at least a second.
func (b *modelBudget) take() (wait time.Duration, ok bool) {
	if b == nil || b.rpm == 0 {
		return 0, true
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	perSecond := float64(b.rpm) / 60
	now := b.now()
	if elapsed := now.Sub(b.last).Seconds(); elapsed > 0 {
		b.tokens = min(float64(b.rpm), b.tokens+elapsed*perSecond)
	}
	b.last = now
	if b.tokens >= 1 {
		b.tokens--
		return 0, true
	}
	secs := math.Ceil((1 - b.tokens) / perSecond)
	return time.Duration(max(secs, 1)) * time.Second, false
}

// exhausted reports whether the token budget is over, and the cause that says why.
func (b *modelBudget) exhausted() (bool, string) {
	if b == nil {
		return false, ""
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	switch {
	case b.hold != nil && (b.hold.Until.IsZero() || b.now().Before(b.hold.Until)):
		return true, budgetTreeCause
	case b.cause != "":
		return true, b.cause
	case b.max > 0 && b.spent >= b.max:
		return true, budgetExhaustedCause
	}
	return false, ""
}

// charge adds one answered call's tokens to what the run has spent. An answer that could not be counted, or
// a stream that was cut, ends the token budget: it did not charge what the call used.
func (b *modelBudget) charge(vendor string, u modelusage.Usage) {
	if b == nil || b.max == 0 {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if n := modelusage.BudgetTokens(vendor, u); n > math.MaxInt64-b.spent {
		b.spent = math.MaxInt64
	} else {
		b.spent += n
	}
	if u.State == modelusage.StateUncounted || u.Reason == modelusage.ReasonStreamCut {
		b.cause = budgetUncountedEarlierCause
	}
}

// raiseSpent raises what the run has spent to total, the tokens the control plane has recorded for the run. It never
// lowers it: this proxy may have charged answers the control plane has not stored yet. The two are never added, since
// total includes this proxy's own stored answers.
func (b *modelBudget) raiseSpent(total int64) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.spent = max(b.spent, total)
}

// budgetLane is the forwarding lane a model call arrives on.
type budgetLane int

const (
	laneBrokered   budgetLane = iota // the brokered route: a hosted provider, a gateway or a local model server
	laneTerminated                   // a request inside a tunnel the proxy terminated
	laneUnmetered                    // a lane whose answers the meter never reads: via_org and the plain lane
)

// modelBudgetRefused is the budget's gate: true when it refused (and answered) the call. It runs after the
// model gates, at each place they run. The release is the charge of the body it read, which the caller defers.
// A call that is not a model call, or a read, passes uncounted.
// A model call is known by its path as well as its host (a path ending as a model route does), so under a rate-only
// budget a POST to a non-model host whose path ends like a model path counts toward the rate.
func (p *Proxy) modelBudgetRefused(w http.ResponseWriter, r *http.Request, host string, port int, lane budgetLane) (func(), bool) {
	if p.budget == nil {
		return noopRelease, false
	}
	upgrade := r.Header.Get("Upgrade") != ""
	if bodiless(r.Method) && !upgrade {
		return noopRelease, false
	}
	mitmHost, mitmPort := "", 0
	if lane == laneTerminated {
		mitmHost, mitmPort = host, port
	}
	uh, up, path, brokered := p.usageTargetAtAdmission(r, mitmHost, mitmPort)
	// usageClass, not usagePlan: a proxy that does not meter still sees a model call.
	shape, _, kind := p.usageClass(r, uh, up, path, brokered)
	if !(lane == laneBrokered || p.isLLMHost(host) || p.providerHostListed(host) || kind != usageNone) {
		return noopRelease, false
	}
	if wait, ok := p.budget.take(); !ok {
		w.Header().Set("Retry-After", strconv.Itoa(int(wait/time.Second)))
		return noopRelease, p.refuseModelLimit(w, r, host, port, http.StatusTooManyRequests, ruleSourceModelBudget, reasonBudgetRateLimited, budgetRateCause)
	}
	if p.budget.max == 0 {
		return noopRelease, false
	}
	refuse := func(cause string) (func(), bool) {
		return noopRelease, p.refuseModelLimit(w, r, host, port, http.StatusForbidden, ruleSourceModelBudget, reasonEgressDenied, cause)
	}
	if done, cause := p.budget.exhausted(); done {
		return noopRelease, p.refuseModelLimit(w, r, host, port, http.StatusForbidden, ruleSourceModelBudget, reasonBudgetExhausted, cause)
	}
	// The call is admitted only when its answer is one the meter reads.
	switch {
	case lane == laneUnmetered, lane == laneTerminated && !p.isLLMHost(host) && p.azure.match(host, r.Method, adoRawPath(r)) == nil:
		return refuse(budgetLaneCause)
	case upgrade:
		return refuse(budgetUncountedCause)
	case p.meterOff || !p.sink.takesUsage():
		return refuse(budgetMeterOffCause)
	case kind == usageUnparsed:
		return refuse(budgetUncountedCause)
	case kind == usageNone:
		// Only a call that is not billed per call passes; a batch or an upload is billed later, outside any
		// answer this proxy reads.
		batch, clean := p.budgetBatch(r, host, path)
		if !clean || batch || !modelusage.NotBilledPerCall((&url.URL{Path: path}).EscapedPath()) {
			return refuse(budgetUncountedCause)
		}
	case shape == modelusage.ShapeOpenAIChat || shape == modelusage.ShapeOpenAIResponses:
		return p.budgetOpenAIBody(w, r, host, port, shape)
	}
	return noopRelease, false
}

// budgetOpenAIBody admits an OpenAI chat or Responses call only when its answer will carry usage: a body that
// is JSON, a chat stream that asks for usage, and a Responses call that is not a background one (its answer
// has no usage, and its result is read later by a call the meter never sees). The body is held, as the model
// gates hold it, and never rewritten.
func (p *Proxy) budgetOpenAIBody(w http.ResponseWriter, r *http.Request, host string, port int, shape modelusage.Shape) (func(), bool) {
	refuse := func(release func(), cause string) (func(), bool) {
		release()
		return noopRelease, p.refuseModelLimit(w, r, host, port, http.StatusForbidden, ruleSourceModelBudget, reasonEgressDenied, cause)
	}
	body, release, ok, err := p.heldBody(r)
	if err != nil { // the retained budget had no room: the same 502 the model gates answer
		p.emitLLMDecision(r, host, port, egress.Deny, ruleSourceLLM, nil)
		p.scanFault(w, p.shapeOf(r, host), "read llm body", err, http.StatusBadGateway)
		return noopRelease, true
	}
	if !ok || !json.Valid(body) {
		return refuse(release, budgetUncountedCause)
	}
	// The keys are read exactly: a body that spells stream, stream_options or background in another case, or twice,
	// is one a server may read differently from this check, so its answer cannot be counted.
	top, err := exactKeys(body, "stream", "stream_options", "background")
	if err != nil {
		return refuse(release, budgetUncountedCause)
	}
	if shape == modelusage.ShapeOpenAIChat {
		if streams, usage, clean := chatStreamUsage(top); !clean {
			return refuse(release, budgetUncountedCause)
		} else if streams && !usage {
			return refuse(release, budgetStreamCause)
		}
		return release, false
	}
	if bytes.Equal(bytes.TrimSpace(top["background"]), []byte("true")) {
		return refuse(release, budgetUncountedCause)
	}
	return release, false
}

// chatStreamUsage reads from a chat body's top-level members (read with exactKeys) whether it streams and whether it
// asks for usage in the stream. clean is false for a value of the wrong type, which a server could read either way.
func chatStreamUsage(top map[string]json.RawMessage) (streams, usage, clean bool) {
	if raw, ok := top["stream"]; ok && json.Unmarshal(raw, &streams) != nil {
		return false, false, false
	}
	raw, ok := top["stream_options"]
	if !ok || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return streams, false, true
	}
	opts, err := exactKeys(raw, "include_usage")
	if err != nil {
		return false, false, false
	}
	if v, ok := opts["include_usage"]; ok && json.Unmarshal(v, &usage) != nil {
		return false, false, false
	}
	return streams, usage, true
}

// budgetBatch reports whether a POST is a batch create or an upload the model gates refuse under a list,
// as they classify it, and false for clean when its path is one they would not read. path is the path
// forwarded to host.
func (p *Proxy) budgetBatch(r *http.Request, host, path string) (batch, clean bool) {
	if r.Method != http.MethodPost {
		return false, true
	}
	key := hostKey(host)
	var (
		base   string
		routed bool
	)
	if p.allowedModels != nil {
		base, routed = p.allowedModels.bedrockRoutes[key]
	}
	bedrock := routed || isBedrockHost(key)
	raw := path
	if bedrock {
		raw = r.URL.EscapedPath()
	}
	cleaned, ok := cleanModelPath(raw, bedrock)
	if !ok {
		return false, false
	}
	if !bedrock {
		return p.hostedCheck(r, host, cleaned) == checkBatch, true
	}
	if routed {
		if cleaned, ok = underBase(cleaned, base); !ok {
			return false, false
		}
	}
	return bedrockBatchPaths[cleaned], true
}

// refuseOpaqueBudgetTunnel refuses a CONNECT to a model host that the proxy would pass as an opaque
// tunnel, which the budget could not count, while the run has a model budget. The caller asks only after
// every terminating branch has declined the host.
func (p *Proxy) refuseOpaqueBudgetTunnel(w http.ResponseWriter, r *http.Request, host string, port int) bool {
	if p.budget == nil {
		return false
	}
	if p.sink != nil {
		log := decisionLog(p.reqOf(r, host, port), egress.Deny, ruleSourceModelBudget)
		log.Cause = opaqueBudgetTunnelCause
		p.sink.emit(log)
	}
	setEgressRefusalHeadersWithReason(w, egressRefusalDenied, p.sandboxHost(host), ruleSourceModelBudget)
	p.setProviderHeader(w, host, port)
	w.Header().Set(egressHeaderDetail, opaqueBudgetTunnelCause)
	w.Header().Set(egressHeaderWardynReason, reasonEgressDenied)
	writeJSONStatus(w, http.StatusForbidden, "application/json", map[string]any{"wardyn": map[string]string{
		"reason": reasonEgressDenied, "host": p.sandboxHost(host), "rule_source": ruleSourceModelBudget, "detail": opaqueBudgetTunnelCause}})
	return true
}
