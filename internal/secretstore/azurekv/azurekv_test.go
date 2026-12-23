// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package azurekv

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/secretstore"
	"github.com/cjohnstoniv/wardyn/internal/secretstore/kek"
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

// Key Vault cannot delete old versions: every Put through a pinned ref appends
// to the same name and leaves exactly one version enabled, the one it pins.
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
		object, pin := secretstore.SplitVersion(next)
		if !strings.HasSuffix(object, "#"+strconv.Itoa(i+1)) || !versionRE.MatchString(pin) || (ref != "" && secretstore.RefObject(next) != secretstore.RefObject(ref)) {
			t.Fatalf("Put %d: ref %q after %q; want the same name, count %d, and a pinned version", i+1, next, ref, i+1)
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
// disables. A disables only what it listed before its write, so it never
// disables B's newer version, and B's ref reads B's value. A's own version is
// one B replaced: a read of A's ref is ErrVersionGone.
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
	type result struct {
		ref string
		err error
	}
	done := make(chan result, 1)
	go func() {
		ref, err := s.Put(ctx, "alice", "pat", ref, []byte("a"), false)
		done <- result{ref, err}
	}()
	<-held
	refB, err := s.Put(ctx, "alice", "pat", ref, []byte("b"), false)
	if err != nil {
		t.Fatalf("B's Put = %v", err)
	}
	close(release)
	a := <-done
	if a.err != nil {
		t.Fatalf("A's Put = %v", a.err)
	}
	sn, _, _, _ := s.parse("alice", "pat", ref)
	if enabled, total := f.liveVersions(sn); enabled != 1 || total != 3 {
		t.Fatalf("after the interleaving: %d enabled of %d; want 1 of 3", enabled, total)
	}
	if v, err := s.Get(ctx, "alice", "pat", refB); err != nil || string(v) != "b" {
		t.Fatalf("Get(B's ref) = (%q, %v); want B's value", v, err)
	}
	if v, err := s.Get(ctx, "alice", "pat", a.ref); !errors.Is(err, secretstore.ErrVersionGone) {
		t.Fatalf("Get(A's ref) = (%q, %v); want ErrVersionGone (B replaced it)", v, err)
	}
}

// The vault's own version count decides the rollover, not the row's "#<n>": a
// database writer that keeps resetting n cannot keep a generation growing
// toward Key Vault's 500-version backup limit. The reset keeps the real pin, so
// the save still appends only because the row is pinned, and the vault's count
// is what moves it on.
func TestPut_TheVaultsCountDecidesTheRollover(t *testing.T) {
	f := newFakeKV(t)
	s := newFakeStore(t, f, func(c *Config) { c.MaxVersions = 2 })
	ctx := t.Context()
	r1, _ := s.Put(ctx, "", "k", "", []byte("a"), false)
	r2, err := s.Put(ctx, "", "k", r1, []byte("b"), false)
	o2, v2 := secretstore.SplitVersion(r2)
	if err != nil || !strings.HasSuffix(o2, "#2") || !versionRE.MatchString(v2) {
		t.Fatalf("second Put = (%q, %v)", r2, err)
	}
	reset := secretstore.RefObject(r2) + "#1@" + v2
	r3, err := s.Put(ctx, "", "k", reset, []byte("c"), false)
	if err != nil {
		t.Fatal(err)
	}
	if o3, v3 := secretstore.SplitVersion(r3); secretstore.RefObject(r3) == secretstore.RefObject(r2) || !strings.HasSuffix(o3, "#1") || !versionRE.MatchString(v3) {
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
	o2, v2 := secretstore.SplitVersion(r2)
	o3, v3 := secretstore.SplitVersion(r3)
	if secretstore.RefObject(r1) != secretstore.RefObject(r2) || !strings.HasSuffix(o2, "#2") || !versionRE.MatchString(v2) ||
		secretstore.RefObject(r3) == secretstore.RefObject(r2) || !strings.HasSuffix(o3, "#1") || !versionRE.MatchString(v3) {
		t.Fatalf("refs %q, %q, %q; want a new name at #1 after two versions, each pinned", r1, r2, r3)
	}
	if v, err := s.Get(ctx, "", "k", r3); err != nil || string(v) != "c" {
		t.Fatalf("Get new generation = (%q, %v)", v, err)
	}
}

// A name a deleted secret holds (removed and re-added within the retention)
// takes another generation, whatever the purge setting: a save never purges
// it for reuse, and never recovers it.
func TestPut_DeletedNameConflict(t *testing.T) {
	for _, c := range []struct {
		name      string
		forbidden bool
		purge     string
	}{
		{"purge allowed", false, PurgeAuto},
		{"purge forbidden", true, PurgeAuto},
		{"purge never", false, PurgeNever},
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
			if object, _ := secretstore.SplitVersion(next); secretstore.RefObject(next) == secretstore.RefObject(ref) || !strings.HasSuffix(object, "#1") {
				t.Fatalf("ref %q after %q; want another generation at #1", next, ref)
			}
			f.mu.Lock()
			_, kept := f.deleted[sn]
			f.mu.Unlock()
			if n := f.count("DELETE /deletedsecrets/"); n != 0 || !kept {
				t.Fatalf("%d purge calls, deleted name kept %v; want no purge", n, kept)
			}
			if v, err := s.Get(ctx, "", "k", next); err != nil || string(v) != "new" {
				t.Fatalf("Get = (%q, %v)", v, err)
			}
		})
	}
}

// Put is PutVersion, then Disable of what the save replaced. It returns
// the pinned ref; when the disable fails, the ref comes back with an error
// wrapping ErrRowNotWritten, so the caller still records it, and the version
// it pins is the one the row reads.
func TestPut_IsPutVersionThenDisable(t *testing.T) {
	f := newFakeKV(t)
	s := newFakeStore(t, f)
	ctx := t.Context()
	ref, err := s.Put(ctx, "", "k", "", []byte("old"), false)
	if err != nil {
		t.Fatal(err)
	}
	ref2, err := s.Put(ctx, "", "k", ref, []byte("new"), false)
	if err != nil {
		t.Fatal(err)
	}
	_, v1 := secretstore.SplitVersion(ref)
	_, v2 := secretstore.SplitVersion(ref2)
	sn, _, _, _ := s.parse("", "k", ref2)
	if versionEnabled(f, sn, v1) || !versionEnabled(f, sn, v2) {
		t.Fatalf("after Put: %s enabled %v, %s enabled %v; want only the pin enabled", v1, versionEnabled(f, sn, v1), v2, versionEnabled(f, sn, v2))
	}
	if v, err := s.Get(ctx, "", "k", ref2); err != nil || string(v) != "new" {
		t.Fatalf("Get(%q) = (%q, %v); want the new value", ref2, v, err)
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
	partial, err := s.Put(ctx, "", "k", ref2, []byte("newer"), false)
	if !errors.Is(err, secretstore.ErrRowNotWritten) {
		t.Fatalf("Put with the disable refused = %v; want ErrRowNotWritten", err)
	}
	if _, pin := secretstore.SplitVersion(partial); !versionRE.MatchString(pin) {
		t.Fatalf("Put with the disable refused returned %q; want the pinned ref", partial)
	}
	if v, err := s.Get(ctx, "", "k", partial); err != nil || string(v) != "newer" {
		t.Fatalf("Get(%q) = (%q, %v); want the value the ref pins", partial, v, err)
	}
	if v, err := s.Get(ctx, "", "k", ref2); err != nil || string(v) != "new" {
		t.Fatalf("Get(%q) = (%q, %v); the version the disable missed still reads its own value", ref2, v, err)
	}
	next, err := s.Put(ctx, "", "k", partial, []byte("newest"), false)
	if err != nil || secretstore.RefObject(next) != secretstore.RefObject(partial) {
		t.Fatalf("following Put = (%q, %v); want the object %q the partial save named", next, err, secretstore.RefObject(partial))
	}
	if enabled, total := f.liveVersions(sn); enabled != 1 || total != 4 {
		t.Fatalf("after the following Put: %d enabled of %d; want 1 of 4 (it retried the missed disable)", enabled, total)
	}
}

// The disable runs on the caller's context: a cancel during it leaves the
// save done, and the pinned ref comes back with ErrRowNotWritten so the row
// still names the version it wrote.
func TestPut_ACancelDuringTheDisableStillReturnsThePinnedRef(t *testing.T) {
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
			select { // the caller sees its cancel before this answer
			case <-r.Context().Done():
			case <-time.After(5 * time.Second):
			}
		}
	}
	f.mu.Unlock()
	next, err := s.Put(cctx, "", "k", ref, []byte("new"), false)
	if !errors.Is(err, secretstore.ErrRowNotWritten) {
		t.Fatalf("Put whose context ended during the disable = (%q, %v); want ErrRowNotWritten", next, err)
	}
	if v, err := s.Get(ctx, "", "k", next); err != nil || string(v) != "new" {
		t.Fatalf("Get(%q) = (%q, %v); want the new value", next, v, err)
	}
}

// A name still being deleted answers the write 409: the save takes another
// generation at once, with no purge and no waiting.
func TestPut_ANameStillBeingDeletedTakesANewGenerationAtOnce(t *testing.T) {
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
	if n := f.count("DELETE /deletedsecrets/"); n != 0 {
		t.Fatalf("the Put checked the delete %d times; want none", n)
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
	fixClock(s, time.Unix(1_900_000_000, 0), 7) // both saves draw the same generation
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
// write. The version it stored carries the write's marker, so the lookup
// finds it and the save pins it.
func TestPut_AnIdThatIsNotTheSecretResolvesToTheVersionItStored(t *testing.T) {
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
		"not a version id": func(f *fakeKV) func(string, string) string {
			return func(name, version string) string { return f.id("secrets", name, strings.ToUpper(version)) }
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
			if _, pin := secretstore.SplitVersion(ref); err != nil || !versionRE.MatchString(pin) {
				t.Fatalf("Put = (%q, %v); want the pinned ref of the version the write stored", ref, err)
			}
			if v, err := s.Get(t.Context(), "", "k", ref); err != nil || string(v) != "v" {
				t.Fatalf("Get(%q) = (%q, %v); want the value the write stored", ref, v, err)
			}
		})
	}
}

// A 2xx without a confirming id for a write that stored nothing: the lookup
// finds no version with the write's marker, so the save fails with no ref and
// no ErrRowNotWritten, and the earlier version stays the one the row reads.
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
	lists := countCalls(f, http.MethodGet, "/versions")
	got, err := s.Put(ctx, "", "k", ref, []byte("new"), false)
	if err == nil || got != "" || errors.Is(err, secretstore.ErrRowNotWritten) || !strings.Contains(err.Error(), "not confirmed") {
		t.Fatalf("Put = (%q, %v); want no ref and the unconfirmed write's error", got, err)
	}
	if n := countCalls(f, http.MethodGet, "/versions") - lists; n != 2 {
		t.Fatalf("%d version listings; want 2 (before the write, and the lookup)", n)
	}
	if v, err := s.Get(ctx, "", "k", ref); err != nil || string(v) != "old" {
		t.Fatalf("Get = (%q, %v); want the old value", v, err)
	}
}

// When the versions cannot be listed after an unconfirmed answer, the outcome
// is unknown and the error says so, wrapping both failures: it is neither a
// pinned save nor a clean failure.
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
	if err == nil || got != "" || errors.Is(err, secretstore.ErrRowNotWritten) || !strings.Contains(err.Error(), "unknown") ||
		!strings.Contains(err.Error(), "not confirmed") || statusOf(err) != http.StatusForbidden {
		t.Fatalf("Put = (%q, %v); want no ref and an error that says the outcome is unknown, wrapping both failures", got, err)
	}
}

// An id off this vault, a relative one, or one carrying a query or fragment
// is no confirmation either; the write landed, so the lookup pins it, and Put
// disables the version it replaced. The old ref's version is gone.
func TestPut_AnIdOffThisVaultResolvesToTheVersionItStored(t *testing.T) {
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
			if object, pin := secretstore.SplitVersion(got); err != nil || !strings.HasSuffix(object, "#2") || !versionRE.MatchString(pin) {
				t.Fatalf("Put = (%q, %v); want the pinned ref at count 2", got, err)
			}
			sn, _, _, _ := s.parse("", "k", got)
			if enabled, total := f.liveVersions(sn); enabled != 1 || total != 2 {
				t.Fatalf("versions: %d enabled of %d; want 1 of 2", enabled, total)
			}
			if v, err := s.Get(ctx, "", "k", got); err != nil || string(v) != "new" {
				t.Fatalf("Get(%q) = (%q, %v); want the replacement", got, v, err)
			}
			if v, err := s.Get(ctx, "", "k", ref); !errors.Is(err, secretstore.ErrVersionGone) {
				t.Fatalf("Get through the old ref = (%q, %v); want ErrVersionGone", v, err)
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

// fixClock gives s a fixed clock and fixed random generation bits.
func fixClock(s *Store, at time.Time, bits uint32) {
	s.now = func() time.Time { return at }
	s.rand = func() uint32 { return bits }
}

// withLock runs fn holding f's lock: a test sets the fake's knobs there.
func withLock(f *fakeKV, fn func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn()
}

// countCalls counts the vault calls f answered with method whose path ends
// in suffix.
func countCalls(f *fakeKV, method, suffix string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if m, p, _ := strings.Cut(c, " "); m == method && strings.HasSuffix(p, suffix) {
			n++
		}
	}
	return n
}

// versionEnabled reports whether version v of sn exists in f and is enabled.
func versionEnabled(f *fakeKV, sn, v string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	sec := f.secrets[strings.ToLower(sn)]
	if sec == nil {
		return false
	}
	ver := sec.version(v)
	return ver != nil && ver.enabled
}

// storedVersions are the ids of sn's versions in f, in creation order.
func storedVersions(f *fakeKV, sn string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	if sec := f.secrets[strings.ToLower(sn)]; sec != nil {
		for _, v := range sec.versions {
			out = append(out, v.id)
		}
	}
	return out
}

// A pinned ref is "<object>#<n>@<version>" exactly, the version a Key
// Vault version id; anything else carrying an "@" is refused before any call.
func TestParse_PinnedRefs(t *testing.T) {
	f := newFakeKV(t)
	s := newFakeStore(t, f)
	sn := s.secretName("alice", "pat", 1<<40)
	base := s.vault + "/" + sn + "#2"
	v := strings.Repeat("0123456789abcdef", 2)
	if got, gen, n, pin, err := s.parsePinned("alice", "pat", base+"@"+v); err != nil || got != sn || gen != 1<<40 || n != 2 || pin != v {
		t.Fatalf("parsePinned(%q) = (%q, %d, %d, %q, %v)", base+"@"+v, got, gen, n, pin, err)
	}
	if _, _, n, pin, err := s.parsePinned("alice", "pat", base); err != nil || n != 2 || pin != "" {
		t.Fatalf("parsePinned of an unpinned ref = (%d, %q, %v); want it read with no pin", n, pin, err)
	}
	calls := f.count("")
	for _, ref := range []string{
		base + "@" + strings.ToUpper(v),     // uppercase
		base + "@" + v[:31],                 // 31 hex characters
		base + "@" + v + "0",                // 33
		base + "@",                          // an empty pin
		s.vault + "/" + sn + "@" + v + "#2", // "@" before "#"
		base + "@" + v + "@" + v,            // two "@"
	} {
		if _, _, _, _, err := s.parsePinned("alice", "pat", ref); err == nil || !strings.Contains(err.Error(), "refused") {
			t.Errorf("parsePinned(%q) = %v; want a refusal", ref, err)
		}
		if _, err := s.Get(t.Context(), "alice", "pat", ref); err == nil {
			t.Errorf("Get(%q) accepted a malformed pin", ref)
		}
	}
	if f.count("") != calls {
		t.Fatal("a malformed pin reached the vault")
	}
}

// How PutVersion settles each answer to its write (resolution rule).
func TestPutVersion_Resolution(t *testing.T) {
	at := time.Now().Truncate(time.Millisecond)
	const bits = 0x5a5a5
	gen0 := at.UnixMilli()<<genRandBits | bits
	setup := func(t *testing.T) (*fakeKV, *Store) {
		f := newFakeKV(t)
		s := newFakeStore(t, f)
		fixClock(s, at, bits)
		return f, s
	}
	lists := func(f *fakeKV) int { return countCalls(f, http.MethodGet, "/versions") }
	puts := func(f *fakeKV) int { return countCalls(f, http.MethodPut, "") }
	genOf := func(t *testing.T, s *Store, ref string) (string, int64) {
		t.Helper()
		sn, gen, _, err := s.parse("", "k", ref)
		if err != nil {
			t.Fatalf("parse(%q) = %v", ref, err)
		}
		return sn, gen
	}
	pinOf := func(ref string) string { _, v := secretstore.SplitVersion(ref); return v }

	t.Run("a confirmed first write is pinned with no listing", func(t *testing.T) {
		f, s := setup(t)
		w, err := s.PutVersion(t.Context(), "", "k", "", []byte("v"), false)
		if err != nil || !versionRE.MatchString(pinOf(w.Ref)) || len(w.Extra) != 0 || len(w.Superseded) != 0 || lists(f) != 0 {
			t.Fatalf("PutVersion = (%+v, %v), %d listings; want a pin, no listing", w, err, lists(f))
		}
	})
	t.Run("a lost reply, then a confirmed retry, pins the confirmed id", func(t *testing.T) {
		f, s := setup(t)
		withLock(f, func() { f.loseSetReplies = 1 })
		w, err := s.PutVersion(t.Context(), "", "k", "", []byte("v"), false)
		if err != nil {
			t.Fatal(err)
		}
		sn, _ := genOf(t, s, w.Ref)
		ids := storedVersions(f, sn)
		if len(ids) != 2 || pinOf(w.Ref) != ids[1] || len(w.Extra) != 1 || w.Extra[0] != ids[0] || puts(f) != 2 || lists(f) != 1 {
			t.Fatalf("PutVersion = %+v over versions %v (%d PUTs, %d listings); want the confirmed id pinned, Extra = the first", w, ids, puts(f), lists(f))
		}
	})
	t.Run("an undecodable 2xx resolves", func(t *testing.T) {
		f, s := setup(t)
		withLock(f, func() { f.garbleSet = true })
		w, err := s.PutVersion(t.Context(), "", "k", "", []byte("v"), false)
		if err != nil {
			t.Fatal(err)
		}
		sn, _ := genOf(t, s, w.Ref)
		if ids := storedVersions(f, sn); len(ids) != 1 || pinOf(w.Ref) != ids[0] || lists(f) != 1 {
			t.Fatalf("PutVersion = %+v over %v, %d listings; want the stored version pinned", w, ids, lists(f))
		}
	})
	t.Run("a foreign id resolves", func(t *testing.T) {
		f, s := setup(t)
		withLock(f, func() { f.setID = func(_, version string) string { return f.id("secrets", "someone-else", version) } })
		w, err := s.PutVersion(t.Context(), "", "k", "", []byte("v"), false)
		if err != nil {
			t.Fatal(err)
		}
		sn, _ := genOf(t, s, w.Ref)
		if ids := storedVersions(f, sn); len(ids) != 1 || pinOf(w.Ref) != ids[0] || lists(f) != 1 {
			t.Fatalf("PutVersion = %+v over %v, %d listings; want the stored version pinned", w, ids, lists(f))
		}
	})
	t.Run("every reply lost resolves to the newest", func(t *testing.T) {
		f, s := setup(t)
		withLock(f, func() { f.loseSetReplies = 4 })
		w, err := s.PutVersion(t.Context(), "", "k", "", []byte("v"), false)
		if err != nil {
			t.Fatal(err)
		}
		sn, _ := genOf(t, s, w.Ref)
		ids := storedVersions(f, sn)
		if len(ids) != 4 || pinOf(w.Ref) != ids[3] || len(w.Extra) != 3 || puts(f) != 4 || lists(f) != 1 {
			t.Fatalf("PutVersion = %+v over %v (%d PUTs, %d listings); want the newest pinned, the other three Extra", w, ids, puts(f), lists(f))
		}
		for _, id := range ids[:3] {
			if !slices.Contains(w.Extra, id) {
				t.Fatalf("Extra %v misses %s", w.Extra, id)
			}
		}
	})
	t.Run("a token failure before any send does not resolve", func(t *testing.T) {
		f, s := setup(t)
		s.c.mu.Lock()
		s.c.refreshAt = time.Time{} // the next call exchanges
		s.c.mu.Unlock()
		withLock(f, func() { f.tokenForce = slices.Repeat([]tokenAnswer{{400, "invalid_client", ""}}, 4) })
		_, err := s.PutVersion(t.Context(), "", "k", "", []byte("v"), false)
		if !errors.Is(err, secretstore.ErrUnavailable) || puts(f) != 0 || lists(f) != 0 {
			t.Fatalf("PutVersion = %v, %d PUTs, %d listings; want the token failure, nothing sent", err, puts(f), lists(f))
		}
	})
	t.Run("a transient answer then a 401 whose refresh fails resolves", func(t *testing.T) {
		f, s := setup(t)
		s.c.lastAttempt = time.Time{} // the 401 may refresh
		withLock(f, func() {
			f.force = []int{http.StatusServiceUnavailable}
			f.tokenForce = []tokenAnswer{{400, "invalid_client", ""}}
			f.after = func(r *http.Request) {
				if r.Method == http.MethodPut {
					f.mu.Lock()
					f.tokens, f.after = map[string]bool{}, nil // every token revoked
					f.mu.Unlock()
				}
			}
		})
		_, err := s.PutVersion(t.Context(), "", "k", "", []byte("v"), false)
		if err == nil || puts(f) != 2 || lists(f) != 1 {
			t.Fatalf("PutVersion = %v, %d PUTs, %d listings; want an error after one lookup", err, puts(f), lists(f))
		}
	})
	for _, status := range []int{http.StatusBadRequest, http.StatusForbidden} {
		t.Run("a first-attempt "+strconv.Itoa(status)+" does not resolve", func(t *testing.T) {
			f, s := setup(t)
			withLock(f, func() { f.force = []int{status} })
			_, err := s.PutVersion(t.Context(), "", "k", "", []byte("v"), false)
			if statusOf(err) != status || puts(f) != 1 || lists(f) != 0 {
				t.Fatalf("PutVersion = %v, %d PUTs, %d listings; want the %d, no listing", err, puts(f), lists(f), status)
			}
		})
	}
	t.Run("a first-attempt 409 takes the next generation with no purge", func(t *testing.T) {
		f, s := setup(t)
		withLock(f, func() { f.force = []int{http.StatusConflict} })
		w, err := s.PutVersion(t.Context(), "", "k", "", []byte("v"), false)
		if err != nil {
			t.Fatal(err)
		}
		if _, gen := genOf(t, s, w.Ref); gen != gen0+1 || puts(f) != 2 || lists(f) != 0 || f.count("DELETE") != 0 {
			t.Fatalf("PutVersion = %+v (gen %d, want %d), %d PUTs, %d listings, %d DELETEs", w, gen, gen0+1, puts(f), lists(f), f.count("DELETE"))
		}
	})
	t.Run("a retried 409 with nothing found takes the next generation", func(t *testing.T) {
		f, s := setup(t)
		withLock(f, func() { f.force = []int{http.StatusServiceUnavailable, http.StatusConflict} })
		w, err := s.PutVersion(t.Context(), "", "k", "", []byte("v"), false)
		if err != nil {
			t.Fatal(err)
		}
		if _, gen := genOf(t, s, w.Ref); gen != gen0+1 || puts(f) != 3 || lists(f) != 1 || f.count("DELETE") != 0 {
			t.Fatalf("PutVersion = %+v (gen %d, want %d), %d PUTs, %d listings, %d DELETEs", w, gen, gen0+1, puts(f), lists(f), f.count("DELETE"))
		}
	})
	t.Run("a failed lookup wraps both errors", func(t *testing.T) {
		f, s := setup(t)
		withLock(f, func() {
			f.setID = func(_, version string) string { return f.id("secrets", "someone-else", version) }
			f.after = func(r *http.Request) {
				if r.Method == http.MethodPut {
					f.mu.Lock()
					f.force, f.after = slices.Repeat([]int{http.StatusServiceUnavailable}, 4), nil
					f.mu.Unlock()
				}
			}
		})
		w, err := s.PutVersion(t.Context(), "", "k", "", []byte("v"), false)
		if w.Ref != "" || !errors.Is(err, secretstore.ErrUnavailable) || !strings.Contains(err.Error(), "not confirmed") || !strings.Contains(err.Error(), "503") {
			t.Fatalf("PutVersion = (%+v, %v); want both failures, transient", w, err)
		}
	})
	t.Run("the caller's deadline bounds the save", func(t *testing.T) {
		f, s := setup(t)
		release := make(chan struct{})
		defer close(release)
		withLock(f, func() {
			f.before = func(r *http.Request) {
				if r.Method == http.MethodPut {
					<-release
				}
			}
		})
		ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
		defer cancel()
		start := time.Now()
		w, err := s.PutVersion(ctx, "", "k", "", []byte("v"), false)
		if err == nil || w.Ref != "" || time.Since(start) > 5*time.Second {
			t.Fatalf("PutVersion = (%+v, %v) after %v; want an error by the deadline", w, err, time.Since(start))
		}
	})
	t.Run("a disabled version is not pinned", func(t *testing.T) {
		f, s := setup(t)
		withLock(f, func() { f.createDisabled = true })
		w, err := s.PutVersion(t.Context(), "", "k", "", []byte("v"), false)
		if err == nil || w.Ref != "" || !strings.Contains(err.Error(), "disabled") || lists(f) != 1 {
			t.Fatalf("PutVersion = (%+v, %v), %d listings; want no pin after one lookup", w, err, lists(f))
		}
	})
	for name, force := range map[string][]int{"first": {http.StatusNotFound}, "retried": {http.StatusServiceUnavailable, http.StatusNotFound}} {
		t.Run("a "+name+" 404 with nothing found is an error", func(t *testing.T) {
			f, s := setup(t)
			withLock(f, func() { f.force = force })
			w, err := s.PutVersion(t.Context(), "", "k", "", []byte("v"), false)
			wantLists := len(force) - 1
			if err == nil || w.Ref != "" || !strings.Contains(err.Error(), "404") || lists(f) != wantLists {
				t.Fatalf("PutVersion = (%+v, %v), %d listings; want an error naming the 404, %d listings", w, err, lists(f), wantLists)
			}
		})
	}
	t.Run("three 409s then a success", func(t *testing.T) {
		f, s := setup(t)
		withLock(f, func() { f.force = slices.Repeat([]int{http.StatusConflict}, 3) })
		if _, err := s.PutVersion(t.Context(), "", "k", "", []byte("v"), false); err != nil || puts(f) != 4 {
			t.Fatalf("PutVersion = %v after %d PUTs; want success on the fourth", err, puts(f))
		}
	})
	for _, size := range []int{25, 1} { // the repeat on the same page, then on the next
		t.Run("a repeated winning version is pinned once, page size "+strconv.Itoa(size), func(t *testing.T) {
			f, s := setup(t)
			withLock(f, func() {
				f.listTwice, f.pageSize = true, size
				f.setID = func(_, version string) string { return f.id("secrets", "someone-else", version) }
			})
			w, err := s.PutVersion(t.Context(), "", "k", "", []byte("v"), false)
			if err != nil {
				t.Fatal(err)
			}
			sn, _ := genOf(t, s, w.Ref)
			if ids := storedVersions(f, sn); len(ids) != 1 || pinOf(w.Ref) != ids[0] || len(w.Extra) != 0 {
				t.Fatalf("PutVersion = %+v over %v; want the version pinned and no Extra", w, ids)
			}
		})
		t.Run("a lost reply with every version listed twice, page size "+strconv.Itoa(size), func(t *testing.T) {
			f, s := setup(t)
			withLock(f, func() { f.listTwice, f.pageSize, f.loseSetReplies = true, size, 1 })
			w, err := s.PutVersion(t.Context(), "", "k", "", []byte("v"), false)
			if err != nil {
				t.Fatal(err)
			}
			sn, _ := genOf(t, s, w.Ref)
			if ids := storedVersions(f, sn); len(ids) != 2 || pinOf(w.Ref) != ids[1] || !slices.Equal(w.Extra, []string{ids[0]}) {
				t.Fatalf("PutVersion = %+v over %v; want the second pinned, Extra exactly the first", w, ids)
			}
		})
	}
	t.Run("a Set id with an escaped digit resolves to the version", func(t *testing.T) {
		f, s := setup(t)
		withLock(f, func() {
			f.setID = func(name, version string) string {
				return f.id("secrets", name, fmt.Sprintf("%%%02x", version[0])+version[1:])
			}
		})
		w, err := s.PutVersion(t.Context(), "", "k", "", []byte("v"), false)
		if err != nil {
			t.Fatal(err)
		}
		sn, _ := genOf(t, s, w.Ref)
		if ids := storedVersions(f, sn); len(ids) != 1 || pinOf(w.Ref) != ids[0] || lists(f) != 1 {
			t.Fatalf("PutVersion = %+v over %v, %d listings; want the stored version pinned as the vault spells it", w, ids, lists(f))
		}
		if v, err := s.Get(t.Context(), "", "k", w.Ref); err != nil || string(v) != "v" {
			t.Fatalf("Get(%q) = (%q, %v)", w.Ref, v, err)
		}
	})
	t.Run("four 409s are an error", func(t *testing.T) {
		f, s := setup(t)
		withLock(f, func() { f.force = slices.Repeat([]int{http.StatusConflict}, 4) })
		if _, err := s.PutVersion(t.Context(), "", "k", "", []byte("v"), false); statusOf(err) != http.StatusConflict || puts(f) != 4 {
			t.Fatalf("PutVersion = %v after %d PUTs; want the 409 after four", err, puts(f))
		}
	})
}

// A save appends only to a generation its row is pinned to.
func TestPutVersion_AppendsOnlyToAPinnedGeneration(t *testing.T) {
	f := newFakeKV(t)
	s := newFakeStore(t, f)
	ctx := t.Context()
	at := time.Now().Truncate(time.Millisecond)
	fixClock(s, at, 1)
	w1, err := s.PutVersion(ctx, "", "k", "", []byte("a"), false)
	if err != nil {
		t.Fatal(err)
	}
	_, v1 := secretstore.SplitVersion(w1.Ref)
	w2, err := s.PutVersion(ctx, "", "k", w1.Ref, []byte("b"), false)
	if o2, _ := secretstore.SplitVersion(w2.Ref); err != nil || secretstore.RefObject(w2.Ref) != secretstore.RefObject(w1.Ref) || !strings.HasSuffix(o2, "#2") || !slices.Equal(w2.Superseded, []string{v1}) {
		t.Fatalf("a pinned prev: (%+v, %v); want an append at #2 superseding %s", w2, err, v1)
	}
	unpinned, _ := secretstore.SplitVersion(w2.Ref)
	fixClock(s, at.Add(time.Millisecond), 1)
	w3, err := s.PutVersion(ctx, "", "k", unpinned, []byte("c"), false)
	if err != nil || secretstore.RefObject(w3.Ref) == secretstore.RefObject(w2.Ref) || len(w3.Superseded) != 0 {
		t.Fatalf("an unpinned prev: (%+v, %v); want a new generation superseding nothing", w3, err)
	}
	fixClock(s, at.Add(2*time.Millisecond), 1)
	w4, err := s.PutVersion(ctx, "", "k", w3.Ref, []byte("d"), true)
	if err != nil || secretstore.RefObject(w4.Ref) == secretstore.RefObject(w3.Ref) {
		t.Fatalf("createOnly: (%+v, %v); want a new generation", w4, err)
	}
	s.maxVersions = 1
	fixClock(s, at.Add(3*time.Millisecond), 1)
	w5, err := s.PutVersion(ctx, "", "k", w4.Ref, []byte("e"), false)
	if err != nil || secretstore.RefObject(w5.Ref) == secretstore.RefObject(w4.Ref) || len(w5.Superseded) != 0 {
		t.Fatalf("a full generation: (%+v, %v); want a new generation", w5, err)
	}
	// The clock behind the unpinned prev's own generation: old+1.
	_, old, _, _ := s.parse("", "k", w5.Ref)
	fixClock(s, at.Add(-time.Hour), 1)
	back, _ := secretstore.SplitVersion(w5.Ref)
	w6, err := s.PutVersion(ctx, "", "k", back, []byte("f"), false)
	if _, gen, _, perr := s.parse("", "k", w6.Ref); err != nil || perr != nil || gen != old+1 {
		t.Fatalf("clock behind: (%+v, %v); want generation %d", w6, err, old+1)
	}
}

// A fresh generation is the Unix millisecond above 20 random bits, or
// old+1 when that is larger.
func TestNewGen_LayoutAndOrder(t *testing.T) {
	f := newFakeKV(t)
	s := newFakeStore(t, f)
	at := time.Now().Truncate(time.Millisecond)
	fixClock(s, at, 0xabcde)
	g := s.newGen(0)
	if g != at.UnixMilli()<<20|0xabcde {
		t.Fatalf("newGen = %d; want ms<<20 | r = %d", g, at.UnixMilli()<<20|0xabcde)
	}
	if n := len(strconv.FormatInt(g, 36)); n != 12 {
		t.Fatalf("generation %d is %d base36 characters; want 12", g, n)
	}
	if g <= at.Unix() {
		t.Fatal("a new generation is not above an earlier release's Unix-second generation")
	}
	if _, got, _, err := s.parse("", "k", s.ref(s.secretName("", "k", g), 1)); err != nil || got != g {
		t.Fatalf("parse round trip = (%d, %v); want %d", got, err, g)
	}
	if got := s.newGen(g + 100); got != g+101 {
		t.Fatalf("newGen with the clock behind = %d; want old+1 = %d", got, g+101)
	}
	fixClock(s, at, 0xabcdf)
	if s.newGen(0) == g {
		t.Fatal("the same millisecond with other bits gave the same generation")
	}
	fixClock(s, at, 0xfff00000|0xabcde) // only the low 20 bits count
	if s.newGen(0) != g {
		t.Fatal("bits above the low 20 changed the generation")
	}

	long := newFakeStore(t, f, func(c *Config) { c.Prefix = strings.Repeat("a", 63) })
	fixClock(long, time.UnixMilli(1<<43-1), 1<<20-1)
	lg := long.newGen(0)
	name := long.secretName("", "op", lg) // kind operator
	if lg <= 0 || len(name) > 120 || !kvNameRE.MatchString(name) || !strings.Contains(name, "-operator-") {
		t.Fatalf("the longest name %q (%d characters, generation %d); want <= 120 and valid", name, len(name), lg)
	}
	if _, got, _, err := long.parse("", "op", long.ref(name, 1)); err != nil || got != lg {
		t.Fatalf("the longest name's round trip = (%d, %v)", got, err)
	}

	// A 409 on a deleted name takes another generation, with no purge.
	ref, err := s.Put(t.Context(), "", "k", "", []byte("old"), false)
	if err != nil {
		t.Fatal(err)
	}
	sn, _, _, _ := s.parse("", "k", ref)
	f.mu.Lock()
	f.deleted[sn] = f.secrets[sn]
	delete(f.secrets, sn)
	f.mu.Unlock()
	w, err := s.PutVersion(t.Context(), "", "k", ref, []byte("new"), false)
	if err != nil || secretstore.RefObject(w.Ref) == secretstore.RefObject(ref) || f.count("DELETE") != 0 {
		t.Fatalf("PutVersion over a deleted name = (%+v, %v), %d DELETEs; want another generation, no purge", w, err, f.count("DELETE"))
	}
}

// A pinned ref reads its version, never the newest.
func TestGet_ReadsThePinNotTheNewest(t *testing.T) {
	f := newFakeKV(t)
	s := newFakeStore(t, f)
	ctx := t.Context()
	ref, err := s.Put(ctx, "alice", "pat", "", []byte("a"), false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.PutVersion(ctx, "alice", "pat", ref, []byte("b"), false); err != nil { // newer, enabled, bound
		t.Fatal(err)
	}
	if v, err := s.Get(ctx, "alice", "pat", ref); err != nil || string(v) != "a" {
		t.Fatalf("Get(pinned) = (%q, %v); want the pinned value", v, err)
	}
	object, _ := secretstore.SplitVersion(ref)
	if v, err := s.Get(ctx, "alice", "pat", object); err != nil || string(v) != "b" {
		t.Fatalf("Get(unpinned) = (%q, %v); want the newest", v, err)
	}
}

// ErrVersionGone is only a version deleted (404) or disabled (403
// SecretDisabled); any other refusal is not.
func TestGet_OnlyAGoneVersionIsErrVersionGone(t *testing.T) {
	f := newFakeKV(t)
	s := newFakeStore(t, f)
	ctx := t.Context()
	put := func(name string) (string, string) {
		ref, err := s.Put(ctx, "", name, "", []byte("v"), false)
		if err != nil {
			t.Fatal(err)
		}
		sn, _, _, _ := s.parse("", name, ref)
		return ref, sn
	}
	ref, _ := put("a") // a pin the vault never held
	object, _ := secretstore.SplitVersion(ref)
	if _, err := s.Get(ctx, "", "a", object+"@"+strings.Repeat("0", 32)); !errors.Is(err, secretstore.ErrVersionGone) {
		t.Errorf("pinned 404 = %v; want ErrVersionGone", err)
	}
	ref, _ = put("b")
	_, v := secretstore.SplitVersion(ref)
	if err := s.Disable(ctx, "", "b", ref, []string{v}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Get(ctx, "", "b", ref); !errors.Is(err, secretstore.ErrVersionGone) || !errors.Is(err, kek.ErrAccess) {
		t.Errorf("pinned 403 SecretDisabled = %v; want ErrVersionGone, still matching kek.ErrAccess", err)
	}
	ref, sn := put("c")
	object, _ = secretstore.SplitVersion(ref)
	f.mu.Lock()
	delete(f.secrets, sn)
	f.mu.Unlock()
	if _, err := s.Get(ctx, "", "c", object); !errors.Is(err, secretstore.ErrVersionGone) {
		t.Errorf("unpinned 404 = %v; want ErrVersionGone", err)
	}
	ref, sn = put("d")
	f.mu.Lock()
	f.denyPath = sn
	f.mu.Unlock()
	if _, err := s.Get(ctx, "", "d", ref); err == nil || errors.Is(err, secretstore.ErrVersionGone) || statusOf(err) != http.StatusForbidden || innerCode(err) != "ForbiddenByRbac" {
		t.Errorf("403 ForbiddenByRbac = %v; want a refusal that is not ErrVersionGone", err)
	}
}

// Disable turns off exactly the versions named, of the row's own secret.
func TestDisable_TouchesOnlyTheNamedVersions(t *testing.T) {
	f := newFakeKV(t)
	s := newFakeStore(t, f)
	ctx := t.Context()
	prev := ""
	for _, v := range []string{"a", "b", "c"} {
		w, err := s.PutVersion(ctx, "alice", "pat", prev, []byte(v), false)
		if err != nil {
			t.Fatal(err)
		}
		prev = w.Ref
	}
	sn, _, _, _ := s.parse("alice", "pat", prev)
	ids := storedVersions(f, sn)
	patches := f.count("PATCH")
	if err := s.Disable(ctx, "alice", "pat", prev, []string{ids[0], "NOT-A-VERSION", strings.Repeat("0", 32)}); err != nil {
		t.Fatalf("Disable = %v; want a 404 counted as done", err)
	}
	if versionEnabled(f, sn, ids[0]) || !versionEnabled(f, sn, ids[1]) || !versionEnabled(f, sn, ids[2]) {
		t.Fatalf("after Disable(%s): want only it disabled", ids[0])
	}
	if n := f.count("PATCH") - patches; n != 2 {
		t.Fatalf("%d PATCHes; want 2 (the malformed id skipped)", n)
	}
	patches = f.count("PATCH")
	if err := s.Disable(ctx, "bob", "pat", prev, []string{ids[1]}); err == nil || !strings.Contains(err.Error(), "refused") {
		t.Fatalf("Disable through another row = %v; want a refusal", err)
	}
	if f.count("PATCH") != patches || !versionEnabled(f, sn, ids[1]) {
		t.Fatal("a refused ref still disabled a version")
	}
}

// Check of a pinned ref needs that version listed, enabled and bound.
func TestCheck_PinnedVersion(t *testing.T) {
	f := newFakeKV(t)
	s := newFakeStore(t, f)
	ctx := t.Context()
	w1, err := s.PutVersion(ctx, "", "k", "", []byte("a"), false)
	if err != nil {
		t.Fatal(err)
	}
	w2, err := s.PutVersion(ctx, "", "k", w1.Ref, []byte("b"), false)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Check(ctx, "", "k", w1.Ref); err != nil {
		t.Fatalf("Check of an enabled, bound pin that is not the newest = %v", err)
	}
	object, v1 := secretstore.SplitVersion(w1.Ref)
	if err := s.Check(ctx, "", "k", object+"@"+strings.Repeat("0", 32)); err == nil {
		t.Fatal("Check accepted a pin the listing does not hold")
	}
	if err := s.Disable(ctx, "", "k", w1.Ref, []string{v1}); err != nil {
		t.Fatal(err)
	}
	if err := s.Check(ctx, "", "k", w1.Ref); err == nil {
		t.Fatal("Check accepted a disabled pin")
	}
	sn, _, _, _ := s.parse("", "k", w2.Ref)
	f.mu.Lock()
	sec := f.secrets[sn]
	sec.versions[len(sec.versions)-1].tags[tagName] = "other"
	f.mu.Unlock()
	if err := s.Check(ctx, "", "k", w2.Ref); err == nil || !strings.Contains(err.Error(), tagName) {
		t.Fatalf("Check of a pin bound to another row = %v; want a refusal naming the tag", err)
	}
}

// The object part of a pinned ref is exactly the grammar earlier releases
// parse; only the "@<version>" is new.
func TestPutVersion_ObjectPartIsTheOldGrammar(t *testing.T) {
	f := newFakeKV(t)
	s := newFakeStore(t, f)
	ctx := t.Context()
	old := regexp.MustCompile(`^` + regexp.QuoteMeta(s.vault+"/"+s.stem("alice", "pat")) + `-g[0-9a-z]+#[1-9][0-9]*$`)
	prev := ""
	for _, v := range []string{"a", "b"} {
		w, err := s.PutVersion(ctx, "alice", "pat", prev, []byte(v), false)
		if err != nil {
			t.Fatal(err)
		}
		object, pin := secretstore.SplitVersion(w.Ref)
		if !old.MatchString(object) || !versionRE.MatchString(pin) || w.Ref != object+"@"+pin {
			t.Fatalf("ref %q: object %q, pin %q; want the old grammar plus @<version>", w.Ref, object, pin)
		}
		sn1, g1, n1, err1 := s.parse("alice", "pat", object)
		sn2, g2, n2, err2 := s.parse("alice", "pat", w.Ref)
		if err1 != nil || err2 != nil || sn1 != sn2 || g1 != g2 || n1 != n2 || secretstore.RefObject(object) != secretstore.RefObject(w.Ref) {
			t.Fatalf("parse of the object and of the pinned ref differ: (%s %d %d %v), (%s %d %d %v)", sn1, g1, n1, err1, sn2, g2, n2, err2)
		}
		if a, _ := s.Ref("alice", "pat", object); a != s.vault+"/"+sn1 {
			t.Fatalf("Ref(%q) = %q", object, a)
		}
		prev = w.Ref
	}
}

// A version a short listing leaves out is not superseded, so it is not
// disabled; the row still reads exactly its pin.
func TestPutVersion_AShortListingOnlyDisablesFewer(t *testing.T) {
	f := newFakeKV(t)
	s := newFakeStore(t, f)
	ctx := t.Context()
	w1, err := s.PutVersion(ctx, "", "k", "", []byte("a"), false)
	if err != nil {
		t.Fatal(err)
	}
	w2, err := s.PutVersion(ctx, "", "k", w1.Ref, []byte("b"), false) // both left enabled
	if err != nil {
		t.Fatal(err)
	}
	_, v1 := secretstore.SplitVersion(w1.Ref)
	_, v2 := secretstore.SplitVersion(w2.Ref)
	f.mu.Lock()
	f.hideVersions = map[string]bool{v1: true}
	f.mu.Unlock()
	ref, err := s.Put(ctx, "", "k", w2.Ref, []byte("c"), false)
	if err != nil {
		t.Fatal(err)
	}
	sn, _, _, _ := s.parse("", "k", ref)
	if !versionEnabled(f, sn, v1) || versionEnabled(f, sn, v2) {
		t.Fatalf("after a listing without %s: want it still enabled and %s disabled", v1, v2)
	}
	if v, err := s.Get(ctx, "", "k", ref); err != nil || string(v) != "c" {
		t.Fatalf("Get = (%q, %v); want the pin's value", v, err)
	}
}

// A Delete under KeepRecoverable soft-deletes and never purges, even
// with PurgeAuto; without it, the purge runs as configured.
func TestDelete_KeepRecoverableNeverPurges(t *testing.T) {
	f := newFakeKV(t)
	s := newFakeStore(t, f, func(c *Config) { c.Purge = PurgeAuto })
	ref, err := s.Put(t.Context(), "", "kept", "", []byte("v"), false)
	if err != nil {
		t.Fatal(err)
	}
	sn, _, _, _ := s.parse("", "kept", ref)
	ctx, rep := secretstore.WithDeleteReport(t.Context())
	if err := s.Delete(secretstore.WithKeepRecoverable(ctx), "", "kept", ref); err != nil {
		t.Fatalf("Delete = %v", err)
	}
	f.mu.Lock()
	_, soft := f.deleted[sn]
	f.mu.Unlock()
	if !soft || f.count("DELETE /secrets/") != 1 || f.count("DELETE /deletedsecrets/") != 0 || rep.Purged || rep.RecoverableDays != 90 {
		t.Fatalf("Delete under KeepRecoverable: soft-deleted %v, %d purges, report %+v; want kept, no purge, 90 days", soft, f.count("DELETE /deletedsecrets/"), *rep)
	}

	ref, err = s.Put(t.Context(), "", "gone", "", []byte("v"), false)
	if err != nil {
		t.Fatal(err)
	}
	sn, _, _, _ = s.parse("", "gone", ref)
	ctx, rep = secretstore.WithDeleteReport(t.Context())
	if err := s.Delete(ctx, "", "gone", ref); err != nil {
		t.Fatalf("Delete = %v", err)
	}
	f.mu.Lock()
	_, soft = f.deleted[sn]
	f.mu.Unlock()
	if soft || !rep.Purged {
		t.Fatalf("Delete without the flag: soft-deleted %v, report %+v; want it purged", soft, *rep)
	}
}

// A listing that names the winning version twice, across pages, never puts it
// among the versions to disable: the save's clean-up never PATCHes its pin.
func TestPut_ARepeatedWinningVersionIsNeverDisabled(t *testing.T) {
	f := newFakeKV(t)
	s := newFakeStore(t, f)
	ctx := t.Context()
	old, err := s.Put(ctx, "", "k", "", []byte("old"), false)
	if err != nil {
		t.Fatal(err)
	}
	withLock(f, func() {
		f.listTwice, f.pageSize = true, 1
		f.setID = func(_, version string) string { return f.id("secrets", "someone-else", version) }
	})
	ref, err := s.Put(ctx, "", "k", old, []byte("new"), false)
	if err != nil {
		t.Fatal(err)
	}
	_, pin := secretstore.SplitVersion(ref)
	_, was := secretstore.SplitVersion(old)
	sn, _, _, _ := s.parse("", "k", ref)
	if n := countCalls(f, http.MethodPatch, "/"+pin); n != 0 || !versionEnabled(f, sn, pin) || versionEnabled(f, sn, was) {
		t.Fatalf("%d PATCHes of the pin %s; want none, the pin enabled and %s disabled", n, pin, was)
	}
	if v, err := s.Get(ctx, "", "k", ref); err != nil || string(v) != "new" {
		t.Fatalf("Get(%q) = (%q, %v)", ref, v, err)
	}
}

// A Set answer naming a version the secret held before the write does not
// confirm it: the save is settled by its own marker, and with no version of
// its own it fails rather than pin, and retire, the older one.
func TestPutVersion_ASetIdListedBeforeTheWriteIsNotConfirmed(t *testing.T) {
	f := newFakeKV(t)
	s := newFakeStore(t, f)
	ctx := t.Context()
	old, err := s.Put(ctx, "", "k", "", []byte("old"), false)
	if err != nil {
		t.Fatal(err)
	}
	_, va := secretstore.SplitVersion(old)
	withLock(f, func() { f.setID = func(name, _ string) string { return f.id("secrets", name, va) } })
	w, err := s.PutVersion(ctx, "", "k", old, []byte("new"), false)
	if err != nil {
		t.Fatal(err)
	}
	sn, _, _, _ := s.parse("", "k", w.Ref)
	ids := storedVersions(f, sn)
	if _, pin := secretstore.SplitVersion(w.Ref); len(ids) != 2 || pin == va || pin != ids[1] || !slices.Equal(w.Superseded, []string{va}) {
		t.Fatalf("PutVersion with a stale Set id = %+v over %v; want the new version pinned, superseding %s", w, ids, va)
	}
	if v, err := s.Get(ctx, "", "k", w.Ref); err != nil || string(v) != "new" {
		t.Fatalf("Get(%q) = (%q, %v)", w.Ref, v, err)
	}
	withLock(f, func() { f.dropSet = true })
	w2, err := s.PutVersion(ctx, "", "k", w.Ref, []byte("newer"), false)
	if err == nil || w2.Ref != "" || !strings.Contains(err.Error(), "before the write") {
		t.Fatalf("PutVersion with a stale Set id and nothing stored = (%+v, %v); want no pin and an error", w2, err)
	}
}

// A version listed before the write counts as held whatever its id's spelling:
// an entry that escapes a hex digit of the version the Set answer names is
// still that version, so the write is not confirmed and the save is settled by
// its marker instead of pinning the older version.
func TestConfirmWrite_AnEscapedListedIdIsStillHeldBefore(t *testing.T) {
	f := newFakeKV(t)
	s := newFakeStore(t, f)
	sn := s.secretName("", "k", 1)
	v := "0123456789abcdef0123456789abcdef"
	escaped := "%30" + v[1:]
	listed := []bundle{{ID: f.id("secrets", sn, escaped)}}
	if _, ok := s.versionIn(listed[0].ID, sn); ok {
		t.Fatalf("versionIn accepted the escaped id %q; the test needs a spelling it refuses", listed[0].ID)
	}
	if got, err := s.confirmWrite(http.StatusOK, f.id("secrets", sn, v), sn, listed); err == nil || !strings.Contains(err.Error(), "before the write") {
		t.Fatalf("confirmWrite with the version listed escaped = (%q, %v); want it refused as held before the write", got, err)
	}
	other := []bundle{{ID: f.id("secrets", sn, "ffffffffffffffffffffffffffffffff")}}
	if got, err := s.confirmWrite(http.StatusOK, f.id("secrets", sn, v), sn, other); err != nil || got != v {
		t.Fatalf("confirmWrite with another version listed = (%q, %v); want %s confirmed", got, err, v)
	}
}

// heldVersion errs towards held: every spelling of a listed id that versionIn
// refuses but that still carries the version in any case counts as held, and an
// id that carries no such version does not.
func TestHeldVersion_NonCanonicalSpellings(t *testing.T) {
	f := newFakeKV(t)
	s := newFakeStore(t, f)
	sn := s.secretName("", "k", 1)
	v := "0123456789abcdef0123456789abcdef"
	other := "ffffffffffffffffffffffffffffffff"
	base := f.id("secrets", sn, v)
	for name, tc := range map[string]struct {
		id   string
		want bool
	}{
		"canonical, the version":                 {base, true},
		"canonical, another version":             {f.id("secrets", sn, other), false},
		"a trailing slash":                       {base + "/", true},
		"upper-case hex":                         {f.id("secrets", sn, strings.ToUpper(v)), true},
		"a trailing space":                       {base + " ", true},
		"a query":                                {base + "?x=1", true},
		"a fragment":                             {base + "#x", true},
		"an escaped digit":                       {f.id("secrets", sn, "%30"+v[1:]), true},
		"an id that does not parse":              {base + "%zz", true},
		"an opaque id":                           {"urn:x:secrets/" + sn + "/" + v, true},
		"another vault":                          {"https://other.vault.azure.net/secrets/" + sn + "/" + v, true},
		"upper-case hex of another version":      {f.id("secrets", sn, strings.ToUpper(other)) + "/", false},
		"the secret without a version":           {f.id("secrets", sn), false},
		"an opaque id without the version":       {"urn:x:secrets/" + sn + "/" + other, false},
		"an id that does not parse, no version":  {f.id("secrets", sn, other) + "%zz", false},
		"a version that is only part of the hex": {f.id("secrets", sn, v[:31]), false},
	} {
		if got := s.heldVersion(tc.id, sn, v); got != tc.want {
			t.Errorf("%s: heldVersion(%q) = %v, want %v", name, tc.id, got, tc.want)
		}
	}
}

// written lists as superseded only the versions versionIn reads from an id: an
// id of another secret or another vault that ends in a version is not a
// version of this secret, so disabling it would be wrong.
func TestWritten_SupersedesOnlyVersionsVersionInReads(t *testing.T) {
	f := newFakeKV(t)
	s := newFakeStore(t, f)
	sn := s.secretName("", "k", 1)
	mine, elsewhere, vault, upper := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", "cccccccccccccccccccccccccccccccc", "dddddddddddddddddddddddddddddddd"
	older := []bundle{
		{ID: f.id("secrets", sn, mine)},
		{ID: f.id("secrets", "someone-else", elsewhere)},
		{ID: "https://other.vault.azure.net/secrets/" + sn + "/" + vault},
		{ID: f.id("secrets", sn, strings.ToUpper(upper)) + "/"},
	}
	w := s.written(sn, "", "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee", older)
	if !slices.Equal(w.Superseded, []string{mine}) {
		t.Fatalf("written superseded %v; want only %s, the one id versionIn reads", w.Superseded, mine)
	}
}

// Check matches a pin only against an id versionIn reads: a listed id of
// another vault that ends in the pinned version does not hold it.
func TestCheck_ThePinNeedsAnIdVersionInReads(t *testing.T) {
	f := newFakeKV(t)
	s := newFakeStore(t, f)
	ctx := t.Context()
	w, err := s.PutVersion(ctx, "", "k", "", []byte("a"), false)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Check(ctx, "", "k", w.Ref); err != nil {
		t.Fatalf("Check with the canonical id listed = %v", err)
	}
	withLock(f, func() { f.idHost = "https://other.vault.azure.net" })
	if err := s.Check(ctx, "", "k", w.Ref); err == nil {
		t.Fatal("Check matched a pin against an id of another vault")
	}
}

// A pinned read is served only by an answer whose id names exactly that
// version of the row's secret in this vault.
func TestGet_ThePinIsTheVersionTheAnswerNames(t *testing.T) {
	f := newFakeKV(t)
	s := newFakeStore(t, f)
	ctx := t.Context()
	ref, err := s.Put(ctx, "", "k", "", []byte("v"), false)
	if err != nil {
		t.Fatal(err)
	}
	sn, _, _, _ := s.parse("", "k", ref)
	_, pin := secretstore.SplitVersion(ref)
	for name, id := range map[string]string{
		"another secret, the same version": f.id("secrets", "someone-else", pin),
		"an escaped digit":                 f.id("secrets", sn, fmt.Sprintf("%%%02x", pin[0])+pin[1:]),
		"another vault":                    "https://other.vault.azure.net/secrets/" + sn + "/" + pin,
		"another version":                  f.id("secrets", sn, strings.Repeat("0", 32)),
	} {
		withLock(f, func() { f.served = func(m map[string]any) { m["id"] = id } })
		if v, err := s.Get(ctx, "", "k", ref); err == nil || !strings.Contains(err.Error(), "another version") {
			t.Errorf("%s: Get = (%q, %v); want a refusal", name, v, err)
		}
	}
	withLock(f, func() { f.served = nil })
	if v, err := s.Get(ctx, "", "k", ref); err != nil || string(v) != "v" {
		t.Fatalf("Get = (%q, %v)", v, err)
	}
}
