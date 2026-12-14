// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

// A custom endpoint's secret-backed extra headers (types.ProviderHeader.Secret): their save rules, the boundary knob
// that bounds them (spec.provider_secret_headers), the name and shape of the record that holds an organisation's
// value with the destination it was written for, and the operator's routes that write and delete it. The sink arm
// is injection_provider_header.go; dispatch authors one grant per header beside the provider's key grant.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"golang.org/x/net/http/httpguts"

	"github.com/cjohnstoniv/wardyn/internal/db"
	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/headerfold"
	"github.com/cjohnstoniv/wardyn/internal/secretstore"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// The parts of a header value's store name: the organisation's value, a service grant's, a person's own.
const (
	providerHeaderPartOrg = "org"
	providerHeaderPartSvc = "svc"
	providerHeaderPartOwn = "own"

	// maxProviderHeaderValue bounds a stored header value; maxBoundarySecretHeaders the knob's entries.
	maxProviderHeaderValue   = 2048
	maxBoundarySecretHeaders = 64

	mp400HeaderSecretValue  = "model_providers: %q: extra_headers: header %q is set from the secret store, so it takes no value here; store it with PUT /model-providers/{id}/headers/{name}/secret"
	mp400HeaderSecretSource = "model_providers: %q: extra_headers: header %q: secret must be %q"
	mp400HeaderSecretLater  = "model_providers: %q: extra_headers: header %q: secret %q is not available in this release; use %q"
	mp400HeaderSecretHTTPS  = "model_providers: %q: extra_headers: header %q is set from the secret store, which needs an https:// base_url, so it is never sent in cleartext"
	mp400HeaderSecretName   = "model_providers: %q: extra_headers: %w"
	mp409HeaderBoundary     = "model_providers: %q: the Wardyn boundary does not allow a %s header from the secret store on %s; ask %s to list the host under provider_secret_headers"

	mpHeaderSecretNotDeclared = "This provider declares no %s header whose value the organisation stores"
	mpHeaderSecretDestination = "The provider's gateway address is not the one this value was written for; read the provider again and retry"
	mpHeaderSecretValue       = "The value must be 8 to 2048 bytes, not counting surrounding spaces, with no character a header cannot carry"
	mpHeaderSecretNoStore     = "No secret store configured"
)

// providerHeaderSecretName is the store name a header value of provider uid is kept under: part is
// providerHeaderPartOrg, Svc or Own, and the last part the first 16 hex digits of the sha256 of the header's folded
// name, so one name is one record whatever its spelling and the name stays inside the API's 128 bytes. It sits inside
// the wardyn-harness-*-oauth pattern every secret sink and the generic secrets API already refuse. It panics on an
// uid that is not a generated one, as serviceGrantSecretName does.
func providerHeaderSecretName(uid, part, header string) string {
	if !serviceGrantUIDPattern.MatchString(uid) {
		panic("api: providerHeaderSecretName called with an unvalidated provider uid")
	}
	sum := sha256.Sum256([]byte(headerfold.Fold(header)))
	return types.ProviderHeaderSecretPrefix + uid + "-" + part + "-" + hex.EncodeToString(sum[:])[:16] + "-oauth"
}

// providerHeaderSecretNames is every store name a provider's extra headers can have a value under, plain or secret,
// in every part: a header whose secret marking an older server stripped is still named. None for a row whose uid is
// not a generated one.
func providerHeaderSecretNames(p types.ModelProvider) []string {
	if !serviceGrantUIDPattern.MatchString(p.UID) {
		return nil
	}
	var out []string
	for _, h := range p.ExtraHeaders {
		for _, part := range []string{providerHeaderPartOrg, providerHeaderPartSvc, providerHeaderPartOwn} {
			out = append(out, providerHeaderSecretName(p.UID, part, h.Name))
		}
	}
	return out
}

// providerHeaderGrant reports whether g is a grant dispatch authored for a secret-backed header: an api_key grant
// whose name has the header prefix and the reserved -oauth end, which no authored grant may name, so the boundary's
// eligible_grants cannot name one and its provider_secret_headers judges it instead.
func providerHeaderGrant(g types.GrantSpec) bool {
	var sc struct {
		SecretName string `json:"secret_name"`
	}
	return g.Kind == types.GrantAPIKey && json.Unmarshal(g.Scope, &sc) == nil &&
		strings.HasPrefix(sc.SecretName, types.ProviderHeaderSecretPrefix) && strings.HasSuffix(sc.SecretName, "-oauth")
}

// providerHeaderRecord is a stored header value with the destination it was written for: the sink refuses a record
// whose base_url, alias hosts or header is not the live row's, so a value never reaches a new address, even when a
// purge missed it.
type providerHeaderRecord struct {
	V          int      `json:"v"`
	BaseURL    string   `json:"base_url"`
	AliasHosts []string `json:"alias_hosts,omitempty"`
	Header     string   `json:"header"`
	Value      string   `json:"value"`
}

// parseProviderHeaderRecord reads a stored record; ok is false for anything that is not this shape.
func parseProviderHeaderRecord(raw []byte) (providerHeaderRecord, bool) {
	var rec providerHeaderRecord
	if err := json.Unmarshal(raw, &rec); err != nil || rec.V != 1 || rec.BaseURL == "" || rec.Header == "" || rec.Value == "" {
		return providerHeaderRecord{}, false
	}
	return rec, true
}

// destinationMatches reports whether the record was written for exactly p's address and alias hosts and header.
func (r providerHeaderRecord) destinationMatches(p types.ModelProvider, header string) bool {
	return r.BaseURL == p.BaseURL && aliasHostsAddress(types.ModelProvider{AliasHosts: r.AliasHosts}) == aliasHostsAddress(p) &&
		headerfold.Fold(r.Header) == headerfold.Fold(header)
}

// declaredSecretHeader is p's extra header named name (by fold) whose value comes from source, if p declares one.
func declaredSecretHeader(p types.ModelProvider, name, source string) (types.ProviderHeader, bool) {
	for _, h := range p.ExtraHeaders {
		if h.Secret == source && headerfold.Fold(h.Name) == headerfold.Fold(name) {
			return h, true
		}
	}
	return types.ProviderHeader{}, false
}

// providerValueOK reports whether v is a header value the store keeps: 8 to 2048 bytes, maskable, with no character
// a header cannot carry. v is already trimmed.
func providerHeaderValueOK(v string) bool {
	return len(v) <= maxProviderHeaderValue && maskableServiceSecret(v) && httpguts.ValidHeaderFieldValue(v)
}

// checkSecretProviderHeaders holds a provider's secret-backed headers to their rules: a source this release serves,
// no value in site config, an https:// base_url, the name rule the run proxy loads them under
// (proxy.ReservedSecretHeader, which also refuses a request id) and one name, by fold, once among all the provider's
// extra headers. own is the credential headers the provider sends. The count and the kind are the caller's.
func checkSecretProviderHeaders(mp types.ModelProvider, own []string) error {
	for i, h := range mp.ExtraHeaders {
		if h.Secret == "" {
			continue
		}
		switch h.Secret {
		case types.ProviderHeaderSecretShared:
		case types.ProviderHeaderSecretPerson, types.ProviderHeaderSecretServiceGrant:
			return fmt.Errorf(mp400HeaderSecretLater, mp.ID, h.Name, h.Secret, types.ProviderHeaderSecretShared)
		default:
			return fmt.Errorf(mp400HeaderSecretSource, mp.ID, h.Name, types.ProviderHeaderSecretShared)
		}
		if h.Value != "" {
			return fmt.Errorf(mp400HeaderSecretValue, mp.ID, h.Name)
		}
		if u, err := url.Parse(mp.BaseURL); err != nil || !strings.EqualFold(u.Scheme, "https") {
			return fmt.Errorf(mp400HeaderSecretHTTPS, mp.ID, h.Name)
		}
		if err := proxy.ReservedSecretHeader(h.Name, own...); err != nil {
			return fmt.Errorf(mp400HeaderSecretName, mp.ID, err)
		}
		f := headerfold.Fold(h.Name)
		for j, o := range mp.ExtraHeaders {
			if j != i && headerfold.Fold(o.Name) == f {
				return fmt.Errorf(mp400HeaderDup, mp.ID, h.Name)
			}
		}
	}
	return nil
}

// validateBoundarySecretHeaders holds the boundary's provider_secret_headers to its rules: at most 64 entries, each
// an exact host (a host name or an IP address, with no wildcard, port or scheme), an optional valid header name, and
// sources from the known set, none twice.
func validateBoundarySecretHeaders(list *[]types.BoundarySecretHeader) error {
	if list == nil {
		return nil
	}
	if len(*list) > maxBoundarySecretHeaders {
		return fmt.Errorf("provider_secret_headers: %d entries, at most %d", len(*list), maxBoundarySecretHeaders)
	}
	for i, e := range *list {
		h := strings.ToLower(strings.TrimSpace(e.Host))
		if h != e.Host || (!types.ValidAliasHost(h) && net.ParseIP(h) == nil) {
			return fmt.Errorf("provider_secret_headers[%d].host %q must be a gateway's host exactly, in lower case: no wildcard, port, scheme or path", i, e.Host)
		}
		if e.Header != "" && (!egress.ValidHeaderName(e.Header) || headerfold.Fold(e.Header) == "") {
			return fmt.Errorf("provider_secret_headers[%d].header %q is not a valid HTTP header name", i, e.Header)
		}
		var seen []string
		for _, src := range e.Sources {
			switch {
			case src != types.ProviderHeaderSecretShared && src != types.ProviderHeaderSecretPerson && src != types.ProviderHeaderSecretServiceGrant:
				return fmt.Errorf("provider_secret_headers[%d].sources: %q is not %q, %q or %q", i, src,
					types.ProviderHeaderSecretShared, types.ProviderHeaderSecretPerson, types.ProviderHeaderSecretServiceGrant)
			case slices.Contains(seen, src):
				return fmt.Errorf("provider_secret_headers[%d].sources: %q is listed twice", i, src)
			}
			seen = append(seen, src)
		}
	}
	return nil
}

// secretHeaderCovered reports whether the boundary's knob allows a header from source on host. Absent allows none:
// the one knob whose absence closes something, in either mode.
func secretHeaderCovered(knob *[]types.BoundarySecretHeader, host, header, source string) bool {
	if knob == nil {
		return false
	}
	return slices.ContainsFunc(*knob, func(e types.BoundarySecretHeader) bool {
		return hostEqual(e.Host, host) && (e.Header == "" || headerfold.Fold(e.Header) == headerfold.Fold(header)) &&
			(len(e.Sources) == 0 || slices.Contains(e.Sources, source))
	})
}

// providerSecretHeaderHosts is every host p's secret-backed headers are sent to: base_url's and each alias host's.
func providerSecretHeaderHosts(p types.ModelProvider) []string {
	return append([]string{gatewayHost(p.BaseURL)}, p.AliasHosts...)
}

// secretHeaderCoversAll reports whether the knob allows the header from source on every one of hosts: a header goes
// to each host of its rule, so the boundary must list each.
func secretHeaderCoversAll(knob *[]types.BoundarySecretHeader, hosts []string, header, source string) bool {
	return len(hosts) > 0 && !slices.ContainsFunc(hosts, func(h string) bool { return !secretHeaderCovered(knob, h, header, source) })
}

// sameHostSet reports whether a and b hold the same hosts, in any order and case.
func sameHostSet(a, b []string) bool {
	return len(a) == len(b) && !slices.ContainsFunc(a, func(h string) bool {
		return !slices.ContainsFunc(b, func(o string) bool { return hostEqual(h, o) })
	})
}

// uncoveredSecretHeaders is, for every secret-backed header of block, each host of its provider (base_url's and the
// alias hosts) the knob does not allow it on, as provider id, header and host, in block order. keep, when set, leaves
// out a header it reports true for.
func uncoveredSecretHeaders(knob *[]types.BoundarySecretHeader, block *types.ModelProviders, keep func(types.ModelProvider, types.ProviderHeader) bool) [][3]string {
	if block == nil {
		return nil
	}
	var out [][3]string
	for _, p := range block.Providers {
		for _, h := range p.ExtraHeaders {
			if h.Secret == "" || (keep != nil && keep(p, h)) {
				continue
			}
			for _, host := range providerSecretHeaderHosts(p) {
				if !secretHeaderCovered(knob, host, h.Name, h.Secret) {
					out = append(out, [3]string{p.ID, h.Name, host})
				}
			}
		}
	}
	return out
}

// refuseUncoveredSecretHeaders answers 409 boundary_secret_header, naming the boundary's contact, when a save adds a
// secret-backed header, or changes its source or its gateway's hosts (base_url's or an alias), that the Wardyn
// boundary does not allow on every one of them. A header the save leaves as stored is not judged here: its runs are
// refused instead. The caller holds the site-config lock and passes the document it persists against.
func (s *Server) refuseUncoveredSecretHeaders(w http.ResponseWriter, r *http.Request, next, stored *types.ModelProviders, errPrefix string) bool {
	unchanged := func(p types.ModelProvider, h types.ProviderHeader) bool {
		old, ok := modelProviderByID(stored, p.ID)
		_, had := declaredSecretHeader(old, h.Name, h.Secret)
		return ok && had && sameHostSet(providerSecretHeaderHosts(old), providerSecretHeaderHosts(p))
	}
	if len(uncoveredSecretHeaders(nil, next, unchanged)) == 0 {
		return false
	}
	b, err := s.governanceBoundary(r.Context())
	if err != nil {
		writeServerError(w, r, "read the Wardyn boundary", err)
		return true
	}
	miss := uncoveredSecretHeaders(b.Spec.ProviderSecretHeaders, next, unchanged)
	if len(miss) == 0 {
		return false
	}
	ask := contactPhrase(knobLock{locker: boundaryLocker, contact: b.Contact})
	writeErrorReasonField(w, http.StatusConflict, reasonBoundarySecretHeader,
		errPrefix+fmt.Sprintf(mp409HeaderBoundary, miss[0][0], miss[0][1], miss[0][2], ask), "extra_headers")
	return true
}

// mountProviderHeaderSecretRoutes registers the organisation's header value routes on the operator-only group.
func (s *Server) mountProviderHeaderSecretRoutes(operatorOnly chi.Router) {
	operatorOnly.Put("/model-providers/{id}/headers/{name}/secret", s.handlePutProviderHeaderSecret)
	operatorOnly.Delete("/model-providers/{id}/headers/{name}/secret", s.handleDeleteProviderHeaderSecret)
}

// putProviderHeaderSecretRequest is the value route's body: the value, and the gateway address the writer saw.
type putProviderHeaderSecretRequest struct {
	Value   string `json:"value"`
	BaseURL string `json:"base_url"`
}

// providerHeaderRouteRow reads the live row and the header a value route names, under the document lock the caller
// holds: 404 for no such provider, 409 header_secret_not_declared for a header it does not declare as one whose
// value the organisation stores. ok=false: the answer is written.
func (s *Server) providerHeaderRouteRow(w http.ResponseWriter, r *http.Request) (types.ModelProvider, types.ProviderHeader, bool) {
	sc, err := s.cfg.Store.GetSiteConfig(r.Context())
	if err != nil {
		writeServerError(w, r, "get site config", err)
		return types.ModelProvider{}, types.ProviderHeader{}, false
	}
	p, found := modelProviderByID(sc.ModelProviders, chi.URLParam(r, "id"))
	if !found {
		writeErrorReason(w, http.StatusNotFound, reasonModelProviderNotFoundEntity, "no such model provider")
		return p, types.ProviderHeader{}, false
	}
	name := chi.URLParam(r, "name")
	h, ok := declaredSecretHeader(p, name, types.ProviderHeaderSecretShared)
	if !ok || !serviceGrantUIDPattern.MatchString(p.UID) {
		writeErrorReason(w, http.StatusConflict, reasonHeaderSecretNotDeclared, fmt.Sprintf(mpHeaderSecretNotDeclared, name))
		return p, h, false
	}
	return p, h, true
}

// handlePutProviderHeaderSecret stores the organisation's value of a provider's secret-backed header as one record
// with its destination. The body's base_url must be the live row's. No route returns the value.
//
//	PUT /api/v1/model-providers/{id}/headers/{name}/secret
func (s *Server) handlePutProviderHeaderSecret(w http.ResponseWriter, r *http.Request) {
	var body putProviderHeaderSecretRequest
	if !decodeStrict(w, r, &body) {
		return
	}
	if s.cfg.Secrets == nil {
		writeErrorReason(w, http.StatusServiceUnavailable, reasonSinkStoreUnavailable, mpHeaderSecretNoStore)
		return
	}
	r, unlock, ok := s.lockDoor(w, r, db.SiteConfigLockClass)
	if !ok {
		return
	}
	defer unlock()
	p, h, ok := s.providerHeaderRouteRow(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	value := strings.TrimSpace(body.Value)
	switch {
	case body.BaseURL != p.BaseURL:
		s.auditProviderHeaderSecret(ctx, r, "model_provider.header_secret.write", p, h, "failure",
			map[string]any{"reason": reasonHeaderSecretDestinationChanged, "body_base_host": gatewayHost(body.BaseURL)})
		writeErrorReason(w, http.StatusConflict, reasonHeaderSecretDestinationChanged, mpHeaderSecretDestination)
		return
	case !providerHeaderValueOK(value):
		writeErrorReason(w, http.StatusBadRequest, reasonSecretValueTooShort, mpHeaderSecretValue)
		return
	}
	name := providerHeaderSecretName(p.UID, providerHeaderPartOrg, h.Name)
	stored, err := s.providerHeaderSecretsStored(ctx, []string{name})
	if err != nil {
		writeServerError(w, r, "read the stored header values", err)
		return
	}
	raw, err := json.Marshal(providerHeaderRecord{V: 1, BaseURL: p.BaseURL, AliasHosts: slices.Clone(p.AliasHosts), Header: h.Name, Value: value})
	if err != nil {
		writeServerError(w, r, "encode the header value", err)
		return
	}
	st := s.cfg.Secrets.For("")
	if err := s.putOwned(ctx, "", func(wctx context.Context) error { return st.Put(wctx, name, raw) }); err != nil {
		writeServerError(w, r, "store the header value", err)
		return
	}
	op := "write"
	if _, had := stored[name]; had {
		op = "rotate"
	}
	s.auditProviderHeaderSecret(ctx, r, "model_provider.header_secret.write", p, h, "success", map[string]any{"operation": op})
	w.WriteHeader(http.StatusNoContent)
}

// handleDeleteProviderHeaderSecret deletes the organisation's value of a provider's secret-backed header. Runs stop
// sending it at their next resolve; a value already gone answers 204 too.
//
//	DELETE /api/v1/model-providers/{id}/headers/{name}/secret
func (s *Server) handleDeleteProviderHeaderSecret(w http.ResponseWriter, r *http.Request) {
	if s.cfg.Secrets == nil {
		writeErrorReason(w, http.StatusServiceUnavailable, reasonSinkStoreUnavailable, mpHeaderSecretNoStore)
		return
	}
	r, unlock, ok := s.lockDoor(w, r, db.SiteConfigLockClass)
	if !ok {
		return
	}
	defer unlock()
	p, h, ok := s.providerHeaderRouteRow(w, r)
	if !ok {
		return
	}
	// Whether a value was there is read first, under the lock: a store's delete of a missing row answers success.
	name := providerHeaderSecretName(p.UID, providerHeaderPartOrg, h.Name)
	stored, err := s.providerHeaderSecretsStored(r.Context(), []string{name})
	if err != nil {
		writeServerError(w, r, "read the stored header values", err)
		return
	}
	if err := s.cfg.Secrets.For("").Delete(r.Context(), name); err != nil && !errors.Is(err, secretstore.ErrNotFound) {
		writeServerError(w, r, "delete the header value", err)
		return
	}
	_, had := stored[name]
	s.auditProviderHeaderSecret(r.Context(), r, "model_provider.header_secret.delete", p, h, "success", map[string]any{"stored": had})
	w.WriteHeader(http.StatusNoContent)
}

// auditProviderHeaderSecret writes one of the two value-route actions: the provider, the header and its source, and
// the gateway's host, never the value.
func (s *Server) auditProviderHeaderSecret(ctx context.Context, r *http.Request, action string, p types.ModelProvider, h types.ProviderHeader, outcome string, extra map[string]any) {
	data := map[string]any{"provider": p.ID, "provider_uid": p.UID, "header": h.Name, "source": h.Secret, "base_host": gatewayHost(p.BaseURL)}
	for k, v := range extra {
		data[k] = v
	}
	s.recordAudit(ctx, s.auditEvent(nil, actorTypeFromRequest(r), principalFromRequest(r), action, p.ID, outcome, mustJSON(data)))
}

// providerHeaderSecretsStored is which of names the operator namespace holds, each with when it was first written
// (zero when the store keeps no row metadata). A status read: no value is read.
func (s *Server) providerHeaderSecretsStored(ctx context.Context, names []string) (map[string]time.Time, error) {
	out := map[string]time.Time{}
	if s.cfg.Secrets == nil || len(names) == 0 {
		return out, nil
	}
	ctx = secretstore.WithPurpose(ctx, secretstore.PurposeStatus)
	st := s.cfg.Secrets.For("")
	if ms, ok := st.(secretstore.MetaStore); ok {
		rows, err := ms.Metadata(ctx, names)
		if err != nil && !errors.Is(err, secretstore.ErrNoMetadata) {
			return nil, err
		}
		if err == nil {
			for _, m := range rows {
				out[m.Name] = m.AddedAt
			}
			return out, nil
		}
	}
	all, err := st.List(ctx)
	if err != nil {
		return nil, err
	}
	for _, n := range all {
		if slices.Contains(names, n) {
			out[n] = time.Time{}
		}
	}
	return out, nil
}

// headerSecretReadFields is GET /model-providers' header_secrets: for each provider with a secret-backed header
// whose value the organisation stores, each such header, its source, whether a value is stored and since when.
// Never a value.
func (s *Server) headerSecretReadFields(ctx context.Context, block *types.ModelProviders) (map[string][]types.ProviderHeaderSecretStatus, error) {
	if block == nil {
		return nil, nil
	}
	var names []string
	for _, p := range block.Providers {
		for _, h := range p.ExtraHeaders {
			if h.Secret == types.ProviderHeaderSecretShared && serviceGrantUIDPattern.MatchString(p.UID) {
				names = append(names, providerHeaderSecretName(p.UID, providerHeaderPartOrg, h.Name))
			}
		}
	}
	if len(names) == 0 {
		return nil, nil
	}
	stored, err := s.providerHeaderSecretsStored(ctx, names)
	if err != nil {
		return nil, err
	}
	out := map[string][]types.ProviderHeaderSecretStatus{}
	for _, p := range block.Providers {
		for _, h := range p.ExtraHeaders {
			if h.Secret != types.ProviderHeaderSecretShared || !serviceGrantUIDPattern.MatchString(p.UID) {
				continue
			}
			st := types.ProviderHeaderSecretStatus{Name: h.Name, Source: h.Secret}
			if at, ok := stored[providerHeaderSecretName(p.UID, providerHeaderPartOrg, h.Name)]; ok {
				st.Stored = true
				if !at.IsZero() {
					at := at.UTC()
					st.AddedAt = &at
				}
			}
			out[p.ID] = append(out[p.ID], st)
		}
	}
	return out, nil
}

// mpRunHeaderValueMissing is the launch refusal of a provider whose organisation-held header value is not stored.
const mpRunHeaderValueMissing = "an administrator has not stored the value for its %s header"

// mpRunHeaderSourceUnserved refuses a provider whose header names a value source this release does not serve.
const mpRunHeaderSourceUnserved = "its %s header takes its value from a source this release does not serve"

// providerHeaderValueRefusal refuses a launch on p when it declares a header whose value the organisation stores
// and none is stored: a status read of row metadata, as providerCredentialRefusal reads a person's key. A header
// whose source this release does not serve (a row another version wrote) refuses the launch too.
func (s *Server) providerHeaderValueRefusal(ctx context.Context, p types.ModelProvider) (providerDenial, error) {
	if p.Kind != types.ModelProviderCustomEndpoint {
		return providerDenial{}, nil
	}
	var names, headers []string
	for _, h := range p.ExtraHeaders {
		switch {
		case h.Secret == "":
		case h.Secret != types.ProviderHeaderSecretShared || !serviceGrantUIDPattern.MatchString(p.UID):
			return stateDenial(p.ID, fmt.Sprintf(mpRunHeaderSourceUnserved, h.Name), mpRunRemedy), nil
		default:
			names = append(names, providerHeaderSecretName(p.UID, providerHeaderPartOrg, h.Name))
			headers = append(headers, h.Name)
		}
	}
	if len(names) == 0 {
		return providerDenial{}, nil
	}
	stored, err := s.providerHeaderSecretsStored(ctx, names)
	if err != nil {
		return providerDenial{}, err
	}
	for i, n := range names {
		if _, ok := stored[n]; !ok {
			return stateDenial(p.ID, fmt.Sprintf(mpRunHeaderValueMissing, headers[i]), mpRunRemedy), nil
		}
	}
	return providerDenial{}, nil
}

// secretHeaderAuditData is model_provider.write's secret_headers: each provider's secret-backed headers by id, name
// and source only. Nil when none has any.
func secretHeaderAuditData(block types.ModelProviders) map[string][]map[string]string {
	var out map[string][]map[string]string
	for _, p := range block.Providers {
		for _, h := range p.ExtraHeaders {
			if h.Secret == "" {
				continue
			}
			if out == nil {
				out = map[string][]map[string]string{}
			}
			out[p.ID] = append(out[p.ID], map[string]string{"name": h.Name, "source": h.Secret})
		}
	}
	return out
}
