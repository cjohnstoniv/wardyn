// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"maps"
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

// Two rows of one ecosystem on one origin with different credentials. A refused companion leaves the earlier
// index row's config standing. A refused index leaves the ecosystem with no tool mirror: the earlier companion (a
// download host) does not implement an index, so it never becomes one, yet its own network entry and token stay.
func TestEcosystemMirrorRows_RefusedIndexLeavesNoMirrorAndACompanionNeverBecomesIt(t *testing.T) {
	files := types.EgressRedirect{From: "https://files.pythonhosted.org", To: "https://art.corp/api/pypi/files", TokenSecretRef: "tok-a", Ecosystem: "pip"}
	index := types.EgressRedirect{From: "https://pypi.org/simple/", To: "https://art.corp/api/pypi/simple", TokenSecretRef: "tok-b", Ecosystem: "pip"}
	sc := types.SiteConfig{EgressRedirects: []types.EgressRedirect{files, index}}
	if got, has := artifactBaseURLs(sc)["pip"]; has {
		t.Errorf("pip = %q, want no mirror: the configured index is refused", got)
	}
	// The companion keeps what it had: the host is allowed for a run that reaches pip, with its token.
	if got := substituteArtifactEgress([]string{"pypi.org"}, sc); !slices.Contains(got, "art.corp:443") {
		t.Errorf("egress = %v, want the earlier row's mirror entry", got)
	}
	s, _ := conflictServer("tok-a", "tok-b")
	plan := s.planArtifactRedirect(context.Background(), types.AgentRun{ID: uuid.New()}, sc, []string{"pypi.org"}, nil, "")
	if len(plan.injections) != 1 || plan.configB64 != "" {
		t.Errorf("plan = %+v, want the companion's one injection and no pip config", plan)
	}
	// The earlier row is the index: the refused companion changes nothing.
	index.TokenSecretRef, files.TokenSecretRef = "tok-a", "tok-b"
	if got := artifactBaseURLs(types.SiteConfig{EgressRedirects: []types.EgressRedirect{index, files}}); got["pip"] != index.To {
		t.Errorf("pip = %q, want the earlier index row %q", got["pip"], index.To)
	}
	// No index configured at all: the legacy fallback, the last row, is unchanged.
	files.TokenSecretRef = "tok-a"
	if got := artifactBaseURLs(types.SiteConfig{EgressRedirects: []types.EgressRedirect{files}}); got["pip"] != files.To {
		t.Errorf("pip = %q, want the legacy fallback %q", got["pip"], files.To)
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
	got := appendNetworkRedirectDenials(nil, conflictPair(), nil)
	if !slices.Contains(got, "pypi.org") || !slices.Contains(got, "files.pythonhosted.org") || slices.Contains(got, "registry.npmjs.org") {
		t.Errorf("denials = %v, want pip's public hosts and not npm's", got)
	}
	same := types.SiteConfig{EgressRedirects: []types.EgressRedirect{
		{From: "https://pypi.org/simple/", To: "https://art.corp/api/pypi/simple", TokenSecretRef: "tok-a", Ecosystem: "pip"},
		{From: "https://files.pythonhosted.org", To: "https://art.corp/api/pypi/files", TokenSecretRef: "tok-b", Ecosystem: "pip"},
	}}
	if got := appendNetworkRedirectDenials(nil, same, nil); got != nil {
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
	if got := redirectIntentCount(t, s, r, spec, sc); got != 0 {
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
	if got := redirectIntentCount(t, s, r, spec, sc); got != 1 {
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
	// off is the raw setting of the last used go row; emitted is what is written: a run with no go mirror (the
	// index row refused, the companion kept) writes no GOSUMDB at all, whatever the raw setting.
	for name, tc := range map[string]struct {
		rows    []types.EgressRedirect
		off     bool
		emitted string // "on", "off" or "none"
		reports int    // goChecksumDBOffHosts
	}{
		"earlier keeps the check, refused later row says off": {[]types.EgressRedirect{mod(false, "tok-a"), sum(true, "tok-b")}, false, "on", 0},
		"earlier says off, refused later row says on":         {[]types.EgressRedirect{mod(true, "tok-a"), sum(false, "tok-b")}, true, "off", 1},
		"reversed: the index is refused, no go mirror":        {[]types.EgressRedirect{sum(false, "tok-a"), mod(true, "tok-b")}, false, "none", 0},
		"reversed, companion says off: still no go mirror":    {[]types.EgressRedirect{sum(true, "tok-a"), mod(false, "tok-b")}, true, "none", 1},
		"same credential: the last row decides, as before":    {[]types.EgressRedirect{mod(true, "tok-a"), sum(false, "tok-a")}, false, "on", 1},
	} {
		sc := types.SiteConfig{EgressRedirects: tc.rows}
		if got := artifactGoSumDBOff(sc); got != tc.off {
			t.Errorf("%s: artifactGoSumDBOff = %v, want %v", name, got, tc.off)
		}
		emitted := func(env map[string]string) string {
			switch v := env["GOSUMDB"]; {
			case v == "":
				return "none"
			case v == "off":
				return "off"
			}
			return "on"
		}
		_, env := hostrules.EmitArtifactConfig(artifactBaseURLs(sc), artifactGoSumDBOff(sc), "")
		if got := emitted(env); got != tc.emitted {
			t.Errorf("%s: env-as-code GOSUMDB = %q (%s), want %s", name, env["GOSUMDB"], got, tc.emitted)
		}
		s, _ := conflictServer("tok-a", "tok-b")
		plan := s.planArtifactRedirect(context.Background(), types.AgentRun{ID: uuid.New()}, sc, []string{"proxy.golang.org", "sum.golang.org"}, nil, "")
		if got := emitted(plan.env); got != tc.emitted {
			t.Errorf("%s: dispatch GOSUMDB = %q (%s), want %s", name, plan.env["GOSUMDB"], got, tc.emitted)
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
	if n := redirectIntentCount(t, s, r, spec, sc); n != 1 {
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
	if n := redirectIntentCount(t, s, r, spec, sc); n != 1 {
		t.Errorf("intents = %d, want only the first row's: dispatch refuses the second port", n)
	}
}

// A run's dispatch emits tool config and GOSUMDB from the run's own verdicts, not the stored rows alone: a row
// refused on this run (a second port) supplies neither a mirror nor a GOSUMDB setting. A generic workspace export
// has no run and keeps the site-level selection.
func TestPlanArtifactRedirect_ToolConfigAndGoSumDBFollowTheRunsVerdicts(t *testing.T) {
	goIndex := types.EgressRedirect{From: "https://proxy.golang.org", To: "https://art.corp/api/go/go-remote", TokenSecretRef: "tok-a", Ecosystem: "go"}
	goSum := types.EgressRedirect{From: "https://sum.golang.org", To: "https://art.corp:8443/api/go/sumdb", TokenSecretRef: "tok-a", Ecosystem: "go", GoChecksumDBOff: true}
	spec := []string{"proxy.golang.org", "sum.golang.org"}
	s, _ := conflictServer("tok-a")

	// The last go row is refused on this run (another port of the host): it cannot turn the check off for the
	// surviving mirror. Site-level, with no run, it would.
	sc := types.SiteConfig{EgressRedirects: []types.EgressRedirect{goIndex, goSum}}
	plan := s.planArtifactRedirect(context.Background(), types.AgentRun{ID: uuid.New()}, sc, spec, nil, "")
	if plan.env["GOPROXY"] != goIndex.To || plan.env["GOSUMDB"] == "off" {
		t.Errorf("dispatch env = %v, want the index mirror and the checksum database on", plan.env)
	}
	if !artifactGoSumDBOff(sc) {
		t.Errorf("site-level GOSUMDB off = false, want true: with no run the stored rows alone decide")
	}

	// The index row is the one refused on this run: no go mirror is emitted at all, not the companion's.
	companion := goSum
	companion.To = "https://art.corp/api/go/sumdb"
	index := goIndex
	index.To = "https://art.corp:8443/api/go/go-remote"
	sc = types.SiteConfig{EgressRedirects: []types.EgressRedirect{companion, index}}
	plan = s.planArtifactRedirect(context.Background(), types.AgentRun{ID: uuid.New()}, sc, spec, nil, "")
	if len(plan.env) != 0 {
		t.Errorf("dispatch env = %v, want none: the run refuses the go index row", plan.env)
	}
	if got := artifactBaseURLs(sc)["go"]; got != index.To {
		t.Errorf("site-level go mirror = %q, want %q", got, index.To)
	}
}

// The setup report states the effective checksum-database state: the last used go row decides it, and no go mirror
// means no GOSUMDB is emitted. The audit's list stays the configured flags of used rows.
func TestSetupReportsTheEffectiveGoSumDBState(t *testing.T) {
	idx := func(off bool) types.EgressRedirect {
		return types.EgressRedirect{From: "https://proxy.golang.org", To: "https://go-mirror.corp/repo", Ecosystem: "go", GoChecksumDBOff: off}
	}
	sum := func(off bool) types.EgressRedirect {
		return types.EgressRedirect{From: "https://sum.golang.org", To: "https://go-mirror.corp/sumdb", Ecosystem: "go", GoChecksumDBOff: off}
	}
	refused := func() []types.EgressRedirect { // the index row conflicts with the earlier companion's origin
		c, i := sum(true), idx(false)
		c.TokenSecretRef, i.TokenSecretRef, i.To = "tok-a", "tok-b", c.To
		return []types.EgressRedirect{c, i}
	}
	for name, tc := range map[string]struct {
		rows       []types.EgressRedirect
		warn       bool
		configured int
	}{
		"an earlier off row, a later on row: verification is on":  {[]types.EgressRedirect{idx(true), sum(false)}, false, 1},
		"an earlier on row, a later off row: verification is off": {[]types.EgressRedirect{idx(false), sum(true)}, true, 1},
		"the only row is off": {[]types.EgressRedirect{idx(true)}, true, 1},
		"a refused index leaves no go mirror to turn the check off for": {refused(), false, 1},
	} {
		sc := types.SiteConfig{EgressRedirects: tc.rows}
		chk := artifactRepoCheck(sc)
		if strings.Contains(chk.Detail, "checksum-database verification is OFF") != tc.warn {
			t.Errorf("%s: setup = %+v, want the checksum warning = %v", name, chk, tc.warn)
		}
		if tc.warn && !strings.Contains(chk.Detail, "go-mirror.corp/repo") {
			t.Errorf("%s: the warning does not name the go mirror: %q", name, chk.Detail)
		}
		if got := len(goChecksumDBOffHosts(sc.EgressRedirects)); got != tc.configured {
			t.Errorf("%s: configured off rows = %d, want %d", name, got, tc.configured)
		}
	}
}

// Inverse flags, with the setting depending on the run: the first go row opts out, the last leaves the check on
// but is refused for its port on a run that reaches the Go registries. Dispatch turns the check off for such a
// run, so setup says so, naming the redirect that sets the flag, which is not the mirror's.
func TestSetupWarnsWhenOnlyARunsVerdictsTurnTheCheckOff(t *testing.T) {
	first := types.EgressRedirect{From: "https://proxy.golang.org", To: "https://art.corp/api/go/go-remote", TokenSecretRef: "tok-a", Ecosystem: "go", GoChecksumDBOff: true}
	last := types.EgressRedirect{From: "https://sum.golang.org", To: "https://art.corp:8443/api/go/sumdb", TokenSecretRef: "tok-a", Ecosystem: "go"}
	sc := types.SiteConfig{EgressRedirects: []types.EgressRedirect{first, last}}
	if artifactGoSumDBOff(sc) {
		t.Fatal("site-level GOSUMDB is off, want on: the last row, which leaves the check on, decides")
	}
	s, _ := conflictServer("tok-a")
	plan := s.planArtifactRedirect(context.Background(), types.AgentRun{ID: uuid.New()}, sc, []string{"proxy.golang.org", "sum.golang.org"}, nil, "")
	if plan.env["GOSUMDB"] != "off" {
		t.Fatalf("dispatch GOSUMDB = %q, want off: the last row is refused on this run", plan.env["GOSUMDB"])
	}
	chk := artifactRepoCheck(sc)
	if chk.Status != "warn" || !strings.Contains(chk.Detail, "set by the go redirect from https://proxy.golang.org") ||
		!strings.Contains(chk.Detail, "on a run that reaches only the Go registries") || !strings.Contains(chk.Detail, first.To) ||
		!strings.Contains(chk.Fix, "https://proxy.golang.org") {
		t.Errorf("setup = %+v, want a warning that names the redirect setting the flag and the kind of run", chk)
	}
}

// Which rows a run uses is not monotone in the registries it reaches, so the three kinds of run setup reads can
// all say "on" while a run in between has the check off. Setup then warns that it may be off depending on run
// egress and names every go row that sets the flag; dispatch is the reference for each case.
func TestSetupWarnsWhenAnIntermediateRunMayTurnTheCheckOff(t *testing.T) {
	row := func(from, to, eco string, off bool) types.EgressRedirect {
		return types.EgressRedirect{From: from, To: to, TokenSecretRef: "tok-a", Ecosystem: eco, GoChecksumDBOff: off}
	}
	for name, tc := range map[string]struct {
		rows      []types.EgressRedirect
		run       []string // a run between the kinds setup reads
		wantFrom  string   // the go redirect that sets the flag
		wantProxy string
	}{
		"four rows: a go index on one port, a checksum row on another host's port": {
			rows: []types.EgressRedirect{
				row("https://registry.npmjs.org", "https://a.corp:443/api/npm", "npm", false),
				row("https://pypi.org", "https://b.corp:443/api/pypi", "pip", false),
				row("https://proxy.golang.org", "https://b.corp:8443/api/go", "go", true),
				row("https://sum.golang.org", "https://a.corp:8443/api/sumdb", "go", false),
			},
			run:       []string{"registry.npmjs.org", "proxy.golang.org", "sum.golang.org"},
			wantFrom:  "https://proxy.golang.org",
			wantProxy: "https://b.corp:8443/api/go",
		},
		"five rows across ecosystems, every row on one host": {
			rows: []types.EgressRedirect{
				row("https://pypi.org", "https://h.corp:8443/api/pypi", "pip", false),
				row("https://registry.npmjs.org", "https://h.corp:443/api/npm", "npm", false),
				row("https://gocenter.io", "https://h.corp:8443/api/gocenter", "go", false),
				row("https://proxy.golang.org", "https://h.corp:443/api/go", "go", true),
				row("https://sum.golang.org", "https://h.corp:8443/api/sumdb", "go", false),
			},
			run:       []string{"registry.npmjs.org", "proxy.golang.org", "sum.golang.org"},
			wantFrom:  "https://proxy.golang.org",
			wantProxy: "https://h.corp:443/api/go",
		},
	} {
		sc := types.SiteConfig{EgressRedirects: tc.rows}
		s, _ := conflictServer("tok-a")
		plan := s.planArtifactRedirect(context.Background(), types.AgentRun{ID: uuid.New()}, sc, tc.run, nil, "")
		if plan.env["GOPROXY"] != tc.wantProxy || plan.env["GOSUMDB"] != "off" {
			t.Fatalf("%s: dispatch env = %v, want GOPROXY %s and GOSUMDB off", name, plan.env, tc.wantProxy)
		}
		for _, o := range effectiveGoSumDBOffSettings(sc) {
			if !o.Unresolved || len(o.Scopes) != 0 {
				t.Errorf("%s: setting %+v, want only unresolved ones: none of the three kinds of run turns the check off", name, o)
			}
		}
		chk := artifactRepoCheck(sc)
		if chk.Status != "warn" || !strings.Contains(chk.Detail, "may be off depending on run egress") ||
			!strings.Contains(chk.Detail, "may be off depending on run egress; check go_checksum_db_off on the redirect from "+tc.wantFrom+".") ||
			strings.Contains(chk.Detail, "https://sum.golang.org") || strings.Contains(chk.Detail, tc.wantProxy) ||
			chk.Fix != "Ensure the mirror proxies /sumdb/sum.golang.org, then clear go_checksum_db_off on the go redirect from "+tc.wantFrom+"." {
			t.Errorf("%s: setup = %+v, want the conservative warning naming %s", name, chk, tc.wantFrom)
		}
	}
}

// An unrelated unusable redirect does not hide the checksum-database finding: both are stated, each with its fix.
func TestSetupStatesTheChecksumDBBesideAnInertRedirect(t *testing.T) {
	inertPip := types.EgressRedirect{From: "https://pypi.org/simple/", To: "https://user:pw@art.corp/api/pypi/simple", Ecosystem: "pip"}
	goIndex := types.EgressRedirect{From: "https://proxy.golang.org", To: "https://go-mirror.corp/repo", Ecosystem: "go", GoChecksumDBOff: true}
	chk := artifactRepoCheck(types.SiteConfig{EgressRedirects: []types.EgressRedirect{inertPip, goIndex}})
	if chk.Status != "warn" || !strings.Contains(chk.Detail, "1 stored redirect(s) have userinfo") ||
		!strings.Contains(chk.Detail, "Go checksum-database verification is OFF") || !strings.Contains(chk.Detail, goIndex.To) ||
		!strings.Contains(chk.Fix, "Save each such redirect again") || !strings.Contains(chk.Fix, "clear go_checksum_db_off on the go redirect from https://proxy.golang.org") {
		t.Errorf("setup = %+v, want both the unusable redirect and the checksum database stated, with both fixes", chk)
	}
	// Alone, the unusable redirect is unchanged: no checksum text.
	chk = artifactRepoCheck(types.SiteConfig{EgressRedirects: []types.EgressRedirect{inertPip}})
	if chk.Status != "warn" || strings.Contains(chk.Detail, "checksum") || strings.Contains(chk.Fix, "go_checksum_db_off") {
		t.Errorf("setup = %+v, want only the unusable-redirect warning", chk)
	}
}

// The denial of a refused row's public hosts and the run's tool mirror are one decision: the site has an index
// mirror, but this run refuses it for a second port, so a conflicting companion's public hosts are denied too.
func TestAppendNetworkRedirectDenials_UsesTheRunsMirror(t *testing.T) {
	npm := types.EgressRedirect{From: "https://registry.npmjs.org/", To: "https://art.corp/api/npm/", TokenSecretRef: "tok-a", Ecosystem: "npm"}
	index := types.EgressRedirect{From: "https://pypi.org/simple/", To: "https://art.corp:8443/api/pypi/simple", TokenSecretRef: "tok-a", Ecosystem: "pip"}
	files := types.EgressRedirect{From: "https://files.pythonhosted.org", To: "https://art.corp:8443/api/pypi/files", TokenSecretRef: "tok-b", Ecosystem: "pip"}
	sc := types.SiteConfig{EgressRedirects: []types.EgressRedirect{npm, index, files}}
	run := []string{"registry.npmjs.org", "pypi.org", "files.pythonhosted.org"}
	if got := artifactBaseURLs(sc)["pip"]; got != index.To {
		t.Fatalf("site-level pip mirror = %q, want %q", got, index.To)
	}
	// Site-only: the index is a mirror, so the conflicting companion adds no denial.
	if got := appendNetworkRedirectDenials(nil, sc, nil); got != nil {
		t.Errorf("without a run the denials = %v, want none", got)
	}
	// This run: the index is refused for its port (npm holds 443), so there is no pip mirror and pip's public
	// hosts are denied, which an allow-all policy needs since subtracting them from the allowlist revokes nothing.
	got := appendNetworkRedirectDenials(nil, sc, run)
	if !slices.Contains(got, "pypi.org") || !slices.Contains(got, "files.pythonhosted.org") || slices.Contains(got, "registry.npmjs.org") {
		t.Errorf("the run's denials = %v, want pip's public hosts and not npm's", got)
	}
	s, _ := conflictServer("tok-a", "tok-b")
	plan := s.planArtifactRedirect(context.Background(), types.AgentRun{ID: uuid.New()}, sc, run, nil, "")
	if strings.Contains(plan.configB64, ".config/pip/pip.conf") {
		t.Errorf("the run writes a pip config although the denial says it has no pip mirror: %q", plan.configB64)
	}
}

// redirectIntentCount is how many redirect credential intents placement reads for spec; a refusal fails the test.
func redirectIntentCount(t *testing.T, s *Server, r *http.Request, spec types.RunPolicySpec, sc types.SiteConfig) int {
	t.Helper()
	intents, ref := s.localRedirectIntents(r, spec, sc, nil)
	if ref != nil {
		t.Fatalf("localRedirectIntents refused: %+v", ref.body)
	}
	return len(intents)
}

// A row refused for another row's token is reported as refused: the setup report does not count its token,
// and the redirect Test answers the refusal without launching a probe.
func TestRefusedRedirectIsNotReportedAsWorking(t *testing.T) {
	sc := types.SiteConfig{EgressRedirects: []types.EgressRedirect{
		{From: "https://registry.npmjs.org/", To: "https://art.corp/api/npm/npm-remote/", TokenSecretRef: "tok-a", Ecosystem: "npm"},
		{From: "https://pypi.org/simple/", To: "https://art.corp/api/pypi/pypi-remote/simple", TokenSecretRef: "tok-b", Ecosystem: "pip"},
	}}
	chk := artifactRepoCheck(sc)
	if chk.Status != "warn" || !strings.Contains(chk.Detail, "1 with a token configured.") || !strings.Contains(chk.Detail, "1 redirect(s) carry a different token") {
		t.Errorf("setup check = %+v", chk)
	}
	fr := &probeFakeRunner{exitCode: 0}
	srv, _ := newProbeHarness(t, sc, fr)
	w := do(t, srv, http.MethodPost, "/api/v1/site-config/test-redirect", adminToken, `{"from":"https://pypi.org/simple/"}`)
	if w.Code != http.StatusUnprocessableEntity || errorReasonOf(w.Body.String()) != "egress_redirect_refused" {
		t.Fatalf("test-redirect = %d %s, want 422 egress_redirect_refused", w.Code, w.Body.String())
	}
	fr.mu.Lock()
	defer fr.mu.Unlock()
	if fr.lastSpec.RunID != uuid.Nil {
		t.Error("a refused row launched a probe")
	}
}

// A token row on a second port of a mirror host: refused on every run that reaches its public hosts, the setup report
// warns and does not count its token; refused only beside an earlier row, the report says so and stays informational.
func TestSetupReportsSecondPortRefusals(t *testing.T) {
	row := func(from, to, eco string) types.EgressRedirect {
		return types.EgressRedirect{From: from, To: to, TokenSecretRef: "tok-a", Ecosystem: eco}
	}
	files := row("https://files.pythonhosted.org", "https://art.corp:8443/pypi/files", "pip")
	index := row("https://pypi.org/simple/", "https://art.corp:9443/pypi/simple", "pip")
	npm443 := row("https://registry.npmjs.org", "https://art.corp/npm", "npm")
	npm9443 := row("https://registry.npmjs.org", "https://art.corp:9443/npm", "npm")
	const always, some = "refused on every run", "a run that also uses the earlier redirect refuses them"
	for name, tc := range map[string]struct {
		rows   []types.EgressRedirect
		losses map[int]bool
		status string
		want   []string
		absent []string
	}{
		"two rows of one ecosystem":    {[]types.EgressRedirect{files, index}, map[int]bool{1: true}, "warn", []string{" 1 redirect(s) with a token name", always, "1 with a token configured."}, []string{some}},
		"rows of two ecosystems":       {[]types.EgressRedirect{npm443, index}, map[int]bool{1: false}, "info", []string{some, "2 with a token configured."}, []string{always}},
		"an earlier row can reopen it": {[]types.EgressRedirect{npm9443, files, index}, map[int]bool{1: false, 2: false}, "info", []string{" 2 redirect(s) with a token name", some}, []string{always}},
		"one port":                     {[]types.EgressRedirect{npm9443, index}, map[int]bool{}, "info", []string{"2 with a token configured."}, []string{always, some}},
	} {
		sc := types.SiteConfig{EgressRedirects: tc.rows}
		if got := secondPortLosses(sc); !maps.Equal(got, tc.losses) {
			t.Errorf("%s: losses = %v, want %v", name, got, tc.losses)
		}
		chk := artifactRepoCheck(sc)
		if chk.Status != tc.status {
			t.Errorf("%s: status = %q, want %q", name, chk.Status, tc.status)
		}
		for _, w := range tc.want {
			if !strings.Contains(chk.Detail, w) {
				t.Errorf("%s: detail %q lacks %q", name, chk.Detail, w)
			}
		}
		for _, w := range tc.absent {
			if strings.Contains(chk.Detail, w) {
				t.Errorf("%s: detail %q says %q", name, chk.Detail, w)
			}
		}
	}
}
