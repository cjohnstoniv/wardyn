// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// redirectSentinel is the synthetic secret every test below plants in a URL; none of it may reach an
// error, a response, an audit row, a run's files or an export.
const redirectSentinel = "SENTINEL"

// storedInertNPM is an ecosystem redirect stored before the URL rule: userinfo and a query string in To.
func storedInertNPM() types.EgressRedirect {
	return types.EgressRedirect{
		From:           "https://registry.npmjs.org/",
		To:             "https://SENTINEL-USER:SENTINEL-PASS@mirror.corp/npm/?token=SENTINEL",
		Ecosystem:      "npm",
		TokenSecretRef: "corp-token",
	}
}

func TestPutSiteConfig_RefusesCredentialBearingRedirectURLs(t *testing.T) {
	fake := &fakeSiteConfigStore{}
	srv, audit := newSiteConfigHarness(t, fake)
	for name, row := range map[string]string{
		"to userinfo and password":     `{"from":"https://registry.npmjs.org/","to":"https://SENTINEL-USER:SENTINEL-PASS@mirror.corp/npm/","ecosystem":"npm"}`,
		"to userinfo only":             `{"from":"https://registry.npmjs.org/","to":"https://SENTINEL-USER@mirror.corp/npm/","ecosystem":"npm"}`,
		"to query":                     `{"from":"https://registry.npmjs.org/","to":"https://mirror.corp/npm/?token=SENTINEL","ecosystem":"npm"}`,
		"to fragment":                  `{"from":"https://registry.npmjs.org/","to":"https://mirror.corp/npm/#SENTINEL","ecosystem":"npm"}`,
		"to scheme":                    `{"from":"https://registry.npmjs.org/","to":"ftp://mirror.corp/npm/","ecosystem":"npm"}`,
		"from userinfo":                `{"from":"https://SENTINEL-USER:SENTINEL-PASS@registry.npmjs.org/","to":"https://mirror.corp/npm/","ecosystem":"npm"}`,
		"from query":                   `{"from":"https://registry.npmjs.org/?token=SENTINEL","to":"https://mirror.corp/npm/","ecosystem":"npm"}`,
		"network-only to userinfo":     `{"from":"ghcr.io","to":"SENTINEL-USER:SENTINEL-PASS@registry.corp/ghcr"}`,
		"network-only to query":        `{"from":"ghcr.io","to":"registry.corp/ghcr?token=SENTINEL"}`,
		"network-only to fragment":     `{"from":"ghcr.io","to":"registry.corp/ghcr#SENTINEL"}`,
		"network-only from userinfo":   `{"from":"SENTINEL-USER:SENTINEL-PASS@ghcr.io","to":"registry.corp/ghcr"}`,
		"to one slash":                 `{"from":"https://registry.npmjs.org/","to":"https:/SENTINEL-USER:SENTINEL-PASS@mirror.corp/npm/","ecosystem":"npm"}`,
		"to scheme-relative":           `{"from":"https://registry.npmjs.org/","to":"//SENTINEL-USER:SENTINEL-PASS@mirror.corp/npm/","ecosystem":"npm"}`,
		"to three slashes":             `{"from":"https://registry.npmjs.org/","to":"https:///SENTINEL-USER:SENTINEL-PASS@mirror.corp/npm/","ecosystem":"npm"}`,
		"to percent-encoded at":        `{"from":"https://registry.npmjs.org/","to":"https://SENTINEL-USER:SENTINEL-PASS%40mirror.corp/npm/","ecosystem":"npm"}`,
		"to second scheme boundary":    `{"from":"https://registry.npmjs.org/","to":"http:/x://SENTINEL@mirror.corp/npm","ecosystem":"npm"}`,
		"network-only url to userinfo": `{"from":"ghcr.io","to":"https://SENTINEL-USER:SENTINEL-PASS@registry.corp/ghcr"}`,
	} {
		t.Run(name, func(t *testing.T) {
			w := do(t, srv, http.MethodPut, "/api/v1/site-config", adminToken, `{"egress_redirects":[`+row+`]}`)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("code = %d, want 400; body=%s", w.Code, w.Body.String())
			}
			if strings.Contains(w.Body.String(), redirectSentinel) {
				t.Errorf("the refusal echoes the value: %s", w.Body.String())
			}
		})
	}
	if fake.putSeen != nil {
		t.Errorf("a refused write reached the store: %+v", fake.putSeen)
	}
	if len(audit.snapshot()) != 0 {
		t.Errorf("a refused write was audited: %+v", audit.snapshot())
	}
}

func TestPutSiteConfig_KeepsPlainRedirectShapesByteForByte(t *testing.T) {
	fake := &fakeSiteConfigStore{}
	srv, audit := newSiteConfigHarness(t, fake)
	body := `{"egress_redirects":[
		{"from":"https://registry.npmjs.org/","to":"https://artifactory.corp/api/npm/npm-remote/","ecosystem":"npm"},
		{"from":"ghcr.io","to":"registry.corp.internal/ghcr-remote"},
		{"from":"quay.io","to":"10.40.2.11:8443"},
		{"from":"docker.io","to":"registry.corp.internal"}
	]}`
	w := do(t, srv, http.MethodPut, "/api/v1/site-config", adminToken, body)
	if w.Code != http.StatusOK {
		t.Fatalf("code = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	got := fake.putSeen.EgressRedirects
	want := []string{
		"https://artifactory.corp/api/npm/npm-remote/", "registry.corp.internal/ghcr-remote", "10.40.2.11:8443", "registry.corp.internal",
	}
	if len(got) != len(want) {
		t.Fatalf("stored %d rows, want %d: %+v", len(got), len(want), got)
	}
	for i, to := range want {
		if got[i].To != to {
			t.Errorf("row %d To = %q, want %q", i, got[i].To, to)
		}
	}
	var datum string
	for _, ev := range audit.snapshot() {
		if ev.Action == "site_config.write" {
			datum = string(ev.Data)
		}
	}
	if !strings.Contains(datum, "ghcr.io→registry.corp.internal/ghcr-remote") {
		t.Errorf("the audit pair for a plain row changed: %s", datum)
	}
}

// A legacy row is shown without its secret parts, and an unrelated save that sends the shown form back keeps
// the stored row as it is: no re-save of a different URL, nothing in the response or the audit row.
func TestSiteConfig_LegacyRedirectIsInertAcrossReadAndUnrelatedSave(t *testing.T) {
	fake := &fakeSiteConfigStore{cfg: types.SiteConfig{EgressRedirects: []types.EgressRedirect{storedInertNPM()}}}
	srv, audit := newSiteConfigHarness(t, fake)

	get := do(t, srv, http.MethodGet, "/api/v1/site-config", adminToken, "")
	if get.Code != http.StatusOK || strings.Contains(get.Body.String(), redirectSentinel) {
		t.Fatalf("GET = %d must not carry the sentinel: %s", get.Code, get.Body.String())
	}
	if !strings.Contains(get.Body.String(), "https://mirror.corp/npm/?redacted") {
		t.Errorf("GET does not show the redacted row: %s", get.Body.String())
	}

	shown := `{"from":"https://registry.npmjs.org/","to":"https://mirror.corp/npm/?redacted","ecosystem":"npm","token_secret_ref":"corp-token"}`
	w := do(t, srv, http.MethodPut, "/api/v1/site-config", adminToken, `{"scm_hosts":["dev.azure.com"],"egress_redirects":[`+shown+`]}`)
	if w.Code != http.StatusOK {
		t.Fatalf("unrelated save = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), redirectSentinel) {
		t.Errorf("the PUT response carries the sentinel: %s", w.Body.String())
	}
	if got := fake.putSeen.EgressRedirects[0]; got.To != storedInertNPM().To {
		t.Errorf("the stored row was rewritten to %q", got.To)
	}
	if len(fake.putSeen.ScmHosts) != 1 {
		t.Errorf("the unrelated change was not saved: %+v", fake.putSeen.ScmHosts)
	}
	for _, ev := range audit.snapshot() {
		if strings.Contains(string(ev.Data), redirectSentinel) {
			t.Errorf("%s audit row carries the sentinel: %s", ev.Action, ev.Data)
		}
	}

	// The shown form with a different To is not the stored row: it is refused, never saved.
	other := strings.Replace(shown, "mirror.corp", "other.corp", 1)
	w = do(t, srv, http.MethodPut, "/api/v1/site-config", adminToken, `{"egress_redirects":[`+other+`]}`)
	if w.Code != http.StatusBadRequest {
		t.Errorf("a redacted form that names no stored row = %d, want 400; body=%s", w.Code, w.Body.String())
	}
	// A repair with a plain URL replaces the row.
	fixed := `{"from":"https://registry.npmjs.org/","to":"https://mirror.corp/npm/","ecosystem":"npm"}`
	w = do(t, srv, http.MethodPut, "/api/v1/site-config", adminToken, `{"egress_redirects":[`+fixed+`]}`)
	if w.Code != http.StatusOK || fake.putSeen.EgressRedirects[0].To != "https://mirror.corp/npm/" {
		t.Errorf("repair = %d, stored %+v; body=%s", w.Code, fake.putSeen.EgressRedirects, w.Body.String())
	}
}

// A required mirror stored with a credential: the run goes without the mirror's URL, files and token, and the
// public registry stays off it. Direct dispatch, through the same phase POST /runs uses.
func TestPlanArtifactRedirection_LegacyRedirectKeepsPublicRegistryOff(t *testing.T) {
	s, rec := newVetoRedirectServer("corp-token")
	sc := types.SiteConfig{EgressRedirects: []types.EgressRedirect{
		storedInertNPM(),
		{From: "https://pypi.org/", To: "https://artifactory.corp/api/pypi/pypi-remote/simple", Ecosystem: "pip"},
	}}
	policy := types.RunPolicySpec{AllowedDomains: []string{"registry.npmjs.org", "pypi.org", "github.com"}}
	env := map[string]string{}
	run := types.AgentRun{ID: uuid.New()}
	plan := s.planArtifactRedirection(context.Background(), run, sc, nil, nil, adoEntraRun{}, false, &policy, env, "")

	for _, d := range policy.AllowedDomains {
		if strings.Contains(d, "npmjs.org") || strings.Contains(d, "mirror.corp") {
			t.Errorf("allowed domains = %v: the public npm host came back or the inert To was added", policy.AllowedDomains)
		}
	}
	if len(plan.injections) != 0 || len(plan.mitmHosts) != 0 {
		t.Errorf("an inert row got a token injection: %+v %v", plan.injections, plan.mitmHosts)
	}
	files := decodeArtifactConfigForTest(t, env["WARDYN_ARTIFACT_CONFIG_B64"])
	if _, ok := files[".npmrc"]; ok {
		t.Errorf(".npmrc was written for an inert row: %v", files)
	}
	if got := files[".config/pip/pip.conf"]; got != "[global]\nindex-url = https://artifactory.corp/api/pypi/pypi-remote/simple\n" {
		t.Errorf("the good pip row changed: %q", got)
	}
	var saw bool
	for _, ev := range rec.snapshot() {
		if strings.Contains(string(ev.Data), redirectSentinel) || strings.Contains(ev.Target, redirectSentinel) {
			t.Errorf("audit row carries the sentinel: %s", ev.Data)
		}
		if ev.Action == "run.artifact.redirect" && ev.Outcome == "denied" && strings.Contains(string(ev.Data), "npm") &&
			strings.Contains(string(ev.Data), "to contains credentials") {
			saw = true
		}
	}
	if !saw {
		t.Errorf("no denied run.artifact.redirect row names the ecosystem and the reason: %+v", rec.snapshot())
	}
}

func TestSubstituteArtifactEgress_LegacyNetworkRowKeepsFromDenied(t *testing.T) {
	sc := types.SiteConfig{EgressRedirects: []types.EgressRedirect{
		{From: "ghcr.io", To: "SENTINEL-USER:SENTINEL-PASS@registry.corp/ghcr"},
	}}
	got := substituteArtifactEgress([]string{"ghcr.io", "github.com"}, sc)
	for _, d := range got {
		if d == "ghcr.io" || strings.Contains(d, "registry.corp") {
			t.Errorf("allowed = %v", got)
		}
	}
	if denied := appendNetworkRedirectDenials(nil, sc, nil); len(denied) != 1 || denied[0] != "ghcr.io" {
		t.Errorf("denied = %v, want ghcr.io", denied)
	}
}

func TestArtifactBaseURLs_LegacyRowNotExportedAndGoodRowUnchanged(t *testing.T) {
	sc := types.SiteConfig{EgressRedirects: []types.EgressRedirect{
		storedInertNPM(),
		{From: "https://pypi.org/", To: "https://artifactory.corp/api/pypi/pypi-remote/simple", Ecosystem: "pip"},
	}}
	got := artifactBaseURLs(sc)
	if _, ok := got["npm"]; ok {
		t.Errorf("an inert row is exported: %v", got)
	}
	if got["pip"] != "https://artifactory.corp/api/pypi/pypi-remote/simple" {
		t.Errorf("the good row changed: %v", got)
	}
}

func TestTestSiteConfigRedirect_RefusesLegacyRowWithoutEchoing(t *testing.T) {
	fake := &fakeSiteConfigStore{cfg: types.SiteConfig{EgressRedirects: []types.EgressRedirect{storedInertNPM()}}}
	srv, audit := newSiteConfigHarness(t, fake)
	w := do(t, srv, http.MethodPost, "/api/v1/site-config/test-redirect", adminToken, `{"from":"https://registry.npmjs.org/"}`)
	if w.Code != http.StatusUnprocessableEntity || errorReasonOf(w.Body.String()) != "egress_redirect_unsafe_url" {
		t.Fatalf("probe = %d %s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), redirectSentinel) {
		t.Errorf("the refusal echoes the value: %s", w.Body.String())
	}
	if len(audit.snapshot()) != 0 {
		t.Errorf("a refused probe was audited: %+v", audit.snapshot())
	}
}

func TestAuditAndSetupCheck_LegacyRowNeverEchoed(t *testing.T) {
	rows := []types.EgressRedirect{storedInertNPM(), {From: "https://proxy.golang.org/", To: "https://mirror.corp/go/", Ecosystem: "go", GoChecksumDBOff: true}}
	pairs, _ := auditEgressRedirectPairs(rows)
	if len(pairs) != 1 || strings.Contains(strings.Join(pairs, ""), redirectSentinel) {
		t.Errorf("pairs = %v", pairs)
	}
	chk := artifactRepoCheck(types.SiteConfig{EgressRedirects: rows})
	if chk.Status != "warn" || strings.Contains(chk.Detail, redirectSentinel) || !strings.Contains(chk.Detail, "stored redirect(s)") {
		t.Errorf("setup check = %+v", chk)
	}
}

// decodeArtifactConfigForTest reads back encodeArtifactConfig's "path<TAB>base64" lines.
func decodeArtifactConfigForTest(t *testing.T, enc string) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, line := range strings.Split(enc, "\n") {
		path, b64, ok := strings.Cut(line, "\t")
		if !ok {
			continue
		}
		raw, err := base64.StdEncoding.DecodeString(b64)
		if err != nil {
			t.Fatal(err)
		}
		out[path] = string(raw)
	}
	return out
}

// An inert ecosystem row takes its public registry hosts out of every run, under a scoped policy and under
// allow_all_egress alike (a subtraction cannot revoke allow-all, so the hosts are denied). A valid ecosystem row
// beside it is untouched. Decided by the proxy's own evaluator over the policy dispatch builds.
func TestPlanArtifactRedirection_InertEcosystemRowDeniedUnderAllowAll(t *testing.T) {
	inert := types.SiteConfig{EgressRedirects: []types.EgressRedirect{storedInertNPM()}}
	valid := types.SiteConfig{EgressRedirects: []types.EgressRedirect{
		{From: "https://registry.npmjs.org/", To: "https://mirror.corp/npm/", Ecosystem: "npm"},
	}}
	verdict := func(sc types.SiteConfig, spec types.RunPolicySpec, host string) egress.HostVerdict {
		t.Helper()
		s, _ := newVetoRedirectServer("corp-token")
		s.planArtifactRedirection(context.Background(), types.AgentRun{ID: uuid.New()}, sc, nil, nil, adoEntraRun{}, false, &spec, map[string]string{}, "")
		v, err := proxy.NewBuiltinEvaluator(spec).EvaluateHost(context.Background(), egress.Request{Host: host, Port: 443})
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	scoped := func() types.RunPolicySpec {
		return types.RunPolicySpec{AllowedDomains: []string{"registry.npmjs.org", "github.com"}}
	}
	allowAll := func() types.RunPolicySpec { return types.RunPolicySpec{AllowAllEgress: true} }

	if got := verdict(inert, scoped(), "registry.npmjs.org"); got != egress.VerdictDeny {
		t.Errorf("inert row, scoped policy: registry.npmjs.org = %s, want deny", got)
	}
	if got := verdict(inert, allowAll(), "registry.npmjs.org"); got != egress.VerdictDeny {
		t.Errorf("inert row, allow_all_egress: registry.npmjs.org = %s, want deny", got)
	}
	if got := verdict(inert, allowAll(), "github.com"); got != egress.VerdictAllow {
		t.Errorf("inert row, allow_all_egress: an unrelated host = %s, want allow", got)
	}
	// Control: a valid row denies nothing; the allow-all run reaches the public host as before.
	if got := verdict(valid, allowAll(), "registry.npmjs.org"); got != egress.VerdictAllow {
		t.Errorf("valid row, allow_all_egress: registry.npmjs.org = %s, want allow (ecosystem rows stay subtraction-only)", got)
	}
	if denied := appendNetworkRedirectDenials(nil, valid, nil); len(denied) != 0 {
		t.Errorf("valid ecosystem row denied %v, want none", denied)
	}
}

// racingSiteStore answers the first GetSiteConfig with the stored legacy row and every later one with the repaired
// document, as a second writer repairing the row between the PUT's two reads would.
type racingSiteStore struct {
	*fakeSiteConfigStore
	repaired types.SiteConfig
	reads    int
}

func (s *racingSiteStore) GetSiteConfig(ctx context.Context) (types.SiteConfig, error) {
	s.reads++
	if s.reads > 1 {
		return s.repaired, nil
	}
	return s.fakeSiteConfigStore.GetSiteConfig(ctx)
}

func TestPutSiteConfig_RepairedLegacyRowIsNotRestoredFromAnOlderRead(t *testing.T) {
	fake := &fakeSiteConfigStore{cfg: types.SiteConfig{EgressRedirects: []types.EgressRedirect{storedInertNPM()}}}
	racing := &racingSiteStore{fakeSiteConfigStore: fake, repaired: types.SiteConfig{EgressRedirects: []types.EgressRedirect{
		{From: "https://registry.npmjs.org/", To: "https://mirror.corp/npm/", Ecosystem: "npm", TokenSecretRef: "corp-token"},
	}}}
	h := newHarness(t)
	srv := New(baseTestConfig(h, racing))
	shown := `{"from":"https://registry.npmjs.org/","to":"https://mirror.corp/npm/?redacted","ecosystem":"npm","token_secret_ref":"corp-token"}`
	w := do(t, srv, http.MethodPut, "/api/v1/site-config", adminToken, `{"egress_redirects":[`+shown+`]}`)
	if w.Code != http.StatusPreconditionFailed || errorReasonOf(w.Body.String()) != "site_config_stale" {
		t.Fatalf("code = %d, body = %s; want 412 site_config_stale", w.Code, w.Body.String())
	}
	if fake.putSeen != nil {
		t.Errorf("the stale restore reached the store: %+v", fake.putSeen)
	}
}

// The Walls inner node of an inert row carries the redacted URL, never the stored one.
func TestRunWallsInnerNode_InertRedirectSuffixRedacted(t *testing.T) {
	site := types.SiteConfig{EgressRedirects: []types.EgressRedirect{storedInertNPM()}}
	_, s, run := wallsExitsSiteRun(site)
	rows := []store.DecisionRow{wallsExitsAllow(run.ID, 5, "policy:allowlist", "mirror.corp", "direct")}
	_, _, inner := s.wallsRunExits(context.Background(), run, types.RunPolicySpec{}, rows, 0, true, false) // a super admin's view
	var found bool
	for _, n := range inner {
		if n.Kind != "redirect" {
			continue
		}
		found = true
		if n.Suffix != "https://mirror.corp/npm/?redacted" || strings.Contains(n.Suffix+n.Label, redirectSentinel) {
			t.Errorf("redirect node = %+v, want the redacted suffix and no sentinel", n)
		}
	}
	if !found {
		t.Fatalf("no redirect node in %+v", inner)
	}
	// The owner projection lands no exit on a node, so it shows no redirect node at all.
	_, _, owned := s.wallsRunExits(context.Background(), run, types.RunPolicySpec{}, rows, 0, false, true)
	for _, n := range owned {
		if n.Kind == "redirect" || strings.Contains(n.Suffix+n.Label, redirectSentinel) {
			t.Errorf("the owner's view shows %+v, want no redirect node", n)
		}
	}
}

// An inert token row binds no credential to its host in either door that lists them, and a valid one still does.
func TestRedirectCredentialDoors_SkipInertTokenRow(t *testing.T) {
	valid := types.EgressRedirect{From: "https://registry.npmjs.org/", To: "https://mirror.corp/npm/", Ecosystem: "npm", TokenSecretRef: "corp-token"}
	spec := types.RunPolicySpec{AllowedDomains: []string{"registry.npmjs.org"}}
	s, _ := newVetoRedirectServer("corp-token")
	for name, c := range map[string]struct {
		row  types.EgressRedirect
		want int
	}{"inert": {storedInertNPM(), 0}, "valid": {valid, 1}} {
		sc := types.SiteConfig{EgressRedirects: []types.EgressRedirect{c.row}}
		if got := len(admissionCredentialHosts(spec, sc, "", "")); got != c.want {
			t.Errorf("%s: admissionCredentialHosts = %d hosts, want %d", name, got, c.want)
		}
		r := httptest.NewRequest(http.MethodPost, "/api/v1/runs", nil)
		if got := len(s.localRedirectIntents(r, spec, sc, nil)); got != c.want {
			t.Errorf("%s: localRedirectIntents = %d intents, want %d", name, got, c.want)
		}
	}
}

// An inert token row is not the "first" host carrier, so a valid row on another port is not refused for it.
func TestSecondPortTokenRedirects_InertRowIsNotFirst(t *testing.T) {
	inert := types.EgressRedirect{From: "https://registry.npmjs.org/", To: "https://SENTINEL-USER@mirror.corp:443/npm/", Ecosystem: "npm", TokenSecretRef: "corp-token"}
	valid := types.EgressRedirect{From: "https://pypi.org/", To: "https://mirror.corp:8443/pypi/", Ecosystem: "pip", TokenSecretRef: "corp-token"}
	have := artifactRunHostSet([]string{"registry.npmjs.org", "pypi.org"})
	if got := secondPortTokenRedirects(types.SiteConfig{EgressRedirects: []types.EgressRedirect{inert, valid}}, have); len(got) != 0 {
		t.Errorf("refused %v, want none: the inert row carries no token", got)
	}
}

// The go checksum list and the duplicate-from message leave an inert row's URL out, and GET shows a refused `from` redacted.
func TestInertRedirect_GoListDuplicateMessageAndFrom(t *testing.T) {
	inertGo := types.EgressRedirect{From: "https://proxy.golang.org/", To: "https://SENTINEL-USER:SENTINEL-PASS@mirror.corp/go/", Ecosystem: "go", GoChecksumDBOff: true}
	validGo := types.EgressRedirect{From: "https://sum.golang.org/", To: "https://mirror.corp/go/", Ecosystem: "go", GoChecksumDBOff: true}
	if got := goChecksumDBOffHosts([]types.EgressRedirect{inertGo, validGo}); len(got) != 1 || got[0] != validGo.To {
		t.Errorf("goChecksumDBOffHosts = %v, want only the valid row's to", got)
	}

	dupFrom := "https://SENTINEL-USER:SENTINEL-PASS@registry.npmjs.org/"
	cfg := types.SiteConfig{EgressRedirects: []types.EgressRedirect{
		{From: dupFrom, To: "https://mirror.corp/npm/?redacted", Ecosystem: "npm"},
		{From: dupFrom, To: "https://mirror.corp/npm/?redacted", Ecosystem: "npm"},
	}}
	err := validateSiteConfigInert(cfg, map[int]bool{0: true, 1: true})
	if err == nil || strings.Contains(err.Error(), redirectSentinel) {
		t.Errorf("duplicate-from error = %v, want one that carries no sentinel", err)
	}

	fake := &fakeSiteConfigStore{cfg: types.SiteConfig{EgressRedirects: []types.EgressRedirect{
		{From: dupFrom, To: "https://mirror.corp/npm/", Ecosystem: "npm"},
	}}}
	srv, _ := newSiteConfigHarness(t, fake)
	w := do(t, srv, http.MethodGet, "/api/v1/site-config", adminToken, "")
	if w.Code != http.StatusOK || strings.Contains(w.Body.String(), redirectSentinel) || !strings.Contains(w.Body.String(), "https://registry.npmjs.org/?redacted") {
		t.Errorf("GET = %d %s, want the from redacted", w.Code, w.Body.String())
	}
}
