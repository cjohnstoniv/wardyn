// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// rawDecisions are the decision bytes of each record of a batch body, as the proxy wrote them.
func rawDecisions(t *testing.T, body []byte) [][]byte {
	t.Helper()
	var b struct {
		Records []struct {
			Decision json.RawMessage `json:"decision"`
		} `json:"records"`
	}
	if err := json.Unmarshal(body, &b); err != nil {
		t.Fatal(err)
	}
	out := make([][]byte, len(b.Records))
	for i, r := range b.Records {
		out[i] = r.Decision
	}
	return out
}

// The single post a batch falls back to sends the flat decision, byte for byte what the batch carried for that
// record, masked, with the relayed mark kept, and adds the record's id and decided time in two headers. The
// first post, a single before any batch, carries its own id and queue time too; a usage post carries neither.
func TestDecisionSinkBatch_SingleFallbackCarriesIdentity(t *testing.T) {
	const secret = "tok-q54-identity-secret"
	key := uuid.New()
	procMaskFor(key, []byte(secret))
	t.Cleanup(func() { procRegistry.Evict(key) })

	// The first answer advertises batches; the batch answer does not, as when a proxy in between drops the header.
	c := newStubCP(t, func(i int, p cpPost) (int, bool) { return http.StatusAccepted, i == 0 })
	s, start := pausedSink(c, 16, "tok")
	for i := range 3 {
		l := hostLog(i)
		if i > 0 {
			l.Request.Relayed = true
			l.Request.Path = "/x?token=" + secret
		}
		s.emit(l)
	}
	start()
	closeSink(t, s)
	posts := c.got()
	if got := shape(posts); got != "s b2 s s" {
		t.Fatalf("posts %q, want %q", got, "s b2 s s")
	}
	if posts[0].hdr.Get(DecisionIDHeader) == "" || posts[0].hdr.Get(DecisionTimeHeader) == "" || posts[0].hdr.Get(DecisionContactHeader) != "" {
		t.Fatalf("the first post, before any batch, carries %v, want its identity and no outage marker", posts[0].hdr)
	}
	raws := rawDecisions(t, posts[1].body)
	for k, single := range posts[2:] {
		rec := posts[1].records[k]
		if got := single.hdr.Get(DecisionIDHeader); got != rec.ID.String() {
			t.Fatalf("record %d: %s = %q, want %s", k, DecisionIDHeader, got, rec.ID)
		}
		at, err := time.Parse(time.RFC3339Nano, single.hdr.Get(DecisionTimeHeader))
		if err != nil || !at.Equal(rec.Time) {
			t.Fatalf("record %d: %s = %q (%v), want %v", k, DecisionTimeHeader, single.hdr.Get(DecisionTimeHeader), err, rec.Time)
		}
		if !bytes.Equal(single.body, raws[k]) {
			t.Fatalf("record %d: the single body differs from the batch's decision bytes:\n%s\n%s", k, single.body, raws[k])
		}
		if bytes.Contains(single.body, []byte(secret)) {
			t.Fatalf("record %d: the single body carries the registered secret: %s", k, single.body)
		}
		if !single.relayed {
			t.Fatalf("record %d: the relayed header was lost", k)
		}
		if single.hdr.Get("Content-Type") != "application/json" {
			t.Fatalf("record %d: content type %q, want the single body's own", k, single.hdr.Get("Content-Type"))
		}
	}
}

// An older control plane decodes a flat decision, ignores what it does not know and never advertises batches
// after its first answer. It keeps each fallen-back decision's content whole, whatever headers the request has.
func TestDecisionSinkBatch_OlderReceiverKeepsDecisionContent(t *testing.T) {
	var mu sync.Mutex
	var got []egress.DecisionLog
	posts := 0
	older := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		posts++
		var d egress.DecisionLog
		if err := types.DecodeOneJSON(r.Body, &d, false); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		got = append(got, d)
		if posts == 1 {
			w.Header().Set(DecisionBatchHeader, strconv.Itoa(MaxDecisionBatch))
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	t.Cleanup(older.Close)
	s, start := pausedSink(&stubCP{srv: older}, 16, "tok")
	want := make([]egress.DecisionLog, 4)
	for i := range want {
		want[i] = hostLog(i)
		want[i].Request.Port = 443 + i
		want[i].Request.Path = "/p" + strings.Repeat("x", i)
		want[i].Decision = egress.Deny
		s.emit(want[i])
	}
	start()
	closeSink(t, s)
	mu.Lock()
	defer mu.Unlock()
	// The batch reads at the older door as one empty decision; every real decision follows it, in order.
	var real []egress.DecisionLog
	for _, d := range got {
		if d.Request.Host != "" {
			real = append(real, d)
		}
	}
	if len(real) != len(want) {
		t.Fatalf("the older door kept %d decisions, want %d", len(real), len(want))
	}
	for i, w := range want {
		g := real[i]
		if g.Request.Host != w.Request.Host || g.Request.Port != w.Request.Port || g.Request.Path != w.Request.Path ||
			g.Decision != w.Decision || g.RuleSource != w.RuleSource {
			t.Fatalf("decision %d: the older door kept %+v, want the host, port, path, decision and rule of %+v", i, g, w)
		}
	}
}

// A usage record is never part of a batch and never carries an identity: it has no row to dedupe.
func TestDecisionSinkBatch_UsagePostCarriesNoIdentity(t *testing.T) {
	c := newStubCP(t, func(i int, p cpPost) (int, bool) { return http.StatusAccepted, i == 0 })
	s, start := pausedSink(c, 16, "tok")
	s.emit(hostLog(0))
	s.emit(hostLog(1))
	usage := hostLog(2)
	usage.Usage = &egress.ModelUsage{CallID: uuid.New(), Vendor: "anthropic", Host: "h2.test"}
	s.emit(usage)
	s.emit(hostLog(3))
	start()
	closeSink(t, s)
	var sawUsage, sawFallback bool
	for _, p := range c.got() {
		hasIdentity := p.hdr.Get(DecisionIDHeader) != "" || p.hdr.Get(DecisionTimeHeader) != ""
		switch {
		case p.single.Usage != nil:
			sawUsage = true
			if hasIdentity {
				t.Fatalf("a usage post carries identity headers: %v", p.hdr)
			}
		case !p.batch && hasIdentity:
			sawFallback = true
		}
	}
	if !sawUsage || !sawFallback {
		t.Fatalf("saw a usage post %v and a fallback post with identity %v; the case proves nothing", sawUsage, sawFallback)
	}
}
