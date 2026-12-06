// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/hostrules"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// Cargo's sparse index is index.crates.io. The hosts redirected to different mirrors, in either order, the
// index host's To names the mirror in .cargo/config.toml; a cargo redirect for crates.io alone still does.
func TestArtifactBaseURLs_CargoIndexRoleWins(t *testing.T) {
	api := types.EgressRedirect{From: "https://crates.io", To: "https://art.corp/api/cargo/api-mirror", Ecosystem: "cargo"}
	dl := types.EgressRedirect{From: "https://static.crates.io", To: "https://art.corp/api/cargo/dl-mirror", Ecosystem: "cargo"}
	idx := types.EgressRedirect{From: "https://index.crates.io", To: "https://art.corp/api/cargo/index-mirror", Ecosystem: "cargo"}
	for name, tc := range map[string]struct {
		rows []types.EgressRedirect
		want string
	}{
		"console order":           {[]types.EgressRedirect{api, dl, idx}, idx.To},
		"reversed order":          {[]types.EgressRedirect{idx, dl, api}, idx.To},
		"api host and index host": {[]types.EgressRedirect{api, idx}, idx.To},
		"migrated row alone":      {[]types.EgressRedirect{idx}, idx.To},
		"api host alone":          {[]types.EgressRedirect{api}, api.To},
		"no index row: as before": {[]types.EgressRedirect{dl, api}, api.To},
	} {
		got := artifactBaseURLs(types.SiteConfig{EgressRedirects: tc.rows})
		if got["cargo"] != tc.want {
			t.Errorf("%s: cargo mirror = %q, want %q", name, got["cargo"], tc.want)
		}
	}
}

// Two feeds on one origin with different configured credentials: the later is refused, with its ecosystem
// left without a mirror; identical credentials, and feeds on other origins, are untouched.
func TestConflictingCredentialRedirects(t *testing.T) {
	npm := types.EgressRedirect{From: "https://registry.npmjs.org/", To: "https://art.corp/api/npm/npm-remote/", TokenSecretRef: "tok-a", Ecosystem: "npm"}
	pipSame := types.EgressRedirect{From: "https://pypi.org/simple/", To: "https://art.corp/api/pypi/pypi-remote/simple", TokenSecretRef: "tok-a", Ecosystem: "pip"}
	pipOther := pipSame
	pipOther.TokenSecretRef = "tok-b"
	pipIntegration := pipSame
	pipIntegration.TokenSecretRef, pipIntegration.TokenIntegrationRef = "", "artifactory"
	pipOtherHost := pipOther
	pipOtherHost.To = "https://art2.corp/api/pypi/pypi-remote/simple"
	pipOtherPort := pipOther
	pipOtherPort.To = "https://art.corp:8443/api/pypi/pypi-remote/simple"
	pipNoToken := pipSame
	pipNoToken.TokenSecretRef = ""
	for name, tc := range map[string]struct {
		rows []types.EgressRedirect
		want map[int]int
		pip  bool // pip keeps a mirror
	}{
		"same credential":               {[]types.EgressRedirect{npm, pipSame}, nil, true},
		"different secret":              {[]types.EgressRedirect{npm, pipOther}, map[int]int{1: 0}, false},
		"secret then integration":       {[]types.EgressRedirect{npm, pipIntegration}, map[int]int{1: 0}, false},
		"other host":                    {[]types.EgressRedirect{npm, pipOtherHost}, nil, true},
		"other port":                    {[]types.EgressRedirect{npm, pipOtherPort}, nil, true},
		"later one has no token":        {[]types.EgressRedirect{npm, pipNoToken}, nil, true},
		"the earlier row keeps working": {[]types.EgressRedirect{pipOther, npm}, map[int]int{1: 0}, true},
	} {
		sc := types.SiteConfig{EgressRedirects: tc.rows}
		if got := conflictingCredentialRedirects(sc); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: refused = %v, want %v", name, got, tc.want)
		}
		_, hasPip := artifactBaseURLs(sc)["pip"]
		if hasPip != tc.pip {
			t.Errorf("%s: pip has a mirror = %v, want %v", name, hasPip, tc.pip)
		}
	}
}

// Two rows of one ecosystem on one origin with different credentials: the earlier row's config stands.
func TestEcosystemMirrorRows_ConflictKeepsTheEarlierRow(t *testing.T) {
	files := types.EgressRedirect{From: "https://files.pythonhosted.org", To: "https://art.corp/api/pypi/files", TokenSecretRef: "tok-a", Ecosystem: "pip"}
	index := types.EgressRedirect{From: "https://pypi.org/simple/", To: "https://art.corp/api/pypi/simple", TokenSecretRef: "tok-b", Ecosystem: "pip"}
	// The earlier row is the companion: the refused index row does not take its place or empty the ecosystem.
	if got := artifactBaseURLs(types.SiteConfig{EgressRedirects: []types.EgressRedirect{files, index}}); got["pip"] != files.To {
		t.Errorf("pip = %q, want the earlier row %q", got["pip"], files.To)
	}
	index.TokenSecretRef, files.TokenSecretRef = "tok-a", "tok-b"
	if got := artifactBaseURLs(types.SiteConfig{EgressRedirects: []types.EgressRedirect{index, files}}); got["pip"] != index.To {
		t.Errorf("pip = %q, want the earlier row %q", got["pip"], index.To)
	}
}

func conflictPair() types.SiteConfig {
	return types.SiteConfig{EgressRedirects: []types.EgressRedirect{
		{From: "https://registry.npmjs.org/", To: "https://art.corp/api/npm/npm-remote/", TokenSecretRef: "tok-a", Ecosystem: "npm"},
		{From: "https://pypi.org/simple/", To: "https://art.corp/api/pypi/pypi-remote/simple", TokenSecretRef: "tok-b", Ecosystem: "pip"},
	}}
}

// The refused row reaches the run's egress as an inert row does: its public hosts are off the allowlist and it
// adds no entry, even where the earlier row is out of scope for the run.
func TestSubstituteArtifactEgress_ConflictingRowIsInert(t *testing.T) {
	sc := conflictPair()
	got := substituteArtifactEgress([]string{"pypi.org", "files.pythonhosted.org", "github.com"}, sc)
	if !reflect.DeepEqual(got, []string{"github.com"}) {
		t.Errorf("a run that reaches only pip = %v, want the public hosts dropped and no mirror entry", got)
	}
	both := substituteArtifactEgress([]string{"registry.npmjs.org", "pypi.org", "github.com"}, sc)
	if !reflect.DeepEqual(both, []string{"github.com", "art.corp:443"}) {
		t.Errorf("a run that reaches both = %v, want the one shared mirror entry from the earlier row", both)
	}
	// With the same credential the second row applies on its own.
	sc.EgressRedirects[1].TokenSecretRef = "tok-a"
	if got := substituteArtifactEgress([]string{"pypi.org"}, sc); !slices.Contains(got, "art.corp:443") {
		t.Errorf("compatible rows: %v, want the mirror entry", got)
	}
}

// Under allow_all_egress the refused row's ecosystem is denied unless an earlier row gives it a mirror.
func TestAppendNetworkRedirectDenials_ConflictingRow(t *testing.T) {
	got := appendNetworkRedirectDenials(nil, conflictPair())
	if !slices.Contains(got, "pypi.org") || !slices.Contains(got, "files.pythonhosted.org") || slices.Contains(got, "registry.npmjs.org") {
		t.Errorf("denials = %v, want pip's public hosts and not npm's", got)
	}
	same := types.SiteConfig{EgressRedirects: []types.EgressRedirect{
		{From: "https://pypi.org/simple/", To: "https://art.corp/api/pypi/simple", TokenSecretRef: "tok-a", Ecosystem: "pip"},
		{From: "https://files.pythonhosted.org", To: "https://art.corp/api/pypi/files", TokenSecretRef: "tok-b", Ecosystem: "pip"},
	}}
	if got := appendNetworkRedirectDenials(nil, same); got != nil {
		t.Errorf("denials = %v, want none: the earlier pip row's mirror stands", got)
	}
}

func conflictServer(secrets ...string) (*Server, *recRecorder) {
	rec := &recRecorder{}
	m := map[string][]byte{}
	for _, n := range secrets {
		m[n] = []byte("tok")
	}
	return &Server{cfg: Config{Store: vetoGrantStore{}, Secrets: &memSecrets{m: m}, Audit: rec, Now: time.Now}}, rec
}

// The dispatch plan and the placement intents read the same answer: a refused row injects nothing, even when the
// earlier row's own token is missing, and the audit row names what was stopped.
func TestPlanAndIntents_ConflictingRowCarriesNoCredential(t *testing.T) {
	sc := conflictPair()
	spec := types.RunPolicySpec{AllowedDomains: []string{"registry.npmjs.org", "pypi.org"}}
	r := httptest.NewRequest(http.MethodPost, "/api/v1/runs", nil)

	// Only the later row's token exists: without the refusal it would be injected for the host.
	s, rec := conflictServer("tok-b")
	plan := s.planArtifactRedirect(context.Background(), types.AgentRun{ID: uuid.New()}, sc, spec.AllowedDomains, nil, "")
	if len(plan.injections) != 0 || len(plan.mitmHosts) != 0 {
		t.Errorf("plan = %+v, want no injection and no MITM host for the refused row", plan)
	}
	if got := len(s.localRedirectIntents(r, spec, sc, nil)); got != 0 {
		t.Errorf("localRedirectIntents = %d, want 0: dispatch refuses the row", got)
	}
	var found bool
	for _, ev := range rec.snapshot() {
		found = found || ev.Action == "run.artifact.redirect" && ev.Outcome == "denied" &&
			strings.Contains(string(ev.Data), "credential_conflict") && strings.Contains(string(ev.Data), "gets no mirror entry")
	}
	if !found {
		t.Errorf("no denied credential_conflict row in %+v", rec.snapshot())
	}

	// The earlier row's token exists: it is injected once, and the refused row adds nothing.
	s, _ = conflictServer("tok-a", "tok-b")
	plan = s.planArtifactRedirect(context.Background(), types.AgentRun{ID: uuid.New()}, sc, spec.AllowedDomains, nil, "")
	if len(plan.injections) != 1 || len(plan.mitmHosts) != 1 {
		t.Errorf("plan = %+v, want the earlier row's single injection", plan)
	}
	if got := len(s.localRedirectIntents(r, spec, sc, nil)); got != 1 {
		t.Errorf("localRedirectIntents = %d, want 1", got)
	}
}

// A row that is not used decides nothing about the checksum database: its setting is never paired with the
// surviving row's mirror. Both rows, both orders and both settings, for the dispatch plan, the env-as-code
// emit (the same two calls) and the reporting.
func TestArtifactGoSumDBOff_OnlyEligibleRowsDecide(t *testing.T) {
	mod := func(off bool, tok string) types.EgressRedirect {
		return types.EgressRedirect{From: "https://proxy.golang.org", To: "https://art.corp/api/go/go-remote", TokenSecretRef: tok, Ecosystem: "go", GoChecksumDBOff: off}
	}
	sum := func(off bool, tok string) types.EgressRedirect {
		return types.EgressRedirect{From: "https://sum.golang.org", To: "https://art.corp/api/go/sumdb", TokenSecretRef: tok, Ecosystem: "go", GoChecksumDBOff: off}
	}
	for name, tc := range map[string]struct {
		rows    []types.EgressRedirect
		off     bool
		reports int // goChecksumDBOffHosts
	}{
		"earlier keeps the check, refused later row says off": {[]types.EgressRedirect{mod(false, "tok-a"), sum(true, "tok-b")}, false, 0},
		"earlier says off, refused later row says on":         {[]types.EgressRedirect{mod(true, "tok-a"), sum(false, "tok-b")}, true, 1},
		"reversed: earlier keeps the check":                   {[]types.EgressRedirect{sum(false, "tok-a"), mod(true, "tok-b")}, false, 0},
		"reversed: earlier says off":                          {[]types.EgressRedirect{sum(true, "tok-a"), mod(false, "tok-b")}, true, 1},
		"same credential: the last row decides, as before":    {[]types.EgressRedirect{mod(true, "tok-a"), sum(false, "tok-a")}, false, 1},
	} {
		sc := types.SiteConfig{EgressRedirects: tc.rows}
		if got := artifactGoSumDBOff(sc); got != tc.off {
			t.Errorf("%s: artifactGoSumDBOff = %v, want %v", name, got, tc.off)
		}
		_, env := hostrules.EmitArtifactConfig(artifactBaseURLs(sc), artifactGoSumDBOff(sc), "")
		if (env["GOSUMDB"] == "off") != tc.off {
			t.Errorf("%s: env-as-code GOSUMDB = %q, want off=%v", name, env["GOSUMDB"], tc.off)
		}
		s, _ := conflictServer("tok-a", "tok-b")
		plan := s.planArtifactRedirect(context.Background(), types.AgentRun{ID: uuid.New()}, sc, []string{"proxy.golang.org", "sum.golang.org"}, nil, "")
		if (plan.env["GOSUMDB"] == "off") != tc.off {
			t.Errorf("%s: dispatch GOSUMDB = %q, want off=%v", name, plan.env["GOSUMDB"], tc.off)
		}
		if got := len(goChecksumDBOffHosts(sc.EgressRedirects)); got != tc.reports {
			t.Errorf("%s: goChecksumDBOffHosts lists %d, want %d", name, got, tc.reports)
		}
	}
}

// Three rows with different scopes: a row refused for its credential reserves no port, so the legitimate row on
// another port is not refused for it; and the second-port refusal itself still holds, in the placement intents too.
func TestDecideRedirects_ConflictIsDecidedBeforeSecondPort(t *testing.T) {
	r1 := types.EgressRedirect{From: "https://registry.npmjs.org/", To: "https://art.corp/api/npm/", TokenSecretRef: "tok-a", Ecosystem: "npm"}     // out of scope for the run
	r2 := types.EgressRedirect{From: "https://pypi.org/simple/", To: "https://art.corp/api/pypi/simple", TokenSecretRef: "tok-b", Ecosystem: "pip"} // in scope, conflicts with r1
	r3 := types.EgressRedirect{From: "https://proxy.golang.org", To: "https://art.corp:8443/api/go/", TokenSecretRef: "tok-b", Ecosystem: "go"}     // in scope, another port
	sc := types.SiteConfig{EgressRedirects: []types.EgressRedirect{r1, r2, r3}}
	spec := types.RunPolicySpec{AllowedDomains: []string{"pypi.org", "proxy.golang.org"}}
	have := artifactRunHostSet(spec.AllowedDomains)

	got := decideRedirects(sc, have)
	if got[0].verdict != redirectUsed || got[1].verdict != redirectConflict || got[2].verdict != redirectUsed {
		t.Fatalf("verdicts = %+v, want used, conflict, used", got)
	}
	out := substituteArtifactEgress(spec.AllowedDomains, sc)
	if !slices.Contains(out, "art.corp:8443") || slices.Contains(out, "art.corp:443") {
		t.Errorf("egress = %v, want the 8443 mirror entry and no 443 entry", out)
	}
	s, _ := conflictServer("tok-a", "tok-b")
	r := httptest.NewRequest(http.MethodPost, "/api/v1/runs", nil)
	if n := len(s.localRedirectIntents(r, spec, sc, nil)); n != 1 {
		t.Errorf("intents = %d, want the one for the 8443 row", n)
	}
	plan := s.planArtifactRedirect(context.Background(), types.AgentRun{ID: uuid.New()}, sc, spec.AllowedDomains, nil, "")
	if len(plan.injections) != 1 || !slices.Contains(plan.mitmHosts, "art.corp:8443") {
		t.Errorf("plan = %+v, want the 8443 row's injection", plan)
	}

	// A legitimate second port of the same credential stays refused, in every reader.
	r3.TokenSecretRef = "tok-a"
	sc = types.SiteConfig{EgressRedirects: []types.EgressRedirect{r1, r3}}
	spec = types.RunPolicySpec{AllowedDomains: []string{"registry.npmjs.org", "proxy.golang.org"}}
	got = decideRedirects(sc, artifactRunHostSet(spec.AllowedDomains))
	if got[1].verdict != redirectSecondPort || got[1].firstPort != 443 {
		t.Fatalf("verdicts = %+v, want the second row refused for its port", got)
	}
	if n := len(s.localRedirectIntents(r, spec, sc, nil)); n != 1 {
		t.Errorf("intents = %d, want only the first row's: dispatch refuses the second port", n)
	}
}
