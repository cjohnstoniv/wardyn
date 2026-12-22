// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/asn1"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
	"golang.org/x/sync/singleflight"

	"github.com/cjohnstoniv/wardyn/internal/devicecert"
	"github.com/cjohnstoniv/wardyn/internal/federation"
	"github.com/cjohnstoniv/wardyn/internal/placement"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// The bounds on the MDM device CA settings.
const (
	mdmCAPEMMaxBytes = 64 << 10
	mdmCAMaxCerts    = 16
	mdmCRLURLMaxLen  = 2048
	mdmCRLURLsMax    = 7  // further CRL URLs, beside mdm_device_crl_url
	mdmMatchNamesMax = 16 // names in each of mdm_device_cert_match's subject lists
	mdmMatchNameMax  = 64 // bytes in one such name, the X.520 bound on O and OU
)

// parseMDMBundle reads the configured MDM CA bundle: one to mdmCAMaxCerts CERTIFICATE blocks and nothing
// else, each a CA certificate with valid basic constraints.
func parseMDMBundle(bundle string) ([]*x509.Certificate, string) {
	if len(bundle) > mdmCAPEMMaxBytes {
		return nil, "mdm_device_ca_pem is larger than 64 KiB"
	}
	var certs []*x509.Certificate
	rest := []byte(bundle)
	for {
		var blk *pem.Block
		blk, rest = pem.Decode(rest)
		if blk == nil {
			break
		}
		if blk.Type != "CERTIFICATE" {
			return nil, "mdm_device_ca_pem may hold CERTIFICATE blocks only"
		}
		c, err := x509.ParseCertificate(blk.Bytes)
		if err != nil {
			return nil, "mdm_device_ca_pem holds a certificate that cannot be read"
		}
		if !c.BasicConstraintsValid || !c.IsCA {
			return nil, "mdm_device_ca_pem may hold CA certificates only"
		}
		certs = append(certs, c)
	}
	if strings.TrimSpace(string(rest)) != "" {
		return nil, "mdm_device_ca_pem holds data that is not a PEM certificate"
	}
	if len(certs) == 0 {
		return nil, "mdm_device_ca_pem holds no certificate"
	}
	if len(certs) > mdmCAMaxCerts {
		return nil, "mdm_device_ca_pem holds more than 16 certificates"
	}
	return certs, ""
}

// validateMDMDeviceSettings is "" when the MDM device settings in st are usable: all empty, or a bundle of CA
// certificates, an absolute http(s) CRL URL, at most mdmCRLURLsMax further distinct ones and a valid match.
// The required mode and the match need a CA.
func validateMDMDeviceSettings(st types.RunnerSettings) string {
	if st.MDMDeviceCAPEM == "" && st.MDMDeviceCRLURL == "" {
		return mdmNeedsCARefusal(st)
	}
	if st.MDMDeviceCAPEM == "" || st.MDMDeviceCRLURL == "" {
		return "set mdm_device_ca_pem and mdm_device_crl_url together, or clear both"
	}
	if _, msg := parseMDMBundle(st.MDMDeviceCAPEM); msg != "" {
		return msg
	}
	if msg := validateMDMCRLURL("mdm_device_crl_url", st.MDMDeviceCRLURL); msg != "" {
		return msg
	}
	if len(st.MDMDeviceCRLURLs) > mdmCRLURLsMax {
		return "mdm_device_crl_urls holds more than 7 URLs"
	}
	seen := map[string]bool{st.MDMDeviceCRLURL: true}
	for _, u := range st.MDMDeviceCRLURLs {
		if msg := validateMDMCRLURL("each of mdm_device_crl_urls", u); msg != "" {
			return msg
		}
		if seen[u] {
			return "mdm_device_crl_urls names a CRL URL twice, or mdm_device_crl_url again"
		}
		seen[u] = true
	}
	if m := st.MDMDeviceCertMatch; m != nil {
		if msg := validateMDMMatchNames("mdm_device_cert_match.subject_o", m.SubjectO); msg != "" {
			return msg
		}
		return validateMDMMatchNames("mdm_device_cert_match.subject_ou", m.SubjectOU)
	}
	return ""
}

// mdmNeedsCARefusal is, with no CA and no CRL URL set, the refusal for a setting that needs them; "" when none is set.
func mdmNeedsCARefusal(st types.RunnerSettings) string {
	switch {
	case len(st.MDMDeviceCRLURLs) > 0:
		return "mdm_device_crl_urls needs mdm_device_ca_pem and mdm_device_crl_url: set them too, or clear it"
	case st.MDMDeviceCertRequired:
		return "mdm_device_cert_required needs mdm_device_ca_pem and mdm_device_crl_url: set them first, or turn it off"
	case !st.MDMDeviceCertMatch.IsZero():
		return "mdm_device_cert_match needs mdm_device_ca_pem and mdm_device_crl_url: set them too, or clear it with {}"
	}
	return ""
}

// validateMDMMatchNames is "" when names is at most mdmMatchNamesMax distinct names of 1 to mdmMatchNameMax bytes of
// UTF-8 with no control character; else the refusal, naming field.
func validateMDMMatchNames(field string, names []string) string {
	if len(names) > mdmMatchNamesMax {
		return field + " holds more than 16 names"
	}
	seen := map[string]bool{}
	for _, n := range names {
		if n == "" || len(n) > mdmMatchNameMax || !utf8.ValidString(n) || strings.ContainsFunc(n, unicode.IsControl) {
			return field + " may hold only names of 1 to 64 bytes of UTF-8 with no control characters"
		}
		if seen[n] {
			return field + " names one value twice"
		}
		seen[n] = true
	}
	return ""
}

// mdmMatchRefusal is "" when leaf meets m (nil meets every leaf); else the rest of the refusal sentence, naming the
// first field of m it fails. The client-auth usage counts only when the certificate lists it itself.
func mdmMatchRefusal(leaf *x509.Certificate, m *types.MDMDeviceCertMatch) string {
	anyIn := func(have, allowed []string) bool {
		return slices.ContainsFunc(have, func(v string) bool { return slices.Contains(allowed, v) })
	}
	switch {
	case m == nil:
		return ""
	case m.ClientAuthRequired && !slices.Contains(leaf.ExtKeyUsage, x509.ExtKeyUsageClientAuth):
		return "'s MDM device certificate does not list the client-auth extended key usage, which mdm_device_cert_match.client_auth_required requires."
	case len(m.SubjectO) > 0 && !anyIn(leaf.Subject.Organization, m.SubjectO):
		return "'s MDM device certificate has no subject organisation (O) that mdm_device_cert_match.subject_o allows."
	case len(m.SubjectOU) > 0 && !anyIn(leaf.Subject.OrganizationalUnit, m.SubjectOU):
		return "'s MDM device certificate has no subject organisational unit (OU) that mdm_device_cert_match.subject_ou allows."
	}
	return ""
}

// validateMDMCRLURL is "" when raw is an absolute http(s) URL with a host, no user info and at most 2048 bytes;
// else the refusal, naming field.
func validateMDMCRLURL(field, raw string) string {
	if len(raw) > mdmCRLURLMaxLen {
		return field + " is longer than 2048 bytes"
	}
	u, err := url.Parse(raw)
	if err != nil || !u.IsAbs() || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil {
		return field + " must be an absolute http or https URL with a host and no user info"
	}
	return ""
}

// mdmCRLURLs is every configured CRL URL: mdm_device_crl_url, then mdm_device_crl_urls.
func mdmCRLURLs(st types.RunnerSettings) []string {
	return append([]string{st.MDMDeviceCRLURL}, st.MDMDeviceCRLURLs...)
}

// mdmBundleFingerprints is the sorted SHA-256 hex of each certificate in a bundle, what the audit row
// records instead of the PEM. An unreadable bundle gives none.
func mdmBundleFingerprints(bundle string) []string {
	out := []string{}
	rest := []byte(bundle)
	for {
		var blk *pem.Block
		blk, rest = pem.Decode(rest)
		if blk == nil {
			break
		}
		sum := sha256.Sum256(blk.Bytes)
		out = append(out, hex.EncodeToString(sum[:]))
	}
	sort.Strings(out)
	return out
}

// mdmDeviceVerdict is the device-certificate check's answer for one runner. Its zero value refuses, so a
// caller that never asked cannot pass the gate.
type mdmDeviceVerdict struct {
	notRequired bool   // no CA configured: the v0.10.2 gate
	ok          bool   // a presented certificate chains to the CA, is current and is not revoked
	evidence    string // what the pass rested on, for the explain card
	refusal     string // the sentence the runner's refusal names, when !ok and !notRequired
	// unknown marks a refusal that says the check could not be made now (a failed read, a report that is not
	// current, a CRL not in force or not from the issuer, a required check with no CA set), not that a certificate
	// failed it. It still refuses.
	unknown bool
	// unknownWhy is, with unknown, the sentence of the check that could not be made. refusal names the last chain
	// judged, which with several chains may have failed for another reason.
	unknownWhy string
	// unmatched marks a refusal whose sentence is a certificate that chains to the CA but fails
	// mdm_device_cert_match. It is final.
	unmatched bool
}

func mdmRefused(sentence string) mdmDeviceVerdict { return mdmDeviceVerdict{refusal: sentence} }

// mdmUnknown is mdmRefused for a check that could not be made now.
func mdmUnknown(sentence string) mdmDeviceVerdict {
	return mdmDeviceVerdict{refusal: sentence, unknown: true, unknownWhy: sentence}
}

// gateOutcome is the managed-Mac gate's answer once the trust and posture checks have passed: the evidence
// the pass rested on, or the refusal. The zero verdict refuses with a fixed sentence.
func (v mdmDeviceVerdict) gateOutcome(rn types.Runner) ([]string, *placement.Refusal) {
	evidence := []string{"managed_device (set by an administrator)", "MDM posture file"}
	switch {
	case v.notRequired:
		return append(evidence, "no MDM device-certificate check configured"), nil
	case !v.ok:
		detail := v.refusal
		if detail == "" {
			detail = macRunnerName(rn) + " was not checked for an MDM device certificate."
		}
		return nil, &placement.Refusal{Reason: placement.ReasonRunnerPostureUnmet, Field: "machine_kind", Detail: detail}
	}
	return append(evidence, v.evidence), nil
}

// mdmNow is the control plane's clock, time.Now when none is set.
func (s *Server) mdmNow() time.Time {
	if s.cfg.Now != nil {
		return s.cfg.Now()
	}
	return time.Now()
}

// mdmMaxPossessionAge is how long after the control plane last accepted a runner's device-certificate report the
// runner still counts as holding the device key. The Mac presents again every 6 hours, so 12 hours is twice the
// cadence: in the ordinary case a fresh report arrives well before the last one is 12 hours old, and the helper and
// the transport have time to finish. It is a strict maximum, not a promise that a Mac that misses a cycle stays
// eligible: the repeat runs after its tick, so a report accepted early and then missed can reach the bound while
// the next one is still on its way, and the Mac is refused until that report is accepted.
const mdmMaxPossessionAge = 12 * time.Hour

// mdmPossessionCurrent is whether reportedAt, the time the control plane last accepted the runner's report (not
// the proof's own signed time, which the receipt lets run on the Mac's clock), is no later than now and less than
// mdmMaxPossessionAge before it. A missing time, a stale one, or one in the future (the clock has been set back)
// is not current.
func mdmPossessionCurrent(reportedAt *time.Time, now time.Time) bool {
	if reportedAt == nil {
		return false
	}
	age := now.Sub(*reportedAt)
	return age >= 0 && age < mdmMaxPossessionAge
}

// mdmDeviceVerdictFor judges rn's presented chains against the runner settings and the CRL as they are now.
// With no CA configured it answers notRequired, unless mdm_device_cert_required is on: then it refuses as a check
// that cannot be made. Any other failure to reach a clear pass refuses. A chain is judged in order: it verifies to
// the CA, meets mdm_device_cert_match, then is not revoked.
func (s *Server) mdmDeviceVerdictFor(ctx context.Context, rn types.Runner) mdmDeviceVerdict {
	name := macRunnerName(rn)
	cfg, err := s.cfg.Store.GetSiteConfig(ctx)
	if err != nil {
		return mdmUnknown(name + " could not be checked for an MDM device certificate; try again.")
	}
	st := runnerSettingsOf(cfg)
	if st.MDMDeviceCAPEM == "" {
		if st.MDMDeviceCertRequired {
			return mdmUnknown(name + " cannot be checked: an MDM device certificate is required, but no MDM device CA is set.")
		}
		return mdmDeviceVerdict{notRequired: true}
	}
	roots, msg := parseMDMBundle(st.MDMDeviceCAPEM)
	if msg != "" {
		return mdmRefused(name + " could not be checked: the configured MDM CA could not be read.")
	}
	if rn.DeviceCert == nil || len(rn.DeviceCert.Chains) == 0 {
		return mdmRefused(name + " has not presented an MDM device certificate.")
	}
	now := s.mdmNow()
	if !mdmPossessionCurrent(rn.DeviceCertReportedAt, now) {
		return mdmUnknown("Wardyn has no current device certificate report for this Mac.")
	}
	pool := x509.NewCertPool()
	for _, c := range roots {
		pool.AddCert(c)
	}
	j := &mdmJudge{s: s, ctx: ctx, st: st, roots: roots, name: name, now: now}
	last, unmatched := name+" has not presented an MDM device certificate.", false
	for _, chain := range rn.DeviceCert.Chains {
		leaf, inter, presented := parseMDMChain(chain)
		if leaf == nil || leaf.IsCA {
			continue
		}
		paths, err := leaf.Verify(x509.VerifyOptions{Roots: pool, Intermediates: inter, CurrentTime: j.now,
			KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}})
		if err != nil {
			last, unmatched = name+mdmChainRefusal(leaf, presented, roots, j.now), false
			continue
		}
		if why := mdmMatchRefusal(leaf, st.MDMDeviceCertMatch); why != "" {
			last, unmatched = name+why, true
			continue
		}
		for _, vc := range paths {
			sentence := j.revocationRefusal(vc)
			if sentence == "" {
				return mdmDeviceVerdict{ok: true, evidence: j.evidence(leaf, rn.DeviceCertReportedAt)}
			}
			last, unmatched = sentence, false
		}
	}
	return mdmDeviceVerdict{refusal: last, unknown: j.unknown != "", unknownWhy: j.unknown, unmatched: unmatched}
}

// mdmRenewalRefusal re-checks a macOS sandbox's Mac when the run's token is renewed or recovered, so a device
// certificate that stops passing after placement (revoked, expired, replaced) reaches the running sandbox: no new
// token is given and the run's lease lapses. It is the placement verdict (mdmDeviceVerdictFor) on the runner as
// stored now. It answers "" to go on: a run that is not a macOS VM, an organisation with no MDM CA and the required
// mode off, or a pass. Otherwise reasonDeviceCertUnchecked (retry; the check could not be made now, including a
// required check with no CA set), reasonDeviceCertUnmatched (final; mdm_device_cert_match) or reasonDeviceCertRefused
// (final), and the sentence why. None gives a token. With several chains presented, a check that could not be made
// answers unchecked with that check's sentence; otherwise the last chain judged names the reason and the sentence.
func (s *Server) mdmRenewalRefusal(ctx context.Context, run types.AgentRun) (reason, sentence string) {
	if !run.MachineKind.IsMacOSVM() {
		return "", ""
	}
	var rn types.Runner
	readFailed := false
	if run.RunnerID != nil {
		if st, ok := s.cfg.Store.(interface {
			GetRunner(context.Context, uuid.UUID) (types.Runner, error)
		}); ok {
			got, err := st.GetRunner(ctx, *run.RunnerID)
			switch {
			case err == nil:
				rn = got
			case !errors.Is(err, store.ErrNotFound):
				readFailed = true
			}
		}
		rn.ID = *run.RunnerID
	}
	v := s.mdmDeviceVerdictFor(ctx, rn)
	switch {
	case v.notRequired:
		return "", ""
	case readFailed:
		return reasonDeviceCertUnchecked, macRunnerName(rn) + " could not be read to check its MDM device certificate; try again."
	case v.ok:
		return "", ""
	case v.unknown:
		return reasonDeviceCertUnchecked, v.unknownWhy
	case v.unmatched:
		return reasonDeviceCertUnmatched, v.refusal
	}
	return reasonDeviceCertRefused, v.refusal
}

// parseMDMChain parses a presented chain, leaf first. A chain with a certificate that does not parse is
// no chain.
func parseMDMChain(chain [][]byte) (leaf *x509.Certificate, inter *x509.CertPool, presented []*x509.Certificate) {
	inter = x509.NewCertPool()
	for i, der := range chain {
		c, err := x509.ParseCertificate(der)
		if err != nil {
			return nil, nil, nil
		}
		if i == 0 {
			leaf = c
		} else {
			inter.AddCert(c)
			presented = append(presented, c)
		}
	}
	return leaf, inter, presented
}

// mdmChainRefusal is the rest of the sentence for a chain that did not verify. Go reports a CA outside its window
// only as an unknown authority, so the windows are read here, at the verify time: the first certificate outside its
// window is named, the device's own or a CA's, with its date. Otherwise the chain is not from the configured CA.
func mdmChainRefusal(leaf *x509.Certificate, presented, roots []*x509.Certificate, now time.Time) string {
	bad, notYet := devicecert.OutsideWindow(now, leaf, presented, roots)
	if bad == nil {
		return "'s MDM device certificate is not issued by the configured MDM CA."
	}
	who := "'s MDM device certificate"
	if bad != leaf {
		who = "'s MDM device certificate chain holds a CA certificate that"
	}
	if notYet {
		return who + " is not valid until " + bad.NotBefore.UTC().Format("2006-01-02") + "."
	}
	return who + " expired on " + bad.NotAfter.UTC().Format("2006-01-02") + "."
}

// mdmJudge is one verdict's state: each configured CRL is fetched at most once for it.
type mdmJudge struct {
	s       *Server
	ctx     context.Context
	st      types.RunnerSettings
	roots   []*x509.Certificate
	name    string
	now     time.Time
	crls    []mdmCRLResult // one per mdmCRLURLs entry, in that order; nil until crlsOnce
	used    *mdmCRL        // the CRL the last passing path was checked against, for evidence
	unknown string         // the sentence of the last path whose revocation could not be checked (revocationRefusal)
}

// mdmCRLResult is one configured URL's CRL, or why none can be used.
type mdmCRLResult struct {
	crl *mdmCRL
	err error
}

// crlsOnce fetches every configured CRL at the same time, so a verdict waits no longer than the slowest one.
func (j *mdmJudge) crlsOnce() []mdmCRLResult {
	if j.crls == nil {
		urls := mdmCRLURLs(j.st)
		out := make([]mdmCRLResult, len(urls))
		var wg sync.WaitGroup
		for i, u := range urls {
			wg.Go(func() {
				crl, err := j.s.mdmCRLs().current(j.ctx, u, j.st.MDMDeviceCAPEM, j.roots)
				out[i] = mdmCRLResult{crl: crl, err: err}
			})
		}
		wg.Wait()
		j.crls = out
	}
	return j.crls
}

// revocationRefusal is "" when the verified path vc (leaf first, then its issuer) is on no usable CRL that the
// leaf's issuer signed and at least one such CRL is usable; else the refusal sentence. A CRL that lists the leaf
// refuses even when another copy of the issuer's CRL does not. With no usable CRL from the issuer, the sentence
// names the first unusable CRL's cause, or the issuer when every CRL was usable.
func (j *mdmJudge) revocationRefusal(vc []*x509.Certificate) string {
	var issuer [32]byte
	if len(vc) >= 2 {
		issuer = sha256.Sum256(vc[1].Raw)
	}
	cause := ""
	var from *mdmCRL
	for _, r := range j.crlsOnce() {
		if r.err != nil {
			if cause == "" {
				cause = mdmCRLCause(r.err)
			}
			continue
		}
		if len(vc) < 2 || !r.crl.signers[issuer] {
			continue
		}
		for _, e := range r.crl.list.RevokedCertificateEntries {
			if e.SerialNumber != nil && e.SerialNumber.Cmp(vc[0].SerialNumber) == 0 {
				return j.name + "'s MDM device certificate was revoked on " + e.RevocationTime.UTC().Format("2006-01-02") + "."
			}
		}
		if from == nil {
			from = r.crl
		}
	}
	switch {
	case from != nil:
		j.used = from
		return ""
	case cause != "":
		j.unknown = j.name + ": revocation of its MDM device certificate could not be checked: " + cause + "."
		return j.unknown
	}
	j.unknown = j.name + ": revocation could not be checked for this certificate's issuer."
	return j.unknown
}

// mdmCRLCause is the cause class of a CRL error, "unavailable" when it carries none.
func mdmCRLCause(err error) string {
	var ce *mdmCRLError
	if errors.As(err, &ce) {
		return ce.cause
	}
	return "unavailable"
}

// evidence is the sentence the explain card shows for a pass.
func (j *mdmJudge) evidence(leaf *x509.Certificate, reported *time.Time) string {
	out := "MDM device certificate (expires " + leaf.NotAfter.UTC().Format("2006-01-02")
	if reported != nil {
		out += ", presented " + reported.UTC().Format("2006-01-02 15:04") + " UTC"
	}
	return out + "), CRL checked " + j.used.lastOK.UTC().Format("2006-01-02 15:04") + " UTC"
}

// The CRL cache's bounds.
const (
	mdmCRLRefetch    = time.Hour
	mdmCRLMaxStale   = 24 * time.Hour
	mdmCRLMaxBytes   = 8 << 20
	mdmCRLMaxRedirs  = 3
	mdmCRLMinBackoff = time.Minute
	mdmCRLMaxBackoff = 10 * time.Minute
	mdmCRLFetchLimit = 10 * time.Second
	mdmCRLWarnEvery  = 10 * time.Minute
)

// mdmCRL is one verified CRL: the list, the bundle certificates it verified under (SHA-256 of Raw), and the
// last fetch that returned it, or one no older.
type mdmCRL struct {
	list    *x509.RevocationList
	signers map[[32]byte]bool
	lastOK  time.Time
}

// mdmCRLError is why no CRL can be used: a cause class only, never a body or a URL.
type mdmCRLError struct{ cause string }

func (e *mdmCRLError) Error() string { return "MDM CRL: " + e.cause }

// mdmCRLEntry is the state for one (CRL URL, CA bundle): each configured URL has its own list, back-off and fetch.
type mdmCRLEntry struct {
	crl      *mdmCRL
	failures int
	nextTry  time.Time
	lastErr  *mdmCRLError
	lastWarn time.Time
}

// mdmCRLCache fetches each configured CRL lazily, once per key at a time, and never takes an older CRL
// over a newer one. The floor is per process: a restart accepts as its first any CA-signed CRL that has
// not passed its next-update time.
type mdmCRLCache struct {
	mu      sync.Mutex
	entries map[string]*mdmCRLEntry
	flight  singleflight.Group
	now     func() time.Time
	timeout time.Duration
}

// mdmCRLs is the server's cache, made on first use.
func (s *Server) mdmCRLs() *mdmCRLCache {
	if c := s.mdmCRL.Load(); c != nil {
		return c
	}
	s.mdmCRL.CompareAndSwap(nil, &mdmCRLCache{entries: map[string]*mdmCRLEntry{}, now: s.mdmNow, timeout: mdmCRLFetchLimit})
	return s.mdmCRL.Load()
}

func mdmCRLKey(crlURL, bundle string) string {
	sum := sha256.Sum256([]byte(bundle))
	return crlURL + "\x00" + hex.EncodeToString(sum[:])
}

// entry returns the key's entry. The caller holds c.mu.
func (c *mdmCRLCache) entry(key string) *mdmCRLEntry {
	e := c.entries[key]
	if e == nil {
		e = &mdmCRLEntry{}
		c.entries[key] = e
	}
	return e
}

// fresh is whether the cached CRL needs no fetch now.
func (e *mdmCRLEntry) fresh(now time.Time) bool {
	return e.crl != nil && now.Sub(e.crl.lastOK) < mdmCRLRefetch && mdmCRLWindow(e.crl.list, now) == ""
}

// mdmCRLWindow is "" while rl is in force at now: ThisUpdate <= now < NextUpdate, so a list is not yet valid before
// its ThisUpdate and expired at its NextUpdate. A list with no NextUpdate is expired. Otherwise it is the cause.
func mdmCRLWindow(rl *x509.RevocationList, now time.Time) string {
	switch {
	case now.Before(rl.ThisUpdate):
		return "not yet valid"
	case rl.NextUpdate.IsZero() || !now.Before(rl.NextUpdate):
		return "expired"
	}
	return ""
}

// serve is the cached CRL while it is in force (mdmCRLWindow) and within the stale bound, else the last
// error; with none, the cached list's own cause (a clock set back before its ThisUpdate is "not yet valid"),
// else "expired". The caller holds the cache's mu.
func (e *mdmCRLEntry) serve(now time.Time) (*mdmCRL, error) {
	cause := "expired"
	if c := e.crl; c != nil {
		if w := mdmCRLWindow(c.list, now); w == "" && now.Before(c.lastOK.Add(mdmCRLMaxStale)) {
			return c, nil
		} else if w != "" {
			cause = w
		}
	}
	if e.lastErr != nil {
		return nil, e.lastErr
	}
	return nil, &mdmCRLError{cause: cause}
}

// current is the CRL at crlURL the verdict may rely on under bundle, fetching it when the cached one is old and
// the back-off allows. A caller waits for the shared fetch no longer than its own context and the fetch's
// timeout; failing that, or finding no usable CRL, it gets an error and the path it was asked for is refused.
func (c *mdmCRLCache) current(ctx context.Context, crlURL, bundle string, roots []*x509.Certificate) (*mdmCRL, error) {
	key := mdmCRLKey(crlURL, bundle)
	c.mu.Lock()
	e := c.entry(key)
	now := c.now()
	if e.fresh(now) || now.Before(e.nextTry) {
		defer c.mu.Unlock()
		if e.fresh(now) {
			return e.crl, nil
		}
		return e.serve(now)
	}
	c.mu.Unlock()
	done := c.flight.DoChan(key, func() (any, error) {
		c.fetch(context.WithoutCancel(ctx), key, crlURL, roots)
		return nil, nil
	})
	select {
	case <-done:
	case <-ctx.Done():
		return nil, &mdmCRLError{cause: "timeout"}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return e.serve(c.now())
}

// fetch downloads and applies the key's CRL, unless a fetch that finished since the caller looked made
// it fresh or started a back-off.
func (c *mdmCRLCache) fetch(ctx context.Context, key, crlURL string, roots []*x509.Certificate) {
	c.mu.Lock()
	e := c.entry(key)
	if now := c.now(); e.fresh(now) || now.Before(e.nextTry) {
		c.mu.Unlock()
		return
	}
	c.mu.Unlock()
	crl, cause := c.download(ctx, crlURL, roots)
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	if cause == "" {
		cause = e.apply(crl, now)
	}
	if cause == "" {
		e.failures, e.nextTry, e.lastErr = 0, time.Time{}, nil
		return
	}
	e.failures++
	e.nextTry = now.Add(min(mdmCRLMinBackoff<<min(e.failures-1, 8), mdmCRLMaxBackoff))
	e.lastErr = &mdmCRLError{cause: cause}
	if now.Sub(e.lastWarn) >= mdmCRLWarnEvery {
		e.lastWarn = now
		host := ""
		if u, err := url.Parse(crlURL); err == nil {
			host = u.Host
		}
		slog.Warn("api: the MDM CRL could not be used", slog.String("host", host), slog.String("cause", cause))
	}
}

// apply takes a fetched CRL into the entry: a newer one replaces the cached one, an equal one only moves
// lastOK, an older one is a failed fetch ("older"). A list not in force at now (mdmCRLWindow), which the
// download's own clock reading may have passed a moment earlier, is a failed fetch too, and the cached list stays.
// The caller holds the cache's mu.
func (e *mdmCRLEntry) apply(crl *mdmCRL, now time.Time) string {
	if cause := mdmCRLWindow(crl.list, now); cause != "" {
		return cause
	}
	cur := e.crl
	switch {
	case cur == nil:
		e.crl = crl
	case mdmCRLNewer(crl.list, cur.list):
		e.crl = crl
	case mdmCRLNewer(cur.list, crl.list):
		return "older"
	default:
		kept := *cur
		kept.lastOK = now
		e.crl = &kept
	}
	e.crl.lastOK = now
	return ""
}

// mdmCRLNewer is whether a is a later CRL than b: a greater Number when both carry one, else a later
// ThisUpdate.
func mdmCRLNewer(a, b *x509.RevocationList) bool {
	if a.Number != nil && b.Number != nil {
		return a.Number.Cmp(b.Number) > 0
	}
	return a.ThisUpdate.After(b.ThisUpdate)
}

var errMDMRedirect = errors.New("redirect refused")

// mdmCRLRedirect allows at most three redirects, each to an http or https URL.
func mdmCRLRedirect(req *http.Request, via []*http.Request) error {
	if len(via) > mdmCRLMaxRedirs || (req.URL.Scheme != "http" && req.URL.Scheme != "https") {
		return errMDMRedirect
	}
	return nil
}

// mdmFetchCause names a transport failure by class.
func mdmFetchCause(err error) string {
	var ne net.Error
	switch {
	case errors.Is(err, errMDMRedirect):
		return "redirect"
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &ne) && ne.Timeout():
		return "timeout"
	}
	return "network"
}

// download fetches and checks the CRL: status 200, at most 8 MiB, parsed, signed by a bundle certificate
// and complete. The cause is a class only.
func (c *mdmCRLCache) download(ctx context.Context, crlURL string, roots []*x509.Certificate) (*mdmCRL, string) {
	client := &http.Client{Timeout: c.timeout, CheckRedirect: mdmCRLRedirect}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, crlURL, nil)
	if err != nil {
		return nil, "network"
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, mdmFetchCause(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, "status"
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, mdmCRLMaxBytes+1))
	if err != nil {
		return nil, mdmFetchCause(err)
	}
	if len(body) > mdmCRLMaxBytes {
		return nil, "size"
	}
	return parseMDMCRL(body, roots, c.now())
}

var (
	oidDeltaCRLIndicator = asn1.ObjectIdentifier{2, 5, 29, 27}
	oidIssuingDistPoint  = asn1.ObjectIdentifier{2, 5, 29, 28}
	oidAuthorityKeyID    = asn1.ObjectIdentifier{2, 5, 29, 35}
	oidCRLNumber         = asn1.ObjectIdentifier{2, 5, 29, 20}
)

// mdmCRLComplete is whether the CRL lists every revocation of its issuer: no delta, no partition, and no
// critical extension this code does not process. Go's parser leaves those to the caller.
func mdmCRLComplete(rl *x509.RevocationList) bool {
	for _, ex := range rl.Extensions {
		if ex.Id.Equal(oidDeltaCRLIndicator) || ex.Id.Equal(oidIssuingDistPoint) {
			return false
		}
		if ex.Critical && !ex.Id.Equal(oidAuthorityKeyID) && !ex.Id.Equal(oidCRLNumber) {
			return false
		}
	}
	for _, ent := range rl.RevokedCertificateEntries {
		for _, ex := range ent.Extensions {
			if ex.Critical {
				return false
			}
		}
	}
	return true
}

// parseMDMCRL reads a PEM or DER CRL and keeps it only when a bundle certificate signed it, it is complete
// and it is in force at now (mdmCRLWindow).
func parseMDMCRL(body []byte, roots []*x509.Certificate, now time.Time) (*mdmCRL, string) {
	der := body
	if blk, _ := pem.Decode(body); blk != nil {
		if blk.Type != "X509 CRL" {
			return nil, "parse"
		}
		der = blk.Bytes
	}
	rl, err := x509.ParseRevocationList(der)
	if err != nil {
		return nil, "parse"
	}
	signers := map[[32]byte]bool{}
	for _, c := range roots {
		if bytes.Equal(c.RawSubject, rl.RawIssuer) && rl.CheckSignatureFrom(c) == nil {
			signers[sha256.Sum256(c.Raw)] = true
		}
	}
	switch {
	case len(signers) == 0:
		return nil, "signature"
	case !mdmCRLComplete(rl):
		return nil, "unsupported"
	}
	if cause := mdmCRLWindow(rl, now); cause != "" {
		return nil, cause
	}
	return &mdmCRL{list: rl, signers: signers, lastOK: now}, ""
}

// maxDeviceCertEventBytes bounds one device_cert event's data.
const maxDeviceCertEventBytes = devicecert.MaxEventBytes

// runnerDeviceCertStore is the PG capability behind the device_cert event. The api reaches it through this
// interface, not by widening store.RunnerStore.
type runnerDeviceCertStore interface {
	GetRunner(ctx context.Context, id uuid.UUID) (types.Runner, error)
	RecordRunnerDeviceCertFrom(ctx context.Context, id uuid.UUID, session string, chains [][][]byte, now time.Time) (bool, error)
}

var _ runnerDeviceCertStore = store.PG{}

// deviceProofLeaf is the proof's leaf certificate when the proof binds to this runner and organisation: the
// signature is by the leaf's key over the message that names the runner's key fingerprint and the
// organisation, made within the allowed skew. Any other key type, or a signature that does not verify, is no
// proof.
func deviceProofLeaf(p runnerwire.DeviceCertProof, fingerprint, org string, now time.Time) *x509.Certificate {
	if d := now.Sub(p.SignedAt); d > devicecert.MaxSkew || -d > devicecert.MaxSkew {
		return nil
	}
	leaf, err := x509.ParseCertificate(p.Chain[0])
	if err != nil {
		return nil
	}
	msg, err := devicecert.Message(fingerprint, org, p.SignedAt)
	if err != nil {
		return nil
	}
	digest := sha256.Sum256(msg)
	switch pub := leaf.PublicKey.(type) {
	case *ecdsa.PublicKey:
		if (pub.Curve == elliptic.P256() || pub.Curve == elliptic.P384()) && ecdsa.VerifyASN1(pub, digest[:], p.Signature) {
			return leaf
		}
	case *rsa.PublicKey:
		if pub.N.BitLen() >= 2048 && rsa.VerifyPKCS1v15(pub, crypto.SHA256, digest[:], p.Signature) == nil {
			return leaf
		}
	}
	return nil
}

// decodeDeviceCertReport strictly decodes one device_cert body: no unknown field and nothing after the
// object. decodeRunnerEventData is not used because it refuses a body over maxActionResultBytes, which a
// certificate chain exceeds; the caller has already bounded the body.
func decodeDeviceCertReport(data []byte) (runnerwire.DeviceCertReport, error) {
	var r runnerwire.DeviceCertReport
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&r); err != nil {
		return r, errReportShape
	}
	if err := dec.Decode(new(any)); !errors.Is(err, io.EOF) {
		return r, errReportShape
	}
	return r, nil
}

// deviceCertShapeOK is whether the report is within the bounds the helper keeps to.
func deviceCertShapeOK(r runnerwire.DeviceCertReport) bool {
	if len(r.Proofs) > devicecert.MaxProofs {
		return false
	}
	for _, p := range r.Proofs {
		if len(p.Chain) == 0 || len(p.Chain) > devicecert.MaxChainLen {
			return false
		}
		for _, der := range p.Chain {
			if len(der) > devicecert.MaxDER {
				return false
			}
		}
	}
	return true
}

// errDeviceCertNoCA refuses a device_cert report while no MDM device CA is set.
var errDeviceCertNoCA = fmt.Errorf("%w: no MDM device CA is set", errRunnerEventRefused)

// DeviceCertFromRunner stores the MDM device certificate chains a claimed runner presented, each whose
// device-key signature binds this runner's key and organisation, and, only when they changed, writes
// runner.device_cert.record. session is the runner session the event came in on: a superseded session
// writes nothing. A proof that does not verify is dropped and counted. Nothing here touches trust_class,
// the posture or any run: whether a chain is trusted, current and unrevoked is judged when a macOS sandbox
// is placed and at each renewal or recovery of its run token (mdmDeviceVerdictFor, mdmRenewalRefusal). With no MDM device CA set it stores nothing and refuses the report.
func (s *Server) DeviceCertFromRunner(ctx context.Context, runnerID uuid.UUID, session string, ev runnerwire.Event) error {
	st, ok := s.cfg.Store.(runnerDeviceCertStore)
	if !ok {
		return errRunnerIngestUnavailable
	}
	if ev.RunID != nil || len(ev.Data) > maxDeviceCertEventBytes {
		return errReportShape
	}
	report, err := decodeDeviceCertReport(ev.Data)
	if err != nil || !deviceCertShapeOK(report) {
		return errReportShape
	}
	// A current runner sends nothing while no MDM device CA is set (runnerDeviceCertWanted); a report that
	// arrives anyway comes from an older runner and is refused rather than stored. A site config that cannot be
	// read is not a refusal: the link fails and the report is replayed.
	caHash, err := s.runnerDeviceCertWanted(ctx)
	if err != nil {
		return err
	}
	if caHash == "" {
		return errDeviceCertNoCA
	}
	rn, err := st.GetRunner(ctx, runnerID)
	if err != nil {
		return err
	}
	org := federation.OrgURLSHA256(s.cfg.RunnerOrgURL)
	now := s.mdmNow()
	chains := [][][]byte{}
	var leaves []map[string]any
	for _, p := range report.Proofs {
		leaf := deviceProofLeaf(p, rn.KeyFingerprint, org, now)
		if leaf == nil {
			continue
		}
		chains = append(chains, p.Chain)
		sum, issuer := sha256.Sum256(leaf.Raw), sha256.Sum256(leaf.RawIssuer)
		leaves = append(leaves, map[string]any{"sha256": hex.EncodeToString(sum[:]), "serial": leaf.SerialNumber.Text(16),
			"not_after": leaf.NotAfter.UTC().Format(time.RFC3339), "issuer_sha256": hex.EncodeToString(issuer[:])})
	}
	changed, err := st.RecordRunnerDeviceCertFrom(ctx, runnerID, session, chains, now)
	if err != nil || !changed {
		return err
	}
	s.recordAudit(ctx, s.auditEvent(nil, types.ActorSystem, "runner:"+runnerID.String(),
		placement.ActionRunnerDeviceCertRecord, runnerID.String(), "success",
		mustJSON(map[string]any{"leaves": leaves, "dropped": len(report.Proofs) - len(chains)})))
	return nil
}
