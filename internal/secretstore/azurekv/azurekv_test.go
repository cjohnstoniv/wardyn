// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package azurekv

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/secretstore"
)

func TestNew_RefusesPlainHTTPOffLoopback(t *testing.T) {
	f := newFakeKV(t)
	for _, c := range []struct{ name, vault, authority string }{
		{"vault", "http://kv.example", f.srv.URL},
		{"authority", f.srv.URL, "http://login.example"},
	} {
		cfg := fakeConfig(f, writeFile(t, "projected-sa-1"))
		cfg.VaultURL, cfg.AuthorityHost = c.vault, c.authority
		if _, err := New(t.Context(), cfg); err == nil || !strings.Contains(err.Error(), "plain http://") {
			t.Errorf("%s over plain http = %v; want a refusal", c.name, err)
		}
	}
}

func TestNew_FailsClosedWhenTheTokenExchangeFails(t *testing.T) {
	f := newFakeKV(t)
	_, err := New(t.Context(), fakeConfig(f, writeFile(t, "not-a-federated-token")))
	if err == nil || !strings.Contains(err.Error(), "invalid_client") {
		t.Fatalf("New with a rejected assertion = %v; want boot to fail naming the error", err)
	}
	if strings.Contains(err.Error(), "not-a-federated-token") || strings.Contains(err.Error(), "trace id") {
		t.Fatalf("the error carries the assertion or a second line: %v", err)
	}
}

// The documented federated-credential exchange, with the projected token
// re-read at every exchange (the kubelet rotates it in place).
func TestWorkloadIdentity_RereadsTheProjectedTokenAtEveryExchange(t *testing.T) {
	f := newFakeKV(t)
	file := writeFile(t, "projected-sa-1")
	s := newFakeStore(t, f, func(c *Config) { c.FederatedTokenFile = file })
	f.mu.Lock()
	f.assertions["projected-sa-2"] = true
	f.mu.Unlock()
	if err := os.WriteFile(file, []byte("projected-sa-2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	s.c.mu.Lock()
	s.c.refreshAt = time.Time{} // due
	s.c.mu.Unlock()
	if _, err := s.Put(t.Context(), "", "k", "", []byte("v"), false); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.exchanges != 2 || f.lastAssertion != "projected-sa-2" {
		t.Fatalf("exchanges = %d, last assertion %q; want 2, the rotated file", f.exchanges, f.lastAssertion)
	}
}

// The token is cached until five minutes before it expires, and not fetched
// per call.
func TestToken_CachedUntilFiveMinutesBeforeExpiry(t *testing.T) {
	f := newFakeKV(t)
	s := newFakeStore(t, f)
	for i := 0; i < 3; i++ {
		if _, err := s.Put(t.Context(), "", "k", "", []byte("v"), false); err != nil {
			t.Fatal(err)
		}
	}
	s.c.mu.Lock()
	left := time.Until(s.c.refreshAt)
	s.c.mu.Unlock()
	if f.exchanges != 1 || left < 54*time.Minute || left > 55*time.Minute {
		t.Fatalf("exchanges = %d, refresh in %v; want 1 exchange, refresh 55 min into a 60-min token", f.exchanges, left)
	}
}

func TestManagedIdentity_AsksIMDSWithTheMetadataHeader(t *testing.T) {
	f := newFakeKV(t)
	cfg := fakeConfig(f, "")
	cfg.Auth, cfg.TenantID = AuthManagedIdentity, ""
	s, err := build(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if s.c.imdsHTTP.Transport.(*http.Transport).Proxy != nil {
		t.Fatal("the IMDS client would use a proxy")
	}
	s.c.imds = f.srv.URL + "/metadata/identity/oauth2/token"
	if _, err := s.Put(t.Context(), "", "k", "", []byte("v"), false); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.imdsCalls != 1 || f.imdsHeader != "true" || f.imdsClientID != "client-1" {
		t.Fatalf("IMDS calls %d, Metadata %q, client_id %q", f.imdsCalls, f.imdsHeader, f.imdsClientID)
	}
}

// The IMDS client never follows a redirect: the token it would be handed
// would come from wherever the link-local endpoint pointed.
func TestManagedIdentity_DoesNotFollowARedirect(t *testing.T) {
	f := newFakeKV(t)
	cfg := fakeConfig(f, "")
	cfg.Auth, cfg.TenantID = AuthManagedIdentity, ""
	s, err := build(cfg)
	if err != nil {
		t.Fatal(err)
	}
	redirect := httptest.NewServer(http.RedirectHandler(f.srv.URL+"/metadata/identity/oauth2/token", http.StatusFound))
	t.Cleanup(redirect.Close)
	s.c.imds = redirect.URL + "/metadata/identity/oauth2/token"
	if _, err := s.c.accessToken(t.Context()); err == nil {
		t.Fatal("a redirected IMDS answer produced a token")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.imdsCalls != 0 {
		t.Fatalf("the redirect was followed (%d IMDS calls)", f.imdsCalls)
	}
}

// A 401 fetches a new token and retries, at most once per refreshEvery.
func TestUnauthorized_RefreshesTheTokenBounded(t *testing.T) {
	f := newFakeKV(t)
	s := newFakeStore(t, f)
	s.c.lastAttempt = time.Time{}
	f.mu.Lock()
	f.tokens = map[string]bool{} // every token revoked
	f.mu.Unlock()
	if _, err := s.Put(t.Context(), "", "k", "", []byte("v"), false); err != nil {
		t.Fatalf("Put after the token was revoked = %v; want a refresh and a retry", err)
	}
	f.mu.Lock()
	f.tokens = map[string]bool{}
	f.mu.Unlock()
	_, err := s.Put(t.Context(), "", "k", "", []byte("v"), false)
	if statusOf(err) != http.StatusUnauthorized || errors.Is(err, secretstore.ErrUnavailable) {
		t.Fatalf("second 401 inside the window = %v; want a definitive 401", err)
	}
	if f.exchanges != 2 {
		t.Fatalf("exchanges = %d; want 2 (boot, one refresh)", f.exchanges)
	}
}

// A failed token refresh counts against the once-per-refreshEvery bound too: while the identity provider
// refuses, repeated 401s cost one exchange, not one per call, and each answers with the token failure
// (transient, naming the endpoint's code) rather than the vault's bare 401.
func TestUnauthorized_FailedRefreshIsThrottled(t *testing.T) {
	f := newFakeKV(t)
	s := newFakeStore(t, f)
	ref, err := s.Put(t.Context(), "", "k", "", []byte("v"), false)
	if err != nil {
		t.Fatal(err)
	}
	s.c.lastAttempt = time.Time{} // the first 401 may refresh
	f.mu.Lock()
	f.tokens = map[string]bool{} // every token revoked
	f.tokenForce = []tokenAnswer{{400, "invalid_client", "AADSTS700024: Client assertion is not within its valid time range."}}
	before := f.exchanges
	f.mu.Unlock()
	for i := range 3 {
		_, err := s.Get(t.Context(), "", "k", ref)
		if !errors.Is(err, secretstore.ErrUnavailable) || statusOf(err) == http.StatusUnauthorized {
			t.Fatalf("Get %d after a refused refresh = %v; want the transient token failure", i, err)
		}
		if !strings.Contains(err.Error(), "invalid_client") {
			t.Errorf("Get %d = %v; want the endpoint's error code in the cause", i, err)
		}
	}
	f.mu.Lock()
	got := f.exchanges - before
	f.mu.Unlock()
	if got != 1 {
		t.Fatalf("token exchanges over three 401s = %d; want 1 (the failed attempt throttles the rest)", got)
	}
}

// Transient vs definitive (design §2.3a.3, §2.3a.4).
func TestClassification(t *testing.T) {
	f := newFakeKV(t)
	s := newFakeStore(t, f)
	ref, err := s.Put(t.Context(), "", "k", "", []byte("v"), false)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		force     []int
		transient bool
	}{
		{[]int{429, 429, 429, 429}, true},
		{[]int{500, 503, 502, 504}, true},
		{[]int{403}, false},
		{[]int{400}, false},
	} {
		f.mu.Lock()
		f.force = c.force
		f.mu.Unlock()
		_, err := s.Get(t.Context(), "", "k", ref)
		if err == nil || errors.Is(err, secretstore.ErrUnavailable) != c.transient {
			t.Errorf("forced %v: Get = %v; transient want %v", c.force, err, c.transient)
		}
	}
	// A network failure is transient.
	f.srv.Close()
	s.c.mu.Lock()
	s.c.refreshAt = time.Now().Add(time.Hour)
	s.c.token = "kv-access-1"
	s.c.mu.Unlock()
	if _, err := s.Get(t.Context(), "", "k", ref); !errors.Is(err, secretstore.ErrUnavailable) {
		t.Fatalf("Get with the vault down = %v; want transient", err)
	}
}

// At runtime every token endpoint failure is transient (design §2.3a.3), a
// refusal included: Entra answers invalid_client for passing conditions too
// (AADSTS700024, an assertion outside its valid time). The vault's own
// 401/403 is the definitive signal (rule 21).
func TestTokenEndpoint_FailureIsTransient(t *testing.T) {
	f := newFakeKV(t)
	s := newFakeStore(t, f)
	ref, err := s.Put(t.Context(), "", "k", "", []byte("v"), false)
	if err != nil {
		t.Fatal(err)
	}
	busy := func(status int, code string) []tokenAnswer { // every attempt, retries included
		return []tokenAnswer{{status, code, ""}, {status, code, ""}, {status, code, ""}, {status, code, ""}}
	}
	for _, answers := range [][]tokenAnswer{
		{{400, "invalid_client", "AADSTS700024: Client assertion is not within its valid time range."}},
		{{401, "invalid_client", "AADSTS700027: Client assertion failed signature validation."}},
		{{400, "invalid_grant", ""}},
		{{400, "unauthorized_client", ""}},
		{{400, "invalid_scope", ""}},
		busy(503, "temporarily_unavailable"),
		busy(429, ""),
		busy(500, "invalid_client"),
	} {
		s.c.mu.Lock()
		s.c.refreshAt = time.Time{} // the next call exchanges
		s.c.mu.Unlock()
		f.mu.Lock()
		f.tokenForce = answers
		f.mu.Unlock()
		if _, err := s.Get(t.Context(), "", "k", ref); !errors.Is(err, secretstore.ErrUnavailable) {
			t.Errorf("token endpoint %v: Get = %v; want transient", answers[0], err)
		}
	}
}

var validName = regexp.MustCompile(`^[0-9a-z-]{1,127}$`)

func TestNaming_OneDerivedNamePerOwnerAndName(t *testing.T) {
	f := newFakeKV(t)
	s := newFakeStore(t, f, func(c *Config) { c.Prefix = "Team-A" })
	cases := map[[2]string]string{
		{"", "wardyn-signing-key"}:   "team-a-platform-",
		{"", "github-app-key"}:       "team-a-operator-",
		{"alice@example.com", "pat"}: "team-a-people-",
	}
	seen := map[string]bool{}
	for r, prefix := range cases {
		stem := s.stem(r[0], r[1])
		name := s.secretName(r[0], r[1], 1<<40)
		if !strings.HasPrefix(stem, prefix) || len(stem) != len(prefix)+32 || !validName.MatchString(name) || seen[stem] {
			t.Errorf("%v: stem %q, name %q", r, stem, name)
		}
		seen[stem] = true
	}
	// Length-prefixed, so ("ab","c") and ("a","bc") never share a stem.
	if s.stem("ab", "c") == s.stem("a", "bc") {
		t.Fatal("the stem encoding is not injective")
	}
	// Golden: hex(SHA-256(u32(5)"alice" u32(3)"pat"))[:32].
	if got := s.stem("alice", "pat"); got != "team-a-people-9184cc8f77ba4afa1462251b19211298" {
		t.Fatalf("stem(alice, pat) = %s", got)
	}
}

// Rule 16: a ref the row does not derive is refused before any call.
func TestGet_RefusesARefThatIsNotDerived(t *testing.T) {
	f := newFakeKV(t)
	s := newFakeStore(t, f)
	ctx := t.Context()
	bobRef, err := s.Put(ctx, "bob", "pat", "", []byte("bob-secret"), false)
	if err != nil {
		t.Fatal(err)
	}
	host, rest, _ := strings.Cut(bobRef, "/")
	sn, _, _ := strings.Cut(rest, "#")
	elsewhere := "other.vault.example/" + s.stem("alice", "pat") + "-g" + strconv.FormatInt(1<<40, 36) + "#1"
	calls := f.count("GET")
	for _, ref := range []string{
		bobRef,                        // another owner's value
		"other.vault.example/" + rest, // another owner's value in another vault
		elsewhere,                     // alice's own name in another vault
		host + "/" + sn,               // no count
		host + "/" + sn + "#0",        // a count that was never written
		host + "/" + sn + "#01",       // not canonical
		host + "/" + sn + "X#1",       // a generation that is not base36
		host + "/" + s.stem("alice", "pat") + "-g#1",
	} {
		v, err := s.Get(ctx, "alice", "pat", ref)
		if err == nil || !strings.Contains(err.Error(), "refused") {
			t.Errorf("Get(alice, %q) = (%q, %v); want a refusal", ref, v, err)
		}
		if err := s.Delete(ctx, "alice", "pat", ref); err == nil {
			t.Errorf("Delete(alice, %q) accepted a ref alice's row does not derive", ref)
		}
	}
	if f.count("GET") != calls || f.count("DELETE") != 0 {
		t.Fatal("a refused ref still reached the vault")
	}
}

// The value's own tags are the second check (rule 16): each binding tag is
// checked, by Get and by Check.
func TestGet_RefusesTagsNamingAnotherRow(t *testing.T) {
	for tag, other := range map[string]string{
		tagOwner:  "bob",
		tagName:   "other-pat",
		tagKind:   "operator",
		tagFormat: "v1",
	} {
		t.Run(tag, func(t *testing.T) {
			f := newFakeKV(t)
			s := newFakeStore(t, f)
			ref, err := s.Put(t.Context(), "alice", "pat", "", []byte("v"), false)
			if err != nil {
				t.Fatal(err)
			}
			f.mu.Lock()
			for _, sec := range f.secrets {
				sec.versions[len(sec.versions)-1].tags[tag] = other
			}
			f.mu.Unlock()
			if _, err := s.Get(t.Context(), "alice", "pat", ref); err == nil || !strings.Contains(err.Error(), tag) {
				t.Errorf("Get with %s %q = %v; want a refusal naming the tag", tag, other, err)
			}
			if err := s.Check(t.Context(), "alice", "pat", ref); err == nil || !strings.Contains(err.Error(), tag) {
				t.Errorf("Check with %s %q = %v; want a refusal naming the tag", tag, other, err)
			}
		})
	}
}

// Rule 17: gone, disabled or not Wardyn's format is a refusal, never
// ErrNotFound and never an empty value.
func TestGet_GoneDisabledOrForeignIsARefusal(t *testing.T) {
	f := newFakeKV(t)
	s := newFakeStore(t, f)
	ctx := t.Context()
	for _, c := range []struct {
		name string
		mess func(sec *kvSecret)
		want string
	}{
		{"disabled", func(sec *kvSecret) { sec.versions[len(sec.versions)-1].enabled = false }, "disabled secret"},
		{"content type", func(sec *kvSecret) { sec.versions[len(sec.versions)-1].contentType = "text/plain" }, "format"},
		{"not base64", func(sec *kvSecret) { sec.versions[len(sec.versions)-1].value = "%%%" }, "format"},
		{"gone", nil, "no longer holds"},
	} {
		ref, err := s.Put(ctx, "", c.name[:3], "", []byte("v"), false)
		if err != nil {
			t.Fatal(err)
		}
		sn, _, _, _ := s.parse("", c.name[:3], ref)
		f.mu.Lock()
		if c.mess == nil {
			delete(f.secrets, sn)
		} else {
			c.mess(f.secrets[sn])
		}
		f.mu.Unlock()
		v, err := s.Get(ctx, "", c.name[:3], ref)
		if err == nil || errors.Is(err, secretstore.ErrNotFound) || errors.Is(err, secretstore.ErrUnavailable) || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: Get = (%q, %v); want a definitive refusal mentioning %q", c.name, v, err, c.want)
		}
	}
}

// Key Vault cannot delete old versions: every Put leaves exactly one enabled.
func TestPut_DisablesEveryPreviousVersion(t *testing.T) {
	f := newFakeKV(t)
	f.pageSize = 2 // the version list pages
	s := newFakeStore(t, f)
	ctx := t.Context()
	ref := ""
	for i, v := range []string{"one", "two", "three", "four", "five"} {
		next, err := s.Put(ctx, "alice", "pat", ref, []byte(v), false)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasSuffix(next, "#"+string(rune('1'+i))) || (ref != "" && secretstore.RefObject(next) != secretstore.RefObject(ref)) {
			t.Fatalf("Put %d: ref %q after %q; want the same name, count %d", i+1, next, ref, i+1)
		}
		ref = next
	}
	sn, _, _, _ := s.parse("alice", "pat", ref)
	if enabled, total := f.liveVersions(sn); enabled != 1 || total != 5 {
		t.Fatalf("versions: %d enabled of %d; want 1 of 5", enabled, total)
	}
	if v, err := s.Get(ctx, "alice", "pat", ref); err != nil || string(v) != "five" {
		t.Fatalf("Get = (%q, %v)", v, err)
	}
}

// Two Puts for one row interleaved: A writes, B writes and disables, then A
// disables. A must never disable B's newer version: that left no version
// enabled, and the row a definitive refusal until the next save.
func TestPut_ConcurrentWritersNeverDisableANewerVersion(t *testing.T) {
	f := newFakeKV(t)
	s := newFakeStore(t, f)
	ctx := t.Context()
	ref, err := s.Put(ctx, "alice", "pat", "", []byte("v0"), false)
	if err != nil {
		t.Fatal(err)
	}
	held, release := make(chan struct{}), make(chan struct{})
	var puts atomic.Int32
	f.mu.Lock()
	f.after = func(r *http.Request) {
		if r.Method == http.MethodPut && puts.Add(1) == 1 {
			close(held) // A's version is written; A has not seen the answer
			<-release
		}
	}
	f.mu.Unlock()
	done := make(chan error, 1)
	go func() {
		_, err := s.Put(ctx, "alice", "pat", ref, []byte("a"), false)
		done <- err
	}()
	<-held
	if _, err := s.Put(ctx, "alice", "pat", ref, []byte("b"), false); err != nil {
		t.Fatalf("B's Put = %v", err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatalf("A's Put = %v", err)
	}
	sn, _, _, _ := s.parse("alice", "pat", ref)
	if enabled, total := f.liveVersions(sn); enabled != 1 || total != 3 {
		t.Fatalf("after the interleaving: %d enabled of %d; want 1 of 3", enabled, total)
	}
	if v, err := s.Get(ctx, "alice", "pat", ref); err != nil || string(v) != "b" {
		t.Fatalf("Get = (%q, %v); want the newest value", v, err)
	}
}

// The vault's own version count decides the rollover, not the row's "#<n>": a
// database writer that keeps resetting n cannot keep a generation growing
// toward Key Vault's 500-version backup limit.
func TestPut_TheVaultsCountDecidesTheRollover(t *testing.T) {
	f := newFakeKV(t)
	s := newFakeStore(t, f, func(c *Config) { c.MaxVersions = 2 })
	ctx := t.Context()
	r1, _ := s.Put(ctx, "", "k", "", []byte("a"), false)
	r2, err := s.Put(ctx, "", "k", r1, []byte("b"), false)
	if err != nil || !strings.HasSuffix(r2, "#2") {
		t.Fatalf("second Put = (%q, %v)", r2, err)
	}
	reset := secretstore.RefObject(r2) + "#1"
	r3, err := s.Put(ctx, "", "k", reset, []byte("c"), false)
	if err != nil {
		t.Fatal(err)
	}
	if secretstore.RefObject(r3) == secretstore.RefObject(r2) || !strings.HasSuffix(r3, "#1") {
		t.Fatalf("Put after the row's count was reset = %q; want a new generation, the vault holding 2", r3)
	}
}

// At WARDYN_AZURE_KV_MAX_VERSIONS the next Put starts a new generation.
func TestPut_RollsTheGenerationAtTheCap(t *testing.T) {
	f := newFakeKV(t)
	s := newFakeStore(t, f, func(c *Config) { c.MaxVersions = 2 })
	ctx := t.Context()
	r1, _ := s.Put(ctx, "", "k", "", []byte("a"), false)
	r2, _ := s.Put(ctx, "", "k", r1, []byte("b"), false)
	r3, err := s.Put(ctx, "", "k", r2, []byte("c"), false)
	if err != nil {
		t.Fatal(err)
	}
	if secretstore.RefObject(r1) != secretstore.RefObject(r2) || secretstore.RefObject(r3) == secretstore.RefObject(r2) || !strings.HasSuffix(r3, "#1") {
		t.Fatalf("refs %q, %q, %q; want a new name at #1 after two versions", r1, r2, r3)
	}
	if v, err := s.Get(ctx, "", "k", r3); err != nil || string(v) != "c" {
		t.Fatalf("Get new generation = (%q, %v)", v, err)
	}
}

// A name a deleted secret holds (removed and re-added within the retention):
// purge and reuse it when allowed, else a new generation; never recover.
func TestPut_DeletedNameConflict(t *testing.T) {
	for _, c := range []struct {
		name      string
		forbidden bool
		purge     string
		sameName  bool
	}{
		{"purge allowed", false, PurgeAuto, true},
		{"purge forbidden", true, PurgeAuto, false},
		{"purge never", false, PurgeNever, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFakeKV(t)
			f.purgeForbidden = c.forbidden
			s := newFakeStore(t, f, func(cfg *Config) { cfg.Purge = c.purge })
			ctx := t.Context()
			ref, err := s.Put(ctx, "", "k", "", []byte("old"), false)
			if err != nil {
				t.Fatal(err)
			}
			sn, _, _, _ := s.parse("", "k", ref)
			// The organisation deletes it at the vault; the row still points there.
			f.mu.Lock()
			f.deleted[sn] = f.secrets[sn]
			delete(f.secrets, sn)
			f.mu.Unlock()
			next, err := s.Put(ctx, "", "k", ref, []byte("new"), false)
			if err != nil {
				t.Fatalf("Put over a deleted name = %v", err)
			}
			if (secretstore.RefObject(next) == secretstore.RefObject(ref)) != c.sameName || !strings.HasSuffix(next, "#1") {
				t.Fatalf("ref %q after %q; same name want %v", next, ref, c.sameName)
			}
			if v, err := s.Get(ctx, "", "k", next); err != nil || string(v) != "new" {
				t.Fatalf("Get = (%q, %v)", v, err)
			}
		})
	}
}

// A new version whose predecessors could not be disabled is already the one
// the row reads: the Put says so as ErrRowNotWritten (rule 18), so it is
// audited.
func TestPut_DisableFailureIsRowNotWritten(t *testing.T) {
	f := newFakeKV(t)
	s := newFakeStore(t, f)
	ctx := t.Context()
	ref, err := s.Put(ctx, "", "k", "", []byte("old"), false)
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.after = func(r *http.Request) { // the PATCH after the new version is refused
		if r.Method == http.MethodPut {
			f.mu.Lock()
			f.force, f.after = []int{http.StatusForbidden}, nil
			f.mu.Unlock()
		}
	}
	f.mu.Unlock()
	partial, err := s.Put(ctx, "", "k", ref, []byte("new"), false)
	if !errors.Is(err, secretstore.ErrRowNotWritten) {
		t.Fatalf("Put with the disable refused = %v; want ErrRowNotWritten", err)
	}
	if partial == "" {
		t.Fatal("Put with the disable refused returned no ref; the caller cannot say which object serves the value")
	}
	if v, err := s.Get(ctx, "", "k", ref); err != nil || string(v) != "new" {
		t.Fatalf("Get through the unchanged row = (%q, %v); want the new value", v, err)
	}
	next, err := s.Put(ctx, "", "k", partial, []byte("newer"), false)
	if err != nil || secretstore.RefObject(next) != secretstore.RefObject(partial) {
		t.Fatalf("following Put = (%q, %v); want the object %q the partial save named", next, err, secretstore.RefObject(partial))
	}
}

// Once the vault has accepted the new version, the caller's context ending
// must not stop the earlier version from being disabled.
func TestPut_RetirementOutlivesTheCallersCancel(t *testing.T) {
	f := newFakeKV(t)
	s := newFakeStore(t, f)
	ctx := t.Context()
	ref, err := s.Put(ctx, "", "k", "", []byte("old"), false)
	if err != nil {
		t.Fatal(err)
	}
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	f.mu.Lock()
	f.after = func(r *http.Request) { // the first PATCH, before its reply
		if r.Method == http.MethodPatch {
			f.mu.Lock()
			f.after = nil
			f.mu.Unlock()
			cancel()
		}
	}
	f.mu.Unlock()
	next, err := s.Put(cctx, "", "k", ref, []byte("new"), false)
	if err != nil || next == "" {
		t.Fatalf("Put whose context ended during the retirement = (%q, %v); want the ref and no error", next, err)
	}
	sn, _, _, _ := s.parse("", "k", next)
	if enabled, total := f.liveVersions(sn); enabled != 1 || total != 2 {
		t.Fatalf("versions: %d enabled of %d; want 1 of 2", enabled, total)
	}
}

// A Put holds the row's lock while it waits for a soft delete to finish, so it
// waits less than a Delete does, then takes a new generation.
func TestPut_WaitsBrieflyForADeleteInProgress(t *testing.T) {
	f := newFakeKV(t)
	s := newFakeStore(t, f)
	ctx := t.Context()
	ref, err := s.Put(ctx, "", "k", "", []byte("old"), false)
	if err != nil {
		t.Fatal(err)
	}
	sn, _, _, _ := s.parse("", "k", ref)
	f.mu.Lock()
	f.deleted[sn], f.deleting[sn] = f.secrets[sn], 100 // still being deleted
	delete(f.secrets, sn)
	f.mu.Unlock()
	next, err := s.Put(ctx, "", "k", ref, []byte("new"), false)
	if err != nil || secretstore.RefObject(next) == secretstore.RefObject(ref) {
		t.Fatalf("Put over a name still being deleted = (%q, %v); want a new generation", next, err)
	}
	if n := f.count("DELETE /deletedsecrets/"); n != 4 {
		t.Fatalf("the Put checked the delete %d times; want 4 (a Delete checks 11)", n)
	}
}

func TestPut_RefusesAValueKeyVaultCannotHold(t *testing.T) {
	s := newFakeStore(t, newFakeKV(t))
	if _, err := s.Put(t.Context(), "", "k", "", make([]byte, maxValue+1), false); err == nil || !strings.Contains(err.Error(), "at most") {
		t.Fatalf("oversized Put = %v", err)
	}
	if _, err := s.Put(t.Context(), "", "k", "", make([]byte, maxValue), false); err != nil {
		t.Fatalf("Put at the limit = %v", err)
	}
}

// The migrator's createOnly never writes into a name that already holds a
// version.
func TestPut_CreateOnlyRefusesANameThatHoldsAValue(t *testing.T) {
	f := newFakeKV(t)
	s := newFakeStore(t, f)
	fixed := time.Unix(1_900_000_000, 0)
	s.now = func() time.Time { return fixed }
	if _, err := s.Put(t.Context(), "", "k", "", []byte("other"), false); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Put(t.Context(), "", "k", "", []byte("mine"), true); err == nil || !strings.Contains(err.Error(), "already holds") {
		t.Fatalf("createOnly over a live name = %v; want a refusal", err)
	}
}

func TestDelete_SoftDeletesThenPurgesAndReports(t *testing.T) {
	for _, c := range []struct {
		name       string
		forbidden  bool
		purge      string
		lag        int
		wantPurged bool
	}{
		{"purged", false, PurgeAuto, 0, true},
		{"purged after the delete settles", false, PurgeAuto, 5, true},
		{"purge forbidden degrades", true, PurgeAuto, 0, false},
		{"purge never", false, PurgeNever, 0, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFakeKV(t)
			f.purgeForbidden, f.deleteLag, f.retention = c.forbidden, c.lag, 30
			s := newFakeStore(t, f, func(cfg *Config) { cfg.Purge = c.purge })
			ref, err := s.Put(t.Context(), "alice", "pat", "", []byte("v"), false)
			if err != nil {
				t.Fatal(err)
			}
			ctx, rep := secretstore.WithDeleteReport(t.Context())
			if err := s.Delete(ctx, "alice", "pat", ref); err != nil {
				t.Fatalf("Delete = %v", err)
			}
			if rep.Store != Name || rep.Purged != c.wantPurged || (!c.wantPurged && rep.RecoverableDays != 30) {
				t.Fatalf("report = %+v; want purged %v, 30 recoverable days when not", *rep, c.wantPurged)
			}
			sn, _, _, _ := s.parse("alice", "pat", ref)
			f.mu.Lock()
			_, live := f.secrets[sn]
			_, soft := f.deleted[sn]
			f.mu.Unlock()
			if live || soft == c.wantPurged {
				t.Fatalf("after Delete: live %v, soft-deleted %v", live, soft)
			}
			if err := s.Delete(t.Context(), "alice", "pat", ref); err != nil {
				t.Fatalf("Delete is not idempotent: %v", err)
			}
		})
	}
}

// Walk lists this install's secrets from their tags, and never follows a
// nextLink off the vault (it would carry the bearer token).
func TestWalk_ListsThisInstallAndStaysOnTheVault(t *testing.T) {
	f := newFakeKV(t)
	f.pageSize = 1
	s := newFakeStore(t, f)
	ctx := t.Context()
	for _, r := range [][2]string{{"", "wardyn-session-key"}, {"", "op"}, {"bob", "pat"}} {
		if _, err := s.Put(ctx, r[0], r[1], "", []byte("v"), false); err != nil {
			t.Fatal(err)
		}
	}
	for _, prefix := range []string{"ns2", "ns1-prod"} { // another install, one whose prefix starts with ours
		other := newFakeStore(t, f, func(c *Config) { c.Prefix = prefix })
		if _, err := other.Put(ctx, "", "op", "", []byte("v"), false); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.Walk(ctx)
	if err != nil {
		t.Fatal(err)
	}
	found := map[[2]string]bool{}
	for _, e := range got {
		found[[2]string{e.Owner, e.Name}] = true
		if !strings.HasPrefix(e.Ref, s.c.host+"/ns1-") || strings.Contains(e.Ref, "#") {
			t.Errorf("entry ref %q", e.Ref)
		}
	}
	if len(got) != 3 || !found[[2]string{"bob", "pat"}] || !found[[2]string{"", "wardyn-session-key"}] {
		t.Fatalf("Walk = %+v; want this install's three", got)
	}
	// A value deleted but not purged is still reported, as soft-deleted.
	f.mu.Lock()
	f.purgeForbidden = true
	f.mu.Unlock()
	ref, _ := s.Put(ctx, "bob", "old", "", []byte("v"), false)
	if err := s.Delete(ctx, "bob", "old", ref); err != nil {
		t.Fatal(err)
	}
	got, err = s.Walk(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var soft []secretstore.ExternalEntry
	for _, e := range got {
		if e.SoftDeleted {
			soft = append(soft, e)
		}
	}
	if len(got) != 4 || len(soft) != 1 || soft[0].Owner != "bob" || soft[0].Name != "old" || soft[0].RecoverableDays != 90 {
		t.Fatalf("Walk after a delete the vault did not purge = %+v; want bob's old one soft-deleted, 90 days left", got)
	}

	thief := newFakeKV(t)
	f.mu.Lock()
	f.nextLinkHost = thief.srv.URL
	f.mu.Unlock()
	if _, err := s.Walk(ctx); err == nil || !strings.Contains(err.Error(), "off this vault") {
		t.Fatalf("Walk with a nextLink to another host = %v; want a refusal", err)
	}
	if thief.count("") != 0 {
		t.Fatal("the bearer token was sent to another host")
	}
}

func TestCheck_ReadsMetadataOnly(t *testing.T) {
	f := newFakeKV(t)
	s := newFakeStore(t, f)
	ctx := context.Background()
	ref, _ := s.Put(ctx, "", "k", "", []byte("v"), false)
	ref, _ = s.Put(ctx, "", "k", ref, []byte("w"), false)
	gets := f.count("GET")
	if err := s.Check(ctx, "", "k", ref); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	last := f.calls[len(f.calls)-1]
	f.mu.Unlock()
	if f.count("GET") != gets+1 || !strings.HasSuffix(last, "/versions") {
		t.Fatalf("Check made %d GETs, last %q; want one version listing", f.count("GET")-gets, last)
	}
	sn, _, _, _ := s.parse("", "k", ref)
	f.mu.Lock()
	sec := f.secrets[sn]
	sec.versions[len(sec.versions)-1].enabled = false
	f.mu.Unlock()
	if err := s.Check(ctx, "", "k", ref); err == nil {
		t.Fatal("Check accepted a disabled latest version")
	}
	// A vault operator re-enables an OLDER version: Get still reads the newest
	// (disabled, a 403), so Check must still refuse.
	f.mu.Lock()
	sec.versions[0].enabled = true
	f.mu.Unlock()
	if err := s.Check(ctx, "", "k", ref); err == nil {
		t.Fatal("Check accepted an older enabled version while the newest is disabled")
	}
	// Key Vault's created is in whole seconds: two versions of one second are
	// a tie, and it goes to the enabled one (the newest, after a Put).
	f.mu.Lock()
	sec.versions[0].enabled, sec.versions[1].enabled = false, true
	sec.versions[0].created = sec.versions[1].created
	f.mu.Unlock()
	if err := s.Check(ctx, "", "k", ref); err != nil {
		t.Fatalf("Check with two same-second versions, the later enabled = %v", err)
	}
}

// A DELETE retried after a transient answer can find its own first attempt
// already deleting the secret: that 404 is "still being deleted", so the purge
// waits for it and the report does not claim a purge that did not happen.
func TestDelete_ARetried404IsStillBeingDeleted(t *testing.T) {
	f := newFakeKV(t)
	s := newFakeStore(t, f)
	ref, err := s.Put(t.Context(), "alice", "pat", "", []byte("v"), false)
	if err != nil {
		t.Fatal(err)
	}
	sn, _, _, _ := s.parse("alice", "pat", ref)
	f.mu.Lock()
	f.deleted[sn], f.deleting[sn] = f.secrets[sn], 4 // the first attempt landed
	delete(f.secrets, sn)
	f.force = []int{http.StatusServiceUnavailable}
	f.mu.Unlock()
	ctx, rep := secretstore.WithDeleteReport(t.Context())
	if err := s.Delete(ctx, "alice", "pat", ref); err != nil {
		t.Fatalf("Delete = %v", err)
	}
	f.mu.Lock()
	_, soft := f.deleted[sn]
	f.mu.Unlock()
	if soft || !rep.Purged {
		t.Fatalf("after a retried Delete: soft-deleted %v, report %+v; want it purged for real", soft, *rep)
	}
}

// forceNextWrite answers the next Put's write (the call after its versions
// listing) with status.
func forceNextWrite(f *fakeKV, status int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.after = func(r *http.Request) {
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/versions") {
			f.mu.Lock()
			f.force, f.after = []int{status}, nil
			f.mu.Unlock()
		}
	}
}

// A 404 to the write is no confirmation: no ref comes back, the earlier
// version is not retired, and the row still reads its old value.
func TestPut_A404ToTheWriteIsNotAConfirmedWrite(t *testing.T) {
	f := newFakeKV(t)
	s := newFakeStore(t, f)
	ctx := t.Context()
	ref, err := s.Put(ctx, "", "k", "", []byte("old"), false)
	if err != nil {
		t.Fatal(err)
	}
	patches := f.count("PATCH")
	forceNextWrite(f, http.StatusNotFound)
	got, err := s.Put(ctx, "", "k", ref, []byte("new"), false)
	if err == nil || got != "" {
		t.Fatalf("Put whose write was answered 404 = (%q, %v); want no ref and an error", got, err)
	}
	if errors.Is(err, secretstore.ErrRowNotWritten) || !strings.Contains(err.Error(), "404") {
		t.Fatalf("Put error = %v; want a plain error naming the 404", err)
	}
	if n := f.count("PATCH"); n != patches {
		t.Fatalf("%d PATCH calls after the unconfirmed write; want none", n-patches)
	}
	sn, _, _, _ := s.parse("", "k", ref)
	if enabled, total := f.liveVersions(sn); enabled != 1 || total != 1 {
		t.Fatalf("versions: %d enabled of %d; want 1 of 1", enabled, total)
	}
	if v, err := s.Get(ctx, "", "k", ref); err != nil || string(v) != "old" {
		t.Fatalf("Get = (%q, %v); want the old value", v, err)
	}
}

// A 2xx whose id names another secret, or no version, does not confirm the
// write. The version it stored carries the write's marker, so the answer is a
// partial save: the ref of the live replacement comes back with
// ErrRowNotWritten.
func TestPut_AnIdThatIsNotTheSecretIsAPartialSaveWhenTheWriteLanded(t *testing.T) {
	for name, id := range map[string]func(f *fakeKV) func(name, version string) string{
		"another secret": func(f *fakeKV) func(string, string) string {
			return func(_, version string) string { return f.id("secrets", "someone-else", version) }
		},
		"no version": func(f *fakeKV) func(string, string) string {
			return func(name, _ string) string { return f.id("secrets", name) }
		},
		"empty version": func(f *fakeKV) func(string, string) string {
			return func(name, _ string) string { return f.id("secrets", name, "") }
		},
		"no id": func(f *fakeKV) func(string, string) string { return func(string, string) string { return "" } },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeKV(t)
			s := newFakeStore(t, f)
			f.mu.Lock()
			f.setID = id(f)
			f.mu.Unlock()
			ref, err := s.Put(t.Context(), "", "k", "", []byte("v"), false)
			if !errors.Is(err, secretstore.ErrRowNotWritten) || ref == "" {
				t.Fatalf("Put = (%q, %v); want the live ref with ErrRowNotWritten", ref, err)
			}
			if v, err := s.Get(t.Context(), "", "k", ref); err != nil || string(v) != "v" {
				t.Fatalf("Get(%q) = (%q, %v); want the value the write stored", ref, v, err)
			}
		})
	}
}

// A 2xx without a confirming id for a write that stored nothing is a plain
// failure: no ref, no ErrRowNotWritten, and the earlier version stays the one
// the row reads.
func TestPut_AnUnconfirmedWriteThatStoredNothingIsAPlainFailure(t *testing.T) {
	f := newFakeKV(t)
	s := newFakeStore(t, f)
	ctx := t.Context()
	ref, err := s.Put(ctx, "", "k", "", []byte("old"), false)
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.dropSet, f.setID = true, func(_, version string) string { return f.id("secrets", "someone-else", version) }
	f.mu.Unlock()
	got, err := s.Put(ctx, "", "k", ref, []byte("new"), false)
	if err == nil || got != "" || errors.Is(err, secretstore.ErrRowNotWritten) {
		t.Fatalf("Put = (%q, %v); want no ref and a plain error", got, err)
	}
	if v, err := s.Get(ctx, "", "k", ref); err != nil || string(v) != "old" {
		t.Fatalf("Get = (%q, %v); want the old value", v, err)
	}
}

// When the versions cannot be listed after an unconfirmed answer, the outcome
// is unknown and the error says so: it is neither a partial save nor a clean
// failure.
func TestPut_AnUnconfirmedWriteWhoseOutcomeCannotBeReadIsUnknown(t *testing.T) {
	f := newFakeKV(t)
	s := newFakeStore(t, f)
	ctx := t.Context()
	ref, err := s.Put(ctx, "", "k", "", []byte("old"), false)
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.setID = func(_, version string) string { return f.id("secrets", "someone-else", version) }
	f.after = func(r *http.Request) { // the listing that follows the write is refused
		if r.Method == http.MethodPut {
			f.mu.Lock()
			f.force, f.after = []int{http.StatusForbidden}, nil
			f.mu.Unlock()
		}
	}
	f.mu.Unlock()
	got, err := s.Put(ctx, "", "k", ref, []byte("new"), false)
	if err == nil || got != "" || errors.Is(err, secretstore.ErrRowNotWritten) || !strings.Contains(err.Error(), "unknown") {
		t.Fatalf("Put = (%q, %v); want no ref and an error that says the outcome is unknown", got, err)
	}
}

// An id off this vault, a relative one, or one carrying a query or fragment
// is no confirmation either; the write landed, so the replacement comes back
// as a partial save, with the earlier version retired.
func TestPut_AnIdOffThisVaultIsAPartialSaveWhenTheWriteLanded(t *testing.T) {
	for name, id := range map[string]func(f *fakeKV, name, version string) string{
		"another vault": func(_ *fakeKV, name, version string) string {
			return "https://other.vault.azure.net/secrets/" + name + "/" + version
		},
		"another port": func(f *fakeKV, name, version string) string {
			return strings.TrimSuffix(f.srv.URL, "/") + "0/secrets/" + name + "/" + version
		},
		"relative": func(_ *fakeKV, name, version string) string { return "/secrets/" + name + "/" + version },
		"no scheme": func(f *fakeKV, name, version string) string {
			return strings.TrimPrefix(f.srv.URL, "http://") + "/secrets/" + name + "/" + version
		},
		"query": func(f *fakeKV, name, version string) string { return f.id("secrets", name, version) + "?x=1" },
		"fragment": func(f *fakeKV, name, version string) string {
			return f.id("secrets", name, version) + "#x"
		},
		"extra path": func(f *fakeKV, name, version string) string { return f.id("pre", "secrets", name, version) },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeKV(t)
			s := newFakeStore(t, f)
			ctx := t.Context()
			ref, err := s.Put(ctx, "", "k", "", []byte("old"), false)
			if err != nil {
				t.Fatal(err)
			}
			f.mu.Lock()
			f.setID = func(name, version string) string { return id(f, name, version) }
			f.mu.Unlock()
			got, err := s.Put(ctx, "", "k", ref, []byte("new"), false)
			if !errors.Is(err, secretstore.ErrRowNotWritten) || !strings.HasSuffix(got, "#2") {
				t.Fatalf("Put = (%q, %v); want the live ref at count 2 with ErrRowNotWritten", got, err)
			}
			sn, _, _, _ := s.parse("", "k", got)
			if enabled, total := f.liveVersions(sn); enabled != 1 || total != 2 {
				t.Fatalf("versions: %d enabled of %d; want 1 of 2", enabled, total)
			}
			if v, err := s.Get(ctx, "", "k", ref); err != nil || string(v) != "new" {
				t.Fatalf("Get through the old ref = (%q, %v); want the replacement", v, err)
			}
		})
	}
}

// A pointer written with the default port spelled out and one without it name
// the same vault, whichever way this install's vault URL is spelled; another
// port, or another case, is a different pointer.
func TestParse_TheDefaultPortSpellingNamesTheSameVault(t *testing.T) {
	mk := func(vaultURL string) *Store {
		t.Helper()
		s, err := build(Config{VaultURL: vaultURL, Auth: AuthManagedIdentity, Timeout: time.Second, Prefix: "ns1", MaxVersions: 100, Purge: PurgeAuto})
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	for _, vaultURL := range []string{"https://kv.vault.azure.net", "https://kv.vault.azure.net:443"} {
		s := mk(vaultURL)
		sn := s.secretName("alice", "pat", 7)
		want := "kv.vault.azure.net/" + sn
		for _, host := range []string{"kv.vault.azure.net", "kv.vault.azure.net:443"} {
			got, err := s.Ref("alice", "pat", host+"/"+sn+"#2")
			if err != nil || got != want {
				t.Errorf("vault %s: Ref of a pointer spelled %q = (%q, %v); want %q", vaultURL, host, got, err, want)
			}
			if _, _, n, err := s.parse("alice", "pat", host+"/"+sn+"#2"); err != nil || n != 2 {
				t.Errorf("vault %s: parse of a pointer spelled %q = (%d, %v); want it read", vaultURL, host, n, err)
			}
		}
		for _, host := range []string{"kv.vault.azure.net:8443", "kv.vault.azure.net:80", "kv.vault.azure.net:", "KV.vault.azure.net", "other.vault.azure.net:443"} {
			if _, _, _, err := s.parse("alice", "pat", host+"/"+sn+"#2"); err == nil {
				t.Errorf("vault %s: parse of a pointer spelled %q was accepted; want a refusal", vaultURL, host)
			}
		}
	}
	s := mk("https://kv.vault.azure.net:8443")
	sn := s.secretName("alice", "pat", 7)
	if _, _, _, err := s.parse("alice", "pat", "kv.vault.azure.net/"+sn+"#2"); err == nil {
		t.Error("a pointer to the default port was read by a vault on port 8443")
	}
	if _, _, _, err := s.parse("alice", "pat", "kv.vault.azure.net:8443/"+sn+"#2"); err != nil {
		t.Errorf("a pointer to the vault's own non-default port = %v; want it read", err)
	}
}

// A save that keeps a row's secret returns the pointer spelled as the row
// recorded it; one that moves to another secret spells the vault canonically.
func TestKeepSpelling_AKeptSecretKeepsTheRecordedHostSpelling(t *testing.T) {
	s, err := build(Config{VaultURL: "https://kv.vault.azure.net", Auth: AuthManagedIdentity, Timeout: time.Second, Prefix: "ns1", MaxVersions: 100, Purge: PurgeAuto})
	if err != nil {
		t.Fatal(err)
	}
	sn, other := s.secretName("alice", "pat", 7), s.secretName("alice", "pat", 8)
	for _, c := range []struct{ name, prev, ref, want string }{
		{"same secret, port spelled", "kv.vault.azure.net:443/" + sn + "#1", s.ref(sn, 2), "kv.vault.azure.net:443/" + sn + "#2"},
		{"same secret, no port", "kv.vault.azure.net/" + sn + "#1", s.ref(sn, 2), "kv.vault.azure.net/" + sn + "#2"},
		{"another secret", "kv.vault.azure.net:443/" + sn + "#1", s.ref(other, 1), "kv.vault.azure.net/" + other + "#1"},
		{"another vault", "other.vault.azure.net:443/" + sn + "#1", s.ref(sn, 2), "kv.vault.azure.net/" + sn + "#2"},
		{"no previous ref", "", s.ref(sn, 1), "kv.vault.azure.net/" + sn + "#1"},
	} {
		if got := s.keepSpelling(c.ref, c.prev); got != c.want {
			t.Errorf("%s: keepSpelling = %q; want %q", c.name, got, c.want)
		}
	}
}
