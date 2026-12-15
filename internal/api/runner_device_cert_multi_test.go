// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// newMDMMultiEnv is newMDMEnv with a second CA in the bundle and a second CRL URL, /two.crl. The test server
// answers each path with the list set for it, and 404 for a path with none.
func newMDMMultiEnv(t *testing.T) (e *mdmEnv, ca2 mdmTestCA, set func(path string, der []byte)) {
	t.Helper()
	e = newMDMEnv(t)
	ca2 = newMDMTestCA(t, "MDM CA 2")
	var mu sync.Mutex
	lists := map[string][]byte{}
	e.handle(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		der, ok := lists[r.URL.Path]
		mu.Unlock()
		if !ok {
			http.Error(w, "no crl", http.StatusNotFound)
			return
		}
		_, _ = w.Write(der)
	})
	e.store.cfg.Runners.MDMDeviceCAPEM = e.ca.pem + ca2.pem
	e.store.cfg.Runners.MDMDeviceCRLURLs = []string{e.web.URL + "/two.crl"}
	set = func(path string, der []byte) {
		mu.Lock()
		defer mu.Unlock()
		lists[path] = der
	}
	return e, ca2, set
}

// With two issuing CAs, each leaf is judged against the CRL its own issuer signed, wherever that list is served.
// A list that names the leaf refuses even when another copy of the issuer's list does not; a leaf whose issuer
// has no usable list is refused as not checked, whatever the other CA's list says.
func TestMDMDeviceVerdict_SeveralCAsAndCRLURLs(t *testing.T) {
	type want struct {
		pass, unknown bool
		phrase        string
	}
	cases := []struct {
		name  string
		setup func(e *mdmEnv, ca2 mdmTestCA, set func(string, []byte))
		leaf1 want // a device certificate from the first CA, serial 5
		leaf2 want // a device certificate from the second CA, serial 5
	}{
		{"each CA's list at its own URL", func(e *mdmEnv, ca2 mdmTestCA, set func(string, []byte)) {
			set("/ca.crl", e.crl(1, 48*time.Hour))
			set("/two.crl", mdmTestCRL(t, ca2, 1, e.clock.now().Add(-time.Minute), e.clock.now().Add(48*time.Hour), nil, nil, nil))
		}, want{pass: true}, want{pass: true}},
		{"revoked on the second CA's list", func(e *mdmEnv, ca2 mdmTestCA, set func(string, []byte)) {
			set("/ca.crl", e.crl(1, 48*time.Hour))
			set("/two.crl", mdmTestCRL(t, ca2, 1, e.clock.now().Add(-time.Minute), e.clock.now().Add(48*time.Hour), []int64{5}, nil, nil))
		}, want{pass: true}, want{phrase: "was revoked on"}},
		{"second URL down", func(e *mdmEnv, _ mdmTestCA, set func(string, []byte)) {
			set("/ca.crl", e.crl(1, 48*time.Hour))
		}, want{pass: true}, want{unknown: true, phrase: "could not be checked: status"}},
		{"second CA's list not configured", func(e *mdmEnv, _ mdmTestCA, set func(string, []byte)) {
			set("/ca.crl", e.crl(1, 48*time.Hour))
			e.store.cfg.Runners.MDMDeviceCRLURLs = nil
		}, want{pass: true}, want{unknown: true, phrase: "could not be checked for this certificate's issuer"}},
		{"two copies of one CA's list, one names the leaf", func(e *mdmEnv, _ mdmTestCA, set func(string, []byte)) {
			set("/ca.crl", e.crl(1, 48*time.Hour))
			set("/two.crl", e.crl(2, 48*time.Hour, 5))
		}, want{phrase: "was revoked on"}, want{unknown: true, phrase: "could not be checked for this certificate's issuer"}},
		{"one copy down, the other in force", func(e *mdmEnv, _ mdmTestCA, set func(string, []byte)) {
			set("/two.crl", e.crl(1, 48*time.Hour))
		}, want{pass: true}, want{unknown: true, phrase: "could not be checked: status"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e, ca2, set := newMDMMultiEnv(t)
			c.setup(e, ca2, set)
			now := e.clock.now()
			leaves := map[string][]byte{"leaf1": e.leaf(5, -time.Hour, 24*time.Hour), "leaf2": mdmTestDeviceCert(t, ca2, 5, now.Add(-time.Hour), now.Add(24*time.Hour))}
			for label, w := range map[string]want{"leaf1": c.leaf1, "leaf2": c.leaf2} {
				v := e.verdict(e.runner(leaves[label]))
				if w.pass {
					mustPass(t, label, v)
					continue
				}
				mustRefuse(t, label, v, w.phrase)
				if v.unknown != w.unknown {
					t.Fatalf("%s: unknown=%v, want %v (%q)", label, v.unknown, w.unknown, v.refusal)
				}
			}
		})
	}
}

func TestValidateMDMDeviceSettings_CRLURLs(t *testing.T) {
	ca := newMDMTestCA(t, "MDM CA")
	const crl = "https://pki.example.com/ca.crl"
	with := func(urls ...string) types.RunnerSettings {
		return types.RunnerSettings{MDMDeviceCAPEM: ca.pem, MDMDeviceCRLURL: crl, MDMDeviceCRLURLs: urls}
	}
	eight := make([]string, 8)
	for i := range eight {
		eight[i] = "https://pki.example.com/" + string(rune('a'+i)) + ".crl"
	}
	cases := []struct {
		name string
		st   types.RunnerSettings
		want string
	}{
		{"one more", with("https://pki2.example.com/b.crl"), ""},
		{"seven more", with(eight[:7]...), ""},
		{"eight more", with(eight...), "more than 7"},
		{"without a CA", types.RunnerSettings{MDMDeviceCRLURLs: []string{"https://pki2.example.com/b.crl"}}, "needs mdm_device_ca_pem"},
		{"the first URL again", with(crl), "twice"},
		{"one URL twice", with("https://pki2.example.com/b.crl", "https://pki2.example.com/b.crl"), "twice"},
		{"not http", with("ldap://pki.example.com/b.crl"), "each of mdm_device_crl_urls must be an absolute http or https URL"},
		{"user info", with("https://u:p@pki.example.com/b.crl"), "no user info"},
		{"over 2048 bytes", with("https://pki.example.com/" + strings.Repeat("a", 2048)), "each of mdm_device_crl_urls is longer than 2048 bytes"},
	}
	for _, c := range cases {
		got := validateMDMDeviceSettings(c.st)
		if (c.want == "") != (got == "") || !strings.Contains(got, c.want) {
			t.Errorf("%s: got %q, want it to contain %q", c.name, got, c.want)
		}
	}
}

// The further CRL URLs are stored, read back, audited, kept across an enabled toggle and cleared with [];
// clearing the CA while they are set is refused.
func TestRunnerSettings_MDMCRLURLs(t *testing.T) {
	srv, f, h := newRunnerRegistrationServer(t)
	srv.cfg.ControlPlaneURL = "https://wardynd.internal:8443"
	admin := memberModeSSOSession(t, "carol", "carol@example.com", oidc.RoleAdmin, false)
	put := func(body string) *httptest.ResponseRecorder {
		return doSSO(t, srv, http.MethodPut, "/api/v1/runners/settings", admin, body)
	}
	ca := newMDMTestCA(t, "MDM CA")
	set := `{"mdm_device_ca_pem":` + string(mustJSON(ca.pem)) + `,"mdm_device_crl_url":"https://pki.example.com/a.crl","mdm_device_crl_urls":["https://pki.example.com/b.crl"]}`
	if w := put(set); w.Code != http.StatusOK {
		t.Fatalf("set: %d %s", w.Code, w.Body.String())
	}
	if w := put(`{"enabled":true}`); w.Code != http.StatusOK || len(f.siteCfg.Runners.MDMDeviceCRLURLs) != 1 {
		t.Fatalf("toggle: %d %+v, want the list kept", w.Code, f.siteCfg.Runners)
	}
	if w := doSSO(t, srv, http.MethodGet, "/api/v1/runners/settings", admin, ""); !strings.Contains(w.Body.String(), `"mdm_device_crl_urls":["https://pki.example.com/b.crl"]`) {
		t.Fatalf("settings read: %s", w.Body.String())
	}
	if w := put(`{"mdm_device_ca_pem":"","mdm_device_crl_url":""}`); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "runner_mdm_device_invalid") {
		t.Fatalf("clearing the CA under a list: %d %s, want 400 runner_mdm_device_invalid", w.Code, w.Body.String())
	}
	if w := put(`{"mdm_device_crl_urls":[]}`); w.Code != http.StatusOK || f.siteCfg.Runners.MDMDeviceCRLURLs != nil {
		t.Fatalf("clearing the list: %d %+v", w.Code, f.siteCfg.Runners)
	}
	var rows []string
	for _, ev := range h.audit.snapshot() {
		if ev.Action == "runners.mdm_device.set" && ev.Target == "runners.mdm_device_crl_urls" {
			rows = append(rows, string(ev.Data))
		}
	}
	if len(rows) != 2 || !strings.Contains(rows[0], `"after":["https://pki.example.com/b.crl"]`) || !strings.Contains(rows[1], `"after":[]`) {
		t.Fatalf("audit rows for the list: %v, want the set and the clear", rows)
	}
}

func TestCarryRunners_CRLURLs(t *testing.T) {
	stored := &types.RunnerSettings{Enabled: true, MDMDeviceCAPEM: "stored-pem", MDMDeviceCRLURL: "https://pki.example.com/a.crl",
		MDMDeviceCRLURLs: []string{"https://pki.example.com/b.crl"}}
	w, ok, _ := carryWith(t, &types.RunnerSettings{Enabled: true, MDMDeviceCRLURLs: []string{"https://pki.example.com/c.crl"}}, stored)
	if ok || w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "PUT /runners/settings") {
		t.Errorf("another list: ok=%v %d %s, want a 400 naming PUT /runners/settings", ok, w.Code, w.Body.String())
	}
	for name, body := range map[string]*types.RunnerSettings{
		"list absent": {Enabled: true},
		"an echo":     {Enabled: true, MDMDeviceCRLURLs: stored.MDMDeviceCRLURLs},
	} {
		if _, ok, cfg := carryWith(t, body, stored); !ok || len(cfg.Runners.MDMDeviceCRLURLs) != 1 {
			t.Errorf("%s: ok=%v %+v, want the stored list carried", name, ok, cfg.Runners)
		}
	}
}
