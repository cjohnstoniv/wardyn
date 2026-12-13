// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/audit"
	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/notify"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

const notifyTestPath = "/api/v1/approval-notify/channels/ops/test"

type notifyReceived struct {
	header http.Header
	body   []byte
}

// notifyReceiver is a plain-HTTP endpoint on loopback that answers status and records each POST.
func notifyReceiver(t *testing.T, status int) (url string, got func() []notifyReceived) {
	t.Helper()
	var mu sync.Mutex
	var posts []notifyReceived
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		posts = append(posts, notifyReceived{header: r.Header.Clone(), body: b})
		mu.Unlock()
		if status >= 300 && status < 400 {
			w.Header().Set("Location", "https://elsewhere.invalid/")
		}
		w.WriteHeader(status)
	}))
	t.Cleanup(srv.Close)
	return srv.URL, func() []notifyReceived {
		mu.Lock()
		defer mu.Unlock()
		return append([]notifyReceived(nil), posts...)
	}
}

// notifyTestServer serves with a clock the test moves, and starts every test with empty buckets.
func notifyTestServer(t *testing.T, urls map[string]string, now *time.Time) (*Server, *harness) {
	t.Helper()
	return notifyTestServerWith(t, urls, now, nil)
}

// notifyTestServerWith is notifyTestServer with rec, when set, as the server's audit recorder.
func notifyTestServerWith(t *testing.T, urls map[string]string, now *time.Time, rec audit.Recorder) (*Server, *harness) {
	t.Helper()
	var chans []string
	for id, u := range urls {
		chans = append(chans, `{"id":"`+id+`","type":"webhook","url":"`+u+`"}`)
	}
	sort.Strings(chans)
	cfg, err := notify.Parse(`{"channels":[` + strings.Join(chans, ",") + `]}`)
	if err != nil {
		t.Fatalf("parse notify config: %v", err)
	}
	notify.SetActive(cfg, nil)
	t.Cleanup(func() { notify.SetActive(nil, nil) })
	approvalNotifyTestLimiter.mu.Lock()
	approvalNotifyTestLimiter.buckets = nil
	approvalNotifyTestLimiter.mu.Unlock()
	t.Cleanup(func() {
		approvalNotifyTestLimiter.mu.Lock()
		approvalNotifyTestLimiter.max = 0
		approvalNotifyTestLimiter.mu.Unlock()
	})

	h := newHarness(t)
	c := baseTestConfig(h, r3PlainStore{})
	c.OIDC = &oidc.Authenticator{}
	c.Approvals = newNotifyApprovals()
	c.Now = func() time.Time { return *now }
	if rec != nil {
		c.Audit = rec
	}
	return New(c), h
}

func notifyTestEvents(h *harness) []types.AuditEvent {
	var out []types.AuditEvent
	for _, ev := range h.audit.snapshot() {
		if ev.Action == "approval.notify.test" {
			out = append(out, ev)
		}
	}
	return out
}

func secAdmin(t *testing.T) *http.Cookie {
	return ssoSession(t, "sub-s", "s@corp.example", oidc.RoleSecurityAdmin)
}

// F1, F7: an admin and a security admin each send one test; the receiver sees the marked body and the
// audited delivery id, and the audit row carries exactly the allowed fields.
func TestApprovalNotifyTestSend_AcceptedAndAudited(t *testing.T) {
	url, got := notifyReceiver(t, http.StatusNoContent)
	now := time.Now().UTC()
	srv, h := notifyTestServer(t, map[string]string{"ops": url}, &now)
	w := doSSO(t, srv, http.MethodPost, notifyTestPath, secAdmin(t), "")
	if w.Code != http.StatusOK {
		t.Fatalf("code = %d; body=%s", w.Code, w.Body.String())
	}
	var raw map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
	if raw["channel"] != "ops" || raw["accepted"] != true || raw["at"] == nil {
		t.Fatalf("response = %v", raw)
	}
	if _, has := raw["error"]; has {
		t.Fatalf("an accepted test carries an error: %v", raw)
	}
	posts := got()
	if len(posts) != 1 {
		t.Fatalf("receiver saw %d posts, want 1", len(posts))
	}
	evs := notifyTestEvents(h)
	if len(evs) != 1 {
		t.Fatalf("audit rows = %d, want 1", len(evs))
	}
	ev := evs[0]
	var data map[string]any
	if err := json.Unmarshal(ev.Data, &data); err != nil {
		t.Fatal(err)
	}
	var body map[string]any
	_ = json.Unmarshal(posts[0].body, &body)
	want := map[string]any{"schema": notify.SchemaV1, "delivery_id": data["delivery_id"], "event": "test"}
	if !reflect.DeepEqual(body, want) {
		t.Errorf("body = %v, want %v", body, want)
	}
	if d := posts[0].header.Get("X-Wardyn-Delivery"); d != data["delivery_id"] {
		t.Errorf("X-Wardyn-Delivery = %q, audited delivery id = %v", d, data["delivery_id"])
	}
	if ev.Target != "ops" || ev.Outcome != "success" || ev.Actor == "" || ev.RunID != nil {
		t.Errorf("audit row = %+v, want target ops, success, an actor and no run", ev)
	}
	keys := make([]string, 0, len(data))
	for k := range data {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if !reflect.DeepEqual(keys, []string{"accepted", "channel", "delivery_id", "error", "type"}) {
		t.Errorf("audit data keys = %v", keys)
	}
	if data["accepted"] != true || data["channel"] != "ops" || data["type"] != "webhook" || data["error"] != "" {
		t.Errorf("audit data = %v", data)
	}
	if strings.Contains(string(ev.Data), url) || strings.Contains(string(ev.Data), "127.0.0.1") {
		t.Errorf("audit data names the destination: %s", ev.Data)
	}
}

// F2: the security tier only.
func TestApprovalNotifyTestSend_Tiers(t *testing.T) {
	url, got := notifyReceiver(t, http.StatusOK)
	now := time.Now()
	srv, _ := notifyTestServer(t, map[string]string{"ops": url}, &now)
	if w := doSSO(t, srv, http.MethodPost, notifyTestPath, ssoSession(t, "sub-m", "m@corp.example", oidc.RoleUser), ""); w.Code != http.StatusForbidden {
		t.Errorf("member = %d, want 403", w.Code)
	}
	if w := doSSO(t, srv, http.MethodPost, notifyTestPath, nil, ""); w.Code != http.StatusUnauthorized {
		t.Errorf("no session = %d, want 401", w.Code)
	}
	if n := len(got()); n != 0 {
		t.Errorf("a refused caller sent %d posts", n)
	}
	for _, role := range []string{oidc.RoleAdmin, oidc.RoleSecurityAdmin} {
		if w := doSSO(t, srv, http.MethodPost, notifyTestPath, ssoSession(t, "sub-"+role, role+"@corp.example", role), ""); w.Code != http.StatusOK {
			t.Errorf("%s = %d, want 200; body=%s", role, w.Code, w.Body.String())
		}
	}
}

// F3: an unknown id, an id outside the grammar and notifications off are all 404, send nothing, write no
// audit row and never echo the id.
func TestApprovalNotifyTestSend_NotFoundSendsAndAuditsNothing(t *testing.T) {
	url, got := notifyReceiver(t, http.StatusOK)
	now := time.Now()
	srv, h := notifyTestServer(t, map[string]string{"ops": url}, &now)
	for _, id := range []string{"nope", "Ops", strings.Repeat("a", 33), "ops%20x"} {
		w := doSSO(t, srv, http.MethodPost, "/api/v1/approval-notify/channels/"+id+"/test", secAdmin(t), "")
		if w.Code != http.StatusNotFound || !strings.Contains(w.Body.String(), reasonApprovalNotifyChannelNotFound) {
			t.Errorf("id %q = %d %s, want 404 %s", id, w.Code, w.Body.String(), reasonApprovalNotifyChannelNotFound)
		}
		if strings.Contains(w.Body.String(), id) {
			t.Errorf("id %q is echoed: %s", id, w.Body.String())
		}
	}
	notify.SetActive(nil, nil)
	if w := doSSO(t, srv, http.MethodPost, notifyTestPath, secAdmin(t), ""); w.Code != http.StatusNotFound || !strings.Contains(w.Body.String(), reasonApprovalNotifyChannelNotFound) {
		t.Errorf("notifications off = %d %s, want 404", w.Code, w.Body.String())
	}
	if n := len(got()); n != 0 {
		t.Errorf("receiver saw %d posts, want 0", n)
	}
	if n := len(notifyTestEvents(h)); n != 0 {
		t.Errorf("audit rows = %d, want 0", n)
	}
}

// F4: a receiver failure is a 200 with accepted false and the class, one attempt, one failure row, and the
// counters do not move.
func TestApprovalNotifyTestSend_ReceiverFailuresAreClasses(t *testing.T) {
	closed := "http://127.0.0.1:1" // nothing listens on port 1
	for _, tc := range []struct{ name, want string }{
		{"503", "http_status:503"}, {"302", "redirect_refused"}, {"dial", "dial"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			url, got := closed, func() []notifyReceived { return nil }
			switch tc.name {
			case "503":
				url, got = notifyReceiver(t, http.StatusServiceUnavailable)
			case "302":
				url, got = notifyReceiver(t, http.StatusFound)
			}
			now := time.Now()
			srv, h := notifyTestServer(t, map[string]string{"ops": url}, &now)
			before := notify.Snapshot()
			w := doSSO(t, srv, http.MethodPost, notifyTestPath, secAdmin(t), "")
			if w.Code != http.StatusOK {
				t.Fatalf("code = %d; body=%s", w.Code, w.Body.String())
			}
			var resp approvalNotifyTestResponse
			if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
				t.Fatal(err)
			}
			if resp.Accepted || resp.Error != tc.want {
				t.Errorf("response = %+v, want accepted false, error %q", resp, tc.want)
			}
			if tc.name != "dial" && len(got()) != 1 {
				t.Errorf("receiver saw %d posts, want 1 (no retry)", len(got()))
			}
			evs := notifyTestEvents(h)
			if len(evs) != 1 || evs[0].Outcome != "failure" {
				t.Errorf("audit rows = %+v, want one failure", evs)
			}
			if !reflect.DeepEqual(notify.Snapshot(), before) {
				t.Errorf("a test send moved the counters")
			}
		})
	}
}

// F5: two at once, the third is refused and sends nothing, one more after 300 s, and another channel is
// not affected.
func TestApprovalNotifyTestSend_RateLimitPerChannel(t *testing.T) {
	url, got := notifyReceiver(t, http.StatusOK)
	other, otherGot := notifyReceiver(t, http.StatusOK)
	now := time.Now().UTC()
	srv, _ := notifyTestServer(t, map[string]string{"ops": url, "other": other}, &now)
	send := func(id string) *httptest.ResponseRecorder {
		return doSSO(t, srv, http.MethodPost, "/api/v1/approval-notify/channels/"+id+"/test", secAdmin(t), "")
	}
	for i := 0; i < 2; i++ {
		if w := send("ops"); w.Code != http.StatusOK {
			t.Fatalf("send %d = %d", i+1, w.Code)
		}
	}
	w := send("ops")
	if w.Code != http.StatusTooManyRequests || !strings.Contains(w.Body.String(), reasonApprovalNotifyTestRateLimited) {
		t.Fatalf("third = %d %s, want 429 %s", w.Code, w.Body.String(), reasonApprovalNotifyTestRateLimited)
	}
	if n := len(got()); n != 2 {
		t.Fatalf("receiver saw %d posts, want 2", n)
	}
	if w := send("other"); w.Code != http.StatusOK || len(otherGot()) != 1 {
		t.Errorf("another channel = %d with %d posts, want 200 and 1", w.Code, len(otherGot()))
	}
	now = now.Add(300 * time.Second)
	if w := send("ops"); w.Code != http.StatusOK {
		t.Errorf("after 300 s = %d, want 200", w.Code)
	}
	if w := send("ops"); w.Code != http.StatusTooManyRequests {
		t.Errorf("a second send after the refill = %d, want 429", w.Code)
	}
}

// F6: a body that names another destination is never read.
func TestApprovalNotifyTestSend_BodyIsIgnored(t *testing.T) {
	url, got := notifyReceiver(t, http.StatusOK)
	elsewhere, elsewhereGot := notifyReceiver(t, http.StatusOK)
	now := time.Now()
	srv, _ := notifyTestServer(t, map[string]string{"ops": url}, &now)
	body := `{"url":"` + elsewhere + `","host":"127.0.0.1","to":["x@example.com"],"text":"hello"}`
	if w := doSSO(t, srv, http.MethodPost, notifyTestPath, secAdmin(t), body); w.Code != http.StatusOK {
		t.Fatalf("code = %d; body=%s", w.Code, w.Body.String())
	}
	if len(got()) != 1 || len(elsewhereGot()) != 0 {
		t.Errorf("configured saw %d, named-in-body saw %d; want 1 and 0", len(got()), len(elsewhereGot()))
	}
}

// stalledRecorder blocks every write until released, and ignores its context: the worst recorder the bound must cover.
type stalledRecorder struct {
	release chan struct{}
	calls   atomic.Int32
}

func (r *stalledRecorder) Record(context.Context, types.AuditEvent) error {
	r.calls.Add(1)
	<-r.release
	return nil
}

// A recorder that stalls after the send holds the answer for the bound at most, and the answer still carries the
// delivery outcome: the endpoint was tried, so the caller must not be told to send again.
func TestApprovalNotifyTestSend_StalledRecorderDoesNotHoldTheAnswer(t *testing.T) {
	old := approvalNotifyAuditBound
	approvalNotifyAuditBound = 100 * time.Millisecond
	rec := &stalledRecorder{release: make(chan struct{})}
	url, got := notifyReceiver(t, http.StatusOK)
	now := time.Now()
	srv, _ := notifyTestServerWith(t, map[string]string{"ops": url}, &now, rec)
	t.Cleanup(func() {
		close(rec.release)
		srv.WaitBackground()
		approvalNotifyAuditBound = old
	})
	start := time.Now()
	w := doSSO(t, srv, http.MethodPost, notifyTestPath, secAdmin(t), "")
	if took := time.Since(start); took > 5*time.Second {
		t.Fatalf("the answer took %v behind a stalled recorder, want about the bound", took)
	}
	var resp approvalNotifyTestResponse
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &resp) != nil || !resp.Accepted || resp.Channel != "ops" {
		t.Fatalf("answer = %d %s, want 200 with the delivery outcome", w.Code, w.Body.String())
	}
	if len(got()) != 1 {
		t.Fatalf("receiver saw %d posts, want 1", len(got()))
	}
}

// Past the limiter's table size, every configured channel still has its own bucket: an exhausted one does not
// drain another's.
func TestApprovalNotifyTestSend_LimiterKeepsOneBucketPerChannel(t *testing.T) {
	urls := map[string]string{}
	for _, id := range []string{"a", "b", "c", "d"} {
		u, _ := notifyReceiver(t, http.StatusOK)
		urls[id] = u
	}
	now := time.Now()
	srv, _ := notifyTestServer(t, urls, &now)
	approvalNotifyTestLimiter.mu.Lock()
	approvalNotifyTestLimiter.max = 2 // a and b fill the table with spent buckets
	approvalNotifyTestLimiter.mu.Unlock()
	send := func(id string) int {
		return doSSO(t, srv, http.MethodPost, "/api/v1/approval-notify/channels/"+id+"/test", secAdmin(t), "").Code
	}
	for _, id := range []string{"a", "b", "c", "c"} {
		if code := send(id); code != http.StatusOK {
			t.Fatalf("send %s = %d, want 200", id, code)
		}
	}
	if code := send("d"); code != http.StatusOK {
		t.Errorf("channel d after c spent its burst = %d, want 200 (its own bucket, not a shared overflow)", code)
	}
}

// At most cap(approvalNotifyAuditSlots) post-delivery audit writes are outstanding behind a stalled recorder: the
// next test is refused with 503 before it sends, so no delivered test is left without its audit row.
func TestApprovalNotifyTestSend_OutstandingAuditWritesAreBounded(t *testing.T) {
	old := approvalNotifyAuditBound
	approvalNotifyAuditBound = 20 * time.Millisecond
	rec := &stalledRecorder{release: make(chan struct{})}
	urls := map[string]string{}
	var ids []string
	var lastGot func() []notifyReceived
	for i := 0; i < cap(approvalNotifyAuditSlots)+1; i++ {
		id := "c" + strconv.Itoa(i)
		u, got := notifyReceiver(t, http.StatusOK)
		urls[id], ids, lastGot = u, append(ids, id), got
	}
	now := time.Now()
	srv, _ := notifyTestServerWith(t, urls, &now, rec)
	t.Cleanup(func() {
		close(rec.release)
		srv.WaitBackground()
		approvalNotifyAuditBound = old
	})
	for i, id := range ids {
		w := doSSO(t, srv, http.MethodPost, "/api/v1/approval-notify/channels/"+id+"/test", secAdmin(t), "")
		if i == cap(approvalNotifyAuditSlots) {
			if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), reasonApprovalNotifyTestBusy) {
				t.Fatalf("%s with every slot busy = %d %s, want 503 %s", id, w.Code, w.Body.String(), reasonApprovalNotifyTestBusy)
			}
			if n := len(lastGot()); n != 0 {
				t.Fatalf("the refused test delivered %d posts, want 0", n)
			}
			continue
		}
		if w.Code != http.StatusOK {
			t.Fatalf("%s = %d; body=%s", id, w.Code, w.Body.String())
		}
	}
	// The writes start in goroutines, so wait for them to reach the recorder. No fifth goroutine exists to overshoot.
	deadline := time.Now().Add(5 * time.Second)
	for int(rec.calls.Load()) < cap(approvalNotifyAuditSlots) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if n := int(rec.calls.Load()); n != cap(approvalNotifyAuditSlots) {
		t.Errorf("recorder saw %d writes behind %d slots, want %d", n, cap(approvalNotifyAuditSlots), cap(approvalNotifyAuditSlots))
	}
}

// panickingRecorder panics on every write.
type panickingRecorder struct{ calls atomic.Int32 }

func (r *panickingRecorder) Record(context.Context, types.AuditEvent) error {
	r.calls.Add(1)
	panic("recorder state that must not be logged")
}

// A recorder that panics in the post-delivery write does not end the process: the answer is still returned, the
// write's slot is released, and the next test still reaches the recorder.
func TestApprovalNotifyTestSend_PanickingRecorderIsContained(t *testing.T) {
	rec := &panickingRecorder{}
	url, got := notifyReceiver(t, http.StatusOK)
	now := time.Now()
	srv, _ := notifyTestServerWith(t, map[string]string{"ops": url}, &now, rec)
	for i := 1; i <= 2; i++ {
		w := doSSO(t, srv, http.MethodPost, notifyTestPath, secAdmin(t), "")
		var resp approvalNotifyTestResponse
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &resp) != nil || !resp.Accepted {
			t.Fatalf("test %d = %d %s, want 200 with the delivery outcome", i, w.Code, w.Body.String())
		}
		srv.WaitBackground()
		if n := len(approvalNotifyAuditSlots); n != 0 {
			t.Fatalf("after test %d %d audit slots are still held, want 0", i, n)
		}
		if n := int(rec.calls.Load()); n != i {
			t.Fatalf("after test %d the recorder was called %d times, want %d", i, n, i)
		}
	}
	if len(got()) != 2 {
		t.Errorf("receiver saw %d posts, want 2", len(got()))
	}
}
