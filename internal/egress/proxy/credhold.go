// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/adoscope"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// Parks a request behind a control-plane 423 while its owner re-authenticates.
// SECURITY: polls the approval by id, never the injection url — re-polling it
// would re-mint through the broker and spam the credential.mint audit log.

const (
	// envCredentialReauthTimeout bounds ONE re-auth workflow end to end.
	envCredentialReauthTimeout = "WARDYN_CREDENTIAL_REAUTH_TIMEOUT"
	// defaultCredentialReauthTimeout matches a device-code window's order.
	defaultCredentialReauthTimeout = 600 * time.Second
	// maxCredentialReauthTimeout is the clamp's upper bound.
	maxCredentialReauthTimeout = 1800 * time.Second
	// maxReauthHolds bounds re-auth WORKFLOWS per run.
	maxReauthHolds = 8
	// reauthFinalResolveTimeout bounds the one re-resolve that ends a hold.
	reauthFinalResolveTimeout = 30 * time.Second
	// reauth404Reads is how many consecutive 404s end a hold.
	reauth404Reads = 3
	// maxCapabilityHolds bounds Azure DevOps capability escalations per run,
	// on its own budget separate from the sign-in budget above.
	maxCapabilityHolds = 16
	// maxCapabilityHoldTimeout clamps a capability hold; points at
	// types.HoldWindowADOCapability so approval.Hold's projection can't drift.
	maxCapabilityHoldTimeout = types.HoldWindowADOCapability
)

// minCredentialReauthTimeout is the clamp's lower bound; a var so a test can
// shrink it instead of waiting out the real 10s.
var minCredentialReauthTimeout = 10 * time.Second

// capabilityHoldBudget is the re-auth knob, clamped to the capability ceiling.
func capabilityHoldBudget() time.Duration {
	return min(credentialReauthBudget(), maxCapabilityHoldTimeout)
}

// injectionStatusError is the plain resolve's non-200, kept typed so a caller
// that needs the status need not parse the text.
type injectionStatusError struct {
	status int
	body   string
}

func (e injectionStatusError) Error() string {
	return fmt.Sprintf("injection status %d: %s", e.status, e.body)
}

// credentialReauthBudget is the operator's ceiling for ONE hold, clamped;
// unparseable or non-positive keeps the default.
func credentialReauthBudget() time.Duration {
	d, err := time.ParseDuration(os.Getenv(envCredentialReauthTimeout))
	if err != nil || d <= 0 {
		return defaultCredentialReauthTimeout
	}
	return min(max(d, minCredentialReauthTimeout), maxCredentialReauthTimeout)
}

// errReauthPending is a 423 asking for a human; it carries the id to poll.
type errReauthPending struct {
	approvalID uuid.UUID
	// state is the 423 body's own word: reauth_pending or capability_pending.
	state string
}

// capabilityPendingState is the 423 state the Azure DevOps capability arm
// answers while a person decides an escalation.
const capabilityPendingState = "capability_pending"

func (e errReauthPending) Error() string {
	return "credential re-auth pending: approval " + e.approvalID.String()
}

// errReauthNoCredential is common to every hold that ends without a
// credential; it earns the 401 UnauthorizedException body, never a generic
// 502 (see writeSSOUnauthorized). Never returned on its own.
var errReauthNoCredential = errors.New("credential re-auth hold ended without a credential")

// errReauthTimedOut is the hold's budget running out with nobody signed in.
// It alone earns the credential:reauth-timeout decision row, since a
// shutdown, killed run, or answered-but-not-approved request did not expire.
var errReauthTimedOut = fmt.Errorf("%w: the hold budget expired", errReauthNoCredential)

// errReauthTimedOutAgain is the same expiry, already recorded, so the
// decision row is written once per hold rather than once per retry.
var errReauthTimedOutAgain = fmt.Errorf("%w (already recorded)", errReauthTimedOut)

// errReauthCallerSpent is one waiter's own hold time running out while the shared hold goes on: that waiter is
// answered as timed out with no decision row, since the hold's one row is for the hold's own expiry, which a
// later approval may never bring.
var errReauthCallerSpent = fmt.Errorf("%w: this request's own hold time ran out", errReauthTimedOutAgain)

// errReauthEnded is a hold that ended for a reason that is NOT its budget, so
// it earns no reauth-timeout row or outcome=timeout count. The reason travels
// for the log line.
type errReauthEnded struct{ reason string }

func (e errReauthEnded) Error() string { return "credential re-auth hold ended: " + e.reason }
func (e errReauthEnded) Unwrap() error { return errReauthNoCredential }

// The reasons, named once so the log line and the tests agree.
var (
	reauthEndedShutdown    = errReauthEnded{reason: "the proxy is shutting down"}
	reauthEndedRunGone     = errReauthEnded{reason: "the run has ended"}
	reauthEndedAnswered    = errReauthEnded{reason: "the sign-in request was answered without an approval"}
	reauthEndedRequestGone = errReauthEnded{reason: "the sign-in request is gone"}
	reauthEndedResolve     = errReauthEnded{reason: "the credential could not be resolved after the sign-in"}
)

// errReauthCapped is the per-run workflow cap refusing a NEW lifecycle; being
// an errReauthEnded, it writes no timeout row.
var errReauthCapped = errReauthEnded{reason: "no further sign-in will be requested for this run"}

// reauthTimedOutSentence tells the sandbox's SDK nothing was substituted.
const reauthTimedOutSentence = "wardyn held this AWS SSO credential request while its owner was " +
	"asked to sign in again, and nobody signed in before the hold expired; nothing was substituted"

// reauthEndedSentence is the same answer for a hold that did NOT expire.
const reauthEndedSentence = "wardyn asked this AWS SSO credential request's owner to sign in again, and " +
	"the request ended before a sign-in arrived; nothing was substituted"

// reauthWorkflow is ONE bounded re-auth lifecycle, shared by every caller for
// the same approval id. It owns its own goroutine rather than running the
// poll loop under the entry's reMu, so a caller hanging up is free and a
// retry joins the same wait instead of opening a fresh counted workflow.
// The sign-in hold (query nil) is ONLY the approval wait: one approval may stand behind several host
// entries, so it resolves no credential, and each waiting entry resolves its own grant once it is approved.
// Its budget slot, deadline and timeout report are the approval's and never change.
type reauthWorkflow struct {
	approvalID uuid.UUID
	deadline   time.Time
	done       chan struct{}
	// resolved/err are written ONCE by run(), before done is closed. resolved stays empty on the sign-in hold.
	resolved types.ResolvedInjection
	err      error
	// poll is the tick this workflow uses, snapshot at creation (a test seam).
	poll time.Duration
	// stop ends the workflow early on a clean proxy shutdown.
	stop chan struct{}
	// reported claims the ONE decision row for this workflow's expiry.
	reported atomic.Bool
	// query is the capability hold's re-resolve ask (nil on the re-auth hold).
	query url.Values
	// onceTaken is claimed by the ONE waiter that forwards on a `once` approval.
	onceTaken atomic.Bool
	// epoch is the coordinator's epoch at the ask whose 423 admitted this workflow (capability holds only).
	epoch uint64
	// grant is the grant the capability hold resolves for. An escalation is one grant's; any other caller only
	// waits on it.
	grant uuid.UUID
	// coord is the coordinator that admitted this workflow: a capability hold whose re-resolve answers a sign-in
	// or consent joins that approval's one shared wait through it.
	coord *reauthCoordinator
	// signInLife is the lifetime a sign-in or consent wait this capability hold opens gets from its admission:
	// a sign-in's budget under the asking request's engine ceiling, which the hold's own goroutine lacks.
	signInLife time.Duration
}

// finished reports whether the workflow already has its terminal result.
func (w *reauthWorkflow) finished() bool {
	select {
	case <-w.done:
		return true
	default:
		return false
	}
}

// await blocks until the workflow finishes or the CALLER's ctx ends. A ctx
// that ends first returns ctx.Err() and nothing else: no decision row, no
// 401 body, no effect on the workflow.
func (w *reauthWorkflow) await(ctx context.Context) (types.ResolvedInjection, error) {
	return w.wait(ctx, 0, true)
}

// waitOnly is await for a caller that writes no timeout report of its own (the Azure DevOps capability arm):
// its own wait is also bounded by limit (0 = no bound of its own), and no expiry it sees, its own or the
// hold's, claims the hold's one report, which stays for a caller that writes it. Every expiry it sees is
// errReauthTimedOutAgain.
func (w *reauthWorkflow) waitOnly(ctx context.Context, limit time.Duration) (types.ResolvedInjection, error) {
	return w.wait(ctx, limit, false)
}

// wait is await and waitOnly. report says whether this caller may claim the hold's one timeout report.
func (w *reauthWorkflow) wait(ctx context.Context, limit time.Duration, report bool) (types.ResolvedInjection, error) {
	var spent <-chan time.Time // the joiner's own request may have less hold time than the workflow
	left, bounded := holdLeft(ctx)
	if limit > 0 && (!bounded || limit < left) {
		left, bounded = limit, true
	}
	if bounded && !w.deadline.IsZero() && !time.Now().Add(left).Before(w.deadline) {
		// The hold ends no later than this caller does, so the expiry this caller sees is the hold's own,
		// which carries its report; its own timer would race it and leave that expiry with no observer.
		bounded = false
	}
	if bounded {
		t := time.NewTimer(left)
		defer t.Stop()
		spent = t.C
	}
	select {
	case <-w.done:
	case <-ctx.Done():
		return types.ResolvedInjection{}, ctx.Err()
	case <-spent:
		return types.ResolvedInjection{}, errReauthCallerSpent
	}
	if w.err == nil {
		return w.resolved, nil
	}
	// The first live observer reports the expiry; later callers get the same
	// answer without a second decision row.
	if errors.Is(w.err, errReauthTimedOut) && (!report || !w.reported.CompareAndSwap(false, true)) {
		return types.ResolvedInjection{}, errReauthTimedOutAgain
	}
	return types.ResolvedInjection{}, w.err
}

// run is the workflow's own goroutine: it polls the approval under a deadline
// that is nobody's request ctx, publishes the terminal result and wakes every
// waiter. Started exactly once, by the caller that created the workflow.
func (w *reauthWorkflow) run(base string, token *tokenSource, grantID uuid.UUID,
	client *http.Client, approvals approvalReader,
) {
	// context.Background: the budget is the WORKFLOW's, not the first
	// caller's, so a disconnecting caller can't end a hold still in progress.
	ctx, cancel := context.WithDeadline(context.Background(), w.deadline)
	defer cancel()
	var chain func(context.Context, uuid.UUID) error
	if w.query != nil && w.coord != nil {
		chain = func(ctx context.Context, id uuid.UUID) error {
			return w.waitOn(ctx, id, base, token, client, approvals)
		}
	}
	w.resolved, w.err = holdForReauth(ctx, w.poll, w.stop, base, token, grantID, w.query, client, approvals, w.approvalID, chain)
	close(w.done)
}

// waitOn is a capability hold waiting, under its own deadline, on the sign-in or consent approval id its
// re-resolve answered. That approval may stand behind several grants and requests, so the hold joins its one
// shared wait (a sign-in workflow: one slot, its own deadline, one timeout report) rather than polling it
// itself, and leaves it at the hold's own deadline without shortening it or claiming its report.
func (w *reauthWorkflow) waitOn(ctx context.Context, id uuid.UUID, base string, token *tokenSource,
	client *http.Client, approvals approvalReader,
) error {
	wait, fresh, ok := w.coord.admitWith(id, w.signInLife, holdAsk{capWait: true})
	if !ok {
		return errReauthCapped
	}
	if fresh {
		go wait.run(base, token, uuid.Nil, client, approvals)
	}
	if _, err := wait.waitOnly(ctx, 0); err != nil {
		if ctx.Err() != nil {
			return errReauthTimedOut // this hold's own deadline
		}
		return err
	}
	return nil
}

// reauthCoordinator owns the workflows, keyed by APPROVAL ID. One per injector.
type reauthCoordinator struct {
	mu sync.Mutex
	// quit ends every workflow this coordinator owns (proxy shutdown).
	quit chan struct{}
	once sync.Once
	// workflows keeps TERMINAL workflows too, so a later 423 naming the same
	// approval id gets that result at once instead of a second hold/row.
	workflows map[uuid.UUID]*reauthWorkflow
	// counted is how many LIFECYCLES this run has opened, ever — never
	// decremented; the cap is a run budget, not a concurrency limit.
	counted int
	// capCounted is the same budget for capability escalations (maxCapabilityHolds).
	capCounted int
	// waitCounted is the same budget for the capability arm's sign-in and consent waits (maxCapabilityWaits).
	waitCounted int
	// standing is what a person approved "for this run" mid-run, on top of the
	// run's dispatch-time grant. Only ever grows.
	standing map[adoscope.Capability]bool
	// epoch counts the live egress edits this proxy has taken. An answer is honoured only under the
	// epoch of the ask that produced it. Guarded by mu, which is also the edit's lock.
	epoch uint64
}

// holdBudget is the hold time one request on a via_org engine may spend in all: the relay's idle
// cut measures from the stream's last moved byte, and a held request moves none, so holds in a
// chain (first-use, push rules, capability, re-auth, a mint approval) must fit under it together.
// It rides the request's context (withHoldBudget); the clock starts at the request's first hold.
type holdBudget struct {
	ceiling time.Duration
	mu      sync.Mutex
	start   time.Time
}

type holdBudgetKey struct{}

// withHoldBudget gives r a hold budget of ceiling; 0 leaves r alone, as a sidecar's is.
func withHoldBudget(r *http.Request, ceiling time.Duration) *http.Request {
	if ceiling <= 0 {
		return r
	}
	return r.WithContext(context.WithValue(r.Context(), holdBudgetKey{}, &holdBudget{ceiling: ceiling}))
}

// holdLeft is the hold time ctx's request has left, starting its clock if this is its first hold;
// ok is false when ctx carries no budget. Spent time answers 0.
func holdLeft(ctx context.Context) (left time.Duration, ok bool) {
	b, _ := ctx.Value(holdBudgetKey{}).(*holdBudget)
	if b == nil {
		return 0, false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.start.IsZero() {
		b.start = time.Now()
	}
	return max(b.ceiling-time.Since(b.start), 0), true
}

// holdCap is budget under the engine's ceiling alone, whatever the request has spent: a hold
// workflow is shared by every request that joins it, so its deadline is no one request's remainder
// (await bounds each caller by its own).
func holdCap(ctx context.Context, budget time.Duration) time.Duration {
	if b, _ := ctx.Value(holdBudgetKey{}).(*holdBudget); b != nil {
		return min(budget, b.ceiling)
	}
	return budget
}

// holdFor is budget, or what is left of the request's hold time when that is less. 0 means none is
// left: the hold ends at once with its own sentence.
func holdFor(ctx context.Context, budget time.Duration) time.Duration {
	if left, ok := holdLeft(ctx); ok {
		return min(budget, left)
	}
	return budget
}

func newReauthCoordinator() *reauthCoordinator {
	return &reauthCoordinator{workflows: map[uuid.UUID]*reauthWorkflow{}, quit: make(chan struct{})}
}

// stop ends every open workflow. Idempotent, and safe on a nil coordinator so a
// caller never has to ask whether the lane is on.
func (c *reauthCoordinator) stop() {
	if c == nil {
		return
	}
	c.once.Do(func() { close(c.quit) })
}

// admit returns the workflow for approvalID. fresh=true means THIS caller
// created it and must start its goroutine. ok=false means the per-run cap
// refuses a NEW lifecycle; an EXISTING one is always joinable.
func (c *reauthCoordinator) admit(approvalID uuid.UUID, budget time.Duration) (wf *reauthWorkflow, fresh, ok bool) {
	return c.admitWith(approvalID, budget, holdAsk{})
}

// admitWait is admit for the Azure DevOps capability arm's sign-in or consent 423: the request only waits on
// the approval and then asks again for its own capability. epoch is its ask's: an edit since refuses it.
func (c *reauthCoordinator) admitWait(approvalID uuid.UUID, budget time.Duration, epoch uint64) (wf *reauthWorkflow, fresh, ok bool) {
	return c.admitWith(approvalID, budget, holdAsk{epoch: epoch, bound: true, capWait: true})
}

// holdAsk is what an admission is for. query nil is a wait only (the sign-in hold).
type holdAsk struct {
	query url.Values
	grant uuid.UUID
	epoch uint64
	// bound refuses the admission once the epoch has moved past the ask's.
	bound bool
	// capWait is a wait opened from the capability arm: its 423 does not say whether it is a sign-in or a
	// consent, which the control plane counts in different budgets, so it has its own (maxCapabilityWaits).
	capWait bool
	// signInLife is a capability hold's reauthWorkflow.signInLife.
	signInLife time.Duration
}

// maxCapabilityWaits bounds the sign-in and consent waits the capability arm opens: the control plane admits
// at most maxReauthHolds sign-ins and maxCapabilityHolds escalations and consents a run, and its admission is
// the authority on which one a wait is, so neither of the proxy's other budgets is spent on one.
const maxCapabilityWaits = maxReauthHolds + maxCapabilityHolds

// admitCapability is admit for an Azure DevOps escalation: its own budget, and
// the re-resolve ask the workflow ends with.
// epoch is the epoch of the ask that came back 423: an edit since then refuses the admission. grant is the
// grant it resolves for.
func (c *reauthCoordinator) admitCapability(ctx context.Context, approvalID uuid.UUID, query url.Values, epoch uint64,
	grant uuid.UUID) (wf *reauthWorkflow, fresh, ok bool) {
	return c.admitWith(approvalID, holdCap(ctx, capabilityHoldBudget()), holdAsk{
		query: query, grant: grant, epoch: epoch, bound: true, signInLife: holdCap(ctx, credentialReauthBudget()),
	})
}

func (c *reauthCoordinator) admitWith(approvalID uuid.UUID, budget time.Duration, ask holdAsk) (wf *reauthWorkflow, fresh, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	query := ask.query
	if ask.bound && ask.epoch != c.epoch {
		return nil, false, false // an edit landed since the ask: nothing is counted
	}
	if existing, found := c.workflows[approvalID]; found {
		if (existing.query == nil) != (query == nil) {
			// A workflow of the other kind under this id is never replaced or reused as this kind: the caller
			// only waits on it (a sign-in wait carries no capability result, and a capability hold's is its own).
			return existing, false, true
		}
		// A capability hold that ended without a credential is not sticky: a
		// retry behind this id waits again, counted against maxCapabilityHolds.
		// One that ended replaced by another escalation is: a later ask naming
		// it follows it to the replacement. A workflow of an older epoch is
		// replaced either way. A sign-in hold (query nil) is always joined: it
		// is the approval's one wait.
		if query == nil || (existing.epoch == c.epoch && (!existing.finished() || existing.err == nil || replaced(existing.err))) {
			return existing, false, true
		}
	}
	counter, limit := &c.counted, maxReauthHolds
	switch {
	case query != nil:
		counter, limit = &c.capCounted, maxCapabilityHolds
	case ask.capWait:
		counter, limit = &c.waitCounted, maxCapabilityWaits
	}
	if *counter >= limit {
		return nil, false, false
	}
	*counter++
	wf = &reauthWorkflow{
		approvalID: approvalID, deadline: time.Now().Add(budget),
		done: make(chan struct{}), poll: holdPollInterval, stop: c.quit, query: query, epoch: c.epoch, grant: ask.grant, coord: c,
		signInLife: ask.signInLife,
	}
	c.workflows[approvalID] = wf
	return wf, true, true
}

// addStandingLocked records a capability approved for the rest of this run. The caller holds c.mu.
func (c *reauthCoordinator) addStandingLocked(capability adoscope.Capability) {
	if c.standing == nil {
		c.standing = map[adoscope.Capability]bool{}
	}
	c.standing[capability] = true
}

// endStanding is a live egress edit: it moves the epoch, so every answer to an earlier ask is refused,
// and empties the run's standing capabilities. Safe on a nil coordinator.
func (c *reauthCoordinator) endStanding() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.epoch++
	c.standing = nil
}

// epochNow is the epoch an ask taken now carries.
func (c *reauthCoordinator) epochNow() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.epoch
}

// holds reports whether capability was approved for the rest of this run.
func (c *reauthCoordinator) holds(capability adoscope.Capability) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.standing[capability]
}

// approvalReader is the one control-plane read a hold makes; an interface so
// tests can drive the classification without an HTTP server.
type approvalReader interface {
	readApproval(ctx context.Context, id uuid.UUID) (state types.ApprovalState, status int, err error)
}

// holdForReauth polls the APPROVAL until answered, the budget ends, or the
// caller disconnects. query is the capability hold's re-resolve ask, made on
// approval (capabilityResolve): a replacement escalation ends the hold with
// its id, and a sign-in or consent is waited on through chain. The re-auth
// hold (query nil) resolves nothing: an approval answers an empty result, and
// each waiting entry resolves its own grant.
func holdForReauth(ctx context.Context, poll time.Duration, stop <-chan struct{},
	base string, token *tokenSource, grantID uuid.UUID, query url.Values,
	client *http.Client, approvals approvalReader, approvalID uuid.UUID, chain func(context.Context, uuid.UUID) error,
) (types.ResolvedInjection, error) {
	tick := time.NewTicker(poll)
	defer tick.Stop()
	notFound := 0
	for {
		select {
		case <-stop:
			// Shutting down: not an expiry, the budget may have had time left.
			return types.ResolvedInjection{}, reauthEndedShutdown
		case <-ctx.Done():
			return types.ResolvedInjection{}, errReauthTimedOut
		case <-tick.C:
		}
		state, status, err := approvals.readApproval(ctx, approvalID)
		if err != nil || status != http.StatusNotFound {
			notFound = 0 // only an unbroken run of 404s ends the hold
		}
		switch {
		case err != nil, status >= 500:
			// Transient: a down control plane is not a decision.
			continue
		case status == http.StatusUnauthorized, status == http.StatusForbidden, status == http.StatusGone:
			// After a run is killed, auth/liveness middleware can answer
			// 401/403 before the CANCELLED row is readable; treat as terminal.
			return types.ResolvedInjection{}, reauthEndedRunGone
		case status == http.StatusNotFound:
			// A read racing the row's own insert answers 404 once; a row that
			// has really gone answers it every time.
			if notFound++; notFound >= reauth404Reads {
				return types.ResolvedInjection{}, reauthEndedRequestGone
			}
			continue
		}
		switch state {
		case types.ApprovalApproved:
			if query == nil {
				return types.ResolvedInjection{}, nil
			}
			out, next, rerr := capabilityResolve(ctx, base, token, grantID, query, client, approvalID, chain)
			if next != uuid.Nil {
				approvalID, notFound = next, 0
				continue
			}
			return out, rerr
		case types.ApprovalDenied, types.ApprovalExpired, types.ApprovalCancelled:
			return types.ResolvedInjection{}, reauthEndedAnswered
		}
	}
}

// replaced reports whether a capability hold ended replaced by another escalation (capabilityResolve).
func replaced(err error) bool {
	var next errReauthPending
	return errors.As(err, &next) && next.state == capabilityPendingState
}

// capabilityResolve is the capability hold's re-resolve once approvalID is approved. A replacement escalation
// (a capability_pending 423 naming another id) ends the hold with that errReauthPending: it is redeemed under
// its own id, on its own one hold, by every caller of this one. A sign-in or consent the ask now needs is
// waited on through chain, that approval's one shared wait, and then the hold's own query is asked again; the
// same sign-in asked for twice ends the hold. With no chain (no coordinator) the next id is polled here.
func capabilityResolve(ctx context.Context, base string, token *tokenSource, grantID uuid.UUID, query url.Values,
	client *http.Client, approvalID uuid.UUID, chain func(context.Context, uuid.UUID) error,
) (out types.ResolvedInjection, next uuid.UUID, err error) {
	waited := map[uuid.UUID]bool{}
	for {
		// Its own short bound, not the budget ctx: a deadline landing
		// mid-call would leave a mint success the proxy discards as expired.
		rctx, rcancel := context.WithTimeout(context.Background(), reauthFinalResolveTimeout)
		res, rerr := resolveInjectionQuery(rctx, base, token.Get(), grantID, query, client)
		rcancel()
		var pending errReauthPending
		switch {
		case !errors.As(rerr, &pending) || pending.approvalID == approvalID:
			if rerr != nil {
				return types.ResolvedInjection{}, uuid.Nil, reauthEndedResolve
			}
			return res, uuid.Nil, nil
		case chain == nil:
			return types.ResolvedInjection{}, pending.approvalID, nil
		case pending.state == capabilityPendingState:
			return types.ResolvedInjection{}, uuid.Nil, pending
		case waited[pending.approvalID]:
			return types.ResolvedInjection{}, uuid.Nil, reauthEndedResolve
		}
		waited[pending.approvalID] = true
		if werr := chain(ctx, pending.approvalID); werr != nil {
			return types.ResolvedInjection{}, uuid.Nil, werr
		}
	}
}

// maxApprovalReadBytes bounds an approval poll's answer: its requested scope is capped at 64 KiB where the
// sidecar raises it, and the rest of the row is small.
const maxApprovalReadBytes = 256 << 10

// errApprovalTooLarge is an approval answer past maxApprovalReadBytes; the hold reads it as no answer yet.
var errApprovalTooLarge = errors.New("approval answer larger than the proxy reads")

// httpApprovalReader reads GET /internal/approvals/{id} and reports the
// STATUS alongside the state, so this hold can tell a dead run from a slow one.
type httpApprovalReader struct {
	base   string
	token  *tokenSource
	client *http.Client
}

func (a httpApprovalReader) readApproval(ctx context.Context, id uuid.UUID) (types.ApprovalState, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		controlPlaneEndpoint(a.base, "/api/v1/internal/approvals/"+id.String()), nil)
	if err != nil {
		return "", 0, err
	}
	req.Header.Set("Authorization", "Bearer "+a.token.Get())
	resp, err := a.client.Do(req)
	if err != nil {
		return "", 0, err
	}
	// Closed unread past the bound: the hold needs the status and the state, never the rest of a body.
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", resp.StatusCode, nil
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxApprovalReadBytes+1))
	if err != nil {
		return "", resp.StatusCode, err
	}
	if len(raw) > maxApprovalReadBytes {
		return "", resp.StatusCode, errApprovalTooLarge
	}
	var ar struct {
		State types.ApprovalState `json:"state"`
	}
	if err := json.Unmarshal(raw, &ar); err != nil {
		return "", resp.StatusCode, err
	}
	return ar.State, resp.StatusCode, nil
}

// writeAWSSDKError answers an AWS-lane refusal with the shape both AWS SDKs
// parse as a modelled service error, instead of plain text — a 502 lets an
// SDK retry the same unparseable body ~20 times. SECURITY: message is the
// same masked, topology-redacted sentence as the decision log's Cause field,
// never a raw error or a credential.
func writeAWSSDKError(w http.ResponseWriter, status int, errType, message string) {
	w.Header().Set("x-amzn-errortype", errType)
	writeJSONStatus(w, status, "application/json", map[string]string{
		"__type":  errType,
		"message": message,
	})
}

// writeSSOUnauthorized answers a spent hold with the shape the AWS SDKs
// understand: 401 + __type UnauthorizedException, a modelled non-retryable
// error, not the 502 a refresh failure gives (which both SDKs retry).
func writeSSOUnauthorized(w http.ResponseWriter, sentence string) {
	writeAWSSDKError(w, http.StatusUnauthorized, "UnauthorizedException", sentence)
}

// isAWSSSOPortalHost matches portal.sso.<region>.amazonaws.com, anchored like
// isBedrockHost — a literal 5-label shape, never a substring match.
func isAWSSSOPortalHost(h string) bool {
	labels := strings.Split(h, ".")
	return len(labels) == 5 && labels[0] == "portal" && labels[1] == "sso" &&
		awsRegionLabel.MatchString(labels[2]) && labels[3] == "amazonaws" && labels[4] == "com"
}

// isAWSLane reports whether host is a genuine AWS SDK endpoint, so a
// dial/vet/credential-shaped refusal on it earns writeAWSSDKError's modelled
// body. TRUST BOUNDARY: narrower than isMITMHost/isLLMHost — conflating these
// is a body-shape bug only; isMITMHost alone still gates tunnel termination.
func isAWSLane(host string) bool {
	h := strings.TrimSuffix(strings.ToLower(host), ".")
	return isAWSSSOPortalHost(h) || isBedrockHost(h)
}

// reauthPendingFrom decodes the control plane's 423 body into the id to poll;
// a body that cannot be read fails closed rather than guessing.
func reauthPendingFrom(body []byte) (errReauthPending, bool) {
	var p struct {
		State      string `json:"state"`
		ApprovalID string `json:"approval_id"`
	}
	if json.Unmarshal(body, &p) != nil {
		return errReauthPending{}, false
	}
	id, err := uuid.Parse(p.ApprovalID)
	if err != nil || id == uuid.Nil {
		return errReauthPending{}, false
	}
	return errReauthPending{approvalID: id, state: p.State}, true
}

// reauthHoldError renders a hold failure for a log line, never the sandbox.
func reauthHoldError(err error) string { return fmt.Sprintf("credential re-auth hold: %v", err) }

// stopReauthHolds ends every open re-auth hold this proxy owns; nil-safe at
// every level.
func (p *Proxy) stopReauthHolds() {
	if p == nil || p.inject == nil {
		return
	}
	p.inject.reauth.stop()
}
