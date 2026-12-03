// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Integration tests for the people directory (GET /people's store half). Guarded by
// WARDYN_TEST_PG; skipped cleanly when unset.
package store_test

import (
	"context"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

func listingByPrincipal(t *testing.T, people []store.PersonListing, principal string) store.PersonListing {
	t.Helper()
	for _, p := range people {
		if p.Principal == principal {
			return p
		}
	}
	t.Fatalf("directory has no %q in %v", principal, principals(people))
	return store.PersonListing{}
}

func principals(people []store.PersonListing) []string {
	out := make([]string, len(people))
	for i, p := range people {
		out[i] = p.Principal
	}
	return out
}

// A pre-created person who never signed in, a sub-keyed Entra user with no people row and a
// deactivated person are each listed with the right fields.
func TestPG_PeopleDirectory_RowsAndFields(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	st := store.NewPG(pool)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)

	if _, _, err := st.CreatePerson(ctx, types.Person{Principal: "pre-1", Email: "pre@corp.example", CreatedBy: "admin"}); err != nil {
		t.Fatalf("create person: %v", err)
	}
	oid := uuid.NewString()
	if _, err := st.UpsertLoginIdentity(ctx, store.LoginIdentity{
		Principal: "pairwise-" + oid, Issuer: idIssuer, TenantID: idTenant, ObjectID: oid, Email: "Pat@Corp.Example",
	}, now.Add(-time.Hour)); err != nil {
		t.Fatalf("entra sign-in: %v", err)
	}
	if _, err := st.UpsertLoginIdentity(ctx, store.LoginIdentity{Principal: "dex-1", Issuer: "https://dex.example", Email: "gone@corp.example"}, now); err != nil {
		t.Fatalf("oidc sign-in: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE principal_identities SET deactivated_at = $1 WHERE principal = 'dex-1'`, now); err != nil {
		t.Fatalf("deactivate: %v", err)
	}
	// An identity row written before its first sign-in binds has no principal and is not a person yet.
	if _, err := pool.Exec(ctx, `INSERT INTO principal_identities (issuer, email_lower) VALUES ('https://dex.example', 'unbound@corp.example')`); err != nil {
		t.Fatalf("unbound identity: %v", err)
	}

	page, err := st.ListPeopleDirectory(ctx, store.PeopleDirectoryFilter{})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(page.People) != 3 || page.Next != "" {
		t.Fatalf("directory = %v next %q, want the three people on one page", principals(page.People), page.Next)
	}

	pre := listingByPrincipal(t, page.People, "pre-1")
	if !pre.PreCreated || pre.Email != "pre@corp.example" || pre.Entra || pre.FirstSignInAt != nil || pre.LastSignInAt != nil || pre.DeactivatedAt != nil || pre.ActiveSessions != 0 {
		t.Errorf("pre-created person = %+v", pre)
	}
	entra := listingByPrincipal(t, page.People, "pairwise-"+oid)
	if entra.PreCreated || !entra.Entra || entra.Email != "pat@corp.example" || entra.DeactivatedAt != nil ||
		entra.FirstSignInAt == nil || entra.LastSignInAt == nil || !entra.LastSignInAt.Equal(now.Add(-time.Hour)) || entra.ActiveSessions != 1 {
		t.Errorf("sub-keyed entra person = %+v", entra)
	}
	gone := listingByPrincipal(t, page.People, "dex-1")
	if gone.PreCreated || gone.Entra || gone.DeactivatedAt == nil || !gone.DeactivatedAt.Equal(now) || gone.ActiveSessions != 0 {
		t.Errorf("deactivated person = %+v", gone)
	}
}

// An Entra person set up by object id, then signed in, is one row: the people row's email wins and
// the sign-in fills the rest.
func TestPG_PeopleDirectory_PreCreatedThenSignedInIsOneRow(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	st := store.NewPG(pool)
	ctx := context.Background()
	now := time.Now().UTC()
	oid := uuid.NewString()
	principal := "entra:" + idTenant + ":" + oid

	if _, _, err := st.CreatePerson(ctx, types.Person{Principal: principal, Email: "kit@corp.example", Issuer: idIssuer, TenantID: idTenant, ObjectID: oid, CreatedBy: "admin"}); err != nil {
		t.Fatalf("create person: %v", err)
	}
	if _, err := st.UpsertLoginIdentity(ctx, store.LoginIdentity{Principal: principal, Issuer: idIssuer, TenantID: idTenant, ObjectID: oid, Email: "kit@corp.example"}, now); err != nil {
		t.Fatalf("sign-in: %v", err)
	}
	if err := st.MarkPersonSignedIn(ctx, principal, now); err != nil {
		t.Fatalf("mark: %v", err)
	}
	page, err := st.ListPeopleDirectory(ctx, store.PeopleDirectoryFilter{})
	if err != nil || len(page.People) != 1 {
		t.Fatalf("directory = %v, %v; want the one person", principals(page.People), err)
	}
	if p := page.People[0]; !p.PreCreated || !p.Entra || p.FirstSignInAt == nil || p.LastSignInAt == nil {
		t.Errorf("person = %+v", p)
	}
}

// Each count reads its own fixtures, and ignores what a person does not hold or no longer holds.
func TestPG_PeopleDirectory_Counts(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	st := store.NewPG(pool)
	ctx := context.Background()
	now := time.Now().UTC()

	for _, sub := range []string{"alice", "bob"} {
		if _, err := st.UpsertLoginIdentity(ctx, store.LoginIdentity{Principal: sub, Issuer: "https://dex.example", Email: sub + "@corp.example"}, now); err != nil {
			t.Fatalf("sign-in %s: %v", sub, err)
		}
	}
	past, future := now.Add(-time.Hour), now.Add(time.Hour)
	for i, tok := range []types.APIToken{
		{Principal: "alice", Role: "user", UserType: "standard", Name: "live"},
		{Principal: "alice", Role: "user", UserType: "standard", Name: "future", ExpiresAt: &future},
		{Principal: "alice", Role: "user", UserType: "standard", Name: "revoked", RevokedAt: &past},
		{Principal: "alice", Role: "user", UserType: "standard", Name: "expired", ExpiresAt: &past},
		{Principal: "bob", Role: "user", UserType: "standard", Name: "bobs"},
	} {
		tok.ID, tok.CreatedAt = uuid.New(), now
		created, err := st.CreateAPIToken(ctx, tok, fmt.Sprintf("wdn_directory_%d_%s", i, uuid.NewString()))
		if err != nil {
			t.Fatalf("create token %s: %v", tok.Name, err)
		}
		if tok.RevokedAt != nil {
			if _, err := st.RevokeAPIToken(ctx, created.ID, "alice", past); err != nil {
				t.Fatalf("revoke token: %v", err)
			}
		}
	}
	for i := 0; i < 3; i++ {
		if _, err := st.AddSSHKey(ctx, types.SSHPublicKey{
			Fingerprint: "SHA256:dir-" + uuid.NewString(), Principal: "alice", Name: "k", PublicKey: "ssh-ed25519 AAAA", Role: "member", CreatedAt: now,
		}); err != nil {
			t.Fatalf("add ssh key: %v", err)
		}
	}
	for _, s := range []struct{ owner, name string }{{"alice", "a"}, {"alice", "b"}, {"bob", "a"}, {"", "operator"}} {
		if _, err := pool.Exec(ctx, `INSERT INTO secrets (owned_by, name, ciphertext) VALUES ($1, $2, $3)`, s.owner, s.name, []byte("x")); err != nil {
			t.Fatalf("insert secret: %v", err)
		}
	}
	for _, c := range []struct {
		owner string
		state types.RunState
	}{
		{"alice", types.RunRunning}, {"alice", types.RunPending}, {"alice", types.RunCompleted}, {"alice", types.RunKilled}, {"bob", types.RunWaiting},
	} {
		r := newRun(c.state)
		r.CreatedBy = c.owner
		persistRun(t, ctx, pool, r)
	}

	page, err := st.ListPeopleDirectory(ctx, store.PeopleDirectoryFilter{})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	for _, want := range []struct {
		principal                       string
		tokens, keys, credentials, runs int
	}{{"alice", 2, 3, 2, 2}, {"bob", 1, 0, 1, 1}} {
		got := listingByPrincipal(t, page.People, want.principal)
		if got.APITokens != want.tokens || got.SSHKeys != want.keys || got.Credentials != want.credentials || got.ActiveRuns != want.runs {
			t.Errorf("%s counts = tokens %d keys %d credentials %d runs %d, want %d %d %d %d", want.principal,
				got.APITokens, got.SSHKeys, got.Credentials, got.ActiveRuns, want.tokens, want.keys, want.credentials, want.runs)
		}
	}
}

// A live session is one whose last sign-in is recent and past no revoke cutoff: a revoke of the
// sub, of the email in another case, or of everyone each end it, and a later sign-in revives it.
func TestPG_PeopleDirectory_ActiveSessions(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	st := store.NewPG(pool)
	ctx := context.Background()
	now := time.Now().UTC()

	signIn := func(sub string, at time.Time) {
		t.Helper()
		if _, err := st.UpsertLoginIdentity(ctx, store.LoginIdentity{Principal: sub, Issuer: "https://dex.example", Email: sub + "@Corp.Example"}, at); err != nil {
			t.Fatalf("sign-in %s: %v", sub, err)
		}
	}
	signIn("fresh", now.Add(-time.Minute))
	signIn("stale", now.Add(-48*time.Hour))
	signIn("by-sub", now.Add(-time.Hour))
	signIn("by-email", now.Add(-time.Hour))
	signIn("again", now.Add(-time.Hour))
	for _, sub := range []string{"by-sub", "BY-EMAIL@corp.example", "again"} {
		if _, err := pool.Exec(ctx, `INSERT INTO oidc_session_revocations (sub, revoked_at) VALUES ($1, $2)`, sub, now.Add(-30*time.Minute)); err != nil {
			t.Fatalf("revoke %s: %v", sub, err)
		}
	}
	signIn("again", now.Add(-10*time.Minute))

	page, err := st.ListPeopleDirectory(ctx, store.PeopleDirectoryFilter{})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	for sub, want := range map[string]int{"fresh": 1, "stale": 0, "by-sub": 0, "by-email": 0, "again": 1} {
		if got := listingByPrincipal(t, page.People, sub).ActiveSessions; got != want {
			t.Errorf("%s active sessions = %d, want %d", sub, got, want)
		}
	}

	if _, err := pool.Exec(ctx, `INSERT INTO oidc_session_revocations (sub, revoked_at) VALUES ('', $1)`, now); err != nil {
		t.Fatalf("revoke all: %v", err)
	}
	page, err = st.ListPeopleDirectory(ctx, store.PeopleDirectoryFilter{})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	for _, p := range page.People {
		if p.ActiveSessions != 0 {
			t.Errorf("%s still has a session after a revoke of everyone", p.Principal)
		}
	}
}

// "Sign out everywhere" stamps oidc_session_cuts, not oidc_session_revocations; the directory count
// reads both, so the person shows no active session afterwards, and a later sign-in revives it.
func TestPG_PeopleDirectory_ActiveSessionsHonourSessionCuts(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	st := store.NewPG(pool)
	ctx := context.Background()
	now := time.Now().UTC()

	signIn := func(sub string, at time.Time) {
		t.Helper()
		if _, err := st.UpsertLoginIdentity(ctx, store.LoginIdentity{Principal: sub, Issuer: "https://dex.example", Email: sub + "@Corp.Example"}, at); err != nil {
			t.Fatalf("sign-in %s: %v", sub, err)
		}
	}
	signIn("kept", now.Add(-time.Minute))
	signIn("cut-sub", now.Add(-time.Hour))
	signIn("cut-email", now.Add(-time.Hour))
	signIn("cut-again", now.Add(-time.Hour))
	for _, sub := range []string{"cut-sub", "CUT-EMAIL@corp.example", "cut-again"} {
		if _, err := pool.Exec(ctx, `INSERT INTO oidc_session_cuts (sub, cut_at) VALUES ($1, $2)`, sub, now.Add(-30*time.Minute)); err != nil {
			t.Fatalf("cut %s: %v", sub, err)
		}
	}
	signIn("cut-again", now.Add(-10*time.Minute))

	page, err := st.ListPeopleDirectory(ctx, store.PeopleDirectoryFilter{})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	for sub, want := range map[string]int{"kept": 1, "cut-sub": 0, "cut-email": 0, "cut-again": 1} {
		if got := listingByPrincipal(t, page.People, sub).ActiveSessions; got != want {
			t.Errorf("%s active sessions = %d, want %d", sub, got, want)
		}
	}
}

// Paging returns every row exactly once across pages, in principal order, and q and state filter.
func TestPG_PeopleDirectory_PagingAndFilters(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	st := store.NewPG(pool)
	ctx := context.Background()
	now := time.Now().UTC()

	var want []string
	for i := 0; i < 7; i++ {
		sub := fmt.Sprintf("sub-%02d", i)
		want = append(want, sub)
		if _, err := st.UpsertLoginIdentity(ctx, store.LoginIdentity{Principal: sub, Issuer: "https://dex.example", Email: fmt.Sprintf("user%d@corp.example", i)}, now); err != nil {
			t.Fatalf("sign-in: %v", err)
		}
	}
	// Both sources, and a principal whose case sorts differently under a locale collation.
	for _, p := range []string{"Zed-pre", "alpha-pre"} {
		want = append(want, p)
		if _, _, err := st.CreatePerson(ctx, types.Person{Principal: p, Email: p + "@corp.example", CreatedBy: "admin"}); err != nil {
			t.Fatalf("create person: %v", err)
		}
	}
	slices.Sort(want)

	var got []string
	after := ""
	for pages := 0; ; pages++ {
		if pages > 10 {
			t.Fatal("paging never ended")
		}
		page, err := st.ListPeopleDirectory(ctx, store.PeopleDirectoryFilter{Limit: 4, After: after})
		if err != nil {
			t.Fatalf("page after %q: %v", after, err)
		}
		got = append(got, principals(page.People)...)
		if page.Next == "" {
			break
		}
		if len(page.People) != 4 {
			t.Fatalf("a non-final page holds %d rows, want 4", len(page.People))
		}
		after = page.Next
	}
	if !slices.Equal(got, want) {
		t.Errorf("rows across pages = %v, want each exactly once, in order: %v", got, want)
	}

	filtered := func(f store.PeopleDirectoryFilter) []string {
		t.Helper()
		page, err := st.ListPeopleDirectory(ctx, f)
		if err != nil {
			t.Fatalf("list %+v: %v", f, err)
		}
		return principals(page.People)
	}
	if got := filtered(store.PeopleDirectoryFilter{Query: "sub-0"}); len(got) != 7 {
		t.Errorf("q=sub-0 = %v, want the 7 subs", got)
	}
	if got := filtered(store.PeopleDirectoryFilter{Query: "SUB-0"}); len(got) != 7 {
		t.Errorf("q=SUB-0 = %v, want the 7 subs: a principal prefix ignores case, as a grant subject does", got)
	}
	if got := filtered(store.PeopleDirectoryFilter{Query: "USER3@"}); !slices.Equal(got, []string{"sub-03"}) {
		t.Errorf("q=USER3@ = %v, want sub-03: an email prefix ignores case too", got)
	}
	if got := filtered(store.PeopleDirectoryFilter{Query: "50%"}); len(got) != 0 {
		t.Errorf("q=50%% = %v, want none: the prefix is literal, not a pattern", got)
	}
	if _, err := pool.Exec(ctx, `UPDATE principal_identities SET deactivated_at = now() WHERE principal IN ('sub-01', 'sub-05')`); err != nil {
		t.Fatalf("deactivate: %v", err)
	}
	if got := filtered(store.PeopleDirectoryFilter{State: "deactivated"}); !slices.Equal(got, []string{"sub-01", "sub-05"}) {
		t.Errorf("state=deactivated = %v", got)
	}
	if got := filtered(store.PeopleDirectoryFilter{State: "active"}); len(got) != len(want)-2 || slices.Contains(got, "sub-01") {
		t.Errorf("state=active = %v, want everyone but the two", got)
	}
	if got := filtered(store.PeopleDirectoryFilter{State: "deactivated", Query: "sub-05"}); !slices.Equal(got, []string{"sub-05"}) {
		t.Errorf("state=deactivated q=sub-05 = %v", got)
	}
}

type queryCounter struct{ n atomic.Int64 }

func (c *queryCounter) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	c.n.Add(1)
	return ctx
}
func (c *queryCounter) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// A page of 50 people issues the same fixed number of queries as a page of 3.
func TestPG_PeopleDirectory_QueryCountIsFixedPerPage(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	ctx := context.Background()
	now := time.Now().UTC()
	seed := store.NewPG(pool)
	for i := 0; i < 60; i++ {
		sub := fmt.Sprintf("p-%03d", i)
		if _, err := seed.UpsertLoginIdentity(ctx, store.LoginIdentity{Principal: sub, Issuer: "https://dex.example", Email: sub + "@corp.example"}, now); err != nil {
			t.Fatalf("sign-in: %v", err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO secrets (owned_by, name, ciphertext) VALUES ($1, 'k', $2)`, sub, []byte("x")); err != nil {
			t.Fatalf("insert secret: %v", err)
		}
	}

	counter := &queryCounter{}
	cfg := pool.Config().Copy()
	cfg.ConnConfig.Tracer = counter
	traced, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("traced pool: %v", err)
	}
	t.Cleanup(traced.Close)
	st := store.NewPG(traced)

	queries := func(limit int) (int64, int) {
		t.Helper()
		before := counter.n.Load()
		page, err := st.ListPeopleDirectory(ctx, store.PeopleDirectoryFilter{Limit: limit})
		if err != nil {
			t.Fatalf("list %d: %v", limit, err)
		}
		return counter.n.Load() - before, len(page.People)
	}
	small, smallRows := queries(3)
	large, largeRows := queries(50)
	if smallRows != 3 || largeRows != 50 {
		t.Fatalf("pages held %d and %d rows, want 3 and 50", smallRows, largeRows)
	}
	if small != large {
		t.Errorf("a page of 3 issued %d queries and a page of 50 issued %d, want one fixed number", small, large)
	}
	if large > 8 {
		t.Errorf("a page issued %d queries, want the directory read plus one per kind of count", large)
	}
}

// The directory shows and searches the latest verified email; the pre-created one stands only
// until a person's first verified sign-in, and always for a person with no identity row.
func TestPG_PeopleDirectory_LatestVerifiedEmailWins(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	st := store.NewPG(pool)
	ctx := context.Background()
	for p, e := range map[string]string{"renamed": "old@corp.example", "never": "kept@corp.example"} {
		if _, _, err := st.CreatePerson(ctx, types.Person{Principal: p, Email: e, CreatedBy: "admin"}); err != nil {
			t.Fatalf("create %s: %v", p, err)
		}
	}
	if _, err := st.UpsertLoginIdentity(ctx, store.LoginIdentity{Principal: "renamed", Issuer: idIssuer, Email: "new@corp.example"}, time.Now()); err != nil {
		t.Fatalf("sign-in: %v", err)
	}
	page, err := st.ListPeopleDirectory(ctx, store.PeopleDirectoryFilter{})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if got := listingByPrincipal(t, page.People, "renamed").Email; got != "new@corp.example" {
		t.Errorf("renamed email = %q, want the verified new@corp.example", got)
	}
	if got := listingByPrincipal(t, page.People, "never").Email; got != "kept@corp.example" {
		t.Errorf("never-signed-in email = %q, want the pre-created kept@corp.example", got)
	}
	for q, want := range map[string]int{"new@": 1, "old@": 0} {
		page, err := st.ListPeopleDirectory(ctx, store.PeopleDirectoryFilter{Query: q})
		if err != nil {
			t.Fatalf("search %q: %v", q, err)
		}
		if len(page.People) != want {
			t.Errorf("search %q = %v, want %d rows", q, principals(page.People), want)
		}
	}
}

// A person suspended over SCIM before their first sign-in is deactivated in the directory: the
// people row's deactivated_at counts, not only the identity row's, and the state filter sees it.
func TestPG_PeopleDirectory_PreCreatedSuspendedBeforeFirstSignIn(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	st := store.NewPG(pool)
	ctx := context.Background()
	now := time.Now().UTC()
	oid := uuid.NewString()
	principal := "entra:" + idTenant + ":" + oid

	if _, _, err := st.CreatePerson(ctx, types.Person{Principal: principal, Email: "held@corp.example", Issuer: idIssuer, TenantID: idTenant, ObjectID: oid, CreatedBy: "admin"}); err != nil {
		t.Fatalf("create person: %v", err)
	}
	scim, _, err := st.CreateScimIdentity(ctx, idIssuer, idTenant, oid, store.IdentityUpdate{}, now)
	if err != nil {
		t.Fatalf("create scim identity: %v", err)
	}
	if _, err := st.SuspendIdentity(ctx, store.SuspendPlan{IdentityID: scim.ID, Principal: "", Principals: []string{principal}}); err != nil {
		t.Fatalf("suspend: %v", err)
	}

	page, err := st.ListPeopleDirectory(ctx, store.PeopleDirectoryFilter{})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	p := listingByPrincipal(t, page.People, principal)
	if !p.PreCreated || p.DeactivatedAt == nil || p.FirstSignInAt != nil {
		t.Errorf("person = %+v, want pre-created, deactivated, never signed in", p)
	}

	page, err = st.ListPeopleDirectory(ctx, store.PeopleDirectoryFilter{State: "deactivated"})
	if err != nil {
		t.Fatalf("list deactivated: %v", err)
	}
	if !slices.Contains(principals(page.People), principal) {
		t.Errorf("state=deactivated = %v, want the suspended person", principals(page.People))
	}

	page, err = st.ListPeopleDirectory(ctx, store.PeopleDirectoryFilter{State: "active"})
	if err != nil {
		t.Fatalf("list active: %v", err)
	}
	if slices.Contains(principals(page.People), principal) {
		t.Errorf("state=active = %v, want the suspended person excluded", principals(page.People))
	}
}

// A listing carries the person's last verified login groups, and says so when there is no snapshot.
func TestPG_PeopleDirectory_LoginGroups(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	st := store.NewPG(pool)
	ctx := context.Background()
	for _, p := range []string{"grouped", "cut", "bare"} {
		if _, err := st.UpsertLoginIdentity(ctx, store.LoginIdentity{Principal: p, Issuer: idIssuer, Email: p + "@corp.example"}, time.Now()); err != nil {
			t.Fatalf("sign-in %s: %v", p, err)
		}
	}
	if _, err := pool.Exec(ctx, `INSERT INTO key_domain_login_groups (principal, groups, truncated) VALUES ('grouped', '["eng","ops"]', false), ('cut', '["eng"]', true)`); err != nil {
		t.Fatalf("stamp groups: %v", err)
	}
	page, err := st.ListPeopleDirectory(ctx, store.PeopleDirectoryFilter{})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if g := listingByPrincipal(t, page.People, "grouped"); !g.GroupsVerified || g.GroupsTruncated || !slices.Equal(g.Groups, []string{"eng", "ops"}) {
		t.Errorf("grouped = %+v", g)
	}
	if g := listingByPrincipal(t, page.People, "cut"); !g.GroupsVerified || !g.GroupsTruncated {
		t.Errorf("cut = %+v", g)
	}
	if g := listingByPrincipal(t, page.People, "bare"); g.GroupsVerified || g.GroupsTruncated || len(g.Groups) != 0 {
		t.Errorf("bare = %+v", g)
	}
}

// A portal person's last sign-in is the latest successful use of any portal, not the workforce last_login_at
// they never have: a person who minted shows that time, one who was introduced but never completed a grant
// stays "never", and a workforce person is read as before. The console-session count is its own: using a portal
// opens no console session.
func TestPG_PeopleDirectory_PortalPersonLastSignInIsLatestUse_PG(t *testing.T) {
	st, pool := isolatedStore(t)
	ctx := context.Background()
	p := newIssuerPortal(t, st, "")
	now := time.Now().UTC().Truncate(time.Microsecond)

	// One person uses two portals of the same issuer: the first portal at t1, the second at t2, the first again
	// at t3. The directory shows t3, the latest across both portals, not the second portal's row, which was
	// written last but used earlier.
	second := newIssuerPortalOn(t, st, p)
	_, _, firstUse := mintFor(t, st, p, "used")
	_, _, secondUse := mintFor(t, st, second, "used")
	_, _, latestUse := mintFor(t, st, p, "used")
	if !secondUse.After(firstUse) || !latestUse.After(secondUse) {
		t.Fatalf("uses at %v, %v, %v are not in order", firstUse, secondUse, latestUse)
	}
	issueFor(t, st, p, "introduced") // never completes a grant
	workforceAt := now.Add(-3 * time.Minute)
	if _, err := st.UpsertLoginIdentity(ctx, store.LoginIdentity{Principal: "wf", Issuer: "https://dex.example", Email: "wf@Corp.Example"}, workforceAt); err != nil {
		t.Fatal(err)
	}

	page, err := st.ListPeopleDirectory(ctx, store.PeopleDirectoryFilter{})
	if err != nil {
		t.Fatal(err)
	}
	used := listingByPrincipal(t, page.People, types.PortalPrincipal(p.Key, "used"))
	if used.LastSignInAt == nil || !used.LastSignInAt.Equal(latestUse) {
		t.Errorf("portal person who minted: last sign-in = %v, want the latest use %v", used.LastSignInAt, latestUse)
	}
	if used.ActiveSessions != 0 {
		t.Errorf("portal person who minted: active sessions = %d, want 0 (a portal opens no console session)", used.ActiveSessions)
	}
	introduced := listingByPrincipal(t, page.People, types.PortalPrincipal(p.Key, "introduced"))
	if introduced.LastSignInAt != nil || introduced.ActiveSessions != 0 {
		t.Errorf("introduced portal person: last sign-in = %v, active sessions = %d, want nil and 0", introduced.LastSignInAt, introduced.ActiveSessions)
	}
	wf := listingByPrincipal(t, page.People, "wf")
	if wf.LastSignInAt == nil || !wf.LastSignInAt.Equal(workforceAt) || wf.ActiveSessions != 1 {
		t.Errorf("workforce person: last sign-in = %v, active sessions = %d, want %v and 1", wf.LastSignInAt, wf.ActiveSessions, workforceAt)
	}

	// A portal person who also signed in on the console: the later of the two shows, and the session count
	// follows the console sign-in alone, a revoke after it ends the session whatever the portal use.
	both := types.PortalPrincipal(p.Key, "used")
	if err := markedExec(t, pool, `UPDATE principal_identities SET last_login_at = $2 WHERE principal = $1`, both, latestUse.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO oidc_session_revocations (sub, revoked_at) VALUES ($1, $2)`, both, now.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	page, err = st.ListPeopleDirectory(ctx, store.PeopleDirectoryFilter{})
	if err != nil {
		t.Fatal(err)
	}
	used = listingByPrincipal(t, page.People, both)
	if used.LastSignInAt == nil || !used.LastSignInAt.Equal(latestUse) {
		t.Errorf("console sign-in older than the portal use: last sign-in = %v, want %v", used.LastSignInAt, latestUse)
	}
	if used.ActiveSessions != 0 {
		t.Errorf("revoked console session: active sessions = %d, want 0", used.ActiveSessions)
	}

	// A console sign-in later than the latest portal use shows as the last sign-in, and the session count
	// follows it: a revoke between the portal use and the console sign-in leaves that session live.
	later := types.PortalPrincipal(p.Key, "consolelater")
	issueFor(t, st, p, "consolelater")
	useAt, consoleAt := now.Add(-3*time.Hour), now.Add(-10*time.Minute)
	if _, err := pool.Exec(ctx, `INSERT INTO portal_person_portals (identity_id, delegate_id, first_used_at, last_used_at)
		SELECT id, $2, $3, $3 FROM principal_identities WHERE principal = $1`, later, p.Delegate.ID, useAt); err != nil {
		t.Fatal(err)
	}
	if err := markedExec(t, pool, `UPDATE principal_identities SET last_login_at = $2 WHERE principal = $1`, later, consoleAt); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO oidc_session_revocations (sub, revoked_at) VALUES ($1, $2)`, later, now.Add(-90*time.Minute)); err != nil {
		t.Fatal(err)
	}
	page, err = st.ListPeopleDirectory(ctx, store.PeopleDirectoryFilter{})
	if err != nil {
		t.Fatal(err)
	}
	cl := listingByPrincipal(t, page.People, later)
	if cl.LastSignInAt == nil || !cl.LastSignInAt.Equal(consoleAt) {
		t.Errorf("console sign-in later than the portal use: last sign-in = %v, want the console time %v", cl.LastSignInAt, consoleAt)
	}
	if cl.ActiveSessions != 1 {
		t.Errorf("console sign-in after the revoke: active sessions = %d, want 1 (the count follows the console time, not the use at %v)", cl.ActiveSessions, useAt)
	}
}

// First sign-in is the person's first sign-in, never the moment SCIM provisioned them. A provisioned
// person who has not signed in is not listed with a sign-in date; the date is the first sign-in's and a later
// one leaves it; and a historical provisioned row that already signed in (before the column existed) has no date
// to give, so it shows none rather than the provisioning time.
func TestPG_PeopleDirectory_FirstSignInIsNotProvisioning(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	st := store.NewPG(pool)
	ctx := context.Background()
	provisioned := time.Now().UTC().Add(-72 * time.Hour).Truncate(time.Microsecond)
	first := provisioned.Add(48 * time.Hour)
	second := first.Add(24 * time.Hour)
	oid := uuid.NewString()
	principal := "entra:" + idTenant + ":" + oid

	if _, _, err := st.CreateScimIdentity(ctx, idIssuer, idTenant, oid, store.IdentityUpdate{Emails: []string{"lee@corp.example"}}, provisioned); err != nil {
		t.Fatalf("provision: %v", err)
	}
	if _, err := st.UpsertLoginIdentity(ctx, store.LoginIdentity{Principal: principal, Issuer: idIssuer, TenantID: idTenant, ObjectID: oid, Email: "lee@corp.example"}, first); err != nil {
		t.Fatalf("first sign-in: %v", err)
	}
	signIn := func() *time.Time {
		t.Helper()
		page, err := st.ListPeopleDirectory(ctx, store.PeopleDirectoryFilter{})
		if err != nil {
			t.Fatal(err)
		}
		return listingByPrincipal(t, page.People, principal).FirstSignInAt
	}
	if got := signIn(); got == nil || !got.Equal(first) {
		t.Fatalf("first sign-in = %v, want %v (not the provisioning time %v)", got, first, provisioned)
	}
	if _, err := st.UpsertLoginIdentity(ctx, store.LoginIdentity{Principal: principal, Issuer: idIssuer, TenantID: idTenant, ObjectID: oid, Email: "lee@corp.example"}, second); err != nil {
		t.Fatalf("second sign-in: %v", err)
	}
	if got := signIn(); got == nil || !got.Equal(first) {
		t.Errorf("first sign-in after a second = %v, want it kept at %v", got, first)
	}

	// A historical row: provisioned over SCIM, signed in before the column existed, so it has a last sign-in and
	// no first one. It shows no first sign-in.
	hOID := uuid.NewString()
	hPrincipal := "entra:" + idTenant + ":" + hOID
	if _, _, err := st.CreateScimIdentity(ctx, idIssuer, idTenant, hOID, store.IdentityUpdate{Emails: []string{"old@corp.example"}}, provisioned); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE principal_identities SET principal = $1, last_login_at = $2, scim_external_id = 'ext-old' WHERE object_id = $3`, hPrincipal, second, hOID); err != nil {
		t.Fatal(err)
	}
	// The first-login trigger stamps first_login_at from that first last_login_at, as it does for a 0.10.1 replica's
	// sign-in; a row from before the column had none, so clear it (the trigger fires only on last_login_at).
	if _, err := pool.Exec(ctx, `UPDATE principal_identities SET first_login_at = NULL WHERE object_id = $1`, hOID); err != nil {
		t.Fatal(err)
	}
	page, err := st.ListPeopleDirectory(ctx, store.PeopleDirectoryFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if h := listingByPrincipal(t, page.People, hPrincipal); h.FirstSignInAt != nil || h.LastSignInAt == nil {
		t.Errorf("historical provisioned row: first sign-in %v, last %v; want an unknown first and a known last", h.FirstSignInAt, h.LastSignInAt)
	}
	// Its next sign-in, on the new build, still shows an unknown first one: a populated last sign-in means an
	// earlier one happened, whether before the column or by a replica that does not write it yet.
	next := second.Add(24 * time.Hour)
	if _, err := st.UpsertLoginIdentity(ctx, store.LoginIdentity{Principal: hPrincipal, Issuer: idIssuer, TenantID: idTenant, ObjectID: hOID, Email: "old@corp.example"}, next); err != nil {
		t.Fatalf("historical row's next sign-in: %v", err)
	}
	page, err = st.ListPeopleDirectory(ctx, store.PeopleDirectoryFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if h := listingByPrincipal(t, page.People, hPrincipal); h.FirstSignInAt != nil || h.LastSignInAt == nil || !h.LastSignInAt.Equal(next) {
		t.Errorf("historical row after its next sign-in: first %v, last %v; want an unknown first and the last at %v", h.FirstSignInAt, h.LastSignInAt, next)
	}
}
