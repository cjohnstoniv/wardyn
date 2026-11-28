// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/adoscope"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// The push_rules.hold_unattended knob (#3926): with "hold", an unattended run's
// review match is held for an approver as on an interactive run; unset or
// "refuse" keeps the refusal it has always had.

// holdUnattendedSpec is reviewSpec with the knob set to v.
func holdUnattendedSpec(holdSeconds int, v string) types.RunPolicySpec {
	spec := reviewSpec(holdSeconds, []string{".github/workflows/**"})
	spec.PushRules.HoldUnattended = v
	return spec
}

// newUnattendedAppLane is newAppLaneHold for an unattended run.
func newUnattendedAppLane(t *testing.T, spec types.RunPolicySpec, state types.ApprovalState) (*Proxy, *bytes.Buffer, *gitBrokerUpstream, *pushCP) {
	t.Helper()
	p, sink, up, cp, _ := newAppLaneHold(t, spec, state)
	p.pushHolds.unattended = true
	return p, sink, up, cp
}

// approveOnceRaised approves the push once its row has been raised.
func approveOnceRaised(cp *pushCP, s types.ApprovalState) {
	go func() {
		for range 400 {
			if n, _ := cp.counts(); n > 0 {
				cp.set(s)
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()
}

// The refusal an unattended run's review match gets today, with the run's id
// replaced by RUN. Unset and "refuse" must answer it byte for byte.
const unattendedRefusalGolden = "00f2\x02wardyn: this push touches paths that need an admin's review, and this run is unattended, " +
	"so nobody can be asked. remove these paths from the push, or run the task interactively so an admin can approve it. " +
	"Paths: .github/workflows/ci.yml\n0156\x01001dunpack refused by Wardyn\n0130ng refs/heads/wardyn/RUN/work wardyn: this push " +
	"touches paths that need an admin's review, and this run is unattended, so nobody can be asked. remove these paths from " +
	"the push, or run the task interactively so an admin can approve it. Paths: .github/workflows/ci.yml\n00000000"

func TestPushHold_UnattendedWithoutKnobUnchanged(t *testing.T) {
	bodies := map[string]string{}
	for _, v := range []string{"", types.HoldUnattendedRefuse} {
		p, sink, up, cp := newUnattendedAppLane(t, holdUnattendedSpec(5, v), types.ApprovalApproved)
		rec := postPush(t, p, string(recordedPush(t, BranchNSPrefix(p.runID)+"work", workflowPush)))
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "ng refs/heads/") || !strings.Contains(rec.Body.String(), "unattended") {
			t.Fatalf("hold_unattended %q: status = %d body %q, want a rejected ref naming the unattended run", v, rec.Code, rec.Body.String())
		}
		if !strings.Contains(sink.String(), `"rule_source":"`+ruleSourceGitPushHeldUnattended+`"`) {
			t.Errorf("hold_unattended %q: decision log = %q, want a %s row", v, sink.String(), ruleSourceGitPushHeldUnattended)
		}
		if raises, polls := cp.counts(); raises != 0 || polls != 0 {
			t.Errorf("hold_unattended %q: raises %d polls %d, want none", v, raises, polls)
		}
		if up.gitHits != 0 {
			t.Errorf("hold_unattended %q: the push reached the forge", v)
		}
		bodies[v] = strings.ReplaceAll(rec.Body.String(), p.runID.String(), "RUN")
	}
	if bodies[""] != bodies[types.HoldUnattendedRefuse] {
		t.Errorf("unset and refuse answer differently:\n unset  %q\n refuse %q", bodies[""], bodies[types.HoldUnattendedRefuse])
	}
	// The same push under a policy that never names the knob is today's answer.
	p, _, _, _ := newUnattendedAppLane(t, reviewSpec(5, []string{".github/workflows/**"}), types.ApprovalApproved)
	rec := postPush(t, p, string(recordedPush(t, BranchNSPrefix(p.runID)+"work", workflowPush)))
	if today := strings.ReplaceAll(rec.Body.String(), p.runID.String(), "RUN"); today != bodies[""] {
		t.Errorf("the knob changed today's refusal:\n today %q\n unset %q", today, bodies[""])
	}
	if bodies[""] != unattendedRefusalGolden {
		t.Errorf("refusal =\n %q\nwant today's\n %q", bodies[""], unattendedRefusalGolden)
	}
}

func TestPushHold_UnattendedKnobHolds(t *testing.T) {
	t.Run("approve forwards the bytes unchanged", func(t *testing.T) {
		p, sink, up, cp := newUnattendedAppLane(t, holdUnattendedSpec(5, types.HoldUnattendedHold), types.ApprovalPending)
		body := recordedPush(t, BranchNSPrefix(p.runID)+"work", workflowPush)
		approveOnceRaised(cp, types.ApprovalApproved)
		if rec := postPush(t, p, string(body)); rec.Code != http.StatusOK {
			t.Fatalf("status = %d body %q, want 200", rec.Code, rec.Body.String())
		}
		if !bytes.Equal(up.gitBody, body) {
			t.Errorf("the forge received %d bytes, want the %d held bytes verbatim", len(up.gitBody), len(body))
		}
		if kinds, raises := cp.raised(); len(raises) != 1 || kinds[0] != string(types.ApprovalPushContent) {
			t.Errorf("raises = %d kinds %v, want one push_content", len(raises), kinds)
		}
		if strings.Contains(sink.String(), ruleSourceGitPushHeldUnattended) {
			t.Errorf("a held push wrote the unattended refusal: %q", sink.String())
		}
	})
	t.Run("deny refuses", func(t *testing.T) {
		p, sink, up, cp := newUnattendedAppLane(t, holdUnattendedSpec(5, types.HoldUnattendedHold), types.ApprovalDenied)
		rec := postPush(t, p, string(recordedPush(t, BranchNSPrefix(p.runID)+"work", workflowPush)))
		// An unattended run's refusal is written in git's own terms.
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "ng refs/heads/") || !strings.Contains(rec.Body.String(), "denied") {
			t.Fatalf("status = %d body %q, want a rejected ref naming the denial", rec.Code, rec.Body.String())
		}
		if raises, _ := cp.counts(); raises != 1 {
			t.Errorf("raises = %d, want 1", raises)
		}
		if !strings.Contains(sink.String(), `"rule_source":"`+ruleSourceGitPushHeld+`"`) || up.gitHits != 0 {
			t.Errorf("decision log %q / forge hits %d, want a %s row and no forward", sink.String(), up.gitHits, ruleSourceGitPushHeld)
		}
	})
}

func TestPushHold_UnattendedTimeoutLeavesPending(t *testing.T) {
	shortPushHolds(t)
	p, _, up, cp := newUnattendedAppLane(t, holdUnattendedSpec(1, types.HoldUnattendedHold), types.ApprovalPending)
	body := recordedPush(t, BranchNSPrefix(p.runID)+"work", workflowPush)
	rec := postPush(t, p, string(body))
	if !strings.Contains(rec.Body.String(), "nobody decided") ||
		!strings.Contains(rec.Body.String(), "once it is approved, push the same commits again") {
		t.Fatalf("status = %d body %q, want the timeout with the unattended remedy", rec.Code, rec.Body.String())
	}
	if up.gitHits != 0 {
		t.Fatal("a timed-out push reached the forge")
	}
	cp.set(types.ApprovalApproved)
	if rec = postPush(t, p, string(body)); rec.Code != http.StatusOK || !bytes.Equal(up.gitBody, body) {
		t.Fatalf("retry after a late approval: status = %d body %q, want 200 and the bytes forwarded", rec.Code, rec.Body.String())
	}
	if raises, _ := cp.counts(); raises != 1 {
		t.Errorf("raises = %d, want 1: the retry must rejoin the pending row", raises)
	}
	cp.mu.Lock()
	defer cp.mu.Unlock()
	if len(cp.rejoins) != 1 || cp.rejoins[0] != cp.id {
		t.Errorf("rejoins = %v, want one naming %s", cp.rejoins, cp.id)
	}
}

func TestPushHold_UnattendedTimeoutWritesToGit(t *testing.T) {
	shortPushHolds(t)
	p, sink, up, _, _ := newEntraLane(t, holdUnattendedSpec(1, types.HoldUnattendedHold), types.ApprovalPending, adoscope.CapCodeWrite)
	p.pushHolds.unattended = true
	rec := postEntraPush(t, p, recordedPush(t, BranchNSPrefix(p.runID)+"work", workflowPush))
	// git prints a rejected ref's reason, not a 403's body.
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "ng refs/heads/") || !strings.Contains(rec.Body.String(), "nobody decided") ||
		!strings.Contains(rec.Body.String(), "once it is approved, push the same commits again") {
		t.Fatalf("status = %d body %q, want a rejected ref naming the timeout and what happens next", rec.Code, rec.Body.String())
	}
	if !strings.Contains(sink.String(), `"rule_source":"`+ruleSourceGitPushHeld+`"`) || up.gitHits != 0 {
		t.Errorf("decision log %q / forge hits %d, want a %s row and no forward", sink.String(), up.gitHits, ruleSourceGitPushHeld)
	}
}

func TestCompilePushRules_HoldUnattended(t *testing.T) {
	for v, want := range map[string]bool{"": false, types.HoldUnattendedRefuse: false, types.HoldUnattendedHold: true} {
		rs := compilePushRules(holdUnattendedSpec(5, v).PushRules)
		if rs == nil || rs.holdUnattended != want {
			t.Errorf("hold_unattended %q: compiled %+v, want holdUnattended %v", v, rs, want)
		}
	}
	// The knob is no content rule: alone it turns no push inspection on.
	if rs := compilePushRules(&types.PushRulesSpec{HoldUnattended: types.HoldUnattendedHold}); rs != nil {
		t.Errorf("a spec with only hold_unattended compiled to %+v, want nil", rs)
	}
}

func TestPushHold_UnattendedKnobHoldsThroughARuleSet(t *testing.T) {
	lane := func(t *testing.T, v string, state types.ApprovalState) (*Proxy, *bytes.Buffer, *gitBrokerUpstream, *pushCP, []byte) {
		t.Helper()
		up := newPATBrokerUpstream(t, "pat-token", "oauth2")
		// No policy push_rules: the rules come only from the entry's set.
		p, sink := newPATBrokerProxySpec(t, types.RunPolicySpec{},
			map[string]PATGrant{prSetsServerHost: {GrantID: uuid.New(), Username: "oauth2"}}, upstreamAddr(up.srv))
		p.pushSets = []types.PushRuleSet{{
			Provider: string(types.GitProviderAzureDevOps), Host: prSetsServerHost, Org: "coll", BasePath: "/tfs",
			Rules: types.PushRulesSpec{RequireReviewPaths: []string{".github/workflows/**"}, HoldSeconds: 5, HoldUnattended: v},
		}}
		p.pushHolds.unattended = true
		cp := newPushCP(t, state)
		cp.wire(t, p)
		return p, sink, up, cp, recordedPush(t, "refs/heads/main", map[string]string{".github/workflows/ci.yml": "on: push\n"})
	}
	send := func(t *testing.T, p *Proxy, body []byte) *httptest.ResponseRecorder {
		t.Helper()
		rec := httptest.NewRecorder()
		p.ServeHTTP(rec, mustLocalReq(t, http.MethodPost, "/wardyn/git/"+prSetsServerHost+"/tfs/coll/proj/_git/app/git-receive-pack", bytes.NewReader(body)))
		return rec
	}
	t.Run("hold", func(t *testing.T) {
		p, _, up, cp, body := lane(t, types.HoldUnattendedHold, types.ApprovalPending)
		approveOnceRaised(cp, types.ApprovalApproved)
		if rec := send(t, p, body); rec.Code != http.StatusOK || !bytes.Equal(up.gitBody, body) {
			t.Fatalf("status = %d body %q, want 200 and the bytes forwarded", rec.Code, rec.Body.String())
		}
		if raises, _ := cp.counts(); raises != 1 {
			t.Errorf("raises = %d, want 1", raises)
		}
	})
	t.Run("unset refuses as today", func(t *testing.T) {
		p, sink, up, cp, body := lane(t, "", types.ApprovalApproved)
		send(t, p, body)
		if raises, _ := cp.counts(); raises != 0 || up.gitHits != 0 || !strings.Contains(sink.String(), ruleSourceGitPushHeldUnattended) {
			t.Errorf("raises %d hits %d log %q, want no raise, no forward and a %s row", raises, up.gitHits, sink.String(), ruleSourceGitPushHeldUnattended)
		}
	})
}

// A large push whose hold times out, approved while nobody polls, is asked to resend exactly once, then goes through.
func TestPushHold_LargeTimeoutThenLateApprovalResendsOnce(t *testing.T) {
	shortPushHolds(t)
	p, _, up, cp := newUnattendedAppLane(t, holdUnattendedSpec(1, types.HoldUnattendedHold), types.ApprovalPending)
	body := heldPushOf(t, p, 2<<20)
	if rec := postPush(t, p, string(body)); !strings.Contains(rec.Body.String(), "nobody decided") || up.gitHits != 0 {
		t.Fatalf("timeout: status %d, %d forwards, body %q; want the timeout and nothing forwarded", rec.Code, up.gitHits, rec.Body)
	}
	cp.set(types.ApprovalApproved)
	rec := postPush(t, p, string(body))
	if !strings.Contains(rec.Body.String(), "push the same commits again") || up.gitHits != 0 || len(up.gitBody) != 0 {
		t.Fatalf("after approval: status %d, %d forwards, %d bytes, body %q; want one resend request and zero bytes forwarded", rec.Code, up.gitHits, len(up.gitBody), rec.Body)
	}
	raises, _ := cp.counts()
	if rec = postPush(t, p, string(body)); rec.Code != http.StatusOK || up.gitHits != 1 || !bytes.Equal(up.gitBody, body) {
		t.Fatalf("resend: status %d, %d forwards, %d of %d bytes; want it forwarded whole, once", rec.Code, up.gitHits, len(up.gitBody), len(body))
	}
	if again, _ := cp.counts(); again != raises {
		t.Errorf("the resend asked again (%d raises, want %d)", again, raises)
	}
}
