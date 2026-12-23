// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// The operator-extensible egress baseline: SiteEgress.BaselineHosts (exact hostnames) and the
// internal_hosts entries marked Baseline (the entry's own host, never its subdomains). Both LOWER the egress grade and
// the CC3 floor an api_key to an internal host would otherwise raise, so they have ONE writer and one
// gate: securityOps, held for a second human under WARDYN_GOVERNANCE_SECOND_HUMAN, audited with both
// before and after sets. Both live in the site-config document, but PUT /site-config never changes
// either; only the boot seed file may declare a mark, once, on an empty document.
package api

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"slices"
	"strings"

	"golang.org/x/net/publicsuffix"

	"github.com/cjohnstoniv/wardyn/internal/composer"
	"github.com/cjohnstoniv/wardyn/internal/db"
	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/hostrules"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

const (
	govKindEgressBaseline   = types.GovernanceTargetEgressBaseline
	govEgressBaselineKey    = "egress.baseline_hosts"
	maxEgressBaselineHosts  = 256
	egressBaselineWriteName = "governance.egress_baseline.write"
)

// egressBaselineBody is PUT /governance/egress-baseline's body, GET's response and the state a change
// is hashed over: the whole declaration. A PUT replaces both lists, so an omitted one is cleared.
type egressBaselineBody struct {
	BaselineHosts        []string `json:"baseline_hosts"`
	InternalHostSuffixes []string `json:"internal_host_suffixes"`
	// TLSPostQuantum is egress.tls.post_quantum: "" (report, the default) or require. Omitted when
	// default, so a stored state's hash and a client that predates it are unchanged. On a PUT, omitted keeps
	// the stored value and an explicit report lowers it (keepStoredPostQuantum).
	TLSPostQuantum string `json:"tls_post_quantum,omitempty"`
}

func normalizeHostName(raw string) string { return strings.ToLower(strings.TrimSpace(raw)) }

// validBaselineName refuses anything but an exact hostname: ValidApprovedHost refuses a wildcard,
// scheme, port or path, and an address is not a name an operator vouches for.
func validBaselineName(h string) bool {
	_, err := netip.ParseAddr(h)
	return err != nil && hostrules.ValidApprovedHost(h)
}

// validBaselineSuffix is validBaselineName plus a width guard: a registry-controlled suffix (co.uk,
// github.io) is no host an operator vouches for. A host in a spelling the proxy refuses in every request
// (proxy.ValidConfigHost) grades a host no request names, so it is refused with why, as baseline_hosts is.
func validBaselineSuffix(h string) error {
	if !validBaselineName(h) {
		return fmt.Errorf("%q must be a hostname", h)
	}
	if err := proxy.ValidConfigHost(h); err != nil {
		return err
	}
	if suffix, _ := publicsuffix.PublicSuffix(h); suffix == h {
		return fmt.Errorf("%q is a public suffix, which is no host an operator can vouch for", h)
	}
	return nil
}

// normalizeEgressBaselineBody lowercases, validates, de-duplicates and sorts both lists.
func normalizeEgressBaselineBody(in egressBaselineBody) (egressBaselineBody, error) {
	if len(in.BaselineHosts) > maxEgressBaselineHosts || len(in.InternalHostSuffixes) > maxEgressBaselineHosts {
		return egressBaselineBody{}, fmt.Errorf("at most %d hosts in each list", maxEgressBaselineHosts)
	}
	out := egressBaselineBody{BaselineHosts: []string{}, InternalHostSuffixes: []string{}}
	switch in.TLSPostQuantum {
	case "":
	case proxy.PostQuantumReport, proxy.PostQuantumRequire:
		out.TLSPostQuantum = in.TLSPostQuantum // an explicit report lowers; keepStoredPostQuantum stores it as nothing
	default:
		return out, fmt.Errorf("tls_post_quantum: %q is not report or require", in.TLSPostQuantum)
	}
	for i, raw := range in.BaselineHosts {
		h := normalizeHostName(raw)
		if !validBaselineName(h) {
			return out, fmt.Errorf("baseline_hosts[%d]: %q must be an exact hostname — no wildcard, scheme, port, path or IP address", i, raw)
		}
		if err := proxy.ValidConfigHost(h); err != nil {
			return out, fmt.Errorf("baseline_hosts[%d]: %w", i, err)
		}
		out.BaselineHosts = append(out.BaselineHosts, h)
	}
	for i, raw := range in.InternalHostSuffixes {
		h := normalizeHostName(raw)
		if err := validBaselineSuffix(h); err != nil {
			return out, fmt.Errorf("internal_host_suffixes[%d]: %w", i, err)
		}
		out.InternalHostSuffixes = append(out.InternalHostSuffixes, h)
	}
	slices.Sort(out.BaselineHosts)
	slices.Sort(out.InternalHostSuffixes)
	out.BaselineHosts, out.InternalHostSuffixes = slices.Compact(out.BaselineHosts), slices.Compact(out.InternalHostSuffixes)
	return out, nil
}

// egressBaselineState is the declaration as stored: sorted, never nil.
func egressBaselineState(sc types.SiteConfig) egressBaselineBody {
	b := egressBaselineBody{BaselineHosts: []string{}, InternalHostSuffixes: []string{}}
	if sc.Egress != nil {
		b.BaselineHosts = sortedKeys(baselineSet(sc.Egress.BaselineHosts))
	}
	b.TLSPostQuantum = sc.EgressPostQuantum()
	marked := map[string]bool{}
	for _, h := range sc.InternalHosts {
		if h.Baseline {
			marked[normalizeHostName(h.HostSuffix)] = true
		}
	}
	b.InternalHostSuffixes = sortedKeys(marked)
	return b
}

func baselineSet(in []string) map[string]bool {
	m := make(map[string]bool, len(in))
	for _, v := range in {
		m[v] = true
	}
	return m
}

// undeclaredSuffixes lists the suffixes that name no stored internal_hosts entry: a mark rides an
// entry, so there is nothing to mark.
func undeclaredSuffixes(sc types.SiteConfig, suffixes []string) []string {
	declared := map[string]bool{}
	for _, h := range sc.InternalHosts {
		declared[normalizeHostName(h.HostSuffix)] = true
	}
	return slices.DeleteFunc(slices.Clone(suffixes), func(s string) bool { return declared[s] })
}

// egressBaselineRefusal is the 400 a body gets when a suffix names no stored entry.
func egressBaselineRefusal(missing []string) *unitWriteError {
	return writeRefusal(http.StatusBadRequest, reasonEgressBaselineInvalid,
		"invalid egress baseline: internal_host_suffixes %s name no internal_hosts entry; declare it in site config first", strings.Join(missing, ", "))
}

// keepStoredPostQuantum resolves b's tls_post_quantum against the stored declaration: omitted keeps what is stored,
// so a console or client that predates the field, or a change held before it existed, never lowers require; an
// explicit report lowers it, stored as nothing. Every writer (the direct PUT, the hold and the approval) runs it.
func keepStoredPostQuantum(b, stored egressBaselineBody) egressBaselineBody {
	switch b.TLSPostQuantum {
	case "":
		b.TLSPostQuantum = stored.TLSPostQuantum
	case proxy.PostQuantumReport:
		b.TLSPostQuantum = ""
	}
	return b
}

// withEgressBaseline stores b on sc: the exact hosts (an empty set clears the block, so the document
// reads as it did before the field existed) and the mark on every internal_hosts entry.
func withEgressBaseline(sc types.SiteConfig, b egressBaselineBody) types.SiteConfig {
	sc.Egress = nil
	if len(b.BaselineHosts) > 0 || b.TLSPostQuantum != "" {
		sc.Egress = &types.SiteEgress{BaselineHosts: b.BaselineHosts}
	}
	if b.TLSPostQuantum != "" {
		sc.Egress.TLS = &types.SiteEgressTLS{PostQuantum: b.TLSPostQuantum}
	}
	marked := baselineSet(b.InternalHostSuffixes)
	sc.InternalHosts = slices.Clone(sc.InternalHosts)
	for i := range sc.InternalHosts {
		sc.InternalHosts[i].Baseline = marked[normalizeHostName(sc.InternalHosts[i].HostSuffix)]
	}
	return sc
}

func egressBaselineAuditData(before, after egressBaselineBody) map[string]any {
	diff := func(a, b []string) (added, removed []string) {
		in, out := baselineSet(a), baselineSet(b)
		return slices.DeleteFunc(slices.Clone(b), func(h string) bool { return in[h] }),
			slices.DeleteFunc(slices.Clone(a), func(h string) bool { return out[h] })
	}
	added, removed := diff(before.BaselineHosts, after.BaselineHosts)
	sAdded, sRemoved := diff(before.InternalHostSuffixes, after.InternalHostSuffixes)
	data := map[string]any{
		"before": before.BaselineHosts, "after": after.BaselineHosts, "added": added, "removed": removed,
		"suffixes_before": before.InternalHostSuffixes, "suffixes_after": after.InternalHostSuffixes,
		"suffixes_added": sAdded, "suffixes_removed": sRemoved,
	}
	if before.TLSPostQuantum != after.TLSPostQuantum {
		data["tls_post_quantum_before"] = cmp.Or(before.TLSPostQuantum, proxy.PostQuantumReport)
		data["tls_post_quantum_after"] = cmp.Or(after.TLSPostQuantum, proxy.PostQuantumReport)
	}
	return data
}

// egressBaselineOf is the effective extension the composer reads.
func egressBaselineOf(sc types.SiteConfig) composer.Baseline {
	st := egressBaselineState(sc)
	return composer.Baseline{Hosts: st.BaselineHosts, Suffixes: st.InternalHostSuffixes}
}

// egressBaseline reads the site config for the composer. Each door calls it ONCE and passes the value
// down, so the confinement floor, the posture and the facts of one request grade on the same set. A
// store that cannot be read is an error, never an empty set: a grade computed on a baseline nobody
// could read is a guess.
func (s *Server) egressBaseline(ctx context.Context) (composer.Baseline, error) {
	if s.cfg.Store == nil {
		return composer.Baseline{}, nil
	}
	sc, err := s.cfg.Store.GetSiteConfig(ctx)
	if err != nil {
		return composer.Baseline{}, err
	}
	return egressBaselineOf(sc), nil
}

// baselineOr500 is egressBaseline for a handler: the 500 is written and ok is false on a failed read.
func (s *Server) baselineOr500(w http.ResponseWriter, r *http.Request) (composer.Baseline, bool) {
	b, err := s.egressBaseline(r.Context())
	if err != nil {
		writeServerError(w, r, "get site config", err)
	}
	return b, err == nil
}

// handleGetEgressBaseline returns the whole declaration, the marks included: the security tier is
// accountable for the effective baseline and cannot read GET /site-config. securityOps (routes.go).
func (s *Server) handleGetEgressBaseline(w http.ResponseWriter, r *http.Request) {
	sc, err := s.cfg.Store.GetSiteConfig(r.Context())
	if err != nil {
		writeServerError(w, r, "get site config", err)
		return
	}
	state := egressBaselineState(sc)
	w.Header().Set("ETag", computeETag(state))
	writeJSON(w, http.StatusOK, state)
}

// handlePutEgressBaseline replaces the whole declaration. securityOps (routes.go). If-Match is
// optional optimistic concurrency against GET's ETag, as PUT /permissions/enforcement does.
func (s *Server) handlePutEgressBaseline(w http.ResponseWriter, r *http.Request) {
	mode, ok := s.governanceWriteMode(w, r)
	if !ok {
		return
	}
	var raw egressBaselineBody
	if !decodeStrict(w, r, &raw) {
		return
	}
	body, err := normalizeEgressBaselineBody(raw)
	if err != nil {
		writeErrorReason(w, http.StatusBadRequest, reasonEgressBaselineInvalid, "invalid egress baseline: "+err.Error())
		return
	}
	if mode == govQueue {
		// Never exempt: any host added lowers a grade, and nothing proves a replacement only removes.
		s.holdEgressBaseline(w, r, body)
		return
	}
	r, unlock, ok := s.lockDoor(w, r, db.SiteConfigLockClass)
	if !ok {
		return
	}
	defer unlock()
	sc, err := s.cfg.Store.GetSiteConfig(r.Context())
	if err != nil {
		writeServerError(w, r, "get site config", err)
		return
	}
	before := egressBaselineState(sc)
	if !ifMatchSatisfied(r, computeETag(before)) {
		writeErrorReason(w, http.StatusPreconditionFailed, reasonEgressBaselineStale,
			"If-Match does not match the current egress baseline — GET /governance/egress-baseline again and retry")
		return
	}
	if missing := undeclaredSuffixes(sc, body.InternalHostSuffixes); len(missing) > 0 {
		refusal := egressBaselineRefusal(missing)
		writeErrorReason(w, refusal.status, refusal.reason, refusal.msg)
		return
	}
	body = keepStoredPostQuantum(body, before)
	if !s.putEgressBaseline(w, r, mode, sc, before, body) {
		return
	}
	w.Header().Set("ETag", computeETag(body))
	writeJSON(w, http.StatusOK, body)
}

// siteConfigAuditedPutter stores a site config with its prepared audit rows on one transaction.
type siteConfigAuditedPutter interface {
	PutSiteConfigAudited(ctx context.Context, cfg types.SiteConfig, rows []types.AuditEvent) (types.SiteConfig, error)
}

// putEgressBaseline stores a direct write's baseline with its write row, and the break-glass row when mode bypassed
// the second human, on one transaction, then sends the rows to the store's sink. It answers a failure and reports
// false.
func (s *Server) putEgressBaseline(w http.ResponseWriter, r *http.Request, mode govWriteMode, sc types.SiteConfig,
	before, body egressBaselineBody) bool {
	st, ok := s.cfg.Store.(siteConfigAuditedPutter)
	if !ok {
		writeServerError(w, r, "put site config", errGovernanceTxUnsupported)
		return false
	}
	rows, err := s.directWriteRows(r, mode, govKindEgressBaseline, egressBaselineWriteName, govEgressBaselineKey,
		egressBaselineAuditData(before, body))
	if errors.Is(err, errListAudit) {
		writeErrorReason(w, http.StatusServiceUnavailable, reasonAuditUnavailable, auditUnavailableMsg)
		return false
	}
	if err == nil {
		_, err = st.PutSiteConfigAudited(r.Context(), withEgressBaseline(sc, body), rows)
	}
	if err != nil {
		writeServerError(w, r, "put site config", err)
		return false
	}
	s.emitListAudit(r.Context(), rows...)
	return true
}

// holdEgressBaseline stores a validated replacement as a pending change. The approval compares the
// base hash, which is the ETag If-Match is judged against here.
func (s *Server) holdEgressBaseline(w http.ResponseWriter, r *http.Request, after egressBaselineBody) {
	var before egressBaselineBody
	var missing []string
	err := s.readGovernanceState(r, func(q store.Querier) error {
		sc, err := store.GetSiteConfigQ(r.Context(), q)
		before, missing = egressBaselineState(sc), undeclaredSuffixes(sc, after.InternalHostSuffixes)
		return err
	})
	if err != nil {
		writeServerError(w, r, "get site config", err)
		return
	}
	if !ifMatchSatisfied(r, computeETag(before)) {
		writeErrorReason(w, http.StatusPreconditionFailed, reasonEgressBaselineStale,
			"If-Match does not match the current egress baseline — GET /governance/egress-baseline again and retry")
		return
	}
	if len(missing) > 0 {
		refusal := egressBaselineRefusal(missing)
		writeErrorReason(w, refusal.status, refusal.reason, refusal.msg)
		return
	}
	// The approver sees the setting the approval will store; an explicit lowering stays explicit in the payload,
	// since an omitted one keeps what is stored when it is applied.
	after = keepStoredPostQuantum(after, before)
	if after.TLSPostQuantum == "" && before.TLSPostQuantum != "" {
		after.TLSPostQuantum = proxy.PostQuantumReport
	}
	s.proposeGovernanceChange(w, r, govProposal{
		kind: govKindEgressBaseline, op: "replace", key: govEgressBaselineKey, payload: after,
		before: before, after: after, changed: changedPaths(before, after), baseState: before,
	})
}

// applyEgressBaselineChange applies a held replacement inside the decision transaction: the target
// lock, then the site-config lock every site-config writer holds, the declaration read as it now
// stands and compared with what the proposal reviewed, the suffixes re-checked against the entries
// that now exist, then the whole document written back on q.
func applyEgressBaselineChange(s *Server, r *http.Request, q store.Querier, ch types.GovernanceChange) (govApplied, error) {
	ctx := r.Context()
	var held egressBaselineBody
	if err := decodeHeldPayload(ch.Payload, &held); err != nil {
		return govApplied{}, fmt.Errorf("governance change %s: payload: %w", ch.ID, err)
	}
	body, err := normalizeEgressBaselineBody(held)
	if err != nil {
		return govApplied{}, writeRefusal(http.StatusBadRequest, reasonEgressBaselineInvalid, "invalid egress baseline: %s", err.Error())
	}
	if err := store.LockGovernanceTarget(ctx, q, govKindEgressBaseline); err != nil {
		return govApplied{}, err
	}
	if err := store.LockSiteConfig(ctx, q); err != nil {
		return govApplied{}, err
	}
	sc, err := store.GetSiteConfigQ(ctx, q)
	if err != nil {
		return govApplied{}, err
	}
	before := egressBaselineState(sc)
	if computeETag(before) != ch.BaseHash {
		return govApplied{}, store.ErrGovernanceChangeStale
	}
	if missing := undeclaredSuffixes(sc, body.InternalHostSuffixes); len(missing) > 0 {
		return govApplied{}, egressBaselineRefusal(missing)
	}
	body = keepStoredPostQuantum(body, before) // a change held before the field existed keeps the stored setting
	if _, err := store.PutSiteConfigQ(ctx, q, withEgressBaseline(sc, body)); err != nil {
		return govApplied{}, err
	}
	return govApplied{action: egressBaselineWriteName, target: govEgressBaselineKey, data: egressBaselineAuditData(before, body)}, nil
}

// carryForwardInternalHostMarks restores the stored baseline mark on every submitted internal_hosts
// entry whose suffix is marked, as the document carries Integrations and Egress forward: a client that
// cannot name the key (a pre-0.9 CLI, an MDM file written before it existed) must not be refused for
// its silence. A bool cannot tell an omitted mark from an explicit false, so neither lifts one: lifting
// is PUT /governance/egress-baseline's, where the change is audited.
func carryForwardInternalHostMarks(cfg *types.SiteConfig, existing types.SiteConfig) {
	marked := baselineSet(egressBaselineState(existing).InternalHostSuffixes)
	cfg.InternalHosts = slices.Clone(cfg.InternalHosts)
	for i := range cfg.InternalHosts {
		if marked[normalizeHostName(cfg.InternalHosts[i].HostSuffix)] {
			cfg.InternalHosts[i].Baseline = true
		}
	}
}

// inlineBaselineRefusal is why a PUT /site-config body would change the baseline, or "": its egress
// block against the stored one, a mark it asserts on a suffix that is not marked (that lowers a grade),
// or a marked suffix it leaves out (the mark would vanish without its governance.egress_baseline.write
// row). cfg has already had unnamed fields and stored marks carried forward, so a silent body passes,
// and so does a round trip of GET. A change belongs to PUT /governance/egress-baseline, whose tier and
// four-eyes gate this document's writer does not have.
func inlineBaselineRefusal(cfg, existing types.SiteConfig) string {
	got, want := egressBaselineState(cfg), egressBaselineState(existing)
	if cfg.Egress == nil {
		got.BaselineHosts = want.BaselineHosts
	}
	if cfg.Egress == nil || cfg.Egress.TLS == nil { // a document older than the tls block is silent about it
		got.TLSPostQuantum = want.TLSPostQuantum
	}
	const route = "change it with PUT /governance/egress-baseline, not PUT /site-config"
	if !slices.Equal(got.BaselineHosts, want.BaselineHosts) {
		return "egress.baseline_hosts is a governance write: " + route
	}
	if cmp.Or(got.TLSPostQuantum, proxy.PostQuantumReport) != cmp.Or(want.TLSPostQuantum, proxy.PostQuantumReport) { // explicit report = stored nothing
		return "egress.tls.post_quantum is a governance write: " + route
	}
	if added := missingFrom(got.InternalHostSuffixes, want.InternalHostSuffixes); len(added) > 0 {
		return "a baseline mark on internal host " + strings.Join(added, ", ") + " is a governance write: " + route
	}
	if removed := missingFrom(want.InternalHostSuffixes, got.InternalHostSuffixes); len(removed) > 0 {
		return "internal host " + strings.Join(removed, ", ") + " is marked baseline: lift the mark with PUT /governance/egress-baseline first, then remove it here"
	}
	return ""
}

// missingFrom lists the entries of a that b lacks.
func missingFrom(a, b []string) []string {
	in := baselineSet(b)
	return slices.DeleteFunc(slices.Clone(a), func(s string) bool { return in[s] })
}
