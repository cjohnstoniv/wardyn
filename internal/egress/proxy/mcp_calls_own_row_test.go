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
	"slices"
	"strings"
	"sync"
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

// raised is the number of raises the script has answered.
func (c *scriptCP) raised() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.raises
}

// setDur sets a package timing variable for the test and restores it.
func setDur(t *testing.T, v *time.Duration, d time.Duration) {
	t.Helper()
	prev := *v
	*v = d
	t.Cleanup(func() { *v = prev })
}

// row is an answer a script gives for approval id.
func row(id uuid.UUID, st types.ApprovalState, sc types.ApprovalScope) types.ApprovalRequest {
	return types.ApprovalRequest{ID: id, State: st, DecisionScope: sc}
}

// unreadable is the answer for a row the proxy cannot read.
var unreadable = types.ApprovalRequest{}

// polls counts the polls each row got, under the script's lock.
type polls map[uuid.UUID]int

func (p polls) next(id uuid.UUID) int { p[id]++; return p[id] }

// hostDoor is a host-rule hold proxy whose control plane is cp, with the short windows the door tests use.
func hostDoor(t *testing.T, cp *scriptCP) (p *Proxy, buf *bytes.Buffer, calls *mcpCalls, key string) {
	t.Helper()
	setDur(t, &hostCallSecond, 20*time.Millisecond)
	setDur(t, &holdPollInterval, time.Millisecond)
	p, buf = hcProxy(t, types.RunPolicySpec{HostRules: []types.HostRuleSet{hcHoldSet()}})
	newScriptCP(t, p, cp)
	scope, _ := hostCallScopeOf(hrHost, "POST", "/admin")
	return p, buf, &p.hostCalls, scope.CallSHA256
}

// hostRefusedBy sends one held host request and wants it refused as a no for the run on no.
func hostRefusedBy(t *testing.T, p *Proxy, buf *bytes.Buffer, no uuid.UUID) {
	t.Helper()
	rec, sent := hcSend(p, "POST", "http://"+hrHost+"/admin")
	if sent || rec.Code != http.StatusForbidden {
		t.Fatalf("sent=%v status %d, want a refusal", sent, rec.Code)
	}
	if got, want := rec.Header().Get(egressHeaderDetail), fmt.Sprintf(hostCallDeclinedText, "POST", "/admin", hrHost); got != want {
		t.Errorf("detail = %q, want %q", got, want)
	}
	if got := hcRowIDs(t, buf, ruleSourceHostRuleApprovalDenied); len(got) == 0 || got[len(got)-1] != no {
		t.Errorf("denied rows name %v, want the last to be %v", got, no)
	}
	if got := hcRowIDs(t, buf, ruleSourceHostRuleApprovalApproved); len(got) != 0 {
		t.Errorf("allow rows %v, want none", got)
	}
}

// kubeDoor is a kubectl write hold whose control plane is cp.
func kubeDoor(t *testing.T, cp *scriptCP) (h *kubeHarness, calls *mcpCalls, key string) {
	t.Helper()
	h, _ = holdHarness(t, kubeOpts{write: true})
	setDur(t, &kubeCallSecond, 20*time.Millisecond)
	setDur(t, &holdPollInterval, time.Millisecond)
	newScriptCP(t, h.p, cp)
	req := httptest.NewRequest(http.MethodPatch, "https://"+kubeHost+holdTarget, strings.NewReader(holdBody))
	req.Header.Set("Content-Type", "application/merge-patch+json")
	kc, why := readKubeCall(req, kubeHost)
	if why != "" {
		t.Fatalf("readKubeCall: %s", why)
	}
	return h, &h.p.kube.calls, kc.scope.CallSHA256
}

// kubeRefusedBy sends the held write and wants it refused as a no for the run on no.
func kubeRefusedBy(t *testing.T, h *kubeHarness, no uuid.UUID) {
	t.Helper()
	rec := h.tunnelBody(t, http.MethodPatch, holdTarget, holdBody, holdCT)
	h.mustRefuse(t, "a held write", rec, kubeCallDeclined)
	if log := h.log(); !strings.Contains(log, no.String()) || !strings.Contains(log, ruleSourceKubeAPIApprovalDenied) {
		t.Errorf("the refusal does not name %v:\n%s", no, log)
	}
}

// mcpDoor is an approve_each MCP call whose control plane is cp.
func mcpDoor(t *testing.T, cp *scriptCP) (f *mcpFixture, calls *mcpCalls, key string) {
	t.Helper()
	f, _ = newEachFixture(t)
	setDur(t, &mcpApproveEachSecond, 20*time.Millisecond)
	setDur(t, &holdPollInterval, time.Millisecond)
	f.p.mcp.setApproveEach(&MCPApproveEachConfig{Windows: map[string]int{"codex-cli": 90}})
	newScriptCP(t, f.p, cp)
	scope, err := f.p.callScope(f.p.mcp.server("linear"), "codex-cli", "delete_issue", json.RawMessage(`{"id":"ENG-1"}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	return f, &f.p.mcp.calls, mcpTableKey(scope)
}

// mcpSend posts the call the MCP door tests make.
func mcpSend(t *testing.T, f *mcpFixture) *httptest.ResponseRecorder {
	t.Helper()
	return f.post(t, mcpToken("codex-cli"), "linear", eachCall(1, "delete_issue", `{"id":"ENG-1"}`))
}

// mcpRefusedBy sends the call and wants it refused as a no for the run on no.
func mcpRefusedBy(t *testing.T, f *mcpFixture, no uuid.UUID) {
	t.Helper()
	rec := mcpSend(t, f)
	wantText(t, rec, "A person declined this call")
	if n := f.up.hitCount(); n != 0 {
		t.Errorf("the MCP server got %d call(s), want 0", n)
	}
	if got := findDecision(t, f.buf, ruleSourceMCPApprovalDenied).ApprovalID; got == nil || *got != no {
		t.Errorf("the denied row names %v, want %v", got, no)
	}
}

// wantRaises fails unless the script answered exactly n raises.
func wantRaises(t *testing.T, cp *scriptCP, n int) {
	t.Helper()
	if got := cp.raised(); got != n {
		t.Errorf("raises = %d, want %d", got, n)
	}
}

// seedFullKey leaves key holding 64 undecided own rows and no current row: its slot is admitted, its current
// row a filed and then closed, and its last waiter gone. It returns the 64 rows.
func seedFullKey(t *testing.T, c *mcpCalls, key string, kept bool) []uuid.UUID {
	t.Helper()
	admit := c.admit
	if kept {
		admit = c.admitKept
	}
	admit(key)
	a := uuid.New()
	c.install(key, a)
	var rows []uuid.UUID
	for range maxMCPOwnRows {
		if _, ok := c.reserve(key); !ok {
			t.Fatalf("seed: reserve refused with %d rows", len(rows))
		}
		r := uuid.New()
		c.install(key, r)
		c.release(key)
		rows = append(rows, r)
	}
	c.update(key, a, apNone)
	c.leave(key)
	if id, st := c.look(key); id != uuid.Nil || st != apNone {
		t.Fatalf("seed: look = (%v, %v), want no current row", id, st)
	}
	if n := len(c.pendingOthers(key, uuid.Nil)); n != maxMCPOwnRows {
		t.Fatalf("seed: %d undecided rows survive the last leave, want %d", n, maxMCPOwnRows)
	}
	return rows
}

func TestMCPCallsEachCallSpendsItsOwnRow(t *testing.T) {
	var c mcpCalls
	a, b := uuid.New(), uuid.New()
	c.admit("K")
	c.admit("K")
	if got := c.install("K", a); got != a {
		t.Fatalf("install a = %v, want %v", got, a)
	}
	if got := c.install("K", b); got != b {
		t.Fatalf("install b = %v, want its own row %v", got, b)
	}
	if !c.claim("K", b) || c.claim("K", b) {
		t.Error("claim b: want true once, then false")
	}
	c.update("K", a, apApproved)
	if !c.claim("K", a) || c.claim("K", a) {
		t.Error("claim a: want true once, then false")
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
			t.Fatalf("keep = (%v, %v), want send", id, v)
		}
		c.update("K", b, apDenied)
		if id, st, why := c.admitKept("K"); id != b || st != apDenied || why != "" {
			t.Errorf("admitKept = (%v, %v, %q), want the no %v", id, st, why, b)
		}
	})
	t.Run("no over an approved row", func(t *testing.T) {
		c := table()
		c.update("K", a, apApproved)
		c.update("K", b, apDenied)
		if id, v := c.claimAs("K", a, R); id != b || v != verdictNo {
			t.Errorf("claimAs = (%v, %v), want the no %v", id, v, b)
		}
		if id, st, why := c.admit("K"); id != b || st != apDenied || why != "" {
			t.Errorf("admit = (%v, %v, %q), want the no %v", id, st, why, b)
		}
	})
	t.Run("nothing displaces a no", func(t *testing.T) {
		c := table()
		c.update("K", b, apDenied)
		if id, v := c.keep("K", a, nil); id != b || v != verdictNo {
			t.Errorf("keep = (%v, %v), want the no %v", id, v, b)
		}
		c.update("K", a, apApproved)
		c.update("K", a, apNone)
		if id, st := c.look("K"); id != b || st != apDenied {
			t.Errorf("look = (%v, %v), want the no %v", id, st, b)
		}
	})
	t.Run("a once no stays local", func(t *testing.T) {
		c := table()
		if !c.claim("K", b) {
			t.Fatal("claim b: want true")
		}
		if id, st, why := c.admitKept("K"); id != a || st != apPending || why != "" {
			t.Errorf("admitKept = (%v, %v, %q), want %v pending", id, st, why, a)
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
	if _, v := c.keep("K", a, R); v != verdictSend {
		t.Fatalf("keep = %v, want send", v)
	}
	c.leave("K")
	c.leave("K")
	if got := c.pendingOthers("K", a); !slices.Equal(got, []uuid.UUID{b}) {
		t.Fatalf("pendingOthers = %v, want [%v]", got, b)
	}
	if id, st, why := c.admitKept("K"); id != a || st != apPending || why != "" {
		t.Fatalf("admitKept = (%v, %v, %q), want %v pending: a kept yes does not pass over an undecided row", id, st, why, a)
	}
	c.leave("K")
	if !c.settle("K", b, types.ApprovalRequest{ID: b, State: types.ApprovalDenied, DecisionScope: types.ScopeRun}, true) {
		t.Fatal("settle: want a no for the run")
	}
	if id, st, why := c.admitKept("K"); id != b || st != apDenied || why != "" {
		t.Errorf("admitKept = (%v, %v, %q), want the no %v", id, st, why, b)
	}
}

func TestMCPCallsOwnRowsAreBounded(t *testing.T) {
	var c mcpCalls
	c.admit("K")
	c.install("K", uuid.New())
	for i := range maxMCPOwnRows - 1 {
		if _, ok := c.reserve("K"); !ok {
			t.Fatalf("reserve %d: want true", i)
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
		t.Fatalf("%d of 15 overlapping reserves were granted, want 1", granted)
	}
	c.install("K", uuid.New())
	c.release("K")
	if n := len(c.byKey["K"].own); n != maxMCPOwnRows {
		t.Errorf("own rows = %d, want %d", n, maxMCPOwnRows)
	}
	if _, ok := c.reserve("K"); ok {
		t.Error("reserve at the bound: want false")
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
			t.Errorf("claimAs without the read = (%v, %v), want unread", id, v)
		}
		if id, v := c.claimAs("K", a, R); id != uuid.Nil || v != verdictSend {
			t.Errorf("claimAs with the read = (%v, %v), want send", id, v)
		}
	})
	t.Run("a row raised after the read", func(t *testing.T) {
		c := table()
		c.update("K", a, apApproved)
		c.install("K", uuid.New()) // no slot: install needs only the key filed
		if id, v := c.claimAs("K", a, R); id != uuid.Nil || v != verdictUnread {
			t.Errorf("claimAs = (%v, %v), want unread", id, v)
		}
	})
	t.Run("keep", func(t *testing.T) {
		c := table()
		if id, v := c.keep("K", a, nil); id != uuid.Nil || v != verdictUnread {
			t.Errorf("keep without the read = (%v, %v), want unread", id, v)
		}
		if id, v := c.keep("K", a, R); id != uuid.Nil || v != verdictSend {
			t.Errorf("keep with the read = (%v, %v), want send", id, v)
		}
	})
	t.Run("a raise that becomes current leaves own", func(t *testing.T) {
		c := table()
		if !c.claim("K", a) {
			t.Fatal("claim a: want true")
		}
		if got := c.install("K", b); got != b {
			t.Fatalf("install b = %v, want %v", got, b)
		}
		if id, st := c.look("K"); id != b || st != apPending {
			t.Errorf("look = (%v, %v), want %v pending", id, st, b)
		}
		if n := len(c.byKey["K"].own); n != 0 {
			t.Errorf("own rows = %d, want 0", n)
		}
		if id, v := c.claimAs("K", b, nil); id != uuid.Nil || v != verdictSend {
			t.Errorf("claimAs b = (%v, %v), want send", id, v)
		}
		if n := len(c.byKey["K"].own); n != 0 {
			t.Errorf("own rows after the claim = %d, want 0", n)
		}
	})
}

// A script whose raise files another call's row first and answers with its own: the call must wait on its own.
func ownRowScript(t1 *mcpCalls, key string, own, other uuid.UUID) *scriptCP {
	n := 0
	return &scriptCP{
		raise: func() uuid.UUID { t1.install(key, other); return own },
		poll: func(id uuid.UUID) types.ApprovalRequest {
			if id == own {
				n++
				if n == 1 {
					return row(id, types.ApprovalPending, "")
				}
				return row(id, types.ApprovalDenied, types.ScopeRun)
			}
			return row(id, types.ApprovalApproved, types.ScopeRun)
		},
	}
}

func TestMCPApproveEachWaitsOnItsOwnRow(t *testing.T) {
	cp := &scriptCP{}
	f, t1, key := mcpDoor(t, cp)
	own, other := uuid.New(), uuid.New()
	s := ownRowScript(t1, key, own, other)
	cp.raise, cp.poll = s.raise, s.poll
	mcpRefusedBy(t, f, own)
}

func TestKubeApproveEachWaitsOnItsOwnRow(t *testing.T) {
	cp := &scriptCP{}
	h, t1, key := kubeDoor(t, cp)
	own, other := uuid.New(), uuid.New()
	s := ownRowScript(t1, key, own, other)
	cp.raise, cp.poll = s.raise, s.poll
	kubeRefusedBy(t, h, own)
}

func TestHostCallRunNoAfterKeptYesRefuses(t *testing.T) {
	cp := &scriptCP{}
	p, buf, t1, key := hostDoor(t, cp)
	a, b := uuid.New(), uuid.New()
	t1.admitKept(key)
	t1.admitKept(key)
	t1.install(key, a)
	t1.install(key, b)
	t1.keep(key, a, map[uuid.UUID]bool{b: true})
	t1.leave(key)
	t1.update(key, b, apDenied)
	t1.leave(key)
	cp.poll = func(id uuid.UUID) types.ApprovalRequest {
		if id == b {
			return row(id, types.ApprovalDenied, types.ScopeRun)
		}
		return row(id, types.ApprovalApproved, types.ScopeRun)
	}
	hostRefusedBy(t, p, buf, b)
	wantRaises(t, cp, 0)
}

// hostYesAfterRunNo: the poll of a records a no for the run on b, then answers yes with scope.
func hostYesAfterRunNo(t *testing.T, scope types.ApprovalScope) {
	cp := &scriptCP{}
	p, buf, t1, key := hostDoor(t, cp)
	a, b := uuid.New(), uuid.New()
	t1.admitKept(key)
	defer t1.leave(key)
	t1.install(key, a)
	t1.install(key, b)
	once := false
	cp.poll = func(id uuid.UUID) types.ApprovalRequest {
		if !once {
			once = true
			t1.update(key, b, apDenied)
		}
		return row(id, types.ApprovalApproved, scope)
	}
	hostRefusedBy(t, p, buf, b)
	wantRaises(t, cp, 0)
}

func TestHostCallKeptYesAfterRunNoRefuses(t *testing.T) { hostYesAfterRunNo(t, types.ScopeRun) }

func TestHostCallOnceYesAfterRunNoAsksNoOne(t *testing.T) { hostYesAfterRunNo(t, types.ScopeOnce) }

// hostLeftRowSeed leaves a kept yes on a and an undecided row b with no waiter.
func hostLeftRowSeed(t1 *mcpCalls, key string, a, b uuid.UUID) {
	t1.admitKept(key)
	t1.admitKept(key)
	t1.install(key, a)
	t1.install(key, b)
	t1.keep(key, a, map[uuid.UUID]bool{b: true})
	t1.leave(key)
	t1.leave(key)
}

func TestHostCallRunNoOnALeftRowRefuses(t *testing.T) {
	cp := &scriptCP{}
	p, buf, t1, key := hostDoor(t, cp)
	a, b := uuid.New(), uuid.New()
	hostLeftRowSeed(t1, key, a, b)
	cp.poll = func(id uuid.UUID) types.ApprovalRequest {
		if id == b {
			return row(id, types.ApprovalDenied, types.ScopeRun)
		}
		return row(id, types.ApprovalApproved, types.ScopeRun)
	}
	hostRefusedBy(t, p, buf, b)
	wantRaises(t, cp, 0)
}

func TestHostCallUnreadLeftRowKeepsTheRequestWaiting(t *testing.T) {
	cp := &scriptCP{}
	p, buf, t1, key := hostDoor(t, cp)
	a, b := uuid.New(), uuid.New()
	hostLeftRowSeed(t1, key, a, b)
	cp.poll = func(id uuid.UUID) types.ApprovalRequest {
		if id == b {
			return unreadable
		}
		return row(id, types.ApprovalApproved, types.ScopeRun)
	}
	rec, sent := hcSend(p, "POST", "http://"+hrHost+"/admin")
	if sent || rec.Code != http.StatusForbidden || rec.Header().Get(egressHeaderStatus) != egressRefusalPending {
		t.Fatalf("sent=%v %d %v, want a pending refusal", sent, rec.Code, rec.Header())
	}
	if got, want := rec.Header().Get(egressHeaderDetail), fmt.Sprintf(hostCallWaitingText, "POST", "/admin", hrHost, a); got != want {
		t.Errorf("detail = %q, want %q", got, want)
	}
	if got := hcRowIDs(t, buf, ruleSourceHostRuleApprovalWait); len(got) == 0 || got[len(got)-1] != a {
		t.Errorf("wait rows name %v, want the last to be %v", got, a)
	}
	wantRaises(t, cp, 0)
}

// leftRowNoScript: the yes on a comes first, b is unreadable once and then a no for the run.
func leftRowNoScript(a, b uuid.UUID) func(uuid.UUID) types.ApprovalRequest {
	n := polls{}
	return func(id uuid.UUID) types.ApprovalRequest {
		switch {
		case id == a && n.next(id) == 1:
			return row(id, types.ApprovalPending, "")
		case id == a:
			return row(id, types.ApprovalApproved, types.ScopeRun)
		case n.next(id) == 1:
			return unreadable
		}
		return row(id, types.ApprovalDenied, types.ScopeRun)
	}
}

func TestHostCallLeftRowNoBeforeTheYesRefuses(t *testing.T) {
	cp := &scriptCP{}
	p, buf, t1, key := hostDoor(t, cp)
	a, b := uuid.New(), uuid.New()
	t1.admitKept(key)
	t1.admitKept(key)
	t1.install(key, a)
	t1.install(key, b)
	t1.leave(key)
	t1.leave(key)
	cp.poll = leftRowNoScript(a, b)
	hostRefusedBy(t, p, buf, b)
	wantRaises(t, cp, 0)
}

func TestKubeApproveEachLeftRowNoBeforeTheYesRefuses(t *testing.T) {
	cp := &scriptCP{}
	h, t1, key := kubeDoor(t, cp)
	a, b := uuid.New(), uuid.New()
	t1.admit(key)
	t1.install(key, a)
	t1.install(key, b)
	t1.leave(key)
	cp.poll = leftRowNoScript(a, b)
	kubeRefusedBy(t, h, b)
	wantRaises(t, cp, 0)
}

func TestMCPApproveEachLeftRowNoBeforeTheYesRefuses(t *testing.T) {
	cp := &scriptCP{}
	f, t1, key := mcpDoor(t, cp)
	a, b := uuid.New(), uuid.New()
	t1.admit(key)
	t1.install(key, a)
	t1.install(key, b)
	t1.leave(key)
	cp.poll = leftRowNoScript(a, b)
	mcpRefusedBy(t, f, b)
	wantRaises(t, cp, 0)
}

// yesAndNoPoll answers a yes and b a no for the run.
func yesAndNoPoll(a, b uuid.UUID) func(uuid.UUID) types.ApprovalRequest {
	return func(id uuid.UUID) types.ApprovalRequest {
		if id == b {
			return row(id, types.ApprovalDenied, types.ScopeRun)
		}
		return row(id, types.ApprovalApproved, types.ScopeRun)
	}
}

func TestKubeApproveEachRunNoAfterApprovedRowRefuses(t *testing.T) {
	cp := &scriptCP{}
	h, t1, key := kubeDoor(t, cp)
	a, b := uuid.New(), uuid.New()
	t1.admit(key)
	t1.install(key, a)
	t1.install(key, b)
	t1.update(key, a, apApproved)
	t1.update(key, b, apDenied)
	t1.leave(key)
	cp.poll = yesAndNoPoll(a, b)
	kubeRefusedBy(t, h, b)
	wantRaises(t, cp, 0)
}

func TestKubeApproveEachYesAfterRunNoAsksNoOne(t *testing.T) {
	cp := &scriptCP{}
	h, t1, key := kubeDoor(t, cp)
	a, b := uuid.New(), uuid.New()
	t1.admit(key)
	defer t1.leave(key)
	t1.install(key, a)
	t1.install(key, b)
	once := false
	cp.poll = func(id uuid.UUID) types.ApprovalRequest {
		if !once {
			once = true
			t1.update(key, b, apDenied)
		}
		return row(id, types.ApprovalApproved, types.ScopeRun)
	}
	kubeRefusedBy(t, h, b)
	wantRaises(t, cp, 0)
}

// leftApprovedSeed leaves a read approved current row a and an undecided row b with no waiter.
func leftApprovedSeed(t1 *mcpCalls, key string, a, b uuid.UUID) {
	t1.admit(key)
	t1.install(key, a)
	t1.install(key, b)
	t1.update(key, a, apApproved)
	t1.leave(key)
}

func TestKubeApproveEachRunNoOnALeftRowRefuses(t *testing.T) {
	cp := &scriptCP{}
	h, t1, key := kubeDoor(t, cp)
	a, b := uuid.New(), uuid.New()
	leftApprovedSeed(t1, key, a, b)
	cp.poll = yesAndNoPoll(a, b)
	kubeRefusedBy(t, h, b)
	wantRaises(t, cp, 0)
}

func TestMCPApproveEachRunNoOnALeftRowRefuses(t *testing.T) {
	cp := &scriptCP{}
	f, t1, key := mcpDoor(t, cp)
	a, b := uuid.New(), uuid.New()
	leftApprovedSeed(t1, key, a, b)
	cp.poll = yesAndNoPoll(a, b)
	mcpRefusedBy(t, f, b)
	wantRaises(t, cp, 0)
}

func TestMCPApproveEachStalledReadStaysInTheBound(t *testing.T) {
	setDur(t, &approvalCallTimeout, time.Minute)
	f, _ := newEachFixture(t)
	setDur(t, &mcpApproveEachSecond, time.Second)
	setDur(t, &holdPollInterval, time.Millisecond)
	t1 := &f.p.mcp.calls
	scope, err := f.p.callScope(f.p.mcp.server("linear"), "codex-cli", "delete_issue", json.RawMessage(`{"id":"ENG-1"}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	key := mcpTableKey(scope)
	a, b := uuid.New(), uuid.New()
	leftApprovedSeed(t1, key, a, b)

	var mu sync.Mutex
	inflight, maxInflight, raises := 0, 0, 0
	entered := make(chan struct{}, 2*maxMCPCallsWaiting)
	release := make(chan struct{})
	var releaseOnce sync.Once
	closeRelease := func() { releaseOnce.Do(func() { close(release) }) }
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/internal/approvals":
			var body struct {
				RejoinID *uuid.UUID `json:"rejoin_id"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body.RejoinID != nil { // a rejoin of a decided row
				http.NotFound(w, r)
				return
			}
			mu.Lock()
			raises++
			mu.Unlock()
			w.WriteHeader(http.StatusTeapot)
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/"+a.String()):
			_ = json.NewEncoder(w).Encode(row(a, types.ApprovalApproved, types.ScopeRun))
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/"+b.String()):
			mu.Lock()
			inflight++
			maxInflight = max(maxInflight, inflight)
			mu.Unlock()
			entered <- struct{}{}
			select {
			case <-release:
			case <-r.Context().Done():
			}
			mu.Lock()
			inflight--
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(row(b, types.ApprovalDenied, types.ScopeRun))
		default:
			http.Error(w, "unexpected", http.StatusTeapot)
		}
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(closeRelease)
	f.p.approval = newApprovalClient(srv.URL, newTokenSource("tok"), f.p.runID, srv.Client())

	const arrivals = 20
	results := make(chan *httptest.ResponseRecorder, arrivals)
	for i := range arrivals {
		go func() {
			results <- f.post(t, mcpToken("codex-cli"), "linear", eachCall(i+1, "delete_issue", `{"id":"ENG-1"}`))
		}()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for range maxMCPCallsWaiting {
		select {
		case <-entered:
		case <-ctx.Done():
			t.Fatal("fewer than 16 reads started")
		}
	}
	for range arrivals - maxMCPCallsWaiting {
		select {
		case rec := <-results:
			wantText(t, rec, mcpCallBusyText)
		case <-ctx.Done():
			t.Fatal("the calls over the bound were not refused before any read finished")
		}
	}
	mu.Lock()
	if inflight != maxMCPCallsWaiting {
		t.Errorf("reads in flight = %d, want %d", inflight, maxMCPCallsWaiting)
	}
	mu.Unlock()
	closeRelease()
	for range maxMCPCallsWaiting {
		select {
		case rec := <-results:
			wantText(t, rec, "A person declined this call")
		case <-ctx.Done():
			t.Fatal("the waiting calls did not finish")
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if maxInflight != maxMCPCallsWaiting {
		t.Errorf("most reads in flight = %d, want %d", maxInflight, maxMCPCallsWaiting)
	}
	if n := f.up.hitCount(); n != 0 {
		t.Errorf("the MCP server got %d call(s), want 0", n)
	}
	if raises != 0 {
		t.Errorf("raises = %d, want 0", raises)
	}
}

func TestKubeApproveEachFullKeyRecoversWhenItsRowsClose(t *testing.T) {
	cp := &scriptCP{}
	h, t1, key := kubeDoor(t, cp)
	seedFullKey(t, t1, key, false)
	n := uuid.New()
	cp.raise = func() uuid.UUID { return n }
	cp.poll = func(id uuid.UUID) types.ApprovalRequest {
		if id == n {
			return row(id, types.ApprovalApproved, "")
		}
		return row(id, types.ApprovalExpired, "")
	}
	if rec := h.tunnelBody(t, http.MethodPatch, holdTarget, holdBody, holdCT); rec.Code != http.StatusOK {
		t.Fatalf("status %d body %s, want the write sent", rec.Code, rec.Body)
	}
	if seen := h.upstreamSaw(); len(seen) != 1 {
		t.Errorf("the API server saw %q, want one write", seen)
	}
	if log := h.log(); !strings.Contains(log, n.String()) {
		t.Errorf("no row names %v:\n%s", n, log)
	}
	wantRaises(t, cp, 1)
	if got := len(t1.pendingOthers(key, uuid.Nil)); got != 0 {
		t.Errorf("%d undecided rows left, want 0", got)
	}
}

// fullKeyNoScript: row rows[7] is a no for the run, the rest are closed, and a raise would be pending.
func fullKeyNoScript(rows []uuid.UUID, n uuid.UUID) func(uuid.UUID) types.ApprovalRequest {
	return func(id uuid.UUID) types.ApprovalRequest {
		switch id {
		case rows[7]:
			return row(id, types.ApprovalDenied, types.ScopeRun)
		case n:
			return row(id, types.ApprovalPending, "")
		}
		return row(id, types.ApprovalExpired, "")
	}
}

func TestKubeApproveEachFullKeyReadsARunNo(t *testing.T) {
	cp := &scriptCP{}
	h, t1, key := kubeDoor(t, cp)
	rows := seedFullKey(t, t1, key, false)
	n := uuid.New()
	cp.raise, cp.poll = func() uuid.UUID { return n }, fullKeyNoScript(rows, n)
	kubeRefusedBy(t, h, rows[7])
	wantRaises(t, cp, 0)
}

func TestHostCallFullKeyReadsARunNo(t *testing.T) {
	cp := &scriptCP{}
	p, buf, t1, key := hostDoor(t, cp)
	rows := seedFullKey(t, t1, key, true)
	n := uuid.New()
	cp.raise, cp.poll = func() uuid.UUID { return n }, fullKeyNoScript(rows, n)
	hostRefusedBy(t, p, buf, rows[7])
	wantRaises(t, cp, 0)
}

func TestMCPApproveEachFullKeyReadsARunNo(t *testing.T) {
	cp := &scriptCP{}
	f, t1, key := mcpDoor(t, cp)
	rows := seedFullKey(t, t1, key, false)
	n := uuid.New()
	cp.raise, cp.poll = func() uuid.UUID { return n }, fullKeyNoScript(rows, n)
	mcpRefusedBy(t, f, rows[7])
	wantRaises(t, cp, 0)
}

func TestMCPCallsReserveRefusesADeniedKey(t *testing.T) {
	var c mcpCalls
	b := uuid.New()
	c.admit("K") // A: admitted to ask, with no current row
	c.admit("K") // B
	c.install("K", b)
	c.update("K", b, apDenied) // B's waiter reads the no
	for i := range 2 {
		if id, ok := c.reserve("K"); id != b || ok {
			t.Errorf("reserve %d = (%v, %v), want the no %v and false", i, id, ok, b)
		}
	}
	if n := c.byKey["K"].raising; n != 0 {
		t.Errorf("raising = %d, want 0: nothing is reserved on a denied key", n)
	}
}

func TestKubeApproveEachFullKeyNoRecordedDuringTheReadRefuses(t *testing.T) {
	cp := &scriptCP{}
	h, t1, key := kubeDoor(t, cp)
	seedFullKey(t, t1, key, false)
	n := uuid.New()
	var no uuid.UUID
	cp.raise = func() uuid.UUID { return n }
	cp.poll = func(id uuid.UUID) types.ApprovalRequest {
		if no == uuid.Nil && id != n {
			no = id
			t1.update(key, id, apDenied) // another waiter records the no while this request reads
		}
		if id == n {
			return row(id, types.ApprovalPending, "")
		}
		return row(id, types.ApprovalExpired, "")
	}
	rec := h.tunnelBody(t, http.MethodPatch, holdTarget, holdBody, holdCT)
	h.mustRefuse(t, "a held write", rec, kubeCallDeclined)
	if no == uuid.Nil {
		t.Fatal("no row was read")
	}
	if log := h.log(); !strings.Contains(log, no.String()) || !strings.Contains(log, ruleSourceKubeAPIApprovalDenied) {
		t.Errorf("the refusal does not name %v:\n%s", no, log)
	}
	wantRaises(t, cp, 0)
}
