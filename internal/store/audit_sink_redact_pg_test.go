// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// The executable end-to-end check of per-sink export redaction: real rows go through the store into two
// fan-out sinks with different rules and through the acknowledged loop, and what each one wrote is compared
// with what the database holds. Guarded by WARDYN_TEST_PG; skipped cleanly without one.
package store_test

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/audit/sinks"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

func TestSinkRedaction_StoreToExport(t *testing.T) {
	const (
		admin = "admin@example.com"
		owner = "owner@example.com"
		host  = "evil.example.org"
		user  = "alice"
	)
	secret := strings.Repeat("0123456789abcdef", 2) // built, not written out, so no key-shaped literal sits in the source
	pool := runsPGPoolIsolated(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	st := store.NewPG(pool)
	base := maxAuditSeq(t, pool)

	var mu sync.Mutex
	var hook, acked bytes.Buffer
	collect := func(into *bytes.Buffer) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			mu.Lock()
			into.Write(b)
			mu.Unlock()
		}))
	}
	hookSrv, ackSrv := collect(&hook), collect(&acked)
	defer hookSrv.Close()
	defer ackSrv.Close()
	filePath := filepath.Join(t.TempDir(), "audit.log")
	key := fmt.Sprintf(`"redact_key":{"id":"k1","secret":%q}`, secret)
	fanCfg := fmt.Sprintf(`{%s,"file":{"path":%q,"redact":{"drop":["requester","path"]}},`+
		`"webhook":{"url":%q,"flush_interval":"20ms","redact":{"hash":["hostname","requester"]}}}`, key, filePath, hookSrv.URL)
	children, err := sinks.ParseSinks([]byte(fanCfg))
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range children {
		if r, ok := c.(interface{ Run(context.Context) }); ok {
			go r.Run(ctx)
		}
	}
	fan := sinks.NewFanout(children...)

	// The acknowledged checkpoint starts at the head it finds (EnsureAuditDeliveryCursor sends only new events),
	// so it is made before the rows exist; made after them, it would start past them and deliver nothing.
	if err := st.EnsureAuditDeliveryCursor(ctx, sinks.AckedDestination); err != nil {
		t.Fatal(err)
	}

	// Each row goes to the store first, and its stored chain hashes ride to the sinks, as the serving chain does.
	run := uuid.New()
	events := []types.AuditEvent{
		{ID: uuid.New(), Time: time.Now().UTC(), RunID: &run, ActorType: types.ActorHuman, Actor: admin, Action: "run.egress.edit",
			Target: run.String(), Outcome: "success", SourceIP: "203.0.113.9",
			Data: json.RawMessage(`{"subject":"` + owner + `","path":"/etc/shadow","before":{"hosts":["` + host + `"]},"after":{"subject":"` + owner + `"}}`)},
		{ID: uuid.New(), Time: time.Now().UTC(), RunID: &run, ActorType: types.ActorAgent, Actor: "spiffe://wardyn/run/x", Action: "egress.allow",
			Target: host, Outcome: "success", Data: json.RawMessage(`{"host":"` + host + `","path":"/etc/shadow","reason":"policy"}`)},
		// A managed volume whose home_override is the member's username: target, drive and object all name them.
		{ID: uuid.New(), Time: time.Now().UTC(), RunID: &run, ActorType: types.ActorSystem, Actor: "wardynd", Action: "run.drive.mount",
			Target: "wardyn-drive-scratch-" + user, Outcome: "success",
			Data: json.RawMessage(`{"backend":"docker_volume","drive":"` + user + `","object":"wardyn-drive-scratch-` + user + `","target":"/mnt/drive"}`)},
	}
	for i := range events {
		if err := store.InsertAuditEvent(ctx, pool, &events[i]); err != nil {
			t.Fatal(err)
		}
		if err := fan.Emit(ctx, events[i]); err != nil {
			t.Fatal(err)
		}
	}

	ackCfg, err := sinks.AcknowledgedWebhook([]byte(fmt.Sprintf(`{%s,"webhook":{"url":%q,"delivery":"acknowledged","flush_interval":"20ms","redact":{"hash":["requester"]}}}`, key, ackSrv.URL)))
	if err != nil {
		t.Fatal(err)
	}
	a, err := sinks.NewAckedWebhook(*ackCfg, st, store.Recorder{Pool: pool})
	if err != nil {
		t.Fatal(err)
	}
	runCtx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { defer close(done); a.Run(runCtx) }()
	head := maxAuditSeq(t, pool)
	deadline := time.Now().Add(30 * time.Second)
	for {
		if seq, _, err := st.GetAuditDeliveryCursor(ctx, sinks.AckedDestination); err == nil && seq >= head {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the acknowledged loop never reached the head")
		}
		time.Sleep(20 * time.Millisecond)
	}
	stop()
	<-done
	if err := fan.Close(); err != nil {
		t.Fatal(err)
	}

	// The database copy: unchanged, and the chain still verifies.
	stored, err := st.ListAuditEventsAfterSeq(ctx, base, 1000)
	if err != nil {
		t.Fatal(err)
	}
	byID := map[uuid.UUID]types.FederatedAuditEvent{}
	for _, r := range stored {
		byID[r.ID] = r
	}
	for _, want := range events {
		got, ok := byID[want.ID]
		if !ok || got.Actor != want.Actor || got.Target != want.Target || got.SourceIP != want.SourceIP || got.RowHash != want.RowHash || got.PrevHash != want.PrevHash {
			t.Fatalf("stored row %s = %+v, want the unredacted %+v", want.ID, got, want)
		}
		var a, b any
		_ = json.Unmarshal(got.Data, &a)
		_ = json.Unmarshal(want.Data, &b)
		if !reflect.DeepEqual(a, b) {
			t.Errorf("stored data %s, want %s", got.Data, want.Data)
		}
	}
	if status, err := st.VerifyAuditChain(ctx); err != nil || !status.OK {
		t.Fatalf("VerifyAuditChain = %+v, %v", status, err)
	}

	digest := func(s string) string {
		m := hmac.New(sha256.New, []byte(secret))
		m.Write([]byte(s))
		return hex.EncodeToString(m.Sum(nil))
	}
	fileOut, _ := os.ReadFile(filePath)
	mu.Lock()
	defer mu.Unlock()
	outs := []struct {
		name  string
		bytes []byte
		clear []string
		want  []string
	}{
		{"file", fileOut, []string{admin, owner, "/etc/shadow", user}, []string{host, `"redacted_fields"`}},
		{"webhook", hook.Bytes(), []string{admin, owner, host, user}, []string{digest(admin), digest(owner), digest(host), "/etc/shadow"}},
		{"acknowledged", acked.Bytes(), []string{admin, owner, user}, []string{digest(admin), digest(owner), host, "/etc/shadow"}},
	}
	for _, o := range outs {
		for _, c := range o.clear {
			if bytes.Contains(o.bytes, []byte(c)) {
				t.Errorf("%s still holds %q: %s", o.name, c, o.bytes)
			}
		}
		for _, w := range o.want {
			if !bytes.Contains(o.bytes, []byte(w)) {
				t.Errorf("%s lacks %q: %s", o.name, w, o.bytes)
			}
		}
		seen := map[uuid.UUID]bool{}
		for _, line := range strings.Split(strings.TrimSpace(string(o.bytes)), "\n") {
			var row types.FederatedAuditEvent
			if err := json.Unmarshal([]byte(line), &row); err != nil {
				t.Fatalf("%s line %q: %v", o.name, line, err)
			}
			want, ok := byID[row.ID]
			if !ok {
				continue
			}
			seen[row.ID] = true
			if row.PrevHash != want.PrevHash || row.RowHash != want.RowHash || (o.name == "acknowledged" && row.Seq != want.Seq) {
				t.Errorf("%s row %s chain fields = %q/%q seq %d, stored %q/%q seq %d", o.name, row.ID, row.PrevHash, row.RowHash, row.Seq, want.PrevHash, want.RowHash, want.Seq)
			}
		}
		for _, e := range events {
			if !seen[e.ID] {
				t.Errorf("%s never exported row %s", o.name, e.ID)
			}
		}
	}
}
