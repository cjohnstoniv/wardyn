// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

// The Azure DevOps capability hold: when the REST gate meets a request needing a
// capability this run doesn't hold, it parks the request while a person decides, and
// resumes on the same connection if approved. The control plane decides everything
// (ceiling, first-use mode, per-run cap, unspent `once` approvals); this file only asks,
// waits on the re-auth workflow (credhold.go), and re-resolves once.
//
// A `once` approval buys ONE request, spent on re-resolve (parked requests share one
// workflow whose onceTaken picks the ONE forwarder); a `run` approval joins the run's
// standing set, so later requests ask again.

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/adoscope"
	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// The sentences a sandbox reads when an escalation ends without an approval.
const (
	adoHoldDeniedRefusal = "Wardyn held this Azure DevOps request while a person was asked to approve more access, " +
		"and it was not approved."
	adoHoldTimedOutRefusal = "Wardyn held this Azure DevOps request while a person was asked to approve more access, " +
		"and nobody answered in time. The request is still in the console; retry once it is approved."
	adoHoldEndedRefusal  = "Wardyn held this Azure DevOps request for an approval, and the hold ended without one."
	adoHoldCappedRefusal = "Wardyn refused this Azure DevOps request: this run has asked for more access too many " +
		"times, and no further approval will be requested."
	adoPolicyChangedRefusal = "Wardyn refused this Azure DevOps request: the run's policy changed while it was being " +
		"approved. Retry to ask again under the new policy."
	adoHoldOnceSpentRefusal = "Wardyn refused this Azure DevOps request: the approval it waited for was for one " +
		"request, and another request used it. Retry to ask again."
)

// The sentences a sandbox reads when its Azure DevOps credential could not be
// renewed: a sign-in hold that ended without a sign-in, or any other failure.
const (
	adoSignInTimedOutRefusal = "Wardyn held this Azure DevOps request while its owner was asked to sign in to Azure " +
		"DevOps again, and nobody signed in before the hold expired. Nothing was substituted; retry once they have signed in."
	adoSignInEndedRefusal = "Wardyn asked this Azure DevOps request's owner to sign in to Azure DevOps again, and the " +
		"request ended before a sign-in arrived. Nothing was substituted."
	adoCredentialFailedRefusal = "Wardyn could not renew this run's Azure DevOps credential."
)

// adoCredentialRefusalFor is the sentence for a failed credential resolve,
// and the decision row's source (credential:reauth-timeout for the FIRST
// observer of a hold's expiry, fallback otherwise); a control-plane refusal keeps its own sentence.
func adoCredentialRefusalFor(err error, fallback string) (string, string) {
	switch {
	case errors.Is(err, errReauthTimedOutAgain):
		return adoSignInTimedOutRefusal, fallback
	case errors.Is(err, errReauthTimedOut):
		return adoSignInTimedOutRefusal, ruleSourceCredentialReauthTimeout
	case errors.Is(err, errReauthNoCredential):
		return adoSignInEndedRefusal, fallback
	}
	return adoControlPlaneRefusal(err, adoCredentialFailedRefusal), fallback
}

// refuseADOCredential answers a REST request whose credential failed, in
// ADO's own error shape — always 403, never 401 (tools read that as "try another credential").
func (p *Proxy) refuseADOCredential(w http.ResponseWriter, r *http.Request, host string, port int, err error) {
	msg, src := adoCredentialRefusalFor(err, ruleSourceADODenied)
	if p.sink != nil {
		p.sink.emit(decisionLog(p.reqOf(r, host, port), egress.Deny, src))
	}
	slog.Warn("proxy: an Azure DevOps credential could not be resolved", "host", host, "err", reauthHoldError(err))
	writeADORefusal(w, http.StatusForbidden, "CredentialUnavailableException", msg)
}

// adoAsk is what the control plane is told about a held request besides the
// capability: repo and ref class are the approval's canonical identity;
// method/path are for the card and audit row only.
type adoAsk struct {
	method, path, repo string
}

func adoRequestDetail(r *http.Request) adoAsk {
	path := adoRawPath(r)
	return adoAsk{method: r.Method, path: path, repo: adoRepoOf(path)}
}

// adoRepoOf is the repository a REST path addresses under
// `_apis/git/repositories/{repo}` (decoded/case-folded via adoscope.NameKey,
// matching the git broker's key), or "". It is the NAME the sandbox chose,
// not a resolved identity — the approval's scope is keyed on it, so a denied
// repo re-asked under its GUID is a new ask. Bounded: every ask spends one of
// the run's maxCapabilityHolds (16).
func adoRepoOf(path string) string {
	segs := strings.Split(strings.Trim(path, "/"), "/")
	for i := range segs {
		segs[i] = adoscope.NameKey(segs[i])
	}
	for i := 0; i+3 < len(segs); i++ {
		if segs[i] == "_apis" && segs[i+1] == "git" && segs[i+2] == "repositories" {
			return segs[i+3]
		}
	}
	return ""
}

// awaitADOCapability asks the control plane for v's capability on host and,
// if it answers with an open approval, holds until decided (ok=true means
// forward, else refusal is the sentence to answer with). THE SEAM for the
// git broker: a git push arrives on a different door (pat_broker_entra.go);
// "once" there must cover one git OPERATION, carried by the caller to its
// pack upload.
func (p *Proxy) awaitADOCapability(ctx context.Context, host string, v adoscope.Verdict, ask adoAsk, fallback string) (bool, string) {
	inj := p.inject
	if inj == nil || inj.reauth == nil || inj.approvals == nil {
		return false, fallback
	}
	// The epoch of this ask: an answer is honoured only while no live egress edit has moved it.
	epoch := inj.reauth.epochNow()
	// A run-scoped widening is cached; the live ceiling is re-checked at each
	// ask, so a narrowed row stops the NEXT escalation, not one already widened.
	if inj.reauth.holds(v.Capability) {
		return true, ""
	}
	grantID, ok := inj.grantIDFor(host)
	if !ok {
		return false, fallback
	}
	q := url.Values{
		"capability": {string(v.Capability)},
		"first_use":  {string(p.policy.FirstUseMode())},
		"method":     {ask.method},
		"path":       {ask.path},
	}
	if ask.repo != "" {
		q.Set("repo", ask.repo)
	}
	if len(v.Refs) > 0 && p.adoOutsideRunBranch(v.Refs) {
		// A ref move outside the run's own branch (only reachable under git_push_any_branch). A
		// pull request completed with bypassPolicy moves no ref and carries no class.
		q.Set("ref_class", "outside_run_namespace")
	}
	w := adoWait{waited: map[uuid.UUID]bool{}}
	for {
		out, err := resolveInjectionQuery(ctx, inj.base, inj.token.Get(), grantID, q, inj.client)
		if err == nil {
			// A 200 to a FIRST ask is a standing grant naming the capability; else refuse (an ignored ask).
			return p.publishADOCapability(host, epoch, v, out, nil, fallback)
		}
		var pending errReauthPending
		if !errors.As(err, &pending) {
			return false, adoControlPlaneRefusal(err, fallback)
		}
		if pending.state == capabilityPendingState {
			return p.holdADOEscalation(ctx, host, grantID, epoch, v, q, pending.approvalID, &w, fallback)
		}
		// A sign-in or consent: one approval may stand behind several grants and requests, so this request
		// shares only the wait, then asks again for its own capability.
		if refusal := p.waitADOApproval(ctx, epoch, pending.approvalID, nil, &w); refusal != "" {
			return false, refusal
		}
	}
}

// adoWait is one capability ask's holds: each approval id at most once (an approved approval the control
// plane still asks for ends the ask), all within one capability hold budget from the first. Each hold keeps
// its own lifetime; only this ask leaves it at end.
type adoWait struct {
	waited map[uuid.UUID]bool
	end    time.Time
}

// start takes id for this ask, starting the ask's budget at its first hold; false for an id seen before.
func (w *adoWait) start(ctx context.Context, id uuid.UUID) bool {
	if w.waited[id] {
		return false
	}
	w.waited[id] = true
	if w.end.IsZero() {
		w.end = time.Now().Add(holdCap(ctx, capabilityHoldBudget()))
	}
	return true
}

// left is what is left of the ask's budget, never 0 (which waitOnly reads as no bound).
func (w *adoWait) left() time.Duration { return max(time.Until(w.end), time.Nanosecond) }

// waitADOApproval waits on approval id for an ask taken at epoch, sharing the approval's one wait; known is
// the workflow already admitted under id (and taken by w), if any. A wait this ask opens gets a sign-in's own
// lifetime, not this ask's remainder, so a later sign-in caller is not cut short. It answers "" when
// approved, else the refusal sentence.
func (p *Proxy) waitADOApproval(ctx context.Context, epoch uint64, id uuid.UUID, known *reauthWorkflow, w *adoWait) string {
	inj := p.inject
	wf := known
	if wf == nil {
		if !w.start(ctx, id) {
			return adoHoldEndedRefusal
		}
		var fresh, admitted bool
		wf, fresh, admitted = inj.reauth.admitWait(id, holdCap(ctx, credentialReauthBudget()), epoch)
		if !admitted {
			if inj.reauth.epochNow() != epoch {
				return adoPolicyChangedRefusal
			}
			return adoHoldCappedRefusal
		}
		if fresh {
			go wf.run(inj.base, inj.token, uuid.Nil, inj.client, inj.approvals)
		}
	}
	_, herr := wf.waitOnly(ctx, w.left())
	return adoHoldRefusal(herr)
}

// adoHoldRefusal is the sentence for a hold that ended without an approval, or "" for one that was approved.
func adoHoldRefusal(herr error) string {
	switch {
	case herr == nil:
		return ""
	case errors.Is(herr, errReauthTimedOut):
		return adoHoldTimedOutRefusal
	case errors.Is(herr, reauthEndedAnswered):
		return adoHoldDeniedRefusal
	}
	return adoHoldEndedRefusal
}

// holdADOEscalation holds a request whose ask raised (or named) the escalation id, on that escalation's own
// workflow, leaving it when the ask's budget (w) is spent. It is one grant's: a workflow of another kind or
// grant under the id is only waited on, and the request then asks again for its own capability, naming the
// escalation, with no once of its own to claim.
func (p *Proxy) holdADOEscalation(ctx context.Context, host string, grantID uuid.UUID, epoch uint64,
	v adoscope.Verdict, q url.Values, id uuid.UUID, w *adoWait, fallback string,
) (bool, string) {
	inj := p.inject
	if !w.start(ctx, id) {
		return false, adoHoldEndedRefusal
	}
	hq := maps.Clone(q)
	hq.Set("approval", id.String())
	wf, fresh, admitted := inj.reauth.admitCapability(ctx, id, hq, epoch, grantID)
	if !admitted {
		if inj.reauth.epochNow() != epoch {
			return false, adoPolicyChangedRefusal
		}
		return false, adoHoldCappedRefusal
	}
	if wf.query == nil || wf.grant != grantID {
		if refusal := p.waitADOApproval(ctx, epoch, id, wf, w); refusal != "" {
			return false, refusal
		}
		out, err := resolveInjectionQuery(ctx, inj.base, inj.token.Get(), grantID, hq, inj.client)
		if err != nil {
			return false, adoHoldEndedRefusal
		}
		return p.publishADOCapability(host, epoch, v, out, nil, adoHoldEndedRefusal)
	}
	if fresh {
		go wf.run(inj.base, inj.token, grantID, inj.client, inj.approvals)
	}
	res, herr := wf.waitOnly(ctx, w.left())
	var next errReauthPending
	if errors.As(herr, &next) && next.state == capabilityPendingState {
		// Replaced (this escalation was spent meanwhile): the replacement is redeemed as itself, on its own one
		// hold, which every request waiting on it shares, within this ask's budget.
		return p.holdADOEscalation(ctx, host, grantID, epoch, v, q, next.approvalID, w, fallback)
	}
	if refusal := adoHoldRefusal(herr); refusal != "" {
		return false, refusal
	}
	return p.publishADOCapability(host, wf.epoch, v, res, wf, fallback)
}

// publishADOCapability decides a request on a capability resolve this request's own ask answered (res), at
// the ask's epoch: standing when it names the capability, else the escalation's one `once` (esc), else
// refused with fallback. Only an answer that carries a credential decides anything: an empty result (a wait
// that resolved nothing) never passes the once gate or publishes.
func (p *Proxy) publishADOCapability(host string, epoch uint64, v adoscope.Verdict, res types.ResolvedInjection,
	esc *reauthWorkflow, fallback string,
) (bool, string) {
	inj := p.inject
	if res.Value == "" || res.Header == "" {
		if esc != nil {
			return false, adoHoldEndedRefusal
		}
		return false, fallback
	}
	if adoscope.HasName(res.Capabilities, v.Capability) {
		if !inj.publishResolved(host, epoch, res, func() bool { inj.reauth.addStandingLocked(v.Capability); return true }) {
			return false, adoPolicyChangedRefusal
		}
		return true, ""
	}
	if esc == nil {
		return false, fallback
	}
	if !inj.publishResolved(host, epoch, res, func() bool { return esc.onceTaken.CompareAndSwap(false, true) }) {
		if inj.reauth.epochNow() != epoch {
			return false, adoPolicyChangedRefusal
		}
		return false, adoHoldOnceSpentRefusal
	}
	return true, ""
}

// endADOStanding is a live egress edit taken: standing Azure DevOps capabilities end and every ask
// still in flight is refused when it answers.
func (p *Proxy) endADOStanding() {
	if p.inject != nil {
		p.inject.reauth.endStanding()
	}
}

// adoControlPlaneRefusal is the control plane's own refusal sentence (a 403
// for above-ceiling, always_deny, or a refused deny_with_review ask), or fallback.
func adoControlPlaneRefusal(err error, fallback string) string {
	var se injectionStatusError
	if !errors.As(err, &se) || se.status != http.StatusForbidden {
		return fallback
	}
	var body struct {
		Error string `json:"error"`
	}
	if json.Unmarshal([]byte(se.body), &body) != nil || body.Error == "" {
		return fallback
	}
	return body.Error
}

// grantIDFor is the grant host's injection resolves against.
func (i *injector) grantIDFor(host string) (uuid.UUID, bool) {
	i.mu.Lock()
	defer i.mu.Unlock()
	e, ok := i.byHost[hostKey(host)]
	if !ok {
		return uuid.Nil, false
	}
	return e.grantID, true
}

// publishResolved puts the credential a capability resolve answered onto host's entry, if the ask that
// produced it is still current: the control plane minted a union PAT at that resolve, and both doors read
// the entry, so the approved request must carry it, not the narrower one cached before the approval.
// The epoch check, claim (the standing set or a `once`) and the install are one step, under the entry's
// reMu and, inside it, the coordinator's mu (the edit's lock; the reauth hold takes them in this order
// too). So an edit either precedes the whole decision, which is refused, or follows it. Every publication
// on an entry is ordered by reMu: a later one waits for this one and never overwrites a newer value.
// claim runs under the coordinator's mu. It reports whether the request may go on: never for an answer with
// no credential, or a host with no entry.
func (i *injector) publishResolved(host string, epoch uint64, resolved types.ResolvedInjection, claim func() bool) bool {
	i.mu.Lock()
	e, ok := i.byHost[hostKey(host)]
	i.mu.Unlock()
	if !ok || resolved.Value == "" || resolved.Header == "" {
		return false // nothing to publish: no claim is made, so nothing goes through on it
	}
	registerHeaderCredentialFor(i.maskKey, resolved.Value) // masked before any request can read it off the entry
	e.reMu.Lock()
	defer e.reMu.Unlock()
	i.reauth.mu.Lock()
	granted := i.reauth.epoch == epoch && claim()
	i.reauth.mu.Unlock()
	if granted {
		e.pubSeq++
		e.install(resolved, time.Now())
	}
	return granted
}
