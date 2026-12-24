// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/headerfold"
	"github.com/cjohnstoniv/wardyn/internal/secretmask"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// procRegistry is the proxy-process-global secret mask registry. SECURITY: every proxy-held
// credential is registered here, in every rendering it can appear in, so it's masked from decision-log
// stdout and sandbox-facing error bodies. A nil *Registry is safe (missed init is a no-op, not a panic).
var procRegistry = secretmask.NewRegistry()

// procMask registers v with procRegistry for the process's life (filed under uuid.Nil, never evicted).
func procMask(v []byte) { procMaskFor(uuid.Nil, v) }

// procMaskFor registers v under key: uuid.Nil for a sidecar (the process is the run), or a
// ViaOrgEngine's own key, evicted with the engine so no other run's engine scans or keeps it.
func procMaskFor(key uuid.UUID, v []byte) { _ = procRegistry.Add(key, v) } // process-local: no Backend, so it cannot fail

// InjectionConfig pairs an egress.InjectionRule with the credential grant the proxy mints from at
// startup. SECURITY: the minted secret lives only in proxy memory, never exposed to the sandbox.
// CONNECT tunnels (hostname-only TLS visibility) can't be injected into, so this is plain-HTTP only.
type InjectionConfig struct {
	egress.InjectionRule
	// GrantID: the credential_grant minted at startup via POST /api/v1/internal/credentials/mint.
	GrantID uuid.UUID `json:"grant_id"`
}

// injectRefreshMargin re-resolves an expiring injection this long before expiry; must be <= the
// provider's own refresh margin so the provider has refreshed by the time the proxy asks.
const injectRefreshMargin = 5 * time.Minute

// lastGoodGrace is how long past expiry an entry keeps serving its last-good header while re-resolve
// fails transiently; a definitive refusal drops the header at once regardless of grace. It never
// carries a header past the credential's own expiry (injEntry.lastGoodDeadline).
const lastGoodGrace = 15 * time.Minute

// envStaleCredentialMax shortens lastGoodGrace for this proxy (a duration; 0 serves no last-good value past the lease;
// inside the lease the last value is still served). Unset, unparseable, negative or longer than lastGoodGrace keeps lastGoodGrace.
const envStaleCredentialMax = "WARDYN_PROXY_STALE_CREDENTIAL_MAX"

// staleCredentialMax is the last-good bound past a lease: lastGoodGrace, or envStaleCredentialMax when shorter.
func staleCredentialMax() time.Duration {
	d, _ := ParseStaleCredentialMax(os.Getenv(envStaleCredentialMax))
	return d
}

// ParseStaleCredentialMax is the bound a WARDYN_PROXY_STALE_CREDENTIAL_MAX value gives. ok is false when the value is
// set but not used as written (unparseable, negative or longer than lastGoodGrace), so wardynd can say so at boot.
func ParseStaleCredentialMax(v string) (bound time.Duration, ok bool) {
	d, err := time.ParseDuration(v)
	if err != nil || d < 0 || d > lastGoodGrace {
		return lastGoodGrace, v == ""
	}
	return d, true
}

// lastGoodRetry paces re-resolves during last-good serving, so an outage is asked once per interval, not once per request.
const lastGoodRetry = 30 * time.Second

// injector holds the per-host injection headers: static (expiresAt==0) is fetched once at startup;
// dynamic (expiresAt!=0) re-resolves near expiry so a store-removed credential stops being injected.
type injector struct {
	mu     sync.Mutex // guards byHost lookups
	byHost map[string]*injEntry
	base   string
	token  *tokenSource
	client *http.Client
	// reauth owns the bounded mid-run credential re-auth workflows (credhold.go);
	// nil means "no hold" so a resolve that would have held fails closed instead.
	reauth    *reauthCoordinator
	approvals approvalReader
	// maskKey files this injector's credentials in procRegistry (procMaskFor).
	maskKey uuid.UUID
	// llmHeaders is Config.LLMHeaders by host key: the non-secret headers set on a gateway host's requests
	// (extra_headers.go). Immutable once the proxy is built, so no lock.
	llmHeaders map[string]map[string]string
	// secretHeaders is Config.LLMSecretHeaders by host key (secret_headers.go): filled once before the proxy
	// serves, each value then guarded by its own entry's reMu.
	secretHeaders map[string][]*secretHeader
}

type injectedHeader struct {
	name  string
	value string
	// jti names the credential (ResolvedInjection.JTI), so an upstream refusal of it can say which one went stale.
	jti string
	// placeholder is the rule's Placeholder: the bytes value replaces in the request's headers.
	placeholder string
}

// injEntry is one host's injection: grantID is immutable; header + expiresAt are guarded by reMu, and
// refreshing single-flights re-resolution. expiresAt==0 marks a static credential that never re-resolves.
type injEntry struct {
	grantID uuid.UUID
	reMu    sync.Mutex
	header  injectedHeader
	// reauth is the re-auth workflow open for this entry (single-flight stopping a second control-plane
	// call for one lapse). Guarded by reMu; the wait happens with reMu released (resolveCtx).
	reauth *reauthWorkflow
	// reauthSeq is pubSeq when this entry's ask opened or joined reauth: a later caller does not wait on a
	// hold opened before a newer publication. Guarded by reMu.
	reauthSeq uint64
	// requireTLS is the rule's transport declaration; immutable after buildInjector, so no lock needed.
	requireTLS bool
	// rule is the authored rule, kept for PinPath/PinQuery; immutable after buildInjector, so no lock needed.
	rule      egress.InjectionRule
	expiresAt int64 // unix ms
	// credExpiresAt is ResolvedInjection.CredentialExpiresAt: the credential's own expiry, 0 = none stated.
	credExpiresAt int64
	// retryAt is set while last-good is served after a transient failure, or a stale re-resolve
	// (install). Guarded by reMu.
	retryAt time.Time
	// staleJTI is the credential Azure DevOps refused after dropStale dropped the header: the next
	// re-resolve sends it as stale_jti, until a credential is installed. staleAt paces dropStale.
	// Guarded by reMu.
	staleJTI string
	staleAt  time.Time
	// refreshing is open while one caller re-resolves this entry, and closed when its answer is on the entry.
	// Another caller serves the header meanwhile if it is still good, or waits on it with its own ctx.
	// Guarded by reMu (resolveCtx, reresolve).
	refreshing chan struct{}
	// pubSeq counts the credentials a capability approval published onto this entry (publishResolved). A refresh
	// notes it when it starts and installs only if it is unchanged, so a delayed older answer never replaces a
	// newer publication. Only this entry's own refreshes and sign-in waits compare against it. Guarded by reMu.
	pubSeq uint64
}

// stillGood reports whether e's header may still be sent: there is one, and neither its lease nor the
// credential's own stated expiry has passed. Caller holds reMu.
func (e *injEntry) stillGood(now time.Time) bool {
	return e.header.value != "" && now.Before(time.UnixMilli(e.expiresAt)) &&
		(e.credExpiresAt == 0 || now.Before(time.UnixMilli(e.credExpiresAt)))
}

// servable reports whether e's header may be sent now without a re-resolve: there is one, and it is not
// past its refresh point (or it is static, or riding out an outage). Caller holds reMu.
func (e *injEntry) servable(now time.Time) bool {
	return e.header.value != "" &&
		(e.expiresAt == 0 || now.Before(time.UnixMilli(e.expiresAt).Add(-injectRefreshMargin)) || now.Before(e.retryAt))
}

// install writes a re-resolved credential onto e, pacing like an outage if the answer is already
// inside injectRefreshMargin (else every request would re-resolve: a mint + secret.read row). Caller holds reMu.
func (e *injEntry) install(resolved types.ResolvedInjection, now time.Time) {
	e.header = injectedHeader{name: resolved.Header, value: resolved.Value, jti: resolved.JTI, placeholder: e.rule.Placeholder}
	e.expiresAt, e.credExpiresAt = resolved.ExpiresAt, resolved.CredentialExpiresAt
	e.retryAt, e.staleJTI = time.Time{}, ""
	if e.expiresAt != 0 && !now.Before(time.UnixMilli(e.expiresAt).Add(-injectRefreshMargin)) {
		e.retryAt = earlier(now.Add(lastGoodRetry), e.lastGoodDeadline())
	}
}

// lastGoodDeadline is when e stops serving its header without a fresh resolve: staleCredentialMax
// past the lease, but never past the credential's own stated expiry. Caller holds reMu.
func (e *injEntry) lastGoodDeadline() time.Time {
	deadline := time.UnixMilli(e.expiresAt).Add(staleCredentialMax())
	if e.credExpiresAt != 0 {
		deadline = earlier(deadline, time.UnixMilli(e.credExpiresAt))
	}
	return deadline
}

// earlier returns the earlier of a and b.
func earlier(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}

// lastGood reports whether e may keep serving its header after a transient re-resolve failure,
// while the header isn't already dropped and now is before e.lastGoodDeadline. Caller holds reMu.
func (e *injEntry) lastGood(err error, now time.Time) bool {
	deadline := e.lastGoodDeadline()
	if !transientResolveFailure(err) || e.header.value == "" || e.expiresAt == 0 || !now.Before(deadline) {
		return false
	}
	// Paced, but never past the deadline: the fast path serves while now < retryAt.
	e.retryAt = earlier(now.Add(lastGoodRetry), deadline)
	return true
}

// transientResolveFailure reports whether a re-resolve failed because nothing answered (503 or no answer); every other failure is a refusal.
func transientResolveFailure(err error) bool {
	var se injectionStatusError
	if errors.As(err, &se) {
		return se.status == http.StatusServiceUnavailable
	}
	var ue *url.Error
	return errors.As(err, &ue)
}

// buildInjector mints each injection rule's secret once and formats its header. SECURITY: a rule
// whose host fails the exact allowlist is rejected — injection must never widen egress or leak a
// secret to a wildcard/approved host — and so is a second rule for a host that already has one.
// Any mint failure fails the whole startup closed.
//
// Kept without a production caller: the engine builds through buildInjectorFor with its mask key, and the injection
// tests (inject_test.go, placeholder_test.go and the rest) use this form with the default one.
func buildInjector(ctx context.Context, base string, token *tokenSource, pol *Policy, rules []InjectionConfig, client *http.Client) (*injector, error) {
	return buildInjectorFor(ctx, uuid.Nil, false, base, token, pol, rules, client)
}

// buildInjectorFor is buildInjector filing its credentials under maskKey. A via_org engine (lazyADO) resolves an Azure
// DevOps credential at its first request, where a lapsed sign-in raises a re-auth hold, not at boot: a boot resolve has
// no hold, and an engine is rebuilt after each idle release, so a sign-in that lapsed mid-run would fail the build and
// take the run's other via_org grants down with it.
func buildInjectorFor(ctx context.Context, maskKey uuid.UUID, lazyADO bool, base string, token *tokenSource, pol *Policy, rules []InjectionConfig, client *http.Client) (*injector, error) {
	inj := &injector{
		maskKey: maskKey,
		byHost:  make(map[string]*injEntry), base: base, token: token, client: client,
		reauth:    newReauthCoordinator(),
		approvals: httpApprovalReader{base: base, token: token, client: client},
	}
	for _, r := range rules {
		host := hostKey(r.Host)
		if host == "" {
			return nil, fmt.Errorf("injection rule with empty host")
		}
		if !pol.AllowedExactHost(host) {
			return nil, fmt.Errorf("injection rule host %q is not in the exact allowlist", host)
		}
		if r.GrantID == uuid.Nil {
			return nil, fmt.Errorf("injection rule for %q missing grant_id", host)
		}
		// One rule per host, refused before the second one is resolved: the map is keyed by host, so
		// a second rule would replace the first and its credential would ride the first's traffic.
		if _, dup := inj.byHost[host]; dup {
			return nil, fmt.Errorf("injection rule host %q has more than one rule; a host carries one credential", host)
		}
		if lazyADO && r.SecretName == types.ADOEntraAccessTokenSecret {
			// An entry with no header is never served: its first resolve is the request's own, with the hold.
			inj.byHost[host] = &injEntry{grantID: r.GrantID, requireTLS: r.RequireTLS, rule: r.InjectionRule}
			if err := inj.fileAliasHosts(pol, host, r.AliasHosts); err != nil {
				return nil, err
			}
			continue
		}
		// No hold at boot: this runs under the proxy's 30s startupCtx, seconds after dispatch refreshed the
		// credential synchronously, so a 423 here just fails closed like any other error.
		resolved, err := resolveInjectionQuery(ctx, base, token.Get(), r.GrantID, bootResolveQuery, client)
		if err != nil {
			return nil, fmt.Errorf("resolve injection for %q: %w", host, err)
		}
		// The control plane resolves header + formatted value server-side; the local rule only governs the host binding, gated above.
		inj.byHost[host] = &injEntry{
			grantID:    r.GrantID,
			header:     injectedHeader{name: resolved.Header, value: resolved.Value, jti: resolved.JTI, placeholder: r.Placeholder},
			requireTLS: r.RequireTLS,
			rule:       r.InjectionRule,
			expiresAt:  resolved.ExpiresAt,
			// The boot answer's own expiry, so a lapse before the first re-resolve stops at it too.
			credExpiresAt: resolved.CredentialExpiresAt,
		}

		// SECURITY: register in the process-global Registry so every rendering is masked from
		// decision-log output and sandbox-facing errors.
		registerHeaderCredentialFor(inj.maskKey, resolved.Value)
		if err := inj.fileAliasHosts(pol, host, r.AliasHosts); err != nil {
			return nil, err
		}
	}
	return inj, nil
}

// fileAliasHosts files host's entry under each of its rule's alias hosts too: the same pointer, so every name
// shares one resolve, refresh and sign-in hold under one rule. An alias outside the exact allowlist, or one
// that already carries a rule, fails startup closed, as a second rule for a host does.
func (i *injector) fileAliasHosts(pol *Policy, host string, aliases []string) error {
	for _, alias := range aliases {
		a := hostKey(alias)
		if !pol.AllowedExactHost(a) {
			return fmt.Errorf("injection rule alias host %q is not in the exact allowlist", a)
		}
		if _, dup := i.byHost[a]; dup {
			return fmt.Errorf("injection rule host %q has more than one rule; a host carries one credential", a)
		}
		i.byHost[a] = i.byHost[host]
	}
	return nil
}

// resolve returns host's current injection header: startup-minted for a static entry, re-resolved
// near expiry for a dynamic one. The bool reports whether a rule exists; a non-nil error means the
// dynamic credential couldn't refresh — SECURITY: the caller must fail closed, never forward a stale credential.
func (i *injector) resolve(host string) (injectedHeader, bool, error) {
	return i.resolveCtx(context.Background(), host)
}

// resolveCtx is resolve with the caller's context, needed by the re-resolve hold: the MITM request's
// ctx lets a disconnected SDK release reMu instead of pinning it for the whole re-auth budget.
func (i *injector) resolveCtx(ctx context.Context, host string) (injectedHeader, bool, error) {
	if i == nil {
		return injectedHeader{}, false, nil
	}
	key := hostKey(host)
	i.mu.Lock()
	e, ok := i.byHost[key]
	i.mu.Unlock()
	if !ok {
		return injectedHeader{}, false, nil
	}
	return i.resolveEntry(ctx, e, key, false)
}

// resolveEntry is resolveCtx for e. reMu guards the entry but is never held across a control-plane call or a
// HOLD: the re-resolve is a single flight (e.refreshing) that a caller with a still-good header does not wait
// for, and one whose header has run out waits for with its own ctx, so a hung-up SDK always leaves.
// signedIn is a caller whose sign-in hold was approved: it resolves e's own grant and joins no hold, and an
// answer asking for a sign-in again ends it (reauthEndedResolve) rather than holding round and round.
func (i *injector) resolveEntry(ctx context.Context, e *injEntry, key string, signedIn bool) (injectedHeader, bool, error) {
	for {
		e.reMu.Lock()
		now := time.Now()
		// A dropped header (empty) is never served: it re-resolves whatever its expiry says.
		if e.servable(now) {
			h := e.header
			e.reMu.Unlock()
			return h, true, nil // static, dynamic and still fresh, or riding out an outage
		}
		if wf := e.reauth; wf != nil && !signedIn {
			if wf.finished() {
				// Hold over: drop it and re-resolve (the owner may have signed in, or the control plane
				// may name a new request). The coordinator still holds the old workflow by approval id
				// so a repeat 423 gets its terminal result at once.
				e.reauth = nil
				e.reMu.Unlock()
				continue
			}
			if e.reauthSeq != e.pubSeq {
				// This entry joined it before a credential an approval has published since: ask afresh rather than
				// wait on a person for it. A 423 naming the same approval joins the same hold again.
				e.reauth = nil
				e.reMu.Unlock()
				continue
			}
			// A hold is open: join it rather than make a second control-plane call for one lapse; reMu released first.
			e.reMu.Unlock()
			if _, err := wf.await(ctx); err != nil {
				e.dropIfFinished(wf)
				return injectedHeader{}, true, fmt.Errorf("re-resolve injection for %q: %w", key, err)
			}
			return i.afterSignIn(ctx, e, key, wf)
		}

		// One re-resolve is out: serve the header while it is still good, otherwise wait with the caller's ctx.
		if ch := e.refreshing; ch != nil {
			if e.stillGood(now) {
				h := e.header
				e.reMu.Unlock()
				return h, true, nil
			}
			e.reMu.Unlock()
			select {
			case <-ch:
			case <-ctx.Done():
			}
			// Both may be ready at once, and select then picks either: a request that has ended takes no answer.
			if err := ctx.Err(); err != nil {
				return injectedHeader{}, true, fmt.Errorf("re-resolve injection for %q: %w", key, err)
			}
			continue
		}
		// This caller re-resolves, and learns the answer itself: a refusal or failure reaches the request that asked.
		var query url.Values
		if e.staleJTI != "" {
			query = url.Values{"stale_jti": {e.staleJTI}}
		}
		e.refreshing = make(chan struct{})
		seq := e.pubSeq
		e.reMu.Unlock()
		return i.reresolve(ctx, e, key, query, seq, signedIn)
	}
}

// afterSignIn ends e's part in the approved sign-in hold wf and resolves e's own credential. The hold resolved
// nothing: an approval may stand behind several entries, and each resolves its own grant under its own fence.
func (i *injector) afterSignIn(ctx context.Context, e *injEntry, key string, wf *reauthWorkflow) (injectedHeader, bool, error) {
	e.reMu.Lock()
	if e.reauth == wf {
		e.reauth = nil // the hold is over
	}
	e.reMu.Unlock()
	return i.resolveEntry(ctx, e, key, true)
}

// reresolve asks the control plane for e's credential with reMu released. The caller has opened e.refreshing;
// reresolve closes it once the answer is on the entry, before any re-auth wait, so later callers join that hold.
// seq is the entry's pubSeq when the flight opened: an answer is installed only if no capability publication
// has landed since, else the entry keeps the newer credential (the flight still ends). signedIn is resolveEntry's.
func (i *injector) reresolve(ctx context.Context, e *injEntry, key string, query url.Values, seq uint64,
	signedIn bool) (injectedHeader, bool, error) {
	landed := false
	defer func() {
		if !landed { // the ask panicked: end the flight, or every later caller waits on it for good
			e.reMu.Lock()
			close(e.refreshing)
			e.refreshing = nil
			e.reMu.Unlock()
		}
	}()
	var resolved types.ResolvedInjection
	var err error
	for {
		resolved, err = resolveInjectionQuery(ctx, i.base, i.token.Get(), e.grantID, query, i.client)
		e.reMu.Lock()
		// Azure DevOps refused a credential while this ask was out (dropStale), and the answer is that same
		// credential: ask again with the hint, or the refused credential goes back on the entry and the hint is lost.
		if err != nil || e.staleJTI == "" || resolved.JTI != e.staleJTI || query.Get("stale_jti") == e.staleJTI {
			break
		}
		query = url.Values{"stale_jti": {e.staleJTI}}
		e.reMu.Unlock()
	}
	landed = true
	close(e.refreshing)
	e.refreshing = nil
	superseded := e.pubSeq != seq
	if err == nil {
		// Masked before the header is visible to any other caller.
		registerHeaderCredentialFor(i.maskKey, resolved.Value)
		if !superseded {
			e.install(resolved, time.Now())
		} else if !e.servable(time.Now()) {
			// An approval published a credential while this ask was out; it is the entry's, but it has since been
			// refused or has run out, and this older answer must not stand in for it: ask again.
			e.reMu.Unlock()
			return i.resolveEntry(ctx, e, key, signedIn)
		}
		h := e.header
		e.reMu.Unlock()
		return h, true, nil
	}
	if ctx.Err() != nil && transientResolveFailure(err) {
		// The caller went away mid-ask, which says nothing about the control plane: arm neither
		// last-good nor its pacing, and leave the entry for the next caller to re-resolve.
		e.reMu.Unlock()
		return injectedHeader{}, true, fmt.Errorf("re-resolve injection for %q: %w", key, err)
	}
	if e.lastGood(err, time.Now()) {
		h, until := e.header, e.lastGoodDeadline()
		e.reMu.Unlock()
		class, status := transientClass(err)
		slog.WarnContext(ctx, "wardyn-proxy: re-resolving an injected credential failed transiently; serving the last-good value",
			slog.String("host", key), slog.Time("until", until), slog.String("class", class), slog.Int("status", status))
		return h, true, nil
	}
	// Definitive, or grace spent: drop the header now so nothing later serves it as last-good (a 423 counts).
	// Not when an approval published it while this ask was out: the cache keeps the newer credential, and the
	// refusal still reaches this caller below.
	if !superseded {
		e.header, e.retryAt = injectedHeader{}, time.Time{}
	}
	if signedIn {
		// The sign-in was approved and this entry's own credential still could not be resolved.
		e.reMu.Unlock()
		return injectedHeader{}, true, fmt.Errorf("re-resolve injection for %q: %w", key, reauthEndedResolve)
	}
	var pending errReauthPending
	if !errors.As(err, &pending) {
		e.reMu.Unlock()
		// errReauthTimedOut travels out wrapped but intact: errors.Is still answers true on a wrapped sentinel.
		return injectedHeader{}, true, fmt.Errorf("re-resolve injection for %q: %w", key, err)
	}
	// 423: the control plane needs a human — open or join the workflow by approval id, publish it, release reMu before waiting.
	if i.reauth == nil || i.approvals == nil {
		e.reMu.Unlock()
		// No hold lane on this injector: the 423 is a refusal to report, but nothing expired.
		return injectedHeader{}, true, fmt.Errorf("re-resolve injection for %q: %w", key,
			errReauthEnded{reason: "this proxy has no re-auth hold lane"})
	}
	wf, fresh, admitted := i.reauth.admit(pending.approvalID, holdCap(ctx, credentialReauthBudget()))
	if !admitted {
		e.reMu.Unlock()
		return injectedHeader{}, true, fmt.Errorf("re-resolve injection for %q: %w", key, errReauthCapped)
	}
	e.reauth, e.reauthSeq = wf, seq
	e.reMu.Unlock()
	if fresh {
		// No grant: the sign-in hold only waits for the approval, and each entry behind it resolves its own.
		go wf.run(i.base, i.token, uuid.Nil, i.client, i.approvals)
	}
	// Wait here, not around resolveCtx's loop: looping back would re-read the entry, see the terminal sticky
	// workflow, drop it and re-resolve — round and round.
	if _, herr := wf.await(ctx); herr != nil {
		e.dropIfFinished(wf)
		return injectedHeader{}, true, fmt.Errorf("re-resolve injection for %q: %w", key, herr)
	}
	return i.afterSignIn(ctx, e, key, wf)
}

// dropStale drops host's header after Azure DevOps refused the credential named jti, so the host's
// next request re-resolves with stale_jti. The control plane decides what the hint means (a newer
// credential it already holds, or a fresh one); the proxy only asks.
//
// Paced: at most one drop per entry per lastGoodRetry, and none once the entry holds another
// credential than jti, so concurrent refusals of one header make one re-resolve, and a credential
// refused again straight after its re-resolve is not asked about in a loop.
func (i *injector) dropStale(host, jti string) {
	if i == nil {
		return
	}
	key := hostKey(host)
	i.mu.Lock()
	e, ok := i.byHost[key]
	i.mu.Unlock()
	if !ok {
		return
	}
	e.reMu.Lock()
	defer e.reMu.Unlock()
	now := time.Now()
	if e.header.value == "" || e.header.jti != jti || now.Before(e.staleAt.Add(lastGoodRetry)) {
		return
	}
	e.header, e.retryAt = injectedHeader{}, time.Time{}
	e.staleJTI, e.staleAt = jti, now
}

// reresolveStale is dropStale followed at once by the re-resolve, for a request that will be
// retried with the answer. The re-resolve is resolveCtx's own: single-flighted on refreshing, and a 423
// joins the re-auth hold exactly as an expiry re-resolve does. A paced drop re-resolves nothing and
// answers the header the entry holds.
func (i *injector) reresolveStale(ctx context.Context, host, jti string) (injectedHeader, error) {
	i.dropStale(host, jti)
	h, _, err := i.resolveCtx(ctx, host)
	return h, err
}

// dropIfFinished takes a workflow off the entry only once terminal: a caller that hangs up must
// leave a live hold in place, or the next retry would spare-mint before joining the same workflow.
func (e *injEntry) dropIfFinished(wf *reauthWorkflow) {
	if !wf.finished() {
		return
	}
	e.reMu.Lock()
	if e.reauth == wf {
		e.reauth = nil // the next caller re-resolves
	}
	e.reMu.Unlock()
}

// requiresTLS reports whether host's injection rule declares require_tls, without minting or
// re-resolving: the plain lane uses it to decide whether to refuse, and a refusal must not touch the
// credential. False for an unknown host.
func (i *injector) requiresTLS(host string) bool {
	if i == nil {
		return false
	}
	key := hostKey(host)
	i.mu.Lock()
	e, ok := i.byHost[key]
	i.mu.Unlock()
	return ok && e.requireTLS
}

// Credential mask renderings

// registerHeaderCredentialFor registers every rendering of ONE header credential with the
// mask registry (mirrors upstreamProxy.maskValues).
//
// TRUST BOUNDARY (per-rendering, not per-credential): mask is exact bytes, so registering only
// "Bearer sk-…" would leave a bare "sk-…" unmasked in sandbox-facing errors/logs. Registers, in
// order: the formatted value, the credential alone, the base64-decoded "user:pass" if Basic, and the
// password alone. Residual: only these exact-byte forms are caught, not one glued to a suffix,
// hex-encoded, or model-narrated. Each is filed under key (procMaskFor): uuid.Nil in a sidecar, a
// ViaOrgEngine's own key at the organisation.
func registerHeaderCredentialFor(key uuid.UUID, formatted string) {
	if formatted == "" {
		return
	}
	procMaskFor(key, []byte(formatted))
	i := strings.LastIndexByte(formatted, ' ')
	if i < 0 || i+1 >= len(formatted) {
		return // no scheme prefix: the formatted value IS the credential
	}
	tail := formatted[i+1:]
	procMaskFor(key, []byte(tail))
	dec, err := base64.StdEncoding.DecodeString(tail)
	if err != nil {
		return
	}
	if c := bytes.IndexByte(dec, ':'); c >= 0 && c+1 < len(dec) {
		procMaskFor(key, dec)
		procMaskFor(key, dec[c+1:])
	}
}

// registerBasicAuthCredential registers a credential sent via http.Request.SetBasicAuth(user, tok) —
// the git-broker installation token and the PAT lane's minted token.
//
// TRUST BOUNDARY: SetBasicAuth sends base64(user+":"+tok), not tok — registering only the raw token
// would leave the actual wire form unmasked in a transport error. Both go in via registerHeaderCredentialFor.
func registerBasicAuthCredential(key uuid.UUID, user, tok string) {
	if tok == "" {
		return
	}
	procMaskFor(key, []byte(tok))
	registerHeaderCredentialFor(key, "Basic "+base64.StdEncoding.EncodeToString([]byte(user+":"+tok)))
}

// stripSandboxCredentials removes every credential header the sandbox may have put on a request
// about to carry an operator-brokered one.
//
// TRUST BOUNDARY (single definition, never re-spelled at a call site): the brokered header alone
// isn't enough, since the sandbox picks other headers too — a rule injecting under X-Api-Key would
// leave a sandbox `Authorization: Bearer <key>` untouched, letting the upstream choose which wins.
//
// The fixed list (vendor-doc-verified) covers every header a brokered vendor reads as a credential
// (Authorization, X-Api-Key, Api-Key, X-Auth-Token, Private-Token, X-Goog-Api-Key,
// X-Amz-Security-Token, X-Functions-Key, X-Access-Token, Anthropic-Api-Key, Cookie).
// Proxy-Authorization is hop-by-hop, already stripped elsewhere. owned is stripped alongside the
// list since it can't know a rule-specific header; an injected request overwrites it, a pin-withheld one doesn't.
// Names are compared ignoring punctuation and case.
func stripSandboxCredentials(h http.Header, owned string) {
	ownedFold := headerfold.Fold(owned)
	for k := range h {
		kf := headerfold.Fold(k)
		if owned != "" && kf == ownedFold {
			delete(h, k)
			continue
		}
		if slices.Contains(strippedCredentialFolds, kf) {
			delete(h, k)
		}
	}
}

// strippedCredentialFolds is strippedCredentialHeaders as headerfold.Fold reads each name.
var strippedCredentialFolds = func() []string {
	out := make([]string, len(strippedCredentialHeaders))
	for i, name := range strippedCredentialHeaders {
		out[i] = headerfold.Fold(name)
	}
	return out
}()

// strippedCredentialHeaders is the fixed list stripSandboxCredentials removes. An admin's extra gateway
// header may not take any of these names (ReservedExtraHeader).
var strippedCredentialHeaders = []string{
	"Authorization",
	"X-Api-Key",
	"Api-Key",
	"X-Auth-Token",
	"Anthropic-Api-Key",
	"Cookie",
	"Private-Token",
	"X-Access-Token",
	"X-Amz-Security-Token",
	"X-Functions-Key",
	"X-Goog-Api-Key",
}

// injectableTransport reports whether a brokered credential may attach to a forward request bound
// for scheme://host:port.
//
// TRUST BOUNDARY: injection keys on the lowercased hostname alone, and the sandbox picks the
// transport, so `POST http://<host>:443/…` on the plain lane could attach the credential to a
// cleartext request — no-resident-secrets still holds, but the value leaves the proxy unencrypted.
//
//   - https: the proxy runs the TLS leg. Always injectable.
//   - cleartext to 443/8443/9443 (tlsConventionalPorts): never, whatever the allowlist says.
//   - cleartext to an https-only host (isLLMHost): never.
//   - cleartext to port 80 with a bare allowlist entry: injectable.
//   - cleartext to any other port: only when the operator authored that port (Policy.AuthoredPortFor).
//
// Refusal here means no injection (upstream answers 401), never a deny.
//
// Residual: an https-only vendor with no table entry is closed via `require_tls` on the rule instead.
func (p *Proxy) injectableTransport(scheme, host string, port int) bool {
	if strings.EqualFold(scheme, "https") {
		return true // the proxy itself runs the TLS leg
	}
	if tlsConventionalPorts[port] {
		return false // unconditional clamp: an authored :8443 does not re-admit it
	}
	if p.isLLMHost(host) {
		return false
	}
	// Port 80 asks the BARE question (a bare entry is silent about port);
	// every other port asks AuthoredPortFor, so vendor.example:8443 is
	// credentialed only on that port.
	return (port == defaultPortForScheme("http") && p.policy.AllowedBareExactHost(host)) ||
		p.policy.AuthoredPortFor(host, port)
}

// tlsConventionalPorts: 443 plus the two alternates every appliance ships as its HTTPS port.
// Cleartext injection is refused to all of them regardless of authoring, since the sandbox still picks
// the scheme; an https-only vendor outside this set is served by `require_tls` on the rule instead.
var tlsConventionalPorts = map[int]bool{443: true, 8443: true, 9443: true}

// applyInjection is the plain forward lane's credential injection, split deliberately: the proxy
// decides whether the transport may carry a brokered credential (needs policy/vendor table), the
// injector decides whether a rule matches the host. A host with no rule is left untouched either way. It reports
// whether it put a credential on req, or a header of a configured gateway's that may carry one. The rule is resolved
// once, with the request's context; a matched rule whose credential cannot be resolved returns that error and the
// caller refuses the request, so the sandbox's own credential headers are never forwarded in its place.
func (p *Proxy) applyInjection(req *http.Request, host string, port int) (bool, error) {
	// Before any early return: the sandbox's spelling of a gateway's secret header never rides to its host.
	p.stripSecretHeaderNames(req.Header, host)
	if req.URL == nil || !p.injectableTransport(req.URL.Scheme, host, port) {
		return false, nil
	}
	h, ok, err := p.inject.resolveCtx(req.Context(), host)
	if err != nil {
		return false, err
	}
	// The same routing-header strip the brokered and terminated-tunnel lanes run, before the
	// rule's credential attaches: the rule's own header is the one it keeps.
	owned := ""
	if ok {
		owned = h.name
	}
	p.stripGatewayRoutingHeaders(req.Header, host, owned)
	injected := ok && p.inject.applyHeader(req, host, port, h)
	extra := p.extraHeadersApply(host, port, req.URL.Scheme == "https")
	p.applyExtraHeaders(req.Header, host, port, req.URL.Scheme == "https", owned)
	if _, err := p.applySecretHeaders(req.Context(), req.Header, host, port, req.URL.Scheme == "https", req.URL.EscapedPath(), injected, owned); err != nil {
		return false, err
	}
	return injected || extra, nil
}

// refusePlainInjection answers a plain-lane request whose host-owned credential could not be resolved: a deny
// row and a 502, nothing sent upstream. A caller that hung up was never refused, so it is answered with nothing.
func (p *Proxy) refusePlainInjection(w http.ResponseWriter, r *http.Request, host string, port int, err error) {
	if r.Context().Err() != nil {
		return
	}
	source := ruleSourceLLMMITM // the MITM lane's choice: the model-host source only for a model host
	if !p.isLLMHost(host) {
		source = ruleSourceArtifactMITM
	}
	if !p.emitSecretHeaderDeny(r, host, port, source, err) {
		p.emitLLMDecision(r, host, port, egress.Deny, source, nil)
	}
	p.httpErrorShaped(w, p.shapeOfHost(host), host, "injected credential refresh failed", err, http.StatusBadGateway,
		brokeredFault{port: port, ruleSource: source, reason: reasonCredentialUnavailable})
}

// apply strips the sandbox's own credential headers and sets the injected one if an exactly-allowed
// rule matches req's host. A rule whose credential cannot be resolved is left unapplied here and reports false;
// the plain lane resolves first and refuses that request (applyInjection) before it reaches this. It reports
// whether it injected.
func (i *injector) apply(req *http.Request, host string, port int) bool {
	h, ok, err := i.resolve(host)
	if err != nil || !ok {
		return false
	}
	return i.applyHeader(req, host, port, h)
}

// applyHeader is apply for an already resolved header h.
func (i *injector) applyHeader(req *http.Request, host string, port int, h injectedHeader) bool {
	tls := strings.EqualFold(req.URL.Scheme, "https")
	if h.placeholder != "" {
		if i.allowsInjection(host, port, tls, req.Method, req.URL.Path, req.URL.EscapedPath(), req.URL.RawQuery) {
			fillPlaceholder(req.Header, h)
			return true
		}
		return false
	}
	// A host-owned rule: strip always, inject only where the rule's PIN allows — same two decisions the
	// MITM lane makes, or the pin is bypassable by skipping TLS. A placeholder replacement (above)
	// deliberately keeps the scheme and the other headers.
	stripSandboxCredentials(req.Header, h.name)
	if !i.allowsInjection(host, port, tls, req.Method, req.URL.Path, req.URL.EscapedPath(), req.URL.RawQuery) {
		return false
	}
	req.Header.Set(h.name, h.value)
	return true
}

// fillPlaceholder swaps a placeholder rule's bytes for its secret in the rule's own header
// (Authorization unless the rule names another). Nothing is stripped: the sandbox's header
// carries the placeholder, which is no credential. A placeholder in any other header, inside an
// encoding (Basic auth's base64), or in a URL or body passes unchanged.
func fillPlaceholder(h http.Header, hdr injectedHeader) {
	vs := h[http.CanonicalHeaderKey(hdr.name)]
	for i, v := range vs {
		vs[i] = strings.ReplaceAll(v, hdr.placeholder, hdr.value)
	}
}

// bootResolveQuery marks the sidecar's boot-time resolves (mirrors adoResolvePhase/adoResolvePhaseBoot).
var bootResolveQuery = url.Values{"phase": {"boot"}}

// maxInjectionResponse bounds one resolve answer: the largest credential envelope (an AWS session token or a
// signed JWT with its header name and metadata) is far below it.
const maxInjectionResponse = 64 << 10

// transientClass names a transient resolve failure for the log without its response body: "unavailable" for a
// 503 (with its status), "no-answer" when nothing answered.
func transientClass(err error) (string, int) {
	var se injectionStatusError
	if errors.As(err, &se) {
		return "unavailable", se.status
	}
	return "no-answer", 0
}

// resolveInjectionQuery calls GET /api/v1/internal/injection/{grantID} with the run token. SECURITY: the
// only place the proxy obtains secret values, structurally unreachable from the sandbox. query carries
// the boot phase, the Azure DevOps capability hold's per-(host, capability) ask (ado_hold.go) or a
// stale_jti; nil is the plain resolve.
func resolveInjectionQuery(ctx context.Context, base, token string, grantID uuid.UUID, query url.Values, client *http.Client) (types.ResolvedInjection, error) {
	target := controlPlaneEndpoint(base, "/api/v1/internal/injection/"+grantID.String())
	if len(query) > 0 {
		target += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return types.ResolvedInjection{}, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := client.Do(req)
	if err != nil {
		return types.ResolvedInjection{}, fmt.Errorf("injection request: %w", err)
	}
	// Closed without draining: an oversized answer is abandoned, never read to its end.
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		// Echo only a short slice: this error reaches the sandbox on the MITM refresh-failure path, so
		// 1 KiB is enough to diagnose without a full relay (masked, see httpError).
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		// 423 is not a refusal: it becomes a typed error the re-resolve path can HOLD on (credhold.go),
		// checked before the generic status-error branch.
		if resp.StatusCode == http.StatusLocked {
			if pending, ok := reauthPendingFrom(b); ok {
				return types.ResolvedInjection{}, pending
			}
		}
		return types.ResolvedInjection{}, injectionStatusError{status: resp.StatusCode, body: strings.TrimSpace(string(b))}
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxInjectionResponse+1))
	if err != nil {
		return types.ResolvedInjection{}, fmt.Errorf("read injection: %w", err)
	}
	if len(raw) > maxInjectionResponse {
		return types.ResolvedInjection{}, fmt.Errorf("injection resolve answer exceeds %d bytes", maxInjectionResponse)
	}
	var ri types.ResolvedInjection
	if err := json.Unmarshal(raw, &ri); err != nil {
		return types.ResolvedInjection{}, fmt.Errorf("decode injection: %w", err)
	}
	if ri.Header == "" || ri.Value == "" {
		return types.ResolvedInjection{}, fmt.Errorf("injection resolve returned empty header/value")
	}
	return ri, nil
}

// allowsInjection reports whether host's rule lets THIS request carry the credential; true for an
// unknown host and every unpinned rule, so every lane but captured-AWS-SSO is unchanged. port is the
// destination port, tls whether the proxy runs the leg to it, path the decoded path and wirePath the
// escaped path the lane forwards (originAllows).
func (i *injector) allowsInjection(host string, port int, tls bool, method, path, wirePath, rawQuery string) bool {
	if i == nil {
		return true
	}
	key := hostKey(host)
	i.mu.Lock()
	e, ok := i.byHost[key]
	i.mu.Unlock()
	if !ok {
		return true
	}
	return e.rule.AllowsInjection(method, path, rawQuery) && originAllows(e.rule, port, tls, wirePath)
}

// originAllows binds a rule with path_prefixes to its provider's origin and to one spelling of the path.
// The credential rides only when the proxy's own leg to the upstream is TLS (a provider's base_url is always
// https), only to the rule's port (a rule with prefixes and no port never carries it), and only for a request
// whose wire path types.CredentialPathAllowed passes, the check a provider write holds each harness's
// brokered path to as well. A rule with alias hosts and no prefixes is bound to TLS on its port on every name,
// base_url's host included. Any other rule is unchanged: it carries no prefix or port.
func originAllows(r egress.InjectionRule, port int, tls bool, wirePath string) bool {
	if len(r.PathPrefixes) == 0 {
		if len(r.AliasHosts) > 0 { // a rule with alias hosts is bound to TLS on its port on every name
			return tls && port == r.Port
		}
		return r.Port == 0 || port == r.Port
	}
	if !tls || r.Port == 0 || port != r.Port {
		return false
	}
	return types.CredentialPathAllowed(wirePath, r.PathPrefixes)
}

// applyCredential puts a rule's credential on an upstream request.
//
// Strip and inject are two decisions, not one: a host with a host-owned injection rule always has
// the sandbox's headers removed, whether or not the pin then supplies one — a request the pin doesn't
// cover forwards with neither header, keeping the sandbox's header from reaching the portal on
// requests the pin narrows. A placeholder replacement deliberately keeps the scheme and the other
// headers.
//
// ownedHeader == "" means no rule governs this host, so nothing is stripped.
func applyCredential(h http.Header, ownedHeader string, hdr *injectedHeader) {
	if hdr != nil && hdr.placeholder != "" {
		fillPlaceholder(h, *hdr)
		return
	}
	if ownedHeader == "" {
		return
	}
	stripSandboxCredentials(h, ownedHeader)
	if hdr != nil {
		h.Set(hdr.name, hdr.value)
	}
}
