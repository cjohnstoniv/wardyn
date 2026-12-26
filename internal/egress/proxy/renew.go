// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/cjohnstoniv/wardyn/internal/identity"
	"io"
	"log/slog"
	"math"
	"net/http"
	"strings"
	"sync"
	"time"
)

// tokenSource holds the per-run token; the renew loop rotates it IN PLACE so every caller reads the
// CURRENT token, not one captured at startup.
//
// SECURITY: deliberately an explicit holder rather than an Authorization-injecting http.RoundTripper —
// the run token must NEVER reach a forward-egress or upstream-corp-proxy dial, and an auto-adding
// transport would make that leak one accidental client reuse away.
type tokenSource struct {
	mu  sync.RWMutex
	tok string
	// atMs is when tok was installed, the start-up token's or a renewal's, in unix ms, on the wall clock.
	// atBoot is the same instant on the boot clock (self_lapse.go's bootClock), which counts suspended time
	// and cannot be set, so quiet never reports less than the time that really passed.
	atMs   int64
	atBoot time.Duration
	// boot is that clock; nil is the system's.
	boot bootClock
	// nudge carries a request to renew sooner than the timed loop would; wake fills it, the plain loop drains it.
	nudge chan struct{}
	// recoveryKey is this proxy's recovery key (identity.RecoveryKeyHeader), drawn once and kept in memory only: a
	// recovery whose answer is lost is taken back by asking again with it. Fixed for the source's life.
	recoveryKey string
	// budget is the run's model budget, which a renewal's spent count raises; nil when the run has none. Set once,
	// before the renew loop starts.
	budget *modelBudget
}

func newTokenSource(tok string) *tokenSource {
	return &tokenSource{tok: tok, atMs: time.Now().UnixMilli(), atBoot: sysBootClock{}.Now(), nudge: make(chan struct{}, 1),
		recoveryKey: identity.NewRecoveryKey()}
}

// wake asks the renew loop to try soon without blocking; a nil source or channel does nothing.
func (t *tokenSource) wake() {
	if t == nil || t.nudge == nil {
		return
	}
	select {
	case t.nudge <- struct{}{}:
	default:
	}
}

// nudged is the channel wake fills; nil for a nil source, which a select never receives from.
func (t *tokenSource) nudged() <-chan struct{} {
	if t == nil {
		return nil
	}
	return t.nudge
}

// bootNow reads the source's boot clock.
func (t *tokenSource) bootNow() time.Duration {
	if t.boot != nil {
		return t.boot.Now()
	}
	return sysBootClock{}.Now()
}

// quiet is how long ago the current token was installed: how long this proxy has gone without renewing
// its run token. It is the longer of the wall-clock age and the boot-clock age, so a wall clock set back
// never shortens it, and it is as long as can be when the boot clock cannot be read. 0 for a nil source.
func (t *tokenSource) quiet(now time.Time) time.Duration {
	if t == nil {
		return 0
	}
	t.mu.RLock()
	defer t.mu.RUnlock()
	boot := t.bootNow()
	if boot == math.MaxInt64 || t.atBoot == math.MaxInt64 {
		return math.MaxInt64
	}
	return max(time.Duration(now.UnixMilli()-t.atMs)*time.Millisecond, boot-t.atBoot)
}

// cause is err as renewCause leaves the proxy, with this source's token and recovery key redacted.
func (t *tokenSource) cause(err error) string {
	if t == nil {
		return renewCause(err)
	}
	return renewCause(err, t.Get(), t.recoveryKey)
}

// Get returns the current token; a nil source yields "" (safe when no token is configured).
func (t *tokenSource) Get() string {
	if t == nil {
		return ""
	}
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.tok
}

// Set installs a freshly renewed token, visible to subsequent Get calls.
func (t *tokenSource) Set(tok string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.tok, t.atMs, t.atBoot = tok, time.Now().UnixMilli(), t.bootNow()
	t.mu.Unlock()
}

// renewed installs a renewal's token. The spent count goes first, so a gate this renewal opens admits no model call
// on an older count.
func (t *tokenSource) renewed(tok string, spent int64) {
	t.budget.raiseSpent(spent)
	t.Set(tok)
}

// FirstRenewGateEnv, set to "1" in a proxy's environment by the runner that replaces it, makes the proxy
// serve only after a token renewal under its own token has landed. A create does not set it. It is an
// environment variable, not a config key, so a proxy image that predates it ignores it.
const FirstRenewGateEnv = "WARDYN_PROXY_FIRST_RENEW_GATE"

const (
	renewRetry = time.Minute // first gap after a failed renew, and the floor on every gap
	// renewMaxInterval caps the gap between renews and the failure-backoff ceiling. It is half of
	// brokerOfflineBound (git_broker.go), so a proxy that reaches the organisation never meets that bound.
	renewMaxInterval = 15 * time.Minute
	renewTimeout     = 10 * time.Second // bounds one renew request
	// renewNudgeFloor is the least gap between tries when a refused Git request wakes the loop. It matches
	// inject.go's on-demand retry and caps renew tries, and so the server's auth rows, at 2 a minute.
	renewNudgeFloor = 30 * time.Second
	// renewClosedTimeout bounds one request while a replacement proxy's gate has not opened: the runner
	// waits 10 s for the proxy, so a first request that hangs must leave room for a retry.
	renewClosedTimeout = 3 * time.Second
	// renewExpiryMargin is how long before the held token expires the backoff's last attempts land, so a
	// control plane back before then is reached while that token still authenticates.
	renewExpiryMargin = 2 * time.Minute
	// renewGiveUpAfter mirrors the identity provider's tokenTTL (1h), spelled here rather than imported
	// since this sidecar never parses the JWT; past it the token being renewed is dead regardless of cause.
	renewGiveUpAfter = identity.RunTokenTTL
)

// renewStatusError is renewToken's typed refusal, carrying the control plane's status so the loop can
// tell apart: 403 (post-auth, run gone/terminal — PERMANENT, give up at once), 401 (refused but NOT proof
// of revocation — a Postgres blip looks identical, so back off and keep trying), and 5xx/transport (blip,
// same backoff).
type renewStatusError struct {
	Status int
	Body   string
}

func (e *renewStatusError) Error() string {
	return fmt.Sprintf("renew status %d: %s", e.Status, e.Body)
}

// renewErrClass is err as the proxy's log carries it: a status's number and never its body, a transport
// error's operation and the organisation's origin and never its URL's path, query or user info.
func renewErrClass(err error) string {
	var se *renewStatusError
	if errors.As(err, &se) {
		return fmt.Sprintf("renew status %d", se.Status)
	}
	return renewCause(err)
}

// logClass is renewErrClass with this source's token and recovery key redacted from a non-status error.
func (t *tokenSource) logClass(err error) string {
	var se *renewStatusError
	if errors.As(err, &se) {
		return renewErrClass(err)
	}
	return t.cause(err)
}

// permanent reports whether the control plane has ANSWERED, post-auth, that this run may never renew
// again. A 401 is deliberately NOT permanent.
func (e *renewStatusError) permanent() bool { return e.Status == http.StatusForbidden }

// renewerTuning is the loop's timing, held in one struct so tests can drive it at millisecond scale.
type renewerTuning struct {
	firstRetry   time.Duration
	maxInterval  time.Duration
	giveUpAfter  time.Duration
	expiryMargin time.Duration
	closedRetry  time.Duration // the gap between tries while a gate has not yet opened
	nudgeFloor   time.Duration // the least gap between a try and one a wake asks for
	// closedTimeout bounds one request while the gate is closed, so a hung first renewal cannot use up
	// the replace's whole wait before the next try. Zero means renewTimeout.
	closedTimeout time.Duration
	// recoverEvery and recoverJitter are recover mode's cadence (recover.go): every recoverEvery plus a uniform
	// jitter of up to ±recoverJitter, with no growth.
	recoverEvery, recoverJitter time.Duration
	jitter                      func(d time.Duration) time.Duration // nil: uniformJitter
	now                         func() time.Time
}

func defaultRenewerTuning() renewerTuning {
	return renewerTuning{
		firstRetry:    renewRetry,
		maxInterval:   renewMaxInterval,
		giveUpAfter:   renewGiveUpAfter,
		expiryMargin:  renewExpiryMargin,
		closedRetry:   time.Second,
		nudgeFloor:    renewNudgeFloor,
		closedTimeout: renewClosedTimeout,
		recoverEvery:  recoverEvery,
		recoverJitter: recoverJitter,
		now:           time.Now,
	}
}

// runTokenRenewer keeps ts populated with a FRESH run token for as long as ctx lives: renew, then sleep
// half the new token's remaining life (clamped to [renewRetry, renewMaxInterval]).
//
// The control plane decides whether renewal is still allowed; the loop decides how long to keep ASKING,
// since retrying forever on any failure would flood the audit log with auth.fail rows from a run that will
// never renew again: a post-auth 403 is PERMANENT (stop at once); a 401 or 5xx/transport failure backs off
// exponentially (a revoked token and a store blip are indistinguishable here, and giving up on the first
// 401 would brick every healthy long run's /internal/* calls on a Postgres flicker); past giveUpAfter since
// the last token actually held, it stops — one log line, since the sidecar has no audit writer, and it
// keeps running on a dead identity until the control plane's lapsed-token sweep removes it.
//
// Renews once immediately at startup rather than decoding the token's exp, trading one extra mint per run
// for no JWT parsing here.
func runTokenRenewer(ctx context.Context, ts *tokenSource, base string, client *http.Client) {
	runTokenRenewerTuned(ctx, ts, base, client, defaultRenewerTuning())
}

// retryGap is the wait before the next try after a failed renew: the backoff, except that it never
// passes the held token's life. The gap shrinks so the last tries land in the margin before the
// token expires, one firstRetry apart, while it still authenticates.
func (tune renewerTuning) retryGap(backoff time.Duration, heldExp, now time.Time) time.Duration {
	if !heldExp.After(now) {
		return backoff
	}
	if left := heldExp.Sub(now) - tune.expiryMargin; left < backoff {
		return max(left, tune.firstRetry)
	}
	return backoff
}

// renewSuccessGap is the wait after a renew or recovery that returned a token expiring at exp: half its
// remaining life, clamped to [firstRetry, maxInterval].
func renewSuccessGap(exp time.Time, tune renewerTuning) time.Duration {
	next := tune.maxInterval
	if half := time.Until(exp) / 2; half < tune.firstRetry {
		next = tune.firstRetry
	} else if half < tune.maxInterval {
		next = half
	}
	return next
}

// runTokenRenewerTuned is runTokenRenewer with its timing injected; see renewerTuning.
func runTokenRenewerTuned(ctx context.Context, ts *tokenSource, base string, client *http.Client, tune renewerTuning) {
	runTokenRenewerGated(ctx, ts, base, client, tune, nil)
}

// runTokenRenewerGated is runTokenRenewerTuned for a gated proxy (self_lapse.go). A gate that starts
// closed opens on the first success: until then the loop retries every tune.closedRetry, lapses g once
// its next try would pass firstRenewWithin, and lapses it at once on a permanent refusal; once open,
// later renew failures never close it. Past giveUpAfter from the last good token, or on a 401 once
// the held token's known expiry has passed, the loop enters recover mode (#4082): it asks the recover
// door every tune.recoverEvery until a recovery (back to renewing, g reopened), a 409 (the token is
// still live: one renew next), or a final 403 or 501, which lapses g. g's hardEnd bounds it. A paused g
// asks the same way, as runSelfLapseRenewer does, and its pause wakes a long wait: a live token is
// renewed, and g reopened, within a recover gap and a first retry of the control plane coming back,
// never a renew backoff. A nil g is the plain loop, which has no such bound and so gives up past
// giveUpAfter instead.
func runTokenRenewerGated(ctx context.Context, ts *tokenSource, base string, client *http.Client, tune renewerTuning, g *lapseGate) {
	lastGood := tune.now() // the startup token is the first "last good token"
	var heldExp time.Time  // the held token's expiry; unknown for the startup token
	backoff := tune.firstRetry
	recovering := false
	renewNext := false // a 409 from the recover door: the token is live, so renew it
	for {
		opened := false // this try's success reopened or opened g, so the pause read before it is stale
		// A wake that came before this try is answered by it.
		select {
		case <-ts.nudged():
		default:
		}
		paused, pause := g.pauseState() // before the try, so a pause during the try ends its wait too
		recovering = recovering || (!renewNext && paused)
		renewNext = false
		lastTry := time.Now()
		var sent time.Duration
		if g != nil {
			sent = g.clock.Now()
		}
		timeout := renewTimeout
		if tune.closedTimeout > 0 && g.isClosed() {
			timeout = tune.closedTimeout
		}
		rctx, cancel := context.WithTimeout(ctx, timeout)
		var next time.Duration
		if recovering {
			tok, exp, err := recoverToken(rctx, base, ts.Get(), ts.recoveryKey, client)
			cancel()
			var stop bool
			if next, stop = recoverAnswer(ctx, ts, g, sent, tok, err, tune); stop {
				return
			}
			if err == nil || isRecoverStatus(err, http.StatusConflict) {
				recovering, backoff, renewNext = false, tune.firstRetry, err != nil
			}
			if err == nil {
				lastGood, heldExp = tune.now(), exp
				next = renewSuccessGap(exp, tune)
				opened = true
			}
		} else if tok, exp, spent, err := renewToken(rctx, base, ts.Get(), client); err != nil {
			cancel()
			var stop bool
			if next, recovering, stop = renewFailed(ctx, ts, g, tune, err, lastGood, heldExp, &backoff); stop {
				return
			}
		} else {
			cancel()
			// A gate takes the token in its own critical section, so a result it refuses installs nothing.
			if g == nil {
				ts.renewed(tok, spent)
			} else if !g.renewed(sent, func() { ts.renewed(tok, spent) }) {
				return
			}
			opened = true
			// A wake that arrived while this renewal was in flight is already answered.
			select {
			case <-ts.nudged():
			default:
			}
			lastGood, heldExp = tune.now(), exp
			backoff = tune.firstRetry
			next = renewSuccessGap(exp, tune)
		}
		// A wake (a refused Git request) cuts the wait short, but never below nudgeFloor since the last try.
		// runSelfLapseRenewer (self_lapse.go) already retries every 30 s after a failure, so it takes no nudge,
		// and neither does recover mode, which keeps its own cadence.
		nudge := ts.nudged()
		if recovering {
			nudge = nil
		}
		if opened {
			// The pause channel read before the try is not the opened gate's. A pause that came in between
			// is answered by the next try, not after the timed wait.
			if paused, pause = g.pauseState(); paused {
				continue
			}
		}
		timer := time.NewTimer(next)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-g.Done():
			timer.Stop()
			return
		case <-timer.C:
		case <-pause:
		case <-nudge:
			floor := time.NewTimer(max(tune.nudgeFloor-time.Since(lastTry), 0))
			select {
			case <-ctx.Done():
				timer.Stop()
				floor.Stop()
				return
			case <-g.Done():
				timer.Stop()
				floor.Stop()
				return
			case <-timer.C:
			case <-floor.C:
			}
			floor.Stop()
		}
		timer.Stop()
	}
}

// renewFailed applies one failed renew for runTokenRenewerGated. A permanent refusal stops the loop, lapsing a gate
// that never opened. Past giveUpAfter from lastGood, a nil g gives up (stop) and a gate enters recover mode (recover),
// as it does on a 401 once heldExp, the held token's known expiry, has passed. Anything else backs off: *backoff
// doubles up to maxInterval once g is open, and a closed gate retries every closedRetry. next is the wait.
func renewFailed(ctx context.Context, ts *tokenSource, g *lapseGate, tune renewerTuning, err error, lastGood, heldExp time.Time, backoff *time.Duration) (next time.Duration, recover, stop bool) {
	var se *renewStatusError
	if errors.As(err, &se) && se.permanent() {
		slog.ErrorContext(ctx, "wardyn-proxy: run token renew refused permanently, giving up",
			slog.Int("status", se.Status), slog.String("err", ts.logClass(err)))
		g.refuseIfClosed(ts.cause(err))
		return 0, false, true
	}
	held := tune.now().Sub(lastGood)
	switch {
	case held >= tune.giveUpAfter && g == nil:
		slog.ErrorContext(ctx, "wardyn-proxy: run token renew has failed for longer than a token's lifetime, giving up",
			slog.Duration("failing_for", held), slog.String("err", ts.logClass(err)))
		return 0, false, true
	case g != nil && (held >= tune.giveUpAfter || isRecoverStatus(err, http.StatusUnauthorized) && !heldExp.IsZero() && tune.now().After(heldExp)):
		next = tune.recoverGap()
		g.failed(ts.cause(err), addSat(g.clock.Now(), next))
		slog.WarnContext(ctx, "wardyn-proxy: the held run token can no longer renew, asking to recover it",
			slog.Duration("failing_for", held), slog.Duration("retry_in", next), slog.String("err", ts.logClass(err)))
		return next, true, false
	}
	closed := g.isClosed()
	next = tune.retryGap(*backoff, heldExp, tune.now())
	if closed {
		// Nothing has been served and the replace is waiting on this: keep asking quickly.
		next = tune.closedRetry
	}
	if g != nil {
		g.failed(ts.cause(err), addSat(g.clock.Now(), next))
	}
	// SECURITY: the log line carries the error's class, never a response body or the token.
	slog.ErrorContext(ctx, "wardyn-proxy: run token renew failed, backing off (a refused Git request can bring the next try sooner)",
		slog.Duration("retry_in", next), slog.String("err", ts.logClass(err)))
	if !closed {
		*backoff = min(*backoff*2, tune.maxInterval)
	}
	return next, false, false
}

// isClosed reports a gate that has not opened yet; false for nil.
func (g *lapseGate) isClosed() bool {
	if g == nil {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.state == lapseClosed
}

// refuseIfClosed lapses a gate that never opened because the control plane refused its renewal for
// good, keeping that refusal as the cause. An open gate stays open; nil does nothing.
func (g *lapseGate) refuseIfClosed(cause string) {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.cause = cause
	if g.state == lapseClosed {
		g.lapseLocked(LapseRenewRefused)
	}
}

// renewToken POSTs /api/v1/internal/token/renew with the CURRENT run token and returns the fresh token
// plus its expiry, and the model tokens the control plane has recorded for the run (0 from one that sends none).
// Any non-200 becomes a *renewStatusError carrying status, so the caller can tell a permanent refusal from a blip.
func renewToken(ctx context.Context, base, token string, client *http.Client) (tok string, exp time.Time, spent int64, err error) {
	return tokenDoor(ctx, base, "/api/v1/internal/token/renew", token, "", client)
}

const (
	// maxTokenReply bounds a renew or recover reply: a token and its expiry are far shorter.
	maxTokenReply = 16 << 10
	// tokenDrainLimit bounds how much of a reply's remainder is read so the connection can be reused.
	tokenDrainLimit = 4 << 10
)

// tokenDoor POSTs path (the renew or the recover door) with token, and recoveryKey in identity.RecoveryKeyHeader
// when it is set, and returns the fresh token, its expiry and any spent count; any non-200 is a *renewStatusError. It never follows a
// redirect: net/http copies custom headers to the redirect's target, so the recovery key could reach another origin,
// and a 3xx is answered as any other non-200. client's transport and timeout are kept.
func tokenDoor(ctx context.Context, base, path, token, recoveryKey string, client *http.Client) (string, time.Time, int64, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, controlPlaneEndpoint(base, path), nil)
	if err != nil {
		return "", time.Time{}, 0, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if recoveryKey != "" {
		req.Header.Set(identity.RecoveryKeyHeader, recoveryKey)
	}
	noRedirect := *client
	noRedirect.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := noRedirect.Do(req)
	if err != nil {
		return "", time.Time{}, 0, fmt.Errorf("renew request: %w", err)
	}
	defer func() { _, _ = io.CopyN(io.Discard, resp.Body, tokenDrainLimit); _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<12))
		return "", time.Time{}, 0, &renewStatusError{Status: resp.StatusCode, Body: strings.TrimSpace(string(b))}
	}
	var out struct {
		Token       string `json:"token"`
		ExpiresAt   string `json:"expires_at"`
		SpentTokens int64  `json:"spent_tokens"`
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxTokenReply+1))
	if err != nil {
		return "", time.Time{}, 0, fmt.Errorf("read renew: %w", err)
	}
	if len(b) > maxTokenReply {
		return "", time.Time{}, 0, fmt.Errorf("renew reply is longer than %d bytes", maxTokenReply)
	}
	if err := json.Unmarshal(b, &out); err != nil {
		return "", time.Time{}, 0, fmt.Errorf("decode renew: %w", err)
	}
	if out.Token == "" {
		return "", time.Time{}, 0, errors.New("renew returned an empty token")
	}
	exp, err := time.Parse(time.RFC3339, out.ExpiresAt)
	if err != nil {
		return "", time.Time{}, 0, fmt.Errorf("parse renew expires_at: %w", err)
	}
	if !exp.After(time.Now()) {
		return "", time.Time{}, 0, errors.New("renew returned a token that has already expired")
	}
	return out.Token, exp, out.SpentTokens, nil
}
