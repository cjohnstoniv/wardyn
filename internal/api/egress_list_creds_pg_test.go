// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/secretmask"
	"github.com/cjohnstoniv/wardyn/internal/secretstore"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// lsFailGetSecrets fails every Get while *fail holds.
type lsFailGetSecrets struct {
	*memSecrets
	fail *bool
}

func (s lsFailGetSecrets) For(owner string) secretstore.Store {
	return lsFailGetSecrets{memSecrets: s.memSecrets.For(owner).(*memSecrets), fail: s.fail}
}

func (s lsFailGetSecrets) Get(ctx context.Context, name string) ([]byte, error) {
	if *s.fail {
		return nil, secretstore.ErrUnavailable
	}
	return s.memSecrets.Get(ctx, name)
}

// lsEchoPutSecrets fails every Put with an error whose text carries the value written, as an upstream store's
// message can.
type lsEchoPutSecrets struct{ *memSecrets }

func (s lsEchoPutSecrets) For(owner string) secretstore.Store {
	return lsEchoPutSecrets{memSecrets: s.memSecrets.For(owner).(*memSecrets)}
}

func (s lsEchoPutSecrets) Put(_ context.Context, name string, v []byte) error {
	return errors.New("vault PUT secret/data/" + name + ": 400: invalid value " + string(v))
}

// A process that never held a retired version's value and cannot read it does not record the version's mask as
// retired, so its next pass reads the value and masks it through the grace.
func TestListSourceCredRetiredMaskRetriedAfterFailedRead(t *testing.T) {
	e := newLSADOEnv(t, false)
	ctx := context.Background()
	a := e.stage(e.alice, lsTokenA)
	e.putSource(a, lsUnit(e.unit.ID))
	if w := e.activate(e.stage(e.alice, lsTokenB)); w.Code != http.StatusOK {
		t.Fatalf("activate = %d %s", w.Code, w.Body)
	}
	fail := true
	reg := secretmask.NewRegistry()
	restarted := e.otherServer(func(c *Config) {
		c.MaskRegistry = reg
		c.Secrets = secretstore.Audited(lsFailGetSecrets{memSecrets: e.mem, fail: &fail}, e.reads)
	})
	masked := func(v string) bool {
		return !strings.Contains(string(reg.JSONVariantMasker(uuid.Nil).Mask([]byte("x "+v+" y"))), v)
	}
	if err := restarted.MaskListSourceCredentials(ctx); err != nil {
		t.Fatal(err)
	}
	name := types.EgressListCredentialSecretName(a)
	if masked(lsTokenA) {
		t.Fatal("A is masked although its read failed")
	}
	if restarted.listCreds.evictedName(name) {
		t.Fatal("A's mask is recorded as retired although its value was never loaded")
	}
	fail = false
	if err := restarted.MaskListSourceCredentials(ctx); err != nil {
		t.Fatal(err)
	}
	if !masked(lsTokenA) || !masked(lsTokenB) {
		t.Fatalf("after the store recovered: A masked %v, B masked %v; want both", masked(lsTokenA), masked(lsTokenB))
	}
	if !restarted.listCreds.evictedName(name) {
		t.Fatal("A's mask is not retired once its value was loaded")
	}
}

// A stage whose secret write fails logs the step and the error's kind, never the store's error text, which here
// carries the token.
func TestListSourceCredStagePutErrorNotLogged(t *testing.T) {
	var logs lockedBuffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	e := newLSADOEnv(t, false)
	srv := e.otherServer(func(c *Config) { c.Secrets = secretstore.Audited(lsEchoPutSecrets{memSecrets: e.mem}, e.reads) })
	w := doSSO(t, srv, http.MethodPost, lsPath+"/credentials", e.alice, lsStageBody(lsTokenA, "allow.txt"))
	lsWantReason(t, "secret write", w, http.StatusServiceUnavailable, reasonAuditUnavailable)
	out := logs.String()
	if !strings.Contains(out, "a list source credential could not be stored") || !strings.Contains(out, "class=other") {
		t.Fatalf("the failed write is not logged with its class:\n%s", out)
	}
	if strings.Contains(out, lsTokenA) {
		t.Errorf("a log line carries the token:\n%s", out)
	}
}

// lsReadAudit counts the secret.read rows by outcome, and by outcome and purpose.
type lsReadAudit struct {
	mu    sync.Mutex
	reads map[string]int
}

func (r *lsReadAudit) Record(_ context.Context, ev types.AuditEvent) error {
	if ev.Action == "secret.read" {
		var d map[string]any
		_ = json.Unmarshal(ev.Data, &d)
		r.mu.Lock()
		r.reads[ev.Outcome]++
		r.reads[ev.Outcome+"/"+fmt.Sprint(d["purpose"])]++
		r.reads[ev.Outcome+" of "+ev.Target]++
		r.mu.Unlock()
	}
	return nil
}

func (r *lsReadAudit) count(outcome string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.reads[outcome]
}

// Mask passes whose read of a version fails write one failure secret.read row for the run of failures, not one per
// pass; the pass that reads it writes its success row, and a version already masked is not read again.
func TestListSourceCredMaskReadFailureRecordedOnce(t *testing.T) {
	e := newLSADOEnv(t, false)
	ctx := context.Background()
	id := e.stage(e.alice, lsTokenA)
	name := types.EgressListCredentialSecretName(id)
	e.putSource(id, lsUnit(e.unit.ID))
	fail := true
	rec := &lsReadAudit{reads: map[string]int{}}
	restarted := e.otherServer(func(c *Config) {
		c.MaskRegistry = secretmask.NewRegistry()
		c.Audit = rec
		c.Secrets = secretstore.Audited(lsFailGetSecrets{memSecrets: e.mem, fail: &fail}, rec)
	})
	for range 2 {
		if err := restarted.MaskListSourceCredentials(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if f, s := rec.count("failure"), rec.count("success"); f != 1 || s != 0 {
		t.Fatalf("two failing passes wrote %d failure and %d success secret.read rows, want 1 and 0", f, s)
	}
	if n := rec.count("failure of " + name); n != 1 {
		t.Fatalf("the failure row names the version %d times, want once: a store that fails before it notes the row still names it", n)
	}
	fail = false
	for range 2 {
		if err := restarted.MaskListSourceCredentials(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if f, s := rec.count("failure"), rec.count("success"); f != 1 || s != 1 {
		t.Fatalf("after the store recovered: %d failure and %d success secret.read rows, want 1 and 1", f, s)
	}
	if n := rec.count("success of " + name); n != 1 {
		t.Fatalf("the success row names the version %d times, want once", n)
	}
}

// A version whose secret holds no token is a failed mask read: the background pass records it once per run on a
// replica, not at every pass, and masks the version at the first pass that finds its token again.
func TestListSourceCredNoTokenSecretRecordedOnce(t *testing.T) {
	e := newLSADOEnv(t, false)
	ctx := context.Background()
	id := e.stage(e.alice, lsTokenA)
	name := types.EgressListCredentialSecretName(id)
	good, err := e.mem.Get(ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.mem.Put(ctx, name, []byte("not a credential")); err != nil {
		t.Fatal(err)
	}
	rec := &lsReadAudit{reads: map[string]int{}}
	reg := secretmask.NewRegistry()
	restarted := e.otherServer(func(c *Config) {
		c.MaskRegistry = reg
		c.Audit = rec
		c.Secrets = secretstore.Audited(e.mem, rec)
	})
	for range 3 {
		if err := restarted.MaskListSourceCredentials(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if f, s := rec.count("failure of "+name), rec.count("success of "+name); f != 1 || s != 0 {
		t.Fatalf("three passes over a secret with no token wrote %d failure and %d success secret.read rows, want 1 and 0", f, s)
	}
	if err := e.mem.Put(ctx, name, good); err != nil {
		t.Fatal(err)
	}
	if err := restarted.MaskListSourceCredentials(ctx); err != nil {
		t.Fatal(err)
	}
	if f, s := rec.count("failure of "+name), rec.count("success of "+name); f != 1 || s != 1 {
		t.Fatalf("the pass that found the token again: %d failure and %d success rows in all, want 1 and 1", f, s)
	}
	if strings.Contains(string(reg.JSONVariantMasker(uuid.Nil).Mask([]byte(lsTokenA))), lsTokenA) {
		t.Fatal("the version is not masked once its secret holds a token again")
	}
}

// The verification read sends the token with its mask already held. A stage refused at that read drops the mask at
// once, since no version names the token, so the refused text masks nothing on this replica afterwards.
func TestListSourceCredMaskedBeforeVerifyRead(t *testing.T) {
	e := newLSADOEnv(t, false)
	var atRead []bool
	e.ado.hook(func() { atRead = append(atRead, e.masked(lsTokenA)) })
	e.ado.mu.Lock()
	e.ado.deny = lsBasic(lsTokenA)
	e.ado.mu.Unlock()
	lsWantReason(t, "verification read refused", e.call(e.alice, http.MethodPost, lsPath+"/credentials", lsStageBody(lsTokenA, "allow.txt")),
		http.StatusUnprocessableEntity, reasonListSourceFetchFailed)
	if len(atRead) != 1 || !atRead[0] {
		t.Fatalf("masked when the verification read sent the token = %v, want [true]", atRead)
	}
	if e.masked(lsTokenA) {
		t.Fatal("a refused token is still masked after the refusal, though no version names it")
	}
}

// A staged token is masked in each form it is sent or stored in: the token, its encoded credential and the Basic
// header. A replica that masks the version later masks the same forms.
func TestListSourceCredEncodedFormsMasked(t *testing.T) {
	e := newLSADOEnv(t, false)
	ctx := context.Background()
	e.stage(e.alice, lsTokenA)
	forms := []string{lsTokenA, base64.StdEncoding.EncodeToString([]byte(":" + lsTokenA)), lsBasic(lsTokenA)}
	for _, v := range forms {
		if !e.masked(v) {
			t.Errorf("after the stage %q is not masked", v)
		}
	}
	reg := secretmask.NewRegistry()
	restarted := e.otherServer(func(c *Config) { c.MaskRegistry = reg })
	if err := restarted.MaskListSourceCredentials(ctx); err != nil {
		t.Fatal(err)
	}
	m := reg.JSONVariantMasker(uuid.Nil)
	for _, v := range forms {
		if strings.Contains(string(m.Mask([]byte("x "+v+" y"))), v) {
			t.Errorf("a replica that masked the version later does not mask %q", v)
		}
	}
}

// A rotation handled by a replica that never loaded the old token does not record that token's mask as retired
// there, so that replica's next mask pass loads it and keeps it masked through the grace, beside the new one.
func TestListSourceCredRotationOnAReplicaThatNeverHeldTheOldToken(t *testing.T) {
	e := newLSADOEnv(t, false)
	ctx := context.Background()
	a := e.stage(e.alice, lsTokenA)
	e.putSource(a, lsUnit(e.unit.ID))
	b := e.stage(e.alice, lsTokenB)
	reg := secretmask.NewRegistry()
	other := e.otherServer(func(c *Config) { c.MaskRegistry = reg })
	if w := doSSO(t, other, http.MethodPut, lsPath+"/credential", e.alice, `{"credential_id":"`+b.String()+`"}`); w.Code != http.StatusOK {
		t.Fatalf("activate on the other replica = %d %s", w.Code, w.Body)
	}
	name := types.EgressListCredentialSecretName(a)
	if other.listCreds.evictedName(name) {
		t.Fatal("the old token's mask is recorded as retired on a replica that never loaded it")
	}
	if err := other.MaskListSourceCredentials(ctx); err != nil {
		t.Fatal(err)
	}
	m := reg.JSONVariantMasker(uuid.Nil)
	for _, v := range []string{lsTokenA, lsTokenB} {
		if strings.Contains(string(m.Mask([]byte("x "+v+" y"))), v) {
			t.Errorf("after the next mask pass the other replica does not mask %s", v)
		}
	}
	if !other.listCreds.evictedName(name) {
		t.Fatal("the old token's mask is not retired once the pass loaded it")
	}
}

// Only the background mask pass bounds its failed reads. A read a caller asks for, a source write's fetch with its
// token, writes a failure secret.read row each time it fails.
func TestListSourceCredCallerReadFailuresEachRecorded(t *testing.T) {
	e := newLSADOEnv(t, false)
	a := e.stage(e.alice, lsTokenA)
	e.putSource(a, lsUnit(e.unit.ID))
	fail := true
	rec := &lsReadAudit{reads: map[string]int{}}
	srv := e.otherServer(func(c *Config) {
		c.Audit = rec
		c.Secrets = secretstore.Audited(lsFailGetSecrets{memSecrets: e.mem, fail: &fail}, rec)
	})
	for range 2 {
		if w := doSSO(t, srv, http.MethodPut, lsPath, e.alice, lsADOBody(a, lsUnit(e.unit.ID))); w.Code == http.StatusOK {
			t.Fatalf("a source write whose token cannot be read = 200 %s", w.Body)
		}
	}
	if n := rec.count("failure/" + string(secretstore.PurposeEgressListRefresh)); n != 2 {
		t.Fatalf("two failed fetch reads wrote %d failure secret.read rows, want 2", n)
	}
}

// lsEchoReadSecrets fails every Get and Delete with an error whose text carries the stored value, as an upstream
// store's message can.
type lsEchoReadSecrets struct{ *memSecrets }

func (s lsEchoReadSecrets) For(owner string) secretstore.Store {
	return lsEchoReadSecrets{memSecrets: s.memSecrets.For(owner).(*memSecrets)}
}

func (s lsEchoReadSecrets) Get(ctx context.Context, name string) ([]byte, error) {
	v, _ := s.memSecrets.Get(ctx, name)
	return nil, fmt.Errorf("vault GET secret/data/%s: 500: %s: %w", name, v, secretstore.ErrUnavailable)
}

func (s lsEchoReadSecrets) Delete(ctx context.Context, name string) error {
	v, _ := s.memSecrets.Get(ctx, name)
	return fmt.Errorf("vault DELETE secret/data/%s: 500: %s", name, v)
}

// The sweep's failed mask read and failed delete log their step and the error's kind, never the store's text,
// which here carries the tokens.
func TestListSourceCredSweepStoreErrorsNotLogged(t *testing.T) {
	var logs lockedBuffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	e := newLSADOEnv(t, false)
	ctx := context.Background()
	a := e.stage(e.alice, lsTokenA)
	e.putSource(a, lsUnit(e.unit.ID))
	if w := e.activate(e.stage(e.alice, lsTokenB)); w.Code != http.StatusOK {
		t.Fatalf("activate = %d %s", w.Code, w.Body)
	}
	e.lsBackdate(a)
	other := e.otherServer(func(c *Config) {
		c.MaskRegistry = secretmask.NewRegistry()
		c.Secrets = secretstore.Audited(lsEchoReadSecrets{memSecrets: e.mem}, e.reads)
	})
	if err := other.reconcileListSourceCredentials(ctx); err != nil {
		t.Fatal(err)
	}
	out := logs.String()
	for _, want := range []string{"could not be read to mask it", "could not be deleted", "class=unavailable", "class=other"} {
		if !strings.Contains(out, want) {
			t.Errorf("the log has no %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "listsrc-marker-token") {
		t.Errorf("a log line carries a token:\n%s", out)
	}
	if e.secretDeleted(a) {
		t.Fatal("a failed delete was recorded as done")
	}
}

// lsNoPendingPG answers that no change is pending, as the sweep's read does when a change is proposed after it.
type lsNoPendingPG struct{ PG store.PG }

func (p lsNoPendingPG) ListGovernanceChanges(ctx context.Context, state string) ([]types.GovernanceChange, error) {
	if state == types.GovernanceChangePending {
		return nil, nil
	}
	return p.PG.ListGovernanceChanges(ctx, state)
}

// The sweep's read of the pending changes misses one that names an aged staged version. Its retirement checks the
// pending changes again itself and leaves the version staged.
func TestListSourceCredSweepRetireRechecksPendingChanges(t *testing.T) {
	e := newLSADOEnv(t, true)
	ctx := context.Background()
	held := e.stage(e.alice, lsTokenA)
	e.pending(e.call(e.alice, http.MethodPut, lsPath, lsADOBody(held, lsUnit(e.unit.ID))))
	for _, sql := range []string{
		`ALTER TABLE egress_list_credentials DISABLE TRIGGER USER`,
		`UPDATE egress_list_credentials SET created_at = now() - interval '2 hours' WHERE id = $1`,
		`ALTER TABLE egress_list_credentials ENABLE TRIGGER USER`,
	} {
		var args []any
		if strings.Contains(sql, "$1") {
			args = append(args, held)
		}
		if _, err := e.pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	blind := e.otherServer(func(c *Config) { c.Store = overPG(lsNoPendingPG{e.pg}) })
	if err := blind.reconcileListSourceCredentials(ctx); err != nil {
		t.Fatal(err)
	}
	if got := e.cred(held).State; got != types.ListCredentialStaged {
		t.Fatalf("a version a pending change names, missed by the sweep's read, is %q after the sweep; want staged", got)
	}
}

// A source write's fetch and a scheduled refresh whose read of the token fails answer and log the failure's class,
// never the store's text, which here carries the token.
func TestListSourceCredFetchReadErrorNotEchoed(t *testing.T) {
	var logs lockedBuffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	e := newLSADOEnv(t, false)
	a := e.stage(e.alice, lsTokenA)
	src := e.putSource(a, lsUnit(e.unit.ID))
	srv := e.otherServer(func(c *Config) { c.Secrets = secretstore.Audited(lsEchoReadSecrets{memSecrets: e.mem}, e.reads) })
	w := doSSO(t, srv, http.MethodPut, lsPath, e.alice, lsADOBody(a, lsUnit(e.unit.ID)))
	if w.Code == http.StatusOK {
		t.Fatalf("a source write whose token cannot be read = 200 %s", w.Body)
	}
	if strings.Contains(w.Body.String(), lsTokenA) {
		t.Errorf("the answer carries the token: %s", w.Body)
	}
	// The scheduled refresh's error is what the daemon's refresher logs each tick.
	ctx := context.Background()
	if _, err := e.pool.Exec(ctx, `UPDATE egress_list_sources SET last_attempt_at = now() - interval '48 hours' WHERE name = $1`, src.Name); err != nil {
		t.Fatal(err)
	}
	_, err := srv.RefreshListSources(ctx)
	if err == nil {
		t.Fatal("a refresh whose token cannot be read returned no error")
	}
	slog.WarnContext(ctx, "wardynd: list source refresh pass error", slog.Any("err", err))
	if strings.Contains(err.Error(), lsTokenA) {
		t.Errorf("the refresh's error carries the token: %v", err)
	}
	if !errors.Is(err, secretstore.ErrUnavailable) {
		t.Errorf("the refresh's error lost its class: %v", err)
	}
	out := logs.String()
	if !strings.Contains(out, "list source refresh pass error") || !strings.Contains(out, "(unavailable)") {
		t.Errorf("the refresh's error is not logged with its class:\n%s", out)
	}
	if strings.Contains(out, lsTokenA) {
		t.Errorf("a log line carries the token:\n%s", out)
	}
}

// lsGateGetSecrets holds the first Get of one name until release closes, after closing entered.
type lsGateGetSecrets struct {
	*memSecrets
	gate *lsGetGate
}

type lsGetGate struct {
	name             string
	taken            atomic.Bool
	entered, release chan struct{}
}

func (s lsGateGetSecrets) For(owner string) secretstore.Store {
	return lsGateGetSecrets{memSecrets: s.memSecrets.For(owner).(*memSecrets), gate: s.gate}
}

func (s lsGateGetSecrets) Get(ctx context.Context, name string) ([]byte, error) {
	if name == s.gate.name && s.gate.taken.CompareAndSwap(false, true) {
		close(s.gate.entered)
		<-s.gate.release
	}
	return s.memSecrets.Get(ctx, name)
}

// A fetch that read a version while it was live registers its mask only after a mask pass here retired that
// version and retired its mask. The late registration ends with that retirement's grace; it does not stay current
// while every later pass skips the name as already retired.
func TestListSourceCredLateFetchMaskEndsWithTheEviction(t *testing.T) {
	e := newLSADOEnv(t, false)
	ctx := context.Background()
	a := e.stage(e.alice, lsTokenA)
	src := e.putSource(a, lsUnit(e.unit.ID))
	name := types.EgressListCredentialSecretName(a)
	gate := &lsGetGate{name: name, entered: make(chan struct{}), release: make(chan struct{})}
	reg := secretmask.NewRegistry()
	other := e.otherServer(func(c *Config) {
		c.MaskRegistry = reg
		c.Secrets = secretstore.Audited(lsGateGetSecrets{memSecrets: e.mem, gate: gate}, e.reads)
	})
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = other.refreshListSource(ctx, src) // its outcome is not under test; only the mask it leaves
	}()
	<-gate.entered
	if w := e.activate(e.stage(e.alice, lsTokenB)); w.Code != http.StatusOK {
		close(gate.release)
		<-done
		t.Fatalf("activate = %d %s", w.Code, w.Body)
	}
	if err := other.MaskListSourceCredentials(ctx); err != nil {
		close(gate.release)
		<-done
		t.Fatal(err)
	}
	if !other.listCreds.evictedName(name) {
		close(gate.release)
		<-done
		t.Fatal("the pass did not retire the retired version's mask")
	}
	close(gate.release)
	<-done
	masked := func(v string) bool {
		return !strings.Contains(string(reg.JSONVariantMasker(uuid.Nil).Mask([]byte("x "+v+" y"))), v)
	}
	if !masked(lsTokenA) {
		t.Fatal("the retired token is not masked inside its grace")
	}
	if err := other.MaskListSourceCredentials(ctx); err != nil {
		t.Fatal(err)
	}
	reg.SweepGlobals(other.cfg.Now().Add(time.Hour))
	if masked(lsTokenA) {
		t.Fatal("the late fetch's registration outlived the eviction: the retired token is still masked past its grace")
	}
	if !masked(lsTokenB) {
		t.Fatal("the active token is not masked")
	}
}

// lsGateFailSecrets is lsFailGetSecrets whose first Get of the armed gate's name waits for the gate's release.
type lsGateFailSecrets struct {
	lsFailGetSecrets
	gate *atomic.Pointer[lsGetGate]
}

func (s lsGateFailSecrets) For(owner string) secretstore.Store {
	return lsGateFailSecrets{lsFailGetSecrets: s.lsFailGetSecrets.For(owner).(lsFailGetSecrets), gate: s.gate}
}

func (s lsGateFailSecrets) Get(ctx context.Context, name string) ([]byte, error) {
	if g := s.gate.Load(); g != nil && name == g.name && g.taken.CompareAndSwap(false, true) {
		close(g.entered)
		<-g.release
	}
	return s.lsFailGetSecrets.Get(ctx, name)
}

// The leader runs the mask pass and the reconcile at once. While one pass reads a version, the other skips it, so
// the run of failures and the recovery after it are each one secret.read row, not one per pass.
func TestListSourceCredOverlappingMaskPassesRecordOnce(t *testing.T) {
	e := newLSADOEnv(t, false)
	ctx := context.Background()
	id := e.stage(e.alice, lsTokenA)
	name := types.EgressListCredentialSecretName(id)
	e.putSource(id, lsUnit(e.unit.ID))
	fail := true
	rec := &lsReadAudit{reads: map[string]int{}}
	var gate atomic.Pointer[lsGetGate]
	reg := secretmask.NewRegistry()
	srv := e.otherServer(func(c *Config) {
		c.MaskRegistry = reg
		c.Audit = rec
		c.Secrets = secretstore.Audited(lsGateFailSecrets{lsFailGetSecrets: lsFailGetSecrets{memSecrets: e.mem, fail: &fail}, gate: &gate}, rec)
	})
	overlap := func() {
		t.Helper()
		g := &lsGetGate{name: name, entered: make(chan struct{}), release: make(chan struct{})}
		gate.Store(g)
		done := make(chan error, 1)
		go func() { done <- srv.MaskListSourceCredentials(ctx) }()
		<-g.entered // the mask pass is reading the version
		err := srv.reconcileListSourceCredentials(ctx)
		close(g.release)
		if aerr := <-done; aerr != nil {
			t.Fatal(aerr)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	overlap()
	if f, s := rec.count("failure of "+name), rec.count("success of "+name); f != 1 || s != 0 {
		t.Fatalf("two overlapping failing passes wrote %d failure and %d success secret.read rows, want 1 and 0", f, s)
	}
	fail = false
	overlap()
	if f, s := rec.count("failure of "+name), rec.count("success of "+name); f != 1 || s != 1 {
		t.Fatalf("two overlapping passes after the store recovered: %d failure and %d success rows in all, want 1 and 1", f, s)
	}
	if strings.Contains(string(reg.JSONVariantMasker(uuid.Nil).Mask([]byte("x "+lsTokenA+" y"))), lsTokenA) {
		t.Fatal("the version is not masked after the store recovered")
	}
}

// A replica that masked a version and missed every pass from its retirement to its secret's deletion no longer
// finds it in the pass's read. Its mask is retired with the grace, not kept current for the life of the process.
func TestListSourceCredMaskOfAVersionGoneUnseenIsRetired(t *testing.T) {
	e := newLSADOEnv(t, false)
	ctx := context.Background()
	a := e.stage(e.alice, lsTokenA)
	e.putSource(a, lsUnit(e.unit.ID))
	name := types.EgressListCredentialSecretName(a)
	reg := secretmask.NewRegistry()
	other := e.otherServer(func(c *Config) { c.MaskRegistry = reg })
	if err := other.MaskListSourceCredentials(ctx); err != nil {
		t.Fatal(err)
	}
	if !other.listCredMasked(name) {
		t.Fatal("the other replica did not mask the live version")
	}
	if w := e.activate(e.stage(e.alice, lsTokenB)); w.Code != http.StatusOK {
		t.Fatalf("activate = %d %s", w.Code, w.Body)
	}
	e.lsBackdate(a)
	if err := e.srv.reconcileListSourceCredentials(ctx); err != nil {
		t.Fatal(err)
	}
	if !e.secretDeleted(a) {
		t.Fatal("the retired version's secret was not deleted")
	}
	if err := other.MaskListSourceCredentials(ctx); err != nil {
		t.Fatal(err)
	}
	if other.listCredMasked(name) || !other.listCreds.evictedName(name) {
		t.Fatalf("a version the pass no longer reads: masked %v, retired %v; want its mask retired", other.listCredMasked(name), other.listCreds.evictedName(name))
	}
	masked := func(v string) bool {
		return !strings.Contains(string(reg.JSONVariantMasker(uuid.Nil).Mask([]byte("x "+v+" y"))), v)
	}
	if !masked(lsTokenA) {
		t.Fatal("the retired token is not masked inside its grace")
	}
	reg.SweepGlobals(other.cfg.Now().Add(RunSecretGrace + time.Minute))
	if masked(lsTokenA) {
		t.Fatal("the retired token is still masked past its grace: its mask stayed current")
	}
	if !masked(lsTokenB) {
		t.Fatal("the active token is not masked")
	}
}

// A pass that found a version unmasked can reach its read after another pass read it, recorded the recovery and
// masked it. Its claim then finds the name masked and reads nothing, so the recovery is one secret.read row.
func TestListSourceCredLateClaimAfterAnotherPassMaskedReadsNothing(t *testing.T) {
	e := newLSADOEnv(t, false)
	ctx := context.Background()
	id := e.stage(e.alice, lsTokenA)
	name := types.EgressListCredentialSecretName(id)
	e.putSource(id, lsUnit(e.unit.ID))
	fail := true
	rec := &lsReadAudit{reads: map[string]int{}}
	srv := e.otherServer(func(c *Config) {
		c.MaskRegistry = secretmask.NewRegistry()
		c.Audit = rec
		c.Secrets = secretstore.Audited(lsFailGetSecrets{memSecrets: e.mem, fail: &fail}, rec)
	})
	if err := srv.MaskListSourceCredentials(ctx); err != nil {
		t.Fatal(err)
	}
	late := e.cred(id) // what the late pass read while the name was unmasked
	fail = false
	if err := srv.MaskListSourceCredentials(ctx); err != nil { // the other pass reads, records and masks
		t.Fatal(err)
	}
	if !srv.remaskListCred(ctx, srv.cfg.Secrets.For(""), late) {
		t.Fatal("the late pass reports a name another pass masked as not masked")
	}
	if f, s := rec.count("failure of "+name), rec.count("success of "+name); f != 1 || s != 1 {
		t.Fatalf("a late claim after the recovery: %d failure and %d success rows in all, want 1 and 1", f, s)
	}
}

// A pass that found a retired version unmasked inside its grace can reach its read after another pass read it,
// recorded the read and retired its mask. Its claim then finds the mask retired and reads nothing, so the read is
// one secret.read row and the value stays masked through the grace.
func TestListSourceCredLateClaimAfterAnotherPassRetiredReadsNothing(t *testing.T) {
	e := newLSADOEnv(t, false)
	ctx := context.Background()
	a := e.stage(e.alice, lsTokenA)
	name := types.EgressListCredentialSecretName(a)
	e.putSource(a, lsUnit(e.unit.ID))
	if w := e.activate(e.stage(e.alice, lsTokenB)); w.Code != http.StatusOK {
		t.Fatalf("activate = %d %s", w.Code, w.Body)
	}
	late := e.cred(a) // what the late pass read: retired, inside its grace, unmasked here
	if late.State != types.ListCredentialRetired {
		t.Fatalf("A is %s after B's activation, want retired", late.State)
	}
	rec := &lsReadAudit{reads: map[string]int{}}
	reg := secretmask.NewRegistry()
	srv := e.otherServer(func(c *Config) {
		c.MaskRegistry = reg
		c.Audit = rec
		c.Secrets = secretstore.Audited(e.mem, rec)
	})
	if err := srv.MaskListSourceCredentials(ctx); err != nil { // the other pass reads, records, masks and retires A
		t.Fatal(err)
	}
	if !srv.listCreds.evictedName(name) {
		t.Fatal("the pass did not retire A's mask")
	}
	if srv.remaskListCred(ctx, srv.cfg.Secrets.For(""), late) {
		t.Fatal("the late pass reports a name another pass retired as masked")
	}
	if s := rec.count("success of " + name); s != 1 {
		t.Fatalf("a late claim after another pass retired the name: %d success rows, want 1", s)
	}
	if strings.Contains(string(reg.JSONVariantMasker(uuid.Nil).Mask([]byte("x "+lsTokenA+" y"))), lsTokenA) {
		t.Fatal("the retired token is not masked inside its grace")
	}
}

// A stored token too short to mask is a failed mask read, as a stage refuses it: it writes a failure row, the
// name is not noted masked, and the pass that finds a usable token again masks that token.
func TestListSourceCredUnmaskableStoredTokenIsAFailedRead(t *testing.T) {
	e := newLSADOEnv(t, false)
	ctx := context.Background()
	id := e.stage(e.alice, lsTokenA)
	name := types.EgressListCredentialSecretName(id)
	good, err := e.mem.Get(ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.mem.Put(ctx, name, []byte(`{"v":1,"token":"short"}`)); err != nil {
		t.Fatal(err)
	}
	rec := &lsReadAudit{reads: map[string]int{}}
	reg := secretmask.NewRegistry()
	restarted := e.otherServer(func(c *Config) {
		c.MaskRegistry = reg
		c.Audit = rec
		c.Secrets = secretstore.Audited(e.mem, rec)
	})
	if err := restarted.MaskListSourceCredentials(ctx); err != nil {
		t.Fatal(err)
	}
	if f, s := rec.count("failure of "+name), rec.count("success of "+name); f != 1 || s != 0 {
		t.Fatalf("a pass over a token too short to mask wrote %d failure and %d success rows, want 1 and 0", f, s)
	}
	if restarted.listCredMasked(name) {
		t.Fatal("a token too short to mask is noted masked")
	}
	if err := e.mem.Put(ctx, name, good); err != nil {
		t.Fatal(err)
	}
	if err := restarted.MaskListSourceCredentials(ctx); err != nil {
		t.Fatal(err)
	}
	if s := rec.count("success of " + name); s != 1 {
		t.Fatalf("the pass that found a usable token wrote %d success rows, want 1", s)
	}
	if strings.Contains(string(reg.JSONVariantMasker(uuid.Nil).Mask([]byte("x "+lsTokenA+" y"))), lsTokenA) {
		t.Fatal("the repaired token is not masked")
	}
}

// A version's stored name is the row's own text. The mask pass's secret.read row names it with its non-printing
// characters replaced, as every other secret.read row does (secretstore.AuditText).
func TestListSourceCredMaskReadTargetIsAuditText(t *testing.T) {
	e := newLSADOEnv(t, false)
	ctx := context.Background()
	e.putSource(e.stage(e.alice, lsTokenA), lsUnit(e.unit.ID))
	id := uuid.New()
	name := "wardyn-harness-egresslist-ctl\x1b[31m" + id.String() + "-oauth"
	// Planted with its own name: InsertEgressListCredentialQ composes every name from the id.
	if _, err := e.pool.Exec(ctx, `INSERT INTO egress_list_credentials (id, source_name, provider_row, base, project,
		repository, ref, path, secret_name, expires_on, state, created_by, put_deadline)
		VALUES ($1, 'corp-allow', $2, $3, 'proj', 'app', 'main', 'allow.txt', $4, $5, 'writing', 'seed', $6)`,
		id, ownPATRowID, adoOwnPATAPIBase+"/contoso", name, time.Now().UTC().AddDate(0, 1, 0).Truncate(24*time.Hour),
		time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	e.mem.m[name] = []byte(`{"v":1,"token":"` + lsTokenB + `"}`)
	rec := &lsReadAudit{reads: map[string]int{}}
	restarted := e.otherServer(func(c *Config) {
		c.MaskRegistry = secretmask.NewRegistry()
		c.Audit = rec
		c.Secrets = secretstore.Audited(e.mem, rec)
	})
	if err := restarted.MaskListSourceCredentials(ctx); err != nil {
		t.Fatal(err)
	}
	if n := rec.count("success of " + secretstore.AuditText(name)); n != 1 || rec.count("success of "+name) != 0 {
		t.Fatalf("the mask read's row targets %q %d times and the raw name %d times; want the filtered name once",
			secretstore.AuditText(name), n, rec.count("success of "+name))
	}
}

// lsPassOrderPG runs afterRead once, right after the next credential read a pass makes, and beforeWrite before
// every governance write while it is set, so a test can put a stage between a pass's snapshot and its read, or a
// pass between a stage's note and its commit.
type lsPassOrderPG struct {
	PG                     store.PG
	afterRead, beforeWrite *func()
}

func (p lsPassOrderPG) DryRunGovernance(ctx context.Context, fn func(store.Querier) error) error {
	err := p.PG.DryRunGovernance(ctx, fn)
	if f := *p.afterRead; f != nil {
		*p.afterRead = nil
		f()
	}
	return err
}

func (p lsPassOrderPG) WriteGovernance(ctx context.Context, fn func(store.Querier) error) error {
	if f := *p.beforeWrite; f != nil {
		f()
	}
	return p.PG.WriteGovernance(ctx, fn)
}

// A version staged after a pass read the versions, and noted masked before the pass goes on, is not in the pass's
// snapshot, which it took before the read. The pass leaves its mask current.
func TestListSourceCredStagedDuringAPassKeepsItsMask(t *testing.T) {
	e := newLSADOEnv(t, false)
	ctx := context.Background()
	var staged uuid.UUID
	afterRead, beforeWrite := func() { staged = e.stage(e.alice, lsTokenA) }, (func())(nil)
	e.srv.cfg.Store = overPG(lsPassOrderPG{PG: e.served, afterRead: &afterRead, beforeWrite: &beforeWrite})
	if err := e.srv.MaskListSourceCredentials(ctx); err != nil {
		t.Fatal(err)
	}
	if staged == uuid.Nil {
		t.Fatal("the stage did not run between the pass's read and the rest of the pass")
	}
	name := types.EgressListCredentialSecretName(staged)
	if !e.srv.listCredMasked(name) || e.srv.listCreds.evictedName(name) {
		t.Fatalf("a version staged during a pass: masked %v, retired %v; want its mask current", e.srv.listCredMasked(name), e.srv.listCreds.evictedName(name))
	}
}

// A stage notes its version masked only after the version's row commits. A pass that runs before any write of the
// stage therefore never holds the name in its snapshot without the row in its read, and leaves the mask current.
func TestListSourceCredPassDuringAStageKeepsItsMask(t *testing.T) {
	e := newLSADOEnv(t, false)
	ctx := context.Background()
	afterRead := (func())(nil)
	passes := 0
	beforeWrite := func() {
		passes++
		if err := e.srv.MaskListSourceCredentials(ctx); err != nil {
			t.Error(err)
		}
	}
	e.srv.cfg.Store = overPG(lsPassOrderPG{PG: e.served, afterRead: &afterRead, beforeWrite: &beforeWrite})
	id := e.stage(e.alice, lsTokenA)
	beforeWrite = nil
	if passes == 0 {
		t.Fatal("no pass ran inside the stage")
	}
	name := types.EgressListCredentialSecretName(id)
	if !e.srv.listCredMasked(name) || e.srv.listCreds.evictedName(name) {
		t.Fatalf("a version staged while passes ran: masked %v, retired %v; want its mask current", e.srv.listCredMasked(name), e.srv.listCreds.evictedName(name))
	}
}

// lsNoChangesStore is the PG store whose pending-change list cannot be read.
type lsNoChangesStore struct{ PG store.PG }

func (lsNoChangesStore) ListGovernanceChanges(context.Context, string) ([]types.GovernanceChange, error) {
	return nil, errors.New("pending changes unreadable")
}

// The mask-only pass registers a live version's value without reading the pending changes, so a replica whose
// change list cannot be read still masks it.
func TestListSourceCredMaskPassNeedsNoPendingChanges(t *testing.T) {
	e := newLSADOEnv(t, false)
	ctx := context.Background()
	id := e.stage(e.alice, lsTokenA)
	name := types.EgressListCredentialSecretName(id)
	e.putSource(id, lsUnit(e.unit.ID))
	reg := secretmask.NewRegistry()
	restarted := e.otherServer(func(c *Config) {
		c.MaskRegistry = reg
		c.Store = overPG(lsNoChangesStore{PG: c.Store.(store.PG)})
	})
	if err := restarted.MaskListSourceCredentials(ctx); err != nil {
		t.Fatalf("mask pass with unreadable pending changes: %v", err)
	}
	if !restarted.listCredMasked(name) {
		t.Fatal("the active version was not masked on the replica")
	}
}
