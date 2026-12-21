// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/placement"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// mdmTestLeafWith is a device certificate from e's CA with the given serial, subject and extended key usages,
// valid from an hour ago for a day.
func mdmTestLeafWith(t *testing.T, e *mdmEnv, serial int64, subject pkix.Name, eku ...x509.ExtKeyUsage) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := e.clock.now()
	der, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{SerialNumber: big.NewInt(serial), Subject: subject,
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour), ExtKeyUsage: eku}, e.ca.cert, &key.PublicKey, e.ca.key)
	if err != nil {
		t.Fatal(err)
	}
	return der
}

// renewalOf is mdmRenewalRefusal for a macOS VM run on rn, against e's site config.
func renewalOf(e *mdmEnv, rn types.Runner) (reason, sentence string) {
	srv := &Server{cfg: Config{Store: &mdmRenewStore{site: e.store, rn: rn}, Now: e.clock.now}}
	return srv.mdmRenewalRefusal(context.Background(), macRun(rn))
}

// With mdm_device_cert_required on and no CA set, a macOS sandbox is refused at placement and its token is not
// renewed, as a check that could not be made (retry, 503), never placed or renewed unchecked. Off, nothing changes.
func TestMDMDeviceVerdict_RequiredWithNoCA(t *testing.T) {
	e := newMDMEnv(t)
	rn := e.runner(e.leaf(7, -time.Hour, 24*time.Hour))
	e.store.cfg.Runners = &types.RunnerSettings{Enabled: true}
	if v := e.verdict(rn); !v.notRequired {
		t.Fatalf("required off, no CA: %+v, want notRequired", v)
	}
	if reason, _ := renewalOf(e, rn); reason != "" {
		t.Fatalf("required off, no CA: renewal refused %q", reason)
	}
	e.store.cfg.Runners.MDMDeviceCertRequired = true
	v := e.verdict(rn)
	mustRefuse(t, "required, no CA", v, "no MDM device CA is set")
	if !v.unknown || v.unmatched {
		t.Fatalf("required, no CA: %+v, want a retryable refusal", v)
	}
	if _, ref := v.gateOutcome(rn); ref == nil || ref.Reason != placement.ReasonRunnerPostureUnmet {
		t.Fatalf("placement: %+v, want runner_posture_unmet", ref)
	}
	if reason, sentence := renewalOf(e, rn); reason != reasonDeviceCertUnchecked || !strings.Contains(sentence, "no MDM device CA is set") {
		t.Fatalf("renewal: (%q, %q), want %q", reason, sentence, reasonDeviceCertUnchecked)
	}
	if got := recoverRefusals[reasonDeviceCertUnchecked].status; got != http.StatusServiceUnavailable {
		t.Fatalf("recover status for %s = %d, want 503", reasonDeviceCertUnchecked, got)
	}
	srv := &Server{cfg: Config{Store: &mdmRenewStore{site: e.store, rn: rn}, Now: e.clock.now}}
	if reason, _ := srv.mdmRenewalRefusal(context.Background(), types.AgentRun{RunnerID: &rn.ID}); reason != "" {
		t.Fatalf("a container run: renewal refused %q", reason)
	}
}

// With the required mode on and a CA set, a revocation that cannot be checked is still never a pass.
func TestMDMDeviceVerdict_RequiredNeverAcceptsAnUnknownRevocation(t *testing.T) {
	e := newMDMEnv(t)
	e.store.cfg.Runners.MDMDeviceCertRequired = true
	rn := e.runner(e.leaf(7, -time.Hour, 24*time.Hour))
	v := e.verdict(rn)
	mustRefuse(t, "CRL down", v, "could not be checked: status")
	if !v.unknown {
		t.Fatalf("CRL down: %+v, want unknown", v)
	}
	if reason, _ := renewalOf(e, rn); reason != reasonDeviceCertUnchecked {
		t.Fatalf("renewal with the CRL down: %q, want %q", reason, reasonDeviceCertUnchecked)
	}
	// The failed fetch holds its URL in back-off for mdmCRLMinBackoff; past it, the list is fetched again.
	e.clock.add(mdmCRLMinBackoff)
	e.serveCRL(e.crl(1, 48*time.Hour))
	mustPass(t, "CRL up", e.verdict(rn))
}

// mdm_device_cert_match is checked after the chain verifies and before revocation. A mismatch is final, with its
// own reason at renewal and a sentence naming the field; names match exactly, case included.
func TestMDMDeviceVerdict_Match(t *testing.T) {
	acme := pkix.Name{CommonName: "device", Organization: []string{"Acme"}, OrganizationalUnit: []string{"Laptops", "Macs"}}
	lower := pkix.Name{CommonName: "device", Organization: []string{"acme"}, OrganizationalUnit: []string{"Mac"}}
	clientAuth, anyUse := x509.ExtKeyUsageClientAuth, x509.ExtKeyUsageAny
	cases := []struct {
		name    string
		match   *types.MDMDeviceCertMatch
		subject pkix.Name
		eku     []x509.ExtKeyUsage
		serial  int64
		phrase  string // "" for a pass
		crlDown bool
	}{
		{name: "no match, no extended key usage", subject: lower, serial: 7},
		{name: "empty match", match: &types.MDMDeviceCertMatch{}, subject: lower, serial: 7},
		{name: "client auth listed", match: &types.MDMDeviceCertMatch{ClientAuthRequired: true}, subject: lower, eku: []x509.ExtKeyUsage{clientAuth}, serial: 7},
		{name: "no extended key usage", match: &types.MDMDeviceCertMatch{ClientAuthRequired: true}, subject: lower, serial: 7, phrase: "mdm_device_cert_match.client_auth_required"},
		{name: "any purpose only", match: &types.MDMDeviceCertMatch{ClientAuthRequired: true}, subject: lower, eku: []x509.ExtKeyUsage{anyUse}, serial: 7, phrase: "mdm_device_cert_match.client_auth_required"},
		{name: "organisation allowed", match: &types.MDMDeviceCertMatch{SubjectO: []string{"Other", "Acme"}}, subject: acme, serial: 7},
		{name: "organisation in another case", match: &types.MDMDeviceCertMatch{SubjectO: []string{"Acme"}}, subject: lower, serial: 7, phrase: "mdm_device_cert_match.subject_o"},
		{name: "no organisation", match: &types.MDMDeviceCertMatch{SubjectO: []string{"Acme"}}, subject: pkix.Name{CommonName: "device"}, serial: 7, phrase: "mdm_device_cert_match.subject_o"},
		{name: "unit allowed", match: &types.MDMDeviceCertMatch{SubjectOU: []string{"Macs"}}, subject: acme, serial: 7},
		{name: "unit is a prefix", match: &types.MDMDeviceCertMatch{SubjectOU: []string{"Macs"}}, subject: lower, serial: 7, phrase: "mdm_device_cert_match.subject_ou"},
		{name: "all three met", match: &types.MDMDeviceCertMatch{ClientAuthRequired: true, SubjectO: []string{"Acme"}, SubjectOU: []string{"Macs"}}, subject: acme, eku: []x509.ExtKeyUsage{clientAuth}, serial: 7},
		{name: "met but revoked", match: &types.MDMDeviceCertMatch{SubjectO: []string{"Acme"}}, subject: acme, serial: 5, phrase: "was revoked on"},
		{name: "mismatch is named before revocation", match: &types.MDMDeviceCertMatch{SubjectO: []string{"Other"}}, subject: acme, serial: 5, phrase: "mdm_device_cert_match.subject_o"},
		{name: "mismatch is final while the CRL is down", match: &types.MDMDeviceCertMatch{SubjectO: []string{"Other"}}, subject: acme, serial: 7, phrase: "mdm_device_cert_match.subject_o", crlDown: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newMDMEnv(t)
			if !c.crlDown {
				e.serveCRL(e.crl(1, 48*time.Hour, 5))
			}
			e.store.cfg.Runners.MDMDeviceCertMatch = c.match
			rn := e.runner(mdmTestLeafWith(t, e, c.serial, c.subject, c.eku...))
			v := e.verdict(rn)
			reason, _ := renewalOf(e, rn)
			if c.phrase == "" {
				mustPass(t, c.name, v)
				if reason != "" {
					t.Fatalf("renewal refused %q", reason)
				}
				return
			}
			mustRefuse(t, c.name, v, c.phrase)
			unmatched := strings.Contains(c.phrase, "mdm_device_cert_match")
			if v.unmatched != unmatched || v.unknown {
				t.Fatalf("%+v, want unmatched=%v and not unknown", v, unmatched)
			}
			want := reasonDeviceCertRefused
			if unmatched {
				want = reasonDeviceCertUnmatched
			}
			if reason != want {
				t.Fatalf("renewal reason %q, want %q", reason, want)
			}
		})
	}
	if got := recoverRefusals[reasonDeviceCertUnmatched].status; got != http.StatusForbidden {
		t.Fatalf("recover status for %s = %d, want 403", reasonDeviceCertUnmatched, got)
	}
}

// With several chains, one whose revocation could not be checked and a later one that fails the match, the renewal
// retries and names the check that could not be made, not the other chain's mismatch.
func TestMDMRenewal_UncheckedChainKeepsItsSentence(t *testing.T) {
	e := newMDMEnv(t) // no CRL served: revocation cannot be checked
	e.store.cfg.Runners.MDMDeviceCertMatch = &types.MDMDeviceCertMatch{SubjectO: []string{"Acme"}}
	met := pkix.Name{CommonName: "device", Organization: []string{"Acme"}}
	other := pkix.Name{CommonName: "device", Organization: []string{"Other"}}
	rn := e.runner(mdmTestLeafWith(t, e, 7, met), mdmTestLeafWith(t, e, 8, other))
	reason, sentence := renewalOf(e, rn)
	if reason != reasonDeviceCertUnchecked || !strings.Contains(sentence, "could not be checked") || strings.Contains(sentence, "mdm_device_cert_match") {
		t.Fatalf("renewal = (%q, %q), want %q naming the revocation check", reason, sentence, reasonDeviceCertUnchecked)
	}
}

// A chain that does not verify is refused for that, not for the match, even with a match set.
func TestMDMDeviceVerdict_MatchAfterChainVerify(t *testing.T) {
	e := newMDMEnv(t)
	e.serveCRL(e.crl(1, 48*time.Hour))
	e.store.cfg.Runners.MDMDeviceCertMatch = &types.MDMDeviceCertMatch{SubjectO: []string{"Other"}}
	now := e.clock.now()
	other := newMDMTestCA(t, "Another CA")
	v := e.verdict(e.runner(mdmTestDeviceCert(t, other, 7, now.Add(-time.Hour), now.Add(24*time.Hour))))
	mustRefuse(t, "another CA", v, "not issued by the configured MDM CA")
	if v.unmatched {
		t.Fatalf("%+v, want not unmatched", v)
	}
}

func TestValidateMDMDeviceSettings_RequiredAndMatch(t *testing.T) {
	ca := newMDMTestCA(t, "MDM CA")
	with := func(required bool, m *types.MDMDeviceCertMatch) types.RunnerSettings {
		return types.RunnerSettings{MDMDeviceCAPEM: ca.pem, MDMDeviceCRLURL: "https://pki.example.com/ca.crl", MDMDeviceCertRequired: required, MDMDeviceCertMatch: m}
	}
	names := func(n int) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = "Unit " + string(rune('A'+i))
		}
		return out
	}
	cases := []struct {
		name string
		st   types.RunnerSettings
		want string
	}{
		{"required with a CA", with(true, nil), ""},
		{"required with no CA", types.RunnerSettings{MDMDeviceCertRequired: true}, "mdm_device_cert_required needs mdm_device_ca_pem"},
		{"a match with no CA", types.RunnerSettings{MDMDeviceCertMatch: &types.MDMDeviceCertMatch{ClientAuthRequired: true}}, "mdm_device_cert_match needs mdm_device_ca_pem"},
		{"an empty match with no CA", types.RunnerSettings{MDMDeviceCertMatch: &types.MDMDeviceCertMatch{}}, ""},
		{"sixteen names", with(false, &types.MDMDeviceCertMatch{SubjectO: names(16), SubjectOU: names(16)}), ""},
		{"seventeen organisations", with(false, &types.MDMDeviceCertMatch{SubjectO: names(17)}), "mdm_device_cert_match.subject_o holds more than 16"},
		{"seventeen units", with(false, &types.MDMDeviceCertMatch{SubjectOU: names(17)}), "mdm_device_cert_match.subject_ou holds more than 16"},
		{"an empty name", with(false, &types.MDMDeviceCertMatch{SubjectO: []string{""}}), "1 to 64 bytes"},
		{"a 64-byte name", with(false, &types.MDMDeviceCertMatch{SubjectOU: []string{strings.Repeat("a", 64)}}), ""},
		{"a 65-byte name", with(false, &types.MDMDeviceCertMatch{SubjectOU: []string{strings.Repeat("a", 65)}}), "mdm_device_cert_match.subject_ou may hold only names of 1 to 64 bytes"},
		{"a control character", with(false, &types.MDMDeviceCertMatch{SubjectO: []string{"Acme\n"}}), "no control characters"},
		{"not UTF-8", with(false, &types.MDMDeviceCertMatch{SubjectO: []string{"\xff"}}), "of UTF-8"},
		{"one name twice", with(false, &types.MDMDeviceCertMatch{SubjectO: []string{"Acme", "Acme"}}), "names one value twice"},
		{"names differing in case", with(false, &types.MDMDeviceCertMatch{SubjectO: []string{"Acme", "acme"}}), ""},
	}
	for _, c := range cases {
		got := validateMDMDeviceSettings(c.st)
		if (c.want == "") != (got == "") || !strings.Contains(got, c.want) {
			t.Errorf("%s: got %q, want it to contain %q", c.name, got, c.want)
		}
	}
}

// The required mode and the match are refused with no CA, stored, read back, audited, kept across an enabled
// toggle, and block clearing the CA; {} clears the match.
func TestRunnerSettings_MDMRequiredAndMatch(t *testing.T) {
	srv, f, h := newRunnerRegistrationServer(t)
	srv.cfg.ControlPlaneURL = "https://wardynd.internal:8443"
	admin := memberModeSSOSession(t, "carol", "carol@example.com", oidc.RoleAdmin, false)
	put := func(body string) *httptest.ResponseRecorder {
		return doSSO(t, srv, http.MethodPut, "/api/v1/runners/settings", admin, body)
	}
	if w := put(`{"mdm_device_cert_required":true}`); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "runner_mdm_device_invalid") {
		t.Fatalf("required with no CA: %d %s, want 400 runner_mdm_device_invalid", w.Code, w.Body.String())
	}
	ca := newMDMTestCA(t, "MDM CA")
	set := `{"mdm_device_ca_pem":` + string(mustJSON(ca.pem)) + `,"mdm_device_crl_url":"https://pki.example.com/a.crl","mdm_device_cert_required":true}`
	if w := put(set); w.Code != http.StatusOK || !f.siteCfg.Runners.MDMDeviceCertRequired {
		t.Fatalf("set: %d %s", w.Code, w.Body.String())
	}
	if w := put(`{"mdm_device_cert_match":{"client_auth_required":true,"subject_o":["Acme"]}}`); w.Code != http.StatusOK {
		t.Fatalf("match: %d %s", w.Code, w.Body.String())
	}
	if w := put(`{"enabled":true}`); w.Code != http.StatusOK || !f.siteCfg.Runners.MDMDeviceCertRequired || f.siteCfg.Runners.MDMDeviceCertMatch == nil {
		t.Fatalf("toggle: %d %+v, want both kept", w.Code, f.siteCfg.Runners)
	}
	w := doSSO(t, srv, http.MethodGet, "/api/v1/runners/settings", admin, "")
	if b := w.Body.String(); !strings.Contains(b, `"mdm_device_cert_required":true`) || !strings.Contains(b, `"mdm_device_cert_match":{"client_auth_required":true,"subject_o":["Acme"]}`) {
		t.Fatalf("settings read: %s", b)
	}
	if w := put(`{"mdm_device_ca_pem":"","mdm_device_crl_url":"","mdm_device_cert_match":{}}`); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "mdm_device_cert_required") {
		t.Fatalf("clearing the CA while required: %d %s, want 400 naming mdm_device_cert_required", w.Code, w.Body.String())
	}
	if w := put(`{"mdm_device_cert_match":{"subject_o":["` + strings.Repeat("a", 65) + `"]}}`); w.Code != http.StatusBadRequest {
		t.Fatalf("a 65-byte name: %d %s, want 400", w.Code, w.Body.String())
	}
	if w := put(`{"mdm_device_cert_match":{},"mdm_device_cert_required":false}`); w.Code != http.StatusOK || f.siteCfg.Runners.MDMDeviceCertMatch != nil || f.siteCfg.Runners.MDMDeviceCertRequired {
		t.Fatalf("clearing: %d %+v", w.Code, f.siteCfg.Runners)
	}
	rows := map[string][]string{}
	for _, ev := range h.audit.snapshot() {
		if ev.Action == "runners.mdm_device.set" {
			rows[ev.Target] = append(rows[ev.Target], string(ev.Data))
		}
	}
	req := rows["runners.mdm_device_cert_required"]
	if len(req) != 2 || !strings.Contains(req[0], `"after":true`) || !strings.Contains(req[1], `"after":false`) {
		t.Fatalf("audit rows for the required mode: %v", req)
	}
	m := rows["runners.mdm_device_cert_match"]
	if len(m) != 2 || !strings.Contains(m[0], `"after":{"client_auth_required":true,"subject_o":["Acme"]}`) || !strings.Contains(m[1], `"after":{}`) {
		t.Fatalf("audit rows for the match: %v", m)
	}
}

func TestCarryRunners_RequiredAndMatch(t *testing.T) {
	match := &types.MDMDeviceCertMatch{SubjectO: []string{"Acme"}}
	stored := &types.RunnerSettings{Enabled: true, MDMDeviceCAPEM: "stored-pem", MDMDeviceCRLURL: "https://pki.example.com/a.crl",
		MDMDeviceCertRequired: true, MDMDeviceCertMatch: match}
	for name, c := range map[string]struct {
		body, stored *types.RunnerSettings
	}{
		"required turned on":  {&types.RunnerSettings{Enabled: true, MDMDeviceCertRequired: true}, &types.RunnerSettings{Enabled: true}},
		"another match":       {&types.RunnerSettings{Enabled: true, MDMDeviceCertMatch: &types.MDMDeviceCertMatch{SubjectO: []string{"Other"}}}, stored},
		"a match where none":  {&types.RunnerSettings{Enabled: true, MDMDeviceCertMatch: match}, &types.RunnerSettings{Enabled: true}},
		"client auth flipped": {&types.RunnerSettings{Enabled: true, MDMDeviceCertMatch: &types.MDMDeviceCertMatch{ClientAuthRequired: true, SubjectO: []string{"Acme"}}}, stored},
	} {
		if w, ok, _ := carryWith(t, c.body, c.stored); ok || w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "PUT /runners/settings") {
			t.Errorf("%s: ok=%v %d %s, want a 400 naming PUT /runners/settings", name, ok, w.Code, w.Body.String())
		}
	}
	for name, body := range map[string]*types.RunnerSettings{
		"both absent":  {Enabled: true},
		"an echo":      {Enabled: true, MDMDeviceCertRequired: true, MDMDeviceCertMatch: &types.MDMDeviceCertMatch{SubjectO: []string{"Acme"}}},
		"an empty one": {Enabled: true, MDMDeviceCertMatch: &types.MDMDeviceCertMatch{}},
	} {
		if _, ok, cfg := carryWith(t, body, stored); !ok || !cfg.Runners.MDMDeviceCertRequired || cfg.Runners.MDMDeviceCertMatch == nil {
			t.Errorf("%s: ok=%v %+v, want the stored settings carried", name, ok, cfg.Runners)
		}
	}
}
