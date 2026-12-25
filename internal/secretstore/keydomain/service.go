// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package keydomain

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cjohnstoniv/wardyn/internal/db"
	"github.com/cjohnstoniv/wardyn/internal/secretstore"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// The subject types of an assignment: the governance vocabulary
// (migration 0052's governance_memberships).
const (
	SubjectUser  = "user"
	SubjectGroup = "group"
	SubjectAll   = "all"
)

// ErrUnknownDomain is a domain the file does not declare.
var ErrUnknownDomain = errors.New("key domain is not declared in WARDYN_KEY_DOMAINS_FILE")

// ErrAmbiguous is a person whose groups are assigned to different domains, with
// no user assignment to settle it. The new generation is refused by name rather
// than placed by a guess.
var ErrAmbiguous = errors.New("key domain membership is ambiguous")

// ErrGroupsTruncated is a person whose last login lost groups while group
// assignments exist: which domain they belong to cannot be known.
var ErrGroupsTruncated = errors.New("key domain membership cannot be decided from a truncated group snapshot")

// Assignment is one row of key_domain_assignments.
type Assignment struct {
	SubjectType string    `json:"subject_type"`
	Subject     string    `json:"subject"`
	Domain      string    `json:"domain"`
	SetBy       string    `json:"set_by"`
	SetAt       time.Time `json:"set_at"`
}

// Usage is how many live principal keys sit in one domain.
type Usage struct {
	Domain   string `json:"domain"`
	Declared bool   `json:"declared"`
	LiveKeys int    `json:"live_keys"`
}

// Service resolves which domain a subject's next key generation goes to, and
// reads and writes the assignments that say so. It never declares a domain:
// declared is the file's names.
type Service struct {
	pool     *pgxpool.Pool
	declared map[string]bool
}

// NewService returns a Service over pool for the domains names declares.
func NewService(pool *pgxpool.Pool, declared []string) *Service {
	s := &Service{pool: pool, declared: map[string]bool{}}
	for _, n := range declared {
		s.declared[n] = true
	}
	return s
}

// Declared is the domains the file declares, sorted. It never includes Default.
func (s *Service) Declared() []string {
	out := make([]string, 0, len(s.declared))
	for n := range s.declared {
		out = append(out, n)
	}
	slices.Sort(out)
	return out
}

// Has reports whether domain is Default or declared.
func (s *Service) Has(domain string) bool { return domain == Default || s.declared[domain] }

func unavailable(op string, err error) error {
	return fmt.Errorf("keydomain: %s: %w: %w", op, secretstore.ErrUnavailable, err)
}

// Domain is the domain owner's next principal-key generation is wrapped under:
// a user assignment, else the one domain their groups are assigned to, else an
// all assignment, else Default. Group facts are those of the person's last
// verified login (RecordLoginGroups), or of their sign-in record when none was stamped.
//
// It fails closed: two groups assigned to different domains is ErrAmbiguous, a
// truncated snapshot beside group assignments is ErrGroupsTruncated, and a
// domain the file no longer declares is ErrUnknownDomain. A Postgres that does
// not answer is secretstore.ErrUnavailable.
func (s *Service) Domain(ctx context.Context, owner string) (string, error) {
	p, err := s.Place(ctx, owner)
	return p.Domain, err
}

// The ways a person's domain was decided (Placement.Source).
const (
	SourceUser    = "user"    // an assignment for the person
	SourceGroup   = "group"   // one group the person's last login carried
	SourceAll     = "all"     // the assignment for everyone
	SourceDefault = "default" // nothing matched
)

// Placement is where owner's next principal-key generation goes, and why.
type Placement struct {
	Domain string
	Source string
	// Group is the group that named the domain, when Source is SourceGroup.
	Group string
}

// Place is Domain with the reason: the same decision, the same refusals.
func (s *Service) Place(ctx context.Context, owner string) (Placement, error) {
	p := s.PlaceMany(ctx, []string{owner})[owner]
	return p.Placement, p.Err
}

// Placed is one person's outcome from PlaceMany: what Place returns for them.
type Placed struct {
	Placement
	Err error
}

// PlaceMany is Place for every owner in two set queries instead of two per
// person. Each owner's outcome, refusals included, is what Place would give; a
// Postgres that does not answer is every owner's outcome.
func (s *Service) PlaceMany(ctx context.Context, owners []string) map[string]Placed {
	down := func(err error) map[string]Placed {
		out := make(map[string]Placed, len(owners))
		for _, o := range owners {
			out[o] = Placed{Err: err}
		}
		return out
	}
	// The stamp is best-effort at sign-in. A person whose first one failed has no row here, so their sign-in
	// record (principal_groups, without which no session is issued) answers for them.
	rows, err := s.pool.Query(ctx, `
		SELECT principal, groups, truncated FROM key_domain_login_groups WHERE principal = ANY($1)
		UNION ALL
		SELECT principal, groups, truncated FROM principal_groups p WHERE p.principal = ANY($1) AND p.portal = ''
		   AND NOT EXISTS (SELECT 1 FROM key_domain_login_groups l WHERE l.principal = p.principal)`, owners)
	if err != nil {
		return down(unavailable("read the login's groups", err))
	}
	logins, err := pgx.CollectRows(rows, pgx.RowToStructByPos[struct {
		Principal string
		Raw       []byte
		Truncated bool
	}])
	if err != nil {
		return down(unavailable("read the login's groups", err))
	}
	out := make(map[string]Placed, len(owners))
	groupsOf := map[string]map[string]bool{}
	truncatedOf := map[string]bool{}
	var allGroups []string
	for _, l := range logins {
		var groups []string
		if err := json.Unmarshal(l.Raw, &groups); err != nil {
			out[l.Principal] = Placed{Err: fmt.Errorf("keydomain: the stored groups of %q are not a list: %w", l.Principal, err)}
			continue
		}
		groupsOf[l.Principal] = map[string]bool{}
		for _, g := range groups {
			groupsOf[l.Principal][g] = true
		}
		truncatedOf[l.Principal] = l.Truncated
		allGroups = append(allGroups, groups...)
	}
	rows, err = s.pool.Query(ctx, `
		SELECT subject_type, subject, domain FROM key_domain_assignments
		WHERE (subject_type='user' AND subject = ANY($1)) OR subject_type='all' OR (subject_type='group' AND subject = ANY($2))`,
		owners, allGroups)
	if err != nil {
		return down(unavailable("read the assignments", err))
	}
	hits, err := pgx.CollectRows(rows, pgx.RowToStructByPos[hit])
	if err != nil {
		return down(unavailable("read the assignments", err))
	}
	var allHits []hit
	userHits, groupHits := map[string][]hit{}, map[string][]hit{}
	for _, h := range hits {
		switch h.Type {
		case SubjectAll:
			allHits = append(allHits, h)
		case SubjectUser:
			userHits[h.Subject] = append(userHits[h.Subject], h)
		case SubjectGroup:
			groupHits[h.Subject] = append(groupHits[h.Subject], h)
		}
	}
	var anyGroup, anyRead bool
	anyGroupAssignment := func() (bool, error) { // asked once, and only for a truncated login
		if !anyRead {
			err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM key_domain_assignments WHERE subject_type='group')`).Scan(&anyGroup)
			if err != nil {
				return false, unavailable("read the assignments", err)
			}
			anyRead = true
		}
		return anyGroup, nil
	}
	for _, owner := range owners {
		if _, done := out[owner]; done {
			continue
		}
		mine := slices.Concat(allHits, userHits[owner])
		for g := range groupsOf[owner] {
			mine = append(mine, groupHits[g]...)
		}
		out[owner] = s.decide(owner, mine, truncatedOf[owner], anyGroupAssignment)
	}
	return out
}

// hit is one assignment row that may name a person.
type hit struct{ Type, Subject, Domain string }

// decide places owner from the assignments that name them, failing closed.
func (s *Service) decide(owner string, hits []hit, truncated bool, anyGroupAssignment func() (bool, error)) Placed {
	var user, all string
	byGroup := map[string][]string{} // domain -> the groups naming it
	for _, h := range hits {
		switch h.Type {
		case SubjectUser:
			user = h.Domain
		case SubjectAll:
			all = h.Domain
		case SubjectGroup:
			byGroup[h.Domain] = append(byGroup[h.Domain], h.Subject)
		}
	}
	place := Placement{Domain: Default, Source: SourceDefault}
	switch {
	case user != "":
		place = Placement{Domain: user, Source: SourceUser}
	case len(byGroup) > 1:
		var parts []string
		for d, gs := range byGroup {
			slices.Sort(gs)
			parts = append(parts, fmt.Sprintf("%s (%s)", d, strings.Join(gs, ", ")))
		}
		slices.Sort(parts)
		return Placed{Err: fmt.Errorf("%w: %q is in groups assigned to %s; assign the person to one domain as a user", ErrAmbiguous, owner, strings.Join(parts, " and "))}
	case len(byGroup) == 1:
		for d, gs := range byGroup {
			slices.Sort(gs)
			place = Placement{Domain: d, Source: SourceGroup, Group: gs[0]}
		}
	case all != "":
		place = Placement{Domain: all, Source: SourceAll}
	}
	if truncated && user == "" {
		any, err := anyGroupAssignment()
		if err != nil {
			return Placed{Err: err}
		}
		if any {
			return Placed{Err: fmt.Errorf("%w: the last sign-in of %q lost groups; assign the person to a domain as a user", ErrGroupsTruncated, owner)}
		}
	}
	if !s.Has(place.Domain) {
		return Placed{Err: fmt.Errorf("%w: %q is assigned to %q", ErrUnknownDomain, owner, place.Domain)}
	}
	return Placed{Placement: place}
}

// RecordLoginGroups stamps the groups of a verified login, which a group
// assignment reads. truncated is the login's own bit. It takes the assignment
// lock, so an assignment write's count of the people it would make ambiguous
// never races a login changing those people's groups.
func (s *Service) RecordLoginGroups(ctx context.Context, principal string, groups []string, truncated bool) error {
	if principal == "" {
		return nil
	}
	if groups == nil {
		groups = []string{}
	}
	b, err := json.Marshal(groups)
	if err != nil {
		return err
	}
	return s.WriteAssignments(ctx, func(q Querier) error {
		if _, err := q.Exec(ctx, `
			INSERT INTO key_domain_login_groups (principal, groups, truncated) VALUES ($1, $2, $3)
			ON CONFLICT (principal) DO UPDATE SET groups=EXCLUDED.groups, truncated=EXCLUDED.truncated, verified_at=now()`,
			principal, b, truncated); err != nil {
			return unavailable("record the login's groups", err)
		}
		return nil
	})
}

// List returns every assignment, by type, subject.
func (s *Service) List(ctx context.Context) ([]Assignment, error) {
	rows, err := s.pool.Query(ctx, `SELECT subject_type, subject, domain, set_by, set_at FROM key_domain_assignments ORDER BY subject_type, subject`)
	if err != nil {
		return nil, unavailable("list the assignments", err)
	}
	out, err := pgx.CollectRows(rows, pgx.RowToStructByPos[Assignment])
	if err != nil {
		return nil, unavailable("list the assignments", err)
	}
	if out == nil {
		out = []Assignment{}
	}
	return out, nil
}

// Usage counts the live principal keys per domain, declared domains first with
// zero for one that holds none, and any other domain a live key names.
func (s *Service) Usage(ctx context.Context) ([]Usage, error) {
	rows, err := s.pool.Query(ctx, `SELECT domain, count(*) FROM principal_keys WHERE destroyed_at IS NULL GROUP BY domain`)
	if err != nil {
		return nil, unavailable("count the live keys", err)
	}
	counts, err := pgx.CollectRows(rows, pgx.RowToStructByPos[struct {
		Domain string
		N      int
	}])
	if err != nil {
		return nil, unavailable("count the live keys", err)
	}
	n := map[string]int{}
	for _, c := range counts {
		n[c.Domain] = c.N
	}
	names := append([]string{Default}, s.Declared()...)
	for d := range n {
		if !slices.Contains(names, d) {
			names = append(names, d)
		}
	}
	out := make([]Usage, 0, len(names))
	for _, d := range names {
		out = append(out, Usage{Domain: d, Declared: s.Has(d), LiveKeys: n[d]})
	}
	return out, nil
}

// UndeclaredDomain is a domain assignments name that WARDYN_KEY_DOMAINS_FILE no longer declares.
type UndeclaredDomain struct {
	Domain      string
	Assignments int
}

// Undeclared lists the domains the assignments name that the file does not
// declare, with how many assignments name each: every person such an
// assignment covers fails to get a key (ErrUnknownDomain).
func (s *Service) Undeclared(ctx context.Context) ([]UndeclaredDomain, error) {
	rows, err := s.pool.Query(ctx, `SELECT domain, count(*) FROM key_domain_assignments WHERE domain <> $1 AND NOT domain = ANY($2) GROUP BY domain ORDER BY domain`, Default, s.Declared())
	if err != nil {
		return nil, unavailable("list the assignments to undeclared domains", err)
	}
	out, err := pgx.CollectRows(rows, pgx.RowToStructByPos[UndeclaredDomain])
	if err != nil {
		return nil, unavailable("list the assignments to undeclared domains", err)
	}
	return out, nil
}

// Querier is what an assignment read or write runs on: the pool, or a
// transaction it joins (a held governance change applies inside the decision
// transaction).
type Querier interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// LockAssignments takes the transaction-scoped lock every assignment write
// holds (db.KeyDomainAssignmentLockClass), so a write's checks and the write
// itself see no other assignment write in between. q must be a transaction.
func LockAssignments(ctx context.Context, q Querier) error {
	if _, err := q.Exec(ctx, `SELECT pg_advisory_xact_lock($1, 0)`, db.KeyDomainAssignmentLockClass); err != nil {
		return unavailable("lock the assignments", err)
	}
	return nil
}

// WriteAssignments runs fn on one read-committed transaction holding the
// assignment lock, and commits it when fn returns nil.
func (s *Service) WriteAssignments(ctx context.Context, fn func(q Querier) error) error {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return unavailable("begin an assignment write", err)
	}
	defer db.Rollback(ctx, tx) // a no-op after Commit
	if err := LockAssignments(ctx, tx); err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return unavailable("commit an assignment write", err)
	}
	return nil
}

// Set writes the assignment for (a.SubjectType, a.Subject), and reports whether
// it created it. The domain must be declared (ErrUnknownDomain); Default is
// declared and says "back to the credential key".
func (s *Service) Set(ctx context.Context, a Assignment) (created bool, err error) {
	return s.SetQ(ctx, s.pool, a)
}

// SetQ is Set on q.
func (s *Service) SetQ(ctx context.Context, q Querier, a Assignment) (created bool, err error) {
	if !s.Has(a.Domain) {
		return false, fmt.Errorf("%w: %q", ErrUnknownDomain, a.Domain)
	}
	// A portal person holds no principal keys, so no assignment may name one. The ruling is the prefix
	// alone; it reads nothing, so it runs here without a store.
	if err := types.RefuseDelegatePersonSubject(a.SubjectType, a.Subject); err != nil {
		return false, err
	}
	err = q.QueryRow(ctx, `
		INSERT INTO key_domain_assignments (subject_type, subject, domain, set_by) VALUES ($1, $2, $3, $4)
		ON CONFLICT (subject_type, subject) DO UPDATE SET domain=EXCLUDED.domain, set_by=EXCLUDED.set_by, set_at=now()
		RETURNING (xmax = 0)`, a.SubjectType, a.Subject, a.Domain, a.SetBy).Scan(&created)
	if err != nil {
		return false, unavailable("write the assignment", err)
	}
	return created, nil
}

// Get returns one assignment; false when there is none.
func (s *Service) Get(ctx context.Context, subjectType, subject string) (Assignment, bool, error) {
	return s.GetQ(ctx, s.pool, subjectType, subject, false)
}

// GetQ is Get on q; forUpdate locks the row it finds until q's transaction ends.
func (s *Service) GetQ(ctx context.Context, q Querier, subjectType, subject string, forUpdate bool) (Assignment, bool, error) {
	stmt := `SELECT subject_type, subject, domain, set_by, set_at FROM key_domain_assignments WHERE subject_type=$1 AND subject=$2`
	if forUpdate {
		stmt += ` FOR UPDATE`
	}
	rows, err := q.Query(ctx, stmt, subjectType, subject)
	if err != nil {
		return Assignment{}, false, unavailable("read the assignment", err)
	}
	got, err := pgx.CollectRows(rows, pgx.RowToStructByPos[Assignment])
	if err != nil {
		return Assignment{}, false, unavailable("read the assignment", err)
	}
	if len(got) == 0 {
		return Assignment{}, false, nil
	}
	return got[0], true, nil
}

// Delete removes one assignment and returns the row it removed; false when
// there was none. Nothing already written moves: the subject's next generation
// is placed by what is left.
func (s *Service) Delete(ctx context.Context, subjectType, subject string) (Assignment, bool, error) {
	return s.DeleteQ(ctx, s.pool, subjectType, subject)
}

// DeleteQ is Delete on q.
func (s *Service) DeleteQ(ctx context.Context, q Querier, subjectType, subject string) (Assignment, bool, error) {
	rows, err := q.Query(ctx, `DELETE FROM key_domain_assignments WHERE subject_type=$1 AND subject=$2
		RETURNING subject_type, subject, domain, set_by, set_at`, subjectType, subject)
	if err != nil {
		return Assignment{}, false, unavailable("delete the assignment", err)
	}
	got, err := pgx.CollectRows(rows, pgx.RowToStructByPos[Assignment])
	if err != nil {
		return Assignment{}, false, unavailable("delete the assignment", err)
	}
	if len(got) == 0 {
		return Assignment{}, false, nil
	}
	return got[0], true, nil
}

// liveLogin keeps a key_domain_login_groups row l whose person can still sign in: a person whose
// identity is deactivated or purged is never placed again, so their stale row must not refuse
// anyone's assignment. A person with no identity row at all still counts.
const liveLogin = `NOT EXISTS (SELECT 1 FROM principal_identities i WHERE i.principal = l.principal
		                         AND (i.deactivated_at IS NOT NULL OR i.purged_at IS NOT NULL))`

// AmbiguousIfGroup counts the people whose last login carries group and another
// group assigned to a domain other than domain, with no user assignment of
// their own: assigning group to domain would make them ambiguous. A deactivated or
// purged person is not counted.
func (s *Service) AmbiguousIfGroup(ctx context.Context, group, domain string) (int, error) {
	return s.AmbiguousIfGroupQ(ctx, s.pool, group, domain)
}

// AmbiguousIfGroupQ is AmbiguousIfGroup on q.
func (s *Service) AmbiguousIfGroupQ(ctx context.Context, q Querier, group, domain string) (int, error) {
	var n int
	err := q.QueryRow(ctx, `
		SELECT count(*) FROM key_domain_login_groups l
		WHERE l.groups @> jsonb_build_array($1::text) AND `+liveLogin+`
		  AND NOT EXISTS (SELECT 1 FROM key_domain_assignments u WHERE u.subject_type='user' AND u.subject = l.principal)
		  AND EXISTS (SELECT 1 FROM key_domain_assignments g WHERE g.subject_type='group' AND g.subject <> $1 AND g.domain <> $2
		              AND l.groups @> jsonb_build_array(g.subject))`, group, domain).Scan(&n)
	if err != nil {
		return 0, unavailable("count the people this would make ambiguous", err)
	}
	return n, nil
}

// TruncatedUnassigned counts the people whose last login lost groups and who have no user
// assignment of their own: once any group is assigned, Domain refuses each of them by name. It
// also returns the first few of them, by name. A deactivated or purged person is not counted.
func (s *Service) TruncatedUnassigned(ctx context.Context) (int, []string, error) {
	return s.TruncatedUnassignedQ(ctx, s.pool)
}

// TruncatedUnassignedQ is TruncatedUnassigned on q.
func (s *Service) TruncatedUnassignedQ(ctx context.Context, q Querier) (int, []string, error) {
	var n int
	var names []string
	err := q.QueryRow(ctx, `
		SELECT count(*), coalesce((array_agg(l.principal ORDER BY l.principal))[1:10], '{}') FROM key_domain_login_groups l
		WHERE l.truncated AND `+liveLogin+`
		  AND NOT EXISTS (SELECT 1 FROM key_domain_assignments u WHERE u.subject_type='user' AND u.subject = l.principal)`).Scan(&n, &names)
	if err != nil {
		return 0, nil, unavailable("count the people with a truncated group snapshot", err)
	}
	return n, names, nil
}

// TruncatedWithGroups says whether principal's last login lost groups, they can still sign in, and
// some group is assigned: deleting their user assignment would leave Domain refusing them by name.
func (s *Service) TruncatedWithGroups(ctx context.Context, principal string) (bool, error) {
	return s.TruncatedWithGroupsQ(ctx, s.pool, principal)
}

// TruncatedWithGroupsQ is TruncatedWithGroups on q.
func (s *Service) TruncatedWithGroupsQ(ctx context.Context, q Querier, principal string) (bool, error) {
	var yes bool
	err := q.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM key_domain_login_groups l WHERE l.principal = $1 AND l.truncated AND `+liveLogin+`)
		   AND EXISTS (SELECT 1 FROM key_domain_assignments g WHERE g.subject_type='group')`, principal).Scan(&yes)
	if err != nil {
		return false, unavailable("read the person's group snapshot", err)
	}
	return yes, nil
}

// InTwoGroupDomains says whether principal can still sign in and their last login carries groups
// assigned to more than one domain: without a user assignment of their own, Domain refuses them by
// name. It never reads the user assignment, so it answers for the assignments as they stand once
// that one is deleted, whether the delete has run yet or not.
func (s *Service) InTwoGroupDomains(ctx context.Context, principal string) (bool, error) {
	return s.InTwoGroupDomainsQ(ctx, s.pool, principal)
}

// InTwoGroupDomainsQ is InTwoGroupDomains on q.
func (s *Service) InTwoGroupDomainsQ(ctx context.Context, q Querier, principal string) (bool, error) {
	var yes bool
	err := q.QueryRow(ctx, `
		SELECT count(DISTINCT g.domain) > 1 FROM key_domain_login_groups l
		JOIN key_domain_assignments g ON g.subject_type='group' AND l.groups @> jsonb_build_array(g.subject)
		WHERE l.principal = $1 AND `+liveLogin, principal).Scan(&yes)
	if err != nil {
		return false, unavailable("read the domains of the person's groups", err)
	}
	return yes, nil
}

// Changes is the assignment writes audited since a time.
type Changes struct {
	Count int
	// Latest and LatestBy describe the newest of them; the zero time when Count is 0.
	Latest   time.Time
	LatestBy string
}

// ChangesSince counts the key_domain.assignment.set and .delete audit rows
// recorded since since: the mitigation for a database writer moving where a
// person's next keys are made, which no assignment row can show once deleted.
// Only this organisation's own rows count: an enrolled laptop may forward any
// action, and its row must neither raise the warning nor name the latest change.
func (s *Service) ChangesSince(ctx context.Context, since time.Time) (Changes, error) {
	var c Changes
	err := s.pool.QueryRow(ctx, `SELECT count(*) FROM audit_events WHERE action IN ('key_domain.assignment.set','key_domain.assignment.delete') AND time >= $1 AND NOT `+db.FederatedRowSQL, since).Scan(&c.Count)
	if err != nil {
		return c, unavailable("count the assignment changes", err)
	}
	if c.Count == 0 {
		return c, nil
	}
	err = s.pool.QueryRow(ctx, `SELECT time, actor FROM audit_events WHERE action IN ('key_domain.assignment.set','key_domain.assignment.delete') AND time >= $1 AND NOT `+db.FederatedRowSQL+` ORDER BY time DESC LIMIT 1`, since).Scan(&c.Latest, &c.LatestBy)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return c, unavailable("read the latest assignment change", err)
	}
	return c, nil
}

// RootKeyCredentials counts the stored credentials of people still sealed
// under the deployment's credential key (enc_version 1) rather than under their
// own principal key: what `wardynd -rewrap-principal-keys` moves.
func (s *Service) RootKeyCredentials(ctx context.Context) (int, error) {
	var n int
	if err := s.pool.QueryRow(ctx, `SELECT count(*) FROM secrets WHERE owned_by <> '' AND enc_version = 1`).Scan(&n); err != nil {
		return 0, unavailable("count the credentials under the credential key", err)
	}
	return n, nil
}

// ExternalCredentials counts the stored credentials of people kept as pointers into an external
// secret store (enc_version 2): they are never sealed under a principal key, whatever the flag says.
func (s *Service) ExternalCredentials(ctx context.Context) (int, error) {
	var n int
	if err := s.pool.QueryRow(ctx, `SELECT count(*) FROM secrets WHERE owned_by <> '' AND enc_version = 2`).Scan(&n); err != nil {
		return 0, unavailable("count the credentials kept in the external store", err)
	}
	return n, nil
}
