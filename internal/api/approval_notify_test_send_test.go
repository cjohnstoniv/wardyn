// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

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

	h := newHarness(t)
	c := baseTestConfig(h, r3PlainStore{})
	c.OIDC = &oidc.Authenticator{}
	c.Approvals = newNotifyApprovals()
	c.Now = func() time.Time { return *now }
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
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closed := "http://" + l.Addr().String()
	_ = l.Close()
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
