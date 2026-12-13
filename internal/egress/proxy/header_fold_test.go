// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"bytes"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/adoscope"
	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/headerfold"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// punctuationSpellings is a header name with each '-' written as '_', '.', '~' and '+', in the
// name's own case and in lower case.
func punctuationSpellings(name string) []string {
	var out []string
	for _, sep := range []string{"_", ".", "~", "+"} {
		s := strings.ReplaceAll(name, "-", sep)
		out = append(out, s, strings.ToLower(s))
	}
	return out
}

// A server may read '_' or another punctuation byte as '-', so a credential header written that way
// must go the same as its hyphen spelling. Every name in the fixed list is covered, so a name added
// later is too.
func TestStripSandboxCredentialsPunctuationSpellings(t *testing.T) {
	for _, name := range strippedCredentialHeaders {
		for _, spelling := range punctuationSpellings(name) {
			h := http.Header{}
			h[spelling] = []string{"sandbox"} // a raw key: Set would canonicalise it
			h.Set("X-Keep", "kept")
			stripSandboxCredentials(h, "")
			if _, ok := h[spelling]; ok {
				t.Errorf("%q survived stripSandboxCredentials", spelling)
			}
			if h.Get("X-Keep") != "kept" {
				t.Errorf("an unrelated header was removed while stripping %q", spelling)
			}
		}
	}

	for _, spelling := range append(punctuationSpellings("X-Custom-Auth"), "X-Custom-Auth") {
		h := http.Header{}
		h[spelling] = []string{"sandbox"}
		stripSandboxCredentials(h, "X-Custom-Auth")
		if _, ok := h[spelling]; ok {
			t.Errorf("owned header spelling %q survived", spelling)
		}
	}

	h := http.Header{}
	for _, k := range []string{"X-App-Header", "X.App.Header", "X_App_Header"} {
		h[k] = []string{"a"}
	}
	stripSandboxCredentials(h, "X-Custom-Auth")
	for _, k := range []string{"X-App-Header", "X.App.Header", "X_App_Header"} {
		if _, ok := h[k]; !ok {
			t.Errorf("%q is no credential header and was removed", k)
		}
	}
}

// On a gateway host every sandbox header under a routing prefix goes, ignoring punctuation and case.
// The owned header is kept by its exact name only: another spelling of it would not be overwritten.
func TestStripGatewayRoutingHeadersPunctuationSpellings(t *testing.T) {
	const gw = "portkey.corp.test"
	p := newProxy(Options{
		RunID:        uuid.New(),
		Policy:       CompilePolicy(types.RunPolicySpec{AllowedDomains: []string{gw}}),
		LLMUpstreams: map[string]string{anthropicHost: "https://" + gw + "/v1"},
	})

	routing := []string{
		"x_portkey_config", "X_Portkey_Provider", "x-portkey_api-key", "x.portkey.config",
		"X~Portkey~Provider", "x+portkey+api+key", "X-Portkey-Custom-Host", "x_portkey_Owned", "X.Portkey.Owned",
	}
	h := http.Header{}
	for _, k := range routing {
		h[k] = []string{"sandbox"}
	}
	h.Set("X-Portkey-Owned", "rule")
	h.Set("Content-Type", "application/json")
	h["X_App_Header"] = []string{"a"}
	p.stripGatewayRoutingHeaders(h, gw, "X-Portkey-Owned")

	for _, k := range routing {
		if _, ok := h[k]; ok {
			t.Errorf("%q survived on a gateway host", k)
		}
	}
	if h.Get("X-Portkey-Owned") != "rule" {
		t.Error("the exact owned header was removed")
	}
	if h.Get("Content-Type") == "" || rawEntry(h, "X_App_Header") == nil {
		t.Error("a header outside the routing prefixes was removed")
	}

	other := http.Header{}
	other["x_portkey_config"] = []string{"sandbox"}
	p.stripGatewayRoutingHeaders(other, "other.example", "")
	if rawEntry(other, "x_portkey_config") == nil {
		t.Error("a host that is no gateway had a header removed")
	}
}

// foldedProxy is a proxy whose Anthropic upstream is the gateway host gw, with extra headers set on it
// and, when route is true, one identity route (so stripGatewayHeaders acts).
func foldedProxy(gw string, extra map[string]map[string]string, route bool) *Proxy {
	inj := staticInj(nil)
	inj.setLLMHeaders(extra)
	o := Options{
		RunID:        uuid.New(),
		Policy:       CompilePolicy(types.RunPolicySpec{AllowedDomains: []string{gw}}),
		Injector:     inj,
		LLMUpstreams: map[string]string{anthropicHost: "https://" + gw + "/v1"},
	}
	p := newProxy(o)
	if route {
		p.gatewayRoutes = []GatewayIdentityRoute{{}}
	}
	return p
}

// The proxy's own identity and call-id headers are its to set: a sandbox spelling that differs only in
// punctuation or case is removed too, and it runs before the proxy sets its own (llm_routes.go and
// plain_lane.go strip first; attachGatewayIdentity sets afterwards).
func TestStripGatewayHeadersPunctuationSpellings(t *testing.T) {
	p := foldedProxy("gw.corp.test", nil, true)
	for _, name := range []string{gatewayIdentityHeader, gatewayCallIDHeader} {
		for _, spelling := range punctuationSpellings(name) {
			h := http.Header{}
			h[spelling] = []string{"sandbox"}
			h["X-Wardyn-Identity-Extra"] = []string{"kept"}
			h.Set("X-Keep", "kept")
			p.stripGatewayHeaders(h)
			if _, ok := h[spelling]; ok {
				t.Errorf("%q survived stripGatewayHeaders", spelling)
			}
			if h.Get("X-Keep") != "kept" || h.Get("X-Wardyn-Identity-Extra") != "kept" {
				t.Errorf("an unrelated header was removed while stripping %q", spelling)
			}
		}
	}
	// No route: nothing changes.
	h := http.Header{"x_wardyn_identity": {"sandbox"}}
	foldedProxy("gw.corp.test", nil, false).stripGatewayHeaders(h)
	if rawEntry(h, "x_wardyn_identity") == nil {
		t.Error("a run with no route had a header removed")
	}
}

func TestStripSandboxRequestIDsPunctuationSpellings(t *testing.T) {
	for _, name := range []string{"Request-Id", "X-Request-Id", "X-Amzn-Requestid"} {
		for _, spelling := range punctuationSpellings(name) {
			h := http.Header{}
			h[spelling] = []string{"sandbox"}
			h.Set("X-Keep", "kept")
			stripSandboxRequestIDs(h)
			if _, ok := h[spelling]; ok {
				t.Errorf("%q survived stripSandboxRequestIDs", spelling)
			}
			if h.Get("X-Keep") != "kept" {
				t.Errorf("an unrelated header was removed while stripping %q", spelling)
			}
		}
	}
}

// A configured extra header replaces every sandbox spelling of its name; the header the credential rule
// owns is never replaced in any spelling.
func TestApplyExtraHeadersReplacesPunctuationSpellings(t *testing.T) {
	const gw = "gw.corp.test"
	p := foldedProxy(gw, map[string]map[string]string{gw: {"X-Team": "platform", "X-Owned": "extra"}}, false)
	h := http.Header{}
	for _, k := range append(punctuationSpellings("X-Team"), "X-Team") {
		h[k] = []string{"sandbox"}
	}
	h["X.Teammate"] = []string{"kept"}
	h["X-Owned"] = []string{"brokered"}
	p.applyExtraHeaders(h, gw, 443, true, "X_Owned")
	var team []string
	for k, v := range h {
		if headerfold.Fold(k) == "xteam" {
			team = append(team, k+"="+strings.Join(v, ","))
		}
	}
	if len(team) != 1 || team[0] != "X-Team=platform" {
		t.Errorf("X-Team spellings after applyExtraHeaders = %v, want only X-Team=platform", team)
	}
	if rawEntry(h, "X.Teammate") == nil {
		t.Error("an unrelated header was removed")
	}
	if got := h["X-Owned"]; len(got) != 1 || got[0] != "brokered" {
		t.Errorf("the owned header = %v, want it left as the rule set it", got)
	}
}

// captureSlogDuring runs fn with a temporary slog default and returns what it logged.
func captureSlogDuring(t *testing.T, fn func()) string {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer slog.SetDefault(prev)
	fn()
	return buf.String()
}

// When an admin saves a provider, a name that is reserved once punctuation is ignored is refused.
func TestReservedExtraHeaderIgnoresPunctuation(t *testing.T) {
	for _, name := range []string{"Content_Type", "content.type", "X_Wardyn_Identity", "X.Wardyn.Run", "Au_thorization",
		"Proxy_Authorization", "Transfer~Encoding", "X_Api_Key", "X.Original.URL", "X_HTTP_Method_Override", "X_Password", "x.api.key", "x_portkey_api_key"} {
		if ReservedExtraHeader(name) == nil {
			t.Errorf("ReservedExtraHeader(%q) = nil, want a refusal", name)
		}
	}
	if err := ReservedExtraHeader("X.Gateway.Pass", "X-Gateway-Pass"); err == nil {
		t.Error("a provider's own credential header in another spelling was accepted")
	}
	for _, name := range []string{"X_Team", "x.team", "X-Portkey-Provider", "x_portkey_provider", "X-Teams",
		"Pass-Word", "Pass_Word", "X-Sec-Retry", "X-Stack-Eyes", "X.To.Ken", "x_au_th"} {
		if err := ReservedExtraHeader(name); err != nil {
			t.Errorf("ReservedExtraHeader(%q) = %v, want it accepted", name, err)
		}
	}
}

// A config stored before this rule is never refused for such a name: it loads, the extra is skipped with one
// warning at load, and the request keeps its real header.
func TestStoredReservedExtraHeaderLoadsAndIsSkipped(t *testing.T) {
	const gw = portkeyGatewayHost
	gwUp := map[string]string{anthropicHost: "https://" + gw + "/v1"}
	stored := map[string]string{"Content_Type": "text/plain", "X_Wardyn_Identity": "x", "Au_thorization": "x", "X-Team": "platform"}
	raw := llmHeadersConfig(t, gwUp, map[string]map[string]string{gw: stored})
	cfg, err := LoadConfigBytes(raw)
	if err != nil {
		t.Fatalf("LoadConfigBytes = %v, want a stored config accepted", err)
	}
	var p *Proxy
	logged := captureSlogDuring(t, func() { p = foldedProxy(gw, cfg.LLMHeaders, false) })
	if got := strings.Count(logged, "extra gateway header is skipped"); got != 3 {
		t.Errorf("%d skip warnings at load, want one per skipped extra (3):\n%s", got, logged)
	}
	for i := 0; i < 3; i++ { // requests never log it again
		logged = captureSlogDuring(t, func() {
			h := http.Header{"Content-Type": {"application/json"}, "X-Wardyn-Identity": {"real"}, "Authorization": {"Bearer real"}}
			p.applyExtraHeaders(h, gw, 443, true, "")
			if h.Get("Content-Type") != "application/json" || h.Get("X-Wardyn-Identity") != "real" || h.Get("Authorization") != "Bearer real" {
				t.Errorf("a real header was replaced: %v", h)
			}
			if h.Get("X-Team") != "platform" {
				t.Errorf("the allowed extra was not set: %v", h)
			}
			for k := range h {
				if strings.Contains(k, "_") {
					t.Errorf("a skipped extra was set as %q", k)
				}
			}
		})
		if logged != "" {
			t.Errorf("a request logged %q", logged)
		}
	}
	// The exact-name rule still refuses what it always refused.
	bad := llmHeadersConfig(t, gwUp, map[string]map[string]string{gw: {"content-type": "x"}})
	if _, err := LoadConfigBytes(bad); err == nil {
		t.Error("a lower-case Content-Type extra loaded")
	}
}

// Two extras that differ only in punctuation: the first in sorted order of the raw names is kept, whatever
// the map order, and the other is skipped with a warning.
func TestExtraHeadersDuplicateByFoldIsDeterministic(t *testing.T) {
	const gw = "gw.corp.test"
	for i := 0; i < 100; i++ {
		var p *Proxy
		logged := captureSlogDuring(t, func() {
			p = foldedProxy(gw, map[string]map[string]string{gw: {"X_Team": "b", "X-Team": "a", "x.team": "c"}}, false)
		})
		h := http.Header{}
		p.applyExtraHeaders(h, gw, 443, true, "")
		if len(h) != 1 || h.Get("X-Team") != "a" {
			t.Fatalf("run %d: headers = %v, want only X-Team=a", i, h)
		}
		if got := strings.Count(logged, "another header with the same name"); got != 2 {
			t.Fatalf("run %d: %d duplicate warnings, want 2:\n%s", i, got, logged)
		}
	}
}

// A stored extra named like an override header with other punctuation loaded before the override check
// ignored all punctuation: it still loads, is skipped at startup with one warning, and no such header is
// sent. A name the older check matched is still refused at load.
func TestStoredOverrideNamedExtraHeaderLoadsAndIsSkipped(t *testing.T) {
	const gw = portkeyGatewayHost
	gwUp := map[string]string{anthropicHost: "https://" + gw + "/v1"}
	stored := map[string]string{"X.HTTP.Method.Override": "DELETE", "X.Original.URL": "/admin", "X-Team": "platform"}
	cfg, err := LoadConfigBytes(llmHeadersConfig(t, gwUp, map[string]map[string]string{gw: stored}))
	if err != nil {
		t.Fatalf("LoadConfigBytes = %v, want a stored config accepted", err)
	}
	var p *Proxy
	logged := captureSlogDuring(t, func() { p = foldedProxy(gw, cfg.LLMHeaders, false) })
	if got := strings.Count(logged, "extra gateway header is skipped"); got != 2 {
		t.Errorf("%d skip warnings at load, want one per skipped extra (2):\n%s", got, logged)
	}
	h := http.Header{}
	p.applyExtraHeaders(h, gw, 443, true, "")
	if len(h) != 1 || h.Get("X-Team") != "platform" {
		t.Errorf("headers = %v, want only X-Team=platform", h)
	}
	for _, name := range []string{"X-HTTP-Method-Override", "X_Original_URL", "x-original-url"} {
		_, err := LoadConfigBytes(llmHeadersConfig(t, gwUp, map[string]map[string]string{gw: {name: "x"}}))
		if err == nil {
			t.Errorf("a stored %s extra loaded, want it refused as before", name)
		}
	}
}

// An Azure DevOps request carrying a punctuated spelling of the method override is refused by the gate's
// check, and one carrying the exact name (in any case) is judged as it always was.
func TestADOCheckRefusesPunctuatedMethodOverride(t *testing.T) {
	runRule := func(refs []string) string {
		for _, ref := range refs {
			if !strings.HasPrefix(ref, "refs/heads/wardyn/run/") {
				return "outside the run's branch: " + ref
			}
		}
		return ""
	}
	grant := ADOGrant{Organization: "acme", Capabilities: []adoscope.Capability{adoscope.CapCodeWrite}}
	body := `[{"name":"refs/heads/main","oldObjectId":"2222222222222222222222222222222222222222","newObjectId":"1111111111111111111111111111111111111111"}]`
	check := func(header string) (string, *adoscope.Verdict) {
		r, err := http.NewRequest(http.MethodPost, "https://dev.azure.com/acme/proj/_apis/git/repositories/r/refs?filter=heads/wardyn/run/x&api-version=7.1", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("Content-Type", "application/json")
		if header != "" {
			r.Header[header] = []string{"PATCH"}
		}
		return adoCheck(r, "dev.azure.com", grant, runRule)
	}
	for _, header := range []string{"X_http_method_override", "X.http.method.override", "x~http~method~override", "X+HTTP+Method+Override"} {
		if msg, v := check(header); msg == "" {
			t.Errorf("a POST moving main with %s was admitted (%+v)", header, v)
		}
	}
	// The controls: no header, and the exact name, are judged as before (here the exact name makes it an
	// Update Ref on the run branch, which the grant allows).
	if msg, _ := check(""); msg == "" {
		t.Error("a POST moving main with no override header was admitted")
	}
	msg, v := check("x-http-method-override")
	t.Logf("exact-name control: msg=%q verdict=%v", msg, v)
	if msg != "" {
		t.Errorf("the exact-name control = %q, want it judged as the PATCH it names", msg)
	}
}

// A stored extra whose name spells a credential word only across punctuation (Pass_Word, X.To.Ken) loads and
// is sent: only a credential word written whole in the name is refused, as the strict rule always read it.
func TestStoredPunctuatedCredentialWordExtraHeaderIsSent(t *testing.T) {
	const gw = portkeyGatewayHost
	gwUp := map[string]string{anthropicHost: "https://" + gw + "/v1"}
	stored := map[string]string{"Pass_Word": "plain-value", "X.To.Ken": "plain-value", "X-Team": "platform"}
	cfg, err := LoadConfigBytes(llmHeadersConfig(t, gwUp, map[string]map[string]string{gw: stored}))
	if err != nil {
		t.Fatalf("LoadConfigBytes = %v, want a stored config accepted", err)
	}
	var p *Proxy
	logged := captureSlogDuring(t, func() { p = foldedProxy(gw, cfg.LLMHeaders, false) })
	if strings.Contains(logged, "is skipped") {
		t.Errorf("a load skipped an extra: %q", logged)
	}
	h := http.Header{}
	p.applyExtraHeaders(h, gw, 443, true, "")
	for name := range stored {
		if got := rawEntry(h, http.CanonicalHeaderKey(name)); len(got) != 1 || got[0] != stored[name] {
			t.Errorf("%s = %v, want it sent once", name, got)
		}
	}
}

// A name is a credential name when one of its tokens (cut at non-alphanumeric bytes, between letters and
// digits and at camelCase steps) is a credential word or a listed compound, or ends with a credential suffix
// (password, token, secret, credential, cookie), with an optional trailing "s". The same rule answers on a save,
// on a stored config's load, at the startup skip and on the send: a name is sent exactly when the save
// accepts it and the load loads it.
func TestCredentialNameRefusalIsWholeWords(t *testing.T) {
	refused := []string{"X-Password", "X_Password", "x.password", "X-Api-Key", "x.api.key", "X-ApiKey", "X-APIKEY", "X-APIKey",
		"X-AuthToken", "X-SecretKey", "X-Passwords", "X~Password", "X-Access-Tokens", "X-Secret", "X-Token", "X-Auth-Scope",
		"X-Session-Cookie", "x-portkey-api-key", "X-Port-Key", "X-Key2", "X-2Key", "X-Api2Key", "X-OAuth2Token", "X-APIKEYS", "X-Authtokens",
		"X-Authorization", "Cf-Aig-Authorization", "X-Upstream-Authorization", "X-Authentication", "X-Authenticate", "X-Oauth-Code",
		"x-dbpassword", "x-usertoken", "x-authkey", "x-accesskey", "X-SessionCookie", "X-PortKey-Provider", "X-DbSecrets", "x-appcredential"}
	accepted := []string{"X-Monkey", "X-Keyring", "X-Stack-Eyes", "Pass-Word", "Pass_Word", "X-Turkey", "X-Tokenizer-Version",
		"X-Sec-Retry", "X.To.Ken", "X-Team", "X-Portkey-Provider", "X-Monkey2", "X-Tokenizer-V2",
		"X-Author", "X-Authority-Id", "x-portkey-provider"}
	gwUp := map[string]string{anthropicHost: "https://" + portkeyGatewayHost + "/v1"}
	for _, tc := range []struct {
		names []string
		ok    bool
	}{{refused, false}, {accepted, true}} {
		for _, name := range tc.names {
			if got := ReservedExtraHeader(name) == nil; got != tc.ok {
				t.Errorf("save of %q accepted = %v, want %v", name, got, tc.ok)
			}
			if got := StoredExtraHeaderRefusal(name) == nil; got != tc.ok {
				t.Errorf("stored %q accepted = %v, want %v", name, got, tc.ok)
			}
			_, err := LoadConfigBytes(llmHeadersConfig(t, gwUp, map[string]map[string]string{portkeyGatewayHost: {name: "v"}}))
			if got := err == nil; got != tc.ok {
				t.Errorf("config load of %q accepted = %v (%v), want %v", name, got, err, tc.ok)
			}
			var p *Proxy
			logged := captureSlogDuring(t, func() {
				p = foldedProxy(portkeyGatewayHost, map[string]map[string]string{portkeyGatewayHost: {name: "v"}}, false)
			})
			if got := !strings.Contains(logged, "extra gateway header is skipped"); got != tc.ok {
				t.Errorf("startup of %q kept it = %v (%q), want %v", name, got, logged, tc.ok)
			}
			h := http.Header{}
			p.applyExtraHeaders(h, portkeyGatewayHost, 443, true, "")
			if got := len(rawEntry(h, http.CanonicalHeaderKey(name))) == 1; got != tc.ok {
				t.Errorf("send of %q sent = %v (%v), want %v", name, got, h, tc.ok)
			}
		}
	}
}

// A name whose only match is the "passwd" suffix is refused when an admin saves it and skipped at startup, but a
// stored config holding it loads and is accepted by the stored-header rule: it passed the rule it was saved under.
func TestPasswdSuffixIsRefusedOnSaveOnly(t *testing.T) {
	gwUp := map[string]string{anthropicHost: "https://" + portkeyGatewayHost + "/v1"}
	for _, name := range []string{"X-Dbpasswd", "X-Passwd", "x-dbpasswd", "X-PasswdHash", "X-DbPasswdB64"} {
		if ReservedExtraHeader(name) == nil {
			t.Errorf("save of %q accepted, want a refusal", name)
		}
		if err := StoredExtraHeaderRefusal(name); err != nil {
			t.Errorf("stored %q refused = %v, want accepted", name, err)
		}
		if _, err := LoadConfigBytes(llmHeadersConfig(t, gwUp, map[string]map[string]string{portkeyGatewayHost: {name: "v"}})); err != nil {
			t.Errorf("config load of %q = %v, want accepted", name, err)
		}
		var p *Proxy
		logged := captureSlogDuring(t, func() {
			p = foldedProxy(portkeyGatewayHost, map[string]map[string]string{portkeyGatewayHost: {name: "v"}}, false)
		})
		if !strings.Contains(logged, "extra gateway header is skipped") {
			t.Errorf("startup of %q kept it (%q), want it skipped", name, logged)
		}
		h := http.Header{}
		p.applyExtraHeaders(h, portkeyGatewayHost, 443, true, "")
		if got := rawEntry(h, http.CanonicalHeaderKey(name)); len(got) != 0 {
			t.Errorf("send of %q sent %v, want nothing", name, got)
		}
	}
}

// Token cuts: ApiKey and APIKey are two tokens, an all-caps run with no lower-case letter stays one, and a
// digit is cut from the letters beside it.
func TestNameTokens(t *testing.T) {
	for name, want := range map[string]string{"X-ApiKey": "X Api Key", "X-APIKey": "X API Key", "X-APIKEY": "X APIKEY",
		"x.api~key": "x api key", "OpenAI-Project": "Open AI Project", "X-Tokenizer-Version": "X Tokenizer Version", "": "",
		"X-Key2": "X Key 2", "X-2Key": "X 2 Key", "X-Api2Key": "X Api 2 Key", "X-OAuth2Token": "X O Auth 2 Token",
		"X-Monkey2": "X Monkey 2", "X-Tokenizer-V2": "X Tokenizer V 2"} {
		if got := strings.Join(nameTokens(name), " "); got != want {
			t.Errorf("nameTokens(%q) = %q, want %q", name, got, want)
		}
	}
}

// "portkey" is a word of its own: x-portkey-provider is no credential, and a key written beside it still is.
// A key split across a break (Port-Key) is the word "key".
func TestReservedExtraHeaderPortkeyIsOneWord(t *testing.T) {
	for _, name := range []string{"X-Support-Key", "Export-Key", "X-Import-Key", "X-Port-Key", "Support_Key", "x.port.key"} {
		if ReservedExtraHeader(name) == nil {
			t.Errorf("ReservedExtraHeader(%q) = nil, want a refusal", name)
		}
	}
	for _, name := range []string{"x-portkey-config", "X_Portkey_Provider", "x.portkey.virtual", "X-Portkey-Custom-Metadata"} {
		if err := ReservedExtraHeader(name); err != nil {
			t.Errorf("ReservedExtraHeader(%q) = %v, want it accepted", name, err)
		}
	}
	for _, name := range []string{"x-portkey-api-key", "X_Portkey_Api_Key"} {
		if ReservedExtraHeader(name) == nil {
			t.Errorf("ReservedExtraHeader(%q) = nil, want a refusal (api-key)", name)
		}
	}
}

// Every name the rule a stored config loads under refuses, the rule a save applies refuses too: a save never
// accepts what loading would then fail on. Checked over names built from the credential words and portkey
// joined by each punctuation byte or none, with a few prefixes.
func TestSaveRuleRefusesEverythingTheLoadRuleRefuses(t *testing.T) {
	words := append(slices.Clone(credentialNameWords), "portkey", "port", "support", "export", "import", "api", "team", "provider", "po", "rt", "ke", "y")
	var n int
	for _, prefix := range []string{"", "x-", "X_", "x.", "Content", "x-wardyn"} {
		for _, a := range words {
			for _, b := range append(words, "") {
				for _, c := range []string{"", "key", "portkey", "token"} {
					for _, sep := range []string{"-", "_", ".", ""} {
						name := prefix + a + sep + b + sep + c
						if name == "" || !egress.ValidHeaderName(name) {
							continue
						}
						n++
						if StoredExtraHeaderRefusal(name) != nil && ReservedExtraHeader(name) == nil {
							t.Fatalf("the load rule refuses %q and the save rule accepts it", name)
						}
					}
				}
			}
		}
	}
	if n < 1000 {
		t.Fatalf("only %d names were checked", n)
	}
}

// rawEntry reads a header map entry under exactly the spelling given. These tests keep non-canonical names on
// purpose, so the key goes through a parameter rather than a constant index (staticcheck SA1008).
func rawEntry(h http.Header, key string) []string { return h[key] }
