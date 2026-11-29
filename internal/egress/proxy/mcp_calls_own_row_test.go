// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// scriptCP is a control plane a test scripts. A new raise (one with no rejoin_id) is a prompt a person would
// see: it is counted and answered with raise's row id. A rejoin is answered with its own id, PENDING. A poll
// is answered with poll(id); an answer with a zero ID is a row that cannot be read, answered 503. Both run
// under mu, so a test hook in them runs exactly before the proxy reads the answer.
type scriptCP struct {
	mu     sync.Mutex
	raises int
	raise  func() uuid.UUID
	poll   func(id uuid.UUID) types.ApprovalRequest
}

func newScriptCP(t *testing.T, p *Proxy, c *scriptCP) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.mu.Lock()
		defer c.mu.Unlock()
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/internal/approvals":
			var body struct {
				RejoinID *uuid.UUID `json:"rejoin_id"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body.RejoinID != nil {
				_ = json.NewEncoder(w).Encode(types.ApprovalRequest{ID: *body.RejoinID, State: types.ApprovalPending})
				return
			}
			c.raises++
			if c.raise == nil {
				http.Error(w, "no raise expected", http.StatusTeapot)
				return
			}
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(types.ApprovalRequest{ID: c.raise(), State: types.ApprovalPending})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v1/internal/approvals/"):
			id, err := uuid.Parse(strings.TrimPrefix(r.URL.Path, "/api/v1/internal/approvals/"))
			if err != nil || c.poll == nil {
				http.Error(w, "unexpected", http.StatusTeapot)
				return
			}
			ar := c.poll(id)
			if ar.ID == uuid.Nil {
				http.Error(w, "unreadable", http.StatusServiceUnavailable)
				return
			}
			_ = json.NewEncoder(w).Encode(ar)
		default:
			http.Error(w, "unexpected", http.StatusTeapot)
		}
	}))
	t.Cleanup(srv.Close)
	p.approval = newApprovalClient(srv.URL, newTokenSource("tok"), p.runID, srv.Client())
}

// raised is how many new approvals the proxy asked for.
func (c *scriptCP) raised() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.raises
}

// ownSet sets *v to val for the test.
func ownSet[T any](t *testing.T, v *T, val T) {
	t.Helper()
	prev := *v
	*v = val
	t.Cleanup(func() { *v = prev })
}

// ownAns is an answer for row id.
func ownAns(id uuid.UUID, s types.ApprovalState, scope types.ApprovalScope) types.ApprovalRequest {
	return types.ApprovalRequest{ID: id, State: s, DecisionScope: scope}
}

// ownRowAnswer answers the nth poll of one row; a zero answer is a row that cannot be read.
type ownRowAnswer func(n int) types.ApprovalRequest

// ownAlways answers every poll of a row the same.
func ownAlways(ar types.ApprovalRequest) ownRowAnswer {
	return func(int) types.ApprovalRequest { return ar }
}

// ownThen answers the first poll of a row with first and every later one with then.
func ownThen(first, then types.ApprovalRequest) ownRowAnswer {
	return func(n int) types.ApprovalRequest {
		if n == 1 {
			return first
		}
		return then
	}
}

// ownPolls scripts cp's polls by row and by how often the row was polled; a row not in rows cannot be read.
func ownPolls(cp *scriptCP, rows map[uuid.UUID]ownRowAnswer) {
	n := map[uuid.UUID]int{}
	cp.poll = func(id uuid.UUID) types.ApprovalRequest {
		n[id]++
		if f := rows[id]; f != nil {
			return f(n[id])
		}
		return types.ApprovalRequest{}
	}
}

// ownHost is the host door of a held POST /admin, over a scripted control plane.
type ownHost struct {
	p   *Proxy
	buf *bytes.Buffer
	cp  *scriptCP
	t1  *mcpCalls
	key string
}

func newOwnHost(t *testing.T) ownHost {
	t.Helper()
	ownSet(t, &hostCallSecond, 20*time.Millisecond)
	ownSet(t, &holdPollInterval, time.Millisecond)
	p, buf := hcProxy(t, types.RunPolicySpec{HostRules: []types.HostRuleSet{hcHoldSet()}})
	cp := &scriptCP{}
	newScriptCP(t, p, cp)
	scope, refusal := hostCallScopeOf(hrHost, "POST", "/admin")
	if refusal != nil {
		t.Fatalf("host call scope refused: %+v", refusal)
	}
	return ownHost{p: p, buf: buf, cp: cp, t1: &p.hostCalls, key: scope.CallSHA256}
}

// wantDeclined sends the request and wants it refused naming no, with nothing asked and nothing let through.
func (e ownHost) wantDeclined(t *testing.T, no uuid.UUID) {
	t.Helper()
	rec, sent := hcSend(e.p, "POST", "http://"+hrHost+"/admin")
	if sent || rec.Code != http.StatusForbidden {
		t.Fatalf("request: sent=%v %d %s, want it refused", sent, rec.Code, rec.Body)
	}
	if got, want := rec.Header().Get(egressHeaderDetail), fmt.Sprintf(hostCallDeclinedText, "POST", "/admin", hrHost); got != want {
		t.Errorf("detail = %q, want %q", got, want)
	}
	if ids := hcRowIDs(t, e.buf, ruleSourceHostRuleApprovalDenied); len(ids) == 0 || ids[len(ids)-1] != no {
		t.Errorf("denied rows name %v, want the last to be %s", ids, no)
	}
	if ids := hcRowIDs(t, e.buf, ruleSourceHostRuleApprovalApproved); len(ids) != 0 {
		t.Errorf("allow rows %v, want none", ids)
	}
	if n := e.cp.raised(); n != 0 {
		t.Errorf("%d approvals raised, want none", n)
	}
}

// ownKube is the kube door of a held merge patch, over a scripted control plane.
type ownKube struct {
	h   *kubeHarness
	cp  *scriptCP
	t1  *mcpCalls
	key string
}

func newOwnKube(t *testing.T) ownKube {
	t.Helper()
	h, _ := holdHarness(t, kubeOpts{write: true})
	ownSet(t, &kubeCallSecond, 20*time.Millisecond)
	ownSet(t, &holdPollInterval, time.Millisecond)
	cp := &scriptCP{}
	newScriptCP(t, h.p, cp)
	req := httptest.NewRequest(http.MethodPatch, "https://"+kubeHost+holdTarget, strings.NewReader(holdBody))
	req.Header.Set("Content-Type", "application/merge-patch+json")
	kc, why := readKubeCall(req, kubeHost)
	if why != "" {
		t.Fatalf("readKubeCall refused the request: %s", why)
	}
	return ownKube{h: h, cp: cp, t1: &h.p.kube.calls, key: kc.scope.CallSHA256}
}

func (e ownKube) send(t *testing.T) *httptest.ResponseRecorder {
	t.Helper()
	return e.h.tunnelBody(t, http.MethodPatch, holdTarget, holdBody, holdCT)
}

// wantDeclined sends the write and wants it refused naming no, with nothing asked.
func (e ownKube) wantDeclined(t *testing.T, no uuid.UUID) {
	t.Helper()
	e.h.mustRefuse(t, "the write", e.send(t), kubeCallDeclined)
	if log := e.h.log(); !strings.Contains(log, no.String()) || !strings.Contains(log, ruleSourceKubeAPIApprovalDenied) {
		t.Errorf("the decision log does not name %s as a denial: %s", no, log)
	}
	if n := e.cp.raised(); n != 0 {
		t.Errorf("%d approvals raised, want none", n)
	}
}

// ownMCP is the MCP door of a held delete_issue call, over a scripted control plane.
type ownMCP struct {
	f   *mcpFixture
	cp  *scriptCP
	t1  *mcpCalls
	key string
}

func newOwnMCP(t *testing.T) ownMCP {
	t.Helper()
	f, _ := newEachFixture(t)
	ownSet(t, &mcpApproveEachSecond, 20*time.Millisecond)
	ownSet(t, &holdPollInterval, time.Millisecond)
	f.p.mcp.setApproveEach(&MCPApproveEachConfig{Windows: map[string]int{"codex-cli": 90}})
	cp := &scriptCP{}
	newScriptCP(t, f.p, cp)
	scope, err := f.p.callScope(f.p.mcp.server("linear"), "codex-cli", "delete_issue", json.RawMessage(`{"id":"ENG-1"}`), nil)
	if err != nil {
		t.Fatalf("callScope: %v", err)
	}
	return ownMCP{f: f, cp: cp, t1: &f.p.mcp.calls, key: mcpTableKey(scope)}
}

func (e ownMCP) send(t *testing.T) *httptest.ResponseRecorder {
	t.Helper()
	return e.f.post(t, mcpToken("codex-cli"), "linear", eachCall(1, "delete_issue", `{"id":"ENG-1"}`))
}

// wantDeclined sends the call and wants it refused naming no, never forwarded, with nothing asked.
func (e ownMCP) wantDeclined(t *testing.T, no uuid.UUID) {
	t.Helper()
	wantText(t, e.send(t), "A person declined this call")
	if n := e.f.up.hitCount(); n != 0 {
		t.Errorf("the call reached the MCP server %d times, want none", n)
	}
	if d := findDecision(t, e.f.buf, ruleSourceMCPApprovalDenied); d.ApprovalID == nil || *d.ApprovalID != no {
		t.Errorf("the denied row names %v, want %s", d.ApprovalID, no)
	}
	if n := e.cp.raised(); n != 0 {
		t.Errorf("%d approvals raised, want none", n)
	}
}

// ownFullKey seeds key with its current row a closed and maxMCPOwnRows undecided own rows left behind by a
// waiter that has gone, the way a full key looks to the next call. admit is the table's admission.
func ownFullKey(t *testing.T, t1 *mcpCalls, key string, admit func(string) (uuid.UUID, approvalState, string)) []uuid.UUID {
	t.Helper()
	a := uuid.New()
	admit(key)
	t1.install(key, a)
	rows := make([]uuid.UUID, 0, maxMCPOwnRows)
	for range maxMCPOwnRows {
		if _, ok := t1.reserve(key); !ok {
			t.Fatalf("reserve refused with %d rows", len(rows))
		}
		r := uuid.New()
		t1.install(key, r)
		t1.release(key)
		rows = append(rows, r)
	}
	t1.update(key, a, apNone) // the current row closes
	t1.leave(key)             // the last waiter
	if id, st := t1.look(key); id != uuid.Nil || st != apNone {
		t.Fatalf("look = (%s, %v), want no current row", id, st)
	}
	if n := len(t1.pendingOthers(key, uuid.Nil)); n != maxMCPOwnRows {
		t.Fatalf("%d undecided rows survive the last leave, want %d", n, maxMCPOwnRows)
	}
	return rows
}

// ownExpireAll answers every row EXPIRED except the one the proxy raises, which it answers with freshState.
func ownExpireAll(cp *scriptCP, fresh *uuid.UUID, freshState types.ApprovalState) {
	cp.raise = func() uuid.UUID {
		*fresh = uuid.New()
		return *fresh
	}
	cp.poll = func(id uuid.UUID) types.ApprovalRequest {
		if id == *fresh {
			return ownAns(id, freshState, "")
		}
		return ownAns(id, types.ApprovalExpired, "")
	}
}

func TestMCPCallsEachCallSpendsItsOwnRow(t *testing.T) {
	var c mcpCalls
	a, b := uuid.New(), uuid.New()
	c.admit("K")
	c.admit("K")
	if got := c.install("K", a); got != a {
		t.Fatalf("install a = %s, want %s", got, a)
	}
	if got := c.install("K", b); got != b {
		t.Fatalf("install b = %s, want its own row %s", got, b)
	}
	if !c.claim("K", b) || c.claim("K", b) {
		t.Fatal("claim b must be true once, then false")
	}
	c.update("K", a, apApproved)
	if !c.claim("K", a) || c.claim("K", a) {
		t.Fatal("claim a must be true once, then false")
	}
}

func TestMCPCallsRunNoIsSticky(t *testing.T) {
	a, b := uuid.New(), uuid.New()
	R := map[uuid.UUID]bool{b: true}
	table := func() *mcpCalls {
		c := &mcpCalls{}
		c.admit("K")
		c.admit("K")
		c.install("K", a)
		c.install("K", b)
		return c
	}
	t.Run("no over a kept yes", func(t *testing.T) {
		c := table()
		if id, v := c.keep("K", a, R); id != uuid.Nil || v != verdictSend {
			t.Fatalf("keep = (%s, %v), want send", id, v)
		}
		c.update("K", b, apDenied)
		if id, st, why := c.admitKept("K"); id != b || st != apDenied || why != "" {
			t.Fatalf("admitKept = (%s, %v, %q), want (%s, denied)", id, st, why, b)
		}
	})
	t.Run("no over an approved row", func(t *testing.T) {
		c := table()
		c.update("K", a, apApproved)
		c.update("K", b, apDenied)
		if id, v := c.claimAs("K", a, R); id != b || v != verdictNo {
			t.Fatalf("claimAs = (%s, %v), want (%s, no)", id, v, b)
		}
		if id, st, why := c.admit("K"); id != b || st != apDenied || why != "" {
			t.Fatalf("admit = (%s, %v, %q), want (%s, denied)", id, st, why, b)
		}
	})
	t.Run("nothing displaces a no", func(t *testing.T) {
		c := table()
		c.update("K", b, apDenied)
		if id, v := c.keep("K", a, nil); id != b || v != verdictNo {
			t.Fatalf("keep = (%s, %v), want (%s, no)", id, v, b)
		}
		c.update("K", a, apApproved)
		c.update("K", a, apNone)
		if id, st := c.look("K"); id != b || st != apDenied {
			t.Fatalf("look = (%s, %v), want (%s, denied)", id, st, b)
		}
	})
	t.Run("a once no stays local", func(t *testing.T) {
		c := table()
		if !c.claim("K", b) {
			t.Fatal("claim b = false")
		}
		if id, st, why := c.admitKept("K"); id != a || st != apPending || why != "" {
			t.Fatalf("admitKept = (%s, %v, %q), want (%s, pending)", id, st, why, a)
		}
	})
}

func TestMCPCallsUnreadRowOutlivesItsWaiter(t *testing.T) {
	var c mcpCalls
	a, b := uuid.New(), uuid.New()
	R := map[uuid.UUID]bool{b: true}
	c.admitKept("K")
	c.admitKept("K")
	c.install("K", a)
	c.install("K", b)
	if id, v := c.keep("K", a, R); id != uuid.Nil || v != verdictSend {
		t.Fatalf("keep = (%s, %v), want send", id, v)
	}
	c.leave("K")
	c.leave("K")
	if got := c.pendingOthers("K", a); len(got) != 1 || got[0] != b {
		t.Fatalf("pendingOthers = %v, want [%s]", got, b)
	}
	if id, st, why := c.admitKept("K"); id != a || st != apPending || why != "" {
		t.Fatalf("admitKept = (%s, %v, %q), want it to take a slot and wait on %s", id, st, why, a)
	}
	c.leave("K")
	if !c.settle("K", b, types.ApprovalRequest{ID: b, State: types.ApprovalDenied, DecisionScope: types.ScopeRun}, true) {
		t.Fatal("settle of a no for the run = false")
	}
	if id, st, why := c.admitKept("K"); id != b || st != apDenied || why != "" {
		t.Fatalf("admitKept = (%s, %v, %q), want (%s, denied)", id, st, why, b)
	}
}

func TestMCPCallsOwnRowsAreBounded(t *testing.T) {
	var c mcpCalls
	c.admit("K")
	c.install("K", uuid.New())
	for i := range maxMCPOwnRows - 1 {
		if _, ok := c.reserve("K"); !ok {
			t.Fatalf("reserve %d refused", i)
		}
		c.install("K", uuid.New())
		c.release("K")
	}
	granted := 0
	for range 15 {
		if _, ok := c.reserve("K"); ok {
			granted++
		}
	}
	if granted != 1 {
		t.Fatalf("%d of 15 overlapping reservations granted, want exactly 1", granted)
	}
	c.install("K", uuid.New())
	c.release("K")
	if n := len(c.byKey["K"].own); n != maxMCPOwnRows {
		t.Fatalf("%d own rows, want %d", n, maxMCPOwnRows)
	}
	if _, ok := c.reserve("K"); ok {
		t.Fatal("a reservation was granted at the bound")
	}
}

func TestMCPCallsAYesWaitsOnAnUnreadRow(t *testing.T) {
	a, b := uuid.New(), uuid.New()
	R := map[uuid.UUID]bool{b: true}
	table := func() *mcpCalls {
		c := &mcpCalls{}
		c.admit("K")
		c.admit("K")
		c.install("K", a)
		c.install("K", b)
		return c
	}
	t.Run("claim", func(t *testing.T) {
		c := table()
		c.update("K", a, apApproved)
		if id, v := c.claimAs("K", a, nil); id != uuid.Nil || v != verdictUnread {
			t.Fatalf("claimAs with nothing read = (%s, %v), want unread", id, v)
		}
		if id, v := c.claimAs("K", a, R); id != uuid.Nil || v != verdictSend {
			t.Fatalf("claimAs with b read = (%s, %v), want send", id, v)
		}
	})
	t.Run("a row raised after the read", func(t *testing.T) {
		c := table()
		c.update("K", a, apApproved)
		c.install("K", uuid.New()) // filed after the read was built; no admission, which would spend a
		if id, v := c.claimAs("K", a, R); id != uuid.Nil || v != verdictUnread {
			t.Fatalf("claimAs = (%s, %v), want unread", id, v)
		}
	})
	t.Run("keep", func(t *testing.T) {
		c := table()
		if id, v := c.keep("K", a, nil); id != uuid.Nil || v != verdictUnread {
			t.Fatalf("keep with nothing read = (%s, %v), want unread", id, v)
		}
		if id, v := c.keep("K", a, R); id != uuid.Nil || v != verdictSend {
			t.Fatalf("keep with b read = (%s, %v), want send", id, v)
		}
	})
	t.Run("a raise that becomes current leaves own", func(t *testing.T) {
		c := table()
		if !c.claim("K", a) {
			t.Fatal("claim a = false")
		}
		if got := c.install("K", b); got != b {
			t.Fatalf("install b = %s, want %s", got, b)
		}
		if id, st := c.look("K"); id != b || st != apPending {
			t.Fatalf("look = (%s, %v), want (%s, pending)", id, st, b)
		}
		if n := len(c.byKey["K"].own); n != 0 {
			t.Fatalf("%d own rows after b became current, want none", n)
		}
		if id, v := c.claimAs("K", b, nil); id != uuid.Nil || v != verdictSend {
			t.Fatalf("claimAs = (%s, %v), want send", id, v)
		}
		if n := len(c.byKey["K"].own); n != 0 {
			t.Fatalf("%d own rows after the claim, want none", n)
		}
	})
}

func TestMCPApproveEachWaitsOnItsOwnRow(t *testing.T) {
	e := newOwnMCP(t)
	other, own := uuid.New(), uuid.New()
	e.cp.raise = func() uuid.UUID {
		e.t1.install(e.key, other)
		return own
	}
	ownPolls(e.cp, map[uuid.UUID]ownRowAnswer{
		own:   ownThen(ownAns(own, types.ApprovalPending, ""), ownAns(own, types.ApprovalDenied, types.ScopeRun)),
		other: ownAlways(ownAns(other, types.ApprovalApproved, types.ScopeRun)),
	})
	wantText(t, e.send(t), "A person declined this call")
	if n := e.f.up.hitCount(); n != 0 {
		t.Errorf("the call reached the MCP server %d times, want none", n)
	}
	if d := findDecision(t, e.f.buf, ruleSourceMCPApprovalDenied); d.ApprovalID == nil || *d.ApprovalID != own {
		t.Errorf("the denied row names %v, want %s", d.ApprovalID, own)
	}
}

func TestKubeApproveEachWaitsOnItsOwnRow(t *testing.T) {
	e := newOwnKube(t)
	other, own := uuid.New(), uuid.New()
	e.cp.raise = func() uuid.UUID {
		e.t1.install(e.key, other)
		return own
	}
	ownPolls(e.cp, map[uuid.UUID]ownRowAnswer{
		own:   ownThen(ownAns(own, types.ApprovalPending, ""), ownAns(own, types.ApprovalDenied, types.ScopeRun)),
		other: ownAlways(ownAns(other, types.ApprovalApproved, types.ScopeRun)),
	})
	e.h.mustRefuse(t, "the write", e.send(t), kubeCallDeclined)
	if log := e.h.log(); !strings.Contains(log, own.String()) || !strings.Contains(log, ruleSourceKubeAPIApprovalDenied) {
		t.Errorf("the decision log does not name %s as a denial: %s", own, log)
	}
}

func TestHostCallRunNoAfterKeptYesRefuses(t *testing.T) {
	e := newOwnHost(t)
	a, b := uuid.New(), uuid.New()
	R := map[uuid.UUID]bool{b: true}
	e.t1.admitKept(e.key)
	e.t1.admitKept(e.key)
	e.t1.install(e.key, a)
	e.t1.install(e.key, b)
	e.t1.keep(e.key, a, R)
	e.t1.leave(e.key)
	e.t1.update(e.key, b, apDenied)
	e.t1.leave(e.key)
	ownPolls(e.cp, map[uuid.UUID]ownRowAnswer{
		a: ownAlways(ownAns(a, types.ApprovalApproved, types.ScopeRun)),
		b: ownAlways(ownAns(b, types.ApprovalDenied, types.ScopeRun)),
	})
	e.wantDeclined(t, b)
}

func TestHostCallKeptYesAfterRunNoRefuses(t *testing.T) {
	e := newOwnHost(t)
	a, b := uuid.New(), uuid.New()
	e.t1.admitKept(e.key)
	defer e.t1.leave(e.key)
	e.t1.install(e.key, a)
	e.t1.install(e.key, b)
	hooked := false
	e.cp.poll = func(id uuid.UUID) types.ApprovalRequest {
		if !hooked {
			hooked = true
			e.t1.update(e.key, b, apDenied)
		}
		return ownAns(a, types.ApprovalApproved, types.ScopeRun)
	}
	e.wantDeclined(t, b)
}

func TestHostCallOnceYesAfterRunNoAsksNoOne(t *testing.T) {
	e := newOwnHost(t)
	a, b := uuid.New(), uuid.New()
	e.t1.admitKept(e.key)
	defer e.t1.leave(e.key)
	e.t1.install(e.key, a)
	e.t1.install(e.key, b)
	hooked := false
	e.cp.poll = func(id uuid.UUID) types.ApprovalRequest {
		if !hooked {
			hooked = true
			e.t1.update(e.key, b, apDenied)
		}
		return ownAns(a, types.ApprovalApproved, types.ScopeOnce)
	}
	e.wantDeclined(t, b)
}

// ownHostLeftRows seeds a host key whose rows a and b were raised by two requests that have both left, with
// a kept as the key's yes for the run when keepA is set, and b undecided.
func ownHostLeftRows(e ownHost, a, b uuid.UUID, keepA bool) {
	e.t1.admitKept(e.key)
	e.t1.admitKept(e.key)
	e.t1.install(e.key, a)
	e.t1.install(e.key, b)
	if keepA {
		e.t1.keep(e.key, a, map[uuid.UUID]bool{b: true})
	}
	e.t1.leave(e.key)
	e.t1.leave(e.key)
}

func TestHostCallRunNoOnALeftRowRefuses(t *testing.T) {
	e := newOwnHost(t)
	a, b := uuid.New(), uuid.New()
	ownHostLeftRows(e, a, b, true)
	ownPolls(e.cp, map[uuid.UUID]ownRowAnswer{
		a: ownAlways(ownAns(a, types.ApprovalApproved, types.ScopeRun)),
		b: ownAlways(ownAns(b, types.ApprovalDenied, types.ScopeRun)),
	})
	e.wantDeclined(t, b)
}

func TestHostCallUnreadLeftRowKeepsTheRequestWaiting(t *testing.T) {
	e := newOwnHost(t)
	a, b := uuid.New(), uuid.New()
	ownHostLeftRows(e, a, b, true)
	ownPolls(e.cp, map[uuid.UUID]ownRowAnswer{
		a: ownAlways(ownAns(a, types.ApprovalApproved, types.ScopeRun)),
		b: func(int) types.ApprovalRequest { return types.ApprovalRequest{} },
	})
	rec, sent := hcSend(e.p, "POST", "http://"+hrHost+"/admin")
	if sent || rec.Code != http.StatusForbidden || rec.Header().Get(egressHeaderStatus) != egressRefusalPending {
		t.Fatalf("request: sent=%v %d %v, want it held pending", sent, rec.Code, rec.Header())
	}
	if got, want := rec.Header().Get(egressHeaderDetail), fmt.Sprintf(hostCallWaitingText, "POST", "/admin", hrHost, a); got != want {
		t.Errorf("detail = %q, want %q", got, want)
	}
	if ids := hcRowIDs(t, e.buf, ruleSourceHostRuleApprovalWait); len(ids) == 0 || ids[len(ids)-1] != a {
		t.Errorf("wait rows name %v, want the last to be %s", ids, a)
	}
	if n := e.cp.raised(); n != 0 {
		t.Errorf("%d approvals raised, want none", n)
	}
}

func TestHostCallLeftRowNoBeforeTheYesRefuses(t *testing.T) {
	e := newOwnHost(t)
	a, b := uuid.New(), uuid.New()
	ownHostLeftRows(e, a, b, false)
	ownPolls(e.cp, map[uuid.UUID]ownRowAnswer{
		a: ownThen(ownAns(a, types.ApprovalPending, ""), ownAns(a, types.ApprovalApproved, types.ScopeRun)),
		b: ownThen(types.ApprovalRequest{}, ownAns(b, types.ApprovalDenied, types.ScopeRun)),
	})
	e.wantDeclined(t, b)
}

// ownKubeLeftRows seeds a kube key whose rows a (current) and b (own) are undecided and whose waiter left.
func ownKubeLeftRows(t1 *mcpCalls, key string, a, b uuid.UUID) {
	t1.admit(key)
	t1.install(key, a)
	t1.install(key, b)
	t1.leave(key)
}

func TestKubeApproveEachLeftRowNoBeforeTheYesRefuses(t *testing.T) {
	e := newOwnKube(t)
	a, b := uuid.New(), uuid.New()
	ownKubeLeftRows(e.t1, e.key, a, b)
	ownPolls(e.cp, map[uuid.UUID]ownRowAnswer{
		a: ownThen(ownAns(a, types.ApprovalPending, ""), ownAns(a, types.ApprovalApproved, "")),
		b: ownThen(types.ApprovalRequest{}, ownAns(b, types.ApprovalDenied, types.ScopeRun)),
	})
	e.wantDeclined(t, b)
}

func TestMCPApproveEachLeftRowNoBeforeTheYesRefuses(t *testing.T) {
	e := newOwnMCP(t)
	a, b := uuid.New(), uuid.New()
	ownKubeLeftRows(e.t1, e.key, a, b)
	ownPolls(e.cp, map[uuid.UUID]ownRowAnswer{
		a: ownThen(ownAns(a, types.ApprovalPending, ""), ownAns(a, types.ApprovalApproved, "")),
		b: ownThen(types.ApprovalRequest{}, ownAns(b, types.ApprovalDenied, types.ScopeRun)),
	})
	e.wantDeclined(t, b)
}

func TestKubeApproveEachRunNoAfterApprovedRowRefuses(t *testing.T) {
	e := newOwnKube(t)
	a, b := uuid.New(), uuid.New()
	e.t1.admit(e.key)
	e.t1.install(e.key, a)
	e.t1.install(e.key, b)
	e.t1.update(e.key, a, apApproved)
	e.t1.update(e.key, b, apDenied)
	e.t1.leave(e.key)
	ownPolls(e.cp, map[uuid.UUID]ownRowAnswer{
		a: ownAlways(ownAns(a, types.ApprovalApproved, "")),
		b: ownAlways(ownAns(b, types.ApprovalDenied, "")),
	})
	e.wantDeclined(t, b)
}

func TestKubeApproveEachYesAfterRunNoAsksNoOne(t *testing.T) {
	e := newOwnKube(t)
	a, b := uuid.New(), uuid.New()
	e.t1.admit(e.key)
	defer e.t1.leave(e.key)
	e.t1.install(e.key, a)
	e.t1.install(e.key, b)
	hooked := false
	e.cp.poll = func(id uuid.UUID) types.ApprovalRequest {
		if !hooked {
			hooked = true
			e.t1.update(e.key, b, apDenied)
		}
		return ownAns(a, types.ApprovalApproved, "")
	}
	e.wantDeclined(t, b)
}

// ownApprovedLeftRow seeds a key whose current row a is approved and unspent, whose own row b is undecided,
// and whose waiter left.
func ownApprovedLeftRow(t1 *mcpCalls, key string, a, b uuid.UUID) {
	t1.admit(key)
	t1.install(key, a)
	t1.install(key, b)
	t1.update(key, a, apApproved)
	t1.leave(key)
}

func TestKubeApproveEachRunNoOnALeftRowRefuses(t *testing.T) {
	e := newOwnKube(t)
	a, b := uuid.New(), uuid.New()
	ownApprovedLeftRow(e.t1, e.key, a, b)
	ownPolls(e.cp, map[uuid.UUID]ownRowAnswer{
		a: ownAlways(ownAns(a, types.ApprovalApproved, "")),
		b: ownAlways(ownAns(b, types.ApprovalDenied, "")),
	})
	e.wantDeclined(t, b)
}

func TestMCPApproveEachRunNoOnALeftRowRefuses(t *testing.T) {
	e := newOwnMCP(t)
	a, b := uuid.New(), uuid.New()
	ownApprovedLeftRow(e.t1, e.key, a, b)
	ownPolls(e.cp, map[uuid.UUID]ownRowAnswer{
		a: ownAlways(ownAns(a, types.ApprovalApproved, "")),
		b: ownAlways(ownAns(b, types.ApprovalDenied, "")),
	})
	e.wantDeclined(t, b)
}

func TestMCPApproveEachStalledReadStaysInTheBound(t *testing.T) {
	f, _ := newEachFixture(t)
	ownSet(t, &approvalCallTimeout, time.Minute)
	ownSet(t, &mcpApproveEachSecond, time.Second)
	ownSet(t, &holdPollInterval, time.Millisecond)
	f.p.mcp.setApproveEach(&MCPApproveEachConfig{Windows: map[string]int{"codex-cli": 90}})
	scope, err := f.p.callScope(f.p.mcp.server("linear"), "codex-cli", "delete_issue", json.RawMessage(`{"id":"ENG-1"}`), nil)
	if err != nil {
		t.Fatalf("callScope: %v", err)
	}
	t1, key := &f.p.mcp.calls, mcpTableKey(scope)
	a, b := uuid.New(), uuid.New()
	ownApprovedLeftRow(t1, key, a, b)

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	var inflight, maxInflight, raises atomic.Int32
	entered := make(chan struct{}, 32)
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/internal/approvals":
			var body struct {
				RejoinID *uuid.UUID `json:"rejoin_id"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body.RejoinID != nil {
				http.Error(w, "decided", http.StatusNotFound)
				return
			}
			raises.Add(1)
			http.Error(w, "no raise expected", http.StatusTeapot)
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v1/internal/approvals/"):
			switch r.URL.Path {
			case "/api/v1/internal/approvals/" + a.String():
				_ = json.NewEncoder(w).Encode(types.ApprovalRequest{ID: a, State: types.ApprovalApproved})
			case "/api/v1/internal/approvals/" + b.String():
				n := inflight.Add(1)
				defer inflight.Add(-1)
				for {
					m := maxInflight.Load()
					if n <= m || maxInflight.CompareAndSwap(m, n) {
						break
					}
				}
				entered <- struct{}{}
				select {
				case <-release:
				case <-ctx.Done():
				}
				_ = json.NewEncoder(w).Encode(types.ApprovalRequest{ID: b, State: types.ApprovalDenied, DecisionScope: types.ScopeRun})
			default:
				http.Error(w, "unexpected", http.StatusTeapot)
			}
		default:
			http.Error(w, "unexpected", http.StatusTeapot)
		}
	}))
	t.Cleanup(srv.Close)
	f.p.approval = newApprovalClient(srv.URL, newTokenSource("tok"), f.p.runID, srv.Client())

	const arrivals = 20
	results := make(chan *httptest.ResponseRecorder, arrivals)
	for range arrivals {
		go func() {
			results <- f.post(t, mcpToken("codex-cli"), "linear", eachCall(1, "delete_issue", `{"id":"ENG-1"}`))
		}()
	}
	var busy []*httptest.ResponseRecorder
	for in := 0; in < maxMCPCallsWaiting || len(busy) < arrivals-maxMCPCallsWaiting; {
		select {
		case <-entered:
			in++
		case rec := <-results:
			busy = append(busy, rec)
		case <-ctx.Done():
			t.Fatalf("%d of %d reads in flight and %d refused busy when the context ended", in, maxMCPCallsWaiting, len(busy))
		}
	}
	for _, rec := range busy {
		wantText(t, rec, mcpCallBusyText)
	}
	if n := inflight.Load(); n != maxMCPCallsWaiting {
		t.Errorf("%d reads in flight before any is answered, want %d", n, maxMCPCallsWaiting)
	}
	close(release)
	for range maxMCPCallsWaiting {
		select {
		case rec := <-results:
			wantText(t, rec, "A person declined this call")
		case <-ctx.Done():
			t.Fatal("a waiting call was not answered after the reads were released")
		}
	}
	if m := maxInflight.Load(); m != maxMCPCallsWaiting {
		t.Errorf("at most %d reads were in flight, want %d", m, maxMCPCallsWaiting)
	}
	if n := f.up.hitCount(); n != 0 {
		t.Errorf("a call reached the MCP server %d times, want none", n)
	}
	if n := raises.Load(); n != 0 {
		t.Errorf("%d approvals raised, want none", n)
	}
}

func TestKubeApproveEachFullKeyRecoversWhenItsRowsClose(t *testing.T) {
	e := newOwnKube(t)
	ownFullKey(t, e.t1, e.key, e.t1.admit)
	var fresh uuid.UUID
	ownExpireAll(e.cp, &fresh, types.ApprovalApproved)
	rec := e.send(t)
	if rec.Code != http.StatusOK {
		t.Fatalf("the write: status %d body %s, want it sent on the fresh approval", rec.Code, rec.Body)
	}
	if seen := e.h.upstreamSaw(); len(seen) != 1 {
		t.Fatalf("the API server saw %q, want one write", seen)
	}
	if log := e.h.log(); !strings.Contains(log, fresh.String()) || !strings.Contains(log, ruleSourceKubeAPI) {
		t.Errorf("the allow row does not name %s: %s", fresh, log)
	}
	if n := e.cp.raised(); n != 1 {
		t.Errorf("%d approvals raised, want 1", n)
	}
	if n := len(e.t1.pendingOthers(e.key, uuid.Nil)); n != 0 {
		t.Errorf("%d undecided rows left, want none", n)
	}
}

// ownRunNoRow scripts the polls of a full key's rows: row no is a no for the run, every other row is closed,
// and a fresh raise stays pending.
func ownRunNoRow(cp *scriptCP, no uuid.UUID, scope types.ApprovalScope) {
	fresh := uuid.New()
	cp.raise = func() uuid.UUID { return fresh }
	cp.poll = func(id uuid.UUID) types.ApprovalRequest {
		switch id {
		case fresh:
			return ownAns(id, types.ApprovalPending, "")
		case no:
			return ownAns(id, types.ApprovalDenied, scope)
		}
		return ownAns(id, types.ApprovalExpired, "")
	}
}

func TestKubeApproveEachFullKeyReadsARunNo(t *testing.T) {
	e := newOwnKube(t)
	rows := ownFullKey(t, e.t1, e.key, e.t1.admit)
	ownRunNoRow(e.cp, rows[7], "")
	e.wantDeclined(t, rows[7])
}

func TestHostCallFullKeyReadsARunNo(t *testing.T) {
	e := newOwnHost(t)
	rows := ownFullKey(t, e.t1, e.key, e.t1.admitKept)
	ownRunNoRow(e.cp, rows[7], types.ScopeRun)
	e.wantDeclined(t, rows[7])
}

func TestMCPApproveEachFullKeyReadsARunNo(t *testing.T) {
	e := newOwnMCP(t)
	rows := ownFullKey(t, e.t1, e.key, e.t1.admit)
	ownRunNoRow(e.cp, rows[7], "")
	e.wantDeclined(t, rows[7])
}

func TestMCPCallsReserveRefusesADeniedKey(t *testing.T) {
	var c mcpCalls
	b := uuid.New()
	c.admit("K") // A, admitted to ask with no current row
	c.admit("K") // B
	c.install("K", b)
	c.update("K", b, apDenied) // B's waiter reads the no
	for range 2 {
		if id, ok := c.reserve("K"); id != b || ok {
			t.Fatalf("reserve = (%s, %v), want (%s, false)", id, ok, b)
		}
	}
	if n := c.byKey["K"].raising; n != 0 {
		t.Errorf("%d reservations taken on a denied key, want none", n)
	}
}

func TestKubeApproveEachFullKeyNoRecordedDuringTheReadRefuses(t *testing.T) {
	e := newOwnKube(t)
	ownFullKey(t, e.t1, e.key, e.t1.admit)
	fresh, no := uuid.New(), uuid.Nil
	e.cp.raise = func() uuid.UUID { return fresh }
	e.cp.poll = func(id uuid.UUID) types.ApprovalRequest {
		if no == uuid.Nil && id != fresh {
			no = id // a person's no lands on a row still filed, while the proxy reads
			e.t1.update(e.key, id, apDenied)
		}
		if id == fresh {
			return ownAns(id, types.ApprovalPending, "")
		}
		return ownAns(id, types.ApprovalExpired, "")
	}
	rec := e.send(t)
	e.cp.mu.Lock()
	want := no
	e.cp.mu.Unlock()
	if want == uuid.Nil {
		t.Fatal("no row was read")
	}
	e.h.mustRefuse(t, "the write", rec, kubeCallDeclined)
	if log := e.h.log(); !strings.Contains(log, want.String()) || !strings.Contains(log, ruleSourceKubeAPIApprovalDenied) {
		t.Errorf("the decision log does not name %s as a denial: %s", want, log)
	}
	if n := e.cp.raised(); n != 0 {
		t.Errorf("%d approvals raised, want none", n)
	}
}
