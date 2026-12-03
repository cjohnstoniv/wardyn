// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/cjohnstoniv/wardyn/internal/authz"
	"github.com/cjohnstoniv/wardyn/internal/db"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// svcPrefix is the prewrapped prefix these tests grant.
const svcPrefix = "registry.example.com/team/*"

// oldSponsorshipRefused reports that a registration admitted under the sponsorship `since` is refused: it names the old
// sponsor_since, so the grant, bound to the current one, does not hold.
func oldSponsorshipRefused(t *testing.T, e svcGovEnv, since time.Time) {
	t.Helper()
	now := time.Now().UTC()
	_, err := e.st.RegisterServicePrewrappedImage(context.Background(), store.ServicePrewrappedRegistration{
		ServicePrewrappedAuthority: store.ServicePrewrappedAuthority{Name: svcName, Since: since, Prefix: svcPrefix},
		MaxChecking:                4, Namespace: "checks",
		Audit: &types.AuditEvent{ID: uuid.New(), Time: now, ActorType: types.ActorService, Actor: svcPrin, Action: "base_image.write", Target: "x", Outcome: "success"},
		Entry: types.BaseImageEntry{ID: uuid.New(), Kind: types.BaseImageKindPrewrapped, Name: "x",
			Image: "registry.example.com/team/x@sha256:" + "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef", CreatedAt: now, UpdatedAt: now,
			Check: &types.BaseImageCheck{Attempt: uuid.New()}},
	})
	if !errors.Is(err, store.ErrServiceIdentityInactive) {
		t.Errorf("a registration admitted under the old sponsorship = %v, want ErrServiceIdentityInactive", err)
	}
}

// TestPG_ServicePrewrapped_SponsorChangeKeepsNamedPrefix: a PATCH that moves the sponsor and names the prefix the
// identity already has grants it to the new sponsorship, held with a second person or applied by the admin token. A
// move that names none clears it.
func TestPG_ServicePrewrapped_SponsorChangeKeepsNamedPrefix(t *testing.T) {
	e := newSvcGovEnv(t)
	e.mustCreate(t, svcName, svcSponsor)
	if w := e.patch(t, e.sec, svcName, `{"prewrapped_prefix":"`+svcPrefix+`"}`); w.Code != http.StatusOK {
		t.Fatalf("grant: %d %s, want 200", w.Code, w.Body.String())
	}
	first := e.stored(t, svcName)
	if first.PrewrappedPrefix != svcPrefix {
		t.Fatalf("the prefix reads %q, want %q", first.PrewrappedPrefix, svcPrefix)
	}

	e.on(t)
	body := `{"sponsor":"` + svcSponsor2 + `","prewrapped_prefix":"` + svcPrefix + `"}`
	ch := e.held(t, e.patch(t, e.sec, svcName, body))
	if si := e.stored(t, svcName); si.Sponsor != svcSponsor || si.PrewrappedPrefix != svcPrefix {
		t.Fatalf("a held change applied before approval: %+v", si)
	}
	if w := e.decide(t, e.sec2, ch.ID); w.Code != http.StatusOK {
		t.Fatalf("approve: %d %s, want 200", w.Code, w.Body.String())
	}
	moved := e.stored(t, svcName)
	if moved.Sponsor != svcSponsor2 || moved.PrewrappedPrefix != svcPrefix || !moved.SponsorSince.After(first.SponsorSince) {
		t.Fatalf("after approval %+v, want sponsor %q holding %q under a newer sponsorship", moved, svcSponsor2, svcPrefix)
	}
	oldSponsorshipRefused(t, e, first.SponsorSince)

	// The admin token applies the same PATCH directly, with the switch on.
	if w := do(t, e.h.srv, http.MethodPatch, "/api/v1/service-identities/"+svcName, adminToken,
		`{"sponsor":"`+svcSponsor+`","prewrapped_prefix":"`+svcPrefix+`"}`); w.Code != http.StatusOK {
		t.Fatalf("admin-token move: %d %s, want 200", w.Code, w.Body.String())
	}
	back := e.stored(t, svcName)
	if back.Sponsor != svcSponsor || back.PrewrappedPrefix != svcPrefix || !back.SponsorSince.After(moved.SponsorSince) {
		t.Fatalf("after the admin-token move %+v, want sponsor %q holding %q under a newer sponsorship", back, svcSponsor, svcPrefix)
	}
	oldSponsorshipRefused(t, e, moved.SponsorSince)

	// A move that names no prefix leaves the new sponsor with none.
	if w := do(t, e.h.srv, http.MethodPatch, "/api/v1/service-identities/"+svcName, adminToken, `{"sponsor":"`+svcSponsor2+`"}`); w.Code != http.StatusOK {
		t.Fatalf("admin-token move without a prefix: %d %s", w.Code, w.Body.String())
	}
	if si := e.stored(t, svcName); si.PrewrappedPrefix != "" {
		t.Errorf("a move that names no prefix leaves %q, want none", si.PrewrappedPrefix)
	}
}

// svcPwDigest pins every image these tests register; svcPwCanary is the test-only string no audit row may carry.
const (
	svcPwDigest = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	svcPwCanary = "wardyn-test-canary-7f3a"
)

// svcPwImage is a canonical, digest-pinned image under svcPrefix.
func svcPwImage(repo string) string { return "registry.example.com/team/" + repo + "@" + svcPwDigest }

// svcPwJSON is m as a request body.
func svcPwJSON(m map[string]any) string {
	b, _ := json.Marshal(m)
	return string(b)
}

// svcPwBody is a prewrapped registration of image.
func svcPwBody(image string) string {
	return svcPwJSON(map[string]any{"kind": types.BaseImageKindPrewrapped, "image": image})
}

// svcPwPrefixBody is the PATCH that sets the identity's prewrapped prefix.
func svcPwPrefixBody(prefix string) string {
	return svcPwJSON(map[string]any{"prewrapped_prefix": prefix})
}

// svcPwAudit is the recorder these tests give the server: every row goes to the harness's in-memory recorder, and to the
// audit table, so a test can read refusals the way an operator does.
type svcPwAudit struct {
	mem *recRecorder
	pg  store.Recorder
}

func (a svcPwAudit) Record(ctx context.Context, ev types.AuditEvent) error {
	_ = a.mem.Record(ctx, ev)
	return a.pg.Record(ctx, ev)
}

// svcPwRow is one stored audit row.
type svcPwRow struct {
	ID                                   uuid.UUID
	ActorType, Actor, Action, Target     string
	Outcome, SourceIP, PrevHash, RowHash string
	Raw                                  string
	Data                                 map[string]any
}

// svcPwShortenTimers shortens the check worker's poll and creation fence, restored once the server's background work has
// been joined (the restore is registered first, so it runs last).
func svcPwShortenTimers(t *testing.T) {
	t.Helper()
	poll, fence := servicePrewrappedLivePoll, servicePrewrappedCreateFence
	servicePrewrappedLivePoll, servicePrewrappedCreateFence = 50*time.Millisecond, 100*time.Millisecond
	t.Cleanup(func() { servicePrewrappedLivePoll, servicePrewrappedCreateFence = poll, fence })
}

// svcPwAgeSponsorships is ageFreshSponsorships for a deployment with prefix grants: it moves a fresh grant's
// prewrapped_prefix_since with its sponsor_since, so the grant stays bound to the sponsorship it was made under.
func svcPwAgeSponsorships(t *testing.T, e svcPwEnv) {
	t.Helper()
	if _, err := e.pool.Exec(context.Background(), `UPDATE service_identities SET
		prewrapped_prefix_since = CASE WHEN prewrapped_prefix_since = sponsor_since THEN sponsor_since - interval '1 hour' ELSE prewrapped_prefix_since END,
		sponsor_since = sponsor_since - interval '1 hour'
		WHERE sponsor_since > now() - interval '1 hour' AND sponsor_since <= now()`); err != nil {
		t.Fatalf("age sponsorships: %v", err)
	}
}

// svcPwEnv is a service identity deployment (switch off until a test turns it on) whose server has a checker that waits
// on the runner's gate, a store with a SIEM sink, durable audit rows and the audit preparation the serving chain gives.
type svcPwEnv struct {
	svcGovEnv
	rn   *prewrapRunner
	sink *egcSink
	tok  types.APIToken // the identity's token, once ready has minted it
}

func newSvcPwEnv(t *testing.T) svcPwEnv {
	t.Helper()
	svcPwShortenTimers(t)
	e := svcPwEnv{svcGovEnv: newSvcGovEnv(t), sink: &egcSink{}}
	e.rn = &prewrapRunner{fakeRunner: &fakeRunner{}, gate: make(chan struct{}),
		verdicts: []runner.ImageArchVerdict{{Arch: "amd64", Code: runner.ImageCheckPassed}, {Arch: "arm64", Code: runner.ImageCheckPlatformMissing}}}
	pg := store.NewPG(e.pool)
	pg.SIEM = e.sink
	e.st = pg
	srv := e.h.srv
	srv.cfg.Store = pg
	srv.cfg.Runner = e.rn
	srv.cfg.RunnerAuditPrepare = egcIdentityPrepare
	srv.cfg.Audit = svcPwAudit{mem: e.h.audit, pg: store.Recorder{Pool: e.pool}}
	srv.router = srv.routes()
	t.Cleanup(func() { close(e.rn.gate) }) // release any check a test left waiting, before the server's work is joined
	return e
}

// mintAged has the sponsor mint a token after aging the sponsorships, keeping every prefix grant bound.
func (e svcPwEnv) mintAged(t *testing.T, as *http.Cookie, name string) types.APIToken {
	t.Helper()
	svcPwAgeSponsorships(t, e)
	return e.mustMintWith(t, e.mintReqUnaged, as, name)
}

// ready creates the identity, mints its token, and grants prefix when it is not "" (the grant comes after the token: it
// is bound to the sponsorship, which the token's aging moved).
func (e *svcPwEnv) ready(t *testing.T, prefix string) {
	t.Helper()
	e.mustCreate(t, svcName, svcSponsor)
	e.tok = e.mintAged(t, e.sponsor, svcName)
	if prefix != "" {
		e.grant(t, prefix)
	}
}

func (e svcPwEnv) grant(t *testing.T, prefix string) {
	t.Helper()
	if w := e.patch(t, e.sec, svcName, svcPwPrefixBody(prefix)); w.Code != http.StatusOK {
		t.Fatalf("grant %q: %d %s, want 200", prefix, w.Code, w.Body.String())
	}
}

// post is the identity's registration of body, with token.
func (e svcPwEnv) post(t *testing.T, token, body string) *httptest.ResponseRecorder {
	t.Helper()
	return do(t, e.h.srv, http.MethodPost, "/api/v1/base-images", token, body)
}

// register has the identity register image and returns its receipt, failing unless the answer is 201.
func (e svcPwEnv) register(t *testing.T, image string) servicePrewrappedReceipt {
	t.Helper()
	w := e.post(t, e.tok.Token, svcPwBody(image))
	if w.Code != http.StatusCreated {
		t.Fatalf("register %s: %d %s, want 201", image, w.Code, w.Body.String())
	}
	return svcPwReceipt(t, w)
}

func svcPwReceipt(t *testing.T, w *httptest.ResponseRecorder) servicePrewrappedReceipt {
	t.Helper()
	var r servicePrewrappedReceipt
	if err := json.Unmarshal(w.Body.Bytes(), &r); err != nil {
		t.Fatalf("receipt %s: %v", w.Body.String(), err)
	}
	return r
}

// refused checks a refusal: its status and its reason.
func svcPwRefused(t *testing.T, what string, w *httptest.ResponseRecorder, code int, reason string) {
	t.Helper()
	if w.Code != code || respReason(w) != reason {
		t.Errorf("%s: %d %s, want %d %s", what, w.Code, w.Body.String(), code, reason)
	}
}

func (e svcPwEnv) count(t *testing.T, query string, args ...any) int {
	t.Helper()
	var n int
	if err := e.pool.QueryRow(context.Background(), query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// images is how many base_images rows carry image; work is the identity ledger's size.
func (e svcPwEnv) images(t *testing.T, image string) int {
	t.Helper()
	return e.count(t, `SELECT count(*) FROM base_images WHERE image = $1`, image)
}

func (e svcPwEnv) work(t *testing.T) int {
	t.Helper()
	return e.count(t, `SELECT count(*) FROM service_image_check_work`)
}

// rows reads the stored audit rows that satisfy where (its own $n arguments), oldest first.
func (e svcPwEnv) rows(t *testing.T, where string, args ...any) []svcPwRow {
	t.Helper()
	rs, err := e.pool.Query(context.Background(), `SELECT id, actor_type, actor, action, target, outcome, source_ip,
		COALESCE(prev_hash, ''), COALESCE(row_hash, ''), data::text FROM audit_events WHERE `+where+` ORDER BY seq`, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rs.Close()
	var out []svcPwRow
	for rs.Next() {
		var r svcPwRow
		if err := rs.Scan(&r.ID, &r.ActorType, &r.Actor, &r.Action, &r.Target, &r.Outcome, &r.SourceIP, &r.PrevHash, &r.RowHash, &r.Raw); err != nil {
			t.Fatal(err)
		}
		_ = json.Unmarshal([]byte(r.Raw), &r.Data)
		out = append(out, r)
	}
	return out
}

// denied is the identity door's refusals so far: the authz.denied rows that name the route.
func (e svcPwEnv) denied(t *testing.T) []svcPwRow {
	t.Helper()
	return e.rows(t, `action = 'authz.denied' AND target = $1`, servicePrewrappedRoute)
}

// eventually polls cond for ten seconds.
func svcPwEventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !cond(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

// started waits until n checks have been called.
func (e svcPwEnv) started(t *testing.T, n int) {
	t.Helper()
	svcPwEventually(t, strconv.Itoa(n)+" checks to start", func() bool { return e.rn.checks() >= n })
}

// noMoreChecks asserts that, after a short settle, exactly n checks have been called.
func (e svcPwEnv) noMoreChecks(t *testing.T, n int) {
	t.Helper()
	time.Sleep(100 * time.Millisecond)
	if got := e.rn.checks(); got != n {
		t.Errorf("%d checks started, want %d", got, n)
	}
}

// release lets one waiting check answer.
func (e svcPwEnv) release(t *testing.T) {
	t.Helper()
	select {
	case e.rn.gate <- struct{}{}:
	case <-time.After(10 * time.Second):
		t.Fatal("no check was waiting on the gate")
	}
}

// drained waits until the identity ledger holds want rows: every released check has been reaped.
func (e svcPwEnv) drained(t *testing.T, want int) {
	t.Helper()
	svcPwEventually(t, "the check ledger to reach "+strconv.Itoa(want)+" rows", func() bool { return e.work(t) == want })
}

// settled waits for the row's check to reach status.
func (e svcPwEnv) settled(t *testing.T, id uuid.UUID, status string) types.BaseImageEntry {
	t.Helper()
	var b types.BaseImageEntry
	svcPwEventually(t, "the check to read "+status, func() bool {
		var err error
		if b, err = e.st.GetBaseImage(context.Background(), id); err != nil {
			t.Fatal(err)
		}
		return b.Check != nil && b.Check.Status == status
	})
	return b
}

// lastUpdate is the data of the newest service_identity.update row.
func (e svcPwEnv) lastUpdate(t *testing.T) map[string]any {
	t.Helper()
	rows := e.audits("service_identity.update")
	if len(rows) == 0 {
		t.Fatal("no service_identity.update row")
	}
	return dataOf(t, rows[len(rows)-1])
}

// scope has the identity's token try a route its allow-list leaves out.
func (e svcPwEnv) scope(t *testing.T, method, path, body string) {
	t.Helper()
	w := e.as(t, e.tok.Token, method, path, body)
	svcPwRefused(t, method+" "+path+" as the service", w, http.StatusForbidden, "service_scope")
}

// TestPG_ServicePrewrapped_RegistersUnderPrefix: an image under the identity's prefix is registered, checked and
// admitted, with its write row durable when the handler returns and its admit row naming the attempt and the sponsor.
func TestPG_ServicePrewrapped_RegistersUnderPrefix(t *testing.T) {
	e := newSvcPwEnv(t)
	e.ready(t, svcPrefix)
	ctx := context.Background()
	img := svcPwImage("x")

	w := e.post(t, e.tok.Token, svcPwBody(img))
	got := svcPwReceipt(t, w)
	if w.Code != http.StatusCreated || !got.Created || got.Status != types.BaseImageCheckChecking || got.Image != img {
		t.Fatalf("register: %d %s, want 201 created, checking", w.Code, w.Body.String())
	}
	row, err := e.st.GetBaseImageByRef(ctx, types.BaseImageKindPrewrapped, img)
	if err != nil || row.ID != got.ID || row.Kind != types.BaseImageKindPrewrapped || row.RegisteredBy != svcPrin || row.Check == nil {
		t.Fatalf("stored row %+v (%v), want prewrapped, registered by %s, checking", row, err, svcPrin)
	}

	// The write row is in the audit table the moment the handler returns.
	writes := e.rows(t, `action = 'base_image.write' AND target = $1`, got.ID.String())
	if len(writes) != 1 {
		t.Fatalf("base_image.write rows: %d, want 1", len(writes))
	}
	wr := writes[0]
	if wr.ActorType != string(types.ActorService) || wr.Actor != svcPrin || wr.SourceIP == "" || wr.PrevHash == "" || wr.RowHash == "" {
		t.Errorf("write row %+v, want a service actor, a source and both hashes", wr)
	}
	if wr.Data["prefix"] != svcPrefix || wr.Data["token_id"] != e.tok.ID.String() || wr.Data["created"] != true ||
		wr.Data["attempt"] != row.Check.Attempt.String() || wr.Data["sponsor"] != svcSponsor {
		t.Errorf("write row data %v, want prefix, token_id %s, created, attempt %s, sponsor", wr.Data, e.tok.ID, row.Check.Attempt)
	}

	// A run naming the image is refused until its verdict, then admitted.
	if _, reason := e.h.srv.validateImageBuildRequest(ctx, createRunRequest{Image: img}); reason != reasonPrewrappedImageNotRegistered {
		t.Errorf("run naming the image before the verdict: %q, want %s", reason, reasonPrewrappedImageNotRegistered)
	}
	e.release(t)
	e.settled(t, got.ID, types.BaseImageCheckReady)
	if msg, reason := e.h.srv.validateImageBuildRequest(ctx, createRunRequest{Image: img}); msg != "" {
		t.Errorf("run naming the ready image: %s %s, want admitted", reason, msg)
	}
	admits := e.rows(t, `action = 'base_image.admit' AND target = $1`, got.ID.String())
	if len(admits) != 1 || admits[0].Data["attempt"] != row.Check.Attempt.String() || admits[0].Data["sponsor"] != svcSponsor {
		t.Errorf("base_image.admit rows %+v, want one carrying attempt %s and sponsor %s", admits, row.Check.Attempt, svcSponsor)
	}
}

// TestPG_ServicePrewrapped_NoPrefix: an identity with no prefix registers nothing.
func TestPG_ServicePrewrapped_NoPrefix(t *testing.T) {
	e := newSvcPwEnv(t)
	e.ready(t, "")
	img := svcPwImage("x")
	svcPwRefused(t, "no prefix", e.post(t, e.tok.Token, svcPwBody(img)), http.StatusForbidden, "service_image_prefix")
	if n := e.images(t, img) + e.work(t); n != 0 {
		t.Errorf("%d rows were written for a refused registration", n)
	}
	e.noMoreChecks(t, 0)
	rows := e.denied(t)
	if len(rows) != 1 || rows[0].Data["refusal"] != "no_prefix" || rows[0].Data["reason"] != "service_image_prefix" {
		t.Errorf("authz.denied rows %+v, want one refusal no_prefix", rows)
	}
}

// TestPG_ServicePrewrapped_OutsidePrefix: every spelling the prefix does not cover is refused and audited with the
// rule alone, and a tag with no digest is the registration's own 400.
func TestPG_ServicePrewrapped_OutsidePrefix(t *testing.T) {
	e := newSvcPwEnv(t)
	e.ready(t, svcPrefix)
	const host = "registry.example.com"
	upper := "sha256:" + strings.Repeat("A", 64)
	refused := []string{
		host + "/team@" + svcPwDigest,
		host + "/team-evil/x@" + svcPwDigest,
		host + "/teamx/y@" + svcPwDigest,
		"REGISTRY.example.com/team/x@" + svcPwDigest,
		host + ":443/team/x@" + svcPwDigest,
		host + "/team/../other/x@" + svcPwDigest,
		host + "/team/./x@" + svcPwDigest,
		host + "/team//x@" + svcPwDigest,
		host + "/team/%2e%2e/x@" + svcPwDigest,
		host + "/team/X@" + svcPwDigest,
		host + "/team/x:a:b@" + svcPwDigest,
		"team/x@" + svcPwDigest,
		"index.docker.io/team/x@" + svcPwDigest,
		host + "/team/x*@" + svcPwDigest,
		host + `/team/x\y@` + svcPwDigest,
		host + "/team/x:" + strings.Repeat("t", 129) + "@" + svcPwDigest,
		host + "/team/x@" + upper,
	}
	for _, img := range refused {
		before := len(e.denied(t))
		w := e.post(t, e.tok.Token, svcPwBody(img))
		svcPwRefused(t, "image "+img, w, http.StatusForbidden, "service_image_prefix")
		if e.images(t, img) != 0 {
			t.Errorf("a row was written for %s", img)
		}
		rows := e.denied(t)
		if len(rows) != before+1 {
			t.Errorf("image %s wrote %d refusal rows, want 1", img, len(rows)-before)
			continue
		}
		if d := rows[len(rows)-1].Data; d["refusal"] != "outside_prefix" || d["prefix"] != svcPrefix {
			t.Errorf("image %s refusal row %v, want outside_prefix under %s", img, d, svcPrefix)
		}
	}
	// A tag with no digest is under the prefix: the registration's own 400, and no refusal row.
	before := len(e.denied(t))
	svcPwRefused(t, "tag only", e.post(t, e.tok.Token, svcPwBody(host+"/team/x:1")), http.StatusBadRequest, reasonPrewrappedImageNotPinned)
	if n := len(e.denied(t)); n != before {
		t.Errorf("a 400 wrote %d refusal rows", n-before)
	}
	e.noMoreChecks(t, 0)
	if n := e.work(t); n != 0 {
		t.Errorf("%d ledger rows after refusals only", n)
	}
}

// TestPG_ServicePrewrapped_RefusalAuditCarriesNoInput: no byte of a refused request reaches an audit row, the audit API,
// the export or the SIEM sink, whatever the input.
func TestPG_ServicePrewrapped_RefusalAuditCarriesNoInput(t *testing.T) {
	e := newSvcPwEnv(t)
	e.ready(t, svcPrefix)
	const other = "no-prefix-bot"
	e.mustCreate(t, other, svcSponsor)
	otherTok := e.mintAged(t, e.sponsor, other)
	const host = "registry.example.com"
	long := host + "/team/" + strings.Repeat("a", 1990) + svcPwCanary + strings.Repeat("a", 1990)
	valid := svcPwImage("x")
	cases := []struct {
		what, token, body string
		code              int
	}{
		{"userinfo and query", e.tok.Token, svcPwBody("https://user:" + svcPwCanary + "@" + host + "/team/x?token=" + svcPwCanary), http.StatusForbidden},
		{"fragment", e.tok.Token, svcPwBody(host + "/team/x@" + svcPwDigest + "#" + svcPwCanary), http.StatusForbidden},
		{"canonical outside the prefix", e.tok.Token, svcPwBody(host + "/other/" + svcPwCanary + "@" + svcPwDigest), http.StatusForbidden},
		{"4000 characters", e.tok.Token, svcPwBody(long), http.StatusForbidden},
		{"kind registry", e.tok.Token, svcPwJSON(map[string]any{"kind": "registry", "name": svcPwCanary, "image": host + "/team/" + svcPwCanary + ":1"}), http.StatusForbidden},
		{"no prefix", otherTok.Token, svcPwBody(host + "/team/" + svcPwCanary + "@" + svcPwDigest), http.StatusForbidden},
		{"unknown field", e.tok.Token, svcPwJSON(map[string]any{"kind": "prewrapped", "image": valid, "note": svcPwCanary}), http.StatusBadRequest},
	}
	for _, c := range cases {
		if w := e.post(t, c.token, c.body); w.Code != c.code {
			t.Errorf("%s: %d %s, want %d", c.what, w.Code, w.Body.String(), c.code)
		}
	}

	if n := e.count(t, `SELECT count(*) FROM audit_events WHERE target ILIKE '%' || $1 || '%' OR data::text ILIKE '%' || $1 || '%'`, svcPwCanary); n != 0 {
		t.Errorf("%d audit rows carry the canary", n)
	}
	list := do(t, e.h.srv, http.MethodGet, "/api/v1/audit?action=authz.denied", adminToken, "")
	export := do(t, e.h.srv, http.MethodGet, "/api/v1/audit/export", adminToken, "")
	if list.Code != http.StatusOK || !strings.Contains(list.Body.String(), "outside_prefix") {
		t.Fatalf("GET /audit?action=authz.denied: %d %s, want the refusal rows", list.Code, list.Body.String())
	}
	if export.Code != http.StatusOK || !strings.Contains(export.Body.String(), "outside_prefix") {
		t.Fatalf("GET /audit/export: %d, want the refusal rows", export.Code)
	}
	for what, body := range map[string]string{"GET /audit": list.Body.String(), "GET /audit/export": export.Body.String()} {
		if strings.Contains(body, svcPwCanary) {
			t.Errorf("%s carries the canary", what)
		}
	}
	for _, ev := range append(e.sink.sent(), e.h.audit.snapshot()...) {
		if b, _ := json.Marshal(ev); strings.Contains(string(b), svcPwCanary) {
			t.Errorf("a sent or recorded %s row carries the canary: %s", ev.Action, b)
		}
	}
	rows := e.denied(t)
	if len(rows) != 6 {
		t.Fatalf("%d refusal rows, want 6 (the 400 is none)", len(rows))
	}
	for _, r := range rows {
		if refusal, _ := r.Data["refusal"].(string); !slices.Contains([]string{"no_prefix", "kind", "outside_prefix", "changed", "checks_busy"}, refusal) {
			t.Errorf("refusal %v is not in the fixed set", r.Data["refusal"])
		}
	}
}

// TestPG_ServicePrewrapped_PrewrappedOnly: every other kind is refused before the security tier's handler, so no row of it
// exists afterwards.
func TestPG_ServicePrewrapped_PrewrappedOnly(t *testing.T) {
	e := newSvcPwEnv(t)
	e.ready(t, svcPrefix)
	for _, kind := range []string{"registry", "custom", "byo", ""} {
		before := len(e.denied(t))
		body := svcPwJSON(map[string]any{"kind": kind, "name": "n", "image": svcPwImage("x")})
		svcPwRefused(t, "kind "+kind, e.post(t, e.tok.Token, body), http.StatusForbidden, "service_image_prefix")
		rows := e.denied(t)
		if len(rows) != before+1 || rows[len(rows)-1].Data["refusal"] != "kind" {
			t.Errorf("kind %q: refusal rows %d, newest %v, want one with refusal kind", kind, len(rows)-before, rows)
		}
		if n := e.count(t, `SELECT count(*) FROM base_images WHERE kind = $1`, kind); n != 0 {
			t.Errorf("%d base_images rows of kind %q exist", n, kind)
		}
	}
}

// TestPG_ServicePrewrapped_BodyCannotWiden: the body has the fields of the security tier's registration and no others.
func TestPG_ServicePrewrapped_BodyCannotWiden(t *testing.T) {
	e := newSvcPwEnv(t)
	e.ready(t, svcPrefix)
	for _, field := range []string{"prewrapped_prefix", "prefix", "registered_by"} {
		body := svcPwJSON(map[string]any{"kind": "prewrapped", "image": svcPwImage("x"), field: "registry.example.com/*"})
		if w := e.post(t, e.tok.Token, body); w.Code != http.StatusBadRequest {
			t.Errorf("field %s: %d %s, want 400", field, w.Code, w.Body.String())
		}
	}
	steps := svcPwJSON(map[string]any{"kind": "prewrapped", "image": svcPwImage("x"), "steps": []string{"RUN true"}})
	svcPwRefused(t, "steps", e.post(t, e.tok.Token, steps), http.StatusBadRequest, reasonBaseImageWriteInvalid)
	if n := e.images(t, svcPwImage("x")) + e.work(t); n != 0 {
		t.Errorf("%d rows were written for refused bodies", n)
	}
	e.noMoreChecks(t, 0)
}

// hit has a security admin register image as name and the identity post it, returning the admin's row and the
// identity's response.
func (e svcPwEnv) hit(t *testing.T, image, name string) (types.BaseImageEntry, *httptest.ResponseRecorder) {
	t.Helper()
	w := doSSO(t, e.h.srv, http.MethodPost, "/api/v1/base-images", e.sec, svcPwJSON(map[string]any{"kind": "prewrapped", "name": name, "image": image}))
	var admin types.BaseImageEntry
	if w.Code != http.StatusCreated || json.Unmarshal(w.Body.Bytes(), &admin) != nil {
		t.Fatalf("security admin register: %d %s, want 201", w.Code, w.Body.String())
	}
	return admin, e.post(t, e.tok.Token, svcPwBody(image))
}

// TestPG_ServicePrewrapped_IdentityHitUnchanged: an image another principal registered is answered as a hit and nothing
// of its row changes.
func TestPG_ServicePrewrapped_IdentityHitUnchanged(t *testing.T) {
	e := newSvcPwEnv(t)
	e.ready(t, svcPrefix)
	img := svcPwImage("hit")
	admin, w := e.hit(t, img, "sdk-custom")
	before, err := e.st.GetBaseImage(context.Background(), admin.ID)
	if err != nil {
		t.Fatal(err)
	}
	if r := svcPwReceipt(t, w); w.Code != http.StatusOK || r.Created || r.ID != admin.ID {
		t.Fatalf("hit: %d %s, want 200 on %s, not created", w.Code, w.Body.String(), admin.ID)
	}
	after, err := e.st.GetBaseImage(context.Background(), admin.ID)
	if err != nil {
		t.Fatal(err)
	}
	if after.Name != "sdk-custom" || after.RegisteredBy != "" || after.Check.Attempt != before.Check.Attempt || !after.UpdatedAt.Equal(before.UpdatedAt) {
		t.Errorf("row after the hit %+v, want name, registered_by, attempt and updated_at as before %+v", after, before)
	}
	writes := e.rows(t, `action = 'base_image.write' AND actor = $1`, svcPrin)
	if len(writes) != 1 || writes[0].Target != admin.ID.String() || writes[0].Data["created"] != false {
		t.Errorf("the identity's base_image.write rows %+v, want one for %s with created false", writes, admin.ID)
	}
	if n := e.work(t); n != 0 {
		t.Errorf("a hit left %d ledger rows", n)
	}
}

// TestPG_ServicePrewrapped_ReceiptIsMinimal: a receipt, new or a hit, says nothing of the row but four fields.
func TestPG_ServicePrewrapped_ReceiptIsMinimal(t *testing.T) {
	e := newSvcPwEnv(t)
	e.ready(t, svcPrefix)
	keys := func(w *httptest.ResponseRecorder) []string {
		var m map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &m); err != nil {
			t.Fatal(err)
		}
		out := make([]string, 0, len(m))
		for k := range m {
			out = append(out, k)
		}
		slices.Sort(out)
		return out
	}
	want := []string{"created", "id", "image", "status"}
	_, hit := e.hit(t, svcPwImage("seen"), "sdk-custom")
	if got := keys(hit); hit.Code != http.StatusOK || !slices.Equal(got, want) {
		t.Errorf("hit receipt keys %v (%d), want %v", got, hit.Code, want)
	}
	if fresh := e.post(t, e.tok.Token, svcPwBody(svcPwImage("fresh"))); fresh.Code != http.StatusCreated || !slices.Equal(keys(fresh), want) {
		t.Errorf("new receipt keys %v (%d), want %v", keys(fresh), fresh.Code, want)
	}
}

// TestPG_ServicePrewrapped_ConcurrentWithAdmin: the identity and a security admin registering one image at once leave one
// row, one check and one 201, and the loser writes nothing.
func TestPG_ServicePrewrapped_ConcurrentWithAdmin(t *testing.T) {
	e := newSvcPwEnv(t)
	e.ready(t, svcPrefix)
	for round := 0; round < 20; round++ {
		img := svcPwImage("race" + strconv.Itoa(round))
		checks := e.rn.checks()
		var svc, adm *httptest.ResponseRecorder
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			svc = e.post(t, e.tok.Token, svcPwBody(img))
		}()
		go func() {
			defer wg.Done()
			<-start
			adm = doSSO(t, e.h.srv, http.MethodPost, "/api/v1/base-images", e.sec, svcPwBody(img))
		}()
		close(start)
		wg.Wait()

		if e.images(t, img) != 1 {
			t.Fatalf("round %d: %d rows for %s, want 1", round, e.images(t, img), img)
		}
		row, err := e.st.GetBaseImageByRef(context.Background(), types.BaseImageKindPrewrapped, img)
		if err != nil {
			t.Fatal(err)
		}
		created := 0
		for _, w := range []*httptest.ResponseRecorder{svc, adm} {
			if w.Code == http.StatusCreated {
				created++
			} else if w.Code != http.StatusOK {
				t.Fatalf("round %d: %d %s, want 201 or 200", round, w.Code, w.Body.String())
			}
		}
		if created != 1 {
			t.Fatalf("round %d: service %d, admin %d, want exactly one 201", round, svc.Code, adm.Code)
		}
		if svc.Code == http.StatusCreated {
			if row.RegisteredBy != svcPrin {
				t.Errorf("round %d: the service won but registered_by is %q", round, row.RegisteredBy)
			}
		} else {
			var won types.BaseImageEntry
			if err := json.Unmarshal(adm.Body.Bytes(), &won); err != nil {
				t.Fatal(err)
			}
			if r := svcPwReceipt(t, svc); r.Created || r.ID != row.ID || row.RegisteredBy != "" ||
				!row.UpdatedAt.Truncate(time.Microsecond).Equal(won.UpdatedAt.Truncate(time.Microsecond)) {
				t.Errorf("round %d: the service lost with receipt %+v and row %+v, want a 200 hit and the admin's updated_at %s", round, r, row, won.UpdatedAt)
			}
		}
		e.started(t, checks+1)
		e.noMoreChecks(t, checks+1)
		e.release(t)
		e.drained(t, 0)
	}
}

// TestPG_ServicePrewrapped_ChecksBusy: four checks in flight make a fifth image a 409, a hit still answers, and a slot
// frees once a verdict is reaped.
func TestPG_ServicePrewrapped_ChecksBusy(t *testing.T) {
	e := newSvcPwEnv(t)
	e.ready(t, svcPrefix)
	var first servicePrewrappedReceipt
	for i := 1; i <= servicePrewrappedChecksMax; i++ {
		r := e.register(t, svcPwImage("b"+strconv.Itoa(i)))
		if i == 1 {
			first = r
		}
	}
	w := e.post(t, e.tok.Token, svcPwBody(svcPwImage("b5")))
	svcPwRefused(t, "a fifth check", w, http.StatusConflict, "service_image_checks_busy")
	if got := w.Header().Get("Retry-After"); got != "60" {
		t.Errorf("Retry-After %q, want 60", got)
	}
	rows := e.denied(t)
	if len(rows) != 1 || rows[0].Data["refusal"] != "checks_busy" || rows[0].Data["prefix"] != svcPrefix {
		t.Errorf("refusal rows %+v, want one checks_busy under the prefix", rows)
	}
	if e.images(t, svcPwImage("b5")) != 0 {
		t.Error("the refused image has a row")
	}
	if w := e.post(t, e.tok.Token, svcPwBody(svcPwImage("b1"))); w.Code != http.StatusOK || svcPwReceipt(t, w).ID != first.ID {
		t.Errorf("hit on a checking row: %d %s, want 200", w.Code, w.Body.String())
	}

	e.release(t)
	e.drained(t, servicePrewrappedChecksMax-1)
	if r := e.register(t, svcPwImage("b5")); !r.Created {
		t.Errorf("registration after a slot freed: %+v, want created", r)
	}
}

// TestPG_ServicePrewrapped_CheckUnavailable: with no substrate that can check, the registration is the usual 422 and
// stores nothing.
func TestPG_ServicePrewrapped_CheckUnavailable(t *testing.T) {
	e := newSvcPwEnv(t)
	e.ready(t, svcPrefix)
	e.rn.unavailable = "not proven"
	img := svcPwImage("x")
	svcPwRefused(t, "no checker", e.post(t, e.tok.Token, svcPwBody(img)), http.StatusUnprocessableEntity, reasonPrewrappedCheckUnavailable)
	if n := e.images(t, img) + e.work(t) + len(e.rows(t, `action = 'base_image.write'`)); n != 0 {
		t.Errorf("%d rows were written for an unavailable check", n)
	}
	e.noMoreChecks(t, 0)
}

// TestPG_ServicePrewrapped_AuditPreparationFails: with no audit preparation, or one that fails, nothing is registered.
func TestPG_ServicePrewrapped_AuditPreparationFails(t *testing.T) {
	e := newSvcPwEnv(t)
	e.ready(t, svcPrefix)
	img := svcPwImage("x")
	failing := func(context.Context, types.AuditEvent) (types.AuditEvent, error) {
		return types.AuditEvent{}, errors.New("preparation unavailable")
	}
	for what, prepare := range map[string]func(context.Context, types.AuditEvent) (types.AuditEvent, error){"none": nil, "failing": failing} {
		e.h.srv.cfg.RunnerAuditPrepare = prepare
		svcPwRefused(t, what+" preparation", e.post(t, e.tok.Token, svcPwBody(img)), http.StatusServiceUnavailable, reasonAuditUnavailable)
		if n := e.images(t, img) + e.work(t) + len(e.rows(t, `action = 'base_image.write'`)); n != 0 {
			t.Errorf("%s preparation: %d rows were written", what, n)
		}
		e.noMoreChecks(t, 0)
	}
	e.h.srv.cfg.RunnerAuditPrepare = egcIdentityPrepare
	if r := e.register(t, img); !r.Created {
		t.Errorf("registration once prepared: %+v, want created", r)
	}
}

// TestPG_ServicePrewrapped_AuditAppendFails: an audit row that cannot be appended rolls the registration back, and the
// same request registers once the chain is free.
func TestPG_ServicePrewrapped_AuditAppendFails(t *testing.T) {
	e := newSvcPwEnv(t)
	e.ready(t, svcPrefix)
	restore := db.AuditChainLockTimeout
	db.AuditChainLockTimeout = 200 * time.Millisecond
	t.Cleanup(func() { db.AuditChainLockTimeout = restore })

	ctx := context.Background()
	conn, err := pgx.Connect(ctx, e.pool.Config().ConnString())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx) //nolint:errcheck // a test's own connection
	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // released explicitly below
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, db.AuditChainLockKey); err != nil {
		t.Fatal(err)
	}

	img := svcPwImage("x")
	if w := e.post(t, e.tok.Token, svcPwBody(img)); w.Code != http.StatusInternalServerError {
		t.Fatalf("registration while the audit chain is held: %d %s, want 500", w.Code, w.Body.String())
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if n := e.images(t, img) + e.work(t) + len(e.rows(t, `action = 'base_image.write'`)); n != 0 {
		t.Errorf("%d rows were written for a registration whose audit row failed", n)
	}
	e.noMoreChecks(t, 0)

	if r := e.register(t, img); !r.Created {
		t.Fatalf("the same request once the chain is free: %+v, want created", r)
	}
	if rows := e.rows(t, `action = 'base_image.write' AND data->>'created' = 'true'`); len(rows) != 1 {
		t.Errorf("%d created base_image.write rows, want 1", len(rows))
	}
}

// TestPG_ServicePrewrapped_RetryAfterLostAnswer: a pipeline that lost the 201 and posts again gets the 200, with one
// row, one check and one created row for each answer.
func TestPG_ServicePrewrapped_RetryAfterLostAnswer(t *testing.T) {
	e := newSvcPwEnv(t)
	e.ready(t, svcPrefix)
	img := svcPwImage("x")
	first := e.post(t, e.tok.Token, svcPwBody(img))
	second := e.post(t, e.tok.Token, svcPwBody(img))
	if first.Code != http.StatusCreated || second.Code != http.StatusOK || svcPwReceipt(t, first).ID != svcPwReceipt(t, second).ID {
		t.Fatalf("answers %d then %d, want 201 then 200 on one row", first.Code, second.Code)
	}
	id := svcPwReceipt(t, first).ID.String()
	created, hits := 0, 0
	for _, r := range e.rows(t, `action = 'base_image.write' AND target = $1`, id) {
		if r.Data["created"] == true {
			created++
		} else if r.Data["created"] == false {
			hits++
		}
	}
	if created != 1 || hits != 1 {
		t.Errorf("base_image.write rows: %d created, %d not, want 1 and 1", created, hits)
	}
	e.started(t, 1)
	e.noMoreChecks(t, 1)
}

// TestPG_ServicePrewrapped_OtherRoutesStayOff: the grant opens POST /base-images and nothing else of the catalogue.
func TestPG_ServicePrewrapped_OtherRoutesStayOff(t *testing.T) {
	e := newSvcPwEnv(t)
	e.ready(t, svcPrefix)
	id := e.register(t, svcPwImage("x")).ID.String()
	e.scope(t, http.MethodGet, "/api/v1/base-images", "")
	e.scope(t, http.MethodPost, "/api/v1/base-images/"+id+"/check", "")
	e.scope(t, http.MethodDelete, "/api/v1/base-images/"+id, "")
	if _, err := e.st.GetBaseImageByRef(context.Background(), types.BaseImageKindPrewrapped, svcPwImage("x")); err != nil {
		t.Errorf("the row is gone after refused routes: %v", err)
	}
}

// TestPG_ServicePrewrapped_CannotWidenOrDecide: the identity cannot widen its own prefix, grant one, or decide a change
// or an approval, its own held grant included.
func TestPG_ServicePrewrapped_CannotWidenOrDecide(t *testing.T) {
	e := newSvcPwEnv(t)
	e.ready(t, svcPrefix)
	e.on(t)
	const wider = "registry.example.com/other/*"
	ch := e.held(t, e.patch(t, e.sec, svcName, svcPwPrefixBody(wider)))
	e.scope(t, http.MethodPatch, "/api/v1/service-identities/"+svcName, svcPwPrefixBody(wider))
	e.scope(t, http.MethodPost, "/api/v1/permissions/grants", `{"kind":"image","prefix":"`+wider+`"}`)
	e.scope(t, http.MethodPost, "/api/v1/governance/changes/"+ch.ID.String()+"/approve", "")
	e.scope(t, http.MethodPost, "/api/v1/approvals/"+uuid.NewString()+"/approve", "")
	if si := e.stored(t, svcName); si.PrewrappedPrefix != svcPrefix {
		t.Errorf("prefix after the refused calls %q, want %q", si.PrewrappedPrefix, svcPrefix)
	}
}

// TestPG_ServicePrewrapped_InboundTokenRefused: a CI-exchanged token never reaches the door.
func TestPG_ServicePrewrapped_InboundTokenRefused(t *testing.T) {
	e := newSvcPwEnv(t)
	e.ready(t, svcPrefix)
	in := decodeToken(t, e.mintReq(t, e.sponsor, svcName, `{"name":"in","kind":"inbound"}`))
	if w := e.post(t, in.Token, svcPwBody(svcPwImage("x"))); w.Code != http.StatusUnauthorized {
		t.Errorf("inbound token: %d %s, want 401", w.Code, w.Body.String())
	}
	if e.images(t, svcPwImage("x")) != 0 {
		t.Error("a row was written for an inbound token")
	}
}

// TestPG_ServicePrewrapped_PeopleUnchanged: the door changes nothing for a person: a member is refused as before, the
// security tier registers prewrapped only and answers the full row, and the admin token writes any kind.
func TestPG_ServicePrewrapped_PeopleUnchanged(t *testing.T) {
	e := newSvcPwEnv(t)
	member := doSSO(t, e.h.srv, http.MethodPost, "/api/v1/base-images", e.mem, prewrapBody(prewrapRef))
	tier := doSSO(t, e.h.srv, http.MethodGet, "/api/v1/base-images", e.mem, "")
	if member.Code != http.StatusForbidden || respReason(member) != string(authz.ReasonSecurityAdminSurface) || member.Body.String() != tier.Body.String() {
		t.Errorf("member POST: %d %s, want the tier's 403 %s, as GET answers %s", member.Code, member.Body.String(), authz.ReasonSecurityAdminSurface, tier.Body.String())
	}

	w := doSSO(t, e.h.srv, http.MethodPost, "/api/v1/base-images", e.sec, prewrapBody(prewrapRef))
	var full types.BaseImageEntry
	if err := json.Unmarshal(w.Body.Bytes(), &full); err != nil || w.Code != http.StatusCreated || full.Name != "sdk" || full.Image != prewrapRef ||
		full.Check == nil || full.Check.Status != types.BaseImageCheckChecking || full.RegisteredBy != "" {
		t.Errorf("security admin prewrapped: %d %s (%v), want 201 with the full row", w.Code, w.Body.String(), err)
	}
	if w := doSSO(t, e.h.srv, http.MethodPost, "/api/v1/base-images", e.sec, `{"kind":"registry","image":"ghcr.io/acme/x:1"}`); w.Code != http.StatusForbidden {
		t.Errorf("security admin registry: %d, want 403", w.Code)
	}
	if w := do(t, e.h.srv, http.MethodPost, "/api/v1/base-images", adminToken, `{"kind":"registry","name":"corp","image":"registry.corp.example/base:1"}`); w.Code != http.StatusCreated {
		t.Errorf("admin token registry: %d %s, want 201", w.Code, w.Body.String())
	}
}

// TestPG_ServicePrewrapped_RevokeEndsChecks: removing the prefix ends the identity's running checks, so the verdict is
// never published, and the next registration is refused.
func TestPG_ServicePrewrapped_RevokeEndsChecks(t *testing.T) {
	e := newSvcPwEnv(t)
	e.ready(t, svcPrefix)
	img := svcPwImage("x")
	id := e.register(t, img).ID
	e.started(t, 1)

	if w := e.patch(t, e.sec, svcName, svcPwPrefixBody("")); w.Code != http.StatusOK {
		t.Fatalf("remove the prefix: %d %s, want 200", w.Code, w.Body.String())
	}
	if d := e.lastUpdate(t); d["prewrapped_prefix_from"] != svcPrefix || d["prewrapped_prefix_to"] != "" || d["checks_ended"] != float64(1) {
		t.Errorf("service_identity.update data %v, want the prefix removed and 1 check ended", d)
	}
	e.release(t)
	e.drained(t, 0)
	if rows := e.rows(t, `action = 'base_image.admit'`); len(rows) != 0 {
		t.Errorf("%d base_image.admit rows after the revoke, want none", len(rows))
	}
	row, err := e.st.GetBaseImage(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if v := prewrappedView(row, time.Now()); v.Check.Status != types.BaseImageCheckRefused || v.Check.Reason != imageCheckInterrupted {
		t.Errorf("row reads %+v, want refused %s", v.Check, imageCheckInterrupted)
	}
	svcPwRefused(t, "after the revoke", e.post(t, e.tok.Token, svcPwBody(svcPwImage("y"))), http.StatusForbidden, "service_image_prefix")
	if rows := e.denied(t); len(rows) != 1 || rows[0].Data["refusal"] != "no_prefix" {
		t.Errorf("refusal rows %+v, want one no_prefix", rows)
	}
}

// TestPG_ServicePrewrapped_SponsorChangeClearsPrefix: a sponsor move that names no prefix leaves the new sponsor with none
// and ends the checks; one that names a prefix keeps it, bound to the new sponsorship, and the old sponsorship's token
// cannot register.
func TestPG_ServicePrewrapped_SponsorChangeClearsPrefix(t *testing.T) {
	e := newSvcPwEnv(t)
	e.ready(t, svcPrefix)
	oldTok := e.tok
	e.register(t, svcPwImage("one"))
	before := e.stored(t, svcName)

	// A move that names the prefix the identity already has keeps it, granted to the new sponsorship.
	body := svcPwJSON(map[string]any{"sponsor": svcSponsor2, "prewrapped_prefix": svcPrefix})
	if w := e.patch(t, e.sec, svcName, body); w.Code != http.StatusOK {
		t.Fatalf("move naming the prefix: %d %s, want 200", w.Code, w.Body.String())
	}
	moved := e.stored(t, svcName)
	if moved.Sponsor != svcSponsor2 || moved.PrewrappedPrefix != svcPrefix || !moved.SponsorSince.After(before.SponsorSince) {
		t.Fatalf("after the move %+v, want sponsor %q holding %q under a newer sponsorship", moved, svcSponsor2, svcPrefix)
	}
	if d := e.lastUpdate(t); d["checks_ended"] != float64(1) {
		t.Errorf("service_identity.update data %v, want the old sponsorship's check ended", d)
	}
	if w := e.post(t, oldTok.Token, svcPwBody(svcPwImage("old"))); w.Code != http.StatusUnauthorized {
		t.Errorf("the old sponsorship's token: %d %s, want 401", w.Code, w.Body.String())
	}
	oldSponsorshipRefused(t, e.svcGovEnv, before.SponsorSince)
	e.tok = e.mintAged(t, e.sponsor2, svcName)
	e.register(t, svcPwImage("two"))

	// A move that names none clears it and ends the new sponsorship's checks.
	if w := e.patch(t, e.sec, svcName, `{"sponsor":"`+svcSponsor+`"}`); w.Code != http.StatusOK {
		t.Fatalf("move naming no prefix: %d %s, want 200", w.Code, w.Body.String())
	}
	if si := e.stored(t, svcName); si.PrewrappedPrefix != "" {
		t.Errorf("prefix after a move naming none %q, want none", si.PrewrappedPrefix)
	}
	if d := e.lastUpdate(t); d["checks_ended"] != float64(1) || d["prewrapped_prefix_from"] != svcPrefix || d["prewrapped_prefix_to"] != "" {
		t.Errorf("service_identity.update data %v, want the prefix cleared and 1 check ended", d)
	}
	e.tok = e.mintAged(t, e.sponsor, svcName)
	svcPwRefused(t, "the new sponsor", e.post(t, e.tok.Token, svcPwBody(svcPwImage("three"))), http.StatusForbidden, "service_image_prefix")
}

// TestPG_ServicePrewrapped_OldWriterSponsorMove: a sponsor move by a server that knows nothing of the prefix ends it, and
// a change held before it is stale.
func TestPG_ServicePrewrapped_OldWriterSponsorMove(t *testing.T) {
	e := newSvcPwEnv(t)
	e.ready(t, svcPrefix)
	e.on(t)
	ch := e.held(t, e.patch(t, e.sec, svcName, svcPwPrefixBody("registry.example.com/other/*")))

	if _, err := e.pool.Exec(context.Background(), `UPDATE service_identities SET sponsor = $2, sponsor_since = clock_timestamp() WHERE name = $1`,
		svcName, svcSponsor2); err != nil {
		t.Fatal(err)
	}
	tok := e.mustMint(t, e.sponsor2, svcName)
	if si := e.stored(t, svcName); si.Sponsor != svcSponsor2 || si.PrewrappedPrefix != "" {
		t.Errorf("stored identity %+v, want sponsor %q with no prefix", si, svcSponsor2)
	}
	var shown types.ServiceIdentity
	w := doSSO(t, e.h.srv, http.MethodGet, "/api/v1/service-identities/"+svcName, e.sec, "")
	if err := json.Unmarshal(w.Body.Bytes(), &shown); err != nil || w.Code != http.StatusOK || shown.PrewrappedPrefix != "" {
		t.Errorf("GET /service-identities/%s: %d %s, want no prewrapped_prefix", svcName, w.Code, w.Body.String())
	}
	var me struct {
		Service struct {
			PrewrappedPrefix string `json:"prewrapped_prefix"`
		} `json:"service"`
	}
	if w := e.as(t, tok.Token, http.MethodGet, "/api/v1/me", ""); w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &me) != nil || me.Service.PrewrappedPrefix != "" {
		t.Errorf("GET /me: %d %s, want no prewrapped_prefix", w.Code, w.Body.String())
	}
	svcPwRefused(t, "the new sponsor's token", e.post(t, tok.Token, svcPwBody(svcPwImage("x"))), http.StatusForbidden, "service_image_prefix")
	if rows := e.denied(t); len(rows) != 1 || rows[0].Data["refusal"] != "no_prefix" {
		t.Errorf("refusal rows %+v, want one no_prefix", rows)
	}
	if w := e.decide(t, e.sec2, ch.ID); w.Code != http.StatusConflict || respReason(w) != reasonGovernanceChangeStale {
		t.Errorf("approve a change held before the move: %d %s, want 409 %s", w.Code, w.Body.String(), reasonGovernanceChangeStale)
	}
}

// TestPG_ServicePrewrapped_SuspendAndRetire: a suspension ends the running checks and keeps the prefix, a resume restores
// registration, and a retirement clears the prefix and ends the checks.
func TestPG_ServicePrewrapped_SuspendAndRetire(t *testing.T) {
	e := newSvcPwEnv(t)
	e.ready(t, svcPrefix)
	e.register(t, svcPwImage("one"))

	if w := e.patch(t, e.sec, svcName, `{"suspended":true}`); w.Code != http.StatusOK {
		t.Fatalf("suspend: %d %s", w.Code, w.Body.String())
	}
	if d := e.lastUpdate(t); d["checks_ended"] != float64(1) {
		t.Errorf("suspend data %v, want 1 check ended", d)
	}
	if si := e.stored(t, svcName); si.PrewrappedPrefix != svcPrefix {
		t.Errorf("prefix while suspended %q, want it kept", si.PrewrappedPrefix)
	}
	if w := e.post(t, e.tok.Token, svcPwBody(svcPwImage("two"))); w.Code != http.StatusUnauthorized {
		t.Errorf("registration while suspended: %d, want 401", w.Code)
	}
	if w := e.patch(t, e.sec, svcName, `{"suspended":false}`); w.Code != http.StatusOK {
		t.Fatalf("resume: %d %s", w.Code, w.Body.String())
	}
	e.register(t, svcPwImage("two"))

	w := doSSO(t, e.h.srv, http.MethodDelete, "/api/v1/service-identities/"+svcName, e.sec, "")
	if w.Code != http.StatusOK {
		t.Fatalf("retire: %d %s", w.Code, w.Body.String())
	}
	if si := e.stored(t, svcName); si.PrewrappedPrefix != "" {
		t.Errorf("prefix after retirement %q, want none", si.PrewrappedPrefix)
	}
	rows := e.audits("service_identity.retire")
	if len(rows) != 1 || dataOf(t, rows[0])["checks_ended"] != float64(1) {
		t.Errorf("service_identity.retire rows %+v, want one ending 1 check", rows)
	}
}

// TestPG_ServicePrewrapped_PrefixValidation: only a namespace prefix is accepted, and a refused value changes nothing.
func TestPG_ServicePrewrapped_PrefixValidation(t *testing.T) {
	e := newSvcPwEnv(t)
	e.ready(t, svcPrefix)
	for _, bad := range []string{
		"registry.example.com/*", "REGISTRY.example.com/team/*", "team/*", "registry.example.com/team", "registry.example.com/team:1/*",
		"registry.example.com/team@sha256:../*", "registry.example.com/../x/*", "*", " registry.example.com/team/*",
		"registry.example.com/" + strings.Repeat("a", 250) + "/*",
	} {
		svcPwRefused(t, "prefix "+bad, e.patch(t, e.sec, svcName, svcPwPrefixBody(bad)), http.StatusUnprocessableEntity, "service_identity_prewrapped_prefix_invalid")
		if si := e.stored(t, svcName); si.PrewrappedPrefix != svcPrefix {
			t.Errorf("prefix after refusing %q is %q, want it unchanged", bad, si.PrewrappedPrefix)
		}
	}
	for _, good := range []string{"registry.example.com:5000/team/*", "docker.io/acme/*", "localhost/x/*", svcPrefix} {
		if w := e.patch(t, e.sec, svcName, svcPwPrefixBody(good)); w.Code != http.StatusOK {
			t.Errorf("prefix %q: %d %s, want 200", good, w.Code, w.Body.String())
		}
	}
}

// TestPG_ServicePrewrapped_GrantHeld: with the switch on, a grant is held for a second security admin, a removal alone
// applies, a removal sent with a sponsor move is held whole, and the admin token applies directly.
func TestPG_ServicePrewrapped_GrantHeld(t *testing.T) {
	e := newSvcPwEnv(t)
	e.mustCreate(t, svcName, svcSponsor)
	e.tok = e.mintAged(t, e.sponsor, svcName)
	e.on(t)

	ch := e.held(t, e.patch(t, e.sec, svcName, svcPwPrefixBody(svcPrefix)))
	if si := e.stored(t, svcName); si.PrewrappedPrefix != "" {
		t.Fatalf("a held grant applied before approval: %q", si.PrewrappedPrefix)
	}
	if w := e.decide(t, e.sec, ch.ID); w.Code != http.StatusForbidden {
		t.Errorf("the proposer approves: %d, want 403", w.Code)
	}
	if w := e.decide(t, e.sec2, ch.ID); w.Code != http.StatusOK {
		t.Fatalf("a second security admin approves: %d %s, want 200", w.Code, w.Body.String())
	}
	if si := e.stored(t, svcName); si.PrewrappedPrefix != svcPrefix {
		t.Errorf("prefix after approval %q, want %q", si.PrewrappedPrefix, svcPrefix)
	}
	if d := e.lastUpdate(t); d["change_id"] != ch.ID.String() || d["prewrapped_prefix_to"] != svcPrefix {
		t.Errorf("service_identity.update data %v, want change_id %s and the prefix granted", d, ch.ID)
	}

	// A removal alone applies directly.
	if w := e.patch(t, e.sec, svcName, svcPwPrefixBody("")); w.Code != http.StatusOK {
		t.Fatalf("removal alone: %d %s, want 200", w.Code, w.Body.String())
	}
	if si := e.stored(t, svcName); si.PrewrappedPrefix != "" {
		t.Errorf("prefix after a removal alone %q, want none", si.PrewrappedPrefix)
	}

	// The admin token applies a grant directly, beside a bypass row.
	if w := do(t, e.h.srv, http.MethodPatch, "/api/v1/service-identities/"+svcName, adminToken, svcPwPrefixBody(svcPrefix)); w.Code != http.StatusOK {
		t.Fatalf("admin-token grant: %d %s, want 200", w.Code, w.Body.String())
	}
	if si := e.stored(t, svcName); si.PrewrappedPrefix != svcPrefix || len(e.audits("governance.change.bypass")) == 0 {
		t.Errorf("admin-token grant left %q with %d bypass rows, want the prefix and a bypass row", si.PrewrappedPrefix, len(e.audits("governance.change.bypass")))
	}

	// A removal sent with a sponsor move is held whole: the identity registers until it is approved.
	ch2 := e.held(t, e.patch(t, e.sec, svcName, svcPwJSON(map[string]any{"prewrapped_prefix": "", "sponsor": svcSponsor2})))
	if si := e.stored(t, svcName); si.PrewrappedPrefix != svcPrefix || si.Sponsor != svcSponsor {
		t.Fatalf("a held removal applied before approval: %+v", si)
	}
	e.register(t, svcPwImage("one"))
	if w := e.decide(t, e.sec2, ch2.ID); w.Code != http.StatusOK {
		t.Fatalf("approve the held removal: %d %s, want 200", w.Code, w.Body.String())
	}
	if si := e.stored(t, svcName); si.PrewrappedPrefix != "" || si.Sponsor != svcSponsor2 {
		t.Errorf("after approval %+v, want no prefix and sponsor %q", si, svcSponsor2)
	}
	if d := e.lastUpdate(t); d["change_id"] != ch2.ID.String() || d["checks_ended"] != float64(1) {
		t.Errorf("service_identity.update data %v, want change_id %s and 1 check ended", d, ch2.ID)
	}

	// A prefix changed after a proposal makes its approval stale.
	ch3 := e.held(t, e.patch(t, e.sec, svcName, svcPwPrefixBody("registry.example.com/other/*")))
	if w := do(t, e.h.srv, http.MethodPatch, "/api/v1/service-identities/"+svcName, adminToken, svcPwPrefixBody(svcPrefix)); w.Code != http.StatusOK {
		t.Fatalf("admin-token grant after a proposal: %d %s, want 200", w.Code, w.Body.String())
	}
	if w := e.decide(t, e.sec2, ch3.ID); w.Code != http.StatusConflict || respReason(w) != reasonGovernanceChangeStale {
		t.Errorf("approve after the prefix changed: %d %s, want 409 %s", w.Code, w.Body.String(), reasonGovernanceChangeStale)
	}
}

// TestPG_ServicePrewrapped_SponsorCannotGrant: the sponsor, signed in as a member, cannot set the prefix.
func TestPG_ServicePrewrapped_SponsorCannotGrant(t *testing.T) {
	e := newSvcPwEnv(t)
	e.ready(t, "")
	if w := e.patch(t, e.sponsor, svcName, svcPwPrefixBody(svcPrefix)); w.Code != http.StatusForbidden {
		t.Errorf("sponsor PATCH: %d %s, want 403", w.Code, w.Body.String())
	}
	if si := e.stored(t, svcName); si.PrewrappedPrefix != "" {
		t.Errorf("prefix after the sponsor's PATCH %q, want none", si.PrewrappedPrefix)
	}
}

// TestPG_ServicePrewrapped_MeShowsPrefix: the identity reads its own grant and its new route from GET /me.
func TestPG_ServicePrewrapped_MeShowsPrefix(t *testing.T) {
	e := newSvcPwEnv(t)
	e.ready(t, svcPrefix)
	var me struct {
		Service struct {
			PrewrappedPrefix string   `json:"prewrapped_prefix"`
			Routes           []string `json:"routes"`
		} `json:"service"`
	}
	w := e.as(t, e.tok.Token, http.MethodGet, "/api/v1/me", "")
	if err := json.Unmarshal(w.Body.Bytes(), &me); err != nil || w.Code != http.StatusOK {
		t.Fatalf("GET /me: %d %s (%v)", w.Code, w.Body.String(), err)
	}
	if me.Service.PrewrappedPrefix != svcPrefix || !slices.Contains(me.Service.Routes, "POST /api/v1/base-images") {
		t.Errorf("service block %+v, want prefix %q and the registration route", me.Service, svcPrefix)
	}
}
