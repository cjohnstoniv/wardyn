// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package notify

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

type capturedPost struct {
	header http.Header
	body   []byte
}

// receiver is a fake endpoint that answers status and records each POST. It returns the posts it saw.
func receiver(t *testing.T, useTLS bool, status int) (*httptest.Server, func() []capturedPost) {
	t.Helper()
	var (
		mu    sync.Mutex
		posts []capturedPost
	)
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		posts = append(posts, capturedPost{header: r.Header.Clone(), body: b})
		mu.Unlock()
		if status >= 300 && status < 400 {
			w.Header().Set("Location", "https://elsewhere.invalid/")
		}
		w.WriteHeader(status)
	})
	start := httptest.NewServer
	if useTLS {
		start = httptest.NewTLSServer
	}
	srv := start(h)
	t.Cleanup(srv.Close)
	return srv, func() []capturedPost {
		mu.Lock()
		defer mu.Unlock()
		return append([]capturedPost(nil), posts...)
	}
}

// activate installs a config of chs and swaps the test client for c until the test ends.
func activate(t *testing.T, c *http.Client, chs ...Channel) {
	t.Helper()
	SetActive(&Config{ConsoleURL: "https://console.example.com", Channels: chs}, nil)
	old := testClient
	testClient = func() *http.Client { return c }
	t.Cleanup(func() { SetActive(nil, nil); testClient = old })
}

func plainClient() *http.Client {
	return &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func TestTestSend_WebhookBodySignatureAndDelivery(t *testing.T) {
	srv, posts := receiver(t, true, http.StatusOK)
	activate(t, srv.Client(), Channel{ID: "ops", Type: TypeWebhook, URL: srv.URL, HMACSecret: "s3cret"})
	before := Snapshot()
	now := time.Now().UTC()
	res, ok := TestSend(context.Background(), "ops", now)
	if !ok || res.Class != "" || res.Channel != "ops" || res.Type != TypeWebhook {
		t.Fatalf("TestSend = %+v ok=%v, want an accepted webhook result", res, ok)
	}
	got := posts()
	if len(got) != 1 {
		t.Fatalf("receiver saw %d posts, want 1", len(got))
	}
	var body map[string]any
	if err := json.Unmarshal(got[0].body, &body); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"schema": SchemaV1, "delivery_id": res.DeliveryID, "event": "test"}
	if !reflect.DeepEqual(body, want) {
		t.Fatalf("body = %v, want %v", body, want)
	}
	if d := got[0].header.Get("X-Wardyn-Delivery"); d != res.DeliveryID {
		t.Fatalf("X-Wardyn-Delivery = %q, want %q", d, res.DeliveryID)
	}
	if sig := got[0].header.Get("X-Wardyn-Signature"); sig != Sign("s3cret", now.Unix(), got[0].body) {
		t.Fatalf("signature %q does not match the body", sig)
	}
	if !reflect.DeepEqual(Snapshot(), before) {
		t.Fatalf("a test send changed the counters: %+v -> %+v", before, Snapshot())
	}
}

func TestTestSend_FailureClassesAreNotRetried(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		want   string
	}{
		{"503", http.StatusServiceUnavailable, "http_status:503"},
		{"302", http.StatusFound, "redirect_refused"},
		{"404", http.StatusNotFound, "http_status:404"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, posts := receiver(t, false, tc.status)
			activate(t, plainClient(), Channel{ID: "ops", Type: TypeWebhook, URL: srv.URL})
			res, ok := TestSend(context.Background(), "ops", time.Now())
			if !ok || res.Class != tc.want {
				t.Fatalf("class = %q ok=%v, want %q", res.Class, ok, tc.want)
			}
			if n := len(posts()); n != 1 {
				t.Fatalf("receiver saw %d posts, want 1 (no retry)", n)
			}
		})
	}
	t.Run("refused connection", func(t *testing.T) {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		url := "http://" + l.Addr().String()
		_ = l.Close()
		activate(t, plainClient(), Channel{ID: "ops", Type: TypeWebhook, URL: url})
		if res, ok := TestSend(context.Background(), "ops", time.Now()); !ok || res.Class != "dial" {
			t.Fatalf("class = %q ok=%v, want dial", res.Class, ok)
		}
	})
}

func TestTestSend_OffAndUnknown(t *testing.T) {
	if _, ok := TestSend(context.Background(), "ops", time.Now()); ok {
		t.Fatal("notifications off: ok = true")
	}
	srv, posts := receiver(t, false, http.StatusOK)
	activate(t, plainClient(), Channel{ID: "ops", Type: TypeWebhook, URL: srv.URL})
	if _, ok := TestSend(context.Background(), "nope", time.Now()); ok {
		t.Fatal("unknown id: ok = true")
	}
	if len(posts()) != 0 {
		t.Fatal("an unknown id sent something")
	}
}

func TestTestSend_ChatBodiesAreMarkedAndCarryNothingElse(t *testing.T) {
	now := time.Now().UTC()
	for _, typ := range []string{TypeTeams, TypeSlack} {
		t.Run(typ, func(t *testing.T) {
			srv, posts := receiver(t, false, http.StatusOK)
			activate(t, plainClient(), Channel{ID: "chat", Type: typ, URL: srv.URL})
			if res, ok := TestSend(context.Background(), "chat", now); !ok || res.Class != "" {
				t.Fatalf("TestSend = %+v ok=%v", res, ok)
			}
			got := posts()
			if len(got) != 1 {
				t.Fatalf("receiver saw %d posts, want 1", len(got))
			}
			s := string(got[0].body)
			for _, want := range []string{"Test message: approval notifications", "Channel: chat", "Sent: " + now.Format("2006-01-02 15:04") + " UTC", "Note: This message does not request approval"} {
				if !strings.Contains(strings.NewReplacer(`\`, "").Replace(s), want) {
					t.Errorf("body lacks %q: %s", want, s)
				}
			}
			for _, banned := range []string{"Action.OpenUrl", `"button"`, "console.example.com", "Run:", "Requester", "Profile", "Open approvals"} {
				if strings.Contains(s, banned) {
					t.Errorf("body carries %q: %s", banned, s)
				}
			}
		})
	}
}

func TestTestSend_MailSubjectRecipientAndNoRecipient(t *testing.T) {
	ch := Channel{ID: "mail", Type: TypeSMTP, Host: "relay.example.com", Port: 587, From: "wardyn@example.com", To: []string{"ops@example.com"}}
	body, err := ch.testBody(uuid.New(), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	s := string(body)
	if !strings.Contains(s, "Subject: [Wardyn] Test message: approval notifications\r\n") || !strings.Contains(s, "To: ops@example.com\r\n") {
		t.Fatalf("mail headers wrong:\n%s", s)
	}

	// With no static to, the answer is no_recipient and the relay is never dialled.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	dialled := make(chan struct{}, 1)
	go func() {
		if c, err := l.Accept(); err == nil {
			dialled <- struct{}{}
			_ = c.Close()
		}
	}()
	host, port, _ := net.SplitHostPort(l.Addr().String())
	n, _ := strconv.Atoi(port)
	bare := Channel{ID: "mail", Type: TypeSMTP, Host: host, Port: n, From: "wardyn@example.com"}
	activate(t, plainClient(), bare)
	res, ok := TestSend(context.Background(), "mail", time.Now())
	if !ok || res.Class != "no_recipient" {
		t.Fatalf("TestSend = %+v ok=%v, want no_recipient", res, ok)
	}
	select {
	case <-dialled:
		t.Fatal("the relay was dialled")
	case <-time.After(100 * time.Millisecond):
	}
}

// The test send uses the delivery client the worker uses (newClient), so a trigger that answers 3xx is
// not followed: the Location target never sees a request, and the answer is redirect_refused.
func TestTestSend_UsesDeliveryClientAndDoesNotFollowRedirect(t *testing.T) {
	target, targetPosts := receiver(t, false, http.StatusOK)
	trigger := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", target.URL)
		w.WriteHeader(http.StatusTemporaryRedirect)
	}))
	defer trigger.Close()
	SetActive(&Config{Channels: []Channel{{ID: "ops", Type: TypeWebhook, URL: trigger.URL}}}, nil)
	defer SetActive(nil, nil)
	if c := testClient(); c.Timeout != sendTimeout || c.CheckRedirect == nil {
		t.Fatalf("test client = timeout %v, CheckRedirect set %v; want the worker's delivery client", c.Timeout, c.CheckRedirect != nil)
	}
	res, ok := TestSend(context.Background(), "ops", time.Now())
	if !ok || res.Class != "redirect_refused" {
		t.Fatalf("TestSend = %+v ok=%v, want redirect_refused", res, ok)
	}
	if n := len(targetPosts()); n != 0 {
		t.Fatalf("the redirect target saw %d requests, want 0", n)
	}
}
