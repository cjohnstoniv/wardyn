// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"bytes"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// heldPushCharge is how many bytes are charged to p's inspection budget now.
func heldPushCharge(p *Proxy) int64 {
	b := p.scan.init()
	free, most := int64(0), b.limit
	for free < most {
		mid := (free + most + 1) / 2
		if b.retained.TryAcquire(mid) {
			b.retained.Release(mid)
			free = mid
		} else {
			most = mid - 1
		}
	}
	return b.limit - free
}

// heldPushOf is a recorded push of a workflow file, which the review rule holds, beside size incompressible bytes.
func heldPushOf(t *testing.T, p *Proxy, size int) []byte {
	t.Helper()
	return pushOfSize(t, p, ".github/workflows/ci.yml", size)
}

// pushOfSize is a recorded push of file and size bytes no pack compresses.
func pushOfSize(t *testing.T, p *Proxy, file string, size int) []byte {
	t.Helper()
	blob := make([]byte, size)
	_, _ = rand.NewChaCha8([32]byte{4, 0, 7}).Read(blob)
	return recordedPush(t, BranchNSPrefix(p.runID)+"work", map[string]string{file: "on: push\n", "data.bin": string(blob)})
}

// TestHeldPushGivesBackItsBufferWhileHeld: a push held for review that is larger than a hold keeps in memory is
// not charged to the run's inspection budget while it waits, so the run's LLM inspection keeps its room. Once
// approved, the push is refused with a message git prints, saying to push the same commits again, and that push
// is forwarded whole without a second question.
func TestHeldPushGivesBackItsBufferWhileHeld(t *testing.T) {
	p, _, up, cp, _ := newAppLaneHold(t, reviewSpec(30, []string{".github/workflows/**"}), types.ApprovalPending)
	body := heldPushOf(t, p, 2<<20)
	got := make(chan *httptest.ResponseRecorder, 1)
	go func() { got <- postPush(t, p, string(body)) }()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if raises, polls := cp.counts(); raises == 1 && polls >= 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the push was never held")
		}
	}
	if n := heldPushCharge(p); n != 0 {
		t.Errorf("%d bytes stay charged to the run's inspection budget while a %d-byte push is held, want 0", n, len(body))
	}
	cp.set(types.ApprovalApproved)
	rec := <-got
	if up.gitHits != 0 || !strings.Contains(rec.Body.String(), "push the same commits again") {
		t.Fatalf("the approved push: status %d, %d forwards, body %q; want it refused, saying to push again", rec.Code, up.gitHits, rec.Body)
	}
	raises, _ := cp.counts()
	if rec := postPush(t, p, string(body)); rec.Code != http.StatusOK || !bytes.Equal(up.gitBody, body) {
		t.Fatalf("pushed again: status %d, the forge got %d of %d bytes; want it forwarded whole", rec.Code, len(up.gitBody), len(body))
	}
	if again, _ := cp.counts(); again != raises {
		t.Errorf("pushing the approved commits again asked again (%d raises, want %d)", again, raises)
	}
	if n := heldPushCharge(p); n != 0 {
		t.Errorf("%d bytes still charged after the push was forwarded", n)
	}
}

// gatedApproval is the control plane's approval API with each kind of call held until the test lets it
// through: the raise (a POST) and the status read (a GET) wait separately, and announce themselves first.
type gatedApproval struct {
	raiseIn, pollIn chan struct{} // a call has arrived
	raiseGo, pollGo chan struct{} // closed to let the calls through
	releaseRaise    sync.Once
	releasePoll     sync.Once
	backend         http.Handler
}

func newGatedApproval(t *testing.T, cp *pushCP, p *Proxy) *gatedApproval {
	t.Helper()
	g := &gatedApproval{
		raiseIn: make(chan struct{}, 8), pollIn: make(chan struct{}, 8),
		raiseGo: make(chan struct{}), pollGo: make(chan struct{}),
		backend: cp.srv.Config.Handler,
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		in, gate := g.pollIn, g.pollGo
		if r.Method == http.MethodPost {
			in, gate = g.raiseIn, g.raiseGo
		}
		select {
		case in <- struct{}{}:
		default:
		}
		select {
		case <-gate:
		case <-r.Context().Done():
			return
		}
		g.backend.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	p.approval = newApprovalClient(srv.URL, newTokenSource("tok"), p.runID, srv.Client())
	t.Cleanup(func() { g.letRaise(); g.letPoll() })
	return g
}

func (g *gatedApproval) letRaise() { g.releaseRaise.Do(func() { close(g.raiseGo) }) }
func (g *gatedApproval) letPoll()  { g.releasePoll.Do(func() { close(g.pollGo) }) }

func waitForCall(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(10 * time.Second):
		t.Fatalf("never reached: %s", what)
	}
}

// TestHeldPushReleasesItsChargeBeforeApprovalIO: a push larger than a hold keeps is not charged to the run's
// inspection budget while its approval is being raised, nor while the first status read is out, even when the
// approval is already granted. That approval is answered by a request to push again, with nothing forwarded;
// the matching resend is then forwarded once, without a second question.
func TestHeldPushReleasesItsChargeBeforeApprovalIO(t *testing.T) {
	p, sink, up, cp, _ := newAppLaneHold(t, reviewSpec(30, []string{".github/workflows/**"}), types.ApprovalApproved)
	g := newGatedApproval(t, cp, p)
	body := heldPushOf(t, p, 2<<20)
	got := make(chan *httptest.ResponseRecorder, 1)
	go func() { got <- postPush(t, p, string(body)) }()

	waitForCall(t, g.raiseIn, "the approval raise")
	if n := heldPushCharge(p); n != 0 {
		t.Errorf("%d bytes stay charged while the approval is being raised, want 0", n)
	}
	g.letRaise()
	waitForCall(t, g.pollIn, "the first status read")
	if n := heldPushCharge(p); n != 0 {
		t.Errorf("%d bytes stay charged during the first status read, want 0", n)
	}
	g.letPoll()
	var rec *httptest.ResponseRecorder
	select {
	case rec = <-got:
	case <-time.After(10 * time.Second):
		t.Fatal("the push never got an answer")
	}
	if up.gitHits != 0 || !strings.Contains(rec.Body.String(), "push the same commits again") {
		t.Fatalf("the immediately approved push: status %d, %d forwards, body %q; want a request to push again and nothing forwarded", rec.Code, up.gitHits, rec.Body)
	}
	if n := heldPushCharge(p); n != 0 {
		t.Errorf("%d bytes charged after the resend request, want 0", n)
	}
	// Nobody said no, so the row is not the one an admin's deny or a held-queue refusal writes.
	if log := sink.String(); !strings.Contains(log, `"rule_source":"`+ruleSourceGitPushHeldResend+`"`) ||
		strings.Contains(log, `"rule_source":"`+ruleSourceGitPushHeld+`"`) {
		t.Errorf("decision log %q, want a %s row and no %s row", log, ruleSourceGitPushHeldResend, ruleSourceGitPushHeld)
	}
	raises, _ := cp.counts()
	if rec := postPush(t, p, string(body)); rec.Code != http.StatusOK || !bytes.Equal(up.gitBody, body) || up.gitHits != 1 {
		t.Fatalf("the resend: status %d, %d forwards, the forge got %d of %d bytes; want it forwarded whole, once", rec.Code, up.gitHits, len(up.gitBody), len(body))
	}
	if again, _ := cp.counts(); again != raises {
		t.Errorf("the resend asked again (%d raises, want %d)", again, raises)
	}
}
