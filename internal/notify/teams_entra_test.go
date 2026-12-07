// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package notify_test

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/notify"
)

const (
	entraTenant = "00000000-0000-4000-8000-000000000001"
	entraClient = "00000000-0000-4000-8000-000000000002"
	entraSecret = "fake-secret-value-for-test"
)

var entraT0 = time.Now().UTC().Truncate(time.Second)

type tokenCall struct {
	method, path, rawQuery, contentType string
	form                                url.Values
}

type triggerCall struct {
	header http.Header
	body   string
}

// fakeEntra is one TLS server that plays the Entra token endpoint and the Workflows trigger. It counts and
// records what reaches each.
type fakeEntra struct {
	srv *httptest.Server

	mu           sync.Mutex
	tokenCalls   []tokenCall
	triggerCalls []triggerCall
	tokenStatus  int    // 0 answers a token
	tokenBody    string // the answer body when tokenStatus is set
	expiresIn    int
	triggerCode  int
	gate         chan struct{} // when set, a token answer waits for it to close
	stall        bool          // a token answer sends its headers, then nothing
	onToken      func()        // runs inside each token request, before the answer
}

func newFakeEntra(t *testing.T) *fakeEntra {
	t.Helper()
	f := &fakeEntra{expiresIn: 3600, triggerCode: http.StatusAccepted}
	mux := http.NewServeMux()
	mux.HandleFunc("/"+entraTenant+"/oauth2/v2.0/token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		f.mu.Lock()
		f.tokenCalls = append(f.tokenCalls, tokenCall{r.Method, r.URL.Path, r.URL.RawQuery, r.Header.Get("Content-Type"), r.PostForm})
		n, status, body, exp, gate, stall, onToken := len(f.tokenCalls), f.tokenStatus, f.tokenBody, f.expiresIn, f.gate, f.stall, f.onToken
		f.mu.Unlock()
		if onToken != nil {
			onToken()
		}
		if gate != nil {
			<-gate
		}
		if stall {
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			return
		}
		switch {
		case status >= 300 && status < 400:
			w.Header().Set("Location", "https://elsewhere.invalid/")
			w.WriteHeader(status)
		case status != 0:
			w.WriteHeader(status) // a 200 here carries tokenBody as its answer
			_, _ = w.Write([]byte(body))
		default:
			_, _ = fmt.Fprintf(w, `{"token_type":"Bearer","expires_in":%d,"access_token":"tok-%d"}`, exp, n)
		}
	})
	mux.HandleFunc("/trigger", func(w http.ResponseWriter, r *http.Request) {
		b := new(bytes.Buffer)
		_, _ = b.ReadFrom(r.Body)
		f.mu.Lock()
		f.triggerCalls = append(f.triggerCalls, triggerCall{r.Header.Clone(), b.String()})
		code := f.triggerCode
		f.mu.Unlock()
		w.WriteHeader(code)
	})
	f.srv = httptest.NewTLSServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeEntra) set(fn func(*fakeEntra)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

func (f *fakeEntra) counts() (tokens, triggers int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.tokenCalls), len(f.triggerCalls)
}

// channel parses a teams channel that authenticates to f. entraExtra adds keys inside entra.
func (f *fakeEntra) channel(t *testing.T, entraExtra string) notify.Channel {
	t.Helper()
	cfg, err := notify.Parse(`{"channels":[{"id":"hook","type":"teams","url":` + strconv.Quote(f.srv.URL+"/trigger") +
		`,"entra":{"tenant_id":"` + entraTenant + `","client_id":"` + entraClient + `","client_secret":"` + entraSecret + `","authority":` +
		strconv.Quote(f.srv.URL) + entraExtra + `}}]}`)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	return cfg.Channels[0]
}

var cardBody = []byte(`{"type":"message","attachments":[]}`)

// captureLogs collects slog output until the test ends.
func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(old) })
	return &buf
}

func send(t *testing.T, f *fakeEntra, ch notify.Channel, now time.Time) (string, bool) {
	t.Helper()
	return notify.SendForEntraTest(context.Background(), ch, f.srv.Client(), cardBody, now)
}

// noSecretAnywhere fails when the secret or an access token appears in s.
func noSecretAnywhere(t *testing.T, what, s string) {
	t.Helper()
	if strings.Contains(s, entraSecret) || strings.Contains(s, "tok-") {
		t.Errorf("%s holds a secret or a token: %q", what, s)
	}
}

// E1: a teams channel without entra sends the request it always sent.
func TestEntraAbsentSendsTheUnauthenticatedRequest(t *testing.T) {
	f := newFakeEntra(t)
	for _, bearer := range []string{"", "static-bearer"} {
		cfgJSON := `{"channels":[{"id":"hook","type":"teams","url":` + strconv.Quote(f.srv.URL+"/trigger")
		if bearer != "" {
			cfgJSON += `,"bearer_token":"` + bearer + `"`
		}
		cfg, err := notify.Parse(cfgJSON + `}]}`)
		if err != nil {
			t.Fatal(err)
		}
		before, _ := f.counts()
		if class, retry := send(t, f, cfg.Channels[0], entraT0); class != "" || retry {
			t.Fatalf("bearer %q: class %q retry %v, want success", bearer, class, retry)
		}
		tokens, triggers := f.counts()
		if tokens != before {
			t.Fatalf("a channel without entra made a token request")
		}
		last := f.triggerCalls[triggers-1]
		wantAuth := ""
		if bearer != "" {
			wantAuth = "Bearer " + bearer
		}
		if got := last.header.Get("Authorization"); got != wantAuth {
			t.Errorf("bearer %q: Authorization = %q, want %q", bearer, got, wantAuth)
		}
		if last.body != string(cardBody) || last.header.Get("Content-Type") != "application/json" ||
			last.header.Get("User-Agent") != "wardyn-approval-notify" || last.header.Get("X-Wardyn-Delivery") != "delivery-1" {
			t.Errorf("bearer %q: request = %+v", bearer, last)
		}
	}
}

// E2: an entra channel makes the token POST, then sends the unchanged card with the token.
func TestEntraSendMakesTheTokenRequestThenTheCard(t *testing.T) {
	logs := captureLogs(t)
	f := newFakeEntra(t)
	if class, retry := send(t, f, f.channel(t, ""), entraT0); class != "" || retry {
		t.Fatalf("class %q retry %v, want success", class, retry)
	}
	if len(f.tokenCalls) != 1 || len(f.triggerCalls) != 1 {
		t.Fatalf("%d token and %d trigger requests, want 1 and 1", len(f.tokenCalls), len(f.triggerCalls))
	}
	tc := f.tokenCalls[0]
	if tc.method != http.MethodPost || tc.path != "/"+entraTenant+"/oauth2/v2.0/token" || tc.rawQuery != "" || tc.contentType != "application/x-www-form-urlencoded" {
		t.Errorf("token request = %+v", tc)
	}
	want := map[string]string{"grant_type": "client_credentials", "client_id": entraClient, "client_secret": entraSecret,
		"scope": "https://service.flow.microsoft.com//.default"}
	if len(tc.form) != len(want) {
		t.Errorf("token form has %d keys, want %d: %v", len(tc.form), len(want), tc.form)
	}
	for k, v := range want {
		if tc.form.Get(k) != v {
			t.Errorf("token form %s = %q, want %q", k, tc.form.Get(k), v)
		}
	}
	tr := f.triggerCalls[0]
	if tr.header.Get("Authorization") != "Bearer tok-1" || tr.body != string(cardBody) {
		t.Errorf("trigger request = %+v, want Bearer tok-1 and the unchanged body", tr)
	}
	noSecretAnywhere(t, "slog output", logs.String())
}

// The audience and the authority are used as configured, and a trailing slash on the authority is dropped.
func TestEntraCustomAudienceAndAuthority(t *testing.T) {
	f := newFakeEntra(t)
	cfg, err := notify.Parse(`{"channels":[{"id":"hook","type":"teams","url":` + strconv.Quote(f.srv.URL+"/trigger") +
		`,"entra":{"tenant_id":"` + strings.ToUpper(entraTenant) + `","client_id":"` + entraClient + `","client_secret":"` + entraSecret +
		`","authority":` + strconv.Quote(f.srv.URL+"/") + `,"audience":"https://api.flow.microsoft.us"}}]}`)
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Channels[0].Entra.Authority; got != f.srv.URL {
		t.Errorf("stored authority = %q, want %q", got, f.srv.URL)
	}
	if class, _ := send(t, f, cfg.Channels[0], entraT0); class != "" {
		t.Fatalf("class %q", class)
	}
	if got := f.tokenCalls[0].form.Get("scope"); got != "https://api.flow.microsoft.us/.default" {
		t.Errorf("scope = %q", got)
	}
}

// E3: concurrent sends on an empty cache make one token request.
func TestEntraConcurrentSendsMakeOneTokenRequest(t *testing.T) {
	f := newFakeEntra(t)
	ch := f.channel(t, "")
	gate, arrived := make(chan struct{}), make(chan struct{})
	var once sync.Once
	f.set(func(f *fakeEntra) { f.gate, f.onToken = gate, func() { once.Do(func() { close(arrived) }) } })
	const n = 20
	var done sync.WaitGroup
	done.Add(n)
	for range n {
		go func() {
			defer done.Done()
			if class, _ := send(t, f, ch, entraT0); class != "" {
				t.Errorf("class %q", class)
			}
		}()
	}
	<-arrived // the first fetch is in the endpoint; the gate holds it there while the others reach the source
	close(gate)
	done.Wait()
	if tokens, triggers := f.counts(); tokens != 1 || triggers != n {
		t.Fatalf("%d token requests and %d trigger requests, want 1 and %d", tokens, triggers, n)
	}
}

// E4: the token is reused until five minutes before it expires.
func TestEntraTokenIsReusedUntilItsMargin(t *testing.T) {
	f := newFakeEntra(t)
	ch := f.channel(t, "")
	for _, at := range []time.Duration{0, 54*time.Minute + 59*time.Second} {
		if class, _ := send(t, f, ch, entraT0.Add(at)); class != "" {
			t.Fatalf("class %q", class)
		}
	}
	if tokens, _ := f.counts(); tokens != 1 {
		t.Fatalf("%d token requests before the margin, want 1", tokens)
	}
	if class, _ := send(t, f, ch, entraT0.Add(55*time.Minute+time.Second)); class != "" {
		t.Fatalf("class %q", class)
	}
	if tokens, _ := f.counts(); tokens != 2 {
		t.Fatalf("%d token requests after the margin, want 2", tokens)
	}
	if got := f.triggerCalls[2].header.Get("Authorization"); got != "Bearer tok-2" {
		t.Errorf("Authorization after the refresh = %q", got)
	}
}

// A token that lives a short while is refreshed at half its life.
func TestEntraShortTokenRefreshesAtHalfItsLife(t *testing.T) {
	f := newFakeEntra(t)
	f.set(func(f *fakeEntra) { f.expiresIn = 120 })
	ch := f.channel(t, "")
	send(t, f, ch, entraT0)
	send(t, f, ch, entraT0.Add(59*time.Second))
	if tokens, _ := f.counts(); tokens != 1 {
		t.Fatalf("%d token requests, want 1", tokens)
	}
	send(t, f, ch, entraT0.Add(61*time.Second))
	if tokens, _ := f.counts(); tokens != 2 {
		t.Fatalf("%d token requests, want 2", tokens)
	}
}

// E5: a 401 from the trigger is retryable and drops the token; a 403 is final and keeps it.
func TestEntraTriggerRefusals(t *testing.T) {
	f := newFakeEntra(t)
	ch := f.channel(t, "")
	f.set(func(f *fakeEntra) { f.triggerCode = http.StatusUnauthorized })
	if class, retry := send(t, f, ch, entraT0); class != "http_status:401" || !retry {
		t.Fatalf("class %q retry %v, want http_status:401 retryable", class, retry)
	}
	f.set(func(f *fakeEntra) { f.triggerCode = http.StatusAccepted })
	if class, _ := send(t, f, ch, entraT0.Add(time.Second)); class != "" {
		t.Fatalf("class %q", class)
	}
	if tokens, _ := f.counts(); tokens != 2 {
		t.Fatalf("%d token requests after a 401, want 2", tokens)
	}
	if got := f.triggerCalls[1].header.Get("Authorization"); got != "Bearer tok-2" {
		t.Errorf("Authorization after the 401 = %q, want a new token", got)
	}
	f.set(func(f *fakeEntra) { f.triggerCode = http.StatusForbidden })
	if class, retry := send(t, f, ch, entraT0.Add(2*time.Second)); class != "http_status:403" || retry {
		t.Fatalf("class %q retry %v, want http_status:403 final", class, retry)
	}
	if tokens, _ := f.counts(); tokens != 2 {
		t.Fatalf("a 403 dropped the token: %d token requests, want 2", tokens)
	}
}

// E6 and E9: each token endpoint answer maps to one class, the trigger is never contacted, and no secret or
// token reaches a class or a log line.
func TestEntraTokenFailureClasses(t *testing.T) {
	logs := captureLogs(t)
	for _, tc := range []struct {
		name   string
		status int
		body   string
		class  string
		retry  bool
	}{
		{"invalid client", 400, `{"error":"invalid_client","error_description":"AADSTS7000215 fake-secret-value-for-test"}`, "token_error:invalid_client", false},
		{"invalid client over 503", 503, `{"error":"invalid_client"}`, "token_error:invalid_client", true},
		{"unavailable", 503, ``, "token_http_status:503", true},
		{"throttled", 429, `not json`, "token_http_status:429", true},
		{"unrecognised code", 400, `{"error":"something_else"}`, "token_http_status:400", false},
		{"redirect", 302, ``, "token_redirect_refused", false},
		{"no token", 200, `{}`, "token_malformed", true},
		{"invalid json", 200, `not json`, "token_malformed", true},
		{"token with a space", 200, `{"access_token":"a b","expires_in":3600}`, "token_malformed", true},
		{"token with a line break", 200, `{"access_token":"ab\r\nX: y","expires_in":3600}`, "token_malformed", true},
		{"token with a control character", 200, `{"access_token":"ab\u0001","expires_in":3600}`, "token_malformed", true},
		{"expires_in overflows", 200, `{"access_token":"tok","expires_in":9223372036854775807}`, "token_malformed", true},
		{"expires_in is zero", 200, `{"access_token":"tok","expires_in":0}`, "token_malformed", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeEntra(t)
			f.set(func(f *fakeEntra) { f.tokenStatus, f.tokenBody = tc.status, tc.body })
			class, retry := send(t, f, f.channel(t, ""), entraT0)
			if class != tc.class || retry != tc.retry {
				t.Fatalf("class %q retry %v, want %q %v", class, retry, tc.class, tc.retry)
			}
			if _, triggers := f.counts(); triggers != 0 {
				t.Fatalf("the trigger was contacted %d times", triggers)
			}
			noSecretAnywhere(t, "class", class)
		})
	}
	noSecretAnywhere(t, "slog output", logs.String())
}

// E6: transport failures to the token endpoint.
func TestEntraTokenTransportFailures(t *testing.T) {
	f := newFakeEntra(t)
	ch := f.channel(t, "")
	f.srv.Close() // a refused connection
	if class, retry := send(t, f, ch, entraT0); class != "token_dial" || !retry {
		t.Fatalf("closed endpoint: class %q retry %v, want token_dial retryable", class, retry)
	}
	g := newFakeEntra(t)
	untrusting := &http.Client{} // does not trust the fake's certificate
	if class, retry := notify.SendForEntraTest(context.Background(), g.channel(t, ""), untrusting, cardBody, entraT0); class != "token_tls_verify" || !retry {
		t.Fatalf("untrusted certificate: class %q retry %v, want token_tls_verify retryable", class, retry)
	}
	h := newFakeEntra(t)
	h.set(func(h *fakeEntra) { h.gate = make(chan struct{}) })
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	defer close(h.gate)
	if class, retry := notify.SendForEntraTest(ctx, h.channel(t, ""), h.srv.Client(), cardBody, entraT0); class != "token_timeout" || !retry {
		t.Fatalf("slow endpoint: class %q retry %v, want token_timeout retryable", class, retry)
	}
}

// E7: a failed fetch is remembered for 30 seconds.
func TestEntraFailedFetchIsRememberedFor30Seconds(t *testing.T) {
	f := newFakeEntra(t)
	f.set(func(f *fakeEntra) { f.tokenStatus = 503 })
	ch := f.channel(t, "")
	for _, at := range []time.Duration{0, 29 * time.Second} {
		if class, retry := send(t, f, ch, entraT0.Add(at)); class != "token_http_status:503" || !retry {
			t.Fatalf("at +%v: class %q retry %v", at, class, retry)
		}
	}
	if tokens, _ := f.counts(); tokens != 1 {
		t.Fatalf("%d token requests inside the window, want 1", tokens)
	}
	f.set(func(f *fakeEntra) { f.tokenStatus = 0 })
	if class, _ := send(t, f, ch, entraT0.Add(31*time.Second)); class != "" {
		t.Fatalf("after the window: class %q", class)
	}
	if tokens, _ := f.counts(); tokens != 2 {
		t.Fatalf("%d token requests after the window, want 2", tokens)
	}
}

// Every copy of a channel shares one token source.
func TestEntraCopiesShareOneSource(t *testing.T) {
	f := newFakeEntra(t)
	cfg, err := notify.Parse(`{"channels":[{"id":"hook","type":"teams","url":` + strconv.Quote(f.srv.URL+"/trigger") +
		`,"entra":{"tenant_id":"` + entraTenant + `","client_id":"` + entraClient + `","client_secret":"` + entraSecret + `","authority":` + strconv.Quote(f.srv.URL) + `}}]}`)
	if err != nil {
		t.Fatal(err)
	}
	a, b := cfg.Channels[0], cfg.Channels[0]
	send(t, f, a, entraT0)
	send(t, f, b, entraT0)
	if tokens, _ := f.counts(); tokens != 1 {
		t.Fatalf("%d token requests for two copies, want 1", tokens)
	}
}

// A body that stops after a 200 header is a transport failure, not a bad answer, and the trigger is not contacted.
func TestEntraBodyReadTimeoutIsATimeout(t *testing.T) {
	f := newFakeEntra(t)
	f.set(func(f *fakeEntra) { f.stall = true })
	ch := f.channel(t, "")
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	class, retry := notify.SendForEntraTest(ctx, ch, f.srv.Client(), cardBody, entraT0)
	if class != "token_timeout" || !retry {
		t.Fatalf("class %q retry %v, want token_timeout retryable", class, retry)
	}
	if _, triggers := f.counts(); triggers != 0 {
		t.Fatalf("the trigger was contacted %d times", triggers)
	}
}

// expiringCtx is a context its test ends with DeadlineExceeded at a moment of its choosing.
type expiringCtx struct {
	context.Context
	mu   sync.Mutex
	done chan struct{}
	err  error
}

func newExpiringCtx() *expiringCtx {
	return &expiringCtx{Context: context.Background(), done: make(chan struct{})}
}

func (c *expiringCtx) Done() <-chan struct{} { return c.done }
func (c *expiringCtx) Err() error            { c.mu.Lock(); defer c.mu.Unlock(); return c.err }

// Deadline agrees with Err: none while the context is live, and a moment already past once it has expired.
func (c *expiringCtx) Deadline() (time.Time, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err == nil {
		return time.Time{}, false
	}
	return time.Now().Add(-time.Nanosecond), true
}
func (c *expiringCtx) expire() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err == nil {
		c.err = context.DeadlineExceeded
		close(c.done)
	}
}

// A caller whose deadline ran out waiting on the endpoint leaves a memo: the next caller inside the window gets
// token_timeout without a request, and one after it fetches again. The deadline ends only after the request
// reached the endpoint.
func TestEntraDeadlineExpiryIsRemembered(t *testing.T) {
	f := newFakeEntra(t)
	arrived := make(chan struct{})
	var once sync.Once
	f.set(func(f *fakeEntra) { f.stall, f.onToken = true, func() { once.Do(func() { close(arrived) }) } })
	ch := f.channel(t, "")
	ctx := newExpiringCtx()
	go func() { <-arrived; ctx.expire() }()
	if class, _ := notify.SendForEntraTest(ctx, ch, f.srv.Client(), cardBody, entraT0); class != "token_timeout" {
		t.Fatalf("class %q, want token_timeout", class)
	}
	f.set(func(f *fakeEntra) { f.stall = false })
	if class, retry := send(t, f, ch, entraT0.Add(5*time.Second)); class != "token_timeout" || !retry {
		t.Fatalf("inside the window: class %q retry %v, want the remembered token_timeout", class, retry)
	}
	if tokens, _ := f.counts(); tokens != 1 {
		t.Fatalf("%d token requests inside the window, want 1", tokens)
	}
	if class, _ := send(t, f, ch, entraT0.Add(time.Minute)); class != "" {
		t.Fatalf("after the window: class %q", class)
	}
	if tokens, _ := f.counts(); tokens != 2 {
		t.Fatalf("%d token requests after the window, want 2", tokens)
	}
}

// A caller that is already out of time when it gets the free slot asks the provider nothing and leaves no memo.
func TestEntraExpiredCallerGetsNoMemo(t *testing.T) {
	for range 20 { // the slot and the context end are both ready, and select picks either: both must leave no memo
		f := newFakeEntra(t)
		ch := f.channel(t, "")
		ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		class, retry := notify.SendForEntraTest(ctx, ch, f.srv.Client(), cardBody, entraT0)
		cancel()
		if class != "token_timeout" || !retry {
			t.Fatalf("expired caller: class %q retry %v, want token_timeout retryable", class, retry)
		}
		if tokens, _ := f.counts(); tokens != 0 {
			t.Fatalf("an expired caller made %d token requests", tokens)
		}
		if class, _ := send(t, f, ch, entraT0.Add(time.Second)); class != "" {
			t.Fatalf("the next live caller got class %q, want success", class)
		}
		if tokens, _ := f.counts(); tokens != 1 {
			t.Fatalf("%d token requests, want 1", tokens)
		}
	}
}

// A caller's own cancellation is not a provider failure: the next send fetches at once.
func TestEntraCallerCancellationIsNotRemembered(t *testing.T) {
	f := newFakeEntra(t)
	ch := f.channel(t, "")
	gate := make(chan struct{})
	f.set(func(f *fakeEntra) { f.gate = gate })
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan string)
	go func() {
		class, _ := notify.SendForEntraTest(ctx, ch, f.srv.Client(), cardBody, entraT0)
		done <- class
	}()
	waitFor(t, func() bool { n, _ := f.counts(); return n == 1 })
	cancel()
	if class := <-done; class == "" {
		t.Fatal("a cancelled send succeeded")
	}
	close(gate)
	if class, _ := send(t, f, ch, entraT0.Add(time.Second)); class != "" {
		t.Fatalf("the next send got class %q, want success", class)
	}
	if tokens, _ := f.counts(); tokens != 2 {
		t.Fatalf("%d token requests, want 2 (the cancellation must not be remembered)", tokens)
	}
}

// A waiter whose context ends stops waiting for another caller's fetch.
func TestEntraCancelledWaiterStopsWaiting(t *testing.T) {
	f := newFakeEntra(t)
	ch := f.channel(t, "")
	gate := make(chan struct{})
	f.set(func(f *fakeEntra) { f.gate = gate })
	first := make(chan string)
	go func() {
		class, _ := send(t, f, ch, entraT0)
		first <- class
	}()
	waitFor(t, func() bool { n, _ := f.counts(); return n == 1 })
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if class, retry := notify.SendForEntraTest(ctx, ch, f.srv.Client(), cardBody, entraT0); class != "token_dial" || !retry {
		t.Fatalf("waiter: class %q retry %v, want token_dial retryable", class, retry)
	}
	close(gate)
	if class := <-first; class != "" {
		t.Fatalf("first send: class %q", class)
	}
	if tokens, _ := f.counts(); tokens != 1 {
		t.Fatalf("%d token requests, want 1", tokens)
	}
}

// The refresh time and the failure window run from the time the exchange completed, not from the caller's
// timestamp taken before it.
func TestEntraWindowsRunFromTheExchangeCompletion(t *testing.T) {
	var mu sync.Mutex
	clock := entraT0
	advance := func(d time.Duration) { mu.Lock(); clock = clock.Add(d); mu.Unlock() }
	read := func() time.Time { mu.Lock(); defer mu.Unlock(); return clock }

	f := newFakeEntra(t)
	ch := f.channel(t, "")
	notify.SetEntraClockForTest(ch, read)
	f.set(func(f *fakeEntra) { f.onToken = func() { advance(40 * time.Second) } })
	send(t, f, ch, entraT0) // the token is issued at t0+40s
	f.set(func(f *fakeEntra) { f.onToken = nil })
	send(t, f, ch, entraT0.Add(55*time.Minute+10*time.Second))
	if tokens, _ := f.counts(); tokens != 1 {
		t.Fatalf("%d token requests, want 1: the token lives to t0+55m40s", tokens)
	}

	g := newFakeEntra(t)
	gh := g.channel(t, "")
	mu.Lock()
	clock = entraT0
	mu.Unlock()
	notify.SetEntraClockForTest(gh, read)
	g.set(func(g *fakeEntra) { g.tokenStatus = 503; g.onToken = func() { advance(20 * time.Second) } })
	send(t, g, gh, entraT0) // the failure completes at t0+20s, so it is remembered to t0+50s
	g.set(func(g *fakeEntra) { g.onToken = nil })
	if class, _ := send(t, g, gh, entraT0.Add(40*time.Second)); class != "token_http_status:503" {
		t.Fatalf("class %q, want the remembered token_http_status:503", class)
	}
	if tokens, _ := g.counts(); tokens != 1 {
		t.Fatalf("%d token requests, want 1", tokens)
	}
}

func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); !ok(); {
		if time.Now().After(end) {
			t.Fatal("timed out waiting")
		}
		time.Sleep(time.Millisecond)
	}
}
