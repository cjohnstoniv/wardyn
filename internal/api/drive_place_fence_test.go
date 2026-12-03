// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/cjohnstoniv/wardyn/internal/version"
)

// gaWarm records clean samples over a full window ending at the server's clock, so a place write it precedes is
// judged on a warm, empty window.
func gaWarm(t *testing.T, s *Server) {
	t.Helper()
	gaFill(s, s.cfg.Now().UTC())
}

// gaFill records one sample every portalSampleEvery over a full window ending at end, each carrying suspects.
func gaFill(s *Server, end time.Time, suspects ...placeSuspect) {
	w := s.drivePlaceWindow()
	for at := end.Add(-portalSampleWindow); !at.After(end); at = at.Add(portalSampleEvery) {
		w.record(at, suspects)
	}
}

// gaClock is a fixed instant the fence and monitor tests run at.
var gaClock = time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)

// gaServer is a server with no store whose clock reads *now.
func gaServer(now *time.Time) *Server {
	return New(Config{Now: func() time.Time { return *now }, LocalMode: true})
}

func gaUnknown(label string, pid int32) placeSuspect {
	return placeSuspect{Label: label, PID: pid, BackendStart: "2026-11-30T11:00:00Z"}
}

func gaOld(label string, pid int32) placeSuspect {
	p := gaUnknown(label, pid)
	p.Incompatible = true
	return p
}

// gaBody is the reason, sessions and digest of a fence answer.
type gaBody struct {
	Reason   string         `json:"reason"`
	Error    string         `json:"error"`
	Sessions []placeSuspect `json:"sessions"`
	Digest   string         `json:"sessions_digest"`
}

func gaDecode(t *testing.T, w *httptest.ResponseRecorder) gaBody {
	t.Helper()
	var b gaBody
	if err := json.Unmarshal(w.Body.Bytes(), &b); err != nil {
		t.Fatalf("decode %q: %v", w.Body.String(), err)
	}
	return b
}

// GT1: every V26 value, one row each, against the floor 0.11.0-rc.9.
func TestPlaceSuspectOf(t *testing.T) {
	if drivePlaceFloor != "0.11.0-rc.9" {
		t.Fatalf("drivePlaceFloor = %q; these rows are written for 0.11.0-rc.9", drivePlaceFloor)
	}
	start := time.Date(2026, 11, 30, 7, 30, 0, 123, time.FixedZone("east", 5*3600))
	for _, tc := range []struct {
		label        string
		null         bool
		sameRole     bool
		suspect      bool
		incompatible bool
	}{
		// Not suspects.
		{label: "wardynd/0.11.0-rc.9/a-1", sameRole: true},
		{label: "wardynd/0.11.0-rc.10/a", sameRole: true}, // numeric, not text order
		{label: "wardynd/0.11.0/a", sameRole: true},
		{label: "wardynd/0.11.1-rc.1/a", sameRole: true},
		{label: "wardynd/0.12.0/a", sameRole: true},
		{label: "wardynd-migrate/0.11.0-rc.9", sameRole: true}, // a subcommand serves no request
		{label: "wardynd-migrate/0.11.0-rc.8", sameRole: true},
		{label: "psql"}, // another login
		{label: ""},
		{null: true},
		// Incompatible, on either login.
		{label: "wardynd/0.11.0-rc.8/a", sameRole: true, suspect: true, incompatible: true},
		{label: "wardynd/0.11.0-rc.8/a", suspect: true, incompatible: true},
		{label: "wardynd/0.10.7/a", sameRole: true, suspect: true, incompatible: true},
		{label: "wardynd/0.10.7/a", suspect: true, incompatible: true},
		{label: "wardynd/0.11.0-beta.1/a", sameRole: true, suspect: true, incompatible: true}, // a prerelease other than rc.N
		{label: "wardynd/0.11.0-rc.9", sameRole: true, suspect: true, incompatible: true},     // no replica
		{label: "wardynd/0.11.0-rc.9/a/b", sameRole: true, suspect: true, incompatible: true},
		// Unknown: wardynd's own login, no release named.
		{label: "psql", sameRole: true, suspect: true},
		{label: "", sameRole: true, suspect: true},
		{label: "unknown", sameRole: true, suspect: true},
		{null: true, sameRole: true, suspect: true},
	} {
		name := tc.label
		if tc.null {
			name = "unreadable"
		}
		if !tc.sameRole {
			name += " (another login)"
		}
		t.Run(name, func(t *testing.T) {
			c := store.FenceSession{DBClientSession: store.DBClientSession{Label: tc.label, LabelNull: tc.null, SameRole: tc.sameRole}, PID: 42, BackendStart: &start}
			got, ok := placeSuspectOf(c)
			if ok != tc.suspect {
				t.Fatalf("suspect = %v, want %v", ok, tc.suspect)
			}
			if !ok {
				if got != (placeSuspect{}) {
					t.Fatalf("a non-suspect returned %+v", got)
				}
				return
			}
			want := placeSuspect{Label: tc.label, LabelNull: tc.null, PID: 42, BackendStart: "2026-11-30T02:30:00.000000123Z", Incompatible: tc.incompatible}
			if got != want {
				t.Fatalf("got %+v, want %+v", got, want)
			}
		})
	}
	t.Run("an unreadable start", func(t *testing.T) {
		got, ok := placeSuspectOf(store.FenceSession{DBClientSession: store.DBClientSession{Label: "wardynd/0.10.7/a"}, PID: 7})
		if !ok || got.PID != 7 || got.BackendStart != "" || !got.Incompatible {
			t.Fatalf("got %+v, %v", got, ok)
		}
	})
}

// GT2: every V27 value, one row each, the digest rows included.
func TestDrivePlaceFence_Values(t *testing.T) {
	old := gaOld("wardynd/0.11.0-rc.8/a", 11)
	u1, u2 := gaUnknown("", 21), gaUnknown("psql", 22)
	unknownDigest := placeSuspectsDigest([]placeSuspect{u1, u2})
	type want struct {
		code      int
		reason    string
		sessions  []placeSuspect
		digest    string
		retry     string
		pass      bool
		overrides []placeSuspect
	}
	full := func(suspects ...placeSuspect) func(*Server) {
		return func(s *Server) { gaFill(s, gaClock, suspects...) }
	}
	for _, tc := range []struct {
		name   string
		window func(*Server)
		req    drivePlaceRequest
		want   want
	}{
		{name: "no statement, empty window", window: func(*Server) {}, req: drivePlaceRequest{},
			want: want{code: 422, reason: reasonDrivePlaceStatementRequired}},
		{name: "no statement, an old server in a full window", window: full(old), req: drivePlaceRequest{ConfirmSessionsDigest: unknownDigest},
			want: want{code: 422, reason: reasonDrivePlaceStatementRequired}},
		{name: "warming", window: func(s *Server) {
			for at := gaClock.Add(-time.Minute); !at.After(gaClock); at = at.Add(portalSampleEvery) {
				s.drivePlaceWindow().record(at, nil)
			}
		}, req: drivePlaceRequest{OldServersStopped: true}, want: want{code: 409, reason: reasonDrivePlaceSampleWarming, retry: "61"}},
		{name: "never sampled", window: func(*Server) {}, req: drivePlaceRequest{OldServersStopped: true},
			want: want{code: 409, reason: reasonDrivePlaceSampleWarming, retry: "121"}},
		{name: "a gap over the limit", window: func(s *Server) {
			w := s.drivePlaceWindow()
			for at := gaClock.Add(-portalSampleWindow); at.Before(gaClock.Add(-time.Minute)); at = at.Add(portalSampleEvery) {
				w.record(at, nil)
			}
			w.record(gaClock.Add(-time.Minute+portalSampleMaxGap+time.Second), nil) // 41 s after the last
			w.record(gaClock, nil)
		}, req: drivePlaceRequest{OldServersStopped: true}, want: want{code: 409, reason: reasonDrivePlaceSampleWarming, retry: "92"}},
		{name: "a newest sample over the limit old", window: func(s *Server) { gaFill(s, gaClock.Add(-portalSampleMaxGap-time.Second)) },
			req: drivePlaceRequest{OldServersStopped: true}, want: want{code: 409, reason: reasonDrivePlaceSampleWarming, retry: "121"}},
		{name: "an old server, no digest", window: full(old, u1, u2), req: drivePlaceRequest{OldServersStopped: true},
			want: want{code: 409, reason: reasonDrivePlaceOldServer, sessions: []placeSuspect{old}}},
		{name: "an old server, the unknown set's digest", window: full(old, u1, u2), req: drivePlaceRequest{OldServersStopped: true, ConfirmSessionsDigest: unknownDigest},
			want: want{code: 409, reason: reasonDrivePlaceOldServer, sessions: []placeSuspect{old}}},
		{name: "an old server, any other digest", window: full(old), req: drivePlaceRequest{OldServersStopped: true, ConfirmSessionsDigest: placeSuspectsDigest([]placeSuspect{old})},
			want: want{code: 409, reason: reasonDrivePlaceOldServer, sessions: []placeSuspect{old}}},
		{name: "unknown sessions, no digest", window: full(u2, u1), req: drivePlaceRequest{OldServersStopped: true},
			want: want{code: 409, reason: reasonDrivePlaceUnknownSessions, sessions: []placeSuspect{u1, u2}, digest: unknownDigest}},
		{name: "unknown sessions, the matching digest", window: full(u1, u2), req: drivePlaceRequest{OldServersStopped: true, ConfirmSessionsDigest: unknownDigest},
			want: want{pass: true, overrides: []placeSuspect{u1, u2}}},
		{name: "unknown sessions, another digest", window: full(u1, u2), req: drivePlaceRequest{OldServersStopped: true, ConfirmSessionsDigest: placeSuspectsDigest([]placeSuspect{u1})},
			want: want{code: 409, reason: reasonDrivePlaceSessionsChanged, sessions: []placeSuspect{u1, u2}, digest: unknownDigest}},
		{name: "no suspects", window: full(), req: drivePlaceRequest{OldServersStopped: true}, want: want{pass: true}},
		{name: "no suspects, a digest is ignored", window: full(), req: drivePlaceRequest{OldServersStopped: true, ConfirmSessionsDigest: "anything"}, want: want{pass: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := gaClock
			s := gaServer(&now)
			tc.window(s)
			w := httptest.NewRecorder()
			got, ok := s.drivePlaceFence(w, tc.req)
			if ok != tc.want.pass {
				t.Fatalf("pass = %v, want %v (%d %s)", ok, tc.want.pass, w.Code, w.Body.String())
			}
			if ok {
				if !slices.Equal(got, tc.want.overrides) || w.Body.Len() != 0 {
					t.Fatalf("overrides = %+v, body %q; want %+v and no body", got, w.Body.String(), tc.want.overrides)
				}
				return
			}
			if got != nil || w.Code != tc.want.code {
				t.Fatalf("code = %d, overrides %+v; want %d and none", w.Code, got, tc.want.code)
			}
			b := gaDecode(t, w)
			if b.Reason != tc.want.reason || b.Error == "" || !slices.Equal(b.Sessions, tc.want.sessions) || b.Digest != tc.want.digest {
				t.Fatalf("body = %+v, want reason %s, sessions %+v, digest %q", b, tc.want.reason, tc.want.sessions, tc.want.digest)
			}
			if r := w.Header().Get("Retry-After"); r != tc.want.retry {
				t.Fatalf("Retry-After = %q, want %q", r, tc.want.retry)
			}
		})
	}
	t.Run("the digest names one set in any order, and a changed pid or start changes it", func(t *testing.T) {
		var digests []string
		for _, order := range [][]placeSuspect{{u1, u2}, {u2, u1}} {
			now := gaClock
			s := gaServer(&now)
			gaFill(s, gaClock, order...)
			w := httptest.NewRecorder()
			s.drivePlaceFence(w, drivePlaceRequest{OldServersStopped: true})
			digests = append(digests, gaDecode(t, w).Digest)
		}
		if digests[0] != digests[1] || digests[0] != unknownDigest {
			t.Fatalf("digests by input order = %v, want both %s", digests, unknownDigest)
		}
		otherPID, otherStart := u2, u2
		otherPID.PID++
		otherStart.BackendStart = "2026-11-30T11:00:01Z"
		for _, changed := range [][]placeSuspect{{u1, otherPID}, {u1, otherStart}} {
			if placeSuspectsDigest(changed) == unknownDigest {
				t.Fatalf("digest of %+v equals the original set's", changed)
			}
		}
	})
}

// gaSessions is the FenceSessionReader half of a store double; it counts its reads.
type gaSessions struct {
	mu       sync.Mutex
	sessions []store.FenceSession
	err      error
	reads    int
}

func (g *gaSessions) FenceSessions(context.Context) ([]store.FenceSession, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.reads++
	return g.sessions, g.err
}

// gaStore is B1's place double with a session reader and a switch that can fail to read.
type gaStore struct {
	*dpStore
	*gaSessions
	siteErr error
}

func (s *gaStore) GetSiteConfig(ctx context.Context) (types.SiteConfig, error) {
	if s.siteErr != nil {
		return types.SiteConfig{}, s.siteErr
	}
	return s.dpStore.GetSiteConfig(ctx)
}

// gaSessionsOnly reads sessions but keeps no places.
type gaSessionsOnly struct {
	*driveCRUDStore
	*gaSessions
}

// gaLogs captures the default logger's warnings for one test.
func gaLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	saved := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(saved) })
	return &buf
}

const gaAlarmLog = "drive places: a database client that may be a wardynd before"

// gaMonitorFixture is a server over gaStore with the switch on or off and, when placed, one stored place.
type gaMonitorFixture struct {
	now   time.Time
	st    *gaStore
	srv   *Server
	audit *recRecorder
	logs  *bytes.Buffer
}

func gaNewMonitor(t *testing.T, switchOn, placed bool, sessions ...store.FenceSession) *gaMonitorFixture {
	t.Helper()
	dp := dpNewFixture(t, switchOn)
	f := &gaMonitorFixture{now: gaClock, audit: &recRecorder{}, logs: gaLogs(t)}
	f.st = &gaStore{dpStore: dp.st, gaSessions: &gaSessions{sessions: sessions}}
	if placed {
		f.st.places[dp.drive.ID] = types.DriveRunnerPlace{DriveID: dp.drive.ID, RunnerID: dp.runner.ID, RunsNamespace: "team-a"}
	}
	f.srv = New(Config{Store: f.st, Audit: f.audit, Now: func() time.Time { return f.now }, RunnerTarget: "docker", LocalMode: true})
	return f
}

func (f *gaMonitorFixture) step(t *testing.T) error {
	t.Helper()
	return f.srv.drivePlaceMonitorStep(context.Background(), f.now)
}

func gaSamples(s *Server) int {
	w := s.drivePlaceWindow()
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.samples)
}

func gaSession(label string, sameRole bool, pid int32) store.FenceSession {
	start := gaClock.Add(-time.Hour)
	return store.FenceSession{DBClientSession: store.DBClientSession{Label: label, SameRole: sameRole}, PID: pid, BackendStart: &start}
}

func gaAlarms(rec *recRecorder) []types.AuditEvent {
	var out []types.AuditEvent
	for _, ev := range rec.snapshot() {
		if ev.Action == auditDrivePlaceOldClientSeen {
			out = append(out, ev)
		}
	}
	return out
}

// GT3: every V28 value, one row each, and the window rows.
func TestDrivePlaceMonitorStep_Values(t *testing.T) {
	old := gaSession("wardynd/0.11.0-rc.8/a", true, 11)
	unknown := gaSession("", true, 21)
	boom := errors.New("boom")

	t.Run("no place store: nothing read", func(t *testing.T) {
		g := &gaSessions{sessions: []store.FenceSession{old}}
		now := gaClock
		s := New(Config{Store: gaSessionsOnly{driveCRUDStore: newDriveCRUDStore(), gaSessions: g}, Now: func() time.Time { return now }, LocalMode: true})
		if err := s.drivePlaceMonitorStep(context.Background(), now); err != nil || g.reads != 0 || gaSamples(s) != 0 {
			t.Fatalf("err %v, session reads %d, samples %d; want nil, 0, 0", err, g.reads, gaSamples(s))
		}
	})
	t.Run("no session reader: nothing read", func(t *testing.T) {
		dp := dpNewFixture(t, true)
		dp.st.readErr = boom // a places read would answer this error
		if err := dp.srv.drivePlaceMonitorStep(context.Background(), gaClock); err != nil || gaSamples(dp.srv) != 0 {
			t.Fatalf("err %v, samples %d; want nil, 0", err, gaSamples(dp.srv))
		}
	})
	t.Run("a places read error: error, nothing recorded", func(t *testing.T) {
		f := gaNewMonitor(t, true, true, old)
		f.st.readErr = boom
		if err := f.step(t); !errors.Is(err, boom) || f.st.reads != 0 || gaSamples(f.srv) != 0 || len(gaAlarms(f.audit)) != 0 {
			t.Fatalf("err %v, session reads %d, samples %d, alarms %d", err, f.st.reads, gaSamples(f.srv), len(gaAlarms(f.audit)))
		}
	})
	t.Run("no place, the switch off: nothing sampled", func(t *testing.T) {
		f := gaNewMonitor(t, false, false, old)
		if err := f.step(t); err != nil || f.st.reads != 0 || gaSamples(f.srv) != 0 {
			t.Fatalf("err %v, session reads %d, samples %d", err, f.st.reads, gaSamples(f.srv))
		}
	})
	t.Run("no place, a switch read error: error", func(t *testing.T) {
		f := gaNewMonitor(t, true, false, old)
		f.st.siteErr = boom
		if err := f.step(t); !errors.Is(err, boom) || f.st.reads != 0 || gaSamples(f.srv) != 0 {
			t.Fatalf("err %v, session reads %d, samples %d", err, f.st.reads, gaSamples(f.srv))
		}
	})
	t.Run("no place, the switch on: one sample, no audit row", func(t *testing.T) {
		f := gaNewMonitor(t, true, false, old)
		if err := f.step(t); err != nil || f.st.reads != 1 || gaSamples(f.srv) != 1 || len(gaAlarms(f.audit)) != 0 || strings.Contains(f.logs.String(), gaAlarmLog) {
			t.Fatalf("err %v, session reads %d, samples %d, alarms %d, logs %q", err, f.st.reads, gaSamples(f.srv), len(gaAlarms(f.audit)), f.logs.String())
		}
	})
	for _, on := range []bool{false, true} {
		t.Run("a place stored, the switch "+map[bool]string{false: "off", true: "on"}[on]+": one sample and one row per label", func(t *testing.T) {
			f := gaNewMonitor(t, on, true, unknown, old, gaSession("wardynd/0.11.0-rc.9/b", true, 31), gaSession("psql", false, 32))
			if err := f.step(t); err != nil || f.st.reads != 1 || gaSamples(f.srv) != 1 {
				t.Fatalf("err %v, session reads %d, samples %d", err, f.st.reads, gaSamples(f.srv))
			}
			rows := gaAlarms(f.audit)
			if len(rows) != 2 {
				t.Fatalf("alarm rows = %d, want 2 (the old server and the unknown session)", len(rows))
			}
			for i, want := range []struct {
				label        string
				pid          float64
				incompatible bool
			}{{"", 21, false}, {old.Label, 11, true}} {
				ev := rows[i]
				var data map[string]any
				if err := json.Unmarshal(ev.Data, &data); err != nil {
					t.Fatal(err)
				}
				if ev.ActorType != types.ActorSystem || ev.Actor != "wardynd" || ev.Target != want.label || ev.Outcome != "success" ||
					data["application_name"] != want.label || data["pid"] != want.pid || data["incompatible"] != want.incompatible ||
					data["backend_start"] != gaClock.Add(-time.Hour).Format(time.RFC3339Nano) {
					t.Fatalf("row %d = %+v, data %v; want label %q pid %v incompatible %v", i, ev, data, want.label, want.pid, want.incompatible)
				}
			}
			if n := strings.Count(f.logs.String(), gaAlarmLog); n != 2 || !strings.Contains(f.logs.String(), "incompatible=true") || !strings.Contains(f.logs.String(), "incompatible=false") {
				t.Fatalf("warnings = %d, want 2 each naming incompatible: %q", n, f.logs.String())
			}
		})
	}
	t.Run("a new backend under a reported label: no row that day, one the next", func(t *testing.T) {
		f := gaNewMonitor(t, true, true, old)
		if err := f.step(t); err != nil || len(gaAlarms(f.audit)) != 1 {
			t.Fatalf("first step: err %v, rows %d", err, len(gaAlarms(f.audit)))
		}
		f.st.sessions = []store.FenceSession{gaSession(old.Label, true, 12)}
		f.now = f.now.Add(portalSampleEvery)
		if err := f.step(t); err != nil || len(gaAlarms(f.audit)) != 1 {
			t.Fatalf("same day: err %v, rows %d, want 1", err, len(gaAlarms(f.audit)))
		}
		f.now = time.Date(2026, 12, 1, 0, 0, 1, 0, time.UTC)
		if err := f.step(t); err != nil || len(gaAlarms(f.audit)) != 2 {
			t.Fatalf("next day: err %v, rows %d, want 2", err, len(gaAlarms(f.audit)))
		}
	})
	t.Run("a sessions read error: error, nothing recorded, and the window gaps", func(t *testing.T) {
		f := gaNewMonitor(t, true, true)
		f.now = gaClock.Add(-portalSampleWindow)
		for ; !f.now.After(gaClock); f.now = f.now.Add(portalSampleEvery) {
			if err := f.step(t); err != nil {
				t.Fatal(err)
			}
		}
		f.now = gaClock
		if _, wait := f.srv.drivePlaceWindow().suspects(f.now); wait != 0 {
			t.Fatalf("a full window waits %v", wait)
		}
		f.st.err = boom
		n := gaSamples(f.srv)
		for i := 1; i <= 4; i++ {
			f.now = gaClock.Add(time.Duration(i) * portalSampleEvery)
			if err := f.step(t); !errors.Is(err, boom) || gaSamples(f.srv) != n || len(gaAlarms(f.audit)) != 0 {
				t.Fatalf("failing step %d: err %v, samples %d (want %d)", i, err, gaSamples(f.srv), n)
			}
		}
		f.st.err = nil
		if err := f.step(t); err != nil {
			t.Fatal(err)
		}
		if _, wait := f.srv.drivePlaceWindow().suspects(f.now); wait != portalSampleWindow {
			t.Fatalf("after a 40 s gap the window waits %v, want a whole window", wait)
		}
	})

	t.Run("record: a gap over the limit starts a new run, and suspects waits for 2 min", func(t *testing.T) {
		var w placeWindow
		w.record(gaClock, nil)
		w.record(gaClock.Add(portalSampleMaxGap), nil) // exactly the limit: one run
		if w.started != gaClock {
			t.Fatalf("a gap of exactly the limit restarted the run at %v", w.started)
		}
		later := gaClock.Add(2*portalSampleMaxGap + time.Second)
		w.record(later, nil)
		if w.started != later || len(w.samples) != 1 {
			t.Fatalf("after a gap over the limit: started %v, samples %d; want %v, 1", w.started, len(w.samples), later)
		}
		for at := later.Add(portalSampleEvery); !at.After(later.Add(portalSampleWindow)); at = at.Add(portalSampleEvery) {
			if _, wait := w.suspects(at); wait != max(portalSampleWindow-at.Sub(later), 0) {
				t.Fatalf("at %v the window waits %v", at.Sub(later), wait)
			}
			w.record(at, nil)
		}
		if _, wait := w.suspects(later.Add(portalSampleWindow - time.Second)); wait != time.Second {
			t.Fatalf("one second short of a window waits %v", wait)
		}
		if _, wait := w.suspects(later.Add(portalSampleWindow)); wait != 0 {
			t.Fatalf("a full window waits %v", wait)
		}
	})
	t.Run("the window is the union of its samples, deduplicated and sorted", func(t *testing.T) {
		var w placeWindow
		a, b, c := gaUnknown("b", 2), gaOld("a", 9), gaUnknown("b", 1)
		w.record(gaClock.Add(-portalSampleWindow), []placeSuspect{a, b})
		for at := gaClock.Add(-portalSampleWindow + portalSampleEvery); at.Before(gaClock); at = at.Add(portalSampleEvery) {
			w.record(at, []placeSuspect{c, a})
		}
		w.record(gaClock, nil)
		got, wait := w.suspects(gaClock)
		if wait != 0 || !slices.Equal(got, []placeSuspect{b, c, a}) {
			t.Fatalf("suspects = %+v (wait %v), want %+v", got, wait, []placeSuspect{b, c, a})
		}
		w.record(gaClock.Add(portalSampleEvery), nil) // the first sample leaves the window
		if got, _ := w.suspects(gaClock.Add(portalSampleEvery)); !slices.Equal(got, []placeSuspect{c, a}) {
			t.Fatalf("after the oldest sample left: %+v, want %+v", got, []placeSuspect{c, a})
		}
	})
}

// GT4: a fence refusal writes no place and no audit row; a pass writes the row, naming what it overrode.
func TestDrivePlace_FenceRunsBeforeTheWrite(t *testing.T) {
	unknown := gaUnknown("", 21)
	for _, tc := range []struct {
		name    string
		window  []placeSuspect
		warm    bool
		body    func(f *dpFixture) string
		code    int
		reason  string
		overrid bool
	}{
		{name: "no statement", warm: true, body: func(f *dpFixture) string { return f.body(f.runner.ID, "team-a") },
			code: 422, reason: reasonDrivePlaceStatementRequired},
		{name: "warming", body: gaStated(""), code: 409, reason: reasonDrivePlaceSampleWarming},
		{name: "an old server", warm: true, window: []placeSuspect{gaOld("wardynd/0.10.7/a", 3)}, body: gaStated(""),
			code: 409, reason: reasonDrivePlaceOldServer},
		{name: "unknown sessions, no digest", warm: true, window: []placeSuspect{unknown}, body: gaStated(""),
			code: 409, reason: reasonDrivePlaceUnknownSessions},
		{name: "unknown sessions, the digest", warm: true, window: []placeSuspect{unknown}, body: gaStated(placeSuspectsDigest([]placeSuspect{unknown})),
			code: 200, overrid: true},
		{name: "clean", warm: true, body: gaStated(""), code: 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := dpNewFixture(t, true)
			if tc.warm {
				gaFill(f.srv, f.srv.cfg.Now().UTC(), tc.window...)
			}
			drive := f.drive.ID.String()
			w := driveCall(t, f.srv.handlePutDrivePlace, http.MethodPut, "/api/v1/drives/"+drive+"/place", tc.body(f), map[string]string{"id": drive})
			if w.Code != tc.code {
				t.Fatalf("code = %d, want %d: %s", w.Code, tc.code, w.Body.String())
			}
			if tc.code != http.StatusOK {
				if reason, _ := dpError(w); reason != tc.reason {
					t.Fatalf("reason = %q, want %q", reason, tc.reason)
				}
				if len(f.st.places) != 0 || len(f.audit.snapshot()) != 0 {
					t.Fatalf("a refused write left places %v and audit rows %v", f.st.places, driveAuditActions(f.audit))
				}
				return
			}
			if _, ok := f.st.places[f.drive.ID]; !ok {
				t.Fatal("a passing write stored no place")
			}
			data := driveAuditData(t, f.audit, auditDrivePlaceWrite)
			_, hasSessions := data["overridden_sessions"]
			_, hasDigest := data["sessions_digest"]
			if hasSessions != tc.overrid || hasDigest != tc.overrid {
				t.Fatalf("row data %v: overridden_sessions %v, sessions_digest %v; want both %v", data, hasSessions, hasDigest, tc.overrid)
			}
			if tc.overrid {
				raw, _ := json.Marshal(data["overridden_sessions"])
				var got []placeSuspect
				if err := json.Unmarshal(raw, &got); err != nil || !slices.Equal(got, []placeSuspect{unknown}) || data["sessions_digest"] != placeSuspectsDigest([]placeSuspect{unknown}) {
					t.Fatalf("overridden_sessions %s, sessions_digest %v; want %+v and its digest", raw, data["sessions_digest"], unknown)
				}
			}
		})
	}
}

// gaStated is a place body for the fixture's runner in team-a with the statement and, when non-empty, a digest.
func gaStated(digest string) func(f *dpFixture) string {
	return func(f *dpFixture) string {
		b, _ := json.Marshal(map[string]any{"runner_id": f.runner.ID, "runs_namespace": "team-a", "old_servers_stopped": true, "confirm_sessions_digest": digest})
		return string(b)
	}
}

// TestDrivePlaceFloor_BuildMeetsFloor pins the fence's floor to the build: a wardynd older than drivePlaceFloor
// reads no drive place, so the release that ships the fence must not be labelled below it, or it would fence itself.
func TestDrivePlaceFloor_BuildMeetsFloor(t *testing.T) {
	if !releaseAtLeast(version.Version, drivePlaceFloor) {
		t.Fatalf("version %q is below drivePlaceFloor %q", version.Version, drivePlaceFloor)
	}
}
