// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/groundtruth"
)

const (
	guestTok = "guest-sensor-token-0123456789abcdef0123"
	guestKey = "guest-sensor-proxykey-0123456789abcdef"
)

// guestClock is the watch's fake clock.
type guestClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *guestClock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *guestClock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// guestCall is one request the fake control plane received.
type guestCall struct {
	path string
	hdr  http.Header
	body []byte
}

// guestCP is the fake control plane: it records every call and answers from events and silence.
type guestCP struct {
	mu      sync.Mutex
	calls   []guestCall
	events  func() (int, string)
	silence func(in guestSensorSilenceIn) (int, string)
}

func (c *guestCP) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	c.mu.Lock()
	c.calls = append(c.calls, guestCall{r.URL.Path, r.Header.Clone(), b})
	c.mu.Unlock()
	var sent struct {
		Events []json.RawMessage `json:"events"`
	}
	_ = json.Unmarshal(b, &sent)
	status, body := http.StatusAccepted, fmt.Sprintf(`{"accepted":%d}`, len(sent.Events))
	switch {
	case r.URL.Path == guestSensorSilencePath && c.silence != nil:
		var in guestSensorSilenceIn
		_ = json.Unmarshal(b, &in)
		status, body = c.silence(in)
	case r.URL.Path == guestSensorSilencePath:
		status, body = http.StatusCreated, `{"recorded":true}`
	case c.events != nil:
		status, body = c.events()
	}
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
}

func (c *guestCP) on(path string) []guestCall {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []guestCall
	for _, x := range c.calls {
		if x.path == path {
			out = append(out, x)
		}
	}
	return out
}

type guestRig struct {
	t     *testing.T
	p     *Proxy
	g     *guestSensor
	buf   *bytes.Buffer
	cp    *guestCP
	clock *guestClock
}

func newGuestRig(t *testing.T) *guestRig {
	t.Helper()
	cp := &guestCP{}
	srv := httptest.NewServer(cp)
	t.Cleanup(srv.Close)
	p, buf := newLocalRouteProxy(t, "http://wardynd.test:8080", "RUNTOK", upstreamAddr(srv), nil, nil)
	clock := &guestClock{t: time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)}
	g := newGuestSensor(p, &Config{GuestSensorToken: guestTok, GuestSensorProxyKey: guestKey}, uuid.Nil)
	g.now = clock.now
	g.lastHeard = clock.now()
	p.guest = g
	return &guestRig{t: t, p: p, g: g, buf: buf, cp: cp, clock: clock}
}

func (r *guestRig) post(token, body string) *httptest.ResponseRecorder {
	req := mustLocalReq(r.t, http.MethodPost, routeGuestSensor, strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	r.p.ServeHTTP(rec, req)
	return rec
}

func (r *guestRig) decisions() int {
	s := strings.TrimSpace(r.buf.String())
	if s == "" {
		return 0
	}
	return len(strings.Split(s, "\n"))
}

func (r *guestRig) tick() { r.g.tick(context.Background()) }

const guestPingBody = `{"events":[{"action":"kernel.sensor.ping","outcome":"success","target":"","data":{"dropped_total":0,"observed_total":1}}]}`

func guestProbeBody() string {
	return `{"events":[{"action":"kernel.process.exec","outcome":"success","target":"/bin/sh","data":{"arguments":"-c ': ` + groundtruth.GuestProbe(guestTok) + `'"}}]}`
}

func TestGuestSensor_NotFoundWithoutToken(t *testing.T) {
	p, buf := newLocalRouteProxy(t, "http://wardynd.test:8080", "RUNTOK", "127.0.0.1:1", nil, nil)
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, mustLocalReq(t, http.MethodPost, routeGuestSensor, strings.NewReader(`{}`)))
	if rec.Code != http.StatusNotFound || rec.Body.String() != "unknown brokered route\n" || buf.Len() != 0 {
		t.Errorf("got %d %q with %d decision bytes", rec.Code, rec.Body.String(), buf.Len())
	}
}

func TestGuestSensor_RefusesMissingOrWrongToken(t *testing.T) {
	for _, tok := range []string{"", "wrong-token", guestTok + "x", guestKey} {
		r := newGuestRig(t)
		rec := r.post(tok, guestProbeBody())
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "not this run's guest sensor") {
			t.Errorf("token %q: %d %q", tok, rec.Code, rec.Body.String())
		}
		if d := lastDecision(t, r.buf); d.RuleSource != ruleSourceGuestSensor || d.Decision != egress.Deny || r.decisions() != 1 {
			t.Errorf("token %q: decision %+v (%d rows)", tok, d, r.decisions())
		}
		if len(r.cp.calls) != 0 {
			t.Errorf("token %q: the control plane got %d calls", tok, len(r.cp.calls))
		}
	}
}

func TestGuestSensor_MethodNotPost(t *testing.T) {
	r := newGuestRig(t)
	req := mustLocalReq(t, http.MethodGet, routeGuestSensor, nil)
	req.Header.Set("Authorization", "Bearer "+guestTok)
	rec := httptest.NewRecorder()
	r.p.ServeHTTP(rec, req)
	if rec.Code != http.StatusMethodNotAllowed || lastDecision(t, r.buf).RuleSource != ruleSourceGuestSensor {
		t.Errorf("got %d", rec.Code)
	}
}

func TestGuestSensor_ForwardsWithRunTokenOnly(t *testing.T) {
	r := newGuestRig(t)
	req := mustLocalReq(t, http.MethodPost, routeGuestSensor, strings.NewReader(guestProbeBody()))
	req.Header.Set("Authorization", "Bearer "+guestTok)
	rec := httptest.NewRecorder()
	r.p.ServeHTTP(rec, req)
	calls := r.cp.on(guestSensorEventsPath)
	if rec.Code != http.StatusAccepted || len(calls) != 1 {
		t.Fatalf("status %d, %d calls", rec.Code, len(calls))
	}
	if got := calls[0].hdr.Get("Authorization"); got != "Bearer RUNTOK" {
		t.Errorf("Authorization = %q, want the run token alone", got)
	}
	if strings.Contains(fmt.Sprint(calls[0].hdr), guestTok) {
		t.Errorf("the guest's token reached the control plane: %v", calls[0].hdr)
	}
}

func TestGuestSensor_SendsProxyKeyHeader(t *testing.T) {
	r := newGuestRig(t)
	req := mustLocalReq(t, http.MethodPost, routeGuestSensor, strings.NewReader(guestProbeBody()))
	req.Header.Set("Authorization", "Bearer "+guestTok)
	req.Header.Set(headerGuestSensorProxy, "forged-by-the-guest")
	r.p.ServeHTTP(httptest.NewRecorder(), req)
	r.clock.add(guestSensorStartGrace + time.Second)
	r.g.lastHeard = r.clock.now().Add(-guestSensorSilentAfter - time.Second) // running and silent
	r.tick()
	for _, path := range []string{guestSensorEventsPath, guestSensorSilencePath} {
		calls := r.cp.on(path)
		if len(calls) != 1 {
			t.Fatalf("%s: %d calls", path, len(calls))
		}
		if got := calls[0].hdr.Values(headerGuestSensorProxy); len(got) != 1 || got[0] != guestKey {
			t.Errorf("%s: %s = %v, want exactly the configured key", path, headerGuestSensorProxy, got)
		}
	}
}

func TestGuestSensor_ForwardsOnlyFourFields(t *testing.T) {
	r := newGuestRig(t)
	body := `{"run_id":"` + uuid.NewString() + `","probe":true,"silent":true,"events":[{"action":"kernel.process.exec","outcome":"success","target":"/bin/ls",` +
		`"data":{"subtype":"process_exec"},"run_id":"` + uuid.NewString() + `","actor":"x","time":"2026-01-01T00:00:00Z","device_id":"d","prev_hash":"p","row_hash":"h"}]}`
	if rec := r.post(guestTok, body); rec.Code != http.StatusAccepted {
		t.Fatalf("status %d", rec.Code)
	}
	var got map[string]any
	if err := json.Unmarshal(r.cp.on(guestSensorEventsPath)[0].body, &got); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Errorf("top-level fields = %v, want events alone", got)
	}
	ev := got["events"].([]any)[0].(map[string]any)
	if len(ev) != 4 || ev["action"] == nil || ev["outcome"] == nil || ev["target"] == nil || ev["data"] == nil {
		t.Errorf("event fields = %v", ev)
	}
}

func TestGuestSensor_PingsAtMostEveryFiveMinutes(t *testing.T) {
	r := newGuestRig(t)
	count := func() int { return len(r.cp.on(guestSensorEventsPath)) }
	r.post(guestTok, guestPingBody)
	r.post(guestTok, guestPingBody)
	if count() != 1 {
		t.Fatalf("two pings at once: %d forwards, want 1", count())
	}
	r.clock.add(guestSensorPingEvery - time.Second)
	if rec := r.post(guestTok, guestPingBody); rec.Code != http.StatusAccepted || count() != 1 {
		t.Fatalf("a ping inside 5 min was forwarded (%d)", count())
	}
	r.clock.add(2 * time.Second)
	r.post(guestTok, guestPingBody)
	if count() != 2 {
		t.Errorf("a ping after 5 min: %d forwards, want 2", count())
	}
}

func TestGuestSensor_ProbeMarksOnceAndArms(t *testing.T) {
	r := newGuestRig(t)
	fail := true
	r.cp.events = func() (int, string) {
		if fail {
			return http.StatusInternalServerError, `{}`
		}
		return http.StatusAccepted, `{"accepted":1}`
	}
	isProbe := func(c guestCall) bool { return bytes.Contains(c.body, []byte(`"probe":true`)) }
	r.post(guestTok, guestProbeBody())
	fail = false
	r.post(guestTok, guestProbeBody()) // a 5xx left the mark for the next probe batch
	r.post(guestTok, guestProbeBody())
	calls := r.cp.on(guestSensorEventsPath)
	if len(calls) != 3 || !isProbe(calls[0]) || !isProbe(calls[1]) || isProbe(calls[2]) {
		t.Fatalf("probe flags: %v", func() (o []bool) {
			for _, c := range calls {
				o = append(o, isProbe(c))
			}
			return
		}())
	}
	// Armed at the accepted probe: no ping, so one no_heartbeat notice 90 s later.
	armed := r.clock.now()
	r.clock.add(guestSensorSilentAfter - time.Second)
	r.tick()
	if n := len(r.cp.on(guestSensorSilencePath)); n != 0 {
		t.Fatalf("%d notices before 90 s", n)
	}
	r.clock.add(2 * time.Second)
	r.tick()
	r.clock.add(time.Minute)
	r.tick()
	notices := r.cp.on(guestSensorSilencePath)
	if len(notices) != 1 {
		t.Fatalf("%d notices, want 1", len(notices))
	}
	var in guestSensorSilenceIn
	_ = json.Unmarshal(notices[0].body, &in)
	if in.Reason != "no_heartbeat" || !in.Since.Equal(armed) || in.Hold {
		t.Errorf("notice = %+v, want no_heartbeat since %s", in, armed)
	}
}

func TestGuestSensor_NeverHeardAfterStartGrace(t *testing.T) {
	r := newGuestRig(t)
	start := r.clock.now()
	r.clock.add(guestSensorStartGrace - time.Second)
	r.tick()
	if len(r.cp.on(guestSensorSilencePath)) != 0 {
		t.Fatal("a notice before the start grace")
	}
	r.clock.add(2 * time.Second)
	r.tick()
	r.tick()
	notices := r.cp.on(guestSensorSilencePath)
	if len(notices) != 1 {
		t.Fatalf("%d notices, want 1", len(notices))
	}
	var in guestSensorSilenceIn
	_ = json.Unmarshal(notices[0].body, &in)
	if in.Reason != "never_heard" || !in.Since.Equal(start) {
		t.Errorf("notice = %+v, want never_heard since %s", in, start)
	}
}

func TestGuestSensor_RestartRearmsFromStart(t *testing.T) {
	first := newGuestRig(t)
	first.post(guestTok, guestProbeBody())
	first.post(guestTok, guestPingBody)
	// A gap the first proxy never reported: a second proxy for the same config starts later, in the starting phase.
	second := newGuestRig(t)
	second.clock.add(guestSensorStartGrace + time.Second)
	second.tick()
	notices := second.cp.on(guestSensorSilencePath)
	if len(notices) != 1 || !bytes.Contains(notices[0].body, []byte(`"never_heard"`)) {
		t.Fatalf("restarted proxy notices: %v", notices)
	}
}

func TestGuestSensor_SilenceOnItsOwnRoute(t *testing.T) {
	r := newGuestRig(t)
	r.clock.add(guestSensorStartGrace + time.Second)
	r.tick()
	if len(r.cp.on(guestSensorEventsPath)) != 0 || len(r.cp.on(guestSensorSilencePath)) != 1 {
		t.Fatalf("calls: %v", r.cp.calls)
	}
	// A ping after the notice clears it and is forwarded at once, even inside the 5 min ping window.
	r.post(guestTok, guestPingBody) // first ping, forwarded
	r.clock.add(10 * time.Minute)
	r.tick() // running, silent: second notice
	if len(r.cp.on(guestSensorSilencePath)) != 2 {
		t.Fatalf("notices: %d", len(r.cp.on(guestSensorSilencePath)))
	}
	before := len(r.cp.on(guestSensorEventsPath))
	r.clock.add(time.Second)
	r.post(guestTok, guestPingBody)
	if len(r.cp.on(guestSensorEventsPath)) != before+1 {
		t.Errorf("the first ping after a notice was not forwarded")
	}
	r.clock.add(10 * time.Minute)
	r.tick()
	if len(r.cp.on(guestSensorSilencePath)) != 3 {
		t.Errorf("a cleared notice must be reportable again")
	}
}

func TestGuestSensor_OnlyRecordedLatches(t *testing.T) {
	for name, answer := range map[string]func() (int, string){
		"500":              func() (int, string) { return 500, `{}` },
		"202":              func() (int, string) { return 202, `{"recorded":true}` },
		"unreadable-body":  func() (int, string) { return 200, `not json` },
		"201-not-recorded": func() (int, string) { return 201, `{"recorded":false}` },
	} {
		t.Run(name, func(t *testing.T) {
			r := newGuestRig(t)
			r.cp.silence = func(guestSensorSilenceIn) (int, string) { return answer() }
			r.clock.add(guestSensorStartGrace + time.Second)
			r.tick()
			r.tick()
			r.tick()
			if n := len(r.cp.on(guestSensorSilencePath)); n != 3 {
				t.Errorf("%d posts in 3 ticks, want one per tick and a retry each time", n)
			}
		})
	}
	r := newGuestRig(t)
	r.clock.add(guestSensorStartGrace + time.Second)
	r.tick()
	r.tick()
	r.clock.add(time.Hour)
	r.tick()
	if n := len(r.cp.on(guestSensorSilencePath)); n != 1 {
		t.Errorf("a recorded notice latched, but %d posts went out", n)
	}
}

func TestGuestSensor_SilenceAcrossPause(t *testing.T) {
	r := newGuestRig(t)
	r.post(guestTok, guestProbeBody())
	armed := r.clock.now()
	pauseEnd := armed.Add(guestSensorSilentAfter + 10*time.Minute)
	var times []time.Time
	r.cp.silence = func(in guestSensorSilenceIn) (int, string) {
		times = append(times, r.clock.now())
		switch {
		case r.clock.now().Before(pauseEnd):
			return 200, `{"recorded":false,"state":"paused"}`
		case in.Hold:
			return 200, `{"recorded":false,"state":"live"}`
		}
		return 201, `{"recorded":true}`
	}
	for r.clock.now().Before(pauseEnd.Add(guestSensorHoldEvery + 2*guestSensorSilentAfter)) { // silent through the pause and past the first live answer
		r.clock.add(guestSensorWatchEvery)
		r.tick()
	}
	var posts []guestSensorSilenceIn
	for _, c := range r.cp.on(guestSensorSilencePath) {
		var in guestSensorSilenceIn
		_ = json.Unmarshal(c.body, &in)
		posts = append(posts, in)
	}
	if len(posts) < 10 {
		t.Fatalf("only %d posts across a 10 min pause", len(posts))
	}
	if posts[0].Hold {
		t.Error("the first post must be the notice, not a hold ask")
	}
	for i, in := range posts[1:] {
		if !in.Hold && in.Since.Equal(armed) && i != len(posts)-2 {
			t.Errorf("post %d is a recorded attempt before resume", i+1)
		}
		if !in.Since.Equal(armed) {
			t.Errorf("post %d: since %s changed from %s", i+1, in.Since, armed)
		}
	}
	// Exactly one notice without hold after the live answer, and nothing after it.
	var recorded []guestSensorSilenceIn
	for _, in := range posts[1:] {
		if !in.Hold {
			recorded = append(recorded, in)
		}
	}
	if len(recorded) != 1 {
		t.Fatalf("%d recorded notices after resume, want 1 (posts: %+v)", len(recorded), posts)
	}
	n := len(posts)
	r.clock.add(30 * time.Minute)
	r.tick()
	if len(r.cp.on(guestSensorSilencePath)) != n {
		t.Error("a notice followed the recorded one")
	}
	// Hold asks come at most once a minute, the first a minute after the notice.
	for i := 1; i < len(times); i++ {
		if times[i].Sub(times[i-1]) < guestSensorHoldEvery {
			t.Errorf("posts %d and %d are %s apart, want at least a minute", i-1, i, times[i].Sub(times[i-1]))
		}
	}
}

func TestGuestSensor_PauseThenBeatNoRow(t *testing.T) {
	r := newGuestRig(t)
	r.post(guestTok, guestProbeBody())
	pauseEnd := r.clock.now().Add(10 * time.Minute)
	r.cp.silence = func(in guestSensorSilenceIn) (int, string) {
		switch {
		case r.clock.now().Before(pauseEnd):
			return 200, `{"recorded":false,"state":"paused"}`
		case in.Hold:
			return 200, `{"recorded":false,"state":"live"}`
		}
		return 201, `{"recorded":true}`
	}
	for r.clock.now().Before(pauseEnd) {
		r.clock.add(guestSensorWatchEvery)
		r.tick()
	}
	for { // the first hold ask after the pause answers live
		r.clock.add(guestSensorWatchEvery)
		r.tick()
		if r.g.state == gsWatching {
			break
		}
	}
	posts := len(r.cp.on(guestSensorSilencePath))
	r.clock.add(guestSensorSilentAfter - time.Second)
	r.post(guestTok, guestPingBody)
	r.clock.add(guestSensorSilentAfter - time.Second)
	r.tick()
	if got := len(r.cp.on(guestSensorSilencePath)); got != posts {
		t.Errorf("a notice was posted after a ping within 90 s of resume (%d -> %d)", posts, got)
	}
}

func TestGuestSensor_RunOverStopsWatch(t *testing.T) {
	r := newGuestRig(t)
	r.cp.silence = func(guestSensorSilenceIn) (int, string) { return 200, `{"recorded":false,"state":"over"}` }
	r.clock.add(guestSensorStartGrace + time.Second)
	r.tick()
	r.clock.add(time.Hour)
	r.tick()
	r.tick()
	if n := len(r.cp.on(guestSensorSilencePath)); n != 1 {
		t.Errorf("%d posts after the run was over, want 1", n)
	}
}

func TestGuestSensor_BodyAndEventCaps(t *testing.T) {
	r := newGuestRig(t)
	many := `{"events":[` + strings.Repeat(`{},`, maxGuestSensorEvents) + `{}]}`
	if rec := r.post(guestTok, many); rec.Code != http.StatusRequestEntityTooLarge || r.decisions() != 1 {
		t.Errorf("event cap: %d, %d decisions", rec.Code, r.decisions())
	}
	big := `{"events":[{"action":"kernel.process.exec","target":"` + strings.Repeat("a", maxGuestSensorBody) + `"}]}`
	if rec := r.post(guestTok, big); rec.Code != http.StatusRequestEntityTooLarge || r.decisions() != 2 {
		t.Errorf("body cap: %d, %d decisions", rec.Code, r.decisions())
	}
	if rec := r.post(guestTok, `{"events":`); rec.Code != http.StatusBadRequest || r.decisions() != 3 {
		t.Errorf("bad body: %d, %d decisions", rec.Code, r.decisions())
	}
	if len(r.cp.calls) != 0 {
		t.Errorf("the control plane got %d calls", len(r.cp.calls))
	}
}

func TestGuestSensor_AcceptedBatchEmitsNoDecision(t *testing.T) {
	r := newGuestRig(t)
	if rec := r.post(guestTok, guestProbeBody()); rec.Code != http.StatusAccepted || r.decisions() != 0 {
		t.Errorf("status %d with %d decisions", rec.Code, r.decisions())
	}
}

func TestGuestSensor_ControlPlaneRefusalEmitsDeny(t *testing.T) {
	r := newGuestRig(t)
	r.cp.events = func() (int, string) { return 403, `{"reason":"guest_sensor_not_enabled"}` }
	if rec := r.post(guestTok, guestProbeBody()); rec.Code != 403 || lastDecision(t, r.buf).Decision != egress.Deny {
		t.Errorf("status %d", rec.Code)
	}
}

// TestGuestSensor_NoRedirectFollowed: a redirect from the control plane is never followed, so neither the run
// token nor the proxy key reaches another address.
func TestGuestSensor_NoRedirectFollowed(t *testing.T) {
	var hits int
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits++ }))
	t.Cleanup(other.Close)
	r := newGuestRig(t)
	r.cp.events = func() (int, string) { return 0, "" }
	redirecting := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		http.Redirect(w, req, other.URL+"/steal", http.StatusTemporaryRedirect)
	}))
	t.Cleanup(redirecting.Close)
	r.p.dial = redirectDial(upstreamAddr(redirecting))
	rec := r.post(guestTok, guestProbeBody())
	if rec.Code != http.StatusBadGateway || hits != 0 {
		t.Errorf("events: status %d, %d requests reached the other server", rec.Code, hits)
	}
	if strings.Contains(rec.Body.String(), guestKey) || strings.Contains(r.buf.String(), guestKey) {
		t.Error("the proxy key reached the sandbox's answer or a decision")
	}
	r.clock.add(guestSensorStartGrace + time.Second)
	r.tick()
	if hits != 0 {
		t.Errorf("silence: %d requests reached the other server", hits)
	}
}

func TestGuestSensor_RefusedOnMCPSandboxListener(t *testing.T) {
	cp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusAccepted) }))
	t.Cleanup(cp.Close)
	pair := `,"guest_sensor_token":"` + guestTok + `","guest_sensor_proxy_key":"` + guestKey + `"`
	mcp := `,"control_plane_audience":"wardyn-mcp-sandbox","mcp_relay_inbound":{"listen":"10.77.0.5:3130","token_sha256":"` + mcpRelayDigest + `","upstream":"10.88.0.3:8765"}`
	load := func(extra string) (*Config, error) {
		return LoadConfigBytes(fmt.Appendf(nil, `{"run_id":%q,"control_plane_url":%q,"run_token":"t"%s}`, uuid.New(), cp.URL, extra))
	}
	if _, err := load(mcp + pair); err == nil || !strings.Contains(err.Error(), "guest_sensor_token") {
		t.Errorf("an MCP sandbox's config carrying the pair: err = %v, want a refusal naming it", err)
	}
	cfg, err := load(mcp)
	if err != nil {
		t.Fatal(err)
	}
	srv, err := newServer(context.Background(), cfg, cp.Client(), &bytes.Buffer{}, serverHooks{res: publicResolver{}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })
	req := mustLocalReq(t, http.MethodPost, routeGuestSensor, strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer "+guestTok)
	rec := httptest.NewRecorder()
	srv.http.Handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound || rec.Body.String() != "unknown brokered route\n" {
		t.Errorf("MCP listener answered %d %q", rec.Code, rec.Body.String())
	}
}

func TestLoadConfig_GuestSensorTokenTooShort(t *testing.T) {
	for _, c := range []struct{ tok, key, want string }{
		{"short", guestKey, "guest_sensor_token is shorter than 32 bytes"},
		{guestTok, "short", "guest_sensor_proxy_key is shorter than 32 bytes"},
	} {
		_, err := LoadConfigBytes(fmt.Appendf(nil, `{"run_id":%q,"control_plane_url":"http://127.0.0.1:8080","run_token":"t","guest_sensor_token":%q,"guest_sensor_proxy_key":%q}`, uuid.New(), c.tok, c.key))
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%q/%q: err = %v, want %q", c.tok, c.key, err, c.want)
		}
	}
}

func TestLoadConfig_GuestSensorPairRequired(t *testing.T) {
	for _, body := range []string{`"guest_sensor_token":"` + guestTok + `"`, `"guest_sensor_proxy_key":"` + guestKey + `"`} {
		_, err := LoadConfigBytes(fmt.Appendf(nil, `{"run_id":%q,"control_plane_url":"http://127.0.0.1:8080","run_token":"t",%s}`, uuid.New(), body))
		if err == nil || !strings.Contains(err.Error(), "guest_sensor_token and guest_sensor_proxy_key go together") {
			t.Errorf("%s: err = %v", body, err)
		}
	}
	if _, err := LoadConfigBytes(fmt.Appendf(nil, `{"run_id":%q,"control_plane_url":"http://127.0.0.1:8080","run_token":"t","guest_sensor_token":%q,"guest_sensor_proxy_key":%q}`, uuid.New(), guestTok, guestKey)); err != nil {
		t.Errorf("the pair: %v", err)
	}
}

// A 2xx that is not a committed batch (not a 202, or a count that is not what was sent) is no delivery: the guest
// sees a failed forward, nothing is marked, and the retry that is committed marks the probe once.
func TestGuestSensor_OnlyACommittedBatchMarksTheProbe(t *testing.T) {
	r := newGuestRig(t)
	status, body := http.StatusOK, `{"accepted":1}`
	r.cp.events = func() (int, string) { return status, body }
	for name, c := range map[string]struct {
		status int
		body   string
	}{
		"200 with a count":         {http.StatusOK, `{"accepted":1}`},
		"204":                      {http.StatusNoContent, ``},
		"202 without a count":      {http.StatusAccepted, `{}`},
		"202 with the wrong count": {http.StatusAccepted, `{"accepted":7}`},
		"202 not json":             {http.StatusAccepted, `ok`},
	} {
		status, body = c.status, c.body
		if rec := r.post(guestTok, guestProbeBody()); rec.Code != http.StatusBadGateway {
			t.Fatalf("%s: the guest saw %d, want 502", name, rec.Code)
		}
		if r.g.probeMarked || r.g.probePending {
			t.Fatalf("%s: probe marked %v pending %v", name, r.g.probeMarked, r.g.probePending)
		}
	}
	status, body = http.StatusAccepted, `{"accepted":1}`
	if rec := r.post(guestTok, guestProbeBody()); rec.Code != http.StatusAccepted || !r.g.probeMarked || r.g.probePending {
		t.Fatalf("a committed probe batch: %d, marked %v pending %v", rec.Code, r.g.probeMarked, r.g.probePending)
	}
}

// A batch wardynd would refuse for its actions never reaches the heard clock, and does not clear a silence notice.
func TestGuestSensor_InvalidBatchIsNotHeard(t *testing.T) {
	r := newGuestRig(t)
	before := r.clock.now()
	r.clock.add(time.Minute)
	bad := `{"events":[{"action":"kernel.sensor.ping","outcome":"success","target":"","data":{}},{"action":"kernel.sensor.bypass","outcome":"success","target":"","data":{}}]}`
	if rec := r.post(guestTok, bad); rec.Code != http.StatusBadRequest {
		t.Fatalf("an invalid action batch: %d, want 400", rec.Code)
	}
	if !r.g.lastHeard.Equal(before) || r.g.phase != watchStarting || len(r.cp.on(guestSensorEventsPath)) != 0 {
		t.Fatalf("an invalid batch was heard or forwarded: heard %s phase %d", r.g.lastHeard, r.g.phase)
	}
}

// A valid beat that is throttled, not forwarded, is still heard.
func TestGuestSensor_ThrottledBeatIsStillHeard(t *testing.T) {
	r := newGuestRig(t)
	r.post(guestTok, guestPingBody)
	r.clock.add(time.Minute)
	r.post(guestTok, guestPingBody)
	if n := len(r.cp.on(guestSensorEventsPath)); n != 1 || !r.g.lastHeard.Equal(r.clock.now()) {
		t.Fatalf("%d forwards, heard %s, want 1 forward and the beat seen now %s", n, r.g.lastHeard, r.clock.now())
	}
}

// Two overlapping batches never both claim the probe or the first ping: the second goes without the flag, and its
// answer waits for the first's result. When the first commits both are delivered; the probe is flagged once.
func TestGuestSensor_OverlappingBatchesClaimTheProbeOnce(t *testing.T) {
	r := newGuestRig(t)
	entered, release := make(chan struct{}), make(chan struct{})
	var n atomic.Int32
	r.cp.events = func() (int, string) {
		if n.Add(1) == 1 {
			close(entered)
			<-release
		}
		return http.StatusAccepted, `{"accepted":1}`
	}
	first, second := make(chan int, 1), make(chan int, 1)
	go func() { first <- r.post(guestTok, guestProbeBody()).Code }()
	<-entered
	go func() { second <- r.post(guestTok, guestProbeBody()).Code }()
	select {
	case code := <-second:
		t.Fatalf("the overlapping batch was answered %d before the first's result", code)
	case <-time.After(200 * time.Millisecond):
	}
	close(release)
	if c1, c2 := <-first, <-second; c1 != http.StatusAccepted || c2 != http.StatusAccepted {
		t.Fatalf("answers %d and %d, want 202 for both after the first committed", c1, c2)
	}
	probes := 0
	for _, c := range r.cp.on(guestSensorEventsPath) {
		if bytes.Contains(c.body, []byte(`"probe":true`)) {
			probes++
		}
	}
	if probes != 1 || !r.g.probeMarked {
		t.Fatalf("%d probe flags, marked %v: want exactly one", probes, r.g.probeMarked)
	}
}

// The first probe request fails while a second matching batch is in flight: the second's plain 202 from wardynd
// is not told to the guest as a delivery, because the probe row was never written.
func TestGuestSensor_FailedFirstProbeIsNoDeliveryForTheSecond(t *testing.T) {
	r := newGuestRig(t)
	entered, release := make(chan struct{}), make(chan struct{})
	var n atomic.Int32
	r.cp.events = func() (int, string) {
		if n.Add(1) == 1 {
			close(entered)
			<-release
			return http.StatusInternalServerError, `{}`
		}
		return http.StatusAccepted, `{"accepted":1}`
	}
	first, second := make(chan int, 1), make(chan int, 1)
	go func() { first <- r.post(guestTok, guestProbeBody()).Code }()
	<-entered
	go func() { second <- r.post(guestTok, guestProbeBody()).Code }()
	time.Sleep(100 * time.Millisecond)
	close(release)
	if c1, c2 := <-first, <-second; c1 == http.StatusAccepted || c2 != http.StatusBadGateway {
		t.Fatalf("answers %d and %d: the first failed, so the second must not be a delivery (want 502)", c1, c2)
	}
	if r.g.probeMarked || r.g.probePending {
		t.Fatalf("probe marked %v pending %v after a failed first", r.g.probeMarked, r.g.probePending)
	}
	// The retry carries the flag again and is the delivery.
	if rec := r.post(guestTok, guestProbeBody()); rec.Code != http.StatusAccepted || !r.g.probeMarked {
		t.Fatalf("the retry: %d, marked %v", rec.Code, r.g.probeMarked)
	}
}

// After a silence notice the first heartbeat is forwarded at once, even inside the five-minute throttle window.
func TestGuestSensor_FirstBeatAfterSilenceForwardedInsideThrottleWindow(t *testing.T) {
	r := newGuestRig(t)
	r.post(guestTok, guestProbeBody())                   // armed
	r.post(guestTok, guestPingBody)                      // the first ping, forwarded
	r.clock.add(guestSensorSilentAfter + 30*time.Second) // 120 s: past the deadline, inside the window
	r.tick()
	if len(r.cp.on(guestSensorSilencePath)) != 1 {
		t.Fatal("no silence notice was sent")
	}
	before := len(r.cp.on(guestSensorEventsPath))
	r.post(guestTok, guestPingBody)
	if got := len(r.cp.on(guestSensorEventsPath)); got != before+1 {
		t.Fatalf("the first beat after silence was swallowed: %d forwards, want %d", got, before+1)
	}
}
