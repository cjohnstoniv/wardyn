// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package egress

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
)

// TestCountsAsActivity_Matrix pins the one rule every ingest path shares: only an allowed decision is the
// run doing something. A refusal, a hold, a model call's token counts and the toolgate's poll of the request
// it is blocked on are not. A brokered allow (a credential mint, a recording) is a real allowed request.
func TestCountsAsActivity_Matrix(t *testing.T) {
	cases := []struct {
		name string
		d    DecisionLog
		want bool
	}{
		{"policy allow", DecisionLog{Decision: Allow, RuleSource: "policy:allowlist"}, true},
		{"allow with no rule source", DecisionLog{Decision: Allow}, true},
		{"site-config internal host allow", DecisionLog{Decision: Allow, RuleSource: "site-config:internal-host"}, true},
		{"brokered mint allow", DecisionLog{Decision: Allow, RuleSource: "brokered:mint"}, true},
		{"brokered recording allow", DecisionLog{Decision: Allow, RuleSource: "brokered:recording"}, true},
		{"brokered scan-result allow", DecisionLog{Decision: Allow, RuleSource: "brokered:scan-result"}, true},
		{"brokered sso-token allow", DecisionLog{Decision: Allow, RuleSource: "brokered:sso-token"}, true},
		{"approvals poll allow", DecisionLog{Decision: Allow, RuleSource: "brokered:approvals"}, false},
		{"approvals poll deny", DecisionLog{Decision: Deny, RuleSource: "brokered:approvals"}, false},
		{"upstream-proxy start-up allow", DecisionLog{Decision: Allow, RuleSource: "builtin:upstream-proxy"}, false},
		{"upstream-proxy start-up allow, relayed", DecisionLog{Request: Request{Relayed: true}, Decision: Allow, RuleSource: "builtin:upstream-proxy"}, false},
		{"policy deny", DecisionLog{Decision: Deny, RuleSource: "policy:denied"}, false},
		{"builtin deny", DecisionLog{Decision: Deny, RuleSource: "builtin:private-ip"}, false},
		{"dial failed deny", DecisionLog{Decision: Deny, RuleSource: "builtin:dial-failed"}, false},
		{"reauth timeout deny", DecisionLog{Decision: Deny, RuleSource: "credential:reauth-timeout"}, false},
		{"first-use hold", DecisionLog{Decision: Pending, RuleSource: "policy:first-use"}, false},
		{"relayed allow", DecisionLog{Request: Request{Relayed: true}, Decision: Allow, RuleSource: "policy:allowlist"}, false},
		{"relayed deny", DecisionLog{Request: Request{Relayed: true}, Decision: Deny, RuleSource: "policy:denied"}, false},
		{"agent-listener allow", DecisionLog{Request: Request{Relayed: false}, Decision: Allow, RuleSource: "policy:allowlist"}, true},
		{"model usage row", DecisionLog{Decision: Allow, RuleSource: "llm:usage", Usage: &ModelUsage{}}, false},
		{"empty decision", DecisionLog{RuleSource: "policy:allowlist"}, false},
	}
	for _, c := range cases {
		if got := CountsAsActivity(c.d); got != c.want {
			t.Errorf("%s: CountsAsActivity = %v, want %v", c.name, got, c.want)
		}
	}
}

// TestCountsAsActivityFor_IgnoredHosts: an allowed request to a host on the ignore list is not activity, by
// the same exact-or-wildcard match the policy's domain lists use. A refusal never counts, listed or not, and
// an empty list changes nothing.
func TestCountsAsActivityFor_IgnoredHosts(t *testing.T) {
	allow := func(host string) DecisionLog {
		return DecisionLog{Request: Request{Host: host}, Decision: Allow, RuleSource: "policy:allowlist"}
	}
	ignore := []string{"mask.icloud.com", "*.apple.com"}
	for _, c := range []struct {
		name   string
		d      DecisionLog
		ignore []string
		want   bool
	}{
		{"listed host", allow("mask.icloud.com"), ignore, false},
		{"listed host, any case and a trailing dot", allow("MASK.iCloud.com."), ignore, false},
		{"wildcard match", allow("gdmf.apple.com"), ignore, false},
		{"the wildcard's apex is not covered", allow("apple.com"), ignore, true},
		{"a host that only shares a suffix", allow("notmask.icloud.com"), ignore, true},
		{"unlisted host", allow("github.com"), ignore, true},
		{"empty list", allow("mask.icloud.com"), nil, true},
		{"refusal of a listed host", DecisionLog{Request: Request{Host: "mask.icloud.com"}, Decision: Deny, RuleSource: "policy:denied"}, ignore, false},
		{"approvals poll", DecisionLog{Request: Request{Host: "github.com"}, Decision: Allow, RuleSource: "brokered:approvals"}, ignore, false},
	} {
		if got := CountsAsActivityFor(c.d, c.ignore); got != c.want {
			t.Errorf("%s: CountsAsActivityFor = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestCountsAsActivity_CallEndIsNot(t *testing.T) {
	if CountsAsActivity(DecisionLog{Decision: CallEnded, RuleSource: "policy:allowlist"}) {
		t.Fatal("a call-end record counted as activity")
	}
}

// A git transfer row is a request's byte counts, written after its allow row: the allow is the activity, the
// counts are not a second request.
func TestCountsAsActivity_GitTransferIsNot(t *testing.T) {
	d := DecisionLog{Decision: Allow, RuleSource: "brokered:git", GitTransfer: &GitTransfer{BytesOut: 1, BytesIn: 2, Ending: GitTransferComplete}}
	if CountsAsActivity(d) {
		t.Fatal("a git transfer row counted as activity")
	}
	d.GitTransfer = nil
	if !CountsAsActivity(d) {
		t.Fatal("the same allow without counts stopped counting as activity")
	}
}

func TestCountsAsActivity_OTLPExportIsNot(t *testing.T) {
	if CountsAsActivity(DecisionLog{Decision: Allow, RuleSource: RuleSourceOTLP}) {
		t.Fatal("a span export counted as activity")
	}
	if !CountsAsActivity(DecisionLog{Decision: Allow, RuleSource: "brokered:mint"}) {
		t.Fatal("a brokered allow stopped counting as activity")
	}
}

// An older control plane drops the keys it does not know and writes "egress." + the decision, so a call-end
// record must read there as egress.call.end and never as activity.
func TestOlderReaderSeesCallEndNotAllow(t *testing.T) {
	at := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	ans := at.Add(time.Second)
	d := DecisionLog{
		Request:    Request{RunID: uuid.New(), Host: "api.example.com", Port: 443, Method: "POST", Time: at},
		Decision:   CallEnded,
		RuleSource: "policy:allowlist",
		SpanID:     "00f067aa0ba902b7",
		Call: &CallEnd{SpanID: "00f067aa0ba902b7", Context: CallContextRun, StartedAt: at, SentAt: at, AnsweredAt: &ans,
			EndedAt: ans, Status: 200, Ending: CallEndingComplete, Usage: &ModelUsage{Model: "m", Input: 1}},
	}
	b, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	if _, ok := m["call"]; !ok {
		t.Fatalf("call-end record has no call key: %s", b)
	}
	delete(m, "call")
	delete(m, "span_id")
	b, _ = json.Marshal(m)
	var old DecisionLog
	if err := json.Unmarshal(b, &old); err != nil {
		t.Fatal(err)
	}
	if got := "egress." + string(old.Decision); got != "egress.call.end" {
		t.Fatalf("audit action = %q, want egress.call.end", got)
	}
	if CountsAsActivity(old) {
		t.Fatal("the older reader's view of a call-end record counts as activity")
	}
}
