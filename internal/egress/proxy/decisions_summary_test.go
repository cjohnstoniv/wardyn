// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// summaryOf is the id and count of a drop summary a post carried, whether it came alone or in a batch.
func summaryOf(p cpPost) (id string, n string, ok bool) {
	const prefix = "egress:dropped-decisions-"
	if p.batch {
		for _, r := range p.records {
			if c, found := strings.CutPrefix(r.Decision.RuleSource, prefix); found {
				return r.ID.String(), c, true
			}
		}
		return "", "", false
	}
	c, found := strings.CutPrefix(p.single.RuleSource, prefix)
	return p.hdr.Get(DecisionIDHeader), c, found
}

// TestDecisionSink_SummaryKeepsItsIdUntilAcknowledged: a control plane that stored a drop summary and lost its
// answer is sent the same summary again, with the same id and the same count, however many decisions were dropped
// meanwhile, so it holds the one row it has. The drops since go into the next summary, under an id of its own.
func TestDecisionSink_SummaryKeepsItsIdUntilAcknowledged(t *testing.T) {
	var mu sync.Mutex
	stored := map[string]string{} // id -> count, as a door that holds a record it already has
	c := newStubCP(t, func(i int, p cpPost) (int, bool) {
		if id, n, ok := summaryOf(p); ok {
			mu.Lock()
			if _, held := stored[id]; !held {
				stored[id] = n
			}
			mu.Unlock()
		}
		if i == 0 {
			return http.StatusBadGateway, false // stored, and the answer is lost
		}
		return http.StatusAccepted, false
	})
	s, _ := pausedSink(c, 4, "tok")
	s.dropped.Store(7)
	s.reportDropped(&s.reported)
	if s.reported != 0 {
		t.Fatalf("reported %d after an unacknowledged summary, want 0", s.reported)
	}
	s.dropped.Store(10) // three more drops before the retry
	s.reportDropped(&s.reported)
	// One pass sends the pending summary of 7 again and then the summary of the 3 dropped since, so a close whose
	// first report failed leaves nothing unreported.
	if s.reported != 10 {
		t.Fatalf("reported %d after the pass, want 10: the 7, then the 3 dropped since", s.reported)
	}
	posts := c.got()
	if len(posts) != 3 {
		t.Fatalf("%d posts, want 3 (the lost one, its retry, the later drops)", len(posts))
	}
	first, n1, _ := summaryOf(posts[0])
	second, n2, _ := summaryOf(posts[1])
	third, n3, _ := summaryOf(posts[2])
	if first == "" || first != second || n1 != "7" || n2 != "7" {
		t.Fatalf("the retry carried id %q count %q, want the original id %q and count 7", second, n2, first)
	}
	if third == first || n3 != "3" {
		t.Fatalf("the later drops went as id %q count %q, want an id of their own and count 3", third, n3)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(stored) != 2 || stored[first] != "7" {
		t.Fatalf("the door holds %v, want the one summary of 7 and the one of 3", stored)
	}
}

// TestDecisionSinkBatch_SummaryKeepsItsIdAcrossFailedBatches: a batch that carried the summary and was never
// taken leaves it pending, and the next report of it, in a batch or alone at close, has the same id and count.
func TestDecisionSinkBatch_SummaryKeepsItsIdAcrossFailedBatches(t *testing.T) {
	fastBackoff(t)
	c := newStubCP(t, func(_ int, p cpPost) (int, bool) {
		if p.batch {
			return http.StatusServiceUnavailable, true // never taken: counted dropped after the last attempt
		}
		return http.StatusAccepted, true
	})
	s, start := pausedSink(c, 16, "tok")
	s.batchMax.Store(MaxDecisionBatch)
	s.dropped.Store(7)
	s.emit(hostLog(1))
	s.emit(hostLog(2))
	start()
	closeSink(t, s)
	var ids []string
	for _, p := range c.got() {
		if id, n, ok := summaryOf(p); ok && n == "7" {
			ids = append(ids, id)
		}
	}
	if len(ids) < 2 {
		t.Fatalf("the summary of 7 was posted %d times, want the batch's attempts and then once alone", len(ids))
	}
	for _, id := range ids {
		if id != ids[0] {
			t.Fatalf("the summary of 7 went under ids %v, want one id", ids)
		}
	}
	// The two records the failed batch dropped are the next summary's, under another id, and reported.
	if s.reported != 9 {
		t.Fatalf("reported %d, want 9: the 7, then the 2 the failed batch dropped", s.reported)
	}
}

// TestDecisionSinkBatch_SingleFallbackCarriesTheOutageMarker: a record queued while the control plane could not be
// reached keeps its marker and its age on the single post it falls back to, in headers, and its body stays the
// flat decision an older door reads as before; a record queued with the control plane in reach carries none.
func TestDecisionSinkBatch_SingleFallbackCarriesTheOutageMarker(t *testing.T) {
	c := newStubCP(t, func(_ int, p cpPost) (int, bool) {
		if p.batch {
			return http.StatusBadGateway, false // no batch header: each record is posted again alone
		}
		return http.StatusAccepted, false
	})
	s, start := pausedSink(c, 16, "tok")
	s.batchMax.Store(MaxDecisionBatch)
	s.lastOK.Store(time.Now().Add(-90 * time.Second).UnixNano())
	s.failing.Store(true)
	s.emit(hostLog(1)) // decided in the outage
	s.failing.Store(false)
	s.emit(hostLog(2)) // decided with the control plane in reach
	start()
	closeSink(t, s)
	byHost := map[string]cpPost{}
	for _, p := range c.got() {
		if !p.batch {
			byHost[p.single.Request.Host] = p
		}
	}
	lost, reached := byHost["h1.test"], byHost["h2.test"]
	if lost.hdr.Get(DecisionContactHeader) != DecisionContactLost {
		t.Fatalf("the outage record's single post has contact %q, want %q", lost.hdr.Get(DecisionContactHeader), DecisionContactLost)
	}
	if age, err := strconv.ParseInt(lost.hdr.Get(DecisionContactAgeHeader), 10, 64); err != nil || age < 89 || age > 120 {
		t.Fatalf("the outage record's age is %q, want about 90 seconds", lost.hdr.Get(DecisionContactAgeHeader))
	}
	if lost.hdr.Get(DecisionIDHeader) == "" {
		t.Fatal("the outage record's single post carries no id")
	}
	if reached.hdr.Get(DecisionIDHeader) == "" || reached.hdr.Get(DecisionContactHeader) != "" || reached.hdr.Get(DecisionContactAgeHeader) != "" {
		t.Fatalf("the record decided with the control plane in reach has headers %v, want its id and no marker", reached.hdr)
	}
	// An older door reads the body as one decision with unknown fields allowed: the marker is not in the body.
	var d egress.DecisionLog
	if err := types.DecodeOneJSON(bytes.NewReader(lost.body), &d, false); err != nil || d.Request.Host != "h1.test" || bytes.Contains(lost.body, []byte("cp_contact")) {
		t.Fatalf("the single post's body is not the flat decision: %v %s", err, lost.body)
	}
	if _, err := uuid.Parse(lost.hdr.Get(DecisionIDHeader)); err != nil {
		t.Fatal(err)
	}
}

// TestMaskDecisionBytes_FollowsTheRegistry: the masker every decision shares is rebuilt when a secret is added or a
// key is evicted, and not before, and it still masks a JSON-escaped secret.
func TestMaskDecisionBytes_FollowsTheRegistry(t *testing.T) {
	key := uuid.New()
	t.Cleanup(func() { procRegistry.Evict(key) })
	first, second := "summary-first-secret-01", "summary-sec\"ond-secret-02"
	line := func(v string) []byte {
		b, _ := json.Marshal(v)
		return []byte(`{"path":` + string(b) + `}`)
	}
	if got := maskDecisionBytes(line(first)); !bytes.Contains(got, []byte(first)) {
		t.Fatalf("an unregistered value was masked: %s", got)
	}
	procMaskFor(key, []byte(first))
	if got := maskDecisionBytes(line(first)); bytes.Contains(got, []byte(first)) {
		t.Fatalf("a registered secret survived: %s", got)
	}
	procMaskFor(key, []byte(second))
	if got := maskDecisionBytes(line(second)); strings.Contains(string(got), "ond-secret-02") {
		t.Fatalf("a secret registered after the masker was built, with a quote in it, survived: %s", got)
	}
	procRegistry.Evict(key)
	if got := maskDecisionBytes(line(first)); !bytes.Contains(got, []byte(first)) {
		t.Fatalf("an evicted key's secret is still masked: %s", got)
	}
}

// TestDecisionSink_SummariesDoNotStarveTheQueue: while a summary is in flight more decisions are dropped, as under
// a sustained overload. A pass reports the pending summary and one catch-up and then returns to the decision the
// worker holds, so that decision is posted, and close still leaves the pass bounded.
func TestDecisionSink_SummariesDoNotStarveTheQueue(t *testing.T) {
	var s *decisionSink
	c := newStubCP(t, func(_ int, p cpPost) (int, bool) {
		if _, _, ok := summaryOf(p); ok {
			s.dropped.Add(1) // each summary completes with more drops behind it
		}
		return http.StatusAccepted, false // single posts only
	})
	var start func()
	s, start = pausedSink(c, 4, "tok")
	s.dropped.Store(3)
	s.emit(hostLog(1))
	start()
	waitFor := func() (before int) {
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			summaries := 0
			for _, p := range c.got() {
				if _, _, ok := summaryOf(p); ok {
					summaries++
					continue
				}
				if p.single.Request.Host == "h1.test" {
					return summaries
				}
			}
			time.Sleep(time.Millisecond)
		}
		t.Fatal("the queued decision was never posted: summaries starve the worker")
		return 0
	}
	if before := waitFor(); before > 2 {
		t.Fatalf("%d summaries went before the queued decision, want at most 2 (the pending one and one catch-up)", before)
	}
	closeSink(t, s)
	if s.reported < 3 {
		t.Fatalf("reported %d, want at least the first 3 drops", s.reported)
	}
}

// singlePosts is the single posts a stub received, by request host.
func singlePosts(c *stubCP) map[string]cpPost {
	byHost := map[string]cpPost{}
	for _, p := range c.got() {
		if !p.batch {
			byHost[p.single.Request.Host] = p
		}
	}
	return byHost
}

// wantMarked fails unless p carries an id and, when lost is set, the outage marker; and none when it is not.
func wantMarked(t *testing.T, name string, p cpPost, lost bool) {
	t.Helper()
	if p.hdr.Get(DecisionIDHeader) == "" || p.hdr.Get(DecisionTimeHeader) == "" {
		t.Fatalf("%s: the single post carries no identity: %v", name, p.hdr)
	}
	if got := p.hdr.Get(DecisionContactHeader); (got == DecisionContactLost) != lost || (!lost && got != "") {
		t.Fatalf("%s: contact header %q, want lost=%v", name, got, lost)
	}
	if lost && p.hdr.Get(DecisionContactAgeHeader) == "" {
		t.Fatalf("%s: no contact age", name)
	}
}

// TestDecisionSink_SingleModeKeepsTheQueueMetadata: a decision queued in an outage, before any answer said the
// control plane takes batches, goes out alone with its id, time and outage marker, as a decision queued with the
// control plane in reach goes with its identity and no marker. A usage record keeps its own contract: no identity.
func TestDecisionSink_SingleModeKeepsTheQueueMetadata(t *testing.T) {
	c := newStubCP(t, func(int, cpPost) (int, bool) { return http.StatusAccepted, false })
	s, start := pausedSink(c, 16, "tok")
	s.lastOK.Store(time.Now().Add(-30 * time.Second).UnixNano())
	s.failing.Store(true)
	s.emit(hostLog(1))
	s.failing.Store(false)
	s.emit(hostLog(2))
	usage := hostLog(3)
	usage.Usage = &egress.ModelUsage{CallID: uuid.New(), Vendor: "v", Host: "h3.test"}
	s.emit(usage)
	start()
	closeSink(t, s)
	got := singlePosts(c)
	wantMarked(t, "queued in the outage", got["h1.test"], true)
	wantMarked(t, "queued with the control plane in reach", got["h2.test"], false)
	if u := got["h3.test"]; u.hdr.Get(DecisionIDHeader) != "" || u.hdr.Get(DecisionContactHeader) != "" {
		t.Fatalf("the usage record carries queue metadata: %v", u.hdr)
	}
}

// TestDecisionSinkBatch_ModeTransitionKeepsTheQueueMetadata: the batch mode goes single while records wait behind
// the one in flight, and a record too large for a batch is posted alone; each goes with its identity and marker.
func TestDecisionSinkBatch_ModeTransitionKeepsTheQueueMetadata(t *testing.T) {
	c := newStubCP(t, func(_ int, p cpPost) (int, bool) {
		if p.batch {
			return http.StatusBadGateway, false // not read as a batch: the mode goes single
		}
		return http.StatusAccepted, false
	})
	s, start := pausedSink(c, 16, "tok")
	s.batchMax.Store(MaxDecisionBatch)
	s.lastOK.Store(time.Now().Add(-30 * time.Second).UnixNano())
	s.failing.Store(true)
	s.emit(hostLog(1))
	relayed := hostLog(2) // the mark changes, so it starts the next batch, which finds the mode single
	relayed.Request.Relayed = true
	s.emit(relayed)
	start()
	closeSink(t, s)
	got := singlePosts(c)
	wantMarked(t, "the record in the failed batch", got["h1.test"], true)
	wantMarked(t, "the record behind it, carried into single mode", got["h2.test"], true)

	big := newStubCP(t, func(int, cpPost) (int, bool) { return http.StatusAccepted, true })
	s, start = pausedSink(big, 4, "tok")
	s.batchMax.Store(MaxDecisionBatch)
	s.lastOK.Store(time.Now().Add(-30 * time.Second).UnixNano())
	s.failing.Store(true)
	huge := hostLog(4)
	huge.RuleSource = strings.Repeat("a", maxBatchBody)
	s.emit(huge)
	start()
	closeSink(t, s)
	wantMarked(t, "the record too large for a batch", singlePosts(big)["h4.test"], true)
}

// cachedDecisionMaskHolds reports whether the shared decision masker holds secret, read without a decision.
func cachedDecisionMaskHolds(secret string) bool {
	decisionMasks.mu.Lock()
	defer decisionMasks.mu.Unlock()
	for _, v := range decisionMasks.m.Secrets() {
		if string(v) == secret {
			return true
		}
	}
	return false
}

// TestDecisionMasker_EvictionDropsTheSharedCopy: a run's secret is gone from the shared masker as soon as the
// registry evicts the run, with no decision after it to rebuild the masker.
func TestDecisionMasker_EvictionDropsTheSharedCopy(t *testing.T) {
	key := uuid.New()
	t.Cleanup(func() { procRegistry.Evict(key) })
	const secret = "evict-copy-secret-value-01"
	procMaskFor(key, []byte(secret))
	_ = maskDecisionBytes([]byte(`{"x":"` + secret + `"}`))
	if !cachedDecisionMaskHolds(secret) {
		t.Fatal("the shared masker does not hold a registered secret after a decision; the test proves nothing")
	}
	procRegistry.Evict(key)
	if cachedDecisionMaskHolds(secret) {
		t.Fatal("the shared masker still holds an evicted run's secret while no decision has run")
	}
}

// TestDecisionMasker_ConcurrentEvictionKeepsNoLeftKey: engines are registered, masked with and evicted while
// decisions are masked on other goroutines. When it is over no evicted key is back in the registry, no evicted
// secret is in the shared masker, and an engine that stayed is still masked.
func TestDecisionMasker_ConcurrentEvictionKeepsNoLeftKey(t *testing.T) {
	stay := uuid.New()
	t.Cleanup(func() { procRegistry.Evict(stay) })
	const stays = "staying-engine-secret-value"
	procMaskFor(stay, []byte(stays))

	const engines = 200
	keys := make([]uuid.UUID, engines)
	secrets := make([]string, engines)
	done := make(chan struct{})
	var readers sync.WaitGroup
	for range 4 {
		readers.Add(1)
		go func() {
			defer readers.Done()
			for {
				select {
				case <-done:
					return
				default:
					_ = maskDecisionBytes([]byte(`{"x":"decision"}`))
				}
			}
		}()
	}
	for i := range engines {
		keys[i], secrets[i] = uuid.New(), fmt.Sprintf("engine-secret-value-%04d", i)
		procMaskFor(keys[i], []byte(secrets[i]))
		_ = maskDecisionBytes([]byte(`{"x":"` + secrets[i] + `"}`))
		procRegistry.Evict(keys[i])
	}
	close(done)
	readers.Wait()

	held := map[uuid.UUID]bool{}
	for _, id := range procRegistry.RunIDs() {
		held[id] = true
	}
	for i, k := range keys {
		if held[k] {
			t.Fatalf("evicted engine %d is back in the registry", i)
		}
		if cachedDecisionMaskHolds(secrets[i]) {
			t.Fatalf("evicted engine %d's secret is in the shared masker", i)
		}
	}
	if got := maskDecisionBytes([]byte(`{"x":"` + stays + `"}`)); bytes.Contains(got, []byte(stays)) {
		t.Fatalf("an engine that stayed is no longer masked: %s", got)
	}
}

// TestDecisionMasker_DroppedValueLeavesTheSharedCopy: a per-run value dropped from the registry (a rotated
// credential, say) is gone from the shared masker at once, with no decision after it.
func TestDecisionMasker_DroppedValueLeavesTheSharedCopy(t *testing.T) {
	key := uuid.New()
	t.Cleanup(func() { procRegistry.Evict(key) })
	const secret = "dropped-copy-secret-value-01"
	procMaskFor(key, []byte(secret))
	_ = maskDecisionBytes([]byte(`{"x":"` + secret + `"}`))
	if !cachedDecisionMaskHolds(secret) {
		t.Fatal("the shared masker does not hold a registered secret after a decision; the test proves nothing")
	}
	procRegistry.DropRunValue(key, []byte(secret))
	if cachedDecisionMaskHolds(secret) {
		t.Fatal("the shared masker still holds a dropped value while no decision has run")
	}
}
