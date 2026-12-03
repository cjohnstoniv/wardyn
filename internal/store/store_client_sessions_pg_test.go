// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store_test

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cjohnstoniv/wardyn/internal/store"
)

// gbSession is one session a test holds open on the database: the connection, and the backend identity the
// fence reads for it.
type gbSession struct {
	conn  *pgx.Conn
	pid   int32
	start time.Time
}

// gbOpen opens a session on pool's database that carries label, and closes it with the test.
func gbOpen(t *testing.T, pool *pgxpool.Pool, label string) *gbSession {
	t.Helper()
	ctx := context.Background()
	cfg := pool.Config().ConnConfig.Copy()
	cfg.RuntimeParams["application_name"] = label
	c, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("connect as %q: %v", label, err)
	}
	t.Cleanup(func() { _ = c.Close(context.Background()) })
	s := &gbSession{conn: c}
	if err := c.QueryRow(ctx, `SELECT pid, backend_start FROM pg_stat_activity WHERE pid = pg_backend_pid()`).Scan(&s.pid, &s.start); err != nil {
		t.Fatalf("read the identity of the session %q: %v", label, err)
	}
	return s
}

// gbReader is a store whose one connection carries label, the pool a wardynd replica reads the fence's sessions with.
func gbReader(t *testing.T, pool *pgxpool.Pool, label string) store.PG {
	t.Helper()
	cfg := pool.Config().Copy()
	cfg.MaxConns, cfg.MinConns = 1, 1
	cfg.ConnConfig.RuntimeParams["application_name"] = label
	p, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	if err := p.Ping(context.Background()); err != nil {
		t.Fatal(err)
	}
	return store.NewPG(p)
}

// gbEventually polls until ok reports true: a closed session lingers in pg_stat_activity until the server has
// retired its backend.
func gbEventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func gbFenceByLabel(t *testing.T, st store.PG, label string) []store.FenceSession {
	t.Helper()
	all, err := st.FenceSessions(context.Background())
	if err != nil {
		t.Fatalf("FenceSessions: %v", err)
	}
	var out []store.FenceSession
	for _, c := range all {
		if c.Label == label {
			out = append(out, c)
		}
	}
	return out
}

// GP1: FenceSessions lists another process's sessions with the backend's pid and start, leaves out the reading pool's
// own label (and only when that label is a wardynd server's), and drops a session once it closes.
func TestFenceSessions_PG(t *testing.T) {
	_, pool := isolatedStore(t)
	ctx := context.Background()
	const (
		readerLabel = "wardynd/0.11.0-rc.8/gb-reader"
		oldLabel    = "wardynd/0.11.0-rc.6/old-1"
		otherLabel  = "wardynd/0.11.0-rc.8/gb-other"
	)
	reader := gbReader(t, pool, readerLabel)
	old := gbOpen(t, pool, oldLabel)
	other := gbOpen(t, pool, otherLabel)
	gbOpen(t, pool, readerLabel)
	gbOpen(t, pool, readerLabel)

	if got := gbFenceByLabel(t, reader, readerLabel); len(got) != 0 {
		t.Errorf("the reading pool's own label is listed %d times: %+v, want none", len(got), got)
	}
	for label, want := range map[string]*gbSession{oldLabel: old, otherLabel: other} {
		got := gbFenceByLabel(t, reader, label)
		if len(got) != 1 {
			t.Fatalf("sessions labelled %q = %+v, want exactly one", label, got)
		}
		c := got[0]
		if c.LabelNull || !c.SameRole || c.PID != want.pid || c.BackendStart == nil || !c.BackendStart.Equal(want.start) {
			t.Errorf("session %q = %+v, want its label, SameRole true, pid %d and start %v", label, c, want.pid, want.start)
		}
	}
	// DBClientSessions reads the same sessions without the own-label rule and without a pid, as before.
	seen, err := reader.DBClientSessions(ctx)
	if err != nil {
		t.Fatal(err)
	}
	counts := map[string]int{}
	for _, c := range seen {
		counts[c.Label]++
	}
	if counts[readerLabel] < 2 || counts[oldLabel] != 1 || counts[otherLabel] != 1 {
		t.Errorf("DBClientSessions label counts = %v, want the reading pool's two held sessions, old-1 and gb-other listed", counts)
	}

	if err := old.conn.Close(ctx); err != nil {
		t.Fatal(err)
	}
	gbEventually(t, "the closed session to leave the list", func() bool { return len(gbFenceByLabel(t, reader, oldLabel)) == 0 })
	if got := gbFenceByLabel(t, reader, otherLabel); len(got) != 1 {
		t.Errorf("sessions labelled %q after another closed = %+v, want one", otherLabel, got)
	}

	// A reading pool that names no wardynd server hides nothing: its own label is another process's too.
	for _, label := range []string{"", "psql"} {
		rd := gbReader(t, pool, label)
		held := gbOpen(t, pool, label)
		got := gbFenceByLabel(t, rd, label)
		found := false
		for _, c := range got {
			found = found || (c.PID == held.pid && c.SameRole)
		}
		if !found {
			t.Errorf("a reading pool labelled %q hides another session of that label: %+v, want pid %d listed", label, got, held.pid)
		}
	}
}
